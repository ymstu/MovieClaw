package httpapi

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

func (a *App) registerLibraryWriteRoutes(r chi.Router) {
	r.Post("/api/v1/libraries", a.handleLibraryCreate)
	// Static segments before the {library_id} templates (see registerMissingRoutes).
	a.registerDuplicateRoutes(r)
	a.registerMissingRoutes(r)
	a.registerSourceAnnotationRoutes(r)
	r.Put("/api/v1/libraries/display-order", a.handleLibraryReorder)
	r.Get("/api/v1/libraries/routing-options", a.handleLibraryRoutingOptions)
	r.Get("/api/v1/libraries/source-providers", a.handleLibrarySourceProviders)
	r.Put("/api/v1/libraries/{library_id}", a.handleLibraryUpdate)
	r.Delete("/api/v1/libraries/{library_id}", a.handleLibraryDelete)
	r.Post("/api/v1/libraries/{library_id}/default-selection", a.handleLibrarySetDefault)
	r.Get("/api/v1/libraries/{library_id}/cover", a.handleLibraryCoverGet)
	r.Post("/api/v1/libraries/{library_id}/cover", a.handleLibraryCoverSet)
	r.Delete("/api/v1/libraries/{library_id}/cover", a.handleLibraryCoverClear)
	r.Post("/api/v1/libraries/{library_id}/scan", a.handleLibraryScanStart)
	r.Post("/api/v1/libraries/{library_id}/scan/stop", a.handleLibraryScanStop)
	r.Post("/api/v1/libraries/{library_id}/path-reconciliation-preview", a.handlePathReconcilePreview)
	r.Post("/api/v1/libraries/{library_id}/path-reconciliations", a.handlePathReconcileStart)
	r.Post("/api/v1/libraries/{library_id}/file-organization-preview", a.handleOrganizePreview)
	r.Post("/api/v1/libraries/{library_id}/file-organizations", a.handleOrganizeStart)
}

func plainBadRequest(message string) *apperr.Error {
	return &apperr.Error{Status: http.StatusBadRequest, Code: "BAD_REQUEST", Message: message}
}

func writeJSONStatus(w http.ResponseWriter, status int, data any, message string) {
	if message == "" {
		message = "success"
	}
	writeJSON(w, status, successEnvelope{Success: true, Code: "OK", Message: message, Data: data})
}

func (a *App) libraryName(ctx context.Context, id int64) (string, bool) {
	var name string
	if err := a.DB.SQL.QueryRowContext(ctx, "SELECT name FROM library WHERE id = ?", id).Scan(&name); err != nil {
		return "", false
	}
	return name, true
}

func libraryConflictNotFound(w http.ResponseWriter, r *http.Request, locale string, id int64) {
	writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": id}))
}

