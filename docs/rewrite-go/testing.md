# MovieClaw 纯 Go 重写：测试基线与验收方案

> 适用版本：v0.54.0 基线 `main@eef01afc8`（Alembic head `c4e8a1d7f293`）。
> 本文与 `server/acceptance/` 是测试侧资产，不修改现有 Python 服务端、Web、客户端或 CLI 代码；契约、数据库和性能基线以 M0 开发产物（`server/contracts/`、`docs/rewrite-go/contract-delta.md` 等）为准。

## 1. 目标与原则

- 纯 Go 重写不保留 Python sidecar。测试侧负责：既有 Python 测试盘点与分类、分阶段验收清单、可执行的契约/鉴权/Jellyfin 守护、确定性种子与假外部服务数据方案、Python 参考 vs Go 候选差分方法、4C8G 性能门槛。
- 移除功能：NER 种子名解析模型、本地 ASR 语音识别、PP-OCR 画面文字识别、旧 `.mcplugin`/Python 插件生态（方案 2：WASM `wazero` + 7 个内置插件 Go 化，旧 `.mcplugin` 不兼容）。移除功能不得留下路由、字段、配置、占位响应或环境变量。
- 保留范围：Web/客户端/CLI 行为不变；PGS 字幕转换（seconv/Tesseract）、字幕翻译、基础规则标题解析、音频路径的跳过片头片尾、应用更新/回滚、数据与密钥兼容。
- 验收资产只用 Python 3 标准库，不依赖 pip/pytest；可直接在 CI 或临时容器中运行。live 探测只允许对一次性种子库运行，禁止指向生产数据。

## 2. 测试资产盘点

盘点的机器可读明细在 `server/acceptance/test_inventory.json`（由 `build_test_inventory.py` 从 `tests/` 生成，可 `--check` 校验漂移）。

**总量：756 个测试文件，269,563 行，7,360 个静态 `def test_*` 函数**（pytest 参数化展开后的运行期用例数更高）。另有 62 个 `conftest.py`/测试夹具/launcher 辅助 `.py` 文件共 6,493 行，因此 `tests/` 下 Python 文件整体为 818 个、276,056 行（对应计划中“27.7 万行”口径；辅助文件不单独计入 756 文件分类表）。分类统计：

| 分类 | 文件数 | 含义 |
|---|---:|---|
| `go-table-driven` | 443 | 纯逻辑/API 契约用例，改写为 Go table-driven 单测/接口测试 |
| `differential-oracle` | 144 | 需要与 Python 参考实现按同输入归一化比对的行为（匹配/站点/Jellyfin/媒体解析/播放决策/迁移兼容） |
| `e2e-blackbox` | 137 | 保留为对 Go 后端的真实浏览器/容器/API 端到端测试 |
| `retire` | 32 | 随 NER/ASR/PP-OCR/旧 Python 插件移除，无 Go 移植（仅按方案 2 以 WASM/内置插件测试替代） |

按目录分布：

| 目录 | 文件 | 测试函数 | 行数 | 分类分布 |
|---|---:|---:|---:|---|
| `tests/api` | 428 | 4,523 | 173,481 | 351 go-table-driven / 51 differential / 7 e2e / 19 retire |
| `tests/e2e` | 125 | 195 | 35,223 | 125 e2e-blackbox |
| `tests/playback` | 49 | 884 | 20,759 | 22 go-table-driven / 20 differential / 5 e2e / 2 retire |
| `tests/jellyfin` | 25 | 263 | 7,876 | 25 differential-oracle |
| `tests/tracker` | 20 | 104 | 2,886 | 20 differential-oracle |
| `tests/media` | 15 | 172 | 3,750 | 15 differential-oracle |
| `tests/matcher` | 13 | 247 | 4,701 | 13 differential-oracle |
| `tests/windows_transcoder` | 10 | 168 | 3,210 | 10 go-table-driven |
| `tests/channel` | 9 | 149 | 4,540 | 9 go-table-driven |
| `tests/kernel` | 9 | 92 | 1,882 | 9 retire |
| `tests/llm` | 9 | 124 | 2,429 | 9 go-table-driven |
| `tests/agent` | 7 | 85 | 1,506 | 7 go-table-driven |
| `tests/i18n` | 7 | 45 | 989 | 7 go-table-driven |
| `tests/downloader` | 6 | 82 | 1,240 | 6 go-table-driven |
| `tests/unit` | 6 | 38 | 853 | 5 go-table-driven / 1 retire |
| `tests/windows_transcoder_app` | 5 | 42 | 1,056 | 5 go-table-driven |
| `tests/docker` | 1 | 4 | 124 | 1 go-table-driven |
| `tests/mcp_server` | 3 | 28 | 787 | 3 go-table-driven |
| `tests/net` | 3 | 23 | 1,055 | 3 go-table-driven |
| `tests/enrich` | 3 | 76 | 880 | 2 go-table-driven / 1 retire |
| `tests/cache` | 2 | 13 | 307 | 2 go-table-driven |
| `tests/events` | 1 | 3 | 29 | 1 go-table-driven |

### 2.1 分类与转化规则

1. **黑盒 E2E 保留（`e2e-blackbox`）**：`tests/e2e/**` 全部、`tests/api/*_e2e.py`、`tests/playback/*_e2e.py` + `test_windows_transcoder_browser.py`。继续驱动不变的真实 Web/客户端/CLI 对 Go 后端跑 Playwright/进程级黑盒；不 import Python 服务内部实现。需要把 Python 测试里的 monkeypatch 替换为明确的环境/假上游接缝（见 §9.1、AMB-008）。
2. **Go table-driven（`go-table-driven`）**：其余纯逻辑/API/迁移/单元用例。按 domain 映射到 `server/internal/...` 包内 Go 表驱动测试；测试数据来自既有 fixtures 或从 Python 输出冻结的 golden 文件。保留契约守护、鉴权、密码/加密、迁移、数据校验、通知/推送/下载器/Windows 转码器等行为。
3. **差分 oracle（`differential-oracle`）**：`tests/matcher/**`、`tests/tracker/**`、`tests/jellyfin/**`、`tests/media/**`，以及播放决策/字幕解析/数据迁移/密钥兼容/API 播放状态类用例。开发期临时运行 v0.54 Python 参考服务（不进生产镜像），同种子库 + `fake_upstream.py` 回放请求，归一化时间/随机 ID/签名后比对；或把纯函数输出固化为 golden 语料供 Go 比对。
4. **退役（`retire`）**：随移除功能删除的测试，不得以 `t.Skip` 或空壳保留；其中插件部分仅允许新增 WASM 宿主/7 个内置插件的 Go 测试作为替代。

