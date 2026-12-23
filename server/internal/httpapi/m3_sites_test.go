package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/sites"
)

func waitSiteStatus(t *testing.T, app *App, siteID, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec := doRequest(t, app, http.MethodGet, "/api/v1/sites/"+siteID, "", nil, adminCookies(t, app)...)
		if rec.Code == http.StatusOK {
			data := dataMap(t, rec)
			if data["status"] == want {
				return data
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("site %s did not reach status %s", siteID, want)
	return nil
}

func TestSiteCatalog(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/sites/catalog", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("catalog status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list []map[string]any
	if err := json.Unmarshal(mustJSON(t, rec.Body.Bytes()), &list); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	if len(list) != 26 {
		t.Fatalf("catalog len=%d want 26", len(list))
	}
	byID := map[string]map[string]any{}
	for _, item := range list {
		byID[item["site_id"].(string)] = item
	}
	mteam, ok := byID["mteam"]
	if !ok {
		t.Fatal("missing mteam")
	}
	types := mteam["supported_auth_types"].([]any)
	if len(types) != 1 || types[0].(map[string]any)["auth_type"] != "apikey" {
		t.Fatalf("mteam types=%v", types)
	}
	ttg, ok := byID["ttg"]
	if !ok {
		t.Fatal("missing ttg")
	}
	reqs := map[string][]any{}
	for _, entry := range ttg["supported_auth_types"].([]any) {
		m := entry.(map[string]any)
		reqs[m["auth_type"].(string)] = m["required_fields"].([]any)
	}
	if len(reqs["cookie"]) != 1 || reqs["cookie"][0] != "cookie" {
		t.Fatalf("ttg cookie reqs=%v", reqs["cookie"])
	}
	if len(reqs["credential"]) != 2 {
		t.Fatalf("ttg credential reqs=%v", reqs["credential"])
	}
}

func TestSiteConfigureValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	cases := []struct {
		name string
		body string
		code int
		err  string
	}{
		{"unsupported auth", `{"site_id":"mteam","auth_type":"cookie","cookie":"x"}`, http.StatusBadRequest, "BAD_REQUEST"},
		{"missing fields", `{"site_id":"ttg","auth_type":"credential","username":"u"}`, http.StatusBadRequest, "BAD_REQUEST"},
		{"unknown site", `{"site_id":"nope","auth_type":"cookie","cookie":"x"}`, http.StatusNotFound, "RESOURCE_NOT_FOUND"},
		{"bad auth enum", `{"site_id":"mteam","auth_type":"other"}`, http.StatusUnprocessableEntity, "VALIDATION_ERROR"},
	}
	for _, tc := range cases {
		rec := doRequest(t, app, http.MethodPost, "/api/v1/sites", tc.body, nil, admin...)
		if rec.Code != tc.code {
			t.Fatalf("%s: status=%d want %d body=%s", tc.name, rec.Code, tc.code, rec.Body.String())
		}
		code, _, _ := errorFields(t, rec)
		if code != tc.err {
			t.Fatalf("%s: code=%s want %s", tc.name, code, tc.err)
		}
	}
}

func TestSiteVerifyActiveEncryptedAndDesensitized(t *testing.T) {
	old := siteVerifyBaseURL
	base := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		base = "http://" + r.Host
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	siteVerifyBaseURL = func(cfg sites.SiteConfig) string { return srv.URL }
	t.Cleanup(func() { siteVerifyBaseURL = old })

	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/sites", `{"site_id":"mteam","auth_type":"apikey","api_key":"secret-key"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["status"] != "verifying" {
		t.Fatalf("initial status=%v", data["status"])
	}
	for _, key := range []string{"api_key", "cookie", "password", "username"} {
		if _, ok := data[key]; ok {
			t.Fatalf("response leaks %s: %v", key, data)
		}
	}
	var stored string
	if err := app.DB.SQL.QueryRow(`SELECT api_key FROM site_credential WHERE site_id='mteam'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored, "enc::") || strings.Contains(stored, "secret-key") {
		t.Fatalf("api_key not encrypted: %q", stored)
	}
	detail := waitSiteStatus(t, app, "mteam", "active")
	if detail["usable"] != true {
		t.Fatalf("usable=%v", detail["usable"])
	}
	if detail["last_error"] != nil {
		t.Fatalf("last_error=%v", detail["last_error"])
	}
	if detail["profile"] == nil {
		t.Fatalf("missing profile")
	}
	_ = base
}

func TestSiteVerifyFailureAndStatusToggle(t *testing.T) {
	old := siteVerifyBaseURL
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	siteVerifyBaseURL = func(cfg sites.SiteConfig) string { return srv.URL }
	t.Cleanup(func() { siteVerifyBaseURL = old })

	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/sites", `{"site_id":"ttg","auth_type":"credential","username":"u","password":"p"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	detail := waitSiteStatus(t, app, "ttg", "failed")
	if detail["usable"] != false || detail["last_error"] == nil || detail["last_checked_at"] == nil {
		t.Fatalf("failed detail=%v", detail)
	}
	// Enable/disable is orthogonal to status.
	rec = doRequest(t, app, http.MethodPatch, "/api/v1/sites/ttg/status", `{"enabled":false}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("status toggle=%d body=%s", rec.Code, rec.Body.String())
	}
	detail = dataMap(t, rec)
	if detail["enabled"] != false || detail["status"] != "failed" {
		t.Fatalf("toggle detail=%v", detail)
	}
}

func TestSiteBoostPauseResumeRoundtrip(t *testing.T) {
	old := siteVerifyBaseURL
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	siteVerifyBaseURL = func(cfg sites.SiteConfig) string { return srv.URL }
	t.Cleanup(func() { siteVerifyBaseURL = old })

	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/sites", `{"site_id":"mteam","auth_type":"apikey","api_key":"k"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create=%d body=%s", rec.Code, rec.Body.String())
	}
	waitSiteStatus(t, app, "mteam", "active")

	rec = doRequest(t, app, http.MethodPatch, "/api/v1/sites/mteam/ratio-boost/pause", `{"paused":true}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("pause without boost=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPatch, "/api/v1/sites/mteam/ratio-boost", `{"enabled":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable boost=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["boost_paused"] != false {
		t.Fatalf("expected unpaused after enable: %s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPatch, "/api/v1/sites/mteam/ratio-boost/pause", `{"paused":true}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["boost_paused"] != true {
		t.Fatalf("pause=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPatch, "/api/v1/sites/mteam/ratio-boost/pause", `{"paused":false}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["boost_paused"] != false {
		t.Fatalf("resume=%d body=%s", rec.Code, rec.Body.String())
	}
	doRequest(t, app, http.MethodPatch, "/api/v1/sites/mteam/ratio-boost/pause", `{"paused":true}`, nil, admin...)
	rec = doRequest(t, app, http.MethodPatch, "/api/v1/sites/mteam/ratio-boost", `{"enabled":false}`, nil, admin...)
	data := dataMap(t, rec)
	if data["boost_enabled"] != false || data["boost_paused"] != false {
		t.Fatalf("disable boost=%s", rec.Body.String())
	}
}

func TestSiteUpdateDropsCookieSnapshot(t *testing.T) {
	old := siteVerifyBaseURL
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	siteVerifyBaseURL = func(cfg sites.SiteConfig) string { return srv.URL }
	t.Cleanup(func() { siteVerifyBaseURL = old })

	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/sites", `{"site_id":"ttg","auth_type":"cookie","cookie":"uid=1; pass=old"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create=%d body=%s", rec.Code, rec.Body.String())
	}
	waitSiteStatus(t, app, "ttg", "active")
	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO site_cookie (created_at, updated_at, site_id, cookies) VALUES (?, ?, 'ttg', '{"uid":"1"}')`, now, now); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/sites/ttg", `{"auth_type":"cookie","cookie":"uid=2; pass=new","enabled":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update=%d body=%s", rec.Code, rec.Body.String())
	}
	var count int
	_ = app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM site_cookie WHERE site_id='ttg'`).Scan(&count)
	if count != 0 {
		t.Fatalf("stale cookie snapshot count=%d", count)
	}
	waitSiteStatus(t, app, "ttg", "active")
}
