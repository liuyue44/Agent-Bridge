package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/antigravity/agent-bridge/internal/envpath"
	"github.com/antigravity/agent-bridge/internal/proclimit"
)

type activeTurn struct {
	cancel context.CancelFunc
}

type Adapter struct {
	models   modelCache
	rollouts rolloutCache
	health   core.HealthCache
	diag     appDiagnostics

	mu     sync.Mutex
	active map[string]*activeTurn      // sessionID -> active turn handle
	guards map[string]*proclimit.Guard // sessionID -> per-session Job Object
}

var (
	_ core.Adapter         = (*Adapter)(nil)
	_ core.MetricsProvider = (*Adapter)(nil)
	_ core.SessionDeleter  = (*Adapter)(nil)
)

func New() *Adapter {
	return &Adapter{
		active: make(map[string]*activeTurn),
		guards: make(map[string]*proclimit.Guard),
	}
}

func NewWithDiagnostics(dataDir string) *Adapter {
	a := New()
	if dataDir != "" {
		a.diag.path = filepath.Join(dataDir, "codex-diagnostic.log")
	}
	return a
}

func (a *Adapter) Kind() core.AgentKind { return core.AgentCodex }
func (a *Adapter) DisplayName() string  { return "Codex" }

func (a *Adapter) CheckHealth(ctx context.Context) (string, string, error) {
	bin, ver, err := ResolveBinary()
	if err != nil || ver != "" {
		return ver, bin, err
	}
	return a.health.CheckPath(ctx, bin, func(ctx context.Context) (string, string, error) {
		cmd := exec.CommandContext(ctx, bin, "--version")
		proclimit.ConfigureCmd(cmd)
		if env := envpath.EnvWithPrependDir(bin); env != nil {
			cmd.Env = env
		}
		out, runErr := cmd.Output()
		if runErr == nil {
			ver = strings.TrimSpace(string(out))
		}
		return ver, bin, nil
	})
}

func (a *Adapter) Dispatch(ctx context.Context, req core.DispatchRequest, emit core.EmitFunc) (string, string, error) {
	bin, _, err := ResolveBinary()
	if err != nil {
		return "", "", err
	}
	if req.AttachHot && req.SessionID != "" {
		return a.dispatchHotQueue(ctx, bin, req, emit)
	}
	if req.Worktree {
		beforeImgs := snapshotGeneratedImages(CodexHome(), req.SessionID)
		sid, text, execErr := a.dispatchManagedExec(ctx, bin, req, emit)
		if execErr != nil && req.SessionID != "" && strings.Contains(execErr.Error(), "is archived") {
			unarchCmd := exec.CommandContext(ctx, bin, "unarchive", req.SessionID)
			proclimit.ConfigureCmd(unarchCmd)
			if env := envpath.EnvWithPrependDir(bin); env != nil {
				unarchCmd.Env = env
			}
			if unarchErr := unarchCmd.Run(); unarchErr == nil {
				sid, text, execErr = a.dispatchManagedExec(ctx, bin, req, emit)
			}
		}
		if collected := collectGeneratedImages(CodexHome(), sid, beforeImgs, nil, req.OutputFile, req.OutputDir, req.Cwd); len(collected) > 0 && emit != nil {
			emit(core.Event{Kind: core.EventSessionUpdate, SessionID: sid, Images: collected})
		}
		return sid, text, execErr
	}
	return a.dispatchManagedAppServer(ctx, bin, req, emit)
}

