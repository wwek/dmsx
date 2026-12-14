# dmsx 规划：整库备份 × 大表在线 DDL × 历史归档 × 文件流式备份

版本 v1 · 2026-12-14 · 基线提交 `cfec044`（`Describe the filter rules and the deleted objects as they are`）
2026-12-15 合并收口后按现状校订：M1–M4、M6 已落地。基线盘点与历史选型保留，与现状有出入的地方标了「现状（2026-12-15）」，变更记录见第 10 节。
范围：规划。本文不含业务代码，不改变任何既有实现。

---

## 0. 这份文档回答什么

四个核心目标：

1. 数据库备份要能和**大表在线 DDL** 协同，互不破坏；
2. **大表历史归档**（搬走旧行、把空间还回线上库、还能回查）；
3. **文件备份必须流式**，不能在本机落中间文件把磁盘打爆；
4. **一个数据库连接 = 一个实例 + 多库勾选**，而不是一库一连接。

本文先按代码盘点现状（第 2 节，全部给文件/函数/提交级证据），再勘查"是否已有成熟 DMS"（第 3 节：自有环境 + 外部方案），然后逐目标给出"差距 → 选型（含被否掉的方案）→ 可验证验收"（第 4 节），最后是里程碑（第 5 节）、风险与回滚（第 6 节）、拍板清单（第 7 节）、只等你回答的问题（第 8 节）。

盘点方法：读 `README.md` / `README.zh-CN.md` / `AGENTS.md` / `docs/architecture.md` / `.agents/`，再逐个读 `internal/*` 的实现，最后对自有主机做只读勘查（`docker ps`、`ss -ltnp`、文件系统）。凡是与 README 声明不一致的地方，以代码为准，并在文中标出。

---

## 1. 结论先行

| 目标 | 现状 | 一句话判断 |
| --- | --- | --- |
| 1 备份 × 在线 DDL | 两者各自能跑，但**没有任何互斥**；DDL 无"到点等人放行"闸门；DDL 会**主动删掉回滚用的旧表** | 复用 gh-ost，补闸门与互斥；不自研 |
| 2 大表历史归档 | 归档链路完整（Parquet + MD5 回读 + 按批删行），但**没有检查点、没有两阶段确认、没有删除清单、没有回灌路径** | 保留自研（差异化在对象存储 + 冷查），补齐 pt-archiver 的韧性语义 |
| 3 文件备份 | **完全不存在**（全仓无 file/volume 备份概念，`grep` 命中 0） | 集成 restic，不自研分块/去重 |
| 4 连接模型 | 一个连接死绑一个库；`SHOW DATABASES` 无实现；加库是手输字符串 | 自研（元数据模型是 dmsx 自己的），升级为实例 + 多库作用域 |

一个额外发现：现存的"流式"承诺在**备份上传**路径上成立，但在**PostgreSQL 逻辑恢复**路径上不成立——`pg_restore` 前会把整份 dump 落到系统临时目录（`internal/engine/postgres.go:171`）。这条属于目标 3 的欠账，本文一并纳入。（2026-12-15 现状：M4 已清掉，PG 逻辑恢复默认两遍读存储、从 stdin 加载；只有 `-j` 暂存到 `DMSX_DATA/.staging`，见 2.2。）

---

## 2. 现状盘点（带证据）

> 本节是基线 `cfec044` 的盘点，作为选型证据保留。M1–M4、M6 已落地（见第 5 节、第 10 节和 `docs/architecture.md`）；每一小节末尾的「现状（2026-12-15）」只写与基线不同的地方。

### 2.1 进程形态与分层

单进程：Gin HTTP API + 调度器 + 内嵌前端，元数据在 `DMSX_DATA/dmsx.db`（SQLite），密钥在 `DMSX_DATA/master.key`。

- 入口：`cmd/dmsx/main.go`（157 行，唯一入口）。
- 依赖方向：`cmd/dmsx` → `internal/app` → engine / storage / backup / archive / coldquery / onlineddl（`docs/architecture.md:28`）。
- 约束有测试守着：`internal/engine` 不得 import `internal/app` / `internal/server`（`internal/engine/boundary_test.go`）。
- 元数据仓库是一张 `records(kind, id, body)` 表，`body` 是 JSON（`internal/repo/repo.go:27-36`）。新增实体不需要迁移脚本，这是一处对规划有利的事实。

任务实体共 13 种 kind：`database / storage / backup_config / backup_run / archive_job / archive_plan / ddl_run / operator / restore / notifier / health_state / audit / wal_segment`（`internal/app/model.go:12-26`）。

### 2.2 整库备份：走哪个客户端工具、是否真流式、产物与恢复

**工具**：基线时全部 shell out 到本机客户端，不自研 dump。（2026-12-15 现状：MySQL / MariaDB 逻辑备份与恢复已改为 dmsx 自研写入器与执行器，默认 codec 为 `mysql-native` / `mariadb-native`；`mysqldump` / `mariadb-dump` 只在计划的 `dumpTool: client` 备用模式下使用。其余引擎仍 shell out，MySQL 物理在数据库主机上经 SSH 跑 `xtrabackup`。）

| 引擎 | 工具 | 位置 |
| --- | --- | --- |
| MySQL 逻辑（默认） | dmsx 自研写入器 / 恢复执行器（`mysql-native`） | `internal/engine/mysqldumpnative.go`、`internal/engine/mysqlrestorenative.go` |
| MySQL 逻辑（备用） | `mysqldump` / `mysql`（`dumpTool: client`） | `internal/engine/mysql.go` |
| MariaDB 逻辑（默认） | dmsx 自研写入器 / 恢复执行器（`mariadb-native`） | 同 MySQL（`maria=true`） |
| MariaDB 逻辑（备用） | `mariadb-dump` / `mariadb`（`dumpTool: client`） | `internal/engine/mysql.go`（`maria=true`） |
| MySQL 物理 | `xtrabackup --backup --stream=xbstream`（数据库主机上经 SSH） | `internal/engine/mysql_physical.go` |
| PostgreSQL 逻辑 | `pg_dump -Fc` | `internal/engine/postgres.go`（`dumpPostgresLogical`） |
| PostgreSQL 物理 | `pg_basebackup --pgdata=- --format=tar` | `internal/engine/postgres.go`（`dumpPostgresPhysical`） |
| MongoDB | `mongodump --archive --gzip` | `internal/engine/mongo.go` |

工具查找顺序：`DMSX_<NAME>` 环境变量 → `exec.LookPath`（`internal/engine/engine.go`）。gh-ost 额外多两级：内嵌二进制（解包到 `<DMSX_DATA>/.staging/tools`，`internal/onlineddl/ghost_embed.go`）→ 可执行文件同目录（`internal/onlineddl/tool.go`）。restic 顺序是 `DMSX_RESTIC` → 内嵌副本 → 可执行文件同目录 → `PATH`。

**是否真流式（本机不落完整中间文件）**：是，且是刻意设计。

- dump 的 stdout 直接是 `io.Writer`，没有临时文件：`runCapture` 把 `cmd.Stdout = stdout`（`internal/engine/engine.go:96-101`）。
- 管道拓扑：dump → zstd → 可选 AES-GCM → `io.Pipe` → storage（`internal/backup/pipeline.go:44-117`）。`countWriter` 同时算 SHA-256、限流、每 5 秒回报字节数（`pipeline.go:135-156`）。
- 背压是真实的：upload 慢会反压到 dump（`io.Pipe` 无缓冲），不是先落盘再传。
- 失败即删对象：任一步出错都会 `dest.Delete` 半成品（`pipeline.go:58-112`）。
- S3/七牛按 16 MiB 一块、1000 块换对象、最后写 `.parts` manifest（`internal/storage/chunk.go:16-27`，`s3.go:152-176`）。
- 仓库级护栏：`AGENTS.md:19`"A backup byte does not get written to a staging file on the way to storage"，并有 `internal/backup/pipeline_test.go`、`stream_test.go` 守着。

**基线时的例外（2026-12-15 已清掉）**：基线时 PostgreSQL 逻辑恢复会把整份 dump 落到 `os.MkdirTemp`（`internal/engine/postgres.go:171-183`），注释写明"`-L` and `-j` both need a seekable archive"。**现状（2026-12-15）**：PG 逻辑恢复默认是流式的——第一遍 `pg_restore -l` 从存储读到 TOC，第二遍用 `-L` 让归档走标准输入，不落整份副本；只有 `-j>1`（并行恢复）需要可 seek 的归档，才暂存到 `DMSX_DATA/.staging/pgrestore-*`（先做剩余空间检查，加载结束即删）。备份与恢复默认路径都不落完整副本。

**同类小落盘**：基线时散落在系统临时目录与用户缓存目录（`os.MkdirTemp("", "dmsx-mycnf-*")`、`dmsx-ddl-*`、`dmsx-pgpass-*`、gh-ost 工作目录、内嵌 gh-ost 用户缓存目录），与"任何东西都不写 `/tmp`、不写仓库外"的仓库规则（`AGENTS.md`）字面冲突。**现状（2026-12-15）**：这些全部改走 `internal/scratch`，根是 `<DMSX_DATA>/.staging`——MySQL/MariaDB `--defaults-file`、DDL 凭据、`.pgpass`、gh-ost 工作目录、PG 并行恢复暂存、Mongo 临时目录、restic 口令文件、冷查 DuckDB spill 目录都在这里；内嵌 gh-ost 与 restic 解到 `<DMSX_DATA>/.staging/tools`；每份都由使用的调用删除。`internal/scratch` 未设置根时直接报错，不回退到系统临时目录。长期留在数据目录下的只有 restic 校验/恢复缓存 `<DMSX_DATA>/cache/restic`（`TrimCache` 限 512 MiB，见 P9）。

**产物格式与恢复路径**：

| codec | 扩展名 | 可恢复方式 |
| --- | --- | --- |
| `mysql-native` / `mariadb-native` | `.sql.zst`（+`.enc`） | **2026-12-14 起默认**：dmsx 自研写入与恢复执行器，从 stdin 读、`verify` 打开时逐表比对行数与行摘要（见第 10 节） |
| `mysql-sql` / `mariadb-sql` | `.sql.zst`（+`.enc`） | 备用模式：`mysql` / `mariadb` 客户端吃 stdin（`dumpTool: client`） |
| `mysql-xbstream` | `.xbstream`（管道 zstd 后） | MySQL 物理：`xbstream -x` + `xtrabackup --prepare` 到数据目录；给了端口且打开 `verify` 才在副本上起第二个实例读行数与校验和（`internal/app/mysql_physical.go`） |
| `pg-custom` | `.dump` | `pg_restore`：默认两遍读存储、归档走 stdin（不落盘）；只有 `-j>1` 暂存到 `DMSX_DATA/.staging/pgrestore-*`，用完即删 |
| `mongo-archive` | `.archive.gz` | `mongorestore --archive` |
| `pg-base` | `.tar` | **只能下载**，不允许 pipe 回活库（`engine/engine.go:71-84`，`internal/app/jobs.go`） |

