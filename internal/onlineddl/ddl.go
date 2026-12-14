// Package onlineddl shells out to gh-ost, or pt-online-schema-change when asked.
// The tools create the ghost table, copy in chunks, tail the binlog and rename.
// This package parses their stdout into progress events, holds the cut-over
// back until the operator releases it, and does not reimplement the binlog
// applier.
package onlineddl

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

type Request struct {
	Host      string
	Port      int
	User      string
	Password  string
	Database  string
	Statement string
	Tool      string
	Execute   bool
	ChunkSize int
	// SkipPortValidation drops gh-ost's check that the port it connected on
	// is the port the server reports. The check cannot hold behind a port
	// mapping, a proxy or a tunnel.
	SkipPortValidation bool
	// ReplicaServerID identifies this run's binlog connection. Two migrations
	// that run at the same time must not share one.
	ReplicaServerID uint32
	// Postpone stops the run after the copy, before the tables are swapped.
	// The swap happens only when Hooks.Awaited answers Release.
	Postpone bool
	Hooks    Hooks
}

// Hooks carries the two callbacks a run needs. Line is called for every line
// the tool writes; Awaited is called once, on a goroutine of its own, when the
// copy is done and the cut-over is waiting.
type Hooks struct {
	Line    func(string)
	Awaited func(ctx context.Context, state AwaitState) Decision
}

// AwaitState is what the waiting run tells its operator: which tables exist
// now, and the two files that release or stop it.
type AwaitState struct {
	Database     string `json:"database"`
	Table        string `json:"table"`
	GhostTable   string `json:"ghostTable"`
	OldTable     string `json:"oldTable"`
	SocketFile   string `json:"-"`
	PostponeFile string `json:"-"`
}

// Decision is the operator's answer to a waiting cut-over.
type Decision struct {
	Release bool
	Stop    bool
	Reason  string
}

type Progress struct {
	Copied  int64   `json:"copied"`
	Total   int64   `json:"total"`
	Percent float64 `json:"percent"`
	ETA     string  `json:"eta"`
	Line    string  `json:"line"`
}

type Event struct {
	Kind     string   `json:"kind"`
	Line     string   `json:"line,omitempty"`
	Progress Progress `json:"progress,omitempty"`
	Status   string   `json:"status,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// Result says how the run ended. Awaited and Released tell the caller whether
// the tables were swapped by an operator's decision; Stopped says the run was
// stopped without cleanup, which leaves the ghost table behind on purpose.
type Result struct {
	Awaited  bool
	Released bool
	Stopped  bool
	CutOver  bool
}

// Names of the tables a tool leaves around a migration. gh-ost uses the same
// shape for all three, which is why a leftover is recognisable.
func GhostTable(table string) string     { return "_" + table + "_gho" }
func OldTable(table string) string       { return "_" + table + "_del" }
func ChangelogTable(table string) string { return "_" + table + "_ghc" }

// Leftovers are the tables a previous run of this table would have left. A new
// run refuses to start while any of them exists: the old table is the only
// material a rollback has, and gh-ost stops on a leftover ghost table anyway.
func Leftovers(table string) []string {
	return []string{GhostTable(table), OldTable(table), ChangelogTable(table)}
}

var (
	alterPattern = regexp.MustCompile(`(?is)^\s*alter\s+table\s+(?:` + "`?" + `([A-Za-z0-9_]+)` + "`?" + `\s*\.\s*)?` + "`?" + `([A-Za-z0-9_]+)` + "`?" + `\s+(.+)$`)
	copyPattern  = regexp.MustCompile(`Copy:\s*(\d+)\s*/\s*(\d+)\s+([\d.]+)%`)
	etaPattern   = regexp.MustCompile(`ETA:\s*(\S+)`)
	ptPattern    = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)%\s+(\S+)\s+remain`)
)

func ParseAlter(statement string) (database, table, body string, err error) {
	if strings.Contains(statement, ";") {
		return "", "", "", fmt.Errorf("submit one ALTER TABLE statement")
	}
	match := alterPattern.FindStringSubmatch(strings.TrimSpace(statement))
	if match == nil {
		return "", "", "", fmt.Errorf("expected ALTER TABLE <table> ...")
	}
	body = strings.TrimSpace(match[3])
	if body == "" {
		return "", "", "", fmt.Errorf("ALTER TABLE is missing its change")
	}
	return match[1], match[2], body, nil
}

