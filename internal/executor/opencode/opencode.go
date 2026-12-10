package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"cli-ai-gateway/internal/config"
	"cli-ai-gateway/internal/executor"
	"cli-ai-gateway/internal/process"
)

// Executor adapts the OpenCode CLI (`opencode run --format json`) headless mode.
//
// Protocol notes (validated against opencode-ai 1.3.10 `run` handler):
//   - `--format json` emits one JSON envelope per completed part:
//     {"type":"text"|"reasoning"|"step_start"|"step_finish"|"tool_use"|"error",
//     "timestamp":..., "sessionID":"ses_...", "part":{...}}.
//   - Text/reasoning parts carry their FULL accumulated text and are emitted
//     once the part completes, so the adapter de-duplicates by part ID and
//     streams one delta per completed part.
//   - Reasoning parts are only emitted when `--thinking` is passed.
//   - Usage arrives on "step-finish" parts (tokens.input/output/reasoning,
//     tokens.cache.read/write); several steps may occur per run.
//   - Permission prompts in `run` mode are auto-rejected by the CLI, so the
//     gateway policy (fs_access / allow_commands) is enforced up-front via a
//     per-run OPENCODE_CONFIG_CONTENT permission ruleset instead.
//   - Session-level retries sleep for the provider retry-after header and
//     retry indefinitely (FreeUsageLimitError: retry-after 37824s observed),
//     so `--print-logs` stderr is watched for that marker: the run is aborted
//     early and classified as rate-limit with the parsed cooldown.
type Executor struct {
	cfg     config.ModelConfig
	procMgr *process.Manager
}

// New creates an OpenCode CLI executor adapter.
func New(cfg config.ModelConfig, procMgr *process.Manager) *Executor {
	return &Executor{cfg: cfg, procMgr: procMgr}
}

func (e *Executor) Name() string { return "opencode" }

func (e *Executor) Capabilities() executor.Capabilities {
	return executor.Capabilities{
		Streaming:        true,
		SessionResume:    true,
		ModelSelection:   true,
		FileInput:        true,
		ImageIn:          true,
		Tools:            true,
		MCP:              true,
		SupportedFormats: []string{"markdown", "text", "image"},
		TokenUsage:       true,
	}
}

func (e *Executor) Check(_ context.Context) error {
	return executor.CheckBinary(e.cfg.Executable)
}

var reOpencodeModelLine = regexp.MustCompile(`^[A-Za-z0-9._\-]+/[A-Za-z0-9._\-:]+$`)

// reRetryAfter matches the retry-after header value as it appears in
// opencode's logged API error objects: `"retry-after":"37824"`.
var reRetryAfter = regexp.MustCompile(`(?i)retry-after\\?"?\s*[:=]\s*\\?"?(\d+)`)

func parseRetryAfterSeconds(text string) int64 {
	m := reRetryAfter.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	var secs int64
	if _, err := fmt.Sscan(m[1], &secs); err != nil {
		return 0
	}
	return secs
}

// ListModels queries `opencode models` (plain "provider/model" lines).
func (e *Executor) ListModels(ctx context.Context) ([]executor.ModelDescriptor, string, error) {
	if err := e.Check(ctx); err != nil {
		return nil, "unavailable", err
	}

	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var stdout strings.Builder
	res, runErr := e.procMgr.RunStream(probeCtx, process.RunSpec{
		Executable:     e.cfg.Executable,
		Args:           []string{"models"},
		WorkDir:        os.TempDir(),
		HomeDir:        e.cfg.HomeDir,
		ExtraEnv:       e.buildEnv(""),
		MaxOutputBytes: 4 * 1024 * 1024,
		OnLine: func(line []byte) error {
			stdout.Write(line)
			stdout.WriteByte('\n')
			return nil
		},
	})

	parsed := parseOpencodeModelsOutput(stdout.String())
	if len(parsed) == 0 {
		parsed = parseOpencodeModelsOutput(res.Stderr)
	}

	seen := make(map[string]struct{})
	var out []executor.ModelDescriptor
	add := func(id string, def bool) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, executor.ModelDescriptor{ID: id, Name: id, Default: def})
	}
	if strings.TrimSpace(e.cfg.Model) != "" {
		add(e.cfg.Model, true)
	}
	for _, id := range parsed {
		add(id, false)
	}

	if len(parsed) == 0 {
		if runErr != nil && len(out) == 0 {
			return nil, "unavailable", runErr
		}
		return out, "configured", nil
	}
	return out, "opencode_models", nil
}