func parseLibraryPayload(obj map[string]any, locale string) (library.WriteInput, []map[string]any) {
	var in library.WriteInput
	var details []map[string]any
	nameVal, hasName := obj["name"]
	if !hasName {
		details = append(details, detail("missing", []string{"body", "name"}, "Field required", nil))
	} else if s, ok := nameVal.(string); !ok {
		details = append(details, detail("string_type", []string{"body", "name"}, "Input should be a valid string", nameVal))
	} else {
		in.Name = s
	}
	kindVal, hasKind := obj["kind"]
	if !hasKind {
		details = append(details, detail("missing", []string{"body", "kind"}, "Field required", nil))
	} else if s, ok := kindVal.(string); !ok {
		details = append(details, detail("string_type", []string{"body", "kind"}, "Input should be a valid string", kindVal))
	} else {
		switch s {
		case "movie", "tv", "video", "photo":
			in.Kind = s
		default:
			details = append(details, detail("enum", []string{"body", "kind"}, "Input should be 'movie', 'tv', 'video' or 'photo'", s))
		}
	}
	if v, present := obj["source"]; present && v != nil {
		if s, ok := v.(string); ok {
			in.Source = &s
		} else {
			details = append(details, detail("string_type", []string{"body", "source"}, "Input should be a valid string", v))
		}
	}
	if v, present := obj["root_paths"]; present && v != nil {
		arr, ok := v.([]any)
		if !ok {
			details = append(details, detail("list_type", []string{"body", "root_paths"}, "Input should be a valid list", v))
		} else {
			for i, item := range arr {
				if s, ok := item.(string); ok {
					in.RootPaths = append(in.RootPaths, s)
				} else {
					details = append(details, detail("string_type", []string{"body", "root_paths", strconv.Itoa(i)}, "Input should be a valid string", item))
				}
			}
		}
	} else {
		in.RootPaths = []string{}
	}
	if v, present := obj["match_rules"]; present && v != nil {
		arr, ok := v.([]any)
		if !ok {
			details = append(details, detail("list_type", []string{"body", "match_rules"}, "Input should be a valid list", v))
		} else {
			valid := true
			for _, item := range arr {
				if _, ok := item.(map[string]any); !ok {
					valid = false
				}
			}
			if !valid {
				details = append(details, detail("dict_type", []string{"body", "match_rules"}, "Input should be a valid dictionary", v))
			} else {
				raw, _ := json.Marshal(arr)
				in.MatchRules = raw
			}
		}
	}
	boolFields := []struct {
		key string
		dst **bool
	}{
		{"auto_clear_missing", &in.AutoClearMissing},
		{"realtime_watch", &in.RealtimeWatch},
		{"generate_thumbnails", &in.GenerateThumbnails},
		{"extract_chapter_images", &in.ExtractChapterImages},
		{"detect_media_segments", &in.DetectMediaSegments},
		{"exclude_from_home", &in.ExcludeFromHome},
		{"auto_series_collections", &in.AutoSeriesCollections},
		{"admin_visible", &in.AdminVisible},
		{"keep_local", &in.KeepLocal},
		{"is_virtual", &in.IsVirtual},
	}
	for _, f := range boolFields {
		if b, ok := parseOptionalBool(obj, f.key, &details); ok {
			bv := b
			*f.dst = &bv
		}
	}
	if v, present := obj["access_mode"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", "access_mode"}, "Input should be a valid string", v))
		} else if s != "everyone" && s != "selected" {
			details = append(details, detail("literal_error", []string{"body", "access_mode"}, "Input should be 'everyone' or 'selected'", s))
		} else {
			in.AccessMode = &s
		}
	}
	if v, present := obj["member_ids"]; present && v != nil {
		ids, ok := parseOptionalIntList(obj, "member_ids", &details)
		if ok {
			in.MemberIDs = &ids
		}
	}
	if v, present := obj["scrape_overrides"]; present && v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			details = append(details, detail("model_attributes_type", []string{"body", "scrape_overrides"}, "Input should be a valid dictionary or object to extract fields from", v))
		} else {
			in.ScrapeOverrides = m
			in.HasOverrides = true
		}
	}
	if v, present := obj["source_config"]; present && v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			details = append(details, detail("dict_type", []string{"body", "source_config"}, "Input should be a valid dictionary", v))
		} else {
			in.SourceConfig = m
			in.HasSourceConfig = true
		}
	}
	if v, present := obj["cloud_folders"]; present && v != nil {
		if _, ok := v.([]any); !ok {
			details = append(details, detail("list_type", []string{"body", "cloud_folders"}, "Input should be a valid list", v))
		}
	}
	_ = locale
	return in, details
}

func (a *App) validateLibraryWritePayload(w http.ResponseWriter, in *library.WriteInput, obj map[string]any, r *http.Request) bool {
	if v, present := obj["cloud_folders"]; present && v != nil {
		if arr, ok := v.([]any); ok && len(arr) > 0 {
			locale := localeFrom(r)
			writeAppError(w, r, locale, apperr.BadRequest("errors.library.cloudUnsupported", nil))
			return false
		}
	}
	return true
}

func (a *App) handleLibraryCreate(w http.ResponseWriter, r *http.Request) {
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
	in, details := parseLibraryPayload(obj, locale)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if !a.validateLibraryWritePayload(w, &in, obj, r) {
		return
	}
	view, err := a.Library.Create(ctx, in)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(view.RootPaths) > 0 {
		if _, _, err := a.enqueueScanJob(ctx, view.ID, view.Name, clientOrigin(r, principalFromContext(ctx)), nil, nil, false, nil); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if refreshed, err := a.Library.Get(ctx, principalFromContext(ctx), view.ID); err == nil && refreshed != nil {
			view = refreshed
		}
		view.Scanning = true
		view.ScanProgress = map[string]any{"phase": "walking", "processed": 0, "total": 0}
		view.LastScan = nil
	}
	writeOK(w, view, i18n.T(locale, "library.operations.created", map[string]any{"name": view.Name}))
}

