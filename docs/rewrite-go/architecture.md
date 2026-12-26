# MovieClaw Go 服务端架构（M0 定稿 + M1–M5 实现状态）

基线：v0.54.0（`eef01afc8`），Go module：`github.com/movieclaw/movieclaw/server`（Go `1.25.0`）。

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
│   ├── update/           # 应用内签名更新、overlay 布局/清理、回滚与停机后恢复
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
- 每个连接通过 DSN 设置 PRAGMA：`journal_mode(WAL)`、`busy_timeout(5000)`、`foreign_keys(ON)`、`synchronous(NORMAL)`、`cache_size(-cacheMB*1024)`（默认 32MB，配置 `MOVIECLAW_DB_CACHE_MB`，校验范围 16–32MB 语义由配置默认值与测试覆盖）；连接池上限 8；打开时 `verifyPragmas` 与 FTS5 探测。DSN 额外设置 `_txlock=immediate`（modernc 与 mattn 两条驱动路径一致），避免并发扫描与作业状态写入时 WAL 延迟事务升级导致的 `database is locked`。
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

- 嵌入 `internal/i18n/locales/{zh-Hans,en,de,es}/*.json`（M2 起从 Python 全量导出并清理移除功能相关键/词；移除词守护测试覆盖生产 Go 源码与嵌入目录）。
- `Negotiate` 复现 Python `Accept-Language` 解析（q 值、非法 q 忽略、无匹配回退 en，无头默认 zh-Hans）；`T` 渲染 ICU 参数/复数子集，回退 en → zh-Hans → key。
- `apperr` 统一错误码（`VALIDATION_ERROR`、`UNAUTHORIZED`、`TOO_MANY_ATTEMPTS`、`RESOURCE_NOT_FOUND` 等）与消息键，HTTP 层只负责序列化。

### 3.6 种子与基准

- `seed.Generate`：确定性生成固定 `.secret_key`、固定 `app_setting`（admin/viewer 密码哈希、Fernet session secret、Jellyfin server id、host key）、2 个库、成员/白名单、媒体条目/文件/搜索文档/FTS/索引；固定时间戳 `2026-01-01 00:00:00.000000`；默认 37000 items / 70000 files（movie 24000/48000、tv 13000/22000），搜索文档 37000；生成后 WAL checkpoint 为单文件。不提交大体积二进制，`.gitignore` 忽略 `server/data/`、`*.db*`、`dist/`。
- `bench.Run`：每查询独立 8 并发跑指定时长，记录迭代数、错误数、p50/p95/min/max、峰值 RSS、`EXPLAIN QUERY PLAN`；支持 JSON 输出。

### 3.7 构建、lint 与 CI

- `Makefile`：`fmt`、`fmt-check`、`vet`、`lint`、`test`、`contract`、`seed`、`bench`、`bench-mattn`、`bench-smoke`、`diff`、`cross`、`ci`。
- `golangci-lint v2.10.0`（`.golangci.yml`，standard linters + gofmt formatter），本地与 CI 版本固定（Go 1.25 起 v2.1.6 无法加载目标语言版本）。
- 交叉编译：`CGO_ENABLED=0 GOOS=linux GOARCH=amd64|arm64 go build ./cmd/movieclaw`；产出静态 ELF，CI `cross-compile` job 用 `file` 验证。
- `.github/workflows/go.yml`（`go-server-ci`，仅在 `server/**`、`docs/rewrite-go/**`、workflow 自身变更时触发，避免与既有 `ci.yml` 冲突）：`fmt-vet`、`lint`、`unit`、`contract`（Python 导出检查 + Go 守护）、`perf-smoke`、`cross-compile`。
- 依赖固定版本（`go.mod`）：chi v5.5.0、modernc.org/sqlite v1.34.5、mattn/go-sqlite3 v1.14.55（仅基准 tag）、oapi-codegen/runtime v1.8.0、golang.org/x/crypto v0.46.0、golang.org/x/text v0.39.0（修复 GO-2026-5970，要求 Go 1.25）、wazero v1.10.0、robfig/cron/v3 v3.0.1、oklog/ulid/v2 v2.1.1；Go 1.25.0（镜像构建阶段使用 `golang:1.25-bookworm`）。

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
- M2 现在已实现 `GET /api/v1/jobs/stream`（SSE）与成员/账号/设备写操作；其余未实现主 API 仍未注册，走正常 404（详见 3.9 与第 5 节）。

#### M1 与 Python 参考/契约的已知差异与说明

- `playback/decide` 的非直连分支返回与 Python 参考一致的 `200` tier 3 `hls-fmp4` 计划（不再返回 501/`errors.playback.transcodeUnsupported`）；M4 仍只推迟真实转码/HLS 会话生成与远程 Worker，不新增冻结契约外状态码。
- 37 条移除路由在 Go 对所有请求（含匿名）返回统一 404；既有 `acceptance` 探针 `route_auth_probe.py` 中若按旧 spec 期望这些路由返回 401/403，会出现已知匿名/成员探测差异；按契约（`contract-delta.md` AMB-001）Go 行为为准，未修改 `server/acceptance/**`。
- 成员写操作（`POST/PUT/DELETE /api/v1/members...`、status、sign-out、reset-password）未纳入 M1 声明/实现，保持正常 404；Jellyfin 上述 11 条未注册 protected 模板留待 M4。
- Jellyfin `PlaybackInfo` 的 `PlaySessionId` 为随机值、`/System/Info` 的 `WebSocketPortNumber` 随监听端口变化，差分比较时按动态字段排除。
- 音频/字幕流之外的完整转码、HLS 会话、Worker；字幕生成/转换、PGS；Jellyfin 全量播放会话/收藏写入/播放进度写入等留待 M2–M4。

### 3.9 M2 实现：媒体库写入 + 后台体系 + M1 延后的成员/账号/设备写入

M2 仍保持 `cmd/movieclaw` 单入口与 `internal/` 无循环依赖，新增/扩展文件：

