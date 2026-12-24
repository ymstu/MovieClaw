package pluginhost

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/events"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func publicLookup(ctx context.Context, host string) ([]net.IP, error) {
	return []net.IP{net.ParseIP("93.184.216.34")}, nil
}

func allPermissions() map[string]any {
	return map[string]any{
		"http":       map[string]any{"domains": []string{"api.example.test"}, "methods": []string{"GET"}},
		"kv":         map[string]any{"namespaces": []string{"state"}},
		"settings":   map[string]any{"fields": []map[string]any{{"key": "name", "label": "Name", "type": "string"}, {"key": "token", "label": "Token", "type": "string", "secret": true}}},
		"schedule":   map[string]any{"cron": []string{"*/5 * * * *"}},
		"push":       map[string]any{"events": []string{"media.arrived"}},
		"downloader": map[string]any{"drivers": []string{"qbittorrent"}},
		"webui":      map[string]any{"pages": []string{"settings"}},
	}
}

func TestHostCapabilitiesAndPermissionGating(t *testing.T) {
	ctx := context.Background()
	var gotReq *http.Request
	h := newTestHost(t, func(o *Options) {
		o.LookupIP = publicLookup
		o.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotReq = r.Clone(context.Background())
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("hi")),
				Request:    r,
			}, nil
		})}
	})
	wasm := readFixture(t, "hostcall")
	view := h.install(t, "com.example.host", "1.0.0", wasm, allPermissions(), map[string]string{
		"index.html": "<h1>Hello</h1>",
		"app.js":     "console.log(1)",
	})
	if len(view.ApprovedPermissions) != 7 {
		t.Fatalf("approved permissions = %v", view.ApprovedPermissions)
	}

	// Settings: secret stored encrypted, API masked.
	settings, err := h.svc.UpdateSettings(ctx, "com.example.host", map[string]any{"name": "Alice", "token": "super-secret-token"})
	if err != nil {
		t.Fatalf("update settings: %v", err)
	}
	if settings.Values["name"] != "Alice" || settings.Values["token"] != secretMask {
		t.Fatalf("masked settings = %+v", settings.Values)
	}
	var stored string
	var encrypted int
	if err := h.db.SQL.QueryRow(`SELECT value_json, encrypted FROM wasm_plugin_setting WHERE plugin_id = ? AND "key" = 'token'`, "com.example.host").Scan(&stored, &encrypted); err != nil {
		t.Fatal(err)
	}
	if encrypted != 1 || !strings.Contains(stored, "enc::") || strings.Contains(stored, "super-secret-token") {
		t.Fatalf("stored secret = %q encrypted=%d", stored, encrypted)
	}
	if _, err := h.svc.UpdateSettings(ctx, "com.example.host", map[string]any{"unknown": "x"}); err == nil {
		t.Fatal("expected unknown field error")
	}
	if _, err := h.svc.UpdateSettings(ctx, "com.example.host", map[string]any{"name": 123}); err == nil {
		t.Fatal("expected invalid type error")
	}

	invoke := func(action string) ([]byte, error) {
		return h.svc.Invoke(ctx, "com.example.host", []byte(action), false)
	}
	// HTTP proxy capability.
	out, err := invoke("h")
	if err != nil {
		t.Fatalf("http host call: %v", err)
	}
	var httpResp map[string]any
	if err := json.Unmarshal(out, &httpResp); err != nil {
		t.Fatalf("http response %q: %v", out, err)
	}
	if httpResp["status"] != float64(200) || httpResp["body"] != "hi" {
		t.Fatalf("http response = %v", httpResp)
	}
	if gotReq == nil || gotReq.URL.Host != "api.example.test" || gotReq.Header.Get("X-Test") != "1" {
		t.Fatalf("outbound request = %+v", gotReq)
	}

	// KV set/get and isolation.
	if _, err := invoke("s"); err != nil {
		t.Fatalf("kv set: %v", err)
	}
	out, err = invoke("g")
	if err != nil {
		t.Fatalf("kv get: %v", err)
	}
	if !strings.Contains(string(out), `"value":"hello"`) {
		t.Fatalf("kv get result = %s", out)
	}
	if _, err := invoke("n"); err == nil {
		t.Fatal("expected kv namespace denial")
	}

	// Secret and settings host calls.
	out, err = invoke("t")
	if err != nil {
		t.Fatalf("secret get: %v", err)
	}
	if !strings.Contains(string(out), "super-secret-token") {
		t.Fatalf("secret get result = %s", out)
	}
	out, err = invoke("S")
	if err != nil || !strings.Contains(string(out), `"value":"Alice"`) {
		t.Fatalf("settings get result=%s err=%v", out, err)
	}
	if _, err := invoke("T"); err != nil {
		t.Fatalf("settings set: %v", err)
	}
	var nameRaw string
	_ = h.db.SQL.QueryRow(`SELECT value_json FROM wasm_plugin_setting WHERE plugin_id = ? AND "key" = 'name'`, "com.example.host").Scan(&nameRaw)
	if nameRaw != `"updated"` {
		t.Fatalf("updated name = %q", nameRaw)
	}

	// Log redaction.
	if _, err := invoke("l"); err != nil {
		t.Fatalf("log: %v", err)
	}
	var fieldsJSON string
	_ = h.db.SQL.QueryRow(`SELECT fields_json FROM wasm_plugin_log WHERE plugin_id = ? ORDER BY id DESC LIMIT 1`, "com.example.host").Scan(&fieldsJSON)
	if strings.Contains(fieldsJSON, "should-redact") || !strings.Contains(fieldsJSON, `"token":"***"`) {
		t.Fatalf("log fields = %s", fieldsJSON)
	}

	// Downloader capability audit.
	if _, err := invoke("d"); err != nil {
		t.Fatalf("downloader: %v", err)
	}

	// Web file and render page.
	asset, err := h.svc.WebFile(ctx, "com.example.host", "")
	if err != nil || string(asset.Data) != "<h1>Hello</h1>" || asset.ContentType == "" || asset.ETag == "" {
		t.Fatalf("web file = %+v err=%v", asset, err)
	}
	if _, err := h.svc.WebFile(ctx, "com.example.host", "../movieclaw.db"); err == nil {
		t.Fatal("expected web traversal rejection")
	}
	rendered, err := h.svc.RenderPage(ctx, "com.example.host", "settings")
	if err != nil || !strings.Contains(string(rendered.Data), "rendered") {
		t.Fatalf("render page = %+v err=%v", rendered, err)
	}
	if _, err := h.svc.RenderPage(ctx, "com.example.host", "other"); err == nil {
		t.Fatal("expected undeclared page rejection")
	}

	// Schedule registration + run.
	if _, err := invoke("c"); err != nil {
		t.Fatalf("schedule set: %v", err)
	}
	if err := h.svc.RunDueSchedules(ctx, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("run schedules: %v", err)
	}
	var runCount int
	_ = h.db.SQL.QueryRow(`SELECT COUNT(*) FROM task_run WHERE task_key LIKE 'wasm:com.example.host:%' AND status = 'succeeded'`).Scan(&runCount)
	if runCount == 0 {
		t.Fatal("expected plugin schedule task_run")
	}

	// Event subscription + delivery.
	if _, err := invoke("e"); err != nil {
		t.Fatalf("events subscribe: %v", err)
	}
	if _, err := h.svc.events.Emit(ctx, events.EmitArg{Name: "media.arrived", Payload: map[string]any{"item": 1}}); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.ProcessEventsOnce(ctx); err != nil {
		t.Fatal(err)
	}
	consumer, err := h.svc.events.GetConsumer(ctx, consumerID("com.example.host"))
	if err != nil || consumer == nil || consumer.Cursor == 0 {
		t.Fatalf("consumer cursor = %+v err=%v", consumer, err)
	}

	// Audit entries recorded.
	logs, err := h.svc.Logs(ctx, "com.example.host", 200)
	if err != nil {
		t.Fatal(err)
	}
	actions := map[string]bool{}
	for _, a := range logs.Audit {
		actions[a.Action] = true
	}
	for _, want := range []string{"http.request", "schedule.set", "events.subscribe", "downloader.register", "settings.set"} {
		if !actions[want] {
			t.Errorf("missing audit action %s in %v", want, actions)
		}
	}
}

