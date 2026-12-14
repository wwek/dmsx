package engine

import (
	"context"
	"fmt"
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
