package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func insertPushDevice(t *testing.T, app *App, memberID int64, kind, name, token string, stream bool) (int64, string) {
	t.Helper()
	now := settings.FormatDBTime(time.Now().UTC())
	sum := sha256.Sum256([]byte(token))
	streamInt := 0
	if stream {
		streamInt = 1
	}
	res, err := app.DB.SQL.Exec(`INSERT INTO login_device
		(created_at, updated_at, member_id, kind, name, token_hash, scope, push_stream)
		VALUES (?,?,?,?,?,?,'full',?)`, now, now, memberID, kind, name, hex.EncodeToString(sum[:]), streamInt)
	if err != nil {
		t.Fatalf("insert device: %v", err)
	}
	id, _ := res.LastInsertId()
	return id, token
}

func bearerHeader(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

func fakePushRelay(t *testing.T, token string) *httptest.Server {
	t.Helper()
	base := ""
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/info", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"protocol":1,"software":"mcpush-relay/1.2","aud":"mcpush","topics":["io.movieclaw.app"],"environments":["production","development"],"types":{"alert":{},"background":{}},"auth":{"mode":"static"},"max_batch":100,"limits":{"day":1000}}`))
	})
	mux.HandleFunc("/v1/push", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"bad token"}`))
			return
		}
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		results := make([]map[string]any, 0, len(body.Messages))
		for range body.Messages {
			results = append(results, map[string]any{"result": "ok", "message": "delivered"})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results, "quota": map[string]any{"day": 999}})
	})
	srv := httptest.NewServer(mux)
	base = srv.URL
	t.Cleanup(srv.Close)
	_ = base
	return srv
}

func TestPushChannelsAndRelayLifecycle(t *testing.T) {
	pushResetRuntime()
	pushResetTestThrottle()
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/push/channels", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("channels status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := dataMap(t, rec)
	if view["cloud_state"] != "disconnected" {
		t.Fatalf("cloud_state=%v", view["cloud_state"])
	}
	channels := view["channels"].([]any)
	if len(channels) != 1 {
		t.Fatalf("channels=%v", channels)
	}
	official := channels[0].(map[string]any)
	if official["id"] != "official" || official["state"] != "inactive" || official["auth_mode"] != nil {
		t.Fatalf("official=%v", official)
	}

	relay := fakePushRelay(t, "mcpush_abcd_secret")
	probeRec := doRequest(t, app, http.MethodPost, "/api/v1/push/relays/probe", fmt.Sprintf(`{"url":"%s/"}`, relay.URL), nil, admin...)
	if probeRec.Code != http.StatusOK {
		t.Fatalf("probe status=%d body=%s", probeRec.Code, probeRec.Body.String())
	}
	probe := dataMap(t, probeRec)
	if probe["reachable"] != true || probe["protocol"] != float64(1) || probe["auth_mode"] != "static" || probe["matched_devices"] != float64(0) {
		t.Fatalf("probe=%v", probe)
	}
	if probe["error"] != nil || probe["software"] != "mcpush-relay/1.2" {
		t.Fatalf("probe=%v", probe)
	}
	warnings := probe["warnings"].([]any)
	if len(warnings) == 0 {
		t.Fatalf("expected warnings, got %v", probe)
	}

	// Missing token is rejected for a static auth relay.
	badRec := doRequest(t, app, http.MethodPost, "/api/v1/push/relays", fmt.Sprintf(`{"url":"%s"}`, relay.URL), nil, admin...)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("create without token status=%d body=%s", badRec.Code, badRec.Body.String())
	}

	createRec := doRequest(t, app, http.MethodPost, "/api/v1/push/relays", fmt.Sprintf(`{"url":"%s","name":"Home","token":"mcpush_abcd_secret"}`, relay.URL), nil, admin...)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", createRec.Code, createRec.Body.String())
	}
	created := dataMap(t, createRec)
	list := created["channels"].([]any)
	if len(list) != 2 {
		t.Fatalf("channels after create=%v", list)
	}
	custom := list[1].(map[string]any)
	id, _ := custom["id"].(string)
	if !strings.HasPrefix(id, "r_") || len(id) != 14 {
		t.Fatalf("relay id=%q", id)
	}
	if custom["state"] != "ok" || custom["token_hint"] != "mcpush_abcd…" || custom["url"] != relay.URL {
		t.Fatalf("custom=%v", custom)
	}
	if custom["auth_mode"] != "static" || custom["software"] != "mcpush-relay/1.2" {
		t.Fatalf("custom=%v", custom)
	}
	topics := custom["topics"].([]any)
	if len(topics) != 1 || topics[0] != "io.movieclaw.app" {
		t.Fatalf("topics=%v", topics)
	}

	var stored string
	if err := app.DB.SQL.QueryRow(`SELECT value_json FROM app_setting WHERE namespace = 'push.channels'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, "enc::") || strings.Contains(stored, "mcpush_abcd_secret") {
		t.Fatalf("relay token not encrypted: %s", stored)
	}

	dupRec := doRequest(t, app, http.MethodPost, "/api/v1/push/relays", fmt.Sprintf(`{"url":"%s","token":"mcpush_abcd_secret"}`, relay.URL), nil, admin...)
	if dupRec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate status=%d body=%s", dupRec.Code, dupRec.Body.String())
	}

	patchRec := doRequest(t, app, http.MethodPatch, "/api/v1/push/relays/"+id, `{"enabled":false,"name":"Home 2"}`, nil, admin...)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}
	patched := dataMap(t, patchRec)["channels"].([]any)[1].(map[string]any)
	if patched["enabled"] != false || patched["state"] != "inactive" || patched["name"] != "Home 2" {
		t.Fatalf("patched=%v", patched)
	}

	refreshRec := doRequest(t, app, http.MethodPost, "/api/v1/push/relays/"+id+"/refresh", "", nil, admin...)
	if refreshRec.Code != http.StatusOK {
		t.Fatalf("refresh status=%d body=%s", refreshRec.Code, refreshRec.Body.String())
	}

	delRec := doRequest(t, app, http.MethodDelete, "/api/v1/push/relays/"+id, "", nil, admin...)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", delRec.Code, delRec.Body.String())
	}
	if len(dataMap(t, delRec)["channels"].([]any)) != 1 {
		t.Fatalf("delete did not remove relay")
	}
	missingRec := doRequest(t, app, http.MethodDelete, "/api/v1/push/relays/"+id, "", nil, admin...)
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("delete missing status=%d", missingRec.Code)
	}
}

