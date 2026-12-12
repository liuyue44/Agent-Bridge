package pifamily

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/antigravity/agent-bridge/internal/envpath"
	"github.com/antigravity/agent-bridge/internal/proclimit"
)

// rpcSession wraps a single long-lived `pi --mode rpc` or `omp --mode rpc` subprocess.
// Each concurrent conversation gets its own isolated rpcSession instance and Job Object.
type rpcLaunchConfig struct {
	sandbox    string
	toolsKey   string
	model      string
	reasoning  string
	cwd        string
	memLimitMB int
}

func (c rpcLaunchConfig) compatibleWith(next rpcLaunchConfig) bool {
	if c.sandbox != next.sandbox || c.toolsKey != next.toolsKey || c.cwd != next.cwd || c.memLimitMB != next.memLimitMB {
		return false
	}
	if next.model != "" && !strings.EqualFold(c.model, next.model) {
		return false
	}
	if next.reasoning != "" && !strings.EqualFold(c.reasoning, next.reasoning) {
		return false
	}
	return true
}

type rpcSession struct {
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	stdout      io.ReadCloser
	stderr      *tailBuffer
	guard       *proclimit.Guard
	usesSettled bool

	writeGate      chan struct{}
	reqSeq         atomic.Int64
	closeStdinOnce sync.Once

	mu        sync.Mutex
	cfg       rpcLaunchConfig
	sessionID string
	sessFile  string
	lastUsed  time.Time
	closed    bool
	respWait  map[string]chan rpcResponse
	turn      *activeTurn
	doneCh    chan struct{}
}

type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(max int) *tailBuffer {
	return &tailBuffer{max: max}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	if len(b.buf)+len(p) > b.max {
		drop := len(b.buf) + len(p) - b.max
		copy(b.buf, b.buf[drop:])
		b.buf = b.buf[:len(b.buf)-drop]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *tailBuffer) String() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(core.StripANSI(string(b.buf)))
}

type rpcResponse struct {
	ID      string          `json:"id"`
	Command string          `json:"command"`
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
}

type activeTurn struct {
	emit        core.EmitFunc
	doneCh      chan turnOutcome
	buf         strings.Builder
	lastError   string
	toolPartial map[string]string
}

type turnOutcome struct {
	text string
	err  error
}

func startRPCSession(ctx context.Context, bin string, args []string, cwd, knownSessionID string, memLimitMB int, usesSettled bool) (*rpcSession, error) {
	cmd := exec.Command(bin, args...)
	proclimit.ConfigureCmd(cmd)
	if env := envpath.EnvWithPrependDir(bin); env != nil {
		cmd.Env = env
	}
	if cwd != "" {
		cmd.Dir = cwd
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	stderrBuf := newTailBuffer(4 << 10)
	cmd.Stderr = stderrBuf
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}

	guard, _ := proclimit.NewGuard(memLimitMB)
	if guard != nil && cmd.Process != nil {
		_ = guard.Attach(cmd.Process.Pid)
	}

	s := &rpcSession{
		cmd:         cmd,
		stdin:       stdin,
		stdout:      stdout,
		stderr:      stderrBuf,
		guard:       guard,
		usesSettled: usesSettled,
		writeGate:   make(chan struct{}, 1),
		sessionID:   knownSessionID,
		lastUsed:    time.Now(),
		respWait:    make(map[string]chan rpcResponse),
		doneCh:      make(chan struct{}),
	}
	go s.readLoop()

	// Query initial state to verify RPC readiness and learn canonical sessionId/sessionFile.
	stateCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, stateErr := s.call(stateCtx, map[string]any{"type": "get_state"})
	if stateErr != nil {
		_ = s.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("rpc startup handshake failed: %w", stateErr)
	}
	if !resp.Success {
		_ = s.Close()
		msg := strings.TrimSpace(resp.Error)
		if msg == "" {
			msg = "get_state returned success=false"
		}
		return nil, fmt.Errorf("rpc startup handshake failed: %s", msg)
	}
	var st struct {
		SessionID   string `json:"sessionId"`
		SessionFile string `json:"sessionFile"`
	}
	if json.Unmarshal(resp.Data, &st) == nil {
		s.mu.Lock()
		if st.SessionID != "" {
			s.sessionID = st.SessionID
		}
		if st.SessionFile != "" {
			s.sessFile = st.SessionFile
		}
		s.mu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		_ = s.Close()
		return nil, err
	}
	if !s.touch() {
		_ = s.Close()
		if errTxt := s.stderr.String(); errTxt != "" {
			return nil, fmt.Errorf("rpc process exited during startup: %s", errTxt)
		}
		return nil, errors.New("rpc process exited during startup")
	}
	return s, nil
}

