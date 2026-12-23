package httpapi

import (
	"context"
	"net/http"
	"sort"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func (a *App) handleMissingRedownload(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	var libID, itemID int64
	if _, present := obj["library_id"]; !present {
		details = append(details, detail("missing", []string{"body", "library_id"}, "Field required", nil))
	} else if n, ok := jsonArgInt64(obj, "library_id"); ok {
		libID = n
	} else {
		details = append(details, detail("int_type", []string{"body", "library_id"}, "Input should be a valid integer", obj["library_id"]))
	}
	if _, present := obj["media_item_id"]; !present {
		details = append(details, detail("missing", []string{"body", "media_item_id"}, "Field required", nil))
	} else if n, ok := jsonArgInt64(obj, "media_item_id"); ok {
		itemID = n
	} else {
		details = append(details, detail("int_type", []string{"body", "media_item_id"}, "Input should be a valid integer", obj["media_item_id"]))
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	meta, err := a.Library.Meta(ctx, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if meta == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": libID}))
		return
	}
	item, err := a.getMediaItemRow(ctx, itemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if item == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemMissing", nil))
		return
	}
	missing, err := a.Library.ListMissing(ctx, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	unitsMap := map[[2]int]bool{}
	for _, mi := range missing {
		if mi.MediaItemID != itemID {
			continue
		}
		for _, f := range mi.Files {
			unitsMap[[2]int{f.SeasonNumber, f.EpisodeNumber}] = true
		}
	}
	if len(unitsMap) == 0 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.library.noMissingFiles", nil))
		return
	}
	var units [][2]int
	for u := range unitsMap {
		units = append(units, u)
	}
	sort.Slice(units, func(i, j int) bool {
		if units[i][0] != units[j][0] {
			return units[i][0] < units[j][0]
		}
		return units[i][1] < units[j][1]
	})
	sub, requeued, err := a.redownloadMissingUnits(ctx, item, units, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"subscription_id": sub.ID, "requeued": requeued}, i18n.T(locale, "library.operations.missingResubscribed", map[string]any{
		"title": item.Title, "count": len(units),
	}))
}

func (a *App) redownloadMissingUnits(ctx context.Context, item *mediaItemRow, units [][2]int, libID int64) (*subRow, int, error) {
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	existing, err := a.getSubRowByMediaItem(ctx, item.ID)
	if err != nil {
		return nil, 0, err
	}
	if existing == nil {
		var seasons []int
		if item.Kind == "tv" {
			seen := map[int]bool{}
			for _, u := range units {
				if !seen[u[0]] {
					seen[u[0]] = true
					seasons = append(seasons, u[0])
				}
			}
			sort.Ints(seasons)
		}
		var tmdbID int64
		if item.TMDBID.Valid {
			tmdbID = item.TMDBID.Int64
		}
		doubanID := ""
		if item.DoubanID.Valid {
			doubanID = item.DoubanID.String
		}
		lib := libID
		in := subscriptionInput{SelectionMode: "rules", SelectedSeasons: seasons, LibraryID: &lib}
		sub, err := a.createSubscription(ctx, item.Kind, tmdbID, doubanID, in, nil, &lib)
		if err != nil {
			return nil, 0, err
		}
		rows, err := a.loadWanted(ctx, sub.ID, false)
		if err != nil {
			return nil, 0, err
		}
		byKey := map[[2]int]*wantedRow{}
		for _, w := range rows {
			byKey[[2]int{w.SeasonNumber, w.EpisodeNumber}] = w
		}
		forced := 0
		for _, u := range units {
			w := byKey[u]
			if w == nil {
				// The subscription's expected-unit list does not always cover a
				// missing file (e.g. an episode absent from media_episode), so
				// create the ticket explicitly and queue it immediately.
				if _, err := a.insertWanted(ctx, sub, expectedUnit{SeasonNumber: u[0], EpisodeNumber: u[1]}, &now, 1); err != nil {
					return nil, 0, err
				}
				forced++
				continue
			}
			if w.Status != "wanted" {
				continue
			}
			if !w.NextSearchAt.Valid || stringsTrim(w.NextSearchAt.String) == "" || m3DBTimeAfter(w.NextSearchAt.String, now) {
				_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE wanted_item SET next_search_at=?, updated_at=? WHERE id=?", nowStr, nowStr, w.ID)
				forced++
			}
		}
		return sub, len(units), nil
	}
	sub := existing
	if item.Kind == "tv" {
		mergedSet := map[int]bool{}
		for _, s := range sub.SelectedSeasons {
			mergedSet[s] = true
		}
		for _, u := range units {
			if u[0] > 0 {
				mergedSet[u[0]] = true
			}
		}
		var merged []int
		for s := range mergedSet {
			merged = append(merged, s)
		}
		sort.Ints(merged)
		origCopy := append([]int(nil), sub.SelectedSeasons...)
		sort.Ints(origCopy)
		if !intsEqual(merged, origCopy) {
			updated, err := a.updateSubscription(ctx, sub, subscriptionInput{HasSelected: true, SelectedSeasons: merged}, nil)
			if err != nil {
				return nil, 0, err
			}
			sub = updated
		}
	}
	rows, err := a.loadWanted(ctx, sub.ID, false)
	if err != nil {
		return nil, 0, err
	}
	byKey := map[[2]int]*wantedRow{}
	for _, w := range rows {
		byKey[[2]int{w.SeasonNumber, w.EpisodeNumber}] = w
	}
	requeued := 0
	for _, u := range units {
		row := byKey[u]
		if row == nil {
			if _, err := a.insertWanted(ctx, sub, expectedUnit{SeasonNumber: u[0], EpisodeNumber: u[1]}, &now, 1); err != nil {
				return nil, 0, err
			}
			requeued++
			continue
		}
		if row.Status == "wanted" {
			if !row.NextSearchAt.Valid || stringsTrim(row.NextSearchAt.String) == "" || m3DBTimeAfter(row.NextSearchAt.String, now) {
				_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE wanted_item SET next_search_at=?, updated_at=? WHERE id=?", nowStr, nowStr, row.ID)
				requeued++
			}
			continue
		}
		_, err := a.DB.SQL.ExecContext(ctx, `UPDATE wanted_item SET status='wanted', info_hash=NULL, grabbed_at=NULL,
			downloaded_at=NULL, imported_at=NULL, search_attempts=0, last_search_at=NULL, next_search_at=?, updated_at=?
			WHERE id=?`, nowStr, nowStr, row.ID)
		if err != nil {
			return nil, 0, err
		}
		requeued++
	}
	if requeued > 0 {
		requeuedList := make([][2]int, len(units))
		copy(requeuedList, units)
		_ = a.addActivity(ctx, sub.ID, nil, "adjusted", "activity.subscription.missingFilesRequeued",
			map[string]any{"count": requeued}, map[string]any{"requeued_units": requeuedList})
		_ = a.recomputeSubscriptionStatus(ctx, sub, item)
	}
	return sub, requeued, nil
}

func unitsMapHas(units [][2]int, u [2]int) bool {
	for _, x := range units {
		if x == u {
			return true
		}
	}
	return false
}

func intsEqual(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func m3DBTimeAfter(raw string, ref time.Time) bool {
	t, err := settings.ParseDBTime(raw)
	if err != nil {
		return false
	}
	return t.After(ref)
}

func stringsTrim(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}
