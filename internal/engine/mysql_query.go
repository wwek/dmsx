package engine

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// QueryMySQL runs one SQL statement through the driver. The default database
// is passed only when the source names one, so a statement that reads the
// instance (SHOW DATABASES) also runs on a connection with no database.
func QueryMySQL(ctx context.Context, src Source, sql string) (string, error) {
	return queryMySQLText(ctx, src, sql)
}

// ExecMySQLSession runs statements in order on one connection and returns the
// text the last one produced. A statement that relies on a session setting, a
// bounded lock wait for instance, has to share the connection with it, and the
// driver sends one statement per call.
func ExecMySQLSession(ctx context.Context, src Source, statements ...string) (string, error) {
	if src.Remote != nil {
		var out string
		for _, statement := range statements {
			text, err := queryMySQLText(ctx, src, statement)
			if err != nil {
				return out, err
			}
			out = text
		}
		return out, nil
	}
	session, err := openMySQLSession(ctx, src)
	if err != nil {
		return "", err
	}
	defer session.Close()
	var out string
	for _, statement := range statements {
		text, err := session.QueryText(ctx, statement)
		if err != nil {
			return out, fmt.Errorf("%s: %s", src.Engine, redact(err.Error(), src.Password))
		}
		out = text
	}
	return out, nil
}

// queryMySQLText returns one result rendered the way "mysql -N -B" printed it:
// one row per line, fields separated by a tab, NULL spelled NULL. A physical
// backup keeps a command channel to the database host instead of a forwarded
// port, and only that host can reach the server the backup describes, so a
// remote source runs the statement there.
func queryMySQLText(ctx context.Context, src Source, sql string) (string, error) {
	if src.Remote != nil {
		bin := "mysql"
		if src.Engine == MariaDB {
			bin = "mariadb"
		}
		return queryRemoteMySQL(ctx, src, bin, sql)
	}
	session, err := openMySQLSession(ctx, src)
	if err != nil {
		return "", err
	}
	defer session.Close()
	out, err := session.QueryText(ctx, sql)
	if err != nil {
		return "", fmt.Errorf("%s: %s", src.Engine, redact(err.Error(), src.Password))
	}
	return out, nil
}

// queryMySQLRows runs one statement and returns its rows as text.
func queryMySQLRows(ctx context.Context, src Source, sql string) ([][]string, error) {
	session, err := openMySQLSession(ctx, src)
	if err != nil {
		return nil, err
	}
	defer session.Close()
	return session.QueryRows(ctx, sql)
}

// queryRemoteMySQL runs the statement on the database host.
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
