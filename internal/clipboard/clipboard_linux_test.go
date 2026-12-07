//go:build linux

package clipboard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSelectLinuxClipToolsOrder(t *testing.T) {
	both := selectLinuxClipTools("wayland-0", ":0", false)
	if len(both) != 3 || both[0].name != "wl-copy" || both[1].name != "xclip" || both[2].name != "xsel" {
		t.Fatalf("unexpected Wayland+X11 order: %+v", both)
	}
	if len(both[0].args) != 2 || both[0].args[0] != "--type" {
		t.Fatalf("expected wl-copy --type args, got %+v", both[0].args)
	}

	emptyWL := selectLinuxClipTools("wayland-0", "", true)
	if len(emptyWL) != 1 || emptyWL[0].name != "wl-copy" || len(emptyWL[0].args) != 1 || emptyWL[0].args[0] != "--clear" {
		t.Fatalf("expected wl-copy --clear for empty text, got %+v", emptyWL)
	}

	x11Only := selectLinuxClipTools("", ":0", false)
	if len(x11Only) != 2 || x11Only[0].name != "xclip" || x11Only[1].name != "xsel" {
		t.Fatalf("unexpected X11-only order: %+v", x11Only)
	}

	none := selectLinuxClipTools("", "", false)
	if len(none) != 0 {
		t.Fatalf("expected no tools without display, got %+v", none)
	}
}

func TestWriteTextDoesNotBlockOnForkedClipboardDaemon(t *testing.T) {
	binDir := t.TempDir()
	outFile := filepath.Join(binDir, "captured.txt")

	// Simulate xclip/wl-copy reading stdin, spawning a background selection daemon
	// (which inherits open stdout/stderr if pipes were attached), and exiting 0.
	script := "#!/bin/sh\n" +
		"cat > '" + outFile + "'\n" +
		"(sleep 5) &\n" +
		"exit 0\n"
	wlCopyPath := filepath.Join(binDir, "wl-copy")
	if err := os.WriteFile(wlCopyPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("WAYLAND_DISPLAY", "wayland-test")
	t.Setenv("DISPLAY", "")
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	start := time.Now()
	const payload = "你好 Linux 剪贴板 🚀\nline 2"
	if err := WriteText(payload); err != nil {
		t.Fatalf("WriteText failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("WriteText blocked on forked daemon for %v", elapsed)
	}

	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read captured clipboard payload: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("captured = %q, want %q", string(got), payload)
	}
}

func TestWriteTextFallsBackFromFailedXclipToXsel(t *testing.T) {
	binDir := t.TempDir()
	outFile := filepath.Join(binDir, "xsel.txt")

	if err := os.WriteFile(filepath.Join(binDir, "xclip"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "xsel"), []byte("#!/bin/sh\ncat > '"+outFile+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DISPLAY", ":99")
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	if err := WriteText("fallback-ok"); err != nil {
		t.Fatalf("WriteText fallback failed: %v", err)
	}
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "fallback-ok" {
		t.Fatalf("xsel captured = %q, want %q", string(got), "fallback-ok")
	}
}

func TestWriteTextErrorsWithoutDisplay(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DISPLAY", "")
	err := WriteText("hello")
	if err == nil || !strings.Contains(err.Error(), "WAYLAND_DISPLAY") {
		t.Fatalf("expected missing display error, got %v", err)
	}
}

func TestEnsureUTF8EnvRespectsPOSIXPrecedence(t *testing.T) {
	// Already UTF-8 via LANG without overriding LC_ALL/LC_CTYPE -> no rewrite needed.
	if got := ensureUTF8Env([]string{"PATH=/usr/bin", "LANG=en_US.UTF-8"}); got != nil {
		t.Fatalf("expected nil for already-UTF-8 env, got %v", got)
	}

	// LC_ALL=C overrides LANG=en_US.UTF-8 in POSIX; must strip LC_ALL and set LC_CTYPE=C.UTF-8.
	got := ensureUTF8Env([]string{"LC_ALL=C", "LC_CTYPE=POSIX", "LANG=en_US.UTF-8"})
	if got == nil {
		t.Fatal("expected env rewrite when LC_ALL=C overrides LANG=en_US.UTF-8")
	}
	hasUTF8 := false
	for _, kv := range got {
		if strings.HasPrefix(kv, "LC_ALL=") {
			t.Fatalf("expected LC_ALL=C to be stripped, got %v", got)
		}
		if kv == "LC_CTYPE=POSIX" {
			t.Fatalf("expected LC_CTYPE=POSIX to be stripped, got %v", got)
		}
		if kv == "LC_CTYPE=C.UTF-8" {
			hasUTF8 = true
		}
	}
	if !hasUTF8 {
		t.Fatalf("expected LC_CTYPE=C.UTF-8 in %v", got)
	}
}
