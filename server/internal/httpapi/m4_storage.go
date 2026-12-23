package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/contracts"
	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/config"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
)

const (
	storageGroupCache = "cache"
	storageGroupData  = "data"

	storageCostCheap     = "cheap"
	storageCostExpensive = "expensive"
	storageCostNone      = "none"

	storageOrphansLibraryFile = "library_file"
	storageOrphansMediaItem   = "media_item"
	storageOrphansPeopleTiers = "people_tiers"

	storageBusyFontsWithStaging        = "fonts_with_staging"
	storageBusyStagingDirs             = "staging_dirs"
	storageBusyActiveTranscodeSessions = "active_transcode_sessions"
)

// storageDirSpec mirrors services/storage/registry.py with removed entries omitted.
type storageDirSpec struct {
	Key         string
	Title       string
	Summary     string
	Description string
	Path        string
	Group       string
	RebuildCost string
	Clearable   bool
	Orphans     string
	Busy        string
}

type storageDirUsage struct {
	Key         string `json:"key"`
	Title       string `json:"title"`
	Summary     string `json:"summary"`
	Description string `json:"description"`
	Path        string `json:"path"`
	Group       string `json:"group"`
	RebuildCost string `json:"rebuild_cost"`
	Clearable   bool   `json:"clearable"`
	OrphanAware bool   `json:"orphan_aware"`
	Exists      bool   `json:"exists"`
	Bytes       int64  `json:"bytes"`
	Entries     int    `json:"entries"`
}

type storageUnregistered struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

type storageSnapshot struct {
	DataRoot     string
	DiskTotal    int64
	DiskUsed     int64
	DiskFree     int64
	CacheBytes   int64
	DataBytes    int64
	Dirs         []storageDirUsage
	Unregistered []storageUnregistered
	ComputedAt   int64
}

type storageUsageView struct {
	DataRoot     string                `json:"data_root"`
	DiskTotal    int64                 `json:"disk_total"`
	DiskUsed     int64                 `json:"disk_used"`
	DiskFree     int64                 `json:"disk_free"`
	CacheBytes   int64                 `json:"cache_bytes"`
	DataBytes    int64                 `json:"data_bytes"`
	Dirs         []storageDirUsage     `json:"dirs"`
	Unregistered []storageUnregistered `json:"unregistered"`
	ComputedAt   int64                 `json:"computed_at"`
}

type storageStateView struct {
	Usage     *storageUsageView `json:"usage"`
	Computing bool              `json:"computing"`
	Error     *string           `json:"error"`
}

type storageCleanResult struct {
	Key         string `json:"key"`
	Mode        string `json:"mode"`
	Removed     int    `json:"removed"`
	SkippedBusy int    `json:"skipped_busy"`
	FreedBytes  int64  `json:"freed_bytes"`
}

type storageManager struct {
	mu        sync.Mutex
	snapshot  *storageSnapshot
	computing bool
	stale     bool
	errMsg    string
	cleanMu   sync.Mutex
}

var storageComputeUsage = func(a *App) (*storageSnapshot, error) {
	return a.computeStorageUsage()
}

func newStorageManager() *storageManager {
	return &storageManager{stale: true}
}

func (a *App) registerM4StorageRoutes(r chi.Router) {
	r.Get("/api/v1/app/storage", a.handleStorageUsage)
	r.Post("/api/v1/app/storage/{key}/clean", a.handleStorageClean)
}

func (a *App) requireStorageAdmin(w http.ResponseWriter, r *http.Request, locale string) bool {
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return false
	}
	return requireAdminPrincipal(w, r, p)
}

func (a *App) handleStorageUsage(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if !a.requireStorageAdmin(w, r, locale) {
		return
	}
	refresh := false
	if raw := r.URL.Query().Get("refresh"); raw != "" {
		switch strings.ToLower(raw) {
		case "false", "0", "no", "off":
		case "true", "1", "yes", "on":
			refresh = true
		default:
			validationError(w, r, locale, []map[string]any{
				detail("bool_parsing", []string{"query", "refresh"}, "Input should be a valid boolean", raw),
			})
			return
		}
	}
	snap, computing, errMsg := a.storage.usage(a, refresh)
	view := storageStateView{Computing: computing}
	if snap != nil {
		view.Usage = storageUsageLocalized(locale, snap)
	}
	if errMsg != "" {
		msg := i18n.T(locale, "settings.storage.computeFailed", map[string]any{"error": errMsg})
		view.Error = &msg
	}
	writeOK(w, view, "success")
}