func parseOpencodeModelsOutput(out string) []string {
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if reOpencodeModelLine.MatchString(line) {
			ids = append(ids, line)
		}
	}
	return ids
}

func (e *Executor) Execute(ctx context.Context, req executor.ExecuteRequest, emit executor.EventHandler) (executor.ExecuteResult, error) {
	if err := e.Check(ctx); err != nil {
		execErr := &executor.ExecError{
			Kind:    executor.ErrUnavailable,
			Code:    "cli_unavailable",
			Message: err.Error(),
			Cause:   err,
		}
		return executor.ExecuteResult{Status: "failed", ExitCode: -1, Error: execErr}, execErr
	}

	// Gateway system instructions are passed as an opencode "instructions"
	// file (appended to the agent system prompt) via the per-run config.
	var instructionFile string
	if req.Instructions != "" {
		tmpDir := filepath.Join(req.WorkDir, ".tmp")
		if err := os.MkdirAll(tmpDir, 0o700); err != nil {
			return executor.ExecuteResult{Status: "failed", ExitCode: -1}, err
		}
		instructionFile = filepath.Join(tmpDir, "system-prompt.md")
		if err := os.WriteFile(instructionFile, []byte(req.Instructions), 0o600); err != nil {
			return executor.ExecuteResult{Status: "failed", ExitCode: -1}, err
		}
	}

	configContent := e.buildConfigContent(req, instructionFile)
	args := e.buildArgs(req)

	// OpenCode's session retry sleeps for the provider's retry-after header
	// (e.g. 37824s on FreeUsageLimitError) and retries indefinitely, so a
	// quota-exhausted run would otherwise hang until the gateway timeout and
	// never reach error classification / cooldown. Watch the --print-logs
	// stderr stream for the terminal FreeUsageLimitError marker and abort
	// early; the failure is then classified as rate-limit with cooldown.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	var fatalMu sync.Mutex
	var fatalLine string

	textParts := make(map[string]partText)
	var textOrder []string
	emittedText := make(map[string]struct{})
	reasoningParts := make(map[string]partText)
	var reasoningOrder []string
	seenFinish := make(map[string]struct{})
	var errText strings.Builder
	var usage executor.Usage
	sessionID := req.Session.ProviderSessionID
	started := false
	stepFinishes := 0

	emitStarted := func() error {
		if started || emit == nil {
			return nil
		}
		started = true
		return emit(executor.Event{
			Type:      executor.EventStarted,
			SessionID: sessionID,
			RawType:   "step_start",
			Timestamp: time.Now(),
		})
	}

	res, runErr := e.procMgr.RunStream(runCtx, process.RunSpec{
		Executable: e.cfg.Executable,
		Args:       args,
		WorkDir:    req.WorkDir,
		HomeDir:    e.cfg.HomeDir,
		ExtraEnv:   e.buildEnv(configContent),
		OnStderrLine: func(line []byte) error {
			if !strings.Contains(string(line), "FreeUsageLimitError") {
				return nil
			}
			fatalMu.Lock()
			if fatalLine == "" {
				fatalLine = string(line)
			}
			fatalMu.Unlock()
			cancelRun()
			return errors.New("opencode free usage limit reached")
		},
		// The prompt is a short deterministic instruction referencing staged
		// files; `opencode run` appends non-TTY stdin to the message.
		Stdin:          []byte(executor.BuildFileInstruction(req)),
		MaxOutputBytes: req.Settings.MaxOutputBytes,
		OnLine: func(line []byte) error {
			var ev runEvent
			if err := json.Unmarshal(line, &ev); err != nil {
				return nil
			}
			if ev.SessionID != "" {
				sessionID = ev.SessionID
			} else if ev.Part != nil && ev.Part.SessionID != "" {
				sessionID = ev.Part.SessionID
			}
			if err := emitStarted(); err != nil {
				return err
			}

			switch ev.Type {
			case "text":
				if ev.Part == nil || ev.Part.Text == "" {
					return nil
				}
				id := ev.Part.ID
				if id == "" {
					id = fmt.Sprintf("text-%d", len(textOrder))
				}
				if _, dup := textParts[id]; !dup {
					textOrder = append(textOrder, id)
				}
				textParts[id] = partText{id: id, messageID: ev.Part.MessageID, text: ev.Part.Text}
				if _, dup := emittedText[id]; dup {
					return nil
				}
				emittedText[id] = struct{}{}
				if emit != nil {
					return emit(executor.Event{
						Type:      executor.EventTextDelta,
						Text:      ev.Part.Text,
						RawType:   ev.Type,
						Timestamp: time.Now(),
					})
				}
			case "reasoning":
				if ev.Part == nil || ev.Part.Text == "" {
					return nil
				}
				id := ev.Part.ID
				if id == "" {
					id = fmt.Sprintf("reasoning-%d", len(reasoningOrder))
				}
				_, dup := reasoningParts[id]
				if !dup {
					reasoningOrder = append(reasoningOrder, id)
				}
				reasoningParts[id] = partText{id: id, messageID: ev.Part.MessageID, text: ev.Part.Text}
				if !dup && emit != nil {
					return emit(executor.Event{
						Type:      executor.EventReasoningDelta,
						Text:      ev.Part.Text,
						RawType:   ev.Type,
						Timestamp: time.Now(),
					})
				}
			case "step_finish":
				stepFinishes++
				if ev.Part == nil || ev.Part.Tokens == nil {
					return nil
				}
				if _, dup := seenFinish[ev.Part.ID]; dup {
					return nil
				}
				seenFinish[ev.Part.ID] = struct{}{}
				t := ev.Part.Tokens
				usage.InputTokens += t.Input
				if t.Cache != nil {
					usage.InputTokens += t.Cache.Read + t.Cache.Write
				}
				usage.OutputTokens += t.Output
				usage.TotalTokens = usage.InputTokens + usage.OutputTokens
				usage.Available = true
			case "error":
				if ev.Error != nil {
					msg := ev.Error.Data.Message
					if msg == "" {
						msg = ev.Error.Name
					}
					if msg != "" {
						if errText.Len() > 0 {
							errText.WriteString("\n")
						}
						errText.WriteString(msg)
					}
				}
			}
			return nil
		},
	})

	answer := joinLastMessageText(textOrder, textParts)
	reasoning := joinLastMessageText(reasoningOrder, reasoningParts)

	fail := func(err error, stderr string) (executor.ExecuteResult, error) {
		fatalMu.Lock()
		fl := fatalLine
		fatalMu.Unlock()
		if fl == "" {
			fl = stderr
		}
		var execErr *executor.ExecError
		if strings.Contains(fl, "FreeUsageLimitError") {
			secs := parseRetryAfterSeconds(fl)
			execErr = &executor.ExecError{
				Kind:     executor.ErrRateLimit,
				Code:     "cli_rate_limited",
				Message:  "opencode free usage limit reached (FreeUsageLimitError); subscribe to OpenCode Go or wait for the quota reset",
				ExitCode: res.ExitCode,
				Cause:    errors.New("FreeUsageLimitError"),
			}
			if secs > 0 {
				execErr.RetryAfterSeconds = secs
				execErr.CooldownSource = "parsed"
			}
		} else {
			execErr = executor.ClassifyCLIError(e.Name(), process.SanitizeOutput(stderr), err, res.ExitCode)
		}
		if emit != nil {
			_ = emit(executor.Event{Type: executor.EventError, Text: execErr.Message, Timestamp: time.Now()})
		}
		status := "failed"
		if execErr.Kind == executor.ErrTimeout {
			status = "timed_out"
		} else if execErr.Kind == executor.ErrCancelled {
			status = "cancelled"
		}
		return executor.ExecuteResult{
			ProviderSessionID: sessionID,
			Status:            status,
			ExitCode:          res.ExitCode,
			Usage:             usage,
			Error:             execErr,
		}, execErr
	}

	if errText.Len() > 0 {
		combined := errText.String() + "\n" + res.Stderr
		err := runErr
		if err == nil {
			err = fmt.Errorf("%s", errText.String())
		}
		return fail(err, combined)
	}
	if runErr != nil {
		return fail(runErr, res.Stderr)
	}
	if res.ExitCode != 0 {
		return fail(fmt.Errorf("opencode exited with code %d", res.ExitCode), res.Stderr)
	}
	if stepFinishes == 0 && len(textParts) == 0 {
		return fail(fmt.Errorf("opencode exited without a step_finish or text event"), res.Stderr)
	}

	if emit != nil {
		if err := emit(executor.Event{
			Type:      executor.EventCompleted,
			SessionID: sessionID,
			Usage:     &usage,
			Timestamp: time.Now(),
		}); err != nil {
			return executor.ExecuteResult{Status: "failed", ExitCode: res.ExitCode}, err
		}
	}

	return executor.ExecuteResult{
		Answer:            answer,
		Reasoning:         reasoning,
		ProviderSessionID: sessionID,
		Status:            "completed",
		Usage:             usage,
		ExitCode:          res.ExitCode,
	}, nil
}