func TestPermissionNotApprovedAndSSRF(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, func(o *Options) {
		o.LookupIP = publicLookup
		o.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
		})}
	})
	wasm := readFixture(t, "hostcall")
	manifest := h.manifest("com.example.partial", "1.0.0", wasm, allPermissions())
	pkg := h.packageBytes(t, manifest, wasm, nil, nil)
	if _, err := h.svc.InstallPackage(ctx, "p.mcwasm", pkg, "", ""); err != nil {
		t.Fatal(err)
	}
	view, err := h.svc.Approve(ctx, "com.example.partial", []string{"kv"})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.ApprovedPermissions) != 1 || view.ApprovedPermissions[0] != "kv" {
		t.Fatalf("approved = %v", view.ApprovedPermissions)
	}
	// HTTP not approved -> denied.
	if _, err := h.svc.Invoke(ctx, "com.example.partial", []byte("h"), false); err == nil {
		t.Fatal("expected unapproved http denial")
	}
	// KV approved -> works.
	if _, err := h.svc.Invoke(ctx, "com.example.partial", []byte("s"), false); err != nil {
		t.Fatalf("approved kv call: %v", err)
	}

	// SSRF: allowed domain resolves to loopback.
	h2 := newTestHost(t, func(o *Options) {
		o.LookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		}
		o.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			t.Fatal("outbound request should not be made for SSRF target")
			return nil, nil
		})}
	})
	h2.install(t, "com.example.ssrf", "1.0.0", wasm, map[string]any{
		"http": map[string]any{"domains": []string{"api.example.test"}, "methods": []string{"GET"}},
	}, nil)
	if _, err := h2.svc.Invoke(ctx, "com.example.ssrf", []byte("h"), false); err == nil {
		t.Fatal("expected SSRF denial")
	}
	logs, _ := h2.svc.Logs(ctx, "com.example.ssrf", 50)
	foundSSRF := false
	for _, a := range logs.Audit {
		if a.Action == "http.denied" && strings.Contains(a.Detail["reason"].(string), "ssrf") {
			foundSSRF = true
		}
	}
	if !foundSSRF {
		t.Fatalf("expected ssrf audit denial, got %+v", logs.Audit)
	}

	// Domain not declared.
	h3 := newTestHost(t, func(o *Options) {
		o.LookupIP = publicLookup
		o.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			t.Fatal("outbound request should not be made for undeclared domain")
			return nil, nil
		})}
	})
	h3.install(t, "com.example.domain", "1.0.0", wasm, map[string]any{
		"http": map[string]any{"domains": []string{"other.example.test"}, "methods": []string{"GET"}},
	}, nil)
	if _, err := h3.svc.Invoke(ctx, "com.example.domain", []byte("h"), false); err == nil {
		t.Fatal("expected domain denial")
	}
	// Method not declared.
	h4 := newTestHost(t, func(o *Options) {
		o.LookupIP = publicLookup
		o.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			t.Fatal("outbound request should not be made for undeclared method")
			return nil, nil
		})}
	})
	h4.install(t, "com.example.method", "1.0.0", wasm, map[string]any{
		"http": map[string]any{"domains": []string{"api.example.test"}, "methods": []string{"POST"}},
	}, nil)
	if _, err := h4.svc.Invoke(ctx, "com.example.method", []byte("h"), false); err == nil {
		t.Fatal("expected method denial")
	}
}

