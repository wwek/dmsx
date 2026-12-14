# File snapshots

M4 adds one product surface: a plan that snapshots directories on the machine
that runs dmsx, using restic as the engine. It also clears the last place where
a restore wrote a whole dump to the local disk.

The plan for the milestone is in `docs/plan.md` (4.3 and M4). The external tool
facts it rests on are in `docs/reference-external-tools.md` (3.3 for
`pg_restore`, 4.1 and 4.1.1 for restic).

## What is in the tree

| Path | What it does |
| --- | --- |
| `internal/scratch` | The one place a short-lived file is created. The root is `<DMSX_DATA>/.staging`, set once in `app.Open`. A helper that asks before the root is set fails rather than falling back to the system temp directory. |
| `internal/filebackup` | A thin client over the restic binary: version probe, environment (repository, password file, cache, backend credentials), `backup --json` parsing, snapshots, `check`, `forget`, `restore`, `diff`, the mapping from a dmsx storage target to a restic repository, and the embedded copy of restic a release carries. |
| `internal/app/files.go` | Plans, snapshot/check/restore/forget records, the run path, retention translation, the schedule pass, and recovery of runs a stopped process left behind. |
| `internal/server` | `/api/files/*`: tool, plans CRUD, run, check, forget, snapshots, cancel, restore, and the record lists. |
| `internal/engine` | `restorePostgres` streams; `space_unix.go` / `space_other.go` give the free-space check that the parallel path needs. |

The binary is not something the operator has to install. `scripts/package.sh`
downloads the official restic release for the target platform, checks it
against that release's `SHA256SUMS`, and embeds it with the `resticembed` build
tag; the first run unpacks it under `<DMSX_DATA>/.staging/tools` as a file named
after its checksum and runs that copy. restic is looked for at `DMSX_RESTIC`,
then the embedded copy, then a `restic` beside the executable, then `PATH`, so a
build from source still works with a system restic. The container image is the
one build that does not embed it: the root `Dockerfile` installs restic with
`apt` and builds without the `resticembed` tag, so `PATH` supplies that copy.
`GET /api/files/tool` is the
capability probe: `available` with `path`, `version` and `minimum`, or
`available: false` with a `reason` that names what is missing — this build
carries no restic, `DMSX_RESTIC` is unset, no restic is on `PATH`. A plan that is
started anyway fails with that same sentence.

Two behaviors are worth stating because they are easy to get wrong:

- A snapshot, check, restore or retention run is a record with a status. exit
  code 3 from restic means "snapshot written, some source files were unreadable"
  and is recorded as `partial`, never as `success`; an interrupt exits 130 and
  leaves no snapshot, and is recorded as `failed` with the code.
- The repository password is generated when the plan is saved (or supplied to
  open an existing repository), sealed with `master.key`, written to a mode
  `0600` file for one call and removed after it. It never reaches an argument,
  a response body or the metadata repo in clear text.

## Acceptance

Every criterion in `docs/plan.md` M4 is checked by a test in `e2e/`. The tests
print the measured line; the lines below are from the runs named under each
table.

Commands:

```
cd e2e
DMSX_PG_BIN=<dir with pg_restore> go test -tags e2e -run 'TestFileBackup|TestPostgresLogicalRestore' -count=1 -v ./e2e
DMSX_E2E_FILE_BACKUP_GB=50 go test -tags e2e -run TestFileBackupStreamsAndRepeats -count=1 -v ./e2e
go test -tags e2e -count=1 ./e2e
```

The packaged-binary check is a shell run, because it is the only path that
exercises the embedded copy: build with `scripts/package.sh`, then start
`dist/dmsx` with `env -i PATH=<empty dir> TMPDIR=<the data dir>/tmp`, set the
operator password, read `/api/files/tool`, and run one file plan. With no
restic installed and no `PATH` to find one, the run still succeeds.

