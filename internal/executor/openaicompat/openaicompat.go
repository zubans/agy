package openaicompat

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"cli-ai-gateway/internal/config"
	"cli-ai-gateway/internal/executor"
	"cli-ai-gateway/internal/wake"
)

// Executor adapts any OpenAI-compatible HTTP server (llama.cpp llama-server, vLLM, LM Studio, OpenAI API).
type Executor struct {
	cfg        config.ModelConfig
	httpClient *http.Client
}

// New creates an OpenAI-compatible HTTP API adapter.
func New(cfg config.ModelConfig) *Executor {
	return &Executor{
		cfg: cfg,
		httpClient: &http.Client{
			Transport: &http.Transport{
				ResponseHeaderTimeout: 60 * time.Second,
			},
		},
	}
}

func (e *Executor) Name() string {
	if p := strings.TrimSpace(e.cfg.Provider); p != "" {
		return p
	}
	return "openai_compatible"
}

func (e *Executor) Capabilities() executor.Capabilities {
	return executor.Capabilities{
		Streaming:        true,
		SessionResume:    false,
		ModelSelection:   true,
		FileInput:        true,
		ImageIn:          true,
		Tools:            true,
		SupportedFormats: []string{"markdown", "text", "image"},
		TokenUsage:       true,
	}
}

func (e *Executor) endpoint(path string) string {
	base := strings.TrimRight(strings.TrimSpace(e.cfg.BaseURL), "/")
	if u, err := url.Parse(base); err == nil && u.Path != "" && u.Path != "/" {
		// Base already carries an API prefix ("/v1", "/api/v1", or a
		// path-style endpoint segment such as "/<endpoint>"): append the
		// resource path without its "/v1" segment.
		return base + strings.TrimPrefix(path, "/v1")
	}
	return base + path
}

func (e *Executor) apiKey() string {
	if e.cfg.Env != nil {
		for _, k := range []string{"OPENROUTER_API_KEY", "ROUTERAI_API_KEY", "OPENAI_API_KEY", "API_KEY"} {
			if v := strings.TrimSpace(e.cfg.Env[k]); v != "" {
				return v
			}
		}
	}
	return ""
}

