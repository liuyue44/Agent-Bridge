package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/antigravity/agent-bridge/internal/core"
)

func testEndpoint(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`\\.\pipe\bridge-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	}
	// Keep Unix socket paths well below Darwin's 104-byte sun_path limit.
	dir, err := os.MkdirTemp("/tmp", "agb-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "i.sock")
}

func TestQueryTasksReadOnly(t *testing.T) {
	endpoint := testEndpoint(t)
	store := core.NewStore("")
	srv := NewServer(store)
	if err := srv.Start(endpoint); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	store.PutTask(&core.TaskRecord{ID: "running", Status: core.TaskRunning})
	store.PutTask(&core.TaskRecord{ID: "done", Status: core.TaskCompleted})
	store.PutTask(&core.TaskRecord{ID: "read", Status: core.TaskFailed, ResultDelivered: true})

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	version, _, _ := store.StateSince(0, 0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		store.WaitTasks(ctx, []string{"running"}, "all")
	}()
	store.WaitUpdates(ctx, 0, "", 1, version)
	version, _, _ = store.StateSince(version, 0)
	tasks, err := QueryTasks(ctx, endpoint, []string{"running", "missing", "done", "read"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 3 || !tasks[0].WaitAttached || tasks[1].ResultDelivered || !tasks[2].ResultDelivered {
		t.Fatalf("unexpected status snapshot: %+v", tasks)
	}
	if task, _ := store.GetTask("done"); task.ResultDelivered {
		t.Fatal("query consumed a result")
	}
	if next, _, _ := store.StateSince(version, 0); next != version {
		t.Fatal("query invalidated the snapshot")
	}
	if _, err := QueryTasks(ctx, endpoint, nil); err == nil {
		t.Fatal("accepted empty task IDs")
	}
	cancel()
	<-done
}

func TestIPCWaitAndHotBridge(t *testing.T) {
	endpoint := testEndpoint(t)
	store := core.NewStore("")
	srv := NewServer(store)
	if err := srv.Start(endpoint); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	// 1. Test WaitTasks over IPC
	store.PutTask(&core.TaskRecord{ID: "t1", Status: core.TaskRunning, CreatedAt: time.Now()})
	go func() {
		time.Sleep(40 * time.Millisecond)
		store.PutTask(&core.TaskRecord{ID: "t1", Status: core.TaskCompleted, Result: "ipc-ok", CreatedAt: time.Now()})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := WaitTasks(ctx, endpoint, []string{"t1"}, "all", 3*time.Second)
	if err != nil || resp.TimedOut || len(resp.Tasks) != 1 || resp.Tasks[0].Result != "ipc-ok" {
		t.Fatalf("unexpected WaitTasks result: %+v err=%v", resp, err)
	}

	// 2. Test HotBridge round-trip (register -> prompt -> event -> done)
	conn, err := dialPipe(ctx, endpoint)
	if err != nil {
		t.Fatalf("dial hot peer: %v", err)
	}
	defer conn.Close()

	enc := json.NewEncoder(conn)
	_ = enc.Encode(HotRegister{
		Type:      "hot_register",
		Agent:     core.AgentOMP,
		SessionID: "omp-live-1",
		Title:     "Live OMP",
		Cwd:       "/repo",
	})

	// Wait briefly for server to register peer.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && !srv.HasHotSession(core.AgentOMP, "omp-live-1") {
		time.Sleep(15 * time.Millisecond)
	}
	if !srv.HasHotSession(core.AgentOMP, "omp-live-1") {
		t.Fatal("expected hot session to be registered")
	}

	go func() {
		scan := bufio.NewScanner(conn)
		if !scan.Scan() {
			return
		}
		var req HotPrompt
		_ = json.Unmarshal(scan.Bytes(), &req)
		_ = enc.Encode(HotEvent{
			Type:      "hot_event",
			Agent:     core.AgentOMP,
			SessionID: "omp-live-1",
			TaskID:    req.TaskID,
			Kind:      core.EventDelta,
			Text:      "hi ",
		})
		_ = enc.Encode(HotDone{
			Type:      "hot_done",
			Agent:     core.AgentOMP,
			SessionID: "omp-live-1",
			TaskID:    req.TaskID,
			Text:      "hi from hot omp",
		})
	}()

	var deltas int
	out, err := srv.DispatchHot(ctx, core.AgentOMP, "omp-live-1", "tsk_hot", "ping", "followUp", func(ev core.Event) {
		if ev.Kind == core.EventDelta {
			deltas++
		}
	})
	if err != nil || out != "hi from hot omp" || deltas != 1 {
		t.Fatalf("unexpected hot dispatch: out=%q deltas=%d err=%v", out, deltas, err)
	}
}

type waitResult struct {
	resp *WaitResponse
	err  error
}

// Accept one wait request, leaving its reply under the test's control.
func acceptWait(t *testing.T, timeout time.Duration) (net.Conn, <-chan waitResult) {
	t.Helper()
	endpoint := testEndpoint(t)
	ln, err := listenPipe(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	guard := time.AfterFunc(3*time.Second, func() { ln.Close() })
	defer guard.Stop()
	result := make(chan waitResult, 1)
	go func() {
		resp, err := WaitTasks(t.Context(), endpoint, []string{"missing", "t1"}, "any", timeout)
		result <- waitResult{resp, err}
	}()
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetReadDeadline(time.Now().Add(time.Second))
	var req WaitRequest
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		t.Fatal(err)
	}
	return conn, result
}

func TestWaitReconnectAfterCompletion(t *testing.T) {
	conn, result := acceptWait(t, 3*time.Second)
	endpoint := conn.LocalAddr().String()
	conn.Close()
	// The replacement server has the result before accepting a new wait.
	dir := t.TempDir()
	store := core.NewStore(dir)
	store.PutTask(&core.TaskRecord{ID: "t1", Status: core.TaskCompleted, Result: "saved"})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reloaded := core.NewStore(dir)
	defer reloaded.Close()
	srv := NewServer(reloaded)
	if err := srv.Start(endpoint); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	select {
	case r := <-result:
		if r.err != nil || r.resp.TimedOut || len(r.resp.Tasks) != 1 || r.resp.Tasks[0].Result != "saved" {
			t.Fatalf("unexpected response: %+v err=%v", r.resp, r.err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("client failed to reconnect")
	}
}

func TestWaitTimeoutPreservesPartialTasks(t *testing.T) {
	endpoint := testEndpoint(t)
	store := core.NewStore("")
	store.PutTask(&core.TaskRecord{ID: "t-done", Status: core.TaskCompleted, Result: "finished-first"})
	store.PutTask(&core.TaskRecord{ID: "t-run", Status: core.TaskRunning})

	srv := NewServer(store)
	if err := srv.Start(endpoint); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	resp, err := WaitTasks(t.Context(), endpoint, []string{"t-done", "t-run"}, "all", 200*time.Millisecond)
	if err != nil {
		t.Fatalf("expected structured timeout response, got err=%v", err)
	}
	if !resp.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", resp)
	}
	if len(resp.Tasks) != 2 || resp.Tasks[0].Result != "finished-first" || resp.Tasks[1].Status != core.TaskRunning {
		t.Fatalf("expected partial completed + running task snapshot, got %+v", resp.Tasks)
	}
}

func TestWaitSilentServer(t *testing.T) {
	_, done := acceptWait(t, 250*time.Millisecond)
	select {
	case r := <-done:
		if !errors.Is(r.err, context.DeadlineExceeded) {
			t.Fatalf("expected local timeout, got %v", r.err)
		}
	case <-time.After(time.Second):
		t.Fatal("silent server blocked client past timeout")
	}
}

func TestWaitCancelDuringBlockedDial(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	done := make(chan error, 1)
	go func() {
		_, err := waitOnce(ctx, WaitRequest{}, func(context.Context) (net.Conn, error) {
			cancel()
			<-release // simulate a system call that ignores cancellation
			return nil, net.ErrClosed
		})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation waited for dial")
	}
}
