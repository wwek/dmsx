# 外部工具与来源参考

本文记录 dmsx 依赖的**外部工具事实及其官方出处**。它和 [plan.md](plan.md) 的分工是：

- `plan.md`：我们**决定**怎么做（选型、里程碑、验收、拍板）。
- 本文：我们**凭什么**这么决定（官方文档原文要点、链接、复核方式）。

规则：

1. 只收官方来源（上游仓库文档、厂商官方文档）。博客、二手教程、AI 摘要一律不收。
2. 每条事实必须能落到一个**具体的 flag、默认值或语义**上，而不是"支持 DDL"这种无法验证的说法。
3. 每条都写"在 dmsx 里的落点"——哪个包、哪条拍板用到它。用不上的事实不要收。
4. 事实会变。复核方式写在文末，升级工具版本后先复核再引用。

取用日期：2026-12-14。代码基线：`cfec044`。校订：2026-12-15（合并收口后修正重复编号、M6 命名与交叉引用）。

---

## 1. 在线 DDL

### 1.1 gh-ost

| 项 | 内容 |
| --- | --- |
| 定位 | GitHub 的在线表结构变更工具：影子表 + 分批拷贝 + binlog 追平 + 原子切换 |
| 来源 | 参数全表 <https://github.com/github/gh-ost/blob/master/doc/command-line-flags.md><br>切换算法 <https://github.com/github/gh-ost/blob/master/doc/cut-over.md><br>运行中交互 <https://github.com/github/gh-ost/blob/master/doc/interactive-commands.md> |
| 在 dmsx 的落点 | `internal/onlineddl/ddl.go`（`ghOstArgs` / `Run` / `resolveTool`）、`internal/onlineddl/ghost_embed.go`；plan.md 的 P4 / P5、4.1 节 |

已提取事实：

1. **`--postpone-cut-over-flag-file`**：给了文件名后，只要该文件存在，切表就不发生。该 flag 设置时，gh-ost 期望文件在启动时存在，否则尝试创建；既不能存在也不能创建则报错退出。删除文件、或通过交互命令 `cut-over` 都会触发切换。
   → 这就是"拷完了、等人放行"的官方闸门。dmsx 目前**没有使用**（`ddl.go:163-189` 的 `ghOstArgs` 里没有它）。
2. **交互命令 `unpostpone`**：在 postpone 状态下指示 gh-ost 立刻停止推迟、执行切换。另有 `throttle` / `no-throttle` / `panic` / `status` / `sup` / `chunk-size=` / `max-load=` / `nice-ratio=` 等，可运行时改。接口是 Unix socket（`--serve-socket-file`）或 TCP（`--serve-tcp-port`）。
   → dmsx 已传 `--serve-socket-file`（`ddl.go:178`），但从不连这个 socket。闸门接上后，"放行"就是往 socket 写 `unpostpone`。
3. **`--initially-drop-ghost-table` / `--initially-drop-old-table`**：默认 gh-ost 发现 ghost 表 / changelog 表**会 panic 中止**；必须显式给这两个 flag 才允许先删。官方措辞是"gh-ost 不应该对用户的表做假设，删表可能是危险且加锁的操作，所以让用户显式批准"。
   → dmsx **每轮都无条件传这两个**（`ddl.go:176-177`）。`_tbl_del` 正是切表后的原始表（回滚材料），所以这条等于"下一轮启动时静默删掉上一轮的回滚材料"。
4. **`--ok-to-drop-table`**：默认**关闭**。成功迁移后是否 drop 旧表（及 checkpoint 表）由它控制，官方理由是"drop 表可能是长时间加锁操作"。
   → dmsx 不传它，所以**本轮**切表后旧表仍在；但只要再跑一轮，就被第 3 条删掉。
5. **`--revert` + `--old-table`**：回退一次已完成的迁移。`--revert` 必须与 `--old-table` 一起用，且不能与 `--resume`、`--move-tables` 同用。
   → dmsx **没有任何回滚入口**调用它。这是 4.1 节"回滚材料"选型的依据。
6. **`--replica-server-id`**：默认 `99999`。官方原文："If you run multiple migrations then you must provide a different, unique `--replica-server-id` for each `gh-ost` process"，并建议用 `1000000000+$$` 之类。
   → dmsx 不传，靠"不会并发"的假设（`ddl.go:163-189`）。并发迁移会撞号。
7. **`--checkpoint` + `--resume`**：可周期性把迁移进度写到 `_${table}_ghk` 表（`--checkpoint-seconds` 默认 300），中断后 `--resume` 从检查点续做。
   → dmsx 未使用；中断即从头拷。属于"可选增强"，不进本轮里程碑。
8. **`--cut-over`**：默认 `atomic`（两连接 + 哨兵表的原子交换，未成功的连接会短暂阻塞但要么看到旧表要么看到新表）；`two-step` 是 Facebook 式非原子改名，中间有一瞬表不存在。
   → 保持默认 atomic；不要为了"看起来更快"改成 two-step。
