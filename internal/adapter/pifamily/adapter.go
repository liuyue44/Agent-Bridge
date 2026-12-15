package pifamily

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/antigravity/agent-bridge/internal/core"
)

const (
	modelCacheTTL = 5 * time.Minute
	idleProcTTL   = 2 * time.Minute
)

type Profile struct {
	Kind                core.AgentKind
	DisplayName         string
	BinaryNames         []string
	ExtraPaths          []string
	SessionsDir         string
	ResumeFlag          string // "--session" for pi, "--resume" for omp
	ModelsMode          string // "pi_table" or "omp_json"
	ReadOnlyTools       string
	SupportsAutoApprove bool
	UsesSettledEvent    bool
	SupportsNoExtMCP    bool
}

type Adapter struct {
	profile Profile
	hot     core.HotBridge

	health      core.HealthCache
	modelsMu    sync.Mutex
	cached      []core.ModelInfo
	cacheExpiry time.Time

	mu         sync.Mutex
	pool       map[string]*rpcSession // sessionID -> active managed rpcSession
	sessLocks  map[string]*sync.Mutex // sessionID -> serializes acquire/replace per session
	fileCache  map[string]string      // sessionID -> .jsonl path
	reaperStop chan struct{}
	closeOnce  sync.Once
}

var (
	_ core.Adapter         = (*Adapter)(nil)
	_ core.MetricsProvider = (*Adapter)(nil)
	_ core.SessionDeleter  = (*Adapter)(nil)
)

func New(profile Profile, hot core.HotBridge) *Adapter {
	a := &Adapter{
		profile:    profile,
		hot:        hot,
		pool:       make(map[string]*rpcSession),
		sessLocks:  make(map[string]*sync.Mutex),
		fileCache:  make(map[string]string),
		reaperStop: make(chan struct{}),
	}
	go a.reapIdleLoop()
	return a
}

func resolvePISessionsDir(home string) string {
	if custom := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_SESSION_DIR")); custom != "" {
		return custom
	}
	agentDir := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR"))
	if agentDir == "" {
		agentDir = filepath.Join(home, ".pi", "agent")
	}
	return filepath.Join(agentDir, "sessions")
}

func NewPI(hot core.HotBridge) *Adapter {
	home, _ := os.UserHomeDir()
	var binNames, extraPaths []string
	if runtime.GOOS == "windows" {
		binNames = []string{"pi.cmd", "pi"}
		if appdata := os.Getenv("APPDATA"); appdata != "" {
			extraPaths = append(extraPaths, filepath.Join(appdata, "npm", "pi.cmd"))
		}
	} else {
		binNames = []string{"pi"}
		extraPaths = unixExtraBinPaths(home, "pi")
	}
	return New(Profile{
		Kind:             core.AgentPI,
		DisplayName:      "Pi",
		BinaryNames:      binNames,
		ExtraPaths:       extraPaths,
		SessionsDir:      resolvePISessionsDir(home),
		ResumeFlag:       "--session",
		ModelsMode:       "pi_table",
		ReadOnlyTools:    "read,grep,find,ls",
		UsesSettledEvent: true,
		SupportsNoExtMCP: true,
	}, hot)
}

func NewOMP(hot core.HotBridge) *Adapter {
	home, _ := os.UserHomeDir()
	var binNames, extraPaths []string
	if runtime.GOOS == "windows" {
		binNames = []string{"omp.exe", "omp"}
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			extraPaths = append(extraPaths, filepath.Join(localAppData, "omp", "omp.exe"))
		}
	} else {
		binNames = []string{"omp"}
		var extra []string
		if home != "" {
			extra = append(extra, filepath.Join(home, ".omp", "bin", "omp"))
		}
		extraPaths = unixExtraBinPaths(home, "omp", extra...)
	}
	return New(Profile{
		Kind:                core.AgentOMP,
		DisplayName:         "Oh My Pi",
		BinaryNames:         binNames,
		ExtraPaths:          extraPaths,
		SessionsDir:         filepath.Join(home, ".omp", "agent", "sessions"),
		ResumeFlag:          "--resume",
		ModelsMode:          "omp_json",
		ReadOnlyTools:       "read,grep,glob",
		SupportsAutoApprove: true,
	}, hot)
}

