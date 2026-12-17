# dmsx 生产容量与恢复时间实测（B20）

版本 v1 · 2026-12-15 · 三棵待合并工作树 + 本机真实 MySQL 8.4 实测

基线：

| 位置 | 分支 | 提交 | 说明 |
| --- | --- | --- | --- |
| 主目录 `main` | — | `b02cc0e` | 本次只写本文档，未改产品代码 |
| `.worktrees/feat-auto-20261214-0c9657ef` | `feat/auto-20261214-0c9657ef` | `0df6001` | 自研逻辑备份（`mysql-native`） |
| `.worktrees/feat-auto-20261214-83c841ae` | `feat/auto-20261214-83c841ae` | `4389074` | MySQL 物理备份（xtrabackup，`mysql-xbstream`） |
| `.worktrees/feat-auto-20261214-8a9eb9d8` | `feat/auto-20261214-8a9eb9d8` | `1385d04` | 文件流式备份（restic） |

## 1. 结论

- **六个正式档位全部成功**：逻辑、物理、文件备份各 1 GiB / 10 GiB 两档，备份与恢复均 `status=success`，恢复校验全部一致。没有失败或跳过的档位。
- **三种方式都不落完整中间文件**：14 个操作阶段（备份/恢复）里 `DMSX_TMP` 峰值逻辑与文件全部为 **0 B**、物理恢复仅 **83 B**；`DMSX_DATA` 备份期间增量最大 **115,360 B**（逻辑 10 GiB），恢复期间最大 **699,705 B**（文件 10 GiB）。产物大小只体现在目标存储目录，恢复数据只写在目标库/目标目录。
- **逻辑（自研）**：吞吐随规模线性，1 GiB→10 GiB 备份 `7.9s→80.9s`、恢复 `41.9s→408.9s`；备份 `126.7~128.9 MiB/s`，恢复 `24.4~25.0 MiB/s`；产物约为 payload 的 `1.038` 倍。
- **物理（xtrabackup）**：10 GiB 备份 `33.0s`（`309.9 MiB/s`）、恢复 `56.7s`（`180.6 MiB/s`，含解包、prepare、副本 mysqld 逐表校验与停止）；10 GiB 档恢复速度是逻辑的约 7 倍（1 GiB 档约 1.7 倍）。
- **文件（restic）**：10 GiB 首次备份 `20.7s`（`493.6 MiB/s`），新增 1 GiB 文件增量仅 `3.1s`，恢复 11 GiB 快照 `16.2s`（`693.6 MiB/s`，含 restic 校验）；但 restic 子进程把进程树 RSS 抬到约 `582 MB`、备份峰值 CPU `420.6%`，明显高于逻辑/物理（RSS < 100 MB）。

按 10 GiB 档实测做的线性外推（**未实测 100 GiB/1 TiB，仅作容量规划起点**）：

| 场景 | 实测吞吐（10 GiB 档） | 100 GiB 推算 | 1 TiB 推算 | 备注 |
| --- | --- | --- | --- | --- |
| 逻辑备份 | 126.65 MiB/s | 约 13.5 min | 约 2.3 h | 1/10 GiB 吞吐基本一致，线性假设有实测支撑 |
| 逻辑恢复 | 25.04 MiB/s | 约 68 min | 约 11.6 h | 单库单表导入，受目标 MySQL 写入限制 |
| 物理备份 | 309.92 MiB/s | 约 5.5 min | 约 56 min | 1 GiB 档固定开销占比高（吞吐仅 10 GiB 档的 1/3），大档摊薄 |
| 物理恢复（含校验） | 180.62 MiB/s | 约 9.5 min | 约 1.6 h | 含解包、prepare、启动副本校验后停止 |
| 文件首次备份 | 493.57 MiB/s | 约 3.5 min | 约 35 min | 10 GiB 仅 160 个大文件，小文件数量增长未测 |
| 文件增量备份（1 GiB 新数据） | 328.94 MiB/s（变更量） | 按变更量线性 | 按变更量线性 | 固定启动约 1.5~2 s |
| 文件恢复（含校验） | 693.55 MiB/s | 约 2.5 min | 约 25 min | 11 GiB 快照，176 个文件 |

## 2. 环境

