# MovieClaw Go 服务端升级与回滚方案（草案）

状态：M0 草案；M6 落地打包/overlay 更新脚本与长稳演练。M0 已提供可验证的兼容基础：Alembic head 校验、schema baseline 回放、Fernet/Argon2/Cookie 兼容、Ed25519 验签。

## 1. 兼容边界

- **数据库**：Go 服务只接受 Alembic head `c4e8a1d7f293` 的 SQLite 库；启动时读取 `alembic_version`，未知版本、多行或无该表直接拒绝启动（`internal/db.CheckAlembicHead`）。空库自动回放冻结 `server/contracts/schema-baseline.sql` 并写入同一 head。
- **PRAGMA**：WAL、`busy_timeout=5000`、`foreign_keys=ON`、`synchronous=NORMAL`、页缓存 16–32MB（默认 32MB），与 Python 参考实现一致；打开时逐项校验。
- **密钥与密文**：`MASTER_KEY` 或 `data/.secret_key`（0600，urlsafe base64 32 字节 Fernet key）；`app_setting` 中 `enc::` Fernet 密文双向兼容；Argon2id `$argon2id$` 密码哈希兼容。
- **Cookie / 会话**：新旧 Cookie 格式、签名盐、成员 `ver`、账号袋、Secure 属性、登出清除格式与 Python v0.54.0 一致；从 Python 切到 Go 后既有会话可继续使用（差分脚本已验证旧 itsdangerous Cookie）。
- **数据目录**：保留 `data/movieclaw.db`、`data/.secret_key`、`data/uploads`、`data/metadata`、`data/logs`、`data/cache/images` 等；Go 不创建/读取已移除功能的模型、插件、ASR/OCR 目录（见 `contract-delta.md`）。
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

1. 在隔离目录复制一份 `data/` 做预演：启动 Go 探针/服务，检查 `/api/v1/health` 的 `spec_hash = dc322d18334ee750`、`instance_id` 与 Python 一致、带 `nonce` 的 `proof` 可被公钥验证。
2. 用差分脚本或等价冒烟验证登录、`/auth/me`、`/libraries`、旧 Cookie、设置读取。
3. 正式切换：停止 Python → 备份 → 启动 Go（指向同一 `DATABASE_URL` / `MOVIECLAW_DATA_DIR` / `SECRET_KEY_FILE`）→ 健康检查通过后切流量。
4. 观察日志与指标：启动失败（Alembic 未知、密钥错误、FTS5 缺失、PRAGMA 不匹配）立即停止并回滚。

### 2.3 回滚到 Python v0.54.0

- Go M0/M1+ 若未执行新的 Alembic 迁移（head 仍 `c4e8a1d7f293`），直接停止 Go、启动原 Python 版本即可；Go 只写入兼容格式的 `app_setting`/会话/成员/登录设备等数据，Python 可继续读取。
- 若 Go 版本执行过新的数据库迁移（未来阶段），回滚前必须恢复切换前备份的数据库与 `data/`（或运行对应降级脚本，若提供）；不保证未知 schema 的向前兼容。
- Go 登录产生的 `login_device` 行与 Cookie 兼容 Python；回滚后旧 `.mcplugin` 插件配置/目录仍在原处（Go 未删除），Python 可重新加载。
- 回滚步骤：停止 Go → 恢复备份（如需要）→ 启动 Python v0.54.0 → 健康检查 → 确认旧插件/路由恢复。记录回滚原因与时间。

## 3. 应用内升级（Go overlay 方案，M6 落地）

沿用 v0.54.0 的应用内更新思路，但使用 Go 单二进制 + overlay：

1. **发布物**：版本 manifest（版本号、runtime 版本、平台、sha256、下载 URL、requires_runtime）+ `manifest.json.sig`（Ed25519）。
2. **验签**：`internal/updatesign.Verify` 用 `UPDATE_MANIFEST_PUBKEY` 校验签名（标准 base64 公钥/签名；支持末尾换行）；`UPDATE_DOWNLOAD_MIRROR` 仅改变下载前缀，sha256 仍强制校验；`PLUGIN_CATALOG_ALLOW_UNSIGNED` 等旧插件绕过开关不存在。
3. **下载与暂存**：下载到 `data/updates/<version>/`，校验 sha256 与签名后原子写入；失败不切换。
4. **切换**：写入 `current` 指针/overlay 标记，保留上一版本目录；entrypoint 或 Go 启动器选择新版本。
5. **健康检查与自动回滚**：
   - 新版本启动后检查 `/api/v1/health`（含 `spec_hash`、`version`、可选 host proof）与关键只读接口；60 秒稳定窗口内失败/崩溃次数达到阈值自动切回上一版本。
   - 启动失败（Alembic 不兼容、PRAGMA/FTS5 失败、端口占用）同样触发回滚并保留日志。
   - 数据库变更型升级必须先备份 `data/movieclaw.db`；若新版本已迁移 schema，回滚只切二进制不够，必须恢复备份（更新流程在迁移前强制备份并记录 head）。
