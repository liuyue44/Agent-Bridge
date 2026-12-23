package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/antigravity/agent-bridge/internal/clipboard"
	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/antigravity/agent-bridge/internal/extmgr"
	"github.com/antigravity/agent-bridge/internal/updater"
)

const (
	defaultModelSessionLimit = 20
	defaultModelTaskLimit    = 10
	maxSessionTitleRunes     = 120
	maxTaskPreviewRunes      = 240
)

type modelSessionSummary struct {
	Key          core.SessionKey     `json:"key"`
	Agent        core.AgentKind      `json:"agent"`
	SessionID    string              `json:"sessionId"`
	Alias        string              `json:"alias,omitempty"`
	Title        string              `json:"title,omitempty"`
	Mode         core.SessionMode    `json:"mode"`
	Status       core.TaskStatus     `json:"status"`
	Cwd          string              `json:"cwd,omitempty"`
	Model        string              `json:"model,omitempty"`
	Source       string              `json:"source,omitempty"`
	LastActivity string              `json:"lastActivity,omitempty"`
	LastEventAt  time.Time           `json:"lastEventAt,omitempty,omitzero"`
	IdleSec      int64               `json:"idleSec,omitempty"`
	ActiveTaskID string              `json:"activeTaskId,omitempty"`
	Subagents    []core.SubagentInfo `json:"subagents,omitempty"`
	UpdatedAt    time.Time           `json:"updatedAt"`
}

type modelTaskView struct {
	ID              string           `json:"id"`
	Agent           core.AgentKind   `json:"agent"`
	SessionKey      core.SessionKey  `json:"sessionKey"`
	SessionID       string           `json:"sessionId,omitempty"`
	Alias           string           `json:"alias,omitempty"`
	Mode            core.SessionMode `json:"mode,omitempty"`
	Prompt          string           `json:"prompt,omitempty"`
	Model           string           `json:"model,omitempty"`
	Reasoning       string           `json:"reasoning,omitempty"`
	Sandbox         string           `json:"sandbox,omitempty"`
	Status          core.TaskStatus  `json:"status"`
	Result          string           `json:"result,omitempty"`
	LastActivity    string           `json:"lastActivity,omitempty"`
	LastEventAt     time.Time        `json:"lastEventAt,omitempty,omitzero"`
	IdleSec         int64            `json:"idleSec,omitempty"`
	ResultTruncated bool             `json:"resultTruncated,omitempty"`
	GeneratedImages []string         `json:"generatedImages,omitempty"`
	Error           string           `json:"error,omitempty"`
	FinishedAt      *time.Time       `json:"finishedAt,omitempty"`
	WaitCommand     string           `json:"waitCommand,omitempty"`
	NextAction      string           `json:"nextAction,omitempty"`
}

func truncateRunes(s string, max int) (string, bool) {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s, false
	}
	r := []rune(s)
	return string(r[:max]) + "...", true
}

func toModelSessions(list []core.SessionInfo) []modelSessionSummary {
	out := make([]modelSessionSummary, len(list))
	for i, s := range list {
		title, _ := truncateRunes(s.Title, maxSessionTitleRunes)
		out[i] = modelSessionSummary{
			Key:          s.Key,
			Agent:        s.Agent,
			SessionID:    s.SessionID,
			Alias:        s.Alias,
			Title:        title,
			Mode:         s.Mode,
			Status:       s.Status,
			Cwd:          s.Cwd,
			Model:        s.Model,
			Source:       s.Source,
			LastActivity: s.LastActivity,
			LastEventAt:  s.LastEventAt,
			IdleSec:      core.IdleSeconds(s.Status, s.LastEventAt),
			ActiveTaskID: s.ActiveTask,
			Subagents:    s.Subagents,
			UpdatedAt:    s.UpdatedAt,
		}
	}
	return out
}