| 项 | 配置 |
| --- | --- |
| 主机 | Apple Silicon，10 核，32 GiB 内存 |
| 系统 | macOS（arm64） |
| 数据盘 | 外置 NVMe SSD，APFS（1.0 TB 容器，实测空闲约 638 GB） |
| 容器运行时 | Docker 29.x（arm64） |
| 逻辑/物理 MySQL 镜像 | `mysql:8.4`（arm64，digest `sha256:590434b762074df697911938e0af62bcc7934bd59fd54f0436cf5154856625d5`），服务端 8.4.13 |
| 物理镜像 | `dmsx-e2e-physical-mysql-physical:latest`（arm64，digest `sha256:79226763287fbaa2437bb78ef43d3a30c62b2a108162ea264ca7780277762389`），xtrabackup `8.4.0-8`（aarch64） |
| restic | `restic 0.20.0`（go1.27.4，darwin/arm64），使用工作树内 `dist/restic` |
| Go | 1.27.4 |

所有临时数据、源数据、目标存储、恢复目录与编译产物都在项目 `.local/` 内（外置盘），未写机器内置盘。每次基准使用独立容器名 `dmsx-bench-<scenario>-<tier>` 与动态空闲端口，未触碰其他会话的 `dmsx-e2e-*` 容器。

## 3. 口径与方法

### 3.1 数据集

- **MySQL**：单库 `bench`、单表 `bench.bench_data(id BIGINT PK, payload VARBINARY(4096)) ENGINE=InnoDB`。payload 由 `CONCAT(RANDOM_BYTES(1024), …×4)` 生成，每行 4096 B 随机内容，压不动也去重不了。按 4096 B/行加载到 1 GiB（262,144 行）/ 10 GiB（2,621,440 行）。
- **文件**：`dd if=/dev/urandom` 生成 64 MiB 随机文件，1 GiB = 16 个、10 GiB = 160 个；增量各新增 2 个（128 MiB，占 12.5%）/ 16 个（1 GiB，占 10%）。逐文件 `st_blocks × 512` 校验分配大小等于逻辑大小，确认**不是稀疏文件**（两档均 `non_sparse=true`）。

### 3.2 MySQL 容器参数

外部 APFS bind mount 上按默认持久化参数加载数据只有约 1.8 MiB/s，因此三档统一使用同一组参数，并在逻辑/物理间保持数据盘行为一致：

```
公共：--server-id=1 --tmpdir=/benchtmp
      --innodb-flush-method=fsync --innodb-doublewrite=0
      --innodb-redo-log-capacity=1073741824 --innodb-flush-log-at-trx-commit=2
      --innodb-buffer-pool-size=1073741824
逻辑：mysql:8.4 --skip-log-bin + 公共
物理：镜像追加 --log-bin=binlog --binlog-format=ROW --gtid-mode=ON --enforce-gtid-consistency=ON + 公共
      容器加 --init（避免恢复副本 mysqld 退出后僵尸进程拖慢停止）
```

物理档数据加载先执行 `SET SESSION sql_log_bin=0`，避免加载流量把 binlog 打满；备份前校验基线 `CHECKSUM TABLE`。

### 3.3 恢复与校验

- **逻辑**：恢复请求 `verify=false`，计时只算恢复；完成后在容器内独立执行 `SELECT COUNT(*), SUM(LENGTH(payload))` 与 `CHECKSUM TABLE bench.bench_data, bench_restored.bench_data`，对比源库基线与恢复库。
- **物理**：恢复请求 `verify=true`，dmsx 解包到目标目录 `/restore/qa`、prepare、启动副本 mysqld（3307）逐表 checksum 后停止；计时包含整套流程。校验判据：恢复报告包含 `bench.bench_data rows=<行数> checksum=<基线>`、目标目录存在 `mysql.ibd`、副本 mysqld 已停止。
- **文件**：恢复请求 `verify=true`（restic 自带校验）；计时只算 dmsx 恢复操作，完成后对源目录与恢复目录做独立全树 SHA-256 比对（文件名、大小、哈希逐项一致）。
- 吞吐统一按 `payload 字节数 / 操作耗时` 计算，单位 MiB/s；计时优先取 dmsx 记录的操作时间（`durationMs` / 记录起止时间），同时保留 API 墙钟耗时在 `result.json`。

### 3.4 采样

