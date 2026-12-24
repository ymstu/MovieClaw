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
- [x] `transcode-worker/config` GET/PUT、`status`、`devices/{device_id}/config`
- [x] `transcode-worker/sessions/{id}/source|source.ffconcat|poster|clips/{index}|artifacts/{name}`
- [x] 本地转码会话管理：ffmpeg/ffprobe 进程组回收、并发上限、缓存保留策略
- [x] `playback` 五档决策接入真实 HLS 会话生成；远程 Worker 注册与心跳

### M4.4 Jellyfin 全量
- [x] 11 条未注册 protected 模板（双前缀）：ActiveEncodings、Download/File、Similar、Persons、GroupingOptions、Trickplay、字幕流
- [x] UserPlayedItems/UserFavoriteItems 与网页 marks 共用落库逻辑
- [x] Playing/Progress/Stopped 与 playback progress 共用落库逻辑
- [x] 播放会话/进度写入、收藏写入、HLS 端点

### M4.5 字幕与媒体文件
- [x] `DELETE libraries/files/{file_id}/subtitles`
- [x] `GET libraries/files/{file_id}/subtitles/preview`
- [x] `POST libraries/files/{file_id}/subtitles/timing-calibration`
- [x] `GET libraries/files/{file_id}/original`、`/thumb`
- [x] `GET items/{id}/segments`、`/relations`、`POST chapter-images`（整库/条目）
- [x] 内嵌文本字幕提取（无 ASR）；PGS 转换（seconv + Tesseract）随已移除的预览/生成路由不再提供（见备注）

### M4.6 分享与集合
- [x] `shares.list` / `shares.revoke`、集合分享 `collection.share.*`
- [x] 公开访问 `/api/v1/share/{slug}/*`：探测/解锁、条目/合集/分集/图片/播放决策/进度/会话
- [x] `collections` 12 条 CRUD/条目/封面/图廊/系列/排序

### M4.7 reels 与 drives
- [x] `reels` 8 条：feed/facets/preview/clip 流/策略/统计/事件/清理
- [x] `drives` 14 条：账号/登录/目录/设置/状态/刷新（休眠语义，未接入网盘插件运行时）
- [x] `libraries` M4 扩展：章节图/片段/关系与缓存产物

### M4.8 收尾
- [x] 冻结契约测试：M4 路由全部挂载、无移除路由回归
- [x] Python 差分/端到端验收（本地 4C8G 风格场景）
- [x] 更新 `docs/rewrite-go/architecture.md` M4 状态与已知差异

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


## 当前实现备注（M4.3）

- 路由/实现：`m4_transcode_worker.go`（远程转码配置、设备并发上限、数据面 source/ffconcat/clip/poster/artifact、grant、上传台账与诊断失败补片）、`m4_transcode_ws.go`（最小 RFC6455、Worker 注册表、选择/排序/限流/速度 EWMA、能力与任务消息处理）、`m4_transcode_command.go`（本地/远程 ffmpeg HLS 与渐进 fMP4 命令装配）、`m4_session_runtime.go`（本地进程组、并发/磁盘配额、远程派单/等待/seek 重启/分段等待、回收节流与断连统计）、`m4_transcode_cache.go`（计划指纹目录复用、manifest 台账、冷缓存保留期与配额淘汰）、`m4_playback_exec.go`（本地/远程执行后端选择、HEVC 输出、P5 Dolby Vision caveat、下行带宽降档）、`m4_playback_sessions.go`（会话资产/渐进分片流式响应、主/子播放列表、诊断字段、心跳/停止）。
- 远程协议：Bearer `scope=transcode` 设备令牌握手；先判凭证再判远程转码开关，固定中文 1008 理由；hello 10 秒超时、协议版本 1 严格校验、能力声明解析与限流；`worker.configure` 与 HTTP 并发上限落库 `playback.worker_limits`，`server_config` Worker 推送 `worker.config`（3 秒超时/失败注销并 1012）；同 ID 重连替换旧连接并标记任务失败，断线与配置变更按 1012/1008 关闭。
- 数据面：source 本地 Range/MIME/no-store、STRM 解析失败 404、内网/带 headers 时服务端转发（透传 Range 与指定 headers，上游不可达映射 503 JSON + `Retry-After: 2`，115 403 映射 503，上游 4xx 不声明未发送长度）、原盘 ffconcat/按窗口 clips（蓝光 `video/MP2T`、DVD `video/MP2P`）、poster 本地刮削资产优先否则 TMDB w500 302；artifact 整段与渐进 part 上传均走白名单/grant/attempt/任务终态/会话目录校验，临时文件原子替换、Content-Length 校验、413/499/507/503 语义、24 条上传台账、成功清理同段旧 partial、`job.artifact_failed` 失败补片与 `job.timeline` 合并（`w_` 前缀、最多 64 条）。
- 会话：VOD 均匀分段计划、起播吸附、并发上限（硬件 3/软件按核数 1–4、remux 4）、最低磁盘与自动配额、进程组 SIGTERM→3 秒 SIGKILL、stderr 尾 40 行、VOD 0.3 秒快速失败、远程 8 秒接单/30 秒播放列表等待、seek 强制重启与补片次数限制、渐进分片流式响应（no-store / `X-MovieClaw-Partial-Segment: 1`，作废与断连不发正常结束）、诊断包含远程 Worker/任务状态/时间线与脱敏。
- 测试：`m4_transcode_worker_test.go` 以真实 SQLite seed + 临时媒体文件覆盖配置 GET/PUT/校验/issue 渲染、设备并发上限与状态、WS 握手拒绝/hello/心跳/改名/限制推送/配置变更断开、远程派单 `job.start` 参数与 grant 隔离、source Range、artifact 正常/超限/渐进上传/任务结束拒绝、诊断与停会话清理、缓存 manifest 认领/保留/错误删除/冷目录淘汰；`m4_playback_sessions_test.go` 保留并验证本地占位会话全链路。
- 已知差异/待后续：Go 无 WebP 编码依赖，poster 当前直接返回原图或 TMDB w500 302，未生成 328px `poster-card` webp 变体；未移植 DVD 目录/ISO 解析与 copy 档关键帧索引/`probe_keyframe_before`，统一分段计划覆盖当前转码会话；`decide` 接口仍走简化决策视图（未接与 session 完全一致的执行后端/带宽降档/HEVC 输出选择）；受 Go 侧缺少网盘 `sources.stream_target` 与 `mounted_redirect` 适配器影响，非 local_bytes 源仍返回 `sourceOffDisk`；测试环境 `make -C server ci` 的 `contract` 步骤因缺少 `../.venv/bin/python` 仍不可运行。

