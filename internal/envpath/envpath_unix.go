//go:build !windows

package envpath

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	pathMarker   = "__AGB_PATH__"
	probeTimeout = 1200 * time.Millisecond
)

var once sync.Once

// Ensure hydrates PATH once for GUI-launched macOS/Unix processes whose
// inherited PATH lacks Homebrew, NVM, Volta, Bun, pnpm, or login-shell entries.
// Existing PATH entries stay first so explicit CLI/test overrides remain intact.
func Ensure() {
	once.Do(func() {
		home, _ := os.UserHomeDir()
		existing := os.Getenv("PATH")

		var shellDirs []string
		if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
			shellDirs = probeLoginShellPath()
		}
		staticDirs := existingUserToolDirs(home)
		merged := mergePathEntries(existing, shellDirs, staticDirs)
		if merged != "" && merged != existing {
			_ = os.Setenv("PATH", merged)
		}
	})
}

// EnvWithPrependDir returns a subprocess environment with filepath.Dir(binPath)
// placed first in PATH so shebangs like `#!/usr/bin/env node` resolve the runtime
// paired with that specific CLI installation (e.g. multi-version NVM setups).
// Returns nil when no change is needed so callers can leave cmd.Env unset.
func EnvWithPrependDir(binPath string) []string {
	dir := filepath.Dir(strings.TrimSpace(binPath))
	if dir == "" || dir == "." || !filepath.IsAbs(dir) {
		return nil
	}
	return envWithPrependDir(os.Environ(), dir)
}

func envWithPrependDir(baseEnv []string, dir string) []string {
	cleanDir := filepath.Clean(dir)
	pathIdx := -1
	var curPath string
	for i, kv := range baseEnv {
		if strings.HasPrefix(kv, "PATH=") {
			pathIdx = i
			curPath = kv[len("PATH="):]
			break
		}
	}
	if parts := filepath.SplitList(curPath); len(parts) > 0 && filepath.Clean(parts[0]) == cleanDir {
		return nil
	}

	seen := map[string]struct{}{cleanDir: {}}
	outParts := []string{cleanDir}
	for _, p := range filepath.SplitList(curPath) {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		cp := filepath.Clean(p)
		if _, ok := seen[cp]; ok {
			continue
		}
		seen[cp] = struct{}{}
		outParts = append(outParts, cp)
	}
	nextPath := "PATH=" + strings.Join(outParts, string(os.PathListSeparator))

	env := make([]string, len(baseEnv), len(baseEnv)+1)
	copy(env, baseEnv)
	if pathIdx >= 0 {
		env[pathIdx] = nextPath
	} else {
		env = append(env, nextPath)
	}
	return env
}

func probeLoginShellPath() []string {
	shell, args := buildShellProbeArgs(strings.TrimSpace(os.Getenv("SHELL")))
	if shell == "" {
		return nil
	}
	if _, err := os.Stat(shell); err != nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()

	// Use a non-interactive login shell (-lc) so /etc/zprofile and ~/.zprofile
	// (e.g. Homebrew shellenv) load quickly without blocking on interactive prompts.
	cmd := exec.CommandContext(ctx, shell, args...)
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 300 * time.Millisecond
	if origCancel := cmd.Cancel; origCancel != nil {
		cmd.Cancel = func() error {
			if cmd.Process != nil && cmd.Process.Pid > 1 {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			return origCancel()
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	extracted, ok := extractMarkedPath(out)
	if !ok || extracted == "" {
		return nil
	}
	return filepath.SplitList(extracted)
}

func buildShellProbeArgs(shell string) (string, []string) {
	return buildShellProbeArgsForOS(shell, runtime.GOOS)
}

func defaultPOSIXShell(goos string) string {
	if goos == "darwin" {
		return "/bin/zsh"
	}
	for _, sh := range []string{"/bin/bash", "/usr/bin/bash"} {
		if _, err := os.Stat(sh); err == nil {
			return sh
		}
	}
	return "/bin/sh"
}

func buildShellProbeArgsForOS(shell, goos string) (string, []string) {
	if shell == "" {
		shell = defaultPOSIXShell(goos)
	}
	posixCmd := `printf '\n` + pathMarker + `%s` + pathMarker + `\n' "$PATH"`
	switch strings.ToLower(filepath.Base(shell)) {
	case "fish":
		// fish stores $PATH as a space-separated list; join with ':' for filepath.SplitList.
		return shell, []string{"-lc", `printf '\n` + pathMarker + `%s` + pathMarker + `\n' (string join : $PATH)`}
	case "zsh", "bash", "sh", "ksh", "dash":
		return shell, []string{"-lc", posixCmd}
	default:
		// Non-POSIX shells (e.g. nu, tcsh, csh) use incompatible syntax; fall back to the OS POSIX shell.
		return defaultPOSIXShell(goos), []string{"-lc", posixCmd}
	}
}

func extractMarkedPath(out []byte) (string, bool) {
	s := string(bytes.TrimSpace(out))
	_, after, ok := strings.Cut(s, pathMarker)
	if !ok {
		return "", false
	}
	val, _, ok := strings.Cut(after, pathMarker)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(val), true
}

func existingUserToolDirs(home string) []string {
	var candidates []string
	if home != "" {
		candidates = append(candidates, discoverNVMBinDirs(home)...)
		candidates = append(candidates,
			filepath.Join(home, ".volta", "bin"),
			filepath.Join(home, ".fnm", "current", "bin"),
			filepath.Join(home, "Library", "Application Support", "fnm", "current", "bin"),
			filepath.Join(home, ".local", "share", "fnm", "current", "bin"),
			filepath.Join(home, ".asdf", "shims"),
			filepath.Join(home, ".mise", "shims"),
			filepath.Join(home, ".local", "share", "mise", "shims"),
			filepath.Join(home, ".bun", "bin"),
			filepath.Join(home, "Library", "pnpm"),
			filepath.Join(home, ".local", "share", "pnpm"),
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, ".npm", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".omp", "bin"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, "go", "bin"),
			filepath.Join(home, ".linuxbrew", "bin"),
			filepath.Join(home, ".linuxbrew", "sbin"),
		)
	}
	candidates = append(candidates,
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/home/linuxbrew/.linuxbrew/bin",
		"/home/linuxbrew/.linuxbrew/sbin",
		"/usr/local/bin",
		"/usr/local/sbin",
		"/snap/bin",
	)

	out := make([]string, 0, len(candidates))
	for _, dir := range candidates {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			out = append(out, dir)
		}
	}
	return out
}

// discoverNVMBinDirs scans $NVM_DIR/versions/node (or ~/.nvm/versions/node) so
// nvm-installed CLIs like codex/pi work even when nvm is only sourced in ~/.zshrc.
func discoverNVMBinDirs(home string) []string {
	nvmDir := strings.TrimSpace(os.Getenv("NVM_DIR"))
	if nvmDir == "" {
		nvmDir = filepath.Join(home, ".nvm")
	}

	var ordered []string
	if cur := filepath.Join(nvmDir, "current", "bin"); isDir(cur) {
		ordered = append(ordered, cur)
	}

	versionsRoot := filepath.Join(nvmDir, "versions", "node")
	entries, err := os.ReadDir(versionsRoot)
	if err != nil || len(entries) == 0 {
		return ordered
	}

	type nodeVer struct {
		name string
		nums [3]uint64
		bin  string
	}
	var vers []nodeVer
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		binDir := filepath.Join(versionsRoot, e.Name(), "bin")
		if !isDir(binDir) {
			continue
		}
		vers = append(vers, nodeVer{
			name: e.Name(),
			nums: parseSemverPrefix(e.Name()),
			bin:  binDir,
		})
	}
	if len(vers) == 0 {
		return ordered
	}

	sort.Slice(vers, func(i, j int) bool {
		if cmp := slices.Compare(vers[i].nums[:], vers[j].nums[:]); cmp != 0 {
			return cmp > 0
		}
		return vers[i].name > vers[j].name
	})

	// Prioritize nvm's configured default alias when it resolves to an installed version.
	if defAlias := readNVMDefaultAlias(nvmDir); defAlias != "" {
		for _, v := range vers {
			if matchesNVMAlias(v.name, defAlias) {
				ordered = append(ordered, v.bin)
				break
			}
		}
	}
	for _, v := range vers {
		ordered = append(ordered, v.bin)
	}
	return ordered
}