func (a *App) handleStorageClean(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if !a.requireStorageAdmin(w, r, locale) {
		return
	}
	key := chi.URLParam(r, "key")
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{
			detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{}),
		})
		return
	}
	rawMode, present := obj["mode"]
	if !present {
		validationError(w, r, locale, []map[string]any{
			detail("missing", []string{"body", "mode"}, "Field required", nil),
		})
		return
	}
	mode, isString := rawMode.(string)
	if !isString || (mode != "all" && mode != "orphans") {
		validationError(w, r, locale, []map[string]any{
			detail("literal_error", []string{"body", "mode"}, "Input should be 'all' or 'orphans'", rawMode),
		})
		return
	}
	res, err := a.storageClean(ctx, locale, key, mode)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, res, i18n.T(locale, "settings.storage.cleaned", nil))
}

// usage never blocks: it returns the previous snapshot immediately and starts
// at most one background recompute when stale or explicitly refreshed.
func (m *storageManager) usage(a *App, refresh bool) (*storageSnapshot, bool, string) {
	m.mu.Lock()
	start := false
	if (refresh || m.stale) && !m.computing {
		m.stale = false
		m.errMsg = ""
		m.computing = true
		start = true
	}
	snap, computing, errMsg := m.snapshot, m.computing, m.errMsg
	m.mu.Unlock()
	if start {
		a.bgWG.Add(1)
		go func() {
			defer a.bgWG.Done()
			snap, err := storageComputeUsage(a)
			m.mu.Lock()
			m.computing = false
			if err != nil {
				m.errMsg = err.Error()
				log.Printf("storage usage compute failed: %v", err)
			} else {
				m.snapshot = snap
				m.errMsg = ""
			}
			m.mu.Unlock()
		}()
	}
	return snap, computing, errMsg
}

func (m *storageManager) invalidate() {
	m.mu.Lock()
	m.stale = true
	m.mu.Unlock()
}

