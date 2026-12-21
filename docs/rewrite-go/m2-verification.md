# MovieClaw 纯 Go 重写：M2 独立验收方案与清单

> 验收方：测试（独立于开发实现，只读代码、在一次性环境跑命令、在 PR/item 留验收结论；不改仓库实现、不 push 实现、不合并）。
> 测试基线：`origin/main` @ `ad775a9856fab135d5806fe17bb194b5670feda0`（M1 PR #3 合并后）；分支 `feat/test-m2-verification`；验收资产 `server/acceptance/m2-verify/`（复用 `server/acceptance/m1-verify/` 与 `server/acceptance/differential/`）。
> 冻结契约：`server/contracts/openapi.json` v0.54.0，467 paths / 547 ops，规范哈希前 16 位 `dc322d18334ee750`；schema baseline Alembic head `c4e8a1d7f293`（82 域表 / 8 触发器）。
> **当前状态：验收资产已就绪，尚未钉 head 验收。** 开发 PR #4（`feat/go-m2-library-writes-background`）当前 head `36a5890c6` 自述尚未补齐识别待确认队列、在线刮削/NFO、元数据刷新/重识别、美术图选图，开发正在同一分支补齐；待最终 head 冻结后按本文 §3–§4 全量执行，结论发在 PR 评论（首行 `Tested-head:`）并同步小O。

## 1. 验收范围与边界

M2 = **媒体库写入与后台体系**，并补齐 M1 延后的成员写操作。

**必须验证：**

- PR 声明的端点清单与冻结 OpenAPI / 认证矩阵一致（见 `server/acceptance/m2-verify/declared_endpoints.json`：61 required、54 declared_optional、14 out_of_m2_goals）；未实现/范围外路由不注册、返回统一普通 404（`{"detail":"Not Found"}` + `X-Movieclaw-Spec-Hash` + 安全头），不得 401/405/500 或占位 200/假事件流；
- 纯 Go、`CGO_ENABLED=0`、amd64+arm64 单二进制；冻结 spec 与 schema baseline 字节不变；不改现有 Python 服务端、Web、客户端、CLI 源码、冻结契约与测试资产；
- 源码不得出现 NER / ASR / VAD / PP-OCR / 旧 `.mcplugin` 接口、字段、配置、环境变量、隐藏开关或 TODO/501 占位；
- 鉴权与权限：M2 申请范围匿名 401、成员权限/越权拒绝、仅管理员可访问 jobs/scheduler/SSE；错误信封、安全头、spec hash、i18n；M1 延后成员写操作（创建/编辑/删除/启停/重置密码/登出）可用且成员不可越权；
- 媒体库写入：库列表/创建校验（相对路径、重复名 409 等）/更新/默认库/显示顺序/删除；扫描导入（本地目录扫描、隐藏/系统文件跳过、TV `.strm` 不探测、识别与基础规则解析、统计）；待识别/待确认队列（列表、认领、忽略/恢复、标记花絮、批量操作）；整理/重命名/移动（预览、目标冲突跳过、实际 job 移动、NFO 镜像）；探测（ffprobe 等外部二进制，替身日志/规格/失败降级）；在线刮削（TMDB 等经 fake upstream，配置语言/默认/部分更新/422/恢复、图片/NFO 落盘）；NFO 读写与吸收/回写；回收站/删除（列表/过滤/恢复/单条与批量 purge、删除预览/dry-run/单文件/整条删除）；元数据刷新（条目/库）与重新识别；美术图选图；
- 后台体系：持久化 job 队列与状态/事件、列表/筛选/健康/详情/wait/dismiss/retry/cancel/去重、调度任务默认种子与 GET/PUT 校验/持久化/真实执行、SSE `/api/v1/jobs/stream` 真实事件流（鉴权/响应头/`ready`/实时事件/`Last-Event-ID` 与 `?after=` 重放/心跳/断开不影响服务）、SIGTERM 优雅停机与 SIGKILL 崩溃恢复（`paused`/`recovered`、租约释放、不耗 attempt、同 job 重启成功、无重复活跃 job）；
- Go CI 固定 head 的 `go.yml` 6 个 job 真实执行（fmt-vet/lint/unit/contract/perf-smoke/cross-compile 非跳过、日志含真实命令与测试/构建输出）；
- 同一份 prepared 种子 DB 的独立副本上 Python v0.54 参考 vs Go 候选差分，读写请求零非预期差异（任何批准差异须 `--allow-diff` rationale）；
- **M1 回归**：在另一份未跑 M2 fixture 的独立种子库上运行 M1 live 套件（`--declared server/acceptance/m2-verify/m1_regression_manifest.json`），核心平台/只读库/直链播放/Jellyfin 不回归；
- 真实客户端/浏览器 E2E 为手工项，未执行标 pending，不得写通过；4C8G 性能门槛留 M6，不计入 M2 通过。