func toModelTask(t *core.TaskRecord, includePrompt bool, previewResult bool) modelTaskView {
	res := t.Result
	truncated := false
	if previewResult {
		res, truncated = truncateRunes(res, maxTaskPreviewRunes)
	}
	view := modelTaskView{
		ID:              t.ID,
		Agent:           t.Agent,
		SessionKey:      t.SessionKey,
		SessionID:       t.SessionID,
		Alias:           t.Alias,
		Mode:            t.Mode,
		Model:           t.Model,
		Reasoning:       t.Reasoning,
		Sandbox:         t.Sandbox,
		Status:          t.Status,
		LastActivity:    t.LastActivity,
		LastEventAt:     t.LastEventAt,
		IdleSec:         core.IdleSeconds(t.Status, t.LastEventAt),
		Result:          res,
		ResultTruncated: truncated,
		GeneratedImages: t.GeneratedImages,
		Error:           t.Error,
		FinishedAt:      t.FinishedAt,
	}
	if includePrompt {
		view.Prompt = t.Prompt
	}
	return view
}

func metaAuxPane(includeGlobal bool) map[string]any {
	eps := []map[string]any{
		{"type": "aux_pane", "title": "Agent Bridge"},
	}
	if includeGlobal {
		eps = append(eps, map[string]any{"type": "global", "title": "Agent Bridge"})
	}
	return map[string]any{
		"ui": map[string]any{
			"resourceUri": AppResourceURI,
		},
		"com.google.antigravity/ui": map[string]any{
			"entrypoints": eps,
		},
	}
}

func metaAppOnly() map[string]any {
	return map[string]any{
		"ui": map[string]any{
			"visibility": []string{"app"},
		},
	}
}

type AgentHealth struct {
	Agent       core.AgentKind `json:"agent"`
	DisplayName string         `json:"displayName"`
	Available   bool           `json:"available"`
	Version     string         `json:"version,omitempty"`
	Path        string         `json:"path,omitempty"`
	Error       string         `json:"error,omitempty"`
}

type boardCatalog struct {
	health  []AgentHealth
	models  map[core.AgentKind][]core.ModelInfo
	expires time.Time
}

const boardWarmupTimeout = 10 * time.Second

func newInstanceID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func isSimpleShellToken(goos, s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '-' && c != '.' && c != '/' && c != ':' && !(goos == "windows" && c == '\\') {
			return false
		}
	}
	return true
}

func formatShellArg(goos, arg string) string {
	if isSimpleShellToken(goos, arg) {
		return arg
	}
	if goos == "windows" {
		return `'` + strings.ReplaceAll(arg, `'`, `''`) + `'`
	}
	return `'` + strings.ReplaceAll(arg, `'`, `'\''`) + `'`
}

func formatWaitCommand(goos, exePath, pipeEndpoint string, waitTimeout, waitMaxResultChars int, taskID string) string {
	var cmd string
	if isSimpleShellToken(goos, exePath) {
		cmd = exePath
	} else if goos == "windows" {
		cmd = `& ` + formatShellArg(goos, exePath)
	} else {
		cmd = formatShellArg(goos, exePath)
	}
	cmd += " wait"
	if pipeEndpoint != "" {
		cmd += " --pipe " + formatShellArg(goos, pipeEndpoint)
	}
	if waitTimeout != core.DefaultWaitTimeoutSec {
		cmd += fmt.Sprintf(" --timeout %d", waitTimeout)
	}
	if waitMaxResultChars != 0 && waitMaxResultChars != core.DefaultWaitMaxResultChars {
		cmd += fmt.Sprintf(" --max-result-chars %d", max(0, waitMaxResultChars))
	}
	return cmd + " " + taskID
}

