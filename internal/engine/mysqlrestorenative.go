package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// Restoring the dump dmsx writes. The stream is a SQL script, so a restore is
// the script read one statement at a time and run against the target. What
// makes it a restore rather than "pipe it into a client" is what happens
// around the statements: the target database is created, a statement is
// retried when the server aborts it, an object left by an earlier attempt is
// cleared, and the rows and digests the dump recorded are checked against what
// the target now holds.

// nativeRestore carries the state of one restore.
type nativeRestore struct {
	src      Source
	session  *mysqlSession
	header   nativeDatabaseHeader
	target   string
	prepared bool
	retries  int

	statements   int
	rows         int64
	expectations []nativeTableExpectation
	preamble     map[string]bool
	// lastDropped is the name the last DROP TABLE IF EXISTS cleared. A CREATE
	// that finds the name taken clears both a table and a view of it.
	lastDropped   string
	formatVersion int
	unknownFormat string
}

type nativeDatabaseHeader struct {
	Name      string `json:"name"`
	Charset   string `json:"charset"`
	Collation string `json:"collation"`
}

type nativeFormatHeader struct {
	Name    string `json:"name"`
	Version int    `json:"version"`
}

type nativeTableExpectation struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
	Rows    int64    `json:"rows"`
	Digest  string   `json:"digest"`
	Data    bool     `json:"data"`
}

func restoreMySQLNative(ctx context.Context, src Source, input io.Reader) (RestoreReport, error) {
	if src.Database == "" {
		return RestoreReport{}, fmt.Errorf("a restore needs a target database")
	}
	state := &nativeRestore{src: src, target: src.Database, retries: 3, preamble: map[string]bool{}}
	if err := state.open(ctx); err != nil {
		return RestoreReport{}, err
	}
	defer state.session.Close()

	reader := newScriptReader(input)
	reader.Directive = state.directive
	for {
		statement, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return RestoreReport{}, err
		}
		if err := state.prepare(ctx); err != nil {
			return RestoreReport{}, err
		}
		if err := state.exec(ctx, statement); err != nil {
			return RestoreReport{}, fmt.Errorf("line %d: %w", reader.Line(), err)
		}
	}
	if err := reader.Err(); err != nil {
		return RestoreReport{}, err
	}
	if state.statements == 0 {
		return RestoreReport{}, fmt.Errorf("the stream holds no statement")
	}
	if state.rows == 0 {
		state.rows = expectationsRows(state.expectations)
	}
	report := RestoreReport{Tables: len(state.expectations), Rows: state.rows, Digest: "unchecked"}
	if !src.Verify {
		report.Detail = "the rows were written but not read back"
		return report, nil
	}
	if len(state.expectations) == 0 {
		// A stream without per-table digests, such as a dump written by the
		// client tools, can only be counted.
		tables, err := countMySQLTables(ctx, src)
		if err != nil {
			return RestoreReport{}, err
		}
		report.Tables = tables
		report.Detail = "counted the tables; the stream carries no digest"
		return report, nil
	}
	rows, err := verifyMySQLNative(ctx, src, state.expectations)
	if err != nil {
		return RestoreReport{}, err
	}
	report.Rows = rows
	report.Digest = "ok"
	report.Detail = fmt.Sprintf("%d tables, %d rows, every digest matches", report.Tables, rows)
	return report, nil
}

func (r *nativeRestore) open(ctx context.Context) error {
	probe := r.src
	// The target database may not exist yet, so the session starts without
	// one; prepare switches to it after creating it.
	probe.Database = ""
	session, err := openMySQLSession(ctx, probe)
	if err != nil {
		return err
	}
	r.session = session
	// The settings the dump was written under are set before anything runs, so
	// a stream from another tool gets them as well.
	for _, statement := range nativePreamble() {
		if err := session.SetSession(ctx, statement); err != nil {
			session.Close()
			return err
		}
	}
	return nil
}

// directive reads the machine readable lines the dump wrote.
func (r *nativeRestore) directive(kind, body string) {
	switch kind {
	case "format":
		var header nativeFormatHeader
		if err := json.Unmarshal([]byte(body), &header); err == nil {
			// A newer layout may hold statements this restore would misread,
			// so prepare stops instead of guessing.
			r.formatVersion = header.Version
			r.unknownFormat = header.Name
		}
	case "database":
		var header nativeDatabaseHeader
		if err := json.Unmarshal([]byte(body), &header); err == nil {
			r.header = header
		}
	case "table":
		var expectation nativeTableExpectation
		if err := json.Unmarshal([]byte(body), &expectation); err == nil && expectation.Table != "" {
			r.expectations = append(r.expectations, expectation)
		}
	}
}