9. **`--cut-over-lock-timeout-seconds`**：标准 OSC 下默认 3 秒，超时即本次切换失败并重试。
   → 这是"备份的长 SELECT 会卡住切表"的机制解释：RENAME 需要 MDL 排他锁，等不到就放弃本次尝试。
10. **`--max-load` / `--critical-load`**：前者到阈值就**限流**，后者到阈值就 **panic 退出**；`--critical-load-interval-millis` 给"再确认一次"的宽限，`--critical-load-hibernate-seconds` 改成休眠而非退出。
    → dmsx 两者都不传，依赖工具默认值；若要"低影响"落地，这两个是现成旋钮。
11. **`--attempt-instant-ddl`**：先尝试 MySQL 8.0 的 instant DDL，失败自动回落普通流程；默认关闭，官方说风险"相对较小"，但可能在开始阶段拿一次元数据锁。
    → 这是"先试 INSTANT"的另一条路（在 gh-ost 内部），可与 dmsx 自己的 INSTANT 预检并存，二选一即可。
12. **`--allow-on-master`**：默认 gh-ost 希望连从库、自己推断主库；直连主库必须显式批准。`--assume-rbr` 跳过 binlog 格式验证（省掉一次 `STOP SLAVE; START SLAVE`，也就不需要 SUPER）。
    → dmsx 硬编码这两个（`ddl.go:174-175`），等价于假设"单机 + ROW"。plan.md 第 8 节问题 1 就是问这个假设是否成立。
13. **`--panic-flag-file`**：文件出现即立刻终止、**不做清理**。
    → dmsx 已传（`ddl.go:179`），但目前没有任何路径去创建这个文件，等于闲置的急停开关。

### 1.2 pt-online-schema-change（Percona Toolkit）

| 项 | 内容 |
| --- | --- |
| 定位 | 触发器法的在线改表：建新表、拷贝、用触发器同步增量、原子 RENAME |
| 来源 | <https://docs.percona.com/percona-toolkit/pt-online-schema-change.html>（文档版本 3.7.2） |
| 在 dmsx 的落点 | `internal/onlineddl/ddl.go` 的 `ptArgs`；plan.md 4.1 节 |

已提取事实：

1. **`--[no]drop-old-table` 默认 `yes`**：改名完成后默认**删掉原表**。只有 `--no-drop-old-table` 才留。
   → dmsx 的 `ptArgs` 不传，所以走 pt-osc 的路径**切完即毁回滚材料**（`ddl.go:193-207`）。
2. **`--dry-run`**：建新表并改，但不建触发器、不拷数据、不替换原表。与 `--execute` 互斥。
   → dmsx 在 `Execute=false` 时传 `--dry-run`（`ddl.go:203-206`），语义正确。
3. **`--execute`**：不给就只做安全检查然后退出。→ 与 gh-ost 的"noop"同义。
4. **`--history` + `--resume`**：把进度写进历史表，中断后可按 job id 续做；前提是上一次用了 `--history`、`--nodrop-new-table`、`--nodrop-triggers`。
   → dmsx 未使用。
5. **`--max-load` 默认 `Threads_running=25`，`--critical-load` 默认 `Threads_running=50`**（后者到阈值直接中止）。
6. **`--recursion-method` 默认 `processlist,hosts`**：会自己找从库并监控延迟（`--max-lag` 默认 1s）。
   → dmsx 传 `--recursion-method=none`（`ddl.go:200`），等于**主动关闭了从库延迟保护**。这在单机场景没问题，在有从库的场景是隐患。
7. **`--preserve-triggers`**：表上已有触发器时必须给（MySQL 5.7.2+ 才允许同事件多触发器）；不给则工具因触发器冲突无法工作。
   → dmsx 不传。有触发器的表走 pt-osc 会失败，应回落到 gh-ost。
8. **`--reverse-triggers`**：可让新表的改动反向同步回旧表，作为"旧表继续可用"的安全网；要求 `--no-drop-old-table`。
9. 工具本身要求 Perl + DBI + DBD::mysql；权限需要 PROCESS / SUPER / REPLICATION SLAVE 等。
   → 这是"不自研 OSC、但也别只押 pt-osc"的现实理由（目标机不一定有 Perl 环境）。

---

## 2. 历史归档

### 2.1 pt-archiver（Percona Toolkit）

| 项 | 内容 |
| --- | --- |
| 定位 | 按索引向前 nibble，把旧行搬到另一张表或文件，或就地删除 |
| 来源 | <https://docs.percona.com/percona-toolkit/pt-archiver.html>（文档版本 3.7.2） |
| 在 dmsx 的落点 | plan.md 4.2 节"语义移植"一行；`internal/archive/*` 是对照实现 |

已提取事实：

1. **`--where` 必填**。官方特意说明"For safety, `--where` is required"；要全表就写 `1=1`。
   → dmsx 同样强制谓词非空（`internal/sqlident/predicate.go:24-26`），语义一致，可以引用为"这不是我们多此一举"。
2. **必须给 `--dest`、`--file`、`--purge` 之一**：搬到另一张表 / 写文件 / 就地删。
   → 这正是 dmsx 不能直接复用的原因：它没有"写 Parquet 到对象存储"这个 dest。
