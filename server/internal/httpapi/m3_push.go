package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/buildinfo"
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

var pushRelayHTTPClient = &http.Client{
	Timeout: 15 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type pushRelayCallError struct {
	Key     string
	Params  map[string]any
	Code    string
	Network bool
}

func pushRelayErrorText(locale string, e *pushRelayCallError) string {
	if e == nil {
		return ""
	}
	return i18n.T(locale, e.Key, e.Params)
}

func pushNetworkError(locale string, err error) *pushRelayCallError {
	reasonKey := "cloud.network.unknown"
	var ne interface{ Timeout() bool }
	if errors.As(err, &ne) && ne.Timeout() {
		reasonKey = "cloud.network.timeout"
	} else if strings.Contains(strings.ToLower(err.Error()), "connect") {
		reasonKey = "cloud.network.connect"
	}
	return &pushRelayCallError{
		Key:     "push.relay.network",
		Params:  map[string]any{"reason": i18n.T(locale, reasonKey, nil)},
		Network: true,
	}
}

func pushErrorMessage(body []byte, status int) string {
	var obj map[string]any
	if json.Unmarshal(body, &obj) == nil {
		if msg, ok := obj["message"].(string); ok && msg != "" {
			return msg
		}
	}
	return "HTTP " + itoa(status)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func pushFetchRelayInfo(ctx context.Context, rawURL, bearer, locale string) (*pushRelayInfo, *pushRelayCallError) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL+"/v1/info", nil)
	if err != nil {
		return nil, &pushRelayCallError{Key: "push.relay.scheme"}
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("User-Agent", "MovieClaw/"+buildinfo.Version)
	resp, err := pushRelayHTTPClient.Do(req)
	if err != nil {
		return nil, pushNetworkError(locale, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, &pushRelayCallError{
			Key:    "push.relay.response",
			Params: map[string]any{"reason": pushErrorMessage(body, resp.StatusCode)},
		}
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil {
		return nil, &pushRelayCallError{Key: "push.relay.invalidInfo"}
	}
	info, key := pushParseRelayInfo(obj, time.Now().UTC())
	if key != "" {
		return nil, &pushRelayCallError{Key: key}
	}
	return info, nil
}

type pushRelayResponse struct {
	Results []map[string]any
	Quota   map[string]any
}

func pushPostRelay(ctx context.Context, rawURL, bearer string, messages []map[string]any, locale string) (*pushRelayResponse, *pushRelayCallError) {
	payload, _ := json.Marshal(map[string]any{"messages": messages})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL+"/v1/push", bytes.NewReader(payload))
	if err != nil {
		return nil, &pushRelayCallError{Key: "push.relay.scheme"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "MovieClaw/"+buildinfo.Version)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	client := pushRelayHTTPClient
	if client.Timeout < 60*time.Second {
		// Pushing can wait for Apple; keep a longer deadline for this call.
		c := *client
		c.Timeout = 60 * time.Second
		client = &c
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, pushNetworkError(locale, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	status := resp.StatusCode
	if status == http.StatusOK {
		var obj map[string]any
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		if err := dec.Decode(&obj); err != nil {
			return nil, &pushRelayCallError{Key: "push.relay.notJson"}
		}
		rawResults, ok := obj["results"].([]any)
		if !ok || len(rawResults) != len(messages) {
			return nil, &pushRelayCallError{Key: "push.relay.mismatch"}
		}
		out := &pushRelayResponse{Results: make([]map[string]any, 0, len(rawResults))}
		for _, r := range rawResults {
			if m, ok := r.(map[string]any); ok {
				out.Results = append(out.Results, m)
			} else {
				out.Results = append(out.Results, map[string]any{})
			}
		}
		if q, ok := obj["quota"].(map[string]any); ok {
			out.Quota = q
		}
		return out, nil
	}
	msg := pushErrorMessage(body, status)
	switch {
	case status == http.StatusUnauthorized:
		return nil, &pushRelayCallError{Key: "push.relay.unauthorized", Params: map[string]any{"reason": msg}, Code: "unauthorized"}
	case status == http.StatusForbidden:
		return nil, &pushRelayCallError{Key: "push.relay.forbidden", Params: map[string]any{"reason": msg}, Code: "forbidden"}
	case status >= 500 || status == http.StatusTooManyRequests:
		return nil, &pushRelayCallError{Key: "push.relay.unavailable", Params: map[string]any{"reason": msg}}
	default:
		return nil, &pushRelayCallError{Key: "push.relay.rejected", Params: map[string]any{"reason": msg}}
	}
}

func pushRelayTokenAccepted(ctx context.Context, rawURL, token, locale string) bool {
	_, err := pushPostRelay(ctx, rawURL, token, []map[string]any{}, locale)
	return err == nil || err.Code != "unauthorized"
}

func pushCheckRelayInfo(ctx context.Context, rawURL, token, locale string) (*pushRelayInfo, error) {
	info, err := pushFetchRelayInfo(ctx, rawURL, "", locale)
	if err != nil {
		return nil, apperr.BadRequest(err.Key, err.Params)
	}
	if key, params := pushRelayIncompatibility(info); key != "" {
		return nil, apperr.BadRequest(key, params)
	}
	if pushNeedsToken(info.AuthMode) {
		if token == "" {
			return nil, apperr.BadRequest("errors.push.relayTokenRequired", nil)
		}
		if !pushRelayTokenAccepted(ctx, rawURL, token, locale) {
			return nil, apperr.BadRequest("errors.push.relayTokenRejected", nil)
		}
	}
	return info, nil
}

// ---------------------------------------------------------------------------
// Views
// ---------------------------------------------------------------------------

type pushChannelView struct {
	ID            string         `json:"id"`
	Kind          string         `json:"kind"`
	Name          string         `json:"name"`
	Enabled       bool           `json:"enabled"`
	State         string         `json:"state"`
	StatusText    string         `json:"status_text"`
	URL           *string        `json:"url"`
	AuthMode      *string        `json:"auth_mode"`
	TokenHint     *string        `json:"token_hint"`
	Software      *string        `json:"software"`
	Topics        []string       `json:"topics"`
	Quota         map[string]any `json:"quota"`
	LastSuccessAt *string        `json:"last_success_at"`
	LastError     *string        `json:"last_error"`
	DeviceCount   int            `json:"device_count"`
}

type pushUncoveredAppView struct {
	Topic       string `json:"topic"`
	DeviceCount int    `json:"device_count"`
}

type pushChannelsView struct {
	CloudState string                 `json:"cloud_state"`
	Channels   []pushChannelView      `json:"channels"`
	Uncovered  []pushUncoveredAppView `json:"uncovered"`
}

type relayProbeView struct {
	URL            string   `json:"url"`
	Reachable      bool     `json:"reachable"`
	Error          *string  `json:"error"`
	Software       *string  `json:"software"`
	Protocol       *int     `json:"protocol"`
	AuthMode       *string  `json:"auth_mode"`
	Topics         []string `json:"topics"`
	Types          []string `json:"types"`
	MatchedDevices int      `json:"matched_devices"`
	Warnings       []string `json:"warnings"`
}

func pushStrPtr(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

func (a *App) buildPushChannelsView(ctx context.Context, locale string) (pushChannelsView, error) {
	channels, cloud, err := a.loadPushChannelList(ctx, locale)
	if err != nil {
		return pushChannelsView{}, err
	}
	cloudState := "disconnected"
	if cloud.Connected {
		cloudState = "connected"
	} else if cloud.Pairing {
		cloudState = "pairing"
	}
	devices, err := a.pushRegisteredDevices(ctx, nil)
	if err != nil {
		return pushChannelsView{}, err
	}
	byTopic := map[string]int{}
	for _, d := range devices {
		byTopic[d.topic()]++
	}
	topics := make([]string, 0, len(byTopic))
	for t := range byTopic {
		topics = append(topics, t)
	}
	sort.Slice(topics, func(i, j int) bool {
		oi := topics[i] == pushOfficialTopic
		oj := topics[j] == pushOfficialTopic
		if oi != oj {
			return oi
		}
		return topics[i] < topics[j]
	})
	deviceCount := map[string]int{}
	uncovered := []pushUncoveredAppView{}
	for _, topic := range topics {
		candidates := pushRouteChannels(channels, topic, "alert")
		if len(candidates) > 0 {
			deviceCount[candidates[0].ID] += byTopic[topic]
		} else {
			uncovered = append(uncovered, pushUncoveredAppView{Topic: topic, DeviceCount: byTopic[topic]})
		}
	}
	views := make([]pushChannelView, 0, len(channels))
	for _, ch := range channels {
		state, text := pushChannelState(ch, cloudState, locale)
		rs := pushRuntimeStateFor(ch.ID)
		var lastSuccessStr *string
		if rs.LastSuccessAt != nil {
			v := formatAPIRaw(rs.LastSuccessAt.Format("2006-01-02 15:04:05.000000"))
			lastSuccessStr = &v
		}
		var lastErrPtr *string
		if rs.LastError != "" {
			lastErrPtr = &rs.LastError
		}
		var urlPtr *string
		if len(ch.URLs) > 0 {
			u := ch.URLs[0]
			urlPtr = &u
		}
		var authModePtr, softwarePtr *string
		if ch.Info != nil {
			authModePtr = pushStrPtr(ch.Info.AuthMode)
			softwarePtr = pushStrPtr(ch.Info.Software)
		}
		quota := pushQuotaView(ch, cloud.Limits, rs.Quota)
		views = append(views, pushChannelView{
			ID: ch.ID, Kind: ch.Kind, Name: ch.Name, Enabled: ch.Enabled,
			State: state, StatusText: text, URL: urlPtr, AuthMode: authModePtr,
			TokenHint: ch.TokenHint, Software: softwarePtr, Topics: ch.topics(),
			Quota: quota, LastSuccessAt: lastSuccessStr, LastError: lastErrPtr,
			DeviceCount: deviceCount[ch.ID],
		})
	}
	return pushChannelsView{CloudState: cloudState, Channels: views, Uncovered: uncovered}, nil
}

func pushChannelState(ch pushChannel, cloudState, locale string) (string, string) {
	rs := pushRuntimeStateFor(ch.ID)
	if !ch.Enabled {
		return "inactive", i18n.T(locale, "push.channels.disabled", nil)
	}
	if ch.Kind == "official" && cloudState != "connected" {
		text := ch.Problem
		if text == "" {
			text = i18n.T(locale, "push.channels.disconnected", nil)
		}
		return "inactive", text
	}
	if ch.Problem != "" {
		return "error", ch.Problem
	}
	if rs.Blocked {
		text := rs.BlockedMessage
		if rs.BlockedMessageKey != "" {
			text = i18n.T(locale, rs.BlockedMessageKey, rs.BlockedMessageParams)
		}
		if text == "" {
			text = i18n.T(locale, "push.channels.quotaExhausted", nil)
		}
		return "warning", text
	}
	if rs.ConsecutiveFailures > 0 {
		return "error", i18n.T(locale, "push.channels.lastFailure", map[string]any{"reason": rs.LastError})
	}
	return "ok", i18n.T(locale, "push.channels.ok", nil)
}

func pushQuotaIntOrNil(v any) any {
	if n, ok := decodeJSONNumberInt(v); ok {
		return n
	}
	return nil
}

func pushQuotaView(ch pushChannel, cloudLimits map[string]int, quota map[string]any) map[string]any {
	if quota != nil {
		if day, ok := quota["day"].(map[string]any); ok {
			expired := false
			if resetAt, hasReset := decodeJSONNumberInt(day["reset_at"]); hasReset && resetAt <= time.Now().Unix() {
				expired = true
			}
			if !expired {
				var resetAt any
				if n, ok := decodeJSONNumberInt(day["reset_at"]); ok {
					resetAt = time.Unix(n, 0).UTC().Format("2006-01-02T15:04:05")
				}
				return map[string]any{
					"limit":     pushQuotaIntOrNil(day["limit"]),
					"used":      pushQuotaIntOrNil(day["used"]),
					"remaining": pushQuotaIntOrNil(day["remaining"]),
					"reset_at":  resetAt,
				}
			}
		}
	}
	if ch.Kind == "official" {
		if lim, ok := cloudLimits["day"]; ok {
			return map[string]any{"limit": lim, "used": nil, "remaining": nil, "reset_at": nil}
		}
	}
	return nil
}

func (a *App) pushMatchedDevices(ctx context.Context, topics []string) (int, error) {
	if len(topics) == 0 {
		return 0, nil
	}
	devices, err := a.pushRegisteredDevices(ctx, nil)
	if err != nil {
		return 0, err
	}
	matched := 0
	for _, d := range devices {
		for _, t := range topics {
			if d.topic() == t {
				matched++
				break
			}
		}
	}
	return matched, nil
}

func (a *App) pushProbeRelay(ctx context.Context, rawURL, locale string) relayProbeView {
	trimmed := strings.TrimSpace(rawURL)
	normalized, key := pushNormalizeRelayURL(rawURL)
	if key != "" {
		msg := i18n.T(locale, key, nil)
		return relayProbeView{URL: trimmed, Reachable: false, Error: &msg, Topics: []string{}, Types: []string{}, Warnings: []string{}}
	}
	info, cerr := pushFetchRelayInfo(ctx, normalized, "", locale)
	if cerr != nil {
		msg := pushRelayErrorText(locale, cerr)
		return relayProbeView{URL: normalized, Reachable: false, Error: &msg, Topics: []string{}, Types: []string{}, Warnings: []string{}}
	}
	matched, _ := a.pushMatchedDevices(ctx, info.Topics)
	var errText *string
	if ikey, iparams := pushRelayIncompatibility(info); ikey != "" {
		msg := i18n.T(locale, ikey, iparams)
		errText = &msg
	}
	warnings := []string{}
	lan := pushIsLANURL(normalized)
	u, _ := url.Parse(normalized)
	if u != nil && u.Scheme == "http" && !lan {
		warnings = append(warnings, i18n.T(locale, "push.warnings.publicHttp", nil))
	}
	if info.AuthMode == "none" && !lan {
		warnings = append(warnings, i18n.T(locale, "push.warnings.publicNoAuth", nil))
	}
	if matched == 0 {
		sep := ", "
		if locale == "zh-Hans" {
			sep = "、"
		}
		apps := strings.Join(info.Topics, sep)
		if apps == "" {
			apps = i18n.T(locale, "push.warnings.undeclared", nil)
		}
		warnings = append(warnings, i18n.T(locale, "push.warnings.noDevices", map[string]any{"apps": apps}))
	}
	var software *string
	if info.Software != "" {
		v := info.Software
		software = &v
	}
	var authMode *string
	if info.AuthMode != "" {
		v := info.AuthMode
		authMode = &v
	}
	proto := info.Protocol
	topics := info.Topics
	if topics == nil {
		topics = []string{}
	}
	types := info.Types
	if types == nil {
		types = []string{}
	}
	return relayProbeView{
		URL: normalized, Reachable: true, Error: errText, Software: software,
		Protocol: &proto, AuthMode: authMode, Topics: topics, Types: types,
		MatchedDevices: matched, Warnings: warnings,
	}
}

// ---------------------------------------------------------------------------
// Routing
// ---------------------------------------------------------------------------

func (a *App) registerPushRoutes(r chi.Router) {
	r.Get("/api/v1/push/channels", a.handlePushChannelsGet)
	r.Put("/api/v1/push/channels/official", a.handlePushOfficialSet)
	r.Post("/api/v1/push/relays/probe", a.handlePushRelayProbe)
	r.Post("/api/v1/push/relays", a.handlePushRelayCreate)
	r.Patch("/api/v1/push/relays/{relay_id}", a.handlePushRelayUpdate)
	r.Delete("/api/v1/push/relays/{relay_id}", a.handlePushRelayDelete)
	r.Post("/api/v1/push/relays/{relay_id}/refresh", a.handlePushRelayRefresh)
	r.Get("/api/v1/push/images/{token}", a.handlePushImageGet)
	a.registerPushMeRoutes(r)
}

func (a *App) requirePushAdmin(w http.ResponseWriter, r *http.Request, locale string) (*auth.Principal, bool) {
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return nil, false
	}
	if !requireAdminPrincipal(w, r, p) {
		return nil, false
	}
	return p, true
}

// ---------------------------------------------------------------------------
// Admin: channels and relays
// ---------------------------------------------------------------------------

func (a *App) handlePushChannelsGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requirePushAdmin(w, r, locale); !ok {
		return
	}
	view, err := a.buildPushChannelsView(r.Context(), locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handlePushOfficialSet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if _, ok := a.requirePushAdmin(w, r, locale); !ok {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	raw, present := obj["enabled"]
	var enabled bool
	if !present {
		details = append(details, detail("missing", []string{"body", "enabled"}, "Field required", obj))
	} else if b, ok := raw.(bool); ok {
		enabled = b
	} else {
		details = append(details, detail("bool_parsing", []string{"body", "enabled"}, "Input should be a valid boolean", raw))
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	cfg, err := a.loadPushChannels(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	cfg.OfficialEnabled = enabled
	if err := a.savePushChannels(ctx, cfg); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if enabled {
		cloud := a.loadPushCloud(ctx)
		if cloud.Connected && len(cloud.Endpoints) > 0 {
			if info, cerr := pushFetchRelayInfo(ctx, cloud.Endpoints[0], "", locale); cerr == nil {
				cfg.OfficialInfo = info
				_ = a.savePushChannels(ctx, cfg)
			}
		}
	}
	view, err := a.buildPushChannelsView(ctx, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func parsePushOptString(obj map[string]any, key string, nullable bool, maxLen int, details *[]map[string]any) (*string, bool) {
	raw, present := obj[key]
	if !present {
		return nil, true
	}
	if raw == nil {
		if nullable {
			return nil, true
		}
		*details = append(*details, detail("string_type", []string{"body", key}, "Input should be a valid string", raw))
		return nil, false
	}
	s, ok := raw.(string)
	if !ok {
		*details = append(*details, detail("string_type", []string{"body", key}, "Input should be a valid string", raw))
		return nil, false
	}
	if len([]rune(s)) > maxLen {
		*details = append(*details, detail("string_too_long", []string{"body", key}, "String should have at most "+itoa(maxLen)+" characters", s))
		return nil, false
	}
	return &s, true
}

func parsePushReqString(obj map[string]any, key string, maxLen int, details *[]map[string]any) (string, bool) {
	raw, present := obj[key]
	if !present {
		*details = append(*details, detail("missing", []string{"body", key}, "Field required", obj))
		return "", false
	}
	s, ok := raw.(string)
	if !ok {
		*details = append(*details, detail("string_type", []string{"body", key}, "Input should be a valid string", raw))
		return "", false
	}
	if len([]rune(s)) > maxLen {
		*details = append(*details, detail("string_too_long", []string{"body", key}, "String should have at most "+itoa(maxLen)+" characters", s))
		return "", false
	}
	return s, true
}

func (a *App) handlePushRelayProbe(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if _, ok := a.requirePushAdmin(w, r, locale); !ok {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	rawURL, ok := parsePushReqString(obj, "url", 500, &details)
	if len(details) > 0 || !ok {
		validationError(w, r, locale, details)
		return
	}
	writeOK(w, a.pushProbeRelay(ctx, rawURL, locale), "success")
}

func (a *App) handlePushRelayCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if _, ok := a.requirePushAdmin(w, r, locale); !ok {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	rawURL, ok := parsePushReqString(obj, "url", 500, &details)
	nameVal := ""
	hasName := false
	if v, present := obj["name"]; present && v != nil {
		s, isStr := v.(string)
		if !isStr {
			details = append(details, detail("string_type", []string{"body", "name"}, "Input should be a valid string", v))
		} else if len([]rune(s)) > 64 {
			details = append(details, detail("string_too_long", []string{"body", "name"}, "String should have at most 64 characters", s))
		} else {
			nameVal = s
			hasName = true
		}
	}
	tokenPtr, _ := parsePushOptString(obj, "token", true, 500, &details)
	if len(details) > 0 || !ok {
		validationError(w, r, locale, details)
		return
	}
	_ = hasName
	normalized, key := pushNormalizeRelayURL(rawURL)
	if key != "" {
		writeAppError(w, r, locale, apperr.BadRequest(key, nil))
		return
	}
	cfg, err := a.loadPushChannels(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for _, rel := range cfg.Relays {
		if rel.URL == normalized {
			writeAppError(w, r, locale, apperr.BadRequest("errors.push.relayAlreadyAdded", nil))
			return
		}
	}
	token := ""
	if tokenPtr != nil {
		token = strings.TrimSpace(*tokenPtr)
	}
	info, err := pushCheckRelayInfo(ctx, normalized, token, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	name := strings.TrimSpace(nameVal)
	if name == "" {
		u, _ := url.Parse(normalized)
		if u != nil && u.Hostname() != "" {
			name = u.Hostname()
		} else {
			name = normalized
		}
	}
	if info.AuthMode == "none" {
		token = ""
	}
	nowStr := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	cfg.Relays = append(cfg.Relays, pushRelaySetting{
		ID: "r_" + pushRandomHex(6), Name: name, URL: normalized, Token: token,
		Enabled: true, Info: info, CreatedAt: &nowStr,
	})
	if err := a.savePushChannels(ctx, cfg); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.buildPushChannelsView(ctx, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "settings.appPush.relayAdded", nil))
}

func (a *App) handlePushRelayUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if _, ok := a.requirePushAdmin(w, r, locale); !ok {
		return
	}
	relayID := chi.URLParam(r, "relay_id")
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	namePtr, _ := parsePushOptString(obj, "name", true, 64, &details)
	urlPtr, _ := parsePushOptString(obj, "url", true, 500, &details)
	tokenPtr, _ := parsePushOptString(obj, "token", true, 500, &details)
	var enabledPtr *bool
	if v, present := obj["enabled"]; present && v != nil {
		if b, ok := v.(bool); ok {
			enabledPtr = &b
		} else {
			details = append(details, detail("bool_parsing", []string{"body", "enabled"}, "Input should be a valid boolean", v))
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	cfg, err := a.loadPushChannels(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	idx := -1
	for i := range cfg.Relays {
		if cfg.Relays[i].ID == relayID {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.push.relayMissing", nil))
		return
	}
	target := &cfg.Relays[idx]
	newToken := ""
	if tokenPtr != nil {
		newToken = strings.TrimSpace(*tokenPtr)
	}
	if newToken == "" {
		newToken = target.Token
	}
	newURL := target.URL
	if urlPtr != nil && strings.TrimSpace(*urlPtr) != "" {
		normalized, key := pushNormalizeRelayURL(*urlPtr)
		if key != "" {
			writeAppError(w, r, locale, apperr.BadRequest(key, nil))
			return
		}
		for i, rel := range cfg.Relays {
			if rel.URL == normalized && i != idx {
				writeAppError(w, r, locale, apperr.BadRequest("errors.push.relayAddressInUse", nil))
				return
			}
		}
		newURL = normalized
	}
	if newURL != target.URL || strings.TrimSpace(newToken) != "" && tokenPtr != nil {
		info, cerr := pushCheckRelayInfo(ctx, newURL, newToken, locale)
		if cerr != nil {
			writeAppError(w, r, locale, cerr)
			return
		}
		target.Info = info
		target.URL = newURL
		if info.AuthMode == "none" {
			target.Token = ""
		} else {
			target.Token = newToken
		}
		pushRuntimeMu.Lock()
		if rt := pushRuntime[relayID]; rt != nil {
			rt.ConsecutiveFailures = 0
		}
		pushRuntimeMu.Unlock()
	}
	if namePtr != nil {
		name := strings.TrimSpace(*namePtr)
		if name == "" {
			u, _ := url.Parse(target.URL)
			if u != nil && u.Hostname() != "" {
				name = u.Hostname()
			} else {
				name = target.URL
			}
		}
		target.Name = name
	}
	if enabledPtr != nil {
		target.Enabled = *enabledPtr
	}
	if err := a.savePushChannels(ctx, cfg); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.buildPushChannelsView(ctx, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handlePushRelayDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if _, ok := a.requirePushAdmin(w, r, locale); !ok {
		return
	}
	relayID := chi.URLParam(r, "relay_id")
	cfg, err := a.loadPushChannels(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	idx := -1
	for i := range cfg.Relays {
		if cfg.Relays[i].ID == relayID {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.push.relayMissing", nil))
		return
	}
	cfg.Relays = append(cfg.Relays[:idx], cfg.Relays[idx+1:]...)
	if err := a.savePushChannels(ctx, cfg); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.buildPushChannelsView(ctx, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "settings.appPush.relayDeleted", nil))
}

func (a *App) handlePushRelayRefresh(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if _, ok := a.requirePushAdmin(w, r, locale); !ok {
		return
	}
	relayID := chi.URLParam(r, "relay_id")
	cfg, err := a.loadPushChannels(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if relayID == pushOfficialID {
		cloud := a.loadPushCloud(ctx)
		if cloud.Connected && len(cloud.Endpoints) > 0 {
			if info, cerr := pushFetchRelayInfo(ctx, cloud.Endpoints[0], "", locale); cerr == nil {
				cfg.OfficialInfo = info
				_ = a.savePushChannels(ctx, cfg)
			}
		}
		view, verr := a.buildPushChannelsView(ctx, locale)
		if verr != nil {
			writeAppError(w, r, locale, verr)
			return
		}
		writeOK(w, view, "success")
		return
	}
	idx := -1
	for i := range cfg.Relays {
		if cfg.Relays[i].ID == relayID {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.push.relayMissing", nil))
		return
	}
	target := &cfg.Relays[idx]
	info, cerr := pushFetchRelayInfo(ctx, target.URL, "", locale)
	if cerr != nil {
		pushRuntimeFor(relayID).recordFailure(pushRelayErrorText(locale, cerr), cerr.Network)
		writeAppError(w, r, locale, apperr.BadRequest(cerr.Key, cerr.Params))
		return
	}
	target.Info = info
	if err := a.savePushChannels(ctx, cfg); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	pushRuntimeMu.Lock()
	if rt := pushRuntime[relayID]; rt != nil {
		rt.ConsecutiveFailures = 0
	}
	pushRuntimeMu.Unlock()
	view, err := a.buildPushChannelsView(ctx, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

// ---------------------------------------------------------------------------
// Public: signed push image
// ---------------------------------------------------------------------------

func pushTMDBImageBase() string {
	return strings.TrimRight(tmdb.ImageBaseURL(), "/") + "/"
}

func (a *App) resolvePushImage(ctx context.Context, token string) string {
	secret, err := a.Auth.GetSessionSecret(ctx)
	if err != nil {
		return ""
	}
	serializer := cryptox.NewURLSafeSerializer(secret, pushImageSalt)
	var payload map[string]any
	if err := serializer.Loads(token, &payload); err != nil {
		return ""
	}
	rawURL, _ := payload["u"].(string)
	exp, ok := decodeJSONNumberInt(payload["exp"])
	if !ok || rawURL == "" || exp < time.Now().Unix() {
		return ""
	}
	if !strings.HasPrefix(rawURL, pushTMDBImageBase()) {
		return ""
	}
	return rawURL
}

func (a *App) handlePushImageGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	token := chi.URLParam(r, "token")
	target := a.resolvePushImage(ctx, token)
	if target == "" {
		writeAppError(w, r, locale, apperr.NotFound("errors.push.imageMissing", nil))
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.push.imageMissing", nil))
		return
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.push.imageMissing", nil))
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		writeAppError(w, r, locale, apperr.NotFound("errors.push.imageMissing", nil))
		return
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if err != nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.push.imageMissing", nil))
		return
	}
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=604800")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