## 当前实现备注（M4.4）

- 路由/实现：`m4_jellyfin.go`（Persons/Search Hints/Similar/MediaSegments/合集与 BoxSet/虚拟媒体库/Download/ActiveEncodings/Trickplay 图片）、`m4_jellyfin_playstate.go`（Playing/Progress/Stopped/PlayingItems/收藏/已看与 playback_log）、`m4_jellyfin_hls.go`（master/main/init/分段与转码会话停止）、`m4_subtitles.go`（外挂字幕读取、GBK→UTF-8 与 srt/vtt/ass 转换）、`m4_track_policy.go`（默认轨策略、轨记忆与默认轨上报过滤）、`m4_transcode.go`（协商解析、TranscodingUrl、码率/TS 档位、原盘转码 URL、内封字幕投递、Trickplay manifest）、`m1_jellyfin*.go`（双前缀鉴权门控、详情/列表 DTO、取流与活动恢复、下载/播放状态接线）。
- 测试：`m4_jellyfin_test.go` 以真实 acceptance SQLite seed + 临时媒体文件覆盖 PlaybackInfo 码率协商与 HLS 全链路（master/main/init/segment/停止）、Infuse TS profile、强制转码音轨 copy、无软件转码回退、直连位率适配与 ISO 不转码、外挂字幕 GBK/VTT/别名/无 ticks/内嵌 404/鉴权/成员可见性/轨记忆与默认轨过滤、Trickplay 字段门控与图片路由、Stream 预缓存不建会话/停止不复活/重启恢复 300 秒窗口/管理员结束拒绝、播放进度与坏位置值/收藏与已看落库/不可见库丢弃、Persons 与 Search Hints、合集/BoxSet/虚拟媒体库/钉选排序分页、内置「我的收藏」BoxSet、MediaSegments、Download/File Range 与 ActiveEncodings、原盘单剪辑 m2ts 直出与多剪辑 concat HLS；`go build ./...` 与 `make -C server fmt-check vet lint test` 通过。
- 已知差异/待后续：内嵌字幕不做真实抽取（`/Subtitles/{embedded}` 返回 404 空 body，外挂字幕为真实读取与转换）；无 Python 的 `ensure_strm_spec`、`direct_play_byte_patches` 与精确关键帧索引，统一走现有 Go 决策/会话运行时的均匀分段与占位/Worker 分片；受缺少网盘 `sources.stream_target`/`mounted_redirect` 适配器影响，非 `local_bytes` 源下载/取流返回不可用/404；硬件策略按本地探测 + 远程 Worker 分段能力判定，TS 仅在本机硬件或远程 mpegts Worker 可用时计为硬件；DVD 目录/ISO 原盘解析仍沿用 M4.2/M4.3 的蓝光范围；测试环境 `make -C server ci` 的 `contract` 步骤因缺少 `../.venv/bin/python` 仍不可运行。

## 当前实现备注（M4.5）