3. **`--limit`（每批行数，默认 1）与 `--txn-size`（每事务行数，默认 1）是性能关键**，官方给了 500 左右的量级参考。`--commit-each` 等价于把两者设成同值，并避免"为了找下一批而长时间持有事务"。
4. **`--dry-run`**：打印将执行的 SQL 后退出。
5. **`--sentinel`（默认 `/tmp/pt-archiver-sentinel`）**：文件存在即优雅停止；`--stop` 创建它、`--unstop` 删除它。
   → dmsx 没有等价物；现有 `Cancel` 是进程内 context 取消，跨进程/跨重启不可用。
6. **`--run-time`**：跑够时长就退出，便于 cron 分片跑；**`--why-quit`** 报告退出原因（区分"跑完了"和"时间到了"）。
7. **`--max-lag`（默认 1s）+ `--check-replica-lag`**：从库延迟超阈值就让路；**`--sleep-coef`**：按上一批 SELECT 耗时比例休眠（比固定 sleep 更贴库压力）。
   → dmsx 现在只有固定 `PauseMS=200`（`jobs.go:375-377`），与库压力无关。
8. **`--retries`（默认 1）**：锁等待超时/死锁的重试次数，用完才报错退出。
9. **`--no-delete`**：只搬不删——这就是"dry-run 之外的第二道保险"，也说明"归档"与"删除"在成熟工具里本来就是两个开关。
10. **`--bulk-delete` / `--bulk-insert`** 的取舍：批量更快，但批量删会绕开插件的 `is_archivable()` 判断（"won't archive but will still be deleted"）。官方明确警告。
    → 这条直接支撑 dmsx 的"按主键精确删"设计：为省时间改成按范围删，会引入"该留的被删"的风险。
11. 已知限制：PXC 上 commit 失败不重试；`--file` 是 LOCAL INFILE 格式（`\N`、`\t`），不是列式格式。

---

## 3. 整库备份

### 3.1 mydumper / myloader

| 项 | 内容 |
| --- | --- |
| 定位 | 多线程逻辑备份/恢复，按表分文件，一致快照 |
| 来源 | <https://github.com/mydumper/mydumper>（README + `docs/html/mydumper_usage.html` + `docs/html/myloader_usage.html`） |
| 许可证 | **GPL-3.0**（`LICENSE` 为 GNU GPL v3，2026-12-14 取用）。dmsx 不拷它的代码：只按行为对照，实现用 Go 重写 |
| 在 dmsx 的落点 | `docs/mysql-logical.md` 第 7 节的对照清单；`internal/engine/mysqldumpnative.go` 与 `mysqlrestorenative.go` 按这些行为自己实现 |

已提取事实：

1. 一致性机制（README "How does consistent snapshot work?"）：`FLUSH TABLES WITH READ LOCK` → 读元数据（`SHOW MASTER STATUS` 等）→ 各线程 `START TRANSACTION WITH CONSISTENT SNAPSHOT` → 全部就绪后 `UNLOCK TABLES`。README 同时写明**非事务引擎不在此保证内**。
   → dmsx 用的是同一手法（写锁 + 每连接快照 + 锁内读位点），差别是位点优先读 `performance_schema.log_status`（一次读齐位点与 GTID），并把"没拿到锁"这件事写进 manifest。
2. 输出是**每表一个文件 + 元数据**，不是单流；`--exec` 可对每个文件跑外部命令（gzip 等），但 `--exec` 单线程。
   → dmsx 要的是单流直传存储（硬约束），所以按表并行读、语句级串行写同一条管道。
3. `-t, --threads`：默认 4（0 = CPU 数）。
4. `-r, --rows`：按行数切块；`-F, --chunk-filesize`：按 MB 切文件。
   → dmsx 不切块读（一次结果集顺序读，InnoDB 天然按主键顺序），切块落在写入侧：一条 `INSERT` 最多 1000 行或 512 KiB。
5. `-s, --statement-size`：`INSERT` 目标字节数，默认 1000000。
6. `--skip-definer` / `--replace-definer`（mydumper 与 myloader 都有）：去掉或替换 `CREATE` 里的 DEFINER，默认不改。
   → dmsx 默认去掉（恢复到另一个实例不需要源实例的账号），理由与 myloader 的 `--skip-definer` 相同。
7. `--tz-utc` 默认开：dump 顶部 `SET TIME_ZONE='+00:00'`，让 TIMESTAMP 跨时区可搬。
   → dmsx 的脚本头同样 `SET SESSION time_zone='+00:00'`，恢复会话也用同一值时区。
8. `--stream` 的取值（`NO_STREAM` / `NO_DELETE` / `NO_STREAM_AND_NO_DELETE` / `UNPACK` / `TRADITIONAL`）说明它的"流"仍是**先落文件再输出**；dmsx 的流是边读边写，不落本地文件。
9. 对超大字串主键有专门的 planner（`--string-pk-planner=metadata` + `--max-char-size` + `--string-pk-planner-max-prefixes`），用 EXPLAIN 探测把表切成前缀块。
10. 有 `[db.table]` 级配置：`where`、`limit`、`columns_on_select` 等。
11. 备份期间慢查询会导致 dump 中止或被杀（官方作为"预防措施"写明）。

