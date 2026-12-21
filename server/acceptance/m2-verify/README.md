# M2 独立验收资产（`server/acceptance/m2-verify/`）

本目录是 MovieClaw Go 重写 **M2（媒体库写入与后台体系）** 的独立验收脚本与说明。脚本只用 Python 3 标准库（外加 Go 工具链与 `gh`/`git`），不导入 Go 或 Python 服务实现代码；**只允许对一次性种子库/一次性数据目录运行**，禁止指向生产实例。

M2 范围：媒体库写入（库配置、扫描识别、待识别队列、整理移动、探测、刮削、NFO、回收站/删除、元数据刷新/重识别）+ 后台体系（持久化 job 队列、调度器、SSE `/api/v1/jobs/stream`、取消/重试/dismiss、优雅停机与崩溃恢复）+ M1 延后的成员写操作。

冻结基线：`server/contracts/openapi.json`（467 paths / 547 ops，规范哈希前 16 位 `dc322d18334ee750`，`info.version=0.54.0`）；schema baseline Alembic head `c4e8a1d7f293`（82 域表 / 8 触发器）。NER/ASR/PP-OCR、旧 `.mcplugin`、转码/HLS、Jellyfin 11 保护路由与远程 Worker 仍不在 M2；未实现路由不得注册或返回占位 200。

## 1. 资产索引
| 文件 | 门禁 | 作用 |
|---|---|---|
| `common.py` | 共用 | 复用 `m1-verify/common.py`，追加 M2 请求、job 轮询、SSE 客户端 |
| `declared_endpoints.json` | G1 | M2 模板：61 required、54 declared_optional、14 out_of_m2_goals |
| `prepare_fixture.py` | 夹具 | 只改一次性 DB 副本与 media 目录：重置库根路径/统计、生成媒体树、回收站 3 行、种子失败 job 与远未来排队 job |
| `bin/ffprobe` | 夹具 | 确定性 ffprobe 替身；`M2_FFPROBE_LOG` 记 JSONL，`M2_FFPROBE_DELAY` 延迟；strm 与 junk 确定性失败；返回固定流/章节/关键帧 |
| `fixtures/fake_upstream_m2.json` | 夹具 | 28 条伪上游路由：TMDB 300/301/200、搜索、图片 `/t/p`、GitHub/LLM/下载器占位 |
| `verify_scope.py` | G1 | 冻结 spec/schema/矩阵/声明/PR body 路由/git 改动范围/源码扫描 |
| `verify_source_scan.py` | G1 | `server/` 源码移除功能/占位/隐藏开关扫描 |
| `verify_build.sh` | G1 | gofmt、vet、test、native 与 `CGO_ENABLED=0` linux amd64/arm64 构建 |
| `verify_ci.py` | G2 | 固定 head 的 `go.yml` 6 个 job 真实执行与日志 |
| `verify_library_writes.py` | G4/G6/G7 | live：库配置、扫描识别与队列、探测/刮削/NFO/刷新/重识别、整理、回收站、删除 |
| `verify_jobs.py` | G3/G5 | live：jobs 鉴权、健康/列表/详情/事件/wait、dismiss/retry/cancel/去重、调度任务 GET/PUT 与持久化、可选真实执行 |
| `verify_sse.py` | G3/G5 | live：SSE 鉴权、响应头、ready、实时事件、Last-Event-ID 与 after 重放、断开健康、可选心跳 |
| `verify_restart.py` | G8 | live：SIGTERM 优雅停机（paused 事件回队、重启同 job 成功、调度设置保留）与 SIGKILL 租约恢复（recovered 事件、不耗 attempt） |
| `verify_differential_m2.py` + `m2_requests.json` | G9 | 参考 vs 候选差分：baseline 恒选、required/声明选择、库与 scrape 写流、可选上游日志对比 |
| `m1_regression_manifest.json` | G10 | M1 回归清单：M1 模板 required + M2 新增 `GET /api/v1/jobs`、`/jobs/stream` |
| `README.md` | — | 本文件 |

## 2. 门禁映射（G1–G13）

