package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
)

const (
	remoteTranscodeNamespace      = "playback.remote_transcode"
	workerLimitsNamespace         = "playback.worker_limits"
	defaultRemoteArtifactMaxBytes = 512 * 1024 * 1024
	remoteGrantSalt               = "movieclaw.playback.remote-worker.v1"
	remoteGrantTTLSeconds         = 12 * 3600
	workerWarnInterval            = 600 * time.Second
)

var artifactNameRe = regexp.MustCompile(`^(?:init\.mp4|(?:live|index)\.m3u8|seg\d{5}\.(?:m4s|ts))$`)
var segIndexRe = regexp.MustCompile(`^seg(\d{5})\.(?:m4s|ts)$`)

type remoteTranscodeSetting struct {
	Enabled          bool   `json:"enabled"`
	BaseURL          string `json:"base_url"`
	MaxArtifactBytes int    `json:"max_artifact_bytes"`
}

type remoteTranscodeRuntimeConfig struct {
	enabled          bool
	baseURL          string
	baseURLSource    string
	maxArtifactBytes int
}

func defaultRemoteTranscodeSetting() remoteTranscodeSetting {
	return remoteTranscodeSetting{MaxArtifactBytes: defaultRemoteArtifactMaxBytes}
}

func normalizeRemoteBaseURL(value string) string {
	return strings.TrimRight(strings.TrimSpace(value), "/")
}

func remoteIssueRefsFor(baseURL string) []map[string]any {
	issues := []map[string]any{}
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return issues
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" {
		issues = append(issues, map[string]any{
			"message_key": "errors.workers.urlSchemeRequired",
			"params":      map[string]any{"url": trimmed},
		})
		return issues
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		issues = append(issues, map[string]any{"message_key": "errors.workers.urlProtocolInvalid", "params": map[string]any{}})
		return issues
	}
	if parsed.User != nil {
		_, hasPass := parsed.User.Password()
		if parsed.User.Username() != "" || hasPass {
			issues = append(issues, map[string]any{"message_key": "errors.workers.urlCredentialsForbidden", "params": map[string]any{}})
			return issues
		}
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		issues = append(issues, map[string]any{"message_key": "errors.workers.urlComponentsForbidden", "params": map[string]any{}})
	}
	return issues
}

func runtimeFromRemoteSetting(setting remoteTranscodeSetting) remoteTranscodeRuntimeConfig {
	base := normalizeRemoteBaseURL(setting.BaseURL)
	source := "worker_connection"
	if base != "" {
		source = "remote_transcode_setting"
	}
	maxBytes := setting.MaxArtifactBytes
	if maxBytes <= 0 {
		maxBytes = defaultRemoteArtifactMaxBytes
	}
	if maxBytes > defaultRemoteArtifactMaxBytes {
		maxBytes = defaultRemoteArtifactMaxBytes
	}
	return remoteTranscodeRuntimeConfig{
		enabled: setting.Enabled, baseURL: base, baseURLSource: source, maxArtifactBytes: maxBytes,
	}
}

func (c remoteTranscodeRuntimeConfig) issueRefs() []map[string]any {
	return remoteIssueRefsFor(c.baseURL)
}

func (c remoteTranscodeRuntimeConfig) issueStrings() []string {
	refs := c.issueRefs()
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		out = append(out, fmt.Sprint(resolveStoredParam("zh-Hans", ref)))
	}
	return out
}

func (c remoteTranscodeRuntimeConfig) ready() bool {
	return c.enabled && len(c.issueRefs()) == 0
}

func (a *App) loadRemoteTranscodeConfig(ctx context.Context) (remoteTranscodeRuntimeConfig, error) {
	setting := defaultRemoteTranscodeSetting()
	raw, ok, err := a.Store.GetRaw(ctx, remoteTranscodeNamespace)
	if err != nil {
		return runtimeFromRemoteSetting(setting), err
	}
	if ok && strings.TrimSpace(raw) != "" {
		var stored remoteTranscodeSetting
		if err := json.Unmarshal([]byte(raw), &stored); err != nil {
			return runtimeFromRemoteSetting(setting), fmt.Errorf("decode remote transcode setting: %w", err)
		}
		setting = stored
		if setting.MaxArtifactBytes <= 0 {
			setting.MaxArtifactBytes = defaultRemoteArtifactMaxBytes
		}
	}
	return runtimeFromRemoteSetting(setting), nil
}

func (a *App) saveRemoteTranscodeSetting(ctx context.Context, setting remoteTranscodeSetting) error {
	raw, err := pyjson.Spaced(setting)
	if err != nil {
		return err
	}
	return a.Store.SetRaw(ctx, remoteTranscodeNamespace, string(raw))
}

type remoteTranscodeConfigView struct {
	Enabled          bool     `json:"enabled"`
	BaseURL          string   `json:"base_url"`
	BaseURLOverride  string   `json:"base_url_override"`
	BaseURLSource    string   `json:"base_url_source"`
	MaxArtifactBytes int      `json:"max_artifact_bytes"`
	Ready            bool     `json:"ready"`
	Issues           []string `json:"issues"`
}

func (a *App) buildRemoteTranscodeConfigView(ctx context.Context) (remoteTranscodeConfigView, remoteTranscodeRuntimeConfig, error) {
	setting := defaultRemoteTranscodeSetting()
	raw, ok, err := a.Store.GetRaw(ctx, remoteTranscodeNamespace)
	if err != nil {
		return remoteTranscodeConfigView{}, remoteTranscodeRuntimeConfig{}, err
	}
	if ok && strings.TrimSpace(raw) != "" {
		var stored remoteTranscodeSetting
		if err := json.Unmarshal([]byte(raw), &stored); err != nil {
			return remoteTranscodeConfigView{}, remoteTranscodeRuntimeConfig{}, fmt.Errorf("decode remote transcode setting: %w", err)
		}
		setting = stored
		if setting.MaxArtifactBytes <= 0 {
			setting.MaxArtifactBytes = defaultRemoteArtifactMaxBytes
		}
	}
	runtime := runtimeFromRemoteSetting(setting)
	normalized := normalizeRemoteBaseURL(setting.BaseURL)
	return remoteTranscodeConfigView{
		Enabled: setting.Enabled, BaseURL: runtime.baseURL, BaseURLOverride: normalized,
		BaseURLSource: runtime.baseURLSource, MaxArtifactBytes: runtime.maxArtifactBytes,
		Ready: runtime.ready(), Issues: runtime.issueStrings(),
	}, runtime, nil
}

