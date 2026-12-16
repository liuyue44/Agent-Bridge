package pifamily

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/antigravity/agent-bridge/internal/core"
)

func TestParseModels(t *testing.T) {
	ompJSON := `{"models":[{"provider":"opencode-go","kind":"chat","id":"claude-haiku-5-5","selector":"opencode-go/claude-haiku-5-5","name":"Claude Haiku 5.5","contextWindow":100000,"thinking":["low","high"]}]}`
	omps, err := parseOMPModelsJSON([]byte(ompJSON), core.AgentOMP)
	if err != nil || len(omps) != 1 || omps[0].Selector != "opencode-go/claude-haiku-5-5" || len(omps[0].ReasoningLevels) != 2 {
		t.Fatalf("unexpected omp models: %+v err=%v", omps, err)
	}

	piTable := "Warning: ignored\nprovider     model           context  max-out  thinking  images\ncpr          gpt-6.1-sol     500K     128K     yes       yes\nopenai       gpt-4.1         1.0M     32.8K    no        yes\n"
	pis := parsePIModelsTable(piTable, core.AgentPI)
	if len(pis) != 2 || pis[0].ContextWindow != 500000 || len(pis[0].ReasoningLevels) < 5 || !slices.Equal(pis[1].ReasoningLevels, []string{"off"}) {
		t.Fatalf("unexpected pi models: %+v", pis)
	}
}

func TestDiscoverSessions(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "-Desktop-demo")
	_ = os.MkdirAll(proj, 0o755)
	p := filepath.Join(proj, "2026-11-27T10-00-00-000Z_sid-123.jsonl")
	content := `{"type":"title","title":"Fix bridge"}` + "\n" +
		`{"type":"session","version":3,"id":"sid-123","cwd":"E:\\demo"}` + "\n" +
		`{"type":"model_change","provider":"cpr","modelId":"gpt-6.1-sol"}` + "\n"
	_ = os.WriteFile(p, []byte(content), 0o644)

	list, err := discoverSessionFiles(context.Background(), dir, core.AgentOMP, 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("unexpected sessions: %+v err=%v", list, err)
	}
	if list[0].SessionID != "sid-123" || list[0].Title != "Fix bridge" || list[0].Model != "cpr/gpt-6.1-sol" {
		t.Fatalf("unexpected session fields: %+v", list[0])
	}
}