### 2.2 退役与拆分清单

**直接退役（32 个文件）**：

- NER：`tests/enrich/test_lang_decl.py`
- ASR：`tests/api/test_subtitle_asr.py`、`tests/api/test_subtitle_asr_e2e.py`
- PP-OCR：`tests/playback/test_ocr.py`、`tests/playback/test_credits.py`
- 旧 Python 插件运行时/包/依赖/本地插件/示例：`tests/kernel/**`（9 个）、`tests/unit/test_plugin_deps_lock.py`、`tests/api/test_local_plugins.py`、`test_bundled_plugins.py`、`test_example_plugins.py`、`test_example_plugins_2b.py`、`test_example_site_pack.py`、`test_downloader_adapter_plugins.py`、`test_channel_plugin_ntfy.py`、`test_channel_plugin_wecom.py`、`test_plugin_agent.py`、`test_plugin_dependencies.py`、`test_plugin_exec.py`、`test_plugin_isolation.py`、`test_plugin_package_exec.py`、`test_plugin_packages.py`、`test_plugin_process_runtime.py`、`test_plugin_web.py`、`test_agent_plugin_dev_skill.py`

**混合文件需拆分后移植（不得整文件照搬或整文件删除）**：

- `tests/enrich/test_enrich.py`、`test_backfill.py`：保留确定性规则解析断言；移除 NER 模型生成的标题/年份/集数断言（AMB-005）。
- `tests/api/test_skip_segments_api.py`、`tests/playback/test_skip_segments.py`：保留音频路径；移除 PP-OCR 画面帧/演职员表观察断言（AMB-004）。
- `tests/api/test_subtitle_gen.py`、`test_subtitle_preview.py`：保留字幕翻译/外部字幕候选/PGS；移除 ASR provenance、`retranscribe` 字段和音频识别候选（AMB-003）。
- `tests/api/test_app_update.py`、`tests/e2e/test_app_update_snapshot_process.py`：保留应用更新/回滚；移除 NER 模型更新路由/字段断言（AMB-001）。
- 插件 API 契约类（`test_plugin_routes.py`、`test_plugin_files.py`、`test_plugin_new_ops.py`、`test_plugin_safe_mode.py`、`test_plugin_market.py`、`test_plugin_diagnostics.py`、`test_media_server_plugin.py` 等）：主机侧契约可保留，但插件夹具必须改写为 WASM，Python 进程/包/依赖细节删除（AMB-002）。
- `tests/docker/test_entrypoint_*.py`：已迁移为 Go 镜像契约测试 `server/internal/imagecontract`（容器端口/overlay 解析/监督/42/43/last-exit），不再保留 Python sidecar/解释器假设；`test_nginx_jellyfin_routes.py` 保留。M6.3 另在该包增加 `m63_packaging_test.go` 静态校验 Go 多阶段 Dockerfile、镜像/发布脚本与 CI 工作流契约；`server/internal/releaseartifact` 以临时 Ed25519 密钥覆盖确定性 tar.gz/manifest/签名/篡改拒绝，`server/internal/update` 校验发布 manifest 可被更新器解析。
- `tests/i18n/test_python_scan.py`：扫描器适配 Go 源码，或限定为不变的 Web/客户端源。
- `tests/api/test_storage.py`：保留其它存储目录与注册表行为，断言 `models` 目录键不存在（当前为文档/矩阵约束，尚无独立 live 脚本）。

## 3. `server/acceptance/` 资产说明

| 资产 | 冻结内容 | 用法/说明 |
|---|---|---|
| `run_m0_static.py` | M0 静态总控 | 串起契约守护、鉴权/Jellyfin 矩阵、夹具一致性、测试盘点；无后端即可运行 |
| `contract_guard.py` | OpenAPI 操作规则 + 移除功能 + 源码 token 扫描 + 基线 delta | 检查每个 operation 的 summary、唯一且符合 `^[a-z][a-z0-9]*(\.[a-z0-9-]+)+$` 的 operationId、DELETE 的 `x-cli-dangerous` ∈ `{confirm,destructive}`、旧兼容路由缺席、`removed_features.json` 中严格移除项缺席 |
| `route_auth_guard.py` | `matrices/auth_matrix.json`、`matrices/jellyfin_matrix.json` | 静态比对白名单与 spec；无 spec 依赖的 Jellyfin 矩阵自洽校验 |
| `route_auth_probe.py` | 黑盒鉴权/移除路由探测 | `anonymous`：非公开操作 401；`member`：默认成员仅白名单可用，越权 401/403；`removed`：已移除路由 404；登出类路由后自动重登 |
| `jellyfin_probe.py` | 黑盒 Jellyfin 兼容探测 | 根挂载与 `/emby` 别名；公开形状；设备 token 路由匿名空 401；6 种 token 位置；无效 token；同 DeviceId 重登吊销旧 token |
| `seed_db_probe.py` | 种子 SQLite 只读体检 | 完整性/WAL/外键/Alembic head/表索引触发器对比/行数/Argon2/Fernet 前缀/明文扫描 |
| `fake_upstream.py` + `fixtures/fake_upstream_fixtures.json` | 确定性假外部服务（26 条路由） | 覆盖 TMDB/图片/更新/LLM（流式规则先于普通规则）/站点/推送等，JSONL 记录请求 |
| `fixtures/seed_manifest.json` | 种子库计划 | 87 显式表（82 域表 + 3 搜索表 + `alembic_version` + 1 虚拟 FTS）、Alembic head、PRAGMA、17 张种子表行、2 条 `app_setting`、账号/密码哈希/密文、`data/models` 不创建 |
| `fixtures/secrets_fixtures.json` | 可复现密钥/哈希夹具 | `acceptance-master-key-v1`、Argon2id（m=65536,t=3,p=4）哈希、Fernet `enc::` 密文 |
| `matrices/auth_matrix.json` | 路由鉴权矩阵 | 47 公开、192 成员白名单（含 47 公开重叠）、145 仅成员、355 受限 = 547 个 spec 操作 |
| `matrices/jellyfin_matrix.json` | Jellyfin 路由矩阵 | 85 个 method+path 模板 / 70 个唯一路径；13 公开模板；72 设备 token 保护模板（与计划“79 个端点”的口径差异见 AMB-006） |
| `matrices/removed_features.json` | 移除功能契约 | 严格移除的 API/字段/参数/环境变量/设置/存储键/插件路由 + 8 条待对账歧义（AMB-001..008） |
| `differential/` | 差分 harness（22 请求、m0 17 / m1 7） | 见 `differential/README.md` |
| `perf/` | 4C8G 门槛（8 条延迟 + 资源门槛） | 见 `perf/README.md` |
| `selftest_acceptance.py` | 合成自测（20 个用例） | 覆盖契约/矩阵/探针/差分/性能/种子/假上游/总控；不依赖运行中后端 |
| `build_test_inventory.py` + `test_inventory.json` | 759 文件分类盘点 | `--check` 检测 `tests/` 变化后的漂移 |

