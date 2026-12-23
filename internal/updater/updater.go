package updater

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	DefaultRepo    = "liuyue44/Agent-Bridge"
	defaultAPIBase = "https://api.github.com"
	defaultTTL     = 6 * time.Hour
	maxZipFileSize = 256 << 20 // 256 MiB per extracted entry
	maxNotesRunes  = 2000
)

type Options struct {
	Repo           string
	CurrentVersion string
	PluginDir      string
	APIBase        string
	GOOS           string
	GOARCH         string
	HTTPClient     *http.Client
}

type CheckResult struct {
	Repo           string    `json:"repo"`
	CurrentVersion string    `json:"currentVersion"`
	LatestVersion  string    `json:"latestVersion,omitempty"`
	HasUpdate      bool      `json:"hasUpdate"`
	ReleaseURL     string    `json:"releaseUrl,omitempty"`
	AssetName      string    `json:"assetName,omitempty"`
	AssetURL       string    `json:"assetUrl,omitempty"`
	ChecksumURL    string    `json:"checksumUrl,omitempty"`
	PublishedAt    string    `json:"publishedAt,omitempty"`
	Notes          string    `json:"notes,omitempty"`
	AppliedVersion string    `json:"appliedVersion,omitempty"`
	RestartNeeded  bool      `json:"restartRequired,omitempty"`
	CheckedAt      time.Time `json:"checkedAt"`
	Error          string    `json:"error,omitempty"`
}

type ApplyResult struct {
	Updated         bool   `json:"updated"`
	FromVersion     string `json:"fromVersion"`
	ToVersion       string `json:"toVersion"`
	PluginDir       string `json:"pluginDir"`
	AssetName       string `json:"assetName,omitempty"`
	SHA256          string `json:"sha256,omitempty"`
	ChecksumChecked bool   `json:"checksumChecked,omitempty"`
	RestartRequired bool   `json:"restartRequired,omitempty"`
	Message         string `json:"message"`
}

type Manager struct {
	opts Options
	ttl  time.Duration

	mu     sync.Mutex
	cached atomic.Pointer[CheckResult]
}

func NewManager(opts Options) *Manager {
	return &Manager{
		opts: normalizeOptions(opts),
		ttl:  defaultTTL,
	}
}

func (m *Manager) Cached() *CheckResult {
	if c := m.cached.Load(); c != nil {
		cp := *c
		return &cp
	}
	return &CheckResult{
		Repo:           m.opts.Repo,
		CurrentVersion: normalizeVersion(m.opts.CurrentVersion),
	}
}

