package repo

import (
	"bytes"
	"context"
	"database/sql"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenFreshDatabaseRecordsSchemaVersion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dmsx.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	version, err := store.SchemaVersion(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if version != CurrentSchemaVersion {
		t.Fatalf("schema version %d, want %d", version, CurrentSchemaVersion)
	}
	if _, err := os.Stat(filepath.Join(dir, "backup")); !os.IsNotExist(err) {
		t.Fatalf("a fresh database wrote a migration copy: %v", err)
	}
	if err := store.Put(context.Background(), "database", "one", map[string]string{"name": "shop"}); err != nil {
		t.Fatal(err)
	}
	var loaded map[string]string
	if err := store.Get(context.Background(), "database", "one", &loaded); err != nil {
		t.Fatal(err)
	}
	if loaded["name"] != "shop" {
		t.Fatalf("record %v", loaded)
	}
}

func TestOpenLegacyDatabaseSavesCopyBeforeMigration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dmsx.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE records (
		kind TEXT NOT NULL,
		id TEXT NOT NULL,
		body TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (kind, id)
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO records(kind, id, body, updated_at) VALUES('database', 'legacy', '{"id":"legacy"}', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)

	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	version, err := store.SchemaVersion(context.Background())
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	if version != CurrentSchemaVersion {
		store.Close()
		t.Fatalf("schema version %d, want %d", version, CurrentSchemaVersion)
	}
	records, err := store.AllRecords(context.Background())
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Kind != "database" || records[0].ID != "legacy" {
		store.Close()
		t.Fatalf("records after migration %+v", records)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	copies, err := filepath.Glob(filepath.Join(dir, "backup", "dmsx-schema-*.db"))
	if err != nil {
		t.Fatal(err)
	}
	if len(copies) != 1 {
		t.Fatalf("migration copies %v", copies)
	}
	if !strings.Contains(logs.String(), "schema 0 -> 1") || !strings.Contains(logs.String(), copies[0]) {
		t.Fatalf("migration log %q", logs.String())
	}
	info, err := os.Stat(copies[0])
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("migration copy mode %v", info.Mode().Perm())
	}
	copyDB, err := sql.Open("sqlite", "file:"+copies[0])
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := copyDB.QueryRow(`SELECT COUNT(*) FROM records`).Scan(&count); err != nil {
		copyDB.Close()
		t.Fatal(err)
	}
	copyDB.Close()
	if count != 1 {
		t.Fatalf("migration copy holds %d records", count)
	}

	// Opening an already migrated database does not write another copy.
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
	copies, err = filepath.Glob(filepath.Join(dir, "backup", "dmsx-schema-*.db"))
	if err != nil {
		t.Fatal(err)
	}
	if len(copies) != 1 {
		t.Fatalf("second open wrote another copy: %v", copies)
	}
}

func TestOpenRefusesANewerSchema(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dmsx.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO meta(key, value) VALUES('schema_version', '99')`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("newer schema accepted: %v", err)
	}
}
