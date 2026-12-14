//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// pgHostPort is the host port the PostgreSQL container publishes. The compose
// file reads the same variable, so a suite that moved its ports still reaches
// its own container.
func pgHostPort() int {
	if text := os.Getenv("DMSX_E2E_PG_PORT"); text != "" {
		if port, err := strconv.Atoi(text); err == nil && port > 0 {
			return port
		}
	}
	return 15432
}

// A3-7: a PostgreSQL logical restore without parallel jobs never writes the
// dump to a local file. With -j the dump is staged under the data directory,
// and the staging directory is gone when the restore ends.
func TestPostgresLogicalRestoreStreams(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is required")
	}
	dump, restore, psql := pgTools(t)
	if err := compose("up", "-d", "--wait"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = compose("down", "-v") })

	work := localDir(t, "pg-stream")
	data := localDir(t, "pg-stream-data")
	startDMSX(t, data, "DMSX_PG_DUMP="+dump, "DMSX_PG_RESTORE="+restore, "DMSX_PSQL="+psql)

	const (
		host     = "127.0.0.1"
		user     = "dmsx"
		password = "dmsx-e2e"
	)
	port := pgHostPort()
	pgQuery(t, psql, "postgres", "CREATE DATABASE pgstream")
	pgQuery(t, psql, "pgstream", `CREATE TABLE events (
		id BIGINT NOT NULL PRIMARY KEY,
		payload TEXT NOT NULL,
		note TEXT NOT NULL
	)`)
	// Every row carries distinct random text, so the dump cannot compress to
	// something smaller than the 64 MiB the criterion talks about.
	pgQuery(t, psql, "pgstream", `INSERT INTO events (id, payload, note)
		SELECT g,
			md5(random()::text || g::text) || md5(g::text || random()::text) ||
			md5((g * 7)::text || random()::text) || md5((g * 11)::text || random()::text) ||
			md5((g * 13)::text || random()::text) || md5((g * 17)::text || random()::text),
			'row ' || g
		FROM generate_series(1, 900000) g`)

	source := postJSON(t, "/api/databases", map[string]any{
		"name": "pg", "engine": "postgresql", "host": host, "port": port,
		"username": user, "password": password, "database": "pgstream", "version": "16",
	})
	storage := postJSON(t, "/api/storages", map[string]any{
		"name": "local", "type": "LOCAL", "settings": map[string]string{"path": filepath.Join(work, "backups")},
	})
	postOK(t, "/api/databases/"+source["id"].(string)+"/test", nil)
	config := postJSON(t, "/api/backups/configs", map[string]any{
		"name": "pg-nightly", "databaseId": source["id"], "storageId": storage["id"],
		"method":    "logical",
		"schedule":  map[string]string{"type": "HOURLY"},
		"retention": map[string]any{"kind": "COUNT", "count": 3},
	})
	run := postJSON(t, "/api/backups/configs/"+config["id"].(string)+"/run", nil)
	finished := waitRun(t, run["id"].(string))
	if finished["status"] != "success" {
		t.Fatalf("dump %+v", finished)
	}
	dumpBytes := bytesAny(finished["bytes"])
	if dumpBytes < 64<<20 {
		t.Fatalf("the dump is %s; the restore below only proves streaming when the dump is larger than the 64 MiB the criterion allows",
			humanBytes(dumpBytes))
	}
	t.Logf("A3-7: the dump is %s", humanBytes(dumpBytes))

	// The streamed restore: no parallel jobs, so nothing has to be seekable.
	pgQuery(t, psql, "postgres", "CREATE DATABASE pg_restored_stream")
	streamed := postJSON(t, "/api/backups/runs/"+finished["id"].(string)+"/restore", map[string]any{
		"host": host, "port": port, "username": user, "password": password,
		"database": "pg_restored_stream", "verify": true,
	})
	sampled, growth := waitRestoreSampling(t, streamed["id"].(string), data)
	if sampled["status"] != "success" {
		t.Fatalf("streamed restore %+v", sampled)
	}
	if sampled["streamed"] != true {
		t.Fatalf("the restore did not report a streamed archive: %+v", sampled)
	}
	if staged := bytesAny(sampled["stagedBytes"]); staged != 0 {
		t.Fatalf("a restore without parallel jobs staged %s", humanBytes(staged))
	}
	if growth > 64<<20 {
		t.Fatalf("the data directory grew %s during the restore; the criterion is 64 MiB", humanBytes(growth))
	}
	if rows := pgScalar(t, psql, "pg_restored_stream", "SELECT count(*) FROM events"); rows != "900000" {
		t.Fatalf("the streamed restore holds %s rows", rows)
	}
	t.Logf("A3-7: the streamed restore held the data directory to +%s and kept no copy (report %q)",
		humanBytes(growth), sampled["report"])

	// The parallel restore: -j needs a seekable archive, so the dump is staged
	// under the data directory and removed when the load ends.
	pgQuery(t, psql, "postgres", "CREATE DATABASE pg_restored_parallel")
	parallel := postJSON(t, "/api/backups/runs/"+finished["id"].(string)+"/restore", map[string]any{
		"host": host, "port": port, "username": user, "password": password,
		"database": "pg_restored_parallel", "parallel": 4, "verify": true,
	})
	parallelDone := waitRestore(t, parallel["id"].(string))
	if parallelDone["status"] != "success" {
		t.Fatalf("parallel restore %+v", parallelDone)
	}
	if parallelDone["streamed"] == true {
		t.Fatal("a parallel restore reported a streamed archive")
	}
	if staged := bytesAny(parallelDone["stagedBytes"]); staged != dumpBytes {
		t.Fatalf("the parallel restore staged %s of a %s dump", humanBytes(staged), humanBytes(dumpBytes))
	}
	staging, _ := parallelDone["stagingDir"].(string)
	if !strings.HasPrefix(staging, filepath.Join(data, ".staging")) {
		t.Fatalf("the parallel restore staged outside the data directory: %q", staging)
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("the staging directory %s is still there after the restore", staging)
	}
	if rows := pgScalar(t, psql, "pg_restored_parallel", "SELECT count(*) FROM events"); rows != "900000" {
		t.Fatalf("the parallel restore holds %s rows", rows)
	}
	t.Logf("A3-7: the parallel restore staged %s under %s and removed it",
		humanBytes(bytesAny(parallelDone["stagedBytes"])), staging)
}

