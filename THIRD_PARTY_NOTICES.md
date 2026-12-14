# dmsx 第三方组件声明

生成日期：2026-12-15

本文件列出 dmsx 分发物中包含、内嵌或运行时调用的第三方组件，以及各自的版本、许可证、来源地址和使用形式。

适用范围：

- 独立发行二进制 `dist/dmsx`（Go 单进程，内嵌 React 控制台构建产物 `internal/server/ui/`）
- 随包分发的 `dist/gh-ost` 与 `dist/restic`
- `scripts/package.sh` 打包时内嵌的 `gh-ost` 与 `restic`
- 可选的容器镜像（仓库根目录 `Dockerfile`）及其预装客户端工具
- dmsx 运行时通过 `exec` 或 SSH 在 dmsx 主机 / 数据库主机上调用的外部工具

核对基线说明：2026-12-15 的仓库当前状态。本声明覆盖独立发行二进制、内嵌与随包分发的 `gh-ost` / `restic`、容器镜像，以及多库作用域、DDL 闸门与回滚、归档三段式、文件流式备份、MySQL 物理备份、部署加固、告警限制、MongoDB 驱动统计等功能的全部组件；由 MongoDB 驱动统计引入的 4 个 Go 模块单独列在 1.1 节。

## 核对方法

1. **Go 依赖**：对 `./cmd/dmsx` 在 `darwin/arm64`、`darwin/amd64`、`linux/amd64`、`linux/arm64` 四个目标平台执行 `go list -deps`，取真正可达的模块（排除 `dmsx` 自身；共 76 个外部模块）。许可证逐条读取 Go 模块缓存 `$GOMODCACHE/<module>@<version>/LICENSE*` / `COPYING` 实际文件确认。MongoDB 驱动统计另引入 4 个进入二进制的模块，列入 1.1 节。
2. **前端依赖**：按 `web/package-lock.json` 在 `.local/` 副本中执行 `npm ci`，逐包读取 `node_modules/<package>/package.json` 的 `license` 字段确认。锁文件中 91 个包只有 3 个 `prod` 包进入构建产物，其余均在构建期使用。
3. **内嵌工具**：版本与校验方式取自 `scripts/package.sh`；许可证读取上游对应版本的官方 `LICENSE` 文件。
4. **运行时外部工具**：许可证逐条读取上游官方仓库的 `LICENSE` / `COPYING` / `README` 或官方许可页面确认。
5. 无法从上述实际来源核实的项在文中明确标注“未核实”。

---

## 1. 进入二进制的 Go 依赖（当前可构建范围）

许可证结论来自模块缓存中的实际许可证文件，无 GPL/AGPL 组件；唯一使用 MPL-2.0 的模块是 `github.com/go-sql-driver/mysql`。

