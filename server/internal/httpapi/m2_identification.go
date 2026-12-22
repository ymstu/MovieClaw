package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

func (a *App) registerIdentificationRoutes(r chi.Router) {
	r.Get("/api/v1/libraries/identification/unidentified-files", a.handleUnidentifiedFiles)
	r.Get("/api/v1/libraries/identification/ignored-files", a.handleIgnoredFiles)
	r.Get("/api/v1/libraries/identification/review-cases", a.handleReviewCases)
	r.Post("/api/v1/libraries/identification/review-decisions", a.handleReviewDecisions)
	r.Post("/api/v1/libraries/identification/unidentified-file-ignores", a.handleIgnoreAllUnidentified)
	r.Post("/api/v1/libraries/identification/ignored-file-restorations", a.handleRestoreIgnored)
	r.Post("/api/v1/libraries/identification/file-title-assignments", a.handleClaimFiles)
	r.Post("/api/v1/libraries/identification/files/mark-as-extras", a.handleMarkAsExtras)
	r.Post("/api/v1/libraries/identification/files/{file_id}/title-assignment", a.handleClaimFile)
	r.Post("/api/v1/libraries/identification/files/{file_id}/ignore", a.handleIgnoreFile)
}

// libraryFilter reads the optional ?library_id= filter.
func libraryFilter(r *http.Request, locale string) (*int64, bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("library_id"))
	if raw == "" {
		return nil, true, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil, false, apperr.BadRequest("errors.common.invalidId", map[string]any{"value": raw})
	}
	return &id, true, nil
}

func (a *App) handleUnidentifiedFiles(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	filter, ok, err := libraryFilter(r, locale)
	if !ok {
		writeAppError(w, r, locale, err)
		return
	}
	groups, err := a.Library.ListUnidentified(r.Context(), locale, filter)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, groups, "success")
}

func (a *App) handleIgnoredFiles(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	filter, ok, err := libraryFilter(r, locale)
	if !ok {
		writeAppError(w, r, locale, err)
		return
	}
	groups, err := a.Library.ListIgnored(r.Context(), locale, filter)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, groups, "success")
}

func (a *App) handleReviewCases(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	filter, ok, err := libraryFilter(r, locale)
	if !ok {
		writeAppError(w, r, locale, err)
		return
	}
	groups, err := a.Library.ListReviewCases(r.Context(), filter)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, groups, "success")
}

// intListField parses a required non-empty integer array field.
func intListField(obj map[string]any, key string, details *[]map[string]any) []int64 {
	raw, present := obj[key]
	if !present {
		*details = append(*details, detail("missing", []string{"body", key}, "Field required", nil))
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		*details = append(*details, detail("list_type", []string{"body", key}, "Input should be a valid list", raw))
		return nil
	}
	out := make([]int64, 0, len(arr))
	for i, item := range arr {
		switch v := item.(type) {
		case float64:
			out = append(out, int64(v))
		case int64:
			out = append(out, v)
		case int:
			out = append(out, int64(v))
		case json.Number:
			n, err := v.Int64()
			if err != nil {
				*details = append(*details, detail("int_parsing", []string{"body", key, strconv.Itoa(i)}, "Input should be a valid integer", item))
				continue
			}
			out = append(out, n)
		default:
			*details = append(*details, detail("int_type", []string{"body", key, strconv.Itoa(i)}, "Input should be a valid integer", item))
		}
	}
	if len(out) == 0 && len(*details) == 0 {
		*details = append(*details, detail("too_short", []string{"body", key}, "List should have at least 1 item after validation", 0))
	}
	return out
}

