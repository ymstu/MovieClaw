# MovieClaw 纯 Go 重写：M1 独立验收方案与结论

> 验收方：测试（独立于开发实现，只读代码、在一次性环境跑命令、在 PR/item 留验收结论；不改仓库实现、不 push 实现、不合并）。
> 测试基线：`origin/main` @ `c2fd44525`（含 M0 合并 `a9e299ea5`）；分支 `feat/test-m1-verification`。
> 冻结契约：`server/contracts/openapi.json` v0.54.0，467 paths / 547 ops，规范哈希 `dc322d18334ee750`，文件 SHA-256 `27d4ac88d62deffbd8d78acb6e94280c5964f85e9328db4bb0d2c6a656e8a2a5`；schema baseline Alembic head `c4e8a1d7f293`（82 域表 / 8 触发器）。
> **当前状态：已完成 M1 PR #3 复验，结论「不通过」（剩 1 项新回归阻断）。** 被验 head：`db42c2400b92e082351b7f3cfd56cd8b22f0d0c5`（验收前后均确认未变）。上一轮 head `8efb946e84700045169438625fbf93873842451f` 的 16 项阻断已逐项复核，除本次新引入的 Jellyfin `/UserViews` 缺失「合集」虚拟视图外均已修复；证据归档于 `/tmp/m1-accept2/`，结论已发 PR #3（首行 `Tested-head:`）。G9 真实客户端/浏览器 E2E 未执行，标 pending，不计通过；4C8G 性能留 M6。

## 1. 验收范围与边界

M1 = 平台核心 + 只读媒体库 + 直链播放/Jellyfin 最小闭环。

**必须验证：**

- PR 声明端点清单与冻结 OpenAPI / Jellyfin 矩阵一致（见 `server/acceptance/m1-verify/declared_endpoints.json`：41 required 核心、72 declared_optional、9 out_of_m1_goals）；
- M1 范围外/未实现路由不注册、返回统一普通 404（`{"detail":"Not Found"}` + `X-Movieclaw-Spec-Hash` + 安全头），不是 401/405/500/占位 200；
- 无 NER/ASR/PP-OCR/旧 Python 插件接口、字段、配置、环境变量、隐藏开关、TODO/占位实现；
- 不改现有 Python 服务端、Web、客户端、CLI 源码；冻结 spec 与 schema baseline 字节不变；
- 鉴权/成员权限/能力开关/设置；错误信封、i18n、安全响应头、spec hash；
- 只读媒体库：列表、首页海报墙、详情、搜索、分页/过滤/排序；成员可见性与根路径脱敏；
- 直链播放与 STRM：`decide`/`sessions`/`external-link`，`GET/HEAD` stream、Range（单段/开放/后缀/多段）、416/400、token 鉴权/越权/路径安全、302 重定向、客户端取消不拖垮服务；
- Jellyfin 最小接口：`/` 与 `/emby` 双挂载，公开身份/版本/登录/6 种 token 位置/重登吊销、`/Users/Me`、`/UserViews`、`/Items`、`/Items/Counts`、条目详情、`PlaybackInfo`、`/Videos/{id}/stream`；未声明/越界矩阵路由正常 404；
- Go CI job 真实执行（非跳过/空壳），本地构建/单测/`CGO_ENABLED=0` 交叉构建；
- Python v0.54 参考 vs Go 候选差分零非预期差异；
- 真实客户端/浏览器 E2E 手工证据（若无法执行标 pending，不得写通过）；4C8G 性能留 M6，不计入 M1 通过。

**明确不在 M1 通过条件内：**

- 转码/HLS/转码取消（M4）；SSE job stream 可延后 M2；
- 真实客户端画面解码使用真实媒体文件的验证（自动化 fixture 为字节级校验文件，见 §6）；
- 4C8G 性能门槛（M6）。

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

