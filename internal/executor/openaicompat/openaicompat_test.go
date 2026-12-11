package openaicompat_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"cli-ai-gateway/internal/config"
	"cli-ai-gateway/internal/executor"
	"cli-ai-gateway/internal/executor/openaicompat"
)

func TestOpenAICompatListModelsAndStreamingToolCalls(t *testing.T) {
	ctx := context.Background()

	var sawToolRole bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   []map[string]any{{"id": "Qwen4-35B-A3B"}},
			})
		case "/v1/chat/completions":
			var req struct {
				Messages []map[string]any `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			for _, m := range req.Messages {
				if m["role"] == "tool" {
					sawToolRole = true
				}
			}

			w.Header().Set("Content-Type", "text/event-stream")
			if !sawToolRole {
				// Round 1: stream incremental tool_calls deltas.
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"web_search\",\"arguments\":\"{\\\"query\\\":\\\"\"}}]}}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"Go 1.24\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			// Round 2: stream final answer after receiving native role=tool message.
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Go 1.24 was released in Feb 2025.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":10,\"total_tokens\":60}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	exec := openaicompat.New(config.ModelConfig{
		ID:       "qwen4",
		Provider: "openai_compatible",
		BaseURL:  srv.URL,
		Model:    "Qwen4-35B-A3B",
	})

	if err := exec.Check(ctx); err != nil {
		t.Fatalf("Check: %v", err)
	}
	models, _, err := exec.ListModels(ctx)
	if err != nil || len(models) != 1 || models[0].ID != "Qwen4-35B-A3B" {
		t.Fatalf("ListModels unexpected: %+v err=%v", models, err)
	}

	// Round 1
	res1, err := exec.Execute(ctx, executor.ExecuteRequest{
		RunID:  "run_1",
		Model:  "qwen4",
		Prompt: "When was Go 1.24 released?",
		Tools:  []executor.ToolDefinition{{Name: "web_search", Description: "Search web"}},
	}, nil)
	if err != nil {
		t.Fatalf("Round 1 Execute: %v", err)
	}
	if res1.FinishReason != "tool_calls" || len(res1.ToolCalls) != 1 || res1.ToolCalls[0].Name != "web_search" || res1.ToolCalls[0].Arguments != `{"query":"Go 1.24"}` {
		t.Fatalf("Round 1 unexpected tool_calls: %+v", res1)
	}

	// Round 2 with native ToolHistory
	res2, err := exec.Execute(ctx, executor.ExecuteRequest{
		RunID:  "run_1",
		Model:  "qwen4",
		Prompt: "When was Go 1.24 released?",
		ToolHistory: []executor.ToolTurn{{
			ToolCalls: res1.ToolCalls,
			Results:   []executor.ToolCallResult{{CallID: "call_1", Name: "web_search", Output: "Go 1.24 released Feb 2025"}},
		}},
	}, nil)
	if err != nil {
		t.Fatalf("Round 2 Execute: %v", err)
	}
	if !sawToolRole || res2.Answer != "Go 1.24 was released in Feb 2025." || res2.Usage.TotalTokens != 60 {
		t.Fatalf("Round 2 unexpected: sawToolRole=%v res=%+v", sawToolRole, res2)
	}
}

func TestOpenRouterProviderSendsTokenToV1BasePath(t *testing.T) {
	ctx := context.Background()

	var sawPath, sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawPath = r.URL.Path
		sawAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": "hello from routerai"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 4, "total_tokens": 7},
		})
	}))
	defer srv.Close()

	exec := openaicompat.New(config.ModelConfig{
		ID:       "openrouter",
		Provider: "openrouter",
		BaseURL:  srv.URL + "/api/v1",
		Model:    "some/model",
		Env:      map[string]string{"OPENROUTER_API_KEY": "test-token"},
	})
	if exec.Name() != "openrouter" {
		t.Fatalf("expected provider name openrouter, got %q", exec.Name())
	}

	res, err := exec.Execute(ctx, executor.ExecuteRequest{
		RunID:         "run_routerai",
		Model:         "openrouter",
		ProviderModel: "some/model",
		Prompt:        "hi",
	}, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if sawPath != "/api/v1/chat/completions" {
		t.Fatalf("expected path /api/v1/chat/completions, got %q", sawPath)
	}
	if sawAuth != "Bearer test-token" {
		t.Fatalf("expected Authorization Bearer test-token, got %q", sawAuth)
	}
	if res.Answer != "hello from routerai" {
		t.Fatalf("unexpected answer: %+v", res)
	}
}

func TestPathStyleBaseURLAppendsResourceWithoutV1(t *testing.T) {
	ctx := context.Background()

	var sawPath, sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawPath = r.URL.Path
		sawAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": "hello from endpoint"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 4, "total_tokens": 7},
		})
	}))
	defer srv.Close()

	exec := openaicompat.New(config.ModelConfig{
		ID:       "qwen4-serverless",
		Provider: "openai_compatible",
		BaseURL:  srv.URL + "/qwen4-vast",
		Model:    "qwen4-35b-a3b",
		Env:      map[string]string{"OPENAI_API_KEY": "test-token"},
	})

	res, err := exec.Execute(ctx, executor.ExecuteRequest{
		RunID:         "run_pathstyle",
		Model:         "qwen4-serverless",
		ProviderModel: "qwen4-35b-a3b",
		Prompt:        "hi",
	}, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if sawPath != "/qwen4-vast/chat/completions" {
		t.Fatalf("expected path /qwen4-vast/chat/completions, got %q", sawPath)
	}
	if sawAuth != "Bearer test-token" {
		t.Fatalf("expected Authorization Bearer test-token, got %q", sawAuth)
	}
	if res.Answer != "hello from endpoint" {
		t.Fatalf("unexpected answer: %+v", res)
	}
}
