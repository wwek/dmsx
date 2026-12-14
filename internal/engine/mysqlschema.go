package engine

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// This file reads the catalog a logical dump needs: which tables and objects
// exist, how each table is built, and which columns carry data. SHOW CREATE is
// the only faithful description of a table — it carries the charset, the
// collation, partitions, generated columns, indexes and comments that a
// reconstruction from the catalog would lose — so every table and object is
// read that way.

type mysqlColumn struct {
	Name       string
	DataType   string
	ColumnType string
	Generated  bool
}

// mysqlTable is one table as the dump writes it.
type mysqlTable struct {
	Database string
	Name     string
	Engine   string
	Rows     int64 // catalog estimate; the biggest table starts first
	Columns  []mysqlColumn
	Create   string
}

// dataColumns are the columns an INSERT names, with their types. A generated
// column is computed by the server and cannot be written, so it is left out
// and the two slices stay aligned.
func (t mysqlTable) dataColumns() []mysqlColumn {
	var columns []mysqlColumn
	for _, column := range t.Columns {
		if column.Generated {
			continue
		}
		columns = append(columns, column)
	}
	return columns
}

// mysqlObject is a view, routine, trigger or event.
type mysqlObject struct {
	Name      string
	Kind      string // view, procedure, function, trigger, event
	Create    string
	Mode      string // the sql_mode it was created under
	Charset   string // character_set_client it was created under
	Collation string
	TimeZone  string // events only
}

// readMySQLTables reads every base table of one database with its columns and
// its CREATE statement. Tables named in exclude are left out, which is what a
// plan's exclude list means.
func readMySQLTables(ctx context.Context, conn *sql.Conn, database string, exclude []string) ([]mysqlTable, error) {
	skip := map[string]bool{}
	for _, name := range exclude {
		skip[name] = true
	}
	rows, err := queryStrings(ctx, conn, fmt.Sprintf(
		"SELECT table_name, IFNULL(engine,''), IFNULL(table_rows,0) FROM information_schema.tables "+
			"WHERE table_schema = %s AND table_type = 'BASE TABLE'", quoteLiteral(database)))
	if err != nil {
		return nil, err
	}
	byName := map[string]*mysqlTable{}
	var tables []mysqlTable
	for _, row := range rows {
		if len(row) < 3 || skip[row[0]] {
			continue
		}
		estimate := int64(0)
		fmt.Sscan(row[2], &estimate)
		tables = append(tables, mysqlTable{Database: database, Name: row[0], Engine: row[1], Rows: estimate})
	}
	for i := range tables {
		byName[tables[i].Name] = &tables[i]
	}
	// One read fills every column of the database. A table whose columns
	// cannot be read is not dumped with an empty column list.
	columns, err := queryStrings(ctx, conn, fmt.Sprintf(
		"SELECT table_name, column_name, data_type, column_type, IFNULL(extra,'') FROM information_schema.columns "+
			"WHERE table_schema = %s ORDER BY table_name, ordinal_position", quoteLiteral(database)))
	if err != nil {
		return nil, err
	}
	for _, row := range columns {
		if len(row) < 5 {
			continue
		}
		table, ok := byName[row[0]]
		if !ok {
			continue
		}
		table.Columns = append(table.Columns, mysqlColumn{
			Name:       row[1],
			DataType:   strings.ToLower(row[2]),
			ColumnType: strings.ToLower(row[3]),
			Generated:  strings.Contains(strings.ToUpper(row[4]), "GENERATED"),
		})
	}
	for i := range tables {
		if len(tables[i].Columns) == 0 {
			return nil, fmt.Errorf("table %s.%s has no readable columns", database, tables[i].Name)
		}
		create, err := showCreate(ctx, conn, "SHOW CREATE TABLE "+qualifiedMySQL(database, tables[i].Name), 1)
		if err != nil {
			return nil, err
		}
		tables[i].Create = create
	}
	// The largest table first, so the workers do not finish with one huge
	// table still running alone.
	sort.SliceStable(tables, func(i, j int) bool {
		if tables[i].Rows != tables[j].Rows {
			return tables[i].Rows > tables[j].Rows
		}
		return tables[i].Name < tables[j].Name
	})
	return tables, nil
}

// readMySQLObjects reads the views, routines, triggers and events of one
// database in the order a restore needs them: views, then routines, then
// triggers, then events.
func readMySQLObjects(ctx context.Context, conn *sql.Conn, database string, triggers, events bool) ([]mysqlObject, error) {
	var objects []mysqlObject
	views, err := queryStrings(ctx, conn, fmt.Sprintf(
		"SELECT table_name FROM information_schema.views WHERE table_schema = %s ORDER BY table_name", quoteLiteral(database)))
	if err != nil {
		return nil, err
	}
	for _, row := range views {
		object, err := readMySQLObject(ctx, conn, database, "view", row[0])
		if err != nil {
			return nil, err
		}
		objects = append(objects, object)
	}
	routines, err := queryStrings(ctx, conn, fmt.Sprintf(
		"SELECT routine_name, routine_type FROM information_schema.routines WHERE routine_schema = %s "+
			"ORDER BY routine_type, routine_name", quoteLiteral(database)))
	if err != nil {
		return nil, err
	}
	for _, row := range routines {
		kind := "procedure"
		if strings.EqualFold(row[1], "FUNCTION") {
			kind = "function"
		}
		object, err := readMySQLObject(ctx, conn, database, kind, row[0])
		if err != nil {
			return nil, err
		}
		objects = append(objects, object)
	}
	if triggers {
		rows, err := queryStrings(ctx, conn, fmt.Sprintf(
			"SELECT trigger_name FROM information_schema.triggers WHERE trigger_schema = %s ORDER BY trigger_name",
			quoteLiteral(database)))
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			object, err := readMySQLObject(ctx, conn, database, "trigger", row[0])
			if err != nil {
				return nil, err
			}
			objects = append(objects, object)
		}
	}
	if events {
		rows, err := queryStrings(ctx, conn, fmt.Sprintf(
			"SELECT event_name FROM information_schema.events WHERE event_schema = %s ORDER BY event_name",
			quoteLiteral(database)))
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			object, err := readMySQLObject(ctx, conn, database, "event", row[0])
			if err != nil {
				return nil, err
			}
			objects = append(objects, object)
		}
	}
	return objects, nil
}