判断依据：单流 + 无本地落盘是 dmsx 的硬约束，mydumper 的"多文件"模型与之冲突；但在**表特别大、需要并行**时可以按"每表一个对象"接进来——这需要 manifest 支持多对象，正好与多库方案同构。

### 3.2 Percona XtraBackup + xbcloud

| 项 | 内容 |
| --- | --- |
| 定位 | MySQL 物理热备；xbcloud 把 xbstream 流直接写进对象存储 |
| 来源 | <https://docs.percona.com/percona-xtrabackup/8.4/xbcloud-binary-overview.html> |
| 在 dmsx 的落点 | MySQL 物理备份（M6）：`internal/engine/mysql_physical.go`、`internal/tunnel/exec.go` |

已提取事实：

1. 官方定位原话：streaming 让备份**不需要本地磁盘空间**——"without requiring local disk space"。
2. 用法：`xtrabackup --backup --stream=xbstream --target-dir=/tmp | xbcloud put --storage=s3 ... <name>`。
3. 存储形态：分块对象，命名 `backup_name/database/table.ibd.NNN...`；**默认块 10 MB**，可用 `--read-buffer-size` 调。
4. 支持 S3 及 S3 兼容（MinIO/Wasabi/DO Spaces）、Swift、GCS、Azure。
5. `--md5` 会为每块算 MD5 并落 `backup_name.md5`；`--parallel` 可并行上传；支持指数退避重试。
6. 支持部分恢复：`xbcloud get <name> ibdata1 sakila/payment.ibd` 只取需要的分块。
7. 8.4.0-8 把 `--incremental-basedir` / `--incremental-dir` 改名（旧名仍接受但有弃用警告）。

判断依据：这是"物理备份也流式"的成熟答案。M6 接入了流式备份与"恢复到另一个数据目录"两条路，理由与取舍见 3.2.1。

### 3.2.1 XtraBackup 流式物理备份落地时核对过的原文

| 项 | 内容 |
| --- | --- |
| 备份流 | <https://docs.percona.com/percona-xtrabackup/8.4/take-streaming-backup.html> |
| 恢复流程 | <https://docs.percona.com/percona-xtrabackup/8.4/restore-a-backup-from-xbstream.html>、社区回答 <https://forums.percona.com/t/how-to-use-xbstream-to-restore/34233/2> |
| 参考实现（只学设计） | <https://github.com/wal-g/wal-g/blob/master/docs/MySQL.md> |
| 许可证 | Percona XtraBackup：GPLv2；wal-g：见仓库 LICENSE（GitHub 元数据为 `NOASSERTION`，非 SPDX 标准头）；Databasus：Apache-2.0 |

已提取事实：

1. **`--stream` 就是 xbstream**：8.4 文档的写法是 `xtrabackup --stream`，`--stream=xbstream` 是老写法，两者都进 STDOUT；"xtrabackup uses xbstream to stream all of the data files to STDOUT"。
2. **流式备份必须 prepare 才能恢复**：文档原文 "The streamed backup must be prepared before restoration. Streaming mode does not prepare the backup." 恢复是 `xbstream -x -C <dir>`，再 `xtrabackup --prepare --target-dir=<dir>`，最后 `--copy-back` 或直接在目录上起 mysqld。
3. **版本必须与服务端同系列**：8.4 的 XtraBackup 不能备 8.0/9.x；错配的典型后果是"备出来了但 prepare 不过"。
4. **压缩可以两边做**：`--compress` 在 8.4 默认 ZSTD，落地成 `*.zst`，恢复前要 `--decompress`；而 xbstream 本身是个容器，把整条流交给管道 zstd 一样能压，恢复时先解压再喂 `xbstream -x`，少一个 `--decompress` 步骤。dmsx 选后者，因为管道已经在做 zstd，且 `CompressInPipeline` 与逻辑备份同构。
5. **权限**：备份账号需要 `BACKUP_ADMIN`、`PROCESS`、`RELOAD`、`LOCK TABLES`、`REPLICATION CLIENT`，8.4 还要 `performance_schema.log_status` / `keyring_component_status` / `replication_group_members` 的 `SELECT`。
6. **wal-g 的设计（学思路，不抄代码）**：它把流式备份拆成三个可配置命令——`WALG_STREAM_CREATE_COMMAND`（`xtrabackup --backup --stream=xbstream --datadir=...`）、`WALG_STREAM_RESTORE_COMMAND`（`xbstream -x -C <datadir>`）、`WALG_MYSQL_BACKUP_PREPARE_COMMAND`（`xtrabackup --prepare --target-dir=<datadir>`），恢复步骤写的是"停库 → 清 datadir → fetch+prepare → 起库 → 按需 `SET GTID_PURGED`"。dmsx 的备份脚本、解包脚本、prepare 就是这三段，但用 Go 拼且密码走 stdin。
7. **wal-g 踩过的坑**：单流压缩是单线程，1.1TB 的库上 `xtrabackup | pzstd` 40 分钟、wal-g 单流 2 小时 35 分，最后靠 `WALG_STREAM_SPLITTER_PARTITIONS` 分片并行才追平（issue #1657）。dmsx 目前也是单流 + 单 zstd writer，大库会是同一个瓶颈，已记入遗留问题。
8. **8.4 删掉了 `--no-timestamp`**：真机 `xtrabackup 8.4.0-8` 收到该参数直接报 `xtrabackup: [ERROR] unknown option '--no-timestamp'` 并退出 1；流式备份本身也不生成时间戳子目录，所以 dmsx 不传它（网上 8.0 时代的示例常带这个参数）。
9. **增量**：wal-g 明确"增量只在 `xtrabackup-push` 里支持"，因为它要理解 xtrabackup 的文件格式。dmsx 不做：增量链的 prepare 需要父备份的文件留在数据库主机上，与"不留中间文件"的约束冲突。

