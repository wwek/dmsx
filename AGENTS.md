# dmsx agent notes

How the process is built is in [docs/architecture.md](docs/architecture.md). Product behavior for people using dmsx is in [README.md](README.md) and [README.zh-CN.md](README.zh-CN.md).

Reply to the person in the language they write in. Keep identifiers, code comments, log messages and this file in English. The embedded console is bilingual (zh/en); the Chinese README stays Chinese.

## Backup work

Before changing whole-database backup, restore, scheduling, retention, dump tools or storage streaming, read [.agents/skills/whole-backup/SKILL.md](.agents/skills/whole-backup/SKILL.md).

Implement behavior in this repository. You may read Databasus under `.local/databasus` as a behavior reference, then write the dmsx code yourself. Do not copy Databasus source into these packages.

The metadata repo is SQLite under `DMSX_DATA` (`internal/repo`). That is intentional; Databasus embeds PostgreSQL for its own metadata and dmsx does not follow that choice.

Table archive and cold query stay on MySQL and MariaDB. S3 and Qiniu archives use the storage prefix for upload, MD5 reread, and cold query. Google Drive is refused for archive. Online DDL is `gh-ost` or `pt-online-schema-change`, and it cuts over only when the operator asks. Do not add new product behavior on those paths unless asked.

Two things about online DDL hold regardless of how the code is arranged. The old table is the only material a rollback has, so no run drops it: `gh-ost` is invoked without `--initially-drop-old-table` and without `--revert`, which on 1.1.11 reports success without renaming anything and deletes the old table. And the cut-over gate compares the key columns, not `CHECKSUM TABLE`: the copy carries the column type the change introduces, so a checksum over the stored bytes differs by construction.

## Code

- A backup byte does not get written to a staging file on the way to storage.
- `internal/engine` does not import `internal/app` or `internal/server`.
- Connection passwords and storage secrets stay encrypted in the metadata repo. API responses do not return them.
- A restore target's password is used for that restore and is not stored.
- Names say what the code does. A comment is for a constraint the code cannot show.
- The console source is `web/`. `internal/server/ui/` is its build output, not hand-written and not committed: build it with `npm run build` in `web/` whenever you need a binary that carries a console, and leave the result out of git. The tracked file there is `.gitkeep` alone, which is what keeps `//go:embed all:ui` compiling in a checkout that has never built anything.

## Scratch data

Every temporary file a task, test or tool creates goes under `.local/` at the repository root. `.gitignore` excludes `.local/` as a pattern without a leading slash, so it matches that directory at any depth and `e2e/.local/` is covered by the same line. This repository lives on an external disk, so scratch data on that disk does not fill the machine's internal one. The rule covers, at least:

- test scratch space: `t.TempDir()`, `os.MkdirTemp`, `os.CreateTemp` and anything else that would otherwise land in the system temporary directory. Point `TMPDIR` at `.local/tmp` for a run that would otherwise use it, and prefer a directory under `.local/` over `t.TempDir()` when a test writes a lot.
- the dmsx data directory (`DMSX_DATA`): the metadata repo, archive stop files and logs.
- storage destinations: the directory a local storage writes and the objects a backup, archive, purge or restore produces.
- build and packaging output: Go binaries, the console bundle (`internal/server/ui`), `web/dist`, release archives.
- e2e disk use: its scratch directories and whatever the fixtures write.

Do not write anything under `/tmp`, under the system temporary directory, or anywhere outside this repository.

## Checks

For a Go change, run `go test ./...`. The `e2e` package is behind the `e2e` build tag and needs Docker. Do not start it unless the change is about a live MySQL backup, archive or cold query.
