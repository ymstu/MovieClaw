# MovieClaw Go 重写验收资产（`server/acceptance/`）

本目录是纯 Go 重写（v0.54.0，基线 `main@eef01afc8`）的测试侧验收基线：契约/鉴权/Jellyfin 矩阵守护、确定性种子与假外部服务夹具、Python 参考 vs Go 候选差分 harness、4C8G 性能门槛，以及 M0 静态总控。

所有脚本只用 Python 3 标准库，不依赖 pytest/FastAPI/pip 包；不修改现有 Python 服务端、Web、客户端或 CLI 代码。说明文档见 `docs/rewrite-go/testing.md`。

## 目录

| 路径 | 作用 |
|---|---|
| `run_m0_static.py` | M0 静态总控：契约守护 + 鉴权/Jellyfin 矩阵 + 夹具一致性 + 测试盘点校验 |
| `contract_guard.py` | 冻结 OpenAPI 操作规范、旧路由缺席、移除功能缺席、可选源码 token 扫描、可选基线 delta |
| `route_auth_guard.py` | 验证 47 公开 / 192 成员白名单与规范路由一致，校验 Jellyfin 矩阵自洽 |
| `route_auth_probe.py` | 对运行中的一次性后端做匿名/成员/已移除路由黑盒探测 |
| `jellyfin_probe.py` | Jellyfin 根挂载与 `/emby` 挂载的公开形状、匿名 401、6 种 token 位置、重登吊销 |
| `seed_db_probe.py` | 只读检查种子 SQLite：完整性/WAL/外键/ Alembic head/表索引触发器/行数/哈希与密文前缀/明文扫描 |
| `fake_upstream.py` | 按 `fixtures/fake_upstream_fixtures.json` 启动确定性假外部服务并记录 JSONL 请求日志 |
| `build_test_inventory.py` | 从 `tests/` 生成 `test_inventory.json`（759 文件分类），`--check` 可校验未漂移 |
| `matrices/` | `auth_matrix.json`、`jellyfin_matrix.json`、`removed_features.json` 冻结矩阵 |
| `fixtures/` | `seed_manifest.json`、`secrets_fixtures.json`、`fake_upstream_fixtures.json` |
| `differential/` | `diff_harness.py`、`smoke_requests.json`（m0/m1/m4 profile）、`normalize_rules.json`、`README.md` |
| `m4_e2e_probe.py` | M4 端到端验收（对一次性 acceptance 种子后端实跑播放/合集/分享/存储/drives/reels/转码/媒体关系） |
| `m6_ed25519.py` | M6.6 纯标准库 Ed25519 签名/验签（供更新/切换演练构造签名清单与验证健康 proof） |
| `m6_switch_drill.py` | M6.6 真实 v0.54 数据卷 Python ↔ Go 切换/回滚演练（Docker 宿主机一次性容器） |
| `m6_update_drill.py` | M6.6 应用内 overlay 更新/自动回滚/人工回滚/停机恢复/篡改签名演练 |
| `soak/` | M6.5 长稳 soak 驱动、一次性数据准备与 WASM 插件夹具（见 `soak/README.md`） |
| `perf/` | `perf_gate.py`、`thresholds.json`、`README.md` |
| `selftest_acceptance.py` | 全部脚本的合成自测（不需要运行后端） |

## 静态检查（M0，无需后端）

```bash
# 1) 脚本自测
python3 server/acceptance/selftest_acceptance.py

# 2) 测试盘点和当前 tests/ 一致
python3 server/acceptance/build_test_inventory.py --check

# 3) 契约/矩阵/夹具静态总控
python3 server/acceptance/run_m0_static.py \
  --spec server/contracts/openapi.json \
  --schema server/contracts/schema-baseline.sql \
  --expected-version 0.54.0 \
  --source-dir server \
  --baseline <v0.54.0-exported-openapi.json> \
  --expect-canonical-sha16 <contract-delta 后冻结的规范哈希前16位>
```

说明：

- 契约未完成 `contract-delta` 前，dev 导出的 `openapi.json` 仍含 NER/ASR/Python 插件条目，`contract_guard` 会按预期失败（报告具体残留路由/字段）。这是门槛，不是脚本 bug。
- 规范哈希要等 `contract-delta` 后重新导出再冻结；当前导出（467 paths / 547 ops）的规范 `sort_keys` 紧凑 JSON SHA-256 前缀是 `dc322d18334ee750`。
- `run_m0_static.py` 在未传 `--spec/--schema` 时默认读仓库根目录的 `server/contracts/...`；在测试基线分支可用 `--spec`/`--schema` 指向 dev M0 产物或导出物。
- `route_auth_guard` 的 `path_dummies` 有 5 个旧占位符已不在当前 spec 路径中（`{douban_id}`、`{row_id}`、`{run_id}`、`{tmdb_id}`、`{token_id}`），只产生无害 warning；每次导出后按提示清理即可。

