package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"dmsx/internal/archive"
	"dmsx/internal/backup"
	"dmsx/internal/coldquery"
	"dmsx/internal/engine"
	"dmsx/internal/notify"
	"dmsx/internal/retention"
	"dmsx/internal/sqlident"
	"dmsx/internal/storage"
)

// runManifestName is the object under a multi-database run's prefix that names
// every database of the run.
const runManifestName = "manifest.json"

func (a *App) CreateConfig(ctx context.Context, in BackupConfig) (BackupConfig, error) {
	if err := a.validateConfig(ctx, &in); err != nil {
		return BackupConfig{}, err
	}
	in.ID = uuid.NewString()
	in.CreatedAt = time.Now().UTC()
	in.Enabled = true
	in.FailCount = 0
	in.LastRunAt = nil
	if err := a.repo.Put(ctx, kindConfig, in.ID, in); err != nil {
		return BackupConfig{}, err
	}
	a.Audit(ctx, "backup_plan.create", in.Name+" for "+a.databaseName(ctx, in.DatabaseID))
	return in, nil
}

func (a *App) ListConfigs(ctx context.Context) ([]BackupConfig, error) {
	var rows []BackupConfig
	if err := a.repo.List(ctx, kindConfig, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []BackupConfig{}
	}
	return rows, nil
}

func (a *App) DeleteConfig(ctx context.Context, id string) error {
	var cfg BackupConfig
	if err := a.repo.Get(ctx, kindConfig, id, &cfg); err != nil {
		return err
	}
	if err := a.repo.Delete(ctx, kindConfig, id); err != nil {
		return err
	}
	a.Audit(ctx, "backup_plan.delete", cfg.Name)
	return nil
}

func (a *App) ListRuns(ctx context.Context) ([]BackupRun, error) {
	var rows []BackupRun
	if err := a.repo.List(ctx, kindRun, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []BackupRun{}
	}
	return rows, nil
}

// StartBackup is the operator's "back up now". forceFull starts a new physical
// full even when the plan is full_incr.
func (a *App) StartBackup(ctx context.Context, configID string, forceFull bool) (BackupRun, error) {
	run, err := a.startBackup(ctx, configID, forceFull)
	if err == nil {
		var cfg BackupConfig
		_ = a.repo.Get(ctx, kindConfig, configID, &cfg)
		detail := cfg.Name + " for " + a.databaseName(ctx, run.DatabaseID)
		if forceFull {
			detail += " (force full)"
		}
		a.Audit(ctx, "backup.run", detail)
	}
	return run, err
}

func (a *App) startBackup(ctx context.Context, configID string, forceFull bool) (BackupRun, error) {
	var cfg BackupConfig
	if err := a.repo.Get(ctx, kindConfig, configID, &cfg); err != nil {
		return BackupRun{}, err
	}
	db, err := a.database(ctx, cfg.DatabaseID)
	if err != nil {
		return BackupRun{}, err
	}
	targets, err := backupTargets(cfg, db)
	if err != nil {
		return BackupRun{}, err
	}
	keys := backupLockKeys(db.ID, targets)
	// A structure change that waits for its cut-over holds the database for as
	// long as a person takes. Queueing a backup behind it would leave a run
	// that looks stuck, and the dump would straddle the swap, so it is refused
	// with the reason instead.
	if blocker := a.locks.gateHolder(keys); blocker != "" {
		return BackupRun{}, gateHeldError(strings.Join(targets, ", "), blocker)
	}
	run := BackupRun{
		ID:         uuid.NewString(),
		ConfigID:   cfg.ID,
		DatabaseID: cfg.DatabaseID,
		StorageID:  cfg.StorageID,
		Method:     cfg.Method,
		Status:     "queued",
		Encrypted:  cfg.Encrypted,
		ForceFull:  forceFull && cfg.Method == "physical",
		QueuedAt:   time.Now().UTC(),
	}
	if err := a.repo.Put(ctx, kindRun, run.ID, run); err != nil {
		return BackupRun{}, err
	}
	jobCtx, cancel := context.WithCancel(a.root)
	a.track(run.ID, cancel)
	go a.executeBackup(jobCtx, cfg, run, targets, db, cancel)
	return run, nil
}

// backupLockKeys are the lanes one run needs: every database its dump reads.
func backupLockKeys(instanceID string, targets []string) []string {
	keys := make([]string, 0, len(targets))
	for _, name := range targets {
		keys = append(keys, lockKey(instanceID, name))
	}
	return keys
}

func (a *App) executeBackup(ctx context.Context, cfg BackupConfig, run BackupRun, targets []string, db Database, cancel context.CancelFunc) {
	defer a.untrack(run.ID)
	// The run waits here until every database it reads is free. A backup is the
	// one task a structure change may cancel, so the lane keeps its cancel
	// function.
	lease, leaseErr := a.locks.acquire(ctx, backupLockKeys(db.ID, targets), lockTask{
		ID: run.ID, Kind: taskBackup, ParallelReads: cfg.AllowParallelReads,
	}, true, cancel)
	if leaseErr != nil {
		now := time.Now().UTC()
		run.FinishedAt = &now
		run.Status = "failed"
		run.Error = leaseErr.Error()
		if ctx.Err() != nil {
			run.Error = "cancelled"
		}
		_ = a.repo.Put(context.WithoutCancel(ctx), kindRun, run.ID, run)
		return
	}
	defer lease.Release()
	now := time.Now().UTC()
	run.Status = "running"
	run.StartedAt = now
	run.SharedRun = lease.parallel()
	_ = a.repo.Put(context.WithoutCancel(ctx), kindRun, run.ID, run)
	err := a.backupOnce(ctx, &cfg, &run)
	if err != nil && cfg.Method == "physical" && cfg.PhysicalCodec == "" && strings.Contains(err.Error(), "does not support compression") {
		cfg.PhysicalCodec = "gzip"
		run.FileName = ""
		err = a.backupOnce(ctx, &cfg, &run)
	}
	finished := time.Now().UTC()
	run.FinishedAt = &finished
	cancelled := ctx.Err() != nil
	if err != nil {
		run.Status = "failed"
		if cancelled {
			run.Error = "cancelled"
		} else {
			run.Error = err.Error()
		}
		cfg.FailCount++
	} else {
		run.Status = "success"
		run.Error = ""
		cfg.FailCount = 0
	}
	cfg.LastRunAt = &finished
	// The finished run is written before retention reads the runs, so this run
	// counts as one of the copies that stay. Otherwise a count of two would
	// keep two earlier runs and this one as well.
	_ = a.repo.Put(context.WithoutCancel(ctx), kindRun, run.ID, run)
	_ = a.repo.Put(context.WithoutCancel(ctx), kindConfig, cfg.ID, cfg)
	if err == nil {
		a.applyRetention(ctx, cfg)
		if cfg.Method == "physical" && cfg.WalEnabled {
			a.ensureWalStreamer(cfg)
		}
	}
	if !cancelled {
		a.notifyBackup(context.WithoutCancel(ctx), cfg, run)
	}
}

