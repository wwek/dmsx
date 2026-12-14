package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"dmsx/internal/archive"
	"dmsx/internal/engine"
	"dmsx/internal/notify"
	"dmsx/internal/sqlident"
	"dmsx/internal/storage"
)

// The defaults a job inherits when the operator leaves a knob alone. The
// thread ceiling keeps an archive from being the busiest thing on a server
// that is already loaded.
const (
	defaultArchiveBatchSize  = 5000
	defaultArchivePauseMS    = 200
	defaultArchiveRetries    = 1
	defaultArchiveThreadCeil = 100
)

// StartArchive records one staging pass and runs it on its own goroutine. The
// job starts queued: the database's lane decides when it may begin. Nothing is
// deleted here, even when the job asks for a purge: that stage reads the
// sealed manifest and can be refused.
func (a *App) StartArchive(ctx context.Context, in ArchiveJob) (ArchiveJob, error) {
	db, err := a.database(ctx, in.DatabaseID)
	if err != nil {
		return ArchiveJob{}, err
	}
	if db.Engine != engine.MySQL && db.Engine != engine.MariaDB {
		return ArchiveJob{}, fmt.Errorf("table archive reads a MySQL or MariaDB cursor")
	}
	if _, row, err := a.store(ctx, in.StorageID); err != nil {
		return ArchiveJob{}, err
	} else if err := rejectUnreadStorage(row); err != nil {
		return ArchiveJob{}, err
	}
	if err := sqlident.ValidatePredicate(in.Where); err != nil {
		return ArchiveJob{}, err
	}
	// The year names the object prefix. An ad-hoc job that leaves it out
	// would build year 0 and be refused by the key check, so it takes the
	// year of this run, exactly as a plan does.
	if in.Year == 0 {
		in.Year = time.Now().UTC().Year()
	}
	if _, err := archive.ObjectKey(db.Database, in.Table, in.Year, ""); err != nil {
		return ArchiveJob{}, err
	}
	in.Database = db.Database
	if err := normalizeArchiveTuning(&in.Retries, &in.RunTimeSeconds, &in.MaxLagSeconds, &in.MaxThreadsRunning, &in.SleepCoef); err != nil {
		return ArchiveJob{}, err
	}
	if in.BatchSize <= 0 {
		in.BatchSize = defaultArchiveBatchSize
	}
	if in.PauseMS <= 0 {
		in.PauseMS = defaultArchivePauseMS
	}
	in.ID = uuid.NewString()
	in.Sentinel = a.archiveSentinel(in.ID)
	in.Status = ArchiveQueued
	in.Phase = ""
	queued := time.Now().UTC()
	in.QueuedAt = &queued
	if err := a.repo.Put(ctx, kindArchive, in.ID, in); err != nil {
		return ArchiveJob{}, err
	}
	detail := fmt.Sprintf("%s.%s.%s WHERE %s (stage", db.Name, in.Database, in.Table, in.Where)
	if in.Purge {
		detail += ", then purge"
	}
	a.Audit(ctx, "archive.start", detail+")")
	jobCtx, cancel := context.WithCancel(a.root)
	a.track(in.ID, cancel)
	go a.executeArchive(jobCtx, in)
	return in, nil
}

func normalizeArchiveTuning(retries, runTime, maxLag, maxThreads *int, sleepCoef *float64) error {
	if *retries < 0 || *retries > 10 {
		return fmt.Errorf("retries must be between 0 and 10")
	}
	if *retries == 0 {
		*retries = defaultArchiveRetries
	}
	if *runTime < 0 {
		return fmt.Errorf("runTimeSeconds must not be negative")
	}
	if *maxLag < 0 {
		return fmt.Errorf("maxLagSeconds must not be negative")
	}
	if *maxThreads < 0 {
		return fmt.Errorf("maxThreadsRunning must not be negative")
	}
	if *maxThreads == 0 {
		*maxThreads = defaultArchiveThreadCeil
	}
	if *sleepCoef < 0 || *sleepCoef > 10 {
		return fmt.Errorf("sleepCoef must be between 0 and 10")
	}
	return nil
}

// archiveSentinel is where a job's stop file lives. It is inside the data
// directory, so a run leaves no file anywhere else.
func (a *App) archiveSentinel(jobID string) string {
	return filepath.Join(a.dataDir, "archive", jobID+".stop")
}

