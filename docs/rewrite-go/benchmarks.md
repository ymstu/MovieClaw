# SQLite 驱动基准报告（M0）

结论：**选用 `modernc.org/sqlite`（纯 Go，`CGO_ENABLED=0`）**。在本机 Apple M4（非目标 4C8G）的 3.7 万条目 / 7 万文件种子库、8 并发下，modernc 的四类热路径 p95 均低于方案给出的 Python 参考基线；`mattn/go-sqlite3` 在扫描型查询上更快，但需要 cgo 与交叉编译工具链，不符合纯 Go 单二进制目标，仅保留为 `sqlite_mattn` build tag 下的对照基准。**M6.4 已在真实 4C8G NAS 上完成同机同数据集交替验证：Go 8 个延迟端点全部通过绝对 p50/p95 与相对 p95 门槛，主进程与容器 cgroup 资源均在门槛内（见第 9 节）；第 1–8 节的本机 Apple M4 数字仅作本地对照，不代表 4C8G 验收。**

## 1. 环境与数据

- 机器：Apple M4 10-core / 24GB，macOS 27.2.1，`darwin/arm64`（**不是**目标 4C8G NAS，数字仅作本机对比；4C8G 实测留待 M6/独立性能验证）。
- Go：1.24.0；驱动：`modernc.org/sqlite v1.34.5`（SQLite 3.46.0）与 `mattn/go-sqlite3 v1.14.55`（`-tags "sqlite_mattn sqlite_fts5"`）。
- 种子库：`go run ./cmd/seeddb -data-dir <tmp> -items 37000 -files 70000`，生成耗时约 6.1s；结果：
  - `items=37000`（movie 24000 / tv 13000）
  - `files=70000`（movie 48000 / tv 22000）
  - `search_docs=37000`，2 个库，固定 `.secret_key`、固定时间戳与确定性数据；WAL checkpoint 为单文件。种子二进制库不入库，仅脚本生成。
- 规模说明（N2）：种子库 `37000` 条目 / `70000` 文件 / `2` 个库与真实 Python 性能数据集的规模接近但**不完全一致**（真实数据集为 `37,363` 条目 / `69,798` 文件 / `79` 个库）。本报告仅用于 M0 驱动选型对比；真实数据集规模的复测留待 M6/独立性能验证。
- 基准参数：每查询独立 8 并发，持续 3s，连接池上限 8，页缓存 32MB，PRAGMA 与生产一致（WAL / busy_timeout=5000 / foreign_keys=ON / synchronous=NORMAL）。

复现命令：

```bash
cd server
go run ./cmd/seeddb -data-dir /tmp/movieclaw-m0-bench -items 37000 -files 70000
go run ./cmd/bench -db /tmp/movieclaw-m0-bench/movieclaw.db -concurrency 8 -duration 3s
go run -tags "sqlite_mattn sqlite_fts5" ./cmd/bench -db /tmp/movieclaw-m0-bench/movieclaw.db -concurrency 8 -duration 3s
# CI perf smoke（小数据量）
make bench-smoke
```

## 2. 基准查询（对齐真实热路径 SQL）

- **home**：跨库首页最近添加（`library_file` 覆盖索引过滤 + join `media_item`，`GROUP BY` + `ORDER BY max(created_at) DESC, media_item_id DESC LIMIT 20`）。
- **poster_wall**：海报墙默认页（按 `media_item_id` 分组，`ORDER BY max(created_at) DESC, media_item_id DESC LIMIT 60`），对齐 Python `_sorted_ids_query(sort=added_at)` 的默认分页路径。
- **search**：FTS5 搜索（`library_search_fts` MATCH 双字 token + `library_search_document` join，`LIMIT 50`），使用 `CROSS JOIN` 固定 FTS 外表驱动，避免查询规划器选错顺序导致 2s 级回归。
- **jellyfin_items_count**：Jellyfin `/Items` 的 `TotalRecordCount`（电影库，有在位 `season=0, episode=0` 文件；等价于 Python `movie_library_page` 的 count 语义）。初版使用相关 `EXISTS` 子查询，modernc p95 约 218ms；后改写为「先对文件表 `SELECT DISTINCT media_item_id`，再 join `media_item` 过滤 kind」的等价形状，modernc p95 降至 17.48ms（见第 5 节）。
- **jellyfin_items_page**：Jellyfin `/Items` 默认分页（`media_item.kind = 'movie' AND EXISTS(在位文件) ORDER BY id LIMIT 100 OFFSET 0`），保留相关 `EXISTS` 形状以利用 `LIMIT 100` 提前终止。

> 说明：这些查询是端点的 SQL 热路径，不含 HTTP/JSON/鉴权/水合开销；Python 基线数字来自方案参考，不是本机同时实测的 HTTP 端到端数字。

## 3. 实测结果（8 并发，3s/查询）

### 3.1 modernc.org/sqlite（driver=`sqlite`）

`peak_rss=188.7MiB`，所有查询 `errors=0`：

