package httpapi

import (
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

func (a *App) registerRecycleRoutes(r chi.Router) {
	r.Get("/api/v1/libraries/trashed-files", a.handleTrashedList)
	r.Post("/api/v1/libraries/trashed-files/purge", a.handleTrashedPurge)
	r.Post("/api/v1/libraries/trashed-files/restore", a.handleTrashedRestore)
	r.Get("/api/v1/libraries/{library_id}/items/{media_item_id}/delete-preview", a.handleItemDeletePreview)
	r.Delete("/api/v1/libraries/{library_id}/items/{media_item_id}", a.handleItemDelete)
	r.Delete("/api/v1/libraries/{library_id}/items/{media_item_id}/files/{file_id}", a.handleFileDelete)
	r.Post("/api/v1/libraries/{library_id}/items/{media_item_id}/files/{file_id}/restore", a.handleFileRestore)
	r.Post("/api/v1/libraries/{library_id}/items/{media_item_id}/files/{file_id}/purge", a.handleFilePurge)
}

func queryBool(r *http.Request, key string, def bool) (bool, bool) {
	raw, present := r.URL.Query()[key]
	if !present || len(raw) == 0 || raw[0] == "" {
		return def, true
	}
	switch strings.ToLower(raw[0]) {
	case "true", "1", "yes", "on":
		return true, true
	case "false", "0", "no", "off":
		return false, true
	}
	return false, false
}

func (a *App) handleItemDeletePreview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	name, exists := a.libraryName(ctx, libID)
	if !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	if err := a.assertLibraryNotBusy(ctx, locale, name, libID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	meta, err := a.Library.Meta(ctx, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if meta == nil {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	count := a.Library.ItemFileCount(ctx, libID, itemID)
	var plan *library.DeleteResult
	whole := true
	if raw := r.URL.Query().Get("file_id"); raw != "" {
		fileID, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", "file_id"}, "Input should be a valid integer", raw)})
			return
		}
		plan, err = a.Library.DeleteSingleFile(ctx, meta, itemID, fileID, true)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		whole = count == 1
	} else {
		plan, err = a.Library.DeleteItemFiles(ctx, meta, itemID, true)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	options := []map[string]any{{
		"key":       "downloads:remove-source",
		"label":     i18n.T(locale, "download.removal.optionLabel", nil),
		"help":      i18n.T(locale, "download.removal.optionHelp", nil),
		"available": false,
		"reason":    i18n.T(locale, "download.removal.noTask", nil),
		"lines":     []any{},
	}}
	data := map[string]any{
		"whole_item":   whole,
		"plan":         plan,
		"linked_bytes": 0,
		"options":      options,
		"cloud":        nil,
	}
	writeOK(w, data, "success")
}

func (a *App) handleItemDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	name, exists := a.libraryName(ctx, libID)
	if !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	if err := a.assertLibraryNotBusy(ctx, locale, name, libID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	dryRun, ok := queryBool(r, "dry_run", false)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("bool_parsing", []string{"query", "dry_run"}, "Input should be a valid boolean", r.URL.Query().Get("dry_run"))})
		return
	}
	meta, err := a.Library.Meta(ctx, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if meta == nil {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	title := a.Library.ItemTitle(ctx, itemID)
	res, err := a.Library.DeleteItemFiles(ctx, meta, itemID, dryRun)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var msg string
	if dryRun {
		msg = i18n.T(locale, "library.operations.itemDeletePreview", map[string]any{"title": title, "count": len(res.RemovedPaths)})
	} else if len(res.Errors) > 0 {
		msg = i18n.T(locale, "library.operations.itemDeleteFailed", map[string]any{"title": title, "errors": strings.Join(res.Errors, i18n.T(locale, "common.list.issueSeparator", nil))})
	} else {
		msg = i18n.T(locale, "library.operations.itemDeleted", map[string]any{"title": title})
	}
	writeOK(w, res, msg)
}

func (a *App) handleFileDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	name, exists := a.libraryName(ctx, libID)
	if !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	if err := a.assertLibraryNotBusy(ctx, locale, name, libID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	dryRun, ok := queryBool(r, "dry_run", false)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("bool_parsing", []string{"query", "dry_run"}, "Input should be a valid boolean", r.URL.Query().Get("dry_run"))})
		return
	}
	meta, err := a.Library.Meta(ctx, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if meta == nil {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	count := a.Library.ItemFileCount(ctx, libID, itemID)
	title := a.Library.ItemTitle(ctx, itemID)
	fileName := filepath.Base(a.Library.FilePathOf(ctx, fileID))
	res, err := a.Library.DeleteSingleFile(ctx, meta, itemID, fileID, dryRun)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if fileName == "." || fileName == "" {
		fileName = a.Library.FilePathOf(ctx, fileID)
		if fileName != "" {
			fileName = filepath.Base(fileName)
		}
	}
	whole := ""
	if count == 1 {
		whole = i18n.T(locale, "library.operations.lastFilePreview", nil)
	}
	var msg string
	if dryRun {
		msg = i18n.T(locale, "library.operations.fileDeletePreview", map[string]any{"name": fileName, "whole": whole})
	} else if len(res.Errors) > 0 {
		msg = i18n.T(locale, "library.operations.fileDeleteFailed", map[string]any{"name": fileName, "errors": strings.Join(res.Errors, i18n.T(locale, "common.list.issueSeparator", nil))})
	} else if count == 1 {
		msg = i18n.T(locale, "library.operations.lastFileDeleted", map[string]any{"title": title})
	} else {
		msg = i18n.T(locale, "library.operations.fileDeleted", map[string]any{"name": fileName})
	}
	writeOK(w, res, msg)
}

func (a *App) parseItemFile(r *http.Request, w http.ResponseWriter) (int64, int64, int64, string, bool) {
	locale := localeFrom(r)
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return 0, 0, 0, "", false
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return 0, 0, 0, "", false
	}
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return 0, 0, 0, "", false
	}
	if _, exists := a.libraryName(r.Context(), libID); !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return 0, 0, 0, "", false
	}
	return libID, itemID, fileID, locale, true
}

