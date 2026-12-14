package engine

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
)

// Remote starts one shell command on the host that holds the database files.
// The physical tools read and write that host's disk, so they cannot run
// inside dmsx when the server is elsewhere.
type Remote interface {
	Start(ctx context.Context, line string, stdin io.Reader) (Command, error)
}

// Command is one shell command running outside the dmsx process.
type Command interface {
	// Read is the command's stdout, which is the backup stream.
	io.ReadCloser
	// Wait reports the exit status. Call it after Read reached end of file.
	Wait() error
	// Stderr is the tail of the command's error output.
	Stderr() string
}

// localShell runs the command in the dmsx process's own shell. It is the
// answer when dmsx runs on the database host itself.
type localShell struct{}

func (localShell) Start(ctx context.Context, line string, stdin io.Reader) (Command, error) {
	path, err := look("sh")
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, path, "-c", line)
	cmd.Stdin = stdin
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := &tail{max: 32 << 10}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &localCommand{cmd: cmd, stdout: stdout, stderr: stderr}, nil
}

type localCommand struct {
	cmd    *exec.Cmd
	stdout io.ReadCloser
	stderr *tail
}

func (c *localCommand) Read(p []byte) (int, error) { return c.stdout.Read(p) }

func (c *localCommand) Wait() error {
	err := c.cmd.Wait()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(c.stderr.String()))
	}
	return nil
}

func (c *localCommand) Stderr() string { return strings.TrimSpace(c.stderr.String()) }

func (c *localCommand) Close() error {
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	return c.stdout.Close()
}

func remoteOf(src Source) Remote {
	if src.Remote != nil {
		return src.Remote
	}
	return localShell{}
}

// MySQLPhysicalFormat names the stored object of a MySQL physical backup.
const MySQLPhysicalFormat = "mysql-xbstream"

// dumpMySQLPhysical streams xtrabackup's xbstream output. The tool copies the
// data files on the server's own host, so only the stream crosses the network.
func dumpMySQLPhysical(ctx context.Context, src Source, output io.Writer) (Format, error) {
	remote := remoteOf(src)
	if err := checkXtrabackup(ctx, remote, src); err != nil {
		return Format{}, err
	}
	datadir, socket, err := physicalServerPaths(ctx, src)
	if err != nil {
		return Format{}, err
	}
	login := xtrabackupLogin(src, socket)
	cmd, err := remote.Start(ctx, xtrabackupBackupScript(datadir, src.Parallel), strings.NewReader(login))
	if err != nil {
		return Format{}, fmt.Errorf("start xtrabackup: %w", err)
	}
	_, copyErr := io.Copy(output, cmd)
	if copyErr != nil {
		// The reader stops early, which sends the remote tool the end of the
		// pipe. Close releases the connection and Wait reaps what is left.
		_ = cmd.Close()
		_ = cmd.Wait()
		return Format{}, copyErr
	}
	waitErr := cmd.Wait()
	_ = cmd.Close()
	if waitErr != nil {
		return Format{}, fmt.Errorf("xtrabackup: %s", redact(waitErr.Error(), src.Password))
	}
	return Format{Name: MySQLPhysicalFormat, Extension: ".xbstream", CompressInPipeline: true}, nil
}

// physicalServerPaths reads the data directory and the socket from the server.
// It is a variable so a test can answer without a server.
var physicalServerPaths = physicalMySQLServer

func physicalMySQLServer(ctx context.Context, src Source) (string, string, error) {
	out, err := QueryMySQL(ctx, src, "SELECT @@datadir, @@socket")
	if err != nil {
		return "", "", err
	}
	fields := strings.Split(strings.TrimSpace(out), "\t")
	if len(fields) < 2 {
		return "", "", fmt.Errorf("the server did not report its data directory")
	}
	datadir := strings.TrimSpace(fields[0])
	if datadir == "" || !strings.HasPrefix(datadir, "/") {
		return "", "", fmt.Errorf("the server reported data directory %q, which is not an absolute path", datadir)
	}
	return datadir, strings.TrimSpace(fields[1]), nil
}