func TestPushPreferencesAndMutedItems(t *testing.T) {
	app := newAcceptanceTestApp(t)
	member := memberCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/push/me", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("me status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := dataMap(t, rec)
	if view["is_admin"] != false || view["library_ids"] != nil || view["instance_ready"] != false {
		t.Fatalf("view=%v", view)
	}
	events := view["events"].([]any)
	if len(events) != 10 {
		t.Fatalf("member events len=%d", len(events))
	}
	byKey := map[string]map[string]any{}
	for _, e := range events {
		m := e.(map[string]any)
		byKey[m["key"].(string)] = m
	}
	if byKey["subscription.fulfilled"]["enabled"] != true || byKey["subscription.upgraded"]["enabled"] != false {
		t.Fatalf("event defaults=%v", byKey)
	}
	if _, ok := byKey["system.alert.raised"]; ok {
		t.Fatalf("member should not see admin events")
	}

	putRec := doRequest(t, app, http.MethodPut, "/api/v1/push/me/preferences", `{"events":{"imported":true,"upgraded":true,"system.alert.raised":false}}`, nil, member...)
	if putRec.Code != http.StatusOK {
		t.Fatalf("put preferences status=%d body=%s", putRec.Code, putRec.Body.String())
	}
	updated := dataMap(t, putRec)
	if updated["library_ids"] != nil {
		t.Fatalf("omitted library_ids should stay null: %v", updated["library_ids"])
	}
	byKey = map[string]map[string]any{}
	for _, e := range updated["events"].([]any) {
		m := e.(map[string]any)
		byKey[m["key"].(string)] = m
	}
	if byKey["subscription.fulfilled"]["enabled"] != true || byKey["subscription.upgraded"]["enabled"] != true || byKey["subscription.completed"]["enabled"] != true {
		t.Fatalf("updated events=%v", byKey)
	}

	libsRec := doRequest(t, app, http.MethodPut, "/api/v1/push/me/preferences", `{"library_ids":[]}`, nil, member...)
	if libsRec.Code != http.StatusOK {
		t.Fatalf("libs status=%d body=%s", libsRec.Code, libsRec.Body.String())
	}
	ids := dataMap(t, libsRec)["library_ids"].([]any)
	if len(ids) != 0 {
		t.Fatalf("empty library_ids=%v", ids)
	}
	nullRec := doRequest(t, app, http.MethodPut, "/api/v1/push/me/preferences", `{"library_ids":null}`, nil, member...)
	if nullRec.Code != http.StatusOK {
		t.Fatalf("null libs status=%d", nullRec.Code)
	}
	if dataMap(t, nullRec)["library_ids"] != nil {
		t.Fatalf("null library_ids did not reset")
	}

	var itemID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM media_item ORDER BY id LIMIT 1`).Scan(&itemID); err != nil {
		t.Fatal(err)
	}
	muteRec := doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/push/me/muted-items/%d", itemID), "", nil, member...)
	if muteRec.Code != http.StatusOK {
		t.Fatalf("mute status=%d body=%s", muteRec.Code, muteRec.Body.String())
	}
	muted := dataMap(t, muteRec)["muted_items"].([]any)
	if len(muted) != 1 || muted[0].(map[string]any)["id"] != float64(itemID) {
		t.Fatalf("muted=%v", muted)
	}
	unmuteRec := doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/push/me/muted-items/%d", itemID), "", nil, member...)
	if unmuteRec.Code != http.StatusOK {
		t.Fatalf("unmute status=%d body=%s", unmuteRec.Code, unmuteRec.Body.String())
	}
	if len(dataMap(t, unmuteRec)["muted_items"].([]any)) != 0 {
		t.Fatalf("unmute did not remove item")
	}
	missingRec := doRequest(t, app, http.MethodPut, "/api/v1/push/me/muted-items/999999", "", nil, member...)
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("mute missing status=%d body=%s", missingRec.Code, missingRec.Body.String())
	}
	if _, _, key := errorFields(t, missingRec); key != "errors.push.mediaMissing" {
		t.Fatalf("mute missing key=%s", key)
	}
}

type streamingRecorder struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	header http.Header
	code   int
	notify chan struct{}
}

func newStreamingRecorder() *streamingRecorder {
	return &streamingRecorder{header: http.Header{}, notify: make(chan struct{}, 1)}
}

func (s *streamingRecorder) Header() http.Header { return s.header }
func (s *streamingRecorder) WriteHeader(code int) {
	s.mu.Lock()
	s.code = code
	s.mu.Unlock()
}
func (s *streamingRecorder) Write(p []byte) (int, error) {
	s.mu.Lock()
	n, err := s.buf.Write(p)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return n, err
}
func (s *streamingRecorder) Flush() {}
func (s *streamingRecorder) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}
func (s *streamingRecorder) waitFor(t *testing.T, substr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(s.String(), substr) {
			return
		}
		select {
		case <-s.notify:
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatalf("stream did not contain %q; got %q", substr, s.String())
}

func TestPushRegistrationStreamAckAndTest(t *testing.T) {
	pushResetTestThrottle()
	app := newAcceptanceTestApp(t)
	var memberID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM member WHERE username = 'family'`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	deviceID, token := insertPushDevice(t, app, memberID, "android", "Pixel", "app-token-android", false)
	headers := bearerHeader(token)

	// Bearer device token authenticates business routes.
	meRec := doRequest(t, app, http.MethodGet, "/api/v1/push/me", "", headers)
	if meRec.Code != http.StatusOK {
		t.Fatalf("bearer me status=%d body=%s", meRec.Code, meRec.Body.String())
	}

	// Invalid permission value.
	badPerm := doRequest(t, app, http.MethodPut, "/api/v1/push/me/registration", `{"permission":"maybe"}`, headers)
	if badPerm.Code != http.StatusBadRequest {
		t.Fatalf("bad perm status=%d body=%s", badPerm.Code, badPerm.Body.String())
	}
	if _, _, key := errorFields(t, badPerm); key != "errors.push.permissionInvalid" {
		t.Fatalf("bad perm key=%s", key)
	}

	// Stream enable.
	regRec := doRequest(t, app, http.MethodPut, "/api/v1/push/me/registration", `{"permission":"authorized","stream":true,"client_version":"1.2.3"}`, headers)
	if regRec.Code != http.StatusOK {
		t.Fatalf("stream reg status=%d body=%s", regRec.Code, regRec.Body.String())
	}
	reg := dataMap(t, regRec)
	if reg["registered"] != true || reg["status"] != "ok" || reg["status_text"] == "" {
		t.Fatalf("stream reg=%v", reg)
	}
	if reg["channel_name"] == nil {
		t.Fatalf("stream channel_name missing: %v", reg)
	}

	// Stream token+stream together is rejected.
	conflictRec := doRequest(t, app, http.MethodPut, "/api/v1/push/me/registration", `{"permission":"authorized","stream":true,"token":"`+strings.Repeat("a", 64)+`"}`, headers)
	if conflictRec.Code != http.StatusBadRequest {
		t.Fatalf("stream+token status=%d body=%s", conflictRec.Code, conflictRec.Body.String())
	}

	// Open SSE stream with a cancelled context while enqueueing one notification.
	streamCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/push/me/stream", nil).WithContext(streamCtx)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := newStreamingRecorder()
	done := make(chan struct{})
	go func() {
		app.Router.ServeHTTP(rec, req)
		close(done)
	}()
	rec.waitFor(t, ": connected")
	rec.waitFor(t, "event: status")
	payload := map[string]any{"event": "test", "title": "Hello", "body": "World"}
	outboxID, err := app.enqueuePushOutbox(context.Background(), deviceID, payload)
	if err != nil {
		t.Fatal(err)
	}
	pushWakeOutbox(deviceID)
	rec.waitFor(t, "event: notification")
	rec.waitFor(t, "Hello")
	streamText := rec.String()
	if !strings.Contains(streamText, fmt.Sprintf("id: %d", outboxID)) {
		t.Fatalf("notification id missing: %q", streamText)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not stop after cancel")
	}

	ackRec := doRequest(t, app, http.MethodPost, "/api/v1/push/me/ack", fmt.Sprintf(`{"up_to":%d}`, outboxID), headers)
	if ackRec.Code != http.StatusOK {
		t.Fatalf("ack status=%d body=%s", ackRec.Code, ackRec.Body.String())
	}
	if dataMap(t, ackRec)["acked"] != float64(1) {
		t.Fatalf("ack=%v", dataMap(t, ackRec))
	}
	badAck := doRequest(t, app, http.MethodPost, "/api/v1/push/me/ack", `{"up_to":-1}`, headers)
	if badAck.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad ack status=%d body=%s", badAck.Code, badAck.Body.String())
	}

	// Test push goes to the stream device even though it's offline now.
	pushResetTestThrottle()
	testRec := doRequest(t, app, http.MethodPost, "/api/v1/push/me/test", "", headers)
	if testRec.Code != http.StatusOK {
		t.Fatalf("test status=%d body=%s", testRec.Code, testRec.Body.String())
	}
	testView := dataMap(t, testRec)
	if testView["sent"] != float64(1) {
		t.Fatalf("test view=%v", testView)
	}
	results := testView["results"].([]any)
	if len(results) != 1 || results[0].(map[string]any)["result"] != "queued" {
		t.Fatalf("test results=%v", results)
	}
	throttled := doRequest(t, app, http.MethodPost, "/api/v1/push/me/test", "", headers)
	if throttled.Code != http.StatusBadRequest {
		t.Fatalf("throttle status=%d body=%s", throttled.Code, throttled.Body.String())
	}
	if _, _, key := errorFields(t, throttled); key != "errors.push.testThrottled" {
		t.Fatalf("throttle key=%s", key)
	}

	// iOS device cannot enable stream.
	iosID, iosToken := insertPushDevice(t, app, memberID, "ios", "iPhone", "app-token-ios", false)
	_ = iosID
	iosStream := doRequest(t, app, http.MethodPut, "/api/v1/push/me/registration", `{"permission":"authorized","stream":true}`, bearerHeader(iosToken))
	if iosStream.Code != http.StatusBadRequest {
		t.Fatalf("ios stream status=%d body=%s", iosStream.Code, iosStream.Body.String())
	}
	if _, _, key := errorFields(t, iosStream); key != "errors.push.androidOnly" {
		t.Fatalf("ios stream key=%s", key)
	}

	// Token registration stores the key encrypted and clears stream mode.
	keyBytes := bytes.Repeat([]byte{7}, 32)
	keyB64 := pushB64URL(keyBytes)
	alertRec := doRequest(t, app, http.MethodPut, "/api/v1/push/me/registration",
		fmt.Sprintf(`{"permission":"authorized","stream":false,"token":"%s","topic":"io.movieclaw.app","environment":"production","types":["alert"],"key_id":"ABCDEF12345","key":"%s"}`, strings.Repeat("ab", 32), keyB64),
		headers)
	if alertRec.Code != http.StatusOK {
		t.Fatalf("alert reg status=%d body=%s", alertRec.Code, alertRec.Body.String())
	}
	alertView := dataMap(t, alertRec)
	if alertView["registered"] != true {
		t.Fatalf("alert view=%v", alertView)
	}
	var storedKey, storedToken, storedTypes string
	if err := app.DB.SQL.QueryRow(`SELECT push_key, push_token, push_types FROM login_device WHERE id = ?`, deviceID).Scan(&storedKey, &storedToken, &storedTypes); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(storedKey, "enc::") || strings.Contains(storedKey, keyB64) {
		t.Fatalf("push key not encrypted: %q", storedKey)
	}
	if storedToken != strings.Repeat("ab", 32) || storedTypes != `["alert"]` {
		t.Fatalf("stored token=%q types=%q", storedToken, storedTypes)
	}

	// Delete registration clears push fields.
	unreg := doRequest(t, app, http.MethodDelete, "/api/v1/push/me/registration", "", headers)
	if unreg.Code != http.StatusOK {
		t.Fatalf("unreg status=%d body=%s", unreg.Code, unreg.Body.String())
	}
	var tokAfter *string
	if err := app.DB.SQL.QueryRow(`SELECT push_token FROM login_device WHERE id = ?`, deviceID).Scan(&tokAfter); err != nil {
		t.Fatal(err)
	}
	if tokAfter != nil {
		t.Fatalf("registration not cleared: %v", *tokAfter)
	}
	// After unregistration the stream endpoint reports not registered.
	missingStream := doRequest(t, app, http.MethodGet, "/api/v1/push/me/stream", "", headers)
	if missingStream.Code != http.StatusConflict {
		t.Fatalf("stream after clear status=%d body=%s", missingStream.Code, missingStream.Body.String())
	}
}

