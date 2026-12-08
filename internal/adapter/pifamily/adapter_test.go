package pifamily

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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
	if len(pis) != 2 || pis[0].ContextWindow != 500000 || len(pis[0].ReasoningLevels) == 0 || len(pis[1].ReasoningLevels) != 0 {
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

	msgs, err := readSessionHistory(context.Background(), p, 20)
	if err != nil || len(msgs) != 3 || msgs[0].Role != "user" || msgs[1].Role != "thinking" || msgs[2].Text != "明白，说中文。" {
		t.Fatalf("unexpected session history: %+v err=%v", msgs, err)
	}
}

func TestReadSessionHistoryToolsAndTailBuffer(t *testing.T) {
	p := filepath.Join(t.TempDir(), "tools.jsonl")
	lines := `{"type":"message","timestamp":"2026-12-08T10:00:00Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc-1","name":"bash","arguments":{"command":"/bin/zsh -lc \"rg -n foo src\""}}]}}` + "\n" +
		`{"type":"message","timestamp":"2026-12-08T10:00:01Z","message":{"role":"toolResult","toolCallId":"tc-1","toolName":"bash","isError":true,"content":[{"type":"text","text":"\u001b[31merror: no match\u001b[0m"}]}}` + "\n"
	_ = os.WriteFile(p, []byte(lines), 0o644)

	msgs, err := readSessionHistory(context.Background(), p, 20)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected 1 tool history entry, got %+v err=%v", msgs, err)
	}
	if msgs[0].ToolAction != "search" || msgs[0].ToolName != "search" || msgs[0].Command != "rg -n foo src" || msgs[0].Output != "error: no match" || !msgs[0].IsError {
		t.Fatalf("unexpected pi tool history: %+v", msgs[0])
	}

	tb := newTailBuffer(8)
	_, _ = tb.Write([]byte("abcdef"))
	_, _ = tb.Write([]byte("123456"))
	if got := tb.String(); got != "ef123456" {
		t.Fatalf("tailBuffer expected ef123456, got %q", got)
	}
}
