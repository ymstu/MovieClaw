# MovieClaw WASM 插件协议（M5 已实现）

状态：M5.3/M5.4 已落地当前主线；实际 API、错误码与持久化细节以 `wasm-plugin-contract.md` 为准，本文件保留协议设计与边界说明。
目标：用语言无关、可沙箱化的 WASM 插件替代旧 `.mcplugin` / Python 进程内插件；内置插件按 Go 化编入主二进制。

## 1. 原则

1. **旧 `.mcplugin` / Python 插件不兼容**：不加载 Python 源码、不解析 `plugins.yaml`、不安装 Python 依赖、不提供旧插件包/市场/安全模式路由（旧路由永久 404，见 `contract-delta.md`）。
2. **纯 Go 宿主**：运行时使用 `wazero`（纯 Go，无 cgo，符合 `CGO_ENABLED=0`），不依赖 Python/Node/系统动态库。
3. **默认拒绝**：插件只能调用宿主显式授予的 capability；无文件系统/网络/环境变量/时钟外泄，除非权限声明被用户批准。
4. **内置插件 Go 化**：内置 7 个插件中，qBittorrent、Transmission、STRM 预取已用 Go 编写并编入主二进制；Discord、Telegram、飞书、微信通知通道依赖通道绑定/Agent 会话，随暂缓线路延后。内置插件不是 WASM 包，不能卸载，只保留启用/设置。
5. **可签名、可回滚**：第三方包必须带签名清单与 sha256；安装/升级先进入待批准，失败自动回滚。
6. **无隐藏开关**：不使用环境变量绕过签名/权限（旧 `PLUGIN_CATALOG_ALLOW_UNSIGNED` 已移除）；开发调试通过显式测试配置与测试包完成。

## 2. 包格式

- 扩展名：`.mcwasm`（zip 包：`manifest.json`、`manifest.json.sig`、`plugin.wasm`、设置 schema 文件、`web/` 可选、`README.md` 可选）或裸 `.wasm` 模块（上传时需同时提供 `manifest` 与 `signature` 字段/头）。
- `manifest.json` 示例：

```json
{
  "schema": 1,
  "id": "com.example.telegram-bridge",
  "name": "Telegram Bridge",
  "version": "1.2.0",
  "api_version": 1,
  "entrypoint": "plugin.wasm",
  "sha256": "<hex of plugin.wasm>",
  "permissions": {
    "http": {"domains": ["api.telegram.org"], "methods": ["GET", "POST"]},
    "kv": {"namespaces": ["state", "cache"]},
    "settings": {"schema": "settings.json"},
    "schedule": {"cron": ["0 */6 * * *"]},
    "push": {"events": ["media.arrived", "playback.finished"]},
    "downloader": {"drivers": ["qbittorrent", "transmission"]},
    "webui": {"pages": ["settings"]}
  },
  "signature": "manifest.json.sig",
  "publisher": "Example Org"
}
```

- 签名：对 `manifest.json` 规范字节使用 Ed25519（与 `internal/updatesign` 相同算法/编码：标准 base64 32 字节公钥 + 64 字节签名）；目录索引（catalog）也用 Ed25519 签名，包与图标/截图按索引内 sha256 校验。签名文件可带末尾换行（兼容 Python 更新签名行为）。
- `api_version` 不匹配宿主支持的版本范围时拒绝加载；不允许插件自带共享库或 native 代码。

## 3. WASM ABI（草案，api_version = 1）

- 编译目标：`wasm32-wasi`（WASI preview1），线性内存由 `wazero` 隔离；宿主限制最大内存（默认 64 MiB，可配到 256 MiB）、执行 fuel/超时、实例数。
- 必需导出：
  - `mc_alloc(size: i32) -> i32`、`mc_free(ptr: i32, size: i32)`：宿主写入请求 JSON。
  - `mc_init(config_json_ptr, config_json_len) -> i32`：初始化/校验设置；返回 0 成功，非 0 表示错误（NUL 结尾错误文本通过 `mc_last_error` 读取）。
  - `mc_handle(event_ptr, event_len) -> i32`：处理宿主事件或 RPC 请求；返回 0 成功，非 0 失败；结果 JSON 通过 `mc_result_ptr` / `mc_result_len` 读取。
  - `mc_result_ptr() -> i32`、`mc_result_len() -> i32`、`mc_last_error() -> i32`。
  - `mc_shutdown()`：释放资源。