// StopArchive asks a staging pass to stop between batches. The pass keeps the
// batches it already sealed, so it can be resumed.
func (a *App) StopArchive(ctx context.Context, id string) (ArchiveJob, error) {
	job, err := a.GetArchive(ctx, id)
	if err != nil {
		return ArchiveJob{}, err
	}
	switch job.Status {
	case ArchiveQueued, ArchiveRunning:
	default:
		return ArchiveJob{}, fmt.Errorf("archive is %s; there is no staging pass to stop", job.Status)
	}
	if job.Sentinel == "" {
		job.Sentinel = a.archiveSentinel(job.ID)
	}
	if err := os.MkdirAll(filepath.Dir(job.Sentinel), 0o750); err != nil {
		return ArchiveJob{}, err
	}
	if err := os.WriteFile(job.Sentinel, []byte("stop\n"), 0o640); err != nil {
		return ArchiveJob{}, err
	}
	a.Audit(ctx, "archive.stop", fmt.Sprintf("%s.%s asked to stop between batches", job.Table, job.Where))
	return job, nil
}

// ResumeArchive continues a stopped or interrupted staging pass from its last
// sealed batch. Staging only reads the primary table, so resuming it is not a
// destructive action.
func (a *App) ResumeArchive(ctx context.Context, id string) (ArchiveJob, error) {
	job, err := a.GetArchive(ctx, id)
	if err != nil {
		return ArchiveJob{}, err
	}
	switch job.Status {
	case ArchiveStopped, ArchiveFailed:
		// A failed pass may have stopped anywhere; the sealed batches are
		// still the checkpoint, so it resumes the same way.
	default:
		return ArchiveJob{}, fmt.Errorf("archive is %s; only a stopped archive resumes", job.Status)
	}
	job.Status = ArchiveQueued
	job.Error = ""
	job.StopReason = ""
	now := time.Now().UTC()
	job.ResumedAt = &now
	if err := a.repo.Put(ctx, kindArchive, job.ID, job); err != nil {
		return ArchiveJob{}, err
	}
	a.Audit(ctx, "archive.resume", fmt.Sprintf("%s.%s from batch %d", job.Table, job.Where, job.Batches+1))
	jobCtx, cancel := context.WithCancel(a.root)
	a.track(job.ID, cancel)
	go a.executeArchive(jobCtx, job)
	return job, nil
}

func (a *App) GetArchive(ctx context.Context, id string) (ArchiveJob, error) {
	var job ArchiveJob
	err := a.repo.Get(ctx, kindArchive, id, &job)
	return job, err
}

func (a *App) executeArchive(ctx context.Context, job ArchiveJob) {
	defer a.untrack(job.ID)
	err := a.stageArchive(ctx, &job)
	now := time.Now().UTC()
	switch {
	case err != nil:
		job.Status = ArchiveFailed
		if ctx.Err() != nil {
			job.Status = ArchiveStopped
			job.StopReason = "cancelled"
			job.Error = "cancelled"
		} else {
			job.Error = err.Error()
		}
		job.FinishedAt = &now
		_ = a.repo.Put(context.WithoutCancel(ctx), kindArchive, job.ID, job)
		a.markPlanRun(ctx, job.PlanID, now)
	case job.StopReason != "":
		// sentinel or run_time: the pass stopped with its batches sealed.
		job.Status = ArchiveStopped
		job.FinishedAt = &now
		_ = a.repo.Put(context.WithoutCancel(ctx), kindArchive, job.ID, job)
		a.markPlanRun(ctx, job.PlanID, now)
	default:
		job.Status = ArchiveStaged
		job.StagedAt = &now
		_ = a.repo.Put(context.WithoutCancel(ctx), kindArchive, job.ID, job)
		// The pass reached the end of its filter, so the plan has run. This
		// is recorded before a purge starts: a plan whose purge is off must
		// not stay due and start another pass every tick.
		a.markPlanRun(ctx, job.PlanID, now)
		if job.Purge {
			if job.ManifestKey == "" {
				// The filter matched no row, so there is no manifest and
				// nothing a purge could name. The run stays staged and says so
				// instead of reporting a purge it never needed.
				job.PurgeStatus = "skipped"
				_ = a.repo.Put(context.WithoutCancel(ctx), kindArchive, job.ID, job)
				a.Audit(ctx, "archive.purge.skip", fmt.Sprintf("%s.%s: the filter matched no row", job.Database, job.Table))
				a.notifyArchive(job)
				return
			}
			// The operator asked for this run's rows to go as well. The purge
			// still checks the manifest it just wrote, and a failure leaves
			// the run staged with the reason.
			if _, err := a.StartPurge(context.WithoutCancel(ctx), job.ID); err != nil {
				job.PurgeError = err.Error()
				_ = a.repo.Put(context.WithoutCancel(ctx), kindArchive, job.ID, job)
				a.notifyArchive(job)
				return
			}
			return
		}
	}
	a.notifyArchive(job)
}

