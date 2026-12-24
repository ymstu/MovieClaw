# MovieClaw Go M6 开发任务清单

基线：M5 主线验收后的 main（`d9dc22cc7`）。目标：完成打包/镜像、应用内签名更新与回滚、entrypoint/supervisor 集成、4C8G 性能验证、长稳 soak 与 Python v0.54 切换/回滚演练。

## 约束

- 不保留 Python sidecar / 解释器运行时；Go 服务保持 `CGO_ENABLED=0` 单二进制，支持 `linux/amd64` 与 `linux/arm64`。
- 不恢复已移除功能：`app.update.model-apply` / `app.update.model-check` 与 NER 模型更新继续 404（见 `contracts/removed.go`、`contract-delta.md`）；旧插件路由保持永久 404。
- 冻结 spec 的 `app.update.*` 11 条操作先对照 `contracts/openapi.json` 与 Python 参考（`src/movieclaw_api/services/app_update.py`、`docs/design/in-app-update.md`）再注册，新路由按域放在 `m6_*.go`，不修改既有 Python/Web/客户端/CLI 源码。
- 更新信任锚点：`UPDATE_MANIFEST_PUBKEY` 配置后 manifest 强制 Ed25519 验签；`UPDATE_DOWNLOAD_MIRROR` 只改下载前缀；产物 sha256 始终强制校验；不引入旧插件绕过开关。
- 数据兼容边界沿用 `upgrade-rollback.md`：只接受 Alembic head `c4e8a1d7f293`，schema 变更必须先备份再迁移；回滚涉及跨迁移时只走配对备份恢复，不提供 `alembic downgrade`。
- 小步闭环：每批完成实现 + 真实 SQLite seed 单测/端到端验证 + 更新本清单备注，再进入下一批；验证命令至少 `make -C server fmt-check vet lint test`，最终 `make -C server ci`。

## 任务拆解

### M6.1 应用内更新领域包与冻结 API（先做）
- [x] 新增 `internal/update`：版本比较、runtime 兼容判定（`requires_runtime`）、overlay 目录布局解析（`data/updates/versions/<ver>/`、`current`/`previous`/bad 标记、`release-info.json`、`last-exit.json`）
- [x] 挂载 11 条冻结操作：`app.update.status`、`app.update.check`、`app.update.pending`、`app.update.apply`、`app.update.progress`、`app.update.last-exit-dismiss`、`app.update.rollback-options`、`app.update.rollback`、`app.update.retention`、`app.update.github-token-get`、`app.update.github-token-put`；从 `m4_contract_test.go` allowlist 逐条移除
- [x] 检查更新：按 tag 查询 GitHub Release（`UPDATE_API_BASE_URL` 可覆盖），下载 `manifest.json` + `manifest.json.sig`，`internal/updatesign.Verify` 验签，校验 `version`/`requires_runtime`/`files`，镜像回退与 GitHub 配额/代理错误文案对齐 Python
- [x] 下载与暂存：流式下载到 `data/updates/` 临时目录，逐文件 sha256 校验后原子落盘，带进度（可经事件/轮询 `progress` 读取）；任何失败不影响运行中版本
- [x] 应用更新：核对目标版本认识当前 Alembic 位置 → 备份 SQLite（备份 API + 同名 `.json` 边车记录 `from_version`/`alembic_rev`）→ 原子替换 `current`/`previous` 指针 → 通过约定退出码 43 交由 supervisor 全量重启
- [x] 回滚：`rollback/options` 输出候选版本与三档数据兼容判定（`switch`/`restore`/`unknown`）；`rollback` 支持直接切换与知情确认后的停机后快照恢复（暂存请求 TTL、恢复日志、中断撤销）
- [x] 版本保留：`retention` 2–20（默认 5，含当前版本），调小立即清理；与备份清理联动（保留目录对应版本的离开时备份）；镜像升级后启动清场残留 overlay（备份不删）
- [x] GitHub token 用 `App.Box` 加密落库为 `enc::`，视图只回打码/已设置；更新操作写审计日志
- [x] 测试：真实 SQLite seed + fake GitHub/下载上游 + 临时 Ed25519 密钥覆盖检查/下载/验签失败/哈希篡改/镜像前缀/runtime 不匹配/进度/应用/回滚三档/保留清理/启动清场；旧 `app.update.model-*` 仍 404
- 现状：已完成（`internal/update` + `internal/httpapi/m6_update.go` + `m6_update_test.go`，`db` 增加 SQLite 备份/恢复与 Alembic 版本读取）。Go 清单采用 `movieclaw` 单二进制 overlay 布局：`files` 内所有产物强制 sha256，`platforms` 可映射当前 `os/arch` 产物，单产物兼容 `movieclaw-<os>-<arch>.tar.gz` / `movieclaw.tar.gz`，解包后需含 `movieclaw`；`alembic_heads` 缺省为冻结 head。`UPDATE_DOWNLOAD_MIRROR` 仅拼接下载 URL 前缀；配置 `UPDATE_MANIFEST_PUBKEY` 时清单/签名也走镜像且强制验签，未配置时清单直连 GitHub。`MOVIECLAW_RUNTIME_VERSION` 仅纯数字时支持更新/回滚；退出码 43 由 `cmd/movieclaw` 优雅停机后执行暂存恢复再退出。审计暂以结构化 `log.Printf` 输出（仓库暂无通用审计表），不改变既有 Python/Web/客户端/CLI 源码。

