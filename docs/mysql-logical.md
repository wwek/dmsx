# MySQL / MariaDB 逻辑备份与恢复（自研）

本文记录 dmsx 自己实现的 MySQL 与 MariaDB 逻辑导出与恢复：它替代了什么、流里有什么、
哪些类型与对象被覆盖、哪些没有、以及怎么复核。规划背景见 [plan.md](plan.md)，
外部事实与许可证见 [reference-external-tools.md](reference-external-tools.md)。

代码位置：

| 文件 | 内容 |
| --- | --- |
| `internal/engine/mysqlsession.go` | 用 Go 驱动连 MySQL/MariaDB，替掉 `mysql` 客户端 |
| `internal/engine/mysqlsnapshot.go` | 跨库一致读取（FTWRL + 每连接快照 + 位点/GTID） |
| `internal/engine/mysqlschema.go` | 目录读取、`SHOW CREATE`、去掉 DEFINER |
| `internal/engine/mysqldumpnative.go` | 导出写入器：并行表、流式、每表摘要 |
| `internal/engine/mysqlrow.go` | 类型到 SQL 字面量、行摘要 |
| `internal/engine/sqlscript.go` | SQL 脚本切分（DELIMITER、引号、注释、dmsx 指令） |
| `internal/engine/mysqlrestorenative.go` | 恢复执行器：建库、重试、清理残留对象、恢复后校验 |

## 1. 替代了什么，保留了什么

| 路径 | 之前 | 现在 |
| --- | --- | --- |
| MySQL/MariaDB 逻辑导出 | `mysqldump` / `mariadb-dump` | **自研写入器**（默认）；`mysqldump` / `mariadb-dump` 保留为可切换的备用模式 |
| MySQL/MariaDB 逻辑恢复 | `mysql` / `mariadb` 客户端 | **自研执行器**（默认）；客户端只服务备用模式 |
| 探活、列库、目录查询、校验和、只读账号 | `mysql` 客户端 | **Go 驱动** |
| 在线 DDL、PG 逻辑/物理、Mongo、文件备份 | 外部工具 | 不变 |

备用模式的切换点是计划上的 `dumpTool`：空或 `native` 走自研，`client` 走客户端工具。
自研产物的 codec 是 `mysql-native` / `mariadb-native`，备用模式仍是 `mysql-sql` / `mariadb-sql`，
两者的恢复路径不同，互不影响；旧记录的 codec 不变，旧备份照旧能恢复。

## 2. 跨库一致读取

一次运行的每个库不是各读一次，而是一个读视图：

1. 在控制连接上 `FLUSH TABLES WITH READ LOCK`（需要 `RELOAD`），写入停止；
2. 每个 worker 连接各自 `SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ` +
   `START TRANSACTION WITH CONSISTENT SNAPSHOT`；因为写被挡住，这些视图看到的是同一份数据；
3. 读位点：MySQL 8 读 `performance_schema.log_status`（一次读取同时给出 binlog 文件名、位点和
   `gtid_executed`，不会在两条语句之间被事务插进来）；MariaDB 没有这张表，读 `SHOW MASTER STATUS`
   + `@@GLOBAL.gtid_binlog_pos`；
4. `UNLOCK TABLES`，此后所有表都从第 2 步的视图里读，写不再阻塞。

没有 `RELOAD` 的账号：锁拿不到，worker 视图会依次打开，`snapshot.consistent=false`，manifest 里
写明「不是一个瞬间」。这不是静默降级，运行记录读得出来。

MyISAM 之类的非事务表不在读视图里，`snapshot.nonInnoDb` 逐表列出，语义与其它事务型导出工具一致。

manifest（多库运行）与每个对象都带 `snapshot` 块：

```json
{"kind":"mysql-shared-read-view","lock":"flush-tables-with-read-lock","consistent":true,
 "position":{"kind":"mysql-binlog","file":"binlog.000003","offset":2078,"gtid":"…:1-16","readAt":"…"}}
```

单库运行没有 `manifest.json`，同一个块记在运行对象的 `snapshot` 字段里。

## 3. 流的样子