func storageRegistry(cfg config.Config) []storageDirSpec {
	return []storageDirSpec{
		{
			Key: "cache.images", Title: "图片缓存",
			Summary:     "远程图片的本地副本与缩略图",
			Description: "海报、剧照、站点图片等远程图片的本地副本与缩略图（含 Jellyfin 客户端的缩放变体）。超过容量上限会自动淘汰最久未访问的条目；清空后下次访问重新从外网下载。",
			Path:        cfg.ImageCacheDir, Group: storageGroupCache, RebuildCost: storageCostCheap, Clearable: true,
		},
		{
			Key: "cache.playback_subs", Title: "内封字幕缓存",
			Summary:     "从视频内封轨抽出来的字幕与字体",
			Description: "从视频内封轨抽取出来的字幕与字体文件，网页播放器、字幕预览与 AI 字幕生成共用同一份（抽一次谁都能用）。清空后下次播放或预览会重新抽取，大文件要重新通读整个容器，需要等一会儿。",
			Path:        cfg.PlaybackSubsCacheDir, Group: storageGroupCache, RebuildCost: storageCostCheap, Clearable: true,
			Orphans: storageOrphansLibraryFile, Busy: storageBusyFontsWithStaging,
		},
		{
			Key: "cache.audio_fingerprints", Title: "片头片尾指纹",
			Summary:     "剧集每一集开头与结尾的声音指纹，用来认出片头片尾",
			Description: "识别片头片尾时，每集开头 10 分钟、结尾 7 分钟的声音会被算成一份很小的指纹（一集约 33 KB），同一季的指纹互相比对就能认出片头片尾。清空后已经认出的片头片尾不受影响，播放照常给「跳过片头」；但之后这一季再来新集时，要把旧集重新读一遍（每集约 6 秒、几百 MB 的读取），所以只建议在磁盘紧张时清理。这里还存着片尾几帧画面的文字识别结果（用来核对演职员表），清掉后重新识别时补抽。",
			Path:        cfg.AudioFingerprintDir, Group: storageGroupCache, RebuildCost: storageCostExpensive, Clearable: true,
			Orphans: storageOrphansLibraryFile, Busy: storageBusyStagingDirs,
		},
		{
			Key: "cache.reels-clips", Title: "预切片段",
			Summary:     "预告与刷片放的 1080p 小片段",
			Description: "开了「设置 → 播放 → 片段预切」后，后台为每部片挑好的那一段切成的 1080p 小文件，电视大图预告与刷片直接放它，一段十几到二十几 MB。清空后预告先显示剧照、刷片暂时没有可刷的；开关开着时后台会重新切（全库要在空闲时跑很久，有人观看时自动暂停）。",
			Path:        cfg.ReelsClipsDir, Group: storageGroupCache, RebuildCost: storageCostExpensive, Clearable: true,
			Orphans: storageOrphansLibraryFile,
		},
		{
			Key: "cache.offline-exports", Title: "离线下载转码",
			Summary:     "App 按 1080p / 720p / 480p 下载时转出的整片",
			Description: "在 iPhone 上选了较小画质下载影片时，服务器先把整片转成对应画质的 MP4，手机边转边下。下载完成或 72 小时没人取会自动回收。清空后正在进行的下载会从头重转。",
			Path:        cfg.OfflineExportsDir, Group: storageGroupCache, RebuildCost: storageCostExpensive, Clearable: true,
		},
		{
			Key: "cache.reels", Title: "刷片挑点",
			Summary:     "刷片为每个文件挑出的片段位置",
			Description: "刷片（媒体库顶部的竖滑看片段）为每个文件挑出的片段起止位置与预取范围，一个文件一份很小的记录。清空后下次刷到这部片会重新读一遍文件索引，一部片零点几秒，几乎无感。片段封面图随条目图片存放，不在这里。",
			Path:        cfg.ReelsCacheDir, Group: storageGroupCache, RebuildCost: storageCostCheap, Clearable: true,
			Orphans: storageOrphansLibraryFile,
		},
		{
			Key: "cache.playback_cues", Title: "MKV 精简索引",
			Summary:     "MKV 片子只含视频关键帧的索引，让手机起播时少下一段数据",
			Description: "字幕轨多的 MKV 片子，文件尾的索引可能有一两 MB，外网慢时起播要先把它下完。服务端从中挑出视频关键帧，存成几 KB 到几十 KB 的精简版，播放时随会话一起发给手机。一个文件一份。清空后播放照常，只是再次播放这部片时会在后台重新生成一次（零点几秒）。",
			Path:        cfg.PlaybackCuesCacheDir, Group: storageGroupCache, RebuildCost: storageCostCheap, Clearable: true,
			Orphans: storageOrphansLibraryFile,
		},
		{
			Key: "cache.trickplay", Title: "进度条预览图",
			Summary:     "播放器拖动进度条的缩略图",
			Description: "网页播放器拖动进度条时显示的缩略图。重新生成需要通读整部影片抽帧，建议只清理媒体库里已不存在的文件对应的孤儿目录。",
			Path:        cfg.TrickplayCacheDir, Group: storageGroupCache, RebuildCost: storageCostExpensive, Clearable: true,
			Orphans: storageOrphansLibraryFile, Busy: storageBusyStagingDirs,
		},
		{
			Key: "transcodes", Title: "转码分片",
			Summary:     "网页播放器转码产物的缓存（供续播、重看复用）",
			Description: "网页播放器转码产生的 HLS 分片。会话结束后保留供同一部片续播、重看时直接复用（不再重新转码），按磁盘剩余空间的四分之一自动限额、24 小时未用自动淘汰。清空后再次播放需要重新转码，正在播放的会话会被跳过。",
			Path:        cfg.TranscodeDir, Group: storageGroupCache, RebuildCost: storageCostCheap, Clearable: true,
			Busy: storageBusyActiveTranscodeSessions,
		},
		{
			Key: "metadata.covers", Title: "媒体库封面",
			Summary:     "服务端渲染的媒体库封面拼贴",
			Description: "服务端渲染的媒体库封面拼贴，清空后下次访问自动重新渲染。",
			Path:        filepath.Join(cfg.MetadataDir, "library-covers"), Group: storageGroupCache, RebuildCost: storageCostCheap, Clearable: true,
		},
		{
			Key: "metadata.images", Title: "刮削图片资产",
			Summary:     "刮削下载的海报、背景、片名 Logo，以及本地抽帧的章节图",
			Description: "刮削下载的海报、背景、片名 Logo 与剧照，是媒体库展示的事实源；每个条目目录下的 chapters/ 是本地抽帧生成的视频章节图（一部片 8～12 张，约 1MB；「生成章节」默认关闭，只有在编辑库里打开的库才会产生）。整体重建等于整库刷新元数据（大量外网流量并受 TMDB 限速），因此只提供清理孤儿条目。",
			Path:        filepath.Join(cfg.MetadataDir, "images"), Group: storageGroupCache, RebuildCost: storageCostExpensive,
			Orphans: storageOrphansMediaItem,
		},
		{
			Key: "metadata.people", Title: "演职员头像",
			Summary:     "刮削下载的演员与导演头像（同一个人只存一份）",
			Description: "详情页、影人页、Jellyfin 人物图用的演职员头像，按 TMDB 头像路径去重，同一个人在多少部片里出现都只存一份；断网时头像照样显示。按画质档位分层存放，换了头像档位后旧档位那一层不再使用，可作为孤儿清理。整体重建要重新从外网下载，因此不提供清空。",
			Path:        cfg.PeopleImagesDir, Group: storageGroupCache, RebuildCost: storageCostExpensive,
			Orphans: storageOrphansPeopleTiers,
		},
		{
			Key: "database", Title: "数据库",
			Summary:     "SQLite 主库与 WAL 日志",
			Description: "SQLite 主库（含 WAL 日志），所有配置、媒体库台账与观看记录。",
			Path:        cfg.DatabasePath, Group: storageGroupData, RebuildCost: storageCostNone,
		},
		{
			Key: "logs", Title: "运行日志",
			Summary:     "按天写入的后端日志，30 天自动轮转",
			Description: "按天写入的后端日志，超过保留天数自动删除（LOG_RETENTION_DAYS，默认 30 天）。",
			Path:        cfg.LogDir, Group: storageGroupData, RebuildCost: storageCostNone,
		},
		{
			Key: "uploads", Title: "上传文件",
			Summary:     "成员头像、首页背景图与媒体库自定义封面",
			Description: "成员头像、首页背景图库，以及媒体库的自定义封面（library-covers/，删库时随库清理）。用户上传的图片，无法重建。",
			Path:        cfg.MediaDir, Group: storageGroupData, RebuildCost: storageCostNone,
		},
		{
			Key: "updates", Title: "应用更新",
			Summary:     "应用内更新的版本代码与数据库备份",
			Description: "应用内更新下载的版本代码、启动状态标记与更新前的数据库自动备份。版本数量在「版本与更新」标签的「本地保留版本数」里调整；备份是回退时恢复数据的来源，不提供删除。",
			Path:        cfg.UpdatesDir, Group: storageGroupData, RebuildCost: storageCostNone,
		},
		{
			Key: "site_configs", Title: "站点配置",
			Summary:     "用户自行适配的站点 YAML",
			Description: "用户自行适配的站点 YAML，无法重建。",
			Path:        cfg.SiteConfigsDir, Group: storageGroupData, RebuildCost: storageCostNone,
		},
		{
			Key: "agent.workspace", Title: "Agent 工作区",
			Summary:     "Agent 文件操作的工作目录",
			Description: "Agent 执行文件操作的工作目录，可能包含它替你生成的文件。",
			Path:        cfg.AgentWorkspaceDir, Group: storageGroupData, RebuildCost: storageCostNone,
		},
		{
			Key: "agent.sessions", Title: "Agent 会话记录",
			Summary:     "Agent 对话转录与附件",
			Description: "Agent 对话转录与附件，是会话历史的事实源，删除即丢失对话。",
			Path:        cfg.AgentSessionsDir, Group: storageGroupData, RebuildCost: storageCostNone,
		},
		{
			Key: "agent.skills", Title: "Agent 技能",
			Summary:     "管理员放入的自定义技能",
			Description: "管理员放入的自定义 Agent 技能。",
			Path:        cfg.AgentSkillsDir, Group: storageGroupData, RebuildCost: storageCostNone,
		},
		{
			Key: "config", Title: "应用配置文件",
			Summary:     "对外端口等数据库之外的设置文件",
			Description: "对外端口等需要在数据库之外读取的设置文件。",
			Path:        filepath.Dir(cfg.WebPortFile), Group: storageGroupData, RebuildCost: storageCostNone,
		},
		{
			Key: "secret_key", Title: "配置加密主密钥",
			Summary:     "保护敏感配置的主密钥",
			Description: "保护站点凭据等敏感配置的主密钥，删除后所有密文永久无法恢复。",
			Path:        cfg.SecretKeyFile, Group: storageGroupData, RebuildCost: storageCostNone,
		},
	}
}

