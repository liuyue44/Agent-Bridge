package pifamily

import (
	"bufio"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/antigravity/agent-bridge/internal/envpath"
	"github.com/antigravity/agent-bridge/internal/proclimit"
)

var multiSpaceRe = regexp.MustCompile(`\s{2,}`)

func parseOMPModelsJSON(raw []byte, agent core.AgentKind) ([]core.ModelInfo, error) {
	var payload struct {
		Models []struct {
			Provider      string   `json:"provider"`
			Kind          string   `json:"kind"`
			ID            string   `json:"id"`
			Selector      string   `json:"selector"`
			Name          string   `json:"name"`
			ContextWindow int      `json:"contextWindow"`
			Thinking      []string `json:"thinking"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make([]core.ModelInfo, 0, len(payload.Models))
	for _, m := range payload.Models {
		if m.Kind != "" && m.Kind != "chat" {
			continue
		}
		sel := m.Selector
		if sel == "" {
			if m.Provider != "" {
				sel = m.Provider + "/" + m.ID
			} else {
				sel = m.ID
			}
		}
		out = append(out, core.ModelInfo{
			Agent:           agent,
			Provider:        m.Provider,
			ID:              m.ID,
			Selector:        sel,
			DisplayName:     m.Name,
			ContextWindow:   m.ContextWindow,
			ReasoningLevels: m.Thinking,
		})
	}
	return out, nil
}

func parsePIModelsTable(raw string, agent core.AgentKind) []core.ModelInfo {
	lines := strings.Split(raw, "\n")
	var out []core.ModelInfo
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Warning:") || strings.HasPrefix(line, "provider ") {
			continue
		}
		cols := multiSpaceRe.Split(line, -1)
		if len(cols) < 2 {
			continue
		}
		provider, id := strings.TrimSpace(cols[0]), strings.TrimSpace(cols[1])
		if provider == "" || id == "" || provider == "provider" {
			continue
		}
		var ctxWin int
		if len(cols) >= 3 {
			ctxWin = parseCompactInt(cols[2])
		}
		var levels []string
		if len(cols) >= 5 {
			if strings.EqualFold(strings.TrimSpace(cols[4]), "yes") {
				levels = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
			} else {
				levels = []string{"off"}
			}
		}
		out = append(out, core.ModelInfo{
			Agent:           agent,
			Provider:        provider,
			ID:              id,
			Selector:        provider + "/" + id,
			DisplayName:     id,
			ContextWindow:   ctxWin,
			ReasoningLevels: levels,
		})
	}
	return out
}

func parseCompactInt(s string) int {
	s = strings.TrimSpace(strings.ToUpper(s))
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "M"):
		mult = 1_000_000
		s = strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "K"):
		mult = 1_000
		s = strings.TrimSuffix(s, "K")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return int(v * mult)
}

func discoverSessionFiles(ctx context.Context, dir string, agent core.AgentKind, limit int) ([]core.SessionInfo, error) {
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	type candidate struct {
		path    string
		modTime time.Time
	}
	var files []candidate
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		if info, statErr := d.Info(); statErr == nil {
			files = append(files, candidate{path: p, modTime: info.ModTime()})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].modTime.After(files[j].modTime) })
	if limit > 0 && len(files) > limit {
		files = files[:limit]
	}

	out := make([]core.SessionInfo, 0, len(files))
	for _, c := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if s, ok := readSessionHeader(c.path, agent, c.modTime); ok {
			out = append(out, s)
		}
	}
	return out, nil
}

func readSessionHeader(path string, agent core.AgentKind, modTime time.Time) (core.SessionInfo, bool) {
	f, err := os.Open(path)
	if err != nil {
		return core.SessionInfo{}, false
	}
	defer f.Close()

	var info core.SessionInfo
	info.Agent = agent
	info.Mode = core.ModeHistory
	info.Status = core.TaskCompleted
	info.SessionFile = path
	info.UpdatedAt = modTime.UTC()

	const maxMetaLine = 256 << 10
	reader := bufio.NewReaderSize(f, 32<<10)
	var buf []byte
	skip := false
	for {
		part, readErr := reader.ReadSlice('\n')
		if !skip {
			if len(buf)+len(part) > maxMetaLine {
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
		if len(line) > 0 {
			var row struct {
				Type          string `json:"type"`
				ID            string `json:"id"`
				Cwd           string `json:"cwd"`
				Title         string `json:"title"`
				Name          string `json:"name"`
				Provider      string `json:"provider"`
				ModelID       string `json:"modelId"`
				Model         string `json:"model"`
				ThinkingLevel string `json:"thinkingLevel"`
			}
			if json.Unmarshal(line, &row) == nil {
				switch row.Type {
				case "session":
					if row.ID != "" {
						info.SessionID = row.ID
					}
					if row.Cwd != "" {
						info.Cwd = row.Cwd
					}
				case "title":
					if row.Title != "" {
						info.Title = cleanDisplayText(row.Title)
					}
				case "session_info":
					if row.Name != "" {
						info.Title = cleanDisplayText(row.Name)
					}
				case "model_change":
					if row.Model != "" {
						info.Model = row.Model
					} else if row.ModelID != "" {
						if row.Provider != "" {
							info.Model = row.Provider + "/" + row.ModelID
						} else {
							info.Model = row.ModelID
						}
					}
				case "thinking_level_change":
					if row.ThinkingLevel != "" {
						info.Thinking = row.ThinkingLevel
					}
				}
			}
		}
		if readErr != nil {
			break
		}
	}
	if info.SessionID == "" {
		base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		if _, after, ok := strings.Cut(base, "_"); ok && after != "" {
			info.SessionID = after
		} else {
			info.SessionID = base
		}
	}
	info.Key = core.MakeSessionKey(agent, info.SessionID)
	return info, true
}

func resolveBinary(names, extraPaths []string) (string, error) {
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p, nil
		}
	}
	for _, p := range extraPaths {
		if p == "" {
			continue
		}
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
			continue
		}
		return p, nil
	}
	return "", fs.ErrNotExist
}

func runQuickCmd(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	proclimit.ConfigureCmd(cmd)
	if env := envpath.EnvWithPrependDir(bin); env != nil {
		cmd.Env = env
	}
	return cmd.Output()
}

// cleanDisplayText strips Private Use Area glyphs (e.g. Nerd Font icons) that render as boxes in webviews.
func cleanDisplayText(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 0xE000 && r <= 0xF8FF) || (r >= 0xF0000 && r <= 0x10FFFF) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func readSessionHistory(ctx context.Context, path string, limit int) ([]core.HistoryMessage, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	const maxLine = 16 << 20
	const maxText = 12 << 10
	const maxToolOut = 6 << 10

	type parsedItem struct {
		msg        core.HistoryMessage
		callID     string
		isToolRes  bool
		resCallID  string
		resIsError bool
		resOutput  string
	}
	type historyEntry struct {
		id       string
		parentID string
		items    []parsedItem
	}

	truncateText := func(s string) string {
		if len(s) <= maxText {
			return s
		}
		end := maxText
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}
		return s[:end] + "\n… [truncated]"
	}

	reader := bufio.NewReaderSize(f, 64<<10)
	var entries []historyEntry
	hasTreeIDs := false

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
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			var rec struct {
				ID        string    `json:"id"`
				ParentID  string    `json:"parentId"`
				Timestamp time.Time `json:"timestamp"`
				Type      string    `json:"type"`
				Message   *struct {
					Role       string          `json:"role"`
					ToolCallID string          `json:"toolCallId"`
					IsError    bool            `json:"isError"`
					Content    json.RawMessage `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal([]byte(trimmed), &rec) == nil && rec.Type != "session" {
				entry := historyEntry{id: rec.ID, parentID: rec.ParentID}
				if rec.ID != "" {
					hasTreeIDs = true
				}
				if rec.Type == "message" && rec.Message != nil {
					role := rec.Message.Role
					if role == "toolResult" || role == "tool" {
						if rec.Message.ToolCallID != "" {
							entry.items = append(entry.items, parsedItem{
								isToolRes:  true,
								resCallID:  rec.Message.ToolCallID,
								resIsError: rec.Message.IsError,
								resOutput:  extractPiContentText(rec.Message.Content, maxToolOut),
							})
						}
					} else if role == "user" || role == "assistant" {
						var str string
						if json.Unmarshal(rec.Message.Content, &str) == nil {
							if t := strings.TrimSpace(str); t != "" {
								entry.items = append(entry.items, parsedItem{
									msg: core.HistoryMessage{Role: role, Text: truncateText(t), Timestamp: rec.Timestamp},
								})
							}
						} else {
							var blocks []struct {
								Type      string          `json:"type"`
								ID        string          `json:"id"`
								Text      string          `json:"text"`
								Thinking  string          `json:"thinking"`
								Name      string          `json:"name"`
								Arguments json.RawMessage `json:"arguments"`
								Input     json.RawMessage `json:"input"`
							}
							if json.Unmarshal(rec.Message.Content, &blocks) == nil {
								var textParts []string
								flushText := func() {
									if joined := strings.Join(textParts, "\n"); joined != "" {
										entry.items = append(entry.items, parsedItem{
											msg: core.HistoryMessage{Role: role, Text: truncateText(joined), Timestamp: rec.Timestamp},
										})
										textParts = nil
									}
								}
								for _, blk := range blocks {
									switch blk.Type {
									case "thinking":
										flushText()
										if t := strings.TrimSpace(blk.Thinking); t != "" {
											entry.items = append(entry.items, parsedItem{
												msg: core.HistoryMessage{Role: "thinking", Text: truncateText(t), Timestamp: rec.Timestamp},
											})
										}
									case "toolCall", "tool_use":
										flushText()
										if blk.Name != "" {
											name := blk.Name
											action := classifyPiToolAction(name)
											detail := core.SummarizeToolArgs(blk.Arguments)
											if detail == "" {
												detail = core.SummarizeToolArgs(blk.Input)
											}
											command := ""
											if action == "run" {
												rawCmd := core.ExtractRawToolArg(blk.Arguments, "command", "cmd")
												if rawCmd == "" {
													rawCmd = core.ExtractRawToolArg(blk.Input, "command", "cmd")
												}
												if rawCmd != "" {
													action, name, detail, command = core.ClassifyShellCommand(rawCmd)
												}
											}
											entry.items = append(entry.items, parsedItem{
												msg: core.HistoryMessage{
													Role:       "tool",
													ToolName:   name,
													ToolAction: action,
													Text:       truncateText(detail),
													Command:    command,
													Timestamp:  rec.Timestamp,
												},
												callID: blk.ID,
											})
										}
									case "", "text", "output_text", "input_text":
										if t := strings.TrimSpace(blk.Text); t != "" {
											textParts = append(textParts, t)
										}
									}
								}
								flushText()
							}
						}
					}
				}
				if rec.ID != "" || len(entry.items) > 0 {
					entries = append(entries, entry)
				}
			}
		}
		if readErr != nil {
			break
		}
	}

	selected := entries
	if hasTreeIDs {
		byID := make(map[string]int, len(entries))
		lastIdx := -1
		for i, e := range entries {
			if e.id != "" {
				byID[e.id] = i
				lastIdx = i
			}
		}
		if lastIdx >= 0 {
			var chain []historyEntry
			seen := make(map[string]bool)
			for idx := lastIdx; idx >= 0; {
				e := entries[idx]
				if e.id != "" {
					if seen[e.id] {
						break
					}
					seen[e.id] = true
				}
				chain = append(chain, e)
				if e.parentID == "" {
					break
				}
				nextIdx, ok := byID[e.parentID]
				if !ok {
					break
				}
				idx = nextIdx
			}
			for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
				chain[i], chain[j] = chain[j], chain[i]
			}
			selected = chain
		}
	}

	var msgs []core.HistoryMessage
	toolIdxByCallID := make(map[string]int)
	for _, e := range selected {
		for _, it := range e.items {
			if it.isToolRes {
				if idx, ok := toolIdxByCallID[it.resCallID]; ok && idx >= 0 && idx < len(msgs) {
					if it.resIsError {
						msgs[idx].IsError = true
					}
					if it.resOutput != "" {
						msgs[idx].Output = it.resOutput
					}
				}
				continue
			}
			msgs = append(msgs, it.msg)
			if it.callID != "" {
				toolIdxByCallID[it.callID] = len(msgs) - 1
			}
		}
	}
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	return msgs, nil
}

func extractPiContentText(raw json.RawMessage, maxBytes int) string {
	if len(raw) == 0 {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return core.TruncateUTF8(strings.TrimSpace(core.StripANSI(str)), maxBytes)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if t := strings.TrimSpace(b.Text); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			return core.TruncateUTF8(core.StripANSI(strings.Join(parts, "\n")), maxBytes)
		}
	}
	return ""
}
