# dmsx 生产化缺口清单

版本 v1 · 2026-12-15 · 只读盘点，未改任何产品代码

基线：

| 位置 | 提交 | 说明 |
| --- | --- | --- |
| 主目录 `main` | `b02cc0e` | M1 多库作用域、M2 任务锁与 gh-ost 闸门、M3 归档三段式 已合入 |
| `.worktrees/feat-auto-20261214-8a9eb9d8` | `1385d04` | M4 文件流式备份 + restic 内嵌 + PG 逻辑恢复流式化（**未合入**） |
| `.worktrees/feat-auto-20261214-83c841ae` | `4389074` | MySQL 物理备份（xtrabackup，**未合入**） |
| `.worktrees/feat-auto-20261214-0c9657ef` | `0df6001` | MySQL/MariaDB 逻辑备份自研（**未合入**） |

盘点方法：逐文件读 `internal/*`、`cmd/dmsx`、`web/src`、`e2e/`、`docs/`，再跑测试取证。
凡是"三棵工作树实现的能力"，本文按"合入后"计入；标签里写明 `WT-M4` / `WT-PHYS` / `WT-LOGICAL`。

已跑的核查命令与结果：

```
TMPDIR=$PWD/.local/tmp go test ./...            # 主目录：所有包 ok（4 个包无测试文件）
（同命令在三个工作树各跑一次）                    # 三棵工作树：无失败输出
grep -rn "func Test" internal --include=*_test.go | wc -l   # 157 个单元测试
grep -rn "func Test" e2e --include=*.go | wc -l             # 22 个 e2e 用例
```

---

## 0. 结论

- **可以做生产的核心链路已经存在**：流式备份管道、多库作用域、按库任务锁、切表闸门与回滚、归档三段式与断点续做、restic 文件快照（待合入）、MySQL 物理（待合入）、MySQL/MariaDB 自研逻辑（待合入）。
- **不能直接上生产的原因不在"功能少"，在四类"看不见的失败"**：备份成功但恢复不了没人知道（无演练）；卡住的任务没有超时也没有告警；误点一下就把存储里的备份删了；密钥与传输的边界没关死。
- 本文按三档给出 37 条缺口，其中阻塞生产 8 条、影响成熟度 20 条、可延后 9 条。每条都给了代码/文档位置与可执行的验收判据。

---

## 1. 阻塞生产（8 条）

这 8 条的共同点：会造成数据丢失、恢复失败、或凭据泄露，而且不能靠"配置对了"绕过。

