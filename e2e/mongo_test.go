//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMongoBackupRestoreAndExport uses its own compose project and ports so it
// can run beside the MySQL and PostgreSQL suites without touching them.
func TestMongoBackupRestoreAndExport(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatal("docker is required")
	}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(root, ".local", "tmp", fmt.Sprintf("mongo-e2e-%d-%d", os.Getpid(), time.Now().UnixNano()))
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		t.Fatal(err)
	}
	project := fmt.Sprintf("dmsx-e2e-mongo-%d-%d", os.Getpid(), rand.Intn(100000))
	mongoPort := mongoFreePort(t)
	composeUp := func() error {
		_, err := runMongoCompose(project, mongoPort, "up", "-d", "--wait")
		return err
	}
	if err := composeUp(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = runMongoCompose(project, mongoPort, "down", "-v") })

	tools := resolveMongoTools(t, root)
	wrapperDir := filepath.Join(scratch, "bin")
	if err := os.MkdirAll(wrapperDir, 0o755); err != nil {
		t.Fatal(err)
	}
	argvLog := filepath.Join(scratch, "mongo-argv.log")
	dumpWrapper := filepath.Join(wrapperDir, "mongodump")
	restoreWrapper := filepath.Join(wrapperDir, "mongorestore")
	writeMongoWrapper(t, dumpWrapper, tools.dump, argvLog)
	writeMongoWrapper(t, restoreWrapper, tools.restore, argvLog)

	bin := filepath.Join(scratch, "dmsx")
	build := exec.Command("go", "build", "-o", bin, "./cmd/dmsx")
	build.Dir = root
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(scratch, "data")
	storageDir := filepath.Join(scratch, "storage")
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const appPassword = "dmsx-mongo-app-secret"
	const consolePassword = "dmsx-e2e-pass"
	serverEnv := func(data string, port int) []string {
		return append(os.Environ(),
			fmt.Sprintf("DMSX_ADDR=127.0.0.1:%d", port),
			"DMSX_DATA="+data,
			"DMSX_MONGODUMP="+dumpWrapper,
			"DMSX_MONGORESTORE="+restoreWrapper,
		)
	}
	serverPort := mongoFreePort(t)
	first := startMongoDMSServer(t, bin, root, serverEnv(dataDir, serverPort))
	t.Cleanup(first.stop)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", serverPort)
	waitMongoHealthy(t, baseURL+"/api/health")
	client := newMongoTestClient(baseURL)
	client.signIn(t, consolePassword)

	database := client.postJSON(t, "/api/databases", map[string]any{
		"name": "mongo-shop", "engine": "mongodb", "host": "127.0.0.1", "port": mongoPort,
		"username": "dmsx", "password": appPassword, "database": "shop",
	})
	client.postOK(t, "/api/databases/"+database["id"].(string)+"/test", nil)
	storage := client.postJSON(t, "/api/storages", map[string]any{
		"name": "local", "type": "LOCAL", "settings": map[string]string{"path": storageDir},
	})
	client.postOK(t, "/api/storages/"+storage["id"].(string)+"/test", nil)

	config := client.postJSON(t, "/api/backups/configs", map[string]any{
		"name": "mongo-nightly", "databaseId": database["id"], "storageId": storage["id"],
		"method": "logical", "encrypted": true,
		"schedule":  map[string]string{"type": "HOURLY"},
		"retention": map[string]any{"kind": "COUNT", "count": 7},
	})
	run := client.postJSON(t, "/api/backups/configs/"+config["id"].(string)+"/run", nil)
	finished := waitMongoRunCheckingPS(t, client, run["id"].(string), appPassword)
	if finished["status"] != "success" {
		t.Fatalf("mongo backup %+v", finished)
	}
	if finished["encrypted"] != true {
		t.Fatalf("mongo backup was not encrypted: %+v", finished)
	}
	if bytesValue, _ := finished["bytes"].(float64); bytesValue <= 0 {
		t.Fatalf("mongo backup stored no bytes: %+v", finished)
	}

	target := map[string]any{
		"host": "127.0.0.1", "port": mongoPort, "username": "dmsx", "password": appPassword,
		"database": "shop_restored", "verify": true,
	}
	restore := client.postJSON(t, "/api/backups/runs/"+finished["id"].(string)+"/restore", target)
	restored := waitMongoRestore(t, client, restore["id"].(string))
	if restored["status"] != "success" {
		t.Fatalf("mongo restore %+v", restored)
	}
	if report, _ := restored["report"].(string); !strings.Contains(report, "collections=3 documents=7") {
		t.Fatalf("mongo restore report %q", report)
	}
	assertMongoCounts(t, project, mongoPort, "shop", "shop_restored")
	mongoArgvMustHidePassword(t, argvLog, appPassword)

	// Export the metadata from the first data directory, import it into an
	// empty one, and prove the connection and the encrypted backup still work.
	beforeDatabases := len(client.getArray(t, "/api/databases"))
	beforeConfigs := len(client.getArray(t, "/api/backups/configs"))
	beforeRuns := len(client.getArray(t, "/api/backups/runs"))
	first.stop()

	exportPath := filepath.Join(scratch, "dmsx-export.json")
	exportCmd := exec.Command(bin, "export", exportPath)
	exportCmd.Dir = root
	exportCmd.Env = append(os.Environ(), "DMSX_DATA="+dataDir)
	if output, err := exportCmd.CombinedOutput(); err != nil {
		t.Fatalf("dmsx export: %v\n%s", err, output)
	}
	info, err := os.Stat(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("export mode %v", info.Mode().Perm())
	}

	importDir := filepath.Join(scratch, "imported-data")
	importCmd := exec.Command(bin, "import", exportPath)
	importCmd.Dir = root
	importCmd.Env = append(os.Environ(), "DMSX_DATA="+importDir)
	importOutput, err := importCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("dmsx import: %v\n%s", err, importOutput)
	}
	secondPort := mongoFreePort(t)
	second := startMongoDMSServer(t, bin, root, serverEnv(importDir, secondPort))
	t.Cleanup(second.stop)
	secondURL := fmt.Sprintf("http://127.0.0.1:%d", secondPort)
	waitMongoHealthy(t, secondURL+"/api/health")
	client2 := newMongoTestClient(secondURL)
	client2.signInExisting(t, consolePassword)

	if got := len(client2.getArray(t, "/api/databases")); got != beforeDatabases {
		t.Fatalf("databases after import %d, before %d", got, beforeDatabases)
	}
	if got := len(client2.getArray(t, "/api/backups/configs")); got != beforeConfigs {
		t.Fatalf("configs after import %d, before %d", got, beforeConfigs)
	}
	if got := len(client2.getArray(t, "/api/backups/runs")); got != beforeRuns {
		t.Fatalf("runs after import %d, before %d", got, beforeRuns)
	}
	client2.postOK(t, "/api/databases/"+database["id"].(string)+"/test", nil)
	restore2 := client2.postJSON(t, "/api/backups/runs/"+finished["id"].(string)+"/restore", target)
	restored2 := waitMongoRestore(t, client2, restore2["id"].(string))
	if restored2["status"] != "success" {
		t.Fatalf("mongo restore after import %+v", restored2)
	}
	if report, _ := restored2["report"].(string); !strings.Contains(report, "collections=3 documents=7") {
		t.Fatalf("mongo restore report after import %q", report)
	}
	assertMongoCounts(t, project, mongoPort, "shop", "shop_restored")
	mongoArgvMustHidePassword(t, argvLog, appPassword)
}

