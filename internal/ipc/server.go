package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"

	"github.com/antigravity/agent-bridge/internal/core"
)

type Server struct {
	store *core.Store

	mu       sync.RWMutex
	listener net.Listener
	closed   bool
	peers    map[*peer]struct{}
	hot      map[core.SessionKey]*peer
	wg       sync.WaitGroup
}

type peer struct {
	conn   net.Conn
	ctx    context.Context
	cancel context.CancelFunc
	write  sync.Mutex

	// The server lock protects registration and the current task.
	key  core.SessionKey
	task *hotTask
}

type hotTask struct {
	id      string
	stopped chan struct{}
	updates chan hotUpdate
}

type hotUpdate struct {
	event core.Event
	done  *HotDone
}

var _ core.HotBridge = (*Server)(nil)

func NewServer(store *core.Store) *Server {
	return &Server{
		store: store,
		peers: make(map[*peer]struct{}),
		hot:   make(map[core.SessionKey]*peer),
	}
}

// Start listens in the background. An empty endpoint uses DefaultEndpoint.
func (s *Server) Start(endpoint string) error {
	if endpoint == "" {
		endpoint = DefaultEndpoint()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return net.ErrClosed
	}
	if s.listener != nil {
		return errors.New("IPC server already started")
	}
	ln, err := listenPipe(endpoint)
	if err != nil {
		return err
	}
	s.listener = ln
	s.wg.Add(1)
	go s.serve(ln)
	return nil
}

func (s *Server) Close() error {
	s.mu.Lock()
	var err error
	if !s.closed {
		s.closed = true
		if s.listener != nil {
			err = s.listener.Close()
		}
		for p := range s.peers {
			p.close()
		}
	}
	s.mu.Unlock()
	s.wg.Wait()
	return err
}

func (s *Server) serve(ln net.Listener) {
	defer s.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		p := &peer{conn: conn, ctx: ctx, cancel: cancel}
		s.peers[p] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go s.handle(p)
	}
}

func (p *peer) close() {
	p.cancel()
	_ = p.conn.Close()
}

func (s *Server) handle(p *peer) {
	defer s.wg.Done()
	defer func() {
		p.close()
		s.mu.Lock()
		s.unregister(p)
		delete(s.peers, p)
		s.mu.Unlock()
	}()
	scan := bufio.NewScanner(p.conn)
	scan.Buffer(make([]byte, 4096), 4<<20)
	if !scan.Scan() {
		return
	}
	switch frameType(scan.Bytes()) {
	case "task_status":
		var req TaskStatusRequest
		resp := TaskStatusResponse{Type: "task_status_result"}
		if err := json.Unmarshal(scan.Bytes(), &req); err != nil {
			resp.Error = err.Error()
		} else if len(req.TaskIDs) == 0 {
			resp.Error = "task_status requires task IDs"
		} else {
			resp.Tasks = s.store.SnapshotTasks(req.TaskIDs)
		}
		_ = p.send(p.ctx, resp)
	case "wait":
		s.handleWait(p, scan)
	case "hot_register":
		s.handleHot(p, scan)
	}
}

func frameType(line []byte) string {
	var frame struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(line, &frame)
	return frame.Type
}

func (s *Server) handleWait(p *peer, scan *bufio.Scanner) {
	var req WaitRequest
	resp := WaitResponse{Type: "wait_result"}
	if err := json.Unmarshal(scan.Bytes(), &req); err != nil {
		resp.Error = err.Error()
	} else if len(req.TaskIDs) == 0 || (req.Mode != "" && req.Mode != "all" && req.Mode != "any") {
		resp.Error = "wait requires task IDs and mode all or any"
	} else {
		go func() {
			// The client sends exactly one line. EOF cancels the store wait.
			scan.Scan()
			p.cancel()
		}()
		ctx := p.ctx
		if req.TimeoutMs > 0 {
			ms := min(req.TimeoutMs, int64((1<<63-1)/time.Millisecond))
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
			defer cancel()
		} else if req.TimeoutSec > 0 {
			secs := min(int64(req.TimeoutSec), int64((1<<63-1)/time.Second))
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(secs)*time.Second)
			defer cancel()
		}
		resp.Tasks = s.store.WaitTasks(ctx, req.TaskIDs, req.Mode)
		resp.TimedOut = ctx.Err() == context.DeadlineExceeded
	}
	_ = p.send(p.ctx, resp)
}

// unregister is called under the server lock by the connection's reader.
func (s *Server) unregister(p *peer) {
	if p.task != nil {
		close(p.task.updates)
		p.task = nil
	}
	if s.hot[p.key] == p {
		delete(s.hot, p.key)
		if info, ok := s.store.GetSession(p.key); ok && info.Mode == core.ModeHot {
			info.Mode = core.ModeHistory
			s.store.UpsertSession(info)
		}
	}
	p.key = ""
}

