package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

func sharePrincipal(row *library.MediaShare) *auth.Principal {
	return &auth.Principal{
		Kind:     "share",
		Name:     "share:" + row.Slug,
		MemberID: shareVisitorMemberID,
		Share: &auth.ShareGrant{
			ID:           row.ID,
			Slug:         row.Slug,
			LibraryID:    row.LibraryID,
			MediaItemID:  row.MediaItemID,
			CollectionID: row.CollectionID,
			ExpiresAt:    row.ExpiresAt,
		},
	}
}

// sharePlaybackHandler is the visitor gate for /api/v1/share/{slug}/playback/*:
// it validates the share and unlock cookie, then delegates to the member
// handler with a share principal injected into the request context.
func (a *App) sharePlaybackHandler(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		locale := localeFrom(r)
		slug, ok := shareSlugParam(w, r, locale)
		if !ok {
			return
		}
		row, ok := a.shareAccessFor(w, r, locale, slug)
		if !ok {
			return
		}
		next(w, r.WithContext(withPrincipal(r.Context(), sharePrincipal(row))))
	}
}

func (a *App) shareGrantRow(ctx context.Context, grant *auth.ShareGrant) (*library.MediaShare, error) {
	row, err := a.loadPublicShare(ctx, grant.Slug)
	if err != nil {
		return nil, err
	}
	return row, nil
}

func (a *App) assertSharePlaybackPayload(ctx context.Context, grant *auth.ShareGrant, fileID int64, hasFile bool, itemID int64, hasItem bool) error {
	if hasFile {
		f, err := a.m4LoadFile(ctx, fileID)
		if err != nil {
			return err
		}
		if f == nil || f.MediaItemID == nil {
			return apperr.NotFound("errors.share.fileMissing", nil)
		}
		if grant.LibraryID != nil && (f.LibraryID == nil || *f.LibraryID != *grant.LibraryID) {
			return apperr.NotFound("errors.share.fileMissing", nil)
		}
		row, err := a.shareGrantRow(ctx, grant)
		if err != nil {
			return err
		}
		return a.assertShareItemVisible(ctx, row, *f.MediaItemID)
	}
	if !hasItem {
		return apperr.NotFound("errors.share.noPlayableFile", nil)
	}
	row, err := a.shareGrantRow(ctx, grant)
	if err != nil {
		return err
	}
	return a.assertShareItemVisible(ctx, row, itemID)
}

// sharePlaybackItemLibrary mirrors Python _visible_item: the item must exist
// and have at least one ledger row in a library visible to the share.
func (a *App) sharePlaybackItemLibrary(ctx context.Context, row *library.MediaShare, itemID int64) (int64, error) {
	var one int
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT 1 FROM media_item WHERE id = ?`, itemID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, apperr.NotFound("errors.playback.itemMissing", nil)
	}
	if err != nil {
		return 0, err
	}
	visible, err := a.shareVisibleLibraries(ctx, row)
	if err != nil {
		return 0, err
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT library_id FROM library_file
WHERE media_item_id = ? AND library_id IS NOT NULL
ORDER BY library_id`, itemID)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var libID int64
		if err := rows.Scan(&libID); err != nil {
			return 0, err
		}
		if visible[libID] {
			return libID, nil
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return 0, apperr.NotFound("errors.playback.noPlayableFile", nil)
}

