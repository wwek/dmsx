package app

import (
	"encoding/json"
	"strings"
	"time"

	"dmsx/internal/engine"
	"dmsx/internal/healthcheck"
	"dmsx/internal/onlineddl"
	"dmsx/internal/retention"
	"dmsx/internal/schedule"
)

const (
	kindDatabase    = "database"
	kindStorage     = "storage"
	kindConfig      = "backup_config"
	kindRun         = "backup_run"
	kindArchive     = "archive_job"
	kindArchivePlan = "archive_plan"
	kindArchivePart = "archive_batch"
	kindArcRestore  = "archive_restore"
	kindDDL         = "ddl_run"
	kindOperator    = "operator"
	kindRestore     = "restore"
	kindNotifier    = "notifier"
	kindHealth      = "health_state"
	kindAudit       = "audit"
	kindWalSegment  = "wal_segment"
	kindFilePlan    = "file_plan"
	kindFileSnap    = "file_snapshot"
	kindFileCheck   = "file_check"
	kindFileRestore = "file_restore"
	kindFileForget  = "file_forget"
)

// WalSegment is one uploaded WAL file for a physical database.
type WalSegment struct {
	ID         string    `json:"id"`
	DatabaseID string    `json:"databaseId"`
	StorageID  string    `json:"storageId"`
	Name       string    `json:"name"`
	ObjectKey  string    `json:"objectKey"`
	Bytes      int64     `json:"bytes"`
	TimelineID int       `json:"timelineId"`
	UploadedAt time.Time `json:"uploadedAt"`
}

// Scope is the set of databases on one instance that dmsx may touch. A
// connection identifies an instance; the databases are a selection on it.
type Scope struct {
	Databases []string `json:"databases"`
}

type Database struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Engine      string `json:"engine"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Username    string `json:"username"`
	Password    string `json:"password,omitempty"`
	HasPassword bool   `json:"hasPassword"`
	// Database is the default database of the instance. It is the fallback for
	// a statement that names no schema, and it is the only field a record
	// written before Scope existed carries.
	Database        string `json:"database"`
	Scope           *Scope `json:"scope,omitempty"`
	SSL             bool   `json:"ssl"`
	Version         string `json:"version"`
	IncludeTriggers bool   `json:"includeTriggers"`
	IncludeEvents   bool   `json:"includeEvents"`
	SSH             *SSH   `json:"ssh,omitempty"`
	// HealthCheck is nil for the default: probe every minute, three failures
	// before unavailable, notify on change.
	HealthCheck *healthcheck.Config `json:"healthCheck,omitempty"`
	CreatedAt   time.Time           `json:"createdAt"`
}

// SelectedDatabases is the connection scope. A record written before Scope
// existed holds one name in Database, so it reads as a scope of one.
func (d Database) SelectedDatabases() []string {
	names := cleanNames(d.Scope)
	if len(names) == 0 && d.Database != "" {
		return []string{d.Database}
	}
	return names
}

// normalizeScope writes the default database into the scope and the first
// scope name into the default database, so both spellings name the same set.
func (d *Database) normalizeScope() {
	names := cleanNames(d.Scope)
	if d.Database != "" && !containsName(names, d.Database) {
		names = append([]string{d.Database}, names...)
	}
	if len(names) == 0 {
		return
	}
	if d.Database == "" {
		d.Database = names[0]
	}
	d.Scope = &Scope{Databases: names}
}

func cleanNames(scope *Scope) []string {
	if scope == nil {
		return nil
	}
	var names []string
	for _, name := range scope.Databases {
		name = strings.TrimSpace(name)
		if name == "" || containsName(names, name) {
			continue
		}
		names = append(names, name)
	}
	return names
}

func containsName(names []string, name string) bool {
	for _, item := range names {
		if item == name {
			return true
		}
	}
	return false
}

func (d Database) healthConfig() healthcheck.Config {
	if d.HealthCheck == nil {
		return healthcheck.Default()
	}
	return *d.HealthCheck
}

// Notifier is one delivery channel. Empty DatabaseIDs means every database.
type Notifier struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Type        string          `json:"type"`
	Settings    json.RawMessage `json:"settings"`
	Events      []string        `json:"events"`
	DatabaseIDs []string        `json:"databaseIds"`
	LastSentAt  *time.Time      `json:"lastSentAt,omitempty"`
	LastError   string          `json:"lastError"`
	CreatedAt   time.Time       `json:"createdAt"`
}

type AuditEntry struct {
	ID     string    `json:"id"`
	At     time.Time `json:"at"`
	Action string    `json:"action"`
	Detail string    `json:"detail"`
}

type SSH struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password,omitempty"`
	Key      string `json:"key,omitempty"`
}

