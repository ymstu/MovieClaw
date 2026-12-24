package httpapi

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func doRequestWithHost(t *testing.T, app *App, method, target, body, host string, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if host != "" {
		req.Host = host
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

func addressURLs(t *testing.T, data map[string]any) map[string][2]string {
	t.Helper()
	out := map[string][2]string{}
	arr, ok := data["addresses"].([]any)
	if !ok {
		t.Fatalf("addresses=%#v", data["addresses"])
	}
	for _, item := range arr {
		obj, _ := item.(map[string]any)
		url, _ := obj["url"].(string)
		kind, _ := obj["kind"].(string)
		source, _ := obj["source"].(string)
		out[url] = [2]string{kind, source}
	}
	return out
}

func TestServerAddressHostKindAndNormalize(t *testing.T) {
	for _, tc := range []struct{ host, kind string }{
		{"192.168.1.10", "lan"},
		{"10.10.10.2", "lan"},
		{"172.20.0.3", "lan"},
		{"127.0.0.1", "lan"},
		{"fd00::1", "lan"},
		{"nas.local", "lan"},
		{"nas", "lan"},
		{"router.home.arpa", "lan"},
		{"movie.example.com", "wan"},
		{"8.8.8.8", "wan"},
		{"100.80.1.2", "wan"},
		{"2408:8207::1", "wan"},
	} {
		if got := serverHostKind(tc.host); got != tc.kind {
			t.Errorf("serverHostKind(%q)=%q want %q", tc.host, got, tc.kind)
		}
	}

	got, aerr := normalizeServerAddressURL("HTTPS://Movie.Example.com:443/login?x=1")
	if aerr != nil || got != "https://movie.example.com" {
		t.Fatalf("normalize full=%q err=%v", got, aerr)
	}
	got, aerr = normalizeServerAddressURL("http://192.168.1.10:3300/")
	if aerr != nil || got != "http://192.168.1.10:3300" {
		t.Fatalf("normalize lan=%q err=%v", got, aerr)
	}
	for _, bad := range []string{"192.168.1.10:3000", "ftp://nas", "http://user:pw@nas", "http://nas:99999"} {
		if _, aerr := normalizeServerAddressURL(bad); aerr == nil {
			t.Errorf("normalize(%q) expected error", bad)
		}
	}
}

func loginAtHost(t *testing.T, app *App, username, password, host string) []*http.Cookie {
	t.Helper()
	body := `{"username":"` + username + `","password":"` + password + `"}`
	rec := doRequestWithHost(t, app, http.MethodPost, "/api/v1/auth/login", body, host, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login %s status=%d body=%s", username, rec.Code, rec.Body.String())
	}
	return rec.Result().Cookies()
}

func TestServerAddressesLearnConfigureAddRemoveAndAuth(t *testing.T) {
	t.Setenv("MOVIECLAW_CODE_SOURCE", "")
	app := newAcceptanceTestApp(t)
	admin := loginAtHost(t, app, "admin", "s3cret-pass", "localhost")
	member := loginAtHost(t, app, "family", "family-pass-1", "localhost")
	adminDo := func(method, target, body string) *httptest.ResponseRecorder {
		return doRequestWithHost(t, app, method, target, body, "localhost", nil, admin...)
	}
	memberDo := func(method, target, body string) *httptest.ResponseRecorder {
		return doRequestWithHost(t, app, method, target, body, "localhost", nil, member...)
	}

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/server/addresses", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous list status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := adminDo(http.MethodGet, "/api/v1/server/addresses", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["instance_id"] == "" || data["host_key"] == "" {
		t.Fatalf("identity=%v", data)
	}
	pub, err := base64.RawURLEncoding.DecodeString(data["host_key"].(string))
	if err != nil || len(pub) != 32 {
		t.Fatalf("host_key not 32-byte raw base64url: %q err=%v", data["host_key"], err)
	}

	// Anonymous and failed requests do not teach the address book.
	doRequestWithHost(t, app, http.MethodGet, "/api/v1/health", "", "evil.example.net", nil)
	doRequestWithHost(t, app, http.MethodGet, "/api/v1/health", "", "192.168.1.77:3000", nil)
	if rec := doRequestWithHost(t, app, http.MethodGet, "/api/v1/libraries/999999", "", "failed.example.org", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("failed request status=%d", rec.Code)
	}
	// Admin requests learn LAN IPv4 and forwarded WAN origins only.
	if rec := doRequestWithHost(t, app, http.MethodGet, "/api/v1/auth/me", "", "192.168.1.10:3300", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("me lan status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequestWithHost(t, app, http.MethodGet, "/api/v1/auth/me", "", "192.168.1.10:3300", map[string]string{
		"X-Forwarded-Host":  "movie.example.com:8888",
		"X-Forwarded-Proto": "https",
	}, admin...); rec.Code != http.StatusOK {
		t.Fatalf("me wan status=%d body=%s", rec.Code, rec.Body.String())
	}
	doRequestWithHost(t, app, http.MethodGet, "/api/v1/auth/me", "", "movieclaw:3000", nil, admin...)
	doRequestWithHost(t, app, http.MethodGet, "/api/v1/auth/me", "", "127.0.0.1:8000", nil, admin...)

	rec = adminDo(http.MethodGet, "/api/v1/server/addresses", "")
	data = dataMap(t, rec)
	urls := addressURLs(t, data)
	if len(urls) != 2 || urls["http://192.168.1.10:3300"] != [2]string{"lan", "learned"} ||
		urls["https://movie.example.com:8888"] != [2]string{"wan", "learned"} {
		t.Fatalf("learned urls=%v", urls)
	}
	arr := data["addresses"].([]any)
	first := arr[0].(map[string]any)
	if first["url"] != "http://192.168.1.10:3300" || !strings.HasSuffix(first["last_seen"].(string), "+00:00") {
		t.Fatalf("first address=%v", first)
	}
	subnets := sortedStringsFromAny(t, data["lan_subnets"])
	if len(subnets) != 1 || subnets[0] != "192.168.1.0/24" {
		t.Fatalf("lan_subnets=%v", subnets)
	}

	// Members can read but neither learn nor modify addresses.
	if rec := doRequestWithHost(t, app, http.MethodGet, "/api/v1/auth/me", "", "192.168.1.66:3000", map[string]string{
		"X-Forwarded-Host": "relay.attacker.example",
	}, member...); rec.Code != http.StatusOK {
		t.Fatalf("member me status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = memberDo(http.MethodGet, "/api/v1/server/addresses", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("member list status=%d body=%s", rec.Code, rec.Body.String())
	}
	learned := addressURLs(t, dataMap(t, rec))
	for u := range learned {
		if strings.Contains(u, "attacker") || strings.Contains(u, "192.168.1.66") {
			t.Fatalf("member request taught address: %v", learned)
		}
	}
	if rec := memberDo(http.MethodPost, "/api/v1/server/addresses", `{"url":"http://192.168.1.9"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("member add status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := memberDo(http.MethodPost, "/api/v1/server/addresses/remove", `{"url":"http://192.168.1.9"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("member remove status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Configured external URL is listed.
	if rec := adminDo(http.MethodPut, "/api/v1/app/config", `{"external_url":"https://media.example.org"}`); rec.Code != http.StatusOK {
		t.Fatalf("save external status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = adminDo(http.MethodGet, "/api/v1/server/addresses", "")
	urls = addressURLs(t, dataMap(t, rec))
	if urls["https://media.example.org"] != [2]string{"wan", "configured"} {
		t.Fatalf("configured address missing: %v", urls)
	}

	// Manual add overrides/auto-detects kind; removal and missing error.
	rec = adminDo(http.MethodPost, "/api/v1/server/addresses", `{"url":"https://nas.home.example.com/","kind":"lan"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("add lan status=%d body=%s", rec.Code, rec.Body.String())
	}
	if addressURLs(t, dataMap(t, rec))["https://nas.home.example.com"] != [2]string{"lan", "manual"} {
		t.Fatalf("manual lan=%v", dataMap(t, rec))
	}
	rec = adminDo(http.MethodPost, "/api/v1/server/addresses", `{"url":"http://192.168.50.2:3000"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("add auto status=%d body=%s", rec.Code, rec.Body.String())
	}
	added := dataMap(t, rec)
	if addressURLs(t, added)["http://192.168.50.2:3000"] != [2]string{"lan", "manual"} {
		t.Fatalf("auto kind=%v", added)
	}
	subnets = sortedStringsFromAny(t, added["lan_subnets"])
	found := false
	for _, s := range subnets {
		if s == "192.168.50.0/24" {
			found = true
		}
	}
	if !found {
		t.Fatalf("lan_subnets missing 192.168.50.0/24: %v", subnets)
	}

	rec = adminDo(http.MethodPost, "/api/v1/server/addresses", `{"url":"nas.home.example.com"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad add status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, msg, key := errorFields(t, rec); key != "errors.addresses.scheme" || !strings.Contains(msg, "http://") {
		t.Fatalf("bad add msg/key=%q/%q", msg, key)
	}
	rec = adminDo(http.MethodPost, "/api/v1/server/addresses", `{"url":"http://user:pw@nas"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("credentials add status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.addresses.credentials" {
		t.Fatalf("credentials key=%q", key)
	}
	rec = adminDo(http.MethodPost, "/api/v1/server/addresses", `{"url":"http://nas:99999"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("port add status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.addresses.port" {
		t.Fatalf("port key=%q", key)
	}

	rec = adminDo(http.MethodPost, "/api/v1/server/addresses/remove", `{"url":"https://nas.home.example.com"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("remove status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, exists := addressURLs(t, dataMap(t, rec))["https://nas.home.example.com"]; exists {
		t.Fatalf("removed address still present: %v", dataMap(t, rec))
	}
	rec = adminDo(http.MethodPost, "/api/v1/server/addresses/remove", `{"url":"https://nope.example.com"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing remove status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.serverAddresses.missing" {
		t.Fatalf("missing remove key=%q", key)
	}
}