当前自测结果：`python3 server/acceptance/selftest_acceptance.py` **20/20 通过**。用 dev M0 导出的 `openapi.json`（467 paths / 547 ops，规范 SHA-256 前 16 位 `dc322d18334ee750`）运行静态总控时，除预期中的 12 条移除功能契约错误和 3 条对应 smoke 请求错误外，矩阵/夹具/盘点均通过。冻结前不得把该哈希写入 CI 门槛。

## 4. M0 验收清单

M0 阶段硬门槛：**单测 + 契约守护全绿；差分零非预期差异；Fernet/Argon2/时间字段读写兼容；4C8G 基线达标；移除功能路由/配置不存在且无占位。**

### 4.1 静态门槛（M0 PR 合入前必须全绿）

- [ ] **契约冻结**：`server/contracts/openapi.json` 由 v0.54.0 确定性导出；`info.version = 0.54.0`；operationId 唯一且符合规范；每个操作有非空 summary；所有 DELETE 带合法 `x-cli-dangerous`；旧兼容路由全部缺席。  
  命令：`python3 server/acceptance/contract_guard.py --spec server/contracts/openapi.json --expected-version 0.54.0 --json`
- [ ] **移除功能契约**：`contract-delta.md` 逐条列出并关闭 AMB-001..008；`contract_guard.py` 对 `removed_features.json` 无错误——NER 模型更新路由/operationId/schema/`model_tag`，ASR `retranscribe` field/query 参数，插件依赖重试路由/operationId 均不存在；插件 `.mcplugin`/WASM 格式、安全模式、market 描述按 delta 更新。
- [ ] **路由与鉴权矩阵**：`auth_matrix.json` 与冻结 spec 完全对齐（47 公开 / 192 成员白名单 / 547 操作全覆盖，无漂移）。  
  命令：`python3 server/acceptance/route_auth_guard.py --spec server/contracts/openapi.json`
- [ ] **Jellyfin 矩阵**：`jellyfin_matrix.json` 与 spec/实现端点清单一致，并回答 79 vs 85/70 的计数口径（AMB-006）。  
  命令：`python3 server/acceptance/route_auth_guard.py --spec server/contracts/openapi.json --jellyfin-matrix server/acceptance/matrices/jellyfin_matrix.json`
- [ ] **Go 源码无残留占位**：扫描 `server/` Go/配置源码，无 `/api/v1/app/update/model/check|apply`、相关 operationId、`MOVIECLAW_MODELS_DIR/NER_DIR/ASR_DIR/OCR_DIR/VAD_DIR`（VAD 待 AMB-003 定稿）；移除路由不注册、不返回假 200/占位 JSON，统一 404。  
  命令：`python3 server/acceptance/contract_guard.py --spec server/contracts/openapi.json --source-dir server --removed server/acceptance/matrices/removed_features.json`
- [ ] **基线 delta**：与 v0.54 参考导出比对，只有 `removed_features.json` 声明/批准的移除与新增兼容探针路由，无未声明变化（hash 在冻结后固化）。
- [ ] **Schema 基线**：`server/contracts/schema-baseline.sql` 对应 Alembic head `c4e8a1d7f293`、82 域表、87 显式表（含 3 搜索表、`alembic_version`、1 虚拟 FTS）、8 触发器、222 索引；无 NER/ASR/PP-OCR 专属表/列（`removed_features.json` 已确认现有 schema 无此类表列，不要臆造删除）。
- [ ] **夹具与盘点一致**：`run_m0_static.py` 结合 spec/schema 对 `seed_manifest` 行/列、secrets 前缀、fake upstream 路由顺序、differential 请求/spec/移除路由、perf 路径/阈值、`test_inventory.json` 全部通过。  
  命令：`python3 server/acceptance/run_m0_static.py --spec server/contracts/openapi.json --schema server/contracts/schema-baseline.sql --expected-version 0.54.0 --json`
- [ ] **测试脚本自测**：`python3 server/acceptance/selftest_acceptance.py` 20/20 通过；`python3 server/acceptance/build_test_inventory.py --check` 通过。
- [ ] **E2E 接缝**：Go 后端提供测试所需 env/fixture 接缝（TMDB 基地址、UPDATE 基地址、LLM provider base_url、`SCHEDULER_ENABLED`、假上游端口、时钟/随机种子或可归一化输出），不引入 hidden production-only flag；Web/客户端/CLI 源码未改。

### 4.2 种子库与数据/密钥兼容（live，一次性副本）

- [ ] 按 `seed_manifest.json` 生成一次性 `data/`：SQLite（WAL、`busy_timeout=5000`、`foreign_keys=ON`、`synchronous=NORMAL`、`cache_size=-32768`）、`.secret_key`（0600）或 `MASTER_KEY=acceptance-master-key-v1`、目录布局；不创建 `data/models`；已有 v0.54 `data/models` 被 Go 忽略且保留供回滚。
- [ ] `seed_db_probe.py --db <path> --manifest ... --schema ...` 通过：`integrity_check=ok`、`journal_mode=wal`、外键检查空、Alembic head `c4e8a1d7f293`、表/索引/触发器集合匹配、期望行数（`app_setting=2`、`member=1`、`library=2`、`media_item=2`、`media_metadata=2`、`media_season=1`、`media_episode=1`、`library_file=2`、`playback_state=1`、`site_credential=2`、`llm_provider=1`）、`$argon2id$` 哈希、`enc::` 密文、`jellyfin.compat` server_id 固定值、已知明文秘密不在库中。
- [ ] **连接级 PRAGMA**：通过运行中后端或一次写事务/查询确认 `foreign_keys=1`、`busy_timeout=5000`、`synchronous=1`、`cache_size=-32768`；只读探针只报告观察值，不能替代此项。
- [ ] **加密数据兼容**：用种子库启动 Go 后端，`admin/s3cret-pass` 与 `family/family-pass-1` 可登录；Fernet `enc::` 密文可解密并回写后仍可由 v0.54 读取（开发期参考）；Argon2id 参数不变；时间字段（含 NULL/空串/ISO UTC）序列化形状与参考一致（`normalize_rules.json` 之外的语义无差异）。
- [ ] **存储键移除**：`GET /api/v1/app/storage`（管理员）不列出 `models` 键；旧 `data/models` 不导致启动错误或被扫描进资产；`settings.storage.directories.models` 不存在。