- 目录：每 0.25 s 采样 `DMSX_DATA`、`DMSX_TMP`、目标存储目录、整个 run 目录（含 MySQL 数据目录、源数据、恢复目录）；逻辑档额外单采 MySQL 数据目录与 `/benchtmp`，物理档额外单采容器内 `/tmp`、`/var/tmp`。记录总量、相对基线增量、最大单文件大小。
- CPU/内存：每 1 s 采样 `docker stats` 得容器峰值 CPU（100% = 1 核）与内存；每 0.25 s 采样 dmsx 进程树峰值 RSS 与 CPU%（含 restic 等子进程）；`/usr/bin/time -l` 包住 dmsx 整个生命周期，给出 user/sys CPU 与单进程 max RSS。
- 说明：`/usr/bin/time -l` 的 `real` 是 dmsx 进程从启动到停止的总时长（含建配置、备份、恢复之间的空闲），不是单个操作耗时。

### 3.5 边界

- 单机、单外置 SSD：源数据、dmsx 存储、恢复目标在同一块盘上，吞吐已包含它们之间的磁盘竞争。
- 备份期间没有并发业务写入；所有数据为随机内容，不利用压缩率或去重率。
- 每档只跑一次，未做多次取均值/方差；数值用于容量量级与方案对比，不作为毫秒级 SLA。

## 4. 实测结果

### 4.1 源数据

| 档位 | 行数 / 文件数 | payload | InnoDB 表总大小 / 源文件分配 | MySQL 数据目录 | 源生成耗时 | 基线 checksum |
| --- | --- | --- | --- | --- | --- | --- |
| logical-1g | 262,144 行 | 1,073,741,824 B（1.00 GiB） | 1,433,403,392 B（1.335 GiB） | 2,622,855,711 B（2.443 GiB） | 7.13 s | 2335673537 |
| logical-10g | 2,621,440 行 | 10,737,418,240 B（10.00 GiB） | 14,336,131,072 B（13.35 GiB） | 15,658,752,510 B（14.583 GiB） | 80.52 s | 2032679022 |
| physical-1g | 262,144 行 | 1,073,741,824 B（1.00 GiB） | 1,433,403,392 B（1.335 GiB） | 2,625,838,565 B（2.446 GiB） | 7.23 s | 2933584821 |
| physical-10g | 2,621,440 行 | 10,737,418,240 B（10.00 GiB） | 14,336,131,072 B（13.35 GiB） | 15,661,735,389 B（14.586 GiB） | 78.90 s | 12197583 |
| files-1g | 16 个 × 64 MiB | 1,073,741,824 B（1.00 GiB），分配 1,073,741,824 B | 非稀疏 | — | 2.49 s | — |
| files-10g | 160 个 × 64 MiB | 10,737,418,240 B（10.00 GiB），分配 10,737,418,240 B | 非稀疏 | — | 24.96 s | — |

逻辑与物理的 checksum 不同是因为每档都重新加载了新的随机数据；各自档内源库与恢复库一致。

### 4.2 备份与恢复总表

| 场景 | 档位 | 备份状态 | 备份耗时（墙钟） | 产物大小 | 备份吞吐 | 恢复状态 | 恢复耗时（墙钟） | 恢复吞吐 | 恢复校验 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 逻辑 | 1 GiB | success | 7.945 s（8.069 s） | 1,114,456,267 B（1.038 GiB） | 128.89 MiB/s | success | 41.943 s（41.964 s） | 24.41 MiB/s | 通过（行数/字节/checksum 全等） |
| 逻辑 | 10 GiB | success | 80.851 s（81.170 s） | 11,144,561,446 B（10.379 GiB） | 126.65 MiB/s | success | 408.884 s（409.263 s） | 25.04 MiB/s | 通过（2,621,440 行，checksum 2032679022） |
| 物理 | 1 GiB | success | 10.223 s（10.670 s） | 1,797,515,179 B（1.674 GiB） | 100.17 MiB/s | success | 24.545 s（24.933 s） | 41.72 MiB/s | 通过（262,144 行，checksum 2933584821） |
| 物理 | 10 GiB | success | 33.041 s（33.321 s） | 10,831,037,467 B（10.087 GiB） | 309.92 MiB/s | success | 56.693 s（57.165 s） | 180.62 MiB/s | 通过（2,621,440 行，checksum 12197583） |
| 文件（首次） | 1 GiB | success | 5.474 s（5.627 s） | 仓库 1,073,890,181 B（1.000 GiB） | 187.07 MiB/s | success（最新快照 1.125 GiB） | 2.049 s（2.552 s） | 562.23 MiB/s | 通过（18 文件 SHA-256 全树一致） |
| 文件（增量） | 1 GiB→+128 MiB | success | 1.792 s（2.071 s） | 仓库增至 1,208,154,645 B（1.125 GiB） | 按变更量 71.43 MiB/s | 同上 | 同上 | 同上 | 同上 |
| 文件（首次） | 10 GiB | success | 20.747 s（20.820 s） | 仓库 10,738,892,331 B（10.001 GiB） | 493.57 MiB/s | success（最新快照 11.000 GiB） | 16.241 s（16.277 s） | 693.55 MiB/s | 通过（176 文件 SHA-256 全树一致） |
| 文件（增量） | 10 GiB→+1 GiB | success | 3.113 s（3.590 s） | 仓库增至 11,813,028,038 B（11.002 GiB） | 按变更量 328.94 MiB/s | 同上 | 同上 | 同上 | 同上 |

