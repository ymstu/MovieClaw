# MovieClaw Go 服务端架构（M0 定稿 + M1 实现状态）

基线：v0.54.0（`eef01afc8`），Go module：`github.com/movieclaw/movieclaw/server`（Go `1.24.0`）。

## 1. 总体目标与边界

- 单二进制、纯 Go 优先（`CGO_ENABLED=0`），支持 `linux/amd64` 与 `linux/arm64` 交叉编译，目标运行环境为 4C8G NAS。
- 对外保持 v0.54.0 主 API、Jellyfin 兼容 API、OpenAPI/operationId/`x-cli-*`、`X-Movieclaw-Spec-Hash`、统一错误信封、SSE 事件格式、SQLite 82 域表结构与 Alembic head、`data/` 布局、`.secret_key` / `enc::` Fernet、Argon2id、Cookie/会话语义。
- 明确移除：NER 种子名解析、本地 ASR 字幕生成（含 VAD）、PP-OCR 画面文字识别、旧 `.mcplugin` / Python 插件生态。详见 `contract-delta.md`。
- 不修改现有 Python 服务端 / Web / 客户端 / CLI 源码；Python 服务端只作为开发期差分 oracle，不进生产镜像。

## 2. M0 实际包布局

```text
server/
├── cmd/
│   ├── movieclaw/        # M0 兼容探针服务入口
│   ├── seeddb/           # 确定性种子 SQLite/data 目录生成器
│   └── bench/            # SQLite 驱动基准命令（modernc / mattn）
├── contracts/
│   ├── openapi.json      # 冻结 v0.54.0 OpenAPI（547 operations）
│   ├── schema-baseline.sql # 冻结 Alembic head c4e8a1d7f293（82 域表）
│   ├── contracts.go      # embed + SpecHash/AlembicHead/DomainTableCount
│   ├── removed.go        # 移除路由 37 / 环境变量 10 / 旧插件表 2
│   └── contracts_test.go # hash/schema/移除清单守护
├── internal/
│   ├── apperr/           # 统一错误类型与错误信封映射
│   ├── auth/             # Argon2 登录、设备、Cookie、账号袋、旧 Cookie
│   ├── bench/            # 热路径查询基准与查询计划
│   ├── config/           # 环境变量配置、data 布局、上游 base URL seam
│   ├── cryptox/          # Fernet enc::、Argon2id、itsdangerous 签名
│   ├── db/               # SQLite 驱动选择、PRAGMA、Alembic 校验、baseline 回放
│   ├── httpapi/          # chi 路由、中间件、health/auth/libraries 探针
│   ├── i18n/             # 嵌入 locale JSON、协商、ICU 子集渲染
│   ├── library/          # GET /api/v1/libraries 只读路径
│   ├── oapi/             # oapi-codegen 生成的契约优先类型/接口骨架
│   ├── pyjson/           # Python 兼容 JSON 序列化（紧凑/带空格）
│   ├── seed/             # 确定性种子库（默认 37000/70000）
│   ├── settings/         # app_setting 读写、Fernet 密文、时间格式
│   └── updatesign/       # Ed25519 更新签名验签
├── scripts/
│   ├── export_openapi.py        # 只读导出/校验 v0.54.0 OpenAPI
│   ├── export_schema_baseline.py # 只读迁移到 head 并规范化 schema
│   └── diff_python_reference.py # Go vs Python 差分 harness
├── Makefile
├── .golangci.yml
├── oapi-codegen.yaml
└── go.mod / go.sum
```

依赖方向：`cmd` → `internal/httpapi` → `internal/{auth,library,settings,db,cryptox,i18n,pyjson,apperr,config}`；`contracts` 只被依赖不被反向引用；`internal` 之间无循环依赖。`seed` / `bench` 仅用于开发/测试/基准，不进入探针请求路径。

## 3. 关键设计

### 3.1 契约优先

