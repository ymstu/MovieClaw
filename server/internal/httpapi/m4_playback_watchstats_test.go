package httpapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestPlaybackWatchStatsAggregatesPeriodsAndFilters(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/stats/watch", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member watch stats status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, q := range []string{"days=0", "days=366", "tz_offset=-841", "tz_offset=841", "member_id=-1", "scope=bad"} {
		if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/stats/watch?"+q, "", nil, admin...); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("watch stats %s status=%d body=%s", q, rec.Code, rec.Body.String())
		}
	}

	now := time.Now().UTC().Truncate(time.Second)
	// Movie item 1, member 0: two consecutive segments form one completed viewing.
	aStart := now.Add(-10 * time.Hour)
	aLast := aStart.Add(40 * time.Minute)
	insertPlaybackLog(t, app, 0, 1, "movie", "某电影", 0, 0, aStart, aLast, &aLast, 600_000, 0, 600_000, false, "Infuse", "Apple TV")
	bStart := aLast.Add(5 * time.Minute)
	bLast := bStart.Add(90 * time.Minute)
	insertPlaybackLog(t, app, 0, 1, "movie", "某电影", 0, 0, bStart, bLast, &bLast, 5_100_000, 600_000, 5_700_000, true, "Infuse", "Apple TV")

	// Movie item 1, member 1: deterministic two-hour window crossing hour boundaries.
	dayC := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -2)
	cStart := dayC.Add(10*time.Hour + 30*time.Minute)
	cLast := cStart.Add(2 * time.Hour)
	insertPlaybackLog(t, app, 1, 1, "movie", "某电影", 0, 0, cStart, cLast, &cLast, 7_200_000, 0, 500_000, false, "MovieClaw iOS", "iPhone")

	// Guest watching TV item 2 in the current period (counts plays, excluded from active members).
	eStart := now.Add(-3 * time.Hour)
	eLast := eStart.Add(2 * time.Minute)
	insertPlaybackLog(t, app, -1, 2, "tv", "测试剧集", 1, 1, eStart, eLast, &eLast, 120_000, 0, 100_000, false, "", "")

	// Previous period (31-60 days ago) plus a log older than both windows so coverage is complete.
	dStart := now.Add(-45 * 24 * time.Hour)
	dLast := dStart.Add(30 * time.Minute)
	insertPlaybackLog(t, app, 1, 2, "tv", "测试剧集", 1, 1, dStart, dLast, &dLast, 2_700_000, 0, 2_700_000, true, "Infuse", "Apple TV")
	oStart := now.Add(-70 * 24 * time.Hour)
	oLast := oStart.Add(10 * time.Minute)
	insertPlaybackLog(t, app, 0, 1, "movie", "某电影", 0, 0, oStart, oLast, &oLast, 600_000, 0, 600_000, false, "Infuse", "Apple TV")

	for _, m := range []qoeSeed{
		{AttemptID: "tier-0", Created: now.Add(-time.Minute), MemberID: 0, Tier: 0, WatchedMs: 60_000},
		{AttemptID: "tier-3", Created: now.Add(-time.Minute), MemberID: 0, Tier: 3, WatchedMs: 120_000},
		{AttemptID: "tier-short", Created: now.Add(-time.Minute), MemberID: 0, Tier: 1, WatchedMs: 59_999},
		{AttemptID: "tier-lab", Created: now.Add(-time.Minute), MemberID: 0, Tier: 2, WatchedMs: 120_000, LabScenario: "lab"},
		{AttemptID: "tier-4", Created: now.Add(-time.Minute), MemberID: 1, Tier: 4, WatchedMs: 120_000},
	} {
		insertQoeRow(t, app, m)
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/stats/watch?days=30", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("watch stats status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["days"].(float64) != 30 || data["previous_available"] != true {
		t.Fatalf("watch header=%v", data)
	}
	current := data["current"].(map[string]any)
	if current["plays"].(float64) != 3 || current["watched_ms"].(float64) != 13_020_000 ||
		current["completed"].(float64) != 1 || current["active_members"].(float64) != 2 {
		t.Fatalf("current=%v", current)
	}
	previous := data["previous"].(map[string]any)
	if previous["plays"].(float64) != 1 || previous["watched_ms"].(float64) != 2_700_000 ||
		previous["completed"].(float64) != 1 || previous["active_members"].(float64) != 1 {
		t.Fatalf("previous=%v", previous)
	}

	byDay := data["by_day"].([]any)
	if len(byDay) != 31 {
		t.Fatalf("by_day len=%d", len(byDay))
	}
	var dayPlays, dayCompleted, dayMembers, dayWatched int64
	for _, raw := range byDay {
		row := raw.(map[string]any)
		dayPlays += int64(row["plays"].(float64))
		dayCompleted += int64(row["completed"].(float64))
		dayMembers += int64(row["members"].(float64))
		dayWatched += int64(row["watched_ms"].(float64))
		if row["date"] == dayC.Format("2006-01-02") {
			if row["plays"].(float64) != 1 || row["completed"].(float64) != 0 ||
				row["members"].(float64) != 1 || row["watched_ms"].(float64) != 7_200_000 {
				t.Fatalf("row C day=%v", row)
			}
		}
	}
	if dayPlays != 3 || dayCompleted != 1 || dayWatched != 13_020_000 || dayMembers == 0 {
		t.Fatalf("by_day sums plays=%d completed=%d watched=%d members=%d", dayPlays, dayCompleted, dayWatched, dayMembers)
	}
	prevDays := data["previous_by_day"].([]any)
	if len(prevDays) != 31 {
		t.Fatalf("previous_by_day len=%d", len(prevDays))
	}
	var prevPlays, prevWatched int64
	for _, raw := range prevDays {
		row := raw.(map[string]any)
		prevPlays += int64(row["plays"].(float64))
		prevWatched += int64(row["watched_ms"].(float64))
	}
	if prevPlays != 1 || prevWatched != 2_700_000 {
		t.Fatalf("previous_by_day sums plays=%d watched=%d", prevPlays, prevWatched)
	}

	byHour := data["by_hour"].([]any)
	if len(byHour) != 7 {
		t.Fatalf("by_hour rows=%d", len(byHour))
	}
	cWeekday := (int(cStart.Weekday()) + 6) % 7
	weekRow := byHour[cWeekday].([]any)
	if weekRow[10].(float64) != 1_800_000 || weekRow[11].(float64) != 3_600_000 || weekRow[12].(float64) != 1_800_000 {
		t.Fatalf("by_hour c weekday=%v", weekRow)
	}

	byMember := data["by_member"].([]any)
	if len(byMember) != 3 {
		t.Fatalf("by_member=%v", byMember)
	}
	m0 := byMember[0].(map[string]any)
	m1 := byMember[1].(map[string]any)
	m2 := byMember[2].(map[string]any)
	if m0["member_id"].(float64) != 1 || m0["member_name"] != "family" || m0["plays"].(float64) != 1 ||
		m0["watched_ms"].(float64) != 7_200_000 || m0["completed"].(float64) != 0 ||
		m1["member_id"].(float64) != 0 || m1["member_name"] != "admin" || m1["plays"].(float64) != 1 ||
		m1["watched_ms"].(float64) != 5_700_000 || m1["completed"].(float64) != 1 ||
		m2["member_id"].(float64) != -1 || m2["plays"].(float64) != 1 || m2["member_name"] == "" {
		t.Fatalf("by_member rows=%v", byMember)
	}

	byClient := data["by_client"].([]any)
	if len(byClient) != 3 {
		t.Fatalf("by_client=%v", byClient)
	}
	c0 := byClient[0].(map[string]any)
	c1 := byClient[1].(map[string]any)
	c2 := byClient[2].(map[string]any)
	if c0["client"] != "MovieClaw iOS" || c0["plays"].(float64) != 1 || c0["watched_ms"].(float64) != 7_200_000 ||
		c1["client"] != "Infuse" || c1["plays"].(float64) != 1 || c1["watched_ms"].(float64) != 5_700_000 ||
		c2["plays"].(float64) != 1 || c2["watched_ms"].(float64) != 120_000 || c2["client"] == "" {
		t.Fatalf("by_client rows=%v", byClient)
	}

	byTier := data["by_tier"].([]any)
	if len(byTier) != 3 {
		t.Fatalf("by_tier=%v", byTier)
	}
	for i, wantTier := range []float64{0, 3, 4} {
		row := byTier[i].(map[string]any)
		if row["tier"].(float64) != wantTier || row["plays"].(float64) != 1 || row["label"] == "" {
			t.Fatalf("by_tier[%d]=%v", i, row)
		}
	}

	topTitles := data["top_titles"].([]any)
	if len(topTitles) != 2 || data["hidden_title_count"].(float64) != 0 {
		t.Fatalf("top_titles=%v hidden=%v", topTitles, data["hidden_title_count"])
	}
	tt0 := topTitles[0].(map[string]any)
	tt1 := topTitles[1].(map[string]any)
	if tt0["media"].(map[string]any)["title"] != "某电影" || tt0["plays"].(float64) != 2 ||
		tt0["watched_ms"].(float64) != 12_900_000 || tt0["members"].(float64) != 2 ||
		tt1["media"].(map[string]any)["title"] != "测试剧集" || tt1["plays"].(float64) != 1 ||
		tt1["watched_ms"].(float64) != 120_000 || tt1["members"].(float64) != 1 {
		t.Fatalf("top_titles rows=%v", topTitles)
	}
	favorites := data["favorites"].([]any)
	if len(favorites) != 2 || favorites[0].(map[string]any)["media"].(map[string]any)["title"] != "某电影" ||
		favorites[1].(map[string]any)["media"].(map[string]any)["title"] != "测试剧集" {
		t.Fatalf("favorites=%v", favorites)
	}
	prevFav := data["previous_favorites"].([]any)
	if len(prevFav) != 1 || prevFav[0].(map[string]any)["media"].(map[string]any)["title"] != "测试剧集" ||
		prevFav[0].(map[string]any)["plays"].(float64) != 1 {
		t.Fatalf("previous_favorites=%v", prevFav)
	}

	// Timezone shifts buckets and the weekday/hour heatmap without changing totals.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/stats/watch?days=30&tz_offset=480", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("tz stats status=%d body=%s", rec.Code, rec.Body.String())
	}
	tzData := dataMap(t, rec)
	if tzData["current"].(map[string]any)["watched_ms"].(float64) != 13_020_000 {
		t.Fatalf("tz totals=%v", tzData["current"])
	}
	tzRow := tzData["by_hour"].([]any)[cWeekday].([]any)
	if tzRow[18].(float64) != 1_800_000 || tzRow[19].(float64) != 3_600_000 || tzRow[20].(float64) != 1_800_000 || tzRow[10].(float64) != 0 {
		t.Fatalf("tz by_hour=%v", tzRow)
	}
	foundC := false
	for _, raw := range tzData["by_day"].([]any) {
		row := raw.(map[string]any)
		if row["date"] == dayC.Format("2006-01-02") && row["watched_ms"].(float64) == 7_200_000 && row["plays"].(float64) == 1 {
			foundC = true
		}
	}
	if !foundC {
		t.Fatalf("tz by_day missing shifted row: %v", tzData["by_day"])
	}

	// Member drill-down keeps coverage flag from the whole table and filters tiers too.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/stats/watch?days=30&member_id=1", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("member filter status=%d body=%s", rec.Code, rec.Body.String())
	}
	mData := dataMap(t, rec)
	mCur := mData["current"].(map[string]any)
	if mCur["plays"].(float64) != 1 || mCur["watched_ms"].(float64) != 7_200_000 ||
		mCur["completed"].(float64) != 0 || mCur["active_members"].(float64) != 1 || mData["previous_available"] != true {
		t.Fatalf("member filtered current=%v prevAvail=%v", mCur, mData["previous_available"])
	}
	if len(mData["by_member"].([]any)) != 1 || len(mData["by_client"].([]any)) != 1 ||
		len(mData["top_titles"].([]any)) != 1 || mData["top_titles"].([]any)[0].(map[string]any)["members"].(float64) != 1 {
		t.Fatalf("member filtered breakdowns=%v", mData)
	}
	if len(mData["by_tier"].([]any)) != 1 || mData["by_tier"].([]any)[0].(map[string]any)["tier"].(float64) != 4 {
		t.Fatalf("member filtered tiers=%v", mData["by_tier"])
	}

	// Hidden library folds titles out of visible ranking only.
	if _, err := app.DB.SQL.Exec(`UPDATE library SET admin_visible = 0 WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/stats/watch?days=30", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("hidden visible status=%d body=%s", rec.Code, rec.Body.String())
	}
	hiddenData := dataMap(t, rec)
	if hiddenData["hidden_title_count"].(float64) != 1 || len(hiddenData["top_titles"].([]any)) != 1 ||
		len(hiddenData["favorites"].([]any)) != 1 || len(hiddenData["previous_favorites"].([]any)) != 0 ||
		hiddenData["current"].(map[string]any)["watched_ms"].(float64) != 13_020_000 {
		t.Fatalf("hidden visible data=%v", hiddenData)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/stats/watch?days=30&scope=all", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("scope all status=%d body=%s", rec.Code, rec.Body.String())
	}
	allData := dataMap(t, rec)
	if allData["hidden_title_count"].(float64) != 0 || len(allData["top_titles"].([]any)) != 2 ||
		len(allData["favorites"].([]any)) != 2 || len(allData["previous_favorites"].([]any)) != 1 {
		t.Fatalf("scope all data=%v", allData)
	}
	_ = fmt.Sprintf
}