func (a *Adapter) dispatchHotQueue(ctx context.Context, bin string, req core.DispatchRequest, emit core.EmitFunc) (string, string, error) {
	rolloutPath, err := FindRolloutFile(req.SessionID)
	if err != nil {
		return req.SessionID, "", err
	}
	// If the existing rollout was compressed to .jsonl.zst, resume it cleanly via plain path after queueing.
	watchPath := strings.TrimSuffix(rolloutPath, ".zst")
	var startOffset int64
	if info, statErr := os.Stat(watchPath); statErr == nil {
		startOffset = info.Size()
	}

	args := []string{"queue", "--thread", req.SessionID, "--message", req.Prompt}
	if req.Resume {
		args = append(args, "--resume")
	}
	if req.Cwd != "" {
		args = append(args, "-C", req.Cwd)
	}

	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	proclimit.ConfigureCmd(cmd)
	if env := envpath.EnvWithPrependDir(bin); env != nil {
		cmd.Env = env
	}
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return req.SessionID, "", fmt.Errorf("codex queue failed: %s", msg)
	}

	runCtx, cancel := context.WithCancel(ctx)
	turnHandle := a.track(req.SessionID, cancel)
	defer func() { a.untrack(req.SessionID, turnHandle) }()

	text, err := WatchRolloutTurn(runCtx, watchPath, startOffset, req.SessionID, emit)
	return req.SessionID, text, err
}

func (a *Adapter) dispatchManagedExec(ctx context.Context, bin string, req core.DispatchRequest, emit core.EmitFunc) (string, string, error) {
	args := []string{"-a", "never"}
	isResume := req.SessionID != ""

	if isResume {
		args = append(args, "exec", "resume", "--json", "--skip-git-repo-check")
		if req.Model != "" {
			args = append(args, "-m", req.Model)
		}
		if req.ReasoningEffort != "" {
			args = append(args, "-c", fmt.Sprintf(`model_reasoning_effort="%s"`, req.ReasoningEffort))
		}
		for _, img := range req.Images {
			args = append(args, "-i", img)
		}
		args = append(args, req.SessionID, "-")
	} else {
		args = append(args, "exec", "--json", "--skip-git-repo-check")
		if req.Model != "" {
			args = append(args, "-m", req.Model)
		}
		if req.ReasoningEffort != "" {
			args = append(args, "-c", fmt.Sprintf(`model_reasoning_effort="%s"`, req.ReasoningEffort))
		}
		sandbox := req.Sandbox
		if sandbox == "" {
			sandbox = "read-only"
		}
		args = append(args, "-s", sandbox)
		if req.Cwd != "" {
			args = append(args, "-C", req.Cwd)
		}
		for _, dir := range req.AddDirs {
			args = append(args, "--add-dir", dir)
		}
		for _, img := range req.Images {
			args = append(args, "-i", img)
		}
		if req.Worktree {
			args = append(args, "--worktree")
		}
		args = append(args, "-")
	}

	runCtx, cancel := context.WithCancel(ctx)
	trackKey := req.SessionID
	if trackKey == "" {
		trackKey = req.TaskID
	}
	turnHandle := a.track(trackKey, cancel)
	defer func() { a.untrack(trackKey, turnHandle) }()

	cmd := exec.CommandContext(runCtx, bin, args...)
	proclimit.ConfigureCmd(cmd)
	if env := envpath.EnvWithPrependDir(bin); env != nil {
		cmd.Env = env
	}
	if isResume && req.Cwd != "" {
		cmd.Dir = req.Cwd
	}
	cmd.Stdin = strings.NewReader(req.Prompt)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return req.SessionID, "", err
	}
	if err := cmd.Start(); err != nil {
		return req.SessionID, "", err
	}
	guard, _ := proclimit.NewGuard(req.MemoryLimitMB)
	if guard != nil && cmd.Process != nil {
		_ = guard.Attach(cmd.Process.Pid)
		a.trackGuard(trackKey, guard)
		defer func() {
			a.untrackGuard(trackKey, guard)
			_ = guard.Close()
		}()
	}

	sessID := req.SessionID
	var lastMsg string
	var streamErr error

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		newSess, msg, parseErr := parseExecEventLine(line, sessID, emit)
		if newSess != "" && newSess != sessID {
			a.untrack(trackKey, turnHandle)
			a.untrackGuard(trackKey, guard)
			sessID = newSess
			trackKey = sessID
			a.trackHandle(trackKey, turnHandle)
			if guard != nil {
				a.trackGuard(trackKey, guard)
			}
		}
		if msg != "" {
			lastMsg = msg
		}
		if parseErr != nil {
			streamErr = parseErr
		}
	}
	scanErr := scanner.Err()
	if scanErr != nil {
		// Stop the child tree and close stdout before Wait so an oversized JSON line
		// (> 4 MiB) never deadlocks the child on a full stdout pipe.
		cancel()
		if guard != nil {
			_ = guard.Close()
		}
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return sessID, lastMsg, ctx.Err()
	}
	if scanErr != nil {
		return sessID, lastMsg, fmt.Errorf("codex exec stream error: %w", scanErr)
	}
	if runCtx.Err() != nil {
		return sessID, lastMsg, runCtx.Err()
	}
	if streamErr != nil {
		return sessID, lastMsg, streamErr
	}
	if waitErr != nil {
		errTxt := strings.TrimSpace(stderr.String())
		if errTxt == "" {
			errTxt = waitErr.Error()
		}
		return sessID, lastMsg, errors.New(errTxt)
	}
	return sessID, lastMsg, nil
}

