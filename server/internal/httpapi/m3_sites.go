package httpapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/sites"
)

// btSitesNamespace stores the enabled/verification state of built-in BT sites.
const btSitesNamespace = "sites.bt"

// btBrowserUserAgent is sent to public BT sites, which reject bare API clients.
const btBrowserUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"

// siteVerifyBaseURL is a test seam for the site verification upstream.
var siteVerifyBaseURL = func(cfg sites.SiteConfig) string { return cfg.BaseURL }

type btSiteState struct {
	Enabled        bool   `json:"enabled"`
	Status         string `json:"status"`
	LastVerifiedAt string `json:"last_verified_at,omitempty"`
	LastCheckedAt  string `json:"last_checked_at,omitempty"`
	LastError      string `json:"last_error,omitempty"`
	CreatedAt      string `json:"created_at,omitempty"`
	UpdatedAt      string `json:"updated_at,omitempty"`
}

type btSitesSetting struct {
	Sites map[string]btSiteState `json:"sites"`
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (a *App) registerSiteRoutes(r chi.Router) {
	r.Get("/api/v1/sites/catalog", a.handleSiteCatalog)
	r.Get("/api/v1/sites", a.handleSitesList)
	r.Get("/api/v1/sites/{site_id}", a.handleSiteShow)
	r.Patch("/api/v1/sites/{site_id}/status", a.handleSiteStatus)
	r.Post("/api/v1/sites/{site_id}/verify", a.handleSiteVerify)
	r.Post("/api/v1/sites/{site_id}/resolve-download", a.handleSiteResolveDownload)
}

type siteView struct {
	SiteID         string  `json:"site_id"`
	DisplayName    string  `json:"display_name"`
	BaseURL        string  `json:"base_url"`
	WebBaseURL     string  `json:"web_base_url"`
	AuthType       string  `json:"auth_type"`
	Enabled        bool    `json:"enabled"`
	Status         string  `json:"status"`
	Usable         bool    `json:"usable"`
	LastVerifiedAt *string `json:"last_verified_at"`
	LastCheckedAt  *string `json:"last_checked_at"`
	LastError      *string `json:"last_error"`
	CreatedAt      *string `json:"created_at"`
	UpdatedAt      *string `json:"updated_at"`
}

func (a *App) loadBTSiteStates(ctx context.Context) (map[string]btSiteState, error) {
	raw, ok, err := a.Store.GetRaw(ctx, btSitesNamespace)
	if err != nil {
		return nil, err
	}
	out := map[string]btSiteState{}
	if !ok || strings.TrimSpace(raw) == "" {
		return out, nil
	}
	var setting btSitesSetting
	if err := json.Unmarshal([]byte(raw), &setting); err != nil {
		return out, nil
	}
	if setting.Sites != nil {
		out = setting.Sites
	}
	return out, nil
}

func (a *App) saveBTSiteStates(ctx context.Context, states map[string]btSiteState) error {
	raw, err := json.Marshal(btSitesSetting{Sites: states})
	if err != nil {
		return err
	}
	return a.Store.SetRaw(ctx, btSitesNamespace, string(raw))
}

func btSiteStateOrDefault(states map[string]btSiteState, siteID string) btSiteState {
	if st, ok := states[siteID]; ok {
		if st.Status == "" {
			st.Status = "active"
		}
		return st
	}
	return btSiteState{Enabled: true, Status: "active"}
}

// enabledBTSites returns the set of built-in BT sites that are enabled and
// usable. Sites default to enabled so search works out of the box.
func (a *App) enabledBTSites(ctx context.Context) (map[string]bool, error) {
	states, err := a.loadBTSiteStates(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, cfg := range sites.List() {
		st := btSiteStateOrDefault(states, cfg.SiteID)
		if st.Enabled && st.Status == "active" {
			out[cfg.SiteID] = true
		}
	}
	return out, nil
}

// siteUsable reports whether a built-in site exists and is currently usable.
func (a *App) siteUsable(ctx context.Context, siteID string) (usable bool, known bool, err error) {
	if _, ok := sites.Get(siteID); !ok {
		return false, false, nil
	}
	states, err := a.loadBTSiteStates(ctx)
	if err != nil {
		return false, true, err
	}
	st := btSiteStateOrDefault(states, siteID)
	return st.Enabled && st.Status == "active", true, nil
}

func siteViewFor(cfg sites.SiteConfig, st btSiteState) *siteView {
	v := &siteView{
		SiteID: cfg.SiteID, DisplayName: cfg.DisplayName, BaseURL: cfg.BaseURL, WebBaseURL: cfg.WebBaseURL,
		AuthType: "none", Enabled: st.Enabled, Status: st.Status, Usable: st.Enabled && st.Status == "active",
	}
	if st.LastVerifiedAt != "" {
		s := st.LastVerifiedAt
		v.LastVerifiedAt = &s
	}
	if st.LastCheckedAt != "" {
		s := st.LastCheckedAt
		v.LastCheckedAt = &s
	}
	if st.LastError != "" {
		s := st.LastError
		v.LastError = &s
	}
	if st.CreatedAt != "" {
		s := st.CreatedAt
		v.CreatedAt = &s
	}
	if st.UpdatedAt != "" {
		s := st.UpdatedAt
		v.UpdatedAt = &s
	}
	return v
}

func (a *App) btSiteHTTPClient(ctx context.Context, cfg sites.SiteConfig, timeout time.Duration, followRedirects bool) *http.Client {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	service := "site:" + cfg.SiteID
	// UHDC夸克 is a virtual detail-panel site backed by the same upstream as
	// UHDC, so it follows the UHDC site proxy toggle.
	if cfg.SiteID == "uhdc_quark" {
		service = "site:uhdc"
	}
	return a.egressHTTPClient(ctx, service, timeout, followRedirects, tlsCfg)
}

func (a *App) handleSiteCatalog(w http.ResponseWriter, r *http.Request) {
	items := []map[string]any{}
	for _, cfg := range sites.List() {
		items = append(items, map[string]any{
			"site_id": cfg.SiteID, "display_name": cfg.DisplayName, "base_url": cfg.BaseURL,
			"supported_auth_types": []map[string]any{},
		})
	}
	writeOK(w, items, "success")
}

func (a *App) handleSitesList(w http.ResponseWriter, r *http.Request) {
	states, err := a.loadBTSiteStates(r.Context())
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return
	}
	views := []*siteView{}
	for _, cfg := range sites.List() {
		views = append(views, siteViewFor(cfg, btSiteStateOrDefault(states, cfg.SiteID)))
	}
	writeOK(w, views, "success")
}

func (a *App) handleSiteShow(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	siteID := chi.URLParam(r, "site_id")
	cfg, ok := sites.Get(siteID)
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.sites.notConfigured", map[string]any{"id": siteID}))
		return
	}
	states, err := a.loadBTSiteStates(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, siteViewFor(cfg, btSiteStateOrDefault(states, siteID)), "success")
}