| 门禁 | 内容 | 通过标准 | 产出证据 |
|---|---|---|---|
| G1 范围/契约/源码/构建 | 冻结 spec/schema 不变；声明与实现范围一致；无移除功能/占位/开关；PR 不改既有 Python/Web/客户端/CLI/契约/测试资产；构建单测通过 | `verify_scope.py`、`verify_source_scan.py`、`verify_build.sh` 退出 0 | `scope.json`、`source-scan.json`、`build.log` |
| G2 Go CI | 固定 head 的 `go.yml` 6 个 job 全部成功且真实执行 | `verify_ci.py` 退出 0 | `ci.json` |
| G3 鉴权/成员写操作 | jobs/scheduler/SSE 仅管理员；错误信封/安全头/spec hash；M1 延后成员写操作可用 | `verify_jobs.py`、`verify_sse.py` 鉴权项 + M1 `verify_auth.py` 回归通过 | `jobs.json`、`sse.json`、`m1-auth.json` |
| G4 库配置与扫描/识别 | 库列表/创建校验（相对路径/重复名 409）/更新/默认/显示顺序/删除；扫描成功与统计、隐藏跳过、TV strm、待识别队列认领/忽略/标记花絮、搜索 | `verify_library_writes.py` G4 项全部通过 | `library-writes.json` |
| G5 后台任务/队列/调度/SSE | job 列表/筛选/健康/详情/事件/wait/dismiss/retry/cancel/去重；调度任务默认种子、PUT 校验与持久化、可选真实执行；SSE ready/实时/重放/心跳 | `verify_jobs.py`、`verify_sse.py` 退出 0 | `jobs.json`、`sse.json` |
| G6 探测/刮削/元数据/NFO/重识别 | ffprobe 规格与日志、伪上游请求与配置语言、NFO 吸收/回写、scrape 配置默认/部分更新/422/恢复、条目与库刷新、重识别 | `verify_library_writes.py` G6 项全部通过 | `library-writes.json`、`ffprobe.jsonl`、`upstream.jsonl` |
| G7 整理/回收站/删除 | organize 预览（计算目标路径、冲突进入 skipped、预览不修改磁盘）；实际整理 job 移动文件、镜像 NFO 并更新路径；recycle bin 列表/过滤、恢复、单条 purge、批量 purge；delete 预览（dry-run 不删盘）、单文件删除、整条 item 删除 | `verify_library_writes.py` G7 项全部通过 | `library-writes.json` |
| G8 重启恢复 | 自管候选进程：SIGTERM 优雅停机（运行中 scan 回 `queued` + `paused` 事件 + 释放租约；重启后同一 job 成功；调度设置持久化保留）；SIGKILL 崩溃（DB 保持 `running`+租约；回拨租约时间重启后记录 `recovered` 事件、同一 job 成功且不耗 attempt、锁释放、无重复活跃 job）；最终 SIGTERM 干净退出（`--keep-running` 可选） | `verify_restart.py` 退出 0 | `restart.json`、`restart-server.log` |
| G9 差分 | 同一份 prepared DB 的两个副本分别启动 Python v0.54 参考与 Go 候选；`baseline`（M1 回归只读）恒选，`required` 无声明清单时启用/声明后启用，`declared_optional` 仅声明后启用；覆盖只读 API、临时库 create/update/default/display-order/delete 与 scrape config 部分更新；归一化只追加 M2 运行期时间戳与生成 job id；可选伪上游请求日志顺序/参数/状态对比；任何未批准差异即失败 | `verify_differential_m2.py` 退出 0 | `diff.json`、上游日志摘要 |
| G10 M1 回归 | 在**未跑** M2 `prepare_fixture.py` 的独立 seed 库上运行 M1 套件（`verify_auth.py`、`verify_library.py`、`verify_playback.py`、`verify_jellyfin.py`），传入 `m1_regression_manifest.json`（M1 模板 required 41 条 + M2 新增 `GET /api/v1/jobs`、`GET /api/v1/jobs/stream`）；M1 平台/只读库/直链播放/Jellyfin 不回归；M2 新增 jobs/stream 不被误判为「应为 404」 | M1 四个 live 套件退出 0（G10 在最终 head 执行，资产自检时仅校验清单可加载） | `m1-auth.json`、`m1-library.json`、`m1-playback.json`、`m1-jellyfin.json` |
| G11 真实设备/浏览器 E2E | 真实客户端/浏览器对 M2 写入流程（扫描/识别/整理/刮削结果、回收站/删除交互）与任务事件流（job 进度/SSE 实时刷新）的手工 E2E | 未执行标 pending，不计通过；发布前发现的兼容问题按严重度记阻断/提示 | 日志/截图/HAR |
| G12 性能/基准 | 4C8G 性能门槛与 M6 基准；M2 只要求 CI `perf-smoke` 真实执行与构建测试本地 sanity | 不计入 M2 通过；4C8G 留 M6 | `ci.json` 摘要 |
| G13 测试资产/文档/CI | 验收资产自检（Python 语法/`--help`、JSON 有效、fixture 冒烟、`m1_regression_manifest.json` 可被 `m1-verify/common.load_declared` 读取、文档涵盖 G1–G13 与执行步骤）；测试资产改动只在测试分支/PR，不混入实现 PR | 自检命令退出 0；`verify_scope.py` 的 git diff 检查确认实现 PR 未改 `server/acceptance/**`、`testing.md`、`m1-verification.md`、`m2-verification.md` | 自检输出、`scope.json` |