加密流头 `DMSXBK01`（`internal/streamcrypt/stream.go`）。恢复目标口令"用完即弃、不入库"（`AGENTS.md:22`，`internal/app/model.go:164-175` 的 `RestoreTarget` 不落库）。

**恢复演练**：基线时只有 MySQL 一路。`e2e/e2e_test.go:330` `TestMySQLBackupRestoreRoundTrip` 做真恢复：建 `shop_restored`、恢复、校验报表 `tables=2`、逐行校验 12000 行内容、校验被排除的表没被恢复、校验目标口令没被留存，并用受限备份用户再跑一遍。提交 `06ed4f0`。
**现状（2026-12-15）**：e2e 已覆盖 MySQL / MariaDB 逻辑恢复往返（`e2e/logical_test.go`、`e2e/multidb_test.go`）、PostgreSQL 逻辑恢复（流式与并行，`e2e/pgrestore_test.go`）、MongoDB 备份/恢复/导出（`e2e/mongo_test.go`）、MySQL 物理恢复（`e2e/mysql_physical_test.go`）；文件快照恢复与校验见 `e2e/filebackup_test.go`。仍**没有**产品化的"定时演练"入口（Databasus 有，见 3.2）；M5 未落地。

**恢复校验的深度**：基线时只有对象数。`verifyRestore` 返回 `tables=N`（`internal/app/verify.go`），MySQL 查 `information_schema.tables` 计数，PG 查 `pg_tables` 计数。**不比对行数、不比对校验和**。
**现状（2026-12-15）**：MySQL / MariaDB 自研恢复在 `verify` 打开时逐表比对行数与行摘要，对不上直接让恢复失败（`internal/engine/mysqlrestorenative.go`，见第 10 节）；PG 仍未在恢复时逐表比对行数；MySQL 物理恢复在给了端口且 `verify` 打开时读回每张表的 `COUNT(*)` 与 `CHECKSUM TABLE`，未给端口或不打开 `verify` 时只解包并 prepare、在报告里写明没有起实例。

**其它已实现能力**：保留策略三种（TIME_PERIOD / COUNT / GFS，`internal/retention/retention.go:13-19`）、单次与总量体积上限（`MaxBackupSizeMB` / `MaxTotalSizeMB`，`internal/app/model.go:124-127`）、失败重试到上限、PG 物理增量链（`backup_manifest` 侧车）、`pg_receivewal` WAL 归档、通知（Email/Telegram/Slack/Discord/Teams/Mattermost/webhook）、健康探测、审计日志。

### 2.3 大表历史归档

**归档条件与分片方式**：主键 keyset 分页，默认 5000 行一批、批间 200 ms（`internal/app/jobs.go:372-377`）。

- 取数：`SELECT * FROM t WHERE (<谓词>) AND (pk...) > (?,...) ORDER BY pk LIMIT ?`（`internal/archive/mysql.go:117-167`）。
- 谓词是**解析后重建**的，不是字符串拼接：只接受列与常量比较、`AND/OR/NOT`、括号、`IN (常量)`、`IS [NOT] NULL`、`LIKE '常量'`；函数、子查询、占位符一律拒绝（`internal/sqlident/predicate.go:12-48`，`README.zh-CN.md:100`）。这是这条路径上最值得保留的安全设计。
- 必须有主键，否则直接拒绝——因为删行按主键精确删（`internal/archive/keys.go:20-29`）。

**产物**：每批一个 Parquet 对象，流式写（`io.Pipe`，`internal/archive/run.go:163-192`），键为 `dms_archives/<db>/<table>/<year>_archive_<stamp>_<batch>.parquet`（`internal/archive/path.go:14-30`）。

**删除时机**：**逐批**，而不是整轮结束。每批：上传 → 回读对象算 MD5 → 比对一致 → 按这批主键删（`internal/archive/run.go:125-149`，`verifyMD5` 在 `194-208`）。删行按主键 `IN (...)`，每 500 个键一组（`mysql.go:182-209`）。

**失败与中断如何续做**：**没有续做**。

- 游标 `after` 只在内存里（`run.go:102,124`）。
- 进程重启后，`recoverInterrupted` 把这些 job 直接标 `failed`（`internal/app/app.go:87-96`）。
- 实际"续做"靠重跑同一条 `WHERE`：已删的行不在了，剩下的还满足条件，所以结果收敛——但**没有检查点、没有"已处理到哪"的记录**，重跑也无法证明没有漏行。
- 也没有"这批删了哪些主键"的清单。`ArchiveJob` 只有 `ObjectKeys []string` 与总数（`model.go:207-229`），没有行级范围。

**归档后如何回查**：进程内 DuckDB 读 Parquet；S3/七牛走 httpfs 只取需要的 row group，本地存储直接读目录；谓词同样先解析再下发；默认 `LIMIT 100`（`internal/coldquery/query.go:34-80`，`README.zh-CN.md:100`）。冷查与备份目标是两份独立的存储列表，Google Drive 因不可读被拒（`jobs.go:501-506`）。

**两处实现与文档/注释不一致（记录在案）**：

1. `README.zh-CN.md:29` 说"确认归档文件完整之后，再从主库删掉这些行"——读起来像"整轮确认后统一删"，实际是**逐批确认逐批删**。逐批更安全（爆炸半径小），但意味着中断时主库已部分删行。
2. `model.go:197` 注释写 `Year int // 0 = UTC year of the run`。计划路径确实会把 0 补成当年（`jobs.go:555-558`），但 ad-hoc job 路径 `StartArchive` 不补，直接拿 0 去算对象键 → 被 `ObjectKey` 的 1970..2100 校验拒掉（`jobs.go:369`，`path.go:20-22`）。前端新建 job 默认填当年（`web/src/pages/ArchivePage.tsx:237`），所以 UI 走不到；API 直调会遇到。

**破坏性动作的现状**：`deleteAfter` 是**建单时的一个勾选**（`jobs.go:385-388` 只把它写进审计详情），`POST /api/archive/jobs` 直接接受 `deleteAfter: true`（`internal/server/server.go:284-295`）。没有"先 stage、再确认、再 purge"的两阶段，也没有 dry-run 开关。

### 2.4 大表在线 DDL

**工具**：`gh-ost` 或 `pt-online-schema-change`，默认 gh-ost（`internal/onlineddl/ddl.go:104-128`）。

- 打包：`scripts/package.sh` 下载 gh-ost 官方发布包、按 `SHA256SUMS` 校验、编进可执行文件（`scripts/package.sh:2-66`，`onlineddl/ghost_embed.go`）。CI 也装 gh-ost 跑 e2e（提交 `8019f4c`、`c22f818`）。
- 进度：从 stdout 解析 `Copy: n/m x%"` 与 `ETA:`，或 pt-osc 的百分比（`ddl.go:73-89`），经 WebSocket 推前端（`server.go:329-354`，`jobs.go:780-802`）。`b22b372` 把 stdout/stderr 合成一个管道由单个 reader 读，避免乱序写同一 buffer（`ddl.go:133-157`，测试 `onlineddl/race_test.go`）。
- 端口被映射/代理/隧道时加 `--skip-port-validation`（`jobs.go:806-818`，提交 `924e75f`）。

**切换与回滚怎么控制**：这是最薄的一段。

- 只有两个状态：建单时勾了"执行到切表"就是 `--execute`，没勾就是不带 `--execute`（noop）（`jobs.go:742-745`，`ddl.go:182-186`，前端勾选框 `web/src/pages/DdlPage.tsx:103`）。
- **`--execute` 意味着 gh-ost 拷完、追平 binlog 后立刻切表**。没有 `--postpone-cut-over-flag-file`，也就没有"拷完了、等人放行"这一步（对比：该能力见 gh-ost 官方 flags 文档）。
- **`--initially-drop-old-table` 每次运行都传**（`ddl.go:176-177`）。gh-ost 默认行为是"发现同名 `_tbl_del` 就 panic 退出"，dmsx 主动把它改成"先删掉"。`_tbl_del` 正是切表后的原始表、也就是回滚材料；这条参数让"上一轮切表留下的旧表"在下一轮启动时被静默删除。
- 不传 `--ok-to-drop-table`（gh-ost 默认不删旧表），所以**本轮**切表后旧表还在——但只要再跑一次，就被上一条删掉。
- **没有回滚入口**：gh-ost 提供 `--revert` + `--old-table` 做回退，dmsx 没有任何 API/UI 调用它。
- pt-osc 路径更糟：`ptArgs` 不传 `--no-drop-old-table`，而 pt-osc 的 `--drop-old-table` **默认是 yes**，也就是切完立刻删旧表（见 pt-osc 官方文档）。这条路完全没有回滚材料。
- 也**不传 `--replica-server-id`**（`ddl.go:163-189`），gh-ost 默认 99999；官方文档明确要求并发迁移必须唯一。当前靠"没人并发"这个假设。

**现状（2026-12-15，M2 已落地）**：默认 `--postpone-cut-over-flag-file`，拷完停在 `awaiting_cutover` 等人放行（`POST /api/ddl/runs/:id/cutover`）；超时以未切表失败并保留影子表；不再传 `--initially-drop-old-table`，发现残留 `_gho/_del` 拒绝启动；切表前比对行数与主键列校验和；提供 `POST /api/ddl/runs/:id/rollback`（不调 `--revert`）；每次运行用 `--replica-server-id` 派生唯一值；常见 ALTER 先试 `ALGORITHM=INSTANT` / `INPLACE, LOCK=NONE`；按"实例 + 库"加任务锁。细节在 `docs/architecture.md` 与 `README.zh-CN.md`。

**与备份任务同时跑会不会互相干扰**：会，而且没有任何机制阻止。

- `a.track(id, cancel)` 只按 job ID 记录取消函数（`internal/app/app.go:577-588`），不按库加锁。
- 唯一的"去重"是调度轮内的局部 map：`running[run.ConfigID]` / `running[job.PlanID]`（`jobs.go:1054-1100`），只在同一轮调度里防止同一计划重复入队，**跨任务类型（备份/归档/DDL）完全没有互斥**。
- 干扰是具体的两条：
  1. **cutover 被备份卡住**。mysqldump 一条大表的 `SELECT` 在语句执行期间持有该表的 MDL 共享锁；gh-ost 的原子 `RENAME TABLE` 需要 MDL 排他锁，会等锁。gh-ost 侧有 `--cut-over-lock-timeout-seconds`（默认 3 秒）与重试，等不到就放弃切表、把 ghost 表留在原地。
  2. **备份跨过切表点**。切表后同一台库上后面的表由 mysqldump 读到的是新结构，前面已读的是旧结构——一份 dump 里混了切表前后的 schema。数据本身不出错（InnoDB 快照 + RENAME 后旧表对象仍可读），但"这份备份对应哪一版结构"没有记录，恢复后可能表结构不一致。
