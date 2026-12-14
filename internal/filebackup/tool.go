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
	"path/filepath"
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

// Tool is what a capability probe reports. A missing restic is a state the
// operator has to see, so the probe answers with a reason instead of failing:
// a file plan cannot run, and the answer says what the machine lacks.
type Tool struct {
	Available bool   `json:"available"`
	Path      string `json:"path,omitempty"`
	Version   string `json:"version,omitempty"`
	Minimum   string `json:"minimum"`
	Reason    string `json:"reason,omitempty"`
}

// binary is the restic executable. A packaged dmsx carries one, so a release
// needs nothing installed; DMSX_RESTIC names another, a copy beside the
// executable comes next, and a restic on PATH is the last resort for a build
// made from source.
func binary() (string, error) {
	if value := os.Getenv("DMSX_RESTIC"); value != "" {
		return value, nil
	}
	bundled, bundledErr := bundledRestic()
	if bundledErr == nil {
		return bundled, nil
	}
	if path, err := besideExecutable("restic"); err == nil {
		return path, nil
	}
	if path, err := exec.LookPath("restic"); err == nil {
		return path, nil
	}
	// bundledErr is "this build carries no restic" for a build from source and
	// a file system error when a packaged binary could not unpack its copy, so
	// the failure that actually applies is the one reported.
	return "", fmt.Errorf("restic %s or newer was not found: %v; DMSX_RESTIC is not set, no restic sits beside the executable and none is on PATH. A packaged dmsx (scripts/package.sh) includes one", MinVersion, bundledErr)
}

// besideExecutable is a tool that was shipped next to the dmsx binary.
func besideExecutable(name string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	path := filepath.Join(filepath.Dir(exe), name)
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%s is not executable", path)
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

// Inspect is Probe as a state: available with a path and a version, or
// unavailable with the reason. It is what the console asks before it offers a
// file plan.
func Inspect(ctx context.Context) Tool {
	tool := Tool{Minimum: MinVersion}
	path, version, err := Probe(ctx)
	if err != nil {
		tool.Reason = err.Error()
		return tool
	}
	tool.Available = true
	tool.Path = path
	tool.Version = version
	return tool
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
