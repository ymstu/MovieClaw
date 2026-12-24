# MovieClaw Go 服务端升级与回滚方案

状态：M6 已落地并完成演练（2026-12-25，UGREEN DXP4800 NAS，一次性容器/数据卷）。M0 兼容基础（Alembic head 校验、schema baseline 回放、Fernet/Argon2/Cookie 兼容、Ed25519 验签）之上，M6.1–M6.3 实现了签名 overlay 更新、entrypoint 监督/自动回滚与 Go 多阶段镜像；M6.5 完成长稳 soak；M6.6 在真实规模 v0.54 数据卷上完成 Python ↔ Go 切换/回滚与应用内升级/回滚演练，脚本固化为 `server/acceptance/m6_switch_drill.py` 与 `server/acceptance/m6_update_drill.py`。

## 1. 兼容边界

- **数据库**：Go 服务只接受 Alembic head `c4e8a1d7f293` 的 SQLite 库；启动时读取 `alembic_version`，未知版本、多行或无该表直接拒绝启动（`internal/db.CheckAlembicHead`）。空库自动回放冻结 `server/contracts/schema-baseline.sql` 并写入同一 head。
- **PRAGMA**：WAL、`busy_timeout=5000`、`foreign_keys=ON`、`synchronous=NORMAL`、页缓存 16–32MB（默认 32MB），与 Python 参考实现一致；打开时逐项校验。
- **密钥与密文**：`MASTER_KEY` 或 `data/.secret_key`（0600，urlsafe base64 32 字节 Fernet key）；`app_setting` 中 `enc::` Fernet 密文双向兼容；Argon2id `$argon2id$` 密码哈希兼容。缺失/损坏的 `.secret_key` 拒绝启动且不会被自动生成覆盖；首次创建使用 0600 临时文件 + 原子链接，不截断已有文件。
- **Cookie / 会话**：新旧 Cookie 格式、签名盐、成员 `ver`、账号袋、Secure 属性、登出清除格式与 Python v0.54.0 一致；从 Python 切到 Go 后既有会话可继续使用，Go 签发的会话回滚 Python 后也可继续使用（已实测）。
- **数据目录**：保留 `data/movieclaw.db`、`data/.secret_key`、`data/uploads`、`data/metadata`、`data/logs`、`data/cache/images` 等；Go 不创建/读取已移除功能的模型、插件、ASR/OCR 目录（见 `contract-delta.md`），也不会删除旧插件残留（`data/plugins/`、`data/plugins.yaml`、`data/plugins-boot.json`、`plugin_data` 表、`data/models`）。
- **移除功能**：旧 `.mcplugin` 与 Python 插件不再加载；旧插件相关表 `plugin_callback`/`plugin_data` 保留在库中但不读写；旧路由返回 404。回滚回 Python 版本后旧功能恢复（数据仍在）。

## 2. 从 Python v0.54.0 切换到 Go

### 2.1 切换前检查清单

1. 确认当前 Python 版本与 `alembic_version = c4e8a1d7f293` 一致；若已执行过更高版本迁移，不得直接切 Go（Go 会拒绝启动）。
2. 停止 Python 服务（确保无写入者、无未完成 `subtitle.generate` / `library.scan` 等任务；建议等待或取消运行中 job）。
3. 备份整个 `data/`（至少 `movieclaw.db`、`movieclaw.db-wal`、`movieclaw.db-shm`、`.secret_key`、`uploads/`、`metadata/`）。SQLite 在线备份可用 `sqlite3 movieclaw.db ".backup backup/movieclaw.db"`，并做 WAL checkpoint。
4. 记录并保存 `.secret_key` / `MASTER_KEY`；丢失将导致 `enc::` 密文不可恢复。
5. 检查外部二进制：`jellyfin-ffmpeg7`/ffprobe、`seconv`、Tesseract（及语言包）可用；确认保留的 PGS 字幕转换依赖。
6. 确认数据卷权限：Go 进程需要读写 `data/`、数据库与缓存目录；`.secret_key` 保持 0600。
7. 准备 Go 二进制（linux/amd64 或 linux/arm64，`CGO_ENABLED=0` 静态构建）并校验 sha256/签名。

### 2.2 切换步骤（同机/同卷）