- 所以"备份与 DDL 协同"必须在 dmsx 内解决，靠工具自己协商不出来。

### 2.5 连接模型：一个连接只能绑一个库

证据链完整：

1. 数据结构：`Database.Database string`（`internal/app/model.go:40-59`），单值。
2. 必填校验：`name, host, port, username and database are required`，且必须是合法标识符（`internal/app/app.go:123-128`）。
3. 引擎侧：`mysqlDumpArgs` 最后 `append(args, src.Database)`——只 dump 这一个库（`internal/engine/mysql.go:46-81`）。
4. 归档：`archive.OpenMySQL(..., db.Database, ...)`，DSN 的 `DBName` 就是它（`jobs.go:456`，`archive/mysql.go:34-42`）。
5. DDL：`ALTER TABLE` 没写库名时回落到 `db.Database`（`ddl.go:98-100`）。
6. 前端：只有一个 `<input name="database" required>`（`web/src/pages/DatabasesPage.tsx:212-213`），列表项展示成 `user@host:port/database`（同文件 152 行）。
7. **全仓没有 `SHOW DATABASES` / `SHOW SCHEMAS` / `information_schema.SCHEMATA`**，也没有任何"列出库"的 API（`grep` 在 `internal/`、`web/src/`、`cmd/` 命中 0）。

PG 有一个相关但不同的能力：`IncludeSchemas []string` 是"在一个库内选 schema"，不是"选多个库"（`model.go:114`，`BackupConfig`）。

结论：目标 4 是从零加能力，不是修 bug。

**现状（2026-12-15，M1 已落地）**：`Database` 增加只读兼容的 `Scope.databases[]`，`Database` 字段保留为默认库；MySQL/MariaDB 走 `SHOW DATABASES`、PG 走 `pg_database`、Mongo 走 `listDatabases`；系统库硬排除；连接页可列出并勾选；一次运行产出每库一个对象 + `manifest.json`，恢复按库选。

### 2.6 文件备份：完全不存在

`grep -rn "rsync|restic|kopia|borg|file backup|filesystem backup|FileBackup|volume"` 在 `internal/`、`web/src/`、`cmd/` 命中 **0**。README 只在"备份"语境讲数据库（`README.zh-CN.md:21-25`）。`storage` 包是"往哪写"，不是"备份什么"。

缺的抽象（按依赖顺序）：

| 缺什么 | 现状 | 要补的边界 |
| --- | --- | --- |
| 源（source）抽象 | 只有 `engine.Source`（库连接） | 需要 `file.Source`：主机 / 路径 / 排除规则 / 是否跟随软链 |
| 任务模型 | `BackupRun` 的语义是"一个对象 + 一个 fileName"（`model.go:136-162`） | 文件备份是"一次快照 = 很多分块"，不能映射到单对象 |
| 存储后端 | 13 种 `Store`（PUT/GET/DELETE/Exists）是**对象**语义（`storage/store.go:14-52`） | 快照型仓库（带索引/去重/保留）不是对象语义，需要"仓库"而不是"桶里的键" |
| 进度 | 备份按字节数 5 秒回报（`pipeline.go:151-154`） | 需要"文件数 / 字节 / 当前文件 / 错误文件数" |
| 校验 | 备份有 SHA-256（`pipeline.go:53-54`）与恢复后表计数 | 需要仓库级 `check` 与"抽样读回真数据" |
| 恢复 | 按 backupId 恢复到一个库 | 需要"恢复到某个目录 / 只恢复某些路径" |
| 保留 | 按 run 计数/时长/GFS（`retention`） | 快照型保留（keep-last/hourly/daily/…），且要能触发空间回收 |

### 2.7 存储 / 调度 / 权限 / e2e

- **存储**：13 种类型 `LOCAL / S3 / GCS / AZURE_BLOB / OSS / SWIFT / SSH / QINIU / SFTP / FTP / GOOGLE_DRIVE / NAS / RCLONE`（`storage/store.go:14-27`）。本地存储是直写目标目录（`internal/storage/local.go:52`），键越界有校验（同文件 `28-49`）。冷查只能开 LOCAL 与 S3 系（S3/七牛/OSS/GCS），Azure/Swift/SSH 能存不能查（`architecture.md:85`）。
- **调度**：HOURLY / DAILY / WEEKLY / MONTHLY / CRON（5 段），"从未跑过的计划立即视为到期"，无法触发的 cron（如 2 月 31 日）在保存时拒绝（`internal/schedule/schedule.go:14-30`，`schedule_test.go`）。调度循环 30s 一轮（`jobs.go:1028-1041`）。
- **权限**：单人口令，bcrypt 哈希入库，HttpOnly cookie 会话，改口令使旧会话失效（`internal/app/auth.go:1-60`，`internal/server/auth.go`）。`master.key` 加密连接口令与备份流，**不是**登录口令（`architecture.md:73`）。API 不回传密钥（`Database.Public()`，`app.go:459-470`）。没有多用户/角色/工作区（`architecture.md:83`），这是刻意的单人工具取向。
- **e2e**：基线时 `e2e/` 用 `docker-compose.yml` 只拉起 **MySQL 8.4**（`e2e/docker-compose.yml:1-20`）。覆盖：逻辑备份 + 真恢复往返（`e2e_test.go:330`）、归档 + 冷查（`19`）、归档到 S3 / 七牛（`478`、`564`，S3 用进程内假服务 `s3server_test.go`）、DDL dry-run 与 12 万行真切表（`167`、`229`）、上传/冷查循环探针（`uploadloop_test.go`、`coldloop_test.go`）。
  **现状（2026-12-15）**：`e2e/docker-compose.yml` 拉起 MySQL 8.4、MariaDB 11.4、PostgreSQL 16；MongoDB 8 用 `e2e/docker-compose.mongo.yml`（独立随机项目名与端口）；MySQL 物理用 `e2e/docker-compose.physical.yml`（MySQL 8.4 + XtraBackup 8.4 + sshd）。覆盖已补上多库作用域与读视图（`multidb_test.go`、`logical_test.go`）、MySQL 物理备份与恢复（`mysql_physical_test.go`）、PG 逻辑流式/并行恢复（`pgrestore_test.go`）、MongoDB（`mongo_test.go`）、文件快照（`filebackup_test.go`）、归档中断续做/回灌/互斥（`archive_stage_test.go`）、DDL 切表闸门/回滚/并发（`ddl_gate_test.go`）。需要本机或 CI 具备 restic、PostgreSQL 客户端工具（`DMSX_PG_BIN`，需带 zstd 支持）与 MongoDB 工具（缺失时 Linux 上会从 `mongo:8` 容器提取）；4 个长耗时/百亿行用例由环境变量开关跳过。
  **缺口（2026-12-15）**：告警/通知路径没有 e2e（只有单测）；容器镜像的首次启动与 setup token 只在 `.github/workflows/image.yml` 里验证，e2e 与 `ci.yml` 的 `test` job 不覆盖；归档中断续做之后仍无"回灌后再归档"闭环测试；无产品化定时演练。
- **CI**：gofmt、`go test ./...`、e2e（含 gh-ost / restic / 客户端工具安装）（`.github/workflows/ci.yml`，提交 `8019f4c`、`c22f818`）。现状（2026-12-15）：`web` 先 `npm run build` 再 `npm test`（测试检查已构建产物）；e2e 用 `-timeout 40m` 与 job 级 `timeout-minutes: 45`，因为本地全量实测约 12 分钟；镜像构建、容器首启与 setup token 由 `image.yml` 验证。

### 2.8 四目标差距表

| # | 目标 | 已经有的 | 缺的 | 缺口性质 |
| --- | --- | --- | --- | --- |
| 1 | 备份 × 在线 DDL | 两条链路各自可用；gh-ost 已内嵌；进度可看 | 互斥锁；切表放行闸门；回滚入口；唯一 `replica-server-id`；不删旧表；schema 版本记录 | 协同与护栏 |
| 2 | 大表归档 | keyset 分片、Parquet、MD5 回读、按主键删、冷查 | 检查点续做；两阶段确认；删除清单；回灌/校验；DDL 互斥 | 韧性与可审计 |
| 3 | 文件流式备份 | 通用管道、13 种存储、调度、保留、通知 | 源抽象、快照模型、仓库型存储、进度、校验、恢复；PG 恢复落盘欠账 | 从零加 |
| 4 | 连接 = 实例 + 多库 | 单库全链路 | `SHOW DATABASES`、系统库排除、多库作用域、批量建计划/一次多库运行 | 从零加（改动面广） |

---

## 3. "数据库这块的 DMS 应该已经有成熟系统"——找到了吗

### 3.1 自有环境：没有

只读勘查（未改任何东西）：

- 项目目录：在本地若干项目目录（路径略）按名字扫 `*dms* *mysql* *backup* *databasus* *dbadmin* *yea* *archer*`，只命中：dmsx 自己、`github.com/gobackup`（上游备份工具源码，dmsx README 已致谢）、`archivekit`（压缩库，与本议题无关）、若干 `.backup`/`backups` 数据目录。**没有任何自建 DMS 或数据库管理平台项目。**
- 内网 Linux 主机（地址、数量与服务清单略）：`docker ps` 未见数据库管理类服务。**没有 Bytebase / Yearning / Archery / Databasus / phpMyAdmin / Adminer 之类在跑。**
- 监听端口也只有主机既有的服务与 SSH，没有 DMS 的 Web 端口。
- 本机工具链：有 `mysqldump`、`gh-ost`、`rclone`；没有 `mydumper`、`pt-online-schema-change`、`pt-archiver`、`restic`、`xtrabackup`、`pg_dump`、`mongodump`。

结论：**"成熟 DMS"不在现有环境里，得从外部选。**

### 3.2 外部方案：成熟的是"积木"，不是"整机"

| 系统 | 定位 | 备份 | 大表在线 DDL | 历史归档 | 文件备份 | 多库连接 |
| --- | --- | --- | --- | --- | --- | --- |
| **Archery** | SQL 审核查询平台 | ✓（MySQL/MariaDB/Oracle） | ✓（gh-ost / pt-osc） | ✓（归档到另一库/实例） | ✗ | ✓（实例 + 库） |
| **Bytebase** | 数据库变更治理 | ✗ | ✓（审核流程 + 变更） | ✗ | ✗ | ✓ |
| **Databasus** | 自托管备份 | ✓（PG 物理+逻辑、MySQL 逻辑） | ✗ | ✗ | ✗ | 部分 |
| **云厂商 DMS** | 托管平台 | ✓ | ✓（无锁变更） | ✓ | 部分 | ✓ |