| 名称 | 版本 | 许可证 | 来源地址 | 使用形式 |
| --- | --- | --- | --- | --- |
| `filippo.io/edwards25519` | v1.2.0 | BSD-3-Clause | <https://pkg.go.dev/filippo.io/edwards25519@v1.2.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/andybalholm/brotli` | v1.2.0 | MIT | <https://pkg.go.dev/github.com/andybalholm/brotli@v1.2.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/aws/aws-sdk-go-v2` | v1.47.8 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/aws-sdk-go-v2@v1.47.8> | 内嵌进二进制（S3 兼容对象存储客户端） |
| `github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream` | v1.7.26 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream@v1.7.26> | 内嵌进二进制（Go 静态链接） |
| `github.com/aws/aws-sdk-go-v2/credentials` | v1.20.16 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/credentials@v1.20.16> | 内嵌进二进制（S3 兼容对象存储客户端） |
| `github.com/aws/aws-sdk-go-v2/feature/s3/manager` | v1.23.22 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/feature/s3/manager@v1.23.22> | 内嵌进二进制（S3 兼容对象存储客户端） |
| `github.com/aws/aws-sdk-go-v2/internal/configsources` | v1.5.11 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/internal/configsources@v1.5.11> | 内嵌进二进制（Go 静态链接） |
| `github.com/aws/aws-sdk-go-v2/internal/endpoints/v2` | v2.8.11 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/internal/endpoints/v2@v2.8.11> | 内嵌进二进制（Go 静态链接） |
| `github.com/aws/aws-sdk-go-v2/internal/v4a` | v1.5.11 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/internal/v4a@v1.5.11> | 内嵌进二进制（Go 静态链接） |
| `github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding` | v1.13.24 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding@v1.13.24> | 内嵌进二进制（Go 静态链接） |
| `github.com/aws/aws-sdk-go-v2/service/internal/checksum` | v1.11.12 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/internal/checksum@v1.11.12> | 内嵌进二进制（Go 静态链接） |
| `github.com/aws/aws-sdk-go-v2/service/internal/presigned-url` | v1.14.11 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/internal/presigned-url@v1.14.11> | 内嵌进二进制（Go 静态链接） |
| `github.com/aws/aws-sdk-go-v2/service/internal/s3shared` | v1.20.11 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/internal/s3shared@v1.20.11> | 内嵌进二进制（Go 静态链接） |
| `github.com/aws/aws-sdk-go-v2/service/s3` | v1.114.9 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/s3@v1.114.9> | 内嵌进二进制（S3 兼容对象存储客户端） |
| `github.com/aws/smithy-go` | v1.28.8 | Apache-2.0 | <https://pkg.go.dev/github.com/aws/smithy-go@v1.28.8> | 内嵌进二进制（Go 静态链接） |
| `github.com/cespare/xxhash/v2` | v2.3.0 | MIT | <https://pkg.go.dev/github.com/cespare/xxhash/v2@v2.3.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/coder/websocket` | v1.8.15 | ISC | <https://pkg.go.dev/github.com/coder/websocket@v1.8.15> | 内嵌进二进制（控制台 WebSocket） |
| `github.com/duckdb/duckdb-go-bindings/darwin-amd64` | v0.1.21 | MIT | <https://pkg.go.dev/github.com/duckdb/duckdb-go-bindings/darwin-amd64@v0.1.21> | 内嵌进二进制（对应平台 DuckDB 绑定） |
| `github.com/duckdb/duckdb-go-bindings/darwin-arm64` | v0.1.21 | MIT | <https://pkg.go.dev/github.com/duckdb/duckdb-go-bindings/darwin-arm64@v0.1.21> | 内嵌进二进制（对应平台 DuckDB 绑定） |
| `github.com/duckdb/duckdb-go-bindings/linux-amd64` | v0.1.21 | MIT | <https://pkg.go.dev/github.com/duckdb/duckdb-go-bindings/linux-amd64@v0.1.21> | 内嵌进二进制（对应平台 DuckDB 绑定） |
| `github.com/duckdb/duckdb-go-bindings/linux-arm64` | v0.1.21 | MIT | <https://pkg.go.dev/github.com/duckdb/duckdb-go-bindings/linux-arm64@v0.1.21> | 内嵌进二进制（对应平台 DuckDB 绑定） |
| `github.com/dustin/go-humanize` | v1.1.0 | MIT | <https://pkg.go.dev/github.com/dustin/go-humanize@v1.1.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/gabriel-vasile/mimetype` | v1.4.12 | MIT | <https://pkg.go.dev/github.com/gabriel-vasile/mimetype@v1.4.12> | 内嵌进二进制（Go 静态链接） |
| `github.com/geoffgarside/ber` | v1.1.0 | BSD-3-Clause | <https://pkg.go.dev/github.com/geoffgarside/ber@v1.1.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/gin-contrib/sse` | v1.1.0 | MIT | <https://pkg.go.dev/github.com/gin-contrib/sse@v1.1.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/gin-gonic/gin` | v1.12.0 | MIT | <https://pkg.go.dev/github.com/gin-gonic/gin@v1.12.0> | 内嵌进二进制（控制台 HTTP 服务） |
| `github.com/go-playground/locales` | v0.14.1 | MIT | <https://pkg.go.dev/github.com/go-playground/locales@v0.14.1> | 内嵌进二进制（Go 静态链接） |
| `github.com/go-playground/universal-translator` | v0.18.1 | MIT | <https://pkg.go.dev/github.com/go-playground/universal-translator@v0.18.1> | 内嵌进二进制（Go 静态链接） |
| `github.com/go-playground/validator/v10` | v10.30.1 | MIT | <https://pkg.go.dev/github.com/go-playground/validator/v10@v10.30.1> | 内嵌进二进制（Go 静态链接） |
| `github.com/go-sql-driver/mysql` | v1.10.1 | MPL-2.0 | <https://pkg.go.dev/github.com/go-sql-driver/mysql@v1.10.1> | 内嵌进二进制（MySQL 协议驱动） |
| `github.com/go-viper/mapstructure/v2` | v2.5.0 | MIT | <https://pkg.go.dev/github.com/go-viper/mapstructure/v2@v2.5.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/goccy/go-yaml` | v1.19.2 | MIT | <https://pkg.go.dev/github.com/goccy/go-yaml@v1.19.2> | 内嵌进二进制（Go 静态链接） |
| `github.com/google/uuid` | v1.6.0 | BSD-3-Clause | <https://pkg.go.dev/github.com/google/uuid@v1.6.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/hirochachacha/go-smb2` | v1.1.0 | BSD-2-Clause | <https://pkg.go.dev/github.com/hirochachacha/go-smb2@v1.1.0> | 内嵌进二进制（SMB 存储客户端） |
| `github.com/jlaffaye/ftp` | v0.2.4 | ISC | <https://pkg.go.dev/github.com/jlaffaye/ftp@v0.2.4> | 内嵌进二进制（FTP 存储客户端） |
| `github.com/klauspost/compress` | v1.20.3 | BSD-3-Clause（模块 LICENSE 另按目录声明 Apache-2.0 与 MIT；dmsx 使用的包在主声明下） | <https://pkg.go.dev/github.com/klauspost/compress@v1.20.3> | 内嵌进二进制（zstd/gzip/flate 压缩） |
| `github.com/klauspost/cpuid/v2` | v2.4.0 | MIT | <https://pkg.go.dev/github.com/klauspost/cpuid/v2@v2.4.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/klauspost/crc32` | v1.3.0 | BSD-3-Clause | <https://pkg.go.dev/github.com/klauspost/crc32@v1.3.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/kr/fs` | v0.1.0 | BSD-3-Clause | <https://pkg.go.dev/github.com/kr/fs@v0.1.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/leodido/go-urn` | v1.4.0 | MIT | <https://pkg.go.dev/github.com/leodido/go-urn@v1.4.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/marcboeker/go-duckdb/mapping` | v0.0.21 | MIT | <https://pkg.go.dev/github.com/marcboeker/go-duckdb/mapping@v0.0.21> | 内嵌进二进制（冷查询 DuckDB 类型映射） |
| `github.com/marcboeker/go-duckdb/v2` | v2.4.3 | MIT | <https://pkg.go.dev/github.com/marcboeker/go-duckdb/v2@v2.4.3> | 内嵌进二进制（冷查询 DuckDB 引擎绑定） |
| `github.com/mattn/go-isatty` | v0.0.24 | MIT | <https://pkg.go.dev/github.com/mattn/go-isatty@v0.0.24> | 内嵌进二进制（Go 静态链接） |
| `github.com/minio/crc64nvme` | v1.1.1 | Apache-2.0 | <https://pkg.go.dev/github.com/minio/crc64nvme@v1.1.1> | 内嵌进二进制（Go 静态链接） |
| `github.com/minio/md5-simd` | v1.1.2 | Apache-2.0 AND BSD-3-Clause（含 LICENSE.Golang 标注的 Go 派生代码） | <https://pkg.go.dev/github.com/minio/md5-simd@v1.1.2> | 内嵌进二进制（Go 静态链接） |
| `github.com/minio/minio-go/v7` | v7.4.1 | Apache-2.0 | <https://pkg.go.dev/github.com/minio/minio-go/v7@v7.4.1> | 内嵌进二进制（对象存储客户端） |
| `github.com/ncruces/go-strftime` | v1.1.0 | MIT | <https://pkg.go.dev/github.com/ncruces/go-strftime@v1.1.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/parquet-go/bitpack` | v1.0.0 | Apache-2.0 | <https://pkg.go.dev/github.com/parquet-go/bitpack@v1.0.0> | 内嵌进二进制（归档 Parquet 读写） |
| `github.com/parquet-go/jsonlite` | v1.0.0 | MIT | <https://pkg.go.dev/github.com/parquet-go/jsonlite@v1.0.0> | 内嵌进二进制（归档 Parquet 读写） |
| `github.com/parquet-go/parquet-go` | v0.32.0 | Apache-2.0 | <https://pkg.go.dev/github.com/parquet-go/parquet-go@v0.32.0> | 内嵌进二进制（归档 Parquet 读写） |
| `github.com/pelletier/go-toml/v2` | v2.4.3 | MIT | <https://pkg.go.dev/github.com/pelletier/go-toml/v2@v2.4.3> | 内嵌进二进制（Go 静态链接） |
| `github.com/philhofer/fwd` | v1.2.0 | MIT | <https://pkg.go.dev/github.com/philhofer/fwd@v1.2.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/pierrec/lz4/v4` | v4.1.22 | BSD-3-Clause | <https://pkg.go.dev/github.com/pierrec/lz4/v4@v4.1.22> | 内嵌进二进制（Go 静态链接） |
| `github.com/pkg/sftp` | v1.13.12 | BSD-2-Clause | <https://pkg.go.dev/github.com/pkg/sftp@v1.13.12> | 内嵌进二进制（SFTP 存储客户端） |
| `github.com/quic-go/qpack` | v0.6.0 | MIT | <https://pkg.go.dev/github.com/quic-go/qpack@v0.6.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/quic-go/quic-go` | v0.59.0 | MIT | <https://pkg.go.dev/github.com/quic-go/quic-go@v0.59.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/remyoudompheng/bigfft` | v0.0.0-20230129092748-24d4a6f8daec | BSD-3-Clause | <https://pkg.go.dev/github.com/remyoudompheng/bigfft@v0.0.0-20230129092748-24d4a6f8daec> | 内嵌进二进制（Go 静态链接） |
| `github.com/robfig/cron/v3` | v3.0.1 | MIT | <https://pkg.go.dev/github.com/robfig/cron/v3@v3.0.1> | 内嵌进二进制（调度） |
| `github.com/rs/xid` | v1.6.0 | MIT | <https://pkg.go.dev/github.com/rs/xid@v1.6.0> | 内嵌进二进制（Go 静态链接） |
| `github.com/tinylib/msgp` | v1.6.4 | MIT | <https://pkg.go.dev/github.com/tinylib/msgp@v1.6.4> | 内嵌进二进制（Go 静态链接） |
| `github.com/twpayne/go-geom` | v1.6.1 | BSD-2-Clause | <https://pkg.go.dev/github.com/twpayne/go-geom@v1.6.1> | 内嵌进二进制（Go 静态链接） |
| `github.com/ugorji/go/codec` | v1.3.1 | MIT | <https://pkg.go.dev/github.com/ugorji/go/codec@v1.3.1> | 内嵌进二进制（Go 静态链接） |
| `github.com/zeebo/xxh3` | v1.1.0 | BSD-2-Clause | <https://pkg.go.dev/github.com/zeebo/xxh3@v1.1.0> | 内嵌进二进制（Go 静态链接） |
| `go.mongodb.org/mongo-driver/v2` | v2.5.0 | Apache-2.0 | <https://pkg.go.dev/go.mongodb.org/mongo-driver/v2@v2.5.0> | 内嵌进二进制（BSON 编解码与 MongoDB 驱动统计） |
| `go.yaml.in/yaml/v3` | v3.0.5 | MIT OR Apache-2.0（按文件划分的双许可声明） | <https://pkg.go.dev/go.yaml.in/yaml/v3@v3.0.5> | 内嵌进二进制（Go 静态链接） |
| `golang.org/x/crypto` | v0.58.0 | BSD-3-Clause | <https://pkg.go.dev/golang.org/x/crypto@v0.58.0> | 内嵌进二进制（Go 静态链接） |
| `golang.org/x/net` | v0.61.0 | BSD-3-Clause | <https://pkg.go.dev/golang.org/x/net@v0.61.0> | 内嵌进二进制（Go 静态链接） |
| `golang.org/x/sys` | v0.49.0 | BSD-3-Clause | <https://pkg.go.dev/golang.org/x/sys@v0.49.0> | 内嵌进二进制（Go 静态链接） |
| `golang.org/x/term` | v0.47.0 | BSD-3-Clause | <https://pkg.go.dev/golang.org/x/term@v0.47.0> | 内嵌进二进制（Go 静态链接） |
| `golang.org/x/text` | v0.43.0 | BSD-3-Clause | <https://pkg.go.dev/golang.org/x/text@v0.43.0> | 内嵌进二进制（Go 静态链接） |
| `google.golang.org/protobuf` | v1.36.12 | BSD-3-Clause | <https://pkg.go.dev/google.golang.org/protobuf@v1.36.12> | 内嵌进二进制（Go 静态链接） |
| `gopkg.in/ini.v1` | v1.67.3 | Apache-2.0 | <https://pkg.go.dev/gopkg.in/ini.v1@v1.67.3> | 内嵌进二进制（Go 静态链接） |
| `modernc.org/libc` | v1.80.1 | BSD-3-Clause（另附 LICENSE-3RD-PARTY.md，含 musl libc 等声明） | <https://pkg.go.dev/modernc.org/libc@v1.80.1> | 内嵌进二进制（元数据库 SQLite 驱动依赖） |
| `modernc.org/mathutil` | v1.7.1 | BSD-3-Clause | <https://pkg.go.dev/modernc.org/mathutil@v1.7.1> | 内嵌进二进制（元数据库 SQLite 驱动依赖） |
| `modernc.org/memory` | v1.12.1 | BSD-3-Clause（另含 LICENSE-GO / LICENSE-MMAP-GO 等 BSD-3-Clause 声明） | <https://pkg.go.dev/modernc.org/memory@v1.12.1> | 内嵌进二进制（元数据库 SQLite 驱动依赖） |
| `modernc.org/sqlite` | v1.62.0 | BSD-3-Clause（含 SQLite Public Domain；另附 LICENSE-3RD-PARTY.md 等声明） | <https://pkg.go.dev/modernc.org/sqlite@v1.62.0> | 内嵌进二进制（元数据库 SQLite 驱动） |

