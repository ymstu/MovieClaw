# WASM 插件宿主与内置插件契约（M5.3/M5.4）

本文件定义 `/api/v1/wasm-plugins` 新命名空间、错误码、权限模型与持久化扩展。该命名空间不在 v0.54.0 冻结 OpenAPI 内，旧 `/api/v1/app/plugins`、`/api/v1/plugins/...`、`/api/v1/ui/apps` 永久保持 plain 404。

## 1. 管理面 API

全部要求管理员会话（成员返回 403）。

| 方法与路径 | 说明 | 成功响应 `data` |
|---|---|---|
| `GET /api/v1/wasm-plugins` | 插件列表 | `{items: PluginView[]}` |
| `GET /api/v1/wasm-plugins/{plugin_id}` | 插件详情 | `PluginView` |
| `PUT /api/v1/wasm-plugins/{plugin_id}/enabled` | 启用/停用，body `{enabled: bool}` | `PluginView` |
| `GET /api/v1/wasm-plugins/{plugin_id}/settings` | 按设置 schema 返回字段与值，敏感值打码 `********` | `SettingsView` |
| `PUT /api/v1/wasm-plugins/{plugin_id}/settings` | 保存设置并重启插件；body `{values: {key: value}}` | `SettingsView` |
| `POST /api/v1/wasm-plugins/{plugin_id}/settings/reset`（别名 `DELETE .../settings`） | 将设置恢复为 schema 默认值；内置与第三方通用 | `SettingsView` |
| `POST /api/v1/wasm-plugins/packages` | 上传 `.mcwasm`（multipart `file`）或 `.wasm`（multipart `file` + `manifest` + `signature`） | `PluginView`（`state=pending`） |
| `POST /api/v1/wasm-plugins/packages/{plugin_id}/approve` | 批准待批准版本，body 可选 `{permissions: string[]}`（缺省批准全部声明权限）；内置 ID 返回 409 `builtinManaged` | `PluginView` |
| `DELETE /api/v1/wasm-plugins/{plugin_id}` | 卸载；默认保留设置/KV/日志/死信，`?purge_data=true` 一并清除；内置插件返回 409 `builtinManaged` | `{ok: true}` |
| `POST /api/v1/wasm-plugins/{plugin_id}/rollback` | 回滚到上一个已批准版本；内置插件返回 409 `builtinManaged` | `PluginView` |
| `GET /api/v1/wasm-plugins/{plugin_id}/logs?limit=` | 插件脱敏日志与审计记录（`limit` 1..500，默认 100） | `{logs: LogEntry[], audit: AuditEntry[]}` |
| `GET /api/v1/wasm-plugins/{plugin_id}/dead-letters` | 事件死信列表 | `{items: DeadLetterView[]}` |
| `POST /api/v1/wasm-plugins/{plugin_id}/dead-letters/{letter_id}/replay` | 重放一条未解决死信 | `{ok: true}` |
| `GET /api/v1/wasm-plugins/{plugin_id}/web[/{path}]` | 同源静态网页托管（默认 `index.html`）；`?page=<name>` 调用可选 `mc_render_page` | 文件内容 / HTML |
| `GET /api/v1/wasm-plugins/{plugin_id}/web?page=<name>` | 按 manifest `webui.pages` 渲染动态页面 | HTML |

网页托管响应覆盖全局安全头为 `X-Frame-Options: SAMEORIGIN` 与 `Content-Security-Policy: frame-ancestors 'self'`，并支持 `ETag` / `If-None-Match`（304）。

### 请求/响应形状

