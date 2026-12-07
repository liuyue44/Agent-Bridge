//go:build !windows

package envpath

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExtractMarkedPath(t *testing.T) {
	raw := []byte("welcome banner\n__AGB_PATH__/opt/homebrew/bin:/usr/bin__AGB_PATH__\n")
	got, ok := extractMarkedPath(raw)
	if !ok || got != "/opt/homebrew/bin:/usr/bin" {
		t.Fatalf("unexpected extractMarkedPath: ok=%v got=%q", ok, got)
	}
}

func TestDiscoverNVMBinDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("NVM_DIR", "")

	for _, v := range []string{"v18.20.4", "v22.22.2", "v20.18.0"} {
		if err := os.MkdirAll(filepath.Join(home, ".nvm", "versions", "node", v, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(home, ".nvm", "alias"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".nvm", "alias", "default"), []byte("20\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dirs := discoverNVMBinDirs(home)
	if len(dirs) < 3 {
		t.Fatalf("expected nvm bin dirs, got %v", dirs)
	}
	wantFirst := filepath.Join(home, ".nvm", "versions", "node", "v20.18.0", "bin")
	wantSecond := filepath.Join(home, ".nvm", "versions", "node", "v22.22.2", "bin")
	if dirs[0] != wantFirst || dirs[1] != wantSecond {
		t.Fatalf("expected default v20 then newest v22, got %v", dirs)
	}
}

func TestMergePathEntriesPreservesOrderAndDeduplicates(t *testing.T) {
	// Minimal GUI system PATH places user toolchains first.
	guiMerged := mergePathEntries("/usr/bin:/bin", []string{"/opt/homebrew/bin", "/usr/bin"}, []string{"/usr/local/bin", "/opt/homebrew/bin"})
	wantGUI := "/opt/homebrew/bin:/usr/bin:/usr/local/bin:/bin"
	if guiMerged != wantGUI {
		t.Fatalf("mergePathEntries (GUI) = %q, want %q", guiMerged, wantGUI)
	}

	// Custom CLI PATH keeps explicit caller entries ahead of fallbacks.
	cliMerged := mergePathEntries("/custom/bin:/usr/bin", []string{"/opt/homebrew/bin", "/usr/bin"}, []string{"/usr/local/bin"})
	wantCLI := "/custom/bin:/usr/bin:/opt/homebrew/bin:/usr/local/bin"
	if cliMerged != wantCLI {
		t.Fatalf("mergePathEntries (CLI) = %q, want %q", cliMerged, wantCLI)
	}
}

func TestEnvWithPrependDir(t *testing.T) {
	base := []string{"HOME=/Users/test", "PATH=/Users/test/.nvm/v20/bin:/usr/bin:/Users/test/.nvm/v22/bin"}
	got := envWithPrependDir(base, "/Users/test/.nvm/v22/bin")
	if got == nil {
		t.Fatal("expected updated env when dir is not first")
	}
	wantPath := "PATH=/Users/test/.nvm/v22/bin:/Users/test/.nvm/v20/bin:/usr/bin"
	if got[1] != wantPath {
		t.Fatalf("PATH = %q, want %q", got[1], wantPath)
	}
	if unchanged := envWithPrependDir(got, "/Users/test/.nvm/v22/bin"); unchanged != nil {
		t.Fatalf("expected nil when dir is already first, got %v", unchanged)
	}
}

func TestBuildShellProbeArgs(t *testing.T) {
	sh, args := buildShellProbeArgsForOS("/opt/homebrew/bin/fish", "darwin")
	if sh != "/opt/homebrew/bin/fish" || len(args) != 2 || args[0] != "-lc" || args[1] == "" {
		t.Fatalf("unexpected fish probe args: sh=%q args=%v", sh, args)
	}
	sh2, _ := buildShellProbeArgsForOS("/opt/homebrew/bin/nu", "darwin")
	if sh2 != "/bin/zsh" {
		t.Fatalf("expected non-POSIX shell on darwin to fall back to /bin/zsh, got %q", sh2)
	}
	sh3, _ := buildShellProbeArgsForOS("/usr/bin/nu", "linux")
	if sh3 != "/bin/bash" && sh3 != "/usr/bin/bash" && sh3 != "/bin/sh" {
		t.Fatalf("expected non-POSIX shell on linux to fall back to bash or /bin/sh, got %q", sh3)
	}
	sh4, _ := buildShellProbeArgsForOS("/bin/zsh", "darwin")
	if sh4 != "/bin/zsh" {
		t.Fatalf("expected /bin/zsh, got %q", sh4)
	}
}