注：`go.mod` 中还有若干仅出现在测试或未达 `./cmd/dmsx` 的间接模块（例如 `github.com/bytedance/sonic`、`github.com/goccy/go-json`、`github.com/modern-go/*` 等），未进入二进制，因此未列入上表。

### 1.1 MongoDB 驱动统计新增的 Go 依赖

`internal/engine/mongo_stats.go` 直接导入 `go.mongodb.org/mongo-driver/v2/mongo` 与 `.../mongo/options`，以下 4 个模块因此进入二进制。许可证已按模块缓存实际文件核对：

| 名称 | 版本 | 许可证 | 来源地址 | 使用形式 |
| --- | --- | --- | --- | --- |
| `github.com/xdg-go/scram` | v1.2.0 | Apache-2.0 | <https://pkg.go.dev/github.com/xdg-go/scram@v1.2.0> | 内嵌进二进制（MongoDB 认证） |
| `github.com/xdg-go/stringprep` | v1.0.4 | Apache-2.0 | <https://pkg.go.dev/github.com/xdg-go/stringprep@v1.0.4> | 内嵌进二进制（MongoDB 认证） |
| `github.com/youmark/pkcs8` | v0.0.0-20240726163527-a2c0da244d78 | MIT | <https://pkg.go.dev/github.com/youmark/pkcs8@v0.0.0-20240726163527-a2c0da244d78> | 内嵌进二进制（MongoDB TLS 认证） |
| `golang.org/x/sync` | v0.24.0 | BSD-3-Clause | <https://pkg.go.dev/golang.org/x/sync@v0.24.0> | 内嵌进二进制（并发辅助） |

