//go:build !windows

package ipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const maxUnixSocketPathBytes = 100 // macOS sockaddr_un.sun_path limit is 104 bytes

func DefaultEndpoint() string {
	if addr := os.Getenv("AGENT_BRIDGE_PIPE"); addr != "" {
		return addr
	}
	candidate := filepath.Join(os.TempDir(), "antigravity-agent-bridge.sock")
	if len(candidate) >= maxUnixSocketPathBytes {
		return fmt.Sprintf("/tmp/antigravity-agent-bridge-%d.sock", os.Getuid())
	}
	return candidate
}

func listenPipe(addr string) (net.Listener, error) {
	ln, err := net.Listen("unix", addr)
	if errors.Is(err, syscall.EADDRINUSE) {
		// Leave regular files and sockets belonging to a live server alone.
		fi, statErr := os.Lstat(addr)
		if statErr == nil && fi.Mode()&os.ModeSocket != 0 {
			conn, dialErr := net.DialTimeout("unix", addr, 250*time.Millisecond)
			if conn != nil {
				_ = conn.Close()
			}
			if errors.Is(dialErr, syscall.ECONNREFUSED) {
				if removeErr := os.Remove(addr); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
					return nil, removeErr
				}
				ln, err = net.Listen("unix", addr)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(addr, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

func dialPipe(ctx context.Context, addr string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", addr)
}