func (a *App) handleReviewDecisions(w http.ResponseWriter, r *http.Request) {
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
	fileIDs := intListField(obj, "file_ids", &details)
	decision, _ := obj["decision"].(string)
	switch decision {
	case "accept_suggestion", "keep_current":
	case "":
		details = append(details, detail("missing", []string{"body", "decision"}, "Field required", nil))
	default:
		details = append(details, detail("enum", []string{"body", "decision"}, "Input should be 'accept_suggestion' or 'keep_current'", decision))
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	resolved, title, orphans, err := a.Library.ResolveReview(ctx, fileIDs, decision == "accept_suggestion")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(orphans) > 0 {
		a.Library.CleanOrphanItems(ctx, orphans)
	}
	msgKey := "library.operations.reviewKept"
	if decision == "accept_suggestion" {
		msgKey = "library.operations.reviewAccepted"
	}
	writeOK(w, map[string]any{"resolved": resolved}, i18n.T(locale, msgKey, map[string]any{"count": resolved, "title": title}))
}

func (a *App) handleIgnoreAllUnidentified(w http.ResponseWriter, r *http.Request) {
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
	libID, present := int64Field(obj, "library_id", &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if !present {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "library_id"}, "Field required", nil)})
		return
	}
	if _, exists := a.libraryName(ctx, libID); !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	cleared, displaced, err := a.Library.IgnoreAllUnidentified(ctx, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(displaced) > 0 {
		a.Library.CleanOrphanItems(ctx, displaced)
	}
	writeOK(w, map[string]any{"cleared": cleared},
		i18n.T(locale, "library.operations.unidentifiedIgnoredCount", map[string]any{"count": cleared}))
}

func (a *App) handleRestoreIgnored(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	fileIDs, ok := readFileIDs(w, r, locale)
	if !ok {
		return
	}
	restored, err := a.Library.RestoreIgnored(ctx, fileIDs)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if restored == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.ignoredRecordsMissing", nil))
		return
	}
	writeOK(w, map[string]any{"restored": restored},
		i18n.T(locale, "library.operations.filesRestored", map[string]any{"count": restored}))
}

func (a *App) handleMarkAsExtras(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	fileIDs, ok := readFileIDs(w, r, locale)
	if !ok {
		return
	}
	detached, displaced, err := a.Library.DetachAndIgnore(ctx, fileIDs)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if detached == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.recordsMissing", nil))
		return
	}
	if len(displaced) > 0 {
		a.Library.CleanOrphanItems(ctx, displaced)
	}
	writeOK(w, map[string]any{"detached": detached},
		i18n.T(locale, "library.operations.nonStandalone", map[string]any{"count": detached}))
}

func readFileIDs(w http.ResponseWriter, r *http.Request, locale string) ([]int64, bool) {
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return nil, false
	}
	var details []map[string]any
	fileIDs := intListField(obj, "file_ids", &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return nil, false
	}
	return fileIDs, true
}

func (a *App) handleIgnoreFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.recordMissing", map[string]any{"id": chi.URLParam(r, "file_id")}))
		return
	}
	var libraryID int64
	if err := a.DB.SQL.QueryRowContext(ctx, `SELECT library_id FROM library_file WHERE id = ?`, fileID).Scan(&libraryID); err != nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.recordMissing", map[string]any{"id": fileID}))
		return
	}
	_, displaced, err := a.Library.MarkIgnored(ctx, []int64{fileID})
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.Library.RefreshStats(ctx, libraryID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(displaced) > 0 {
		a.Library.CleanOrphanItems(ctx, displaced)
	}
	writeOK(w, map[string]any{}, i18n.T(locale, "library.operations.unidentifiedIgnored", nil))
}

