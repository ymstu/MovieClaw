package httpapi

import (
	"net/http"
	"strings"
	"testing"
)

func TestThemesCatalogAndAssets(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/ui/themes", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous themes status=%d", rec.Code)
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/ui/themes", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("member themes status=%d body=%s", rec.Code, rec.Body.String())
	}
	list := decodeJSON(t, rec)["data"].([]any)
	if len(list) != 1 {
		t.Fatalf("themes=%v", list)
	}
	theme := list[0].(map[string]any)
	if theme["id"] != "netflix" || theme["label"] != "Netflix" || theme["layout"] != "cinema" ||
		theme["glass"] != false || theme["theme_color"] != "#000000" || theme["source"] != "bundled" ||
		theme["status"] != "ok" || theme["version"] != "1.2.0" || theme["reason"] != nil {
		t.Fatalf("theme=%v", theme)
	}
	if theme["description"] != "纯色平铺 · 品牌红 · 顶栏与横版卡片行的影院浏览形态" {
		t.Fatalf("zh description=%v", theme["description"])
	}
	preview := theme["preview"].(map[string]any)
	if preview["bg"] != "#141414" || preview["accent"] != "#e50914" {
		t.Fatalf("preview=%v", preview)
	}
	cssURL := theme["css"].(string)
	scriptURL := theme["script"].(string)
	if !strings.HasPrefix(cssURL, "/api/v1/ui/themes/netflix/theme.css?v=1.2.0-") {
		t.Fatalf("css url=%s", cssURL)
	}
	if !strings.HasPrefix(scriptURL, "/api/v1/ui/themes/netflix/index.js?v=1.2.0-") {
		t.Fatalf("script url=%s", scriptURL)
	}

	// Localized description follows the request locale.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/ui/themes", "", map[string]string{"Accept-Language": "en"}, admin...)
	enTheme := decodeJSON(t, rec)["data"].([]any)[0].(map[string]any)
	if enTheme["description"] != "Solid colors, brand red, top navigation and cinematic rows" {
		t.Fatalf("en description=%v", enTheme["description"])
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/ui/themes", "", map[string]string{"Accept-Language": "fr"}, admin...)
	frTheme := decodeJSON(t, rec)["data"].([]any)[0].(map[string]any)
	if frTheme["description"] != "Solid colors, brand red, top navigation and cinematic rows" {
		t.Fatalf("fr fallback description=%v", frTheme["description"])
	}

	// Aggregate stylesheet is public, has stable ETag and imports the theme CSS.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/ui/themes.css", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("themes.css status=%d body=%s", rec.Code, rec.Body.String())
	}
	text := rec.Body.String()
	if !strings.HasPrefix(text, "/* MovieClaw 网页主题（docs/design/theme-plugins.md §4.3） */\n") {
		t.Fatalf("stylesheet prefix=%q", text)
	}
	if !strings.Contains(text, `@layer properties, theme, base, utilities;`) {
		t.Fatalf("stylesheet missing layer order: %s", text)
	}
	if !strings.Contains(text, `@import url("`+cssURL+`");`) {
		t.Fatalf("stylesheet missing import: %s", text)
	}
	if rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("stylesheet cache=%q", rec.Header().Get("Cache-Control"))
	}
	etag := rec.Header().Get("ETag")
	if etag == "" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("stylesheet headers=%v", rec.Header())
	}
	rec304 := doRequest(t, app, http.MethodGet, "/api/v1/ui/themes.css", "", map[string]string{"If-None-Match": etag})
	if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 {
		t.Fatalf("stylesheet 304 status=%d body=%q", rec304.Code, rec304.Body.String())
	}

	// Theme CSS is public and immutable when versioned.
	css := doRequest(t, app, http.MethodGet, cssURL, "", nil)
	if css.Code != http.StatusOK || !strings.Contains(css.Body.String(), "html[data-theme=\"netflix\"]") {
		t.Fatalf("css status=%d body prefix=%q", css.Code, css.Body.String()[:min(80, css.Body.Len())])
	}
	if css.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("css cache=%q", css.Header().Get("Cache-Control"))
	}
	if css.Header().Get("Content-Security-Policy") != themeSandboxCSP {
		t.Fatalf("css csp=%q", css.Header().Get("Content-Security-Policy"))
	}
	if !strings.HasPrefix(css.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("css content-type=%q", css.Header().Get("Content-Type"))
	}
	cssETag := css.Header().Get("ETag")
	if rec := doRequest(t, app, http.MethodGet, cssURL, "", map[string]string{"If-None-Match": cssETag}); rec.Code != http.StatusNotModified {
		t.Fatalf("css 304 status=%d", rec.Code)
	}
	unversioned := doRequest(t, app, http.MethodGet, "/api/v1/ui/themes/netflix/theme.css", "", nil)
	if unversioned.Code != http.StatusOK || unversioned.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("unversioned css status=%d cache=%q", unversioned.Code, unversioned.Header().Get("Cache-Control"))
	}

	// Theme JS requires login, but stale cookies must not break public styles.
	jsAnon := doRequest(t, app, http.MethodGet, scriptURL, "", nil)
	if jsAnon.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous js status=%d", jsAnon.Code)
	}
	if _, _, key := errorFields(t, jsAnon); key != "errors.themes.signInRequired" {
		t.Fatalf("anonymous js key=%s", key)
	}
	stale := &http.Cookie{Name: "movieclaw_session", Value: "stale-token"}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/ui/themes.css", "", nil, stale); rec.Code != http.StatusOK {
		t.Fatalf("stale cookie stylesheet status=%d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodGet, cssURL, "", nil, stale); rec.Code != http.StatusOK {
		t.Fatalf("stale cookie css status=%d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodGet, scriptURL, "", nil, stale); rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale cookie js status=%d", rec.Code)
	}
	for _, cookies := range [][]*http.Cookie{admin, member} {
		js := doRequest(t, app, http.MethodGet, scriptURL, "", nil, cookies...)
		if js.Code != http.StatusOK || !strings.HasPrefix(js.Header().Get("Content-Type"), "text/javascript") {
			t.Fatalf("js status=%d headers=%v", js.Code, js.Header())
		}
		if js.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" {
			t.Fatalf("js cache=%q", js.Header().Get("Cache-Control"))
		}
	}
	jsUnversioned := doRequest(t, app, http.MethodGet, "/api/v1/ui/themes/netflix/index.js", "", nil, admin...)
	if jsUnversioned.Code != http.StatusOK || jsUnversioned.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("unversioned js status=%d cache=%q", jsUnversioned.Code, jsUnversioned.Header().Get("Cache-Control"))
	}

	// Unknown themes, unknown files and traversal attempts are 404.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/ui/themes/nope/theme.css", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing theme status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.themes.missing" {
		t.Fatalf("missing theme key=%s", key)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/ui/themes/netflix/missing.css", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing file status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.themes.fileMissing" {
		t.Fatalf("missing file key=%s", key)
	}
	for _, target := range []string{
		"/api/v1/ui/themes/netflix/%2e%2e/movieclaw-plugin.toml",
		"/api/v1/ui/themes/netflix/../movieclaw-plugin.toml",
		"/api/v1/ui/themes/netflix/assets/evil.html",
	} {
		if rec := doRequest(t, app, http.MethodGet, target, "", nil); rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}
}