- 路由/实现：`m4_media.go`（媒体文件 original/thumb、`/images/assets/*`、`/images/people/*`、9 条 M4.5 路由注册）、`m4_media_subtitles.go`（外挂/内嵌文本字幕预览、删除、时间轴校准、内嵌抽取缓存与失败记忆）、`m4_media_relations.go`（片段与下载关系）、`m4_media_chapters.go`（章节详情投影、懒触发、整库/条目章节图任务入口）、`internal/library/chapters.go`（章节合成/有效章节、抓图计划与完整性、ffprobe/ffmpeg 抓帧、HDR/DV 滤镜链、章节图任务、开关收放、孤儿目录清理）、`internal/library/views.go`（库视图 `chapter_job` 投影与 `blocked` 活跃状态）、`internal/jobs/jobs.go`（`RequestCancelReason` 带 i18n 原因取消）、`m2_library_writes.go`（库更新开关联动）。
- 测试：`m4_media_test.go`（original/thumb/资产/头像）、`m4_media_subtitles_test.go`（预览/删除/内嵌抽取调度与失败记忆/校准/解析器）、`m4_media_relations_test.go`（片段与关系）、`m4_media_chapters_test.go`（真实 SQLite seed + 临时媒体/伪 ffprobe/ffmpeg：详情章节投影与开关隐藏、合成章节、懒触发补探与抓图、整库/条目任务入口去重与执行、`chapter_job` 投影、开关取消/补排、错误码）、`internal/library/chapters_test.go`（合成/有效章节、抓图计划/墓碑完整性、滤镜链、缺失 ffmpeg 保持 NULL）。`make -C server fmt-check vet lint test` 通过。
- 已实现：外挂字幕读取与 GBK→UTF-8、SRT/VTT/ASS 转换、内嵌文本字幕 ffmpeg 抽取缓存、删除与时间轴校准；original/thumb 可见性与 Kodi 缩略图发现；`/images/assets/*` 路径包含与条目可见性、`/images/people/*`；片段输出与中文片头吸附；下载关系聚合；章节内嵌探测（`ffprobe -show_chapters`）、合成章节、HDR/DV 色调映射滤镜链、抓图墓碑与单文件预算、详情 `file.chapters`（`index/start_ms/end_ms/frame_ms/title/synthetic/image_url`）与 `chapters_pending` 懒触发、整库/条目 `chapter_images` 持久化任务与进度/断点续跑、`chapter_job` 库列表/详情投影（含 `blocked` 与 `stopping`）、库「生成章节」开关开→关取消整库任务/关→开补排（改根路径待重扫或不可播库不排）。
- 已知差异/待后续：冻结 OpenAPI 中 `library.subtitles.preview-generation` 与 `library.subtitles.generate` 保持移除（404），因此 PGS 的 seconv/Tesseract 转换与字幕生成不在 Go 提供；网页端 `handleSubtitles` 仍为占位，Jellyfin 外挂字幕读取/编码规范化/格式转换为真实实现，内嵌文本抽取已接入但无 ASR；original/thumb 的 `variants`/`w`/`size=screen` 变体忽略，`/images/proxy` 仍 404；章节图懒触发为进程内单飞去重（与 Python 一致，重启后靠台账未完成状态再次触发），扫描结束自动排整库章节作业与监听入库后的条目补图钩子尚未接入（当前 Go 扫描/入库管线未挂该背景作业钩子，留给 M4.7 库扩展）；整库章节任务与整理/转移的互斥通过查询活跃 `library.organize`/`library.transfer` 任务实现，未占用库 `target` 租约；测试环境 `make -C server ci` 的 `contract` 步骤仍因缺少 `../.venv/bin/python` 无法运行。

## 当前实现备注（M4.6 第一批：集合 CRUD/成员）

- 路由/实现：`server/internal/httpapi/m4_collections.go`（合集领域模型、规则求值、成员解析、视图缓存与 `collection.list/create/get/update/delete/items.list/items.add/items.remove/items.reorder` 9 条路由）；`m1_library.go` 的 `metaRecord`/`loadItem` 补充读取 `series_key`、`scraped_at`、`genre_ids` 供规则求值。
- 语义对齐：私有/不可见库 404、默认省略空合集、`include_empty`/`include_hidden`、创建校验（`nameRequired`/`ruleLibraryRequired`/`libraryMissing`）、`snapshot` 固化并清空规则、内置合集禁改规则/名单与删除落隐藏墓碑、手动成员幂等增删与拖拽排序（未给成员留末尾）、权限（超管全管；私有仅归属人；全家仅创建者；成员不能把他人合集改私有）、规则维度（genres 走 `genre_ids`、countries、decades 优先 `release_date` 年份、watch、rating_gte、runtimes、languages、resolutions、hdr、stock、series_key，未知字段忽略）、内容型合集缓存 `member_count_cache`/`cover_head_cache` 且分级受限观看者实时求值、封面素材取前 3 张（本地海报优先，TMDB 兜底且不继承 blur）、规则驱动成员按 confirmed/在架口径（排除回收站、待识别、忽略文件）。
- 测试：`server/internal/httpapi/m4_collections_test.go` 以真实 acceptance SQLite seed 覆盖手动 CRUD/幂等增删/排序分页、规则维度与 `genre_ids`/`release_date` 口径、snapshot、内置收藏与隐藏墓碑、权限/私有可见性/不可见库、内容分级绕过缓存；`make -C server fmt-check vet lint test` 通过。
- 待后续：`collection.cover`/`gallery`/`series`、合集分享与 `shares.*`、公开 `/api/v1/share/{slug}/*`（含播放）尚未实现，继续按小步闭环补齐。

## 当前实现备注（M4.6 第二批：合集封面/图廊/系列）

- 路由/实现：`server/internal/httpapi/m4_collections_media.go`（`collection.cover`、`collection.gallery`、`collection.series.get`）。封面按观看者权限解析前 4 个成员（指定封面不在前 4 时单独反查并前置），本地海报资产校验在 `metadata/images` 根下，素材指纹（路径+mtime）决定缓存文件 `library-covers/collection-{id}-{md5}.jpg` 与 ETag；支持 `If-None-Match` 304、`Cache-Control: private, no-cache` 与 `w` 宽度参数（按 Python 宽度阶梯 160..3840 向上取档，输出 JPEG）。
- 图廊复用 `buildFavoriteGalleryGroups`，按作品分页（默认 24、上限 100）、排序与合集成员一致，单库合集落点固定本库、跨库合集按可见库顺序选落点，成员收藏态按当前观看者计算。
- 系列合集懒加载 TMDB `collection/{id}`（语言取库级 `ITEM_SCOPED_OVERRIDABLE` 合并后的有效刮削语言），按 `release_date`（缺失排末）与 `tmdb_id` 排序后写入 `series_parts`/`series_image` 快照，后续请求不再访问上游；`owned_count` 按本库在架电影条目（`kind=movie`、`state != trashed`）匹配 TMDB id，`subscribed` 取现有 `subscription` 行，已入库部分优先本地海报否则 TMDB `w500`；非系列/非 `tmdb:` 系列/上游失败均返回 `available=false` 且不写快照。
- 测试：`server/internal/httpapi/m4_collections_media_test.go`（真实 SQLite seed + 临时 JPEG 素材：封面拼贴尺寸/ETag/304/w 变体/指定封面重排/不可用/私有/内容分级；图廊成员、收藏态、分页、排序与校验；系列 TMDB 假上游懒加载/快照复用/已入库与订阅标记/本地系列/上游失败/私有可见性）；`make -C server fmt-check vet lint test` 通过。
- 已知差异：Go 拼贴图为简化构图（纯色深底 + 居中最多 4 张 cover 裁剪海报，未实现 Python Pillow 的氛围模糊底/灯箱/圆角/倒影）；Go 无 WebP 编码，`w` 派生图以 JPEG 返回（Python 为 WebP），且未做磁盘派生缓存；拼贴只解码 JPEG/PNG/GIF，WebP 本地海报会被跳过；`collection.cover` 仍只支持 GET（封面选择由数据行 `cover_item_id` 驱动，无独立写接口）。

