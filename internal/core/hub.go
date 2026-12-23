package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Hub orchestrates pluggable adapters, concurrent sessions per agent,
// task execution goroutines, and hot-session updates from local IPC.
type Hub struct {
	Registry *Registry
	Store    *Store

	mu          sync.Mutex
	cancelTasks map[string]context.CancelFunc
	hotBridge   HotBridge
	closed      bool
	tasks       sync.WaitGroup
}

func NewHub(reg *Registry, store *Store) *Hub {
	return &Hub{
		Registry:    reg,
		Store:       store,
		cancelTasks: make(map[string]context.CancelFunc),
	}
}

func (h *Hub) SetHotBridge(b HotBridge) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hotBridge = b
}

func (h *Hub) HotBridge() HotBridge {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hotBridge
}

func newTaskID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "tsk_" + hex.EncodeToString(b[:])
}

// DispatchAsync starts an agent turn in the background and returns immediately.
func (h *Hub) DispatchAsync(req DispatchRequest) (*TaskRecord, error) {
	normalizeRequestPaths(&req)
	ad, err := h.Registry.Get(req.Agent)
	if err != nil {
		return nil, err
	}
	if req.TaskID == "" {
		req.TaskID = newTaskID()
	}
	policy := h.Store.Policy()
	req.IdleTimeoutSec = policy.IdleTimeoutSec
	if req.MemoryLimitMB == 0 {
		req.MemoryLimitMB = policy.HardLimitMB
	}

	now := time.Now().UTC()
	runCtx, cancel := context.WithCancel(context.Background())

	// Atomically match & claim any eligible idle session under h.mu so concurrent
	// dispatches never race onto the same idle session.
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		cancel()
		return nil, fmt.Errorf("hub is closed")
	}

	var matchedTitle string
	if req.SessionID != "" {
		req.ReusedSession = true
	} else if !req.NewSession && !req.Worktree && (!req.AttachHot || strings.TrimSpace(req.Alias) != "") {
		if existing, autoReused, ok := h.Store.MatchReusableSession(req, now); ok {
			req.SessionID = existing.SessionID
			req.Resume = true
			req.ReusedSession = true
			req.AutoReused = autoReused
			matchedTitle = existing.Title
			if existing.Mode == ModeHot {
				req.AttachHot = true
			}
			if req.Alias == "" && existing.Alias != "" {
				req.Alias = existing.Alias
			}
		}
	}
	if req.AttachHot && req.SessionID == "" {
		h.mu.Unlock()
		cancel()
		return nil, fmt.Errorf("attach_hot requires session_id or a matching hot session alias")
	}

	isNewPluginSession := req.SessionID == "" && !req.Resume && !req.AttachHot
	tempSessID := req.SessionID
	if tempSessID == "" {
		tempSessID = "pending-" + req.TaskID
	}
	sessKey := MakeSessionKey(req.Agent, tempSessID)
	if req.NewSession && req.Alias != "" {
		h.Store.ClearAlias(req.Agent, req.Alias, req.Cwd, sessKey)
	}
	if isNewPluginSession {
		h.Store.MarkOwned(sessKey)
	}
	mode := ModeManaged
	if req.AttachHot && req.SessionID != "" {
		mode = ModeHot
	} else if hb := h.hotBridge; hb != nil && req.SessionID != "" && hb.HasHotSession(req.Agent, req.SessionID) {
		mode = ModeHot
	}

	if matchedTitle == "" && req.ReusedSession {
		if prev, ok := h.Store.GetSession(sessKey); ok && prev.Title != "" {
			matchedTitle = prev.Title
		}
	}

	task := &TaskRecord{
		ID:            req.TaskID,
		DispatchedBy:  req.DispatchedBy,
		Agent:         req.Agent,
		SessionKey:    sessKey,
		SessionID:     tempSessID,
		Alias:         req.Alias,
		Mode:          mode,
		Prompt:        req.Prompt,
		Model:         req.Model,
		Reasoning:     req.ReasoningEffort,
		Sandbox:       req.Sandbox,
		Cwd:           req.Cwd,
		Status:        TaskRunning,
		IsImage:       isImageDispatchRequest(req),
		ReusedSession: req.ReusedSession,
		AutoReused:    req.AutoReused,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	h.tasks.Add(1)
	h.cancelTasks[task.ID] = cancel
	task.LastActivity = "已启动"
	if req.ReusedSession {
		task.LastActivity = "续接对话…"
	}
	task.LastEventAt = now
	h.Store.PutTask(task)

	title := matchedTitle
	if title == "" {
		title = trimTitle(req.Prompt)
	}
	startedAt := now
	h.Store.UpsertSession(SessionInfo{
		Key:           sessKey,
		Agent:         req.Agent,
		SessionID:     tempSessID,
		Alias:         req.Alias,
		Title:         title,
		Mode:          mode,
		Status:        TaskRunning,
		Cwd:           req.Cwd,
		Model:         req.Model,
		Thinking:      req.ReasoningEffort,
		Sandbox:       req.Sandbox,
		ActiveTask:    task.ID,
		LastActivity:  task.LastActivity,
		LastEventAt:   now,
		StartedAt:     &startedAt,
		MemoryLimitMB: req.MemoryLimitMB,
		UpdatedAt:     now,
	})
	h.mu.Unlock()

	h.Store.AppendEvent(Event{
		Kind:       EventTaskStarted,
		Agent:      req.Agent,
		SessionKey: sessKey,
		SessionID:  tempSessID,
		TaskID:     task.ID,
		Role:       "user",
		Text:       req.Prompt,
	})

	go h.runTask(runCtx, cancel, ad, req, *task)
	return task, nil
}

