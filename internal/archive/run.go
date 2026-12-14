package archive

import (
	"context"
	"crypto/md5"
	"fmt"
	"hash"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"dmsx/internal/sqlident"
)

// Batch is one sealed piece of a run: a parquet object that was uploaded and
// checked, the primary keys it holds, and the cursor the next batch starts
// after. A batch is the checkpoint, so it is only reported once the object is
// in the storage and its MD5 matched.
type Batch struct {
	Number    int       `json:"number"`
	ObjectKey string    `json:"objectKey"`
	MD5       string    `json:"md5"`
	Rows      int64     `json:"rows"`
	First     KeySet    `json:"firstKey"`
	Last      KeySet    `json:"lastKey"`
	After     KeySet    `json:"afterKey"`
	SealedAt  time.Time `json:"sealedAt"`
}

// KeySet is one primary key, written as text so a checkpoint survives in the
// metadata repository and reads back without the column types.
type KeySet []string

// Result is what a staging pass proved. It never deletes a row: purging is a
// separate stage that reads these batches back.
type Result struct {
	Stamp        string
	Batches      []Batch
	RowsArchived int64
	After        KeySet
	// Stopped names a graceful stop ("sentinel" or "run_time") that left the
	// run resumable. Empty when the pass reached the end of the predicate.
	Stopped string
	// Waits counts the throttle waits, and LagSeconds/ThreadsRunning are the
	// last pressure the run saw, so a run record can show why it slowed down.
	Waits          int
	LagSeconds     int64
	ThreadsRunning int64
}

// Hooks are the callbacks a staging pass reports through. OnBatch must persist
// the batch before returning; a run that cannot record its checkpoint stops
// instead of archiving a batch nobody can resume after.
type Hooks struct {
	OnBatch    func(Batch) error
	OnProgress func(Progress)
}

const (
	PhaseReading   = "reading"
	PhaseUploading = "uploading"
	PhaseVerifying = "verifying"
	PhaseSealed    = "sealed"
	PhaseDone      = "done"
	PhaseStopped   = "stopped"
	PhaseWaiting   = "waiting"
)

type Progress struct {
	Phase        string
	Batch        int
	Rows         int64
	RowsArchived int64
	ObjectKey    string
	MD5          string
	Wait         string
	Waits        int
}

type Destination interface {
	Upload(ctx context.Context, key string, body io.Reader) error
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	Exists(ctx context.Context, key string) (bool, error)
}

// Table archives one MySQL/MariaDB table in primary-key batches. KeyStrings
// and KeyValues translate between a row's key and the checkpoint's text form.
// DeleteKeys is used by the purge stage, which deletes exactly the keys an
// object holds.
type Table interface {
	PrimaryKey(ctx context.Context) (PrimaryKey, error)
	Columns(ctx context.Context) ([]Column, error)
	FetchChunk(ctx context.Context, after []any, limit int) ([][]any, error)
	DeleteKeys(ctx context.Context, keys [][]any) (int64, error)
	KeyStrings(row []any) []string
	KeyValues(text []string) ([]any, error)
	Close()
}

// LoadSample is the server pressure one sample saw.
type LoadSample struct {
	LagSeconds     int64
	ThreadsRunning int64
	// Replica says whether the archiving server is itself a replica, which is
	// the only lag dmsx can read without a second connection.
	Replica bool
}

// Load reads the archiving server's own pressure. A table that cannot answer
// simply does not implement it.
type Load interface {
	Load(ctx context.Context) (LoadSample, error)
}

type Request struct {
	Database  string
	Table     string
	Where     string
	Year      int
	BatchSize int
	// Stamp names the run. A resumed pass keeps the stamp of the first pass so
	// its batches stay together under one manifest.
	Stamp string
	// After resumes past the last sealed batch, and FirstBatch is how many
	// batches the earlier passes sealed, so numbering continues instead of
	// overwriting a checkpoint.
	After      KeySet
	FirstBatch int
	// Retries is the total number of attempts for a fetch or a delete, which
	// is what pt-archiver's --retries covers: lock waits and deadlocks.
	Retries int
	// Sentinel is a file path: while it exists the pass stops between batches.
	Sentinel string
	// RunTime stops the pass gracefully once it has run that long, so a
	// schedule can share one table over several passes. 0 is no limit.
	RunTime time.Duration
	// Pause is the floor between batches. SleepCoef makes the pause follow the
	// last batch's duration, so a heavy server is left alone longer.
	Pause     time.Duration
	SleepCoef float64
	// MaxLagSeconds and MaxThreadsRunning make the pass wait while the server
	// is beyond them. 0 turns one of them off.
	MaxLagSeconds     int64
	MaxThreadsRunning int64
}

