package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
)

// dmsx speaks the MySQL protocol itself. Every path that touches a MySQL or
// MariaDB server — dump, restore, probe, catalog read, snapshot — goes through
// this file, so none of them needs a client binary on the host. The client
// tools remain only for source.DumpMode "client", the fallback dump mode.

func mysqlDriverConfig(src Source) (*mysqldriver.Config, error) {
	if src.Host == "" {
		return nil, fmt.Errorf("the connection has no host")
	}
	port := src.Port
	if port == 0 {
		port = 3306
	}
	cfg := mysqldriver.NewConfig()
	cfg.User = src.User
	cfg.Passwd = src.Password
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(src.Host, strconv.Itoa(port))
	cfg.DBName = src.Database
	// Rows are read as the bytes the server sent and hashed in that form, so
	// the driver must not convert a time value on the way in.
	cfg.ParseTime = false
	cfg.Loc = time.UTC
	cfg.Timeout = 15 * time.Second
	cfg.AllowNativePasswords = true
	cfg.AllowOldPasswords = true
	// utf8mb4 is the connection charset the dump writes text with. A text
	// column is converted once on the way out and once on the way back, which
	// is the round trip the client tools make as well.
	cfg.Params = map[string]string{"charset": "utf8mb4"}
	if src.SSL {
		// --ssl-mode=REQUIRED encrypts without checking the CA. skip-verify is
		// the driver setting with the same meaning.
		cfg.TLSConfig = "skip-verify"
	}
	return cfg, nil
}

// mysqlPool opens a pool. It does not connect: the first query does.
func mysqlPool(src Source) (*sql.DB, int, error) {
	cfg, err := mysqlDriverConfig(src)
	if err != nil {
		return nil, 0, err
	}
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, 0, err
	}
	port := src.Port
	if port == 0 {
		port = 3306
	}
	return db, port, nil
}

// mysqlSession is one connection with a known default database. A session is
// not safe for concurrent use; the dump starts one per worker.
type mysqlSession struct {
	pool     *sql.DB
	conn     *sql.Conn
	src      Source
	use      string
	preamble []string
}

func openMySQLSession(ctx context.Context, src Source) (*mysqlSession, error) {
	pool, _, err := mysqlPool(src)
	if err != nil {
		return nil, err
	}
	// One session needs one connection, and a restore that retries reopens
	// it, so the pool is allowed a spare.
	pool.SetMaxOpenConns(4)
	pool.SetMaxIdleConns(4)
	conn, err := pool.Conn(ctx)
	if err != nil {
		pool.Close()
		return nil, err
	}
	session := &mysqlSession{pool: pool, conn: conn, src: src}
	if src.Database != "" {
		if err := session.UseDatabase(ctx, src.Database); err != nil {
			session.Close()
			return nil, err
		}
	}
	return session, nil
}

// UseDatabase switches the session to one database. Restore calls it when the
// stream is complete but for the statements that need the target.
func (s *mysqlSession) UseDatabase(ctx context.Context, name string) error {
	if err := s.Exec(ctx, "USE "+quoteMySQLIdent(name)); err != nil {
		return err
	}
	s.use = name
	return nil
}

// SetSession runs a statement and remembers it, so a reconnect puts the
// session back the way it was.
func (s *mysqlSession) SetSession(ctx context.Context, statement string) error {
	if err := s.Exec(ctx, statement); err != nil {
		return err
	}
	s.preamble = append(s.preamble, statement)
	return nil
}

func (s *mysqlSession) Exec(ctx context.Context, statement string) error {
	if _, err := s.conn.ExecContext(ctx, statement); err != nil {
		return mysqlError(s.src, statement, err)
	}
	return nil
}

// QueryRows returns every row as text, with NULL as the string "NULL". That is
// what "mysql -N -B" printed, and the catalog readers parse it.
func (s *mysqlSession) QueryRows(ctx context.Context, query string) ([][]string, error) {
	rows, err := s.conn.QueryContext(ctx, query)
	if err != nil {
		return nil, mysqlError(s.src, query, err)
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
			case string:
				line[i] = typed
			default:
				line[i] = fmt.Sprint(typed)
			}
		}
		out = append(out, line)
	}
	return out, rows.Err()
}

