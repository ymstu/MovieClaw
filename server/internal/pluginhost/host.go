package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/tetratelabs/wazero/api"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	hostCallDenied      = -1
	hostCallBadRequest  = -2
	hostCallNotFound    = -3
	hostCallTooLarge    = -4
	hostCallInternal    = -5
	maxHostRequestBytes = 1 << 20
	maxHTTPResponseBody = 256 << 10
	maxKVValueBytes     = 64 << 10
	maxKVPluginBytes    = 1 << 20
)

func (rm *runtimeManager) instantiateHostModule(ctx context.Context) error {
	builder := rm.rt.NewHostModuleBuilder("mc")
	exports := []struct {
		name string
		op   string
	}{
		{"http.request", "http.request"},
		{"kv.get", "kv.get"},
		{"kv.set", "kv.set"},
		{"kv.delete", "kv.delete"},
		{"kv.list", "kv.list"},
		{"settings.get", "settings.get"},
		{"settings.set", "settings.set"},
		{"secret.get", "secret.get"},
		{"schedule.set", "schedule.set"},
		{"events.subscribe", "events.subscribe"},
		{"downloader.register", "downloader.register"},
		{"log", "log"},
	}
	for _, e := range exports {
		op := e.op
		builder = builder.NewFunctionBuilder().
			WithFunc(func(ctx context.Context, mod api.Module, reqPtr, reqLen, outPtr, outLen uint32) int32 {
				inst := rm.lookupInstance(mod)
				if inst == nil {
					return hostCallInternal
				}
				return rm.handleHostCall(ctx, inst, op, reqPtr, reqLen, outPtr, outLen)
			}).
			Export(e.name)
	}
	_, err := builder.Instantiate(ctx)
	return err
}

func (rm *runtimeManager) handleHostCall(ctx context.Context, inst *pluginInstance, op string, reqPtr, reqLen, outPtr, outLen uint32) int32 {
	mod := inst.mod
	if reqLen > maxHostRequestBytes {
		return writeHostResponse(mod, outPtr, outLen, map[string]any{"error": "request too large"}, hostCallTooLarge)
	}
	var req []byte
	if reqLen > 0 {
		out, ok := mod.Memory().Read(reqPtr, reqLen)
		if !ok {
			return hostCallBadRequest
		}
		req = append([]byte(nil), out...)
	}
	resp, code := rm.svc.hostCall(ctx, inst, op, req)
	if resp == nil {
		resp = map[string]any{"error": hostCodeMessage(code)}
	}
	return writeHostResponse(mod, outPtr, outLen, resp, code)
}

func hostCodeMessage(code int32) string {
	switch code {
	case hostCallDenied:
		return "permission denied"
	case hostCallBadRequest:
		return "bad request"
	case hostCallNotFound:
		return "not found"
	case hostCallTooLarge:
		return "response too large"
	default:
		return "host error"
	}
}

func writeHostResponse(mod api.Module, outPtr, outLen uint32, payload map[string]any, code int32) int32 {
	raw, err := json.Marshal(payload)
	if err != nil {
		return hostCallInternal
	}
	if uint32(len(raw)) > outLen {
		small, _ := json.Marshal(map[string]any{"error": "output buffer too small"})
		if uint32(len(small)) <= outLen {
			_ = mod.Memory().Write(outPtr, small)
		}
		return hostCallTooLarge
	}
	if outLen == 0 || !mod.Memory().Write(outPtr, raw) {
		return hostCallTooLarge
	}
	if code < 0 {
		return code
	}
	return int32(len(raw))
}

func (svc *Service) hostCall(ctx context.Context, inst *pluginInstance, op string, req []byte) (map[string]any, int32) {
	rt := inst.rt
	switch op {
	case "http.request":
		if !rt.approved["http"] {
			svc.audit(ctx, rt.pluginID, "http.denied", map[string]any{"reason": "permission not approved"})
			return nil, hostCallDenied
		}
		return svc.hostHTTP(ctx, inst, req)
	case "kv.get", "kv.set", "kv.delete", "kv.list":
		if !rt.approved["kv"] {
			svc.audit(ctx, rt.pluginID, "kv.denied", map[string]any{"reason": "permission not approved"})
			return nil, hostCallDenied
		}
		return svc.hostKV(ctx, inst, op, req)
	case "settings.get", "settings.set", "secret.get":
		if !rt.approved["settings"] {
			svc.audit(ctx, rt.pluginID, op+".denied", map[string]any{"reason": "permission not approved"})
			return nil, hostCallDenied
		}
		return svc.hostSettings(ctx, inst, op, req)
	case "schedule.set":
		if !rt.approved["schedule"] {
			svc.audit(ctx, rt.pluginID, "schedule.denied", map[string]any{"reason": "permission not approved"})
			return nil, hostCallDenied
		}
		return svc.hostSchedule(ctx, inst, req)
	case "events.subscribe":
		if !rt.approved["push"] {
			svc.audit(ctx, rt.pluginID, "events.denied", map[string]any{"reason": "permission not approved"})
			return nil, hostCallDenied
		}
		return svc.hostEventsSubscribe(ctx, inst, req)
	case "downloader.register":
		if !rt.approved["downloader"] {
			svc.audit(ctx, rt.pluginID, "downloader.denied", map[string]any{"reason": "permission not approved"})
			return nil, hostCallDenied
		}
		return svc.hostDownloader(ctx, inst, req)
	case "log":
		return svc.hostLog(ctx, inst, req)
	default:
		return nil, hostCallBadRequest
	}
}

