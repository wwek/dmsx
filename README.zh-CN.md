# dmsx

[English](README.md)

给数据库做整库备份、把历史数据归档、以及给大表改结构。这些都在同一个页面里完成。

**状态：自评**

当前处于作者自评。功能由作者自行核对，尚未经过独立审计，也尚未作为已验收版本对外发布。

代码仓库：https://github.com/wwek/dmsx

## 免责声明

dmsx 会导出、删除和替换你指定数据库里的数据。归档默认只把行写进存储；只有你在确认清单之后执行「清除」，才会按清单从主库删掉那些行。大表 DDL 会把正在使用的表换掉。存储配错、备份中断，或恢复之前没有自己验证过，数据都可能找不回来。

使用即表示数据丢失、损坏和无法恢复的后果由操作者自行承担。作者和贡献者不作任何保证，也不接受「用了 dmsx，数据没了」这类追责。先在副本上验证备份和恢复，再对生产库做删除或切表。

## 功能特性

### 整库备份

把整个库备份到你自己的存储，可以定时执行，也可以按保留规则清理更早的备份。需要时再恢复回去。

一个连接就是一个实例：在连接页点「列出库」读这个账号能访问的库，勾选要备份的库，一个连接就能覆盖多库，不用一库建一个连接。系统库（`information_schema`、`performance_schema`、`mysql`、`sys`，PostgreSQL 的 `template0` / `template1` / `postgres`，MongoDB 的 `admin` / `local` / `config`）只作为「不可选」折叠显示，不会出现在可勾选列表里，接口也会拒绝把系统库写进连接或计划。

一次多库运行产出**每库一个对象 + 一个 `manifest.json`**：每个对象可以单独下载、单独恢复到另一个库名；`manifest.json` 记下每个库的对象键、字节数、SHA-256，以及这次导出的 binlog 位点（或 GTID；PostgreSQL 记 WAL LSN）。

MySQL / MariaDB 计划把**勾选的每个库读在同一个读视图里**：先用 `FLUSH TABLES WITH READ LOCK` 挡住写入，各 worker 连接在这个窗口里各自开一致快照，锁还没放时读 binlog 位点与 GTID 集合，然后解锁。`manifest.json` 记下锁、位点与 GTID，并用一句话写明口径。没有 `RELOAD` 权限的账号拿不到锁：导出照做，视图依次打开，manifest 里的 `consistent` 为 false。MyISAM 这类非事务表不在读视图里，会逐表列名。

MySQL / MariaDB 的导出**由 dmsx 自己写**，走 MySQL 协议：跑 dmsx 的机器不需要 `mysqldump`，也不需要 `mysql` 客户端；恢复就是 dmsx 执行自己写出来的脚本。`mysqldump` / `mariadb-dump` 保留为按计划的备用方式（`dumpTool: client`）。每张表在流里带行数与行摘要，打开 `verify` 的恢复会把行读回来比对，对不上就让恢复失败。详见 [docs/mysql-logical.md](docs/mysql-logical.md)。

MySQL 还有第二种方式。**物理备份**在数据库所在主机上跑 Percona XtraBackup，把它 `--stream=xbstream` 的输出直接存下来：大实例按页拷贝，不用当 SQL 再读一遍。这个对象是 `mysql-xbstream`，走同一条管道压缩、可选加密。运行记录写 `method: physical`，codec 说明流里装的是什么，所以同一连接上的逻辑备份和物理备份分得开。工具必须跑在数据文件所在的主机上，所以它走连接的 SSH 设置；那台主机要装和服务器同系列的 XtraBackup，dmsx 开跑前会比对版本，不一致直接拒绝。这个方式是**可选的**，所以 dmsx 先看那台主机能不能跑：控制台打开页面时读 `GET /api/databases/:id/physical-tools`，把这种备份标成不可用并写出原因（没装 XtraBackup，或装的不是同一系列），而不是让你提交一个注定失败的任务；保存物理计划时同样会拒绝并给出原因。流式备份本身没有 prepare，所以恢复时 dmsx 会执行 `xbstream -x` 和 `xtrabackup --prepare`。这个 SSH 账号要能读数据目录、也能写恢复出来的副本，所以得是 root 或 `mysql` 用户；dmsx 不替你 sudo。

