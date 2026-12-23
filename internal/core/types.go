package core

import (
	"context"
	"time"
)

type AgentKind string

const (
	AgentCodex AgentKind = "codex"
	AgentOMP   AgentKind = "omp"
	AgentPI    AgentKind = "pi"
)

type SessionMode string

const (
	ModeManaged SessionMode = "managed"
	ModeHot     SessionMode = "hot"
	ModeHistory SessionMode = "history"
)

type TaskStatus string

const (
	TaskQueued    TaskStatus = "queued"
	TaskRunning   TaskStatus = "running"
	TaskCompleted TaskStatus = "completed"
	TaskFailed    TaskStatus = "failed"
	TaskAborted   TaskStatus = "aborted"
)

// SessionKey uniquely identifies a conversation across multiple concurrent sessions per agent.
type SessionKey string

func MakeSessionKey(agent AgentKind, sessionID string) SessionKey {
	return SessionKey(string(agent) + ":" + sessionID)
}

const (
	DefaultWaitTimeoutSec     = 1800
	DefaultWaitMaxResultChars = 12000
	DefaultSessionReuseSec    = 1800
	DefaultRenderMaxKB        = 64
)

type ResourcePolicy struct {
	SoftWarnMB         int `json:"softWarnMb"`                   // UI highlight threshold per session process tree (default 1536)
	HardLimitMB        int `json:"hardLimitMb"`                  // optional per-session process-tree memory cap (0 = monitor & tree-kill only)
	IdleTimeoutSec     int `json:"idleTimeoutSec,omitempty"`     // Codex stream silence warning (0 = disabled)
	WaitTimeoutSec     int `json:"waitTimeoutSec,omitempty"`     // default agent-bridge wait timeout in seconds (default 1800)
	WaitMaxResultChars int `json:"waitMaxResultChars,omitempty"` // wait result limit in runes per task (-1 = unlimited)
	ReuseWindowSec     int `json:"reuseWindowSec,omitempty"`     // auto-reuse window in seconds for idle same-cwd sessions (default 1800; -1 = disabled)
	RenderMaxKB        int `json:"renderMaxKb,omitempty"`        // message text limit in KiB (-1 = unlimited)
}

type SubagentInfo struct {
	ID        string     `json:"id"`
	ParentID  string     `json:"parentId"`
	Role      string     `json:"role,omitempty"`
	Title     string     `json:"title,omitempty"`
	Status    TaskStatus `json:"status"`
	UpdatedAt time.Time  `json:"updatedAt,omitempty"`
}

type SessionMetrics struct {
	MemoryMB     float64 `json:"memoryMb,omitempty"`
	PeakMemoryMB float64 `json:"peakMemoryMb,omitempty"`
	LimitMB      int     `json:"limitMb,omitempty"`
	ActiveProcs  int     `json:"activeProcs,omitempty"`
}

type SessionInfo struct {
	Key           SessionKey     `json:"key"`
	Agent         AgentKind      `json:"agent"`
	SessionID     string         `json:"sessionId"`
	Alias         string         `json:"alias,omitempty"`
	Title         string         `json:"title,omitempty"`
	Mode          SessionMode    `json:"mode"`
	Status        TaskStatus     `json:"status"`
	Cwd           string         `json:"cwd,omitempty"`
	Model         string         `json:"model,omitempty"`
	Thinking      string         `json:"thinking,omitempty"`
	Sandbox       string         `json:"sandbox,omitempty"`
	SessionFile   string         `json:"sessionFile,omitempty"`
	Source        string         `json:"source,omitempty"`     // e.g. "vscode", "cli", "exec"
	Originator    string         `json:"originator,omitempty"` // e.g. "codex_vscode", "Codex Desktop"
	PluginOwned   bool           `json:"pluginOwned,omitempty"`
	ActiveTask    string         `json:"activeTaskId,omitempty"`
	LastActivity  string         `json:"lastActivity,omitempty"`
	LastEventAt   time.Time      `json:"lastEventAt,omitempty,omitzero"`
	LiveStatus    string         `json:"liveStatus,omitempty"`
	StartedAt     *time.Time     `json:"startedAt,omitempty"`
	MemoryMB      float64        `json:"memoryMb,omitempty"`
	PeakMemoryMB  float64        `json:"peakMemoryMb,omitempty"`
	MemoryLimitMB int            `json:"memoryLimitMb,omitempty"`
	ActiveProcs   int            `json:"activeProcs,omitempty"`
	Subagents     []SubagentInfo `json:"subagents,omitempty"`
	UpdatedAt     time.Time      `json:"updatedAt"`
}

