// Package repo is dmsx's metadata store (SQLite). It holds connections, plans,
// runs and other console records. Backup and archive payloads are not stored
// here; those bytes go to object storage.
package repo

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// CurrentSchemaVersion is the metadata schema this binary understands. Open
// migrates an older database after saving a copy of it, and refuses a newer
// database instead of writing into a schema it does not know.
const CurrentSchemaVersion = 1

// Record is one raw metadata row, used by export and import.
type Record struct {
	Kind      string          `json:"kind"`
	ID        string          `json:"id"`
	Body      json.RawMessage `json:"body"`
	UpdatedAt string          `json:"updatedAt"`
}

// Repo is the SQLite-backed metadata repository for one dmsx data directory.
type Repo struct{ db *sql.DB }

func Open(path string) (*Repo, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := migrate(context.Background(), db, path); err != nil {
		db.Close()
		return nil, err
	}
	return &Repo{db: db}, nil
}

func migrate(ctx context.Context, db *sql.DB, path string) error {
	hasRecords, err := tableExists(ctx, db, "records")
	if err != nil {
		return err
	}
	hasMeta, err := tableExists(ctx, db, "meta")
	if err != nil {
		return err
	}
	version := 0
	if hasMeta {
		var raw string
		err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&raw)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			version, err = strconv.Atoi(raw)
			if err != nil {
				return fmt.Errorf("metadata schema_version %q is not a number", raw)
			}
		}
	}
	if version > CurrentSchemaVersion {
		return fmt.Errorf("metadata schema %d is newer than this dmsx (%d)", version, CurrentSchemaVersion)
	}
	if version == CurrentSchemaVersion {
		return nil
	}
	if hasRecords || hasMeta {
		copyPath, err := backupBeforeMigration(ctx, db, path, version)
		if err != nil {
			return err
		}
		log.Printf("repo: schema %d -> %d, database copy saved to %s", version, CurrentSchemaVersion, copyPath)
	} else {
		log.Printf("repo: schema %d -> %d", version, CurrentSchemaVersion)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for level := version + 1; level <= CurrentSchemaVersion; level++ {
		if err := applyMigration(ctx, tx, level); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS meta (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES('schema_version', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		strconv.Itoa(CurrentSchemaVersion)); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func tableExists(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var found string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return found == name, nil
}

func applyMigration(ctx context.Context, tx *sql.Tx, level int) error {
	switch level {
	case 1:
		_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS records (
			kind TEXT NOT NULL,
			id TEXT NOT NULL,
			body TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (kind, id)
		)`)
		return err
	default:
		return fmt.Errorf("no metadata migration for schema %d", level)
	}
}

// backupBeforeMigration writes a consistent SQLite copy under <data>/backup
// before any schema change touches the metadata database.
func backupBeforeMigration(ctx context.Context, db *sql.DB, path string, from int) (string, error) {
	dir := filepath.Join(filepath.Dir(path), "backup")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	target := filepath.Join(dir, fmt.Sprintf("dmsx-schema-v%d-to-v%d-%s.db", from, CurrentSchemaVersion, stamp))
	for attempt := 1; ; attempt++ {
		if _, err := os.Stat(target); os.IsNotExist(err) {
			break
		}
		target = filepath.Join(dir, fmt.Sprintf("dmsx-schema-v%d-to-v%d-%s-%d.db", from, CurrentSchemaVersion, stamp, attempt))
	}
	escaped := strings.ReplaceAll(target, "'", "''")
	if _, err := db.ExecContext(ctx, "VACUUM INTO '"+escaped+"'"); err != nil {
		return "", fmt.Errorf("save the metadata database copy: %w", err)
	}
	if err := os.Chmod(target, 0o600); err != nil {
		return "", err
	}
	return target, nil
}

func (r *Repo) Close() error { return r.db.Close() }

// SchemaVersion reads the schema version stored in the repository.
func (r *Repo) SchemaVersion(ctx context.Context) (int, error) {
	var raw string
	if err := r.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&raw); err != nil {
		return 0, err
	}
	return strconv.Atoi(raw)
}

// AllRecords returns every metadata row in a stable order.
func (r *Repo) AllRecords(ctx context.Context) ([]Record, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT kind, id, body, updated_at FROM records ORDER BY kind, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []Record
	for rows.Next() {
		var record Record
		var body string
		if err := rows.Scan(&record.Kind, &record.ID, &body, &record.UpdatedAt); err != nil {
			return nil, err
		}
		record.Body = json.RawMessage(body)
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if records == nil {
		records = []Record{}
	}
	return records, nil
}

// PutRecords writes exported rows into an empty repository, keeping their
// original updated_at values.
func (r *Repo) PutRecords(ctx context.Context, records []Record) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.Kind == "" || record.ID == "" {
			_ = tx.Rollback()
			return fmt.Errorf("a record needs a kind and an id")
		}
		if !json.Valid(record.Body) {
			_ = tx.Rollback()
			return fmt.Errorf("%s %s body is not valid JSON", record.Kind, record.ID)
		}
		updated := record.UpdatedAt
		if updated == "" {
			updated = time.Now().UTC().Format(time.RFC3339Nano)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO records(kind, id, body, updated_at) VALUES(?, ?, ?, ?)`,
			record.Kind, record.ID, string(record.Body), updated); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (r *Repo) Put(ctx context.Context, kind, id string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = r.db.ExecContext(ctx, `INSERT INTO records(kind, id, body, updated_at) VALUES(?, ?, ?, ?)
		ON CONFLICT(kind, id) DO UPDATE SET body = excluded.body, updated_at = excluded.updated_at`,
		kind, id, string(body), time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (r *Repo) Get(ctx context.Context, kind, id string, dest any) error {
	var body string
	err := r.db.QueryRowContext(ctx, `SELECT body FROM records WHERE kind = ? AND id = ?`, kind, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s %s not found", kind, id)
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(body), dest)
}

func (r *Repo) List(ctx context.Context, kind string, dest any) error {
	rows, err := r.db.QueryContext(ctx, `SELECT body FROM records WHERE kind = ? ORDER BY updated_at DESC`, kind)
	if err != nil {
		return err
	}
	defer rows.Close()
	var raw []json.RawMessage
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return err
		}
		raw = append(raw, json.RawMessage(body))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	if string(encoded) == "null" {
		encoded = []byte("[]")
	}
	return json.Unmarshal(encoded, dest)
}

// ListPrefix reads the records of one kind whose id starts with prefix. A run
// keeps one record per batch under "<run id>:", so this reads one run's
// batches without walking every batch of every run.
func (r *Repo) ListPrefix(ctx context.Context, kind, prefix string, dest any) error {
	rows, err := r.db.QueryContext(ctx,
		`SELECT body FROM records WHERE kind = ? AND substr(id, 1, ?) = ? ORDER BY id`,
		kind, len(prefix), prefix)
	if err != nil {
		return err
	}
	defer rows.Close()
	var raw []json.RawMessage
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return err
		}
		raw = append(raw, json.RawMessage(body))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	if string(encoded) == "null" {
		encoded = []byte("[]")
	}
	return json.Unmarshal(encoded, dest)
}

// Prune keeps the keep most recently written records of kind.
func (r *Repo) Prune(ctx context.Context, kind string, keep int) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM records WHERE kind = ? AND id NOT IN (
		SELECT id FROM records WHERE kind = ? ORDER BY updated_at DESC LIMIT ?)`, kind, kind, keep)
	return err
}

func (r *Repo) Delete(ctx context.Context, kind, id string) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM records WHERE kind = ? AND id = ?`, kind, id)
	return err
}
