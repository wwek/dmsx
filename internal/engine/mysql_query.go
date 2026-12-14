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

// ExecMySQLSession runs statements in order on one connection and returns the
// text the last one produced. A statement that relies on a session setting, a
// bounded lock wait for instance, has to share the connection with it, and the
// driver sends one statement per call.
func ExecMySQLSession(ctx context.Context, src Source, statements ...string) (string, error) {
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
