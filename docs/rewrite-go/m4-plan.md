# MovieClaw Go M4 开发任务清单

基线：M3 合入后的 main（`9345bcd2f`）。目标：补齐播放全链路（策略/进度/历史/同步/活动/统计/转码/HLS/Worker）、Jellyfin 全量保护路由、字幕与章节片段、reels 与 drives、公开分享与收藏/集合分享。

约束：
- 不重新引入 NER / ASR / VAD / PP-OCR / Python 插件运行时。
- 每条路由必须对照 `contracts/openapi.json` 与 Python 参考实现，先注册、再补测试。
- 新路由按域放在 `m4_*.go`，先以本地 SQLite + 内存状态落库，不引入循环依赖。

## 任务拆解

### M4.1 播放状态与偏好（先做）
- [x] `playback.policy.show` / `playback.policy.set`（admin，`playback.policy` 设置域，增量字段保存）
- [x] `playback.auto-skip.set` / `playback.auto-skip.intro.set`（`playback_preference` 落库）
- [x] `playback.marks.get` / `playback.marks.set`（已看/收藏，整剧/整季级联、哨兵单元、可见性校验）
- [x] `playback.progress`（start/progress/stop，5%/90%/300s 三分支，续播点、播放次数、轨记忆、`playback_log`）
- [x] `playback.history.clear`（按条目/库/全部 + since，清 `playback_state` 与 `playback_metric`）
- [x] `playback.history`（管理员，可见范围折叠、游标分页）
- [x] `playback.device.revoke`（`ld-<id>` 注销 `login_device`，否则按 `jellyfin_device.device_id` 删除）
- [x] `playback.stats`（旧口径最近 500 条汇总）、`playback.stats.watch`、`playback.stats.qoe`
- [x] `playback.activity` / `playback.activity.end` 实时会话与结束窗口
- [x] `playback.viewings`、`playback.client-log`、`playback.metric.report`
- [x] `playback.favorites.gallery`、`playback.attempt.get`
- [x] `playback.sync.catalog` / `playback.sync.import` / `playback.sync.state`（离线观看历史交换，compare-and-set）
- [x] `playback.hardware.probe`、`playback.policy` 接入真实硬件探测

### M4.2 播放文件附加能力
- [x] `playback.files/{file_id}/fonts` 与字体下载（ASS 内嵌字体，签名 URL）
- [x] `playback.files/{file_id}/disc` 目录树与文件读取（ISO/原盘）
- [x] `playback.files/{file_id}/bluray` 与 clip 读取
- [x] `playback.files/{file_id}/trickplay` 索引与雪碧图（禁用 OCR 部分）
- [x] `playback.sessions/{session_id}` HLS/诊断/分段/停止（会话骨架；真实转码 Worker 在 M4.3 接入）

### M4.3 转码会话与 Worker
- [ ] `transcode-worker/config` GET/PUT、`status`、`devices/{device_id}/config`
- [ ] `transcode-worker/sessions/{id}/source|source.ffconcat|poster|clips/{index}|artifacts/{name}`
- [ ] 本地转码会话管理：ffmpeg/ffprobe 进程组回收、并发上限、缓存保留策略
- [ ] `playback` 五档决策接入真实 HLS 会话生成；远程 Worker 注册与心跳

### M4.4 Jellyfin 全量
- [ ] 11 条未注册 protected 模板（双前缀）：ActiveEncodings、Download/File、Similar、Persons、GroupingOptions、Trickplay、字幕流
- [ ] UserPlayedItems/UserFavoriteItems 与网页 marks 共用落库逻辑
- [ ] Playing/Progress/Stopped 与 playback progress 共用落库逻辑
- [ ] 播放会话/进度写入、收藏写入、HLS 端点

### M4.5 字幕与媒体文件
- [ ] `DELETE libraries/files/{file_id}/subtitles`
- [ ] `GET libraries/files/{file_id}/subtitles/preview`
- [ ] `POST libraries/files/{file_id}/subtitles/timing-calibration`
- [ ] `GET libraries/files/{file_id}/original`、`/thumb`
- [ ] `GET items/{id}/segments`、`/relations`、`POST chapter-images`（整库/条目）
- [ ] PGS 转换（seconv + Tesseract）与内嵌字幕提取（无 ASR）

