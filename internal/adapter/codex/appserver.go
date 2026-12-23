package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/antigravity/agent-bridge/internal/envpath"
	"github.com/antigravity/agent-bridge/internal/proclimit"
)

const bridgeClientVersion = "0.3.15"

type appRPCMsg struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// dispatchManagedAppServer runs a Codex turn through the official `codex app-server` JSON-RPC protocol.
// Threads created this way natively receive source="vscode" (so they appear immediately in Codex Desktop)
// and emit true streaming deltas plus structured imageGeneration saved paths.
func (a *Adapter) dispatchManagedAppServer(ctx context.Context, bin string, req core.DispatchRequest, emit core.EmitFunc) (sessionID, text string, dispatchErr error) {
	stderr := core.NewTailBuffer(4 << 10)
	a.diag.write(req.TaskID, "start resume=%t", req.SessionID != "")
	defer func() {
		tail := ""
		if dispatchErr != nil {
			tail = stderr.String()
		}
		a.diag.finish(req.TaskID, dispatchErr, tail)
	}()
	home := CodexHome()
	effectiveCwd := strings.TrimSpace(req.Cwd)
	if effectiveCwd == "" {
		effectiveCwd = DefaultWorkspace(home)
	}
	if effectiveCwd != "" {
		_ = os.MkdirAll(effectiveCwd, 0o755)
	}

	beforeImgs := snapshotGeneratedImages(home, req.SessionID)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	trackKey := req.SessionID
	if trackKey == "" {
		trackKey = req.TaskID
	}
	turnHandle := a.track(trackKey, cancel)
	defer func() { a.untrack(trackKey, turnHandle) }()

	// Process cleanup must not turn an RPC/stream failure into a user abort.
	procCtx, stopProcess := context.WithCancel(runCtx)
	defer stopProcess()
	cmd := exec.CommandContext(procCtx, bin, "app-server")
	cmd.WaitDelay = 2 * time.Second
	proclimit.ConfigureCmd(cmd)
	if env := envpath.EnvWithPrependDir(bin); env != nil {
		cmd.Env = env
	}
	if effectiveCwd != "" {
		cmd.Dir = effectiveCwd
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return req.SessionID, "", err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return req.SessionID, "", err
	}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return req.SessionID, "", err
	}
	guard, _ := proclimit.NewGuard(req.MemoryLimitMB)
	if guard != nil && cmd.Process != nil {
		_ = guard.Attach(cmd.Process.Pid)
		a.trackGuard(trackKey, guard)
		defer func() {
			a.untrackGuard(trackKey, guard)
			_ = guard.Close()
		}()
	}

	var killOnce sync.Once
	killTree := func() {
		killOnce.Do(func() {
			stopProcess()
			_ = stdin.Close()
			if guard != nil {
				_ = guard.Close()
			}
			_ = stdout.Close()
		})
	}

	rekey := func(newID string) {
		if newID == "" || newID == trackKey {
			return
		}
		a.untrack(trackKey, turnHandle)
		a.untrackGuard(trackKey, guard)
		trackKey = newID
		a.trackHandle(trackKey, turnHandle)
		if guard != nil {
			a.trackGuard(trackKey, guard)
		}
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	nextID := 0

	writeJSON := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		b = append(b, '\n')
		_, err = stdin.Write(b)
		return err
	}

	replyDecline := func(rawID json.RawMessage) {
		_ = writeJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      json.RawMessage(rawID),
			"error":   map[string]any{"code": -32601, "message": "non-interactive bridge declined server request"},
		})
	}

	// Bound both pipe writes and the blocking Scan. A timed-out connection
	// cannot be reused: a late reply would belong to the abandoned request.
	callRPC := func(method string, params any) (result json.RawMessage, err error) {
		var code int
		timer := time.AfterFunc(appRPCTimeout, killTree)
		defer func() {
			if !timer.Stop() {
				result, err = nil, fmt.Errorf("%s timed out after %s: %w", method, appRPCTimeout, context.DeadlineExceeded)
			}
			if err != nil {
				a.diag.write(req.TaskID, "rpc_error method=%s code=%d timeout=%t", method, code, errors.Is(err, context.DeadlineExceeded))
			}
		}()
		nextID++
		wantID := fmt.Sprintf("%d", nextID)
		if err := writeJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      nextID,
			"method":  method,
			"params":  params,
		}); err != nil {
			return nil, err
		}
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var msg appRPCMsg
			if json.Unmarshal(line, &msg) != nil {
				continue
			}
			if len(msg.ID) > 0 && msg.Method != "" {
				replyDecline(msg.ID)
				continue
			}
			if strings.TrimSpace(string(msg.ID)) == wantID {
				if msg.Error != nil {
					code = msg.Error.Code
					return nil, fmt.Errorf("%s: %s (code %d)", method, msg.Error.Message, msg.Error.Code)
				}
				return msg.Result, nil
			}
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
		errTxt := strings.TrimSpace(stderr.String())
		if errTxt != "" {
			return nil, fmt.Errorf("%s failed: %s", method, errTxt)
		}
		return nil, fmt.Errorf("%s: unexpected EOF", method)
	}

	failEarly := func(sid string, rpcErr error) (string, string, error) {
		killTree()
		_ = cmd.Wait()
		if err := runCtx.Err(); err != nil {
			return sid, "", err
		}
		return sid, "", rpcErr
	}

	// 1. Handshake
	if _, err := callRPC("initialize", map[string]any{
		"clientInfo": map[string]any{
			"name":    "codex_vscode",
			"title":   "Antigravity Agent Bridge",
			"version": bridgeClientVersion,
		},
	}); err != nil {
		return failEarly(req.SessionID, err)
	}
	_ = writeJSON(map[string]any{"jsonrpc": "2.0", "method": "initialized"})

	// 2. Start or resume thread
	sandbox := req.Sandbox
	if sandbox == "" {
		sandbox = "read-only"
	}
	sessID := req.SessionID
	fellBackNew := false
	if sessID != "" {
		resumeParams := map[string]any{
			"threadId":       sessID,
			"approvalPolicy": "never",
			"sandbox":        sandbox,
		}
		if effectiveCwd != "" {
			resumeParams["cwd"] = effectiveCwd
		}
		if req.Model != "" {
			resumeParams["model"] = req.Model
		}
		if _, err := callRPC("thread/resume", resumeParams); err != nil {
			if strings.Contains(err.Error(), "is archived") {
				if _, err = callRPC("thread/unarchive", map[string]any{"threadId": sessID}); err == nil {
					_, err = callRPC("thread/resume", resumeParams)
				}
			}
			if err != nil {
				if req.AutoReused && runCtx.Err() == nil && isMissingCodexThreadError(err) {
					// Auto-reused session was deleted or unreadable on disk; transparently start a fresh thread.
					sessID = ""
					fellBackNew = true
				} else {
					return failEarly(sessID, err)
				}
			}
		}
	}
	if sessID == "" {
		startParams := map[string]any{
			"approvalPolicy": "never",
			"sandbox":        sandbox,
		}
		if effectiveCwd != "" {
			startParams["cwd"] = effectiveCwd
		}
		if req.Model != "" {
			startParams["model"] = req.Model
		}
		rawRes, err := callRPC("thread/start", startParams)
		if err != nil {
			return failEarly("", err)
		}
		var started struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		if err := json.Unmarshal(rawRes, &started); err != nil || started.Thread.ID == "" {
			return failEarly("", fmt.Errorf("thread/start returned empty thread id"))
		}
		sessID = started.Thread.ID
		rekey(sessID)
		if emit != nil {
			var meta map[string]any
			if fellBackNew {
				meta = map[string]any{"fallbackNew": true}
			}
			emit(core.Event{Kind: core.EventSessionUpdate, SessionID: sessID, Meta: meta})
		}
		beforeImgs = snapshotGeneratedImages(home, sessID)
	}

	// 3. Start turn (with localImage attachments when provided)
	input := make([]map[string]any, 0, len(req.Images)+1)
	for _, img := range req.Images {
		if p := strings.TrimSpace(img); p != "" {
			input = append(input, map[string]any{"type": "localImage", "path": p})
		}
	}
	input = append(input, map[string]any{"type": "text", "text": req.Prompt})

	turnParams := map[string]any{
		"threadId":       sessID,
		"input":          input,
		"approvalPolicy": "never",
		"summary":        "auto",
	}
	if effectiveCwd != "" {
		turnParams["cwd"] = effectiveCwd
	}
	if req.Model != "" {
		turnParams["model"] = req.Model
	}
	if req.ReasoningEffort != "" {
		turnParams["effort"] = req.ReasoningEffort
	}
	if sandbox == "workspace-write" && len(req.AddDirs) > 0 {
		roots := make([]string, 0, len(req.AddDirs)+1)
		if effectiveCwd != "" {
			roots = append(roots, effectiveCwd)
		}
		roots = append(roots, req.AddDirs...)
		turnParams["sandboxPolicy"] = map[string]any{
			"type":          "workspaceWrite",
			"writableRoots": roots,
			"networkAccess": false,
		}
	}

	turnRaw, err := callRPC("turn/start", turnParams)
	if err != nil {
		return failEarly(sessID, err)
	}
	var turnResp struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err := json.Unmarshal(turnRaw, &turnResp); err != nil || turnResp.Turn.ID == "" {
		return failEarly(sessID, errors.New("turn/start returned invalid turn id"))
	}
	targetTurnID := turnResp.Turn.ID

	// 4. Stream notifications until turn/completed (single-goroutine select with 120ms output flush timer)
	st := newAppStreamState()
	turnCompleted := false
	idleTimeout := time.Duration(req.IdleTimeoutSec) * time.Second
	var idleCh <-chan time.Time
	if idleTimeout > 0 {
		ticker := time.NewTicker(min(idleTimeout, 5*time.Second))
		defer ticker.Stop()
		idleCh = ticker.C
	}

	linesCh := make(chan []byte, 32)
	stopScan := make(chan struct{})
	scanDone := make(chan struct{})
	var scanErr error
	go func() {
		defer close(scanDone)
		stopped := false
		for scanner.Scan() {
			raw := bytes.TrimSpace(scanner.Bytes())
			if len(raw) == 0 {
				continue
			}
			cp := append([]byte(nil), raw...)
			select {
			case linesCh <- cp:
			case <-stopScan:
				stopped = true
			case <-runCtx.Done():
				stopped = true
			}
			if stopped {
				break
			}
		}
		close(linesCh)
		if !stopped {
			scanErr = scanner.Err()
		}
		// Drain any trailing stdout notifications after turn/completed so the child
		// process never blocks on a full stdout pipe while exiting after stdin EOF.
		_, _ = io.Copy(io.Discard, stdout)
	}()

	var flushTimer *time.Timer
	var flushCh <-chan time.Time
	armFlush := func() {
		if !st.hasPendingOutput() {
			if flushTimer != nil {
				if !flushTimer.Stop() {
					select {
					case <-flushTimer.C:
					default:
					}
				}
				flushCh = nil
			}
			return
		}
		if flushCh != nil {
			return
		}
		if flushTimer == nil {
			flushTimer = time.NewTimer(appOutputFlushEvery)
		} else {
			flushTimer.Reset(appOutputFlushEvery)
		}
		flushCh = flushTimer.C
	}
	defer func() {
		if flushTimer != nil {
			flushTimer.Stop()
		}
	}()