func (s *Server) register(p *peer, reg HotRegister) {
	key := core.MakeSessionKey(reg.Agent, reg.SessionID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if p.key != key {
		s.unregister(p)
	}
	old := s.hot[key]
	s.hot[key] = p
	p.key = key
	if old != nil && old != p {
		old.close()
	}
	info := core.SessionInfo{
		Key: key, Agent: reg.Agent, SessionID: reg.SessionID, Mode: core.ModeHot,
		SessionFile: reg.SessionFile, Title: reg.Title, Cwd: reg.Cwd,
		Model: reg.Model, Thinking: reg.Thinking,
	}
	if existing, ok := s.store.GetSession(key); ok {
		info.Status, info.ActiveTask = existing.Status, existing.ActiveTask
	}
	s.store.UpsertSession(info)
}

func (s *Server) handleHot(p *peer, scan *bufio.Scanner) {
	for {
		line := scan.Bytes()
		switch frameType(line) {
		case "hot_register":
			var reg HotRegister
			if json.Unmarshal(line, &reg) == nil && reg.Agent != "" && reg.SessionID != "" {
				s.register(p, reg)
			}
		case "hot_event":
			var ev HotEvent
			if json.Unmarshal(line, &ev) == nil {
				s.deliver(p, ev.Agent, ev.SessionID, ev.TaskID, hotUpdate{event: core.Event{
					Kind: ev.Kind, Role: ev.Role, Text: ev.Text, ToolName: ev.ToolName,
					ToolCallID: ev.ToolCallID, IsError: ev.IsError,
				}})
			}
		case "hot_done":
			var done HotDone
			if json.Unmarshal(line, &done) == nil {
				s.deliver(p, done.Agent, done.SessionID, done.TaskID, hotUpdate{done: &done})
			}
		}
		if !scan.Scan() {
			return
		}
	}
}

func (s *Server) deliver(p *peer, agent core.AgentKind, sessionID, taskID string, update hotUpdate) {
	s.mu.RLock()
	key, task := p.key, p.task
	s.mu.RUnlock()
	if task == nil || task.id != taskID || core.MakeSessionKey(agent, sessionID) != key {
		return
	}
	select {
	case task.updates <- update:
	case <-task.stopped:
	case <-p.ctx.Done():
	}
}

func (s *Server) ListHotSessions(agent core.AgentKind) []core.SessionInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]core.SessionInfo, 0, len(s.hot))
	for key, p := range s.hot {
		if info, ok := s.store.GetSession(key); ok && p.ctx.Err() == nil && (agent == "" || info.Agent == agent) {
			info.Mode = core.ModeHot
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

func (s *Server) HasHotSession(agent core.AgentKind, sessionID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.hot[core.MakeSessionKey(agent, sessionID)]
	return p != nil && p.ctx.Err() == nil
}

func (s *Server) DispatchHot(ctx context.Context, agent core.AgentKind, sessionID, taskID, prompt, deliverAs string, emit core.EmitFunc) (string, error) {
	key := core.MakeSessionKey(agent, sessionID)
	s.mu.Lock()
	p := s.hot[key]
	if p == nil || p.ctx.Err() != nil {
		s.mu.Unlock()
		return "", fmt.Errorf("hot session %s is not connected", key)
	}
	// The extension tracks one bridge task at a time.
	if p.task != nil {
		s.mu.Unlock()
		return "", fmt.Errorf("hot session %s already has an active task", key)
	}
	task := &hotTask{id: taskID, stopped: make(chan struct{}), updates: make(chan hotUpdate, 32)}
	p.task = task
	s.mu.Unlock()
	defer func() {
		close(task.stopped)
		s.mu.Lock()
		if p.task == task {
			p.task = nil
		}
		s.mu.Unlock()
	}()
	if deliverAs == "" {
		deliverAs = "followUp"
	}
	if err := p.send(ctx, HotPrompt{Type: "hot_prompt", TaskID: taskID, Message: prompt, DeliverAs: deliverAs}); err != nil {
		return "", err
	}
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case update, ok := <-task.updates:
			if !ok {
				return "", fmt.Errorf("hot session %s disconnected", key)
			}
			if done := update.done; done != nil {
				if done.Error != "" {
					return done.Text, errors.New(done.Error)
				}
				return done.Text, nil
			}
			if emit != nil {
				ev := update.event
				ev.Agent, ev.SessionKey, ev.SessionID, ev.TaskID = agent, key, sessionID, taskID
				emit(ev)
			}
		}
	}
}

func (s *Server) ControlHotSession(ctx context.Context, agent core.AgentKind, sessionID string, act core.ControlAction) error {
	key := core.MakeSessionKey(agent, sessionID)
	s.mu.RLock()
	p := s.hot[key]
	s.mu.RUnlock()
	if p == nil || p.ctx.Err() != nil {
		return fmt.Errorf("hot session %s is not connected", key)
	}
	if act.Action == "close" {
		p.close()
		return nil
	}
	return p.send(ctx, HotControl{
		Type: "hot_control", Action: act.Action, Message: act.Message,
		Model: act.Model, Reasoning: act.Reasoning,
	})
}

func (p *peer) send(ctx context.Context, msg any) error {
	p.write.Lock()
	defer p.write.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	const writeTimeout = 5 * time.Second
	deadline := time.Now().Add(writeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = p.conn.SetWriteDeadline(deadline)
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = p.conn.SetWriteDeadline(time.Now())
		close(stopped)
	})
	err := json.NewEncoder(p.conn).Encode(msg)
	if !stop() {
		<-stopped
	}
	if err != nil {
		p.close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return err
}
