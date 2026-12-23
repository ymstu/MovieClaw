package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

// Reels preview mirrors movieclaw_api.services.reels.preview: the large card
// preview plays either the 30 seconds before the resume point (source=resume)
// or the same highlight picked for the reel feed (source=highlight).

const (
	reelRecapMS       = 30_000
	reelMinRecapMS    = 10_000
	reelKeyframeSnapS = 6.0
)

func (a *App) handleReelPreview(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	rawID := chi.URLParam(r, "media_item_id")
	itemID, ok := int64Param(rawID)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"path", "media_item_id"},
			"Input should be a valid integer, unable to parse string as an integer", rawID)})
		return
	}
	q := r.URL.Query()
	var details []map[string]any
	source := "highlight"
	if q.Has("source") {
		raw := q.Get("source")
		if raw != "resume" && raw != "highlight" {
			details = append(details, detail("literal_error", []string{"query", "source"},
				"Input should be 'resume' or 'highlight'", raw))
		} else {
			source = raw
		}
	}
	zero := int64(0)
	season := reelIntQuery(q, "season", 0, &zero, nil, &details)
	episode := reelIntQuery(q, "episode", 0, &zero, nil, &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	modes := map[string]bool{}
	modesRaw := "seek"
	if q.Has("modes") {
		modesRaw = q.Get("modes")
	}
	for _, m := range strings.Split(modesRaw, ",") {
		m = strings.TrimSpace(m)
		if m != "" {
			modes[m] = true
		}
	}
	item, err := a.buildReelPreview(r.Context(), p, itemID, source, int(season), int(episode), locale, modes)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, item, "success")
}

func (a *App) reelAssertItemVisible(ctx context.Context, p *auth.Principal, itemID int64) error {
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		return err
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT library_id FROM library_file WHERE media_item_id = ? AND library_id IS NOT NULL`, itemID)
	if err != nil {
		return err
	}
	libs := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		libs[id] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(libs) == 0 {
		var scrape sql.NullInt64
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT scrape_library_id FROM media_item WHERE id = ?`, itemID).Scan(&scrape)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !scrape.Valid {
			return nil
		}
		libs[scrape.Int64] = true
	}
	allowed := false
	for id := range libs {
		if visible[id] {
			allowed = true
			break
		}
	}
	if !allowed {
		return apperr.NotFound("errors.library.itemMissing", nil)
	}
	limit := library.ContentLimitForPrincipal(p)
	if limit.Unrestricted() {
		return nil
	}
	var rating sql.NullString
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT content_rating FROM media_metadata WHERE media_item_id = ?`, itemID).Scan(&rating)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var raw *string
	if rating.Valid {
		v := rating.String
		raw = &v
	}
	if !limit.Allows(raw) {
		return apperr.NotFound("errors.library.itemMissing", nil)
	}
	return nil
}

func (a *App) buildReelPreview(ctx context.Context, p *auth.Principal, itemID int64, source string, season, episode int, locale string, modes map[string]bool) (*reelItemView, error) {
	if err := a.reelAssertItemVisible(ctx, p, itemID); err != nil {
		return nil, err
	}
	libraries, err := a.reelPlayableLibraries(ctx, p)
	if err != nil {
		return nil, err
	}
	filesByItem, err := a.reelFilesOf(ctx, []int64{itemID}, sortedLibIDs(libraries))
	if err != nil {
		return nil, err
	}
	files := filesByItem[itemID]
	if len(files) == 0 {
		return nil, nil
	}
	kind := reelUnitKind(libraries[files[0].LibraryID])
	memberID := p.OwnerID()
	clipActive, err := a.reelClipActiveFor(ctx, p, modes)
	if err != nil {
		return nil, err
	}
	if clipActive {
		return a.reelClipPreview(ctx, p, itemID, kind, files, memberID, locale)
	}
	var candidate *reelCandidate
	if source == "resume" {
		candidate, err = a.reelRecapCandidate(ctx, memberID, itemID, kind, files, season, episode)
		if err != nil {
			return nil, err
		}
	}
	if candidate == nil {
		chosen := reelChooseFile(files, kind)
		if chosen == nil {
			return nil, nil
		}
		ref := reelFileRefFromFile(chosen, kind)
		call := a.reelStartSegmentCall(ref)
		select {
		case <-call.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if call.seg == nil {
			return nil, nil
		}
		candidate = &reelCandidate{MediaItemID: itemID, Kind: kind, File: chosen, Segment: call.seg}
	}
	items, err := a.reelAssemble(ctx, p, []reelCandidate{*candidate}, memberID, locale)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	item := items[0]
	item.Play.Subtitle = nil
	return &item, nil
}

func (a *App) reelRecapCandidate(ctx context.Context, memberID, itemID int64, kind string, files []reelLibraryFile, season, episode int) (*reelCandidate, error) {
	if kind != "episode" {
		season, episode = 0, 0
	}
	var positionMS, played int64
	err := a.DB.SQL.QueryRowContext(ctx, `
SELECT position_ms, played FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		memberID, itemID, season, episode).Scan(&positionMS, &played)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if played != 0 || positionMS < reelMinRecapMS {
		return nil, nil
	}
	unitFiles := make([]reelLibraryFile, 0, len(files))
	for _, f := range files {
		if f.SeasonNumber == season && f.EpisodeNumber == episode {
			unitFiles = append(unitFiles, f)
		}
	}
	chosen := reelChooseFile(unitFiles, "movie")
	if chosen == nil {
		return nil, nil
	}
	ref := reelFileRefFromFile(chosen, kind)
	index := reelIndexFor(ref)
	endMS := positionMS
	if index != nil && index.DurationS > 0 {
		if capMS := int64(index.DurationS * 1000); endMS > capMS {
			endMS = capMS
		}
	}
	targetS := float64(endMS-reelRecapMS) / 1000.0
	if targetS < 0 {
		targetS = 0
	}
	times := make([]float64, 0)
	if index != nil {
		for _, k := range index.Keyframes {
			times = append(times, k.TimeS)
		}
	}
	startS := targetS
	i := reelBisectRight(times, targetS+1e-3) - 1
	if i >= 0 && targetS-times[i] <= reelKeyframeSnapS {
		startS = times[i]
	}
	startMS := int64(math.RoundToEven(startS * 1000))
	if endMS-startMS < reelMinRecapMS {
		return nil, nil
	}
	prefetch := []reelByteRangeView{}
	if index != nil {
		for _, r := range reelPrefetchFor(index, startS) {
			prefetch = append(prefetch, reelByteRangeView(r))
		}
	}
	seg := &reelSegment{
		FileID: chosen.ID, StartMS: startMS, EndMS: endMS, Method: "resume",
		Score: 0, Prefetch: prefetch,
	}
	return &reelCandidate{MediaItemID: itemID, Kind: kind, File: chosen, Segment: seg}, nil
}
