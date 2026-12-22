package httpapi

import (
	"net/http"
	"path/filepath"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

// registerSourceAnnotationRoutes wires the season-wide media source
// annotation endpoints. Both paths are static and must stay ahead of the
// /libraries/{library_id} templates.
func (a *App) registerSourceAnnotationRoutes(r chi.Router) {
	r.Get("/api/v1/libraries/media-source-annotations/candidates", a.handleAnnotationCandidates)
	r.Post("/api/v1/libraries/media-source-annotations", a.handleAnnotateMediaSource)
}

// annotationCandidateView mirrors MediaSourceAnnotationCandidateView.
type annotationCandidateView struct {
	FileID            int64   `json:"file_id"`
	FileName          string  `json:"file_name"`
	EpisodeNumber     int     `json:"episode_number"`
	SizeBytes         int64   `json:"size_bytes"`
	MediaSource       *string `json:"media_source"`
	MediaSourceManual bool    `json:"media_source_manual"`
}

func (a *App) handleAnnotationCandidates(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	q := r.URL.Query()
	var details []map[string]any
	var mediaItemID int64
	if values, present := q["media_item_id"]; !present {
		details = append(details, detail("missing", []string{"query", "media_item_id"}, "Field required", nil))
	} else {
		raw := values[0]
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			details = append(details, detail("int_parsing", []string{"query", "media_item_id"}, "Input should be a valid integer, unable to parse string as an integer", raw))
		} else {
			mediaItemID = n
		}
	}
	seasonNumber := 0
	if values, present := q["season_number"]; present {
		raw := values[0]
		n, err := strconv.Atoi(raw)
		switch {
		case err != nil:
			details = append(details, detail("int_parsing", []string{"query", "season_number"}, "Input should be a valid integer, unable to parse string as an integer", raw))
		case n < 0:
			details = append(details, detail("greater_than_equal", []string{"query", "season_number"}, "Input should be greater than or equal to 0", raw))
		default:
			seasonNumber = n
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	candidates, err := a.Library.ListAnnotationCandidates(ctx, mediaItemID, seasonNumber)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views := make([]annotationCandidateView, 0, len(candidates))
	for _, c := range candidates {
		views = append(views, annotationCandidateView{
			FileID:            c.ID,
			FileName:          filepath.Base(c.FilePath),
			EpisodeNumber:     c.EpisodeNumber,
			SizeBytes:         c.SizeBytes,
			MediaSource:       c.MediaSource,
			MediaSourceManual: c.MediaSourceManual,
		})
	}
	writeOK(w, views, "success")
}

func (a *App) handleAnnotateMediaSource(w http.ResponseWriter, r *http.Request) {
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
	var mediaItemID int64
	if raw, present := obj["media_item_id"]; !present {
		details = append(details, detail("missing", []string{"body", "media_item_id"}, "Field required", nil))
	} else if n, ok := jsonArgInt64(obj, "media_item_id"); ok {
		mediaItemID = n
	} else {
		details = append(details, detail("int_type", []string{"body", "media_item_id"}, "Input should be a valid integer", raw))
	}
	seasonNumber := 0
	if raw, present := obj["season_number"]; !present {
		details = append(details, detail("missing", []string{"body", "season_number"}, "Field required", nil))
	} else if n, ok := jsonArgInt64(obj, "season_number"); ok {
		if n < 0 {
			details = append(details, detail("greater_than_equal", []string{"body", "season_number"}, "Input should be greater than or equal to 0", raw))
		} else {
			seasonNumber = int(n)
		}
	} else {
		details = append(details, detail("int_type", []string{"body", "season_number"}, "Input should be a valid integer", raw))
	}
	mediaSource := ""
	if raw, present := obj["media_source"]; !present {
		details = append(details, detail("missing", []string{"body", "media_source"}, "Field required", nil))
	} else {
		s, isString := raw.(string)
		valid := false
		if isString {
			switch s {
			case "Remux", "Blu-ray", "WEB-DL", "WEBRip", "HDTV", "user-lowest":
				valid = true
			}
		}
		if !valid {
			details = append(details, detail("literal_error", []string{"body", "media_source"},
				"Input should be 'Remux', 'Blu-ray', 'WEB-DL', 'WEBRip', 'HDTV' or 'user-lowest'", raw))
		} else {
			mediaSource = s
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	result, err := a.Library.AnnotateMediaSource(ctx, mediaItemID, seasonNumber, mediaSource)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	label := mediaSource
	if mediaSource == "user-lowest" {
		label = i18n.T(locale, "library.operations.lowestSource", nil)
	}
	message := i18n.T(locale, "library.operations.sourceUpdated", map[string]any{
		"files": result.Files, "source": label, "snapshots": result.Snapshots,
	})
	writeOK(w, result, message)
}
