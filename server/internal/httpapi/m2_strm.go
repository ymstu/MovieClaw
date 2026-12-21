package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func (a *App) registerStrmRoutes(r chi.Router) {
	r.Get("/api/v1/library-strm/pending", a.handleStrmPending)
	r.Post("/api/v1/library-strm/files/{file_id}/probe", a.handleStrmProbe)
}

func (a *App) handleStrmPending(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	q := r.URL.Query()
	var details []map[string]any
	var filter library.StrmPendingFilter
	if raw := q.Get("library_id"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			details = append(details, detail("int_parsing", []string{"query", "library_id"}, "Input should be a valid integer", raw))
		} else {
			filter.LibraryID = &n
		}
	}
	if raw := q.Get("media_item_id"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			details = append(details, detail("int_parsing", []string{"query", "media_item_id"}, "Input should be a valid integer", raw))
		} else {
			filter.MediaItemID = &n
		}
	}
	if raw := q.Get("season"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			details = append(details, detail("int_parsing", []string{"query", "season"}, "Input should be a valid integer", raw))
		} else {
			filter.Season = &n
		}
	}
	filter.ExcludeContainer = q["exclude_containers"]
	order := q.Get("order")
	if order == "" {
		order = "recent"
	}
	if order != "recent" && order != "episode" {
		details = append(details, detail("literal_error", []string{"query", "order"}, "Input should be 'recent' or 'episode'", order))
	}
	filter.Order = order
	limit := 20
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			details = append(details, detail("int_parsing", []string{"query", "limit"}, "Input should be a valid integer", raw))
		} else if n < 1 || n > 200 {
			details = append(details, detail("greater_than_equal", []string{"query", "limit"}, "Input should be between 1 and 200", raw))
		} else {
			limit = n
		}
	}
	filter.Limit = limit
	filter.Cursor = q.Get("cursor")
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	data, err := a.Library.ListStrmPending(ctx, filter)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, data, "success")
}

func (a *App) handleStrmProbe(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"path", "file_id"}, "Input should be a valid integer", chi.URLParam(r, "file_id"))})
		return
	}
	respect := true
	if raw, present := r.URL.Query()["respect_backoff"]; present && len(raw) > 0 && raw[0] != "" {
		switch strings.ToLower(raw[0]) {
		case "true", "1", "yes", "on":
			respect = true
		case "false", "0", "no", "off":
			respect = false
		default:
			validationError(w, r, locale, []map[string]any{detail("bool_parsing", []string{"query", "respect_backoff"}, "Input should be a valid boolean", raw[0])})
			return
		}
	}
	res, err := a.Library.ProbeStrmFile(ctx, fileID, respect)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if res.Status == "missing" {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.fileIdMissing", map[string]any{"id": fileID}))
		return
	}
	var errText any
	if res.ErrorKey != "" {
		errText = i18n.T(locale, res.ErrorKey, res.ErrorParams)
	} else if res.Error != "" {
		errText = res.Error
	}
	var nextRetry any
	if res.NextRetryAt != nil {
		nextRetry = settings.FormatAPITime(*res.NextRetryAt)
	}
	data := map[string]any{
		"file_id":       fileID,
		"status":        res.Status,
		"error":         errText,
		"next_retry_at": nextRetry,
		"container":     res.Container,
		"video_codec":   res.VideoCodec,
		"resolution":    res.Resolution,
	}
	writeOK(w, data, "success")
}
