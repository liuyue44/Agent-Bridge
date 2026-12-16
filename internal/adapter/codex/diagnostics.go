package codex

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/antigravity/agent-bridge/internal/core"
)

const (
	diagnosticLimit     = 512 << 10
	diagnosticStderrMax = 320
)

type appDiagnostics struct {
	path string
	mu   sync.Mutex
	once sync.Once
}

func (d *appDiagnostics) finish(taskID string, err error, tail string) {
	outcome := "completed"
	switch {
	case errors.Is(err, context.Canceled):
		outcome = "abort reason=canceled"
	case errors.Is(err, context.DeadlineExceeded):
		outcome = "timeout"
	case err != nil:
		outcome = "failed"
	}
	if err == nil || tail == "" {
		d.write(taskID, "exit %s", outcome)
		return
	}
	d.write(taskID, "exit %s stderr=%q", outcome, core.CompactOneLine(tail, diagnosticStderrMax))
}

func (d *appDiagnostics) write(taskID, format string, args ...any) {
	if d.path == "" {
		return
	}
	if taskID == "" {
		taskID = "-"
	}
	line := fmt.Sprintf("%s task=%s %s\n", time.Now().UTC().Format(time.RFC3339Nano), taskID, fmt.Sprintf(format, args...))
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.append(line); err != nil {
		d.once.Do(func() { log.Printf("[agent-bridge] codex diagnostics: %v", err) })
	}
}

func (d *appDiagnostics) append(line string) error {
	info, err := os.Stat(d.path)
	switch {
	case os.IsNotExist(err):
		if err := os.MkdirAll(filepath.Dir(d.path), 0o700); err != nil {
			return err
		}
	case err != nil:
		return err
	case info.Size()+int64(len(line)) > diagnosticLimit:
		if err := os.Rename(d.path, d.path+".1"); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(d.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(line)
	return errors.Join(err, f.Close())
}
