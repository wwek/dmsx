package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DatabaseInfo is one database an instance can be asked to back up.
// Tables and Rows are read from the server catalog and are estimates, so a
// zero means the engine does not report them, not that the database is empty.
type DatabaseInfo struct {
	Name   string `json:"name"`
	Tables int64  `json:"tables,omitempty"`
	Rows   int64  `json:"rows,omitempty"`
}

// Discovery is one instance read: the databases dmsx may touch, and the
// system databases it refuses to touch.
type Discovery struct {
	Engine    string         `json:"engine"`
	Databases []DatabaseInfo `json:"databases"`
	System    []string       `json:"system"`
}

var systemDatabases = map[string][]string{
	MySQL:      {"information_schema", "performance_schema", "mysql", "sys"},
	MariaDB:    {"information_schema", "performance_schema", "mysql", "sys"},
	PostgreSQL: {"postgres", "template0", "template1"},
	MongoDB:    {"admin", "config", "local"},
}

// SystemDatabases lists the databases dmsx never backs up or restores for an
// engine: the catalog, the account tables, and the templates.
func SystemDatabases(name string) []string {
	return append([]string{}, systemDatabases[name]...)
}

// IsSystemDatabase reports whether name is on that list. The comparison
// ignores case, which is how MySQL and MariaDB name their catalogs.
func IsSystemDatabase(engineName, name string) bool {
	for _, system := range systemDatabases[engineName] {
		if strings.EqualFold(system, name) {
			return true
		}
	}
	return false
}

// ListDatabases reads the databases one login can reach. The server trims the
// list to the grants of that login, so a limited account lists only its own
// databases. System databases are returned separately and are never part of
// the selectable list.
func ListDatabases(ctx context.Context, src Source) (Discovery, error) {
	found := Discovery{Engine: src.Engine, Databases: []DatabaseInfo{}, System: []string{}}
	var err error
	switch src.Engine {
	case MySQL, MariaDB:
		found, err = listMySQLDatabases(ctx, src)
	case PostgreSQL:
		found, err = listPostgresDatabases(ctx, src)
	case MongoDB:
		found, err = listMongoDatabases(ctx, src)
	default:
		return Discovery{}, fmt.Errorf("unknown engine %q", src.Engine)
	}
	if err != nil {
		return Discovery{}, err
	}
	return splitSystemDatabases(src.Engine, found), nil
}

// splitSystemDatabases sorts a read into the selectable list and the system
// list. An engine may report a system database that is not on the static list,
// so the split is made once here instead of at every call site.
func splitSystemDatabases(engineName string, found Discovery) Discovery {
	usable := []DatabaseInfo{}
	system := []string{}
	for _, row := range found.Databases {
		if IsSystemDatabase(engineName, row.Name) {
			system = append(system, row.Name)
			continue
		}
		usable = append(usable, row)
	}
	system = append(system, found.System...)
	found.Databases = usable
	found.System = uniqueSorted(system)
	return found
}

func uniqueSorted(names []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func listMySQLDatabases(ctx context.Context, src Source) (Discovery, error) {
	out, err := queryMySQLText(ctx, src, "SHOW DATABASES")
	if err != nil {
		return Discovery{}, err
	}
	found := Discovery{Engine: src.Engine}
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		found.Databases = append(found.Databases, DatabaseInfo{Name: name})
	}
	// One catalog read fills the table count and the row estimate for every
	// database at once, instead of one round trip per database.
	stats, statsErr := queryMySQLText(ctx, src, mysqlCatalogStatsSQL)
	if statsErr == nil {
		byName := map[string]DatabaseInfo{}
		for _, row := range parseMySQLCatalogStats(stats) {
			byName[row.Name] = row
		}
		for i, row := range found.Databases {
			if hit, ok := byName[row.Name]; ok {
				found.Databases[i].Tables = hit.Tables
				found.Databases[i].Rows = hit.Rows
			}
		}
	}
	return found, nil
}

// mysqlCatalogStatsSQL counts tables and sums the row estimate per schema.
const mysqlCatalogStatsSQL = `SELECT TABLE_SCHEMA, COUNT(*), COALESCE(SUM(TABLE_ROWS), 0)
FROM information_schema.TABLES
GROUP BY TABLE_SCHEMA`

