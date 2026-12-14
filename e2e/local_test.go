//go:build e2e

package e2e

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dmsx/internal/scratch"
)

// Every file a test creates stays inside the checkout, under e2e/.local, which
// git excludes. Nothing goes to the system temp directory or the internal
// disk: the checkout itself is on the external volume.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// TestMain points the system temporary directory at e2e/.local/tmp, because a
// test that asks for a temp directory must write inside the repository: the
// checkout sits on an external disk and the machine's internal one is not the
// place for test data. t.TempDir() reads TMPDIR when it is called, so setting
// it here covers every test in this package.
func TestMain(m *testing.M) {
	root, err := filepath.Abs("..")
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolving the repository root: %v\n", err)
		os.Exit(1)
	}
	tmp := filepath.Join(root, "e2e", ".local", "tmp")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "creating %s: %v\n", tmp, err)
		os.Exit(1)
	}
	if err := os.Setenv("TMPDIR", tmp); err != nil {
		fmt.Fprintf(os.Stderr, "setting TMPDIR: %v\n", err)
		os.Exit(1)
	}
	// Tests that call the engine directly rather than a started server still
	// write their short-lived files under e2e/.local.
	scratch.Use(filepath.Join(root, "e2e", ".local", "scratch"))
	os.Exit(m.Run())
}

func localDir(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(repoRoot(t), "e2e", ".local", name)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

var (
	buildOnce sync.Once
	buildPath string
	buildErr  error
)

// dmsxBinary builds the server once for this package. The build output lives
// under e2e/.local as well.
func dmsxBinary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		buildPath = filepath.Join(repoRoot(t), "e2e", ".local", "bin", "dmsx")
		if err := os.MkdirAll(filepath.Dir(buildPath), 0o755); err != nil {
			buildErr = err
			return
		}
		build := exec.Command("go", "build", "-o", buildPath, "./cmd/dmsx")
		build.Dir = repoRoot(t)
		build.Stdout, build.Stderr = os.Stdout, os.Stderr
		buildErr = build.Run()
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return buildPath
}

// server is one dmsx process the test owns.
type server struct {
	cmd  *exec.Cmd
	data string
}

func (s *server) pid() int {
	if s.cmd.Process == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

// startDMSX runs the server on the address the HTTP helpers use, with its data
// directory and temp directory inside the checkout.
func startDMSX(t *testing.T, data string, env ...string) *server {
	t.Helper()
	bin := dmsxBinary(t)
	tmp := filepath.Join(data, "tmp")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	addr := serverAddr(t)
	cmd := exec.Command(bin)
	cmd.Env = mergedEnv(append([]string{
		"DMSX_ADDR=" + addr,
		"DMSX_DATA=" + data,
		// A helper that falls back to the system temp directory would write
		// here instead, and the test would see it.
		"TMPDIR=" + tmp,
	}, env...))
	var log bytes.Buffer
	cmd.Stdout = &log
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &server{cmd: cmd, data: data}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		if t.Failed() {
			t.Logf("server log:\n%s", log.String())
		}
	})
	waitHealthy(t, baseURL+"/api/health")
	sessionCookie = ""
	signIn(t)
	return s
}

// mergedEnv is the process environment with the named entries replaced. A
// duplicated name would otherwise leave it to the C library which copy a
// looked-up variable returns.
func mergedEnv(entries []string) []string {
	index := make(map[string]int, len(entries))
	merged := make([]string, 0, len(os.Environ())+len(entries))
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		index[name] = len(merged)
		merged = append(merged, entry)
	}
	for _, entry := range entries {
		name, _, _ := strings.Cut(entry, "=")
		if at, ok := index[name]; ok {
			merged[at] = entry
			continue
		}
		index[name] = len(merged)
		merged = append(merged, entry)
	}
	return merged
}

// resticBinary finds the restic the server will use, so a test can skip when
// it is not installed rather than fail.
func resticBinary(t *testing.T) string {
	t.Helper()
	if value := os.Getenv("DMSX_RESTIC"); value != "" {
		return value
	}
	if path, err := exec.LookPath("restic"); err == nil {
		return path
	}
	candidate := filepath.Join(repoRoot(t), ".local", "bin", "restic")
	if _, err := os.Stat(candidate); err == nil {
		t.Setenv("DMSX_RESTIC", candidate)
		return candidate
	}
	t.Skip("restic is not installed; set DMSX_RESTIC or put restic on PATH")
	return ""
}