func (a *App) handleClaimFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.recordMissing", map[string]any{"id": chi.URLParam(r, "file_id")}))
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
	titleRef, _ := obj["title_ref"].(string)
	if strings.TrimSpace(titleRef) == "" {
		details = append(details, detail("missing", []string{"body", "title_ref"}, "Field required", nil))
	}
	season := intFieldDefault(obj, "season_number", 0, &details)
	episode := intFieldDefault(obj, "episode_number", 0, &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	targetKind, tmdbID, err := assignmentTarget(titleRef)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	unit := [2]int{season, episode}
	title, claimed, orphans, err := a.Library.ClaimFiles(ctx, library.ClaimInput{
		FileIDs: []int64{fileID}, TMDBID: tmdbID, TargetKind: targetKind, ExplicitUnit: &unit,
	})
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(orphans) > 0 {
		a.Library.CleanOrphanItems(ctx, orphans)
	}
	if claimed == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.recordMissing", map[string]any{"id": fileID}))
		return
	}
	writeOK(w, map[string]any{}, i18n.T(locale, "library.operations.claimed", map[string]any{"title": title}))
}

func (a *App) handleClaimFiles(w http.ResponseWriter, r *http.Request) {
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
	fileIDs := intListField(obj, "file_ids", &details)
	titleRef, _ := obj["title_ref"].(string)
	if strings.TrimSpace(titleRef) == "" {
		details = append(details, detail("missing", []string{"body", "title_ref"}, "Field required", nil))
	}
	var seasonOverride *int
	if raw, present := obj["season_number"]; present && raw != nil {
		value := intFieldDefault(obj, "season_number", 0, &details)
		if value < 0 || value > 999 {
			details = append(details, detail("less_than_equal", []string{"body", "season_number"}, "Input should be between 0 and 999", raw))
		}
		seasonOverride = &value
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	targetKind, tmdbID, err := assignmentTarget(titleRef)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	title, claimed, orphans, err := a.Library.ClaimFiles(ctx, library.ClaimInput{
		FileIDs: fileIDs, TMDBID: tmdbID, TargetKind: targetKind, SeasonOverride: seasonOverride,
	})
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(orphans) > 0 {
		a.Library.CleanOrphanItems(ctx, orphans)
	}
	writeOK(w, map[string]any{"claimed": claimed},
		i18n.T(locale, "library.operations.filesClaimed", map[string]any{"count": claimed, "title": title}))
}

// assignmentTarget parses the Discover stable reference "tmdb:tv:1396".
func assignmentTarget(ref string) (string, int64, error) {
	parts := strings.Split(strings.TrimSpace(ref), ":")
	if len(parts) != 3 || parts[0] != "tmdb" {
		return "", 0, apperr.BadRequest("errors.library.titleRefRequired", map[string]any{"ref": ref})
	}
	kind := parts[1]
	if kind != "movie" && kind != "tv" {
		return "", 0, apperr.BadRequest("errors.library.titleRefRequired", map[string]any{"ref": ref})
	}
	id, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || id <= 0 {
		return "", 0, apperr.BadRequest("errors.library.titleRefRequired", map[string]any{"ref": ref})
	}
	return kind, id, nil
}

func intFieldDefault(obj map[string]any, key string, fallback int, details *[]map[string]any) int {
	raw, present := obj[key]
	if !present || raw == nil {
		return fallback
	}
	switch v := raw.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			*details = append(*details, detail("int_parsing", []string{"body", key}, "Input should be a valid integer", raw))
			return fallback
		}
		return int(n)
	}
	*details = append(*details, detail("int_type", []string{"body", key}, "Input should be a valid integer", raw))
	return fallback
}

func int64Field(obj map[string]any, key string, details *[]map[string]any) (int64, bool) {
	raw, present := obj[key]
	if !present || raw == nil {
		*details = append(*details, detail("missing", []string{"body", key}, "Field required", nil))
		return 0, false
	}
	switch v := raw.(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			*details = append(*details, detail("int_parsing", []string{"body", key}, "Input should be a valid integer", raw))
			return 0, false
		}
		return n, true
	}
	*details = append(*details, detail("int_type", []string{"body", key}, "Input should be a valid integer", raw))
	return 0, false
}

