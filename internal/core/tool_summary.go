package core

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

var toolSummaryKeys = []string{
	"command",
	"cmd",
	"path",
	"file_path",
	"filePath",
	"file",
	"target_file",
	"pattern",
	"query",
	"url",
	"description",
	"task",
	"prompt",
}

// SummarizeToolArgs extracts a compact single-line command/path summary from
// a JSON object or JSON-encoded argument string (used by Codex/Pi/OMP tool calls).
func SummarizeToolArgs(raw json.RawMessage) string {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return ""
	}
	// Codex function_call stores arguments as a JSON-encoded string.
	if b[0] == '"' {
		var inner string
		if json.Unmarshal(b, &inner) != nil {
			return ""
		}
		trimmed := strings.TrimSpace(inner)
		if trimmed == "" {
			return ""
		}
		if strings.HasPrefix(trimmed, "{") {
			b = []byte(trimmed)
		} else {
			return CompactOneLine(trimmed, 160)
		}
	}
	var obj map[string]any
	if json.Unmarshal(b, &obj) != nil || len(obj) == 0 {
		return ""
	}
	for _, k := range toolSummaryKeys {
		if v, ok := obj[k]; ok {
			if s := stringifySummaryVal(v); s != "" {
				return CompactOneLine(s, 160)
			}
		}
	}
	return ""
}