func (svc *Service) hostHTTP(ctx context.Context, inst *pluginInstance, req []byte) (map[string]any, int32) {
	var body struct {
		Method  string            `json:"method"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	}
	if err := json.Unmarshal(req, &body); err != nil {
		return nil, hostCallBadRequest
	}
	perm := inst.rt.manifest.Permissions.HTTP
	method := strings.ToUpper(strings.TrimSpace(body.Method))
	if method == "" {
		method = http.MethodGet
	}
	if !httpMethodSet[method] || !containsFold(perm.Methods, method) {
		svc.audit(ctx, inst.rt.pluginID, "http.denied", map[string]any{"method": method, "reason": "method not declared"})
		return nil, hostCallDenied
	}
	u, err := url.Parse(strings.TrimSpace(body.URL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, hostCallBadRequest
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		svc.audit(ctx, inst.rt.pluginID, "http.denied", map[string]any{"url": u.Redacted(), "reason": "scheme"})
		return nil, hostCallDenied
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	allowed := false
	for _, d := range perm.Domains {
		if strings.EqualFold(strings.TrimSuffix(d, "."), host) {
			allowed = true
			break
		}
	}
	if !allowed {
		svc.audit(ctx, inst.rt.pluginID, "http.denied", map[string]any{"host": host, "reason": "domain not declared"})
		return nil, hostCallDenied
	}
	if err := svc.checkHTTPSSRF(ctx, host); err != nil {
		svc.audit(ctx, inst.rt.pluginID, "http.denied", map[string]any{"host": host, "reason": "ssrf: " + err.Error()})
		return nil, hostCallDenied
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, u.String(), strings.NewReader(body.Body))
	if err != nil {
		return nil, hostCallBadRequest
	}
	for k, v := range body.Headers {
		if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Content-Length") {
			continue
		}
		httpReq.Header.Set(k, v)
	}
	client := svc.httpClient
	if client == nil {
		client = defaultPluginHTTPClient()
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		svc.audit(ctx, inst.rt.pluginID, "http.request", map[string]any{"host": host, "method": method, "error": truncate(err.Error(), 200)})
		return map[string]any{"error": "request failed"}, hostCallBadRequest
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPResponseBody+1))
	if err != nil {
		return map[string]any{"error": "read failed"}, hostCallBadRequest
	}
	if len(raw) > maxHTTPResponseBody {
		return map[string]any{"error": "response too large"}, hostCallTooLarge
	}
	headers := map[string]string{}
	for k, vals := range resp.Header {
		headers[k] = strings.Join(vals, ", ")
	}
	svc.audit(ctx, inst.rt.pluginID, "http.request", map[string]any{"host": host, "method": method, "status": resp.StatusCode})
	return map[string]any{"status": resp.StatusCode, "headers": headers, "body": string(raw)}, 0
}

func defaultPluginHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (svc *Service) checkHTTPSSRF(ctx context.Context, host string) error {
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return fmt.Errorf("non-public address")
		}
		return nil
	}
	lookup := svc.lookupIP
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]net.IP, error) {
			addrs, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			return addrs, nil
		}
	}
	ips, err := lookup(ctx, host)
	if err != nil {
		return err
	}
	if len(ips) == 0 {
		return fmt.Errorf("no addresses")
	}
	for _, ip := range ips {
		if !isPublicIP(ip) {
			return fmt.Errorf("non-public address")
		}
	}
	return nil
}

func isPublicIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	// Carrier-grade NAT and documentation/benchmark ranges are not routable
	// public destinations.
	for _, p := range nonPublicPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("2001:db8::/32"),
}

func containsFold(list []string, value string) bool {
	for _, item := range list {
		if strings.EqualFold(item, value) {
			return true
		}
	}
	return false
}

func (svc *Service) hostKV(ctx context.Context, inst *pluginInstance, op string, req []byte) (map[string]any, int32) {
	perm := inst.rt.manifest.Permissions.KV
	var body struct {
		Namespace string `json:"namespace"`
		Key       string `json:"key"`
		Value     string `json:"value"`
		Prefix    string `json:"prefix"`
		Limit     int    `json:"limit"`
	}
	if err := json.Unmarshal(req, &body); err != nil {
		return nil, hostCallBadRequest
	}
	allowed := false
	for _, ns := range perm.Namespaces {
		if ns == body.Namespace {
			allowed = true
			break
		}
	}
	if !allowed {
		svc.audit(ctx, inst.rt.pluginID, "kv.denied", map[string]any{"namespace": body.Namespace, "reason": "namespace not declared"})
		return nil, hostCallDenied
	}
	pluginID := inst.rt.pluginID
	now := settings.FormatDBTime(time.Now().UTC())
	switch op {
	case "kv.get":
		if !validKVKey(body.Key) {
			return nil, hostCallBadRequest
		}
		var value string
		err := svc.db.SQL.QueryRowContext(ctx,
			`SELECT value FROM wasm_plugin_kv WHERE plugin_id = ? AND namespace = ? AND "key" = ?`,
			pluginID, body.Namespace, body.Key).Scan(&value)
		if err != nil {
			if isNoRows(err) {
				return map[string]any{"found": false, "value": ""}, 0
			}
			return nil, hostCallInternal
		}
		return map[string]any{"found": true, "value": value}, 0
	case "kv.set":
		if !validKVKey(body.Key) || len(body.Value) > maxKVValueBytes {
			return nil, hostCallBadRequest
		}
		var used int64
		_ = svc.db.SQL.QueryRowContext(ctx,
			`SELECT COALESCE(SUM(LENGTH(value)), 0) FROM wasm_plugin_kv WHERE plugin_id = ? AND namespace = ? AND "key" != ?`,
			pluginID, body.Namespace, body.Key).Scan(&used)
		if used+int64(len(body.Value)) > maxKVPluginBytes {
			return nil, hostCallTooLarge
		}
		_, err := svc.db.SQL.ExecContext(ctx,
			`INSERT INTO wasm_plugin_kv (plugin_id, namespace, "key", value, updated_at) VALUES (?,?,?,?,?)
			 ON CONFLICT(plugin_id, namespace, "key") DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			pluginID, body.Namespace, body.Key, body.Value, now)
		if err != nil {
			return nil, hostCallInternal
		}
		return map[string]any{"ok": true}, 0
	case "kv.delete":
		if !validKVKey(body.Key) {
			return nil, hostCallBadRequest
		}
		_, _ = svc.db.SQL.ExecContext(ctx,
			`DELETE FROM wasm_plugin_kv WHERE plugin_id = ? AND namespace = ? AND "key" = ?`, pluginID, body.Namespace, body.Key)
		return map[string]any{"ok": true}, 0
	case "kv.list":
		limit := body.Limit
		if limit <= 0 || limit > 100 {
			limit = 100
		}
		rows, err := svc.db.SQL.QueryContext(ctx,
			`SELECT "key", value FROM wasm_plugin_kv WHERE plugin_id = ? AND namespace = ? AND "key" LIKE ? ESCAPE '\' ORDER BY "key" LIMIT ?`,
			pluginID, body.Namespace, escapeLike(body.Prefix)+"%", limit)
		if err != nil {
			return nil, hostCallInternal
		}
		defer func() { _ = rows.Close() }()
		items := []map[string]any{}
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				return nil, hostCallInternal
			}
			items = append(items, map[string]any{"key": k, "value": v})
		}
		return map[string]any{"items": items}, 0
	}
	return nil, hostCallBadRequest
}

