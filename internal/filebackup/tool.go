// Package filebackup drives restic for file snapshots.
//
// restic reads a file, splits it into content-addressed chunks, encrypts them
// and writes only the chunks the repository does not hold yet. Nothing in this
// package writes a copy of the data: the source is read in place and the
// repository is the destination.
package filebackup

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// MinVersion is the oldest restic this package drives. 0.17.0 is the first
// release with `restore --verify`, which is how a restore proves the bytes it
// wrote match the repository.
const MinVersion = "0.17.0"

// versionPattern reads the number from `restic version`, whose first line is
// "restic 0.20.0 compiled with go1.27.4 on darwin/arm64".
var versionPattern = regexp.MustCompile(`restic\s+(\d+)\.(\d+)\.(\d+)`)

// binary is the restic executable: DMSX_RESTIC when set, otherwise the first
// restic on PATH.
func binary() (string, error) {
	if value := os.Getenv("DMSX_RESTIC"); value != "" {
		return value, nil
	}
	path, err := exec.LookPath("restic")
	if err != nil {
		return "", fmt.Errorf("restic was not found; set DMSX_RESTIC or install restic %s or newer", MinVersion)
	}
	return path, nil
}

// Probe reports the restic binary and its version, and refuses a version this
// package is not written against.
func Probe(ctx context.Context) (path, version string, err error) {
	path, err = binary()
	if err != nil {
		return "", "", err
	}
	cmd := exec.CommandContext(ctx, path, "version")
	cmd.Env = os.Environ()
	out, err := cmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("restic version: %w", err)
	}
	version = strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	got, ok := parseVersion(version)
	if !ok {
		return "", "", fmt.Errorf("restic version is not readable: %q", version)
	}
	if !atLeast(got, MinVersion) {
		return "", "", fmt.Errorf("restic %s is older than %s", version, MinVersion)
	}
	return path, version, nil
}

// parseVersion reads a dotted version out of a line of restic output.
func parseVersion(line string) ([3]int, bool) {
	match := versionPattern.FindStringSubmatch(line)
	if match == nil {
		return [3]int{}, false
	}
	var got [3]int
	for i := 0; i < 3; i++ {
		value, err := strconv.Atoi(match[i+1])
		if err != nil {
			return [3]int{}, false
		}
		got[i] = value
	}
	return got, true
}

// atLeast compares the version to a minimum written as "major.minor.patch".
func atLeast(got [3]int, minimum string) bool {
	want, ok := parseVersion("restic " + minimum)
	if !ok {
		return false
	}
	for i := 0; i < 3; i++ {
		if got[i] != want[i] {
			return got[i] > want[i]
		}
	}
	return true
}
