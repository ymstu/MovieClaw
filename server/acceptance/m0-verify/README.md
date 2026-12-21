# M0 独立验收脚本（测试 Bot）

配套手册：`docs/rewrite-go/m0-verification.md`。全部脚本只用 Python 3 标准库与 Go 工具链，不导入开发代码，不依赖临时基线 worker 的未合入文件即可运行。

| 脚本 | 用途 |
|------|------|
| `verify_contracts.py --repo <repo>` | 冻结 OpenAPI 规范性与 spec hash、契约守卫、移除项、schema baseline 回放与 Alembic head |
| `verify_source_scan.py --repo <repo>` | 扫描 Go 源码/配置中的移除功能 token、占位实现/501、隐藏开关、`data/models` |
| `verify_build.sh <repo> [out]` | gofmt/vet/test + `CGO_ENABLED=0` linux/amd64、linux/arm64 静态构建 |
| `verify_live.py --base <url> --repo <repo>` | 黑盒探针：`/health`+spec hash、401 错误信封、Argon2 登录、Cookie、媒体库只读、移除路由 404 |
| `verify_differential.py --py <url> --go <url> --repo <repo>` | Python 参考 vs Go 候选同种子库请求矩阵差分（归一化时间/ID/token） |
| `verify_bench.py --report <file>` | 基准报告证据完整性（两驱动、四负载、p50/p95/RSS/查询计划、数据规模、8 并发、PRAGMA） |

## 使用示例

```bash
REPO=/path/to/pr-checkout
python3 server/acceptance/m0-verify/verify_contracts.py --repo "$REPO" --json-out /tmp/m0-contracts.json
python3 server/acceptance/m0-verify/verify_source_scan.py --repo "$REPO" --json-out /tmp/m0-scan.json
server/acceptance/m0-verify/verify_build.sh "$REPO" /tmp/m0-build
# 起一次性种子库后的 Go 探针（默认 127.0.0.1:18090）：
python3 server/acceptance/m0-verify/verify_live.py --base http://127.0.0.1:18090 --repo "$REPO" --json-out /tmp/m0-live.json
# 同种子库的 Python 参考（127.0.0.1:18081）与 Go 探针差分：
python3 server/acceptance/m0-verify/verify_differential.py --py http://127.0.0.1:18081 --go http://127.0.0.1:18090 --repo "$REPO" --json-out /tmp/m0-diff.json
python3 server/acceptance/m0-verify/verify_bench.py --report "$REPO/docs/rewrite-go/<bench-report>"
```

密钥/Argon2 fixture 默认读取 `server/acceptance/fixtures/secrets_fixtures.json`；M0 分支尚未合入该文件时，脚本会自动回退读取同工作区 `movieclaw-test-baseline` 的副本，也可用 `--secrets` 指定。

## 已知限制

- `verify_live.py` 的 Fernet/`enc::` 证据来自服务端对种子 `site_credential`/`llm_provider` 的读写行为与开发兼容测试；M0 探针若未暴露可读解密接口，验收时以「在 mktemp 克隆中运行开发提供的 Go 兼容测试 + 用 Python `cryptography` 交叉解密 Go 新写入密文」补证，并记录在 PR 评论。
- `verify_bench.py` 为证据启发式检查，数值优劣（首页 p95 vs Python 基线 200/155/95/78 ms）与 4C8G 复跑结论需人工在 PR 评论中判定。
- `verify_differential.py` 请求矩阵是 M0 最小集（health、Jellyfin 公开信息、媒体库、登录态、设置、移除路由）；全量鉴权/Jellyfin 矩阵在临时基线资产合入后追加。