**明确不在 M2 通过条件内：**

- NER / ASR / VAD / PP-OCR、旧 Python `.mcplugin` 插件兼容、转码/HLS、Jellyfin 11 条 protected 路由、远程 Worker（留后续里程碑/M4）；
- 4C8G 性能门槛（M6）；真实客户端/浏览器手工 E2E（G11，无证据标 pending）。

## 2. 结论格式与 PR 评论规则

验收结论**先给通过/不通过**，再列缺陷；缺陷写清复现命令/请求、期望、实际、证据文件，并区分**阻断项**与**提示项**。只写“文件存在/脚本可运行”不算验证。

PR 评论（`gh pr comment <n> -R ymstu/MovieClaw`）第一行固定为完整 40 位 head SHA：

```text
Tested-head: <40-hex-headRefOid>
结论：通过 | 不通过

阻断项（N）：
- [Gx] 现象；复现：`...`；期望：...；实际：...；证据：scope.json#/checks/...

提示项（M）：
- ...

已通过门禁：G1 ... G10 ...；G11 真实客户端：通过 | pending(...)；G12 性能：M6 pending
备注：...
```

- 发评论前重新取 `gh pr view <n> -R ymstu/MovieClaw --json headRefOid`，评论中的 SHA 必须是本次实际测试的完整 head；
- 发评论后若 PR 又推送新提交，该结论对新 head **作废**，必须重新拉取、重验、重发；
- 只发测试结论，不 approve、不修改 PR 内容/文件、不合并；
- 证据 JSON 与日志归档到一次性目录并在评论中给出摘要与关键字段，不粘贴密钥/完整种子数据。

## 3. 门禁清单（G1–G13）

