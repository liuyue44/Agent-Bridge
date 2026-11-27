package ui

import (
	_ "embed"
	"os"
)

//go:embed dist/index.html
var embeddedHTML string

// HTML returns the single-file MCP App HTML document.
// Set AGENT_BRIDGE_UI_HTML during development to hot-reload from disk without rebuilding.
func HTML() string {
	if p := os.Getenv("AGENT_BRIDGE_UI_HTML"); p != "" {
		if raw, err := os.ReadFile(p); err == nil && len(raw) > 0 {
			return string(raw)
		}
	}
	return embeddedHTML
}
