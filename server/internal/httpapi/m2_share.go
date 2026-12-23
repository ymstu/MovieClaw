package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func (a *App) registerShareRoutes(r chi.Router) {
	r.Get("/api/v1/libraries/{library_id}/items/{media_item_id}/share", a.handleItemShareGet)
	r.Post("/api/v1/libraries/{library_id}/items/{media_item_id}/share", a.handleItemShareCreate)
	r.Delete("/api/v1/libraries/{library_id}/items/{media_item_id}/share", a.handleItemShareRevoke)
	r.Get("/api/v1/collections/{collection_id}/share", a.handleCollectionShareGet)
	r.Post("/api/v1/collections/{collection_id}/share", a.handleCollectionShareCreate)
	r.Delete("/api/v1/collections/{collection_id}/share", a.handleCollectionShareRevoke)
	r.Get("/api/v1/shares", a.handleSharesList)
	r.Delete("/api/v1/shares/{share_id}", a.handleSharesRevoke)
	a.registerSharePublicRoutes(r)
}

// shareView mirrors ShareView (item share: collection fields are null).
type shareView struct {
	ID             int64   `json:"id"`
	Slug           string  `json:"slug"`
	URL            string  `json:"url"`
	MediaItemID    *int64  `json:"media_item_id"`
	CollectionID   *int64  `json:"collection_id"`
	LibraryID      *int64  `json:"library_id"`
	Title          string  `json:"title"`
	Kind           *string `json:"kind"`
	Year           *int    `json:"year"`
	PosterURL      *string `json:"poster_url"`
	ItemCount      *int    `json:"item_count"`
	Password       *string `json:"password"`
	ExpiresAt      string  `json:"expires_at"`
	CreatedAt      string  `json:"created_at"`
	ViewCount      int     `json:"view_count"`
	LastAccessedAt *string `json:"last_accessed_at"`
}

func writeOKCode(w http.ResponseWriter, data any, code, message string) {
	if message == "" {
		message = "success"
	}
	writeJSON(w, http.StatusOK, successEnvelope{Success: true, Code: code, Message: message, Data: data})
}

func (a *App) shareExternalURL(ctx context.Context) string {
	raw, ok, err := a.Store.GetRaw(ctx, "app.server")
	if err != nil || !ok {
		return ""
	}
	var obj struct {
		ExternalURL string `json:"external_url"`
	}
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(obj.ExternalURL), "/")
}