// resticCLI runs restic directly on a local repository. The test knows the
// password it gave the plan, so it can check the repository without going
// through dmsx.
func resticCLI(t *testing.T, repo, password string, args ...string) (string, error) {
	t.Helper()
	bin := resticBinary(t)
	cache := filepath.Join(repoRoot(t), "e2e", ".local", "restic-cache")
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(),
		"RESTIC_REPOSITORY="+repo,
		"RESTIC_PASSWORD="+password,
		"RESTIC_CACHE_DIR="+cache,
		"TMPDIR="+filepath.Join(repoRoot(t), "e2e", ".local", "tmp"),
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustRestic(t *testing.T, repo, password string, args ...string) string {
	t.Helper()
	out, err := resticCLI(t, repo, password, args...)
	if err != nil {
		t.Fatalf("restic %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func waitFileSnapshot(t *testing.T, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(fileTimeout())
	for time.Now().Before(deadline) {
		for _, row := range getArray(t, "/api/files/snapshots") {
			if row["id"] == id && row["status"] != "running" {
				return row
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("file snapshot %s did not finish", id)
	return nil
}

func waitFileCheck(t *testing.T, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(fileTimeout())
	for time.Now().Before(deadline) {
		for _, row := range getArray(t, "/api/files/checks") {
			if row["id"] == id && row["status"] != "running" {
				return row
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("file check %s did not finish", id)
	return nil
}

func waitFileRestore(t *testing.T, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(fileTimeout())
	for time.Now().Before(deadline) {
		for _, row := range getArray(t, "/api/files/restores") {
			if row["id"] == id && row["status"] != "running" {
				return row
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("file restore %s did not finish", id)
	return nil
}

func waitFileForget(t *testing.T, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(fileTimeout())
	for time.Now().Before(deadline) {
		for _, row := range getArray(t, "/api/files/forgets") {
			if row["id"] == id && row["status"] != "running" {
				return row
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("file retention run %s did not finish", id)
	return nil
}

// fileTimeout is the ceiling for one file operation. A run over a large sparse
// tree is slow on purpose, and DMSX_E2E_LONG_TIMEOUT widens the ceiling.
func fileTimeout() time.Duration {
	if os.Getenv("DMSX_E2E_LONG_TIMEOUT") == "1" {
		return 60 * time.Minute
	}
	return 10 * time.Minute
}

// treeSizeRaw is treeSize without a testing handle, for a sampling goroutine.
func treeSizeRaw(dir string) (total int64, largest int64, files int) {
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		total += info.Size()
		files++
		if info.Size() > largest {
			largest = info.Size()
		}
		return nil
	})
	return total, largest, files
}

func countFiles(dir string) int {
	_, _, files := treeSizeRaw(dir)
	return files
}

// resticArgs returns the arguments of the restic processes the server started,
// and whether any was running. It is how a test checks what reached argv.
func resticArgs(ppid int) ([]string, bool) {
	out, err := exec.Command("ps", "-axo", "ppid=,args=").Output()
	if err != nil {
		return nil, false
	}
	var lines []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.SplitN(strings.TrimSpace(line), " ", 2)
		if len(fields) != 2 || fields[0] != strconv.Itoa(ppid) {
			continue
		}
		if !strings.Contains(fields[1], "restic") {
			continue
		}
		lines = append(lines, fields[1])
	}
	return lines, len(lines) > 0
}

// grepTreeRaw reports the files under dir whose body holds needle. Files above
// 4 MiB are skipped: a password file is a few bytes.
func grepTreeRaw(dir, needle string) []string {
	var hits []string
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || info.Size() > 4<<20 {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		if bytes.Contains(body, []byte(needle)) {
			hits = append(hits, path)
		}
		return nil
	})
	return hits
}

func grepTree(t *testing.T, dir, needle string) []string {
	t.Helper()
	return grepTreeRaw(dir, needle)
}

// treeSize sums the regular files under dir and reports the largest one.
func treeSize(t *testing.T, dir string) (total int64, largest int64, files int) {
	t.Helper()
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		total += info.Size()
		files++
		if info.Size() > largest {
			largest = info.Size()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return total, largest, files
}

// sparseFile makes a file of the given size without writing its bytes, so a
// test can describe a large directory without filling the disk.
func sparseFile(t *testing.T, path string, size int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(size); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func fileBackupSizeBytes() int64 {
	gb := 1
	if value := os.Getenv("DMSX_E2E_FILE_BACKUP_GB"); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil && parsed > 0 {
			gb = parsed
		}
	}
	return int64(gb) << 30
}

func requireEnv(t *testing.T, name string) {
	t.Helper()
	if os.Getenv(name) != "1" {
		t.Skipf("%s is not set", name)
	}
}

func bytesAny(value any) int64 {
	switch typed := value.(type) {
	case float64:
		return int64(typed)
	case int64:
		return typed
	default:
		return 0
	}
}

func humanBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(bytes)/float64(div), "KMGTPE"[exp])
}
