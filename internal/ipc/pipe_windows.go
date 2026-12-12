//go:build windows

package ipc

import (
	"context"
	"errors"
	"net"
	"os"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func DefaultEndpoint() string {
	if addr := os.Getenv("AGENT_BRIDGE_PIPE"); addr != "" {
		return addr
	}
	return "\\\\.\\pipe\\antigravity-agent-bridge"
}

func listenPipe(addr string) (net.Listener, error) {
	return winio.ListenPipe(addr, nil)
}

func dialPipe(ctx context.Context, addr string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, addr)
}

func pipeDisconnected(err error) bool {
	return errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_NO_DATA) ||
		errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED)
}
