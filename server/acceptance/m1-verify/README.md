# M1 独立验收资产（`server/acceptance/m1-verify/`）

本目录是 MovieClaw Go 重写 **M1（平台核心 + 只读媒体库 + 直链播放/Jellyfin 最小闭环）** 的独立验收脚本与说明。所有脚本只用 Python 3 标准库（外加 Go 工具链与 `gh`/`git`），不导入 Go 或 Python 服务实现代码；**只允许对一次性种子库/一次性数据目录运行**，禁止指向生产实例。

冻结基线：`server/contracts/openapi.json`（467 paths / 547 ops，规范哈希前 16 位 `dc322d18334ee750`，文件 SHA-256 `27d4ac88d62deffbd8d78acb6e94280c5964f85e9328db4bb0d2c6a656e8a2a5`，`info.version=0.54.0`）；Jellyfin 矩阵 85 模板 / 70 路径；Alembic head `c4e8a1d7f293`（82 域表 / 8 触发器）。

## 1. 资产索引

| 文件 | 门禁 | 作用 |
|---|---|---|
| `common.py` | 共用 | 凭据 profile、HTTP 会话、Recorder、安全头/信封/i18n 断言、声明清单加载 |
| `declared_endpoints.json` | G1 | M1 模板：41 个 required（API 核心 + Jellyfin 最小面）、72 个 declared_optional、9 个 out_of_m1_goals |
| `verify_scope.py` | G1 | 静态门禁：冻结 spec 哈希/规范字节/操作规则、`route_auth_guard.py` 矩阵、移除路由文档、schema baseline 回放、模板/PR 声明校验、PR body 路由校验、git 改动范围、源码 token 扫描 |
| `verify_source_scan.py` | G1 | 可单跑的 `server/` 源码/配置扫描：NER/ASR/VAD/PP-OCR/旧插件 token、TODO/501 占位、隐藏开关、移除目录 |
| `verify_build.sh` | G1 | 本地构建门禁：`gofmt -l`、`go vet ./...`、`go test ./... -count=1`、native + `CGO_ENABLED=0` linux/amd64+arm64 构建；不修改仓库 |
| `verify_ci.py` | G6 | 对固定 40 位 head SHA 检查 `go.yml` 6 个 job（fmt-vet/lint/unit/contract/perf-smoke/cross-compile）真实执行并成功，读取 job 日志确认命令与产物 |
| `prepare_fixture.py` | G5/G7 | 只改一次性 SQLite DB 副本与 media 目录：添加本地 MP4 `M1 Acceptance Playable`（16 KiB 确定性字节）与 `.strm` `M1 Acceptance STRM`（`https://pan.example.com/a.mkv`），更新库统计并输出 fixture state JSON |
| `verify_auth.py` | G2/G3 | 健康/信封/spec hash/安全头；i18n 错误；登录/登出/Cookie/会话吊销；成员 CRUD、能力开关、库白名单、状态/重置密码/登出；按声明范围探测匿名/成员权限；严格移除/越界/未声明路由必须统一 404 |
| `verify_library.py` | G4 | 只读库：列表/筛选/成员可见性/路径脱敏、库详情、海报墙分页/排序/过滤/参数校验、条目详情、剧集/集、搜索（含默认成员能力拒绝）、统一信封与 i18n |
| `verify_playback.py` | G5 | 直链播放：`decide`/`sessions`/`external-link`；流式 GET/HEAD、Range 单段/开放/后缀/多段、416/400、token 篡改/跨文件/路径穿越、STRM 302（GET/HEAD 不跟随）、错误信封、客户端断开不影响服务；HLS/转码取消按 M4 跳过 |
| `verify_jellyfin.py` | G7 | Jellyfin 最小面：`/` 与 `/emby` 双挂载公开身份/版本（Infuse/VidHub 10.10.7、其余 12.1.0）/转发 origin、登录与身份头/错误密码、6 种 token 位置、重登吊销旧 token、匿名探测；`/Users/Me`、`/UserViews`、`/Items` 分页/类型/ids/fields、`/Items/Counts` 12 键、条目详情（本地 + STRM 浏览模式）、`PlaybackInfo` GET/POST、`/Videos/{id}/stream` 全量/HEAD/Range/416/400/302、矩阵内未声明/越界路由全量 404（双挂载 × 匿名/已登录） |
| `verify_differential.py` + `m1_requests.json` | G8 | Python v0.54 参考 vs Go 候选实机差分：展开 fixture ID/GUID 后发送 M1 请求（默认 required，声明清单可纳入 optional），复用 `differential/diff_harness.py`，仅扩展归一化 `PlaySessionId`/`instance_id`；未批准差异即失败 |
| `README.md` | — | 本文件 |

