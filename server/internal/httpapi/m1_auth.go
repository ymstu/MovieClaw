package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

type bootstrapStatus struct {
	Initialized       bool     `json:"initialized"`
	NativeDeviceKinds []string `json:"native_device_kinds"`
}

var nativeDeviceKinds = []string{"ios", "tvos", "macos", "android", "androidtv", "windows"}

func (a *App) handleBootstrapGet(w http.ResponseWriter, r *http.Request) {
	account, err := a.Store.GetAdmin(r.Context())
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return
	}
	writeOK(w, bootstrapStatus{Initialized: account.PasswordHash != "", NativeDeviceKinds: nativeDeviceKinds}, "success")
}

func (a *App) handleBootstrapPost(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	var details []map[string]any
	var username, password string
	validateField := func(field string, minLen, maxLen int) string {
		v, present := obj[field]
		if !present {
			details = append(details, detail("missing", []string{"body", field}, "Field required", nil))
			return ""
		}
		s, isStr := v.(string)
		if !isStr {
			details = append(details, detail("string_type", []string{"body", field}, "Input should be a valid string", v))
			return ""
		}
		n := len([]rune(s))
		if n < minLen {
			details = append(details, detail("string_too_short", []string{"body", field}, "String should have at least "+strconv.Itoa(minLen)+" characters", s))
			return ""
		}
		if n > maxLen {
			details = append(details, detail("string_too_long", []string{"body", field}, "String should have at most "+strconv.Itoa(maxLen)+" characters", s))
			return ""
		}
		return s
	}
	username = validateField("username", 3, 32)
	password = validateField("password", 8, 128)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	admin, err := a.Store.GetAdmin(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if admin.PasswordHash != "" {
		writeAppError(w, r, locale, apperr.Conflict("errors.auth.alreadyInitialized", nil))
		return
	}
	hash, err := cryptox.HashPassword(password)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	account := settings.AdminAccount{
		Username:     username,
		PasswordHash: hash,
		Nickname:     username,
		CreatedAt:    nowUTC().Format(time.RFC3339Nano),
	}
	if err := a.Store.SaveAdmin(ctx, account); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	token, err := a.Auth.IssueWebSession(ctx, 0, auth.SessionTTLSeconds, r.UserAgent(), clientAddress(r), locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	principal := &auth.Principal{Kind: "admin", Name: account.Username, IsAdmin: true}
	if err := a.rememberLogin(ctx, w, r, token, auth.SessionTTLSeconds, principal); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.adminSessionView(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "auth.status.setupComplete", nil))
}

type appConfigView struct {
	ExternalURL     string `json:"external_url"`
	WebPort         int    `json:"web_port"`
	WebPortSource   string `json:"web_port_source"`
	WebPortDefault  int    `json:"web_port_default"`
	WebPortReset    int    `json:"web_port_reset_target"`
	WebPortRejected any    `json:"web_port_rejected"`
	WebPortConfig   bool   `json:"web_port_configurable"`
}

func parsePortValue(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 5 {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 65535 {
		return 0, false
	}
	return n, true
}

func (a *App) handleAppConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	externalURL := ""
	if raw, ok, err := a.Store.GetRaw(ctx, "app.server"); err == nil && ok {
		var obj struct {
			ExternalURL string `json:"external_url"`
		}
		if json.Unmarshal([]byte(raw), &obj) == nil {
			externalURL = obj.ExternalURL
		}
	}
	port := 3000
	source := "default"
	if envPort, ok := parsePortValue(os.Getenv("MOVIECLAW_WEB_PORT")); ok {
		port = envPort
		source = "env"
	}
	resetTarget := 3000
	if envPort, ok := parsePortValue(os.Getenv("MOVIECLAW_WEB_PORT")); ok {
		resetTarget = envPort
	}
	configurable := os.Getenv("MOVIECLAW_CODE_SOURCE") != ""
	writeOK(w, appConfigView{
		ExternalURL: externalURL, WebPort: port, WebPortSource: source,
		WebPortDefault: 3000, WebPortReset: resetTarget, WebPortRejected: nil,
		WebPortConfig: configurable,
	}, "success")
}

type featureView struct {
	Key          string   `json:"key"`
	Title        string   `json:"title"`
	Description  string   `json:"description"`
	Entries      []string `json:"entries"`
	SettingsHref *string  `json:"settings_href"`
	Switchable   bool     `json:"switchable"`
	Enabled      bool     `json:"enabled"`
	LockedBy     any      `json:"locked_by"`
	ChangedAt    any      `json:"changed_at"`
	ChangedBy    any      `json:"changed_by"`
}

func featureList() []featureView {
	str := func(s string) *string { return &s }
	return []featureView{
		{Key: "subtitle-gen", Title: "AI 字幕生成", Description: "没有中文字幕时，用模型把其他语言的字幕翻译成中文外挂字幕", Entries: []string{"subtitle.gen", "subtitle.pgs-warm"}, SettingsHref: str("/settings/ai"), Switchable: false, Enabled: true},
		{Key: "ingest-watch", Title: "自动入库", Description: "监听下载目录，下载完成后自动整理进媒体库", Entries: []string{"library.ingest-watch"}, SettingsHref: str("/settings/import-watch"), Switchable: true, Enabled: true},
		{Key: "library-watch", Title: "媒体库实时监控", Description: "媒体库目录有变化时自动增量扫描；在每个媒体库的编辑里开关", Entries: []string{"library.watch"}, SettingsHref: str("/library/manage"), Switchable: true, Enabled: true},
		{Key: "boost", Title: "自动刷分享率", Description: "按站点规则自动下载与做种，并在上行吃紧时让路", Entries: []string{"boost", "boost.sentinel"}, SettingsHref: str("/settings/sites"), Switchable: false, Enabled: true},
		{Key: "arrivals", Title: "新片到达通知", Description: "媒体库有新片入库时推送通知", Entries: []string{"push.arrivals"}, SettingsHref: str("/settings/notifications"), Switchable: true, Enabled: true},
		{Key: "cloud", Title: "MovieClaw Cloud", Description: "把这台服务器连到你的 MovieClaw 账号，使用官方推送等云端服务", Entries: []string{"cloud", "push.channels-refresh"}, SettingsHref: str("/settings/cloud"), Switchable: false, Enabled: true},
		{Key: "jellyfin-discovery", Title: "局域网发现", Description: "让 MovieClaw 各端 App 和 Infuse 等 Jellyfin 客户端在局域网里自动找到这台服务器", Entries: []string{"jellyfin.discovery"}, SettingsHref: nil, Switchable: true, Enabled: true},
	}
}

func (a *App) handleAppFeatures(w http.ResponseWriter, r *http.Request) {
	writeOK(w, featureList(), "success")
}

type memberView struct {
	ID                  int64    `json:"id"`
	Username            string   `json:"username"`
	Nickname            string   `json:"nickname"`
	AvatarURL           *string  `json:"avatar_url"`
	Status              string   `json:"status"`
	LastLoginAt         *string  `json:"last_login_at"`
	AllowSubscribe      bool     `json:"allow_subscribe"`
	AllowSearch         bool     `json:"allow_search"`
	AllowDirectDownload bool     `json:"allow_direct_download"`
	AllowVideoDownload  bool     `json:"allow_video_download"`
	AllLibraries        bool     `json:"all_libraries"`
	LibraryIDs          []int64  `json:"library_ids"`
	AllSites            bool     `json:"all_sites"`
	SiteIDs             []string `json:"site_ids"`
	ContentAgeLimit     *int     `json:"content_age_limit"`
	AllowUnrated        bool     `json:"allow_unrated"`
	CreatedAt           string   `json:"created_at"`
	DeviceCount         int64    `json:"device_count"`
}

func (a *App) memberView(ctx context.Context, id int64) (*memberView, error) {
	row := a.DB.SQL.QueryRowContext(ctx, `
SELECT id, username, nickname, status, last_login_at, allow_subscribe, allow_search,
       allow_direct_download, allow_video_download, all_libraries, all_sites,
       content_age_limit, allow_unrated, created_at
FROM member WHERE id = ?`, id)
	var v memberView
	var nickname, createdRaw string
	var lastLogin sql.NullString
	var age *int
	var allowSub, allowSearch, allowDirect, allowVideo, allLibs, allSites, allowUnrated int
	if err := row.Scan(&v.ID, &v.Username, &nickname, &v.Status, &lastLogin, &allowSub, &allowSearch,
		&allowDirect, &allowVideo, &allLibs, &allSites, &age, &allowUnrated, &createdRaw); err != nil {
		return nil, err
	}
	if strings.TrimSpace(nickname) == "" {
		nickname = v.Username
	}
	v.Nickname = nickname
	if lastLogin.Valid {
		v.LastLoginAt = formatAPIRawPtr(lastLogin.String)
	}
	v.AllowSubscribe = allowSub != 0
	v.AllowSearch = allowSearch != 0
	v.AllowDirectDownload = allowDirect != 0
	v.AllowVideoDownload = allowVideo != 0
	v.AllLibraries = allLibs != 0
	v.AllSites = allSites != 0
	v.ContentAgeLimit = age
	v.AllowUnrated = allowUnrated != 0
	v.CreatedAt = formatAPIRaw(createdRaw)
	v.AvatarURL = a.avatarURL("avatar-member-" + strconv.FormatInt(id, 10))
	v.LibraryIDs = []int64{}
	v.SiteIDs = []string{}
	if rows, err := a.DB.SQL.QueryContext(ctx, "SELECT library_id FROM member_library_access WHERE member_id = ? ORDER BY id", id); err == nil {
		for rows.Next() {
			var lid int64
			if rows.Scan(&lid) == nil {
				v.LibraryIDs = append(v.LibraryIDs, lid)
			}
		}
		_ = rows.Close()
	}
	if rows, err := a.DB.SQL.QueryContext(ctx, "SELECT site_id FROM member_site_access WHERE member_id = ? ORDER BY id", id); err == nil {
		for rows.Next() {
			var sid string
			if rows.Scan(&sid) == nil {
				v.SiteIDs = append(v.SiteIDs, sid)
			}
		}
		_ = rows.Close()
	}
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM login_device WHERE member_id = ?", id).Scan(&v.DeviceCount)
	var jfCount int64
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM jellyfin_device WHERE member_id = ?", id).Scan(&jfCount)
	v.DeviceCount += jfCount
	return &v, nil
}

func (a *App) handleMembersList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT id FROM member ORDER BY id")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	views := make([]memberView, 0, len(ids))
	for _, id := range ids {
		v, err := a.memberView(ctx, id)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		views = append(views, *v)
	}
	writeOK(w, views, "success")
}

func (a *App) handleMemberGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	id, ok := int64Param(chi.URLParam(r, "member_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemNotFound", nil))
		return
	}
	v, err := a.memberView(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemNotFound", nil))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, v, "success")
}
