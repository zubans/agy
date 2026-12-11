package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"cli-ai-gateway/internal/executor"
	"cli-ai-gateway/internal/wake"
)

// embeddingsRegistry is the subset of the executor registry the embeddings
// handler needs: model lookup plus the provider API token for a model.
type embeddingsRegistry interface {
	Get(modelID string) (executor.ModelInfo, bool)
	APIKeyForModel(modelID string) (string, bool)
}

// EmbeddingsHandler implements POST /v1/embeddings as a thin proxy to the
// OpenAI-compatible embeddings endpoint of the configured model backend
// (e.g. a llama-server --embedding instance registered as a dynamic model).
type EmbeddingsHandler struct {
	registry embeddingsRegistry
	client   *http.Client
}

func NewEmbeddingsHandler(reg embeddingsRegistry) *EmbeddingsHandler {
	return &EmbeddingsHandler{registry: reg, client: &http.Client{Timeout: 5 * time.Minute}}
}

func (h *EmbeddingsHandler) Embeddings(w http.ResponseWriter, r *http.Request) {
	if h.registry == nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "embeddings_unavailable", "Embeddings are not available", nil)
		return
	}
	var req struct {
		Model      string          `json:"model"`
		Input      json.RawMessage `json:"input"`
		Dimensions *int            `json:"dimensions,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		writeInvalidRequest(w, "invalid_json", "Request body must be valid JSON", "")
		return
	}
	if strings.TrimSpace(req.Model) == "" {
		writeInvalidRequest(w, "missing_model", "Field 'model' is required", "model")
		return
	}
	if len(req.Input) == 0 {
		writeInvalidRequest(w, "missing_input", "Field 'input' is required", "input")
		return
	}
	info, ok := h.registry.Get(req.Model)
	if !ok {
		writeError(w, http.StatusNotFound, "invalid_request_error", "model_not_found", "The model '"+req.Model+"' does not exist", stringPtr("model"))
		return
	}
	base := strings.TrimRight(strings.TrimSpace(info.Config.BaseURL), "/")
	releaseWake, wakeErr := wake.Default.Ensure(r.Context(), base)
	if wakeErr != nil {
		writeError(w, http.StatusBadGateway, "server_error", "embeddings_wake_failed", "Embeddings backend wake failed: "+wakeErr.Error(), nil)
		return
	}
	defer releaseWake()
	if base == "" {
		writeError(w, http.StatusBadGateway, "server_error", "embeddings_backend_unconfigured", "Model '"+req.Model+"' has no embeddings backend URL", nil)
		return
	}
	upstreamModel := strings.TrimSpace(info.Config.Model)
	if upstreamModel == "" {
		upstreamModel = req.Model
	}
	upstreamReq := map[string]any{"model": upstreamModel, "input": req.Input}
	if req.Dimensions != nil && *req.Dimensions > 0 {
		upstreamReq["dimensions"] = *req.Dimensions
	}
	bodyBytes, err := json.Marshal(upstreamReq)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "embeddings_encode_failed", err.Error(), nil)
		return
	}
	httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, base+"/embeddings", bytes.NewReader(bodyBytes))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "embeddings_encode_failed", err.Error(), nil)
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if key, has := h.registry.APIKeyForModel(req.Model); has && key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := h.client.Do(httpReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "server_error", "embeddings_backend_failed", "Embeddings backend request failed: "+err.Error(), nil)
		return
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		writeError(w, http.StatusBadGateway, "server_error", "embeddings_backend_failed", "Failed to read embeddings backend response", nil)
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(raw)
}

func stringPtr(s string) *string { return &s }