type resolvedStorageDir struct {
	spec storageDirSpec
	path string
}

func resolvedStorageDirs(cfg config.Config) []resolvedStorageDir {
	specs := storageRegistry(cfg)
	out := make([]resolvedStorageDir, 0, len(specs))
	for _, spec := range specs {
		out = append(out, resolvedStorageDir{spec: spec, path: resolveStoragePath(spec.Path)})
	}
	return out
}

func findStorageSpec(cfg config.Config, key string) (storageDirSpec, bool) {
	for _, spec := range storageRegistry(cfg) {
		if spec.Key == key {
			return spec, true
		}
	}
	return storageDirSpec{}, false
}

func resolveStoragePath(p string) string {
	if strings.TrimSpace(p) == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	parent := filepath.Dir(abs)
	if parent == abs {
		return abs
	}
	return filepath.Join(resolveStoragePath(parent), filepath.Base(abs))
}

func storageDirectoryText(locale, key, field, fallback string) string {
	identity := ""
	for _, part := range strings.FieldsFunc(key, func(r rune) bool {
		return r == '.' || r == '_' || r == '-'
	}) {
		if part == "" {
			continue
		}
		identity += strings.ToUpper(part[:1]) + part[1:]
	}
	name := strings.ToLower(identity[:1]) + identity[1:] + strings.ToUpper(field[:1]) + field[1:]
	messageKey := "settings.storage.directories." + name
	if _, ok := i18n.Messages("zh-Hans")[messageKey]; !ok {
		return fallback
	}
	return i18n.T(locale, messageKey, nil)
}

