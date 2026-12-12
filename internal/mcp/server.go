package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

const (
	AppResourceURI  = "ui://agent-bridge/board.html"
	AppResourceMIME = "text/html;profile=mcp-app"
)

type ToolHandler func(ctx context.Context, args json.RawMessage) (*ToolResult, error)

type ToolDef struct {
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Meta        map[string]any `json:"_meta,omitempty"`
	Handler     ToolHandler    `json:"-"`
}

type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type ToolResult struct {
	Content           []ContentBlock `json:"content"`
	StructuredContent any            `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError,omitempty"`
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type Server struct {
	WaitEndpoint    string
	WaitUnavailable bool

	name      string
	version   string
	htmlFn    func() string
	tools     []*ToolDef
	toolIndex map[string]*ToolDef
	writeMu   sync.Mutex
}

func NewServer(name, version string, htmlFn func() string) *Server {
	return &Server{
		name:      name,
		version:   version,
		htmlFn:    htmlFn,
		toolIndex: make(map[string]*ToolDef),
	}
}

func (s *Server) AddTool(t *ToolDef) {
	s.tools = append(s.tools, t)
	s.toolIndex[t.Name] = t
}

func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)

	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			continue
		}
		// Notifications have no id; ignore quietly.
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}

		// Handle tools/call concurrently so long-poll app_wait_events never blocks other calls.
		if req.Method == "tools/call" {
			reqCopy := req
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.handleRequest(ctx, w, &reqCopy)
			}()
			continue
		}
		s.handleRequest(ctx, w, &req)
	}
	return scanner.Err()
}

func (s *Server) handleRequest(ctx context.Context, w io.Writer, req *rpcRequest) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		proto := p.ProtocolVersion
		if proto == "" {
			proto = "2025-03-26"
		}
		s.write(w, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": proto,
				"capabilities": map[string]any{
					"tools":     map[string]any{},
					"resources": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    s.name,
					"version": s.version,
				},
			},
		})

	case "ping":
		s.write(w, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}})

	case "tools/list":
		s.write(w, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": s.tools}})

	case "resources/list":
		s.write(w, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"resources": []map[string]any{
					{
						"uri":         AppResourceURI,
						"name":        "Antigravity Agent Bridge Board",
						"description": "Live multi-agent collaboration board for Codex, OMP, and Pi",
						"mimeType":    AppResourceMIME,
						"_meta": map[string]any{
							"ui": map[string]any{
								"prefersBorder": false,
							},
						},
					},
				},
			},
		})

	case "resources/templates/list":
		s.write(w, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"resourceTemplates": []any{}}})

	case "prompts/list":
		s.write(w, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"prompts": []any{}}})

	case "resources/read":
		var p struct {
			URI string `json:"uri"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.URI != AppResourceURI {
			s.write(w, rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: fmt.Sprintf("unknown resource: %s", p.URI)},
			})
			return
		}
		s.write(w, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"contents": []map[string]any{
					{
						"uri":      AppResourceURI,
						"mimeType": AppResourceMIME,
						"text":     s.htmlFn(),
						"_meta": map[string]any{
							"ui": map[string]any{
								"prefersBorder": false,
							},
						},
					},
				},
			},
		})

	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		_ = json.Unmarshal(req.Params, &p)
		tool, ok := s.toolIndex[p.Name]
		if !ok {
			s.write(w, rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("unknown tool: %s", p.Name)},
			})
			return
		}
		res, err := tool.Handler(ctx, p.Arguments)
		if err != nil {
			res = ErrorResult(err.Error())
		}
		s.write(w, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: res})

	default:
		s.write(w, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		})
	}
}

func (s *Server) write(w io.Writer, resp rpcResponse) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(resp); err != nil {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = w.Write(buf.Bytes())
}

func TextResult(text string, structured any) *ToolResult {
	return &ToolResult{
		Content:           []ContentBlock{{Type: "text", Text: text}},
		StructuredContent: structured,
	}
}

func ErrorResult(msg string) *ToolResult {
	return &ToolResult{
		Content: []ContentBlock{{Type: "text", Text: msg}},
		IsError: true,
	}
}
