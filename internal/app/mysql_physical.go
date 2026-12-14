package app

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"dmsx/internal/engine"
)

// restoreMySQLPhysical unpacks a physical backup on the host that holds the
// target data directory, and, when a port is given, starts a second server on
// that copy, reads every table's row count and checksum back, then stops it.
// The copy stays on disk; only the server that was started is shut down.
func (a *App) restoreMySQLPhysical(ctx context.Context, body io.Reader, target RestoreTarget) (string, error) {
	src := engine.Source{
		Engine:   engine.MySQL,
		Host:     target.Host,
		Port:     target.Port,
		User:     target.Username,
		Password: target.Password,
		SSL:      target.SSL,
		Restore:  &engine.PhysicalRestore{DataDir: target.DataDir, Port: target.Port},
	}
	if target.SSH != nil && target.SSH.Host != "" {
		src.Remote = sshRemote{spec: tunnelSpec(*target.SSH)}
		src.RemoteUser = target.SSH.User
	}
	if err := engine.UnpackMySQLPhysical(ctx, src, body); err != nil {
		return "", err
	}
	if target.Port == 0 || !target.Verify {
		return fmt.Sprintf("%s is unpacked and prepared; no server was started, so no row was checked", target.DataDir), nil
	}
	if err := engine.StartMySQLCopy(ctx, src); err != nil {
		return "", err
	}
	stopped := false
	defer func() {
		if !stopped {
			_ = engine.StopMySQLCopy(context.WithoutCancel(ctx), src)
		}
	}()

	read, release, err := a.readRestoredCopy(ctx, target)
	if err != nil {
		return "", err
	}
	defer release()
	report, verifyErr := verifyMySQLCopy(ctx, read)
	stopErr := engine.StopMySQLCopy(context.WithoutCancel(ctx), src)
	stopped = true
	if verifyErr != nil {
		return report, verifyErr
	}
	return report, stopErr
}

// readRestoredCopy is the address the restored server answers on. The server
// listens on the target host's loopback, so dmsx reaches it through the same
// connection it used to unpack the backup.
func (a *App) readRestoredCopy(ctx context.Context, target RestoreTarget) (engine.Source, func(), error) {
	read := engine.Source{
		Engine:   engine.MySQL,
		Host:     target.Host,
		Port:     target.Port,
		User:     target.Username,
		Password: target.Password,
		SSL:      target.SSL,
	}
	if target.SSH == nil || target.SSH.Host == "" {
		return read, func() {}, nil
	}
	forwardCtx, cancel := context.WithCancel(ctx)
	addr, err := dialSSH(forwardCtx, *target.SSH, "127.0.0.1", target.Port)
	if err != nil {
		cancel()
		return engine.Source{}, nil, err
	}
	host, port, err := splitAddr(addr)
	if err != nil {
		cancel()
		return engine.Source{}, nil, err
	}
	read.Host, read.Port = host, port
	return read, cancel, nil
}

// verifyMySQLCopy waits for the restored server to answer, then records the
// row count and checksum of every table in it. The numbers are what the
// operator compares with the source instance.
func verifyMySQLCopy(ctx context.Context, src engine.Source) (string, error) {
	if err := waitMySQL(ctx, src, 3*time.Minute); err != nil {
		return "", err
	}
	version, err := engine.QueryMySQL(ctx, src, "SELECT @@version")
	if err != nil {
		return "", err
	}
	tables, err := copyTables(ctx, src)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	fmt.Fprintf(&out, "restored server %s, %d tables", strings.TrimSpace(version), len(tables))
	shown := tables
	if len(shown) > 40 {
		shown = shown[:40]
	}
	for _, table := range shown {
		quoted := "`" + strings.ReplaceAll(table.schema, "`", "``") + "`.`" + strings.ReplaceAll(table.name, "`", "``") + "`"
		rows, err := engine.QueryMySQL(ctx, src, "SELECT COUNT(*) FROM "+quoted)
		if err != nil {
			return out.String(), err
		}
		sum, err := engine.QueryMySQL(ctx, src, "CHECKSUM TABLE "+quoted)
		if err != nil {
			return out.String(), err
		}
		checksum := ""
		if fields := strings.Split(strings.TrimSpace(sum), "\t"); len(fields) > 1 {
			checksum = fields[len(fields)-1]
		}
		fmt.Fprintf(&out, "\n%s.%s rows=%s checksum=%s", table.schema, table.name, strings.TrimSpace(rows), checksum)
	}
	if len(tables) > len(shown) {
		fmt.Fprintf(&out, "\n%d more tables were not checked", len(tables)-len(shown))
	}
	return out.String(), nil
}

type copyTable struct{ schema, name string }

// copyTables is every table of the restored instance outside the system
// schemas. It is the same set the connections page offers to back up.
func copyTables(ctx context.Context, src engine.Source) ([]copyTable, error) {
	out, err := engine.QueryMySQL(ctx, src,
		"SELECT table_schema, table_name FROM information_schema.tables WHERE table_type = 'BASE TABLE' AND table_schema NOT IN ('mysql','sys','information_schema','performance_schema')")
	if err != nil {
		return nil, err
	}
	var tables []copyTable
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) < 2 {
			continue
		}
		tables = append(tables, copyTable{schema: fields[0], name: fields[1]})
	}
	sort.Slice(tables, func(i, j int) bool {
		if tables[i].schema != tables[j].schema {
			return tables[i].schema < tables[j].schema
		}
		return tables[i].name < tables[j].name
	})
	if len(tables) == 0 {
		return nil, fmt.Errorf("the restored server holds no table")
	}
	return tables, nil
}

// waitMySQL polls the restored server until it answers. mysqld needs a few
// seconds to open the copy, and the first attempts fail with a refused
// connection rather than a MySQL error.
func waitMySQL(ctx context.Context, src engine.Source, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	var last error
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := engine.QueryMySQL(ctx, src, "SELECT 1"); err == nil {
			return nil
		} else {
			last = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("the restored server did not answer within %s: %w", limit, last)
}
