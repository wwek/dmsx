---
name: whole-backup
description: Whole-database backup behavior for dmsx. Use when changing dump tools, the backup pipe, storage upload, schedules, retention, restore, or backup deletion.
---

# Whole-database backup

dmsx reimplements the backup path. Do not paste Databasus packages into this module.

## Path

Dump output goes into one pipe:

dmsx's MySQL writer, or `mysqldump` / `mariadb-dump` / `pg_dump` / `pg_basebackup` / `mongodump` → zstd only for plain SQL → optional AES-GCM → storage.

The storage reads the pipe. A slow upload must stall the dump. Do not add a local staging file for the backup body.

Encrypted streams use the header `DMSXBK01`. They are not Databasus files.

## Engines

- MySQL and MariaDB are written by dmsx itself (`internal/engine/mysqldumpnative.go`), over the Go driver: one SQL script per database, tables read in parallel from one shared read view, one INSERT batch in memory at a time, and a per-table row count and digest in the stream. Restore runs that script (`mysqlrestorenative.go`) and reads the rows back when `verify` is set. No client binary is involved. `dumpTool: client` switches a plan back to `mysqldump` / `mariadb-dump` plus the `mysql` client, whose passwords still go in a mode `0600` file.
- The shared read view is `FLUSH TABLES WITH READ LOCK` while every worker opens `START TRANSACTION WITH CONSISTENT SNAPSHOT`, then the position and GTID set are read (`performance_schema.log_status`, else `SHOW MASTER STATUS`) and the lock is released. A login without `RELOAD` gets per-database views and `consistent: false` in the manifest. MyISAM tables are outside the view and are named there.
- Format names `mysql-native` / `mariadb-native` are the dmsx writer; `mysql-sql` / `mariadb-sql` are the client tools. Both are plain SQL, and the restore path is chosen by name.
- PostgreSQL logical backup is `pg_dump -Fc`. Schema include and table exclude flags stay on that command.
- PostgreSQL physical backup is `pg_basebackup` with tar on stdout. While the tar streams to storage, dmsx rebuilds a `backup_manifest` sidecar (hashed members + LSN range) so a later run can pass `--incremental`.
- Optional WAL archiving uses `pg_receivewal` into a short local queue under the data directory, then uploads completed segments. That queue is the only intentional staging exception.
- Logical `pg_restore` stages the custom dump for that restore call only. It passes `--no-owner` and `--no-acl`, and a filtered TOC list drops extension and user-mapping entries. `-j` is used only when parallel is above 1.
- MongoDB is `mongodump --archive --gzip`.
- Online DDL prefers the gh-ost binary embedded by `scripts/package.sh`. That file is the official GitHub release, checked against `SHA256SUMS`. `DMSX_GH_OST`, a `gh-ost` beside the executable, then `PATH` are the other lookups. `pt-online-schema-change` is not bundled.

## After the backup

- A running backup records its byte count about every five seconds.
- Retention runs after a successful backup: count, time window, or GFS.
- A failed enabled plan retries until `maxFailedTries`, with a short gap.
- Delete removes the metadata repo row and the stored object.
- Delete of a database removes its plans, backup rows and backup objects.
- Restore is allowed for `mysql-native`, `mariadb-native`, `mysql-sql`, `mariadb-sql`, `pg-custom` and `mongo-archive`. The target password is not stored.
- A MySQL restore creates the target database, runs `DROP TABLE IF EXISTS` before every table and `DROP VIEW IF EXISTS` before every view so a run can be repeated, clears the object a 1050 names from the failing statement itself rather than from an earlier DROP, creates views, routines, triggers and events after the data, drops `DEFINER` from every object, and rewrites the source database name in a view to the target name.
- A restore can request `parallel` (`pg_restore -j`) and `verify` (post-restore table count).
- A `pg-base*` object is downloaded as tar. Do not pipe it into a live server; use the PITR guide beside WAL segments.

## Schedule

Hourly, daily, weekly, monthly and five-field cron. A cron expression that can never fire is rejected. A plan that has never run is due immediately, except that impossible cron.