// registerMetadataRoutes wires the metadata refresh and artwork endpoints.
func (a *App) registerMetadataRoutes(r chi.Router) {
	r.Post("/api/v1/libraries/{library_id}/metadata/refresh", a.handleLibraryMetadataRefresh)
	r.Get("/api/v1/libraries/{library_id}/metadata/refresh/progress", a.handleLibraryMetadataProgress)
	r.Post("/api/v1/libraries/{library_id}/metadata/refresh/stop", a.handleLibraryMetadataStop)
	r.Post("/api/v1/libraries/{library_id}/items/{media_item_id}/metadata/refresh", a.handleItemMetadataRefresh)
	r.Post("/api/v1/libraries/{library_id}/items/{media_item_id}/reidentification-preview", a.handleReidentifyPreview)
	r.Post("/api/v1/libraries/{library_id}/items/{media_item_id}/reidentifications", a.handleReidentifyItem)
	r.Get("/api/v1/libraries/{library_id}/items/{media_item_id}/artwork", a.handleItemArtwork)
	r.Get("/api/v1/libraries/{library_id}/items/{media_item_id}/artwork/candidates", a.handleArtworkCandidates)
	r.Post("/api/v1/libraries/{library_id}/items/{media_item_id}/artwork/select", a.handleArtworkSelect)
}

func (a *App) handleLibraryMetadataRefresh(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	name, exists := a.libraryName(ctx, libID)
	if !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	job, created, err := a.enqueueMetadataRefreshJob(ctx, libID, name, clientOrigin(r, principalFromContext(ctx)))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	msgKey := "library.operations.metadataRunning"
	if created {
		msgKey = "library.operations.metadataStarted"
	}
	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"started": true, "job_id": job.ID, "created": created,
	}, i18n.T(locale, msgKey, map[string]any{"name": name}))
}

func (a *App) handleLibraryMetadataProgress(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	if _, exists := a.libraryName(ctx, libID); !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	view, err := a.metadataRefreshView(ctx, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleLibraryMetadataStop(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	name, exists := a.libraryName(ctx, libID)
	if !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	jobID, err := a.activeJobOfType(ctx, libID, "library.metadata.refresh")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if jobID == "" {
		writeAppError(w, r, locale, apperr.Conflict("errors.library.noMetadataRefresh", map[string]any{"name": name}))
		return
	}
	p := principalFromContext(ctx)
	if _, _, err := a.Jobs.RequestCancel(ctx, jobID, p.Name, ""); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{}, i18n.T(locale, "library.operations.metadataStopping", map[string]any{"name": name}))
}

func (a *App) handleItemMetadataRefresh(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemMissing", nil))
		return
	}
	if _, exists := a.libraryName(ctx, libID); !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	title, err := a.metadataItemTitle(ctx, libID, itemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	job, created, err := a.enqueueItemMetadataJob(ctx, libID, itemID, title, clientOrigin(r, principalFromContext(ctx)))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	msgKey := "library.operations.itemMetadataRunning"
	if created {
		msgKey = "library.operations.itemMetadataStarted"
	}
	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"started": true, "job_id": job.ID, "created": created,
	}, i18n.T(locale, msgKey, map[string]any{"title": title}))
}

// metadataItemTitle resolves an item that belongs to this library.
func (a *App) metadataItemTitle(ctx context.Context, libID, itemID int64) (string, error) {
	var title string
	err := a.DB.SQL.QueryRowContext(ctx, `
SELECT mi.title FROM media_item mi WHERE mi.id = ?
  AND (mi.scrape_library_id = ? OR EXISTS (SELECT 1 FROM library_file lf WHERE lf.media_item_id = mi.id AND lf.library_id = ?))`,
		itemID, libID, libID).Scan(&title)
	if err != nil {
		return "", apperr.NotFound("errors.library.itemMissing", nil)
	}
	return title, nil
}

