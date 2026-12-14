# dmsx

[中文](README.zh-CN.md)

Back up a whole database, archive old rows, and change the shape of a large table. All of that happens in one page.

**Status: self-evaluation**

The project is in the author's self-evaluation. Features have been checked by the author. There has been no independent audit, and this is not an accepted release.

Source: https://github.com/wwek/dmsx

## Disclaimer

dmsx exports, deletes, and replaces data in the databases you point it at. An archive only writes its rows to storage; the rows leave the primary database when you purge that run after reading its manifest. An online schema change swaps out the live table. A wrong storage setting, a backup that stops halfway, or a restore you never rehearsed can leave the data unrecoverable.

By using it, you accept the full consequence of loss, corruption, and failed recovery. The author and contributors give no warranty, and they do not accept claims of the form “I used dmsx and the data is gone.” Rehearse backup and restore on a copy before you delete rows or cut over a production table.

## Features

### Whole-database backup

Send a full database to storage you choose. Run it on a schedule, drop older copies by a retention rule, and restore when you need the data back.

A connection is one instance. On the connection page, "List databases" reads the databases that login can reach, and you tick the ones to back up, so one connection covers several databases instead of one connection per database. System databases (`information_schema`, `performance_schema`, `mysql`, `sys`; PostgreSQL's `template0` / `template1` / `postgres`; MongoDB's `admin` / `local` / `config`) are shown folded away as not selectable and are refused by the API as well.

A run over several databases stores **one object per database plus one `manifest.json`**: every object downloads on its own and restores on its own into another database name, and the manifest records each database's object key, byte count, SHA-256 and the binlog position (or GTID; WAL LSN on PostgreSQL) read around that dump. A run over several databases is **not one cross-database snapshot**: each database is its own snapshot, so use a single-database plan when you need one point in time across them.

MySQL has a second mode. A **physical** plan runs Percona XtraBackup on the database host and stores its `--stream=xbstream` output, so a large instance is copied page by page instead of being read as SQL. That object is `mysql-xbstream`, and the same pipeline compresses it and optionally seals it. The run record says `method: physical` and the codec says which stream it holds, so a logical and a physical run of one connection stay apart. The tool has to run where the data files are, so it goes over the connection's SSH settings; install the XtraBackup release that matches the server's series on that host, because dmsx compares the two before it starts and refuses a mismatch. The mode is optional, so dmsx checks that host before it offers it: the console asks `GET /api/databases/:id/physical-tools` when the page opens, and shows the mode as unavailable with the reason — no XtraBackup, or a release from another series — instead of letting a plan fail. A physical plan is refused when it is saved for the same reason. A streamed backup is not prepared, so dmsx runs `xbstream -x` and `xtrabackup --prepare` as part of the restore. That SSH login reads the data directory and writes the restored copy itself, so it has to be root or the `mysql` user; dmsx does not sudo.

A physical backup is the whole instance, so its restore names a **data directory**, not a database name. dmsx unpacks and prepares that directory on the host, and when you also give a port it starts a second server on the copy (loopback only), reads every table's `COUNT(*)` and `CHECKSUM TABLE` back into the restore report, and stops that server again. The copy stays on disk. Incremental XtraBackup backups are not implemented: preparing a chain needs the parent backup's files on the database host.

The machine running dmsx does not keep a second full copy of the backup on its own disk.

### Archive old rows

Move old rows of one table to archive storage, using a condition such as time. An archive runs in three stages: **stage → manifest → purge**.

- Staging only reads the primary table and writes storage. Each batch becomes a Parquet object, is read back and checked against its MD5, and is then recorded as a checkpoint. Staging **deletes no row**.
- When the pass reaches the end of the filter it writes a manifest (`*.manifest.json`) naming each batch's object key, row count, MD5 and primary-key range. The run ends as `staged`, and the primary row count is unchanged.
- Purging is a separate call. dmsx opens the manifest and deletes each batch's rows by primary key (`DELETE ... WHERE (key) IN (...)`), recording the progress on the run and the batch. A purge that stops can be started again and continues from the batches it had not deleted.
- A pass that is interrupted — process exit, `kill -9`, a stop file — resumes after the last sealed checkpoint when dmsx starts again. It does not re-upload a sealed object and does not delete a row twice.

A plan's purge switch is off by default, so a scheduled archive only stages. Turn it on per plan, or purge a staged run by hand when you have read its manifest.

A staging-only plan keeps finding the same rows: staging deletes nothing, so its next turn archives them again under a new stamp, and a cold query then sees them twice. A plan that keeps running without deleting should either turn its purge on, or clear the previous run's staged result before the next turn.

A pass whose filter matches no row is still a finished pass: zero rows, no manifest, and no purge (the run records `purgeStatus: skipped`).

To bring rows back, restore the run: dmsx reads the manifest's objects and writes the rows with `INSERT IGNORE` into the original table, or into a database and table you name. The default is a dry run that only counts the rows; running the same restore twice leaves one copy.

### Look up history

After a table is archived, you can still look up those rows in the page, with your own filter. The query reads the part you asked for. You do not download the whole archive first.

### Change a large table

