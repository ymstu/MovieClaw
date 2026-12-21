# M0 独立验收清单与执行手册（测试 Bot）

基线：`ymstu/MovieClaw` `main@eef01afc8`（v0.54.0）；方案：`plans/movieclaw-go-rewrite-plan.md` §3 M0。
验收对象：开发 Bot 的 M0 PR（`feat/go-m0-contracts-and-base`）冻结 head（记录完整 40 位 SHA，`Tested-head:`）。
本目录脚本独立于开发代码与临时测试基线资产，仅依赖 Python 3 标准库 + Go 工具链；全部在一次性副本/一次性种子库上执行，不碰生产数据。

## 0. 结论口径

- 先给 **通过 / 不通过**，再列阻塞项（B）与提示项（N），每条带命令、输出证据、复现方式。
- 阻断项：任一硬门槛未过即不通过（见下表）。提示项：文档歧义、非 M0 范围遗留。
- 结论发在 PR 评论，首行 `Tested-head: <40 位 SHA>`；发前重取 headRefOid，若 PR 又推新提交则结论作废、重验重发。不 approve、不改文件、不合并。

## 1. 硬门槛清单（对应方案 §3 M0 交付 1–5 与验收行）

| # | 验收项 | 验证方式（独立脚本/命令） | 通过标准 | 阻断 |
|---|--------|---------------------------|----------|------|
| G1 | Go 骨架可编译运行 | `server/acceptance/m0-verify/verify_build.sh <repo>` | `gofmt -l` 空、`go vet ./...`、`go test ./...` 全绿；`go build ./cmd/movieclaw` 成功且 `--help`/启动不 panic | 是 |
| G2 | CGO_ENABLED=0 双架构 | 同上（`make`/脚本构建 `linux/amd64`、`linux/arm64`） | 两次交叉编译成功，`file` 显示 static 二进制，无 cgo 动态依赖；主模块不直接依赖 mattn（基准对比可留在 bench 构建标签/独立 cmd） | 是 |
| G3 | 冻结 OpenAPI 契约与 spec hash | `verify_contracts.py --repo <repo>` | `openapi.json` 字节等于确定性序列化（排序/紧凑/UTF-8）；重算 canonical sha256[:16] 与 `contract-delta.md` 记录一致；operationId/summary/x-cli-* 规则全过；无旧兼容路由 | 是 |
| G4 | 移除功能契约（NER/ASR/PP-OCR/旧插件） | `verify_contracts.py --repo <repo>` + `verify_source_scan.py --repo <repo>` | `docs/rewrite-go/contract-delta.md` 存在并逐条列出移除的 API/表/字段/配置/设置项；spec 中无 `/app/update/model/check|apply`、`model_tag`、`retranscribe`、`ModelUpdateCheckView` 等；schema 无新增移除功能表/列；Go 源码/配置无禁用 token、无占位接口/空实现/feature flag/TODO；旧 `.mcplugin` 上传/依赖安装路由按 contract-delta 决议不注册或明确改为 WASM 语义并记录 | 是 |
| G5 | Schema baseline 与 Alembic 兼容 | `verify_contracts.py --repo <repo>` | `schema-baseline.sql` 回放成功：82 张域表 + FTS 虚表/影子表、8 触发器、222 索引、`alembic_version` 唯一行 `c4e8a1d7f293`；重复回放幂等；种子脚本可生成可打开库；启动能读/校验 `alembic_version`，未知版本拒绝启动（代码+测试证据） | 是 |
| G6 | 密钥与密码兼容（Fernet/enc::、Argon2id） | `verify_live.py --base <go> --repo <repo> --secrets <fixtures>` + 单测证据 | 用 `fixtures/secrets_fixtures.json` 的 Fernet 密文解密为指定明文；新写入带 `enc::` 前缀且 Python `cryptography` 可解；无前缀明文原样返回；损坏密文报错不崩溃；`$argon2id$` 校验通过、错误密码拒绝；`.secret_key` 0600 且派生密钥一致；时间字段 ISO8601 UTC 格式与 Python 一致 | 是 |
| G7 | 兼容探针最小服务 | `verify_live.py --base <go> --repo <repo>` | `/health` 200 且 `spec_hash` 与 `X-Movieclaw-Spec-Hash` 等于 G3 重算值；未登录访问 `/api/v1/libraries` 得 401 + 统一错误信封（`success:false`、`code`、`message`，无 HTML）；管理员/成员用 Argon2 fixture 密码登录成功并种 Cookie，`/api/v1/auth/me` 生效；1 条媒体库只读路径（`GET /api/v1/libraries`）返回冻结 shape；移除路由返回正常 404 且非假响应 | 是 |
| G8 | 与 Python 参考服务差分 | `verify_differential.py --py <py_base> --go <go_base> --repo <repo>`（同种子库、假上游） | 请求矩阵内状态码、JSON 键集合、类型、稳定字段值一致；归一化仅限时间/随机 ID/签名/token；非预期差异 0；预期差异仅出现在 contract-delta 明确列出的移除去向 | 是 |
| G9 | SQLite 驱动基准（modernc vs mattn）与 4C8G 复测 | 审阅基准报告 + `verify_bench.py --report <json/md>` + 在 4C8G（或等规格 cgroup/容器）复跑 | 数据集 3.7 万条目/7 万文件（79 媒体库等计数与 `seed_manifest.perf_dataset` 一致）；首页/海报墙/搜索/Jellyfin `/Items` 在 8 并发下给出 p50/p95/RSS/查询计划两驱动对照；首页 p95 相对 Python 基线（约 200/155/95/78 ms）不劣化；PRAGMA 复现 WAL/busy_timeout=5000/foreign_keys=ON/synchronous=NORMAL/缓存 16–32MB；选型结论与版本固定写入架构文档 | 是 |
| G10 | 文档交付 | 人工审阅 `docs/rewrite-go/` | `architecture.md`（实际包目录、分层、包布局定稿）、WASM 插件协议草案（权限/ABI/市场目录/7 内置插件去向）、升级/回滚方案草稿、`contract-delta.md` 均存在且与代码一致；无占位章节 | 是 |

