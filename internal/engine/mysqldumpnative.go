package engine

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// The logical dump dmsx writes itself. One SQL script per database, streamed:
// the CREATE statements of the tables, their rows in batches, then the views,
// the routines, the triggers and the events. The script is plain SQL, so the
// stock client can run it as well, and dmsx restores it without a client.
//
// Nothing here is buffered beyond one batch of rows. The reader is the storage
// writer's pipe, so a slow upload stops the server read instead of filling a
// local file.

const (
	// nativeScriptVersion is the version of the stream layout, not of the
	// server. A restore refuses a stream it does not know.
	nativeScriptVersion = 1
	// One INSERT carries at most this many rows or this many bytes. A row
	// larger than the byte bound goes alone.
	nativeInsertRows  = 1000
	nativeInsertBytes = 512 << 10
)

const (
	// nativePreamble is the session a restore runs in. NO_AUTO_VALUE_ON_ZERO
	// keeps a zero in an AUTO_INCREMENT column zero, and the mode without
	// NO_BACKSLASH_ESCAPES is what the dump's literals are written for.
	nativeSQLMode = "NO_AUTO_VALUE_ON_ZERO"
)

func dumpMySQLNative(ctx context.Context, src Source, output io.Writer, maria bool) (Format, error) {
	format := Format{Name: "mysql-native", Extension: ".sql.zst", CompressInPipeline: true}
	if maria {
		format.Name = "mariadb-native"
	}
	if src.Database == "" {
		return Format{}, fmt.Errorf("the logical dump needs a database")
	}
	engineName := MySQL
	if maria {
		engineName = MariaDB
	}

	snapshot := src.Snapshot
	if snapshot == nil {
		opened, err := OpenMySQLSnapshot(ctx, src, []string{src.Database}, dumpWorkers(src))
		if err != nil {
			return Format{}, err
		}
		snapshot = opened
		defer snapshot.Close()
	}

	writer := newScriptWriter(output)
	conn, err := snapshot.Take(ctx)
	if err != nil {
		return Format{}, err
	}
	tables, err := readMySQLTables(ctx, conn, src.Database, src.ExcludeTables)
	if err != nil {
		snapshot.Put(conn)
		return Format{}, err
	}
	charset, collation := readMySQLDatabaseCharset(ctx, conn, src.Database)
	objects, err := readMySQLObjects(ctx, conn, src.Database, src.IncludeTriggers, src.IncludeEvents)
	if err != nil {
		snapshot.Put(conn)
		return Format{}, err
	}
	snapshot.Put(conn)

	writer.comment("dmsx logical backup: " + engineName + ", database " + src.Database)
	writer.directive("format", map[string]any{"name": format.Name, "version": nativeScriptVersion, "writtenAt": time.Now().UTC()})
	writer.directive("snapshot", snapshot.Info())
	writer.directive("database", map[string]any{"name": src.Database, "charset": charset, "collation": collation})
	writer.directive("script", map[string]any{"client": "SET NAMES utf8mb4; USE <target>; source <this file>"})
	for _, statement := range nativePreamble() {
		writer.statement(statement)
	}

	if err := dumpMySQLTables(ctx, snapshot, writer, tables, src); err != nil {
		return Format{}, err
	}
	if err := dumpMySQLObjects(writer, objects); err != nil {
		return Format{}, err
	}

	rows := writer.Rows()
	for _, statement := range nativeEpilogue() {
		writer.statement(statement)
	}
	writer.directive("end", map[string]any{
		"tables":   len(tables),
		"objects":  objectCounts(objects),
		"rows":     rows,
		"finished": time.Now().UTC(),
	})
	if err := writer.flush(); err != nil {
		return Format{}, err
	}
	if err := writer.Err(); err != nil {
		return Format{}, err
	}
	return format, nil
}

// DumpWorkers is how many tables one dump reads at once.
func DumpWorkers(src Source) int {
	if src.Parallel > 0 {
		if src.Parallel > 16 {
			return 16
		}
		return src.Parallel
	}
	return 4
}

func dumpWorkers(src Source) int {
	if src.Parallel > 0 {
		if src.Parallel > 16 {
			return 16
		}
		return src.Parallel
	}
	return 4
}

func nativePreamble() []string {
	return []string{
		// The client tools set this too: without it a dump written in one
		// charset is read in another.
		"SET NAMES utf8mb4",
		"SET @DMSX_SQL_MODE = @@SESSION.sql_mode",
		"SET @DMSX_TIME_ZONE = @@SESSION.time_zone",
		"SET SESSION sql_mode = '" + nativeSQLMode + "'",
		// A TIMESTAMP is read and written in UTC. Both sides use the same
		// zone, so the value survives the round trip whatever the server's
		// zone is.
		"SET SESSION time_zone = '+00:00'",
		"SET SESSION foreign_key_checks = 0",
		"SET SESSION unique_checks = 0",
	}
}

