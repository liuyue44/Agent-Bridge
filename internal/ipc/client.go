package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"time"

	"github.com/antigravity/agent-bridge/internal/core"
)

// QueryTasks makes one read-only request within the caller's time budget.
func QueryTasks(ctx context.Context, endpoint string, taskIDs []string) ([]*core.TaskRecord, error) {
	if endpoint == "" {
		endpoint = DefaultEndpoint()
	}
	conn, err := dialPipe(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	req := TaskStatusRequest{Type: "task_status", TaskIDs: taskIDs}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return nil, err
	}
	var resp TaskStatusResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return nil, err
	}
	if resp.Type != "task_status_result" {
		return nil, fmt.Errorf("unexpected task status response: %q", resp.Type)
	}
	if resp.Error != "" {
		return nil, errors.New(resp.Error)
	}
	return resp.Tasks, nil
}

// WaitTasks shares one time budget across dialing, waiting and reconnecting.
func WaitTasks(ctx context.Context, endpoint string, taskIDs []string, mode string, timeout time.Duration) (*WaitResponse, error) {
	if endpoint == "" {
		endpoint = DefaultEndpoint()
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req := WaitRequest{Type: "wait", TaskIDs: slices.Clone(taskIDs), Mode: mode}
	dial := func(ctx context.Context) (net.Conn, error) { return dialPipe(ctx, endpoint) }
	for reconnecting := false; ; reconnecting = true {
		resp, err := waitOnce(ctx, req, dial)
		if err == nil {
			if resp.Type != "wait_result" {
				return nil, fmt.Errorf("unexpected wait response: %q", resp.Type)
			}
			return resp, nil
		}
		// A wait is read-only. Reissue it against the new server's snapshot.
		disconnected := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
			errors.Is(err, net.ErrClosed) || pipeDisconnected(err)
		if !disconnected && !(reconnecting && errors.Is(err, os.ErrNotExist)) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Neither a blocked system call nor Close waiting for pending I/O may hold
// the caller past cancellation. The worker owns the connection even on a late dial.
func waitOnce(ctx context.Context, req WaitRequest, dial func(context.Context) (net.Conn, error)) (*WaitResponse, error) {
	type result struct {
		resp *WaitResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		conn, err := dial(ctx)
		if err != nil {
			done <- result{err: err}
			return
		}
		if ctx.Err() != nil {
			conn.Close()
			return
		}
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				done <- result{err: context.DeadlineExceeded}
				if stop() {
					conn.Close()
				}
				return
			}
			_ = conn.SetDeadline(deadline)
			// Reserve a brief reply margin so the server expires first and flushes
			// its structured timedOut=true snapshot before the client deadline fires.
			margin := min(500*time.Millisecond, remaining/4)
			serverWait := max(remaining-margin, time.Millisecond)
			req.TimeoutMs = max(serverWait.Milliseconds(), int64(1))
			req.TimeoutSec = int((serverWait-1)/time.Second) + 1
		}
		var resp WaitResponse
		err = json.NewEncoder(conn).Encode(req)
		if err == nil {
			err = json.NewDecoder(conn).Decode(&resp)
		}
		done <- result{&resp, err}
		if stop() {
			conn.Close()
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-done:
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// The transport deadline can fire just before the context timer.
		if os.IsTimeout(r.err) {
			return nil, context.DeadlineExceeded
		}
		return r.resp, r.err
	}
}