func readNVMDefaultAlias(nvmDir string) string {
	raw, err := os.ReadFile(filepath.Join(nvmDir, "alias", "default"))
	if err != nil {
		return ""
	}
	alias := strings.TrimSpace(string(raw))
	// Follow one hop for named aliases (e.g. "lts/*" -> alias/lts/*).
	if alias != "" && !strings.HasPrefix(alias, "v") && (alias[0] < '0' || alias[0] > '9') {
		if nested, err := os.ReadFile(filepath.Join(nvmDir, "alias", filepath.FromSlash(alias))); err == nil {
			if v := strings.TrimSpace(string(nested)); v != "" {
				return v
			}
		}
	}
	return alias
}

func matchesNVMAlias(verName, alias string) bool {
	vn := strings.TrimPrefix(strings.TrimSpace(verName), "v")
	al := strings.TrimPrefix(strings.TrimSpace(alias), "v")
	if al == "" {
		return false
	}
	return vn == al || strings.HasPrefix(vn, al+".")
}

func parseSemverPrefix(s string) [3]uint64 {
	var out [3]uint64
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	parts := strings.SplitN(s, ".", 4)
	for i := 0; i < 3 && i < len(parts); i++ {
		numStr := parts[i]
		if cut := strings.IndexAny(numStr, "-+"); cut >= 0 {
			numStr = numStr[:cut]
		}
		if n, err := strconv.ParseUint(numStr, 10, 64); err == nil {
			out[i] = n
		}
	}
	return out
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func isMinimalSystemPath(raw string) bool {
	parts := filepath.SplitList(raw)
	if len(parts) == 0 {
		return true
	}
	for _, p := range parts {
		switch filepath.Clean(strings.TrimSpace(p)) {
		case "", ".", "/usr/bin", "/bin", "/usr/sbin", "/sbin", "/Library/Apple/usr/bin":
		default:
			return false
		}
	}
	return true
}

func mergePathEntries(existing string, groups ...[]string) string {
	seen := make(map[string]struct{}, 24)
	out := make([]string, 0, 24)

	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}

	existingDirs := filepath.SplitList(existing)
	if isMinimalSystemPath(existing) {
		// GUI-launched macOS apps receive a stripped /usr/bin:/bin PATH; put user
		// toolchains (login shell, NVM, Homebrew) ahead of system defaults just like Terminal.
		for _, group := range groups {
			for _, dir := range group {
				add(dir)
			}
		}
		for _, dir := range existingDirs {
			add(dir)
		}
	} else {
		for _, dir := range existingDirs {
			add(dir)
		}
		for _, group := range groups {
			for _, dir := range group {
				add(dir)
			}
		}
	}
	return strings.Join(out, string(os.PathListSeparator))
}
