//go:build linux

package clipboard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

type clipTool struct {
	name string
	args []string
}

// WriteText writes UTF-8 text to the native Linux clipboard via wl-copy (Wayland)
// or xclip/xsel (X11 / XWayland), bypassing sandboxed iframe clipboard restrictions.
func WriteText(text string) error {
	clean := strings.ReplaceAll(text, "\x00", "")
	wayland := strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY"))
	x11 := strings.TrimSpace(os.Getenv("DISPLAY"))

	tools := selectLinuxClipTools(wayland, x11, clean == "")
	if len(tools) == 0 {
		return fmt.Errorf("no Wayland or X11 display detected (WAYLAND_DISPLAY and DISPLAY are unset)")
	}

	var (
		attempted int
		lastErr   error
	)
	for _, tool := range tools {
		bin, err := exec.LookPath(tool.name)
		if err != nil {
			continue
		}
		attempted++
		if err := runClipHelper(bin, tool.args, clean); err == nil {
			return nil
		} else {
			lastErr = fmt.Errorf("%s failed: %w", tool.name, err)
		}
	}

	if attempted == 0 {
		return fmt.Errorf("no Linux clipboard helper found in PATH (install wl-clipboard for Wayland or xclip/xsel for X11)")
	}
	return lastErr
}

func selectLinuxClipTools(waylandDisplay, x11Display string, empty bool) []clipTool {
	var tools []clipTool
	wlCopy := clipTool{name: "wl-copy", args: []string{"--type", "text/plain;charset=utf-8"}}
	if empty {
		wlCopy.args = []string{"--clear"}
	}
	xclipTool := clipTool{name: "xclip", args: []string{"-selection", "clipboard", "-in"}}
	xselTool := clipTool{name: "xsel", args: []string{"--clipboard", "--input"}}

	if waylandDisplay != "" {
		tools = append(tools, wlCopy)
	}
	if x11Display != "" {
		tools = append(tools, xclipTool, xselTool)
	}
	return tools
}

// runClipHelper invokes a Linux clipboard tool with Stdout/Stderr detached (/dev/null)
// so background selection-owner daemons forked by wl-copy/xclip/xsel never keep
// Go's output pipe file descriptors open and block cmd.Run().
func runClipHelper(bin string, args []string, clean string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	if clean != "" {
		cmd.Stdin = strings.NewReader(clean)
	}
	cmd.Stdout = nil
	cmd.Stderr = nil
	if env := ensureUTF8Env(os.Environ()); env != nil {
		cmd.Env = env
	}
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("timed out after 3s")
		}
		return err
	}
	return nil
}

func ensureUTF8Env(base []string) []string {
	var lcAll, lcCtype, lang string
	for _, kv := range base {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch k {
		case "LC_ALL":
			if lcAll == "" {
				lcAll = v
			}
		case "LC_CTYPE":
			if lcCtype == "" {
				lcCtype = v
			}
		case "LANG":
			if lang == "" {
				lang = v
			}
		}
	}
	effective := lang
	if lcCtype != "" {
		effective = lcCtype
	}
	if lcAll != "" {
		effective = lcAll
	}
	lower := strings.ToLower(effective)
	if strings.Contains(lower, "utf-8") || strings.Contains(lower, "utf8") {
		return nil
	}

	// Strip conflicting LC_ALL/LC_CTYPE entries so glibc getenv() sees the UTF-8
	// override first rather than an earlier LC_ALL=C / LC_CTYPE=C entry.
	out := make([]string, 0, len(base)+2)
	for _, kv := range base {
		if strings.HasPrefix(kv, "LC_ALL=") || strings.HasPrefix(kv, "LC_CTYPE=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "LC_CTYPE=C.UTF-8")
}