type Storage struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Type      string          `json:"type"`
	Settings  json.RawMessage `json:"settings"`
	CreatedAt time.Time       `json:"createdAt"`
}

type BackupConfig struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	DatabaseID string `json:"databaseId"`
	StorageID  string `json:"storageId"`
	Method     string `json:"method"`
	// Databases is the scope of this plan. Empty means every database of the
	// connection, which is what a plan written before scopes existed keeps.
	Databases      []string          `json:"databases,omitempty"`
	Schedule       schedule.Schedule `json:"schedule"`
	Retention      retention.Policy  `json:"retention"`
	Encrypted      bool              `json:"encrypted"`
	ExcludeTables  []string          `json:"excludeTables"`
	IncludeSchemas []string          `json:"includeSchemas"`
	ExcludeData    []string          `json:"excludeTableData"`
	// AllowParallelReads lets this plan's runs read their databases beside
	// another backup that also allows it. A single reader per database is the
	// default, and every run that shares one records it.
	AllowParallelReads bool   `json:"allowParallelReads,omitempty"`
	PhysicalCodec      string `json:"physicalCodec"`
	// PhysicalMode is empty or "full" for full-only base backups. "full_incr"
	// takes a full first, then PG 17+ incremental backups that need a parent
	// backup_manifest sidecar.
	PhysicalMode string `json:"physicalMode,omitempty"`
	// DumpTool picks the MySQL logical writer: empty or "native" is dmsx's own
	// dump, "client" runs mysqldump or mariadb-dump.
	DumpTool string `json:"dumpTool,omitempty"`
	// DumpWorkers is how many tables one native MySQL or MariaDB dump reads at
	// once. 0 uses the default. It is not a restore's pg_restore -j; that one
	// is RestoreTarget.Parallel.
	DumpWorkers int `json:"dumpWorkers,omitempty"`
	// WalEnabled starts pg_receivewal for this plan's database after the first
	// successful physical backup. Segments upload under wal/{databaseId}/.
	WalEnabled bool `json:"walEnabled,omitempty"`
	// MaxBackupSizeMB stops one backup that grows past it. MaxTotalSizeMB
	// deletes this plan's oldest backups once their sum passes it. 0 is no cap.
	MaxBackupSizeMB int64      `json:"maxBackupSizeMb"`
	MaxTotalSizeMB  int64      `json:"maxTotalSizeMb"`
	Enabled         bool       `json:"enabled"`
	Retry           bool       `json:"retry"`
	MaxFailedTries  int        `json:"maxFailedTries"`
	FailCount       int        `json:"failCount"`
	LastRunAt       *time.Time `json:"lastRunAt,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
}

type BackupRun struct {
	ID         string `json:"id"`
	ConfigID   string `json:"configId"`
	DatabaseID string `json:"databaseId"`
	StorageID  string `json:"storageId"`
	Status     string `json:"status"`
	// FileName, Bytes, SHA256 and Codec describe the first object of the run,
	// which is the whole run when the scope has one database.
	FileName   string     `json:"fileName"`
	Codec      string     `json:"codec"`
	Method     string     `json:"method,omitempty"` // logical | physical
	Encrypted  bool       `json:"encrypted"`
	Bytes      int64      `json:"bytes"`
	SHA256     string     `json:"sha256"`
	Error      string     `json:"error"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`

	// Objects lists one stored object per database of the run, so a restore
	// can pick one database out of a multi-database run.
	Objects []RunObject `json:"objects,omitempty"`
	// RunManifestKey is the manifest naming every object of a run with more
	// than one database. It is empty for a single-database run, and it is not
	// the PostgreSQL physical backup_manifest below.
	RunManifestKey string `json:"runManifestKey,omitempty"`

	// Physical chain fields. Empty for logical dumps.
	PhysicalKind string `json:"physicalKind,omitempty"` // FULL | INCR
	ParentRunID  string `json:"parentRunId,omitempty"`
	RootRunID    string `json:"rootRunId,omitempty"`
	StartLSN     string `json:"startLsn,omitempty"`
	StopLSN      string `json:"stopLsn,omitempty"`
	TimelineID   int    `json:"timelineId,omitempty"`
	SystemID     uint64 `json:"systemId,omitempty"`
	ManifestKey  string `json:"manifestKey,omitempty"`
	// ForceFull skips the incremental parent for one physical run.
	ForceFull bool `json:"forceFull,omitempty"`

	// QueuedAt is when the operator asked for this run. StartedAt is when the
	// database's lane was granted, which is later when another task held it.
	QueuedAt time.Time `json:"queuedAt,omitempty"`
	// SharedRun is set when this run shared its databases with another backup,
	// which happens only when both plans allow it. It is not the plan's
	// DumpWorkers and not a restore's Parallel.
	SharedRun bool `json:"sharedRun,omitempty"`
}

// RunObject is one stored object of a backup run and the database it holds.
type RunObject struct {
	Database string `json:"database"`
	Key      string `json:"key"`
	Bytes    int64  `json:"bytes"`
	SHA256   string `json:"sha256"`
	Codec    string `json:"codec"`
	// Start and End are the log positions dmsx read around this database's
	// dump. The snapshot lies between them; neither one pins it exactly.
	Start *engine.SnapshotPosition `json:"start,omitempty"`
	End   *engine.SnapshotPosition `json:"end,omitempty"`
	// Schema is the digest of the structure the dump was read with, and
	// SchemaTables the number of tables in it. A run records it so a later
	// reader can tell which version of the structure this object holds.
	Schema *engine.SchemaDigest `json:"schema,omitempty"`
	// Snapshot is the read view the object was written from: the lock that
	// made it one instant, the binary log position and the GTID set.
	Snapshot *engine.SnapshotInfo `json:"snapshot,omitempty"`
}

// RunManifest is the object that names every database of a run with more than
// one database. It keeps the run addressable as one restore point even though
// each database is its own dump.
type RunManifest struct {
	RunID       string               `json:"runId"`
	ConfigID    string               `json:"configId"`
	DatabaseID  string               `json:"databaseId"`
	Instance    string               `json:"instance"`
	Engine      string               `json:"engine"`
	Method      string               `json:"method,omitempty"` // logical | physical
	Encrypted   bool                 `json:"encrypted"`
	StartedAt   time.Time            `json:"startedAt"`
	FinishedAt  *time.Time           `json:"finishedAt,omitempty"`
	Consistency string               `json:"consistency"`
	Snapshot    *engine.SnapshotInfo `json:"snapshot,omitempty"`
	Databases   []ManifestDatabase   `json:"databases"`
}

// ManifestDatabase is one database entry of RunManifest.
type ManifestDatabase struct {
	Database string                   `json:"database"`
	Key      string                   `json:"key"`
	Bytes    int64                    `json:"bytes"`
	SHA256   string                   `json:"sha256"`
	Codec    string                   `json:"codec"`
	Start    *engine.SnapshotPosition `json:"start,omitempty"`
	End      *engine.SnapshotPosition `json:"end,omitempty"`
	Schema   *engine.SchemaDigest     `json:"schema,omitempty"`
	Snapshot *engine.SnapshotInfo     `json:"snapshot,omitempty"`
}

type RestoreTarget struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	Database string `json:"database"`
	SSL      bool   `json:"ssl"`
	// SourceDatabase picks one database out of a multi-database run. It is
	// required when the run holds more than one, and ignored when it holds one.
	SourceDatabase string `json:"sourceDatabase,omitempty"`
	// Parallel is pg_restore -j. Values above 1 stage the dump to a temp file.
	// Only a restore uses this name: the plan's native dump workers are
	// BackupConfig.DumpWorkers and a run's shared marker is BackupRun.SharedRun.
	Parallel int `json:"parallel,omitempty"`
	// Verify runs a post-restore probe and records a short report.
	Verify bool `json:"verify,omitempty"`
	// DataDir is where a MySQL physical backup is unpacked. A physical backup
	// is the whole instance, so it is restored into a directory, not into a
	// database name. Port above then starts a second server on that copy so
	// dmsx can read it back; that server is stopped when the check ends.
	DataDir string `json:"dataDir,omitempty"`
	// SSH runs the restore commands on the host that holds DataDir. Nil means
	// dmsx runs them itself.
	SSH *SSH `json:"ssh,omitempty"`
}

type RestoreRun struct {
	ID         string `json:"id"`
	BackupID   string `json:"backupId"`
	DatabaseID string `json:"databaseId"`
	Engine     string `json:"engine"`
	Database   string `json:"database"`
	// SourceDatabase is the database inside the run that was restored.
	SourceDatabase string `json:"sourceDatabase,omitempty"`
	Status         string `json:"status"`
	Error          string `json:"error"`
	Report         string `json:"report,omitempty"`
	// Streamed is true when the dump went from storage to the tool without a
	// local copy. StagingDir is set only for a restore that needed one.
	Streamed    bool       `json:"streamed"`
	StagedBytes int64      `json:"stagedBytes,omitempty"`
	StagingDir  string     `json:"stagingDir,omitempty"`
	StartedAt   time.Time  `json:"startedAt"`
	FinishedAt  *time.Time `json:"finishedAt,omitempty"`
}

// The statuses an archive job moves through. Staging writes objects and
// never deletes a row; purging is the separate stage that does.
const (
	ArchiveQueued  = "queued"
	ArchiveRunning = "running"
	ArchiveStaged  = "staged"
	ArchiveStopped = "stopped"
	ArchivePurging = "purging"
	ArchivePurged  = "purged"
	ArchiveFailed  = "failed"
)

type ArchivePlan struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	DatabaseID string `json:"databaseId"`
	StorageID  string `json:"storageId"`
	Table      string `json:"table"`
	Where      string `json:"where"`
	Year       int    `json:"year"` // 0 = UTC year of the run
	BatchSize  int    `json:"batchSize"`
	PauseMS    int    `json:"pauseMs"`
	// Purge runs the purge stage right after staging, for every job of this
	// plan. It is off by default: a plan stages and waits for an operator.
	Purge bool `json:"purge,omitempty"`
	// The low-impact knobs a run inherits. See ArchiveJob for what each one
	// does; 0 keeps the default.
	Retries           int               `json:"retries,omitempty"`
	RunTimeSeconds    int               `json:"runTimeSeconds,omitempty"`
	MaxLagSeconds     int               `json:"maxLagSeconds,omitempty"`
	MaxThreadsRunning int               `json:"maxThreadsRunning,omitempty"`
	SleepCoef         float64           `json:"sleepCoef,omitempty"`
	Enabled           bool              `json:"enabled"`
	Schedule          schedule.Schedule `json:"schedule"`
	LastRunAt         *time.Time        `json:"lastRunAt,omitempty"`
	CreatedAt         time.Time         `json:"createdAt"`
}

// ArchiveJob is one staging pass and, when asked for, its purge.
type ArchiveJob struct {
	ID         string `json:"id"`
	PlanID     string `json:"planId,omitempty"`
	DatabaseID string `json:"databaseId"`
	StorageID  string `json:"storageId"`
	Table      string `json:"table"`
	Where      string `json:"where"`
	// Database is the schema this job archives, fixed when the job is
	// created, so changing the connection's default database does not move a
	// resumed pass to another schema.
	Database  string `json:"database,omitempty"`
	Year      int    `json:"year"`
	BatchSize int    `json:"batchSize"`
	PauseMS   int    `json:"pauseMs"`
	// Purge asks for the purge stage to follow staging in this job. Without
	// it the job stops at staged and the rows stay in the primary table.
	Purge bool `json:"purge,omitempty"`
	// Retries is the attempts a fetch or a delete gets while the row is
	// locked elsewhere. RunTimeSeconds stops staging once the pass has run
	// that long, so a schedule can share one big table over several passes.
	// MaxLagSeconds and MaxThreadsRunning hold the pass while the server is
	// over them. SleepCoef scales the pause with the last batch's duration.
	Retries           int     `json:"retries,omitempty"`
	RunTimeSeconds    int     `json:"runTimeSeconds,omitempty"`
	MaxLagSeconds     int     `json:"maxLagSeconds,omitempty"`
	MaxThreadsRunning int     `json:"maxThreadsRunning,omitempty"`
	SleepCoef         float64 `json:"sleepCoef,omitempty"`
	// Sentinel is the file that stops staging between batches. dmsx fills it
	// under its data directory when the field is empty.
	Sentinel string `json:"sentinel,omitempty"`

	Status string `json:"status"`
	Phase  string `json:"phase,omitempty"`
	// Stamp names this run's objects; batches of a resumed pass keep it.
	Stamp        string   `json:"stamp,omitempty"`
	ManifestKey  string   `json:"manifestKey,omitempty"`
	Batches      int      `json:"batches"`
	ObjectKey    string   `json:"objectKey"`
	ObjectKeys   []string `json:"objectKeys,omitempty"`
	MD5          string   `json:"md5"`
	RowsArchived int64    `json:"rowsArchived"`
	// RowsDeleted is the purge stage's count. Staging leaves it at zero.
	RowsDeleted int64 `json:"rowsDeleted"`

	// PurgeStatus is empty, running, done, stopped or failed. It is separate
	// from Status because a purge can stop and be started again.
	PurgeStatus string `json:"purgeStatus,omitempty"`
	PurgeError  string `json:"purgeError,omitempty"`
	// StopReason names a graceful staging stop: sentinel or run_time.
	StopReason string `json:"stopReason,omitempty"`
	// Waits, LastLagSeconds and LastThreadsRunning are what the throttle saw.
	Waits              int    `json:"waits,omitempty"`
	LastLagSeconds     int64  `json:"lastLagSeconds,omitempty"`
	LastThreadsRunning int64  `json:"lastThreadsRunning,omitempty"`
	LastRestoreID      string `json:"lastRestoreId,omitempty"`

	Error string `json:"error"`
	Log   string `json:"log"`
	// QueuedAt is when the operator submitted the job; StartedAt is when the
	// database's lane was granted, and WaitedFor names what it queued behind.
	QueuedAt   *time.Time `json:"queuedAt,omitempty"`
	WaitedFor  string     `json:"waitedFor,omitempty"`
	StartedAt  time.Time  `json:"startedAt"`
	StagedAt   *time.Time `json:"stagedAt,omitempty"`
	PurgedAt   *time.Time `json:"purgedAt,omitempty"`
	ResumedAt  *time.Time `json:"resumedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// ArchiveBatch is one sealed batch: the checkpoint a resumed pass starts
