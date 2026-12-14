package engine

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

// scriptedRemote answers each Start with the next prepared command.
type scriptedRemote struct {
	calls   []string
	stdins  []string
	replies []scriptedReply
}

type scriptedReply struct {
	out  string
	err  string
	fail bool
}

func (r *scriptedRemote) Start(_ context.Context, line string, stdin io.Reader) (Command, error) {
	r.calls = append(r.calls, line)
	text := ""
	if stdin != nil {
		body, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		text = string(body)
	}
	r.stdins = append(r.stdins, text)
	reply := scriptedReply{}
	if len(r.replies) > 0 {
		reply = r.replies[0]
		r.replies = r.replies[1:]
	}
	return &scriptedCommand{out: strings.NewReader(reply.out), stderr: reply.err, fail: reply.fail}, nil
}

type scriptedCommand struct {
	out    io.Reader
	stderr string
	fail   bool
}

func (c *scriptedCommand) Read(p []byte) (int, error) { return c.out.Read(p) }
func (c *scriptedCommand) Close() error               { return nil }
func (c *scriptedCommand) Stderr() string             { return c.stderr }
func (c *scriptedCommand) Wait() error {
	if c.fail {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func TestDumpMySQLPhysicalStreamsAndKeepsThePasswordOffTheLine(t *testing.T) {
	previous := physicalServerPaths
	physicalServerPaths = func(context.Context, Source) (string, string, error) {
		return "/var/lib/mysql", "/var/lib/mysql/mysql.sock", nil
	}
	defer func() { physicalServerPaths = previous }()

	remote := &scriptedRemote{replies: []scriptedReply{
		{err: "xtrabackup version 8.4.0-8 based on MySQL server 8.4.0 Linux (x86_64)"},
		{out: "xbstream-bytes"},
	}}
	var out bytes.Buffer
	format, err := dumpMySQLPhysical(context.Background(), Source{
		Engine: MySQL, User: "backup", Password: "s3cret", Version: "8.4.2", Remote: remote,
	}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if format.Name != MySQLPhysicalFormat || !format.CompressInPipeline {
		t.Fatalf("format is %+v, want the xbstream format compressed in the pipeline", format)
	}
	if out.String() != "xbstream-bytes" {
		t.Fatalf("stream is %q, want the tool's stdout", out.String())
	}
	if len(remote.calls) != 2 {
		t.Fatalf("ran %d commands, want a version check and the backup", len(remote.calls))
	}
	backup := remote.calls[1]
	if strings.Contains(backup, "s3cret") {
		t.Fatalf("the login is on the command line:\n%s", backup)
	}
	if !strings.Contains(backup, "--stream=xbstream") || !strings.Contains(backup, "--backup") {
		t.Fatalf("the backup command does not stream:\n%s", backup)
	}
	if !strings.Contains(backup, "'/var/lib/mysql'") {
		t.Fatalf("the data directory is not quoted into the command:\n%s", backup)
	}
	if !strings.Contains(backup, "trap") {
		t.Fatalf("the remote command leaves its temporary directory behind:\n%s", backup)
	}
	login := remote.stdins[1]
	if !strings.Contains(login, "password=\"s3cret\"") || !strings.Contains(login, "socket=/var/lib/mysql/mysql.sock") {
		t.Fatalf("the login sent on stdin is %q", login)
	}
}

func TestDumpMySQLPhysicalRefusesAMismatchedTool(t *testing.T) {
	previous := physicalServerPaths
	physicalServerPaths = func(context.Context, Source) (string, string, error) {
		return "/var/lib/mysql", "", nil
	}
	defer func() { physicalServerPaths = previous }()

	remote := &scriptedRemote{replies: []scriptedReply{
		{err: "xtrabackup version 8.0.35-31 based on MySQL server 8.0.35 Linux (x86_64)"},
	}}
	_, err := dumpMySQLPhysical(context.Background(), Source{
		Engine: MySQL, User: "backup", Version: "8.4.2", Remote: remote,
	}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "8.0") || !strings.Contains(err.Error(), "8.4") {
		t.Fatalf("want a series mismatch error, got %v", err)
	}
}

func TestParseXtrabackupVersion(t *testing.T) {
	cases := map[string]string{
		"xtrabackup version 8.4.0-8 based on MySQL server 8.4.0 Linux (x86_64) (revision id: abc)": "8.4",
		"xtrabackup version 8.0.35-31 based on MySQL server 8.0.35":                                "8.0",
		"no version here": "",
		"":                "",
	}
	for text, want := range cases {
		if got := parseXtrabackupVersion(text); got != want {
			t.Errorf("parseXtrabackupVersion(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestSeriesOf(t *testing.T) {
	cases := map[string]string{
		"8.4":     "8.4",
		"8.4.2":   "8.4",
		"8.4.2-2": "8.4",
		"10.11.6": "10.11",
		"8":       "",
		"garbage": "",
		"":        "",
	}
	for version, want := range cases {
		if got := seriesOf(version); got != want {
			t.Errorf("seriesOf(%q) = %q, want %q", version, got, want)
		}
	}
}

func TestShellQuoteKeepsAPathInOnePiece(t *testing.T) {
	if got := shellQuote("/var/lib/mysql"); got != "'/var/lib/mysql'" {
		t.Fatalf("shellQuote = %q", got)
	}
	if got := shellQuote("/data/it's here"); got != `'/data/it'\''s here'` {
		t.Fatalf("shellQuote with a quote = %q", got)
	}
}

func TestUnpackScriptRefusesADirectoryWithContent(t *testing.T) {
	script := unpackMySQLScript(Source{}, "/restore/qa")
	if strings.Contains(script, "rm -rf") {
		t.Fatalf("the restore deletes something:\n%s", script)
	}
	if !strings.Contains(script, "target data directory is not empty") {
		t.Fatalf("the restore would write into a used directory:\n%s", script)
	}
	if !strings.Contains(script, "xbstream -x -C '/restore/qa'") {
		t.Fatalf("the restore does not unpack into the target:\n%s", script)
	}
	if !strings.Contains(script, "xtrabackup --prepare --target-dir='/restore/qa'") {
		t.Fatalf("the restore does not prepare the copy:\n%s", script)
	}
}

func TestPhysicalTargetChecksTheDirectory(t *testing.T) {
	if _, err := (Source{}).PhysicalTarget(); err == nil {
		t.Fatal("a restore without a data directory was accepted")
	}
	if _, err := (Source{Restore: &PhysicalRestore{DataDir: "relative/dir"}}).PhysicalTarget(); err == nil {
		t.Fatal("a relative data directory was accepted")
	}
	long := "/" + strings.Repeat("d", 120)
	if _, err := (Source{Restore: &PhysicalRestore{DataDir: long}}).PhysicalTarget(); err == nil {
		t.Fatal("a data directory too long for a unix socket was accepted")
	}
	target, err := (Source{Restore: &PhysicalRestore{DataDir: "/restore/qa/", Port: 3307}}).PhysicalTarget()
	if err != nil {
		t.Fatal(err)
	}
	if target.DataDir != "/restore/qa" || target.Port != 3307 {
		t.Fatalf("target is %+v", target)
	}
}

func TestMySQLPhysicalRestoreGoesThroughTheStream(t *testing.T) {
	previous := physicalServerPaths
	physicalServerPaths = func(context.Context, Source) (string, string, error) {
		return "/var/lib/mysql", "", nil
	}
	defer func() { physicalServerPaths = previous }()

	remote := &scriptedRemote{replies: []scriptedReply{{out: "prepared"}}}
	src := Source{
		Engine:  MySQL,
		Version: "8.4",
		Remote:  remote,
		Restore: &PhysicalRestore{DataDir: "/restore/qa"},
	}
	if err := UnpackMySQLPhysical(context.Background(), src, strings.NewReader("archive")); err != nil {
		t.Fatal(err)
	}
	if len(remote.stdins) != 1 || remote.stdins[0] != "archive" {
		t.Fatalf("the stored stream did not reach the tool: %q", remote.stdins)
	}
}

func TestMariaDBPhysicalIsRefused(t *testing.T) {
	_, err := Dump(context.Background(), Source{Engine: MariaDB, Physical: true}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "mariabackup") {
		t.Fatalf("want a refusal that names mariabackup, got %v", err)
	}
}

// The paths that describe the backup come from the server itself, so the
// statement has to run where the server is, not on the machine running dmsx.
func TestPhysicalServerPathsAreReadOnTheDatabaseHost(t *testing.T) {
	remote := &scriptedRemote{replies: []scriptedReply{{
		out: "/var/lib/mysql\t/var/run/mysqld/mysqld.sock\n",
	}}}
	src := Source{
		Engine:   MySQL,
		Host:     "127.0.0.1",
		Port:     3306,
		User:     "root",
		Password: "s3cr3t",
		Remote:   remote,
	}
	datadir, socket, err := physicalMySQLServer(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if datadir != "/var/lib/mysql" || socket != "/var/run/mysqld/mysqld.sock" {
		t.Fatalf("paths are %q and %q", datadir, socket)
	}
	if len(remote.calls) != 1 {
		t.Fatalf("want one command on the host, got %d", len(remote.calls))
	}
	if !strings.Contains(remote.calls[0], "SELECT @@datadir, @@socket") {
		t.Fatalf("the host was asked %q", remote.calls[0])
	}
	if strings.Contains(remote.calls[0], "s3cr3t") {
		t.Fatal("the password reached the command line on the database host")
	}
	if len(remote.stdins) != 1 || remote.stdins[0] != myCNFText(src, false) {
		t.Fatalf("the login did not travel on stdin: %q", remote.stdins)
	}
}

// The mode is optional, so a host without the tool and a host with the wrong
// series have to read differently: one says what to install, the other says
// which release to install.
func TestXtrabackupProbeSeparatesAMissingToolFromAnotherSeries(t *testing.T) {
	cases := []struct {
		name      string
		output    string
		runErr    error
		server    string
		available bool
		reason    string
		tool      string
	}{
		{
			name:   "missing",
			output: "sh: 1: xtrabackup: not found\n",
			runErr: io.ErrUnexpectedEOF,
			server: "8.4.13",
			reason: "not installed",
		},
		{
			name:   "another series",
			output: "xtrabackup version 8.0.35-34 based on MySQL server 8.0.35 Linux (x86_64)\n",
			server: "8.4.13",
			reason: "xtrabackup 8.0 but the server is 8.4.13",
			tool:   "8.0",
		},
		{
			name:      "matching",
			output:    "xtrabackup version 8.4.0-8 based on MySQL server 8.4.0 Linux (aarch64)\n",
			server:    "8.4.13",
			available: true,
			tool:      "8.4",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			probe := readXtrabackupVersion(c.output, c.runErr, c.server)
			if probe.Available != c.available {
				t.Fatalf("available is %v, want %v (reason %q)", probe.Available, c.available, probe.Reason)
			}
			if !strings.Contains(probe.Reason, c.reason) {
				t.Fatalf("reason is %q, want it to carry %q", probe.Reason, c.reason)
			}
			if probe.Tool != c.tool {
				t.Fatalf("tool is %q, want %q", probe.Tool, c.tool)
			}
			if probe.Server != "8.4" {
				t.Fatalf("server series is %q", probe.Server)
			}
		})
	}
}