func (a *App) assertShareItemInLibrary(w http.ResponseWriter, r *http.Request, locale string, p *auth.Principal, libID, itemID int64) bool {
	ctx := r.Context()
	if !a.visibleOrNotFound(w, r, locale, p, libID) {
		return false
	}
	var title string
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT title FROM media_item WHERE id = ?`, itemID).Scan(&title)
	if err == sql.ErrNoRows {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemRemoved", nil))
		return false
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return false
	}
	var exists int
	err = a.DB.SQL.QueryRowContext(ctx, `
SELECT 1 FROM library_file WHERE library_id = ? AND media_item_id = ? LIMIT 1`, libID, itemID).Scan(&exists)
	if err == sql.ErrNoRows {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemHasNoFiles", map[string]any{"title": title}))
		return false
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return false
	}
	return true
}

func (a *App) shareView(ctx context.Context, row *library.MediaShare) (*shareView, error) {
	var password *string
	if row.PasswordEncrypted != nil && *row.PasswordEncrypted != "" {
		plain, err := a.Box.Decrypt(*row.PasswordEncrypted)
		if err != nil {
			return nil, err
		}
		password = &plain
	}
	var lastAccessed *string
	if row.LastAccessedAt != nil {
		v := settings.FormatAPITime(*row.LastAccessedAt)
		lastAccessed = &v
	}
	if row.CollectionID != nil {
		collection, err := a.loadCollectionRow(ctx, *row.CollectionID)
		if err != nil {
			return nil, err
		}
		if collection == nil {
			return nil, apperr.NotFound("errors.collections.missing", nil)
		}
		items, err := a.collectionResolveItems(ctx, collection, &collectionScope{}, collectionQuery{})
		if err != nil {
			return nil, err
		}
		count := len(items)
		return &shareView{
			ID:             row.ID,
			Slug:           row.Slug,
			URL:            a.shareExternalURL(ctx) + "/s/" + row.Slug,
			CollectionID:   row.CollectionID,
			LibraryID:      row.LibraryID,
			Title:          collection.Name,
			ItemCount:      &count,
			Password:       password,
			ExpiresAt:      settings.FormatAPITime(row.ExpiresAt),
			CreatedAt:      settings.FormatAPITime(row.CreatedAt),
			ViewCount:      row.ViewCount,
			LastAccessedAt: lastAccessed,
		}, nil
	}
	var title, kind string
	var year sql.NullInt64
	var posterPath, posterFile sql.NullString
	err := a.DB.SQL.QueryRowContext(ctx, `
SELECT mi.title, mi.kind, mi.year, mi.poster_path, COALESCE(mm.poster_file, '')
FROM media_item mi
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE mi.id = ?`, *row.MediaItemID).Scan(&title, &kind, &year, &posterPath, &posterFile)
	if err == sql.ErrNoRows {
		return nil, apperr.NotFound("errors.share.mediaRemoved", nil)
	}
	if err != nil {
		return nil, err
	}
	kindPtr := kind
	return &shareView{
		ID:             row.ID,
		Slug:           row.Slug,
		URL:            a.shareExternalURL(ctx) + "/s/" + row.Slug,
		MediaItemID:    row.MediaItemID,
		CollectionID:   row.CollectionID,
		LibraryID:      row.LibraryID,
		Title:          title,
		Kind:           &kindPtr,
		Year:           nullInt(year),
		PosterURL:      a.itemAssetURL(posterFile, nullStringVal(posterPath)),
		ItemCount:      nil,
		Password:       password,
		ExpiresAt:      settings.FormatAPITime(row.ExpiresAt),
		CreatedAt:      settings.FormatAPITime(row.CreatedAt),
		ViewCount:      row.ViewCount,
		LastAccessedAt: lastAccessed,
	}, nil
}

func shareDaysParam(locale string) string {
	parts := make([]string, 0, 4)
	for _, d := range []int{1, 3, 7, 30} {
		parts = append(parts, i18n.T(locale, "units.duration.days", map[string]any{"count": d}))
	}
	return strings.Join(parts, i18n.T(locale, "common.list.slashSeparator", nil))
}

// parseShareCreatePayload mirrors ShareCreateRequest validation followed by
// share_service.create_share's expiry/password rules.
func parseShareCreatePayload(locale string, obj map[string]any) (int, *string, []map[string]any, *apperr.Error) {
	days := 7
	var details []map[string]any
	if raw, present := obj["expires_in_days"]; present {
		if n, ok := jsonArgInt64(obj, "expires_in_days"); ok {
			days = int(n)
		} else {
			details = append(details, detail("int_type", []string{"body", "expires_in_days"}, "Input should be a valid integer", raw))
		}
	}
	var password *string
	if raw, present := obj["password"]; present && raw != nil {
		if s, ok := raw.(string); ok {
			if utf8.RuneCountInString(s) > 64 {
				details = append(details, detail("string_too_long", []string{"body", "password"}, "String should have at most 64 characters", s))
			} else {
				cleaned := strings.TrimSpace(s)
				if cleaned != "" {
					password = &cleaned
				}
			}
		} else {
			details = append(details, detail("string_type", []string{"body", "password"}, "Input should be a valid string", raw))
		}
	}
	if len(details) > 0 {
		return 0, nil, details, nil
	}
	if days != 1 && days != 3 && days != 7 && days != 30 {
		return 0, nil, nil, apperr.BadRequest("errors.share.expiryInvalid", map[string]any{"days": shareDaysParam(locale)})
	}
	if password != nil {
		n := utf8.RuneCountInString(*password)
		if n < 4 || n > 32 {
			return 0, nil, nil, apperr.BadRequest("errors.share.passwordLength", map[string]any{
				"minimum": 4, "maximum": 32,
			})
		}
	}
	return days, password, nil, nil
}

func (a *App) handleItemShareGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok1 := int64Param(chi.URLParam(r, "library_id"))
	itemID, ok2 := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok1 {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	if !ok2 {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemRemoved", nil))
		return
	}
	if !a.assertShareItemInLibrary(w, r, locale, p, libID, itemID) {
		return
	}
	row, err := a.Library.ActiveItemShare(ctx, itemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeOK(w, nil, "success")
		return
	}
	view, err := a.shareView(ctx, row)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleItemShareCreate(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok1 := int64Param(chi.URLParam(r, "library_id"))
	itemID, ok2 := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok1 {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	if !ok2 {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemRemoved", nil))
		return
	}
	if !a.assertShareItemInLibrary(w, r, locale, p, libID, itemID) {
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
	days, password, details, appErr := parseShareCreatePayload(locale, obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if appErr != nil {
		writeAppError(w, r, locale, appErr)
		return
	}
	var encrypted *string
	if password != nil {
		value, err := a.Box.Encrypt(*password)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		encrypted = &value
	}
	row, created, err := a.Library.CreateItemShare(ctx, libID, itemID, days, encrypted, p.MemberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.shareView(ctx, row)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !created {
		writeOKCode(w, view, "SHARE_EXISTS", i18n.T(locale, "library.shares.movieAlreadyShared", nil))
		return
	}
	writeOK(w, view, i18n.T(locale, "library.shares.created", nil))
}

func (a *App) handleItemShareRevoke(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok1 := int64Param(chi.URLParam(r, "library_id"))
	itemID, ok2 := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok1 {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	if !ok2 {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemRemoved", nil))
		return
	}
	if !a.assertShareItemInLibrary(w, r, locale, p, libID, itemID) {
		return
	}
	row, err := a.Library.ActiveItemShare(ctx, itemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	revoked := row != nil
	if row != nil {
		if err := a.Library.RevokeShare(ctx, row.ID); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	writeOK(w, map[string]any{"revoked": revoked}, i18n.T(locale, "library.shares.cancelled", nil))
}