| 查询 | iterations | p50 | p95 | min | max |
|------|-----------:|----:|----:|----:|----:|
| home | 475 | 48.66ms | 61.60ms | 40.43ms | 115.42ms |
| poster_wall | 770 | 30.89ms | 35.70ms | 24.49ms | 47.29ms |
| search | 16952 | 1.40ms | 1.80ms | 0.42ms | 10.43ms |
| jellyfin_items_count | 1518 | 15.66ms | 17.48ms | 12.02ms | 32.41ms |
| jellyfin_items_page | 22348 | 1.06ms | 1.42ms | 0.15ms | 10.04ms |

查询计划（modernc）：

```text
[home]
  SEARCH lf USING COVERING INDEX ix_library_file_browse_unit (library_id=? AND state=?)
  SEARCH mi USING INTEGER PRIMARY KEY (rowid=?)
  USE TEMP B-TREE FOR ORDER BY

[poster_wall]
  SEARCH lf USING COVERING INDEX ix_library_file_browse_unit (library_id=? AND state=? AND media_item_id>?)
  SEARCH mi USING INTEGER PRIMARY KEY (rowid=?)
  USE TEMP B-TREE FOR ORDER BY

[search]
  SCAN f VIRTUAL TABLE INDEX 0:M0
  SEARCH d USING INTEGER PRIMARY KEY (rowid=?)

[jellyfin_items_count]
  CO-ROUTINE x
  SEARCH lf USING COVERING INDEX ix_library_file_browse_unit (library_id=? AND state=?)
  SCAN x
  SEARCH mi USING INTEGER PRIMARY KEY (rowid=?)

[jellyfin_items_page]
  SEARCH mi USING COVERING INDEX ix_media_item_kind (kind=?)
  CORRELATED SCALAR SUBQUERY 1
  SEARCH lf USING COVERING INDEX ix_library_file_browse_unit (library_id=? AND state=? AND media_item_id=? AND season_number=? AND episode_number=?)
```

### 3.2 mattn/go-sqlite3（driver=`sqlite3`，`-tags "sqlite_mattn sqlite_fts5"`）

`peak_rss=140.0MiB`，所有查询 `errors=0`：

| 查询 | iterations | p50 | p95 | min | max |
|------|-----------:|----:|----:|----:|----:|
| home | 1274 | 18.83ms | 22.95ms | 12.80ms | 66.26ms |
| poster_wall | 1998 | 12.01ms | 15.33ms | 8.35ms | 39.29ms |
| search | 12863 | 1.85ms | 2.34ms | 0.84ms | 25.09ms |
| jellyfin_items_count | 3009 | 7.32ms | 11.78ms | 5.38ms | 32.74ms |
| jellyfin_items_page | 326246 | 0.05ms | 0.12ms | 0.04ms | 19.68ms |

查询计划（mattn）：

```text
[home]
  SEARCH lf USING COVERING INDEX ix_library_file_browse_unit (library_id=? AND state=?)
  SEARCH mi USING INTEGER PRIMARY KEY (rowid=?)
  USE TEMP B-TREE FOR ORDER BY

[poster_wall]
  SEARCH lf USING COVERING INDEX ix_library_file_browse_unit (library_id=? AND state=? AND media_item_id>?)
  SEARCH mi USING INTEGER PRIMARY KEY (rowid=?)
  USE TEMP B-TREE FOR ORDER BY

[search]
  SCAN f VIRTUAL TABLE INDEX 0:M0
  SEARCH d USING INTEGER PRIMARY KEY (rowid=?)

[jellyfin_items_count]
  CO-ROUTINE x
  SEARCH lf USING COVERING INDEX ix_library_file_browse_unit (library_id=? AND state=?)
  SCAN x
  SEARCH mi USING COVERING INDEX ix_media_item_kind (kind=? AND rowid=?)

[jellyfin_items_page]
  SEARCH mi USING COVERING INDEX ix_media_item_kind (kind=?)
  CORRELATED SCALAR SUBQUERY 1
  SEARCH lf USING COVERING INDEX ix_library_file_browse_unit (library_id=? AND state=? AND media_item_id=? AND season_number=? AND episode_number=?)
```

## 4. 与 Python 参考基线对比

方案给出的 Python 参考基线（4C8G 目标环境）：首页 / 海报墙 / 搜索 / Jellyfin `/Items` 的 p95 约 **200 / 155 / 95 / 78 ms**。本机 M4 的 modernc 结果：

| 工作负载 | Python 参考 p95 | modernc p95（本机 M4） | mattn p95（本机 M4） | 对比结论（仅本机 M4，非 4C8G 验收） |
|----------|----------------:|-------------------:|------------------:|------|
| home | ~200ms | 61.60ms | 22.95ms | 本机 M4 低于参考基线 |
| poster_wall | ~155ms | 35.70ms | 15.33ms | 本机 M4 低于参考基线 |
| search | ~95ms | 1.80ms | 2.34ms | 本机 M4 低于参考基线 |
| Jellyfin `/Items` count | ~78ms | 17.48ms | 11.78ms | 本机 M4 低于参考基线 |
| Jellyfin `/Items` page | — | 1.42ms | 0.12ms | 本机 M4 仅作对比 |

