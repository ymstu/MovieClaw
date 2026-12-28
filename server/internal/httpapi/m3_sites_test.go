package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/sites"
)

func TestSiteCatalogBT(t *testing.T) {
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
	if len(list) != 3 {
		t.Fatalf("catalog len=%d want 3", len(list))
	}
	byID := map[string]map[string]any{}
	for _, item := range list {
		byID[item["site_id"].(string)] = item
	}
	item, ok := byID["btbtla"]
	if !ok {
		t.Fatalf("missing btbtla in catalog")
	}
	if types, ok := item["supported_auth_types"].([]any); !ok || len(types) != 0 {
		t.Fatalf("btbtla supported_auth_types=%v", item["supported_auth_types"])
	}
	uhdc, ok := byID["uhdc"]
	if !ok {
		t.Fatalf("missing uhdc in catalog")
	}
	if uhdc["display_name"] != "UHDC" || uhdc["base_url"] != "https://www.uhdc.top" {
		t.Fatalf("uhdc catalog item=%v", uhdc)
	}
	if types, ok := uhdc["supported_auth_types"].([]any); !ok || len(types) != 0 {
		t.Fatalf("uhdc supported_auth_types=%v", uhdc["supported_auth_types"])
	}
	uhdcQuark, ok := byID["uhdc_quark"]
	if !ok {
		t.Fatalf("missing uhdc_quark in catalog")
	}
	if uhdcQuark["display_name"] != "UHDC夸克" || uhdcQuark["base_url"] != "https://www.uhdc.top" {
		t.Fatalf("uhdc_quark catalog item=%v", uhdcQuark)
	}
	for _, removed := range []string{"clm17", "cilisousuo"} {
		if _, ok := byID[removed]; ok {
			t.Fatalf("removed site %s still in catalog", removed)
		}
	}
}

func TestSitesListDefaultsAndStatusToggle(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/sites", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list []map[string]any
	if err := json.Unmarshal(mustJSON(t, rec.Body.Bytes()), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("list len=%d want 3", len(list))
	}
	for _, item := range list {
		if item["enabled"] != true || item["status"] != "active" || item["usable"] != true || item["auth_type"] != "none" {
			t.Fatalf("default site view=%v", item)
		}
	}

	rec = doRequest(t, app, http.MethodPatch, "/api/v1/sites/btbtla/status", `{"enabled":false}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable status=%d body=%s", rec.Code, rec.Body.String())
	}
	if data := dataMap(t, rec); data["enabled"] != false || data["usable"] != false {
		t.Fatalf("disabled view=%v", data)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/sites/btbtla", "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["enabled"] != false {
		t.Fatalf("show disabled status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Invalid payload and unknown site.
	rec = doRequest(t, app, http.MethodPatch, "/api/v1/sites/btbtla/status", `{}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/sites/nope", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown site status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Re-enable so the default state is restored.
	rec = doRequest(t, app, http.MethodPatch, "/api/v1/sites/btbtla/status", `{"enabled":true}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["usable"] != true {
		t.Fatalf("re-enable status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSiteVerifySuccessFailure(t *testing.T) {
	old := siteVerifyBaseURL
	t.Cleanup(func() { siteVerifyBaseURL = old })

	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	siteVerifyBaseURL = func(cfg sites.SiteConfig) string { return srv.URL }

	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	rec := doRequest(t, app, http.MethodPost, "/api/v1/sites/btbtla/verify", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("verify status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["status"] != "active" || data["last_verified_at"] == nil || data["last_error"] != nil {
		t.Fatalf("verify active view=%v", data)
	}

	status = http.StatusServiceUnavailable
	rec = doRequest(t, app, http.MethodPost, "/api/v1/sites/btbtla/verify", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("verify fail status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["status"] != "failed" || data["usable"] != false || data["last_error"] != "errors.siteDiagnostic.unavailable" {
		t.Fatalf("verify failed view=%v", data)
	}

	rec = doRequest(t, app, http.MethodPost, "/api/v1/sites/nope/verify", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("verify unknown status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRemovedPTRoutesReturnNotFound(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	routes := []struct{ method, path string }{
		{http.MethodPost, "/api/v1/sites"},
		{http.MethodPut, "/api/v1/sites/btbtla"},
		{http.MethodDelete, "/api/v1/sites/btbtla"},
		{http.MethodPatch, "/api/v1/sites/btbtla/protection"},
		{http.MethodPatch, "/api/v1/sites/btbtla/ratio-boost"},
		{http.MethodGet, "/api/v1/sites/sync-stats"},
		{http.MethodGet, "/api/v1/sites/boost-pool"},
		{http.MethodPost, "/api/v1/sites/boost-pool/cleanup"},
		{http.MethodGet, "/api/v1/sites/boost-stats"},
		{http.MethodGet, "/api/v1/extension/ping"},
		{http.MethodGet, "/api/v1/extension/sites"},
		{http.MethodPost, "/api/v1/extension/cookies"},
		{http.MethodGet, "/api/v1/extension/token"},
	}
	for _, rt := range routes {
		rec := doRequest(t, app, rt.method, rt.path, "", nil, admin...)
		if rec.Code != http.StatusNotFound || rec.Body.String() != `{"detail":"Not Found"}` {
			t.Fatalf("%s %s status=%d body=%s", rt.method, rt.path, rec.Code, rec.Body.String())
		}
	}
}

func TestExtractSiteMagnet(t *testing.T) {
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01&dn=Movie"
	doc := `<a href="` + strings.ReplaceAll(magnet, "&", "&amp;") + `">magnet</a>`
	got, err := extractSiteMagnet(doc)
	if err != nil || got != magnet {
		t.Fatalf("magnet=%q err=%v", got, err)
	}
	if _, err := extractSiteMagnet("<html>no magnet</html>"); err == nil {
		t.Fatal("expected magnet not found")
	}
}

func TestDownloaderSubmitMagnetForBTSite(t *testing.T) {
	srv, sources, _ := newFakeCD2(t)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	body := fmt.Sprintf(`{"name":"CD2","client_type":"clouddrive2","url":"%s","password":"tok","save_path":"/115/offline"}`, srv.URL)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/downloaders", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create downloader=%d body=%s", rec.Code, rec.Body.String())
	}
	id := int64(dataMap(t, rec)["id"].(float64))
	waitDownloaderStatus(t, app, id, "active")

	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01&dn=Movie.2024.1080p"
	rec = doRequest(t, app, http.MethodPost, "/api/v1/downloaders/submit",
		fmt.Sprintf(`{"site_id":"btbtla","download_url":"%s"}`, magnet), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("submit=%d body=%s", rec.Code, rec.Body.String())
	}
	sub := dataMap(t, rec)
	if sub["info_hash"] != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("submit data=%v", sub)
	}
	if len(*sources) != 1 || (*sources)[0] != magnet {
		t.Fatalf("CD2 got sources=%v", *sources)
	}

	// Disabled site rejects submit.
	rec = doRequest(t, app, http.MethodPatch, "/api/v1/sites/btbtla/status", `{"enabled":false}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/downloaders/submit",
		fmt.Sprintf(`{"site_id":"btbtla","download_url":"%s"}`, magnet), nil, admin...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("disabled submit status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.sites.accessDisabled" {
		t.Fatalf("disabled submit key=%s", key)
	}
}