## 当前实现备注（M4.6 第三批：合集分享与分享列表/撤销）

- 路由/实现：`server/internal/library/share.go` 增加合集有效分享查询/创建、全部有效分享列表（未撤销且未过期、id 倒序）与按 id 查询；`server/internal/httpapi/m2_share.go` 的 `shareView` 支持合集分享视图（标题取合集名、`item_count` 实时解析成员、条目字段为 null）；`server/internal/httpapi/m4_share_collections.go` 实现 `collection.share.get/create/revoke`、`shares.list`、`shares.revoke`。
- 语义对齐：合集分享前置校验合集存在且所属库可见（不存在 `errors.collections.missing`、库不可见 `errors.library.configMissing`）；同一合集已有有效分享时返回 `SHARE_EXISTS` 与 `library.shares.collectionAlreadyShared`，否则生成 16 字符 slug 并按 `library.shares.created` 返回；撤销幂等并递增 `password_version`；`shares.list` 跳过已删除目标（404）并按 id 倒序返回条目/合集两类分享；`shares.revoke` 按 id 撤销，缺失返回 404 `errors.share.missing`，存在时恒返回 `{revoked:true}`；路由按冻结 OpenAPI 的管理区权限由全局 guard 强制管理员访问。
- 测试：`server/internal/httpapi/m4_share_collections_test.go`（真实 SQLite seed：合集分享生命周期/重复创建/幂等撤销/规则合集成员数实时变化/校验与路径 422/缺失合集/成员访问 403；分享列表含条目与合集视图、过期过滤、按 id 撤销、重复撤销、缺失与非法 id）；`make -C server fmt-check vet lint test` 通过。
- 待后续：公开 `/api/v1/share/{slug}/*` 访客通道（探针/解锁 Cookie/合集与条目详情/分集/图片与资产/播放会话与进度）尚未实现。

## 当前实现备注（M4.6 第四批：公开分享访客通道（非播放））

- 路由/实现：`server/internal/httpapi/m4_share_public.go`（公开分享探针/解锁、合集/条目/分集投影、作品本地美术图、刮削资产、人物头像、图片代理、文件缩略图）、`m4_share_image_proxy.go`（带 SSRF 防护的远程图片代理）、`internal/library/share.go`（`ShareBySlug`、`TouchShareView`）、`internal/auth/auth.go`（导出登录限流检查/记录/重置供分享密码复用）、`internal/httpapi/httpapi.go`（支持自定义 Path 的 Cookie 属性拼装）。
- 语义对齐：不存在/已撤销分享 404 `SHARE_NOT_FOUND`，已过期 404 `SHARE_EXPIRED`；有密码时除探针/解锁外全部先做解锁校验（401 `SHARE_LOCKED`），解锁请求体校验、错误密码计数与 429 `TOO_MANY_ATTEMPTS` 映射 `errors.share.rateLimited`、成功后签发仅限 `/api/v1/share/{slug}` 的 HttpOnly SameSite=Lax `movieclaw_share` Cookie（有效期取分享剩余时间且封顶 7 天，Secure 跟随 `session_cookie_secure`）；条目分享忽略 `item`、合集分享必须给 `item` 且实时按合集当前成员校验，移出成员/规则变化立即失效；`share.item` 投影剥离路径/库/管理字段并改写海报、背景、头像、章节图与缩略图地址；`share.collection` 返回实时成员与改写后的海报；`share.episodes` 校验季号并改写剧照地址；`share.artwork`/`share.asset`/`share.person-avatar`/`share.thumb` 按分享范围、库可见性与本地素材真实读取；`share.image-proxy` 仅允许 http/https 标准端口、拒绝 IP 字面量与内网/私有解析结果（放行 fake-IP `198.18.0.0/15`，逐跳重校验最多 3 跳），校验 `image/*` 与 15MB 上限，按域名注入豆瓣 Referer 与浏览器 UA。
- 测试：`server/internal/httpapi/m4_share_public_test.go` 以真实 acceptance SQLite seed + 临时媒体/素材文件覆盖探针/解锁 Cookie 路径与属性/错误密码限流/过期撤销失效/分享 Cookie 不能访问业务路由；条目投影字段白名单、内部 URL 与路径剥离、章节图与 TMDB 代理地址改写、合集与条目视图计数、分集校验与改写；合集实时成员与规则变化；本地美术图/资产/头像/缩略图范围与错误码；图片代理参数校验、SSRF/重定向/类型/体积/上游错误映射；`make -C server fmt-check vet lint test` 通过。
- 已知差异/待后续：分享详情复用 M1 条目详情投影，`local_meta.director_credits`/`actors` 仍为空（头像接口本身可用）、外挂字幕文件未合并进 `subtitle_streams`、`buildEpisodes` 的 `still_url` 恒为空（改写逻辑已接入）；`share.image-proxy` 不实现 `w`/`variant` 派生图（参数仅校验），返回原图；`share.artwork`/`share.asset`/`share.thumb` 忽略 `w` 派生宽度；`share.collection` 复用合集成员解析，规则/成员解析仍沿用本批第一批的在架口径（排除回收站、待识别、忽略文件）；公开分享播放路由（`share.playback.*`、进度与会话）待下一批。