注意：
- **4C8G 目标环境尚未实测**：上表是 SQL 热路径基准，且本机 M4 与 4C8G NAS 不同；**不能把本机数字当作 4C8G 验收结果，也不把 4C8G 标记为已达标**。M0 只证明 modernc 在本机同量级数据下相对 Python 基线有足够余量、且查询计划使用索引；4C8G 实测在 M6/独立性能验证中完成（含 HTTP 层、水合、真实磁盘）。
- 数据规模差异（N2）：种子库为 37,000 条目 / 70,000 文件 / 2 个库，真实 Python 性能数据集为 37,363 条目 / 69,798 文件 / 79 个库（多数为小库）；真实规模的复测留待 M6/独立性能验证。
- 初版查询形状的教训：无分页的全库 `DISTINCT` 海报墙（modernc p95 ~264ms）与相关 `EXISTS` 计数（modernc p95 ~219ms）会超过参考基线；M1 实现必须使用分页/集合改写等真实端点形状，不能直接照搬全库扫描。
- 本报告中的查询计划来自 `EXPLAIN QUERY PLAN` 实际输出，已随基准命令可复现。

## 5. 驱动选型与查询优化记录

### 5.1 选型理由

| 维度 | modernc.org/sqlite | mattn/go-sqlite3 |
|------|-------------------|------------------|
| CGO | 不需要（纯 Go） | 需要 cgo |
| `CGO_ENABLED=0` 交叉编译 | 直接支持 linux/amd64 + linux/arm64 | 需要目标平台 C 工具链/交叉编译器 |
| 性能（本机） | home/poster/count 较慢约 2–3 倍，search/page 同级 | 更快（尤其相关子查询/短查询） |
| 内存（RSS） | 188.7MiB | 140.0MiB |
| FTS5 | 内置支持（已验证） | 需 `sqlite_fts5` tag |
| 维护/部署 | 单二进制，无系统 SQLite 依赖 | 依赖 libc/编译环境，Alpine/跨架构更复杂 |

选择 modernc：满足「纯 Go 优先 / CGO_ENABLED=0 / amd64+arm64 单二进制」的硬约束；本机 M4 实测 p95 低于参考基线（非 4C8G 验收）；mattn 仅作为对照基准和可选 build tag，不进入默认构建。

### 5.2 优化记录（真实测量）

1. **poster_wall**：初版为无分页 `SELECT DISTINCT mi.id, mi.title` 扫描 4.8 万文件（modernc p95 264.44ms）；对齐真实默认分页（`GROUP BY media_item_id ... ORDER BY max(created_at) DESC, media_item_id DESC LIMIT 60`）后 modernc p95 35.70ms、mattn 15.33ms。后续标题排序全量分页仍需在 Python 侧拼音排序，M1 需单独基准/缓存策略。
2. **jellyfin_items_count**：初版相关 `EXISTS`（modernc p95 218.62ms，计划 `CORRELATED SCALAR SUBQUERY`）在 modernc 上每行子查询开销高；改为等价的「先 `SELECT DISTINCT media_item_id` 再 join `media_item` 过滤 kind」后 modernc p95 17.48ms，结果集语义一致（只统计有在位文件的电影条目）。`jellyfin_items_page` 仍保留相关 `EXISTS`，因为 `LIMIT 100` 可提前终止，modernc p95 1.42ms。
3. **search**：FTS5 双字 token 查询用 `CROSS JOIN` 固定 `library_search_fts` 为外表（`SCAN f VIRTUAL TABLE INDEX 0:M0`），避免 SQLite 统计信息缺失时反向驱动导致全表扫描/2s 级回归；modernc p95 1.80ms。

### 5.3 CI perf smoke

`make bench-smoke` 在 CI `perf-smoke` job 中使用 500 条目 / 900 文件、4 并发、300ms，只做快速冒烟（验证种子、驱动、查询计划与无错误），不设硬延迟阈值；完整基准报告以本文件为准。

## 6. M1 HTTP 端到端基准（本地对照，非 4C8G 验收）

数据：同一份 acceptance 种子（2 库、媒体条目/文件各 1，`library_file id=1` 指向 1MiB 临时视频文件），分别启动 Python 参考（uvicorn `127.0.0.1:18003`，`MOVIECLAW_DATA_DIR` 独立副本）与 Go 静态二进制（`127.0.0.1:18002`）。本机 Apple M4（同第 1 节），每次请求新建连接，先 10 次预热；读接口 n=200，流接口 n=100。**结果仅用于本机同机对照，不代表 4C8G 目标机，也不作为 4C8G 验收。**

| 接口 | Python uvicorn mean / p50 / p95 (ms) | Go stdlib mean / p50 / p95 (ms) | 约倍数（mean） |
|------|--------------------------------------|-------------------------------|----------------:|
| `GET /api/v1/libraries` | 4.120 / 3.810 / 6.544 | 0.358 / 0.294 / 0.749 | 11.5× |
| `GET /api/v1/libraries/1/items?page=1&page_size=60` | 5.881 / 5.826 / 8.129 | 0.436 / 0.380 / 0.843 | 13.5× |
| `GET /api/v1/libraries/1/items/1` | 13.316 / 11.493 / 24.064 | 0.304 / 0.291 / 0.396 | 43.8× |
| `GET /api/v1/search/library?q=mdy` | 9.375 / 7.963 / 18.980 | 0.399 / 0.389 / 0.473 | 23.5× |
| `GET /api/v1/playback/files/1/stream`（Range 0-65535） | 2.576 / 2.377 / 4.103 | 0.236 / 0.227 / 0.315 | 10.9× |