### 4.3 黑盒 API / 鉴权 / 移除路由（live）

前置：一次性种子库 + Go 后端运行于 `http://127.0.0.1:18000`（示例），冻结 spec 就绪。

- [ ] `route_auth_probe.py --base-url ... --spec ... --removed ...` 三个套件全过：
  - `anonymous`：全部非公开路由（受限 + 成员）返回 401；
  - `member`：默认能力成员 `family` 对 192 白名单外操作返回 401/403，对白名单内操作不返回 401/403（404/422 可表示鉴权通过），并在登出/切换账号类路由后重新登录；
  - `removed`：`POST /api/v1/app/update/model/check`、`POST /api/v1/app/update/model/apply`、`POST /api/v1/app/plugins/packages/{entry_id}/dependencies/retry` 以及 delta 中列出的其余严格移除项均返回 404（不是 401/405/500/占位 200）。
- [ ] `/api/v1/health` 返回成功且响应头包含 `X-Movieclaw-Spec-Hash`（与冻结规范哈希一致）；错误信封统一（4xx/5xx JSON 结构符合参考）；安全头测试通过。
- [ ] 兼容探针最小路径：配置/`data/`、SQLite 打开与 PRAGMA、读取 Alembic 版本、Fernet 解密、Argon2 校验、Cookie/登录、1 条媒体库只读路径（`GET /api/v1/libraries`、`/api/v1/libraries/1`、`/api/v1/libraries/1/items`）。
- [ ] 存储/设置/迁移接口语义与参考差分无差异（含 `test_storage.py` 保留部分）。

### 4.4 Jellyfin 最小兼容面（M0 冒烟，完整面在 M1/M4）

- [ ] `jellyfin_probe.py --base-url ... --matrix ...` 两个挂载前缀（`/` 与 `/emby`）通过：
  - 13 个公开模板匿名可用且响应形状符合参考（`/System/Info/Public`、`/System/Ping`、`/Users/Public`、`/Branding/Configuration` 等）；
  - 72 个设备 token 保护模板匿名访问返回 401 且空 body（不是 404/405/500）；
  - 登录 `/Users/AuthenticateByName` 后，`X-Emby-Token`、`X-MediaBrowser-Token`、Authorization 的 MediaBrowser Token、`api_key` query、`AccessToken`、Cookie 六种 token 位置均可认证；无效 token 被拒；同 DeviceId 重登后旧 token 被吊销。
- [ ] 计数口径与 `jellyfin_matrix.json`（85 模板 / 70 路径）对齐，并在 `contract-delta.md` 说明与计划“79 端点”的差异。

### 4.5 差分（m0）

- [ ] 与种子库等价的 Python v0.54 参考服务与 Go 候选分别启动，指向同配置/同 `fake_upstream`；运行 `differential/diff_harness.py --profile m0 --report ...` 全部 17 个请求零非预期差异（已移除路由在两边都应 404；若参考 v0.54 尚含这些路由，则仅对候选断言 404/或使用 delta 后的参考分支，须在报告中注明）。
- [ ] 请求日志对比：若 m0 请求外部服务，`fake_upstream.py --log` 记录的参考/候选请求方法、路径、关键 query/body 一致（顺序与重试次数可归一化）。
- [ ] 归一化规则未掩盖结构/业务字段；报告归档作为 M0 证据。

### 4.6 4C8G 性能与资源（M0 基线报告）

- [ ] 数据库驱动基准（`modernc.org/sqlite` vs `cgo mattn/go-sqlite3`）在 3.7 万条目 / 7 万文件种子库、8 并发下给出首页/海报墙/搜索/Jellyfin `/Items` 的 p50/p95/RSS/查询计划；目标不低于 Python 基线（优先 modernc，保证 `CGO_ENABLED=0`；固定 SQLite 版本并复现 PRAGMA）。
- [ ] `perf_gate.py` 对 8 个延迟端点给出报告：绝对 p50/p95 上限和（同机同数据集交替运行的）参考报告 `--compare-report` 相对 p95 ≤ 1.3× 参考全部通过；记录具体数值而不是只写“通过”。
- [ ] 资源门槛：主进程稳态 RSS ≤ 500 MB、峰值 ≤ 586 MB（长稳窗口 + `--pid` 采样）、容器 cgroup ≤ 800 MB、Next ≤ 200 MB；记录数据集、并发/预热/轮数、机器信息。
- [ ] 延迟 p95 暂定值（海报墙首页/中段、A-Z 索引）用参考实测 p95 核定后更新 `perf/thresholds.json`。

### 4.7 升级/回滚（M0 方案 + 基础验证）

- [ ] 升级演练：从 v0.54 种子/迁移后数据库副本升级到 Go 服务版本，Alembic head/表/索引/触发器不丢失；未知 Alembic revision 拒绝启动或给出明确错误；迁移原子性（失败不留半迁移）；迁移 loader 路径假设在 Go 嵌入场景有对应测试。
- [ ] 回滚演练：Go 服务升级期间不改写/不删除 v0.54 未知数据与 `data/models`（保留但不使用）；回滚到 v0.54 镜像可读取原数据库与配置（加密密钥不变）；记录步骤与验证结果。
- [ ] 应用更新/回滚自身：`test_app_update.py` 保留部分、`tests/api/test_upgrade_*.py`、`tests/e2e/test_app_update_snapshot_process.py` 迁移为 Go 表驱动/E2E 并通过；NER 模型更新移除。

## 5. 分域覆盖方案（M1–M5 延续）