// editAllowed reports whether the gateway policy permits the CLI to modify
// files: an explicit allow_commands or a workspace-write fs_access.
func (e *Executor) editAllowed() bool {
	return e.cfg.AllowCommands || e.cfg.FSAccess == "workspace-write"
}

// agentName maps the gateway policy onto opencode's built-in primary agents:
// "plan" denies edit tools, "build" executes tools per configured permissions.
func (e *Executor) agentName() string {
	switch strings.ToLower(strings.TrimSpace(e.cfg.SandboxMode)) {
	case "plan":
		return "plan"
	case "build":
		return "build"
	}
	if e.editAllowed() {
		return "build"
	}
	return "plan"
}

func (e *Executor) buildArgs(req executor.ExecuteRequest) []string {
	args := []string{
		"run",
		"--format", "json",
		"--pure",       // no external plugins in the isolated worker
		"--thinking",   // surface reasoning parts in the JSON event stream
		"--print-logs", // logs go to stderr: lets the adapter spot terminal errors (FreeUsageLimitError) early
		"--agent", e.agentName(),
	}

	modelName := strings.TrimSpace(req.ProviderModel)
	if modelName == "" {
		modelName = strings.TrimSpace(e.cfg.Model)
	}
	// opencode requires "provider/model"; a bare model ID (no provider part)
	// cannot be resolved here, so fall back to the CLI's configured default.
	if modelName != "" && strings.Contains(modelName, "/") {
		args = append(args, "--model", modelName)
	}
	if effort := strings.TrimSpace(req.Generation.ReasoningEffort); effort != "" {
		args = append(args, "--variant", effort)
	}
	if req.Session.IsResume && strings.TrimSpace(req.Session.ProviderSessionID) != "" {
		args = append(args, "--session", req.Session.ProviderSessionID)
	}
	return args
}

