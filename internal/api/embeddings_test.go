package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cli-ai-gateway/internal/config"
	"cli-ai-gateway/internal/executor"
)

type fakeEmbeddingsRegistry struct {
	info     executor.ModelInfo
	key      string
	found    bool
	askedKey string
}

func (f *fakeEmbeddingsRegistry) Get(modelID string) (executor.ModelInfo, bool) {
	if f.found && f.info.Config.ID == modelID {
		return f.info, true
	}
	return executor.ModelInfo{}, false
}

func (f *fakeEmbeddingsRegistry) APIKeyForModel(modelID string) (string, bool) {
	f.askedKey = modelID
	return f.key, f.found
}

func TestEmbeddingsProxiesToUpstreamWithModelKey(t *testing.T) {
	var sawPath, sawAuth string
	var sawBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawPath = r.URL.Path
		sawAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&sawBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"upstream-emb","usage":{"prompt_tokens":2,"total_tokens":2}}`))
	}))
	defer upstream.Close()

	reg := &fakeEmbeddingsRegistry{
		found: true,
		key:   "emb-token",
		info: executor.ModelInfo{Config: config.ModelConfig{
			ID:       "qwen3-embedding-8b",
			Provider: "openai_compatible",
			BaseURL:  upstream.URL + "/v1",
			Model:    "qwen3-embedding-8b",
		}},
	}
	h := NewEmbeddingsHandler(reg)
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"qwen3-embedding-8b","input":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.Embeddings(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if sawPath != "/v1/embeddings" {
		t.Fatalf("expected upstream path /v1/embeddings, got %q", sawPath)
	}
	if sawAuth != "Bearer emb-token" {
		t.Fatalf("expected Authorization Bearer emb-token, got %q", sawAuth)
	}
	if sawBody["model"] != "qwen3-embedding-8b" || sawBody["input"] != "hello" {
		t.Fatalf("unexpected upstream body: %v", sawBody)
	}
	if !strings.Contains(rec.Body.String(), `"embedding":[0.1,0.2]`) {
		t.Fatalf("response not passed through: %s", rec.Body.String())
	}
}

func TestEmbeddingsUnknownModelReturns404(t *testing.T) {
	reg := &fakeEmbeddingsRegistry{found: false}
	h := NewEmbeddingsHandler(reg)
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"missing","input":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.Embeddings(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}
