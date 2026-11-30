package aqueduct

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// ConfigCache caches parsed AqueductConfig values keyed by file path, with a
// staleness rule: a cached *AqueductConfig for `path` is reused if and only if
// the file's (path, mtime, size) tuple is unchanged since the last parse; any
// change forces a fresh ParseAqueductConfig. This is the single source of that
// rule — callers consume the cache, they never implement their own
// staleness checks. Parse failures are not cached.
//
// This rule is what makes per-tick or per-request config reads safe: parse
// once, then reuse until cistern.yaml actually changes on disk.
//
// Callers must treat the returned *AqueductConfig as read-only: the value may
// be shared by every consumer between edits, so mutating a repos entry (or its
// resolved workflow) would race and corrupt other readers.
//
// The cache is safe for concurrent use and is created per owner, injected into
// consumers by the constructor that wires them (constructor injection, not
// package-level state). It holds a single entry: consecutive parses of
// different paths evict the previous one — dashboard deployments parse one
// cistern.yaml, so one slot suffices.
type ConfigCache struct {
	mu     sync.Mutex
	path   string
	mtime  time.Time
	size   int64
	config *AqueductConfig
}

// NewConfigCache returns a ready-to-use, empty cache.
func NewConfigCache() *ConfigCache {
	return &ConfigCache{}
}

// Parse returns the cached *AqueductConfig for path when the file is
// unchanged, otherwise parses it via ParseAqueductConfig and caches the
// result. Parse errors are returned as-is and never cached.
func (c *ConfigCache) Parse(path string) (*AqueductConfig, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("aqueduct: stat config %s: %w", path, err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.config != nil && c.path == path && c.mtime.Equal(info.ModTime()) && c.size == info.Size() {
		return c.config, nil
	}

	cfg, err := ParseAqueductConfig(path)
	if err != nil {
		// Leave the previous entry in place: an unchanged file is still
		// served from cache even if this attempt raced an edit.
		return nil, err
	}
	c.path = path
	c.mtime = info.ModTime()
	c.size = info.Size()
	c.config = cfg
	return cfg, nil
}
