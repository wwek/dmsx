package app

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"

	"dmsx/internal/engine"
	"dmsx/internal/tunnel"
)

func dialSSH(ctx context.Context, spec SSH, targetHost string, targetPort int) (string, error) {
	return tunnel.Start(ctx, tunnelSpec(spec), targetHost, targetPort)
}

func tunnelSpec(spec SSH) tunnel.Spec {
	return tunnel.Spec{
		Host:     spec.Host,
		Port:     spec.Port,
		User:     spec.User,
		Password: spec.Password,
		Key:      spec.Key,
	}
}

// sshRemote runs the physical tools on the database host. Their stdout is the
// backup stream, so nothing is staged on the dmsx host.
type sshRemote struct{ spec tunnel.Spec }

func (r sshRemote) Start(ctx context.Context, line string, stdin io.Reader) (engine.Command, error) {
	return tunnel.Exec(ctx, r.spec, line, stdin)
}

func splitAddr(addr string) (string, int, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return "", 0, fmt.Errorf("local port: %w", err)
	}
	return host, n, nil
}