补充：

- 逻辑产物 `codec=mysql-native`，文件名后缀 `.sql.zst`；物理产物 `codec=mysql-xbstream`，后缀 `.xbstream`，1 GiB 档产物约为表大小的 1.25 倍、10 GiB 档约为 0.76 倍（小档固定实例文件占比高，大档更接近数据页本身）。
- 文件首次备份 `dataAdded`：1 GiB 档 `1,073,796,992 B`、10 GiB 档 `10,737,948,604 B`（含 restic 树/索引元数据）；增量 `dataAdded` 分别为 `134,279,710 B` 与 `1,074,324,045 B`，仓库实际增长 `134,264,464 B` 与 `1,074,135,707 B`。随机新文件无可去重空间，仓库增长≈新增数据量；`filesUnmodified` 分别为 16 与 160，未改动文件没有被重新上传。
- 逻辑恢复报告为 `tables=1 rows=N digest=unchecked; the rows were written but not read back`（因请求 `verify=false`）；通过独立 `CHECKSUM TABLE` 补做了内容校验。
- 物理恢复后目标数据目录大小：1 GiB 档 `1,690,915,003 B（1.575 GiB）`，10 GiB 档 `14,726,815,285 B（13.715 GiB）`；副本 mysqld 均已停止。
- 文件恢复大小与源一致：1 GiB 档 `1,207,959,552 B（1.125 GiB，18 文件）`，10 GiB 档 `11,811,160,064 B（11.000 GiB，176 文件）`。

### 4.3 备份与恢复期间目录增量

`DMSX_DATA`、`DMSX_TMP` 是 dmsx 自身的数据目录与 `TMPDIR`；`run_dir` 是整个基准运行目录（源数据 + MySQL 数据目录 + 存储 + 恢复目标），用来核对单次临时总量。单位为字节，括号内为换算值。