func TestParseRPCEvent(t *testing.T) {
	ev, _, done, err := parseRPCEvent([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"hello"}}`), "s1")
	if err != nil || done || ev == nil || ev.Kind != core.EventDelta || ev.Text != "hello" {
		t.Fatalf("unexpected delta event: %+v done=%v err=%v", ev, done, err)
	}
	_, final, done, err := parseRPCEvent([]byte(`{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":"final answer"}]}]}`), "s1")
	if err != nil || !done || final != "final answer" {
		t.Fatalf("unexpected agent_end: final=%q done=%v err=%v", final, done, err)
	}
}

func TestReadSessionHistoryAndCleanTitle(t *testing.T) {
	if got := cleanDisplayText("\U000f09d1 SHAR: Explain omp"); got != "SHAR: Explain omp" {
		t.Fatalf("unexpected cleaned title: %q", got)
	}
	p := filepath.Join(t.TempDir(), "s.jsonl")
	lines := `{"type":"message","timestamp":"2026-10-29T11:41:52Z","message":{"role":"user","content":[{"type":"text","text":"说中文"}]}}` + "\n" +
		`{"type":"message","timestamp":"2026-10-29T11:41:54Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"plan"},{"type":"text","text":"明白，说中文。"}]}}` + "\n"
	_ = os.WriteFile(p, []byte(lines), 0o644)

	msgs, err := readSessionHistory(context.Background(), p, 20, core.DefaultRenderMaxKB<<10)
	if err != nil || len(msgs) != 3 || msgs[0].Role != "user" || msgs[1].Role != "thinking" || msgs[2].Text != "明白，说中文。" {
		t.Fatalf("unexpected session history: %+v err=%v", msgs, err)
	}
}

func TestReadSessionHistoryRenderLimit(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	text := strings.Repeat("汉", 6000)
	line := `{"type":"message","message":{"role":"assistant","content":"` + text + `"}}`
	if err := os.WriteFile(p, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	const maxText = 16 << 10
	for _, tc := range []struct {
		limit int
		want  string
	}{{maxText, text[:maxText-1] + "\n… [truncated]"}, {0, text}} {
		msgs, err := readSessionHistory(context.Background(), p, 20, tc.limit)
		if err != nil || len(msgs) != 1 || msgs[0].Text != tc.want {
			t.Fatalf("unexpected history for limit %d: len=%d err=%v", tc.limit, len(msgs), err)
		}
	}
}

func TestReadSessionHistoryToolsAndTailBuffer(t *testing.T) {
	p := filepath.Join(t.TempDir(), "tools.jsonl")
	lines := `{"type":"message","timestamp":"2026-12-08T10:00:00Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc-1","name":"bash","arguments":{"command":"/bin/zsh -lc \"rg -n foo src\""}}]}}` + "\n" +
		`{"type":"message","timestamp":"2026-12-08T10:00:01Z","message":{"role":"toolResult","toolCallId":"tc-1","toolName":"bash","isError":true,"content":[{"type":"text","text":"\u001b[31merror: no match\u001b[0m"}]}}` + "\n"
	_ = os.WriteFile(p, []byte(lines), 0o644)

	msgs, err := readSessionHistory(context.Background(), p, 20, core.DefaultRenderMaxKB<<10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected 1 tool history entry, got %+v err=%v", msgs, err)
	}
	if msgs[0].ToolAction != "search" || msgs[0].ToolName != "search" || msgs[0].Command != "rg -n foo src" || msgs[0].Output != "error: no match" || !msgs[0].IsError {
		t.Fatalf("unexpected pi tool history: %+v", msgs[0])
	}

	tb := core.NewTailBuffer(8)
	_, _ = tb.Write([]byte("abcdef"))
	_, _ = tb.Write([]byte("123456"))
	if got := tb.String(); got != "ef123456" {
		t.Fatalf("tailBuffer expected ef123456, got %q", got)
	}
	_, _ = tb.Write([]byte(strings.Repeat("x", 8192) + "last"))
	if got := tb.String(); got != "xxxxlast" {
		t.Fatalf("oversized stderr write: %q", got)
	}
}

func TestPi110RPCProtocolAndToolClassification(t *testing.T) {
	// 1. toolcall_delta must NOT pollute assistant text.
	if ev, _, done, err := parseRPCEventForTurn([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"toolcall_delta","delta":"{\"cmd\":\"rm\"}"}}`), "s1", true, nil); ev != nil || done || err != nil {
		t.Fatalf("toolcall_delta must be ignored, got ev=%+v done=%v err=%v", ev, done, err)
	}

	// 2. Pi lifecycle: agent_end does NOT settle; retries clear prior errors; agent_settled finalizes.
	turn := &activeTurn{doneCh: make(chan turnOutcome, 1)}
	if _, _, done, _ := parseRPCEventForTurn([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"529 overloaded","content":[]}}`), "s1", true, turn); done {
		t.Fatal("message_end error must not finish turn before settled")
	}
	if _, _, done, _ := parseRPCEventForTurn([]byte(`{"type":"agent_end","willRetry":true,"messages":[]}`), "s1", true, turn); done {
		t.Fatal("Pi agent_end must wait for agent_settled")
	}
	if ev, _, _, _ := parseRPCEventForTurn([]byte(`{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"errorMessage":"529 overloaded"}`), "s1", true, turn); ev == nil || ev.Kind != core.EventStatus {
		t.Fatalf("expected status event on auto_retry_start, got %+v", ev)
	}
	parseRPCEventForTurn([]byte(`{"type":"auto_retry_end","success":true,"attempt":1}`), "s1", true, turn)
	if ev, _, _, _ := parseRPCEventForTurn([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"recovered"}]}}`), "s1", true, turn); ev == nil || ev.Text != "recovered" {
		t.Fatalf("expected recovered assistant message, got %+v", ev)
	}
	turn.buf.WriteString("recovered")
	if _, _, done, err := parseRPCEventForTurn([]byte(`{"type":"agent_settled","aborted":false}`), "s1", true, turn); !done || err != nil {
		t.Fatalf("expected settled clean completion, done=%v err=%v", done, err)
	}

	// 3. Final provider error propagates at agent_settled (no fake success).
	errTurn := &activeTurn{doneCh: make(chan turnOutcome, 1)}
	parseRPCEventForTurn([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"quota exceeded","content":[]}}`), "s1", true, errTurn)
	if _, _, done, err := parseRPCEventForTurn([]byte(`{"type":"agent_settled","aborted":false}`), "s1", true, errTurn); !done || err == nil || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("expected provider error at agent_settled, done=%v err=%v", done, err)
	}

	// 4. tool_execution_update deduplicates cumulative snapshots and classifies mcp__/codemode.
	updTurn := &activeTurn{doneCh: make(chan turnOutcome, 1)}
	ev1, _, _, _ := parseRPCEventForTurn([]byte(`{"type":"tool_execution_update","toolCallId":"c1","toolName":"bash","partialResult":{"content":[{"type":"text","text":"line1\n"}]}}`), "s1", true, updTurn)
	ev2, _, _, _ := parseRPCEventForTurn([]byte(`{"type":"tool_execution_update","toolCallId":"c1","toolName":"bash","partialResult":{"content":[{"type":"text","text":"line1\nline2"}]}}`), "s1", true, updTurn)
	if ev1 == nil || ev1.Kind != core.EventToolOutput || ev1.Text != "line1" || ev2 == nil || ev2.Text != "\nline2" {
		t.Fatalf("unexpected tool_execution_update deltas: ev1=%+v ev2=%+v", ev1, ev2)
	}
	if classifyPiToolAction("mcp__playwright__browser_type") != "mcp" || classifyPiToolAction("codemode") != "run" || classifyPiToolAction("powershell") != "run" {
		t.Fatalf("unexpected tool classification")
	}
}

