package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"dmsx/internal/repo"
	"dmsx/internal/retention"
	"dmsx/internal/schedule"
	"dmsx/internal/streamcrypt"
)

func TestExportImportKeepsRecordsAndEncryptedBackupsReadable(t *testing.T) {
	sourceDir := t.TempDir()
	application, err := Open(sourceDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const databasePassword = "connection-secret-for-export"
	database, err := application.CreateDatabase(ctx, Database{
		Name: "shop", Engine: "mysql", Host: "127.0.0.1", Port: 3306,
		Username: "root", Password: databasePassword, Database: "shop",
	})
	if err != nil {
		t.Fatal(err)
	}
	storageDir := t.TempDir()
	rawSettings, _ := json.Marshal(map[string]string{"path": storageDir})
	storage, err := application.CreateStorage(ctx, Storage{Name: "disk", Type: "LOCAL", Settings: rawSettings})
	if err != nil {
		t.Fatal(err)
	}
	config, err := application.CreateConfig(ctx, BackupConfig{
		Name: "nightly", DatabaseID: database.ID, StorageID: storage.ID,
		Method: "logical", Schedule: schedule.Schedule{Type: schedule.TypeHourly},
		Retention: retention.Policy{Kind: retention.KindCount, Count: 7},
	})
	if err != nil {
		t.Fatal(err)
	}

	runID := uuid.NewString()
	fileID, err := uuid.Parse(runID)
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("encrypted-backup-stream-payload")
	var encrypted bytes.Buffer
	writer, err := streamcrypt.NewWriter(&encrypted, application.master, fileID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	fileName := "backups/" + database.ID + "/" + runID + ".archive.gz.enc"
	objectPath := filepath.Join(storageDir, filepath.FromSlash(fileName))
	if err := os.MkdirAll(filepath.Dir(objectPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, encrypted.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	run := BackupRun{
		ID: runID, ConfigID: config.ID, DatabaseID: database.ID, StorageID: storage.ID,
		Status: "success", FileName: fileName, Codec: "mongo-archive", Encrypted: true,
		Bytes: int64(encrypted.Len()), StartedAt: time.Now().UTC(),
	}
	if err := application.repo.Put(ctx, kindRun, run.ID, run); err != nil {
		t.Fatal(err)
	}
	before, err := application.repo.AllRecords(ctx)
	if err != nil {
		t.Fatal(err)
	}
	beforeKinds := countKinds(before)
	masterKey := application.master
	if err := application.Close(); err != nil {
		t.Fatal(err)
	}

	exportPath := filepath.Join(t.TempDir(), "dmsx-export.json")
	exported, err := ExportData(sourceDir, exportPath)
	if err != nil {
		t.Fatal(err)
	}
	if exported.Records != len(before) || exported.SchemaVersion != 1 {
		t.Fatalf("export summary %+v, records %d", exported, len(before))
	}
	info, err := os.Stat(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("export file mode %v", info.Mode().Perm())
	}
	if !bytes.Contains(mustRead(t, exportPath), []byte("masterKey")) {
		t.Fatal("the export does not carry the master key")
	}

	targetDir := filepath.Join(t.TempDir(), "imported")
	imported, err := ImportData(targetDir, exportPath)
	if err != nil {
		t.Fatal(err)
	}
	if imported.Records != exported.Records {
		t.Fatalf("import summary %+v, export %+v", imported, exported)
	}
	if imported.Kinds[kindDatabase] != 1 || imported.Kinds[kindConfig] != 1 || imported.Kinds[kindRun] != 1 {
		t.Fatalf("imported kinds %v", imported.Kinds)
	}
	if _, err := ImportData(targetDir, exportPath); err == nil {
		t.Fatal("import into a non-empty data directory was accepted")
	}

	restored, err := Open(targetDir)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	loadedDB, err := restored.database(ctx, database.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loadedDB.Password != databasePassword {
		t.Fatalf("the connection password after import is %q", loadedDB.Password)
	}
	if restored.master != masterKey {
		t.Fatal("the master key changed during export/import")
	}
	after, err := restored.repo.AllRecords(ctx)
	if err != nil {
		t.Fatal(err)
	}
	afterKinds := countKinds(after)
	if len(after) != len(before) {
		t.Fatalf("record count after import %d, before %d", len(after), len(before))
	}
	for kind, count := range beforeKinds {
		if afterKinds[kind] != count {
			t.Fatalf("kind %s has %d records after import, want %d", kind, afterKinds[kind], count)
		}
	}
	body, _, err := restored.OpenRun(ctx, runID)
	if err != nil {
		t.Fatalf("open the encrypted backup after import: %v", err)
	}
	defer body.Close()
	decoded, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, plain) {
		t.Fatalf("decrypted backup after import %q", decoded)
	}
}

func countKinds(records []repo.Record) map[string]int {
	counts := map[string]int{}
	for _, record := range records {
		counts[record.Kind]++
	}
	return counts
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