// QueryText renders a result the way the batch client did: one row per line,
// fields separated by a tab, no header and no quoting.
func (s *mysqlSession) QueryText(ctx context.Context, query string) (string, error) {
	rows, err := s.QueryRows(ctx, query)
	if err != nil {
		return "", err
	}
	var body strings.Builder
	for _, row := range rows {
		body.WriteString(strings.Join(row, "\t"))
		body.WriteByte('\n')
	}
	return body.String(), nil
}

// QueryRowText runs a statement that returns one row of fields.
func (s *mysqlSession) QueryRowText(ctx context.Context, query string) ([]string, error) {
	rows, err := s.QueryRows(ctx, query)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, sql.ErrNoRows
	}
	return rows[0], nil
}

// Conn exposes the connection to the dump, which reads row batches from it.
func (s *mysqlSession) Conn() *sql.Conn { return s.conn }

// Reconnect replaces a connection the server closed. The default database and
// the statements of SetSession are applied again, because a new connection has
// none of them.
func (s *mysqlSession) Reconnect(ctx context.Context) error {
	if s.conn != nil {
		_ = s.conn.Close()
	}
	conn, err := s.pool.Conn(ctx)
	if err != nil {
		return err
	}
	s.conn = conn
	for _, statement := range s.preamble {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return mysqlError(s.src, statement, err)
		}
	}
	if s.use != "" {
		if _, err := conn.ExecContext(ctx, "USE "+quoteMySQLIdent(s.use)); err != nil {
			return mysqlError(s.src, "USE "+quoteMySQLIdent(s.use), err)
		}
	}
	return nil
}

func (s *mysqlSession) Close() {
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
	if s.pool != nil {
		_ = s.pool.Close()
		s.pool = nil
	}
}

func mysqlError(src Source, statement string, err error) error {
	if err == nil {
		return nil
	}
	text := redact(err.Error(), src.Password)
	if len(statement) > 200 {
		statement = statement[:200] + "…"
	}
	statement = strings.Join(strings.Fields(statement), " ")
	if statement == "" {
		return errors.New(text)
	}
	return fmt.Errorf("%s: %s", statement, text)
}

// ensureDatabase creates a database and switches to it. A login that may
// write into an existing database but may not create one is accepted: the
// switch is what the restore needs, and the create is the convenience.
func ensureDatabase(ctx context.Context, session *mysqlSession, name string) error {
	createErr := session.Exec(ctx, "CREATE DATABASE IF NOT EXISTS "+quoteMySQLIdent(name))
	if createErr == nil {
		return session.UseDatabase(ctx, name)
	}
	if err := session.UseDatabase(ctx, name); err == nil {
		return nil
	}
	return createErr
}

// quoteMySQLIdent writes one identifier. A name is not checked here: the
// catalog reads name it, and a name the server accepted must be quotable.
func quoteMySQLIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// qualifiedMySQL names one table in one database.
func qualifiedMySQL(database, table string) string {
	return quoteMySQLIdent(database) + "." + quoteMySQLIdent(table)
}

// mysqlRetryable reports whether running the same statement again can work.
// 1205 is a lock wait that timed out and 1213 a deadlock: the server aborted
// the statement, so nothing of it is applied.
func mysqlRetryable(err error) bool {
	var server *mysqldriver.MySQLError
	if errors.As(err, &server) {
		switch server.Number {
		case 1205, 1213, 1040, 1041, 1129, 1130:
			return true
		}
	}
	return errors.Is(err, mysqldriver.ErrInvalidConn) || errors.Is(err, sql.ErrConnDone)
}

// mysqlLostConnection reports a connection the server dropped. The statement
// may or may not have run, so the caller has to decide what a repeat means.
func mysqlLostConnection(err error) bool {
	var server *mysqldriver.MySQLError
	if errors.As(err, &server) {
		switch server.Number {
		case 2006, 2013, 1053:
			return true
		}
	}
	return errors.Is(err, mysqldriver.ErrInvalidConn) || errors.Is(err, sql.ErrConnDone)
}

// mysqlErrorCode is the server's error number, if the error came from it.
func mysqlErrorCode(err error) (uint16, bool) {
	var server *mysqldriver.MySQLError
	if errors.As(err, &server) {
		return server.Number, true
	}
	return 0, false
}

// mysqlDuplicateKey is 1062: the row is already there.
func mysqlDuplicateKey(err error) bool {
	var server *mysqldriver.MySQLError
	return errors.As(err, &server) && server.Number == 1062
}
