package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
)

type uiSidebarPrefs struct {
	Transparency apiFloat `json:"transparency"`
	Brightness   apiFloat `json:"brightness"`
	Depth        apiFloat `json:"depth"`
}

type uiScrimPrefs struct {
	Blur apiFloat `json:"blur"`
	Dark apiFloat `json:"dark"`
}

type uiNavPrefs struct {
	Order  []string  `json:"order"`
	Hidden *[]string `json:"hidden"`
}

type uiHomeRowPref struct {
	ID           string  `json:"id"`
	Sort         *string `json:"sort"`
	Order        *string `json:"order"`
	Name         *string `json:"name"`
	Unwatched    *bool   `json:"unwatched"`
	Unfinished   *bool   `json:"unfinished"`
	Hidden       *bool   `json:"hidden"`
	LibraryID    *int64  `json:"library_id"`
	CollectionID *int64  `json:"collection_id"`
	MediaKind    *string `json:"media_kind"`
}

type uiHomePrefs struct {
	Rows []uiHomeRowPref `json:"rows"`
}

type uiPosterBadgePrefs struct {
	Rating          bool     `json:"rating"`
	Year            bool     `json:"year"`
	Resolution      bool     `json:"resolution"`
	Format          bool     `json:"format"`
	Ended           bool     `json:"ended"`
	Airing          bool     `json:"airing"`
	ChineseSubtitle bool     `json:"chinese_subtitle"`
	Progress        bool     `json:"progress"`
	Unwatched       bool     `json:"unwatched"`
	HoverOnly       bool     `json:"hover_only"`
	MinRating       apiFloat `json:"min_rating"`
}

type uiReelsPrefs struct {
	UseClips bool `json:"use_clips"`
}

type uiPreferences struct {
	Language     string             `json:"language"`
	Theme        string             `json:"theme"`
	ThemeDesktop *string            `json:"theme_desktop"`
	ThemeMobile  *string            `json:"theme_mobile"`
	Sidebar      uiSidebarPrefs     `json:"sidebar"`
	Scrim        uiScrimPrefs       `json:"scrim"`
	Nav          uiNavPrefs         `json:"nav"`
	Home         uiHomePrefs        `json:"home"`
	PosterBadges uiPosterBadgePrefs `json:"poster_badges"`
	Reels        uiReelsPrefs       `json:"reels"`
}

func defaultUIPreferences() uiPreferences {
	return uiPreferences{
		Language:     "auto",
		Theme:        "silver",
		ThemeDesktop: nil,
		ThemeMobile:  nil,
		Sidebar:      uiSidebarPrefs{Transparency: 0.49, Brightness: -0.36, Depth: 28.0},
		Scrim:        uiScrimPrefs{Blur: 13.0, Dark: 0.69},
		Nav:          uiNavPrefs{Order: []string{}, Hidden: nil},
		Home:         uiHomePrefs{Rows: []uiHomeRowPref{}},
		PosterBadges: uiPosterBadgePrefs{MinRating: 0.0},
		Reels:        uiReelsPrefs{UseClips: false},
	}
}

func uiPrefPtr[T any](v T) *T { return &v }

func uiPrefFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

type uiPrefPresence struct {
	language    bool
	navHidden   bool
	posterBadge bool
	reels       bool
}