| 门禁 | 检查项 | 执行资产 | 阻断标准 | 证据 |
|---|---|---|---|---|
| G1 范围/契约/源码/构建 | 冻结 spec 字节与规范哈希不变；operation 规则；`route_auth_guard.py` 矩阵；37 条严格移除路由仍保留在冻结 spec 且有文档；schema baseline 回放 82 表/head/8 触发器；PR 声明清单合法、不含移除路由、required 核心无静默缺失；PR body 路由存在且无移除路由；git diff 只在允许路径（`server/**`、`docs/rewrite-go/**`、`.github/workflows/go.yml`），不改既有 Python/Web/客户端/CLI/冻结契约/schema/测试资产（`testing.md`、`m1-verification.md`、`m2-verification.md`、`server/acceptance/**`）；源码无移除功能/NER/ASR/OCR/占位/隐藏开关；`gofmt`/`go vet`/`go test -count=1`/native 与 `CGO_ENABLED=0` linux amd64+arm64 静态构建 | `verify_scope.py`、`verify_source_scan.py`、`verify_build.sh` | 任一 blocker 失败；未声明越界路由/移除功能残留；越界改动 | `scope.json`、`source-scan.json`、`build.log` |
| G2 Go CI | 固定 head 的 `go.yml` 运行成功；6 个 job（fmt-vet/lint/unit/contract/perf-smoke/cross-compile）均存在且在该 commit 真实执行、未跳过；日志含实际命令与测试/构建输出 | `verify_ci.py` | run 失败/缺失/job 跳过/日志无真实执行证据 | `ci.json` + 日志摘录 |
| G3 鉴权/权限/成员写操作 | 申请范围匿名 401/成员权限；jobs/scheduler/SSE 仅管理员；错误信封/安全头/spec hash；M1 延后成员写操作（创建/更新/删除/启停/重置密码/登出）可用且成员不可越权；越界/移除/未声明路由统一 404 | `verify_jobs.py` + `verify_sse.py` 鉴权项 + M1 `verify_auth.py` 回归（G10） | 越权可用；移除/越界路由非 404 或占位 200；成员操作语义错误 | `jobs.json`、`sse.json`、`m1-auth.json` |
| G4 库配置与扫描/识别 | 库列表/创建校验（相对路径/重复名 409）/更新/默认库/显示顺序/删除；扫描成功与统计、隐藏/系统文件跳过、TV strm 不探测、识别与基础规则解析、新电影入库、待识别队列认领/忽略/恢复/批量/标记花絮、搜索 | `verify_library_writes.py` G4 项 | 任一核心库写入/扫描/识别断言失败 | `library-writes.json` |
| G5 后台任务/队列/调度/SSE | job 列表/筛选/健康/详情/事件/wait/dismiss/undismiss/dismiss-all/retry/cancel/scan 去重/取消运行中扫描；调度任务默认种子、PUT 校验与持久化、可选真实执行；SSE 鉴权/响应头/ready/实时事件/Last-Event-ID 与 after 重放/断开健康/心跳 | `verify_jobs.py`、`verify_sse.py` | 任一核心 job/调度/SSE 断言失败；空壳事件流或假 200 | `jobs.json`、`sse.json` |
| G6 探测/刮削/元数据/NFO/重识别 | ffprobe 规格与调用日志、伪上游 TMDB 请求与配置语言/图片/NFO 镜像；NFO 吸收/回写；scrape 配置默认/部分更新/422/恢复；条目与库元数据刷新 job；重新识别预览/执行；美术图选图 | `verify_library_writes.py` G6 项 | 任一探测/刮削/NFO/刷新/重识别断言失败；未按配置访问上游 | `library-writes.json`、`ffprobe.jsonl`、`upstream.jsonl` |
| G7 整理/回收站/删除 | 整理预览目标路径与冲突 skipped、预览不修改磁盘；实际整理 job 移动文件、镜像 NFO、更新路径；回收站列表/过滤/恢复/单条 purge/批量 purge；删除预览 dry-run 不删盘、单文件删除、整条 item 删除 | `verify_library_writes.py` G7 项 | 任一整理/回收站/删除断言失败；预览产生副作用 | `library-writes.json` |
| G8 重启恢复 | SIGTERM 优雅停机：运行中 scan 回 `queued` + `paused` 事件 + 释放租约，重启后同一 job 成功且调度设置保留；SIGKILL：DB 保留 `running`+租约，回拨租约时间重启后记录 `recovered` 事件、同一 job 成功且不耗 attempt、锁释放、无重复活跃 job；最终 SIGTERM 干净退出 | `verify_restart.py` | 任一停机/恢复/租约/重复 job 断言失败 | `restart.json`、`restart-server.log` |
| G9 差分 | 同一份 prepared fixture DB 的独立副本分别启动 Python v0.54 参考与 Go 候选；`baseline`（M1 回归只读）恒选、`required` 无清单时/声明后启用、`declared_optional` 仅声明后启用；覆盖只读 API、临时库 write flow 与 scrape 配置部分更新；可选伪上游请求日志对比；归一化仅 M2 时间戳/生成 job id | `verify_differential_m2.py` + `m2_requests.json` | 任一非预期差异/请求错误；归一化规则变更未说明；批准差异无 rationale | `diff.json`、上游日志摘要 |
| G10 M1 回归 | 在未跑 M2 `prepare_fixture.py` 的独立 seed 库上执行 M1 live 套件（auth/library/playback/jellyfin），传入 `m1_regression_manifest.json`（M1 required 41 + `GET /api/v1/jobs`、`GET /api/v1/jobs/stream`）；M1 平台/只读库/直链播放/Jellyfin 不回归；jobs/stream 不被 M1 探针误判为应为 404 | M1 `verify_auth.py`、`verify_library.py`、`verify_playback.py`、`verify_jellyfin.py` | 任一 M1 回归套件失败 | `m1-auth.json`、`m1-library.json`、`m1-playback.json`、`m1-jellyfin.json` |
| G11 真实设备/浏览器 E2E | 真实客户端/浏览器对 M2 写入流程（扫描/整理/刮削结果、回收站/删除交互）与任务事件流（job 进度/SSE 实时刷新）的手工 E2E | 手工 + 证据归档 | 未执行则标 pending 不计通过；发布前兼容问题按严重度记阻断/提示 | 日志/截图/HAR |
| G12 性能/基准 | 4C8G 性能与基准门槛属 M6；M2 只要求 CI `perf-smoke` 真实执行与本地构建/测试 sanity | CI `verify_ci.py` + 本地 build | 不计入 M2 通过；4C8G 留 M6 | `ci.json` 摘要 |
| G13 测试资产/文档/CI | 验收资产自检（Python 语法/`--help`、JSON 有效、fixture 冒烟、M1 回归清单可加载、文档涵盖 G1–G13 与执行步骤/结论口径）；测试资产改动仅在测试分支/PR，不混入实现 PR | 自检命令 + `verify_scope.py` git diff 检查 | 自检命令失败；实现 PR 改动测试资产 | 自检输出、`scope.json` |