- `internal/jobs/*`：SQLite 持久任务台账（`job`/`job_event`/`job_lock`/`job_resource`），状态机 `queued→running→succeeded|failed|cancelled|blocked|retry_wait`，去重键/冲突策略、资源锁、租约 45s + 心跳 15s、取消/重试/恢复（15s 扫描过期租约）、失败/阻塞控制错误、`dismiss/undismiss/retry_of_job_id`、保留期清理；进程内 dispatcher 默认 4 并行，支持按 job_type 的 `MaxParallel`。测试覆盖去重/冲突/取消/恢复/重试/阻塞/清理，以及心跳续租与租约丢失（丢失后不覆盖新租约、不落终态）。
- `internal/events/*`：`domain_event` 追加式事件日志（ULID、seq 游标、payload/chain），`event_consumer` 游标/重试/死信（`event_dead_letter`）存储；`job_event` 由任务台账在状态迁移时写入，供 SSE 与 `/jobs/{id}/events` 消费。
- `internal/scheduler/*`：`scheduled_task`/`task_run` 持久定义，`robfig/cron/v3`（标准 5 段 cron）与 interval 触发器、运行历史与孤儿 run 回收；HTTP 暴露任务列表/更新，最小 interval 60s；内置 `cleanup_task_runs`（每日 04:30，清理 30 天前 task_run）。
- `internal/httpapi/m2_jobs.go` + `m2_scheduler.go`：11 条 jobs 路由 + 2 条 scheduled-tasks 路由；`GET /api/v1/jobs/stream` SSE 使用 `http.Flusher`，支持 `Last-Event-ID` 续传、30s 心跳（`: heartbeat\n\n`）、1 小时连接上限，且仅 admin 可访问。
- `internal/httpapi/m2_members.go` / `m2_accounts.go` / `m2_devices.go`：成员创建/更新/删除/状态/重置密码/签出/头像读取；浏览器账号袋列表/切换/移除；登录设备列表/重命名/撤销/清理/当前设备（含 Jellyfin 设备映射）。
- `internal/library/writes.go` + `internal/httpapi/m2_library_writes.go`：媒体库创建/更新/删除/排序/默认选择/路由选项/来源提供者/封面读写与清理；扫描与整理文件名通过 `library.scan` / `library.organize` 任务入队并返回任务引用（含同库冲突检测与客户端 origin）。
- `internal/library/scan.go`：真实文件系统遍历（跳过隐藏/系统/extras/sample 目录、媒体扩展名过滤、标题/年份/季集解析），写入 local 身份 `media_item`、`media_metadata`、`media_season`/`media_episode`、`library_file`（`source='scanned'`, `state='in_place'`）；重复扫描更新台账，支持缺失标记与 `auto_clear_missing` 清理、扫描范围、取消任务。
- `internal/library/naming.go` + `organize.go`：文件名清洗与命名模板渲染、目标碰撞检测、sidecar 检测、整理预览与执行（移动 + 更新台账、已存在目标跳过、原盘目录保持结构、幂等/并发台账检查）。整理通过 `library.organize` 任务执行。
- `internal/library/recycle.go` + `delete.go`、`internal/httpapi/m2_recycle.go`：条目/单文件删除与删除预览、sidecar 处理、最后一个文件删除升级为整条删除、回收站列表/恢复/清理（trash 目录 + `library_file` 回收字段 + 清理策略）；回收站支持游标分页与过滤。
- `internal/library/strm.go` + `internal/httpapi/m2_strm.go`：STRM 待探列表（过滤/排序/游标/容器排除，扫描预算 500）与单文件 ffprobe 探测（PATH 可替换、失败退避 1h/6h/1d/3d、写 `strm_probe_state` 与规格列，错误键 `player.strm.*`），非 STRM/缺失/退避/已有规格语义与 Python 对应。
- `internal/scrapeconf/*` + `internal/httpapi/m2_scrape.go`：刮削设置（语言优先级/地区/图片尺寸/质量/TMDB 与 Fanart 有效值）、语言/国家选项（TMDB 上游可 fakable，失败回退内置列表）、存储估算、Fanart key 校验保存；未配置 TMDB key 时不返回假刮削结果。
- `internal/tmdb/*`：纯 Go TMDB v3 客户端。`TMDB_API_KEY`（v3 key 走 `api_key` 查询参数，`eyJ` 开头的 v4 token 走 `Authorization: Bearer`）+ `TMDB_API_BASE_URL`/`TMDB_IMAGE_BASE_URL` 运行时可覆盖（测试用自建 fake 上游）；20 req/s 全局令牌间隔限速、15s 超时、瞬时网络错误/5xx 指数退避重试（3 次）、404 与非 2xx 分类错误、16MiB 响应上限、图片下载按尺寸走 `/t/p/{size}{path}` 并校验 JPEG/PNG magic。
- `internal/fanart/*`：Fanart.tv v3 客户端，纯 Go 补充图片来源；产出规范化为 TMDB 图片形状（`source: "fanart"`、绝对 URL），未配置 key 时只报告 `not_configured`，不影响 TMDB 候选。
- `internal/library/identifychain.go`：识别链（无 NER）。`pathTMDBIDs` 解析路径上 `[tmdbid=N]`/`[tmdb-N]`/`{tmdbid=N}` 标记（多标记冲突记 `conflicting_ids`）；`entryNFO` 按「带 tmdb id 优先 → 根元素类型匹配优先」挑条目 NFO；`guessEvidence` 用确定性文件名/目录解析（`conventionalTitle` 优先取「Title (Year)」，季集证据跨所有来源合并取最大）替代 Python 的 NER；`kindConflict` 拒绝错放库（反向 kind 的 NFO、电影库里的分集结构）；钉死身份（path tag / NFO）仍过 `pinnedMismatch` 硬证据校验，名称收敛走 `searchCandidates` + `corroborate`（年份/时长/季覆盖）。失败分类：`unparsable`/`tmdb_unreachable`/`ambiguous`/`no_match`/`kind_mismatch`/`unit_unresolved`；成功来源 `path_tag`/`nfo`/`resolved`，临时身份 `local`。
- `internal/library/items.go`：TMDB 条目落库（`media_item` CHECK `(source='tmdb')=(tmdb_id IS NOT NULL)`、唯一 `(source,kind,external_id)`）、展示列写入（`media_metadata`）、季/集 upsert、影人/演职员去重关联（`person`/`media_item_person`）、`seriesKey`。
- `internal/library/scrape.go`：刮削管线。阶段常量 `queued/fetch/metadata/localNfo/images/mediaDir/readNfo/cover`；`ScrapeItem` 拉 profile → 写展示列 → 吸收本地 NFO → 下载图片 → 镜像媒体目录；资产根 `METADATA_DIR/images/<media_item_id>/`（`poster.jpg`/`backdrop.jpg`/`logo.png`/`season-<n>.jpg`/`sNNeNN.jpg` + `sources.json` 记录来源 tier 与 TMDB 路径或 Fanart 绝对 URL）；`mirrorMediaDirAssets` 写 `poster.jpg`/`fanart.jpg`/`clearlogo.png`/`season%02d-poster.jpg`/`<video>-stem-thumb.jpg`/`movie.nfo`/`tvshow.nfo`/`<video>.nfo`，只增不删、图片仅在资产更新时覆盖（`force` 例外）、NFO 仅对高置信身份（`manual`/`path_tag`/`nfo`/`imported`）写、镜像写完记 `nfo_mirror_fingerprint`；`CleanOrphanItems`、`LibraryRefreshTargets`、`RefreshLibraryMetadata`（可取消 + 进度回调）、`RefreshItemMetadata`；`ListArtworkCandidates`/`SelectArtwork`（选择持久化到 `poster_path`/`backdrop_path`/`logo_path` + `*_locked`，并按 Python 语义把选中图写回本地文件与媒体目录）。
- `internal/library/nfo.go`：NFO 读写。`WriteFullNFO`/`WriteEpisodeNFO` 按 Python `nfo.py` 的文件名与字段（`movie.nfo`/`tvshow.nfo`/`<video>.nfo`、`tmdbid`/`plot`/`ratings`/`set`/`mpaa`/`premiered`/`genre`/`director`/`actor`）；写保护：反向 kind 的条目 NFO 存在时绝不写、声明不同 tmdbid 的 NFO 绝不覆盖、`scraped_at`/`nfo_fingerprint` 为 NULL（尚未吸收过用户 NFO）时不覆盖已有 NFO、内容相同不 touch mtime；`ReadEntryIdentity`/`ReadEntryMetadata`/`ReadEpisodeMetadata`/`NFOFingerprint` 供吸收侧使用。
- `internal/library/local_nfo.go` + `local_metadata.go` + `local_assets.go`：本地（`kind=video`, `source=local`）Emby 兼容元数据与资产。NFO 路径按 `MovieNfoSaver.GetMovieSavePaths`（DVD `VIDEO_TS/VIDEO_TS.nfo`、DVD/Blu-ray `<目录名>.nfo`、普通视频 `<主干>.nfo`、非混合目录回退 `movie.nfo`，不向上查找）；解析按 `BaseNfoParser`/`MovieNfoParser`（不校验根元素、截断最后闭合标签后的裸 URL、title/plot/tagline/mpaa/country/runtime/studio/genre/tag/director/writer/year/rating/ratings/premiered/set/actor 等，忽略 tmdbid/uniqueid 身份与 `dateadded`）。扫描入账写 `nfo_name`/`nfo_fingerprint`/`series_key`/`series_name` 与展示列，`identity_source=nfo|local`；已有 local 行补放 NFO 时按指纹重读。`reread_local_nfo` 刷新跳过 tmdb 库与原盘，只覆盖 NFO 提供字段、无 `<set>` 清空系列；`ensureLocalAssets` 吸收 poster/thumb/fanart/logo sidecar 并生成 `images/{item_id}/poster.jpg|backdrop.jpg|logo.<ext>`，记录真实宽高与 `poster_blur`，库 `generate_thumbnails=0` 时整步跳过，失败清空下次刷新自愈；`ensureLocalAssetsForLibrary` 在扫描 assets 阶段以 3 worker 处理缺图条目。
- `internal/library/identify.go`：识别/复核队列视图（`unidentified-files`/`ignored-files`/`review-cases`）与写操作：`ClaimFiles`（人工认领，写 `media_item`/`library_file`，`identity_source='manual'`，并纠错同目录声明了不同 tmdbid 的条目 NFO）、`ResolveReview`、`MarkIgnored`/`DetachAndIgnore`（标记为 extras）、`RestoreIgnored`、`IgnoreAllUnidentified`。
- `internal/library/reidentify.go`：`reviewDue`/`reviewIdentity`/`retryIdentified` 在扫描中复核机器结论（`resolved_version` 落后才重跑，人工身份永不复核；TMDB 不可达不盖章、下次扫描重试；临时身份成功即晋升并重新锚定）；`PreviewReidentify`（只算不写）与 `ReidentifyItem`（按新结论重挂、返回 `changed`/`new_media_item_id`/`pinned_identity`/`message`）。
- `internal/httpapi/m2_identification.go`：10 条识别/复核路由 + 8 条元数据刷新/重识别/美术图路由；`title_ref` 解析 `tmdb:movie:1396`/`tmdb:tv:1396`；刷新端点返回 202 `{"started","job_id","created"}`，进度视图 `{refreshing,processed,total,failed,stopping,active}`；库列表的 `metadata_refresh` 同步反映进行中的刷新（首页卡片无需二次请求）。
- `internal/library/local_artwork.go` + `internal/httpapi/m2_artwork.go`：条目本地美术图读取（`GET /api/v1/libraries/{library_id}/items/{media_item_id}/artwork`）。按 **Emby `LocalImageProvider`** 规则（2026-12-25 起本地媒体库规范以 Emby 为准）在条目目录（`entryDirs` 跳过季目录/季包，多根与多版本去重保序；无条目目录时回落文件所在目录）找图：扩展名优先级 `.png/.jpg/.jpeg/.webp/.tbn/.gif/.svg` 大小写不敏感、忽略空文件；Primary 精确 `<主干>` → `<主干>-poster/folder/cover/default/movie` → 非混合目录无前缀 `poster/folder/cover/default/movie`；Thumb `{stem}-landscape`→`landscape`→`{stem}-thumb`→`thumb`；Logo `{stem}-logo`→`logo`→`{stem}-clearlogo`→`clearlogo`；Backdrop 含 `{stem}-{stem}-fanart`、`{stem}-fanart`、`fanart`/`background`/`art` 分组与编号、`extrafanart/`、`backdrop` 分组，无前缀名只在非混合目录（目录内直接视频 ≤1 且非库根）接受；`media_kind=tv` 的海报跳过分集 sidecar。Web 接口 `kind` 仍为 `poster|fanart`，内部同时支持 `thumb`/`logo`；Jellyfin `/Items/{item_id}/Images/{image_type}[/{index}]` 优先服务落库资产，否则用同一候选列表按 index 返回。响应带 `Cache-Control: private, max-age=3600`，按扩展名给 Content-Type，支持 Range。
- `internal/library/similar.go` + `internal/library/content_rating.go` + `internal/httpapi/m2_similar.go`：条目详情页相似推荐（`GET /api/v1/libraries/{library_id}/items/{media_item_id}/similar`）。按 Python `similar.py` 打分：同系列/同导演/主演番位（前 10 位演员、前 3 位主角）/类型 IDF-Jaccard/国家语言/厂牌稀有度/分级受众档/剧集单集时长/年代差；动画、纪录片、真人秀/脱口秀/新闻硬边界不跨越；无实质共同点（同系列/同主创/同类型）不推荐；`exclude_series` 排除同系列。候选范围 = 观看者可见的同类型且未从首页排除的库 ∪ 当前库；内容分级按 Python 口径先收窄候选（`ratings_at_or_below` 原始分级串集合，`allow_unrated` 放行未分级）再按目标条目可见性（`rating_age` 归一化 + `allow_unrated`）校验，越界 404 `itemMissing`；目标条目无台账时按 `scrape_library_id` 判定。`internal/library/content_rating.go` 提供分级年龄换算与内容限制辅助。
- `internal/httpapi/m2_jobs.go`：注册 `library.metadata.refresh` 与 `media.metadata.refresh` 两个任务处理器（复用既有任务台账与 dispatcher，进度走 `job_event`/SSE，结束写 `library.scrape.finished`/`itemFinished`）。
- `internal/library/watch.go` + `internal/httpapi/m2_import_watch.go`：自动入库监听规则与台账。规则 CRUD 对齐 Python `import_watch_config._validate`（源目录必须绝对路径、`strategy` 枚举、库/自定义目录二选一、自定义目录必须带 kind、同 kind 唯一、源目录不得位于任何库根或其它规则目录内、硬链接要求源与目标同设备、重复源目录拒绝）；`target_label` 直接给库名（`「…」` 形式只用于日志）；条目列表按规则源目录做直接子项过滤（等价 Python 的 `LIKE` + 子路径校验）；`entries/{id}/{ignore,restore}` 写 `message_ref` 结构化消息（按读者语言渲染，兼容旧纯中文文案），ignore 取消该条目在跑的任务，restore 清空 `fingerprint` 让下一轮重新处理；claim 校验下载中标记（条目目录内的 `*.!qB`/`.part` 等）、合集未定文件、文件是否属于该条目，落 `claimed_*` 与 `media_item_id` 并解除阻塞任务。Go 侧不实现文件系统 watcher/sweep 与轮询入库（后台扫描/整理仍由 `library.scan`/`library.organize` 任务承担），claim 只持久化身份与解锁任务，不内联执行整理。
- `internal/library/qualityladder.go`：画质档位阶梯（无 ONNX/NER）。`RuleSpec` 从 `rule_set.spec` 宽松解析 `resolutions`/`media_sources`/`video_codecs`/`hdr_levels`/`platforms`/`upgrade_ladder`/`upgrade_keep_old`（缺省用内置默认表）；`ladderVector` 把文件的规格列映射成各维度等级向量，`compareLadderAt` 判断严格优于/并列/不可比，`usableVectors` 过滤掉缺维度（`platform` 恒为未知——台账无该列）的向量，因此比 Python 更多单元落到 `review`（保守）。
- `internal/library/duplicates.go`：重复文件检测引擎（只读）。候选为 `state='in_place'`、`media_item_id` 非空、未识别、未忽略的台账行，按 `(media_item_id, season_number, episode_number)` 分组且 `COUNT>=2`（排除 `kind='tv' AND episode_number=0`）；`statMany` 一次性 stat 取 `(st_dev, st_ino)`（`inode_unix.go`/`inode_windows.go`），`sameContent` 判同内容（同 inode，或 `size_bytes` 相等且两侧 `duration_seconds` 都存在且差 ≤ 2s）；`rankFiles`/`suggest` 产出建议保留文件与理由（阶梯最高 → 同档平手按标准文件名/更大体积/更早入库等确定性 tie-break），`foldSeasons` 把同条目的季/集单元折叠成视图。
- `internal/library/duplicate_scan.go`：扫描与读取。`ScanDuplicates` 全表重建 `library_duplicate_unit`（`bucket`/`tier`/`review_kind`/`file_ids`/`suggested_file_id`/`suggest_reason`/`extra_files`/`extra_bytes`/`scanned_at`），分级 `identical→safe`、`suggest_basis='ladder'` 且非部分可比 → `suggested`、其余 → `review`（`review_kind` 优先级：部分可比/缺分辨率 → `unknown`，分辨率不唯一 → `resolution`，HDR 不唯一 → `hdr`，否则 `same_tier`）；`SummarizeDuplicateUnits` 出三档统计与 `review_groups`；`ListDuplicateItems` 聚合条目/季/单元并做「台账现况校验」（存储的 `file_ids` 必须与实时 id 列表完全一致，否则隐藏不删；`episode_number=0` 的剧集行恒为陈旧）；`ScanState` 以 `job` 表（`job_type='library.duplicate-scan'` 最近 10 条）为唯一事实来源，`scanned_at` 取成功任务的 `finished_at`。
- `internal/library/share.go` + `internal/httpapi/m2_share.go`：条目分享管理（`GET|POST|DELETE /api/v1/libraries/{library_id}/items/{media_item_id}/share`）。对齐 Python `shares.py`/`share.py`：每个条目仅一个有效分享（`revoked_at IS NULL AND expires_at > now`），重复创建幂等返回已有分享与 `SHARE_EXISTS`；有效期仅 1/3/7/30 天（默认 7），密码 trim 后 4..32 字符（原始上限 64），Fernet（`App.Box`）加密落库、视图解密返回；`url` 取 `app.server.external_url` 去尾斜杠拼 `/s/{slug}`；吊销置 `revoked_at` 并递增 `password_version`，重复吊销幂等；slug 16 位 URL-safe 随机串；时间字段输出 `+00:00`；条目不在库/不存在/库不存在分别 404 `itemHasNoFiles`/`itemRemoved`/`configMissing`。
- `internal/library/reconcile.go` + `internal/httpapi/m2_reconcile.go`：历史根路径迁移修复（预览只读、执行复用扫描任务）。预览按旧根/新根相对路径统计同路径候选、可安全合并（双方身份确认且媒体条目/季集一致）、身份冲突、未确认与仅标缺失数量，恒返回 `disk_files_to_delete=0`，不触碰磁盘或数据库；执行以 `reconcile_root_change`/`previous_root_paths`/`reconcile_new_root_paths` 输入入队 `library.scan`：扫描前按同相对路径迁移台账（旧根可访问时要求同 inode，旧根不可达时按尺寸+mtime 指纹回退，新增别名根保留原主路径并复用单行），扫描后对已移除根收口（同身份合并到新路径行、身份冲突/多候选保留并记错、旧根仍可访问不标缺失、缺失行仅在 `auto_clear_missing` 且新根实际扫到文件且无不可读目录/取消时自动删除台账），只改数据库记录、绝不删除磁盘文件；根路径更新触发的重扫复用同一逻辑。
- `internal/httpapi/m2_showcase.go`：首页展示条目（`GET /api/v1/libraries/showcase`）。按 Python `showcase.py`：`ids` 去重后保留正 ID 并截断到 60 条，按请求顺序返回可见且符合读者内容分级限制的条目；可见性按 `library_file` 归属库或 `scrape_library_id` 判定；背景图/Logo 本地资产优先（带 mtime 版本）否则回落 TMDB 图床（`w1280`/`w500`，基址取 `TMDBImageBaseURL`），Fanart 绝对 URL 原样保留；简介按读者语言翻译回退，类型按 `genre_ids` + `scrape_language` 与读者语言族本地化（未知 ID 输出十进制串），`title_translations` 含读者语言时隐藏 Logo。
- `internal/library/storedtext.go`：把台账里存的中文文案按读者语言重渲染（`LocalizeStoredFields`/`LocalizeOptionalText`/`LocalizeStoredField`，兼容旧纯中文文案）。
- `internal/library/missing.go` + `internal/httpapi/m2_missing.go`：缺失清单与清理。清单只取该库 `state='missing'` 且 `media_item_id` 非空的台账行（未识别的缺失行不进清单），按条目聚合、条目内文件按 `(season_number, episode_number)` 升序、整体按 `title` 排序；`subscription_id` 按 `subscription.media_item_id`（唯一索引）带出，提示「清理后订阅可能重新下回来」；`poster_url` 本地资产优先（`media_metadata.poster_file`），缺失时回落 `media_item.poster_path` 的图床地址。清理只 `DELETE` 台账行（可按 `media_item_id` 限定），绝不碰磁盘与回收站，删到行才刷新库统计，返回 `{"cleared": N}`。
- `internal/library/source_annotation.go` + `internal/httpapi/m2_source_annotations.go`：整季片源人工标注。候选/更新统一口径为该条目该季 `state='in_place'` 且 `media_source IS NULL OR media_source_manual=1` 的台账行（按 `(episode_number, file_path)` 升序），写入 `media_source` 与 `media_source_manual=1`（`updated_at` 同步），名称解析出的已知片源不覆盖；`user-lowest` 消息使用 `library.operations.lowestSource` 标签；条目不存在返回 404 `errors.library.itemIdMissing`。Go 无订阅/wanted 快照对账，`snapshots` 恒为 0（不触发搜索）。

