package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/pluginhost"
)

func TestNanShareRe0SearchStatusAndSettings(t *testing.T) {
	var logins atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/login":
			logins.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"token": "nanshare-token", "username": "alice"},
			})
		case "/api/discover/resource/options":
			if r.Header.Get("Authorization") != "Bearer nanshare-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"hdhive_account": "HDHive", "transfer": map[string]any{}})
		case "/api/discover/resource/hdhive":
			if r.Header.Get("Authorization") != "Bearer nanshare-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["account_name"] != "HDHive" || req["media_type"] != "movie" || req["tmdb_id"].(float64) != 1368337 {
				t.Errorf("search request=%v", req)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"resources": []map[string]any{
					{
						"key":              "hdhive:odyssey",
						"slug":             "odyssey",
						"source":           "hdhive",
						"title":            "奥德赛 (2026)",
						"pan_type":         "guangya",
						"pan_label":        "光鸭",
						"share_size":       "196.13 GiB",
						"video_resolution": []string{"4K"},
						"unlock_points":    4,
						"is_unlocked":      false,
						"links":            []string{},
						"validate_status":  "valid",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	// Unauthenticated requests are rejected.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/nanshare/status", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/nanshare/re0/search", `{"tmdb_id":1368337,"media_type":"movie"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous search=%d", rec.Code)
	}

	// Built-in plugin is visible with its settings schema.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/"+pluginhost.BuiltinNanShareRe0, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("plugin get status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := dataMap(t, rec)
	if view["builtin"] != true || view["removable"] != false || view["name"] != "Re0 资源（NanShare）" {
		t.Fatalf("plugin view=%v", view)
	}

	// Not configured yet: status says enabled but unconfigured; search returns 400.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/nanshare/status", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	status := dataMap(t, rec)
	if status["enabled"] != true || status["configured"] != false {
		t.Fatalf("status data=%v", status)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/nanshare/re0/search", `{"tmdb_id":1368337,"media_type":"movie"}`, nil, member...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfigured search=%d body=%s", rec.Code, rec.Body.String())
	}

	// Save settings through the unified wasm-plugins settings API.
	settingsBody := `{"values":{"base_url":"` + srv.URL + `","username":"alice","password":"super-secret-pass","account_name":"","timeout_seconds":15}}`
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/"+pluginhost.BuiltinNanShareRe0+"/settings", settingsBody, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save settings=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "super-secret-pass") {
		t.Fatalf("settings response leaked password: %s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/"+pluginhost.BuiltinNanShareRe0+"/settings", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get settings=%d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "super-secret-pass") || !strings.Contains(rec.Body.String(), "********") {
		t.Fatalf("settings response=%s", rec.Body.String())
	}

	// Configured status.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/nanshare/status", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("configured status=%d", rec.Code)
	}
	status = dataMap(t, rec)
	if status["enabled"] != true || status["configured"] != true {
		t.Fatalf("configured status=%v", status)
	}

	// Member can search; account name is resolved from options when empty.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/nanshare/re0/search", `{"tmdb_id":1368337,"media_type":"movie"}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("search=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "super-secret-pass") || strings.Contains(rec.Body.String(), "nanshare-token") {
		t.Fatalf("search response leaked credentials: %s", rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["account_name"] != "HDHive" {
		t.Fatalf("account_name=%v", data["account_name"])
	}
	resources, _ := data["resources"].([]any)
	if len(resources) != 1 {
		t.Fatalf("resources=%v", data["resources"])
	}
	res := resources[0].(map[string]any)
	if res["key"] != "hdhive:odyssey" || res["pan_label"] != "光鸭" || res["title"] != "奥德赛 (2026)" {
		t.Fatalf("resource=%v", res)
	}

	// Second search reuses the cached token (options + search = 1 login).
	rec = doRequest(t, app, http.MethodPost, "/api/v1/nanshare/re0/search", `{"tmdb_id":1368337,"media_type":"movie"}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("second search=%d body=%s", rec.Code, rec.Body.String())
	}
	if logins.Load() != 1 {
		t.Fatalf("logins=%d, want 1", logins.Load())
	}

	// Invalid requests.
	for _, body := range []string{`{"tmdb_id":0,"media_type":"movie"}`, `{"tmdb_id":1,"media_type":"person"}`, `not-json`} {
		rec = doRequest(t, app, http.MethodPost, "/api/v1/nanshare/re0/search", body, nil, member...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid body %q status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}

	// Disabled plugin rejects search with 503.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/"+pluginhost.BuiltinNanShareRe0+"/enabled", `{"enabled":false}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/nanshare/re0/search", `{"tmdb_id":1368337,"media_type":"movie"}`, nil, member...)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled search=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/nanshare/status", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled status=%d", rec.Code)
	}
	if dataMap(t, rec)["enabled"] != false {
		t.Fatalf("disabled status=%s", rec.Body.String())
	}
}