func (a *App) handleSiteStatus(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	siteID := chi.URLParam(r, "site_id")
	cfg, ok := sites.Get(siteID)
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.sites.notConfigured", map[string]any{"id": siteID}))
		return
	}
	body, _ := readBody(r)
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	b, isBool := obj["enabled"].(bool)
	if _, present := obj["enabled"]; !present || !isBool {
		validationError(w, r, locale, []map[string]any{detail("bool_type", []string{"body", "enabled"}, "Input should be a valid boolean", obj["enabled"])})
		return
	}
	states, err := a.loadBTSiteStates(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	st := btSiteStateOrDefault(states, siteID)
	now := settings.FormatAPITime(nowUTC())
	st.Enabled = b
	if st.CreatedAt == "" {
		st.CreatedAt = now
	}
	st.UpdatedAt = now
	states[siteID] = st
	if err := a.saveBTSiteStates(ctx, states); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, siteViewFor(cfg, st), "success")
}

func (a *App) handleSiteResolveDownload(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	siteID := chi.URLParam(r, "site_id")
	cfg, ok := sites.Get(siteID)
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.sites.notConfigured", map[string]any{"id": siteID}))
		return
	}
	body, _ := readBody(r)
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	pageURL, _ := obj["url"].(string)
	pageURL = strings.TrimSpace(pageURL)
	if pageURL == "" {
		validationError(w, r, locale, []map[string]any{detail("string_type", []string{"body", "url"}, "Input should be a valid string", obj["url"])})
		return
	}
	usable, _, err := a.siteUsable(ctx, siteID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !usable {
		writeAppError(w, r, locale, apperr.Conflict("errors.sites.accessDisabled", map[string]any{"site": siteID}))
		return
	}
	var link, extra string
	if cfg.Framework == "uhdc" {
		link, extra, err = a.resolveUhdcLink(ctx, cfg, pageURL)
	} else {
		link, err = a.resolveSiteMagnet(ctx, cfg, pageURL)
	}
	if err != nil {
		writeAppError(w, r, locale, &apperr.Error{Status: http.StatusBadGateway, Code: "SITE_RESOLVE_FAILED", Message: err.Error()})
		return
	}
	writeOK(w, map[string]any{"url": link, "extra": extra}, "")
}

func (a *App) verifyBTSite(ctx context.Context, cfg sites.SiteConfig) (string, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(siteVerifyBaseURL(cfg), "/")+"/", nil)
	if err != nil {
		return "failed", "errors.siteDiagnostic.network"
	}
	req.Header.Set("User-Agent", btBrowserUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	client := a.btSiteHTTPClient(ctx, cfg, 20*time.Second, true)
	resp, err := client.Do(req)
	if err != nil {
		return "failed", "errors.siteDiagnostic.network"
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 400:
		return "active", ""
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return "failed", "errors.siteDiagnostic.forbidden"
	case resp.StatusCode == http.StatusTooManyRequests:
		return "failed", "errors.siteDiagnostic.rateLimited"
	case resp.StatusCode >= 500:
		return "failed", "errors.siteDiagnostic.unavailable"
	default:
		return "failed", "errors.siteDiagnostic.http"
	}
}

func (a *App) handleSiteVerify(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	siteID := chi.URLParam(r, "site_id")
	cfg, ok := sites.Get(siteID)
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.sites.notConfigured", map[string]any{"id": siteID}))
		return
	}
	status, errKey := a.verifyBTSite(ctx, cfg)
	states, err := a.loadBTSiteStates(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	st := btSiteStateOrDefault(states, siteID)
	now := settings.FormatAPITime(nowUTC())
	if st.CreatedAt == "" {
		st.CreatedAt = now
	}
	st.Status = status
	st.LastCheckedAt = now
	st.UpdatedAt = now
	if status == "active" {
		st.LastVerifiedAt = now
		st.LastError = ""
	} else {
		st.LastError = errKey
	}
	states[siteID] = st
	if err := a.saveBTSiteStates(ctx, states); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, siteViewFor(cfg, st), i18n.T(locale, "settings.sites.retested", nil))
}
