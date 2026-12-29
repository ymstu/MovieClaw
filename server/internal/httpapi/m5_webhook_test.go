package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amby/amby/server/contracts"
)

type webhookReceivedRequest struct {
	Method string
	Header http.Header
	Body   []byte
}

type fakeWebhookReceiver struct {
	mu       sync.Mutex
	status   int
	body     string
	requests []webhookReceivedRequest
}

func newFakeWebhookReceiver() *fakeWebhookReceiver {
	return &fakeWebhookReceiver{status: http.StatusOK}
}

func (f *fakeWebhookReceiver) setStatus(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

func (f *fakeWebhookReceiver) setBody(body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body = body
}

func (f *fakeWebhookReceiver) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeWebhookReceiver) last() webhookReceivedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

func (f *fakeWebhookReceiver) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, webhookReceivedRequest{
		Method: r.Method,
		Header: r.Header.Clone(),
		Body:   body,
	})
	status, respBody := f.status, f.body
	f.mu.Unlock()
	w.WriteHeader(status)
	_, _ = io.WriteString(w, respBody)
}

func newFakeWebhookServer(t *testing.T) (*fakeWebhookReceiver, *httptest.Server) {
	t.Helper()
	receiver := newFakeWebhookReceiver()
	srv := httptest.NewServer(http.HandlerFunc(receiver.handler))
	t.Cleanup(srv.Close)
	return receiver, srv
}

func webhookJSONBody(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func saveWebhookPayload(t *testing.T, app *App, admin []*http.Cookie, payload map[string]any) map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodPut, "/api/v1/webhook", webhookJSONBody(t, payload), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save webhook status=%d body=%s", rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func firstWebhookEndpoint(t *testing.T, view map[string]any) map[string]any {
	t.Helper()
	endpoints, ok := view["endpoints"].([]any)
	if !ok || len(endpoints) == 0 {
		t.Fatalf("endpoints missing: %v", view)
	}
	return endpoints[0].(map[string]any)
}