| # | 缺口 | 影响 | 证据位置 | 建议做法 | 验收判据 |
| --- | --- | --- | --- | --- | --- |
| A1 | 破坏性删除没有二次确认 | 连接页点一次"删除"会级联删掉该连接的**全部**备份对象、归档对象、WAL 段；运行记录点一次删除就删掉存储里的对象。误点即丢唯一副本 | `web/src/pages/DatabasesPage.tsx:510`；`web/src/pages/BackupsPage.tsx:568`；`internal/app/app.go:271`（`DeleteDatabase` 级联 `deleteObjects`）；`internal/app/jobs.go:506`（`DeleteRun`→`deleteObjects`） | 统一确认组件：列出"将删除 N 个对象 / X 字节 / M 条运行记录"；删连接要求手输连接名 | 点删除但未确认时，后端收到的 DELETE 请求数为 0（e2e 断言）；输入正确连接名后，该前缀下对象数变为 0，且审计里有一条 `database.delete` 带对象数 |
| A2 | 恢复是就地覆盖：无预览、无目标快照、无确认 | dump 里带 `DROP TABLE`，恢复到错的目标库会直接换掉同名表且无法回退；当前只校验"目标库名 ≠ 源库名" | `internal/app/jobs.go:966-1010`（`StartRestore` 只校验字段与 source≠target）；`internal/engine/mysql.go:83-96`（脚本直接灌入）；`web/src/pages/BackupsPage.tsx:609-637`（提交即恢复，无 confirm） | 恢复前 dry-run：解析 dump 的 TOC 列出将创建/覆盖的对象；目标库名要求手输；可选"恢复前导出目标库表清单+行数"作对照 | dry-run 返回对象清单且目标库 `CHECKSUM TABLE` 不变；确认名不匹配时返回 400 且后端无 SQL 发出；恢复后报告里同时出现"源表/行数"与"目标表/行数" |
| A3 | "备份成功"不等于"能恢复"：没有演练，恢复后只数表数量 | 截断/损坏的备份会被当成好的；RTO/RPO 无法证明。`verify` 对 MySQL 只查 `information_schema.tables` 计数，对 Mongo 只回一句字符串 | `internal/app/verify.go:9-25`；`docs/plan.md:435-439`（M5 未开工）；全仓无 drill 实现（`grep -ri drill internal/` 无产品代码） | M5：drill 任务 = 恢复到临时库/临时实例 → 逐表比行数 + 主键校验和 → 结果落 Run 记录 + 通知；支持"每次成功后自动演练"；损坏样本必须报失败 | 把一份成功备份的对象截断 10% 后跑 drill，结论必须是"不可恢复"并给出原因；正常备份 drill 报告逐表 rows 与 checksum 一致；报告可在 `/api/backups/runs` 里查到 |
| A4 | 任务没有超时，也没有"停滞"检测 | 一个挂死的 `mysqldump` 会永久占住"实例+库"车道：该库后续备份、归档、DDL 全部排队，且没有任何告警 | `internal/app/jobs.go:144-210`（`executeBackup` 无 deadline，只依赖 cancel）；`internal/app/locks.go:239-283`（`acquireKey` 无等待上限） | 三层：run 级最大时长；"N 秒无字节增长"停滞判定；车道等待上限。超时→取消+删半成品+通知，原因写进 run | 用 `sleep` 假客户端充当 dump，配 `stallTimeout=60s`：任务在 90s 内变 `failed` 且 error 含 `no progress`；车道释放后下一个任务在 5s 内开始 |
| A5 | 停机与被杀时的收尾不完整 | SIGTERM 只 cancel 不等待，`repo.Close()` 后仍可能有 goroutine 写库；SIGKILL 后 gh-ost / pg_receivewal / restic / xtrabackup 子进程继续跑，已上传分块与未完成 multipart 永远留在存储里 | `cmd/dmsx/main.go:57-80`；`internal/app/app.go:79-82`（Close 仅 cancel + 关库，无 WaitGroup）；`internal/app/app.go:84-160`（`recoverInterrupted` 只改状态不删对象）；`internal/storage/chunk.go:112-160`（abort 仅在本进程错误路径） | 启动时扫"failed 且 Objects 为空但前缀存在"的运行并删对象；记录子进程 pgid，重启时清理；停机等待在跑任务 N 秒再退出 | kill -9 一次多块上传后重启：该前缀对象数为 0；kill -9 一个进行中的 DDL 后重启：`ps` 里没有残留 gh-ost；SIGTERM 时日志出现 `waited for N jobs` |
| A6 | MongoDB 口令进 argv | `--uri=mongodb://user:pass@host/db` 进命令行，本机任何用户 `ps` 可读口令 | `internal/engine/mongo.go:60-64`（`uriArg`），被 `mongo.go:15,28,75` 使用 | 改用 0600 配置文件或环境变量传凭据（MySQL/PG 已是 0600 文件方式，见 `engine/mysql.go:99-127`） | 备份/恢复运行时 `ps -o args` 不含口令子串；任务照常成功 |
| A7 | 数据库传输加密不验证证书；控制台只有明文 HTTP | MySQL `--ssl-mode=REQUIRED`、MariaDB `--skip-ssl-verify-server-cert`、PG `PGSSLMODE=require` 都只加密不验签 → MITM 可截获口令与数据；控制台无 TLS，cookie 无 `Secure` | `internal/engine/mysql.go:70-78`；`internal/engine/postgres.go:21-25,154-158`；`cmd/dmsx/main.go:67-73`（`ListenAndServe`）；`internal/server/auth.go:147`（`SetCookie(..., false, true)`） | 加 CA/证书配置项与 `verify-full` 档（默认 SSL 打开即验签）；控制台支持 `DMSX_TLS_CERT`/`DMSX_TLS_KEY`，TLS 下 cookie 置 `Secure`；文档写明反代时必须设 `X-Forwarded-For` 白名单 | 对自签/错误 CA 的实例，SSL=verify 时备份失败并给出证书错误文本；TLS 模式下 cookie 头含 `Secure`，`curl -I` 有 HSTS |
| A8 | 备份默认不加密 + 主密钥无备份/轮换 | 对象存储里是压缩后的 SQL 明文；`master.key` 丢失等于所有加密备份永久不可解；无轮换，一次泄露永久有效；无 escrow 提示 | `internal/app/model.go:180`（`Encrypted` 默认 false）；`web/src/pages/BackupsPage.tsx:327`（复选框默认未勾）；`internal/app/app.go:49-66` + `internal/secret/secret.go:18-40`（单文件主密钥，与 dmsx.db 同目录）；全仓无 rotate 实现 | 新计划默认加密；`dmsx key export` / `dmsx key rotate`（重封元数据字段 + 新文件头，旧备份仍可读）；README 与首次引导写明"master.key 与 dmsx.db 必须一起备份" | 新建计划不改任何选项时 `run.encrypted=true`；rotate 后旧备份可恢复、新备份用新密钥；删掉 master.key 后恢复给出明确的 `master key missing` 而不是解密乱码 |