物理备份是整个实例，所以恢复时填的是**数据目录**，不是库名。dmsx 在那台主机上解包并 prepare 这个目录；同时给了端口并打开 `verify`，才会在副本上临时起第二个实例（只绑回环），把每张表的 `COUNT(*)` 和 `CHECKSUM TABLE` 读回来写进恢复报告，然后把这个实例关掉。两者缺一个都只解包并 prepare，恢复报告会写明没有起实例。副本留在磁盘上。XtraBackup 的增量备份没有实现：prepare 增量链需要父备份的文件留在数据库主机上。

备份过程中，运行 dmsx 的机器上不会再存一份完整文件。

### 文件备份

把运行 dmsx 这台机器上的目录打成快照，写进同一套存储，用 [restic](https://restic.net) 完成。快照就地读文件，只写仓库里还没有的分块，所以本机不留副本，同一棵树再跑一次不会新增数据。进度来自 restic 的 JSON 流：已完成文件数、已完成字节数、正在读的文件。计划可以定时跑，按保留策略保留若干快照；执行保留之前先出一份「会删哪些」的结果。校验会验仓库结构，按比例真读回存储的数据才能发现「分块在、但解不开」。恢复写到新目录，可以只取部分路径，需要时把每个恢复出来的文件与仓库逐字节核对。

### 历史数据归档

按时间等条件，把一张表里的旧数据搬到归档存储。归档分三段：**暂存（stage）→ 清单（manifest）→ 清除（purge）**。

- 暂存只读主库、只写存储：每批读出来写成 Parquet，回读比对 MD5，然后把这一批记成检查点。这一段**一行都不删**。
- 一批一批封存完之后写一份清单（`*.manifest.json`），记下每批的对象键、行数、MD5 和主键区间。暂存结束的任务状态是 `staged`，主库行数不变。
- 只有你对这个任务执行「清除」，dmsx 才打开清单，按每批的主键把行从主库删掉（`DELETE ... WHERE (主键) IN (...)`），删除进度记在任务和清单上。清除中途停下可以再点一次，从还没删的批继续。
- 任何一次运行被中断（进程退出、`kill -9`、加了停止文件），重启后从最后封存的检查点继续，不会重传已经封存的对象，也不会重复删行。

计划级的「清除」默认关闭，所以定时归档默认只暂存。要删行的场合，可以在计划上打开它，或在每次暂存结束后手动清除。

只暂存的计划要注意：暂存不删行，所以条件仍然命中那些行，下一轮会把它们再归档一份（新时间戳、新对象，冷查会看到重复行）。长期按计划跑又不打算删行时，要么在计划上打开清除，要么每轮先处理掉上一轮的暂存结果。

条件一行都没命中时，这一轮照样算暂存完成：0 行、不写清单，也不会有清除动作（任务上记 `purgeStatus: skipped`）。

删掉之后想拿回来，用「回灌」：按清单把对象里的行 `INSERT IGNORE` 写回原表或指定的库/表。默认是试运行，只统计会写多少行，不动数据；同一条记录回灌两次不会变成两行。

### 回看历史数据

归档之后，仍可以在页面里按条件查看这些数据。查询只取你要的那一部分，不用先把整份归档下载到本地。

### 大表改结构

在行数很多的表上直接改结构，容易把业务卡住。在页面提交变更后，后台平滑完成切换，页面上能看到进度和预计剩余时间。你确认执行之前，不会切到新表。

### 一个页面

在浏览器里管理数据库、存储位置、备份、归档、历史查询和结构变更。第一次打开时设置口令，之后凭口令进入。请只在本机访问。

## 开始使用

选一种方式启动，然后打开 http://127.0.0.1:8080 。第一次在页面上设置口令，之后用这个口令登录。再添加连接（一个连接就是一个实例），在连接页「列出库」勾选要备份的库，然后做备份、归档或大表 DDL。

### 下载二进制

从 [Releases](https://github.com/wwek/dmsx/releases) 下载和当前系统匹配的压缩包，解压后运行：

```bash
./dmsx
```

这种方式要本机已经装好对应数据库的客户端，备份和改表才会执行。

### 用容器

```bash
export DMSX_SETUP_TOKEN=$(openssl rand -hex 24)
docker run -d --name dmsx \
  --restart unless-stopped \
  -p 127.0.0.1:8080:8080 \
  -e DMSX_ADDR=0.0.0.0:8080 \
  -e DMSX_SETUP_TOKEN="$DMSX_SETUP_TOKEN" \
  -v dmsx-data:/var/lib/dmsx \
  ghcr.io/wwek/dmsx:latest
curl -fsS -X POST http://127.0.0.1:8080/api/setup \
  -H "Content-Type: application/json" \
  -H "X-DMSX-Setup-Token: $DMSX_SETUP_TOKEN" \
  -d '{"password":"choose-a-password"}'
```

镜像里带好常用数据库客户端和 `restic`，都用 `apt` 安装；容器里的 restic 是 Debian 包，不是内嵌副本。页面只映射到本机 8080。配置和任务记录保存在卷 `dmsx-data` 里。容器端口映射后，请求在容器里来自 Docker 网桥而不是 loopback，所以首次设置口令要带上 `DMSX_SETUP_TOKEN` 环境变量并通过 `X-DMSX-Setup-Token` 发送；口令设置好以后这个令牌就失效。

## 技术清单

| 项目 | 范围 |
| --- | --- |
| 数据库 | MySQL（逻辑备份与物理备份）、MariaDB、PostgreSQL（逻辑备份与物理备份）、MongoDB |
| 文件 | 备份的是运行 dmsx 这台机器上的目录；需要 restic 0.17 或更新，打包发行版自带 |
| 存储 | S3、七牛、本地目录、SFTP、FTP、Azure Blob、Google Drive、SMB、rclone |
| 可以做的事 | 定时备份、多库勾选、保留清理、按库恢复、单表归档（暂存/清单/清除）、归档回灌、历史查询、大表 DDL |
| 页面地址 | 默认 `127.0.0.1:8080`，用 `DMSX_ADDR` 修改 |
| 数据目录 | `DMSX_DATA`。二进制默认 `./data`，容器里是 `/var/lib/dmsx` |
| 元数据仓库（repo） | 数据目录里的 SQLite（连接、计划、运行记录）。备份内容不进元数据仓库（repo） |
| 登录 | 单人口令。哈希存在数据目录的库里，会话放在浏览器 cookie。口令不写进配置文件，也不用环境变量 |

二进制运行时，本机需要有 `pg_dump`、`pg_basebackup`、`mongodump`、`mongorestore`、`mongosh`。MySQL 与 MariaDB 的逻辑备份与恢复不需要任何客户端工具：dmsx 自己走协议，`mysqldump` / `mariadb-dump` 只在计划切到备用模式时才会用到。`scripts/package.sh` 打包时会下载 [gh-ost](https://github.com/github/gh-ost) 与 [restic](https://github.com/restic/restic) 的官方发布包，各自按发布页的 `SHA256SUMS` 校验后一起编进 `dist/dmsx`，并在 `dist/gh-ost`、`dist/restic` 再各放一份。所以发行版不需要另装 gh-ost 和 restic；从源码构建才需要本机有这两个，或用 `DMSX_GH_OST`、`DMSX_RESTIC` 指过去。容器镜像例外：它不打 `resticembed`，用 `apt` 装 Debian 的 `restic` 包，同时用 `apt` 装好数据库客户端工具。`pt-online-schema-change` 仍要单独安装。其余工具可以用 `DMSX_MYSQLDUMP` 这类变量指定路径。

## 核心技术清单

### 备份

导出输出走同一条管道：dmsx 自研的 MySQL 写入器，或 `mysqldump` / `mariadb-dump` / `pg_dump` / `pg_basebackup` / `mongodump` → 明文 SQL 再 zstd → 可选 AES-GCM → 存储。MySQL 写入器逐表流式输出，内存里只有一批 INSERT。加密文件头是 `DMSXBK01`。

一次运行覆盖几个库就传几个对象：单库运行沿用原来的键 `backups/<连接ID>/<时刻>_<运行ID>.sql.zst`；多库运行每个对象放在 `backups/<连接ID>/<时刻>_<运行ID>/<库名>.sql.zst`，同一个前缀下再写一份 `manifest.json`。保留策略按「一次运行」整体删除：过期运行的所有对象和它的 manifest 一起删，不留孤儿对象。运行中途失败时，已经传完的对象也会被删掉，失败运行不构成恢复点。

PostgreSQL 逻辑恢复不再把整份 dump 落盘：先从存储把对象读一遍 `pg_restore -l`，用它生成「去掉扩展和 user mapping」的对象清单，再用 `-L` 加载，归档本身从标准输入读。只有 `-j` 需要可随机读的归档，这时才暂存到 `DMSX_DATA/.staging`（先检查剩余空间），加载结束即删。

S3 和七牛同一时刻只传一块 16 MiB，满 1000 块就换下一个对象，最后写 manifest。PostgreSQL 物理备份是 `pg_basebackup --pgdata=- --format=tar`，可选重建 `backup_manifest` 侧车以支持 PG 17+ 增量链，也可开启 `pg_receivewal` 上传 WAL 段。MySQL 物理备份是 `xtrabackup --backup --stream=xbstream`，经 SSH 在数据库主机上执行；登录信息从这条命令的标准输入写进脚本自建的 `0700` 目录、退出即删，不进进程参数。其余场景 SSH 只做本地端口转发。从未跑过的计划会立刻视为到期。

### 文件快照

一个文件计划在它的存储里独占一个 restic 仓库，位置是 `dmsx-files/<计划ID>`，所以一个计划的保留策略删不到别人的快照。仓库口令在保存计划时生成（也可以填一个已有仓库的口令），用 `master.key` 加密存放，运行时以 `RESTIC_PASSWORD_FILE` 交给 restic，指向 `DMSX_DATA/.staging` 下权限 `0600` 的文件；口令不进命令行参数，`ps` 看不到，调用结束就删掉。

备份命令是 `restic backup --json --no-cache`：备份不需要缓存，关掉以后数据目录在一次备份期间不会长大。校验和恢复用 `<DMSX_DATA>/cache/restic`，dmsx 会把超过 512 MiB 的部分按最旧优先删掉，因为 restic 自己没有缓存上限。所有短命文件——restic 的口令文件、MySQL 与 PostgreSQL 客户端凭据文件、gh-ost 工作目录、并行恢复要暂存的归档——都落在 `DMSX_DATA/.staging` 下，用完即删，不写系统临时目录。 restic 由发行版自带：打包时嵌进二进制，运行时第一次用到就解到 `DMSX_DATA/.staging/tools` 下按内容哈希命名的文件并直接用那一份，所以机器上不用装。找 restic 的顺序是 `DMSX_RESTIC`、内嵌的那份、可执行文件旁边的 `restic`、`PATH` 上的 `restic`。`GET /api/files/tool` 回答这台机器现在能不能做文件快照；不能时 `available` 为 `false`，`reason` 写明缺什么。

计划读的是运行 dmsx 这台机器上的目录；别的机器上的目录要先挂载过来。

保留策略翻译成 restic 自己的参数：`COUNT` → `--keep-last`，`TIME_PERIOD` → `--keep-within`（按天），`GFS` → `--keep-hourly`、`--keep-daily`、`--keep-weekly`、`--keep-monthly`、`--keep-yearly`。计划没开 `autoForget` 就不会自动删快照；在页面上执行时先按同一策略做一次演练，`prune`（真正回收空间、不可撤销的那一步）是单独的开关。`FOREVER` 策略保留全部快照，没有可删的东西。

### 归档与历史查询

MySQL 游标按 `WHERE` 把行流进内存中的 Parquet，再上传为一个对象。一次运行的对象共用同一个时间戳，每批一个文件：

`dms_archives/<database>/<table>/<year>_archive_<stamp>_<batch>.parquet`

一批写完之后回读对象、比对 MD5；一致才把这一批记为检查点，记的是批号、对象键、行数、MD5、首个和最后一个主键。检查点存在元数据仓库（repo）里，所以进程重启后能算出「从哪个主键之后继续」。检查点写不进去就停下——继续归档等于留下一批没人能指认的行。

暂存不删行。清单写在 `dms_archives/<database>/<table>/<year>_archive_<stamp>.manifest.json`，任务是 `staged` 状态。清除阶段读清单里的每个对象，把主键取出来批量删（每 500 个键一条语句），删完一批把这一批标记为已清除；任务最终是 `purged`。清除前会确认清单确实在存储里、每一批都有对象和 MD5；清单不在就拒绝删。

`year` 填 0 表示「这次运行所在的 UTC 年」，计划任务和直接建的任务都一样。

低影响方面：每批之间按 `pauseMs` 停一下，也可以让停顿跟着上一批耗时走（`sleepCoef`）。`runTimeSeconds` 让一次运行跑够时长就优雅退出（状态 `stopped`）；计划任务到下一轮会接着这一轮做（同一个任务、从检查点继续，不会重新开一轮把同样的行再归档一遍），临时任务手动「继续」。停止文件（sentinel）停下的一轮不会被计划自动接着跑——那是操作员叫停，接着跑要人点头。`maxThreadsRunning` 在 `Threads_running` 超过阈值时等一等再取数，`maxLagSeconds` 在库自己是从库且延迟超过阈值时让路（`SHOW REPLICA STATUS` 的 `Seconds_Behind_Source`；没有从库时这一项不起作用）。取数或删行碰到死锁/锁等待超时会重试（`retries`）。停止文件出现在数据目录下时，本次运行在下一批之前停下（5 秒内），已封存的批保留。

历史查询用进程内的 DuckDB。S3 / 七牛通过 httpfs 读取，本地存储直接读目录。过滤条件是解析出来的，不是按关键字扫的：接受列与常量的比较（`=`、`!=`、`<>`、`<`、`<=`、`>`、`>=`）、`AND` / `OR` / `NOT`、括号、`IN (常量列表)`、`IS [NOT] NULL` 和 `LIKE '常量'`。函数调用、子查询、`SELECT`、表函数、占位符一律拒绝。结果默认 `LIMIT 100`。

### 大表 DDL

dmsx 调用 `gh-ost` 或 `pt-online-schema-change`。影子表、分批拷贝、追 binlog 和表名互换由这些工具完成。dmsx 从标准输出解析进度和预计剩余时间，经 WebSocket 推到页面。未勾选「执行到切表」时不带 `--execute`。

MySQL 自己能原地改的语句根本不会落到工具上：dmsx 先试 `ALGORITHM=INSTANT`，再试 `ALGORITHM=INPLACE, LOCK=NONE`，并把用了哪个、另一个为什么没用记在任务上。1 亿行的表加一列因此是秒级。一张表攒到 64 个 INSTANT 行版本后 MySQL 会直接拒绝语句，此时改发 `INPLACE`；失败就回退到 gh-ost，而不是回退到一次没有人守关的拷贝。

必须重建表的语句会停在切表之前。拷完以后任务进入 `awaiting_cutover`，活表仍是旧定义，等人在页面上放行，或 `POST /api/ddl/runs/:id/cutover`。放行之前 dmsx 先比一次活表和影子表：行数一致、主键列的校验和一致才允许切；工具还在追 binlog，所以会重试几秒。比的是主键列而不是整行——影子表已经是改后的列类型，按存储字节算的校验和天然不同。超时（默认 30 分钟，表单或请求可以改）没人放行，任务以失败结束，影子表留着查因，不会产生旧表。

`POST /api/ddl/runs/:id/rollback` 把已经切过的表换回来：一条原子 `RENAME` 把旧表换上去，核对换回来的表与旧表的行数和校验和，再删掉这次改动产生的表。切表之后被写过就拒绝回滚——那些行只在新表里，改名带不回去。不用 gh-ost 自带的 `--revert --old-table`：1.1.11 实测它报成功却不做任何改名，还顺手把旧表删了。

一个实例同一时刻只写一个库。备份、归档和同库的变更互相让路：后发的排队，任务上记着它在等谁。变更正在等切表时发起的备份会被直接拒绝，不让它排队——那条 dump 会跨过切表点；变更也可以在操作员要求时取消正在跑的备份（`preempt`）。同库两个备份只有双方都开了并行读才一起跑，两个变更只有双方都勾了并行、并且改的不是同一张表时才一起跑；归档永远不与他人并行。每当变更用自己的 `--replica-server-id` 开 binlog 连接，运行时能在 `SHOW REPLICAS` 里看到。

## 开发

从源码启动和跑测试放在这里。日常使用走上面的二进制或容器。

```bash
cd web && npm install && npm run build && cd ..
go run ./cmd/dmsx
TMPDIR=$PWD/.local/tmp go test ./...
TMPDIR=$PWD/.local/tmp go test -tags e2e ./e2e
```

控制台在 `web/`，技术栈是 Vite + React 19 + TypeScript，支持中英文。`npm run build` 输出到 `internal/server/ui`，`go build` 时嵌入。产物不进仓库：没构建过控制台的检出照样能编译，`/` 会给出怎么构建的说明（`internal/server/ui/.gitkeep` 让嵌入指令始终有效）。打包发布前要先构建控制台，否则二进制里没有界面。控制台测试 `npm test` 检查的是 `internal/server/ui` 里已构建的产物，所以要先 `npm run build` 再 `npm test`（CI 是这个顺序）。HTTP API 使用 Gin。

推送和 pull request 会跑这两条。

需要 Go 1.26。e2e 用 `e2e/docker-compose.yml` 拉起 MySQL 8.4、MariaDB 11.4 和 PostgreSQL 16，用 `e2e/docker-compose.mongo.yml` 拉起 MongoDB 8，用 `e2e/docker-compose.physical.yml` 拉起一台带 XtraBackup 8.4 与 sshd 的 MySQL 8.4；覆盖 MySQL/MariaDB 与 PostgreSQL 的逻辑备份与恢复（流式与并行）、多库作用域与同一读视图、三段式归档（暂存 → 清单 → 清除）与进程被杀后续做、归档回灌、历史查询、大表 DDL 的切表闸门/回滚/并发、文件快照、MongoDB 备份/恢复，以及 `e2e/mysql_physical_test.go` 的整实例物理备份 → 恢复到另一个数据目录 → 在副本上起实例 → 逐表比对行数与校验和 → 同一连接逻辑备份并恢复到另一个库名。需要 `restic`（缺了文件快照用例跳过）和 PostgreSQL 客户端工具（`DMSX_PG_BIN` 指向放这些工具的目录；PostgreSQL 16 服务会用到 zstd 压缩，`pg_dump` 需带 zstd 支持；缺了 PostgreSQL 用例跳过）；MongoDB 工具从 `PATH`、`.local/bin` 找，Linux 上缺失时会从 `mongo:8` 容器提取。4 个长耗时/百亿行用例由环境变量开关决定是否跑。测试创建的所有文件都在 `e2e/.local` 下，该目录不进版本库，不落到系统盘。两处缺口：告警/通知分支只有单测；容器镜像的首次启动与一次性 setup token 在 `.github/workflows/image.yml` 里验证，不在 e2e 或 `test` job 里。

## 致谢

- https://github.com/databasus/databasus
- https://github.com/wal-g/wal-g
- https://github.com/gobackup/gobackup
