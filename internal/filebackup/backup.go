package filebackup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Progress is one status message of `restic backup --json`.
type Progress struct {
	PercentDone float64
	FilesDone   int64
	TotalFiles  int64
	BytesDone   int64
	TotalBytes  int64
	Current     []string
}

// Summary is the last message of a backup: what restic read and what it added
// to the repository. Added is the part that was not there before, which is
// what makes a second run of an unchanged tree add nothing.
type Summary struct {
	SnapshotID          string  `json:"snapshot_id"`
	FilesNew            int64   `json:"files_new"`
	FilesChanged        int64   `json:"files_changed"`
	FilesUnmodified     int64   `json:"files_unmodified"`
	DirsNew             int64   `json:"dirs_new"`
	DirsChanged         int64   `json:"dirs_changed"`
	DataAdded           int64   `json:"data_added"`
	DataAddedPacked     int64   `json:"data_added_packed"`
	TotalFilesProcessed int64   `json:"total_files_processed"`
	TotalBytesProcessed int64   `json:"total_bytes_processed"`
	TotalDuration       float64 `json:"total_duration"`
	BackupStart         string  `json:"backup_start"`
	BackupEnd           string  `json:"backup_end"`
}

// Result is what one backup did.
type Result struct {
	Summary Summary
	// Partial is set when restic exited 3: the snapshot exists, and some source
	// files could not be read. The errors name them.
	Partial    bool
	FileErrors []string
	ExitCode   int
}

// message is one line of `restic backup --json`. The message types are
// status, error, verbose_status, summary and exit_error; the fields of all of
// them live in this one struct because the type field says which are set.
type message struct {
	MessageType string   `json:"message_type"`
	PercentDone float64  `json:"percent_done"`
	TotalFiles  int64    `json:"total_files"`
	FilesDone   int64    `json:"files_done"`
	TotalBytes  int64    `json:"total_bytes"`
	BytesDone   int64    `json:"bytes_done"`
	Current     []string `json:"current_files"`

	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Item    string `json:"item"`
	During  string `json:"during"`
	Code    int    `json:"code"`
	Message string `json:"message"`

	SnapshotID          string  `json:"snapshot_id"`
	FilesNew            int64   `json:"files_new"`
	FilesChanged        int64   `json:"files_changed"`
	FilesUnmodified     int64   `json:"files_unmodified"`
	DirsNew             int64   `json:"dirs_new"`
	DirsChanged         int64   `json:"dirs_changed"`
	DataAdded           int64   `json:"data_added"`
	DataAddedPacked     int64   `json:"data_added_packed"`
	TotalFilesProcessed int64   `json:"total_files_processed"`
	TotalBytesProcessed int64   `json:"total_bytes_processed"`
	TotalDuration       float64 `json:"total_duration"`
	BackupStart         string  `json:"backup_start"`
	BackupEnd           string  `json:"backup_end"`
}

// BackupOptions is one snapshot request.
type BackupOptions struct {
	Paths    []string
	Excludes []string
	Tags     []string
	// OnProgress is called for each status message. It must return quickly: it
	// runs on the goroutine that reads restic's output.
	OnProgress func(Progress)
}

// Backup reads the paths and writes a snapshot.
//
// A run that ends with exit code 3 still created a snapshot; the unreadable
// files are reported instead of being hidden, so a partial backup is never
// recorded as a complete one.
func (c *Client) Backup(ctx context.Context, opts BackupOptions) (Result, error) {
	if len(opts.Paths) == 0 {
		return Result{}, fmt.Errorf("a file backup needs at least one path")
	}
	args := []string{"backup", "--json"}
	for _, exclude := range opts.Excludes {
		args = append(args, "--exclude="+exclude)
	}
	for _, tag := range opts.Tags {
		args = append(args, "--tag="+tag)
	}
	args = append(args, "--")
	args = append(args, opts.Paths...)

	result := Result{}
	consume := func(stream io.Reader) error {
		decoder := json.NewDecoder(stream)
		for {
			var msg message
			if err := decoder.Decode(&msg); err != nil {
				if err == io.EOF {
					return nil
				}
				return fmt.Errorf("read restic progress: %w", err)
			}
			switch msg.MessageType {
			case "status":
				if opts.OnProgress != nil {
					opts.OnProgress(Progress{
						PercentDone: msg.PercentDone,
						FilesDone:   msg.FilesDone,
						TotalFiles:  msg.TotalFiles,
						BytesDone:   msg.BytesDone,
						TotalBytes:  msg.TotalBytes,
						Current:     msg.Current,
					})
				}
			case "error":
				if msg.Error != nil {
					item := msg.Item
					if item == "" {
						item = msg.During
					}
					result.FileErrors = append(result.FileErrors, strings.TrimSpace(item+": "+msg.Error.Message))
				}
			case "summary":
				result.Summary = Summary{
					SnapshotID:          msg.SnapshotID,
					FilesNew:            msg.FilesNew,
					FilesChanged:        msg.FilesChanged,
					FilesUnmodified:     msg.FilesUnmodified,
					DirsNew:             msg.DirsNew,
					DirsChanged:         msg.DirsChanged,
					DataAdded:           msg.DataAdded,
					DataAddedPacked:     msg.DataAddedPacked,
					TotalFilesProcessed: msg.TotalFilesProcessed,
					TotalBytesProcessed: msg.TotalBytesProcessed,
					TotalDuration:       msg.TotalDuration,
					BackupStart:         msg.BackupStart,
					BackupEnd:           msg.BackupEnd,
				}
			case "exit_error":
				result.ExitCode = msg.Code
			}
		}
	}
	out, err := c.stream(ctx, nil, consume, args...)
	result.ExitCode = out.ExitCode
	if err != nil {
		// Exit code 3 is a snapshot with unreadable source files, not a failed
		// run. It is reported as partial so nobody records it as complete.
		var fatal *FatalError
		if !errors.As(err, &fatal) || fatal.ExitCode != 3 {
			return result, err
		}
		result.Partial = true
	}
	if result.Summary.SnapshotID == "" {
		return result, fmt.Errorf("restic exited %d without a snapshot", out.ExitCode)
	}
	return result, nil
}