func TestPiExtensionUIAutoCancelAndReadOnlySandbox(t *testing.T) {
	// Verify extension_ui_request dialog receives cancelled extension_ui_response with matching ID.
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	s := &rpcSession{
		stdin:     pw,
		writeGate: make(chan struct{}, 1),
		respWait:  make(map[string]chan rpcResponse),
		doneCh:    make(chan struct{}),
	}
	s.handleLine([]byte(`{"type":"extension_ui_request","id":"ui-42","method":"select","title":"Pick","options":["A","B"]}`))

	got := make(chan map[string]any, 1)
	go func() {
		var m map[string]any
		if json.NewDecoder(pr).Decode(&m) == nil {
			got <- m
		}
	}()
	select {
	case m := <-got:
		if m["type"] != "extension_ui_response" || m["id"] != "ui-42" || m["cancelled"] != true {
			t.Fatalf("unexpected ui response: %+v", m)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for extension_ui_response")
	}

	// Verify read-only sandbox enforces tool allowlist and disables extensions/MCP for Pi.
	piAd := NewPI(nil)
	args, err := piAd.buildLaunchArgs(core.DispatchRequest{Sandbox: "read-only"}, "read-only", "")
	if err != nil || !slices.Contains(args, "--no-extensions") || !slices.Contains(args, "--no-mcp") {
		t.Fatalf("expected --no-extensions and --no-mcp for Pi read-only, got args=%v err=%v", args, err)
	}
	if _, err := piAd.buildLaunchArgs(core.DispatchRequest{Sandbox: "read-only", Tools: []string{"read", "bash"}}, "read-only", ""); err == nil {
		t.Fatal("expected read-only sandbox to reject bash tool")
	}
	if _, err := piAd.buildLaunchArgs(core.DispatchRequest{Sandbox: "read-only", Tools: []string{"+codemode"}}, "read-only", ""); err == nil {
		t.Fatal("expected read-only sandbox to reject incremental +codemode tool")
	}
	if got := parseDisposition(json.RawMessage(`{"disposition":"handled"}`)); got != "handled" {
		t.Fatalf("expected disposition=handled, got %q", got)
	}
}

func TestPiSessionHeaderAndTreeBranchHistory(t *testing.T) {
	p := filepath.Join(t.TempDir(), "branch.jsonl")
	lines := strings.Join([]string{
		`{"type":"session","version":3,"id":"sid-tree","cwd":"/work"}`,
		`{"type":"message","id":"e1","parentId":"","timestamp":"2026-12-11T10:00:00Z","message":{"role":"user","content":"root q"}}`,
		`{"type":"message","id":"e2","parentId":"e1","timestamp":"2026-12-11T10:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"root a"}]}}`,
		`{"type":"message","id":"e3","parentId":"e2","timestamp":"2026-12-11T10:00:02Z","message":{"role":"user","content":"abandoned branch"}}`,
		`{"type":"message","id":"e4","parentId":"e2","timestamp":"2026-12-11T10:00:03Z","message":{"role":"user","content":"active branch"}}`,
		`{"type":"session_info","id":"e5","parentId":"e4","name":"Renamed via /name"}`,
		`{"type":"thinking_level_change","id":"e6","parentId":"e5","thinkingLevel":"high"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(p, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	info, ok := readSessionHeader(p, core.AgentPI, time.Now())
	if !ok || info.Title != "Renamed via /name" || info.Thinking != "high" {
		t.Fatalf("unexpected header: ok=%v info=%+v", ok, info)
	}
	msgs, err := readSessionHistory(context.Background(), p, 20, core.DefaultRenderMaxKB<<10)
	if err != nil || len(msgs) != 3 {
		t.Fatalf("expected 3 active-branch messages (excluding abandoned branch), got %+v err=%v", msgs, err)
	}
	if msgs[0].Text != "root q" || msgs[1].Text != "root a" || msgs[2].Text != "active branch" {
		t.Fatalf("unexpected active branch messages: %+v", msgs)
	}
}
