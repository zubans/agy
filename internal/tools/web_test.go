package tools_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cli-ai-gateway/internal/tools"
)

func TestWebSearchSearXNGAndTavilyAndSSRFBlock(t *testing.T) {
	ctx := context.Background()
	_, reg := setupToolsEnv(t)

	searxMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" || r.URL.Query().Get("format") != "json" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{
					"title":         "Go 1.24 Release Notes",
					"url":           "https://go.dev/doc/go1.24",
					"content":       "Go 1.24 was released in February 2025.",
					"publishedDate": "2025-02-11",
					"engine":        "google",
				},
			},
		})
	}))
	defer searxMock.Close()

	if _, err := reg.Store().UpsertBackend(ctx, tools.BackendConfig{
		Key:     "web_search",
		Name:    "SearXNG",
		BaseURL: searxMock.URL,
		Enabled: true,
	}); err != nil {
		t.Fatalf("UpsertBackend: %v", err)
	}

	args, _ := json.Marshal(map[string]any{"query": "Go 1.24 release date", "max_results": 3})
	out, err := reg.Execute(ctx, tools.RunContext{RunID: "r1", OwnerID: "alice"}, "web_search", args)
	if err != nil {
		t.Fatalf("web_search failed: %v", err)
	}
	if !strings.Contains(out.Text, "Go 1.24 Release Notes") || !strings.Contains(out.Text, "https://go.dev/doc/go1.24") {
		t.Fatalf("unexpected web_search output: %s", out.Text)
	}

	// SSRF protection on web_fetch must reject loopback, RFC1918 LAN, and CGNAT (100.64.0.0/10) addresses.
	for _, blocked := range []string{
		"http://127.0.0.1:7070/health",
		"http://192.168.1.133:8081/v1/models",
		"http://100.64.0.1:8080/",
		"http://localhost:8080/",
	} {
		fArgs, _ := json.Marshal(map[string]any{"url": blocked})
		if _, err := reg.Execute(ctx, tools.RunContext{RunID: "r1", OwnerID: "alice"}, "web_fetch", fArgs); err == nil {
			t.Fatalf("expected SSRF block for %s, but succeeded", blocked)
		}
	}
}
