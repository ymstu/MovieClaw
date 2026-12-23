package httpapi

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

type watchLogRow struct {
	ID              int64
	MemberID        int64
	MediaItemID     int64
	Kind            string
	Title           string
	SeasonNumber    int64
	EpisodeNumber   int64
	Client          string
	DeviceName      string
	StartedAt       time.Time
	LastSeenAt      time.Time
	EndedAt         *time.Time
	StartPositionMs int64
	EndPositionMs   int64
	WatchedMs       int64
	Completed       bool
}

type watchViewing struct {
	Segments   []*watchLogRow
	ReachedEnd bool
}

func (v *watchViewing) first() *watchLogRow { return v.Segments[0] }

func (v *watchViewing) sourceID() string {
	return "playback:" + strconv.FormatInt(v.first().ID, 10)
}

func (v *watchViewing) sourceIDs() []string {
	out := make([]string, 0, len(v.Segments))
	for _, row := range v.Segments {
		out = append(out, "playback:"+strconv.FormatInt(row.ID, 10))
	}
	return out
}

func (v *watchViewing) watchedMs() int64 {
	var sum int64
	for _, s := range v.Segments {
		sum += s.WatchedMs
	}
	return sum
}

func (v *watchViewing) finished() bool {
	var span int64
	for _, s := range v.Segments {
		d := s.EndPositionMs - s.StartPositionMs
		if d > 0 {
			span += d
		}
	}
	return v.ReachedEnd && v.watchedMs() > 0 && v.watchedMs()*3 >= span
}

func (v *watchViewing) counts() bool {
	return v.watchedMs() >= 60000 || v.finished()
}

func watchReachedEnd(row *watchLogRow, durationMs *int64) bool {
	if row.Completed {
		return true
	}
	if durationMs == nil || *durationMs == 0 {
		return false
	}
	return row.EndPositionMs*100 >= *durationMs*90 || row.EndPositionMs >= *durationMs-1000
}

func watchContinues(last, row *watchLogRow, durationMs *int64) bool {
	if row.StartedAt.Sub(last.LastSeenAt) > 3*time.Hour {
		return false
	}
	diff := row.StartPositionMs - last.EndPositionMs
	if diff < 0 {
		diff = -diff
	}
	if diff <= 60000 {
		return true
	}
	return row.StartPositionMs == 0 && durationMs != nil && *durationMs > 0 && last.EndPositionMs*100 < *durationMs*5
}

func groupWatchViewings(rows []watchLogRow, durations map[playbackUnitKey]*int64) []*watchViewing {
	sorted := make([]*watchLogRow, len(rows))
	for i := range rows {
		sorted[i] = &rows[i]
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].StartedAt.Equal(sorted[j].StartedAt) {
			return sorted[i].StartedAt.Before(sorted[j].StartedAt)
		}
		return sorted[i].ID < sorted[j].ID
	})
	type memberUnit struct {
		MemberID int64
		Unit     playbackUnitKey
	}
	latest := map[memberUnit]*watchViewing{}
	var viewings []*watchViewing
	for _, row := range sorted {
		u := playbackUnitKey{row.MediaItemID, row.SeasonNumber, row.EpisodeNumber}
		key := memberUnit{row.MemberID, u}
		viewing := latest[key]
		continued := false
		if viewing != nil {
			last := viewing.Segments[len(viewing.Segments)-1]
			if watchContinues(last, row, durations[u]) {
				viewing.Segments = append(viewing.Segments, row)
				continued = true
			}
		}
		if !continued {
			viewing = &watchViewing{Segments: []*watchLogRow{row}}
			latest[key] = viewing
			viewings = append(viewings, viewing)
		}
		viewing.ReachedEnd = viewing.ReachedEnd || watchReachedEnd(row, durations[u])
	}
	return viewings
}

func effectivePlaybackEnd(row *watchLogRow, now time.Time) *time.Time {
	if row.EndedAt != nil {
		return row.EndedAt
	}
	if now.Sub(row.LastSeenAt) > 300*time.Second {
		v := row.LastSeenAt
		return &v
	}
	return nil
}

type watchSpreadPoint struct {
	Hour    time.Time
	Watched int64
}