复现（本地）：`python3` 脚本见 PR/开发临时目录，核心步骤为两实例各自 `POST /api/v1/auth/login`（`admin/s3cret-pass`）拿 Cookie，按上表路径循环计时；流接口先 `POST /api/v1/playback/external-link`（`{"media_item_id":1,"file_id":1}`）取 `stream_url`，再带 `Range: bytes=0-65535` 请求并断言 206 且返回 65536 字节。注：Python 参考包含完整插件内核/中间件开销，Go 为 M1 最小实现；两边数据规模与上述种子一致，均非全量 37k 条目数据集。

Go 进程内基准（`go test ./internal/httpapi -run '^$' -bench BenchmarkM1 -benchtime=100ms`，Apple M4，含中间件与 httptest 记录器分配）：

| 基准 | ns/op | B/op | allocs/op |
|------|------:|-----:|----------:|
| `BenchmarkM1StreamRange64K` | 114,185 | 153,398 | 290 |
| `BenchmarkM1Libraries` | 90,039 | 35,109 | 617 |
| `BenchmarkM1LibraryItems` | 142,895 | 35,264 | 774 |
| `BenchmarkM1Search` | 176,007 | 49,439 | 1,200 |
| `BenchmarkM1ItemDetail` | 148,769 | 40,661 | 823 |

## 7. M2 后台/写入路径基准（本地对照，非 4C8G 验收）

M2 新增的 jobs/scheduler/scrape 读路径使用与第 6 节相同的 acceptance 种子与本机 Apple M4 环境，命令：

```bash
cd server
go test ./internal/httpapi -run '^$' -bench 'BenchmarkM2' -benchtime=100ms
```

实测（Go 进程内、含中间件与 httptest 记录器分配；`goos=darwin goarch=arm64`，`Apple M4`）：

| 基准 | ns/op | B/op | allocs/op |
|------|------:|-----:|----------:|
| `BenchmarkM2JobsList` (`GET /api/v1/jobs?limit=50`) | 68,019 | 24,817 | 432 |
| `BenchmarkM2JobsHealth` (`GET /api/v1/jobs/health`) | 47,424 | 19,105 | 296 |
| `BenchmarkM2ScheduledTasks` (`GET /api/v1/scheduled-tasks`) | 38,576 | 19,664 | 354 |
| `BenchmarkM2ScrapeConfig` (`GET /api/v1/scrape/config`) | 34,384 | 19,900 | 270 |

说明：
- 这些是本地进程内 HTTP 基准（单请求顺序执行、短时），不是 4C8G NAS 实机结果，也不含大规模扫描/整理的真实磁盘 I/O；**不声称 4C8G 或真实数据集达标**。
- M2 的功能正确性由 `m2_jobs_test.go`（任务状态机/去重/冲突/取消/恢复/SSE 心跳与 `Last-Event-ID`）、`m2_library_writes_test.go`（库 CRUD/扫描/取消/缺失清理/刮削配置）、`m2_library_more_test.go`（整理/删除/回收/STRM）、`m2_import_watch_test.go`（监听规则 CRUD/校验/条目过滤/ignore-restore/认领）、`m2_missing_test.go`（缺失清单聚合/排序/订阅提示/空结果与 404/清理只删台账）、`m2_duplicates_test.go`（重复扫描任务/三档统计/陈旧隐藏/过滤/扫描状态/鉴权）与 `internal/library/qualityladder_test.go`（阶梯向量与可比性）、`m2_accounts_test.go`、`m2_members_test.go` 与 `m2_auth_matrix_test.go`（90 条 M2 路由 spec 模板 + 匿名/成员/管理员分区）覆盖；扫描并发稳定性由 `_txlock=immediate` 修正并重复运行验证。
- 4C8G 实机基准、真实媒体库规模扫描/整理耗时与长稳仍留待 M6/独立性能验证；CI `bench-smoke` 仅做 SQLite 驱动/查询计划快速冒烟。

## 8. M2 识别/刮削/刷新链路基准（本地对照，非 4C8G 验收）

M2 的识别 + 刮削 + 刷新链路用自建 fake TMDB 上游（`internal/httpapi/m2_fake_tmdb_test.go`：`httptest` 服务器 + 固定 JSON/JPEG 响应）测量，不依赖外网，因此数字只反映 Go 侧开销（走真实 HTTP、真实 SQLite、真实磁盘写入临时目录），可重复且不含上游延迟。

```bash
cd server
go test ./internal/httpapi -run '^$' -bench 'BenchmarkM2ScanOnly|BenchmarkM2ScrapeRefreshOnly|BenchmarkM2ScanScrapeRefresh' -benchtime=5x
```

数据：验收种子库（库 1）指向临时目录，20 个「Title (Year) [tmdbid=N]」条目目录、每个 1 个视频文件，fake TMDB 提供 20 部电影的详情/图片；先跑一轮扫描把文件识别入库，再计时。本机 Apple M4（同第 1 节），`darwin/arm64`：