// markPlanRun records that the plan produced a job, so the scheduler stops
// treating it as due.
func (a *App) markPlanRun(ctx context.Context, planID string, at time.Time) {
	if planID == "" {
		return
	}
	plan, err := a.GetArchivePlan(context.WithoutCancel(ctx), planID)
	if err != nil {
		return
	}
	plan.LastRunAt = &at
	_ = a.repo.Put(context.WithoutCancel(ctx), kindArchivePlan, plan.ID, plan)
}

// stageArchive holds the database's lane and writes the run's batches. It
// never deletes a row.
func (a *App) stageArchive(ctx context.Context, job *ArchiveJob) error {
	db, err := a.database(ctx, job.DatabaseID)
	if err != nil {
		return err
	}
	schema := archiveSchema(*job, db)
	lease, err := a.locks.acquire(ctx, []string{lockKey(db.ID, schema)}, lockTask{
		ID: job.ID, Kind: taskArchive, Table: job.Table,
	}, false, nil)
	if err != nil {
		return err
	}
	defer lease.Release()
	if job.StartedAt.IsZero() {
		job.StartedAt = time.Now().UTC()
	}
	job.Status = ArchiveRunning
	job.WaitedFor = lease.blockedBy
	_ = a.repo.Put(context.WithoutCancel(ctx), kindArchive, job.ID, *job)
	if job.WaitedFor != "" {
		a.Audit(ctx, "archive.lane", fmt.Sprintf("%s.%s started after %s let go", schema, job.Table, job.WaitedFor))
	}
	// A stop file from an earlier pass would stop this one before its first
	// batch, so it is cleared when the pass starts.
	if job.Sentinel != "" {
		_ = os.Remove(job.Sentinel)
	}
	host, port, release, err := a.archiveEndpoint(ctx, db)
	if err != nil {
		return err
	}
	defer release()
	table, err := archive.OpenMySQL(ctx, db.Username, db.Password, host, port, schema, job.Table, job.Where)
	if err != nil {
		return err
	}
	defer table.Close()
	store, _, err := a.store(ctx, job.StorageID)
	if err != nil {
		return err
	}
	dest, err := archiveDestination(store)
	if err != nil {
		return err
	}
	if job.Stamp == "" {
		job.Stamp = archive.Stamp()
	}
	req := archive.Request{
		Database: schema, Table: job.Table, Where: job.Where, Year: job.Year,
		BatchSize: job.BatchSize, Stamp: job.Stamp, Retries: job.Retries,
		Sentinel: job.Sentinel, RunTime: time.Duration(job.RunTimeSeconds) * time.Second,
		Pause:             time.Duration(job.PauseMS) * time.Millisecond,
		SleepCoef:         job.SleepCoef,
		MaxLagSeconds:     int64(job.MaxLagSeconds),
		MaxThreadsRunning: int64(job.MaxThreadsRunning),
	}
	sealed, err := a.archiveBatches(ctx, job.ID)
	if err != nil {
		return err
	}
	if len(sealed) > 0 {
		req.After = sealed[len(sealed)-1].AfterKey
		req.FirstBatch = sealed[len(sealed)-1].Number
	}
	var lastPersist time.Time
	result, err := archive.Run(ctx, req, table, dest, archive.Hooks{
		OnBatch: func(batch archive.Batch) error {
			if err := a.recordBatch(ctx, job, batch); err != nil {
				return err
			}
			return nil
		},
		OnProgress: func(p archive.Progress) {
			job.Phase = p.Phase
			job.Waits = p.Waits
			if p.ObjectKey != "" {
				job.ObjectKey = p.ObjectKey
			}
			if p.MD5 != "" {
				job.MD5 = p.MD5
			}
			now := time.Now()
			if now.Sub(lastPersist) < 2*time.Second && p.Phase != archive.PhaseSealed && p.Phase != archive.PhaseStopped {
				return
			}
			lastPersist = now
			_ = a.repo.Put(context.WithoutCancel(ctx), kindArchive, job.ID, *job)
		},
	})
	job.LastLagSeconds = result.LagSeconds
	job.LastThreadsRunning = result.ThreadsRunning
	job.Waits = result.Waits
	if err != nil {
		return err
	}
	totals, err := a.archiveTotals(ctx, job.ID)
	if err != nil {
		return err
	}
	job.Batches = totals.batches
	job.RowsArchived = totals.rows
	if len(totals.keys) > 0 {
		job.ObjectKeys = totals.keys
		job.ObjectKey = totals.keys[len(totals.keys)-1]
	}
	if result.Stopped != "" {
		job.StopReason = result.Stopped
		job.Phase = archive.PhaseStopped
		return nil
	}
	job.Phase = archive.PhaseDone
	if len(totals.keys) == 0 {
		// The filter matched no row. The pass is complete, but it sealed no
		// batch, so there is no manifest and a purge has nothing it could
		// name. Recording a failure here would report every scheduled pass
		// over a table with nothing old in it as broken.
		return nil
	}
	return a.sealArchiveRun(ctx, job, db)
}

