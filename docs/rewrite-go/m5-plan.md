# MovieClaw Go M5 开发任务清单

基线：M4.8 收尾后的 main（`f608c3b3b`）。目标：补齐 Agent/LLM/MCP、通道与 IM 推送配置、Webhook、WASM 插件宿主与内置 7 插件 Go 化，并完成 M3 遗留的推送调度收尾。

## 约束

- 不重新引入 NER / ASR / VAD / PP-OCR / Python 插件运行时；不加载 `.mcplugin`、`plugins.yaml`、Python 依赖。
- 旧插件路由（`/api/v1/app/plugins*`、`/api/v1/plugins/*`、`/api/v1/ui/apps*` 等）保持永久 404，不恢复旧市场/回调/安全模式语义。
- 第三方插件只走新 WASM 协议（`docs/rewrite-go/plugin-protocol.md`，`wazero`，`CGO_ENABLED=0`），内置 7 插件用 Go 编入主二进制。
- 每条冻结 spec 路由先对照 `contracts/openapi.json` 与 Python 参考实现，再注册并补测试；新 `/api/v1/wasm-plugins` 命名空间先定契约再实现。
- 新路由按域放在 `m5_*.go`，保持 `cmd/movieclaw` 单入口与 `internal/` 无循环依赖；不修改既有 Python/Web/客户端/CLI 源码。
- 小步闭环：每批完成路由挂载 + 真实 SQLite seed 单测/端到端验证 + 更新本清单备注，再进入下一批。

## 冻结 OpenAPI 中待实现的 M5 操作（66 条）

- `llm`（21）：`llm.catalog.providers`、`llm.presets`、`llm.models`、`llm.models.discover`、`llm.defaults.show|update`、`llm.providers.list|create|show|update|delete|verify`、`llm.providers.models|refresh|visibility`、`llm.chatgpt.authorize|complete`、`llm.web-search.show|update|test|clear`。
- `session` / Agent（14）：`session.list|start|delete|get-transcript|rename|follow|stop|retry|fork|compact-context`、`session.attachments.upload|download`、`session.handoff.prompt`、`skills.list`。
- `mcp`（8）：`mcp.status`、`mcp.toggle`、`mcp.endpoints.create|preview|update|delete|check|rotate-token`。
- `channels`（18）：`channels.list`、`channels.bindings.start|status|input`、`channels.accounts.unbind`、`channels.im.accounts.list|unbind`、`channels.im.bindings.start|status`、`channels.im.feishu.bind`、`channels.im.push.config.get|update`、`channels.im.push.test`、`channels.weixin.accounts.list|unbind`、`channels.weixin.bindings.start|status|verify`。
- `webhook`（5）：`webhook.show|set`、`webhook.deliveries`、`webhook.rotate-secret`、`webhook.test`。
- 另有新命名空间 `/api/v1/wasm-plugins/...`（v0.54 冻结 spec 之外，M5 新增契约）及内置 7 插件管理能力。

## 任务拆解

### M5.1 LLM 与模型配置（先做）
- [ ] LLM provider CRUD/详情/校验（`llm.providers.*`），API key 等敏感字段用 `App.Box` 加密落库，视图只回打码/已设置
- [ ] 模型发现、列表、刷新、可见性（`llm.models.*`、`llm.providers.models.*`）
- [ ] 默认模型与预设、provider 目录（`llm.defaults.*`、`llm.presets`、`llm.catalog.providers`）
- [ ] OpenAI Chat/Responses 兼容调用与 ChatGPT 授权/完成（`llm.chatgpt.authorize|complete`）
- [ ] Web 搜索配置、测试、清空（`llm.web-search.*`）
- [ ] 可测试接缝：provider base URL 可覆盖；fake upstream 覆盖模型列表/补全/搜索

### M5.2 Agent 会话与技能
- [ ] 会话列表/启动/详情/重命名/删除/停止/重试/fork/compact-context
- [ ] 会话事件 SSE `session.follow`（`Last-Event-ID`、心跳、1 小时上限，复用 M2/M3 SSE 模式）
- [ ] 附件上传/下载（大小/类型限制，临时文件原子落盘）
- [ ] `session.handoff.prompt` 与 `skills.list`
- [ ] 会话消息/工具调用与 LLM provider、任务/事件台账衔接；权限按归属成员隔离

### M5.3 MCP
- [ ] `mcp.status` / `mcp.toggle`（设置持久化，默认关闭）
- [ ] MCP 端点 CRUD、预览、检查、token 轮换（token 加密存储，视图脱敏）
- [ ] 与 Agent 会话/MCP 客户端调用衔接，提供 fake MCP 上游测试

