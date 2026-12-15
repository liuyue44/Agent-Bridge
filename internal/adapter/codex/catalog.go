package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/antigravity/agent-bridge/internal/envpath"
	"github.com/antigravity/agent-bridge/internal/proclimit"
	"github.com/klauspost/compress/zstd"
)

const (
	modelCacheTTL    = 5 * time.Minute
	rpcModelCacheTTL = 60 * time.Minute
)

type modelCache struct {
	mu          sync.Mutex
	home        string
	cfgModTime  time.Time
	cfgSize     int64
	models      []core.ModelInfo
	expires     time.Time
}

type rolloutCache struct {
	mu      sync.Mutex
	entries map[string]cachedRolloutMeta
}

type cachedRolloutMeta struct {
	modTime time.Time
	size    int64
	meta    rolloutMeta
}

type codexConfig struct {
	model, reasoning, catalog, provider string
}

func readConfig(home string) (codexConfig, error) {
	var cfg codexConfig
	f, err := os.Open(filepath.Join(home, "config.toml"))
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	defer f.Close()

	keys := map[string]*string{
		"model":                  &cfg.model,
		"model_reasoning_effort": &cfg.reasoning,
		"model_catalog_json":     &cfg.catalog,
		"model_provider":         &cfg.provider,
	}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "[") {
			break // The requested keys belong to the top-level config.
		}
		if key, val, ok := strings.Cut(line, "="); ok {
			if dest := keys[strings.TrimSpace(key)]; dest != nil {
				*dest = configString(val)
			}
		}
	}
	return cfg, scanner.Err()
}

// DefaultWorkspace returns the desktop projectlessWorkspaceRoot from config.toml when configured,
// falling back to the user's home directory so UI-created sessions never land inside the plugin folder.
func DefaultWorkspace(home string) string {
	f, err := os.Open(filepath.Join(home, "config.toml"))
	if err == nil {
		defer f.Close()
		inDesktop := false
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if strings.HasPrefix(line, "[") {
				inDesktop = strings.EqualFold(line, "[desktop]")
				continue
			}
			if !inDesktop {
				continue
			}
			if key, val, ok := strings.Cut(line, "="); ok && strings.TrimSpace(key) == "projectlessWorkspaceRoot" {
				if p := expandTilde(configString(val)); p != "" {
					return p
				}
			}
		}
	}
	if u, err := os.UserHomeDir(); err == nil && u != "" {
		return u
	}
	return ""
}

func configString(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, `"`) {
		quoted, _ := strconv.QuotedPrefix(value)
		text, _ := strconv.Unquote(quoted)
		return text
	}
	if strings.HasPrefix(value, "'") {
		text, _, _ := strings.Cut(value[1:], "'")
		return text
	}
	text, _, _ := strings.Cut(value, "#")
	return strings.TrimSpace(text)
}

type catalogModel struct {
	Slug             string `json:"slug"`
	DisplayName      string `json:"display_name"`
	ContextWindow    int    `json:"context_window"`
	DefaultReasoning string `json:"default_reasoning_level"`
	ReasoningLevels  []struct {
		Effort string `json:"effort"`
	} `json:"supported_reasoning_levels"`
}