| 基准 | 覆盖范围 | ns/op | ms/文件 | B/op | allocs/op |
|------|----------|------:|--------:|-----:|----------:|
| `BenchmarkM2ScanOnly` | 已识别库重扫：遍历 + 台账 upsert + 身份复核，不刮削 | 902,725 | 0.04 | 88,108 | 1,124 |
| `BenchmarkM2ScrapeRefreshOnly` | 20 条目元数据刷新：拉 profile + 写展示列 + 吸收/镜像 NFO + 下载图片 | 466,739,267 | 23.33 | 2,145,353 | 41,082 |
| `BenchmarkM2ScanScrapeRefresh` | 完整链路：扫描后立刻整库刷新 | 467,963,783 | 23.39 | 2,110,832 | 40,991 |

读法：
- 重扫本身极轻（0.04 ms/文件，与第 6 节的只读热路径同量级）；**刷新才是成本主体**（23.3 ms/文件），其中大部分是每个条目 4–6 次 TMDB 请求（profile、images、季、图片下载）叠加 20 req/s 客户端限速与临时目录磁盘写入。这符合预期：刷新是网络 + 磁盘密集型，不是 CPU 密集型。
- `ScanScrapeRefresh` 与 `ScrapeRefreshOnly` 之差约 1.2 ms/轮，说明「先扫描再刷新」相比「只刷新」几乎没有额外成本，扫描不必为刷新让路。
- 这些是本机进程内数字，fake 上游无网络延迟、无真实图床带宽限制、无大文件 ffprobe；**不声称 4C8G 或真实媒体库规模达标**。真实规模（数万文件）的扫描/刷新耗时、TMDB 真实配额下的吞吐与长稳留待 M6/独立性能验证。
- 功能正确性由 `m2_identification_test.go` 的 11 个行为/端到端测试覆盖：`TestScanIdentifiesThroughTMDB`（扫描真调 TMDB）、`TestIdentificationQueueClaimAndIgnore`（队列认领/忽略/恢复）、`TestIdentificationBatchClaimIgnoreAllAndExtras`（批量认领/全部忽略/标记 extras）、`TestMetadataRefreshJobAndProgress`（刷新任务 + 进度 + SSE 事件 + 磁盘产物）、`TestArtworkCandidatesAndSelect`（候选列表 + 选择/解锁）、`TestReidentifyPreviewAndItem`（预览不写台账 + 重识别改锚）、`TestRefreshStopAndItemRefresh`（停止冲突 + 单条目刷新）、`TestScanWritesNFOAndAbsorbsSidecar`（NFO 吸收 + 镜像写回 + 指纹）、`TestScanSurvivesTMDBOutageAndRetries`（上游故障降级 + 下一轮晋升）、`TestLibraryM2EndToEndChain`（scan→identify→scrape→NFO→refresh→re-identify 单条链路串起来）、`TestLibraryListShowsRefreshState`（库列表暴露刷新状态）。

## 9. M6.4 4C8G 实机性能验证（通过）

### 9.1 环境与数据集

- **主机**：UGREEN DXP4800 NAS，Intel N100（4 vCPU），7,717 MB RAM，Debian GNU/Linux 12 (bookworm)，kernel `6.18.15` x86_64，Docker 29.6.2。验收时宿主为共享环境（其他容器占用约 5.6 GB/7.7 GB 内存，swap 已用约 3 GB）。
- **候选（Go）**：`ymstu/movieclaw:v1.0.0` 镜像（runtime-version 26），一次性容器 `movieclaw-perf-go`（`127.0.0.1:7301`），挂载本次构建的 `linux/amd64` 静态二进制（`CGO_ENABLED=0`，`-trimpath -ldflags='-s -w'`，版本 `1.0.0`）。
- **参考（Python）**：`movieclaw/movieclaw:latest`（v0.54.0，runtime 25），一次性容器 `movieclaw-perf-py`（`127.0.0.1:7302`），与 Go 候选同机、同数据集、独立数据目录。
- **配置**：两个容器均设置 `SCHEDULER_ENABLED=false`，使用真实管理员登录 `POST /api/v1/auth/login`（`admin`），无依赖覆盖、无假 token。
- **数据集**：`scripts/perf/seed_library_dataset.py --profile default` 生成 79 个库 / 69,798 个文件 / 37,363 个条目 / 1,806 季 / 37,674 集 / 17,863 个任务，Alembic head `c4e8a1d7f293`。先让 Python 参考完成搜索索引回填，再把同一份索引就绪数据库（`library_search_document` / `library_search_name` / `library_search_fts` 各 37,363 行，`library_search_dirty=0`，约 192 MB）复制给两个实例；同时清除会触发启动期 ffprobe 的待探测字段，避免后台回填干扰读路径测量。
- **方法**：按 Python → Go → Python → Go 交替运行两对 `perf_gate.py`（每轮预热 2 次、测量 30 次；`--pid` 采主进程 RSS；Go 轮用 `--compare-report` 对比同轮 Python 报告）。原始报告保存在 NAS `/volume1/docker/movieclaw-go/perf/m64-{py,go}-{1,2}.json`。

### 9.2 延迟结果（8 端点，单位 ms）