---

## 2. 前端依赖（web/package.json 与 web/package-lock.json）

### 2.1 进入控制台构建产物的运行时依赖

以下 3 个包被 Vite 打包进 `internal/server/ui/assets/`（再内嵌进 `dist/dmsx` 的 React 控制台）。许可证读取自实际安装的 `node_modules/<pkg>/package.json` 的 `license` 字段。

| 名称 | 版本 | 许可证 | 来源地址 | 使用形式 |
| --- | --- | --- | --- | --- |
| `react` | 19.3.1 | MIT | <https://www.npmjs.com/package/react/v/19.3.1> | 打包进内嵌控制台 JS bundle |
| `react-dom` | 19.3.1 | MIT | <https://www.npmjs.com/package/react-dom/v/19.3.1> | 打包进内嵌控制台 JS bundle |
| `scheduler` | 0.28.0 | MIT | <https://www.npmjs.com/package/scheduler/v/0.28.0> | 打包进内嵌控制台 JS bundle（react-dom 传递依赖） |

### 2.2 仅开发/构建期依赖（不进入发行产物）

`web/package-lock.json` 共 91 个包，其中 `prod` 仅上述 3 个，其余 88 个均为 `dev` 依赖。直接声明并实际读取 `node_modules` 许可证字段的包如下（其余传递构建依赖同样不进入产物，归属 `dev`）：