---

## 2. 影响成熟度（20 条）

不直接毁数据，但决定"能不能放心交给值班的人"。

| # | 缺口 | 影响 | 证据位置 | 建议做法 | 验收判据 |
| --- | --- | --- | --- | --- | --- |
| B1 | 无指标、无访问日志、日志非结构化 | 出事时无法回答"昨晚跑了几次/失败几次/谁在什么时候点了什么"；401/5xx 完全不可见 | `internal/server/server.go:24-25`（`gin.New`+`Recovery`，无 Logger）；`internal/app/audit.go:19`、`internal/app/notifiers.go:227`（stdlib `log.Printf`）；`internal/server/server.go:30-32`（唯一健康端点） | `/metrics`（Prometheus 文本）：run 计数/时长/字节、车道长度与等待数、通知失败数、存储错误数；gin 访问日志；`slog` JSON + run id | `curl /metrics` 至少出现 8 个 `dmsx_*` 指标；一次未登录请求在访问日志里留下 `status=401` 一行；run 日志行含 `run_id` |
| B2 | 通知覆盖不全，发送失败不可见 | 文件快照成功/失败不发通知（WT-M4 明确未接）；通知渠道自己坏了只写一行日志，界面看不出来 | `internal/notify/notify.go:22-31`（事件表无文件类）；`.worktrees/feat-auto-20261214-8a9eb9d8/internal/app/files.go`（无 `notify.` 调用）；`internal/app/notifiers.go:220-240` | 新增 `FILE_SNAPSHOT_SUCCESS/FAILED`、`NOTIFY_FAILED`；渠道健康（最近成功/失败时间 + 错误）显示在通道列表 | 文件快照完成后指定渠道收到消息；把 webhook 指向 `127.0.0.1:1` 后，UI 该通道显示 lastError，`dmsx_notify_failures_total` +1 |
| B3 | 没有"多久没成功备份"的兜底告警 | 计划被误停、存储失效、调度器自身不跑，全都没有信号——只有数据库可用性探测 | `internal/app/health.go:17-52`（只探数据库 ping） | 每个计划一个 staleness 阈值（默认 2×周期），超时发 `BACKUP_STALE`；dmsx 自身存活交给外部探 `/api/health`（已有 `dmsx healthcheck`） | 计划周期设 1h、成功一次后把存储改坏：2h 内收到 stale 通知，UI 该计划标红；`dmsx healthcheck` 在进程停掉后 exit 1 |
| B4 | WAL 队列无上限，WAL 段无保留 | 存储不可用时 `pg_receivewal` 一直写 DMSX_DATA 直到磁盘满，把元数据库一起写坏；上传成功的段永不清理，成本无界 | `internal/app/wal.go:82-140`（上传循环无容量判定）；`internal/app/wal.go:98-135`（只上传不删远端）；WAL 段仅随删连接删除（`internal/app/app.go:331-341`） | 队列上限（默认 2 GiB 或 N 段），超限停收 + 通知；WAL 保留策略（按天/按最近 N 次基础备份） | 存储改为不可写：队列达到上限后 streamer 停下，run/通知出现 `wal queue full`；保留策略生效后旧段对象数下降 |
| B5 | "只暂存"的归档计划会重复归档同一批行 | 冷查出现重复行；每轮多一份对象，存储与核对成本翻倍 | `docs/plan.md:426`（M3 已知后果）；`README.zh-CN.md` 归档段"只暂存的计划要注意" | 计划上区分"只导出"与"归档"；同一计划上一轮仍 `staged` 未处理时不再开新轮 | 只暂存计划连跑两轮：第二轮 `rowsArchived=0`、无新对象；冷查同一 `id` 只有 1 行 |
| B6 | 运行历史无上限，调度每 20 秒全量读 | COUNT/GFS 保留只淘汰成功运行，失败/取消记录永久堆积；`schedulePass` 每轮 `ListRuns` 全表 → 历史一大就慢，SQLite 单连接会拖住所有写入 | `internal/app/jobs.go:444-449`（非 success 不参与淘汰）；`internal/app/jobs.go:1130-1135`（每轮 `ListRuns`）；`internal/app/retention` 只作用于备份对象 | run 记录独立保留期（默认 90 天或最多 N 条）；调度只查"每个计划最近一轮 + 未完成" | 造 10 万条历史 run 后，一次 `schedulePass` < 100ms（基准测试断言）；repo 文件大小与记录数受配置约束 |
| B7 | 排队原因不可见：`/api/locks` 没有页面 | 任务看起来"卡住"，值班的人只能猜；明明 M2 记了 `waitedFor` 却没地方看 | `internal/server/server.go:424-427`（API）；`web/src` 无 `api/locks` 调用（`grep` 命中 0） | 概览页显示车道：持有者、等待者、是否处于切表闸门（复用 `LockSnapshot`） | 同时触发备份+DDL 时页面显示等待者与 `gate=true`；任务结束后车道清空 |
| B8 | 文件备份只有接口没有页面（15 个端点） | 产品面缺一块：operator 必须用 curl 才能建计划、跑快照、恢复、check | `.worktrees/feat-auto-20261214-8a9eb9d8/internal/server/server.go:393-500`（`/api/files/*`）；`docs/m4-file-backup.md` "Limits"；`web/src/pages` 无 FilesPage | Files 页：计划 CRUD、立即运行、快照列表、check（含 `--read-data-subset`）、forget/prune、恢复到目录、diff | 不用 curl 走完"建计划→跑→看快照→恢复到新目录→check 通过"；页面用到的端点集合 = API 已实现集合 |
| B9 | 调度时间按 UTC 存，界面不标注 | UTC+8 的 operator 填 02:00 实际在本地 10:00 跑；备份窗口对不上业务低谷 | `internal/schedule/schedule.go:26`（"Schedule is stored in UTC"）、`:167`（按 UTC 构造）；`web/src/pages/BackupsPage.tsx` 日程表单无 UTC 提示；`web/src/i18n/locales/zh.ts` 仅归档年份处提 UTC | 表单显示 UTC 与本地换算，或按浏览器时区换算后存储并回显 | UTC+8 浏览器填 02:00：API 存 02:00，页面同时显示"本地 10:00"；改时区后回显一致 |
| B10 | 仓库里没有 Dockerfile、没有 systemd unit，README 却给了容器启动方式 | 部署不可复现；"镜像里带好常用数据库客户端"这句话在仓库里没有对应构建 | 仓库根无 `Dockerfile`/`*.service`（只有 `e2e/docker-compose.yml`）；`README.zh-CN.md:74-90`（`ghcr.io/wwek/dmsx:latest`、`docker run`） | 提交多阶段 Dockerfile（装 mysql-client/pg/mongo 工具、内嵌 gh-ost 与 restic）、systemd unit 示例、compose 示例；CI 产出镜像与 SHA256 | `docker build` 在本仓一次成功；`docker run` 后 `/api/health` 为 ok、`/api/files/tool` 为 available；`systemctl start dmsx` 后 `dmsx healthcheck` exit 0 |
| B11 | 元数据没有备份/导出能力，升级没有迁移版本 | 丢 `DMSX_DATA` 等于丢所有连接、计划与密钥（加密备份随之不可解）；升级只能靠"JSON 读兼容"，没有回滚点 | `internal/repo/repo.go:20-36`（只有 `records` 表，无 `schema_version`）；`cmd/dmsx/main.go:14-20`（只有 serve/reset-password/healthcheck） | `dmsx export`/`dmsx import`（db+key 打包，可选口令加密）；升级前自动写 `<DATA>/backup/dmsx-<ver>.db`；`records` 加 `meta/schemaVersion` | export→删数据目录→import 后连接/计划/运行数量一致且已存口令可解出；旧数据目录用新版本启动时日志出现 `schema 1 → 2` |
| B12 | 没有单实例互斥 | 同一 `DMSX_DATA` 起两个进程会双跑调度（每 20s 各扫一遍）、SQLite 互相等锁 | `internal/app/app.go:44-75`（`Open` 无 flock/pid 文件）；`internal/app/jobs.go:1120-1130`（启动即跑调度） | 数据目录加 flock + pid，第二实例拒绝启动并提示路径 | 同一数据目录起第二个进程：退出码 ≠ 0，提示"数据目录已被 pid N 使用" |
| B13 | 物理备份的恢复链路不端到端 | PG 物理备份**只能下载 tar**，PITR 只有一段文字指南；MySQL 物理要求库主机装 xtrabackup 且有 SSH；MariaDB 物理直接拒绝 | `internal/engine/engine.go:71-84` + `internal/app/jobs.go:1079-1088`（`pg-base` 不能管道恢复）；`.worktrees/...-83c841ae/internal/engine/engine.go:98`（MariaDB 物理拒绝）；`.worktrees/...-83c841ae/internal/engine/mysql_physical.go:206-260`（探测库主机 xtrabackup） | PG：`pg_basebackup`+增量+WAL 还原到指定目录并起实例校验（对齐 MySQL 副本思路）；MariaDB：mariabackup 分支，或在计划保存时就明确"不支持"；文档写清前置条件 | 一条命令把 PG 物理链恢复到新目录，`pg_controldata` 时间线与目标一致且能 `SELECT`；MariaDB 物理计划在保存阶段即被拒并给出原因 |
| B14 | MongoDB 无 e2e，恢复校验只有一句话 | "备份成功"无从证明；恢复后不比对集合与文档数 | `internal/app/verify.go:22-23`（`mongo restore completed`）；`e2e/` 无 mongo 用例；`e2e/docker-compose.yml:1-20`（只有 mysql） | 加 mongo 容器 e2e：dump→restore→按集合 count+文档校验和；verify 用 mongosh 统计集合/文档数 | e2e 断言恢复库每个集合文档数与源一致；verify 报告含 `collections=N documents=M` |
| B15 | 冷查没有内存/临时目录约束 | DuckDB 默认配置：大归档上的排序/聚合可能把临时文件写到系统临时目录，也可能吃光内存 | `internal/coldquery/query.go:52-54`（`duckdb.NewConnector("", nil)`，无 config） | 设 `memory_limit` 与 `temp_directory=DMSX_DATA/.staging` | 对超大归档跑带聚合的查询，`lsof` 显示临时文件在 `.staging`，不在系统临时目录 |
| B16 | 数据出口不入审计 | 谁下载了哪份备份、谁冷查了什么，事后查不到 | `internal/app/jobs.go:541-543`（`OpenRunDatabase` 无 `Audit`）；审计动作清单无 download/cold-query | 下载与冷查记审计：对象键、字节数、行数、来源 IP | 下载一次后 `/api/audit` 出现 `backup.download` 且 detail 含对象键；冷查后出现 `coldquery.run` 带行数 |
| B17 | 登录无速率限制；`/api/setup` 在未初始化时对任何来源开放 | 口令可被在线爆破；实例先暴露后初始化会被别人设口令 | `internal/server/auth.go:89-99`（`publicPath` 放行 setup）、`:126-150`（`POST /api/session` 无失败计数）；`internal/app/auth.go:35-56`（setup 只判"已配置"） | 失败计数 + 指数退避（进程内即可）；setup 仅本机来源或首次启动 N 分钟内可调 | 连续 10 次错误口令后第 11 次返回 429 或延迟 ≥1s；非本机来源 setup 返回 403 |
| B18 | WebSocket 关闭了 Origin 校验 | 与 cookie 会话叠加时是 CSWSH 面；反代若放宽 SameSite 即可被利用 | `internal/server/server.go:429`（`OriginPatterns: []string{"*"}`） | 同源校验或显式白名单 | 从跨源页面发起 ws 握手不再返回 101 |
| B19 | 恢复目标不支持 SSH 隧道 | 备份能走 SSH 到内网库，恢复却不能——只能把库暴露出来 | `internal/app/model.go:298-312`（`RestoreTarget` 无 SSH）；`internal/app/net.go:12`（`dialSSH` 只用于 source） | `RestoreTarget` 复用连接的 SSH 规格（按需选择） | 目标仅 SSH 可达时恢复成功，且口令不入库 |
| B20 | 大规模与 RTO 没有实测数据 | 无法回答"1 TiB 库要多久""恢复要多久"；容量规划全靠猜 | e2e 最大 12 万行 DDL、1 亿行 gated 用例（`e2e/ddl_gate_test.go:398-400`）、50 GiB 稀疏文件（`docs/m4-file-backup.md`）；无 mysqldump 吞吐/PG 恢复耗时记录 | 基准表：1/10/100 GiB 三档 × 本机/远端 S3，记 MB/s 与恢复秒数，命令与结果进 docs | docs 中出现三档规模的实测 MB/s 与恢复耗时，且给出的命令可在测试机复现 |

