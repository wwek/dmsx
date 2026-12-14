# Architecture

dmsx is one process. It backs up MySQL, MariaDB, PostgreSQL and MongoDB, snapshots directories with restic, archives old MySQL rows, answers cold queries, and runs online DDL. The browser talks to that same process over a Gin HTTP API. The console is a Vite + React build, made by `npm run build` in `web/` and embedded from `internal/server/ui` at compile time; the bundle is not in the repository, and `internal/server/ui/.gitkeep` is what keeps the embed directive valid in a checkout that never built it.

The shape follows the decisions in Databasus that stay useful for a single-operator tool: one process owns the work, dump bytes never land in a local staging file, engine code does not know about HTTP, and secrets are encrypted at rest. dmsx reimplements those behaviors in its own packages. Databasus under `.local/databasus` is a reference for behavior, not a tree to copy.

## System

```
browser
   │
   ▼
dmsx process
   Gin HTTP API, scheduler, embedded pages
   SQLite metadata repo + master key
   │
   ├── MySQL / MariaDB protocol writer (logical dumps); client tools (pg_dump, pg_basebackup, mongodump, mysqldump fallback, gh-ost)
   ├── restic (file snapshots)
   ├── SSH command execution on a database host (xtrabackup, xbstream)
   └── storage (filesystem, S3, GCS, Azure, OSS, Swift, SSH, Qiniu)
```

- One process. There is no worker, no separate admin service, and no internal PostgreSQL.
- The metadata repo in `DMSX_DATA` remembers connections, plans and outcomes. Backup payloads are not rows in that database.
- Database client tools come from the machine, or from the container image. dmsx does not ship a copy of every server version. MySQL and MariaDB logical dumps are written in-process over the protocol; the client tools stay for the per-plan fallback and for the other engines. The package script embeds the official gh-ost release into the dmsx executable.
- Backups run from this process over the network, or through an SSH local port forward. A MySQL physical backup is the exception: `xtrabackup` reads and writes the server's own files, so dmsx starts it on the database host over SSH and keeps only its stdout. Nothing of dmsx is installed on the database host.

## Layout

Dependencies point one way: `cmd/dmsx` → `internal/app` → engines, storage, backup, archive, cold query, online DDL → small libraries.

| Path | Owns |
| --- | --- |
| `cmd/dmsx` | process entry, listen address, data directory |
| `internal/app` | metadata repo records, scheduling, job lifecycle |
| `internal/repo` | SQLite metadata store (connections, plans, runs) |
| `internal/server` | Gin HTTP API, session cookie, embedded pages |
| `internal/engine` | native dump and restore tools |
| `internal/backup` | the pipe from dump stdout to storage |
| `internal/storage` | destinations |
| `internal/schedule`, `internal/retention` | when a plan runs, which copies stay |
| `internal/streamcrypt`, `internal/secret` | backup encryption and field encryption |
| `internal/filebackup` | the restic client: repository, snapshots, check, forget, restore, diff |
| `internal/scratch` | the one place a short-lived file is created: under the data directory |
| `internal/archive`, `internal/coldquery`, `internal/onlineddl` | the other two jobs |

`internal/engine` does not import `internal/app` or `internal/server`. A storage implementation does not know which database produced the bytes.

## Whole-database backup

A connection is one instance. The databases it covers are a selection on it (`Database.Scope.databases`), and the single `Database` field stays as the default database that DDL and archive fall back to. A record written before scopes existed carries only that field and reads as a scope of one; nothing rewrites it.

`POST /api/databases/:id/discover` asks the server for the databases the stored login can reach: `SHOW DATABASES` on MySQL and MariaDB, `pg_database` without the templates on PostgreSQL, and `listDatabases` through `mongosh` on MongoDB. The catalog trims the answer to that login's grants, so a limited account lists only its own databases. System databases (`information_schema`, `performance_schema`, `mysql`, `sys`; `template0`, `template1`, `postgres`; `admin`, `local`, `config`) come back on a separate list that the console folds away as not selectable, and `validateConnection` and `validateConfig` refuse them, so an API call cannot put one into a scope or a plan.

