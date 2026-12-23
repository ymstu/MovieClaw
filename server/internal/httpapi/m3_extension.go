package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/sites"
)

const extensionSyncNamespace = "extension.sync"

func (a *App) registerExtensionRoutes(r chi.Router) {
	r.Get("/api/v1/extension/ping", a.handleExtensionPing)
	r.Get("/api/v1/extension/sites", a.handleExtensionSites)
	r.Post("/api/v1/extension/cookies", a.handleExtensionCookies)
	r.Get("/api/v1/extension/token", a.handleExtensionTokenGet)
	r.Post("/api/v1/extension/token", a.handleExtensionTokenCreate)
	r.Delete("/api/v1/extension/token", a.handleExtensionTokenRevoke)
}

type extensionSyncSetting struct {
	TokenEnc  string `json:"token,omitempty"`
	Token     string `json:"-"`
	CreatedAt string `json:"created_at,omitempty"`
}

func (a *App) getExtensionSync(ctx context.Context) (extensionSyncSetting, error) {
	raw, ok, err := a.Store.GetRaw(ctx, extensionSyncNamespace)
	if err != nil || !ok {
		return extensionSyncSetting{}, err
	}
	var out extensionSyncSetting
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return extensionSyncSetting{}, nil
	}
	if out.TokenEnc != "" {
		if plain, derr := a.Box.Decrypt(out.TokenEnc); derr == nil {
			out.Token = plain
		}
	}
	return out, nil
}

func (a *App) saveExtensionSync(ctx context.Context, token string) (extensionSyncSetting, error) {
	setting := extensionSyncSetting{}
	if token != "" {
		enc, err := a.Box.Encrypt(token)
		if err != nil {
			return setting, err
		}
		setting.TokenEnc = enc
		setting.Token = token
		setting.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	raw, _ := json.Marshal(map[string]any{"token": setting.TokenEnc, "created_at": setting.CreatedAt})
	if err := a.Store.SetRaw(ctx, extensionSyncNamespace, string(raw)); err != nil {
		return setting, err
	}
	return setting, nil
}

func bearerToken(r *http.Request) string {
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
		return strings.TrimSpace(authz[7:])
	}
	return ""
}

func (a *App) requireSyncToken(w http.ResponseWriter, r *http.Request) bool {
	locale := localeFrom(r)
	setting, err := a.getExtensionSync(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return false
	}
	if setting.Token == "" {
		writeAppError(w, r, locale, apperr.Unauthorized("errors.auth.syncDisabled", nil))
		return false
	}
	provided := bearerToken(r)
	if provided == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(setting.Token)) != 1 {
		writeAppError(w, r, locale, apperr.Unauthorized("errors.auth.syncTokenInvalid", nil))
		return false
	}
	return true
}

func (a *App) handleExtensionPing(w http.ResponseWriter, r *http.Request) {
	if !a.requireSyncToken(w, r) {
		return
	}
	writeOK(w, map[string]any{"ok": true, "app_name": a.Cfg.AppName}, "")
}

func siteCatalogDomain(cfg sites.SiteConfig) string {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return ""
	}
	return sites.RegistrableDomain(u.Hostname())
}

func findSiteByDomain(host string) (sites.SiteConfig, bool) {
	target := sites.RegistrableDomain(host)
	if target == "" {
		return sites.SiteConfig{}, false
	}
	for _, cfg := range sites.List() {
		if siteCatalogDomain(cfg) == target {
			return cfg, true
		}
	}
	return sites.SiteConfig{}, false
}

func (a *App) handleExtensionSites(w http.ResponseWriter, r *http.Request) {
	if !a.requireSyncToken(w, r) {
		return
	}
	ctx := r.Context()
	type cred struct {
		status  string
		enabled bool
	}
	configured := map[string]cred{}
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT site_id, status, enabled FROM site_credential")
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return
	}
	for rows.Next() {
		var sid, status string
		var enabled int
		if err := rows.Scan(&sid, &status, &enabled); err != nil {
			_ = rows.Close()
			writeAppError(w, r, localeFrom(r), err)
			return
		}
		configured[sid] = cred{status: status, enabled: enabled != 0}
	}
	_ = rows.Close()
	out := []map[string]any{}
	for _, cfg := range sites.List() {
		if !sites.AuthTypeSupported(cfg, "cookie") {
			continue
		}
		c, ok := configured[cfg.SiteID]
		var status any
		if ok {
			status = c.status
		}
		out = append(out, map[string]any{
			"site_id": cfg.SiteID, "display_name": cfg.DisplayName, "domain": siteCatalogDomain(cfg),
			"configured": ok, "status": status, "usable": ok && c.enabled && c.status == "active",
		})
	}
	writeOK(w, out, "")
}

func (a *App) handleExtensionCookies(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !a.requireSyncToken(w, r) {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	domain, _ := obj["domain"].(string)
	cookie, _ := obj["cookie"].(string)
	if _, ok := obj["domain"]; !ok || strings.TrimSpace(domain) == "" {
		details = append(details, detail("missing", []string{"body", "domain"}, "Field required", nil))
	}
	if _, ok := obj["cookie"]; !ok || strings.TrimSpace(cookie) == "" {
		details = append(details, detail("missing", []string{"body", "cookie"}, "Field required", nil))
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	cfg, ok := findSiteByDomain(domain)
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.extension.siteUnsupported", map[string]any{"domain": domain}))
		return
	}
	p := &sitePayload{SiteID: cfg.SiteID, AuthType: "cookie"}
	p.Cookie = &cookie
	view, err := a.configureSite(ctx, cfg.SiteID, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if view.Enabled {
		if err := a.startSiteVerification(ctx, cfg.SiteID); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if v, err := a.siteViewFromRow(ctx, cfg.SiteID); err == nil && v != nil {
			view = v
		}
		a.verifySiteAsync(cfg.SiteID)
	}
	writeOK(w, map[string]any{
		"site_id": cfg.SiteID, "display_name": cfg.DisplayName, "domain": domain,
		"status": view.Status, "usable": view.Enabled && view.Status == "active",
	}, i18n.T(locale, "settings.extension.cookieReceived", nil))
}

func (a *App) syncTokenView(ctx context.Context) (map[string]any, error) {
	setting, err := a.getExtensionSync(ctx)
	if err != nil {
		return nil, err
	}
	var token any
	var created any
	if setting.Token != "" {
		token = setting.Token
	}
	if setting.CreatedAt != "" {
		created = setting.CreatedAt
	}
	return map[string]any{"enabled": setting.Token != "", "token": token, "created_at": created}, nil
}

func (a *App) handleExtensionTokenGet(w http.ResponseWriter, r *http.Request) {
	if !requireAdminPrincipal(w, r, principalFromContext(r.Context())) {
		return
	}
	view, err := a.syncTokenView(r.Context())
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return
	}
	writeOK(w, view, "")
}

func (a *App) handleExtensionTokenCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !requireAdminPrincipal(w, r, principalFromContext(ctx)) {
		return
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	if _, err := a.saveExtensionSync(ctx, token); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.syncTokenView(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "settings.extension.tokenRotated", nil))
}

func (a *App) handleExtensionTokenRevoke(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !requireAdminPrincipal(w, r, principalFromContext(ctx)) {
		return
	}
	if _, err := a.saveExtensionSync(ctx, ""); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.syncTokenView(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "settings.extension.disabled", nil))
}

var _ = sql.ErrNoRows
var _ = errors.Is
