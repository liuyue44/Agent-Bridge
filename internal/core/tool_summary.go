package core

import (
	"bytes"
	"encoding/json"
	"strings"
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
			return compactOneLine(trimmed, 160)
		}
	}
	var obj map[string]any
	if json.Unmarshal(b, &obj) != nil || len(obj) == 0 {
		return ""
	}
	for _, k := range toolSummaryKeys {
		if v, ok := obj[k]; ok {
			if s := stringifySummaryVal(v); s != "" {
				return compactOneLine(s, 160)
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

func compactOneLine(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	if collapsed == "" {
		return ""
	}
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	return string(runes[:maxRunes-1]) + "…"
}
