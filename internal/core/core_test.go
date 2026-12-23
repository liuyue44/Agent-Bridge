package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	if err := os.WriteFile(filepath.Join(dir, "bridge-state.json"), []byte(`{"policy":{"softWarnMb":1536}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s := NewStore(dir)
	if got := s.RenderMaxBytes(); got != DefaultRenderMaxKB<<10 {
		t.Fatalf("legacy policy render limit = %d", got)
	}
	if got := s.Policy().WaitMaxResultChars; got != DefaultWaitMaxResultChars {
		t.Fatalf("legacy policy wait result limit = %d", got)
	}
	for _, tc := range []struct{ in, want int }{{4096, 2048}, {128, 128}, {0, 128}, {1, 16}} {
		if got := s.SetPolicy(ResourcePolicy{RenderMaxKB: tc.in}).RenderMaxKB; got != tc.want {
			t.Fatalf("RenderMaxKB(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}

	huge := strings.Repeat("中", 6000)
	ev := s.AppendEvent(Event{Kind: EventDelta, Agent: AgentCodex, SessionKey: "codex:s1", Text: huge})
	if len(ev.Text) > 16<<10 || !utf8.ValidString(ev.Text) || !strings.HasSuffix(ev.Text, "[truncated]") {
		t.Fatalf("unexpected truncated event: len=%d validUTF8=%v", len(ev.Text), utf8.ValidString(ev.Text))
	}
	s.SetPolicy(ResourcePolicy{RenderMaxKB: -2})
	ev = s.AppendEvent(Event{Kind: EventMessage, Text: huge, Output: huge, Command: huge})
	if ev.Text != huge || len(ev.Output) > toolOutputLimit || len(ev.Command) > toolOutputLimit {
		t.Fatalf("unlimited message sizes: text=%d output=%d command=%d", len(ev.Text), len(ev.Output), len(ev.Command))
	}

	s.PutTask(&TaskRecord{ID: "t-persist", Status: TaskCompleted, Result: "saved", DispatchedBy: "mcp", CreatedAt: time.Now()})
	s.MarkTaskDelivered("t-persist")
	if err := s.Close(); err != nil {
		t.Fatalf("Close flush error: %v", err)
	}

	reloaded := NewStore(dir)
	defer reloaded.Close()
	if reloaded.Policy().RenderMaxKB != -1 || reloaded.RenderMaxBytes() != 0 {
		t.Fatalf("expected persisted unlimited render policy, got %+v", reloaded.Policy())
	}
	got, ok := reloaded.GetTask("t-persist")
	if !ok || got.Result != "saved" || got.DispatchedBy != "mcp" || !got.ResultDelivered || got.WaitAttached {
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

type onWaitContext struct {
	context.Context
	once sync.Once
	hook func()
}

func (c *onWaitContext) Done() <-chan struct{} {
	c.once.Do(c.hook)
	return c.Context.Done()
}

func TestWaitTasksCompletionBeforeSelect(t *testing.T) {
	s := NewStore("")
	s.PutTask(&TaskRecord{ID: "t", Status: TaskRunning})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	// Done is evaluated between unlocking the snapshot and blocking in select.
	wait := &onWaitContext{Context: ctx, hook: func() {
		s.PutTask(&TaskRecord{ID: "t", Status: TaskCompleted})
	}}
	got := s.WaitTasks(wait, []string{"t"}, "all")
	if ctx.Err() != nil || len(got) != 1 || got[0].Status != TaskCompleted || !got[0].ResultDelivered || got[0].WaitAttached {
		t.Fatalf("missed completion: tasks=%v err=%v", got, ctx.Err())
	}
}

func TestWaiterLifecycle(t *testing.T) {
	s := NewStore("")
	s.PutTask(&TaskRecord{ID: "t", Status: TaskRunning, DispatchedBy: "mcp", SessionKey: "codex:a"})
	s.PutTask(&TaskRecord{ID: "other", Status: TaskRunning, DispatchedBy: "mcp", SessionKey: "codex:b"})
	s.PutTask(&TaskRecord{ID: "ui", Status: TaskRunning, DispatchedBy: "ui", SessionKey: "codex:a"})
	s.PutTask(&TaskRecord{ID: "done", Status: TaskCompleted, DispatchedBy: "mcp", SessionKey: "codex:a"})
	if tasks := s.UnwatchedRunningMCPTasks("codex:a"); len(tasks) != 1 || tasks[0].ID != "t" {
		t.Fatalf("unexpected unwatched tasks: %+v", tasks)
	}
	version, _, _ := s.StateSince(0, 0)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	outer := &onWaitContext{Context: ctx, hook: func() {
		v, _, tasks := s.StateSince(version, 0)
		task, _ := s.GetTask("t")
		if v != version+1 || !task.WaitAttached || !s.HasActiveWaiter("t") || len(tasks) != 4 {
			t.Error("first waiter not visible")
		}
		for _, task := range tasks {
			if task.WaitAttached != (task.ID == "t") {
				t.Errorf("incorrect snapshot: %+v", task)
			}
		}
		if unwatched := s.UnwatchedRunningMCPTasks(""); len(unwatched) != 1 || unwatched[0].ID != "other" {
			t.Errorf("unexpected global unwatched tasks: %+v", unwatched)
		}
		innerCtx, stop := context.WithCancel(ctx)
		inner := &onWaitContext{Context: innerCtx, hook: stop}
		got := s.WaitTasks(inner, []string{"t"}, "all")
		if len(got) != 1 || !got[0].WaitAttached || !s.HasActiveWaiter("t") {
			t.Error("inner cancellation detached the outer waiter")
		}
		if next, _, _ := s.StateSince(v, 0); next != v {
			t.Error("overlapping waiters churned the snapshot")
		}
		cancel()
	}}
	got := s.WaitTasks(outer, []string{"done", "t"}, "all")
	if len(got) != 2 || !got[0].ResultDelivered || got[1].ResultDelivered || got[1].WaitAttached {
		t.Fatalf("wrong partial result: %+v", got)
	}
	if v, _, _ := s.StateSince(version, 0); v != version+2 || len(s.taskWaiters) != 0 {
		t.Fatalf("last waiter cleanup: version=%d waiters=%v", v, s.taskWaiters)
	}
}

func TestImmediateWaitDelivery(t *testing.T) {
	s := NewStore("")
	s.PutTask(&TaskRecord{ID: "done", Status: TaskFailed, DispatchedBy: "mcp"})
	s.PutTask(&TaskRecord{ID: "run", Status: TaskRunning})
	v, _, _ := s.StateSince(0, 0)
	got := s.WaitTasks(t.Context(), []string{"run", "done"}, "any")
	if len(got) != 1 || got[0].ID != "done" || !got[0].ResultDelivered {
		t.Fatalf("missing immediate delivery: %+v", got)
	}
	s.MarkTaskDelivered("run")
	s.MarkTaskDelivered("done")
	run, _ := s.GetTask("run")
	done, _ := s.GetTask("done")
	if run.ResultDelivered || !done.ResultDelivered || s.HasActiveWaiter("run") {
		t.Fatalf("unexpected delivery state: %+v %+v", run, done)
	}
	if next, _, _ := s.StateSince(v, 0); next != v {
		t.Fatal("immediate wait changed snapshot version")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	events, _ := s.WaitUpdates(ctx, 0, "", 10, v)
	if len(events) != 1 || events[0].Kind != EventTaskDelivered || events[0].TaskID != "done" {
		t.Fatalf("expected one incremental delivery: %+v", events)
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

	if got := StripShellWrapper(`C:\Program Files\PowerShell\7\pwsh.exe -Command git show --stat 8806e21`); got != `git show --stat 8806e21` {
		t.Fatalf("StripShellWrapper unquoted pwsh path: got %q", got)
	}
	if got := StripShellWrapper(`C:\Program Files\PowerShell\7\pwsh.exe -NoProfile -Command "Get-Content -LiteralPath C:/foo/SKILL.md"`); got != `Get-Content -LiteralPath C:/foo/SKILL.md` {
		t.Fatalf("StripShellWrapper unquoted pwsh quoted cmd: got %q", got)
	}

	act, name, sum, unwrapped := ClassifyShellCommand(`/bin/zsh -lc "rg -n 'ass_outline_color|ass_color' CreateSomething/Settings"`)
	if act != "search" || name != "search" || !strings.Contains(sum, "ass_outline_color|ass_color") || !strings.HasPrefix(unwrapped, "rg -n") {
		t.Fatalf("ClassifyShellCommand rg: act=%q name=%q sum=%q unwrapped=%q", act, name, sum, unwrapped)
	}

	act, name, sum, _ = ClassifyShellCommand(`C:\Program Files\PowerShell\7\pwsh.exe -Command Get-Content -LiteralPath C:/Users/me/SKILL.md`)
	if act != "read" || name != "read" || !strings.Contains(sum, "SKILL.md") {
		t.Fatalf("ClassifyShellCommand pwsh Get-Content: act=%q name=%q sum=%q", act, name, sum)
	}

	act, name, _, _ = ClassifyShellCommand(`/bin/zsh -lc "cat a.txt | tee b.txt"`)
	if act != "run" || name != "shell" {
		t.Fatalf("ClassifyShellCommand pipe to tee must stay run: act=%q name=%q", act, name)
	}

	act, name, _, _ = ClassifyShellCommand(`/bin/zsh -lc "rg -n foo src | head -n 20"`)
	if act != "search" || name != "search" {
		t.Fatalf("ClassifyShellCommand pipe to head should stay search: act=%q name=%q", act, name)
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
	var carry string
	p1 := StripANSIStream("ok \x1b[31", &carry)
	p2 := StripANSIStream("mFAIL\x1b[0m", &carry)
	if p1+p2 != "ok FAIL" || carry != "" {
		t.Fatalf("StripANSIStream split CSI: p1=%q p2=%q carry=%q", p1, p2, carry)
	}

	// Long cross-chunk OSC hyperlink (> 64B) must not leak URL tail.
	var oscCarry string
	o1 := StripANSIStream("link:\x1b]8;;https://example.com/"+strings.Repeat("a", 80), &oscCarry)
	o2 := StripANSIStream("tail-segment\x07click\x1b]8;;\x07", &oscCarry)
	if o1+o2 != "link:click" || oscCarry != "" {
		t.Fatalf("StripANSIStream long OSC: o1=%q o2=%q carry=%q", o1, o2, oscCarry)
	}

	// sort -o (including combined short flags like -ro) and sed write scripts must stay run.
	if act, _, _, _ := ClassifyShellCommand(`/bin/zsh -lc "cat a.txt | sort -o sorted.txt"`); act != "run" {
		t.Fatalf("sort -o must stay run, got %q", act)
	}
	if act, _, _, _ := ClassifyShellCommand(`/bin/zsh -lc "cat a.txt | sort -ro sorted.txt"`); act != "run" {
		t.Fatalf("sort -ro must stay run, got %q", act)
	}
	if act, _, _, _ := ClassifyShellCommand(`/bin/zsh -lc "cat a.txt | sed -n 'w out.txt'"`); act != "run" {
		t.Fatalf("sed -n 'w out.txt' must stay run, got %q", act)
	}
	if act, _, _, _ := ClassifyShellCommand(`pwsh.exe -Command "Get-Content a.txt | Where-Object { Set-Content -Path b.txt -Value $_ }"`); act != "run" {
		t.Fatalf("Where-Object script block must stay run, got %q", act)
	}
	// Oversized CSI (> 64B) split across chunks must discard cleanly without leaking tail bytes.
	var bigCSICarry string
	c1 := StripANSIStream("head:\x1b["+strings.Repeat("1;", 40), &bigCSICarry)
	c2 := StripANSIStream("32mTAIL\x1b[0m", &bigCSICarry)
	if c1+c2 != "head:TAIL" || bigCSICarry != "" {
		t.Fatalf("StripANSIStream oversized CSI: c1=%q c2=%q carry=%q", c1, c2, bigCSICarry)
	}
	// Oversized OSC (> 2048B) ending with ESC, followed by an empty chunk, then \ in next chunk must terminate cleanly.
	var bigOSCCarry string
	b1 := StripANSIStream("pre:\x1b]8;;https://example.com/"+strings.Repeat("x", 2200)+"\x1b", &bigOSCCarry)
	bEmpty := StripANSIStream("", &bigOSCCarry)
	b2 := StripANSIStream("\\post", &bigOSCCarry)
	if b1+bEmpty+b2 != "pre:post" || bigOSCCarry != "" {
		t.Fatalf("StripANSIStream oversized OSC split ST: b1=%q b2=%q carry=%q", b1, b2, bigOSCCarry)
	}
	// Non-shell Windows executable followed by pwsh.exe argument must NOT be stripped.
	if got := StripShellWrapper(`C:\Tools\runner.cmd C:\pwsh.exe -Command Get-Date`); got != `C:\Tools\runner.cmd C:\pwsh.exe -Command Get-Date` {
		t.Fatalf("StripShellWrapper must not strip runner.cmd: got %q", got)
	}
	// Escaped pipe inside rg pattern must remain a search.
	if act, _, _, _ := ClassifyShellCommand(`/bin/zsh -lc "rg -F foo\\|bar . | head -n 20"`); act != "search" {
		t.Fatalf("escaped pipe in rg must stay search, got %q", act)
	}
	// Unicode Kelvin sign in Windows path must not shift .exe byte index.
	if got := StripShellWrapper("C:\\\u212a Tools\\pwsh.exe -Command Get-Location"); got != "Get-Location" {
		t.Fatalf("StripShellWrapper Unicode path: got %q", got)
	}
	// Plain-text apply_patch verification error must be detected as error for patch tools,
	// but NOT when an explicit exit code 0 is present on a regular shell read.
	if out, isErr := CleanRolloutToolOutputForTool("apply_patch", json.RawMessage(`"apply_patch verification failed: Failed to find expected lines"`), 4096); !isErr || !strings.HasPrefix(out, "apply_patch verification failed:") {
		t.Fatalf("CleanRolloutToolOutputForTool plain-text patch error: out=%q isErr=%v", out, isErr)
	}
	if out, isErr := CleanRolloutToolOutputForTool("shell", json.RawMessage(`"Exit code: 0\nOutput:\nfailed to apply patch in old log\n"`), 4096); isErr || out != "failed to apply patch in old log" {
		t.Fatalf("CleanRolloutToolOutputForTool explicit exit 0 must not misflag: out=%q isErr=%v", out, isErr)
	}
	if out, isErr := CleanRolloutToolOutput(json.RawMessage(`"failed to apply patch in plain note"`), 4096); isErr || out != "failed to apply patch in plain note" {
		t.Fatalf("CleanRolloutToolOutput without patch toolName must not guess error: out=%q isErr=%v", out, isErr)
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

func TestStreamActivityAndWaitSnapshot(t *testing.T) {
	s := NewStore("")
	start := time.Now().UTC().Add(-time.Minute)
	s.PutTask(&TaskRecord{ID: "t", SessionKey: "codex:s", Status: TaskRunning, CreatedAt: start})
	s.UpsertSession(SessionInfo{Key: "codex:s", ActiveTask: "t", Status: TaskRunning, UpdatedAt: start})
	ev := Event{TaskID: "t", SessionKey: "codex:s", Kind: EventDelta}
	for i := 1; i <= 2; i++ {
		ev.Timestamp = start.Add(time.Duration(i) * time.Second)
		s.appendEvent(ev, "writing")
		info, _ := s.GetSession(ev.SessionKey)
		if !info.UpdatedAt.Equal(ev.Timestamp) || !info.LastEventAt.Equal(ev.Timestamp) {
			t.Fatalf("stale session: %+v", info)
		}
	}
	last := ev.Timestamp
	ev.Kind, ev.Timestamp, ev.Meta = EventStatus, time.Now().UTC(), map[string]any{"idleSec": 58}
	s.appendEvent(ev, "idle")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	task := s.WaitTasks(ctx, []string{"t"}, "all")[0]
	if task.LastActivity != "idle" || !task.LastEventAt.Equal(last) {
		t.Fatalf("watchdog masked idle time: %+v", task)
	}
	s.UpsertSession(SessionInfo{Key: ev.SessionKey, Alias: "renamed"})
	if info, _ := s.GetSession(ev.SessionKey); info.LiveStatus != "idle" {
		t.Fatal("metadata update cleared status")
	}
	s.appendEvent(Event{TaskID: "t", SessionKey: ev.SessionKey, Kind: EventToolOutput}, "tool")
	if info, _ := s.GetSession(ev.SessionKey); info.LiveStatus != "" {
		t.Fatal("progress did not clear status")
	}
}

func TestWaitTimeoutPolicyPersistence(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	if got := store.Policy().WaitTimeoutSec; got != DefaultWaitTimeoutSec {
		t.Fatalf("default WaitTimeoutSec = %d, want %d", got, DefaultWaitTimeoutSec)
	}
	for _, tc := range []struct{ in, want int }{{0, 12000}, {1, 2000}, {250000, 200000}, {-2, -1}, {0, -1}} {
		if got := store.SetPolicy(ResourcePolicy{WaitMaxResultChars: tc.in}).WaitMaxResultChars; got != tc.want {
			t.Fatalf("WaitMaxResultChars(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
	pol := store.SetPolicy(ResourcePolicy{SoftWarnMB: 2048, WaitTimeoutSec: 3600, WaitMaxResultChars: 24000})
	if pol.WaitTimeoutSec != 3600 {
		t.Fatalf("updated WaitTimeoutSec = %d, want 3600", pol.WaitTimeoutSec)
	}
	// Updating memory policy preserves both wait settings.
	pol2 := store.SetPolicy(ResourcePolicy{SoftWarnMB: 1024, HardLimitMB: 2048, IdleTimeoutSec: 120})
	if pol2.WaitTimeoutSec != 3600 || pol2.WaitMaxResultChars != 24000 {
		t.Fatalf("wait settings changed: %+v", pol2)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	reloaded := NewStore(dir)
	defer reloaded.Close()
	if got := reloaded.Policy(); got.WaitTimeoutSec != 3600 || got.WaitMaxResultChars != 24000 || got.IdleTimeoutSec != 120 {
		t.Fatalf("unexpected reloaded wait settings: %+v", got)
	}
}

type fakeReuseAdapter struct {
	kind  AgentKind
	seq   int
	block chan struct{}
}

func (f *fakeReuseAdapter) Kind() AgentKind                                    { return f.kind }
func (f *fakeReuseAdapter) DisplayName() string                                { return string(f.kind) }
func (f *fakeReuseAdapter) CheckHealth(context.Context) (string, string, error) { return "1.0", "", nil }
func (f *fakeReuseAdapter) ListModels(context.Context, bool) ([]ModelInfo, error) {
	return nil, nil
}
func (f *fakeReuseAdapter) DiscoverSessions(context.Context, int) ([]SessionInfo, error) {
	return nil, nil
}
func (f *fakeReuseAdapter) Dispatch(_ context.Context, req DispatchRequest, emit EmitFunc) (string, string, error) {
	if f.block != nil {
		<-f.block
	}
	sid := req.SessionID
	if sid == "" {
		f.seq++
		sid = "sess-" + string(rune('0'+f.seq))
		if emit != nil {
			emit(Event{Kind: EventSessionUpdate, SessionID: sid})
		}
	}
	return sid, "ok:" + sid, nil
}
func (f *fakeReuseAdapter) Control(context.Context, string, ControlAction) error { return nil }
func (f *fakeReuseAdapter) Close() error                                         { return nil }

func TestShortWindowSameJobSessionReuse(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	reg := NewRegistry()
	ad := &fakeReuseAdapter{kind: AgentCodex}
	reg.Register(ad)
	hub := NewHub(reg, store)

	waitDone := func(id string) *TaskRecord {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		res := store.WaitTasks(ctx, []string{id}, "all")
		if len(res) != 1 || res[0].Status != TaskCompleted {
			t.Fatalf("task %s did not complete: %+v", id, res)
		}
		return res[0]
	}

	// 1. Native external Codex Desktop session in same cwd must NEVER be hijacked.
	store.UpsertSession(SessionInfo{
		Key:        "codex:user-desktop",
		Agent:      AgentCodex,
		SessionID:  "user-desktop",
		Originator: "Codex Desktop",
		Cwd:        `E:\angcodex`,
		Mode:       ModeHistory,
		Status:     TaskCompleted,
		UpdatedAt:  time.Now().UTC(),
	})

	// 2. Round 1 review creates plugin-owned sess-1.
	t1, err := hub.DispatchAsync(DispatchRequest{
		Agent:   AgentCodex,
		Cwd:     `E:\angcodex`,
		Sandbox: "read-only",
		Alias:   "gpt-review-v0310",
		Prompt:  "Round 1 review",
	})
	if err != nil {
		t.Fatal(err)
	}
	r1 := waitDone(t1.ID)
	if r1.SessionID != "sess-1" || r1.ReusedSession {
		t.Fatalf("expected fresh sess-1, got %+v", r1)
	}

	// 3. Round 2 review with -r2 suffix (and normalized slash/case cwd) reuses sess-1!
	t2, err := hub.DispatchAsync(DispatchRequest{
		Agent:   AgentCodex,
		Cwd:     `e:/angcodex/`,
		Sandbox: "read-only",
		Alias:   "gpt-review-v0310-r2",
		Prompt:  "Round 2 review",
	})
	if err != nil {
		t.Fatal(err)
	}
	r2 := waitDone(t2.ID)
	if r2.SessionID != "sess-1" || !r2.ReusedSession || !r2.AutoReused {
		t.Fatalf("expected Round 2 review to reuse sess-1, got %+v", r2)
	}

	// 4. Separate coding role (`codex-impl`, workspace-write) gets its own sess-2,
	// while subsequent review (`codex-recheck`, read-only) still routes back to reviewer sess-1!
	t3, err := hub.DispatchAsync(DispatchRequest{
		Agent:   AgentCodex,
		Cwd:     `E:\angcodex`,
		Sandbox: "workspace-write",
		Alias:   "codex-impl",
		Prompt:  "Implement feature",
	})
	if err != nil {
		t.Fatal(err)
	}
	r3 := waitDone(t3.ID)
	if r3.SessionID != "sess-2" {
		t.Fatalf("expected distinct coding role to start sess-2, got %+v", r3)
	}

	t4, err := hub.DispatchAsync(DispatchRequest{
		Agent:   AgentCodex,
		Cwd:     `E:\angcodex`,
		Sandbox: "read-only",
		Alias:   "codex-recheck",
		Prompt:  "Round 3 review",
	})
	if err != nil {
		t.Fatal(err)
	}
	r4 := waitDone(t4.ID)
	if r4.SessionID != "sess-1" {
		t.Fatalf("expected review role to route back to reviewer sess-1, got %+v", r4)
	}

	// 5. Explicit NewSession=true forces a fresh sess-3 even with same alias/cwd.
	t5, err := hub.DispatchAsync(DispatchRequest{
		Agent:      AgentCodex,
		Cwd:        `E:\angcodex`,
		Sandbox:    "read-only",
		Alias:      "codex-recheck",
		NewSession: true,
		Prompt:     "Clean-room audit",
	})
	if err != nil {
		t.Fatal(err)
	}
	r5 := waitDone(t5.ID)
	if r5.SessionID != "sess-3" || r5.ReusedSession {
		t.Fatalf("expected NewSession=true to create sess-3, got %+v", r5)
	}

	// 6. Persist & reload Store (simulating plugin restart before DiscoverSessions):
	// matching role (`review`) reuses sess-3, while unnamed task does NOT cross-bleed into named review role,
	// and ReuseWindowSec=-1 disables all implicit reuse.
	hub.Close()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reloaded := NewStore(dir)
	defer reloaded.Close()
	matched, autoReused, ok := reloaded.MatchReusableSession(DispatchRequest{
		Agent:   AgentCodex,
		Cwd:     `E:\angcodex`,
		Sandbox: "read-only",
		Alias:   "review",
		Prompt:  "Post-restart follow-up check",
	}, time.Now().UTC())
	if !ok || !autoReused || matched.SessionID != "sess-3" {
		t.Fatalf("expected post-restart reuse of sess-3 for matching review role, got ok=%v auto=%v matched=%+v", ok, autoReused, matched)
	}
	if _, _, ok := reloaded.MatchReusableSession(DispatchRequest{
		Agent:   AgentCodex,
		Cwd:     `E:\angcodex`,
		Sandbox: "read-only",
		Prompt:  "Unnamed unrelated question",
	}, time.Now().UTC()); ok {
		t.Fatal("unnamed task must not implicitly bleed into a named review-role session")
	}
	reloaded.SetPolicy(ResourcePolicy{ReuseWindowSec: -1})
	if _, _, ok := reloaded.MatchReusableSession(DispatchRequest{
		Agent:   AgentCodex,
		Cwd:     `E:\angcodex`,
		Sandbox: "read-only",
		Alias:   "codex-recheck",
		Prompt:  "Disabled reuse check",
	}, time.Now().UTC()); ok {
		t.Fatal("ReuseWindowSec=-1 must disable all implicit reuse including alias matching")
	}
}

func TestDispatchAttachHotRequiresTarget(t *testing.T) {
	store := NewStore("")
	reg := NewRegistry()
	reg.Register(&fakeDeleterAdapter{kind: AgentCodex})
	hub := NewHub(reg, store)
	defer hub.Close()

	if _, err := hub.DispatchAsync(DispatchRequest{
		Agent:     AgentCodex,
		AttachHot: true,
		Prompt:    "hello",
	}); err == nil {
		t.Fatal("expected attach_hot without session_id or matching alias to fail")
	}
}