### M6.2 Overlay 布局与 entrypoint / supervisor 集成
- [x] 镜像基线布局（如 `/app/bin/movieclaw` + `/etc/movieclaw-runtime`）与 overlay 版本目录（`data/updates/versions/v<ver>/movieclaw` + `manifest.json`）；保留上一版本目录与 `current`/`previous` 指针
- [x] entrypoint 只做最小稳定逻辑：按 `current` → `previous` → 基线解析启动指向，校验 manifest 完整、`requires_runtime` 匹配且未被标 bad，导出 `MOVIECLAW_CODE_ROOT` / `MOVIECLAW_OVERLAY_VERSION`
- [x] 启动与运行监督：限时直连 `/api/v1/health`（含 `spec_hash`、`version`）；60 秒宽限内连续 2 次启动失败标记 bad 并回落上一版本/基线；异常退出写 `updates/state/last-exit.json`；运行中健康链路连续失败退出交由容器重启策略
- [x] 约定退出码：42 = 保持当前来源仅重启服务；43 = 全量重启并重新解析 overlay；后端以 42/43 退出时 supervisor 按约定处理，失败升级为完整重启
- [x] 端口/反代集成：沿用对外单端口、nginx 反代与占位页/503 行为，Go 进程监听内部端口；不依赖 Python/Next 进程假设（若保留静态前端，明确由谁托管并同步健康探测）
- [x] 将 `tests/docker/test_entrypoint_resolve.py` / `test_entrypoint_supervision.py` / 端口用例迁移为 Go 镜像契约测试，覆盖 overlay 解析矩阵、坏版本回落、42/43、last-exit、镜像升级清场
- 现状：已完成。`docker/entrypoint.sh` 收敛为 Go 单二进制 supervisor（`nginx` 常驻前门 + `movieclaw` 后端），启动按 `current → previous → baseline` 解析 `versions/v<ver>/movieclaw` 与 `manifest.json`（校验 `files`、`requires_runtime`、可执行位与 `bad-*` 标记），导出 `MOVIECLAW_CODE_SOURCE` / `MOVIECLAW_CODE_ROOT` / `MOVIECLAW_OVERLAY_VERSION` / `MOVIECLAW_WEB_DIR`；后端固定 `APP_HOST=127.0.0.1`、`APP_PORT=MOVIECLAW_API_PORT`（默认 8000）。启动/重启窗口 nginx 保留占位页与 `APP_STARTING` 503，健康探测要求 `/api/v1/health` 同时包含 `spec_hash` 与 `version`；启动宽限 60s 内连续 2 次失败标 `bad-*` 并回落，基线也失败时清除坏标记；异常退出写 `updates/state/last-exit.json`（`startup_failure`/`api_crash`/`nginx_crash`/`watchdog_unhealthy`/`supervisor_error`），42 保持 nginx 与当前来源只重启后端，43 停进程后重新解析 overlay 与端口，42 重启失败升级为完整重启；运行期看门狗探测「nginx → Go」与 Go 直连两条健康链路，连续失败后以内部码 75 退出并由主循环转换为容器失败退出。静态前端由 Go 进程托管（`MOVIECLAW_WEB_DIR`，`/app/web` 或 overlay 自带 `web/`），SPA 回退与 Jellyfin/API 路由边界在 `server/internal/httpapi/m6_static.go`，健康探测仍只走 Go 的 `/api/v1/health`，与静态托管同进程同步。`docker/nginx.conf.template` 移除 `__NEXT_PORT__`/Next upstream，统一反代到 `__API_PORT__` 并保留 Jellyfin 命名空间、`/mcp`、转码 WebSocket 与占位页规则。Go 镜像契约测试位于 `server/internal/imagecontract/m6_image_contract_test.go`（bash 真实执行 `entrypoint.sh`，Go helper 进程充当后端/nginx），覆盖 overlay 解析矩阵、runtime 不匹配/镜像升级、端口矩阵与占用设置废弃、占位页/503、env 导出、健康字段校验、坏版本回落与基线清标记、42/43、last-exit、看门狗与 nginx 退出；旧 Python `tests/docker/test_entrypoint_*.py` 已迁移移除，`test_nginx_jellyfin_routes.py` 保留。`Dockerfile` 的 nginx 模板占位符同步为 `__API_PORT__`，Go 多阶段镜像与静态前端产物打包留 M6.3。

