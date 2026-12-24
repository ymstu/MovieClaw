package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/buildinfo"
	"github.com/movieclaw/movieclaw/server/internal/events"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	webhookMaxRecordsPerEndpoint = 50
	webhookResponseMaxBytes      = 4096
)

var (
	webhookRequestTimeout = 10 * time.Second
	webhookDialTimeout    = 5 * time.Second
)

// ---------------------------------------------------------------------------
// Delivery records (in-memory ring buffer per endpoint, newest first)
// ---------------------------------------------------------------------------

type webhookDeliveryRecord struct {
	EventID     string
	Event       string
	StatusCode  *int
	DurationMs  int
	Attempts    int
	Error       string
	ErrorKey    string
	ErrorParams map[string]any
	At          time.Time
	Failed      bool
}

func (r webhookDeliveryRecord) ok() bool {
	return r.StatusCode != nil && *r.StatusCode >= 200 && *r.StatusCode < 300
}

func (r webhookDeliveryRecord) errorText(locale string) string {
	if r.ErrorKey == "" {
		return r.Error
	}
	text := i18n.T(locale, r.ErrorKey, resolveStoredParams(locale, r.ErrorParams))
	if r.ErrorKey == "settings.webhook.errors.requestFailed" {
		if runes := []rune(text); len(runes) > 200 {
			text = string(runes[:200])
		}
	}
	return text
}

type webhookDeliveryStore struct {
	mu      sync.Mutex
	records map[string][]webhookDeliveryRecord
}

func newWebhookDeliveryStore() *webhookDeliveryStore {
	return &webhookDeliveryStore{records: map[string][]webhookDeliveryRecord{}}
}

func (s *webhookDeliveryStore) record(endpointID string, rec webhookDeliveryRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := append(s.records[endpointID], rec)
	if len(list) > webhookMaxRecordsPerEndpoint {
		list = list[len(list)-webhookMaxRecordsPerEndpoint:]
	}
	s.records[endpointID] = list
}

func (s *webhookDeliveryStore) recent(endpointID string) []webhookDeliveryRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.records[endpointID]
	out := make([]webhookDeliveryRecord, 0, len(list))
	for i := len(list) - 1; i >= 0; i-- {
		out = append(out, list[i])
	}
	return out
}

// ---------------------------------------------------------------------------
// Delivery envelope, signing and outbound HTTP
// ---------------------------------------------------------------------------

type webhookDeliveryInfo struct {
	EventID    string
	Name       string
	OccurredAt string
	OriginKind string
	OriginID   string
	Attempt    int
}

type webhookOrigin struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type webhookServerBrief struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

type webhookEnvelope struct {
	ID         string             `json:"id"`
	Type       string             `json:"type"`
	Version    string             `json:"version"`
	OccurredAt string             `json:"occurred_at"`
	Origin     webhookOrigin      `json:"origin"`
	Server     webhookServerBrief `json:"server"`
	Data       any                `json:"data"`
}

type webhookServerInfo struct {
	ID       string
	Name     string
	Version  string
	URL      string
	Username string
}

func (a *App) webhookServerInfo(ctx context.Context) (webhookServerInfo, error) {
	compat, err := a.Store.GetJellyfinCompat(ctx)
	if err != nil {
		return webhookServerInfo{}, err
	}
	admin, err := a.Store.GetAdmin(ctx)
	if err != nil {
		return webhookServerInfo{}, err
	}
	return webhookServerInfo{
		ID:       compat.ServerID,
		Name:     compat.ServerName,
		Version:  buildinfo.Version,
		URL:      compat.PublishedServerURL,
		Username: admin.Username,
	}, nil
}

func webhookSign(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func webhookMovieclawRequest(message webhookEnvelope, secret, userAgent string) ([]byte, http.Header, error) {
	body, err := pyjson.Spaced(message)
	if err != nil {
		return nil, nil, err
	}
	headers := http.Header{}
	headers.Set("Content-Type", "application/json; charset=utf-8")
	headers.Set("User-Agent", userAgent)
	headers.Set("X-MovieClaw-Event", message.Type)
	headers.Set("X-MovieClaw-Event-Id", message.ID)
	if secret != "" {
		headers.Set("X-MovieClaw-Signature", webhookSign(body, secret))
	}
	return body, headers, nil
}

func webhookIPBlocked(ip net.IP, scope string) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if scope == "wan" {
		return !shareProxyIPGlobal(addr)
	}
	if addr.IsUnspecified() || addr.IsMulticast() || addr.IsInterfaceLocalMulticast() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return true
	}
	if addr.Is4() {
		b := addr.As4()
		if b[0] == 0 || b[0] >= 240 {
			return true
		}
	}
	return false
}