func unixExtraBinPaths(home, name string, extra ...string) []string {
	out := make([]string, 0, len(extra)+12)
	out = append(out, extra...)
	if home != "" {
		out = append(out,
			filepath.Join(home, ".local", "bin", name),
			filepath.Join(home, ".volta", "bin", name),
			filepath.Join(home, ".bun", "bin", name),
			filepath.Join(home, "Library", "pnpm", name),
			filepath.Join(home, ".local", "share", "pnpm", name),
			filepath.Join(home, ".npm-global", "bin", name),
			filepath.Join(home, ".npm", "bin", name),
			filepath.Join(home, ".linuxbrew", "bin", name),
		)
	}
	out = append(out,
		filepath.Join("/opt/homebrew/bin", name),
		filepath.Join("/home/linuxbrew/.linuxbrew/bin", name),
		filepath.Join("/usr/local/bin", name),
	)
	return out
}

func (a *Adapter) Kind() core.AgentKind { return a.profile.Kind }
func (a *Adapter) DisplayName() string  { return a.profile.DisplayName }

func (a *Adapter) CheckHealth(ctx context.Context) (string, string, error) {
	return a.health.Check(ctx, a.probeHealth)
}

func (a *Adapter) probeHealth(ctx context.Context) (string, string, error) {
	bin, err := resolveBinary(a.profile.BinaryNames, a.profile.ExtraPaths)
	if err != nil {
		return "", "", fmt.Errorf("%s CLI not found", a.profile.Kind)
	}
	out, runErr := runQuickCmd(ctx, bin, "--version")
	if runErr != nil {
		return "", bin, fmt.Errorf("%s CLI failed health check: %w", a.profile.Kind, runErr)
	}
	ver := strings.TrimSpace(strings.Split(string(out), "\n")[0])
	return ver, bin, nil
}

func (a *Adapter) ListModels(ctx context.Context, refresh bool) ([]core.ModelInfo, error) {
	a.modelsMu.Lock()
	defer a.modelsMu.Unlock()
	if !refresh && time.Now().Before(a.cacheExpiry) {
		return append([]core.ModelInfo(nil), a.cached...), nil
	}

	bin, err := resolveBinary(a.profile.BinaryNames, a.profile.ExtraPaths)
	if err != nil {
		return nil, err
	}

	var models []core.ModelInfo
	if a.profile.ModelsMode == "omp_json" {
		raw, err := runQuickCmd(ctx, bin, "models", "--json")
		if err != nil {
			return nil, err
		}
		models, err = parseOMPModelsJSON(raw, a.profile.Kind)
		if err != nil {
			return nil, err
		}
	} else {
		raw, err := runQuickCmd(ctx, bin, "--list-models")
		if err != nil {
			return nil, err
		}
		models = parsePIModelsTable(string(raw), a.profile.Kind)
	}

	a.cached = append([]core.ModelInfo(nil), models...)
	a.cacheExpiry = time.Now().Add(modelCacheTTL)
	return models, nil
}

func (a *Adapter) DiscoverSessions(ctx context.Context, limit int) ([]core.SessionInfo, error) {
	list, err := discoverSessionFiles(ctx, a.profile.SessionsDir, a.profile.Kind, limit)
	if err == nil && len(list) > 0 {
		a.mu.Lock()
		for _, s := range list {
			if s.SessionID != "" && s.SessionFile != "" {
				a.fileCache[s.SessionID] = s.SessionFile
			}
		}
		a.mu.Unlock()
	}
	return list, err
}

func (a *Adapter) LoadHistory(ctx context.Context, sessionID string, limit, maxTextBytes int) ([]core.HistoryMessage, error) {
	target, found, err := a.resolveSessionTarget(ctx, sessionID)
	if err != nil || !found || !strings.HasSuffix(target, ".jsonl") {
		return nil, err
	}
	return readSessionHistory(ctx, target, limit, maxTextBytes)
}