func readCatalog(path string) ([]catalogModel, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var catalog struct {
		Models []catalogModel `json:"models"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		return nil, fmt.Errorf("read model catalog %s: %w", path, err)
	}
	return catalog.Models, nil
}

func expandTilde(p string) string {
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

func loadModels(ctx context.Context, home string) ([]core.ModelInfo, bool, bool, error) {
	cfg, err := readConfig(home)
	if err != nil {
		return nil, false, false, err
	}
	var paths []string
	if cfg.catalog != "" {
		path := expandTilde(cfg.catalog)
		if !filepath.IsAbs(path) {
			path = filepath.Join(home, path)
		}
		paths = append(paths, path)
	}
	paths = append(paths, filepath.Join(home, "models_cache.json"))

	seen := make(map[string]bool)
	var models []core.ModelInfo
	var catalogErr error
	for _, path := range paths {
		entries, err := readCatalog(path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				catalogErr = errors.Join(catalogErr, err)
			}
			continue
		}
		for _, entry := range entries {
			if entry.Slug == "" || seen[entry.Slug] {
				continue
			}
			seen[entry.Slug] = true
			model := core.ModelInfo{
				Agent:            core.AgentCodex,
				Provider:         cfg.provider,
				ID:               entry.Slug,
				Selector:         entry.Slug,
				DisplayName:      entry.DisplayName,
				ContextWindow:    entry.ContextWindow,
				DefaultReasoning: entry.DefaultReasoning,
				IsDefault:        entry.Slug == cfg.model,
			}
			if model.IsDefault && cfg.reasoning != "" {
				model.DefaultReasoning = cfg.reasoning
			}
			for _, level := range entry.ReasoningLevels {
				model.ReasoningLevels = append(model.ReasoningLevels, level.Effort)
			}
			models = append(models, model)
		}
	}

	// Fallback to official `codex app-server` model/list RPC only when no local catalog
	// or models_cache.json is present (standard for fresh macOS/Windows/Linux installs).
	rpcAttempted := false
	rpcSucceeded := false
	if len(models) == 0 {
		rpcAttempted = true
		if rpcModels, rpcErr := queryAppServerModels(ctx, cfg); rpcErr == nil && len(rpcModels) > 0 {
			rpcSucceeded = true
			models = rpcModels
			for _, m := range models {
				seen[m.ID] = true
			}
		}
	}

	// Always preserve the user's configured default model from config.toml even when
	// using a custom/proxy model slug absent from upstream catalogs.
	if cfg.model != "" && !seen[cfg.model] {
		for i := range models {
			models[i].IsDefault = false
		}
		models = append([]core.ModelInfo{{
			Agent:            core.AgentCodex,
			Provider:         cfg.provider,
			ID:               cfg.model,
			Selector:         cfg.model,
			DisplayName:      cfg.model,
			DefaultReasoning: cfg.reasoning,
			IsDefault:        true,
		}}, models...)
	}

	if len(models) == 0 {
		return nil, rpcAttempted, rpcSucceeded, catalogErr
	}
	return models, rpcAttempted, rpcSucceeded, nil
}

func queryAppServerModels(ctx context.Context, cfg codexConfig) ([]core.ModelInfo, error) {
	bin, _, err := ResolveBinary()
	if err != nil {
		return nil, err
	}
	rpcCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	cmd := exec.CommandContext(rpcCtx, bin, "app-server")
	proclimit.ConfigureCmd(cmd)
	if env := envpath.EnvWithPrependDir(bin); env != nil {
		cmd.Env = env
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
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}
	defer func() {
		_ = stdin.Close()
		cancel()
		_ = cmd.Wait()
	}()

	requests := []string{
		fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"codex_vscode","title":"Antigravity Agent Bridge","version":%q}}}`, bridgeClientVersion),
		`{"jsonrpc":"2.0","method":"initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"model/list","params":{}}`,
	}
	if _, err := io.WriteString(stdin, strings.Join(requests, "\n")+"\n"); err != nil {
		return nil, err
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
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
			_, _ = fmt.Fprintf(stdin, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"declined"}}`+"\n", string(msg.ID))
			continue
		}
		if strings.TrimSpace(string(msg.ID)) == "2" {
			if msg.Error != nil {
				return nil, fmt.Errorf("model/list: %s (code %d)", msg.Error.Message, msg.Error.Code)
			}
			return parseAppServerModelList(msg.Result, cfg)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("model/list: unexpected EOF")
}

func parseAppServerModelList(raw json.RawMessage, cfg codexConfig) ([]core.ModelInfo, error) {
	type rpcModel struct {
		ID                        string `json:"id"`
		Model                     string `json:"model"`
		Slug                      string `json:"slug"`
		DisplayName               string `json:"displayName"`
		ContextWindow             int    `json:"contextWindow"`
		Hidden                    bool   `json:"hidden"`
		IsDefault                 bool   `json:"isDefault"`
		DefaultReasoningEffort    string `json:"defaultReasoningEffort"`
		SupportedReasoningEfforts []struct {
			ReasoningEffort string `json:"reasoningEffort"`
			Effort          string `json:"effort"`
		} `json:"supportedReasoningEfforts"`
	}
	var res struct {
		Data   []rpcModel `json:"data"`
		Models []rpcModel `json:"models"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	entries := res.Data
	if len(entries) == 0 {
		entries = res.Models
	}

	seen := make(map[string]bool, len(entries))
	out := make([]core.ModelInfo, 0, len(entries))
	for _, entry := range entries {
		slug := firstNonEmpty(entry.Model, entry.ID, entry.Slug)
		if slug == "" || seen[slug] {
			continue
		}
		if entry.Hidden && slug != cfg.model {
			continue
		}
		seen[slug] = true
		isDef := entry.IsDefault
		if cfg.model != "" {
			isDef = slug == cfg.model
		}
		defReasoning := entry.DefaultReasoningEffort
		if isDef && cfg.reasoning != "" {
			defReasoning = cfg.reasoning
		}
		levels := make([]string, 0, len(entry.SupportedReasoningEfforts))
		for _, lv := range entry.SupportedReasoningEfforts {
			if eff := firstNonEmpty(lv.ReasoningEffort, lv.Effort); eff != "" {
				levels = append(levels, eff)
			}
		}
		out = append(out, core.ModelInfo{
			Agent:            core.AgentCodex,
			Provider:         cfg.provider,
			ID:               slug,
			Selector:         slug,
			DisplayName:      firstNonEmpty(entry.DisplayName, slug),
			ContextWindow:    entry.ContextWindow,
			ReasoningLevels:  levels,
			DefaultReasoning: defReasoning,
			IsDefault:        isDef,
		})
	}
	return out, nil
}

