package filebackup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Snapshot is one entry of `restic snapshots --json`.
type Snapshot struct {
	ID       string    `json:"id"`
	ShortID  string    `json:"short_id"`
	Time     time.Time `json:"time"`
	Paths    []string  `json:"paths"`
	Hostname string    `json:"hostname"`
	Tags     []string  `json:"tags"`
	Summary  *Summary  `json:"summary"`
}

// Snapshots lists the repository, newest last.
func (c *Client) Snapshots(ctx context.Context) ([]Snapshot, error) {
	out, err := c.run(ctx, "snapshots", "--json")
	if err != nil {
		return nil, err
	}
	var rows []Snapshot
	if err := json.Unmarshal([]byte(out.Stdout), &rows); err != nil {
		return nil, fmt.Errorf("read restic snapshots: %w", err)
	}
	return rows, nil
}

// ForgetGroup is one group of `restic forget --json`: the snapshots the
// policy kept and the ones it removed.
type ForgetGroup struct {
	Host   string     `json:"host"`
	Paths  []string   `json:"paths"`
	Keep   []Snapshot `json:"keep"`
	Remove []Snapshot `json:"remove"`
}

// ForgetRequest is one retention decision.
type ForgetRequest struct {
	// Keep is the retention flags, for example --keep-last=3.
	Keep []string
	// Prune removes the data no snapshot references any more. It is the part
	// that gives the space back, and the part that cannot be undone.
	Prune bool
	// DryRun reports what would go without removing anything.
	DryRun bool
}

// Forget applies a retention policy.
func (c *Client) Forget(ctx context.Context, req ForgetRequest) ([]ForgetGroup, error) {
	args := []string{"forget", "--json"}
	args = append(args, req.Keep...)
	if req.DryRun {
		args = append(args, "--dry-run")
	}
	if req.Prune {
		args = append(args, "--prune")
	}
	out, err := c.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	// The forget groups come first; --prune appends its own summary object,
	// which this call does not need.
	decoder := json.NewDecoder(strings.NewReader(out.Stdout))
	var groups []ForgetGroup
	if err := decoder.Decode(&groups); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read restic forget: %w", err)
	}
	return groups, nil
}

// Check verifies the repository. subset is a percentage such as "5%", which
// makes restic read and decrypt that share of the stored data instead of only
// the structure; "" checks the structure alone.
func (c *Client) Check(ctx context.Context, subset string) (string, error) {
	args := []string{"check"}
	if subset != "" {
		args = append(args, "--read-data-subset="+subset)
	}
	out, err := c.run(ctx, args...)
	text := out.Stdout + out.Stderr
	if err != nil {
		return text, err
	}
	return text, nil
}

// RestoreOptions is one restore into a directory.
type RestoreOptions struct {
	Snapshot string
	Target   string
	// Include limits the restore to these paths inside the snapshot.
	Include []string
	// Verify makes restic read every restored file back and compare it with
	// the repository.
	Verify bool
}

// Restore writes a snapshot into Target.
func (c *Client) Restore(ctx context.Context, opts RestoreOptions) (string, error) {
	args := []string{"restore", opts.Snapshot, "--target", opts.Target}
	for _, path := range opts.Include {
		args = append(args, "--include", path)
	}
	if opts.Verify {
		args = append(args, "--verify")
	}
	out, err := c.run(ctx, args...)
	if err != nil {
		return out.Stdout + out.Stderr, err
	}
	return out.Stdout + out.Stderr, nil
}

// Diff reports what changed between two snapshots. An unchanged tree gives the
// "Added: 0 B" line with no file lines.
func (c *Client) Diff(ctx context.Context, from, to string) (string, error) {
	out, err := c.run(ctx, "diff", from, to)
	if err != nil {
		return out.Stdout + out.Stderr, err
	}
	return out.Stdout, nil
}