#### M2 已实现路由清单（method + path + operationId）

- Jobs：`GET /api/v1/jobs` `jobs.list`；`POST /api/v1/jobs/dismiss-all` `jobs.dismiss-all`；`GET /api/v1/jobs/health` `jobs.health`；`GET /api/v1/jobs/stream` `jobs.stream`；`GET /api/v1/jobs/{job_id}` `jobs.show`；`POST /api/v1/jobs/{job_id}/cancel` `jobs.cancel`；`POST /api/v1/jobs/{job_id}/retry` `jobs.retry`；`POST /api/v1/jobs/{job_id}/dismiss` `jobs.dismiss`；`POST /api/v1/jobs/{job_id}/undismiss` `jobs.undismiss`；`GET /api/v1/jobs/{job_id}/events` `jobs.events`；`GET /api/v1/jobs/{job_id}/wait` `jobs.wait`。
- 调度：`GET /api/v1/scheduled-tasks` `app.tasks.list`；`PUT /api/v1/scheduled-tasks/{task_key}` `app.tasks.update`。
- 刮削配置：`GET|PUT /api/v1/scrape/config` `scrape.show`/`scrape.set`；`GET|PUT /api/v1/scrape/fanart` `scrape.fanart.show`/`scrape.fanart.set-key`；`GET /api/v1/scrape/language-options` `scrape.languages`；`GET /api/v1/scrape/country-options` `scrape.countries`；`GET /api/v1/scrape/storage-estimate` `scrape.storage-estimate`。
- 媒体库写入：`POST /api/v1/libraries` `library.create`；`PUT /api/v1/libraries/display-order` `library.reorder`；`GET /api/v1/libraries/routing-options` `library.list-routing-options`；`GET /api/v1/libraries/source-providers` `library.list-source-providers`；`GET /api/v1/libraries/showcase` `ui.library.showcase`；`PUT|DELETE /api/v1/libraries/{library_id}` `library.update`/`library.delete`；`POST /api/v1/libraries/{library_id}/default-selection` `library.set-default`；`GET|POST|DELETE /api/v1/libraries/{library_id}/cover` `libraries.cover`/`library.cover.set`/`library.cover.clear`；`POST /api/v1/libraries/{library_id}/scan` `library.scan.start`；`POST /api/v1/libraries/{library_id}/scan/stop` `library.scan.stop`；`POST /api/v1/libraries/{library_id}/file-organization-preview` `workflow.library.organize-files.preview`；`POST /api/v1/libraries/{library_id}/file-organizations` `workflow.library.organize-files.start`。
- 路径对账修复：`POST /api/v1/libraries/{library_id}/path-reconciliation-preview` `workflow.library.reconcile-paths.preview`；`POST /api/v1/libraries/{library_id}/path-reconciliations` `workflow.library.reconcile-paths.start`。
- 回收/删除：`GET /api/v1/libraries/trashed-files` `library.recycle.list`；`POST /api/v1/libraries/trashed-files/purge` `library.recycle.purge`；`POST /api/v1/libraries/trashed-files/restore` `library.recycle.restore`；`GET /api/v1/libraries/{library_id}/items/{media_item_id}/delete-preview` `library.items.delete-preview`；`DELETE /api/v1/libraries/{library_id}/items/{media_item_id}` `library.items.delete`；`DELETE /api/v1/libraries/{library_id}/items/{media_item_id}/files/{file_id}` `library.items.delete-file`；`POST /api/v1/libraries/{library_id}/items/{media_item_id}/files/{file_id}/restore` `library.items.restore-file`；`POST /api/v1/libraries/{library_id}/items/{media_item_id}/files/{file_id}/purge` `library.items.purge-file`。
- STRM：`GET /api/v1/library-strm/pending` `library.strm.list-pending`；`POST /api/v1/library-strm/files/{file_id}/probe` `library.strm.probe`。
- 缺失清单：`GET /api/v1/libraries/{library_id}/missing` `library.missing.list`；`POST /api/v1/libraries/missing-record-clearances` `library.missing.clear-records`。
- 重复文件：`GET /api/v1/libraries/duplicate-files` `library.duplicates.list`；`POST /api/v1/libraries/duplicate-files/scan` `library.duplicates.scan`（202 + `{"started","job_id","created"}`，任务类型 `library.duplicate-scan`）；`POST /api/v1/libraries/duplicate-files/resolve` `library.duplicates.resolve`；`POST /api/v1/libraries/duplicate-files/resolve-all` `library.duplicates.resolve-all`。
- 片源标注：`GET /api/v1/libraries/media-source-annotations/candidates` `library.items.list-media-source-annotation-candidates`；`POST /api/v1/libraries/media-source-annotations` `library.items.annotate-media-source`。
- 自动入库监听：`GET|POST /api/v1/import-watch` `watch.list`/`watch.create`；`PUT|DELETE /api/v1/import-watch/{rule_id}` `watch.update`/`watch.delete`；`GET /api/v1/import-watch/{rule_id}/entries` `watch.entries`；`POST /api/v1/import-watch/entries/{entry_id}/claim` `watch.entries.claim`；`POST /api/v1/import-watch/entries/{entry_id}/ignore` `watch.entries.ignore`；`POST /api/v1/import-watch/entries/{entry_id}/restore` `watch.entries.restore`。
- 成员写：`POST /api/v1/members` `members.create`；`PUT|DELETE /api/v1/members/{member_id}` `members.update`/`members.delete`；`PUT /api/v1/members/{member_id}/status` `members.status.set`；`POST /api/v1/members/{member_id}/reset-password` `members.password.reset`；`POST /api/v1/members/{member_id}/sign-out` `members.sign-out`；`GET /api/v1/members/{member_id}/avatar` `members.avatar.download`。
- 账号/设备：`GET /api/v1/auth/accounts` `auth.accounts.list`；`POST /api/v1/auth/accounts/switch` `auth.accounts.switch`；`DELETE /api/v1/auth/accounts/{username}` `auth.accounts.remove`；`GET /api/v1/auth/devices` `auth.devices.list`；`GET /api/v1/auth/devices/current` `auth.devices.current`；`DELETE /api/v1/auth/devices/current` `auth.devices.revoke-current`；`PATCH|DELETE /api/v1/auth/devices/{device_id}` `auth.devices.rename`/`auth.devices.revoke`；`POST /api/v1/auth/devices/cleanup` `auth.devices.cleanup`。
- 识别/复核队列（无 NER）：`GET /api/v1/libraries/identification/review-cases` `library.identification.list-review-cases`；`GET /api/v1/libraries/identification/unidentified-files` `library.identification.list-unidentified-files`；`GET /api/v1/libraries/identification/ignored-files` `library.identification.list-ignored-files`；`POST /api/v1/libraries/identification/review-decisions` `library.identification.resolve-review`；`POST /api/v1/libraries/identification/unidentified-file-ignores` `library.identification.ignore-all-unidentified-files`；`POST /api/v1/libraries/identification/ignored-file-restorations` `library.identification.restore-files`；`POST /api/v1/libraries/identification/file-title-assignments` `library.identification.assign-files-to-title`；`POST /api/v1/libraries/identification/files/{file_id}/title-assignment` `library.identification.assign-file-to-title`；`POST /api/v1/libraries/identification/files/{file_id}/ignore` `library.identification.ignore-file`；`POST /api/v1/libraries/identification/files/mark-as-extras` `library.identification.mark-files-as-extras`。
- 元数据刷新/重识别/美术图：`POST /api/v1/libraries/{library_id}/metadata/refresh` `library.metadata.refresh-library`；`GET /api/v1/libraries/{library_id}/metadata/refresh/progress` `library.metadata.get-refresh-status`；`POST /api/v1/libraries/{library_id}/metadata/refresh/stop` `library.metadata.stop-refresh`；`POST /api/v1/libraries/{library_id}/items/{media_item_id}/metadata/refresh` `library.items.refresh-metadata`；`POST /api/v1/libraries/{library_id}/items/{media_item_id}/reidentification-preview` `library.items.preview-reidentification`；`POST /api/v1/libraries/{library_id}/items/{media_item_id}/reidentifications` `library.items.reidentify`；`GET /api/v1/libraries/{library_id}/items/{media_item_id}/artwork` `library.artwork.download`；`GET /api/v1/libraries/{library_id}/items/{media_item_id}/artwork/candidates` `library.artwork.list-candidates`；`POST /api/v1/libraries/{library_id}/items/{media_item_id}/artwork/select` `library.artwork.select`；`GET /api/v1/libraries/{library_id}/items/{media_item_id}/similar` `ui.library.items.similar`。
- 条目分享管理：`GET|POST|DELETE /api/v1/libraries/{library_id}/items/{media_item_id}/share` `library.items.share.get`/`library.items.share.create`/`library.items.share.revoke`。