func nativeEpilogue() []string {
	return []string{
		"SET SESSION unique_checks = 1",
		"SET SESSION foreign_key_checks = 1",
		"SET SESSION time_zone = @DMSX_TIME_ZONE",
		"SET SESSION sql_mode = @DMSX_SQL_MODE",
	}
}

func objectCounts(objects []mysqlObject) map[string]int {
	counts := map[string]int{}
	for _, object := range objects {
		counts[object.Kind]++
	}
	return counts
}

// dumpMySQLTables writes every table, one table per worker, all of them from
// the one shared read view. A table is one DROP, one CREATE and its INSERTs;
// the statements of two tables may interleave in the stream, which is valid
// SQL and keeps a slow table from holding the others.
func dumpMySQLTables(ctx context.Context, snapshot *MySQLSnapshot, writer *scriptWriter, tables []mysqlTable, src Source) error {
	if len(tables) == 0 {
		return nil
	}
	workers := snapshot.Info().Workers
	if workers < 1 {
		workers = 1
	}
	if workers > len(tables) {
		workers = len(tables)
	}
	queue := make(chan mysqlTable)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var mu sync.Mutex
	var firstErr error
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
		cancel()
	}

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := snapshot.Take(runCtx)
			if err != nil {
				if runCtx.Err() == nil {
					fail(err)
				}
				return
			}
			defer snapshot.Put(conn)
			for table := range queue {
				if runCtx.Err() != nil {
					return
				}
				if err := dumpOneTable(runCtx, conn, writer, table, src); err != nil {
					fail(err)
					return
				}
			}
		}()
	}
	go func() {
		defer close(queue)
		for _, table := range tables {
			select {
			case queue <- table:
			case <-runCtx.Done():
				return
			}
		}
	}()
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// dumpOneTable writes one table from one connection of the shared read view.
func dumpOneTable(ctx context.Context, conn *sql.Conn, writer *scriptWriter, table mysqlTable, src Source) error {
	if err := writer.Err(); err != nil {
		return err
	}
	columns := table.dataColumns()
	writer.statement("DROP TABLE IF EXISTS " + quoteMySQLIdent(table.Name))
	writer.statement(table.Create)

	columnNames := make([]string, len(columns))
	for i, column := range columns {
		columnNames[i] = column.Name
	}
	withData := len(columns) > 0 && !excludedData(src.ExcludeTableData, table.Name)
	digest := &rowDigest{}
	if withData {
		if err := dumpTableRows(ctx, conn, writer, table, columns, digest); err != nil {
			return fmt.Errorf("table %s.%s: %w", table.Database, table.Name, err)
		}
	}
	// The summary names the columns in the order the rows were written, so a
	// restore can rebuild the same digest from the same values.
	writer.directive("table", map[string]any{
		"table":   table.Name,
		"columns": columnNames,
		"rows":    digest.rows,
		"digest":  digest.Hex(),
		"data":    withData,
		"engine":  table.Engine,
	})
	return nil
}

func excludedData(names []string, table string) bool {
	for _, name := range names {
		if name == table {
			return true
		}
	}
	return false
}