## 2. 门禁映射（G1–G9）

| 门禁 | 内容 | 通过标准 | 产出证据 |
|---|---|---|---|
| G1 范围/契约/源码/构建 | 冻结 spec 不变；37 条严格移除路由仍保留在冻结 spec 供 v0.54 导出、Go 不注册；无移除功能/占位/开关；PR 只改允许路径且不改 Python/Web/客户端/CLI、冻结契约、schema、测试基线与验收资产；构建/单测/静态构建通过 | `verify_scope.py`、`verify_source_scan.py`、`verify_build.sh` 退出 0 | `scope.json`、`build.log` |
| G2 安全头/信封/i18n | 所有后端响应（含 Jellyfin 与 404）带 `X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: no-referrer`、CSP `frame-ancestors 'none'`；`/api/v1` 带 `X-Movieclaw-Spec-Hash: dc322d18334ee750`；错误信封 `success=false/code/message`；`Content-Language` 与多语言消息 | `verify_auth.py` 中 G2 检查无阻断项 | `auth.json` |
| G3 鉴权/成员/越界 | 登录/登出/会话吊销；成员 CRUD、能力开关、库白名单、禁用/重置密码/登出；声明范围内匿名 401/成员权限；严格移除 + out-of-M1 + 未声明路由统一 404 `{"detail":"Not Found"}`（带 spec hash/安全头） | `verify_auth.py` 退出 0 | `auth.json` |
| G4 只读媒体库 | 列表/首页海报墙/详情/搜索/分页/过滤/排序/错误信封/i18n；成员可见性与能力 | `verify_library.py` 退出 0 | `library.json` |
| G5 直链播放/STRM | 决策/会话/外链；Range/多段/HEAD/416/400/取消；token 鉴权与路径安全；STRM 302 | `verify_playback.py` 退出 0 | `playback.json` |
| G6 Go CI | 固定 head SHA 的 `go.yml` 6 job 均成功且真实执行命令（非跳过/空跑） | `verify_ci.py` 退出 0 | `ci.json`、`gh run view` 日志摘要 |
| G7 Jellyfin 最小面 | `/`+`/emby` 公开/登录/6 token 位置/吊销；`/Users/Me`、`/UserViews`、`/Items`、`/Items/Counts`、详情、`PlaybackInfo`、stream；未声明/越界矩阵路由全量正常 404 | `verify_jellyfin.py` 退出 0 | `jellyfin.json` |
| G8 差分 | 同一份 prepared fixture DB 的两个副本：Python v0.54 参考 vs Go 候选，M1 请求零非预期差异；任何批准差异必须有 `--allow-diff` rationale | `verify_differential.py` 退出 0 | `diff.json` |
| G9 真实客户端/性能感知 | 真实客户端（Infuse/Swiftfin/VidHub/浏览器）或 Web UI 对候选手工 E2E 证据；4C8G 性能留 M6，不计入 M1 通过 | 手工证据附加到验收结论；未做则标 pending，不得写通过 | 客户端日志/截图/HAR + 说明 |

## 3. 凭据 Profile

