package onlineddl

import (
	"strings"
	"testing"
)

func ddlRequest() Request {
	return Request{
		Host: "db.example", Port: 3306, User: "root", Password: "ddl-secret-pass",
		Database: "shop", Statement: "ALTER TABLE orders ADD COLUMN a int", ChunkSize: 1000,
	}
}

// The cut-over must happen only when the operator asked for it. gh-ost reads
// --execute as that request, and pt-online-schema-change reads --execute
// against --dry-run.
func TestCutOverOnlyOnRequest(t *testing.T) {
	req := ddlRequest()

	dry := ghOstArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf", controlSocketName, controlPanicName, "")
	if hasArg(dry, "--execute") {
		t.Fatalf("a dry run asked gh-ost for the cut-over: %v", dry)
	}
	req.Execute = true
	cutover := ghOstArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf", controlSocketName, controlPanicName, "")
	if !hasArg(cutover, "--execute") {
		t.Fatalf("the cut-over was not asked for: %v", cutover)
	}

	dry = ptArgs(ddlRequest(), "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf")
	if !hasArg(dry, "--dry-run") || hasArg(dry, "--execute") {
		t.Fatalf("a dry run did not ask for a dry run: %v", dry)
	}
	cutover = ptArgs(ddlRequest2(), "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf")
	if !hasArg(cutover, "--execute") || hasArg(cutover, "--dry-run") {
		t.Fatalf("the cut-over was not asked for: %v", cutover)
	}
}

func ddlRequest2() Request {
	req := ddlRequest()
	req.Execute = true
	return req
}

// The password belongs in the defaults file and not in the process
// arguments, where anyone can read it.
func TestToolArgumentsHoldNoPassword(t *testing.T) {
	req := ddlRequest()
	req.Execute = true
	for _, args := range [][]string{
		ghOstArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf", controlSocketName, controlPanicName, ""),
		ptArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf"),
	} {
		for _, arg := range args {
			if strings.Contains(arg, req.Password) {
				t.Fatalf("the password reached the arguments: %v", args)
			}
		}
	}
}

// The port check is dropped only when the caller asked for it, and only for
// gh-ost, which is the tool that has the check.
func TestPortValidationIsSkippedOnRequestOnly(t *testing.T) {
	req := ddlRequest()
	if hasArg(ghOstArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf", controlSocketName, controlPanicName, ""), "--skip-port-validation") {
		t.Fatal("the port check was dropped without a request")
	}
	req.SkipPortValidation = true
	if !hasArg(ghOstArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf", controlSocketName, controlPanicName, ""), "--skip-port-validation") {
		t.Fatal("the port check was not dropped on request")
	}
	req.SkipPortValidation = true
	if hasArg(ptArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf"), "--skip-port-validation") {
		t.Fatal("pt-online-schema-change was given a flag it does not know")
	}
}