func (a *App) handleFileRestore(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	libID, itemID, fileID, locale, ok := a.parseItemFile(r, w)
	if !ok {
		return
	}
	state, _, err := a.Library.CheckItemFileState(ctx, libID, itemID, fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if state != "trashed" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.library.restoreNotNeeded", nil))
		return
	}
	restored, err := a.Library.RestoreTrashedFile(ctx, fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !restored {
		writeAppError(w, r, locale, apperr.Conflict("errors.library.restoreFailed", nil))
		return
	}
	name := filepath.Base(a.Library.FilePathOf(ctx, fileID))
	writeOK(w, map[string]any{}, i18n.T(locale, "library.operations.versionRestored", map[string]any{"name": name}))
}

func (a *App) handleFilePurge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	libID, itemID, fileID, locale, ok := a.parseItemFile(r, w)
	if !ok {
		return
	}
	state, path, err := a.Library.CheckItemFileState(ctx, libID, itemID, fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if state != "trashed" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.library.recycleStateRequired", nil))
		return
	}
	name := filepath.Base(path)
	purged, err := a.Library.PurgeTrashedFile(ctx, fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !purged {
		writeAppError(w, r, locale, apperr.Conflict("errors.library.cleanupFailed", map[string]any{"name": name}))
		return
	}
	writeOK(w, map[string]any{}, i18n.T(locale, "library.operations.fileCleaned", map[string]any{"name": name}))
}

func (a *App) handleTrashedList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	q := r.URL.Query()
	filter := library.TrashFilter{Q: q.Get("q"), Reason: q.Get("reason")}
	if raw := q.Get("library_id"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", "library_id"}, "Input should be a valid integer", raw)})
			return
		}
		filter.LibraryID = &n
	}
	limit := 20
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 200 {
			validationError(w, r, locale, []map[string]any{detail("less_than_equal", []string{"query", "limit"}, "Input should be between 1 and 200", raw)})
			return
		}
		limit = n
	}
	offset := 0
	if raw := q.Get("offset"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "offset"}, "Input should be greater than or equal to 0", raw)})
			return
		}
		offset = n
	}
	data, err := a.Library.ListTrashed(ctx, filter, limit, offset)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, data, "success")
}