## 当前实现备注（M4.6 第五批：公开分享播放）

- 路由/实现：`server/internal/httpapi/m4_share_playback.go` 注册并实现 8 条公开播放路由（`share.playback.decide`、`share.playback.session.start/ping/stop/diagnostics`、`share.playback.progress`、`share.playback.item/episodes`）；`sharePlaybackHandler` 统一做分享有效性与解锁 Cookie 校验后把分享主体注入请求上下文并转调既有播放处理器；`internal/auth/auth.go` 增加 `ShareGrant` 与分享主体（成员 id `-1`，`OwnerID=-1`）；`internal/library/library.go` 的可见库集合支持分享主体（条目分享仅授权库，合集分享沿用管理员可浏览库）；`m1_playback.go`/`m4_playback_sessions.go` 的取流 token 增加可选 `sh` 分享 id，签发时有效期收窄到分享剩余时间（至少 1 秒），验签时回查分享仍有效，分享 token 的 stream/subtitles 不再走成员库可见性检查，字幕播放列表重签 token 继续携带 `sh` 并保留分享到期上限；`m4_playback.go` 抽出 `playbackWebDeviceIDFor` 供访客设备标识 `web--1-<browser>` 复用。
- 语义对齐：`share.playback.decide/session.start` 先按 `_assert_decide_payload` 校验目标（`file_id` 缺失/媒体条目为空/条目分享跨库 → 404 `errors.share.fileMissing`，未给目标 → 404 `errors.share.noPlayableFile`，条目不在分享范围 → 404 `errors.library.itemMissing`），随后复用既有决策/起播逻辑，分享访客会话按成员 `-1` 隔离；`ping`/`stop` 只允许操作访客自己的会话（成员会话对访客不可见，反之亦然）；`diagnostics` 先过分享访问门控再验会话 token；`share.playback.progress` 仅维护活动页实时会话，不写 `playback_state`/`playback_log`，响应 `ended_by_admin` 反映管理员结束窗口，`stop` 清理会话；`share.playback.item` 校验分享范围、解析可见库归属、海报地址改写为分享通道并强制 `seasons=null`；`share.playback.item.episodes` 校验季号 `>=0`、按分享范围与可见库解析并改写 `still_url`；锁定分享除探针/解锁外一律 401 `SHARE_LOCKED`，过期/撤销分别返回 `SHARE_EXPIRED`/`SHARE_NOT_FOUND`，撤销后已签发的取流 token 立即失效。
- 测试：`server/internal/httpapi/m4_share_playback_test.go` 以真实 acceptance SQLite seed + 临时媒体文件覆盖条目/合集分享的播放条目与分集作用域、季号校验与投影；决策/起播的文件与条目作用域错误、跨库文件拒绝、直出 token 携带 `sh`/`m=-1`、取流与字体下载、撤销/过期后 token 失效、转码会话起播/心跳/诊断/停止及与成员会话隔离；访客进度只进活动页、活动页显示「分享访客」、管理员结束后的 `ended_by_admin` 与 `stop` 清理；密码锁定门控、过期/撤销访问与临期分享 token 有效期收窄；`make -C server fmt-check vet lint test` 通过。
- 已知差异：`share.playback.item.episodes` 复用 `buildEpisodes`，`still_url` 仍恒为空（改写逻辑已接入）且分集查询沿用按条目聚合口径；`share.playback.progress` 的 `stop` 只结束实时会话，不主动中断仍在读取的字节流（与既有成员进度 `stop` 的 Go 实现一致）；分享会话起播未额外接管理员结束拒绝窗口（沿用既有 Go `handlePlaybackSession` 行为）；`share.playback.item` 复用 `loadItem` 投影，条目缺失错误沿用 Go 既有键；网页端 `handleSubtitles` 仍为占位，分享取流 token 仅完成验签/分享存活/文件绑定检查。

## 当前实现备注（M4.7 第一批：reels 刷片/筛选/事件）