type mongoTools struct {
	dump    string
	restore string
}

func resolveMongoTools(t *testing.T, root string) mongoTools {
	t.Helper()
	find := func(name string) string {
		if env := os.Getenv("DMSX_E2E_" + strings.ToUpper(name)); env != "" {
			if info, err := os.Stat(env); err == nil && !info.IsDir() {
				return env
			}
		}
		local := filepath.Join(root, ".local", "bin", name)
		if info, err := os.Stat(local); err == nil && !info.IsDir() {
			return local
		}
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
		return ""
	}
	extract := func(name string) string {
		if runtime.GOOS != "linux" {
			return ""
		}
		dir := filepath.Join(root, ".local", "mongo-tools")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, name)
		if info, err := os.Stat(target); err == nil && !info.IsDir() {
			return target
		}
		container := fmt.Sprintf("dmsx-mongo-tool-%d-%d", os.Getpid(), rand.Intn(100000))
		if out, err := exec.Command("docker", "create", "--name", container, "mongo:8").CombinedOutput(); err != nil {
			t.Fatalf("docker create mongo:8: %v\n%s", err, out)
		}
		defer exec.Command("docker", "rm", "-f", container).Run()
		if out, err := exec.Command("docker", "cp", container+":/usr/bin/"+name, target).CombinedOutput(); err != nil {
			t.Fatalf("docker cp %s: %v\n%s", name, err, out)
		}
		if err := os.Chmod(target, 0o755); err != nil {
			t.Fatal(err)
		}
		return target
	}
	dump, restore := find("mongodump"), find("mongorestore")
	if dump == "" {
		dump = extract("mongodump")
	}
	if restore == "" {
		restore = extract("mongorestore")
	}
	if dump == "" || restore == "" {
		t.Fatal("mongodump and mongorestore are required; put MongoDB database tools on PATH or in .local/bin")
	}
	return mongoTools{dump: dump, restore: restore}
}