6. **人工回滚**：保留上一版本与备份，提供命令行/管理接口切回；记录审计日志。

## 4. 数据库迁移策略（M1+）

- M0 冻结基线作为新装起点；之后每次 schema 变化必须新增 Alembic 迁移（Python 侧继续维护迁移链），Go 侧嵌入迁移 SQL 或使用同一迁移文件执行，并同步更新 `schema-baseline.sql` 与 `AlembicHead` 常量/测试。
- Go 启动只做 head 校验，不自动执行未知迁移（除空库回放 baseline）；显式升级命令/入口执行迁移，先备份再迁移，失败回滚事务。
- 不使用旧 `.mcplugin` 数据做迁移；旧表保留不删；新表/新列必须可空或带默认值，保证 Python 回滚仍可读（除非明确放弃回滚）。

## 5. 故障与恢复

| 故障 | 行为 / 处理 |
|------|-------------|
| `alembic_version` 未知/缺失 | 拒绝启动，日志指出实际版本与期望 head；恢复匹配版本或执行迁移 |
| `.secret_key` 缺失/损坏 | 拒绝启动（不自动生成覆盖）；从备份恢复或显式重新初始化 |
| `enc::` 解密失败 | 请求返回错误信封，不返回明文；检查 MASTER_KEY/密钥文件 |
| SQLite WAL/锁/磁盘满 | 遵循 busy_timeout=5000；写失败返回 500 并记录；检查磁盘空间/权限 |
| 健康检查失败/进程崩溃 | 更新流程自动回滚上一版本；检查日志与数据库备份 |
| 移除路由 404 | 预期行为；客户端隐藏/降级，不视为故障（见 `contract-delta.md`） |
| 旧插件配置/数据残留 | Go 不读取不删除；如需回滚 Python 可恢复使用；确认不再需要后可手工清理（非自动） |

## 6. M6 待办

M6.2 已落地 overlay 布局与 Go 单二进制 entrypoint/supervisor：基线 `/app/bin/movieclaw` + `/app/web` + `/etc/movieclaw-runtime`，overlay `data/updates/versions/v<ver>/movieclaw` + `manifest.json`（保留 `current`/`previous` 指针）；`docker/entrypoint.sh` 负责解析/启动/监督，静态前端由 Go 经 `MOVIECLAW_WEB_DIR` 托管，nginx 统一反代内部 `__API_PORT__`。M6.3 已落地 Go 多阶段镜像与发布物：`Dockerfile` 在构建期打包纯静态 SPA 与 `CGO_ENABLED=0` 双架构二进制，运行镜像只保留 `jellyfin-ffmpeg7`、seconv、Tesseract 语言包等外部依赖；`docker/runtime-version` bump 到 `26` 并烧入 `/etc/movieclaw-runtime`；`scripts/build-release-artifacts.sh` + `server/cmd/release-artifacts` 产出 `movieclaw-linux-{amd64,arm64}.tar.gz`（解包为 `movieclaw` + `web/`）、`manifest.json`（`platforms`/`files` sha256+size+url/`requires_runtime`/`changelog`/`alembic_heads`）与可选 Ed25519 `manifest.json.sig`，`scripts/build-image.sh` 构建后跑 `docker/image-smoke-test.sh`。旧镜像升级到新 runtime 时需发布新镜像（runtime 版本不匹配的 overlay 会被 entrypoint 拒绝并回退基线）。
- 4C8G 长时间 soak（RSS 无单调增长、无孤儿 ffmpeg/子进程）与切换/回滚演练。
- 真实 v0.54 数据升级演练（含大库、WAL、旧 Cookie、旧插件残留）与自动化回归。
- 安全复核：密钥权限、日志脱敏、更新验签负向测试、依赖漏洞扫描。