A due plan starts one backup. A plan names its own databases, and an empty list means the connection scope. A MySQL or MariaDB logical plan reads every database it covers from one read view: `FLUSH TABLES WITH READ LOCK` holds writes off while each worker connection opens a consistent snapshot, the binary log position and the GTID set are read while those views exist, and the lock is released. The manifest records the lock, the position and the GTID set in one sentence. A login without `RELOAD` cannot take the lock: the run still happens, the views open one after another, and `consistent` in the manifest is false. Non-transactional tables (MyISAM and the like) are outside the read view and are listed by name. A PostgreSQL or MongoDB run dumps one database at a time, so each database is its own snapshot, and for those engines dmsx claims no single instant across the instance. The native writer streams table by table into one pipe. Plain SQL is compressed with zstd in that pipe. An optional AES-GCM stream seals the bytes. Storage reads the pipe and uploads it. A slow upload stalls the dump. The disk does not hold a second full copy.

Three parallelism-shaped fields stay separate and named for what they mean: a plan's `dumpWorkers` is how many tables one native MySQL or MariaDB dump reads at once, a run's `sharedRun` marks that the run shared its databases with another backup, and a restore target's `parallel` is `pg_restore -j`. Only `parallel` belongs to a restore; the other two never share its name.

A run stores one object per database. One database keeps the key `backups/<connectionID>/<stamp>_<runID>.sql.zst`. Several databases put each object under `backups/<connectionID>/<stamp>_<runID>/<database>.sql.zst` and add one `manifest.json` beside them, recording each database's key, bytes, SHA-256 and the log position read before and after that dump (`SHOW BINARY LOG STATUS` or `SHOW MASTER STATUS` plus `gtid_executed` on MySQL, `pg_current_wal_lsn()` on PostgreSQL). The position is read through the same login, so a backup user that may not read the log records the reason instead, and the backup still runs. `mysqldump --databases` is not used, so a single database's object carries no `CREATE DATABASE` or `USE` and restores into another database name.

Retention and deletion work on a run: the objects of every database, the manifest, and the physical sidecars go together, and a run that fails halfway has the objects it already wrote removed.

Engines:

- MySQL and MariaDB logical: dmsx's own MySQL-protocol writer and restorer (`mysql-native` / `mariadb-native`, the default). `mysqldump` / `mariadb-dump` remain as a per-plan fallback (`dumpTool: client`). Plain SQL is compressed with zstd in the pipeline.
- MySQL physical: `xtrabackup --backup --stream=xbstream` on the database host, codec `mysql-xbstream`, pipeline zstd. Full only.
- PostgreSQL logical: `pg_dump -Fc`
- PostgreSQL physical: `pg_basebackup` tar on stdout, including the WAL fetched for that base backup. A reconstructed `backup_manifest` sidecar enables PG 17+ incremental chains (`full_incr` plans).
- MongoDB: `mongodump --archive --gzip`

A MySQL physical run is the whole instance in one stream, so it stores one object with no `manifest.json`: the record's `method`, `codec` (`mysql-xbstream`) and `physicalKind` (`FULL`) are what distinguish it from a logical dump of the same connection, and the stream carries xtrabackup's own `xtrabackup_checkpoints` and `xtrabackup_binlog_info` for the restore. `physicalMode` is forced to `full` and `physicalCodec` is cleared, because the pipeline does the compression and xtrabackup's increments need the parent's files on the database host. The tool's login is written on the command's stdin into a `0700` directory the remote script removes on exit, so the password is not a process argument on either machine.

`GET /api/databases/:id/physical-tools` answers whether the physical mode can run for one connection. For PostgreSQL it asks the local `pg_basebackup`; for MySQL it reads the XtraBackup release on the database host and compares its series with the server's, because Percona ships one build per series. The answer carries `available`, `tool`, `server` and, when it is false, a `reason`. The console reads it when the backup page opens, and saving a physical plan runs the same probe; a host that cannot be reached is not evidence of a missing tool, so that case does not block the save.

What the operator can do with a finished backup:

- download it, one object per database
- delete the record and the objects it owns
- restore MySQL, MariaDB, PostgreSQL custom dumps and MongoDB archives into a target that is not saved. A run with several databases asks which one to restore, and only that database is written. A PostgreSQL custom restore leaves ownership and grants to the restoring role, and skips extension and user-mapping entries. It streams: one pass of `pg_restore -l` builds the object list, and a second pass loads it with `-L`, which reads the archive from standard input. Only `-j` needs a seekable archive, and that path stages the dump under `DMSX_DATA/.staging` after checking the free space and removes it when the load ends.
- leave a PostgreSQL physical base backup as a tar download
- restore a MySQL physical backup into a data directory on the host: `xbstream -x` then `xtrabackup --prepare`. The target directory must be absent or empty; dmsx refuses one that holds files and deletes nothing. When the request also gives a port and sets `verify`, dmsx starts a second server on the copy (`--no-defaults`, loopback, `--mysqlx=0`, its own socket/pid/log inside the directory), reads each table's `COUNT(*)` and `CHECKSUM TABLE` through an SSH forward, keeps them in the restore report, and stops that server by its pid file. Without both, the restore stops after prepare and the report says no server was started. The copy stays on disk.