func writeMongoWrapper(t *testing.T, path, real, logPath string) {
	t.Helper()
	quote := func(value string) string {
		return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
	}
	body := "#!/bin/sh\n" +
		"printf '%s\\n' " + quote(path) + " \"$*\" >> " + quote(logPath) + "\n" +
		"sleep 1\n" +
		"exec " + quote(real) + " \"$@\"\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func mongoArgvMustHidePassword(t *testing.T, logPath, password string) {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if text == "" {
		t.Fatal("the mongo tool wrapper recorded no command")
	}
	if strings.Contains(text, password) {
		t.Fatalf("the mongo password reached argv:\n%s", text)
	}
	if strings.Contains(text, "--uri=") {
		t.Fatalf("a mongo tool was called with --uri:\n%s", text)
	}
	if !strings.Contains(text, "--config=") {
		t.Fatalf("the mongo tools did not receive a config file:\n%s", text)
	}
}

func runMongoCompose(project string, port int, args ...string) (string, error) {
	cmd := exec.Command("docker", append([]string{
		"compose", "-f", "docker-compose.mongo.yml", "-p", project,
	}, args...)...)
	cmd.Env = append(os.Environ(), fmt.Sprintf("DMSX_E2E_MONGO_PORT=%d", port))
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	return output.String(), err
}

func mongoFreePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

type runningMongoServer struct {
	cmd  *exec.Cmd
	once sync.Once
}

func startMongoDMSServer(t *testing.T, bin, dir string, env []string) *runningMongoServer {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	server := &runningMongoServer{cmd: cmd}
	t.Cleanup(server.stop)
	return server
}

func (s *runningMongoServer) stop() {
	s.once.Do(func() {
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		_, _ = s.cmd.Process.Wait()
	})
}

func waitMongoHealthy(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		response, err := http.Get(url)
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("dmsx did not become healthy at %s", url)
}

type mongoTestClient struct {
	baseURL string
	cookie  string
	client  *http.Client
}

func newMongoTestClient(baseURL string) *mongoTestClient {
	return &mongoTestClient{baseURL: baseURL, client: &http.Client{Timeout: 60 * time.Second}}
}

func (c *mongoTestClient) signIn(t *testing.T, password string) {
	t.Helper()
	c.postJSON(t, "/api/setup", map[string]any{"password": password})
	c.signInExisting(t, password)
}

func (c *mongoTestClient) signInExisting(t *testing.T, password string) {
	t.Helper()
	c.postJSON(t, "/api/session", map[string]any{"password": password})
	if c.cookie == "" {
		t.Fatal("session cookie missing")
	}
}