func (e *Executor) Check(ctx context.Context) error {
	probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, e.endpoint("/v1/models"), nil)
	if err != nil {
		return err
	}
	if key := e.apiKey(); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("openai_compatible unreachable at %s: %w", e.cfg.BaseURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("openai_compatible /v1/models returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// ListModels fetches available models from GET /v1/models.
func (e *Executor) ListModels(ctx context.Context) ([]executor.ModelDescriptor, string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, e.endpoint("/v1/models"), nil)
	if err != nil {
		return nil, "openai_models", err
	}
	if key := e.apiKey(); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		if e.cfg.Model != "" {
			return []executor.ModelDescriptor{{ID: e.cfg.Model, Name: e.cfg.Model, Default: true}}, "configured", err
		}
		return nil, "openai_models", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "openai_models", fmt.Errorf("GET /v1/models returned HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Name  string `json:"name"`
			Model string `json:"model"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&payload); err != nil {
		return nil, "openai_models", err
	}

	seen := make(map[string]struct{})
	var out []executor.ModelDescriptor
	add := func(id string, isDef bool) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, executor.ModelDescriptor{ID: id, Name: id, Default: isDef})
	}
	if e.cfg.Model != "" {
		add(e.cfg.Model, true)
	}
	for _, m := range payload.Data {
		add(m.ID, len(out) == 0)
	}
	for _, m := range payload.Models {
		if m.Name != "" {
			add(m.Name, len(out) == 0)
		} else {
			add(m.Model, len(out) == 0)
		}
	}
	return out, "openai_models", nil
}

func (e *Executor) Execute(ctx context.Context, req executor.ExecuteRequest, emit executor.EventHandler) (executor.ExecuteResult, error) {
	// Wake the backing instance first when wake management is configured
	// for this backend; a no-op for ordinary always-on providers.
	releaseWake, wakeErr := wake.Default.Ensure(ctx, e.cfg.BaseURL)
	if wakeErr != nil {
		execErr := &executor.ExecError{
			Kind:    executor.ErrExecution,
			Code:    "wake_failed",
			Message: wakeErr.Error(),
			Cause:   wakeErr,
		}
		return executor.ExecuteResult{Status: "failed", ExitCode: -1, Error: execErr}, execErr
	}
	defer releaseWake()

	modelName := strings.TrimSpace(req.ProviderModel)
	if modelName == "" {
		modelName = strings.TrimSpace(e.cfg.Model)
	}
	if modelName == "" {
		if models, _, mErr := e.ListModels(ctx); mErr == nil && len(models) > 0 {
			modelName = models[0].ID
		}
	}

	messages, err := e.buildMessages(req, executor.ProfileFor(modelName))
	if err != nil {
		execErr := &executor.ExecError{
			Kind:    executor.ErrExecution,
			Code:    "file_read_error",
			Message: err.Error(),
			Cause:   err,
		}
		return executor.ExecuteResult{Status: "failed", ExitCode: -1, Error: execErr}, execErr
	}

	payload := map[string]any{
		"messages": messages,
		"stream":   true,
	}
	if modelName != "" {
		payload["model"] = modelName
	}
	if len(req.Tools) > 0 {
		oaiTools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.Parameters
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			oaiTools = append(oaiTools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  params,
				},
			})
		}
		payload["tools"] = oaiTools
		if req.ToolChoice != nil {
			payload["tool_choice"] = req.ToolChoice
		}
		if req.Generation.ParallelToolCalls != nil {
			payload["parallel_tool_calls"] = *req.Generation.ParallelToolCalls
		}
	}
	if req.Generation.MaxTokens > 0 {
		payload["max_tokens"] = req.Generation.MaxTokens
	}
	if req.Generation.Temperature != nil {
		payload["temperature"] = *req.Generation.Temperature
	}
	if req.Generation.TopP != nil {
		payload["top_p"] = *req.Generation.TopP
	}
	if len(req.Generation.Stop) > 0 {
		payload["stop"] = req.Generation.Stop
	}
	if len(req.Generation.ResponseFormat) > 0 {
		payload["response_format"] = req.Generation.ResponseFormat
	}
	if req.Generation.ReasoningEffort != "" {
		payload["reasoning_effort"] = req.Generation.ReasoningEffort
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return executor.ExecuteResult{Status: "failed", ExitCode: -1}, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint("/v1/chat/completions"), bytes.NewReader(bodyBytes))
	if err != nil {
		return executor.ExecuteResult{Status: "failed", ExitCode: -1}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if key := e.apiKey(); key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := e.httpClient.Do(httpReq)
	if err != nil {
		execErr := classifyHTTPErr(err)
		if emit != nil {
			_ = emit(executor.Event{Type: executor.EventError, Text: execErr.Message, Timestamp: time.Now()})
		}
		return executor.ExecuteResult{Status: statusFromKind(execErr.Kind), ExitCode: -1, Error: execErr}, execErr
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		bodyText := strings.TrimSpace(string(snippet))
		execErr := &executor.ExecError{
			Kind:    executor.ErrExecution,
			Code:    "openai_compat_error",
			Message: fmt.Sprintf("openai_compatible returned HTTP %d: %s", resp.StatusCode, bodyText),
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			execErr.Kind = executor.ErrRateLimit
			execErr.Code = "rate_limited"
			if d, src := executor.ParseCooldown(bodyText, resp.Header, 0); d > 0 && src == "parsed" {
				execErr.RetryAfterSeconds = int64(math.Ceil(d.Seconds()))
				execErr.CooldownSource = src
			}
		} else if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			execErr.Kind = executor.ErrAuth
			execErr.Code = "auth_error"
		} else if resp.StatusCode >= 500 {
			execErr.Kind = executor.ErrUnavailable
			execErr.Code = "executor_unavailable"
		}
		if emit != nil {
			_ = emit(executor.Event{Type: executor.EventError, Text: execErr.Message, Timestamp: time.Now()})
		}
		return executor.ExecuteResult{Status: "failed", ExitCode: -1, Error: execErr}, execErr
	}

	if emit != nil {
		if err := emit(executor.Event{Type: executor.EventStarted, Timestamp: time.Now()}); err != nil {
			return executor.ExecuteResult{Status: "failed"}, err
		}
	}

	// Support non-streaming JSON response gracefully if server ignored stream:true.
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		return e.parseNonStreamingResponse(resp.Body, emit)
	}

	return e.parseSSEStream(ctx, resp.Body, req.Settings.MaxOutputBytes, emit)
}

func (e *Executor) parseNonStreamingResponse(body io.Reader, emit executor.EventHandler) (executor.ExecuteResult, error) {
	raw, err := io.ReadAll(io.LimitReader(body, 16*1024*1024))
	if err != nil {
		return executor.ExecuteResult{Status: "failed", ExitCode: -1}, err
	}
	var parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return executor.ExecuteResult{Status: "failed", ExitCode: -1}, fmt.Errorf("decode chat completion: %w", err)
	}

	var answer, reasoning string
	var toolCalls []executor.ToolCall
	if len(parsed.Choices) > 0 {
		ch := parsed.Choices[0]
		answer = ch.Message.Content
		reasoning = firstNonEmpty(ch.Message.ReasoningContent, ch.Message.Reasoning)
		if reasoning != "" && emit != nil {
			_ = emit(executor.Event{Type: executor.EventReasoningDelta, Text: reasoning, Timestamp: time.Now()})
		}
		if answer != "" && emit != nil {
			_ = emit(executor.Event{Type: executor.EventTextDelta, Text: answer, Timestamp: time.Now()})
		}
		for _, tc := range ch.Message.ToolCalls {
			id := strings.TrimSpace(tc.ID)
			if id == "" {
				id = randomCallID()
			}
			args := strings.TrimSpace(tc.Function.Arguments)
			if args == "" {
				args = "{}"
			}
			toolCalls = append(toolCalls, executor.ToolCall{ID: id, Name: tc.Function.Name, Arguments: args})
		}
	}
	usage := executor.Usage{
		InputTokens:  parsed.Usage.PromptTokens,
		OutputTokens: parsed.Usage.CompletionTokens,
		TotalTokens:  parsed.Usage.TotalTokens,
		Available:    parsed.Usage.PromptTokens > 0 || parsed.Usage.CompletionTokens > 0,
	}
	if emit != nil {
		_ = emit(executor.Event{Type: executor.EventCompleted, Usage: &usage, Timestamp: time.Now()})
	}
	finishReason := "stop"
	if len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}
	return executor.ExecuteResult{
		Answer:       answer,
		Reasoning:    reasoning,
		Status:       "completed",
		FinishReason: finishReason,
		ToolCalls:    toolCalls,
		Usage:        usage,
	}, nil
}

func (e *Executor) parseSSEStream(_ context.Context, body io.Reader, maxOut int64, emit executor.EventHandler) (executor.ExecuteResult, error) {
	if maxOut <= 0 {
		maxOut = 16 * 1024 * 1024
	}
	type tcAcc struct {
		id   string
		name string
		args strings.Builder
	}
	var (
		answer    strings.Builder
		reasoning strings.Builder
		usage     executor.Usage
		tcByIdx   = make(map[int]*tcAcc)
		totalRead int64
	)

	br := bufio.NewReaderSize(body, 64*1024)
	var lineBuf []byte
	for {
		frag, readErr := br.ReadSlice('\n')
		totalRead += int64(len(frag))
		if totalRead > maxOut {
			execErr := &executor.ExecError{
				Kind:    executor.ErrExecution,
				Code:    "output_limit_exceeded",
				Message: "openai_compatible response exceeded output limit",
			}
			return executor.ExecuteResult{Status: "failed", Error: execErr}, execErr
		}
		lineBuf = append(lineBuf, frag...)
		if readErr == nil || errors.Is(readErr, io.EOF) {
			line := strings.TrimSpace(string(lineBuf))
			lineBuf = lineBuf[:0]
			if strings.HasPrefix(line, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if data != "" && data != "[DONE]" {
					var chunk oaiStreamChunk
					if json.Unmarshal([]byte(data), &chunk) == nil {
						if chunk.Usage != nil {
							usage = executor.Usage{
								InputTokens:  chunk.Usage.PromptTokens,
								OutputTokens: chunk.Usage.CompletionTokens,
								TotalTokens:  chunk.Usage.TotalTokens,
								Available:    chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0,
							}
						}
						if len(chunk.Choices) > 0 {
							delta := chunk.Choices[0].Delta
							if rChunk := firstNonEmpty(delta.ReasoningContent, delta.Reasoning); rChunk != "" {
								reasoning.WriteString(rChunk)
								if emit != nil {
									if cbErr := emit(executor.Event{
										Type:      executor.EventReasoningDelta,
										Text:      rChunk,
										RawType:   "openai_chunk",
										Timestamp: time.Now(),
									}); cbErr != nil {
										return executor.ExecuteResult{Status: "failed"}, cbErr
									}
								}
							}
							if delta.Content != "" {
								answer.WriteString(delta.Content)
								if emit != nil {
									if cbErr := emit(executor.Event{
										Type:      executor.EventTextDelta,
										Text:      delta.Content,
										RawType:   "openai_chunk",
										Timestamp: time.Now(),
									}); cbErr != nil {
										return executor.ExecuteResult{Status: "failed"}, cbErr
									}
								}
							}
							for _, dtc := range delta.ToolCalls {
								acc, ok := tcByIdx[dtc.Index]
								if !ok {
									acc = &tcAcc{}
									tcByIdx[dtc.Index] = acc
								}
								if dtc.ID != "" {
									acc.id = dtc.ID
								}
								if dtc.Function.Name != "" {
									acc.name += dtc.Function.Name
								}
								if dtc.Function.Arguments != "" {
									acc.args.WriteString(dtc.Function.Arguments)
								}
							}
						}
					}
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			continue
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		execErr := classifyHTTPErr(readErr)
		return executor.ExecuteResult{Status: statusFromKind(execErr.Kind), Error: execErr}, execErr
	}

	var toolCalls []executor.ToolCall
	if len(tcByIdx) > 0 {
		indices := make([]int, 0, len(tcByIdx))
		for idx := range tcByIdx {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			acc := tcByIdx[idx]
			if strings.TrimSpace(acc.name) == "" {
				continue
			}
			id := acc.id
			if id == "" {
				id = randomCallID()
			}
			args := strings.TrimSpace(acc.args.String())
			if args == "" {
				args = "{}"
			}
			toolCalls = append(toolCalls, executor.ToolCall{
				ID:        id,
				Name:      acc.name,
				Arguments: args,
			})
		}
	}

	if emit != nil {
		if err := emit(executor.Event{
			Type:      executor.EventCompleted,
			Usage:     &usage,
			Timestamp: time.Now(),
		}); err != nil {
			return executor.ExecuteResult{Status: "failed"}, err
		}
	}

	finishReason := "stop"
	if len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}
	return executor.ExecuteResult{
		Answer:       answer.String(),
		Reasoning:    reasoning.String(),
		Status:       "completed",
		FinishReason: finishReason,
		ToolCalls:    toolCalls,
		Usage:        usage,
	}, nil
}

func canUseNativeChatMessages(req executor.ExecuteRequest) bool {
	if len(req.Messages) == 0 {
		return false
	}
	for _, f := range req.Files {
		if f.RelativePath == req.Session.HistoryFile {
			continue
		}
		if f.RelativePath == "./input/prompt.md" && f.ID == "" {
			continue
		}
		if f.MediaKind == "image" || f.MediaKind == "audio" {
			continue
		}
		return false
	}
	return true
}

func (e *Executor) buildMessages(req executor.ExecuteRequest, profile executor.ModelProfile) ([]map[string]any, error) {
	if canUseNativeChatMessages(req) {
		return e.buildNativeChatMessages(req, profile)
	}
	var msgs []map[string]any
	if req.Instructions != "" {
		msgs = append(msgs, map[string]any{
			"role":    "system",
			"content": req.Instructions,
		})
	}

	var userText strings.Builder
	var imageParts []map[string]any

	if req.Session.HistoryFile != "" {
		data, err := executor.ReadWorkDirFile(req.WorkDir, req.Session.HistoryFile)
		if err != nil {
			return nil, fmt.Errorf("read history context: %w", err)
		}
		userText.WriteString("<conversation_context>\n")
		userText.Write(data)
		userText.WriteString("\n</conversation_context>\n\n")
	}

	for _, f := range req.Files {
		if f.RelativePath == req.Session.HistoryFile {
			continue
		}
		data, err := executor.ReadWorkDirFile(req.WorkDir, f.RelativePath)
		if err != nil {
			return nil, fmt.Errorf("read file %s: %w", f.Name, err)
		}
		switch f.MediaKind {
		case "image":
			ct := f.ContentType
			if ct == "" {
				ct = "image/png"
			}
			imageParts = append(imageParts, map[string]any{
				"type": "image_url",
				"image_url": map[string]any{
					"url": "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data),
				},
			})
			userText.WriteString(fmt.Sprintf("<attached_image file_id=%q name=%q content_type=%q/>\n\n", f.ID, f.Name, ct))
		case "audio":
			userText.WriteString(fmt.Sprintf("<attached_audio file_id=%q name=%q content_type=%q bytes=%d/>\n\n", f.ID, f.Name, f.ContentType, f.Size))
		default:
			userText.WriteString(fmt.Sprintf("<input_file file_id=%q name=%q>\n", f.ID, f.Name))
			userText.Write(data)
			userText.WriteString("\n</input_file>\n\n")
		}
	}

	if req.Prompt != "" {
		userText.WriteString(req.Prompt)
	}

	txt := strings.TrimSpace(userText.String())
	if len(imageParts) > 0 {
		parts := make([]map[string]any, 0, 1+len(imageParts))
		if txt != "" {
			parts = append(parts, map[string]any{"type": "text", "text": txt})
		}
		parts = append(parts, imageParts...)
		msgs = append(msgs, map[string]any{"role": "user", "content": parts})
	} else {
		msgs = append(msgs, map[string]any{"role": "user", "content": txt})
	}

	// Append native multi-turn tool call history when running inside the server tool loop.
	msgs = appendToolHistory(msgs, req.ToolHistory, profile)
	return msgs, nil
}

func (e *Executor) buildNativeChatMessages(req executor.ExecuteRequest, profile executor.ModelProfile) ([]map[string]any, error) {
	var msgs []map[string]any
	if req.Instructions != "" {
		msgs = append(msgs, map[string]any{
			"role":    "system",
			"content": req.Instructions,
		})
	}

	var historyPrefix string
	if req.Session.HistoryFile != "" {
		data, err := executor.ReadWorkDirFile(req.WorkDir, req.Session.HistoryFile)
		if err != nil {
			return nil, fmt.Errorf("read history context: %w", err)
		}
		historyPrefix = "<conversation_context>\n" + string(data) + "\n</conversation_context>\n\n"
	}

	var imageParts []map[string]any
	var mediaNotes strings.Builder
	for _, f := range req.Files {
		if f.RelativePath == req.Session.HistoryFile || (f.RelativePath == "./input/prompt.md" && f.ID == "") {
			continue
		}
		data, err := executor.ReadWorkDirFile(req.WorkDir, f.RelativePath)
		if err != nil {
			return nil, fmt.Errorf("read file %s: %w", f.Name, err)
		}
		switch f.MediaKind {
		case "image":
			ct := f.ContentType
			if ct == "" {
				ct = "image/png"
			}
			imageParts = append(imageParts, map[string]any{
				"type": "image_url",
				"image_url": map[string]any{
					"url": "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data),
				},
			})
			mediaNotes.WriteString(fmt.Sprintf("<attached_image file_id=%q name=%q content_type=%q/>\n\n", f.ID, f.Name, ct))
		case "audio":
			mediaNotes.WriteString(fmt.Sprintf("<attached_audio file_id=%q name=%q content_type=%q bytes=%d/>\n\n", f.ID, f.Name, f.ContentType, f.Size))
		}
	}

	lastUserIdx := -1
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			lastUserIdx = i
			break
		}
	}

	usedHistory := false
	for i, m := range req.Messages {
		switch m.Role {
		case "assistant":
			aMsg := map[string]any{
				"role":    "assistant",
				"content": m.Content,
			}
			if len(m.ToolCalls) > 0 {
				tcArr := make([]map[string]any, 0, len(m.ToolCalls))
				for _, tc := range m.ToolCalls {
					args := strings.TrimSpace(tc.Arguments)
					if args == "" {
						args = "{}"
					}
					tcArr = append(tcArr, map[string]any{
						"id":   tc.ID,
						"type": "function",
						"function": map[string]any{
							"name":      tc.Name,
							"arguments": args,
						},
					})
				}
				aMsg["tool_calls"] = tcArr
			}
			if profile.InterleavedReasoning {
				aMsg["reasoning_content"] = m.Reasoning
			}
			msgs = append(msgs, aMsg)
		case "tool":
			tMsg := map[string]any{
				"role":         "tool",
				"tool_call_id": m.ToolCallID,
				"content":      m.Content,
			}
			if m.Name != "" {
				tMsg["name"] = m.Name
			}
			msgs = append(msgs, tMsg)
		default:
			txt := m.Content
			if historyPrefix != "" && !usedHistory {
				txt = historyPrefix + txt
				usedHistory = true
			}
			if i == lastUserIdx {
				if mediaNotes.Len() > 0 {
					txt = mediaNotes.String() + txt
				}
				if req.Prompt != "" {
					if txt != "" {
						txt += "\n\n" + req.Prompt
					} else {
						txt = req.Prompt
					}
				}
				if len(imageParts) > 0 {
					parts := make([]map[string]any, 0, 1+len(imageParts))
					if strings.TrimSpace(txt) != "" {
						parts = append(parts, map[string]any{"type": "text", "text": txt})
					}
					parts = append(parts, imageParts...)
					msgs = append(msgs, map[string]any{"role": "user", "content": parts})
					continue
				}
			}
			msgs = append(msgs, map[string]any{"role": "user", "content": txt})
		}
	}

	if lastUserIdx < 0 && (req.Prompt != "" || len(imageParts) > 0 || mediaNotes.Len() > 0) {
		txt := strings.TrimSpace(historyPrefix + mediaNotes.String() + req.Prompt)
		if len(imageParts) > 0 {
			parts := make([]map[string]any, 0, 1+len(imageParts))
			if txt != "" {
				parts = append(parts, map[string]any{"type": "text", "text": txt})
			}
			parts = append(parts, imageParts...)
			msgs = append(msgs, map[string]any{"role": "user", "content": parts})
		} else {
			msgs = append(msgs, map[string]any{"role": "user", "content": txt})
		}
	}

	msgs = appendToolHistory(msgs, req.ToolHistory, profile)
	return msgs, nil
}

func appendToolHistory(msgs []map[string]any, history []executor.ToolTurn, profile executor.ModelProfile) []map[string]any {
	for _, turn := range history {
		tcArr := make([]map[string]any, 0, len(turn.ToolCalls))
		for _, tc := range turn.ToolCalls {
			tcArr = append(tcArr, map[string]any{
				"id":   tc.ID,
				"type": "function",
				"function": map[string]any{
					"name":      tc.Name,
					"arguments": tc.Arguments,
				},
			})
		}
		assistantMsg := map[string]any{
			"role":       "assistant",
			"tool_calls": tcArr,
		}
		if turn.AssistantText != "" {
			assistantMsg["content"] = turn.AssistantText
		} else {
			assistantMsg["content"] = ""
		}
		if profile.InterleavedReasoning {
			assistantMsg["reasoning_content"] = turn.Reasoning
		}
		msgs = append(msgs, assistantMsg)

		for _, tr := range turn.Results {
			msgs = append(msgs, map[string]any{
				"role":         "tool",
				"tool_call_id": tr.CallID,
				"name":         tr.Name,
				"content":      tr.Output,
			})
		}
	}
	return msgs
}

func classifyHTTPErr(err error) *executor.ExecError {
	if errors.Is(err, context.DeadlineExceeded) {
		return &executor.ExecError{Kind: executor.ErrTimeout, Code: "openai_compat_timeout", Message: "openai_compatible request timed out", Cause: err}
	}
	if errors.Is(err, context.Canceled) {
		return &executor.ExecError{Kind: executor.ErrCancelled, Code: "request_cancelled", Message: "request cancelled", Cause: err}
	}
	return &executor.ExecError{Kind: executor.ErrUnavailable, Code: "openai_compat_unavailable", Message: fmt.Sprintf("openai_compatible connection error: %v", err), Cause: err}
}

func statusFromKind(k executor.ErrorKind) string {
	switch k {
	case executor.ErrTimeout:
		return "timed_out"
	case executor.ErrCancelled:
		return "cancelled"
	default:
		return "failed"
	}
}

// firstNonEmpty picks the reasoning field: DeepSeek and Kimi send reasoning_content, vLLM and Ollama's
// OpenAI endpoint send reasoning.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func randomCallID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "call_" + hex.EncodeToString(b[:])
}

type oaiStreamChunk struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
		TotalTokens      int64 `json:"total_tokens"`
	} `json:"usage"`
}