// xtrabackupLogin is the option file the tool reads its login from. The file
// travels on the command's stdin and lives in a 0600 directory that the
// script removes on exit, so the password is never on the command line.
func xtrabackupLogin(src Source, socket string) string {
	password := strings.ReplaceAll(src.Password, `\`, `\\`)
	password = strings.ReplaceAll(password, `"`, `\"`)
	lines := []string{
		"[xtrabackup]",
		"user=" + src.User,
		`password="` + password + `"`,
	}
	if socket != "" {
		lines = append(lines, "socket="+socket)
	} else {
		lines = append(lines, "host="+src.Host, "port="+strconv.Itoa(src.Port))
	}
	return strings.Join(lines, "\n") + "\n"
}

func xtrabackupBackupScript(datadir string, parallel int) string {
	threads := parallel
	if threads < 1 {
		threads = 1
	}
	if threads > 16 {
		threads = 16
	}
	return strings.Join([]string{
		"set -e",
		"umask 077",
		`d=$(mktemp -d "${TMPDIR:-/var/tmp}/dmsx-xb-XXXXXXXX") || exit 1`,
		`trap 'rm -rf "$d"' EXIT HUP INT TERM`,
		`cat > "$d/xb.cnf"`,
		`mkdir -p "$d/target" "$d/tmp"`,
		"xtrabackup --defaults-extra-file=\"$d/xb.cnf\" --datadir=" + shellQuote(datadir) +
			" --backup --stream=xbstream --no-timestamp --parallel=" + strconv.Itoa(threads) +
			" --target-dir=\"$d/target\" --tmpdir=\"$d/tmp\"",
	}, "\n") + "\n"
}

// checkXtrabackup refuses a tool whose series does not match the server. A
// mismatch is the single most common way to get a backup that cannot be
// prepared, and Percona ships one build per server series.
func checkXtrabackup(ctx context.Context, remote Remote, src Source) error {
	cmd, err := remote.Start(ctx, "xtrabackup --version", nil)
	if err != nil {
		return fmt.Errorf("xtrabackup is not reachable on the database host: %w", err)
	}
	_, _ = io.Copy(io.Discard, cmd)
	waitErr := cmd.Wait()
	version := cmd.Stderr()
	_ = cmd.Close()
	if waitErr != nil {
		return fmt.Errorf("xtrabackup --version failed on the database host; install Percona XtraBackup for MySQL %s: %s", src.Version, waitErr)
	}
	tool := parseXtrabackupVersion(version)
	server := seriesOf(src.Version)
	if tool == "" || server == "" {
		return nil
	}
	if tool != server {
		return fmt.Errorf("the database host runs xtrabackup %s but the server is %s; install the %s build of Percona XtraBackup", tool, src.Version, server)
	}
	return nil
}

// parseXtrabackupVersion reads "xtrabackup version 8.4.0-8" and returns "8.4".
func parseXtrabackupVersion(text string) string {
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		for i, field := range fields {
			if field == "version" && i+1 < len(fields) {
				return seriesOf(fields[i+1])
			}
		}
	}
	return ""
}

func seriesOf(version string) string {
	parts := strings.Split(strings.TrimSpace(version), ".")
	if len(parts) < 2 {
		return ""
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return ""
	}
	minor := parts[1]
	if n, err := strconv.Atoi(minor); err == nil {
		minor = strconv.Itoa(n)
	} else {
		return ""
	}
	return strconv.Itoa(major) + "." + minor
}

// UnpackMySQLPhysical unpacks the stream into the target data directory
// and prepares it. Nothing is written to the dmsx host: the stream goes over
// the same connection the backup came from.
func UnpackMySQLPhysical(ctx context.Context, src Source, input io.Reader) error {
	target, err := src.PhysicalTarget()
	if err != nil {
		return err
	}
	cmd, err := remoteOf(src).Start(ctx, unpackMySQLScript(target.DataDir), input)
	if err != nil {
		return fmt.Errorf("start xbstream: %w", err)
	}
	_, copyErr := io.Copy(io.Discard, cmd)
	if copyErr != nil {
		_ = cmd.Close()
		_ = cmd.Wait()
		return copyErr
	}
	waitErr := cmd.Wait()
	_ = cmd.Close()
	if waitErr != nil {
		return fmt.Errorf("restore into %s: %w", target.DataDir, waitErr)
	}
	return nil
}