（Archery 的能力矩阵见其 README 的功能清单表；Bytebase 见 README 的 Key Features；Databasus 见 README 的 Backup types / Supported databases。）

判断：

- **Archery 最接近"整机"**，但它是 Django + goInception + 一堆外部二进制的重装配，归档是"搬去另一个库"（不是对象存储 + 冷查），且不带文件备份。把它引进来等于换一个更重的运行时，dmsx 的差异化（对象存储 Parquet + 冷查 + 单个 Go 进程）会丢。
- **Bytebase 解决问题 1 的一半**（变更治理），但不管备份与归档，也不管文件。
- **Databasus 只解决备份**，而且 MySQL 只有逻辑备份（其 README 明写 "MySQL: logical only"）。dmsx 的备份能力事实上已经超过它（多了归档、冷查、DDL）。
- **云 DMS 不可自托管**，与"数据不出自己的存储"冲突。

结论：**没有一个开源/自托管系统同时覆盖四项目标。**每一项都有成熟积木（gh-ost、pt-osc、pt-archiver、mysqldump、mydumper、XtraBackup/xbcloud、restic/kopia/rclone）。所以 dmsx 的正确位置是**编排层**：连接与凭据、调度、护栏、可观测、可回滚、可验收，由它来调这些积木——而不是重写它们。这与既定原则 (a) 一致，也是第 4 节每条选型的默认答案。

---

## 4. 四个目标：差距 → 选型 → 验收

### 4.0 先明确目标 1 的含义

用户原话是"数据库备份：支持大表在线 DDL"。三种可能读法：

- **读法 A**：备份时自动做 DDL。否掉——备份任务不该改结构。
- **读法 B**：备份要能处理"很大、必须用在线 DDL 才能改"的表。这只是"大表备份"，现有 `--quick --single-transaction` 已经覆盖，不构成新目标。
- **读法 C（采纳）**：**备份与在线 DDL 在同一平台内协同、互不破坏**——大表 DDL 不能让进行中的备份失效或卡死，备份也不能阻塞 DDL；且 DDL 本身要可放行、可回滚、可追溯。

采纳 C，理由是：dmsx 已经有 DDL，用户不会为"再做一个 DDL 入口"提需求；痛点必然在两者同时作用于一个库时的相互干扰。C 也可验收（并发跑、看结果），A/B 很难写出有意义的验收。

顺带一个对 C 有实质帮助的推论：MySQL 8.4 里 `ADD COLUMN` / `DROP COLUMN` 默认就是 `ALGORITHM=INSTANT`（MySQL 8.4 手册 17.12.1）。也就是说最常见的那类 ALTER **根本不需要 gh-ost**、不需要几小时拷贝、不需要切表。dmsx 现在无条件走 gh-ost，等于把秒级操作做成了小时级操作，也把"切表风险"凭空加了上来。这条要写进选型。

---

### 4.1 目标 1：备份 × 大表在线 DDL 协同

**差距**（全部来自 2.4 / 2.7）：

1. 无跨任务互斥：备份、归档、DDL 可同时在同一个库上跑。
2. 无切表放行闸门：`--execute` 一开，拷完即切。
3. 无回滚入口，且 `--initially-drop-old-table` 会删掉上一次的回滚材料；pt-osc 路径默认切完就删旧表。
4. 无 `--replica-server-id`，并发迁移会撞号。
5. 不记录"这份备份对应哪一版 schema"，跨切表点的备份无法证明一致性。
6. 无条件走 gh-ost，浪费掉 MySQL 8.4 的 INSTANT。

**选型**：

| 子问题 | 选型 | 理由 | 被否掉的 |
| --- | --- | --- | --- |
| DDL 引擎 | **复用 gh-ost（已复用），并保留 pt-osc 作为显式备选** | 影子表/分批拷贝/binlog 追平/原子切换都是它的强项；内嵌官方发布包已解决分发；社区事实标准 | 自研 OSC（等于重写 binlog applier）；只依赖 pt-osc（默认删旧表、需 Perl + DBD::mysql、触发器法对已有触发器的表不可用） |
| 常见 ALTER 的快速路径 | **先试 `ALGORITHM=INSTANT, LOCK=NONE`（带 `lock_wait_timeout`），失败再回落 gh-ost** | MySQL 8.4 的 `ADD/DROP COLUMN`、改默认值、扩展 ENUM 尾部等是纯元数据操作；能把小时级降到毫秒级，同时消掉切表风险 | 全部走 gh-ost（慢且平白引入切表风险）；直接 `ALTER` 不加算法约束（大表上就是锁表） |
| 切表控制 | **默认 `--postpone-cut-over-flag-file`；拷贝完成后停在"待切表"，由人放行（socket `unpostpone` 或删除标志文件）；超时未放行则 `panic` 收工、保留 ghost 表** | gh-ost 官方提供该闸门与 `unpostpone` 交互命令；把不可逆动作从"自动"改成"人按" | 用 `--execute` 一把到底（现状）；用 `--critical-load` 间接挡（挡的是负载不是决策） |
| 回滚材料 | **不传 `--initially-drop-old-table`；发现残留 `_gho/_del` 就拒绝启动并提示；切表后保留 `_tbl_del`，提供"回滚"按钮调 `--revert --old-table`**（落地时改为原子 RENAME 回滚：gh-ost 1.1.11 的 `--revert` 报成功却不改名还删旧表，见 README）；pt-osc 加 `--no-drop-old-table` | 旧表是唯一能在秒级回退的东西；gh-ost 自己默认就是"不删旧表、发现残留就 panic"，dmsx 现在把这两条安全默认都覆盖掉了 | 自动 drop 旧表省空间（省的是钱，赔的是退路）；靠备份回滚（大库恢复是小时级，不是回滚） |
| 并发 | **按"实例 + 库"加任务锁；`--replica-server-id` 用 run ID 派生唯一值** | 同一库上两个 OSC 会撞 ghost 表名与 server-id；官方文档明确要求唯一 | 靠"人不会同时点两次"（现状） |
| 备份侧的协同 | **备份运行期间禁止 cutover；DDL 运行期间禁止启动新备份（同一库）；备份记录采集时刻的 schema 摘要与 binlog 位点** | 避免 MDL 互等，也避免一份 dump 混两版结构 | 允许并行 + 事后比对（无法保证，只能事后发现） |

**验收（可执行）**：

- **A1-1 常见 ALTER 走快速路径**：在 1 亿行表上 `ADD COLUMN`，判据：任务在 5 秒内成功、`information_schema.INNODB_TABLES.TOTAL_ROW_VERSIONS` 增 1、`_tbl_gho`/`_tbl_del` 均不存在、`SELECT COUNT(*)` 与改前一致。
- **A1-2 必须重建的 ALTER 停在待切表**：`MODIFY COLUMN ... NOT NULL`（需重建），判据：`Copy` 到 100% 后任务状态为"待切表"且**表未被替换**（`SHOW CREATE TABLE` 仍是旧定义）；点击放行后 10 秒内完成切换。
- **A1-3 放行超时**：待切表 30 分钟无人放行，判据：任务以 `panicked / not cut over` 结束，`_tbl_del` 不存在、`_tbl_gho` 存在（可诊断）、活表仍是旧定义。
- **A1-4 回滚**：切表成功后立即回滚，判据：`SHOW CREATE TABLE` 回到改前、`SELECT COUNT(*)` 与校验和（`CHECKSUM TABLE` 或按主键分块求和）与改前一致、旧表被清掉、回滚动作进审计。
- **A1-5 互斥**：备份运行中触发 DDL，判据：DDL 进入排队（不报错、不静默丢弃），备份结束后自动开始；反之亦然；全程只有一个任务处于 `running`。
- **A1-6 备份跨切表不再可能**：DDL 待切表期间发起备份，判据：备份被拒绝并给出"等待 DDL 结束或取消"的明确原因。
- **A1-7 并发迁移不撞号**：同一实例两个不同表同时迁移（显式放开"不同表可并行"时），判据：两者都成功，`SHOW PROCESSLIST` 中 gh-ost 连接的 `server_id` 不同。

---

### 4.2 目标 2：大表历史归档

**差距**（来自 2.3）：

1. 无检查点：中断只能整轮重跑，且无法证明没漏行。
2. 无两阶段：`deleteAfter` 是建单时的勾选，没有"先归档、看清单、再删"。
3. 无删除清单：不知道哪批删了哪些主键范围，事后无法审计、无法定向回灌。
4. 无回灌路径：Parquet 只能查，不能写回。
5. 与 DDL/备份无互斥（同 4.1）。
6. 没有 pt-archiver 那些成熟韧性语义：`--retries`、`--sentinel`、`--run-time`、`--max-lag`、`--sleep-coef`。
7. 小问题：ad-hoc job 的 `Year=0` 会被拒（2.3 第 2 条）。

**选型**：

| 子问题 | 选型 | 理由 | 被否掉的 |
| --- | --- | --- | --- |
| 归档执行器 | **保留自研（Go + Parquet + 对象存储），把 pt-archiver 的韧性语义抄进来** | dmsx 的差异点是"归档产物直接进对象存储、可按条件冷查"，pt-archiver 只能写本地文件或另一张表，无法产出 Parquet、无法做对象回读 MD5，也不进 dmsx 的任务/审计/通知体系 | 改用 pt-archiver（丢差异点，还要装 Perl + DBD::mysql；`--file` 只能落本地盘，与原则 b 冲突）；归档到另一套 MySQL（要第二套库，成本更高，且冷查变成"再查一个库"） |
| 阶段划分 | **stage（只写不删）→ manifest（写清单并封存）→ purge（按清单删）**，三段各自可重入；默认停在 stage | 破坏性动作与"已证明完整"解耦；任何一段失败都不会产生"删了但没存好"的状态 | 逐批"存完即删"（现状，中断即半删且无清单）；整轮存完再统一删（内存/清单风险集中到最后一步，且大表单轮可能跑不完） |
| 续做 | **以"已封存的批"为检查点**：每批封存后落 `checkpoint`（表、谓词、最后主键、批号、对象键、行数、MD5）到元数据仓库；重启从最后封存批继续 | 主键 keyset 天然可续；元数据仓库是 SQLite，写检查点成本可忽略 | 靠"重跑同一条 WHERE 收敛"（现状，无法证明完整性）；把游标放内存（现状） |
| 完整性证明 | **每批 Parquet 记 `min/max` 主键 + 行数 + MD5；一轮结束写一个 run manifest（总批数、总行数、主键区间覆盖）**；purge 只按 manifest 删 | 让"删了什么"可审计、可回灌、可对账 | 只记总行数（现状，无法定向回灌） |
| 回灌 | **新增 `restore-archive`：按 manifest/对象把行 `INSERT IGNORE` 回原表（或指定的目标库）**，默认 dry-run | 归档没有回灌就等于单向销毁；有回灌才能把"删主库行"降级为可逆 | 不做（等于要求用户自己写脚本）；只支持导出 CSV（丢主键语义、易重复） |
| 与 DDL/备份 | 同一把任务锁（4.1） | 归档删行 + DDL 换表同时发生在同一张表上是灾难 | 各自为政（现状） |
| pt-archiver 的语义移植 | `retries`（死锁/锁等待重试）、`sentinel`（存在即停）、`run-time`（跑够时长就优雅退出，下轮续）、`max-lag`（有从库时按延迟让路）、`sleep-coef`（按上一批耗时比例休眠） | 这些是 pt-archiver 十几年打磨出来的"低影响"经验，成本低、收益直接 | 只保留固定 `pauseMs`（现状：200 ms 定值，与库压力无关） |

