package httpapi

import (
	"log"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

func (a *App) registerUpdateRoutes(r chi.Router) {
	r.Get("/api/v1/app/update/status", a.handleUpdateStatus)
	r.Post("/api/v1/app/update/check", a.handleUpdateCheck)
	r.Get("/api/v1/app/update/pending", a.handleUpdatePending)
	r.Post("/api/v1/app/update/apply", a.handleUpdateApply)
	r.Get("/api/v1/app/update/progress", a.handleUpdateProgress)
	r.Post("/api/v1/app/update/last-exit/dismiss", a.handleUpdateLastExitDismiss)
	r.Get("/api/v1/app/update/rollback/options", a.handleUpdateRollbackOptions)
	r.Post("/api/v1/app/update/rollback", a.handleUpdateRollback)
	r.Put("/api/v1/app/update/retention", a.handleUpdateRetention)
	r.Get("/api/v1/app/update/github-token", a.handleUpdateGithubTokenGet)
	r.Put("/api/v1/app/update/github-token", a.handleUpdateGithubTokenPut)
}

func (a *App) requireUpdateAdmin(w http.ResponseWriter, r *http.Request, locale string) (*auth.Principal, bool) {
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return nil, false
	}
	if !requireAdminPrincipal(w, r, p) {
		return nil, false
	}
	return p, true
}

func auditUpdate(p *auth.Principal, action string, fields map[string]any) {
	actor := ""
	if p != nil {
		actor = p.Name
	}
	if len(fields) > 0 {
		log.Printf("audit update.%s actor=%s fields=%v", action, actor, fields)
		return
	}
	log.Printf("audit update.%s actor=%s", action, actor)
}

func (a *App) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireUpdateAdmin(w, r, locale); !ok {
		return
	}
	writeOK(w, a.Update.Status(locale), "success")
}

func (a *App) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireUpdateAdmin(w, r, locale)
	if !ok {
		return
	}
	view, err := a.Update.CheckUpdateNow(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	auditUpdate(p, "check", map[string]any{"latest_version": view.LatestVersion, "update_available": view.UpdateAvailable})
	writeOK(w, view, "success")
}

func (a *App) handleUpdatePending(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireUpdateAdmin(w, r, locale); !ok {
		return
	}
	view, err := a.Update.Pending(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireUpdateAdmin(w, r, locale)
	if !ok {
		return
	}
	view, err := a.Update.StartUpdate(r.Context(), locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	auditUpdate(p, "apply", map[string]any{"target_version": view.TargetVersion})
	writeOK(w, view, i18n.T(locale, "settings.app.updateStarted", nil))
}

func (a *App) handleUpdateProgress(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireUpdateAdmin(w, r, locale); !ok {
		return
	}
	writeOK(w, a.Update.Progress(locale), "success")
}

func (a *App) handleUpdateLastExitDismiss(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireUpdateAdmin(w, r, locale)
	if !ok {
		return
	}
	a.Update.DismissLastAbnormalExit()
	auditUpdate(p, "last-exit-dismiss", nil)
	writeOK(w, nil, i18n.T(locale, "settings.app.warningAcknowledged", nil))
}

func (a *App) handleUpdateRollbackOptions(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireUpdateAdmin(w, r, locale); !ok {
		return
	}
	view, err := a.Update.RollbackOptions(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleUpdateRollback(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireUpdateAdmin(w, r, locale)
	if !ok {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var target *string
	restoreBackup := false
	trimmed := strings.TrimSpace(string(body))
	if trimmed != "" && trimmed != "null" {
		obj, ok := parseJSONObject([]byte(trimmed))
		if !ok {
			jsonInvalid(w, r, locale)
			return
		}
		var details []map[string]any
		if raw, present := obj["target"]; present && raw != nil {
			value, ok := raw.(string)
			if !ok {
				details = append(details, detail("string_type", []string{"body", "target"}, "Input should be a valid string", raw))
			} else {
				target = &value
			}
		}
		if raw, present := obj["restore_backup"]; present && raw != nil {
			value, ok := raw.(bool)
			if !ok {
				details = append(details, detail("bool_parsing", []string{"body", "restore_backup"}, "Input should be a valid boolean", raw))
			} else {
				restoreBackup = value
			}
		}
		if len(details) > 0 {
			validationError(w, r, locale, details)
			return
		}
	}
	message, err := a.Update.Rollback(r.Context(), target, restoreBackup, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	targetLog := ""
	if target != nil {
		targetLog = *target
	}
	auditUpdate(p, "rollback", map[string]any{"target": targetLog, "restore_backup": restoreBackup})
	writeOK(w, nil, message)
}

func (a *App) handleUpdateRetention(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireUpdateAdmin(w, r, locale)
	if !ok {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	raw, present := obj["keep_versions"]
	if !present || raw == nil {
		validationError(w, r, locale, []map[string]any{
			detail("missing", []string{"body", "keep_versions"}, "Field required", obj),
		})
		return
	}
	value, ok := decodeJSONNumberInt(raw)
	if !ok {
		validationError(w, r, locale, []map[string]any{
			detail("int_parsing", []string{"body", "keep_versions"}, "Input should be a valid integer", raw),
		})
		return
	}
	if value < 2 {
		validationError(w, r, locale, []map[string]any{
			detail("greater_than_equal", []string{"body", "keep_versions"}, "Input should be greater than or equal to 2", raw),
		})
		return
	}
	if value > 20 {
		validationError(w, r, locale, []map[string]any{
			detail("less_than_equal", []string{"body", "keep_versions"}, "Input should be less than or equal to 20", raw),
		})
		return
	}
	if err := a.Update.SaveRetention(r.Context(), int(value)); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	auditUpdate(p, "retention", map[string]any{"keep_versions": value})
	writeOK(w, nil, i18n.T(locale, "settings.app.retentionSaved", map[string]any{"count": value}))
}

func (a *App) handleUpdateGithubTokenGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireUpdateAdmin(w, r, locale); !ok {
		return
	}
	view, err := a.Update.GithubTokenView(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleUpdateGithubTokenPut(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireUpdateAdmin(w, r, locale)
	if !ok {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	token := ""
	if raw, present := obj["token"]; present {
		value, ok := raw.(string)
		if !ok {
			validationError(w, r, locale, []map[string]any{
				detail("string_type", []string{"body", "token"}, "Input should be a valid string", raw),
			})
			return
		}
		if utf8.RuneCountInString(value) > 255 {
			validationError(w, r, locale, []map[string]any{
				detail("string_too_long", []string{"body", "token"}, "String should have at most 255 characters", raw),
			})
			return
		}
		token = value
	}
	view, err := a.Update.SaveGithubToken(r.Context(), token)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	auditUpdate(p, "github-token", map[string]any{"configured": view.Configured})
	messageKey := "settings.app.githubTokenCleared"
	if view.Configured {
		messageKey = "settings.app.githubTokenSaved"
	}
	writeOK(w, view, i18n.T(locale, messageKey, nil))
}
