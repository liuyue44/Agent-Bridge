//go:build !windows

package proclimit

type Guard struct {
	limitMB int
}

type Stats struct {
	MemoryMB     float64 `json:"memoryMb"`
	PeakMemoryMB float64 `json:"peakMemoryMb"`
	LimitMB      int     `json:"limitMb"`
	ActiveProcs  int     `json:"activeProcs"`
}

func NewGuard(limitMB int) (*Guard, error) { return &Guard{limitMB: limitMB}, nil }
func (g *Guard) Attach(_ int) error        { return nil }
func (g *Guard) Stats() Stats              { return Stats{LimitMB: g.limitMB} }
func (g *Guard) Close() error              { return nil }
