package pluginhost

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// Built-in plugin IDs. Built-in plugins are compiled into the binary, do not
// use the WASM ABI, and cannot be uninstalled; they share the permission,
// settings schema and audit model with third-party WASM plugins.
const (
	BuiltinQBittorrent   = "qbittorrent-downloader"
	BuiltinTransmission  = "transmission-downloader"
	BuiltinCloudDrive2   = "clouddrive2-downloader"
	BuiltinNanShareRe0   = "nanshare-re0"
	BuiltinPanSou        = "pansou"
	BuiltinStrmPrefetch  = "strm-prefetch"
	strmBackfillTaskKey  = "strm-prefetch:backfill"
	strmBackfillConsumer = "builtin:strm-prefetch"
)

type builtinDefinition struct {
	ID             string
	Manifest       Manifest
	DefaultEnabled bool
}

func float64Ptr(v float64) *float64 { return &v }

func builtinDefinitions() []builtinDefinition {
	qbit := Manifest{
		Schema: 1, ID: BuiltinQBittorrent, Name: "qBittorrent 下载器", Version: "1.0.0",
		Publisher:   "MovieClaw",
		Description: "接入 qBittorrent：提交、查询、删除下载任务，同步做种状态",
		Permissions: Permissions{
			HTTP:       &HTTPPermission{Domains: []string{"*"}, Methods: []string{"GET", "POST"}},
			Downloader: &DownloaderPermission{Drivers: []string{"qbittorrent"}},
		},
	}
	transmission := Manifest{
		Schema: 1, ID: BuiltinTransmission, Name: "Transmission 下载器", Version: "1.0.0",
		Publisher:   "MovieClaw",
		Description: "接入 Transmission：提交、查询、删除下载任务，同步做种状态",
		Permissions: Permissions{
			HTTP:       &HTTPPermission{Domains: []string{"*"}, Methods: []string{"GET", "POST"}},
			Downloader: &DownloaderPermission{Drivers: []string{"transmission"}},
		},
	}
	clouddrive2 := Manifest{
		Schema: 1, ID: BuiltinCloudDrive2, Name: "CloudDrive2 离线下载", Version: "1.0.0",
		Publisher:   "MovieClaw",
		Description: "接入 CloudDrive2：提交磁力离线下载、查询进度、删除离线任务",
		Permissions: Permissions{
			HTTP:       &HTTPPermission{Domains: []string{"*"}, Methods: []string{"POST"}},
			Downloader: &DownloaderPermission{Drivers: []string{"clouddrive2"}},
		},
	}
	nanshareRe0 := Manifest{
		Schema: 1, ID: BuiltinNanShareRe0, Name: "Re0 资源（NanShare）", Version: "1.0.0",
		Publisher:   "MovieClaw",
		Description: "通过 NanShare 后端查询 Re0 资源，复用已授权的 Re0 账号与网盘能力（只读搜索）",
		Permissions: Permissions{
			HTTP: &HTTPPermission{Domains: []string{"*"}, Methods: []string{"GET", "POST"}},
			Settings: &SettingsPermission{Fields: []SettingsField{
				{Key: "base_url", Label: "NanShare 地址", Type: "string", Default: "http://192.168.0.108:8115"},
				{Key: "username", Label: "NanShare 用户名", Type: "string"},
				{Key: "password", Label: "NanShare 密码", Type: "string", Secret: true},
				{Key: "account_name", Label: "Re0 账号名（留空自动读取）", Type: "string", Default: ""},
				{Key: "timeout_seconds", Label: "请求超时（秒）", Type: "number", Default: float64(30), Minimum: float64Ptr(5), Maximum: float64Ptr(120)},
			}},
		},
	}
	pansou := Manifest{
		Schema: 1, ID: BuiltinPanSou, Name: "盘搜资源（PanSou）", Version: "1.0.0",
		Publisher:   "MovieClaw",
		Description: "通过 PanSou 聚合搜索网盘资源，可配置查询的网盘类型（只读搜索）",
		Permissions: Permissions{
			HTTP: &HTTPPermission{Domains: []string{"*"}, Methods: []string{"GET"}},
			Settings: &SettingsPermission{Fields: []SettingsField{
				{Key: "base_url", Label: "PanSou 地址", Type: "string", Default: "http://192.168.0.108:8866"},
				{Key: "cloud_types", Label: "网盘类型（可多选，不勾选则搜索全部）", Type: "list", ItemType: "string", Options: []string{"115", "123", "quark", "aliyun", "baidu", "tianyi", "uc", "guangya", "xunlei", "pikpak", "mobile", "ed2k", "magnet", "others"}, Default: []any{"115", "123", "quark", "aliyun", "baidu", "tianyi", "uc", "guangya"}},
				{Key: "timeout_seconds", Label: "请求超时（秒）", Type: "number", Default: float64(30), Minimum: float64Ptr(5), Maximum: float64Ptr(120)},
			}},
		},
	}
	strm := Manifest{
		Schema: 1, ID: BuiltinStrmPrefetch, Name: "网盘规格预探", Version: "1.2.1",
		Publisher:   "MovieClaw",
		Description: "提前在后台探好网盘（strm）条目的格式与音轨字幕：首播不用现等，详情页直接有规格；看到下一集、收藏、打开详情时优先探",
		Permissions: Permissions{
			HTTP: &HTTPPermission{Domains: []string{"*"}, Methods: []string{"GET", "HEAD"}},
			Settings: &SettingsPermission{Fields: []SettingsField{
				{Key: "on_demand_only", Label: "只在需要时预探", Type: "boolean", Default: false},
				{Key: "interval_seconds", Label: "两次探测的间隔（秒）", Type: "number", Default: float64(3), Minimum: float64Ptr(0.5), Maximum: float64Ptr(120)},
				{Key: "next_episodes", Label: "播放后预探后面几集", Type: "number", Default: float64(1), Minimum: float64Ptr(1), Maximum: float64Ptr(5), Integer: true},
				{Key: "on_view_limit", Label: "打开详情时预探几个文件", Type: "number", Default: float64(1), Minimum: float64Ptr(1), Maximum: float64Ptr(10), Integer: true},
				{Key: "skip_containers", Label: "不预探的格式", Type: "list", ItemType: "string", Default: []any{"ts", "m2ts", "iso"}},
			}},
			Schedule: &SchedulePermission{Cron: []string{"* * * * *"}},
			Push:     &PushPermission{Events: []string{"library.files.added", "playback.started", "library.item.favorited", "library.item.viewed"}},
		},
	}
	return []builtinDefinition{
		{ID: qbit.ID, Manifest: qbit, DefaultEnabled: true},
		{ID: strm.ID, Manifest: strm, DefaultEnabled: true},
		{ID: transmission.ID, Manifest: transmission, DefaultEnabled: true},
		{ID: clouddrive2.ID, Manifest: clouddrive2, DefaultEnabled: true},
		{ID: nanshareRe0.ID, Manifest: nanshareRe0, DefaultEnabled: true},
		{ID: pansou.ID, Manifest: pansou, DefaultEnabled: true},
	}
}

