// Package engine runs the native dump and restore tools. Their stdout is the
// backup stream. Nothing here writes that stream to a local file.
package engine

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

type Source struct {
	Engine              string
	Host                string
	Port                int
	User                string
	Password            string
	Database            string
	SSL                 bool
	Version             string
	IncludeTriggers     bool
	IncludeEvents       bool
	ExcludeTables       []string
	IncludeSchemas      []string
	ExcludeTableData    []string
	Physical            bool
	PhysicalCodec       string
	IncrementalManifest string // local path to parent backup_manifest for PG 17+
	SystemID            uint64
	Parallel            int
	// ArchiveBytes is the stored size of the dump being restored. A restore
	// that has to stage the archive checks the free space against it.
	ArchiveBytes int64
	// Remote runs the physical tools on the host that holds the database
	// files. Nil means dmsx runs them itself, which is right only when dmsx
	// runs on that host.
	Remote Remote
	// RemoteUser is the login Remote runs as. A restored MySQL server runs as
	// the same user, because that user owns the files it just unpacked.
	RemoteUser string
	// Restore is where a MySQL physical backup is unpacked. It is not a
	// database name: a physical backup is the whole instance.
	Restore *PhysicalRestore
	// Snapshot is a read view a caller opened for several databases. Dump
	// reads through it and leaves it open; nil means Dump opens its own.
	Snapshot *MySQLSnapshot
	// DumpMode picks the MySQL writer. The empty string and "native" are the
	// writer in this package; "client" runs mysqldump or mariadb-dump.
	DumpMode string
	// Verify makes a restore check the rows and the digest the dump recorded
	// for each table against the table it restored.
	Verify bool
}

// PhysicalRestore is the data directory a MySQL physical backup is restored
// into, and the port of the second server dmsx starts on that copy to read it
// back. Port 0 unpacks and prepares the copy without starting a server.
type PhysicalRestore struct {
	DataDir string
	Port    int
}

// PhysicalTarget checks the restore target before anything is written.
func (s Source) PhysicalTarget() (PhysicalRestore, error) {
	if s.Restore == nil || strings.TrimSpace(s.Restore.DataDir) == "" {
		return PhysicalRestore{}, fmt.Errorf("a MySQL physical backup restores into a data directory; name the target data directory")
	}
	target := *s.Restore
	target.DataDir = strings.TrimSuffix(strings.TrimSpace(target.DataDir), "/")
	if !strings.HasPrefix(target.DataDir, "/") {
		return PhysicalRestore{}, fmt.Errorf("the restore data directory must be an absolute path")
	}
	// mysqld puts its socket at this path, and a unix socket path is limited
	// to just over a hundred bytes.
	if len(socketPath(target.DataDir)) > 100 {
		return PhysicalRestore{}, fmt.Errorf("the restore data directory is too long for a unix socket; use a shorter path")
	}
	return target, nil
}

// The two MySQL writers. The client writer stays for one release: it runs the
// dump tools dmsx used before it wrote a dump of its own.
const (
	DumpNative = "native"
	DumpClient = "client"
)

type Format struct {
	Name               string
	Extension          string
	CompressInPipeline bool
	StartLSN           string
	StopLSN            string
	TimelineID         int
	Manifest           []byte
}

const (
	MySQL      = "mysql"
	MariaDB    = "mariadb"
	PostgreSQL = "postgresql"
	MongoDB    = "mongodb"
)

func Dump(ctx context.Context, src Source, output io.Writer) (Format, error) {
	switch src.Engine {
	case MySQL:
		if src.Physical {
			return dumpMySQLPhysical(ctx, src, output)
		}
		return dumpMySQLByMode(ctx, src, output, false)
	case MariaDB:
		if src.Physical {
			return Format{}, fmt.Errorf("MariaDB physical backup uses mariabackup, which dmsx does not run yet; back MariaDB up with a logical dump")
		}
		return dumpMySQLByMode(ctx, src, output, true)
	case PostgreSQL:
		if src.Physical {
			return dumpPostgresPhysical(ctx, src, output)
		}
		return dumpPostgresLogical(ctx, src, output)
	case MongoDB:
		return dumpMongo(ctx, src, output)
	default:
		return Format{}, fmt.Errorf("unknown engine %q", src.Engine)
	}
}

// OpenStream opens a fresh reader over a stored dump. A restore that needs the
// table of contents before it can load asks twice; the stored object is read
// again rather than copied to a local file.
type OpenStream func() (io.ReadCloser, error)

// RestoreStats says how a restore read the dump. Streamed is false only when
// the tool demanded a seekable archive and the dump had to be staged first.
type RestoreStats struct {
	Streamed    bool
	StagedBytes int64
	// StagingDir is where the archive was staged, for a restore that needed
	// one. It is removed before Restore returns; the record keeps the path so
	// an operator can see where the bytes went.
	StagingDir string
}

