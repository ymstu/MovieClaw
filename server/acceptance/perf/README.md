# 4C8G 性能基线与门槛

`thresholds.json` 把 `docs/perf/nas-server-baseline-2026-10.md` 与 `docs/perf/media-library-scale-2026-08.md` 的实测基线编码成可执行判据；`perf_gate.py` 对运行中的种子库后端做真实登录 + HTTP 压测并输出 JSON 报告。

## 目标环境与数据集

- 4 vCPU / 8 GB RAM，空闲的 4C8G 主机或容器；CPU/内存不被其它负载抢占。
- 数据集：脚本 `scripts/perf/seed_library_dataset.py --profile default --db <copy.db>` 生成的独立副本（79 库 / 69,798 文件 / 37,363 条目 / 海报资源），约 149 MB；**禁止使用生产库**。
- 关闭调度器（`SCHEDULER_ENABLED=false`）；使用种子管理员真实登录，不用依赖覆盖或假 token；默认 `Accept-Language: zh-Hans`。
- 参考（Python v0.54）与候选（Go）使用**同一主机、同一数据集、同一次会话交替运行**；报告保存在同一目录便于比较。

## 运行

```bash
python3 server/acceptance/perf/perf_gate.py \
  --base-url http://127.0.0.1:18000 \
  --pid <backend-main-pid> \
  --out /tmp/perf-go.json

# 候选 vs 参考报告：主门槛是候选 p95 不得比参考 p95 高 30% 以上
python3 server/acceptance/perf/perf_gate.py \
  --base-url http://127.0.0.1:18000 \
  --pid <backend-main-pid> \
  --compare-report /tmp/perf-python-reference.json \
  --out /tmp/perf-go.json
```

默认预热 2 轮、测量 30 轮（可用 `--warmup`/`--rounds` 覆盖），统计 p50（中位数）和 p95（nearest-rank）。任何绝对上限、相对回归或资源门槛超限都会使退出码为 `1`。

## 门槛来源

| 指标 | Python 基线 | 绝对上限（+30% 红线） | 说明 |
|---|---|---|---|
| `/api/v1/libraries` | p50 61 / p95 78 ms | 79.3 / 101.4 ms | NAS 首页基线 |
| `/api/v1/playback/favorites` | 77 / 95 ms | 100.1 / 123.5 ms | 带 `limit=20&unwatched_first=true` |
| `/api/v1/collections` | 130 / 155 ms | 169.0 / 201.5 ms | |
| `/api/v1/playback/up-next` | 165 / 200 ms | 214.5 / 260.0 ms | 带 `limit=20` |
| `/api/v1/libraries/1/items` 首页 | p50 45.7 ms | 59.41 / 200 ms | p95 为暂定上限：文档只发布改前 p95 |
| `/api/v1/libraries/1/items` 中段 offset=4800 | p50 47.3 ms | 61.49 / 220 ms | 同上，p95 暂定 |
| `/api/v1/libraries/1/item-index` | p50 40.7 ms | 52.91 / 150 ms | 同上，p95 暂定 |
| `/api/v1/search/library?q=长安` | p50 274.8 / p95 500.2 ms | 357.24 / 650.26 ms | B8 未优化基线 |

资源门槛（见 `thresholds.json` 的 `resource_gates`）：

- 主进程稳态 RSS ≤ 500 MB（Python 基线 488 MB）、峰值 RSS ≤ 586 MB；
- 容器 cgroup RSS（不含页缓存）≤ 800 MB（Python 基线 607–640 MB）；
- Next 进程 RSS ≤ 200 MB（基线 152 MB）。

`perf_gate.py --pid` 可采样主进程 RSS（Linux 读 `/proc/<pid>/status` 的 VmRSS/VmHWM；macOS 只有起止采样）。cgroup 与 Next 进程需要用外部采样（`scripts/perf/nas_server_sample.py` 或 `docker stats`）在长稳窗口记录；短时 HTTP 压测不能替代长稳内存测试。

## 限制

- `library_wall_title_page1`、`library_wall_title_mid`、`library_item_index` 的 p95 上限是**暂定验收值**，因为来源文档只给出改后 p50；正式冻结前需用同数据集在 4C8G 上测得参考 p95 并更新。
- 相对 p95 门槛依赖先对 Python 参考服务运行一次 `perf_gate.py` 生成报告（当前参考端可以是开发期临时运行、不进镜像的 Python 服务）；未提供 `--compare-report` 时脚本会警告并只评估绝对门槛。
- 延迟数据依赖机器与数据规模；4C8G 上未达标时先核对数据集、`METADATA_DIR`、调度器状态和是否同一会话交替运行，再判断是否回归。
- 本基线只覆盖 HTTP 延迟与主进程 RSS；CPU 空闲占用、图片代理 p95、健康探测延迟等长稳指标仍按 `docs/perf/nas-server-baseline-2026-10.md` 在发布前人工/外部采样记录。
