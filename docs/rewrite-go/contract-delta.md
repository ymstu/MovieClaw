# MovieClaw Go 重写契约差异（M0 冻结基线）

基线：`ymstu/MovieClaw` `main` @ `eef01afc8`（v0.54.0）
冻结产物：

- `server/contracts/openapi.json`：v0.54.0 规范导出，467 paths / 547 operations，spec hash `dc322d18334ee750`（SHA-256 前 16 位，基于去掉末尾换行后的规范字节）。
- `server/contracts/schema-baseline.sql`：Alembic head `c4e8a1d7f293`，82 张域表、8 个触发器、222 个显式索引（含 87 个显式表对象与 `library_search_fts` FTS5 虚表）。
- `server/contracts/removed.go`：Go 侧冻结的移除路由 / 环境变量 / 旧插件表清单，是契约守护测试的唯一事实源。

本文件列出与移除功能相关的 **API 路由、表/字段、配置项、数据目录与连带退化**，并逐条给出 8 个歧义项（AMB-001 ~ AMB-008）的结论和守护方式。

---

## 1. 明确移除的功能

M0 起 Go 服务端不实现、不注册、不读取以下六类功能：

1. **NER 种子名解析模型**（`movieclaw_enrich` / onnxruntime / tokenizers）。
2. **本地 ASR 语音识别生成字幕**（sherpa-onnx / SenseVoice / VAD）。
3. **PP-OCR 画面文字识别**（PP-OCRv4，片头片尾演职员表 / 广告角标 / 下集预告识别）。
4. **旧 `.mcplugin` / Python 插件生态**（进程内 Python 插件、本地 `plugins.yaml`、旧插件包与依赖管理）。
5. **LLM / Agent / MCP 与通道绑定**（M5 永久移除 59 条冻结操作：LLM 21、Session/Agent 14、MCP 8、Channels 16，明细见 `m5-plan.md`）。
6. **MovieClaw Cloud 连接与官方推送通道**（8 条冻结操作：`cloud.status`、`cloud.disconnect`、`cloud.renew`、`cloud.settings.set`、`cloud.pairing.start|cancel`、`cloud.notices.dismiss`、`push.channels.official.set`；同时移除 `MOVIECLAW_CLOUD_URL`、官方推送端点与网络探测、云设置页/文案；保留自建 App 推送中继与 IM 推送）。

实现约束：不注册对应路由（请求走正常 404），不返回假响应，不留占位接口 / 空实现 / 抽象层 / feature flag / 隐藏开关 / TODO 注释。

---

## 2. 移除的 API 路由（共 121 条：M0 冻结 54 条 + M5 永久移除 59 条 + MovieClaw Cloud 8 条）

这些路由仍存在于冻结的 v0.54.0 OpenAPI 文档中（用于保持客户端兼容与导出可复现），但 Go 路由表**故意不注册**它们。任何方法/路径组合均返回统一 404：`{"detail":"Not Found"}`，响应仍带 `X-Movieclaw-Spec-Hash: dc322d18334ee750` 与安全响应头。下表为 M0 冻结的 54 条；M5 永久移除的 59 条 LLM/Agent/MCP/通道操作与 8 条 MovieClaw Cloud 连接/官方推送通道操作同样登记在 `server/contracts/removed.go`，明细见 `m5-plan.md` 与本文件第 1 节。

> **MovieClaw Cloud 兼容字段**：`GET /api/v1/push/channels` 仍返回 `cloud_state` 字段且恒为 `"disconnected"`，供尚未更新的原生客户端解码（Apple `PushChannelsView.cloudState` 为 required）；官方通道行不再返回，`PUT /api/v1/push/channels/official` 返回 plain 404。自建推送中继与 IM 推送不受影响。