| Criterion | Test | Measured |
| --- | --- | --- |
| A3-1 a first snapshot of 50 GiB leaves no complete copy | `TestFileBackupStreamsAndRepeats` with `DMSX_E2E_FILE_BACKUP_GB=50` | `A3-1: 15 samples, data dir grew 52.3 KiB, largest file 120.7 KiB, temp dir 0 B, source 50.0 GiB` |
| A3-1 at the suite default (1 GiB) | same test, default size | `A3-1: 4 samples, data dir grew 32.2 KiB, largest file 100.6 KiB, temp dir 0 B, source 1.0 GiB` |
| A3-2 the same tree again adds nothing | same test | `A3-2: second run added 0 bytes and differs in no path (14.836s → 1.605s)` at 50 GiB, `(3.968s → 1.608s)` at 1 GiB |
| A3-3 `check` and `--read-data-subset=5%` pass, damage fails the check, repair passes again | `TestFileBackupCheckDetectsDamageAndRestoreMatches` | `A3-3: check and check --read-data-subset=5% both passed`, then `a flipped byte in <pack> failed the check: restic check exited 1: … ciphertext verification failed unexpected pack id …`, then the check passes again after the byte is put back |
| A3-4 a restore matches the source and does not touch it | same test | `A3-4: restored 13 files / 768.0 KiB, sampled digests match, source mtimes unchanged` |
| A3-5 COUNT=3 over four runs leaves the newest three, and `prune` shrinks the repository | `TestFileBackupRetentionKeepsTheNewest` | `A3-5: 4 runs left 3 snapshots, prune took 16.0 MiB → 12.0 MiB`; the test also counts the snapshots through the restic CLI itself, outside dmsx |
| A3-6 the password is in no argument, no file outside the data directory, no response | `TestFileBackupStreamsAndRepeats` | `A3-6: 14 sampled restic command lines carried no password, the password file sat only under …/.staging, and no response body held it` |
| A3-7 a logical PG restore stays streamed; a parallel one stages under `.staging` and removes it | `TestPostgresLogicalRestoreStreams` | `A3-7: the dump is 95.9 MiB`; `the streamed restore held the data directory to +526 B and kept no copy (report "pg_tables=1")`; `the parallel restore staged 95.9 MiB under …/pg-stream-data/.staging/pgrestore-… and removed it` |
| restic needs no installation | `TestFileToolReportsMissingRestic`, and a `dist/dmsx` built by `scripts/package.sh` started with an empty `PATH` | with no restic anywhere the probe answers `available: false` and a run is refused with the same sentence; the packaged binary answers `available: true`, `path: <DMSX_DATA>/.staging/tools/restic-9263cc41641f056b`, `version: restic 0.20.0 …`, and a snapshot of a 2 MiB directory succeeded (`filesNew: 2`, `dataAdded: 2004961`) |
| A3-8 an interrupted snapshot is a failure with a code and leaves no snapshot | `TestFileBackupInterruptIsReported` | `A3-8: interrupted restic exited 130, the run is failed, the repository still holds 1 snapshots` |

The 50 GiB source is a sparse file, which the plan allows: the criterion is
about what lands on the local disk, not about read throughput. The data
directory grew by kilobytes in both runs because restic writes only the chunks
the repository does not already hold, and the backup runs with `--no-cache`.

The whole e2e package passes on the branch after its rebase onto main
(`ok dmsx/e2e 504.498s`, 23 tests passing and 4 that the environment gates),
so the MySQL backup, archive, purge, cold query and online DDL cases still pass
next to the new ones.

## What the e2e caught

Moving every short-lived file under `<DMSX_DATA>/.staging` broke gh-ost: it
binds a unix socket, a socket path may be at most about 100 bytes, and a data
directory under a deep path exceeds that. `bind: invalid argument` failed six
DDL tests. gh-ost now runs with its own directory as the working directory and
gets bare names for its socket, panic and cut-over files, so the path it binds
is always short; this process dials the socket only when the absolute path
fits, and each control command already had a file fallback (`control.go`).

## Limits

- The console has no Files page yet; the API is there, the screen is not.
- A file run does not raise a notification. The notify events cover database
  backups only.
- Deleting a plan keeps its repository, so forgetting its snapshots stays a
  separate, explicit action.
- If dmsx is killed with SIGKILL, the restic child keeps running to completion.
  A signal that the process can handle cancels the run and the child.
- Storage targets for a file plan are the local directory and the S3-compatible
  backends. FTP, Azure Blob, Swift, SFTP, SMB, Google Drive and rclone are
  refused with a message rather than mapped to something else.
- The restic a release carries is the one for the platform it was packaged on;
  a binary copied to another platform falls back to `DMSX_RESTIC` or `PATH`.
- A streamed PostgreSQL restore opens the stored object twice (once for `-l`,
  once for the load), so a remote store is read twice per restore.
