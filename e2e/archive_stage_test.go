//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// scratchDir keeps a test's data inside the repository, not on the system
// disk. e2e/.local is excluded by .gitignore.
func scratchDir(t *testing.T, name string) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join(".local", "e2e"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(root, name+"-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// archiveHarness runs one dmsx binary against the e2e MySQL, so a test can
// kill it and start it again on the same data directory.
type archiveHarness struct {
	t          *testing.T
	bin        string
	dataDir    string
	archiveDir string
	server     *exec.Cmd
	signedIn   bool
}

func newArchiveHarness(t *testing.T) *archiveHarness {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatal("docker is required")
	}
	if err := compose("up", "-d", "--wait"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = compose("down", "-v") })
	// Each test serves on its own port, so a killed process's socket does not
	// meet the next one.
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(scratchDir(t, "bin"), "dmsx")
	build := exec.Command("go", "build", "-o", bin, "./cmd/dmsx")
	build.Dir = root
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		t.Fatal(err)
	}
	h := &archiveHarness{
		t: t, bin: bin,
		dataDir:    scratchDir(t, "data"),
		archiveDir: scratchDir(t, "archives"),
	}
	h.start()
	t.Cleanup(func() { h.stop() })
	return h
}

func (h *archiveHarness) start() {
	h.t.Helper()
	server := exec.Command(h.bin)
	server.Env = append(os.Environ(), "DMSX_ADDR=127.0.0.1:18080", "DMSX_DATA="+h.dataDir)
	server.Stdout, server.Stderr = os.Stdout, os.Stderr
	if err := server.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.server = server
	waitHealthy(h.t, "http://127.0.0.1:18080/api/health")
	if !h.signedIn {
		signIn(h.t)
		h.signedIn = true
		return
	}
	// The session store lives in the process, so a restarted dmsx needs a
	// fresh cookie with the operator password the first run set.
	postJSON(h.t, "/api/session", map[string]any{"password": "dmsx-e2e-pass"})
}

func (h *archiveHarness) kill() {
	h.t.Helper()
	if h.server == nil || h.server.Process == nil {
		return
	}
	if err := h.server.Process.Kill(); err != nil {
		h.t.Fatal(err)
	}
	_, _ = h.server.Process.Wait()
	h.server = nil
}

func (h *archiveHarness) stop() {
	if h.server == nil || h.server.Process == nil {
		return
	}
	_ = h.server.Process.Kill()
	_, _ = h.server.Process.Wait()
	h.server = nil
}

// bootstrap creates the shop connection and a local storage the archive writes
// to, exactly as the console does.
func (h *archiveHarness) bootstrap() (databaseID, storageID string) {
	h.t.Helper()
	database := postJSON(h.t, "/api/databases", map[string]any{
		"name": "shop", "engine": "mysql", "host": "127.0.0.1", "port": mysqlHostPort(),
		"username": "root", "password": "dmsx-e2e", "database": "shop", "version": "8.4",
	})
	storage := postJSON(h.t, "/api/storages", map[string]any{
		"name": "local", "type": "LOCAL", "settings": map[string]string{"path": h.archiveDir},
	})
	postOK(h.t, "/api/databases/"+database["id"].(string)+"/test", nil)
	postOK(h.t, "/api/storages/"+storage["id"].(string)+"/test", nil)
	return database["id"].(string), storage["id"].(string)
}

func (h *archiveHarness) job(id string) map[string]any {
	h.t.Helper()
	var row map[string]any
	if err := json.Unmarshal(get(h.t, "/api/archive/jobs/"+id), &row); err != nil {
		h.t.Fatal(err)
	}
	return row
}

func (h *archiveHarness) batches(id string) []map[string]any {
	h.t.Helper()
	return getArray(h.t, "/api/archive/jobs/"+id+"/batches")
}

// waitJob polls one job until it reaches one of the statuses.
func (h *archiveHarness) waitJob(id string, timeout time.Duration, statuses ...string) map[string]any {
	h.t.Helper()
	want := map[string]bool{}
	for _, status := range statuses {
		want[status] = true
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		job := h.job(id)
		if status, _ := job["status"].(string); want[status] {
			return job
		}
		time.Sleep(200 * time.Millisecond)
	}
	job := h.job(id)
	h.t.Fatalf("archive %s stayed %v: %+v", id, job["status"], job)
	return nil
}