## 3. 凭据 Profile

| profile | admin | member | Jellyfin server_id | 来源 |
|---|---|---|---|---|
| `manifest` | `admin / s3cret-pass` | `family / family-pass-1` | `0123456789abcdef0123456789abcdef` | `server/acceptance/fixtures/seed_manifest.json` |
| `dev-seed` | `admin / movieclaw-m0-pass` | `viewer / movieclaw-m0-pass` | `e1d187256d85e3ee74d5c4b76d7c8e8e` | Go `server/cmd/seeddb` 生成器 |

可用 `--admin-user/--admin-password/--member-user/--member-password/--jellyfin-server-id` 覆盖。M2 fixture 与脚本默认按 `manifest` profile 的验收种子（`seeddb -profile acceptance`：2 个验收库、2 个种子条目、20 条调用默认值）设计；若用 `dev-seed`，`prepare_fixture.py --profile dev-seed` 与各脚本的 `--profile` 必须保持一致。

## 4. 一次性环境准备与运行顺序（禁止生产数据）

每次验收新建一次性临时目录，结束后删除；fixture 只修改传入的 DB 副本和 media 目录。

```bash
BASE=$(mktemp -d /tmp/m2-accept-XXXXXX)
CAND_REPO=/path/to/MovieClaw-pr-checkout     # 固定 head 的独立 clone/worktree
V="$CAND_REPO/server/acceptance/m2-verify"
OUT="$BASE/evidence"; mkdir -p "$OUT"

# 1) 生成验收种子库（默认 profile 的 37000/70000 过大；M2 用 acceptance profile）
(cd "$CAND_REPO/server" && go run ./cmd/seeddb -profile acceptance \
  -data-dir "$BASE/base-data" -out "$BASE/base-data/movieclaw.db")

# 2) 只对 base-data 的 DB 副本准备 M2 fixture（媒体树/NFO/回收站/种子 job）
python3 "$V/prepare_fixture.py" \
  --db "$BASE/base-data/movieclaw.db" --media-dir "$BASE/media" \
  --profile manifest --json-out "$BASE/fixture_state.json"

# 3) 启动伪上游（M2 扩展 fixture：TMDB movie 300/301、tv 200、搜索、图片）
python3 "$CAND_REPO/server/acceptance/fake_upstream.py" \
  --fixture "$V/fixtures/fake_upstream_m2.json" \
  --port 18080 --log "$BASE/upstream-cand.jsonl" > "$BASE/upstream.log" 2>&1 &
UP_PID=$!

# 4) 构建候选二进制（不写仓库）
(cd "$CAND_REPO/server" && go build -trimpath -o "$BASE/movieclaw" ./cmd/movieclaw)

# 5) 每个 live 套件启动前复制一份独立 DB 目录（必须在 prepare 之后复制）
cp -R "$BASE/base-data" "$BASE/cand-data"
```

候选启动命令模板（按套件修改 `SCHEDULER_ENABLED` 与日志文件；`ffprobe` 替身必须位于 `PATH` 最前）：