| # | 方法 | 路径 | operationId | 所属移除功能 |
|---|------|------|-------------|--------------|
| 1 | GET | `/api/v1/app/plugins` | `app.plugins.list` | 旧插件生态 |
| 2 | GET | `/api/v1/app/plugins/callbacks` | `app.plugins.callbacks.list` | 旧插件生态 |
| 3 | DELETE | `/api/v1/app/plugins/callbacks/{key_id}` | `app.plugins.callbacks.revoke` | 旧插件生态 |
| 4 | POST | `/api/v1/app/plugins/callbacks/{key_id}/rotate` | `app.plugins.callbacks.rotate` | 旧插件生态 |
| 5 | POST | `/api/v1/app/plugins/dead-letters/{letter_id}/dismiss` | `app.plugins.dead-letters.dismiss` | 旧插件生态 |
| 6 | POST | `/api/v1/app/plugins/dead-letters/{letter_id}/replay` | `app.plugins.dead-letters.replay` | 旧插件生态 |
| 7 | GET | `/api/v1/app/plugins/market` | `app.plugins.market.list` | 旧插件生态 |
| 8 | POST | `/api/v1/app/plugins/market/refresh` | `app.plugins.market.refresh` | 旧插件生态 |
| 9 | GET | `/api/v1/app/plugins/market/{plugin_id}` | `app.plugins.market.show` | 旧插件生态 |
| 10 | GET | `/api/v1/app/plugins/market/{plugin_id}/icon` | `app.plugins.market.icon` | 旧插件生态 |
| 11 | POST | `/api/v1/app/plugins/market/{plugin_id}/install` | `app.plugins.market.install` | 旧插件生态 |
| 12 | GET | `/api/v1/app/plugins/market/{plugin_id}/screenshots/{index}` | `app.plugins.market.screenshot` | 旧插件生态 |
| 13 | GET | `/api/v1/app/plugins/packages` | `app.plugins.packages.list` | 旧插件生态 |
| 14 | POST | `/api/v1/app/plugins/packages` | `app.plugins.packages.upload` | 旧插件生态 |
| 15 | DELETE | `/api/v1/app/plugins/packages/{entry_id}` | `app.plugins.packages.uninstall` | 旧插件生态 |
| 16 | POST | `/api/v1/app/plugins/packages/{entry_id}/approve` | `app.plugins.packages.approve` | 旧插件生态 |
| 17 | POST | `/api/v1/app/plugins/packages/{entry_id}/dependencies/retry` | `app.plugins.packages.retry-dependencies` | 旧插件生态 |
| 18 | DELETE | `/api/v1/app/plugins/packages/{entry_id}/pending` | `app.plugins.packages.discard` | 旧插件生态 |
| 19 | POST | `/api/v1/app/plugins/packages/{entry_id}/rollback` | `app.plugins.packages.rollback` | 旧插件生态 |
| 20 | GET | `/api/v1/app/plugins/pages` | `app.plugins.pages.list` | 旧插件生态 |
| 21 | POST | `/api/v1/app/plugins/safe-mode/exit` | `app.plugins.safe-mode.exit` | 旧插件生态 |
| 22 | GET | `/api/v1/app/plugins/{entry_id}` | `app.plugins.show` | 旧插件生态 |
| 23 | DELETE | `/api/v1/app/plugins/{entry_id}/bundled` | `app.plugins.bundled.uninstall` | 旧插件生态 |
| 24 | POST | `/api/v1/app/plugins/{entry_id}/bundled/restore` | `app.plugins.bundled.restore` | 旧插件生态 |
| 25 | PUT | `/api/v1/app/plugins/{entry_id}/enabled` | `app.plugins.switch` | 旧插件生态 |
| 26 | GET | `/api/v1/app/plugins/{entry_id}/settings` | `app.plugins.settings.show` | 旧插件生态 |
| 27 | PUT | `/api/v1/app/plugins/{entry_id}/settings` | `app.plugins.settings.update` | 旧插件生态 |
| 28 | DELETE | `/api/v1/app/plugins/{entry_id}/web` | `app.plugins.web.revoke` | 旧插件生态 |
| 29 | PUT | `/api/v1/app/plugins/{entry_id}/web` | `app.plugins.web.update` | 旧插件生态 |
| 30 | POST | `/api/v1/app/update/model/apply` | `app.update.model-apply` | NER 模型更新 |
| 31 | POST | `/api/v1/app/update/model/check` | `app.update.model-check` | NER 模型更新 |
| 32 | GET | `/api/v1/libraries/files/{file_id}/subtitles/generation-preview` | `library.subtitles.preview-generation` | 本地 ASR / AI 字幕生成 |
| 33 | POST | `/api/v1/libraries/files/{file_id}/subtitles/generations` | `library.subtitles.generate` | 本地 ASR / AI 字幕生成 |
| 34 | GET | `/api/v1/plugins/{entry_id}/web` | `ui.apps.root` | 旧插件网页托管 |
| 35 | GET | `/api/v1/plugins/{entry_id}/web/{path}` | `ui.apps.file` | 旧插件网页托管 |
| 36 | GET | `/api/v1/ui/apps` | `ui.apps.list` | 旧插件网页入口 |
| 37 | POST | `/api/v1/ui/apps/{entry_id}/errors` | `ui.apps.errors.report` | 旧插件网页入口 |
| 38 | POST | `/api/v1/sites` | `site.add` | PT 站点配置（已改为内置 BT 站） |
| 39 | PUT | `/api/v1/sites/{site_id}` | `site.update` | PT 站点配置 |
| 40 | DELETE | `/api/v1/sites/{site_id}` | `site.delete` | PT 站点配置 |
| 41 | PATCH | `/api/v1/sites/{site_id}/protection` | `site.protection.set` | PT 站点保护 |
| 42 | POST | `/api/v1/sites/{site_id}/proxy` | `site.proxy.request` | PT 站点图片代理 |
| 43 | PATCH | `/api/v1/sites/{site_id}/ratio-boost` | `site.ratio-boost.set` | PT 刷流 |
| 44 | PATCH | `/api/v1/sites/{site_id}/ratio-boost/pause` | `site.ratio-boost.pause` | PT 刷流 |
| 45 | GET | `/api/v1/sites/sync-stats` | `site.stats` | PT Cookie 同步统计 |
| 46 | GET | `/api/v1/sites/boost-pool` | `site.boost-pool.show` | PT 刷流池 |
| 47 | POST | `/api/v1/sites/boost-pool/cleanup` | `site.boost-pool.cleanup` | PT 刷流池 |
| 48 | GET | `/api/v1/sites/boost-stats` | `site.boost-stats` | PT 刷流统计 |
| 49 | GET | `/api/v1/extension/ping` | `extension.ping` | PT Cookie 同步扩展 |
| 50 | GET | `/api/v1/extension/sites` | `extension.sites.list` | PT Cookie 同步扩展 |
| 51 | POST | `/api/v1/extension/cookies` | `extension.cookies.push` | PT Cookie 同步扩展 |
| 52 | GET | `/api/v1/extension/token` | `extension.token.show` | PT Cookie 同步扩展 |
| 53 | POST | `/api/v1/extension/token` | `extension.token.create` | PT Cookie 同步扩展 |
| 54 | DELETE | `/api/v1/extension/token` | `extension.token.revoke` | PT Cookie 同步扩展 |

> 站点目录已改为 1 个内置公开 BT 站点（`btbtla`），只保留 `GET /api/v1/sites/catalog`、`GET /api/v1/sites`、`GET /api/v1/sites/{site_id}`、`PATCH /api/v1/sites/{site_id}/status`、`POST /api/v1/sites/{site_id}/verify` 5 条路由；站点启停/验证状态存 `app_setting` 的 `sites.bt`。`site_credential` 表仅保留在冻结 schema baseline 与验收 seed 中，Go 不再读写。

冻结 OpenAPI 统计：547 operations - 121 removed = 426 个主 API operation 留给 Go 实现（M5 新增 `/api/v1/wasm-plugins` 独立命名空间）。Jellyfin 兼容 API 不在该 OpenAPI 中（见 AMB-006）。

### 2.1 移除功能相关的冻结 spec schema 字段与查询参数

> **仅在冻结 spec 保留以维持 v0.54 字节兼容；Go 不实现、不读写、不暴露 UI。** 本 PR 不修改 `server/contracts/openapi.json`（不删除字段、不删除组件、不加回路由），也不修改 `server/contracts/removed.go` 的 121 条路由；下列字段/参数/组件只在冻结的 v0.54.0 OpenAPI 中存在，供旧客户端与导出复现使用，不代表 Go 侧实现契约或 UI 入口。

**直接字段与查询参数（逐条）：**