## 运行中后端探测（只在一次性种子库上执行）

**安全约束：** 所有 live 脚本会对路由发真实请求（`route_auth_probe` 对写接口发空 body），只能对按 `fixtures/seed_manifest.json` 生成的一次性数据库/临时 `data/` 运行，绝不能指向生产实例。

```bash
# 假外部服务（可选，回放 TMDB/站点/更新等上游）
python3 server/acceptance/fake_upstream.py --port 18080 --log /tmp/fake-upstream.jsonl

# 种子库只读检查
python3 server/acceptance/seed_db_probe.py \
  --db /path/to/disposable/data/movieclaw.db \
  --manifest server/acceptance/fixtures/seed_manifest.json \
  --schema server/contracts/schema-baseline.sql

# 鉴权矩阵 + 已移除路由 404（需要后端已加载种子库）
python3 server/acceptance/route_auth_probe.py \
  --base-url http://127.0.0.1:18000 \
  --spec server/contracts/openapi.json \
  --removed server/acceptance/matrices/removed_features.json

# Jellyfin 兼容探测（默认探测根挂载和 /emby 两个前缀）
python3 server/acceptance/jellyfin_probe.py \
  --base-url http://127.0.0.1:18000 \
  --matrix server/acceptance/matrices/jellyfin_matrix.json

# M4 端到端验收（临时 acceptance 种子库 + 运行中 Go 后端）
python3 server/acceptance/m4_e2e_probe.py \
  --base-url http://127.0.0.1:18000 \
  --report /tmp/m4-e2e.json
```

默认账号来自 `fixtures/seed_manifest.json`：`admin / s3cret-pass`，成员 `family / family-pass-1`。Cookie 名默认 `movieclaw_session`，可用 `--cookie-name` 覆盖。Jellyfin 登录默认使用 `admin / s3cret-pass`。

## M6.5 长稳 soak 与 M6.6 切换/更新演练

M6.5 soak 的完整 NAS 一次性环境搭建、运行与门槛说明见 `soak/README.md`；脚本只对一次性容器/数据目录运行，禁止指向生产 `movieclaw-go` 或生产数据卷。M6.6 两个演练脚本同样只接受一次性容器名、端口与工作目录，并在结束时清理容器（`--keep` 可保留现场）：

```bash
# Python v0.54 -> Go -> Python 切换/回滚（需要 NAS 上已有一次性 seed-ready.db 与匹配 .secret_key）
python3 server/acceptance/m6_switch_drill.py \
  --work-dir /tmp/m6-switch-work \
  --seed-db /path/to/seed-ready.db \
  --secret-key /path/to/data/.secret_key \
  --go-image ymstu/movieclaw:v1.0.0 \
  --python-image movieclaw/movieclaw:latest \
  --port 7310 --report /tmp/m6-switch.json

# 基线 -> 签名 overlay -> 自动/人工回滚 -> 恢复备份（需要本机构建好的新版本 linux/amd64 二进制）
python3 server/acceptance/m6_update_drill.py \
  --work-dir /tmp/m6-update-work \
  --go-image ymstu/movieclaw:v1.0.0 \
  --good-binary /path/to/movieclaw-1.0.1 \
  --port 7311 --report /tmp/m6-update.json
```

两个脚本在 Docker 宿主机上运行（宿主机需有 `docker`、`sqlite3` 与 Python 3 标准库）；退出码非 0 表示存在失败检查项，JSON 报告含逐项 `checks` 与上游请求路径。M6.6 实测结果与故障边界见 `docs/rewrite-go/upgrade-rollback.md`。

## 限制与未覆盖项

- 本目录不包含种子库生成器；`fixtures/seed_manifest.json` 是种子数据的确定性计划，由开发侧 M0 脚本按 `server/contracts/schema-baseline.sql` 落地。生成后用 `seed_db_probe.py` 验证。
- `seed_db_probe.py` 用只读连接，无法验证连接级 PRAGMA（`foreign_keys`/`busy_timeout`/`synchronous`/`cache_size`）；这部分由运行中后端测试或开发侧驱动基准覆盖，探针只报告观察值。
- `tests/api/test_storage.py` 中 `models` 存储目录键的移除目前只在 `removed_features.json`、文档和清单中约束，尚未有独立 live 检查（见 `testing.md` 的待办）。
- `route_auth_probe.py` 使用空请求体探测写接口，预期大多数是非 2xx 的 4xx（401/403 视为鉴权失败，404 可能来自缺失资源）。只用于鉴权边界和移除路由检查，不能替代正向 API 契约测试。
- live 探测需要真实可运行的后端；M0 静态资产可在无后端环境自测（`selftest_acceptance.py`）。
