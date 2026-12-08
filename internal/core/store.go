package core

import (
	"context"
	"encoding/json"
	"log"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	defaultRingLimit         = 4000
	perSessionEventLimit     = 400
	eventTextLimit           = 16 << 10
	toolOutputLimit          = 8 << 10
	historyLimit             = 200
	saveDelay                = 300 * time.Millisecond
	currentOnboardingVersion = 1
)

type persistedState struct {
	Aliases           map[SessionKey]string `json:"aliases"`
	Owned             []SessionKey          `json:"owned,omitempty"`
	Tasks             []*TaskRecord         `json:"tasks"`
	Policy            *ResourcePolicy       `json:"policy,omitempty"`
	OnboardingVersion int                   `json:"onboardingVersion,omitempty"`
}

// Store maintains in-memory session/task state, a ring buffer of events,
// long-poll waiters (channel-driven, zero polling), and lightweight JSON persistence.
type Store struct {
	mu                sync.RWMutex
	dataDir           string
	sessions          map[SessionKey]*SessionInfo
	aliases           map[SessionKey]string
	owned             map[SessionKey]bool
	tasks             map[string]*TaskRecord
	events            []Event
	sessEvents        map[SessionKey][]Event
	policy            ResourcePolicy
	onboardingVersion int
	nextSeq           int64
	stateVersion      uint64
	notifyCh          chan struct{} // closed and replaced on every state/event change

	saveWake  chan struct{}
	saveStop  chan struct{}
	saveDone  chan struct{}
	closeOnce sync.Once
	saveErr   error
}

func NewStore(dataDir string) *Store {
	s := &Store{
		dataDir:      dataDir,
		sessions:     make(map[SessionKey]*SessionInfo),
		aliases:      make(map[SessionKey]string),
		owned:        make(map[SessionKey]bool),
		tasks:        make(map[string]*TaskRecord),
		sessEvents:   make(map[SessionKey][]Event),
		policy:       ResourcePolicy{SoftWarnMB: 1536, HardLimitMB: 0, WaitTimeoutSec: DefaultWaitTimeoutSec},
		stateVersion: 1,
		notifyCh:     make(chan struct{}),
	}
	if dataDir != "" {
		s.saveWake = make(chan struct{}, 1)
		s.saveStop = make(chan struct{})
		s.saveDone = make(chan struct{})
		s.load()
		go s.saveLoop()
	}
	return s
}

func (s *Store) broadcastLocked() {
	close(s.notifyCh)
	s.notifyCh = make(chan struct{})
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const suffix = "\n… [truncated]"
	end := maxBytes - len(suffix)
	if end < 0 {
		end = 0
	}
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + suffix
}

func (s *Store) AppendEvent(ev Event) Event {
	ev.Text = truncateUTF8Bytes(ev.Text, eventTextLimit)
	ev.Output = truncateUTF8Bytes(ev.Output, toolOutputLimit)
	ev.Command = truncateUTF8Bytes(ev.Command, toolOutputLimit)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSeq++
	ev.Seq = s.nextSeq
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	if s.events == nil {
		s.events = make([]Event, 0, defaultRingLimit)
	}
	if len(s.events) < defaultRingLimit {
		s.events = append(s.events, ev)
	} else {
		s.events[(ev.Seq-1)%defaultRingLimit] = ev
	}
	if ev.SessionKey != "" {
		bucket := append(s.sessEvents[ev.SessionKey], ev)
		if len(bucket) > perSessionEventLimit {
			bucket = append([]Event(nil), bucket[len(bucket)-perSessionEventLimit:]...)
		}
		s.sessEvents[ev.SessionKey] = bucket
	}
	s.broadcastLocked()
	return ev
}

func (s *Store) Policy() ResourcePolicy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.policy
}

func (s *Store) SetPolicy(p ResourcePolicy) ResourcePolicy {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.SoftWarnMB < 0 {
		p.SoftWarnMB = 0
	}
	if p.HardLimitMB < 0 {
		p.HardLimitMB = 0
	}
	if p.WaitTimeoutSec <= 0 {
		if s.policy.WaitTimeoutSec > 0 {
			p.WaitTimeoutSec = s.policy.WaitTimeoutSec
		} else {
			p.WaitTimeoutSec = DefaultWaitTimeoutSec
		}
	} else {
		p.WaitTimeoutSec = min(max(p.WaitTimeoutSec, 30), 86400)
	}
	s.policy = p
	s.stateChangedLocked()
	s.scheduleSaveLocked()
	return p
}