func storageUsageLocalized(locale string, snap *storageSnapshot) *storageUsageView {
	dirs := make([]storageDirUsage, 0, len(snap.Dirs))
	for _, d := range snap.Dirs {
		d.Title = storageDirectoryText(locale, d.Key, "title", d.Title)
		d.Summary = storageDirectoryText(locale, d.Key, "summary", d.Summary)
		d.Description = storageDirectoryText(locale, d.Key, "description", d.Description)
		dirs = append(dirs, d)
	}
	unregistered := snap.Unregistered
	if unregistered == nil {
		unregistered = []storageUnregistered{}
	}
	return &storageUsageView{
		DataRoot: snap.DataRoot, DiskTotal: snap.DiskTotal, DiskUsed: snap.DiskUsed, DiskFree: snap.DiskFree,
		CacheBytes: snap.CacheBytes, DataBytes: snap.DataBytes, Dirs: dirs,
		Unregistered: unregistered, ComputedAt: snap.ComputedAt,
	}
}

func (a *App) computeStorageUsage() (*storageSnapshot, error) {
	root := resolveStoragePath(a.Cfg.DataDir)
	resolved := resolvedStorageDirs(a.Cfg)
	dirs := make([]storageDirUsage, 0, len(resolved))
	for _, rd := range resolved {
		total := storageSizeOf(rd.path)
		if rd.spec.Key == "database" {
			for _, sidecar := range storageSQLiteSidecars(rd.path) {
				total += storageSizeOf(sidecar)
			}
		}
		dirs = append(dirs, storageDirUsage{
			Key: rd.spec.Key, Title: rd.spec.Title, Summary: rd.spec.Summary, Description: rd.spec.Description,
			Path: rd.path, Group: rd.spec.Group, RebuildCost: rd.spec.RebuildCost,
			Clearable: rd.spec.Clearable, OrphanAware: rd.spec.Orphans != "",
			Exists: storagePathExists(rd.path), Bytes: total, Entries: storageEntryCount(rd.path),
		})
	}
	unregistered := storageUnregisteredEntries(root, resolved)
	var cacheBytes, dataBytes int64
	for _, d := range dirs {
		if d.Group == storageGroupCache {
			cacheBytes += d.Bytes
		} else {
			dataBytes += d.Bytes
		}
	}
	for _, u := range unregistered {
		dataBytes += u.Bytes
	}
	diskTotal, diskUsed, diskFree := storageDiskUsage(root)
	return &storageSnapshot{
		DataRoot: root, DiskTotal: diskTotal, DiskUsed: diskUsed, DiskFree: diskFree,
		CacheBytes: cacheBytes, DataBytes: dataBytes, Dirs: dirs,
		Unregistered: unregistered, ComputedAt: time.Now().Unix(),
	}, nil
}