func (s *rpcSession) readLoop() {
	defer close(s.doneCh)
	const maxRPCLineBytes = 32 << 20
	reader := bufio.NewReaderSize(s.stdout, 64<<10)
	var buf []byte
	var skip bool
	var readErr error
	for {
		part, err := reader.ReadSlice('\n')
		if !skip {
			if len(buf)+len(part) > maxRPCLineBytes {
				buf, skip = nil, true
			} else if len(buf) > 0 || err == bufio.ErrBufferFull {
				buf = append(buf, part...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		line := part
		if len(buf) > 0 {
			line = buf
			buf = nil
		}
		if skip {
			skip = false
			if err != nil {
				if err != io.EOF {
					readErr = err
				}
				break
			}
			continue
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) > 0 {
			s.handleLine(line)
		}
		if err != nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}
	}
	s.stop()
	_ = s.cmd.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, ch := range s.respWait {
		close(ch)
		delete(s.respWait, id)
	}
	if s.turn != nil {
		err := s.attachStderr("rpc process exited", readErr)
		s.turn.doneCh <- turnOutcome{text: s.turn.buf.String(), err: err}
		s.turn = nil
	}
}

func (s *rpcSession) attachStderr(defaultMsg string, cause error) error {
	errTxt := s.stderr.String()
	switch {
	case cause != nil && errTxt != "":
		return fmt.Errorf("%w: %s", cause, errTxt)
	case cause != nil:
		return cause
	case errTxt != "":
		return fmt.Errorf("%s: %s", defaultMsg, errTxt)
	default:
		return errors.New(defaultMsg)
	}
}

func (s *rpcSession) handleLine(line []byte) {
	var env struct {
		Type   string `json:"type"`
		ID     string `json:"id"`
		Method string `json:"method"`
	}
	if json.Unmarshal(line, &env) != nil {
		return
	}

	if env.Type == "response" && env.ID != "" {
		var resp rpcResponse
		if json.Unmarshal(line, &resp) == nil {
			s.mu.Lock()
			ch := s.respWait[resp.ID]
			delete(s.respWait, resp.ID)
			s.lastUsed = time.Now()
			s.mu.Unlock()
			if ch != nil {
				ch <- resp
			}
		}
		return
	}

	// Non-interactive bridge must cancel dialog extension UI requests immediately
	// so extensions (e.g. select/confirm/input/editor) never stall the RPC turn.
	if env.Type == "extension_ui_request" {
		if env.ID != "" {
			switch env.Method {
			case "select", "confirm", "input", "editor":
				go func(id string) {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					_ = s.writeJSON(ctx, map[string]any{
						"type":      "extension_ui_response",
						"id":        id,
						"cancelled": true,
					})
				}(env.ID)
			}
		}
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	turn := s.turn
	if turn == nil || s.closed {
		return
	}
	ev, finalText, finished, err := parseRPCEventForTurn(line, s.sessionID, s.usesSettled, turn)
	if ev != nil {
		if ev.Kind == core.EventDelta {
			turn.buf.WriteString(ev.Text)
		} else if ev.Kind == core.EventMessage && ev.Role == "assistant" && ev.Text != "" {
			turn.buf.Reset()
			turn.buf.WriteString(ev.Text)
		}
		if turn.emit != nil {
			turn.emit(*ev)
		}
	}
	if finished {
		if finalText == "" {
			finalText = turn.buf.String()
		}
		s.turn = nil
		s.lastUsed = time.Now()
		turn.doneCh <- turnOutcome{text: finalText, err: err}
	}
}

func parseRPCEvent(line []byte, sessionID string) (*core.Event, string, bool, error) {
	return parseRPCEventForTurn(line, sessionID, false, nil)
}

func parseRPCEventForTurn(line []byte, sessionID string, usesSettled bool, turn *activeTurn) (*core.Event, string, bool, error) {
	var raw struct {
		Type                  string          `json:"type"`
		ToolName              string          `json:"toolName"`
		Name                  string          `json:"name"`
		ToolCallID            string          `json:"toolCallId"`
		Args                  json.RawMessage `json:"args"`
		Arguments             json.RawMessage `json:"arguments"`
		Input                 json.RawMessage `json:"input"`
		PartialResult         json.RawMessage `json:"partialResult"`
		Result                json.RawMessage `json:"result"`
		Output                json.RawMessage `json:"output"`
		DurationMs            int64           `json:"durationMs"`
		IsError               bool            `json:"isError"`
		Error                 string          `json:"error"`
		ErrorMessage          string          `json:"errorMessage"`
		FinalError            string          `json:"finalError"`
		Success               *bool           `json:"success"`
		Attempt               int             `json:"attempt"`
		MaxAttempts           int             `json:"maxAttempts"`
		Aborted               bool            `json:"aborted"`
		Delta                 string          `json:"delta"`
		AssistantMessageEvent json.RawMessage `json:"assistantMessageEvent"`
		Message               json.RawMessage `json:"message"`
		Messages              json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(line, &raw) != nil {
		return nil, "", false, nil
	}

	switch raw.Type {
	case "message_update":
		delta := raw.Delta
		evType := ""
		if len(raw.AssistantMessageEvent) > 0 {
			var inner struct {
				Type  string `json:"type"`
				Delta string `json:"delta"`
			}
			if json.Unmarshal(raw.AssistantMessageEvent, &inner) == nil {
				evType = inner.Type
				if inner.Delta != "" {
					delta = inner.Delta
				}
			}
		}
		if delta == "" {
			return nil, "", false, nil
		}
		var kind core.EventKind
		switch {
		case evType == "" || evType == "text_delta":
			kind = core.EventDelta
		case evType == "thinking_delta" || strings.Contains(evType, "thinking"):
			kind = core.EventThinking
		default:
			// Ignore toolcall_delta and non-text block events so serialized tool args never pollute chat text.
			return nil, "", false, nil
		}
		return &core.Event{Kind: kind, SessionID: sessionID, Role: "assistant", Text: delta}, "", false, nil

	case "tool_execution_start":
		name := raw.ToolName
		if name == "" {
			name = raw.Name
		}
		detail := core.SummarizeToolArgs(raw.Args)
		if detail == "" {
			detail = core.SummarizeToolArgs(raw.Arguments)
		}
		if detail == "" {
			detail = core.SummarizeToolArgs(raw.Input)
		}
		action := classifyPiToolAction(name)
		command := ""
		if action == "run" {
			rawCmd := core.ExtractRawToolArg(raw.Args, "command", "cmd")
			if rawCmd == "" {
				rawCmd = core.ExtractRawToolArg(raw.Arguments, "command", "cmd")
			}
			if rawCmd == "" {
				rawCmd = core.ExtractRawToolArg(raw.Input, "command", "cmd")
			}
			if rawCmd != "" {
				action, name, detail, command = core.ClassifyShellCommand(rawCmd)
			}
		}
		return &core.Event{Kind: core.EventToolStart, SessionID: sessionID, ToolName: name, ToolAction: action, ToolCallID: raw.ToolCallID, Text: detail, Command: command}, "", false, nil

	case "tool_execution_update":
		out := extractPiToolOutput(raw.PartialResult)
		if out == "" {
			return nil, "", false, nil
		}
		delta := out
		if turn != nil && raw.ToolCallID != "" {
			if turn.toolPartial == nil {
				turn.toolPartial = make(map[string]string)
			}
			prev := turn.toolPartial[raw.ToolCallID]
			if out == prev {
				return nil, "", false, nil
			}
			if prev != "" && strings.HasPrefix(out, prev) {
				delta = out[len(prev):]
			} else if prev != "" {
				delta = "\n" + out
			}
			turn.toolPartial[raw.ToolCallID] = out
		}
		if delta == "" {
			return nil, "", false, nil
		}
		name := raw.ToolName
		if name == "" {
			name = raw.Name
		}
		return &core.Event{Kind: core.EventToolOutput, SessionID: sessionID, ToolName: name, ToolCallID: raw.ToolCallID, Text: delta}, "", false, nil

	case "tool_execution_end":
		if turn != nil && raw.ToolCallID != "" {
			delete(turn.toolPartial, raw.ToolCallID)
		}
		name := raw.ToolName
		if name == "" {
			name = raw.Name
		}
		out := extractPiToolOutput(raw.Result)
		if out == "" {
			out = extractPiToolOutput(raw.Output)
		}
		return &core.Event{Kind: core.EventToolEnd, SessionID: sessionID, ToolName: name, ToolCallID: raw.ToolCallID, Output: out, DurationMs: raw.DurationMs, IsError: raw.IsError}, "", false, nil

	case "message_end":
		text, stopReason, errMsg := inspectAssistantMessage(raw.Message)
		if turn != nil {
			switch stopReason {
			case "error":
				if errMsg != "" {
					turn.lastError = errMsg
				} else {
					turn.lastError = "provider error"
				}
			case "aborted":
				if turn.lastError == "" {
					if errMsg != "" {
						turn.lastError = errMsg
					} else {
						turn.lastError = "aborted"
					}
				}
			default:
				if text != "" {
					turn.lastError = ""
				}
			}
		}
		if text != "" {
			return &core.Event{Kind: core.EventMessage, SessionID: sessionID, Role: "assistant", Text: text}, "", false, nil
		}

	case "auto_retry_start":
		msg := "自动重试中…"
		if raw.Attempt > 0 && raw.MaxAttempts > 0 {
			msg = fmt.Sprintf("自动重试中 (%d/%d)", raw.Attempt, raw.MaxAttempts)
		}
		if detail := core.CompactOneLine(raw.ErrorMessage, 120); detail != "" {
			msg += ": " + detail
		}
		return &core.Event{Kind: core.EventStatus, SessionID: sessionID, Text: msg}, "", false, nil

	case "auto_retry_end":
		if turn != nil {
			if raw.Success != nil && *raw.Success {
				turn.lastError = ""
			} else if raw.FinalError != "" {
				turn.lastError = raw.FinalError
			}
		}

	case "agent_end":
		var final string
		var msgErr string
		if len(raw.Messages) > 0 {
			var msgs []json.RawMessage
			if json.Unmarshal(raw.Messages, &msgs) == nil {
				for i := len(msgs) - 1; i >= 0; i-- {
					t, stopReason, errMsg := inspectAssistantMessage(msgs[i])
					if msgErr == "" && (stopReason == "error" || stopReason == "aborted") {
						msgErr = errMsg
						if msgErr == "" {
							msgErr = stopReason
						}
					}
					if t != "" {
						final = t
						break
					}
				}
			}
		}
		if turn != nil {
			if final != "" {
				turn.buf.Reset()
				turn.buf.WriteString(final)
			}
			if raw.Error != "" {
				turn.lastError = raw.Error
			} else if msgErr != "" && turn.lastError == "" {
				turn.lastError = msgErr
			}
		}
		if usesSettled {
			// Pi may still perform automatic retries, overflow recovery, compaction, or queued follow-ups.
			return nil, "", false, nil
		}
		var err error
		if raw.Error != "" {
			err = errors.New(raw.Error)
		} else if msgErr != "" {
			err = errors.New(msgErr)
		} else if turn != nil && turn.lastError != "" {
			err = errors.New(turn.lastError)
		}
		return nil, final, true, err

	case "agent_settled":
		var err error
		switch {
		case raw.Aborted:
			err = context.Canceled
		case raw.Error != "":
			err = errors.New(raw.Error)
		case turn != nil && turn.lastError != "":
			err = errors.New(turn.lastError)
		}
		return nil, "", true, err
	}
	return nil, "", false, nil
}

func inspectAssistantMessage(raw json.RawMessage) (text string, stopReason string, errorMessage string) {
	if len(raw) == 0 {
		return "", "", ""
	}
	var msg struct {
		Role         string          `json:"role"`
		Content      json.RawMessage `json:"content"`
		StopReason   string          `json:"stopReason"`
		ErrorMessage string          `json:"errorMessage"`
	}
	if json.Unmarshal(raw, &msg) != nil || (msg.Role != "" && msg.Role != "assistant") {
		return "", "", ""
	}
	stopReason = msg.StopReason
	errorMessage = strings.TrimSpace(msg.ErrorMessage)
	var str string
	if json.Unmarshal(msg.Content, &str) == nil {
		return str, stopReason, errorMessage
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(msg.Content, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Text != "" && (b.Type == "" || b.Type == "text" || b.Type == "output_text") {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, ""), stopReason, errorMessage
	}
	return "", stopReason, errorMessage
}

func classifyPiToolAction(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(lower, "mcp__") {
		return "mcp"
	}
	switch lower {
	case "read", "read_file", "view", "view_file":
		return "read"
	case "grep", "search", "rg", "find_in_files":
		return "search"
	case "find", "glob", "ls", "list", "list_dir":
		return "list"
	case "edit", "write", "patch", "apply_patch", "write_file", "edit_file":
		return "edit"
	case "bash", "shell", "powershell", "codemode", "exec", "terminal", "command":
		return "run"
	case "web_search", "fetch", "web_fetch":
		return "web"
	}
	switch {
	case strings.Contains(lower, "search") || strings.Contains(lower, "grep"):
		return "search"
	case strings.Contains(lower, "read") || strings.Contains(lower, "view"):
		return "read"
	case strings.Contains(lower, "edit") || strings.Contains(lower, "write") || strings.Contains(lower, "patch"):
		return "edit"
	case strings.Contains(lower, "bash") || strings.Contains(lower, "shell") || strings.Contains(lower, "exec"):
		return "run"
	default:
		return ""
	}
}

func extractPiToolOutput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return core.TruncateUTF8(strings.TrimSpace(core.StripANSI(str)), 8<<10)
	}
	var obj struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Text   string `json:"text"`
		Output string `json:"output"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if len(obj.Content) > 0 {
			var parts []string
			for _, c := range obj.Content {
				if t := strings.TrimSpace(c.Text); t != "" {
					parts = append(parts, t)
				}
			}
			if len(parts) > 0 {
				return core.TruncateUTF8(core.StripANSI(strings.Join(parts, "\n")), 8<<10)
			}
		}
		if t := strings.TrimSpace(obj.Text); t != "" {
			return core.TruncateUTF8(core.StripANSI(t), 8<<10)
		}
		if t := strings.TrimSpace(obj.Output); t != "" {
			return core.TruncateUTF8(core.StripANSI(t), 8<<10)
		}
	}
	return ""
}

func (s *rpcSession) call(ctx context.Context, payload map[string]any) (rpcResponse, error) {
	id := fmt.Sprintf("r-%d", s.reqSeq.Add(1))
	payload["id"] = id

	ch := make(chan rpcResponse, 1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return rpcResponse{}, s.attachStderr("rpc session closed", nil)
	}
	s.respWait[id] = ch
	s.lastUsed = time.Now()
	s.mu.Unlock()

	if err := s.writeJSON(ctx, payload); err != nil {
		s.mu.Lock()
		delete(s.respWait, id)
		s.mu.Unlock()
		// Wait briefly for readLoop (which closes doneCh after cmd.Wait()) so any
		// stderr flushed by an exiting child is captured in tailBuffer.
		select {
		case <-s.doneCh:
		case <-time.After(150 * time.Millisecond):
		}
		return rpcResponse{}, s.attachStderr("rpc write failed", err)
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return rpcResponse{}, s.attachStderr("rpc session closed while waiting response", nil)
		}
		return resp, nil
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.respWait, id)
		s.mu.Unlock()
		return rpcResponse{}, s.attachStderr("rpc call canceled", ctx.Err())
	}
}

func (s *rpcSession) hasActiveTurn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && s.turn != nil
}

func (s *rpcSession) writeJSON(ctx context.Context, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	select {
	case s.writeGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-s.doneCh:
		return errors.New("rpc session closed")
	}
	defer func() { <-s.writeGate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, s.stop)
	_, err = s.stdin.Write(append(raw, '\n'))
	stop()
	if err != nil {
		s.stop()
	}
	return err
}

func parseDisposition(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var d struct {
		Disposition string `json:"disposition"`
	}
	if json.Unmarshal(raw, &d) == nil {
		return d.Disposition
	}
	return ""
}

func (s *rpcSession) RunTurn(ctx context.Context, prompt, deliverAs string, emit core.EmitFunc) (string, error) {
	turn := &activeTurn{emit: emit, doneCh: make(chan turnOutcome, 1)}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", errors.New("rpc session closed")
	}
	if s.turn != nil {
		s.mu.Unlock()
		// Queue onto already running turn via steer/follow_up without blocking.
		cmdType := "follow_up"
		if deliverAs == "steer" {
			cmdType = "steer"
		}
		resp, err := s.call(ctx, map[string]any{"type": cmdType, "message": prompt})
		if err != nil {
			return "", err
		}
		if !resp.Success {
			return "", errors.New(resp.Error)
		}
		if parseDisposition(resp.Data) == "handled" {
			return "handled (" + cmdType + ")", nil
		}
		return "queued (" + cmdType + ")", nil
	}
	s.turn = turn
	s.mu.Unlock()

	cmd := map[string]any{"type": "prompt", "message": prompt}
	if deliverAs != "" {
		cmd["streamingBehavior"] = deliverAs
	}
	resp, err := s.call(ctx, cmd)
	if err != nil {
		if ctx.Err() != nil {
			return s.abortTurn(turn, ctx.Err())
		}
		return s.clearTurn(turn), err
	}
	if !resp.Success {
		return s.clearTurn(turn), errors.New(resp.Error)
	}
	if parseDisposition(resp.Data) == "handled" {
		text := s.clearTurn(turn)
		if text == "" {
			text = "handled"
		}
		return text, nil
	}

	select {
	case out := <-turn.doneCh:
		return out.text, out.err
	case <-ctx.Done():
		return s.abortTurn(turn, ctx.Err())
	}
}

func (s *rpcSession) abortTurn(turn *activeTurn, cause error) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if resp, err := s.call(ctx, map[string]any{"type": "abort"}); err == nil && resp.Success {
		select {
		case out := <-turn.doneCh:
			return out.text, cause
		case <-ctx.Done():
		}
	}
	s.stop()
	return s.clearTurn(turn), cause
}

func (s *rpcSession) clearTurn(turn *activeTurn) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn == turn {
		s.turn = nil
		s.lastUsed = time.Now()
	}
	return turn.buf.String()
}

func (s *rpcSession) isIdleExpired(ttl time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed || (s.turn == nil && len(s.respWait) == 0 && time.Since(s.lastUsed) > ttl)
}

func (s *rpcSession) touch() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.lastUsed = time.Now()
	return true
}

func (s *rpcSession) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

func (s *rpcSession) Metrics() core.SessionMetrics {
	if s.guard == nil {
		return core.SessionMetrics{}
	}
	st := s.guard.Stats()
	return core.SessionMetrics{
		MemoryMB:     st.MemoryMB,
		PeakMemoryMB: st.PeakMemoryMB,
		LimitMB:      st.LimitMB,
		ActiveProcs:  st.ActiveProcs,
	}
}

func (s *rpcSession) cfgCompatibleWith(next rpcLaunchConfig) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.compatibleWith(next)
}

func (s *rpcSession) updateConfig(model, reasoning string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if model != "" {
		s.cfg.model = model
	}
	if reasoning != "" {
		s.cfg.reasoning = reasoning
	}
}

func (s *rpcSession) closeStdin() {
	s.closeStdinOnce.Do(func() {
		if s.stdin != nil {
			_ = s.stdin.Close()
		}
	})
}

func (s *rpcSession) stop() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	if s.guard != nil {
		_ = s.guard.Close()
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	s.closeStdin()
	if s.stdout != nil {
		_ = s.stdout.Close()
	}
}

func (s *rpcSession) Close() error {
	// Prefer stdin EOF first so Pi/OMP can flush extensions & MCP cleanly before forced kill.
	s.mu.Lock()
	alreadyClosed := s.closed
	s.mu.Unlock()
	if !alreadyClosed {
		s.closeStdin()
		select {
		case <-s.doneCh:
			s.stop()
			return nil
		case <-time.After(1500 * time.Millisecond):
		}
	}
	s.stop()
	<-s.doneCh
	return nil
}