func ParseLine(line string) (Progress, bool) {
	if match := copyPattern.FindStringSubmatch(line); match != nil {
		copied, _ := strconv.ParseInt(match[1], 10, 64)
		total, _ := strconv.ParseInt(match[2], 10, 64)
		percent, _ := strconv.ParseFloat(match[3], 64)
		eta := ""
		if etaMatch := etaPattern.FindStringSubmatch(line); etaMatch != nil {
			eta = etaMatch[1]
		}
		return Progress{Copied: copied, Total: total, Percent: percent, ETA: eta, Line: line}, true
	}
	if match := ptPattern.FindStringSubmatch(line); match != nil {
		percent, _ := strconv.ParseFloat(match[1], 64)
		return Progress{Percent: percent, ETA: match[2], Line: line}, true
	}
	return Progress{}, false
}

// awaitingCutOver reports whether a line says the copy is done and the swap is
// being held back. gh-ost prints the state in every status line once the
// postpone file keeps it waiting.
func awaitingCutOver(line string) bool {
	return strings.Contains(line, "postponing cut-over") || strings.Contains(line, "Waiting for cut-over")
}

// Run starts the tool and calls the hooks for every output line. The password
// is written to a mode-600 defaults file and is not put in argv.
func Run(ctx context.Context, req Request) (Result, error) {
	database, table, body, err := ParseAlter(req.Statement)
	if err != nil {
		return Result{}, err
	}
	if database == "" {
		database = req.Database
	}
	if req.ChunkSize <= 0 {
		req.ChunkSize = 1000
	}
	tool := req.Tool
	if tool == "" {
		tool = "gh-ost"
	}
	cnf, err := writeConf(req)
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(cnf.dir)

	var bin string
	var args []string
	socketFile := ""
	panicFile := ""
	postponeFile := ""
	switch tool {
	case "pt-osc", "pt-online-schema-change":
		bin = "pt-online-schema-change"
		args = ptArgs(req, database, table, body, cnf.path)
	default:
		bin = "gh-ost"
		dir, err := os.MkdirTemp("", "dmsx-ghost-*")
		if err != nil {
			return Result{}, err
		}
		defer os.RemoveAll(dir)
		socketFile = filepath.Join(dir, "ghost.sock")
		panicFile = filepath.Join(dir, "ghost.panic")
		if req.Postpone {
			postponeFile = filepath.Join(dir, "cutover.flag")
			// gh-ost expects the file to exist when the flag names it, or to be
			// able to create it. Writing it here is the first choice.
			if err := os.WriteFile(postponeFile, []byte("held until the operator releases it\n"), 0o600); err != nil {
				return Result{}, err
			}
		}
		args = ghOstArgs(req, database, table, body, cnf.path, socketFile, panicFile, postponeFile)
	}
	path, err := resolveTool(bin)
	if err != nil {
		return Result{}, err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	// The tool writes to its standard output and to its error output, and
	// both go into one pipe. One reader then hands the lines to the caller
	// one after the other, so the caller does not have to guard what it
	// does with them.
	reader, writer, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	defer reader.Close()
	cmd.Stdout = writer
	cmd.Stderr = writer
	if err := cmd.Start(); err != nil {
		writer.Close()
		return Result{}, err
	}
	// The tool holds its own end of the pipe. This end is closed so that the
	// reader sees the end of the output when the tool is done.
	writer.Close()

	// The waiting run is answered on its own goroutine, so this reader keeps
	// draining the pipe while an operator decides. A blocked reader would stop
	// gh-ost's status printer and could hold up the swap it is waiting for.
	awaitCtx, cancelAwait := context.WithCancel(ctx)
	defer cancelAwait()
	var state Result
	var stateMu sync.Mutex
	var awaitOnce sync.Once
	awaitDone := make(chan struct{})
	awaitStarted := false
	announce := func() {
		awaitOnce.Do(func() {
			awaitStarted = true
			stateMu.Lock()
			state.Awaited = true
			stateMu.Unlock()
			go func() {
				defer close(awaitDone)
				decision := Decision{Stop: true, Reason: "no operator answered the cut-over"}
				if req.Hooks.Awaited != nil {
					decision = req.Hooks.Awaited(awaitCtx, AwaitState{
						Database: database, Table: table,
						GhostTable: GhostTable(table), OldTable: OldTable(table),
						SocketFile: socketFile, PostponeFile: postponeFile,
					})
				}
				switch {
				case decision.Release:
					if releaseErr := ReleaseCutover(socketFile, postponeFile); releaseErr != nil {
						return
					}
					stateMu.Lock()
					state.Released = true
					stateMu.Unlock()
				case decision.Stop:
					if stopErr := StopRun(socketFile, panicFile); stopErr != nil {
						return
					}
					stateMu.Lock()
					state.Stopped = true
					stateMu.Unlock()
				}
			}()
		})
	}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if req.Hooks.Line != nil {
			req.Hooks.Line(line)
		}
		if req.Postpone && awaitingCutOver(line) {
			announce()
		}
	}
	waitErr := cmd.Wait()
	// The tool stopped. Whoever is still deciding is told, so no goroutine is
	// left waiting for an operator after the run is over.
	cancelAwait()
	if awaitStarted {
		select {
		case <-awaitDone:
		case <-ctx.Done():
		}
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	state.CutOver = state.Released && waitErr == nil
	return state, waitErr
}

// ghOstArgs are the arguments for one gh-ost run. The old table and the
// checkpoint are not dropped, the cut-over waits for the operator, and the
// password stays in the defaults file that the --conf path names.
func ghOstArgs(req Request, database, table, body, confPath, socketFile, panicFile, postponeFile string) []string {
	args := []string{
		"--conf=" + confPath,
		"--host=" + req.Host,
		"--port=" + strconv.Itoa(req.Port),
		"--database=" + database,
		"--table=" + table,
		"--alter=" + body,
		"--chunk-size=" + strconv.Itoa(req.ChunkSize),
		"--exact-rowcount",
		"--concurrent-rowcount",
		"--allow-on-master",
		"--assume-rbr",
		"--serve-socket-file=" + socketFile,
		"--panic-flag-file=" + panicFile,
		"--verbose",
	}
	if req.ReplicaServerID != 0 {
		args = append(args, "--replica-server-id="+strconv.FormatUint(uint64(req.ReplicaServerID), 10))
	}
	if postponeFile != "" {
		args = append(args, "--postpone-cut-over-flag-file="+postponeFile)
	}
	if req.Execute {
		args = append(args, "--execute")
	}
	if req.SkipPortValidation {
		args = append(args, "--skip-port-validation")
	}
	return args
}

// ptArgs are the arguments for one pt-online-schema-change run. The tool has
// no port validation of its own, so there is nothing to skip. It drops the old
// table by default, which would remove the only material a rollback has, so
// that default is turned off here.
func ptArgs(req Request, database, table, body, confPath string) []string {
	args := []string{
		"--alter", body,
		"--chunk-size", strconv.Itoa(req.ChunkSize),
		"--progress", "time,5",
		"--nocheck-replication-filters",
		"--no-drop-old-table",
		// The tool finds replicas itself and refuses to run when the delay is
		// unknown. dmsx runs on the server it was given, so the search is off.
		"--recursion-method=none",
		fmt.Sprintf("--defaults-file=%s", confPath),
		fmt.Sprintf("h=%s,P=%d,D=%s,t=%s", req.Host, req.Port, database, table),
	}
	if req.Execute {
		return append([]string{"--execute"}, args...)
	}
	return append([]string{"--dry-run"}, args...)
}

type confFile struct{ dir, path string }

func writeConf(req Request) (*confFile, error) {
	dir, err := os.MkdirTemp("", "dmsx-ddl-*")
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	password := strings.ReplaceAll(req.Password, `\`, `\\`)
	password = strings.ReplaceAll(password, `"`, `\"`)
	body := fmt.Sprintf("[client]\nuser=%s\npassword=\"%s\"\nhost=%s\nport=%d\n", req.User, password, req.Host, req.Port)
	path := filepath.Join(dir, "client.cnf")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return &confFile{dir: dir, path: path}, nil
}