func (a *Adapter) Dispatch(ctx context.Context, req core.DispatchRequest, emit core.EmitFunc) (string, string, error) {
	normSandbox := strings.ToLower(strings.TrimSpace(req.Sandbox))
	if normSandbox == "" {
		normSandbox = "read-only"
	}
	// Route directly to a live hot-attached TUI session if explicitly requested,
	// or already connected (never silently hijack a read-only task into an unconstrained hot TUI).
	if a.hot != nil && req.SessionID != "" && (req.AttachHot || (normSandbox != "read-only" && a.hot.HasHotSession(a.profile.Kind, req.SessionID))) {
		if a.hot.HasHotSession(a.profile.Kind, req.SessionID) {
			text, err := a.hot.DispatchHot(ctx, a.profile.Kind, req.SessionID, req.TaskID, req.Prompt, req.DeliverAs, emit)
			return req.SessionID, text, err
		}
		if req.AttachHot {
			return req.SessionID, "", fmt.Errorf("hot %s TUI session %q is not connected (install hot extension and open TUI first)", a.profile.Kind, req.SessionID)
		}
	}

	sess, fellBackNew, err := a.acquireSession(ctx, req)
	if err != nil {
		return req.SessionID, "", err
	}
	realID := sess.ID()
	if realID == "" {
		realID = req.SessionID
	}
	if realID != "" && emit != nil {
		var meta map[string]any
		if fellBackNew {
			meta = map[string]any{"fallbackNew": true}
		}
		emit(core.Event{Kind: core.EventSessionUpdate, SessionID: realID, Meta: meta})
	}

	text, err := sess.RunTurn(ctx, req.Prompt, req.DeliverAs, emit)
	return sess.ID(), text, err
}

func (a *Adapter) lockSession(sessionID string) func() {
	a.mu.Lock()
	m := a.sessLocks[sessionID]
	if m == nil {
		m = &sync.Mutex{}
		a.sessLocks[sessionID] = m
	}
	a.mu.Unlock()
	m.Lock()
	return m.Unlock
}

func cleanConfigCwd(cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return ""
	}
	cleaned := filepath.Clean(cwd)
	if runtime.GOOS == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

func validateReadOnlyTools(requested []string, allowedCSV string) (string, error) {
	allowed := make(map[string]struct{})
	for _, t := range strings.Split(allowedCSV, ",") {
		if name := strings.ToLower(strings.TrimSpace(t)); name != "" {
			allowed[name] = struct{}{}
		}
	}
	if len(requested) == 0 {
		return allowedCSV, nil
	}
	var filtered []string
	for _, raw := range requested {
		for _, part := range strings.Split(raw, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" {
				continue
			}
			if _, ok := allowed[name]; !ok {
				return "", fmt.Errorf("tool %q is not permitted in read-only sandbox (allowed: %s)", strings.TrimSpace(part), allowedCSV)
			}
			filtered = append(filtered, name)
		}
	}
	if len(filtered) == 0 {
		return allowedCSV, nil
	}
	return strings.Join(filtered, ","), nil
}