| 类型 | 位置（冻结 v0.54 spec） | 字段 / 参数 | 所属移除功能 | 说明 |
|------|-------------------------|-------------|--------------|------|
| schema 字段 | `UpdateStatusView.model_tag`（`GET /api/v1/app/update/status`，保留路由；required） | `model_tag: string \| null` | NER 模型更新 | 当前生效 NER 模型 Release tag；Go 不实现 NER 模型更新，不计算/读取/写入该值，不暴露模型更新 UI 或入口。 |
| schema 字段 | `PendingUpdateView.model_tag`（`GET /api/v1/app/update/pending`，保留路由；required） | `model_tag: string \| null` | NER 模型更新 | 待更新快照中的 NER 模型 tag；Go 不读取/写入/返回该语义，不暴露 UI。 |
| schema 字段 | `GenStartPayload.retranscribe`（`POST /api/v1/libraries/files/{file_id}/subtitles/generations`，移除路由 → 404） | `retranscribe: boolean` | 本地 ASR 语音识别 | 选音轨参考时是否不用上次识别结果重新识别；Go 无 ASR 实现，不读写。 |
| schema 字段（请求体） | `GenStartPayload`（同上，移除路由 → 404） | `target_language`、`secondary_language`、`source_candidate_key`、`convert_pgs`、`pgs_ocr_language`、`retranscribe` | 本地 ASR / AI 字幕生成路由整体移除（PGS 字幕转换保留） | 整个请求 schema 仅随冻结 spec 保留；其中 `retranscribe` 属移除 ASR；`convert_pgs` / `pgs_ocr_language` 属保留的 PGS 字幕转换语义，但该生成路由本身不注册、不读写。 |
| 查询参数 | `GET /api/v1/libraries/files/{file_id}/subtitles/generation-preview`（移除路由 → 404） | query `retranscribe` | 本地 ASR / AI 字幕生成 | 预检页重新识别开关；Go 不注册路由、不读取该参数。 |
| 查询参数 | `GET /api/v1/app/plugins/callbacks`（移除路由 → 404） | query `plugin` | 旧插件生态 | 按插件过滤回调密钥；Go 不读取。 |
| 查询参数 | `GET /api/v1/app/plugins/market/{plugin_id}`（移除路由 → 404） | query `version` | 旧插件市场 | 指定市场版本查看 README/依赖；Go 不读取。 |
| 查询参数 | `DELETE /api/v1/app/plugins/packages/{entry_id}`、`DELETE /api/v1/app/plugins/{entry_id}/bundled`（移除路由 → 404） | query `purge_data` | 旧插件生态 | 卸载时是否连同插件数据/设置/私有目录删除；Go 不读取。 |

**仅在冻结 spec 中保留的移除功能 schema 组件（逐条列出，全部字段均不属 Go 实现，不读写、不暴露 UI）：**

- **NER 模型更新**：`ModelUpdateCheckView`（字段 `current_tag`、`latest_tag`、`update_available`、`installable`、`published_at`）、`ApiResponse_ModelUpdateCheckView_`（被移除的 `app.update.model-check` 引用）。
- **本地 ASR / AI 字幕生成**：`GenPreviewView`（`candidates`、`chosen_key`、`selected_source_key`、`event_count`、`estimated_tokens`、`already_generated`、`warnings`、`pgs_conversion`、`blocker`、`output_filename`、`pending`、`reference_notice`）、`GenPreviewBlockerView`（`code`、`title`、`message`、`suggestions`）、`GenPreviewPendingView`（`message`、`candidate_key`、`retry_after_ms`）、`SourceCandidateView`（`kind`、`key`、`language`、`format`、`provenance`、`excluded`、`reasons`、`selectable`、`requires_ocr`）、`GenStartPayload`（见上表）、`PgsConversionView`（`candidate_key`、`language`、`available`、`engine`、`platform`、`architecture`、`cached`、`message`、`suggestions`、`ocr_language`、`ocr_language_label`、`language_confirmation_required`、`language_reason`、`language_options`）、`PgsOcrLanguageOptionView`（`code`、`label`）、`ApiResponse_GenPreviewView_`。说明：`PgsConversionView` / `PgsOcrLanguageOptionView` / `requires_ocr` / `convert_pgs` / `pgs_ocr_language` 对应**保留的 PGS 字幕转换**（seconv / Tesseract），不是被移除的 PP-OCR 画面文字识别；它们仅因被移除的生成路由引用而留在冻结 spec，Go 不通过该路由暴露，PGS 转换在 M4 以保留功能单独落地。
- **旧插件列表 / 详情 / 设置 / 开关 / 安全模式**：`PluginsView`（含 `plugins`、`contracts`、`durable`、`groups`、`group_labels`、`removed`、`safe_mode`）、`PluginView`（含 `plugin`、`runtime`、`source`、`state`、`permissions`、`data_rows`、`stats`、`switchable`、`removable`、`locked_by` 等）、`PluginDetailView`、`PluginPackageDetailView`、`PluginSettingsView`、`PluginSettingsPayload`（`values`）、`PluginSwitchPayload`（`enabled`）、`PluginSwitchView`、`PluginSourceView`、`PluginStats`、`PluginEventView`、`PluginNotificationView`、`RemovedPluginView`、`SafeModeView`、`SafeModeExitView`、`ApiResponse_PluginsView_`、`ApiResponse_PluginDetailView_`、`ApiResponse_PluginSettingsView_`、`ApiResponse_PluginSwitchView_`、`ApiResponse_SafeModeExitView_`。
- **旧插件包 / 依赖 / 批准 / 卸载 / 回滚**：`PackagesView`、`InstalledPackageView`、`PackageRequestView`、`PackageResultView`、`PackageUninstallView`、`PackageApprove`（`version`、`operations`、`paths`、`dependencies`、`allow_inline`、`allow_web`、`web_members`、`web_nav`、`allow_member_notifications`、`allow_theme`）、`PackageDependenciesView`、`BundledUninstallView`、`fastapi___compat__v2__Body_app__plugins__packages__upload`（`file`）、`ApiResponse_PackagesView_`、`ApiResponse_PackageRequestView_`、`ApiResponse_PackageResultView_`、`ApiResponse_PackageUninstallView_`、`ApiResponse_BundledUninstallView_`。
- **旧插件市场 / 回调 / 死信 / 网页托管**：`MarketView`（`source`、`plugins`、`updates`）、`MarketPluginView`、`MarketPluginDetailView`、`MarketInstall`（`version`）、`MarketAuthorView`、`MarketDependencyView`、`MarketDeprecatedView`、`MarketInstalledView`、`MarketPermissionsView`、`MarketSourceView`、`MarketVersionView`、`CallbackIssuedView`、`CallbackKeyView`、`WebPageView`、`WebConsentView`、`WebConsentUpdate`（`members`、`nav`）、`AppErrorReport`（`message`、`detail`）、`ApiResponse_MarketView_`、`ApiResponse_MarketPluginDetailView_`、`ApiResponse_CallbackIssuedView_`、`ApiResponse_list_CallbackKeyView__`、`ApiResponse_WebPageView_`、`ApiResponse_list_WebPageView__`、`ApiResponse_list_AppView__`。