- 路由/实现：`server/internal/httpapi/m4_reels.go`（`reels.feed`、`reels.facets`、`reels.events` 3 条路由与事件校验落库）、`m4_reels_helpers.go`（筛选 SQL `_narrow`/`_filter_subquery`、观看状态、池与候选文件选择、Python 兼容 MT19937 加权顺序、音轨/字幕选择、条目装配与本地化、director/进度/收藏/已看口径、分段预算与后台补算/预热）、`m4_reels_segments.go`（分段缓存/unsupported 版本、台账时长回退、封面抓帧与黑场挪位）、`m4_reels_picker.go`（挑点规则移植）、`m4_reels_container.go`（Matroska/MP4 容器索引解析）、`internal/config/config.go` 增加 `ReelsCacheDir`/`ReelsClipsDir`、`internal/library/chapters.go` 导出 `FilterChainsForVideo` 供封面抓帧复用 HDR/DV 滤镜链。
- 测试：`m4_reels_test.go`（真实 acceptance SQLite seed + 临时媒体/缓存目录：feed 条目与片段字段、筛选与 facets 排除自身维度、其他库独立池/回退、事件落库与校验、字幕窗口与图形字幕、成员库可见性、本地化/导演/进度/收藏/已看、原盘与台账回退、unsupported 缓存记忆与旧记录重算、黑场挪位与封面清理、分页稳定、Python MT19937 输出对照）、`m4_reels_picker_test.go`（挑点规则、预取范围与 MP4 回看）、`m4_reels_container_test.go`（人造 Matroska/MP4 字节结构、截断/伪造/无索引情形）；`make -C server fmt-check vet lint test` 通过。
- 已知差异/待后续：reels 其余 5 条路由（preview、clips policy/stats/clear/stream）尚未挂载，将在后续批次补齐；光盘（bluray/dvd/iso）结构索引尚未移植，当前统一按台账片长回退；`reels.facets` 的 `stock`/`series_keys`/`actor` 等库筛选维度与 Python 同口径实现但未单独补 E2E；刷片字幕窗口 URL 指向 `/api/v1/playback/files/{id}/subtitles`，该路由当前仍为占位实现（见 M4.5 备注），真实内嵌字幕窗口抽取待后续补齐。

## 当前实现备注（M4.7 第二批：reels 大图预告）

- 路由/实现：`server/internal/httpapi/m4_reels_preview.go`（`GET /api/v1/reels/preview/{media_item_id}`），`m4_reels_picker.go` 恢复 `reelPrefetchFor` 供预告续播回忆复用预取范围。
- 语义：`assert_item_visible`（含库可见范围、`scrape_library_id` 回退、内容分级 404）→ 可播放库文件 → `source=resume` 从续播点往前 30 秒（少于 10 秒/已看完/无续播点回退 highlight，起点按关键帧 6 秒内对齐，剧集按 `season/episode` 定位单元）→ 否则与刷片同一挑点/缓存；预告强制 `play.subtitle=null`；无片源/无片长返回 `data=null`；参数 `source`/`season`/`episode` 校验与 Python 一致。
- 测试：`m4_reels_test.go` 增加 `TestReelsPreview*`（highlight 与 feed 片段一致与预取三段、resume 回忆/近开头/回退、剧集续播与下一集回退、原盘/坏片/无片长 null、成员库可见性 404、参数 422）。
- 已知差异/待后续：容器索引缓存暂未做 Python 的 8 项 LRU（每次调用解析，测试通过注入索引覆盖）；`modes` 含 `clip` 的片段预切分支已在第三批接入。


## 当前实现备注（M4.7 第三批：reels 片段预切）

- 路由/实现：`server/internal/httpapi/m4_reels_clips.go`（片段登记表与 sidecar 重建、ffmpeg 命令规格、切段/安装/响度补偿、四档队列与单路工作协程、整库计划/`reels.clips` 作业与断点续跑、两级开关 UI 偏好校验、`GET /api/v1/reels/clips/policy`、`GET /api/v1/reels/clips/stats`、`DELETE /api/v1/reels/clips`、公开令牌 `GET /api/v1/reels/clips/{file_id}/{start_ms}.mp4`、feed/preview 的 clip 分支）；`m4_reels.go` 挂载路由并把 `modes=clip` 接入 feed；`m4_reels_preview.go` 把 `modes` 传入并接入 clip 预告；`m4_playback.go` 返回 `reel_clips_progress` 并在开关切换时启动/停止预切；`m4_reels_helpers.go` 读取 `frame_rate`、`reelAssemble` 支持按文件输出 `mode=clip`/`clip_url`/`clip_size_bytes`/空 `prefetch`；`library/chapters.go` 导出 `FilterChainsForHDR` 供光盘切段使用；`httpapi.go` 初始化/关闭 clip 管理器并注册作业处理器；`internal/jobs/dispatcher.go` 支持 `ProgressUpdate.Message` 覆盖已渲染进度文案。
- 语义：管理员开关（`playback.policy.reel_clips_enabled`）与成员偏好（`ui_prefs` / 全局 `ui.preferences` 的 `reels.use_clips`）两级生效，只有客户端声明 `modes` 含 `clip` 且两级都开才进入 clip 模式；旧客户端 `modes=seek` 始终原片且 `clips=null`。开关打开即创建 `reels.clips` 作业（按池去重 `reels.clips:film|video`、`origin=user`）并排整库（近期观看/最近入库优先档 1，其余电影/剧集档 2，其他库档 3）；任务中心取消只停本轮并记 `user_cancelled`，重新执行恢复；关闭开关以 `system:reel-clips-disabled` 取消活跃作业并清队列（已切文件保留，删除由 DELETE 接口负责）；作业重启退回队列后从 `details.ready_at_start` 续算“新切”数并跳过已切条目。切段规格：宽不超过 1920、Lanczos 缩放、帧率 >31 折半、H.264 High/yuv420p/CRF 23/5000k/2 秒 GOP、bt709 标签、AAC 128k 48k 立体声、`loudnorm` + 首尾淡入淡出，带音轨时二次 `ebur128` 测量并补增益限峰；侧车原子写入、失败侧车 500 字原因、同文件重切清旧文件、换文件 id 清旧目录；流路由只验签名令牌+文件绑定，不登记播放活动。
- 测试：`server/internal/httpapi/m4_reels_clips_test.go`（真实 acceptance SQLite seed + 临时媒体/片段目录/伪容器索引/伪 ffmpeg：默认关闭与旧客户端、开启建作业与进度、作业进度/完成文案、取消/重试/不自动重排、调度器重启续跑、无剩余时不建空作业、clip feed 分页按抽样顺序不重不漏、空页进度、换源后重切、预告切好直出/未切排档 0/`source=resume` 走 highlight、clip 路由令牌/起点/跨文件 404、统计/关闭保留/删除清空、磁盘登记表重建与清理、队列四档/帧率/命令规格、两级开关成员隔离与旧偏好容错、伪 ffmpeg 真实切段安装/重切/失败与端到端预告排队后切出取流）；`make -C server fmt-check vet lint test` 通过。
- 已知差异/待后续：`/tips/*` 与“开启片段预切”建议未挂载（clip_tip 事件/失效逻辑不在 Go 范围）；入库后自动 `on_file_changed` 排档 1 的钩子尚未接入 Go 入库管线（扫描/入库后首次 feed/作业仍会补排）；DVD 光盘切段不支持（`discSourceForFile` 仅处理 bluray/iso，DVD 记为不可切）；`reelClipFeedPage` 未做 Python 的 `_warm_stills` 预热；`ui/preferences` 路由未挂载，偏好从成员表/全局设置行读取；测试用伪 ffmpeg 注入替代系统 ffmpeg/ffprobe，避免依赖测试机环境。

