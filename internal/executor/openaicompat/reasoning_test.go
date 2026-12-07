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

// reasoningServer streams reasoning_content with a tool call and records the assistant message of the next round.
func reasoningServer(t *testing.T, assistant *map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, m := range req.Messages {
			if m["role"] == "assistant" {
				*assistant = m
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				return
			}
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"Need to \"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"search.\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"web_search\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

func runTwoRounds(t *testing.T, model string, assistant *map[string]any) executor.ExecuteResult {
	t.Helper()
	ctx := context.Background()
	srv := reasoningServer(t, assistant)
	t.Cleanup(srv.Close)
	exec := openaicompat.New(config.ModelConfig{ID: "m", Provider: "openai_compatible", BaseURL: srv.URL, Model: model})
	req := executor.ExecuteRequest{RunID: "run_1", Prompt: "q", Tools: []executor.ToolDefinition{{Name: "web_search"}}}

	res1, err := exec.Execute(ctx, req, nil)
	if err != nil {
		t.Fatalf("round 1: %v", err)
	}
	req.ToolHistory = []executor.ToolTurn{{
		AssistantText: res1.Answer,
		Reasoning:     res1.Reasoning,
		ToolCalls:     res1.ToolCalls,
		Results:       []executor.ToolCallResult{{CallID: "call_1", Name: "web_search", Output: "found"}},
	}}
	if _, err := exec.Execute(ctx, req, nil); err != nil {
		t.Fatalf("round 2: %v", err)
	}
	return res1
}

func TestOpenAICompatSendsReasoningBackForDeepSeekAndKimi(t *testing.T) {
	for _, model := range []string{"DeepSeek V4 Flash", "Kimi K2.7 Code"} {
		var assistant map[string]any
		res1 := runTwoRounds(t, model, &assistant)
		if res1.Reasoning != "Need to search." {
			t.Fatalf("%s: reasoning = %q", model, res1.Reasoning)
		}
		if assistant["reasoning_content"] != "Need to search." {
			t.Fatalf("%s: assistant message without reasoning_content: %v", model, assistant)
		}
	}
}

func TestOpenAICompatKeepsReasoningOutOfOtherModels(t *testing.T) {
	var assistant map[string]any
	runTwoRounds(t, "Qwen3.8 27B", &assistant)
	if _, ok := assistant["reasoning_content"]; ok {
		t.Fatalf("reasoning_content sent to a model without interleaved reasoning: %v", assistant)
	}
}
