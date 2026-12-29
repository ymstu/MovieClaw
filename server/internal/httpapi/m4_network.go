package httpapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/amby/amby/server/internal/apperr"
	"github.com/amby/amby/server/internal/cryptox"
	"github.com/amby/amby/server/internal/i18n"
	"github.com/amby/amby/server/internal/pyjson"
	"github.com/amby/amby/server/internal/scrapeconf"
	"github.com/amby/amby/server/internal/sites"
	"github.com/amby/amby/server/internal/tmdb"
)

const (
	networkEgressNamespace = "network.egress"
	defaultPypiIndex       = "https://pypi.org/simple"
	tsinghuaPypiIndex      = "https://pypi.tuna.tsinghua.edu.cn/simple"
)

type networkEgressSetting struct {
	ProxyMode        string   `json:"proxy_mode"`
	ProxyURL         string   `json:"proxy_url"`
	ProxyServices    []string `json:"proxy_services"`
	TMDBAPIBaseURL   string   `json:"tmdb_api_base_url"`
	TMDBImageBaseURL string   `json:"tmdb_image_base_url"`
	DoubanAPIBaseURL string   `json:"douban_api_base_url"`
	PypiIndexURL     string   `json:"pypi_index_url"`
}

func defaultNetworkEgressSetting() networkEgressSetting {
	return networkEgressSetting{
		ProxyMode:     "env",
		ProxyServices: []string{"tmdb", "image", "fanart", "github"},
	}
}

type networkServiceOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

var networkBuiltinServices = []struct {
	ID       string
	LabelKey string
	DescKey  string
}{
	{"tmdb", "settings.network.services.tmdbLabel", "settings.network.services.tmdbHint"},
	{"image", "settings.network.services.imageLabel", "settings.network.services.imageHint"},
	{"fanart", "settings.network.services.fanartLabel", "settings.network.services.fanartHint"},
	{"webhook", "settings.network.services.webhookLabel", "settings.network.services.webhookHint"},
	{"amby_push", "settings.network.services.ambyPushLabel", "settings.network.services.ambyPushHint"},
	{"pypi", "settings.network.services.pypiLabel", "settings.network.services.pypiHint"},
	{"github", "settings.network.services.githubLabel", "settings.network.services.githubHint"},
}

type networkConfigView struct {
	ProxyMode        string                 `json:"proxy_mode"`
	ProxyURL         string                 `json:"proxy_url"`
	ProxyServices    []string               `json:"proxy_services"`
	TMDBAPIBaseURL   string                 `json:"tmdb_api_base_url"`
	TMDBImageBaseURL string                 `json:"tmdb_image_base_url"`
	DoubanAPIBaseURL string                 `json:"douban_api_base_url"`
	PypiIndexURL     string                 `json:"pypi_index_url"`
	Services         []networkServiceOption `json:"services"`
	MirrorDefaults   map[string]string      `json:"mirror_defaults"`
	PypiIndexPresets map[string]string      `json:"pypi_index_presets"`
	EnvProxyDetected string                 `json:"env_proxy_detected"`
}

type networkTestResult struct {
	Ok            bool           `json:"ok"`
	LatencyMS     *int           `json:"latency_ms"`
	Message       string         `json:"message"`
	MessageKey    *string        `json:"message_key"`
	MessageParams map[string]any `json:"message_params"`
}

func (a *App) loadNetworkEgressSetting(ctx context.Context) (networkEgressSetting, error) {
	setting := defaultNetworkEgressSetting()
	raw, ok, err := a.Store.GetRaw(ctx, networkEgressNamespace)
	if err != nil {
		return setting, err
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return setting, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return setting, nil
	}
	if v, ok := obj["proxy_mode"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil && s != "" {
			setting.ProxyMode = s
		}
	}
	if v, ok := obj["proxy_url"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil {
			if s != "" && cryptox.IsEncrypted(s) {
				plain, derr := a.Box.Decrypt(s)
				if derr != nil {
					return setting, derr
				}
				s = plain
			}
			setting.ProxyURL = s
		}
	}
	if v, ok := obj["proxy_services"]; ok {
		var list []string
		if json.Unmarshal(v, &list) == nil {
			setting.ProxyServices = filterProxyServices(list)
		}
	}
	if v, ok := obj["tmdb_api_base_url"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil {
			setting.TMDBAPIBaseURL = s
		}
	}
	if v, ok := obj["tmdb_image_base_url"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil {
			setting.TMDBImageBaseURL = s
		}
	}
	if v, ok := obj["douban_api_base_url"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil {
			setting.DoubanAPIBaseURL = s
		}
	}
	if v, ok := obj["pypi_index_url"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil {
			setting.PypiIndexURL = s
		}
	}
	return setting, nil
}