// parseUIPreferences parses a JSON object into the normalized preference model.
// Missing fields take defaults; unknown fields are ignored. When filterRated is
// true, legacy "rated" home rows are dropped before validation.
func parseUIPreferences(obj map[string]any, filterRated bool) (uiPreferences, uiPrefPresence, bool) {
	out := defaultUIPreferences()
	var flags uiPrefPresence
	if obj == nil {
		return out, flags, true
	}

	if v, present := obj["language"]; present {
		flags.language = true
		s, ok := v.(string)
		if !ok {
			return out, flags, false
		}
		switch s {
		case "auto", "zh-Hans", "en", "de", "es":
			out.Language = s
		default:
			return out, flags, false
		}
	}
	if v, present := obj["theme"]; present {
		s, ok := v.(string)
		if !ok || utf8.RuneCountInString(s) > 32 {
			return out, flags, false
		}
		out.Theme = s
	}
	for _, item := range []struct {
		key string
		dst **string
	}{
		{"theme_desktop", &out.ThemeDesktop},
		{"theme_mobile", &out.ThemeMobile},
	} {
		v, present := obj[item.key]
		if !present {
			continue
		}
		if v == nil {
			*item.dst = nil
			continue
		}
		s, ok := v.(string)
		if !ok || utf8.RuneCountInString(s) > 32 {
			return out, flags, false
		}
		*item.dst = uiPrefPtr(s)
	}

	if v, present := obj["sidebar"]; present {
		m, ok := v.(map[string]any)
		if !ok {
			return out, flags, false
		}
		if x, ok := m["transparency"]; ok {
			f, valid := uiPrefFloat(x)
			if !valid || f < 0 || f > 1 {
				return out, flags, false
			}
			out.Sidebar.Transparency = apiFloat(f)
		}
		if x, ok := m["brightness"]; ok {
			f, valid := uiPrefFloat(x)
			if !valid || f < -1 || f > 1 {
				return out, flags, false
			}
			out.Sidebar.Brightness = apiFloat(f)
		}
		if x, ok := m["depth"]; ok {
			f, valid := uiPrefFloat(x)
			if !valid || f < 10 || f > 90 {
				return out, flags, false
			}
			out.Sidebar.Depth = apiFloat(f)
		}
	}
	if v, present := obj["scrim"]; present {
		m, ok := v.(map[string]any)
		if !ok {
			return out, flags, false
		}
		if x, ok := m["blur"]; ok {
			f, valid := uiPrefFloat(x)
			if !valid || f < 0 || f > 40 {
				return out, flags, false
			}
			out.Scrim.Blur = apiFloat(f)
		}
		if x, ok := m["dark"]; ok {
			f, valid := uiPrefFloat(x)
			if !valid || f < 0 || f > 1 {
				return out, flags, false
			}
			out.Scrim.Dark = apiFloat(f)
		}
	}
	if v, present := obj["nav"]; present {
		m, ok := v.(map[string]any)
		if !ok {
			return out, flags, false
		}
		if x, ok := m["order"]; ok {
			arr, valid := uiPrefStringList(x, 64)
			if !valid {
				return out, flags, false
			}
			out.Nav.Order = arr
		}
		if x, ok := m["hidden"]; ok {
			flags.navHidden = true
			if x == nil {
				out.Nav.Hidden = nil
			} else {
				arr, valid := uiPrefStringList(x, 64)
				if !valid {
					return out, flags, false
				}
				out.Nav.Hidden = &arr
			}
		}
	}
	if v, present := obj["home"]; present {
		m, ok := v.(map[string]any)
		if !ok {
			return out, flags, false
		}
		if x, ok := m["rows"]; ok {
			rows, valid := x.([]any)
			if !valid || len(rows) > 128 {
				return out, flags, false
			}
			seen := map[string]bool{}
			parsed := make([]uiHomeRowPref, 0, len(rows))
			for _, raw := range rows {
				if filterRated {
					if rm, ok := raw.(map[string]any); ok && rm["id"] == "rated" {
						continue
					}
				}
				row, valid := parseUIHomeRow(raw)
				if !valid || seen[row.ID] {
					return out, flags, false
				}
				seen[row.ID] = true
				parsed = append(parsed, row)
			}
			out.Home.Rows = parsed
		}
	}
	if v, present := obj["poster_badges"]; present {
		flags.posterBadge = true
		m, ok := v.(map[string]any)
		if !ok {
			return out, flags, false
		}
		for _, item := range []struct {
			key string
			dst *bool
		}{
			{"rating", &out.PosterBadges.Rating},
			{"year", &out.PosterBadges.Year},
			{"resolution", &out.PosterBadges.Resolution},
			{"format", &out.PosterBadges.Format},
			{"ended", &out.PosterBadges.Ended},
			{"airing", &out.PosterBadges.Airing},
			{"chinese_subtitle", &out.PosterBadges.ChineseSubtitle},
			{"progress", &out.PosterBadges.Progress},
			{"unwatched", &out.PosterBadges.Unwatched},
			{"hover_only", &out.PosterBadges.HoverOnly},
		} {
			if x, ok := m[item.key]; ok {
				b, valid := x.(bool)
				if !valid {
					return out, flags, false
				}
				*item.dst = b
			}
		}
		if x, ok := m["min_rating"]; ok {
			f, valid := uiPrefFloat(x)
			if !valid || f < 0 || f > 10 {
				return out, flags, false
			}
			out.PosterBadges.MinRating = apiFloat(f)
		}
	}
	if v, present := obj["reels"]; present {
		flags.reels = true
		m, ok := v.(map[string]any)
		if !ok {
			return out, flags, false
		}
		if x, ok := m["use_clips"]; ok {
			b, valid := x.(bool)
			if !valid {
				return out, flags, false
			}
			out.Reels.UseClips = b
		}
	}
	return out, flags, true
}

