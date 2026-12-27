package httpapi

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/movieclaw/movieclaw/server/contracts"
)

func TestM1BootstrapSettingsAndCapabilities(t *testing.T) {
	app := newAcceptanceTestApp(t)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/auth/bootstrap", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bootstrap status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["initialized"] != true {
		t.Errorf("bootstrap initialized = %#v", data["initialized"])
	}

	member := memberCookies(t, app)
	meRec := doRequest(t, app, http.MethodGet, "/api/v1/auth/me", "", nil, member...)
	if meRec.Code != http.StatusOK {
		t.Fatalf("me status=%d body=%s", meRec.Code, meRec.Body.String())
	}
	me := dataMap(t, meRec)
	if me["username"] != "family" || me["role"] != "member" {
		t.Errorf("me = %#v", me)
	}
	caps, _ := me["capabilities"].(map[string]any)
	if caps["allow_search"] != false || caps["allow_subscribe"] != true {
		t.Errorf("member caps = %#v", caps)
	}

	cfgRec := doRequest(t, app, http.MethodGet, "/api/v1/app/config", "", nil, adminCookies(t, app)...)
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("config status=%d body=%s", cfgRec.Code, cfgRec.Body.String())
	}
	cfg := dataMap(t, cfgRec)
	if cfg["web_port"] != float64(3000) || cfg["web_port_source"] != "default" {
		t.Errorf("config = %#v", cfg)
	}

	memberCfg := doRequest(t, app, http.MethodGet, "/api/v1/app/config", "", nil, member...)
	if memberCfg.Code != http.StatusForbidden {
		t.Errorf("member config status=%d body=%s", memberCfg.Code, memberCfg.Body.String())
	}

	featRec := doRequest(t, app, http.MethodGet, "/api/v1/app/features", "", nil, member...)
	if featRec.Code != http.StatusOK {
		t.Fatalf("features status=%d body=%s", featRec.Code, featRec.Body.String())
	}
	featBody := decodeJSON(t, featRec)
	features, ok := featBody["data"].([]any)
	if !ok || len(features) == 0 {
		t.Errorf("features data = %#v", featBody["data"])
	}
}

func TestM1RemovedRoutesReturnPlain404ForAllRequests(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	for _, route := range contracts.RemovedRoutes {
		target := route.Path
		if i := strings.IndexByte(target, '{'); i >= 0 {
			if j := strings.IndexByte(target[i:], '}'); j >= 0 {
				target = target[:i] + "1" + target[i+j+1:]
			}
		}
		for _, cookies := range [][]*http.Cookie{nil, admin} {
			rec := doRequest(t, app, route.Method, target, "", nil, cookies...)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s auth=%v status=%d body=%s", route.Method, target, len(cookies) > 0, rec.Code, rec.Body.String())
				continue
			}
			if rec.Body.String() != `{"detail":"Not Found"}` {
				t.Errorf("%s %s body=%s", route.Method, target, rec.Body.String())
			}
			if rec.Header().Get("X-Movieclaw-Spec-Hash") != contracts.SpecHash {
				t.Errorf("%s %s missing spec hash header", route.Method, target)
			}
		}
	}
}

func TestM1AuthEnvelopeI18nSecurityHeaders(t *testing.T) {
	app := newAcceptanceTestApp(t)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries", "", map[string]string{"Accept-Language": "en-US,en;q=0.9"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon libraries status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, key := errorFields(t, rec)
	if code != "UNAUTHORIZED" || key != "errors.auth.signInRequired" || msg != "Please sign in to continue" {
		t.Errorf("envelope code=%q msg=%q key=%q", code, msg, key)
	}
	for k, want := range map[string]string{
		"Content-Type":           "application/json",
		"Content-Language":       "en",
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "no-referrer",
		"X-Movieclaw-Spec-Hash":  contracts.SpecHash,
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}

	zhRec := doRequest(t, app, http.MethodGet, "/api/v1/libraries", "", nil)
	_, zhMsg, _ := errorFields(t, zhRec)
	if zhMsg != "未登录，请先登录" {
		t.Errorf("zh message = %q", zhMsg)
	}

	member := memberCookies(t, app)
	forbidden := doRequest(t, app, http.MethodGet, "/api/v1/members", "", nil, member...)
	if forbidden.Code != http.StatusForbidden {
		t.Errorf("member members status=%d body=%s", forbidden.Code, forbidden.Body.String())
	}
	if body := decodeJSON(t, forbidden); body["code"] != "FORBIDDEN" {
		t.Errorf("forbidden body = %s", forbidden.Body.String())
	}
}