func (a *App) handleArtworkCandidates(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemMissing", nil))
		return
	}
	if _, exists := a.libraryName(ctx, libID); !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	if _, err := a.metadataItemTitle(ctx, libID, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.Library.ListArtworkCandidates(ctx, itemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleArtworkSelect(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemMissing", nil))
		return
	}
	if _, exists := a.libraryName(ctx, libID); !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	if _, err := a.metadataItemTitle(ctx, libID, itemID); err != nil {
		writeAppError(w, r, locale, err)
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
	kind, _ := obj["kind"].(string)
	switch kind {
	case "poster", "backdrop", "logo":
	case "":
		details = append(details, detail("missing", []string{"body", "kind"}, "Field required", nil))
	default:
		details = append(details, detail("enum", []string{"body", "kind"}, "Input should be 'poster', 'backdrop' or 'logo'", kind))
	}
	var filePath *string
	if raw, present := obj["file_path"]; present && raw != nil {
		if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
			filePath = &s
		} else {
			details = append(details, detail("string_too_short", []string{"body", "file_path"}, "String should have at least 1 character", raw))
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	applied, err := a.Library.SelectArtwork(ctx, itemID, kind, filePath)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !applied {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemMissing", nil))
		return
	}
	label := i18n.T(locale, "library.artwork."+kind, nil)
	msgKey := "library.artwork.selected"
	if filePath == nil {
		msgKey = "library.artwork.autoRestored"
	}
	writeOK(w, map[string]any{"locked": filePath != nil}, i18n.T(locale, msgKey, map[string]any{"kind": label}))
}

func (a *App) handleReidentifyPreview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemMissing", nil))
		return
	}
	if _, exists := a.libraryName(ctx, libID); !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	if _, err := a.metadataItemTitle(ctx, libID, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	preview, err := a.Library.PreviewReidentify(ctx, libID, itemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if preview == nil {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	if len(preview.Errors) > 0 {
		writeAppError(w, r, locale, apperr.Conflict(preview.Errors[0], nil))
		return
	}
	writeOK(w, preview, "success")
}

func (a *App) handleReidentifyItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemMissing", nil))
		return
	}
	if _, exists := a.libraryName(ctx, libID); !exists {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	if _, err := a.metadataItemTitle(ctx, libID, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	active, err := a.activeLibraryJobs(ctx, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	name, _ := a.libraryName(ctx, libID)
	for _, item := range active {
		typ, prog, _ := strings.Cut(item, "|")
		if typ == "library.scan" || typ == "library.organize" || typ == "library.transfer" {
			writeAppError(w, r, locale, apperr.Conflict("errors.library.phaseBusy", map[string]any{"name": name, "phase": scanPhaseLabel(locale, prog)}))
			return
		}
	}
	result, err := a.Library.ReidentifyItem(ctx, libID, itemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(result.Errors) > 0 {
		writeAppError(w, r, locale, apperr.Conflict(result.Errors[0], nil))
		return
	}
	writeOK(w, result, result.Message)
}

// metadataRefreshView reads the active/latest refresh job of one library.
func (a *App) metadataRefreshView(ctx context.Context, libID int64) (map[string]any, error) {
	view := map[string]any{"refreshing": false}
	jobID, err := a.activeJobOfType(ctx, libID, "library.metadata.refresh")
	if err != nil {
		return nil, err
	}
	if jobID == "" {
		return view, nil
	}
	var status string
	var progressRaw string
	if err := a.DB.SQL.QueryRowContext(ctx, `SELECT status, COALESCE(progress, '') FROM job WHERE id = ?`, jobID).
		Scan(&status, &progressRaw); err != nil {
		return view, nil
	}
	var progress map[string]any
	_ = json.Unmarshal([]byte(progressRaw), &progress)
	current, _ := progress["current"].(float64)
	total, _ := progress["total"].(float64)
	details, _ := progress["details"].(map[string]any)
	failed, _ := details["failed"].(float64)
	view["refreshing"] = true
	view["processed"] = int(current)
	view["total"] = int(total)
	view["failed"] = int(failed)
	view["stopping"] = status == "cancelling"
	active := []map[string]any{}
	if title, ok := details["active_title"].(string); ok && title != "" {
		entry := map[string]any{"title": title}
		if itemID, ok := details["active_item_id"].(float64); ok {
			entry["media_item_id"] = int64(itemID)
		}
		if phase, ok := details["active_phase"].(string); ok {
			entry["phase"] = i18n.T(localeFromContext(ctx), phase, nil)
		}
		active = append(active, entry)
	}
	view["active"] = active
	return view, nil
}

// activeJobOfType returns the id of an active library job of one type.
func (a *App) activeJobOfType(ctx context.Context, libID int64, jobType string) (string, error) {
	var id string
	err := a.DB.SQL.QueryRowContext(ctx, `
SELECT j.id FROM job j JOIN job_resource r ON r.job_id = j.id
WHERE r.resource_type='library' AND r.resource_id=? AND r.relation='target'
  AND j.job_type=? AND j.status IN ('queued','running','retry_wait','cancelling','waiting')
ORDER BY j.created_at DESC LIMIT 1`, strconv.FormatInt(libID, 10), jobType).Scan(&id)
	if err != nil {
		return "", nil
	}
	return id, nil
}

func (a *App) enqueueMetadataRefreshJob(ctx context.Context, libID int64, name, origin string) (*jobs.Job, bool, error) {
	input := map[string]any{"library_id": libID}
	subject := name
	dedupeKey := "library.metadata.refresh:" + strconv.FormatInt(libID, 10)
	progress := jobs.DefaultProgress("library.scrape.queuedLibrary", nil)
	rawProgress, _ := json.Marshal(progress)
	var progressMap map[string]any
	_ = json.Unmarshal(rawProgress, &progressMap)
	job, created, err := a.Jobs.Create(ctx, jobs.CreateArgs{
		JobType:         "library.metadata.refresh",
		InputData:       input,
		Subject:         &subject,
		Resources:       []jobs.ResourceRef{{ResourceType: "library", ResourceID: strconv.FormatInt(libID, 10), Relation: "target"}},
		DedupeKey:       &dedupeKey,
		ConflictPolicy:  "return_existing",
		HandlerRevision: "library.metadata.refresh.v1",
		MaxAttempts:     2,
		Origin:          origin,
		Progress:        progressMap,
	})
	if err != nil {
		return nil, false, err
	}
	a.Dispatcher.Wake()
	return job, created, nil
}

func (a *App) enqueueItemMetadataJob(ctx context.Context, libID, itemID int64, title, origin string) (*jobs.Job, bool, error) {
	input := map[string]any{"library_id": libID, "media_item_id": itemID}
	subject := title
	dedupeKey := "media.metadata.refresh:" + strconv.FormatInt(itemID, 10)
	progress := jobs.DefaultProgress("library.scrape.queuedItem", nil)
	rawProgress, _ := json.Marshal(progress)
	var progressMap map[string]any
	_ = json.Unmarshal(rawProgress, &progressMap)
	job, created, err := a.Jobs.Create(ctx, jobs.CreateArgs{
		JobType:         "media.metadata.refresh",
		InputData:       input,
		Subject:         &subject,
		Resources:       []jobs.ResourceRef{{ResourceType: "library", ResourceID: strconv.FormatInt(libID, 10), Relation: "target"}},
		DedupeKey:       &dedupeKey,
		ConflictPolicy:  "return_existing",
		HandlerRevision: "media.metadata.refresh.v1",
		MaxAttempts:     2,
		Origin:          origin,
		Progress:        progressMap,
	})
	if err != nil {
		return nil, false, err
	}
	a.Dispatcher.Wake()
	return job, created, nil
}

// localeFromContext falls back to the source language outside a request.
func localeFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(localeKey{}).(string); ok && v != "" {
		return v
	}
	return "zh-Hans"
}