// ExtractRawToolArg extracts the full uncollapsed string value for any of the given keys
// from a JSON object or JSON-encoded argument string (preserving newlines when present).
func ExtractRawToolArg(raw json.RawMessage, keys ...string) string {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return ""
	}
	if b[0] == '"' {
		var inner string
		if json.Unmarshal(b, &inner) != nil {
			return ""
		}
		trimmed := strings.TrimSpace(inner)
		if trimmed == "" {
			return ""
		}
		if !strings.HasPrefix(trimmed, "{") {
			return trimmed
		}
		b = []byte(trimmed)
	}
	var obj map[string]any
	if json.Unmarshal(b, &obj) != nil || len(obj) == 0 {
		return ""
	}
	for _, k := range keys {
		if v, ok := obj[k]; ok {
			if s := stringifySummaryVal(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func stringifySummaryVal(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
		return strings.Join(parts, " ")
	default:
		return ""
	}
}

// CompactOneLine collapses whitespace into single spaces and truncates by rune count.
func CompactOneLine(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	if collapsed == "" {
		return ""
	}
	if maxRunes <= 0 {
		return collapsed
	}
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	return string(runes[:maxRunes-1]) + "…"
}

// TruncateUTF8 truncates s to at most maxBytes on a valid UTF-8 rune boundary.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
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

// StripANSI removes terminal CSI/OSC escape codes and normalizes CRLF to LF.
func StripANSI(s string) string {
	if strings.IndexByte(s, '\x1b') < 0 && strings.IndexByte(s, '\r') < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	for i := 0; i < n; i++ {
		c := s[i]
		if c == '\r' {
			if i+1 < n && s[i+1] == '\n' {
				continue
			}
			b.WriteByte('\n')
			continue
		}
		if c != '\x1b' {
			b.WriteByte(c)
			continue
		}
		if i+1 >= n {
			break
		}
		next := s[i+1]
		switch next {
		case '[': // CSI: ESC [ params intermediate final(0x40..0x7E)
			j := i + 2
			for j < n && (s[j] < 0x40 || s[j] > 0x7E) {
				j++
			}
			i = j
		case ']': // OSC: ESC ] ... (BEL or ESC \)
			j := i + 2
			for j < n {
				if s[j] == '\x07' {
					break
				}
				if s[j] == '\x1b' && j+1 < n && s[j+1] == '\\' {
					j++
					break
				}
				j++
			}
			i = j
		default:
			i++
		}
	}
	return b.String()
}

// ShortenPath keeps a concise trailing portion of long filesystem paths for UI summaries.
func ShortenPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	norm := strings.ReplaceAll(p, "\\", "/")
	trimmed := strings.TrimSuffix(norm, "/")
	if trimmed == "" {
		return norm
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) <= 3 && len(trimmed) <= 56 {
		return p
	}
	keep := 2
	if len(parts) >= 3 && len(parts[len(parts)-1])+len(parts[len(parts)-2])+len(parts[len(parts)-3]) <= 46 {
		keep = 3
	}
	if len(parts) > keep {
		return strings.Join(parts[len(parts)-keep:], "/")
	}
	return trimmed
}

// StripShellWrapper unwraps common shell invocations like `/bin/zsh -lc "..."`,
// `bash -c '...'`, `powershell -NoProfile -Command "..."`, or `cmd /c ...`.
func StripShellWrapper(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	tok, rest := splitFirstShellToken(s)
	if tok == "" || rest == "" {
		return s
	}
	base := strings.ToLower(baseNameAnySlash(unquoteSimple(tok)))
	if base == "env" {
		tok, rest = splitFirstShellToken(rest)
		if tok == "" || rest == "" {
			return s
		}
		base = strings.ToLower(baseNameAnySlash(unquoteSimple(tok)))
	}

	switch base {
	case "sh", "bash", "zsh", "dash", "fish", "ksh", "ash":
		cur := rest
		for cur != "" {
			flag, next := splitFirstShellToken(cur)
			if flag == "" {
				break
			}
			switch flag {
			case "-c", "-lc", "-cl", "-ic", "-ci", "-ec", "-ce", "-lec", "-lce", "-elc":
				if unwrapped := unquoteShellPayload(strings.TrimSpace(next), true); unwrapped != "" {
					return unwrapped
				}
				return s
			case "-l", "-i", "-e", "--login", "--noprofile", "--norc":
				cur = next
			case "-o":
				_, cur = splitFirstShellToken(next)
			default:
				return s
			}
		}
	case "powershell", "powershell.exe", "pwsh", "pwsh.exe":
		cur := rest
		for cur != "" {
			flag, next := splitFirstShellToken(cur)
			if flag == "" {
				break
			}
			lf := strings.ToLower(flag)
			switch lf {
			case "-c", "-command", "-encodedcommand":
				if lf == "-encodedcommand" {
					return s
				}
				if unwrapped := unquoteShellPayload(strings.TrimSpace(next), false); unwrapped != "" {
					return unwrapped
				}
				return s
			case "-noprofile", "-nologo", "-noninteractive", "-nop", "-nol":
				cur = next
			case "-executionpolicy", "-ep", "-inputformat", "-outputformat":
				_, cur = splitFirstShellToken(next)
			default:
				return s
			}
		}
	case "cmd", "cmd.exe":
		cur := rest
		for cur != "" {
			flag, next := splitFirstShellToken(cur)
			if flag == "" {
				break
			}
			switch strings.ToLower(flag) {
			case "/c":
				if unwrapped := unquoteShellPayload(strings.TrimSpace(next), false); unwrapped != "" {
					return unwrapped
				}
				return s
			case "/d", "/s", "/q", "/u", "/a":
				cur = next
			default:
				return s
			}
		}
	}
	return s
}

func baseNameAnySlash(p string) string {
	idx := strings.LastIndexAny(p, `/\`)
	if idx >= 0 {
		return p[idx+1:]
	}
	return p
}

func splitFirstShellToken(s string) (token string, rest string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ""
	}
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			return s[:i], strings.TrimSpace(s[i+1:])
		}
	}
	return s, ""
}

func unquoteSimple(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func unquoteShellPayload(s string, posix bool) string {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return s
	}
	q := s[0]
	if (q != '\'' && q != '"') || s[len(s)-1] != q {
		return s
	}
	// Verify that the opening quote closes at the very end (not `"a" && "b"`).
	if q == '\'' {
		for i := 1; i < len(s)-1; i++ {
			if s[i] == '\'' {
				return s
			}
		}
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	var b strings.Builder
	b.Grow(len(s) - 2)
	for i := 1; i < len(s)-1; i++ {
		c := s[i]
		if c == '"' {
			return s
		}
		if posix && c == '\\' && i+1 < len(s)-1 {
			next := s[i+1]
			if next == '"' || next == '\\' || next == '$' || next == '`' {
				b.WriteByte(next)
				i++
				continue
			}
		}
		b.WriteByte(c)
	}
	return strings.TrimSpace(b.String())
}