// buildConfigContent renders the per-run opencode configuration injected via
// OPENCODE_CONFIG_CONTENT (opencode-ai 1.x config shape): gateway permission
// policy, system-prompt instructions file, snapshots off, and the scoped
// gateway MCP server when present.
func (e *Executor) buildConfigContent(req executor.ExecuteRequest, instructionFile string) string {
	permission := map[string]any{
		"external_directory": "deny",
		"doom_loop":          "deny",
	}
	if e.editAllowed() {
		permission["edit"] = "allow"
	} else {
		permission["edit"] = "deny"
		permission["task"] = "deny"
		permission["webfetch"] = "deny"
		permission["websearch"] = "deny"
		permission["codesearch"] = "deny"
	}
	if e.cfg.AllowCommands {
		permission["bash"] = "allow"
	} else {
		permission["bash"] = "deny"
	}

	cfg := map[string]any{
		"permission": permission,
		"snapshot":   false,
	}
	if instructionFile != "" {
		if abs, err := filepath.Abs(instructionFile); err == nil {
			cfg["instructions"] = []string{abs}
		} else {
			cfg["instructions"] = []string{instructionFile}
		}
	}
	if req.MCP != nil && strings.TrimSpace(req.MCP.URL) != "" {
		mcpServer := map[string]any{
			"type":    "remote",
			"url":     req.MCP.URL,
			"enabled": true,
		}
		if strings.TrimSpace(req.MCP.Token) != "" {
			mcpServer["headers"] = map[string]string{
				"Authorization": "Bearer " + req.MCP.Token,
			}
		}
		cfg["mcp"] = map[string]any{"gateway": mcpServer}
	}

	raw, err := json.Marshal(cfg)
	if err != nil {
		return ""
	}
	return string(raw)
}