---

## 3. 可延后（9 条）

| # | 缺口 | 说明 | 证据位置 |
| --- | --- | --- | --- |
| C1 | 多用户 / RBAC / 工作区 | 架构明确"单 operator"取向；但注意：任何拿到口令的人都有删除权（A1 修好后风险下降） | `docs/architecture.md:91`；`docs/plan.md:2.7` |
| C2 | 不导出账号与授权、系统库、服务器参数 | 已在文档写明；属于设计边界，恢复后需自行处理账号 | `.worktrees/...-0c9657ef/docs/mysql-logical.md` §4 "不做的事" |
| C3 | MySQL 逻辑全量、无增量/去重 | 文件备份已有 restic 增量；DB 侧全量是刻意取舍 | `docs/plan.md` 4.3；M4 文档 |
| C4 | 多库运行不是跨库一致快照 | 已文档化（每库一份快照 + 位点）；自研逻辑模式已提供共享读视图 | `README.zh-CN.md` 备份段；`docs/mysql-logical.md` §2 |
| C5 | 无 LICENSE 文件 | `NOTICE.md` 说明是自评状态；分发前需定许可证 | `NOTICE.md:3`；仓库根无 LICENSE |
| C6 | 无 tracing / APM | 指标 + 结构化日志足够定位当前规模的问题 | — |
| C7 | 页面无深色模式、可访问性未审 | 不影响功能 | `web/src/styles.css` |
| C8 | 归档回灌单流串行 | 幂等、可 dry-run 已具备，慢但安全 | `internal/app/archive.go:623` 起 |
| C9 | 恢复单连接（MySQL 无并行） | 自研逻辑恢复 INSERT 批量已够大；并行是优化项 | `docs/mysql-logical.md` §7 "并行恢复" |