后续实现保留的更新/字幕路由时，不得重新引入 NER 模型更新、ASR 字幕生成或旧插件生态；若需从契约移除这些冻结字段，必须在后续里程碑重新导出 OpenAPI、更新 spec hash 与客户端生成物并评审（M0 不改冻结字节）。

保留的相关路由（不属于移除范围）：

- `DELETE /api/v1/libraries/files/{file_id}/subtitles`：删除外挂/已生成字幕文件仍然有效。
- `GET /api/v1/libraries/files/{file_id}/subtitles/preview`：字幕预览（文本/外挂）保留。
- `POST /api/v1/libraries/files/{file_id}/subtitles/timing-calibration`：字幕时间轴校准保留。
- 片头片尾相关播放/库接口保留，但只走音频路径（见第 5 节）。
- PGS 字幕转换（seconv / Tesseract）保留，与 PP-OCR 画面文字识别不是同一功能。

---

## 3. 表 / 字段处理

### 3.1 旧插件表（保留基线，Go 不使用）

| 表 | 处理 | 说明 |
|----|------|------|
| `plugin_callback` | 保留在 `schema-baseline.sql`（1 个普通索引 + 1 个唯一索引） | v0.54.0 旧插件回调密钥表；Go 代码不查询、不写入 |
| `plugin_data` | 保留在 `schema-baseline.sql`（2 个索引 + 唯一约束） | v0.54.0 旧插件 KV 表；Go 代码不查询、不写入 |

保留原因：schema baseline 必须与 Python v0.54.0 Alembic head `c4e8a1d7f293` 逐字节兼容，避免升级/回滚时结构漂移。M5 新 WASM 插件协议的持久化通过独立扩展脚本 `server/contracts/m5_wasm_plugins.sql` 实现（9 张 `wasm_plugin*` 表，含 M5.4 内置插件状态表 `wasm_plugin_builtin`，与 5 个索引，由 `internal/db.ApplyExtensions` 在基线校验后幂等应用），不改冻结 baseline 与 Alembic head，也不复用旧 `.mcplugin` 数据格式或 `plugin_callback`/`plugin_data` 表。

### 3.2 `site_torrent.attrs` 与 NER 相关列（保留基线，无 Go NER 逻辑）

`site_torrent` 表的旧列全部保留在 baseline 中：

- `attrs`（JSON）、`enrich_version`、`detail_enriched_at`
- `match_text`、`rematch_revision`、`rematch_enqueued_at`
- 以及既有索引 `ix_site_torrent_rematch_queue`、`ix_site_torrent_publish_match` 等。

AMB-005 结论：

- **保留旧列**用于升级兼容与历史数据只读保留；Go 不删除列、不改写旧值。
- Go **不实现 NER 模型推理，也不读取/写入 NER-only 的 `attrs` 键**：
  - NER 模型产出键：`titles_zh`、`titles_en`、`title_candidates`、`year`、`seasons`、`episodes`、`episodes_total`、`content_type`。
  - 模型通道增强键：`audio_languages`、`subtitle_carriers`，以及完整 BCP 47 的 `subtitle_languages`（Go 仅允许后续基础规则解析的有限词表，如 `zh-Hans`）。
  - 后续 M2 只允许基础规则键：`resolution`、`video_codec`、`hdr`、`media_source`、`remux`、`audio`、`platforms`、`release_group`、`site_labels`、`media_type`（来自站点分类基础规则）等；具体实现随 M2 落地并补测试。
- `match_text` 列保留；后续 Go 基础规则只用 `title` / `subtitle` 生成检索文本，不读取 `attrs` 中的 NER 片名。
- 不存在 Go 侧 NER 接口、占位写入逻辑或开关。

### 3.3 保留的与移除功能相邻的表/字段

| 表 / 字段 | 处理 | 原因 |
|-----------|------|------|
| `media_segment` 表、`library.detect_media_segments` | 保留 | 片头/片尾跳过仍有音频指纹路径 |
| `subtitle_auto_mute` 表 | 保留 | 播放器字幕静音偏好，与 ASR 无关 |
| `library.generate_thumbnails`、`extract_chapter_images`、`library_file.audio_streams` 等 | 保留 | 缩略图/章节/媒体探测与移除功能无关 |
| `job.job_type = 'subtitle.generate'` | 不再注册处理器、不再新建任务 | 旧库中历史 job 行保留；Go 启动后不执行该类型任务 |
| `manual_download_intent.owner`、`domain_event.initiator_type`、`agent_session.owner` 中的 `plugin:*` / `plugin` 历史值 | 列保留 | 旧数据兼容；M5 新 WASM 插件使用新协议，不复用旧 Python 插件运行时 |
| `subtitle_gen` 相关缓存/模型目录 | 不创建、不读取 | 见第 4 节 |

### 3.4 旧插件相关的非表持久化

以下文件/目录在 Python v0.54.0 中存在，Go **不创建、不读取、不迁移**：

- `data/plugins.yaml`（本地受信 Python 插件补丁）
- `data/plugins/`（本地受信 Python 插件代码，含 `data/plugins/settings/<id>.json` 插件设置文件）
- `data/plugins-boot.json`、`data/plugins-features.json`、`data/plugins-switches.json`、`data/SAFE_MODE`（旧插件启动记录/功能开关/停用开关/安全模式状态）
- `data/models/ner/`（NER 模型及更新指针）
- `data/models/ppocr/`（PP-OCR 模型）
- `data/models/asr/`、`data/models/silero-vad/`（ASR / VAD 模型）
- `data/cache/subtitle_gen/`（ASR/AI 字幕中间缓存）
- `cache_entry` 表中 `namespace = 'plugin_market'` 的旧插件市场索引缓存（表保留，Go 不读写该命名空间）
- `.mcplugin` 插件包与旧插件市场目录格式

---

## 4. 移除的配置项

### 4.1 环境变量（`contracts.RemovedEnvVars`，Go 永不读取）

| 环境变量 | Python v0.54.0 默认 / 用途 | Go 行为 |
|----------|---------------------------|---------|
| `MOVIECLAW_OCR_DIR` | `./data/models/ppocr`，PP-OCR 画面文字识别模型 | 忽略，不创建目录 |
| `MOVIECLAW_ASR_DIR` | `./data/models/asr`，本地 ASR 模型 | 忽略，不创建目录 |
| `MOVIECLAW_VAD_DIR` | silero VAD 模型目录（ASR 切段） | 忽略，不创建目录 |
| `MOVIECLAW_SUBTITLE_GEN_CACHE_DIR` | `./data/cache/subtitle_gen`，AI 字幕中间缓存 | 忽略，不创建目录 |
| `MOVIECLAW_MODELS_DIR` | `./data/models/ner`，NER 模型应用内更新目录 | 忽略，不创建目录 |
| `MOVIECLAW_NER_DIR` | NER 模型目录（entrypoint 解析） | 忽略，不创建目录 |
| `MOVIECLAW_SAFE_MODE` | 旧插件安全模式强制开关 | 忽略 |
| `MOVIECLAW_PLUGIN_UID` | 旧 Python 插件进程隔离 UID | 忽略 |
| `PLUGIN_CATALOG_URL` | 旧插件市场索引 URL | 忽略 |
| `PLUGIN_CATALOG_ALLOW_UNSIGNED` | 旧插件市场允许未签名索引 | 忽略 |

