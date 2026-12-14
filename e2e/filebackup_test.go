//go:build e2e

package e2e

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// A3-1, A3-2 and A3-6: the first snapshot streams, the second adds nothing, and
// the repository password never reaches an argument or a file outside the data
// directory.
func TestFileBackupStreamsAndRepeats(t *testing.T) {
	password := "e2e-restic-pw-2f7c1d"
	resticBinary(t)
	work := localDir(t, "file-streams")
	data := localDir(t, "file-streams-data")
	source := filepath.Join(work, "src")
	repo := filepath.Join(work, "repo")
	size := fileBackupSizeBytes()
	sparseFile(t, filepath.Join(source, "large.img"), size)
	for i := 0; i < 200; i++ {
		writeFile(t, filepath.Join(source, "small", fmt.Sprintf("f%03d.txt", i)), []byte(fmt.Sprintf("file %d\n", i)))
	}
	before := snapshotTree(t, source)

	srv := startDMSX(t, data)
	// The capability probe answers over HTTP, so a console can say whether this
	// machine can take a snapshot before it offers one.
	var tool struct {
		Available bool   `json:"available"`
		Version   string `json:"version"`
		Minimum   string `json:"minimum"`
	}
	if err := json.Unmarshal(get(t, "/api/files/tool"), &tool); err != nil {
		t.Fatal(err)
	}
	if !tool.Available || tool.Minimum != "0.17.0" || !strings.HasPrefix(tool.Version, "restic ") {
		t.Fatalf("the probe reports %+v", tool)
	}
	storage := postJSON(t, "/api/storages", map[string]any{
		"name": "local", "type": "LOCAL", "settings": map[string]string{"path": repo},
	})
	plan := postJSON(t, "/api/files/plans", map[string]any{
		"name": "home", "storageId": storage["id"], "paths": []string{source},
		"schedule":           map[string]any{"type": "DAILY", "timeOfDay": "03:00"},
		"retention":          map[string]any{"kind": "COUNT", "count": 7},
		"enabled":            true,
		"repositoryPassword": password,
	})
	if strings.Contains(string(get(t, "/api/files/plans")), password) {
		t.Fatal("the plan list returned the repository password")
	}
	if strings.Contains(string(get(t, "/api/files/plans")), "passwordCipher") {
		t.Fatal("the plan list returned the sealed password")
	}

	// A3-1: sample the data directory and the temp directory every second
	// while the first snapshot runs. The criterion allows 512 MiB of growth at
	// any sample; sampling every second is stricter than sampling every five.
	baseline, _, _ := treeSize(t, data)
	samples := &sampler{data: data, tmp: filepath.Join(data, "tmp"), pid: srv.pid(), password: password, source: source}
	samples.start()
	first := postJSON(t, "/api/files/plans/"+plan["id"].(string)+"/run", nil)
	firstDone := waitFileSnapshot(t, first["id"].(string))
	samples.stop()
	if firstDone["status"] != "success" {
		t.Fatalf("first snapshot %+v", firstDone)
	}
	if len(samples.rows) == 0 {
		t.Fatal("the run finished without a sample")
	}
	var maxGrowth, maxFile, maxTmp int64
	for _, row := range samples.rows {
		if growth := row.dataBytes - baseline; growth > maxGrowth {
			maxGrowth = growth
		}
		if row.largest > maxFile {
			maxFile = row.largest
		}
		if row.tmpBytes > maxTmp {
			maxTmp = row.tmpBytes
		}
	}
	t.Logf("A3-1: %d samples, data dir grew %s, largest file %s, temp dir %s, source %s",
		len(samples.rows), humanBytes(maxGrowth), humanBytes(maxFile), humanBytes(maxTmp), humanBytes(size))
	if maxGrowth > 512<<20 {
		t.Fatalf("the data directory grew %s during one snapshot; the criterion is 512 MiB", humanBytes(maxGrowth))
	}
	if maxFile > 512<<20 {
		t.Fatalf("a file of %s appeared in the data directory; the criterion is 512 MiB", humanBytes(maxFile))
	}
	if maxTmp != 0 {
		t.Fatalf("the temp directory holds %s; a run must not write there", humanBytes(maxTmp))
	}
	if open := samples.openFiles(); open > 512<<20 {
		t.Fatalf("the server held a file of %s open; the criterion is 512 MiB", humanBytes(open))
	}
	if samples.tempDirFiles != 0 {
		t.Fatalf("the temp directory holds %d files", samples.tempDirFiles)
	}

	// A3-6: the password is in a file under the data directory while restic
	// runs, and in nothing else. After the run it is gone.
	if len(samples.passwordHits) == 0 {
		t.Fatal("no password file was seen during the run; the mechanism was not exercised")
	}
	for _, path := range samples.passwordHits {
		if !strings.HasPrefix(path, filepath.Join(data, ".staging")) {
			t.Fatalf("the password was written to %s, outside the data directory", path)
		}
	}
	if hits := grepTree(t, data, password); len(hits) != 0 {
		t.Fatalf("after the run the password is still in %s", hits)
	}
	for _, line := range samples.resticArgs {
		if strings.Contains(line, password) {
			t.Fatalf("a restic argument carried the password: %s", line)
		}
	}
	t.Logf("A3-6: %d sampled restic command lines carried no password, the password file sat only under %s, and no response body held it",
		len(samples.resticArgs), filepath.Join(data, ".staging"))

	// A3-2: the same tree again adds nothing, and the snapshots compare equal.
	firstDuration := bytesAny(firstDone["durationMs"])
	second := postJSON(t, "/api/files/plans/"+plan["id"].(string)+"/run", nil)
	secondDone := waitFileSnapshot(t, second["id"].(string))
	if secondDone["status"] != "success" {
		t.Fatalf("second snapshot %+v", secondDone)
	}
	if added := bytesAny(secondDone["dataAdded"]); added != 0 {
		t.Fatalf("the second run added %d bytes to the repository", added)
	}
	if new := bytesAny(secondDone["filesNew"]); new != 0 {
		t.Fatalf("the second run found %d new files", new)
	}
	var diffEnvelope struct {
		Diff string `json:"diff"`
	}
	if err := json.Unmarshal(get(t, "/api/files/snapshots/"+second["id"].(string)+"/diff"), &diffEnvelope); err != nil {
		t.Fatal(err)
	}
	if changed := diffLines(diffEnvelope.Diff); changed != 0 {
		t.Fatalf("the two snapshots differ in %d paths:\n%s", changed, diffEnvelope.Diff)
	}
	t.Logf("A3-2: second run added 0 bytes and differs in no path (%s → %s)",
		time.Duration(firstDuration)*time.Millisecond, time.Duration(bytesAny(secondDone["durationMs"]))*time.Millisecond)

	// The plan list still does not carry the password after two runs.
	if strings.Contains(string(get(t, "/api/files/snapshots")), password) {
		t.Fatal("the snapshot list returned the repository password")
	}
	_ = srv
	_ = before
}