streamLoop:
	for {
		select {
		case line, ok := <-linesCh:
			if !ok {
				break streamLoop
			}
			var msg appRPCMsg
			if json.Unmarshal(line, &msg) != nil {
				continue
			}
			if len(msg.ID) > 0 && msg.Method != "" {
				replyDecline(msg.ID)
				continue
			}
			retries := st.retryCount
			done := handleAppServerNotification(msg.Method, msg.Params, sessID, targetTurnID, emit, st)
			if retries != st.retryCount {
				a.diag.write(req.TaskID, "willRetry count=%d", st.retryCount)
			}
			armFlush()
			if done {
				turnCompleted = true
				break streamLoop
			}
		case now := <-idleCh:
			if seconds := st.idleWarning(now, idleTimeout); seconds > 0 {
				a.diag.write(req.TaskID, "idle seconds=%d", seconds)
				if emit != nil {
					emit(core.Event{
						Kind:      core.EventStatus,
						SessionID: sessID,
						Text:      fmt.Sprintf("Codex 主线程已静默 %d 秒，仍在等待响应", seconds),
						Meta:      map[string]any{"idleSec": seconds},
					})
				}
			}
		case <-flushCh:
			flushCh = nil
			st.flushPendingOutput(sessID, emit)
		case <-runCtx.Done():
			break streamLoop
		}
	}
	st.flushPendingOutput(sessID, emit)
	close(stopScan)
	_ = stdin.Close()
	if !turnCompleted {
		// Terminate the entire process tree & close pipes promptly if canceled or if scanner
		// aborted early (e.g. oversized line > 8 MiB) so cmd.Wait() never blocks.
		killTree()
	} else {
		exitTimer := time.AfterFunc(2*time.Second, killTree)
		defer exitTimer.Stop()
	}

	waitErr := cmd.Wait()
	<-scanDone

	lastMsg := st.lastMsg
	if lastMsg == "" && st.deltaBuf.Len() > 0 {
		lastMsg = st.deltaBuf.String()
	}

	// 5. Collect generated images and copy into requested target or workspace/generated_images
	if collected := collectGeneratedImages(home, sessID, beforeImgs, st.imgPaths, req.OutputFile, req.OutputDir, req.Cwd); len(collected) > 0 && emit != nil {
		emit(core.Event{Kind: core.EventSessionUpdate, SessionID: sessID, Images: collected})
	}

	if err := runCtx.Err(); err != nil {
		return sessID, lastMsg, err
	}
	if st.streamErr != nil {
		return sessID, lastMsg, st.streamErr
	}
	if scanErr != nil && !turnCompleted {
		return sessID, lastMsg, fmt.Errorf("codex app-server stream error: %w", scanErr)
	}
	if waitErr != nil && !turnCompleted {
		errTxt := strings.TrimSpace(stderr.String())
		if errTxt == "" {
			errTxt = waitErr.Error()
		}
		return sessID, lastMsg, errors.New(errTxt)
	}
	if !turnCompleted {
		return sessID, lastMsg, errors.New("codex app-server exited before turn completed")
	}
	return sessID, lastMsg, nil
}

