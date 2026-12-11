// Package wake implements on-demand start and idle stop for a single
// cloud GPU instance (Vast.ai) backing one or more gateway providers.
//
// When enabled via environment (AGY_WAKE_VAST_INSTANCE_ID plus a Vast
// token), callers invoke Ensure before talking to a matched backend: a
// stopped instance is started through the Vast API and the caller blocks
// until the instance reports running and its mapped port accepts TCP.
// Release-ing the returned func records activity; after the configured
// idle interval with no in-flight requests the instance is stopped again,
// so billing happens only for actually used hours.
package wake

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultBaseURL = "https://console.vast.ai/api/v0"

// Config configures a Manager.
type Config struct {
	InstanceID   string
	Token        string
	BaseURL      string
	Hosts        []string // backend hosts this manager applies to; empty matches all
	IdleStop     time.Duration
	StartTimeout time.Duration
	PollInterval time.Duration
	HTTPClient   *http.Client
}

// Manager owns the wake/idle-stop lifecycle of one instance.
type Manager struct {
	cfg Config

	ensureMu sync.Mutex // serializes Ensure calls (single instance)

	mu        sync.Mutex
	inFlight  int
	lastTouch time.Time
	timer     *time.Timer
}

// Default is the process-wide manager built from the environment.
var Default = NewFromEnv()

// NewFromEnv builds a Manager from AGY_WAKE_* / VAST_* environment variables.
// It returns a disabled manager when no instance id or token is configured.
func NewFromEnv() *Manager {
	get := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(os.Getenv(k)); v != "" {
				return v
			}
		}
		return ""
	}
	secs := func(key string, def time.Duration) time.Duration {
		if v := get(key); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				return time.Duration(n) * time.Second
			}
		}
		return def
	}
	var hosts []string
	for _, h := range strings.Split(get("AGY_WAKE_HOSTS"), ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts = append(hosts, h)
		}
	}
	return New(Config{
		InstanceID:   get("AGY_WAKE_VAST_INSTANCE_ID"),
		Token:        get("AGY_WAKE_VAST_TOKEN", "VAST_TOKEN", "VAST_API_KEY"),
		BaseURL:      get("AGY_WAKE_VAST_BASE_URL"),
		Hosts:        hosts,
		IdleStop:     secs("AGY_WAKE_IDLE_STOP_SECONDS", 15*time.Minute),
		StartTimeout: secs("AGY_WAKE_START_TIMEOUT_SECONDS", 15*time.Minute),
	})
}

