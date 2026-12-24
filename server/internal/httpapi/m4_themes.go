package httpapi

import (
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
)

const (
	themeNetflixID      = "netflix"
	themeNetflixVersion = "1.2.0"
	themeNetflixLabel   = "Netflix"
	themeNetflixDesc    = "纯色平铺 · 品牌红 · 顶栏与横版卡片行的影院浏览形态"
	themeSandboxCSP     = "default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:; sandbox"
)

var themeNetflixDescriptionLocalized = map[string]string{
	"en": "Solid colors, brand red, top navigation and cinematic rows",
	"de": "Volltonfarben, Markenrot, obere Navigation und filmische Reihen",
	"es": "Colores sólidos, rojo de marca, navegación superior y filas cinematográficas",
}

var themeFileTypes = map[string]string{
	".css":   "text/css",
	".js":    "text/javascript",
	".mjs":   "text/javascript",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".webp":  "image/webp",
	".avif":  "image/avif",
	".gif":   "image/gif",
	".svg":   "image/svg+xml",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
	".otf":   "font/otf",
}

type themePreviewView struct {
	Bg     string `json:"bg"`
	Accent string `json:"accent"`
}

type themeView struct {
	ID          string           `json:"id"`
	Label       string           `json:"label"`
	Description string           `json:"description"`
	Preview     themePreviewView `json:"preview"`
	ThemeColor  string           `json:"theme_color"`
	Layout      string           `json:"layout"`
	Glass       bool             `json:"glass"`
	Version     string           `json:"version"`
	Source      string           `json:"source"`
	Status      string           `json:"status"`
	Reason      *string          `json:"reason"`
	CSS         *string          `json:"css"`
	Script      *string          `json:"script"`
}

func (a *App) registerThemeRoutes(r chi.Router) {
	r.Get("/api/v1/ui/themes", a.handleThemesList)
	r.Get("/api/v1/ui/themes.css", a.handleThemesStylesheet)
	r.Get("/api/v1/ui/themes/{theme_id}/*", a.handleThemeFile)
}

func localizedThemeText(locale, fallback string, translations map[string]string) string {
	if v := strings.TrimSpace(translations[locale]); v != "" {
		return v
	}
	if locale != "zh-Hans" && locale != "en" {
		if v := strings.TrimSpace(translations["en"]); v != "" {
			return v
		}
	}
	return fallback
}

func netflixThemeRevision() string {
	parts := []string{
		themeNetflixVersion,
		"css:" + strconv.Itoa(len(netflixThemeCSS)),
		"js:" + strconv.Itoa(len(netflixThemeJS)),
	}
	sum := sha1.Sum([]byte(strings.Join(parts, "|")))
	return themeNetflixVersion + "-" + hex.EncodeToString(sum[:])[:10]
}

func (a *App) themeBaseURL() string {
	return a.Cfg.APIV1Prefix + "/ui/themes"
}

func (a *App) netflixThemeView(locale string) themeView {
	rev := netflixThemeRevision()
	base := a.themeBaseURL() + "/" + themeNetflixID
	css := base + "/theme.css?v=" + rev
	script := base + "/index.js?v=" + rev
	return themeView{
		ID:          themeNetflixID,
		Label:       themeNetflixLabel,
		Description: localizedThemeText(locale, themeNetflixDesc, themeNetflixDescriptionLocalized),
		Preview:     themePreviewView{Bg: "#141414", Accent: "#e50914"},
		ThemeColor:  "#000000",
		Layout:      "cinema",
		Glass:       false,
		Version:     themeNetflixVersion,
		Source:      "bundled",
		Status:      "ok",
		Reason:      nil,
		CSS:         &css,
		Script:      &script,
	}
}

func (a *App) handleThemesList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	writeOK(w, []themeView{a.netflixThemeView(locale)}, "success")
}

func (a *App) themesStylesheetText() string {
	rev := netflixThemeRevision()
	// 固定 Tailwind v4 的层顺序：静态前端可能先加载本聚合样式表再加载主 CSS，
	// 若主题 CSS 先声明 @layer utilities，主 CSS 的 @layer base 会被排到
	// utilities 之后，preflight 的 padding/border 重置将覆盖所有工具类。
	return "/* MovieClaw 网页主题（docs/design/theme-plugins.md §4.3） */\n" +
		"@layer properties, theme, base, utilities;\n" +
		fmt.Sprintf("@import url(\"%s/%s/theme.css?v=%s\");\n", a.themeBaseURL(), themeNetflixID, rev)
}

func md5Quoted(text string) string {
	sum := md5.Sum([]byte(text))
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func (a *App) handleThemesStylesheet(w http.ResponseWriter, r *http.Request) {
	text := a.themesStylesheetText()
	etag := md5Quoted(text)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", etag)
	if strings.Contains(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(text))
}

func themeSuffix(path string) string {
	lower := strings.ToLower(path)
	if idx := strings.LastIndex(lower, "."); idx >= 0 {
		return lower[idx:]
	}
	return ""
}

func isThemeScriptSuffix(suffix string) bool {
	return suffix == ".js" || suffix == ".mjs"
}

func resolveThemeAsset(themeID, sub string) (content []byte, suffix string, ok bool) {
	if themeID != themeNetflixID {
		return nil, "", false
	}
	parts := []string{}
	for _, p := range strings.Split(sub, "/") {
		if p == "" {
			continue
		}
		if p == "." || p == ".." || strings.Contains(p, "\\") || strings.ContainsRune(p, '\x00') {
			return nil, "", false
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return nil, "", false
	}
	rel := strings.Join(parts, "/")
	suffix = themeSuffix(rel)
	switch rel {
	case "theme.css":
		return netflixThemeCSS, suffix, true
	case "index.js":
		return netflixThemeJS, suffix, true
	default:
		return nil, "", false
	}
}

func (a *App) handleThemeFile(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	themeID := chi.URLParam(r, "theme_id")
	sub := chi.URLParam(r, "*")

	var viewer *auth.Principal
	if isThemeScriptSuffix(themeSuffix(sub)) {
		viewer = a.optionalLoginIgnoreInvalid(r)
	}

	content, suffix, ok := resolveThemeAsset(themeID, sub)
	if themeID != themeNetflixID {
		writeAppError(w, r, locale, apperr.NotFound("errors.themes.missing", nil))
		return
	}
	if !ok || themeFileTypes[suffix] == "" {
		writeAppError(w, r, locale, apperr.NotFound("errors.themes.fileMissing", nil))
		return
	}
	if isThemeScriptSuffix(suffix) && viewer == nil {
		writeAppError(w, r, locale, apperr.Unauthorized("errors.themes.signInRequired", nil))
		return
	}

	etag := md5Quoted(string(content))
	cache := "no-cache"
	if r.URL.Query().Get("v") != "" {
		cache = "public, max-age=31536000, immutable"
	}
	if isThemeScriptSuffix(suffix) {
		cache = strings.Replace(cache, "public", "private", 1)
	}
	w.Header().Set("Cache-Control", cache)
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Security-Policy", themeSandboxCSP)
	if strings.Contains(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	mediaType := themeFileTypes[suffix]
	if strings.HasPrefix(mediaType, "text/") {
		mediaType += "; charset=utf-8"
	}
	w.Header().Set("Content-Type", mediaType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
}
