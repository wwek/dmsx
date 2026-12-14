package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"dmsx/internal/repo"
)

const (
	exportFormat  = "dmsx-export"
	exportVersion = 1
)

type exportBundle struct {
	Format        string        `json:"format"`
	Version       int           `json:"version"`
	SchemaVersion int           `json:"schemaVersion"`
	ExportedAt    time.Time     `json:"exportedAt"`
	MasterKey     string        `json:"masterKey"`
	Records       []repo.Record `json:"records"`
}

// ExportSummary describes one exported metadata bundle.
type ExportSummary struct {
	File          string
	SchemaVersion int
	Records       int
	Kinds         map[string]int
}

// ImportSummary describes one imported metadata bundle.
type ImportSummary struct {
	File          string
	SchemaVersion int
	Records       int
	Kinds         map[string]int
}

// ExportData writes every metadata record and the master key into one 0600
// JSON file. The file carries the key that opens sealed connection passwords
// and encrypted backups, so it is written with owner-only permissions.
func ExportData(dataDir, outPath string) (ExportSummary, error) {
	keyBytes, err := os.ReadFile(filepath.Join(dataDir, "master.key"))
	if err != nil {
		return ExportSummary{}, fmt.Errorf("read master.key: %w", err)
	}
	master := strings.TrimSpace(string(keyBytes))
	if err := validateMasterKey(master); err != nil {
		return ExportSummary{}, err
	}
	dbPath := filepath.Join(dataDir, "dmsx.db")
	if _, err := os.Stat(dbPath); err != nil {
		return ExportSummary{}, fmt.Errorf("metadata database in %s: %w", dataDir, err)
	}
	store, err := repo.Open(dbPath)
	if err != nil {
		return ExportSummary{}, err
	}
	defer store.Close()
	ctx := context.Background()
	version, err := store.SchemaVersion(ctx)
	if err != nil {
		return ExportSummary{}, err
	}
	records, err := store.AllRecords(ctx)
	if err != nil {
		return ExportSummary{}, err
	}
	bundle := exportBundle{
		Format:        exportFormat,
		Version:       exportVersion,
		SchemaVersion: version,
		ExportedAt:    time.Now().UTC(),
		MasterKey:     master,
		Records:       records,
	}
	if err := writeExportFile(outPath, bundle); err != nil {
		return ExportSummary{}, err
	}
	kinds := map[string]int{}
	for _, record := range records {
		kinds[record.Kind]++
	}
	return ExportSummary{File: outPath, SchemaVersion: version, Records: len(records), Kinds: kinds}, nil
}

func writeExportFile(outPath string, bundle exportBundle) error {
	dir := filepath.Dir(outPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(dir, ".dmsx-export-*")
	if err != nil {
		return err
	}
	cleanup := temporary.Name()
	defer os.Remove(cleanup)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return err
	}
	encoder := json.NewEncoder(temporary)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(bundle); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary.Name(), outPath); err != nil {
		return err
	}
	cleanup = ""
	return os.Chmod(outPath, 0o600)
}

// ImportData loads an exported bundle into an empty data directory: it writes
// master.key 0600 and restores every metadata record with its timestamps.
func ImportData(dataDir, inPath string) (ImportSummary, error) {
	raw, err := os.ReadFile(inPath)
	if err != nil {
		return ImportSummary{}, err
	}
	var bundle exportBundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return ImportSummary{}, fmt.Errorf("read %s: %w", inPath, err)
	}
	if bundle.Format != exportFormat || bundle.Version != exportVersion {
		return ImportSummary{}, fmt.Errorf("%s is not a dmsx export (format %q version %d)", inPath, bundle.Format, bundle.Version)
	}
	if bundle.SchemaVersion < 1 || bundle.SchemaVersion > repo.CurrentSchemaVersion {
		return ImportSummary{}, fmt.Errorf("export schema %d is not supported by this dmsx (%d)", bundle.SchemaVersion, repo.CurrentSchemaVersion)
	}
	master := strings.TrimSpace(bundle.MasterKey)
	if err := validateMasterKey(master); err != nil {
		return ImportSummary{}, err
	}
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return ImportSummary{}, err
	}
	for _, name := range []string{"master.key", "dmsx.db", "dmsx.db-wal", "dmsx.db-shm"} {
		if _, err := os.Stat(filepath.Join(dataDir, name)); err == nil {
			return ImportSummary{}, fmt.Errorf("%s already holds %s; import into an empty data directory", dataDir, name)
		} else if !os.IsNotExist(err) {
			return ImportSummary{}, err
		}
	}
	cleanup := func() {
		for _, name := range []string{"master.key", "dmsx.db", "dmsx.db-wal", "dmsx.db-shm"} {
			_ = os.Remove(filepath.Join(dataDir, name))
		}
	}
	keyPath := filepath.Join(dataDir, "master.key")
	if err := os.WriteFile(keyPath, []byte(master+"\n"), 0o600); err != nil {
		cleanup()
		return ImportSummary{}, err
	}
	store, err := repo.Open(filepath.Join(dataDir, "dmsx.db"))
	if err != nil {
		cleanup()
		return ImportSummary{}, err
	}
	if err := store.PutRecords(context.Background(), bundle.Records); err != nil {
		store.Close()
		cleanup()
		return ImportSummary{}, err
	}
	if err := store.Close(); err != nil {
		cleanup()
		return ImportSummary{}, err
	}
	kinds := map[string]int{}
	for _, record := range bundle.Records {
		kinds[record.Kind]++
	}
	return ImportSummary{File: inPath, SchemaVersion: bundle.SchemaVersion, Records: len(bundle.Records), Kinds: kinds}, nil
}

func validateMasterKey(master string) error {
	key, err := base64.StdEncoding.DecodeString(master)
	if err != nil {
		return fmt.Errorf("master key is not base64: %w", err)
	}
	if len(key) != 32 {
		return fmt.Errorf("master key must be 32 bytes")
	}
	return nil
}
