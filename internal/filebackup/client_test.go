package filebackup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dmsx/internal/scratch"
	"dmsx/internal/storage"
)

func TestRepoForNamesTheEndpointAndKeepsCredentialsInTheEnvironment(t *testing.T) {
	settings, err := json.Marshal(storage.S3Settings{
		Bucket: "bkt", Region: "cn-east-1", Endpoint: "s3-cn-east-1.qiniucs.com",
		AccessKey: "ak", SecretKey: "sk", Prefix: "dmsx",
	})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := RepoFor(storage.TypeQiniu, settings, "dmsx-files/plan-1")
	if err != nil {
		t.Fatal(err)
	}
	if want := "s3:https://s3-cn-east-1.qiniucs.com/bkt/dmsx/dmsx-files/plan-1"; repo.Location != want {
		t.Fatalf("location %q", repo.Location)
	}
	joined := strings.Join(repo.Env, " ")
	for _, want := range []string{"AWS_ACCESS_KEY_ID=ak", "AWS_SECRET_ACCESS_KEY=sk", "AWS_DEFAULT_REGION=cn-east-1"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("env %q is missing %q", joined, want)
		}
	}
	if strings.Contains(repo.Location, "sk") {
		t.Fatal("the secret key reached the repository URL")
	}
}

func TestRepoForLocalIsADirectoryUnderTheStorage(t *testing.T) {
	dir := localTemp(t)
	settings, err := json.Marshal(map[string]string{"path": dir})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := RepoFor(storage.TypeLocal, settings, "dmsx-files/plan-1")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "dmsx-files", "plan-1"); repo.Location != want || repo.LocalPath != want {
		t.Fatalf("location %q local %q", repo.Location, repo.LocalPath)
	}
}

func TestRepoForRefusesAStorageResticCannotUse(t *testing.T) {
	if _, err := RepoFor(storage.TypeFTP, json.RawMessage(`{}`), "x"); err == nil {
		t.Fatal("FTP was accepted as a restic repository")
	}
}

// fakeRestic stands in for the binary and records what it was given, so the
// test can check that the password reaches it through the environment.
func fakeRestic(t *testing.T, script string) (bin string, recorded string) {
	t.Helper()
	dir := localTemp(t)
	recorded = filepath.Join(dir, "argv.txt")
	bin = filepath.Join(dir, "restic")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + recorded + "\"\n" +
		"if [ -n \"$RESTIC_PASSWORD_FILE\" ]; then cat \"$RESTIC_PASSWORD_FILE\" > \"" + recorded + ".pw\"; fi\n" +
		script + "\n"
	if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, recorded
}

// The password goes through RESTIC_PASSWORD_FILE, never through an argument.
func TestClientPassesThePasswordThroughAFile(t *testing.T) {
	scratch.Use(localTemp(t))
	bin, recorded := fakeRestic(t, `echo '{"message_type":"summary","snapshot_id":"abc","total_files_processed":1}'`)
	client := Client{Bin: bin, Repository: "/repo", Password: "hunter2", CacheDir: localTemp(t), NoCache: true}
	if _, err := client.Backup(context.Background(), BackupOptions{Paths: []string{"/data"}}); err != nil {
		t.Fatal(err)
	}
	argv, err := os.ReadFile(recorded)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(argv), "hunter2") {
		t.Fatalf("the password reached the arguments: %s", argv)
	}
	password, err := os.ReadFile(recorded + ".pw")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(password)) != "hunter2" {
		t.Fatalf("the password file holds %q", password)
	}
	if !strings.Contains(string(argv), "--no-cache") {
		t.Fatalf("a backup did not opt out of the cache: %s", argv)
	}
}

func TestBackupReadsTheSummaryAndTheProgress(t *testing.T) {
	scratch.Use(localTemp(t))
	bin, _ := fakeRestic(t, `cat <<'EOF'
{"message_type":"status","percent_done":0.5,"total_files":4,"files_done":2,"total_bytes":100,"bytes_done":50,"current_files":["/data/big"]}
{"message_type":"summary","files_new":3,"files_changed":1,"data_added":4096,"total_files_processed":4,"total_bytes_processed":100,"total_duration":2.5,"snapshot_id":"deadbeef"}
EOF`)
	client := Client{Bin: bin, Repository: "/repo", Password: "p", CacheDir: localTemp(t)}
	var seen []Progress
	result, err := client.Backup(context.Background(), BackupOptions{
		Paths:      []string{"/data"},
		OnProgress: func(p Progress) { seen = append(seen, p) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Summary.SnapshotID != "deadbeef" || result.Summary.DataAdded != 4096 || result.Summary.FilesChanged != 1 {
		t.Fatalf("summary %+v", result.Summary)
	}
	if len(seen) != 1 || seen[0].BytesDone != 50 || seen[0].Current[0] != "/data/big" {
		t.Fatalf("progress %+v", seen)
	}
	if result.Partial {
		t.Fatal("a complete backup was reported as partial")
	}
}

// Exit code 3 is a snapshot with unreadable files. It is not a failed run, and
// it is not a complete one either.
func TestBackupWithUnreadableFilesIsPartial(t *testing.T) {
	scratch.Use(localTemp(t))
	bin, _ := fakeRestic(t, `cat <<'EOF'
{"message_type":"error","error":{"message":"permission denied"},"during":"archival","item":"/data/locked"}
{"message_type":"summary","snapshot_id":"abc","total_files_processed":1}
{"message_type":"exit_error","code":3,"message":"Warning: at least one source file could not be read"}
EOF
exit 3`)
	client := Client{Bin: bin, Repository: "/repo", Password: "p", CacheDir: localTemp(t)}
	result, err := client.Backup(context.Background(), BackupOptions{Paths: []string{"/data"}})
	if err != nil {
		t.Fatalf("exit code 3 was treated as a failed run: %v", err)
	}
	if !result.Partial || result.ExitCode != 3 {
		t.Fatalf("result %+v", result)
	}
	if len(result.FileErrors) != 1 || !strings.Contains(result.FileErrors[0], "/data/locked") {
		t.Fatalf("file errors %+v", result.FileErrors)
	}
}

// A run that dies before the summary must not look like a backup.
func TestBackupWithoutASnapshotFails(t *testing.T) {
	scratch.Use(localTemp(t))
	bin, _ := fakeRestic(t, `cat <<'EOF'
{"message_type":"exit_error","code":1,"message":"Fatal: unable to open repository"}
EOF
exit 1`)
	client := Client{Bin: bin, Repository: "/repo", Password: "p", CacheDir: localTemp(t)}
	result, err := client.Backup(context.Background(), BackupOptions{Paths: []string{"/data"}})
	if err == nil {
		t.Fatalf("a fatal run was accepted: %+v", result)
	}
	var fatal *FatalError
	if !errors.As(err, &fatal) || fatal.ExitCode != 1 {
		t.Fatalf("error %v", err)
	}
}