## 当前实现备注（M4.7 第四批：drives 休眠路由）

- 路由/实现：`server/internal/httpapi/m4_drives.go`（14 条 drives 路由全部挂载，均仅管理员可访问，成员 403 `errors.auth.adminRequired`）；`httpapi.go` 注册路由；`m4_drives_test.go` 以真实 acceptance SQLite seed 覆盖。
- 语义：Go 无 Python 插件运行时与网盘适配器，按休眠状态提供稳定契约：`GET /drives/backends` 返回空列表；`GET /drives/status` 返回 `{active:false, accounts:<drive_account 行数>}`；`GET/PUT /drives/settings` 读写 `drives.release` 设置（默认 `remove_download_tasks=true`，缺省/null 不改，错误类型 422，保存消息 `settings.drives.saved`）；`GET /drives/accounts` 由 `drive_account` 投影视图（`backend_title=backend`、`backend_available=false`、`accent_color=""`、缺省 `qps=1.0`/`daily_budget=5000`/`read_slots=2`、`*_custom` 标记非空列、`used_today=0`、cookie 登录详情本地化为 `settings.driveLogin.webLogin`、时间按 API UTC 格式、`credentials` 永不返回）；`PATCH /drives/accounts/{id}` 校验缺失账号 404 → 名称去空白非空并截断 60 字符（`nameRequired`）→ qps 0.1..20（`invalidRate`）→ daily_budget 100..1000000（`invalidBudget`）→ read_slots 1..10（`invalidSlots`），`reset` 在字段更新后清空对应列为 NULL，保存消息 `settings.drives.saved`；`DELETE /drives/accounts/{id}` 先查 `library_cloud_folder` 引用，被库使用返回 409 `errors.driveLogin.inUse`（库名去重消息列表 + `errors.driveLogin.librarySeparator`），缺失 404 `errors.drives.accountMissing`，成功 `{removed:true}` + `settings.drives.removed`；cookie/form/logins 登录入口校验载荷（必填字符串、`values` 字典、`options` 字典字符串值、`relogin` 整数）后因无后端返回 409 `errors.driveLogin.backendUnavailable`（参数 `type`）；已有账号 `refresh`/`dirs` 先判账号存在 404 再因无后端返回同一 409；`GET /drives/logins/{id}` 返回 404 `errors.drives.loginExpired`，`DELETE` 返回 `{cancelled:true}`；创建类登录路由按 Python 约定使用 201 状态辅助（休眠时实际返回 409）。库视图 `cloud_upload`/`cloud_folders` 保持 null。
- 测试：`m4_drives_test.go` 覆盖休眠状态/空后端/设置默认与持久化/类型校验、成员 403 与匿名 401、种子账号视图（默认与自定义值、cookie 详情、时间戳、凭据隐藏）、PATCH 字段/重置/截断/校验/404、DELETE 缺失/被引用/成功、refresh/dirs/登录入口 409 与缺失 404、登录查询 404/取消、载荷 422、英文文案与库云字段 null。
- 已知差异/待后续：不包含网盘插件运行时、真实后端探测/登录（扫码/表单/刷新/目录浏览/配额用量与状态刷新）、库云目录挂载/上传/下载/STRM 与取流适配器、下载任务清理钩子等生态；`/drives/logins` 无会话存储，登录查询恒为过期、取消恒成功；账号视图 `used_today` 恒为 0，`backend_available` 恒为 false；测试用伪工具注入避免依赖测试机 ffmpeg/ffprobe。

## 当前实现备注（M4.7 第五批：缓存管理与扫描章节钩子）