func webhookResolveAndCheck(ctx context.Context, host, scope string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		if webhookIPBlocked(ip, scope) {
			return nil, fmt.Errorf("target address %s is not allowed", ip.String())
		}
		return []net.IP{ip}, nil
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve host %q: %v", host, err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("resolve host %q: no addresses", host)
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		if webhookIPBlocked(addr.IP, scope) {
			return nil, fmt.Errorf("target address %s is not allowed", addr.IP.String())
		}
		ips = append(ips, addr.IP)
	}
	return ips, nil
}

func webhookValidateTarget(ctx context.Context, rawURL, scope string) (*url.URL, error) {
	rawURL = strings.TrimSpace(rawURL)
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %v", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("URL host is empty")
	}
	if u.User != nil {
		return nil, errors.New("URL credentials are not allowed")
	}
	if _, err := webhookResolveAndCheck(ctx, host, scope); err != nil {
		return nil, err
	}
	return u, nil
}

func webhookHTTPClient(scope string) (*http.Client, *http.Transport) {
	dialer := &net.Dialer{Timeout: webhookDialTimeout}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := webhookResolveAndCheck(ctx, host, scope)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr == nil {
				lastErr = errors.New("no reachable target address")
			}
			return nil, lastErr
		},
		TLSHandshakeTimeout:   webhookRequestTimeout,
		ResponseHeaderTimeout: webhookRequestTimeout,
		DisableKeepAlives:     true,
	}
	client := &http.Client{
		Timeout:   webhookRequestTimeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return client, transport
}

func (a *App) webhookPost(ctx context.Context, endpoint webhookEndpoint, body []byte, headers http.Header) (*int, string, map[string]any) {
	ctx, cancel := context.WithTimeout(ctx, webhookRequestTimeout)
	defer cancel()
	scope := endpoint.EgressScope
	if scope == "" {
		scope = "lan"
	}
	if _, err := webhookValidateTarget(ctx, endpoint.URL, scope); err != nil {
		return nil, "settings.webhook.errors.requestFailed", map[string]any{"reason": err.Error()}
	}
	client, transport := webhookHTTPClient(scope)
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.URL, bytes.NewReader(body))
	if err != nil {
		return nil, "settings.webhook.errors.requestFailed", map[string]any{"reason": err.Error()}
	}
	for k, values := range headers {
		for _, v := range values {
			req.Header.Set(k, v)
		}
	}
	for k, v := range endpoint.Headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "settings.webhook.errors.requestFailed", map[string]any{"reason": err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, webhookResponseMaxBytes))
	status := resp.StatusCode
	if status >= 200 && status < 300 {
		return &status, "", nil
	}
	return &status, "settings.webhook.errors.http", map[string]any{"status": status}
}

type webhookOutboundRequest struct {
	Body    []byte
	Headers http.Header
}

func webhookDataMap(data any) map[string]any {
	raw, err := json.Marshal(data)
	if err != nil {
		return map[string]any{}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return map[string]any{}
	}
	return out
}