- `server/contracts/openapi.json` 是 v0.54.0 冻结事实源；`scripts/export_openapi.py --check` 验证与 Python 导出字节一致。
- `oapi-codegen.yaml` 固定 `operationId` 列表（`health.check`、`auth.login`、`auth.logout`、`auth.me`、`library.list`），生成 `internal/oapi/generated.go`（类型 + chi server 接口）并提交，作为后续 M1 扩展的契约骨架；M0 探针路由由 `internal/httpapi` 手写实现，响应字节与 Python 差分对齐。
- 移除路由不注册；`contracts.RemovedRoutes` 冻结清单由测试逐条请求验证 404。
- 后续 M1 起每个新增路由必须先更新 OpenAPI 并重新生成，禁止手写漂移。

### 3.2 HTTP 层

- `chi/v5` 路由；中间件顺序：安全响应头（只补缺失值：`X-Content-Type-Options`、`X-Frame-Options`、`Content-Security-Policy`、`Referrer-Policy`）→ locale 协商（`mc_locale` Cookie 优先，其次 `Accept-Language`）→ `Content-Language` / `Vary: Accept-Language, Cookie` → `/api/v1` 前缀设置 `X-Movieclaw-Spec-Hash` → panic 恢复为统一错误信封。
- 统一响应：
  - 成功：`{"success":true,"code":"OK","message":"...","data":...}`，`pyjson.Compact` 保证与 Python 一致的分隔符/字段顺序。
  - 错误：`{"success":false,"code":"...","message":"...","details":...?,"message_key":...?,"params":...?}`，i18n 按请求 locale 渲染。
  - 404：`{"detail":"Not Found"}`；405：`{"detail":"Method Not Allowed"}`。
- `/api/v1/health` 返回 `status/service/environment/spec_hash/version/instance_id/proof`；带合法 `nonce` 时用 host Ed25519 私钥对 `movieclaw-health\n<instance_id>\n<nonce>` 签名（RawURLEncoding），与 Python 逐字节一致。
- `pyjson` 负责 Python `json.dumps` 风格的空格/转义差异；`settings` 负责 `app_setting.value_json` 的 Python 空格格式。

### 3.3 SQLite 与数据层

- 驱动：**modernc.org/sqlite**（纯 Go，默认构建，`CGO_ENABLED=0`）；`mattn/go-sqlite3` 仅通过 build tag `sqlite_mattn`（配合 `sqlite_fts5`）用于基准对照，不进入默认生产构建。选型依据见 `benchmarks.md`。
- 每个连接通过 DSN 设置 PRAGMA：`journal_mode(WAL)`、`busy_timeout(5000)`、`foreign_keys(ON)`、`synchronous(NORMAL)`、`cache_size(-cacheMB*1024)`（默认 32MB，配置 `MOVIECLAW_DB_CACHE_MB`，校验范围 16–32MB 语义由配置默认值与测试覆盖）；连接池上限 8；打开时 `verifyPragmas` 与 FTS5 探测。
- 启动时：
  - 空库（无用户表）回放 `contracts.SchemaBaseline`（`SplitSQL` 支持引号/注释/`CREATE TRIGGER ... BEGIN ... END` 内部分号；回放期间关闭外键再恢复）。
  - 已有库必须 `alembic_version` 恰为单行 `c4e8a1d7f293`，未知版本/多行/缺表直接拒绝启动。
- M0 仅实现探针所需的只读查询与 `app_setting`/`login_device` 等写入；查询 SQL 手写，M1 起评估 `sqlc` 生成静态查询，不使用 GORM。
- 时间：DB 存 naive UTC `YYYY-MM-DD HH:MM:SS.ffffff`；API 输出 UTC `+00:00`（微秒为 0 时省略）。`settings.FormatDBTime/ParseDBTime/FormatAPITime` 封装并由测试守护。

### 3.4 认证、密钥与安全

