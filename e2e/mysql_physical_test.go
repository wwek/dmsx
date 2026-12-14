//go:build e2e

package e2e

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// The port the server listens on inside the container. A connection with
	// SSH set is made from that host's side, so this is the pair dmsx records.
	physicalServerPort = 3306
)

// physicalMySQLPort is the host port the physical container publishes. It is
// separate from the MariaDB default (13307), and the environment can move it
// so two suites do not fight over the same host port.
func physicalMySQLPort() int {
	if text := os.Getenv("DMSX_E2E_PHYSICAL_MYSQL_PORT"); text != "" {
		if port, err := strconv.Atoi(text); err == nil && port > 0 {
			return port
		}
	}
	return 13308
}

func physicalSSHPort() int {
	if text := os.Getenv("DMSX_E2E_PHYSICAL_SSH_PORT"); text != "" {
		if port, err := strconv.Atoi(text); err == nil && port > 0 {
			return port
		}
	}
	return 2222
}

func physicalProject() string {
	if name := os.Getenv("DMSX_E2E_PHYSICAL_PROJECT"); name != "" {
		return name
	}
	return "dmsx-e2e-physical"
}

// TestMySQLPhysicalBackupAndRestore backs the whole instance up through
// xtrabackup on the database host, restores that stream into a second data
// directory on the same host, starts a server on the copy, and compares every
// table's row count and checksum with the instance the backup came from.
func TestMySQLPhysicalBackupAndRestore(t *testing.T) {
	key, scratch := startPhysicalStack(t)
	ssh := map[string]any{"host": "127.0.0.1", "port": physicalSSHPort(), "user": "root", "key": key}

	// Two databases, so the run has to be one instance-wide stream and the
	// check has to read tables outside the connection's own database.
	physicalSQL(t, "", "CREATE DATABASE IF NOT EXISTS crm")
	physicalSQL(t, "crm", `CREATE TABLE accounts (
		id BIGINT NOT NULL PRIMARY KEY,
		name VARCHAR(64) NOT NULL,
		balance DECIMAL(12,2) NOT NULL
	) ENGINE=InnoDB`)
	physicalSQL(t, "shop", `CREATE TABLE orders (
		id BIGINT NOT NULL PRIMARY KEY,
		sku VARCHAR(32) NOT NULL,
		amount INT NOT NULL
	) ENGINE=InnoDB`)
	physicalSQL(t, "shop", `SET SESSION cte_max_recursion_depth = 100000;
		INSERT INTO orders (id, sku, amount)
		WITH RECURSIVE seq (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 5000)
		SELECT n, CONCAT('sku-', n), n * 7 FROM seq`)
	physicalSQL(t, "crm", `SET SESSION cte_max_recursion_depth = 100000;
		INSERT INTO accounts (id, name, balance)
		WITH RECURSIVE seq (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 777)
		SELECT n, CONCAT('account-', n), n * 1.5 FROM seq`)

	baseline := map[string]string{
		"shop.orders":  physicalRowAndChecksum(t, "shop", "orders"),
		"crm.accounts": physicalRowAndChecksum(t, "crm", "accounts"),
	}

	database := postJSON(t, "/api/databases", map[string]any{
		"name": "physical", "engine": "mysql", "host": "127.0.0.1", "port": physicalServerPort,
		"username": "root", "password": "dmsx-e2e", "database": "shop", "version": "8.4",
		"ssh": ssh,
	})
	databaseID := database["id"].(string)
	postOK(t, "/api/databases/"+databaseID+"/test", nil)

	storage := postJSON(t, "/api/storages", map[string]any{
		"name": "physical", "type": "LOCAL", "settings": map[string]string{"path": scratch.archive},
	})
	postOK(t, "/api/storages/"+storage["id"].(string)+"/test", nil)

	plan := postJSON(t, "/api/backups/configs", map[string]any{
		"name": "physical", "databaseId": databaseID, "storageId": storage["id"].(string),
		"method": "physical", "physicalMode": "full",
		"schedule":  map[string]string{"type": "HOURLY"},
		"retention": map[string]any{"kind": "COUNT", "count": 2},
	})
	run := postJSON(t, "/api/backups/configs/"+plan["id"].(string)+"/run", nil)
	finished := waitRun(t, run["id"].(string))
	if finished["status"] != "success" {
		t.Fatalf("physical backup failed: %v", finished["error"])
	}
	if finished["codec"] != "mysql-xbstream" {
		t.Fatalf("codec is %v, want mysql-xbstream", finished["codec"])
	}
	if finished["method"] != "physical" {
		t.Fatalf("run method is %v, want physical", finished["method"])
	}
	if finished["physicalKind"] != "FULL" {
		t.Fatalf("physicalKind is %v, want FULL", finished["physicalKind"])
	}
	objectKey := finished["fileName"].(string)
	if !strings.HasSuffix(objectKey, ".xbstream") {
		t.Fatalf("object key %q does not end in .xbstream", objectKey)
	}
	objectPath := filepath.Join(scratch.archive, objectKey)
	info, err := os.Stat(objectPath)
	if err != nil {
		t.Fatalf("stored object: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("stored object is empty")
	}
	// The pipeline compresses the xbstream before it reaches storage, so the
	// object starts with a zstd frame rather than an xbstream chunk header.
	head := make([]byte, 4)
	file, err := os.Open(objectPath)
	if err != nil {
		t.Fatal(err)
	}
	_, readErr := file.Read(head)
	file.Close()
	if readErr != nil {
		t.Fatalf("read object head: %v", readErr)
	}
	if !bytes.Equal(head, []byte{0x28, 0xb5, 0x2f, 0xfd}) {
		t.Fatalf("object head is %x, want a zstd frame", head)
	}
	// Whatever dmsx staged locally was removed: the backup ran from the
	// tool's stdout into storage and kept no copy.
	if empty, err := dirEmpty(scratch.tmp); err != nil || !empty {
		t.Fatalf("the dmsx scratch directory kept a file from the backup (empty=%v err=%v)", empty, err)
	}

	restore := postJSON(t, "/api/backups/runs/"+finished["id"].(string)+"/restore", map[string]any{
		"host": "127.0.0.1", "port": 3307, "username": "root", "password": "dmsx-e2e",
		"dataDir": "/restore/qa", "verify": true, "ssh": ssh,
	})
	restored := waitPhysicalRestore(t, restore["id"].(string), 10*time.Minute)
	if restored["status"] != "success" {
		t.Fatalf("restore failed: %v\nreport: %v", restored["error"], restored["report"])
	}
	report := fmt.Sprint(restored["report"])
	t.Logf("restore report: %s", report)
	for table, want := range baseline {
		if !strings.Contains(report, table+" "+want) {
			t.Fatalf("restore report does not carry %s %s:\n%s", table, want, report)
		}
	}
	// The copy stays on disk; the server started to read it does not.
	if err := physicalCompose("exec", "-T", "mysql-physical", "sh", "-c",
		"test -s /restore/qa/mysql.ibd"); err != nil {
		t.Fatalf("restored data directory is missing: %v", err)
	}
	if err := physicalCompose("exec", "-T", "mysql-physical", "sh", "-c",
		"mysqladmin -h127.0.0.1 -P3307 -uroot -pdmsx-e2e ping"); err == nil {
		t.Fatal("the restored server is still listening on 3307")
	}

	// The same connection still backs up logically, and that mode restores
	// into a database name.
	physicalSQL(t, "", "CREATE DATABASE IF NOT EXISTS shop_copy")
	logical := postJSON(t, "/api/backups/configs", map[string]any{
		"name": "logical", "databaseId": databaseID, "storageId": storage["id"].(string),
		"method": "logical", "databases": []string{"shop"},
		"schedule":  map[string]string{"type": "HOURLY"},
		"retention": map[string]any{"kind": "COUNT", "count": 2},
	})
	logicalRun := postJSON(t, "/api/backups/configs/"+logical["id"].(string)+"/run", nil)
	logicalDone := waitRun(t, logicalRun["id"].(string))
	if logicalDone["status"] != "success" {
		t.Fatalf("logical backup failed: %v", logicalDone["error"])
	}
	if logicalDone["codec"] != "mysql-native" {
		t.Fatalf("logical codec is %v, want mysql-native", logicalDone["codec"])
	}
	copyRun := postJSON(t, "/api/backups/runs/"+logicalDone["id"].(string)+"/restore", map[string]any{
		"host": "127.0.0.1", "port": physicalMySQLPort(), "username": "root", "password": "dmsx-e2e",
		"database": "shop_copy", "verify": true,
	})
	copyDone := waitRestore(t, copyRun["id"].(string))
	if copyDone["status"] != "success" {
		t.Fatalf("logical restore failed: %v", copyDone["error"])
	}
	if got := physicalScalar(t, "SELECT COUNT(*) FROM shop_copy.orders"); got != "5000" {
		t.Fatalf("shop_copy.orders holds %s rows, want 5000", got)
	}
}

type physicalScratch struct {
	archive string
	tmp     string
}

// startPhysicalStack brings up the MySQL host that carries XtraBackup and an
// SSH server, plus one dmsx process pointed at it. It returns the private key
// dmsx uses for that host and the directories the run writes to.
func startPhysicalStack(t *testing.T) (string, physicalScratch) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatal("docker is required")
	}
	keyDir := scratchDir(t, "physical-ssh")
	keyPath := filepath.Join(keyDir, "id_ed25519")
	if _, err := os.Stat(keyPath); err != nil {
		gen := exec.Command("ssh-keygen", "-t", "ed25519", "-N", "", "-C", "dmsx-e2e", "-f", keyPath)
		if out, err := gen.CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v\n%s", err, out)
		}
	}
	public, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("DMSX_E2E_SSH_PUBKEY", strings.TrimSpace(string(public))); err != nil {
		t.Fatal(err)
	}
	// A failed run keeps its container for diagnosis (see the cleanup below),
	// so clear any stack an earlier failed run left under this project name
	// before starting. Otherwise the instance still holds its tables and the
	// next run fails on CREATE TABLE.
	if err := physicalCompose("down", "-v"); err != nil {
		t.Logf("cleaning a leftover physical stack before start: %v", err)
	}
	if err := physicalCompose("up", "-d", "--build", "--wait"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// A failed run keeps its container so the restore target and the
		// server log stay readable.
		if t.Failed() {
			return
		}
		_ = physicalCompose("down", "-v")
	})

	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(scratchDir(t, "physical-bin"), "dmsx")
	build := exec.Command("go", "build", "-o", bin, "./cmd/dmsx")
	build.Dir = root
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		t.Fatal(err)
	}
	data := scratchDir(t, "physical-data")
	tmp := scratchDir(t, "physical-tmp")
	addr := serverAddr(t)
	server := exec.Command(bin)
	server.Env = append(os.Environ(),
		"DMSX_ADDR="+addr,
		"DMSX_DATA="+data,
		// Everything dmsx stages locally lands here, so the test can show the
		// backup left nothing behind.
		"TMPDIR="+tmp,
	)
	server.Stdout, server.Stderr = os.Stdout, os.Stderr
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = server.Process.Kill()
		_, _ = server.Process.Wait()
	})
	waitHealthy(t, baseURL+"/api/health")
	sessionCookie = ""
	signIn(t)
	private, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(private), physicalScratch{archive: scratchDir(t, "physical-storage"), tmp: tmp}
}