### M4.6 分享与集合
- [ ] `shares.list` / `shares.revoke`、集合分享 `collection.share.*`
- [ ] 公开访问 `/api/v1/share/{slug}/*`：探测/解锁、条目/合集/分集/图片/播放决策/进度/会话
- [ ] `collections` 12 条 CRUD/条目/封面/图廊/系列/排序

### M4.7 reels 与 drives
- [ ] `reels` 8 条：feed/facets/preview/clip 流/策略/统计/事件/清理
- [ ] `drives` 14 条：账号/登录/目录/设置/状态/刷新，接入网盘适配器
- [ ] `libraries` M4 扩展：章节图/片段/关系与缓存产物

### M4.8 收尾
- [ ] 冻结契约测试：M4 路由全部挂载、无移除路由回归
- [ ] Python 差分/端到端验收（本地 4C8G 风格场景）
- [ ] 更新 `docs/rewrite-go/architecture.md` M4 状态与已知差异

## 当前实现备注（M4.1 第一批）

- 路由文件：`server/internal/httpapi/m4_playback.go`，测试：`m4_playback_test.go`。
- 已注册：`playback.policy.show|set`、`playback.auto-skip.set`、`playback.auto-skip.intro.set`、`playback.marks.get|set`、`playback.progress`、`playback.history.clear`。
- 已知暂缺（对应任务仍保留）：`playback.policy` 的硬件后端探测返回空（尚无 ffmpeg/硬件探测管线）；`playback.progress` 尚未接活动页实时会话表与 webhook/domain_event；轨记忆暂时直接记录上报值（未实现默认轨判断后清空）；`playback.history` 查询、活动/统计、同步、viewings、fonts/disc/bluray/trickplay、HLS/Worker、Jellyfin 11 条、分享与集合、reels/drives 尚未开始（第三批已完成活动/统计/同步等，见下）。

## 当前实现备注（M4.1 第二批）

- 路由文件：`server/internal/httpapi/m4_playback_more.go`，测试：`m4_playback_more_test.go`。
- 已注册：`playback.history`、`playback.viewings`、`playback.metric.report`、`playback.client-log`、`playback.device.revoke`、`playback.stats`。
- 已知暂缺：QoE `begin_attempt` 后台建行、内存 ServeTally 取流统计、metrics 事件发布与 `purge_expired` 清理尚未实现（当前以 `finish_attempt` 合并落库为主）；`playback.viewings` 尚未发布 playback 事件、未接实时 activity 会话与片尾/outro `completion_options`（仅按进度阈值判定）；`playback.device.revoke` 尚未中断实时会话/取流；`playback.client-log` 仅记录日志不落库；`stats/watch`、`stats/qoe`、`favorites`、同步、活动等由第三批补齐（见下）。

## 当前实现备注（M4.1 第三批，剩余 10 条）

- 路由文件：`server/internal/httpapi/m4_playback_extra.go`（hardware/gallery/activity/activity.end/attempt.get/qoe）、`m4_playback_hwprobe.go`（硬件探测）、`m4_playback_runtime.go`（客户端解析与内存活动注册表）、`m4_playback_watchstats.go`、`m4_playback_gallery.go`、`m4_playback_sync.go`。
- 测试：`m4_playback_extra_test.go`、`m4_playback_watchstats_test.go`、`m4_playback_gallery_test.go`、`m4_playback_sync_test.go`、`m4_playback_runtime_test.go`（真实 SQLite seed + 注册表单测）；`make -C server fmt-check vet lint test` 通过。
- 已注册：`playback.hardware.probe`、`playback.favorites.gallery`、`playback.activity`、`playback.activity.end`、`playback.attempt.get`、`playback.stats.watch`、`playback.stats.qoe`、`playback.sync.catalog`、`playback.sync.import`、`playback.sync.state`；`playback.policy` 改用真实探测结果。
- 硬件探测：按 `hwprobe.py` 本地后端顺序 `vaapi,qsv,nvenc,videotoolbox`，检查 ffmpeg encoders 与设备节点，进程内缓存且 `refresh=true` 强制重测；未接入真实转码/编码基准。
- 活动注册表：`SESSION_TTL_SECONDS=300`、`END_GRACE_SECONDS=60`、8 秒速率窗口、会话身份保留/结转语义已对照 `movieclaw_playback/activity.py` 并有独立单测。
- 已知差异：无转码/导出管理器，活动记录 delivery 仅按 direct/null 推断，`activity.end` 只清会话与进入拒绝窗口，无法中断真实取流/转码，下载导出分支缺失；`unregister_stream`/`restore_session` 已实现并测试但尚未接入实际文件服务；gallery 标题排序无拼音服务（仅小写比较）；`playback.viewings` 尚未接活动会话；sync 路由当前仅管理员可调用（插件 host-op 独立授权模型未移植），导入 source 固定 `api`，`expected_member_created_at` 不校验未来时间（与 Python `AwareDatetime` 一致）。