- `.secret_key`：默认 `data/.secret_key`，0600 权限，urlsafe base64 32 字节 Fernet key；`MASTER_KEY` 存在时按 Python 同规则 SHA-256 派生（不落盘）。
- `enc::` 密文：AES-128-CBC + PKCS7 + HMAC-SHA256（key 前 16 字节 HMAC、后 16 字节加密），兼容 Python `cryptography.fernet` 向量；`SecretBox` 处理旧明文回退。
- 密码：Argon2id `$argon2id$v=19$m=65536,t=3,p=4$...` 校验/生成，兼容 pwdlib 推荐参数；登录失败按用户名节流（429 + 重试秒数）。
- 会话：
  - 新会话 Cookie `movieclaw_session=mclaw_...`：`HttpOnly; Max-Age=604800; Path=/; SameSite=lax`，`SESSION_COOKIE_SECURE=true` 时追加 `; Secure`（顺序与 Python 一致）。
  - 浏览器账号袋 `movieclaw_accounts`：`HttpOnly; Max-Age=2592000; Path=/; SameSite=lax`，itsdangerous 兼容签名。
  - 旧 itsdangerous Cookie（`movieclaw.session.v1` / `movieclaw.accounts.v1`）继续可验证；成员旧 Cookie 要求 `ver` 匹配 `member.token_version`。
  - 登出清 Cookie 与 Python 一致（无 `HttpOnly`/`Secure`，`expires=now; Max-Age=0; Path=/; SameSite=lax`）。
- 更新验签：`updatesign.Verify` 校验标准 base64 32 字节 Ed25519 公钥与 64 字节签名，支持签名文件末尾换行；用 Python cryptography 生成向量测试。
- 安全基线：无移除功能模型/插件加载路径；不执行用户上传的 Python 代码；日志不输出密码/令牌/密文；M0 不暴露调试端点。

### 3.5 i18n 与错误信封

- 嵌入 `internal/i18n/locales/{zh-Hans,en,de,es}/*.json`（M0 仅包含探针需要的 auth/errors/player 子集；M1 起从 Python 全量导出并加一致性测试）。
- `Negotiate` 复现 Python `Accept-Language` 解析（q 值、非法 q 忽略、无匹配回退 en，无头默认 zh-Hans）；`T` 渲染 ICU 参数/复数子集，回退 en → zh-Hans → key。
- `apperr` 统一错误码（`VALIDATION_ERROR`、`UNAUTHORIZED`、`TOO_MANY_ATTEMPTS`、`RESOURCE_NOT_FOUND` 等）与消息键，HTTP 层只负责序列化。

### 3.6 种子与基准

- `seed.Generate`：确定性生成固定 `.secret_key`、固定 `app_setting`（admin/viewer 密码哈希、Fernet session secret、Jellyfin server id、host key）、2 个库、成员/白名单、媒体条目/文件/搜索文档/FTS/索引；固定时间戳 `2026-01-01 00:00:00.000000`；默认 37000 items / 70000 files（movie 24000/48000、tv 13000/22000），搜索文档 37000；生成后 WAL checkpoint 为单文件。不提交大体积二进制，`.gitignore` 忽略 `server/data/`、`*.db*`、`dist/`。
- `bench.Run`：每查询独立 8 并发跑指定时长，记录迭代数、错误数、p50/p95/min/max、峰值 RSS、`EXPLAIN QUERY PLAN`；支持 JSON 输出。

### 3.7 构建、lint 与 CI

- `Makefile`：`fmt`、`fmt-check`、`vet`、`lint`、`test`、`contract`、`seed`、`bench`、`bench-mattn`、`bench-smoke`、`diff`、`cross`、`ci`。
- `golangci-lint v2.1.6`（`.golangci.yml`，standard linters + gofmt formatter），本地与 CI 版本固定。
- 交叉编译：`CGO_ENABLED=0 GOOS=linux GOARCH=amd64|arm64 go build ./cmd/movieclaw`；产出静态 ELF，CI `cross-compile` job 用 `file` 验证。
- `.github/workflows/go.yml`（`go-server-ci`，仅在 `server/**`、`docs/rewrite-go/**`、workflow 自身变更时触发，避免与既有 `ci.yml` 冲突）：`fmt-vet`、`lint`、`unit`、`contract`（Python 导出检查 + Go 守护）、`perf-smoke`、`cross-compile`。
- 依赖固定版本（`go.mod`）：chi v5.5.0、modernc.org/sqlite v1.34.5、mattn/go-sqlite3 v1.14.55（仅基准 tag）、oapi-codegen/runtime v1.8.0、golang.org/x/crypto v0.46.0；Go 1.24.0（runtime v1.8 是兼容 Go 1.24 的最后主线）。

