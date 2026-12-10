package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cli-ai-gateway/internal/api"
	"cli-ai-gateway/internal/auth"
	"cli-ai-gateway/internal/config"
	"cli-ai-gateway/internal/executor"
	"cli-ai-gateway/internal/executor/defaults"
	"cli-ai-gateway/internal/pools"
	"cli-ai-gateway/internal/process"
	"cli-ai-gateway/internal/session"
	"cli-ai-gateway/internal/storage"
	"cli-ai-gateway/internal/tools"
)

// TestKB_AgyWorkerTaskAgentAndConnectionProbe verifies the exact request flow used by KB's
// ProviderController::test, fetch-models (context_length), and TaskAgent (max_completion_tokens,
// temperature, parallel_tool_calls=false, prompt_cache_key, tools, and multi-turn tool results)
// against a published Antigravity worker model (e.g. "agy-1-gemini-4-hydrogen-low").
func TestKB_AgyWorkerTaskAgentAndConnectionProbe(t *testing.T) {
	const workerToken = "kb-worker-secret"
	t.Setenv("GATEWAY_WORKER_TOKEN", workerToken)

	h := newTestHarness(t, harnessOptions{})
	t.Setenv("GATEWAY_MCP_BASE_URL", h.URL)
	startMockWorkerContainer(t, h, workerToken, "agy-1", "antigravity")

	// Publish agy-1-gemini-4-hydrogen-low just like in KB ("Шлюз / agy-1-gemini-4-hydrogen-low").
	pubResp := doAdminRequest(t, http.MethodPost, h.URL+"/admin/api/providers/agy-1/publish", "admin-secret", nil, false, map[string]any{
		"items": []map[string]any{
			{
				"id":             "agy-1-gemini-4-hydrogen-low",
				"provider_model": "gemini-4-hydrogen-low",
				"display_name":   "Gemini 4 Hydrogen (Low)",
			},
		},
	})
	_ = pubResp.Body.Close()
	if pubResp.StatusCode != http.StatusCreated {
		t.Fatalf("publish agy-1-gemini-4-hydrogen-low failed: %d", pubResp.StatusCode)
	}

	// 1. KB fetch-models reads GET /v1/models and inspects context_length so models don't default to 8192.
	mStatus, mBody := doJSONReq(t, http.MethodGet, h.URL+"/v1/models", "alice-secret", nil)
	if mStatus != http.StatusOK {
		t.Fatalf("GET /v1/models failed: %d %s", mStatus, mBody)
	}
	var modelsResp struct {
		Data []struct {
			ID            string `json:"id"`
			ContextLength int    `json:"context_length"`
		} `json:"data"`
	}
	if err := json.Unmarshal(mBody, &modelsResp); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	foundCtx := 0
	for _, m := range modelsResp.Data {
		if m.ID == "agy-1-gemini-4-hydrogen-low" {
			foundCtx = m.ContextLength
			break
		}
	}
	if foundCtx < 128000 {
		t.Fatalf("expected context_length >= 128000 for agy-1-gemini-4-hydrogen-low, got %d", foundCtx)
	}

	// 2. KB ProviderController::test sends max_completion_tokens=50 (or max_tokens=50).
	probeStatus, probeBody := doJSONReq(t, http.MethodPost, h.URL+"/v1/chat/completions", "alice-secret", map[string]any{
		"model":                 "agy-1-gemini-4-hydrogen-low",
		"messages":              []map[string]any{{"role": "user", "content": "Ответь одним словом: ок"}},
		"max_completion_tokens": 50,
	})
	if probeStatus != http.StatusOK {
		t.Fatalf("KB connection test with max_completion_tokens failed: %d %s", probeStatus, probeBody)
	}

	// 3. KB TaskAgent Round 1: sends tools, parallel_tool_calls=false, max_completion_tokens, temperature=0.2,
	// prompt_cache_key="run-342". Worker agy-1 discovers MCP via $HOME/.gemini/config/mcp_config.json and calls read_file.
	kbTools := []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":        "read_file",
				"description": "Read a file from the KB task worktree",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"path": map[string]any{"type": "string"}},
					"required":   []string{"path"},
				},
			},
		},
	}

	r1Status, r1Body := doJSONReq(t, http.MethodPost, h.URL+"/v1/chat/completions", "alice-secret", map[string]any{
		"model": "agy-1-gemini-4-hydrogen-low",
		"messages": []map[string]any{
			{"role": "system", "content": "Ты — инженер КБ. Изучи код через инструменты."},
			{"role": "user", "content": "Принимать команду IndexDocumentText. TRIGGER_MCP_CLIENT_TOOL"},
		},
		"tools":                 kbTools,
		"parallel_tool_calls":   false,
		"max_completion_tokens": 16384,
		"temperature":           0.2,
		"prompt_cache_key":      "run-342",
	})
	if r1Status != http.StatusOK {
		t.Fatalf("KB TaskAgent Round 1 failed: %d %s", r1Status, r1Body)
	}
	var r1Parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   *string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(r1Body, &r1Parsed); err != nil {
		t.Fatalf("decode Round 1 response: %v (%s)", err, r1Body)
	}
	if len(r1Parsed.Choices) != 1 || r1Parsed.Choices[0].FinishReason != "tool_calls" || len(r1Parsed.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("expected finish_reason=tool_calls from agy-1 MCP bridge, got: %s", r1Body)
	}
	tc := r1Parsed.Choices[0].Message.ToolCalls[0]
	if tc.Function.Name != "read_file" || !strings.Contains(tc.Function.Arguments, "IndexDocumentText.php") {
		t.Fatalf("unexpected captured tool call: %+v", tc)
	}

	// 4. KB TaskAgent Round 2: sends assistant message with content=null + tool_calls, and tool result with tool_name.
	r2Status, r2Body := doJSONReq(t, http.MethodPost, h.URL+"/v1/chat/completions", "alice-secret", map[string]any{
		"model": "agy-1-gemini-4-hydrogen-low",
		"messages": []map[string]any{
			{"role": "system", "content": "Ты — инженер КБ. Изучи код через инструменты."},
			{"role": "user", "content": "Принимать команду IndexDocumentText. TRIGGER_MCP_CLIENT_TOOL"},
			{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []map[string]any{
					{
						"id":   tc.ID,
						"type": "function",
						"function": map[string]any{
							"name":      tc.Function.Name,
							"arguments": tc.Function.Arguments,
						},
					},
				},
			},
			{
				"role":         "tool",
				"tool_call_id": tc.ID,
				"tool_name":    "read_file",
				"content":      "<?php final class IndexDocumentText {}",
			},
		},
		"tools":                 kbTools,
		"parallel_tool_calls":   false,
		"max_completion_tokens": 16384,
		"temperature":           0.2,
		"prompt_cache_key":      "run-342",
	})
	if r2Status != http.StatusOK {
		t.Fatalf("KB TaskAgent Round 2 failed: %d %s", r2Status, r2Body)
	}
	if !strings.Contains(string(r2Body), "--dangerously-skip-permissions") {
		t.Fatalf("expected --dangerously-skip-permissions on agy worker with MCP tools, got: %s", r2Body)
	}
	// System prompt must be passed via <system> and not duplicated inside prompt.md (# Conversation Messages).
	if strings.Contains(string(r2Body), "## SYSTEM") {
		t.Fatalf("expected system message not to be duplicated inside prompt.md, got: %s", r2Body)
	}

	// 5. KB Responses API fallback (chat_completions: false) with max_output_tokens & prompt_cache_key.
	respStatus, respBody := doJSONReq(t, http.MethodPost, h.URL+"/v1/responses", "alice-secret", map[string]any{
		"model":        "agy-1-gemini-4-hydrogen-low",
		"instructions": "Отвечай кратко.",
		"input": []map[string]any{
			{"role": "user", "content": "Проверка Responses API из КБ"},
		},
		"max_output_tokens": 1024,
		"temperature":       0.2,
		"prompt_cache_key":  "conv-99",
	})
	if respStatus != http.StatusOK {
		t.Fatalf("KB /v1/responses with max_output_tokens & prompt_cache_key failed: %d %s", respStatus, respBody)
	}
}

