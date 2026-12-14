package coldquery

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dmsx/internal/archive"
	"dmsx/internal/scratch"
)

// useScratchRoot points the shared scratch root at dir for one test and
// restores whatever was configured before it.
func useScratchRoot(t *testing.T, dir string) {
	t.Helper()
	previous := scratch.Root()
	scratch.Use(dir)
	t.Cleanup(func() { scratch.Use(previous) })
}

func writeLargeParquet(t *testing.T, path string, rows int, noteBytes int) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	note := strings.Repeat("x", noteBytes)
	written := 0
	done := false
	_, err = archive.WriteParquet(file, []archive.Column{
		{Name: "id", Kind: archive.KindInt},
		{Name: "note", Kind: archive.KindString},
	}, func() ([]any, error) {
		if done {
			return nil, io.EOF
		}
		written++
		if written >= rows {
			done = true
		}
		return []any{int64(written), fmt.Sprintf("%s-%06d", note, written)}, nil
	})
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestQueryUsesScratchRootAndDefaultMemoryLimit(t *testing.T) {
	dir := t.TempDir()
	staging := filepath.Join(dir, "data", ".staging")
	useScratchRoot(t, staging)
	path := filepath.Join(dir, "small.parquet")
	writeLargeParquet(t, path, 2, 8)

	rows, err := Query(context.Background(), Request{
		Database: "shop", Table: "orders", Where: "id = 1", Limit: 10,
		LocalGlob: filepath.Join(dir, "*.parquet"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows %v", rows)
	}
	info, err := os.Stat(staging)
	if err != nil || !info.IsDir() {
		t.Fatalf("staging directory %s: %v", staging, err)
	}

	db, limit, tempDir, err := openConfigured(context.Background(), Request{})
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)
	defer db.Close()
	if limit != defaultMemoryLimitBytes {
		t.Fatalf("memory limit %d", limit)
	}
	var settingDir, memory string
	if err := db.QueryRow("SELECT current_setting('temp_directory'), current_setting('memory_limit')").Scan(&settingDir, &memory); err != nil {
		t.Fatal(err)
	}
	absStaging, _ := filepath.Abs(staging)
	if settingDir != tempDir || !strings.HasPrefix(settingDir, absStaging+string(os.PathSeparator)) {
		t.Fatalf("temp_directory %q is not under %q", settingDir, absStaging)
	}
	if memory == "" {
		t.Fatal("memory_limit is not set")
	}
}

func TestQueryFailsWithReadableErrorOverMemoryLimit(t *testing.T) {
	dir := t.TempDir()
	useScratchRoot(t, filepath.Join(dir, "data", ".staging"))
	path := filepath.Join(dir, "big.parquet")
	writeLargeParquet(t, path, 150000, 512)

	_, err := Query(context.Background(), Request{
		Database: "shop", Table: "orders", Where: "note LIKE '%notfound%'", Limit: 100,
		LocalGlob:        filepath.Join(dir, "*.parquet"),
		MemoryLimitBytes: 4 << 20,
	})
	if err == nil {
		t.Fatal("a query over the memory limit succeeded")
	}
	if !strings.Contains(err.Error(), "cold query exceeded the memory limit of 4MB") {
		t.Fatalf("error is not readable: %v", err)
	}
}

func TestSpillFilesStayInStagingDirectory(t *testing.T) {
	dir := t.TempDir()
	// The explicit override wins over the shared scratch root.
	useScratchRoot(t, filepath.Join(dir, "other-scratch"))
	staging := filepath.Join(dir, "data", ".staging")
	db, _, tempDir, err := openConfigured(context.Background(), Request{
		StagingDir:       staging,
		MemoryLimitBytes: 64 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)
	defer db.Close()
	if !strings.HasPrefix(tempDir, staging+string(os.PathSeparator)) {
		t.Fatalf("temp directory %q is not under the explicit staging directory %q", tempDir, staging)
	}
	if _, err := db.Exec("SET threads=1"); err != nil {
		t.Fatal(err)
	}

	statement := "SELECT count(*) FROM (SELECT i, repeat('x', 200) AS s FROM range(2000000) t(i) ORDER BY s DESC)"
	done := make(chan error, 1)
	go func() {
		rows, err := db.QueryContext(context.Background(), statement)
		if err == nil {
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		done <- err
	}()
	sawTemp := false
	deadline := time.After(20 * time.Second)
	for {
		_ = filepath.WalkDir(staging, func(path string, entry os.DirEntry, err error) error {
			if err == nil && !entry.IsDir() && strings.HasSuffix(entry.Name(), ".tmp") {
				sawTemp = true
			}
			return nil
		})
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			if !sawTemp {
				t.Fatal("no DuckDB spill file appeared under the staging directory")
			}
			return
		case <-deadline:
			t.Fatal("the spill query did not finish")
		default:
			time.Sleep(2 * time.Millisecond)
		}
	}
}

func TestQueryRefusesWithoutScratchRootOrOverride(t *testing.T) {
	useScratchRoot(t, "")
	if _, err := resolveStagingDir(Request{}); err == nil {
		t.Fatal("a cold query ran without a scratch root or an explicit staging directory")
	} else if !strings.Contains(err.Error(), "scratch root is not set") {
		t.Fatalf("error does not name the missing scratch root: %v", err)
	}
	if dir, err := resolveStagingDir(Request{StagingDir: t.TempDir()}); err != nil || dir == "" {
		t.Fatalf("explicit staging directory was refused: %q %v", dir, err)
	}
}