### 3.8 M1 实现：平台核心 + 只读媒体库 + 直接播放 + Jellyfin 最小闭环

M1 在 `server/internal/httpapi` 下按域新增文件（不引入循环依赖，仍由 `cmd/movieclaw` 单入口启动）：

- `guard.go`：基于冻结 `contracts/openapi.json` 的全局认证分区（547 operations，public/protected 注解），未匹配/未注册路由放行到正常 404；37 条 `contracts.RemovedRoutes` 在业务处理前统一返回 `{"detail":"Not Found"}`（匿名与登录、任意方法均带 spec/security 响应头）。
- `m1_auth.go` + `authdata.go`：bootstrap、login/logout/me、`app/config`、`app/features`、成员列表/详情；成员角色与 capabilities（`allow_search`/`allow_subscribe` 等）。
- `m1_library.go` + `internal/library/m1.go`：只读库列表/详情、items 分页/详情/episodes、facets、item-index、item-ids、FTS 搜索及访问控制（restricted 库对无权限成员隐藏，统一 404）。
- `m1_playback.go`：`playback/up-next`、`favorites`、`items/{id}`、`items/{id}/episodes`、`resume` 读取；`POST playback/decide|sessions|external-link`；`files/{id}/stream`（GET/HEAD、`/stream/{filename}`、Range/多段/416/HEAD）、`files/{id}/subtitles`。直接播放决策：可直连文件返回 tier 0 计划（`container: "mp4"`、音频声道数等与 Python 参考一致）；非直连能力按冻结契约返回 `200` tier 3 `hls-fmp4` 计划（视频转码 `h264`，高度取源/默认上限/`max_height` 最小，音频按默认轨 copy/转码），不再返回 501 或 `errors.playback.transcodeUnsupported`。
- `m1_playback.go` 流路径：Signed stream token（12h TTL，载荷 `m,f,s:null,exp,x:1`）校验与过期 404 `urlExpired`；文件行缺失 `fileMissing`；非 STRM 磁盘缺失 `fileOffDisk`；STRM 远程 http/https/rtsp/rtp 302 跳转，本地 `file://` 或相对路径（视频扩展名白名单）直接服务；损坏/空 STRM 返回 `strmUnavailable`（带 `reason`）；`.strm` 忽略 `#` 注释与空行。
- `m1_jellyfin.go` + `m1_jellyfin_gate.go` + `m1_jellyfin_dto.go`：`/` 与 `/emby` 双前缀，各注册 74 条冻结矩阵 method+path 模板（13 条公开模板匿名可访问，61 条受保护模板需 Jellyfin token，缺失/无效 token 返回空 body 401；已认证未知路径空 body 404）。覆盖 System/Ping/Info/Endpoint、Branding、Users/Public/AuthenticateByName/Me/Views、Items/Counts/Latest/Root/Filters/Filters2/ids/详情、Shows Seasons/Episodes、PlaybackInfo、Resume、DisplayPreferences、Sessions/Playing 等空 204 写入（不落库），以及 `Videos/{id}/stream` 直连/STRM 302 与 Range；Jellyfin 查询键与静态路径大小写按 Python 中间件归一化，DTO/媒体流/章节/版本/转发 origin 与 Python 参考对齐。
- `m1_helpers.go`：Python 对齐的 MIME 映射、API 时间格式与范围解析等。
- `seed`：`seeddb -profile acceptance` 确定性验收种子（admin/family 成员、2 库、电影/剧集/合集）；默认 profile 与 M0 行为不变。
- 测试与基准：`m1_*_test.go`（认证/信封/i18n/安全头、移除路由全方法全身份、库/搜索/可见性、播放决策/外链/流/Range/断连取消/STRM、Jellyfin 74 条已注册路由/11 条未注册模板与匿名/登录/成员可见性）；`m1_bench*_test.go` 为 M1 热路径 Go 基准。

