package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/pansou"
	"github.com/movieclaw/movieclaw/server/internal/pluginhost"
)

func (a *App) registerPanSouRoutes(r chi.Router) {
	r.Get("/api/v1/pansou/status", a.handlePanSouStatus)
	r.Post("/api/v1/pansou/search", a.handlePanSouSearch)
}

func (a *App) panSouConfig(ctx context.Context) (pansou.Config, bool, bool) {
	// Returns (config, enabled, configured).
	if a.PluginHost == nil {
		return pansou.Config{}, false, false
	}
	if !a.PluginHost.IsBuiltinEnabled(ctx, pluginhost.BuiltinPanSou) {
		return pansou.Config{}, false, false
	}
	values, err := a.PluginHost.BuiltinConfig(ctx, pluginhost.BuiltinPanSou)
	if err != nil {
		return pansou.Config{}, true, false
	}
	cfg := pansou.Config{
		BaseURL:    stringSetting(values, "base_url"),
		CloudTypes: settingStringList(values, "cloud_types"),
	}
	if seconds := numberSetting(values, "timeout_seconds"); seconds > 0 {
		cfg.Timeout = time.Duration(seconds * float64(time.Second))
	}
	configured := cfg.BaseURL != ""
	return cfg, true, configured
}

func settingStringList(values map[string]any, key string) []string {
	raw, ok := values[key]
	if !ok || raw == nil {
		return nil
	}
	var items []string
	switch v := raw.(type) {
	case []string:
		items = v
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				items = append(items, s)
			}
		}
	case string:
		items = strings.FieldsFunc(v, func(r rune) bool {
			return r == ',' || r == '，' || r == '\n' || r == '\r'
		})
	}
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		value := strings.ToLower(strings.TrimSpace(item))
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func (a *App) handlePanSouStatus(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	cfg, enabled, configured := a.panSouConfig(r.Context())
	cloudTypes := cfg.CloudTypes
	if cloudTypes == nil {
		cloudTypes = []string{}
	}
	data := map[string]any{
		"enabled":     enabled,
		"configured":  configured,
		"cloud_types": cloudTypes,
	}
	writeOK(w, data, "")
}

func (a *App) handlePanSouSearch(w http.ResponseWriter, r *http.Request) {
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
		Keyword string `json:"keyword"`
		Query   string `json:"query"`
		KW      string `json:"kw"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("pansou.errors.invalidRequest", nil))
		return
	}
	keyword := strings.TrimSpace(req.Keyword)
	if keyword == "" {
		keyword = strings.TrimSpace(req.Query)
	}
	if keyword == "" {
		keyword = strings.TrimSpace(req.KW)
	}
	if keyword == "" {
		writeAppError(w, r, locale, apperr.BadRequest("pansou.errors.invalidRequest", nil))
		return
	}
	cfg, enabled, configured := a.panSouConfig(r.Context())
	if !enabled {
		writeAppError(w, r, locale, apperr.New(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "pansou.errors.disabled", nil))
		return
	}
	if !configured {
		writeAppError(w, r, locale, apperr.BadRequest("pansou.errors.notConfigured", nil))
		return
	}
	client := pansou.NewClient(cfg)
	result, err := client.Search(r.Context(), keyword)
	if err != nil {
		writeAppError(w, r, locale, apperr.New(http.StatusBadGateway, "PANSOU_UPSTREAM_ERROR", "pansou.errors.upstream", map[string]any{
			"reason": truncateNanShareError(err.Error()),
		}))
		return
	}
	writeOK(w, result, "")
}
