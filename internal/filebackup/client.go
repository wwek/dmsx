package filebackup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"dmsx/internal/scratch"
)

// Client runs one restic repository: the binary, the repository location, the
// repository password, the credentials the backend reads from its
// environment, and the cache directory.
//
// The password reaches restic through RESTIC_PASSWORD_FILE pointing at a file
// only its owner can read, created for one call and removed after it. It never
// appears in an argument, so `ps` cannot show it.
type Client struct {
	Bin        string
	Repository string
	Password   string
	Env        []string
	CacheDir   string
	// CacheMaxBytes caps the cache directory. 0 means no cap.
	CacheMaxBytes int64
	// NoCache keeps restic out of the cache directory for this client's calls.
	// A backup sets it: reading the source and writing the repository needs no
	// cache, so the data directory does not grow during one.
	NoCache bool
	// InsecureTLS accepts a backend certificate that is not trusted.
	InsecureTLS bool
}

// Output is what one restic call said and how it ended.
type Output struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// FatalError is a restic call that failed. ExitCode is the number restic
// returned, which is 1 for a fatal error, 3 for a backup that could not read
// some source files, and 130 for one interrupted by a signal.
type FatalError struct {
	Command  string
	ExitCode int
	Stderr   string
	// Cause is what the process call itself said, for a binary that could not
	// be started.
	Cause string
}

func (e *FatalError) Error() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "restic %s exited %d", e.Command, e.ExitCode)
	text := strings.TrimSpace(e.Stderr)
	if text == "" {
		text = strings.TrimSpace(e.Cause)
	}
	if text != "" {
		sb.WriteString(": ")
		sb.WriteString(tail(text, 800))
	}
	return sb.String()
}

func tail(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[len(text)-limit:]
}

// start prepares one call. The returned cleanup removes the password file and
// trims the cache; it must run after the command finished.
func (c *Client) start(ctx context.Context, args ...string) (*exec.Cmd, func(), error) {
	bin := c.Bin
	if bin == "" {
		found, err := binary()
		if err != nil {
			return nil, func() {}, err
		}
		bin = found
	}
	dir, cleanup, err := scratch.Dir("restic")
	if err != nil {
		return nil, func() {}, err
	}
	passwordFile := filepath.Join(dir, "password")
	if err := os.WriteFile(passwordFile, []byte(c.Password+"\n"), 0o600); err != nil {
		cleanup()
		return nil, func() {}, err
	}
	env := append(os.Environ(),
		"RESTIC_REPOSITORY="+c.Repository,
		"RESTIC_PASSWORD_FILE="+passwordFile,
		"RESTIC_CACHE_DIR="+c.CacheDir,
		// restic asks for a password on the terminal when the file is unreadable,
		// and there is no terminal here.
		"TERM=dumb",
	)
	env = append(env, c.Env...)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	done := func() {
		cleanup()
		_ = TrimCache(c.CacheDir, c.CacheMaxBytes)
	}
	return cmd, done, nil
}

// run executes one call and keeps its output.
func (c *Client) run(ctx context.Context, args ...string) (Output, error) {
	cmd, done, err := c.start(ctx, c.globalArgs(args)...)
	if err != nil {
		return Output{}, err
	}
	defer done()
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	exit := exitCodeOf(cmd, err)
	out := Output{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: exit}
	if err != nil {
		return out, &FatalError{Command: args[0], ExitCode: exit, Stderr: stderr.String(), Cause: err.Error()}
	}
	return out, nil
}

// stream executes one call and hands its standard output to consume while it
// runs, which is how the backup progress arrives.
func (c *Client) stream(ctx context.Context, stdin io.Reader, consume func(io.Reader) error, args ...string) (Output, error) {
	cmd, done, err := c.start(ctx, c.globalArgs(args)...)
	if err != nil {
		return Output{}, err
	}
	defer done()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Output{}, err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	cmd.Stdin = stdin
	if err := cmd.Start(); err != nil {
		return Output{}, err
	}
	readErr := consume(stdout)
	// Drain what the reader left, so restic is not blocked on a full pipe.
	_, _ = io.Copy(io.Discard, stdout)
	exit, waitErr := wait(cmd)
	out := Output{Stderr: stderr.String(), ExitCode: exit}
	if readErr != nil {
		_ = kill(cmd)
		return out, readErr
	}
	if waitErr != nil {
		return out, &FatalError{Command: args[0], ExitCode: exit, Stderr: stderr.String()}
	}
	return out, nil
}

// globalArgs puts the flags that apply to every call in front of the command.
func (c *Client) globalArgs(args []string) []string {
	var out []string
	if c.NoCache {
		out = append(out, "--no-cache")
	}
	if c.InsecureTLS {
		out = append(out, "--insecure-tls")
	}
	return append(out, args...)
}

func wait(cmd *exec.Cmd) (int, error) {
	err := cmd.Wait()
	return exitCodeOf(cmd, err), err
}

// exitCodeOf is the number restic returned, or -1 when the process never ran.
func exitCodeOf(cmd *exec.Cmd, err error) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	if cmd.ProcessState != nil {
		return cmd.ProcessState.ExitCode()
	}
	return -1
}

func kill(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

// Init creates the repository. It is safe to call when the repository already
// exists: the caller checks first.
func (c *Client) Init(ctx context.Context) error {
	out, err := c.run(ctx, "init", "--json")
	if err != nil {
		return fmt.Errorf("restic init: %w (%s)", err, tail(strings.TrimSpace(out.Stdout), 300))
	}
	return nil
}

// Exists reports whether the repository can be opened without being changed.
// restic exits 10 for a repository that is not there.
func (c *Client) Exists(ctx context.Context) (bool, error) {
	_, err := c.run(ctx, "cat", "config")
	if err == nil {
		return true, nil
	}
	var fatal *FatalError
	if errors.As(err, &fatal) && fatal.ExitCode == 10 {
		return false, nil
	}
	return false, err
}