#### M1 已实现路由清单

- 主 API：`GET /api/v1/health`；`GET|POST /api/v1/auth/bootstrap`；`POST /api/v1/auth/login|logout`；`GET /api/v1/auth/me`；`GET /api/v1/app/config|features`；`GET /api/v1/members`、`GET /api/v1/members/{member_id}`；`GET /api/v1/libraries`；`GET /api/v1/libraries/{library_id}`、`/{library_id}/items`、`/{library_id}/items/{media_item_id}`、`/{library_id}/items/{media_item_id}/episodes`、`/{library_id}/facets`、`/{library_id}/item-index`、`/{library_id}/item-ids`；`GET /api/v1/search/library`；`GET /api/v1/playback/up-next|favorites|items/{media_item_id}|items/{media_item_id}/episodes|resume`；`POST /api/v1/playback/decide|sessions|external-link`；`GET|HEAD /api/v1/playback/files/{file_id}/stream` 与 `/stream/{filename}`；`GET|HEAD /api/v1/playback/files/{file_id}/subtitles`。
- Jellyfin：冻结矩阵的 85 模板中，Go 在 `/` 与 `/emby` 下各注册 74 条（13 public + 61 protected）；已注册的 HLS 端点（`main.m3u8`/`master.m3u8`、`hls1/main/{name}`）保持空 body 404，不返回假响应。以下 11 条 protected 模板未注册、留待 M4（匿名空 401、已认证空 404）：`DELETE /Videos/ActiveEncodings`、`GET|HEAD /Items/{item_id}/Download`、`GET|HEAD /Items/{item_id}/File`、`GET /Items/{item_id}/Similar`、`GET /Persons/{name}`、`GET /Users/{user_id}/GroupingOptions`、`GET /Videos/{item_id}/Trickplay/{width}/{index}.jpg`、`GET /Videos/{item_id}/{media_source_id}/Subtitles/{stream_index}/stream.{fmt}`、`GET /Videos/{item_id}/{media_source_id}/Subtitles/{stream_index}/{start_ticks}/stream.{fmt}`。
- 未实现的主 API（其余保留功能，含成员写操作）仍未注册，走正常 404；`GET /api/v1/jobs/stream`（SSE）明确推迟到 M2（不注册、不返回假事件流）。

#### M1 与 Python 参考/契约的已知差异与说明

- `playback/decide` 的非直连分支返回与 Python 参考一致的 `200` tier 3 `hls-fmp4` 计划（不再返回 501/`errors.playback.transcodeUnsupported`）；M4 仍只推迟真实转码/HLS 会话生成与远程 Worker，不新增冻结契约外状态码。
- 37 条移除路由在 Go 对所有请求（含匿名）返回统一 404；既有 `acceptance` 探针 `route_auth_probe.py` 中若按旧 spec 期望这些路由返回 401/403，会出现已知匿名/成员探测差异；按契约（`contract-delta.md` AMB-001）Go 行为为准，未修改 `server/acceptance/**`。
- 成员写操作（`POST/PUT/DELETE /api/v1/members...`、status、sign-out、reset-password）未纳入 M1 声明/实现，保持正常 404；Jellyfin 上述 11 条未注册 protected 模板留待 M4。
- Jellyfin `PlaybackInfo` 的 `PlaySessionId` 为随机值、`/System/Info` 的 `WebSocketPortNumber` 随监听端口变化，差分比较时按动态字段排除。
- 音频/字幕流之外的完整转码、HLS 会话、Worker；字幕生成/转换、PGS；Jellyfin 全量播放会话/收藏写入/播放进度写入等留待 M2–M4。