func (a *Adapter) buildLaunchArgs(req core.DispatchRequest, normSandbox, resumeTarget string) ([]string, error) {
	args := []string{"--mode", "rpc"}
	if resumeTarget != "" {
		args = append(args, a.profile.ResumeFlag, resumeTarget)
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.ReasoningEffort != "" {
		args = append(args, "--thinking", req.ReasoningEffort)
	}
	if normSandbox == "read-only" && a.profile.ReadOnlyTools != "" {
		toolsArg, err := validateReadOnlyTools(req.Tools, a.profile.ReadOnlyTools)
		if err != nil {
			return nil, err
		}
		args = append(args, "--tools", toolsArg)
		if a.profile.SupportsNoExtMCP {
			args = append(args, "--no-extensions", "--no-mcp")
		}
	} else if len(req.Tools) > 0 {
		args = append(args, "--tools", strings.Join(req.Tools, ","))
	}
	if a.profile.SupportsAutoApprove {
		switch normSandbox {
		case "danger-full-access":
			args = append(args, "--approval-mode", "yolo")
		case "workspace-write":
			args = append(args, "--approval-mode", "write")
		}
	}
	return args, nil
}

func (a *Adapter) acquireSession(ctx context.Context, req core.DispatchRequest) (*rpcSession, bool, error) {
	normSandbox := strings.ToLower(strings.TrimSpace(req.Sandbox))
	if normSandbox == "" {
		normSandbox = "read-only"
	}
	if normSandbox == "read-only" && a.profile.ReadOnlyTools != "" {
		if _, err := validateReadOnlyTools(req.Tools, a.profile.ReadOnlyTools); err != nil {
			return nil, false, err
		}
	}
	wantCfg := rpcLaunchConfig{
		sandbox:    normSandbox,
		toolsKey:   strings.Join(req.Tools, ","),
		model:      strings.TrimSpace(req.Model),
		reasoning:  strings.TrimSpace(req.ReasoningEffort),
		cwd:        cleanConfigCwd(req.Cwd),
		memLimitMB: req.MemoryLimitMB,
	}

	if req.SessionID != "" {
		unlock := a.lockSession(req.SessionID)
		defer unlock()

		a.mu.Lock()
		existing := a.pool[req.SessionID]
		a.mu.Unlock()

		if existing != nil && existing.touch() {
			if existing.cfgCompatibleWith(wantCfg) {
				return existing, false, nil
			}
			if existing.hasActiveTurn() {
				return nil, false, fmt.Errorf("%s session %s is currently busy with a different sandbox/model configuration", a.profile.Kind, req.SessionID)
			}
			a.mu.Lock()
			if a.pool[req.SessionID] == existing {
				delete(a.pool, req.SessionID)
			}
			a.mu.Unlock()
			_ = existing.Close()
		}
	}

	bin, err := resolveBinary(a.profile.BinaryNames, a.profile.ExtraPaths)
	if err != nil {
		return nil, false, fmt.Errorf("%s CLI not found: %w", a.profile.Kind, err)
	}

	knownSessID := req.SessionID
	resumeTarget := ""
	fellBackNew := false
	if knownSessID != "" {
		target, found, resolveErr := a.resolveSessionTarget(ctx, knownSessID)
		if resolveErr != nil {
			return nil, false, resolveErr
		}
		if !found && req.AutoReused && ctx.Err() == nil {
			knownSessID = ""
			fellBackNew = true
		} else {
			resumeTarget = target
		}
	}

	launchArgs, err := a.buildLaunchArgs(req, normSandbox, resumeTarget)
	if err != nil {
		return nil, false, err
	}
	sess, err := startRPCSession(ctx, bin, launchArgs, req.Cwd, knownSessID, req.MemoryLimitMB, a.profile.UsesSettledEvent)
	if err != nil && resumeTarget != "" && req.AutoReused && ctx.Err() == nil && isMissingSessionFileError(err) {
		knownSessID = ""
		fellBackNew = true
		freshArgs, argErr := a.buildLaunchArgs(req, normSandbox, "")
		if argErr != nil {
			return nil, false, argErr
		}
		sess, err = startRPCSession(ctx, bin, freshArgs, req.Cwd, "", req.MemoryLimitMB, a.profile.UsesSettledEvent)
	}
	if err != nil {
		return nil, false, err
	}
	sess.cfg = wantCfg
	id := sess.ID()
	if id == "" {
		id = req.TaskID
	}

	a.mu.Lock()
	a.pool[id] = sess
	if sess.sessFile != "" {
		a.fileCache[id] = sess.sessFile
	}
	a.mu.Unlock()
	return sess, fellBackNew, nil
}

func isMissingSessionFileError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, kw := range []string{"enoent", "no such file", "session not found", "session file not found"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// resolveSessionTarget prefers the exact .jsonl path when resuming a historical session ID
// so cross-directory resumes continue in-place instead of triggering a fork.
func (a *Adapter) resolveSessionTarget(ctx context.Context, idOrPath string) (string, bool, error) {
	if strings.HasSuffix(idOrPath, ".jsonl") {
		_, err := os.Stat(idOrPath)
		if err == nil {
			return idOrPath, true, nil
		}
		if errors.Is(err, os.ErrNotExist) {
			return idOrPath, false, nil
		}
		return idOrPath, false, err
	}
	a.mu.Lock()
	cached := a.fileCache[idOrPath]
	a.mu.Unlock()
	if cached != "" {
		if _, err := os.Stat(cached); err == nil {
			return cached, true, nil
		}
	}
	sessions, err := discoverSessionFiles(ctx, a.profile.SessionsDir, a.profile.Kind, 0)
	if err != nil {
		return idOrPath, false, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range sessions {
		if s.SessionID != "" && s.SessionFile != "" {
			a.fileCache[s.SessionID] = s.SessionFile
		}
		if s.SessionID == idOrPath && s.SessionFile != "" {
			return s.SessionFile, true, nil
		}
	}
	return idOrPath, false, nil
}

func (a *Adapter) Control(ctx context.Context, sessionID string, act core.ControlAction) error {
	if a.hot != nil && a.hot.HasHotSession(a.profile.Kind, sessionID) {
		return a.hot.ControlHotSession(ctx, a.profile.Kind, sessionID, act)
	}
	a.mu.Lock()
	sess := a.pool[sessionID]
	if act.Action == "close" {
		delete(a.pool, sessionID)
	}
	a.mu.Unlock()

	if sess == nil {
		if act.Action == "close" {
			return nil
		}
		return fmt.Errorf("no active %s RPC session for %s", a.profile.Kind, sessionID)
	}

	switch act.Action {
	case "close":
		return sess.Close()
	case "abort":
		_, err := sess.call(ctx, map[string]any{"type": "abort"})
		return err
	case "steer":
		resp, err := sess.call(ctx, map[string]any{"type": "steer", "message": act.Message})
		if err != nil {
			return err
		}
		if !resp.Success {
			return errors.New(resp.Error)
		}
		return nil
	case "follow_up":
		resp, err := sess.call(ctx, map[string]any{"type": "follow_up", "message": act.Message})
		if err != nil {
			return err
		}
		if !resp.Success {
			return errors.New(resp.Error)
		}
		return nil
	case "set_model":
		resolvedModel := strings.TrimSpace(act.Model)
		if resolvedModel != "" {
			provider, modelID, hasSlash := strings.Cut(resolvedModel, "/")
			if !hasSlash {
				if models, listErr := a.ListModels(ctx, false); listErr == nil {
					var matched []core.ModelInfo
					for _, m := range models {
						if strings.EqualFold(m.ID, resolvedModel) && m.Provider != "" {
							matched = append(matched, m)
						}
					}
					if len(matched) == 1 {
						provider, modelID, hasSlash = matched[0].Provider, matched[0].ID, true
						resolvedModel = matched[0].Selector
					} else if len(matched) > 1 {
						return fmt.Errorf("ambiguous model %q across multiple providers; specify provider/model", resolvedModel)
					}
				}
			}
			payload := map[string]any{"type": "set_model", "modelId": resolvedModel}
			if hasSlash {
				payload["provider"] = provider
				payload["modelId"] = modelID
			}
			if resp, err := sess.call(ctx, payload); err != nil {
				return err
			} else if !resp.Success {
				return errors.New(resp.Error)
			}
			sess.updateConfig(resolvedModel, "")
		}
		if act.Reasoning != "" {
			resp, err := sess.call(ctx, map[string]any{"type": "set_thinking_level", "level": act.Reasoning})
			if err != nil {
				return err
			}
			if !resp.Success {
				return errors.New(resp.Error)
			}
			sess.updateConfig("", act.Reasoning)
		}
		return nil
	default:
		return fmt.Errorf("unsupported control action: %s", act.Action)
	}
}

func (a *Adapter) reapIdleLoop() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-a.reaperStop:
			return
		case <-ticker.C:
			var stale []*rpcSession
			a.mu.Lock()
			for id, sess := range a.pool {
				if sess.isIdleExpired(idleProcTTL) {
					stale = append(stale, sess)
					delete(a.pool, id)
				}
			}
			a.mu.Unlock()
			for _, s := range stale {
				_ = s.Close()
			}
		}
	}
}