```bash
run_candidate() {  # 用法：run_candidate <db-data-dir> <log> [scheduler_enabled]
  local data="$1" log="$2" sched="${3:-true}"
  env APP_HOST=127.0.0.1 APP_PORT=18002 APP_ENV=test \
    MOVIECLAW_DATA_DIR="$data" \
    DATABASE_URL="sqlite+aiosqlite:///$data/movieclaw.db" \
    MEDIA_DIR="$BASE/media" METADATA_DIR="$data/metadata" \
    LOG_DIR="$data/logs" SECRET_KEY_FILE="$data/.secret_key" \
    SESSION_COOKIE_SECURE=false SCHEDULER_ENABLED="$sched" \
    TMDB_API_BASE_URL=http://127.0.0.1:18080/3 \
    TMDB_IMAGE_BASE_URL=http://127.0.0.1:18080/t/p \
    UPDATE_API_BASE_URL=http://127.0.0.1:18080 \
    M2_FFPROBE_LOG="$BASE/ffprobe.jsonl" M2_FFPROBE_DELAY="${M2_FFPROBE_DELAY:-0.2}" \
    PATH="$V/bin:$PATH" \
    "$BASE/movieclaw" >"$log" 2>&1 &
  echo $!
}
```

说明：

- **live 套件各自使用 fresh DB 副本**：`verify_jobs.py`、`verify_sse.py`、`verify_library_writes.py`、`verify_restart.py` 都会改库/媒体/回收站/job；差分必须使用启动前复制的干净 ref/cand 副本；不要在不同套件间复用同一份 DB。
- `verify_jobs.py` / `verify_restart.py` 需要 `SCHEDULER_ENABLED=true` 且 `PATH` 最前放 `$V/bin`、`M2_FFPROBE_DELAY=0.2`（运行中扫描取消/重启测试依赖延迟）；`verify_sse.py` 建议 fresh DB；`verify_differential_m2.py` 两侧都必须 `SCHEDULER_ENABLED=false`（种子排队 job `available_at=2099` 不会被领取）。
- `verify_sse.py` 默认在取消排队 job 后推送事件，必须对**未被其他套件改过**的 fresh DB 运行（种子失败/排队 job 需原样存在）；`--wait-heartbeat` 可选等待约 30s 心跳注释。
- Python v0.54 参考服务（仅 G9 差分需要）按 M1 README 的参考启动方式：`APP_RELOAD=false`、`SCHEDULER_ENABLED=false`，同样共享 `$BASE/media`、同一套 `TMDB_*` 指向伪上游；`manifest` 种子用 `MASTER_KEY=acceptance-master-key-v1`，或统一用 `SECRET_KEY_FILE` 指向各自副本里的种子 `.secret_key`。
- `verify_restart.py` 自己管理进程生命周期：传入 `--data-dir`、`--start-cmd 'env ... "$BASE/movieclaw"'`（前台运行且包含全部环境变量，`PATH` 含 `$V/bin`），首次停止也可以 `--pid <pid>`；`M2_FFPROBE_DELAY=0.2` 必须包含在启动命令里。