1. 在隔离目录复制一份 `data/` 做预演：启动 Go 探针/服务，检查 `/api/v1/health` 的 `spec_hash = dc322d18334ee750`、`instance_id` 与 Python 一致、带 `nonce` 的 `proof` 可被 Python `/api/v1/server/addresses` 的 `host_key` 验证。
2. 用差分脚本或等价冒烟验证登录、`/auth/me`、`/libraries`、旧 Cookie、设置读取。
3. 正式切换：停止 Python → 备份 → 启动 Go（指向同一 `DATABASE_URL` / `MOVIECLAW_DATA_DIR` / `SECRET_KEY_FILE`）→ 健康检查通过后切流量。
4. 观察日志与指标：启动失败（Alembic 未知、密钥错误、FTS5 缺失、PRAGMA 不匹配）立即停止并回滚。

### 2.3 回滚到 Python v0.54.0

- Go M0/M1+ 若未执行新的 Alembic 迁移（head 仍 `c4e8a1d7f293`），直接停止 Go、启动原 Python 版本即可；Go 只写入兼容格式的 `app_setting`/会话/成员/登录设备等数据，Python 可继续读取。
- 若 Go 版本执行过新的数据库迁移（未来阶段），回滚前必须恢复切换前备份的数据库与 `data/`（或运行对应降级脚本，若提供）；不保证未知 schema 的向前兼容。Go 启动在发现未知 head 时会明确拒绝并记录实际/期望版本。
- Go 登录产生的 `login_device` 行与 Cookie 兼容 Python；回滚后旧 `.mcplugin` 插件配置/目录仍在原处（Go 未删除），Python 可重新加载。
- 回滚步骤：停止 Go → 恢复备份（如需要）→ 启动 Python v0.54.0 → 健康检查 → 确认旧插件/路由恢复。记录回滚原因与时间（演练报告字段示例：`reason=alembic_head_mismatch`、`backup=pre-switch.db`）。

### 2.4 真实 v0.54 数据切换/回滚演练（2026-12-25 实测通过）

脚本：`server/acceptance/m6_switch_drill.py`（报告：NAS `/volume1/docker/movieclaw-m66/out/switch_drill.json`，38/38 项通过）。

- **数据集**：`/volume1/docker/movieclaw-go/perf/seed-ready.db`（207,450,112 B，79 库 / 69,798 文件 / 37,363 条目）的一次性副本，匹配 `.secret_key`；额外构造 WAL（含一个仅存在于 WAL 的 `app_setting` 行）、Python 签发的真实会话 Cookie、`enc::` GitHub token、旧插件 `data/plugins/` + `data/plugins.yaml` + `data/plugins-boot.json`、`plugin_data` 行与 `data/models` 目录。镜像：Python `movieclaw/movieclaw:latest`（v0.54.0）、Go `ymstu/movieclaw:v1.0.0`；一次性容器 `movieclaw-m66-switch`，端口 `7310`。
- **Python 基线**：健康 `spec_hash=dc322d18334ee750`、`instance_id=cffe4f2c780436c9398c4fe4b5e2f4a9`、`host_key` 返回、nonce `proof` 验签通过；登录拿到旧 Cookie；79 库；保存 GitHub token 后落库为 `enc::` 密文、API 仅回显 `****1234`。
- **切到 Go（同卷同库）**：健康 `spec_hash` 一致、`instance_id` 一致、版本 `1.0.0`、nonce `proof` 用 Python `host_key` 验签通过；旧 Python Cookie 在 Go `/auth/me` 返回 200；Go 新登录成功；79 库一致；GitHub token 解密并仅回显 `****1234`，密文未变；旧插件路由 404；旧插件文件、`plugin_data` 行、`data/models` 均保留；WAL 中的行对 Go 可见。
- **直接回滚 Go → Python（未迁移 schema）**：Python 健康与 `instance_id` 恢复；旧 Python Cookie 仍可用；Go 签发的 Cookie 在 Python 也返回 200；79 库；旧插件路由恢复 200；旧插件文件/数据仍保留。
- **模拟已迁移 schema**：把 `alembic_version` 改为 `m6future0001` 后 Go 拒绝启动（exit 1，日志 `unsupported alembic revision "m6future0001"`）；恢复切换前 `pre-switch.db` 备份后 Python 正常启动（79 库，原因记录 `alembic_head_mismatch`）。

## 3. 应用内升级（Go overlay 方案，M6 落地）