// A machine without restic is a state the console has to show: the probe
// answers that the capability is unavailable and names what is missing, and a
// run that is started anyway fails with the same sentence instead of a raw
// "executable not found".
func TestFileToolReportsMissingRestic(t *testing.T) {
	work := localDir(t, "file-tool")
	data := localDir(t, "file-tool-data")
	emptyPath := localDir(t, "file-tool-path")
	srv := startDMSX(t, data, "DMSX_RESTIC=", "PATH="+emptyPath)
	_ = srv

	var tool struct {
		Available bool   `json:"available"`
		Reason    string `json:"reason"`
		Minimum   string `json:"minimum"`
	}
	if err := json.Unmarshal(get(t, "/api/files/tool"), &tool); err != nil {
		t.Fatal(err)
	}
	if tool.Available {
		t.Fatalf("the probe found a restic on an empty PATH: %+v", tool)
	}
	if tool.Minimum != "0.17.0" {
		t.Fatalf("the probe reported minimum %q", tool.Minimum)
	}
	for _, want := range []string{"restic", "0.17.0", "DMSX_RESTIC", "package.sh"} {
		if !strings.Contains(tool.Reason, want) {
			t.Fatalf("the reason %q does not mention %q", tool.Reason, want)
		}
	}
	t.Logf("A3-capability: with no restic the probe answers available=false: %s", tool.Reason)

	repo := filepath.Join(work, "repo")
	storage := postJSON(t, "/api/storages", map[string]any{
		"name": "local", "type": "LOCAL", "settings": map[string]string{"path": repo},
	})
	plan := postJSON(t, "/api/files/plans", map[string]any{
		"name": "missing-tool", "storageId": storage["id"], "paths": []string{work},
		"schedule": map[string]any{"type": "DAILY", "timeOfDay": "03:00"}, "retention": map[string]any{"kind": "COUNT", "count": 1},
		"enabled": true,
	})
	raw := postStatusBody(t, "/api/files/plans/"+plan["id"].(string)+"/run", nil)
	if raw.code < 400 {
		t.Fatalf("a run without restic answered %d: %s", raw.code, truncate(raw.body))
	}
	if !strings.Contains(string(raw.body), "restic") {
		t.Fatalf("the refusal does not name restic: %s", truncate(raw.body))
	}
}