type ModelInfo struct {
	Agent            AgentKind `json:"agent"`
	Provider         string    `json:"provider,omitempty"`
	ID               string    `json:"id"`
	Selector         string    `json:"selector"`
	DisplayName      string    `json:"displayName,omitempty"`
	ContextWindow    int       `json:"contextWindow,omitempty"`
	ReasoningLevels  []string  `json:"reasoningLevels,omitempty"`
	DefaultReasoning string    `json:"defaultReasoning,omitempty"`
	IsDefault        bool      `json:"isDefault,omitempty"`
}

type DispatchRequest struct {
	TaskID          string    `json:"taskId"`
	DispatchedBy    string    `json:"dispatchedBy,omitempty"`
	Agent           AgentKind `json:"agent"`
	SessionID       string    `json:"sessionId,omitempty"`
	Alias           string    `json:"alias,omitempty"`
	NewSession      bool      `json:"newSession,omitempty"`
	ReusedSession   bool      `json:"reusedSession,omitempty"`
	AutoReused      bool      `json:"autoReused,omitempty"`
	AttachHot       bool      `json:"attachHot,omitempty"`
	Resume          bool      `json:"resume,omitempty"`
	Prompt          string    `json:"prompt"`
	DeliverAs       string    `json:"deliverAs,omitempty"` // "", "steer", "followUp"
	Cwd             string    `json:"cwd,omitempty"`
	Model           string    `json:"model,omitempty"`
	ReasoningEffort string    `json:"reasoningEffort,omitempty"`
	Sandbox         string    `json:"sandbox,omitempty"` // "read-only", "workspace-write", "danger-full-access"
	Tools           []string  `json:"tools,omitempty"`
	Images          []string  `json:"images,omitempty"`
	AddDirs         []string  `json:"addDirs,omitempty"`
	OutputDir       string    `json:"outputDir,omitempty"`
	OutputFile      string    `json:"outputFile,omitempty"`
	Worktree        bool      `json:"worktree,omitempty"`
	IdleTimeoutSec  int       `json:"-"` // from ResourcePolicy
	MemoryLimitMB   int       `json:"memoryLimitMb,omitempty"` // per-session process-tree memory cap (Windows Job Object)
}

type TaskRecord struct {
	ID              string      `json:"id"`
	DispatchedBy    string      `json:"dispatchedBy,omitempty"`
	WaitAttached    bool        `json:"waitAttached,omitempty"`
	ResultDelivered bool        `json:"resultDelivered,omitempty"`
	Agent           AgentKind   `json:"agent"`
	SessionKey      SessionKey  `json:"sessionKey"`
	SessionID       string      `json:"sessionId"`
	Alias           string      `json:"alias,omitempty"`
	Mode            SessionMode `json:"mode"`
	Prompt          string      `json:"prompt"`
	Model           string      `json:"model,omitempty"`
	Reasoning       string      `json:"reasoning,omitempty"`
	Sandbox         string      `json:"sandbox,omitempty"`
	Cwd             string      `json:"cwd,omitempty"`
	Status          TaskStatus  `json:"status"`
	Result          string      `json:"result,omitempty"`
	GeneratedImages []string    `json:"generatedImages,omitempty"`
	IsImage         bool        `json:"isImage,omitempty"`
	ReusedSession   bool        `json:"reusedSession,omitempty"`
	AutoReused      bool        `json:"autoReused,omitempty"`
	Error           string      `json:"error,omitempty"`
	LastActivity    string      `json:"lastActivity,omitempty"`
	LastEventAt     time.Time   `json:"lastEventAt,omitempty,omitzero"`
	CreatedAt       time.Time   `json:"createdAt"`
	UpdatedAt       time.Time   `json:"updatedAt"`
	FinishedAt      *time.Time  `json:"finishedAt,omitempty"`
}

// IdleSeconds measures stream silence, not time since the last metadata change.
func IdleSeconds(status TaskStatus, lastEventAt time.Time) int64 {
	if status != TaskRunning || lastEventAt.IsZero() {
		return 0
	}
	return max(0, int64(time.Since(lastEventAt)/time.Second))
}