// New returns a Manager with defaults applied.
func New(cfg Config) *Manager {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		cfg.BaseURL = defaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.IdleStop < 0 {
		cfg.IdleStop = 0
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 15 * time.Minute
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 5 * time.Second
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	return &Manager{cfg: cfg}
}

// Enabled reports whether wake management is configured.
func (m *Manager) Enabled() bool {
	return m != nil && strings.TrimSpace(m.cfg.InstanceID) != "" && strings.TrimSpace(m.cfg.Token) != ""
}

// Matches reports whether baseURL is a backend this manager applies to.
func (m *Manager) Matches(baseURL string) bool {
	if !m.Enabled() {
		return false
	}
	if len(m.cfg.Hosts) == 0 {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	host := u.Hostname()
	for _, h := range m.cfg.Hosts {
		if strings.EqualFold(host, h) {
			return true
		}
	}
	return false
}

// Ensure makes sure the backing instance is running and reachable at
// baseURL, starting it if necessary. The returned release func must be
// called when the request completes; it records activity for idle stop.
func (m *Manager) Ensure(ctx context.Context, baseURL string) (func(), error) {
	noop := func() {}
	if !m.Matches(baseURL) {
		return noop, nil
	}
	m.mu.Lock()
	m.inFlight++
	m.touchLocked()
	m.mu.Unlock()

	released := false
	release := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if released {
			return
		}
		released = true
		if m.inFlight > 0 {
			m.inFlight--
		}
		m.touchLocked()
	}

	m.ensureMu.Lock()
	defer m.ensureMu.Unlock()

	st, err := m.status(ctx)
	if err != nil {
		return noop, fmt.Errorf("wake: instance status check failed: %w", err)
	}
	if st.Actual != "running" {
		if st.Intended != "running" {
			slog.Info("wake: starting instance", "instance", m.cfg.InstanceID, "actual", st.Actual)
			if err := m.control(ctx, "running"); err != nil {
				return noop, fmt.Errorf("wake: start instance failed: %w", err)
			}
		}
		if err := m.waitRunning(ctx); err != nil {
			return noop, err
		}
	}
	if err := m.waitReachable(ctx, baseURL); err != nil {
		return noop, err
	}
	m.mu.Lock()
	m.touchLocked()
	m.mu.Unlock()
	return release, nil
}

func (m *Manager) touchLocked() {
	m.lastTouch = time.Now()
	if m.cfg.IdleStop <= 0 {
		return
	}
	if m.timer != nil {
		m.timer.Stop()
	}
	m.timer = time.AfterFunc(m.cfg.IdleStop, m.maybeStop)
}

func (m *Manager) maybeStop() {
	m.mu.Lock()
	if m.inFlight > 0 {
		// Busy: re-check after a short interval.
		m.timer = time.AfterFunc(time.Minute, m.maybeStop)
		m.mu.Unlock()
		return
	}
	idleFor := time.Since(m.lastTouch)
	if idleFor < m.cfg.IdleStop {
		m.timer = time.AfterFunc(m.cfg.IdleStop-idleFor, m.maybeStop)
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	st, err := m.status(ctx)
	if err != nil {
		slog.Warn("wake: idle stop status check failed", "instance", m.cfg.InstanceID, "error", err)
		return
	}
	if st.Actual != "running" && st.Intended != "running" {
		return
	}
	slog.Info("wake: stopping idle instance", "instance", m.cfg.InstanceID, "idle", idleFor)
	if err := m.control(ctx, "stopped"); err != nil {
		slog.Warn("wake: idle stop failed", "instance", m.cfg.InstanceID, "error", err)
	}
}

type instanceStatus struct {
	Actual   string
	Intended string
}

func (m *Manager) status(ctx context.Context) (instanceStatus, error) {
	raw, err := m.do(ctx, http.MethodGet, "", nil)
	if err != nil {
		return instanceStatus{}, err
	}
	// The Vast API wraps the instance as {"instances":[...]} or a bare
	// object depending on the endpoint; accept both shapes.
	var inst struct {
		ActualStatus   string `json:"actual_status"`
		IntendedStatus string `json:"intended_status"`
	}
	var wrapped struct {
		Instances json.RawMessage `json:"instances"`
		Instance  json.RawMessage `json:"instance"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && (len(wrapped.Instances) > 0 || len(wrapped.Instance) > 0) {
		one := wrapped.Instances
		if len(one) == 0 {
			one = wrapped.Instance
		}
		if len(one) > 0 && one[0] == '[' {
			var list []json.RawMessage
			if err := json.Unmarshal(one, &list); err == nil && len(list) > 0 {
				one = list[0]
			}
		}
		if err := json.Unmarshal(one, &inst); err != nil {
			return instanceStatus{}, err
		}
	} else if err := json.Unmarshal(raw, &inst); err != nil {
		return instanceStatus{}, err
	}
	return instanceStatus{Actual: inst.ActualStatus, Intended: inst.IntendedStatus}, nil
}

func (m *Manager) control(ctx context.Context, state string) error {
	body, _ := json.Marshal(map[string]string{"state": state})
	_, err := m.do(ctx, http.MethodPut, "", body)
	return err
}

func (m *Manager) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, m.cfg.BaseURL+"/instances/"+m.cfg.InstanceID+"/"+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+m.cfg.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := m.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("vast api HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func (m *Manager) waitRunning(ctx context.Context) error {
	deadline := time.Now().Add(m.cfg.StartTimeout)
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("wake: waiting for instance start cancelled: %w", err)
		}
		st, err := m.status(ctx)
		if err == nil && st.Actual == "running" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("wake: instance %s did not reach running within %s (last status: %+v)", m.cfg.InstanceID, m.cfg.StartTimeout, st)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wake: waiting for instance start cancelled: %w", ctx.Err())
		case <-time.After(m.cfg.PollInterval):
		}
	}
}

func (m *Manager) waitReachable(ctx context.Context, baseURL string) error {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return nil // nothing to dial; the request itself will surface the error
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "80")
		if u.Scheme == "https" {
			host = net.JoinHostPort(u.Hostname(), "443")
		}
	}
	deadline := time.Now().Add(m.cfg.StartTimeout)
	var d net.Dialer
	for {
		conn, err := d.DialContext(ctx, "tcp", host)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("wake: backend at %s not reachable within %s: %w", baseURL, m.cfg.StartTimeout, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wake: waiting for backend reachability cancelled: %w", ctx.Err())
		case <-time.After(m.cfg.PollInterval):
		}
	}
}
