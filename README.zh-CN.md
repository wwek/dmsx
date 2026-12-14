# dmsx

[English](README.md)

给数据库做整库备份、把历史数据归档、以及给大表改结构。这些都在同一个页面里完成。

**状态：自评**

当前处于作者自评。功能由作者自行核对，尚未经过独立审计，也尚未作为已验收版本对外发布。

代码仓库：https://github.com/wwek/dmsx

## 免责声明

dmsx 会导出、删除和替换你指定数据库里的数据。归档确认完成后，会从主库删掉已经归档的行。大表 DDL 会把正在使用的表换掉。存储配错、备份中断，或恢复之前没有自己验证过，数据都可能找不回来。

使用即表示数据丢失、损坏和无法恢复的后果由操作者自行承担。作者和贡献者不作任何保证，也不接受「用了 dmsx，数据没了」这类追责。先在副本上验证备份和恢复，再对生产库做删除或切表。

## 功能特性

### 整库备份

把整个库备份到你自己的存储，可以定时执行，也可以按保留规则清理更早的备份。需要时再恢复回去。

一个连接就是一个实例：在连接页点「列出库」读这个账号能访问的库，勾选要备份的库，一个连接就能覆盖多库，不用一库建一个连接。系统库（`information_schema`、`performance_schema`、`mysql`、`sys`，PostgreSQL 的 `template0` / `template1` / `postgres`，MongoDB 的 `admin` / `local` / `config`）只作为「不可选」折叠显示，不会出现在可勾选列表里，接口也会拒绝把系统库写进连接或计划。

一次多库运行产出**每库一个对象 + 一个 `manifest.json`**：每个对象可以单独下载、单独恢复到另一个库名；`manifest.json` 记下每个库的对象键、字节数、SHA-256，以及这次导出前后读到的 binlog 位点（或 GTID；PostgreSQL 记 WAL LSN）。多库运行**不是跨库一致快照**：每个库各自一份快照，需要跨库一致请用单库计划。

备份过程中，运行 dmsx 的机器上不会再存一份完整文件。

### 历史数据归档

按时间等条件，把一张表里的旧数据搬到归档存储。确认归档文件完整之后，再从主库删掉这些行，把空间还给线上库。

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
docker run -d --name dmsx \
  --restart unless-stopped \
  -p 127.0.0.1:8080:8080 \
  -e DMSX_ADDR=0.0.0.0:8080 \
  -v dmsx-data:/var/lib/dmsx \
  ghcr.io/wwek/dmsx:latest
```

镜像里带好常用数据库客户端。页面只映射到本机 8080。配置和任务记录保存在卷 `dmsx-data` 里。

## 技术清单

| 项目 | 范围 |
| --- | --- |
| 数据库 | MySQL、MariaDB、PostgreSQL（逻辑备份与物理备份）、MongoDB |
| 存储 | S3、七牛、本地目录、SFTP、FTP、Azure Blob、Google Drive、SMB、rclone |
| 可以做的事 | 定时备份、多库勾选、保留清理、按库恢复、单表归档、历史查询、大表 DDL |
| 页面地址 | 默认 `127.0.0.1:8080`，用 `DMSX_ADDR` 修改 |
| 数据目录 | `DMSX_DATA`。二进制默认 `./data`，容器里是 `/var/lib/dmsx` |
| 元数据仓库（repo） | 数据目录里的 SQLite（连接、计划、运行记录）。备份内容不进元数据仓库（repo） |
| 登录 | 单人口令。哈希存在数据目录的库里，会话放在浏览器 cookie。口令不写进配置文件，也不用环境变量 |

二进制运行时，本机需要有 `mysqldump`、`mariadb-dump`、`pg_dump`、`pg_basebackup`、`mongodump`。`scripts/package.sh` 打包时会下载 [gh-ost](https://github.com/github/gh-ost) 的官方发布包，校验后编进 `dist/dmsx`，并在 `dist/gh-ost` 再放一份。`pt-online-schema-change` 仍要单独安装。可以用 `DMSX_MYSQLDUMP`、`DMSX_GH_OST` 这类变量指定路径。

## 核心技术清单

### 备份

导出工具的标准输出走同一条管道：`mysqldump` / `mariadb-dump` / `pg_dump` / `pg_basebackup` / `mongodump` → 明文 SQL 再 zstd → 可选 AES-GCM → 存储。加密文件头是 `DMSXBK01`。

一次运行覆盖几个库就传几个对象：单库运行沿用原来的键 `backups/<连接ID>/<时刻>_<运行ID>.sql.zst`；多库运行每个对象放在 `backups/<连接ID>/<时刻>_<运行ID>/<库名>.sql.zst`，同一个前缀下再写一份 `manifest.json`。保留策略按「一次运行」整体删除：过期运行的所有对象和它的 manifest 一起删，不留孤儿对象。运行中途失败时，已经传完的对象也会被删掉，失败运行不构成恢复点。

S3 和七牛同一时刻只传一块 16 MiB，满 1000 块就换下一个对象，最后写 manifest。PostgreSQL 物理备份是 `pg_basebackup --pgdata=- --format=tar`，可选重建 `backup_manifest` 侧车以支持 PG 17+ 增量链，也可开启 `pg_receivewal` 上传 WAL 段。密码写在权限 `0600` 的客户端配置里，不放进进程参数。SSH 只做本地端口转发。从未跑过的计划会立刻视为到期。

### 归档与历史查询

MySQL 游标按 `WHERE` 把行流进内存中的 Parquet，再上传为一个对象：

`dms_archives/<database>/<table>/<year>_archive.parquet`

回读对象、MD5 一致之后，才按每批 5000 行删除。同一年再次归档会另存一份。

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
go test ./...
go test -tags e2e ./e2e
```

控制台在 `web/`，技术栈是 Vite + React 19 + TypeScript，支持中英文。`npm run build` 输出到 `internal/server/ui`，`go build` 时嵌入。产物不进仓库：没构建过控制台的检出照样能编译，`/` 会给出怎么构建的说明（`internal/server/ui/.gitkeep` 让嵌入指令始终有效）。打包发布前要先构建控制台，否则二进制里没有界面。HTTP API 使用 Gin。

推送和 pull request 会跑这两条。

需要 Go 1.26。e2e 用 `e2e/docker-compose.yml` 拉起 MySQL 8.4，再做一次逻辑备份、带删除的归档，以及一次历史查询。

## 致谢

- https://github.com/databasus/databasus
- https://github.com/wal-g/wal-g
- https://github.com/gobackup/gobackup