- `PluginView`: `id, name, publisher, description, state(pending|active|disabled|failed), enabled, version, api_version, active_version, pending_version?, builtin, removable, permissions[{name,details,approved}], approved_permissions[], installed_at, updated_at, last_error, kv_usage{keys,bytes}, web_enabled, readme?, versions[{version,api_version,status,sha256,created_at,approved_at}]`。内置插件恒为 `builtin=true, removable=false`，`permissions` 全部 `approved=true`，`versions` 为空。
- `SettingsView`: `{plugin_id, fields[{key,label,type,secret,required,options?,minimum?,maximum?,integer?,item_type?,value,has_value}], values{}}`；`secret` 字段在 API 中始终返回掩码 `********`。`type` 支持 `string|number|boolean|select|list`；`number` 可按 `minimum/maximum/integer` 校验，`list` 按 `item_type` 校验元素类型。
- `LogEntry`: `{id, level, message, fields, created_at}`；敏感字段名（含 `token`/`secret`/`password`/`key` 等）写入前替换为 `***`。
- `AuditEntry`: `{id, action, detail, created_at}`。
- `DeadLetterView`: `{id, plugin_id, event_seq, event_id, event_name, error, attempts, created_at, resolved_at?, resolution?}`。

### 上传格式

- `.mcwasm`：zip 包，包含 `manifest.json`、`manifest.json.sig`（标准 Base64 Ed25519 签名）、`plugin.wasm`、可选 `README.md`、设置 schema 文件与 `web/**`。拒绝绝对路径、`..`、符号链接、未知文件与超限文件。
- `.wasm`：裸 WASM 必须同时提供 `manifest` 与 `signature` 字段（或 `X-MovieClaw-Manifest` / `X-MovieClaw-Signature` 头），不接受未签名上传。
- 清单 `sha256` 必须等于 `plugin.wasm` 的 SHA-256；签名使用 `UPDATE_MANIFEST_PUBKEY`（标准 Base64 Ed25519 公钥）校验。
- 目录索引 `plugins[].sha256` 使用同一 Ed25519 算法校验（`VerifyCatalogIndex`，复用 `updatesign` 语义）。

### 错误码

统一错误响应沿用全局 `{detail, code, message_key, message_params}`；i18n 命名空间 `wasmPlugins.*`。

| `message_key` | 触发条件 |
|---|---|
| `wasmPlugins.errors.notFound` | 插件/版本/死信不存在 |
| `wasmPlugins.errors.invalidPackage` | zip/字段/格式无效 |
| `wasmPlugins.errors.unsupportedFormat` | 上传文件不是 `.mcwasm` zip 或 `.wasm` 模块 |
| `wasmPlugins.errors.invalidManifest` | 清单校验失败 |
| `wasmPlugins.errors.apiVersion` | `api_version` 不为 1 |
| `wasmPlugins.errors.signatureRequired` | 缺少签名 |
| `wasmPlugins.errors.signatureInvalid` | 清单或目录签名校验失败 |
| `wasmPlugins.errors.hashMismatch` | WASM 内容与清单 sha256 不一致 |
| `wasmPlugins.errors.packageTooLarge` | 包或解压文件超限 |
| `wasmPlugins.errors.pathTraversal` | 包内路径或网页路径越界 |
| `wasmPlugins.errors.permissionUnknown` | 批准了清单未声明的权限 |
| `wasmPlugins.errors.abiMismatch` | 缺少必需 ABI 导出 |
| `wasmPlugins.errors.initFailed` | `mc_init` 返回非 0 或启动失败 |
| `wasmPlugins.errors.handleFailed` | `mc_handle` 返回非 0 或陷入 trap |
| `wasmPlugins.errors.timeout` | 调用超过超时时间 |
| `wasmPlugins.errors.fuelExhausted` | 函数调用次数超出 fuel 预算 |
| `wasmPlugins.errors.memoryLimit` | 超出内存页上限 |
| `wasmPlugins.errors.busy` | 实例池全部占用 |
| `wasmPlugins.errors.notActive` | 插件未启用或未运行 |
| `wasmPlugins.errors.notApproved` | 版本尚未批准 |
| `wasmPlugins.errors.noPending` | 没有待批准版本 |
| `wasmPlugins.errors.noRollback` | 没有可回滚的历史版本 |
| `wasmPlugins.errors.versionExists` | 同版本重复上传 |
| `wasmPlugins.errors.invalidSettings` | 设置字段未知、类型错误或缺少 `values` |
| `wasmPlugins.errors.alreadyResolved` | 死信已重放/处理 |
| `wasmPlugins.errors.webDenied` | 未声明/未批准 `webui` 或页面未声明；内置插件不提供网页托管 |
| `wasmPlugins.errors.builtinManaged` | 对内置插件尝试上传同名包、批准、回滚或卸载 |