func (a *Adapter) ListModels(ctx context.Context, refresh bool) ([]core.ModelInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	home := CodexHome()
	var cfgMod time.Time
	var cfgSize int64
	if info, err := os.Stat(filepath.Join(home, "config.toml")); err == nil {
		cfgMod, cfgSize = info.ModTime(), info.Size()
	}

	cache := &a.models
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cfgChanged := !cfgMod.Equal(cache.cfgModTime) || cfgSize != cache.cfgSize
	if refresh || cache.home != home || cfgChanged || time.Now().After(cache.expires) {
		models, rpcAttempted, rpcSucceeded, err := loadModels(ctx, home)
		if err != nil {
			if rpcAttempted {
				cache.home, cache.cfgModTime, cache.cfgSize = home, cfgMod, cfgSize
				cache.expires = time.Now().Add(modelCacheTTL)
			}
			return nil, err
		}
		ttl := modelCacheTTL
		if rpcSucceeded {
			ttl = rpcModelCacheTTL
		}
		cache.home, cache.cfgModTime, cache.cfgSize = home, cfgMod, cfgSize
		cache.models, cache.expires = models, time.Now().Add(ttl)
	}
	models := slices.Clone(cache.models)
	for i := range models {
		models[i].ReasoningLevels = slices.Clone(models[i].ReasoningLevels)
	}
	return models, nil
}