// unpackMySQLScript refuses a directory that already holds files. A restore
// never overwrites a data directory that has content.
func unpackMySQLScript(datadir string) string {
	quoted := shellQuote(datadir)
	return strings.Join([]string{
		"set -e",
		"umask 077",
		`if [ -e ` + quoted + ` ] && [ -n "$(ls -A ` + quoted + ` 2>/dev/null)" ]; then echo "target data directory is not empty" >&2; exit 3; fi`,
		`mkdir -p ` + quoted,
		`xbstream -x -C ` + quoted,
		`xtrabackup --prepare --target-dir=` + quoted,
	}, "\n") + "\n"
}

// StartMySQLCopy starts a second server on the restored data directory so
// the copy can be read and checked. It binds to loopback only.
func StartMySQLCopy(ctx context.Context, src Source) error {
	target, err := src.PhysicalTarget()
	if err != nil {
		return err
	}
	if target.Port == 0 {
		return fmt.Errorf("a port is required to start the restored server")
	}
	user := src.RemoteUser
	if user == "" {
		user = "mysql"
	}
	cmd, err := remoteOf(src).Start(ctx, mysqldStartScript(target, user), nil)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, cmd)
	waitErr := cmd.Wait()
	_ = cmd.Close()
	if waitErr != nil {
		return fmt.Errorf("start the restored server: %w", waitErr)
	}
	return nil
}

func mysqldStartScript(target PhysicalRestore, user string) string {
	return strings.Join([]string{
		"set -e",
		"nohup mysqld --no-defaults --user=" + shellQuote(user) +
			" --datadir=" + shellQuote(target.DataDir) +
			" --port=" + strconv.Itoa(target.Port) +
			" --bind-address=127.0.0.1 --mysqlx=0 --skip-replica-start" +
			" --socket=" + shellQuote(socketPath(target.DataDir)) +
			" --pid-file=" + shellQuote(pidPath(target.DataDir)) +
			" --log-error=" + shellQuote(logPath(target.DataDir)) +
			` > /dev/null 2>&1 &`,
	}, "\n") + "\n"
}

// StopMySQLCopy shuts the restored server down by its pid file and waits for
// the process to leave. A server that ignores SIGTERM for two minutes is
// killed, because the copy is a throwaway and a stuck mysqld holds the port.
func StopMySQLCopy(ctx context.Context, src Source) error {
	target, err := src.PhysicalTarget()
	if err != nil {
		return err
	}
	cmd, err := remoteOf(src).Start(ctx, mysqldStopScript(target.DataDir), nil)
	if err != nil {
		return err
	}
	out, readErr := io.ReadAll(io.LimitReader(cmd, 4<<10))
	waitErr := cmd.Wait()
	_ = cmd.Close()
	if readErr != nil {
		return readErr
	}
	if waitErr != nil {
		return fmt.Errorf("stop the restored server: %w (%s)", waitErr, strings.TrimSpace(string(out)))
	}
	return nil
}

func mysqldStopScript(datadir string) string {
	pid := shellQuote(pidPath(datadir))
	return strings.Join([]string{
		`set -e`,
		"f=" + pid,
		`if [ ! -f "$f" ]; then exit 0; fi`,
		`p=$(cat "$f")`,
		`kill -TERM "$p" 2>/dev/null || true`,
		`i=0`,
		`while [ "$i" -lt 120 ]; do`,
		`  if ! kill -0 "$p" 2>/dev/null; then exit 0; fi`,
		`  sleep 1; i=$((i+1))`,
		`done`,
		`kill -KILL "$p" 2>/dev/null || true`,
	}, "\n") + "\n"
}

func socketPath(datadir string) string { return strings.TrimSuffix(datadir, "/") + "/.dmsx.sock" }
func pidPath(datadir string) string    { return strings.TrimSuffix(datadir, "/") + "/.dmsx.pid" }
func logPath(datadir string) string    { return strings.TrimSuffix(datadir, "/") + "/.dmsx.err" }

// shellQuote wraps text in single quotes so a path with a space, a quote or a
// dollar sign reaches the shell unchanged.
func shellQuote(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}