func (s *Store) OnboardingSeen() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.onboardingVersion >= currentOnboardingVersion
}

func (s *Store) MarkOnboardingSeen() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onboardingVersion >= currentOnboardingVersion {
		return
	}
	s.onboardingVersion = currentOnboardingVersion
	s.stateChangedLocked()
	s.scheduleSaveLocked()
}

// WaitEvents blocks until events with Seq > cursor exist or ctx/timeout expires.
func (s *Store) WaitEvents(ctx context.Context, cursor int64, sessionKey SessionKey, limit int) ([]Event, int64) {
	return s.WaitUpdates(ctx, cursor, sessionKey, limit, 0)
}

// WaitUpdates also wakes for changes to a known session/task snapshot.
func (s *Store) WaitUpdates(ctx context.Context, cursor int64, sessionKey SessionKey, limit int, stateVersion uint64) ([]Event, int64) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	for {
		s.mu.RLock()
		evs, latest := s.sliceEventsLocked(cursor, sessionKey, limit)
		changed := stateVersion != 0 && stateVersion != s.stateVersion
		ch := s.notifyCh
		s.mu.RUnlock()

		if len(evs) > 0 || changed {
			return evs, latest
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, latest
		}
	}
}

func (s *Store) sliceEventsLocked(cursor int64, sessionKey SessionKey, limit int) ([]Event, int64) {
	latest := s.nextSeq
	if cursor >= latest {
		return nil, latest
	}
	if sessionKey != "" {
		bucket := s.sessEvents[sessionKey]
		var out []Event
		for _, ev := range bucket {
			if ev.Seq <= cursor {
				continue
			}
			out = append(out, ev)
			if len(out) >= limit {
				break
			}
		}
		if len(out) > 0 {
			latest = out[len(out)-1].Seq
		}
		return out, latest
	}
	first := max(cursor+1, latest-int64(len(s.events))+1)
	var out []Event
	for seq := first; seq <= latest; seq++ {
		ev := s.events[(seq-1)%defaultRingLimit]
		if out == nil {
			out = make([]Event, 0, min(limit, int(latest-seq+1)))
		}
		out = append(out, ev)
		if len(out) >= limit {
			break
		}
	}
	if len(out) > 0 {
		latest = out[len(out)-1].Seq
	}
	return out, latest
}

func (s *Store) LatestSeq() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.nextSeq
}

func (s *Store) MarkOwned(key SessionKey) {
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.owned[key] {
		s.owned[key] = true
		if sess := s.sessions[key]; sess != nil {
			sess.PluginOwned = s.isOwnedLocked(key, sess)
		}
		s.stateChangedLocked()
		s.scheduleSaveLocked()
	}
}

func (s *Store) IsPluginOwned(key SessionKey) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.isOwnedLocked(key, s.sessions[key])
}

func isExternalCodexOriginator(originator string) bool {
	if originator == "" {
		return false
	}
	return originator != "codex_vscode" && originator != "codex_exec"
}

func (s *Store) isOwnedLocked(key SessionKey, sess *SessionInfo) bool {
	if key == "" {
		return false
	}
	agent, _, _ := strings.Cut(string(key), ":")
	if AgentKind(agent) == AgentCodex && sess != nil && isExternalCodexOriginator(sess.Originator) {
		return false
	}
	if s.owned[key] {
		return true
	}
	// Backwards compatibility for pre-existing plugin-launched sessions in bridge-state.json:
	// require at least one managed task and no hot-attach history.
	hasManaged := false
	for _, t := range s.tasks {
		if t.SessionKey != key {
			continue
		}
		if t.Mode == ModeHot {
			return false
		}
		if t.Mode == ModeManaged {
			hasManaged = true
		}
	}
	return hasManaged
}

func (s *Store) DeleteSession(key SessionKey) bool {
	if key == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	if _, ok := s.sessions[key]; ok {
		delete(s.sessions, key)
		changed = true
	}
	if _, ok := s.aliases[key]; ok {
		delete(s.aliases, key)
		changed = true
	}
	if _, ok := s.owned[key]; ok {
		delete(s.owned, key)
		changed = true
	}
	if _, ok := s.sessEvents[key]; ok {
		delete(s.sessEvents, key)
		changed = true
	}
	for id, t := range s.tasks {
		if t.SessionKey == key {
			delete(s.tasks, id)
			changed = true
		}
	}
	if changed {
		s.stateChangedLocked()
		s.scheduleSaveLocked()
	}
	return changed
}

