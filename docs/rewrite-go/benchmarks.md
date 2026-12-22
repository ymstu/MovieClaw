# SQLite 驱动基准报告（M0）

结论：**选用 `modernc.org/sqlite`（纯 Go，`CGO_ENABLED=0`）**。在本机 Apple M4（非目标 4C8G）的 3.7 万条目 / 7 万文件种子库、8 并发下，modernc 的四类热路径 p95 均低于方案给出的 Python 参考基线；`mattn/go-sqlite3` 在扫描型查询上更快，但需要 cgo 与交叉编译工具链，不符合纯 Go 单二进制目标，仅保留为 `sqlite_mattn` build tag 下的对照基准。**4C8G 目标环境尚未实测，本报告不把任何数字标记为 4C8G 达标**（留待 M6/独立性能验证）。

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

## 9. 未决与后续

- 4C8G NAS 实机基准（含 HTTP 端到端、真实磁盘、冷/热缓存）**尚未测量**，在 M6/独立性能验证中完成；在此之前不将 4C8G 标记为通过。若 modernc 在目标机仍不达标，优先改写 SQL/索引/缓存（如 `stats_item_count` 快照、标题排序缓存），不默认切 cgo。
- 真实 Python 性能数据集规模（37,363 条目 / 69,798 文件 / 79 个库）与 M0 种子库（37,000 / 70,000 / 2 个库）略有差异；真实数据集复测同样留待 M6/独立性能验证。
- M1 起把上述热路径查询落入实际服务层，并用真实 HTTP 差分/压测验证；为 `poster_wall` 标题排序（Python 拼音序）制定缓存/索引方案。
- 若后续必须使用 mattn，需要单独评审交叉编译工具链与镜像体积/许可证，并更新架构与构建矩阵。