#### M2 与 Python 参考/契约的已知差异与未完成项

- 扫描/识别现在真正调用 TMDB：识别链按 `path tag → NFO → 名称收敛` 顺序裁决，成功写 `media_item(source='tmdb')`，失败写入 `unidentified_code`/`unidentified_message`/`unidentified_candidates` 并挂临时本地身份（`identity_source='local'`）进待识别队列；TMDB 不可达记 `tmdb_unreachable`、不盖 `resolved_version`，下一轮扫描重试。**没有 NER**：`guessEvidence` 用确定性文件名/目录解析（「Title (Year)」约定优先、季集证据跨源合并）替代 Python 的 NER 标题抽取；由此 `normalize_title` 不做 OpenCC 繁→简（无字典依赖，纯 Go），标题归一化只用大小写/标点/空白折叠——这是有意偏差，冷门繁中标题的匹配率会低于 Python。
- 刮削链按 Python `media_scrape.py` 语义实现：阶段进度、图片尺寸/质量/语言 tier、`sources.json` 来源台账、媒体目录镜像的「只增不删 + 图片按更新时间覆盖 + NFO 仅高置信身份写」、吸收侧以 `nfo_mirror_fingerprint` 识别自家副本。差异：Go 无 ffprobe/probe 管线，规格列（`width`/`height`/`video_codec`/`duration` 等）保持 NULL；无订阅/wanted 对账，孤儿清理只做防御性查表。
- 元数据刷新与重识别基于既有任务系统（`library.metadata.refresh`/`media.metadata.refresh`），进度写 `job_event` 供 `/jobs/{id}/events` 与 SSE 消费；`metadata/refresh/progress` 是同步快照。停止刷新走任务取消（无进行中任务返回 409 `errors.library.noMetadataRefresh`）。
- 美术图候选/选择：候选按与自动选择完全相同的 tier 排序返回（首项即默认策略选中项），Fanart.tv 候选以 `source: "fanart"` + 绝对 URL 混入；选择写 `poster_path`/`backdrop_path`/`logo_path` 与对应 `*_locked`，并按 Python 语义把选中图落到资产目录与媒体目录；`file_path: null` 解锁回自动选择。
- 本地美术图读取 `GET .../artwork` 已注册，查找规则以 Emby `LocalImageProvider` 为准（扩展名优先级、Primary/Thumb/Logo/Backdrop 候选顺序、非混合目录判定、剧集海报跳过分集 sidecar、条目不存在 404 `itemRemoved`、库中无台账行 404 `itemHasNoFiles`、无图 404 `localArtworkMissing`）；Jellyfin `/Items/{item_id}/Images/{image_type}[/{index}]` 已实现，优先本地落库资产再回落同一候选列表。差异：`w` 参数按 1..10000 校验并返回 422，Web 接口忽略 `w` 直接返回原图（缓存头 `private, max-age=3600`）。
- 本地 `video` 库（`source=local`）的 NFO/图片/资产生成以 Emby 规则为准（见上 `local_nfo.go`/`local_artwork.go`/`local_assets.go`）：与 Python 参考的已知差异为——非混合目录会回退 `movie.nfo`（Python 旧实现只读 `<主干>.nfo`）；图片识别补齐 `.tbn/.gif/.svg` 与 Emby 候选顺序；`generate_thumbnails` 关闭时跳过整个本地资产步骤；`writers`/`sort_title` 因 Go schema 无列暂不落库；`genre`+`tag` 合并去重（无 tags 列）。
- 相似推荐 `GET .../similar` 已注册，打分规则与候选范围对齐 Python `similar.py`（含硬边界、系列排除、IDF、分级受众、单集时长、内容分级收窄）。差异：`badges` 查询参数被忽略，返回的条目视图角标字段恒为 `null`（与 Go 其它海报墙端点一致）；多库候选的条目视图沿用 `loadItem` 以范围内第一条台账行的库为落点（等价 Python `files[0].library_id`），不跨库聚合文件数。
- 条目分享管理 3 路由已注册，语义对齐 Python 条目分享（单条目唯一有效分享、幂等创建 `SHARE_EXISTS`、有效期枚举、密码校验与 Fernet 加密、`app.server.external_url` 拼分享 URL、吊销幂等并递增 `password_version`、时间 `+00:00`）。差异：仅实现条目分享，集合分享（`collection.share.*`）、分享列表/吊销（`shares.list`/`shares.revoke`）与公开访问 `/api/v1/share/*` 留待 M4；`GET` 无有效分享返回 `data: null`（Python 同）。
- 路径对账修复 2 路由已注册，预览/执行语义对齐 Python `scan.py` 的 `preview_root_path_reconcile`/`_relink_legacy_root_paths`/`_reconcile_removed_root_ledger_rows`/`_auto_clear_removed_root_ledger`（只读预览、旧根不可达指纹回退、别名根单行复用、冲突保留、已移除根缺失/自动清理可信条件）。差异：Go 扫描仅本地文件系统（无网盘/原盘/ffprobe 管线），且不实现字幕生成任务，因此 Python 中因 `subtitle.generate` 运行中而阻止合并的 busy 分支与字幕断点清理在 Go 不适用；自动清理只删除 `library_file` 台账行，不触碰磁盘。
- 首页展示 `GET /api/v1/libraries/showcase` 已注册，语义对齐 Python `showcase.py`（去重/正 ID/截断 60/请求顺序、归属库可见性、内容分级过滤、本地资产优先 + mtime 版本、TMDB/Fanart 图源、读者语言简介/类型/Logo 规则）。差异：Go 无分享访客身份（`principal.share`），Python 分享访客直接返回空列表的分支在 Go 不适用；其余与 Python 展示口径一致。
- 整理实现基础模板与副作用文件移动/台账更新，未实现远程/SMB/云盘传输与条目转移（`transfers`/`item-transfers`）与根路径合并（`consolidate-*`）。
- 回收/删除实现本地文件 trash 与数据库回收字段；未接入网盘回收站/硬链接字节统计（`linked_bytes` 当前为 0，`options` 为空，`cloud=null`）与分享（`share/*`）。
- 自动入库监听 8 路由已注册，语义对齐 Python 的规则校验、条目过滤与 ignore/restore/claim。差异：Go 无 inotify/轮询 watcher 与 sweep 调度（入库仍由 `library.scan`/`library.organize` 任务驱动），因此规则只保存配置与台账视图；`st_dev` 同设备判定在 Unix 用 `syscall.Stat_t.Dev`，Windows 用卷名哈希近似（跨盘硬链接本就不支持）；claim 持久化身份并解除阻塞任务，不内联跑完整整理流程；claim 遇到未配置 TMDB key 时返回 502 `UPSTREAM_ERROR`（`errors.tmdb.notConfiguredDiscover`），Python 参考此时抛出未捕获异常走 500。
- 缺失清单/清理 2 路由已注册，语义对齐 Python `list_missing`/`clear_missing`（未识别缺失行不进清单、按条目聚合、文件按季集升序、整体按标题排序、`subscription_id` 提示重新下回、只删台账不动磁盘、有删除才刷新统计）。差异：`poster_url` 的图床兜底走 Go 既有的 `tmdbImageURL`（固定 `original` 档），不按刮削设置的图片档位拼地址——与其它 Go DTO 一致；`subscription_id` 取该条目唯一订阅行（`uq_subscription_media_item`），Python 用同样的 `media_item_id` 映射。
- 重复文件 4 路由已注册（列表、扫描、单单元/整季决定、整档/整组决定）。语义对齐 Python `duplicates.py`/`duplicate_scan.py`：候选过滤、`(media_item, season, episode)` 分组 `COUNT>=2`、同 inode 或「尺寸相等 + 时长差 ≤ 2s」判同内容、三档分级与 `review_kind` 优先级、`review_groups` 统计、存储 `file_ids` 与实时台账不一致则隐藏、扫描状态以 `job` 表为准。差异：①无 ONNX/NER 发布名解析，阶梯向量只用台账规格列（`platform` 维度恒未知），因此比 Python 更多单元落到 `review`（保守，不会误判「可以放心清理」）；②`upgrade_keep_old` 只读 `rule_set.spec.upgrade_keep_old`，缺失按 `false`；③无「进行中升级」台账，`upgrading_units` 恒为 0、所有单元都按非在途处理（因此不会出现 Python 里因在途而压到 `review` 的分支）。`scan` 只写 `library_duplicate_unit`，不移动/删除任何磁盘文件；`resolve`/`resolve-all` 在决定前重新检测避免按过期结论删文件，保留的文件留在原地、其余移入回收站（`duplicate_cleanup` 原因，失败逐文件隔离），`keep_all` 只盖 `kept_at` 不动文件，决定后删除对应结论行并刷新库统计；整批上限 500 文件，超出返回 `remaining`/`oversized_units` 并提示逐条处理，结论过期时返回 `staleResult`。
- 片源人工标注 2 路由已注册（候选预览 + 整季标注），语义对齐 Python `source_annotation.py`：只改在位且片源未知或既有人工标注的行（写入 `media_source`/`media_source_manual=1`/`updated_at`），已知解析值不被覆盖，重复标注幂等、改标可再次调用；候选按 `(episode_number, file_path)` 排序、`file_name` 取路径 basename；条目不存在返回 404 `errors.library.itemIdMissing`，请求体/查询参数按 Pydantic 口径返回 422（含 `literal_error` 值域与 `season_number >= 0`）。差异：Go 无订阅/wanted 工单快照对账，`snapshots` 恒为 0；不触发搜索。
- 明确不做（里程碑归属）：章节图与片段（`chapter-images`、`items/{id}/segments|relations`，M4）；公开分享访问（`share/*`）与集合分享/分享列表（M4）；库间转移/根路径合并（`transfers`/`item-transfers`/`consolidate-*`，M2 后续补丁，本次不做）；认证自助（`auth/profile`、`auth/password`、`auth/avatar`、`auth/tokens`）与设备配对审批（`auth/device/*`、`auth/devices/requests/*`，后续里程碑）；云回收站与硬链字节统计（M5）；11 条 Jellyfin 保护路由（M4，见 3.8）；转码/HLS/Worker（M4）。以上路由保持未注册、走正常 404（不返回假响应）。
- 可选但未纳入本次交付（低成本可后续补）：`kinds/{kind}*`、`library gallery`、`relax` —— 均归 M2 后续补丁。
- 已移除的 ASR 字幕生成/预览路由（`library.subtitles.preview-generation`/`generate`）与旧 plugin 路由按契约保持 404。
- `_txlock=immediate` 是对冻结 DSN 行为的最小修正：解决并发扫描 + 任务状态写入时 SQLite 延迟事务升级失败；不改变 PRAGMA 语义或 schema。

