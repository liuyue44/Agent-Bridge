package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestStoreWaitEventsAndRingCap(t *testing.T) {
	s := NewStore(t.TempDir())
	defer s.Close()

	for i := 0; i < defaultRingLimit+200; i++ {
		s.AppendEvent(Event{Kind: EventDelta, Agent: AgentCodex, SessionKey: "codex:s1", Text: "x"})
	}
	if len(s.events) != defaultRingLimit {
		t.Fatalf("expected ring capped at %d, got %d", defaultRingLimit, len(s.events))
	}

	cursor := s.LatestSeq()
	go func() {
		time.Sleep(25 * time.Millisecond)
		s.AppendEvent(Event{Kind: EventMessage, Agent: AgentCodex, SessionKey: "codex:s1", Text: "hello"})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	evs, latest := s.WaitEvents(ctx, cursor, "codex:s1", 10)
	if len(evs) != 1 || evs[0].Text != "hello" || latest != cursor+1 {
		t.Fatalf("unexpected wait result: len=%d latest=%d", len(evs), latest)
	}
}

func TestStoreEventTruncationAndPersistenceFlush(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)

	huge := strings.Repeat("中", eventTextLimit)
	ev := s.AppendEvent(Event{Kind: EventDelta, Agent: AgentCodex, SessionKey: "codex:s1", Text: huge})
	if len(ev.Text) > eventTextLimit || !utf8.ValidString(ev.Text) || !strings.HasSuffix(ev.Text, "[truncated]") {
		t.Fatalf("unexpected truncated event: len=%d validUTF8=%v", len(ev.Text), utf8.ValidString(ev.Text))
	}

	s.PutTask(&TaskRecord{ID: "t-persist", Status: TaskCompleted, Result: "saved", CreatedAt: time.Now()})
	if err := s.Close(); err != nil {
		t.Fatalf("Close flush error: %v", err)
	}

	reloaded := NewStore(dir)
	defer reloaded.Close()
	got, ok := reloaded.GetTask("t-persist")
	if !ok || got.Result != "saved" {
		t.Fatalf("expected persisted task after flush, got %+v ok=%v", got, ok)
	}
}

func TestStoreStateVersionIncremental(t *testing.T) {
	s := NewStore("")
	ver1, _, _ := s.StateSince(0, 10)
	verSame, sess, tasks := s.StateSince(ver1, 10)
	if verSame != ver1 || sess != nil || tasks != nil {
		t.Fatalf("expected nil snapshot when stateVersion unchanged: ver=%d", verSame)
	}

	go func() {
		time.Sleep(25 * time.Millisecond)
		s.UpsertSession(SessionInfo{Agent: AgentOMP, SessionID: "s-ver", Status: TaskRunning})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _ = s.WaitUpdates(ctx, s.LatestSeq(), "", 10, ver1)
	ver2, sess2, _ := s.StateSince(ver1, 10)
	if ver2 <= ver1 || len(sess2) != 1 {
		t.Fatalf("expected stateVersion bump and 1 session, got ver2=%d len=%d", ver2, len(sess2))
	}
}

func TestStoreWaitTasksAllAndAny(t *testing.T) {
	s := NewStore(t.TempDir())
	defer s.Close()

	s.PutTask(&TaskRecord{ID: "t1", Status: TaskRunning, CreatedAt: time.Now()})
	s.PutTask(&TaskRecord{ID: "t2", Status: TaskRunning, CreatedAt: time.Now()})

	go func() {
		time.Sleep(25 * time.Millisecond)
		s.PutTask(&TaskRecord{ID: "t1", Status: TaskCompleted, Result: "ok1", CreatedAt: time.Now()})
		time.Sleep(40 * time.Millisecond)
		s.PutTask(&TaskRecord{ID: "t2", Status: TaskCompleted, Result: "ok2", CreatedAt: time.Now()})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	anyDone := s.WaitTasks(ctx, []string{"t1", "t2"}, "any")
	if len(anyDone) != 1 || anyDone[0].ID != "t1" {
		t.Fatalf("expected t1 first in any mode, got %+v", anyDone)
	}

	allDone := s.WaitTasks(ctx, []string{"t1", "t2"}, "all")
	if len(allDone) != 2 {
		t.Fatalf("expected 2 tasks in all mode, got %d", len(allDone))
	}
}

func TestStoreMigrateSession(t *testing.T) {
	s := NewStore(t.TempDir())
	defer s.Close()

	s.UpsertSession(SessionInfo{
		Key:       "codex:pending-1",
		Agent:     AgentCodex,
		SessionID: "pending-1",
		Alias:     "backend",
		Status:    TaskRunning,
	})
	s.AppendEvent(Event{Kind: EventTaskStarted, Agent: AgentCodex, SessionKey: "codex:pending-1", Text: "hi"})

	s.MigrateSession("codex:pending-1", "codex:real-uuid")
	if _, ok := s.GetSession("codex:pending-1"); ok {
		t.Fatal("pending session should be removed after migrate")
	}
	s.UpsertSession(SessionInfo{
		Key:       "codex:real-uuid",
		Agent:     AgentCodex,
		SessionID: "real-uuid",
		Status:    TaskRunning,
	})
	got, ok := s.GetSession("codex:real-uuid")
	if !ok || got.Alias != "backend" {
		t.Fatalf("expected migrated alias 'backend', got %+v", got)
	}
}

func TestStorePolicyAndSessionEventIsolation(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	p := s.SetPolicy(ResourcePolicy{SoftWarnMB: 1024, HardLimitMB: 2048})
	if p.SoftWarnMB != 1024 || p.HardLimitMB != 2048 {
		t.Fatalf("unexpected policy: %+v", p)
	}
	// Flood s1 beyond perSessionEventLimit; s2 must still retain its events.
	s.AppendEvent(Event{Kind: EventMessage, Agent: AgentPI, SessionKey: "pi:s2", Text: "keep-me"})
	for i := 0; i < perSessionEventLimit+100; i++ {
		s.AppendEvent(Event{Kind: EventDelta, Agent: AgentCodex, SessionKey: "codex:s1", Text: "noise"})
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	evs, _ := s.WaitEvents(ctx, 0, "pi:s2", 10)
	if len(evs) != 1 || evs[0].Text != "keep-me" {
		t.Fatalf("expected pi:s2 event isolated from s1 flood, got %+v", evs)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}
	reloaded := NewStore(dir)
	defer reloaded.Close()
	if rp := reloaded.Policy(); rp.SoftWarnMB != 1024 || rp.HardLimitMB != 2048 {
		t.Fatalf("expected persisted policy, got %+v", rp)
	}
}

func TestSummarizeToolArgs(t *testing.T) {
	if got := SummarizeToolArgs(json.RawMessage(`{"command":"python  scan.py\n--scan"}`)); got != "python scan.py --scan" {
		t.Fatalf("object command summary mismatch: %q", got)
	}
	if got := SummarizeToolArgs(json.RawMessage(`"{\"cmd\":\"git status\",\"cwd\":\"e:/repo\"}"`)); got != "git status" {
		t.Fatalf("encoded string summary mismatch: %q", got)
	}
	if got := SummarizeToolArgs(json.RawMessage(`{"file_path":"web/src/App.tsx"}`)); got != "web/src/App.tsx" {
		t.Fatalf("file_path summary mismatch: %q", got)
	}
	if got := SummarizeToolArgs(json.RawMessage(`null`)); got != "" {
		t.Fatalf("expected empty summary for null, got %q", got)
	}
}
