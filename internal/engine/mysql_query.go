package engine

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// QueryMySQL runs one SQL statement through the mysql/mariadb client.
func QueryMySQL(ctx context.Context, src Source, sql string) (string, error) {
	return queryMySQLText(ctx, src, sql)
}

// queryMySQLText runs one statement and returns stdout. The default database
// is passed only when the source names one, so a statement that reads the
// instance (SHOW DATABASES) also runs on a connection with no database.
func queryMySQLText(ctx context.Context, src Source, sql string) (string, error) {
	bin := "mysql"
	maria := src.Engine == MariaDB
	if maria {
		bin = "mariadb"
	}
	if src.Remote != nil {
		return queryRemoteMySQL(ctx, src, bin, sql)
	}
	cnf, err := writeMyCNF(src, maria)
	if err != nil {
		return "", err
	}
	defer cnf.remove()
	args := append([]string{cnf.arg()}, myClientArgs(ctx, bin, maria)...)
	args = append(args, "-N", "-B", "-e", sql)
	if src.Database != "" {
		args = append(args, src.Database)
	}
	var stdout strings.Builder
	if err := run(ctx, bin, args, nil, nil, &stdout); err != nil {
		return "", fmt.Errorf("%s: %s", bin, redact(err.Error(), src.Password))
	}
	return stdout.String(), nil
}

// queryRemoteMySQL runs the statement on the database host. A physical backup
// keeps a command channel to that host instead of a forwarded port, and only
// that host can reach the server the backup describes: the address recorded
// for the connection is the one the host itself sees.
func queryRemoteMySQL(ctx context.Context, src Source, bin, sql string) (string, error) {
	script := remoteQueryScript(toolCommand(src, bin), sql, src.Database)
	cmd, err := remoteOf(src).Start(ctx, script, strings.NewReader(myCNFText(src, src.Engine == MariaDB)))
	if err != nil {
		return "", fmt.Errorf("%s on the database host: %w", bin, err)
	}
	var stdout strings.Builder
	if _, err := io.Copy(&stdout, cmd); err != nil {
		_ = cmd.Close()
		_ = cmd.Wait()
		return "", fmt.Errorf("%s on the database host: %s", bin, redact(err.Error(), src.Password))
	}
	waitErr := cmd.Wait()
	_ = cmd.Close()
	if waitErr != nil {
		return "", fmt.Errorf("%s on the database host: %s", bin, redact(waitErr.Error(), src.Password))
	}
	return stdout.String(), nil
}

// remoteQueryScript reads the login from stdin, runs one statement, and takes
// the login file with it on the way out.
func remoteQueryScript(bin, sql, database string) string {
	run := bin + ` --defaults-file="$d/my.cnf" -N -B -e ` + shellQuote(sql)
	if database != "" {
		run += " " + shellQuote(database)
	}
	return strings.Join([]string{
		"set -e",
		"umask 077",
		`d=$(mktemp -d "${TMPDIR:-/var/tmp}/dmsx-sql-XXXXXXXX") || exit 1`,
		`trap 'rm -rf "$d"' EXIT HUP INT TERM`,
		`cat > "$d/my.cnf"`,
		run,
	}, "\n") + "\n"
}