// prepare creates the target database and switches to it, once, before the
// first statement that needs one.
func (r *nativeRestore) prepare(ctx context.Context) error {
	if r.formatVersion > nativeScriptVersion {
		return fmt.Errorf("the stream is %s version %d; this dmsx writes and reads version %d",
			r.unknownFormat, r.formatVersion, nativeScriptVersion)
	}
	if r.prepared {
		return nil
	}
	statement := "CREATE DATABASE IF NOT EXISTS " + quoteMySQLIdent(r.target)
	if name := charsetName(r.header.Charset); r.header.Charset != "" && name == r.header.Charset {
		statement += " CHARACTER SET " + name
		if collation := charsetName(r.header.Collation); r.header.Collation != "" && collation == r.header.Collation {
			statement += " COLLATE " + collation
		}
	}
	if err := r.session.Exec(ctx, statement); err != nil {
		// A login that may write into the database but not create one still
		// gets its restore.
		if useErr := r.session.UseDatabase(ctx, r.target); useErr != nil {
			return err
		}
	}
	if err := r.session.UseDatabase(ctx, r.target); err != nil {
		return err
	}
	r.prepared = true
	return nil
}

// exec runs one statement. A statement the server aborted on its own is tried
// again; a name an earlier attempt left occupied is cleared first.
func (r *nativeRestore) exec(ctx context.Context, statement string) error {
	statement = r.renameToTarget(statement)
	fixups := 0
	for attempt := 0; ; attempt++ {
		result, err := r.session.Conn().ExecContext(ctx, statement)
		if err == nil {
			r.statements++
			if isInsertStatement(statement) && result != nil {
				if affected, err := result.RowsAffected(); err == nil {
					r.rows += mysqlRowsAffected(affected)
				}
			}
			r.remember(statement)
			if name, ok := parseDropTableStatement(statement); ok {
				r.lastDropped = name
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A DROP VIEW that met a table of that name: the CREATE VIEW that
		// follows reports 1050 and the fixup below clears both.
		if mysqlNotAView(err) && isDropViewStatement(statement) {
			r.statements++
			return nil
		}
		// An object of that name from an earlier attempt or an earlier restore:
		// a view and a table share one namespace, so both have to be cleared
		// before a retry. The name comes from the statement that failed, so a
		// name it does not name is never dropped.
		if mysqlObjectExists(err) && fixups < 2 {
			kind, name, ok := createObject(statement)
			if !ok {
				kind, name = "", r.lastDropped
			}
			if name != "" {
				fixups++
				if dropErr := r.dropObject(ctx, kind, name); dropErr == nil {
					attempt--
					continue
				}
			}
		}
		// A statement that was retried after the connection broke may have
		// run before the break: its rows are already there.
		if attempt > 0 && mysqlDuplicateKey(err) && isInsertStatement(statement) {
			return nil
		}
		if !mysqlRetryable(err) && !mysqlLostConnection(err) {
			return mysqlError(r.src, statement, err)
		}
		if attempt >= r.retries {
			return mysqlError(r.src, statement, err)
		}
		if mysqlLostConnection(err) {
			if err := r.session.Reconnect(ctx); err != nil {
				return err
			}
		}
		time.Sleep(time.Duration(200*(attempt+1)) * time.Millisecond)
	}
}

// remember keeps the session statements, so a reconnect can put them back.
func (r *nativeRestore) remember(statement string) {
	trimmed := strings.TrimSpace(statement)
	upper := strings.ToUpper(trimmed)
	if !strings.HasPrefix(upper, "SET SESSION ") && !strings.HasPrefix(upper, "SET NAMES ") {
		return
	}
	if r.preamble[trimmed] {
		return
	}
	r.preamble[trimmed] = true
	r.session.preamble = append(r.session.preamble, trimmed)
}

// dropObject clears whatever holds one name. The kind the failing statement
// asked for picks the statement, so a table that happens to carry the name of a
// routine is left alone; only a table and a view share one name space, and both
// are cleared together.
func (r *nativeRestore) dropObject(ctx context.Context, kind, name string) error {
	quoted := quoteMySQLIdent(name)
	var statements []string
	switch kind {
	case "view":
		statements = []string{"DROP VIEW IF EXISTS " + quoted, "DROP TABLE IF EXISTS " + quoted}
	case "procedure", "function":
		statements = []string{"DROP " + strings.ToUpper(kind) + " IF EXISTS " + quoted}
	case "trigger":
		statements = []string{"DROP TRIGGER IF EXISTS " + quoted}
	case "event":
		statements = []string{"DROP EVENT IF EXISTS " + quoted}
	default:
		statements = []string{"DROP TABLE IF EXISTS " + quoted, "DROP VIEW IF EXISTS " + quoted}
	}
	for _, statement := range statements {
		if err := r.session.Exec(ctx, statement); err != nil {
			// The name held something of another kind. The CREATE that follows
			// reports that, and the next attempt clears it.
			if mysqlObjectMissing(err) || mysqlNotAView(err) {
				continue
			}
			return err
		}
	}
	return nil
}

// renameToTarget rewrites the source database name a view names itself and its
// tables with. The server stores a view definition with the database written
// out, so a copy into another database would otherwise read the source.
func (r *nativeRestore) renameToTarget(statement string) string {
	if r.header.Name == "" || r.header.Name == r.target {
		return statement
	}
	if !isCreateViewStatement(statement) {
		return statement
	}
	return strings.ReplaceAll(statement, quoteMySQLIdent(r.header.Name)+".", quoteMySQLIdent(r.target)+".")
}

func isCreateViewStatement(statement string) bool {
	upper := strings.ToUpper(statement)
	return strings.HasPrefix(upper, "CREATE ") && strings.Contains(upper, " VIEW ")
}

func isInsertStatement(statement string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(statement)), "INSERT INTO ")
}