type EventKind string

const (
	EventSessionUpdate EventKind = "session_update"
	EventTaskStarted   EventKind = "task_started"
	EventDelta         EventKind = "delta"
	EventThinking      EventKind = "thinking"
	EventToolStart     EventKind = "tool_start"
	EventToolOutput    EventKind = "tool_output"
	EventToolEnd       EventKind = "tool_end"
	EventMessage       EventKind = "message"
	EventTaskDone      EventKind = "task_done"
	EventTaskError     EventKind = "task_error"
	EventTaskDelivered EventKind = "task_delivered"
	EventStatus        EventKind = "status"
)

type Event struct {
	Seq        int64      `json:"seq"`
	Timestamp  time.Time  `json:"timestamp"`
	Kind       EventKind  `json:"kind"`
	Agent      AgentKind  `json:"agent"`
	SessionKey SessionKey `json:"sessionKey,omitempty"`
	SessionID  string     `json:"sessionId,omitempty"`
	TaskID     string     `json:"taskId,omitempty"`
	Role       string     `json:"role,omitempty"`
	Text       string     `json:"text,omitempty"`
	ToolName   string         `json:"toolName,omitempty"`
	ToolAction string         `json:"toolAction,omitempty"`
	ToolCallID string         `json:"toolCallId,omitempty"`
	Command    string         `json:"command,omitempty"`
	Output     string         `json:"output,omitempty"`
	ExitCode   *int           `json:"exitCode,omitempty"`
	DurationMs int64          `json:"durationMs,omitempty"`
	Images     []string       `json:"images,omitempty"`
	IsError    bool           `json:"isError,omitempty"`
	Meta       map[string]any `json:"meta,omitempty"`
}

type ControlAction struct {
	Action    string `json:"action"` // "abort", "steer", "follow_up", "set_model", "close"
	Message   string `json:"message,omitempty"`
	Model     string `json:"model,omitempty"`
	Reasoning string `json:"reasoning,omitempty"`
}

type EmitFunc func(Event)

// HotBridge exposes active TUI extension sessions connected over local IPC (Named Pipe).
type HotBridge interface {
	ListHotSessions(agent AgentKind) []SessionInfo
	HasHotSession(agent AgentKind, sessionID string) bool
	DispatchHot(ctx context.Context, agent AgentKind, sessionID, taskID, prompt, deliverAs string, emit EmitFunc) (string, error)
	ControlHotSession(ctx context.Context, agent AgentKind, sessionID string, act ControlAction) error
}

type HistoryMessage struct {
	Role       string    `json:"role"` // "user" | "assistant" | "thinking" | "tool"
	Text       string    `json:"text"`
	ToolName   string    `json:"toolName,omitempty"`
	ToolAction string    `json:"toolAction,omitempty"`
	Command    string    `json:"command,omitempty"`
	Output     string    `json:"output,omitempty"`
	IsError    bool      `json:"isError,omitempty"`
	Timestamp  time.Time `json:"timestamp,omitempty"`
}

// HistoryLoader is an optional capability adapters implement to preview past transcripts.
type HistoryLoader interface {
	LoadHistory(ctx context.Context, sessionID string, limit, maxTextBytes int) ([]HistoryMessage, error)
}

// MetricsProvider is an optional capability adapters implement to expose live per-session process memory.
type MetricsProvider interface {
	SessionMetrics() map[string]SessionMetrics
}

// SessionDeleter is an optional capability adapters implement to permanently delete
// plugin-created sessions from the underlying agent's local storage.
type SessionDeleter interface {
	DeleteSession(ctx context.Context, sessionID string, sessionFile string) error
}

// Adapter is the pluggable interface each external CLI agent implements.
type Adapter interface {
	Kind() AgentKind
	DisplayName() string
	CheckHealth(ctx context.Context) (version string, path string, err error)
	ListModels(ctx context.Context, refresh bool) ([]ModelInfo, error)
	DiscoverSessions(ctx context.Context, limit int) ([]SessionInfo, error)
	Dispatch(ctx context.Context, req DispatchRequest, emit EmitFunc) (finalSessionID string, finalText string, err error)
	Control(ctx context.Context, sessionID string, act ControlAction) error
	Close() error
}