### 3.10 M3 实现：站点、下载器、规则组、订阅（含智能）、搜索、扩展同步、推送

M3 沿用 `internal/httpapi` 按域新增文件，只新增内置目录/适配器包 `internal/sites` 与 `internal/downloaders`；入口仍为 `cmd/movieclaw`，不引入循环依赖。`httpapi.go` 注册 `registerSiteRoutes` / `registerDownloaderRoutes` / `registerRuleSetRoutes` / `registerSubscriptionRoutes` / `registerExtensionRoutes` / `registerSearchRoutes` / `registerPushRoutes`，并调用 `registerSubscriptionJobHandlers` 接入清理任务。

- `internal/sites/catalog.go` + `internal/sites/catalog/*.yaml`：嵌入 26 个内置站点配置（`site_id`/`display_name`/`base_url`/`web_base_url`/`framework`/`supported_auth_types`），使用无 YAML 依赖的轻量解析；按 framework 提供默认认证类型（`api` → `apikey`，`nexusphp` → `cookie`/`credential`）。
- `internal/httpapi/m3_sites.go`：`sites` 16 条路由（catalog/list/add/show/update/delete/status/protection/ratio-boost/pause/sync-stats/boost-pool/cleanup/boost-stats/verify/proxy）。站点配置与凭据落 `site_credential`，敏感字段用 `App.Box` 加解密；`verify` 异步执行并回写状态；`proxy` 校验目标路径/域名与响应类型后代理下载或图片；ratio boost 维护 `ratio_boost_task` 并在统计/清理接口中处理保护期与强制清理。
- `internal/downloaders/client.go`：内置 qBittorrent v2 API 与 Transmission RPC 客户端（登录 cookie / X-Transmission-Session-Id 协商、连接测试、任务列表/添加/删除/替换、传输限速读写、远程路径映射辅助）。
- `internal/httpapi/m3_downloaders.go`：`downloaders` 20 条路由（types/list/add/show/update/delete/default/status/verify/limits/tasks/file-sources/resolve-target/submit/submit-url/target-prefs/torrent delete/replace）。下载器密码用 `App.Box` 加密落库；提交与替换会调用 `rememberPushWatch` 记录推送关注项。
- `internal/httpapi/m3_rules.go`：`rule-sets` 5 条路由（list/create/update/delete/default）。校验 spec 字段白名单（resolutions/media_sources/video_codecs/hdr_levels/platforms/upgrade_ladder/upload 目标/free/min_seeders 等）与 match_rules 范围条件（`kind` 去重/双类型折叠）；提供默认规则组种子与默认组删除保护，被订阅引用时删除返回 409 `errors.ruleSets.inUse`。
- `internal/httpapi/m3_sub_types.go`：订阅域共享类型与查询辅助（订阅/wanted/activity/progress/季集合/媒体摘要、TMDB 季集与时间解析、期望单元与 wanted 工单生成、cleanup plan 数据结构和视图渲染）。
- `internal/httpapi/m3_subscriptions.go`：`subscriptions` 28 条路由（列表/创建/详情/更新/删除、follow-future、tracking-state、episode-hints、activities、active-downloads、missing-resource-searches、unsubscribe、removal-preview、season-cleanup、selected-torrent-downloads、upgrade-runs、smart-wait、title-preview、download-routing-preview、automation-readiness、today/recent-arrivals、smart-defaults/profiles/memory）。支持 `rules` / `smart` 两种 selection_mode、非创建者关注只读、季集上下限、缺失单元工单与 `subscription.cleanup` 任务（`registerSubscriptionJobHandlers` 经 jobs dispatcher 清理 torrent/回收站文件并写活动）；创建订阅时用 `Library.EnsureTMDBItem` 补建/刷新 TMDB 条目与季集。
- `internal/httpapi/m3_smart.go`：智能订阅默认值/档案/记忆、策略读写、候选筛选与评分、体检/预览/洗版/wait、最近到达与今日到达、自动化就绪检查；`smartPreferences`、`readSmartPolicy` 及 matcher 相关纯规则计算集中在此文件与 `m3_sub_types.go`。
- `internal/httpapi/m3_search.go`：`search` 路由（torrents + SSE stream、presets GET/PUT、titles TMDB+豆瓣、history CRUD/results）。内置站点搜索包含 M-Team 适配与 NexusPHP HTML 解析；M-Team 兼容字符串/数字 `id` 与 category，`status.mallSingleFree` 覆盖免费标记，站点时间按 `Asia/Shanghai` 解析后转 UTC；history 保存结果快照并按配额清理；presets 含默认 7 项、20 项上限与重名校验；`/api/v1/search/library` 沿用 M1 实现。
- `internal/httpapi/m3_missing.go`：`POST /api/v1/libraries/missing-redownloads`（OpenAPI tag `libraries`）。按库/条目把缺失单元重置或补建 `wanted_item` 工单并入队搜索，写活动 `activity.subscription.missingFilesRequeued`；新订阅路径按缺失单元显式 `insertWanted`。
- `internal/httpapi/m3_extension.go` + `guard.go`：`extension` 6 条路由（token GET/POST/DELETE、ping、sites、cookies）。`/api/v1/extension/token` 走 admin 会话；其余 `/api/v1/extension/*` 校验独立 Bearer sync token（未启用 `errors.auth.syncDisabled`，无效 `errors.auth.syncTokenInvalid`），token 用 `App.Box` 加密存 `app_setting` 并支持轮换/吊销；cookies 仅接受内置站点域名并加密落库，未知域名 404 `errors.extension.siteUnsupported`。
- `internal/httpapi/m3_push_types.go`：push 设置/设备/偏好读写、`push_outbox` 排队与保留清理、SSE waiter 注册与唤醒、relay 协议校验与 token 加密、设备密钥 sealed payload（`pushSeal`）、图片 token HMAC 签名等共享逻辑。
- `internal/httpapi/m3_push.go` + `m3_push_me.go`：`push` 17 条路由全部注册。管理面：`/push/channels`、`/push/channels/official`、`/push/relays` probe/create/update/delete/refresh、`GET /push/images/{token}`（salt `movieclaw.push.image.v1`，7 天 TTL）。个人/设备面：`/push/me`、preferences、muted-items、test（10s 节流）、registration PUT/DELETE、stream SSE、ack；stream 心跳 25s、poll 5s、上限 1h、支持 `Last-Event-ID`，发送 `status` 与 `notification` 事件；App 设备登记/流/ack 通过 `auth.VerifyBearerDeviceToken` / `ResolveDevice` 鉴权，`scope=transcode` 返回 403 `errors.auth.workerScope`。
- 其他：`internal/library/scrape.go` 导出 `EnsureTMDBItem`；`internal/library/items.go` 修复订阅创建时 `scrape_library_id` 被写成 0 的问题。

