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

	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/antigravity/agent-bridge/internal/envpath"
	"github.com/antigravity/agent-bridge/internal/proclimit"
)

const bridgeClientVersion = "0.3.8"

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
func (a *Adapter) dispatchManagedAppServer(ctx context.Context, bin string, req core.DispatchRequest, emit core.EmitFunc) (string, string, error) {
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
	trackKey := req.SessionID
	if trackKey == "" {
		trackKey = req.TaskID
	}
	a.track(trackKey, cancel)
	defer a.untrack(trackKey, cancel)

	cmd := exec.CommandContext(runCtx, bin, "app-server")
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
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return req.SessionID, "", err
	}
	guard, _ := proclimit.NewGuard(req.MemoryLimitMB)
	if guard != nil && cmd.Process != nil {
		_ = guard.Attach(cmd.Process.Pid)
		a.trackGuard(trackKey, guard)
		defer func() {
			a.untrackGuard(trackKey)
			_ = guard.Close()
		}()
	}

	rekey := func(newID string) {
		if newID == "" || newID == trackKey {
			return
		}
		a.untrack(trackKey, cancel)
		a.untrackGuard(trackKey)
		trackKey = newID
		a.track(trackKey, cancel)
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

	callRPC := func(method string, params any) (json.RawMessage, error) {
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
		wasCanceled := runCtx.Err()
		cancel()
		_ = stdin.Close()
		_ = cmd.Wait()
		if wasCanceled != nil {
			return sid, "", wasCanceled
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
				if _, unarchErr := callRPC("thread/unarchive", map[string]any{"threadId": sessID}); unarchErr == nil {
					_, err = callRPC("thread/resume", resumeParams)
				}
			}
			if err != nil {
				return failEarly(sessID, err)
			}
		}
	} else {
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
			emit(core.Event{Kind: core.EventSessionUpdate, SessionID: sessID})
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
	_ = json.Unmarshal(turnRaw, &turnResp)
	targetTurnID := turnResp.Turn.ID

	// 4. Stream notifications until turn/completed
	var lastMsg string
	var deltaBuf strings.Builder
	var streamErr error
	var itemImgPaths []string
	turnCompleted := false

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
		done := handleAppServerNotification(msg.Method, msg.Params, sessID, targetTurnID, emit, &deltaBuf, &lastMsg, &itemImgPaths, &streamErr)
		if done {
			turnCompleted = true
			break
		}
	}

	_ = stdin.Close()
	waitErr := cmd.Wait()

	if lastMsg == "" && deltaBuf.Len() > 0 {
		lastMsg = deltaBuf.String()
	}

	// 5. Collect generated images and copy into requested target or workspace/generated_images
	if collected := collectGeneratedImages(home, sessID, beforeImgs, itemImgPaths, req.OutputFile, req.OutputDir, req.Cwd); len(collected) > 0 && emit != nil {
		emit(core.Event{Kind: core.EventSessionUpdate, SessionID: sessID, Images: collected})
	}

	if runCtx.Err() != nil {
		return sessID, lastMsg, runCtx.Err()
	}
	if streamErr != nil {
		return sessID, lastMsg, streamErr
	}
	if waitErr != nil && (!turnCompleted || lastMsg == "") {
		errTxt := strings.TrimSpace(stderr.String())
		if errTxt == "" {
			errTxt = waitErr.Error()
		}
		return sessID, lastMsg, errors.New(errTxt)
	}
	if !turnCompleted && lastMsg == "" {
		return sessID, lastMsg, errors.New("codex app-server exited before turn completed")
	}
	return sessID, lastMsg, nil
}

