//go:build unix

package proclimit

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	statsCacheTTL   = 500 * time.Millisecond
	watchdogTick    = 2 * time.Second
	gracefulKillTTL = 150 * time.Millisecond
)

// Guard tracks a single agent session's Unix process tree (anchored by its
// dedicated process group), reporting aggregate RSS memory / active process
// counts and guaranteeing clean tree termination on abort or close.
type Guard struct {
	mu        sync.Mutex
	pid       int
	limitMB   int
	peakMB    float64
	lastStat  Stats
	lastAt    time.Time
	closed    bool
	stopCh    chan struct{}
	watchDone chan struct{}
	sampler   func(int) ([]int, uint64, error)
	tick      time.Duration
}

type Stats struct {
	MemoryMB     float64 `json:"memoryMb"`
	PeakMemoryMB float64 `json:"peakMemoryMb"`
	LimitMB      int     `json:"limitMb"`
	ActiveProcs  int     `json:"activeProcs"`
}

// ConfigureCmd places the subprocess into its own process group so Close and
// context cancellation can terminate the entire descendant tree cleanly.
func ConfigureCmd(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 3 * time.Second
	}
	if cmd.Cancel != nil {
		origCancel := cmd.Cancel
		cmd.Cancel = func() error {
			if cmd.Process != nil && cmd.Process.Pid > 1 {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			return origCancel()
		}
	}
}

func NewGuard(limitMB int) (*Guard, error) {
	if limitMB < 0 {
		limitMB = 0
	}
	return &Guard{limitMB: limitMB}, nil
}

func (g *Guard) sampleTree(rootPID int) ([]int, uint64, error) {
	if g != nil && g.sampler != nil {
		return g.sampler(rootPID)
	}
	return sampleProcessTree(rootPID)
}

func (g *Guard) Attach(pid int) error {
	if g == nil || pid <= 1 {
		return nil
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.pid = pid
	var stopCh chan struct{}
	var watchDone chan struct{}
	if g.limitMB > 0 && g.stopCh == nil {
		stopCh = make(chan struct{})
		watchDone = make(chan struct{})
		g.stopCh = stopCh
		g.watchDone = watchDone
	}
	g.mu.Unlock()

	if stopCh != nil {
		go g.watchMemoryLimit(stopCh, watchDone)
	}
	return nil
}

func (g *Guard) watchMemoryLimit(stopCh <-chan struct{}, watchDone chan struct{}) {
	defer close(watchDone)
	interval := g.tick
	if interval <= 0 {
		interval = watchdogTick
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			st, err := g.sampleStats(false)
			if err != nil {
				// Transient ps failure/timeout must not disable the hard memory limit.
				continue
			}
			if st.ActiveProcs == 0 {
				g.mu.Lock()
				pid, closed := g.pid, g.closed
				g.mu.Unlock()
				if closed || pid <= 1 || syscall.Kill(-pid, 0) != nil {
					return
				}
				continue
			}
			if g.limitMB > 0 && st.MemoryMB > float64(g.limitMB) {
				_ = g.Close()
				return
			}
		}
	}
}

func (g *Guard) Stats() Stats {
	st, _ := g.sampleStats(true)
	return st
}

func (g *Guard) sampleStats(useCache bool) (Stats, error) {
	if g == nil {
		return Stats{}, nil
	}
	g.mu.Lock()
	pid := g.pid
	limitMB := g.limitMB
	closed := g.closed
	peakMB := g.peakMB
	if useCache && !closed && !g.lastAt.IsZero() && time.Since(g.lastAt) < statsCacheTTL {
		st := g.lastStat
		g.mu.Unlock()
		return st, nil
	}
	g.mu.Unlock()

	st := Stats{LimitMB: limitMB, PeakMemoryMB: peakMB}
	if closed || pid <= 1 {
		return st, nil
	}

	pids, rssKiB, err := g.sampleTree(pid)
	if err != nil {
		return st, err
	}
	st.ActiveProcs = len(pids)
	st.MemoryMB = round1(float64(rssKiB) / 1024.0)

	g.mu.Lock()
	if st.MemoryMB > g.peakMB {
		g.peakMB = st.MemoryMB
	}
	st.PeakMemoryMB = g.peakMB
	g.lastStat = st
	g.lastAt = time.Now()
	g.mu.Unlock()
	return st, nil
}