func builtinDef(id string) (builtinDefinition, bool) {
	for _, d := range builtinDefinitions() {
		if d.ID == id {
			return d, true
		}
	}
	return builtinDefinition{}, false
}

func (s *Service) ensureBuiltinRows(ctx context.Context) error {
	now := settings.FormatDBTime(time.Now().UTC())
	for _, def := range builtinDefinitions() {
		_, err := s.db.SQL.ExecContext(ctx,
			`INSERT OR IGNORE INTO wasm_plugin_builtin (id, enabled, created_at, updated_at) VALUES (?,?,?,?)`,
			def.ID, def.DefaultEnabled, now, now)
		if err != nil {
			return err
		}
	}
	return nil
}

type builtinRow struct {
	Enabled   bool
	CreatedAt string
	UpdatedAt string
}

func (s *Service) builtinRow(ctx context.Context, id string) (*builtinRow, error) {
	def, ok := builtinDef(id)
	if !ok {
		return nil, nil
	}
	var row builtinRow
	var enabled int
	err := s.db.SQL.QueryRowContext(ctx,
		`SELECT enabled, created_at, updated_at FROM wasm_plugin_builtin WHERE id = ?`, id).
		Scan(&enabled, &row.CreatedAt, &row.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		now := settings.FormatDBTime(time.Now().UTC())
		row = builtinRow{Enabled: def.DefaultEnabled, CreatedAt: now, UpdatedAt: now}
		_, _ = s.db.SQL.ExecContext(ctx,
			`INSERT OR IGNORE INTO wasm_plugin_builtin (id, enabled, created_at, updated_at) VALUES (?,?,?,?)`,
			id, def.DefaultEnabled, now, now)
		return &row, nil
	}
	if err != nil {
		return nil, err
	}
	row.Enabled = enabled != 0
	return &row, nil
}