- 可选导出：
  - `mc_http_call(req_ptr, req_len) -> i32`：预留，当前宿主不调用；插件出站 HTTP 通过宿主导入 `mc.http.request`。
  - `mc_render_page(page_id_ptr, page_len) -> i32`：生成插件设置页/自定义页 HTML 片段（仅允许声明页面），结果/错误约定与 `mc_handle` 相同。
- 数据格式：UTF-8 JSON；宿主不向插件暴露 SQLite 连接、文件路径、进程环境或原始密钥；大文件/流式数据通过宿主句柄（`blob_id`）传递，不整块复制进内存。

宿主导入模块名 `mc`，函数名不带前缀，统一签名 `(reqPtr, reqLen, outPtr, outLen i32) i32`（capability 门控，未授予则调用失败）：

| 导入 | 权限 | 语义 |
|------|------|------|
| `mc.http.request`（导入名 `http.request`） | `http` | 代理出站 HTTP，按域名/方法/超时/响应大小限制，记录审计日志 |
| `mc.kv.get/set/delete/list`（导入名 `kv.*`） | `kv` | 插件作用域 KV（`plugin_id` + namespace 隔离），值大小/配额限制 |
| `mc.settings.get/set`（导入名 `settings.*`） | `settings` | 读写已声明 schema 的设置项；敏感值落库用 `enc::` 加密 |
| `mc.schedule.set`（导入名 `schedule.set`） | `schedule` | 注册/更新定时触发器（cron），由宿主调度器持久化 |
| `mc.events.subscribe`（导入名 `events.subscribe`） | `push` | 订阅声明过的领域事件，走 outbox/死信语义 |
| `mc.downloader.register`（导入名 `downloader.register`） | `downloader` | 注册下载器驱动（仅声明类型） |
| `mc.log`（导入名 `log`） | 默认 | 结构化日志（自动脱敏） |
| `mc.secret.get`（导入名 `secret.get`） | `settings` 中敏感项 | 仅返回已授权密钥明文给插件实例，不落日志 |

## 4. 权限模型

- 权限在 `manifest.json` 声明，安装时展示给管理员批准；未批准前不执行 `mc_init`。
- 权限变更（升级新增权限）必须重新批准；降级/回滚不扩大权限。
- 运行时按实例授予 capability；每个插件实例有独立 KV 命名空间、独立设置、独立日志上下文、独立审计记录。
- 敏感设置（token、cookie）使用现有 `enc::` Fernet 加密存储；API 返回掩码 `********` 与 `has_value`，不返回明文。
- 出站 HTTP 默认禁止内网/回环/元数据地址（SSRF 防护），域名 allowlist 精确匹配；不跟随重定向。
- 资源限制：单次调用超时（默认 5s，事件处理可配 30s）、fuel 上限、内存上限、并发实例数上限、日志速率限制；超限终止实例并记录事件，不拖垮主进程。
- 无插件安全模式：WASM 沙箱故障隔离，不再需要旧 `SAFE_MODE` / `MOVIECLAW_PLUGIN_UID` 机制。

## 5. 生命周期与数据

- 安装：上传/市场下载 `.mcwasm` → 校验签名与 sha256 → 写入待批准记录（不加载）。
- 批准：管理员确认权限 → 写入 M5 扩展表（`contracts/m5_wasm_plugins.sql` 幂等应用，不复用旧 `plugin_data` 格式）→ 原子激活；失败自动回滚到上一版本。
- 启用/停用：停用取消其定时任务/事件订阅并释放实例；重启后保持状态。
- 设置更新：校验 schema → 加密敏感值 → 重建实例；初始化失败恢复原设置并报错。
- 卸载：默认保留 KV/设置（供重装恢复）；`purge_data=true` 时删除。内置插件不可卸载，只可停用/恢复默认设置。
- 事件/任务：订阅走宿主事件体系（`domain_event`/`event_consumer`，插件失败进入 `wasm_plugin_dead_letter` 并可在诊断接口重放）；定时任务写入 `scheduled_task`/`task_run` 体系。
- 插件网页：仅对已批准 `webui` 权限的插件开放，同源 iframe 托管，响应头 `X-Frame-Options: SAMEORIGIN` / CSP `frame-ancestors 'self'`；静态文件路径严格限制在包内，ETag 缓存校验。

## 6. 新管理面（M5 已实现）