- 路由/实现：`server/internal/httpapi/m4_storage.go`（`GET /api/v1/app/storage`、`POST /api/v1/app/storage/{key}/clean`，均仅管理员可访问）；`internal/config/config.go` 补齐存储登记表所需的缓存/数据目录配置（`ImageCacheDir`、`OfflineExportsDir`、`PlaybackCuesCacheDir`、`AudioFingerprintDir`、`SiteConfigsDir`、`AgentWorkspaceDir`、`AgentSessionsDir`、`AgentSkillsDir`、`UpdatesDir`、`WebPortFile`）及 Python 同名环境变量默认值；`internal/httpapi/m2_jobs.go` 在 `library.scan` 成功后按库配置入队 `library.chapter_images`；`internal/library/writes.go` 的 `Meta` 读取 `extract_chapter_images`。
- 存储登记表：按 Python `services/storage/registry.py` 保留 22 个登记项（12 个缓存 + 10 个数据/状态），移除项 `models`、`cache.subtitle_gen`、`plugins.patch`、`plugins.local`、`plugins.boot`、`plugins.features`、`plugins.safe_mode` 不注册、不创建、不清理；旧目录原样留在磁盘上，Go 不把它们当作登记目录项输出。目录标题/摘要/说明按读者语言从 `settings.storage.directories.*` 读取（源默认值与 zh-Hans 文案一致，未登记键回落源默认值）。
- 统计语义：`usage` 从不阻塞，首次/`refresh=true`/清理标脏时在后台重算并立即返回旧快照与 `computing=true`；快照无 TTL，失败保留旧快照并保存原始错误，下次读取按读者语言渲染 `settings.storage.computeFailed`。体积按 lstat 统计且不跟随符号链接，数据库计入 `-wal`/`-shm`，`data_bytes` 含未登记条目；未登记扫描沿登记路径祖先容器下钻，数据库伴生文件视作已登记；磁盘总量/已用/可用由 `statfs` 计算。
- 清理语义：只删登记目录的直接子项、不删目录本身；`all` 与 `orphans` 前置校验顺序与错误键同 Python（未知键 404 `errors.storage.directoryUnknown`，禁止整体清空 400 `errors.storage.clearForbidden`，不支持孤儿清理 400 `errors.storage.orphanCleanupUnsupported`，请求体 `mode` 枚举由 422 校验拦截），错误参数按读者语言本地化；清理前探测 busy（活跃转码会话目录、`.part` staging、`fonts/` 下 `.part`）并计入 `skipped_busy`；孤儿判定按 `library_file.id`/`media_item.id` 前缀整数或演职员头像档位（全局 + 各库 `scrape_overrides` 合并后的 `profile_size`）；清理串行执行并在成功后标脏快照，返回 `removed`/`skipped_busy`/`freed_bytes` 与 `settings.storage.cleaned`。
- 扫描章节钩子：`library.scan` 成功后，若库 `extract_chapter_images=true` 且 `kind/source` 可播放（图片库不触发），以 `force=false`、`origin=system` 入队/复用 `library.chapter_images` 作业并唤醒调度器；扫描取消/失败不触发。入库监视（watch ingest）执行管线尚未实现，因此对应的入库后条目章节钩子暂不适用。
- 测试：`server/internal/httpapi/m4_storage_test.go`（登记表 22 项与中文/英文目录文案一致性及策略守卫；真实 acceptance SQLite seed + 临时目录：未登记发现与数据库伴生排除、统计字节/条目/数据合计、首次与刷新后台快照、无 TTL、清理标脏重算、读者语言切换不改变快照；清理 all/orphans、活跃转码/字体 staging busy 跳过、library_file/media_item/people 档位孤儿、禁止模式/未知键/移除键/校验错误与本地化；旧移除路径不被创建/清理；后台失败保留快照与错误按语言渲染；`library.scan` 触发章节作业并真实抽取章节图，关闭开关与图片库不触发；`make -C server fmt-check vet lint test` 通过）。
- 已知差异/待后续：Python 扫描任务结束后的跳过片头/片尾（skip-segments）与重复扫描自动入队钩子尚未接入 Go 扫描处理器；Python 存储面板的 `models` 等移除目录项按契约不注册、不输出；升级前遗留的移除特性路径（`data/models`、`data/cache/subtitle_gen`、旧插件文件/目录）被 Go 忽略，既不计入登记目录也不作为未登记条目上报，且不创建、不读取、不清理；`settings.storage.directories.models*` / `cacheSubtitleGen*` 等已移除文案键仍保留在冻结 locale 文件中但 Go 不读取；Go 未实现启动期未登记目录告警日志；测试使用临时目录与伪 ffmpeg/ffprobe，不依赖系统媒体工具。

## 当前实现备注（M4.8：契约冻结、端到端验收与文档收尾）

- 冻结契约：`server/internal/httpapi/m4_contract_test.go` 遍历 chi 路由与冻结 OpenAPI 547 操作，非豁免操作全部挂载、未挂载操作集合与显式 allowlist 精确相等，并校验 `contracts.RemovedRoutes` 未被重新注册；`make -C server fmt-check vet lint test` 通过。
- 端到端验收：新增 `server/acceptance/m4_e2e_probe.py`（stdlib），对 `seeddb -profile acceptance` 生成的临时库 + 运行中 Go 后端实跑 69 项检查：健康/spec 头、登录、播放策略/标记/进度、合集 CRUD/条目/合集分享与撤销、条目分享公开投影与撤销、`shares.list`、存储 22 项登记与移除项缺席、休眠 drives、reels facets、转码配置脱敏、媒体 segments/relations；本地实跑 `PASS checks=69 passed=69`。
- 差分扩充：`differential/smoke_requests.json` 增加只读 `m4` profile（合集/分享列表、drives 状态与设置、reels facets、转码状态共 6 个请求），`diff_harness.py --profile m4` 可用；本环境无 Python v0.54 参考依赖（无 `.venv`/FastAPI），live Python 差分未执行，仅对 Go 候选自校验 `PASS requests=6`；`selftest_acceptance.py` 20/20 通过。
- 文档：`docs/rewrite-go/architecture.md` 新增 3.11 M4 汇总与已知差异，更新第 5 节状态（Jellyfin 85 模板全覆，M5/M6 剩余）；4C8G 性能门槛仍留待 M6/独立验证，未在本机冒充 4C8G 达标。

