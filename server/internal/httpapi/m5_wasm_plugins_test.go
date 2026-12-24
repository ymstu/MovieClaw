package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/events"
)

type m5WasmKey struct {
	priv ed25519.PrivateKey
	pub  string
}

func newM5WasmKey(t *testing.T) m5WasmKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return m5WasmKey{priv: priv, pub: base64.StdEncoding.EncodeToString(pub)}
}

func m5WasmFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("../pluginhost/testdata/" + name + ".wasm")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func m5WasmManifest(id, version string, wasm []byte, perms map[string]any) map[string]any {
	sum := sha256.Sum256(wasm)
	m := map[string]any{
		"schema":      1,
		"id":          id,
		"name":        "Plugin " + id,
		"version":     version,
		"api_version": 1,
		"entrypoint":  "plugin.wasm",
		"sha256":      hex.EncodeToString(sum[:]),
		"publisher":   "MovieClaw Tests",
	}
	if perms != nil {
		m["permissions"] = perms
	}
	return m
}

func m5WasmPackage(t *testing.T, key m5WasmKey, manifest map[string]any, wasm []byte, web map[string]string) []byte {
	t.Helper()
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(key.priv, rawManifest)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	write := func(name string, data []byte) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	write("manifest.json", rawManifest)
	write("manifest.json.sig", []byte(base64.StdEncoding.EncodeToString(sig)))
	write("plugin.wasm", wasm)
	for name, content := range web {
		write("web/"+name, []byte(content))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func m5WasmUpload(t *testing.T, app *App, cookies []*http.Cookie, filename string, data []byte, manifest, signature string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if manifest != "" {
		_ = mw.WriteField("manifest", manifest)
	}
	if signature != "" {
		_ = mw.WriteField("signature", signature)
	}
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/wasm-plugins/packages", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	app.Router.ServeHTTP(rec, req)
	return rec
}

func m5WasmPerms() map[string]any {
	return map[string]any{
		"kv":       map[string]any{"namespaces": []string{"state"}},
		"settings": map[string]any{"fields": []map[string]any{{"key": "name", "label": "Name", "type": "string"}, {"key": "token", "label": "Token", "type": "string", "secret": true}}},
		"schedule": map[string]any{"cron": []string{"*/5 * * * *"}},
		"push":     map[string]any{"events": []string{"media.arrived"}},
		"webui":    map[string]any{"pages": []string{"settings"}},
	}
}

func TestWasmPluginsLifecycleSettingsWebAndEvents(t *testing.T) {
	key := newM5WasmKey(t)
	t.Setenv("UPDATE_MANIFEST_PUBKEY", key.pub)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	// Legacy plugin routes stay plain 404.
	for _, target := range []string{"/api/v1/app/plugins", "/api/v1/plugins/foo/web", "/api/v1/ui/apps"} {
		rec := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if rec.Code != http.StatusNotFound || strings.TrimSpace(rec.Body.String()) != `{"detail":"Not Found"}` {
			t.Fatalf("legacy route %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}

	// Admin required.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member list status=%d body=%s", rec.Code, rec.Body.String())
	}

	wasm := m5WasmFixture(t, "hostcall")
	manifest := m5WasmManifest("com.example.host", "1.0.0", wasm, m5WasmPerms())
	web := map[string]string{"index.html": "<h1>Plugin Web</h1>", "app.js": "console.log('ok')"}

	// Invalid signature rejected.
	badKey := newM5WasmKey(t)
	badManifest := m5WasmManifest("com.example.bad", "1.0.0", wasm, nil)
	badPkg := m5WasmPackage(t, badKey, badManifest, wasm, nil)
	rec = m5WasmUpload(t, app, admin, "bad.mcwasm", badPkg, "", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad signature status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, keyName := errorFields(t, rec); keyName != "wasmPlugins.errors.signatureInvalid" {
		t.Fatalf("bad signature key=%s", keyName)
	}

	// Upload valid package -> pending.
	pkg := m5WasmPackage(t, key, manifest, wasm, web)
	rec = m5WasmUpload(t, app, admin, "host.mcwasm", pkg, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	uploaded := dataMap(t, rec)
	if uploaded["state"] != "pending" || uploaded["enabled"] != false {
		t.Fatalf("uploaded view = %+v", uploaded)
	}

	// Approve only selected permissions.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/wasm-plugins/packages/com.example.host/approve",
		`{"permissions":["kv","settings","schedule","push","webui"]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", rec.Code, rec.Body.String())
	}
	approved := dataMap(t, rec)
	if approved["state"] != "active" || approved["enabled"] != true || approved["version"] != "1.0.0" {
		t.Fatalf("approved view = %+v", approved)
	}
	if len(approved["approved_permissions"].([]any)) != 5 {
		t.Fatalf("approved_permissions = %v", approved["approved_permissions"])
	}

	// List and detail.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	items := dataMap(t, rec)["items"].([]any)
	foundInstalled := false
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item["id"] == "com.example.host" {
			foundInstalled = true
		}
	}
	if !foundInstalled || len(items) < 4 {
		t.Fatalf("list items = %v", items)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/com.example.host", "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["id"] != "com.example.host" {
		t.Fatalf("detail status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Settings: secret masked, stored encrypted.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/com.example.host/settings", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("settings get status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/com.example.host/settings",
		`{"values":{"name":"Alice","token":"top-secret-token"}}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("settings put status=%d body=%s", rec.Code, rec.Body.String())
	}
	settings := dataMap(t, rec)
	values := settings["values"].(map[string]any)
	if values["name"] != "Alice" || values["token"] != "********" {
		t.Fatalf("settings values = %v", values)
	}
	var stored string
	var encrypted int
	if err := app.DB.SQL.QueryRow(`SELECT value_json, encrypted FROM wasm_plugin_setting WHERE plugin_id = ? AND "key" = 'token'`, "com.example.host").Scan(&stored, &encrypted); err != nil {
		t.Fatal(err)
	}
	if encrypted != 1 || !strings.HasPrefix(strings.Trim(stored, `"`), "enc::") || strings.Contains(stored, "top-secret-token") {
		t.Fatalf("stored token = %q encrypted=%d", stored, encrypted)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/com.example.host/settings",
		`{"values":{"bogus":"x"}}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid settings status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Web hosting: same-origin iframe headers, ETag, traversal rejection.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/com.example.host/web", "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "<h1>Plugin Web</h1>" {
		t.Fatalf("web root status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Frame-Options") != "SAMEORIGIN" || rec.Header().Get("Content-Security-Policy") != "frame-ancestors 'self'" {
		t.Fatalf("web headers = %v", rec.Header())
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/com.example.host/web", "", map[string]string{"If-None-Match": etag}, admin...)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("etag status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/com.example.host/web/..%2F..%2Fsecret", "", nil, admin...)
	if rec.Code == http.StatusOK {
		t.Fatalf("traversal served: %s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/com.example.host/web?page=settings", "", nil, admin...)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "rendered") {
		t.Fatalf("render page status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Logs/audit.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/com.example.host/logs", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("logs status=%d body=%s", rec.Code, rec.Body.String())
	}
	audit := dataMap(t, rec)["audit"].([]any)
	if len(audit) == 0 {
		t.Fatal("expected audit entries")
	}

	// Event delivery through domain_event/event_consumer.
	if _, err := app.Events.Emit(context.Background(), events.EmitArg{Name: "media.arrived", Payload: map[string]any{"item": 7}}); err != nil {
		t.Fatal(err)
	}
	if err := app.PluginHost.ProcessEventsOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	var cursor int64
	if err := app.DB.SQL.QueryRow(`SELECT cursor FROM event_consumer WHERE consumer_id = 'wasm:com.example.host'`).Scan(&cursor); err != nil {
		t.Fatal(err)
	}
	if cursor == 0 {
		t.Fatal("event consumer cursor did not advance")
	}

	// Upgrade, rollback, disable/enable, uninstall.
	echo := m5WasmFixture(t, "echo")
	manifest2 := m5WasmManifest("com.example.host", "2.0.0", echo, nil)
	pkg2 := m5WasmPackage(t, key, manifest2, echo, nil)
	rec = m5WasmUpload(t, app, admin, "host2.mcwasm", pkg2, "", "")
	if rec.Code != http.StatusOK || dataMap(t, rec)["pending_version"] != "2.0.0" {
		t.Fatalf("upgrade upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/wasm-plugins/packages/com.example.host/approve", "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["version"] != "2.0.0" {
		t.Fatalf("upgrade approve status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/wasm-plugins/com.example.host/rollback", "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["version"] != "1.0.0" {
		t.Fatalf("rollback status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/com.example.host/enabled", `{"enabled":false}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["state"] != "disabled" {
		t.Fatalf("disable status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/com.example.host/enabled", `{"enabled":true}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["state"] != "active" {
		t.Fatalf("enable status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/wasm-plugins/com.example.host?purge_data=true", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("uninstall status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/com.example.host", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("detail after uninstall status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestWasmPluginsRawWasmAndDeadLetters(t *testing.T) {
	key := newM5WasmKey(t)
	t.Setenv("UPDATE_MANIFEST_PUBKEY", key.pub)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	fail := m5WasmFixture(t, "handle_fail")
	manifest := m5WasmManifest("com.example.fail", "1.0.0", fail, map[string]any{
		"push": map[string]any{"events": []string{"media.arrived"}},
	})
	rawManifest, _ := json.Marshal(manifest)
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(key.priv, rawManifest))
	rec := m5WasmUpload(t, app, admin, "fail.wasm", fail, string(rawManifest), sig)
	if rec.Code != http.StatusOK {
		t.Fatalf("raw wasm upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/wasm-plugins/packages/com.example.fail/approve", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := app.Events.Emit(context.Background(), events.EmitArg{Name: "media.arrived"}); err != nil {
		t.Fatal(err)
	}
	if err := app.PluginHost.ProcessEventsOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/com.example.fail/dead-letters", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("dead letters status=%d body=%s", rec.Code, rec.Body.String())
	}
	items := dataMap(t, rec)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("dead letters = %v", items)
	}
	letter := items[0].(map[string]any)
	id := int64(letter["id"].(float64))
	rec = doRequest(t, app, http.MethodPost, "/api/v1/wasm-plugins/com.example.fail/dead-letters/"+itoa64(id)+"/replay", "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("replay failing plugin status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func itoa64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
