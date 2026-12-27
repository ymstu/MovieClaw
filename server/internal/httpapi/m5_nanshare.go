package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/nanshare"
	"github.com/movieclaw/movieclaw/server/internal/pluginhost"
)

func (a *App) registerNanShareRoutes(r chi.Router) {
	r.Get("/api/v1/nanshare/status", a.handleNanShareStatus)
	r.Post("/api/v1/nanshare/re0/search", a.handleNanShareRe0Search)
	r.Post("/api/v1/nanshare/re0/share-files", a.handleNanShareRe0ShareFiles)
}

func (a *App) nanShareConfig(ctx context.Context) (nanshare.Config, bool, bool) {
	// Returns (config, enabled, configured).
	if a.PluginHost == nil {
		return nanshare.Config{}, false, false
	}
	if !a.PluginHost.IsBuiltinEnabled(ctx, pluginhost.BuiltinNanShareRe0) {
		return nanshare.Config{}, false, false
	}
	values, err := a.PluginHost.BuiltinConfig(ctx, pluginhost.BuiltinNanShareRe0)
	if err != nil {
		return nanshare.Config{}, true, false
	}
	cfg := nanshare.Config{
		BaseURL:     stringSetting(values, "base_url"),
		Username:    stringSetting(values, "username"),
		Password:    rawStringSetting(values, "password"),
		AccountName: stringSetting(values, "account_name"),
	}
	if seconds := numberSetting(values, "timeout_seconds"); seconds > 0 {
		cfg.Timeout = time.Duration(seconds * float64(time.Second))
	}
	configured := cfg.BaseURL != "" && cfg.Username != "" && cfg.Password != ""
	return cfg, true, configured
}

func stringSetting(values map[string]any, key string) string {
	if v, ok := values[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func rawStringSetting(values map[string]any, key string) string {
	if v, ok := values[key].(string); ok {
		return v
	}
	return ""
}

func numberSetting(values map[string]any, key string) float64 {
	switch v := values[key].(type) {
	case float64:
		return v
	case float32:
		return float64(v)
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case json.Number:
		f, _ := v.Float64()
		return f
	}
	return 0
}

func (a *App) handleNanShareStatus(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	cfg, enabled, configured := a.nanShareConfig(r.Context())
	data := map[string]any{
		"enabled":      enabled,
		"configured":   configured,
		"account_name": cfg.AccountName,
	}
	writeOK(w, data, "")
}

func (a *App) handleNanShareRe0Search(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var req struct {
		TMDBID    int64  `json:"tmdb_id"`
		MediaType string `json:"media_type"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("nanshare.errors.invalidRequest", nil))
		return
	}
	req.MediaType = strings.ToLower(strings.TrimSpace(req.MediaType))
	if req.TMDBID <= 0 || (req.MediaType != "movie" && req.MediaType != "tv") {
		writeAppError(w, r, locale, apperr.BadRequest("nanshare.errors.invalidRequest", nil))
		return
	}
	cfg, enabled, configured := a.nanShareConfig(r.Context())
	if !enabled {
		writeAppError(w, r, locale, apperr.New(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "nanshare.errors.disabled", nil))
		return
	}
	if !configured {
		writeAppError(w, r, locale, apperr.BadRequest("nanshare.errors.notConfigured", nil))
		return
	}
	client := nanshare.NewClient(cfg)
	result, err := client.SearchRe0(r.Context(), req.TMDBID, req.MediaType)
	if err != nil {
		writeAppError(w, r, locale, apperr.New(http.StatusBadGateway, "NANSHARE_UPSTREAM_ERROR", "nanshare.errors.upstream", map[string]any{
			"reason": truncateNanShareError(err.Error()),
		}))
		return
	}
	writeOK(w, result, "")
}

func (a *App) handleNanShareRe0ShareFiles(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var req struct {
		Source  string   `json:"source"`
		PanType string   `json:"pan_type"`
		Links   []string `json:"links"`
		Slug    string   `json:"slug"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("nanshare.errors.invalidRequest", nil))
		return
	}
	links := make([]string, 0, len(req.Links))
	for _, link := range req.Links {
		if t := strings.TrimSpace(link); t != "" {
			links = append(links, t)
		}
	}
	slug := strings.TrimSpace(req.Slug)
	if len(links) == 0 && slug == "" {
		writeAppError(w, r, locale, apperr.BadRequest("nanshare.errors.invalidRequest", nil))
		return
	}
	cfg, enabled, configured := a.nanShareConfig(r.Context())
	if !enabled {
		writeAppError(w, r, locale, apperr.New(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "nanshare.errors.disabled", nil))
		return
	}
	if !configured {
		writeAppError(w, r, locale, apperr.BadRequest("nanshare.errors.notConfigured", nil))
		return
	}
	client := nanshare.NewClient(cfg)
	result, err := client.ShareFiles(r.Context(), req.Source, req.PanType, links, slug)
	if err != nil {
		writeAppError(w, r, locale, apperr.New(http.StatusBadGateway, "NANSHARE_UPSTREAM_ERROR", "nanshare.errors.upstream", map[string]any{
			"reason": truncateNanShareError(err.Error()),
		}))
		return
	}
	writeOK(w, result, "")
}

func truncateNanShareError(s string) string {
	const max = 200
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}
