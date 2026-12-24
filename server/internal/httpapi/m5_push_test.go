package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type m5FakePushRelay struct {
	srv      *httptest.Server
	token    string
	mu       sync.Mutex
	messages []map[string]any
	tokens   []string
	handler  func(messages []map[string]any) (int, any)
}

func newM5FakePushRelay(t *testing.T, token string, handler func(messages []map[string]any) (int, any)) *m5FakePushRelay {
	t.Helper()
	f := &m5FakePushRelay{token: token, handler: handler}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/info", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"protocol":1,"software":"mcpush-relay/1.2","aud":"mcpush","topics":["io.movieclaw.app"],"environments":["production","development"],"types":{"alert":{},"background":{}},"auth":{"mode":"static"},"max_batch":100,"limits":{"day":1000}}`))
	})
	mux.HandleFunc("/v1/push", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+f.token {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"bad token"}`))
			return
		}
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
			return
		}
		f.mu.Lock()
		for _, m := range body.Messages {
			f.messages = append(f.messages, m)
			tok, _ := m["token"].(string)
			f.tokens = append(f.tokens, tok)
		}
		f.mu.Unlock()
		status, payload := f.handler(body.Messages)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(payload)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *m5FakePushRelay) URL() string { return f.srv.URL }

func (f *m5FakePushRelay) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.messages)
}

func (f *m5FakePushRelay) clear() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = nil
	f.tokens = nil
}

func (f *m5FakePushRelay) tokensSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tokens...)
}

func m5OKResults(messages []map[string]any) []map[string]any {
	results := make([]map[string]any, len(messages))
	for i := range messages {
		results[i] = map[string]any{"result": "ok", "message": "delivered"}
	}
	return results
}

func createM5PushRelay(t *testing.T, app *App, admin []*http.Cookie, rawURL, token string) string {
	t.Helper()
	body := fmt.Sprintf(`{"url":%q,"token":%q}`, rawURL, token)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/push/relays", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create relay status=%d body=%s", rec.Code, rec.Body.String())
	}
	channels, _ := dataMap(t, rec)["channels"].([]any)
	for _, raw := range channels {
		ch, _ := raw.(map[string]any)
		if ch["url"] == rawURL {
			id, _ := ch["id"].(string)
			return id
		}
	}
	t.Fatalf("created relay %s not found", rawURL)
	return ""
}

type m5RegisteredDevice struct {
	deviceID     int64
	sessionToken string
	pushToken    string
}

func registerM5AlertDevice(t *testing.T, app *App, memberID int64, name, sessionToken, pushToken string) m5RegisteredDevice {
	t.Helper()
	deviceID, _ := insertPushDevice(t, app, memberID, "ios", name, sessionToken, false)
	keyB64 := pushB64URL(bytes.Repeat([]byte{7}, 32))
	body := fmt.Sprintf(`{"permission":"authorized","stream":false,"token":"%s","topic":"io.movieclaw.app","environment":"production","types":["alert"],"key_id":"ABCDEF12345","key":"%s"}`, pushToken, keyB64)
	rec := doRequest(t, app, http.MethodPut, "/api/v1/push/me/registration", body, bearerHeader(sessionToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("register push status=%d body=%s", rec.Code, rec.Body.String())
	}
	return m5RegisteredDevice{deviceID: deviceID, sessionToken: sessionToken, pushToken: pushToken}
}

func waitM5(t *testing.T, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestChannelPushConfigLegacyRoundTrip(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	anon := doRequest(t, app, http.MethodGet, "/api/v1/channels/im/push-config", "", nil)
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status=%d body=%s", anon.Code, anon.Body.String())
	}
	memberGet := doRequest(t, app, http.MethodGet, "/api/v1/channels/im/push-config", "", nil, member...)
	if memberGet.Code != http.StatusForbidden {
		t.Fatalf("member get status=%d body=%s", memberGet.Code, memberGet.Body.String())
	}
	if _, _, key := errorFields(t, memberGet); key != "errors.auth.adminRequired" {
		t.Fatalf("member get key=%s", key)
	}
	memberPut := doRequest(t, app, http.MethodPut, "/api/v1/channels/im/push-config", `{"push_dispatch":true,"push_imported":true}`, nil, member...)
	if memberPut.Code != http.StatusForbidden {
		t.Fatalf("member put status=%d body=%s", memberPut.Code, memberPut.Body.String())
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/channels/im/push-config", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin get status=%d body=%s", rec.Code, rec.Body.String())
	}
	initial := dataMap(t, rec)
	if initial["push_dispatch"] != false || initial["push_imported"] != true {
		t.Fatalf("initial legacy config=%v", initial)
	}

	put := doRequest(t, app, http.MethodPut, "/api/v1/channels/im/push-config", `{"push_dispatch":true,"push_imported":false}`, nil, admin...)
	if put.Code != http.StatusOK {
		t.Fatalf("admin put status=%d body=%s", put.Code, put.Body.String())
	}
	updated := dataMap(t, put)
	if updated["push_dispatch"] != true || updated["push_imported"] != false {
		t.Fatalf("updated legacy config=%v", updated)
	}
	putBody := decodeJSON(t, put)
	if putBody["message"] != "推送设置已保存" {
		t.Fatalf("put message=%v", putBody["message"])
	}

	var raw string
	if err := app.DB.SQL.QueryRow(`SELECT events FROM push_preference WHERE member_id = 0`).Scan(&raw); err != nil {
		t.Fatalf("read push_preference: %v", err)
	}
	var stored map[string]bool
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		t.Fatalf("decode events %q: %v", raw, err)
	}
	if !stored["subscription.download_started"] || stored["subscription.fulfilled"] {
		t.Fatalf("stored events=%v", stored)
	}

	me := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/push/me", "", nil, admin...))
	byKey := map[string]bool{}
	for _, rawEvent := range me["events"].([]any) {
		e := rawEvent.(map[string]any)
		byKey[e["key"].(string)] = e["enabled"].(bool)
	}
	if !byKey["subscription.download_started"] || byKey["subscription.fulfilled"] {
		t.Fatalf("push/me events=%v", byKey)
	}

	// Old app writes legacy preference keys; legacy push-config reflects them.
	prefs := doRequest(t, app, http.MethodPut, "/api/v1/push/me/preferences", `{"events":{"imported":true,"download_started":false}}`, nil, admin...)
	if prefs.Code != http.StatusOK {
		t.Fatalf("preferences put status=%d body=%s", prefs.Code, prefs.Body.String())
	}
	roundTrip := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/channels/im/push-config", "", nil, admin...))
	if roundTrip["push_dispatch"] != false || roundTrip["push_imported"] != true {
		t.Fatalf("roundtrip legacy config=%v", roundTrip)
	}

	missing := doRequest(t, app, http.MethodPut, "/api/v1/channels/im/push-config", `{"push_dispatch":true}`, nil, admin...)
	if missing.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing field status=%d body=%s", missing.Code, missing.Body.String())
	}
	wrongType := doRequest(t, app, http.MethodPut, "/api/v1/channels/im/push-config", `{"push_dispatch":"yes","push_imported":false}`, nil, admin...)
	if wrongType.Code != http.StatusUnprocessableEntity {
		t.Fatalf("wrong type status=%d body=%s", wrongType.Code, wrongType.Body.String())
	}
}

func TestPushDispatcherFailoverRetryAndChannelState(t *testing.T) {
	pushResetRuntime()
	pushResetTestThrottle()
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	app.pushDispatcher.setRetryDelays([]time.Duration{30 * time.Millisecond})

	relay1 := newM5FakePushRelay(t, "mcpush_aaaa_token1", func(messages []map[string]any) (int, any) {
		return http.StatusServiceUnavailable, map[string]any{"message": "relay down"}
	})
	var mu sync.Mutex
	relay2Calls := 0
	relay2 := newM5FakePushRelay(t, "mcpush_bbbb_token2", func(messages []map[string]any) (int, any) {
		mu.Lock()
		relay2Calls++
		call := relay2Calls
		mu.Unlock()
		if call == 1 {
			results := make([]map[string]any, len(messages))
			for i := range messages {
				results[i] = map[string]any{"result": "apns_error", "retryable": true, "message": "try later"}
			}
			return http.StatusOK, map[string]any{"results": results}
		}
		resetAt := time.Now().Add(time.Hour).Unix()
		return http.StatusOK, map[string]any{
			"results": m5OKResults(messages),
			"quota": map[string]any{"day": map[string]any{
				"limit": 100, "used": len(messages), "remaining": 100 - len(messages), "reset_at": resetAt,
			}},
		}
	})
	relay1ID := createM5PushRelay(t, app, admin, relay1.URL(), "mcpush_aaaa_token1")
	relay2ID := createM5PushRelay(t, app, admin, relay2.URL(), "mcpush_bbbb_token2")

	var memberID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM member WHERE username = 'family'`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	device := registerM5AlertDevice(t, app, memberID, "iPhone", "m5-session-retry", strings.Repeat("a1", 32))

	pushResetTestThrottle()
	rec := doRequest(t, app, http.MethodPost, "/api/v1/push/me/test", "", bearerHeader(device.sessionToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("test push status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := dataMap(t, rec)
	if view["sent"] != float64(1) {
		t.Fatalf("test push view=%v", view)
	}
	results := view["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results=%v", results)
	}
	first := results[0].(map[string]any)
	if first["result"] != "queued" || first["message"] != "通道暂时不可用，稍后自动重试" {
		t.Fatalf("first result=%v", first)
	}
	if first["device_id"] != fmt.Sprintf("ld-%d", device.deviceID) {
		t.Fatalf("device id=%v", first["device_id"])
	}

	waitM5(t, 3*time.Second, "retry delivered via relay2", func() bool {
		return relay2.count() == 2
	})
	waitM5(t, 2*time.Second, "relay2 runtime success", func() bool {
		return pushRuntimeStateFor(relay2ID).LastSuccessAt != nil
	})
	time.Sleep(120 * time.Millisecond)
	if relay2.count() != 2 || relay1.count() != 2 {
		t.Fatalf("unexpected push counts relay1=%d relay2=%d", relay1.count(), relay2.count())
	}

	channelsView := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/push/channels", "", nil, admin...))
	var relay1View, relay2View map[string]any
	for _, raw := range channelsView["channels"].([]any) {
		ch := raw.(map[string]any)
		switch ch["id"] {
		case relay1ID:
			relay1View = ch
		case relay2ID:
			relay2View = ch
		}
	}
	if relay1View == nil || relay2View == nil {
		t.Fatalf("channels view=%v", channelsView)
	}
	if relay1View["state"] != "error" {
		t.Fatalf("relay1 state=%v", relay1View)
	}
	if relay2View["state"] != "ok" || relay2View["last_success_at"] == nil {
		t.Fatalf("relay2 view=%v", relay2View)
	}
	quota, ok := relay2View["quota"].(map[string]any)
	if !ok || quota["limit"] != float64(100) || quota["used"] != float64(1) || quota["remaining"] != float64(99) || quota["reset_at"] == nil {
		t.Fatalf("relay2 quota=%v", relay2View["quota"])
	}
}

func TestPushDispatcherRateLimitsBlockChannelAndDevice(t *testing.T) {
	pushResetRuntime()
	pushResetTestThrottle()
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	var mu sync.Mutex
	behavior := map[string]map[string]any{}
	relay := newM5FakePushRelay(t, "mcpush_cccc_token", func(messages []map[string]any) (int, any) {
		mu.Lock()
		defer mu.Unlock()
		results := make([]map[string]any, len(messages))
		for i, m := range messages {
			tok, _ := m["token"].(string)
			if b, ok := behavior[tok]; ok {
				cp := map[string]any{}
				for k, v := range b {
					cp[k] = v
				}
				results[i] = cp
			} else {
				results[i] = map[string]any{"result": "ok", "message": "delivered"}
			}
		}
		return http.StatusOK, map[string]any{"results": results}
	})
	relayID := createM5PushRelay(t, app, admin, relay.URL(), "mcpush_cccc_token")

	var memberID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM member WHERE username = 'family'`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	tokA := strings.Repeat("a2", 32)
	tokB := strings.Repeat("b2", 32)
	devA := registerM5AlertDevice(t, app, memberID, "iPhone A", "m5-session-a", tokA)
	registerM5AlertDevice(t, app, memberID, "iPhone B", "m5-session-b", tokB)

	resultsByDevice := func(rec *httptest.ResponseRecorder) map[string]map[string]any {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("test push status=%d body=%s", rec.Code, rec.Body.String())
		}
		out := map[string]map[string]any{}
		for _, raw := range dataMap(t, rec)["results"].([]any) {
			m := raw.(map[string]any)
			out[m["device_id"].(string)] = m
		}
		return out
	}
	devAKey := fmt.Sprintf("ld-%d", devA.deviceID)

	// Per-device quota blocks only that device.
	mu.Lock()
	behavior[tokA] = map[string]any{"result": "rate_limited", "reason": "device_day", "limit": "device_day", "retry_after": 3600}
	mu.Unlock()
	pushResetTestThrottle()
	first := resultsByDevice(doRequest(t, app, http.MethodPost, "/api/v1/push/me/test", "", bearerHeader(devA.sessionToken)))
	if first[devAKey]["result"] != "rate_limited" || len(first) != 2 {
		t.Fatalf("first results=%v", first)
	}
	relay.clear()
	pushResetTestThrottle()
	second := resultsByDevice(doRequest(t, app, http.MethodPost, "/api/v1/push/me/test", "", bearerHeader(devA.sessionToken)))
	if second[devAKey]["result"] != "rate_limited" || second[devAKey]["message"] != "这台设备今天的推送已达上限" {
		t.Fatalf("second A result=%v", second[devAKey])
	}
	if seen := relay.tokensSeen(); len(seen) != 1 || seen[0] != tokB {
		t.Fatalf("second push tokens=%v", seen)
	}

	// Server-day quota blocks the whole channel.
	mu.Lock()
	behavior[tokB] = map[string]any{"result": "rate_limited", "limit": "day", "reason": "day", "retry_after": 3600}
	mu.Unlock()
	relay.clear()
	pushResetTestThrottle()
	third := resultsByDevice(doRequest(t, app, http.MethodPost, "/api/v1/push/me/test", "", bearerHeader(devA.sessionToken)))
	if third[devAKey]["result"] != "rate_limited" || len(third) != 2 {
		t.Fatalf("third results=%v", third)
	}
	if seen := relay.tokensSeen(); len(seen) != 1 || seen[0] != tokB {
		t.Fatalf("third push tokens=%v", seen)
	}
	relay.clear()
	pushResetTestThrottle()
	fourth := resultsByDevice(doRequest(t, app, http.MethodPost, "/api/v1/push/me/test", "", bearerHeader(devA.sessionToken)))
	if len(fourth) != 2 {
		t.Fatalf("fourth results=%v", fourth)
	}
	for id, result := range fourth {
		if result["result"] != "rate_limited" || result["message"] != "今天的推送额度已经用完" {
			t.Fatalf("fourth %s result=%v", id, result)
		}
	}
	if relay.count() != 0 {
		t.Fatalf("blocked channel still sent %d messages", relay.count())
	}

	view := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/push/channels", "", nil, admin...))
	var relayView map[string]any
	for _, raw := range view["channels"].([]any) {
		ch := raw.(map[string]any)
		if ch["id"] == relayID {
			relayView = ch
		}
	}
	if relayView == nil || relayView["state"] != "warning" || relayView["status_text"] != "今天的推送额度已经用完" {
		t.Fatalf("relay view=%v", relayView)
	}
}

func TestPushDispatcherHandlesResultCodesAndRetryExhaustion(t *testing.T) {
	pushResetRuntime()
	pushResetTestThrottle()
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	app.pushDispatcher.setRetryDelays(nil)

	tokUnreg := strings.Repeat("c3", 32)
	tokBad := strings.Repeat("d3", 32)
	tokRetry := strings.Repeat("e3", 32)
	relay := newM5FakePushRelay(t, "mcpush_dddd_token", func(messages []map[string]any) (int, any) {
		results := make([]map[string]any, len(messages))
		for i, m := range messages {
			tok, _ := m["token"].(string)
			switch tok {
			case tokUnreg:
				results[i] = map[string]any{"result": "unregistered", "message": "device gone"}
			case tokBad:
				results[i] = map[string]any{"result": "bad_token", "message": "bad token"}
			case tokRetry:
				results[i] = map[string]any{"result": "apns_error", "retryable": true, "message": "try later"}
			default:
				results[i] = map[string]any{"result": "ok", "message": "delivered"}
			}
		}
		return http.StatusOK, map[string]any{"results": results}
	})
	createM5PushRelay(t, app, admin, relay.URL(), "mcpush_dddd_token")

	var memberID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM member WHERE username = 'family'`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	devUnreg := registerM5AlertDevice(t, app, memberID, "iPhone Unreg", "m5-session-unreg", tokUnreg)
	devBad := registerM5AlertDevice(t, app, memberID, "iPhone Bad", "m5-session-bad", tokBad)
	devRetry := registerM5AlertDevice(t, app, memberID, "iPhone Retry", "m5-session-retry2", tokRetry)

	pushResetTestThrottle()
	rec := doRequest(t, app, http.MethodPost, "/api/v1/push/me/test", "", bearerHeader(devUnreg.sessionToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("test push status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := dataMap(t, rec)
	if view["sent"] != float64(0) {
		t.Fatalf("sent=%v", view["sent"])
	}
	byDevice := map[string]map[string]any{}
	for _, raw := range view["results"].([]any) {
		m := raw.(map[string]any)
		byDevice[m["device_id"].(string)] = m
	}
	unregKey := fmt.Sprintf("ld-%d", devUnreg.deviceID)
	badKey := fmt.Sprintf("ld-%d", devBad.deviceID)
	retryKey := fmt.Sprintf("ld-%d", devRetry.deviceID)
	if byDevice[unregKey]["result"] != "unregistered" || byDevice[unregKey]["message"] != "device gone" {
		t.Fatalf("unregistered result=%v", byDevice[unregKey])
	}
	if byDevice[badKey]["result"] != "bad_token" || byDevice[badKey]["message"] != "bad token" {
		t.Fatalf("bad_token result=%v", byDevice[badKey])
	}
	if byDevice[retryKey]["result"] != "failed" || byDevice[retryKey]["message"] != "通道一直不可用，重试后仍没发出去" {
		t.Fatalf("exhausted retry result=%v", byDevice[retryKey])
	}

	var unregToken *string
	if err := app.DB.SQL.QueryRow(`SELECT push_token FROM login_device WHERE id = ?`, devUnreg.deviceID).Scan(&unregToken); err != nil {
		t.Fatal(err)
	}
	if unregToken != nil {
		t.Fatalf("unregistered device token not cleared: %q", *unregToken)
	}
	var badProblem *string
	if err := app.DB.SQL.QueryRow(`SELECT push_problem FROM login_device WHERE id = ?`, devBad.deviceID).Scan(&badProblem); err != nil {
		t.Fatal(err)
	}
	if badProblem == nil || *badProblem != "bad_token" {
		t.Fatalf("bad_token problem=%v", badProblem)
	}
	var retryToken *string
	if err := app.DB.SQL.QueryRow(`SELECT push_token FROM login_device WHERE id = ?`, devRetry.deviceID).Scan(&retryToken); err != nil {
		t.Fatal(err)
	}
	if retryToken == nil || *retryToken != tokRetry {
		t.Fatalf("retry device token changed: %v", retryToken)
	}
}

func TestPushBuildMessageLevelsAndCollapse(t *testing.T) {
	relevance := 1.5
	msg := pushBuildMessage("tok", "io.movieclaw.app", "production", "sealed", "collapse-1", "passive", &relevance)
	aps := msg["aps"].(map[string]any)
	if _, ok := aps["sound"]; ok {
		t.Fatalf("passive message should not have sound: %v", aps)
	}
	if aps["interruption-level"] != "passive" || aps["relevance-score"] != float64(1) {
		t.Fatalf("aps=%v", aps)
	}
	if msg["collapse_id"] != "collapse-1" {
		t.Fatalf("collapse_id=%v", msg["collapse_id"])
	}
	active := pushBuildMessage("tok", "io.movieclaw.app", "production", "sealed", "", "active", nil)
	if active["aps"].(map[string]any)["sound"] != "default" {
		t.Fatalf("active aps=%v", active["aps"])
	}
	if _, ok := active["collapse_id"]; ok {
		t.Fatalf("unexpected collapse_id=%v", active["collapse_id"])
	}
}