func (g *Guard) Close() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	pid := g.pid
	stopCh := g.stopCh
	g.stopCh = nil
	g.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if pid <= 1 {
		return nil
	}

	descendants, _, _ := g.sampleTree(pid)
	signalTree(pid, descendants, syscall.SIGTERM)

	deadline := time.Now().Add(gracefulKillTTL)
	for time.Now().Before(deadline) {
		if !treeAlive(pid, descendants) {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Re-snapshot once before SIGKILL to catch grandchildren spawned during shutdown.
	remaining, _, _ := g.sampleTree(pid)
	signalTree(pid, mergePIDs(descendants, remaining), syscall.SIGKILL)
	return nil
}

func signalTree(rootPID int, pids []int, sig syscall.Signal) {
	if rootPID > 1 {
		_ = syscall.Kill(-rootPID, sig)
	}
	for _, p := range pids {
		if p > 1 {
			_ = syscall.Kill(p, sig)
		}
	}
}

func treeAlive(rootPID int, pids []int) bool {
	if rootPID > 1 && syscall.Kill(-rootPID, 0) == nil {
		return true
	}
	for _, p := range pids {
		if p > 1 && syscall.Kill(p, 0) == nil {
			return true
		}
	}
	return false
}

func mergePIDs(a, b []int) []int {
	if len(b) == 0 {
		return a
	}
	seen := make(map[int]struct{}, len(a)+len(b))
	out := make([]int, 0, len(a)+len(b))
	for _, p := range a {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, p := range b {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

type procEntry struct {
	pid  int
	ppid int
	pgid int
	rss  uint64 // KiB
}

// sampleProcessTree collects every active process in rootPID's process group
// as well as all descendants reached via PPID edges (covering children that
// called setsid/setpgid) and returns their PIDs and total RSS in KiB.
func sampleProcessTree(rootPID int) ([]int, uint64, error) {
	if rootPID <= 1 {
		return nil, 0, nil
	}

	// Use POSIX-portable `-A -o pid,ppid,pgid,rss` (works identically on Linux
	// procps-ng without warnings and on macOS BSD ps).
	var lastErr error
	for _, psBin := range []string{"/bin/ps", "/usr/bin/ps", "ps"} {
		out, err := runPSCommand(psBin)
		if err == nil {
			pids, rss := collectTreeFromPS(out, rootPID)
			return pids, rss, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("ps unavailable")
	}
	return nil, 0, lastErr
}

func runPSCommand(psBin string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, psBin, "-A", "-o", "pid,ppid,pgid,rss").Output()
}

func collectTreeFromPS(psOutput []byte, rootPID int) ([]int, uint64) {
	entries := make(map[int]procEntry, 64)
	children := make(map[int][]int, 64)
	var seeds []int

	scanner := bufio.NewScanner(bytes.NewReader(psOutput))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		pgid, err3 := strconv.Atoi(fields[2])
		rss, err4 := strconv.ParseUint(fields[3], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || pid <= 0 {
			continue
		}
		entries[pid] = procEntry{pid: pid, ppid: ppid, pgid: pgid, rss: rss}
		children[ppid] = append(children[ppid], pid)
		if pid == rootPID || pgid == rootPID {
			seeds = append(seeds, pid)
		}
	}
	if len(seeds) == 0 {
		return nil, 0
	}

	visited := make(map[int]struct{}, len(seeds)*2)
	queue := make([]int, 0, len(seeds)*2)
	for _, s := range seeds {
		if _, ok := visited[s]; !ok {
			visited[s] = struct{}{}
			queue = append(queue, s)
		}
	}

	var totalRSS uint64
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if e, ok := entries[cur]; ok {
			totalRSS += e.rss
		}
		for _, child := range children[cur] {
			if _, ok := visited[child]; !ok {
				visited[child] = struct{}{}
				queue = append(queue, child)
			}
		}
	}
	return queue, totalRSS
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10
}