---

## 4. 最该先做的 5 项

排序依据：先让"失败可见、误操作不可逆"这两件事消失，再补能力。

1. **A3 恢复演练做成产品功能（M5）** —— 没有它，其余所有备份能力都无法被证明；现在 `verify` 只数表，损坏的备份会被当成好的。收益：把"备份成功"变成"恢复已验证"，并天然产出 RTO 数据（B20）。
2. **A1 + A2 误操作保护** —— 一次误点就删掉唯一副本、或把 dump DROP 进错的目标库，这是最廉价、最高收益的修复：确认组件 + 删除影响预览 + 恢复 dry-run + 手输目标库名。
3. **A4 + A5 静默失败闭环** —— run 超时、停滞判定、半成品对象与残留子进程清理、停机等待。理由：生产里最危险的不是报错，是"安静地没跑"和"卡住不动"。
4. **A8 + A7 + A6 密钥与传输** —— 默认加密、`master.key` 导出/轮换、数据库 TLS 验签、Mongo 口令离开 argv。都是小改动，直接堵住凭据泄露与"密钥丢了备份全废"。
5. **B13 物理恢复端到端（PG 优先）** —— 物理备份目前是"只能下载"的半成品；先做 PG 的 base+WAL 自动还原到目标目录并起实例校验，MariaDB 物理则在保存阶段明确拒绝。