func (a *App) notifyBackup(ctx context.Context, cfg BackupConfig, run BackupRun) {
	name := a.databaseName(ctx, cfg.DatabaseID)
	took := ""
	if run.FinishedAt != nil {
		took = run.FinishedAt.Sub(run.StartedAt).Round(time.Second).String()
	}
	scope := ""
	if len(run.Objects) > 1 {
		var names []string
		for _, obj := range run.Objects {
			names = append(names, obj.Database)
		}
		scope = fmt.Sprintf("\n库：%d 个（%s），每库各一份快照", len(names), strings.Join(names, ", "))
	}
	if run.Status == "success" {
		a.notify(cfg.DatabaseID, notify.Message{
			Event:   notify.EventBackupSuccess,
			Heading: "备份成功：" + name,
			Text:    fmt.Sprintf("计划：%s%s\n大小：%s\n用时：%s\n文件：%s", cfg.Name, scope, formatBytes(run.Bytes), took, run.FileName),
		})
		return
	}
	text := fmt.Sprintf("计划：%s\n用时：%s\n错误：%s", cfg.Name, took, clipText(run.Error, 1500))
	if cfg.Retry && cfg.FailCount < cfg.MaxFailedTries {
		text += fmt.Sprintf("\n稍后重试（已失败 %d 次，上限 %d 次）", cfg.FailCount, cfg.MaxFailedTries)
	}
	a.notify(cfg.DatabaseID, notify.Message{Event: notify.EventBackupFailed, Heading: "备份失败：" + name, Text: text})
}

// backupTargets is the database list one run covers. A physical base backup is
// the whole instance in one stream, so it always covers the default database.
func backupTargets(cfg BackupConfig, db Database) ([]string, error) {
	if cfg.Method == "physical" {
		return []string{db.Database}, nil
	}
	names := cleanNames(&Scope{Databases: cfg.Databases})
	if len(names) == 0 {
		names = db.SelectedDatabases()
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("the connection has no database to back up")
	}
	return names, nil
}

