package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/config"
	"github.com/movieclaw/movieclaw/server/internal/pluginhost"
	"github.com/movieclaw/movieclaw/server/internal/seed"
)

func newAcceptanceTestApp(t *testing.T) *App {
	t.Helper()
	app := newAcceptanceTestAppRaw(t)
	disableStrmPrefetchForTest(t, app)
	return app
}

func newAcceptanceTestAppRaw(t *testing.T) *App {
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
	if _, err := seed.Generate(context.Background(), seed.Options{DataDir: dir, Profile: "acceptance"}); err != nil {
		t.Fatalf("seed acceptance: %v", err)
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
	return app
}

func disableStrmPrefetchForTest(t *testing.T, app *App) {
	t.Helper()
	if app.PluginHost == nil {
		return
	}
	if _, err := app.PluginHost.SetEnabled(context.Background(), pluginhost.BuiltinStrmPrefetch, false); err != nil {
		t.Fatalf("disable strm-prefetch: %v", err)
	}
}

func loginAccount(t *testing.T, app *App, username, password string) []*http.Cookie {
	t.Helper()
	body := `{"username":"` + username + `","password":"` + password + `"}`
	rec := doRequest(t, app, http.MethodPost, "/api/v1/auth/login", body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login %s status=%d body=%s", username, rec.Code, rec.Body.String())
	}
	return rec.Result().Cookies()
}

func adminCookies(t *testing.T, app *App) []*http.Cookie {
	return loginAccount(t, app, "admin", "s3cret-pass")
}

func memberCookies(t *testing.T, app *App) []*http.Cookie {
	return loginAccount(t, app, "family", "family-pass-1")
}

func dataMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	body := decodeJSON(t, rec)
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data is not object: %s", rec.Body.String())
	}
	return data
}

func errorFields(t *testing.T, rec *httptest.ResponseRecorder) (string, string, string) {
	t.Helper()
	body := decodeJSON(t, rec)
	if body["success"] != false {
		t.Fatalf("expected error success=false: %s", rec.Body.String())
	}
	code, _ := body["code"].(string)
	msg, _ := body["message"].(string)
	key, _ := body["message_key"].(string)
	return code, msg, key
}

func writeMediaFile(t testing.TB, dir, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func setFileRow(t *testing.T, app *App, id int64, path, container string) {
	t.Helper()
	info, err := os.Stat(path)
	var size int64
	if err == nil {
		size = info.Size()
	}
	if _, err := app.DB.SQL.Exec("UPDATE library_file SET file_path = ?, size_bytes = ?, container = ? WHERE id = ?", path, size, container, id); err != nil {
		t.Fatal(err)
	}
}

func extractTokenFromURL(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse url %q: %v", raw, err)
	}
	return u.Query().Get("token")
}

func decodeTokenPayload(t *testing.T, token string) map[string]any {
	t.Helper()
	encoded, _, ok := strings.Cut(token, ".")
	if !ok {
		t.Fatalf("token has no dot: %q", token)
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("json payload: %v", err)
	}
	return out
}