// freePort returns a port the kernel had free a moment ago.
// waitPhysicalRestore waits longer than the shared helper because a restore
// unpacks, prepares and then starts a server on the copy.
func waitPhysicalRestore(t *testing.T, id string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	next := time.Now()
	for time.Now().Before(deadline) {
		for _, row := range getArray(t, "/api/backups/restores") {
			if row["id"] == id && row["status"] != "running" {
				return row
			}
		}
		if time.Now().After(next) {
			next = time.Now().Add(20 * time.Second)
			t.Logf("restore %s is still running", id)
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("restore did not finish")
	return nil
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func physicalCompose(args ...string) error {
	cmd := exec.Command("docker", append([]string{
		"compose", "-f", "docker-compose.physical.yml", "-p", physicalProject(),
	}, args...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// physicalSQL runs one statement in the named database through the container's
// own client.
func physicalSQL(t *testing.T, database, query string) {
	t.Helper()
	args := []string{"exec", "-T", "mysql-physical", "mysql", "-uroot", "-pdmsx-e2e"}
	if database != "" {
		args = append(args, database)
	}
	args = append(args, "-e", query)
	if err := physicalCompose(args...); err != nil {
		t.Fatalf("mysql: %v", err)
	}
}

func physicalScalar(t *testing.T, query string) string {
	t.Helper()
	cmd := exec.Command("docker", "compose", "-f", "docker-compose.physical.yml", "-p", physicalProject(),
		"exec", "-T", "mysql-physical", "mysql", "-uroot", "-pdmsx-e2e", "-N", "-B", "-e", query)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("mysql: %v", err)
	}
	return strings.TrimSpace(lastLine(out))
}

// physicalRowAndChecksum is the pair the restore report has to repeat.
func physicalRowAndChecksum(t *testing.T, database, table string) string {
	t.Helper()
	rows := physicalScalar(t, fmt.Sprintf("SELECT COUNT(*) FROM %s.%s", database, table))
	raw := physicalScalar(t, fmt.Sprintf("CHECKSUM TABLE %s.%s", database, table))
	fields := strings.Split(raw, "\t")
	if len(fields) < 2 {
		t.Fatalf("CHECKSUM TABLE %s.%s returned %q", database, table, raw)
	}
	return fmt.Sprintf("rows=%s checksum=%s", rows, fields[len(fields)-1])
}

// dirEmpty reports whether a directory holds no entry at all.
func dirEmpty(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}
