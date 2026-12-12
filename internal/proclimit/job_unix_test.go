//go:build unix

package proclimit

import (
	"errors"
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestCollectTreeFromPS(t *testing.T) {
	psSample := "" +
		"  PID  PPID  PGID    RSS\n" +
		"  100     1   100   1024\n" +
		"  200   100   200   2048\n" +
		"  201   200   200   4096\n" +
		"  202   201   202   8192\n" + // detached pgid grandchild still linked by ppid
		"  300     1   300  16384\n"

	pids, rss := collectTreeFromPS([]byte(psSample), 200)
	if len(pids) != 3 {
		t.Fatalf("expected 3 processes in tree (200,201,202), got %v", pids)
	}
	wantRSS := uint64(2048 + 4096 + 8192)
	if rss != wantRSS {
		t.Fatalf("expected total RSS %d KiB, got %d", wantRSS, rss)
	}
}

func TestUnixGuardTracksAndTerminatesProcessTree(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 30 & wait")
	ConfigureCmd(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start subprocess: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	guard, err := NewGuard(0)
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	if err := guard.Attach(cmd.Process.Pid); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	// Give the shell a moment to spawn its background `sleep 30` child.
	var st Stats
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st = guard.Stats()
		if st.ActiveProcs >= 2 && st.MemoryMB > 0 {
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
	if st.ActiveProcs < 2 {
		t.Fatalf("expected at least 2 procs in tree (sh + sleep), got %+v", st)
	}
	if st.MemoryMB <= 0 || st.PeakMemoryMB < st.MemoryMB {
		t.Fatalf("expected positive memory metrics, got %+v", st)
	}

	if err := guard.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_ = cmd.Wait()

	// Verify the entire process group is gone (no orphaned `sleep 30`).
	if syscall.Kill(-cmd.Process.Pid, 0) == nil {
		t.Fatalf("expected process group -%d to be terminated after Close", cmd.Process.Pid)
	}
}

func TestWatchMemoryLimitSurvivesTransientSamplerError(t *testing.T) {
	var calls atomic.Int32
	g, err := NewGuard(10)
	if err != nil {
		t.Fatal(err)
	}
	g.tick = 15 * time.Millisecond
	g.sampler = func(rootPID int) ([]int, uint64, error) {
		if calls.Add(1) == 1 {
			return nil, 0, errors.New("transient ps timeout")
		}
		// Exceed the 10 MB cap on the second tick (20 MiB in KiB).
		return []int{rootPID}, 20 * 1024, nil
	}
	defer g.Close()

	// Use an already-exited child PID so Close signalling cannot affect any live process.
	cmd := exec.Command("true")
	ConfigureCmd(cmd)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if err := g.Attach(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}

	select {
	case <-g.watchDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("expected watchdog to survive first sampler error and enforce limit (calls=%d)", calls.Load())
	}
	g.mu.Lock()
	closed := g.closed
	g.mu.Unlock()
	if !closed || calls.Load() < 2 {
		t.Fatalf("expected guard closed after retry, closed=%v calls=%d", closed, calls.Load())
	}
}
