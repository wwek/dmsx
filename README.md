# dmsx

[中文](README.zh-CN.md)

Back up a whole database, archive old rows, and change the shape of a large table. All of that happens in one page.

**Status: self-evaluation**

The project is in the author's self-evaluation. Features have been checked by the author. There has been no independent audit, and this is not an accepted release.

Source: https://github.com/wwek/dmsx

## Disclaimer

dmsx exports, deletes, and replaces data in the databases you point it at. After an archive is confirmed, it deletes those rows from the primary database. An online schema change swaps out the live table. A wrong storage setting, a backup that stops halfway, or a restore you never rehearsed can leave the data unrecoverable.

By using it, you accept the full consequence of loss, corruption, and failed recovery. The author and contributors give no warranty, and they do not accept claims of the form “I used dmsx and the data is gone.” Rehearse backup and restore on a copy before you delete rows or cut over a production table.

## Features

### Whole-database backup

Send a full database to storage you choose. Run it on a schedule, drop older copies by a retention rule, and restore when you need the data back.

A connection is one instance. On the connection page, "List databases" reads the databases that login can reach, and you tick the ones to back up, so one connection covers several databases instead of one connection per database. System databases (`information_schema`, `performance_schema`, `mysql`, `sys`; PostgreSQL's `template0` / `template1` / `postgres`; MongoDB's `admin` / `local` / `config`) are shown folded away as not selectable and are refused by the API as well.

A run over several databases stores **one object per database plus one `manifest.json`**: every object downloads on its own and restores on its own into another database name, and the manifest records each database's object key, byte count, SHA-256 and the binlog position (or GTID; WAL LSN on PostgreSQL) read around that dump. A run over several databases is **not one cross-database snapshot**: each database is its own snapshot, so use a single-database plan when you need one point in time across them.

The machine running dmsx does not keep a second full copy of the backup on its own disk.

### Archive old rows

Move old rows of one table to archive storage, using a condition such as time. After the archive file is confirmed complete, those rows are removed from the primary database so the live disk can be reused.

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
| Jobs | Scheduled backup, multi-database selection, retention, per-database restore, single-table archive, history lookup, online schema change |
| Page | `127.0.0.1:8080` by default, override with `DMSX_ADDR` |
| Data directory | `DMSX_DATA`. The binary defaults to `./data`. The container uses `/var/lib/dmsx` |
| Metadata repo | SQLite file in the data directory (connections, plans, runs). Backup bytes are not stored there |
| Sign-in | One operator password. The hash lives in the data-directory database, and the session is a browser cookie. The password is not stored in a config file or an environment variable |

A binary install needs `mysqldump`, `mariadb-dump`, `pg_dump`, `pg_basebackup` and `mongodump` on the machine. `scripts/package.sh` downloads the official [gh-ost](https://github.com/github/gh-ost) release, checks its checksum, embeds it in `dist/dmsx`, and also writes `dist/gh-ost`. `pt-online-schema-change` is still installed separately. Point at a specific binary with variables such as `DMSX_MYSQLDUMP` and `DMSX_GH_OST`.

## Core technical notes

### Backup

Dump-tool stdout follows one pipe: `mysqldump` / `mariadb-dump` / `pg_dump` / `pg_basebackup` / `mongodump` → zstd for plain SQL → optional AES-GCM → storage. Encrypted files start with the header `DMSXBK01`.

A run stores one object per database: a single-database run keeps the key `backups/<connectionID>/<stamp>_<runID>.sql.zst`, and a run over several databases puts each object under `backups/<connectionID>/<stamp>_<runID>/<database>.sql.zst` beside one `manifest.json`. Retention works on a run, so an expired run takes all of its objects and its manifest with it and leaves nothing behind. A run that fails halfway has the objects it already wrote removed, so a failed run is not a restore point. A physical PostgreSQL run stays one object.

S3 and Qiniu keep a single 16 MiB part in flight, roll to the next object at 1000 parts, and write the manifest last. PostgreSQL physical backup is `pg_basebackup --pgdata=- --format=tar`, with an optional reconstructed `backup_manifest` sidecar for PG 17+ incremental chains and optional `pg_receivewal` segment upload. Passwords go into a mode `0600` client file, not onto the process arguments. SSH is a local port forward. A plan that has never run is due immediately.

### Archive and history lookup

A MySQL cursor streams the `WHERE` rows into an in-memory Parquet file and uploads one object:

`dms_archives/<database>/<table>/<year>_archive.parquet`

dmsx re-reads the object and checks the MD5 before deleting rows, 5000 at a time. A later archive for the same year is stored beside the earlier file.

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

Go 1.26 is required. The e2e test starts MySQL 8.4 with `e2e/docker-compose.yml`, then runs a logical backup, an archive that deletes rows, and a history lookup.

## Thanks

- https://github.com/databasus/databasus
- https://github.com/wal-g/wal-g
- https://github.com/gobackup/gobackup