## 2. 权限模型（默认拒绝）

清单 `permissions` 声明的能力在批准前一律拒绝；批准时仅对显式声明的权限子集授权。宿主调用返回负错误码并写入审计/日志。

| 权限 | 声明字段 | 宿主约束 |
|---|---|---|
| `http` | `domains[]`, `methods[]` | 仅允许声明的精确域名（大小写不敏感）与 HTTP 方法；出站前解析 DNS 并拒绝私网/回环/链路本地/保留地址；不跟随重定向；请求体/响应体大小与超时受限 |
| `kv` | `namespaces[]` | 仅允许声明命名空间；所有键按 `plugin_id` 物理隔离，跨插件不可见 |
| `settings` | `fields[]`（key/label/type/required/secret/default/options/minimum/maximum/integer/item_type） | 仅可读写 schema 字段并按类型/范围/整数/列表元素校验；`secret` 落库为 `enc::` 密文，API 与日志不回显明文；内置插件共用同一 schema 与重置默认能力 |
| `schedule` | `cron[]` | 仅注册声明的 cron 表达式；任务写入 `scheduled_task`，执行记录写入 `task_run` |
| `push` | `events[]` | 订阅声明的领域事件；消费游标写入 `event_consumer`，失败 3 次进入 `wasm_plugin_dead_letter` |
| `downloader` | `drivers[]` | 仅登记声明的下载器驱动（记录审计，不越权调用未授权驱动） |
| `webui` | `pages[]` | 仅托管包内 `web/` 文件与渲染声明页面；响应同源 iframe 安全头 |

## 3. WASM ABI v1

模块通过 WASI preview1 加载（`_start` 不作为入口），由 wazero 实例化。必需导出：

- `memory`
- `mc_alloc(size i32) i32`、`mc_free(ptr i32, len i32)`
- `mc_init(configPtr i32, configLen i32) i32`（0 成功，非 0 失败）
- `mc_handle(reqPtr i32, reqLen i32) i32`（0 成功，非 0 失败）
- `mc_shutdown()`
- 结果读取：`mc_result_ptr() i32`、`mc_result_len() i32`
- 错误读取：`mc_last_error() i32`（返回指向 NUL 结尾 UTF-8 错误文本的指针）

可选导出：`mc_http_call`（预留，当前宿主不调用）、`mc_render_page(pagePtr i32, pageLen i32) i32`（与 `mc_handle` 相同的结果/错误约定）。

宿主导入模块 `mc`，函数统一签名 `(reqPtr, reqLen, outPtr, outLen i32) i32`，JSON 请求/响应写入插件内存，返回写入字节数或负错误码（`-1` 权限/策略拒绝（含 SSRF）、`-2` 参数错误、`-3` 不存在、`-4` 响应/缓冲区过大、`-5` 内部错误）：

- `http.request`、`kv.get`、`kv.set`、`kv.delete`、`kv.list`
- `settings.get`、`settings.set`、`secret.get`
- `schedule.set`、`events.subscribe`、`downloader.register`、`log`

资源限制：`MOVIECLAW_WASM_MEMORY_MB`（默认 64）、`MOVIECLAW_WASM_TIMEOUT_MS`（默认 5000）、`MOVIECLAW_WASM_EVENT_TIMEOUT_MS`（默认 30000）、`MOVIECLAW_WASM_FUEL`（默认 200000 次函数进入预算）、`MOVIECLAW_WASM_MAX_INSTANCES`（默认 4）。超时/超预算/trap 后实例被回收，后续调用重建实例。

## 4. 生命周期

`upload -> pending -> approve(active/disabled) -> enable/disable -> upgrade(pending 并行运行旧版) -> rollback -> uninstall`。