func (a *Adapter) DiscoverSessions(ctx context.Context, limit int) ([]core.SessionInfo, error) {
	cache := &a.rollouts
	cache.mu.Lock()
	defer cache.mu.Unlock()

	home := CodexHome()
	titles := readSessionIndex(home)
	sessionsDir := filepath.Join(home, "sessions")

	type rolloutFile struct {
		path    string
		modTime time.Time
		size    int64
	}
	var files []rolloutFile
	seen := make(map[string]struct{}, len(cache.entries))
	if err := filepath.WalkDir(sessionsDir, func(p string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil || d.IsDir() || !isRolloutFileName(d.Name()) {
			return nil
		}
		seen[p] = struct{}{}
		if info, statErr := d.Info(); statErr == nil {
			files = append(files, rolloutFile{p, info.ModTime(), info.Size()})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for path := range cache.entries {
		if _, ok := seen[path]; !ok {
			delete(cache.entries, path)
		}
	}

	// Fallback to session_index.jsonl only when no rollout files exist on disk (e.g. index-only fixtures).
	if len(files) == 0 {
		out := make([]core.SessionInfo, 0, len(titles))
		for id, row := range titles {
			if strings.EqualFold(strings.TrimSpace(row.title), "guardian review") {
				continue
			}
			out = append(out, core.SessionInfo{
				Key:       core.MakeSessionKey(core.AgentCodex, id),
				Agent:     core.AgentCodex,
				SessionID: id,
				Title:     row.title,
				Mode:      core.ModeHistory,
				Status:    core.TaskCompleted,
				UpdatedAt: row.updatedAt,
			})
		}
		sortSessions(out)
		if limit > 0 && len(out) > limit {
			out = out[:limit]
		}
		return out, nil
	}

	sort.Slice(files, func(i, j int) bool { return files[i].modTime.After(files[j].modTime) })
	var interactive []core.SessionInfo
	var execRuns []core.SessionInfo
	subByParent := make(map[string][]core.SubagentInfo)
	if cache.entries == nil {
		cache.entries = make(map[string]cachedRolloutMeta, len(files))
	}

	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, ok := cache.entries[f.path]
		if !ok || entry.size != f.size || !entry.modTime.Equal(f.modTime) {
			entry = cachedRolloutMeta{f.modTime, f.size, readRolloutMeta(f.path)}
			cache.entries[f.path] = entry
		}
		meta := entry.meta
		if meta.threadSource == "guardian_review" {
			continue
		}
		id := meta.id
		if id == "" {
			id = threadIDFromRolloutName(filepath.Base(f.path))
		}
		if id == "" {
			continue
		}
		idx := titles[id]
		if strings.EqualFold(strings.TrimSpace(idx.title), "guardian review") {
			continue
		}
		updated := f.modTime.UTC()
		if idx.updatedAt.After(updated) {
			updated = idx.updatedAt
		}
		// Nest non-guardian subagent threads under their parent session instead of cluttering the top list.
		if meta.isSubagent && meta.parentID != "" {
			subTitle := idx.title
			if subTitle == "" {
				subTitle = meta.agentNickname
			}
			subRole := meta.agentPath
			if subRole == "" {
				subRole = meta.threadSource
			}
			subByParent[meta.parentID] = append(subByParent[meta.parentID], core.SubagentInfo{
				ID:        id,
				ParentID:  meta.parentID,
				Role:      subRole,
				Title:     subTitle,
				Status:    core.TaskCompleted,
				UpdatedAt: updated,
			})
			continue
		}
		if meta.isSubagent {
			continue
		}
		info := core.SessionInfo{
			Key:         core.MakeSessionKey(core.AgentCodex, id),
			Agent:       core.AgentCodex,
			SessionID:   id,
			Title:       idx.title,
			Mode:        core.ModeHistory,
			Status:      core.TaskCompleted,
			Cwd:         meta.cwd,
			SessionFile: f.path,
			Source:      meta.sourceKind,
			Originator:  meta.originator,
			UpdatedAt:   updated,
		}
		if meta.sourceKind == "exec" {
			if limit <= 0 || len(execRuns) < limit {
				execRuns = append(execRuns, info)
			}
		} else if limit <= 0 || len(interactive) < limit {
			interactive = append(interactive, info)
		}
	}
	out := interactive
	if limit > 0 {
		rem := limit - len(out)
		if rem > 0 {
			if len(execRuns) > rem {
				execRuns = execRuns[:rem]
			}
			out = append(out, execRuns...)
		}
	} else {
		out = append(out, execRuns...)
	}
	for i := range out {
		if subs := subByParent[out[i].SessionID]; len(subs) > 0 {
			out[i].Subagents = subs
		}
	}
	sortSessions(out)
	return out, nil
}

type indexRow struct {
	title     string
	updatedAt time.Time
}

func readSessionIndex(home string) map[string]indexRow {
	out := make(map[string]indexRow)
	f, err := os.Open(filepath.Join(home, "session_index.jsonl"))
	if err != nil {
		return out
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var row struct {
			ID        string    `json:"id"`
			Title     string    `json:"thread_name"`
			UpdatedAt time.Time `json:"updated_at"`
		}
		if json.Unmarshal(scanner.Bytes(), &row) != nil || row.ID == "" {
			continue
		}
		if cur, ok := out[row.ID]; !ok || !row.UpdatedAt.Before(cur.updatedAt) {
			out[row.ID] = indexRow{title: row.Title, updatedAt: row.UpdatedAt}
		}
	}
	return out
}

type rolloutMeta struct {
	id            string
	parentID      string
	cwd           string
	threadSource  string
	sourceKind    string
	originator    string
	agentNickname string
	agentPath     string
	isSubagent    bool
}

func isRolloutFileName(name string) bool {
	return strings.HasPrefix(name, "rollout-") && (strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zst"))
}

func openRolloutReader(path string) (io.Reader, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	if strings.HasSuffix(path, ".zst") {
		dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		return dec, func() {
			dec.Close()
			_ = f.Close()
		}, nil
	}
	return f, func() { _ = f.Close() }, nil
}

func readRolloutMeta(path string) rolloutMeta {
	r, cleanup, err := openRolloutReader(path)
	if err != nil {
		return rolloutMeta{}
	}
	defer cleanup()
	reader := bufio.NewReaderSize(r, 32<<10)
	line, err := reader.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return rolloutMeta{}
	}
	var rec struct {
		Type    string `json:"type"`
		Payload struct {
			ID           string          `json:"id"`
			ParentID     string          `json:"parent_thread_id"`
			Cwd          string          `json:"cwd"`
			Originator   string          `json:"originator"`
			ThreadSource string          `json:"thread_source"`
			Source       json.RawMessage `json:"source"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &rec) != nil || rec.Type != "session_meta" {
		return rolloutMeta{}
	}
	meta := rolloutMeta{
		id:           rec.Payload.ID,
		parentID:     rec.Payload.ParentID,
		cwd:          rec.Payload.Cwd,
		originator:   rec.Payload.Originator,
		threadSource: rec.Payload.ThreadSource,
	}
	var srcStr string
	if json.Unmarshal(rec.Payload.Source, &srcStr) == nil {
		meta.sourceKind = srcStr
		return meta
	}
	var srcObj struct {
		Subagent *struct {
			ThreadSpawn *struct {
				ParentThreadID string `json:"parent_thread_id"`
				AgentNickname  string `json:"agent_nickname"`
				AgentPath      string `json:"agent_path"`
			} `json:"thread_spawn"`
			Other string `json:"other"`
		} `json:"subagent"`
	}
	if json.Unmarshal(rec.Payload.Source, &srcObj) == nil && srcObj.Subagent != nil {
		meta.isSubagent = true
		if srcObj.Subagent.Other == "guardian" {
			meta.threadSource = "guardian_review"
		}
		if ts := srcObj.Subagent.ThreadSpawn; ts != nil {
			if meta.parentID == "" {
				meta.parentID = ts.ParentThreadID
			}
			meta.agentNickname = ts.AgentNickname
			meta.agentPath = strings.TrimPrefix(ts.AgentPath, "/root/")
		}
	}
	return meta
}

func threadIDFromRolloutName(name string) string {
	base := strings.TrimSuffix(strings.TrimSuffix(name, ".zst"), ".jsonl")
	if len(base) > 36 && base[len(base)-37] == '-' {
		return base[len(base)-36:]
	}
	return ""
}

func sortSessions(sessions []core.SessionInfo) {
	sort.Slice(sessions, func(i, j int) bool {
		if order := sessions[i].UpdatedAt.Compare(sessions[j].UpdatedAt); order != 0 {
			return order > 0
		}
		return sessions[i].SessionID < sessions[j].SessionID
	})
}

// FindRolloutFile searches the dated session directories newest first (plain .jsonl or .jsonl.zst).
func FindRolloutFile(threadID string) (string, error) {
	path, err := findRollout(filepath.Join(CodexHome(), "sessions"), threadID, nil)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("rollout for thread %q: %w", threadID, err)
	}
	return path, err
}

func findRollout(dir, threadID string, visit func(string) error) (string, error) {
	if visit != nil {
		if err := visit(dir); err != nil {
			return "", err
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	plainSuffix := "-" + threadID + ".jsonl"
	zstSuffix := "-" + threadID + ".jsonl.zst"
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			found, err := findRollout(path, threadID, visit)
			if !errors.Is(err, fs.ErrNotExist) {
				return found, err
			}
		} else if strings.HasPrefix(entry.Name(), "rollout-") && (strings.HasSuffix(entry.Name(), plainSuffix) || strings.HasSuffix(entry.Name(), zstSuffix)) {
			return path, nil
		}
	}
	return "", fs.ErrNotExist
}

// LoadHistory streams recent user/assistant/tool entries from a Codex rollout file (.jsonl or .jsonl.zst).
func (a *Adapter) LoadHistory(ctx context.Context, sessionID string, limit, maxTextBytes int) ([]core.HistoryMessage, error) {
	path, err := FindRolloutFile(sessionID)
	if err != nil && errors.Is(err, fs.ErrNotExist) {
		path, err = findRollout(filepath.Join(CodexHome(), "archived_sessions"), sessionID, nil)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return readRolloutHistory(ctx, path, limit, maxTextBytes)
}

func readRolloutHistory(ctx context.Context, path string, limit, maxText int) ([]core.HistoryMessage, error) {
	r, cleanup, err := openRolloutReader(path)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	const maxLine = 2 << 20
	const maxToolOut = 6 << 10
	reader := bufio.NewReaderSize(r, 64<<10)
	var msgs []core.HistoryMessage
	toolIdxByCallID := make(map[string]int)

	appendMsg := func(m core.HistoryMessage, callID string) {
		if maxText > 0 && len(m.Text) > maxText {
			end := maxText
			for end > 0 && !utf8.RuneStart(m.Text[end]) {
				end--
			}
			m.Text = m.Text[:end] + "\n… [truncated]"
		}
		msgs = append(msgs, m)
		if callID != "" {
			toolIdxByCallID[callID] = len(msgs) - 1
		}
		if limit > 0 && len(msgs) > limit*2 {
			drop := len(msgs) - limit
			msgs = append([]core.HistoryMessage(nil), msgs[drop:]...)
			for k, idx := range toolIdxByCallID {
				if idx < drop {
					delete(toolIdxByCallID, k)
				} else {
					toolIdxByCallID[k] = idx - drop
				}
			}
		}
	}

	var buf []byte
	skip := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		part, readErr := reader.ReadSlice('\n')
		if !skip {
			if len(buf)+len(part) > maxLine {
				buf, skip = nil, true
			} else if len(buf) > 0 || readErr == bufio.ErrBufferFull {
				buf = append(buf, part...)
			}
		}
		if readErr == bufio.ErrBufferFull {
			continue
		}
		line := part
		if len(buf) > 0 {
			line = buf
			buf = nil
		}
		if skip {
			skip = false
			if readErr != nil {
				break
			}
			continue
		}
		line = []byte(strings.TrimSpace(string(line)))
		if len(line) > 0 {
			var rec struct {
				Timestamp time.Time       `json:"timestamp"`
				Type      string          `json:"type"`
				Payload   json.RawMessage `json:"payload"`
			}
			if json.Unmarshal(line, &rec) == nil && rec.Type == "response_item" {
				var p struct {
					Type      string          `json:"type"`
					Role      string          `json:"role"`
					Name      string          `json:"name"`
					CallID    string          `json:"call_id"`
					Arguments json.RawMessage `json:"arguments"`
					Input     json.RawMessage `json:"input"`
					Output    json.RawMessage `json:"output"`
					Summary   []struct {
						Text string `json:"text"`
					} `json:"summary"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				}
				if json.Unmarshal(rec.Payload, &p) == nil {
					switch p.Type {
					case "reasoning":
						var parts []string
						for _, s := range p.Summary {
							if t := strings.TrimSpace(s.Text); t != "" {
								parts = append(parts, t)
							}
						}
						if text := strings.Join(parts, "\n\n"); text != "" {
							appendMsg(core.HistoryMessage{Role: "thinking", Text: text, Timestamp: rec.Timestamp}, "")
						}
					case "message":
						if p.Role == "user" || p.Role == "assistant" {
							var parts []string
							for _, c := range p.Content {
								t := strings.TrimSpace(c.Text)
								if t == "" {
									continue
								}
								if p.Role == "user" && (strings.HasPrefix(t, "<environment_context>") || strings.HasPrefix(t, "# AGENTS.md") || strings.HasPrefix(t, "<permissions")) {
									continue
								}
								parts = append(parts, t)
							}
							if text := strings.Join(parts, "\n"); text != "" {
								appendMsg(core.HistoryMessage{Role: p.Role, Text: text, Timestamp: rec.Timestamp}, "")
							}
						}
					case "function_call", "custom_tool_call":
						if p.Name != "" {
							msg := buildRolloutToolHistory(p.Name, p.Arguments, p.Input, rec.Timestamp, maxToolOut)
							appendMsg(msg, p.CallID)
						}
					case "function_call_output", "custom_tool_call_output":
						if p.CallID != "" {
							if idx, ok := toolIdxByCallID[p.CallID]; ok && idx >= 0 && idx < len(msgs) {
								out, isErr := core.CleanRolloutToolOutputForTool(msgs[idx].ToolName, p.Output, maxToolOut)
								if isErr {
									msgs[idx].IsError = true
								}
								if out != "" {
									if msgs[idx].Output == "" {
										msgs[idx].Output = out
									} else if isErr || msgs[idx].ToolAction != "edit" {
										errPart := core.TruncateUTF8(out, maxToolOut/2)
										diffBudget := maxToolOut - len(errPart) - 2
										if diffBudget < 256 {
											diffBudget = maxToolOut / 2
										}
										diffPart := core.TruncateUTF8(msgs[idx].Output, diffBudget)
										msgs[idx].Output = core.TruncateUTF8(errPart+"\n\n"+diffPart, maxToolOut)
									}
								}
							}
						}
					}
				}
			}
		}
		if readErr != nil {
			break
		}
	}
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	return msgs, nil
}