说明：`MOVIECLAW_PGS_OCR_ENGINE` **不在移除清单**，因为 PGS 字幕转换（seconv / Tesseract）保留；它属于字幕轨转换，不是 PP-OCR 画面文字识别。Go M0 尚未读取该变量，M4/M5 字幕转换实现时按保留功能接入。

### 4.2 配置字段与数据布局

Go `internal/config.Config` 不含 OCR / ASR / NER / VAD / 插件 / 安全模式字段；`EnsureDataLayout()` 只创建：

- `data/`
- `data/logs/`
- `data/uploads/`
- `data/metadata/`
- `data/cache/images/`
- `.secret_key` 所在目录
- 数据库所在目录

不创建 `data/models/`、`data/plugins/`、`data/cache/subtitle_gen/`、`data/plugins.yaml`、`SAFE_MODE` 等任何移除功能的目录或文件。

### 4.3 移除功能的设置键、配置域与存储目录登记

> 下列设置键/配置域属于 NER、ASR/VAD、PP-OCR 或旧插件生态。它们仅在冻结的 Python v0.54.0 设置文案、旧库数据或 schema baseline 中保留以维持字节/回滚兼容；**Go 不实现、不读写、不暴露 UI**，不注册对应配置域，也不在存储面板输出对应目录项。

| 类别 | 设置键 / 配置域 | Python v0.54.0 用途 | Go 行为 |
|------|-----------------|---------------------|---------|
| i18n 设置键 | `settings.updates.modelScope` | 更新错误/提示文案里的「NER 模型更新」范围键（`MODEL_SCOPE`） | Go 不读取、不输出、不暴露模型更新 UI；M0 i18n 子集未包含该键（`settings.updates.applicationScope` / `clientScope` 按保留的应用/客户端更新功能处理，不在移除清单） |
| i18n 设置键 | `settings.app.modelUpdateStarted` | 旧 NER 模型更新启动提示 | Go 不输出、不暴露模型更新 UI |
| i18n 存储目录键 | `settings.storage.directories.models`（实际消息键 `settings.storage.directories.modelsTitle` / `modelsSummary` / `modelsDescription`） | 存储面板「模型文件」条目：NER、语音检测（VAD/ASR）、PP-OCR 模型目录 `data/models` | Go 不读取、不输出该目录项，不创建/不清理 `data/models` |
| i18n 存储目录键 | `settings.storage.directories.cacheSubtitleGen`（`cacheSubtitleGenTitle` / `cacheSubtitleGenSummary` / `cacheSubtitleGenDescription`） | 存储面板「AI 字幕中间品」：AI 字幕生成（含 ASR/PGS OCR/翻译断点）缓存 `data/cache/subtitle_gen` | Go 不读取、不输出该目录项，不创建/不清理 `data/cache/subtitle_gen` |
| i18n 存储目录键 | `settings.storage.directories.pluginsPatch`（`pluginsPatchTitle` / `pluginsPatchSummary` / `pluginsPatchDescription`） | 存储面板「插件补丁」：`plugins.yaml` | Go 不读取、不输出该目录项，不创建/不读写 `data/plugins.yaml` |
| i18n 存储目录键 | `settings.storage.directories.pluginsLocal`（`pluginsLocalTitle` / `pluginsLocalSummary` / `pluginsLocalDescription`） | 存储面板「本地插件」：`data/plugins`（本地 Python 插件、包安装记录、私有目录、插件设置） | Go 不读取、不输出该目录项，不创建/不读取 `data/plugins` |
| i18n 存储目录键 | `settings.storage.directories.pluginsBoot`（`pluginsBootTitle` / `pluginsBootSummary` / `pluginsBootDescription`） | 存储面板「插件启动记录」：`plugins-boot.json`（安全模式判断） | Go 不读取、不输出该目录项，不创建/不读取 `data/plugins-boot.json` |
| i18n 存储目录键 | `settings.storage.directories.pluginsFeatures`（`pluginsFeaturesTitle` / `pluginsFeaturesSummary` / `pluginsFeaturesDescription`） | 存储面板「功能开关」：`plugins-features.json`（旧插件页停用功能） | Go 不读取、不输出该目录项，不创建/不读取 `data/plugins-features.json` |
| i18n 存储目录键 | `settings.storage.directories.pluginsSafeMode`（`pluginsSafeModeTitle` / `pluginsSafeModeSummary` / `pluginsSafeModeDescription`） | 存储面板「安全模式开关」：`SAFE_MODE` 文件 | Go 不读取、不输出该目录项，不创建/不读取 `data/SAFE_MODE` |
| i18n 旧插件键组 | `plugins.features.subtitleGenTitle` / `subtitleGenDescription`、`plugins.builtins.subtitleGenTitle` / `subtitleGenDescription`、`plugins.safeMode.*`、`plugins.operations.safeModeExited`、`plugins.switches.pluginMissing`、`errors.plugins.*`、`notify.safeMode.*`、`notify.plugin*` 等 | 旧插件页、AI 字幕功能开关、插件安全模式/回调/死信/包管理错误与通知文案 | Go M0 i18n 子集不包含这些键，不暴露旧插件 UI；M5 新 WASM 插件使用新的 `/api/v1/wasm-plugins` 命名空间与文案，不复用旧键 |
| `app_setting` 配置域字段 | `app.update_state.model_latest_tag`（namespace `app.update_state`） | 更新检查快照中的可更新 NER 模型 tag（由 NER 模型更新检查写入） | Go 不读取、不写入该字段、不检查/下载/安装 NER 模型更新；旧行原样保留（`app.update_state` 的其他应用更新字段属保留功能，M0 探针未使用） |
| `app_setting` 配置域（整体） | `subtitle.gen`（字段 `auto_generate`、`library_ids`、`target_language`、`daily_limit`） | AI 字幕自动生成配置（含本地 ASR 转写/翻译管线） | Go 不注册、不读取、不写入该配置域，不暴露 UI；旧行原样保留 |
| `cache_entry` 命名空间 | `plugin_market` | 旧插件市场索引缓存 | Go 不读取、不写入该命名空间（表结构按 baseline 保留） |
| 旧插件功能开关 / 内部 id | `plugins-features.json` 中的 `subtitle-gen` 功能键，旧插件 id `subtitle.gen`、`subtitle.pgs-warm` 等 | 旧插件页功能停用开关和内置 Python 插件条目 | Go 不读取该开关、不加载旧插件 id；M5 新 WASM 插件与内置 Go 插件使用新标识/协议 |

