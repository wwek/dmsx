package onlineddl

import (
	"context"
	"fmt"
	"strings"
	"time"

	"dmsx/internal/engine"
)

// RowVersionLimit is close to MySQL's ceiling of 64 INSTANT row versions per
// table. Past it, ADD and DROP COLUMN have to rebuild the table, so dmsx stops
// asking for INSTANT before the server refuses.
const RowVersionLimit = 60

// FastPath is one attempt to change a table with an explicit algorithm instead
// of copying it through an online tool.
type FastPath struct {
	Algorithm string `json:"algorithm"`
	Applied   bool   `json:"applied"`
	// RowVersions is what the table carried before the attempt.
	RowVersions int64  `json:"rowVersions"`
	Reason      string `json:"reason,omitempty"`
	Elapsed     string `json:"elapsed,omitempty"`
}

// FastPathOptions are the two numbers the attempt needs.
type FastPathOptions struct {
	// LockWaitSeconds bounds how long the ALTER waits for a metadata lock, so a
	// long-running query cannot turn this into a silent stall.
	LockWaitSeconds int
	// RowVersionLimit overrides RowVersionLimit when the operator wants the
	// attempt anyway. Zero keeps the default.
	RowVersionLimit int64
}

// TryFastPath changes the table with ALGORITHM=INSTANT when the statement can
// take one, and with ALGORITHM=INPLACE when the table is near its row version
// ceiling. Every failure is reported back with the server's reason, and the
// caller then falls back to the online tool.
func TryFastPath(ctx context.Context, src engine.Source, database, table, body string, opts FastPathOptions) FastPath {
	attempt := FastPath{}
	if namesAlgorithm(body) {
		attempt.Reason = "the statement names its own algorithm or lock; dmsx leaves the choice to the server"
		return attempt
	}
	if opts.LockWaitSeconds <= 0 {
		opts.LockWaitSeconds = 10
	}
	if opts.RowVersionLimit <= 0 {
		opts.RowVersionLimit = RowVersionLimit
	}
	versions, versionErr := engine.TableRowVersions(ctx, src, database, table)
	if versionErr != nil {
		attempt.Reason = "the row version count could not be read: " + versionErr.Error()
		// A reading failure does not make the attempt unsafe: MySQL refuses an
		// INSTANT change it cannot make, and the fallback handles that.
	} else {
		attempt.RowVersions = versions
	}
	algorithm := chooseAlgorithm(versions, opts.RowVersionLimit)
	if algorithm == "INPLACE" && versionErr == nil {
		attempt.Reason = fmt.Sprintf("the table already carries %d INSTANT row versions of %d; the ALTER is sent as INPLACE instead", versions, int64(64))
	}
	started := time.Now()
	setup, statement := fastPathSQL(database, table, body, algorithm, opts.LockWaitSeconds)
	output, err := engine.ExecMySQLSession(ctx, src, setup, statement)
	attempt.Elapsed = time.Since(started).Round(time.Millisecond).String()
	attempt.Algorithm = algorithm
	if err != nil {
		attempt.Reason = strings.TrimSpace(err.Error() + " " + strings.TrimSpace(output))
		return attempt
	}
	attempt.Applied = true
	return attempt
}

// chooseAlgorithm picks the strongest algorithm that can still work: INSTANT
// while the table has room for another row version, INPLACE once it is close to
// MySQL's ceiling of 64.
func chooseAlgorithm(versions, limit int64) string {
	if limit <= 0 {
		limit = RowVersionLimit
	}
	if versions >= limit {
		return "INPLACE"
	}
	return "INSTANT"
}

// fastPathSQL is the two statements the fast path sends, in that order: the
// session setting and the ALTER that needs it. The lock wait bounds how long
// the ALTER may queue behind another session's metadata lock.
//
// LOCK=NONE is added for INPLACE only. MySQL 8.4 rejects an INSTANT change that
// also names a lock level ("Incorrect usage of ALGORITHM=INSTANT and
// LOCK=NONE/SHARED/EXCLUSIVE"): an INSTANT change is a data-dictionary edit and
// never takes one, so asking for it explicitly is an error rather than a wish.
func fastPathSQL(database, table, body, algorithm string, lockWaitSeconds int) (string, string) {
	body = strings.TrimRight(strings.TrimSpace(body), ",")
	statement := fmt.Sprintf("ALTER TABLE %s.%s %s, ALGORITHM=%s", quoteIdent(database), quoteIdent(table), body, algorithm)
	if algorithm != "INSTANT" {
		statement += ", LOCK=NONE"
	}
	return fmt.Sprintf("SET SESSION lock_wait_timeout = %d", lockWaitSeconds), statement
}

// namesAlgorithm reports whether the statement already chooses an algorithm or
// a locking level. dmsx then does not append its own.
func namesAlgorithm(body string) bool {
	upper := strings.ToUpper(body)
	return strings.Contains(upper, "ALGORITHM") || strings.Contains(upper, "LOCK=") || strings.Contains(upper, " LOCK ")
}

// quoteIdent back-quotes an identifier that ParseAlter already limited to
// letters, digits and underscores.
func quoteIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// ReplicaServerID derives the identifier one run's binlog connection uses.
// gh-ost needs a different number per running migration; the run id makes it
// stable for a retry of the same record and different between records.
func ReplicaServerID(runID string) uint32 {
	var sum uint64
	for _, r := range runID {
		sum = sum*131 + uint64(r)
	}
	// Below 1000000000 are ids a real replica may use; the added offset keeps
	// dmsx out of that range and above gh-ost's default of 99999.
	return uint32(1_000_000_000 + sum%1_000_000_000)
}