| 档位 | 阶段 | DMSX_DATA 增量 / 最大单文件 | DMSX_TMP 峰值 | MySQL 数据目录增量 | 容器 /tmp、/var/tmp 峰值 | run_dir 峰值（增长） |
| --- | --- | --- | --- | --- | --- | --- |
| logical-1g | 备份 | +24,720 B / 111,272 B | 0 B | 0 B（2,622,855,711 B） | — | 3,730,688,912 B（3.474 GiB，+1.032 GiB） |
| logical-1g | 恢复 | +24,720 B / 156,592 B | 0 B | +1,447,034,880 B（+1.348 GiB） | — | 5,184,540,359 B（4.828 GiB） |
| logical-10g | 备份 | +115,360 B / 201,912 B | 0 B | 0 B（15,658,752,510 B） | — | 26,803,552,777 B（24.963 GiB，+10.38 GiB） |
| logical-10g | 恢复 | +45,320 B / 247,232 B | 0 B | +14,491,320,320 B（+13.497 GiB） | — | 41,294,918,417 B（38.459 GiB） |
| physical-1g | 备份 | +49,440 B / 135,992 B | 0 B | 未单独采样 | /tmp 0 B；/var/tmp 78 B | 4,423,527,394 B（4.120 GiB，+1.674 GiB） |
| physical-1g | 恢复 | +28,840 B / 164,832 B | 83 B | 未单独采样（恢复副本目录 1.575 GiB） | /tmp 0 B；/var/tmp 0 B | 6,779,503,289 B（6.314 GiB） |
| physical-10g | 备份 | +78,280 B / 164,832 B | 0 B | 未单独采样 | /tmp 0 B；/var/tmp 78 B | 26,492,980,073 B（24.674 GiB，+10.09 GiB） |
| physical-10g | 恢复 | +32,960 B / 197,792 B | 83 B | 未单独采样（恢复副本目录 13.715 GiB） | /tmp 0 B；/var/tmp 0 B | 41,233,213,124 B（38.401 GiB） |
| files-1g | 首次备份 | +28,861 B / 98,912 B | 0 B | — | — | 2,147,730,994 B（2.000 GiB） |
| files-1g | 增量备份 | +37,080 B / 144,232 B | 0 B | — | — | 2,416,295,338 B（2.250 GiB） |
| files-1g | 恢复 | +93,590 B / 164,832 B | 0 B | — | — | 3,624,348,480 B（3.375 GiB，+1.125 GiB） |
| files-10g | 首次备份 | +57,701 B / 127,752 B | 0 B | — | — | 21,476,475,253 B（20.002 GiB） |
| files-10g | 增量备份 | +41,200 B / 177,192 B | 0 B | — | — | 23,624,402,203 B（22.002 GiB） |
| files-10g | 恢复 | +699,705 B / 372,880 B | 0 B | — | — | 35,436,266,071 B（33.003 GiB，+11.001 GiB） |

结论：

- 所有阶段 `DMSX_TMP` 要么为 0 B，要么是物理恢复的 83 B；`DMSX_DATA` 最大增长不到 0.7 MiB；**dmsx 进程本身没有落完整中间文件**。逻辑备份的 MySQL 数据目录在备份期间增长 0 B。
- 目标存储用量与产物一致：逻辑 1.038× payload、物理 10 GiB 档 1.009× payload（1 GiB 档 1.674×）、文件仓库 1.0001× payload 加增量字节。
- 单次基准的临时数据峰值是逻辑 10 GiB 恢复阶段的 `41,294,918,417 B（38.46 GiB）`，其中包含源库数据目录（14.58 GiB）、备份产物（10.38 GiB）、恢复目标库（13.50 GiB）和 dmsx 元数据。全程低于 60 GiB 上限。
- 目标侧重：逻辑恢复把目标 MySQL 数据目录扩大约 1.35 倍 payload；物理恢复目标目录为 1.37 倍（10 GiB 档）到 1.58 倍（1 GiB 档）payload；文件恢复等于快照全量大小。规划恢复盘时需同时预留已有实例数据 + 恢复目标 +（同盘时）备份产物。

### 4.4 CPU 与内存峰值

dmsx 行为 `/usr/bin/time -l` 单进程统计（`real/user/sys` 为进程整个生命周期）；进程树峰值为 0.25 s 采样包含子进程；容器峰值来自 `docker stats`（100%=1 核）。文件场景不使用容器。

| 档位 | dmsx 生命周期 real / user / sys | dmsx max RSS | 备份峰值 RSS / CPU | 恢复峰值 RSS / CPU | 容器备份峰值 CPU / 内存 | 容器恢复峰值 CPU / 内存 |
| --- | --- | --- | --- | --- | --- | --- |
| logical-1g | 54.40 s / 34.36 s / 3.47 s | 94,224,384 B（89.9 MiB） | 89.3 MiB / 179.0% | 89.9 MiB / 160.0% | 78.19% / 1,560,146,870 B（1.453 GiB） | 97.04% / 1,564,441,837 B（1.457 GiB） |
| logical-10g | 537.39 s / 343.18 s / 33.78 s | 94,945,280 B（90.5 MiB） | 90.5 MiB / 178.0% | 89.6 MiB / 65.7% | 55.34% / 1,290,637,672 B（1.202 GiB） | 109.35% / 1,347,545,989 B（1.255 GiB） |
| physical-1g | 37.17 s / 8.01 s / 6.24 s | 89,980,928 B（85.8 MiB） | 78.6 MiB / 170.8% | 91.7 MiB / 114.5% | 195.19% / 1,688,995,889 B（1.573 GiB） | 152.83% / 2,156,073,582 B（2.008 GiB） |
| physical-10g | 92.39 s / 40.48 s / 38.79 s | 87,392,256 B（83.3 MiB） | 78.4 MiB / 171.1% | 89.1 MiB / 118.4% | 120.87% / 1,691,143,372 B（1.575 GiB） | 469.8% / 2,127,082,553 B（1.981 GiB） |
| files-1g | 11.47 s / 12.77 s / 2.10 s | 425,033,728 B（405.3 MiB） | 首次 436.4 MiB / 390.3%；增量 193.8 MiB / 81.8% | 226.9 MiB / 170.1% | — | — |
| files-10g | 48.66 s / 76.70 s / 19.35 s | 549,339,136 B（523.9 MiB） | 首次 555.0 MiB / 420.6%；增量 461.6 MiB / 392.1% | 244.5 MiB / 186.1% | — | — |