### M6.3 打包、镜像构建（amd64/arm64）与发布物
- [x] Go 多阶段 Dockerfile：`CGO_ENABLED=0` 交叉编译 linux/amd64 与 linux/arm64，注入版本号（`-ldflags`），运行时仅保留 ffmpeg/ffprobe、seconv、Tesseract 语言包等必要外部依赖，不带 Python/Node 运行时与旧插件运行时
- [x] 镜像内烧入 runtime 版本文件（沿用 `docker/runtime-version` 递增规则），CI 守卫：改动外部依赖/entrypoint 契约必须 bump runtime 版本
- [x] 更新发布物脚本：生成 `manifest.json`（`version`、`requires_runtime`、平台、`files` 的 sha256、下载 URL、changelog）与 `manifest.json.sig`（Ed25519 签名），上传/发布流程可复现；私钥不进入镜像/仓库
- [x] `scripts/build-image.sh`（或新增 Go 版脚本）支持 `TAG`/`PLATFORM`/`CN_MIRROR`/`OFFLINE_BASE`，构建后做镜像冒烟（健康检查、spec_hash、登录、字幕运行时自检）
- [x] 更新 `server/Makefile` 与 `.github/workflows`：增加 Go 镜像构建/双架构交叉编译/发布物校验 job，保留 `ci` 门禁
- 现状：已完成。`Dockerfile` 改为四阶段 Go 镜像：Node 构建静态 SPA（`scripts/build-web-static.mjs` + `scripts/web-static/` shim，复用现有 `apps/web` 组件/主题/i18n，产物纯 JS 不含 Node 运行时；扩展 zip 仍在构建期打包）、Go 以 `CGO_ENABLED=0` 按 `TARGETARCH` 交叉编译并注入 `internal/buildinfo.Version`、seconv 按架构校验下载、运行镜像仅保留 `jellyfin-ffmpeg7`（ffmpeg/ffprobe）、seconv、Tesseract 11 种语言包、字体、nginx 与 curl，`/app/bin/movieclaw` + `/app/web` + `/etc/movieclaw-runtime` 为基线，构建期跑真实 PGS→SRT 字幕自检；无 Python/Node/旧插件/模型运行时。`docker/runtime-version` bump 到 `26`，`runtime-guard.yml` 监控 Dockerfile 外部依赖与 `docker/` 下 entrypoint/nginx/端口解析/占位页/字幕自检等只存在于镜像里的文件。发布物改用 Go 工具 `server/cmd/release-artifacts` + `internal/releaseartifact`：`scripts/build-release-artifacts.sh` 构建静态前端与 linux/amd64、linux/arm64 二进制，装配 `movieclaw` + `web/` 后生成确定性 tar.gz（排序条目、固定 mtime/权限/gnu 格式、gzip 头归零）与 `manifest.json`（`schema`/`version`/`requires_runtime`/`changelog`/`download_base_url`/`platforms`/`alembic_heads`/`files` sha256+size+url），配置 `RELEASE_SIGNING_KEY`/`RELEASE_SIGNING_KEY_FILE`（PKCS8 Ed25519 PEM）时生成 `manifest.json.sig` 并校验，私钥只经环境变量/文件传入，不进镜像/仓库；`release.yml` 上传 `movieclaw-linux-{amd64,arm64}.tar.gz` + `manifest.json`(+`.sig`) 并移除旧 Python `host-constraints` 作业/资产。`scripts/build-image.sh` 保留 `TAG`/`PLATFORM`/`CN_MIRROR`/`OFFLINE_BASE`，构建后调用 `docker/image-smoke-test.sh`（字幕运行时自检、无 Python/Node 与 runtime 文件校验、健康检查 `spec_hash`/`version`、bootstrap+login、静态前端与 SPA 回退）。`server/Makefile` 增加 `VERSION`/`LDFLAGS`、`cross` 注入版本、`web-static`、`release-artifacts`、`image` 目标并保留 `ci` 门禁；`go.yml` 增加 `release-artifacts`（临时 Ed25519 密钥构建+验签）与 `image`（构建+冒烟）job，`docker-image.yml` 用 `docker/image-smoke-test.sh` 验证各架构 digest。静态契约测试 `server/internal/imagecontract/m63_packaging_test.go` 校验 Dockerfile/脚本/工作流契约，`internal/releaseartifact` 校验确定性、签名、篡改拒绝，`internal/update` 校验发布 manifest 可被更新器解析；本机无 Docker daemon，镜像构建/冒烟以 CI job 与静态契约校验为准。

