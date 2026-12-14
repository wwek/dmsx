package tunnel

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// Command is one shell command running on the far side of the connection.
// The physical backup tools read and write the database host's own files, so
// they run there and their stdout is the stream dmsx stores.
type Command struct {
	session *ssh.Session
	stdout  io.Reader
	client  *ssh.Client
	stderr  *tail
	once    sync.Once
}

// Exec starts line with the remote user's shell. stdin, when set, is copied to
// the command before the caller reads stdout. Read stdout to EOF and then call
// Wait; Close releases the connection and must be called exactly once.
func Exec(ctx context.Context, spec Spec, line string, stdin io.Reader) (*Command, error) {
	client, err := dial(spec)
	if err != nil {
		return nil, err
	}
	session, err := client.NewSession()
	if err != nil {
		client.Close()
		return nil, err
	}
	// The line runs under a shell so the command can open a temporary
	// directory, feed the option file in and clean both up on exit.
	stdout, err := session.StdoutPipe()
	if err != nil {
		session.Close()
		client.Close()
		return nil, err
	}
	stderr := &tail{max: 32 << 10}
	session.Stderr = stderr
	if stdin != nil {
		session.Stdin = stdin
	}
	if err := session.Start(line); err != nil {
		session.Close()
		client.Close()
		return nil, fmt.Errorf("start remote command: %w", err)
	}
	cmd := &Command{session: session, stdout: stdout, client: client, stderr: stderr}
	// A cancelled backup closes the connection instead of waiting for the
	// remote command to finish on its own.
	go func() {
		<-ctx.Done()
		cmd.Close()
	}()
	return cmd, nil
}

func (c *Command) Read(p []byte) (int, error) { return c.stdout.Read(p) }

// Wait reports the remote exit status. Read stdout first: an unread channel
// window stops the remote command and Wait then never returns.
func (c *Command) Wait() error {
	err := c.session.Wait()
	if err != nil {
		return fmt.Errorf("%w: %s", err, text(c.stderr))
	}
	return nil
}

func (c *Command) Stderr() string { return text(c.stderr) }

// Close ends the session, which sends the remote command a hangup and closes
// both pipes. It is safe to call from a cancellation goroutine and again by
// the caller.
func (c *Command) Close() error {
	c.once.Do(func() {
		if c.session != nil {
			_ = c.session.Signal(ssh.SIGTERM)
			_ = c.session.Close()
		}
		if c.client != nil {
			_ = c.client.Close()
		}
	})
	return nil
}

func text(t *tail) string {
	if t == nil {
		return ""
	}
	return t.String()
}

func dial(spec Spec) (*ssh.Client, error) {
	if spec.Port == 0 {
		spec.Port = 22
	}
	var auth []ssh.AuthMethod
	if spec.Key != "" {
		signer, err := ssh.ParsePrivateKey([]byte(spec.Key))
		if err != nil {
			return nil, fmt.Errorf("ssh key: %w", err)
		}
		auth = append(auth, ssh.PublicKeys(signer))
	}
	if spec.Password != "" {
		auth = append(auth, ssh.Password(spec.Password))
	}
	if len(auth) == 0 {
		return nil, fmt.Errorf("ssh password or key is required")
	}
	return ssh.Dial("tcp", fmt.Sprint(spec.Host)+":"+fmt.Sprint(spec.Port), &ssh.ClientConfig{
		User:            spec.User,
		Auth:            auth,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         15 * time.Second,
	})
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