**验收（可执行）**：

- **A2-1 两阶段默认**：新建归档计划不勾 purge，判据：任务结束后主库行数不变、对象存在、manifest 可下载、状态为 `staged`。
- **A2-2 确认后删除**：对 `staged` 执行 purge，判据：主库行数减少量 == manifest 行数；未命中谓词的行一行不少（用谓词补集计数验证）。
- **A2-3 中断续做**：归档 100 万行过程中 kill -9 进程，判据：重启后任务可从最后封存批继续；最终 `已归档行数 + 主库剩余匹配行数 == 初始匹配行数`；无重复对象、无重复删行。
- **A2-4 删除清单可审计**：任取 manifest 中一批，判据：按该批主键区间在归档对象里能查到、在主库里查不到；`checkpoint` 与对象内容行数一致。
- **A2-5 回灌**：对已 purge 的一轮执行回灌，判据：主库行数、校验和回到 purge 前；重复回灌不产生重复行（`INSERT IGNORE` 幂等）。
- **A2-6 冷查不受影响**：回灌后冷查仍命中同样行数。
- **A2-7 与 DDL 互斥**：归档 purge 进行中触发该表 DDL，判据：DDL 排队而非并行；审计里能看到等待原因。
- **A2-8 低影响**：在有持续写入的表上归档，判据：`max-lag` 生效（有从库时），`Threads_running` 不超过配置阈值，且任务可被 sentinel 立刻叫停（5 秒内停止取数）。

---

### 4.3 目标 3：文件流式备份

**差距**（来自 2.6）：整块缺失 + PG 恢复落盘欠账。

**选型**：

| 子问题 | 选型 | 理由 | 被否掉的 |
| --- | --- | --- | --- |
| 引擎 | **集成 restic 作为外部二进制**（沿用 dmsx 现有的"shell out 到成熟工具"路线） | restic 读文件即分块、去重、加密、直传远端，全程不落完整中间文件；`--stdin-from-command` 还能把任意命令的 stdout 当一份快照，并能感知上游退出码——正好匹配原则 (b) 和"失败不能静默" | 自研分块/去重（重写 CDC + 索引 + 保留，工期数月且不可能更稳）；`tar → gzip → 上传`（每次全量、无去重、恢复要全量下载）；rclone `rcat` 单流（适合"打一次包"，不适合反复快照） |
| 备选 | **kopia**（同类，去重 + 快照校验）作备选；**rclone** 只作"已有传输通道"的后端候选 | 三者定位重叠，选一个主力即可；rclone 的 `rcat` 是单文件流，不解决快照/增量 | 同时集成三套（维护面 ×3） |
| 仓库与目标 | **一个新的实体：文件备份计划（连接/路径 + 仓库）**，仓库落在现有存储后端之上：本地目录、S3 系、SFTP/SSH、rclone 远端 | restic 支持这些后端；复用 dmsx 已有的存储凭据管理 | 把文件备份塞进 `BackupRun`（一次快照 ≠ 一个对象，模型会拧） |
| 口令/密钥 | 仓库口令由 `master.key` 派生或单独封存，**不进配置文件、不进命令行**（用 `RESTIC_PASSWORD_FILE` 指向 0600 临时文件，用后即删） | 与现有"口令只出现在 0600 客户端文件里"的约定一致（`engine/mysql.go:100-127`） | 命令行传 `--password`（会进进程列表）；明文写配置 |
| 进度 | 解析 `restic backup --json` 的 JSON 流：文件数、字节、当前文件、错误文件数 | 满足"进度可观测"，不靠猜 | 解析人类可读输出（格式会变） |
| 保留 | 用 `restic forget --keep-last/--keep-daily/--keep-weekly/--keep-monthly --prune`，策略由 dmsx 的 `retention.Policy` 翻译 | 复用现有三种策略语义；空间回收交给 restic | 自研保留（要理解快照图，容易删错） |
| 校验 | `restic check` 定期跑；`restic check --read-data-subset=N%` 抽样真读；结果进 `BackupRun` 报告 | kopia 官方文档把"抽样真读"作为验证有效性的标准做法，restic 有等价能力 | 只算 SHA-256（无法发现分块后不可重组） |
| 恢复 | `restic restore <snapshot> --target <dir>`；支持按路径过滤；恢复到 dmsx 机器本地目录（不覆盖原路径，除非显式确认） | 与数据库恢复的"目标另填、不回写源"一致 | 恢复回原路径（误操作即覆盖生产文件） |
| 缓存 | 明确允许 restic 缓存，但**限制在 `DMSX_DATA` 下并设上限**；纯备份可 `--no-cache` | 缓存不是"完整副本"，但不能无界增长（已列入 P9 第 4 个例外：`<DMSX_DATA>/cache/restic`，上限 512 MiB） | 放任 `~/.cache/restic` 长大（会吃掉系统盘） |
| 顺带清债 | **PG 逻辑恢复改为流式**：不带 `-j`/`-L` 时直接 `pg_restore` 读 stdin；需要 `-L` 或 `-j` 时才落盘，且落盘前先检查可用空间并落 `DMSX_DATA` 下的受控临时目录 | 清掉 2.2 指出的唯一一处"整份副本落本机" | 维持现状（与原则 b 直接冲突） |

**验收（可执行）**：

- **A3-1 全程不落完整副本**：对一个 50 GB 目录做首份文件备份，判据：备份期间每 5 秒采样 `DMSX_DATA` 与系统临时目录占用，任意时刻增量 ≤ 512 MiB；`lsof -p <pid>` 不出现大于 512 MiB 的新文件；任务成功。
- **A3-2 增量**：对同一目录不改动再跑一次，判据：上传字节 ≈ 0（允许元数据 KB 级），耗时显著下降，快照与上一份可比（`restic diff` 为空）。
- **A3-3 校验**：`restic check` 通过；`--read-data-subset=5%` 通过；人为破坏一个分块后 check 必须报错（阴性对照）。
- **A3-4 恢复**：恢复到空目录，判据：文件数/总字节与源一致；抽样文件 `shasum` 一致；不改动源目录（mtime 不变）。
- **A3-5 保留**：按 COUNT=3 配置连跑 4 次，判据：只剩 3 个快照且是最新的 3 个；`--prune` 后仓库体积下降。
- **A3-6 口令不外泄**：判据：进程列表（`ps -o args`）中无口令；`DMSX_DATA` 之外无口令文件；API 响应无口令（沿用现有 `Public()` 约定）。
- **A3-7 PG 恢复流式**：不带并行的 PG 逻辑恢复，判据：全程本机占用增量 ≤ 64 MiB；带 `-j=4` 时允许落盘，但必须在 `DMSX_DATA/.staging` 下且结束即删。
- **A3-8 失败不静默**：备份中途 kill restic，判据：任务为 `failed` 并带退出码；不产生"看似成功"的快照。

---

### 4.4 目标 4：一个连接 = 一个实例 + 多库勾选

**差距**（来自 2.5）：单值 `Database.Database`，无发现能力，UI 手输。

**选型**：

| 子问题 | 选型 | 理由 | 被否掉的 |
| --- | --- | --- | --- |
| 发现 | **`SHOW DATABASES`（MySQL/MariaDB）；PG 用 `pg_database` 排除模板库；Mongo 用 `listDatabases`** | 一步拿到实例上所有库；权限由账号自然裁剪 | 读 `information_schema.SCHEMATA`（等价但更绕）；让用户手输（现状痛点） |
| 系统库 | **黑名单硬排除**：`information_schema`、`performance_schema`、`mysql`、`sys`、PG 的 `template0/template1/postgres`、Mongo 的 `admin/local/config`，并在 UI 上折叠成"系统库（不可选）" | 防止误备份系统库（备份 `mysql` 库再恢复会毁掉账号表） | 只做灰显但允许勾（等于留个陷阱） |
| 数据模型 | `Database` 增加 `Scope`：`{ databases: []string }`；**旧字段 `Database string` 保留为只读兼容**，加载时若无 `Scope` 则视作单元素 | 元数据仓库是 JSON（`repo.go`），迁移成本极低；旧记录不必重写 | 直接改名删字段（会破坏已存记录与 API 兼容） |
| 运行粒度 | **一个计划 = 一个作用域；一次运行 = 每库一个对象 + 一个 `manifest.json`**（不合并成一个大 dump） | 保留"恢复到另一个库名"的能力；保留按库保留/删除；`manifest` 让"一次运行"仍是一个可指认的恢复点 | `mysqldump --databases a b > 单流`：dump 里带 `CREATE DATABASE`/`USE`，恢复到改名目标就失效，且一库失败整轮失败 |
| 跨库一致性 | **明确接受"每库一个快照"**，并在 manifest 里记录每库各自的 binlog 位点/GTID；需要严格跨库一致时提示用"单库"模式 | 为跨库一致性去持全局读锁（`FLUSH TABLES WITH READ LOCK`）会在大表上锁死业务，与"低影响"直接冲突 | 全局读锁 + 并发 dump（看似正确，实际不可用）；假装一致（不记录位点，事后无法判断） |
| UI | 连接页"测试连接 + 列出库"，勾选框 + 全选/反选 + 搜索；显示每库表数与估算行数（来自 `information_schema.TABLES.TABLE_ROWS`，近似值） | 一次勾选即可完成"添加库" | 保持"一库一连接"（现状痛点） |

**验收（可执行）**：

