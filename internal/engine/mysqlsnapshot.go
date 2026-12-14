package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MySQLSnapshot is one read view shared by every database of a run.
//
// A logical dump is not one server transaction, so "the same instant across
// several databases" has to be arranged: FLUSH TABLES WITH READ LOCK stops
// writes, every worker connection opens its own REPEATABLE READ transaction
// with a consistent snapshot, the server's binary log position is read while
// those views exist, and only then is the lock released. No write can land
// between two of those read views, so they see the same data, and the recorded
// position is the position of that data.
//
// A login without RELOAD cannot take the lock. The run still happens, the
// worker views are opened one after another instead, and SnapshotInfo says the
// run is not one instant.
type MySQLSnapshot struct {
	info    SnapshotInfo
	pool    *sql.DB
	control *sql.Conn
	free    chan *sql.Conn
	all     []*sql.Conn
	mu      sync.Mutex
	closed  bool
}

// SnapshotInfo is what a run records about the instant it read.
type SnapshotInfo struct {
	Kind       string           `json:"kind"` // mysql-shared-read-view
	Lock       string           `json:"lock"`
	Consistent bool             `json:"consistent"`
	Databases  []string         `json:"databases"`
	Workers    int              `json:"workers"`
	StartedAt  time.Time        `json:"startedAt"`
	Position   SnapshotPosition `json:"position"`
	ServerID   uint64           `json:"serverId,omitempty"`
	ServerUUID string           `json:"serverUuid,omitempty"`
	Version    string           `json:"version,omitempty"`
	// NonInnoDB names the tables a read view does not cover. A MyISAM table is
	// read outside the snapshot, exactly as a transactional dump tool reads it.
	NonInnoDB []string `json:"nonInnoDb,omitempty"`
	Error     string   `json:"error,omitempty"`
}

const (
	snapshotLockHeld = "flush-tables-with-read-lock"
	snapshotLockNone = "none"
)

// OpenMySQLSnapshot takes the lock, opens workers read views and reads the
// position. databases is only used to name the non-transactional tables in
// SnapshotInfo; every database the run covers shares the same view.
func OpenMySQLSnapshot(ctx context.Context, src Source, databases []string, workers int) (*MySQLSnapshot, error) {
	if src.Engine != MySQL && src.Engine != MariaDB {
		return nil, fmt.Errorf("a shared read view is a MySQL and MariaDB feature")
	}
	if workers < 1 {
		workers = 1
	}
	if workers > 16 {
		workers = 16
	}
	probe := src
	// The snapshot is taken on the instance, not inside one database.
	probe.Database = ""
	pool, _, err := mysqlPool(probe)
	if err != nil {
		return nil, err
	}
	pool.SetMaxOpenConns(workers + 2)
	pool.SetMaxIdleConns(workers + 2)
	pool.SetConnMaxLifetime(0)

	snapshot := &MySQLSnapshot{
		pool: pool,
		info: SnapshotInfo{
			Kind:      "mysql-shared-read-view",
			Lock:      snapshotLockNone,
			Databases: databases,
			Workers:   workers,
			StartedAt: time.Now().UTC(),
		},
		free: make(chan *sql.Conn, workers),
	}

	control, err := pool.Conn(ctx)
	if err != nil {
		pool.Close()
		return nil, err
	}
	snapshot.control = control

	// A login with RELOAD stops writes for the few milliseconds the worker
	// views take to open. One without it is not an error: the run says it is
	// not one instant.
	locked := true
	lockCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if _, err := control.ExecContext(lockCtx, "FLUSH TABLES WITH READ LOCK"); err != nil {
		locked = false
		snapshot.info.Error = "the read view is not one instant: " + redact(err.Error(), src.Password)
	}
	snapshot.info.Lock = snapshotLockNone
	if locked {
		snapshot.info.Lock = snapshotLockHeld
	}

	fail := func(err error) (*MySQLSnapshot, error) {
		snapshot.Close()
		return nil, err
	}
	for i := 0; i < workers; i++ {
		conn, err := pool.Conn(ctx)
		if err != nil {
			return fail(err)
		}
		for _, statement := range []string{
			"SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ",
			// A worker waits while storage takes bytes. The server aborts a
			// connection that is slow to read its own result set, so both
			// directions get more patience than the default minute.
			"SET SESSION net_write_timeout = 3600",
			"SET SESSION net_read_timeout = 3600",
			"START TRANSACTION WITH CONSISTENT SNAPSHOT",
		} {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				return fail(fmt.Errorf("%s: %s", statement, redact(err.Error(), src.Password)))
			}
		}
		snapshot.all = append(snapshot.all, conn)
		snapshot.free <- conn
	}

	snapshot.info.Consistent = locked
	snapshot.info.Position = readMySQLPosition(ctx, control, src.Engine == MariaDB)
	if snapshot.info.Position.Error != "" && locked {
		snapshot.info.Error = snapshot.info.Position.Error
	}
	snapshot.info.ServerID, snapshot.info.ServerUUID, snapshot.info.Version = readMySQLIdentity(ctx, control, src.Engine == MariaDB)

	if locked {
		// Reads of the catalog still see the locked state; the read views are
		// already open, so the lock has done its work.
		snapshot.info.NonInnoDB = readNonInnoDBTables(ctx, control, databases)
		if _, err := control.ExecContext(context.WithoutCancel(ctx), "UNLOCK TABLES"); err != nil {
			return fail(fmt.Errorf("release the read lock: %s", redact(err.Error(), src.Password)))
		}
	} else {
		snapshot.info.NonInnoDB = readNonInnoDBTables(ctx, control, databases)
	}
	return snapshot, nil
}

