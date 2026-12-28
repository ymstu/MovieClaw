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

func TestPanSouSearchStatusSettingsAndToggle(t *testing.T) {
	var fail atomic.Bool
	var lastQuery atomic.Value
	var upstreamCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		if r.URL.Path != "/api/search" {
			http.NotFound(w, r)
			return
		}
		lastQuery.Store(r.URL.RawQuery)
		if fail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    0,
			"message": "success",
			"data": map[string]any{
				"merged_by_type": map[string]any{
					"quark": []map[string]any{
						{"url": "https://pan.quark.cn/s/abc", "password": "1234", "note": "流浪地球2 4K", "datetime": "2026-12-20T00:00:00Z", "source": "t.me/demo"},
					},
					"baidu": []map[string]any{
						{"url": "https://pan.baidu.com/s/1abc", "note": "流浪地球2 1080p"},
					},
				},
			},
		})
	}))
	defer srv.Close()

	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	// Unauthenticated requests are rejected.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/pansou/status", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/pansou/search", `{"keyword":"流浪地球2"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous search=%d", rec.Code)
	}

	// Built-in plugin is visible with its settings schema and defaults.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/"+pluginhost.BuiltinPanSou, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("plugin get status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := dataMap(t, rec)
	if view["builtin"] != true || view["removable"] != false || view["name"] != "盘搜资源（PanSou）" {
		t.Fatalf("plugin view=%v", view)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/"+pluginhost.BuiltinPanSou+"/settings", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("plugin settings=%d body=%s", rec.Code, rec.Body.String())
	}
	settings := dataMap(t, rec)
	values, _ := settings["values"].(map[string]any)
	if values["base_url"] != "http://192.168.0.108:8866" {
		t.Fatalf("default base_url=%v", values["base_url"])
	}
	cloudTypes, _ := values["cloud_types"].([]any)
	if len(cloudTypes) == 0 || cloudTypes[0] != "115" {
		t.Fatalf("default cloud_types=%v", values["cloud_types"])
	}
	fields, _ := settings["fields"].([]any)
	var cloudField map[string]any
	for _, raw := range fields {
		if m, ok := raw.(map[string]any); ok && m["key"] == "cloud_types" {
			cloudField = m
		}
	}
	options, _ := cloudField["options"].([]any)
	if len(options) < 8 || options[0] != "115" {
		t.Fatalf("cloud_types options=%v", cloudField)
	}

	// Default status is enabled and configured because the default URL is set.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/pansou/status", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	status := dataMap(t, rec)
	if status["enabled"] != true || status["configured"] != true {
		t.Fatalf("status=%v", status)
	}
	if types, _ := status["cloud_types"].([]any); len(types) == 0 {
		t.Fatalf("status cloud_types=%v", status["cloud_types"])
	}

	// Clearing base_url makes the plugin unconfigured; search returns 400.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/"+pluginhost.BuiltinPanSou+"/settings", `{"values":{"base_url":""}}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear base_url=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/pansou/status", "", nil, member...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["configured"] != false {
		t.Fatalf("unconfigured status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/pansou/search", `{"keyword":"流浪地球2"}`, nil, member...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfigured search=%d body=%s", rec.Code, rec.Body.String())
	}

	// Save settings through the unified wasm-plugins settings API.
	settingsBody := `{"values":{"base_url":"` + srv.URL + `","cloud_types":["quark","115","quark"],"timeout_seconds":10}}`
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/"+pluginhost.BuiltinPanSou+"/settings", settingsBody, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save settings=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/pansou/status", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("configured status=%d body=%s", rec.Code, rec.Body.String())
	}
	status = dataMap(t, rec)
	if status["enabled"] != true || status["configured"] != true {
		t.Fatalf("configured status=%v", status)
	}
	if got := status["cloud_types"].([]any); len(got) != 2 || got[0] != "quark" || got[1] != "115" {
		t.Fatalf("configured cloud_types=%v", got)
	}

	// Members can search; configured cloud types are forwarded to PanSou and
	// enforced client-side even when upstream returns extra types.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/pansou/search", `{"keyword":" 流浪地球2 "}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("search=%d body=%s", rec.Code, rec.Body.String())
	}
	query := lastQuery.Load().(string)
	for _, part := range []string{"kw=%E6%B5%81%E6%B5%AA%E5%9C%B0%E7%90%832", "res=all", "cloud_types=quark%2C115"} {
		if !strings.Contains(query, part) {
			t.Fatalf("upstream query=%q missing %q", query, part)
		}
	}
	data := dataMap(t, rec)
	if data["keyword"] != "流浪地球2" {
		t.Fatalf("keyword=%v", data["keyword"])
	}
	resources, _ := data["resources"].([]any)
	if len(resources) != 1 {
		t.Fatalf("resources=%v", data["resources"])
	}
	resource := resources[0].(map[string]any)
	if resource["pan_type"] != "quark" || resource["title"] != "流浪地球2 4K" || resource["password"] != "1234" {
		t.Fatalf("resource=%v", resource)
	}

	// The legacy "kw" key is accepted too.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/pansou/search", `{"kw":"三体"}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("kw search=%d body=%s", rec.Code, rec.Body.String())
	}

	// Invalid requests.
	for _, body := range []string{`{"keyword":""}`, `{"keyword":"   "}`, `{}`, `not-json`} {
		rec = doRequest(t, app, http.MethodPost, "/api/v1/pansou/search", body, nil, member...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid body %q status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}

	// Upstream failure maps to 502.
	fail.Store(true)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/pansou/search", `{"keyword":"流浪地球2"}`, nil, member...)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("upstream failure search=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "pansou") && !strings.Contains(rec.Body.String(), "PanSou") {
		t.Fatalf("upstream error body=%s", rec.Body.String())
	}

	// Disabled plugin rejects search with 503.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/"+pluginhost.BuiltinPanSou+"/enabled", `{"enabled":false}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable=%d body=%s", rec.Code, rec.Body.String())
	}
	callsBefore := upstreamCalls.Load()
	rec = doRequest(t, app, http.MethodPost, "/api/v1/pansou/search", `{"keyword":"流浪地球2"}`, nil, member...)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled search=%d body=%s", rec.Code, rec.Body.String())
	}
	if upstreamCalls.Load() != callsBefore {
		t.Fatalf("disabled plugin still called upstream")
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/pansou/status", "", nil, member...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["enabled"] != false {
		t.Fatalf("disabled status=%d body=%s", rec.Code, rec.Body.String())
	}
}
