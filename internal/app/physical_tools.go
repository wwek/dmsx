package app

import (
	"context"
	"fmt"

	"dmsx/internal/engine"
)

// PhysicalTool is what dmsx knows about the tool a physical backup needs, for
// one connection. The mode is optional: a host without the tool keeps logical
// backups, and the console says why the other mode is not offered instead of
// letting a run fail later.
type PhysicalTool struct {
	Engine    string `json:"engine"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	Tool      string `json:"tool,omitempty"`
	Server    string `json:"server,omitempty"`
}

// PhysicalTools probes the connection's host for the physical tool.
func (a *App) PhysicalTools(ctx context.Context, databaseID string) (PhysicalTool, error) {
	db, err := a.database(ctx, databaseID)
	if err != nil {
		return PhysicalTool{}, err
	}
	return a.physicalTools(ctx, db)
}

func (a *App) physicalTools(ctx context.Context, db Database) (PhysicalTool, error) {
	out := PhysicalTool{Engine: db.Engine}
	switch db.Engine {
	case engine.MySQL:
		probe, err := engine.ProbeXtrabackup(ctx, a.physicalSource(db))
		if err != nil {
			return PhysicalTool{}, fmt.Errorf("cannot reach %s to look for xtrabackup: %w", db.Host, err)
		}
		out.Available = probe.Available
		out.Reason = probe.Reason
		out.Tool = probe.Tool
		out.Server = probe.Server
	case engine.PostgreSQL:
		// pg_basebackup ships with the client tools, so its presence on the
		// dmsx host is the whole answer.
		if err := engine.LookupTool("pg_basebackup"); err != nil {
			out.Reason = err.Error()
			return out, nil
		}
		out.Available = true
	default:
		out.Reason = "physical backup runs for MySQL and PostgreSQL only; this connection uses a logical dump"
	}
	return out, nil
}

// physicalSource is the source a physical run would use: the tools run on the
// database host when the connection has SSH settings, and here otherwise.
func (a *App) physicalSource(db Database) engine.Source {
	src := engine.Source{
		Engine:   db.Engine,
		Host:     db.Host,
		Port:     db.Port,
		User:     db.Username,
		Password: db.Password,
		Database: db.Database,
		Version:  db.Version,
		Physical: true,
	}
	if db.SSH != nil && db.SSH.Host != "" {
		src.Remote = sshRemote{spec: tunnelSpec(*db.SSH)}
		src.RemoteUser = db.SSH.User
	}
	return src
}