// pgTools finds the client binaries this machine has, and says which ones to
// skip the test without.
func pgTools(t *testing.T) (dump, restore, psql string) {
	t.Helper()
	find := func(name string) string {
		if dir := os.Getenv("DMSX_PG_BIN"); dir != "" {
			candidate := filepath.Join(dir, name)
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
		t.Skipf("%s is not installed; set DMSX_PG_BIN to a directory that holds the PostgreSQL client tools", name)
		return ""
	}
	return find("pg_dump"), find("pg_restore"), find("psql")
}

func pgQuery(t *testing.T, psql, database, statement string) {
	t.Helper()
	cmd := exec.Command(psql, "-h", "127.0.0.1", "-p", strconv.Itoa(pgHostPort()), "-U", "dmsx", "-d", database,
		"-v", "ON_ERROR_STOP=1", "-q", "-c", statement)
	cmd.Env = append(os.Environ(), "PGPASSWORD=dmsx-e2e", "PGSSLMODE=disable",
		"TMPDIR="+filepath.Join(repoRoot(t), "e2e", ".local", "tmp"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("psql %s: %v\n%s", database, err, out)
	}
}

func pgScalar(t *testing.T, psql, database, query string) string {
	t.Helper()
	cmd := exec.Command(psql, "-h", "127.0.0.1", "-p", strconv.Itoa(pgHostPort()), "-U", "dmsx", "-d", database,
		"-t", "-A", "-v", "ON_ERROR_STOP=1", "-c", query)
	cmd.Env = append(os.Environ(), "PGPASSWORD=dmsx-e2e", "PGSSLMODE=disable",
		"TMPDIR="+filepath.Join(repoRoot(t), "e2e", ".local", "tmp"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql %s: %v\n%s", database, err, out)
	}
	return strings.TrimSpace(string(out))
}

// waitRestoreSampling waits for one restore and reports the largest growth of
// dir it saw while waiting. The criterion allows 64 MiB; sampling every 200 ms
// is how the test can tell a streamed dump from a staged one.
func waitRestoreSampling(t *testing.T, id, dir string) (map[string]any, int64) {
	t.Helper()
	baseline, _, _ := treeSize(t, dir)
	deadline := time.Now().Add(fileTimeout())
	var maxGrowth int64
	for time.Now().Before(deadline) {
		for _, row := range getArray(t, "/api/backups/restores") {
			if row["id"] == id && row["status"] != "running" {
				return row, maxGrowth
			}
		}
		if size, _, _ := treeSizeRaw(dir); size-baseline > maxGrowth {
			maxGrowth = size - baseline
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("restore %s did not finish", id)
	return nil, maxGrowth
}