- 上传仅校验签名/哈希/清单并写入版本与权限记录，不执行代码。
- 批准时编译并初始化插件；初始化失败则版本标记 `failed`，首次安装进入 `failed`，已有旧版本时保持旧版本运行并记录 `last_error`。
- 升级版本上传为 `pending`，旧版本继续运行；批准后切换到新版本，旧版本标记 `rolled_back`。
- 回滚选择当前版本之前最近一个已批准且非 pending 的版本；失败时保持当前版本不变。
- 卸载停止实例、清理文件、调度与事件消费者；默认保留 `wasm_plugin_setting` / `wasm_plugin_kv` / `wasm_plugin_log` / `wasm_plugin_audit` / `wasm_plugin_dead_letter` 行，`purge_data=true` 时一并删除。
- 重启恢复：`Restore` 重新加载 `enabled` 且处于 `active` 的插件；初始化失败则置 `failed` 并禁用调度。
- 内置插件：不经过 WASM 生命周期，不能上传/批准/回滚/卸载，只可启用/停用、读写/重置设置；状态保存在 `wasm_plugin_builtin`，设置/审计/日志复用 `wasm_plugin_setting`/`wasm_plugin_audit`/`wasm_plugin_log`。

## 5. 持久化扩展

冻结 `server/contracts/schema-baseline.sql`（Alembic head `c4e8a1d7f293`）保持逐字节不变。M5 扩展位于 `server/contracts/m5_wasm_plugins.sql`，由 `internal/db` 在基线校验后幂等应用（`ApplyExtensions`）：

`wasm_plugin`、`wasm_plugin_version`、`wasm_plugin_permission`、`wasm_plugin_setting`、`wasm_plugin_kv`、`wasm_plugin_log`、`wasm_plugin_audit`、`wasm_plugin_dead_letter`、`wasm_plugin_builtin` 及 5 个索引。

复用既有领域表：`scheduled_task` / `task_run`（第三方插件 cron 任务键前缀 `wasm:{plugin_id}:`，内置 STRM 预取使用 `strm-prefetch:backfill`，并兼容收尾旧 `strm-prefetch:item`）、`domain_event` / `event_consumer`（第三方消费者 ID `wasm:{plugin_id}`，内置 STRM 预取使用 `builtin:strm-prefetch`）。不复用旧 `plugin_callback` / `plugin_data`。

## 6. 内置插件（M5.4）

内置插件编入主二进制，不走 WASM ABI，但共用 `/api/v1/wasm-plugins` 的权限声明、设置 schema、启停、日志/审计模型：

| ID | 默认 | 权限最小集 | 行为 |
|---|---|---|---|
| `qbittorrent-downloader` | 启用 | `http`、`downloader(qbittorrent)` | 复用 M3 qBittorrent 客户端；停用后 `GET /api/v1/downloaders/types` 过滤该类型，新建/改类型返回 `errors.downloaders.typeMissing`，已有配置仍可读取/编辑/测试 |
| `transmission-downloader` | 启用 | `http`、`downloader(transmission)` | 同上，复用 M3 Transmission 客户端 |
| `strm-prefetch` | 启用 | `http`、`settings`、`schedule`、`push` | 设置：`on_demand_only`（默认 false）、`interval_seconds`（0.5–120，默认 3）、`next_episodes`（1–5 整数，默认 1）、`on_view_limit`（1–10 整数，默认 1）、`skip_containers`（默认 `ts,m2ts,iso`）。调度 `strm-prefetch:backfill`（每轮最长 600s），事件 `library.files.added`/`playback.started`/`library.item.favorited`/`library.item.viewed` 触发插队（播放下一集→收藏→详情，最多 20 个，收藏最多 30 个）；按需模式只处理观看信号，不做整库补探。 |

Discord / Telegram / 飞书 / 微信通知通道依赖通道绑定与 Agent 会话，属于暂缓线路；当前不注册、不出现在内置插件列表，也不返回占位成功。