判断依据：备份用 `--stream=xbstream` 直连管道，恢复用"解包到新数据目录 + prepare + 临时起实例校验"，是既不落中间文件、又能真正读出数据的唯一组合；代价是恢复目标必须是主机上的数据目录，不能像逻辑备份那样恢复成另一个库名。

许可证结论：以上都**没有逐行抄**。Percona XtraBackup 与 MySQL Shell 是 GPLv2，dmsx 只以子进程方式调用二进制（与已有的 `mysqldump`、`pg_dump` 同类）。wal-g 的 LICENSE 不是标准 SPDX 头，只作为设计参考；Databasus 是 Apache-2.0，dmsx 沿用它的管道设计：`NOTICE.md` 是免责声明与项目状态说明，其中记了这套设计的来源；第三方组件的版本、许可证与使用形式清单在 `THIRD_PARTY_NOTICES.md`，两者不是同一份文件。落到 dmsx 的代码全部是这个仓库自己写的，脚本形态与参数选择依据上面这些原文。

### 3.3 pg_restore（PostgreSQL 逻辑恢复，流式依据）

| 项 | 内容 |
| --- | --- |
| 定位 | 把 custom / directory / tar 格式的 dump 加载进库；本地恢复路径的唯一引擎 |
| 来源 | <https://www.postgresql.org/docs/16/app-pgrestore.html>（另在 16.2 客户端实测，见下） |
| 在 dmsx 的落点 | `internal/engine/postgres.go` 的 `restorePostgres` |

官方文档事实：

1. **归档默认从标准输入读**：命令行不给文件名时 `pg_restore` 读 stdin——这就是"DMSX 不落中间文件"能成立的官方前提。
2. `-l` / `--list` 只打印归档目录（TOC），文件在此一处改成列表格式；**只读归档，不连数据库**。
3. `-L` / `--use-list` 只约束"从目录里挑哪些条目加载"，清单是一个**普通文本文件**（自身极小），与归档是不是文件无关。
4. `-j` / `--jobs` 要求输入是**可 seek 的常规文件**，且不能与 `--single-transaction` 同用——所以并行恢复必须先把归档落成真实文件。
5. `--exit-on-error` 才会在首个 SQL 错误处中止；默认继续并汇总错误数。

实测补充（Postgres.app 16.2 客户端 + `postgres:16-alpine` 服务端）：

1. `pg_restore -l` 的输入可以就是管道过来的归档，TOC 输出在 stdout —— 因此"读目录"这一遍也不需要落盘。
2. `pg_restore -L <清单>` 可以从 stdin 接收归档并正常加载，`-L` 指向的清单是独立小文件；两者不冲突。
3. 由此 dmsx 的取法是：**打开存储对象两次**（第一遍 `-l` 取 TOC → 过滤掉 extension / user mapping → 第二遍 `-L` 从 stdin 加载）。代价是远端存储多读一遍，换来 `DMSX_DATA` 下零字节归档落盘。
4. `-j>1` 是唯一例外：此时把归档暂存到 `DMSX_DATA/.staging/pgrestore-*`，先做 `freeSpace` 检查再拷，加载结束即删（e2e A3-7 有前后目录存在性对比）。

### 3.4 MySQL 8.4 在线 DDL（官方手册 17.12.1）

| 项 | 内容 |
| --- | --- |
| 来源 | <https://dev.mysql.com/doc/refman/8.4/en/innodb-online-ddl-operations.html> |
| 在 dmsx 的落点 | plan.md 4.0 节推论、4.1 节"快速路径"、6.2 节风险 3 |

已提取事实：