```bash
# G1 静态（在 PR 工作树；固定 head 后记录 HEAD）
python3 "$V/verify_scope.py" --repo "$CAND_REPO" \
  --declared "$BASE/declared.json" --pr-body "$BASE/pr-body.md" \
  --base-ref origin/main --json-out "$OUT/scope.json"
python3 "$V/verify_source_scan.py" --repo "$CAND_REPO" --json-out "$OUT/source-scan.json"
bash "$V/verify_build.sh" "$CAND_REPO" "$BASE/build" > "$OUT/build.log" 2>&1

# G2 CI（固定 head；只读 gh）
python3 "$V/verify_ci.py" --repo ymstu/MovieClaw --head "$HEAD" --json-out "$OUT/ci.json"

# G4/G6/G7 库写入（fresh DB，候选带 shim + 伪上游日志；整套运行会改媒体目录，放较后）
python3 "$V/verify_library_writes.py" --base http://127.0.0.1:18002 \
  --repo "$CAND_REPO" --profile manifest --fixture-state "$BASE/fixture_state.json" \
  --ffprobe-log "$BASE/ffprobe.jsonl" --fake-upstream-log "$BASE/upstream-cand.jsonl" \
  --declared "$BASE/declared.json" --json-out "$OUT/library-writes.json"

# G3/G5 jobs + scheduler（fresh DB；SCHEDULER_ENABLED=true；运行中取消需 shim 延迟）
python3 "$V/verify_jobs.py" --base http://127.0.0.1:18002 --repo "$CAND_REPO" \
  --profile manifest --fixture-state "$BASE/fixture_state.json" \
  --declared "$BASE/declared.json" --json-out "$OUT/jobs.json" \
  [--db "$CAND_DATA/movieclaw.db"] [--wait-scheduler-run]

# G3/G5 SSE（fresh DB；在 jobs 之前或独立 DB 上运行，种子排队 job 需未动）
python3 "$V/verify_sse.py" --base http://127.0.0.1:18002 --repo "$CAND_REPO" \
  --profile manifest --fixture-state "$BASE/fixture_state.json" \
  --json-out "$OUT/sse.json" [--wait-heartbeat]

# G8 重启恢复（独立 fresh DB；脚本自管候选进程）
python3 "$V/verify_restart.py" --base http://127.0.0.1:18002 --repo "$CAND_REPO" \
  --profile manifest --fixture-state "$BASE/fixture_state.json" \
  --data-dir "$BASE/cand-data" --db "$BASE/cand-data/movieclaw.db" \
  --start-cmd 'env ...' --json-out "$OUT/restart.json"

# G9 差分（ref/cand 各一份 prepared DB 副本；两侧 SCHEDULER_ENABLED=false）
python3 "$V/verify_differential_m2.py" \
  --reference-base http://127.0.0.1:18001 --candidate-base http://127.0.0.1:18002 \
  --fixture-state "$BASE/fixture_state.json" --repo "$CAND_REPO" \
  --profile manifest --declared "$BASE/declared.json" \
  --reference-upstream-log "$BASE/upstream-ref.jsonl" \
  --candidate-upstream-log "$BASE/upstream-cand.jsonl" \
  --json-out "$OUT/diff.json"

# G10 M1 回归（另一份**未跑 prepare_fixture** 的 seed 库 + M1 资产；传入 M1 回归清单）
M1V="$CAND_REPO/server/acceptance/m1-verify"
python3 "$M1V/verify_auth.py" --base http://127.0.0.1:18002 --repo "$CAND_REPO" \
  --profile manifest --declared "$V/m1_regression_manifest.json" --json-out "$OUT/m1-auth.json"
python3 "$M1V/verify_library.py" --base http://127.0.0.1:18002 --repo "$CAND_REPO" \
  --profile manifest --declared "$V/m1_regression_manifest.json" --json-out "$OUT/m1-library.json"
python3 "$M1V/verify_playback.py" --base http://127.0.0.1:18002 --repo "$CAND_REPO" \
  --profile manifest --declared "$V/m1_regression_manifest.json" --json-out "$OUT/m1-playback.json"
python3 "$M1V/verify_jellyfin.py" --base http://127.0.0.1:18002 --repo "$CAND_REPO" \
  --profile manifest --declared "$V/m1_regression_manifest.json" --json-out "$OUT/m1-jellyfin.json"
```

### 声明清单与差分批准规则

- PR 声明的端点清单 `--declared` 形如 `{"declared":[{"kind":"api","method":"GET","path":"/api/v1/jobs"}]}`（`kind` 默认 `api`，路径使用冻结 spec/Jellyfin 矩阵模板占位符）。`verify_scope.py` 会校验声明合法、不含移除路由、required 核心不被静默省略，并与 PR body 中提到的 `/api/v1` 路由核对；live 脚本对未声明/越界/严格移除路由要求统一 404（不是 401/405/500/占位 200）。
- `m1_regression_manifest.json` 只用于 G10 的 M1 回归套件：它包含 M1 模板 required 的 41 条（API 24 + Jellyfin 17）以及 M2 新增的 `GET /api/v1/jobs`、`GET /api/v1/jobs/stream`（共 43 条），避免 M1 的 auth/404 探针把这两个 M2 端点当作未实现路由要求 404。不要把它当作 M2 PR 声明清单传给 `verify_scope.py`。
- 差分 `--allow-diff` 必须有协调者批准的 `id`/`path`/非空 `rationale`；仅允许归一化运行期随机时间戳/生成的 job ID（见脚本内规则），任何业务字段差异默认阻断。`scheduled-tasks` 的文本/注册表差异不在请求模板中，由 `verify_jobs.py` 正向验证。