一个库一个对象，内容是纯 SQL 脚本；dmsx 自己写的标记都是 SQL 注释，所以同一个文件用
`mysql` / `mariadb` 客户端也能直接灌进去：

```
-- dmsx logical backup: mysql, database shop
-- dmsx:format {"name":"mysql-native","version":1,...}
-- dmsx:snapshot {…}
-- dmsx:database {"name":"shop","charset":"utf8mb4","collation":"utf8mb4_0900_ai_ci"}
SET NAMES utf8mb4; SET SESSION sql_mode='NO_AUTO_VALUE_ON_ZERO'; SET SESSION time_zone='+00:00'; …
DROP TABLE IF EXISTS `t`; CREATE TABLE `t` (…);
INSERT INTO `t` (`a`,`b`) VALUES (…),(…);     -- 一批最多 1000 行或 512 KiB
-- dmsx:table {"table":"t","columns":["a","b"],"rows":3,"digest":"…","data":true}
-- dmsx:object {"kind":"view","name":"v"}
DROP VIEW IF EXISTS `v`; CREATE … VIEW `v` AS …
DELIMITER ;;
CREATE … PROCEDURE `p`() BEGIN … END;;
DELIMITER ;
-- dmsx:end {"tables":6,"objects":{"view":1,"procedure":1,"function":1,"trigger":1,"event":1},"rows":12}
```

顺序固定：表（先大后小）→ 视图 → 存储过程/函数 → 触发器 → 事件。触发器与事件放在数据之后，
所以恢复时不会把装载的行改一遍（e2e 用「触发器给 note 追加 `!`」验证了这一点）。

`DROP TABLE IF EXISTS` + `CREATE TABLE`，以及视图前的 `DROP VIEW IF EXISTS`，让脚本可以重复执行：
一次失败或者再来一遍都不会撞名字。视图名前若占着的是**表**，`DROP VIEW` 会报 1347——
恢复端跳过它，由紧随其后的 `CREATE VIEW` 报 1050 走清理路径；直接喂给 stock `mysql` 客户端时
与 mysqldump 一样会在该语句上停下，这是两者的共同边界。

## 4. 类型与对象覆盖

字面量写法：数字类直接写；二进制类（`binary`/`varbinary`/`blob` 家族/`bit`/空间类型）用 `X'…'`；
其余用单引号字符串并按 MySQL 规则转义（`\0 \n \r \\ \' \Z`）。

| 类型 | 写法 | 证据 |
| --- | --- | --- |
| `TINYINT` … `BIGINT`、`BIGINT UNSIGNED` | 原文数字（最大无符号值 18446744073709551615 实测） | e2e `TestNativeLogicalRoundTrip` |
| `DECIMAL(30,10)` | 原文数字，正负与尾零按服务端文本 | 同上 |
| `FLOAT` / `DOUBLE` | 服务端返回的最短往返文本（含 `-1e-300`） | 同上 |
| `BIT(n)` | `X'…'`（MySQL 与 MariaDB 都接受） | 同上，`HEX(c_bit)` 一致 |
| `BINARY` / `VARBINARY` / `BLOB` / `LONGBLOB` | `X'…'`，含 NUL 与 `0xF0` | 同上 |
| `CHAR` / `VARCHAR` / `TEXT` / `LONGTEXT` | 引号字符串，含 emoji、引号、分号、制表符、换行、NUL | 同上 |
| `ENUM` / `SET` | 引号字符串（`ENUM` 里带引号的成员也测了） | 同上 |
| `JSON` | 引号字符串（服务端文本形态） | 同上 |
| `DATE` / `TIME(6)` / `DATETIME(6)` / `TIMESTAMP(6)` / `YEAR` | 引号字符串，微秒保留；`TIME` 的负值与 `838:59:58` 实测 | 同上 |
| 空间类型（`POINT` 等） | `X'…'`，即服务端内部格式（SRID + WKB） | `HEX(c_point)` 两侧一致 |
| 生成列（`STORED` / `VIRTUAL`） | 不进 `INSERT`，由 `SHOW CREATE TABLE` 重建 | 恢复后 `c_virtual` = `emoji😀!` |
| 分区表 | `SHOW CREATE TABLE` 原文带 `PARTITION BY` | 恢复后分区数 = 3 |
| 无主键表 / 空表 / `latin1` 表 / MyISAM 表 | 与普通表同路；MyISAM 记入 `nonInnoDb` | 行数与值一致 |
| 自增主键 | `CREATE TABLE` 保留 `AUTO_INCREMENT=` | — |