// ClassifyShellCommand unwraps shell wrappers and classifies unmistakably read-only
// exploration commands (search/read/list) separately from general command execution.
func ClassifyShellCommand(raw string) (action, toolName, summary, unwrapped string) {
	unwrapped = StripShellWrapper(raw)
	if unwrapped == "" {
		return "run", "shell", "", ""
	}
	effective := stripLeadingCd(unwrapped)
	if hasMutatingShellOp(effective) {
		return "run", "shell", CompactOneLine(unwrapped, 160), unwrapped
	}
	// Only inspect the first pipeline stage (e.g. `rg ... | head -n 40` is still a search).
	primary := firstPipelineStage(effective)
	tokens := tokenizeShell(primary)
	if len(tokens) == 0 {
		return "run", "shell", CompactOneLine(unwrapped, 160), unwrapped
	}
	cmd := strings.ToLower(baseNameAnySlash(tokens[0]))
	args := tokens[1:]
	if cmd == "git" && len(args) > 0 {
		sub := strings.ToLower(args[0])
		if sub == "grep" {
			return "search", "search", summarizeSearchTokens(args[1:], effective), unwrapped
		}
		if sub == "ls-files" {
			return "list", "list", summarizeListTokens(args[1:], effective), unwrapped
		}
		return "run", "shell", CompactOneLine(unwrapped, 160), unwrapped
	}
	switch cmd {
	case "rg", "grep", "egrep", "fgrep", "ag", "ack", "select-string":
		return "search", "search", summarizeSearchTokens(args, effective), unwrapped
	case "ls", "ll", "la", "dir", "find", "fd", "tree", "get-childitem", "gci":
		return "list", "list", summarizeListTokens(args, effective), unwrapped
	case "cat", "head", "tail", "nl", "bat", "wc", "stat", "file", "get-content", "gc":
		return "read", "read", summarizeReadTokens(cmd, args, effective), unwrapped
	case "sed":
		if isReadOnlySed(args) {
			return "read", "read", summarizeReadTokens(cmd, args, effective), unwrapped
		}
	}
	return "run", "shell", CompactOneLine(unwrapped, 160), unwrapped
}

func stripLeadingCd(s string) string {
	cur := strings.TrimSpace(s)
	tok, rest := splitFirstShellToken(cur)
	if strings.EqualFold(tok, "cd") || strings.EqualFold(tok, "set-location") {
		if idx := strings.Index(rest, "&&"); idx >= 0 {
			return strings.TrimSpace(rest[idx+2:])
		}
		if idx := strings.IndexByte(rest, ';'); idx >= 0 {
			return strings.TrimSpace(rest[idx+1:])
		}
	}
	return cur
}

func hasMutatingShellOp(s string) bool {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '\n' || c == ';' {
			return true
		}
		if c == '&' && i+1 < len(s) && s[i+1] == '&' {
			return true
		}
		if c == '|' && i+1 < len(s) && s[i+1] == '|' {
			return true
		}
		if c == '<' && i+1 < len(s) && s[i+1] == '<' {
			return true
		}
		if c == '>' {
			// Allow benign stderr redirection like `2>/dev/null` or `2>&1`.
			if i > 0 && s[i-1] == '2' {
				after := strings.TrimSpace(s[i+1:])
				if strings.HasPrefix(after, "&1") || strings.HasPrefix(after, "/dev/null") {
					continue
				}
			}
			return true
		}
	}
	return false
}

