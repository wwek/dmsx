package onlineddl

import (
	"fmt"
	"net"
	"os"
	"strings"
	"time"
)

// ReleaseCutover lets a postponed run swap its tables. The command goes to the
// tool's own control socket; the flag file is the fallback, because removing it
// is the other half of the same gate.
func ReleaseCutover(socketFile, postponeFile string) error {
	if socketFile != "" {
		if _, err := sendCommand(socketFile, "unpostpone"); err == nil {
			return nil
		}
	}
	if postponeFile != "" {
		if err := os.Remove(postponeFile); err == nil || os.IsNotExist(err) {
			return nil
		}
	}
	return fmt.Errorf("the migration could not be released: neither the control socket nor the postpone file answered")
}

// StopRun stops a postponed run without cleanup. The ghost table stays behind,
// which is what lets an operator diagnose the run afterwards. The control
// socket is tried first; the panic file is the fallback.
func StopRun(socketFile, panicFile string) error {
	if socketFile != "" {
		if _, err := sendCommand(socketFile, "panic"); err == nil {
			return nil
		}
	}
	if panicFile != "" {
		if err := os.WriteFile(panicFile, []byte("stop without cleanup\n"), 0o600); err == nil {
			return nil
		}
	}
	return fmt.Errorf("the migration could not be stopped: neither the control socket nor the panic file answered")
}

// sendCommand writes one interactive command to the tool's unix socket. The
// socket appears when the tool starts serving, so the dial is retried briefly
// instead of failing on the first attempt.
func sendCommand(socketFile, command string) (string, error) {
	var lastErr error
	for attempt := 0; attempt < 10; attempt++ {
		conn, err := net.DialTimeout("unix", socketFile, 2*time.Second)
		if err == nil {
			return exchange(conn, command)
		}
		lastErr = err
		time.Sleep(100 * time.Millisecond)
	}
	return "", fmt.Errorf("connect to %s: %w", socketFile, lastErr)
}

func exchange(conn net.Conn, command string) (string, error) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte(command + "\n")); err != nil {
		return "", err
	}
	var reply strings.Builder
	buffer := make([]byte, 512)
	for {
		n, err := conn.Read(buffer)
		if n > 0 {
			reply.Write(buffer[:n])
		}
		if err != nil {
			break
		}
		if reply.Len() > 0 {
			break
		}
	}
	if reply.Len() == 0 {
		return "", fmt.Errorf("the tool did not answer %q", command)
	}
	return reply.String(), nil
}