func (c *mongoTestClient) postJSON(t *testing.T, path string, body any) map[string]any {
	t.Helper()
	code, payload := c.postStatusBody(t, path, body)
	if code >= 300 {
		t.Fatalf("POST %s %d %s", path, code, payload)
	}
	var out map[string]any
	if err := json.Unmarshal(payload, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (c *mongoTestClient) postOK(t *testing.T, path string, body any) {
	t.Helper()
	code, payload := c.postStatusBody(t, path, body)
	if code >= 300 {
		t.Fatalf("POST %s %d %s", path, code, payload)
	}
}

func (c *mongoTestClient) postStatusBody(t *testing.T, path string, body any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(payload)
	}
	request, err := http.NewRequest(http.MethodPost, c.baseURL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	if c.cookie != "" {
		request.AddCookie(&http.Cookie{Name: "dmsx_session", Value: c.cookie})
	}
	response, err := c.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	for _, cookie := range response.Cookies() {
		if cookie.Name == "dmsx_session" {
			c.cookie = cookie.Value
		}
	}
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, payload
}

func (c *mongoTestClient) get(t *testing.T, path string) []byte {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.cookie != "" {
		request.AddCookie(&http.Cookie{Name: "dmsx_session", Value: c.cookie})
	}
	response, err := c.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode >= 300 {
		t.Fatalf("GET %s %d %s", path, response.StatusCode, payload)
	}
	return payload
}

func (c *mongoTestClient) getArray(t *testing.T, path string) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := json.Unmarshal(c.get(t, path), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func waitMongoRunCheckingPS(t *testing.T, client *mongoTestClient, id, secret string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	seen := false
	for time.Now().Before(deadline) {
		checkMongoProcessList(t, secret)
		for _, line := range mongoProcessList(t) {
			if strings.Contains(line, "mongodump") || strings.Contains(line, "mongorestore") {
				seen = true
			}
		}
		for _, row := range client.getArray(t, "/api/backups/runs") {
			if row["id"] == id && row["status"] != "running" && row["status"] != "queued" {
				if !seen {
					t.Fatal("the process list never showed mongodump during the backup")
				}
				return row
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("mongo backup did not finish")
	return nil
}

func waitMongoRestore(t *testing.T, client *mongoTestClient, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		for _, row := range client.getArray(t, "/api/backups/restores") {
			if row["id"] == id && row["status"] != "running" {
				return row
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("mongo restore did not finish")
	return nil
}

func mongoProcessList(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("ps", "-ax", "-o", "args=").Output()
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	var lines []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func checkMongoProcessList(t *testing.T, secret string) {
	t.Helper()
	for _, line := range mongoProcessList(t) {
		if strings.Contains(line, secret) {
			t.Fatalf("a process argument exposes the mongo password: %s", line)
		}
	}
}

func assertMongoCounts(t *testing.T, project string, port int, source, target string) {
	t.Helper()
	sourceCounts := mongoCollectionCounts(t, project, port, source)
	targetCounts := mongoCollectionCounts(t, project, port, target)
	want := map[string]int{"customers": 2, "orders": 4, "profiles": 1}
	if !reflect.DeepEqual(sourceCounts, want) {
		t.Fatalf("source %s counts %v, want %v", source, sourceCounts, want)
	}
	if !reflect.DeepEqual(targetCounts, sourceCounts) {
		t.Fatalf("restored %s counts %v, source %s counts %v", target, targetCounts, source, sourceCounts)
	}
}

func mongoCollectionCounts(t *testing.T, project string, port int, database string) map[string]int {
	t.Helper()
	encoded, _ := json.Marshal(database)
	script := fmt.Sprintf(`const d = db.getSiblingDB(%s);
const out = {};
for (const name of d.getCollectionNames().sort()) {
  if (name.startsWith("system.")) continue;
  out[name] = Number(d.getCollection(name).countDocuments({}));
}
print("DMSXMONGOCOUNTS" + JSON.stringify(out));`, encoded)
	cmd := exec.Command("docker", "compose", "-f", "docker-compose.mongo.yml", "-p", project,
		"exec", "-T", "mongo", "mongosh", "--quiet", "-u", "root", "-p", "dmsx-e2e",
		"--authenticationDatabase", "admin", "--eval", script)
	cmd.Env = append(os.Environ(), fmt.Sprintf("DMSX_E2E_MONGO_PORT=%d", port))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("mongosh counts: %v\n%s", err, out)
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "DMSXMONGOCOUNTS") {
			continue
		}
		var counts map[string]int
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "DMSXMONGOCOUNTS")), &counts); err != nil {
			t.Fatalf("read counts %s: %v", line, err)
		}
		return counts
	}
	t.Fatalf("mongosh returned no counts:\n%s", out)
	return nil
}