说明：以上设置键/文案/旧库行均保留在 Python v0.54.0 源码或升级前的数据目录中，用于回滚 Python 或升级时保留历史数据；Go 不创建、不读取、不写入、不暴露 UI。PGS 字幕转换保留（`MOVIECLAW_PGS_OCR_ENGINE` 及 M4 的 seconv / Tesseract 路径），不属于上表移除项。

---

## 5. 连带退化（按预期行为）

1. **发布名只保留基础规则解析**：不再运行 NER 模型，种子标题/副标题只能按词表/正则基础规则提取分辨率、编码、片源、HDR、音频、平台、发布组等；不自动推断多语言片名、年份、季集、总集数、题材、模型字幕/音轨语言。旧 `site_torrent.attrs` 中的 NER 键原样保留但不更新、不消费；NER 模型更新接口 404。
2. **无字幕片不再自动转写字幕**：没有可用文本/图形字幕时，不再从音轨做 ASR 识别生成字幕；AI 字幕生成预检与发起接口 404；VAD 相关配置/实现全部移除。已有外挂/生成字幕仍可播放、预览、删除、校准时间轴。
3. **片头片尾识别只保留音频路径**：跳过片头/片尾只使用音频指纹与音频分析，不再抽帧做 PP-OCR 文字/角标识别；`library.detect_media_segments` 与 `media_segment` 保留给音频路径；OCR 模型目录与 OCR 端点/配置删除；相关 Python OCR 测试在测试盘点中标弃用（测试 Bot 文档范围）。
4. **PGS 字幕转换保留**：PGS 图片字幕转文本（seconv / Tesseract）继续保留；它与被移除的 PP-OCR 画面文字识别是不同管线。
5. **旧插件不兼容**：`.mcplugin` / Python 插件包、本地 `plugins.yaml` 插件、插件依赖安装、插件安全模式全部移除；旧插件管理/网页/市场路由 404。内置 3 个插件（qBittorrent、Transmission、STRM 预取）在 M5 以 Go 代码实现，Discord/Telegram/飞书/微信通知通道永久移除；第三方插件走新的 WASM 协议（见 `plugin-protocol.md`）。
6. **旧客户端降级**：Web/Apple/Android/Go CLI 调用被移除路由时收到正常 404，不返回假成功、不返回占位对象；客户端应隐藏对应入口或按 404 降级。旧 CLI 内嵌 spec 仍包含这些 operation 时会看到 404，需要按第 6 节 AMB-007 处理。

---

## 6. 八个歧义项结论

### AMB-001：被移除的 NER 路由/字段在服务端的降级方式

**结论**：服务端直接不注册相关路由，返回正常 404 `{"detail":"Not Found"}`；不保留兼容占位路由、不返回假响应、不加 feature flag / 隐藏开关。冻结 OpenAPI 保留 v0.54.0 文档用于客户端兼容与导出复现，移除清单由 `contracts/removed.go` 和本文件记录。Web 已移除 NER 模型更新 UI/API 引用；Apple/Android/Go CLI 若仍引用旧 NER 路由/字段，服务端按普通 404 处理；客户端据此隐藏或降级，不要求服务端提供假数据。

**实现/守护**：`server/contracts/removed.go` 冻结 121 条路由（含 M5 永久移除的 59 条 LLM/Agent/MCP/通道操作与 8 条 MovieClaw Cloud/官方推送操作）；`TestErrorEnvelopesValidationAndRemovedRoutes` 对移除路由逐条请求并断言 404、精确 body、spec hash 响应头；`TestRemovedConfigAndSourceTokensAbsent` 扫描 `server/internal`、`server/cmd` 的非测试 Go/JSON 文件，确保无移除路由、环境变量、表名、`mcplugin`、`ppocr`、`models/ner`、`models/asr`、`SAFE_MODE` 等 token 残留；`diff_python_reference.py` 额外实机验证 121 条路由在 Go 为 plain 404、在 Python oracle 仍可服务（记录为预期契约差异）。

### AMB-002：旧 `.mcplugin` 与旧插件管理路由；新 WASM 管理面

**结论**：采用方案 2，**不兼容旧 `.mcplugin` / Python 插件包**。旧插件体系相关 30 条路由全部移除并永久 404（第 2 节 1~29、34~37；第 30~31 为 NER 模型更新）。旧表 `plugin_callback` / `plugin_data` 仅保留在 schema baseline，Go 不读写。

新 WASM 插件管理面在 M5 定义（M0 不注册任何插件路由，避免占位）：
- **保留的管理能力（新命名空间 `/api/v1/wasm-plugins/...`，M5 草案）**：列出/查看插件、启用/停用、通用设置读写、安装/批准/卸载/回滚已签名的 `.wasm` 包、权限声明查看与授权、诊断/日志、插件设置页与同源网页托管入口。
- **永久移除**：`.mcplugin` 上传、Python 依赖解析/安装/重试、本地 `plugins.yaml` 受信 Python 插件、旧安全模式（`SAFE_MODE` / 进程隔离 UID）、旧插件市场格式与旧 bundled Python 插件卸载/恢复；旧插件回调/死信路由不在 M0 恢复。
- 内置 3 个插件（qBittorrent、Transmission、STRM 预取）在 M5 以 Go 内置实现，仅保留启用/设置能力，不再以“插件包”形式存在；Discord、Telegram、飞书、微信通知通道随通道/Agent 能力永久移除。

**实现/守护**：`contracts.RemovedEnvVars` 含 `PLUGIN_CATALOG_URL`、`PLUGIN_CATALOG_ALLOW_UNSIGNED`、`MOVIECLAW_SAFE_MODE`、`MOVIECLAW_PLUGIN_UID`；token 扫描覆盖 `/api/v1/app/plugins`、`/api/v1/plugins/`、`/api/v1/ui/apps`、`plugin_callback`、`plugin_data`、`mcplugin`、`plugins.yaml`、`SAFE_MODE`；配置结构守护禁止 `plugin` / `safemode` 字段。