A3 与 B1/B2/B3（指标与告警）可以并行：drill 的结论要靠通知与指标送到人手上。

---

## 5. 核查后确认已具备（避免重复建设）

| 能力 | 证据 |
| --- | --- |
| **一个连接 = 一个实例 + 多库勾选**；系统库在 API 层硬拒绝（不只灰显） | `internal/app/app.go:189-215`（`validateConnection`）、`:373-390`（`DiscoverDatabases`）；`internal/engine/discover.go`；e2e `e2e/multidb_test.go:23` |
| 多库运行 = 每库一个对象 + `manifest.json`（含键、字节、SHA-256、前后位点/GTID/LSN） | `internal/app/jobs.go:288-360`；`internal/app/scope_test.go:236` |
| 备份全程流式：dump→zstd→可选 AES-GCM→存储，`io.Pipe` 背压、失败即删对象、按字节 5s 回报 | `internal/backup/pipeline.go:44-176`；`internal/storage/chunk.go:16-160`（16 MiB/块、1000 块滚动、manifest 最后写） |
| 体积上限与三种保留策略（时间/份数/GFS），按"运行"整体删对象与 manifest | `internal/app/model.go:196-199`；`internal/app/jobs.go:433-485`；`internal/retention/retention.go` |
| **按"实例+库"的任务锁**：备份/归档/DDL 互斥、排队记录 `waitedFor`、DDL 可抢占备份、切表闸门期间拒绝新备份 | `internal/app/locks.go:1-330`；`internal/app/jobs.go:113-118`；e2e `e2e/ddl_gate_test.go:480` |
| **DDL 切表闸门**：默认停在 `awaiting_cutover`、超时（默认 30 分钟）失败并保留影子表、放行前比行数+主键校验和、回滚走原子 RENAME 且切后被写过则拒绝 | `internal/app/ddl.go:29-31,140-185,440-530,620-680`；e2e `e2e/ddl_gate_test.go:149,254,299` |
| **DDL 安全参数**：不用 `--initially-drop-old-table`、不用 `--revert`、有 `--replica-server-id`、pt-osc 加 `--no-drop-old-table`、残留 `_gho/_del/_ghc` 拒绝启动、INSTANT/INPLACE 快路径 | `internal/onlineddl/ddl.go:307-345`；`internal/app/ddl.go:290-320`；e2e `e2e/ddl_gate_test.go:348,398`（1 亿行 gated） |
| **归档三段式**：stage 不删行 → manifest（批号/主键区间/行数/MD5）→ purge 按主键删（拒绝无清单、无 MD5）；`kill -9` 后从检查点续做；回灌默认 dry-run、`INSERT IGNORE` 幂等 | `internal/app/archive.go:36-230,439-520`；e2e `e2e/archive_stage_test.go:224,351,443,517,635,668` |
| 归档低影响旋钮：`retries`、`sentinel`、`runTimeSeconds`、`maxThreadsRunning`、`maxLagSeconds`、`sleepCoef` | `internal/app/archive.go`；`README.zh-CN.md` 归档段；e2e `TestArchiveThrottlesAndStopsOnSentinel` |
| 冷查谓词是解析后重建（函数/子查询/占位符一律拒绝），默认 `LIMIT 100` | `internal/sqlident/predicate.go:12-48`；`internal/coldquery/query.go:34-70` |
| 恢复：MySQL/MariaDB/PG custom/Mongo 管道恢复；目标 ≠ 源库；多库按库选；**目标口令不落库**；PG 恢复去 owner/权限映射 | `internal/app/jobs.go:966-1077`；`internal/app/model.go:298-327`；`internal/app/verify.go` |
| **文件流式备份（WT-M4）**：restic 随包分发并校验、`--json` 进度、`check`+`--read-data-subset`、forget/prune、恢复、SIGTERM 取消、口令只走 0600 文件、临时文件统一在 `DMSX_DATA/.staging` | `.worktrees/...-8a9eb9d8`：`internal/filebackup/`、`internal/app/files.go`、`internal/scratch`；`docs/m4-file-backup.md`（A3-1…A3-8 实测行） |
| **PG 逻辑恢复改为流式**（WT-M4）：不带 `-j` 直接读 stdin；带 `-j` 才落 `.staging` 并结束即删 | `.worktrees/...-8a9eb9d8/internal/engine/postgres.go`（`restorePostgres`）；`docs/m4-file-backup.md` A3-7 |
| **MySQL 物理备份（WT-PHYS）**：xtrabackup 经 SSH 在库主机上流式导出、恢复到远端空目录并 `--prepare`、起副本实例校验、版本/可用性前置探测与"不可用原因" | `.worktrees/...-83c841ae/internal/engine/mysql_physical.go:100-260,290-423`；`internal/app/mysql_physical.go`；e2e `e2e/mysql_physical_test.go` |
| **MySQL/MariaDB 逻辑自研（WT-LOGICAL）**：跨库共享读视图（FTWRL+每连接快照+位点/GTID）、类型矩阵、DEFINER 去除、恢复重试与 1062 视为已写、行摘要校验、MariaDB 11.4 实测 | `.worktrees/...-0c9657ef/internal/engine/mysql*.go`；`docs/mysql-logical.md` §3-§7 |
| 审计：40+ 种动作（含 lane/gate/instant/rollback/backup_user/session.*），不含密钥 | `internal/app/audit.go`；`grep "a.Audit(" internal/app` |
| 健康探测 + 7 种通知渠道（Email/Telegram/Slack/Discord/Teams/Mattermost/webhook） | `internal/app/health.go`；`internal/notify/notify.go:22-31`；`internal/app/notifiers.go` |
| 打包：gh-ost 官方包按 `SHA256SUMS` 校验后内嵌，`dist/gh-ost` 另存；前端在打包时构建 | `scripts/package.sh:1-66`；`.github/workflows/ci.yml` |
| 测试基线：157 单元测试全绿；22 个 e2e 用例（MySQL 8.4 真库：备份恢复往返、归档三段式与 kill -9 续做、S3/七牛、DDL 真换表与超时、多库） | 见本文开头命令；`e2e/*.go` |