- **A4-1 发现**：对一个有 5 个业务库 + 4 个系统库的实例点"测试连接"，判据：列出 5 个业务库，系统库被标为不可选且不返回给前端勾选。
- **A4-2 多库备份**：勾 3 个库建一个计划跑一次，判据：产出 3 个对象 + 1 个 manifest；manifest 列出 3 个库的键、字节、SHA-256、binlog 位点。
- **A4-3 逐库恢复**：从该次运行里只恢复第 2 个库到新库名，判据：新库里只有第 2 个库的表与数据，行数与源一致；另两个库不被创建。
- **A4-4 兼容**：升级前创建的单库连接与计划，判据：升级后照常运行、记录不变、恢复照常。
- **A4-5 权限裁剪**：用一个只被授权访问 2 个库的账号，判据：只列出 2 个库；勾选未授权的库不存在于列表（不是"列出但报错"）。
- **A4-6 保留按运行计**：COUNT=2、跑 3 次，判据：只剩最近 2 次运行的全部对象；第 3 次之前的两批对象被整体删除，不留孤儿对象（`Exists` 校验）。

---

## 5. 里程碑与顺序

排序依据三条：**先动数据模型**（后面都挂在它上面）→ **先建安全护栏**（后面才敢加破坏性动作）→ **先小后大**（快速拿到可用性收益，把最重的文件备份放最后）。

### M1 · 连接即实例 + 多库作用域（目标 4）

- 内容：`Scope` 数据模型 + 兼容读取；`SHOW DATABASES` / `pg_database` / `listDatabases`；系统库硬排除；连接页"列出库 + 勾选"；计划绑定作用域；一次运行"每库一对象 + manifest"；恢复按库选。
- 为什么第一：它改的是**每个实体都引用的那个字段**，越晚做返工越大；而且它立刻消掉用户最烦的操作（一库一连接）。
- 完成判据：A4-1 ≈ A4-6 全部通过；`go test ./...` 绿；老数据可读（A4-4）。
- 预估：数据模型 + 发现 + UI 2–3 天；运行/manifest/恢复 3–4 天。

### M2 · 任务互斥与 DDL 切表闸门（目标 1）

- 内容：按"实例 + 库"的任务锁（备份/归档/DDL 互斥矩阵、可抢占）；`--replica-server-id` 派生；去掉 `--initially-drop-old-table`，改为"发现残留即拒绝"；`--postpone-cut-over-flag-file` + `unpostpone` + 超时 `panic`；pt-osc 加 `--no-drop-old-table`；回滚入口（原计划调 `--revert --old-table`，落地时改为原子 RENAME，gh-ost 1.1.11 的 `--revert` 不可用）；`INSTANT` 快速路径；备份记录 schema 摘要 + binlog 位点。
- 为什么第二：破坏性动作（切表）在 M2 之前是"自动执行"的；任何在 M3/M4 增加的并发都只会放大它。先把闸门关上，再谈别的。
- 完成判据：A1-1 ≈ A1-7 全部通过；e2e 新增"切表→回滚"、"备份×DDL 并发"用例。
- 预估：锁与排队 2 天；gh-ost 参数与回滚 2–3 天；INSTANT 快速路径 1–2 天。

### M3 · 归档二期：两阶段 + 续做 + 清单 + 回灌（目标 2）

- 内容：stage/manifest/purge 三段；检查点落库；run manifest（批号、主键区间、行数、MD5）；`restore-archive` 回灌；移植 `retries/sentinel/run-time/max-lag/sleep-coef`；修 ad-hoc `Year=0`。
- 为什么第三：它最依赖 M2 的互斥（归档 × DDL 同表是灾难），也依赖 M1 的作用域（归档现在绑 `db.Database`）。
- 完成判据：A2-1 ≈ A2-8 通过；e2e 新增"kill -9 后续做"、"manifest 对账"、"回灌幂等"。
- 预估：5–7 天。

**M3 完成证据**（2026-12-14，本工作树实跑）：

| 判据 | 用例 | 实测到的事实 |
| --- | --- | --- |
| A2-1 | `e2e/archive_stage_test.go: TestArchiveStagesThenPurgesTheManifest` | 12000 行表、谓词命中 3000 行；任务停在 `staged`，`rowsDeleted=0`，主表仍 12000 行、谓词补集仍 9000 行；3 个 parquet 对象；`GET /api/archive/jobs/:id/manifest` 返回 `complete=true`、3000 行、3 批，每批带 objectKey、MD5、首尾主键 |
| A2-2 | 同上 | `POST .../purge` 后 `purged`、`rowsDeleted=3000`，主表 9000 行，谓词补集一行未少；每批记录的 `deletedRows == rows` |
| A2-3 | `TestArchiveResumesAfterKill` | 归档 100 万行（每批 2 万）途中 `kill -9`；重启自动续做，`rowsArchived=1000000`，50 个对象无重复、50 条检查点无重复批号；purge 后 `rowsDeleted=1000000`，主表 0 行 |
| A2-4 | `TestArchiveStagesThenPurgesTheManifest` | purge 前按批主键区间冷查命中 `id=1000`、主库也有该行；purge 后冷查仍命中、主库该区间为 0；检查点行数与对象/manifest 一致 |
| A2-5 | `TestArchiveRestorePutsRowsBack` | 默认回灌是 dry run（`rows=3000`、`inserted=0`，行数不变）；`apply:true` 后回到 12000 行且 `CHECKSUM TABLE` 与 purge 前相同；再次回灌 `inserted=0`、行数不变 |
| A2-6 | 同上 | 回灌前后冷查 `id < 101` 都是 100 行 |
| A2-7 | `TestArchivePurgeQueuesTheSchemaChange` | purge 期间 DDL 全程 `queued`、未出现 `running`；purge 结束后才开跑；DDL 记录 `waitedFor=archive <id> on payments`，审计里有 `ddl.lane ... archive <id>` |
| A2-8 | `TestArchiveThrottlesAndStopsOnSentinel` | 阈值取本 fixture 空载基线（`Threads_running` 采样值减 1 个探针线程）；一条 `SELECT SLEEP(8)` 占住线程时该轮 `waits>=1` 且记下采样值；`POST .../stop` 后 5 秒内变 `stopped`、`stopReason=sentinel`，已封存批保留、主库一行未删；`resume` 后补满 30 批、主库仍是 30000 行（暂存不删） |

未达成的部分：A2-8 的 `maxLagSeconds` 只有在 dmsx 连的是从库时才有意义，e2e fixture 只有单机，这一项没有实测。代码走 `SHOW REPLICA STATUS` 读 `Seconds_Behind_Source`（兼容 `Seconds_Behind_Master`），查不到就从不让路；要验证得接一台真实从库，制造延迟后再跑同一张表。

顺带修掉的两处：

- 谓词一行都没命中时，原来会把这一轮记为失败（`the pass sealed no batch`），定时计划在「表里还没有旧数据」时会每轮报错。现在按暂存完成结束：0 行、不写清单、`purgeStatus: skipped`（`TestArchiveWithNothingToArchive`、`internal/archive: TestArchiveWithNoMatchingRowSealsNothing`）。
- `runTimeSeconds`/失败停下的一轮，原来调度器把它当「还在跑」从而永不再来，手动「立即运行」又会新开一轮把同样的行再归档一遍。现在计划到下一轮会续做同一轮（同一 stamp、从检查点继续）；sentinel 停下的一轮不被自动续做，等操作员点头（`TestPlanContinuesItsUnfinishedPass`、`TestScheduleLeavesASentinelStoppedPassAlone`、`TestLatestUnfinishedPassTakesTheNewest`）。

**已知的后果（M3 没有加护栏）**：只暂存、不清除的计划，下一轮会把仍然匹配的行再归档一份——新的 stamp、新的对象，冷查会看到重复行。这是「暂存不删」与「计划重复跑」的组合结果，不是 bug；README 里写明了该怎么办（打开计划的清除，或每轮先处理掉上一轮）。若要根治，建议下一轮加一道护栏：同一个计划上一轮还是 `staged`（清单已写、尚未决定清除）时不再开新一轮，或在计划上把「只归档不删」做成显式模式。

### M4 · 文件流式备份 + 流式欠账清理（目标 3）

- 内容：restic 集成（探测/版本/口令文件）、文件备份计划与快照记录、`--json` 进度、保留翻译、`check` 与抽样真读、恢复到目标目录；PG 逻辑恢复改流式；清理 `/tmp` 落点（凭据文件迁到 `DMSX_DATA`，gh-ost 工作目录同理）。
- 为什么最后：它是全新产品面（新源、新模型、新存储语义、新恢复路径），体量最大，且不阻塞前三个目标的价值交付；而 PG 恢复落盘这条债顺手在这里清掉最省事。
- 完成判据：A3-1 ≈ A3-8 通过；e2e 新增"50 GB 目录首备 + 增量 + 恢复 + 抽样校验"（可用稀疏文件构造，不必真占 50 GB）。
- 预估：8–12 天。

### M6 · MySQL 物理备份：一个连接两种模式（目标 3 的补位，已落地，先于 M5）

- 内容：MySQL 加物理备份。备份在数据库主机上跑 `xtrabackup --backup --stream=xbstream`，stdout 经 SSH 进现有管道（zstd → 可选 AES-GCM → 存储），本机不落中间文件；恢复是 `xbstream -x` + `xtrabackup --prepare` 到另一个数据目录，同时给了端口并打开 `verify` 才在副本上临时起第二个实例、读回每张表的 `COUNT(*)` 与 `CHECKSUM TABLE`、再关掉（只给端口但不打开 `verify`，或没给端口时，只解包并 prepare，恢复报告写明没有起实例）。运行记录加 `method`，codec 用 `mysql-xbstream` 与逻辑的 `mysql-native` / `mysql-sql` 区分；`physicalMode` 强制 `full`。
- 为什么在这里：它是「逻辑备份之外再要一种模式」的最小完整闭环——备份能出、能存、能恢复到另一个实例并校验——而不把增量链、PITR 这些需要父备份留在数据库主机上的能力一起拖进来。
- 完成判据：真 MySQL 8.4 + 真 `xtrabackup 8.4` 的 e2e 跑通（`e2e/mysql_physical_test.go`，compose 文件 `e2e/docker-compose.physical.yml`）：清单里的两张表在恢复报告里行数与校验和一致、临时实例已停、数据目录在；同一连接上的逻辑备份仍能跑且能恢复成另一个库名。
- 明确不做：`--incremental*` 增量链（prepare 需要父备份的文件在数据库主机上，与「不留中间文件」冲突）；binlog 归档与 PITR；MariaDB（走 `mariabackup`，是另一条路径）。
- 预估：3–4 天。
- 现状（2026-12-14 落地，2026-12-15 合并后校订）：引擎、app、服务端路由、控制台与 e2e 全部落地。e2e 实测通过：`go test -tags e2e ./e2e -run TestMySQLPhysicalBackupAndRestore` 在真 MySQL 8.4.13 + 真 xtrabackup 8.4.0-8 上跑通，整实例备份 → 恢复到 `/restore/qa` → 副本上起实例 → 报告里 `shop.orders rows=5000 checksum=…` 与 `crm.accounts rows=777 checksum=…` 与源端一致 → 临时实例已停（3307 不再应答）；同一连接的逻辑备份默认 codec 为 `mysql-native`（`mysql-sql` 只在 `dumpTool: client` 的备用模式），恢复到 `shop_copy` 后 5000 行。物理恢复的二次校验需要同时给端口与 `verify: true`（`internal/app/mysql_physical.go`）。
- 现状（可选模式）：xtrabackup 不自研也不默认要求，探查结果经 `GET /api/databases/:id/physical-tools` 提前暴露，控制台把这种模式标成不可用并写出原因；保存物理计划时同样拒绝。主机不可达不算"没装"，不阻断保存。
- 落地时踩到的两个坑（写给后来的人）：MySQL 物理的辅助 SQL 必须在数据库主机上跑（本机跑会连到本机 3306 的另一个 MySQL，报 1045）；xtrabackup 8.4 已删除 `--no-timestamp`，流式备份本来也不生成时间戳目录。

