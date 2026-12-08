package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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

func TestStripShellWrapperAndClassifyCommand(t *testing.T) {
	if got := StripShellWrapper(`/bin/zsh -lc "rg -n 'ass_outline_color|ass_color' CreateSomething/Settings"`); got != `rg -n 'ass_outline_color|ass_color' CreateSomething/Settings` {
		t.Fatalf("StripShellWrapper zsh: got %q", got)
	}
	if got := StripShellWrapper(`powershell.exe -NoProfile -Command "git status"`); got != `git status` {
		t.Fatalf("StripShellWrapper powershell: got %q", got)
	}
	if got := StripShellWrapper(`cmd.exe /c "dir src"`); got != `dir src` {
		t.Fatalf("StripShellWrapper cmd: got %q", got)
	}

	act, name, sum, unwrapped := ClassifyShellCommand(`/bin/zsh -lc "rg -n 'ass_outline_color|ass_color' CreateSomething/Settings"`)
	if act != "search" || name != "search" || !strings.Contains(sum, "ass_outline_color|ass_color") || !strings.HasPrefix(unwrapped, "rg -n") {
		t.Fatalf("ClassifyShellCommand rg: act=%q name=%q sum=%q unwrapped=%q", act, name, sum, unwrapped)
	}

	act, name, sum, _ = ClassifyShellCommand(`/bin/bash -lc "sed -n '1,80p' Sources/SettingDetailModel.swift"`)
	if act != "read" || name != "read" || !strings.Contains(sum, "SettingDetailModel.swift") {
		t.Fatalf("ClassifyShellCommand sed -n: act=%q name=%q sum=%q", act, name, sum)
	}

	act, name, _, _ = ClassifyShellCommand(`/bin/zsh -lc "go test ./... > out.log"`)
	if act != "run" || name != "shell" {
		t.Fatalf("ClassifyShellCommand redirect must stay run: act=%q name=%q", act, name)
	}

	if got := StripANSI("\x1b[32mPASS\x1b[0m\r\nok\tpkg"); got != "PASS\nok\tpkg" {
		t.Fatalf("StripANSI: got %q", got)
	}

	out, isErr := CleanRolloutToolOutput(json.RawMessage(`"Chunk ID: abc\nWall time: 0.12 seconds\nProcess exited with code 1\nOutput:\n\u001b[31mboom\u001b[0m\n"`), 4096)
	if !isErr || out != "boom" {
		t.Fatalf("CleanRolloutToolOutput: out=%q isErr=%v", out, isErr)
	}
}

type fakeDeleterAdapter struct {
	kind    AgentKind
	deleted []string
}

func (f *fakeDeleterAdapter) Kind() AgentKind                                    { return f.kind }
func (f *fakeDeleterAdapter) DisplayName() string                                { return string(f.kind) }
func (f *fakeDeleterAdapter) CheckHealth(context.Context) (string, string, error) { return "1.0", "", nil }
func (f *fakeDeleterAdapter) ListModels(context.Context, bool) ([]ModelInfo, error) {
	return nil, nil
}
func (f *fakeDeleterAdapter) DiscoverSessions(context.Context, int) ([]SessionInfo, error) {
	return nil, nil
}
func (f *fakeDeleterAdapter) Dispatch(context.Context, DispatchRequest, EmitFunc) (string, string, error) {
	return "", "", nil
}
func (f *fakeDeleterAdapter) Control(context.Context, string, ControlAction) error { return nil }
func (f *fakeDeleterAdapter) Close() error                                         { return nil }
func (f *fakeDeleterAdapter) DeleteSession(_ context.Context, sid, _ string) error {
	f.deleted = append(f.deleted, sid)
	return nil
}