// after, and the row range the purge stage deletes.
type ArchiveBatch struct {
	ID        string    `json:"id"`
	JobID     string    `json:"jobId"`
	Number    int       `json:"number"`
	ObjectKey string    `json:"objectKey"`
	MD5       string    `json:"md5"`
	Rows      int64     `json:"rows"`
	FirstKey  []string  `json:"firstKey"`
	LastKey   []string  `json:"lastKey"`
	AfterKey  []string  `json:"afterKey"`
	SealedAt  time.Time `json:"sealedAt"`

	DeletedRows  int64      `json:"deletedRows,omitempty"`
	PurgedAt     *time.Time `json:"purgedAt,omitempty"`
	PurgeError   string     `json:"purgeError,omitempty"`
	RestoredRows int64      `json:"restoredRows,omitempty"`
	RestoredAt   *time.Time `json:"restoredAt,omitempty"`
}

// ArchiveRestore is one restore of an archived run. A dry run counts the rows
// it would write and touches nothing.
type ArchiveRestore struct {
	ID         string     `json:"id"`
	JobID      string     `json:"jobId"`
	DatabaseID string     `json:"databaseId"`
	Database   string     `json:"database"`
	Table      string     `json:"table"`
	DryRun     bool       `json:"dryRun"`
	Status     string     `json:"status"`
	Batches    int        `json:"batches"`
	Rows       int64      `json:"rows"`
	Inserted   int64      `json:"inserted"`
	Error      string     `json:"error"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// ArchiveRestoreRequest is the operator's restore of an archived run. An empty
// host, port or username means the job's own connection.
type ArchiveRestoreRequest struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	Database string `json:"database"`
	Table    string `json:"table"`
	// Apply writes the rows. Without it the restore is a dry run that counts
	// what it would write.
	Apply bool `json:"apply"`
}

// DDLRun is one structure change. Its phase says where it is, because "running"
// covers everything from waiting for a lane to waiting for a human to release
// the cut-over.
type DDLRun struct {
	ID         string `json:"id"`
	DatabaseID string `json:"databaseId"`
	Statement  string `json:"statement"`
	// Schema is the database the statement acts on: the one it names, or the
	// connection's default when it names none.
	Schema    string `json:"schema"`
	Table     string `json:"table"`
	Alter     string `json:"alter"`
	Tool      string `json:"tool"`
	Execute   bool   `json:"execute"`
	ChunkSize int    `json:"chunkSize"`
	// Preempt cancels a running backup on the same database instead of waiting
	// for it. A backup is the only task that may be cancelled this way.
	Preempt bool `json:"preempt,omitempty"`
	// AllowConcurrentTables lets this run migrate beside another table's
	// migration on the same database. Both runs must allow it.
	AllowConcurrentTables bool `json:"allowConcurrentTables,omitempty"`
	// CutoverTimeoutSeconds is how long a copied table waits for the operator
	// before the run stops without swapping anything. 0 means the default.
	CutoverTimeoutSeconds int `json:"cutoverTimeoutSeconds,omitempty"`
	// SkipCutoverChecks turns off the row count and checksum comparison that
	// the cut-over waits for. It is recorded on the run when it is set.
	SkipCutoverChecks bool `json:"skipCutoverChecks,omitempty"`
	// AllowUnattendedCutover is what an operator sets to run
	// pt-online-schema-change to the end, because that tool swaps the tables on
	// its own and cannot wait for a person.
	AllowUnattendedCutover bool `json:"allowUnattendedCutover,omitempty"`
	// ReplicaServerID is the binlog connection this run's tool opens.
	ReplicaServerID uint32 `json:"replicaServerId,omitempty"`

	Status  string  `json:"status"`
	Phase   string  `json:"phase"`
	Copied  int64   `json:"copied"`
	Total   int64   `json:"total"`
	Percent float64 `json:"percent"`
	ETA     string  `json:"eta"`
	Error   string  `json:"error"`
	Log     string  `json:"log"`

	// FastPath records the INSTANT or INPLACE attempt and why it did not apply.
	FastPath *onlineddl.FastPath `json:"fastPath,omitempty"`
	// GhostTable and OldTable are the tool's shadow and rollback tables.
	GhostTable string `json:"ghostTable,omitempty"`
	OldTable   string `json:"oldTable,omitempty"`
	// WaitedFor names the task this run queued behind, when it did.
	WaitedFor string `json:"waitedFor,omitempty"`
	// GateRows and GateChecksum are the live table and the copy as the gate
	// compared them: the row count and the checksum of the key columns, which
	// is what the swap was allowed on. The key columns compare across the
	// column type the change introduces; a checksum over every column would
	// not, because the copy stores the new type.
	GateRows      int64      `json:"gateRows,omitempty"`
	GateChecksum  string     `json:"gateChecksum,omitempty"`
	GateCheckedAt *time.Time `json:"gateCheckedAt,omitempty"`
	// SwapRows and SwapChecksum are the table as the swap left it. A rollback
	// returns the table to this state; rows written since make the numbers
	// differ, and the rollback then refuses instead of dropping them.
	SwapRows      int64      `json:"swapRows,omitempty"`
	SwapChecksum  string     `json:"swapChecksum,omitempty"`
	SwapCheckedAt *time.Time `json:"swapCheckedAt,omitempty"`
	// CutoverReleasedAt is when the operator released the swap.
	CutoverReleasedAt *time.Time `json:"cutoverReleasedAt,omitempty"`
	// Panicked is set when the run was stopped without cleanup, which leaves
	// the ghost table behind.
	Panicked bool `json:"panicked,omitempty"`

	RollbackStatus string     `json:"rollbackStatus,omitempty"`
	RollbackError  string     `json:"rollbackError,omitempty"`
	RolledBackAt   *time.Time `json:"rolledBackAt,omitempty"`

	// QueuedAt is when the operator submitted the run; StartedAt is when the
	// database's lane was granted.
	QueuedAt   time.Time  `json:"queuedAt,omitempty"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// FilePlan is one set of directories on this machine backed up as restic
// snapshots into one repository.
//
// A path is read where dmsx runs. A directory on another host is not a source:
// mount it here, or the run would silently back up nothing.
type FilePlan struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	StorageID string `json:"storageId"`
	// Paths are absolute directories or files to snapshot.
	Paths []string `json:"paths"`
	// Excludes are restic exclude patterns, which understand **.
	Excludes  []string          `json:"excludes"`
	Schedule  schedule.Schedule `json:"schedule"`
	Retention retention.Policy  `json:"retention"`
	Enabled   bool              `json:"enabled"`
	// AutoForget applies Retention and prunes after a successful backup.
	// Forgetting deletes snapshots, so it is off unless the operator turns it
	// on; the manual endpoint runs the same policy as a dry run first.
	AutoForget bool `json:"autoForget"`
	// CheckReadData is the share of stored data a scheduled check reads back,
	// for example "5%". Empty checks the structure without reading data.
	CheckReadData string `json:"checkReadData"`
	// RepositoryPassword is write-only. Set it to open a repository that
	// already exists; blank generates one on create and keeps the stored one
	// on update.
	RepositoryPassword string `json:"repositoryPassword,omitempty"`
	// PasswordCipher is the repository password, sealed with master.key. It
	// leaves this package only as the password file restic reads.
	PasswordCipher string     `json:"passwordCipher,omitempty"`
	HasPassword    bool       `json:"hasPassword"`
	LastRunAt      *time.Time `json:"lastRunAt,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
}

// Public hides the sealed repository password, as the connection rows do.
func (p FilePlan) Public() FilePlan {
	out := p
	out.HasPassword = p.PasswordCipher != ""
	out.PasswordCipher = ""
	out.RepositoryPassword = ""
	return out
}

// FileSnapshot is one snapshot dmsx took, with the progress restic reported
// while it ran.
type FileSnapshot struct {
	ID         string `json:"id"`
	PlanID     string `json:"planId"`
	Repository string `json:"repository"`
	// SnapshotID is restic's snapshot id, empty until the snapshot exists.
	SnapshotID string `json:"snapshotId"`
	ShortID    string `json:"shortId"`
	// Status is running, success, partial or failed. Partial means the
	// snapshot exists and some source files could not be read.
	Status     string   `json:"status"`
	Error      string   `json:"error"`
	ExitCode   int      `json:"exitCode,omitempty"`
	FileErrors []string `json:"fileErrors,omitempty"`
	Paths      []string `json:"paths"`
	Excludes   []string `json:"excludes"`

	Percent     float64 `json:"percent"`
	FilesDone   int64   `json:"filesDone"`
	TotalFiles  int64   `json:"totalFiles"`
	BytesDone   int64   `json:"bytesDone"`
	TotalBytes  int64   `json:"totalBytes"`
	CurrentFile string  `json:"currentFile,omitempty"`

	FilesNew        int64 `json:"filesNew"`
	FilesChanged    int64 `json:"filesChanged"`
	FilesUnmodified int64 `json:"filesUnmodified"`
	// DataAdded is what the repository did not hold yet: the difference
	// between a first backup and the one after it.
	DataAdded  int64 `json:"dataAdded"`
	DurationMS int64 `json:"durationMs"`

	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// FileCheck is one repository check: the structure, or that share of the
// stored data read back and decrypted.
type FileCheck struct {
	ID             string     `json:"id"`
	PlanID         string     `json:"planId"`
	Status         string     `json:"status"`
	ReadDataSubset string     `json:"readDataSubset,omitempty"`
	Report         string     `json:"report"`
	Error          string     `json:"error"`
	StartedAt      time.Time  `json:"startedAt"`
	FinishedAt     *time.Time `json:"finishedAt,omitempty"`
}

// FileRestore is one snapshot restored into a new directory.
type FileRestore struct {
	ID               string     `json:"id"`
	PlanID           string     `json:"planId"`
	SnapshotRecordID string     `json:"snapshotRecordId"`
	SnapshotID       string     `json:"snapshotId"`
	Target           string     `json:"target"`
	Include          []string   `json:"include,omitempty"`
	Verify           bool       `json:"verify"`
	Status           string     `json:"status"`
	Error            string     `json:"error"`
	Report           string     `json:"report"`
	StartedAt        time.Time  `json:"startedAt"`
	FinishedAt       *time.Time `json:"finishedAt,omitempty"`
}

// FileForget is one retention decision, dry run or applied.
type FileForget struct {
	ID         string     `json:"id"`
	PlanID     string     `json:"planId"`
	DryRun     bool       `json:"dryRun"`
	Prune      bool       `json:"prune"`
	Policy     string     `json:"policy"`
	Status     string     `json:"status"`
	Kept       []string   `json:"kept"`
	Removed    []string   `json:"removed"`
	Error      string     `json:"error"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

type ColdRequest struct {
	DatabaseID string `json:"databaseId"`
	StorageID  string `json:"storageId"`
	Table      string `json:"table"`
	Where      string `json:"where"`
	Limit      int    `json:"limit"`
}
