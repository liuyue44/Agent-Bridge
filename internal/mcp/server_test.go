package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/antigravity/agent-bridge/internal/core"
)

func TestServerHandshakeAndResources(t *testing.T) {
	store := core.NewStore(t.TempDir())
	hub := core.NewHub(core.NewRegistry(), store)
	srv := NewServer("test-bridge", "0.1.0", func() string { return "<html>ok</html>" })
	RegisterBridgeTools(srv, hub)

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"ui://agent-bridge/board.html"}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("serve error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 responses, got %d: %s", len(lines), out.String())
	}

	var listResp struct {
		Result struct {
			Tools []ToolDef `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 13 {
		t.Fatalf("expected 13 registered tools (6 model + 7 app-only), got %d", len(listResp.Result.Tools))
	}
	auxCount := 0
	for _, tool := range listResp.Result.Tools {
		if uiMeta, ok := tool.Meta["com.google.antigravity/ui"].(map[string]any); ok {
			if eps, ok := uiMeta["entrypoints"].([]any); ok && len(eps) > 0 {
				auxCount++
			}
		}
	}
	if auxCount != 1 {
		t.Fatalf("expected exactly 1 tool with UI entrypoints (no duplicate menu entries), got %d", auxCount)
	}
	if !strings.Contains(lines[2], "text/html;profile=mcp-app") || !strings.Contains(lines[2], "<html>ok</html>") {
		t.Fatalf("unexpected resource response: %s", lines[2])
	}
}