| profile | admin | member | Jellyfin server_id | 来源 |
|---|---|---|---|---|
| `manifest` | `admin / s3cret-pass` | `family / family-pass-1` | `0123456789abcdef0123456789abcdef` | `server/acceptance/fixtures/seed_manifest.json` |
| `dev-seed` | `admin / movieclaw-m0-pass` | `viewer / movieclaw-m0-pass` | `e1d187256d85e3ee74d5c4b76d7c8e8e` | Go `server/cmd/seeddb` 生成器 |

可用 `--admin-user/--admin-password/--member-user/--member-password/--jellyfin-server-id` 覆盖。**两个 profile 的库 ID、fixture 路径与账号必须与启动的服务一致**；对 Go 候选推荐使用 `dev-seed`（`seeddb` 生成种子库与 `.secret_key`）。

## 4. 一次性环境准备（禁止生产数据）

以下目录名均示例；每次验收新建一个临时目录，结束后删除。

```bash
BASE=$(mktemp -d /tmp/m1-accept-XXXXXX)
CAND_REPO=/path/to/MovieClaw-pr-checkout   # PR 分支的独立 clone/worktree（只读验收）

# 1) 生成小型 dev-seed 种子库（默认 37000/70000 太大，M1 live 用 120/240 即可）
(cd "$CAND_REPO/server" && go run ./cmd/seeddb \
  -data-dir "$BASE/base-data" -items 120 -files 240)

# 2) 只对 base-data 的 DB 副本准备播放 fixture（写 media 目录与状态 JSON）
python3 "$CAND_REPO/server/acceptance/m1-verify/prepare_fixture.py" \
  --db "$BASE/base-data/movieclaw.db" \
  --media-dir "$BASE/media" \
  --profile dev-seed \
  --json-out "$BASE/fixture_state.json"

# 3) 在启动任何服务之前复制成互相独立的数据库副本。
#    必须在 prepare 之后复制，保证 ref/candidate 的 ID、统计、时间戳、媒体路径完全一致。
cp -R "$BASE/base-data" "$BASE/ref-data"
cp -R "$BASE/base-data" "$BASE/cand-data"

# 4) 构建候选二进制（不写入仓库）
(cd "$CAND_REPO/server" && go build -trimpath -o "$BASE/movieclaw" ./cmd/movieclaw)

# 5) 启动 Go 候选（示例端口 18002）
env APP_HOST=127.0.0.1 APP_PORT=18002 \
  MOVIECLAW_DATA_DIR="$BASE/cand-data" \
  DATABASE_URL="sqlite+aiosqlite:///$BASE/cand-data/movieclaw.db" \
  MEDIA_DIR="$BASE/media" METADATA_DIR="$BASE/cand-data/metadata" \
  LOG_DIR="$BASE/cand-data/logs" SECRET_KEY_FILE="$BASE/cand-data/.secret_key" \
  SESSION_COOKIE_SECURE=false \
  "$BASE/movieclaw" > "$BASE/cand.log" 2>&1 &
CAND_PID=$!
```

Python v0.54 参考服务（仅差分时需要；不要在部署环境运行）：

```bash
# 参考源码取 v0.54 基线（例如 origin/main 或 PR base SHA），放到一次性目录
REF_REPO="$BASE/ref-src"
git -C "$CAND_REPO" archive origin/main | tar -x -C "$REF_REPO"
python3 -m venv "$BASE/ref-venv"
"$BASE/ref-venv/bin/pip" install -q "$REF_REPO"   # 需可获取项目运行时依赖（或复用已有临时 venv）

env APP_HOST=127.0.0.1 APP_PORT=18001 APP_RELOAD=false \
  MOVIECLAW_DATA_DIR="$BASE/ref-data" \
  DATABASE_URL="sqlite+aiosqlite:///$BASE/ref-data/movieclaw.db" \
  MEDIA_DIR="$BASE/media" METADATA_DIR="$BASE/ref-data/metadata" \
  LOG_DIR="$BASE/ref-data/logs" SECRET_KEY_FILE="$BASE/ref-data/.secret_key" \
  MASTER_KEY= SCHEDULER_ENABLED=false SESSION_COOKIE_SECURE=false \
  "$BASE/ref-venv/bin/python" -m movieclaw_api.main > "$BASE/ref.log" 2>&1 &
REF_PID=$!
```

