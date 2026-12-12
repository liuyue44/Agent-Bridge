package extmgr

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/antigravity/agent-bridge/internal/core"
)

//go:embed bridge-ext.ts
var templateExt string

const extFileName = "antigravity-agent-bridge.ts"

type Status struct {
	Agent     core.AgentKind `json:"agent"`
	Installed bool           `json:"installed"`
	Path      string         `json:"path"`
}

func piAgentDir(home string) string {
	if custom := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); custom != "" {
		return custom
	}
	return filepath.Join(home, ".pi", "agent")
}

func targetPath(agent core.AgentKind) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch agent {
	case core.AgentPI:
		return filepath.Join(piAgentDir(home), "extensions", extFileName), nil
	case core.AgentOMP:
		return filepath.Join(home, ".omp", "agent", "extensions", extFileName), nil
	default:
		return "", fmt.Errorf("hot extension not applicable to agent: %s", agent)
	}
}

func ListStatuses() []Status {
	out := make([]Status, 0, 2)
	for _, agent := range []core.AgentKind{core.AgentPI, core.AgentOMP} {
		p, err := targetPath(agent)
		if err != nil {
			continue
		}
		_, statErr := os.Stat(p)
		out = append(out, Status{
			Agent:     agent,
			Installed: statErr == nil,
			Path:      p,
		})
	}
	return out
}

func Install(agent core.AgentKind) (Status, error) {
	p, err := targetPath(agent)
	if err != nil {
		return Status{}, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return Status{}, err
	}
	content := strings.ReplaceAll(templateExt, "__AGENT_KIND__", string(agent))
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		return Status{}, err
	}
	return Status{Agent: agent, Installed: true, Path: p}, nil
}

func Uninstall(agent core.AgentKind) (Status, error) {
	p, err := targetPath(agent)
	if err != nil {
		return Status{}, err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return Status{}, err
	}
	return Status{Agent: agent, Installed: false, Path: p}, nil
}