## 4. 一次性验收流程摘要

完整命令、候选启动模板与注意事项见 `server/acceptance/m2-verify/README.md` §4。关键顺序：

1. 固定 PR head 完整 SHA，确认工作树干净（`git status`）；用 `go run ./cmd/seeddb -profile acceptance -data-dir <base>/base-data -out <base>/base-data/movieclaw.db` 生成验收种子库；
2. 对 base DB **只运行一次** `prepare_fixture.py --profile manifest`，产出 fixture state 与共享 media 目录（含 NFO/媒体树/回收站/种子 job）；
3. 启动伪上游 `fake_upstream.py --fixture server/acceptance/m2-verify/fixtures/fake_upstream_m2.json`，并将候选/参考的 `TMDB_*` 指向它；候选 `PATH` 最前放 `server/acceptance/m2-verify/bin`（ffprobe 替身），设置 `M2_FFPROBE_LOG` 与 `M2_FFPROBE_DELAY=0.2`；
4. 每个 live 套件启动前把 prepared DB 目录复制为**独立 fresh 副本**（差分另备 ref/cand 两份）；
5. 先跑静态门禁 G1 与 G2 CI（`verify_ci.py --head <完整SHA>`）；再按 fresh DB 依次运行 G3/G5 jobs、G5 SSE、G4/G6/G7 library writes、G8 restart；G9 差分使用 ref/cand 新副本；G10 M1 回归另用一份**未 prepare 的** seed 库与 M1 套件 + `m1_regression_manifest.json`；
6. G11 真实客户端/浏览器手工 E2E 能补证据则归档，否则标 pending；G12 记录 4C8G 留 M6；
7. 归档各脚本 JSON 与日志，重新取 head SHA 后在 PR 发 `Tested-head:` 评论，并向小O 汇报结论/缺陷清单。

凭据 profile：`manifest` 用于 `seed_manifest` 种子（`admin/s3cret-pass`、`family/family-pass-1`、server_id `0123456789abcdef0123456789abcdef`）；`dev-seed` 用于 Go `seeddb` 默认 profile（`admin/movieclaw-m0-pass`、`viewer/movieclaw-m0-pass`、server_id `e1d187256d85e3ee74d5c4b76d7c8e8e`）。M2 fixture 与脚本默认按 `manifest` profile + `seeddb -profile acceptance` 设计；两处 profile 必须一致。**live 脚本只能指向一次性数据库，禁止生产数据。**

## 5. 测试资产就绪自检（基线 `origin/main` @ `ad775a985`）

以下自检只证明**验收资产**可用，不代表开发 M2 PR 通过；实际结论待最终 head 按 §3 全量执行填写。

| 检查 | 命令 | 结果 |
|---|---|---|
| Python 语法/参数 | `python3 -m py_compile server/acceptance/m2-verify/*.py` + 各脚本 `--help` | **PASS**：9 个脚本均退出 0 |
| JSON 夹具/清单 | 解析 `declared_endpoints.json`、`m2_requests.json`、`fixtures/fake_upstream_m2.json`、`m1_regression_manifest.json` | **PASS**：61 required / 54 declared_optional / 14 out_of_m2_goals；差分请求 47 条（35 required + 12 baseline）；伪上游 28 路由；M1 回归清单 43 条（26 api + 17 jellyfin）可被 `m1-verify/common.load_declared` 读取 |
| 静态范围/契约 | `python3 server/acceptance/m2-verify/verify_scope.py --repo . --skip-git` | **PASS**：`checked=15 failures=0 warnings=0`；冻结 spec 哈希/规范字节、操作规则、矩阵、移除文档、schema 回放（82 域表/head `c4e8a1d7f293`/8 触发器）、模板有效 |
| 源码移除/占位扫描 | `python3 server/acceptance/m2-verify/verify_source_scan.py --repo .` | **PASS**：`scanned_files=62 findings=0`；18 条 warning 均在既有 `_test.go` 测试文件内（自测移除 token 清单） |
| fixture 冒烟 | `(cd server && go run ./cmd/seeddb -profile acceptance ...)` 后运行 `prepare_fixture.py --profile manifest` | **PASS**：生成确定性电影/剧集/待识别/隐藏媒体树、回收站 3 行、`m2-failed-job`/`m2-queued-job` 种子任务与 fixture state |
| ffprobe 替身 | `M2_FFPROBE_LOG=... bin/ffprobe ...` 对 fixture 电影与 `.strm` | **PASS**：mkv 返回固定流/章节并写 JSONL 日志；`.strm` 确定性失败 rc=1 |