// Info is what the manifest records about this snapshot.
func (s *MySQLSnapshot) Info() SnapshotInfo {
	if s == nil {
		return SnapshotInfo{}
	}
	return s.info
}

// Take hands out one worker connection that is inside the shared read view.
func (s *MySQLSnapshot) Take(ctx context.Context) (*sql.Conn, error) {
	select {
	case conn := <-s.free:
		return conn, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Put returns a worker connection. The view is kept for the next table.
func (s *MySQLSnapshot) Put(conn *sql.Conn) {
	if conn == nil {
		return
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return
	}
	select {
	case s.free <- conn:
	default:
		_ = conn.Close()
	}
}

// Close rolls back every read view and closes the connections. A run that
// failed half way calls it too: nothing here is committed.
func (s *MySQLSnapshot) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	ctx := context.Background()
	for _, conn := range s.all {
		_, _ = conn.ExecContext(ctx, "ROLLBACK")
		_ = conn.Close()
	}
	s.all = nil
	if s.control != nil {
		_, _ = s.control.ExecContext(ctx, "UNLOCK TABLES")
		_ = s.control.Close()
		s.control = nil
	}
	if s.pool != nil {
		_ = s.pool.Close()
		s.pool = nil
	}
}

// readMySQLPosition reads the binary log position and the executed GTID set.
// MySQL 8 reads both atomically from performance_schema.log_status, which is
// the only reading that cannot be split by a transaction committing between
// two statements. MariaDB has no such table and a position that is not atomic
// with the GTID list is the best the server offers.
func readMySQLPosition(ctx context.Context, conn *sql.Conn, maria bool) SnapshotPosition {
	pos := SnapshotPosition{Kind: "mysql-binlog", ReadAt: time.Now().UTC()}
	if !maria {
		var local string
		if err := conn.QueryRowContext(ctx, "SELECT LOCAL FROM performance_schema.log_status").Scan(&local); err == nil {
			if file, offset, gtid, err := parseLogStatus(local); err == nil && file != "" {
				pos.File, pos.Offset, pos.GTID = file, offset, gtid
				return pos
			}
		}
	}
	// MySQL 8.4 removed SHOW MASTER STATUS; older servers and MariaDB know
	// only that spelling. The table says which GTID variable the server has.
	for _, query := range []string{"SHOW BINARY LOG STATUS", "SHOW MASTER STATUS"} {
		rows, err := queryStrings(ctx, conn, query)
		if err != nil || len(rows) == 0 || len(rows[0]) < 2 {
			continue
		}
		pos.File = rows[0][0]
		pos.Offset, _ = strconv.ParseInt(strings.TrimSpace(rows[0][1]), 10, 64)
		if len(rows[0]) >= 5 && rows[0][4] != "" && rows[0][4] != "NULL" {
			pos.GTID = rows[0][4]
		}
		break
	}
	if pos.File == "" {
		pos.Error = "the server did not report a binary log position; the login needs REPLICATION CLIENT, or the server has no binary log"
	}
	if pos.GTID == "" {
		query := "SELECT @@GLOBAL.gtid_executed"
		if maria {
			query = "SELECT @@GLOBAL.gtid_binlog_pos"
		}
		if rows, err := queryStrings(ctx, conn, query); err == nil && len(rows) > 0 && rows[0][0] != "" && rows[0][0] != "NULL" {
			pos.GTID = rows[0][0]
		} else if pos.Error == "" && err != nil {
			pos.Error = "the server did not report a GTID position: " + redact(err.Error(), "")
		}
	}
	return pos
}

// parseLogStatus reads the LOCAL document of performance_schema.log_status,
// which is flat on MySQL 8: binary_log_file, binary_log_position and
// gtid_executed.
func parseLogStatus(local string) (file string, offset int64, gtid string, err error) {
	var fields map[string]any
	if err := json.Unmarshal([]byte(local), &fields); err != nil {
		return "", 0, "", err
	}
	text := func(key string) string {
		if value, ok := fields[key].(string); ok {
			return value
		}
		return ""
	}
	file = text("binary_log_file")
	gtid = text("gtid_executed")
	if gtid == "" {
		gtid = text("gtid_binlog_pos")
	}
	switch value := fields["binary_log_position"].(type) {
	case float64:
		offset = int64(value)
	case string:
		offset, _ = strconv.ParseInt(value, 10, 64)
	}
	return file, offset, gtid, nil
}

func readMySQLIdentity(ctx context.Context, conn *sql.Conn, maria bool) (uint64, string, string) {
	var serverID uint64
	var uuid, version string
	_ = conn.QueryRowContext(ctx, "SELECT @@GLOBAL.server_id").Scan(&serverID)
	_ = conn.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version)
	if !maria {
		_ = conn.QueryRowContext(ctx, "SELECT @@GLOBAL.server_uuid").Scan(&uuid)
	}
	return serverID, uuid, version
}

