package wake

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeVast is a minimal Vast API stand-in: instance starts out stopped,
// flips to running after a start request, stops on a stop request.
type fakeVast struct {
	actual   atomic.Value // string
	intended atomic.Value // string
	starts   atomic.Int32
	stops    atomic.Int32
}

func newFakeVast(actual, intended string) *fakeVast {
	f := &fakeVast{}
	f.actual.Store(actual)
	f.intended.Store(intended)
	return f
}

func (f *fakeVast) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"instances": []map[string]string{{
					"actual_status":   f.actual.Load().(string),
					"intended_status": f.intended.Load().(string),
				}},
			})
		case http.MethodPut:
			var body struct {
				State string `json:"state"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body.State {
			case "running":
				f.starts.Add(1)
				f.intended.Store("running")
				f.actual.Store("running")
			case "stopped":
				f.stops.Add(1)
				f.intended.Store("stopped")
				f.actual.Store("exited")
			}
			_, _ = w.Write([]byte(`{"success":true}`))
		}
	})
}

func testManager(vastURL string, idleStop time.Duration) *Manager {
	return New(Config{
		InstanceID:   "12345",
		Token:        "test-token",
		BaseURL:      vastURL,
		IdleStop:     idleStop,
		StartTimeout: 10 * time.Second,
		PollInterval: 20 * time.Millisecond,
	})
}

func TestEnsureStartsStoppedInstance(t *testing.T) {
	fake := newFakeVast("exited", "stopped")
	vast := httptest.NewServer(fake.handler())
	defer vast.Close()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer backend.Close()

	m := testManager(vast.URL, 0)
	rel, err := m.Ensure(context.Background(), backend.URL)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	rel()
	if got := fake.starts.Load(); got != 1 {
		t.Fatalf("expected 1 start call, got %d", got)
	}
}

func TestEnsureRunningInstanceDoesNotStart(t *testing.T) {
	fake := newFakeVast("running", "running")
	vast := httptest.NewServer(fake.handler())
	defer vast.Close()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer backend.Close()

	m := testManager(vast.URL, 0)
	rel, err := m.Ensure(context.Background(), backend.URL)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	rel()
	if got := fake.starts.Load(); got != 0 {
		t.Fatalf("expected 0 start calls, got %d", got)
	}
}

func TestIdleStopAfterRelease(t *testing.T) {
	fake := newFakeVast("running", "running")
	vast := httptest.NewServer(fake.handler())
	defer vast.Close()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer backend.Close()

	m := testManager(vast.URL, 80*time.Millisecond)
	rel, err := m.Ensure(context.Background(), backend.URL)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	rel()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && fake.stops.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if got := fake.stops.Load(); got != 1 {
		t.Fatalf("expected idle stop call, got %d", got)
	}
}

func TestEnsureDisabledIsNoop(t *testing.T) {
	m := New(Config{})
	if m.Enabled() {
		t.Fatal("empty config must be disabled")
	}
	rel, err := m.Ensure(context.Background(), "http://127.0.0.1:1")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	rel()
}

func TestMatchesHosts(t *testing.T) {
	m := New(Config{InstanceID: "1", Token: "t", Hosts: []string{"203.0.113.7"}})
	if !m.Matches("http://203.0.113.7:56548/v1") {
		t.Fatal("expected match for configured host")
	}
	if m.Matches("http://198.51.100.9:56548/v1") {
		t.Fatal("did not expect match for other host")
	}
}

func TestStatusAcceptsDictShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"instances":{"actual_status":"running","intended_status":"running"}}`))
	}))
	defer srv.Close()
	m := testManager(srv.URL, 0)
	st, err := m.status(context.Background())
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.Actual != "running" || !strings.EqualFold(st.Intended, "running") {
		t.Fatalf("unexpected status %+v", st)
	}
}