结论：

- 逻辑/物理：dmsx 自身内存很小，max RSS < 95 MB，进程树峰值 < 97 MB；容器 MySQL + xtrabackup 内存 1.2~2.2 GiB，与 `innodb-buffer-pool-size=1 GiB` 设置相符。物理备份/恢复的 CPU 峰值主要在容器侧（xtrabackup 与副本 mysqld，恢复 10 GiB 达 469.8% ≈ 4.7 核）。
- 文件：RSS 与 CPU 高峰来自 restic 子进程（10 GiB 首次备份 555 MiB / 420.6% ≈ 4.2 核）；deploy 时建议为文件任务留至少 1 GiB 内存和 4 核余量；大文件数量/并发下还会变化（未测）。
- 容器内存峰值包含 MySQL 服务本身；dmsx 进程内存应看 max RSS 列。

## 5. 容量规划结论

1. **备份策略按 RTO 选型**：逻辑恢复 10 GiB 需要约 6.8 分钟、按线性推算 1 TiB 约 11.6 小时，适合小库/跨版本迁移；需要小时级恢复 1 TiB 级别必须用物理备份（1 TiB 推算约 1.6 小时，10 GiB 实测 56.7 s）或文件备份（按目录规模）。
2. **备份窗口**：逻辑备份约 `7.4 GiB/min`（127 MiB/s），100 GiB 约 13.5 分钟；物理备份 10 GiB 档约 `18.2 GiB/min`（310 MiB/s），100 GiB 约 5.5 分钟。备份窗口越紧越应选物理；1 GiB 以下物理备份的固定开销（启动流、实例系统文件、校验副本等）占比明显。
3. **存储容量**：逻辑产物按 payload 的 `1.04` 倍预留；物理按 `1.01` 倍（大库）到 `1.7` 倍（约 1 GiB 小库）预留；文件仓库按首次全量 + 每次实际变更字节（随机数据无去重）预留，元数据开销实测 < 0.1%。恢复时目标实例需额外约 `1.35~1.37` 倍 payload（小档物理约 `1.58` 倍）的空间；若备份产物与恢复目标同盘，还要加上产物大小。
4. **dmsx 主机资源**：逻辑/物理任务每任务预留 1~2 核、256 MiB 内存即可（实测进程树 < 97 MiB，峰值 CPU ≤ 179%）；文件任务按每任务约 4~5 核、> 700 MiB 预留（实测进程树峰值 582 MiB、CPU 420.6%）；MySQL 实例侧按 buffer pool 1 GiB 实测容器峰值 1.2~2.2 GiB 预留。
5. **临时盘**：dmsx 自身不需要为备份/恢复预留大量临时盘（`DMSX_TMP` 全阶段 0~83 B，`DMSX_DATA` 增量 < 0.7 MiB）；需要的是目标恢复目录与存储卷容量，以及同盘时的合并峰值（本次最大 38.46 GiB 对应 10 GiB 源数据）。
6. **线性外推的边界**：100 GiB 与 1 TiB 数字只是按 10 GiB 吞吐外推，未实测；真实大库还可能受 binlog/redo、表数量、单表大小、目标 MySQL 参数、网络存储带宽与并发写入影响。容量规划落地前建议先用本机命令复测一个接近生产形态的档位。

## 6. 复现步骤

### 6.1 编译三棵工作树的二进制（不修改工作树）

在仓库根目录执行：