---

## 6. 与"生产可用"之间的最短路径

```
现在 ──A3 演练───────► 能证明备份可用
     ├─A1+A2 误操作───► 不会一次点击/一次填错毁掉数据
     ├─A4+A5 静默失败─► 卡住与残留有人管
     ├─A6~A8 密钥传输─► 凭据与备份不外泄、密钥有退路
     ├─B13 物理恢复───► 物理备份不是半成品
     └─B1~B3 可观测───► 上面四件事的结论能送到人手上
```

其余（B4~B12、B14~B20）在具备上述六块之后按运营收益排序推进；C 档不影响"能否上生产"。

---

## 7. 证据索引（行号以本文基线提交为准）

- 认证与会话：`internal/server/auth.go:70-197`、`internal/app/auth.go:1-140`、`cmd/dmsx/main.go:36-80`
- 密钥与加密：`internal/secret/secret.go:18-72`、`internal/streamcrypt/stream.go:1-60`、`internal/app/app.go:44-75`
- 备份管道：`internal/backup/pipeline.go`、`internal/storage/chunk.go`、`internal/app/jobs.go:144-360`
- 归档：`internal/app/archive.go`、`internal/archive/*.go`、`internal/app/model.go:329-500`
- DDL：`internal/app/ddl.go`、`internal/onlineddl/ddl.go`、`internal/onlineddl/control.go`、`internal/onlineddl/instant.go`
- 锁：`internal/app/locks.go`
- 恢复与校验：`internal/app/jobs.go:966-1077`、`internal/app/verify.go`、`internal/engine/{mysql,postgres,mongo}.go`
- 通知与健康：`internal/notify/*.go`、`internal/app/notifiers.go`、`internal/app/health.go`
- 元数据：`internal/repo/repo.go`
- 前端：`web/src/pages/*.tsx`、`web/src/layouts/*.tsx`、`web/src/api/*.ts`
- e2e：`e2e/*.go`、`e2e/docker-compose.yml`
- 文档：`docs/plan.md`、`docs/architecture.md`、`docs/reference-external-tools.md`、`README.zh-CN.md`、`.worktrees/...-8a9eb9d8/docs/m4-file-backup.md`、`.worktrees/...-0c9657ef/docs/mysql-logical.md`
