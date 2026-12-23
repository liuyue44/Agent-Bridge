package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/antigravity/agent-bridge/internal/core"
)

func TestModelActivity(t *testing.T) {
	at := time.Now().Add(-time.Minute)
	s := toModelSessions([]core.SessionInfo{{
		Status: core.TaskRunning, LastActivity: "retry", LastEventAt: at,
	}})[0]
	if s.LastActivity != "retry" || !s.LastEventAt.Equal(at) || s.IdleSec < 60 {
		t.Fatalf("missing session activity: %+v", s)
	}
	task := toModelTask(&core.TaskRecord{Status: core.TaskRunning, LastActivity: "retry", LastEventAt: at}, false, false)
	if task.LastActivity != "retry" || !task.LastEventAt.Equal(at) || task.IdleSec < 60 {
		t.Fatalf("missing task activity: %+v", task)
	}
}

func TestServerHandshakeAndResources(t *testing.T) {
	store := core.NewStore(t.TempDir())
	hub := core.NewHub(core.NewRegistry(), store)
	srv := NewServer("test-bridge", "0.1.0", func() string { return "<html>ok</html>" })
	RegisterBridgeTools(srv, hub, nil)

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"ui://agent-bridge/board.html"}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("serve error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 responses, got %d: %s", len(lines), out.String())
	}

	var listResp struct {
		Result struct {
			Tools []ToolDef `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 14 {
		t.Fatalf("expected 14 registered tools (6 model + 8 app-only), got %d", len(listResp.Result.Tools))
	}
	auxCount := 0
	for _, tool := range listResp.Result.Tools {
		if uiMeta, ok := tool.Meta["com.google.antigravity/ui"].(map[string]any); ok {
			if eps, ok := uiMeta["entrypoints"].([]any); ok && len(eps) > 0 {
				auxCount++
			}
		}
	}
	if auxCount != 1 {
		t.Fatalf("expected exactly 1 tool with UI entrypoints (no duplicate menu entries), got %d", auxCount)
	}
	if !strings.Contains(lines[2], "text/html;profile=mcp-app") || !strings.Contains(lines[2], "<html>ok</html>") {
		t.Fatalf("unexpected resource response: %s", lines[2])
	}
}

func TestModelToolsReturnCompactPayloads(t *testing.T) {
	store := core.NewStore(t.TempDir())
	longTitle := strings.Repeat("测", 150)
	longPrompt := strings.Repeat("P", 500)
	longResult := strings.Repeat("结", 300)
	store.UpsertSession(core.SessionInfo{
		Key:         "codex:s1",
		Agent:       core.AgentCodex,
		SessionID:   "s1",
		Title:       longTitle,
		Mode:        core.ModeManaged,
		Status:      core.TaskCompleted,
		SessionFile: "/tmp/secret-ui-only.jsonl",
		MemoryMB:    512,
	})
	store.PutTask(&core.TaskRecord{
		ID:         "tsk_1",
		Agent:      core.AgentCodex,
		SessionKey: "codex:s1",
		SessionID:  "s1",
		Prompt:     longPrompt,
		Status:     core.TaskCompleted,
		Result:     longResult,
	})

	hub := core.NewHub(core.NewRegistry(), store)
	srv := NewServer("test-bridge", "0.2.2", func() string { return "<html>ok</html>" })
	RegisterBridgeTools(srv, hub, nil)

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"agent_open_board","arguments":{"session_key":"codex:s1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"agent_list_sessions","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"agent_get_task","arguments":{"task_id":"tsk_1"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"agent_get_task","arguments":{}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("serve error: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 responses, got %d", len(lines))
	}

	type toolResp struct {
		ID     int        `json:"id"`
		Result ToolResult `json:"result"`
	}
	byID := make(map[int]ToolResult, len(lines))
	for _, line := range lines {
		var r toolResp
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("unmarshal tool response: %v", err)
		}
		byID[r.ID] = r.Result
	}

	// 1. agent_open_board: only focusSessionKey in structuredContent, no heavy snapshot.
	openResp := byID[1]
	sc, ok := openResp.StructuredContent.(map[string]any)
	if !ok || sc["focusSessionKey"] != "codex:s1" {
		t.Fatalf("expected focusSessionKey=codex:s1, got %#v", openResp.StructuredContent)
	}
	if _, hasSessions := sc["sessions"]; hasSessions {
		t.Fatalf("agent_open_board must not embed full sessions snapshot in model result")
	}
	if _, hasModels := sc["models"]; hasModels {
		t.Fatalf("agent_open_board must not embed full models catalog in model result")
	}

	// 2. agent_list_sessions: compact text only, no structuredContent duplication, no UI-only fields.
	sessResp := byID[2]
	if sessResp.StructuredContent != nil {
		t.Fatalf("expected nil structuredContent for agent_list_sessions, got %#v", sessResp.StructuredContent)
	}
	sessText := sessResp.Content[0].Text
	if strings.Contains(sessText, "sessionFile") || strings.Contains(sessText, "memoryMb") {
		t.Fatalf("unexpected UI-only fields in session summary: %s", sessText)
	}
	if strings.Contains(sessText, longTitle) {
		t.Fatalf("expected long title to be truncated")
	}

	// 3. agent_get_task (single): omits prompt by default, keeps full result, nil structuredContent.
	taskResp := byID[3]
	if taskResp.StructuredContent != nil {
		t.Fatalf("expected nil structuredContent for agent_get_task")
	}
	taskText := taskResp.Content[0].Text
	if strings.Contains(taskText, longPrompt) {
		t.Fatalf("agent_get_task should omit prompt by default")
	}
	if !strings.Contains(taskText, longResult) {
		t.Fatalf("agent_get_task single lookup should keep full result")
	}

	// 4. agent_get_task (list): previews truncated result, omits prompt.
	listResp := byID[4]
	listText := listResp.Content[0].Text
	if !strings.Contains(listText, `"resultTruncated":true`) || strings.Contains(listText, longResult) {
		t.Fatalf("expected truncated preview in task list: %s", listText)
	}
}

func TestAppOnboardingDismissFlow(t *testing.T) {
	store := core.NewStore(t.TempDir())
	defer store.Close()
	hub := core.NewHub(core.NewRegistry(), store)
	srv := NewServer("test-bridge", "0.3.1", func() string { return "<html>ok</html>" })
	RegisterBridgeTools(srv, hub, nil)

	call := func(line string) map[string]any {
		t.Helper()
		var out bytes.Buffer
		if err := srv.Serve(context.Background(), strings.NewReader(line+"\n"), &out); err != nil {
			t.Fatalf("serve error: %v", err)
		}
		var r struct {
			Result struct {
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &r); err != nil {
			t.Fatalf("unmarshal %q: %v", out.String(), err)
		}
		return r.Result.StructuredContent
	}

	r1 := call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"app_snapshot","arguments":{"include_models":false}}}`)
	if r1["onboardingSeen"] != false {
		t.Fatalf("expected initial onboardingSeen=false, got %#v", r1["onboardingSeen"])
	}
	r2 := call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"app_control","arguments":{"action":"dismiss_onboarding"}}}`)
	if r2["onboardingSeen"] != true {
		t.Fatalf("expected onboardingSeen=true after dismiss, got %#v", r2)
	}
	r3 := call(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"app_snapshot","arguments":{"include_models":false}}}`)
	if r3["onboardingSeen"] != true {
		t.Fatalf("expected persisted onboardingSeen=true in next snapshot, got %#v", r3)
	}
	r4 := call(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"app_control","arguments":{"action":"set_policy","softWarnMb":1536,"hardLimitMb":0,"waitTimeoutSec":3600,"waitMaxResultChars":48000,"renderMaxKb":128}}}`)
	pol, ok := r4["policy"].(map[string]any)
	if !ok || pol["waitTimeoutSec"] != float64(3600) || pol["waitMaxResultChars"] != float64(48000) || pol["renderMaxKb"] != float64(128) {
		t.Fatalf("unexpected set_policy response: %#v", r4)
	}

	// agent_open_board must resolve migrated pending-<taskId> focus keys to the real sessionKey.
	store.PutTask(&core.TaskRecord{
		ID:         "tsk_mig",
		Agent:      core.AgentCodex,
		SessionKey: "codex:real-uuid-99",
		SessionID:  "real-uuid-99",
		Status:     core.TaskRunning,
	})
	r5 := call(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"agent_open_board","arguments":{"session_key":"codex:pending-tsk_mig"}}}`)
	if r5["focusSessionKey"] != "codex:real-uuid-99" {
		t.Fatalf("expected migrated focusSessionKey=codex:real-uuid-99, got %#v", r5)
	}
	// Mismatched agent prefix must NOT resolve across agents.
	r6 := call(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"agent_open_board","arguments":{"session_key":"pi:pending-tsk_mig"}}}`)
	if r6["focusSessionKey"] != "pi:pending-tsk_mig" {
		t.Fatalf("expected cross-agent pending key to stay untouched, got %#v", r6)
	}
	if id, _ := r1["instanceId"].(string); id == "" {
		t.Fatalf("expected non-empty instanceId in app_snapshot, got %#v", r1["instanceId"])
	}
}

type waitTestAdapter struct{ core.Adapter }

func (waitTestAdapter) Kind() core.AgentKind { return core.AgentCodex }
func (waitTestAdapter) DisplayName() string  { return "Codex" }
func (waitTestAdapter) CheckHealth(context.Context) (string, string, error) {
	return "", "", nil
}
func (waitTestAdapter) ListModels(context.Context, bool) ([]core.ModelInfo, error) {
	return nil, nil
}
func (waitTestAdapter) DiscoverSessions(context.Context, int) ([]core.SessionInfo, error) {
	return nil, nil
}
func (waitTestAdapter) Dispatch(context.Context, core.DispatchRequest, core.EmitFunc) (string, string, error) {
	return "", "done", nil
}

func TestDispatchWaitResultPolicy(t *testing.T) {
	hub := core.NewHub(core.NewRegistry(), core.NewStore(""))
	defer hub.Close()
	hub.Registry.Register(waitTestAdapter{})
	srv := NewServer("test-bridge", "test", nil)
	RegisterBridgeTools(srv, hub, nil)

	for _, tc := range []struct{ policy, want int }{{24000, 24000}, {-1, 0}} {
		args := fmt.Sprintf(`{"action":"set_policy","waitMaxResultChars":%d}`, tc.policy)
		if _, err := srv.toolIndex["app_control"].Handler(t.Context(), json.RawMessage(args)); err != nil {
			t.Fatal(err)
		}
		res, err := srv.toolIndex["agent_dispatch"].Handler(t.Context(), json.RawMessage(`{"agent":"codex","prompt":"test","new_session":true}`))
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(res.Content[0].Text), &payload); err != nil {
			t.Fatal(err)
		}
		suffix := fmt.Sprintf(" --max-result-chars %d %s", tc.want, payload["taskId"])
		cmd, _ := payload["waitCommand"].(string)
		if payload["waitMaxResultChars"] != float64(tc.want) || !strings.HasSuffix(cmd, suffix) {
			t.Fatalf("unexpected dispatch for limit %d: %v", tc.policy, payload)
		}
		action, _ := payload["nextAction"].(string)
		if !strings.Contains(action, "does NOT auto-wake") || !strings.Contains(action, fmt.Sprintf("WaitMsBeforeAsync=500, NotificationTimeoutSeconds=%.0f", payload["waitTimeoutSec"])) {
			t.Fatalf("missing background wait instructions: %s", action)
		}
		if task, _ := hub.Store.GetTask(payload["taskId"].(string)); task.DispatchedBy != "mcp" {
			t.Fatalf("wrong dispatch source: %+v", task)
		}
	}

	srv.WaitUnavailable = true
	res, err := srv.toolIndex["agent_dispatch"].Handler(t.Context(), json.RawMessage(`{"agent":"codex","prompt":"offline","new_session":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if text := res.Content[0].Text; !strings.Contains(text, `"nextAction":"IPC wait is unavailable`) || strings.Contains(text, "waitCommand") {
		t.Fatalf("unexpected offline guidance: %s", text)
	}
	res, err = srv.toolIndex["app_dispatch"].Handler(t.Context(), json.RawMessage(`{"agent":"codex","prompt":"board","dispatchedBy":"mcp"}`))
	if err != nil {
		t.Fatal(err)
	}
	if task := res.StructuredContent.(map[string]any)["task"].(*core.TaskRecord); task.DispatchedBy != "ui" {
		t.Fatalf("wrong board dispatch source: %+v", task)
	}
}