// readNonInnoDBTables names the tables a read view does not cover. A MyISAM
// table is read outside the transaction, so a run that reports "one instant"
// still has to say which tables that claim leaves out.
func readNonInnoDBTables(ctx context.Context, conn *sql.Conn, databases []string) []string {
	if len(databases) == 0 {
		return nil
	}
	var names []string
	for _, database := range databases {
		query := fmt.Sprintf(
			"SELECT table_name, IFNULL(engine,'') FROM information_schema.tables WHERE table_schema = %s AND table_type = 'BASE TABLE'",
			quoteLiteral(database))
		rows, err := queryStrings(ctx, conn, query)
		if err != nil {
			continue
		}
		for _, row := range rows {
			if len(row) < 2 {
				continue
			}
			if engine := strings.ToLower(row[1]); engine != "" && engine != "innodb" {
				names = append(names, database+"."+row[0])
			}
		}
	}
	return names
}

// queryStrings runs a statement on one connection and returns text rows.
func queryStrings(ctx context.Context, conn *sql.Conn, query string) ([][]string, error) {
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out [][]string
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		line := make([]string, len(values))
		for i, value := range values {
			switch typed := value.(type) {
			case nil:
				line[i] = "NULL"
			case []byte:
				line[i] = string(typed)
			default:
				line[i] = fmt.Sprint(typed)
			}
		}
		out = append(out, line)
	}
	return out, rows.Err()
}
