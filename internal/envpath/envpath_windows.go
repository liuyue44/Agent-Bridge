//go:build windows

package envpath

// Ensure is a no-op on Windows where process PATH already reflects user installs.
func Ensure() {}

// EnvWithPrependDir returns nil on Windows so subprocesses inherit the ambient environment unchanged.
func EnvWithPrependDir(_ string) []string { return nil }