// dumpTableRows reads one table and writes it as INSERT batches. Every value
// is turned into a literal as it arrives: no row is kept after the batch it
// belongs to is written.
func dumpTableRows(ctx context.Context, conn *sql.Conn, writer *scriptWriter, table mysqlTable, columns []mysqlColumn, digest *rowDigest) error {
	quoted := make([]string, len(columns))
	names := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = quoteMySQLIdent(column.Name)
		names[i] = column.Name
	}
	query := "SELECT " + strings.Join(quoted, ",") + " FROM " + qualifiedMySQL(table.Database, table.Name)
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("%s: %w", query, err)
	}
	defer rows.Close()

	prefix := "INSERT INTO " + quoteMySQLIdent(table.Name) + " (" + strings.Join(quoted, ",") + ") VALUES "
	raw := make([]sql.RawBytes, len(columns))
	pointers := make([]any, len(columns))
	for i := range raw {
		pointers[i] = &raw[i]
	}
	values := make([][]byte, len(columns))
	batch := make([]byte, 0, nativeInsertBytes+4096)
	count := 0
	// A reader that stopped taking bytes stops the dump: reading the rest of
	// a large table into a broken pipe is wasted work, and the storage is the
	// only place the bytes may go.
	flush := func() error {
		if count > 0 {
			batch = append(batch, ';')
			writer.countRows(count)
			writer.text(string(batch))
			batch = batch[:0]
			count = 0
		}
		return writer.Err()
	}
	for rows.Next() {
		if err := rows.Scan(pointers...); err != nil {
			return err
		}
		for i := range raw {
			if raw[i] == nil {
				values[i] = nil
				continue
			}
			values[i] = raw[i]
		}
		digest.Add(values)
		if count == 0 {
			batch = append(batch, prefix...)
		} else {
			batch = append(batch, ',')
		}
		batch = append(batch, '(')
		for i := range values {
			if i > 0 {
				batch = append(batch, ',')
			}
			batch = appendMySQLLiteral(batch, columns[i], values[i])
		}
		batch = append(batch, ')')
		count++
		if count >= nativeInsertRows || len(batch) >= nativeInsertBytes {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return flush()
}

// dumpMySQLObjects writes the objects that come after the data: a view needs
// its tables, a trigger must not fire while rows are inserted, and an event
// runs on its own schedule once it exists.
func dumpMySQLObjects(writer *scriptWriter, objects []mysqlObject) error {
	for _, object := range objects {
		writer.directive("object", map[string]any{"kind": object.Kind, "name": object.Name})
		// Each object was parsed under the session it was written with, so
		// the same settings are put back before it is created again.
		if object.Charset != "" {
			writer.statement("SET SESSION character_set_client = " + charsetName(object.Charset))
		}
		if object.Collation != "" {
			writer.statement("SET SESSION collation_connection = " + charsetName(object.Collation))
		}
		if object.Mode != "" {
			writer.statement("SET SESSION sql_mode = " + quoteMode(object.Mode))
		}
		if object.Kind == "event" && object.TimeZone != "" {
			writer.statement("SET SESSION time_zone = " + quoteMode(object.TimeZone))
		}
		// Every object is cleared before it is created, so the script can be run
		// again: a view needs a DROP of its own because DROP TABLE on a view is
		// a no-op, and a routine, a trigger and an event each answer
		// "already exists" to a second CREATE.
		writer.statement(dropObjectStatement(object.Kind, object.Name))
		if object.Kind == "view" {
			writer.statement(object.Create)
		} else {
			// A routine or a trigger body holds semicolons, so the script
			// switches the delimiter exactly as a person would.
			writer.raw("DELIMITER ;;")
			writer.raw(object.Create + ";;")
			writer.raw("DELIMITER ;")
		}
		if object.Mode != "" {
			writer.statement("SET SESSION sql_mode = '" + nativeSQLMode + "'")
		}
		if object.Kind == "event" && object.TimeZone != "" {
			writer.statement("SET SESSION time_zone = '+00:00'")
		}
	}
	if len(objects) > 0 {
		writer.statement("SET NAMES utf8mb4")
	}
	return nil
}

// dropObjectStatement is the statement that clears what an earlier run left
// under one name. The kind picks the keyword: a routine, a trigger and an event
// have name spaces of their own.
func dropObjectStatement(kind, name string) string {
	quoted := quoteMySQLIdent(name)
	switch kind {
	case "view":
		return "DROP VIEW IF EXISTS " + quoted
	case "procedure":
		return "DROP PROCEDURE IF EXISTS " + quoted
	case "function":
		return "DROP FUNCTION IF EXISTS " + quoted
	case "trigger":
		return "DROP TRIGGER IF EXISTS " + quoted
	case "event":
		return "DROP EVENT IF EXISTS " + quoted
	default:
		return "DROP TABLE IF EXISTS " + quoted
	}
}

// charsetName accepts only a plain name, so a value read from the server
// cannot become part of the statement.
func charsetName(name string) string {
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
		default:
			return "utf8mb4"
		}
	}
	return name
}

// quoteMode writes a sql_mode or time_zone value as a literal.
func quoteMode(mode string) string {
	return string(appendMySQLQuoted(nil, []byte(mode)))
}

// scriptWriter is the one place the stream is written, so the parallel table
// writers cannot interleave inside a statement.
type scriptWriter struct {
	out  *bufio.Writer
	mu   sync.Mutex
	err  error
	rows int64
}

func newScriptWriter(out io.Writer) *scriptWriter {
	return &scriptWriter{out: bufio.NewWriterSize(out, 128<<10)}
}

func (w *scriptWriter) comment(text string) {
	w.write("-- " + strings.ReplaceAll(text, "\n", " ") + "\n")
}

// directive writes one line a restore reads back. It is a SQL comment, so the
// stock client skips it and the file stays runnable outside dmsx.
func (w *scriptWriter) directive(kind string, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		w.setErr(err)
		return
	}
	w.write("-- dmsx:" + kind + " " + string(body) + "\n")
}

// countRows adds the rows of the batch that was just written.
func (w *scriptWriter) countRows(rows int) {
	w.mu.Lock()
	w.rows += int64(rows)
	w.mu.Unlock()
}

func (w *scriptWriter) statement(text string) { w.write(strings.TrimRight(text, "\n;") + ";\n") }

func (w *scriptWriter) raw(text string) { w.write(text + "\n") }

func (w *scriptWriter) text(text string) { w.write(text + "\n") }

func (w *scriptWriter) write(text string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return
	}
	_, w.err = w.out.WriteString(text)
}

func (w *scriptWriter) setErr(err error) {
	w.mu.Lock()
	if w.err == nil {
		w.err = err
	}
	w.mu.Unlock()
}

func (w *scriptWriter) flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	w.err = w.out.Flush()
	return w.err
}

// Rows is how many rows the stream carried.
func (w *scriptWriter) Rows() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rows
}

func (w *scriptWriter) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}