func (s *Store) MigrateSession(oldKey, newKey SessionKey) {
	if oldKey == "" || newKey == "" || oldKey == newKey {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if alias, ok := s.aliases[oldKey]; ok {
		if _, exists := s.aliases[newKey]; !exists {
			s.aliases[newKey] = alias
		}
		delete(s.aliases, oldKey)
		s.scheduleSaveLocked()
	}
	if s.owned[oldKey] {
		s.owned[newKey] = true
		delete(s.owned, oldKey)
		s.scheduleSaveLocked()
	}
	delete(s.sessions, oldKey)
	_, id, _ := strings.Cut(string(newKey), ":")
	for i := range s.events {
		if s.events[i].SessionKey == oldKey {
			s.events[i].SessionKey = newKey
			s.events[i].SessionID = id
		}
	}
	if oldBucket, ok := s.sessEvents[oldKey]; ok {
		for i := range oldBucket {
			oldBucket[i].SessionKey = newKey
			oldBucket[i].SessionID = id
		}
		s.sessEvents[newKey] = append(oldBucket, s.sessEvents[newKey]...)
		delete(s.sessEvents, oldKey)
	}
	s.stateChangedLocked()
}

func (s *Store) UpsertSession(info SessionInfo) SessionInfo {
	return s.upsertSession(info, false)
}

func (s *Store) upsertSession(info SessionInfo, discovered bool) SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if info.Key == "" && info.SessionID != "" {
		info.Key = MakeSessionKey(info.Agent, info.SessionID)
	}
	if info.UpdatedAt.IsZero() {
		info.UpdatedAt = time.Now().UTC()
	}
	existing := s.sessions[info.Key]
	if existing != nil {
		if discovered && (existing.Mode == ModeManaged || keepSession(*existing)) {
			info.Mode, info.Status, info.ActiveTask = existing.Mode, existing.Status, existing.ActiveTask
			if info.UpdatedAt.Before(existing.UpdatedAt) {
				info.UpdatedAt = existing.UpdatedAt
			}
		}
		if info.Mode == "" {
			info.Mode = existing.Mode
		}
		if info.Status == "" {
			info.Status, info.ActiveTask = existing.Status, existing.ActiveTask
		}
		if info.Alias == "" {
			info.Alias = existing.Alias
		}
		if info.Title == "" {
			info.Title = existing.Title
		}
		if info.Cwd == "" {
			info.Cwd = existing.Cwd
		}
		if info.Model == "" {
			info.Model = existing.Model
		}
		if info.Thinking == "" {
			info.Thinking = existing.Thinking
		}
		if info.SessionFile == "" {
			info.SessionFile = existing.SessionFile
		}
		if info.Source == "" {
			info.Source = existing.Source
		}
		if info.Originator == "" {
			info.Originator = existing.Originator
		}
		if info.LastActivity == "" {
			info.LastActivity = existing.LastActivity
		}
		if info.StartedAt == nil && info.Status == TaskRunning {
			info.StartedAt = existing.StartedAt
		}
		if len(info.Subagents) == 0 && len(existing.Subagents) > 0 {
			info.Subagents = existing.Subagents
		}
	}
	if info.Alias != "" {
		if s.aliases[info.Key] != info.Alias {
			s.aliases[info.Key] = info.Alias
			s.scheduleSaveLocked()
		}
	} else if a, ok := s.aliases[info.Key]; ok {
		info.Alias = a
	}
	if isTerminal(info.Status) && !discovered {
		// A queued follow-up can finish before the turn it was added to.
		for _, task := range s.tasks {
			if task.SessionKey == info.Key && !isTerminal(task.Status) {
				info.Status, info.ActiveTask = task.Status, task.ID
				break
			}
		}
	}
	info.PluginOwned = s.isOwnedLocked(info.Key, &info)
	if existing == nil || !sessionsEqual(*existing, info) {
		s.sessions[info.Key] = &info
		if !keepSession(info) {
			pruneHistory(s.sessions, func(s *SessionInfo) (time.Time, bool) {
				return s.UpdatedAt, !keepSession(*s)
			})
		}
		s.stateChangedLocked()
	}
	return info
}

