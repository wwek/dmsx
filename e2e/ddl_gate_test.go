//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// startStack brings the MySQL container and one dmsx process up. Every test in
// this file reads the API of that process and the tables of that container.
func startStack(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatal("docker is required")
	}
	if err := compose("up", "-d", "--wait"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = compose("down", "-v") })
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "dmsx")
	build := exec.Command("go", "build", "-o", bin, "./cmd/dmsx")
	build.Dir = root
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		t.Fatal(err)
	}
	server := exec.Command(bin)
	server.Env = append(os.Environ(), "DMSX_ADDR=127.0.0.1:18080", "DMSX_DATA="+t.TempDir())
	server.Stdout, server.Stderr = os.Stdout, os.Stderr
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = server.Process.Kill()
		_, _ = server.Process.Wait()
	})
	waitHealthy(t, "http://127.0.0.1:18080/api/health")
	sessionCookie = ""
	signIn(t)
}

// shopConnection registers the container as one instance and checks it answers.
func shopConnection(t *testing.T) map[string]any {
	t.Helper()
	database := postJSON(t, "/api/databases", map[string]any{
		"name": "shop", "engine": "mysql", "host": "127.0.0.1", "port": 13306,
		"username": "root", "password": "dmsx-e2e", "database": "shop", "version": "8.4",
	})
	postOK(t, "/api/databases/"+database["id"].(string)+"/test", nil)
	return database
}

// seedTable creates one table with count rows, so a copy takes long enough to
// watch and a checksum means something.
func seedTable(t *testing.T, table string, count int) {
	t.Helper()
	mysqlExec(t, fmt.Sprintf(`CREATE TABLE %s (
		id BIGINT NOT NULL PRIMARY KEY,
		payload VARCHAR(120) NOT NULL,
		created_at DATETIME NOT NULL
	) ENGINE=InnoDB`, table))
	mysqlExec(t, fmt.Sprintf(`SET SESSION cte_max_recursion_depth = %d;
		INSERT INTO %s (id, payload, created_at)
		WITH RECURSIVE seq (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < %d)
		SELECT n, CONCAT('row-', n), '2024-01-01 00:00:00' FROM seq`, count+1, table, count))
	if rows := mysqlScalar(t, "SELECT COUNT(*) FROM shop."+table); rows != fmt.Sprint(count) {
		t.Fatalf("%s holds %s rows, want %d", table, rows, count)
	}
}

func tableChecksum(t *testing.T, table string) string {
	t.Helper()
	fields := strings.Split(mysqlScalar(t, "CHECKSUM TABLE shop."+table), "\t")
	return fields[len(fields)-1]
}