func storageDiskUsage(root string) (total, used, free int64) {
	target := root
	if _, err := os.Stat(target); err != nil {
		target = filepath.Dir(root)
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(target, &st); err != nil {
		return 0, 0, 0
	}
	bsize := int64(st.Bsize)
	total = int64(st.Blocks) * bsize
	free = int64(st.Bavail) * bsize
	used = (int64(st.Blocks) - int64(st.Bfree)) * bsize
	return total, used, free
}

func storageSizeOf(path string) int64 {
	info, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return info.Size()
	}
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func storageEntryCount(path string) int {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	if !info.IsDir() {
		return 1
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return 0
	}
	return len(entries)
}

func storagePathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func storageSQLiteSidecars(path string) []string {
	return []string{path + "-wal", path + "-shm"}
}

func storageUnregisteredEntries(root string, resolved []resolvedStorageDir) []storageUnregistered {
	root = resolveStoragePath(root)
	registered := map[string]bool{}
	ignored := map[string]bool{}
	for _, rel := range contracts.RemovedStoragePaths {
		ignored[resolveStoragePath(filepath.Join(root, filepath.FromSlash(rel)))] = true
	}
	containers := map[string]bool{}
	register := func(p string) {
		rp := resolveStoragePath(p)
		registered[rp] = true
		for anc := filepath.Dir(rp); anc != "" && anc != filepath.Dir(anc); anc = filepath.Dir(anc) {
			if anc == root || strings.HasPrefix(anc, root+string(filepath.Separator)) {
				containers[anc] = true
			}
		}
	}
	for _, rd := range resolved {
		register(rd.path)
		if rd.spec.Key == "database" {
			for _, sidecar := range storageSQLiteSidecars(rd.path) {
				register(sidecar)
			}
		}
	}
	unknown := []storageUnregistered{}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return unknown
	}
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			child := filepath.Join(dir, entry.Name())
			resolvedChild := resolveStoragePath(child)
			if registered[resolvedChild] || ignored[resolvedChild] {
				continue
			}
			if containers[resolvedChild] {
				walk(child)
				continue
			}
			unknown = append(unknown, storageUnregistered{Path: child, Bytes: storageSizeOf(child)})
		}
	}
	walk(root)
	return unknown
}

func storageChildren(path string) []string {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, filepath.Join(path, entry.Name()))
	}
	return out
}

func (a *App) storageBusyEntries(entries []string, probe string) map[string]bool {
	busy := map[string]bool{}
	switch probe {
	case storageBusyStagingDirs:
		for _, entry := range entries {
			if strings.HasSuffix(filepath.Base(entry), ".part") {
				busy[entry] = true
			}
		}
	case storageBusyFontsWithStaging:
		for _, entry := range entries {
			if filepath.Base(entry) != "fonts" {
				continue
			}
			children, err := os.ReadDir(entry)
			if err != nil {
				continue
			}
			for _, child := range children {
				if strings.HasSuffix(child.Name(), ".part") {
					busy[entry] = true
					break
				}
			}
		}
	case storageBusyActiveTranscodeSessions:
		live := map[string]bool{}
		a.sessionMu.Lock()
		for _, sess := range a.sessions {
			if sess != nil && sess.Dir != "" {
				live[filepath.Base(sess.Dir)] = true
			}
		}
		a.sessionMu.Unlock()
		for _, entry := range entries {
			if live[filepath.Base(entry)] {
				busy[entry] = true
			}
		}
	}
	return busy
}