func (a *App) backupOnce(ctx context.Context, cfg *BackupConfig, run *BackupRun) error {
	db, err := a.database(ctx, cfg.DatabaseID)
	if err != nil {
		return err
	}
	store, _, err := a.store(ctx, cfg.StorageID)
	if err != nil {
		return err
	}
	src, release, err := a.source(ctx, db, cfg.Method == "physical")
	if err != nil {
		return err
	}
	defer release()
	if cfg.Method == "physical" && src.Engine != engine.PostgreSQL && src.Engine != engine.MySQL {
		return fmt.Errorf("physical backup runs for PostgreSQL and MySQL only")
	}
	src.PhysicalCodec = cfg.PhysicalCodec
	if cfg.Method != "physical" {
		src.DumpMode = cfg.DumpTool
		src.Parallel = cfg.DumpWorkers
	}
	src.ExcludeTables = cfg.ExcludeTables
	src.IncludeSchemas = cfg.IncludeSchemas
	src.ExcludeTableData = cfg.ExcludeData
	if cfg.Method == "physical" {
		cleanup, prepErr := a.preparePhysical(ctx, cfg, run, &src)
		defer cleanup()
		if prepErr != nil {
			return prepErr
		}
		_ = a.repo.Put(context.WithoutCancel(ctx), kindRun, run.ID, run)
	}
	targets, err := backupTargets(*cfg, db)
	if err != nil {
		return err
	}
	// A logical MySQL run reads every database it covers from one read view.
	// The client dump mode keeps its own position per database, which is what
	// it can do.
	if (src.Engine == engine.MySQL || src.Engine == engine.MariaDB) && cfg.Method != "physical" && src.DumpMode != engine.DumpClient {
		snapshot, snapErr := engine.OpenMySQLSnapshot(ctx, src, targets, engine.DumpWorkers(src))
		if snapErr != nil {
			return snapErr
		}
		defer snapshot.Close()
		src.Snapshot = snapshot
	}
	fileID, err := uuid.Parse(run.ID)
	if err != nil {
		return err
	}
	// One database keeps the object key a single-database run always wrote. A
	// run with several databases puts each object under one prefix of its own,
	// so the objects of a run stay together and the manifest can name them.
	prefix := fmt.Sprintf("backups/%s/%s_%s", db.ID, run.StartedAt.UTC().Format("20060102T150405Z"), run.ID)
	ext := engineExtension(src)
	if cfg.Encrypted {
		ext += ".enc"
	}
	multi := len(targets) > 1
	run.Objects = nil
	run.Bytes = 0
	written := int64(0)
	var writtenKeys []string
	var first *backup.Result
	for _, name := range targets {
		one := src
		if multi {
			one.Database = name
		}
		key := prefix + ext
		if multi {
			key = prefix + "/" + name + ext
		}
		// The two readings bracket this database's dump. A login that may back
		// up but may not read the binary log records the error and the backup
		// still runs. A shared read view pins the position instead, so every
		// database of the run names the same one.
		var start engine.SnapshotPosition
		var snapshotInfo *engine.SnapshotInfo
		if src.Snapshot != nil {
			info := src.Snapshot.Info()
			snapshotInfo = &info
			start = info.Position
		} else {
			start = engine.ReadSnapshotPosition(ctx, one)
		}
		// The digest names the structure this object was read with. The lane
		// keeps a structure change out for the whole run, so the digest cannot
		// change under the dump.
		digest := engine.ReadSchemaDigest(ctx, one)
		result, dumpErr := backup.Run(ctx, one, cfg.Encrypted, a.master, fileID, store, key, cfg.MaxBackupSizeMB<<20, func(n int64) {
			run.Bytes = written + n
			_ = a.repo.Put(context.WithoutCancel(ctx), kindRun, run.ID, *run)
		})
		if dumpErr != nil {
			// A run that stops halfway is not a restore point, and retention
			// does not walk failed runs, so its objects are removed here.
			_ = a.deleteObjects(context.WithoutCancel(ctx), cfg.StorageID, writtenKeys...)
			run.Objects = nil
			run.Bytes = written
			return dumpErr
		}
		end := start
		if src.Snapshot == nil {
			end = engine.ReadSnapshotPosition(ctx, one)
		}
		run.Objects = append(run.Objects, RunObject{
			Snapshot: snapshotInfo,
			Database: one.Database,
			Key:      key,
			Bytes:    result.Bytes,
			SHA256:   result.SHA256,
			Codec:    result.Format.Name,
			Start:    &start,
			End:      &end,
			Schema:   &digest,
		})
		writtenKeys = append(writtenKeys, key)
		written += result.Bytes
		run.Bytes = written
		if first == nil {
			copied := result
			first = &copied
		}
	}
	if first == nil || len(run.Objects) == 0 {
		return fmt.Errorf("the run stored no object")
	}
	// The legacy single-object fields name the first object, which is the only
	// object when the scope holds one database.
	run.FileName = run.Objects[0].Key
	run.SHA256 = run.Objects[0].SHA256
	run.Codec = run.Objects[0].Codec
	if cfg.Method == "physical" {
		if err := a.savePhysicalResult(ctx, *cfg, run, *first, store); err != nil {
			return err
		}
	}
	if multi {
		if err := a.saveRunManifest(ctx, *cfg, db, run, store, prefix, src.Snapshot); err != nil {
			_ = a.deleteObjects(context.WithoutCancel(ctx), cfg.StorageID, writtenKeys...)
			return err
		}
	}
	return nil
}

// saveRunManifest stores the one object that names every database of a run.
func (a *App) saveRunManifest(ctx context.Context, cfg BackupConfig, db Database, run *BackupRun, store storage.Store, prefix string, snapshot *engine.MySQLSnapshot) error {
	body, err := json.MarshalIndent(buildRunManifest(cfg, db, *run, snapshot), "", "  ")
	if err != nil {
		return err
	}
	key := prefix + "/" + runManifestName
	if err := store.Put(ctx, key, bytes.NewReader(append(body, '\n'))); err != nil {
		return fmt.Errorf("save the run manifest: %w", err)
	}
	run.RunManifestKey = key
	_ = a.repo.Put(context.WithoutCancel(ctx), kindRun, run.ID, *run)
	return nil
}

// buildRunManifest is the restore point of a run with several databases. The
// snapshot block is the claim the run makes about the instant it read, and the
// consistency line says the same thing in a sentence.
func buildRunManifest(cfg BackupConfig, db Database, run BackupRun, snapshot *engine.MySQLSnapshot) RunManifest {
	method := run.Method
	if method == "" {
		method = cfg.Method
	}
	if method == "" {
		method = "logical"
	}
	manifest := RunManifest{
		RunID:       run.ID,
		ConfigID:    cfg.ID,
		DatabaseID:  cfg.DatabaseID,
		Instance:    db.Name,
		Engine:      db.Engine,
		Method:      method,
		Encrypted:   cfg.Encrypted,
		StartedAt:   run.StartedAt,
		FinishedAt:  run.FinishedAt,
		Consistency: "each database is its own snapshot; the databases of this run were not read at one instant",
	}
	if snapshot != nil {
		info := snapshot.Info()
		manifest.Snapshot = &info
		if info.Consistent {
			manifest.Consistency = fmt.Sprintf(
				"one read view: every database of this run was read from the same snapshot at %s position %d",
				info.Position.File, info.Position.Offset)
		} else {
			manifest.Consistency = "each database was opened in its own read view; the login could not take FLUSH TABLES WITH READ LOCK, so the databases are not one instant"
		}
	}
	for _, obj := range run.Objects {
		manifest.Databases = append(manifest.Databases, ManifestDatabase{
			Database: obj.Database,
			Key:      obj.Key,
			Bytes:    obj.Bytes,
			SHA256:   obj.SHA256,
			Codec:    obj.Codec,
			Start:    obj.Start,
			End:      obj.End,
			Schema:   obj.Schema,
			Snapshot: obj.Snapshot,
		})
	}
	return manifest
}

func engineExtension(src engine.Source) string {
	switch src.Engine {
	case engine.MySQL, engine.MariaDB:
		if src.Physical {
			return ".xbstream"
		}
		return ".sql.zst"
	case engine.MongoDB:
		return ".archive.gz"
	default:
		if src.Physical {
			return ".tar"
		}
		return ".dump"
	}
}

