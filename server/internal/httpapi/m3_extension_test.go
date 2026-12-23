package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/sites"
)

func TestExtensionTokenAndGuard(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	// Token routes require admin session.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/extension/token", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member token get status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/extension/token", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("token get status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["enabled"] != false || dataMap(t, rec)["token"] != nil {
		t.Fatalf("initial token view=%v", dataMap(t, rec))
	}

	// Extension endpoints reject when no sync token is configured.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/extension/ping", "", nil, admin...)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("ping disabled status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.auth.syncDisabled" {
		t.Fatalf("ping disabled key=%s", key)
	}

	create := doRequest(t, app, http.MethodPost, "/api/v1/extension/token", "", nil, admin...)
	if create.Code != http.StatusOK {
		t.Fatalf("token create status=%d body=%s", create.Code, create.Body.String())
	}
	created := dataMap(t, create)
	token, _ := created["token"].(string)
	if created["enabled"] != true || len(token) < 32 {
		t.Fatalf("created token=%v", created)
	}
	var stored string
	if err := app.DB.SQL.QueryRow(`SELECT value_json FROM app_setting WHERE namespace = 'extension.sync'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, "enc::") || strings.Contains(stored, token) {
		t.Fatalf("sync token not encrypted: %s", stored)
	}

	// Sync token works as a Bearer on extension routes from any authenticated request.
	ping := doRequest(t, app, http.MethodGet, "/api/v1/extension/ping", "", bearerHeader(token))
	if ping.Code != http.StatusOK {
		t.Fatalf("ping status=%d body=%s", ping.Code, ping.Body.String())
	}
	if dataMap(t, ping)["ok"] != true {
		t.Fatalf("ping=%v", dataMap(t, ping))
	}
	wrong := doRequest(t, app, http.MethodGet, "/api/v1/extension/ping", "", bearerHeader("nope"))
	if wrong.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status=%d", wrong.Code)
	}
	if _, _, key := errorFields(t, wrong); key != "errors.auth.syncTokenInvalid" {
		t.Fatalf("wrong token key=%s", key)
	}

	sitesRec := doRequest(t, app, http.MethodGet, "/api/v1/extension/sites", "", bearerHeader(token))
	if sitesRec.Code != http.StatusOK {
		t.Fatalf("sites status=%d body=%s", sitesRec.Code, sitesRec.Body.String())
	}
	body := decodeJSON(t, sitesRec)
	list, ok := body["data"].([]any)
	if !ok || len(list) == 0 {
		t.Fatalf("sites data=%v", body["data"])
	}
	foundTTG := false
	for _, item := range list {
		m := item.(map[string]any)
		if m["site_id"] == "ttg" {
			foundTTG = true
			if m["domain"] != "totheglory.im" || m["configured"] != false || m["usable"] != false {
				t.Fatalf("ttg entry=%v", m)
			}
		}
	}
	if !foundTTG {
		t.Fatal("ttg missing from extension sites")
	}

	// Rotate and revoke.
	rotated := doRequest(t, app, http.MethodPost, "/api/v1/extension/token", "", nil, admin...)
	if rotated.Code != http.StatusOK {
		t.Fatalf("rotate status=%d", rotated.Code)
	}
	newToken := dataMap(t, rotated)["token"].(string)
	if newToken == token {
		t.Fatal("rotate did not change token")
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/extension/ping", "", bearerHeader(token))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("old token still valid: %d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/extension/ping", "", bearerHeader(newToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("new token status=%d", rec.Code)
	}
	revoked := doRequest(t, app, http.MethodDelete, "/api/v1/extension/token", "", nil, admin...)
	if revoked.Code != http.StatusOK || dataMap(t, revoked)["enabled"] != false {
		t.Fatalf("revoke status=%d body=%s", revoked.Code, revoked.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/extension/ping", "", bearerHeader(newToken))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token still valid: %d", rec.Code)
	}
}

func TestExtensionCookieSave(t *testing.T) {
	old := siteVerifyBaseURL
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer fake.Close()
	siteVerifyBaseURL = func(cfg sites.SiteConfig) string { return fake.URL }
	t.Cleanup(func() { siteVerifyBaseURL = old })

	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	create := doRequest(t, app, http.MethodPost, "/api/v1/extension/token", "", nil, admin...)
	token := dataMap(t, create)["token"].(string)

	bad := doRequest(t, app, http.MethodPost, "/api/v1/extension/cookies", `{"domain":"unknown.example","cookie":"a=b"}`, bearerHeader(token))
	if bad.Code != http.StatusNotFound {
		t.Fatalf("unknown domain status=%d body=%s", bad.Code, bad.Body.String())
	}
	if _, _, key := errorFields(t, bad); key != "errors.extension.siteUnsupported" {
		t.Fatalf("unknown domain key=%s", key)
	}
	invalid := doRequest(t, app, http.MethodPost, "/api/v1/extension/cookies", `{"domain":"totheglory.im"}`, bearerHeader(token))
	if invalid.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing cookie status=%d body=%s", invalid.Code, invalid.Body.String())
	}

	save := doRequest(t, app, http.MethodPost, "/api/v1/extension/cookies", `{"domain":"www.totheglory.im","cookie":"c_secure_uid=abc; c_secure_pass=def"}`, bearerHeader(token))
	if save.Code != http.StatusOK {
		t.Fatalf("save cookie status=%d body=%s", save.Code, save.Body.String())
	}
	data := dataMap(t, save)
	if data["site_id"] != "ttg" || data["domain"] != "www.totheglory.im" {
		t.Fatalf("cookie result=%v", data)
	}
	var cookieStored string
	if err := app.DB.SQL.QueryRow(`SELECT cookie FROM site_credential WHERE site_id = 'ttg'`).Scan(&cookieStored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cookieStored, "enc::") || strings.Contains(cookieStored, "c_secure_pass") {
		t.Fatalf("cookie not encrypted: %q", cookieStored)
	}
}