func (a *App) registerM4TranscodeWorkerRoutes(r chi.Router) {
	r.Get("/api/v1/transcode-worker/config", a.handleTranscodeConfigGet)
	r.Put("/api/v1/transcode-worker/config", a.handleTranscodeConfigPut)
	r.Get("/api/v1/transcode-worker/status", a.handleTranscodeStatus)
	r.Put("/api/v1/transcode-worker/devices/{device_id}/config", a.handleTranscodeDeviceConfig)
	r.Get("/api/v1/transcode-worker/ws", a.handleTranscodeWorkerWS)
	r.Get("/api/v1/transcode-worker/sessions/{session_id}/source", a.handleTranscodeSource)
	r.Get("/api/v1/transcode-worker/sessions/{session_id}/source.ffconcat", a.handleTranscodeSourceFFConcat)
	r.Get("/api/v1/transcode-worker/sessions/{session_id}/clips/{index}", a.handleTranscodeClip)
	r.Get("/api/v1/transcode-worker/sessions/{session_id}/poster", a.handleTranscodePoster)
	r.Put("/api/v1/transcode-worker/sessions/{session_id}/artifacts/{name}", a.handleTranscodeArtifactPut)
}

func (a *App) requireAdminHTTP(w http.ResponseWriter, r *http.Request) (*auth.Principal, bool) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return nil, false
	}
	if !requireAdminPrincipal(w, r, p) {
		return nil, false
	}
	return p, true
}

func (a *App) handleTranscodeConfigGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireAdminHTTP(w, r); !ok {
		return
	}
	view, _, err := a.buildRemoteTranscodeConfigView(r.Context())
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleTranscodeConfigPut(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireAdminHTTP(w, r); !ok {
		return
	}
	locale := localeFrom(r)
	ctx := r.Context()
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	_, runtime, err := a.buildRemoteTranscodeConfigView(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	setting := defaultRemoteTranscodeSetting()
	raw, exists, err := a.Store.GetRaw(ctx, remoteTranscodeNamespace)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if exists && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &setting)
		if setting.MaxArtifactBytes <= 0 {
			setting.MaxArtifactBytes = defaultRemoteArtifactMaxBytes
		}
	}
	var details []map[string]any
	if v, present := obj["enabled"]; present {
		b, isBool := v.(bool)
		if !isBool {
			details = append(details, detail("bool_type", []string{"body", "enabled"}, "Input should be a valid boolean", v))
		} else {
			setting.Enabled = b
		}
	} else {
		setting.Enabled = false
	}
	if v, present := obj["base_url"]; present && v != nil {
		s, isStr := v.(string)
		if !isStr {
			details = append(details, detail("string_type", []string{"body", "base_url"}, "Input should be a valid string", v))
		} else if len([]rune(s)) > 4096 {
			details = append(details, detail("string_too_long", []string{"body", "base_url"}, "String should have at most 4096 characters", s))
		} else {
			setting.BaseURL = s
		}
	}
	if v, present := obj["max_artifact_bytes"]; present {
		n, isInt := strictIntValue(v)
		if !isInt {
			details = append(details, detail("int_type", []string{"body", "max_artifact_bytes"}, "Input should be a valid integer", v))
		} else if n <= 0 {
			details = append(details, detail("greater_than", []string{"body", "max_artifact_bytes"}, "Input should be greater than 0", v))
		} else if n > defaultRemoteArtifactMaxBytes {
			details = append(details, detail("less_than_equal", []string{"body", "max_artifact_bytes"}, "Input should be less than or equal to 536870912", v))
		} else {
			setting.MaxArtifactBytes = n
		}
	} else {
		setting.MaxArtifactBytes = defaultRemoteArtifactMaxBytes
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	setting.BaseURL = normalizeRemoteBaseURL(setting.BaseURL)
	nextRuntime := runtimeFromRemoteSetting(setting)
	issues := nextRuntime.issueRefs()
	if setting.Enabled && len(issues) > 0 {
		issueList := make([]any, 0, len(issues))
		for _, ref := range issues {
			issueList = append(issueList, ref)
		}
		writeAppError(w, r, locale, apperr.BadRequest("errors.workers.enableFailed", map[string]any{
			"issues": map[string]any{"message_list": issueList, "separator_key": "common.list.issueSeparator"},
		}))
		return
	}
	if err := a.saveRemoteTranscodeSetting(ctx, setting); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if runtime.enabled != nextRuntime.enabled || runtime.baseURL != nextRuntime.baseURL {
		if a.workers != nil {
			a.workers.disconnectAll("player.worker.configChanged")
		}
	}
	view, _, err := a.buildRemoteTranscodeConfigView(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleTranscodeStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireAdminHTTP(w, r); !ok {
		return
	}
	runtime, err := a.loadRemoteTranscodeConfig(r.Context())
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return
	}
	limits, err := a.workerLimits(r.Context())
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return
	}
	deviceLimits := map[string]int{}
	for k, v := range limits {
		deviceLimits["ld-"+k] = v
	}
	var workers []map[string]any
	if a.workers != nil {
		workers = a.workers.snapshot()
	} else {
		workers = []map[string]any{}
	}
	writeOK(w, map[string]any{
		"enabled":             runtime.enabled,
		"base_url_configured": runtime.baseURL != "",
		"ready":               runtime.ready(),
		"workers":             workers,
		"device_limits":       deviceLimits,
	}, "success")
}