| 端点 | 绝对上限 p50 / p95 | Python R1 p50 / p95 | Go R1 p50 / p95 | Go/Py p95 R1 | Python R2 p50 / p95 | Go R2 p50 / p95 | Go/Py p95 R2 |
|------|-------------------|---------------------|-----------------|--------------|---------------------|-----------------|--------------|
| `home_libraries` | 79.3 / 101.4 | 78.44 / 94.28 | 32.53 / 37.01 | 0.39 | 70.18 / 82.28 | 33.19 / 39.21 | 0.48 |
| `home_favorites` | 100.1 / 123.5 | 7.48 / 16.17 | 2.02 / 2.69 | 0.17 | 7.72 / 10.11 | 1.39 / 2.66 | 0.26 |
| `home_collections` | 169.0 / 201.5 | 169.67 / 209.71 | 16.84 / 20.63 | 0.10 | 163.96 / 196.79 | 14.77 / 21.87 | 0.11 |
| `home_up_next` | 214.5 / 260.0 | 8.02 / 17.35 | 1.44 / 2.05 | 0.12 | 8.26 / 14.32 | 1.93 / 2.21 | 0.15 |
| `library_wall_title_page1` | 59.41 / 200.0 | 72.38 / 136.07 | 6.93 / 12.96 | 0.10 | 76.28 / 150.62 | 8.51 / 12.49 | 0.08 |
| `library_wall_title_mid` | 61.49 / 220.0 | 81.04 / 134.80 | 8.65 / 9.84 | 0.07 | 74.84 / 151.34 | 8.64 / 10.35 | 0.07 |
| `library_item_index` | 52.91 / 150.0 | 65.87 / 133.10 | 3.89 / 5.30 | 0.04 | 62.21 / 143.03 | 4.33 / 7.54 | 0.05 |
| `library_search` | 357.24 / 650.26 | 371.30 / 400.85 | 129.86 / 140.79 | 0.35 | 364.99 / 392.77 | 128.79 / 146.58 | 0.37 |

结论：

- **Go 候选两轮全部 8/8 通过**：每个端点的 p50、p95 均低于绝对上限；`--compare-report` 相对门槛 `ok=true`、`relative.failures=[]`，p95 为同轮 Python 参考的 **0.04×–0.48×**（门槛为 ≤ 1.3×）。响应字节数一致（如 libraries 95,817 B、wall 45,615/46,091 B、item-index 1,012 B、search 23,667 B）。
- **响应一致性**：8 个基准端点响应体与 Python 参考逐字段 JSON 相等，唯一差异是 `library_search` 的 `next_cursor`（Go 返回 `null`，Python 返回不透明游标 token）；items / people / suggestions 完全一致。
- **Python 参考在共享宿主上的绝对 p50 波动**：R1 的 collections（169.67 > 169.0，p95 209.71 > 201.5）、wall（72.38/81.04 > 59.41/61.49）、item-index（65.87 > 52.91）、search（371.30 > 357.24）略超绝对上限，R2 仍有 wall/index/search p50 超限；其 p95 多数仍在绝对上限内。这是参考服务在共享宿主上的实测波动，不改变候选门槛；`thresholds.json` 未修改（Go 候选已满足全部绝对上限与相对门槛）。

### 9.3 资源与静态前端

| 指标 | Go 候选实测 | 门槛 | 结果 |
|------|------------|------|------|
| 主进程稳态 RSS | 110.50 MB（R1）/ 111.39 MB（R2） | ≤ 500 MB | PASS |
| 主进程峰值 RSS（VmHWM） | 231.72 MB（R1）/ 233.59 MB（R2） | ≤ 586 MB | PASS |
| 容器 cgroup 内存 | `memory.current` 117,501,952 B（约 112.1 MiB）；`memory.peak` 245,493,760 B（约 234.1 MiB，含启动以来峰值） | ≤ 800 MB | PASS |
| 静态前端独立进程 | 无（Go 进程经 `MOVIECLAW_WEB_DIR` 自行托管 SPA 与静态资源） | ≤ 200 MB（如有） | PASS / N/A |

补充：`docker stats --no-stream` 显示 Go 容器约 109.6 MiB（Python 参考约 411–433 MiB）；Go 容器进程仅有 `movieclaw`（约 111 MB RSS）与 M6.2 的 nginx supervisor/前门（master 7.2 MB + 2 worker 各 5.8 MB，合计约 18.8 MB），没有 Next/Node 进程；nginx 正常请求全部 `proxy_pass` 到 Go，`root /usr/share/movieclaw` 仅用于启动占位页。

### 9.4 为达标所做的优化

初版 Go 在默认数据集上的单请求耗时：`/api/v1/collections` 19.28 s、海报墙约 3.4–3.5 s、`item-index` 3.5 s、搜索 1.71 s 且返回 756,582 B（未分页）。按「优先 SQL/索引/缓存，不默认切 cgo」优化后：