func spreadWatchRow(row *watchLogRow, offset time.Duration) []watchSpreadPoint {
	if row.WatchedMs <= 0 {
		return nil
	}
	start := row.StartedAt.Add(offset)
	end := row.LastSeenAt.Add(offset)
	if end.Before(start) {
		end = start
	}
	total := end.Sub(start).Seconds()
	hour := time.Date(start.Year(), start.Month(), start.Day(), start.Hour(), 0, 0, 0, start.Location())
	var given int64
	var out []watchSpreadPoint
	for {
		following := hour.Add(time.Hour)
		if !following.Before(end) || total <= 0 {
			out = append(out, watchSpreadPoint{Hour: hour, Watched: row.WatchedMs - given})
			return out
		}
		from := hour
		if start.After(from) {
			from = start
		}
		share := int64(float64(row.WatchedMs) * following.Sub(from).Seconds() / total)
		given += share
		out = append(out, watchSpreadPoint{Hour: hour, Watched: share})
		hour = following
	}
}

type watchTargets struct {
	targets   map[playbackUnitKey]map[string]any
	durations map[playbackUnitKey]*int64
}

func (a *App) watchTargetsFor(ctx context.Context, rows []watchLogRow, visible map[int64]bool, foldHidden bool) (watchTargets, error) {
	out := watchTargets{targets: map[playbackUnitKey]map[string]any{}, durations: map[playbackUnitKey]*int64{}}
	if len(rows) == 0 {
		return out, nil
	}
	units := map[playbackUnitKey]bool{}
	itemIDs := map[int64]bool{}
	byUnit := map[playbackUnitKey]*watchLogRow{}
	for i := range rows {
		row := &rows[i]
		u := playbackUnitKey{row.MediaItemID, row.SeasonNumber, row.EpisodeNumber}
		units[u] = true
		itemIDs[u.ItemID] = true
		if _, ok := byUnit[u]; !ok {
			byUnit[u] = row
		}
	}
	contexts, err := a.loadActivityContexts(ctx, units, map[int64]bool{})
	if err != nil {
		return out, err
	}
	libraries, err := a.activityItemLibraries(ctx, itemIDs)
	if err != nil {
		return out, err
	}
	vis := activityVisibility{libraries: libraries, browsable: visible, fold: foldHidden}
	for u := range units {
		actx := contexts[u]
		if actx == nil {
			row := byUnit[u]
			kind := row.Kind
			if kind != "movie" && kind != "tv" && kind != "video" && kind != "photo" {
				kind = "video"
			}
			out.durations[u] = nil
			out.targets[u] = map[string]any{
				"media_item_id": u.ItemID, "library_id": nil, "browsable": false,
				"kind": kind, "title": row.Title, "year": nil, "poster_url": nil,
				"season_number": u.Season, "episode_number": u.Episode, "episode_title": nil,
			}
			continue
		}
		out.durations[u] = actx.DurationMs
		var preferred *int64
		if actx.File != nil {
			v := actx.File.LibraryID
			preferred = &v
		}
		placement := vis.place(u.ItemID, preferred)
		if placement.hidden {
			out.targets[u] = nil
			continue
		}
		out.targets[u] = activityTarget(u, actx, placement)
	}
	return out, nil
}

type watchTitleAgg struct {
	Unit      playbackUnitKey
	Plays     int
	WatchedMs int64
	Members   map[int64]bool
}

func aggregateWatchTitles(viewings []*watchViewing, rows []*watchLogRow) (map[int64]*watchTitleAgg, []int64) {
	order := []int64{}
	titles := map[int64]*watchTitleAgg{}
	sorted := append([]*watchLogRow(nil), rows...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].StartedAt.Equal(sorted[j].StartedAt) {
			return sorted[i].StartedAt.Before(sorted[j].StartedAt)
		}
		return sorted[i].ID < sorted[j].ID
	})
	for _, row := range sorted {
		agg, ok := titles[row.MediaItemID]
		if !ok {
			agg = &watchTitleAgg{Members: map[int64]bool{}}
			titles[row.MediaItemID] = agg
			order = append(order, row.MediaItemID)
		}
		agg.Unit = playbackUnitKey{row.MediaItemID, row.SeasonNumber, row.EpisodeNumber}
		agg.WatchedMs += row.WatchedMs
		agg.Members[row.MemberID] = true
	}
	for _, v := range viewings {
		if agg := titles[v.first().MediaItemID]; agg != nil {
			agg.Plays++
		}
	}
	return titles, order
}

func watchTargetOrNil(targets map[playbackUnitKey]map[string]any, unit playbackUnitKey) map[string]any {
	t, ok := targets[unit]
	if !ok {
		return nil
	}
	return t
}

func watchTitleRow(agg *watchTitleAgg, target map[string]any) map[string]any {
	return map[string]any{
		"media": target, "plays": agg.Plays, "watched_ms": agg.WatchedMs, "members": len(agg.Members),
	}
}