#### M3 已实现路由概览（按 OpenAPI tag）

- `sites` 16：`/api/v1/sites/catalog`、`/api/v1/sites`、`/api/v1/sites/sync-stats`、`/api/v1/sites/boost-pool`、`/api/v1/sites/boost-pool/cleanup`、`/api/v1/sites/boost-stats`、`/api/v1/sites/{site_id}`（show/update/delete）、`/api/v1/sites/{site_id}/{status,protection,ratio-boost,ratio-boost/pause,verify,proxy}`。
- `downloaders` 20：`/api/v1/downloaders/{types,tasks,file-sources,resolve-target,submit,submit-url,target-prefs}`、`/api/v1/downloaders/target-prefs/{category}`、`/api/v1/downloaders`（list/add）、`/api/v1/downloaders/{downloader_id}`（show/update/delete）、`/api/v1/downloaders/{downloader_id}/{default,status,verify,limits}`、`/api/v1/downloaders/{downloader_id}/limits`（PUT）、`/api/v1/downloaders/{downloader_id}/torrents/{info_hash}`（DELETE）、`/api/v1/downloaders/{downloader_id}/torrents/{info_hash}/replace`。
- `rule-sets` 5：`/api/v1/rule-sets`（list/create）、`/api/v1/rule-sets/{rule_set_id}`（update/delete）、`/api/v1/rule-sets/{rule_set_id}/default`。
- `subscriptions` 28：`/api/v1/subscriptions`（list/create）、`/api/v1/subscriptions/smart-defaults`、`/api/v1/subscriptions/smart-profiles/{kind}`、`/api/v1/subscriptions/smart-memory`、`/api/v1/subscriptions/title-preview`、`/api/v1/subscriptions/download-routing-preview`、`/api/v1/subscriptions/automation-readiness`、`/api/v1/subscriptions/today-arrivals`、`/api/v1/subscriptions/recent-arrivals`、`/api/v1/subscriptions/{subscription_id}`（get/patch/delete）、`/api/v1/subscriptions/{subscription_id}/{activities,active-downloads,tracking-state,follow-future,episode-hints/dismiss,missing-resource-searches,following,removal-preview,season-cleanup,selected-torrent-downloads,upgrade-runs}`、`/api/v1/subscriptions/{subscription_id}/wanted/{wanted_id}/smart-wait`。
- `search` 10：`/api/v1/search/torrents`、`/api/v1/search/torrents/stream`、`/api/v1/search/presets`（GET/PUT）、`/api/v1/search/titles`、`/api/v1/search/history`（GET/DELETE）、`/api/v1/search/history/{history_id}`、`/api/v1/search/history/{history_id}/results`、`/api/v1/search/library`（M1 实现）。
- `extension` 6：`/api/v1/extension/token`（GET/POST/DELETE）、`/api/v1/extension/ping`、`/api/v1/extension/sites`、`/api/v1/extension/cookies`。
- `push` 17：`/api/v1/push/channels`、`/api/v1/push/channels/official`、`/api/v1/push/relays`、`/api/v1/push/relays/probe`、`/api/v1/push/relays/{relay_id}`（PATCH/DELETE）、`/api/v1/push/relays/{relay_id}/refresh`、`/api/v1/push/images/{token}`、`/api/v1/push/me`、`/api/v1/push/me/preferences`、`/api/v1/push/me/muted-items/{item_id}`（PUT/DELETE）、`/api/v1/push/me/test`、`/api/v1/push/me/registration`（PUT/DELETE）、`/api/v1/push/me/stream`、`/api/v1/push/me/ack`。
- 另有 `POST /api/v1/libraries/missing-redownloads`（tag `libraries`）。

#### M3 与 Python 参考映射、已知差异与未完成项

- Python 参考路径：
  - 站点：`src/movieclaw_api/api/routes/sites.py`、`schemas/site.py`、`services/site_*.py`、`services/ratio_boost.py`、`src/movieclaw_tracker/**`（含 `frameworks/nexusphp.py`、`sites/custom/*.py`、`auth.py`、`datetime_utils.py`、`ratelimit.py`）。
  - 下载器：`src/movieclaw_api/api/routes/downloaders.py`、`schemas/downloader.py`、`services/downloader_config.py`、`services/downloader_paths.py`、`src/movieclaw_plugins/{qbittorrent,transmission}/**`。
  - 规则组/匹配：`src/movieclaw_api/api/routes/rule_sets.py`、`services/rule_sets.py`、`src/movieclaw_matcher/**`。
  - 订阅/智能：`src/movieclaw_api/api/routes/subscriptions.py`、`schemas/subscription.py`、`services/subscription/*`、`src/movieclaw_matcher/smart*.py`、`services/channel_push.py`。
  - 搜索：`src/movieclaw_api/api/routes/{search,web_search}.py`、`schemas/{search,library_search}.py`、`services/search_runs.py`、`services/site_search.py`、`services/library/search*.py`。
  - 扩展：`src/movieclaw_api/api/routes/extension.py`、`schemas/extension.py`、`services/site_access.py`。
  - 推送：`src/movieclaw_api/api/routes/push.py`、`services/push/*`（`admin`, `alerts`, `channels`, `dispatcher`, `engine`, `hub`, `images`, `me`, `notify`, `outbox`, `preferences`, `registration`, `relay`, `rules`, `status`, `arrivals`, `downloads`, `card_content`, `cards`, `core_rules`, `audience`, `im`, `labels`, `plugin_rules`）。
- 站点/刷流：验证通过异步 goroutine 回写状态；ratio boost 目前维护任务与统计/清理接口，未新增常驻刷流调度器或自动下载策略 worker。
- 下载器：仅内置 qBittorrent/Transmission 适配器，不接 Python 插件下载器扩展；远程路径映射与限速读写已实现。
- 搜索：站点搜索为内置站点（含 M-Team 特殊适配与 NexusPHP 解析），不接 Python 插件站点；标题搜索调用 TMDB 与豆瓣；Go 未引入 Python `search_runs` 后台任务，搜索按请求同步/SSE 返回。
- 扩展：实现 sync token 与 cookies 同步及站点列表，不包含浏览器扩展前端。
- 推送：管理面、个人偏好、设备登记、SSE outbox、ack、test 与 relay 调用已实现；M5.2 已补齐进程内 APNs 中继 dispatcher（候选通道与官方多地址切换、`ok/unregistered/bad_token/rate_limited/apns_error/topic_not_allowed` 结果处理、通道/设备限额封锁、30s/120s 重试与 24h 过期、通道视图 quota/blocked 状态），`POST /api/v1/push/me/test` 复用该 dispatcher；`/api/v1/channels/im/push-config`（GET/PUT）已挂载，复用管理员推送偏好与旧事件映射（`push_dispatch`→`subscription.download_started`、`push_imported`→`subscription.fulfilled`）。剩余差异：尚无业务通知引擎/事件订阅调用 dispatcher（当前仅测试推送触发），无 MovieClaw Cloud 续签/健康检查与官方通道 `unauthorized/forbidden` 自动 renew、`clear_blocks` 联动；重试队列为进程内内存态（重启丢失，与 Python 内存任务语义一致）；`/api/v1/channels/im/push-test` 属暂缓线路，保持未注册走正常 404。
- 订阅/智能：清理任务已接入 jobs dispatcher；周期自动搜索/选种后台调度与 `ratio` 刷流常驻 worker 不在 M3 范围内，接口与工单数据已准备。

### 3.11 M4 实现：播放全链路、Jellyfin 全量、字幕/章节、合集与分享、reels/drives、存储

M4 沿用 `cmd/movieclaw` 单入口与 `internal/` 无循环依赖；M4 路由按域放在 `internal/httpapi/m4_*.go`，测试为 `m4_*_test.go`。详细分批备注与已知差异见 `m4-plan.md`，本节为汇总：