| 名称 | 版本 | 许可证 | 来源地址 | 使用形式 |
| --- | --- | --- | --- | --- |
| `vite` | 8.3.6 | MIT | <https://www.npmjs.com/package/vite/v/8.3.6> | 仅开发依赖（构建工具，不进入产物） |
| `@vitejs/plugin-react` | 6.2.1 | MIT | <https://www.npmjs.com/package/@vitejs/plugin-react/v/6.2.1> | 仅开发依赖（构建插件，不进入产物） |
| `typescript` | 7.0.2 | Apache-2.0 | <https://www.npmjs.com/package/typescript/v/7.0.2> | 仅开发依赖（类型检查/编译，不进入产物） |
| `oxlint` | 1.92.0 | MIT | <https://www.npmjs.com/package/oxlint/v/1.92.0> | 仅开发依赖（lint，不进入产物） |
| `@types/node` | 24.19.2 | MIT | <https://www.npmjs.com/package/@types/node/v/24.19.2> | 仅开发依赖（类型定义，不进入产物） |
| `@types/react` | 19.3.0 | MIT | <https://www.npmjs.com/package/@types/react/v/19.3.0> | 仅开发依赖（类型定义，不进入产物） |
| `@types/react-dom` | 19.3.0 | MIT | <https://www.npmjs.com/package/@types/react-dom/v/19.3.0> | 仅开发依赖（类型定义，不进入产物） |

### 2.3 控制台运行时加载的外部字体

| 名称 | 版本 | 许可证 | 来源地址 | 使用形式 |
| --- | --- | --- | --- | --- |
| Inter（Google Fonts） | 未固定（由 Google Fonts CSS 下发，未核实具体字体文件版本） | SIL Open Font License 1.1 | <https://github.com/rsms/inter/blob/master/LICENSE.txt> | 运行时由浏览器从 `fonts.googleapis.com` 加载（未打包进 dmsx 产物） |

控制台 `web/index.html` 通过 `<link href="https://fonts.googleapis.com/css2?family=Inter...">` 引用；断网/内网部署时浏览器不加载该字体，或需自行改为本地托管并遵守 SIL OFL 1.1。

---

## 3. 内嵌进发行二进制的独立工具（随包分发）

独立发行版由 `scripts/package.sh` 从官方 GitHub Release 下载并校验 `SHA256SUMS` 后，将二进制通过 Go `embed` 编进 `dist/dmsx`，同时在 `dist/` 保留一份独立文件。容器镜像只内嵌 `gh-ost`（镜像构建时下载），`restic` 用 `apt` 安装（见上表与第 4 节）。以下版本为脚本默认值。