func watchFavorites(titles map[int64]*watchTitleAgg, order []int64, targets map[playbackUnitKey]map[string]any) []map[string]any {
	aggs := make([]*watchTitleAgg, 0, len(order))
	for _, id := range order {
		aggs = append(aggs, titles[id])
	}
	sort.SliceStable(aggs, func(i, j int) bool {
		if len(aggs[i].Members) != len(aggs[j].Members) {
			return len(aggs[i].Members) > len(aggs[j].Members)
		}
		if aggs[i].WatchedMs != aggs[j].WatchedMs {
			return aggs[i].WatchedMs > aggs[j].WatchedMs
		}
		return aggs[i].Plays > aggs[j].Plays
	})
	out := []map[string]any{}
	for _, agg := range aggs {
		target := watchTargetOrNil(targets, agg.Unit)
		if target == nil {
			continue
		}
		out = append(out, watchTitleRow(agg, target))
		if len(out) == 3 {
			break
		}
	}
	return out
}

func watchTotals(viewings []*watchViewing, rows []*watchLogRow) map[string]any {
	var watched int64
	members := map[int64]bool{}
	for _, row := range rows {
		watched += row.WatchedMs
		if row.MemberID >= 0 {
			members[row.MemberID] = true
		}
	}
	completed := 0
	for _, v := range viewings {
		if v.finished() {
			completed++
		}
	}
	return map[string]any{
		"plays": len(viewings), "watched_ms": watched,
		"completed": completed, "active_members": len(members),
	}
}

func watchDaySeries(viewings []*watchViewing, rows []*watchLogRow, since, until time.Time, offset time.Duration) []map[string]any {
	type dayBucket struct {
		Plays   int
		Watched int64
		Done    int
		Members map[int64]bool
	}
	buckets := map[string]*dayBucket{}
	get := func(key string) *dayBucket {
		b := buckets[key]
		if b == nil {
			b = &dayBucket{Members: map[int64]bool{}}
			buckets[key] = b
		}
		return b
	}
	for _, v := range viewings {
		first := v.first()
		key := first.StartedAt.Add(offset).Format("2006-01-02")
		b := get(key)
		b.Plays++
		if v.finished() {
			b.Done++
		}
		if first.MemberID >= 0 {
			b.Members[first.MemberID] = true
		}
	}
	for _, row := range rows {
		for _, point := range spreadWatchRow(row, offset) {
			key := point.Hour.Format("2006-01-02")
			b := get(key)
			b.Watched += point.Watched
			if row.MemberID >= 0 {
				b.Members[row.MemberID] = true
			}
		}
	}
	startLocal := since.Add(offset)
	lastLocal := until.Add(offset)
	cursor := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day(), 0, 0, 0, 0, time.UTC)
	last := time.Date(lastLocal.Year(), lastLocal.Month(), lastLocal.Day(), 0, 0, 0, 0, time.UTC)
	out := []map[string]any{}
	for !cursor.After(last) {
		key := cursor.Format("2006-01-02")
		b := buckets[key]
		plays, watched, completed, members := 0, int64(0), 0, 0
		if b != nil {
			plays, watched, completed, members = b.Plays, b.Watched, b.Done, len(b.Members)
		}
		out = append(out, map[string]any{
			"date": key, "plays": plays, "watched_ms": watched, "completed": completed, "members": members,
		})
		cursor = cursor.AddDate(0, 0, 1)
	}
	return out
}