A plan can be hourly, daily, weekly, monthly or cron. Retention is a count, a time window, or GFS. A failed plan retries until its limit. Deleting a database deletes its plans, its backup records, its backup objects, its archive jobs and its WAL segments.

The size of a running backup is written back about every five seconds.

A plan, database or storage target can be edited in place. Empty secret fields on update keep the previous sealed values.

Physical plans can enable WAL archiving with `pg_receivewal`. Completed segments upload under `wal/{databaseId}/`. PITR is operator-driven from the base backup tar, incremental chain, and those segments.

## File backups

A file plan names directories on the machine that runs dmsx, a storage destination, a schedule and a retention policy. The plan owns one restic repository inside that storage at `dmsx-files/<planID>`, so a retention run on one plan cannot forget another plan's snapshots.

`internal/filebackup` is a thin client over the binary: it builds the environment (`RESTIC_REPOSITORY`, `RESTIC_PASSWORD_FILE`, `RESTIC_CACHE_DIR`, the backend credentials) and passes the subcommand and its flags. A release carries restic itself — `scripts/package.sh` embeds the official binary, the first run unpacks it under `<DMSX_DATA>/.staging/tools`, and `DMSX_RESTIC`, a copy beside the executable and `PATH` are the fallbacks — so no machine has to install it. The container image is the one build that does not embed it: the `Dockerfile` installs restic with `apt` and builds without the `resticembed` tag, so `PATH` finds the distribution package (or `DMSX_RESTIC` points elsewhere). When nothing provides restic, `/api/files/tool` reports that instead of failing, with the reason. The repository password is generated when the plan is saved or supplied to open an existing repository, sealed with `master.key`, and written to a mode `0600` file for one call. It never reaches an argument.

A backup is `restic backup --json`. The JSON lines carry the progress (files done, bytes done, the files being read) and end with a summary holding the snapshot id and how much was added to the repository. Exit code 3 means the snapshot exists and some source files could not be read; the run is recorded as `partial` with those files named, never as `success`. A run that is interrupted exits 130 and creates no snapshot.

Nothing of the source is copied on the way: restic reads the files in place and writes the chunks the repository does not hold. The backup runs with `--no-cache`, so the data directory does not grow while one runs. Checks, restores and diffs use `<DMSX_DATA>/cache/restic`, and `TrimCache` keeps that under 512 MiB by deleting the oldest files, because restic has no cache limit.

A check is `restic check`, and `--read-data-subset=N%` reads and decrypts that share of the stored data — the part that catches a chunk which exists but cannot be decrypted. A restore is `restic restore --target`, into a directory that must be new or explicitly allowed to be non-empty, with optional `--include` paths and `--verify`. A retention run translates the plan's policy into `forget` flags and reports the snapshots it keeps and removes; it removes nothing unless the operator applies it, and `prune` is a separate switch. The acceptance evidence for this surface, and what it does not do yet, is in `docs/m4-file-backup.md`.

## Short-lived files

Every client credential file, tool work directory and staged archive is created through `internal/scratch`, whose root is `<DMSX_DATA>/.staging`. That covers the MySQL and MariaDB `--defaults-file`, the PostgreSQL `pgpass`, the gh-ost work directory and socket, the MongoDB scratch directory, the stage for a parallel restore, the cold query DuckDB spill directory, and the restic password file. Embedded tool binaries unpack once into `<DMSX_DATA>/.staging/tools`. Each call removes what it created. A helper that asks before the root is set fails instead of falling back to the system temp directory. The one tree kept across calls is the restic cache under `<DMSX_DATA>/cache/restic`, which `TrimCache` holds under 512 MiB; backups run with `--no-cache`.

## Sign-in

The operator password is hashed in the metadata repo. The browser keeps an HttpOnly session cookie. The password is not an environment variable and not a line in a config file. `master.key` encrypts stored connection secrets and backup streams. It is not the sign-in password.

The first-run setup accepts a local request without a header. A container's published port reaches dmsx from the Docker bridge, not loopback, so a container's first setup carries a one-time token: `DMSX_SETUP_TOKEN` is set on the container and the request sends it as `X-DMSX-Setup-Token`. The token authorizes only the setup call while no operator password exists; once one exists `/api/setup` refuses every request and the variable can be removed. Without the variable, only a loopback request can initialize the operator.