func parseExecEventLine(line []byte, curSessionID string, emit core.EmitFunc) (string, string, error) {
	var raw struct {
		Type      string `json:"type"`
		ThreadID  string `json:"thread_id"`
		SessionID string `json:"session_id"`
		Message   string `json:"message"`
		Error     *struct {
			Message string `json:"message"`
		} `json:"error"`
		Item *struct {
			ID               string `json:"id"`
			Type             string `json:"type"`
			Text             string `json:"text"`
			Command          string `json:"command"`
			AggregatedOutput string `json:"aggregated_output"`
			ExitCode         *int   `json:"exit_code"`
			Query            string `json:"query"`
			Tool             string `json:"tool"`
			Status           string `json:"status"`
			Changes          []struct {
				Path string `json:"path"`
				Kind string `json:"kind"`
			} `json:"changes"`
		} `json:"item"`
	}
	if json.Unmarshal(line, &raw) != nil {
		return curSessionID, "", nil
	}

	sessID := firstNonEmpty(raw.ThreadID, raw.SessionID, curSessionID)
	switch raw.Type {
	case "thread.started":
		if emit != nil && sessID != "" {
			emit(core.Event{Kind: core.EventSessionUpdate, SessionID: sessID})
		}
	case "item.started":
		if raw.Item != nil && emit != nil {
			switch raw.Item.Type {
			case "command_execution":
				action, name, summary, unwrapped := core.ClassifyShellCommand(raw.Item.Command)
				emit(core.Event{Kind: core.EventToolStart, SessionID: sessID, ToolName: name, ToolAction: action, ToolCallID: raw.Item.ID, Text: summary, Command: unwrapped})
			case "file_change":
				paths := make([]string, 0, len(raw.Item.Changes))
				for _, ch := range raw.Item.Changes {
					if ch.Path != "" {
						paths = append(paths, ch.Path)
					}
				}
				emit(core.Event{Kind: core.EventToolStart, SessionID: sessID, ToolName: "edit", ToolAction: "edit", ToolCallID: raw.Item.ID, Text: core.ShortFileList(paths, 3)})
			case "mcp_tool_call":
				name := firstNonEmpty(raw.Item.Tool, "mcp")
				emit(core.Event{Kind: core.EventToolStart, SessionID: sessID, ToolName: name, ToolAction: "mcp", ToolCallID: raw.Item.ID})
			case "web_search":
				emit(core.Event{Kind: core.EventToolStart, SessionID: sessID, ToolName: "web_search", ToolAction: "web", ToolCallID: raw.Item.ID, Text: core.CompactOneLine(raw.Item.Query, 160)})
			}
		}
	case "item.completed":
		if raw.Item != nil {
			switch raw.Item.Type {
			case "agent_message":
				if raw.Item.Text != "" {
					if emit != nil {
						emit(core.Event{Kind: core.EventMessage, SessionID: sessID, Role: "assistant", Text: raw.Item.Text})
					}
					return sessID, raw.Item.Text, nil
				}
			case "reasoning":
				if raw.Item.Text != "" && emit != nil {
					emit(core.Event{Kind: core.EventThinking, SessionID: sessID, Text: raw.Item.Text})
				}
			case "command_execution":
				if emit != nil {
					action, name, summary, unwrapped := core.ClassifyShellCommand(raw.Item.Command)
					out := core.TruncateUTF8(strings.TrimSpace(core.StripANSI(raw.Item.AggregatedOutput)), appToolOutputCap)
					isErr := raw.Item.Status == "failed" || (raw.Item.ExitCode != nil && *raw.Item.ExitCode != 0)
					emit(core.Event{
						Kind:       core.EventToolEnd,
						SessionID:  sessID,
						ToolName:   name,
						ToolAction: action,
						ToolCallID: raw.Item.ID,
						Text:       summary,
						Command:    unwrapped,
						Output:     out,
						ExitCode:   raw.Item.ExitCode,
						IsError:    isErr,
					})
				}
			case "file_change":
				if emit != nil {
					paths := make([]string, 0, len(raw.Item.Changes))
					for _, ch := range raw.Item.Changes {
						if ch.Path != "" {
							paths = append(paths, ch.Path)
						}
					}
					emit(core.Event{
						Kind:       core.EventToolEnd,
						SessionID:  sessID,
						ToolName:   "edit",
						ToolAction: "edit",
						ToolCallID: raw.Item.ID,
						Text:       core.ShortFileList(paths, 3),
						IsError:    raw.Item.Status == "failed",
					})
				}
			case "mcp_tool_call", "web_search":
				if emit != nil {
					action := "mcp"
					name := firstNonEmpty(raw.Item.Tool, raw.Item.Type)
					if raw.Item.Type == "web_search" {
						action = "web"
						name = "web_search"
					}
					emit(core.Event{
						Kind:       core.EventToolEnd,
						SessionID:  sessID,
						ToolName:   name,
						ToolAction: action,
						ToolCallID: raw.Item.ID,
						IsError:    raw.Item.Status == "failed",
					})
				}
			}
		}
	case "turn.failed", "error":
		errMsg := raw.Message
		if errMsg == "" && raw.Error != nil {
			errMsg = raw.Error.Message
		}
		if errMsg == "" {
			errMsg = raw.Type
		}
		return sessID, "", errors.New(errMsg)
	}
	return sessID, "", nil
}

