package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

const maxWasmPackageUpload = 32 << 20

func (a *App) registerWasmPluginRoutes(r chi.Router) {
	r.Get("/api/v1/wasm-plugins", a.handleWasmPluginsList)
	r.Get("/api/v1/wasm-plugins/{plugin_id}", a.handleWasmPluginGet)
	r.Put("/api/v1/wasm-plugins/{plugin_id}/enabled", a.handleWasmPluginEnabled)
	r.Get("/api/v1/wasm-plugins/{plugin_id}/settings", a.handleWasmPluginSettingsGet)
	r.Put("/api/v1/wasm-plugins/{plugin_id}/settings", a.handleWasmPluginSettingsPut)
	r.Post("/api/v1/wasm-plugins/{plugin_id}/settings/reset", a.handleWasmPluginSettingsReset)
	r.Delete("/api/v1/wasm-plugins/{plugin_id}/settings", a.handleWasmPluginSettingsReset)
	r.Post("/api/v1/wasm-plugins/packages", a.handleWasmPluginPackageUpload)
	r.Post("/api/v1/wasm-plugins/packages/{plugin_id}/approve", a.handleWasmPluginApprove)
	r.Delete("/api/v1/wasm-plugins/{plugin_id}", a.handleWasmPluginUninstall)
	r.Post("/api/v1/wasm-plugins/{plugin_id}/rollback", a.handleWasmPluginRollback)
	r.Get("/api/v1/wasm-plugins/{plugin_id}/logs", a.handleWasmPluginLogs)
	r.Get("/api/v1/wasm-plugins/{plugin_id}/dead-letters", a.handleWasmPluginDeadLetters)
	r.Post("/api/v1/wasm-plugins/{plugin_id}/dead-letters/{letter_id}/replay", a.handleWasmPluginDeadLetterReplay)
	r.Get("/api/v1/wasm-plugins/{plugin_id}/web", a.handleWasmPluginWeb)
	r.Get("/api/v1/wasm-plugins/{plugin_id}/web/*", a.handleWasmPluginWeb)
}

func (a *App) requireWasmAdmin(w http.ResponseWriter, r *http.Request, locale string) (*auth.Principal, bool) {
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return nil, false
	}
	if !requireAdminPrincipal(w, r, p) {
		return nil, false
	}
	return p, true
}

func (a *App) handleWasmPluginsList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	views, err := a.PluginHost.List(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"items": views}, "")
}

func (a *App) handleWasmPluginGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	view, err := a.PluginHost.Get(r.Context(), chi.URLParam(r, "plugin_id"))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "")
}

func (a *App) handleWasmPluginPackageUpload(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxWasmPackageUpload+(1<<20))
	var filename string
	var data []byte
	var rawManifest, rawSig string
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(strings.ToLower(ct), "multipart/form-data") {
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeAppError(w, r, locale, apperr.BadRequest("wasmPlugins.errors.packageTooLarge", map[string]any{"path": ""}))
				return
			}
			writeAppError(w, r, locale, apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": "invalid multipart form"}))
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			writeAppError(w, r, locale, apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": "missing file field"}))
			return
		}
		defer func() { _ = file.Close() }()
		filename = header.Filename
		raw, err := io.ReadAll(io.LimitReader(file, maxWasmPackageUpload+1))
		if err != nil {
			writeAppError(w, r, locale, apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": "unreadable upload"}))
			return
		}
		if len(raw) > maxWasmPackageUpload {
			writeAppError(w, r, locale, apperr.BadRequest("wasmPlugins.errors.packageTooLarge", map[string]any{"path": filename}))
			return
		}
		data = raw
		rawManifest = r.FormValue("manifest")
		rawSig = r.FormValue("signature")
	} else {
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxWasmPackageUpload+1))
		if err != nil {
			writeAppError(w, r, locale, apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": "unreadable upload"}))
			return
		}
		if len(raw) > maxWasmPackageUpload {
			writeAppError(w, r, locale, apperr.BadRequest("wasmPlugins.errors.packageTooLarge", map[string]any{"path": ""}))
			return
		}
		filename = r.Header.Get("X-MovieClaw-Filename")
		if filename == "" {
			filename = "plugin.wasm"
		}
		data = raw
		rawManifest = r.Header.Get("X-MovieClaw-Manifest")
		rawSig = r.Header.Get("X-MovieClaw-Signature")
	}
	view, err := a.PluginHost.InstallPackage(r.Context(), filename, data, rawManifest, rawSig)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "wasmPlugins.operations.uploaded", nil))
}

