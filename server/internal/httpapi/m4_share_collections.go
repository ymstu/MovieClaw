package httpapi

import (
	"errors"
	"net/http"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

func (a *App) collectionForShare(w http.ResponseWriter, r *http.Request, locale string) (*collectionRow, bool) {
	ctx := r.Context()
	id, ok := collectionPathID(w, r, locale, "collection_id")
	if !ok {
		return nil, false
	}
	row, err := a.loadCollectionRow(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.collections.missing", nil))
		return nil, false
	}
	if row.LibraryID != nil {
		p, ok := a.requireLogin(w, r, locale)
		if !ok {
			return nil, false
		}
		visible, err := a.Library.VisibleIDs(ctx, p)
		if err != nil {
			writeAppError(w, r, locale, err)
			return nil, false
		}
		if !visible[*row.LibraryID] {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": *row.LibraryID}))
			return nil, false
		}
	}
	return row, true
}

func (a *App) handleCollectionShareGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	row, ok := a.collectionForShare(w, r, locale)
	if !ok {
		return
	}
	share, err := a.Library.ActiveCollectionShare(ctx, row.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if share == nil {
		writeOK(w, nil, "success")
		return
	}
	view, err := a.shareView(ctx, share)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleCollectionShareCreate(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	row, ok := a.collectionForShare(w, r, locale)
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
	share, created, err := a.Library.CreateCollectionShare(ctx, row.ID, row.LibraryID, days, encrypted, p.MemberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.shareView(ctx, share)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !created {
		writeOKCode(w, view, "SHARE_EXISTS", i18n.T(locale, "library.shares.collectionAlreadyShared", nil))
		return
	}
	writeOK(w, view, i18n.T(locale, "library.shares.created", nil))
}

func (a *App) handleCollectionShareRevoke(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	row, ok := a.collectionForShare(w, r, locale)
	if !ok {
		return
	}
	share, err := a.Library.ActiveCollectionShare(ctx, row.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	revoked := share != nil
	if share != nil {
		if err := a.Library.RevokeShare(ctx, share.ID); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	writeOK(w, map[string]any{"revoked": revoked}, i18n.T(locale, "library.shares.cancelled", nil))
}

func shareNotFoundErr(err error) bool {
	var appErr *apperr.Error
	return errors.As(err, &appErr) && appErr.Status == http.StatusNotFound
}

func (a *App) handleSharesList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	rows, err := a.Library.ListActiveShares(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views := make([]*shareView, 0, len(rows))
	for _, row := range rows {
		view, err := a.shareView(ctx, row)
		if err != nil {
			if shareNotFoundErr(err) {
				continue
			}
			writeAppError(w, r, locale, err)
			return
		}
		views = append(views, view)
	}
	writeOK(w, views, "success")
}

func (a *App) handleSharesRevoke(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	id, ok := collectionPathID(w, r, locale, "share_id")
	if !ok {
		return
	}
	row, err := a.Library.ShareByID(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.share.missing", nil))
		return
	}
	if err := a.Library.RevokeShare(ctx, row.ID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"revoked": true}, i18n.T(locale, "library.shares.cancelled", nil))
}