已通过门禁：G1 ... G8 ...；G9 真实客户端：通过 | pending(...)
备注：...
```

- 发评论前重新取 `gh pr view <n> -R ymstu/MovieClaw --json headRefOid`，评论中的 SHA 必须是本次实际测试的完整 head；
- 发评论后若 PR 又推送新提交，该结论对新 head **作废**，必须重新拉取、重验、重发；
- 只发测试结论，不 approve、不修改 PR 内容/文件、不合并；
- 证据 JSON 与日志归档到一次性目录并在评论中给出摘要与关键字段，不粘贴密钥/完整种子数据。

## 3. 门禁清单（G1–G9）

| 门禁 | 检查项 | 执行资产 | 阻断标准 | 证据 |
|---|---|---|---|---|
| G1 范围/契约/源码/构建 | 冻结 spec 字节与规范哈希不变；operation 规则；`route_auth_guard.py` 矩阵；37 条严格移除路由仍保留在冻结 spec 且有文档；schema baseline 回放 82 表/head/8 触发器；PR 声明清单合法且不含移除路由、required 核心无静默缺失；PR body 路由存在且无移除路由；git diff 只在允许路径、不改 Python/Web/客户端/CLI/冻结契约/schema/测试基线与验收资产；源码无移除功能/占位/隐藏开关 token；`gofmt`/`go vet`/`go test -count=1`/native 与 `CGO_ENABLED=0` linux amd64+arm64 构建 | `verify_scope.py`、`verify_source_scan.py`、`verify_build.sh` | 任一 blocker 失败；未声明的 NER/ASR/PP-OCR/旧插件残留；越界改动 | `scope.json`、`source-scan.json`、`build.log` |
| G2 安全头/信封/i18n | 所有响应（含 Jellyfin 与 404）带安全头（nosniff / DENY / no-referrer / CSP `frame-ancestors 'none'`）；`/api/v1` 带 `X-Movieclaw-Spec-Hash`；错误信封 `success=false/code/message`；`Accept-Language` 多语言矩阵与 `Content-Language` | `verify_auth.py`（含 Jellyfin 脚本内断言） | 安全头缺失/错误；错误结构或本地化错误 | `auth.json`、`jellyfin.json` |
| G3 鉴权/成员/越界 | 登录/登出/session 吊销/Cookie 属性/错误密码与参数校验；成员 CRUD、能力开关、库白名单、禁用/启用、重置密码、sign-out、删除；声明范围匿名 401/成员权限；严格移除 + out-of-M1 + 未声明样例路由统一 404 | `verify_auth.py` | 越权可用；移除/越界路由非 404 或占位 200；成员操作语义错误 | `auth.json` |
| G4 只读媒体库 | `/libraries` 形状/筛选/成员可见性/路径脱敏；库详情与未知 404；海报墙行形状、分页稳定、limit/offset 校验、排序/过滤/无效参数、空安全；条目详情与未知 404；剧集/集；`/search/library` 命中形状/校验/默认成员 `allow_search=false` 拒绝 | `verify_library.py` | 任一核心查询/分页/过滤/搜索/权限断言失败 | `library.json` |
| G5 直链播放/STRM | `decide`（file/item/strm/未知/匿名）；`sessions`（tier0、`session_id=null`、相对签名 URL）；`external-link`（绝对 URL、文件名段、标题/时长/起点/过期）；直链流全量字节、`Content-Type`/`Accept-Ranges`/长度、206 单段/开放/后缀/多段、HEAD、416/400、缺失/篡改/跨文件 token、路径穿越、安全头；STRM 302（GET/HEAD 不跟随、空 body）；异常断开不挂服务 | `prepare_fixture.py` + `verify_playback.py` | 任一播放/流/Range/鉴权/重定向断言失败 | `playback.json` |
| G6 Go CI | 固定 head 的 `go.yml` 运行成功；6 个 job（fmt-vet/lint/unit/contract/perf-smoke/cross-compile）均存在且在该 commit 上真实执行、未跳过；日志含实际命令与测试/构建输出（unit 测试结果、contract 导出校验、perf 基准、`file dist/...` 产物） | `verify_ci.py` | run 失败/缺失/job 跳过/日志无真实执行证据 | `ci.json` + 日志摘录 |
| G7 Jellyfin 最小面 | 双挂载公开身份与版本（Infuse/VidHub 10.10.7；其余 12.1.0）、转发 origin、Ping GET/POST、Users/Public、Branding、QuickConnect；身份头缺失 400、错误密码 401、登录形状、成员非管理员登录、同 DeviceId 重登吊销旧 token、6 种 token 位置、缺失/无效 token 401 空 body；`/Users/Me`、`/UserViews`、`/Items` 分页/类型/ids/fields、`/Items/Counts` 12 键、条目详情（本地 + STRM 浏览模式）、`PlaybackInfo` GET/POST 直链标志/STRM 解析/未知 mediaSourceId/未知 item、stream 全量/HEAD/Range/416/400/token/STRM 302；矩阵内未声明/越界路由双挂载 × 匿名/已登录全量正常 404 | `prepare_fixture.py` + `verify_jellyfin.py` | 任一核心 Jellyfin 断言失败；越界路由非 404/占位 200 | `jellyfin.json` |
| G8 差分 | 同一份 prepared fixture DB 的两个副本分别启动 Python v0.54 参考与 Go 候选，展开 M1 请求模板（51 required + 声明后启用的 optional）逐请求比对状态码/`content-type`/归一化 JSON；默认零非预期差异；批准差异须 `--allow-diff` 带 rationale | `verify_differential.py` + `m1_requests.json` | 任一非预期差异/请求错误；归一化规则变更未说明 | `diff.json` |
| G9 真实客户端/性能感知 | Infuse/Swiftfin/VidHub 或浏览器对候选做手工 E2E（步骤见 `server/acceptance/m1-verify/README.md` §8）；M1 不做 4C8G 性能判定（M6） | 手工 + 证据归档 | M1 发布前真实客户端兼容问题按严重度记阻断/提示；未执行则标 pending 不计通过 | 客户端日志/截图/HAR |

## 4. 一次性验收流程摘要

完整命令与注意事项见 `server/acceptance/m1-verify/README.md` §4–§5。关键顺序：

1. 固定 PR head 完整 SHA，确认工作树干净（`git status`），生成小型种子库：`go run ./cmd/seeddb -data-dir <base>/base-data -items 120 -files 240`；
2. 对 base DB **只运行一次** `prepare_fixture.py`，产出 fixture state 与共享 media 目录；
3. 启动服务前把 prepared DB 复制为独立的 ref/cand 副本（保证 ID/统计/时间戳/路径一致）；
4. 先跑静态门禁 G1 与 CI G6；再启动候选跑 G2/G3/G4/G5/G7；最后用干净 ref/cand 副本启动 Python 参考跑 G8；
5. 归档每个脚本的 JSON 与日志，按 G9 手工验证或标 pending；
6. 重新取 head SHA 后发 `Tested-head:` PR 评论，并向协调者（小O）汇报结论/缺陷清单。

凭据 profile：`manifest` 用于 `seed_manifest` 种子（`admin/s3cret-pass`、`family/family-pass-1`、server_id `0123456789abcdef0123456789abcdef`）；`dev-seed` 用于 Go `seeddb`（`admin/movieclaw-m0-pass`、`viewer/movieclaw-m0-pass`、server_id `e1d187256d85e3ee74d5c4b76d7c8e8e`）。**live 脚本只能指向一次性数据库，禁止生产数据。**

## 5. 测试资产就绪自检（基线 `origin/main` @ `c2fd44525`）

验证脚本在当前基线 main 上无需 M1 实现即可检查的静态项：

| 检查 | 命令 | 结果 |
|---|---|---|
| 静态范围/契约 | `python3 server/acceptance/m1-verify/verify_scope.py --repo . --skip-git` | **PASS**：`checked=15 failures=0 warnings=0`；冻结 spec 哈希/规范字节、操作规则、矩阵守护、移除路由文档、schema 回放（82 域表/head `c4e8a1d7f293`/8 触发器）、模板 122 条均有效 |
| 源码移除/占位扫描 | `python3 server/acceptance/m1-verify/verify_source_scan.py --repo .` | **PASS**：`scanned_files=45 findings=0`；18 条 warning 均在现有 `_test.go` 测试文件内（自测移除 token 清单），非生产代码 |
| fixture 准备冒烟 | `go run ./cmd/seeddb -data-dir <tmp>/data -items 20 -files 40` 后运行 `prepare_fixture.py ... --profile dev-seed` | **PASS**：生成 playable item/file `21/41` 与 strm item/file `22/42`，media 文件 16384B/30B，库统计正确增量 |
| 差分请求模板 | `verify_differential.py` 展开/范围自检（fixture state 示例） | **PASS**：`m1_requests.json` 共 56 条（51 required + 5 declared_optional），全部引用冻结 spec operation 或 Jellyfin 矩阵模板；默认选中 51 条 required，5 条 optional 仅声明后启用 |
| 脚本编译/参数 | `python3 -m py_compile server/acceptance/m1-verify/*.py` + 各脚本 `--help` | **PASS** |

说明：以上仅证明**验收资产**可用，不代表 M1 开发 PR 通过；M1 实际结论待 PR 到达后按 §3 全量执行填写。

## 6. 已固定口径与歧义处理

1. **冻结 spec 保留 37 条移除路由/旧字段**（v0.54.0 字节兼容）：stock `run_m0_static.py`/`contract_guard.py` 预期失败，不作为 M1 静态门禁；`verify_scope.py` 独立校验冻结字节/矩阵/文档/schema/源码扫描，live 脚本断言移除路由统一 404 并带 spec hash 与安全头。
2. **Jellyfin 可选/越界路由**：M1 Go 只要求核心最小面；`/Plugins`、`/Packages`、`/System/Info`、`/Items/Filters`、`/Users/{id}`、图片、Latest/Search 等为 `declared_optional` 或越界。未声明时双挂载匿名/已登录必须是普通 404；若真实客户端（如 Infuse 验证媒体库会探测 `/Plugins`、`/Packages`）因此失败，记录为客户端兼容阻断/提示项，由 PR 显式声明并实现，禁止占位 200。已声明的 optional 端点目前只排除出 404 探测，PR 验收时需补针对性断言或手工验证。
3. **Jellyfin 细节口径**：STRM 条目详情为浏览模式（`Protocol=Http`、`IsRemote=true`、`Path` 为 `.strm` 路径、无 `Container`）；`PlaybackInfo` 解析真实 URL 且 `Container` 取 URL 扩展名（`mkv`）；`/Branding/Css` 为空 body + `text/css`；`/Items` 的 `ids`、路径大小写不敏感、PascalCase query、`searchTerm` 在脚本中记 warning（主 API 搜索仍是 G4 阻断项）；`PlaySessionId`/token 随机与过期无法黑盒伪造，stream token 过期由 Go 单测/差分覆盖并在报告中记 skip。
4. **脚本状态影响**：`verify_auth.py` 会创建/删除临时成员 `m1member*` 并产生登录设备行，改变 `device_count`；差分与 Jellyfin 必须使用 fresh DB 副本或先于其运行。`verify_auth.py` 不修改默认成员密码。
5. **fixture 合成媒体**：`m1-playable.mp4` 为 16 KiB 确定性字节，用于精确流/Range/302 断言，不是可解码视频；真实客户端画面验证需手工替换为真实短视频并记录文件 SHA-256。
6. **差分归一化**：只追加运行期随机键 `PlaySessionId`、`instance_id` 为 `<opaque-id>`（与 `server_id` 同类）；业务字段差异不得加入忽略列表，确需批准的差异必须通过 `--allow-diff` 写明 `id`/`path`/`rationale` 并在报告与 PR 评论中列出。
7. **性能与范围延后**：4C8G 性能门槛属 M6；转码/HLS/取消属 M4；SSE job stream 可延后 M2；均不阻塞 M1（但不得用占位响应/开关伪装实现）。

## 7. 最终验收结果（复验 M1 PR #3 @ db42c240）

| 项目 | 结果 | 证据（`/tmp/m1-accept2/`） |
|---|---|---|
| PR / head SHA | ymstu/MovieClaw#3 @ `db42c2400b92e082351b7f3cfd56cd8b22f0d0c5`（OPEN/MERGEABLE/CLEAN） | `gh pr view 3` |
| G1 范围/契约/源码/构建 | **PASS（1 warning）**：scope `checked=26 failures=0 warnings=1`；source scan `scanned=62 findings=0`（18 条测试文件既有 warning）；build `RESULT: PASS`（gofmt/vet/test、native arm64、CGO_ENABLED=0 linux amd64/arm64 静态 ELF）。Jellyfin 实际注册 74（13 public + 61 protected），PR body 与 `docs/rewrite-go/architecture.md` 均改为 74 并逐条列出 11 条 M4 未注册 protected 模板，与源码一致；3 条 HLS 路由保持空 body 404 | `scope.json`、`source-scan.json`、`build.log` |
| G2 安全头/信封/i18n | **PASS**（auth 套件 24 项及各 live 套件响应断言） | `auth.json` |
| G3 鉴权/成员/越界 | **PASS** `checked=24 failures=0 warnings=0`；成员越权 403 现返回 `errors.auth.adminRequired` 完整信封，库未知 404 返回 `errors.library.configMissing`（带 `id` 参数） | `auth.json`、`defect-probes.json` |
| G4 只读媒体库 | **PASS** `checked=38 failures=0 warnings=0`（使用 declared 清单口径；5 项校验均 422） | `library.json`、`defect-probes.json` |
| G5 直链播放/STRM | **PASS** `checked=47 failures=0 warnings=0`；`decide` 非直连 200 tier3 `hls-fmp4`、`audio.channels=2`；`sessions` 与参考一致；`external-link` 合法转发头生效、畸形 `javascript` 被忽略回退 http；畸形 Range 400；STRM `file_name` `.mp4` 且 302 空 body | `playback.json`、`defect-probes.json` |
| G6 Go CI | **PASS** `checked=30 failures=0`；head `db42c240` run `50904960714` 6 个 job 全部 success 且日志有真实执行证据（fmt+vet、lint `0 issues`、unit、contracts、perf smoke、cross-compile） | `ci.json` |
| G7 Jellyfin 最小面 | **FAIL** `checked=69 failures=2`：`GET /UserViews` 与 `/emby/UserViews` 返回 `TotalRecordCount=2`，缺虚拟「合集」（`CollectionType=boxsets`，`Type=CollectionFolder`）视图；参考始终返回 3 项。其余 67 项通过（版本选择、转发 origin、`/Items` 类型过滤、STRM 详情/PlaybackInfo、未知 mediaSourceId、`/Branding/Css` 空 body、ids/PascalCase query 归一化等） | `jellyfin.json`、`defect-probes.json`、`probe-race-userviews.json` |
| G8 差分 | **FAIL**：原始 run 因参考侧 fixture `$.data.scraping` 竞态出现 2–3 个差异；按 `allow-port.json` + `allow-fixture-race.json`（仅批准端口派生字段 `WebSocketPortNumber` 与 raw-SQL fixture 详情 `$.data.scraping`/`scraping_phase` 参考竞态）重跑 `checked=61 failures=2`（`requests=56 passed=54 failed=2`），**剩余唯一非预期差异为 `diff.jellyfin-user-views`**（参考 3 项 vs 候选 2 项） | `diff.json`、`diff-approved-race.json`、`allow-port.json`、`allow-fixture-race.json` |
| G9 真实客户端/性能感知 | **pending**（Infuse/Swiftfin/VidHub/浏览器手工 E2E 未执行，不计通过）；4C8G 性能属 M6 | — |

**阻断项（1）：**

1. **[G7/G8，新回归] Jellyfin `/UserViews`（`/` 与 `/emby` 双挂载）缺少虚拟「合集」视图**。复现：`GET /UserViews`（Jellyfin token，fixture 库 `collection` 表 0 行）。期望（Python v0.54 参考及上一轮 Go 行为）：`TotalRecordCount=3`，`Items` 含 `验收电影库(movies)`、`验收剧集库(tvshows)`、`合集(boxsets, Id=4d430000000000000000000300000000, Type=CollectionFolder, ParentId=4d430000000000000000000200000000)`；实际：`TotalRecordCount=2`，仅含两个库视图，缺 `合集`；`/emby/UserViews` 同样复现。根因：新 head 在 `server/internal/httpapi/m1_jellyfin.go:1204-1211` 新增 `collectionsExist()`（只查 `collection` 表行数），并在 `jfUserViews`（1645-1652）改为仅当 `hasCollections` 才追加 `jfCollectionsViewDTO`；上一轮及参考实现始终返回该虚拟合集视图。验收脚本 `verify_jellyfin.py` 已补回归断言（`jellyfin.user_views` / `jellyfin.user_views_emby` 均 FAIL）；差分 `diff.jellyfin-user-views` 报 `$.Items` length 3 vs 2。证据：`jellyfin.out`、`probe-race-userviews.json`、`diff-approved-race.out`、`defect-probes.json`。

**上一轮（8efb946e）阻断项复核（均已解决）：**

- G1/G5：`decide` 非直连能力由 `501 NOT_IMPLEMENTED` 改为契约内 `200 data.outcome=plan, tier=3, container=hls-fmp4`，视频 `h264` 高度与参考一致（`hevc` 1080p 请求得 `height=1080`，`max_height=480` 请求与参考同为 `height=1080`）；`transcodeUnsupported` 移除；`source-scan` 0 findings；`POST /api/v1/playback/sessions` 已注册并与参考差分一致（3 个差分会话请求通过）。
- G3：成员 `GET /api/v1/members` 403 现为 `{"success":false,"code":"FORBIDDEN","message":"该操作需要管理员权限","message_key":"errors.auth.adminRequired","params":{}}`；库未知 404 消息/参数与参考一致。
- G4：offset=-1、rating_gte=11、search limit=0/101、q>100 均返回 422 信封，详细字段（`type/location/message/input`）与参考一致。
- G5：`decide` 直连 `audio.channels=2`；`external-link` 合法 `X-Forwarded-Host/Proto` 生效为 `https://nas.example.com:8443/...`，畸形 `javascript` 回退 `http://127.0.0.1:18002/...`；畸形 `Range` 返回 400 `"Only support bytes range"`；STRM `external-link` 为 `file_name=m1-playable.mp4`；STRM GET 302 body 为空。
- G7：Infuse/VidHub UA 与 Infuse 身份头均返回 `10.10.7`；合法转发 origin 解析为 `https://192.168.1.50:3000`；`/Items` 根查询按 `IncludeItemTypes=Movie` 返回电影并正确分页；STRM 详情 `Protocol=Http/IsRemote=true/无 Container`，PlaybackInfo `Protocol=Http/Path=https://pan.example.com/a.mkv/Container=mkv/ETag` 与参考一致；未知 mediaSourceId PlaybackInfo 返回空 `MediaSources` + `NoCompatibleStream`，stream 返回 404；`/Branding/Css` 空 body；`ids` 与 PascalCase query 归一化通过。
- G1 范围：PR body/architecture 与实际注册一致（74 = 13 public + 61 protected；11 条 M4 未注册清单一致；3 条 HLS 404 空 body）。
- G8：除 `$.WebSocketPortNumber` 端口派生差异与上述 `UserViews` 回归外，无其他非预期差异。

**参考侧 `$.data.scraping` 竞态说明（不属候选缺陷，未改实现）：**

- 复现：对 raw-SQL fixture 条目 `3`/`4` 连续请求 `GET /api/v1/libraries/1/items/{id}` 8 次（`probe-race-userviews.json`）：参考侧条目 3 出现 `scraping=true, scraping_phase="拉取 TMDB 档案"` 6/8 次、false 2/8；条目 4 为 true 5/8、false 3/8；种子条目 1/2（有 `media_metadata` 行）始终 false；候选始终 false。原因：`prepare_fixture.py` 以 raw SQL 插入的 fixture 条目没有 `media_metadata` 行，参考 `layered_item_meta` 在详情请求中触发后台 TMDB 刮削（无 Key 时很快失败），响应字段读取与后台任务存在时序竞态；候选只读实现稳定返回 false。本次差分以 `/tmp/m1-accept2/allow-fixture-race.json` 仅对这两个 fixture 详情请求批准 `$.data.scraping` / `$.data.scraping_phase`，并在报告中明示；未改动候选或修改业务归一化规则。

**提示项：**

- **[G1 scope warning]** 必需核心端点中成员写操作（`POST/PUT/DELETE /api/v1/members...`、status、sign-out、reset-password）未纳入 M1 声明/实现，PR body 明确推迟到后续里程碑并保持普通 404，按资产 warning 口径不阻塞 M1；请保持范围声明与实际一致。
- **[G9]** 真实客户端/浏览器 E2E 未执行，标 pending，不计通过；4C8G 性能留 M6，不计入 M1。
- **[测试资产更新]** 复验仅改动测试方资产（未改实现）：在 `verify_jellyfin.py` 的 `user_views` 断言中新增虚拟「合集」boxsets 视图回归检查；其余沿用上一轮已校准资产（`verify_ci.py` provider 显示名对齐、`verify_build.sh` 去掉 `--help` 探测、`prepare_fixture.py` 补搜索索引、`verify_auth.py` 扁平 health/Jellyfin token、`verify_jellyfin.py` 匿名受限命名空间空 401/`SupportsTranscoding` 与参考一致、`verify_library.py` 成员搜索 warning）。上一轮（`8efb946e`）更早的 16 项阻断与证据保留在历史记录中，不在本次重复列出。