func buildRolloutToolHistory(name string, args, input json.RawMessage, ts time.Time, maxOut int) core.HistoryMessage {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch lower {
	case "exec", "exec_command", "shell", "shell_command", "bash", "local_shell", "container.exec":
		rawCmd := core.ExtractRawToolArg(args, "cmd", "command")
		if rawCmd == "" {
			rawCmd = core.ExtractRawToolArg(input, "cmd", "command")
		}
		if rawCmd != "" {
			action, toolName, summary, unwrapped := core.ClassifyShellCommand(rawCmd)
			return core.HistoryMessage{
				Role:       "tool",
				ToolName:   toolName,
				ToolAction: action,
				Text:       summary,
				Command:    unwrapped,
				Timestamp:  ts,
			}
		}
	case "apply_patch":
		patch := core.ExtractRawToolArg(input, "patch", "input")
		if patch == "" {
			patch = core.ExtractRawToolArg(args, "patch", "input")
		}
		files := core.SummarizePatchFiles(patch)
		if files == "" {
			files = core.SummarizeToolArgs(input)
		}
		return core.HistoryMessage{
			Role:       "tool",
			ToolName:   "edit",
			ToolAction: "edit",
			Text:       files,
			Output:     core.TruncateUTF8(strings.TrimSpace(patch), maxOut),
			Timestamp:  ts,
		}
	case "web_search", "search_web":
		detail := firstNonEmpty(core.SummarizeToolArgs(args), core.SummarizeToolArgs(input))
		return core.HistoryMessage{
			Role:       "tool",
			ToolName:   "web_search",
			ToolAction: "web",
			Text:       detail,
			Timestamp:  ts,
		}
	case "view_image", "image_view":
		path := firstNonEmpty(core.ExtractRawToolArg(args, "path"), core.ExtractRawToolArg(input, "path"))
		return core.HistoryMessage{
			Role:       "tool",
			ToolName:   "image_view",
			ToolAction: "read",
			Text:       core.ShortenPath(path),
			Command:    path,
			Timestamp:  ts,
		}
	}

	detail := core.SummarizeToolArgs(args)
	if detail == "" {
		detail = core.SummarizeToolArgs(input)
	}
	action := ""
	switch {
	case strings.Contains(lower, "read"):
		action = "read"
	case strings.Contains(lower, "search") || strings.Contains(lower, "grep"):
		action = "search"
	case strings.Contains(lower, "edit") || strings.Contains(lower, "write") || strings.Contains(lower, "patch"):
		action = "edit"
	case strings.Contains(lower, "spawn") || lower == "wait" || strings.Contains(lower, "agent"):
		action = "agent"
	}
	return core.HistoryMessage{
		Role:       "tool",
		ToolName:   name,
		ToolAction: action,
		Text:       detail,
		Timestamp:  ts,
	}
}
