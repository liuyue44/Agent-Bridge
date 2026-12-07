//go:build windows

package envpath

// Ensure is a no-op on Windows where process PATH already reflects user installs.
func Ensure() {}