| 名称 | 版本 | 许可证 | 来源地址 | 使用形式 |
| --- | --- | --- | --- | --- |
| `gh-ost` | v1.1.11 | MIT | <https://github.com/github/gh-ost>（许可证：<https://github.com/github/gh-ost/blob/v1.1.11/LICENSE>） | 内嵌进 `dist/dmsx`（`ghostembed`；运行时解包到 `<DMSX_DATA>/.staging/tools/` 执行），同时随包分发 `dist/gh-ost`；在线 DDL 使用 |
| `restic` | 0.20.0 | BSD-2-Clause | <https://github.com/restic/restic>（许可证：<https://github.com/restic/restic/blob/v0.20.0/LICENSE>） | 独立发行二进制内嵌 `restic`（`resticembed`；运行时解包到 `<DMSX_DATA>/.staging/tools/` 执行），同时随包分发 `dist/restic`；文件快照/校验/恢复使用。容器镜像例外：镜像用 `apt` 安装 Debian 的 `restic` 包，不内嵌二进制 |

补充说明：

- `scripts/package.sh` 的下载资产与校验：`gh-ost-<os>-<arch>.tar.gz`（`GHOST_VERSION` 默认 `v1.1.11`）与 `restic_<os>_<arch>.bz2`（`RESTIC_VERSION` 默认 `0.20.0`），均通过上游 Release 的 `SHA256SUMS` 校验。
- 没有内嵌二进制时，dmsx 也会在 `DMSX_GH_OST` / `DMSX_RESTIC` 指定路径、可执行文件同目录或 `PATH` 中查找同名工具，此时使用的是部署环境自行安装的同一上游软件的副本，许可证同上。

---

## 4. 可选工具与运行时调用的外部客户端工具

这些工具不由 dmsx 内嵌；除容器镜像中预装的客户端外，均需部署环境自行安装。dmsx 通过独立子进程调用它们（`exec.Command` / 远程 shell），读取或写入其标准输入输出管道。

| 名称（命令） | 版本 | 许可证 | 来源地址 | 使用形式 |
| --- | --- | --- | --- | --- |
| Percona XtraBackup（`xtrabackup`） | 未固定（运行时探测，需与 MySQL 服务器系列匹配） | GPL-2.0 | <https://github.com/percona/percona-xtrabackup>（8.4 分支 `LICENSE` 为 MySQL 8.4 Community GPLv2 许可手册；README 声明 GPLv2） | 可选：MySQL 物理备份时在数据库主机运行时调用（`--stream=xbstream`）；不内嵌、不随包分发 |
| Percona Toolkit（`pt-online-schema-change`） | 未固定（参考文档为 3.7.2，需单独安装） | GPL-2.0（官方文档同时给出 Perl Artistic License 作为可选许可；仓库 `COPYING` 与 README 声明 GPLv2） | <https://github.com/percona/percona-toolkit>（`COPYING`：<https://github.com/percona/percona-toolkit/blob/3.x/COPYING>） | 可选：在线 DDL 的备选工具，运行时调用；不内嵌、不随包分发 |
| MySQL 客户端（`mysql`、`mysqldump`） | 未固定（随部署环境或发行版安装版本） | GPL-2.0（含附加权限；`libmysqlclient` 另适用 Universal FOSS Exception 1.0） | <https://github.com/mysql/mysql-server>（8.4 分支 `LICENSE`） | 运行时调用，仅两处：计划切到 `dumpTool: client` 备用模式时做逻辑备份/恢复（`mysqldump` / `mysql`）；MySQL 物理备份在数据库主机上做远程辅助查询（`mysql`）。默认逻辑备份/恢复走 dmsx 自研协议实现，不调用客户端 |
| MariaDB 客户端（`mariadb`、`mariadb-dump`） | 未固定（如 Debian `default-mysql-client` 提供的版本） | GPL-2.0 | <https://github.com/MariaDB/server>（11.4 分支 `COPYING`） | 运行时调用：仅在计划切到 `dumpTool: client` 备用模式时做逻辑备份/恢复（`mariadb-dump` / `mariadb`）；容器镜像的 `default-mysql-client` 实际装入此客户端 |
| PostgreSQL 客户端工具（`psql`、`pg_dump`、`pg_restore`、`pg_basebackup`、`pg_receivewal`） | 未固定（随部署环境或发行版安装版本，如 Debian `postgresql-client`） | PostgreSQL License | <https://www.postgresql.org/about/licence/>（源码：<https://github.com/postgres/postgres>） | 运行时调用：PG 逻辑备份/恢复、查询/探活、物理 base backup、WAL 接收 |
| MongoDB Database Tools（`mongodump`、`mongorestore`） | 未固定（容器镜像从 `mongo:8` 复制） | Apache-2.0 | <https://github.com/mongodb/mongo-tools>（`LICENSE`） | 运行时调用：MongoDB 备份/恢复/探活 |
| MongoDB Shell（`mongosh`） | 未固定（容器镜像从 `mongo:8` 复制） | Apache-2.0 | <https://github.com/mongodb-js/mongosh>（`LICENSE`） | 运行时调用：MongoDB 探活/校验/创建备份账号脚本 |
| rclone（`rclone`） | 未固定（需单独安装） | MIT | <https://github.com/rclone/rclone>（`COPYING`） | 可选：`rclone` 存储后端，运行时调用 `rcat` / `cat` / `deletefile` / `lsf` |