1. **`ADD COLUMN` 与 `DROP COLUMN` 在 MySQL 8.4 里 `ALGORITHM=INSTANT` 是默认**。原文："`INSTANT` is the default algorithm in MySQL 8.4."
2. `ALTER COLUMN ... SET DEFAULT` / `DROP DEFAULT` 也是 INSTANT（只改数据字典）。
3. 改列名（保持同类型）可 INSTANT；但被别的表引用的列改名只允许 INPLACE。
4. 扩展 `VARCHAR` 长度是否 INPLACE 取决于长度字节数是否变化（0–255 与 256+ 是两档）。
5. 改数据类型只支持 `ALGORITHM=COPY`（会重建表）。
6. **行版本上限**：每次 INSTANT 增/删列都会产生新 row version，记录在 `INFORMATION_SCHEMA.INNODB_TABLES.TOTAL_ROW_VERSIONS`；上限 64（MySQL 9.1 起 255），到顶后 `ADD/DROP COLUMN` 会被拒并建议 COPY/INPLACE。
7. INSTANT 的限制：`ROW_FORMAT=COMPRESSED` 的表、带 FULLTEXT 索引的表、数据字典表空间里的表、临时表都不支持；加列后列数不能超过 1022。

判断依据：这条事实把"最常见的 ALTER"从"gh-ost 跑几小时 + 切表"降到"毫秒级元数据操作"，是 4.1 节"先试 INSTANT"选型的全部依据。

---

## 4. 文件备份

### 4.1 restic

| 项 | 内容 |
| --- | --- |
| 定位 | 内容寻址、去重、加密的快照式备份；仓库可在本地或对象存储 |
| 来源 | <https://restic.readthedocs.io/en/stable/040_backup.html>（本次读的是 0.20.0 文档） |
| 在 dmsx 的落点 | plan.md 4.3 节主选型、P8 |

已提取事实：

1. 备份目录时直接读文件、分块、去重后写仓库；第二次跑同样的目录会显示 `Added to the repository: 0 B`——**增量与去重是内建的**。
2. **`--stdin-from-command -- <cmd>`**：把某条命令的 stdout 当作一份快照，并用**该命令的退出码**判断成败——"A non-zero exit code from the command causes restic to cancel the backup... No snapshot will be created in this case."
   → 这正是"上游失败不能静默"的机制；比裸 `--stdin` 安全。
3. **`--stdin` 的官方警告**：restic 无法判断 stdin 的数据是否完整，官方**不推荐**裸管道（举的例子正是 `mysqldump | restic backup --stdin` 会产出空备份还报成功）；若必须用，要求 `set -o pipefail` 并自己检查退出码。
   → 如果将来要用 restic 包数据库 dump，必须用 `--stdin-from-command`，不能用 `--stdin`。
4. 退出码语义：`0` 成功；`1` 致命错误（未创建快照）；`3` 部分源文件读不了（仍创建快照）。**必须区分 1 与 3**，否则会把"部分成功"当"成功"。
5. `--dry-run` 可预演；`--exclude*` 系列支持 `**`；`--files-from-raw` 读 NUL 分隔的路径清单（可与 `find -print0` 配合）。
6. 空间语义：官方假设仓库空间足够；中途失败时"仓库里会多出一些数据，但快照不会创建"（快照在成功时最后写入）——**不会留下半份可误用的快照**。
7. 平台细节：Windows 有 VSS 选项；不改动文件的 metadata 也会进快照。

判断依据：这四条（内建去重/增量、`--stdin-from-command` 传递退出码、退出码 1 vs 3、失败不产生半快照）构成 4.3 节选 restic 的完整理由。

### 4.1.1 restic 0.20.0 实测复核（实现依赖的行为，逐条跑过）

文档没写、但代码必须依赖的行为，用 0.20.0 darwin/arm64 官方二进制逐条跑过：

| 行为 | 实测结果 | 代码落点 |
| --- | --- | --- |
| 仓库不存在时的退出码 | `restic cat config` 退出 **10**（区别于 1 的致命错误） | `internal/filebackup` 的 `Exists` 用退出码 10 判定"仓库未初始化"，据此决定是否自动 init |
| `backup --json` 的输出形态 | 行分隔 JSON：若干 `{"message_type":"status",...}`，最后一条 `{"message_type":"summary","snapshot_id":"..."}` | `backup.go` 逐行解状态与摘要，摘要里取快照 ID |
| 部分失败的表示 | 退出 **3**，且 `summary` 里 `exit_error` 带 `code`；快照**已创建** | 记为 `partial`，不当 success 也不当 failed |
| 被 SIGINT 打断 | 退出 **130**，快照数不变（不留半份） | `StartFileBackup` 记 failed 并记退出码（e2e A3-8） |
| `forget --json` | 单个 JSON **数组**文档；`--prune` 时再追加一条 summary 文档 | `repository.go` 先解数组，再按需读 summary 拿回收字节 |
| `restore --verify` | 0.17.0 起可用，恢复后重读比对内容 | `MinVersion = 0.17.0` 的由来（低于此版本明确报错，不静默降级） |
| 仓库内 pack 文件 | 权限 `0444`、文件名即哈希；损坏后再删需先 `chmod 644` | 只读仓库语义的旁证：A3-3 的损坏注入脚本要显式提权 |
| 缓存 | `--no-cache` 可用于备份；`CACHE_DIR` 环境变量可改缓存位置 | 备份带 `--no-cache`；check/restore/diff 用 `<DMSX_DATA>/cache/restic` 并由 `TrimCache` 限 512 MiB |

