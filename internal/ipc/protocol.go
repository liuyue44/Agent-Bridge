package ipc

import "github.com/antigravity/agent-bridge/internal/core"

type TaskStatusRequest struct {
	Type    string   `json:"type"`
	TaskIDs []string `json:"taskIds"`
}

type TaskStatusResponse struct {
	Type  string             `json:"type"`
	Tasks []*core.TaskRecord `json:"tasks"`
	Error string             `json:"error,omitempty"`
}

type WaitRequest struct {
	Type       string   `json:"type"`
	TaskIDs    []string `json:"taskIds"`
	Mode       string   `json:"mode"`
	TimeoutSec int      `json:"timeoutSec,omitempty"`
	TimeoutMs  int64    `json:"timeoutMs,omitempty"`
}

type WaitResponse struct {
	Type     string             `json:"type"`
	Tasks    []*core.TaskRecord `json:"tasks"`
	TimedOut bool               `json:"timedOut"`
	Error    string             `json:"error,omitempty"`
}

type HotRegister struct {
	Type        string         `json:"type"`
	Agent       core.AgentKind `json:"agent"`
	SessionID   string         `json:"sessionId"`
	SessionFile string         `json:"sessionFile,omitempty"`
	Title       string         `json:"title,omitempty"`
	Cwd         string         `json:"cwd,omitempty"`
	Model       string         `json:"model,omitempty"`
	Thinking    string         `json:"thinking,omitempty"`
}

type HotEvent struct {
	Type       string         `json:"type"`
	Agent      core.AgentKind `json:"agent"`
	SessionID  string         `json:"sessionId"`
	TaskID     string         `json:"taskId"`
	Kind       core.EventKind `json:"kind"`
	Role       string         `json:"role,omitempty"`
	Text       string         `json:"text,omitempty"`
	ToolName   string         `json:"toolName,omitempty"`
	ToolCallID string         `json:"toolCallId,omitempty"`
	IsError    bool           `json:"isError,omitempty"`
}

type HotDone struct {
	Type      string         `json:"type"`
	Agent     core.AgentKind `json:"agent"`
	SessionID string         `json:"sessionId"`
	TaskID    string         `json:"taskId"`
	Text      string         `json:"text,omitempty"`
	Error     string         `json:"error,omitempty"`
}

type HotPrompt struct {
	Type      string `json:"type"`
	TaskID    string `json:"taskId"`
	Message   string `json:"message"`
	DeliverAs string `json:"deliverAs"`
}

type HotControl struct {
	Type      string `json:"type"`
	Action    string `json:"action"`
	Message   string `json:"message,omitempty"`
	Model     string `json:"model,omitempty"`
	Reasoning string `json:"reasoning,omitempty"`
}