沿用 v0.54.0 的应用内更新思路，但使用 Go 单二进制 + overlay：

1. **发布物**：版本 manifest（版本号、runtime 版本、平台、sha256、下载 URL、requires_runtime、alembic_heads）+ `manifest.json.sig`（Ed25519）。发布流程见 `server/cmd/release-artifacts` 与 `scripts/build-release-artifacts.sh`；未配置签名密钥的发布（如本次 `v1.0.0`）没有 `.sig`，更新器在未配置 `UPDATE_MANIFEST_PUBKEY` 时直连 GitHub 下载清单，配置公钥后强制验签。
2. **验签**：`internal/updatesign.Verify` 用 `UPDATE_MANIFEST_PUBKEY` 校验签名（标准 base64 公钥/签名；支持末尾换行）；`UPDATE_DOWNLOAD_MIRROR` 仅改变下载前缀，sha256 仍强制校验；`PLUGIN_CATALOG_ALLOW_UNSIGNED` 等旧插件绕过开关不存在。镜像下载 URL 在拼接 GitHub 完整 URL 时以路径形式追加（如 `http://mirror/<完整下载URL>`），演练脚本按该实际契约实现。
3. **下载与暂存**：下载到 `data/updates/tmp/`，校验签名/sha256/`requires_runtime` 后解包到 `versions/v<ver>.partial`，校验布局并 `chmod` 目录 `0755`、可执行文件 `0755`、`manifest.json`/`release-info.json` `0644`，再原子重命名与切换 `current` 链接；失败清理 `tmp`/`.partial`，不切换。
4. **切换**：写入 `current` 指针并保留上一版本目录；entrypoint 按 `current → previous → baseline` 解析并导出 `MOVIECLAW_CODE_SOURCE`/`MOVIECLAW_OVERLAY_VERSION`/`MOVIECLAW_CODE_ROOT`。
5. **健康检查与自动回滚**：
   - 新版本启动后检查 `/api/v1/health`（含 `spec_hash`、`version`、可选 host proof）与关键只读接口；60 秒稳定窗口内失败/崩溃次数达到 2 次自动切回上一版本并写入 `updates/state/bad-<version>` 标记。
   - 启动失败（Alembic 不兼容、PRAGMA/FTS5 失败、端口占用）同样触发回滚并保留日志；基线失败清除标记。
   - 数据库变更型升级必须先备份 `data/movieclaw.db`；若新版本已迁移 schema，回滚只切二进制不够，必须恢复备份（更新流程在迁移前强制备份并记录 head/边车）。
6. **人工回滚**：`GET /api/v1/app/update/rollback/options` 返回候选与 `schema_action`（`switch`/`restore`/`unknown`）；`POST /api/v1/app/update/rollback` 接受 `target`（版本或 `baseline`）与 `restore_backup`。同 revision 直接 `switch`；跨 revision 只允许 `restore` 且必须 `restore_backup=true` 并存在匹配备份，否则返回 `errors.appUpdate.rollbackRequiresBackup`/`backupMissing`。执行时先备份当前库，停机后由 `ExecutePendingRestore` 原子恢复（含 `restore-pending.json`/`restore-in-progress.json` 日志、TTL、中断撤销与提交点）；记录审计日志。镜像缺少 `/app/VERSION` 时基线版本回退到 state 中记录的 `BaselineVersion`。

### 3.1 应用内升级/回滚演练（2026-12-25 实测通过）

脚本：`server/acceptance/m6_update_drill.py`（报告：NAS `/volume1/docker/movieclaw-m66/out/update_drill.json`，52/52 项通过，耗时约 28.5 s）。一次性容器 `movieclaw-m66-update`，端口 `7311`，本地假 GitHub/更新上游（临时端口）签发 1.0.1（正常二进制）、1.0.2（立即退出的坏二进制）、1.0.3（篡改签名）三个发布；基线镜像 `ymstu/movieclaw:v1.0.0`（runtime 26），overlay 二进制为带 `buildinfo.Version=1.0.1` 的本分支 linux/amd64 构建。

