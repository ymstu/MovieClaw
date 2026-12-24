package httpapi

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/contracts"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/config"
	"github.com/movieclaw/movieclaw/server/internal/seed"
)

func newTestApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	for _, key := range []string{
		"APP_NAME", "APP_ENV", "DATABASE_URL", "MASTER_KEY", "SECRET_KEY_FILE",
		"MEDIA_DIR", "METADATA_DIR", "LOG_DIR", "SESSION_COOKIE_SECURE",
		"PEOPLE_IMAGES_DIR", "MOVIECLAW_TRANSCODE_DIR", "MOVIECLAW_PLAYBACK_SUBS_CACHE_DIR",
		"MOVIECLAW_TRICKPLAY_CACHE_DIR", "MOVIECLAW_REELS_CACHE_DIR", "MOVIECLAW_REELS_CLIPS_DIR",
		"IMAGE_CACHE_DIR", "MOVIECLAW_OFFLINE_EXPORTS_DIR", "MOVIECLAW_PLAYBACK_CUES_CACHE_DIR",
		"MOVIECLAW_AUDIO_FINGERPRINT_DIR", "SITE_CONFIGS_DIR", "AGENT_WORKSPACE_DIR",
		"AGENT_SESSIONS_DIR", "AGENT_SKILLS_DIR", "MOVIECLAW_UPDATES_DIR", "MOVIECLAW_WEB_PORT_FILE",
		"MOVIECLAW_WEB_DIR",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("MOVIECLAW_DATA_DIR", dir)
	if _, err := seed.Generate(context.Background(), seed.Options{DataDir: dir, Items: 100, Files: 180}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	app, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("httpapi.New: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	disableStrmPrefetchForTest(t, app)
	return app
}

func doRequest(t *testing.T, app *App, method, target, body string, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	app.Router.ServeHTTP(rec, req)
	return rec
}

func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON %q: %v", rec.Body.String(), err)
	}
	return out
}

func loginCookies(t *testing.T, app *App, username, password string, existing ...*http.Cookie) ([]*http.Cookie, *httptest.ResponseRecorder) {
	t.Helper()
	body := `{"username":"` + username + `","password":"` + password + `"}`
	rec := doRequest(t, app, http.MethodPost, "/api/v1/auth/login", body, nil, existing...)
	if rec.Code != http.StatusOK {
		t.Fatalf("login %s status=%d body=%s", username, rec.Code, rec.Body.String())
	}
	return rec.Result().Cookies(), rec
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestHealthProofAndHeaders(t *testing.T) {
	app := newTestApp(t)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/health?nonce=abcdefghijklmnop", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	want := `{"status":"ok","service":"movieclaw","environment":"production","spec_hash":"dc322d18334ee750","version":"0.54.0","instance_id":"e1d187256d85e3ee74d5c4b76d7c8e8e","proof":"Ylp_k_qTaHYQZ5yiCIPrnrVPMNiD8kr0m1cVDwF9-8LDImmK9WgAwIwvVwIgzRFYVzrVUm1RX3DkhTXX2fJQCw"}`
	if rec.Body.String() != want {
		t.Fatalf("health body\n got %s\nwant %s", rec.Body.String(), want)
	}
	for k, v := range map[string]string{
		"Content-Type":            "application/json",
		"Content-Language":        "zh-Hans",
		"Vary":                    "Accept-Language, Cookie",
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "frame-ancestors 'none'; object-src 'none'; base-uri 'none'",
		"Referrer-Policy":         "no-referrer",
		"X-Movieclaw-Spec-Hash":   contracts.SpecHash,
	} {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("header %s = %q, want %q", k, got, v)
		}
	}

	// No/invalid nonce -> proof null.
	for _, target := range []string{"/api/v1/health", "/api/v1/health?nonce=short"} {
		rec := doRequest(t, app, http.MethodGet, target, "", nil)
		body := decodeJSON(t, rec)
		if body["proof"] != nil {
			t.Errorf("%s proof = %v, want null", target, body["proof"])
		}
	}
}

