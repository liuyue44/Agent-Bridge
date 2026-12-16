package main

import (
	"flag"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/antigravity/agent-bridge/internal/ipc"
)

func TestWaitTimeoutAfterTaskID(t *testing.T) {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	timeout := fs.Int("timeout", defaultWaitTimeoutSec, "")
	mode := fs.String("mode", "all", "")
	ids := parseWaitArgs(fs, []string{"--mode", "any", "t1", "t2", "--timeout", "600"})
	if *timeout != 600 || *mode != "any" || !slices.Equal(ids, []string{"t1", "t2"}) {
		t.Fatalf("timeout=%d mode=%q ids=%v", *timeout, *mode, ids)
	}
}

func TestWaitTimeoutActivity(t *testing.T) {
	at := time.Now().Add(-time.Minute)
	out := formatWaitOutput(&ipc.WaitResponse{TimedOut: true, Tasks: []*core.TaskRecord{{
		Status: core.TaskRunning, LastActivity: "retry", LastEventAt: at,
	}}}, false, 200)
	if got := out.Tasks[0]; !out.TimedOut || got.LastActivity != "retry" || !got.LastEventAt.Equal(at) || got.IdleSec < 60 {
		t.Fatalf("missing timeout activity: %+v", out)
	}
}

func TestFormatWaitOutputCompactAndTruncate(t *testing.T) {
	longResult := strings.Repeat("汉", 600) + "END"
	resp := &ipc.WaitResponse{
		Type: "wait_result",
		Tasks: []*core.TaskRecord{
			{
				ID:         "tsk_1",
				Agent:      core.AgentCodex,
				SessionKey: "codex:s1",
				SessionID:  "s1",
				Prompt:     "very long prompt that should not echo back",
				Status:     core.TaskCompleted,
				Result:     longResult,
			},
		},
	}

	compact := formatWaitOutput(resp, false, 200)
	if len(compact.Tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(compact.Tasks))
	}
	got := compact.Tasks[0]
	if got.Prompt != "" {
		t.Fatalf("expected prompt omitted by default, got %q", got.Prompt)
	}
	if !got.ResultTruncated {
		t.Fatalf("expected ResultTruncated=true")
	}
	if !utf8.ValidString(got.Result) {
		t.Fatalf("truncated result is not valid UTF-8")
	}
	if !strings.HasSuffix(got.Result, "END") {
		t.Fatalf("expected tail preserved, got %q", got.Result[len(got.Result)-20:])
	}

	full := formatWaitOutput(resp, true, 0)
	if full.Tasks[0].Prompt != resp.Tasks[0].Prompt {
		t.Fatalf("expected prompt included when includePrompt=true")
	}
	if full.Tasks[0].ResultTruncated || full.Tasks[0].Result != longResult {
		t.Fatalf("expected untruncated result when maxResultChars=0")
	}
}