func TestPluginOwnedDeletionGuard(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	reg := NewRegistry()
	codexAd := &fakeDeleterAdapter{kind: AgentCodex}
	piAd := &fakeDeleterAdapter{kind: AgentPI}
	reg.Register(codexAd)
	reg.Register(piAd)
	hub := NewHub(reg, store)

	// 1. Plugin-owned session migrated from pending key must remain owned & deletable.
	store.MarkOwned("codex:pending-t1")
	store.MigrateSession("codex:pending-t1", "codex:real-plugin-1")
	store.UpsertSession(SessionInfo{
		Key:        "codex:real-plugin-1",
		Agent:      AgentCodex,
		SessionID:  "real-plugin-1",
		Originator: "codex_vscode",
		Mode:       ModeManaged,
		Status:     TaskCompleted,
	})
	if !store.IsPluginOwned("codex:real-plugin-1") {
		t.Fatal("expected migrated plugin session to be owned")
	}

	// 2. Native Codex Desktop session resumed via plugin must NEVER be deletable.
	store.PutTask(&TaskRecord{
		ID:         "t-resume",
		Agent:      AgentCodex,
		SessionKey: "codex:desktop-main",
		SessionID:  "desktop-main",
		Mode:       ModeManaged,
		Status:     TaskCompleted,
	})
	store.UpsertSession(SessionInfo{
		Key:        "codex:desktop-main",
		Agent:      AgentCodex,
		SessionID:  "desktop-main",
		Originator: "Codex Desktop",
		Mode:       ModeManaged,
		Status:     TaskCompleted,
	})
	if store.IsPluginOwned("codex:desktop-main") {
		t.Fatal("native Codex Desktop session must not be marked pluginOwned")
	}
	if err := hub.DeleteSession(context.Background(), AgentCodex, "desktop-main"); err == nil {
		t.Fatal("expected deleting native Codex Desktop session to fail")
	}

	// 3. Discovered external Pi history must not be deletable.
	store.UpsertSession(SessionInfo{
		Key:       "pi:external-cli",
		Agent:     AgentPI,
		SessionID: "external-cli",
		Mode:      ModeHistory,
		Status:    TaskCompleted,
	})
	if err := hub.DeleteSession(context.Background(), AgentPI, "external-cli"); err == nil {
		t.Fatal("expected deleting external Pi history to fail")
	}

	// 4. Deleting plugin-owned session removes store state and calls adapter deleter.
	if err := hub.DeleteSession(context.Background(), AgentCodex, "real-plugin-1"); err != nil {
		t.Fatalf("unexpected delete error: %v", err)
	}
	if _, ok := store.GetSession("codex:real-plugin-1"); ok {
		t.Fatal("deleted session should be removed from store")
	}
	if len(codexAd.deleted) != 1 || codexAd.deleted[0] != "real-plugin-1" {
		t.Fatalf("expected adapter DeleteSession call, got %+v", codexAd.deleted)
	}
	_ = store.Close()
}

func TestOnboardingSeenPersistence(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	if store.OnboardingSeen() {
		t.Fatal("new store should not have onboardingSeen=true")
	}
	store.MarkOnboardingSeen()
	if !store.OnboardingSeen() {
		t.Fatal("expected onboardingSeen=true after MarkOnboardingSeen")
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	reloaded := NewStore(dir)
	defer reloaded.Close()
	if !reloaded.OnboardingSeen() {
		t.Fatal("expected onboardingSeen=true to persist across restarts")
	}
}

func TestNormalizeRequestPathsExpandsTilde(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no user home dir")
	}
	req := DispatchRequest{
		Cwd:        "~/work/demo",
		OutputDir:  "~/out",
		OutputFile: "~/out/fig.png",
		Images:     []string{"~/ref/a.png", "/abs/b.png"},
		AddDirs:    []string{"~"},
	}
	normalizeRequestPaths(&req)
	if req.Cwd != filepath.Join(home, "work", "demo") {
		t.Fatalf("Cwd = %q", req.Cwd)
	}
	if req.OutputDir != filepath.Join(home, "out") || req.OutputFile != filepath.Join(home, "out", "fig.png") {
		t.Fatalf("OutputDir=%q OutputFile=%q", req.OutputDir, req.OutputFile)
	}
	if req.Images[0] != filepath.Join(home, "ref", "a.png") || req.Images[1] != "/abs/b.png" {
		t.Fatalf("Images = %+v", req.Images)
	}
	if req.AddDirs[0] != home {
		t.Fatalf("AddDirs = %+v", req.AddDirs)
	}
}

func TestWaitTimeoutPolicyPersistence(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	if got := store.Policy().WaitTimeoutSec; got != DefaultWaitTimeoutSec {
		t.Fatalf("default WaitTimeoutSec = %d, want %d", got, DefaultWaitTimeoutSec)
	}
	pol := store.SetPolicy(ResourcePolicy{SoftWarnMB: 2048, HardLimitMB: 0, WaitTimeoutSec: 3600})
	if pol.WaitTimeoutSec != 3600 {
		t.Fatalf("updated WaitTimeoutSec = %d, want 3600", pol.WaitTimeoutSec)
	}
	// Updating memory policy with WaitTimeoutSec=0 preserves the configured timeout.
	pol2 := store.SetPolicy(ResourcePolicy{SoftWarnMB: 1024, HardLimitMB: 2048})
	if pol2.WaitTimeoutSec != 3600 {
		t.Fatalf("preserved WaitTimeoutSec = %d, want 3600", pol2.WaitTimeoutSec)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	reloaded := NewStore(dir)
	defer reloaded.Close()
	if got := reloaded.Policy().WaitTimeoutSec; got != 3600 {
		t.Fatalf("reloaded WaitTimeoutSec = %d, want 3600", got)
	}
}