func handleAppServerNotification(
	method string,
	params json.RawMessage,
	sessID, targetTurnID string,
	emit core.EmitFunc,
	deltaBuf *strings.Builder,
	lastMsg *string,
	imgPaths *[]string,
	streamErr *error,
) bool {
	switch method {
	case "item/agentMessage/delta":
		var p struct {
			Delta string `json:"delta"`
		}
		if json.Unmarshal(params, &p) == nil && p.Delta != "" {
			deltaBuf.WriteString(p.Delta)
			if emit != nil {
				emit(core.Event{Kind: core.EventDelta, SessionID: sessID, Role: "assistant", Text: p.Delta})
			}
		}

	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var p struct {
			Delta string `json:"delta"`
		}
		if json.Unmarshal(params, &p) == nil && p.Delta != "" && emit != nil {
			emit(core.Event{Kind: core.EventThinking, SessionID: sessID, Role: "assistant", Text: p.Delta})
		}

	case "item/reasoning/summaryPartAdded":
		if emit != nil {
			emit(core.Event{Kind: core.EventThinking, SessionID: sessID, Role: "assistant", Text: "\n\n"})
		}

	case "item/started":
		var p struct {
			Item struct {
				ID      string `json:"id"`
				Type    string `json:"type"`
				Command string `json:"command"`
				Tool    string `json:"tool"`
				Query   string `json:"query"`
			} `json:"item"`
		}
		if json.Unmarshal(params, &p) == nil && emit != nil {
			if p.Item.Type == "reasoning" {
				emit(core.Event{Kind: core.EventThinking, SessionID: sessID, Role: "assistant"})
			} else if isAppToolItem(p.Item.Type) {
				emit(core.Event{
					Kind:       core.EventToolStart,
					SessionID:  sessID,
					ToolCallID: p.Item.ID,
					ToolName:   firstNonEmpty(p.Item.Tool, p.Item.Type),
					Text:       firstNonEmpty(p.Item.Command, p.Item.Query),
				})
			}
		}

	case "item/completed":
		var p struct {
			Item struct {
				ID        string `json:"id"`
				Type      string `json:"type"`
				Text      string `json:"text"`
				Tool      string `json:"tool"`
				Command   string `json:"command"`
				Status    string `json:"status"`
				SavedPath string `json:"savedPath"`
			} `json:"item"`
		}
		if json.Unmarshal(params, &p) != nil {
			return false
		}
		switch p.Item.Type {
		case "agentMessage":
			if p.Item.Text != "" {
				*lastMsg = p.Item.Text
				deltaBuf.Reset()
				if emit != nil {
					emit(core.Event{Kind: core.EventMessage, SessionID: sessID, Role: "assistant", Text: p.Item.Text})
				}
			}
		case "imageGeneration":
			if p.Item.SavedPath != "" {
				*imgPaths = append(*imgPaths, p.Item.SavedPath)
			}
			if emit != nil {
				emit(core.Event{
					Kind:       core.EventToolEnd,
					SessionID:  sessID,
					ToolCallID: p.Item.ID,
					ToolName:   "image_generation",
					IsError:    p.Item.Status == "failed",
				})
			}
		default:
			if isAppToolItem(p.Item.Type) && emit != nil {
				emit(core.Event{
					Kind:       core.EventToolEnd,
					SessionID:  sessID,
					ToolCallID: p.Item.ID,
					ToolName:   firstNonEmpty(p.Item.Tool, p.Item.Type),
					IsError:    p.Item.Status == "failed",
				})
			}
		}

	case "error":
		var p struct {
			WillRetry bool `json:"willRetry"`
			Error     *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(params, &p) == nil && !p.WillRetry && p.Error != nil && p.Error.Message != "" {
			*streamErr = errors.New(p.Error.Message)
		}

	case "turn/completed":
		var p struct {
			Turn struct {
				ID     string `json:"id"`
				Status string `json:"status"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
			} `json:"turn"`
		}
		if json.Unmarshal(params, &p) == nil {
			if targetTurnID != "" && p.Turn.ID != "" && p.Turn.ID != targetTurnID {
				return false
			}
			if p.Turn.Status == "failed" || p.Turn.Status == "interrupted" {
				if p.Turn.Error != nil && p.Turn.Error.Message != "" {
					*streamErr = errors.New(p.Turn.Error.Message)
				} else if *streamErr == nil {
					*streamErr = fmt.Errorf("turn %s", p.Turn.Status)
				}
			}
		}
		return true
	}
	return false
}

func isAppToolItem(t string) bool {
	switch t {
	case "commandExecution", "fileChange", "mcpToolCall", "webSearch", "imageGeneration", "collabAgentToolCall", "dynamicToolCall":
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