- **M4.1 播放状态与偏好**：`playback.policy.show|set`、`auto-skip`、`marks.get|set`、`progress`、`history|history.clear`、`device.revoke`、`stats|stats.watch|stats.qoe`、`activity|activity.end`、`viewings`、`client-log`、`metric.report`、`favorites.gallery`、`attempt.get`、`sync.catalog|import|state`、`hardware.probe`（按 `vaapi,qsv,nvenc,videotoolbox` 顺序检查 ffmpeg encoders 与设备节点，进程内缓存）。已知差异：活动 delivery 仅按 direct/null 推断，`activity.end` 不能中断真实取流/转码；gallery 标题排序无拼音；sync 仅管理员可调用；`viewings` 未接活动会话与片尾 completion_options；`client-log` 仅记录不落库；QoE `begin_attempt` 后台建行与 ServeTally 取流统计未实现。
- **M4.2 播放文件附加能力**：`playback.files/{file_id}/fonts`（ASS 内嵌字体抽取与缓存、签名下载）、`disc`/`bluray`（MPLS 主片、CLPI EP_map、目录树、UDF ISO 只读与 Range）、`trickplay`（索引与雪碧图，禁用 OCR）、`sessions/{session_id}` HLS/诊断/分段/停止骨架；`config` 增加 `TranscodeDir`、`PlaybackSubsCacheDir`、`TrickplayCacheDir`。已知差异：M4.2 阶段的分片/init 占位文件在 M4.3 接入真实 ffmpeg/Worker；token 暂未携带设备标识，`activity.device_ended` 拒绝窗口未在取流端点生效。
- **M4.3 转码会话与 Worker**：`transcode-worker/config` GET/PUT、`status`、`devices/{device_id}/config`、数据面 `source|source.ffconcat|poster|clips/{index}|artifacts/{name}`；本地/远程执行后端、ffmpeg/ffprobe 进程组回收、并发/磁盘配额、缓存计划指纹复用与淘汰、最小 RFC6455 Worker 注册/心跳/能力协商/限流/派单/seek 重启/渐进分片、grant 与上传台账。已知差异：无 WebP 编码依赖，poster 不生成 328px `poster-card` webp 变体；未移植 DVD 目录/ISO 解析与 copy 档关键帧索引/`probe_keyframe_before`；`decide` 仍走简化决策视图（未完全接入执行后端/带宽降档/HEVC 输出选择）；非 `local_bytes` 源受缺少网盘 `stream_target`/`mounted_redirect` 适配器影响仍返回 `sourceOffDisk`。
- **M4.4 Jellyfin 全量**：补齐 11 条 protected 模板（ActiveEncodings、Download/File、Similar、Persons、GroupingOptions、Trickplay、字幕流），双前缀 `/` 与 `/emby` 覆盖冻结矩阵 85 模板中的全部受保护路由；`UserPlayedItems`/`UserFavoriteItems`、`Playing/Progress/Stopped` 与网页 marks/progress 共用落库逻辑；HLS master/main/init/分段、Trickplay 图片、外挂字幕 GBK→UTF-8 与 srt/vtt/ass 转换、默认轨策略与轨记忆、合集/BoxSet/虚拟媒体库。已知差异：内嵌字幕 `/Subtitles/{embedded}` 不做真实抽取（返回空 body 404）；无 Python `ensure_strm_spec`/`direct_play_byte_patches` 与精确关键帧索引，统一走 Go 决策/会话运行时的均匀分段；非 `local_bytes` 源下载/取流不可用；TS 仅在本机硬件或远程 mpegts Worker 可用时计为硬件；DVD 目录/ISO 原盘解析沿用蓝光范围。
- **M4.5 字幕与媒体文件**：`libraries/files/{file_id}/subtitles` DELETE、`subtitles/preview`、`subtitles/timing-calibration`、`original`、`thumb`、`items/{id}/segments|relations`、`chapter-images`（整库/条目）；`images/assets/*`、`images/people/*`；外挂字幕读取与转换、内嵌文本字幕 ffmpeg 抽取缓存、章节内嵌探测/合成/抓图（HDR/DV 滤镜链、墓碑与单文件预算、`chapter_job` 投影、扫描后自动入队章节作业）。已知差异：冻结 OpenAPI 中 `library.subtitles.preview-generation`/`generate` 保持移除（404），因此 PGS seconv/Tesseract 转换与字幕生成不在 Go 提供；original/thumb 的 `variants`/`w`/`size=screen` 忽略；`handleSubtitles` 仍为占位；`library.scan` 后章节作业已接入，入库监视（watch ingest）管线尚未实现，对应入库后钩子不适用；跳过片头/片尾（skip-segments）与重复扫描自动入队钩子尚未接入扫描处理器。
- **M4.6 分享与集合**：`collections` 12 条（CRUD/条目/封面/图廊/系列/排序/规则求值/权限）、`collection.share.*`、`shares.list|revoke`、公开 `/api/v1/share/{slug}/*`（探针/解锁 Cookie/合集与条目/分集/图片资产/SSRF 防护图片代理/播放决策/会话/进度/心跳/停止）。已知差异：Go 拼贴图为简化构图（深底 + 最多 4 张居中裁剪海报，无 Pillow 氛围模糊/灯箱/圆角/倒影）；无 WebP 编码，`w` 派生图以 JPEG 返回且无磁盘派生缓存；`local_meta.director_credits`/`actors` 为空、`still_url` 恒为空；`share.image-proxy`/`artwork`/`asset`/`thumb` 忽略 `w` 派生；分享进度只维护活动页会话，不写 `playback_state`/`playback_log`。
- **M4.7 reels/drives/存储**：`reels` 8 条（feed/facets/events/preview/clips policy/stats/clear/stream）含 Matroska/MP4 容器索引、Python 兼容 MT19937 加权顺序、片段预切队列/作业/断点续跑/响度补偿；`drives` 14 条休眠契约（无 Python 插件运行时与网盘后端，账号/设置/登录入口按契约返回 409/404 或本地投影）；`app/storage` 与 `app/storage/{key}/clean`（22 个登记项、移除项不注册/不创建/不清理、后台快照、busy 跳过、孤儿清理）。已知差异：reels `/tips/*` 与“开启片段预切”建议未挂载；容器索引缓存暂未做 Python 的 8 项 LRU；DVD 光盘切段不支持；入库后自动 `on_file_changed` 排档钩子未接入；`ui/preferences` 路由未挂载；drives 不包含网盘插件运行时/真实后端探测/登录/挂载/上传下载/STRM 与下载任务清理钩子；`/drives/logins` 无会话存储；`used_today` 恒 0、`backend_available` 恒 false；升级前遗留的移除特性路径（`data/models`、`data/cache/subtitle_gen`、旧插件文件/目录）被 Go 忽略且不清理。
- **M4.8 收尾验收**：`m4_contract_test.go` 冻结 M4 契约（非豁免的 547 个 OpenAPI 操作全部挂载，未挂载集合与显式 allowlist 精确相等，且移除路由未重新注册）；`server/acceptance/m4_e2e_probe.py` 对 acceptance 种子后端执行端到端验收（健康/spec 头、登录、播放策略/标记/进度、合集 CRUD 与分享、公开分享访问与撤销、存储登记表、休眠 drives、reels facets、转码配置、片段/关系）；`differential/smoke_requests.json` 增加只读 `m4` profile（6 个请求）并可由 `diff_harness.py --profile m4` 对 Python 参考执行差分。当前环境无 Python v0.54 参考依赖（无 `.venv`/FastAPI），故 live Python 差分未在本机执行，仅完成 Go 侧自校验与端到端实跑；4C8G 性能门槛仍按 `benchmarks.md` 留待 M6/独立验证。

## 4. 后续阶段包拆分规划（M1–M6）

M5 详细任务清单见 `m5-plan.md`，M6 详细任务清单见 `m6-plan.md`。M5 主线验收已完成：7 条主线冻结操作（Webhook 5 + `channels.im.push.config.get|update` 2）与 `/api/v1/wasm-plugins` 新契约全部挂载，59 条暂缓操作（LLM/Agent/MCP/通道）继续保留在 `m4_contract_test.go` allowlist 并逐条标注「暂缓（LLM/Agent/MCP/通道）」，旧 `/api/v1/app/plugins`、`/api/v1/plugins/...`、`/api/v1/ui/apps` 保持 plain 404；`m5_acceptance_test.go` 以真实 SQLite seed + fake upstream 覆盖 Webhook、推送偏好/测试推送与真实 WASM 包加载/KV 隔离/失败死信隔离。4C8G 性能验证仍留 M6，完整 M5 验收待暂缓线路恢复。M5.3 WASM 插件宿主已落地：`server/internal/pluginhost` 基于 wazero v1.10.0 提供 WASI preview1 沙箱、ABI v1、包签名/哈希校验、默认拒绝权限模型、KV 隔离、敏感设置 `enc::`、生命周期（上传/批准/启停/升级/回滚/卸载与 purge）、调度/事件/死信与日志审计；管理面 `/api/v1/wasm-plugins/...` 与契约文档 `wasm-plugin-contract.md` 已补齐，扩展表由 `contracts/m5_wasm_plugins.sql` 幂等应用且不改冻结基线。M5.4 独立内置插件已落地：qBittorrent（`qbittorrent-downloader`）、Transmission（`transmission-downloader`）与 STRM 预取（`strm-prefetch`）编入 `internal/pluginhost/builtins.go`/`builtin_strm.go`，状态落 `wasm_plugin_builtin`，共用 `/api/v1/wasm-plugins` 的权限/设置 schema/审计与启停，不能上传、批准、回滚或卸载；下载器类型按内置启用态过滤并保留既有配置；STRM 预取接入 `scheduled_task`/`task_run` 与领域事件（扫描入库、条目详情、收藏、播放开始），支持全量/按需模式、插队顺序、默认跳过慢容器与停用取消。已知差异：`mc_http_call` 仅有 ABI 约定，目录索引仅提供校验函数未接远程下载，第三方 `downloader` 权限暂只记录审计未驱动实际下载器；Discord/Telegram/飞书/微信通知通道依赖通道绑定/Agent，随暂缓线路延后，当前不注册。

