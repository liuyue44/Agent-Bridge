//go:build darwin

package clipboard

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// WriteText writes UTF-8 text to the native macOS pasteboard via pbcopy,
// bypassing sandboxed iframe navigator.clipboard restrictions.
func WriteText(text string) error {
	bin := "/usr/bin/pbcopy"
	if _, err := os.Stat(bin); err != nil {
		var lookErr error
		bin, lookErr = exec.LookPath("pbcopy")
		if lookErr != nil {
			return fmt.Errorf("pbcopy not found: %w", lookErr)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	clean := strings.ReplaceAll(text, "\x00", "")
	cmd := exec.CommandContext(ctx, bin)
	cmd.Stdin = strings.NewReader(clean)
	// GUI-launched macOS processes often inherit a non-UTF-8 C locale;
	// force UTF-8 so pbcopy preserves CJK and Unicode characters intact.
	cmd.Env = append(os.Environ(), "LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8")

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("pbcopy failed: %s", msg)
		}
		return fmt.Errorf("pbcopy failed: %w", err)
	}
	return nil
}
