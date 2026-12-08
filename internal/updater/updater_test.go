package updater

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.2.1", "0.2.2", -1},
		{"v0.2.2", "0.2.2", 0},
		{"0.2.10", "0.2.2", 1},
		{"v1.0.0", "0.9.9", 1},
		{"0.2.2-rc1", "0.2.2", -1},
		{"0.2.2", "0.2.2-beta", 1},
	}
	for _, tc := range cases {
		if got := CompareVersions(tc.a, tc.b); got != tc.want {
			t.Fatalf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func buildTestZip(t *testing.T, files map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestCheckAndApplyEndToEnd(t *testing.T) {
	assetName := "antigravity-agent-bridge-v0.3.0-windows-amd64.zip"
	zipBytes, zipSHA := buildTestZip(t, map[string]string{
		"plugin.json":          `{"name":"antigravity-agent-bridge","version":"0.3.0"}`,
		"bin/agent-bridge.exe": "NEW_BINARY_PAYLOAD",
		"rules/AGENTS.md":      "# updated rules",
	})
	badChecksum := false

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/test/repo/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":     "v0.3.0",
				"html_url":     "https://github.com/test/repo/releases/tag/v0.3.0",
				"published_at": "2026-12-06T12:00:00Z",
				"body":         "Release notes",
				"assets": []map[string]any{
					{"name": assetName, "browser_download_url": srv.URL + "/dl/" + assetName},
					{"name": "SHA256SUMS.txt", "browser_download_url": srv.URL + "/dl/SHA256SUMS.txt"},
				},
			})
		case "/dl/" + assetName:
			_, _ = w.Write(zipBytes)
		case "/dl/SHA256SUMS.txt":
			sum := zipSHA
			if badChecksum {
				sum = strings.Repeat("0", 64)
			}
			_, _ = w.Write([]byte(sum + "  " + assetName + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pluginDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(pluginDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "bin", "agent-bridge.exe"), []byte("OLD_BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}

	opts := Options{
		Repo:           "test/repo",
		CurrentVersion: "0.2.2",
		PluginDir:      pluginDir,
		APIBase:        srv.URL,
		GOOS:           "windows",
		GOARCH:         "amd64",
		HTTPClient:     srv.Client(),
	}

	// 1. Check detects update.
	chk, err := Check(context.Background(), opts)
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if !chk.HasUpdate || chk.LatestVersion != "0.3.0" || chk.AssetName != assetName {
		t.Fatalf("unexpected CheckResult: %+v", chk)
	}

	// 2. Checksum mismatch aborts before overwriting files.
	badChecksum = true
	if _, err := Apply(context.Background(), opts, false); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}
	gotOld, _ := os.ReadFile(filepath.Join(pluginDir, "bin", "agent-bridge.exe"))
	if string(gotOld) != "OLD_BINARY" {
		t.Fatalf("existing binary modified despite checksum failure")
	}

	// 3. Valid checksum applies update cleanly.
	badChecksum = false
	mgr := NewManager(opts)
	applied, cached, err := mgr.Apply(context.Background(), false)
	if err != nil {
		t.Fatalf("Apply error: %v", err)
	}
	if !applied.Updated || !applied.ChecksumChecked || applied.ToVersion != "0.3.0" || applied.SHA256 != zipSHA {
		t.Fatalf("unexpected ApplyResult: %+v", applied)
	}
	if cached.HasUpdate || !cached.RestartNeeded || cached.AppliedVersion != "0.3.0" {
		t.Fatalf("unexpected cached state after apply: %+v", cached)
	}
	gotNew, _ := os.ReadFile(filepath.Join(pluginDir, "bin", "agent-bridge.exe"))
	if string(gotNew) != "NEW_BINARY_PAYLOAD" {
		t.Fatalf("expected updated binary, got %q", string(gotNew))
	}
	gotRules, _ := os.ReadFile(filepath.Join(pluginDir, "rules", "AGENTS.md"))
	if string(gotRules) != "# updated rules" {
		t.Fatalf("expected updated rules, got %q", string(gotRules))
	}
}

func TestExtractRejectsZipSlip(t *testing.T) {
	zipBytes, _ := buildTestZip(t, map[string]string{
		"../evil.txt": "pwned",
	})
	zipPath := filepath.Join(t.TempDir(), "bad.zip")
	if err := os.WriteFile(zipPath, zipBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := extractPluginZip(zipPath, t.TempDir()); err == nil {
		t.Fatal("expected zip-slip archive to be rejected")
	}
}

func TestDarwinAssetMatchingAndExecutableBit(t *testing.T) {
	assetName := "antigravity-agent-bridge-v0.3.0-darwin-arm64.zip"
	zipBytes, zipSHA := buildTestZip(t, map[string]string{
		"plugin.json":      `{"name":"antigravity-agent-bridge","version":"0.3.0"}`,
		"mcp_config.json":  `{"mcpServers":{"bridge":{"command":"bin/agent-bridge","args":["serve-mcp","--data-dir=${PLUGIN_DATA}"]}}}`,
		"bin/agent-bridge": "#!/bin/sh\necho ok\n",
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/test/repo/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.3.0",
				"assets": []map[string]any{
					{"name": "antigravity-agent-bridge-v0.3.0-windows-amd64.zip", "browser_download_url": srv.URL + "/dl/win.zip"},
					{"name": assetName, "browser_download_url": srv.URL + "/dl/" + assetName},
					{"name": "SHA256SUMS.txt", "browser_download_url": srv.URL + "/dl/SHA256SUMS.txt"},
				},
			})
		case "/dl/" + assetName:
			_, _ = w.Write(zipBytes)
		case "/dl/SHA256SUMS.txt":
			_, _ = w.Write([]byte(zipSHA + "  " + assetName + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pluginDir := t.TempDir()
	opts := Options{
		Repo:           "test/repo",
		CurrentVersion: "0.2.2",
		PluginDir:      pluginDir,
		APIBase:        srv.URL,
		GOOS:           "darwin",
		GOARCH:         "arm64",
		HTTPClient:     srv.Client(),
	}

	res, err := Apply(context.Background(), opts, false)
	if err != nil {
		t.Fatalf("Apply darwin asset: %v", err)
	}
	if !res.Updated || res.AssetName != assetName {
		t.Fatalf("unexpected darwin ApplyResult: %+v", res)
	}

	binPath := filepath.Join(pluginDir, "bin", "agent-bridge")
	info, err := os.Stat(binPath)
	if err != nil {
		t.Fatalf("stat extracted darwin binary: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected executable bit on %s, got mode %o", binPath, info.Mode().Perm())
	}
}

func TestLinuxAssetMatchingAndExecutableBit(t *testing.T) {
	assetName := "antigravity-agent-bridge-v0.3.6-linux-amd64.zip"
	zipBytes, zipSHA := buildTestZip(t, map[string]string{
		"plugin.json":      `{"name":"antigravity-agent-bridge","version":"0.3.6"}`,
		"mcp_config.json":  `{"mcpServers":{"bridge":{"command":"bin/agent-bridge","args":["serve-mcp","--data-dir=${PLUGIN_DATA}"]}}}`,
		"bin/agent-bridge": "#!/bin/sh\necho ok\n",
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/test/repo/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.3.6",
				"assets": []map[string]any{
					{"name": "antigravity-agent-bridge-v0.3.6-windows-amd64.zip", "browser_download_url": srv.URL + "/dl/win.zip"},
					{"name": "antigravity-agent-bridge-v0.3.6-darwin-arm64.zip", "browser_download_url": srv.URL + "/dl/mac.zip"},
					{"name": assetName, "browser_download_url": srv.URL + "/dl/" + assetName},
					{"name": "SHA256SUMS.txt", "browser_download_url": srv.URL + "/dl/SHA256SUMS.txt"},
				},
			})
		case "/dl/" + assetName:
			_, _ = w.Write(zipBytes)
		case "/dl/SHA256SUMS.txt":
			_, _ = w.Write([]byte(zipSHA + "  " + assetName + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pluginDir := t.TempDir()
	opts := Options{
		Repo:           "test/repo",
		CurrentVersion: "0.3.5",
		PluginDir:      pluginDir,
		APIBase:        srv.URL,
		GOOS:           "linux",
		GOARCH:         "amd64",
		HTTPClient:     srv.Client(),
	}

	res, err := Apply(context.Background(), opts, false)
	if err != nil {
		t.Fatalf("Apply linux asset: %v", err)
	}
	if !res.Updated || res.AssetName != assetName {
		t.Fatalf("unexpected linux ApplyResult: %+v", res)
	}

	binPath := filepath.Join(pluginDir, "bin", "agent-bridge")
	info, err := os.Stat(binPath)
	if err != nil {
		t.Fatalf("stat extracted linux binary: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected executable bit on %s, got mode %o", binPath, info.Mode().Perm())
	}
}

func TestCleanupOldArtifacts(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	rulesDir := filepath.Join(dir, "rules")
	notesDir := filepath.Join(dir, "custom")
	for _, d := range []string{binDir, rulesDir, notesDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	staleTmp := filepath.Join(binDir, ".update-crashed.tmp")
	keep := []string{
		filepath.Join(dir, "plugin.json"),
		filepath.Join(binDir, "agent-bridge.exe"),
		filepath.Join(binDir, "agent-bridge.exe.old-notes"),
		filepath.Join(binDir, "missing-target.exe.old"), // target absent -> preserve rollback backup
		filepath.Join(rulesDir, "AGENTS.md"),
		filepath.Join(rulesDir, "notes.md"),
		filepath.Join(rulesDir, "notes.md.old"), // non-manifest user file -> must not be deleted
		filepath.Join(rulesDir, "scaffold.old.md"),
		filepath.Join(notesDir, "notes.old"),
		filepath.Join(dir, "antigravity-agent-bridge-custom-notes-windows-amd64.zip"), // non-semver zip -> keep
	}
	stale := []string{
		filepath.Join(binDir, "agent-bridge.exe.old"),
		filepath.Join(binDir, "agent-bridge.exe.old.1796704492342543200"),
		staleTmp, // orphaned staging file cleaned safely under exclusive .update.lock
		filepath.Join(rulesDir, "AGENTS.md.old"),
		filepath.Join(dir, "antigravity-agent-bridge-v0.3.8-windows-amd64.zip"),
	}
	for _, p := range append(keep, stale...) {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// While an update holds .update.lock, non-blocking CleanupOldArtifacts must skip untouched.
	lockCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	release, acquired, err := acquireDirLock(lockCtx, dir, true)
	if err != nil || !acquired {
		t.Fatalf("acquireDirLock failed: acquired=%v err=%v", acquired, err)
	}
	CleanupOldArtifacts(dir)
	if _, statErr := os.Stat(staleTmp); statErr != nil {
		release()
		t.Fatalf("expected CleanupOldArtifacts to skip while .update.lock is held, err=%v", statErr)
	}
	release()

	CleanupOldArtifacts(dir)

	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected kept file %s to remain, err=%v", p, err)
		}
	}
	for _, p := range stale {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected stale artifact %s to be deleted, err=%v", p, err)
		}
	}
}
