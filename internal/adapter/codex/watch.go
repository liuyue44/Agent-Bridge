package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/fsnotify/fsnotify"
)

const maxRolloutLineBytes = 4 << 20

// WatchRolloutTurn watches a Codex rollout JSONL file from startOffset using
// OS-native events (ReadDirectoryChangesW on Windows, kqueue/inotify elsewhere)
// and resolves when task_complete or turn_aborted arrives.
func WatchRolloutTurn(ctx context.Context, path string, startOffset int64, threadID string, emit core.EmitFunc) (string, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return "", err
	}
	defer watcher.Close()

	dir := filepath.Dir(path)
	base := filepath.Base(path)
	if err := watcher.Add(dir); err != nil {
		return "", err
	}
	// On macOS kqueue, watching a directory alone does not report append writes
	// to an existing file; watch the file itself too when it exists.
	fileWatched := watcher.Add(path) == nil

	offset := startOffset
	reader := bufio.NewReaderSize(nil, 64<<10)
	var pending []byte
	var skipping bool
	var lastAssistant string
	toolByCallID := make(map[string]string)

	drain := func() (string, bool, error) {
		f, err := os.Open(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", false, nil
			}
			return "", false, err
		}
		defer f.Close()

		info, err := f.Stat()
		if err != nil || info.Size() <= offset {
			return "", false, nil
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return "", false, err
		}
		reader.Reset(io.LimitReader(f, info.Size()-offset))

		for {
			if err := ctx.Err(); err != nil {
				return lastAssistant, true, err
			}
			line, readErr := reader.ReadSlice('\n')
			offset += int64(len(line))
			if !skipping {
				switch {
				case len(line) > maxRolloutLineBytes-len(pending):
					pending, skipping = nil, true
				case len(pending) > 0 || readErr != nil:
					pending = append(pending, line...)
					line = pending
				}
			}
			switch readErr {
			case bufio.ErrBufferFull:
				continue
			case io.EOF:
				return "", false, nil
			case nil:
				// Only complete lines can be parsed; resume after oversized records.
			default:
				return "", false, readErr
			}
			if skipping {
				skipping = false
				continue
			}
			pending = nil
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			text, done, err := handleRolloutLine(line, threadID, &lastAssistant, toolByCallID, emit)
			if err != nil {
				return lastAssistant, true, err
			}
			if done {
				if text == "" {
					text = lastAssistant
				}
				return text, true, nil
			}
		}
	}

	if text, done, err := drain(); done || err != nil {
		return text, err
	}

	// Light fallback ticker handles Windows buffered-write notification delays without polling loops.
	ticker := time.NewTicker(1500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return lastAssistant, ctx.Err()
		case ev, ok := <-watcher.Events:
			if !ok {
				return lastAssistant, errors.New("rollout watcher closed")
			}
			if filepath.Base(ev.Name) != base {
				continue
			}
			if !fileWatched {
				fileWatched = watcher.Add(path) == nil
			}
			if text, done, err := drain(); done || err != nil {
				return text, err
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return lastAssistant, errors.New("rollout watcher error channel closed")
			}
			return lastAssistant, err
		case <-ticker.C:
			if text, done, err := drain(); done || err != nil {
				return text, err
			}
		}
	}
}

func handleRolloutLine(line []byte, threadID string, lastAssistant *string, toolByCallID map[string]string, emit core.EmitFunc) (string, bool, error) {
	var rec struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if json.Unmarshal(line, &rec) != nil {
		return "", false, nil
	}

	switch rec.Type {
	case "event_msg":
		var p struct {
			Type             string `json:"type"`
			Message          string `json:"message"`
			Text             string `json:"text"`
			LastAgentMessage string `json:"last_agent_message"`
			CallID           string `json:"call_id"`
			Reason           string `json:"reason"`
		}
		if json.Unmarshal(rec.Payload, &p) != nil {
			return "", false, nil
		}
		switch p.Type {
		case "agent_reasoning":
			if t := firstNonEmpty(p.Text, p.Message); t != "" && emit != nil {
				emit(core.Event{Kind: core.EventThinking, SessionID: threadID, Text: t})
			}
		case "agent_message", "item_completed":
			if t := firstNonEmpty(p.Message, p.Text); t != "" {
				*lastAssistant = t
				if emit != nil {
					emit(core.Event{Kind: core.EventMessage, SessionID: threadID, Role: "assistant", Text: t})
				}
			}
		case "exec_command_begin", "tool_call":
			if emit != nil {
				emit(core.Event{Kind: core.EventToolStart, SessionID: threadID, ToolName: "shell", ToolCallID: p.CallID})
			}
		case "exec_command_end", "tool_result":
			if emit != nil {
				emit(core.Event{Kind: core.EventToolEnd, SessionID: threadID, ToolName: "shell", ToolCallID: p.CallID})
			}
		case "task_complete":
			final := firstNonEmpty(p.LastAgentMessage, *lastAssistant)
			return final, true, nil
		case "turn_aborted", "error":
			msg := firstNonEmpty(p.Message, p.Reason, p.Type)
			return "", true, errors.New(msg)
		}

	case "response_item":
		var p struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Name      string          `json:"name"`
			CallID    string          `json:"call_id"`
			Arguments json.RawMessage `json:"arguments"`
			Input     json.RawMessage `json:"input"`
			Output    json.RawMessage `json:"output"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(rec.Payload, &p) != nil {
			return "", false, nil
		}
		switch p.Type {
		case "message":
			if p.Role == "assistant" {
				var parts []string
				for _, c := range p.Content {
					if c.Text != "" {
						parts = append(parts, c.Text)
					}
				}
				if t := strings.Join(parts, "\n"); t != "" {
					*lastAssistant = t
					if emit != nil {
						emit(core.Event{Kind: core.EventMessage, SessionID: threadID, Role: "assistant", Text: t})
					}
				}
			}
		case "function_call", "custom_tool_call":
			if p.Name != "" {
				hm := buildRolloutToolHistory(p.Name, p.Arguments, p.Input, time.Time{}, appToolOutputCap)
				if p.CallID != "" && toolByCallID != nil {
					toolByCallID[p.CallID] = hm.ToolName
				}
				if emit != nil {
					emit(core.Event{
						Kind:       core.EventToolStart,
						SessionID:  threadID,
						ToolName:   hm.ToolName,
						ToolAction: hm.ToolAction,
						ToolCallID: p.CallID,
						Text:       hm.Text,
						Command:    hm.Command,
						Output:     hm.Output,
					})
				}
			}
		case "function_call_output", "custom_tool_call_output":
			if emit != nil {
				toolName := p.Name
				if toolName == "" && p.CallID != "" && toolByCallID != nil {
					toolName = toolByCallID[p.CallID]
				}
				out, isErr := core.CleanRolloutToolOutputForTool(toolName, p.Output, appToolOutputCap)
				emit(core.Event{
					Kind:       core.EventToolEnd,
					SessionID:  threadID,
					ToolName:   toolName,
					ToolCallID: p.CallID,
					Output:     out,
					IsError:    isErr,
				})
			}
		}
	}
	return "", false, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