判断依据：这几条是"退出码不能混用、状态要能从机器可读输出里取、缓存与临时落点要有上限"的实现依据；文档只讲了语义，具体码值与输出形态以实测为准。

### 4.2 kopia（备选）

| 项 | 内容 |
| --- | --- |
| 来源 | <https://kopia.io/docs/advanced/consistency/> |
| 在 dmsx 的落点 | plan.md 4.3 节"校验"一行、P8 的推翻条件 |

已提取事实：

1. 官方把"能恢复"当作唯一金标准："The gold standard for testing the validity of backups is to simply restore the snapshot"。
2. `kopia snapshot verify --verify-files-percent=100 --file-parallelism=10` 会真下载/解密/解压全部数据来验，且**逐个丢弃**，不需要大磁盘；`--verify-files-percent=1` 每日跑一年约有 98% 概率覆盖全部数据。
3. `snapshot verify` 只验结构与 blob 存在性，**不下载内容**——所以不能替代 `--verify-files-percent`。
4. 每日维护会自动跑 `snapshot verify`。
5. 仓库对文件系统一致性有要求（POSIX 语义、原子写、读后写一致），不满足会导致误判与数据丢失。

判断依据：这条给了"抽样真读校验"的量化口径（1% 每日 ≈ 一年 98%），可以直接搬进 dmsx 的校验策略，与用哪个工具无关。

### 4.3 rclone rcat（备选：单文件流）

| 项 | 内容 |
| --- | --- |
| 来源 | <https://rclone.org/commands/rclone_rcat/> |
| 在 dmsx 的落点 | plan.md 4.3 节"被否掉的方案"、P8 推翻条件；`internal/storage` 已有 `RCLONE` 类型 |

已提取事实：

1. "Reads from standard input and copies it to a single remote file."——单文件，不是快照。
2. `--streaming-upload-cutoff` 以下会先攒在内存再单请求上传；`--size` 可预分配并强制流式。
3. **关键限制**："the upload cannot be retried because the data is not stored"——只有后端支持 multipart 时才能重试单个分块。官方建议大流量时先本地缓存再 `rclone move`（与 dmsx 的硬约束相反）。

判断依据：这条明确排除了"用 rclone rcat 做流式备份"的可行性（不可重试 + 官方建议落本地缓存）。

---

## 5. 平台类（DMS / 备份系统）

### 5.1 Archery

来源 <https://github.com/hhyo/Archery>（README 的"功能清单"表 + "功能依赖"列表）

已提取事实：

1. 功能矩阵里 MySQL / MariaDB 行：查询、审核、执行、**备份**、数据字典、慢日志、会话管理、账号管理、参数管理、**数据归档**全部为 ✓。
2. 依赖清单点明：MySQL 审核/执行/备份依赖 **goInception / inception**；**大表 DDL** 依赖 gh-ost / pt-online-schema-change；慢日志依赖 pt-query-digest；binlog 回滚依赖 python-mysql-replication / my2sql。
3. 技术栈是 Django + Bootstrap + django-q；另有 MsSQL/Redis/PG/Oracle/Mongo/ClickHouse 等多引擎但审核/备份能力各不相同。

判断依据：这是"最接近整机"的开源 DMS 的证据，也是"它靠一堆外部二进制拼装"的证据（plan.md 3.2 节结论）。

### 5.2 Bytebase

来源 <https://github.com/bytebase/bytebase>（README 的 What is Bytebase / Key Features）

已提取事实：

1. 自我定位是"open-source database governance platform... single control plane between your users — humans and AI agents — and your databases, governing change management, access control, and compliance"。
2. Key Features 分四块：Change Management（GUI 流程、GitOps、200+ SQL lint 规则）、Access Control（RBAC、JIT 访问、动态脱敏）、Compliance（审计、策略即代码、数据分级）、AI（MCP Server、Text-to-SQL）。
3. **README 全篇没有备份、恢复、归档能力**。
4. 支持引擎很广（PostgreSQL/MySQL/SQL Server/Oracle/MongoDB/Redis/MariaDB/TiDB/Snowflake/ClickHouse/Spanner/OceanBase 等）。

判断依据：证明"变更治理类 DMS 不管备份与归档"，所以拿它替不了 dmsx 的后三个目标。

### 5.3 Databasus

来源 <https://github.com/databasus/databasus>（README 的 Features / Supported databases）；本地检出见 6.1

已提取事实：

1. 备份类型：**物理**（PostgreSQL 全量 / 增量 / WAL 流式，支持 PITR）与**逻辑**（引擎原生 dump，压缩、可并行恢复）。
2. **恢复验证（restore verification）**：不只是校验和，而是"spins up a database container, runs the restore and checks the restored size against the backup"，并输出每张表的行数报告；可挂在每次备份后或单独排期。
3. 保留策略：时间窗、数量、GFS、单份/总量体积上限。
4. 存储：本地、S3、Cloudflare R2、Google Drive、NAS、Dropbox、SFTP、**Rclone** 等。
5. 安全：AES-256-GCM 加密备份、只读备份账号、密钥加密存储、可选邮箱二次验证。
6. Supported databases 里 **MySQL 标注为 "logical only"**（PostgreSQL 才有物理）。