func (e *Executor) buildEnv(configContent string) map[string]string {
	env := make(map[string]string, len(e.cfg.Env)+3)
	for k, v := range e.cfg.Env {
		env[k] = v
	}
	// Gateway policy knobs always win over model-configured env.
	env["OPENCODE_DISABLE_AUTOUPDATE"] = "1"
	env["OPENCODE_AUTO_SHARE"] = "0"
	if strings.TrimSpace(configContent) != "" {
		env["OPENCODE_CONFIG_CONTENT"] = configContent
	} else {
		delete(env, "OPENCODE_CONFIG_CONTENT")
	}
	return env
}

type partText struct {
	id        string
	messageID string
	text      string
}

// joinLastMessageText concatenates the completed parts of the final assistant
// message (grouped by messageID, in emission order). Intermediate messages
// (pre-tool commentary) are excluded; if message IDs are absent it joins all.
func joinLastMessageText(order []string, parts map[string]partText) string {
	if len(order) == 0 {
		return ""
	}
	lastMsg := ""
	for _, id := range order {
		if parts[id].messageID != "" {
			lastMsg = parts[id].messageID
		}
	}
	var b strings.Builder
	for _, id := range order {
		p := parts[id]
		if lastMsg != "" && p.messageID != "" && p.messageID != lastMsg {
			continue
		}
		b.WriteString(p.text)
	}
	return b.String()
}

type runEvent struct {
	Type      string    `json:"type"`
	SessionID string    `json:"sessionID"`
	Part      *runPart  `json:"part"`
	Error     *runError `json:"error"`
}

type runPart struct {
	ID        string     `json:"id"`
	SessionID string     `json:"sessionID"`
	MessageID string     `json:"messageID"`
	Type      string     `json:"type"`
	Text      string     `json:"text"`
	Tokens    *runTokens `json:"tokens"`
	Reason    string     `json:"reason"`
}

type runTokens struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	Reasoning int64 `json:"reasoning"`
	Cache     *struct {
		Read  int64 `json:"read"`
		Write int64 `json:"write"`
	} `json:"cache"`
}

type runError struct {
	Name string `json:"name"`
	Data struct {
		Message string `json:"message"`
	} `json:"data"`
}
