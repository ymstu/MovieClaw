package httpapi

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

// registerMissingRoutes wires the missing-inventory endpoints. The static
// /libraries/missing-record-clearances path is registered before the
// /libraries/{library_id}/... templates so chi keeps it as its own route.
func (a *App) registerMissingRoutes(r chi.Router) {
	r.Post("/api/v1/libraries/missing-record-clearances", a.handleMissingClear)
	r.Get("/api/v1/libraries/{library_id}/missing", a.handleMissingList)
}

// missingFileView mirrors MissingFileView.
type missingFileView struct {
	ID            int64  `json:"id"`
	FilePath      string `json:"file_path"`
	SeasonNumber  int    `json:"season_number"`
	EpisodeNumber int    `json:"episode_number"`
	SizeBytes     int64  `json:"size_bytes"`
}

// missingItemView mirrors MissingItemView.
type missingItemView struct {
	MediaItemID    int64             `json:"media_item_id"`
	Kind           string            `json:"kind"`
	TMDBID         *int64            `json:"tmdb_id"`
	Title          string            `json:"title"`
	Year           *int64            `json:"year"`
	PosterURL      *string           `json:"poster_url"`
	SubscriptionID *int64            `json:"subscription_id"`
	Files          []missingFileView `json:"files"`
}

func (a *App) handleMissingList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	items, err := a.Library.ListMissing(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views := make([]missingItemView, 0, len(items))
	for _, item := range items {
		views = append(views, a.missingItemDTO(ctx, item))
	}
	writeOK(w, views, "success")
}

func (a *App) missingItemDTO(ctx context.Context, item library.MissingItem) missingItemView {
	files := make([]missingFileView, 0, len(item.Files))
	for _, f := range item.Files {
		files = append(files, missingFileView{
			ID:            f.ID,
			FilePath:      f.FilePath,
			SeasonNumber:  f.SeasonNumber,
			EpisodeNumber: f.EpisodeNumber,
			SizeBytes:     f.SizeBytes,
		})
	}
	var posterFile sql.NullString
	if item.PosterFile != "" {
		posterFile = sql.NullString{String: item.PosterFile, Valid: true}
	}
	return missingItemView{
		MediaItemID:    item.MediaItemID,
		Kind:           item.Kind,
		TMDBID:         item.TMDBID,
		Title:          item.Title,
		Year:           item.Year,
		PosterURL:      a.itemAssetURL(posterFile, item.PosterPath),
		SubscriptionID: item.SubscriptionID,
		Files:          files,
	}
}

// parseMissingClearPayload mirrors MissingClearPayload: library_id required,
// media_item_id optional (absent = the whole library).
func parseMissingClearPayload(obj map[string]any) (int64, *int64, []map[string]any) {
	var details []map[string]any
	var libID int64
	raw, present := obj["library_id"]
	if !present {
		details = append(details, detail("missing", []string{"body", "library_id"}, "Field required", nil))
	} else if n, ok := jsonArgInt64(obj, "library_id"); ok {
		libID = n
	} else {
		details = append(details, detail("int_type", []string{"body", "library_id"}, "Input should be a valid integer", raw))
	}
	var mediaItemID *int64
	if raw, present := obj["media_item_id"]; present && raw != nil {
		if n, ok := jsonArgInt64(obj, "media_item_id"); ok {
			mediaItemID = &n
		} else {
			details = append(details, detail("int_type", []string{"body", "media_item_id"}, "Input should be a valid integer", raw))
		}
	}
	return libID, mediaItemID, details
}

func (a *App) handleMissingClear(w http.ResponseWriter, r *http.Request) {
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
	libID, mediaItemID, details := parseMissingClearPayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	cleared, err := a.Library.ClearMissing(ctx, libID, mediaItemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"cleared": cleared},
		i18n.T(locale, "library.operations.missingCleaned", map[string]any{"count": cleared}))
}