func sessionsEqual(a, b SessionInfo) bool {
	if a.Key != b.Key || a.Agent != b.Agent || a.SessionID != b.SessionID ||
		a.Alias != b.Alias || a.Title != b.Title || a.Mode != b.Mode ||
		a.Status != b.Status || a.Cwd != b.Cwd || a.Model != b.Model ||
		a.Thinking != b.Thinking || a.SessionFile != b.SessionFile || a.Source != b.Source ||
		a.Originator != b.Originator || a.PluginOwned != b.PluginOwned ||
		a.ActiveTask != b.ActiveTask || a.LastActivity != b.LastActivity ||
		a.MemoryMB != b.MemoryMB || a.PeakMemoryMB != b.PeakMemoryMB ||
		a.MemoryLimitMB != b.MemoryLimitMB || a.ActiveProcs != b.ActiveProcs ||
		!a.UpdatedAt.Equal(b.UpdatedAt) || len(a.Subagents) != len(b.Subagents) {
		return false
	}
	for i := range a.Subagents {
		if a.Subagents[i] != b.Subagents[i] {
			return false
		}
	}
	return true
}

func (s *Store) ResolveAlias(agent AgentKind, alias string) (SessionInfo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sess := range s.sessions {
		if (agent == "" || sess.Agent == agent) && sess.Alias != "" && sess.Alias == alias {
			return *sess, true
		}
	}
	for key, name := range s.aliases {
		kind, id, _ := strings.Cut(string(key), ":")
		if name == alias && (agent == "" || AgentKind(kind) == agent) {
			return SessionInfo{Key: key, Agent: AgentKind(kind), SessionID: id, Alias: alias, Mode: ModeHistory}, true
		}
	}
	return SessionInfo{}, false
}

func (s *Store) GetSession(key SessionKey) (SessionInfo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sess, ok := s.sessions[key]
	if !ok {
		return SessionInfo{}, false
	}
	return *sess, true
}

func (s *Store) ListSessions(agent AgentKind) []SessionInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.listSessionsLocked(agent)
}

func (s *Store) listSessionsLocked(agent AgentKind) []SessionInfo {
	out := make([]SessionInfo, 0, len(s.sessions))
	for _, sess := range s.sessions {
		if agent != "" && sess.Agent != agent {
			continue
		}
		cp := *sess
		cp.PluginOwned = s.isOwnedLocked(cp.Key, &cp)
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

func (s *Store) PutTask(task *TaskRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *task
	s.putTaskLocked(&cp)
	s.stateChangedLocked()
	s.scheduleSaveLocked()
}

func (s *Store) putTaskLocked(task *TaskRecord) {
	s.tasks[task.ID] = task
	if isTerminal(task.Status) {
		pruneHistory(s.tasks, func(t *TaskRecord) (time.Time, bool) {
			if t.UpdatedAt.IsZero() {
				return t.CreatedAt, isTerminal(t.Status)
			}
			return t.UpdatedAt, isTerminal(t.Status)
		})
	}
}

func (s *Store) GetTask(id string) (*TaskRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tasks[id]
	if !ok {
		return nil, false
	}
	cp := *t
	return &cp, true
}

func (s *Store) ListTasks(limit int) []*TaskRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.listTasksLocked(limit)
}

func (s *Store) listTasksLocked(limit int) []*TaskRecord {
	out := make([]*TaskRecord, 0, len(s.tasks))
	for _, t := range s.tasks {
		cp := *t
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// StateSince returns a consistent snapshot only if the requested version is stale.
func (s *Store) StateSince(version uint64, taskLimit int) (uint64, []SessionInfo, []*TaskRecord) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if version == s.stateVersion {
		return version, nil, nil
	}
	return s.stateVersion, s.listSessionsLocked(""), s.listTasksLocked(taskLimit)
}

func (s *Store) stateChangedLocked() {
	s.stateVersion++
	s.broadcastLocked()
}

// WaitTasks blocks until tasks finish: mode="any" returns on first terminal task,
// mode="all" returns when all specified tasks reach a terminal state.
func (s *Store) WaitTasks(ctx context.Context, ids []string, mode string) []*TaskRecord {
	for {
		s.mu.RLock()
		done := make([]*TaskRecord, 0, len(ids))
		allDone := true
		for _, id := range ids {
			t, ok := s.tasks[id]
			if !ok {
				allDone = false
				continue
			}
			if isTerminal(t.Status) {
				cp := *t
				done = append(done, &cp)
			} else {
				allDone = false
			}
		}
		ch := s.notifyCh
		s.mu.RUnlock()

		if mode == "any" && len(done) > 0 {
			return done
		}
		if allDone && len(ids) > 0 {
			return done
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return s.snapshotTasks(ids)
		}
	}
}

func (s *Store) snapshotTasks(ids []string) []*TaskRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*TaskRecord, 0, len(ids))
	for _, id := range ids {
		if t, ok := s.tasks[id]; ok {
			cp := *t
			out = append(out, &cp)
		}
	}
	return out
}