说明：

- 两边都使用 `SECRET_KEY_FILE` 指向各自副本目录里的同一个种子 `.secret_key`（`seeddb` 生成固定 `.secret_key`）；`MASTER_KEY` 留空。若使用 `manifest` 种子库，则两边统一设 `MASTER_KEY=acceptance-master-key-v1` 且不要生成随机密钥文件。
- Python 参考必须 `APP_RELOAD=false` 且 `SCHEDULER_ENABLED=false`，避免后台任务改库或热重载产生额外端口。
- 不涉及外网调用；如启用会访问 TMDB/更新的路径，按 `testing.md` 指向 `fake_upstream.py`。
- fixture 的 `m1-playable.mp4` 是 16 KiB 确定性字节（用于精确 Range/字节校验），**不是可解码视频**；真实客户端画面播放需手工换用真实短视频文件（见 §8）。

## 5. 验收运行顺序与命令

建议针对每个 live 套件使用**新复制的 prepared DB**，或至少把会改库的套件放到最后；`verify_auth.py` 会创建/删除成员、登录/登出并产生设备/会话行，`verify_jellyfin.py` 与 `verify_differential.py` 依赖 clean 账号与一致设备计数。差分必须使用**启动前复制的干净 ref/cand DB 副本**，否则 `device_count` 等字段会因之前的登录差异失败。

```bash
V="$CAND_REPO/server/acceptance/m1-verify"
OUT="$BASE/evidence"; mkdir -p "$OUT"

# G1 静态（在 PR 工作树；记录 PR head SHA）
HEAD=$(git -C "$CAND_REPO" rev-parse HEAD)
python3 "$V/verify_scope.py" --repo "$CAND_REPO" \
  --declared "$BASE/declared.json" --pr-body "$BASE/pr-body.md" \
  --base-ref origin/main --json-out "$OUT/scope.json"
python3 "$V/verify_source_scan.py" --repo "$CAND_REPO" --json-out "$OUT/source-scan.json"
bash "$V/verify_build.sh" "$CAND_REPO" "$BASE/build" > "$OUT/build.log" 2>&1

# G6 CI（等待该 head 的 go.yml 跑完；只读）
python3 "$V/verify_ci.py" --repo ymstu/MovieClaw --head "$HEAD" --json-out "$OUT/ci.json"

# G2/G3 鉴权（会改库：使用 fresh cand DB 副本）
python3 "$V/verify_auth.py" --base http://127.0.0.1:18002 --repo "$CAND_REPO" \
  --profile dev-seed --declared "$BASE/declared.json" --json-out "$OUT/auth.json"

# G4 库（fresh cand DB 副本）
python3 "$V/verify_library.py" --base http://127.0.0.1:18002 --repo "$CAND_REPO" \
  --profile dev-seed --declared "$BASE/declared.json" --json-out "$OUT/library.json"

# G5 播放（fresh cand DB 副本 + 同一 fixture state/media）
python3 "$V/verify_playback.py" --base http://127.0.0.1:18002 \
  --fixture-state "$BASE/fixture_state.json" --repo "$CAND_REPO" \
  --profile dev-seed --declared "$BASE/declared.json" --json-out "$OUT/playback.json"

# G7 Jellyfin（fresh cand DB 副本，最好在其他 live 套件之前跑）
python3 "$V/verify_jellyfin.py" --base http://127.0.0.1:18002 \
  --fixture-state "$BASE/fixture_state.json" --repo "$CAND_REPO" \
  --profile dev-seed --declared "$BASE/declared.json" --json-out "$OUT/jellyfin.json"

# G8 差分（ref=18001, cand=18002，两者使用同一份 prepared DB 的两个副本）
python3 "$V/verify_differential.py" \
  --reference-base http://127.0.0.1:18001 --candidate-base http://127.0.0.1:18002 \
  --fixture-state "$BASE/fixture_state.json" --repo "$CAND_REPO" \
  --profile dev-seed --declared "$BASE/declared.json" --json-out "$OUT/diff.json"
```