func (a *App) handleLibraryUpdate(w http.ResponseWriter, r *http.Request) {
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
	in, details := parseLibraryPayload(obj, locale)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if !a.validateLibraryWritePayload(w, &in, obj, r) {
		return
	}
	before, err := a.Library.Meta(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if before == nil {
		libraryConflictNotFound(w, r, locale, id)
		return
	}
	var chaptersWereEnabled int
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT COALESCE(extract_chapter_images, 0) FROM library WHERE id = ?`, id).Scan(&chaptersWereEnabled)
	rootsChanged := rootsDifferent(before.RootPaths, in.RootPaths)
	if rootsChanged {
		if err := a.quiesceScanForMutation(ctx, locale, before.Name, id); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if err := a.assertLibraryNotBusy(ctx, locale, before.Name, id); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	view, err := a.Library.Update(ctx, id, in)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.Library.ApplyLibrarySwitch(ctx, id, view.Name, view.Kind, view.Source,
		chaptersWereEnabled != 0, view.ExtractChapterImages, rootsChanged,
		clientOrigin(r, principalFromContext(ctx))); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if a.Dispatcher != nil {
		a.Dispatcher.Wake()
	}
	if rootsChanged {
		prev := append([]string{}, before.RootPaths...)
		if _, _, err := a.enqueueScanJob(ctx, id, view.Name, clientOrigin(r, principalFromContext(ctx)), nil, map[string]any{
			"reconcile_root_change":    true,
			"previous_root_paths":      prev,
			"reconcile_new_root_paths": dataNullSafeSlice(view.RootPaths),
		}, false, nil); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if refreshed, err := a.Library.Get(ctx, principalFromContext(ctx), id); err == nil && refreshed != nil {
			view = refreshed
		}
		clearLibraryJobState(view)
		view.Scanning = true
		view.ScanProgress = map[string]any{"phase": "walking", "processed": 0, "total": 0}
		writeOK(w, view, i18n.T(locale, "library.operations.rootRescanning", nil))
		return
	}
	clearLibraryJobState(view)
	writeOK(w, view, i18n.T(locale, "library.operations.updated", nil))
}

func clearLibraryJobState(v *library.View) {
	if v == nil {
		return
	}
	v.Scanning = false
	v.ScanProgress = nil
	v.LastScan = nil
	v.Organizing = false
	v.OrganizeProgress = nil
	v.LastOrganize = nil
	v.MetadataRefresh = nil
	v.ChapterJob = nil
	v.CloudUpload = nil
}

func dataNullSafeSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func rootsDifferent(a, b []string) bool {
	clean := func(in []string) []string {
		out := []string{}
		for _, p := range in {
			if s := strings.TrimSpace(p); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	ca, cb := clean(a), clean(b)
	if len(ca) != len(cb) {
		return true
	}
	for i := range ca {
		if ca[i] != cb[i] {
			return true
		}
	}
	return false
}

type activeLibraryJob struct {
	Type     string
	Progress string
	Status   string
}

func (a *App) activeLibraryJobs(ctx context.Context, libID int64) ([]activeLibraryJob, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT j.job_type, COALESCE(j.progress, ''), j.status FROM job j JOIN job_resource r ON r.job_id = j.id
WHERE r.resource_type='library' AND r.resource_id=? AND r.relation='target'
  AND j.status IN ('queued','running','retry_wait','cancelling','waiting')
  AND j.job_type IN ('library.scan','library.organize','library.transfer','library.metadata.refresh')
ORDER BY j.created_at DESC, j.id DESC`, strconv.FormatInt(libID, 10))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []activeLibraryJob
	for rows.Next() {
		var j activeLibraryJob
		if err := rows.Scan(&j.Type, &j.Progress, &j.Status); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func scanPhaseLabel(locale string, progressRaw string) string {
	var progress map[string]any
	_ = json.Unmarshal([]byte(progressRaw), &progress)
	phase, _ := progress["phase"].(string)
	if phase == "" {
		phase = "walking"
	}
	return i18n.T(locale, "activity.library."+phase, nil)
}

func (a *App) assertLibraryNotBusy(ctx context.Context, locale, name string, libID int64) error {
	active, err := a.activeLibraryJobs(ctx, libID)
	if err != nil {
		return err
	}
	for _, job := range active {
		switch job.Type {
		case "library.scan":
			return apperr.Conflict("errors.library.busyPhase", map[string]any{"name": name, "phase": scanPhaseLabel(locale, job.Progress)})
		case "library.organize":
			return apperr.Conflict("errors.library.organizingBusy", map[string]any{"name": name})
		case "library.transfer":
			return apperr.Conflict("errors.library.jobBusy", map[string]any{"name": name, "action": i18n.T(locale, "activity.library.transferAction", nil)})
		case "library.metadata.refresh":
			return apperr.Conflict("errors.library.jobBusy", map[string]any{"name": name, "action": i18n.T(locale, "activity.library.metadataAction", nil)})
		}
	}
	return nil
}

func (a *App) quiesceScanForMutation(ctx context.Context, locale, name string, libID int64) error {
	active, err := a.activeLibraryJobs(ctx, libID)
	if err != nil {
		return err
	}
	hasScan := false
	for _, job := range active {
		if job.Type == "library.scan" {
			hasScan = true
		}
	}
	if !hasScan {
		return nil
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT j.id FROM job j JOIN job_resource r ON r.job_id = j.id
WHERE r.resource_type='library' AND r.resource_id=? AND r.relation='target'
  AND j.job_type='library.scan' AND j.status IN ('queued','running','retry_wait','cancelling','waiting')`, strconv.FormatInt(libID, 10))
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	reason := i18n.T(locale, "library.operations.configChangedCancel", nil)
	requestedBy := i18n.T(locale, "library.operations.configChangedActor", nil)
	for _, id := range ids {
		_, _, _ = a.Jobs.RequestCancel(ctx, id, requestedBy, reason)
	}
	a.Dispatcher.Wake()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		active, err := a.activeLibraryJobs(ctx, libID)
		if err != nil {
			return err
		}
		scanStill := false
		for _, job := range active {
			if job.Type == "library.scan" {
				scanStill = true
			}
		}
		if !scanStill {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return apperr.Conflict("errors.library.scanStopping", map[string]any{"name": name})
}

func (a *App) handleLibraryDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	name, exists := a.libraryName(ctx, id)
	if !exists {
		libraryConflictNotFound(w, r, locale, id)
		return
	}
	if err := a.quiesceScanForMutation(ctx, locale, name, id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.assertLibraryNotBusy(ctx, locale, name, id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	kept := 0
	_ = a.DB.SQL.QueryRowContext(ctx, `
SELECT COUNT(*) FROM playback_state ps
WHERE ps.media_item_id IN (SELECT DISTINCT media_item_id FROM library_file WHERE library_id = ? AND media_item_id IS NOT NULL)`, id).Scan(&kept)
	if err := a.Library.Delete(ctx, id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	message := i18n.T(locale, "library.operations.configDeleted", nil)
	if kept > 0 {
		message += i18n.T(locale, "common.list.issueSeparator", nil) + i18n.T(locale, "library.operations.watchStatesKept", map[string]any{"count": kept})
	}
	writeOK(w, map[string]any{}, message)
}

func (a *App) handleLibraryReorder(w http.ResponseWriter, r *http.Request) {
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
	v, present := obj["ordered_ids"]
	if !present {
		details = append(details, detail("missing", []string{"body", "ordered_ids"}, "Field required", nil))
	} else if arr, ok := v.([]any); !ok {
		details = append(details, detail("list_type", []string{"body", "ordered_ids"}, "Input should be a valid list", v))
	} else {
		for i, item := range arr {
			n, ok := jsonArgInt64(map[string]any{"v": item}, "v")
			if !ok {
				details = append(details, detail("int_parsing", []string{"body", "ordered_ids", strconv.Itoa(i)}, "Input should be a valid integer", item))
				continue
			}
			ids = append(ids, n)
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if err := a.Library.Reorder(ctx, ids); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{}, i18n.T(locale, "library.operations.orderSaved", nil))
}

func (a *App) handleLibrarySetDefault(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	view, err := a.Library.SetDefault(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	clearLibraryJobState(view)
	writeOK(w, view, i18n.T(locale, "library.operations.defaultSaved", map[string]any{"name": view.Name}))
}

func (a *App) customCoverPath(id int64) string {
	if a.Library.MediaDir == "" {
		return ""
	}
	return filepath.Join(a.Library.MediaDir, "library-covers", strconv.FormatInt(id, 10)+".jpg")
}

func (a *App) customCoverVersion(id int64) string {
	p := a.customCoverPath(id)
	if p == "" {
		return ""
	}
	info, err := os.Stat(p)
	if err != nil {
		return ""
	}
	sum := md5.Sum([]byte(fmt.Sprintf("custom:%s:%d", p, info.ModTime().UnixNano())))
	return hex.EncodeToString(sum[:])
}

func (a *App) handleLibraryCoverGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	p := principalFromContext(r.Context())
	if p == nil {
		var logged bool
		p, logged = a.requireLogin(w, r, locale)
		if !logged {
			return
		}
	}
	if !a.visibleOrNotFound(w, r, locale, p, id) {
		return
	}
	path := a.customCoverPath(id)
	if path == "" {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.coverUnavailable", nil))
		return
	}
	if _, err := os.Stat(path); err != nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.coverUnavailable", nil))
		return
	}
	etag := `"` + a.customCoverVersion(id) + `"`
	if r.Header.Get("If-None-Match") == etag {
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.coverUnavailable", nil))
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (a *App) handleLibraryCoverSet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	if _, exists := a.libraryName(ctx, id); !exists {
		libraryConflictNotFound(w, r, locale, id)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 12<<20)
	if err := r.ParseMultipartForm(12 << 20); err != nil {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "file"}, "Field required", nil)})
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "file"}, "Field required", nil)})
		return
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, 10*1024*1024+1))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(data) == 0 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.library.emptyImage", nil))
		return
	}
	if len(data) > 10*1024*1024 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.library.imageTooLarge", map[string]any{"limit": 10}))
		return
	}
	jpegData, err := normalizeCoverImage(locale, data)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.Library.SaveCover(id, jpegData); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"version": a.customCoverVersion(id), "bytes": len(jpegData)}, i18n.T(locale, "library.operations.coverSaved", nil))
}

const coverMaxPixels = 50_000_000
const coverMaxEdge = 1600

func normalizeCoverImage(locale string, data []byte) ([]byte, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, plainBadRequest(i18n.T(locale, "library.cover.unrecognized", nil))
	}
	if cfg.Width*cfg.Height > coverMaxPixels {
		return nil, plainBadRequest(i18n.T(locale, "library.cover.tooLarge", map[string]any{"width": cfg.Width, "height": cfg.Height, "pixels": coverMaxPixels}))
	}
	_ = format
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, plainBadRequest(i18n.T(locale, "library.cover.unrecognized", nil))
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, plainBadRequest(i18n.T(locale, "library.cover.processFailed", nil))
	}
	nw, nh := w, h
	if w > coverMaxEdge || h > coverMaxEdge {
		if w >= h {
			nw = coverMaxEdge
			nh = int(math.Round(float64(h) * float64(coverMaxEdge) / float64(w)))
		} else {
			nh = coverMaxEdge
			nw = int(math.Round(float64(w) * float64(coverMaxEdge) / float64(h)))
		}
		if nw < 1 {
			nw = 1
		}
		if nh < 1 {
			nh = 1
		}
	}
	out := image.NewRGBA(image.Rect(0, 0, nw, nh))
	// Flatten alpha onto the dark shelf background and scale bilinearly.
	bg := [3]float64{8, 10, 16}
	for y := 0; y < nh; y++ {
		sy := (float64(y)+0.5)*float64(h)/float64(nh) - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= h {
			y1 = h - 1
		}
		fy := sy - float64(y0)
		for x := 0; x < nw; x++ {
			sx := (float64(x)+0.5)*float64(w)/float64(nw) - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= w {
				x1 = w - 1
			}
			fx := sx - float64(x0)
			var r, g, bl, a float64
			for _, p := range []struct {
				dx, dy int
				wgt    float64
			}{{0, 0, (1 - fx) * (1 - fy)}, {1, 0, fx * (1 - fy)}, {0, 1, (1 - fx) * fy}, {1, 1, fx * fy}} {
				if p.wgt == 0 {
					continue
				}
				cx, cy := x0, y0
				if p.dx == 1 {
					cx = x1
				}
				if p.dy == 1 {
					cy = y1
				}
				cr, cg, cb, ca := src.At(b.Min.X+cx, b.Min.Y+cy).RGBA()
				r += float64(cr) / 257 * p.wgt
				g += float64(cg) / 257 * p.wgt
				bl += float64(cb) / 257 * p.wgt
				a += float64(ca) / 257 * p.wgt
			}
			alpha := a / 255
			r = r*alpha + bg[0]*(1-alpha)
			g = g*alpha + bg[1]*(1-alpha)
			bl = bl*alpha + bg[2]*(1-alpha)
			out.SetRGBA(x, y, color.RGBA{R: clampByte(r), G: clampByte(g), B: clampByte(bl), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: 85}); err != nil {
		return nil, plainBadRequest(i18n.T(locale, "library.cover.processFailed", nil))
	}
	return buf.Bytes(), nil
}

func clampByte(v float64) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(math.Round(v))
}

func (a *App) handleLibraryCoverClear(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	if _, exists := a.libraryName(r.Context(), id); !exists {
		libraryConflictNotFound(w, r, locale, id)
		return
	}
	removed, err := a.Library.ClearCover(id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !removed {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.customCoverMissing", nil))
		return
	}
	writeOK(w, map[string]any{}, i18n.T(locale, "library.operations.coverReset", nil))
}

// enqueueScanJob creates (or reuses) the persistent library.scan job.
func (a *App) enqueueScanJob(ctx context.Context, libID int64, libName, origin string, scope []string, extra map[string]any, reconcile bool, _ any) (*jobs.Job, bool, error) {
	input := map[string]any{
		"library_id":              libID,
		"backfill_existing_specs": scope == nil,
	}
	dedupe := fmt.Sprintf("library.scan:%d", libID)
	if len(scope) > 0 {
		sorted := append([]string{}, scope...)
		sort.Strings(sorted)
		input["scope_paths"] = sorted
		sum := sha1.Sum([]byte(strings.Join(sorted, "\n")))
		dedupe = fmt.Sprintf("library.scan:%d:scope:%s", libID, hex.EncodeToString(sum[:])[:12])
	}
	for k, v := range extra {
		input[k] = v
	}
	_ = reconcile
	subject := libName
	dedupeKey := dedupe
	var subjectRef any
	progress := jobs.DefaultProgress("library.scan.queued", nil)
	rawProgress, _ := json.Marshal(progress)
	var progressMap map[string]any
	_ = json.Unmarshal(rawProgress, &progressMap)
	job, created, err := a.Jobs.Create(ctx, jobs.CreateArgs{
		JobType:         "library.scan",
		InputData:       input,
		Subject:         &subject,
		SubjectRef:      subjectRef,
		Resources:       []jobs.ResourceRef{{ResourceType: "library", ResourceID: strconv.FormatInt(libID, 10), Relation: "target"}},
		DedupeKey:       &dedupeKey,
		ConflictPolicy:  "return_existing",
		HandlerRevision: "library.scan.v1",
		MaxAttempts:     3,
		Origin:          origin,
		Progress:        progressMap,
	})
	if err != nil {
		return nil, false, err
	}
	a.Dispatcher.Wake()
	return job, created, nil
}

func (a *App) resolveScanScope(ctx context.Context, libID int64, name string, paths []string) ([]string, error) {
	if len(paths) > 200 {
		return nil, validationErrorForCount(len(paths))
	}
	roots, err := a.Library.Meta(ctx, libID)
	if err != nil {
		return nil, err
	}
	if roots == nil {
		return nil, apperr.NotFound("errors.library.configMissing", map[string]any{"id": libID})
	}
	entries := map[string]bool{}
	for _, raw := range paths {
		cleaned := filepath.Clean(raw)
		if !filepath.IsAbs(raw) {
			return nil, plainBadRequest(i18n.T("zh-Hans", "library.scan.absolutePath", map[string]any{"path": raw}))
		}
		var matchedRoot string
		for _, r := range roots.RootPaths {
			rc := filepath.Clean(r)
			if cleaned != rc && strings.HasPrefix(cleaned, rc+string(os.PathSeparator)) {
				matchedRoot = rc
				break
			}
		}
		if matchedRoot == "" {
			return nil, plainBadRequest(i18n.T("zh-Hans", "library.scan.outsideRoots", map[string]any{"library": name, "path": raw}))
		}
		rel, err := filepath.Rel(matchedRoot, cleaned)
		if err != nil || rel == "." || rel == "" || strings.HasPrefix(rel, "..") {
			return nil, plainBadRequest(i18n.T("zh-Hans", "library.scan.outsideRoots", map[string]any{"library": name, "path": raw}))
		}
		first := strings.Split(filepath.ToSlash(rel), "/")[0]
		entries[filepath.Join(matchedRoot, first)] = true
	}
	out := make([]string, 0, len(entries))
	for e := range entries {
		out = append(out, e)
	}
	sort.Strings(out)
	return out, nil
}

func validationErrorForCount(n int) error {
	return plainBadRequest(fmt.Sprintf("List should have at most 200 items after validation, not %d", n))
}

func (a *App) handleLibraryScanStart(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	name, exists := a.libraryName(ctx, id)
	if !exists {
		libraryConflictNotFound(w, r, locale, id)
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var scope []string
	trimmed := strings.TrimSpace(string(body))
	if trimmed != "" && trimmed != "null" {
		obj, ok := parseJSONObject(body)
		if !ok {
			validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
			return
		}
		var details []map[string]any
		paths, _ := parseOptionalStringList(obj, "paths", &details)
		cloudPaths, hasCloud := parseOptionalStringList(obj, "cloud_paths", &details)
		if len(details) > 0 {
			validationError(w, r, locale, details)
			return
		}
		if len(paths) > 200 {
			validationError(w, r, locale, []map[string]any{detail("too_long", []string{"body", "paths"}, "List should have at most 200 items after validation", len(paths))})
			return
		}
		if hasCloud && len(cloudPaths) > 50 {
			validationError(w, r, locale, []map[string]any{detail("too_long", []string{"body", "cloud_paths"}, "List should have at most 50 items after validation", len(cloudPaths))})
			return
		}
		if len(paths) > 0 && hasCloud && len(cloudPaths) > 0 {
			validationError(w, r, locale, []map[string]any{detail("value_error", []string{"body"}, "Value error, paths and cloud_paths cannot be given together", nil)})
			return
		}
		if hasCloud && len(cloudPaths) > 0 {
			writeAppError(w, r, locale, apperr.BadRequest("errors.library.cloudUnsupported", nil))
			return
		}
		if len(paths) > 0 {
			resolved, err := a.resolveScanScope(ctx, id, name, paths)
			if err != nil {
				writeAppError(w, r, locale, err)
				return
			}
			scope = resolved
		}
	}
	active, err := a.activeLibraryJobs(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for _, job := range active {
		switch job.Type {
		case "library.scan":
			if job.Status == "running" || job.Status == "cancelling" {
				writeAppError(w, r, locale, apperr.Conflict("errors.library.phaseBusy", map[string]any{"name": name, "phase": scanPhaseLabel(locale, job.Progress)}))
				return
			}
		case "library.organize":
			writeAppError(w, r, locale, apperr.Conflict("errors.library.organizeBeforeScan", map[string]any{"name": name}))
			return
		case "library.transfer":
			writeAppError(w, r, locale, apperr.Conflict("errors.library.transferBeforeScan", map[string]any{"name": name}))
			return
		}
	}
	job, created, err := a.enqueueScanJob(ctx, id, name, clientOrigin(r, principalFromContext(ctx)), scope, nil, false, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	scoped := "no"
	count := len(scope)
	if count > 0 {
		scoped = "yes"
	}
	msg := i18n.T(locale, "library.operations.scanStartedScope", map[string]any{"name": name, "scoped": scoped, "count": count})
	envMsgKey := "library.operations.scanStarted"
	if !created {
		envMsgKey = "library.operations.scanRunning"
	}
	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"started": true, "message": msg, "job_id": job.ID, "created": created,
	}, i18n.T(locale, envMsgKey, map[string]any{"name": name}))
}

func (a *App) handleLibraryScanStop(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	name, exists := a.libraryName(ctx, id)
	if !exists {
		libraryConflictNotFound(w, r, locale, id)
		return
	}
	active, err := a.activeLibraryJobs(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	scanProg := ""
	scanActive := false
	for _, job := range active {
		if job.Type == "library.scan" {
			scanProg = job.Progress
			scanActive = true
		}
	}
	if scanActive {
		jobID := a.Library.ActiveScanJobID(ctx, id)
		if jobID != "" {
			job, accepted, err := a.Jobs.RequestCancel(ctx, jobID, i18n.T(locale, "library.operations.scanStopActor", nil), "")
			if err != nil {
				writeAppError(w, r, locale, err)
				return
			}
			a.Dispatcher.Wake()
			if job != nil && accepted {
				writeOK(w, map[string]any{"job_id": job.ID}, i18n.T(locale, "library.operations.scanStopping", map[string]any{"name": name}))
				return
			}
		}
		if scanActive {
			writeAppError(w, r, locale, apperr.Conflict("errors.library.phaseNotStoppable", map[string]any{"name": name, "phase": scanPhaseLabel(locale, scanProg)}))
			return
		}
	}
	if len(active) > 0 {
		// Another library job is running; surface a phase-not-stoppable error
		// rather than pretending there is no scan.
		job := active[0]
		if job.Type == "library.scan" {
			writeAppError(w, r, locale, apperr.Conflict("errors.library.phaseNotStoppable", map[string]any{"name": name, "phase": scanPhaseLabel(locale, job.Progress)}))
			return
		}
	}
	writeAppError(w, r, locale, apperr.Conflict("errors.library.noActiveScan", map[string]any{"name": name}))
}

// --- routing options / source providers ---

type labeledID struct {
	ID    int    `json:"id"`
	Label string `json:"label"`
}

type regionPreset struct {
	Key       string   `json:"key"`
	Label     string   `json:"label"`
	Countries []string `json:"countries"`
}

var movieGenreOrder = []struct {
	ID  int
	Key string
}{
	{28, "action"}, {12, "adventure"}, {16, "animation"}, {35, "comedy"}, {80, "crime"},
	{99, "documentary"}, {18, "drama"}, {10751, "family"}, {14, "fantasy"}, {36, "history"},
	{27, "horror"}, {10402, "music"}, {9648, "mystery"}, {10749, "romance"}, {878, "scienceFiction"},
	{10770, "tvMovie"}, {53, "thriller"}, {10752, "war"}, {37, "western"},
}

var tvGenreOrder = []struct {
	ID  int
	Key string
}{
	{10759, "actionAdventure"}, {16, "animation"}, {35, "comedy"}, {80, "crime"}, {99, "documentary"},
	{18, "drama"}, {10751, "family"}, {10762, "kids"}, {9648, "mystery"}, {10763, "news"},
	{10764, "reality"}, {10765, "scienceFictionFantasy"}, {10766, "soap"}, {10767, "talk"},
	{10768, "warPolitics"}, {37, "western"},
}

var countryOrder = []struct {
	Code string
	Key  string
}{
	{"CN", "mainlandChina"}, {"HK", "hongKong"}, {"TW", "taiwan"}, {"SG", "singapore"}, {"JP", "japan"},
	{"KR", "southKorea"}, {"US", "unitedStates"}, {"GB", "unitedKingdom"}, {"FR", "france"}, {"DE", "germany"},
	{"IT", "italy"}, {"ES", "spain"}, {"CA", "canada"}, {"AU", "australia"}, {"NZ", "newZealand"},
	{"IE", "ireland"}, {"IN", "india"}, {"TH", "thailand"}, {"RU", "russia"},
}

var presetOrder = []struct {
	Key       string
	MsgKey    string
	Countries []string
}{
	{"mainland", "library.routing.mainland", []string{"CN"}},
	{"hk_tw", "library.routing.hongKongTaiwan", []string{"HK", "TW"}},
	{"jp_kr", "library.routing.japanKorea", []string{"JP", "KR"}},
	{"us", "library.routing.unitedStates", []string{"US"}},
	{"europe", "library.routing.europe", []string{"GB", "FR", "DE", "IT", "ES", "IE"}},
	{"minor_lang", "library.routing.otherLanguages", []string{"IN", "TH", "RU"}},
}

func (a *App) handleLibraryRoutingOptions(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	movie := make([]labeledID, 0, len(movieGenreOrder))
	for _, g := range movieGenreOrder {
		movie = append(movie, labeledID{ID: g.ID, Label: i18n.T(locale, "media.genres."+g.Key, nil)})
	}
	tv := make([]labeledID, 0, len(tvGenreOrder))
	for _, g := range tvGenreOrder {
		tv = append(tv, labeledID{ID: g.ID, Label: i18n.T(locale, "media.genres."+g.Key, nil)})
	}
	presets := make([]regionPreset, 0, len(presetOrder))
	for _, p := range presetOrder {
		presets = append(presets, regionPreset{Key: p.Key, Label: i18n.T(locale, p.MsgKey, nil), Countries: p.Countries})
	}
	countries := map[string]string{}
	for _, c := range countryOrder {
		countries[c.Code] = i18n.T(locale, "media.regions."+c.Key, nil)
	}
	writeOK(w, map[string]any{
		"movie_genres": movie, "tv_genres": tv, "region_presets": presets, "country_names": countries,
	}, "success")
}

func (a *App) handleLibrarySourceProviders(w http.ResponseWriter, r *http.Request) {
	writeOK(w, []any{}, "success")
}

func (a *App) handleOrganizePreview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	if _, exists := a.libraryName(ctx, id); !exists {
		libraryConflictNotFound(w, r, locale, id)
		return
	}
	plan, err := a.Library.OrganizePlan(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if plan == nil {
		libraryConflictNotFound(w, r, locale, id)
		return
	}
	writeOK(w, plan, "success")
}

func (a *App) handleOrganizeStart(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	name, exists := a.libraryName(ctx, id)
	if !exists {
		libraryConflictNotFound(w, r, locale, id)
		return
	}
	active, err := a.activeLibraryJobs(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for _, job := range active {
		switch job.Type {
		case "library.organize":
			writeAppError(w, r, locale, apperr.Conflict("errors.library.organizeRunning", map[string]any{"name": name}))
			return
		case "library.scan":
			writeAppError(w, r, locale, apperr.Conflict("errors.library.phaseBeforeOrganize", map[string]any{"name": name, "phase": scanPhaseLabel(locale, job.Progress)}))
			return
		case "library.transfer", "library.metadata.refresh":
			writeAppError(w, r, locale, apperr.Conflict("errors.library.phaseBeforeOrganize", map[string]any{"name": name, "phase": scanPhaseLabel(locale, job.Progress)}))
			return
		}
	}
	plan, err := a.Library.OrganizePlan(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if plan == nil {
		libraryConflictNotFound(w, r, locale, id)
		return
	}
	subject := name
	dedupe := fmt.Sprintf("library.organize:%d", id)
	progress := map[string]any{
		"mode": "determinate", "phase": "organizing", "current": 0, "total": len(plan.Renames),
		"percent": func() float64 {
			if len(plan.Renames) == 0 {
				return 100
			}
			return 0
		}(),
		"details": map[string]any{"errors": 0},
	}
	for k, v := range storedFieldsFor("library.organize.queued", nil) {
		progress[k] = v
	}
	job, created, err := a.Jobs.Create(ctx, jobs.CreateArgs{
		JobType:         "library.organize",
		InputData:       map[string]any{"library_id": id, "plan": plan},
		Subject:         &subject,
		Resources:       []jobs.ResourceRef{{ResourceType: "library", ResourceID: strconv.FormatInt(id, 10), Relation: "target"}},
		DedupeKey:       &dedupe,
		ConflictPolicy:  "return_existing",
		HandlerRevision: "library.organize.v1",
		MaxAttempts:     3,
		Origin:          clientOrigin(r, principalFromContext(ctx)),
		Progress:        progress,
	})
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	a.Dispatcher.Wake()
	msgKey := "library.operations.organizeStarted"
	if !created {
		msgKey = "library.operations.organizeRunning"
	}
	msg := i18n.T(locale, msgKey, map[string]any{"name": name})
	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"started": true, "message": msg, "job_id": job.ID, "created": created,
	}, msg)
}

func storedFieldsFor(key string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{
		"message":        i18n.T("zh-Hans", key, params),
		"message_key":    key,
		"message_params": params,
	}
}