func TestPushStreamHeartbeatAndMaxDuration(t *testing.T) {
	pushResetTestThrottle()
	app := newAcceptanceTestApp(t)
	var memberID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM member WHERE username = 'family'`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	_, token := insertPushDevice(t, app, memberID, "android", "Pixel", "app-token-heartbeat", false)
	headers := bearerHeader(token)
	regRec := doRequest(t, app, http.MethodPut, "/api/v1/push/me/registration", `{"permission":"authorized","stream":true}`, headers)
	if regRec.Code != http.StatusOK {
		t.Fatalf("stream reg status=%d body=%s", regRec.Code, regRec.Body.String())
	}

	oldHeartbeat, oldMax := pushStreamHeartbeat, pushStreamMaxDuration
	pushStreamHeartbeat = 60 * time.Millisecond
	pushStreamMaxDuration = 250 * time.Millisecond
	t.Cleanup(func() {
		pushStreamHeartbeat = oldHeartbeat
		pushStreamMaxDuration = oldMax
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/push/me/stream", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := newStreamingRecorder()
	done := make(chan struct{})
	started := time.Now()
	go func() {
		app.Router.ServeHTTP(rec, req)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("push stream did not close at max duration")
	}
	elapsed := time.Since(started)
	streamText := rec.String()
	if !strings.Contains(streamText, ": connected") || !strings.Contains(streamText, "event: status") {
		t.Fatalf("push stream missing initial frames: %q", streamText)
	}
	if !strings.Contains(streamText, ": heartbeat") {
		t.Fatalf("push stream missing heartbeat: %q", streamText)
	}
	if elapsed < 200*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("push stream duration=%v, want capped near 250ms", elapsed)
	}
}

func TestPushImageSignatureAndFetch(t *testing.T) {
	img := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("jpeg-bytes"))
	}))
	defer img.Close()
	t.Setenv("TMDB_IMAGE_BASE_URL", img.URL+"/t/p")
	app := newAcceptanceTestApp(t)

	sign := func(rawURL string, exp int64) string {
		secret, err := app.Auth.GetSessionSecret(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		token, err := signPushImageToken(secret, rawURL, exp)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	token := sign(img.URL+"/t/p/w500/poster.jpg", time.Now().Add(time.Hour).Unix())
	rec := doRequest(t, app, http.MethodGet, "/api/v1/push/images/"+token, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("image status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "jpeg-bytes" || rec.Header().Get("Cache-Control") != "private, max-age=604800" {
		t.Fatalf("image body=%q headers=%v", rec.Body.String(), rec.Header())
	}

	expired := sign(img.URL+"/t/p/w500/poster.jpg", time.Now().Add(-time.Hour).Unix())
	rec = doRequest(t, app, http.MethodGet, "/api/v1/push/images/"+expired, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expired status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.push.imageMissing" {
		t.Fatalf("expired key=%s", key)
	}
	foreign := sign("https://evil.example/image.jpg", time.Now().Add(time.Hour).Unix())
	rec = doRequest(t, app, http.MethodGet, "/api/v1/push/images/"+foreign, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("foreign status=%d", rec.Code)
	}
}

func TestBearerTranscodeScopeForbidden(t *testing.T) {
	app := newAcceptanceTestApp(t)
	var memberID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM member WHERE username = 'family'`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	now := settings.FormatDBTime(time.Now().UTC())
	sum := sha256.Sum256([]byte("transcode-token"))
	_, err := app.DB.SQL.Exec(`INSERT INTO login_device (created_at, updated_at, member_id, kind, name, token_hash, scope, push_stream)
		VALUES (?,?,?,'worker','transcoder',?,'transcode',0)`, now, now, memberID, hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/push/me", "", bearerHeader("transcode-token"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("transcode status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/push/me", "", bearerHeader("bogus-token"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bogus status=%d body=%s", rec.Code, rec.Body.String())
	}
}