func TestToolArgumentsNameTheStatementAndTheServer(t *testing.T) {
	req := ddlRequest()
	gh := strings.Join(ghOstArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf", controlSocketName, controlPanicName, ""), " ")
	for _, want := range []string{"--database=shop", "--table=orders", "--alter=ADD COLUMN a int", "--conf=/tmp/client.cnf", "--chunk-size=1000"} {
		if !strings.Contains(gh, want) {
			t.Fatalf("missing %s in %s", want, gh)
		}
	}
	pt := strings.Join(ptArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf"), " ")
	for _, want := range []string{"--alter ADD COLUMN a int", "--defaults-file=/tmp/client.cnf", "h=db.example,P=3306,D=shop,t=orders", "--chunk-size 1000"} {
		if !strings.Contains(pt, want) {
			t.Fatalf("missing %s in %s", want, pt)
		}
	}
}

func hasArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

// The rollback material is what makes a swap reversible, so no dmsx run may
// drop the old table, and a leftover is refused instead of deleted.
func TestNoRunDropsTheOldTable(t *testing.T) {
	req := ddlRequest()
	req.Execute = true
	args := ghOstArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf", controlSocketName, controlPanicName, controlPostponeName)
	for _, banned := range []string{"--initially-drop-old-table", "--initially-drop-ghost-table", "--ok-to-drop-table"} {
		if hasArg(args, banned) {
			t.Fatalf("%s removes the material a rollback needs: %v", banned, args)
		}
	}
	pt := ptArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf")
	if !hasArg(pt, "--no-drop-old-table") {
		t.Fatalf("pt-online-schema-change would drop the old table: %v", pt)
	}
}

// The cut-over waits for a person: the flag file is passed and the socket the
// release goes to is named.
func TestCutOverIsHeldBack(t *testing.T) {
	req := ddlRequest()
	req.Execute = true
	req.Postpone = true
	args := ghOstArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf", controlSocketName, controlPanicName, controlPostponeName)
	if !hasArg(args, "--postpone-cut-over-flag-file="+controlPostponeName) {
		t.Fatalf("the cut-over was not postponed: %v", args)
	}
	if !hasArg(args, "--serve-socket-file="+controlSocketName) {
		t.Fatalf("the release has no socket to go to: %v", args)
	}
}

// Two migrations must never share one binlog connection id.
func TestReplicaServerIDIsUniquePerRun(t *testing.T) {
	first := ReplicaServerID("6f1e0d7a-1111-4222-8333-944455556666")
	second := ReplicaServerID("6f1e0d7a-1111-4222-8333-944455556667")
	if first == second {
		t.Fatalf("two runs derived the same server id: %d", first)
	}
	for _, id := range []uint32{first, second} {
		if id <= 99999 {
			t.Fatalf("server id %d is inside the range gh-ost and real replicas use", id)
		}
	}
	req := ddlRequest()
	req.ReplicaServerID = 1000000123
	if !hasArg(ghOstArgs(req, "shop", "orders", "ADD COLUMN a int", "/tmp/client.cnf", controlSocketName, controlPanicName, ""), "--replica-server-id=1000000123") {
		t.Fatal("the derived server id did not reach the tool")
	}
}

// A change that must rebuild the table is not sent as INSTANT: the row version
// count decides, and INPLACE is the answer once the table nears the ceiling.
func TestAlgorithmFollowsRowVersions(t *testing.T) {
	if got := chooseAlgorithm(0, RowVersionLimit); got != "INSTANT" {
		t.Fatalf("a table with no row versions was not offered INSTANT: %s", got)
	}
	if got := chooseAlgorithm(RowVersionLimit, RowVersionLimit); got != "INPLACE" {
		t.Fatalf("a table at the row version limit was still offered INSTANT: %s", got)
	}
	if got := chooseAlgorithm(3, 0); got != "INSTANT" {
		t.Fatalf("the default limit did not apply: %s", got)
	}
}

// The fast path names the algorithm and the lock level, and a statement that
// already chooses one is left alone.
func TestFastPathStatement(t *testing.T) {
	setup, sql := fastPathSQL("shop", "orders", "ADD COLUMN a int", "INSTANT", 10)
	if setup != "SET SESSION lock_wait_timeout = 10" {
		t.Fatalf("the session setting is %q", setup)
	}
	if strings.Contains(sql, ";") {
		t.Fatalf("the ALTER carries a second statement, which the driver refuses: %q", sql)
	}
	for _, want := range []string{"ALTER TABLE `shop`.`orders` ADD COLUMN a int", "ALGORITHM=INSTANT"} {
		if !strings.Contains(sql, want) {
			t.Fatalf("%q is missing from %q", want, sql)
		}
	}
	// MySQL 8.4 refuses INSTANT together with a lock level.
	if strings.Contains(sql, "LOCK=") {
		t.Fatalf("an INSTANT change was sent with a lock level, which the server rejects: %q", sql)
	}
	_, inplace := fastPathSQL("shop", "orders", "MODIFY COLUMN a bigint NOT NULL", "INPLACE", 5)
	if !strings.Contains(inplace, "ALGORITHM=INPLACE, LOCK=NONE") {
		t.Fatalf("an INPLACE change did not ask for the least locking level: %q", inplace)
	}
	for _, body := range []string{"ADD COLUMN a int, ALGORITHM=INPLACE", "ADD COLUMN a int LOCK=SHARED", "DROP INDEX i, ALGORITHM=COPY"} {
		if !namesAlgorithm(body) {
			t.Fatalf("%q chooses its own algorithm and was not detected", body)
		}
	}
	if namesAlgorithm("ADD COLUMN lock_count int") {
		t.Fatal("a column name was mistaken for a lock clause")
	}
}

// The residue check names exactly the tables each tool leaves behind.
func TestLeftovers(t *testing.T) {
	got := Leftovers("orders")
	want := []string{"_orders_gho", "_orders_del", "_orders_ghc"}
	if len(got) != len(want) {
		t.Fatalf("leftovers %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("leftovers %v, want %v", got, want)
		}
	}
}

// A line that says the swap is being held back is what starts the gate; a
// progress line is not.
func TestAwaitDetection(t *testing.T) {
	if !awaitingCutOver("Copy: 120000/120000 100.0%; Applied: 0; State: postponing cut-over; ETA: due") {
		t.Fatal("the postponing state was not recognised")
	}
	if !awaitingCutOver("2024-01-01 INFO Waiting for cut-over, or postpone flag file removal (file: /tmp/x)") {
		t.Fatal("the waiting message was not recognised")
	}
	if awaitingCutOver("Copy: 12/120 10.0%; State: migrating") {
		t.Fatal("a copy line was mistaken for the gate")
	}
}

// gh-ost binds a unix socket, and a socket path longer than the kernel allows
// cannot be bound at all. The tool therefore gets a bare name from its own
// directory, and this process dials the absolute path only when it fits.
func TestControlSocketStaysWithinThePathLimit(t *testing.T) {
	short := "/var/lib/dmsx/.staging/ghost-123456"
	if got := controlSocket(short); got != short+"/"+controlSocketName {
		t.Fatalf("a short scratch root returned %q", got)
	}
	deep := "/var/lib/dmsx/.staging/scratch-root-000000000000000000000000000000000000000000000000/TestSometime1234567890/001/.staging/ghost-123456"
	if got := controlSocket(deep); got != "" {
		t.Fatalf("a socket under a %d byte path was returned: %q", len(deep), got)
	}
	args := ghOstArgs(ddlRequest(), "shop", "orders", "ADD COLUMN a int", "/var/lib/dmsx/.staging/ddl-1/client.cnf", controlSocketName, controlPanicName, controlPostponeName)
	for _, arg := range args {
		for _, flag := range []string{"--serve-socket-file=", "--panic-flag-file=", "--postpone-cut-over-flag-file="} {
			if value, ok := strings.CutPrefix(arg, flag); ok && strings.Contains(value, "/") {
				t.Fatalf("%s names a directory, so the tool would join it to its working directory: %s", flag, arg)
			}
		}
	}
}
