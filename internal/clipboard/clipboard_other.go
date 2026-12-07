//go:build !windows && !darwin && !linux

package clipboard

import "fmt"

func WriteText(_ string) error {
	return fmt.Errorf("native clipboard not supported on this OS")
}