### AMB-003：VAD 边界

**结论**：ASR 已整体移除，**VAD 相关路由、字段、配置、实现全部移除**。v0.54.0 没有独立 VAD HTTP 路由；VAD 仅作为 ASR 字幕生成管线内部组件存在（silero-vad / 能量法兜底），随字幕生成路由与 `MOVIECLAW_VAD_DIR`、`MOVIECLAW_ASR_DIR`、`MOVIECLAW_SUBTITLE_GEN_CACHE_DIR` 一并移除。Go 配置、表、代码中不保留 VAD 开关或字段。`subtitle_auto_mute` 是播放器字幕静音偏好，与 VAD 无关，保留。

**实现/守护**：`MOVIECLAW_VAD_DIR` 在 `RemovedEnvVars`；`TestRemovedConfigAndSourceTokensAbsent` 检查 Config 字段名不含 `asr`/`vad` 类字段并扫描 token；种子数据/数据布局不创建 ASR/VAD 目录。

### AMB-004：PP-OCR 与 skip-segment 拆分

**结论**：`skip-intro` / 片头片尾识别只保留**音频路径**；PP-OCR 画面文字识别（演职员表、广告角标、下集预告）端点/配置/模型全部移除：`MOVIECLAW_OCR_DIR`、`MOVIECLAW_MODELS_DIR`、`MOVIECLAW_NER_DIR`、NER 模型更新路由、OCR 工作进程/模型目录均不存在。`library.detect_media_segments` 字段与 `media_segment` 表保留给音频指纹路径；PGS 字幕转换（seconv/Tesseract）保留。相关 Python OCR/skip-segment OCR 测试在测试盘点中标为弃用（由测试 Bot 在 `docs/rewrite-go/testing.md` 维护，本 PR 不改该文件）。

**实现/守护**：`MOVIECLAW_OCR_DIR` / `MOVIECLAW_MODELS_DIR` 在移除清单；token 扫描覆盖 `ppocr`、`models/ner`、`/api/v1/app/update/model`；`library` 的 M0 只读路径仍保留 `detect_media_segments` 字段输出，证明未误删音频路径字段；`config` 不创建 `data/models`。

### AMB-005：`site_torrent.attrs` 中 NER-only 键

**结论**：schema baseline 保留 `site_torrent.attrs` 及所有旧列；Go **不保留 NER 接口或写入逻辑**，不读取/不生成 NER-only 键（`titles_zh`、`titles_en`、`title_candidates`、`year`、`seasons`、`episodes`、`episodes_total`、`content_type`，以及模型通道增强的 `audio_languages`、`subtitle_carriers`、完整 BCP 47 `subtitle_languages`）。旧行原样保留；M2 基础规则只写规则可产出的键，`match_text` 只由标题/副标题基础规则维护。

**实现/守护**：schema baseline 包含 `site_torrent` 全部旧列且回放通过；token 扫描覆盖 `mcplugin`/NER 目录/移除路由；Go 代码无 NER 模型推理/更新/字段读写逻辑。

### AMB-006：Jellyfin 端点计数不一致

**结论**：方案文档写 79 个端点，测试盘点出现 85/70 等计数差异，原因是：Python 路由使用多装饰器别名（如 `/Items` 与 `/Users/{user_id}/Items`、`/UserViews` 与 `/Users/{user_id}/Views`），同一 handler 被计多次；不同盘点工具按“装饰器行数 / 路径数 / 方法+路径组合”口径不同。**以冻结后的 Go 路由清单为唯一事实源**：M4 实现 Jellyfin 时从 Python router 按「method + 规范化 path」去重生成 Go 路由清单与守护测试，文档中的“79”仅作历史参考，不作为验收数字；别名路径都显式列入清单并分别测试。M0 不注册任何 Jellyfin 路由，也不在 Go 中引入 Jellyfin 占位实现。

**实现/守护**：本文件与 `architecture.md` 记录口径；`contracts/removed.go` 只约束主 API 移除路由；M4 测试将按规范化 method+path 清单守护 Jellyfin 端点覆盖。

### AMB-007：spec hash 冻结时机、算法与 CLI 偏斜行为

**结论**：
- **冻结时机**：M0 以 v0.54.0（`eef01afc8`）为基线冻结 `server/contracts/openapi.json`，不删除其中已移除路由（保持与 Python v0.54.0 导出字节级一致、客户端兼容、导出脚本可复现）。移除路由由 `contracts/removed.go` + `contract-delta.md` 记录；未来 Go 主 API 实际路由数为 426。
- **算法**：对去掉末尾 `\n` 的规范 JSON 字节做 SHA-256，取前 16 个十六进制字符；当前值 `dc322d18334ee750`，与 Python live server `/api/v1/health` 及 `X-Movieclaw-Spec-Hash` 一致。
- **Go 对齐**：Go 嵌入同一份 `openapi.json`，`contracts.SpecHash` 由同一算法计算；`/api/v1/health` 的 `spec_hash` 与所有 `/api/v1` 响应的 `X-Movieclaw-Spec-Hash` 使用该值。测试 `TestSpecHashMatchesFrozenContract` 守护 hash，`TestHealthProofAndHeaders` 守护响应头/字段。
- **后续变更**：M1+ 若新增/调整 API，必须重新导出并更新冻结文件、hash、路由矩阵与契约测试；不得手改 spec。
- **CLI 旧 spec 偏斜**：旧 Go CLI 内嵌的 spec 仍包含 121 条移除 operation；调用这些 operation 时服务端返回正常 404（不返回假数据），CLI 应把 404 作为“服务端不支持/功能已移除”处理并提示升级 CLI；CLI 不因 404 崩溃或重试。新 CLI 从更新后的 spec 生成，不再暴露这些命令。

**实现/守护**：`server/contracts/contracts_test.go`（hash、JSON 有效、移除路由存在于冻结 spec、移除清单数量）；`server/internal/httpapi/httpapi_test.go`（health/headers/removed 404）；`server/scripts/export_openapi.py --check` 在 CI contract job 中验证冻结文件与 v0.54.0 导出字节一致；`diff_python_reference.py` 对比 Go 与 Python live `/health` hash。

### AMB-008：Go 测试的 fake 上游 / 环境 seam