// recordBatch writes the checkpoint that a resumed pass starts after. A batch
// that cannot be recorded stops the pass, because no later pass could tell
// which rows it holds.
func (a *App) recordBatch(ctx context.Context, job *ArchiveJob, batch archive.Batch) error {
	saved := ArchiveBatch{
		ID: archiveBatchID(job.ID, batch.Number), JobID: job.ID, Number: batch.Number,
		ObjectKey: batch.ObjectKey, MD5: batch.MD5, Rows: batch.Rows,
		FirstKey: batch.First, LastKey: batch.Last, AfterKey: batch.After, SealedAt: batch.SealedAt,
	}
	persist := context.WithoutCancel(ctx)
	if err := a.repo.Put(persist, kindArchivePart, saved.ID, saved); err != nil {
		return err
	}
	job.Batches = batch.Number
	job.RowsArchived += batch.Rows
	job.ObjectKey = batch.ObjectKey
	job.ObjectKeys = append(job.ObjectKeys, batch.ObjectKey)
	job.MD5 = batch.MD5
	return a.repo.Put(persist, kindArchive, job.ID, *job)
}

func archiveBatchID(jobID string, number int) string {
	return fmt.Sprintf("%s:%06d", jobID, number)
}

// sealArchiveRun writes the run manifest. It is what makes "which rows may be
// deleted" answerable after the fact.
func (a *App) sealArchiveRun(ctx context.Context, job *ArchiveJob, db Database) error {
	batches, err := a.archiveBatches(ctx, job.ID)
	if err != nil {
		return err
	}
	if len(batches) == 0 {
		return fmt.Errorf("the pass sealed no batch, so there is nothing to name in a manifest")
	}
	key, err := archive.ManifestKey(archiveSchema(*job, db), job.Table, job.Year, job.Stamp)
	if err != nil {
		return err
	}
	manifest := archive.BuildManifest(job.ID, archiveSchema(*job, db), job.Table, job.Where, job.Year, job.Stamp, true, toArchiveBatches(batches), time.Now())
	body, err := manifest.JSON()
	if err != nil {
		return err
	}
	store, _, err := a.store(ctx, job.StorageID)
	if err != nil {
		return err
	}
	if err := store.Put(ctx, key, bytes.NewReader(body)); err != nil {
		return fmt.Errorf("write the run manifest: %w", err)
	}
	job.ManifestKey = key
	job.Batches = len(batches)
	job.RowsArchived = manifest.Rows
	job.Phase = archive.PhaseDone
	return a.repo.Put(context.WithoutCancel(ctx), kindArchive, job.ID, *job)
}

// StartPurge deletes the rows of a staged run, batch by batch, by primary key.
// It refuses a run that did not finish staging, whose manifest is missing from
// the storage, or whose batches were not all sealed.
func (a *App) StartPurge(ctx context.Context, id string) (ArchiveJob, error) {
	job, err := a.GetArchive(ctx, id)
	if err != nil {
		return ArchiveJob{}, err
	}
	if job.Status != ArchiveStaged {
		return ArchiveJob{}, fmt.Errorf("archive is %s; only a staged archive is purged", job.Status)
	}
	if job.PurgeStatus == "running" {
		return ArchiveJob{}, fmt.Errorf("this archive is already purging")
	}
	if job.ManifestKey == "" {
		if job.RowsArchived == 0 {
			return ArchiveJob{}, fmt.Errorf("this archive holds no row; there is nothing to purge")
		}
		return ArchiveJob{}, fmt.Errorf("this archive has no manifest; stage it again before purging")
	}
	if job.StopReason != "" {
		return ArchiveJob{}, fmt.Errorf("this archive stopped before the end of its filter; resume it before purging")
	}
	store, _, err := a.store(ctx, job.StorageID)
	if err != nil {
		return ArchiveJob{}, err
	}
	if ok, err := store.Exists(ctx, job.ManifestKey); err != nil || !ok {
		return ArchiveJob{}, fmt.Errorf("the run manifest %s is not in the storage; refusing to delete rows it cannot name", job.ManifestKey)
	}
	batches, err := a.archiveBatches(ctx, job.ID)
	if err != nil {
		return ArchiveJob{}, err
	}
	if len(batches) == 0 {
		return ArchiveJob{}, fmt.Errorf("this archive sealed no batch")
	}
	for _, batch := range batches {
		if batch.ObjectKey == "" || batch.MD5 == "" {
			return ArchiveJob{}, fmt.Errorf("batch %d is not sealed with an object and its md5", batch.Number)
		}
	}
	if _, err := a.archiveSource(store); err != nil {
		return ArchiveJob{}, err
	}
	job.Status = ArchivePurging
	job.PurgeStatus = "running"
	job.PurgeError = ""
	if err := a.repo.Put(ctx, kindArchive, job.ID, job); err != nil {
		return ArchiveJob{}, err
	}
	a.Audit(ctx, "archive.purge.start", fmt.Sprintf("%s.%s: %d batches, %d rows", job.Table, job.Where, len(batches), job.RowsArchived))
	jobCtx, cancel := context.WithCancel(a.root)
	a.track(job.ID, cancel)
	go a.executePurge(jobCtx, job)
	return job, nil
}