```sh
ROOT=$(pwd)
mkdir -p .local/bench/bin .local/bench/tmp .local/tmp .local/gocache
for spec in "0c9657ef:logical" "83c841ae:physical" "8a9eb9d8:files"; do
  sha=${spec%%:*}; name=${spec##*:}
  (cd .worktrees/feat-auto-20261214-$sha && \
    TMPDIR="$ROOT/.local/tmp" \
    GOCACHE="$ROOT/.local/gocache" \
    go build -o "$ROOT/.local/bench/bin/dmsx-$name" ./cmd/dmsx)
done
```

物理测试镜像（已有可跳过）：

```sh
docker build -t dmsx-e2e-physical-mysql-physical:latest \
  .worktrees/feat-auto-20261214-83c841ae/e2e/mysql-physical
```

### 6.2 一键跑档位

基准脚本 `.local/bench/bench.py`（Python 3 stdlib，未纳入版本控制，位于本机 `.local/bench/`）负责生成数据、启动独立容器、启动 dmsx、调用 API、采样、校验、清理 run 数据；每档结果与原始日志写入 `.local/bench/logs/<scenario>-<tier>/`，运行结束自动 `docker rm -f` 并删除 `.local/bench/run/<scenario>-<tier>`（`--keep` 可保留现场）。

```sh
cd "$(git rev-parse --show-toplevel)"
TMPDIR=$PWD/.local/tmp python3 .local/bench/bench.py --scenario logical  --tier 1g  --gib 1
TMPDIR=$PWD/.local/tmp python3 .local/bench/bench.py --scenario logical  --tier 10g --gib 10
TMPDIR=$PWD/.local/tmp python3 .local/bench/bench.py --scenario physical --tier 1g  --gib 1
TMPDIR=$PWD/.local/tmp python3 .local/bench/bench.py --scenario physical --tier 10g --gib 10
TMPDIR=$PWD/.local/tmp python3 .local/bench/bench.py --scenario files    --tier 1g  --gib 1
TMPDIR=$PWD/.local/tmp python3 .local/bench/bench.py --scenario files    --tier 10g --gib 10
python3 .local/bench/summarize.py   # 汇总全部 result.json
```

### 6.3 手工复现要点

若要脱离脚本手工执行，按以下口径即可得到同结构数据：

1. **逻辑/物理 MySQL 容器**：`docker run -d --init --name dmsx-bench-<scenario>-<tier> -p 127.0.0.1:<port>:3306 -e MYSQL_ROOT_PASSWORD=<test-password> -e MYSQL_DATABASE=bench -v <run>/mysql-data:/var/lib/mysql -v <run>/mysql-tmp:/benchtmp mysql:8.4 --skip-log-bin --server-id=1 --tmpdir=/benchtmp --innodb-flush-method=fsync --innodb-doublewrite=0 --innodb-redo-log-capacity=1073741824 --innodb-flush-log-at-trx-commit=2 --innodb-buffer-pool-size=1073741824`（物理档换镜像为 `dmsx-e2e-physical-mysql-physical:latest`，加 `--log-bin=binlog --binlog-format=ROW --gtid-mode=ON --enforce-gtid-consistency=ON`，设置 `DMSX_E2E_SSH_PUBKEY`，并挂载 SSH 端口及 `/restore`、`/var/tmp`、`/tmp`）。建表 `bench.bench_data(id BIGINT PK, payload VARBINARY(4096)) ENGINE=InnoDB`，用 `INSERT … WITH RECURSIVE + CONCAT(RANDOM_BYTES(1024)×4)` 按 32,768 行一批加载到目标行数。
2. **启动 dmsx**：`DMSX_ADDR=127.0.0.1:<api-port> DMSX_DATA=<run>/dmsx-data TMPDIR=<run>/dmsx-tmp .local/bench/bin/dmsx-<scenario>`；文件场景额外 `DMSX_RESTIC=<worktree>/dist/restic`。启动后 `POST /api/setup {"password":"<dmsx-password>"}`、`POST /api/session {"password":"<dmsx-password>"}`。
3. **配置**：逻辑/物理 `POST /api/databases`（host `127.0.0.1`、port、root、库 `bench`、物理附带 `ssh` 密钥）与 `POST /api/storages`（`{"name":"local","type":"LOCAL","settings":{"path":"<run>/storage"}}`），再 `POST /api/backups/configs`（逻辑 `method:"logical", databases:["bench"]`；物理 `method:"physical", physicalMode:"full"`；retention COUNT）。文件先确认 `GET /api/files/tool`，再 `POST /api/files/plans`（`paths` 为绝对源目录、`repositoryPassword`、retention COUNT 7）。
4. **触发与恢复**：`POST /api/backups/configs/<id>/run` 轮询 `/api/backups/runs`；逻辑恢复 `POST /api/backups/runs/<run-id>/restore`，body 含目标 host/port/root/密码、`database:"bench_restored"`、`verify:false`；物理恢复 body 含 `host:"127.0.0.1", port:3307, dataDir:"/restore/qa", verify:true, ssh:{...}`。文件 `POST /api/files/plans/<id>/run` 轮询 `/api/files/snapshots`，恢复 `POST /api/files/snapshots/<snapshot-id>/restore {"target":"<run>/restored","verify":true}`。
5. **校验**：逻辑在 MySQL 容器执行 `CHECKSUM TABLE bench.bench_data, bench_restored.bench_data` 与 `SELECT COUNT(*), SUM(LENGTH(payload))`；物理核对恢复报告中 `bench.bench_data rows=<N> checksum=<基线>` 并确认副本 mysqld 停止；文件对源目录与 `restored + 源绝对路径` 做全树 SHA-256 比对。