### M5 · 把验收变成可重复的演练（横切，尚未落地）

- 内容：`dmsx drill`（或 API）——对最近一次成功备份做"恢复到一个临时库 → 比对行数与校验和 → 报告"；文件备份做"恢复抽样 → 比对"；归档做"manifest 对账"；结果进通知与审计；CI 里跑缩减版。
- 为什么单独列：前四个里程碑的判据大多靠人跑一次；只有做成产品功能，才可能每周都跑（这正是 Databasus 的 restore verification 做的事，也是 dmsx 目前最缺的一块）。
- 完成判据：一次演练能给出"可恢复 / 不可恢复 + 原因"的结论；失败必须让通知通道响。
- 预估：3–4 天。
- 现状（2026-12-15）：未开始，M6 已先于它落地。

顺序依赖图（落地顺序：M1 → M2 → M3 → M4 → M6，M5 未开始）：

```
M1 (作用域) ─┬─> M2 (锁/闸门) ──> M3 (归档二期)
             ├────────────────────> M4 (文件备份)
             └────────────────────> M6 (MySQL 物理，已落地，先于 M5)
M1 + M4 ──────────────────────────> M5 (演练，未开始；依赖 M1 的多库与 M4 的恢复)
```

---

## 6. 风险与回滚

### 6.1 破坏性动作的护栏

| 动作 | 后果 | 护栏 | 回滚 |
| --- | --- | --- | --- |
| 归档 purge（删主库行） | 行消失 | 默认只 stage；purge 需显式确认 + manifest 存在 + MD5 已校验；与 DDL 互斥；`max-lag`/`sentinel` 随时可停 | 按 manifest 回灌（保留原主键值，`INSERT IGNORE` 幂等） |
| 在线 DDL 切表 | 活表被替换 | 默认停在待切表；超时自动放弃；切前做"新表行数 == 旧表行数 && 主键列校验和一致"；保留 `_tbl_del` | 原子 RENAME 回滚（核对行数与校验和、删掉新表、切表后被写过则拒绝）；不使用 gh-ost 的 `--revert --old-table` |
| 多库备份 | — | 只读，无破坏性 | 删记录即删对象（已有） |
| 恢复 | 目标库被覆盖 | 目标必须是"另填的、不保存的"连接信息（已有）；M5 演练只恢复到临时库 | 恢复前对目标库做一次快照（M5 里做） |
| 文件备份恢复 | 目标目录被写 | 默认恢复到新目录，不覆盖源路径 | 目标目录是新建的，删掉即可 |

### 6.2 主要风险

1. **gh-ost 卡在待切表**：没人放行 → 任务悬挂、gh-ost 进程长期持有 binlog 连接。→ 超时 `panic`；超时阈值可配（默认 30 分钟）；通知必须发出去。
2. **INSTANT 快速路径被误用**：`ALTER` 里混了不支持 INSTANT 的子句 → 整条语句失败。→ 失败即回落 gh-ost，并把失败原因记进任务；连续两次回落要提示"这条 ALTER 需要重建"。
3. **row version 上限**：MySQL 8.4 每表最多 64 个 INSTANT 行版本，超了 `ADD/DROP COLUMN` 会被拒。→ 执行前查 `TOTAL_ROW_VERSIONS`，接近上限时改用 INPLACE 并提示。
4. **多库备份不是跨库一致快照**：用户以为"一次运行 = 一个时间点"。→ manifest 明示每库位点；UI 上写清"每库独立快照"。（2026-12-14 起，MySQL/MariaDB 已改成"一个读视图"，见第 10 节；其它引擎仍是每库独立快照。）
5. **restic 缓存吃盘**：`check --read-data` 与 `prune` 会拉数据。→ 缓存目录固定在 `DMSX_DATA` 下并设上限；`prune` 只在保留策略触发时跑。
6. **元数据仓库单文件**：SQLite 单连接（`repo.SetMaxOpenConns(1)`，`repo.go:29`）。加了检查点/清单/锁之后写入更频繁。→ 保持"每次 put 一条 JSON"的粒度，不做长事务；锁与检查点都走同一条 `Put`。
7. **口径漂移**：`README.zh-CN.md` 已有两处与实现不符（2.3 两条）。→ 每个里程碑结束时同步 README；文档里"支持/优化"这类词一律替换成可观测结果。

### 6.3 回滚本规划本身

- M1 的 `Scope` 是**只增字段 + 兼容读取**：回滚 = 忽略 `Scope`，仍用 `Database`。
- M2 的参数改动只影响新一轮运行；已完成的切换不回滚。
- M3 的 stage/manifest 是新增实体；回滚 = 保留旧"存完即删"开关（默认关）。
- M4 是新增实体，删除计划即回到现状，不影响数据库侧。
- 任何里程碑都不改既有记录格式；最坏情况是"新功能不被调用"。

---

## 7. 拍板清单

每条：**定什么 · 为什么 · 什么情况下应当推翻**。

**P1 · dmsx 是编排层，不是备份引擎（MySQL / MariaDB 逻辑备份是后来的明确例外）。**
定：基线时 dump / OSC / 分块去重 / 快照一律用成熟工具（mysqldump、pg_dump、pg_basebackup、mongodump、gh-ost、pt-osc、restic），dmsx 只做连接、调度、护栏、可观测、可回滚、可验收。**2026-12-14 起** MySQL / MariaDB 逻辑备份与恢复改由 dmsx 自己实现（`mysql-native` / `mariadb-native` 默认，走 MySQL 协议；`mysqldump` / `mariadb-dump` 保留为 `dumpTool: client` 的备用模式），MySQL 物理用 `xtrabackup`，其余引擎的 dump/OSC/去重/快照仍用成熟工具（见第 10 节）。dmsx 仍负责连接、调度、护栏、可观测、可回滚、可验收。
为什么：这些工具的边界条件（字符集、GTID、binlog 格式、行格式、copy 算法）是十年积累，自研没有胜算；而"把四件事编在一个页面里"才是 dmsx 的稀缺性。MySQL / MariaDB 逻辑备份改自研的理由是同一读视图 + 单流 + 恢复逐表验行摘要这三点需要自己掌控，详见 [mysql-logical.md](mysql-logical.md)。
推翻条件：某个工具在目标环境不可获得（如无 Perl 装 pt-osc），或它的许可/体积不适合分发。

**P2 · 连接 = 实例；库是连接的作用域，不是连接的身份。**
定：`Database` 增加 `Scope.databases[]`，旧 `Database` 字段只读兼容。
为什么：这是目标 4 的唯一正解；也是 M2/M3 需要"按库加锁"的前提。
推翻条件：某个引擎无法列库（权限受限），此时退回"手输 + 校验存在"。

**P3 · 多库运行 = 每库一个对象 + 一个 manifest，不用 `mysqldump --databases`。**
定：一次运行产出 N 个对象 + `manifest.json`；恢复按库选。
为什么：保住"恢复到另一个库名"和"按库保留"；`--databases` 会把 `CREATE DATABASE`/`USE` 写进 dump，改名恢复就废了。
推翻条件：用户明确只要"整实例一份大 dump"的归档用途（那就不需要逐库恢复）。

**P4 · 在线 DDL 默认不切表；切表必须人放行；旧表必须留着。**
定：`--postpone-cut-over-flag-file` + `unpostpone`；超时 `panic`；去掉 `--initially-drop-old-table`；pt-osc 加 `--no-drop-old-table`；提供回滚入口（落地时用原子 RENAME，不调 gh-ost 的 `--revert`，原因见 README 与 `docs/architecture.md`）。
为什么：切表是唯一"一秒内改变生产行为"的动作；gh-ost 官方默认就是"不删旧表、发现残留就停"，dmsx 现在把两条安全默认都覆盖了（`ddl.go:176-177`）。
推翻条件：明确的一次性维护窗口，且操作者书面接受"无回滚材料"。

**P5 · 同一实例同一时刻只允许一个破坏性任务；读任务可抢占。**
定：按"实例 + 库"加锁，备份/归档/DDL 互斥；备份可被有意的 DDL 抢占（取消备份，半成品对象删除——现有 `pipeline.go` 已保证）。
为什么：MDL 互等与"一份 dump 混两版结构"都无解于工具之间，只能在平台层挡。
推翻条件：只读任务之间可并行（不同库的备份、不同表的迁移），但必须显式开启并记录 `replica-server-id`。

**P6 · 归档三段式：stage → manifest → purge，默认停在 stage。**
定：`deleteAfter` 不再是建单勾选，而是 purge 阶段的显式确认。
为什么：把不可逆动作从"计划属性"改成"一次性决策"；也让"归档"能先当"导出"用。
推翻条件：高频小表归档（每日几万行）需要全自动——此时允许计划级"自动 purge"，但要留 `run-time` 与 sentinel。

**P7 · 归档执行器保留自研，但语义对齐 pt-archiver。**
定：不自研的部分是"分块/重试/限速/停止"这些语义——它们直接移植 pt-archiver 的做法（`retries`、`sentinel`、`run-time`、`max-lag`、`sleep-coef`）；自研的部分只有"Parquet + 对象存储 + 冷查"。
为什么：pt-archiver 写不了 Parquet、也进不了对象存储与冷查体系；但它的"低影响"经验值得抄。
推翻条件：将来要求"归档到另一套 MySQL"（那时应直接用 pt-archiver）。

**P8 · 文件备份集成 restic，不自研分块/去重。**
定：restic 作外部引擎；dmsx 负责计划、进度、保留翻译、校验、恢复、审计；仓库建在现有存储后端之上。
为什么：restic 天然"读文件即分块直传"，满足原则 b；`--stdin-from-command` 还能把任意命令输出变成快照并传递退出码。
推翻条件：需要 Windows 客户端或需要"单文件流式"（那时用 rclone `rcat`）；或 restic 的仓库格式不能满足合规（改用 kopia）。