func (a *App) handleWasmPluginApprove(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var req struct {
		Permissions []string `json:"permissions"`
	}
	if trimmed := strings.TrimSpace(string(body)); trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal(body, &req); err != nil {
			writeAppError(w, r, locale, apperr.BadRequest("wasmPlugins.errors.invalidSettings", map[string]any{"reason": "invalid JSON"}))
			return
		}
	}
	var perms []string
	if req.Permissions != nil {
		perms = req.Permissions
	}
	view, err := a.PluginHost.Approve(r.Context(), chi.URLParam(r, "plugin_id"), perms)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "wasmPlugins.operations.approved", nil))
}

func (a *App) handleWasmPluginEnabled(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Enabled == nil {
		writeAppError(w, r, locale, apperr.BadRequest("wasmPlugins.errors.invalidSettings", map[string]any{"reason": "enabled is required"}))
		return
	}
	view, err := a.PluginHost.SetEnabled(r.Context(), chi.URLParam(r, "plugin_id"), *req.Enabled)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	key := "wasmPlugins.operations.disabled"
	if *req.Enabled {
		key = "wasmPlugins.operations.enabled"
	}
	writeOK(w, view, i18n.T(locale, key, nil))
}

func (a *App) handleWasmPluginSettingsGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	view, err := a.PluginHost.GetSettings(r.Context(), chi.URLParam(r, "plugin_id"))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "")
}

func (a *App) handleWasmPluginSettingsPut(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var req struct {
		Values map[string]any `json:"values"`
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil || req.Values == nil {
		writeAppError(w, r, locale, apperr.BadRequest("wasmPlugins.errors.invalidSettings", map[string]any{"reason": "values is required"}))
		return
	}
	values := map[string]any{}
	for k, v := range req.Values {
		values[k] = v
	}
	view, err := a.PluginHost.UpdateSettings(r.Context(), chi.URLParam(r, "plugin_id"), values)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "wasmPlugins.operations.settingsSaved", nil))
}

func (a *App) handleWasmPluginSettingsReset(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	view, err := a.PluginHost.ResetSettings(r.Context(), chi.URLParam(r, "plugin_id"))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "wasmPlugins.operations.settingsReset", nil))
}

func (a *App) handleWasmPluginUninstall(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	purge := false
	if raw := r.URL.Query().Get("purge_data"); raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			purge = v
		}
	}
	if err := a.PluginHost.Uninstall(r.Context(), chi.URLParam(r, "plugin_id"), purge); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"ok": true}, i18n.T(locale, "wasmPlugins.operations.uninstalled", nil))
}

func (a *App) handleWasmPluginRollback(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	view, err := a.PluginHost.Rollback(r.Context(), chi.URLParam(r, "plugin_id"))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "wasmPlugins.operations.rolledBack", nil))
}

func (a *App) handleWasmPluginLogs(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	view, err := a.PluginHost.Logs(r.Context(), chi.URLParam(r, "plugin_id"), limit)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "")
}

func (a *App) handleWasmPluginDeadLetters(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	items, err := a.PluginHost.DeadLetters(r.Context(), chi.URLParam(r, "plugin_id"))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"items": items}, "")
}

func (a *App) handleWasmPluginDeadLetterReplay(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "letter_id"), 10, 64)
	if err != nil || id <= 0 {
		writeAppError(w, r, locale, apperr.NotFound("wasmPlugins.errors.notFound", nil))
		return
	}
	if err := a.PluginHost.ReplayDeadLetter(r.Context(), chi.URLParam(r, "plugin_id"), id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"ok": true}, i18n.T(locale, "wasmPlugins.operations.replayed", nil))
}

func (a *App) handleWasmPluginWeb(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWasmAdmin(w, r, locale); !ok {
		return
	}
	pluginID := chi.URLParam(r, "plugin_id")
	var data []byte
	var contentType, etag string
	if page := r.URL.Query().Get("page"); page != "" {
		res, err := a.PluginHost.RenderPage(r.Context(), pluginID, page)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		data, contentType, etag = res.Data, res.ContentType, res.ETag
	} else {
		path := chi.URLParam(r, "*")
		res, err := a.PluginHost.WebFile(r.Context(), pluginID, path)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		data, contentType, etag = res.Data, res.ContentType, res.ETag
	}
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