func normalizeProxyService(service string) string {
	switch service {
	case "movieclaw_push":
		return "amby_push"
	case "douban", "amby_cloud", "movieclaw_cloud":
		return ""
	}
	return service
}

// filterProxyServices drops services that never route through the proxy
// (Douban is always direct), maps legacy names and deduplicates while keeping
// an empty list non-nil for JSON output.
func filterProxyServices(list []string) []string {
	out := make([]string, 0, len(list))
	seen := make(map[string]bool, len(list))
	for _, service := range list {
		service = normalizeProxyService(service)
		if service == "" || seen[service] {
			continue
		}
		seen[service] = true
		out = append(out, service)
	}
	return out
}

func (a *App) saveNetworkEgressSetting(ctx context.Context, setting networkEgressSetting) error {
	stored := setting
	if stored.ProxyServices == nil {
		stored.ProxyServices = []string{}
	}
	if stored.ProxyURL != "" && !cryptox.IsEncrypted(stored.ProxyURL) {
		enc, err := a.Box.Encrypt(stored.ProxyURL)
		if err != nil {
			return err
		}
		stored.ProxyURL = enc
	}
	raw, err := pyjson.Spaced(stored)
	if err != nil {
		return err
	}
	return a.Store.SetRaw(ctx, networkEgressNamespace, string(raw))
}

func envProxyURL() string {
	for _, name := range []string{"ALL_PROXY", "all_proxy", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}

func (a *App) networkMirrorDefaults() map[string]string {
	api := strings.TrimSpace(os.Getenv("TMDB_API_BASE_URL"))
	if api == "" {
		api = a.Cfg.TMDBAPIBaseURL
	}
	image := strings.TrimSpace(os.Getenv("TMDB_IMAGE_BASE_URL"))
	if image == "" {
		image = a.Cfg.TMDBImageBaseURL
	}
	douban := strings.TrimSpace(os.Getenv("DOUBAN_API_BASE_URL"))
	if douban == "" {
		douban = a.Cfg.DoubanAPIBaseURL
	}
	return map[string]string{
		"tmdb_api_base_url":   tmdb.NormalizeBaseURL(api, "/3"),
		"tmdb_image_base_url": tmdb.NormalizeBaseURL(image, "/t/p"),
		"douban_api_base_url": strings.TrimRight(douban, "/"),
		"pypi_index_url":      defaultPypiIndex,
	}
}

func (a *App) networkServiceCatalog(ctx context.Context, locale string) ([]networkServiceOption, error) {
	out := make([]networkServiceOption, 0, len(networkBuiltinServices)+4)
	for _, item := range networkBuiltinServices {
		out = append(out, networkServiceOption{
			ID:          item.ID,
			Label:       i18n.T(locale, item.LabelKey, nil),
			Description: i18n.T(locale, item.DescKey, nil),
		})
	}
	for _, cfg := range sites.List() {
		out = append(out, networkServiceOption{
			ID:          "site:" + cfg.SiteID,
			Label:       cfg.DisplayName,
			Description: i18n.T(locale, "settings.network.services.siteHint", nil),
		})
	}
	return out, nil
}

func (a *App) buildNetworkConfigView(ctx context.Context, locale string) (networkConfigView, error) {
	setting, err := a.loadNetworkEgressSetting(ctx)
	if err != nil {
		return networkConfigView{}, err
	}
	catalog, err := a.networkServiceCatalog(ctx, locale)
	if err != nil {
		return networkConfigView{}, err
	}
	services := setting.ProxyServices
	if services == nil {
		services = []string{}
	}
	return networkConfigView{
		ProxyMode:        setting.ProxyMode,
		ProxyURL:         setting.ProxyURL,
		ProxyServices:    services,
		TMDBAPIBaseURL:   setting.TMDBAPIBaseURL,
		TMDBImageBaseURL: setting.TMDBImageBaseURL,
		DoubanAPIBaseURL: setting.DoubanAPIBaseURL,
		PypiIndexURL:     setting.PypiIndexURL,
		Services:         catalog,
		MirrorDefaults:   a.networkMirrorDefaults(),
		PypiIndexPresets: map[string]string{
			"PyPI": defaultPypiIndex,
			i18n.T(locale, "settings.network.services.tsinghua", nil): tsinghuaPypiIndex,
		},
		EnvProxyDetected: envProxyURL(),
	}, nil
}

func (a *App) configureUpdateProxy() {
	if a.Update == nil || a.Update.Client == nil {
		return
	}
	var transport *http.Transport
	if base, ok := a.Update.Client.Transport.(*http.Transport); ok && base != nil {
		transport = base.Clone()
	} else if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		return parseNetworkProxyURL(a.egressProxyURL(req.Context(), "github", false)), nil
	}
	a.Update.Client.Transport = transport
}