func (a *App) executePurge(ctx context.Context, job ArchiveJob) {
	defer a.untrack(job.ID)
	err := a.purgeInLane(ctx, &job)
	now := time.Now().UTC()
	if err != nil {
		job.Status = ArchiveStaged
		if ctx.Err() != nil {
			job.PurgeStatus = "stopped"
			job.PurgeError = "cancelled"
		} else {
			job.PurgeStatus = "failed"
			job.PurgeError = err.Error()
		}
	} else {
		job.Status = ArchivePurged
		job.PurgeStatus = "done"
		job.PurgedAt = &now
		job.FinishedAt = &now
		job.PurgeError = ""
	}
	_ = a.repo.Put(context.WithoutCancel(ctx), kindArchive, job.ID, job)
	a.notifyArchive(job)
}

func (a *App) purgeInLane(ctx context.Context, job *ArchiveJob) error {
	db, err := a.database(ctx, job.DatabaseID)
	if err != nil {
		return err
	}
	schema := archiveSchema(*job, db)
	lease, err := a.locks.acquire(ctx, []string{lockKey(db.ID, schema)}, lockTask{
		ID: job.ID, Kind: taskArchive, Table: job.Table,
	}, false, nil)
	if err != nil {
		return err
	}
	defer lease.Release()
	job.WaitedFor = lease.blockedBy
	if job.WaitedFor != "" {
		a.Audit(ctx, "archive.purge.lane", fmt.Sprintf("%s.%s waited for %s", schema, job.Table, job.WaitedFor))
	}
	host, port, release, err := a.archiveEndpoint(ctx, db)
	if err != nil {
		return err
	}
	defer release()
	table, err := archive.OpenMySQLTarget(ctx, db.Username, db.Password, host, port, schema, job.Table)
	if err != nil {
		return err
	}
	defer table.Close()
	store, _, err := a.store(ctx, job.StorageID)
	if err != nil {
		return err
	}
	source, err := a.archiveSource(store)
	if err != nil {
		return err
	}
	reader, err := archive.OpenReader(ctx, source)
	if err != nil {
		return err
	}
	defer reader.Close()
	batches, err := a.archiveBatches(ctx, job.ID)
	if err != nil {
		return err
	}
	var purged int64
	for _, batch := range batches {
		if batch.PurgedAt != nil {
			purged += batch.DeletedRows
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		one := toArchiveBatch(batch)
		out, err := archive.PurgeBatch(ctx, table, reader, one, job.Retries)
		now := time.Now().UTC()
		batch.DeletedRows += out.Deleted
		batch.PurgeError = ""
		if err != nil {
			batch.PurgeError = err.Error()
		} else {
			batch.PurgedAt = &now
		}
		if putErr := a.repo.Put(context.WithoutCancel(ctx), kindArchivePart, batch.ID, batch); putErr != nil {
			return putErr
		}
		if err != nil {
			return err
		}
		purged += batch.DeletedRows
		job.RowsDeleted = purged
		if err := a.repo.Put(context.WithoutCancel(ctx), kindArchive, job.ID, *job); err != nil {
			return err
		}
	}
	job.RowsDeleted = purged
	return nil
}

func (a *App) notifyArchive(job ArchiveJob) {
	name := a.databaseName(context.Background(), job.DatabaseID)
	switch job.Status {
	case ArchivePurged:
		text := fmt.Sprintf("表 %s\n条件 %s\n归档 %d 行，删除 %d 行\n对象 %s", job.Table, job.Where, job.RowsArchived, job.RowsDeleted, job.ObjectKey)
		a.notify(job.DatabaseID, notify.Message{Event: notify.EventArchiveSuccess, Heading: "归档与清除完成：" + name, Text: text})
		return
	case ArchiveStaged:
		text := fmt.Sprintf("表 %s\n条件 %s\n已归档 %d 行，主库未删除\n确认清单后再清除：%s", job.Table, job.Where, job.RowsArchived, job.ManifestKey)
		if job.PurgeError != "" {
			text += "\n清除失败：" + clipText(job.PurgeError, 1500)
		}
		a.notify(job.DatabaseID, notify.Message{Event: notify.EventArchiveSuccess, Heading: "归档已暂存：" + name, Text: text})
		return
	case ArchiveStopped:
		text := fmt.Sprintf("表 %s\n条件 %s\n归档 %d 行后停在批 %d（%s）", job.Table, job.Where, job.RowsArchived, job.Batches+1, job.StopReason)
		a.notify(job.DatabaseID, notify.Message{Event: notify.EventArchiveFailed, Heading: "归档已停止：" + name, Text: text})
		return
	}
	text := fmt.Sprintf("表 %s\n条件 %s\n归档 %d 行，删除 %d 行", job.Table, job.Where, job.RowsArchived, job.RowsDeleted)
	text += "\n错误：" + clipText(job.Error, 1500)
	a.notify(job.DatabaseID, notify.Message{Event: notify.EventArchiveFailed, Heading: "归档失败：" + name, Text: text})
}

// StartArchiveRestore puts an archived run's rows back. Without apply it only
// counts what it would write.
func (a *App) StartArchiveRestore(ctx context.Context, jobID string, in ArchiveRestoreRequest) (ArchiveRestore, error) {
	job, err := a.GetArchive(ctx, jobID)
	if err != nil {
		return ArchiveRestore{}, err
	}
	if job.Batches == 0 || (job.Status != ArchiveStaged && job.Status != ArchivePurged) {
		return ArchiveRestore{}, fmt.Errorf("archive is %s with %d batches; only a staged or purged archive is restored", job.Status, job.Batches)
	}
	db, err := a.database(ctx, job.DatabaseID)
	if err != nil {
		return ArchiveRestore{}, err
	}
	target := archiveTarget{
		Host: in.Host, Port: in.Port, Username: in.Username, Password: in.Password,
		Database: in.Database, Table: in.Table,
	}
	if target.Host == "" {
		target.Host = db.Host
	}
	if target.Port == 0 {
		target.Port = db.Port
	}
	if target.Username == "" {
		target.Username = db.Username
	}
	if target.Password == "" {
		target.Password = db.Password
	}
	if target.Database == "" {
		target.Database = archiveSchema(job, db)
	}
	if target.Table == "" {
		target.Table = job.Table
	}
	if !sqlident.Valid(target.Database) || !sqlident.Valid(target.Table) {
		return ArchiveRestore{}, fmt.Errorf("the restore target database and table must be plain identifiers")
	}
	if target.Host == "" || target.Port == 0 || target.Username == "" {
		return ArchiveRestore{}, fmt.Errorf("the restore target needs host, port and username")
	}
	dryRun := !in.Apply
	row := ArchiveRestore{
		ID: uuid.NewString(), JobID: job.ID, DatabaseID: job.DatabaseID,
		Database: target.Database, Table: target.Table, DryRun: dryRun,
		Status: "running", StartedAt: time.Now().UTC(),
	}
	if err := a.repo.Put(ctx, kindArcRestore, row.ID, row); err != nil {
		return ArchiveRestore{}, err
	}
	job.LastRestoreID = row.ID
	_ = a.repo.Put(ctx, kindArchive, job.ID, job)
	mode := "dry run"
	if !dryRun {
		mode = "apply"
	}
	a.Audit(ctx, "archive.restore.start", fmt.Sprintf("%s → %s:%d/%s.%s (%s)", job.ManifestKey, target.Host, target.Port, target.Database, target.Table, mode))
	jobCtx, cancel := context.WithCancel(a.root)
	a.track(row.ID, cancel)
	go a.executeArchiveRestore(jobCtx, job, row, target, db)
	return row, nil
}

func (a *App) executeArchiveRestore(ctx context.Context, job ArchiveJob, row ArchiveRestore, target archiveTarget, db Database) {
	defer a.untrack(row.ID)
	err := a.restoreArchiveInLane(ctx, &row, job, target, db)
	now := time.Now().UTC()
	row.FinishedAt = &now
	if err != nil {
		row.Status = "failed"
		if ctx.Err() != nil {
			row.Error = "cancelled"
		} else {
			row.Error = err.Error()
		}
	} else {
		row.Status = "success"
	}
	_ = a.repo.Put(context.WithoutCancel(ctx), kindArcRestore, row.ID, row)
	if ctx.Err() != nil {
		return
	}
	mode := "试运行"
	heading := "回灌试运行完成："
	if !row.DryRun {
		mode = "写入"
		heading = "回灌完成："
	}
	text := fmt.Sprintf("表 %s → %s:%d/%s.%s\n%s %d 行，写入 %d 行", job.Table, target.Host, target.Port, target.Database, target.Table, mode, row.Rows, row.Inserted)
	if row.Status != "success" {
		text += "\n错误：" + clipText(row.Error, 1500)
		a.notify(job.DatabaseID, notify.Message{Event: notify.EventRestoreFailed, Heading: "回灌失败：" + a.databaseName(context.WithoutCancel(ctx), job.DatabaseID), Text: text})
		return
	}
	a.notify(job.DatabaseID, notify.Message{Event: notify.EventRestoreSuccess, Heading: heading + a.databaseName(context.WithoutCancel(ctx), job.DatabaseID), Text: text})
}

func (a *App) restoreArchiveInLane(ctx context.Context, row *ArchiveRestore, job ArchiveJob, target archiveTarget, db Database) error {
	// A restore writes rows into a live table, so it takes the same lane as a
	// purge: a structure change must not swap the table under it.
	lease, err := a.locks.acquire(ctx, []string{lockKey(db.ID, target.Database)}, lockTask{
		ID: row.ID, Kind: taskArchive, Table: target.Table,
	}, false, nil)
	if err != nil {
		return err
	}
	defer lease.Release()
	host, port, release, err := a.dialArchiveTarget(ctx, db, target)
	if err != nil {
		return err
	}
	defer release()
	table, err := archive.OpenMySQLTarget(ctx, target.Username, target.Password, host, port, target.Database, target.Table)
	if err != nil {
		return err
	}
	defer table.Close()
	store, _, err := a.store(ctx, job.StorageID)
	if err != nil {
		return err
	}
	source, err := a.archiveSource(store)
	if err != nil {
		return err
	}
	reader, err := archive.OpenReader(ctx, source)
	if err != nil {
		return err
	}
	defer reader.Close()
	batches, err := a.archiveBatches(ctx, job.ID)
	if err != nil {
		return err
	}
	for _, batch := range batches {
		if err := ctx.Err(); err != nil {
			return err
		}
		out, err := archive.RestoreBatch(ctx, table, reader, toArchiveBatch(batch), !row.DryRun)
		now := time.Now().UTC()
		batch.RestoredRows = out.Inserted
		if !row.DryRun {
			batch.RestoredAt = &now
		}
		_ = a.repo.Put(context.WithoutCancel(ctx), kindArchivePart, batch.ID, batch)
		if err != nil {
			return err
		}
		row.Batches++
		row.Rows += out.Rows
		row.Inserted += out.Inserted
		_ = a.repo.Put(context.WithoutCancel(ctx), kindArcRestore, row.ID, *row)
	}
	return nil
}

// OpenArchiveManifest reads the manifest of a staged run from the storage, so
// a download proves the file the purge stage will read is really there.
func (a *App) OpenArchiveManifest(ctx context.Context, id string) (io.ReadCloser, string, error) {
	job, err := a.GetArchive(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if job.ManifestKey == "" {
		return nil, "", fmt.Errorf("this archive has no manifest yet")
	}
	store, _, err := a.store(ctx, job.StorageID)
	if err != nil {
		return nil, "", err
	}
	body, err := store.Open(ctx, job.ManifestKey)
	if err != nil {
		return nil, "", err
	}
	return body, filepath.Base(job.ManifestKey), nil
}

func (a *App) archiveBatches(ctx context.Context, jobID string) ([]ArchiveBatch, error) {
	var rows []ArchiveBatch
	if err := a.repo.ListPrefix(ctx, kindArchivePart, jobID+":", &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []ArchiveBatch{}
	}
	sortArchiveBatches(rows)
	return rows, nil
}

// ListArchiveBatches is the console's view of one run's delete list.
func (a *App) ListArchiveBatches(ctx context.Context, jobID string) ([]ArchiveBatch, error) {
	if _, err := a.GetArchive(ctx, jobID); err != nil {
		return nil, err
	}
	return a.archiveBatches(ctx, jobID)
}

func sortArchiveBatches(rows []ArchiveBatch) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rows[j-1].Number > rows[j].Number; j-- {
			rows[j-1], rows[j] = rows[j], rows[j-1]
		}
	}
}