func parseMySQLCatalogStats(out string) []DatabaseInfo {
	var rows []DatabaseInfo
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(fields) < 3 || strings.TrimSpace(fields[0]) == "" {
			continue
		}
		tables, _ := strconv.ParseInt(strings.TrimSpace(fields[1]), 10, 64)
		count, _ := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64)
		rows = append(rows, DatabaseInfo{Name: strings.TrimSpace(fields[0]), Tables: tables, Rows: count})
	}
	return rows
}

func listPostgresDatabases(ctx context.Context, src Source) (Discovery, error) {
	query := "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname"
	probe := src
	if probe.Database == "" {
		probe.Database = "postgres"
	}
	out, err := QueryPostgres(ctx, probe, query)
	if err != nil {
		return Discovery{}, err
	}
	found := Discovery{Engine: src.Engine}
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		found.Databases = append(found.Databases, DatabaseInfo{Name: name})
	}
	return found, nil
}

// listMongoDatabases asks the admin command and prints one JSON line dmsx can
// read, because mongosh has no tabular output. A database argument is left off
// the URI so the connection is to the instance.
func listMongoDatabases(ctx context.Context, src Source) (Discovery, error) {
	address := "mongodb://" + src.Host + ":" + strconv.Itoa(src.Port) + "/"
	quoted := func(text string) string {
		encoded, _ := json.Marshal(text)
		return string(encoded)
	}
	script := fmt.Sprintf(`try {
  const conn = new Mongo(%s);
  conn.getDB("admin").auth(%s, %s);
  const listed = conn.getDB("admin").adminCommand({listDatabases: 1, nameOnly: true});
  print("DMSXDBS" + JSON.stringify(listed.databases.map((row) => row.name)));
} catch (e) {
  print(e.message);
  quit(1);
}
`, quoted(address), quoted(src.User), quoted(src.Password))
	out, err := runMongosh(ctx, script)
	if err != nil {
		return Discovery{}, err
	}
	found := Discovery{Engine: src.Engine}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "DMSXDBS") {
			continue
		}
		var names []string
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "DMSXDBS")), &names); err != nil {
			return Discovery{}, fmt.Errorf("read the database list: %w", err)
		}
		for _, name := range names {
			found.Databases = append(found.Databases, DatabaseInfo{Name: name})
		}
	}
	return found, nil
}

// SnapshotPosition says where the server's log stood when dmsx read it. A
// logical dump is not one server transaction, so dmsx reads the position
// before and after a database's dump and the two readings bracket the
// snapshot instead of pinning it.
type SnapshotPosition struct {
	Kind   string    `json:"kind"` // mysql-binlog | pg-wal | none
	File   string    `json:"file,omitempty"`
	Offset int64     `json:"offset,omitempty"`
	GTID   string    `json:"gtid,omitempty"`
	LSN    string    `json:"lsn,omitempty"`
	ReadAt time.Time `json:"readAt"`
	Error  string    `json:"error,omitempty"`
}

// ReadSnapshotPosition asks the server for that position. A login that may
// back up but may not read the binary log gets the error back here; the caller
// records it in the manifest and the backup still runs.
func ReadSnapshotPosition(ctx context.Context, src Source) SnapshotPosition {
	pos := SnapshotPosition{ReadAt: time.Now().UTC()}
	switch src.Engine {
	case MySQL, MariaDB:
		pos.Kind = "mysql-binlog"
		// MySQL 8.4 removed SHOW MASTER STATUS. Older servers know only that
		// spelling, so both are tried.
		out, err := queryMySQLText(ctx, src, "SHOW BINARY LOG STATUS")
		if err != nil {
			out, err = queryMySQLText(ctx, src, "SHOW MASTER STATUS")
			if err != nil {
				pos.Error = err.Error()
				return pos
			}
		}
		line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(out), "\n", 2)[0])
		fields := strings.Split(line, "\t")
		if len(fields) >= 2 {
			pos.File = fields[0]
			pos.Offset, _ = strconv.ParseInt(strings.TrimSpace(fields[1]), 10, 64)
		}
		if gtid, gtidErr := queryMySQLText(ctx, src, "SELECT @@GLOBAL.gtid_executed"); gtidErr == nil {
			pos.GTID = strings.ReplaceAll(strings.TrimSpace(gtid), "\n", "")
		}
	case PostgreSQL:
		pos.Kind = "pg-wal"
		out, err := QueryPostgres(ctx, src, "SELECT pg_current_wal_lsn()")
		if err != nil {
			pos.Error = err.Error()
			return pos
		}
		pos.LSN = strings.TrimSpace(out)
	default:
		pos.Kind = "none"
	}
	return pos
}