func (a *Adapter) Control(_ context.Context, sessionID string, act core.ControlAction) error {
	if act.Action == "abort" {
		a.mu.Lock()
		turn := a.active[sessionID]
		guard := a.guards[sessionID]
		a.mu.Unlock()
		// Cancel context BEFORE terminating the process tree so dispatch loops observe
		// runCtx.Err() == context.Canceled instead of mistaking EOF for normal completion.
		if turn != nil {
			turn.cancel()
		}
		if guard != nil {
			_ = guard.Close()
		}
		return nil
	}
	return fmt.Errorf("codex control action %q is not supported mid-turn", act.Action)
}

func (a *Adapter) SessionMetrics() map[string]core.SessionMetrics {
	a.mu.Lock()
	guards := make(map[string]*proclimit.Guard, len(a.guards))
	for k, g := range a.guards {
		guards[k] = g
	}
	a.mu.Unlock()
	out := make(map[string]core.SessionMetrics, len(guards))
	for k, g := range guards {
		st := g.Stats()
		out[k] = core.SessionMetrics{
			MemoryMB:     st.MemoryMB,
			PeakMemoryMB: st.PeakMemoryMB,
			LimitMB:      st.LimitMB,
			ActiveProcs:  st.ActiveProcs,
		}
	}
	return out
}

