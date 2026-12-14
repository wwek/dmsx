package engine

import (
	"context"
	"fmt"
	"io"
	"strconv"
)

// Ping checks that dmsx can reach the server. It does not dump data.
func Ping(ctx context.Context, src Source) error {
	switch src.Engine {
	case MySQL, MariaDB:
		session, err := openMySQLSession(ctx, src)
		if err != nil {
			return err
		}
		defer session.Close()
		var one int
		if err := session.Conn().QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
			return mysqlError(src, "SELECT 1", err)
		}
		return nil
	case PostgreSQL:
		pass, err := writePGPass(src)
		if err != nil {
			return err
		}
		defer pass.remove()
		args := []string{"--no-password", "-h", src.Host, "-p", strconv.Itoa(src.Port), "-U", src.User, "-d", src.Database, "-c", "SELECT 1"}
		return run(ctx, "psql", args, []string{"PGPASSFILE=" + pass.path}, nil, io.Discard)
	case MongoDB:
		return PingMongo(ctx, src)
	default:
		return fmt.Errorf("unknown engine %q", src.Engine)
	}
}