判断依据：两条最关键——(a) "恢复验证 = 真起一个库恢复一遍"是 dmsx 的 M5 应该抄的做法；(b) Databasus 的 MySQL 只有逻辑备份，说明 dmsx 在 MySQL 侧并不落后。

---

## 6. 本地参照物

### 6.1 Databasus 检出

- 路径：`.local/databasus`（已被 `.gitignore` 排除，不进版本库）
- 版本：`a7247ce8`（2026-11-09，`Merge pull request #884 from databasus/develop`）
- 用途：**行为参照**，不是复制源。`AGENTS.md:11` 明确要求"read Databasus under `.local/databasus` as a behavior reference, then write the dmsx code yourself. Do not copy Databasus source into these packages."
- 它自己的架构文档：`.local/databasus/docs/architecture.md`、`frontend-design.md`、`glossary.md`、`testing.md`
- 与 dmsx 的关键差异：Databasus 用 PostgreSQL 做自己的元数据；dmsx 用 SQLite（`AGENTS.md:13`，这是刻意的选择）。

### 6.2 README 致谢里的上游

`README.zh-CN.md:123-127` 列了三个：`databasus/databasus`、`wal-g/wal-g`、`gobackup/gobackup`。本机 `~/Projects/github.com/gobackup/gobackup` 有一份检出。三者在本规划里都只是"设计参照"，没有代码依赖。

### 6.3 仓库自身的硬约束

这几条是"来源"，但不是外部工具，改动相关代码前必须重读：

- `.agents/skills/whole-backup/SKILL.md`：备份路径、引擎、恢复约定
- `AGENTS.md:19-24`：不留 staging 文件、`internal/engine` 不反向依赖、密钥加密、命名规则
- `docs/architecture.md`：进程形态与"现在不做的事"

---

## 7. 没取到的来源（下次别重复撞墙）

| 想取的 | 结果 | 替代 |
| --- | --- | --- |
| 阿里云 DMS「无锁结构变更」官方文档 | 404（`help.aliyun.com/zh/dms/user-guide/perform-lock-free-schema-changes`） | plan.md 3.2 的"云厂商 DMS"一行**没有官方来源支撑**，只作常识性对照，不作为选型依据。要用请先找准确 URL。 |
| MySQL Shell `util.dumpInstance` 手册页 | 404（`dev.mysql.com/doc/mysql-shell/8.4/en/mysql-shell-utilities-dump-instance.html`） | 未采用；若将来考虑 MySQL Shell 作为 dump 引擎，先补这一页。已知它写本地目录（分片文件），与"单流不落盘"冲突，方向性上不优先。 |

---

## 8. 复核方式

工具升级或怀疑事实过期时，按下面重跑一遍。**只读，不改任何东西。**

1. **gh-ost**：`gh-ost --help | grep -E 'postpone|ok-to-drop|revert|replica-server-id|instant'`；再对照上面三个 doc 文件。特别确认 `--postpone-cut-over-flag-file` 与 `unpostpone` 是否仍在。
2. **pt-osc / pt-archiver**：`pt-online-schema-change --help | grep -E 'drop-old-table|preserve-triggers|history'`、`pt-archiver --help | grep -E 'sentinel|run-time|max-lag|sleep-coef'`。注意默认值只能从文档读（`--help` 不一定印默认值）。
3. **MySQL 版本相关**：在目标实例上查 `SELECT VERSION()`；INSTANT 的默认算法与 row version 上限随版本变化（8.4 → 64；9.1 → 255）。查 `SELECT NAME, TOTAL_ROW_VERSIONS FROM INFORMATION_SCHEMA.INNODB_TABLES` 确认余量。
4. **restic**：`restic version`；`restic backup --help | grep -E 'stdin-from-command|stdin-filename'`；退出码见文档 "Exit status codes"。4.1.1 表里那几条要重跑才能确认：`restic cat config` 对空路径的退出码（10）、`backup --json` 的行形态、`forget --json` 的数组形态。
5. **pg_restore**：`pg_restore --version`（并行恢复要求服务端版本 ≥ 客户端 dump 版本）；`pg_restore --help | grep -E 'use-list|jobs|exit-on-error'`；能否"归档走 stdin"只在 3.3 那三条实测里成立，升级后要重跑 e2e `TestPostgresLogicalRestoreStreams`。
6. **mydumper**：`LICENSE` 头部是否仍是 GPL-3.0（许可证变了要重看第 3.1 节）；`grep -n 'consistent snapshot' README.md` 确认一致性算法未变；`grep -E '^--skip-definer|^-t, --threads|^-s, --statement-size' docs/html/mydumper_usage.html` 确认这几个 flag 仍在。
7. **平台类**：直接看上游 README 的功能表/Key Features 是否变化。这类项目的功能面半年就会变，引用时**带上取用日期**。
8. 每次复核完，回来更新本文的"取用日期"和各条事实；不要只在会话里说一句"仍然有效"。