1. **合集列表**：`favorites:<lib>` 内置收藏规则走 SQL 直查 `playback_state` 收藏哨兵（剧 `(-1,-1)` / 非剧 `(0,0)`），不再对每个库全量水合条目；`/api/v1/collections` 降至约 15–21 ms。
2. **海报墙标题排序**：从 `library_search_name`/`cache_entry(namespace='pinyin.sort')` 取标题排序键，加 10 秒进程内标题排序缓存，并按页批量水合（`loadItemsPage`，批量查询媒体元数据、文件、收藏与集数）替代全库逐条加载；页码/中段约 6–9 ms。
3. **A-Z 索引**：用一次标题排序键查询聚合首字母计数，替代逐条查询 `library_search_name` 的 N+1；约 3–4 ms。
4. **搜索**：候选由 `library_search_name` 前缀范围（normalized / pinyin / initials）与 FTS5 `name_tokens MATCH` 的并集缩小，再按与 Python 一致的 `(tier, field order, normalized length, entity_id)` 排序，默认 `limit=24`，仅水合当前页，建议最多 5 条；响应降至约 23.7 KB / 约 130 ms。
5. **调度器开关**：新增 `SCHEDULER_ENABLED`（默认 true）并在 `pluginhost` 抑制插件定时任务（事件处理仍运行），满足验收的 `SCHEDULER_ENABLED=false`。

`make -C server fmt-check vet lint test` 全绿（`golangci-lint` 0 issues），并已在 NAS 上用真实 HTTP + 真实 SQLite 数据集完成端到端复测（上述交替 perf gate 与响应 JSON 对照）。

## 10. M6.5 长稳 soak 验收（通过）

### 10.1 窗口、环境与负载

- **窗口**：2026-12-25 02:16:07–02:46:16 CST（UTC 2026-12-24 18:16:07–18:46:16），实际 `1801.16 s`（计划 1800 s），每 10 s 采样共 180 个样本（含最终样本），预热 120 s 后 168 个样本参与稳态门槛；`ok=true`、`failed_gates=[]`。
- **主机与镜像**：UGREEN DXP4800 NAS（Intel N100 4 vCPU / 7,717 MB RAM，Debian 12，Docker 29.6.2），与 M6.4 同机共享宿主；一次性容器 `movieclaw-soak`（`ymstu/movieclaw:v1.0.0` 镜像 + 绑定挂载本次分支构建的 linux/amd64 二进制，`127.0.0.1:7303`，pprof `127.0.0.1:6063`），不触碰生产 `movieclaw-go`/`movieclaw`。
- **数据与上游**：`/volume1/docker/movieclaw-go/perf/seed-ready.db` 一次性副本（79 库 / 69,798 文件 / 37,363 条目，约 207 MB）+ 匹配 `.secret_key`；扫描/整理/刮削/转码使用 `/media` 下生成的 tiny 真实 H.264/AAC 媒体；假 TMDB/qBittorrent 上游运行在 NAS 宿主 `18080`，上游请求日志 `/volume1/docker/movieclaw-soak/out/upstream.jsonl` 共 5,684 行（报告内 `fake_upstream_requests=0` 是 `--no-spawn-upstream` 下日志路径未显式传入的统计缺口，已给驱动补 `--upstream-log`）。
- **配置**：`TZ=Asia/Shanghai`、`TMDB_API_BASE_URL`/`TMDB_IMAGE_BASE_URL` 指向假上游、`UPDATE_MANIFEST_PUBKEY` 为 soak-only 公钥、`MOVIECLAW_PPROF_ADDR=:6060`、`MOVIECLAW_WASM_EVENT_TIMEOUT_MS=1000`；调度器开启（`cleanup_task_runs` 60 s、`library_reconcile` 开启、`library_recycle_purge` 关闭）；3 个签名 WASM 插件（`soak.echo` 每分钟 cron + 事件、`soak.fail` 失败、`soak.loop` 超时）批准启用。
- **负载**：并发循环共 65,605 次请求、0 错误（`error_rate=0`）：`reader_admin` 12,310、`reader_member` 12,081、`library`（扫描/整理/元数据刷新）10,664、`subscriptions` 8,689、`local_transcode` 4,778、`plugins` 4,554、`scheduler_probe` 1,350、`remote_worker` 660、`setup` 150、`sse_search` 114、`sse_jobs` 10、`sse_push` 9；SSE 事件/心跳计数 `sse_jobs_event=10,097`、`sse_jobs_heartbeat=59`、`sse_push_heartbeat=71`、`sse_push_status=9`。
- **异常路径（17/17 通过）**：本地转码取消后 `ffmpeg` 子进程组回收（`child_seen=True`、`reaped=True`）；远程 Worker 连接/心跳/派单/停止（`stop_seen=True`、`location=remote_worker`）与断连后会话失败（`playlist=200 segment=404 diag_state=failed session_error=远程 Worker 已断开连接`）；插件失败重试 3 次进死信（`attempts=3`）、超时重试 3 次进死信（`timeout`）、重放失败返回 400 且 `attempts=4` 不重复建死信、停用 `fail`/`loop` 成功、插件设置 secret 回显 `********`、echo 插件 cron 调度执行（`last_run_at` 更新）与内置调度任务执行；jobs SSE 心跳（30 s 窗口内 `heartbeat` 注释 + `ready`/`message`）、push SSE 心跳（25 s 窗口内 `connected`/`heartbeat` + `status`/`message`）、search SSE 分帧（`start`/`done`）；`instance_id` 全程稳定。

### 10.2 资源曲线与门槛