**P9 · 本机不落完整副本是硬约束，例外只有四处且必须可计量。**
定：允许的落盘只有 (1) WAL 短队列；(2) 0600 客户端凭据文件（KB 级，用后即删，落在 `<DMSX_DATA>/.staging`）；(3) 需要 seekable 归档的恢复（PG 带 `-j`），必须落在 `<DMSX_DATA>/.staging`、有空间预检、结束即删；(4) restic 校验/恢复/差异用的缓存 `<DMSX_DATA>/cache/restic`，由 `TrimCache` 限 512 MiB，备份本身带 `--no-cache`。其余一律禁止。
为什么：用户的原话是"不要让中间文件把我的磁盘打爆"；这条不能被"临时用一下"侵蚀。restic 缓存是唯一不随调用删除的例外，因为它跨调用复用且已设上限。
推翻条件：无。若某工具必须落盘，则该工具不进入 dmsx 的备份路径。

**P10 · 验收只写可观测结果，不写"支持/优化"。**
定：每个里程碑的判据必须是"命令 + 观察 + 通过阈值"，并尽量固化成 e2e。
为什么：README 已经出现"文档说 A、代码做 B"的两处偏差（2.3），根因就是判据不具体。
推翻条件：无。

---

## 8. 只等你回答的问题

这三个是**事实**，不是偏好；拿到就能把 M2 / M3 / M4 的参数定死。不回答也能开工 M1。

1. **生产 MySQL 有没有从库、`binlog_format` 是什么？** 影响 gh-ost 用 `--allow-on-master` 还是连从库、要不要 `--throttle-control-replicas`、`max-lag` 设多少。目前 dmsx 硬编码 `--allow-on-master` + `--assume-rbr`（`onlineddl/ddl.go:174-175`），默认假设"单机 + ROW"。
2. **归档删掉的主库行，业务上有没有"必须保留 N 年"的合规要求？** 影响 purge 的默认策略（是否允许自动 purge、保留期下限），以及是否需要"归档对象不可删除"的锁。
3. **文件备份要覆盖什么？** 是本机目录、还是远端主机上的目录（需要 SSH 到目标机读盘）、还是数据库的物理文件目录（那是 XtraBackup 的领域，不是 restic 的）？三者选型不同：远端目录要在目标机跑 restic（或走 `sftp:` 后端），本机目录直接读。

---

## 9. 证据索引

代码（行号为基线 `cfec044`）：

- 备份工具与参数：`internal/engine/mysql.go:12-96`、`internal/engine/engine.go:53-120`、`internal/engine/postgres.go:162-198`
- 流式管道：`internal/backup/pipeline.go:44-156`、`internal/storage/chunk.go:16-27`、`internal/storage/s3.go:152-176`
- 归档：`internal/archive/run.go:71-208`、`internal/archive/mysql.go:117-211`、`internal/archive/keys.go:20-29`、`internal/archive/path.go:14-30`
- 冷查：`internal/coldquery/query.go:34-80`、`internal/sqlident/predicate.go:12-48`
- 在线 DDL：`internal/onlineddl/ddl.go:93-226`、`internal/onlineddl/tool.go:11-28`、`internal/onlineddl/ghost_embed.go:14-40`
- 任务编排：`internal/app/jobs.go:91-113`（备份）、`353-499`（归档）、`712-837`（DDL）、`1028-1100`（调度去重）
- 连接模型：`internal/app/model.go:40-59`、`internal/app/app.go:119-128,426-457`、`web/src/pages/DatabasesPage.tsx:212-213`
- 元数据与认证：`internal/repo/repo.go:27-42`、`internal/app/auth.go:1-60`、`internal/server/auth.go`
- 恢复校验：`internal/app/verify.go:9-25`、`internal/app/jobs.go:970-1014`
- 仓库规则：`AGENTS.md:19,22,32`、`docs/architecture.md:45-85`、`.agents/skills/whole-backup/SKILL.md:10-45`

提交：

- `cfec044` 基线（HEAD）
- `924e75f` 在线 DDL 支持被翻译的端口，并测真切表（12 万行）
- `b22b372` DDL 输出改为单 reader 读取
- `8019f4c` / `c22f818` CI 安装并固定 gh-ost 发布名
- `06ed4f0` 整库备份的恢复往返测试
- `63deb8b` S3 前缀路径的归档与冷查
- `5c22a09` 通知、健康检查、体积上限、备份用户、审计

外部事实（均为官方文档）。逐条的原文要点、在代码里的落点、以及复核方法，收在 [reference-external-tools.md](reference-external-tools.md)：

- gh-ost 参数（`--postpone-cut-over-flag-file`、`--ok-to-drop-table`、`--revert`/`--old-table`、`--initially-drop-*`、`--replica-server-id`）：<https://github.com/github/gh-ost/blob/master/doc/command-line-flags.md>
- gh-ost 切表算法：<https://github.com/github/gh-ost/blob/master/doc/cut-over.md>
- gh-ost 交互命令（`unpostpone`、`panic`、`status`）：<https://github.com/github/gh-ost/blob/master/doc/interactive-commands.md>
- pt-online-schema-change（`--dry-run`、`--drop-old-table` 默认 yes、`--history`/`--resume`、`--max-load`/`--critical-load`）：<https://docs.percona.com/percona-toolkit/pt-online-schema-change.html>
- pt-archiver（`--where` 必填、`--limit`/`--txn-size`/`--commit-each`、`--dry-run`、`--sentinel`、`--no-delete`、`--retries`）：<https://docs.percona.com/percona-toolkit/pt-archiver.html>
- Percona XtraBackup + xbcloud（`--stream=xbstream` 直传云端、不占本地盘）：<https://docs.percona.com/percona-xtrabackup/8.4/xbcloud-binary-overview.html>
- mydumper/myloader（多线程、一致快照、按表分文件）：<https://github.com/mydumper/mydumper>
- restic 备份（`--stdin-from-command`、退出码语义）：<https://restic.readthedocs.io/en/stable/040_backup.html>
- rclone `rcat`（stdin 直传单文件、不可重试的限制）：<https://rclone.org/commands/rclone_rcat/>
- kopia 快照校验（`snapshot verify --verify-files-percent`）：<https://kopia.io/docs/advanced/consistency/>
- MySQL 8.4 在线 DDL（`ADD/DROP COLUMN` 默认 `ALGORITHM=INSTANT`、row version 上限 64）：<https://dev.mysql.com/doc/refman/8.4/en/innodb-online-ddl-operations.html>
- Archery 能力矩阵（审核/执行/备份/数据归档/gh-ost）：<https://github.com/hhyo/Archery>
- Bytebase 定位（变更治理、RBAC、SQL 审核）：<https://github.com/bytebase/bytebase>
- Databasus（PG 物理+逻辑、MySQL 仅逻辑、恢复验证）：<https://github.com/databasus/databasus>

---

## 10. 变更记录

**2026-12-14 · MySQL / MariaDB 逻辑备份与恢复改为自研**

- 自研写入器与恢复执行器落地，codec 为 `mysql-native` / `mariadb-native`；`mysqldump` / `mariadb-dump` 与客户端工具保留为按计划的备用模式（`dumpTool: client`）。
- `mysql` 客户端在这条链路上不再被调用：探活、列库、目录查询、校验和、只读账号都改走 Go 驱动。
- 跨库改为一个读视图：`FLUSH TABLES WITH READ LOCK` + 每连接 `START TRANSACTION WITH CONSISTENT SNAPSHOT` + 锁内读位点与 GTID；拿不到锁时 manifest 写 `consistent: false`。第 6.2 节风险 4（多库不是一致快照）在 MySQL/MariaDB 上关闭。
- 恢复后逐表比对行数与行摘要（`verify` 打开时），6.2 节第 3 条"不比对行数、不比对校验和"在 MySQL/MariaDB 上关闭。
- 细节、覆盖矩阵、许可证与复核方式见 [mysql-logical.md](mysql-logical.md)；mydumper 的行为对照与 GPL-3.0 说明见 [reference-external-tools.md](reference-external-tools.md) 第 3.1 节。
- 未变：PostgreSQL 逻辑/物理、MongoDB、在线 DDL、归档、文件备份仍走外部工具；规划第 7 节 P1 对这几项不变。
- 复核修正：视图改为在 `CREATE VIEW` 前写 `DROP VIEW IF EXISTS`，脚本可重复执行；恢复遇 1050 时按**失败语句自己的对象名**清理（不再用上一次 `DROP` 的记忆，否则会误删刚恢复的表）；`DROP VIEW` 撞上同名表的 1347 交给后续 1050 处理。e2e 增加「同一目标库连做两次恢复」。
- e2e 端口与 compose 项目名可注入（`DMSX_E2E_PROJECT`、`DMSX_E2E_MYSQL_PORT`、`DMSX_E2E_MARIADB_PORT`，不设即默认），几个工作树并行跑互不抢容器与端口。

**2026-12-15 · 六个功能分支合并进集成分支后的校订**

- 已合入并落地：M1 多库作用域、M2 任务互斥与 DDL 切表闸门/回滚、M3 归档三段式与续做、M4 文件流式备份与 PG 恢复流式、M6 MySQL 物理备份、部署/元数据加固、告警与访问限制、第三方组件声明。M5（可重复演练）未开始。
- 本文按现状改掉的过时事实：MySQL / MariaDB 逻辑备份默认 `mysql-native` / `mariadb-native`（`mysqldump` 为 `dumpTool: client` 备用，P1 不再写"一律 shell out"）；MySQL 工具表补 native 与 `xtrabackup`；PG 逻辑恢复默认流式、仅 `-j` 暂存；`/tmp` 与用户缓存目录的凭据/工作目录全部迁到 `internal/scratch`（`<DMSX_DATA>/.staging`，冷查 DuckDB spill 也在内），P9 例外补 restic 缓存（`<DMSX_DATA>/cache/restic`，512 MiB）；M6 排在 M5 之前并更新依赖图；2.4/2.7 与第 6 节补现状（DDL 回滚改为原子 RENAME，e2e 已覆盖 MariaDB / MongoDB / MySQL 物理 / PG 恢复 / 文件快照）。
- 代码收口：`BackupConfig.parallel` 改名 `dumpWorkers`（`BackupConfig.DumpWorkers`）、`BackupRun.parallel` 改名 `sharedRun`（`BackupRun.SharedRun`），与 `RestoreTarget.Parallel`（pg_restore `-j`）区分并在前后端一致；`RunManifest.Method` 补赋值（`logical` / `physical`）；e2e 物理用例下次启动前自动 `docker compose down -v` 清掉上次失败留下的栈；容器镜像的 restic 来自 apt 包而非内嵌副本，文档已写明。