容器镜像补充说明（仓库根目录 `Dockerfile`）：运行时镜像基于 Debian `bookworm-slim`，通过 `apt` 安装 `ca-certificates`、`tzdata`、`default-mysql-client`、`postgresql-client`、`restic`、`libgssapi-krb5-2`、`libgcc-s1`，并从 `mongo:8` 镜像复制 `mongodump`、`mongorestore`、`mongosh`。其中 `restic` 是 Debian 包（镜像构建不带 `resticembed`），不是内嵌二进制；`gh-ost` 来自镜像构建时下载并编进 `dmsx` 的发布包，同时在 `/usr/local/bin/gh-ost` 放了一份。**除上表已核实的客户端工具外，镜像基础系统及 apt 传递依赖包的逐包许可证未核实**；若要分发容器镜像，应在实际镜像上生成 SBOM 并核对各发行版包的版权与许可证文件。

---

## 5. 需要用户注意的合规点

> 以下为工程侧合规提示，不构成法律意见；正式对外分发前建议由用户或法务确认最终方案。

1. **GPL-2.0 组件（不进入 dmsx 自身二进制，但分发它们时产生义务）**
   - 属于 GPL-2.0 的组件：`Percona XtraBackup`（`xtrabackup`）、`Percona Toolkit`（`pt-online-schema-change`）、MySQL 客户端（`mysql` / `mysqldump`）、MariaDB 客户端（`mariadb` / `mariadb-dump`）。
   - dmsx 对这些工具的使用方式是**独立进程调用**（`exec.Command` 或通过 SSH 在数据库主机执行，经由标准输入输出通信），没有把它们的源码链接进 `dist/dmsx`，也没有在 `dist/dmsx` 中夹带它们的二进制。
   - 因此，仅“随 dmsx 调用系统已安装的 GPL 工具”通常属于独立程序聚合，不会因为调用本身要求 dmsx 自身改成 GPL；但如果把 GPL 工具**打包进同一个发行包或容器镜像**，则针对这些 GPL 二进制必须履行 GPLv2 义务：随附许可证与版权声明、提供对应源码（或有效期不少于三年的书面源码提供许诺）、不得附加额外限制；若修改了它们，修改部分也须按 GPLv2 提供。
   - `pt-online-schema-change` 所在的 Percona Toolkit 官方文档同时提到可按 Perl Artistic License 许可；如果希望规避 GPL 义务，需要与用户确认实际分发的版本与适用许可。
   - `gh-ost`（MIT）和 `restic`（BSD-2-Clause）是宽松许可，内嵌与随包分发不产生 copyleft 传导。

2. **MPL-2.0 组件（`github.com/go-sql-driver/mysql` v1.10.1）**
   - 该模块以 MPL-2.0 许可并静态链接进 `dist/dmsx`。MPL-2.0 是**文件级弱 copyleft**：可以与其他许可证（包括闭源/专有代码）组合分发，但必须保留其许可证与版权声明，并让接收方能够获得 MPL 覆盖文件的源代码（包括对 MPL 文件所做的修改）；修改过的 MPL 文件仍须以 MPL-2.0 提供。
   - 若 dmsx 选择专有/商业许可，MPL-2.0 组件本身不要求开放 dmsx 其他代码，但上述 MPL 文件义务仍需履行。

3. **Apache-2.0 组件与 NOTICE 保留**
   - 除 `LICENSE` 外，以下模块自带额外的 `NOTICE`、`THIRD-PARTY-NOTICES`、`PATENTS` 或第三方声明文件，分发二进制/文档时须按 Apache-2.0 第 4 条保留可读副本，不能只保留本表中的名称与许可证简称：
     - `github.com/aws/aws-sdk-go-v2`（`NOTICE.txt`）、`github.com/aws/smithy-go`（`NOTICE`）
     - `github.com/minio/minio-go/v7`（`NOTICE`）、`github.com/minio/md5-simd`（`LICENSE` + `LICENSE.Golang`）
     - `go.yaml.in/yaml/v3`（`LICENSE` 为 MIT/Apache-2.0 双声明，另有 `NOTICE`）
     - `go.mongodb.org/mongo-driver/v2`（`THIRD-PARTY-NOTICES`）
     - `golang.org/x/crypto`、`x/net`、`x/sys`、`x/term`、`x/text`、`google.golang.org/protobuf`（各有 `PATENTS`）
     - `modernc.org/libc`、`modernc.org/sqlite`（`LICENSE-3RD-PARTY.md`、`LICENSE-SQLITE`、`LICENSE-SQLITE_VEC`）、`modernc.org/memory`（`LICENSE-GO`、`LICENSE-MMAP-GO` 等）
     - `github.com/klauspost/compress`（模块 `LICENSE` 内按目录分别列出 BSD-3-Clause / Apache-2.0 / MIT）
   - 其余 MIT / BSD-2-Clause / BSD-3-Clause / ISC 组件（含内嵌的 `gh-ost`、`restic` 及前端 `react`、`react-dom`、`scheduler`）在分发时应随附各自的版权声明与许可证全文。本文件列出组件与许可证结论，**不替代完整许可证文本**；正式发布包应附带这些许可证全文或由发布流程生成的完整 NOTICE 包。

