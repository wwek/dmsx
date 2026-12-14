package scratch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testRoot makes a directory for one test under the checkout's .local/tmp.
// The repository lives on an external disk, and a test that wrote a multi
// hundred byte socket path into the system temp directory would measure a
// different root than the one a real installation has.
func testRoot(t *testing.T) string {
	t.Helper()
	base, err := filepath.Abs(filepath.Join("..", "..", ".local", "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "scratch-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// A helper that asks before the root is set fails; it must never fall back to
// the system temp directory.
func TestAnUnsetRootFails(t *testing.T) {
	Use("")
	if _, _, err := Dir("restic"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("Dir with no root returned %v", err)
	}
	if _, err := Tools(); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("Tools with no root returned %v", err)
	}
}

func TestEveryDirectoryLivesUnderTheRoot(t *testing.T) {
	root := testRoot(t)
	Use(root)
	t.Cleanup(func() { Use("") })

	dir, cleanup, err := Dir("restic")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dir, root+string(os.PathSeparator)) {
		t.Fatalf("%s is not under %s", dir, root)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("%s is not a directory: %v", dir, err)
	}
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the cleanup left %s behind", dir)
	}

	tools, err := Tools()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tools, root+string(os.PathSeparator)) {
		t.Fatalf("%s is not under %s", tools, root)
	}
	// The tool directory outlives a run, so a second call returns the same one.
	again, err := Tools()
	if err != nil || again != tools {
		t.Fatalf("Tools returned %q then %q (%v)", tools, again, err)
	}
}