func (a *App) webhookDeliver(ctx context.Context, endpoint webhookEndpoint, info webhookDeliveryInfo, data any, locale string) webhookDeliveryRecord {
	started := time.Now()
	record := webhookDeliveryRecord{
		EventID:  info.EventID,
		Event:    info.Name,
		Attempts: info.Attempt,
		At:       time.Now().UTC(),
	}
	server, err := a.webhookServerInfo(ctx)
	if err != nil {
		record.ErrorKey = "settings.webhook.errors.requestFailed"
		record.ErrorParams = map[string]any{"reason": err.Error()}
		record.Failed = true
		a.webhookDeliveries.record(endpoint.ID, record)
		return record
	}
	eventVersion := "1.0"
	if spec, ok := webhookEventByName(info.Name); ok {
		eventVersion = spec.Version
	}
	var requests []webhookOutboundRequest
	if endpoint.Format == "jellyfin" {
		if strings.TrimSpace(endpoint.Template) == "" {
			record.ErrorKey = "settings.webhook.errors.templateMissing"
			a.webhookDeliveries.record(endpoint.ID, record)
			return record
		}
		rendered, err := a.webhookJellyfinRender(ctx, info, webhookDataMap(data), server, endpoint.Template)
		if err != nil {
			record.ErrorKey = "settings.webhook.errors.templateFailed"
			var tmplErr *webhookTemplateError
			if errors.As(err, &tmplErr) && tmplErr.Key != "" {
				record.ErrorParams = map[string]any{
					"reason": map[string]any{"message_key": tmplErr.Key, "params": tmplErr.Params},
				}
			} else {
				record.ErrorParams = map[string]any{"reason": err.Error()}
			}
			record.Failed = false
			a.webhookDeliveries.record(endpoint.ID, record)
			return record
		}
		if len(rendered) == 0 {
			return record
		}
		requests = rendered
	} else {
		message := webhookEnvelope{
			ID:         info.EventID,
			Type:       info.Name,
			Version:    eventVersion,
			OccurredAt: info.OccurredAt,
			Origin:     webhookOrigin{Kind: info.OriginKind, ID: info.OriginID},
			Server:     webhookServerBrief{ID: server.ID, Name: server.Name, Version: server.Version},
			Data:       data,
		}
		agent := "MovieClaw/" + server.Version
		body, headers, err := webhookMovieclawRequest(message, endpoint.Secret, agent)
		if err != nil {
			record.ErrorKey = "settings.webhook.errors.templateFailed"
			record.ErrorParams = map[string]any{"reason": err.Error()}
			a.webhookDeliveries.record(endpoint.ID, record)
			return record
		}
		requests = []webhookOutboundRequest{{Body: body, Headers: headers}}
	}
	for _, outbound := range requests {
		status, key, params := a.webhookPost(ctx, endpoint, outbound.Body, outbound.Headers)
		record.StatusCode = status
		record.ErrorKey = key
		record.ErrorParams = params
		if !record.ok() {
			break
		}
	}
	record.Failed = !record.ok()
	record.DurationMs = int(time.Since(started).Milliseconds())
	record.At = time.Now().UTC()
	a.webhookDeliveries.record(endpoint.ID, record)
	return record
}

// ---------------------------------------------------------------------------
// Sample event (webhook.test)
// ---------------------------------------------------------------------------

type webhookSampleMedia struct {
	ID            int     `json:"id"`
	Kind          string  `json:"kind"`
	Title         string  `json:"title"`
	OriginalTitle string  `json:"original_title"`
	Year          int     `json:"year"`
	TmdbID        *int    `json:"tmdb_id"`
	ImdbID        *string `json:"imdb_id"`
}

type webhookSampleUnit struct {
	Season  int `json:"season"`
	Episode int `json:"episode"`
}

type webhookSampleClient struct {
	Name       string  `json:"name"`
	DeviceName *string `json:"device_name"`
	DeviceID   *string `json:"device_id"`
	Version    *string `json:"version"`
}

type webhookSamplePlayback struct {
	MemberID       int                 `json:"member_id"`
	Media          webhookSampleMedia  `json:"media"`
	Unit           webhookSampleUnit   `json:"unit"`
	FileID         *int                `json:"file_id"`
	PositionMs     *int                `json:"position_ms"`
	DurationMs     *int                `json:"duration_ms"`
	Played         bool                `json:"played"`
	PlayCount      int                 `json:"play_count"`
	Client         webhookSampleClient `json:"client"`
	WatchSourceIDs []string            `json:"watch_source_ids"`
	Completed      bool                `json:"completed"`
}

func webhookSampleData(locale string) webhookSamplePlayback {
	position := 3_120_000
	duration := 3_300_000
	return webhookSamplePlayback{
		MemberID: 0,
		Media: webhookSampleMedia{
			ID:            0,
			Kind:          "tv",
			Title:         i18n.T(locale, "settings.webhook.sampleTitle", nil),
			OriginalTitle: "Sample Show",
			Year:          2011,
		},
		Unit:           webhookSampleUnit{Season: 2, Episode: 4},
		PositionMs:     &position,
		DurationMs:     &duration,
		Played:         true,
		PlayCount:      1,
		Client:         webhookSampleClient{Name: i18n.T(locale, "settings.webhook.sampleClient", nil)},
		WatchSourceIDs: []string{},
		Completed:      true,
	}
}

func (a *App) webhookDeliverTest(ctx context.Context, endpoint webhookEndpoint, locale string) webhookDeliveryRecord {
	info := webhookDeliveryInfo{
		EventID:    events.NewID(),
		Name:       "webhook.test",
		OccurredAt: settings.FormatAPITime(time.Now().UTC()),
		OriginKind: "admin",
		OriginID:   "0",
		Attempt:    1,
	}
	return a.webhookDeliver(ctx, endpoint, info, webhookSampleData(locale), locale)
}