### M5.4 通道与 IM
- [ ] `channels.list` 与通用绑定 `bindings.start|status|input`、账号解绑
- [ ] IM 账号列表/解绑与绑定流程（飞书、微信验证码）
- [ ] IM 推送配置 GET/PUT 与推送测试（M3 明确留到 M5 的 `channels.im.push.*`）
- [ ] 通道能力以内置 Go 实现为主，不依赖 Python 插件运行时；绑定状态/临时 challenge 按契约落库或内存并注明差异

### M5.5 Webhook
- [ ] `webhook.show|set` 配置读取/保存，endpoint secret 仅创建/轮换时返回明文，落库加密
- [ ] `webhook.deliveries` 最近投递记录（保留上限与进程内/落库语义对齐 Python）
- [ ] `webhook.rotate-secret`、`webhook.test` 同步发送并返回状态码/耗时/错误
- [ ] 出站请求 SSRF 防护与超时/响应体上限

### M5.6 WASM 插件宿主与 `pluginhost`
- [ ] 引入 `wazero`（纯 Go），实现 WASI preview1 模块加载、内存/fuel/超时/并发限制、实例池
- [ ] 实现 ABI v1：`mc_alloc/mc_free/mc_init/mc_handle/mc_shutdown` 及可选 `mc_http_call/mc_render_page`；结果/错误约定与 `plugin-protocol.md` 对齐
- [ ] 包格式 `.wasm` / `.mcwasm`：manifest 解析、Ed25519 签名与 sha256 校验、目录索引签名（复用 `updatesign` 算法）
- [ ] 权限模型：http/kv/settings/schedule/push/downloader/webui 默认拒绝；域名白名单、SSRF 防护、KV 命名空间隔离、敏感设置 `enc::`
- [ ] 生命周期：上传→待批准→批准激活→启用/停用→升级→回滚→卸载（默认保留数据，支持 purge）
- [ ] 宿主能力：出站 HTTP 代理、KV、settings schema、cron 调度（`scheduled_task`/`task_run`）、事件订阅（`domain_event`/`event_consumer`/`event_dead_letter`）、日志/审计
- [ ] 新 Alembic 迁移（不复用 `plugin_callback`/`plugin_data`）：插件、版本、权限批准、设置、KV、审计/死信等表；更新 `contracts` 守护与迁移说明
- [ ] 新管理面 `/api/v1/wasm-plugins/...`：列表/详情、启停、设置 GET/PUT、包上传/批准/卸载/回滚、日志/死信、同源网页托管（`X-Frame-Options: SAMEORIGIN` / CSP `frame-ancestors 'self'`）
- [ ] 负向测试：签名/哈希失败、权限未批准、ABI 版本不匹配、内存/超时/fuel 超限、SSRF、路径穿越、KV 越权、敏感值泄漏、旧插件路由 404

### M5.7 内置 7 插件 Go 化
- [ ] Discord / Telegram / 飞书 / 微信：通知与通道，Webhook/Bot token 加密配置
- [ ] qBittorrent / Transmission：复用 M3 下载器客户端，仅保留启用/设置
- [ ] STRM 预取：定时/媒体辅助，接入调度与事件
- [ ] 内置插件不可卸载、只可停用/恢复默认设置；沿用统一权限声明/设置 schema/审计模型，不走 WASM ABI

### M5.8 推送收尾与验收
- [ ] 补齐 M3 遗留：APNs 中继常驻 dispatcher/重试调度、推送通道配置收尾
- [ ] 冻结契约测试：66 条 M5 路由全部挂载、旧插件/移除路由保持 404、`/api/v1/wasm-plugins` 新契约守护
- [ ] 端到端验收：fake upstream 覆盖 LLM/MCP/Webhook/IM/推送；插件宿主真实 wasm 测试包加载与隔离测试
- [ ] 更新 `docs/rewrite-go/architecture.md` M5 状态与已知差异、`m5-plan.md` 备注；4C8G 性能验证仍留 M6

## 验收标准

- `make -C server fmt-check vet lint test` 全绿；新增 `m5_*_test.go` 以真实 SQLite seed + 假上游/临时 wasm 包覆盖主流程与负向路径。
- 冻结 OpenAPI 中 M5 操作全部挂载；M4 冻结 allowlist 同步收缩；旧插件路由继续返回 plain 404。
- WASM 插件默认拒绝权限、失败自动回滚、资源超限可回收；内置 7 插件不依赖 Python 运行时。
- 所有敏感配置（LLM key、IM token、Webhook secret、插件敏感设置）落库为 `enc::`，API 不回显明文。