func TestKVIsolationBetweenPlugins(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, nil)
	wasm := readFixture(t, "hostcall")
	perms := map[string]any{"kv": map[string]any{"namespaces": []string{"state"}}}
	h.install(t, "com.example.a", "1.0.0", wasm, perms, nil)
	h.install(t, "com.example.b", "1.0.0", wasm, perms, nil)
	if _, err := h.svc.Invoke(ctx, "com.example.a", []byte("s"), false); err != nil {
		t.Fatal(err)
	}
	out, err := h.svc.Invoke(ctx, "com.example.b", []byte("g"), false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"found":false`) {
		t.Fatalf("plugin B should not see plugin A kv: %s", out)
	}
	out, err = h.svc.Invoke(ctx, "com.example.a", []byte("g"), false)
	if err != nil || !strings.Contains(string(out), `"found":true`) {
		t.Fatalf("plugin A kv = %s err=%v", out, err)
	}
}

func TestUpgradeRollbackUninstallAndDataRetention(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, nil)
	echo := readFixture(t, "echo")
	host := readFixture(t, "hostcall")
	// v1 with kv permission to create data.
	h.install(t, "com.example.life", "1.0.0", host, map[string]any{"kv": map[string]any{"namespaces": []string{"state"}}}, nil)
	if _, err := h.svc.Invoke(ctx, "com.example.life", []byte("s"), false); err != nil {
		t.Fatal(err)
	}
	// Upload v2 pending, plugin remains active on v1.
	manifest2 := h.manifest("com.example.life", "2.0.0", echo, nil)
	pkg2 := h.packageBytes(t, manifest2, echo, nil, nil)
	view, err := h.svc.InstallPackage(ctx, "v2.mcwasm", pkg2, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if view.PendingVersion == nil || *view.PendingVersion != "2.0.0" || view.Version != "1.0.0" {
		t.Fatalf("pending upgrade view = %+v", view)
	}
	if _, err := h.svc.Invoke(ctx, "com.example.life", []byte("g"), false); err != nil {
		t.Fatalf("old version should still work while v2 pending: %v", err)
	}
	view, err = h.svc.Approve(ctx, "com.example.life", nil)
	if err != nil {
		t.Fatal(err)
	}
	if view.Version != "2.0.0" || view.PendingVersion != nil {
		t.Fatalf("view after upgrade = %+v", view)
	}
	out, err := h.svc.Invoke(ctx, "com.example.life", []byte(`{"x":1}`), false)
	if err != nil || string(out) != `{"ok":true}` {
		t.Fatalf("v2 invoke = %s err=%v", out, err)
	}
	// Rollback to v1.
	view, err = h.svc.Rollback(ctx, "com.example.life")
	if err != nil {
		t.Fatal(err)
	}
	if view.Version != "1.0.0" {
		t.Fatalf("view after rollback = %+v", view)
	}
	if _, err := h.svc.Invoke(ctx, "com.example.life", []byte("g"), false); err != nil {
		t.Fatalf("v1 after rollback: %v", err)
	}
	// Rollback again has no previous version.
	if _, err := h.svc.Rollback(ctx, "com.example.life"); err == nil {
		t.Fatal("expected no rollback error")
	}
	// Uninstall without purge keeps KV/settings rows.
	if err := h.svc.Uninstall(ctx, "com.example.life", false); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Get(ctx, "com.example.life"); err == nil {
		t.Fatal("plugin should be gone")
	}
	var kvRows int
	_ = h.db.SQL.QueryRow(`SELECT COUNT(*) FROM wasm_plugin_kv WHERE plugin_id = 'com.example.life'`).Scan(&kvRows)
	if kvRows != 1 {
		t.Fatalf("kv rows after keep uninstall = %d", kvRows)
	}
	// Reinstall and purge removes data.
	h.install(t, "com.example.life", "1.0.0", echo, nil, nil)
	if err := h.svc.Uninstall(ctx, "com.example.life", true); err != nil {
		t.Fatal(err)
	}
	_ = h.db.SQL.QueryRow(`SELECT COUNT(*) FROM wasm_plugin_kv WHERE plugin_id = 'com.example.life'`).Scan(&kvRows)
	if kvRows != 0 {
		t.Fatalf("kv rows after purge = %d", kvRows)
	}
}

func TestEventTimeoutDeadLetter(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, func(o *Options) { o.Runtime.EventTimeout = 60 * time.Millisecond })
	loop := readFixture(t, "loop")
	perms := map[string]any{"push": map[string]any{"events": []string{"media.arrived"}}}
	h.install(t, "com.example.loopdl", "1.0.0", loop, perms, nil)
	if _, err := h.svc.events.Emit(ctx, events.EmitArg{Name: "media.arrived", Payload: map[string]any{"go": true}}); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := h.svc.ProcessEventsOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("timeout delivery took %v", elapsed)
	}
	letters, err := h.svc.DeadLetters(ctx, "com.example.loopdl")
	if err != nil || len(letters) != 1 {
		t.Fatalf("dead letters = %+v err=%v", letters, err)
	}
	if letters[0].Attempts != 3 || letters[0].ResolvedAt != nil || !strings.Contains(letters[0].Error, "timeout") {
		t.Fatalf("timeout dead letter = %+v", letters[0])
	}
}

func TestDeadLetterAndReplay(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, nil)
	fail := readFixture(t, "handle_fail")
	perms := map[string]any{"push": map[string]any{"events": []string{"media.arrived"}}}
	h.install(t, "com.example.fail", "1.0.0", fail, perms, nil)
	if _, err := h.svc.events.Emit(ctx, events.EmitArg{Name: "media.arrived", Payload: map[string]any{"x": 1}}); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.ProcessEventsOnce(ctx); err != nil {
		t.Fatal(err)
	}
	letters, err := h.svc.DeadLetters(ctx, "com.example.fail")
	if err != nil || len(letters) != 1 {
		t.Fatalf("dead letters = %+v err=%v", letters, err)
	}
	if letters[0].EventName != "media.arrived" || letters[0].ResolvedAt != nil || letters[0].Attempts != 3 {
		t.Fatalf("dead letter = %+v", letters[0])
	}
	if err := h.svc.ReplayDeadLetter(ctx, "com.example.fail", letters[0].ID); err == nil {
		t.Fatal("expected replay to fail for failing plugin")
	}
	letters, _ = h.svc.DeadLetters(ctx, "com.example.fail")
	if letters[0].ResolvedAt != nil {
		t.Fatal("failed replay must stay unresolved")
	}

	// Successful replay with echo plugin.
	echo := readFixture(t, "echo")
	h.install(t, "com.example.ok", "1.0.0", echo, perms, nil)
	ev, err := h.svc.events.Emit(ctx, events.EmitArg{Name: "media.arrived", Payload: map[string]any{"x": 2}})
	if err != nil {
		t.Fatal(err)
	}
	// Insert a dead letter for the echo plugin referencing that event.
	res, err := h.db.SQL.Exec(`INSERT INTO wasm_plugin_dead_letter (plugin_id, event_seq, event_id, event_name, error, attempts, created_at) VALUES (?,?,?,?,?,?,?)`,
		"com.example.ok", ev.Seq, ev.ID, ev.Name, "previous failure", 3, "2026-01-01 00:00:00.000000")
	if err != nil {
		t.Fatal(err)
	}
	letterID, _ := res.LastInsertId()
	if err := h.svc.ReplayDeadLetter(ctx, "com.example.ok", letterID); err != nil {
		t.Fatalf("replay: %v", err)
	}
	letters, _ = h.svc.DeadLetters(ctx, "com.example.ok")
	if len(letters) != 1 || letters[0].ResolvedAt == nil || *letters[0].Resolution != "replayed" {
		t.Fatalf("resolved dead letter = %+v", letters)
	}
}