func (h *Hub) runTask(ctx context.Context, cancel context.CancelFunc, ad Adapter, req DispatchRequest, task TaskRecord) {
	defer h.tasks.Done()
	defer cancel()
	defer func() {
		h.mu.Lock()
		delete(h.cancelTasks, task.ID)
		h.mu.Unlock()
	}()

	currentKey := task.SessionKey
	currentSessID := task.SessionID
	var textBuf strings.Builder
	var genImages []string
	seenImages := make(map[string]bool)

	migrate := func(id string, fallbackNew bool) bool {
		if id == "" || id == currentSessID {
			return false
		}
		oldKey := currentKey
		currentSessID, currentKey = id, MakeSessionKey(req.Agent, id)
		if !strings.Contains(string(oldKey), ":pending-") && fallbackNew {
			task.ReusedSession = false
			task.AutoReused = false
			h.Store.RebindFallbackTask(oldKey, currentKey, task.ID)
		} else {
			h.Store.MigrateSession(oldKey, currentKey)
		}
		task.SessionID, task.SessionKey = currentSessID, currentKey
		return true
	}

	emit := func(ev Event) {
		ev.Agent = req.Agent
		ev.TaskID = task.ID
		fallbackNew, _ := ev.Meta["fallbackNew"].(bool)
		if migrate(ev.SessionID, fallbackNew) {
			src := ""
			if req.Agent == AgentCodex && !req.Worktree {
				src = "vscode"
			}
			h.Store.UpsertSession(SessionInfo{
				Key:        currentKey,
				Agent:      req.Agent,
				SessionID:  currentSessID,
				Title:      trimTitle(req.Prompt),
				Mode:       task.Mode,
				Status:     TaskRunning,
				Cwd:        req.Cwd,
				Source:     src,
				Model:      req.Model,
				Thinking:   req.ReasoningEffort,
				Sandbox:    req.Sandbox,
				ActiveTask: task.ID,
				StartedAt:  &task.CreatedAt,
			})
		}
		for _, img := range ev.Images {
			if img != "" && !seenImages[img] {
				seenImages[img] = true
				genImages = append(genImages, img)
			}
		}
		if ev.Kind == EventSessionUpdate && ev.Text == "" && len(ev.Images) > 0 {
			return
		}
		ev.SessionID = currentSessID
		ev.SessionKey = currentKey
		var activity string
		switch ev.Kind {
		case EventStatus:
			activity = ev.Text
		case EventToolStart:
			activity = formatToolActivity(ev.ToolAction, ev.ToolName, false)
		case EventToolOutput:
			activity = "正在接收工具输出…"
		case EventToolEnd:
			activity = formatToolActivity(ev.ToolAction, ev.ToolName, true)
		case EventThinking:
			activity = "深度思考中…"
		case EventDelta:
			textBuf.WriteString(ev.Text)
			activity = "正在生成回复…"
		case EventMessage:
			if ev.Role == "assistant" && ev.Text != "" {
				textBuf.Reset()
				textBuf.WriteString(ev.Text)
				activity = "已输出阶段回复"
			}
		}
		h.Store.appendEvent(ev, activity)
	}

	finalSessID, finalText, err := ad.Dispatch(ctx, req, emit)
	var mode SessionMode
	if migrate(finalSessID, false) {
		mode = task.Mode
	}
	if finalText == "" {
		finalText = textBuf.String()
	}

	now := time.Now().UTC()
	task.UpdatedAt = now
	task.FinishedAt = &now
	task.GeneratedImages = genImages
	if len(genImages) > 0 {
		task.IsImage = true
	}

	switch {
	case err != nil && (ctx.Err() == context.Canceled || errors.Is(err, context.Canceled)):
		task.Status = TaskAborted
		task.Error = "aborted"
		task.Result = finalText
	case err != nil:
		task.Status = TaskFailed
		task.Error = err.Error()
		task.Result = finalText
	default:
		task.Status = TaskCompleted
		task.Result = finalText
	}

	doneLabel := "已完成"
	if task.Status == TaskFailed {
		doneLabel = "执行失败"
	} else if task.Status == TaskAborted {
		doneLabel = "已中止"
	}
	task.LastActivity, task.LastEventAt = doneLabel, now
	h.Store.PutTask(&task)
	h.Store.UpsertSession(SessionInfo{
		Key:          currentKey,
		LastEventAt:  now,
		Agent:        req.Agent,
		SessionID:    currentSessID,
		Mode:         mode,
		Status:       task.Status,
		Cwd:          req.Cwd,
		Model:        req.Model,
		Thinking:     req.ReasoningEffort,
		Sandbox:      req.Sandbox,
		ActiveTask:   "",
		LastActivity: doneLabel,
		UpdatedAt:    now,
	})

	evKind := EventTaskDone
	evText := task.Result
	isErr := false
	if task.Status == TaskFailed || task.Status == TaskAborted {
		evKind = EventTaskError
		if task.Error != "" {
			evText = task.Error
		}
		isErr = true
	}
	h.Store.AppendEvent(Event{
		Kind:       evKind,
		Agent:      req.Agent,
		SessionKey: currentKey,
		SessionID:  currentSessID,
		TaskID:     task.ID,
		Role:       "assistant",
		Text:       evText,
		Images:     genImages,
		IsError:    isErr,
	})
}