func firstPipelineStage(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '|' {
			return strings.TrimSpace(s[:i])
		}
	}
	return s
}

func tokenizeShell(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	inTok := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			if c == quote {
				quote = 0
				continue
			}
			cur.WriteByte(c)
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			inTok = true
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			if inTok {
				out = append(out, cur.String())
				cur.Reset()
				inTok = false
			}
			continue
		}
		if c == '\\' && i+1 < len(s) {
			i++
			cur.WriteByte(s[i])
			inTok = true
			continue
		}
		cur.WriteByte(c)
		inTok = true
	}
	if inTok {
		out = append(out, cur.String())
	}
	return out
}

func isReadOnlySed(args []string) bool {
	hasN := false
	for _, a := range args {
		if a == "-i" || strings.HasPrefix(a, "-i") || a == "--in-place" || strings.HasPrefix(a, "--in-place=") {
			return false
		}
		if a == "-n" || a == "--quiet" || a == "--silent" {
			hasN = true
		}
	}
	return hasN
}

func summarizeSearchTokens(args []string, fallback string) string {
	var pattern string
	var paths []string
	skipNext := false
	afterDashDash := false
	for _, a := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if !afterDashDash && a == "--" {
			afterDashDash = true
			continue
		}
		if !afterDashDash && strings.HasPrefix(a, "-") {
			switch a {
			case "-e", "-f", "--regexp", "-g", "--glob", "-t", "--type", "-T", "--type-not",
				"-A", "-B", "-C", "-m", "--max-count", "--max-depth", "--include", "--exclude", "--exclude-dir":
				if a == "-e" || a == "--regexp" {
					// Next token is pattern.
					continue
				}
				skipNext = true
			}
			continue
		}
		if pattern == "" {
			pattern = a
		} else {
			paths = append(paths, ShortenPath(a))
		}
	}
	if pattern != "" {
		if len(paths) > 0 {
			return CompactOneLine(pattern+" · "+joinTopItems(paths, 2), 140)
		}
		return CompactOneLine(pattern, 140)
	}
	return CompactOneLine(fallback, 140)
}

func summarizeReadTokens(cmd string, args []string, fallback string) string {
	var files []string
	skipNext := false
	expectSedExpr := cmd == "sed"
	for _, a := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if strings.HasPrefix(a, "-") {
			switch a {
			case "-n", "-c", "-b", "-w", "-v", "-s", "-e", "-f", "-TotalCount", "-Head", "-Tail":
				if cmd == "sed" && a == "-n" {
					continue
				}
				if cmd == "sed" && a == "-e" {
					expectSedExpr = false
					skipNext = true
					continue
				}
				if cmd == "head" || cmd == "tail" || cmd == "get-content" || cmd == "gc" {
					skipNext = true
				}
			}
			continue
		}
		if expectSedExpr {
			expectSedExpr = false
			continue
		}
		files = append(files, ShortenPath(a))
	}
	if len(files) > 0 {
		return CompactOneLine(joinTopItems(files, 3), 140)
	}
	return CompactOneLine(fallback, 140)
}

func summarizeListTokens(args []string, fallback string) string {
	var paths []string
	skipNext := false
	for _, a := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if strings.HasPrefix(a, "-") {
			switch a {
			case "-maxdepth", "-mindepth", "-name", "-iname", "-path", "-type", "-d", "--max-depth", "-e", "--extension", "-L", "-Filter":
				skipNext = true
			}
			continue
		}
		paths = append(paths, ShortenPath(a))
	}
	if len(paths) > 0 {
		return CompactOneLine(joinTopItems(paths, 2), 140)
	}
	return CompactOneLine(fallback, 140)
}