func isMissingCodexThreadError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, kw := range []string{
		"thread not found",
		"rollout not found",
		"no rollout",
		"does not exist",
		"missing thread",
		"unknown thread",
		"no such file",
		"enoent",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

const (
	appRPCTimeout       = 60 * time.Second
	appToolOutputCap    = 8 << 10
	appOutputFlushBytes = 1024
	appOutputFlushEvery = 120 * time.Millisecond
)

type appStreamState struct {
	deltaBuf          strings.Builder
	lastMsg           string
	imgPaths          []string
	streamErr         error
	retryCount        int
	lastFrame         time.Time
	lastWarning       time.Time
	sawReasoningDelta map[string]bool
	sawPlanDelta      map[string]bool
	outBytes          map[string]int
	outTruncated      map[string]bool
	ansiCarry         map[string]string
	streamedTail      map[string]string
	pendingOutItemID  string
	pendingOutBuf     strings.Builder
	lastOutFlush      time.Time
}

func newAppStreamState() *appStreamState {
	return &appStreamState{
		lastFrame:         time.Now(),
		sawReasoningDelta: make(map[string]bool),
		sawPlanDelta:      make(map[string]bool),
		outBytes:          make(map[string]int),
		outTruncated:      make(map[string]bool),
		ansiCarry:         make(map[string]string),
		streamedTail:      make(map[string]string),
	}
}

func (st *appStreamState) idleWarning(now time.Time, threshold time.Duration) int {
	idle := now.Sub(st.lastFrame)
	if threshold <= 0 || idle < threshold || now.Sub(st.lastWarning) < threshold {
		return 0
	}
	st.lastWarning = now
	return int(idle / time.Second)
}

func (st *appStreamState) hasPendingOutput() bool {
	return st.pendingOutItemID != "" && st.pendingOutBuf.Len() > 0
}

func (st *appStreamState) appendToolOutput(itemID, delta, sessID string, emit core.EmitFunc) {
	if itemID == "" || delta == "" || emit == nil {
		return
	}
	if st.pendingOutItemID != "" && st.pendingOutItemID != itemID {
		st.flushPendingOutput(sessID, emit)
	}
	carry := st.ansiCarry[itemID]
	clean := core.StripANSIStream(delta, &carry)
	st.ansiCarry[itemID] = carry
	if clean == "" {
		return
	}
	// Always retain the most recent tail (up to appToolOutputCap) so late failure
	// diagnostics remain available even if early stdout exceeded the live streaming cap.
	st.streamedTail[itemID] = keepUTF8Tail(st.streamedTail[itemID]+clean, appToolOutputCap)

	if st.outTruncated[itemID] {
		return
	}
	used := st.outBytes[itemID]
	rem := appToolOutputCap - used
	if rem <= 0 {
		st.outTruncated[itemID] = true
		return
	}
	if len(clean) > rem {
		clean = core.TruncateUTF8(clean, rem)
		st.outTruncated[itemID] = true
	}
	st.outBytes[itemID] = used + len(clean)
	st.pendingOutItemID = itemID
	st.pendingOutBuf.WriteString(clean)
	if st.lastOutFlush.IsZero() {
		st.lastOutFlush = time.Now()
	}
	if st.pendingOutBuf.Len() >= appOutputFlushBytes || time.Since(st.lastOutFlush) >= appOutputFlushEvery || st.outTruncated[itemID] {
		st.flushPendingOutput(sessID, emit)
	}
}

func (st *appStreamState) takeStreamedOutput(itemID string) string {
	delete(st.ansiCarry, itemID)
	tail := st.streamedTail[itemID]
	delete(st.streamedTail, itemID)
	return strings.TrimSpace(tail)
}

func keepUTF8Tail(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func (st *appStreamState) flushPendingOutput(sessID string, emit core.EmitFunc) {
	if st.pendingOutItemID == "" || st.pendingOutBuf.Len() == 0 {
		st.pendingOutItemID = ""
		st.pendingOutBuf.Reset()
		return
	}
	if emit != nil {
		emit(core.Event{
			Kind:       core.EventToolOutput,
			SessionID:  sessID,
			ToolCallID: st.pendingOutItemID,
			Text:       st.pendingOutBuf.String(),
		})
	}
	st.pendingOutItemID = ""
	st.pendingOutBuf.Reset()
	st.lastOutFlush = time.Now()
}

type appCommandAction struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Query   string `json:"query"`
}

type appFileChange struct {
	Path string `json:"path"`
	Kind struct {
		Type     string `json:"type"`
		MovePath string `json:"move_path"`
	} `json:"kind"`
	Diff string `json:"diff"`
}

type appThreadItem struct {
	ID               string             `json:"id"`
	Type             string             `json:"type"`
	Text             string             `json:"text"`
	Summary          []string           `json:"summary"`
	Command          string             `json:"command"`
	CommandActions   []appCommandAction `json:"commandActions"`
	AggregatedOutput string             `json:"aggregatedOutput"`
	ExitCode         *int               `json:"exitCode"`
	DurationMs       int64              `json:"durationMs"`
	Changes          []appFileChange    `json:"changes"`
	Server           string             `json:"server"`
	Tool             string             `json:"tool"`
	Arguments        json.RawMessage    `json:"arguments"`
	Result           json.RawMessage    `json:"result"`
	Error            *struct {
		Message string `json:"message"`
	} `json:"error"`
	Query     string `json:"query"`
	Path      string `json:"path"`
	Prompt    string `json:"prompt"`
	Status    string `json:"status"`
	SavedPath string `json:"savedPath"`
}

type describedAppTool struct {
	action     string
	toolName   string
	detail     string
	command    string
	output     string
	exitCode   *int
	durationMs int64
	isError    bool
}

func describeAppToolItem(item appThreadItem, completed bool) describedAppTool {
	d := describedAppTool{
		durationMs: item.DurationMs,
		isError:    item.Status == "failed" || item.Status == "declined",
	}
	switch item.Type {
	case "commandExecution":
		unwrapped := core.StripShellWrapper(item.Command)
		d.command = unwrapped
		d.exitCode = item.ExitCode
		if completed && item.ExitCode != nil && *item.ExitCode != 0 {
			d.isError = true
		}
		if len(item.CommandActions) > 0 {
			action, toolName, detail := classifyCommandActions(item.CommandActions, unwrapped)
			d.action, d.toolName, d.detail = action, toolName, detail
		} else {
			d.action, d.toolName, d.detail, d.command = core.ClassifyShellCommand(item.Command)
		}
		if completed && item.AggregatedOutput != "" {
			if clean := strings.TrimSpace(core.StripANSI(item.AggregatedOutput)); clean != "" {
				d.output = core.TruncateUTF8(clean, appToolOutputCap)
			}
		}

	case "fileChange":
		d.action = "edit"
		d.toolName = "edit"
		if len(item.Changes) > 0 {
			paths := make([]string, 0, len(item.Changes))
			cmdLines := make([]string, 0, len(item.Changes))
			var diffBuf strings.Builder
			for _, ch := range item.Changes {
				p := strings.TrimSpace(ch.Path)
				if p != "" {
					paths = append(paths, p)
					verb := ch.Kind.Type
					if verb == "" {
						verb = "update"
					}
					if ch.Kind.MovePath != "" {
						cmdLines = append(cmdLines, fmt.Sprintf("%s %s -> %s", verb, p, ch.Kind.MovePath))
					} else {
						cmdLines = append(cmdLines, fmt.Sprintf("%s %s", verb, p))
					}
				}
				if completed && strings.TrimSpace(ch.Diff) != "" && diffBuf.Len() < appToolOutputCap {
					if diffBuf.Len() > 0 {
						diffBuf.WriteString("\n\n")
					}
					if len(item.Changes) > 1 && p != "" {
						diffBuf.WriteString("=== ")
						diffBuf.WriteString(core.ShortenPath(p))
						diffBuf.WriteString(" ===\n")
					}
					diffBuf.WriteString(strings.TrimSpace(ch.Diff))
				}
			}
			d.detail = core.ShortFileList(paths, 3)
			d.command = strings.Join(cmdLines, "\n")
			if diffBuf.Len() > 0 {
				d.output = core.TruncateUTF8(diffBuf.String(), appToolOutputCap)
			}
		}

	case "mcpToolCall":
		d.action = "mcp"
		if item.Server != "" && item.Tool != "" {
			d.toolName = item.Server + "/" + item.Tool
		} else {
			d.toolName = firstNonEmpty(item.Tool, item.Server, "mcp")
		}
		d.detail = core.SummarizeToolArgs(item.Arguments)
		if completed {
			if item.Error != nil && strings.TrimSpace(item.Error.Message) != "" {
				d.isError = true
				d.output = core.TruncateUTF8(strings.TrimSpace(item.Error.Message), appToolOutputCap)
			} else if out := extractMCPResultText(item.Result); out != "" {
				d.output = core.TruncateUTF8(out, appToolOutputCap)
			}
		}

	case "dynamicToolCall":
		d.action = "mcp"
		d.toolName = firstNonEmpty(item.Tool, "tool")
		d.detail = core.SummarizeToolArgs(item.Arguments)

	case "webSearch":
		d.action = "web"
		d.toolName = "web_search"
		d.detail = core.CompactOneLine(item.Query, 160)

	case "imageGeneration":
		d.action = "image"
		d.toolName = "image_generation"
		if item.SavedPath != "" {
			d.detail = core.ShortenPath(item.SavedPath)
			d.command = item.SavedPath
		}

	case "imageView":
		d.action = "read"
		d.toolName = "image_view"
		d.detail = core.ShortenPath(item.Path)
		d.command = item.Path

	case "collabAgentToolCall":
		d.action = "agent"
		d.toolName = firstNonEmpty(item.Tool, "subagent")
		d.detail = core.CompactOneLine(item.Prompt, 140)

	default:
		d.action = "run"
		d.toolName = firstNonEmpty(item.Tool, item.Type)
		d.detail = core.CompactOneLine(firstNonEmpty(item.Command, item.Query, item.Path), 160)
	}
	return d
}

func classifyCommandActions(actions []appCommandAction, unwrapped string) (action, toolName, detail string) {
	var searches []string
	var reads []string
	var lists []string
	for _, a := range actions {
		switch a.Type {
		case "search":
			q := strings.TrimSpace(a.Query)
			p := core.ShortenPath(a.Path)
			switch {
			case q != "" && p != "":
				searches = append(searches, q+" · "+p)
			case q != "":
				searches = append(searches, q)
			case p != "":
				searches = append(searches, p)
			}
		case "read":
			p := firstNonEmpty(a.Path, a.Name)
			if p != "" {
				reads = append(reads, p)
			}
		case "listFiles":
			p := strings.TrimSpace(a.Path)
			if p == "" {
				p = "."
			}
			lists = append(lists, p)
		default:
			// Any unknown/mutating sub-command treats the command as a general shell run.
			return "run", "shell", core.CompactOneLine(unwrapped, 160)
		}
	}
	if len(searches) > 0 {
		return "search", "search", core.CompactOneLine(strings.Join(dedupeStrings(searches), "; "), 160)
	}
	if len(reads) > 0 {
		return "read", "read", core.ShortFileList(reads, 3)
	}
	if len(lists) > 0 {
		return "list", "list", core.ShortFileList(lists, 2)
	}
	return "run", "shell", core.CompactOneLine(unwrapped, 160)
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func extractMCPResultText(raw json.RawMessage) string {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return ""
	}
	var obj struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(b, &obj) == nil && len(obj.Content) > 0 {
		var parts []string
		for _, c := range obj.Content {
			if t := strings.TrimSpace(c.Text); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	var str string
	if json.Unmarshal(b, &str) == nil {
		return strings.TrimSpace(str)
	}
	return ""
}

func handleAppServerNotification(
	method string,
	params json.RawMessage,
	sessID, targetTurnID string,
	emit core.EmitFunc,
	st *appStreamState,
) bool {
	// v2 routes item/error frames by params.threadId and params.turnId.
	// Older senders may omit those fields. Completion uses params.turn.id.
	if !strings.HasPrefix(method, "item/") && method != "error" && method != "turn/completed" {
		return false
	}
	var p struct {
		ThreadID  string         `json:"threadId"`
		TurnID    string         `json:"turnId"`
		ItemID    string         `json:"itemId"`
		Delta     string         `json:"delta"`
		Item      *appThreadItem `json:"item"`
		WillRetry bool           `json:"willRetry"`
		Error     *struct {
			Message string `json:"message"`
		} `json:"error"`
		Turn *struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"turn"`
	}
	if json.Unmarshal(params, &p) != nil || (p.ThreadID != "" && p.ThreadID != sessID) ||
		(p.TurnID != "" && targetTurnID != "" && p.TurnID != targetTurnID) {
		return false
	}
	switch method {
	case "turn/completed":
		if p.Turn == nil || (targetTurnID != "" && p.Turn.ID != targetTurnID) || p.Turn.Status == "inProgress" {
			return false
		}
	case "item/started", "item/completed":
		if p.Item == nil {
			return false
		}
	case "error":
		if p.Error == nil || p.Error.Message == "" {
			return false
		}
	}

	st.lastFrame, st.lastWarning = time.Now(), time.Time{}
	if strings.HasPrefix(method, "item/") {
		st.retryCount = 0
	}
	if method == "item/commandExecution/outputDelta" || method == "item/fileChange/outputDelta" {
		st.appendToolOutput(p.ItemID, p.Delta, sessID, emit)
		return false
	}
	st.flushPendingOutput(sessID, emit)

	switch method {
	case "item/agentMessage/delta":
		if p.Delta != "" {
			st.deltaBuf.WriteString(p.Delta)
			if emit != nil {
				emit(core.Event{Kind: core.EventDelta, SessionID: sessID, Role: "assistant", Text: p.Delta})
			}
		}

	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta", "item/plan/delta":
		if p.Delta != "" {
			if p.ItemID != "" {
				if method == "item/plan/delta" {
					st.sawPlanDelta[p.ItemID] = true
				} else {
					st.sawReasoningDelta[p.ItemID] = true
				}
			}
			if emit != nil {
				emit(core.Event{Kind: core.EventThinking, SessionID: sessID, Role: "assistant", Text: p.Delta})
			}
		}

	case "item/reasoning/summaryPartAdded":
		if emit != nil {
			emit(core.Event{Kind: core.EventThinking, SessionID: sessID, Role: "assistant", Text: "\n\n"})
		}

	case "item/started":
		if emit != nil {
			if p.Item.Type == "reasoning" || p.Item.Type == "plan" {
				emit(core.Event{Kind: core.EventThinking, SessionID: sessID, Role: "assistant"})
			} else if isAppToolItem(p.Item.Type) {
				desc := describeAppToolItem(*p.Item, false)
				emit(core.Event{
					Kind:       core.EventToolStart,
					SessionID:  sessID,
					ToolCallID: p.Item.ID,
					ToolName:   desc.toolName,
					ToolAction: desc.action,
					Text:       desc.detail,
					Command:    desc.command,
				})
			}
		}

	case "item/completed":
		switch p.Item.Type {
		case "agentMessage":
			if p.Item.Text != "" {
				st.lastMsg = p.Item.Text
				st.deltaBuf.Reset()
				if emit != nil {
					emit(core.Event{Kind: core.EventMessage, SessionID: sessID, Role: "assistant", Text: p.Item.Text})
				}
			}
		case "reasoning":
			if !st.sawReasoningDelta[p.Item.ID] && len(p.Item.Summary) > 0 && emit != nil {
				var parts []string
				for _, s := range p.Item.Summary {
					if t := strings.TrimSpace(s); t != "" {
						parts = append(parts, t)
					}
				}
				if joined := strings.Join(parts, "\n\n"); joined != "" {
					emit(core.Event{Kind: core.EventThinking, SessionID: sessID, Role: "assistant", Text: joined})
				}
			}
		case "plan":
			if !st.sawPlanDelta[p.Item.ID] && strings.TrimSpace(p.Item.Text) != "" && emit != nil {
				emit(core.Event{Kind: core.EventThinking, SessionID: sessID, Role: "assistant", Text: strings.TrimSpace(p.Item.Text)})
			}
		case "imageGeneration":
			if p.Item.SavedPath != "" {
				st.imgPaths = append(st.imgPaths, p.Item.SavedPath)
			}
			if emit != nil {
				desc := describeAppToolItem(*p.Item, true)
				emit(core.Event{
					Kind:       core.EventToolEnd,
					SessionID:  sessID,
					ToolCallID: p.Item.ID,
					ToolName:   desc.toolName,
					ToolAction: desc.action,
					Text:       desc.detail,
					Command:    desc.command,
					IsError:    desc.isError,
				})
			}
		default:
			if isAppToolItem(p.Item.Type) && emit != nil {
				desc := describeAppToolItem(*p.Item, true)
				streamed := st.takeStreamedOutput(p.Item.ID)
				if streamed != "" {
					if p.Item.Type == "fileChange" && desc.isError {
						if desc.output != "" {
							diagBudget := appToolOutputCap / 2
							diffBudget := appToolOutputCap - diagBudget - 2
							diag := keepUTF8Tail(streamed, diagBudget)
							diff := core.TruncateUTF8(desc.output, diffBudget)
							desc.output = diag + "\n\n" + diff
						} else {
							desc.output = keepUTF8Tail(streamed, appToolOutputCap)
						}
					} else if desc.output == "" {
						desc.output = streamed
					}
				}
				emit(core.Event{
					Kind:       core.EventToolEnd,
					SessionID:  sessID,
					ToolCallID: p.Item.ID,
					ToolName:   desc.toolName,
					ToolAction: desc.action,
					Text:       desc.detail,
					Command:    desc.command,
					Output:     desc.output,
					ExitCode:   desc.exitCode,
					DurationMs: desc.durationMs,
					IsError:    desc.isError,
				})
			}
		}

	case "error":
		if !p.WillRetry {
			st.streamErr = errors.New(p.Error.Message)
		} else {
			st.retryCount++
			if emit != nil {
				text := fmt.Sprintf("正在重试 · 第 %d 次 · %s", st.retryCount, core.CompactOneLine(p.Error.Message, 160))
				emit(core.Event{Kind: core.EventStatus, SessionID: sessID, Text: text})
			}
		}

	case "turn/completed":
		if p.Turn.Status != "" && p.Turn.Status != "completed" {
			if p.Turn.Error != nil && p.Turn.Error.Message != "" {
				st.streamErr = errors.New(p.Turn.Error.Message)
			} else if st.streamErr == nil {
				st.streamErr = fmt.Errorf("turn %s", p.Turn.Status)
			}
		}
		return true
	}
	return false
}

func isAppToolItem(t string) bool {
	switch t {
	case "commandExecution", "fileChange", "mcpToolCall", "webSearch", "imageGeneration", "imageView", "collabAgentToolCall", "dynamicToolCall":
		return true
	}
	return false
}

func snapshotGeneratedImages(home, sessionID string) map[string]bool {
	out := make(map[string]bool)
	if sessionID == "" {
		return out
	}
	dir := filepath.Join(home, "generated_images", sessionID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !e.IsDir() && isImageExt(e.Name()) {
			out[filepath.Join(dir, e.Name())] = true
		}
	}
	return out
}

func isImageExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return true
	}
	return false
}

// collectGeneratedImages discovers new images created during this turn and copies them into:
// 1. outputFile (if specified), else
// 2. outputDir (if specified), else
// 3. <cwd>/generated_images (when an explicit workspace cwd is provided), else
// 4. keeps original %CODEX_HOME%/generated_images/<sessionID> paths.
func collectGeneratedImages(home, sessionID string, before map[string]bool, itemPaths []string, outputFile, outputDir, cwd string) []string {
	seen := make(map[string]bool)
	var sources []string

	addSrc := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err == nil {
			p = abs
		}
		if seen[p] {
			return
		}
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			seen[p] = true
			sources = append(sources, p)
		}
	}

	for _, p := range itemPaths {
		addSrc(p)
	}
	if sessionID != "" {
		dir := filepath.Join(home, "generated_images", sessionID)
		if entries, err := os.ReadDir(dir); err == nil {
			type fileItem struct {
				path string
				mod  int64
			}
			var found []fileItem
			for _, e := range entries {
				if e.IsDir() || !isImageExt(e.Name()) {
					continue
				}
				full := filepath.Join(dir, e.Name())
				if before[full] {
					continue
				}
				var mod int64
				if info, err := e.Info(); err == nil {
					mod = info.ModTime().UnixNano()
				}
				found = append(found, fileItem{path: full, mod: mod})
			}
			sort.Slice(found, func(i, j int) bool { return found[i].mod < found[j].mod })
			for _, it := range found {
				addSrc(it.path)
			}
		}
	}

	if len(sources) == 0 {
		return nil
	}

	outputFile = strings.TrimSpace(outputFile)
	outputDir = strings.TrimSpace(outputDir)
	cwd = strings.TrimSpace(cwd)

	var dests []string
	switch {
	case outputFile != "":
		ext := filepath.Ext(outputFile)
		base := strings.TrimSuffix(outputFile, ext)
		for i, src := range sources {
			dst := outputFile
			if i > 0 {
				dst = fmt.Sprintf("%s-%d%s", base, i+1, ext)
			}
			if copyFile(src, dst) == nil {
				dests = append(dests, dst)
			} else {
				dests = append(dests, src)
			}
		}
	case outputDir != "":
		for _, src := range sources {
			dst := filepath.Join(outputDir, filepath.Base(src))
			if copyFile(src, dst) == nil {
				dests = append(dests, dst)
			} else {
				dests = append(dests, src)
			}
		}
	case cwd != "":
		targetDir := filepath.Join(cwd, "generated_images")
		for _, src := range sources {
			dst := filepath.Join(targetDir, filepath.Base(src))
			if copyFile(src, dst) == nil {
				dests = append(dests, dst)
			} else {
				dests = append(dests, src)
			}
		}
	default:
		dests = sources
	}
	return dests
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		return err
	}
	if dstInfo, err := os.Stat(dst); err == nil && os.SameFile(srcInfo, dstInfo) {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
