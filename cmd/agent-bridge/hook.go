package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/antigravity/agent-bridge/internal/ipc"
)

type stopHookInput struct {
	ConversationID     string `json:"conversationId"`
	TranscriptPath     string `json:"transcriptPath"`
	LastUserInput      string `json:"lastUserInput"`
	Cwd                string `json:"cwd"`
	TerminationReason  string `json:"terminationReason"`
	FullyIdle          bool   `json:"fullyIdle"`
	ContinuationActive bool   `json:"continuationActive"`
}

type stopHookOutput struct {
	Decision string `json:"decision,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type dispatchedTask struct {
	TaskID          string `json:"taskId"`
	WaitCommand     string `json:"waitCommand"`
	WaitTimeoutSec  int    `json:"waitTimeoutSec"`
	WaitUnavailable bool   `json:"waitUnavailable"`
}

func runHook(args []string) int {
	var out stopHookOutput
	if len(args) == 1 && args[0] == "stop" {
		var in stopHookInput
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, 256<<10))
		if err == nil && json.Unmarshal(raw, &in) == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			out = evaluateStopHook(in, func(endpoint string, ids []string) ([]*core.TaskRecord, error) {
				return ipc.QueryTasks(ctx, endpoint, ids)
			})
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(out)
	return 0
}

func looksLikeFireAndForget(prompt string) bool {
	prompt = strings.ToLower(prompt)
	for _, phrase := range []string{"放养", "不用等", "不要等", "别等", "fire-and-forget", "fire and forget", "don't wait", "do not wait", "no wait"} {
		if strings.Contains(prompt, phrase) {
			return true
		}
	}
	return false
}

func extractTurnDispatchedTasks(transcriptPath string) []dispatchedTask {
	f, err := os.Open(transcriptPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil
	}
	const limit = 512 << 10
	tail := make([]byte, min(size, limit))
	if _, err := f.ReadAt(tail, size-int64(len(tail))); err != nil {
		return nil
	}
	if size > limit {
		_, tail, _ = bytes.Cut(tail, []byte{'\n'})
	}

	var tasks []dispatchedTask
	for len(tail) > 0 {
		start := bytes.LastIndexByte(tail, '\n') + 1
		line := tail[start:]
		tail = tail[:max(0, start-1)]
		var step struct {
			Type    string `json:"type"`
			Content string `json:"content"`
		}
		err := json.Unmarshal(line, &step)
		if step.Type == "USER_INPUT" || step.Type == "SYSTEM_MESSAGE" {
			break
		}
		if err != nil || step.Type != "GENERIC" || !strings.Contains(step.Content, `"taskId"`) || !strings.Contains(step.Content, `"waitCommand"`) {
			continue
		}
		payload := strings.IndexByte(step.Content, '{')
		var task dispatchedTask
		if payload >= 0 && json.Unmarshal([]byte(step.Content[payload:]), &task) == nil &&
			strings.HasPrefix(task.TaskID, "tsk_") && task.WaitCommand != "" && !task.WaitUnavailable {
			tasks = append(tasks, task)
		}
	}
	slices.Reverse(tasks)
	seen := make(map[string]bool)
	unique := tasks[:0]
	for _, task := range tasks {
		if !seen[task.TaskID] {
			seen[task.TaskID] = true
			unique = append(unique, task)
		}
	}
	return unique
}

// waitSubcommandEnd locates the end index of the `wait` subcommand token
// immediately following the executable path emitted by formatWaitCommand.
func waitSubcommandEnd(command string) int {
	rest := command
	offset := 0
	if strings.HasPrefix(rest, "& ") {
		rest, offset = rest[2:], 2
	}
	var exeEnd int
	if strings.HasPrefix(rest, "'") {
		i := 1
		for i < len(rest) {
			if rest[i] == '\'' {
				if i+1 < len(rest) && rest[i+1] == '\'' {
					i += 2
					continue
				}
				if strings.HasPrefix(rest[i:], `'\''`) {
					i += 4
					continue
				}
				exeEnd = i + 1
				break
			}
			i++
		}
	} else {
		exeEnd = strings.IndexByte(rest, ' ')
	}
	if exeEnd <= 0 || !strings.HasPrefix(rest[exeEnd:], " wait") {
		return -1
	}
	end := offset + exeEnd + len(" wait")
	if end < len(command) && command[end] != ' ' {
		return -1
	}
	return end
}

// formatShellArg quotes spaces and escapes apostrophes as '' (PowerShell) or '\'' (sh).
func waitEndpoint(command string) string {
	afterWait := waitSubcommandEnd(command)
	if afterWait < 0 {
		return ipc.DefaultEndpoint()
	}
	rest := command[afterWait:]
	idx := strings.Index(rest, " --pipe ")
	if idx < 0 {
		return ipc.DefaultEndpoint()
	}
	s := rest[idx+len(" --pipe "):]
	if len(s) == 0 {
		return ipc.DefaultEndpoint()
	}
	if s[0] != '\'' {
		if end := strings.IndexByte(s, ' '); end >= 0 {
			return s[:end]
		}
		return s
	}
	var b strings.Builder
	for i := 1; i < len(s); {
		if s[i] == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				b.WriteByte('\'')
				i += 2
				continue
			}
			if strings.HasPrefix(s[i:], `'\''`) {
				b.WriteByte('\'')
				i += 4
				continue
			}
			return b.String()
		}
		b.WriteByte(s[i])
		i++
	}
	return ipc.DefaultEndpoint()
}

func evaluateStopHook(in stopHookInput, queryFn func(endpoint string, ids []string) ([]*core.TaskRecord, error)) stopHookOutput {
	if in.TerminationReason != "NO_TOOL_CALL" || !in.FullyIdle || in.ContinuationActive ||
		looksLikeFireAndForget(in.LastUserInput) || strings.TrimSpace(in.TranscriptPath) == "" {
		return stopHookOutput{}
	}
	tasks := extractTurnDispatchedTasks(in.TranscriptPath)
	if len(tasks) == 0 {
		return stopHookOutput{}
	}
	byEndpoint := make(map[string][]string)
	for _, task := range tasks {
		endpoint := waitEndpoint(task.WaitCommand)
		byEndpoint[endpoint] = append(byEndpoint[endpoint], task.TaskID)
	}
	status := make(map[string]*core.TaskRecord)
	for endpoint, ids := range byEndpoint {
		records, err := queryFn(endpoint, ids)
		if err != nil {
			continue
		}
		for _, t := range records {
			if t != nil {
				status[t.ID] = t
			}
		}
	}

	var running []dispatchedTask
	var finished []string
	for _, task := range tasks {
		t := status[task.TaskID]
		if t == nil {
			continue
		}
		switch t.Status {
		case core.TaskRunning:
			if !t.WaitAttached {
				running = append(running, task)
			}
		case core.TaskCompleted, core.TaskFailed:
			if !t.ResultDelivered {
				finished = append(finished, fmt.Sprintf("agent_get_task(task_id=%q)", t.ID))
			}
		}
	}
	if len(running) > 0 {
		commands, timeout := waitCommands(running)
		reason := fmt.Sprintf(
			"Agent Bridge does NOT auto-wake you. Run each command now via background run_command (WaitMsBeforeAsync=500, NotificationTimeoutSeconds=%d), then end your turn with no further tool calls. If the user requested fire-and-forget, explain briefly and stop instead.\n%s",
			timeout, strings.Join(commands, "\n"))
		if len(finished) > 0 {
			reason += "\nAlready finished (undelivered): also call " + strings.Join(finished, " and ") + "."
		}
		return stopHookOutput{Decision: "continue", Reason: reason}
	}
	if len(finished) > 0 {
		return stopHookOutput{Decision: "continue", Reason: "Call " + strings.Join(finished, " and ") + " now and report the results to the user."}
	}
	return stopHookOutput{}
}

func waitCommands(tasks []dispatchedTask) ([]string, int) {
	var commands []string
	byPrefix := make(map[string][]string)
	timeout := 0
	for _, task := range tasks {
		seconds := task.WaitTimeoutSec
		if seconds <= 0 {
			seconds = core.DefaultWaitTimeoutSec
		}
		timeout = max(timeout, seconds)
		prefix, ok := strings.CutSuffix(task.WaitCommand, " "+task.TaskID)
		if !ok {
			commands = append(commands, task.WaitCommand)
			continue
		}
		if len(byPrefix[prefix]) == 0 {
			commands = append(commands, prefix)
		}
		byPrefix[prefix] = append(byPrefix[prefix], task.TaskID)
	}
	for i, prefix := range commands {
		ids := byPrefix[prefix]
		if len(ids) > 0 {
			if len(ids) > 1 {
				if pos := waitSubcommandEnd(prefix); pos > 0 {
					prefix = prefix[:pos] + " --mode all" + prefix[pos:]
				}
			}
			commands[i] = prefix + " " + strings.Join(ids, " ")
		}
	}
	return commands, timeout
}