type archiveTotal struct {
	batches int
	rows    int64
	keys    []string
}

func (a *App) archiveTotals(ctx context.Context, jobID string) (archiveTotal, error) {
	batches, err := a.archiveBatches(ctx, jobID)
	if err != nil {
		return archiveTotal{}, err
	}
	total := archiveTotal{batches: len(batches)}
	for _, batch := range batches {
		total.rows += batch.Rows
		total.keys = append(total.keys, batch.ObjectKey)
	}
	return total, nil
}

func toArchiveBatches(rows []ArchiveBatch) []archive.Batch {
	out := make([]archive.Batch, len(rows))
	for i, row := range rows {
		out[i] = toArchiveBatch(row)
	}
	return out
}

func toArchiveBatch(row ArchiveBatch) archive.Batch {
	return archive.Batch{
		Number: row.Number, ObjectKey: row.ObjectKey, MD5: row.MD5, Rows: row.Rows,
		First: row.FirstKey, Last: row.LastKey, After: row.AfterKey, SealedAt: row.SealedAt,
	}
}

func normalizeArchivePlan(plan *ArchivePlan) error {
	return normalizeArchiveTuning(&plan.Retries, &plan.RunTimeSeconds, &plan.MaxLagSeconds, &plan.MaxThreadsRunning, &plan.SleepCoef)
}

