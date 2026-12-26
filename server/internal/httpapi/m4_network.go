package httpapi

import (
	"context"
	"crypto/tls"
	"database/sql"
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
	"time"
	"unicode/utf8"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
	"github.com/movieclaw/movieclaw/server/internal/sites"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

const (
	networkEgressNamespace = "network.egress"
	defaultPypiIndex       = "https://pypi.org/simple"
	tsinghuaPypiIndex      = "https://pypi.tuna.tsinghua.edu.cn/simple"
	defaultCloudURL        = "https://api.movieclaw.io"
	defaultPushEndpoint    = "https://push.movieclaw.io"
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
	{"llm", "settings.network.services.llmLabel", "settings.network.services.llmHint"},
	{"web_search", "settings.network.services.webSearchLabel", "settings.network.services.webSearchHint"},
	{"telegram", "settings.network.services.telegramLabel", "settings.network.services.telegramHint"},
	{"discord", "settings.network.services.discordLabel", "settings.network.services.discordHint"},
	{"feishu", "settings.network.services.feishuLabel", "settings.network.services.feishuHint"},
	{"webhook", "settings.network.services.webhookLabel", "settings.network.services.webhookHint"},
	{"movieclaw_cloud", "settings.network.services.movieclawCloudLabel", "settings.network.services.movieclawCloudHint"},
	{"movieclaw_push", "settings.network.services.movieclawPushLabel", "settings.network.services.movieclawPushHint"},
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

// filterProxyServices drops services that never route through the proxy
// (Douban is always direct) and keeps an empty list non-nil for JSON output.
func filterProxyServices(list []string) []string {
	out := make([]string, 0, len(list))
	for _, service := range list {
		if service == "douban" {
			continue
		}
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
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT site_id FROM site_credential ORDER BY site_id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var siteID string
		if err := rows.Scan(&siteID); err != nil {
			return nil, err
		}
		label := siteID
		if cfg, ok := sites.Get(siteID); ok && cfg.DisplayName != "" {
			label = cfg.DisplayName
		}
		out = append(out, networkServiceOption{
			ID:          "site:" + siteID,
			Label:       label,
			Description: i18n.T(locale, "settings.network.services.siteHint", nil),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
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
	deduped := map[string]bool{}
	services := make([]string, 0, len(proxyServices))
	for _, s := range proxyServices {
		if s == "douban" || deduped[s] {
			continue
		}
		deduped[s] = true
		services = append(services, s)
	}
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

func egressHTTPClientForProxy(proxyURL *url.URL, timeout time.Duration, followRedirects bool, tlsConfig *tls.Config) *http.Client {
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
	client := &http.Client{Timeout: timeout, Transport: transport}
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

func (a *App) effectiveCloudURL() string {
	if v := strings.TrimSpace(os.Getenv("MOVIECLAW_CLOUD_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return defaultCloudURL
}

func (a *App) channelAccountCredentials(ctx context.Context, channelID string) (map[string]string, bool, error) {
	var token sql.NullString
	var baseURL string
	err := a.DB.SQL.QueryRowContext(ctx,
		"SELECT token, COALESCE(base_url, '') FROM channel_account WHERE channel_id = ? ORDER BY created_at LIMIT 1",
		channelID,
	).Scan(&token, &baseURL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	rawToken := ""
	if token.Valid {
		rawToken = token.String
	}
	plain, err := a.Box.Decrypt(rawToken)
	if err != nil {
		return nil, true, err
	}
	var parsed map[string]any
	if json.Unmarshal([]byte(plain), &parsed) == nil && parsed != nil {
		out := make(map[string]string, len(parsed))
		for k, v := range parsed {
			if s, ok := v.(string); ok {
				out[k] = s
			} else {
				out[k] = fmt.Sprint(v)
			}
		}
		return out, true, nil
	}
	legacy := map[string]string{"token": plain}
	if baseURL != "" {
		legacy["base_url"] = baseURL
	}
	return legacy, true, nil
}

func webSearchProbeURL(ctx context.Context, store interface {
	GetRaw(context.Context, string) (string, bool, error)
}) string {
	provider := ""
	if store != nil {
		if raw, ok, err := store.GetRaw(ctx, "agent.web_search"); err == nil && ok {
			var obj map[string]any
			if json.Unmarshal([]byte(raw), &obj) == nil {
				if s, ok := obj["provider"].(string); ok {
					provider = strings.ToLower(strings.TrimSpace(s))
				}
			}
		}
	}
	switch provider {
	case "exa":
		return "https://api.exa.ai/search"
	case "brave":
		return "https://api.search.brave.com/res/v1/web/search"
	default:
		return "https://api.tavily.com/search"
	}
}

var llmProviderPresetBaseURL = map[string]string{
	"bailian":       "https://dashscope.aliyuncs.com/compatible-mode/v1",
	"deepseek":      "https://api.deepseek.com",
	"glm":           "https://open.bigmodel.cn/api/paas/v4",
	"kimi":          "https://api.moonshot.cn/v1",
	"openai":        "https://api.openai.com/v1",
	"openai_compat": "",
}

func (a *App) llmProbeTarget(ctx context.Context) (string, map[string]string, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT name, provider_type, COALESCE(base_url, ''), api_key, COALESCE(user_agent, '') FROM llm_provider ORDER BY id`)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = rows.Close() }()
	type llmProviderRow struct {
		name, providerType, baseURL, apiKey, userAgent string
	}
	var list []llmProviderRow
	for rows.Next() {
		var row llmProviderRow
		if err := rows.Scan(&row.name, &row.providerType, &row.baseURL, &row.apiKey, &row.userAgent); err != nil {
			return "", nil, err
		}
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	if len(list) == 0 {
		return "", nil, apperr.BadRequest("errors.llm.providerRequired", nil)
	}
	chosen := list[0]
	if raw, ok, err := a.Store.GetRaw(ctx, "llm.defaults"); err == nil && ok && strings.TrimSpace(raw) != "" {
		var defaults struct {
			AgentModel *string `json:"agent_model"`
		}
		if json.Unmarshal([]byte(raw), &defaults) == nil && defaults.AgentModel != nil {
			ref := strings.TrimSpace(*defaults.AgentModel)
			if idx := strings.Index(ref, "/"); idx > 0 {
				providerName := ref[:idx]
				for _, row := range list {
					if row.name == providerName {
						chosen = row
						break
					}
				}
			}
		}
	}
	if chosen.providerType == "chatgpt" {
		return "", nil, apperr.BadRequest("errors.llm.chatgptNetworkProbe", nil)
	}
	base := strings.TrimSpace(chosen.baseURL)
	if base == "" {
		base = llmProviderPresetBaseURL[chosen.providerType]
	}
	if base == "" {
		return "", nil, apperr.BadRequest("errors.llm.endpointMissing", map[string]any{"name": chosen.name})
	}
	apiKey, err := a.Box.Decrypt(chosen.apiKey)
	if err != nil {
		return "", nil, err
	}
	headers := map[string]string{"Authorization": "Bearer " + apiKey}
	if ua := strings.TrimSpace(chosen.userAgent); ua != "" {
		headers["User-Agent"] = ua
	}
	return strings.TrimRight(base, "/") + "/models", headers, nil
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
	case "web_search":
		return webSearchProbeURL(ctx, a.Store), map[string]string{}, nil
	case "llm":
		return a.llmProbeTarget(ctx)
	case "telegram", "discord":
		channelName := "Telegram"
		if service == "discord" {
			channelName = "Discord"
		}
		creds, found, err := a.channelAccountCredentials(ctx, service)
		if !found {
			return "", nil, apperr.BadRequest("errors.network.botMissing", map[string]any{"channel": channelName})
		}
		if err != nil {
			return "", nil, apperr.BadRequest("errors.network.botCredentialsInvalid", map[string]any{"channel": channelName})
		}
		token := creds["token"]
		if service == "telegram" {
			return "https://api.telegram.org/bot" + token + "/getMe", map[string]string{}, nil
		}
		return "https://discord.com/api/v10/users/@me", map[string]string{"Authorization": "Bot " + token}, nil
	case "feishu":
		host := "open.feishu.cn"
		creds, found, err := a.channelAccountCredentials(ctx, "feishu")
		if found {
			if err != nil {
				return "", nil, apperr.BadRequest("errors.network.feishuCredentialsInvalid", nil)
			}
			webhookURL := creds["webhook_url"]
			if webhookURL == "" && creds["app_id"] == "" {
				webhookURL = creds["token"]
			}
			if parsed, perr := url.Parse(webhookURL); perr == nil && parsed.Hostname() != "" {
				host = parsed.Hostname()
			} else if strings.ToLower(creds["domain"]) == "lark" {
				host = "open.larksuite.com"
			}
		}
		return "https://" + host + "/", map[string]string{}, nil
	case "movieclaw_cloud":
		return a.effectiveCloudURL() + "/.well-known/movieclaw-cloud", map[string]string{}, nil
	case "movieclaw_push":
		channels, err := a.loadPushChannels(ctx)
		if err != nil {
			return "", nil, err
		}
		var urls []string
		if channels.OfficialEnabled {
			cloud := a.loadPushCloud(ctx)
			if len(cloud.Endpoints) > 0 {
				urls = append(urls, cloud.Endpoints...)
			} else if strings.TrimSpace(os.Getenv("MOVIECLAW_CLOUD_URL")) == "" || strings.TrimRight(strings.TrimSpace(os.Getenv("MOVIECLAW_CLOUD_URL")), "/") == defaultCloudURL {
				urls = append(urls, defaultPushEndpoint)
			}
		}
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
			"User-Agent": "movieclaw-updater",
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
	case "llm":
		switch status {
		case 200:
			return httpResult("settings.network.responses.validKey", nil)
		case 401, 403:
			return httpResult("settings.network.responses.invalidKey", nil)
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
	case "web_search":
		return httpResult("settings.network.responses.search", map[string]any{"status": status})
	case "github":
		switch status {
		case 200:
			return httpResult("settings.network.responses.updates", nil)
		case 403, 429:
			return httpResult("settings.network.responses.githubLimit", nil)
		default:
			return httpResult("settings.network.responses.http", map[string]any{"status": status})
		}
	case "movieclaw_cloud":
		if status == 200 {
			return httpResult("settings.network.responses.cloud", nil)
		}
	case "movieclaw_push":
		if status == 200 {
			return httpResult("settings.network.responses.push", nil)
		}
	case "telegram", "discord":
		if status == 401 || status == 403 || status == 404 {
			channel := "Telegram"
			if service == "discord" {
				channel = "Discord"
			}
			return httpResult("settings.network.responses.bot", map[string]any{"channel": channel})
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