- **基线**：全新数据卷 `/auth/bootstrap` 创建管理员并登录；状态 `current_version=1.0.0`、`code_source=baseline`、`runtime_version=26`、`can_update=true`。
- **升级 1.0.1**：`check` 返回 `update_available=true`/`compatible=true` 并写入 `pending`；`apply` 接受后后台下载、验签、校验 sha256、备份基线库（边车 `from_version=1.0.0`、`alembic_rev=c4e8a1d7f293`）、安装 overlay 并重启（退出码 43）；重启后健康/状态为 `1.0.1`/`overlay`，`current -> /app/data/updates/versions/v1.0.1`，二进制 sha256 与清单一致，无异常退出记录。NAS 绑定卷上 `stat` 对目录/清单报 `700`（宿主 ACL 映射；Go 进程内 `chmod` 为 `0755`/`0644`，Go 单测断言精确权限；演练检查无组/其他写且属主可读）。
- **自动回滚坏版本 1.0.2**：应用 1.0.2 后进程连续启动失败，entrypoint 写入 `bad-1.0.2` 标记并自动回退 `previous` 1.0.1；状态显示 `bad_versions=["1.0.2"]`、`inactive_overlay_version=1.0.2`，服务保持健康。
- **人工回滚 baseline（switch）**：options 报告 baseline `schema_action=switch`；rollback 后重启为 `1.0.0`/`baseline`，`current`/`previous` 链接清除，overlay 目录保留，DB revision 仍 `c4e8a1d7f293`。
- **迁移后恢复备份（restore）**：重新应用 1.0.1，模拟新版本迁移把 `alembic_version` 改为 `m6future0001`；options 对 baseline 报告 `schema_action=restore`；不带确认的 rollback 被拒绝（`errors.appUpdate.rollbackRequiresBackup`）；`restore_backup=true` 接受，重启后版本回到 `1.0.0`、DB revision 恢复 `c4e8a1d7f293`、`restore-pending.json`/`restore-in-progress.json` 已清理、迁移后库归档为 `movieclaw-v1.0.1-*.db`（归档 revision=`m6future0001`）、管理员仍可登录。
- **篡改签名拒绝**：上游把 1.0.3 的签名篡改后，`check` 与 `apply` 均返回 400 `errors.appUpdate.signatureInvalid`，版本目录未创建，服务仍健康停留在 `1.0.0`。

## 4. 数据库迁移策略（M1+）

- M0 冻结基线作为新装起点；之后每次 schema 变化必须新增 Alembic 迁移（Python 侧继续维护迁移链），Go 侧嵌入迁移 SQL 或使用同一迁移文件执行，并同步更新 `schema-baseline.sql` 与 `AlembicHead` 常量/测试。
- Go 启动只做 head 校验，不自动执行未知迁移（除空库回放 baseline）；显式升级命令/入口执行迁移，先备份再迁移，失败回滚事务。
- 不使用旧 `.mcplugin` 数据做迁移；旧表保留不删；新表/新列必须可空或带默认值，保证 Python 回滚仍可读（除非明确放弃回滚）。

## 5. 故障与恢复

| 故障 | 行为 / 处理 |
|------|-------------|
| `alembic_version` 未知/缺失 | 拒绝启动，日志指出实际版本与期望 head；恢复匹配版本或执行迁移 |
| `.secret_key` 缺失/损坏 | 拒绝启动（不自动生成覆盖）；从备份恢复或显式重新初始化；首次创建为 0600 原子写入 |
| `enc::` 解密失败 | 请求返回错误信封，不返回明文；检查 MASTER_KEY/密钥文件 |
| SQLite WAL/锁/磁盘满 | 遵循 busy_timeout=5000；写失败返回 500 并记录；检查磁盘空间/权限 |
| 健康检查失败/进程崩溃 | 更新流程自动回滚上一版本；检查日志与数据库备份 |
| 移除路由 404 | 预期行为；客户端隐藏/降级，不视为故障（见 `contract-delta.md`） |
| 旧插件配置/数据残留 | Go 不读取不删除；如需回滚 Python 可恢复使用；确认不再需要后可手工清理（非自动） |
| overlay 权限/所有权异常 | 安装阶段校验目录/文件权限并原子替换；失败不切换 `current`；NAS ACL 可能导致宿主 `stat` 与容器内权限显示不同，以容器内可执行/可读为准 |
| 镜像缺少 `/app/VERSION` | 基线回滚版本回退到 state 中记录的 `BaselineVersion`；新镜像构建已写入 `/app/VERSION` |