func validKVKey(key string) bool {
	return key != "" && len(key) <= 256 && !strings.ContainsRune(key, 0)
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func (svc *Service) hostSettings(ctx context.Context, inst *pluginInstance, op string, req []byte) (map[string]any, int32) {
	pluginID := inst.rt.pluginID
	manifest := inst.rt.manifest
	switch op {
	case "settings.get":
		values, err := svc.settingsValues(ctx, pluginID, manifest, false)
		if err != nil {
			return nil, hostCallInternal
		}
		var body struct {
			Key string `json:"key"`
		}
		_ = json.Unmarshal(req, &body)
		if body.Key != "" {
			f := manifest.SettingsFieldByKey(body.Key)
			if f == nil {
				return nil, hostCallNotFound
			}
			if f.Secret {
				return map[string]any{"key": body.Key, "set": values[body.Key] != nil}, 0
			}
			return map[string]any{"key": body.Key, "value": values[body.Key]}, 0
		}
		out := map[string]any{}
		for k, v := range values {
			if f := manifest.SettingsFieldByKey(k); f != nil && f.Secret {
				out[k] = nil
			} else {
				out[k] = v
			}
		}
		return map[string]any{"values": out}, 0
	case "secret.get":
		var body struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(req, &body); err != nil {
			return nil, hostCallBadRequest
		}
		f := manifest.SettingsFieldByKey(body.Key)
		if f == nil || !f.Secret {
			return nil, hostCallNotFound
		}
		plain, err := svc.secretSettingValue(ctx, pluginID, manifest, body.Key)
		if err != nil {
			return nil, hostCallInternal
		}
		return map[string]any{"key": body.Key, "value": plain, "set": plain != ""}, 0
	case "settings.set":
		var body struct {
			Key   string `json:"key"`
			Value any    `json:"value"`
		}
		dec := json.NewDecoder(bytes.NewReader(req))
		dec.UseNumber()
		if err := dec.Decode(&body); err != nil {
			return nil, hostCallBadRequest
		}
		f := manifest.SettingsFieldByKey(body.Key)
		if f == nil {
			return nil, hostCallNotFound
		}
		value := normalizeSettingValue(body.Value)
		if !settingsValueMatches(*f, value) {
			return nil, hostCallBadRequest
		}
		if err := svc.setSettingValue(ctx, pluginID, *f, value); err != nil {
			return nil, hostCallInternal
		}
		svc.audit(ctx, pluginID, "settings.set", map[string]any{"key": body.Key, "secret": f.Secret})
		return map[string]any{"ok": true}, 0
	}
	return nil, hostCallBadRequest
}

func normalizeSettingValue(v any) any {
	if n, ok := v.(json.Number); ok {
		if f, err := n.Float64(); err == nil {
			return f
		}
	}
	return v
}

func (svc *Service) hostSchedule(ctx context.Context, inst *pluginInstance, req []byte) (map[string]any, int32) {
	var body struct {
		Cron string `json:"cron"`
	}
	if err := json.Unmarshal(req, &body); err != nil {
		return nil, hostCallBadRequest
	}
	expr := strings.TrimSpace(body.Cron)
	declared := false
	if inst.rt.manifest.Permissions.Schedule != nil {
		for _, c := range inst.rt.manifest.Permissions.Schedule.Cron {
			if strings.TrimSpace(c) == expr {
				declared = true
				break
			}
		}
	}
	if !declared {
		svc.audit(ctx, inst.rt.pluginID, "schedule.denied", map[string]any{"cron": expr, "reason": "cron not declared"})
		return nil, hostCallDenied
	}
	if _, err := cron.ParseStandard(expr); err != nil {
		return nil, hostCallBadRequest
	}
	if err := svc.upsertPluginSchedule(ctx, inst.rt.pluginID, expr, true); err != nil {
		return nil, hostCallInternal
	}
	svc.audit(ctx, inst.rt.pluginID, "schedule.set", map[string]any{"cron": expr})
	return map[string]any{"ok": true}, 0
}

func (svc *Service) hostEventsSubscribe(ctx context.Context, inst *pluginInstance, req []byte) (map[string]any, int32) {
	var body struct {
		Events []string `json:"events"`
	}
	if err := json.Unmarshal(req, &body); err != nil {
		return nil, hostCallBadRequest
	}
	declared := map[string]bool{}
	if inst.rt.manifest.Permissions.Push != nil {
		for _, ev := range inst.rt.manifest.Permissions.Push.Events {
			declared[ev] = true
		}
	}
	for _, ev := range body.Events {
		if !declared[ev] {
			svc.audit(ctx, inst.rt.pluginID, "events.denied", map[string]any{"event": ev, "reason": "event not declared"})
			return nil, hostCallDenied
		}
	}
	if err := svc.events.RegisterConsumer(ctx, consumerID(inst.rt.pluginID), "", body.Events); err != nil {
		return nil, hostCallInternal
	}
	svc.audit(ctx, inst.rt.pluginID, "events.subscribe", map[string]any{"events": body.Events})
	return map[string]any{"ok": true}, 0
}

func (svc *Service) hostDownloader(ctx context.Context, inst *pluginInstance, req []byte) (map[string]any, int32) {
	var body struct {
		Drivers []string `json:"drivers"`
	}
	if err := json.Unmarshal(req, &body); err != nil {
		return nil, hostCallBadRequest
	}
	declared := map[string]bool{}
	if inst.rt.manifest.Permissions.Downloader != nil {
		for _, d := range inst.rt.manifest.Permissions.Downloader.Drivers {
			declared[d] = true
		}
	}
	for _, d := range body.Drivers {
		if !declared[d] {
			svc.audit(ctx, inst.rt.pluginID, "downloader.denied", map[string]any{"driver": d, "reason": "driver not declared"})
			return nil, hostCallDenied
		}
	}
	svc.audit(ctx, inst.rt.pluginID, "downloader.register", map[string]any{"drivers": body.Drivers})
	return map[string]any{"ok": true, "drivers": body.Drivers}, 0
}

func (svc *Service) hostLog(ctx context.Context, inst *pluginInstance, req []byte) (map[string]any, int32) {
	var body struct {
		Level   string         `json:"level"`
		Message string         `json:"message"`
		Fields  map[string]any `json:"fields"`
	}
	if err := json.Unmarshal(req, &body); err != nil {
		return nil, hostCallBadRequest
	}
	level := strings.ToLower(strings.TrimSpace(body.Level))
	if level == "" {
		level = "info"
	}
	switch level {
	case "debug", "info", "warn", "error":
	default:
		level = "info"
	}
	msg := redactText(body.Message, inst)
	fields := map[string]any{}
	for k, v := range body.Fields {
		if isSensitiveKey(k) {
			fields[k] = "***"
		} else {
			fields[k] = redactValue(v, inst)
		}
	}
	raw, _ := json.Marshal(fields)
	_, _ = svc.db.SQL.ExecContext(ctx,
		`INSERT INTO wasm_plugin_log (plugin_id, level, message, fields_json, created_at) VALUES (?,?,?,?,?)`,
		inst.rt.pluginID, level, truncate(msg, 4096), string(raw), settings.FormatDBTime(time.Now().UTC()))
	return map[string]any{"ok": true}, 0
}

func isSensitiveKey(key string) bool {
	k := strings.ToLower(key)
	for _, needle := range []string{"token", "secret", "password", "passwd", "cookie", "authorization", "apikey", "api_key"} {
		if strings.Contains(k, needle) {
			return true
		}
	}
	return false
}

func (inst *pluginInstance) secretValues(ctx context.Context) []string {
	var out []string
	if inst.rt.manifest.Permissions.Settings == nil {
		return out
	}
	for _, f := range inst.rt.manifest.Permissions.Settings.Fields {
		if !f.Secret {
			continue
		}
		if v, err := inst.rt.svc.secretSettingValue(ctx, inst.rt.pluginID, inst.rt.manifest, f.Key); err == nil && v != "" {
			out = append(out, v)
		}
	}
	return out
}

func redactText(s string, inst *pluginInstance) string {
	for _, secret := range inst.secretValues(context.Background()) {
		if len(secret) >= 4 {
			s = strings.ReplaceAll(s, secret, "***")
		}
	}
	return s
}

func redactValue(v any, inst *pluginInstance) any {
	switch x := v.(type) {
	case string:
		return redactText(x, inst)
	case map[string]any:
		out := map[string]any{}
		for k, vv := range x {
			if isSensitiveKey(k) {
				out[k] = "***"
			} else {
				out[k] = redactValue(vv, inst)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, vv := range x {
			out[i] = redactValue(vv, inst)
		}
		return out
	}
	return v
}

func (svc *Service) secretSettingValue(ctx context.Context, pluginID string, manifest Manifest, key string) (string, error) {
	var raw string
	var encrypted int
	err := svc.db.SQL.QueryRowContext(ctx,
		`SELECT value_json, encrypted FROM wasm_plugin_setting WHERE plugin_id = ? AND "key" = ?`, pluginID, key).Scan(&raw, &encrypted)
	if err != nil {
		if isNoRows(err) {
			if f := manifest.SettingsFieldByKey(key); f != nil {
				if s, ok := f.Default.(string); ok {
					return s, nil
				}
			}
			return "", nil
		}
		return "", err
	}
	var value string
	_ = json.Unmarshal([]byte(raw), &value)
	if encrypted == 1 && cryptox.IsEncrypted(value) {
		return svc.box.Decrypt(value)
	}
	return value, nil
}

// mapPluginError converts a package/runtime error into an API error.
func mapPluginError(err error) error {
	if err == nil {
		return nil
	}
	var appErr *apperr.Error
	if errorsAs(err, &appErr) {
		return err
	}
	return apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": truncate(err.Error(), 200)})
}