func uiPrefStringList(v any, maxLen int) ([]string, bool) {
	arr, ok := v.([]any)
	if !ok || len(arr) > maxLen {
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

func parseUIHomeRow(raw any) (uiHomeRowPref, bool) {
	row, ok := raw.(map[string]any)
	if !ok {
		return uiHomeRowPref{}, false
	}
	id, ok := row["id"].(string)
	if !ok || !reelHomeRowIDRe.MatchString(id) {
		return uiHomeRowPref{}, false
	}
	out := uiHomeRowPref{ID: id}
	if v, present := row["sort"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			return uiHomeRowPref{}, false
		}
		custom := strings.HasPrefix(id, "row:")
		var allowed map[string]bool
		switch {
		case id == "favorites":
			allowed = reelFavoritesSorts
		case custom || strings.HasPrefix(id, "lib:") || strings.HasPrefix(id, "kind:"):
			allowed = reelHomeRowSorts
		default:
			allowed = map[string]bool{}
		}
		if !allowed[s] {
			return uiHomeRowPref{}, false
		}
		out.Sort = uiPrefPtr(s)
	}
	if v, present := row["order"]; present && v != nil {
		s, ok := v.(string)
		if !ok || (s != "asc" && s != "desc") {
			return uiHomeRowPref{}, false
		}
		out.Order = uiPrefPtr(s)
	}
	if v, present := row["name"]; present && v != nil {
		s, ok := v.(string)
		if !ok || utf8.RuneCountInString(s) > 40 {
			return uiHomeRowPref{}, false
		}
		out.Name = uiPrefPtr(s)
	}
	for _, item := range []struct {
		key string
		dst **bool
	}{
		{"unwatched", &out.Unwatched},
		{"unfinished", &out.Unfinished},
		{"hidden", &out.Hidden},
	} {
		if v, present := row[item.key]; present && v != nil {
			b, ok := v.(bool)
			if !ok {
				return uiHomeRowPref{}, false
			}
			*item.dst = uiPrefPtr(b)
		}
	}
	sources := 0
	for _, item := range []struct {
		key string
		dst **int64
	}{
		{"library_id", &out.LibraryID},
		{"collection_id", &out.CollectionID},
	} {
		if v, present := row[item.key]; present && v != nil {
			n, ok := mapInt64Value(v)
			if !ok || n < 1 {
				return uiHomeRowPref{}, false
			}
			*item.dst = uiPrefPtr(n)
			sources++
		}
	}
	if v, present := row["media_kind"]; present && v != nil {
		s, ok := v.(string)
		if !ok || (s != "movie" && s != "tv" && s != "video") {
			return uiHomeRowPref{}, false
		}
		out.MediaKind = uiPrefPtr(s)
		sources++
	}
	custom := strings.HasPrefix(id, "row:")
	if custom && sources != 1 {
		return uiHomeRowPref{}, false
	}
	if !custom && sources != 0 {
		return uiHomeRowPref{}, false
	}
	return out, true
}

func (a *App) readStoredUIPreferences(ctx context.Context, p *auth.Principal) (uiPreferences, error) {
	if p != nil && p.Kind == "member" {
		var raw sql.NullString
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT ui_prefs FROM member WHERE id = ?`, p.MemberID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return defaultUIPreferences(), nil
		}
		if err != nil {
			return uiPreferences{}, err
		}
		if !raw.Valid || strings.TrimSpace(raw.String) == "" {
			return defaultUIPreferences(), nil
		}
		parsed, ok := decodeReelPrefsJSON(raw.String)
		if !ok {
			return defaultUIPreferences(), nil
		}
		obj, ok := parsed.(map[string]any)
		if !ok {
			return defaultUIPreferences(), nil
		}
		prefs, _, ok := parseUIPreferences(obj, true)
		if !ok {
			return defaultUIPreferences(), nil
		}
		return prefs, nil
	}
	raw, ok, err := a.Store.GetRaw(ctx, "ui.preferences")
	if err != nil {
		return uiPreferences{}, err
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return defaultUIPreferences(), nil
	}
	parsed, ok := decodeReelPrefsJSON(raw)
	if !ok {
		return defaultUIPreferences(), nil
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return defaultUIPreferences(), nil
	}
	prefs, _, ok := parseUIPreferences(obj, true)
	if !ok {
		return defaultUIPreferences(), nil
	}
	return prefs, nil
}

func (a *App) registerUIPreferenceRoutes(r chi.Router) {
	r.Get("/api/v1/ui/preferences", a.handleUIPreferencesGet)
	r.Put("/api/v1/ui/preferences", a.handleUIPreferencesPut)
}

func (a *App) handleUIPreferencesGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	ctx := r.Context()
	prefs, err := a.readStoredUIPreferences(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, prefs, "success")
}

func (a *App) handleUIPreferencesPut(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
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
	prefs, flags, valid := parseUIPreferences(obj, false)
	if !valid {
		validationError(w, r, locale, []map[string]any{detail("value_error", []string{"body"}, "Input should be valid", obj)})
		return
	}
	ctx := r.Context()
	stored, err := a.readStoredUIPreferences(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !flags.language {
		prefs.Language = stored.Language
	}
	if !flags.navHidden {
		if stored.Nav.Hidden == nil {
			prefs.Nav.Hidden = nil
		} else {
			h := append([]string{}, (*stored.Nav.Hidden)...)
			prefs.Nav.Hidden = &h
		}
	}
	if !flags.posterBadge {
		prefs.PosterBadges = stored.PosterBadges
	}
	if !flags.reels {
		prefs.Reels = stored.Reels
	}
	if p.Kind == "member" {
		raw, err := pyjson.Compact(prefs)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if _, err := a.DB.SQL.ExecContext(ctx, `UPDATE member SET ui_prefs = ?, updated_at = ? WHERE id = ?`,
			string(raw), formatDBNow(), p.MemberID); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	} else {
		raw, err := pyjson.Spaced(prefs)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if err := a.Store.SetRaw(ctx, "ui.preferences", string(raw)); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	writeOK(w, prefs, i18n.T(locale, "settings.appearance.preferencesSaved", nil))
}

var _ = apperr.BadRequest
