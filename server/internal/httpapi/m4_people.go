package httpapi

import (
	"database/sql"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
)

type peopleCreditView struct {
	MediaItemID int64   `json:"media_item_id"`
	Kind        string  `json:"kind"`
	TMDBID      int64   `json:"tmdb_id"`
	Title       string  `json:"title"`
	Year        *int    `json:"year"`
	PosterURL   *string `json:"poster_url"`
	LibraryID   *int64  `json:"library_id"`
	Department  string  `json:"department"`
	Character   *string `json:"character"`
}

type peopleShowView struct {
	TMDBPersonID int64              `json:"tmdb_person_id"`
	Name         string             `json:"name"`
	OriginalName *string            `json:"original_name"`
	AvatarURL    *string            `json:"avatar_url"`
	Credits      []peopleCreditView `json:"credits"`
}

func peopleCreditTitle(locale string, translations sql.NullString, fallback string) string {
	obj := showcaseJSONObject(translations)
	if obj == nil {
		return fallback
	}
	if v, ok := obj[showcaseReaderLanguage(locale)].(string); ok && v != "" {
		return v
	}
	return fallback
}

func (a *App) handlePeopleShow(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	rawID := discoverPathParam(r, "tmdb_person_id")
	tmdbPersonID, err := strconv.ParseInt(strings.TrimSpace(rawID), 10, 64)
	if err != nil {
		validationError(w, r, locale, []map[string]any{
			detail("int_parsing", []string{"path", "tmdb_person_id"}, "Input should be a valid integer, unable to parse string as an integer", rawID),
		})
		return
	}
	var personID int64
	var name string
	var originalName, profilePath sql.NullString
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT id, name, original_name, profile_path FROM person WHERE tmdb_person_id = ? LIMIT 1`, tmdbPersonID).
		Scan(&personID, &name, &originalName, &profilePath)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.people.missing", nil))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}

	type creditRow struct {
		peopleCreditView
		creditOrder int
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT mi.id, mi.kind, COALESCE(mi.tmdb_id, 0), mi.title, mi.title_translations, mi.year,
       mi.poster_path, mm.poster_file, mip.department, mip.character, mip.credit_order
FROM media_item_person mip
JOIN media_item mi ON mi.id = mip.media_item_id
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE mip.person_id = ?`, personID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var creditRows []creditRow
	for rows.Next() {
		var c creditRow
		var titleTranslations, posterPath, posterFile, character sql.NullString
		var year sql.NullInt64
		if err := rows.Scan(&c.MediaItemID, &c.Kind, &c.TMDBID, &c.Title, &titleTranslations, &year,
			&posterPath, &posterFile, &c.Department, &character, &c.creditOrder); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		c.Year = nullInt(year)
		c.Title = peopleCreditTitle(locale, titleTranslations, c.Title)
		c.PosterURL = a.itemAssetURL(posterFile, posterPath.String)
		c.Character = nullStr(character)
		creditRows = append(creditRows, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = rows.Close()

	librariesOf := map[int64]map[int64]bool{}
	if len(creditRows) > 0 {
		itemIDs := make([]int64, 0, len(creditRows))
		for _, c := range creditRows {
			itemIDs = append(itemIDs, c.MediaItemID)
		}
		libRows, err := a.DB.SQL.QueryContext(ctx, `
SELECT media_item_id, library_id FROM library_file
WHERE media_item_id IN (`+playlistPlaceholders(len(itemIDs))+`)`, int64Args(itemIDs)...)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		for libRows.Next() {
			var itemID, libID int64
			if err := libRows.Scan(&itemID, &libID); err != nil {
				_ = libRows.Close()
				writeAppError(w, r, locale, err)
				return
			}
			if librariesOf[itemID] == nil {
				librariesOf[itemID] = map[int64]bool{}
			}
			librariesOf[itemID][libID] = true
		}
		if err := libRows.Err(); err != nil {
			_ = libRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		_ = libRows.Close()
	}

	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	filtered := make([]creditRow, 0, len(creditRows))
	for _, c := range creditRows {
		libraries := librariesOf[c.MediaItemID]
		if len(libraries) == 0 {
			continue
		}
		disjoint := true
		for libID := range libraries {
			if visible[libID] {
				disjoint = false
				break
			}
		}
		if disjoint {
			continue
		}
		var minLib int64
		for libID := range libraries {
			if visible[libID] && (minLib == 0 || libID < minLib) {
				minLib = libID
			}
		}
		if minLib != 0 {
			v := minLib
			c.LibraryID = &v
		}
		filtered = append(filtered, c)
	}
	if len(filtered) == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.people.worksMissing", nil))
		return
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		di, dj := 1, 1
		if filtered[i].Department == "cast" {
			di = 0
		}
		if filtered[j].Department == "cast" {
			dj = 0
		}
		if di != dj {
			return di < dj
		}
		if filtered[i].creditOrder != filtered[j].creditOrder {
			return filtered[i].creditOrder < filtered[j].creditOrder
		}
		yi, yj := 0, 0
		if filtered[i].Year != nil {
			yi = *filtered[i].Year
		}
		if filtered[j].Year != nil {
			yj = *filtered[j].Year
		}
		return yi > yj
	})
	credits := make([]peopleCreditView, 0, len(filtered))
	for _, c := range filtered {
		credits = append(credits, c.peopleCreditView)
	}

	writeOK(w, peopleShowView{
		TMDBPersonID: tmdbPersonID,
		Name:         name,
		OriginalName: nullStr(originalName),
		AvatarURL:    a.libraryPeopleAvatarURL(ctx, profilePath.String),
		Credits:      credits,
	}, "success")
}