对象：

| 对象 | 处理 | 证据 |
| --- | --- | --- |
| 视图 | 数据之后创建；恢复到另一个库名时把 `` `源库`. `` 改写成 `` `目标库`. `` | 恢复后 `VIEW_DEFINITION` 指向新库 |
| 存储过程 / 函数 | 先还原建它时的 `sql_mode`、`character_set_client`、`collation_connection`，用 `DELIMITER ;;` 写入 | 恢复后 `information_schema.routines` 命中 |
| 触发器 | 数据之后创建；受计划上的 `includeTriggers` 控制 | 恢复后再插一行，触发器生效；装载的行未被触发 |
| 事件 | 最后创建；先还原 `sql_mode` 与 `time_zone`；受 `includeEvents` 控制 | `information_schema.events` 命中 |
| 外键 | `CREATE TABLE` 原文带约束；恢复会话 `foreign_key_checks=0`，建表与装数不受顺序影响 | 夹具含约束时恢复成功 |

**DEFINER 一律去掉**（视图、过程、函数、触发器、事件）。理由：DEFINER 是源实例上的账号，写到
另一个实例上要么失败（缺 `SET_USER_ID`），要么把对象挂到一个不存在的账号上。去掉后对象属于
执行恢复的账号。myloader 同样提供这个开关（`--skip-definer`）。

**不做的事（明确写出）**：不导出账号与授权、不导出 `mysql` 等系统库、不导出服务器参数
（`innodb_*`、`sql_mode` 全局值）、不导出 `FEDERATED` 远端定义里的凭据、不按外键做表顺序拓扑排序
（靠 `foreign_key_checks=0` 规避）。文本列里如果存了「按它自己的字符集都不合法」的字节，
连接字符集是 utf8mb4，读出来就已经被服务端替换——与所有事务型导出工具一致。

## 5. 恢复

1. 建目标库（`CREATE DATABASE IF NOT EXISTS`，字符集与排序规则取自源库的目录记录），`USE` 目标库；
2. 逐条执行脚本：`DELIMITER`、引号、注释、跨行字符串都由 `sqlscript.go` 处理，不靠切 `;`；
3. 名字被占（1050）时按**失败语句自己的名字**清表再清视图——表与视图共用一个命名空间，
   上一次失败的残留就靠这一步清掉；名字取自 `CREATE TABLE` / `CREATE VIEW` 后面的标识符，
   不猜「上一次 DROP 的是谁」，所以不会误清无关的表；
4. `DROP VIEW IF EXISTS` 撞上同名表（1347）时不中断，交给后面的 `CREATE VIEW` 报 1050 再走第 3 步；
5. 语句被服务端中止（1205 锁等待、1213 死锁）时重试，最多 3 次；连接被杀（2006/2013）时重连、
   重放会话设置再试；重试后的 `INSERT` 撞上重复键（1062）视为「已经写入」；
6. 每 `INSERT` 单独提交，不做「攒一批再提交」——一批中途失败不会悄悄少行；
7. 恢复结束后，若打开了 `verify`，按脚本里每张表的列顺序把行重新读一遍，与流里的
   `rows`/`digest` 比对；不一致就让恢复失败，不写「成功」。

同一个目标库可以重复恢复：每次都会把已有的表和视图换掉，e2e 用「对同一目标库连做两次恢复、
第二次仍 `digest: ok`」验证。

行摘要是「每行编码后取 SHA-256，再把各行的结果按 256 位整数相加」：与行顺序无关，
重复行会改变结果，NULL 与空串不同。导出侧与校验侧用的是同一个编码器。

## 6. 权限