func joinTopItems(items []string, maxShow int) string {
	seen := make(map[string]bool, len(items))
	uniq := make([]string, 0, len(items))
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it == "" || seen[it] {
			continue
		}
		seen[it] = true
		uniq = append(uniq, it)
	}
	if len(uniq) == 0 {
		return ""
	}
	if len(uniq) <= maxShow {
		return strings.Join(uniq, ", ")
	}
	return strings.Join(uniq[:maxShow], ", ") + " (+" + strconv.Itoa(len(uniq)-maxShow) + ")"
}

// SummarizePatchFiles extracts modified file names from a Codex apply_patch payload.
func SummarizePatchFiles(patch string) string {
	var files []string
	for _, line := range strings.Split(patch, "\n") {
		trimmed := strings.TrimSpace(line)
		for _, prefix := range []string{"*** Update File:", "*** Add File:", "*** Delete File:", "*** Move to:"} {
			if strings.HasPrefix(trimmed, prefix) {
				p := strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
				if p != "" {
					files = append(files, ShortenPath(p))
				}
				break
			}
		}
	}
	if len(files) == 0 {
		return ""
	}
	return joinTopItems(files, 3)
}

// CleanRolloutToolOutput parses Codex rollout function_call_output / custom_tool_call_output
// payloads, stripping boilerplate headers and detecting non-zero exit codes.
func CleanRolloutToolOutput(raw json.RawMessage, maxBytes int) (output string, isError bool) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return "", false
	}
	var text string
	if b[0] == '"' {
		_ = json.Unmarshal(b, &text)
	} else if b[0] == '{' {
		var obj struct {
			Output   string `json:"output"`
			Metadata *struct {
				ExitCode *int `json:"exit_code"`
			} `json:"metadata"`
		}
		if json.Unmarshal(b, &obj) == nil {
			text = obj.Output
			if obj.Metadata != nil && obj.Metadata.ExitCode != nil && *obj.Metadata.ExitCode != 0 {
				isError = true
			}
		}
	} else if b[0] == '[' {
		var blocks []struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(b, &blocks) == nil {
			var parts []string
			for _, blk := range blocks {
				if blk.Text != "" {
					parts = append(parts, blk.Text)
				}
			}
			text = strings.Join(parts, "\n")
		}
	}
	text = StripANSI(text)
	// Strip Codex exec_command / shell_command metadata preamble when present.
	if strings.HasPrefix(text, "Chunk ID:") || strings.HasPrefix(text, "Wall time:") || strings.HasPrefix(text, "Exit code:") || strings.HasPrefix(text, "Process exited with code ") {
		if idx := strings.Index(text, "\nOutput:\n"); idx >= 0 {
			header := text[:idx]
			if parseNonZeroExitHeader(header) {
				isError = true
			}
			text = text[idx+len("\nOutput:\n"):]
		} else if parseNonZeroExitHeader(text) {
			isError = true
		}
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", isError
	}
	return TruncateUTF8(text, maxBytes), isError
}

func parseNonZeroExitHeader(header string) bool {
	for _, line := range strings.Split(header, "\n") {
		line = strings.TrimSpace(line)
		for _, prefix := range []string{"Process exited with code ", "Exit code: "} {
			if strings.HasPrefix(line, prefix) {
				numStr := strings.Fields(strings.TrimPrefix(line, prefix))
				if len(numStr) > 0 {
					if code, err := strconv.Atoi(numStr[0]); err == nil && code != 0 {
						return true
					}
				}
			}
		}
	}
	return false
}

// ShortFileList formats a slice of file paths into a compact UI summary (up to maxShow).
func ShortFileList(paths []string, maxShow int) string {
	short := make([]string, 0, len(paths))
	for _, p := range paths {
		if sp := ShortenPath(p); sp != "" {
			short = append(short, sp)
		} else if b := filepath.Base(p); b != "" && b != "." {
			short = append(short, b)
		}
	}
	return joinTopItems(short, maxShow)
}