| 域 | 主要源测试 | 核心验收资产 | Go 侧验证要点 |
|---|---|---|---|
| API 契约与鉴权 | `tests/api/test_openapi_contract.py`、`test_spec_catalog.py`、`test_spec_state.py`、`test_auth.py`、`test_member_auth.py`、`test_member_permissions_v2.py`、`test_device_auth.py`、`test_extension.py`、`test_health.py` | `contract_guard.py`、`route_auth_guard.py`、`route_auth_probe.py`、`auth_matrix.json` | 每阶段重新导出 spec 并守护；47 公开/192 成员/547 操作矩阵无漂移；认证/权限/设备 token/安全头/错误信封 |
| 路由鉴权与成员 | `tests/api/test_login_devices.py`、`test_account_switching.py`、`test_reset_password.py`、`test_member_ownership.py`、`test_member_content_limit.py`、`test_api_tokens.py` | auth probe（匿名/成员/重登）、seed 账号 | 角色/成员能力/所有权/会话吊销；Cookie 名与来源校验 |
| Jellyfin | `tests/jellyfin/**`（25 文件 263 测试）、`tests/api/test_media_server_*.py` | `jellyfin_matrix.json`、`jellyfin_probe.py`、`differential/smoke_requests.json` m0/m1 | 85 模板/70 路径全覆盖；`/` 与 `/emby`；公开/设备 token/登录；BoxSet/章节/字幕/播放进度/Trickplay/虚拟库；真实客户端（Infuse/Swiftfin）E2E |
| 播放决策 | `tests/playback/test_decide.py`、`test_track_selection.py`、`test_track_policy.py`、`test_ffmpeg_args.py`、`test_adaptive.py`、`test_container_index.py`、`test_hls_vod.py`、`test_session_manager.py`、`test_limits.py`、`test_stream_signing.py`、`test_playlist_tokens.py`、`test_video_cues.py`；`tests/api/test_playback_decide.py`、`test_playback_*.py` | 差分请求集扩展、golden JSON、`normalize_rules.json` | 五档决策/直链 Range/多段 Range/STRM；HLS VOD；硬件探测与转码会话/并发；远程 Worker；播放进度/收藏/继续观看/默认轨选择；决策输出逐字段比对 |
| 匹配与站点 | `tests/matcher/**`（13 文件 247 测试）、`tests/tracker/**`（20 文件 104 测试）、`tests/media/**`（15 文件 172 测试） | 差分 golden 语料、fake upstream、`tests/matcher/*corpus*` | 种子标题/季集/身份/升级/智能选择等待队列评分；站点登录/搜索/分类/分页/错误映射；TMDB/豆瓣/Fanart/图片源解析；规则解析保留、NER 字段移除 |
| 字幕（不含 NER/ASR/PP-OCR） | `tests/api/test_subtitle_*.py`、`test_empty_subtitle_probe.py`；`tests/playback/test_subtitle_*.py`、`test_embedded_subs.py`、`test_track_selection.py`、`test_credit*.py`（仅音频路径）；PGS 测试 | `differential/smoke_requests.json` 扩展、fake LLM | 翻译、外部字幕候选、PGS 转换（seconv/Tesseract）、字幕轨选择/默认轨/上传/删除/侧车；无 ASR 候选/`retranscribe`/ASR 任务字段；片头片尾仅音频路径 |
| 数据/密钥兼容 | `tests/api/test_credential_encryption.py`、`test_db_pragmas.py`、`test_schema_foreign_keys.py`、`test_migration_atomicity.py`、`test_migrations_unknown_revision.py`、`test_content_translations_migration.py`、其余 `*_migration.py`、`test_datetime_contract.py`、`test_library_file_json_tristate.py` | `seed_db_probe.py`、`secrets_fixtures.json`、`seed_manifest.json`、schema baseline | SQLite PRAGMA/WAL/FK；Alembic head/未知 revision；Fernet `enc::`、Argon2id 参数、密钥轮换/回滚；时间/JSON 三态兼容 |
| 升级/回滚 | `tests/api/test_upgrade_*.py`、`test_app_update.py`、`test_client_update.py`、`tests/e2e/test_app_update_snapshot_process.py`、`tests/docker/**` | 种子库升级/回滚脚本 + 上述守护 | v0.54 数据升级/回滚可逆；未知数据保留；容器入口/端口/监督 |
| E2E 与客户端契约 | `tests/e2e/**`（125 文件 195 测试）、`tests/api/*_e2e.py`、`tests/playback/*_e2e.py`、`tests/windows_transcoder*` | Playwright/真实后端环境、`fake_upstream.py`、launcher 接缝 | 不改 Web/客户端/CLI；覆盖首页/海报墙/搜索/播放器/字幕/订阅/设置/i18n/Apple/AndroidTV/Windows 转码器；Python monkeypatch 改为环境/假上游接缝 |
| 插件 | `tests/kernel/**`、`tests/api/test_plugin_*.py`、`tests/unit/test_plugin_deps_lock.py` 等 | 退役清单 + WASM 宿主新测试矩阵 | 旧 Python 进程/本地/包/依赖测试退役；7 个内置插件（Discord、Telegram、飞书、微信、qBittorrent、Transmission、STRM 预取）Go 化行为测试（当前主线 qBittorrent/Transmission/STRM 预取已实现，Discord/Telegram/飞书/微信随暂缓线路）；WASM 权限声明（HTTP/代理、KV/设置、定时任务、推送、下载器驱动、设置页 UI）、签名商店目录、`.mcplugin` 不兼容 |
| 性能 | `scripts/perf/*`、`docs/perf/*` | `perf/thresholds.json`、`perf_gate.py` | 4C8G 基线、SQLite 驱动对比、长稳 RSS/cgroup/Next、回归红线 |

## 6. 种子数据与假外部服务方案

### 6.1 确定性种子库（`fixtures/seed_manifest.json`）

- 基线：v0.54.0 / `main@eef01afc8` / Alembic `c4e8a1d7f293`；由 `server/contracts/schema-baseline.sql` 重放或 v0.54 迁移得到表结构。
- 内容：管理员 `admin/s3cret-pass`（Argon2id 哈希），成员 `family/family-pass-1`（默认能力：可订阅、不可搜索、不可直接下载、可视频下载）；2 个媒体库（电影/剧集）、2 条目/元数据、1 季 1 集 2 文件、1 条播放状态、2 条站点凭据、1 个 LLM provider、2 条 `app_setting`（含 `jellyfin.compat` 的固定 `server_id=0123456789abcdef0123456789abcdef`）。
- 种子行的列名必须与 schema 匹配（`build_test_inventory`/`run_m0_static.py` 已校验扁平列，不用嵌套 `capabilities`）。
- 数据目录：`data/movieclaw.db`、`data/.secret_key`（0600）或 `MASTER_KEY`、`cache/`、`uploads/`、`updates/`、`plugins/`、`logs/`；不创建 `data/models`。
- 断言：行数、固定键值、`$argon2id$`/`enc::` 前缀、`plaintext_absent_in_db`（`legacy-plaintext-secret` 等已知明文不得出现）；所有探针后数据库可重复重建。

### 6.2 密钥夹具（`fixtures/secrets_fixtures.json`）

- `master_key = acceptance-master-key-v1`；Fernet 密文统一 `enc::` 前缀，含明文对照用于往返验证；Argon2id 参数 `m=65536,t=3,p=4,len=32`，盐与哈希固定，保证参考/候选登录与解密结果一致。
- 这些是**公开测试夹具**，不得用于任何真实部署；仅用于验证算法/格式兼容。

### 6.3 假外部服务（`fake_upstream.py` + `fixtures/fake_upstream_fixtures.json`）