func (a *Adapter) SessionMetrics() map[string]core.SessionMetrics {
	a.mu.Lock()
	pool := make(map[string]*rpcSession, len(a.pool))
	for k, s := range a.pool {
		pool[k] = s
	}
	a.mu.Unlock()
	out := make(map[string]core.SessionMetrics, len(pool))
	for id, s := range pool {
		out[id] = s.Metrics()
	}
	return out
}

func (a *Adapter) Close() error {
	a.closeOnce.Do(func() {
		close(a.reaperStop)
	})
	a.mu.Lock()
	sessions := make([]*rpcSession, 0, len(a.pool))
	for id, s := range a.pool {
		sessions = append(sessions, s)
		delete(a.pool, id)
	}
	a.mu.Unlock()
	for _, s := range sessions {
		_ = s.Close()
	}
	return nil
}

// DeleteSession closes any live managed RPC process and removes the session .jsonl file
// strictly within this agent's sessions directory.
func (a *Adapter) DeleteSession(ctx context.Context, sessionID string, sessionFile string) error {
	_ = a.Control(ctx, sessionID, core.ControlAction{Action: "close"})
	a.mu.Lock()
	cached := a.fileCache[sessionID]
	delete(a.fileCache, sessionID)
	a.mu.Unlock()

	target := sessionFile
	if target == "" {
		target = cached
	}
	if target == "" && !strings.HasPrefix(sessionID, "pending-") {
		resolved, found, _ := a.resolveSessionTarget(ctx, sessionID)
		if found && resolved != sessionID {
			target = resolved
		}
	}
	if target == "" || a.profile.SessionsDir == "" {
		return nil
	}
	cleanRoot := filepath.Clean(a.profile.SessionsDir)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || !strings.HasSuffix(strings.ToLower(cleanTarget), ".jsonl") {
		return fmt.Errorf("refusing to delete file outside %s sessions dir", a.profile.Kind)
	}
	if err := os.Remove(cleanTarget); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
