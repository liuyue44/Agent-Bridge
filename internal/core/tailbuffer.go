package core

import (
	"strings"
	"sync"
)

// TailBuffer keeps only the last bytes of process stderr, even for large writes.
type TailBuffer struct {
	mu    sync.Mutex
	buf   []byte
	start int
	size  int
}

func NewTailBuffer(limit int) *TailBuffer {
	return &TailBuffer{buf: make([]byte, limit)}
}

func (b *TailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if n >= len(b.buf) {
		copy(b.buf, p[n-len(b.buf):])
		b.start, b.size = 0, len(b.buf)
		return n, nil
	}
	end := (b.start + b.size) % len(b.buf)
	written := copy(b.buf[end:], p)
	copy(b.buf, p[written:])
	if drop := b.size + n - len(b.buf); drop > 0 {
		b.start = (b.start + drop) % len(b.buf)
	}
	b.size = min(b.size+n, len(b.buf))
	return n, nil
}

func (b *TailBuffer) String() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.size == 0 {
		return ""
	}
	if b.start == 0 {
		return strings.TrimSpace(StripANSI(string(b.buf[:b.size])))
	}
	out := make([]byte, b.size)
	n := copy(out, b.buf[b.start:])
	copy(out[n:], b.buf[:b.start])
	return strings.TrimSpace(StripANSI(string(out)))
}