- 26 条确定性路由覆盖 TMDB 电影/搜索/图片、更新检查、LLM（`/v1/chat/completions` 流式规则排在通用 JSON 规则之前）、站点/推送/元数据等；支持 query 匹配条件（`query_contains`/`query_equals`/`query_present`）与固定响应体/base64。
- 通过环境变量把后端指向假服务：`TMDB_API_BASE_URL=http://127.0.0.1:<port>/3`、`TMDB_IMAGE_BASE_URL=http://127.0.0.1:<port>/t/p`、`UPDATE_API_BASE_URL=http://127.0.0.1:<port>`、插件市场/LLM provider base_url 指向同端口对应路径。
- `--log requests.jsonl` 记录每次请求的方法、路径、query、headers/body；差分测试据此断言外部调用形状一致。
- 假服务只用于验收，不替代真实客户端矩阵；M1 仍需真实 Jellyfin 客户端（Infuse/Swiftfin）验证。

## 7. 差分方法（Python 参考 vs Go 候选）

1. 开发期临时启动 v0.54 Python 参考服务与 Go 候选；各自使用独立的同一份确定性种子库副本，设置相同 `MASTER_KEY`/配置/默认语言，关闭调度器，指向同一个 `fake_upstream.py`。
2. 运行 `differential/diff_harness.py --profile m0|m1|all --report ...`；请求集合在 `smoke_requests.json`，按阶段扩展。命中外部服务的请求用 `--log` 比对上游请求。
3. 归一化在 `normalize_rules.json`：只替换时间、密钥类值、运行期不透明 ID、JWT、URL origin、签名 query 值；保留 null/空串区别；只比较 content-type media type。**禁止**忽略业务字段或结构差异；规则变更需在 PR 说明。
4. 除 HTTP 差分外的纯逻辑域（播放决策、匹配、站点解析、字幕解析、数据序列化）优先把参考实现输出固化为 golden JSON/corpus，Go 表驱动测试直接比对；这比每次跑 Python 更稳定，同时保留差分 harness 作为独立验收。
5. 每阶段硬门槛：m0/m1/扩展 profile 零非预期差异；任何差异必须修复或由协调者批准并记录在 delta/issue，不能默认加归一化规则。

## 8. 4C8G 性能基线标准

详见 `server/acceptance/perf/README.md` 与 `perf/thresholds.json`：

- 环境：4C8G、同机同数据集交替运行 Python 参考与 Go 候选；数据集用 `scripts/perf/seed_library_dataset.py --profile default`（79 库 / 69,798 文件 / 37,363 条目，约 149 MB）；调度器关闭；真实登录。
- 方法：预热 2 轮、测量 30 轮；p50 与 p95（nearest-rank）；主门槛为候选 p95 ≤ 参考 p95 × 1.3，同时受绝对上限约束（NAS 首页 up-next 165/200、collections 130/155、favorites 77/95、libraries 61/78 ms 的 +30% 红线；搜索 274.8/500.2 ms 的 +30% 红线；海报墙/索引 p50 红线 + 暂定 p95）。
- 资源：主进程稳态 RSS ≤ 500 MB、峰值 ≤ 586 MB；容器 cgroup ≤ 800 MB；Next ≤ 200 MB。`perf_gate.py --pid` 采主进程，cgroup/Next 用长稳外部采样；短压测不能替代长稳。
- 报告必须记录环境、数据集、轮数、配置、原始 p50/p95/RSS；暂定 p95（海报墙/索引）需用参考实测值核定后冻结。
- **M6.4 实测已通过**（2026-12-25，UGREEN DXP4800 / Intel N100 4 vCPU / 7,717 MB RAM）：两对交替 `perf_gate.py` 中 Go 候选 8/8 端点通过绝对与相对门槛（p95 为 Python 参考的 0.04×–0.48×），主进程稳态 RSS 110.5/111.4 MB、峰值 231.7/233.6 MB，容器 cgroup `memory.current` 约 112.1 MiB、`memory.peak` 约 234.1 MiB；静态前端由 Go 托管（无 Next 进程）。完整数值与环境说明见 `benchmarks.md` 第 9 节；M6.5 长稳 soak 结果见 `benchmarks.md` 第 10 节。

## 9. 风险、歧义与建议

### 9.1 已登记的歧义（`removed_features.json` `pending_reconciliation`）

| ID | 问题 | 当前测试侧处理 | 需要决定 |
|---|---|---|---|
| AMB-001 | Web/Apple/Android/CLI 仍引用已移除 NER 路由/字段（`/app/update/model/check` 与 `/app/update/model/apply`、`model_tag`、`.mcplugin`/插件依赖） | 契约守护按移除处理；混合测试拆分保留应用更新 | 允许客户端降级/404，还是另立变更范围更新客户端；M0 记录 |
| AMB-002 | 插件包/依赖路由、`/app/plugins/packages` 上传、safe-mode、`data/plugins` 本地目录语义 | 严格移除依赖 retry 路由；上传/safe-mode/market 标记为待对账；相关 Python 运行时测试退役 | `contract-delta.md` 冻结 WASM 包格式/路由/目录/market 描述 |
| AMB-003 | ASR 移除 vs VAD 仍用于字幕同步质量/时间校准 | 移除 `MOVIECLAW_VAD_DIR` 列为待对账；`retranscribe`/ASR 候选/任务字段严格移除 | VAD 去留（能量回退保留？）及对应 env/存储键/测试 |
| AMB-004 | PP-OCR 移除 vs `test_credits.py` 音频/画面混合 | `test_ocr.py`/`test_credits.py` 退役；`test_skip_segments*` 拆分保留音频路径 | 拆分后的音频跳过片头片尾断言清单；PGS Tesseract OCR 保留 |
| AMB-005 | `tests/enrich/test_enrich.py` 黄金语料混有 NER 字段；`site_torrent.attrs` JSON 形状 | 混合文件保留规则断言、退役 NER 断言；不删除表/列 | `attrs` 中 NER 专属键是禁止还是恒空 |
| AMB-006 | 计划写 Jellyfin 79 端点，AST 矩阵为 85 模板/70 路径 | 以 85/70 矩阵冻结并标注口径 | 确认预期计数与 OPTIONS/root 别名统计 |
| AMB-007 | dev M0 `openapi.json` 尚未做 contract-delta（当前含 NER/ASR/插件条目，哈希 `dc322d18334ee750`） | 静态守护预期失败；不冻结哈希 | delta 后重导出再冻结 `--expect-canonical-sha16` |
| AMB-008 | E2E launcher monkeypatch Python 内部（`QUIET_SECONDS`、hwprobe 缓存、ImageProxy host 校验、`_fake_tmdb.py`） | 列为 Go 侧环境/假上游接缝要求 | 定义正式测试用 env/配置接缝（不放生产后门） |