**镜像回退边界**：

- overlay 只能替换 Go 二进制、静态前端与清单/发布信息；镜像基线内的 `nginx`、entrypoint、`/etc/movieclaw-runtime`、`jellyfin-ffmpeg7`、seconv、Tesseract 语言包等运行期依赖不在 overlay 内。改动这些依赖必须发布新镜像并 bump `docker/runtime-version`；旧镜像上的 overlay 若 `requires_runtime` 不匹配会被 entrypoint 拒绝并回落基线。
- 应用内回滚只能回到仍保留在本机 `data/updates/versions/` 的版本或镜像基线；被保留策略清理的版本不可回滚，需要重新下载/安装。数据库跨迁移回滚依赖升级前自动备份，不提供向前兼容的降级迁移。
- 镜像本身回退（docker compose 指定旧 tag）时，仍需保证数据卷 schema 与该镜像兼容；若新版本已迁移 schema，先恢复升级前数据库备份再启动旧镜像。
- 运行镜像当前以 root 启动（需要写任意宿主挂载的 `data/`、访问 `/dev/dri` 等设备）；这是已知的加固边界，建议宿主侧用非特权容器、限制挂载与设备、启用日志/卷备份；不要挂载 docker socket 或宿主机敏感目录。

## 6. M6 落地与演练结果

- **M6.2**：`docker/entrypoint.sh` 为 Go 单二进制 supervisor（nginx 前门 + `movieclaw` 后端），按 `current → previous → baseline` 解析 `data/updates/versions/v<ver>/movieclaw` + `manifest.json`，校验 `files`/`requires_runtime`/可执行位/`bad-*` 标记并导出 `MOVIECLAW_CODE_SOURCE`、`MOVIECLAW_CODE_ROOT`、`MOVIECLAW_OVERLAY_VERSION`、`MOVIECLAW_WEB_DIR`；启动/重启占位页与 `APP_STARTING` 503、`/api/v1/health` 的 `spec_hash`+`version` 探测、60s 宽限内连续 2 次启动失败标坏并回落（基线失败清标记）、异常退出 `updates/state/last-exit.json`、42/43 重启约定与 42 失败升级全量重启、运行期双链路健康看门狗均由契约测试覆盖。静态前端由 Go 进程经 `MOVIECLAW_WEB_DIR` 托管（`internal/httpapi/m6_static.go`，SPA 回退且不劫持 Jellyfin/API 路由），`docker/nginx.conf.template` 统一反代 `__API_PORT__`。
- **M6.3**：`Dockerfile` 四阶段 Go 镜像（Node 构建期打包纯静态 SPA + `CGO_ENABLED=0` 交叉编译 + seconv/Tesseract/jellyfin-ffmpeg7 运行镜像，无 Python/Node/旧插件/模型运行时），基线 `/app/bin/movieclaw` + `/app/web` + `/app/VERSION` + `/etc/movieclaw-runtime`（runtime-version=26）；发布物由 `server/cmd/release-artifacts` 与 `internal/releaseartifact` 生成确定性 `movieclaw-linux-{amd64,arm64}.tar.gz` + `manifest.json` + 可选 Ed25519 `manifest.json.sig`；`scripts/build-image.sh` 调用 `docker/image-smoke-test.sh`；`server/Makefile` 与 CI 增加交叉编译/发布物校验/镜像冒烟 job。
- **M6.5**：长稳 soak 工具位于 `server/acceptance/soak/`，在一次性 4C8G NAS 容器上覆盖扫描/整理/刮削/订阅下载/转码/远程 Worker/WASM 插件调度与异常路径；报告与门槛见 `benchmarks.md` 第 10 节。
- **M6.6**：真实 v0.54 切换/回滚演练 38/38 通过（§2.4）；应用内升级/回滚演练 52/52 通过（§3.1）；脚本与说明见 `server/acceptance/README.md`。
- **M6.7**：安全复核与依赖扫描结果见 `docs/rewrite-go/testing.md` 与 `docs/rewrite-go/architecture.md`（`.secret_key` 0600/不覆盖、`enc::` 不回显、日志脱敏、验签/哈希/路径穿越/版本注入负向测试、overlay 权限与原子替换、`govulncheck` 无调用链漏洞、Go 1.25/x/text v0.39.0 升级、镜像最小化与非 root 检查结论）。