清理：`kill $CAND_PID $REF_PID 2>/dev/null; rm -rf "$BASE"`（保留已归档的 evidence 目录）。

### 声明清单与 PR body

`--declared` JSON 形如：

```json
{"declared": [
  {"kind": "api", "method": "GET", "path": "/api/v1/libraries"},
  {"kind": "jellyfin", "method": "GET", "path": "/Items/{item_id}"}
]}
```

`kind` 默认 `api`；路径使用冻结 spec / Jellyfin 矩阵的模板占位符。未传 `--declared` 时，live 脚本按 `declared_endpoints.json` 的 `required` 核心集检查；传了则只探测声明清单内端点，并要求未声明/越界/严格移除路由统一 404。`verify_scope.py` 会拒绝声明不存在或已移除的路由，并检查 PR body 引用的 `/api/v1` 路由存在且不含移除路由。

### 差分 `--allow-diff`

默认零容忍非预期差异。归一化基线与差分 harness 共用 `server/acceptance/differential/normalize_rules.json`；本脚本只追加运行期随机键 `PlaySessionId`、`instance_id` 为 `<opaque-id>`（与 `server_id` 同类）。任何业务差异必须修复，或由协调者批准并写入：

```json
{"allow": [
  {"id": "jellyfin-items-page0", "path": "$.Items[0].SomeOptionalField",
   "kind": "missing_in_candidate",
   "rationale": "协调者批准的 M1 可选字段差异，见 issue/链接"}
]}
```

每条必须有 `id`、`path`（以 `$` 开头）和非空 `rationale`；报告会把批准差异单列，不算作意外差异。差分请求集不含 Python 仍提供但 Go 故意不注册的移除/越界路由（如 `/api/v1/app/update/model/*`、`/Plugins`、`/Packages`、HLS/转码），它们由 G1/G3/G7 验证 404。

## 6. 验收结论格式与 PR 评论

- 结论先写 **通过 / 不通过**，再列阻断项与提示项；每个条目附命令退出码/证据 JSON 字段/日志摘录，禁止只写“已确认文件存在”。
- PR 评论以 `Tested-head: <完整 40 位 head SHA>` 开头（第一行），第二行起写通过/不通过 + 门禁结果 + 缺陷复现与证据。发评论前**重新获取** `gh pr view --json headRefOid`；发后若又推新提交，该结论作废，必须对新 head 重验重发。
- 只发测试结论，不 approve、不改 PR 文件、不合并。
- 证据 JSON 归档建议命名：`scope.json`、`source-scan.json`、`build.log`、`ci.json`、`auth.json`、`library.json`、`playback.json`、`jellyfin.json`、`diff.json`、`real-client/`（手工证据）。

## 7. 已知歧义与限制