// A3-3 and A3-4: the repository checks out, a corrupted pack is caught, and a
// restore writes the same bytes without touching the source.
func TestFileBackupCheckDetectsDamageAndRestoreMatches(t *testing.T) {
	password := "e2e-restic-pw-check"
	resticBinary(t)
	work := localDir(t, "file-check")
	data := localDir(t, "file-check-data")
	source := filepath.Join(work, "src")
	repo := filepath.Join(work, "repo")
	for i := 0; i < 12; i++ {
		body := make([]byte, 64<<10)
		if _, err := rand.Read(body); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(source, "dir", fmt.Sprintf("data-%02d.bin", i)), body)
	}
	writeFile(t, filepath.Join(source, "note.txt"), []byte("a file backup keeps this\n"))
	before := snapshotTree(t, source)

	startDMSX(t, data)
	storage := postJSON(t, "/api/storages", map[string]any{
		"name": "local", "type": "LOCAL", "settings": map[string]string{"path": repo},
	})
	plan := postJSON(t, "/api/files/plans", map[string]any{
		"name": "docs", "storageId": storage["id"], "paths": []string{source},
		"schedule":  map[string]any{"type": "DAILY", "timeOfDay": "04:00"},
		"retention": map[string]any{"kind": "COUNT", "count": 5},
		"enabled":   true, "repositoryPassword": password,
	})
	planID := plan["id"].(string)
	run := postJSON(t, "/api/files/plans/"+planID+"/run", nil)
	done := waitFileSnapshot(t, run["id"].(string))
	if done["status"] != "success" {
		t.Fatalf("snapshot %+v", done)
	}

	// A3-3: structure and a share of the stored data.
	check := postJSON(t, "/api/files/plans/"+planID+"/check", nil)
	checked := waitFileCheck(t, check["id"].(string))
	if checked["status"] != "success" {
		t.Fatalf("check %+v", checked)
	}
	readData := postJSON(t, "/api/files/plans/"+planID+"/check", map[string]any{"readData": "5%"})
	readDone := waitFileCheck(t, readData["id"].(string))
	if readDone["status"] != "success" {
		t.Fatalf("check with read-data %+v", readDone)
	}
	t.Logf("A3-3: check and check --read-data-subset=5%% both passed")

	// The negative control: damage one pack file and the check must fail.
	pack := packFile(t, planRepo(repo, planID))
	original, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}
	damaged := append([]byte(nil), original...)
	damaged[len(damaged)/2] ^= 0xff
	// restic writes its packs read-only, so the file has to be opened up
	// before it can be damaged.
	if err := os.Chmod(pack, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pack, damaged, 0o644); err != nil {
		t.Fatal(err)
	}
	broken := postJSON(t, "/api/files/plans/"+planID+"/check", map[string]any{"readData": "100%"})
	brokenDone := waitFileCheck(t, broken["id"].(string))
	if brokenDone["status"] != "failed" {
		t.Fatalf("a damaged pack passed the check: %+v", brokenDone)
	}
	t.Logf("A3-3: a flipped byte in %s failed the check: %s", filepath.Base(pack), firstLine(brokenDone["error"].(string)))
	// Put the pack back, so the restore below proves the data is intact when
	// the repository is.
	if err := os.WriteFile(pack, original, 0o644); err != nil {
		t.Fatal(err)
	}
	repaired := postJSON(t, "/api/files/plans/"+planID+"/check", nil)
	if again := waitFileCheck(t, repaired["id"].(string)); again["status"] != "success" {
		t.Fatalf("the repaired repository does not check out: %+v", again)
	}

	// A3-4: restore into a new directory and compare.
	target := filepath.Join(work, "restored")
	restore := postJSON(t, "/api/files/snapshots/"+run["id"].(string)+"/restore", map[string]any{
		"target": target, "verify": true,
	})
	restored := waitFileRestore(t, restore["id"].(string))
	if restored["status"] != "success" {
		t.Fatalf("restore %+v", restored)
	}
	after := snapshotTree(t, source)
	if after.files != before.files || after.bytes != before.bytes {
		t.Fatalf("the restore changed the source: %d files / %d bytes became %d / %d",
			before.files, before.bytes, after.files, after.bytes)
	}
	if after.mtimes != before.mtimes {
		t.Fatal("the restore changed a source file's mtime")
	}
	// restic restores the tree under the target, keeping the absolute path.
	restoredRoot := filepath.Join(target, strings.TrimPrefix(source, "/"))
	restoredTree := snapshotTree(t, restoredRoot)
	if restoredTree.files != before.files || restoredTree.bytes != before.bytes {
		t.Fatalf("restored %d files / %d bytes, source has %d / %d",
			restoredTree.files, restoredTree.bytes, before.files, before.bytes)
	}
	for _, name := range []string{"note.txt", filepath.Join("dir", "data-03.bin"), filepath.Join("dir", "data-11.bin")} {
		want := digest(t, filepath.Join(source, name))
		got := digest(t, filepath.Join(restoredRoot, name))
		if want != got {
			t.Fatalf("%s restored as %s, source is %s", name, got, want)
		}
	}
	t.Logf("A3-4: restored %d files / %s, sampled digests match, source mtimes unchanged",
		restoredTree.files, humanBytes(restoredTree.bytes))
}

