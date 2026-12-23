package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/antigravity/agent-bridge/internal/ipc"
)

func transcript(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func dispatchLine(id, prefix string, seconds int) string {
	payload, _ := json.Marshal(map[string]any{
		"agent":          "codex",
		"taskId":         id,
		"waitCommand":    prefix + " " + id,
		"waitTimeoutSec": seconds,
	})
	step, _ := json.Marshal(map[string]any{
		"step_index": 100,
		"source":     "MODEL",
		"type":       "GENERIC",
		"status":     "DONE",
		"content":    "Created At: ...\nCompleted At: ...\n" + string(payload),
	})
	return string(step)
}

func TestExtractTurnDispatchedTasks(t *testing.T) {
	first := dispatchLine("tsk_1", "bridge wait", 600)
	for _, boundary := range []string{"USER_INPUT", "SYSTEM_MESSAGE"} {
		path := transcript(t, dispatchLine("tsk_old", "bridge wait", 60),
			fmt.Sprintf(`{"type":%q}`, boundary), first,
			`{"type":"GENERIC","content":"{\"taskId\":\"tsk_off\",\"waitCommand\":\"cmd\",\"waitUnavailable\":true}"}`,
			dispatchLine("not_a_task", "bridge wait", 0),
			dispatchLine("tsk_2", "bridge wait", 900), first, "truncated...")
		tasks := extractTurnDispatchedTasks(path)
		if len(tasks) != 2 || tasks[0].TaskID != "tsk_1" || tasks[0].WaitTimeoutSec != 600 ||
			tasks[1].TaskID != "tsk_2" || tasks[1].WaitCommand != "bridge wait tsk_2" {
			t.Fatalf("%s: unexpected tasks: %+v", boundary, tasks)
		}
	}
	path := transcript(t, dispatchLine("tsk_old", "bridge wait", 60), strings.Repeat("x", 512<<10), first, "")
	if tasks := extractTurnDispatchedTasks(path); len(tasks) != 1 || tasks[0].TaskID != "tsk_1" {
		t.Fatalf("tail limit: %+v", tasks)
	}
}

func TestWaitEndpoint(t *testing.T) {
	for command, want := range map[string]string{
		`bridge wait tsk_a`:                                                  ipc.DefaultEndpoint(),
		`bridge wait --pipe \\.\pipe\bridge-1 tsk_a`:                         `\\.\pipe\bridge-1`,
		`& 'C:\My wait App\bridge.exe' wait --pipe 'my ''pipe''' tsk_a`:      "my 'pipe'",
		`'/my wait app/bridge' wait --pipe '/tmp/a'\''s pipe' --timeout 60 tsk_a`: "/tmp/a's pipe",
	} {
		if got := waitEndpoint(command); got != want {
			t.Errorf("%q: got %q, want %q", command, got, want)
		}
	}
}

func TestStopHookSkipsQuery(t *testing.T) {
	line := dispatchLine("tsk_a", "bridge wait", 0)
	path := transcript(t, line)
	check := func(reason, path, prompt string, idle, continuing bool) {
		t.Helper()
		in := stopHookInput{TerminationReason: reason, TranscriptPath: path, LastUserInput: prompt, FullyIdle: idle, ContinuationActive: continuing}
		if out := evaluateStopHook(in, nil); out != (stopHookOutput{}) {
			t.Fatalf("expected allow for %+v, got %+v", in, out)
		}
	}
	check("USER_CANCELED", path, "", true, false)
	check("NO_TOOL_CALL", path, "", false, false)
	check("NO_TOOL_CALL", path, "", true, true)
	for _, prompt := range []string{"放养", "不用等", "不要等", "别等", "Fire-and-Forget", "fire and forget", "don't wait", "DO NOT WAIT", "no wait"} {
		check("NO_TOOL_CALL", path, prompt, true, false)
	}
	check("NO_TOOL_CALL", "  ", "", true, false)
	check("NO_TOOL_CALL", path+".missing", "", true, false)
	check("NO_TOOL_CALL", transcript(t, line, `{"type":"USER_INPUT"}`), "", true, false)
}

func TestStopHookTaskStates(t *testing.T) {
	in := stopHookInput{TerminationReason: "NO_TOOL_CALL", FullyIdle: true,
		TranscriptPath: transcript(t, dispatchLine("tsk_a", "bridge wait", 0))}
	for _, tc := range []struct {
		task core.TaskRecord
		want string
	}{
		{core.TaskRecord{Status: core.TaskRunning}, "bridge wait tsk_a"},
		{core.TaskRecord{Status: core.TaskRunning, WaitAttached: true}, ""},
		{core.TaskRecord{Status: core.TaskCompleted}, `agent_get_task(task_id="tsk_a")`},
		{core.TaskRecord{Status: core.TaskFailed}, `agent_get_task(task_id="tsk_a")`},
		{core.TaskRecord{Status: core.TaskCompleted, ResultDelivered: true}, ""},
		{core.TaskRecord{Status: core.TaskAborted}, ""},
	} {
		tc.task.ID = "tsk_a"
		out := evaluateStopHook(in, func(endpoint string, ids []string) ([]*core.TaskRecord, error) {
			if endpoint != ipc.DefaultEndpoint() || !slices.Equal(ids, []string{"tsk_a"}) {
				t.Fatalf("unexpected query: %s %v", endpoint, ids)
			}
			return []*core.TaskRecord{&tc.task}, nil
		})
		if tc.want == "" {
			if out != (stopHookOutput{}) {
				t.Errorf("unexpected continuation for %+v: %+v", tc.task, out)
			}
		} else if out.Decision != "continue" || !strings.Contains(out.Reason, tc.want) {
			t.Errorf("missing %q for %s: %+v", tc.want, tc.task.Status, out)
		}
		if tc.task.Status == core.TaskRunning && !tc.task.WaitAttached && !strings.Contains(out.Reason, "NotificationTimeoutSeconds=1800") {
			t.Errorf("missing default timeout: %s", out.Reason)
		}
	}
	out := evaluateStopHook(in, func(string, []string) ([]*core.TaskRecord, error) {
		return nil, errors.New("offline")
	})
	if out != (stopHookOutput{}) {
		t.Fatalf("IPC error blocked stop: %+v", out)
	}
}

func TestStopHookConcurrentTasks(t *testing.T) {
	const prefix = "& 'C:\\My wait App\\bridge.exe' wait --pipe '/tmp/my pipe' --timeout 600"
	in := stopHookInput{TerminationReason: "NO_TOOL_CALL", FullyIdle: true,
		TranscriptPath: transcript(t,
			dispatchLine("tsk_a", prefix, 600),
			dispatchLine("tsk_b", "bridge wait --pipe other --timeout 900", 900),
			dispatchLine("tsk_c", prefix, 600),
			dispatchLine("tsk_done", prefix, 600))}
	queries := make(map[string][]string)
	out := evaluateStopHook(in, func(endpoint string, ids []string) ([]*core.TaskRecord, error) {
		queries[endpoint] = ids
		var tasks []*core.TaskRecord
		for _, id := range ids {
			status := core.TaskRunning
			if id == "tsk_done" {
				status = core.TaskCompleted
			}
			tasks = append(tasks, &core.TaskRecord{ID: id, Status: status})
		}
		return tasks, nil
	})
	if len(queries) != 2 || !slices.Equal(queries["/tmp/my pipe"], []string{"tsk_a", "tsk_c", "tsk_done"}) ||
		!slices.Equal(queries["other"], []string{"tsk_b"}) {
		t.Fatalf("unexpected grouping: %v", queries)
	}
	if out.Decision != "continue" || !strings.Contains(out.Reason, `agent_get_task(task_id="tsk_done")`) ||
		!strings.Contains(out.Reason, "WaitMsBeforeAsync=500, NotificationTimeoutSeconds=900") ||
		!strings.Contains(out.Reason, "& 'C:\\My wait App\\bridge.exe' wait --mode all --pipe '/tmp/my pipe' --timeout 600 tsk_a tsk_c\nbridge wait --pipe other --timeout 900 tsk_b") {
		t.Fatalf("unexpected wait instructions: %+v", out)
	}
}