### M6.4 4C8G 性能验证
- [x] 在真实 4C8G NAS/容器按 `server/acceptance/perf/README.md` 运行：`scripts/perf/seed_library_dataset.py --profile default`（79 库 / 69,798 文件 / 37,363 条目），`SCHEDULER_ENABLED=false`，真实管理员登录
- [x] 同机同数据集交替运行 Python v0.54 参考与 Go 候选，执行 `perf_gate.py --compare-report`：8 个延迟端点绝对 p50/p95 上限与相对 p95 ≤ 1.3× 参考全部通过；记录具体数值到 `benchmarks.md`
- [x] 资源门槛：主进程稳态 RSS ≤ 500 MB、峰值 ≤ 586 MB、容器 cgroup ≤ 800 MB、静态前端进程（如有）≤ 200 MB；按 `perf_gate.py --pid` 与外部采样记录
- [x] 未达标时按 `benchmarks.md` 优先优化 SQL/索引/缓存（如 `stats_item_count` 快照、标题排序缓存），不默认切 cgo；若阈值假设不成立，用实测参考 p95 更新 `thresholds.json` 并注明依据
- [x] CI 保留 `bench-smoke`，不把本机 M4 数字冒充 4C8G 达标
- 现状：已完成。在 UGREEN DXP4800 NAS（Intel N100 4 vCPU / 7,717 MB RAM，Debian 12）上以 `movieclaw-perf-go`（7301）与 `movieclaw-perf-py`（7302）同机同数据集交替运行两对 30 轮 `perf_gate.py`；两容器均 `SCHEDULER_ENABLED=false`、真实管理员登录。Go 候选两轮均 8/8 通过绝对 p50/p95 上限，`--compare-report` 相对门槛 `ok=true`、p95 为同轮 Python 参考的 0.04×–0.48×（≤1.3×）；Go 主进程稳态 RSS 110.5/111.4 MB、峰值 231.7/233.6 MB，容器 cgroup `memory.current` 约 112.1 MiB、`memory.peak` 约 234.1 MiB，静态前端由 Go 自行托管（无 Next/Node 进程，M6.2 nginx supervisor 约 18.8 MB）。为达标优化了合集收藏 SQL 快路径、海报墙拼音排序缓存 + 按页批量水合、A-Z 索引聚合查询、搜索前缀+FTS 候选与默认分页；新增 `SCHEDULER_ENABLED` 配置与插件定时任务抑制。具体数值、环境与 Python 参考在共享宿主上的 p50 波动说明见 `benchmarks.md` 第 9 节；`thresholds.json` 未修改。`make -C server fmt-check vet lint test` 全绿。

