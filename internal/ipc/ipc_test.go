package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/antigravity/agent-bridge/internal/core"
)

func TestIPCWaitAndHotBridge(t *testing.T) {
	endpoint := filepath.Join(t.TempDir(), "bridge-test.sock")
	store := core.NewStore(t.TempDir())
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
	if err != nil || len(resp.Tasks) != 1 || resp.Tasks[0].Result != "ipc-ok" {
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