// TestKB_OpencodeWorkerTaskAgentAndConnectionProbe verifies the same KB request flow as the
// agy variant (fetch-models context_length, connection probe with max_completion_tokens,
// TaskAgent tools round-trip via gateway MCP with multi-turn tool results, /v1/responses)
// against a published OpenCode worker model. The mock opencode binary reads the remote MCP
// endpoint from OPENCODE_CONFIG_CONTENT, exactly like the real CLI would.
func TestKB_OpencodeWorkerTaskAgentAndConnectionProbe(t *testing.T) {
	const workerToken = "kb-worker-secret"
	t.Setenv("GATEWAY_WORKER_TOKEN", workerToken)

	h := newTestHarness(t, harnessOptions{})
	t.Setenv("GATEWAY_MCP_BASE_URL", h.URL)
	startMockWorkerContainer(t, h, workerToken, "opencode-1", "opencode")

	// Publish opencode-1-claude-sonnet like in KB ("Шлюз / opencode-1-claude-sonnet").
	pubResp := doAdminRequest(t, http.MethodPost, h.URL+"/admin/api/providers/opencode-1/publish", "admin-secret", nil, false, map[string]any{
		"items": []map[string]any{
			{
				"id":             "opencode-1-claude-sonnet",
				"provider_model": "anthropic/claude-sonnet-4-5",
				"display_name":   "Claude Sonnet via OpenCode",
			},
		},
	})
	_ = pubResp.Body.Close()
	if pubResp.StatusCode != http.StatusCreated {
		t.Fatalf("publish opencode-1-claude-sonnet failed: %d", pubResp.StatusCode)
	}

	// 1. KB fetch-models: context_length must not fall back to 8192.
	mStatus, mBody := doJSONReq(t, http.MethodGet, h.URL+"/v1/models", "alice-secret", nil)
	if mStatus != http.StatusOK {
		t.Fatalf("GET /v1/models failed: %d %s", mStatus, mBody)
	}
	var modelsResp struct {
		Data []struct {
			ID            string `json:"id"`
			ContextLength int    `json:"context_length"`
		} `json:"data"`
	}
	if err := json.Unmarshal(mBody, &modelsResp); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	foundCtx := 0
	for _, m := range modelsResp.Data {
		if m.ID == "opencode-1-claude-sonnet" {
			foundCtx = m.ContextLength
			break
		}
	}
	if foundCtx < 128000 {
		t.Fatalf("expected context_length >= 128000 for opencode-1-claude-sonnet, got %d", foundCtx)
	}

	// 2. KB connection probe (ProviderController::test): max_completion_tokens + temperature.
	probeStatus, probeBody := doJSONReq(t, http.MethodPost, h.URL+"/v1/chat/completions", "alice-secret", map[string]any{
		"model":                 "opencode-1-claude-sonnet",
		"messages":              []map[string]any{{"role": "user", "content": "Ответь одним словом: ок"}},
		"max_completion_tokens": 50,
		"temperature":           0.0,
	})
	if probeStatus != http.StatusOK {
		t.Fatalf("KB connection probe via opencode failed: %d %s", probeStatus, probeBody)
	}
	var probeParsed struct {
		Choices []struct {
			Message struct {
				Content *string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(probeBody, &probeParsed); err != nil || len(probeParsed.Choices) != 1 || probeParsed.Choices[0].Message.Content == nil || *probeParsed.Choices[0].Message.Content == "" {
		t.Fatalf("expected non-empty string content from opencode probe (KB extract_content), got: %s", probeBody)
	}
	if !strings.Contains(*probeParsed.Choices[0].Message.Content, "provider=opencode") {
		t.Fatalf("expected opencode mock answer, got: %s", probeBody)
	}

	// 2b. Streaming probe: SSE deltas + [DONE], usage when requested.
	streamStatus, streamBody := doJSONReq(t, http.MethodPost, h.URL+"/v1/chat/completions", "alice-secret", map[string]any{
		"model":                 "opencode-1-claude-sonnet",
		"messages":              []map[string]any{{"role": "user", "content": "Привет"}},
		"stream":                true,
		"stream_options":        map[string]any{"include_usage": true},
		"max_completion_tokens": 1024,
	})
	if streamStatus != http.StatusOK {
		t.Fatalf("KB streaming probe via opencode failed: %d %s", streamStatus, streamBody)
	}
	if !strings.Contains(string(streamBody), "provider=opencode") || !strings.Contains(string(streamBody), "[DONE]") {
		t.Fatalf("expected opencode text delta + [DONE] in SSE, got: %s", streamBody)
	}

	kbTools := []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":        "read_file",
				"description": "Read a file from the KB task worktree",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"path": map[string]any{"type": "string"}},
					"required":   []string{"path"},
				},
			},
		},
	}

	// 3. KB TaskAgent Round 1: client tool must be captured via gateway MCP
	// (the mock opencode reads the MCP endpoint from OPENCODE_CONFIG_CONTENT).
	r1Status, r1Body := doJSONReq(t, http.MethodPost, h.URL+"/v1/chat/completions", "alice-secret", map[string]any{
		"model": "opencode-1-claude-sonnet",
		"messages": []map[string]any{
			{"role": "system", "content": "Ты — инженер КБ. Изучи код через инструменты."},
			{"role": "user", "content": "Принимать команду IndexDocumentText. TRIGGER_MCP_CLIENT_TOOL"},
		},
		"tools":                 kbTools,
		"parallel_tool_calls":   false,
		"max_completion_tokens": 16384,
		"temperature":           0.2,
		"prompt_cache_key":      "run-342",
	})
	if r1Status != http.StatusOK {
		t.Fatalf("KB TaskAgent Round 1 via opencode failed: %d %s", r1Status, r1Body)
	}
	var r1Parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   *string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(r1Body, &r1Parsed); err != nil {
		t.Fatalf("decode Round 1 response: %v (%s)", err, r1Body)
	}
	if len(r1Parsed.Choices) != 1 || r1Parsed.Choices[0].FinishReason != "tool_calls" || len(r1Parsed.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("expected finish_reason=tool_calls from opencode-1 MCP bridge, got: %s", r1Body)
	}
	tc := r1Parsed.Choices[0].Message.ToolCalls[0]
	if tc.Function.Name != "read_file" || !strings.Contains(tc.Function.Arguments, "IndexDocumentText.php") {
		t.Fatalf("unexpected captured tool call: %+v", tc)
	}

	// 4. Round 2: assistant content=null + tool_calls, tool result message (tool_name).
	// KB TaskAgent is stateless (no previous_response_id): each round re-sends the full
	// history in prompt.md, so no --session resume is expected here (resume is exercised
	// via previous_response_id flows); the worker must still run in read-only plan agent.
	r2Status, r2Body := doJSONReq(t, http.MethodPost, h.URL+"/v1/chat/completions", "alice-secret", map[string]any{
		"model": "opencode-1-claude-sonnet",
		"messages": []map[string]any{
			{"role": "system", "content": "Ты — инженер КБ. Изучи код через инструменты."},
			{"role": "user", "content": "Принимать команду IndexDocumentText. TRIGGER_MCP_CLIENT_TOOL"},
			{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []map[string]any{
					{
						"id":   tc.ID,
						"type": "function",
						"function": map[string]any{
							"name":      tc.Function.Name,
							"arguments": tc.Function.Arguments,
						},
					},
				},
			},
			{
				"role":         "tool",
				"tool_call_id": tc.ID,
				"tool_name":    "read_file",
				"content":      "<?php final class IndexDocumentText {}",
			},
		},
		"tools":                 kbTools,
		"parallel_tool_calls":   false,
		"max_completion_tokens": 16384,
		"temperature":           0.2,
		"prompt_cache_key":      "run-342",
	})
	if r2Status != http.StatusOK {
		t.Fatalf("KB TaskAgent Round 2 via opencode failed: %d %s", r2Status, r2Body)
	}
	if !strings.Contains(string(r2Body), "--agent plan") || strings.Contains(string(r2Body), "--session ") {
		t.Fatalf("expected fresh --agent plan stateless round on opencode round 2, got: %s", r2Body)
	}
	if strings.Contains(string(r2Body), "## SYSTEM") {
		t.Fatalf("expected system message not duplicated inside prompt.md, got: %s", r2Body)
	}

	// 5. JSON mode probe (KB json_object): pipeline appends the JSON rule to
	// instructions for non-native providers; opencode passes it via instructions file.
	jsonStatus, jsonBody := doJSONReq(t, http.MethodPost, h.URL+"/v1/chat/completions", "alice-secret", map[string]any{
		"model":           "opencode-1-claude-sonnet",
		"messages":        []map[string]any{{"role": "user", "content": "Верни JSON со статусом"}},
		"response_format": map[string]any{"type": "json_object"},
	})
	if jsonStatus != http.StatusOK {
		t.Fatalf("KB JSON-mode probe via opencode failed: %d %s", jsonStatus, jsonBody)
	}

	// 6. KB Responses API fallback with instructions + max_output_tokens.
	respStatus, respBody := doJSONReq(t, http.MethodPost, h.URL+"/v1/responses", "alice-secret", map[string]any{
		"model":        "opencode-1-claude-sonnet",
		"instructions": "Отвечай кратко.",
		"input": []map[string]any{
			{"role": "user", "content": "Проверка Responses API из КБ"},
		},
		"max_output_tokens": 1024,
		"temperature":       0.2,
		"prompt_cache_key":  "conv-99",
	})
	if respStatus != http.StatusOK {
		t.Fatalf("KB /v1/responses via opencode failed: %d %s", respStatus, respBody)
	}

	// 7. previous_response_id continuation must resume the provider session
	// on the same worker (--session ses_kb_1).
	var respParsed struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(respBody, &respParsed); err != nil || respParsed.ID == "" {
		t.Fatalf("decode /v1/responses continuation id: %v (%s)", err, respBody)
	}
	contStatus, contBody := doJSONReq(t, http.MethodPost, h.URL+"/v1/responses", "alice-secret", map[string]any{
		"model":                "opencode-1-claude-sonnet",
		"previous_response_id": respParsed.ID,
		"input": []map[string]any{
			{"role": "user", "content": "Продолжай"},
		},
		"max_output_tokens": 1024,
		"prompt_cache_key":  "conv-99",
	})
	if contStatus != http.StatusOK {
		t.Fatalf("KB /v1/responses continuation via opencode failed: %d %s", contStatus, contBody)
	}
	if !strings.Contains(string(contBody), "--session ses_kb_1") {
		t.Fatalf("expected --session resume via previous_response_id, got: %s", contBody)
	}
}