## 5. 测试资产就绪自检

自检只证明**验收资产**可用，不代表 M2 开发 PR 通过；M2 结论待最终 head 按 G1–G13 全量执行后填写。

| 检查 | 命令 | 结果 |
|---|---|---|
| Python 语法与参数 | `python3 -m py_compile server/acceptance/m2-verify/*.py` + 各脚本 `--help` | **PASS**：全部脚本退出 0 |
| JSON 夹具 | 解析 `declared_endpoints.json` / `m2_requests.json` / `fixtures/fake_upstream_m2.json` / `m1_regression_manifest.json` | **PASS**：全部合法；模板 61 required / 54 declared_optional / 14 out_of_m2_goals；M1 回归清单 43 条可被 `m1-verify/common.load_declared` 读取 |
| 静态范围/契约 | `python3 server/acceptance/m2-verify/verify_scope.py --repo . --skip-git` | **PASS**：`checked=15 failures=0 warnings=0`；冻结 spec 哈希/规范字节、操作规则、矩阵、移除文档、schema 回放（82 域表/head `c4e8a1d7f293`/8 触发器）与模板有效 |
| 源码移除/占位扫描 | `python3 server/acceptance/m2-verify/verify_source_scan.py --repo .` | **PASS**：`scanned_files=62 findings=0`；18 条 warning 均在既有 `_test.go` 测试文件内 |
| fixture 冒烟 | `(cd server && go run ./cmd/seeddb -profile acceptance -data-dir <tmp>/base-data -out <tmp>/base-data/movieclaw.db)` 后运行 `prepare_fixture.py ... --profile manifest` | **PASS**：生成确定性媒体树（电影 NFO+字幕、待整理电影、冲突文件、TV `.mkv`/`.strm`、隐藏/系统文件、待识别文件）、回收站 3 行、`m2-failed-job`/`m2-queued-job` 种子任务与 fixture state |
| ffprobe 替身 | `M2_FFPROBE_LOG=... server/acceptance/m2-verify/bin/ffprobe ...` 对 fixture 电影与 `.strm` | **PASS**：mkv 返回固定流/章节并写 JSONL 日志；`.strm` 确定性失败并提示不得探测 |

## 6. 已知口径与限制

1. **冻结契约与移除功能**：冻结 OpenAPI（467 paths / 547 ops，v0.54.0，规范哈希 `dc322d18334ee750`）与 schema baseline（head `c4e8a1d7f293`，82 域表/8 触发器）字节不变；NER/ASR/PP-OCR、旧 `.mcplugin`、转码/HLS、Jellyfin 11 保护路由、远程 Worker 不在 M2，不得注册或返回占位 200/假事件流；Go 源码不得出现这些 token/开关。`run_m0_static.py`/旧 `contract_guard.py` 因冻结 spec 保留 37 条移除路由而按预期失败，不作为 M2 静态门禁，使用本目录独立 `verify_scope.py`。
2. **G11/G12 不冒充通过**：真实客户端/浏览器 E2E 未执行标 pending；4C8G 性能门槛属 M6，只能用 CI 真实执行和本机 sanity 佐证，不得写成 M2 通过。
3. **fixture 媒体非真实视频**：确定性 64 KiB 文件和 ffprobe 替身只用于行为/契约断言；真实播放器/刮削站点验收需手工替换真实文件与证据。
4. **差分边界**：仅归一化运行期随机时间戳与生成的 job ID；`scheduled-tasks` 描述文本可能允许与 Python 参考不同，已从差分模板排除并由 `verify_jobs.py` 正向验证；任何额外批准差异必须写 rationale 并在 PR 评论列出。
5. **结果口径**：PR 评论首行 `Tested-head: <完整 40 位 head SHA>`；发前重取 head，发后 head 变动则结论作废重验；只发结论，不改 PR 文件、不 approve、不合并。