### 9.2 其他风险与限制

- **live 探针未在本分支实跑**：本基线交付时没有可用的种子库/Go 后端；`route_auth_probe.py`、`jellyfin_probe.py`、`seed_db_probe.py` 的 live 路径由 `selftest_acceptance.py` 的合成 HTTP/SQLite stub 覆盖，实际验收需在 M0 PR 上对一次性实例运行。
- **`models` 存储键无独立 live 断言**：目前只在 `removed_features.json`、种子清单和本清单中约束；建议 M0 验收补一条 `GET /api/v1/app/storage` 管理员请求检查（可加入 `route_auth_probe.py` 或独立检查）。
- **只读种子探针无法证明连接级 PRAGMA**：`foreign_keys`/`busy_timeout`/`synchronous`/`cache_size` 需由运行中后端或开发驱动基准验证。
- **鉴权探测发送空 body**：成员白名单内写接口以 404/422 表示鉴权通过，不能替代正向参数校验/业务 API 测试；后续阶段补充按域的正向请求差分。
- **`route_auth_guard` 占位符 warning**：矩阵保留 5 个旧路径占位符（`{douban_id}`、`{row_id}`、`{run_id}`、`{tmdb_id}`、`{token_id}`）已不在当前 spec 中，仅 warning；每次导出后清理以保持矩阵整洁。
- **性能指标来源限制**：海报墙首页/中段/索引的 p95 为暂定值；NAS 延迟是在 v0.43/V1500B 线上测得，4C8G 上需重新获取参考报告做相对比较；长稳 RSS 要独立采样。
- **测试 classify 是静态计数**：`test_inventory.json` 的 `tests` 为 `def test_*` 数量，不含 pytest 参数化展开和类继承；盘点总数会随 `tests/` 变化，需重跑 `build_test_inventory.py`。
- **Python 参考服务可用性**：开发容器可能不具备 v0.54 依赖（本环境系统 Python 也无 pytest/FastAPI/pwdlib/argon2）；差分需在临时参考环境中运行，且参考服务不得进生产镜像。
- **测试资产与开发范围边界**：`server/contracts/*` 与 `docs/rewrite-go/contract-delta.md` 属开发 M0 交付；测试侧仅消费并在其就绪后冻结。契约 delta 未完成时本分支静态总控的失败是预期的。

### 9.3 建议的更好做法

- 在 CI 中把 `run_m0_static.py` 作为独立 job，并增加 `build_test_inventory.py --check` 与 `selftest_acceptance.py`；每个开发 PR 由测试 Bot 对一次性种子库跑 live 探针并贴出报告。
- 种子库生成器与差分请求集应版本化并支持“一键重置 + 固定随机种子/时钟”，避免写接口差分互相污染；扩域时优先增加 golden 语料而不是放宽归一化规则。
- 使 auth/Jellyfin 矩阵从冻结 spec 与路由注册表自动校验（当前脚本已能发现漂移）；每次 spec 导出后清理 `path_dummies` 并更新矩阵，避免手工漏项。
- M0 即冻结 `X-Movieclaw-Spec-Hash` 的计算方式与值，并把 `models` 存储键移除纳入 live 验收脚本。

## 10. M6 验收、长稳 soak 与安全复核

### 10.1 M6.5 长稳 soak（通过）

- 工具：`server/acceptance/soak/`（`prepare_soak.py`、`soak_driver.py`、`fixtures/`，说明见 `soak/README.md`），纯标准库 Python，在 NAS 宿主对一次性容器 `movieclaw-soak`（`ymstu/movieclaw:v1.0.0` 镜像 + 挂载本次构建的 linux/amd64 二进制，端口 7303，pprof 6063）采样主进程 `/proc`、cgroup 与挂载的 DB/WAL/cache 目录。默认数据集为 `seed-ready.db` 副本（79 库 / 69,798 文件 / 37,363 条目），扫描/整理/刮削/转码使用 `/media` 下生成的 tiny 真实 H.264/AAC 媒体；假 TMDB/qBittorrent 上游运行在 NAS 宿主，经 `host.docker.internal` 访问。
- 负载：并发循环覆盖默认数据集读写（管理员/成员）、soak 库扫描/整理/元数据刷新、条目元数据刷新、订阅创建/缺失搜索/删除、qBittorrent 验证与任务、本地软件转码（播放列表/心跳/停止/快速取消）、远程转码 Worker WebSocket 派单/心跳/停止/断连失败检测、签名 WASM 插件上传/批准/设置/事件/死信/重放/启停与周期调度、jobs/push/search SSE 探针。
- 异常路径：转码会话取消后进程组回收、远程 Worker 断连失败、插件超时/失败重试 3 次进入死信并重放（重放失败不重复建死信）/停用后游标不前进、调度器同 key 重叠触发跳过（`internal/scheduler/service_test.go`）、jobs/push SSE 心跳与 1 小时上限（Go 测试覆盖 1 小时；live soak 验证心跳/分帧/结束）、torrent search SSE 心跳/上限（Go 测试覆盖；live 受内置 `mteam` 站点 URL 限制只验证分帧/初始事件/结束）。
- 结果（2026-12-25，30 分钟窗口）：30 分钟窗口实际 1801.16 s、180 个样本、0 失败门槛：预热后 RSS baseline 100.74 MB / steady 72.35 MB / peak 240.91 MB、斜率 -1.079 MB/min、VmHWM 342.85 MB；cgroup `memory.current` 稳态均值 128.34 MB、`memory.peak` 384.66 MB；goroutine 30.88→30.27（peak 83）；fd 30.24→29.64（peak 36）；子进程（ffmpeg/ffprobe/seconv）全程 0、空闲孤儿 0；SQLite WAL max 10.648 MB；transcode 目录稳定 3.716 MB / cache 0 B；65,605 请求 0 错误；17/17 异常路径检查通过；假上游日志 5,684 请求。
- 发现并修复：启动/并发登录时 RSS 瞬时冲高（cgroup 峰值约 1 GB），pprof 堆采样定位为 Argon2id 每次校验分配 64 MiB 块、并发登录叠加；`internal/cryptox/argon2.go` 增加按 `max(1, GOMAXPROCS/4)` 限制并发派生（`TestArgon2ConcurrentVerify`），4 分钟 `short6` 与最终 30 分钟复测通过。另修复 `m4_transcode_ws.go` 错误的 RFC6455 GUID（`Sec-WebSocket-Accept`），并补齐 `m6_soak_test.go` 进程组回收测试。
- 产物：NAS `/volume1/docker/movieclaw-soak/out/final/{soak_report.json,samples.jsonl}`（另存 `short6` 短跑报告）；报告含窗口、环境、负载、逐样本曲线、门槛评估与结论。限制：默认种子库无真实媒体文件，扫描/整理/转码负载使用生成的 tiny 媒体；搜索站点 SSE 心跳与 1 小时上限、调度器同 key 重叠、转码超时/取消异常路径中的长时段部分由 Go 单测覆盖，live soak 覆盖其余异常路径与资源回收。