## Notifications and health

The operator can attach Email, Telegram, Slack, Discord, Teams, Mattermost or webhook channels to backup, restore and health events. Each database can be probed on an interval; consecutive failures mark it unavailable and can notify.

An audit log keeps recent operator actions. Secrets are not written into it.

## What stays out for now

Workspaces, multi-user roles, OAuth, email 2FA, fully automated PITR cut-over, container-based restore verification agents, and OpenSpec review gates are not part of this process yet.

Table archive and cold query stay on MySQL and MariaDB. An archive runs in three stages, and each stage can be started again on its own.

Staging reads the table by primary-key batches, streams each batch into Parquet, uploads it, reads the object back for an MD5 check, and then records a checkpoint (`ArchiveBatch`) in the metadata repository: batch number, object key, row count, MD5, first and last key. Staging deletes nothing, so a pass that stops leaves the primary table whole. When the pass reaches the end of the filter it writes a manifest beside the objects, and the run is `staged`. A filter that matched no row is a finished pass with zero batches: no manifest is written, and a plan that asked for a purge records `purgeStatus: skipped` rather than reporting a failure every time a table has nothing old in it. A pass that is stopped by its sentinel or by `runTimeSeconds` is `stopped`, and a later pass continues after the last checkpoint with the same stamp, so its batch numbers and object keys cannot collide with the ones already sealed. A plan continues that same pass on its next due turn rather than starting a job that would read the same rows under a new stamp; a sentinel stop is left for the operator, and an ad-hoc pass is always resumed by hand.

Purging opens the manifest, refuses when it is not in the storage, and deletes each batch by the primary keys read back from that batch's object — not by re-evaluating the filter, which could match a row that arrived after staging. The deleted counts go on the batch record and on the run. Because a purge deletes keys that are already gone without an error, a purge that stopped can be started again without deleting a row twice. A purge the process lost is left `stopped` and waits for the operator; staging is the one stage a restart resumes by itself, because it only reads.

Restoring an archive reads the manifest's objects and writes the rows with `INSERT IGNORE`; without `apply` it only counts them. The rows go to the run's own table by default, or to a database and table the request names, and the target date and time columns are reformatted from the archive's RFC 3339 text.

S3 and Qiniu use the storage prefix on the upload, the reread, and the cold-query glob; a purge or a restore reads the same objects through DuckDB httpfs with that prefix. `skipTLS` is passed through to the upload client and to DuckDB. Google Drive is refused because its reads are not implemented. Cold query is separate from the backup destination list. It reads a filesystem directory or an S3 API archive: S3, Qiniu, Alibaba Cloud OSS, or GCS. Azure, Swift and SSH store backups but are not opened by cold query.

The low-impact knobs come from pt-archiver: `retries` for a deadlock or lock wait timeout, a sentinel file that stops the pass between batches, `runTimeSeconds` for a scheduled share of a big table, `maxThreadsRunning` and `maxLagSeconds` for a busy server, and `sleepCoef` to let the pause follow the last batch. A sentinel path lives under the data directory.

Online DDL runs `gh-ost` or `pt-online-schema-change` against MySQL or MariaDB. The history shows the tool, whether the run was a dry run or a cut-over, the chunk size, and the saved log. A run does not cut over unless the operator asks it to.

The run is organised around the swap. `internal/onlineddl` builds the argument list, reads progress, and holds the cut-over with `--postpone-cut-over-flag-file` plus the tool's own socket; `--revert` and the drop of the old table are not used. `internal/app/ddl.go` is the sequence above it: try MySQL's own algorithm, refuse to start when a previous run left its tables, run the tool, publish `awaiting_cutover`, compare the copy with the live table, and only then answer the tool's socket. Both directions are sockets, so nothing depends on the tool's exit code to decide that a swap happened.

`internal/app/locks.go` gives each instance-and-database pair one lane. Backups, archives, changes and rollbacks take the lane; a later task queues and records `WaitedFor`. Two backups share a lane only when both set `allowParallelReads`, two changes only when both set `allowConcurrentTables` and name different tables; an archive always waits. A change that waits for its cut-over marks the lane, which is what turns a backup arriving at that moment into a refusal instead of a queue entry. The gate is a condition on the task, not a second lock, so the order two tasks queue in stays the order they start in.

The console reads the same records: phase, ghost and old table, the row counts the gate compared, and the two actions a person owns — release the cut-over, roll back a finished one.