## 6. 已固定口径与歧义处理

1. **冻结 spec 保留 37 条移除路由/旧字段**（v0.54.0 字节兼容）：stock `run_m0_static.py`/`contract_guard.py` 预期失败，不作为 M2 静态门禁；`verify_scope.py` 独立校验冻结字节/矩阵/文档/schema/模板/源码扫描，live 脚本断言移除/越界/未声明路由统一 404 并带 spec hash 与安全头。
2. **M2 模板与声明清单**：`declared_endpoints.json` 中 61 required 为 M2 核心写入/后台/SSE/scrape 配置/成员写操作，54 declared_optional 为可选扩展，14 out_of_m2_goals 为后续里程碑（NER/ASR/OCR、转码/HLS、Jellyfin 11 protected、远程 Worker 等）。未声明/未实现端点不得注册或返回占位 200；PR 声明清单与 body 路由不一致按 G1 阻断。
3. **M1 回归清单**：`m1_regression_manifest.json` = M1 模板 required 41 条 + `GET /api/v1/jobs` + `GET /api/v1/jobs/stream`（共 43 条）。它只用于 G10 M1 套件的 `--declared`，避免 M1 auth/404 探针把 M2 新增 jobs/stream 当作应为 404 的 M1 越界路由；不要传给 M2 `verify_scope.py` 作为 PR 声明清单。
4. **fixture 合成媒体**：64 KiB 确定性文件与 `bin/ffprobe` 替身只用于规格/日志/行为断言，不是可解码视频；真实客户端/刮削站点验收需手工证据并记录文件哈希。
5. **差分边界**：归一化仅追加 M2 运行期随机时间戳与生成的 job ID；`scheduled-tasks` 描述/注册表可能因实现语言不同而不一致，已从差分模板排除并由 `verify_jobs.py` 正向验证；任何额外业务字段差异必须由 `--allow-diff` 带 rationale 并写进报告/PR 评论，否则阻断。
6. **脚本状态影响**：`verify_jobs.py`、`verify_sse.py`、`verify_library_writes.py`、`verify_restart.py` 均会改库/媒体/回收站/job，必须使用独立 fresh DB 副本；`verify_differential_m2.py` 两侧必须 `SCHEDULER_ENABLED=false`，其余依赖调度的套件按 README 设为 `true`。
7. **E2E/性能口径**：G11 真实客户端/浏览器 E2E 未执行标 pending，不计通过；G12 4C8G 性能属 M6，不计入 M2 通过；M2 只做 CI `perf-smoke` 真实执行与本地构建/测试 sanity。

## 7. 最终验收结果（待最终 head 冻结后填写）

| 门禁 | 状态 | 证据 |
|---|---|---|
| G1 范围/契约/源码/构建 | pending | `scope.json`、`source-scan.json`、`build.log` |
| G2 Go CI | pending | `ci.json` |
| G3 鉴权/权限/成员写操作 | pending | `jobs.json`、`sse.json`、`m1-auth.json` |
| G4 库配置与扫描/识别 | pending | `library-writes.json` |
| G5 后台任务/队列/调度/SSE | pending | `jobs.json`、`sse.json` |
| G6 探测/刮削/元数据/NFO/重识别 | pending | `library-writes.json`、`ffprobe.jsonl`、`upstream.jsonl` |
| G7 整理/回收站/删除 | pending | `library-writes.json` |
| G8 重启恢复 | pending | `restart.json`、`restart-server.log` |
| G9 差分 | pending | `diff.json` |
| G10 M1 回归 | pending | `m1-auth.json`、`m1-library.json`、`m1-playback.json`、`m1-jellyfin.json` |
| G11 真实设备/浏览器 E2E | pending（手工，不计通过） | 日志/截图/HAR |
| G12 性能/基准 | pending（留 M6） | `ci.json` 摘要 |
| G13 测试资产/文档/CI | **资产就绪**（待每个最终 head 复跑实现 PR diff 检查） | 本文 §5 自检输出、`scope.json` |

**当前结论：待验收** —— 在最终 head 转来前不做通过/不通过结论；PR #4 当前 head `36a5890c6` 范围未齐，不钉 head 验收。
