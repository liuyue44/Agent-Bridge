package codex

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
)

var cliVersionPattern = regexp.MustCompile(`^cli-(([0-9]+)\.([0-9]+)\.([0-9]+))(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)

type cliVersion struct {
	numbers [3]uint64
	value   string
	stable  bool
}

func parseCLIVersion(name string) (cliVersion, bool) {
	var v cliVersion
	m := cliVersionPattern.FindStringSubmatch(name)
	if m == nil {
		return v, false
	}
	for i := range v.numbers {
		n, err := strconv.ParseUint(m[i+2], 10, 64)
		if err != nil {
			return v, false
		}
		v.numbers[i] = n
	}
	v.value, v.stable = m[1], m[5] == ""
	return v, true
}

func (v cliVersion) newerThan(other cliVersion) bool {
	if v.stable != other.stable {
		return v.stable
	}
	return slices.Compare(v.numbers[:], other.numbers[:]) > 0
}

// ResolveBinary finds Codex without starting it. Version is inferred from a
// versioned install directory when available.
func ResolveBinary() (path string, version string, err error) {
	if override := os.Getenv("CODEX_CLI_PATH"); isFile(override) {
		path, err = filepath.Abs(override)
		v, _ := parseCLIVersion(filepath.Base(filepath.Dir(path)))
		return path, v.value, err
	}

	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		root := filepath.Join(local, "OpenAI", "Codex")
		entries, _ := os.ReadDir(root)
		var best cliVersion
		for _, entry := range entries {
			v, ok := parseCLIVersion(entry.Name())
			if !ok || (path != "" && !v.newerThan(best)) {
				continue
			}
			candidate := filepath.Join(root, entry.Name(), "codex.exe")
			if isFile(candidate) {
				best, path = v, candidate
			}
		}
		if path != "" {
			return path, best.value, nil
		}
	}

	for _, name := range []string{"codex", "codex.exe"} {
		if path, err := exec.LookPath(name); err == nil {
			v, _ := parseCLIVersion(filepath.Base(filepath.Dir(path)))
			return path, v.value, nil
		}
	}
	return "", "", errors.New("codex CLI not found in CODEX_CLI_PATH, LOCALAPPDATA, or PATH")
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// CodexHome returns the directory containing Codex config and sessions.
func CodexHome() string {
	if home := os.Getenv("CODEX_HOME"); home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}
