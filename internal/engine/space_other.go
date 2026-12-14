//go:build !unix

package engine

import "fmt"

// freeSpace cannot ask the platform, so the caller keeps the archive size
// check and lets the copy fail if the disk fills.
func freeSpace(string) (int64, error) {
	return 0, fmt.Errorf("free space is not readable on this platform")
}