func TestWebhookConfigSecretLifecycleCatalogAndValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/webhook", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member show status=%d body=%s", rec.Code, rec.Body.String())
	} else if _, _, key := errorFields(t, rec); key != "errors.auth.adminRequired" {
		t.Fatalf("member error key=%s", key)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/webhook", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon show status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/webhook", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("show status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := dataMap(t, rec)
	if view["enabled"] != false {
		t.Fatalf("default enabled=%v", view["enabled"])
	}
	if endpoints, ok := view["endpoints"].([]any); !ok || len(endpoints) != 0 {
		t.Fatalf("default endpoints=%v", view["endpoints"])
	}
	catalog := view["catalog"].([]any)
	if len(catalog) != 37 {
		t.Fatalf("catalog length=%d", len(catalog))
	}
	first := catalog[0].(map[string]any)
	if first["event"] != "account.device.signed_in" || first["label"] != "设备登录" || first["group"] != "账号" || first["jellyfin_supported"] != false || first["default_on"] != true {
		t.Fatalf("first catalog entry=%v", first)
	}
	byEvent := map[string]map[string]any{}
	for _, raw := range catalog {
		entry := raw.(map[string]any)
		byEvent[entry["event"].(string)] = entry
	}
	if byEvent["playback.started"]["label"] != "开始播放" || byEvent["playback.started"]["jellyfin_supported"] != true {
		t.Fatalf("playback.started=%v", byEvent["playback.started"])
	}
	if byEvent["playback.progress"]["default_on"] != false || byEvent["library.item.viewed"]["default_on"] != false {
		t.Fatalf("high frequency defaults=%v %v", byEvent["playback.progress"], byEvent["library.item.viewed"])
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/webhook", "", map[string]string{"Accept-Language": "en"}, admin...)
	enCatalog := dataMap(t, rec)["catalog"].([]any)
	enFirst := enCatalog[0].(map[string]any)
	if enFirst["label"] != "Device signed in" || enFirst["group"] != "Account" {
		t.Fatalf("en catalog first=%v", enFirst)
	}
	enFav := map[string]any{}
	for _, raw := range enCatalog {
		entry := raw.(map[string]any)
		if entry["event"] == "library.item.favorited" {
			enFav = entry
		}
	}
	if enFav["label"] != "Added to favorites" || enFav["group"] != "Favorites" {
		t.Fatalf("en favorite catalog=%v", enFav)
	}

	createdView := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"name":    "Yamtrack",
			"url":     "http://yamtrack.lan/hook",
			"format":  "amby",
			"enabled": true,
			"events":  []string{"playback.started", "playback.completed", "item.favorited", "playback.started"},
		}},
	})
	created := firstWebhookEndpoint(t, createdView)
	secret, _ := created["secret"].(string)
	if !strings.HasPrefix(secret, "mcwh_") || len(secret) != len("mcwh_")+64 {
		t.Fatalf("created secret=%q", secret)
	}
	if created["secret_masked"] != secret[:len("mcwh_")+4]+"****" {
		t.Fatalf("masked=%v secret=%v", created["secret_masked"], secret)
	}
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatalf("created id missing: %v", created)
	}
	events := created["events"].([]any)
	if len(events) != 3 || events[0] != "playback.started" || events[1] != "playback.completed" || events[2] != "library.item.favorited" {
		t.Fatalf("normalized events=%v", events)
	}
	if created["last_delivery"] != nil {
		t.Fatalf("last_delivery=%v", created["last_delivery"])
	}

	var stored string
	if err := app.DB.SQL.QueryRow(`SELECT value_json FROM app_setting WHERE namespace = 'webhook'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, secret) || !strings.Contains(stored, "enc::") {
		t.Fatalf("stored setting not encrypted: %s", stored)
	}

	shown := firstWebhookEndpoint(t, dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/webhook", "", nil, admin...)))
	if shown["secret"] != nil || shown["secret_masked"] != created["secret_masked"] {
		t.Fatalf("shown secret=%v masked=%v", shown["secret"], shown["secret_masked"])
	}

	editedView := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"id":      id,
			"name":    "更名后",
			"url":     "http://yamtrack.lan/hook",
			"format":  "amby",
			"enabled": true,
			"events":  []string{"playback.started"},
		}},
	})
	edited := firstWebhookEndpoint(t, editedView)
	if edited["id"] != id || edited["secret"] != nil || edited["secret_masked"] != created["secret_masked"] || edited["name"] != "更名后" {
		t.Fatalf("edited=%v", edited)
	}

	jellyfinView := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"name":     "Jellyfin",
			"url":      "http://jellyfin.lan/hook",
			"format":   "jellyfin",
			"events":   []string{"playback.started"},
			"template": "{{NotificationType}}",
		}},
	})
	jellyfin := firstWebhookEndpoint(t, jellyfinView)
	if jellyfin["secret"] != nil || jellyfin["secret_masked"] != "" {
		t.Fatalf("jellyfin secret=%v masked=%v", jellyfin["secret"], jellyfin["secret_masked"])
	}
	jfID, _ := jellyfin["id"].(string)
	switchedView := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"id":     jfID,
			"name":   "Jellyfin",
			"url":    "http://jellyfin.lan/hook",
			"format": "amby",
			"events": []string{"playback.started"},
		}},
	})
	switched := firstWebhookEndpoint(t, switchedView)
	if switched["id"] != jfID {
		t.Fatalf("switched id=%v", switched["id"])
	}
	if switchedSecret, _ := switched["secret"].(string); !strings.HasPrefix(switchedSecret, "mcwh_") || !strings.HasSuffix(switched["secret_masked"].(string), "****") {
		t.Fatalf("switched secret=%v masked=%v", switched["secret"], switched["secret_masked"])
	}

	// Unknown events and Jellyfin-unmappable events are business 400s.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/webhook", `{"enabled":true,"endpoints":[{"name":"x","url":"http://a","events":["no.such"]}]}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown event status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, msg, key := errorFields(t, rec); key != "errors.webhook.eventsUnknown" || !strings.Contains(msg, "no.such") || !strings.Contains(msg, "未知的订阅事件") {
		t.Fatalf("unknown event key=%s msg=%s", key, msg)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/webhook", `{"enabled":true,"endpoints":[{"name":"x","url":"http://a","events":["no.such"]}]}`, map[string]string{"Accept-Language": "en"}, admin...)
	if _, msg, _ := errorFields(t, rec); !strings.Contains(msg, "Unknown subscription events") {
		t.Fatalf("unknown event en msg=%s", msg)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/webhook", `{"enabled":true,"endpoints":[{"name":"y","url":"http://a","format":"jellyfin","events":["playback.started","subscription.fulfilled"]}]}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unmappable status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, msg, key := errorFields(t, rec); key != "errors.webhook.jellyfinEventsUnsupported" || !strings.Contains(msg, "subscription.fulfilled") || !strings.Contains(msg, "没有 Jellyfin 对应物") {
		t.Fatalf("unmappable key=%s msg=%s", key, msg)
	}

	for _, body := range []string{
		`{"enabled":"yes"}`,
		`{"endpoints":{}}`,
		`{"endpoints":[{"format":"xml"}]}`,
		`{"endpoints":[{"headers":{"X-Test":1}}]}`,
		`{"endpoints":["not-an-object"]}`,
	} {
		rec = doRequest(t, app, http.MethodPut, "/api/v1/webhook", body, nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("validation body=%s status=%d resp=%s", body, rec.Code, rec.Body.String())
		}
	}
}

func TestWebhookRotateSecretAndMissingEndpoint(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	view := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"name": "Yamtrack", "url": "http://yamtrack.lan/hook", "format": "amby", "events": []string{"playback.started"},
		}},
	})
	created := firstWebhookEndpoint(t, view)
	id := created["id"].(string)
	oldSecret := created["secret"].(string)

	rec := doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+id+"/rotate-secret", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate status=%d body=%s", rec.Code, rec.Body.String())
	}
	rotated := dataMap(t, rec)
	newSecret, _ := rotated["secret"].(string)
	if !strings.HasPrefix(newSecret, "mcwh_") || newSecret == oldSecret {
		t.Fatalf("rotated secret=%q", newSecret)
	}
	if rotated["secret_masked"] == created["secret_masked"] || rotated["secret_masked"] != newSecret[:len("mcwh_")+4]+"****" {
		t.Fatalf("rotated masked=%v", rotated["secret_masked"])
	}
	shown := firstWebhookEndpoint(t, dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/webhook", "", nil, admin...)))
	if shown["secret"] != nil || shown["secret_masked"] != rotated["secret_masked"] {
		t.Fatalf("after rotate shown=%v", shown)
	}
	var stored string
	if err := app.DB.SQL.QueryRow(`SELECT value_json FROM app_setting WHERE namespace = 'webhook'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, newSecret) || strings.Contains(stored, oldSecret) || !strings.Contains(stored, "enc::") {
		t.Fatalf("rotated secret not encrypted at rest: %s", stored)
	}

	jellyfinView := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"name": "Jellyfin", "url": "http://jellyfin.lan/hook", "format": "jellyfin",
			"events": []string{"playback.started"}, "template": "{{NotificationType}}",
		}},
	})
	jfID := firstWebhookEndpoint(t, jellyfinView)["id"].(string)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+jfID+"/rotate-secret", "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("jellyfin rotate status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.webhook.signatureUnavailable" {
		t.Fatalf("jellyfin rotate key=%s", key)
	}

	for _, target := range []string{
		"/api/v1/webhook/endpoints/missing/test",
		"/api/v1/webhook/endpoints/missing/rotate-secret",
		"/api/v1/webhook/endpoints/missing/deliveries",
	} {
		method := http.MethodPost
		if strings.HasSuffix(target, "/deliveries") {
			method = http.MethodGet
		}
		rec = doRequest(t, app, method, target, "", nil, admin...)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s status=%d body=%s", method, target, rec.Code, rec.Body.String())
		}
		if _, msg, key := errorFields(t, rec); key != "errors.webhook.endpointMissing" || !strings.Contains(msg, "missing") {
			t.Fatalf("%s key=%s msg=%s", target, key, msg)
		}
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/missing/test", "", map[string]string{"Accept-Language": "en"}, admin...)
	if _, msg, _ := errorFields(t, rec); !strings.Contains(msg, "Webhook endpoint missing does not exist") {
		t.Fatalf("missing en msg=%s", msg)
	}
}

func TestWebhookTestDeliveryEnvelopeSignatureAndRecords(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	receiver, srv := newFakeWebhookServer(t)

	view := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"name":    "Home Assistant",
			"url":     srv.URL + "/hook",
			"format":  "amby",
			"events":  []string{"playback.started"},
			"headers": map[string]string{"Authorization": "Bearer xyz", "X-Custom": "1"},
		}},
	})
	created := firstWebhookEndpoint(t, view)
	id := created["id"].(string)
	secret := created["secret"].(string)

	rec := doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+id+"/test", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("test status=%d body=%s", rec.Code, rec.Body.String())
	}
	result := dataMap(t, rec)
	if result["ok"] != true || result["event"] != "webhook.test" || result["status_code"].(float64) != 200 || result["attempts"].(float64) != 1 || result["error"] != "" {
		t.Fatalf("test result=%v", result)
	}
	if result["duration_ms"].(float64) < 0 || result["at"] == "" || result["event_id"] == "" {
		t.Fatalf("test result fields=%v", result)
	}
	if receiver.count() != 1 {
		t.Fatalf("receiver count=%d", receiver.count())
	}
	got := receiver.last()
	if got.Method != http.MethodPost {
		t.Fatalf("method=%s", got.Method)
	}
	if got.Header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("content-type=%q", got.Header.Get("Content-Type"))
	}
	if got.Header.Get("User-Agent") != "Amby/"+contracts.Version {
		t.Fatalf("user-agent=%q", got.Header.Get("User-Agent"))
	}
	if got.Header.Get("X-Amby-Event") != "webhook.test" || got.Header.Get("X-Amby-Event-Id") != result["event_id"] {
		t.Fatalf("event headers=%v", got.Header)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(got.Body)
	if want := "sha256=" + hex.EncodeToString(mac.Sum(nil)); got.Header.Get("X-Amby-Signature") != want {
		t.Fatalf("signature=%q want=%q", got.Header.Get("X-Amby-Signature"), want)
	}
	if got.Header.Get("Authorization") != "Bearer xyz" || got.Header.Get("X-Custom") != "1" {
		t.Fatalf("custom headers=%v", got.Header)
	}
	var body map[string]any
	if err := json.Unmarshal(got.Body, &body); err != nil {
		t.Fatalf("decode body %q: %v", got.Body, err)
	}
	if body["id"] != result["event_id"] || body["type"] != "webhook.test" || body["version"] != "1.0" || body["occurred_at"] == "" {
		t.Fatalf("envelope=%v", body)
	}
	origin := body["origin"].(map[string]any)
	if origin["kind"] != "admin" || origin["id"] != "0" {
		t.Fatalf("origin=%v", origin)
	}
	server := body["server"].(map[string]any)
	compat, err := app.Store.GetJellyfinCompat(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if server["id"] != compat.ServerID || server["name"] != compat.ServerName || server["version"] != contracts.Version {
		t.Fatalf("server=%v", server)
	}
	data := body["data"].(map[string]any)
	media := data["media"].(map[string]any)
	if media["id"].(float64) != 0 || media["kind"] != "tv" || media["title"] != "示例剧集" || media["original_title"] != "Sample Show" || media["year"].(float64) != 2011 {
		t.Fatalf("media=%v", media)
	}
	unit := data["unit"].(map[string]any)
	if unit["season"].(float64) != 2 || unit["episode"].(float64) != 4 {
		t.Fatalf("unit=%v", unit)
	}
	if data["member_id"].(float64) != 0 || data["position_ms"].(float64) != 3120000 || data["duration_ms"].(float64) != 3300000 || data["played"] != true || data["play_count"].(float64) != 1 || data["completed"] != true {
		t.Fatalf("data=%v", data)
	}
	client := data["client"].(map[string]any)
	if client["name"] != "Amby 设置页" {
		t.Fatalf("client=%v", client)
	}
	if sources, ok := data["watch_source_ids"].([]any); !ok || len(sources) != 0 {
		t.Fatalf("watch_source_ids=%v", data["watch_source_ids"])
	}

	recordsRec := doRequest(t, app, http.MethodGet, "/api/v1/webhook/endpoints/"+id+"/deliveries", "", nil, admin...)
	if recordsRec.Code != http.StatusOK {
		t.Fatalf("deliveries status=%d body=%s", recordsRec.Code, recordsRec.Body.String())
	}
	records := decodeJSON(t, recordsRec)["data"].([]any)
	if len(records) != 1 {
		t.Fatalf("records=%v", records)
	}
	firstRecord := records[0].(map[string]any)
	if firstRecord["ok"] != true || firstRecord["event_id"] != result["event_id"] || firstRecord["error"] != "" {
		t.Fatalf("record=%v", firstRecord)
	}
	shown := firstWebhookEndpoint(t, dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/webhook", "", nil, admin...)))
	lastDelivery := shown["last_delivery"].(map[string]any)
	if lastDelivery["ok"] != true || lastDelivery["event_id"] != result["event_id"] {
		t.Fatalf("last_delivery=%v", lastDelivery)
	}

	// Non-2xx responses record the status and render the localized error at read time.
	receiver.setStatus(http.StatusServiceUnavailable)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+id+"/test", "", map[string]string{"Accept-Language": "en"}, admin...)
	failed := dataMap(t, rec)
	if failed["ok"] != false || failed["status_code"].(float64) != 503 || failed["error"] != "Destination returned HTTP 503" {
		t.Fatalf("failed result=%v", failed)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/webhook/endpoints/"+id+"/deliveries", "", map[string]string{"Accept-Language": "en"}, admin...)
	enRecord := decodeJSON(t, rec)["data"].([]any)[0].(map[string]any)
	if enRecord["error"] != "Destination returned HTTP 503" {
		t.Fatalf("en record=%v", enRecord)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/webhook/endpoints/"+id+"/deliveries", "", nil, admin...)
	zhRecord := decodeJSON(t, rec)["data"].([]any)[0].(map[string]any)
	if zhRecord["error"] != "目标返回 HTTP 503" {
		t.Fatalf("zh record=%v", zhRecord)
	}

	// Network failure has no status code and keeps the raw reason.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()
	netView := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"name": "Down", "url": closedURL + "/hook", "format": "amby", "events": []string{"playback.started"},
		}},
	})
	netID := firstWebhookEndpoint(t, netView)["id"].(string)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+netID+"/test", "", map[string]string{"Accept-Language": "en"}, admin...)
	netResult := dataMap(t, rec)
	if netResult["ok"] != false || netResult["status_code"] != nil || !strings.HasPrefix(netResult["error"].(string), "Request failed: ") {
		t.Fatalf("network result=%v", netResult)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/webhook/endpoints/"+netID+"/deliveries", "", nil, admin...)
	netRecord := decodeJSON(t, rec)["data"].([]any)[0].(map[string]any)
	if !strings.HasPrefix(netRecord["error"].(string), "请求失败：") || len([]rune(netRecord["error"].(string))) > 200 {
		t.Fatalf("network zh record=%v", netRecord)
	}

	// The ring buffer keeps the newest 50 records.
	receiver.setStatus(http.StatusOK)
	ringView := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"name": "Ring", "url": srv.URL + "/ring", "format": "amby", "events": []string{"playback.started"},
		}},
	})
	ringID := firstWebhookEndpoint(t, ringView)["id"].(string)
	ids := make([]string, 0, 52)
	for i := 0; i < 52; i++ {
		rec = doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+ringID+"/test", "", nil, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("ring test %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
		ids = append(ids, dataMap(t, rec)["event_id"].(string))
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/webhook/endpoints/"+ringID+"/deliveries", "", nil, admin...)
	ringRecords := decodeJSON(t, rec)["data"].([]any)
	if len(ringRecords) != 50 {
		t.Fatalf("ring records=%d", len(ringRecords))
	}
	if ringRecords[0].(map[string]any)["event_id"] != ids[51] || ringRecords[49].(map[string]any)["event_id"] != ids[2] {
		t.Fatalf("ring order newest=%v oldest=%v", ringRecords[0], ringRecords[49])
	}
}

func TestWebhookSSRFRedirectTimeoutAndWANScope(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	receiver, srv := newFakeWebhookServer(t)

	create := func(endpoint map[string]any) string {
		endpoint["name"] = "Target"
		endpoint["format"] = "amby"
		endpoint["events"] = []string{"playback.started"}
		view := saveWebhookPayload(t, app, admin, map[string]any{"enabled": true, "endpoints": []any{endpoint}})
		return firstWebhookEndpoint(t, view)["id"].(string)
	}
	postTest := func(id string) map[string]any {
		rec := doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+id+"/test", "", nil, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("test %s status=%d body=%s", id, rec.Code, rec.Body.String())
		}
		return dataMap(t, rec)
	}

	fileID := create(map[string]any{"url": "file:///etc/passwd"})
	fileResult := postTest(fileID)
	if fileResult["ok"] != false || fileResult["status_code"] != nil || !strings.Contains(fileResult["error"].(string), "unsupported URL scheme") {
		t.Fatalf("file url result=%v", fileResult)
	}

	metadataID := create(map[string]any{"url": "http://169.254.169.254/latest/meta-data"})
	metadataResult := postTest(metadataID)
	if metadataResult["ok"] != false || metadataResult["status_code"] != nil || !strings.Contains(metadataResult["error"].(string), "not allowed") {
		t.Fatalf("metadata result=%v", metadataResult)
	}

	redirectTarget, redirectTargetSrv := newFakeWebhookServer(t)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTargetSrv.URL+"/steal", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)
	redirectID := create(map[string]any{"url": redirector.URL + "/hook"})
	redirectResult := postTest(redirectID)
	if redirectResult["ok"] != false || redirectResult["status_code"].(float64) != 302 || !strings.Contains(redirectResult["error"].(string), "302") {
		t.Fatalf("redirect result=%v", redirectResult)
	}
	if redirectTarget.count() != 0 {
		t.Fatalf("redirect target was followed %d times", redirectTarget.count())
	}

	// WAN scope only allows public addresses; loopback is rejected before dialing.
	before := receiver.count()
	wanID := create(map[string]any{"url": srv.URL + "/hook", "egress_scope": "wan"})
	wanResult := postTest(wanID)
	if wanResult["ok"] != false || wanResult["status_code"] != nil || !strings.Contains(wanResult["error"].(string), "not allowed") {
		t.Fatalf("wan result=%v", wanResult)
	}
	if receiver.count() != before {
		t.Fatalf("wan loopback request reached receiver")
	}

	// Outbound timeout is enforced.
	oldTimeout := webhookRequestTimeout
	webhookRequestTimeout = 80 * time.Millisecond
	t.Cleanup(func() { webhookRequestTimeout = oldTimeout })
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(250 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(slow.Close)
	slowID := create(map[string]any{"url": slow.URL + "/hook"})
	slowResult := postTest(slowID)
	if slowResult["ok"] != false || slowResult["status_code"] != nil || !strings.HasPrefix(slowResult["error"].(string), "请求失败：") {
		t.Fatalf("slow result=%v", slowResult)
	}

	// Oversized response bodies are drained only up to the configured cap.
	bigReceiver, bigSrv := newFakeWebhookServer(t)
	bigReceiver.setBody(strings.Repeat("x", 64*1024))
	bigID := create(map[string]any{"url": bigSrv.URL + "/big"})
	bigResult := postTest(bigID)
	if bigResult["ok"] != true || bigResult["status_code"].(float64) != 200 {
		t.Fatalf("big body result=%v", bigResult)
	}
}

func TestWebhookJellyfinFormatAndTemplateErrors(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	receiver, srv := newFakeWebhookServer(t)

	view := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"name":     "Jellyfin",
			"url":      srv.URL + "/jf",
			"format":   "jellyfin",
			"events":   []string{"playback.stopped"},
			"template": `{"type":"{{NotificationType}}","name":"{{Name}}","ep":{{EpisodeNumber}},"season00":"{{SeasonNumber00}}","series":"{{SeriesName}}"}`,
			"headers":  map[string]string{"Authorization": "Bearer jf"},
		}},
	})
	id := firstWebhookEndpoint(t, view)["id"].(string)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+id+"/test", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("jellyfin test status=%d body=%s", rec.Code, rec.Body.String())
	}
	result := dataMap(t, rec)
	if result["ok"] != true || result["status_code"].(float64) != 200 {
		t.Fatalf("jellyfin result=%v", result)
	}
	if receiver.count() != 1 {
		t.Fatalf("jellyfin receiver count=%d", receiver.count())
	}
	got := receiver.last()
	if got.Header.Get("X-Amby-Signature") != "" {
		t.Fatalf("jellyfin request must not be signed: %v", got.Header)
	}
	if got.Header.Get("Authorization") != "Bearer jf" || got.Header.Get("User-Agent") != "Amby/"+contracts.Version {
		t.Fatalf("jellyfin headers=%v", got.Header)
	}
	var rendered map[string]any
	if err := json.Unmarshal(got.Body, &rendered); err != nil {
		t.Fatalf("jellyfin body %q: %v", got.Body, err)
	}
	if rendered["type"] != "PlaybackStop" || rendered["name"] != "示例剧集" || rendered["ep"] != float64(4) || rendered["season00"] != "02" || rendered["series"] != "示例剧集" {
		t.Fatalf("jellyfin rendered=%v", rendered)
	}

	// Missing template records an error and sends nothing.
	missingView := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"name": "NoTemplate", "url": srv.URL + "/jf", "format": "jellyfin", "events": []string{"playback.stopped"}, "template": "",
		}},
	})
	missingID := firstWebhookEndpoint(t, missingView)["id"].(string)
	before := receiver.count()
	rec = doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+missingID+"/test", "", nil, admin...)
	missing := dataMap(t, rec)
	if missing["ok"] != false || missing["status_code"] != nil || !strings.Contains(missing["error"].(string), "没有配置模板") {
		t.Fatalf("missing template result=%v", missing)
	}
	if receiver.count() != before {
		t.Fatalf("missing template sent a request")
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+missingID+"/test", "", map[string]string{"Accept-Language": "en"}, admin...)
	if msg := dataMap(t, rec)["error"].(string); !strings.Contains(msg, "No template is configured") {
		t.Fatalf("missing template en=%s", msg)
	}

	// Template syntax errors are stored with their reference and re-rendered per locale.
	badView := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"name": "BadTemplate", "url": srv.URL + "/jf", "format": "jellyfin", "events": []string{"playback.stopped"}, "template": "{{unknown Name}}",
		}},
	})
	badID := firstWebhookEndpoint(t, badView)["id"].(string)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+badID+"/test", "", nil, admin...)
	bad := dataMap(t, rec)
	if bad["ok"] != false || bad["status_code"] != nil || !strings.HasPrefix(bad["error"].(string), "模板渲染失败：") || !strings.Contains(bad["error"].(string), "不支持的助手：unknown") {
		t.Fatalf("bad template result=%v", bad)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/webhook/endpoints/"+badID+"/deliveries", "", nil, admin...)
	zh := decodeJSON(t, rec)["data"].([]any)[0].(map[string]any)
	if !strings.HasPrefix(zh["error"].(string), "模板渲染失败：") {
		t.Fatalf("bad template zh=%v", zh)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/webhook/endpoints/"+badID+"/deliveries", "", map[string]string{"Accept-Language": "en"}, admin...)
	en := decodeJSON(t, rec)["data"].([]any)[0].(map[string]any)
	if !strings.HasPrefix(en["error"].(string), "Template rendering failed: ") || !strings.Contains(en["error"].(string), "Unsupported template helper: unknown") || en["event_id"] != zh["event_id"] {
		t.Fatalf("bad template en=%v zh=%v", en, zh)
	}
}

func TestWebhookHandlebarsRenderer(t *testing.T) {
	values := map[string]any{
		"Name":               "权力的游戏",
		"NotificationType":   "PlaybackStop",
		"SeasonNumber00":     "02",
		"PlayedToCompletion": true,
		"Overview":           "",
		"ServerUrl":          "http://mc.lan:3000",
		"Quote":              `He said "hi" <b>`,
	}
	render := func(template string, values map[string]any) string {
		out, err := webhookRenderTemplate(template, values)
		if err != nil {
			t.Fatalf("render %q: %v", template, err)
		}
		return out
	}
	if got := render("{{Name}} S{{SeasonNumber00}}", values); got != "权力的游戏 S02" {
		t.Fatalf("variables=%q", got)
	}
	if got := render("[{{NoSuchVar}}]", values); got != "[]" {
		t.Fatalf("missing variable=%q", got)
	}
	if got := render("{{Quote}}", values); got != `He said "hi" &lt;b&gt;` {
		t.Fatalf("escape=%q", got)
	}
	if got := render("{{{Quote}}}", values); got != `He said "hi" <b>` {
		t.Fatalf("raw=%q", got)
	}
	if got := render("{{PlayedToCompletion}}", values); got != "True" {
		t.Fatalf("bool=%q", got)
	}
	if got := render("{{#if_equals NotificationType 'playbackstop'}}停了{{else}}别的{{/if_equals}}", values); got != "停了" {
		t.Fatalf("if_equals=%q", got)
	}
	if got := render("{{#if_equals NotificationType 'PlaybackStart'}}停了{{else}}别的{{/if_equals}}", values); got != "别的" {
		t.Fatalf("if_equals else=%q", got)
	}
	if got := render("{{#if_exist Overview}}有简介{{else}}无简介{{/if_exist}}", values); got != "无简介" {
		t.Fatalf("if_exist empty=%q", got)
	}
	if got := render("{{#if_exist Name}}有简介{{else}}无简介{{/if_exist}}", values); got != "有简介" {
		t.Fatalf("if_exist=%q", got)
	}
	nested := "{{#if_equals NotificationType 'PlaybackStop'}}{{#if_equals PlayedToCompletion 'True'}}看完{{else}}中断{{/if_equals}}{{/if_equals}}"
	if got := render(nested, values); got != "看完" {
		t.Fatalf("nested=%q", got)
	}
	if got := render("{{url_encode Name}}", values); got != "%E6%9D%83%E5%8A%9B%E7%9A%84%E6%B8%B8%E6%88%8F" {
		t.Fatalf("url_encode=%q", got)
	}
	if got := render("{{json_encode Quote}}", values); got != `"He said \"hi\" <b>"` {
		t.Fatalf("json_encode=%q", got)
	}
	if got := render("{{link_to ServerUrl Name}}", values); got != `<a href="http://mc.lan:3000">权力的游戏</a>` {
		t.Fatalf("link_to=%q", got)
	}
	if got := render("a  {{~Name~}}  b", values); got != "a权力的游戏b" {
		t.Fatalf("whitespace=%q", got)
	}
	if got := render("a{{! 注释 }}b", values); got != "ab" {
		t.Fatalf("comment=%q", got)
	}
	jsonTemplate := `{"event": "{{NotificationType}}", "title": {{json_encode Name}}, "done": "{{PlayedToCompletion}}"}`
	var parsed map[string]any
	if err := json.Unmarshal([]byte(render(jsonTemplate, values)), &parsed); err != nil {
		t.Fatalf("json template: %v", err)
	}
	if parsed["event"] != "PlaybackStop" || parsed["title"] != "权力的游戏" || parsed["done"] != "True" {
		t.Fatalf("json template=%v", parsed)
	}
	if got := render("Hello {{#if_exist Name}}{{~Name}}{{/if_exist}} World", values); got != "Hello 权力的游戏 World" {
		t.Fatalf("tilde scoped=%q", got)
	}
	if got := render("Hello {{#if_exist NoSuchVar}}{{~NoSuchVar}}{{/if_exist}}World", values); got != "Hello World" {
		t.Fatalf("tilde hidden=%q", got)
	}

	cases := []struct {
		template string
		key      string
		fragment string
	}{
		{"{{unknown Name}}", "settings.webhook.template.unsupportedHelper", "不支持的助手"},
		{"{{#unknown Name}}x{{/unknown}}", "settings.webhook.template.unsupportedBlock", "不支持的块助手"},
		{"{{/if_exist}}", "settings.webhook.template.closingMismatch", "不匹配"},
		{"{{else}}", "settings.webhook.template.elseOutside", "不在任何块助手内"},
		{"{{#if_exist Name}}x{{else}}y{{else}}z{{/if_exist}}", "settings.webhook.template.duplicateElse", "重复的"},
		{"{{#if_exist Name}}x", "settings.webhook.template.unclosed", "未闭合"},
	}
	for _, tc := range cases {
		_, err := webhookRenderTemplate(tc.template, values)
		tmplErr, ok := err.(*webhookTemplateError)
		if !ok {
			t.Fatalf("template %q error=%v", tc.template, err)
		}
		if tmplErr.Key != tc.key || !strings.Contains(tmplErr.Message, tc.fragment) {
			t.Fatalf("template %q err key=%s message=%s", tc.template, tmplErr.Key, tmplErr.Message)
		}
	}
}

func TestWebhookJellyfinVariablesAndTargets(t *testing.T) {
	server := webhookServerInfo{ID: "srv01", Name: "Amby", Version: "0.5.0", URL: "http://mc.lan:3000", Username: "admin"}
	occurred := time.Date(2026, 8, 4, 12, 30, 0, 0, time.UTC)
	show := map[string]any{
		"id": 7, "kind": "tv", "title": "绝命毒师", "year": 2008, "tmdb_id": 1396, "imdb_id": "tt0903747",
	}
	stopped := map[string]any{
		"member_id":   0,
		"media":       show,
		"unit":        map[string]any{"season": 2, "episode": 4},
		"position_ms": 3_120_000, "duration_ms": 3_300_000, "played": true, "play_count": 1,
		"client":    map[string]any{"name": "Infuse", "device_name": "Apple TV", "device_id": "d1"},
		"completed": true,
	}
	targets := webhookJFTargets("playback.stopped", stopped)
	if len(targets) != 1 || targets[0].Level != "episode" {
		t.Fatalf("targets=%v", targets)
	}
	values := webhookJFVariables("PlaybackStop", stopped, targets[0], occurred, server, "admin", "Down", true, false)
	if values["NotificationType"] != "PlaybackStop" || values["PlayedToCompletion"] != true {
		t.Fatalf("values basic=%v", values)
	}
	if values["UserId"] != jfAdminGUID() || values["ItemId"] != jfGUID(jfKindEpisode, 7, 2, 4) || values["SeriesId"] != jfGUID(jfKindItem, 7, 0, 0) {
		t.Fatalf("guids=%v", values)
	}
	if values["ItemType"] != "Episode" || values["Name"] != "Down" || values["SeriesName"] != "绝命毒师" || values["SeasonNumber00"] != "02" || values["EpisodeNumber000"] != "004" {
		t.Fatalf("episode values=%v", values)
	}
	if values["PlaybackPositionTicks"] != int64(3_120_000*10_000) || values["RunTime"] != "00:55:00" || values["PlaybackPosition"] != "00:52:00" {
		t.Fatalf("time values=%v", values)
	}
	if values["DeviceName"] != "Apple TV" || values["Provider_tmdb"] != 1396 || values["ServerUrl"] != "http://mc.lan:3000" {
		t.Fatalf("misc values=%v", values)
	}

	favorite := map[string]any{"member_id": 0, "media": show, "level": "season", "season": 2}
	favTargets := webhookJFTargets("library.item.favorited", favorite)
	if len(favTargets) != 1 || favTargets[0].Level != "season" {
		t.Fatalf("favorite targets=%v", favTargets)
	}
	favValues := webhookJFVariables("UserDataSaved", favorite, favTargets[0], occurred, server, "admin", "", false, true)
	if favValues["Favorite"] != true || favValues["ItemType"] != "Season" || favValues["ItemId"] != jfGUID(jfKindSeason, 7, 2, 0) || favValues["Name"] != "绝命毒师" {
		t.Fatalf("favorite values=%v", favValues)
	}
	if _, exists := favValues["SeriesName"]; exists {
		t.Fatalf("season favorite must not include SeriesName")
	}

	movie := map[string]any{"member_id": 0, "media": map[string]any{"id": 9, "kind": "movie", "title": "奥德赛"}, "unit": nil}
	movieTargets := webhookJFTargets("playback.stopped", movie)
	if len(movieTargets) != 1 || movieTargets[0].Level != "movie" {
		t.Fatalf("movie targets=%v", movieTargets)
	}
	movieValues := webhookJFVariables("PlaybackStop", movie, movieTargets[0], occurred, server, "admin", "", false, false)
	if movieValues["ItemType"] != "Movie" || movieValues["ItemId"] != jfGUID(jfKindItem, 9, 0, 0) || movieValues["Name"] != "奥德赛" {
		t.Fatalf("movie values=%v", movieValues)
	}
}

func TestWebhookDeliveryStoreRingBufferUnit(t *testing.T) {
	store := newWebhookDeliveryStore()
	for i := 0; i < 55; i++ {
		store.record("ep", webhookDeliveryRecord{EventID: fmt.Sprintf("ev-%d", i), Event: "x", Attempts: 1})
	}
	records := store.recent("ep")
	if len(records) != webhookMaxRecordsPerEndpoint {
		t.Fatalf("len=%d", len(records))
	}
	if records[0].EventID != "ev-54" || records[len(records)-1].EventID != "ev-5" {
		t.Fatalf("order=%s..%s", records[0].EventID, records[len(records)-1].EventID)
	}
}

func TestWebhookLegacyMovieclawFormatLoadsAsAmby(t *testing.T) {
	app := newTestApp(t)
	raw := `{"enabled":true,"endpoints":[{"id":"legacy","name":"Legacy","url":"http://example.invalid/hook","format":"movieclaw","enabled":true,"events":["playback.started"],"secret":"mcwh_test","egress_scope":"lan"}]}`
	if err := app.Store.SetRaw(context.Background(), webhookNamespace, raw); err != nil {
		t.Fatal(err)
	}
	setting, err := app.loadWebhookSetting(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(setting.Endpoints) != 1 || setting.Endpoints[0].Format != "amby" {
		t.Fatalf("endpoints = %+v", setting.Endpoints)
	}
}
