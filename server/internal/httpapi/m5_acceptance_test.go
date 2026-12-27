package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/contracts"
	"github.com/movieclaw/movieclaw/server/internal/events"
)

type m5SpecOperation struct {
	Method string
	Path   string
}

func m5SpecOperations(t *testing.T) map[string]m5SpecOperation {
	t.Helper()
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(contracts.OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	methods := map[string]string{"get": "GET", "post": "POST", "put": "PUT", "patch": "PATCH", "delete": "DELETE"}
	out := map[string]m5SpecOperation{}
	for path, item := range spec.Paths {
		for method, raw := range item {
			upper := methods[method]
			if upper == "" {
				continue
			}
			var op struct {
				OperationID string `json:"operationId"`
			}
			if err := json.Unmarshal(raw, &op); err != nil {
				t.Fatal(err)
			}
			out[op.OperationID] = m5SpecOperation{Method: upper, Path: path}
		}
	}
	return out
}

func m5RouteMounted(mounted map[string]bool, method, path string) bool {
	for route := range mounted {
		parts := strings.SplitN(route, " ", 2)
		if len(parts) == 2 && parts[0] == method && contractRouteMatches(parts[1], path) {
			return true
		}
	}
	return false
}

func isRemovedM5Operation(op string) bool {
	return strings.HasPrefix(op, "llm.") || strings.HasPrefix(op, "mcp.") ||
		strings.HasPrefix(op, "channels.") || strings.HasPrefix(op, "session.") || op == "skills.list"
}

func TestM5MainlineContractAndRemovedAllowlist(t *testing.T) {
	app := newAcceptanceTestApp(t)
	mounted := map[string]bool{}
	if err := chi.Walk(app.Router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		mounted[method+" "+route] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ops := m5SpecOperations(t)

	mainline := []string{
		"webhook.show", "webhook.set", "webhook.deliveries", "webhook.rotate-secret", "webhook.test",
		"channels.im.push.config.get", "channels.im.push.config.update",
	}
	mainlineSet := map[string]bool{}
	for _, id := range mainline {
		mainlineSet[id] = true
		op, ok := ops[id]
		if !ok {
			t.Fatalf("mainline operation %s missing from frozen spec", id)
		}
		if expectedUnmountedOperations[id] {
			t.Errorf("mainline operation %s is still in expectedUnmountedOperations", id)
		}
		if !m5RouteMounted(mounted, op.Method, op.Path) {
			t.Errorf("mainline operation %s (%s %s) is not mounted", id, op.Method, op.Path)
		}
	}

	removed := map[string]bool{}
	for _, route := range contracts.RemovedRoutes {
		removed[route.OperationID] = true
	}
	removedCount := 0
	for id := range expectedUnmountedOperations {
		if mainlineSet[id] {
			t.Errorf("mainline operation %s should not be allowlisted", id)
		}
		if isRemovedM5Operation(id) && !mainlineSet[id] && !removed[id] {
			t.Errorf("removed M5 operation %s missing from contracts.RemovedRoutes", id)
		}
	}
	for id := range ops {
		if isRemovedM5Operation(id) && !mainlineSet[id] {
			if !removed[id] {
				t.Errorf("removed M5 operation %s missing from contracts.RemovedRoutes", id)
			}
			removedCount++
		}
	}
	if removedCount != 59 {
		t.Fatalf("removed M5 operations = %d, want 59", removedCount)
	}

	wasmRoutes := []string{
		"GET /api/v1/wasm-plugins",
		"GET /api/v1/wasm-plugins/{plugin_id}",
		"PUT /api/v1/wasm-plugins/{plugin_id}/enabled",
		"GET /api/v1/wasm-plugins/{plugin_id}/settings",
		"PUT /api/v1/wasm-plugins/{plugin_id}/settings",
		"POST /api/v1/wasm-plugins/{plugin_id}/settings/reset",
		"DELETE /api/v1/wasm-plugins/{plugin_id}/settings",
		"POST /api/v1/wasm-plugins/packages",
		"POST /api/v1/wasm-plugins/packages/{plugin_id}/approve",
		"DELETE /api/v1/wasm-plugins/{plugin_id}",
		"POST /api/v1/wasm-plugins/{plugin_id}/rollback",
		"GET /api/v1/wasm-plugins/{plugin_id}/logs",
		"GET /api/v1/wasm-plugins/{plugin_id}/dead-letters",
		"POST /api/v1/wasm-plugins/{plugin_id}/dead-letters/{letter_id}/replay",
		"GET /api/v1/wasm-plugins/{plugin_id}/web",
		"GET /api/v1/wasm-plugins/{plugin_id}/web/*",
	}
	for _, route := range wasmRoutes {
		if !mounted[route] {
			t.Errorf("wasm plugin route not mounted: %s", route)
		}
	}

	admin := adminCookies(t, app)
	for _, target := range []string{
		"/api/v1/app/plugins",
		"/api/v1/app/plugins/packages",
		"/api/v1/app/plugins/callbacks",
		"/api/v1/plugins/foo/web",
		"/api/v1/plugins/foo/web/index.html",
		"/api/v1/ui/apps",
	} {
		rec := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if rec.Code != http.StatusNotFound || strings.TrimSpace(rec.Body.String()) != `{"detail":"Not Found"}` {
			t.Errorf("legacy route %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}
}

func TestM5MainlineE2EWebhookPushAndWasmIsolation(t *testing.T) {
	key := newM5WasmKey(t)
	t.Setenv("UPDATE_MANIFEST_PUBKEY", key.pub)
	pushResetRuntime()
	pushResetTestThrottle()
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	// Webhook: fake upstream receives the signed test envelope after a secret rotation.
	receiver, webhookSrv := newFakeWebhookServer(t)
	view := saveWebhookPayload(t, app, admin, map[string]any{
		"enabled": true,
		"endpoints": []any{map[string]any{
			"name": "Mainline", "url": webhookSrv.URL + "/hook", "format": "movieclaw",
			"events": []string{"playback.started"}, "headers": map[string]string{"X-Mainline": "1"},
		}},
	})
	endpointID := firstWebhookEndpoint(t, view)["id"].(string)
	rotate := doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+endpointID+"/rotate-secret", "", nil, admin...)
	if rotate.Code != http.StatusOK {
		t.Fatalf("webhook rotate status=%d body=%s", rotate.Code, rotate.Body.String())
	}
	secret, _ := dataMap(t, rotate)["secret"].(string)
	if !strings.HasPrefix(secret, "mcwh_") {
		t.Fatalf("rotated webhook secret=%q", secret)
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/webhook/endpoints/"+endpointID+"/test", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("webhook test status=%d body=%s", rec.Code, rec.Body.String())
	}
	result := dataMap(t, rec)
	if result["ok"] != true || result["event"] != "webhook.test" || result["status_code"] != float64(http.StatusOK) {
		t.Fatalf("webhook test result=%v", result)
	}
	if receiver.count() != 1 {
		t.Fatalf("webhook receiver count=%d", receiver.count())
	}
	got := receiver.last()
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(got.Body)
	if want := "sha256=" + hex.EncodeToString(mac.Sum(nil)); got.Header.Get("X-Movieclaw-Signature") != want {
		t.Fatalf("webhook signature=%q want=%q", got.Header.Get("X-Movieclaw-Signature"), want)
	}
	if got.Header.Get("X-Movieclaw-Event") != "webhook.test" || got.Header.Get("X-Mainline") != "1" {
		t.Fatalf("webhook headers=%v", got.Header)
	}
	var envelope map[string]any
	if err := json.Unmarshal(got.Body, &envelope); err != nil {
		t.Fatalf("webhook body %q: %v", got.Body, err)
	}
	if envelope["id"] != result["event_id"] || envelope["type"] != "webhook.test" {
		t.Fatalf("webhook envelope=%v", envelope)
	}
	deliveries := doRequest(t, app, http.MethodGet, "/api/v1/webhook/endpoints/"+endpointID+"/deliveries", "", nil, admin...)
	if deliveries.Code != http.StatusOK {
		t.Fatalf("webhook deliveries status=%d body=%s", deliveries.Code, deliveries.Body.String())
	}
	if records, _ := decodeJSON(t, deliveries)["data"].([]any); len(records) != 1 {
		t.Fatalf("webhook delivery records=%v", records)
	}

	// Push: legacy push config round-trips and a test push reaches the fake relay.
	relay := newM5FakePushRelay(t, "mcpush_mainline_token", func(messages []map[string]any) (int, any) {
		return http.StatusOK, map[string]any{"results": m5OKResults(messages)}
	})
	createM5PushRelay(t, app, admin, relay.URL(), "mcpush_mainline_token")
	put := doRequest(t, app, http.MethodPut, "/api/v1/channels/im/push-config", `{"push_dispatch":true,"push_imported":false}`, nil, admin...)
	if put.Code != http.StatusOK {
		t.Fatalf("push-config put status=%d body=%s", put.Code, put.Body.String())
	}
	cfg := doRequest(t, app, http.MethodGet, "/api/v1/channels/im/push-config", "", nil, admin...)
	if cfg.Code != http.StatusOK {
		t.Fatalf("push-config get status=%d body=%s", cfg.Code, cfg.Body.String())
	}
	if data := dataMap(t, cfg); data["push_dispatch"] != true || data["push_imported"] != false {
		t.Fatalf("push-config=%v", data)
	}
	var memberID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM member WHERE username = 'family'`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	device := registerM5AlertDevice(t, app, memberID, "Mainline iPhone", "m5-mainline-session", strings.Repeat("b2", 32))
	rec = doRequest(t, app, http.MethodPost, "/api/v1/push/me/test", "", bearerHeader(device.sessionToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("push test status=%d body=%s", rec.Code, rec.Body.String())
	}
	if view := dataMap(t, rec); view["sent"] != float64(1) {
		t.Fatalf("push test view=%v", view)
	}
	if relay.count() != 1 {
		t.Fatalf("push relay count=%d", relay.count())
	}
	if tokens := relay.tokensSeen(); len(tokens) != 1 || tokens[0] != device.pushToken {
		t.Fatalf("push relay tokens=%v", tokens)
	}

	// WASM: two real test packages load and keep KV state isolated; a failing
	// plugin's dead-letter does not take down healthy plugin instances.
	host := m5WasmFixture(t, "hostcall")
	kvPerms := map[string]any{"kv": map[string]any{"namespaces": []string{"state"}}}
	for _, id := range []string{"com.example.a", "com.example.b"} {
		manifest := m5WasmManifest(id, "1.0.0", host, kvPerms)
		pkg := m5WasmPackage(t, key, manifest, host, nil)
		rec = m5WasmUpload(t, app, admin, id+".mcwasm", pkg, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("wasm upload %s status=%d body=%s", id, rec.Code, rec.Body.String())
		}
		rec = doRequest(t, app, http.MethodPost, "/api/v1/wasm-plugins/packages/"+id+"/approve", `{"permissions":["kv"]}`, nil, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("wasm approve %s status=%d body=%s", id, rec.Code, rec.Body.String())
		}
	}
	ctx := context.Background()
	if _, err := app.PluginHost.Invoke(ctx, "com.example.a", []byte("s"), false); err != nil {
		t.Fatalf("invoke a set: %v", err)
	}
	outB, err := app.PluginHost.Invoke(ctx, "com.example.b", []byte("g"), false)
	if err != nil {
		t.Fatalf("invoke b get: %v", err)
	}
	if !strings.Contains(string(outB), `"found":false`) {
		t.Fatalf("plugin B saw plugin A kv: %s", outB)
	}
	outA, err := app.PluginHost.Invoke(ctx, "com.example.a", []byte("g"), false)
	if err != nil || !strings.Contains(string(outA), `"found":true`) {
		t.Fatalf("plugin A kv = %s err=%v", outA, err)
	}

	failWasm := m5WasmFixture(t, "handle_fail")
	failManifest := m5WasmManifest("com.example.fail", "1.0.0", failWasm, map[string]any{
		"push": map[string]any{"events": []string{"media.arrived"}},
	})
	failPkg := m5WasmPackage(t, key, failManifest, failWasm, nil)
	rec = m5WasmUpload(t, app, admin, "fail.mcwasm", failPkg, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("fail upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/wasm-plugins/packages/com.example.fail/approve", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("fail approve status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := app.Events.Emit(ctx, events.EmitArg{Name: "media.arrived", Payload: map[string]any{"item": 1}}); err != nil {
		t.Fatal(err)
	}
	if err := app.PluginHost.ProcessEventsOnce(ctx); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/com.example.fail/dead-letters", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("dead letters status=%d body=%s", rec.Code, rec.Body.String())
	}
	if items := dataMap(t, rec)["items"].([]any); len(items) != 1 {
		t.Fatalf("dead letters=%v", items)
	}
	outA2, err := app.PluginHost.Invoke(ctx, "com.example.a", []byte("g"), false)
	if err != nil || !strings.Contains(string(outA2), `"found":true`) {
		t.Fatalf("healthy plugin A after fail isolation = %s err=%v", outA2, err)
	}
}