func parseStrictMaxJobsPayload(body []byte) (int, bool) {
	obj, ok := parseJSONObject(body)
	if !ok {
		return 0, false
	}
	v, present := obj["max_jobs"]
	if !present {
		return 0, false
	}
	n, ok := strictIntValue(v)
	if !ok || n < 1 || n > 4 {
		return 0, false
	}
	return n, true
}

func (a *App) handleTranscodeDeviceConfig(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireAdminHTTP(w, r); !ok {
		return
	}
	locale := localeFrom(r)
	ctx := r.Context()
	rawID := chi.URLParam(r, "device_id")
	deviceID, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"path", "device_id"}, "Input should be a valid integer", rawID)})
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	n, ok := parseStrictMaxJobsPayload(body)
	if !ok {
		obj, _ := parseJSONObject(body)
		raw := any(nil)
		if obj != nil {
			raw = obj["max_jobs"]
		}
		validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"body", "max_jobs"}, "Input should be a valid integer", raw)})
		return
	}
	var scope string
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT scope FROM login_device WHERE id = ?`, deviceID).Scan(&scope)
	if err != nil || scope != "transcode" {
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.missing", nil))
		return
	}
	if err := a.saveWorkerLimit(ctx, deviceID, n); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"max_jobs": n}, "success")
}

// --- worker limits ---

type workerLimitsSetting struct {
	Limits map[string]int `json:"limits"`
}

func (a *App) workerLimits(ctx context.Context) (map[string]int, error) {
	raw, ok, err := a.Store.GetRaw(ctx, workerLimitsNamespace)
	if err != nil {
		return map[string]int{}, err
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return map[string]int{}, nil
	}
	var setting workerLimitsSetting
	if err := json.Unmarshal([]byte(raw), &setting); err != nil {
		return map[string]int{}, fmt.Errorf("decode worker limits: %w", err)
	}
	if setting.Limits == nil {
		setting.Limits = map[string]int{}
	}
	return setting.Limits, nil
}

func (a *App) writeWorkerLimits(ctx context.Context, limits map[string]int) error {
	raw, err := pyjson.Spaced(workerLimitsSetting{Limits: limits})
	if err != nil {
		return err
	}
	return a.Store.SetRaw(ctx, workerLimitsNamespace, string(raw))
}

func (a *App) ensureWorkerLimit(ctx context.Context, deviceID int64, initial int) (int, error) {
	a.workerLimitsMu.Lock()
	defer a.workerLimitsMu.Unlock()
	limits, err := a.workerLimits(ctx)
	if err != nil {
		return initial, err
	}
	key := strconv.FormatInt(deviceID, 10)
	if existing, ok := limits[key]; ok {
		return existing, nil
	}
	limits[key] = initial
	if err := a.writeWorkerLimits(ctx, limits); err != nil {
		return initial, err
	}
	return initial, nil
}

func (a *App) saveWorkerLimit(ctx context.Context, deviceID int64, maxJobs int) error {
	a.workerLimitsMu.Lock()
	limits, err := a.workerLimits(ctx)
	if err != nil {
		a.workerLimitsMu.Unlock()
		return err
	}
	key := strconv.FormatInt(deviceID, 10)
	if limits[key] != maxJobs {
		limits[key] = maxJobs
		if err := a.writeWorkerLimits(ctx, limits); err != nil {
			a.workerLimitsMu.Unlock()
			return err
		}
	}
	a.workerLimitsMu.Unlock()
	if a.workers != nil {
		a.workers.configureDevice(deviceID, maxJobs)
	}
	return nil
}

// --- remote grants ---

type remoteGrantPayload struct {
	S   string  `json:"s"`
	F   int64   `json:"f"`
	K   string  `json:"k"`
	Exp int64   `json:"exp"`
	A   *string `json:"a"`
}

type remoteGrant struct {
	SessionID string
	FileID    int64
	Kind      string
	ExpiresAt int64
	AttemptID *string
}

func (a *App) issueRemoteGrant(ctx context.Context, sessionID string, fileID int64, kind string, attemptID *string, ttl int) (string, error) {
	if kind != "source" && kind != "artifact" {
		return "", fmt.Errorf("unsupported remote grant kind %q", kind)
	}
	if ttl == 0 {
		ttl = remoteGrantTTLSeconds
	}
	secret, err := a.Auth.GetSessionSecret(ctx)
	if err != nil {
		return "", err
	}
	serializer := cryptox.NewURLSafeSerializer(secret, remoteGrantSalt)
	return serializer.Dumps(remoteGrantPayload{
		S: sessionID, F: fileID, K: kind, Exp: time.Now().Unix() + int64(ttl), A: attemptID,
	})
}

type remoteGrantVerifyPayload struct {
	S   any `json:"s"`
	F   any `json:"f"`
	K   any `json:"k"`
	Exp any `json:"exp"`
	A   any `json:"a"`
}

func (a *App) verifyRemoteGrant(ctx context.Context, token, sessionID, kind string, fileID *int64, attemptID *string) *remoteGrant {
	if token == "" {
		return nil
	}
	secret, err := a.Auth.GetSessionSecret(ctx)
	if err != nil {
		return nil
	}
	serializer := cryptox.NewURLSafeSerializer(secret, remoteGrantSalt)
	var payload remoteGrantVerifyPayload
	if err := serializer.Loads(token, &payload); err != nil {
		return nil
	}
	s, okS := payload.S.(string)
	k, okK := payload.K.(string)
	f, okF := numberToInt64(payload.F)
	exp, okE := numberToInt64(payload.Exp)
	if !okS || !okK || !okF || !okE {
		return nil
	}
	if exp <= time.Now().Unix() {
		return nil
	}
	if s != sessionID || k != kind {
		return nil
	}
	if fileID != nil && *fileID != f {
		return nil
	}
	var attempt *string
	if payload.A != nil {
		if truthy(payload.A) {
			v := pyStr(payload.A)
			attempt = &v
		}
	}
	if attemptID != nil {
		if attempt == nil || *attempt != *attemptID {
			return nil
		}
	}
	return &remoteGrant{SessionID: s, FileID: f, Kind: k, ExpiresAt: exp, AttemptID: attempt}
}

func numberToInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		f, err := x.Float64()
		if err != nil {
			return 0, false
		}
		return int64(f), true
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		return int64(x), true
	}
	return 0, false
}

func (a *App) verifyGrantHTTP(w http.ResponseWriter, r *http.Request, sessionID, kind string) *remoteGrant {
	grant := a.verifyRemoteGrant(r.Context(), r.URL.Query().Get("token"), sessionID, kind, nil, nil)
	if grant == nil {
		writeAppError(w, r, localeFrom(r), apperr.Unauthorized("errors.workers.credentialsInvalid", nil))
		return nil
	}
	return grant
}

func (a *App) remoteSourceFileHTTP(w http.ResponseWriter, r *http.Request, sessionID string) (*streamFile, *transcodeSession, bool) {
	locale := localeFrom(r)
	grant := a.verifyGrantHTTP(w, r, sessionID, "source")
	if grant == nil {
		return nil, nil, false
	}
	sess := a.getSessionAny(sessionID)
	if sess == nil || !sess.Remote || sess.FileID != grant.FileID {
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.sessionMissing", nil))
		return nil, nil, false
	}
	file, err := a.loadStreamFile(r.Context(), grant.FileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return nil, nil, false
	}
	if file == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.sourceMissing", nil))
		return nil, nil, false
	}
	return file, sess, true
}

// --- data plane ---

func (a *App) warnThrottled(key, message string) {
	_ = message
	a.warnMu.Lock()
	defer a.warnMu.Unlock()
	if a.warnedAt == nil {
		a.warnedAt = map[string]time.Time{}
	}
	if last, ok := a.warnedAt[key]; ok && time.Since(last) < workerWarnInterval {
		return
	}
	if len(a.warnedAt) > 1024 {
		a.warnedAt = map[string]time.Time{}
	}
	a.warnedAt[key] = time.Now()
}

func (a *App) handleTranscodeSource(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	sessionID := chi.URLParam(r, "session_id")
	file, sess, ok := a.remoteSourceFileHTTP(w, r, sessionID)
	if !ok {
		return
	}
	if !file.LocalBytes {
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.sourceOffDisk", nil))
		return
	}
	path := file.FilePath
	container := derefStr(file.Container)
	if strings.EqualFold(filepath.Ext(file.FilePath), ".strm") {
		source, parsed := parseStrmFile(file.FilePath)
		if !parsed {
			writeAppError(w, r, locale, apperr.NotFound("errors.workers.strmUnavailable", map[string]any{"error": source.reason}))
			return
		}
		if source.remote != "" {
			if strmNeedsRelay(source.remote, source.headers) {
				if len(source.headers) == 0 {
					u, perr := url.Parse(source.remote)
					if perr == nil && (u.Scheme == "http" || u.Scheme == "https") {
						if target, ok := strmProbeReachable(r.Context(), source.remote, r.UserAgent()); ok {
							redirectEmpty(w, r, target)
							return
						}
					}
				}
				if !relaySTRMHTTP(w, r, source.remote, source.headers) {
					w.Header().Set("Retry-After", "2")
					writeAppError(w, r, locale, apperr.New(503, "UPSTREAM_UNAVAILABLE", "errors.playback.strmUnavailable", nil))
				}
				return
			}
			redirectEmpty(w, r, source.remote)
			return
		}
		path = source.local
		if container == "" || strings.EqualFold(container, "strm") {
			container = strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
		}
	} else if isDiscContainer(container) {
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.discConcatRequired", nil))
		return
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || !info.Mode().IsRegular() {
		a.warnThrottled("source-missing:"+strconv.FormatInt(file.ID, 10), "source missing")
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.sourceOffDisk", nil))
		return
	}
	mark := a.beginSourceMark(r, sess, nil)
	w.Header().Set("Cache-Control", "no-store")
	cw := &countingResponseWriter{ResponseWriter: w}
	if mark != nil {
		mark.bytesSent = cw
		defer mark.finish(r)
	}
	serveFileWithRanges(cw, r, path, info.Size(), mimeForContainer(container))
}

func isDiscContainer(container string) bool {
	c := strings.ToLower(strings.TrimSpace(container))
	return c == "bluray" || c == "dvd" || c == "iso"
}

type sourceReadMark struct {
	session   *transcodeSession
	arrived   time.Time
	fields    map[string]any
	bytesSent *countingResponseWriter
	ctx       context.Context
}

type countingResponseWriter struct {
	http.ResponseWriter
	written int
	firstAt time.Time
	failed  bool
}

func (c *countingResponseWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	if n > 0 && c.firstAt.IsZero() {
		c.firstAt = time.Now()
	}
	c.written += n
	if err != nil {
		c.failed = true
	}
	return n, err
}

func (c *countingResponseWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (m *sourceReadMark) finish(r *http.Request) {
	sent := 0
	disconnected := true
	ttfb := int(time.Since(m.arrived).Milliseconds())
	if m.bytesSent != nil {
		sent = m.bytesSent.written
		disconnected = m.bytesSent.failed || r.Context().Err() != nil
		if !m.bytesSent.firstAt.IsZero() {
			ttfb = int(m.bytesSent.firstAt.Sub(m.arrived).Milliseconds())
		}
	}
	now := time.Now()
	entry := map[string]any{
		"t":  m.arrived.Sub(m.session.CreatedAt).Milliseconds(),
		"ev": "src",
	}
	for k, v := range m.fields {
		entry[k] = v
	}
	entry["kb"] = sent / 1024
	entry["ttfb"] = ttfb
	entry["dur"] = now.Sub(m.arrived).Milliseconds()
	entry["cut"] = disconnected
	m.session.appendTimeline(entry)
}

func (a *App) beginSourceMark(r *http.Request, sess *transcodeSession, clip *int) *sourceReadMark {
	if sess == nil {
		return nil
	}
	sess.mu.Lock()
	if sess.SourceMarks == nil {
		sess.SourceMarks = map[string]int{}
	}
	job := sess.RemoteJobID
	counted := sess.SourceMarks[job]
	if counted >= 40 {
		sess.mu.Unlock()
		return nil
	}
	sess.SourceMarks[job] = counted + 1
	sess.mu.Unlock()
	fields := map[string]any{}
	if clip != nil {
		fields["clip"] = *clip
	}
	mb := 0.0
	if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
		rest := strings.TrimPrefix(rng, "bytes=")
		if i := strings.Index(rest, "-"); i > 0 {
			if n, err := strconv.ParseInt(rest[:i], 10, 64); err == nil {
				mb = float64(n) / 1048576.0
				mb = float64(int(mb*10+0.5)) / 10
			}
		}
	}
	fields["mb"] = mb
	return &sourceReadMark{session: sess, arrived: time.Now(), fields: fields, ctx: r.Context()}
}

func (a *App) handleTranscodeSourceFFConcat(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	sessionID := chi.URLParam(r, "session_id")
	file, sess, ok := a.remoteSourceFileHTTP(w, r, sessionID)
	if !ok {
		return
	}
	var disc *discSource
	if isDiscContainer(derefStr(file.Container)) || strings.EqualFold(derefStr(file.Container), "iso") {
		disc = discSourceForFile(file)
	}
	if disc == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.discUnreadable", nil))
		return
	}
	tokenQuery := url.QueryEscape(r.URL.Query().Get("token"))
	options := [][2]string{
		{"rw_timeout", "30000000"},
		{"reconnect", "1"},
		{"reconnect_on_network_error", "1"},
		{"reconnect_delay_max", "15"},
	}
	if a.workers != nil {
		if caps := a.workers.videoCaps(sess.RemoteWorkerID); caps != nil && containsStr(caps.ReadOptions, "skip_estimate_duration_from_pts") {
			options = append(options, [2]string{"skip_estimate_duration_from_pts", "1"})
		}
	}
	body := discConcatList(disc, func(index int, _ discClip) string {
		return fmt.Sprintf("clips/%d?token=%s", index, tokenQuery)
	}, options)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

func discConcatList(disc *discSource, entry func(int, discClip) string, options [][2]string) string {
	lines := []string{"ffconcat version 1.0"}
	for index, clip := range disc.Clips {
		target := entry(index, clip)
		escaped := strings.ReplaceAll(target, "'", `'\''`)
		lines = append(lines, fmt.Sprintf("file '%s'", escaped))
		for _, opt := range options {
			lines = append(lines, fmt.Sprintf("option %s %s", opt[0], opt[1]))
		}
		if clip.Timed {
			lines = append(lines, fmt.Sprintf("inpoint %.6f", float64(clip.InTime)/45000.0))
			lines = append(lines, fmt.Sprintf("outpoint %.6f", float64(clip.OutTime)/45000.0))
		}
		lines = append(lines, fmt.Sprintf("duration %.6f", disc.clipDuration(clip)))
	}
	return strings.Join(lines, "\n") + "\n"
}

func (a *App) handleTranscodeClip(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	sessionID := chi.URLParam(r, "session_id")
	rawIndex := chi.URLParam(r, "index")
	index, err := strconv.Atoi(rawIndex)
	if err != nil || index < 0 {
		validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"path", "index"}, "Input should be greater than or equal to 0", rawIndex)})
		return
	}
	file, sess, ok := a.remoteSourceFileHTTP(w, r, sessionID)
	if !ok {
		return
	}
	var disc *discSource
	if isDiscContainer(derefStr(file.Container)) || strings.EqualFold(derefStr(file.Container), "iso") {
		disc = discSourceForFile(file)
	}
	if disc == nil || index >= len(disc.Clips) {
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.discClipMissing", nil))
		return
	}
	clip := disc.Clips[index]
	info, err := os.Stat(clip.Path)
	if err != nil || info.IsDir() {
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.sourceOffDisk", nil))
		return
	}
	mark := a.beginSourceMark(r, sess, &index)
	w.Header().Set("Cache-Control", "no-store")
	cw := &countingResponseWriter{ResponseWriter: w}
	if mark != nil {
		mark.bytesSent = cw
		defer mark.finish(r)
	}
	if len(clip.ByteRanges) > 0 {
		mediaType := "video/MP2P"
		if disc.Image == "bluray" {
			mediaType = "video/MP2T"
		}
		serveFileWindows(cw, r, clip.Path, clip.ByteRanges, mediaType)
		return
	}
	serveFileWithRanges(cw, r, clip.Path, info.Size(), "video/MP2T")
}

func (a *App) handleTranscodePoster(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	sessionID := chi.URLParam(r, "session_id")
	file, _, ok := a.remoteSourceFileHTTP(w, r, sessionID)
	if !ok {
		return
	}
	if file.MediaItemID == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.mediaMissing", nil))
		return
	}
	var exists int
	if err := a.DB.SQL.QueryRowContext(r.Context(), `SELECT 1 FROM media_item WHERE id = ?`, file.MediaItemID).Scan(&exists); err != nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.mediaMissing", nil))
		return
	}
	var posterFile, posterPath string
	_ = a.DB.SQL.QueryRowContext(r.Context(), `SELECT COALESCE(poster_file, '') FROM media_metadata WHERE media_item_id = ?`, file.MediaItemID).Scan(&posterFile)
	_ = a.DB.SQL.QueryRowContext(r.Context(), `SELECT COALESCE(poster_path, '') FROM media_item WHERE id = ?`, file.MediaItemID).Scan(&posterPath)
	if posterFile != "" {
		assetsRoot := filepath.Join(a.Cfg.MetadataDir, "images")
		if target, ok := safeAssetPath(assetsRoot, posterFile); ok {
			if info, err := os.Stat(target); err == nil && info.Mode().IsRegular() {
				serveLocalPoster(w, r, target)
				return
			}
		}
	}
	if posterPath != "" {
		base := strings.TrimRight(tmdbImageBase, "/")
		imgURL := base + "/w500" + posterPath
		if strings.HasPrefix(posterPath, "http://") || strings.HasPrefix(posterPath, "https://") {
			imgURL = posterPath
		} else if !strings.HasPrefix(posterPath, "/") {
			imgURL = base + "/w500/" + posterPath
		}
		redirectEmpty(w, r, imgURL)
		return
	}
	writeAppError(w, r, locale, apperr.NotFound("errors.workers.posterMissing", nil))
}

func safeAssetPath(root, rel string) (string, bool) {
	rel = strings.TrimSpace(rel)
	if rel == "" || filepath.IsAbs(rel) {
		return "", false
	}
	clean := filepath.Clean(rel)
	if clean == "." || strings.HasPrefix(clean, "..") {
		return "", false
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	target, err := filepath.Abs(filepath.Join(absRoot, clean))
	if err != nil {
		return "", false
	}
	if target != absRoot && !strings.HasPrefix(target, absRoot+string(filepath.Separator)) {
		return "", false
	}
	return target, true
}

func serveLocalPoster(w http.ResponseWriter, r *http.Request, path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		writePlainNotFound(w)
		return
	}
	ct := "image/jpeg"
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		ct = "image/png"
	case ".webp":
		ct = "image/webp"
	case ".gif":
		ct = "image/gif"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// --- artifact upload ---

func (a *App) handleTranscodeArtifactPut(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	sessionID := chi.URLParam(r, "session_id")
	name := chi.URLParam(r, "name")
	token := r.URL.Query().Get("token")
	if !artifactNameRe.MatchString(name) {
		if token != "" && a.verifyRemoteGrant(r.Context(), token, sessionID, "artifact", nil, nil) != nil {
			a.warnThrottled("artifact-name:"+sessionID, "invalid artifact name")
		}
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.outputNameInvalid", nil))
		return
	}
	grant := a.verifyGrantHTTP(w, r, sessionID, "artifact")
	if grant == nil {
		return
	}
	sess := a.getSessionAny(sessionID)
	if sess == nil || !sess.Remote || sess.FileID != grant.FileID || grantAttemptString(grant) != sess.RemoteJobID {
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.sessionMissing", nil))
		return
	}
	if a.workers != nil && sess.RemoteJobID != "" {
		if st := a.workers.jobState(sess.RemoteJobID); st != nil {
			if typ, _ := st["type"].(string); typ == "job.failed" || typ == "job.finished" {
				writeAppError(w, r, locale, apperr.NotFound("errors.workers.taskEnded", nil))
				return
			}
		}
	}
	if info, err := os.Stat(sess.Dir); err != nil || !info.IsDir() {
		a.warnThrottled("artifact-dir:"+sessionID, "session directory missing")
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.sessionDirectoryMissing", nil))
		return
	}
	cfg, _ := a.loadRemoteTranscodeConfig(r.Context())
	limit := cfg.maxArtifactBytes
	if limit <= 0 {
		limit = defaultRemoteArtifactMaxBytes
	}
	q := r.URL.Query()
	if _, hasPart := q["part"]; hasPart {
		a.handleProgressiveArtifactPart(w, r, sess, grant, name, q.Get("part"), q.Get("final") == "1", limit)
		return
	}
	a.handleWholeArtifactPut(w, r, sess, grant, name, limit)
}

func grantAttemptString(g *remoteGrant) string {
	if g == nil || g.AttemptID == nil {
		return ""
	}
	return *g.AttemptID
}

func (g *remoteGrant) attemptPtr() *string {
	if g == nil || g.AttemptID == nil {
		return nil
	}
	v := *g.AttemptID
	return &v
}

func (s *transcodeSession) markEvent(event string, fields map[string]any) {
	entry := map[string]any{"t": time.Since(s.CreatedAt).Milliseconds(), "ev": event}
	for k, v := range fields {
		entry[k] = v
	}
	s.appendTimeline(entry)
}

func (s *transcodeSession) appendTimeline(entry map[string]any) {
	s.timelineMu.Lock()
	s.Timeline = append(s.Timeline, entry)
	s.timelineMu.Unlock()
}

func segmentIndexFromName(name string) *int {
	m := segIndexRe.FindStringSubmatch(name)
	if m == nil {
		return nil
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return nil
	}
	return &n
}

func (s *transcodeSession) recordRemoteUpload(name string, status, receivedBytes int, contentLength *int, transferEncoding string, attemptID *string) {
	s.uploadsMu.Lock()
	s.RemoteUploads = append(s.RemoteUploads, remoteUploadRecord{
		Name: name, Status: status, ReceivedBytes: receivedBytes, ContentLength: contentLength,
		TransferEncoding: transferEncoding, OccurredAtMs: time.Now().UnixMilli(),
	})
	if len(s.RemoteUploads) > 24 {
		s.RemoteUploads = s.RemoteUploads[len(s.RemoteUploads)-24:]
	}
	s.uploadsMu.Unlock()
	if status >= 200 && status < 300 {
		s.markEvent("landed", map[string]any{"name": name, "kb": receivedBytes / 1024})
		s.notifyChanged()
		if idx := segmentIndexFromName(name); idx != nil {
			s.partialsMu.Lock()
			superseded := s.Partials[*idx]
			if superseded != nil && !superseded.Done {
				delete(s.Partials, *idx)
			}
			s.partialsMu.Unlock()
			if superseded != nil {
				superseded.mu.Lock()
				wasDone := superseded.Done
				if !wasDone {
					superseded.failed = true
				}
				superseded.mu.Unlock()
				if !wasDone {
					superseded.notify()
					_ = os.Remove(superseded.Path)
				}
			}
		}
	} else {
		s.markEvent("put_fail", map[string]any{"name": name, "status": status, "kb": receivedBytes / 1024})
	}
	idx := segmentIndexFromName(name)
	if idx == nil {
		return
	}
	s.mu.Lock()
	currentJob := s.RemoteJobID
	s.mu.Unlock()
	if attemptID != nil && *attemptID != currentJob {
		return
	}
	s.failedMu.Lock()
	defer s.failedMu.Unlock()
	if s.RemoteFailedSegments == nil {
		s.RemoteFailedSegments = map[int]bool{}
	}
	if status >= 200 && status < 300 {
		delete(s.RemoteFailedSegments, *idx)
		delete(s.RemoteSegmentRetries, *idx)
	} else if status >= 400 && status != 499 {
		s.RemoteFailedSegments[*idx] = true
	}
}

func (a *App) recordRemoteArtifactFailure(message map[string]any) {
	jobID, _ := message["job_id"].(string)
	name, _ := message["name"].(string)
	if jobID == "" || name == "" {
		return
	}
	a.sessionMu.Lock()
	var target *transcodeSession
	for _, s := range a.sessions {
		if s.RemoteJobID == jobID {
			target = s
			break
		}
	}
	a.sessionMu.Unlock()
	if target == nil {
		return
	}
	status, ok := strictIntValue(message["status"])
	if !ok || status < 400 {
		status = 502
	}
	if status == 499 {
		status = 502
	}
	attempt := jobID
	target.recordRemoteUpload(name, status, 0, nil, "", &attempt)
}

func (a *App) recordWorkerTimeline(message map[string]any) {
	jobID, _ := message["job_id"].(string)
	events, ok := message["events"].([]any)
	if jobID == "" || !ok {
		return
	}
	a.sessionMu.Lock()
	var target *transcodeSession
	for _, s := range a.sessions {
		if s.RemoteJobID == jobID {
			target = s
			break
		}
	}
	a.sessionMu.Unlock()
	if target == nil {
		return
	}
	short := jobID
	if len(short) > 6 {
		short = short[len(short)-6:]
	}
	origin := int64(-1)
	target.timelineMu.Lock()
	for i := len(target.Timeline) - 1; i >= 0; i-- {
		entry := target.Timeline[i]
		if ev, _ := entry["ev"].(string); ev == "dispatch" {
			if j, _ := entry["job"].(string); j == short {
				if t, ok := numberToInt64(entry["t"]); ok {
					origin = t
					break
				}
			}
		}
	}
	target.timelineMu.Unlock()
	if origin < 0 {
		return
	}
	limit := len(events)
	if limit > 64 {
		limit = 64
	}
	for _, raw := range events[:limit] {
		ev, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		ms, ok := floatValue(ev["ms"])
		if !ok {
			continue
		}
		name, _ := ev["ev"].(string)
		if len(name) > 24 {
			name = name[:24]
		}
		if name == "" {
			continue
		}
		entry := map[string]any{"t": origin + int64(ms), "ev": "w_" + name, "wt": int64(ms)}
		for k, v := range ev {
			if k == "ms" || k == "ev" || k == "t" {
				continue
			}
			switch v.(type) {
			case string, bool, json.Number, int, int64, float64:
				entry[k] = v
			}
		}
		target.appendTimeline(entry)
	}
}

func (a *App) handleWholeArtifactPut(w http.ResponseWriter, r *http.Request, sess *transcodeSession, grant *remoteGrant, name string, limit int) {
	locale := localeFrom(r)
	sess.markEvent("put", map[string]any{"name": name})
	attempt := grant.attemptPtr()
	contentLengthHeader := r.Header.Get("Content-Length")
	var contentLengthValue *int
	if contentLengthHeader != "" {
		n, err := strconv.Atoi(strings.TrimSpace(contentLengthHeader))
		if err != nil {
			writeAppError(w, r, locale, apperr.New(400, "BAD_REQUEST", "errors.workers.contentLengthInvalid", nil))
			return
		}
		contentLengthValue = &n
		if n > limit {
			writeAppError(w, r, locale, apperr.New(413, "PAYLOAD_TOO_LARGE", "errors.workers.uploadTooLarge", nil))
			return
		}
	} else if r.ContentLength >= 0 && r.Header.Get("Transfer-Encoding") == "" && len(r.TransferEncoding) == 0 {
		n := int(r.ContentLength)
		contentLengthValue = &n
		if n > limit {
			writeAppError(w, r, locale, apperr.New(413, "PAYLOAD_TOO_LARGE", "errors.workers.uploadTooLarge", nil))
			return
		}
	}
	transferEncoding := r.Header.Get("Transfer-Encoding")
	if transferEncoding == "" && len(r.TransferEncoding) > 0 {
		transferEncoding = strings.Join(r.TransferEncoding, ",")
	}
	temporary := filepath.Join(sess.Dir, "."+name+"."+randomSessionID()+".upload")
	target := filepath.Join(sess.Dir, name)
	f, err := os.Create(temporary)
	if err != nil {
		sess.recordRemoteUpload(name, 500, 0, contentLengthValue, transferEncoding, attempt)
		writeArtifactWriteFailure(w, r, name, err, 0)
		return
	}
	written := 0
	buf := make([]byte, 64*1024)
	disconnected := false
	tooLarge := false
	var writeErr error
	for {
		n, rerr := r.Body.Read(buf)
		if n > 0 {
			written += n
			if written > limit {
				tooLarge = true
				break
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				writeErr = werr
				break
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			if errors.Is(rerr, io.ErrUnexpectedEOF) {
				disconnected = true
				break
			}
			disconnected = true
			break
		}
	}
	closeErr := f.Close()
	if tooLarge {
		_ = os.Remove(temporary)
		sess.recordRemoteUpload(name, 413, written, contentLengthValue, transferEncoding, attempt)
		writeAppError(w, r, locale, apperr.New(413, "PAYLOAD_TOO_LARGE", "errors.workers.uploadTooLarge", nil))
		return
	}
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		_ = os.Remove(temporary)
		sess.recordRemoteUpload(name, 500, written, contentLengthValue, transferEncoding, attempt)
		writeArtifactWriteFailure(w, r, name, writeErr, written)
		return
	}
	if disconnected {
		if contentLengthValue != nil && written == *contentLengthValue {
			if err := os.Rename(temporary, target); err != nil {
				_ = os.Remove(temporary)
				sess.recordRemoteUpload(name, 500, written, contentLengthValue, transferEncoding, attempt)
				writeArtifactWriteFailure(w, r, name, err, written)
				return
			}
			sess.recordRemoteUpload(name, 201, written, contentLengthValue, transferEncoding, attempt)
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(201)
			return
		}
		_ = os.Remove(temporary)
		sess.recordRemoteUpload(name, 499, written, contentLengthValue, transferEncoding, attempt)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(499)
		return
	}
	if err := os.Rename(temporary, target); err != nil {
		_ = os.Remove(temporary)
		sess.recordRemoteUpload(name, 500, written, contentLengthValue, transferEncoding, attempt)
		writeArtifactWriteFailure(w, r, name, err, written)
		return
	}
	sess.recordRemoteUpload(name, 201, written, contentLengthValue, transferEncoding, attempt)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(201)
}

func writeArtifactWriteFailure(w http.ResponseWriter, r *http.Request, name string, err error, received int) {
	errno := 0
	var errnoErr syscall.Errno
	if errors.As(err, &errnoErr) {
		errno = int(errnoErr)
	}
	var pathErr *os.PathError
	if errno == 0 && errors.As(err, &pathErr) {
		if e, ok := pathErr.Err.(syscall.Errno); ok {
			errno = int(e)
		}
	}
	details := []map[string]any{{"artifact": name, "errno": errno, "received_bytes": received}}
	if errno == int(syscall.EDQUOT) || errno == int(syscall.ENOSPC) {
		e := apperr.New(507, "INSUFFICIENT_STORAGE", "errors.workers.cacheFull", nil)
		e.Details = details
		writeAppError(w, r, localeFrom(r), e)
		return
	}
	e := apperr.New(503, "SERVICE_UNAVAILABLE", "errors.workers.cacheUnwritable", nil)
	e.Details = details
	writeAppError(w, r, localeFrom(r), e)
}

func (a *App) handleProgressiveArtifactPart(w http.ResponseWriter, r *http.Request, sess *transcodeSession, grant *remoteGrant, name, partText string, final bool, limit int) {
	locale := localeFrom(r)
	index := segmentIndexFromName(name)
	if index == nil || !sess.Progressive {
		writeAppError(w, r, locale, apperr.NotFound("errors.workers.notStreaming", nil))
		return
	}
	part, err := strconv.Atoi(strings.TrimSpace(partText))
	if err != nil {
		writeAppError(w, r, locale, apperr.New(400, "BAD_REQUEST", "errors.workers.partInteger", nil))
		return
	}
	job := grantAttemptString(grant)
	var partial *partialSegment
	var superseded *partialSegment
	sess.partialsMu.Lock()
	existing := sess.Partials[*index]
	if existing != nil && existing.Job == job {
		partial = existing
	}
	sess.partialsMu.Unlock()
	if partial != nil {
		partial.mu.Lock()
		done := partial.Done
		partial.mu.Unlock()
		if done {
			partial = nil
		}
	}
	if partial == nil {
		if part != 0 {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(409)
			return
		}
		sess.partialsMu.Lock()
		old := sess.Partials[*index]
		if old != nil && old.Job == job {
			old.mu.Lock()
			oldDone := old.Done
			old.mu.Unlock()
			if !oldDone {
				partial = old
			}
		}
		if partial == nil {
			superseded = old
			path := filepath.Join(sess.Dir, "."+name+".partial")
			_ = os.Remove(path)
			partial = &partialSegment{Index: *index, Path: path, Job: job, Changed: make(chan struct{})}
			if sess.Partials == nil {
				sess.Partials = map[int]*partialSegment{}
			}
			sess.Partials[*index] = partial
			sess.markEvent("put", map[string]any{"name": name, "prog": true})
		}
		sess.partialsMu.Unlock()
		if superseded != nil && superseded != partial {
			superseded.mu.Lock()
			if !superseded.Done {
				superseded.failed = true
			}
			superseded.mu.Unlock()
			superseded.notify()
		}
	}
	if part < partial.NextPart {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(201)
		return
	}
	if part > partial.NextPart || partial.failed {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(409)
		return
	}
	committed := partial.Size
	written := int64(0)
	f, err := os.OpenFile(partial.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		writeArtifactWriteFailure(w, r, name, err, int(committed))
		return
	}
	buf := make([]byte, 64*1024)
	disconnected := false
	tooLarge := false
	var writeErr error
	for {
		n, rerr := r.Body.Read(buf)
		if n > 0 {
			written += int64(n)
			if committed+written > int64(limit) {
				tooLarge = true
				break
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				writeErr = werr
				break
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			disconnected = true
			break
		}
	}
	closeErr := f.Close()
	if writeErr == nil {
		writeErr = closeErr
	}
	if tooLarge || disconnected || writeErr != nil {
		_ = os.Truncate(partial.Path, committed)
		if writeErr != nil && !disconnected && !tooLarge {
			writeArtifactWriteFailure(w, r, name, writeErr, int(committed+written))
			return
		}
		if tooLarge {
			writeAppError(w, r, locale, apperr.New(413, "PAYLOAD_TOO_LARGE", "errors.workers.uploadTooLarge", nil))
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(499)
		return
	}
	partial.Size = committed + written
	partial.NextPart++
	if partial.NextPart == 1 {
		sess.markEvent("frag", map[string]any{"name": name, "kb": written / 1024})
		sess.notifyChanged()
	}
	if final {
		target := filepath.Join(sess.Dir, name)
		if err := os.Rename(partial.Path, target); err != nil {
			sess.recordRemoteUpload(name, 500, int(partial.Size), nil, "parts", grant.attemptPtr())
			writeArtifactWriteFailure(w, r, name, err, int(partial.Size))
			return
		}
		partial.Done = true
		sess.partialsMu.Lock()
		if sess.Partials[*index] == partial {
			delete(sess.Partials, *index)
		}
		sess.partialsMu.Unlock()
		sess.recordRemoteUpload(name, 201, int(partial.Size), nil, "parts", grant.attemptPtr())
	}
	partial.notify()
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(201)
}
