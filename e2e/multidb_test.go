//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestMySQLMultiDatabaseScope walks A4-1 to A4-6 against one MySQL 8.4
// instance: discovery, per-database objects with a manifest, restoring one
// database out of a run, an account that sees only its own databases,
// retention over whole runs, and a record shaped the way dmsx wrote it before
// scopes existed.
func TestMySQLMultiDatabaseScope(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatal("docker is required")
	}
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Fatal("sqlite3 is required to write a pre-scope record")
	}
	if err := compose("up", "-d", "--wait"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = compose("down", "-v") })

	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	store := t.TempDir()
	bin := filepath.Join(t.TempDir(), "dmsx")
	build := exec.Command("go", "build", "-o", bin, "./cmd/dmsx")
	build.Dir = root
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		t.Fatal(err)
	}
	start := func() *exec.Cmd {
		server := exec.Command(bin)
		server.Env = append(os.Environ(), "DMSX_ADDR=127.0.0.1:18080", "DMSX_DATA="+data)
		server.Stdout, server.Stderr = os.Stdout, os.Stderr
		if err := server.Start(); err != nil {
			t.Fatal(err)
		}
		waitHealthy(t, "http://127.0.0.1:18080/api/health")
		return server
	}
	server := start()
	t.Cleanup(func() {
		_ = server.Process.Kill()
		_, _ = server.Process.Wait()
	})
	sessionCookie = ""
	signIn(t)

	// Five business databases beside the four system ones the image ships.
	mysqlExec(t, `CREATE DATABASE IF NOT EXISTS crm;
		CREATE TABLE crm.contacts (id INT NOT NULL PRIMARY KEY, name VARCHAR(32) NOT NULL);
		INSERT INTO crm.contacts VALUES (1, 'ada'), (2, 'grace');
		CREATE DATABASE IF NOT EXISTS billing;
		CREATE TABLE billing.invoices (id INT NOT NULL PRIMARY KEY, amount INT NOT NULL);
		INSERT INTO billing.invoices VALUES (1, 10), (2, 20), (3, 30), (4, 40), (5, 50);
		CREATE DATABASE IF NOT EXISTS reports;
		CREATE TABLE reports.daily (day DATE NOT NULL PRIMARY KEY, hits INT NOT NULL);
		INSERT INTO reports.daily VALUES ('2025-01-01', 7), ('2025-01-02', 8), ('2025-01-03', 9);
		CREATE DATABASE IF NOT EXISTS analytics;
		CREATE TABLE analytics.visits (id INT NOT NULL PRIMARY KEY);
		INSERT INTO analytics.visits VALUES (1)`)

	// The connection is written the way a pre-scope client wrote one: a single
	// database and no scope. dmsx has to read it as a scope of one.
	database := postJSON(t, "/api/databases", map[string]any{
		"name": "shop", "engine": "mysql", "host": "127.0.0.1", "port": mysqlHostPort(),
		"username": "root", "password": "dmsx-e2e", "database": "shop", "version": "8.4",
	})
	databaseID := database["id"].(string)
	storage := postJSON(t, "/api/storages", map[string]any{
		"name": "local", "type": "LOCAL", "settings": map[string]string{"path": store},
	})
	storageID := storage["id"].(string)
	postOK(t, "/api/databases/"+databaseID+"/test", nil)

	if scope := scopeOf(t, databaseID); len(scope) != 1 || scope[0] != "shop" {
		t.Fatalf("a connection written without a scope reads as %+v", scope)
	}

	// A4-1: discovery lists the five business databases and refuses the four
	// system ones, which are returned on their own list.
	found := postJSON(t, "/api/databases/"+databaseID+"/discover", nil)
	if engineName, _ := found["engine"].(string); engineName != "mysql" {
		t.Fatalf("discovery engine %v", found["engine"])
	}
	usable := namesOf(t, found["databases"])
	if strings.Join(usable, ",") != "analytics,billing,crm,reports,shop" {
		t.Fatalf("selectable databases %+v", usable)
	}
	system := stringsOf(t, found["system"])
	for _, name := range []string{"information_schema", "performance_schema", "mysql", "sys"} {
		if !contains(system, name) {
			t.Fatalf("system list %+v is missing %s", system, name)
		}
		if contains(usable, name) {
			t.Fatalf("%s came back as selectable", name)
		}
	}
	if tables := tableCountOf(t, found["databases"], "billing"); tables != 1 {
		t.Fatalf("billing table count %d", tables)
	}
	t.Logf("A4-1 selectable=%v system=%v billing.tables=%d", usable, system, tableCountOf(t, found["databases"], "billing"))

	// The scope is now the three databases the multi-database run will cover.
	putJSON(t, "/api/databases/"+databaseID, map[string]any{
		"name": "shop", "engine": "mysql", "host": "127.0.0.1", "port": mysqlHostPort(),
		"username": "root", "password": "", "database": "shop", "version": "8.4",
		"scope": map[string]any{"databases": []string{"shop", "crm", "billing", "reports"}},
	})
	if scope := scopeOf(t, databaseID); len(scope) != 4 {
		t.Fatalf("scope after the update %+v", scope)
	}

	// A4-2: three databases, three objects and one manifest.
	multiPlan := postJSON(t, "/api/backups/configs", map[string]any{
		"name": "three", "databaseId": databaseID, "storageId": storageID,
		"method": "logical", "databases": []string{"crm", "billing", "reports"},
		"schedule":  map[string]string{"type": "HOURLY"},
		"retention": map[string]any{"kind": "COUNT", "count": 7},
	})
	multiRun := waitRun(t, postJSON(t, "/api/backups/configs/"+multiPlan["id"].(string)+"/run", nil)["id"].(string))
	if multiRun["status"] != "success" {
		t.Fatalf("multi-database backup %+v", multiRun)
	}
	objects := objectsOf(t, multiRun)
	if strings.Join(objectNames(objects), ",") != "billing,crm,reports" {
		t.Fatalf("run objects %+v", objects)
	}
	manifestKey, _ := multiRun["runManifestKey"].(string)
	if manifestKey == "" || !strings.HasSuffix(manifestKey, "/manifest.json") {
		t.Fatalf("manifest key %q", manifestKey)
	}
	manifest := get(t, "/api/backups/runs/"+multiRun["id"].(string)+"/manifest")
	var parsed struct {
		RunID       string `json:"runId"`
		Consistency string `json:"consistency"`
		Snapshot    *struct {
			Lock       string `json:"lock"`
			Consistent bool   `json:"consistent"`
			Position   struct {
				File   string `json:"file"`
				Offset int64  `json:"offset"`
				GTID   string `json:"gtid"`
			} `json:"position"`
		} `json:"snapshot"`
		Databases []struct {
			Database string `json:"database"`
			Key      string `json:"key"`
			Bytes    int64  `json:"bytes"`
			SHA256   string `json:"sha256"`
			Start    *struct {
				Kind   string `json:"kind"`
				File   string `json:"file"`
				Offset int64  `json:"offset"`
				GTID   string `json:"gtid"`
			} `json:"start"`
			End *struct {
				File string `json:"file"`
			} `json:"end"`
		} `json:"databases"`
	}
	if err := json.Unmarshal(manifest, &parsed); err != nil {
		t.Fatalf("manifest %s: %v", truncate(manifest), err)
	}
	if parsed.RunID != multiRun["id"].(string) || len(parsed.Databases) != 3 {
		t.Fatalf("manifest %+v", parsed)
	}
	// One run is one read view: the databases were not read one after the
	// other, and the manifest says which position they were read at.
	if !strings.Contains(parsed.Consistency, "one read view") {
		t.Fatalf("manifest consistency %q", parsed.Consistency)
	}
	if parsed.Snapshot == nil || !parsed.Snapshot.Consistent || parsed.Snapshot.Position.File == "" {
		t.Fatalf("manifest snapshot %+v", parsed.Snapshot)
	}
	if parsed.Snapshot.Position.Offset <= 0 || parsed.Snapshot.Position.GTID == "" {
		t.Fatalf("manifest snapshot position %+v", parsed.Snapshot.Position)
	}
	for _, entry := range parsed.Databases {
		if entry.Key == "" || entry.Bytes <= 0 || len(entry.SHA256) != 64 {
			t.Fatalf("manifest entry %+v", entry)
		}
		if !strings.Contains(entry.Key, "/"+entry.Database+".sql.zst") {
			t.Fatalf("object key %q does not name %s", entry.Key, entry.Database)
		}
		if _, err := os.Stat(filepath.Join(store, entry.Key)); err != nil {
			t.Fatalf("object %s is not in the storage: %v", entry.Key, err)
		}
		if entry.Start == nil || entry.Start.Kind != "mysql-binlog" || entry.Start.File == "" {
			t.Fatalf("binlog position of %s: %+v", entry.Database, entry.Start)
		}
		if entry.End == nil || entry.End.File == "" {
			t.Fatalf("closing binlog position of %s: %+v", entry.Database, entry.End)
		}
	}
	if _, err := os.Stat(filepath.Join(store, manifestKey)); err != nil {
		t.Fatalf("manifest object is not in the storage: %v", err)
	}
	for _, entry := range parsed.Databases {
		t.Logf("A4-2 object db=%s key=%s bytes=%d sha256=%s start=%s:%d gtid=%s end=%s",
			entry.Database, entry.Key, entry.Bytes, entry.SHA256[:12],
			entry.Start.File, entry.Start.Offset, entry.Start.GTID, entry.End.File)
	}
	t.Logf("A4-2 manifest=%s databases=%d consistency=%q", manifestKey, len(parsed.Databases), parsed.Consistency)

	// A4-3: one database out of that run, into a new name. The other two are
	// not created.
	mysqlExec(t, "CREATE DATABASE IF NOT EXISTS billing_restored")
	restore := postJSON(t, "/api/backups/runs/"+multiRun["id"].(string)+"/restore", map[string]any{
		"host": "127.0.0.1", "port": mysqlHostPort(), "username": "root", "password": "dmsx-e2e",
		"database": "billing_restored", "sourceDatabase": "billing", "verify": true,
	})
	restored := waitRestore(t, restore["id"].(string))
	if restored["status"] != "success" {
		t.Fatalf("restore of one database %+v", restored)
	}
	if restored["sourceDatabase"] != "billing" {
		t.Fatalf("restore recorded the source %v", restored["sourceDatabase"])
	}
	if rows := mysqlScalar(t, "SELECT COUNT(*) FROM billing_restored.invoices"); rows != "5" {
		t.Fatalf("restored rows %s", rows)
	}
	if tables := mysqlScalar(t, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='billing_restored'"); tables != "1" {
		t.Fatalf("billing_restored holds %s tables", tables)
	}
	for _, name := range []string{"crm_restored", "reports_restored"} {
		if hit := mysqlScalar(t, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name='"+name+"'"); hit != "0" {
			t.Fatalf("%s was created by a restore of billing", name)
		}
	}
	t.Logf("A4-3 restored billing → billing_restored rows=%s tables=%s crm_restored/reports_restored absent",
		mysqlScalar(t, "SELECT COUNT(*) FROM billing_restored.invoices"),
		mysqlScalar(t, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='billing_restored'"))
	// A run with several databases does not restore without being asked which.
	if code := postStatus(t, "/api/backups/runs/"+multiRun["id"].(string)+"/restore", map[string]any{
		"host": "127.0.0.1", "port": mysqlHostPort(), "username": "root", "password": "dmsx-e2e",
		"database": "billing_restored_2",
	}); code < 400 {
		t.Fatalf("a restore with no source database returned %d", code)
	}

	// A4-5: a login granted two databases sees only those two.
	mysqlExec(t, `CREATE USER IF NOT EXISTS 'dmsx_limited'@'%' IDENTIFIED BY 'limited-pass';
		GRANT SELECT, SHOW VIEW, LOCK TABLES, TRIGGER, EVENT ON crm.* TO 'dmsx_limited'@'%';
		GRANT SELECT, SHOW VIEW, LOCK TABLES, TRIGGER, EVENT ON reports.* TO 'dmsx_limited'@'%'`)
	limited := postJSON(t, "/api/databases", map[string]any{
		"name": "limited", "engine": "mysql", "host": "127.0.0.1", "port": mysqlHostPort(),
		"username": "dmsx_limited", "password": "limited-pass", "database": "crm", "version": "8.4",
	})
	limitedFound := postJSON(t, "/api/databases/"+limited["id"].(string)+"/discover", nil)
	if usable := namesOf(t, limitedFound["databases"]); strings.Join(usable, ",") != "crm,reports" {
		t.Fatalf("a limited login listed %+v", usable)
	} else {
		t.Logf("A4-5 limited login listed %v, system %v", usable, stringsOf(t, limitedFound["system"]))
	}

	// A4-6: retention works on a run, so an expired run takes every object it
	// owns with it.
	keptPlan := postJSON(t, "/api/backups/configs", map[string]any{
		"name": "two-kept", "databaseId": databaseID, "storageId": storageID,
		"method": "logical", "databases": []string{"crm", "reports"},
		"schedule":  map[string]string{"type": "HOURLY"},
		"retention": map[string]any{"kind": "COUNT", "count": 2},
	})
	keptPlanID := keptPlan["id"].(string)
	var runs []map[string]any
	for i := 0; i < 3; i++ {
		run := waitRun(t, postJSON(t, "/api/backups/configs/"+keptPlanID+"/run", nil)["id"].(string))
		if run["status"] != "success" {
			t.Fatalf("run %d %+v", i, run)
		}
		if len(objectsOf(t, run)) != 2 || run["runManifestKey"] == nil {
			t.Fatalf("run %d objects %+v", i, run["objects"])
		}
		runs = append(runs, run)
	}
	left := runsOfPlan(t, keptPlanID)
	if len(left) != 2 {
		t.Fatalf("retention kept %d runs", len(left))
	}
	if ran := idsOf(left); contains(ran, runs[0]["id"].(string)) {
		t.Fatalf("the oldest run survived retention: %+v", ran)
	}
	if err := walkFor(t, store, runs[0]["id"].(string)); err == nil {
		t.Fatal("an object of the expired run is still stored")
	}
	for _, run := range left {
		for _, obj := range objectsOf(t, run) {
			key := obj["key"].(string)
			if _, err := os.Stat(filepath.Join(store, key)); err != nil {
				t.Fatalf("a kept run lost %s: %v", key, err)
			}
		}
		if key, _ := run["runManifestKey"].(string); key != "" {
			if _, err := os.Stat(filepath.Join(store, key)); err != nil {
				t.Fatalf("a kept run lost its manifest %s: %v", key, err)
			}
		}
	}
	// Nothing of the missing run may sit in the storage under any other path.
	if stray := objectsWithID(t, store, runs[0]["id"].(string)); len(stray) != 0 {
		t.Fatalf("objects left behind: %+v", stray)
	}
	t.Logf("A4-6 count=2 after 3 runs kept=%d dropped=%s stray objects of the dropped run=%d",
		len(left), runs[0]["id"].(string), len(objectsWithID(t, store, runs[0]["id"].(string))))

	// A4-4: a record shaped the way dmsx wrote it before scopes existed still
	// runs, keeps its object naming and restores.
	singlePlan := postJSON(t, "/api/backups/configs", map[string]any{
		"name": "one", "databaseId": databaseID, "storageId": storageID,
		"method": "logical", "databases": []string{"shop"},
		"schedule":  map[string]string{"type": "HOURLY"},
		"retention": map[string]any{"kind": "COUNT", "count": 7},
	})
	singleRun := waitRun(t, postJSON(t, "/api/backups/configs/"+singlePlan["id"].(string)+"/run", nil)["id"].(string))
	if singleRun["status"] != "success" {
		t.Fatalf("single-database backup %+v", singleRun)
	}
	if singleRun["runManifestKey"] != nil {
		t.Fatalf("a single-database run wrote a manifest: %v", singleRun["runManifestKey"])
	}
	fileName, _ := singleRun["fileName"].(string)
	if strings.Contains(fileName, "/manifest") || strings.Count(fileName, "/") != 2 {
		t.Fatalf("single-database object key %q", fileName)
	}

	_ = server.Process.Kill()
	_, _ = server.Process.Wait()
	stripScope(t, filepath.Join(data, "dmsx.db"), databaseID)
	server = start()
	sessionCookie = ""
	postJSON(t, "/api/session", map[string]any{"password": "dmsx-e2e-pass"})

	if scope := scopeOf(t, databaseID); len(scope) != 1 || scope[0] != "shop" {
		t.Fatalf("the pre-scope record reads as %+v", scope)
	}
	// The plan kept its record and still runs on the one database.
	againRun := waitRun(t, postJSON(t, "/api/backups/configs/"+singlePlan["id"].(string)+"/run", nil)["id"].(string))
	if againRun["status"] != "success" {
		t.Fatalf("the pre-scope plan %+v", againRun)
	}
	mysqlExec(t, "CREATE DATABASE IF NOT EXISTS shop_restored_legacy")
	legacyRestore := waitRestore(t, postJSON(t, "/api/backups/runs/"+againRun["id"].(string)+"/restore", map[string]any{
		"host": "127.0.0.1", "port": mysqlHostPort(), "username": "root", "password": "dmsx-e2e",
		"database": "shop_restored_legacy", "verify": true,
	})["id"].(string))
	if legacyRestore["status"] != "success" {
		t.Fatalf("restore from the pre-scope record %+v", legacyRestore)
	}
	if rows := mysqlScalar(t, "SELECT COUNT(*) FROM shop_restored_legacy.orders"); rows != "3" {
		t.Fatalf("restored orders %s", rows)
	}
	// The run kept its own fields, and the old restore still names one database.
	if _, ok := againRun["sha256"].(string); !ok {
		t.Fatalf("run record lost its checksum: %+v", againRun)
	}
	t.Logf("A4-4 pre-scope record scope=%v run.fileName=%s objects=%d manifest=%v restored rows=%s",
		scopeOf(t, databaseID), againRun["fileName"], len(objectsOf(t, againRun)),
		againRun["runManifestKey"], mysqlScalar(t, "SELECT COUNT(*) FROM shop_restored_legacy.orders"))

	// A system database cannot be put into a connection or a plan over the API.
	if code := postStatus(t, "/api/databases", map[string]any{
		"name": "bad", "engine": "mysql", "host": "127.0.0.1", "port": mysqlHostPort(),
		"username": "root", "password": "dmsx-e2e", "database": "shop",
		"scope": map[string]any{"databases": []string{"shop", "mysql"}},
	}); code < 400 {
		t.Fatalf("a scope holding mysql returned %d", code)
	}
}

func putJSON(t *testing.T, path string, body any) {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPut, "http://127.0.0.1:18080"+path, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(&http.Cookie{Name: "dmsx_session", Value: sessionCookie})
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		body, _ := readAll(response)
		t.Fatalf("PUT %s %d %s", path, response.StatusCode, body)
	}
}

