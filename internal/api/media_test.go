package api

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"cli-ai-gateway/internal/auth"
	"cli-ai-gateway/internal/config"
	"cli-ai-gateway/internal/executor"
	"cli-ai-gateway/internal/executor/openaicompat"
	"cli-ai-gateway/internal/storage"
	"cli-ai-gateway/internal/tools"
)

func TestAudioTranscriptions_RoutesByModelOverride(t *testing.T) {
	var gotPath, gotAuth, gotModel, gotFileCT string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			t.Errorf("ParseMultipartForm: %v", err)
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		gotModel = r.FormValue("model")
		if fhs := r.MultipartForm.File["file"]; len(fhs) > 0 {
			gotFileCT = fhs[0].Header.Get("Content-Type")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"routed ok"}`))
	}))
	defer upstream.Close()

	db, err := storage.OpenSQLite(context.Background(), t.TempDir()+"/gw.db")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()

	files, err := storage.NewFileStore(db, t.TempDir()+"/files", 10*1024*1024, 100*1024*1024, time.Hour)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	toolStore := tools.NewBackendStore(db.SQL())
	toolReg := tools.NewRegistry(files, toolStore)
	// Configure a broken global whisper backend to ensure model-level routing bypasses it.
	if _, err := toolStore.UpsertBackend(context.Background(), tools.BackendConfig{
		Key:     "whisper",
		Enabled: true,
		BaseURL: "http://127.0.0.1:1",
		Model:   "whisper-large-v3-turbo",
	}); err != nil {
		t.Fatalf("UpsertBackend: %v", err)
	}

	reg := executor.NewRegistry()
	reg.RegisterFactory("openrouter", func(m config.ModelConfig) (executor.Executor, error) {
		return openaicompat.New(m), nil
	})
	if err := reg.RegisterModels([]config.ModelConfig{{
		ID:       "openrouter-cohere-transcribe-2-nano",
		Provider: "openrouter",
		BaseURL:  upstream.URL + "/api/v1",
		Model:    "cohere/transcribe-2-nano",
		Env:      map[string]string{"OPENROUTER_API_KEY": "router-secret"},
	}}); err != nil {
		t.Fatalf("RegisterModels: %v", err)
	}

	h := NewMediaHandler(files, toolReg, reg, nil)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "sample.wav")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_, _ = fw.Write([]byte("RIFF\x00\x00\x00\x00WAVEfmt "))
	_ = mw.WriteField("model", "openrouter-cohere-transcribe-2-nano")
	_ = mw.WriteField("language", "ru")
	if err := mw.Close(); err != nil {
		t.Fatalf("mw.Close: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyPrincipal, auth.Principal{OwnerID: "owner-1", AllowedModels: []string{"*"}}))

	rr := httptest.NewRecorder()
	h.AudioTranscriptions(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if gotPath != "/api/v1/audio/transcriptions" {
		t.Fatalf("expected upstream path /api/v1/audio/transcriptions, got %q", gotPath)
	}
	if gotAuth != "Bearer router-secret" {
		t.Fatalf("expected Authorization Bearer router-secret, got %q", gotAuth)
	}
	if gotModel != "cohere/transcribe-2-nano" {
		t.Fatalf("expected upstream model cohere/transcribe-2-nano, got %q", gotModel)
	}
	if gotFileCT != "audio/wav" {
		t.Fatalf("expected file part Content-Type audio/wav, got %q", gotFileCT)
	}
	var resp struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Text != "routed ok" {
		t.Fatalf("expected text 'routed ok', got %q", resp.Text)
	}
}