func (a *App) handleSharePlaybackProgress(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p := principalFromContext(ctx)
	if p == nil || p.Share == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.share.missing", nil))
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
	in, details := parsePlaybackProgress(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	row, err := a.shareGrantRow(ctx, p.Share)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.assertShareItemVisible(ctx, row, in.MediaItemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	devID := playbackWebDeviceIDFor(shareVisitorMemberID, in.DeviceID)
	clientInfo := webClientInfo(devID, r.UserAgent())
	unit := playbackUnitKey{ItemID: in.MediaItemID, Season: in.SeasonNumber, Episode: in.Episode}
	switch in.Event {
	case "start":
		a.playActivity.reportStart(devID, shareVisitorMemberID, clientInfo, unit)
	case "stop":
		a.playActivity.reportStop(devID)
	default:
		a.playActivity.reportProgress(devID, shareVisitorMemberID, clientInfo, unit, in.PositionMs, in.Paused)
	}
	endedByAdmin := in.Event != "stop" && a.playActivity.deviceEnded(devID)
	position := int64(0)
	if in.PositionMs != nil {
		position = *in.PositionMs
	}
	writeOK(w, playbackStateView{
		PositionMs: position, Played: false, PlayCount: 0, DurationMs: nil,
		AudioTrack: in.AudioTrack, SubtitleTrack: in.Subtitle, EndedByAdmin: endedByAdmin,
	}, "success")
}

func (a *App) handleSharePlaybackItem(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p := principalFromContext(ctx)
	if p == nil || p.Share == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.share.missing", nil))
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.itemNotFound", nil))
		return
	}
	row, err := a.shareGrantRow(ctx, p.Share)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.assertShareItemVisible(ctx, row, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	libID, err := a.sharePlaybackItemLibrary(ctx, row, itemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	li, err := a.loadItem(ctx, libID, itemID, shareVisitorMemberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if li == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.itemNotFound", nil))
		return
	}
	poster := shareRewriteURL(li.view.PosterURL, row.Slug, shareGrantLibraryID(row), itemID)
	thumb := shareRewriteURL(li.view.ThumbURL, row.Slug, shareGrantLibraryID(row), itemID)
	writeOK(w, playbackItemView{
		MediaItemID: itemID, LibraryID: libID, Kind: li.view.Kind, Title: li.view.Title,
		Year: li.view.Year, PosterURL: poster, ThumbURL: thumb, Seasons: nil,
	}, "success")
}

func (a *App) handleSharePlaybackEpisodes(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p := principalFromContext(ctx)
	if p == nil || p.Share == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.share.missing", nil))
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.itemNotFound", nil))
		return
	}
	var details []map[string]any
	seasonRaw, present := shareQueryRaw(r, "season_number")
	var season int64
	if !present {
		details = append(details, detail("missing", []string{"query", "season_number"}, "Field required", nil))
	} else if v, ok := int64Param(seasonRaw); !ok {
		details = append(details, detail("int_parsing", []string{"query", "season_number"}, "Input should be a valid integer", seasonRaw))
	} else if v < 0 {
		details = append(details, detail("greater_than_equal", []string{"query", "season_number"}, "Input should be greater than or equal to 0", seasonRaw))
	} else {
		season = v
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	row, err := a.shareGrantRow(ctx, p.Share)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.assertShareItemVisible(ctx, row, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if _, err := a.sharePlaybackItemLibrary(ctx, row, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	resp, err := a.buildEpisodes(ctx, itemID, int(season), shareVisitorMemberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for i := range resp.Episodes {
		resp.Episodes[i].StillURL = shareRewriteURL(resp.Episodes[i].StillURL, row.Slug, shareGrantLibraryID(row), itemID)
	}
	writeOK(w, resp, "success")
}

func (a *App) registerSharePlaybackRoutes(r chi.Router) {
	r.Post("/api/v1/share/{slug}/playback/decide", a.sharePlaybackHandler(a.handlePlaybackDecide))
	r.Post("/api/v1/share/{slug}/playback/sessions", a.sharePlaybackHandler(a.handlePlaybackSession))
	r.Post("/api/v1/share/{slug}/playback/sessions/{session_id}/ping", a.sharePlaybackHandler(a.handlePlaybackSessionPing))
	r.Delete("/api/v1/share/{slug}/playback/sessions/{session_id}", a.sharePlaybackHandler(a.handlePlaybackSessionStop))
	r.Get("/api/v1/share/{slug}/playback/sessions/{session_id}/diagnostics", a.sharePlaybackHandler(a.handlePlaybackSessionDiagnostics))
	r.Post("/api/v1/share/{slug}/playback/progress", a.sharePlaybackHandler(a.handleSharePlaybackProgress))
	r.Get("/api/v1/share/{slug}/playback/items/{media_item_id}", a.sharePlaybackHandler(a.handleSharePlaybackItem))
	r.Get("/api/v1/share/{slug}/playback/items/{media_item_id}/episodes", a.sharePlaybackHandler(a.handleSharePlaybackEpisodes))
}