// Close stops dispatching and waits for final task updates to reach the store.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	for _, cancel := range h.cancelTasks {
		cancel()
	}
	h.mu.Unlock()
	h.tasks.Wait()
}

func (h *Hub) AbortTask(taskID string) error {
	h.mu.Lock()
	cancel, ok := h.cancelTasks[taskID]
	h.mu.Unlock()
	if !ok {
		if task, exists := h.Store.GetTask(taskID); exists && isTerminal(task.Status) {
			// Task already finished; never send a session-wide abort that would interrupt
			// a newer turn reusing the same session.
			return nil
		}
		return fmt.Errorf("task not found or not running: %s", taskID)
	}
	cancel()
	if task, exists := h.Store.GetTask(taskID); exists {
		if sess, sOk := h.Store.GetSession(task.SessionKey); sOk && sess.ActiveTask != "" && sess.ActiveTask != taskID {
			return nil
		}
		if ad, err := h.Registry.Get(task.Agent); err == nil {
			ctx, cancelCtrl := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancelCtrl()
			_ = ad.Control(ctx, task.SessionID, ControlAction{Action: "abort"})
		}
	}
	return nil
}

func (h *Hub) AbortAll() int {
	h.mu.Lock()
	ids := make([]string, 0, len(h.cancelTasks))
	for id := range h.cancelTasks {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	for _, id := range ids {
		_ = h.AbortTask(id)
	}
	return len(ids)
}

// AttachLiveMetrics enriches a session slice with live per-session process-tree memory & proc counts.
func (h *Hub) AttachLiveMetrics(sessions []SessionInfo) []SessionInfo {
	if len(sessions) == 0 {
		return sessions
	}
	byKey := make(map[SessionKey]SessionMetrics)
	for _, ad := range h.Registry.All() {
		mp, ok := ad.(MetricsProvider)
		if !ok {
			continue
		}
		for sid, m := range mp.SessionMetrics() {
			byKey[MakeSessionKey(ad.Kind(), sid)] = m
		}
	}
	for i := range sessions {
		if m, ok := byKey[sessions[i].Key]; ok {
			sessions[i].MemoryMB = m.MemoryMB
			sessions[i].PeakMemoryMB = m.PeakMemoryMB
			sessions[i].MemoryLimitMB = m.LimitMB
			sessions[i].ActiveProcs = m.ActiveProcs
		}
	}
	return sessions
}

func (h *Hub) ControlSession(ctx context.Context, agent AgentKind, sessionID string, act ControlAction) error {
	ad, err := h.Registry.Get(agent)
	if err != nil {
		return err
	}
	canceledAny := false
	if act.Action == "abort" && sessionID != "" {
		key := MakeSessionKey(agent, sessionID)
		for _, t := range h.Store.ListTasks(0) {
			if t.SessionKey == key && !isTerminal(t.Status) {
				h.mu.Lock()
				cancel := h.cancelTasks[t.ID]
				h.mu.Unlock()
				if cancel != nil {
					cancel()
					canceledAny = true
				}
			}
		}
	}
	if err := ad.Control(ctx, sessionID, act); err != nil {
		if act.Action == "abort" && canceledAny {
			return nil
		}
		return err
	}
	if act.Action == "set_model" {
		h.Store.UpsertSession(SessionInfo{
			Key:       MakeSessionKey(agent, sessionID),
			Agent:     agent,
			SessionID: sessionID,
			Model:     act.Model,
			Thinking:  act.Reasoning,
		})
	}
	return nil
}

// DeleteSession permanently deletes a conversation that was launched by this plugin.
// Native sessions created outside the plugin (e.g. Codex Desktop or terminal Pi/OMP) are strictly rejected.
func (h *Hub) DeleteSession(ctx context.Context, agent AgentKind, sessionID string) error {
	if agent == "" || sessionID == "" {
		return fmt.Errorf("agent and sessionId are required")
	}
	key := MakeSessionKey(agent, sessionID)
	if !h.Store.IsPluginOwned(key) {
		return fmt.Errorf("只能删除由 Agent Bridge 插件拉起的对话 (%s)", key)
	}

	sess, _ := h.Store.GetSession(key)
	if sess.ActiveTask != "" {
		_ = h.AbortTask(sess.ActiveTask)
	}
	for _, t := range h.Store.ListTasks(0) {
		if t.SessionKey == key && !isTerminal(t.Status) {
			_ = h.AbortTask(t.ID)
		}
	}

	if ad, err := h.Registry.Get(agent); err == nil {
		if del, ok := ad.(SessionDeleter); ok {
			if err := del.DeleteSession(ctx, sessionID, sess.SessionFile); err != nil {
				return err
			}
		}
	}
	h.Store.DeleteSession(key)
	return nil
}

func (h *Hub) DeleteSessions(ctx context.Context, keys []SessionKey) ([]SessionKey, map[SessionKey]string) {
	var deleted []SessionKey
	var failed map[SessionKey]string
	for _, k := range keys {
		agentStr, sid, ok := strings.Cut(string(k), ":")
		if !ok || agentStr == "" || sid == "" {
			if failed == nil {
				failed = make(map[SessionKey]string)
			}
			failed[k] = "invalid session key"
			continue
		}
		if err := h.DeleteSession(ctx, AgentKind(agentStr), sid); err != nil {
			if failed == nil {
				failed = make(map[SessionKey]string)
			}
			failed[k] = err.Error()
			continue
		}
		deleted = append(deleted, k)
	}
	return deleted, failed
}

// RefreshSessions merges live managed/hot sessions with discovered history from adapters.
func (h *Hub) RefreshSessions(ctx context.Context, agent AgentKind, limit int) []SessionInfo {
	if limit <= 0 {
		limit = 30
	}
	targets := h.Registry.All()
	if agent != "" {
		if ad, err := h.Registry.Get(agent); err == nil {
			targets = []Adapter{ad}
		} else {
			targets = nil
		}
	}

	var wg sync.WaitGroup
	for _, ad := range targets {
		ad := ad
		wg.Add(1)
		go func() {
			defer wg.Done()
			list, err := ad.DiscoverSessions(ctx, limit)
			if err != nil {
				return
			}
			for _, s := range list {
				h.Store.upsertSession(s, true)
			}
		}()
	}
	wg.Wait()

	if hb := h.HotBridge(); hb != nil {
		for _, hs := range hb.ListHotSessions(agent) {
			hs.Mode = ModeHot
			h.Store.UpsertSession(hs)
		}
	}
	return h.Store.ListSessions(agent)
}

func (h *Hub) LoadHistory(ctx context.Context, agent AgentKind, sessionID string, limit int) ([]HistoryMessage, error) {
	ad, err := h.Registry.Get(agent)
	if err != nil {
		return nil, err
	}
	loader, ok := ad.(HistoryLoader)
	if !ok {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 80
	}
	return loader.LoadHistory(ctx, sessionID, limit, h.Store.RenderMaxBytes())
}

func (h *Hub) ListModels(ctx context.Context, agent AgentKind, refresh bool) map[AgentKind][]ModelInfo {
	out := make(map[AgentKind][]ModelInfo)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, ad := range h.Registry.All() {
		if agent != "" && ad.Kind() != agent {
			continue
		}
		ad := ad
		wg.Add(1)
		go func() {
			defer wg.Done()
			models, err := ad.ListModels(ctx, refresh)
			if err != nil {
				return
			}
			mu.Lock()
			out[ad.Kind()] = models
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

func normalizeRequestPaths(req *DispatchRequest) {
	req.Cwd = expandUserPath(req.Cwd)
	req.OutputDir = expandUserPath(req.OutputDir)
	req.OutputFile = expandUserPath(req.OutputFile)
	for i := range req.Images {
		req.Images[i] = expandUserPath(req.Images[i])
	}
	for i := range req.AddDirs {
		req.AddDirs[i] = expandUserPath(req.AddDirs[i])
	}
}

func expandUserPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p[0] != '~' {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if p[1] == '/' || p[1] == '\\' {
		return filepath.Join(home, filepath.FromSlash(p[2:]))
	}
	return p
}

func formatToolActivity(action, toolName string, done bool) string {
	var verb, doneVerb string
	switch action {
	case "read":
		verb, doneVerb = "正在读取文件…", "已读取文件"
	case "search":
		verb, doneVerb = "正在搜索代码…", "已完成搜索"
	case "list":
		verb, doneVerb = "正在浏览目录…", "已浏览目录"
	case "edit":
		verb, doneVerb = "正在修改文件…", "已修改文件"
	case "run":
		verb, doneVerb = "正在执行命令…", "命令已完成"
	case "web":
		verb, doneVerb = "正在联网搜索…", "已完成联网搜索"
	case "image":
		verb, doneVerb = "正在生成图片…", "图片已生成"
	case "agent":
		verb, doneVerb = "子代理执行中…", "子代理已完成"
	default:
		if toolName == "" {
			toolName = "工具"
		}
		if done {
			return "工具完成: " + toolName
		}
		return "执行工具: " + toolName
	}
	if done {
		return doneVerb
	}
	return verb
}

func trimTitle(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	r := []rune(s)
	if len(r) > 48 {
		return string(r[:48]) + "…"
	}
	return s
}