// archiveSchema is the schema a job archives. A job written before the field
// existed archived the connection's default database.
func archiveSchema(job ArchiveJob, db Database) string {
	if job.Database != "" {
		return job.Database
	}
	return db.Database
}

// archiveTarget is the server a purge or a restore writes to. It is not the
// backup RestoreTarget: an archive restore names one table.
type archiveTarget struct {
	Host     string
	Port     int
	Username string
	Password string
	Database string
	Table    string
}

// archiveEndpoint is the address the archive connects to, through the
// connection's SSH tunnel when it has one.
func (a *App) archiveEndpoint(ctx context.Context, db Database) (string, int, func(), error) {
	return a.dialArchiveTarget(ctx, db, archiveTarget{Host: db.Host, Port: db.Port})
}

// dialArchiveTarget tunnels to the target when it is the connection's own
// server; a target somewhere else is reached directly.
func (a *App) dialArchiveTarget(ctx context.Context, db Database, target archiveTarget) (string, int, func(), error) {
	if db.SSH == nil || db.SSH.Host == "" || target.Host != db.Host {
		return target.Host, target.Port, func() {}, nil
	}
	tunnelCtx, cancel := context.WithCancel(ctx)
	addr, err := dialSSH(tunnelCtx, *db.SSH, db.Host, db.Port)
	if err != nil {
		cancel()
		return "", 0, nil, err
	}
	host, port, err := splitAddr(addr)
	if err != nil {
		cancel()
		return "", 0, nil, err
	}
	return host, port, cancel, nil
}

