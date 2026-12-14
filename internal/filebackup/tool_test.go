package filebackup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// localTemp makes one directory under the checkout's .local/tmp. The
// repository lives on an external disk, so a test keeps its files there rather
// than in the system temp directory.
func localTemp(t *testing.T) string {
	t.Helper()
	base, err := filepath.Abs(filepath.Join("..", "..", ".local", "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "filebackup-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// A named binary wins over everything else: an operator who points at a restic
// gets that one.
func TestANamedBinaryWins(t *testing.T) {
	t.Setenv("DMSX_RESTIC", "/somewhere/restic")
	got, err := binary()
	if err != nil {
		t.Fatal(err)
	}
	if got != "/somewhere/restic" {
		t.Fatalf("binary returned %q", got)
	}
}

// A machine without restic is a state, not a failure: the probe answers with
// what is missing and names the minimum version.
func TestInspectReportsWhatIsMissing(t *testing.T) {
	t.Setenv("DMSX_RESTIC", "")
	t.Setenv("PATH", localTemp(t))

	tool := Inspect(context.Background())
	if tool.Available {
		t.Fatalf("the probe found a restic on an empty PATH: %+v", tool)
	}
	if tool.Path != "" || tool.Version != "" {
		t.Fatalf("an unavailable tool carries a path or a version: %+v", tool)
	}
	if tool.Minimum != MinVersion {
		t.Fatalf("the probe reported minimum %q", tool.Minimum)
	}
	for _, want := range []string{"restic", MinVersion, "DMSX_RESTIC", "package.sh"} {
		if !strings.Contains(tool.Reason, want) {
			t.Fatalf("the reason %q does not mention %q", tool.Reason, want)
		}
	}
}

// A restic that answers and is new enough is reported as available, with the
// version line it printed.
func TestInspectReportsAVersion(t *testing.T) {
	dir := localTemp(t)
	script := filepath.Join(dir, "restic")
	body := "#!/bin/sh\necho 'restic 0.20.0 compiled with go1.27.4 on darwin/arm64'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DMSX_RESTIC", script)

	tool := Inspect(context.Background())
	if !tool.Available {
		t.Fatalf("the probe rejected a working restic: %+v", tool)
	}
	if tool.Path != script {
		t.Fatalf("the probe reported %q", tool.Path)
	}
	if !strings.HasPrefix(tool.Version, "restic 0.20.0") {
		t.Fatalf("the probe reported version %q", tool.Version)
	}
}

// A restic older than the minimum is refused with a message that says so,
// because `restore --verify` does not exist there.
func TestInspectRefusesAnOldVersion(t *testing.T) {
	dir := localTemp(t)
	script := filepath.Join(dir, "restic")
	body := "#!/bin/sh\necho 'restic 0.16.4 compiled with go1.21.1 on darwin/arm64'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DMSX_RESTIC", script)

	tool := Inspect(context.Background())
	if tool.Available {
		t.Fatalf("an old restic was accepted: %+v", tool)
	}
	if !strings.Contains(tool.Reason, "older than "+MinVersion) {
		t.Fatalf("the reason %q does not say the version is too old", tool.Reason)
	}
}