func (r Request) validate() error {
	if _, err := ObjectKey(r.Database, r.Table, r.Year, ""); err != nil {
		return err
	}
	if r.Stamp != "" && strings.ContainsAny(r.Stamp, "/.") {
		return fmt.Errorf("archive stamp is not a single path segment")
	}
	if r.SleepCoef < 0 || r.SleepCoef > 10 {
		return fmt.Errorf("sleep coefficient must be between 0 and 10")
	}
	return sqlident.ValidatePredicate(r.Where)
}

// Run stages rows in primary-key batches. Each batch is written to Parquet,
// uploaded, checked with a remote MD5, and then reported through OnBatch as
// the checkpoint. No row is deleted here: a run that stops, for any reason,
// leaves the primary table untouched.
func Run(ctx context.Context, req Request, table Table, dest Destination, hooks Hooks) (Result, error) {
	if err := req.validate(); err != nil {
		return Result{}, err
	}
	if req.BatchSize <= 0 {
		req.BatchSize = 5000
	}
	if req.Retries <= 0 {
		req.Retries = 1
	}
	if req.Retries > 10 {
		req.Retries = 10
	}
	if req.Stamp == "" {
		req.Stamp = Stamp()
	}
	pk, err := table.PrimaryKey(ctx)
	if err != nil {
		return Result{}, err
	}
	if err := pk.validate(); err != nil {
		return Result{}, err
	}
	columns, err := table.Columns(ctx)
	if err != nil {
		return Result{}, err
	}
	colIndex := map[string]int{}
	for i, column := range columns {
		colIndex[column.Name] = i
	}
	for _, name := range pk {
		if _, ok := colIndex[name]; !ok {
			return Result{}, fmt.Errorf("primary key column %q is not in the table", name)
		}
	}

	result := Result{Stamp: req.Stamp, After: req.After}
	var after []any
	if len(req.After) > 0 {
		after, err = table.KeyValues(req.After)
		if err != nil {
			return result, err
		}
	}
	started := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if req.Sentinel != "" && fileExists(req.Sentinel) {
			result.Stopped = "sentinel"
			report(hooks, Progress{Phase: PhaseStopped, Batch: len(result.Batches) + 1, RowsArchived: result.RowsArchived, Wait: "sentinel"})
			return result, nil
		}
		if req.RunTime > 0 && time.Since(started) >= req.RunTime {
			result.Stopped = "run_time"
			report(hooks, Progress{Phase: PhaseStopped, Batch: len(result.Batches) + 1, RowsArchived: result.RowsArchived, Wait: "run_time"})
			return result, nil
		}
		if err := waitForLoad(ctx, req, table, &result, hooks); err != nil {
			return result, err
		}
		batch := req.FirstBatch + len(result.Batches) + 1
		report(hooks, Progress{Phase: PhaseReading, Batch: batch, RowsArchived: result.RowsArchived})
		batchStart := time.Now()
		rows, err := withRetries(ctx, req.Retries, func() ([][]any, error) {
			return table.FetchChunk(ctx, after, req.BatchSize)
		})
		if err != nil {
			return result, err
		}
		if len(rows) == 0 {
			report(hooks, Progress{Phase: PhaseDone, Batch: batch, RowsArchived: result.RowsArchived})
			return result, nil
		}
		first := table.KeyStrings(rows[0])
		last := table.KeyStrings(rows[len(rows)-1])
		key, err := ObjectKey(req.Database, req.Table, req.Year, req.Stamp+"_"+strconv.Itoa(batch))
		if err != nil {
			return result, err
		}
		report(hooks, Progress{Phase: PhaseUploading, Batch: batch, ObjectKey: key, RowsArchived: result.RowsArchived})
		digest, n, err := uploadBatch(ctx, dest, key, columns, rows)
		if err != nil {
			return result, err
		}
		hex := fmt.Sprintf("%x", digest)
		report(hooks, Progress{Phase: PhaseVerifying, Batch: batch, ObjectKey: key, MD5: hex, RowsArchived: result.RowsArchived})
		if err := verifyMD5(ctx, dest, key, digest); err != nil {
			return result, err
		}
		sealed := Batch{
			Number: batch, ObjectKey: key, MD5: hex, Rows: n,
			First: first, Last: last, After: last, SealedAt: time.Now().UTC(),
		}
		if hooks.OnBatch != nil {
			if err := hooks.OnBatch(sealed); err != nil {
				return result, fmt.Errorf("record batch %d after uploading %s: %w", batch, key, err)
			}
		}
		result.Batches = append(result.Batches, sealed)
		result.RowsArchived += n
		result.After = last
		after, err = table.KeyValues(last)
		if err != nil {
			return result, err
		}
		report(hooks, Progress{Phase: PhaseSealed, Batch: batch, Rows: n, ObjectKey: key, MD5: hex, RowsArchived: result.RowsArchived})
		pauseFor(req, time.Since(batchStart))
	}
}

