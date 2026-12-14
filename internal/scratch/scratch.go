// Package scratch hands out directories under the dmsx data directory.
//
// Every helper that needs a short-lived file — a client credential file, a
// tool work directory, a staged archive — asks here instead of the system temp
// directory, so a run never writes outside the data directory the operator
// named. The root is set once at startup; a helper that asks before it is set
// fails instead of falling back.
package scratch

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

var (
	mu   sync.RWMutex
	root string
)

// Use sets the directory every later call creates its directories under.
func Use(dir string) {
	mu.Lock()
	root = dir
	mu.Unlock()
}

// Root is the configured directory, or "" before Use.
func Root() string {
	mu.RLock()
	defer mu.RUnlock()
	return root
}

// Dir creates one directory named prefix-xxxxxx under the root and returns it
// with a cleanup that removes it. The caller owns the cleanup and must call it.
func Dir(prefix string) (string, func(), error) {
	base := Root()
	if base == "" {
		return "", nil, fmt.Errorf("the scratch directory is not configured")
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(base, prefix+"-")
	if err != nil {
		return "", nil, err
	}
	return dir, func() { _ = os.RemoveAll(dir) }, nil
}

// Tools is the directory a tool binary is unpacked into once and reused from.
// It is not cleaned up between runs, so it is separate from Dir.
func Tools() (string, error) {
	base := Root()
	if base == "" {
		return "", fmt.Errorf("the scratch directory is not configured")
	}
	dir := filepath.Join(base, "tools")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}
