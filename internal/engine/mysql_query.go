package engine

import (
	"context"
	"fmt"
)

// QueryMySQL runs one SQL statement through the driver. The default database
// is passed only when the source names one, so a statement that reads the
// instance (SHOW DATABASES) also runs on a connection with no database.
func QueryMySQL(ctx context.Context, src Source, sql string) (string, error) {
	return queryMySQLText(ctx, src, sql)
}

// queryMySQLText returns one result rendered the way "mysql -N -B" printed it:
// one row per line, fields separated by a tab, NULL spelled NULL.
func queryMySQLText(ctx context.Context, src Source, sql string) (string, error) {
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