func (m *Manager) Check(ctx context.Context, force bool) *CheckResult {
	if !force {
		if c := m.cached.Load(); c != nil && c.Error == "" && time.Since(c.CheckedAt) < m.ttl {
			cp := *c
			return &cp
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !force {
		if c := m.cached.Load(); c != nil && c.Error == "" && time.Since(c.CheckedAt) < m.ttl {
			cp := *c
			return &cp
		}
	}
	prev := m.cached.Load()
	res, err := Check(ctx, m.opts)
	if err != nil {
		res = &CheckResult{
			Repo:           m.opts.Repo,
			CurrentVersion: normalizeVersion(m.opts.CurrentVersion),
			CheckedAt:      time.Now(),
			Error:          err.Error(),
		}
	}
	if prev != nil && prev.AppliedVersion != "" {
		res.AppliedVersion = prev.AppliedVersion
		res.RestartNeeded = prev.RestartNeeded
		if res.LatestVersion != "" && CompareVersions(prev.AppliedVersion, res.LatestVersion) >= 0 {
			res.HasUpdate = false
		}
	}
	m.cached.Store(res)
	cp := *res
	return &cp
}

func (m *Manager) Apply(ctx context.Context, force bool) (*ApplyResult, *CheckResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	applyRes, checkRes, err := applyWithCheck(ctx, m.opts, force)
	if checkRes != nil {
		if err == nil && applyRes != nil && applyRes.Updated {
			checkRes.AppliedVersion = applyRes.ToVersion
			checkRes.RestartNeeded = true
			checkRes.HasUpdate = false
		}
		m.cached.Store(checkRes)
	}
	return applyRes, m.Cached(), err
}

func normalizeOptions(opts Options) Options {
	if opts.Repo == "" {
		if envRepo := strings.TrimSpace(os.Getenv("AGENT_BRIDGE_UPDATE_REPO")); envRepo != "" {
			opts.Repo = envRepo
		} else {
			opts.Repo = DefaultRepo
		}
	}
	if opts.APIBase == "" {
		opts.APIBase = defaultAPIBase
	}
	opts.APIBase = strings.TrimRight(opts.APIBase, "/")
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.GOARCH == "" {
		opts.GOARCH = runtime.GOARCH
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 45 * time.Second}
	}
	return opts
}

func normalizeVersion(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")
	return v
}

// CompareVersions compares two semver-like strings (with optional leading "v").
// Returns -1 if a < b, 0 if a == b, 1 if a > b.
func CompareVersions(a, b string) int {
	aCore, aPre := splitVersion(a)
	bCore, bPre := splitVersion(b)
	n := max(len(aCore), len(bCore))
	for i := 0; i < n; i++ {
		var av, bv int
		if i < len(aCore) {
			av = aCore[i]
		}
		if i < len(bCore) {
			bv = bCore[i]
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}
	switch {
	case aPre == "" && bPre == "":
		return 0
	case aPre == "":
		return 1 // release > prerelease
	case bPre == "":
		return -1
	case aPre < bPre:
		return -1
	case aPre > bPre:
		return 1
	default:
		return 0
	}
}

func splitVersion(v string) ([]int, string) {
	v = normalizeVersion(v)
	if idx := strings.IndexByte(v, '+'); idx >= 0 {
		v = v[:idx]
	}
	pre := ""
	if idx := strings.IndexByte(v, '-'); idx >= 0 {
		pre = v[idx+1:]
		v = v[:idx]
	}
	if v == "" {
		return nil, pre
	}
	parts := strings.Split(v, ".")
	nums := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err == nil && n >= 0 {
			nums[i] = n
		}
	}
	return nums, pre
}

type githubRelease struct {
	TagName     string `json:"tag_name"`
	HTMLURL     string `json:"html_url"`
	PublishedAt string `json:"published_at"`
	Body        string `json:"body"`
	Assets      []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

func Check(ctx context.Context, opts Options) (*CheckResult, error) {
	opts = normalizeOptions(opts)
	url := fmt.Sprintf("%s/repos/%s/releases/latest", opts.APIBase, opts.Repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "antigravity-agent-bridge/"+normalizeVersion(opts.CurrentVersion))
	if tok := githubToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := opts.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request latest release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("github release api %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}

	var rel githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, fmt.Errorf("decode release metadata: %w", err)
	}

	cur := normalizeVersion(opts.CurrentVersion)
	latest := normalizeVersion(rel.TagName)
	suffix := fmt.Sprintf("-%s-%s.zip", opts.GOOS, opts.GOARCH)

	res := &CheckResult{
		Repo:           opts.Repo,
		CurrentVersion: cur,
		LatestVersion:  latest,
		HasUpdate:      latest != "" && CompareVersions(cur, latest) < 0,
		ReleaseURL:     rel.HTMLURL,
		PublishedAt:    rel.PublishedAt,
		Notes:          trimNotes(rel.Body),
		CheckedAt:      time.Now(),
	}
	for _, a := range rel.Assets {
		lower := strings.ToLower(a.Name)
		if strings.HasSuffix(lower, suffix) && res.AssetURL == "" {
			res.AssetName = a.Name
			res.AssetURL = a.BrowserDownloadURL
		} else if lower == "sha256sums.txt" {
			res.ChecksumURL = a.BrowserDownloadURL
		}
	}
	return res, nil
}

func Apply(ctx context.Context, opts Options, force bool) (*ApplyResult, error) {
	res, _, err := applyWithCheck(ctx, opts, force)
	return res, err
}

func applyWithCheck(ctx context.Context, opts Options, force bool) (*ApplyResult, *CheckResult, error) {
	opts = normalizeOptions(opts)
	checkRes, err := Check(ctx, opts)
	if err != nil {
		return nil, &CheckResult{
			Repo:           opts.Repo,
			CurrentVersion: normalizeVersion(opts.CurrentVersion),
			CheckedAt:      time.Now(),
			Error:          err.Error(),
		}, err
	}

	pluginDir, err := ResolvePluginDir(opts.PluginDir, "")
	if err != nil {
		return nil, checkRes, err
	}
	if !checkRes.HasUpdate && !force {
		CleanupOldArtifacts(pluginDir)
		return &ApplyResult{
			Updated:     false,
			FromVersion: checkRes.CurrentVersion,
			ToVersion:   checkRes.LatestVersion,
			PluginDir:   pluginDir,
			Message:     fmt.Sprintf("Already up to date (v%s).", checkRes.CurrentVersion),
		}, checkRes, nil
	}
	if checkRes.AssetURL == "" {
		return nil, checkRes, fmt.Errorf("release v%s has no asset matching -%s-%s.zip", checkRes.LatestVersion, opts.GOOS, opts.GOARCH)
	}

	tmpDir, err := os.MkdirTemp("", "agent-bridge-update-*")
	if err != nil {
		return nil, checkRes, err
	}
	defer os.RemoveAll(tmpDir)

	var expectedSHA string
	if checkRes.ChecksumURL != "" {
		sums, err := fetchText(ctx, opts.HTTPClient, checkRes.ChecksumURL, opts.CurrentVersion)
		if err != nil {
			return nil, checkRes, fmt.Errorf("download checksums: %w", err)
		}
		expectedSHA = lookupSHA256(sums, checkRes.AssetName)
		if expectedSHA == "" {
			return nil, checkRes, fmt.Errorf("checksum entry missing for %s", checkRes.AssetName)
		}
	}

	zipPath := filepath.Join(tmpDir, checkRes.AssetName)
	actualSHA, err := downloadFileWithSHA256(ctx, opts.HTTPClient, checkRes.AssetURL, zipPath, opts.CurrentVersion)
	if err != nil {
		return nil, checkRes, fmt.Errorf("download release archive: %w", err)
	}
	if expectedSHA != "" && !strings.EqualFold(actualSHA, expectedSHA) {
		return nil, checkRes, fmt.Errorf("sha256 mismatch for %s: got %s, want %s", checkRes.AssetName, actualSHA, expectedSHA)
	}

	releaseLock, _, lockErr := acquireDirLock(ctx, pluginDir, true)
	if lockErr != nil {
		return nil, checkRes, fmt.Errorf("acquire plugin update lock: %w", lockErr)
	}
	defer releaseLock()

	if err := extractPluginZip(zipPath, pluginDir); err != nil {
		return nil, checkRes, fmt.Errorf("install archive to %s: %w", pluginDir, err)
	}
	cleanupOldArtifactsLocked(pluginDir)

	return &ApplyResult{
		Updated:         true,
		FromVersion:     checkRes.CurrentVersion,
		ToVersion:       checkRes.LatestVersion,
		PluginDir:       pluginDir,
		AssetName:       checkRes.AssetName,
		SHA256:          actualSHA,
		ChecksumChecked: expectedSHA != "",
		RestartRequired: true,
		Message:         fmt.Sprintf("Updated Antigravity Agent Bridge from v%s to v%s. Toggle the plugin off/on in Antigravity Plugins to reload.", checkRes.CurrentVersion, checkRes.LatestVersion),
	}, checkRes, nil
}

// ResolvePluginDir determines the installed Antigravity plugin directory.
func ResolvePluginDir(override, exePath string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return filepath.Abs(override)
	}
	if exePath == "" {
		exePath, _ = os.Executable()
	}
	if exePath != "" {
		dir := filepath.Dir(exePath)
		if strings.EqualFold(filepath.Base(dir), "bin") {
			parent := filepath.Dir(dir)
			if _, err := os.Stat(filepath.Join(parent, "plugin.json")); err == nil {
				return parent, nil
			}
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".gemini", "config", "plugins", "antigravity-agent-bridge"), nil
}

func githubToken() string {
	for _, k := range []string{"AGENT_BRIDGE_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func trimNotes(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= maxNotesRunes {
		return s
	}
	return string([]rune(s)[:maxNotesRunes]) + "..."
}

func fetchText(ctx context.Context, client *http.Client, url, curVersion string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "antigravity-agent-bridge/"+normalizeVersion(curVersion))
	if tok := githubToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("http %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return string(b), err
}

func lookupSHA256(content, assetName string) string {
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		name = filepath.Base(name)
		if strings.EqualFold(name, assetName) {
			return strings.ToLower(fields[0])
		}
	}
	return ""
}

func downloadFileWithSHA256(ctx context.Context, client *http.Client, url, destPath, curVersion string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "antigravity-agent-bridge/"+normalizeVersion(curVersion))
	if tok := githubToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("http %d", resp.StatusCode)
	}

	f, err := os.Create(destPath)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(f, h), resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func extractPluginZip(zipPath, pluginDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()

	absDest, err := filepath.Abs(pluginDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absDest, 0o755); err != nil {
		return err
	}
	destPrefix := absDest + string(filepath.Separator)

	var extractedRelPaths []string
	for _, f := range zr.File {
		rel := filepath.Clean(strings.ReplaceAll(f.Name, "\\", "/"))
		if rel == "." || rel == "" {
			continue
		}
		if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.HasPrefix(filepath.Base(rel), ".") {
			return fmt.Errorf("unsafe archive path: %s", f.Name)
		}
		target := filepath.Join(absDest, rel)
		if target != absDest && !strings.HasPrefix(target, destPrefix) {
			return fmt.Errorf("archive path escapes target dir: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := extractSingleFile(f, rel, target); err != nil {
			return err
		}
		extractedRelPaths = append(extractedRelPaths, filepath.ToSlash(rel))
	}
	writeInstalledManifest(absDest, extractedRelPaths)
	return nil
}

func extractSingleFile(f *zip.File, rel, target string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()

	tmpFile, err := os.CreateTemp(filepath.Dir(target), ".update-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	n, err := io.Copy(tmpFile, io.LimitReader(rc, maxZipFileSize+1))
	if err != nil {
		_ = tmpFile.Close()
		return err
	}
	if n > maxZipFileSize {
		_ = tmpFile.Close()
		return fmt.Errorf("archive entry %s exceeds size limit", f.Name)
	}
	perm := f.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	if isPluginBinaryPath(rel) {
		perm |= 0o755
	}
	if err := tmpFile.Chmod(perm); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}

	if err := replaceFileAtomic(tmpPath, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func isPluginBinaryPath(rel string) bool {
	slash := filepath.ToSlash(rel)
	if !strings.HasPrefix(slash, "bin/") {
		return false
	}
	switch strings.ToLower(filepath.Ext(slash)) {
	case ".json", ".txt", ".md", ".svg":
		return false
	default:
		return true
	}
}

// replaceFileAtomic swaps tmpPath into target, falling back to a ".old" (or
// timestamped ".old.<ns>") rename so running Windows executables can be
// hot-replaced safely even across consecutive updates before a restart.
func replaceFileAtomic(tmpPath, target string) error {
	if err := os.Rename(tmpPath, target); err == nil {
		cleanupStaleBackups(target)
		return nil
	}
	oldPath := target + ".old"
	if err := os.Rename(target, oldPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		oldPath = fmt.Sprintf("%s.old.%d", target, time.Now().UnixNano())
		if err2 := os.Rename(target, oldPath); err2 != nil && !errors.Is(err2, os.ErrNotExist) {
			return err2
		}
	}
	if err := os.Rename(tmpPath, target); err != nil {
		// Best-effort rollback of the original file.
		_ = os.Rename(oldPath, target)
		return err
	}
	cleanupStaleBackups(target)
	return nil
}

func cleanupStaleBackups(target string) {
	dir := filepath.Dir(target)
	base := filepath.Base(target)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		orig, ok := parseBackupTargetName(e.Name())
		if ok && sameArtifactBaseName(orig, base) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

const manifestFileName = ".bridge-manifest.json"

func writeInstalledManifest(pluginDir string, relPaths []string) {
	if len(relPaths) == 0 {
		return
	}
	seen := make(map[string]bool, len(relPaths))
	merged := make([]string, 0, len(relPaths))
	for _, p := range loadInstalledManifest(pluginDir) {
		lp := strings.ToLower(p)
		if !seen[lp] {
			seen[lp] = true
			merged = append(merged, p)
		}
	}
	for _, p := range relPaths {
		p = filepath.ToSlash(filepath.Clean(p))
		lp := strings.ToLower(p)
		if !seen[lp] {
			seen[lp] = true
			merged = append(merged, p)
		}
	}
	b, err := json.Marshal(merged)
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(pluginDir, manifestFileName), b, 0o644)
}

func loadInstalledManifest(pluginDir string) []string {
	raw, err := os.ReadFile(filepath.Join(pluginDir, manifestFileName))
	if err != nil {
		return nil
	}
	var list []string
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	return list
}

func managedPluginTargets(pluginDir string) map[string]bool {
	known := map[string]bool{
		"plugin.json":                   true,
		"mcp_config.json":               true,
		"hooks.json":                    true,
		"bin/agent-bridge":              true,
		"bin/agent-bridge.exe":          true,
		"rules/agents.md":               true,
		"skills/agent-bridge/skill.md":  true,
	}
	for _, rel := range loadInstalledManifest(pluginDir) {
		norm := strings.ToLower(filepath.ToSlash(filepath.Clean(rel)))
		if norm != "" && norm != "." {
			known[norm] = true
		}
	}
	return known
}

// CleanupOldArtifacts acquires a non-blocking cross-process lock on pluginDir
// (skipping immediately if another process is actively updating or installing)
// and deletes unlocked hot-swap backups, orphaned staging files, and stray release zips.
func CleanupOldArtifacts(pluginDir string) {
	pluginDir = strings.TrimSpace(pluginDir)
	if pluginDir == "" {
		return
	}
	releaseLock, acquired, err := acquireDirLock(context.Background(), pluginDir, false)
	if err != nil || !acquired {
		return
	}
	defer releaseLock()
	cleanupOldArtifactsLocked(pluginDir)
}

func cleanupOldArtifactsLocked(pluginDir string) {
	cleanRoot := filepath.Clean(pluginDir)
	knownTargets := managedPluginTargets(cleanRoot)
	_ = filepath.WalkDir(cleanRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		lower := strings.ToLower(name)

		if origName, ok := parseBackupTargetName(name); ok {
			targetPath := filepath.Join(filepath.Dir(path), origName)
			relTarget, relErr := filepath.Rel(cleanRoot, targetPath)
			if relErr != nil {
				return nil
			}
			normRel := strings.ToLower(filepath.ToSlash(filepath.Clean(relTarget)))
			if !knownTargets[normRel] {
				return nil
			}
			// Never delete a backup if the live target is missing (protects rollback backups).
			if st, statErr := os.Stat(targetPath); statErr == nil && !st.IsDir() {
				_ = os.Remove(path)
			}
			return nil
		}

		// Safe under exclusive .update.lock: no concurrent Apply can own a .update-*.tmp file.
		if strings.HasPrefix(lower, ".update-") && strings.HasSuffix(lower, ".tmp") {
			_ = os.Remove(path)
			return nil
		}

		if filepath.Clean(filepath.Dir(path)) == cleanRoot && isReleaseArchiveName(lower) {
			_ = os.Remove(path)
		}
		return nil
	})
}

func sameArtifactBaseName(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func parseBackupTargetName(name string) (orig string, ok bool) {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".old") {
		base := name[:len(name)-len(".old")]
		return base, base != ""
	}
	idx := strings.LastIndex(lower, ".old.")
	if idx <= 0 {
		return "", false
	}
	suffix := lower[idx+len(".old."):]
	if len(suffix) == 0 {
		return "", false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return "", false
		}
	}
	return name[:idx], true
}

func isReleaseArchiveName(lower string) bool {
	const prefix = "antigravity-agent-bridge-"
	if !strings.HasPrefix(lower, prefix) || !strings.HasSuffix(lower, ".zip") {
		return false
	}
	for _, suffix := range []string{
		"-windows-amd64.zip",
		"-windows-arm64.zip",
		"-darwin-arm64.zip",
		"-darwin-amd64.zip",
		"-linux-amd64.zip",
		"-linux-arm64.zip",
	} {
		if strings.HasSuffix(lower, suffix) {
			ver := strings.TrimPrefix(strings.TrimSuffix(lower, suffix), prefix)
			ver = strings.TrimPrefix(ver, "v")
			return isStrictSemver(ver)
		}
	}
	return false
}

func isStrictSemver(v string) bool {
	coreVer, pre, hasPre := strings.Cut(v, "-")
	parts := strings.Split(coreVer, ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if len(p) == 0 {
			return false
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
	}
	if hasPre {
		if len(pre) == 0 {
			return false
		}
		for i := 0; i < len(pre); i++ {
			c := pre[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || c == '.') {
				return false
			}
		}
	}
	return true
}