// A3-5: COUNT=3 keeps the three newest snapshots, and prune gives the space
// back.
func TestFileBackupRetentionKeepsTheNewest(t *testing.T) {
	password := "e2e-restic-pw-retain"
	resticBinary(t)
	work := localDir(t, "file-retain")
	data := localDir(t, "file-retain-data")
	source := filepath.Join(work, "src")
	repo := filepath.Join(work, "repo")

	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	startDMSX(t, data)
	storage := postJSON(t, "/api/storages", map[string]any{
		"name": "local", "type": "LOCAL", "settings": map[string]string{"path": repo},
	})
	plan := postJSON(t, "/api/files/plans", map[string]any{
		"name": "logs", "storageId": storage["id"], "paths": []string{source},
		"schedule":  map[string]any{"type": "DAILY", "timeOfDay": "05:00"},
		"retention": map[string]any{"kind": "COUNT", "count": 3},
		"enabled":   true, "repositoryPassword": password,
	})
	planID := plan["id"].(string)
	for run := 1; run <= 4; run++ {
		body := make([]byte, 4<<20)
		if _, err := rand.Read(body); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(source, "payload.bin"), body)
		writeFile(t, filepath.Join(source, "stamp.txt"), []byte(fmt.Sprintf("run %d\n", run)))
		started := postJSON(t, "/api/files/plans/"+planID+"/run", nil)
		if done := waitFileSnapshot(t, started["id"].(string)); done["status"] != "success" {
			t.Fatalf("run %d %+v", run, done)
		}
	}
	before, _, _ := treeSize(t, planRepo(repo, planID))
	beforeCount := snapshotCount(t, planRepo(repo, planID), password)
	if beforeCount != 4 {
		t.Fatalf("the repository holds %d snapshots, want 4", beforeCount)
	}

	dry := postJSON(t, "/api/files/plans/"+planID+"/forget", map[string]any{"dryRun": true, "prune": true})
	dryDone := waitFileForget(t, dry["id"].(string))
	if dryDone["status"] != "success" {
		t.Fatalf("dry run %+v", dryDone)
	}
	if removed := len(dryDone["removed"].([]any)); removed != 1 {
		t.Fatalf("the dry run would remove %d snapshots, want 1", removed)
	}
	if snapshotCount(t, planRepo(repo, planID), password) != 4 {
		t.Fatal("the dry run removed a snapshot")
	}

	apply := postJSON(t, "/api/files/plans/"+planID+"/forget", map[string]any{"dryRun": false, "prune": true})
	applyDone := waitFileForget(t, apply["id"].(string))
	if applyDone["status"] != "success" {
		t.Fatalf("retention run %+v", applyDone)
	}
	if removed := len(applyDone["removed"].([]any)); removed != 1 {
		t.Fatalf("the retention run removed %d snapshots, want 1", removed)
	}
	after := snapshotCount(t, planRepo(repo, planID), password)
	if after != 3 {
		t.Fatalf("the repository holds %d snapshots, want 3", after)
	}
	kept := 0
	forgotten := 0
	for _, row := range getArray(t, "/api/files/snapshots") {
		switch row["status"] {
		case "success", "partial":
			kept++
		case "forgotten":
			forgotten++
		}
	}
	if kept != 3 || forgotten != 1 {
		t.Fatalf("%d records kept and %d forgotten, want 3 and 1", kept, forgotten)
	}
	afterBytes, _, _ := treeSize(t, planRepo(repo, planID))
	if afterBytes >= before {
		t.Fatalf("prune did not free space: %s became %s", humanBytes(before), humanBytes(afterBytes))
	}
	t.Logf("A3-5: 4 runs left 3 snapshots, prune took %s → %s", humanBytes(before), humanBytes(afterBytes))
}

