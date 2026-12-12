package core

import (
	"context"
	"sync"
	"time"
)

// HealthCache shares a CLI probe result across concurrent callers for five minutes.
type HealthCache struct {
	mu      sync.Mutex
	version string
	path    string
	err     error
	expires time.Time
}

func (c *HealthCache) Check(ctx context.Context, probe func(context.Context) (string, string, error)) (string, string, error) {
	return c.CheckPath(ctx, "", probe)
}

// CheckPath reuses the probe only while the resolved CLI path is unchanged.
func (c *HealthCache) CheckPath(ctx context.Context, bin string, probe func(context.Context) (string, string, error)) (string, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if (bin == "" || bin == c.path) && time.Now().Before(c.expires) {
		return c.version, c.path, c.err
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	version, path, err := probe(ctx)
	if ctx.Err() == nil {
		c.version, c.path, c.err = version, path, err
		c.expires = time.Now().Add(5 * time.Minute)
	}
	return version, path, err
}