func (s *Service) builtinEnabled(ctx context.Context, id string) (bool, error) {
	row, err := s.builtinRow(ctx, id)
	if err != nil || row == nil {
		return false, err
	}
	return row.Enabled, nil
}

// IsBuiltinEnabled reports whether a compiled-in plugin is currently enabled.
// Unknown IDs return false; callers such as downloader routing use it to gate
// capabilities contributed by built-in plugins.
func (s *Service) IsBuiltinEnabled(ctx context.Context, id string) bool {
	if _, ok := builtinDef(id); !ok {
		return false
	}
	enabled, err := s.builtinEnabled(ctx, id)
	if err != nil {
		return true
	}
	return enabled
}

// BuiltinConfig returns the current settings of a compiled-in plugin,
// including decrypted secret values, for internal adapters. Callers must never
// expose the result through an API response. Unknown IDs return nil, nil.
func (s *Service) BuiltinConfig(ctx context.Context, id string) (map[string]any, error) {
	def, ok := builtinDef(id)
	if !ok {
		return nil, nil
	}
	return s.settingsValues(ctx, id, def.Manifest, true)
}

func (s *Service) builtinView(ctx context.Context, id string) (*PluginView, error) {
	def, ok := builtinDef(id)
	if !ok {
		return nil, nil
	}
	row, err := s.builtinRow(ctx, id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	state := StateDisabled
	if row.Enabled {
		state = StateActive
	}
	version := def.Manifest.Version
	view := &PluginView{
		ID: def.ID, Name: def.Manifest.Name, Publisher: def.Manifest.Publisher,
		Description: def.Manifest.Description, State: state, Enabled: row.Enabled,
		Version: version, APIVersion: 0, ActiveVersion: &version,
		InstalledAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		Permissions: []PermissionView{}, ApprovedPermissions: []string{},
		Builtin: true, Removable: false,
	}
	for _, name := range def.Manifest.PermissionNamesSorted() {
		view.Permissions = append(view.Permissions, PermissionView{
			Name: name, Details: def.Manifest.PermissionDetails(name), Approved: true,
		})
		view.ApprovedPermissions = append(view.ApprovedPermissions, name)
	}
	return view, nil
}

func (s *Service) setBuiltinEnabled(ctx context.Context, id string, enabled bool) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.db.SQL.ExecContext(ctx,
		`INSERT INTO wasm_plugin_builtin (id, enabled, created_at, updated_at) VALUES (?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET enabled = excluded.enabled, updated_at = excluded.updated_at`,
		id, enabled, now, now)
	return err
}

func (s *Service) mergeBuiltinViews(ctx context.Context, out []*PluginView) ([]*PluginView, error) {
	for _, def := range builtinDefinitions() {
		v, err := s.builtinView(ctx, def.ID)
		if err != nil {
			return nil, err
		}
		if v != nil {
			out = append(out, v)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *Service) pluginExists(ctx context.Context, id string) (bool, error) {
	if _, ok := builtinDef(id); ok {
		return true, nil
	}
	p, err := s.getPlugin(ctx, id)
	if err != nil {
		return false, err
	}
	return p != nil, nil
}

func builtinVersion(id string) string {
	if def, ok := builtinDef(id); ok {
		return def.Manifest.Version
	}
	return ""
}