func isDropViewStatement(statement string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(statement)), "DROP VIEW IF EXISTS ")
}

// parseDropTableStatement reads the name a DROP TABLE IF EXISTS clears. The
// dump writes one before every table, which is the name a retry has to clear.
func parseDropTableStatement(statement string) (string, bool) {
	const prefix = "DROP TABLE IF EXISTS "
	if !strings.HasPrefix(strings.ToUpper(statement), prefix) {
		return "", false
	}
	name := strings.TrimSpace(statement[len(prefix):])
	name = strings.TrimSuffix(name, ";")
	name = strings.TrimSpace(name)
	if len(name) < 3 || name[0] != '`' || name[len(name)-1] != '`' {
		return "", false
	}
	return strings.ReplaceAll(name[1:len(name)-1], "``", "`"), true
}

// createObject reads the kind and the name a CREATE statement occupies. The
// server aborts on that name, so a retry clears exactly it. The keyword that
// comes first wins: a routine body may name a table later on.
func createObject(statement string) (string, string, bool) {
	upper := strings.ToUpper(statement)
	at, keyword := -1, ""
	for _, candidate := range []string{" TABLE ", " VIEW ", " PROCEDURE ", " FUNCTION ", " TRIGGER ", " EVENT "} {
		index := strings.Index(upper, candidate)
		if index < 0 || (at >= 0 && index > at) {
			continue
		}
		at, keyword = index, candidate
	}
	if at < 0 {
		return "", "", false
	}
	rest := strings.TrimSpace(statement[at+len(keyword):])
	if len(rest) >= len("IF NOT EXISTS") && strings.EqualFold(rest[:len("IF NOT EXISTS")], "IF NOT EXISTS") {
		rest = strings.TrimSpace(rest[len("IF NOT EXISTS"):])
	}
	name, ok := readMySQLObjectName(rest)
	if !ok {
		return "", "", false
	}
	return strings.ToLower(strings.TrimSpace(keyword)), name, true
}

// readMySQLObjectName reads `db`.`name`, `name` or a bare name from the front of
// text and returns the name without its database.
func readMySQLObjectName(text string) (string, bool) {
	if text == "" {
		return "", false
	}
	if text[0] != '`' {
		end := strings.IndexAny(text, " \t\r\n(")
		if end < 0 {
			end = len(text)
		}
		return text[:end], end > 0
	}
	name, rest, ok := readBacktickName(text)
	if !ok {
		return "", false
	}
	if rest = strings.TrimSpace(rest); strings.HasPrefix(rest, ".") {
		name, _, ok = readBacktickName(strings.TrimSpace(rest[1:]))
		return name, ok
	}
	return name, true
}