func (a *Adapter) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, g := range a.guards {
		_ = g.Close()
		delete(a.guards, k)
	}
	for k, turn := range a.active {
		turn.cancel()
		delete(a.active, k)
	}
	return nil
}

// DeleteSession permanently deletes a plugin-created Codex thread using `codex delete --force`.
// It double-checks the rollout originator so native Codex Desktop threads can never be deleted.
func (a *Adapter) DeleteSession(ctx context.Context, sessionID string, sessionFile string) error {
	_ = a.Control(ctx, sessionID, core.ControlAction{Action: "abort"})

	path := sessionFile
	if path == "" && !strings.HasPrefix(sessionID, "pending-") {
		if found, err := FindRolloutFile(sessionID); err == nil {
			path = found
		}
	}
	if path != "" {
		meta := readRolloutMeta(path)
		if meta.originator != "" && meta.originator != "codex_vscode" && meta.originator != "codex_exec" {
			return fmt.Errorf("拒绝删除非插件创建的 Codex 对话 (originator=%s)", meta.originator)
		}
	}
	if !isUUID(sessionID) {
		return nil
	}
	bin, _, err := ResolveBinary()
	if err != nil {
		// If Codex CLI isn't installed anymore, still allow cleaning up stale store record if no file remains.
		if path == "" {
			return nil
		}
		return err
	}
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "delete", "--force", sessionID)
	proclimit.ConfigureCmd(cmd)
	if env := envpath.EnvWithPrependDir(bin); env != nil {
		cmd.Env = env
	}
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(out.String())
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "not found") || strings.Contains(lower, "no session") || strings.Contains(lower, "does not exist") {
			return nil
		}
		// Older Codex CLI builds may not have the `delete` subcommand; safely remove
		// the verified plugin-created rollout file inside $CODEX_HOME/sessions as fallback.
		if path != "" && (strings.Contains(lower, "unrecognized subcommand") || strings.Contains(lower, "unknown command")) {
			if removeErr := removePluginRolloutFile(path); removeErr == nil {
				a.rollouts.mu.Lock()
				delete(a.rollouts.entries, path)
				a.rollouts.mu.Unlock()
				return nil
			}
		}
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("codex delete failed: %s", msg)
	}
	if path != "" {
		a.rollouts.mu.Lock()
		delete(a.rollouts.entries, path)
		a.rollouts.mu.Unlock()
	}
	return nil
}

func removePluginRolloutFile(path string) error {
	sessionsRoot := filepath.Clean(filepath.Join(CodexHome(), "sessions"))
	cleanTarget := filepath.Clean(path)
	rel, err := filepath.Rel(sessionsRoot, cleanTarget)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || !isRolloutFileName(filepath.Base(cleanTarget)) {
		return fmt.Errorf("refusing to remove rollout outside codex sessions dir")
	}
	if err := os.Remove(cleanTarget); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func (a *Adapter) trackGuard(key string, g *proclimit.Guard) {
	a.mu.Lock()
	a.guards[key] = g
	a.mu.Unlock()
}

func (a *Adapter) untrackGuard(key string, g *proclimit.Guard) {
	a.mu.Lock()
	if g == nil || a.guards[key] == g {
		delete(a.guards, key)
	}
	a.mu.Unlock()
}

func (a *Adapter) track(key string, cancel context.CancelFunc) *activeTurn {
	h := &activeTurn{cancel: cancel}
	a.trackHandle(key, h)
	return h
}

func (a *Adapter) trackHandle(key string, h *activeTurn) {
	a.mu.Lock()
	a.active[key] = h
	a.mu.Unlock()
}

func (a *Adapter) untrack(key string, h *activeTurn) {
	a.mu.Lock()
	if h == nil || a.active[key] == h {
		delete(a.active, key)
	}
	a.mu.Unlock()
}