### 10.2 M6.6 真实 v0.54 切换/回滚与更新/回滚演练（通过）

- 脚本：`server/acceptance/m6_switch_drill.py`、`server/acceptance/m6_update_drill.py`、`server/acceptance/m6_ed25519.py`；用法与安全约束见 `server/acceptance/README.md`，详细结果见 `docs/rewrite-go/upgrade-rollback.md` §2.4/§3.1。`m6_ed25519.py` 已纳入 `selftest_acceptance.py`（RFC 8032 向量与篡改拒绝；当前 selftest 21 项通过）。
- 切换/回滚（38/38 通过）：一次性副本 207,450,112 B（79 库 / 69,798 文件 / 37,363 条目）+ 匹配 `.secret_key`、WAL、Python 旧 Cookie、`enc::` token、旧插件文件/`plugin_data`/`data/models`。验证 Python → Go 健康 `spec_hash=dc322d18334ee750`、`instance_id` 一致、nonce proof 用 Python `host_key` 验签、旧 Cookie 可用、库/设置/登录/`enc::` 解密打码、旧插件路由 404 且文件与数据保留、WAL 行可见；Go → Python 直接回滚后旧 Cookie 与 Go 新 Cookie 均可用、旧插件路由恢复；模拟迁移 `m6future0001` 后 Go 拒绝启动，恢复 `pre-switch.db` 后 Python 正常并记录 `alembic_head_mismatch`。
- 更新/回滚（52/52 通过，约 28.5 s）：一次性容器 + 本地假 GitHub/更新上游（1.0.1 正常、1.0.2 启动失败、1.0.3 篡改签名）。验证基线 1.0.0 → 签名 overlay 1.0.1 应用/退出码 43 重启/overlay 布局与权限/`current` 链接/备份边车；1.0.2 自动标坏 `bad-1.0.2` 并回落 1.0.1；人工 baseline switch 清除链接并保留 overlay 目录；重装后模拟迁移 `m6future0001` 触发 restore 确认、拒绝无确认回滚、停机恢复备份（revision 回到 `c4e8a1d7f293`、状态文件清理、迁移库归档保留 `m6future0001`）、管理员可登录；篡改签名在 check/apply 均拒绝且不安装。NAS 绑定卷 ACL 使容器 `stat` 显示 700，Go 单测断言目录/清单 0755/0644 精确权限与原子替换，演练断言无组/其他写且属主可读。

### 10.3 M6.7 安全复核与供应链

- **密钥**：`.secret_key` 默认 0600，首次创建通过 0600 临时文件 + `os.Link` 原子落位，已有/损坏文件绝不截断覆盖；损坏时启动失败并保留原字节与权限（`TestOpenSecretBoxCreates0600AndNeverOverwrites`、`TestM6AcceptanceSecuritySecretKeyAndUpdateNegatives`、`TestM6AcceptanceSecretKeyFreshCreate0600`）。
- **`enc::` 敏感字段**：GitHub token 落库 `enc::`、API 仅返回 `****abcd`、日志不含明文（`m6_update_test.go`、`m6_acceptance_test.go`）；WASM 插件敏感设置落库 `enc::`、API 回显 `********`（`m5_wasm_plugins_test.go`）；Webhook secret 落库 `enc::`、视图 `secret=null` 且仅回显 `mcwh_...****`（`m5_webhook_test.go`）。
- **更新负向测试**：`m6_acceptance_test.go` 覆盖篡改产物哈希（失败不安装、不创建 `current`、清理 tmp）、tar 符号链接/路径穿越、manifest 版本注入 `../evil`、overlay 权限与原子替换；`m6_update_test.go` 覆盖签名缺失/错误/篡改、runtime 不匹配、镜像前缀、权限、回滚三档、恢复中断与保留清理。
- **路由与契约守护**：11 条 `app.update.*` 全部挂载并移出 allowlist；`/api/v1/app/update/model/check|apply` 与旧插件路由保持 404（`TestM6UpdatePermissionsRemovedModelRoutesAndDevMode`、`httpapi_test.go`）。
- **依赖扫描**：`go run golang.org/x/vuln/cmd/govulncheck@latest ./...` 初扫发现调用链漏洞 **GO-2026-5970**（`golang.org/x/text@v0.34.0` 无限循环，调用点 `internal/httpapi/m1_jellyfin.go` 的 `norm.Form.String`），已升级 `golang.org/x/text@v0.39.0`；因该版本要求 Go ≥ 1.25，`server/go.mod` 提升为 `go 1.25.0`，CI `go-version-file` 与 Dockerfile `golang:1.25-bookworm` 一致，`golangci-lint` 从 v2.1.6 升到 v2.10.0（`.github/workflows/go.yml`）。复扫结果：`No vulnerabilities found`（0 个调用链漏洞；19 个仅模块级/未调用告警）。直接依赖版本固定（chi、modernc sqlite、mattn 仅 bench tag、oapi runtime、x/crypto、x/text、wazero、cron、ulid），seconv 下载 sha256 锁定。
- **镜像最小化与非 root**：运行镜像为 Debian slim + jellyfin-ffmpeg7/seconv/Tesseract/nginx/curl，无 Python/Node/旧插件/模型运行时；当前未设置 `USER`，以 root 启动以写入任意宿主挂载的 `data/` 并访问 `/dev/dri`，记录为已知加固边界（建议宿主侧非特权容器、限制设备/挂载、不要挂载 docker socket），未发现高危项需要立即改变镜像权限模型。
- **门禁**：`make -C server fmt-check vet lint test` 全绿（golangci-lint v2.10.0 0 issues；`internal/httpapi` 含 M6 测试、`internal/imagecontract`、`internal/update`、`internal/cryptox`、`internal/procgroup`、`internal/scheduler` 等全部通过）；`make -C server cross bench-smoke` 通过（linux/amd64+arm64 静态二进制、bench 查询计划正常）。本机无 `.venv`（`contract` 目标需要 Python 参考依赖）且无 Docker daemon（镜像构建/冒烟由 CI job 与 NAS 既有镜像/演练覆盖）；契约文件未改动。