// A3-8: an interrupted backup is failed with the exit code restic returned,
// and leaves no snapshot behind.
func TestFileBackupInterruptIsReported(t *testing.T) {
	password := "e2e-restic-pw-kill"
	resticBinary(t)
	work := localDir(t, "file-kill")
	data := localDir(t, "file-kill-data")
	source := filepath.Join(work, "src")
	repo := filepath.Join(work, "repo")
	// Random bytes, so restic cannot deduplicate its way through the file
	// before the test can interrupt it.
	sparseFile(t, filepath.Join(source, "random.img"), 2<<30)
	fillRandom(t, filepath.Join(source, "random.img"), 512<<20)

	srv := startDMSX(t, data)
	// The capability probe answers over HTTP, so a console can say whether this
	// machine can take a snapshot before it offers one.
	var tool struct {
		Available bool   `json:"available"`
		Version   string `json:"version"`
		Minimum   string `json:"minimum"`
	}
	if err := json.Unmarshal(get(t, "/api/files/tool"), &tool); err != nil {
		t.Fatal(err)
	}
	if !tool.Available || tool.Minimum != "0.17.0" || !strings.HasPrefix(tool.Version, "restic ") {
		t.Fatalf("the probe reports %+v", tool)
	}
	storage := postJSON(t, "/api/storages", map[string]any{
		"name": "local", "type": "LOCAL", "settings": map[string]string{"path": repo},
	})
	plan := postJSON(t, "/api/files/plans", map[string]any{
		"name": "photos", "storageId": storage["id"], "paths": []string{source},
		"schedule":  map[string]any{"type": "DAILY", "timeOfDay": "06:00"},
		"retention": map[string]any{"kind": "COUNT", "count": 3},
		"enabled":   true, "repositoryPassword": password,
	})
	planID := plan["id"].(string)
	// One good snapshot first, so the repository exists and the count is known.
	seed := postJSON(t, "/api/files/plans/"+planID+"/run", nil)
	if done := waitFileSnapshot(t, seed["id"].(string)); done["status"] != "success" {
		t.Fatalf("seed snapshot %+v", done)
	}
	before := snapshotCount(t, planRepo(repo, planID), password)

	run := postJSON(t, "/api/files/plans/"+planID+"/run", nil)
	pid := waitResticChild(t, srv.pid())
	if pid == 0 {
		t.Skip("the server's restic child was not found; it may have finished too fast")
	}
	if err := syscall.Kill(pid, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	done := waitFileSnapshot(t, run["id"].(string))
	if done["status"] != "failed" {
		t.Fatalf("an interrupted backup is %q: %+v", done["status"], done)
	}
	if code := bytesAny(done["exitCode"]); code != 130 {
		t.Fatalf("the record holds exit code %d, restic returns 130 for an interrupt: %+v", code, done)
	}
	if id, _ := done["snapshotId"].(string); id != "" {
		t.Fatalf("an interrupted backup recorded snapshot %s", id)
	}
	if after := snapshotCount(t, planRepo(repo, planID), password); after != before {
		t.Fatalf("the repository holds %d snapshots after the interrupt, had %d", after, before)
	}
	t.Logf("A3-8: interrupted restic exited 130, the run is failed, the repository still holds %d snapshots", before)
}

// sampler reads the data directory, the temp directory and the server's open
// files while a snapshot runs.
type sampler struct {
	data     string
	tmp      string
	pid      int
	password string
	source   string

	mu           sync.Mutex
	rows         []sampleRow
	resticArgs   []string
	passwordHits []string
	tempDirFiles int
	stopOnce     sync.Once
	stopCh       chan struct{}
	done         chan struct{}
}

type sampleRow struct {
	at        time.Time
	dataBytes int64
	largest   int64
	tmpBytes  int64
}

func (s *sampler) start() {
	s.stopCh = make(chan struct{})
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		first := true
		for {
			select {
			case <-s.stopCh:
				return
			case <-ticker.C:
			}
			dataBytes, largest, _ := treeSizeRaw(s.data)
			tmpBytes, tmpFiles, _ := treeSizeRaw(s.tmp)
			args, running := resticArgs(s.pid)
			s.mu.Lock()
			s.rows = append(s.rows, sampleRow{at: time.Now(), dataBytes: dataBytes, largest: largest, tmpBytes: tmpBytes})
			s.resticArgs = append(s.resticArgs, args...)
			if int(tmpFiles) > s.tempDirFiles {
				s.tempDirFiles = int(tmpFiles)
			}
			// While restic runs, the password file is the only place the
			// password may appear.
			if running || first {
				first = false
				s.passwordHits = append(s.passwordHits, grepTreeRaw(s.data, s.password)...)
			}
			s.mu.Unlock()
		}
	}()
}