func (a *App) handleNetworkConfigGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	view, err := a.buildNetworkConfigView(r.Context(), locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func networkParseStringField(obj map[string]any, key, def string, details *[]map[string]any) string {
	raw, present := obj[key]
	if !present {
		return def
	}
	s, ok := raw.(string)
	if !ok {
		*details = append(*details, detail("string_type", []string{"body", key}, "Input should be a valid string", raw))
		return def
	}
	return s
}

func networkParseStringListField(obj map[string]any, key string, details *[]map[string]any) []string {
	out := []string{}
	raw, present := obj[key]
	if !present {
		return out
	}
	arr, ok := raw.([]any)
	if !ok {
		*details = append(*details, detail("list_type", []string{"body", key}, "Input should be a valid list", raw))
		return out
	}
	for i, item := range arr {
		s, ok := item.(string)
		if !ok {
			*details = append(*details, detail("string_type", []string{"body", key, fmt.Sprint(i)}, "Input should be a valid string", item))
			continue
		}
		out = append(out, s)
	}
	return out
}

func networkURLScheme(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Scheme)
}

func networkReference(key string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{"message_key": key, "params": params}
}

func (a *App) handleNetworkConfigPut(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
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
	var details []map[string]any
	proxyMode := "env"
	if raw, present := obj["proxy_mode"]; present {
		s, ok := raw.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", "proxy_mode"}, "Input should be a valid string", raw))
		} else if s != "off" && s != "env" && s != "manual" {
			details = append(details, detail("literal_error", []string{"body", "proxy_mode"}, "Input should be 'off', 'env' or 'manual'", raw))
		} else {
			proxyMode = s
		}
	}
	proxyURL := networkParseStringField(obj, "proxy_url", "", &details)
	proxyServices := networkParseStringListField(obj, "proxy_services", &details)
	tmdbAPI := networkParseStringField(obj, "tmdb_api_base_url", "", &details)
	tmdbImage := networkParseStringField(obj, "tmdb_image_base_url", "", &details)
	douban := networkParseStringField(obj, "douban_api_base_url", "", &details)
	var pypiPtr *string
	if raw, present := obj["pypi_index_url"]; present && raw != nil {
		s, ok := raw.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", "pypi_index_url"}, "Input should be a valid string", raw))
		} else {
			pypiPtr = &s
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	tmdbAPI = tmdb.NormalizeBaseURL(tmdbAPI, "/3")
	tmdbImage = tmdb.NormalizeBaseURL(tmdbImage, "/t/p")

	if proxyMode == "manual" {
		trimmedProxy := strings.TrimSpace(proxyURL)
		if trimmedProxy == "" {
			writeAppError(w, r, locale, apperr.BadRequest("errors.network.proxyRequired", nil))
			return
		}
		scheme := networkURLScheme(trimmedProxy)
		if scheme != "http" && scheme != "https" && scheme != "socks5" && scheme != "socks5h" {
			var schemeParam any = scheme
			if scheme == "" {
				schemeParam = networkReference("common.value.missing", nil)
			}
			writeAppError(w, r, locale, apperr.BadRequest("errors.network.proxySchemeInvalid", map[string]any{
				"scheme":    schemeParam,
				"supported": "http/https/socks5/socks5h",
			}))
			return
		}
	}
	checkMirror := func(nameKey, value string) bool {
		value = strings.TrimSpace(value)
		if value == "" {
			return true
		}
		scheme := networkURLScheme(value)
		if scheme != "http" && scheme != "https" {
			writeAppError(w, r, locale, apperr.BadRequest("errors.network.httpUrlRequired", map[string]any{
				"name": networkReference(nameKey, nil),
			}))
			return false
		}
		return true
	}
	if !checkMirror("settings.network.services.tmdbApi", tmdbAPI) ||
		!checkMirror("settings.network.services.tmdbImage", tmdbImage) ||
		!checkMirror("settings.network.services.doubanApi", douban) ||
		!checkMirror("settings.network.services.packageIndex", func() string {
			if pypiPtr != nil {
				return *pypiPtr
			}
			return ""
		}()) {
		return
	}
	current, err := a.loadNetworkEgressSetting(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	pypiValue := current.PypiIndexURL
	if pypiPtr != nil {
		pypiValue = strings.TrimRight(strings.TrimSpace(*pypiPtr), "/")
	}
	services := filterProxyServices(proxyServices)
	sort.Strings(services)
	saved := networkEgressSetting{
		ProxyMode:        proxyMode,
		ProxyURL:         strings.TrimSpace(proxyURL),
		ProxyServices:    services,
		TMDBAPIBaseURL:   strings.TrimSpace(tmdbAPI),
		TMDBImageBaseURL: strings.TrimSpace(tmdbImage),
		DoubanAPIBaseURL: strings.TrimSpace(douban),
		PypiIndexURL:     pypiValue,
	}
	if err := a.saveNetworkEgressSetting(r.Context(), saved); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.buildNetworkConfigView(r.Context(), locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

// ---------------------------------------------------------------------------
// Egress helpers
// ---------------------------------------------------------------------------

func parseNetworkProxyURL(raw string) *url.URL {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
		return u
	default:
		return nil
	}
}

func (a *App) egressProxyURL(ctx context.Context, service string, scopeLAN bool) string {
	// 豆瓣永远直连：即使旧配置里还留着 douban，也不能走代理。
	if scopeLAN || service == "douban" {
		return ""
	}
	setting, err := a.loadNetworkEgressSetting(ctx)
	if err != nil {
		return ""
	}
	switch setting.ProxyMode {
	case "off":
		return ""
	case "manual":
		for _, s := range setting.ProxyServices {
			if s == service {
				return strings.TrimSpace(setting.ProxyURL)
			}
		}
		return ""
	case "env":
		for _, s := range setting.ProxyServices {
			if s == service {
				return envProxyURL()
			}
		}
		return ""
	default:
		return ""
	}
}

// 出站 HTTP 客户端按代理与 TLS 配置复用 transport，保留到代理 / 图床的 keep-alive
// 连接：每次新建 transport 会为每张未缓存图片重新做 TCP + TLS 握手（经代理约 0.6s），
// 复用后同一图床的后续请求直接走现有连接（~0.15s）。
var egressTransportPool = struct {
	sync.Mutex
	transports map[string]*http.Transport
}{transports: map[string]*http.Transport{}}

func egressTransportCacheKey(proxyURL *url.URL, tlsConfig *tls.Config) string {
	proxy := ""
	if proxyURL != nil {
		proxy = proxyURL.String()
	}
	if tlsConfig == nil {
		return proxy + "|"
	}
	return fmt.Sprintf("%s|%d|%t|%s|%v", proxy, tlsConfig.MinVersion, tlsConfig.InsecureSkipVerify, tlsConfig.ServerName, tlsConfig.CipherSuites)
}

func egressTransportForProxy(proxyURL *url.URL, tlsConfig *tls.Config) *http.Transport {
	key := egressTransportCacheKey(proxyURL, tlsConfig)
	egressTransportPool.Lock()
	defer egressTransportPool.Unlock()
	if transport, ok := egressTransportPool.transports[key]; ok {
		return transport
	}
	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.Proxy = nil
	if proxyURL != nil {
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	if tlsConfig != nil {
		transport.TLSClientConfig = tlsConfig
	}
	transport.MaxIdleConnsPerHost = 16
	egressTransportPool.transports[key] = transport
	return transport
}

func egressHTTPClientForProxy(proxyURL *url.URL, timeout time.Duration, followRedirects bool, tlsConfig *tls.Config) *http.Client {
	client := &http.Client{Timeout: timeout, Transport: egressTransportForProxy(proxyURL, tlsConfig)}
	if !followRedirects {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	return client
}

func (a *App) egressHTTPClient(ctx context.Context, service string, timeout time.Duration, followRedirects bool, tlsConfig *tls.Config) *http.Client {
	proxyURL := parseNetworkProxyURL(a.egressProxyURL(ctx, service, false))
	return egressHTTPClientForProxy(proxyURL, timeout, followRedirects, tlsConfig)
}

// ---------------------------------------------------------------------------
// Connectivity probes
// ---------------------------------------------------------------------------

var networkProbeClientFactory = func(a *App, ctx context.Context, service string) *http.Client {
	return a.egressHTTPClient(ctx, service, 10*time.Second, true, nil)
}

func (a *App) effectivePypiIndexURL(ctx context.Context) string {
	setting, err := a.loadNetworkEgressSetting(ctx)
	if err == nil {
		if v := strings.TrimSpace(setting.PypiIndexURL); v != "" {
			return v
		}
	}
	return defaultPypiIndex
}

func (a *App) networkProbeTarget(ctx context.Context, service string) (string, map[string]string, error) {
	switch service {
	case "tmdb":
		base := strings.TrimRight(a.discoverEffectiveTMDBAPIBaseURL(ctx), "/")
		probeURL := base + "/configuration"
		headers := map[string]string{}
		key := os.Getenv("TMDB_API_KEY")
		if strings.HasPrefix(key, "eyJ") {
			headers["Authorization"] = "Bearer " + key
		} else if key != "" {
			probeURL += "?api_key=" + url.QueryEscape(key)
		}
		return probeURL, headers, nil
	case "douban":
		base := strings.TrimRight(a.discoverEffectiveDoubanBaseURL(ctx), "/")
		return base + "/subject_collection/movie_hot_gaia/items?start=0&count=1", map[string]string{
			"User-Agent": "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X)",
			"Referer":    "https://m.douban.com/movie/",
		}, nil
	case "image":
		return a.discoverEffectiveTMDBImageBaseURL(ctx), map[string]string{}, nil
	case "fanart":
		key := ""
		if setting, err := scrapeconf.LoadFanart(ctx, a.Store); err == nil {
			key = setting.APIKey
		}
		headers := map[string]string{}
		if key != "" {
			headers["api-key"] = key
		}
		return "https://webservice.fanart.tv/v3/movies/550", headers, nil
	case "amby_push":
		channels, err := a.loadPushChannels(ctx)
		if err != nil {
			return "", nil, err
		}
		var urls []string
		for _, relay := range channels.Relays {
			if relay.Enabled && strings.TrimSpace(relay.URL) != "" && !pushIsLANURL(relay.URL) {
				urls = append(urls, relay.URL)
			}
		}
		if len(urls) == 0 {
			return "", nil, apperr.BadRequest("errors.network.relayNotAffected", nil)
		}
		return strings.TrimRight(urls[0], "/") + "/v1/info", map[string]string{}, nil
	case "webhook":
		setting, err := a.loadWebhookSetting(ctx)
		if err != nil {
			return "", nil, err
		}
		for _, ep := range setting.Endpoints {
			if ep.Enabled && strings.TrimSpace(ep.URL) != "" {
				headers := map[string]string{}
				for k, v := range ep.Headers {
					headers[k] = v
				}
				return ep.URL, headers, nil
			}
		}
		return "", nil, apperr.BadRequest("errors.network.webhookMissing", nil)
	case "github":
		probeURL := strings.TrimRight(a.Cfg.UpdateAPIBaseURL, "/") + "/repos/" + a.Cfg.UpdateRepo + "/releases?per_page=1"
		headers := map[string]string{
			"Accept":     "application/vnd.github+json",
			"User-Agent": "amby-updater",
		}
		if a.Update != nil {
			if prefs, err := a.Update.LoadPrefs(ctx); err == nil {
				if token := strings.TrimSpace(prefs.GithubToken); token != "" {
					headers["Authorization"] = "Bearer " + token
				}
			}
		}
		return probeURL, headers, nil
	case "pypi":
		index := a.effectivePypiIndexURL(ctx)
		return strings.TrimRight(index, "/") + "/pip/", map[string]string{
			"Accept": "application/vnd.pypi.simple.v1+json, text/html;q=0.1",
		}, nil
	default:
		if strings.HasPrefix(service, "site:") {
			siteID := strings.TrimPrefix(service, "site:")
			if cfg, ok := sites.Get(siteID); ok {
				return cfg.BaseURL, map[string]string{}, nil
			}
			return "", nil, apperr.BadRequest("errors.network.siteUnknown", map[string]any{"id": siteID})
		}
		return "", nil, apperr.BadRequest("errors.network.serviceUnknown", map[string]any{"service": service})
	}
}

func networkProbeResult(locale string, ok bool, latency *int, key string, params map[string]any) networkTestResult {
	if params == nil {
		params = map[string]any{}
	}
	msg := i18n.T(locale, key, resolveStoredParams(locale, params))
	return networkTestResult{
		Ok:            ok,
		LatencyMS:     latency,
		Message:       msg,
		MessageKey:    &key,
		MessageParams: params,
	}
}

func (a *App) classifyNetworkProbe(ctx context.Context, service string, status int, locale string) networkTestResult {
	httpResult := func(key string, params map[string]any) networkTestResult {
		return networkProbeResult(locale, true, nil, key, params)
	}
	switch service {
	case "tmdb":
		switch status {
		case 200:
			return httpResult("settings.network.responses.validKey", nil)
		case 401:
			return httpResult("settings.network.responses.invalidTmdbKey", nil)
		default:
			return httpResult("settings.network.responses.http", map[string]any{"status": status})
		}
	case "fanart":
		key := ""
		if setting, err := scrapeconf.LoadFanart(ctx, a.Store); err == nil {
			key = setting.APIKey
		}
		switch {
		case status == 200:
			return httpResult("settings.network.responses.validKey", nil)
		case status == 401 && key == "":
			return httpResult("settings.network.responses.missingFanartKey", nil)
		case status == 401:
			return httpResult("settings.network.responses.invalidFanartKey", nil)
		default:
			return httpResult("settings.network.responses.http", map[string]any{"status": status})
		}
	case "github":
		switch status {
		case 200:
			return httpResult("settings.network.responses.updates", nil)
		case 403, 429:
			return httpResult("settings.network.responses.githubLimit", nil)
		default:
			return httpResult("settings.network.responses.http", map[string]any{"status": status})
		}
	case "amby_push":
		if status == 200 {
			return httpResult("settings.network.responses.push", nil)
		}
	}
	return httpResult("settings.network.responses.http", map[string]any{"status": status})
}

func networkProbeTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func networkProbeErrorText(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err.Error()
	}
	return err.Error()
}

func networkProbeFailureKind(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		switch opErr.Op {
		case "dial":
			return "ConnectError"
		case "read":
			return "ReadError"
		case "write":
			return "WriteError"
		}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "ConnectError"
	}
	return "ConnectError"
}

func (a *App) handleNetworkTest(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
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
	rawService, present := obj["service"]
	if !present {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "service"}, "Field required", nil)})
		return
	}
	service, ok := rawService.(string)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("string_type", []string{"body", "service"}, "Input should be a valid string", rawService)})
		return
	}
	if utf8.RuneCountInString(service) < 1 {
		validationError(w, r, locale, []map[string]any{detail("string_too_short", []string{"body", "service"}, "String should have at least 1 character", service)})
		return
	}
	if utf8.RuneCountInString(service) > 100 {
		validationError(w, r, locale, []map[string]any{detail("string_too_long", []string{"body", "service"}, "String should have at most 100 characters", service)})
		return
	}
	service = strings.TrimSpace(service)
	ctx := r.Context()
	target, headers, err := a.networkProbeTarget(ctx, service)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		result := networkProbeResult(locale, false, nil, "settings.network.responses.failed", map[string]any{"kind": "ConnectError", "error": err.Error()})
		writeOK(w, result, "success")
		return
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := networkProbeClientFactory(a, ctx, service)
	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		if networkProbeTimeout(err) {
			writeOK(w, networkProbeResult(locale, false, nil, "settings.network.responses.timeout", nil), "success")
			return
		}
		writeOK(w, networkProbeResult(locale, false, nil, "settings.network.responses.failed", map[string]any{
			"kind":  networkProbeFailureKind(err),
			"error": networkProbeErrorText(err),
		}), "success")
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	latency := int(time.Since(started).Milliseconds())
	result := a.classifyNetworkProbe(ctx, service, resp.StatusCode, locale)
	result.LatencyMS = &latency
	writeOK(w, result, "success")
}

var _ = cryptox.IsEncrypted

// libraryTMDBClient builds the TMDB client used by library scan/scrape so it
// honors the "tmdb" egress proxy and base URL overrides from Settings → Network.
func (a *App) libraryTMDBClient(ctx context.Context) *tmdb.Client {
	return &tmdb.Client{
		HTTP:         a.egressHTTPClient(ctx, "tmdb", 15*time.Second, true, nil),
		BaseURL:      a.discoverEffectiveTMDBAPIBaseURL(ctx),
		ImageBaseURL: a.discoverEffectiveTMDBImageBaseURL(ctx),
	}
}