func TestM1LibraryReadOnlySurfaceAndVisibility(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	libsRec := doRequest(t, app, http.MethodGet, "/api/v1/libraries", "", nil, admin...)
	if libsRec.Code != http.StatusOK {
		t.Fatalf("libraries status=%d body=%s", libsRec.Code, libsRec.Body.String())
	}
	libsBody := decodeJSON(t, libsRec)
	libs := libsBody["data"].([]any)
	if len(libs) != 2 {
		t.Fatalf("libraries len=%d", len(libs))
	}
	first := libs[0].(map[string]any)
	if first["name"] != "验收电影库" || first["kind"] != "movie" {
		t.Errorf("first library = %#v", first)
	}

	itemsRec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items?page=1&page_size=10", "", nil, admin...)
	if itemsRec.Code != http.StatusOK {
		t.Fatalf("items status=%d body=%s", itemsRec.Code, itemsRec.Body.String())
	}
	itemsBody := decodeJSON(t, itemsRec)
	items := itemsBody["data"].([]any)
	if len(items) != 1 {
		t.Fatalf("items len = %d", len(items))
	}
	item := items[0].(map[string]any)
	if item["title"] != "某电影" || item["kind"] != "movie" {
		t.Errorf("item = %#v", item)
	}

	badPage := doRequest(t, app, http.MethodGet, "/api/v1/libraries?scope=nope", "", nil, admin...)
	if badPage.Code != http.StatusUnprocessableEntity {
		t.Errorf("scope=nope status=%d body=%s", badPage.Code, badPage.Body.String())
	}

	detail := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items/1", "", nil, admin...)
	if detail.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", detail.Code, detail.Body.String())
	}
	detailData := dataMap(t, detail)
	if detailData["title"] != "某电影" || detailData["release_date"] != "2020-05-01" {
		t.Errorf("detail title/release_date = %#v / %#v", detailData["title"], detailData["release_date"])
	}

	for _, target := range []string{
		"/api/v1/libraries/1/facets",
		"/api/v1/libraries/1/item-index",
		"/api/v1/libraries/1/item-ids",
		"/api/v1/playback/up-next",
		"/api/v1/playback/favorites",
		"/api/v1/playback/resume?media_item_id=1",
	} {
		rec := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}

	search := doRequest(t, app, http.MethodGet, "/api/v1/search/library?q=mdy", "", nil, member...)
	if search.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", search.Code, search.Body.String())
	}
	if body := decodeJSON(t, search); body["data"] == nil {
		t.Errorf("search data nil: %s", search.Body.String())
	}
	spaced := doRequest(t, app, http.MethodGet, "/api/v1/search/library?q="+url.QueryEscape("某 电影"), "", nil, member...)
	if spaced.Code != http.StatusOK {
		t.Fatalf("spaced search status=%d body=%s", spaced.Code, spaced.Body.String())
	}
	spacedData, _ := dataMap(t, spaced)["items"].([]any)
	if len(spacedData) != 1 {
		t.Fatalf("spaced search items = %#v (body=%s)", spacedData, spaced.Body.String())
	}
	match, _ := spacedData[0].(map[string]any)["match"].(map[string]any)
	if match["type"] != "text_exact" {
		t.Errorf("spaced search match = %#v", match)
	}

	if _, err := app.DB.SQL.Exec("UPDATE library SET access_mode = 'restricted' WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	hidden := doRequest(t, app, http.MethodGet, "/api/v1/libraries/2/items/2", "", nil, member...)
	if hidden.Code != http.StatusNotFound {
		t.Errorf("member hidden library item status=%d body=%s", hidden.Code, hidden.Body.String())
	}
	hiddenList := doRequest(t, app, http.MethodGet, "/api/v1/libraries/2/items", "", nil, member...)
	if hiddenList.Code != http.StatusNotFound {
		t.Errorf("member hidden library items status=%d body=%s", hiddenList.Code, hiddenList.Body.String())
	}
}