## 7. 原始日志与证据路径

所有日志保留在本机外置盘（未提交，`.local/` 已排除）：

```
.local/bench/logs/
  logical-1g/   logical-10g/
  physical-1g/  physical-10g/
  files-1g/     files-10g/
```

每档关键文件：

| 文件 | 内容 |
| --- | --- |
| `result.json` | 汇总后的全部数值（源数据、耗时、产物、校验、采样峰值） |
| `bench.log` | 脚本运行日志（容器参数、加载进度、耗时、`/usr/bin/time -l`） |
| `dmsx.log` | dmsx 服务日志 |
| `dmsx-time-l.txt` | `/usr/bin/time -l` 原始输出（real/user/sys/max RSS） |
| `backup-run.json` / `restore-run.json`（逻辑/物理） | dmsx API 的备份/恢复记录原始 JSON |
| `config.json` | 备份配置 API 返回 |
| `backup-samples.csv`、`restore-samples.csv`、`*-container-samples.csv` | 0.25 s 目录采样与 1 s 容器采样原始数据 |
| `logical-verify.txt` / `physical-verify.txt` | 恢复校验原始输出（行数/checksum/报告） |
| `file-plan.json`、`snapshot-initial.json`、`snapshot-incremental.json`、`restore.json`、`file-verify.txt`（文件场景） | 文件计划、两次快照、恢复记录与 SHA-256 比对结果 |

脚本与日志均为测量证据，不属于产品交付文件。

## 8. 未覆盖项与清理记录

- **未覆盖 100 GiB / 1 TiB 档位**：本次按任务要求只实测 1 GiB 与 10 GiB；单次临时总量上限 60 GiB，10 GiB 源恢复峰值已达 38.46 GiB。表中 100 GiB/1 TiB 数字全部是外推，已在表头标注。
- **未覆盖远端对象存储**（S3 等网络目标）与跨机网络恢复，所有测量都是本机外置 SSD 本地存储。
- **未覆盖并发业务写入**下的备份耗时与一致性影响，也未覆盖小文件（数百万文件）与文件被原地修改的增量场景；文件增量只测了新增随机文件。
- **未覆盖其他数据库引擎/版本**：只测 MySQL 8.4.13；MariaDB、PostgreSQL、MySQL 5.7/8.0 未测。
- **无失败档位**：六个正式档位全部成功；中途 128 MiB 冒烟仅用于验证脚本，发现并修复了物理恢复副本 mysqld 僵尸进程（容器加 `--init`）和文件分配大小统计两处测试脚本问题，不计入正式结果。
- **清理记录**：脚本运行结束已自动删除 `.local/bench/run/` 下全部源数据、MySQL 数据目录、备份产物与恢复目录，并 `docker rm -f` 删除测试容器；当前仅保留 `.local/bench/logs/` 原始日志、`.local/bench/bin/` 二进制与本文档。整个测量过程未写机器内置盘，未改产品代码，未提交到 `main`，未推送，未开 PR。