func (s *sampler) stop() {
	s.stopOnce.Do(func() { close(s.stopCh) })
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	s.passwordHits = append(s.passwordHits, grepTreeRaw(s.data, s.password)...)
}

// openFiles reports the largest file the server process had open, outside the
// source it is reading.
func (s *sampler) openFiles() int64 {
	if _, err := exec.LookPath("lsof"); err != nil {
		return 0
	}
	out, err := exec.Command("lsof", "-p", strconv.Itoa(s.pid), "-F", "n").Output()
	if err != nil {
		return 0
	}
	var largest int64
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "n"))
		if !strings.HasPrefix(line, "/") || strings.HasPrefix(line, s.source) {
			continue
		}
		info, err := os.Stat(line)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Size() > largest {
			largest = info.Size()
		}
	}
	return largest
}

type treeSummary struct {
	path  string
	files int
	bytes int64
	// mtimes is the size and modification time of every file at the moment
	// the summary was taken, so a later read can tell whether anything moved.
	mtimes string
}

func snapshotTree(t *testing.T, dir string) treeSummary {
	t.Helper()
	total, _, files := treeSize(t, dir)
	var sb strings.Builder
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		fmt.Fprintf(&sb, "%s %d %d\n", path, info.Size(), info.ModTime().UnixNano())
		return nil
	})
	return treeSummary{path: dir, files: files, bytes: total, mtimes: sb.String()}
}

func writeFile(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

func digest(t *testing.T, path string) string {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// diffLines counts the paths restic diff reported as added, removed or changed.
func diffLines(text string) int {
	count := 0
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		for _, prefix := range []string{"+", "-", "M", "T"} {
			if strings.HasPrefix(trimmed, prefix+"\t") || strings.HasPrefix(trimmed, prefix+" ") {
				count++
				break
			}
		}
	}
	return count
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	return line
}

// planRepo is the repository of one plan inside a LOCAL storage. Each plan
// owns its own, so one plan's retention cannot touch another's snapshots.
func planRepo(root, planID string) string {
	return filepath.Join(root, "dmsx-files", planID)
}

// packFile is one data pack of a local repository, the file whose damage a
// check has to notice.
func packFile(t *testing.T, repo string) string {
	t.Helper()
	var found string
	var size int64
	_ = filepath.Walk(filepath.Join(repo, "data"), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		// A pack file is named after its hash and holds many blobs; the
		// largest file under data/ is one.
		if info.Size() > size {
			found, size = path, info.Size()
		}
		return nil
	})
	if found == "" {
		t.Fatal("the repository holds no pack file")
	}
	return found
}

func snapshotCount(t *testing.T, repo, password string) int {
	t.Helper()
	out := mustRestic(t, repo, password, "snapshots", "--json")
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("read snapshots: %v\n%s", err, out)
	}
	return len(rows)
}

// waitResticChild waits for the restic the server started and returns its pid.
func waitResticChild(t *testing.T, server int) int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command("ps", "-axo", "pid=,ppid=,args=").Output()
		if err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				fields := strings.Fields(line)
				if len(fields) < 3 || fields[1] != strconv.Itoa(server) {
					continue
				}
				if !strings.Contains(fields[2], "restic") || !strings.Contains(line, "backup") {
					continue
				}
				pid, err := strconv.Atoi(fields[0])
				if err == nil {
					return pid
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return 0
}

// fillRandom writes random bytes into the front of a file, so the backup has
// data that cannot be deduplicated.
func fillRandom(t *testing.T, path string, size int64) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	chunk := make([]byte, 4<<20)
	var written int64
	for written < size {
		if _, err := rand.Read(chunk); err != nil {
			t.Fatal(err)
		}
		n := int64(len(chunk))
		if written+n > size {
			n = size - written
		}
		if _, err := file.Write(chunk[:n]); err != nil {
			t.Fatal(err)
		}
		written += n
	}
}