## 当前实现备注（M4.2）

- 路由文件：`m4_playback_files.go`（fonts/disc/bluray/trickplay）、`m4_playback_sessions.go`（会话/HLS/诊断/心跳/停止），原盘解析在 `m4_playback_disc.go`（MPLS 主片选择、CLPI EP_map、目录树、UDF ISO 只读读取与按窗口 Range 供字节）。
- 配置：`server/internal/config/config.go` 新增 `TranscodeDir`、`PlaybackSubsCacheDir`、`TrickplayCacheDir`，环境变量 `MOVIECLAW_TRANSCODE_DIR`、`MOVIECLAW_PLAYBACK_SUBS_CACHE_DIR`、`MOVIECLAW_TRICKPLAY_CACHE_DIR`，默认落在数据目录的 `transcodes/`、`cache/playback-subs/`、`cache/playback-trickplay/`。
- 字体：`fonts` 列表/下载沿用播放流 token，缓存目录存在时直接命中；抽取按 `ffprobe` 附件流序号 + `ffmpeg -dump_attachment:t:<k>` 一次性抽到临时目录后原子替换，文件名走 `safe_font_name` 白名单（只从缓存目录取文件，拒绝路径穿越）。
- 原盘：`disc` 与 `bluray` 仅接受对应容器类型，目录树与白名单路径校验、剪辑清单入口点空则 `clipInfoUnreadable`、ISO 蓝光按 UDF 逻辑扇区读取并以窗口 Range 合并输出；错误键沿用既有 i18n。
- 缩略图：`trickplay` 读 `index.json`，无索引返回全字段默认 `ready=false` 并在后台按策略生成（`-skip_frame nokey -readrate 4`、`fps=1/10,scale=320:-2,tile=10x10`），单飞去重、原盘跳过；雪碧图文件名 `sprite_%03d.jpg` 白名单。
- 会话：`POST /playback/sessions` 在 tier>0 且 `outcome=plan` 时创建会话并签发绑定 `session_id` 的 token，返回 `index.m3u8`/`master.m3u8` 与字幕 URL；HLS 为 VOD/fMP4，支持 `?from=start`、字幕组 `sub{i}.m3u8`、诊断视图（错误文本脱敏 secret）、心跳、停止与归属校验。
- 测试：`m4_playback_files_test.go`（字体缓存/路径校验、原盘目录与 MPLS/CLPI manifest、UDF ISO 有无元数据分区两种布局、trickplay 索引与雪碧图）、`m4_playback_sessions_test.go`（真实 SQLite seed 会话全链路、HLS/sub/diagnostics/ping/stop、跨会话 token 隔离、诊断脱敏）；`make -C server fmt-check vet lint test` 通过。
- 已知差异：M4.2 的会话分片/init 在请求时按需写入占位文件，真实 ffmpeg 进程组、关键帧/均匀分片规划与远程 Worker 下发在 M4.3 接入；`verify_stream_token` 暂未携带设备标识，因此 `activity.device_ended` 的拒绝窗口尚未在这些取流端点生效；`progressive` 边产出边送、QoE 字节计量与远程 Worker 诊断字段待 M4.3；已知当前环境的 `make -C server ci` 中 `contract` 步骤因缺少 `../.venv/bin/python` 无法运行，非代码问题。
