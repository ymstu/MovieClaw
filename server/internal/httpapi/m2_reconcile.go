package httpapi

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

func parsePathReconcilePayload(obj map[string]any) (string, string, []map[string]any) {
	var details []map[string]any
	read := func(key string) string {
		raw, present := obj[key]
		if !present {
			details = append(details, detail("missing", []string{"body", key}, "Field required", nil))
			return ""
		}
		s, ok := raw.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", key}, "Input should be a valid string", raw))
			return ""
		}
		return s
	}
	oldRoot := read("old_root")
	newRoot := read("new_root")
	return oldRoot, newRoot, details
}

func normaliseReconcileRoot(raw string) (string, *apperr.Error) {
	cleaned := strings.TrimSpace(raw)
	if !strings.HasPrefix(cleaned, "/") {
		return "", apperr.BadRequest("errors.library.absoluteRootRequired", map[string]any{"path": raw})
	}
	if cleaned == "/" {
		return "/", nil
	}
	return strings.TrimRight(cleaned, "/"), nil
}

func normaliseConfiguredRoot(raw string) string {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "/" {
		return "/"
	}
	return strings.TrimRight(cleaned, "/")
}

func validateReconcileRoots(meta *library.LibraryRoots, oldRaw, newRaw string) (string, string, *apperr.Error) {
	oldRoot, appErr := normaliseReconcileRoot(oldRaw)
	if appErr != nil {
		return "", "", appErr
	}
	newRoot, appErr := normaliseReconcileRoot(newRaw)
	if appErr != nil {
		return "", "", appErr
	}
	current := map[string]bool{}
	for _, root := range meta.RootPaths {
		current[normaliseConfiguredRoot(root)] = true
	}
	if current[oldRoot] {
		return "", "", apperr.BadRequest("errors.library.oldRootStillConfigured", nil)
	}
	if !current[newRoot] {
		return "", "", apperr.BadRequest("errors.library.targetRootNotConfigured", nil)
	}
	return oldRoot, newRoot, nil
}

func (a *App) handlePathReconcilePreview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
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
	oldRaw, newRaw, details := parsePathReconcilePayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	meta, err := a.Library.Meta(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if meta == nil {
		libraryConflictNotFound(w, r, locale, id)
		return
	}
	oldRoot, newRoot, appErr := validateReconcileRoots(meta, oldRaw, newRaw)
	if appErr != nil {
		writeAppError(w, r, locale, appErr)
		return
	}
	preview, err := a.Library.PreviewRootPathReconcile(ctx, id, oldRoot, newRoot)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, preview, "success")
}

func (a *App) handlePathReconcileStart(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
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
	oldRaw, newRaw, details := parsePathReconcilePayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	meta, err := a.Library.Meta(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if meta == nil {
		libraryConflictNotFound(w, r, locale, id)
		return
	}
	oldRoot, newRoot, appErr := validateReconcileRoots(meta, oldRaw, newRaw)
	if appErr != nil {
		writeAppError(w, r, locale, appErr)
		return
	}
	if err := a.assertLibraryNotBusy(ctx, locale, meta.Name, id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	job, created, err := a.enqueueScanJob(ctx, id, meta.Name, clientOrigin(r, principalFromContext(ctx)), nil, map[string]any{
		"reconcile_root_change":    true,
		"previous_root_paths":      []string{oldRoot},
		"reconcile_new_root_paths": []string{newRoot},
	}, true, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	msgKey := "library.operations.pathReconcileStarted"
	if !created {
		msgKey = "library.operations.scanRunning"
	}
	msg := i18n.T(locale, msgKey, map[string]any{"name": meta.Name})
	dataMsg := i18n.T(locale, "library.operations.repairRootsStarted", map[string]any{"name": meta.Name})
	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"started": true, "message": dataMsg, "job_id": job.ID, "created": created,
	}, msg)
}