// readBacktickName reads one backtick quoted name, where a doubled backtick
// stands for itself, and returns what follows it.
func readBacktickName(text string) (string, string, bool) {
	if text == "" || text[0] != '`' {
		return "", text, false
	}
	var name []byte
	for i := 1; i < len(text); i++ {
		if text[i] != '`' {
			name = append(name, text[i])
			continue
		}
		if i+1 < len(text) && text[i+1] == '`' {
			name = append(name, '`')
			i++
			continue
		}
		return string(name), text[i+1:], true
	}
	return "", text, false
}

func expectationsRows(expectations []nativeTableExpectation) int64 {
	var rows int64
	for _, expectation := range expectations {
		rows += expectation.Rows
	}
	return rows
}

// mysqlObjectExists is the server saying the name is taken: a table or a view
// (1050), a procedure or a function (1304), a trigger (1359), an event (1537).
func mysqlObjectExists(err error) bool {
	code, ok := mysqlErrorCode(err)
	switch code {
	case 1050, 1304, 1359, 1537:
		return ok
	}
	return false
}

// mysqlObjectMissing is a DROP IF EXISTS that still reported the object as
// absent: the name holds something of another kind.
func mysqlObjectMissing(err error) bool {
	code, ok := mysqlErrorCode(err)
	switch code {
	case 1305, 1360, 1539:
		return ok
	}
	return false
}

// mysqlNotAView is ER_WRONG_OBJECT: "'x' is not VIEW".
func mysqlNotAView(err error) bool {
	code, ok := mysqlErrorCode(err)
	return ok && code == 1347
}

// countMySQLTables is what a restore without digests can report.
func countMySQLTables(ctx context.Context, src Source) (int, error) {
	out, err := queryMySQLText(ctx, src, fmt.Sprintf(
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = %s", quoteLiteral(src.Database)))
	if err != nil {
		return 0, err
	}
	var tables int
	fmt.Sscan(strings.TrimSpace(lastLine(out)), &tables)
	return tables, nil
}

// verifyMySQLNative reads every table the dump recorded back out of the target
// and compares the rows and the digest. The reading is the same encoder the
// dump used, so a difference means a different value and not a different
// formatting.
func verifyMySQLNative(ctx context.Context, src Source, expectations []nativeTableExpectation) (int64, error) {
	session, err := openMySQLSession(ctx, src)
	if err != nil {
		return 0, err
	}
	defer session.Close()
	var total int64
	for _, expectation := range expectations {
		if !expectation.Data || len(expectation.Columns) == 0 {
			continue
		}
		quoted := make([]string, len(expectation.Columns))
		for i, name := range expectation.Columns {
			quoted[i] = quoteMySQLIdent(name)
		}
		query := "SELECT " + strings.Join(quoted, ",") + " FROM " + qualifiedMySQL(src.Database, expectation.Table)
		rows, err := session.Conn().QueryContext(ctx, query)
		if err != nil {
			return total, fmt.Errorf("check table %s: %s", expectation.Table, redact(err.Error(), src.Password))
		}
		digest := &rowDigest{}
		raw := make([]sql.RawBytes, len(expectation.Columns))
		pointers := make([]any, len(raw))
		for i := range raw {
			pointers[i] = &raw[i]
		}
		values := make([][]byte, len(raw))
		for rows.Next() {
			if err := rows.Scan(pointers...); err != nil {
				rows.Close()
				return total, err
			}
			for i := range raw {
				values[i] = raw[i]
			}
			digest.Add(values)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return total, err
		}
		rows.Close()
		if digest.rows != expectation.Rows {
			return total, fmt.Errorf("table %s holds %d rows, the dump wrote %d", expectation.Table, digest.rows, expectation.Rows)
		}
		if expectation.Digest != "" && !strings.EqualFold(digest.Hex(), expectation.Digest) {
			return total, fmt.Errorf("table %s holds different values than the dump wrote (digest %s, expected %s)",
				expectation.Table, digest.Hex(), expectation.Digest)
		}
		total += digest.rows
	}
	return total, nil
}