func TestBoardAndTaskWaitGuidance(t *testing.T) {
	store := core.NewStore("")
	hub := core.NewHub(core.NewRegistry(), store)
	defer hub.Close()
	srv := NewServer("test-bridge", "test", nil)
	srv.WaitEndpoint = "test-pipe"
	RegisterBridgeTools(srv, hub, nil)
	call := func(name, args string) *ToolResult {
		t.Helper()
		res, err := srv.toolIndex[name].Handler(t.Context(), json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	task := core.TaskRecord{ID: "tsk_1", Agent: core.AgentCodex, SessionKey: "codex:s", Status: core.TaskRunning, DispatchedBy: "mcp"}
	store.PutTask(&task)
	const focus = `{"session_key":"codex:pending-tsk_1"}`
	const single = `{"task_id":"tsk_1"}`
	board := call("agent_open_board", focus)
	sc := board.StructuredContent.(map[string]any)
	if len(sc) != 1 || sc["focusSessionKey"] != task.SessionKey || !strings.Contains(board.Content[0].Text, "tsk_1 has NO active waitCommand") {
		t.Fatalf("missing focused warning: %+v", board)
	}
	if text := call("agent_open_board", `{"session_key":"codex:other"}`).Content[0].Text; text != "Agent Bridge board focused: codex:other" {
		t.Fatalf("warning leaked to another session: %s", text)
	}
	if text := call("agent_get_task", single).Content[0].Text; !strings.Contains(text, " wait --pipe test-pipe tsk_1") || !strings.Contains(text, "background run_command") {
		t.Fatalf("missing recovery command: %s", text)
	}
	checkQuiet := func() {
		t.Helper()
		if text := call("agent_open_board", "{}").Content[0].Text; text != "Agent Bridge board opened." {
			t.Fatalf("unexpected board warning: %s", text)
		}
		if text := call("agent_get_task", single).Content[0].Text; strings.Contains(text, "waitCommand") || strings.Contains(text, "nextAction") {
			t.Fatalf("unexpected guidance: %s", text)
		}
	}
	srv.WaitUnavailable = true
	checkQuiet()
	srv.WaitUnavailable = false

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	v, _, _ := store.StateSince(0, 0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		store.WaitTasks(ctx, []string{task.ID}, "all")
	}()
	store.WaitUpdates(ctx, 0, "", 1, v)
	if !store.HasActiveWaiter(task.ID) {
		t.Fatal("waiter did not attach")
	}
	checkQuiet()
	cancel()
	<-done
	task.Status = core.TaskCompleted
	store.PutTask(&task)
	if text := call("agent_get_task", "{}").Content[0].Text; strings.Contains(text, "waitCommand") || strings.Contains(text, "nextAction") {
		t.Fatalf("task list included wait guidance: %s", text)
	}
	if got, _ := store.GetTask(task.ID); got.ResultDelivered {
		t.Fatal("list consumed the result")
	}
	checkQuiet()
	if got, _ := store.GetTask(task.ID); !got.ResultDelivered {
		t.Fatal("single lookup did not mark delivery")
	}
}

func TestFormatWaitCommandAndSessionLimit(t *testing.T) {
	if got := formatWaitCommand("windows", `C:\Users\20642\bin\agent-bridge.exe`, "", core.DefaultWaitTimeoutSec, core.DefaultWaitMaxResultChars, "tsk_1"); got != `C:\Users\20642\bin\agent-bridge.exe wait tsk_1` {
		t.Fatalf("unexpected clean Windows waitCommand: %q", got)
	}
	if got := formatWaitCommand("windows", `C:\Users\John Doe\bin\agent-bridge.exe`, `\\.\pipe\bridge-9`, 600, 48000, "tsk_2"); got != `& 'C:\Users\John Doe\bin\agent-bridge.exe' wait --pipe \\.\pipe\bridge-9 --timeout 600 --max-result-chars 48000 tsk_2` {
		t.Fatalf("unexpected spaced Windows waitCommand: %q", got)
	}
	if got := formatWaitCommand("darwin", `/Users/a $b/agent-bridge`, `/tmp/my sock.sock`, core.DefaultWaitTimeoutSec, 0, "tsk_3"); got != `'/Users/a $b/agent-bridge' wait --pipe '/tmp/my sock.sock' tsk_3` {
		t.Fatalf("unexpected Unix waitCommand: %q", got)
	}
	if got := formatWaitCommand("linux", "agent-bridge", "", core.DefaultWaitTimeoutSec, -1, "tsk_4"); got != "agent-bridge wait --max-result-chars 0 tsk_4" {
		t.Fatalf("unexpected unlimited waitCommand: %q", got)
	}

	store := core.NewStore("")
	store.UpsertSession(core.SessionInfo{Key: "codex:s1", Agent: core.AgentCodex, SessionID: "s1", Mode: core.ModeHistory})
	store.UpsertSession(core.SessionInfo{Key: "codex:s2", Agent: core.AgentCodex, SessionID: "s2", Mode: core.ModeHistory})
	hub := core.NewHub(core.NewRegistry(), store)
	srv := NewServer("test-bridge", "0.3.13", func() string { return "" })
	RegisterBridgeTools(srv, hub, nil)

	var out bytes.Buffer
	line := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"agent_list_sessions","arguments":{"limit":1}}}` + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(line), &out); err != nil {
		t.Fatalf("serve error: %v", err)
	}
	var resp struct {
		Result ToolResult `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var listed []modelSessionSummary
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &listed); err != nil {
		t.Fatalf("unmarshal sessions: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("expected agent_list_sessions(limit=1) to return 1 session, got %d", len(listed))
	}
}