func isTerminal(st TaskStatus) bool {
	return st == TaskCompleted || st == TaskFailed || st == TaskAborted
}

func keepSession(s SessionInfo) bool {
	return s.Mode == ModeHot || s.Status == TaskRunning || s.Status == TaskQueued || s.ActiveTask != ""
}

// Each insertion or status change can add at most one history record.
func pruneHistory[K comparable, V any](records map[K]V, history func(V) (time.Time, bool)) {
	if len(records) <= historyLimit {
		return
	}
	var oldestKey K
	var oldest time.Time
	count := 0
	for k, record := range records {
		if updated, ok := history(record); ok {
			count++
			if count == 1 || updated.Before(oldest) {
				oldest, oldestKey = updated, k
			}
		}
	}
	if count > historyLimit {
		delete(records, oldestKey)
	}
}

func (s *Store) load() {
	raw, err := os.ReadFile(filepath.Join(s.dataDir, "bridge-state.json"))
	if err != nil {
		return
	}
	var st persistedState
	if json.Unmarshal(raw, &st) != nil {
		return
	}
	for k, v := range st.Aliases {
		s.aliases[k] = v
	}
	for _, k := range st.Owned {
		if k != "" {
			s.owned[k] = true
		}
	}
	if st.Policy != nil {
		pol := *st.Policy
		if pol.SoftWarnMB < 0 {
			pol.SoftWarnMB = 0
		}
		if pol.HardLimitMB < 0 {
			pol.HardLimitMB = 0
		}
		if pol.WaitTimeoutSec <= 0 {
			pol.WaitTimeoutSec = DefaultWaitTimeoutSec
		} else {
			pol.WaitTimeoutSec = min(max(pol.WaitTimeoutSec, 30), 86400)
		}
		s.policy = pol
	}
	s.onboardingVersion = st.OnboardingVersion
	for _, t := range st.Tasks {
		if t.Status == TaskRunning || t.Status == TaskQueued {
			t.Status = TaskAborted
			t.Error = "interrupted by server restart"
		}
		s.putTaskLocked(t)
	}
}

func (s *Store) scheduleSaveLocked() {
	select {
	case s.saveWake <- struct{}{}:
	default:
	}
}

// Close flushes pending changes after the store's writers have stopped.
func (s *Store) Close() error {
	if s.saveDone == nil {
		return nil
	}
	s.closeOnce.Do(func() { close(s.saveStop) })
	<-s.saveDone
	return s.saveErr
}

func (s *Store) saveLoop() {
	defer close(s.saveDone)
	pending := false
	for {
		select {
		case <-s.saveStop:
		case <-s.saveWake:
			pending = true
			select {
			case <-s.saveStop:
			case <-time.After(saveDelay):
				err := s.save()
				pending = err != nil
				if err != nil {
					log.Printf("[agent-bridge] save state: %v", err)
				}
				continue
			}
		}
		if pending || len(s.saveWake) > 0 {
			s.saveErr = s.save()
		}
		return
	}
}

func (s *Store) save() error {
	s.mu.RLock()
	// This snapshot includes every write that could have queued a signal so far.
	select {
	case <-s.saveWake:
	default:
	}
	pol := s.policy
	owned := make([]SessionKey, 0, len(s.owned))
	for k, v := range s.owned {
		if v {
			owned = append(owned, k)
		}
	}
	sort.Slice(owned, func(i, j int) bool { return owned[i] < owned[j] })
	st := persistedState{
		Aliases:           maps.Clone(s.aliases),
		Owned:             owned,
		Tasks:             make([]*TaskRecord, 0, len(s.tasks)),
		Policy:            &pol,
		OnboardingVersion: s.onboardingVersion,
	}
	for _, t := range s.tasks {
		st.Tasks = append(st.Tasks, t)
	}
	s.mu.RUnlock()

	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dataDir, ".bridge-state-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(st)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	dst := filepath.Join(s.dataDir, "bridge-state.json")
	var renameErr error
	for i := 0; i < 3; i++ {
		renameErr = os.Rename(f.Name(), dst)
		if renameErr == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return renameErr
}
