package codex

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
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

var registryCLIPaths = readRegistryCLIPaths

// ResolveBinary finds Codex without starting it. Version is inferred from a
// versioned install directory when available.
func ResolveBinary() (path string, version string, err error) {
	// An explicitly empty value disables overrides, including the live registry.
	if env, set := os.LookupEnv("CODEX_CLI_PATH"); !set || env != "" {
		for _, candidate := range append(registryCLIPaths(), env) {
			if override := expandTilde(candidate); isFile(override) {
				path, err = filepath.Abs(override)
				v, _ := parseCLIVersion(filepath.Base(filepath.Dir(path)))
				return path, v.value, err
			}
		}
	}

	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		if p, v := resolveVersionedCLI(filepath.Join(local, "OpenAI", "Codex"), "codex.exe"); p != "" {
			return p, v, nil
		}
	}

	names := []string{"codex"}
	if runtime.GOOS == "windows" {
		names = []string{"codex", "codex.exe"}
	}
	for _, name := range names {
		if path, err := exec.LookPath(name); err == nil {
			v, _ := parseCLIVersion(filepath.Base(filepath.Dir(path)))
			return path, v.value, nil
		}
	}

	if runtime.GOOS == "darwin" {
		if p, v := resolveDarwinCodex(); p != "" {
			return p, v, nil
		}
	}
	if runtime.GOOS == "linux" {
		if p, v := resolveLinuxCodex(); p != "" {
			return p, v, nil
		}
	}

	return "", "", errors.New("codex CLI not found in CODEX_CLI_PATH, standard install locations, or PATH")
}

func resolveVersionedCLI(root, binName string) (path string, version string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", ""
	}
	var best cliVersion
	for _, entry := range entries {
		v, ok := parseCLIVersion(entry.Name())
		if !ok || (path != "" && !v.newerThan(best)) {
			continue
		}
		candidate := filepath.Join(root, entry.Name(), binName)
		if isFile(candidate) {
			best, path = v, candidate
		}
	}
	return path, best.value
}

func resolveDarwinCodex() (string, string) {
	home, _ := os.UserHomeDir()
	if home != "" {
		if p, v := resolveVersionedCLI(filepath.Join(home, "Library", "Application Support", "OpenAI", "Codex"), "codex"); p != "" {
			return p, v
		}
	}

	candidates := []string{
		"/Applications/Codex.app/Contents/Resources/codex",
		"/Applications/Codex.app/Contents/MacOS/codex",
	}
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, "Applications", "Codex.app", "Contents", "Resources", "codex"),
			filepath.Join(home, "Applications", "Codex.app", "Contents", "MacOS", "codex"),
		)
	}
	for _, c := range candidates {
		if isExecutableFile(c) {
			return c, ""
		}
	}
	return "", ""
}

func resolveLinuxCodex() (string, string) {
	home, _ := os.UserHomeDir()
	var candidates []string
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".codex", "bin", "codex"),
			filepath.Join(home, ".local", "bin", "codex"),
			filepath.Join(home, ".npm-global", "bin", "codex"),
			filepath.Join(home, ".npm", "bin", "codex"),
			filepath.Join(home, ".local", "share", "pnpm", "codex"),
			filepath.Join(home, ".volta", "bin", "codex"),
			filepath.Join(home, ".bun", "bin", "codex"),
			filepath.Join(home, ".linuxbrew", "bin", "codex"),
		)
	}
	candidates = append(candidates,
		"/home/linuxbrew/.linuxbrew/bin/codex",
		"/usr/local/bin/codex",
	)
	for _, c := range candidates {
		if isExecutableFile(c) {
			v, _ := parseCLIVersion(filepath.Base(filepath.Dir(c)))
			return c, v.value
		}
	}
	return "", ""
}

func isFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func isExecutableFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}

// CodexHome returns the directory containing Codex config and sessions.
func CodexHome() string {
	if home := expandTilde(os.Getenv("CODEX_HOME")); home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}
