# 差分验收（Python 参考 vs Go 候选）

`diff_harness.py` 只通过 HTTP 对比两个后端的响应，不导入 Python 应用代码。参考服务只在开发/验收期临时运行，**不进生产镜像**。

## 前置条件

1. 两个后端各自使用**独立的同一份确定性种子库副本**（按 `../fixtures/seed_manifest.json` 生成），数据库/端口互不共享。
2. 两边设置相同的配置、`MASTER_KEY`（`../fixtures/secrets_fixtures.json` 的 `acceptance-master-key-v1`）、默认语言 `zh-Hans`、禁用调度器。
3. 若请求会访问外部服务，两边指向同一个 `fake_upstream.py` 实例或分别指向内容等价的实例，并保存请求日志用于比较。
4. 禁止指向生产库/生产实例。

## 运行

```bash
python3 server/acceptance/differential/diff_harness.py \
  --reference-url http://127.0.0.1:18001 \
  --candidate-url http://127.0.0.1:18002 \
  --profile m0 \
  --report /tmp/diff-m0.json
```

- `--profile m0`：健康、bootstrap、登录、媒体库/种子条目、已移除 NER 路由 404、Jellyfin 公开端点的基线面（22 个请求中 17 个 m0）。
- `--profile m1`：播放 up-next/favorites、Jellyfin 登录 token/Me/Items/Counts（m1 共 7 个请求）。
- `--profile m4`：合集/分享列表、休眠 drives 状态与设置、reels facets、远程转码状态（只读）。
- `--profile all`：完整集合。
- `--include-bodies`：报告中保留原始响应体（仅在需要排查时使用，注意可能包含种子库中的测试密钥）。
- 退出码：`0` 全部一致；`1` 存在差异；`2` 参数/文件错误。

## 归一化规则

规则在 `normalize_rules.json`，只替换运行期必然不同的值：

- 时间键和 ISO 时间字符串 -> `<timestamp>`；
- `password`/`access_token`/`token` 等 -> `<secret>`；
- `server_id`/`session_id`/`login_id`/`request_id`/`trace_id` -> `<opaque-id>`；
- JWT -> `<jwt>`；URL origin -> `<origin>`；签名 URL query 值 -> `<signed>`；
- 只比较 `content-type` 的 media type（忽略 charset 参数）。

规则**不得**隐藏结构差异；新增归一化键必须写明理由，禁止把业务字段（如状态、计数、决策结果、字幕轨、权限）加入忽略列表。

## 扩展方法

- **请求集合**：在 `smoke_requests.json` 增加条目（`id` 唯一，`method`/`path`/`auth`/`body`/`profiles`/可选 `expect_status`）。路径必须存在于冻结 spec 或 Jellyfin 矩阵；预期 404 的移除路由必须在 `removed_features.json` 的严格移除列表里。
- **参考实现**：对每个高风险逻辑域（播放决策、匹配/站点解析、字幕轨与 PGS、Jellyfin 响应、数据迁移/加密兼容），开发期临时运行 v0.54 Python 服务捕获响应；Go 侧用同一输入比对。纯计算类模块可直接复用 `../selftest_acceptance.py` 的合成 HTTP stub 模式扩展。
- **M0 阶段重点**：`/health`、`X-Movieclaw-Spec-Hash`、统一错误信封、登录/Cookie、媒体库只读、Fernet/Argon2 兼容、移除路由 404。`tests/api/test_credential_encryption.py`、`test_db_pragmas.py`、`test_schema_foreign_keys.py` 等兼容用例的语义由差分与 `seed_db_probe.py` 共同覆盖。

## 当前限制

- 差分请求集是 **M0/M1 冒烟基线**，不是全量 547 操作的穷举；后续阶段按 `docs/rewrite-go/testing.md` 的域映射扩充。
- 已移除的 NER/ASR/Python 插件路由在契约冻结前仍会出现在 dev 导出的 spec 中，因此 `run_m0_static.py` 会报错；`smoke_requests.json` 中这些请求已标注 `expect_status: 404`，冻结后应全部通过。
- 写接口只有登录/登出等最小集合；创建/修改类差分需要使用独立种子库重置策略，避免前后请求互相污染，后续按阶段补充。