func (a *App) applyRetention(ctx context.Context, cfg BackupConfig) {
	runs, err := a.ListRuns(ctx)
	if err != nil {
		return
	}
	var items []retention.Item
	byID := map[string]BackupRun{}
	for _, run := range runs {
		if run.ConfigID != cfg.ID {
			continue
		}
		// A count and a GFS policy keep the failed and the cancelled runs and
		// only count the completed ones. A time window drops every run that
		// is older than the window, whatever its status was.
		if run.Status != "success" && cfg.Retention.Kind != retention.KindTime {
			continue
		}
		id, err := uuid.Parse(run.ID)
		if err != nil {
			continue
		}
		items = append(items, retention.Item{ID: id, CreatedAt: run.StartedAt, Bytes: run.Bytes})
		byID[run.ID] = run
	}
	expired := map[uuid.UUID]bool{}
	for _, id := range cfg.Retention.Expired(time.Now().UTC(), items) {
		expired[id] = true
	}
	var kept []retention.Item
	for _, item := range items {
		if !expired[item.ID] {
			kept = append(kept, item)
		}
	}
	for _, id := range retention.OverTotal(cfg.MaxTotalSizeMB<<20, kept) {
		expired[id] = true
	}
	for id := range expired {
		run := byID[id.String()]
		// A run owns one object per database plus its manifest. Retention works
		// on the run, so every object of an expired run goes with it and no
		// object is left behind.
		if err := a.deleteObjects(ctx, run.StorageID, runKeys(run)...); err != nil {
			// The object stays in the storage, so the run stays in the repo.
			// The error is kept on the run and the deletion is tried again
			// with the next pass.
			run.Error = "the stored object was not deleted: " + err.Error()
			_ = a.repo.Put(ctx, kindRun, run.ID, run)
			continue
		}
		_ = a.repo.Delete(ctx, kindRun, run.ID)
	}
}