## 4. 后续阶段包拆分规划（M1–M6）

在 M0 实际目录基础上按域扩展，保持 `cmd/movieclaw` 单入口与 `internal/` 内部实现，不引入循环依赖：

| 阶段 | 新增/扩展包 | 职责 |
|------|-------------|------|
| M1 | `httpapi`（全量主 API 骨架）、`auth`、`members`、`settings`、`i18n`、`library`（列表/详情/搜索）、`playback`（决策/直链/Range/STRM）、`jellyfin`（Info/Auth/Items/stream）、`events`（SSE） | 平台核心 + 只读媒体库 + 直接播放/Jellyfin 最小闭环 |
| M2 | `scheduler`、`jobs`、`events`（outbox/死信）、`scanner`、`ingest`、`probe`、`scrape`、`metadata`、`artwork`、`nfo`、`recycle`、`matcher`（仅基础规则，无 NER） | 媒体库写入与后台体系 |
| M3 | `tracker`、`sites`（26 站点 YAML + NexusPHP）、`subscription`、`downloader`（qb/transmission）、`push` 下载通知、`ratio` | 订阅/站点/下载/刷流 |
| M4 | `playback`（五档/HLS/硬件/转码会话/Worker）、`jellyfin`（全量，按冻结路由清单）、`subtitle`（外挂/内嵌/PGS seconv+Tesseract、无 ASR）、`reels`、`cache`、`drives`、`trickplay`（无 OCR 部分） | 播放全链路 + Jellyfin 全量 |
| M5 | `agent`、`llm`（OpenAI Chat/Responses/ChatGPT 兼容）、`mcp`、`channel`、`push`、`webhook`、`pluginhost`（wazero WASM 宿主 + 权限）、内置 7 插件 Go 实现 | Agent/LLM/MCP/通道/推送 + 插件体系 |
| M6 | `update`（签名 overlay/回滚）、`sidecar`/entrypoint 集成、镜像构建（amd64/arm64）、soak 与切换工具 | 打包/升级/回滚/长稳/切换 |

约束：所有新包不重新引入 NER / ASR / VAD / PP-OCR / Python 插件运行时；外部二进制沿用 `jellyfin-ffmpeg7`/ffprobe、`seconv`、Tesseract（及语言包），进程管理使用 `os/exec` + `Setpgid` 整组回收，转码并发按 4 核限流（软转码 1 路，Remux/直通 ≤4）。事件/SSE 使用 `http.Flusher`/`ResponseController`，保持心跳、`Last-Event-ID`、1 小时上限。

## 5. 已知限制与后续验证

- M1 已交付平台核心 + 只读媒体库 + 直接播放/Range/STRM + Jellyfin 最小闭环；其余保留的主 API 路由（写库、扫描、订阅、下载、Agent、插件、成员写操作等）尚未注册，走正常 404。Jellyfin 全量播放会话/写入与 M4 转码/HLS 仍待后续里程碑；Go 已注册路由模板为冻结矩阵 85 条中的 74 条（13 public + 61 protected），其余 11 条 protected 模板未注册留待 M4，由 `m1_jellyfin_test.go` 与冻结矩阵守护（见 AMB-006）。
- SSE `/api/v1/jobs/stream` 明确推迟到 M2；M1 不注册该路由、不返回假事件流。
- 基准在本地 Apple M4 上测得（含 M1 HTTP 端到端对照），4C8G NAS 实测留待 M6/独立性能验证；CI 只做 perf smoke（小数据量、短时）防止明显退化。
- 安全基线与 Python v0.54.0 对照已在 M0/M1 覆盖 `.secret_key`、Fernet/Argon2、Ed25519、Cookie 属性、错误信封/i18n/安全头、Jellyfin token 与匿名/成员移除路由；后续每阶段继续差分/回归。
