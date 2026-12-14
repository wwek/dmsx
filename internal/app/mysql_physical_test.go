package app

import (
	"context"
	"strings"
	"testing"

	"dmsx/internal/engine"
	"dmsx/internal/retention"
	"dmsx/internal/schedule"
)

func TestMySQLPhysicalPlanKeepsTheModesApart(t *testing.T) {
	application := openApp(t)
	ctx := context.Background()
	database := mustDatabase(t, application)
	storage := mustLocalStorage(t, application, t.TempDir())

	if _, err := application.CreateConfig(ctx, BackupConfig{
		Name: "chain", DatabaseID: database.ID, StorageID: storage.ID,
		Method: "physical", PhysicalMode: "full_incr", Enabled: true,
		Schedule: schedule.Schedule{Type: "HOURLY"},
	}); err == nil || !strings.Contains(err.Error(), "full only") {
		t.Fatalf("a MySQL physical plan asking for increments was accepted: %v", err)
	}
	plan, err := application.CreateConfig(ctx, BackupConfig{
		Name: "physical", DatabaseID: database.ID, StorageID: storage.ID,
		Method: "physical", PhysicalMode: "full", Enabled: true,
		Schedule: schedule.Schedule{Type: "HOURLY"}, Retention: retention.Policy{Kind: retention.KindCount, Count: 2},
	})
	if err != nil {
		t.Fatalf("a MySQL physical plan was refused: %v", err)
	}
	if plan.PhysicalMode != "full" {
		t.Fatalf("physicalMode is %q, want full", plan.PhysicalMode)
	}

	logical, err := application.CreateConfig(ctx, BackupConfig{
		Name: "logical", DatabaseID: database.ID, StorageID: storage.ID,
		Method: "logical", Enabled: true,
		Schedule: schedule.Schedule{Type: "HOURLY"}, Retention: retention.Policy{Kind: retention.KindCount, Count: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if logical.PhysicalMode != "" {
		t.Fatalf("a logical plan kept physical mode %q", logical.PhysicalMode)
	}
}

func TestPhysicalRestoreOfAMySQLStreamNeedsADataDirectory(t *testing.T) {
	application := openApp(t)
	ctx := context.Background()
	database := mustDatabase(t, application)
	run := BackupRun{
		ID: "run-1", ConfigID: "cfg-1", DatabaseID: database.ID, StorageID: "st-1",
		Status: "success", Codec: engine.MySQLPhysicalFormat, Method: "physical",
		PhysicalKind: "FULL", FileName: "backups/x/y.xbstream",
	}
	if err := application.repo.Put(ctx, kindRun, run.ID, run); err != nil {
		t.Fatal(err)
	}
	if _, err := application.StartRestore(ctx, run.ID, RestoreTarget{
		Host: "127.0.0.1", Port: 3307, Username: "root", Password: "pw",
	}); err == nil {
		t.Fatal("a physical restore without a data directory was accepted")
	}
	if _, err := application.StartRestore(ctx, run.ID, RestoreTarget{
		DataDir: "/restore/qa", Port: 3307,
	}); err == nil {
		t.Fatal("a restore that checks rows without a login was accepted")
	}
}

func TestRestoreEngineAcceptsTheMySQLStream(t *testing.T) {
	engineName, err := restoreEngine(engine.MySQLPhysicalFormat)
	if err != nil {
		t.Fatal(err)
	}
	if engineName != engine.MySQL {
		t.Fatalf("engine is %q, want mysql", engineName)
	}
	if _, err := restoreEngine("pg-base-server-zstd:5"); err == nil || !strings.Contains(err.Error(), "physical base backup") {
		t.Fatalf("a PostgreSQL base backup is still restorable by piping: %v", err)
	}
}
