package archive

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"dmsx/internal/sqlident"
)

// MySQLTable archives one table through primary-key batches.
type MySQLTable struct {
	db        *sql.DB
	database  string
	table     string
	where     string
	pk        PrimaryKey
	cols      []Column
	dataTypes map[string]string
}

func OpenMySQL(ctx context.Context, user, password, host string, port int, database, table, where string) (*MySQLTable, error) {
	predicate, err := sqlident.ParsePredicate(where)
	if err != nil {
		return nil, err
	}
	return openMySQLTable(ctx, user, password, host, port, database, table, predicate.MySQL())
}

// OpenMySQLTarget opens a table for purge and restore. Both work by primary
// key, so they need no predicate; reading rows by filter is not offered here.
func OpenMySQLTarget(ctx context.Context, user, password, host string, port int, database, table string) (*MySQLTable, error) {
	return openMySQLTable(ctx, user, password, host, port, database, table, "")
}

func openMySQLTable(ctx context.Context, user, password, host string, port int, database, table, where string) (*MySQLTable, error) {
	if !sqlident.Valid(table) {
		return nil, fmt.Errorf("invalid table name")
	}
	cfg := mysqldriver.NewConfig()
	cfg.User = user
	cfg.Passwd = password
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(host, fmt.Sprint(port))
	cfg.DBName = database
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.Params = map[string]string{"charset": "utf8mb4"}
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	t := &MySQLTable{db: db, database: database, table: table, where: where}
	if err := t.loadMeta(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return t, nil
}

func (t *MySQLTable) loadMeta(ctx context.Context) error {
	pk, err := discoverPrimaryKey(ctx, t.db, t.database, t.table)
	if err != nil {
		return err
	}
	t.pk = pk
	quoted, err := sqlident.QuoteMySQL(t.table)
	if err != nil {
		return err
	}
	rows, err := t.db.QueryContext(ctx, "SELECT * FROM "+quoted+" WHERE 1=0")
	if err != nil {
		return err
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return err
	}
	t.cols = make([]Column, len(types))
	t.dataTypes = map[string]string{}
	for i, column := range types {
		name := strings.ToUpper(column.DatabaseTypeName())
		kind := KindOf(name)
		if strings.Contains(name, "UNSIGNED") {
			kind = KindString
		}
		t.cols[i] = Column{Name: column.Name(), Kind: kind}
		t.dataTypes[column.Name()] = name
	}
	return nil
}

func discoverPrimaryKey(ctx context.Context, db *sql.DB, database, table string) (PrimaryKey, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT COLUMN_NAME
		FROM information_schema.KEY_COLUMN_USAGE
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND CONSTRAINT_NAME = 'PRIMARY'
		ORDER BY ORDINAL_POSITION`, database, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pk PrimaryKey
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		pk = append(pk, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := pk.validate(); err != nil {
		return nil, err
	}
	return pk, nil
}

func (t *MySQLTable) PrimaryKey(context.Context) (PrimaryKey, error) { return t.pk, nil }
func (t *MySQLTable) Columns(context.Context) ([]Column, error)      { return t.cols, nil }
func (t *MySQLTable) Close()                                         { _ = t.db.Close() }

// ColumnIndex is the position of a column in a fetched row.
func (t *MySQLTable) ColumnIndex(name string) (int, bool) {
	for i, column := range t.cols {
		if column.Name == name {
			return i, true
		}
	}
	return 0, false
}

func (t *MySQLTable) columnKind(name string) Kind {
	for _, column := range t.cols {
		if column.Name == name {
			return column.Kind
		}
	}
	return KindString
}

// KeyStrings writes one row's primary key as text for a checkpoint.
func (t *MySQLTable) KeyStrings(row []any) []string {
	out := make([]string, len(t.pk))
	for i, name := range t.pk {
		index, ok := t.ColumnIndex(name)
		if !ok || index >= len(row) {
			continue
		}
		out[i] = keyText(t.columnKind(name), row[index])
	}
	return out
}

// KeyValues turns a checkpoint's text key back into the values FetchChunk
// compares against, so a resumed pass starts after exactly the sealed key.
func (t *MySQLTable) KeyValues(text []string) ([]any, error) {
	if len(text) != len(t.pk) {
		return nil, fmt.Errorf("checkpoint key has %d values for a %d-column primary key", len(text), len(t.pk))
	}
	out := make([]any, len(text))
	for i, name := range t.pk {
		value, err := keyValue(t.columnKind(name), text[i])
		if err != nil {
			return nil, fmt.Errorf("primary key column %q: %w", name, err)
		}
		out[i] = value
	}
	return out, nil
}

func keyText(kind Kind, value any) string {
	if value == nil {
		return ""
	}
	switch kind {
	case KindInt:
		if n, ok := asInt(value); ok {
			return strconv.FormatInt(n, 10)
		}
	case KindDouble:
		if n, ok := asFloat(value); ok {
			return strconv.FormatFloat(n, 'g', -1, 64)
		}
	case KindBool:
		if asBool(value) {
			return "1"
		}
		return "0"
	}
	return asString(value)
}

func keyValue(kind Kind, text string) (any, error) {
	switch kind {
	case KindInt:
		return strconv.ParseInt(text, 10, 64)
	case KindDouble:
		return strconv.ParseFloat(text, 64)
	case KindBool:
		return text == "1" || text == "true", nil
	default:
		return text, nil
	}
}

func (t *MySQLTable) FetchChunk(ctx context.Context, after []any, limit int) ([][]any, error) {
	if limit <= 0 {
		limit = 5000
	}
	if t.where == "" {
		return nil, fmt.Errorf("this table handle was opened for purge or restore and has no filter")
	}
	quoted, err := sqlident.QuoteMySQL(t.table)
	if err != nil {
		return nil, err
	}
	order, err := t.pk.orderBy()
	if err != nil {
		return nil, err
	}
	args := make([]any, 0, len(after)+1)
	query := "SELECT * FROM " + quoted + " WHERE (" + t.where + ")"
	if len(after) > 0 {
		if len(after) != len(t.pk) {
			return nil, fmt.Errorf("after key length %d does not match primary key %d", len(after), len(t.pk))
		}
		clause, err := t.pk.afterClause()
		if err != nil {
			return nil, err
		}
		query += " AND " + clause
		args = append(args, after...)
	}
	query += " ORDER BY " + order + " LIMIT ?"
	args = append(args, limit)
	rows, err := t.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]any
	for rows.Next() {
		values := make([]any, len(t.cols))
		ptrs := make([]any, len(t.cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		for i, value := range values {
			if raw, ok := value.([]byte); ok {
				values[i] = append([]byte(nil), raw...)
			}
		}
		out = append(out, values)
	}
	return out, rows.Err()
}

func (t *MySQLTable) DeleteKeys(ctx context.Context, keys [][]any) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	quoted, err := sqlident.QuoteMySQL(t.table)
	if err != nil {
		return 0, err
	}
	cols, err := t.pk.quoted()
	if err != nil {
		return 0, err
	}
	var total int64
	const maxIN = 500
	for start := 0; start < len(keys); start += maxIN {
		end := start + maxIN
		if end > len(keys) {
			end = len(keys)
		}
		chunk := keys[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)*len(t.pk))
		for i, key := range chunk {
			if len(key) != len(t.pk) {
				return total, fmt.Errorf("delete key length %d does not match primary key %d", len(key), len(t.pk))
			}
			inner := make([]string, len(t.pk))
			for j := range t.pk {
				inner[j] = "?"
				args = append(args, key[j])
			}
			placeholders[i] = "(" + strings.Join(inner, ", ") + ")"
		}
		query := fmt.Sprintf("DELETE FROM %s WHERE (%s) IN (%s)", quoted, strings.Join(cols, ", "), strings.Join(placeholders, ", "))
		result, err := t.db.ExecContext(ctx, query, args...)
		if err != nil {
			return total, err
		}
		n, _ := result.RowsAffected()
		total += n
	}
	return total, nil
}

// InsertIgnore puts archived rows back. A key the table already holds is
// skipped, so restoring the same batch twice leaves one copy.
func (t *MySQLTable) InsertIgnore(ctx context.Context, columns []string, rows [][]any) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	quoted, err := sqlident.QuoteMySQL(t.table)
	if err != nil {
		return 0, err
	}
	names := make([]string, len(columns))
	for i, column := range columns {
		if !sqlident.Valid(column) {
			return 0, fmt.Errorf("restore column %q is not a plain identifier", column)
		}
		names[i], err = sqlident.QuoteMySQL(column)
		if err != nil {
			return 0, err
		}
	}
	var inserted int64
	const maxRows = 500
	for start := 0; start < len(rows); start += maxRows {
		end := start + maxRows
		if end > len(rows) {
			end = len(rows)
		}
		chunk := rows[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)*len(columns))
		for i, row := range chunk {
			if len(row) != len(columns) {
				return inserted, fmt.Errorf("archive row has %d values for %d columns", len(row), len(columns))
			}
			inner := make([]string, len(columns))
			for j, value := range row {
				inner[j] = "?"
				args = append(args, restoreValue(t.dataTypes[columns[j]], value))
			}
			placeholders[i] = "(" + strings.Join(inner, ", ") + ")"
		}
		query := fmt.Sprintf("INSERT IGNORE INTO %s (%s) VALUES %s", quoted, strings.Join(names, ", "), strings.Join(placeholders, ", "))
		result, err := t.db.ExecContext(ctx, query, args...)
		if err != nil {
			return inserted, err
		}
		n, _ := result.RowsAffected()
		inserted += n
	}
	return inserted, nil
}

// restoreValue writes an archived value in the form its column type accepts.
// A datetime is stored as RFC 3339 text, which MySQL itself would reject.
func restoreValue(dataType string, value any) any {
	if raw, ok := value.([]byte); ok {
		value = string(raw)
	}
	text, ok := value.(string)
	if !ok {
		return value
	}
	switch strings.ToUpper(dataType) {
	case "DATE":
		if at, ok := parseTimeText(text); ok {
			return at.Format("2006-01-02")
		}
	case "DATETIME", "TIMESTAMP":
		if at, ok := parseTimeText(text); ok {
			return at.UTC().Format("2006-01-02 15:04:05.999999")
		}
	}
	return text
}

func parseTimeText(text string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999", "2006-01-02 15:04:05", "2006-01-02"} {
		if at, err := time.Parse(layout, text); err == nil {
			return at, true
		}
	}
	return time.Time{}, false
}

// Load reads the pressure the archiving server is under: its own replication
// delay when it is a replica, and the threads that are running. A login
// without the replication privilege still gets Threads_running.
func (t *MySQLTable) Load(ctx context.Context) (LoadSample, error) {
	var sample LoadSample
	var name, running string
	if err := t.db.QueryRowContext(ctx, "SHOW GLOBAL STATUS LIKE 'Threads_running'").Scan(&name, &running); err != nil {
		return sample, err
	}
	sample.ThreadsRunning, _ = strconv.ParseInt(running, 10, 64)
	rows, err := t.db.QueryContext(ctx, "SHOW REPLICA STATUS")
	if err != nil {
		return sample, nil
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil || !rows.Next() {
		return sample, nil
	}
	values := make([]any, len(names))
	ptrs := make([]any, len(names))
	for i := range values {
		ptrs[i] = &values[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return sample, nil
	}
	sample.Replica = true
	for i, name := range names {
		if name != "Seconds_Behind_Source" && name != "Seconds_Behind_Master" {
			continue
		}
		if lag, ok := asInt(values[i]); ok {
			sample.LagSeconds = lag
		}
	}
	return sample, nil
}