func tableExists(t *testing.T, table string) bool {
	t.Helper()
	return mysqlScalar(t, fmt.Sprintf(
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='shop' AND table_name='%s'", table)) != "0"
}

func columnExists(t *testing.T, table, column string) bool {
	t.Helper()
	return mysqlScalar(t, fmt.Sprintf(
		"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema='shop' AND table_name='%s' AND column_name='%s'",
		table, column)) != "0"
}

// ddlRun reads one run out of the list endpoint, which is what the console
// reads as well.
func ddlRun(t *testing.T, id string) map[string]any {
	t.Helper()
	for _, row := range getArray(t, "/api/ddl/runs") {
		if row["id"] == id {
			return row
		}
	}
	t.Fatalf("run %s is not in the list", id)
	return nil
}

// waitPhase waits until the run reports the named phase and is still running.
func waitPhase(t *testing.T, id, phase string, within time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		row := ddlRun(t, id)
		if row["status"] != "running" && row["status"] != "queued" {
			t.Fatalf("the run ended as %v before it reached %s: %+v", row["status"], phase, row)
		}
		if row["phase"] == phase {
			return row
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("the run never reached phase %s", phase)
	return nil
}

func waitDDLStatus(t *testing.T, id string, within time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		row := ddlRun(t, id)
		if row["status"] != "running" && row["status"] != "queued" {
			return row
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("the run never ended: %+v", ddlRun(t, id))
	return nil
}

// A structure change that has to rebuild the table stops before the swap. The
// live table keeps its old definition until a person releases the cut-over, and
// the rollback puts the table back exactly as it was.
func TestMySQLDDLCutoverGateAndRollback(t *testing.T) {
	if ghOstPath() == "" {
		t.Fatal("gh-ost is required for this test; install it or point DMSX_GH_OST at it")
	}
	startStack(t)
	database := shopConnection(t)
	seedTable(t, "gate_big", 120000)

	countBefore := mysqlScalar(t, "SELECT COUNT(*) FROM shop.gate_big")
	sumBefore := tableChecksum(t, "gate_big")

	run := postJSON(t, "/api/ddl/runs", map[string]any{
		"databaseId": database["id"],
		"statement":  "ALTER TABLE gate_big MODIFY COLUMN created_at DATETIME(3) NOT NULL",
		"tool":       "gh-ost",
		"chunkSize":  2000,
		"execute":    true,
	})
	id := run["id"].(string)
	waiting := waitPhase(t, id, "awaiting_cutover", 120*time.Second)
	t.Logf("the gate compared %v rows with key checksum %v", waiting["gateRows"], waiting["gateChecksum"])

	// The copy is done and the tables are untouched: this is the gate.
	if waiting["copied"].(float64) < 120000 {
		t.Fatalf("the copy did not finish before the gate: %+v", waiting)
	}
	if definition := strings.ToLower(mysqlScalar(t, "SHOW CREATE TABLE shop.gate_big")); strings.Contains(definition, "datetime(3)") {
		t.Fatal("the live table already shows the new definition before the cut-over")
	}
	if !tableExists(t, "_gate_big_gho") {
		t.Fatal("the ghost table is missing while the cut-over waits")
	}
	if tableExists(t, "_gate_big_del") {
		t.Fatal("an old table exists before the cut-over happened")
	}

	released := time.Now()
	postOK(t, "/api/ddl/runs/"+id+"/cutover", nil)
	finished := waitDDLStatus(t, id, 60*time.Second)
	if finished["status"] != "success" {
		t.Fatalf("the run did not cut over: %+v", finished)
	}
	if took := time.Since(released); took > 10*time.Second {
		t.Fatalf("the cut-over took %s after the release, want 10s or less", took)
	} else {
		t.Logf("the swap took %s after the release", took.Round(time.Millisecond))
	}
	if definition := strings.ToLower(mysqlScalar(t, "SHOW CREATE TABLE shop.gate_big")); !strings.Contains(definition, "datetime(3)") {
		t.Fatalf("the live table did not take the change:\n%s", definition)
	}
	if !tableExists(t, "_gate_big_del") {
		t.Fatal("the old table was not kept as the material a rollback needs")
	}
	if rows := mysqlScalar(t, "SELECT COUNT(*) FROM shop.gate_big"); rows != countBefore {
		t.Fatalf("rows after the cut-over %s, want %s", rows, countBefore)
	}
	if ghost := finished["ghostTable"]; ghost != "_gate_big_gho" && ghost != "" {
		t.Fatalf("the run named the ghost table %v", ghost)
	}

	rollback := postJSON(t, "/api/ddl/runs/"+id+"/rollback", nil)
	if rollback["rollbackStatus"] != "running" {
		t.Fatalf("the rollback did not start: %+v", rollback)
	}
	rolled := waitRollback(t, id, 120*time.Second)
	if rolled["rollbackStatus"] != "success" {
		t.Fatalf("the rollback failed: %+v", rolled)
	}
	create := strings.ToLower(mysqlScalar(t, "SHOW CREATE TABLE shop.gate_big"))
	if strings.Contains(create, "datetime(3)") {
		t.Fatalf("the table still carries the change after the rollback:\n%s", create)
	}
	if rows := mysqlScalar(t, "SELECT COUNT(*) FROM shop.gate_big"); rows != countBefore {
		t.Fatalf("rows after the rollback %s, want %s", rows, countBefore)
	}
	if sum := tableChecksum(t, "gate_big"); sum != sumBefore {
		t.Fatalf("checksum after the rollback %s, want %s", sum, sumBefore)
	}
	if tableExists(t, "_gate_big_del") {
		t.Fatal("the old table survived the rollback")
	}
	for _, row := range getArray(t, "/api/audit") {
		if row["action"] == "ddl.rollback" {
			return
		}
	}
	t.Fatal("the rollback is not in the audit")
}

func waitRollback(t *testing.T, id string, within time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		row := ddlRun(t, id)
		if status, _ := row["rollbackStatus"].(string); status != "" && status != "running" {
			return row
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("the rollback never ended: %+v", ddlRun(t, id))
	return nil
}

// Nobody released the cut-over, so the run ends without swapping anything: the
// ghost table stays for diagnosis and no old table is created.
func TestMySQLDDLCutoverTimeout(t *testing.T) {
	if ghOstPath() == "" {
		t.Fatal("gh-ost is required for this test; install it or point DMSX_GH_OST at it")
	}
	startStack(t)
	database := shopConnection(t)
	seedTable(t, "timeout_big", 60000)

	run := postJSON(t, "/api/ddl/runs", map[string]any{
		"databaseId":            database["id"],
		"statement":             "ALTER TABLE timeout_big MODIFY COLUMN created_at DATETIME(3) NOT NULL",
		"tool":                  "gh-ost",
		"chunkSize":             2000,
		"execute":               true,
		"cutoverTimeoutSeconds": 5,
	})
	id := run["id"].(string)
	waitPhase(t, id, "awaiting_cutover", 120*time.Second)

	ended := waitDDLStatus(t, id, 60*time.Second)
	t.Logf("nobody released the cut-over; the run ended as %v and said: %v", ended["status"], ended["error"])
	if ended["status"] != "failed" {
		t.Fatalf("a cut-over nobody released did not fail: %+v", ended)
	}
	message, _ := ended["error"].(string)
	if !strings.Contains(message, "released the cut-over") {
		t.Fatalf("the failure does not explain the timeout: %q", message)
	}
	if ended["panicked"] != true {
		t.Fatalf("the run did not record that it was stopped without cleanup: %+v", ended)
	}
	if !tableExists(t, "_timeout_big_gho") {
		t.Fatal("the ghost table was not kept for diagnosis")
	}
	if tableExists(t, "_timeout_big_del") {
		t.Fatal("an old table exists although nothing was swapped")
	}
	if strings.Contains(strings.ToUpper(mysqlScalar(t, "SHOW CREATE TABLE shop.timeout_big")), "VARCHAR(160)") {
		t.Fatal("the live table took the change without a release")
	}
}

// The default wait is half an hour. This is the path of
// TestMySQLDDLCutoverTimeout with the sitting-out nobody wants in a suite, so it
// runs only when asked.
func TestMySQLDDLCutoverTimeoutAtDefault(t *testing.T) {
	if os.Getenv("DMSX_E2E_LONG_TIMEOUT") == "" {
		t.Skip("set DMSX_E2E_LONG_TIMEOUT=1 to sit out the default thirty-minute cut-over wait")
	}
	if ghOstPath() == "" {
		t.Fatal("gh-ost is required for this test; install it or point DMSX_GH_OST at it")
	}
	startStack(t)
	database := shopConnection(t)
	seedTable(t, "long_wait", 60000)

	run := postJSON(t, "/api/ddl/runs", map[string]any{
		"databaseId": database["id"],
		"statement":  "ALTER TABLE long_wait MODIFY COLUMN created_at DATETIME(3) NOT NULL",
		"tool":       "gh-ost",
		"chunkSize":  2000,
		"execute":    true,
	})
	id := run["id"].(string)
	waiting := waitPhase(t, id, "awaiting_cutover", 180*time.Second)
	if got := int64(waiting["cutoverTimeoutSeconds"].(float64)); got != 1800 {
		t.Fatalf("the run waits %d seconds for a release, want the 1800-second default", got)
	}

	ended := waitDDLStatus(t, id, 40*time.Minute)
	waited := at(t, ended, "finishedAt").Sub(at(t, waiting, "startedAt"))
	t.Logf("nobody released the cut-over; the run ended as %v %s after it started waiting: %v", ended["status"], waited.Round(time.Second), ended["error"])
	if ended["status"] != "failed" {
		t.Fatalf("a cut-over nobody released did not fail: %+v", ended)
	}
	if message, _ := ended["error"].(string); !strings.Contains(message, "released the cut-over") {
		t.Fatalf("the failure does not explain the timeout: %q", message)
	}
	if ended["panicked"] != true {
		t.Fatalf("the run did not record that it was stopped without cleanup: %+v", ended)
	}
	if !tableExists(t, "_long_wait_gho") {
		t.Fatal("the ghost table was not kept for diagnosis")
	}
	if tableExists(t, "_long_wait_del") {
		t.Fatal("an old table exists although nothing was swapped")
	}
	if definition := strings.ToLower(mysqlScalar(t, "SHOW CREATE TABLE shop.long_wait")); strings.Contains(definition, "datetime(3)") {
		t.Fatalf("the live table took the change nobody released:\n%s", definition)
	}
}

// A common ALTER never needs the copy: MySQL changes it in place, so the run
// finishes in seconds, leaves no shadow table, and the row versions grow by one.
func TestMySQLDDLInstantPath(t *testing.T) {
	startStack(t)
	database := shopConnection(t)
	seedTable(t, "instant_big", 1000000)
	before := mysqlScalar(t, fmt.Sprintf(
		"SELECT TOTAL_ROW_VERSIONS FROM information_schema.INNODB_TABLES WHERE NAME='shop/instant_big'"))
	countBefore := mysqlScalar(t, "SELECT COUNT(*) FROM shop.instant_big")

	started := time.Now()
	run := postJSON(t, "/api/ddl/runs", map[string]any{
		"databaseId": database["id"],
		"statement":  "ALTER TABLE instant_big ADD COLUMN note varchar(32)",
		"tool":       "gh-ost",
		"execute":    true,
	})
	ended := waitDDLStatus(t, run["id"].(string), 60*time.Second)
	took := time.Since(started)
	if ended["status"] != "success" {
		t.Fatalf("the instant path did not finish the change: %+v", ended)
	}
	if took > 5*time.Second {
		t.Fatalf("ADD COLUMN on a million rows took %s; the instant path did not run: %+v", took, ended["fastPath"])
	}
	fast, _ := ended["fastPath"].(map[string]any)
	if fast == nil || fast["algorithm"] != "INSTANT" || fast["applied"] != true {
		t.Fatalf("the run did not record an applied INSTANT change: %+v", ended["fastPath"])
	}
	if !columnExists(t, "instant_big", "note") {
		t.Fatal("the column is missing after the change")
	}
	if tableExists(t, "_instant_big_gho") || tableExists(t, "_instant_big_del") {
		t.Fatal("the instant path left a shadow table behind")
	}
	if rows := mysqlScalar(t, "SELECT COUNT(*) FROM shop.instant_big"); rows != countBefore {
		t.Fatalf("rows after the change %s, want %s", rows, countBefore)
	}
	after := mysqlScalar(t, fmt.Sprintf(
		"SELECT TOTAL_ROW_VERSIONS FROM information_schema.INNODB_TABLES WHERE NAME='shop/instant_big'"))
	if before == after {
		t.Fatalf("the row version count did not grow: %s", after)
	}
	t.Logf("ADD COLUMN on %s rows took %s, row versions %s -> %s", countBefore, took.Round(time.Millisecond), before, after)
	if rows := mysqlScalar(t, "SELECT COUNT(*) FROM shop.instant_big WHERE payload <> CONCAT('row-', id)"); rows != "0" {
		t.Fatalf("%s rows lost their payload", rows)
	}
}

// A hundred million rows take an added column through MySQL's instant
// algorithm: seconds instead of a copy, without a shadow table. Building the
// table costs minutes and several gigabytes, so this runs only when asked.
func TestMySQLDDLInstantOnHundredMillionRows(t *testing.T) {
	if os.Getenv("DMSX_E2E_HUNDRED_MILLION") == "" {
		t.Skip("set DMSX_E2E_HUNDRED_MILLION=1 to build a hundred million rows and add a column to them")
	}
	startStack(t)
	database := shopConnection(t)
	seedLargeTable(t, "huge_alter", 100_000_000)
	before := mysqlScalar(t, fmt.Sprintf(
		"SELECT TOTAL_ROW_VERSIONS FROM information_schema.INNODB_TABLES WHERE NAME='shop/huge_alter'"))
	countBefore := mysqlScalar(t, "SELECT COUNT(*) FROM shop.huge_alter")

	started := time.Now()
	run := postJSON(t, "/api/ddl/runs", map[string]any{
		"databaseId": database["id"],
		"statement":  "ALTER TABLE huge_alter ADD COLUMN note varchar(32)",
		"tool":       "gh-ost",
		"execute":    true,
	})
	ended := waitDDLStatus(t, run["id"].(string), 120*time.Second)
	took := time.Since(started)
	if ended["status"] != "success" {
		t.Fatalf("the instant path did not finish the change: %+v", ended)
	}
	if took > 5*time.Second {
		t.Fatalf("ADD COLUMN on a hundred million rows took %s; the instant path did not run: %+v", took, ended["fastPath"])
	}
	fast, _ := ended["fastPath"].(map[string]any)
	if fast == nil || fast["algorithm"] != "INSTANT" || fast["applied"] != true {
		t.Fatalf("the run did not record an applied INSTANT change: %+v", ended["fastPath"])
	}
	if !columnExists(t, "huge_alter", "note") {
		t.Fatal("the column is missing after the change")
	}
	if tableExists(t, "_huge_alter_gho") || tableExists(t, "_huge_alter_del") {
		t.Fatal("the instant path left a shadow table behind")
	}
	if rows := mysqlScalar(t, "SELECT COUNT(*) FROM shop.huge_alter"); rows != countBefore {
		t.Fatalf("rows after the change %s, want %s", rows, countBefore)
	}
	after := mysqlScalar(t, fmt.Sprintf(
		"SELECT TOTAL_ROW_VERSIONS FROM information_schema.INNODB_TABLES WHERE NAME='shop/huge_alter'"))
	if before == after {
		t.Fatalf("the row version count did not grow: %s", after)
	}
	t.Logf("ADD COLUMN on %s rows took %s, row versions %s -> %s", countBefore, took.Round(time.Millisecond), before, after)
	// Reading every row would cost a minute, so the rows are sampled.
	for _, id := range []int{1, 50_000_000, 99_999_999} {
		if payload := mysqlScalar(t, fmt.Sprintf("SELECT payload FROM shop.huge_alter WHERE id = %d", id)); payload != fmt.Sprintf("row-%d", id) {
			t.Fatalf("row %d holds %q after the change", id, payload)
		}
	}
}

// seedLargeTable fills one table in batches, so no single statement holds a
// hundred million rows of undo and binlog open at once.
func seedLargeTable(t *testing.T, table string, total int) {
	t.Helper()
	mysqlExec(t, fmt.Sprintf(`CREATE TABLE %s (
		id BIGINT NOT NULL PRIMARY KEY,
		payload VARCHAR(120) NOT NULL,
		created_at DATETIME NOT NULL
	) ENGINE=InnoDB`, table))
	const batch = 5_000_000
	for start := 0; start < total; start += batch {
		step := batch
		if rest := total - start; rest < step {
			step = rest
		}
		mysqlExec(t, fmt.Sprintf(`SET SESSION cte_max_recursion_depth = %d;
			INSERT INTO %s (id, payload, created_at)
			WITH RECURSIVE seq (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < %d)
			SELECT n + %d, CONCAT('row-', n + %d), '2024-01-01 00:00:00' FROM seq`,
			step+1, table, step, start, start))
	}
	if rows := mysqlScalar(t, "SELECT COUNT(*) FROM shop."+table); rows != fmt.Sprint(total) {
		t.Fatalf("%s holds %s rows, want %d", table, rows, total)
	}
}

// A backup and a structure change on one database take turns: the later one is
// queued, never run beside the other, and a backup that arrives while a
// cut-over waits is refused with the reason.
func TestMySQLBackupAndDDLShareOneDatabase(t *testing.T) {
	if ghOstPath() == "" {
		t.Fatal("gh-ost is required for this test; install it or point DMSX_GH_OST at it")
	}
	startStack(t)
	database := shopConnection(t)
	storage := postJSON(t, "/api/storages", map[string]any{
		"name": "local", "type": "LOCAL", "settings": map[string]string{"path": t.TempDir()},
	})
	postOK(t, "/api/storages/"+storage["id"].(string)+"/test", nil)
	seedTable(t, "shared_big", 400000)

	config := postJSON(t, "/api/backups/configs", map[string]any{
		"name": "shared", "databaseId": database["id"], "storageId": storage["id"],
		"method": "logical", "schedule": map[string]string{"type": "HOURLY"},
		"retention": map[string]any{"kind": "COUNT", "count": 3},
	})
	run := postJSON(t, "/api/backups/configs/"+config["id"].(string)+"/run", nil)
	if run["status"] != "queued" {
		t.Fatalf("the run did not start queued: %+v", run)
	}

	// A change that has to copy the table arrives while the dump runs.
	ddl := postJSON(t, "/api/ddl/runs", map[string]any{
		"databaseId": database["id"],
		"statement":  "ALTER TABLE shared_big MODIFY COLUMN created_at DATETIME(3) NOT NULL",
		"tool":       "gh-ost",
		"chunkSize":  2000,
		"execute":    true,
	})
	ddlID := ddl["id"].(string)
	if ddl["status"] != "queued" {
		t.Fatalf("the structure change did not queue behind the backup: %+v", ddl)
	}
	assertOnlyOneRunning(t, ddlID)

	finishedRun := waitRun(t, run["id"].(string))
	if finishedRun["status"] != "success" {
		t.Fatalf("backup %+v", finishedRun)
	}
	if objects, _ := finishedRun["objects"].([]any); len(objects) != 1 {
		t.Fatalf("the backup stored %d objects", len(objects))
	} else if object, _ := objects[0].(map[string]any); object["schema"] == nil {
		t.Fatalf("the run records no schema digest: %+v", object)
	}
	waitPhase(t, ddlID, "awaiting_cutover", 180*time.Second)

	// A backup that arrives while the cut-over waits is refused, and the
	// refusal says why.
	refused := postStatusBody(t, "/api/backups/configs/"+config["id"].(string)+"/run", nil)
	if refused.code != 400 {
		t.Fatalf("a backup during a waiting cut-over answered %d: %s", refused.code, refused.body)
	}
	if !strings.Contains(string(refused.body), "cut-over") {
		t.Fatalf("the refusal does not name the cut-over: %s", refused.body)
	}

	postOK(t, "/api/ddl/runs/"+ddlID+"/cutover", nil)
	waited := waitDDLStatus(t, ddlID, 120*time.Second)
	if waited["status"] != "success" {
		t.Fatalf("the structure change did not finish after the release: %+v", waited)
	}
	if waited["waitedFor"] == "" {
		t.Fatal("the run did not record what it queued behind")
	}
	if at(t, waited, "startedAt").Before(at(t, finishedRun, "finishedAt")) {
		t.Fatalf("the structure change started at %v, before the backup ended at %v", waited["startedAt"], finishedRun["finishedAt"])
	}

	// The backup may run again now that the lane is free.
	again := postJSON(t, "/api/backups/configs/"+config["id"].(string)+"/run", nil)
	if again["status"] != "queued" {
		t.Fatalf("the second backup did not start: %+v", again)
	}
	second := waitRun(t, again["id"].(string))
	if second["status"] != "success" {
		t.Fatalf("second backup %+v", second)
	}
}

// assertOnlyOneRunning samples the task lists while the structure change waits
// and fails when a backup and a change both report running.
func assertOnlyOneRunning(t *testing.T, ddlID string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	sawQueued := false
	for time.Now().Before(deadline) {
		backups, changes := countRunning(t)
		if backups > 1 || changes > 1 || (backups > 0 && changes > 0) {
			t.Fatalf("two tasks ran together: %d backups, %d structure changes", backups, changes)
		}
		row := ddlRun(t, ddlID)
		if row["status"] == "queued" {
			sawQueued = true
		} else {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !sawQueued {
		t.Fatal("the structure change never waited for the backup")
	}
}

func countRunning(t *testing.T) (backups, changes int) {
	t.Helper()
	for _, row := range getArray(t, "/api/backups/runs") {
		if row["status"] == "running" {
			backups++
		}
	}
	for _, row := range getArray(t, "/api/ddl/runs") {
		if row["status"] == "running" {
			changes++
		}
	}
	return backups, changes
}

// at reads one of the timestamps the API returns.
func at(t *testing.T, row map[string]any, field string) time.Time {
	t.Helper()
	text, _ := row[field].(string)
	stamp, err := time.Parse(time.RFC3339, text)
	if err != nil {
		t.Fatalf("%s of %+v does not parse: %v", field, row, err)
	}
	return stamp
}

// Two tables of one database may migrate together when the operator says so,
// and each run's tool opens its own binlog connection.
func TestMySQLTwoTablesMigrateTogether(t *testing.T) {
	if ghOstPath() == "" {
		t.Fatal("gh-ost is required for this test; install it or point DMSX_GH_OST at it")
	}
	startStack(t)
	database := shopConnection(t)
	seedTable(t, "pair_a", 150000)
	seedTable(t, "pair_b", 150000)

	first := postJSON(t, "/api/ddl/runs", map[string]any{
		"databaseId": database["id"],
		"statement":  "ALTER TABLE pair_a MODIFY COLUMN created_at DATETIME(3) NOT NULL",
		"tool":       "gh-ost", "chunkSize": 2000, "execute": true,
		"allowConcurrentTables": true,
	})
	second := postJSON(t, "/api/ddl/runs", map[string]any{
		"databaseId": database["id"],
		"statement":  "ALTER TABLE pair_b MODIFY COLUMN created_at DATETIME(3) NOT NULL",
		"tool":       "gh-ost", "chunkSize": 2000, "execute": true,
		"allowConcurrentTables": true,
	})
	firstID, secondID := first["id"].(string), second["id"].(string)
	if first["replicaServerId"] == second["replicaServerId"] {
		t.Fatalf("both runs derived the same binlog connection id: %v", first["replicaServerId"])
	}

	waitPhase(t, firstID, "awaiting_cutover", 180*time.Second)
	waitPhase(t, secondID, "awaiting_cutover", 180*time.Second)

	// The server saw both migrations as replicas at the same time.
	ids := replicaServerIDs(t)
	if len(ids) < 2 {
		t.Fatalf("the server saw %d replicas while two migrations waited: %v", len(ids), ids)
	}
	for _, run := range []map[string]any{ddlRun(t, firstID), ddlRun(t, secondID)} {
		want := fmt.Sprint(int64(run["replicaServerId"].(float64)))
		if !ids[want] {
			t.Fatalf("run's binlog connection id %s was not seen by the server; saw %v", want, ids)
		}
	}
	var seen []string
	for id := range ids {
		seen = append(seen, id)
	}
	sort.Strings(seen)
	t.Logf("SHOW REPLICAS while both migrations waited: %v", seen)

	postOK(t, "/api/ddl/runs/"+firstID+"/cutover", nil)
	postOK(t, "/api/ddl/runs/"+secondID+"/cutover", nil)
	for _, id := range []string{firstID, secondID} {
		done := waitDDLStatus(t, id, 120*time.Second)
		if done["status"] != "success" {
			t.Fatalf("run %s: %+v", id, done)
		}
	}
	if !strings.Contains(strings.ToUpper(mysqlScalar(t, "SHOW CREATE TABLE shop.pair_a")), "VARCHAR(160)") ||
		!strings.Contains(strings.ToUpper(mysqlScalar(t, "SHOW CREATE TABLE shop.pair_b")), "VARCHAR(160)") {
		t.Fatal("one of the two tables did not take its change")
	}
}

// replicaServerIDs reads the binlog connection ids the server currently has, as
// SHOW REPLICAS reports them.
func replicaServerIDs(t *testing.T) map[string]bool {
	t.Helper()
	out := mysqlText(t, "SHOW REPLICAS")
	ids := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) == 0 {
			continue
		}
		id := strings.TrimSpace(fields[0])
		if id != "" && id != "Server_Id" {
			ids[id] = true
		}
	}
	return ids
}

// mysqlText returns the whole output of a query, for statements that answer
// with more than one line.
func mysqlText(t *testing.T, query string) string {
	t.Helper()
	cmd := exec.Command("docker", "compose", "-f", "docker-compose.yml", "-p", "dmsx-e2e", "exec", "-T", "mysql",
		"mysql", "-uroot", "-pdmsx-e2e", "-N", "-B", "-e", query)
	var errOutput strings.Builder
	cmd.Stderr = &errOutput
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("mysql: %v\n%s", err, errOutput.String())
	}
	return string(out)
}