4. **前端与镜像相关**
   - 控制台产物只包含 `react`、`react-dom`、`scheduler`（均 MIT）；锁文件中的其他包（包括 MPL-2.0 的构建工具 `lightningcss` 等）均为 `dev` 依赖，不进入发行产物，无需随产物分发（前提是发布流程不把 `node_modules` 打进产物）。
   - `Inter` 字体未打包，仅在运行期由浏览器向 Google Fonts 请求；若改为自托管，需要附带 SIL OFL 1.1 文本。
   - 容器镜像若对外分发，需单独处理 Debian 基础镜像、apt 依赖和 `mongo:8` 复制进来的工具；本表对镜像基础系统与 apt 传递依赖的许可证标注为“未核实”。

5. **dmsx 当前状态**
   - 本仓库目前没有 `LICENSE` 文件；根目录 `NOTICE.md` 是免责声明与项目状态说明，不是许可证，也不是本文件：第三方组件、版本、许可证与使用形式的清单以本 `THIRD_PARTY_NOTICES.md` 为准。
   - 当前进二进制的 Go 依赖与前端运行依赖中**没有 GPL/AGPL 代码**（唯一 copyleft 为 MPL-2.0 的 `go-sql-driver/mysql`）；GPL 仅出现在运行时独立调用的外部工具中（`xtrabackup`、`pt-online-schema-change`、MySQL/MariaDB 客户端）。这为 dmsx 自身许可证选择保留了最大空间。

---

## 6. dmsx 自身许可证：待用户决定

本节只列出常见选项及其含义，**本文件不为 dmsx 选择许可证，也不替用户作决定**。最终选择需结合分发方式（独立二进制、容器镜像、是否提供托管服务）与商业目标由用户确认。

| 选项 | 含义与对当前第三方依赖的影响 |
| --- | --- |
| MIT | 宽松许可，允许闭源再分发，需保留版权与许可声明。与当前 MIT/BSD/Apache/ISC 依赖及 MPL-2.0 依赖（保留 MPL 文件条款）兼容；对外调用 GPL 工具不强制传导。 |
| BSD-3-Clause | 宽松许可，在 MIT 风格义务外增加“不得用作者名义背书”条款；其余兼容性同上。 |
| Apache-2.0 | 宽松许可并含明确的专利授权与 NOTICE 义务；需建立自己的 NOTICE 并保留第三方 Apache-2.0 NOTICE。通常适合基础设施类项目。 |
| MPL-2.0 | 文件级 copyleft：dmsx 自身文件的修改需以 MPL-2.0 提供，可与专有文件组合；与当前 MPL-2.0 依赖最接近，但分发义务比 MIT/BSD/Apache 更高。 |
| GPL-2.0 | 强 copyleft：分发二进制须提供完整对应源码并附 GPLv2，不得附加额外限制。注意：当前依赖含 Apache-2.0 组件，GPLv2-only 与 Apache-2.0 通常被认为不兼容，选此项需要专项评估。 |
| GPL-3.0 | 强 copyleft，与 Apache-2.0 组件兼容性较好；分发时须提供对应源码、许可与安装信息等（视分发形态）。 |
| AGPL-3.0 | 强 copyleft 且覆盖网络服务提供：即使不发行二进制，向用户提供网络服务也可能触发源码开放义务；对商业闭源托管影响最大。 |
| 专有 / 商业 / source-available | 保留全部权利或自定义许可；需继续履行 MIT/BSD/Apache/MPL 等依赖的声明义务（尤其 MPL 文件源码提供与 Apache NOTICE），且不要把 GPL 工具链接或打包成同一个衍生作品；容器镜像里分发 GPL 客户端时仍需就该等 GPL 二进制履行 GPLv2 义务。 |

待用户决定后：应在仓库根目录新增 `LICENSE`（及必要时 `NOTICE`），同步更新 `README.md` / `README.zh-CN.md`，并确保每次发布物都附带本文件与完整第三方许可证文本。