1. **冻结 spec 仍含 37 条移除路由/旧字段**：`run_m0_static.py`/`contract_guard.py` 在 main 上会按预期失败；`verify_scope.py` 独立校验冻结字节、矩阵、移除文档、schema 与源码扫描，不调用该过时守护。运行时由 live 脚本断言这些路由统一 404。
2. **Jellyfin 可选/越界端点**：冻结矩阵含 85 模板，M1 Go 只要求核心最小面（`declared_endpoints.json` required）。Python 参考实现的 `/Plugins`、`/Packages`、`/System/Info`、`/Items/Filters`、`/Users/{id}`、图片、最新/搜索等属于 `declared_optional` 或越界；未声明时 `verify_jellyfin.py` 要求双挂载匿名/已登录均为普通 404。若真实客户端因缺少某可选端点失败，应记录为兼容缺陷并由 PR 声明/实现，不能返回占位 200。已声明 optional 端点目前只排除出 404 探测，不做深度正向断言；每个 PR 需按声明清单补充针对性断言或手工验证。
3. **Jellyfin 细节**：STRM 在条目详情中是浏览模式（`Protocol=Http`、`IsRemote=true`、`Path` 为 `.strm` 路径、无 `Container`），PlaybackInfo 才解析为真实 URL 且 `Container` 取 URL 扩展名（`.mkv`）；`/Branding/Css` 为空 body + `text/css`；`/Items` 的 `ids`、路径大小写不敏感、PascalCase query、`searchTerm` 在当前脚本中记为 warning（主 API 搜索是 G4 阻断项）。`PlaySessionId`/会话 token 的随机/过期时间无法黑盒伪造过期，过期验证由 Go 单测/差分覆盖并记录 skip。
4. **verify_auth 的写操作**：只创建并删除唯一名称的临时成员 `m1member*`，不修改默认成员密码；但会产生/吊销登录设备行并改变 `device_count`。因此 differential 与 jellyfin 应使用 fresh DB 副本，或在其之前运行。
5. **fixture 媒体不是可解码视频**：自动化只验证字节级流/Range/302；真实客户端画面播放需手工用真实短视频替换 fixture 文件（保持同一 DB 行路径即可）并记录所用文件哈希。
6. **性能**：M1 不做 4C8G 性能判定（M6）；`verify_playback.py` 只做中断客户端存活感知，不作为性能通过依据。
7. **未覆盖**：`POST /api/v1/playback/sessions` 后的 HLS/转码取消属 M4；SSE job stream 可能延后 M2；真实客户端 E2E 为手工项（`verify_jellyfin.py` 以 warning skip 记录，未附证据不得报通过）。

## 8. 真实客户端 / 浏览器手工 E2E 程序（G9）

环境：一次性候选服务（§4），已准备 fixture；推荐用**真实短 H.264/AAC MP4**替换 `$BASE/media/m1-playable.mp4`（若替换，记录文件 SHA-256 与时长；保留 `.strm` 或换真实可访问 URL 以观察 302，`pan.example.com` 仅用于观察重定向本身）。客户端只连接本机/内网地址，禁止指向生产。

1. **Jellyfin 客户端（Infuse / Swiftfin / VidHub 任一）**
   - 添加服务器：`http://127.0.0.1:18002`（再测一次 `/emby` 作为基地址），使用 `admin`/profile 密码登录。
   - 确认 `Users/Public` 用户列表、`/Users/Me`、`/UserViews` 出现电影/剧集库；打开电影库，确认 `M1 Acceptance Playable` 与 `M1 Acceptance STRM` 出现、分页/排序可用；打开条目详情确认元数据/年份/时长/MediaSources。
   - 播放 `M1 Acceptance Playable`：抓取/记录 `PlaybackInfo` 200、`GET /Videos/<guid>/stream?static=true&mediaSourceId=<src>` 返回 200/206 且带 `Content-Range`（拖动进度条触发 206）；画面可播（若用真实 MP4）。
   - 播放 `M1 Acceptance STRM`：记录 `PlaybackInfo` 解析出 `https://pan.example.com/a.mkv`（`Container=mkv`）以及 `GET /Videos/<guid>/stream?...` 返回 302 Location；播放器无法拉取外部假 URL 属预期，记录 302 证据即可。
   - 记录客户端名称/版本/平台、基地址与挂载、条目 GUID、请求日志/HAR 摘要、截图、结果（通过/失败+复现）。
2. **Web/浏览器（不变的前端或直接浏览器）**
   - 打开 Web 登录页 → 登录 → 首页海报墙/媒体库列表/详情/搜索（中英文各验一次），确认无控制台错误、错误提示本地化、安全头在 DevTools 可见。
   - 直链播放 `M1 Acceptance Playable`：网络面板确认流 200/206、Range 拖动正常；如用合成字节，记录“网络/流验证通过，解码需真实 MP4”而不计画面通过。
   - 记录浏览器版本、截图、HAR 关键请求、结果。
3. **归档**：将日志/截图/HAR 与简短步骤说明放入证据目录，并在 PR 验收评论中引用；无真实客户端时在结论中明确标 **pending（未验证）**，不得写通过。
