package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
)

func (a *App) handleItemArtwork(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok1 := int64Param(chi.URLParam(r, "library_id"))
	itemID, ok2 := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok1 || !ok2 {
		if !ok1 {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": chi.URLParam(r, "library_id")}))
		} else {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.itemRemoved", nil))
		}
		return
	}
	if !a.visibleOrNotFound(w, r, locale, p, libID) {
		return
	}
	q := r.URL.Query()
	kind := "poster"
	if vals, present := q["kind"]; present && len(vals) > 0 {
		kind = vals[0]
	}
	var details []map[string]any
	if kind != "poster" && kind != "fanart" && kind != "extrafanart" {
		details = append(details, detail("literal_error", []string{"query", "kind"}, "Input should be 'poster', 'fanart' or 'extrafanart'", kind))
	}
	index := 0
	if vals, present := q["index"]; present && len(vals) > 0 {
		raw := vals[0]
		v, err := strconv.Atoi(raw)
		if err != nil {
			details = append(details, detail("int_parsing", []string{"query", "index"}, "Input should be a valid integer, unable to parse string as an integer", raw))
		} else if v < 0 {
			details = append(details, detail("greater_than_equal", []string{"query", "index"}, "Input should be greater than or equal to 0", raw))
		} else if v > 10000 {
			details = append(details, detail("less_than_equal", []string{"query", "index"}, "Input should be less than or equal to 10000", raw))
		} else {
			index = v
		}
	}
	if vals, present := q["w"]; present && len(vals) > 0 {
		raw := vals[0]
		v, err := strconv.Atoi(raw)
		if err != nil {
			details = append(details, detail("int_parsing", []string{"query", "w"}, "Input should be a valid integer, unable to parse string as an integer", raw))
		} else if v < 1 {
			details = append(details, detail("greater_than_equal", []string{"query", "w"}, "Input should be greater than or equal to 1", raw))
		} else if v > 10000 {
			details = append(details, detail("less_than_equal", []string{"query", "w"}, "Input should be less than or equal to 10000", raw))
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	paths, err := a.Library.LocalItemArtworks(ctx, libID, itemID, kind)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(paths) == 0 || index >= len(paths) {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.localArtworkMissing", nil))
		return
	}
	path := paths[index]
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.localArtworkMissing", nil))
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	serveFileWithRanges(w, r, path, info.Size(), localArtworkContentType(path))
}

func localArtworkContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".svg":
		return "image/svg+xml"
	case ".tbn":
		return "image/jpeg"
	}
	return "application/octet-stream"
}