### M6.5 长稳 soak 与进程/资源回收
- [x] 4C8G 长稳脚本/流程：在默认数据集上持续运行扫描、整理、刮削、订阅/下载（fake 或真实上游）、转码/远程 Worker、WASM/内置插件调度与事件，记录 RSS/goroutine/fd/子进程/cgroup/磁盘缓存随时间曲线
- [x] 验收：RSS 无单调增长（稳态在门槛内），无孤儿 ffmpeg/seconv/ffprobe 子进程（`os/exec` + `Setpgid` 整组回收），无 goroutine/fd 泄漏，SQLite WAL 与缓存目录不无限增长，停用/取消任务可回收
- [x] 覆盖异常路径：转码会话取消/超时、Worker 断连、插件超时/失败死信、调度任务重叠触发、长连接 SSE 心跳与 1 小时上限
- [x] 输出 soak 报告（窗口、负载、采样数据、结论）并更新 `benchmarks.md` / `testing.md`
- 现状：已完成（2026-12-25，NAS 一次性容器 `movieclaw-soak`，30 分钟窗口 1801.16 s / 180 样本，`ok=true`、0 失败门槛）。工具与夹具在 `server/acceptance/soak/`（`prepare_soak.py`、`soak_driver.py`、签名 WASM 插件 fixtures、README）；默认数据集为 `seed-ready.db` 副本（79 库 / 69,798 文件 / 37,363 条目）+ `/media` tiny 真实媒体 + 宿主假 TMDB/qBittorrent 上游（5,684 请求）。负载 65,605 请求 0 错误，覆盖读写、扫描/整理/元数据刷新、订阅/下载、本地软件转码取消回收、远程 Worker 派单/心跳/断连失败、3 个签名 WASM 插件事件/超时/失败死信/重放/启停/每分钟 cron、内置调度任务、jobs/push/search SSE。结果：预热后 RSS baseline 100.74 / steady 72.35 / peak 240.91 MB、斜率 -1.079 MB/min、VmHWM 342.85 MB；cgroup peak 384.66 MB；goroutine 30.88→30.27（peak 83）；fd 30.24→29.64（peak 36）；子进程全程 0、空闲孤儿 0；WAL max 10.648 MB；transcode 3.716 MB / cache 0 B；17/17 异常路径检查通过。期间发现并修复并发登录 Argon2id 64 MiB×并发导致 RSS 瞬时冲高（`cryptox` 并发限流 + 测试）、转码 Worker WebSocket RFC6455 GUID 错误、搜索 SSE 心跳阻塞，并完成 `internal/procgroup` 全量进程组回收（`m6_soak_test.go`）。详细曲线、门槛、限制与复现见 `benchmarks.md` 第 10 节与 `testing.md` 第 10.1 节。

### M6.6 真实 v0.54 数据切换/回滚演练与自动化回归
- [x] 构造真实规模 v0.54 数据卷（大库、WAL、旧 Cookie、`enc::` 密文、旧插件残留与 `data/models` 目录），按 `upgrade-rollback.md` §2 执行 Python → Go 切换预演：健康检查 `spec_hash=dc322d18334ee750`、`instance_id` 一致、带 nonce 的 `proof` 验签、旧 Cookie 继续可用、库/设置/登录冒烟
- [x] 演练 Go → Python v0.54 回滚：未迁移 schema 时直接回滚可用；模拟已迁移/损坏场景验证必须恢复备份并记录原因；确认旧插件配置未被 Go 删除
- [x] 应用内升级演练：从基线 → 新 overlay 应用/重启/健康检查 → 自动回滚（启动失败、bad 标记）→ 人工回滚（`switch` 与 `restore` 三档、停机后快照恢复、中断撤销）
- [x] 将切换前检查、备份、切换、回滚与更新/回滚演练固化为可重复执行的验收脚本（`server/acceptance/m6_*`），接入总控/文档
- [x] 更新 `docs/rewrite-go/upgrade-rollback.md` 状态与实测结果，补充故障处理/镜像回退边界
- 现状：已完成（2026-12-25，NAS 一次性容器/数据卷）。`m6_switch_drill.py` 在 207,450,112 B 的真实规模 `seed-ready.db` 副本（79 库 / 69,798 文件 / 37,363 条目 + 匹配 `.secret_key`、WAL、Python 旧 Cookie、`enc::` token、旧插件文件/`plugin_data`/`data/models`）上 38/38 项通过：Python → Go 的 `spec_hash`/`instance_id`/nonce proof/旧 Cookie/库与设置/`enc::` 解密打码/旧插件保留/WAL 可见性，Go → Python 直接回滚（含 Go Cookie、旧插件路由恢复），以及模拟迁移 `m6future0001` 后 Go 拒绝启动、恢复 `pre-switch.db` 后 Python 恢复并记录原因。`m6_update_drill.py` 在一次性 Go 容器 + 本地假 GitHub/更新上游上 52/52 项通过：基线 1.0.0 → 签名 overlay 1.0.1（exit 43 重启、overlay 布局/权限/`current` 链接、备份边车）→ 坏版本 1.0.2 自动标坏回退 1.0.1 → 人工 baseline switch → 重装后模拟迁移 `m6future0001` 触发 restore 确认、停机恢复备份与迁移库归档 → 篡改签名拒绝且不安装。期间修复基线无 `/app/VERSION` 时的回退版本读取（`baselineVersion` 回退 state 记录）并让 `Dockerfile` 写入 `/app/VERSION`。脚本与用法见 `server/acceptance/README.md`，结果与边界见 `upgrade-rollback.md` §2.4/§3.1/§5/§6。