| 指标 | 实测（预热后稳态窗口） | 门槛 | 结果 |
|------|------------------------|------|------|
| 主进程 RSS | baseline 100.74 MB，steady 72.35 MB，peak 240.91 MB；线性斜率 **-1.079 MB/min**，递增比例 0.491 | 斜率 ≤ 0.75 MB/min、稳态 ≤ baseline+max(20 MB,15%)、peak ≤ 512 MB | PASS |
| 主进程 VmHWM | 342.85 MB（启动/并发登录期峰值） | 记录项（cgroup peak ≤ 800 MB） | PASS |
| 容器 cgroup 内存 | `memory.current` 稳态 min/mean/max 69.83/128.34/277.48 MB；`memory.peak` 384.66 MB；最终 current 209.45 MB（含页缓存） | ≤ 800 MB | PASS |
| goroutine | baseline 30.88，steady 30.27，peak 83 | steady ≤ baseline+max(30,50%)、peak ≤ 1000 | PASS |
| fd | baseline 30.24，steady 29.64，peak 36 | steady ≤ baseline+max(16,30%)、peak ≤ 512 | PASS |
| 子进程 | `children_total`/ffmpeg/ffprobe/seconv 全程 0；空闲孤儿样本 0；最终 0 | 空闲无孤儿、最终 0 | PASS |
| SQLite WAL | max 10.648 MB，尾部中位数 10.648 MB；DB 208.6→222.4 MB（最终 222,490,624 B） | max ≤ 64 MB、尾部中位 ≤ 32 MB | PASS |
| 缓存/转码目录 | transcode 3.716 MB（4 个目录，全程稳定）；cache 0 B（1 个目录）；data 目录 218.17→237.33 MB（最终 237.4 MB） | ≤ 64 MB 或首值 4×、目录数 ≤ 64 | PASS |
| 健康/实例 | 所有样本健康、`instance_id=cffe4f2c780436c9398c4fe4b5e2f4a9` 稳定 | 无坏样本 | PASS |
| 结束清理 | 最终活动会话 0、Worker 离线 | 会话/Worker 回收 | PASS |

结论：30 分钟长稳窗口内 RSS 无单调增长（斜率为负，稳态低于基线），goroutine/fd 回到基线附近，无孤儿 ffmpeg/ffprobe/seconv 子进程，SQLite WAL、转码与缓存目录有界，异常路径全部通过；短压测不能替代长稳，但本次 4C8G 30 分钟 soak 达到 M6.5 验收门槛。

### 10.3 发现与修复

1. **启动/并发登录 RSS 瞬时冲高**：初版 soak 在并发登录时 cgroup 峰值接近 1 GB；pprof 堆采样显示每次 Argon2id 校验都会分配 `m=65536 KiB` 块，并发验证叠加导致堆/匿名页飙升。`internal/cryptox/argon2.go` 增加 `argonSlots = make(chan struct{}, max(1, GOMAXPROCS/4))` 包裹 `argon2.IDKey`（`HashPassword`/`VerifyPassword` 共用），并加 `TestArgon2ConcurrentVerify`；4 分钟 `short6` 与最终 30 分钟复测通过（最终 cgroup peak 384.66 MB、VmHWM 342.85 MB）。
2. **转码 Worker WebSocket 握手 GUID 错误**：`m4_transcode_ws.go` 使用了错误的 RFC6455 GUID，导致真实 Worker 握手失败；已改为 `258EAFA5-E914-47DA-95CA-C5AB0DC85B11`，`m4_transcode_worker_test.go` 断言 `Sec-WebSocket-Accept`。
3. **搜索 SSE 心跳被阻塞**：`handleSearchTorrentsStream` 原先在无事件时阻塞于 `waitEvents`，心跳/1 小时上限无法触发；改为带界等待并补充 Go 测试覆盖心跳/上限。
4. **进程组回收**：所有生产 ffmpeg/ffprobe 调用迁移到 `internal/procgroup`（`Setpgid`、取消杀整组、`WaitDelay=5s` 及完成后回收后代），`m6_soak_test.go` 覆盖停止/启动超时回收。

### 10.4 复现与产物

- 复现：`server/acceptance/soak/README.md`（`prepare_soak.py` + `soak_driver.py`）；NAS 产物 `/volume1/docker/movieclaw-soak/out/final/{soak_report.json,samples.jsonl}` 与 `out/upstream.jsonl`，短跑报告 `out/short6/`。
- 限制：默认种子库无真实媒体文件，扫描/整理/转码使用生成的 tiny 媒体；torrent-search 站点 SSE 心跳/1 小时上限、jobs/push SSE 1 小时上限、调度器同 key 重叠由 Go 单测覆盖（live 验证分帧/心跳/结束），不在 30 分钟窗口内强行等待 1 小时；live soak 未覆盖真实上游限速/失败重试与真实 GPU 转码。

## 11. 未决与后续

- M6.4 的 4C8G 短压测（HTTP 端到端、真实 SQLite 数据集）已完成并通过，见第 9 节；**M6.5 长稳 soak**（持续扫描/刮削/下载/转码/插件调度下的 RSS、goroutine、fd、子进程与磁盘曲线）已完成并通过，见第 10 节。
- M1 起的热路径查询已落入实际服务层；`poster_wall` 标题排序（Python 拼音序）的排序键缓存/索引方案已在 M6.4 落地并通过真实 HTTP 对比（见第 9 节）。
- 若后续必须使用 mattn，需要单独评审交叉编译工具链与镜像体积/许可证，并更新架构与构建矩阵。