func readAll(response *http.Response) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(response.Body); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func scopeOf(t *testing.T, id string) []string {
	t.Helper()
	for _, row := range getArray(t, "/api/databases") {
		if row["id"] != id {
			continue
		}
		scope, _ := row["scope"].(map[string]any)
		return stringsOf(t, scope["databases"])
	}
	t.Fatalf("database %s is not listed", id)
	return nil
}

func namesOf(t *testing.T, raw any) []string {
	t.Helper()
	rows, _ := raw.([]any)
	var names []string
	for _, row := range rows {
		if entry, ok := row.(map[string]any); ok {
			if name, ok := entry["name"].(string); ok {
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	return names
}

func tableCountOf(t *testing.T, raw any, name string) int {
	t.Helper()
	rows, _ := raw.([]any)
	for _, row := range rows {
		entry, ok := row.(map[string]any)
		if !ok || entry["name"] != name {
			continue
		}
		if tables, ok := entry["tables"].(float64); ok {
			return int(tables)
		}
	}
	return -1
}

func stringsOf(t *testing.T, raw any) []string {
	t.Helper()
	rows, _ := raw.([]any)
	out := []string{}
	for _, row := range rows {
		if name, ok := row.(string); ok {
			out = append(out, name)
		}
	}
	return out
}

func objectsOf(t *testing.T, run map[string]any) []map[string]any {
	t.Helper()
	rows, _ := run["objects"].([]any)
	var out []map[string]any
	for _, row := range rows {
		if entry, ok := row.(map[string]any); ok {
			out = append(out, entry)
		}
	}
	return out
}

func objectNames(objects []map[string]any) []string {
	var names []string
	for _, obj := range objects {
		if name, ok := obj["database"].(string); ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func runsOfPlan(t *testing.T, configID string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, row := range getArray(t, "/api/backups/runs") {
		if row["configId"] == configID {
			out = append(out, row)
		}
	}
	return out
}

func idsOf(rows []map[string]any) []string {
	var ids []string
	for _, row := range rows {
		if id, ok := row["id"].(string); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// objectsWithID lists the stored files whose path carries a run id.
func objectsWithID(t *testing.T, root, runID string) []string {
	t.Helper()
	var found []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if strings.Contains(path, runID) {
			found = append(found, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func walkFor(t *testing.T, root, needle string) error {
	t.Helper()
	if len(objectsWithID(t, root, needle)) == 0 {
		return os.ErrNotExist
	}
	return nil
}

// stripScope rewrites one stored connection the way dmsx wrote it before Scope
// existed: the name stays in the single database field and the scope is gone.
func stripScope(t *testing.T, dbPath, id string) {
	t.Helper()
	statement := fmt.Sprintf(`UPDATE records SET body = json_remove(body, '$.scope') WHERE kind = 'database' AND id = '%s'`, id)
	cmd := exec.Command("sqlite3", dbPath, statement)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v %s", err, out)
	}
}