func RegisterBridgeTools(s *Server, hub *core.Hub, upd *updater.Manager) {
	exePath, _ := os.Executable()
	instanceID := newInstanceID()
	var catalog atomic.Pointer[boardCatalog]
	var catalogMu sync.Mutex
	var refreshingSessions atomic.Bool

	loadCatalog := func(ctx context.Context, refresh bool) *boardCatalog {
		catalogMu.Lock()
		defer catalogMu.Unlock()
		if cached := catalog.Load(); !refresh && cached != nil && time.Now().Before(cached.expires) {
			return cached
		}

		adapters := hub.Registry.All()
		current := &boardCatalog{
			health:  make([]AgentHealth, len(adapters)),
			expires: time.Now().Add(5 * time.Minute),
		}
		var wg sync.WaitGroup
		for i, ad := range adapters {
			wg.Add(1)
			go func() {
				defer wg.Done()
				v, p, err := ad.CheckHealth(ctx)
				item := AgentHealth{
					Agent:       ad.Kind(),
					DisplayName: ad.DisplayName(),
					Available:   err == nil,
					Version:     v,
					Path:        p,
				}
				if err != nil {
					item.Error = err.Error()
				}
				current.health[i] = item
			}()
		}
		current.models = hub.ListModels(ctx, "", refresh)
		wg.Wait()
		if ctx.Err() == nil {
			catalog.Store(current)
		}
		return current
	}

	refreshSessions := func() {
		if !refreshingSessions.CompareAndSwap(false, true) {
			return
		}
		go func() {
			defer refreshingSessions.Store(false)
			ctx, cancel := context.WithTimeout(context.Background(), boardWarmupTimeout)
			defer cancel()
			hub.RefreshSessions(ctx, "", 60)
		}()
	}
	go func() {
		refreshSessions()
		ctx, cancel := context.WithTimeout(context.Background(), boardWarmupTimeout)
		defer cancel()
		loadCatalog(ctx, false)
	}()
	if upd != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), boardWarmupTimeout)
			defer cancel()
			_ = upd.Check(ctx, false)
		}()
	}

	snapshot := func(focusKey core.SessionKey, current *boardCatalog, includeModels bool) map[string]any {
		seq := hub.Store.LatestSeq()
		stateVer, sessions, tasks := hub.Store.StateSince(0, 60)
		snap := map[string]any{
			"instanceId":      instanceID,
			"focusSessionKey": focusKey,
			"seq":             seq,
			"stateVersion":    stateVer,
			"sessions":        hub.AttachLiveMetrics(sessions),
			"tasks":           tasks,
			"policy":          hub.Store.Policy(),
			"extensions":      extmgr.ListStatuses(),
			"exePath":         exePath,
			"onboardingSeen":  hub.Store.OnboardingSeen(),
		}
		if upd != nil {
			snap["update"] = upd.Cached()
		}
		if current != nil {
			snap["health"] = current.health
			if includeModels && time.Now().Before(current.expires) {
				snap["models"] = current.models
			}
		}
		return snap
	}

	buildSnapshot := func(ctx context.Context, focusKey core.SessionKey, includeModels bool) map[string]any {
		if !includeModels {
			current := snapshot(focusKey, catalog.Load(), false)
			refreshSessions()
			return current
		}
		hub.RefreshSessions(ctx, "", 60)
		return snapshot(focusKey, loadCatalog(ctx, false), true)
	}

	// --- Model-visible tools (6 concise, deep tools) ---

	s.AddTool(&ToolDef{
		Name:        "agent_dispatch",
		Title:       "Dispatch External Agent Task",
		Description: "Returns immediately. Unlike built-in subagents, agent_dispatch does NOT auto-notify or wake the coordinator on completion. Unless the user explicitly requested fire-and-forget, you MUST immediately run the returned waitCommand via background run_command (WaitMsBeforeAsync=500, NotificationTimeoutSeconds=waitTimeoutSec) BEFORE ending your turn. Dispatch to Codex, OMP, or Pi. Automatically reuses an idle plugin-owned session in the same cwd for the same job (default 30m). Pass session_id to target a session or new_session=true for an unrelated task or clean-room review.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent":            map[string]any{"type": "string", "enum": []string{"codex", "omp", "pi"}},
				"prompt":           map[string]any{"type": "string", "description": "Task instructions for the target agent."},
				"session_id":       map[string]any{"type": "string", "description": "Optional existing session/thread ID to continue or hot-attach."},
				"alias":            map[string]any{"type": "string", "description": "Optional stable role label (e.g. codex-review, codex-impl). Keep the same alias across rounds of the same job instead of adding -r2/-v2 suffixes."},
				"new_session":      map[string]any{"type": "boolean", "description": "Set true ONLY to force a brand-new conversation (unrelated topic, parallel clean-room second opinion, or fresh context)."},
				"attach_hot":       map[string]any{"type": "boolean", "description": "Hot-attach to an already open Codex Desktop/TUI or Pi/OMP live extension session."},
				"resume":           map[string]any{"type": "boolean", "description": "Resume an existing/unloaded thread when attaching or continuing."},
				"deliver_as":       map[string]any{"type": "string", "enum": []string{"", "steer", "followUp"}},
				"cwd":              map[string]any{"type": "string", "description": "Working directory for the external agent."},
				"model":            map[string]any{"type": "string", "description": "Optional model override (call agent_list_models to inspect available models)."},
				"reasoning_effort": map[string]any{"type": "string", "description": "Optional reasoning/thinking level (e.g. low, medium, high, xhigh, max, ultra, persistent)."},
				"sandbox":          map[string]any{"type": "string", "enum": []string{"read-only", "workspace-write", "danger-full-access"}, "description": "Permission boundary chosen by the coordinator Gemini (defaults to read-only)."},
				"tools":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"images":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional reference image paths for Codex vision or image editing."},
				"add_dirs":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"output_dir":       map[string]any{"type": "string", "description": "Optional target directory to copy newly generated images into (defaults to <cwd>/generated_images when omitted)."},
				"output_file":      map[string]any{"type": "string", "description": "Optional target file path for a single newly generated image."},
				"worktree":         map[string]any{"type": "boolean"},
				"memory_limit_mb":  map[string]any{"type": "integer", "description": "Optional per-session process-tree memory cap in MB (0 uses global policy)."},
			},
			"required": []string{"agent", "prompt"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (*ToolResult, error) {
			var in struct {
				Agent           core.AgentKind `json:"agent"`
				Prompt          string         `json:"prompt"`
				SessionID       string         `json:"session_id"`
				Alias           string         `json:"alias"`
				NewSession      bool           `json:"new_session"`
				AttachHot       bool           `json:"attach_hot"`
				Resume          bool           `json:"resume"`
				DeliverAs       string         `json:"deliver_as"`
				Cwd             string         `json:"cwd"`
				Model           string         `json:"model"`
				ReasoningEffort string         `json:"reasoning_effort"`
				Sandbox         string         `json:"sandbox"`
				Tools           []string       `json:"tools"`
				Images          []string       `json:"images"`
				AddDirs         []string       `json:"add_dirs"`
				OutputDir       string         `json:"output_dir"`
				OutputFile      string         `json:"output_file"`
				Worktree        bool           `json:"worktree"`
				MemoryLimitMB   int            `json:"memory_limit_mb"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, err
			}
			task, err := hub.DispatchAsync(core.DispatchRequest{
				DispatchedBy:    "mcp",
				Agent:           in.Agent,
				SessionID:       in.SessionID,
				Alias:           in.Alias,
				NewSession:      in.NewSession,
				AttachHot:       in.AttachHot,
				Resume:          in.Resume,
				DeliverAs:       in.DeliverAs,
				Prompt:          in.Prompt,
				Cwd:             in.Cwd,
				Model:           in.Model,
				ReasoningEffort: in.ReasoningEffort,
				Sandbox:         in.Sandbox,
				Tools:           in.Tools,
				Images:          in.Images,
				AddDirs:         in.AddDirs,
				OutputDir:       in.OutputDir,
				OutputFile:      in.OutputFile,
				Worktree:        in.Worktree,
				MemoryLimitMB:   in.MemoryLimitMB,
			})
			if err != nil {
				return nil, err
			}
			policy := hub.Store.Policy()
			waitTimeout := policy.WaitTimeoutSec
			if waitTimeout <= 0 {
				waitTimeout = core.DefaultWaitTimeoutSec
			}
			payload := map[string]any{
				"taskId":             task.ID,
				"agent":              task.Agent,
				"sessionKey":         task.SessionKey,
				"sessionId":          task.SessionID,
				"mode":               task.Mode,
				"status":             task.Status,
				"reusedSession":      task.ReusedSession,
				"waitTimeoutSec":     waitTimeout,
				"waitMaxResultChars": max(0, policy.WaitMaxResultChars),
			}
			if s.WaitUnavailable {
				payload["waitUnavailable"] = true
				payload["nextAction"] = "IPC wait is unavailable; do NOT end your turn expecting auto-wakeup. Tell the user to monitor the board or check later with agent_get_task."
			} else {
				payload["waitCommand"] = formatWaitCommand(runtime.GOOS, exePath, s.WaitEndpoint, waitTimeout, policy.WaitMaxResultChars, task.ID)
				payload["nextAction"] = fmt.Sprintf("REQUIRED: agent_dispatch does NOT auto-wake you on completion. Run waitCommand now via background run_command (WaitMsBeforeAsync=500, NotificationTimeoutSeconds=%d) — or combine concurrent taskIds into one 'wait --mode all' call — BEFORE ending your turn.", waitTimeout)
			}
			if task.AutoReused {
				payload["autoReused"] = true
			}
			if task.Alias != "" {
				payload["alias"] = task.Alias
			}
			b, _ := json.Marshal(payload)
			return TextResult(string(b), nil), nil
		},
	})

	s.AddTool(&ToolDef{
		Name:        "agent_open_board",
		Title:       "Agent Bridge",
		Description: "Open or refresh the Antigravity Agent Bridge side pane / full-page dashboard.",
		Meta:        metaAuxPane(true),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session_key": map[string]any{"type": "string", "description": "Optional sessionKey to focus (e.g. codex:<uuid>)."},
			},
		},
		Handler: func(_ context.Context, raw json.RawMessage) (*ToolResult, error) {
			var in struct {
				SessionKey core.SessionKey `json:"session_key"`
			}
			_ = json.Unmarshal(raw, &in)
			refreshSessions()
			// Return only the focus directive; the board iframe fetches full state via app-only tools (zero model token overhead).
			focusPayload := map[string]any{}
			msg := "Agent Bridge board opened."
			resolvedKey := in.SessionKey
			if resolvedKey != "" {
				if agentPart, pendingTail, ok := strings.Cut(string(in.SessionKey), ":pending-"); ok && agentPart != "" && pendingTail != "" {
					if t, exists := hub.Store.GetTask(pendingTail); exists && string(t.Agent) == agentPart && t.SessionKey != "" {
						resolvedKey = t.SessionKey
					}
				}
				focusPayload["focusSessionKey"] = resolvedKey
				msg = "Agent Bridge board focused: " + string(resolvedKey)
			}
			if !s.WaitUnavailable {
				if tasks := hub.Store.UnwatchedRunningMCPTasks(resolvedKey); len(tasks) > 0 {
					ids := make([]string, len(tasks))
					for i, t := range tasks {
						ids[i] = t.ID
					}
					msg += " [WARNING: running task " + strings.Join(ids, ", ") + " has NO active waitCommand attached yet — run waitCommand via background run_command before ending your turn, or you will NOT be woken up when it finishes.]"
				}
			}
			return TextResult(msg, focusPayload), nil
		},
	})

	s.AddTool(&ToolDef{
		Name:        "agent_list_sessions",
		Title:       "List External Agent Sessions",
		Description: "List live managed, hot-attached, and historical sessions across Codex, OMP, and Pi.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent": map[string]any{"type": "string", "enum": []string{"", "codex", "omp", "pi"}},
				"limit": map[string]any{"type": "integer"},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (*ToolResult, error) {
			var in struct {
				Agent core.AgentKind `json:"agent"`
				Limit int            `json:"limit"`
			}
			_ = json.Unmarshal(raw, &in)
			if in.Limit <= 0 {
				in.Limit = defaultModelSessionLimit
			}
			list := hub.RefreshSessions(ctx, in.Agent, in.Limit)
			if len(list) > in.Limit {
				list = list[:in.Limit]
			}
			b, _ := json.Marshal(toModelSessions(list))
			return TextResult(string(b), nil), nil
		},
	})

	s.AddTool(&ToolDef{
		Name:        "agent_list_models",
		Title:       "List External Agent Models",
		Description: "List available models and supported reasoning/thinking levels discovered locally for Codex, OMP, and Pi.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent":   map[string]any{"type": "string", "enum": []string{"", "codex", "omp", "pi"}},
				"refresh": map[string]any{"type": "boolean"},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (*ToolResult, error) {
			var in struct {
				Agent   core.AgentKind `json:"agent"`
				Refresh bool           `json:"refresh"`
			}
			_ = json.Unmarshal(raw, &in)
			models := hub.ListModels(ctx, in.Agent, in.Refresh)
			b, _ := json.Marshal(models)
			return TextResult(string(b), nil), nil
		},
	})

	s.AddTool(&ToolDef{
		Name:        "agent_get_task",
		Title:       "Get External Agent Task",
		Description: "Inspect a task's status and result by task_id, or list recent tasks when omitted.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task_id":        map[string]any{"type": "string"},
				"limit":          map[string]any{"type": "integer"},
				"include_prompt": map[string]any{"type": "boolean", "description": "Include original dispatch prompt (omitted by default to save context tokens)."},
			},
		},
		Handler: func(_ context.Context, raw json.RawMessage) (*ToolResult, error) {
			var in struct {
				TaskID        string `json:"task_id"`
				Limit         int    `json:"limit"`
				IncludePrompt bool   `json:"include_prompt"`
			}
			_ = json.Unmarshal(raw, &in)
			if in.TaskID != "" {
				t, ok := hub.Store.GetTask(in.TaskID)
				if !ok {
					return nil, fmt.Errorf("task not found: %s", in.TaskID)
				}
				view := toModelTask(t, in.IncludePrompt, false)
				switch t.Status {
				case core.TaskCompleted, core.TaskFailed, core.TaskAborted:
					hub.Store.MarkTaskDelivered(t.ID)
				case core.TaskRunning:
					if !t.WaitAttached && !s.WaitUnavailable {
						policy := hub.Store.Policy()
						view.WaitCommand = formatWaitCommand(runtime.GOOS, exePath, s.WaitEndpoint, policy.WaitTimeoutSec, policy.WaitMaxResultChars, t.ID)
						view.NextAction = fmt.Sprintf("Run waitCommand now via background run_command (WaitMsBeforeAsync=500, NotificationTimeoutSeconds=%d) instead of polling agent_get_task.", policy.WaitTimeoutSec)
					}
				}
				b, _ := json.Marshal(view)
				return TextResult(string(b), nil), nil
			}
			if in.Limit <= 0 {
				in.Limit = defaultModelTaskLimit
			}
			tasks := hub.Store.ListTasks(in.Limit)
			views := make([]modelTaskView, len(tasks))
			for i, t := range tasks {
				views[i] = toModelTask(t, in.IncludePrompt, true)
			}
			b, _ := json.Marshal(views)
			return TextResult(string(b), nil), nil
		},
	})

	s.AddTool(&ToolDef{
		Name:        "agent_control",
		Title:       "Control External Agent Session",
		Description: "Abort, steer, follow_up, switch model, or close a running/managed session.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":     map[string]any{"type": "string", "enum": []string{"abort", "steer", "follow_up", "set_model", "close"}},
				"task_id":    map[string]any{"type": "string"},
				"agent":      map[string]any{"type": "string", "enum": []string{"codex", "omp", "pi"}},
				"session_id": map[string]any{"type": "string"},
				"message":    map[string]any{"type": "string"},
				"model":      map[string]any{"type": "string"},
				"reasoning":  map[string]any{"type": "string"},
			},
			"required": []string{"action"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (*ToolResult, error) {
			var in struct {
				Action    string         `json:"action"`
				TaskID    string         `json:"task_id"`
				Agent     core.AgentKind `json:"agent"`
				SessionID string         `json:"session_id"`
				Message   string         `json:"message"`
				Model     string         `json:"model"`
				Reasoning string         `json:"reasoning"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, err
			}
			if in.Action == "abort" && in.TaskID != "" {
				if err := hub.AbortTask(in.TaskID); err != nil {
					return nil, err
				}
				return TextResult("Aborted task "+in.TaskID, nil), nil
			}
			if err := hub.ControlSession(ctx, in.Agent, in.SessionID, core.ControlAction{
				Action:    in.Action,
				Message:   in.Message,
				Model:     in.Model,
				Reasoning: in.Reasoning,
			}); err != nil {
				return nil, err
			}
			return TextResult("Control action applied: "+in.Action, nil), nil
		},
	})

	// --- App-only tools (hidden from model, zero context token cost) ---

	s.AddTool(&ToolDef{
		Name:        "app_snapshot",
		Description: "Fetch full board snapshot for UI.",
		Meta:        metaAppOnly(),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"include_models": map[string]any{"type": "boolean"},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (*ToolResult, error) {
			var in struct {
				IncludeModels bool `json:"include_models"`
			}
			_ = json.Unmarshal(raw, &in)
			return TextResult("ok", buildSnapshot(ctx, "", in.IncludeModels)), nil
		},
	})

	s.AddTool(&ToolDef{
		Name:        "app_wait_events",
		Description: "Long-poll incremental board events via Go channels (no polling loop, no local TCP port).",
		Meta:        metaAppOnly(),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cursor":        map[string]any{"type": "integer"},
				"state_version": map[string]any{"type": "integer"},
				"session_key":   map[string]any{"type": "string"},
				"timeout_ms":    map[string]any{"type": "integer"},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (*ToolResult, error) {
			var in struct {
				Cursor       int64           `json:"cursor"`
				StateVersion uint64          `json:"state_version"`
				SessionKey   core.SessionKey `json:"session_key"`
				TimeoutMs    int             `json:"timeout_ms"`
			}
			_ = json.Unmarshal(raw, &in)
			if in.TimeoutMs <= 0 || in.TimeoutMs > 25000 {
				in.TimeoutMs = 15000
			}
			waitCtx, cancel := context.WithTimeout(ctx, time.Duration(in.TimeoutMs)*time.Millisecond)
			defer cancel()

			events, latest := hub.Store.WaitUpdates(waitCtx, in.Cursor, in.SessionKey, 200, in.StateVersion)
			nextVer, sessions, tasks := hub.Store.StateSince(in.StateVersion, 60)
			out := map[string]any{
				"instanceId":   instanceID,
				"cursor":       latest,
				"stateVersion": nextVer,
				"events":       events,
			}
			if sessions != nil {
				out["sessions"] = hub.AttachLiveMetrics(sessions)
				out["policy"] = hub.Store.Policy()
			}
			if tasks != nil {
				out["tasks"] = tasks
			}
			return TextResult("ok", out), nil
		},
	})

	s.AddTool(&ToolDef{
		Name:        "app_dispatch",
		Description: "Dispatch or intervene directly from the board UI.",
		Meta:        metaAppOnly(),
		InputSchema: map[string]any{"type": "object"},
		Handler: func(_ context.Context, raw json.RawMessage) (*ToolResult, error) {
			var req core.DispatchRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, err
			}
			req.DispatchedBy = "ui"
			if req.SessionID == "" && req.Alias == "" && !req.Resume && !req.AttachHot {
				req.NewSession = true
			}
			task, err := hub.DispatchAsync(req)
			if err != nil {
				return nil, err
			}
			return TextResult("ok", map[string]any{"task": task}), nil
		},
	})

	s.AddTool(&ToolDef{
		Name:        "app_control",
		Description: "Control or rename a session, abort all tasks, or update per-session memory policy from the board UI.",
		Meta:        metaAppOnly(),
		InputSchema: map[string]any{"type": "object"},
		Handler: func(ctx context.Context, raw json.RawMessage) (*ToolResult, error) {
			var in struct {
				Action      string            `json:"action"`
				TaskID      string            `json:"taskId"`
				Agent       core.AgentKind    `json:"agent"`
				SessionID   string            `json:"sessionId"`
				SessionKeys []core.SessionKey `json:"sessionKeys"`
				Alias       string            `json:"alias"`
				Message     string            `json:"message"`
				Model       string            `json:"model"`
				Reasoning   string            `json:"reasoning"`
				core.ResourcePolicy
			}
			in.ResourcePolicy = hub.Store.Policy()
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, err
			}
			if in.Action == "dismiss_onboarding" {
				hub.Store.MarkOnboardingSeen()
				return TextResult("ok", map[string]any{"ok": true, "onboardingSeen": true}), nil
			}
			if in.Action == "copy" {
				if err := clipboard.WriteText(in.Message); err != nil {
					return nil, err
				}
				return TextResult("ok", map[string]any{"ok": true}), nil
			}
			if in.Action == "delete" {
				if err := hub.DeleteSession(ctx, in.Agent, in.SessionID); err != nil {
					return nil, err
				}
				return TextResult("ok", map[string]any{"ok": true, "deleted": []core.SessionKey{core.MakeSessionKey(in.Agent, in.SessionID)}}), nil
			}
			if in.Action == "delete_batch" {
				deleted, failed := hub.DeleteSessions(ctx, in.SessionKeys)
				return TextResult("ok", map[string]any{"ok": len(failed) == 0, "deleted": deleted, "failed": failed}), nil
			}
			if in.Action == "abort_all" {
				n := hub.AbortAll()
				return TextResult("ok", map[string]any{"aborted": n}), nil
			}
			if in.Action == "set_policy" {
				pol := hub.Store.SetPolicy(in.ResourcePolicy)
				return TextResult("ok", map[string]any{"policy": pol}), nil
			}
			if in.Action == "rename" && in.Agent != "" && in.SessionID != "" {
				s := hub.Store.UpsertSession(core.SessionInfo{
					Key:       core.MakeSessionKey(in.Agent, in.SessionID),
					Agent:     in.Agent,
					SessionID: in.SessionID,
					Alias:     in.Alias,
				})
				return TextResult("ok", map[string]any{"session": s}), nil
			}
			if in.Action == "abort" && in.TaskID != "" {
				if err := hub.AbortTask(in.TaskID); err != nil {
					return nil, err
				}
				return TextResult("ok", map[string]any{"ok": true}), nil
			}
			if err := hub.ControlSession(ctx, in.Agent, in.SessionID, core.ControlAction{
				Action:    in.Action,
				Message:   in.Message,
				Model:     in.Model,
				Reasoning: in.Reasoning,
			}); err != nil {
				return nil, err
			}
			return TextResult("ok", map[string]any{"ok": true}), nil
		},
	})

	s.AddTool(&ToolDef{
		Name:        "app_models",
		Description: "Load or refresh model catalog from the board UI.",
		Meta:        metaAppOnly(),
		InputSchema: map[string]any{"type": "object"},
		Handler: func(ctx context.Context, raw json.RawMessage) (*ToolResult, error) {
			var in struct {
				Agent   core.AgentKind `json:"agent"`
				Refresh bool           `json:"refresh"`
			}
			_ = json.Unmarshal(raw, &in)
			if in.Agent == "" {
				current := loadCatalog(ctx, in.Refresh)
				return TextResult("ok", map[string]any{"models": current.models, "health": current.health}), nil
			}
			return TextResult("ok", map[string]any{"models": hub.ListModels(ctx, in.Agent, in.Refresh)}), nil
		},
	})

	s.AddTool(&ToolDef{
		Name:        "app_history",
		Description: "Load historical transcript messages for previewing a selected session in the board UI.",
		Meta:        metaAppOnly(),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent":      map[string]any{"type": "string"},
				"session_id": map[string]any{"type": "string"},
				"limit":      map[string]any{"type": "integer"},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (*ToolResult, error) {
			var in struct {
				Agent     core.AgentKind `json:"agent"`
				SessionID string         `json:"session_id"`
				Limit     int            `json:"limit"`
			}
			_ = json.Unmarshal(raw, &in)
			msgs, err := hub.LoadHistory(ctx, in.Agent, in.SessionID, in.Limit)
			if err != nil {
				return nil, err
			}
			return TextResult("ok", map[string]any{"messages": msgs}), nil
		},
	})

	s.AddTool(&ToolDef{
		Name:        "app_extensions",
		Description: "Install, uninstall, or query optional Pi/OMP hot-attach TUI extensions.",
		Meta:        metaAppOnly(),
		InputSchema: map[string]any{"type": "object"},
		Handler: func(_ context.Context, raw json.RawMessage) (*ToolResult, error) {
			var in struct {
				Action string         `json:"action"` // "list", "install", "uninstall"
				Agent  core.AgentKind `json:"agent"`
			}
			_ = json.Unmarshal(raw, &in)
			switch in.Action {
			case "install":
				if _, err := extmgr.Install(in.Agent); err != nil {
					return nil, err
				}
			case "uninstall":
				if _, err := extmgr.Uninstall(in.Agent); err != nil {
					return nil, err
				}
			}
			return TextResult("ok", map[string]any{"extensions": extmgr.ListStatuses()}), nil
		},
	})

	s.AddTool(&ToolDef{
		Name:        "app_update",
		Description: "Check for upstream GitHub Release updates or apply hot self-update from the board UI.",
		Meta:        metaAppOnly(),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"status", "check", "apply"}},
				"force":  map[string]any{"type": "boolean"},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (*ToolResult, error) {
			if upd == nil {
				return nil, fmt.Errorf("updater is not configured")
			}
			var in struct {
				Action string `json:"action"`
				Force  *bool  `json:"force"`
			}
			_ = json.Unmarshal(raw, &in)
			switch in.Action {
			case "check":
				force := true
				if in.Force != nil {
					force = *in.Force
				}
				return TextResult("ok", map[string]any{"update": upd.Check(ctx, force)}), nil
			case "apply":
				force := in.Force != nil && *in.Force
				applyRes, checkRes, err := upd.Apply(ctx, force)
				if err != nil {
					return nil, err
				}
				return TextResult("ok", map[string]any{"result": applyRes, "update": checkRes}), nil
			default:
				return TextResult("ok", map[string]any{"update": upd.Cached()}), nil
			}
		},
	})
}