| 动作 | 需要 | 作用域 |
| --- | --- | --- |
| 导出（读数据与对象） | `SELECT`、`SHOW VIEW`、`TRIGGER`、`EVENT`、`LOCK TABLES` | 库级（`ON db.*`） |
| 导出（一个瞬间 + 位点） | `RELOAD`、`REPLICATION CLIENT` | **全局**（`ON *.*`） |
| 没有 `RELOAD` 时 | 导出仍进行，快照不再是「一个瞬间」，manifest 写明 | — |
| 恢复 | `CREATE`、`DROP`、`INSERT`、`CREATE ROUTINE`、`TRIGGER`、`EVENT` | 目标库 |

`RELOAD` 与 `REPLICATION CLIENT` 是全局权限，不能和库级权限写在同一条 `GRANT` 里
（服务端报 1221 `Incorrect usage of DB GRANT and GLOBAL PRIVILEGES`），所以
`CreateBackupUser` 发两条：库级一条、`ON *.*` 一条。前者读数据与对象，后者拿锁和位点。

## 7. 参考与许可证

实现不是移植。对照清单来自 mydumper / myloader 的**行为**，代码全部用 Go 按 MySQL 协议重写：

| 主题 | mydumper / myloader 的做法（官方文档） | dmsx 的做法 |
| --- | --- | --- |
| 跨库一致 | 先锁表再让所有线程各开快照 | 同一手法，但用 `performance_schema.log_status` 一次读齐位点与 GTID（MariaDB 退回 `SHOW MASTER STATUS`） |
| 并行导出 | 每表一文件、多线程写各自文件 | 单流、多 worker 写同一管道，语句级加锁保证不交错到语句内部 |
| 大表切块 | `--rows` 按行数分块、`--chunk-filesize` 按大小 | `INSERT` 每批最多 1000 行或 512 KiB，一次结果集顺序读完，不额外查主键区间 |
| GTID | 记录 `SHOW MASTER STATUS` 的 GTID | 位点与 GTID 写进 `dmsx:snapshot`，单库也记 |
| 对象顺序 | 先数据后触发器/视图/过程/事件 | 同序：表 → 视图 → 过程/函数 → 触发器 → 事件 |
| 字符集 | 记录并还原对象的 `character_set_client` | 同：`SHOW CREATE` 带出的 charset/collation/sql_mode 逐对象还原 |
| DEFINER | myloader `--skip-definer` | 默认就去掉 |
| 并行恢复 | myloader 多线程灌文件 | 单流逐条执行；`INSERT` 批量足够大，未做多连接并行恢复 |
| 输出格式 | 每表一个 `.sql` 或 `.parquet` 文件目录 | 单流 SQL 脚本，可直接给 `mysql` 客户端 |

许可证：

- **mydumper / myloader：GPL-3.0**。dmsx 没有它的代码，也没有逐行改写；上面这张表只是行为对照。
- **Databasus：Apache-2.0**（`.local/databasus/LICENSE`）。仅作行为参照，未拷入 `internal/`。
- dmsx 自身仓库目前没有 LICENSE 文件（`NOTICE.md` 说明它是自评状态），因此不引入任何 GPL 代码。

## 8. 复核

```sh
# 单元测试：脚本切分、字面量、行摘要、DEFINER
go test ./internal/engine -run 'TestScript|TestMySQL|TestRowDigest|TestStripMySQLDefiner'

# 真库往返（MySQL 8.4 + MariaDB 11.4），端口与项目名可换，避免与别的套件抢
cd e2e
DMSX_E2E_PROJECT=dmsx-e2e-logical DMSX_E2E_MYSQL_PORT=14306 DMSX_E2E_MARIADB_PORT=14307 \
  go test -tags e2e -run 'TestNative|TestClientDumpMode' -v
```

`DMSX_E2E_PROJECT`、`DMSX_E2E_MYSQL_PORT`、`DMSX_E2E_MARIADB_PORT` 都不设时是
`dmsx-e2e` + `13306` / `13307`，即默认行为不变。几个工作树同时跑 e2e 时各用各的项目名与端口：
项目名不同才有各自的容器，端口不同才不会撞 `127.0.0.1:13306` 的绑定。

e2e 覆盖：类型与对象矩阵往返、跨库一个瞬间（快照后写入不可见）、导出中途读者停止即失败、
10 万行大表导出与恢复、备用模式（真 `mysqldump` + `mysql` 客户端）。
