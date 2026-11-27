//go:build windows

package ipc

import (
	"context"
	"net"
	"os"

	"github.com/Microsoft/go-winio"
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