**结论**：兼容现有 Python 测试的 fake TMDB/下载器/站点方式，Go 侧统一采用**可配置 base URL + 可注入 HTTP client/transport** 的 seam：
- 环境变量 / 配置字段（`internal/config`）：`TMDB_API_BASE_URL`、`TMDB_IMAGE_BASE_URL`、`DOUBAN_API_BASE_URL`、`UPDATE_API_BASE_URL`、`UPDATE_DOWNLOAD_MIRROR`、`UPDATE_MANIFEST_PUBKEY`（以及既有 `APP_HOST`、`APP_PORT`、`MOVIECLAW_DATA_DIR`、`DATABASE_URL`、`SECRET_KEY_FILE`、`MASTER_KEY`、`SESSION_COOKIE_SECURE` 等）。默认值保持与 Python v0.54.0 一致，部署可用自建反代覆盖。
- 后续外部客户端（TMDB/豆瓣/更新/下载器/站点）在构造函数接收配置中的 base URL 与 `*http.Client`（测试可传 `httptest.Server` 的 client 或自定义 `RoundTripper`），不得在包内硬编码公网地址或使用全局单例；下载器/站点驱动通过接口注入，测试用 fake 实现或本地 `httptest` / fake HTTP server。
- Python 的 fake 上游 fixture 可以复用同一套本地 HTTP 假服务；差分脚本已使用相同种子数据目录、独立端口、真实 Go 与 Python 进程进行对照。
- M0 不发起任何外部上游请求；配置 seam 与测试已就位，供 M1+ 直接使用。

**实现/守护**：`server/internal/config/config_test.go::TestExternalBaseURLSeamsAreConfigurable` 验证默认值与全部环境变量覆盖；`internal/updatesign/verify_test.go` 用 Python cryptography 生成的 Ed25519 向量验证验签；`httpapi` 测试通过 `httptest`/真实路由注入配置；`diff_python_reference.py` 用 `MOVIECLAW_DATA_DIR`、`APP_PORT` 等环境变量启动隔离实例。

---

## 7. 兼容探针与验证证据（M0）

M0 兼容探针最小服务实现：

- `internal/config`：配置 + `data/` 布局；只含保留功能字段。
- `internal/db`：SQLite 打开、PRAGMA（WAL / `busy_timeout=5000` / `foreign_keys=ON` / `synchronous=NORMAL` / 页缓存 16–32MB，默认 32MB）、FTS5 探测、Alembic head 校验（未知版本拒绝）、空库回放冻结 baseline。
- `internal/cryptox`：Fernet `enc::` 兼容（解密 Python 向量、加密回写）、Argon2id `$argon2id$` 校验（Python pwdlib 哈希向量）、itsdangerous 旧 Cookie 兼容。
- `internal/settings`：`app_setting` 读写、`enc::` 密文、Python 兼容时间格式（DB `YYYY-MM-DD HH:MM:SS.ffffff`，API `+00:00`）、`jellyfin.compat` server id、host Ed25519 key。
- `internal/auth`：管理员/成员登录、登录设备、账号袋 Cookie、旧 Cookie、登出/撤销、Cookie 属性（`HttpOnly`、`Max-Age`、`Path=/`、`SameSite=lax`、`SESSION_COOKIE_SECURE` 时 `Secure`）。
- `internal/httpapi`：`/api/v1/health`（含 `nonce` 的 Ed25519 proof）、`/api/v1/auth/login|logout|me`、`/api/v1/libraries` 只读路径、统一成功/错误信封、i18n 协商、安全响应头、`X-Movieclaw-Spec-Hash`。
- `internal/library`：`GET /api/v1/libraries` 访问矩阵与 `LibraryView` 字段/时间/统计兼容。
- `internal/updatesign`：Ed25519 更新清单验签（Python 向量）。
- `internal/seed`：确定性种子库生成（默认 37000 条目 / 70000 文件；固定 `.secret_key`、固定时间戳、固定 Argon2 哈希、固定 Fernet 密文；不提交二进制库）。
- `internal/bench`：modernc vs mattn 基准（见 `benchmarks.md`）。
- `scripts/diff_python_reference.py`：Go vs Python 参考服务差分（68 个 case，含 secure cookie 双轮、旧 Cookie、账号切换、DB 状态快照、54 条移除路由 404 对照），当前结果 `cases=68 unexpected_diffs=0 ok=True`。

证据命令（本地/CI 可复现）：

```bash
cd server
go test ./... -count=1
make fmt-check vet lint contract bench-smoke cross
../.venv/bin/ruff check scripts
../.venv/bin/python scripts/diff_python_reference.py
```

详细基准数字与查询计划见 `benchmarks.md`；模块拆分见 `architecture.md`；WASM 插件草案见 `plugin-protocol.md`；升级/回滚草案见 `upgrade-rollback.md`。

---

## 8. PR 范围与 CI-only 改动说明（`.github/workflows/ci.yml`）

本 PR 的完整文件范围（与 PR 正文一致）：

- **新增**：`server/**`、`docs/rewrite-go/{contract-delta,architecture,plugin-protocol,upgrade-rollback,benchmarks}.md`、`.github/workflows/go.yml`。
- **修改**：`.github/workflows/ci.yml`（仅 7 行，CI-only）。
- **不修改**：现有 Python 服务端 / Web / 客户端 / CLI 源码与配置；`server/contracts/openapi.json` 冻结字节；`server/contracts/removed.go` 的 54 条路由；`server/acceptance/` 与 `docs/rewrite-go/testing.md`（测试 Bot 负责，未触碰）。

### 8.1 `.github/workflows/ci.yml` 改动的动机与范围

- **改动内容**：既有 `ci.yml` 的 `python` 作业在「下载 NER 模型（缓存未命中时）」步骤，原先只从 `${{ github.repository }}`（fork 为 `ymstu/MovieClaw`）下载 `NER_MODEL_TAG=torrent-ner-v3` 的模型 Release；现改为先尝试当前仓库，失败时回退到上游 `movieclaw/MovieClaw` 的同名 tag 下载。
- **动机**：`ymstu/MovieClaw` fork 没有发布 NER 模型 Release，导致既有 Python CI 在下载模型步骤直接失败（`release not found`），ruff 与 pytest 无法执行；上游 `movieclaw/MovieClaw` 的 `torrent-ner-v3` 是现有 Python 测试夹具需要的测试数据。回退只解决 fork CI 的测试数据获取问题，不改测试内容或断言。
- **范围与性质**：**仅 CI，不属 server 实现**。该改动不修改任何 Go/Python 业务代码、生产逻辑、API/OpenAPI 契约、schema、配置项或数据目录；不向 Go 服务引入 NER 模型加载/推理/更新，也不改变 M0 移除 NER 的实现结论。该 CI-only 改动经主人/小O确认保留，在此文件与 PR 正文中同步说明，使 PR 范围声明与实际 diff 完全一致。