Altering a table with a huge number of rows can stall the application. Submit the change in the page and it finishes in the background, with progress and an estimated time remaining. The live table stays in place until you confirm the cut-over.

### One page

Manage databases, storage, backups, archives, history lookup, and schema changes in the browser. The first visit sets a password. Later visits sign in with it. Keep the page on the local machine.

## Start

Start it one of the ways below, then open http://127.0.0.1:8080 . Set a password on the first visit, and sign in with it after that. Add a connection (one connection is one instance), list its databases and tick the ones to cover, then add a storage destination and create a backup, an archive, or a schema change.

### Download a binary

Download the archive for your system from [Releases](https://github.com/wwek/dmsx/releases), unpack it, and run:

```bash
./dmsx
```

This install uses the database client tools already on the machine. Backups and schema changes run only when those tools are present.

### Run a container

```bash
docker run -d --name dmsx \
  --restart unless-stopped \
  -p 127.0.0.1:8080:8080 \
  -e DMSX_ADDR=0.0.0.0:8080 \
  -v dmsx-data:/var/lib/dmsx \
  ghcr.io/wwek/dmsx:latest
```

The image includes the usual database client tools. The page is published only on localhost port 8080. Settings and job records stay in the `dmsx-data` volume.

## Technical inventory

| Item | Scope |
| --- | --- |
| Databases | MySQL, MariaDB, PostgreSQL (logical and physical), MongoDB |
| Storage | S3, Qiniu, a local directory, SFTP, FTP, Azure Blob, Google Drive, SMB, rclone |
| Jobs | Scheduled backup, multi-database selection, retention, per-database restore, single-table archive (stage/manifest/purge), archive restore, history lookup, online schema change |
| Page | `127.0.0.1:8080` by default, override with `DMSX_ADDR` |
| Data directory | `DMSX_DATA`. The binary defaults to `./data`. The container uses `/var/lib/dmsx` |
| Metadata repo | SQLite file in the data directory (connections, plans, runs). Backup bytes are not stored there |
| Sign-in | One operator password. The hash lives in the data-directory database, and the session is a browser cookie. The password is not stored in a config file or an environment variable |

A binary install needs `mysqldump`, `mariadb-dump`, `pg_dump`, `pg_basebackup` and `mongodump` on the machine. `scripts/package.sh` downloads the official [gh-ost](https://github.com/github/gh-ost) release, checks its checksum, embeds it in `dist/dmsx`, and also writes `dist/gh-ost`. `pt-online-schema-change` is still installed separately. Point at a specific binary with variables such as `DMSX_MYSQLDUMP` and `DMSX_GH_OST`.

## Core technical notes

### Backup

Dump-tool stdout follows one pipe: `mysqldump` / `mariadb-dump` / `pg_dump` / `pg_basebackup` / `mongodump` → zstd for plain SQL → optional AES-GCM → storage. Encrypted files start with the header `DMSXBK01`.

A run stores one object per database: a single-database run keeps the key `backups/<connectionID>/<stamp>_<runID>.sql.zst`, and a run over several databases puts each object under `backups/<connectionID>/<stamp>_<runID>/<database>.sql.zst` beside one `manifest.json`. Retention works on a run, so an expired run takes all of its objects and its manifest with it and leaves nothing behind. A run that fails halfway has the objects it already wrote removed, so a failed run is not a restore point. A physical PostgreSQL run stays one object.

S3 and Qiniu keep a single 16 MiB part in flight, roll to the next object at 1000 parts, and write the manifest last. PostgreSQL physical backup is `pg_basebackup --pgdata=- --format=tar`, with an optional reconstructed `backup_manifest` sidecar for PG 17+ incremental chains and optional `pg_receivewal` segment upload. MySQL physical backup is `xtrabackup --backup --stream=xbstream`, run on the database host through SSH; its login travels on that command's stdin into a `0700` directory the script deletes on exit, so the password is never a process argument. Otherwise SSH is a local port forward. A plan that has never run is due immediately.

### Archive and history lookup

A MySQL cursor streams the `WHERE` rows into an in-memory Parquet file and uploads one object. The objects of one pass share a stamp, one file per batch:

`dms_archives/<database>/<table>/<year>_archive_<stamp>_<batch>.parquet`

After a batch is uploaded, dmsx reads the object back and compares the MD5. Only then is the batch recorded as a checkpoint: batch number, object key, row count, MD5, first and last primary key. Checkpoints live in the metadata repository, so a restarted process knows which key to continue after. A checkpoint that cannot be written stops the pass — continuing would archive rows nobody can account for.

Staging deletes nothing. The manifest is written to `dms_archives/<database>/<table>/<year>_archive_<stamp>.manifest.json` and the run ends as `staged`. The purge stage opens each object the manifest names, reads its primary keys and deletes them in batches (one statement per 500 keys), then marks that batch purged; the run ends as `purged`. Before it starts, the purge checks that the manifest is in the storage and that every batch has an object and its MD5; a missing manifest means no deletion.

A `year` of 0 means the UTC year of the run, for a scheduled job and a job created through the API alike.

For low impact: `pauseMs` is the floor between batches, and `sleepCoef` makes the pause follow the previous batch's duration. `runTimeSeconds` stops a pass gracefully once it has run that long (status `stopped`); a plan's next turn continues that same pass from its checkpoint instead of walking the rows again under a new stamp, and an ad-hoc pass waits for the operator to resume it. A sentinel stop is not picked up by the schedule: that is the operator asking for a stop, so the pass waits for them. `maxThreadsRunning` makes the pass wait while `Threads_running` is over it; `maxLagSeconds` yields while the server is itself a replica and its delay is over it (the `Seconds_Behind_Source` column of `SHOW REPLICA STATUS`; with no replica there, the check has nothing to read). A deadlock or a lock wait timeout on a read or a delete is retried `retries` times. A sentinel file in the data directory stops the pass before its next batch (within five seconds) and keeps the batches it sealed.

History lookup uses in-process DuckDB. S3 and Qiniu are read through httpfs. A local destination is read from the directory. A filter is parsed rather than scanned. It accepts a column compared with a constant (`=`, `!=`, `<>`, `<`, `<=`, `>`, `>=`), `AND`, `OR`, `NOT`, parentheses, `IN (constants)`, `IS [NOT] NULL` and `LIKE 'constant'`. A function call, a subquery, a `SELECT`, a table function or a placeholder is rejected. Results use `LIMIT 100`.

### Online schema change

dmsx runs `gh-ost` or `pt-online-schema-change`. The tool owns the ghost table, the chunk copy, binlog catch-up, and the table rename. dmsx reads progress and the estimated time remaining from stdout and pushes them to the page over WebSocket. `--execute` stays off unless the console checkbox is set.

An ALTER that MySQL can apply in place never reaches the tool: dmsx tries `ALGORITHM=INSTANT` first, then `ALGORITHM=INPLACE, LOCK=NONE`, and records which one applied and why the other did not. Adding a column to a hundred million rows takes seconds that way. MySQL refuses the statement itself once a table carries 64 instant row versions; the run then asks for `INPLACE`, and a failure falls back to gh-ost rather than to a copy nobody gates.

A change that has to rebuild the table stops before the swap. The copy runs to the end, the run reports `awaiting_cutover`, and the live table keeps its old definition until an operator releases it from the page or with `POST /api/ddl/runs/:id/cutover`. Before releasing, dmsx compares the live table with the copy: row count and a checksum of the key columns have to match, retried for a few seconds because the tool is still applying the binlog. The key columns are what makes the comparison hold — the copy already carries the new column type, so a checksum over the stored bytes differs by construction. When nobody releases within the timeout (30 minutes unless the form or the request says otherwise), the run ends as failed, keeps the ghost table for diagnosis, and creates no old table.

`POST /api/ddl/runs/:id/rollback` puts a finished cut-over back. dmsx renames the old table in over the live one in one atomic statement, checks the restored table against the old table's row count and checksum, then drops the table the change had produced. It refuses when rows were written after the swap: those rows live only in the new table, and a rename cannot carry them back. gh-ost's own `--revert --old-table` is not used — on 1.1.11 it reports success without renaming anything and deletes the old table.

One instance writes one database at a time. A backup, an archive and a change on the same database take turns: the later one is queued, and its record says what it waited for. A backup that arrives while a change waits for its cut-over is refused rather than queued, because the dump would read across the swap; a change may cancel a running backup when the operator asks for it (`preempt`). Two backups on one database run together only when both set `allowParallelReads`, two changes only when both set `allowConcurrentTables` and they touch different tables; an archive never runs beside either. Each change opens its own binlog connection with its own `--replica-server-id`, which `SHOW REPLICAS` shows while it runs.

## Development

Running from source and running tests belong here. Day-to-day use is the binary or the container above.

```bash
cd web && npm install && npm run build && cd ..
go run ./cmd/dmsx
go test ./...
go test -tags e2e ./e2e
```

The console lives in `web/` (Vite + React 19 + TypeScript, zh/en). `npm run build` writes into `internal/server/ui`, and `go build` embeds whatever is there. The bundle is not in the repository: a checkout that has never built the console still compiles and serves an explanation at `/`, because `internal/server/ui/.gitkeep` keeps the embed directive valid. Build the console before you package a release, or the binary ships without one. The HTTP API uses Gin.

GitHub Actions runs both on push and pull request.

Go 1.26 is required. The e2e test starts MySQL 8.4 with `e2e/docker-compose.yml`, then runs a logical backup, a three-stage archive (stage → manifest → purge), a pass killed and resumed, a restore of the archived rows, and a history lookup. Its data stays under `e2e/.local/`, not on the system disk. `e2e/mysql_physical_test.go` builds a MySQL 8.4 host that carries XtraBackup 8.4 and sshd (`e2e/docker-compose.physical.yml`), backs the whole instance up, restores the stream into a second data directory, starts a server on that copy, compares every table's row count and checksum with the source, then runs the same connection logically and restores that into a database name.

## Thanks

- https://github.com/databasus/databasus
- https://github.com/wal-g/wal-g
- https://github.com/gobackup/gobackup
