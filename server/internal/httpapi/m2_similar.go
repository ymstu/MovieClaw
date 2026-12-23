package httpapi

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

func (a *App) registerSimilarRoutes(r chi.Router) {
	r.Get("/api/v1/libraries/{library_id}/items/{media_item_id}/similar", a.handleItemSimilar)
}

func (a *App) handleItemSimilar(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok1 := int64Param(chi.URLParam(r, "library_id"))
	itemID, ok2 := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok1 {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": chi.URLParam(r, "library_id")}))
		return
	}
	if !ok2 {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemMissing", nil))
		return
	}
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !visible[libID] {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": libID}))
		return
	}
	q := r.URL.Query()
	limit := 12
	if vals, present := q["limit"]; present && len(vals) > 0 {
		raw := vals[0]
		v, err := strconv.Atoi(raw)
		if err != nil {
			validationError(w, r, locale, []map[string]any{
				detail("int_parsing", []string{"query", "limit"}, "Input should be a valid integer, unable to parse string as an integer", raw),
			})
			return
		}
		if v < 1 {
			validationError(w, r, locale, []map[string]any{
				detail("greater_than_equal", []string{"query", "limit"}, "Input should be greater than or equal to 1", raw),
			})
			return
		}
		if v > 30 {
			validationError(w, r, locale, []map[string]any{
				detail("less_than_equal", []string{"query", "limit"}, "Input should be less than or equal to 30", raw),
			})
			return
		}
		limit = v
	}
	excludeSeries := false
	if vals, present := q["exclude_series"]; present && len(vals) > 0 {
		raw := vals[0]
		switch strings.ToLower(raw) {
		case "0", "off", "f", "false", "n", "no":
			excludeSeries = false
		case "1", "on", "t", "true", "y", "yes":
			excludeSeries = true
		default:
			validationError(w, r, locale, []map[string]any{
				detail("bool_parsing", []string{"query", "exclude_series"}, "Input should be a valid boolean", raw),
			})
			return
		}
	}
	contentLimit := library.ContentLimitForPrincipal(p)
	if err := a.assertSimilarItemVisible(ctx, itemID, visible, contentLimit); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var kind string
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT kind FROM media_item WHERE id = ?`, itemID).Scan(&kind)
	if err == sql.ErrNoRows {
		writeOK(w, []itemView{}, "success")
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if kind != "movie" && kind != "tv" {
		writeOK(w, []itemView{}, "success")
		return
	}
	scope, err := a.similarLibraryScope(ctx, kind, visible, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	matches, err := a.Library.SimilarItemIDs(ctx, itemID, kind, scope, contentLimit, limit, excludeSeries)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views := make([]itemView, 0, len(matches))
	for _, match := range matches {
		li, err := a.loadItem(ctx, match.LibraryID, match.ItemID, p.OwnerID())
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if li == nil {
			continue
		}
		views = append(views, li.view)
	}
	writeOK(w, views, "success")
}

func (a *App) assertSimilarItemVisible(ctx context.Context, itemID int64, visible map[int64]bool, limit *library.ContentLimit) error {
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT library_id FROM library_file
WHERE media_item_id = ? AND library_id IS NOT NULL`, itemID)
	if err != nil {
		return err
	}
	libraryIDs := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		libraryIDs[id] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if len(libraryIDs) == 0 {
		var scrapeLibraryID sql.NullInt64
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT scrape_library_id FROM media_item WHERE id = ?`, itemID).Scan(&scrapeLibraryID)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if !scrapeLibraryID.Valid {
			return nil
		}
		libraryIDs[scrapeLibraryID.Int64] = true
	}
	visibleAny := false
	for id := range libraryIDs {
		if visible[id] {
			visibleAny = true
			break
		}
	}
	if !visibleAny {
		return apperr.NotFound("errors.library.itemMissing", nil)
	}
	if limit.Unrestricted() {
		return nil
	}
	var rating sql.NullString
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT content_rating FROM media_metadata WHERE media_item_id = ?`, itemID).Scan(&rating)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	var ratingPtr *string
	if err == nil && rating.Valid {
		v := rating.String
		ratingPtr = &v
	}
	if !limit.Allows(ratingPtr) {
		return apperr.NotFound("errors.library.itemMissing", nil)
	}
	return nil
}

func (a *App) similarLibraryScope(ctx context.Context, kind string, visible map[int64]bool, currentLibraryID int64) (map[int64]bool, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT id FROM library WHERE kind = ? AND exclude_from_home = 0`, kind)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	scope := map[int64]bool{currentLibraryID: true}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if visible[id] {
			scope[id] = true
		}
	}
	return scope, rows.Err()
}