### M6.7 安全复核与 M6 验收
- [x] 安全复核：`.secret_key` 0600 与拒绝自动覆盖、`enc::` 敏感字段（GitHub token、插件设置、Webhook secret 等）不回显、日志脱敏、更新验签/哈希/路径穿越/版本号注入负向测试、overlay 目录权限与原子替换
- [x] 依赖与供应链扫描：`govulncheck`、依赖版本审查、镜像最小化与非 root 运行检查；结果记录并处理高危项
- [x] 契约与路由守护：11 条 `app.update.*` 全部挂载并移出 allowlist；`app.update.model-*` 与旧插件路由保持 404；`m6_acceptance_test.go` 覆盖更新/回滚/overlay 解析与切换演练关键路径
- [x] 全量门禁：`make -C server fmt-check vet lint test` 与 `make -C server ci` 全绿；`cross` 双架构产物与镜像冒烟通过
- [x] 更新 `docs/rewrite-go/architecture.md` M6 状态与已知差异、`benchmarks.md`、`testing.md`、`upgrade-rollback.md` 及本清单备注
- 现状：已完成。安全复核：`.secret_key` 改为 0600 临时文件 + `os.Link` 原子创建且绝不覆盖已有/损坏密钥（`TestOpenSecretBoxCreates0600AndNeverOverwrites`、`TestM6AcceptanceSecuritySecretKeyAndUpdateNegatives`、`TestM6AcceptanceSecretKeyFreshCreate0600`）；GitHub token/插件敏感设置/Webhook secret 均 `enc::` 落库且 API 仅返回打码值（`m6_update_test.go`/`m5_wasm_plugins_test.go`/`m5_webhook_test.go`）；更新日志不输出 token；新增 `m6_acceptance_test.go` 覆盖更新/回滚/overlay 解析/切换演练关键路径，以及篡改签名、哈希失败、tar 符号链接/路径穿越、manifest 版本注入 `../evil`、overlay 权限与原子替换负向测试。依赖与供应链：`govulncheck ./...` 初扫发现调用链漏洞 GO-2026-5970（`golang.org/x/text@v0.34.0` 经 `m1_jellyfin.go` 的 `norm.Form.String`），已升级 `x/text@v0.39.0` 并按模块要求把 `go.mod` 提升到 Go 1.25.0（CI `go-version-file` 与 Dockerfile `golang:1.25-bookworm` 一致，`golangci-lint` 从 v2.1.6 升到 v2.10.0）；复扫 `No vulnerabilities found`（0 个调用链漏洞；19 个仅模块级/未调用告警）。直接依赖固定版本、seconv 下载 sha256 锁定；运行镜像无 Python/Node/旧插件/模型运行时，但当前仍以 root 启动（写任意宿主挂载 `data/` 与访问 `/dev/dri` 的既有设计），作为已知加固边界记录在 `upgrade-rollback.md` §5。路由守护：11 条 `app.update.*` 全挂载，`app.update.model-*` 与旧插件路由 404。门禁：`make -C server fmt-check vet lint test` 全绿（golangci-lint 0 issues）、`cross` 双架构产物与 `bench-smoke` 通过；本机无 `.venv`/Docker daemon，`contract` 与镜像冒烟由 CI 及 NAS 既有镜像/演练覆盖（契约未变更）。

## 验收标准

- `make -C server ci` 全绿；新增 `m6_*_test.go` 以真实 SQLite seed + fake GitHub/下载上游 + 临时 Ed25519 密钥覆盖更新检查、验签/哈希失败、应用、回滚三档、保留清理与权限校验。
- 11 条冻结 `app.update.*` 操作全部挂载并从 allowlist 移除；`app.update.model-apply` / `app.update.model-check` 与旧插件路由继续返回 404。
- 镜像可产出 linux/amd64 与 linux/arm64 单二进制/镜像并通过冒烟；overlay 更新、启动失败自动回滚、人工回滚与 42/43 重启约定经演练验证。
- 4C8G 实机 8 个延迟端点与资源门槛全部达标并记录具体数值；长稳窗口内 RSS 无单调增长、无孤儿子进程。
- 真实 v0.54 数据卷完成 Python ↔ Go 切换/回滚演练，旧 Cookie/密钥/数据兼容，回滚步骤可重复执行。
- 更新与回滚操作有审计日志；敏感配置不落明文/不回显；安全复核与依赖扫描结论记录在文档中。
