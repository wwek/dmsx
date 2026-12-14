package app

import (
	"encoding/json"
	"strings"
	"time"

	"dmsx/internal/engine"
	"dmsx/internal/healthcheck"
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
	kindDDL         = "ddl_run"
	kindOperator    = "operator"
	kindRestore     = "restore"
	kindNotifier    = "notifier"
	kindHealth      = "health_state"
	kindAudit       = "audit"
	kindWalSegment  = "wal_segment"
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
	PhysicalCodec  string            `json:"physicalCodec"`
	// PhysicalMode is empty or "full" for full-only base backups. "full_incr"
	// takes a full first, then PG 17+ incremental backups that need a parent
	// backup_manifest sidecar.
	PhysicalMode string `json:"physicalMode,omitempty"`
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
}

// RunManifest is the object that names every database of a run with more than
// one database. It keeps the run addressable as one restore point even though
// each database is its own dump.
type RunManifest struct {
	RunID       string             `json:"runId"`
	ConfigID    string             `json:"configId"`
	DatabaseID  string             `json:"databaseId"`
	Instance    string             `json:"instance"`
	Engine      string             `json:"engine"`
	Encrypted   bool               `json:"encrypted"`
	StartedAt   time.Time          `json:"startedAt"`
	FinishedAt  *time.Time         `json:"finishedAt,omitempty"`
	Consistency string             `json:"consistency"`
	Databases   []ManifestDatabase `json:"databases"`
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
	Parallel int `json:"parallel,omitempty"`
	// Verify runs a post-restore probe and records a short report.
	Verify bool `json:"verify,omitempty"`
}

type RestoreRun struct {
	ID         string `json:"id"`
	BackupID   string `json:"backupId"`
	DatabaseID string `json:"databaseId"`
	Engine     string `json:"engine"`
	Database   string `json:"database"`
	// SourceDatabase is the database inside the run that was restored.
	SourceDatabase string     `json:"sourceDatabase,omitempty"`
	Status         string     `json:"status"`
	Error          string     `json:"error"`
	Report         string     `json:"report,omitempty"`
	StartedAt      time.Time  `json:"startedAt"`
	FinishedAt     *time.Time `json:"finishedAt,omitempty"`
}

type ArchivePlan struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	DatabaseID  string            `json:"databaseId"`
	StorageID   string            `json:"storageId"`
	Table       string            `json:"table"`
	Where       string            `json:"where"`
	Year        int               `json:"year"` // 0 = UTC year of the run
	BatchSize   int               `json:"batchSize"`
	PauseMS     int               `json:"pauseMs"`
	DeleteAfter bool              `json:"deleteAfter"`
	Enabled     bool              `json:"enabled"`
	Schedule    schedule.Schedule `json:"schedule"`
	LastRunAt   *time.Time        `json:"lastRunAt,omitempty"`
	CreatedAt   time.Time         `json:"createdAt"`
}

type ArchiveJob struct {
	ID           string     `json:"id"`
	PlanID       string     `json:"planId,omitempty"`
	DatabaseID   string     `json:"databaseId"`
	StorageID    string     `json:"storageId"`
	Table        string     `json:"table"`
	Where        string     `json:"where"`
	Year         int        `json:"year"`
	BatchSize    int        `json:"batchSize"`
	PauseMS      int        `json:"pauseMs"`
	DeleteAfter  bool       `json:"deleteAfter"`
	Status       string     `json:"status"`
	Phase        string     `json:"phase,omitempty"`
	ObjectKey    string     `json:"objectKey"`
	ObjectKeys   []string   `json:"objectKeys,omitempty"`
	MD5          string     `json:"md5"`
	RowsArchived int64      `json:"rowsArchived"`
	RowsDeleted  int64      `json:"rowsDeleted"`
	Error        string     `json:"error"`
	Log          string     `json:"log"`
	StartedAt    time.Time  `json:"startedAt"`
	FinishedAt   *time.Time `json:"finishedAt,omitempty"`
}

type DDLRun struct {
	ID         string     `json:"id"`
	DatabaseID string     `json:"databaseId"`
	Statement  string     `json:"statement"`
	Table      string     `json:"table"`
	Alter      string     `json:"alter"`
	Tool       string     `json:"tool"`
	Execute    bool       `json:"execute"`
	ChunkSize  int        `json:"chunkSize"`
	Status     string     `json:"status"`
	Copied     int64      `json:"copied"`
	Total      int64      `json:"total"`
	Percent    float64    `json:"percent"`
	ETA        string     `json:"eta"`
	Error      string     `json:"error"`
	Log        string     `json:"log"`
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
