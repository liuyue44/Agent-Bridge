package ipc

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// WaitTasks uses timeout for the server-side wait and ctx for the entire exchange.
func WaitTasks(ctx context.Context, endpoint string, taskIDs []string, mode string, timeout time.Duration) (*WaitResponse, error) {
	if endpoint == "" {
		endpoint = DefaultEndpoint()
	}
	conn, err := dialPipe(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	req := WaitRequest{Type: "wait", TaskIDs: taskIDs, Mode: mode}
	if timeout > 0 {
		req.TimeoutSec = int(timeout / time.Second)
		if timeout%time.Second != 0 {
			req.TimeoutSec++
		}
	}
	var resp WaitResponse
	err = json.NewEncoder(conn).Encode(req)
	if err == nil {
		err = json.NewDecoder(conn).Decode(&resp)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if resp.Type != "wait_result" {
		return nil, fmt.Errorf("unexpected wait response: %q", resp.Type)
	}
	return &resp, nil
}