新命名空间 `/api/v1/wasm-plugins`（与旧 `/api/v1/app/plugins` 完全分离，旧路径永久 404；所有管理面端点含网页托管均要求管理员会话，成员返回 403）：

| 能力 | 已实现端点 | 说明 |
|------|----------|------|
| 列表/详情 | `GET /api/v1/wasm-plugins`、`GET /api/v1/wasm-plugins/{id}` | 状态、版本、权限、最近错误、KV 用量 |
| 启用/停用 | `PUT /api/v1/wasm-plugins/{id}/enabled` | 内置与第三方通用 |
| 设置 | `GET/PUT /api/v1/wasm-plugins/{id}/settings`、`POST .../settings/reset`（别名 `DELETE .../settings`） | 按 schema 渲染/校验；敏感值打码；内置与第三方均可恢复默认 |
| 安装/批准/卸载 | `POST /api/v1/wasm-plugins/packages`（上传）、`POST .../approve`、`DELETE .../{id}` | `.mcwasm` 或带 manifest/signature 的 `.wasm`，签名校验；不再有 Python 依赖重试；内置 ID 返回 409 `builtinManaged` |
| 回滚 | `POST /api/v1/wasm-plugins/{id}/rollback` | 回上一已批准版本 |
| 诊断/日志 | `GET /api/v1/wasm-plugins/{id}/logs`、`GET .../dead-letters`、`POST .../dead-letters/{letter_id}/replay` | 脱敏日志与死信查看/重放 |
| 网页 | `GET /api/v1/wasm-plugins/{id}/web`、`GET .../web/{path}` | 同源页面托管 |

永久移除的旧能力：`.mcplugin` 上传、Python 依赖安装/重试、本地 `plugins.yaml` 插件、旧安全模式入口、旧插件市场 catalog 格式、旧 `plugin_callback`/`plugin_data` 读写接口、旧插件 web 路径 `/api/v1/plugins/{entry_id}/web`。

## 7. 内置 7 插件（M5 Go 化，当前主线 3 个已实现）

| 插件 | 类型 | 权限最小集 | 说明 |
|------|------|-----------|------|
| Discord | 通知/通道 | `http`（discord.com）、`push` | Webhook/ Bot 通知，配置存加密设置 |
| Telegram | 通知/通道 | `http`（api.telegram.org）、`push` | Bot token 加密存储 |
| 飞书 | 通知/通道 | `http`（open.feishu.cn）、`push` | Webhook/应用消息 |
| 微信 | 通知/通道 | `http`（企业微信/公众号域名）、`push` | 模板消息/Webhook |
| qBittorrent | 下载器驱动 | `http`（用户配置地址）、`downloader` | WebUI API 适配 |
| Transmission | 下载器驱动 | `http`（用户配置地址）、`downloader` | RPC API 适配 |
| STRM 预取 | 媒体辅助 | `http`（用户配置网盘地址）、`settings`、`schedule`、`push` | 预取/探测，不涉及插件市场 |

内置插件直接调用 Go 内部服务接口，不走 WASM ABI，但沿用同一权限声明/设置 schema/审计模型；第三方 WASM 插件通过上表 capability 获得等价能力。旧 Python 版内置插件（含插件市场/回调/死信管理）不迁移、不兼容。

实现状态（M5.4）：qBittorrent（`qbittorrent-downloader`）、Transmission（`transmission-downloader`）与 STRM 预取（`strm-prefetch`）已 Go 化并经 `/api/v1/wasm-plugins` 统一管理，默认启用、不可卸载，只可停用/恢复默认设置；Discord/Telegram/飞书/微信通知通道依赖通道绑定/Agent 会话，随暂缓线路延后，当前不注册、不伪造。

## 8. 安全与测试要求（M5 验收）

- 包签名/哈希校验失败、权限未批准、ABI 版本不匹配、内存/超时/fuel 超限、SSRF 目标、路径穿越、KV 越权、敏感值泄漏均需负向测试。
- 使用 `wazero` 的编译缓存与实例池控制多插件内存；4C8G 性能验证留待 M6；禁止 cgo。
- 与 Python 旧插件路由对照：旧路径永久 404；新路径已在 M5 启用，并由 `m5_wasm_plugins_test.go`、`m5_acceptance_test.go` 与 `pluginhost` 单测守护。
- 插件目录签名公钥沿用更新签名公钥体系（`UPDATE_MANIFEST_PUBKEY`），支持轮换；目录索引与包哈希强制校验。