// waitForLoad holds the pass while the server is over the configured lag or
// thread ceiling. It stops when the context or the sentinel says so.
func waitForLoad(ctx context.Context, req Request, table Table, result *Result, hooks Hooks) error {
	gauge, ok := table.(Load)
	if !ok || (req.MaxLagSeconds <= 0 && req.MaxThreadsRunning <= 0) {
		return nil
	}
	for {
		sample, err := gauge.Load(ctx)
		if err != nil {
			// A login that may read the table but not `SHOW REPLICA STATUS`
			// should not stop the archive; the sample is advisory.
			return nil
		}
		result.LagSeconds = sample.LagSeconds
		result.ThreadsRunning = sample.ThreadsRunning
		overLag := req.MaxLagSeconds > 0 && sample.Replica && sample.LagSeconds > req.MaxLagSeconds
		// The sampling statement is itself a running thread, and the server
		// counts its own background threads too. The ceiling is compared with
		// the sample minus this probe, so an idle server does not look busy;
		// the recorded value stays what the server reported.
		running := sample.ThreadsRunning
		if running > 0 {
			running--
		}
		overThreads := req.MaxThreadsRunning > 0 && running > req.MaxThreadsRunning
		if !overLag && !overThreads {
			return nil
		}
		result.Waits++
		reason := fmt.Sprintf("lag %ds over %ds", sample.LagSeconds, req.MaxLagSeconds)
		if overThreads {
			reason = fmt.Sprintf("Threads_running %d over %d", running, req.MaxThreadsRunning)
		}
		report(hooks, Progress{Phase: PhaseWaiting, Batch: len(result.Batches) + 1, RowsArchived: result.RowsArchived, Wait: reason, Waits: result.Waits})
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
		if req.Sentinel != "" && fileExists(req.Sentinel) {
			return nil
		}
	}
}

func pauseFor(req Request, last time.Duration) {
	pause := req.Pause
	if req.SleepCoef > 0 {
		scaled := time.Duration(float64(last) * req.SleepCoef)
		if scaled > pause {
			pause = scaled
		}
	}
	if pause > 0 {
		time.Sleep(pause)
	}
}

func withRetries[T any](ctx context.Context, attempts int, call func() (T, error)) (T, error) {
	var zero T
	for attempt := 1; ; attempt++ {
		value, err := call()
		if err == nil || attempt >= attempts || !retryable(err) {
			return value, err
		}
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-time.After(time.Duration(attempt) * 200 * time.Millisecond):
		}
	}
}

// retryable is the set pt-archiver retries: one row lock held by a business
// transaction, or a deadlock that MySQL rolled back by itself.
func retryable(err error) bool {
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "deadlock") || strings.Contains(text, "lock wait timeout")
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func report(hooks Hooks, p Progress) {
	if hooks.OnProgress != nil {
		hooks.OnProgress(p)
	}
}

func uploadBatch(ctx context.Context, dest Destination, key string, columns []Column, rows [][]any) ([]byte, int64, error) {
	reader, writer := io.Pipe()
	sum := md5.New()
	uploadErr := make(chan error, 1)
	go func() {
		uploadErr <- dest.Upload(ctx, key, reader)
	}()
	i := 0
	n, writeErr := WriteParquet(io.MultiWriter(writer, sum), columns, func() ([]any, error) {
		if i >= len(rows) {
			return nil, io.EOF
		}
		row := rows[i]
		i++
		return row, nil
	})
	if writeErr != nil {
		_ = writer.CloseWithError(writeErr)
	} else {
		writeErr = writer.Close()
	}
	putErr := <-uploadErr
	if writeErr != nil {
		return nil, 0, writeErr
	}
	if putErr != nil {
		return nil, 0, fmt.Errorf("upload %s: %w", key, putErr)
	}
	return append([]byte(nil), sum.Sum(nil)...), n, nil
}

func verifyMD5(ctx context.Context, dest Destination, key string, want []byte) error {
	body, err := dest.Open(ctx, key)
	if err != nil {
		return fmt.Errorf("open uploaded archive: %w", err)
	}
	defer body.Close()
	got := md5.New()
	if _, err := io.Copy(got, body); err != nil {
		return fmt.Errorf("hash uploaded archive: %w", err)
	}
	if !equalHash(got, want) {
		return fmt.Errorf("remote md5 for %s does not match the stream; nothing was deleted and the batch is not sealed", key)
	}
	return nil
}

func equalHash(sum hash.Hash, want []byte) bool {
	return string(sum.Sum(nil)) == string(want)
}
