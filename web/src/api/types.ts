export type Session = {
  configured: boolean
  authenticated: boolean
  version?: string
}

export type HealthCheckConfig = {
  enabled: boolean
  notify: boolean
  intervalMinutes: number
  failuresBeforeDown: number
}

export type Scope = {
  databases: string[]
}

export type Database = {
  id: string
  name: string
  engine: string
  host: string
  port: number
  username: string
  database: string
  scope?: Scope
  version?: string
  ssl?: boolean
  includeTriggers?: boolean
  includeEvents?: boolean
  healthCheck?: HealthCheckConfig
  ssh?: {
    host?: string
    port?: number
    user?: string
  }
}

/** One database an instance reports, with the catalog's table and row estimate. */
export type DiscoveredDatabase = {
  name: string
  tables?: number
  rows?: number
}

/** The databases a login can reach, and the system databases it never may. */
export type DatabaseDiscovery = {
  engine: string
  databases: DiscoveredDatabase[]
  system: string[]
}

export type Storage = {
  id: string
  name: string
  type: string
  settings?: Record<string, string | number | boolean>
}

export type HealthAttempt = {
  status: string
  at?: string
  error?: string
}

export type HealthCheck = {
  databaseId: string
  status: string
  checkedAt?: string
  attempts?: HealthAttempt[]
}

export type BackupConfig = {
  id: string
  name: string
  databaseId: string
  storageId: string
  method: string
  /** Empty means every database of the connection. */
  databases?: string[]
  enabled?: boolean
  encrypted?: boolean
  retry?: boolean
  schedule?: {
    type?: string
    timeOfDay?: string
    cronExpression?: string
    weekday?: number
    dayOfMonth?: number
  }
  retention?: {
    kind?: string
    period?: string
    count?: number
    gfs?: {
      hours: number
      days: number
      weeks: number
      months: number
      years: number
    }
  }
  excludeTables?: string[]
  includeSchemas?: string[]
  excludeTableData?: string[]
  /** "native" (or empty) is the dmsx writer, "client" runs mysqldump. */
  dumpTool?: string
  /** How many tables one native MySQL/MariaDB dump reads at once. 0 is the default. */
  dumpWorkers?: number
  maxBackupSizeMb?: number
  maxTotalSizeMb?: number
  maxFailedTries?: number
  failCount?: number
  lastRunAt?: string
  physicalMode?: string
  physicalCodec?: string
  walEnabled?: boolean
  /** Lets this plan's runs read a database beside another backup that also allows it. */
  allowParallelReads?: boolean
}

export type SnapshotPosition = {
  kind: string
  file?: string
  offset?: number
  gtid?: string
  lsn?: string
  readAt?: string
  error?: string
}

/** One stored object of a run and the database it holds. */
export type RunObject = {
  database: string
  key: string
  bytes?: number
  sha256?: string
  codec?: string
  start?: SnapshotPosition
  end?: SnapshotPosition
  /** Digest of the structure the dump was read with. */
  schema?: {
    sha256?: string
    tables?: number
    readAt?: string
    error?: string
  }
}

export type BackupRun = {
  id: string
  configId?: string
  databaseId?: string
  storageId?: string
  status: string
  startedAt?: string
  finishedAt?: string
  fileName?: string
  bytes?: number
  codec?: string
  encrypted?: boolean
  sha256?: string
  error?: string
  objects?: RunObject[]
  runManifestKey?: string
  physicalKind?: string
  /** logical | physical; the codec already differs, this states the mode. */
  method?: string
  startLsn?: string
  stopLsn?: string
  timelineId?: number
  parentRunId?: string
  rootRunId?: string
  forceFull?: boolean
  systemId?: number
  manifestKey?: string
  /** When the operator asked for the run; startedAt is when it got the database. */
  queuedAt?: string
  /** True when another backup shared this run's databases. */
  sharedRun?: boolean
}

export type RestoreRun = {
  id: string
  backupId?: string
  databaseId?: string
  engine?: string
  database: string
  /** The database inside the run that was restored. */
  sourceDatabase?: string
  status: string
  error?: string
  report?: string
  /** True when the dump went from storage to the tool without a local copy. */
  streamed?: boolean
  /** Bytes staged locally for a restore that needed a seekable archive. */
  stagedBytes?: number
  /** Where the archive was staged; it is removed before the restore returns. */
  stagingDir?: string
  startedAt?: string
  finishedAt?: string
}

export type ArchivePlan = {
  id: string
  name: string
  databaseId: string
  storageId: string
  lastRunAt?: string
  table: string
  where: string
  year: number
  batchSize: number
  pauseMs?: number
  purge?: boolean
  retries?: number
  runTimeSeconds?: number
  maxLagSeconds?: number
  maxThreadsRunning?: number
  sleepCoef?: number
  enabled?: boolean
  schedule?: {
    type?: string
    timeOfDay?: string
    cronExpression?: string
    weekday?: number
    dayOfMonth?: number
  }
}

export type ArchiveJob = {
  id: string
  planId?: string
  databaseId?: string
  storageId?: string
  table: string
  year: number
  database?: string
  status: string
  phase?: string
  objectKey?: string
  objectKeys?: string[]
  manifestKey?: string
  batches?: number
  md5?: string
  rowsArchived?: number
  rowsDeleted?: number
  purgeStatus?: string
  purgeError?: string
  stopReason?: string
  waits?: number
  lastThreadsRunning?: number
  error?: string
  queuedAt?: string
  waitedFor?: string
  startedAt?: string
  stagedAt?: string
  purgedAt?: string
  finishedAt?: string
}

export type ArchiveBatch = {
  id: string
  jobId: string
  number: number
  objectKey: string
  md5: string
  rows: number
  firstKey?: string[]
  lastKey?: string[]
  deletedRows?: number
  purgedAt?: string
  purgeError?: string
}

export type WalSegment = {
  id: string
  databaseId: string
  name: string
  objectKey: string
  bytes: number
  timelineId?: number
  uploadedAt?: string
}

export type DdlFastPath = {
  algorithm?: string
  applied?: boolean
  rowVersions?: number
  reason?: string
  elapsed?: string
}

export type DdlRun = {
  id: string
  databaseId?: string
  schema?: string
  table?: string
  statement?: string
  tool?: string
  execute?: boolean
  chunkSize?: number
  preempt?: boolean
  allowConcurrentTables?: boolean
  cutoverTimeoutSeconds?: number
  skipCutoverChecks?: boolean
  replicaServerId?: number
  status: string
  phase?: string
  copied?: number
  total?: number
  percent?: number
  eta?: string
  error?: string
  log?: string
  fastPath?: DdlFastPath
  ghostTable?: string
  oldTable?: string
  waitedFor?: string
  gateRows?: number
  gateChecksum?: string
  swapRows?: number
  swapChecksum?: string
  cutoverReleasedAt?: string
  panicked?: boolean
  rollbackStatus?: string
  rollbackError?: string
  rolledBackAt?: string
  queuedAt?: string
  startedAt?: string
  finishedAt?: string
}

export type Notifier = {
  id: string
  name: string
  type: string
  settings?: Record<string, unknown>
  events?: string[]
  databaseIds?: string[]
  lastSentAt?: string
  lastError?: string
}

export type AuditEntry = {
  id: string
  at: string
  action: string
  detail?: string
}

/** What a physical backup needs on this connection's host, and why not. */
export type PhysicalTool = {
  engine: string
  available: boolean
  reason?: string
  tool?: string
  server?: string
}