// waitUntil runs cond every 200 ms until it is true or the timeout passes.
func waitUntil(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

// makeTable fills one table with n rows; every row whose n is at most matching
// carries a 2024 timestamp and matches the archive filter.
func makeTable(t *testing.T, table string, rows, matching int) {
	t.Helper()
	mysqlExec(t, `DROP TABLE IF EXISTS `+table)
	mysqlExec(t, `CREATE TABLE `+table+` (
		id BIGINT NOT NULL PRIMARY KEY,
		note VARCHAR(64) NOT NULL,
		create_time DATETIME NOT NULL
	) ENGINE=InnoDB`)
	mysqlExec(t, fmt.Sprintf(`SET SESSION cte_max_recursion_depth = %d;
		INSERT INTO %s (id, note, create_time)
		WITH RECURSIVE seq (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < %d)
		SELECT n, CONCAT('n', n), IF(n <= %d, '2024-06-01 00:00:00', '2026-06-01 00:00:00') FROM seq`,
		rows+10, table, rows, matching))
}

func countRows(t *testing.T, table, where string) string {
	t.Helper()
	query := "SELECT COUNT(*) FROM shop." + table
	if where != "" {
		query += " WHERE " + where
	}
	return mysqlScalar(t, query)
}

func objectFiles(t *testing.T, dir, table string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "dms_archives", "shop", table, "*.parquet"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	return files
}

// A2-1: a job that does not ask for a purge stages and stops. A2-2: the purge
// that follows removes exactly the manifest's rows. A2-4: a manifest batch's
// key range is in the object and no longer in the primary table.
func TestArchiveStagesThenPurgesTheManifest(t *testing.T) {
	h := newArchiveHarness(t)
	databaseID, storageID := h.bootstrap()
	makeTable(t, "ledger", 12000, 3000)

	job := postJSON(t, "/api/archive/jobs", map[string]any{
		"databaseId": databaseID, "storageId": storageID,
		"table": "ledger", "where": "create_time < '2025-01-01'", "year": 2024,
		"batchSize": 1000, "pauseMs": 1,
	})
	staged := h.waitJob(job["id"].(string), 120*time.Second, "staged", "failed")
	if staged["status"] != "staged" {
		t.Fatalf("stage %+v", staged)
	}
	if got := staged["rowsArchived"].(float64); got != 3000 {
		t.Fatalf("rowsArchived %v", got)
	}
	if got := staged["rowsDeleted"].(float64); got != 0 {
		t.Fatalf("staging deleted %v rows", got)
	}
	if got := staged["batches"].(float64); got != 3 {
		t.Fatalf("batches %v", got)
	}
	if countRows(t, "ledger", "") != "12000" {
		t.Fatalf("staging changed the primary row count: %s", countRows(t, "ledger", ""))
	}
	if countRows(t, "ledger", "NOT (create_time < '2025-01-01')") != "9000" {
		t.Fatal("staging changed the rows outside the filter")
	}

	// A2-1: the manifest is downloadable and names every batch.
	var manifest struct {
		Complete bool `json:"complete"`
		Rows     int  `json:"rows"`
		Batches  []struct {
			Number    int      `json:"number"`
			ObjectKey string   `json:"objectKey"`
			MD5       string   `json:"md5"`
			Rows      int      `json:"rows"`
			FirstKey  []string `json:"firstKey"`
			LastKey   []string `json:"lastKey"`
		} `json:"batches"`
	}
	if err := json.Unmarshal(get(t, "/api/archive/jobs/"+job["id"].(string)+"/manifest"), &manifest); err != nil {
		t.Fatal(err)
	}
	if !manifest.Complete || manifest.Rows != 3000 || len(manifest.Batches) != 3 {
		t.Fatalf("manifest %+v", manifest)
	}
	for _, batch := range manifest.Batches {
		if batch.ObjectKey == "" || batch.MD5 == "" || batch.Rows != 1000 || len(batch.FirstKey) != 1 || len(batch.LastKey) != 1 {
			t.Fatalf("batch %+v", batch)
		}
	}
	if manifest.Batches[0].FirstKey[0] != "1" || manifest.Batches[0].LastKey[0] != "1000" {
		t.Fatalf("batch range %v..%v", manifest.Batches[0].FirstKey, manifest.Batches[0].LastKey)
	}
	// The checkpoint the batch list keeps is the same row count as the object.
	checkpoints := h.batches(job["id"].(string))
	if len(checkpoints) != 3 {
		t.Fatalf("checkpoints %d", len(checkpoints))
	}
	for _, checkpoint := range checkpoints {
		if checkpoint["rows"].(float64) != 1000 || checkpoint["md5"].(string) == "" {
			t.Fatalf("checkpoint %+v", checkpoint)
		}
	}
	if objects := objectFiles(t, h.archiveDir, "ledger"); len(objects) != 3 {
		t.Fatalf("objects %v", objects)
	}

	// A2-4: the first batch's key range is readable from the archive and
	// present in the primary table before the purge.
	rows := postColdRows(t, "/api/cold-query", map[string]any{
		"databaseId": databaseID, "storageId": storageID,
		"table": "ledger", "where": "id = 1000", "limit": 10,
	})
	if len(rows) != 1 || fmt.Sprint(rows[0]["note"]) != "n1000" {
		t.Fatalf("cold query before purge %#v", rows)
	}
	if countRows(t, "ledger", "id IN (1, 1000)") != "2" {
		t.Fatal("the archived key range is not in the primary table before the purge")
	}

	// A2-2: purge deletes exactly the manifest's rows.
	purged := postJSON(t, "/api/archive/jobs/"+job["id"].(string)+"/purge", nil)
	if purged["status"] != "purging" {
		t.Fatalf("purge did not start: %+v", purged)
	}
	done := h.waitJob(job["id"].(string), 180*time.Second, "purged", "failed")
	if done["status"] != "purged" || done["purgeStatus"] != "done" {
		t.Fatalf("purge %+v", done)
	}
	if got := done["rowsDeleted"].(float64); got != 3000 {
		t.Fatalf("rowsDeleted %v", got)
	}
	if got := countRows(t, "ledger", ""); got != "9000" {
		t.Fatalf("rows after purge %s", got)
	}
	if got := countRows(t, "ledger", "NOT (create_time < '2025-01-01')"); got != "9000" {
		t.Fatalf("rows outside the filter changed: %s", got)
	}
	if got := countRows(t, "ledger", "id IN (1, 1000)"); got != "0" {
		t.Fatalf("the archived key range is still in the primary table: %s", got)
	}
	// A2-4: the object still holds what the checkpoint sealed.
	rows = postColdRows(t, "/api/cold-query", map[string]any{
		"databaseId": databaseID, "storageId": storageID,
		"table": "ledger", "where": "id = 1000", "limit": 10,
	})
	if len(rows) != 1 || fmt.Sprint(rows[0]["note"]) != "n1000" {
		t.Fatalf("cold query after purge %#v", rows)
	}
	for _, checkpoint := range h.batches(job["id"].(string)) {
		if checkpoint["deletedRows"].(float64) != checkpoint["rows"].(float64) {
			t.Fatalf("checkpoint %+v was not fully purged", checkpoint)
		}
	}
	audit := string(get(t, "/api/audit"))
	if !strings.Contains(audit, "archive.purge.start") {
		t.Fatalf("the purge is not in the audit log: %s", audit)
	}
}

// A2-3: kill the process in the middle of a staging pass. The restart
// continues from the last sealed batch, the sums add up, and no object or row
// is handled twice.
func TestArchiveResumesAfterKill(t *testing.T) {
	rows := 60000
	batch := 1000
	if os.Getenv("DMSX_E2E_HUNDRED_MILLION") == "1" {
		rows = 1000000
		batch = 20000
	}
	h := newArchiveHarness(t)
	databaseID, storageID := h.bootstrap()
	makeTable(t, "journal", rows, rows)
	if got := countRows(t, "journal", ""); got != fmt.Sprint(rows) {
		t.Fatalf("the fixture holds %s rows, want %d", got, rows)
	}
	t.Logf("staging %d rows in %d batches of %d", rows, rows/batch, batch)

	job := postJSON(t, "/api/archive/jobs", map[string]any{
		"databaseId": databaseID, "storageId": storageID,
		"table": "journal", "where": "id > 0", "year": 2024,
		"batchSize": batch, "pauseMs": 5,
	})
	id := job["id"].(string)
	// Kill between batches: after the first checkpoint is written and before
	// the pass reaches the end.
	waitUntil(t, "the first sealed batch", 120*time.Second, func() bool {
		saved := h.job(id)
		return saved["batches"].(float64) >= 1
	})
	beforeKill := h.job(id)
	if status := beforeKill["status"].(string); status != "running" && status != "staged" {
		t.Fatalf("status just before the kill: %s", status)
	}
	sealedBefore := beforeKill["batches"].(float64)
	h.kill()
	// A killed process leaves rows in the primary table: staging never deletes.
	if got := countRows(t, "journal", ""); got != fmt.Sprint(rows) {
		t.Fatalf("rows after the kill %s", got)
	}

	h.start()
	resumed := h.waitJob(id, 30*time.Minute, "staged", "failed")
	if resumed["status"] != "staged" {
		t.Fatalf("resume %+v", resumed)
	}
	if resumed["resumedAt"] == nil {
		t.Fatal("the job does not record that it was resumed")
	}
	if sealedBefore >= float64(rows/batch) {
		t.Fatalf("the pass finished before the kill: %v batches", sealedBefore)
	}
	if got := resumed["rowsArchived"].(float64); got != float64(rows) {
		t.Fatalf("rowsArchived %v, want %d", got, rows)
	}
	// Staging never deletes, so the primary table is still whole.
	if got := countRows(t, "journal", ""); got != fmt.Sprint(rows) {
		t.Fatalf("rows after the resumed staging: %s", got)
	}
	checkpoints := h.batches(id)
	wantBatches := rows / batch
	if len(checkpoints) != wantBatches {
		t.Fatalf("%d checkpoints, want %d", len(checkpoints), wantBatches)
	}
	seen := map[string]bool{}
	for _, checkpoint := range checkpoints {
		key := checkpoint["objectKey"].(string)
		if seen[key] {
			t.Fatalf("duplicate object %s", key)
		}
		seen[key] = true
	}
	if objects := objectFiles(t, h.archiveDir, "journal"); len(objects) != wantBatches {
		t.Fatalf("%d objects, want %d", len(objects), wantBatches)
	}

	purged := postJSON(t, "/api/archive/jobs/"+id+"/purge", nil)
	if purged["status"] != "purging" {
		t.Fatalf("purge did not start: %+v", purged)
	}
	done := h.waitJob(id, 30*time.Minute, "purged", "failed")
	if done["status"] != "purged" {
		t.Fatalf("purge %+v", done)
	}
	// No row was counted twice: the delete totals the staged rows exactly.
	if got := done["rowsDeleted"].(float64); got != float64(rows) {
		t.Fatalf("rowsDeleted %v, want %d", got, rows)
	}
	if got := countRows(t, "journal", ""); got != "0" {
		t.Fatalf("rows left after purge: %s", got)
	}
}

// A2-5: a restore puts the purged rows back, is idempotent, and restores the
// table checksum. A2-6: the cold query still finds the same rows afterwards.
func TestArchiveRestorePutsRowsBack(t *testing.T) {
	h := newArchiveHarness(t)
	databaseID, storageID := h.bootstrap()
	makeTable(t, "books", 12000, 3000)

	checksumBefore := mysqlScalar(t, "CHECKSUM TABLE shop.books")
	job := postJSON(t, "/api/archive/jobs", map[string]any{
		"databaseId": databaseID, "storageId": storageID,
		"table": "books", "where": "create_time < '2025-01-01'", "year": 2024,
		"batchSize": 1000, "pauseMs": 1, "purge": true,
	})
	id := job["id"].(string)
	done := h.waitJob(id, 180*time.Second, "purged", "failed")
	if done["status"] != "purged" {
		t.Fatalf("stage+purge %+v", done)
	}
	if got := countRows(t, "books", ""); got != "9000" {
		t.Fatalf("rows after purge %s", got)
	}
	coldBefore := postColdRows(t, "/api/cold-query", map[string]any{
		"databaseId": databaseID, "storageId": storageID,
		"table": "books", "where": "id < 101", "limit": 100,
	})
	if len(coldBefore) != 100 {
		t.Fatalf("cold query before the restore returned %d rows", len(coldBefore))
	}

	// The default is a dry run: it counts and writes nothing.
	dry := postJSON(t, "/api/archive/jobs/"+id+"/restore", map[string]any{})
	if dry["dryRun"] != true {
		t.Fatalf("restore without apply was not a dry run: %+v", dry)
	}
	finished := waitRestoreHistory(t, dry["id"].(string), 120*time.Second)
	if finished["status"] != "success" || finished["rows"].(float64) != 3000 || finished["inserted"].(float64) != 0 {
		t.Fatalf("dry run %+v", finished)
	}
	if got := countRows(t, "books", ""); got != "9000" {
		t.Fatalf("the dry run wrote rows: %s", got)
	}

	apply := postJSON(t, "/api/archive/jobs/"+id+"/restore", map[string]any{"apply": true})
	finished = waitRestoreHistory(t, apply["id"].(string), 180*time.Second)
	if finished["status"] != "success" || finished["inserted"].(float64) != 3000 {
		t.Fatalf("restore %+v", finished)
	}
	if got := countRows(t, "books", ""); got != "12000" {
		t.Fatalf("rows after the restore %s", got)
	}
	if got := mysqlScalar(t, "CHECKSUM TABLE shop.books"); got != checksumBefore {
		t.Fatalf("checksum %s, want %s", got, checksumBefore)
	}
	// Restoring again must not duplicate a row.
	again := postJSON(t, "/api/archive/jobs/"+id+"/restore", map[string]any{"apply": true})
	finished = waitRestoreHistory(t, again["id"].(string), 180*time.Second)
	if finished["status"] != "success" || finished["inserted"].(float64) != 0 {
		t.Fatalf("second restore %+v", finished)
	}
	if got := countRows(t, "books", ""); got != "12000" {
		t.Fatalf("the second restore duplicated rows: %s", got)
	}
	// A2-6: the archive still answers the same way.
	coldAfter := postColdRows(t, "/api/cold-query", map[string]any{
		"databaseId": databaseID, "storageId": storageID,
		"table": "books", "where": "id < 101", "limit": 100,
	})
	if len(coldAfter) != len(coldBefore) {
		t.Fatalf("cold query returned %d rows before and %d after the restore", len(coldBefore), len(coldAfter))
	}
}

// A2-8: the pass waits while Threads_running is over the ceiling, and the
// sentinel stops it between batches in under five seconds. Sentinels and
// thread pressure are the two low-impact controls this fixture can drive; the
// replication lag needs a replica, which the fixture does not have.
func TestArchiveThrottlesAndStopsOnSentinel(t *testing.T) {
	h := newArchiveHarness(t)
	databaseID, storageID := h.bootstrap()
	makeTable(t, "metrics", 20000, 20000)
	makeTable(t, "metrics2", 30000, 30000)

	// The ceiling is absolute, as pt-archiver's --max-load is, so it is set
	// from this fixture's idle baseline rather than from 1: a stock MySQL
	// already reports two running threads (its own scheduler and a probe).
	// The reading itself is a running thread, so the idle baseline without
	// the probe is one less. The ceiling is set there: an idle server passes,
	// and one busy thread holds the pass.
	probe, err := strconv.Atoi(mysqlScalar(t,
		"SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Threads_running'"))
	if err != nil {
		t.Fatal(err)
	}
	ceiling := probe - 1
	if ceiling < 1 {
		ceiling = 1
	}
	// One query that keeps a thread busy pushes the server over the ceiling
	// for as long as it runs. The pass is started only once that query is
	// really running: `docker compose exec` needs a moment to reach the
	// server, and a pass that finishes first would never see the pressure.
	var sleeper sync.WaitGroup
	sleeper.Add(1)
	go func() {
		defer sleeper.Done()
		_ = exec.Command("docker", "compose", "-f", "docker-compose.yml", "-p", e2eProject(), "exec", "-T", "mysql",
			"mysql", "-uroot", "-pdmsx-e2e", "-e", "SELECT SLEEP(8)").Run()
	}()
	waitUntil(t, "the sleeping query to hold a thread", 60*time.Second, func() bool {
		return mysqlScalar(t, "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE INFO LIKE 'SELECT SLEEP%'") == "1"
	})
	time.Sleep(500 * time.Millisecond)

	throttled := postJSON(t, "/api/archive/jobs", map[string]any{
		"databaseId": databaseID, "storageId": storageID,
		"table": "metrics", "where": "id > 0", "year": 2024,
		"batchSize": 2000, "pauseMs": 1, "maxThreadsRunning": ceiling,
	})
	done := h.waitJob(throttled["id"].(string), 180*time.Second, "staged", "failed")
	sleeper.Wait()
	if done["status"] != "staged" {
		t.Fatalf("throttled pass %+v", done)
	}
	waits, _ := done["waits"].(float64)
	threads, _ := done["lastThreadsRunning"].(float64)
	if waits < 1 {
		t.Fatalf("the pass never waited while a thread was busy: %+v", done)
	}
	if threads < 1 {
		t.Fatalf("the Threads_running sample was not recorded: %+v", done)
	}

	// Sentinel: a run of 30 batches at 1000 rows stops soon after the stop
	// call, keeps its batches, and resumes to the end.
	sentinel := postJSON(t, "/api/archive/jobs", map[string]any{
		"databaseId": databaseID, "storageId": storageID,
		"table": "metrics2", "where": "id > 0", "year": 2024,
		"batchSize": 1000, "pauseMs": 300,
	})
	id := sentinel["id"].(string)
	waitUntil(t, "the first sealed batch of the sentinel run", 120*time.Second, func() bool {
		return h.job(id)["batches"].(float64) >= 1
	})
	asked := time.Now()
	postOK(t, "/api/archive/jobs/"+id+"/stop", nil)
	stopped := h.waitJob(id, 60*time.Second, "stopped", "failed")
	took := time.Since(asked)
	if stopped["status"] != "stopped" || stopped["stopReason"] != "sentinel" {
		t.Fatalf("stop %+v", stopped)
	}
	if took > 5*time.Second {
		t.Fatalf("the sentinel took %s to stop the pass", took)
	}
	if batches := stopped["batches"].(float64); batches >= 30 {
		t.Fatalf("the pass had already finished: %v batches", batches)
	}
	if got := countRows(t, "metrics2", ""); got != "30000" {
		t.Fatalf("the stopped pass deleted rows: %s", got)
	}

	resumed := postJSON(t, "/api/archive/jobs/"+id+"/resume", nil)
	if resumed["status"] != "queued" {
		t.Fatalf("resume did not queue: %+v", resumed)
	}
	finished := h.waitJob(id, 180*time.Second, "staged", "failed")
	if finished["status"] != "staged" {
		t.Fatalf("resumed pass %+v", finished)
	}
	if got := finished["rowsArchived"].(float64); got != 30000 {
		t.Fatalf("resumed rowsArchived %v", got)
	}
	if got := finished["batches"].(float64); got != 30 {
		t.Fatalf("the resumed pass sealed %v batches", got)
	}
	// The resumed pass is still a staging pass: every row stays in the table,
	// and the batch numbering carries on from the checkpoint instead of
	// starting over at 1.
	if got := countRows(t, "metrics2", ""); got != "30000" {
		t.Fatalf("the resumed pass deleted rows: %s", got)
	}
	numbered := h.batches(id)
	if len(numbered) != 30 {
		t.Fatalf("checkpoints after the resume: %d", len(numbered))
	}
	for index, checkpoint := range numbered {
		if checkpoint["number"].(float64) != float64(index+1) {
			t.Fatalf("checkpoint %d is numbered %v", index+1, checkpoint["number"])
		}
	}
}

// A filter that matches no row is a finished pass, not a failure: it seals no
// batch, writes no manifest, and a plan that asked for a purge records that
// there was nothing to delete.
func TestArchiveWithNothingToArchive(t *testing.T) {
	h := newArchiveHarness(t)
	databaseID, storageID := h.bootstrap()
	makeTable(t, "quiet", 5000, 0)

	job := postJSON(t, "/api/archive/jobs", map[string]any{
		"databaseId": databaseID, "storageId": storageID,
		"table": "quiet", "where": "create_time < '2025-01-01'", "year": 2024,
		"batchSize": 1000, "pauseMs": 1, "purge": true,
	})
	done := h.waitJob(job["id"].(string), 120*time.Second, "staged", "failed")
	if done["status"] != "staged" {
		t.Fatalf("an empty pass %+v", done)
	}
	if got := done["rowsArchived"].(float64); got != 0 {
		t.Fatalf("an empty pass archived %v rows", got)
	}
	if done["purgeStatus"] != "skipped" {
		t.Fatalf("an empty pass with purge %+v", done)
	}
	if key, _ := done["manifestKey"].(string); key != "" {
		t.Fatalf("an empty pass wrote a manifest: %s", key)
	}
	if got := countRows(t, "quiet", ""); got != "5000" {
		t.Fatalf("an empty pass changed the table: %s", got)
	}
	if objects := objectFiles(t, h.archiveDir, "quiet"); len(objects) != 0 {
		t.Fatalf("an empty pass wrote objects: %v", objects)
	}
}

// A2-7: a schema change on the table an archive is purging queues, and the
// run record and the audit log say what it waited for.
func TestArchivePurgeQueuesTheSchemaChange(t *testing.T) {
	h := newArchiveHarness(t)
	databaseID, storageID := h.bootstrap()
	makeTable(t, "payments", 60000, 60000)

	job := postJSON(t, "/api/archive/jobs", map[string]any{
		"databaseId": databaseID, "storageId": storageID,
		"table": "payments", "where": "id > 0", "year": 2024,
		"batchSize": 2000, "pauseMs": 1,
	})
	id := job["id"].(string)
	staged := h.waitJob(id, 300*time.Second, "staged", "failed")
	if staged["status"] != "staged" {
		t.Fatalf("stage %+v", staged)
	}
	postJSON(t, "/api/archive/jobs/"+id+"/purge", nil)
	// Let the purge take the lane before the schema change is asked for.
	time.Sleep(500 * time.Millisecond)
	if h.job(id)["status"] != "purging" {
		t.Fatalf("the purge is not running: %+v", h.job(id))
	}

	ddl := postJSON(t, "/api/ddl/runs", map[string]any{
		"databaseId": databaseID,
		"statement":  "ALTER TABLE payments ADD COLUMN flag INT NOT NULL DEFAULT 0",
		"execute":    true,
		"chunkSize":  1000,
	})
	ddlID := ddl["id"].(string)
	// The purge holds the lane for as long as it runs, so the schema change
	// reports queued and never starts beside it.
	queued := false
	for h.job(id)["status"] == "purging" {
		switch status := ddlRun(t, ddlID)["status"]; status {
		case "queued":
			queued = true
		case "running":
			t.Fatal("the schema change ran beside the purge")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !queued {
		t.Fatal("the purge ended before the schema change was queued")
	}

	finished := h.waitJob(id, 300*time.Second, "purged", "failed")
	if finished["status"] != "purged" {
		t.Fatalf("purge %+v", finished)
	}
	// The statement that waited now runs. MySQL can add this column in place,
	// so it may finish without reaching the cut-over; when it cannot, gh-ost
	// copies the emptied table and stops there for a release nobody is here to
	// give.
	deadline := time.Now().Add(120 * time.Second)
	for {
		row := ddlRun(t, ddlID)
		if row["phase"] == "awaiting_cutover" {
			postOK(t, "/api/ddl/runs/"+ddlID+"/cutover", nil)
			break
		}
		if row["status"] != "queued" && row["status"] != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the schema change never started after the purge: %+v", row)
		}
		time.Sleep(200 * time.Millisecond)
	}
	applied := waitDDL(t, ddlID)
	if applied["status"] != "success" {
		t.Fatalf("schema change after the purge %+v", applied)
	}
	if waited, _ := applied["waitedFor"].(string); !strings.Contains(waited, "archive "+id) {
		t.Fatalf("waitedFor %v", applied["waitedFor"])
	}
	audit := string(get(t, "/api/audit"))
	if !strings.Contains(audit, "ddl.lane") || !strings.Contains(audit, "archive "+id) {
		t.Fatalf("the audit log does not say the schema change waited for the archive: %s", audit)
	}
	if got := countRows(t, "payments", ""); got != "0" {
		t.Fatalf("rows left after the purge: %s", got)
	}
}

func waitRestoreHistory(t *testing.T, id string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, row := range getArray(t, "/api/archive/restores") {
			if row["id"] == id && row["status"] != "running" {
				return row
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("archive restore did not finish")
	return nil
}