func (a *App) handlePlaybackWatchStats(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	q := r.URL.Query()
	daysParam, d1 := parseHistoryQueryInt(q, "days", 1, 365)
	tzParam, d2 := parseHistoryQueryInt(q, "tz_offset", -840, 840)
	memberID, d3 := parseHistoryQueryInt(q, "member_id", 0, 0)
	details := append([]map[string]any{}, d1...)
	details = append(details, d2...)
	details = append(details, d3...)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	scope := strings.TrimSpace(q.Get("scope"))
	if scope == "" {
		scope = "visible"
	}
	if scope != "visible" && scope != "all" {
		validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"query", "scope"}, "Input should be 'visible' or 'all'", scope)})
		return
	}
	days := int64(30)
	if daysParam != nil {
		days = *daysParam
	}
	tzMinutes := int64(0)
	if tzParam != nil {
		tzMinutes = *tzParam
	}
	now := time.Now().UTC()
	since := now.Add(-time.Duration(days) * 24 * time.Hour)
	previousSince := since.Add(-time.Duration(days) * 24 * time.Hour)
	offset := time.Duration(tzMinutes) * time.Minute

	query := `SELECT id, member_id, media_item_id, kind, title, season_number, episode_number,
client, device_name, started_at, last_seen_at, ended_at, start_position_ms, end_position_ms, watched_ms, completed
FROM playback_log WHERE started_at >= ?`
	args := []any{settings.FormatDBTime(previousSince)}
	if memberID != nil {
		query += " AND member_id = ?"
		args = append(args, *memberID)
	}
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var logged []watchLogRow
	for rows.Next() {
		var row watchLogRow
		var startedRaw, lastSeenRaw string
		var endedRaw sql.NullString
		var completed int64
		if err := rows.Scan(&row.ID, &row.MemberID, &row.MediaItemID, &row.Kind, &row.Title,
			&row.SeasonNumber, &row.EpisodeNumber, &row.Client, &row.DeviceName, &startedRaw,
			&lastSeenRaw, &endedRaw, &row.StartPositionMs, &row.EndPositionMs, &row.WatchedMs, &completed); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		st, err := settings.ParseDBTime(startedRaw)
		if err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		lst, err := settings.ParseDBTime(lastSeenRaw)
		if err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		row.StartedAt, row.LastSeenAt = st, lst
		row.Completed = completed != 0
		if endedRaw.Valid && strings.TrimSpace(endedRaw.String) != "" {
			et, err := settings.ParseDBTime(endedRaw.String)
			if err != nil {
				_ = rows.Close()
				writeAppError(w, r, locale, err)
				return
			}
			row.EndedAt = &et
		}
		logged = append(logged, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = rows.Close()

	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	targetSet, err := a.watchTargetsFor(ctx, logged, visible, scope == "visible")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	allViewings := groupWatchViewings(logged, targetSet.durations)
	var counted []*watchViewing
	for _, v := range allViewings {
		if v.counts() {
			counted = append(counted, v)
		}
	}
	var viewings, previousViewings []*watchViewing
	for _, v := range counted {
		if !v.first().StartedAt.Before(since) {
			viewings = append(viewings, v)
		} else {
			previousViewings = append(previousViewings, v)
		}
	}
	var rowsCurrent, previousRows []*watchLogRow
	for _, v := range counted {
		for _, row := range v.Segments {
			if !row.StartedAt.Before(since) {
				rowsCurrent = append(rowsCurrent, row)
			} else {
				previousRows = append(previousRows, row)
			}
		}
	}
	var firstLogged sql.NullString
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT MIN(started_at) FROM playback_log`).Scan(&firstLogged)
	previousAvailable := false
	if firstLogged.Valid && strings.TrimSpace(firstLogged.String) != "" {
		if ft, err := settings.ParseDBTime(firstLogged.String); err == nil && !ft.After(previousSince) {
			previousAvailable = true
		}
	}
	memberIDs := map[int64]bool{}
	for _, row := range rowsCurrent {
		memberIDs[row.MemberID] = true
	}
	names, err := a.playbackMemberNames(ctx, memberIDs, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}

	type memberAgg struct {
		Plays, Watched, Completed int64
	}
	byMember := map[int64]*memberAgg{}
	var memberOrder []int64
	getMember := func(id int64) *memberAgg {
		m := byMember[id]
		if m == nil {
			m = &memberAgg{}
			byMember[id] = m
			memberOrder = append(memberOrder, id)
		}
		return m
	}
	type clientAgg struct {
		Plays, Watched int64
	}
	byClient := map[string]*clientAgg{}
	var clientOrder []string
	getClient := func(key string) *clientAgg {
		c := byClient[key]
		if c == nil {
			c = &clientAgg{}
			byClient[key] = c
			clientOrder = append(clientOrder, key)
		}
		return c
	}
	unknownClient := "未知客户端"
	namedClients := map[string]bool{}
	for _, row := range rowsCurrent {
		if row.Client != "" {
			namedClients[row.Client] = true
		}
	}
	byHour := make([][]int64, 7)
	for i := range byHour {
		byHour[i] = make([]int64, 24)
	}
	for _, v := range viewings {
		first := v.first()
		m := getMember(first.MemberID)
		m.Plays++
		if v.finished() {
			m.Completed++
		}
		key := first.Client
		if key == "" {
			key = unknownClient
		}
		getClient(key).Plays++
	}
	for _, row := range rowsCurrent {
		getMember(row.MemberID).Watched += row.WatchedMs
		key := row.Client
		if key == "" {
			key = unknownClient
		}
		getClient(key).Watched += row.WatchedMs
		for _, point := range spreadWatchRow(row, offset) {
			weekday := (int(point.Hour.Weekday()) + 6) % 7
			byHour[weekday][point.Hour.Hour()] += point.Watched
		}
	}

	titles, titleOrder := aggregateWatchTitles(viewings, rowsCurrent)
	topTitleAggs := make([]*watchTitleAgg, 0, len(titleOrder))
	for _, id := range titleOrder {
		topTitleAggs = append(topTitleAggs, titles[id])
	}
	sort.SliceStable(topTitleAggs, func(i, j int) bool {
		if topTitleAggs[i].WatchedMs != topTitleAggs[j].WatchedMs {
			return topTitleAggs[i].WatchedMs > topTitleAggs[j].WatchedMs
		}
		return topTitleAggs[i].Plays > topTitleAggs[j].Plays
	})
	topTitles := []map[string]any{}
	hiddenTitles := 0
	for _, agg := range topTitleAggs {
		target := watchTargetOrNil(targetSet.targets, agg.Unit)
		if target == nil {
			hiddenTitles++
			continue
		}
		if len(topTitles) < 10 {
			topTitles = append(topTitles, watchTitleRow(agg, target))
		}
	}

	tierCounts := map[int]int64{}
	tierQuery := `SELECT tier, COUNT(*) FROM playback_metric WHERE created_at >= ? AND lab_scenario = '' AND watched_ms >= 60000`
	tierArgs := []any{settings.FormatDBTime(since)}
	if memberID != nil {
		tierQuery += " AND member_id = ?"
		tierArgs = append(tierArgs, *memberID)
	}
	tierQuery += " GROUP BY tier"
	trows, err := a.DB.SQL.QueryContext(ctx, tierQuery, tierArgs...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for trows.Next() {
		var tier int
		var count int64
		if err := trows.Scan(&tier, &count); err != nil {
			_ = trows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		tierCounts[tier] = count
	}
	if err := trows.Err(); err != nil {
		_ = trows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = trows.Close()
	tierLabels := map[int]string{0: "player.delivery.direct", 1: "player.delivery.remux", 2: "player.delivery.audio", 3: "player.delivery.hardware", 4: "player.delivery.software"}
	byTier := []map[string]any{}
	for tier := 0; tier <= 4; tier++ {
		if tierCounts[tier] == 0 {
			continue
		}
		byTier = append(byTier, map[string]any{
			"tier": tier, "label": i18n.T(locale, tierLabels[tier], nil), "plays": tierCounts[tier],
		})
	}

	memberRows := make([]map[string]any, 0, len(byMember))
	for _, id := range memberOrder {
		m := byMember[id]
		memberRows = append(memberRows, map[string]any{
			"member_id": id, "member_name": names[id], "plays": m.Plays, "watched_ms": m.Watched, "completed": m.Completed,
		})
	}
	sort.SliceStable(memberRows, func(i, j int) bool {
		wi, wj := memberRows[i]["watched_ms"].(int64), memberRows[j]["watched_ms"].(int64)
		if wi != wj {
			return wi > wj
		}
		return memberRows[i]["plays"].(int64) > memberRows[j]["plays"].(int64)
	})
	clientRows := make([]map[string]any, 0, len(byClient))
	for _, key := range clientOrder {
		c := byClient[key]
		display := key
		if key == unknownClient && !namedClients[key] {
			display = i18n.T(locale, "activity.playbackLabels.unknownClient", nil)
		}
		clientRows = append(clientRows, map[string]any{
			"client": display, "plays": c.Plays, "watched_ms": c.Watched,
		})
	}
	sort.SliceStable(clientRows, func(i, j int) bool {
		wi, wj := clientRows[i]["watched_ms"].(int64), clientRows[j]["watched_ms"].(int64)
		if wi != wj {
			return wi > wj
		}
		return clientRows[i]["plays"].(int64) > clientRows[j]["plays"].(int64)
	})

	prevTitles, prevOrder := aggregateWatchTitles(previousViewings, previousRows)
	_ = math.Abs
	writeOK(w, map[string]any{
		"days":               days,
		"current":            watchTotals(viewings, rowsCurrent),
		"previous":           watchTotals(previousViewings, previousRows),
		"previous_available": previousAvailable,
		"by_day":             watchDaySeries(viewings, rowsCurrent, since, now, offset),
		"previous_by_day":    watchDaySeries(previousViewings, previousRows, previousSince, since, offset),
		"by_hour":            byHour,
		"by_member":          memberRows,
		"by_client":          clientRows,
		"by_tier":            byTier,
		"top_titles":         topTitles,
		"hidden_title_count": hiddenTitles,
		"favorites":          watchFavorites(titles, titleOrder, targetSet.targets),
		"previous_favorites": watchFavorites(prevTitles, prevOrder, targetSet.targets),
	}, "success")
}

var _ = fmt.Sprintf