func (a *App) archiveSource(store storage.Store) (archive.Source, error) {
	if root, ok := storage.AsLocal(store); ok {
		return archive.Source{LocalDir: root}, nil
	}
	if settings, ok := storage.AsS3(store); ok {
		return archive.Source{S3: &archive.S3Source{
			Bucket: settings.Bucket, Region: settings.Region, Endpoint: settings.Endpoint,
			AccessKey: settings.AccessKey, SecretKey: settings.SecretKey, Prefix: settings.Prefix,
			PathStyle: !settings.VirtualHost, UseSSL: !strings.HasPrefix(settings.Endpoint, "http://"),
			SkipTLS: settings.SkipTLS,
		}}, nil
	}
	return archive.Source{}, fmt.Errorf("a purge or a restore reads a filesystem, S3, Qiniu, OSS or GCS archive")
}

// ListArchiveRestores is the console's history of restores of archived runs.
func (a *App) ListArchiveRestores(ctx context.Context) ([]ArchiveRestore, error) {
	var rows []ArchiveRestore
	if err := a.repo.List(ctx, kindArcRestore, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []ArchiveRestore{}
	}
	return rows, nil
}

// archiveJobKeys is every stored object a run owns: its batch objects and the
// manifest that names them.
func archiveJobKeys(job ArchiveJob) []string {
	keys := append([]string{}, job.ObjectKeys...)
	if job.ObjectKey != "" {
		keys = append(keys, job.ObjectKey)
	}
	if job.ManifestKey != "" {
		keys = append(keys, job.ManifestKey)
	}
	return keys
}

// deleteArchiveRecords removes a run's batch checkpoints and restore history.
// The stored objects are removed by the caller, which owns the storage.
func (a *App) deleteArchiveRecords(ctx context.Context, jobID string) error {
	batches, err := a.archiveBatches(ctx, jobID)
	if err != nil {
		return err
	}
	for _, batch := range batches {
		if err := a.repo.Delete(ctx, kindArchivePart, batch.ID); err != nil {
			return err
		}
	}
	restores, err := a.ListArchiveRestores(ctx)
	if err != nil {
		return err
	}
	for _, row := range restores {
		if row.JobID != jobID {
			continue
		}
		if err := a.repo.Delete(ctx, kindArcRestore, row.ID); err != nil {
			return err
		}
	}
	return nil
}