func dedupeIDs(ids []int64) []int64 {
	seen := map[int64]bool{}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func (a *App) handleTrashedRestore(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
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
	var ids []int64
	v, present := obj["ids"]
	if !present {
		details = append(details, detail("missing", []string{"body", "ids"}, "Field required", nil))
	} else if arr, ok := v.([]any); !ok {
		details = append(details, detail("list_type", []string{"body", "ids"}, "Input should be a valid list", v))
	} else {
		for i, item := range arr {
			n, ok := jsonArgInt64(map[string]any{"v": item}, "v")
			if !ok {
				details = append(details, detail("int_parsing", []string{"body", "ids", strconv.Itoa(i)}, "Input should be a valid integer", item))
				continue
			}
			ids = append(ids, n)
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if len(ids) == 0 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.recycle.idsRequired", nil))
		return
	}
	res, err := a.Library.BatchTrashed(ctx, dedupeIDs(ids), "restore")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if res.Done > 0 {
		rows, err := a.DB.SQL.QueryContext(ctx, "SELECT id FROM library")
		if err == nil {
			var libIDs []int64
			for rows.Next() {
				var id int64
				if rows.Scan(&id) == nil {
					libIDs = append(libIDs, id)
				}
			}
			_ = rows.Close()
			for _, id := range libIDs {
				_ = a.Library.RefreshStats(ctx, id)
			}
		}
	}
	msg := i18n.T(locale, "library.recycle.summary", map[string]any{
		"operation": "restore", "done": res.Done, "failed": len(res.Failed), "remaining": 0,
	})
	writeOK(w, res, msg)
}

func (a *App) handleTrashedPurge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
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
	idsVal, hasIDs := obj["ids"]
	idsPresent := hasIDs && idsVal != nil
	filterVal, hasFilter := obj["filter"]
	filterPresent := hasFilter && filterVal != nil
	if idsPresent == filterPresent {
		writeAppError(w, r, locale, apperr.BadRequest("errors.recycle.selectionConflict", nil))
		return
	}
	if idsPresent {
		arr, ok := idsVal.([]any)
		if !ok {
			details = append(details, detail("list_type", []string{"body", "ids"}, "Input should be a valid list", idsVal))
		} else {
			var ids []int64
			for i, item := range arr {
				n, ok := jsonArgInt64(map[string]any{"v": item}, "v")
				if !ok {
					details = append(details, detail("int_parsing", []string{"body", "ids", strconv.Itoa(i)}, "Input should be a valid integer", item))
					continue
				}
				ids = append(ids, n)
			}
			if len(details) > 0 {
				validationError(w, r, locale, details)
				return
			}
			res, err := a.Library.BatchTrashed(ctx, dedupeIDs(ids), "purge")
			if err != nil {
				writeAppError(w, r, locale, err)
				return
			}
			msg := i18n.T(locale, "library.recycle.summary", map[string]any{"operation": "purge", "done": res.Done, "failed": len(res.Failed), "remaining": res.Remaining})
			writeOK(w, res, msg)
			return
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	fobj, ok := filterVal.(map[string]any)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("dict_type", []string{"body", "filter"}, "Input should be a valid dictionary", filterVal)})
		return
	}
	filter := library.TrashFilter{}
	if v, ok := fobj["q"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", "filter", "q"}, "Input should be a valid string", v))
		} else {
			filter.Q = s
		}
	}
	if v, ok := fobj["reason"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", "filter", "reason"}, "Input should be a valid string", v))
		} else {
			filter.Reason = s
		}
	}
	if v, ok := fobj["library_id"]; ok && v != nil {
		n, ok := jsonArgInt64(fobj, "library_id")
		if !ok {
			details = append(details, detail("int_parsing", []string{"body", "filter", "library_id"}, "Input should be a valid integer", v))
		} else {
			filter.LibraryID = &n
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	res, err := a.Library.PurgeTrashedFiltered(ctx, filter, 500)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	msg := i18n.T(locale, "library.recycle.summary", map[string]any{"operation": "purge", "done": res.Done, "failed": len(res.Failed), "remaining": res.Remaining})
	writeOK(w, res, msg)
}