func (a *App) storageOrphanEntries(ctx context.Context, entries []string, probe string) (map[string]bool, error) {
	out := map[string]bool{}
	switch probe {
	case storageOrphansLibraryFile:
		ids, err := a.storageTableIDs(ctx, "library_file")
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if id, ok := storageLeadingInt(filepath.Base(entry)); ok && !ids[id] {
				out[entry] = true
			}
		}
	case storageOrphansMediaItem:
		ids, err := a.storageTableIDs(ctx, "media_item")
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if id, ok := storageLeadingInt(filepath.Base(entry)); ok && !ids[id] {
				out[entry] = true
			}
		}
	case storageOrphansPeopleTiers:
		inUse, err := a.storageProfileTiersInUse(ctx)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			info, err := os.Stat(entry)
			if err == nil && info.IsDir() && !inUse[filepath.Base(entry)] {
				out[entry] = true
			}
		}
	}
	return out, nil
}

func (a *App) storageTableIDs(ctx context.Context, table string) (map[int64]bool, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT id FROM `+table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	ids := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

func (a *App) storageProfileTiersInUse(ctx context.Context) (map[string]bool, error) {
	global, err := scrapeconf.LoadScrape(ctx, a.Store)
	if err != nil {
		return nil, err
	}
	inUse := map[string]bool{scrapeconf.EffectiveProfileSize(global): true}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT COALESCE(scrape_overrides, '') FROM library`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		overrides := map[string]any{}
		if strings.TrimSpace(raw) != "" {
			_ = json.Unmarshal([]byte(raw), &overrides)
		}
		merged := scrapeconf.MergeForLibrary(global, overrides, scrapeconf.LibraryOverridable())
		inUse[scrapeconf.EffectiveProfileSize(merged)] = true
	}
	return inUse, rows.Err()
}

func storageLeadingInt(name string) (int64, bool) {
	head := name
	if idx := strings.IndexByte(name, '.'); idx >= 0 {
		head = name[:idx]
	}
	if head == "" {
		return 0, false
	}
	for i := 0; i < len(head); i++ {
		if head[i] < '0' || head[i] > '9' {
			return 0, false
		}
	}
	id, err := strconv.ParseInt(head, 10, 64)
	if err != nil {
		// Overflowing ids cannot match any row id; still an id-shaped entry.
		return -1, true
	}
	return id, true
}

func storageRemove(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		return os.RemoveAll(path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (a *App) storageClean(ctx context.Context, locale, key, mode string) (*storageCleanResult, error) {
	spec, ok := findStorageSpec(a.Cfg, key)
	if !ok {
		return nil, apperr.NotFound("errors.storage.directoryUnknown", map[string]any{"name": key})
	}
	title := storageDirectoryText(locale, spec.Key, "title", spec.Title)
	if mode == "all" && !spec.Clearable {
		return nil, apperr.BadRequest("errors.storage.clearForbidden", map[string]any{"title": title})
	}
	if mode == "orphans" && spec.Orphans == "" {
		return nil, apperr.BadRequest("errors.storage.orphanCleanupUnsupported", map[string]any{"title": title})
	}
	if mode != "all" && mode != "orphans" {
		return nil, apperr.BadRequest("errors.storage.cleanupModeUnknown", map[string]any{"mode": mode})
	}

	a.storage.cleanMu.Lock()
	defer a.storage.cleanMu.Unlock()

	path := resolveStoragePath(spec.Path)
	entries := storageChildren(path)
	busy := a.storageBusyEntries(entries, spec.Busy)
	var targets map[string]bool
	if mode == "orphans" {
		var err error
		targets, err = a.storageOrphanEntries(ctx, entries, spec.Orphans)
		if err != nil {
			return nil, err
		}
	} else {
		targets = map[string]bool{}
		for _, entry := range entries {
			targets[entry] = true
		}
	}
	for entry := range busy {
		delete(targets, entry)
	}
	ordered := make([]string, 0, len(targets))
	for entry := range targets {
		ordered = append(ordered, entry)
	}
	sort.Strings(ordered)
	removed := 0
	var freed int64
	for _, entry := range ordered {
		size := storageSizeOf(entry)
		if err := storageRemove(entry); err != nil {
			log.Printf("storage clean %s failed for %s: %v", spec.Key, entry, err)
			continue
		}
		removed++
		freed += size
	}
	a.storage.invalidate()
	log.Printf("storage clean complete: %s (%s) removed=%d freed=%d skipped_busy=%d",
		spec.Key, mode, removed, freed, len(busy))
	return &storageCleanResult{
		Key: spec.Key, Mode: mode, Removed: removed, SkippedBusy: len(busy), FreedBytes: freed,
	}, nil
}