## 2. 补充检查（提示项，不单独阻断）

- AMB-001~008 歧义是否在 `contract-delta.md`/PR 说明中给出结论并通知小O：Web/Apple/Android/CLI 仍引用 NER 路由/字段的降级方式；旧插件包/依赖路由；VAD 边界；PP-OCR 与 skip-segment 测试拆分；`site_torrent.attrs` NER-only 键；Jellyfin 端点计数（方案 79 vs 盘点 85/70 路径）；spec hash 冻结时机；Go 侧测试用 fake 上游/环境 seam。
- 测试资产盘点分类（`docs/rewrite-go/testing.md`）与 27.7 万行 Python 测试的保留/移植/弃用映射。
- Go 侧 CI 配置：fmt/vet/lint/unit/contract/perf smoke 有实际 job（读 CI 日志确认非空跑）。
- 安全底线：旧 `.secret_key`、更新包 Ed25519 验签、Cookie 属性（HttpOnly/SameSite/过期）与 Python 对照。

## 3. 执行步骤（PR 出现后照做）

1. 取 PR head：`gh pr view <n> -R ymstu/MovieClaw --json headRefOid,headRefName,files`，记下 SHA；在 mktemp 目录或自己的 worktree fetch 该 head，确认工作树干净后再跑（避免测到未提交内容）。
2. 静态门槛：`verify_contracts.py --repo <checkout> --json-out /tmp/m0-contracts.json`、`verify_source_scan.py --repo <checkout> --json-out /tmp/m0-scan.json`。
3. 构建门槛：`verify_build.sh <checkout>`（Go 版本、gofmt/vet/test、`CGO_ENABLED=0` linux/amd64+arm64）。
4. 种子与运行：按 PR 说明生成一次性种子库与 data 目录（`MASTER_KEY=acceptance-master-key-v1` 或 `.secret_key`），启动 Go 探针服务（仅本机回环，临时端口/数据目录），跑 `verify_live.py`。
5. 差分：同一种子库分别起 Python 参考（临时 venv，不进镜像）与 Go 探针，跑 `verify_differential.py`；归一化差异逐条归类。
6. 基准：核对基准报告与脚本参数，申请/使用 4C8G 规格环境复跑至少首页+Jellyfin `/Items`，对比报告数值；无 4C8G 环境时以 cgroup/容器限制 4 CPU/8G 并在结论注明。
7. 汇总：按 §0 发 PR 评论并回报小O；若失败，回滚/关闭临时服务与进程，保留日志路径。

## 4. 本地资产索引

- `server/acceptance/m0-verify/verify_contracts.py`：spec 确定性/hash/移除项/契约守卫/schema baseline 回放（独立实现）。
- `server/acceptance/m0-verify/verify_source_scan.py`：Go 源码/配置禁用 token、占位实现、隐藏开关扫描。
- `server/acceptance/m0-verify/verify_build.sh`：fmt/vet/test/交叉静态构建。
- `server/acceptance/m0-verify/verify_live.py`：黑盒探针（health/spec hash/登录/错误信封/Consent/移除 404/Fernet·Argon2 fixture）。
- `server/acceptance/m0-verify/verify_differential.py`：Python vs Go 同种子库请求矩阵差分。
- `server/acceptance/m0-verify/verify_bench.py`：基准报告完整性与基线对比检查。
- 临时基线 worker 的 `server/acceptance/` 通用资产（`contract_guard.py`、`route_auth_guard.py`、`route_auth_probe.py`、`jellyfin_probe.py`、`fake_upstream.py`、`matrices/`、`fixtures/`）在合入后用于第二轮全量矩阵探测；本项目录的脚本不依赖它们即可独立运行。