func TestLocaleNegotiation(t *testing.T) {
	app := newTestApp(t)
	cases := []struct {
		headers map[string]string
		cookie  string
		want    string
	}{
		{map[string]string{"Accept-Language": "en-US,en;q=0.9"}, "", "en"},
		{map[string]string{"Accept-Language": "zh-CN,zh;q=0.9"}, "", "zh-Hans"},
		{map[string]string{"Accept-Language": "de;q=0.5,en;q=0.9"}, "", "en"},
		{map[string]string{"Accept-Language": "fr-FR"}, "", "en"},
		{map[string]string{"Accept-Language": "en"}, "de", "de"},
		{map[string]string{"Accept-Language": "fr"}, "fr-FR", "en"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
		for k, v := range tc.headers {
			req.Header.Set(k, v)
		}
		if tc.cookie != "" {
			req.AddCookie(&http.Cookie{Name: "mc_locale", Value: tc.cookie})
		}
		rec := httptest.NewRecorder()
		app.Router.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Language"); got != tc.want {
			t.Errorf("headers=%v cookie=%q Content-Language=%q, want %q", tc.headers, tc.cookie, got, tc.want)
		}
	}
}

func TestAdminLoginMeLibrariesAndLogout(t *testing.T) {
	app := newTestApp(t)
	cookies, rec := loginCookies(t, app, "admin", "movieclaw-m0-pass")
	if got := rec.Header().Get("Content-Language"); got != "zh-Hans" {
		t.Fatalf("Content-Language=%q", got)
	}
	rawCookies := rec.Header().Values("Set-Cookie")
	if len(rawCookies) != 2 {
		t.Fatalf("Set-Cookie count = %d: %v", len(rawCookies), rawCookies)
	}
	if !strings.HasPrefix(rawCookies[0], "movieclaw_session=mclaw_") ||
		!strings.HasSuffix(rawCookies[0], "; HttpOnly; Max-Age=604800; Path=/; SameSite=lax") {
		t.Errorf("session cookie format: %s", rawCookies[0])
	}
	if !strings.HasPrefix(rawCookies[1], "movieclaw_accounts=") ||
		!strings.HasSuffix(rawCookies[1], "; HttpOnly; Max-Age=2592000; Path=/; SameSite=lax") {
		t.Errorf("accounts cookie format: %s", rawCookies[1])
	}
	wantLogin := `{"success":true,"code":"OK","message":"登录成功","data":{"username":"admin","nickname":"admin","avatar_url":null,"role":"admin","capabilities":{"allow_subscribe":true,"allow_search":true,"allow_direct_download":true,"allow_video_download":true},"device":null}}`
	if rec.Body.String() != wantLogin {
		t.Fatalf("login body\n got %s\nwant %s", rec.Body.String(), wantLogin)
	}
	session := findCookie(cookies, "movieclaw_session")
	if session == nil {
		t.Fatal("missing session cookie")
	}

	me := doRequest(t, app, http.MethodGet, "/api/v1/auth/me", "", nil, session)
	if me.Code != http.StatusOK {
		t.Fatalf("me status=%d body=%s", me.Code, me.Body.String())
	}
	meBody := decodeJSON(t, me)
	data := meBody["data"].(map[string]any)
	device := data["device"].(map[string]any)
	if !strings.HasPrefix(device["id"].(string), "ld-") || device["kind"] != "web" || device["name"] != "浏览器" {
		t.Errorf("device = %#v", device)
	}

	libs := doRequest(t, app, http.MethodGet, "/api/v1/libraries", "", nil, session)
	if libs.Code != http.StatusOK {
		t.Fatalf("libraries status=%d body=%s", libs.Code, libs.Body.String())
	}
	libBody := decodeJSON(t, libs)
	list := libBody["data"].([]any)
	if len(list) != 2 {
		t.Fatalf("libraries len=%d", len(list))
	}
	first := list[0].(map[string]any)
	if first["id"].(float64) != 1 || first["name"] != "电影库" || first["kind"] != "movie" {
		t.Errorf("first library = %#v", first)
	}
	stats := first["stats"].(map[string]any)
	if stats["item_count"].(float64) != 64 || stats["file_count"].(float64) != 128 {
		t.Errorf("stats = %#v", stats)
	}
	if !reflect.DeepEqual(first["member_ids"], []any{float64(1)}) {
		t.Errorf("member_ids = %#v", first["member_ids"])
	}
	if first["root_paths"].([]any)[0] != "/media/movies" || first["primary_root"] != "/media/movies" {
		t.Errorf("root paths = %#v / %#v", first["root_paths"], first["primary_root"])
	}

	tv := doRequest(t, app, http.MethodGet, "/api/v1/libraries?kind=tv", "", nil, session)
	tvList := decodeJSON(t, tv)["data"].([]any)
	if len(tvList) != 1 || tvList[0].(map[string]any)["id"].(float64) != 2 {
		t.Errorf("kind=tv list = %#v", tvList)
	}
	bad := doRequest(t, app, http.MethodGet, "/api/v1/libraries?scope=nope", "", nil, session)
	if bad.Code != http.StatusUnprocessableEntity {
		t.Errorf("bad scope status=%d body=%s", bad.Code, bad.Body.String())
	}
	if body := decodeJSON(t, bad); body["code"] != "VALIDATION_ERROR" {
		t.Errorf("bad scope body = %#v", body)
	}

	// Admin hidden library: visible omits, scope=all includes with viewer_access=false.
	if _, err := app.DB.SQL.Exec("UPDATE library SET admin_visible=0 WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	visible := decodeJSON(t, doRequest(t, app, http.MethodGet, "/api/v1/libraries", "", nil, session))["data"].([]any)
	if len(visible) != 1 {
		t.Errorf("visible after hiding = %d", len(visible))
	}
	all := decodeJSON(t, doRequest(t, app, http.MethodGet, "/api/v1/libraries?scope=all", "", nil, session))["data"].([]any)
	if len(all) != 2 || all[1].(map[string]any)["viewer_access"] != false {
		t.Errorf("scope=all after hiding = %#v", all)
	}

	// Logout revokes the session and clears cookies.
	out := doRequest(t, app, http.MethodPost, "/api/v1/auth/logout", "", nil, session)
	if out.Code != http.StatusOK {
		t.Fatalf("logout status=%d body=%s", out.Code, out.Body.String())
	}
	if msg := decodeJSON(t, out)["message"]; msg != "已退出登录" {
		t.Errorf("logout message = %v", msg)
	}
	deleteCookies := out.Header().Values("Set-Cookie")
	if len(deleteCookies) != 2 {
		t.Fatalf("logout Set-Cookie = %v", deleteCookies)
	}
	for _, c := range deleteCookies {
		if !strings.Contains(c, `=""`) || !strings.Contains(c, "Max-Age=0; Path=/; SameSite=lax") {
			t.Errorf("delete cookie format: %s", c)
		}
	}
	after := doRequest(t, app, http.MethodGet, "/api/v1/auth/me", "", nil, session)
	if after.Code != http.StatusUnauthorized {
		t.Fatalf("me after logout status=%d body=%s", after.Code, after.Body.String())
	}
	wantErr := `{"success":false,"code":"UNAUTHORIZED","message":"登录状态已失效，请重新登录","message_key":"errors.auth.sessionRevoked","params":{}}`
	if after.Body.String() != wantErr {
		t.Fatalf("unauthorized body\n got %s\nwant %s", after.Body.String(), wantErr)
	}
}

func TestMemberLoginVisibilityAndAccountSwitching(t *testing.T) {
	app := newTestApp(t)
	adminCookies, _ := loginCookies(t, app, "admin", "movieclaw-m0-pass")
	adminSession := findCookie(adminCookies, "movieclaw_session")
	adminAccounts := findCookie(adminCookies, "movieclaw_accounts")

	memberCookies, rec := loginCookies(t, app, "viewer", "movieclaw-m0-pass", adminSession, adminAccounts)
	loginBody := decodeJSON(t, rec)
	data := loginBody["data"].(map[string]any)
	if data["role"] != "member" || data["username"] != "viewer" {
		t.Fatalf("member login data = %#v", data)
	}
	caps := data["capabilities"].(map[string]any)
	if caps["allow_subscribe"] != true || caps["allow_search"] != false ||
		caps["allow_direct_download"] != false || caps["allow_video_download"] != true {
		t.Errorf("member capabilities = %#v", caps)
	}
	memberSession := findCookie(memberCookies, "movieclaw_session")
	memberAccounts := findCookie(memberCookies, "movieclaw_accounts")
	if memberSession == nil || memberAccounts == nil {
		t.Fatal("missing member cookies")
	}
	// The accounts bag must contain both accounts (member first).
	accountsBody := decodeJSON(t, doRequest(t, app, http.MethodGet, "/api/v1/auth/me", "", nil, memberSession))
	if accountsBody["data"].(map[string]any)["role"] != "member" {
		t.Fatalf("member me = %#v", accountsBody)
	}

	libs := decodeJSON(t, doRequest(t, app, http.MethodGet, "/api/v1/libraries", "", nil, memberSession))
	list := libs["data"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["id"].(float64) != 1 {
		t.Fatalf("member libraries = %#v", list)
	}
	lib := list[0].(map[string]any)
	if len(lib["root_paths"].([]any)) != 0 || lib["primary_root"] != nil {
		t.Errorf("member root paths leaked: %#v / %#v", lib["root_paths"], lib["primary_root"])
	}
	if len(lib["member_ids"].([]any)) != 0 {
		t.Errorf("member member_ids leaked: %#v", lib["member_ids"])
	}
	all := decodeJSON(t, doRequest(t, app, http.MethodGet, "/api/v1/libraries?scope=all", "", nil, memberSession))
	if len(all["data"].([]any)) != 1 {
		t.Errorf("member scope=all = %#v", all)
	}

	// Logout the member: switches to the admin account saved in the bag.
	out := doRequest(t, app, http.MethodPost, "/api/v1/auth/logout", "", nil, memberSession, memberAccounts)
	if out.Code != http.StatusOK {
		t.Fatalf("switch logout status=%d body=%s", out.Code, out.Body.String())
	}
	switched := decodeJSON(t, out)
	if switched["message"] != "已退出登录，已切换到 admin" {
		t.Errorf("switch message = %v", switched["message"])
	}
	if switched["data"].(map[string]any)["role"] != "admin" {
		t.Errorf("switch data = %#v", switched["data"])
	}
	setCookies := out.Header().Values("Set-Cookie")
	if len(setCookies) != 2 || !strings.Contains(setCookies[0], "Max-Age=2592000") {
		t.Errorf("switch Set-Cookie = %v", setCookies)
	}
	// The old member token is revoked.
	oldMe := doRequest(t, app, http.MethodGet, "/api/v1/auth/me", "", nil, memberSession)
	if oldMe.Code != http.StatusUnauthorized {
		t.Errorf("old member token still valid: %d %s", oldMe.Code, oldMe.Body.String())
	}
}

func TestLegacySessionCookie(t *testing.T) {
	app := newTestApp(t)
	secret, err := app.Auth.GetSessionSecret(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	token, err := auth.LegacySessionToken(secret, "admin", time.Now().Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/auth/me", "", nil, &http.Cookie{Name: auth.SessionCookieName, Value: token})
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy me status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := decodeJSON(t, rec)["data"].(map[string]any)
	if data["role"] != "admin" || data["device"] != nil {
		t.Errorf("legacy me data = %#v", data)
	}
}

func TestErrorEnvelopesValidationAndRemovedRoutes(t *testing.T) {
	app := newTestApp(t)
	wrong := doRequest(t, app, http.MethodPost, "/api/v1/auth/login", `{"username":"admin","password":"wrong"}`, nil)
	if wrong.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password status=%d body=%s", wrong.Code, wrong.Body.String())
	}
	wantWrong := `{"success":false,"code":"UNAUTHORIZED","message":"用户名或密码错误","message_key":"errors.auth.wrongPassword","params":{}}`
	if wrong.Body.String() != wantWrong {
		t.Fatalf("wrong password body\n got %s\nwant %s", wrong.Body.String(), wantWrong)
	}

	invalid := doRequest(t, app, http.MethodPost, "/api/v1/auth/login", `{"username":"","password":1}`, nil)
	if invalid.Code != http.StatusUnprocessableEntity {
		t.Fatalf("validation status=%d body=%s", invalid.Code, invalid.Body.String())
	}
	invalidBody := decodeJSON(t, invalid)
	if invalidBody["success"] != false || invalidBody["code"] != "VALIDATION_ERROR" {
		t.Errorf("validation envelope = %#v", invalidBody)
	}
	if details, ok := invalidBody["details"].([]any); !ok || len(details) < 2 {
		t.Errorf("validation details = %#v", invalidBody["details"])
	}

	notFound := doRequest(t, app, http.MethodGet, "/api/v1/does-not-exist", "", nil)
	if notFound.Code != http.StatusNotFound || notFound.Body.String() != `{"detail":"Not Found"}` {
		t.Errorf("unknown route = %d %s", notFound.Code, notFound.Body.String())
	}
	if notFound.Header().Get("X-Movieclaw-Spec-Hash") != contracts.SpecHash {
		t.Errorf("404 missing spec hash")
	}
	methodNotAllowed := doRequest(t, app, http.MethodPost, "/api/v1/health", "", nil)
	if methodNotAllowed.Code != http.StatusMethodNotAllowed || methodNotAllowed.Body.String() != `{"detail":"Method Not Allowed"}` {
		t.Errorf("method mismatch = %d %s", methodNotAllowed.Code, methodNotAllowed.Body.String())
	}

	paramRe := regexp.MustCompile(`\{[^}]+\}`)
	for _, route := range contracts.RemovedRoutes {
		path := paramRe.ReplaceAllString(route.Path, "1")
		rec := doRequest(t, app, route.Method, path, "", nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("removed route %s %s returned %d body=%s", route.Method, path, rec.Code, rec.Body.String())
			continue
		}
		if rec.Body.String() != `{"detail":"Not Found"}` {
			t.Errorf("removed route %s %s body=%s", route.Method, path, rec.Body.String())
		}
		if rec.Header().Get("X-Movieclaw-Spec-Hash") != contracts.SpecHash {
			t.Errorf("removed route %s %s missing spec hash", route.Method, path)
		}
	}
}

func TestRemovedConfigAndSourceTokensAbsent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MOVIECLAW_DATA_DIR", dir)
	for _, key := range []string{"DATABASE_URL", "MASTER_KEY", "SECRET_KEY_FILE", "MEDIA_DIR", "METADATA_DIR", "LOG_DIR"} {
		t.Setenv(key, "")
	}
	removedEnv := map[string]string{
		"MOVIECLAW_OCR_DIR":                filepath.Join(dir, "ppocr"),
		"MOVIECLAW_ASR_DIR":                filepath.Join(dir, "asr"),
		"MOVIECLAW_VAD_DIR":                filepath.Join(dir, "silero-vad"),
		"MOVIECLAW_SUBTITLE_GEN_CACHE_DIR": filepath.Join(dir, "subtitle_gen"),
		"MOVIECLAW_MODELS_DIR":             filepath.Join(dir, "models"),
		"MOVIECLAW_NER_DIR":                filepath.Join(dir, "ner"),
		"MOVIECLAW_SAFE_MODE":              "1",
		"MOVIECLAW_PLUGIN_UID":             "65534",
		"PLUGIN_CATALOG_URL":               "https://example.invalid/catalog.json",
		"PLUGIN_CATALOG_ALLOW_UNSIGNED":    "1",
	}
	for k, v := range removedEnv {
		t.Setenv(k, v)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.EnsureDataLayout(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ppocr", "asr", "models", "ner", "plugins", "SAFE_MODE", "plugins.yaml"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("removed path %s was created", name)
		}
	}
	// Config must not expose removed-feature fields.
	rt := reflect.TypeOf(cfg)
	for i := 0; i < rt.NumField(); i++ {
		name := strings.ToLower(rt.Field(i).Name)
		for _, token := range []string{"ocr", "asr", "ner", "plugin", "safemode"} {
			if strings.Contains(name, token) {
				t.Errorf("Config field %s looks like a removed feature", rt.Field(i).Name)
			}
		}
	}

	// Production Go sources and embedded catalogs must not reference removed
	// routes, env vars, tables or package names.
	root := filepath.Join("..", "..")
	tokens := append([]string{}, contracts.RemovedEnvVars...)
	tokens = append(tokens,
		"/api/v1/app/plugins", "/api/v1/plugins/", "/api/v1/ui/apps",
		"/api/v1/app/update/model", "/subtitles/generations", "/subtitles/generation-preview",
		"plugin_callback", "plugin_data", "mcplugin", "ppocr", "models/ner", "models/asr",
		"plugins.yaml", "SAFE_MODE",
	)
	var files []string
	for _, sub := range []string{filepath.Join(root, "internal"), filepath.Join(root, "cmd")} {
		err := filepath.WalkDir(sub, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if strings.HasSuffix(path, "_test.go") {
				return nil
			}
			if strings.HasSuffix(path, ".go") || strings.HasSuffix(path, ".json") {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		for _, token := range tokens {
			if strings.Contains(text, token) {
				t.Errorf("%s contains removed-feature token %q", file, token)
			}
		}
	}
}
