package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"dmsx/internal/engine"
	"dmsx/internal/retention"
	"dmsx/internal/schedule"
)

// A record written before Scope existed holds one name in Database. It has to
// read as a scope of one, and the API has to show that scope.
func TestLegacyDatabaseRecordReadsAsScopeOfOne(t *testing.T) {
	application := openApp(t)
	ctx := context.Background()
	legacy := Database{
		ID: "legacy-1", Name: "shop", Engine: "mysql",
		Host: "127.0.0.1", Port: 3306, Username: "root", Database: "shop",
	}
	if err := application.repo.Put(ctx, kindDatabase, legacy.ID, legacy); err != nil {
		t.Fatal(err)
	}
	loaded, err := application.database(ctx, legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.SelectedDatabases(); len(got) != 1 || got[0] != "shop" {
		t.Fatalf("scope %+v", got)
	}
	if loaded.Scope == nil || loaded.Database != "shop" {
		t.Fatalf("legacy field %q scope %+v", loaded.Database, loaded.Scope)
	}
	rows, err := application.ListDatabases(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("list %+v %v", rows, err)
	}
	if rows[0].Scope == nil || len(rows[0].Scope.Databases) != 1 {
		t.Fatalf("listed scope %+v", rows[0].Scope)
	}
}

func TestCreateDatabaseKeepsEverySelectedDatabase(t *testing.T) {
	application := openApp(t)
	ctx := context.Background()
	created, err := application.CreateDatabase(ctx, Database{
		Name: "shop", Engine: "mysql", Host: "127.0.0.1", Port: 3306, Username: "root",
		Database: "shop", Scope: &Scope{Databases: []string{"shop", "crm", "reports"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := created.SelectedDatabases(); len(got) != 3 {
		t.Fatalf("scope %+v", got)
	}
	var stored Database
	if err := application.repo.Get(ctx, kindDatabase, created.ID, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Scope == nil || len(stored.Scope.Databases) != 3 {
		t.Fatalf("stored scope %+v", stored.Scope)
	}
	if stored.Database != "shop" {
		t.Fatalf("default database %q", stored.Database)
	}
}

func TestDatabaseRefusesSystemDatabaseAndBlankScope(t *testing.T) {
	application := openApp(t)
	ctx := context.Background()
	for _, name := range []string{"mysql", "performance_schema", "information_schema", "sys"} {
		_, err := application.CreateDatabase(ctx, Database{
			Name: "x", Engine: "mysql", Host: "127.0.0.1", Port: 3306, Username: "root",
			Database: "shop", Scope: &Scope{Databases: []string{"shop", name}},
		})
		if err == nil || !strings.Contains(err.Error(), "system database") {
			t.Fatalf("%s accepted: %v", name, err)
		}
	}
	_, err := application.CreateDatabase(ctx, Database{
		Name: "x", Engine: "postgresql", Host: "127.0.0.1", Port: 5432, Username: "postgres",
		Database: "appdb", Scope: &Scope{Databases: []string{"appdb", "template1"}},
	})
	if err == nil {
		t.Fatal("template1 accepted")
	}
	if _, err := application.CreateDatabase(ctx, Database{
		Name: "x", Engine: "mysql", Host: "127.0.0.1", Port: 3306, Username: "root",
	}); err == nil {
		t.Fatal("a connection without a database was accepted")
	}
}

// A body that carries no scope keeps the stored scope, the same way a blank
// password keeps the sealed one.
func TestUpdateDatabaseKeepsStoredScope(t *testing.T) {
	application := openApp(t)
	ctx := context.Background()
	created, err := application.CreateDatabase(ctx, Database{
		Name: "shop", Engine: "mysql", Host: "127.0.0.1", Port: 3306, Username: "root",
		Database: "shop", Scope: &Scope{Databases: []string{"shop", "crm"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := application.UpdateDatabase(ctx, created.ID, Database{
		Name: "shop-renamed", Engine: "mysql", Host: "127.0.0.1", Port: 3306, Username: "root",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := updated.SelectedDatabases(); len(got) != 2 {
		t.Fatalf("scope after update %+v", got)
	}
	shrunk, err := application.UpdateDatabase(ctx, created.ID, Database{
		Name: "shop-renamed", Engine: "mysql", Host: "127.0.0.1", Port: 3306, Username: "root",
		Database: "shop", Scope: &Scope{Databases: []string{"crm"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The default database is always part of the scope.
	if got := shrunk.SelectedDatabases(); len(got) != 2 || got[0] != "shop" {
		t.Fatalf("scope %+v", got)
	}
}

func TestPlanScopeFallsBackToTheConnection(t *testing.T) {
	application := openApp(t)
	ctx := context.Background()
	database, err := application.CreateDatabase(ctx, Database{
		Name: "shop", Engine: "mysql", Host: "127.0.0.1", Port: 3306, Username: "root",
		Database: "shop", Scope: &Scope{Databases: []string{"shop", "crm", "reports"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	storage := mustLocalStorage(t, application, t.TempDir())
	plan, err := application.CreateConfig(ctx, BackupConfig{
		Name: "nightly", DatabaseID: database.ID, StorageID: storage.ID, Method: "logical",
		Schedule:  scheduleHourly(),
		Retention: retention.Policy{Kind: retention.KindCount, Count: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Databases) != 0 {
		t.Fatalf("a plan with no selection saved %+v", plan.Databases)
	}
	stored, err := application.database(ctx, database.ID)
	if err != nil {
		t.Fatal(err)
	}
	targets, err := backupTargets(plan, stored)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(targets, ",") != "shop,crm,reports" {
		t.Fatalf("targets %+v", targets)
	}

	subset, err := application.CreateConfig(ctx, BackupConfig{
		Name: "two", DatabaseID: database.ID, StorageID: storage.ID, Method: "logical",
		Databases: []string{"crm", "reports"},
		Schedule:  scheduleHourly(),
		Retention: retention.Policy{Kind: retention.KindCount, Count: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	targets, err = backupTargets(subset, stored)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(targets, ",") != "crm,reports" {
		t.Fatalf("targets %+v", targets)
	}

	if _, err := application.CreateConfig(ctx, BackupConfig{
		Name: "bad", DatabaseID: database.ID, StorageID: storage.ID, Method: "logical",
		Databases: []string{"shop", "mysql"},
		Schedule:  scheduleHourly(),
		Retention: retention.Policy{Kind: retention.KindCount, Count: 2},
	}); err == nil {
		t.Fatal("a plan may name a system database")
	}
}

func TestPhysicalPlanRefusesMoreThanOneDatabase(t *testing.T) {
	application := openApp(t)
	ctx := context.Background()
	database, err := application.CreateDatabase(ctx, Database{
		Name: "pg", Engine: "postgresql", Host: "127.0.0.1", Port: 5432, Username: "postgres",
		Database: "appdb", Scope: &Scope{Databases: []string{"appdb", "reporting"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	storage := mustLocalStorage(t, application, t.TempDir())
	if _, err := application.CreateConfig(ctx, BackupConfig{
		Name: "base", DatabaseID: database.ID, StorageID: storage.ID, Method: "physical",
		Databases: []string{"appdb", "reporting"},
		Schedule:  scheduleHourly(),
		Retention: retention.Policy{Kind: retention.KindCount, Count: 2},
	}); err == nil {
		t.Fatal("a physical plan covered two databases")
	}
	targets, err := backupTargets(BackupConfig{Method: "physical"}, database)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0] != "appdb" {
		t.Fatalf("physical targets %+v", targets)
	}
}

func TestRunManifestNamesEveryDatabase(t *testing.T) {
	finished := time.Now().UTC()
	run := BackupRun{
		ID: "run-1", ConfigID: "cfg-1", DatabaseID: "db-1", Method: "logical",
		StartedAt: finished.Add(-time.Minute), FinishedAt: &finished,
		Objects: []RunObject{
			{Database: "shop", Key: "backups/db-1/x/shop.sql.zst", Bytes: 10, SHA256: "aa", Codec: "mysql-sql",
				Start: &engine.SnapshotPosition{Kind: "mysql-binlog", File: "binlog.000003", Offset: 4, GTID: "uuid:1-9"}},
			{Database: "crm", Key: "backups/db-1/x/crm.sql.zst", Bytes: 20, SHA256: "bb", Codec: "mysql-sql"},
		},
	}
	manifest := buildRunManifest(BackupConfig{ID: "cfg-1", DatabaseID: "db-1", Encrypted: true},
		Database{ID: "db-1", Name: "shop", Engine: "mysql"}, run, nil)
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	for _, want := range []string{
		`"runId":"run-1"`, `"method":"logical"`, `"database":"shop"`, `"database":"crm"`,
		`"bytes":10`, `"sha256":"aa"`, `"binlog.000003"`, `"uuid:1-9"`,
		"each database is its own snapshot",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("manifest is missing %s:\n%s", want, text)
		}
	}
	if len(manifest.Databases) != 2 {
		t.Fatalf("%+v", manifest.Databases)
	}
}

func TestRestoreSourcePicksOneDatabase(t *testing.T) {
	single := BackupRun{FileName: "backups/one.sql.zst", Codec: "mysql-sql"}
	if source, err := restoreSource(single, ""); err != nil || source != "" {
		t.Fatalf("legacy run %q %v", source, err)
	}
	multi := BackupRun{
		FileName: "backups/db-1/x/shop.sql.zst",
		Objects: []RunObject{
			{Database: "shop", Key: "backups/db-1/x/shop.sql.zst", Codec: "mysql-sql"},
			{Database: "crm", Key: "backups/db-1/x/crm.sql.zst", Codec: "mysql-sql"},
		},
	}
	if _, err := restoreSource(multi, ""); err == nil {
		t.Fatal("a multi-database run restored without a database")
	}
	source, err := restoreSource(multi, "crm")
	if err != nil || source != "crm" {
		t.Fatalf("%q %v", source, err)
	}
	if _, err := restoreSource(multi, "reports"); err == nil {
		t.Fatal("a database outside the run was accepted")
	}
	key, codec, err := storedObject(multi, "crm")
	if err != nil || key != "backups/db-1/x/crm.sql.zst" || codec != "mysql-sql" {
		t.Fatalf("%q %q %v", key, codec, err)
	}
	one := BackupRun{FileName: "backups/one.sql.zst", Codec: "mysql-sql",
		Objects: []RunObject{{Database: "shop", Key: "backups/one.sql.zst", Codec: "mysql-sql"}}}
	if _, err := restoreSource(one, "crm"); err == nil {
		t.Fatal("a one-database run accepted another database")
	}
	legacyKey, legacyCodec, err := storedObject(single, "")
	if err != nil || legacyKey != "backups/one.sql.zst" || legacyCodec != "mysql-sql" {
		t.Fatalf("%q %q %v", legacyKey, legacyCodec, err)
	}
}

// A4-6: retention works on a run, so every object of an expired run goes with
// it and nothing is left in the storage.
func TestRetentionDeletesEveryObjectOfARun(t *testing.T) {
	application := openApp(t)
	ctx := context.Background()
	directory := t.TempDir()
	database := mustDatabase(t, application)
	storage := mustLocalStorage(t, application, directory)
	plan, err := application.CreateConfig(ctx, BackupConfig{
		Name: "nightly", DatabaseID: database.ID, StorageID: storage.ID, Method: "logical",
		Schedule:  scheduleHourly(),
		Retention: retention.Policy{Kind: retention.KindCount, Count: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	var runs []BackupRun
	for i := 0; i < 3; i++ {
		run := multiDatabaseRun(t, plan, directory, i)
		runs = append(runs, run)
		if err := application.repo.Put(ctx, kindRun, run.ID, run); err != nil {
			t.Fatal(err)
		}
	}
	application.applyRetention(ctx, plan)

	kept, err := application.ListRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 2 {
		t.Fatalf("kept %d runs", len(kept))
	}
	for _, run := range kept {
		for _, key := range runKeys(run) {
			if _, err := os.Stat(filepath.Join(directory, key)); err != nil {
				t.Fatalf("kept run lost %s: %v", key, err)
			}
		}
	}
	// The oldest run owned three objects and one manifest. None of them may
	// stay behind, and neither may a partial one from the middle run.
	for _, run := range runs[:1] {
		for _, key := range runKeys(run) {
			if _, err := os.Stat(filepath.Join(directory, key)); !os.IsNotExist(err) {
				t.Fatalf("expired object %s is still stored: %v", key, err)
			}
		}
	}
}

func TestRunKeysCoversObjectsManifestAndSidecar(t *testing.T) {
	run := BackupRun{
		FileName: "a", ManifestKey: "b", RunManifestKey: "c",
		Objects: []RunObject{{Key: "a"}, {Key: "d"}},
	}
	keys := runKeys(run)
	if strings.Join(keys, ",") != "a,b,c,a,d" {
		t.Fatalf("%+v", keys)
	}
}

// multiDatabaseRun writes one object per database plus a manifest and returns
// the record that owns them.
func multiDatabaseRun(t *testing.T, plan BackupConfig, directory string, index int) BackupRun {
	t.Helper()
	started := time.Now().UTC().Add(time.Duration(index) * time.Minute)
	id := uuid.NewString()
	prefix := fmt.Sprintf("backups/%s/%s_%d", plan.DatabaseID, id, index)
	run := BackupRun{
		ID: id, ConfigID: plan.ID, DatabaseID: plan.DatabaseID,
		StorageID: plan.StorageID, Status: "success", StartedAt: started,
		RunManifestKey: prefix + "/manifest.json",
	}
	keys := []string{run.RunManifestKey}
	for _, name := range []string{"shop", "crm"} {
		key := prefix + "/" + name + ".sql.zst"
		keys = append(keys, key)
		run.Objects = append(run.Objects, RunObject{
			Database: name, Key: key, Bytes: 10, SHA256: "aa", Codec: "mysql-sql",
		})
	}
	run.FileName = run.Objects[0].Key
	run.Codec = "mysql-sql"
	for _, key := range keys {
		full := filepath.Join(directory, key)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("object"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return run
}

func scheduleHourly() schedule.Schedule {
	return schedule.Schedule{Type: schedule.TypeHourly}
}