M6.1 应用内更新已落地：`server/internal/update` 实现版本比较、GitHub Release/tag 查询（`UPDATE_API_BASE_URL` 覆盖与 ETag 缓存、瞬时网络退避重试）、`manifest.json` + `manifest.json.sig` Ed25519 强制验签（`UPDATE_MANIFEST_PUBKEY`）、产物 sha256 强制校验、`requires_runtime` 校验、镜像前缀（仅下载 URL）、overlay 暂存/原子切换、SQLite 备份 + 边车、进度、回滚三档（`switch`/`restore`/`unknown`）与暂存停机后恢复（TTL、恢复日志、中断撤销/提交点）、保留数清理（2–20，默认 5）与备份联动、启动清场残留 overlay、GitHub token `enc::` 加密与打码、`last-exit` 展示/清除；11 条冻结 `app.update.*` 路由由 `m6_update.go` 挂载并已移出 `m4_contract_test.go` allowlist，`app.update.model-*` 保持 404。Go overlay 清单扩展为平台产物（`files` 全量强制 sha256，`platforms` 可选映射，单产物 `movieclaw-<os>-<arch>.tar.gz` 或 `movieclaw.tar.gz`），产物解包后需含 `movieclaw` 可执行文件。更新操作审计暂以结构化 `log.Printf` 记录（仓库尚无通用审计表）。`m6_update_test.go` 以真实 SQLite seed + fake GitHub/下载上游 + 临时 Ed25519 密钥覆盖权限、检查/签名/哈希失败、镜像前缀、runtime 不匹配、应用/进度/退出码 43、回滚三档/基线、停机恢复与中断撤销、保留清理、token 加密与启动清场。M6.2 已完成：`docker/entrypoint.sh` 收敛为 Go 单二进制 supervisor（nginx 常驻前门 + `movieclaw` 后端），按 `current → previous → baseline` 解析 `data/updates/versions/v<ver>/movieclaw` + `manifest.json`，校验 `files`/`requires_runtime`/可执行位/`bad-*` 标记并导出 `MOVIECLAW_CODE_SOURCE`、`MOVIECLAW_CODE_ROOT`、`MOVIECLAW_OVERLAY_VERSION`、`MOVIECLAW_WEB_DIR`；启动/重启占位页与 `APP_STARTING` 503、`/api/v1/health` 的 `spec_hash`+`version` 探测、60s 宽限内连续 2 次启动失败标坏并回落（基线失败清标记）、异常退出 `updates/state/last-exit.json`、42/43 重启约定与 42 失败升级全量重启、运行期双链路健康看门狗均由契约测试覆盖。静态前端改由 Go 进程经 `MOVIECLAW_WEB_DIR` 托管（`internal/httpapi/m6_static.go`，SPA 回退且不劫持 Jellyfin/API 路由），`docker/nginx.conf.template` 移除 Next upstream 统一反代 `__API_PORT__`。Go 镜像契约测试位于 `server/internal/imagecontract`，旧 Python `tests/docker/test_entrypoint_*.py` 已迁移移除。M6.3 已完成：`Dockerfile` 改为 Go 多阶段镜像（Node 构建期打包纯静态 SPA + `CGO_ENABLED=0` 交叉编译 + seconv/Tesseract/jellyfin-ffmpeg7 运行镜像，无 Python/Node/旧插件/模型运行时），基线 `/app/bin/movieclaw` + `/app/web` + `/etc/movieclaw-runtime`（runtime-version=26，CI `runtime-guard.yml` 守卫外部依赖与镜像专属文件）；`server/internal/buildinfo.Version` 经 `-ldflags` 注入并用于健康响应/更新服务/推送/Webhook；发布物由 `server/cmd/release-artifacts` 与 `internal/releaseartifact` 生成确定性 `movieclaw-linux-{amd64,arm64}.tar.gz` + `manifest.json`（平台映射、sha256/size/url、changelog、alembic_heads）及可选 Ed25519 `manifest.json.sig`，`scripts/build-release-artifacts.sh` 与 `release.yml` 串联构建/上传/验签，私钥仅经环境变量/文件传入；`scripts/build-image.sh` 支持 `TAG`/`PLATFORM`/`CN_MIRROR`/`OFFLINE_BASE` 并调用 `docker/image-smoke-test.sh` 验证字幕运行时、无 Python/Node、健康检查/spec_hash/version、bootstrap/login 与静态前端 SPA 回退；`server/Makefile` 与 `go.yml`/`docker-image.yml`/`release.yml` 增加交叉编译/发布物校验/镜像构建冒烟 job，保留 `ci` 门禁。M6.4 已完成：在真实 4C8G NAS（Intel N100 / 7.7 GB）上按默认 79 库 / 69,798 文件 / 37,363 条目数据集、`SCHEDULER_ENABLED=false` 与真实管理员登录，交替运行 Python v0.54 参考与 Go 候选两对 30 轮 `perf_gate.py --compare-report`；Go 8 个延迟端点全部通过绝对 p50/p95 与相对 p95 ≤ 1.3× 门槛，主进程稳态/峰值 RSS 约 111/234 MB、容器 cgroup 峰值约 234 MiB，静态前端由 Go 自行托管；为达标落地了合集收藏 SQL 快路径、海报墙拼音排序缓存与按页批量水合、A-Z 索引聚合、搜索前缀+FTS 候选/默认分页及 `SCHEDULER_ENABLED` 开关，实测见 `benchmarks.md` 第 9 节。M6.6 已完成：真实规模 v0.54 数据卷（207,450,112 B `seed-ready.db` 副本 + 匹配 `.secret_key`、WAL、Python 旧 Cookie、`enc::` token、旧插件文件/`plugin_data`/`data/models`）上 `server/acceptance/m6_switch_drill.py` 38/38 通过（Python → Go 的 `spec_hash`/`instance_id`/nonce proof/旧 Cookie/库与设置/`enc::` 解密打码/旧插件保留/WAL 可见性；Go → Python 直接回滚含 Go Cookie 与旧插件路由恢复；模拟迁移 `m6future0001` 后 Go 拒绝启动、恢复 `pre-switch.db` 后 Python 恢复并记录原因），`server/acceptance/m6_update_drill.py` 52/52 通过（基线 1.0.0 → 签名 overlay 1.0.1/exit 43 重启/overlay 权限与 `current`/备份边车 → 坏版本 1.0.2 自动标坏回退 1.0.1 → 人工 baseline switch → 模拟迁移触发 restore 确认/停机恢复备份/迁移库归档 → 篡改签名拒绝不安装）；期间修复无 `/app/VERSION` 镜像的基线版本回退（`baselineVersion` 回退 state 记录）并在 `Dockerfile` 写入 `/app/VERSION`。M6.7 已完成：`.secret_key` 0600 原子创建且不覆盖已有/损坏密钥，`enc::` 敏感字段（GitHub token/插件设置/Webhook secret）不回显，日志脱敏；`m6_acceptance_test.go` 覆盖更新/回滚/overlay 解析/切换演练关键路径与验签/哈希/路径穿越/版本注入/overlay 权限/原子替换负向测试；11 条 `app.update.*` 全挂载、`app.update.model-*` 与旧插件路由 404；`govulncheck` 初扫发现 GO-2026-5970（`x/text@v0.34.0` 经 `norm.Form.String`）并升级 `x/text@v0.39.0` + Go 1.25.0（`golangci-lint` 升 v2.10.0），复扫 0 个调用链漏洞；运行镜像仍以 root 启动作为已知加固边界记录。M6.5 长稳 soak 已完成，报告见 `benchmarks.md` 第 10 节。

在 M0 实际目录基础上按域扩展，保持 `cmd/movieclaw` 单入口与 `internal/` 内部实现，不引入循环依赖：

| 阶段 | 新增/扩展包 | 职责 |
|------|-------------|------|
| M1 | `httpapi`（全量主 API 骨架）、`auth`、`members`、`settings`、`i18n`、`library`（列表/详情/搜索）、`playback`（决策/直链/Range/STRM）、`jellyfin`（Info/Auth/Items/stream）、`events`（SSE） | 平台核心 + 只读媒体库 + 直接播放/Jellyfin 最小闭环 |
| M2 | `scheduler`、`jobs`、`events`（outbox/死信）、`scanner`、`ingest`、`probe`、`scrape`、`metadata`、`artwork`、`nfo`、`recycle`、`matcher`（仅基础规则，无 NER） | 媒体库写入与后台体系 |
| M3 | `tracker`、`sites`（26 站点 YAML + NexusPHP）、`subscription`、`downloader`（qb/transmission）、`push` 下载通知、`ratio` | 订阅/站点/下载/刷流 |
| M4 | `playback`（五档/HLS/硬件/转码会话/Worker）、`jellyfin`（全量，按冻结路由清单）、`subtitle`（外挂/内嵌/PGS seconv+Tesseract、无 ASR）、`reels`、`cache`、`drives`、`trickplay`（无 OCR 部分） | 播放全链路 + Jellyfin 全量 |
| M5 | `agent`、`llm`（OpenAI Chat/Responses/ChatGPT 兼容）、`mcp`、`channel`、`push`、`webhook`、`pluginhost`（wazero WASM 宿主 + 权限）、内置 7 插件 Go 实现（当前主线已落地 qBittorrent/Transmission/STRM 预取，通道类 4 个随暂缓线路） | Agent/LLM/MCP/通道/推送 + 插件体系 |
| M6 | `update`（签名 overlay/回滚）、`sidecar`/entrypoint 集成、镜像构建（amd64/arm64）、soak 与切换工具 | 打包/升级/回滚/长稳/切换 |

约束：所有新包不重新引入 NER / ASR / VAD / PP-OCR / Python 插件运行时；外部二进制沿用 `jellyfin-ffmpeg7`/ffprobe、`seconv`、Tesseract（及语言包），进程管理使用 `os/exec` + `Setpgid` 整组回收，转码并发按 4 核限流（软转码 1 路，Remux/直通 ≤4）。事件/SSE 使用 `http.Flusher`/`ResponseController`，保持心跳、`Last-Event-ID`、1 小时上限。

## 5. 已知限制与后续验证

- M1 已交付平台核心 + 只读媒体库 + 直接播放/Range/STRM + Jellyfin 最小闭环；M2 已交付媒体库写入（库 CRUD/封面/扫描/整理/回收删除/STRM 探测）、刮削配置、任务台账/调度/领域事件/SSE、延后的成员/账号/设备写操作，以及识别/复核队列、在线刮削 + NFO 读写、元数据刷新/重识别、美术图候选/选择、自动入库监听规则与台账、缺失清单与清理、重复文件检测/扫描/处置；M3 已交付站点/刷流接口、qBittorrent/Transmission 下载器、规则组、订阅（含智能订阅）、搜索（含 SSE/历史）、浏览器扩展同步、缺失重下与推送（详情见 3.10）；M4 已交付播放全链路（状态/偏好/统计/同步/转码会话与远程 Worker）、Jellyfin 全量保护路由、字幕/章节/片段/关系、合集与公开分享、reels/drives 与存储管理（详情见 3.11）。其余保留的主 API（Agent/LLM/MCP、通道与 IM 推送配置、Webhook、插件体系、认证自助与设备配对、库间转移/根路径合并等）尚未注册，走正常 404（应用更新/回滚 11 条冻结操作已由 M6.1 注册）。M5 计划（`m5-plan.md`）覆盖其中 66 条冻结 OpenAPI 操作（LLM 21、Session/Agent 14、MCP 8、Channels 18、Webhook 5）及新 `/api/v1/wasm-plugins` 命名空间与内置 7 插件，尚未全部完成。当前阶段决定暂缓 LLM/Agent/MCP 与依赖它们的通道/IM、通道类内置插件（共 59 条冻结操作保留在 allowlist），主线已完成不依赖它们的 Webhook 5 条、`channels.im.push.config.get|update` 2 条、WASM 插件宿主与独立内置插件（qBittorrent/Transmission、STRM 预取），主线验收（M5.5）已完成；LLM 领域层 WIP 已提交到本地 `agent` 分支（`a53f01b67`，尚不可编译），待恢复时补齐 `m5_llm*.go` 与测试。Jellyfin 85 条冻结模板已全部覆盖（13 public + 72 protected，双前缀）。
- SSE `/api/v1/jobs/stream` 已在 M2 实现（admin 权限、Last-Event-ID 续传、心跳、1 小时上限），不计入未完成项。
- 第 1–8 节的本地基准在 Apple M4 上测得（含 M1 HTTP 端到端对照），仅作本地对照；M6.4 的 4C8G NAS 实机短压测见 `benchmarks.md` 第 9 节，M6.5 长稳 soak 见第 10 节；CI 只做 perf smoke（小数据量、短时）防止明显退化。
- 安全基线与 Python v0.54.0 对照已在 M0/M1 覆盖 `.secret_key`、Fernet/Argon2、Ed25519、Cookie 属性、错误信封/i18n/安全头、Jellyfin token 与匿名/成员移除路由；后续每阶段继续差分/回归。