// runKeys is every stored object a run owns: the objects of each database, the
// manifest that names them, and the sidecars of a physical chain.
func runKeys(run BackupRun) []string {
	candidates := []string{run.FileName, run.ManifestKey, run.RunManifestKey}
	for _, obj := range run.Objects {
		candidates = append(candidates, obj.Key)
	}
	var keys []string
	for _, key := range candidates {
		if key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

// deleteObjects removes the given keys from a storage. A key that is not in
// the storage is not an error. The caller keeps the metadata row when the
// call fails, so the deletion can be tried again later.
func (a *App) deleteObjects(ctx context.Context, storageID string, keys ...string) error {
	var wanted []string
	seen := map[string]bool{}
	for _, key := range keys {
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		wanted = append(wanted, key)
	}
	if len(wanted) == 0 {
		return nil
	}
	store, _, err := a.store(ctx, storageID)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return nil
		}
		return err
	}
	for _, key := range wanted {
		if err := store.Delete(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

// OpenRun reads the first object of a run. That is the whole run when its
// scope held one database.
func (a *App) OpenRun(ctx context.Context, id string) (io.ReadCloser, string, error) {
	return a.openRunObject(ctx, id, "")
}

// OpenRunDatabase reads the object that holds one database of a run.
func (a *App) OpenRunDatabase(ctx context.Context, id, database string) (io.ReadCloser, string, error) {
	return a.openRunObject(ctx, id, database)
}

// OpenManifest reads the manifest of a run with several databases.
func (a *App) OpenManifest(ctx context.Context, id string) (io.ReadCloser, string, error) {
	var run BackupRun
	if err := a.repo.Get(ctx, kindRun, id, &run); err != nil {
		return nil, "", err
	}
	if run.RunManifestKey == "" {
		return nil, "", fmt.Errorf("run %s holds one database and has no manifest", id)
	}
	store, _, err := a.store(ctx, run.StorageID)
	if err != nil {
		return nil, "", err
	}
	body, err := store.Open(ctx, run.RunManifestKey)
	if err != nil {
		return nil, "", err
	}
	return body, filepath.Base(run.RunManifestKey), nil
}

func (a *App) openRunObject(ctx context.Context, id, database string) (io.ReadCloser, string, error) {
	var run BackupRun
	if err := a.repo.Get(ctx, kindRun, id, &run); err != nil {
		return nil, "", err
	}
	if run.Status != "success" {
		return nil, "", fmt.Errorf("run is %s", run.Status)
	}
	key, codec, err := storedObject(run, database)
	if err != nil {
		return nil, "", err
	}
	store, _, err := a.store(ctx, run.StorageID)
	if err != nil {
		return nil, "", err
	}
	body, err := store.Open(ctx, key)
	if err != nil {
		return nil, "", err
	}
	format := engine.Format{Name: codec, CompressInPipeline: engine.CompressedInPipeline(codec)}
	plain, err := backup.OpenStored(a.master, format, run.Encrypted, body)
	if err != nil {
		body.Close()
		return nil, "", err
	}
	return struct {
		io.Reader
		io.Closer
	}{Reader: plain, Closer: body}, filepath.Base(key), nil
}

// storedObject picks the object of a run and the database it holds. A record
// written before scopes existed holds one object in FileName and no Objects
// list; a new run holds one entry per database.
func storedObject(run BackupRun, database string) (key, codec string, err error) {
	source, err := restoreSource(run, database)
	if err != nil {
		return "", "", err
	}
	if source == "" {
		return run.FileName, run.Codec, nil
	}
	for _, obj := range run.Objects {
		if obj.Database == source {
			return obj.Key, obj.Codec, nil
		}
	}
	return "", "", fmt.Errorf("database %s is not in this run", source)
}

// restoreSource is the database inside the run a restore reads. A run with
// several databases needs the operator to name one; a run with one database
// does not.
func restoreSource(run BackupRun, wanted string) (string, error) {
	if len(run.Objects) == 0 {
		// Written before scopes existed: one object, named by FileName.
		return "", nil
	}
	if len(run.Objects) == 1 {
		only := run.Objects[0].Database
		if wanted != "" && wanted != only {
			return "", fmt.Errorf("this run holds only %s", only)
		}
		return only, nil
	}
	if wanted == "" {
		var names []string
		for _, obj := range run.Objects {
			names = append(names, obj.Database)
		}
		return "", fmt.Errorf("this run holds %d databases (%s); choose one to restore", len(run.Objects), strings.Join(names, ", "))
	}
	for _, obj := range run.Objects {
		if obj.Database == wanted {
			return wanted, nil
		}
	}
	return "", fmt.Errorf("database %s is not in this run", wanted)
}

func rejectUnreadStorage(row Storage) error {
	if strings.EqualFold(row.Type, storage.TypeGoogleDrive) {
		return fmt.Errorf("table archive needs a storage that can be read back for MD5; Google Drive reads are not implemented")
	}
	return nil
}

func archiveDestination(store storage.Store) (archive.Destination, error) {
	if settings, ok := storage.AsS3(store); ok {
		return archive.NewS3Uploader(settings)
	}
	return storeDest{store}, nil
}

type storeDest struct{ store storage.Store }

func (d storeDest) Upload(ctx context.Context, key string, r io.Reader) error {
	return d.store.Put(ctx, key, r)
}
func (d storeDest) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return d.store.Open(ctx, key)
}
func (d storeDest) Exists(ctx context.Context, key string) (bool, error) {
	return d.store.Exists(ctx, key)
}

func (a *App) ListArchives(ctx context.Context) ([]ArchiveJob, error) {
	var rows []ArchiveJob
	if err := a.repo.List(ctx, kindArchive, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []ArchiveJob{}
	}
	return rows, nil
}

func (a *App) CreateArchivePlan(ctx context.Context, in ArchivePlan) (ArchivePlan, error) {
	db, err := a.database(ctx, in.DatabaseID)
	if err != nil {
		return ArchivePlan{}, err
	}
	if db.Engine != engine.MySQL && db.Engine != engine.MariaDB {
		return ArchivePlan{}, fmt.Errorf("table archive reads a MySQL or MariaDB cursor")
	}
	if _, row, err := a.store(ctx, in.StorageID); err != nil {
		return ArchivePlan{}, err
	} else if err := rejectUnreadStorage(row); err != nil {
		return ArchivePlan{}, err
	}
	if in.Name == "" {
		return ArchivePlan{}, fmt.Errorf("name is required")
	}
	if err := sqlident.ValidatePredicate(in.Where); err != nil {
		return ArchivePlan{}, err
	}
	year := in.Year
	if year == 0 {
		year = time.Now().UTC().Year()
	}
	if _, err := archive.ObjectKey(db.Database, in.Table, year, ""); err != nil {
		return ArchivePlan{}, err
	}
	if err := in.Schedule.Validate(); err != nil {
		return ArchivePlan{}, err
	}
	if in.BatchSize <= 0 {
		in.BatchSize = 5000
	}
	if in.PauseMS <= 0 {
		in.PauseMS = 200
	}
	if err := normalizeArchivePlan(&in); err != nil {
		return ArchivePlan{}, err
	}
	in.ID = uuid.NewString()
	in.Enabled = true
	in.CreatedAt = time.Now().UTC()
	if err := a.repo.Put(ctx, kindArchivePlan, in.ID, in); err != nil {
		return ArchivePlan{}, err
	}
	a.Audit(ctx, "archive.plan.create", fmt.Sprintf("%s → %s.%s", in.Name, db.Name, in.Table))
	return in, nil
}

func (a *App) ListArchivePlans(ctx context.Context) ([]ArchivePlan, error) {
	var rows []ArchivePlan
	if err := a.repo.List(ctx, kindArchivePlan, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []ArchivePlan{}
	}
	return rows, nil
}

func (a *App) GetArchivePlan(ctx context.Context, id string) (ArchivePlan, error) {
	var plan ArchivePlan
	err := a.repo.Get(ctx, kindArchivePlan, id, &plan)
	return plan, err
}

func (a *App) DeleteArchivePlan(ctx context.Context, id string) error {
	plan, err := a.GetArchivePlan(ctx, id)
	if err != nil {
		return err
	}
	if err := a.repo.Delete(ctx, kindArchivePlan, id); err != nil {
		return err
	}
	a.Audit(ctx, "archive.plan.delete", plan.Name)
	return nil
}

// UpdateArchivePlan replaces schedule fields and the enabled flag. LastRunAt stays.
func (a *App) UpdateArchivePlan(ctx context.Context, id string, in ArchivePlan) (ArchivePlan, error) {
	existing, err := a.GetArchivePlan(ctx, id)
	if err != nil {
		return ArchivePlan{}, err
	}
	db, err := a.database(ctx, in.DatabaseID)
	if err != nil {
		return ArchivePlan{}, err
	}
	if db.Engine != engine.MySQL && db.Engine != engine.MariaDB {
		return ArchivePlan{}, fmt.Errorf("table archive reads a MySQL or MariaDB cursor")
	}
	if _, row, err := a.store(ctx, in.StorageID); err != nil {
		return ArchivePlan{}, err
	} else if err := rejectUnreadStorage(row); err != nil {
		return ArchivePlan{}, err
	}
	if in.Name == "" {
		return ArchivePlan{}, fmt.Errorf("name is required")
	}
	if err := sqlident.ValidatePredicate(in.Where); err != nil {
		return ArchivePlan{}, err
	}
	if err := in.Schedule.Validate(); err != nil {
		return ArchivePlan{}, err
	}
	if in.BatchSize <= 0 {
		in.BatchSize = 5000
	}
	if in.PauseMS <= 0 {
		in.PauseMS = 200
	}
	if err := normalizeArchivePlan(&in); err != nil {
		return ArchivePlan{}, err
	}
	in.ID = existing.ID
	in.CreatedAt = existing.CreatedAt
	in.LastRunAt = existing.LastRunAt
	if err := a.repo.Put(ctx, kindArchivePlan, in.ID, in); err != nil {
		return ArchivePlan{}, err
	}
	a.Audit(ctx, "archive.plan.update", in.Name)
	return in, nil
}

func (a *App) RunArchivePlan(ctx context.Context, id string) (ArchiveJob, error) {
	plan, err := a.GetArchivePlan(ctx, id)
	if err != nil {
		return ArchiveJob{}, err
	}
	job, err := a.runOrResumePlanPass(ctx, plan, time.Now().UTC())
	if err != nil {
		return ArchiveJob{}, err
	}
	a.Audit(ctx, "archive.plan.run", plan.Name)
	return job, nil
}

// runOrResumePlanPass continues the pass a plan left unfinished, and starts a
// new one only when the plan has none. A stopped or failed pass is the same
// rows half read: starting another job over them would archive them a second
// time under a new stamp.
func (a *App) runOrResumePlanPass(ctx context.Context, plan ArchivePlan, now time.Time) (ArchiveJob, error) {
	jobs, err := a.ListArchives(ctx)
	if err != nil {
		return ArchiveJob{}, err
	}
	if unfinished := latestUnfinishedPass(jobs, plan.ID); unfinished != nil {
		return a.ResumeArchive(ctx, unfinished.ID)
	}
	return a.StartArchive(ctx, archiveJobOfPlan(plan, now))
}

// latestUnfinishedPass is the newest pass of one plan that stopped with its
// batches sealed or failed, or nil when the plan has none.
func latestUnfinishedPass(jobs []ArchiveJob, planID string) *ArchiveJob {
	var latest *ArchiveJob
	for i := range jobs {
		job := &jobs[i]
		if job.PlanID != planID {
			continue
		}
		if job.Status != ArchiveStopped && job.Status != ArchiveFailed {
			continue
		}
		if latest == nil || startedAt(*latest).Before(startedAt(*job)) {
			latest = job
		}
	}
	return latest
}

func startedAt(job ArchiveJob) time.Time {
	if !job.StartedAt.IsZero() {
		return job.StartedAt
	}
	if job.QueuedAt != nil {
		return *job.QueuedAt
	}
	return time.Time{}
}

// archiveJobOfPlan is the job a plan submits. The plan's year 0 means this
// run's UTC year; the job never carries 0, because the object key is built
// from it.
func archiveJobOfPlan(plan ArchivePlan, now time.Time) ArchiveJob {
	year := plan.Year
	if year == 0 {
		year = now.UTC().Year()
	}
	return ArchiveJob{
		PlanID: plan.ID, DatabaseID: plan.DatabaseID, StorageID: plan.StorageID,
		Table: plan.Table, Where: plan.Where, Year: year,
		BatchSize: plan.BatchSize, PauseMS: plan.PauseMS, Purge: plan.Purge,
		Retries: plan.Retries, RunTimeSeconds: plan.RunTimeSeconds,
		MaxLagSeconds: plan.MaxLagSeconds, MaxThreadsRunning: plan.MaxThreadsRunning,
		SleepCoef: plan.SleepCoef,
	}
}

func (a *App) ColdQuery(ctx context.Context, in ColdRequest) ([]coldquery.Row, error) {
	db, err := a.database(ctx, in.DatabaseID)
	if err != nil {
		return nil, err
	}
	if db.Engine != engine.MySQL && db.Engine != engine.MariaDB {
		return nil, fmt.Errorf("cold query reads MySQL or MariaDB archives")
	}
	if !sqlident.Valid(in.Table) {
		return nil, fmt.Errorf("table name must be a plain identifier")
	}
	store, row, err := a.store(ctx, in.StorageID)
	if err != nil {
		return nil, err
	}
	req := coldquery.Request{Database: db.Database, Table: in.Table, Where: in.Where, Limit: in.Limit}
	if root, ok := storage.AsLocal(store); ok {
		req.LocalGlob = filepath.Join(root, "dms_archives", db.Database, in.Table, "*.parquet")
	} else if settings, ok := storage.AsS3(store); ok {
		req.Bucket = settings.Bucket
		req.Region = settings.Region
		req.Endpoint = settings.Endpoint
		req.AccessKey = settings.AccessKey
		req.SecretKey = settings.SecretKey
		req.PathStyle = !settings.VirtualHost
		req.UseSSL = !strings.HasPrefix(settings.Endpoint, "http://")
		req.SkipTLS = settings.SkipTLS
		req.Prefix = settings.Prefix
	} else {
		return nil, fmt.Errorf("cold query reads a filesystem, S3, Qiniu, OSS or GCS archive (%s is %s)", row.Name, row.Type)
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	return coldquery.Query(ctx, req)
}

func (a *App) ListDDL(ctx context.Context) ([]DDLRun, error) {
	var rows []DDLRun
	if err := a.repo.List(ctx, kindDDL, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []DDLRun{}
	}
	return rows, nil
}

func (a *App) GetDDL(ctx context.Context, id string) (DDLRun, error) {
	var run DDLRun
	err := a.repo.Get(ctx, kindDDL, id, &run)
	return run, err
}

func (a *App) DDLEvents(id string) (<-chan []byte, func()) { return a.hub.Subscribe(id) }

func (a *App) DeleteRun(ctx context.Context, id string) error {
	var run BackupRun
	if err := a.repo.Get(ctx, kindRun, id, &run); err != nil {
		return err
	}
	if run.Status == "running" {
		return fmt.Errorf("backup is running")
	}
	if err := a.deleteObjects(ctx, run.StorageID, runKeys(run)...); err != nil {
		// The object stays in the storage, so the run stays in the repo.
		return fmt.Errorf("the stored object was not deleted: %w", err)
	}
	if err := a.repo.Delete(ctx, kindRun, id); err != nil {
		return err
	}
	a.Audit(ctx, "backup.delete", run.FileName)
	return nil
}

func (a *App) ListRestores(ctx context.Context) ([]RestoreRun, error) {
	var rows []RestoreRun
	if err := a.repo.List(ctx, kindRestore, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []RestoreRun{}
	}
	return rows, nil
}

func (a *App) StartRestore(ctx context.Context, backupID string, target RestoreTarget) (RestoreRun, error) {
	var run BackupRun
	if err := a.repo.Get(ctx, kindRun, backupID, &run); err != nil {
		return RestoreRun{}, err
	}
	if run.Status != "success" {
		return RestoreRun{}, fmt.Errorf("run is %s", run.Status)
	}
	engineName, err := restoreEngine(run.Codec)
	if err != nil {
		return RestoreRun{}, err
	}
	if run.Codec == engine.MySQLPhysicalFormat {
		if strings.TrimSpace(target.DataDir) == "" {
			return RestoreRun{}, fmt.Errorf("a MySQL physical backup is the whole instance; give the restore a target data directory")
		}
		if target.SSH != nil && target.SSH.Host != "" && target.SSH.User == "" {
			return RestoreRun{}, fmt.Errorf("the restore host needs an SSH user")
		}
		if target.Username == "" {
			return RestoreRun{}, fmt.Errorf("the check reads the restored copy, so it needs a MySQL login that exists in that copy")
		}
	} else if target.Host == "" || target.Port == 0 || target.Username == "" || target.Database == "" {
		return RestoreRun{}, fmt.Errorf("restore target needs host, port, username and database")
	}
	source, err := restoreSource(run, target.SourceDatabase)
	if err != nil {
		return RestoreRun{}, err
	}
	if source != "" && source == target.Database {
		return RestoreRun{}, fmt.Errorf("restore target %s would be the source database; give the restored copy another name", target.Database)
	}
	if run.Codec == engine.MySQLPhysicalFormat && target.Port != 0 && source != "" {
		// The restored instance answers on the target port, so the row check
		// reads the copy rather than the instance the backup came from.
		target.Database = source
	}
	clampRestoreParallel(run.Codec, &target)
	job := RestoreRun{
		ID:             uuid.NewString(),
		BackupID:       run.ID,
		DatabaseID:     run.DatabaseID,
		Engine:         engineName,
		Database:       target.Database,
		SourceDatabase: source,
		Status:         "running",
		StartedAt:      time.Now().UTC(),
	}
	if err := a.repo.Put(ctx, kindRestore, job.ID, job); err != nil {
		return RestoreRun{}, err
	}
	detail := fmt.Sprintf("%s → %s:%d/%s", run.FileName, target.Host, target.Port, target.Database)
	if source != "" && source != run.FileName {
		detail = fmt.Sprintf("%s (%s) → %s:%d/%s", run.FileName, source, target.Host, target.Port, target.Database)
	}
	a.Audit(ctx, "restore.start", detail)
	jobCtx, cancel := context.WithCancel(a.root)
	a.track(job.ID, cancel)
	go a.executeRestore(jobCtx, run, job, target)
	return job, nil
}

func (a *App) executeRestore(ctx context.Context, run BackupRun, job RestoreRun, target RestoreTarget) {
	defer a.untrack(job.ID)
	report, stats, err := a.restoreOnce(ctx, run, job.SourceDatabase, target)
	now := time.Now().UTC()
	job.FinishedAt = &now
	job.Report = report
	job.Streamed = stats.Streamed
	job.StagedBytes = stats.StagedBytes
	job.StagingDir = stats.StagingDir
	cancelled := ctx.Err() != nil
	if err != nil {
		job.Status = "failed"
		if cancelled {
			job.Error = "cancelled"
		} else {
			job.Error = err.Error()
		}
	} else {
		job.Status = "success"
	}
	_ = a.repo.Put(context.WithoutCancel(ctx), kindRestore, job.ID, job)
	if cancelled {
		return
	}
	name := a.databaseName(context.WithoutCancel(ctx), run.DatabaseID)
	text := fmt.Sprintf("目标：%s:%d/%s\n备份：%s", target.Host, target.Port, target.Database, run.FileName)
	if report != "" {
		text += "\n校验：" + report
	}
	if job.Status == "success" {
		a.notify(run.DatabaseID, notify.Message{Event: notify.EventRestoreSuccess, Heading: "恢复成功：" + name, Text: text})
		return
	}
	a.notify(run.DatabaseID, notify.Message{Event: notify.EventRestoreFailed, Heading: "恢复失败：" + name, Text: text + "\n错误：" + clipText(job.Error, 1500)})
}

func (a *App) restoreOnce(ctx context.Context, run BackupRun, source string, target RestoreTarget) (string, engine.RestoreStats, error) {
	if run.Codec == engine.MySQLPhysicalFormat {
		body, _, err := a.openRunObject(ctx, run.ID, source)
		if err != nil {
			return "", engine.RestoreStats{}, err
		}
		defer body.Close()
		report, err := a.restoreMySQLPhysical(ctx, body, target)
		return report, engine.RestoreStats{Streamed: true}, err
	}
	src := engine.Source{
		Engine:       restoreEngineName(run.Codec),
		Host:         target.Host,
		Port:         target.Port,
		User:         target.Username,
		Password:     target.Password,
		Database:     target.Database,
		SSL:          target.SSL,
		Parallel:     target.Parallel,
		ArchiveBytes: run.Bytes,
	}
	src.Verify = target.Verify
	format := engine.Format{Name: run.Codec, CompressInPipeline: engine.CompressedInPipeline(run.Codec)}
	// Every pass opens the stored object again. A PostgreSQL restore asks
	// twice, so the archive is read from storage twice and never copied.
	open := func() (io.ReadCloser, error) {
		body, _, err := a.openRunObject(ctx, run.ID, source)
		return body, err
	}
	stats, report, err := engine.Restore(ctx, src, format, open)
	if err != nil {
		return "", stats, err
	}
	if !report.Empty() {
		line := fmt.Sprintf("tables=%d rows=%d", report.Tables, report.Rows)
		if report.Digest != "" {
			line += " digest=" + report.Digest
		}
		if report.Detail != "" {
			line += "; " + report.Detail
		}
		return line, stats, nil
	}
	if !target.Verify {
		return "", stats, nil
	}
	probe, err := verifyRestore(ctx, src)
	return probe, stats, err
}

func clampRestoreParallel(codec string, target *RestoreTarget) {
	if codec != "pg-custom" {
		target.Parallel = 0
	}
}

func restoreEngine(codec string) (string, error) {
	switch codec {
	case "mysql-sql", "mariadb-sql", "mysql-native", "mariadb-native", "pg-custom", "mongo-archive":
		return restoreEngineName(codec), nil
	case engine.MySQLPhysicalFormat:
		// A MySQL physical backup unpacks into a data directory and starts a
		// second server there, so it is not piped into a database name.
		return engine.MySQL, nil
	default:
		if strings.HasPrefix(codec, "pg-base") {
			return "", fmt.Errorf("a physical base backup is restored from the downloaded tar, not piped into a live server")
		}
		return "", fmt.Errorf("format %q cannot be restored", codec)
	}
}

func restoreEngineName(codec string) string {
	switch codec {
	case "mysql-sql", "mysql-native":
		return engine.MySQL
	case "mariadb-sql", "mariadb-native":
		return engine.MariaDB
	case "mongo-archive":
		return engine.MongoDB
	default:
		return engine.PostgreSQL
	}
}

func (a *App) Schedule(ctx context.Context) {
	a.startEnabledWalStreamers(ctx)
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.schedulePass(ctx)
		}
	}
}

func (a *App) startEnabledWalStreamers(ctx context.Context) {
	configs, err := a.ListConfigs(ctx)
	if err != nil {
		return
	}
	for _, cfg := range configs {
		if cfg.Enabled && cfg.Method == "physical" && cfg.WalEnabled {
			a.ensureWalStreamer(cfg)
		}
	}
}

func (a *App) schedulePass(ctx context.Context) {
	configs, err := a.ListConfigs(ctx)
	if err != nil {
		return
	}
	runs, _ := a.ListRuns(ctx)
	running := map[string]bool{}
	for _, run := range runs {
		// A run that is queued for its database's lane is in flight as well;
		// starting a second one for the same plan would queue twice.
		if run.Status == "running" || run.Status == "queued" {
			running[run.ConfigID] = true
		}
	}
	now := time.Now().UTC()
	for _, cfg := range configs {
		if !cfg.Enabled || running[cfg.ID] {
			continue
		}
		due := cfg.Schedule.IsDue(now, cfg.LastRunAt)
		retry := cfg.Retry && cfg.FailCount > 0 && cfg.FailCount < cfg.MaxFailedTries && cfg.LastRunAt != nil && now.Sub(*cfg.LastRunAt) >= 2*time.Minute
		if !due && !retry {
			continue
		}
		_, _ = a.startBackup(ctx, cfg.ID, false)
	}
	a.scheduleArchivePass(ctx, now)
	a.scheduleFilePass(ctx, now)
}

// scheduleFilePass starts the file plans whose slot arrived. A plan with a
// snapshot already running is skipped, because two restic runs on one
// repository would race on the same index files.
func (a *App) scheduleFilePass(ctx context.Context, now time.Time) {
	plans, err := a.ListFilePlans(ctx)
	if err != nil {
		return
	}
	snapshots, _ := a.ListFileSnapshots(ctx)
	running := map[string]bool{}
	for _, snapshot := range snapshots {
		if snapshot.Status == "running" {
			running[snapshot.PlanID] = true
		}
	}
	for _, plan := range plans {
		if !plan.Enabled || running[plan.ID] {
			continue
		}
		if !plan.Schedule.IsDue(now, plan.LastRunAt) {
			continue
		}
		_, _ = a.StartFileBackup(ctx, plan.ID)
	}
}

func (a *App) scheduleArchivePass(ctx context.Context, now time.Time) {
	plans, err := a.ListArchivePlans(ctx)
	if err != nil {
		return
	}
	jobs, _ := a.ListArchives(ctx)
	running := map[string]bool{}
	unfinished := map[string]*ArchiveJob{}
	for i := range jobs {
		job := &jobs[i]
		if job.PlanID == "" {
			continue
		}
		// A job queued for its lane, staging, or purging is in flight: a
		// second job for the same plan would walk the same rows twice.
		switch job.Status {
		case ArchiveQueued, ArchiveRunning, ArchivePurging:
			running[job.PlanID] = true
		case ArchiveStopped, ArchiveFailed:
			if latest := unfinished[job.PlanID]; latest == nil || startedAt(*latest).Before(startedAt(*job)) {
				unfinished[job.PlanID] = job
			}
		}
	}
	for _, plan := range plans {
		if !plan.Enabled || running[plan.ID] {
			continue
		}
		if !plan.Schedule.IsDue(now, plan.LastRunAt) {
			continue
		}
		if pass := unfinished[plan.ID]; pass != nil {
			// The next tick continues a pass that stopped at its run-time
			// limit or failed, instead of walking the same rows again. A
			// sentinel stop is the operator asking for a stop, so that pass
			// waits for them to resume it or to disable the plan.
			if pass.Status == ArchiveStopped && pass.StopReason == "sentinel" {
				continue
			}
			_, _ = a.ResumeArchive(ctx, pass.ID)
			continue
		}
		_, _ = a.StartArchive(ctx, archiveJobOfPlan(plan, now))
	}
}