// readMySQLObject asks the server for one object's CREATE statement and the
// session settings it was written under. The charset and collation matter:
// a routine body is stored as text, and it was parsed under them.
func readMySQLObject(ctx context.Context, conn *sql.Conn, database, kind, name string) (mysqlObject, error) {
	var query string
	switch kind {
	case "view":
		query = "SHOW CREATE VIEW " + qualifiedMySQL(database, name)
	case "procedure":
		query = "SHOW CREATE PROCEDURE " + qualifiedMySQL(database, name)
	case "function":
		query = "SHOW CREATE FUNCTION " + qualifiedMySQL(database, name)
	case "trigger":
		query = "SHOW CREATE TRIGGER " + qualifiedMySQL(database, name)
	case "event":
		query = "SHOW CREATE EVENT " + qualifiedMySQL(database, name)
	default:
		return mysqlObject{}, fmt.Errorf("unknown object kind %q", kind)
	}
	rows, err := queryStrings(ctx, conn, query)
	if err != nil {
		return mysqlObject{}, err
	}
	if len(rows) == 0 {
		return mysqlObject{}, fmt.Errorf("%s %s.%s is not readable", kind, database, name)
	}
	row := rows[0]
	object := mysqlObject{Name: name, Kind: kind}
	// The column order of these SHOW statements differs between MySQL and
	// MariaDB, so the fields are read by name from information_schema where
	// possible and by position here, where the shapes are fixed:
	// view:   View, Create View, character_set_client, collation_connection
	// others: name, sql_mode, create, character_set_client, collation_connection[, ...]
	switch kind {
	case "view":
		if len(row) >= 4 {
			object.Create, object.Charset, object.Collation = row[1], row[2], row[3]
		}
	case "event":
		if len(row) >= 7 {
			object.Mode, object.TimeZone, object.Create = row[1], row[2], row[3]
			object.Charset, object.Collation = row[4], row[5]
		}
	case "trigger":
		if len(row) >= 6 {
			object.Mode, object.Create = row[1], row[2]
			object.Charset, object.Collation = row[3], row[4]
		}
	default:
		if len(row) >= 6 {
			object.Mode, object.Create = row[1], row[2]
			object.Charset, object.Collation = row[3], row[4]
		}
	}
	if object.Create == "" {
		return mysqlObject{}, fmt.Errorf("%s %s.%s came back without a CREATE statement", kind, database, name)
	}
	// A DEFINER names a login on the source instance. Writing it back would
	// need that login to exist on the target, so it is left out: the object
	// then belongs to the login that restored it. myloader has the same
	// switch under the name --skip-definer.
	object.Create = stripMySQLDefiner(object.Create)
	return object, nil
}

// showCreate reads a SHOW CREATE statement and returns the statement column.
func showCreate(ctx context.Context, conn *sql.Conn, query string, index int) (string, error) {
	rows, err := queryStrings(ctx, conn, query)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 || len(rows[0]) <= index || rows[0][index] == "" {
		return "", fmt.Errorf("%s returned no statement", query)
	}
	return rows[0][index], nil
}

// readMySQLDatabaseCharset names the charset and collation a database was
// created with, so a restore can create the target the same way.
func readMySQLDatabaseCharset(ctx context.Context, conn *sql.Conn, database string) (string, string) {
	rows, err := queryStrings(ctx, conn, fmt.Sprintf(
		"SELECT IFNULL(default_character_set_name,''), IFNULL(default_collation_name,'') FROM information_schema.schemata "+
			"WHERE schema_name = %s", quoteLiteral(database)))
	if err != nil || len(rows) == 0 || len(rows[0]) < 2 {
		return "", ""
	}
	return rows[0][0], rows[0][1]
}

// stripMySQLDefiner removes the DEFINER clause from a CREATE statement. The
// clause is "DEFINER=" followed by an account, which may be quoted: the scan
// stops at the first space outside quotes.
//
// Only the part before the object keyword is searched. A routine body may
// contain the word in a string of its own, and cutting there would delete the
// body.
func stripMySQLDefiner(statement string) string {
	lower := lowerASCII(statement)
	limit := len(statement)
	for _, keyword := range []string{" view ", " trigger ", " event ", " procedure ", " function ", " table "} {
		if at := strings.Index(lower, keyword); at > 0 && at < limit {
			limit = at
		}
	}
	index := strings.Index(lower[:limit], "definer=")
	if index < 0 {
		return statement
	}
	end := index + len("DEFINER=")
	var quote byte
	for end < len(statement) {
		c := statement[end]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			end++
			continue
		}
		switch c {
		case '`', '\'', '"':
			quote = c
		case ' ', '\t', '\n', '\r':
			return statement[:index] + statement[end+1:]
		}
		end++
	}
	return statement[:index]
}

// lowerASCII lowercases A to Z and leaves every other byte alone, so an index
// into the result is an index into the argument. strings.ToLower can change
// the length of a multibyte character, which would move a cut.
func lowerASCII(text string) string {
	lowered := []byte(text)
	for i, c := range lowered {
		if c >= 'A' && c <= 'Z' {
			lowered[i] = c + ('a' - 'A')
		}
	}
	return string(lowered)
}