// RestoreReport is what a restore can prove about the database it wrote. A
// restore through a client tool reports nothing and the caller falls back to
// its own probe.
type RestoreReport struct {
	Tables int    `json:"tables"`
	Rows   int64  `json:"rows"`
	Digest string `json:"digest,omitempty"` // ok | mismatch | unchecked
	Detail string `json:"detail,omitempty"`
}

func (r RestoreReport) Empty() bool { return r.Tables == 0 && r.Rows == 0 && r.Digest == "" }

func Restore(ctx context.Context, src Source, format Format, open OpenStream) (RestoreStats, RestoreReport, error) {
	switch format.Name {
	case "mysql-native", "mariadb-native":
		body, err := open()
		if err != nil {
			return RestoreStats{}, RestoreReport{}, err
		}
		defer body.Close()
		report, err := restoreMySQLNative(ctx, src, body)
		return RestoreStats{Streamed: true}, report, err
	case "mysql-sql", "mariadb-sql":
		body, err := open()
		if err != nil {
			return RestoreStats{}, RestoreReport{}, err
		}
		defer body.Close()
		return RestoreStats{Streamed: true}, RestoreReport{}, restoreMySQL(ctx, src, body, format.Name == "mariadb-sql")
	case "pg-custom":
		stats, err := restorePostgres(ctx, src, open)
		return stats, RestoreReport{}, err
	case "mongo-archive":
		body, err := open()
		if err != nil {
			return RestoreStats{}, RestoreReport{}, err
		}
		defer body.Close()
		return RestoreStats{Streamed: true}, RestoreReport{}, restoreMongo(ctx, src, body)
	case MySQLPhysicalFormat:
		// Unpacking is only the first half. The copy has to be prepared and,
		// to be read back, started; the caller runs those steps so it can
		// check the rows through a connection of its own.
		body, err := open()
		if err != nil {
			return RestoreStats{}, RestoreReport{}, err
		}
		defer body.Close()
		return RestoreStats{Streamed: true}, RestoreReport{}, UnpackMySQLPhysical(ctx, src, body)
	default:
		return RestoreStats{}, RestoreReport{}, fmt.Errorf("format %q is restored by downloading the stream, not by piping it back", format.Name)
	}
}

// CompressedInPipeline reports whether a codec's bytes are zstd compressed by
// the backup pipeline rather than by the tool that wrote them.
func CompressedInPipeline(codec string) bool {
	switch codec {
	case "mysql-sql", "mariadb-sql", "mysql-native", "mariadb-native", MySQLPhysicalFormat:
		return true
	}
	return false
}

// dumpMySQLByMode picks the writer. dmsx writes its own dump unless the plan
// asks for the client tools.
func dumpMySQLByMode(ctx context.Context, src Source, output io.Writer, maria bool) (Format, error) {
	if src.DumpMode == DumpClient {
		return dumpMySQL(ctx, src, output, maria)
	}
	return dumpMySQLNative(ctx, src, output, maria)
}

func run(ctx context.Context, bin string, args []string, env []string, stdin io.Reader, stdout io.Writer) error {
	_, err := runCapture(ctx, bin, args, env, stdin, stdout, 16<<10)
	return err
}

func runCapture(ctx context.Context, bin string, args []string, env []string, stdin io.Reader, stdout io.Writer, stderrMax int) (string, error) {
	path, err := look(bin)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	var stderr tail
	stderr.max = stderrMax
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return stderr.String(), fmt.Errorf("%s: %w: %s", bin, err, strings.TrimSpace(stderr.String()))
	}
	return stderr.String(), nil
}

func look(name string) (string, error) {
	env := "DMSX_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
	if value := os.Getenv(env); value != "" {
		return value, nil
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s was not found; set %s or install the client tools", name, env)
	}
	return path, nil
}

type tail struct {
	max int
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string { return string(t.buf) }

func redact(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "***")
}

// probeCompression runs a schema-only dump and keeps the first candidate the
// server accepts. A rejected algorithm is not a failed backup.
func probeCompression(ctx context.Context, bin string, base []string, database string, candidates [][]string) []string {
	for _, candidate := range candidates {
		args := append([]string{}, base...)
		args = append(args, candidate...)
		args = append(args, "--no-data", database)
		err := run(ctx, bin, args, nil, nil, io.Discard)
		if err == nil {
			return candidate
		}
		text := strings.ToLower(err.Error())
		if strings.Contains(text, "unknown option") || strings.Contains(text, "unknown variable") || strings.Contains(text, "compression algorithm") {
			continue
		}
		return nil
	}
	return nil
}

// LookupTool reports whether one of the client tools is on this machine. The
// console asks before it offers a mode whose tool is missing.
func LookupTool(name string) error {
	_, err := look(name)
	return err
}