// TestKB_StreamingUsageReasoningAndNativeMultiTurnOpenAICompat verifies KB's streaming chat flow
// (stream_options.include_usage=true, reasoning_content round-trip, native multi-turn messages,
// and forwarded generation parameters) when the gateway proxies an OpenAI-compatible model (e.g. DeepSeek / Qwen).
func TestKB_StreamingUsageReasoningAndNativeMultiTurnOpenAICompat(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	type capturedUpstreamReq struct {
		Model             string           `json:"model"`
		Messages          []map[string]any `json:"messages"`
		MaxTokens         int              `json:"max_tokens"`
		Temperature       *float64         `json:"temperature"`
		ParallelToolCalls *bool            `json:"parallel_tool_calls"`
	}
	var (
		mu       sync.Mutex
		captured []capturedUpstreamReq
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   []map[string]any{{"id": "deepseek-v4.1-reasoner"}},
			})
		case "/v1/chat/completions":
			var req capturedUpstreamReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			captured = append(captured, req)
			turn := len(captured)
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			if turn == 1 {
				_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"reasoning_content":"Сначала поищу в КБ."}}]}`+"\n\n")
				_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_kb_1","type":"function","function":{"name":"search","arguments":"{\"query\":\"IndexDocumentText\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}}`+"\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			} else {
				_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"reasoning_content":"Нашёл документ."}}]}`+"\n\n")
				_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"Команда описана в [1]."},"finish_reason":null}]}`+"\n\n")
				_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":210,"completion_tokens":25,"total_tokens":235}}`+"\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}
			if fl != nil {
				fl.Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	db, err := storage.OpenSQLite(ctx, filepath.Join(root, "gw.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()

	enabledTrue := true
	cfg := &config.Config{
		Server:  config.ServerConfig{Listen: "127.0.0.1:0", ReadHeaderTimeoutSeconds: 10},
		Storage: config.StorageConfig{Path: root, SQLitePath: filepath.Join(root, "gw.db"), MaxFileBytes: 10 * 1024 * 1024, QuotaBytes: 50 * 1024 * 1024},
		Limits:  config.LimitsConfig{MaxGlobalProcesses: 4, MaxExecutorProcesses: 4, MaxUserProcesses: 4, MaxQueueSize: 8, MaxFilesPerTask: 10, MaxOutputBytes: 4 * 1024 * 1024},
		Auth: config.AuthConfig{
			Keys: []config.APIKeyConfig{{ID: "k1", OwnerID: "kb", Name: "KB", Key: "kb-token", AllowedModels: []string{"*"}, MaxConcurrent: 4}},
		},
		Models: []config.ModelConfig{{
			ID:             "ds-provider",
			Provider:       "openai_compatible",
			BaseURL:        upstream.URL,
			Model:          "deepseek-v4.1-reasoner",
			Enabled:        &enabledTrue,
			TimeoutSeconds: 30,
			MaxConcurrent:  4,
		}},
	}

	authStore, _ := auth.NewStore(ctx, db, cfg.Auth.Keys)
	fileStore, _ := storage.NewFileStore(db, root, cfg.Storage.MaxFileBytes, cfg.Storage.QuotaBytes, time.Hour)
	sessMgr, _ := session.NewManager(db, root, 10*time.Second, time.Hour, time.Hour, true)
	procMgr := process.NewManager(process.Limits{MaxGlobal: 4, MaxPerExecutor: 4, MaxPerUser: 4, MaxQueueSize: 8, QueueWaitTimeout: 10 * time.Second})
	reg := executor.NewRegistry()
	defaults.RegisterAll(reg, procMgr)
	if err := reg.RegisterModels(cfg.Models); err != nil {
		t.Fatalf("RegisterModels: %v", err)
	}
	poolStore := pools.NewStore(db.SQL())
	toolReg := tools.NewRegistry(fileStore, tools.NewBackendStore(db.SQL()))

	router := api.NewRouter(api.Dependencies{
		Config: cfg, StartedAt: time.Now(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB: db, Auth: authStore, Files: fileStore, Sessions: sessMgr, Registry: reg, Pools: poolStore, Tools: toolReg, ProcMgr: procMgr,
	})
	gw := httptest.NewServer(router)
	defer gw.Close()

	chatTools := []map[string]any{{
		"type": "function",
		"function": map[string]any{
			"name":       "search",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
		},
	}}

	// Round 1: streaming with stream_options.include_usage=true, max_completion_tokens, temperature, parallel_tool_calls=false.
	r1Payload, _ := json.Marshal(map[string]any{
		"model": "ds-provider",
		"messages": []map[string]any{
			{"role": "system", "content": "Отвечай строго по базе знаний."},
			{"role": "user", "content": "Где описана команда IndexDocumentText?"},
		},
		"tools":                 chatTools,
		"parallel_tool_calls":   false,
		"max_completion_tokens": 4096,
		"temperature":           0.2,
		"prompt_cache_key":      "conv-77",
		"stream":                true,
		"stream_options":        map[string]any{"include_usage": true},
	})
	req1, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(r1Payload))
	req1.Header.Set("Authorization", "Bearer kb-token")
	req1.Header.Set("Content-Type", "application/json")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	if resp1.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp1.Body)
		_ = resp1.Body.Close()
		t.Fatalf("streaming Round 1 failed: %d %s", resp1.StatusCode, b)
	}
	frames1 := readSSEFrames(t, resp1.Body)
	_ = resp1.Body.Close()

	var sawReasoning1, sawToolCall1, sawUsage1 bool
	for _, f := range frames1 {
		if strings.Contains(f.Data, `"reasoning_content":"Сначала поищу в КБ."`) {
			sawReasoning1 = true
		}
		if strings.Contains(f.Data, `"name":"search"`) {
			sawToolCall1 = true
		}
		if strings.Contains(f.Data, `"prompt_tokens":120`) {
			sawUsage1 = true
		}
	}
	if !sawReasoning1 || !sawToolCall1 || !sawUsage1 {
		t.Fatalf("expected reasoning_content, tool_calls, and usage in SSE stream, got frames=%+v", frames1)
	}

	// Round 2: KB sends reasoning_content + tool_calls + tool result back to /v1/chat/completions.
	r2Status, r2Body := doJSONReq(t, http.MethodPost, gw.URL+"/v1/chat/completions", "kb-token", map[string]any{
		"model": "ds-provider",
		"messages": []map[string]any{
			{"role": "system", "content": "Отвечай строго по базе знаний."},
			{"role": "user", "content": "Где описана команда IndexDocumentText?"},
			{
				"role":              "assistant",
				"content":           nil,
				"reasoning_content": "Сначала поищу в КБ.",
				"tool_calls": []map[string]any{{
					"id":   "call_kb_1",
					"type": "function",
					"function": map[string]any{
						"name":      "search",
						"arguments": `{"query":"IndexDocumentText"}`,
					},
				}},
			},
			{
				"role":         "tool",
				"tool_call_id": "call_kb_1",
				"content":      "[1] Документация: IndexDocumentText индексирует текст документа.",
			},
		},
		"tools":                 chatTools,
		"parallel_tool_calls":   false,
		"max_completion_tokens": 4096,
		"temperature":           0.2,
		"prompt_cache_key":      "conv-77",
	})
	if r2Status != http.StatusOK {
		t.Fatalf("Round 2 failed: %d %s", r2Status, r2Body)
	}
	if !strings.Contains(string(r2Body), `"reasoning_content":"Нашёл документ."`) || !strings.Contains(string(r2Body), "Команда описана в [1].") {
		t.Fatalf("expected reasoning_content and answer in Round 2 JSON response, got: %s", r2Body)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 2 {
		t.Fatalf("expected 2 upstream requests, got %d", len(captured))
	}
	up2 := captured[1]
	if up2.MaxTokens != 4096 || up2.Temperature == nil || *up2.Temperature != 0.2 || up2.ParallelToolCalls == nil || *up2.ParallelToolCalls != false {
		t.Fatalf("expected max_tokens=4096, temperature=0.2, parallel_tool_calls=false forwarded upstream, got %+v", up2)
	}
	if len(up2.Messages) != 4 {
		t.Fatalf("expected 4 native messages [system, user, assistant, tool] forwarded upstream (not flattened prompt.md), got %d: %+v", len(up2.Messages), up2.Messages)
	}
	if up2.Messages[2]["role"] != "assistant" || up2.Messages[2]["reasoning_content"] != "Сначала поищу в КБ." {
		t.Fatalf("expected assistant message with reasoning_content preserved for DeepSeek, got %+v", up2.Messages[2])
	}
	if up2.Messages[3]["role"] != "tool" || up2.Messages[3]["tool_call_id"] != "call_kb_1" {
		t.Fatalf("expected native tool message with tool_call_id=call_kb_1, got %+v", up2.Messages[3])
	}
}
