package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/downloaders"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const subscriptionCleanupJobType = "subscription.cleanup"

func (a *App) registerSubscriptionRoutes(r chi.Router) {
	r.Get("/api/v1/subscriptions/smart-defaults", a.handleSmartDefaultsGet)
	r.Put("/api/v1/subscriptions/smart-defaults", a.handleSmartDefaultsPut)
	r.Get("/api/v1/subscriptions/smart-profiles/{kind}", a.handleSmartProfileGet)
	r.Put("/api/v1/subscriptions/smart-profiles/{kind}", a.handleSmartProfilePut)
	r.Get("/api/v1/subscriptions/smart-memory", a.handleSmartMemoryGet)
	r.Patch("/api/v1/subscriptions/smart-memory", a.handleSmartMemoryPatch)
	r.Post("/api/v1/subscriptions/title-preview", a.handleTitlePreview)
	r.Get("/api/v1/subscriptions/download-routing-preview", a.handleDownloadRoutingPreview)
	r.Get("/api/v1/subscriptions/automation-readiness", a.handleAutomationReadiness)
	r.Get("/api/v1/subscriptions/today-arrivals", a.handleTodayArrivals)
	r.Get("/api/v1/subscriptions/recent-arrivals", a.handleRecentArrivals)
	r.Get("/api/v1/subscriptions", a.handleSubscriptionsList)
	r.Post("/api/v1/subscriptions", a.handleSubscriptionCreate)
	r.Get("/api/v1/subscriptions/{subscription_id}", a.handleSubscriptionGet)
	r.Patch("/api/v1/subscriptions/{subscription_id}", a.handleSubscriptionUpdate)
	r.Delete("/api/v1/subscriptions/{subscription_id}", a.handleSubscriptionDelete)
	r.Get("/api/v1/subscriptions/{subscription_id}/activities", a.handleSubscriptionActivities)
	r.Get("/api/v1/subscriptions/{subscription_id}/active-downloads", a.handleSubscriptionActiveDownloads)
	r.Patch("/api/v1/subscriptions/{subscription_id}/tracking-state", a.handleSubscriptionTrackingState)
	r.Patch("/api/v1/subscriptions/{subscription_id}/follow-future", a.handleSubscriptionFollowFuture)
	r.Post("/api/v1/subscriptions/{subscription_id}/episode-hints/dismiss", a.handleSubscriptionEpisodeHintDismiss)
	r.Post("/api/v1/subscriptions/{subscription_id}/missing-resource-searches", a.handleSubscriptionSearchNow)
	r.Delete("/api/v1/subscriptions/{subscription_id}/following", a.handleSubscriptionUnsubscribe)
	r.Get("/api/v1/subscriptions/{subscription_id}/removal-preview", a.handleSubscriptionRemovalPreview)
	r.Post("/api/v1/subscriptions/{subscription_id}/season-cleanup", a.handleSubscriptionSeasonCleanup)
	r.Post("/api/v1/subscriptions/{subscription_id}/selected-torrent-downloads", a.handleSubscriptionGrabSelected)
	r.Post("/api/v1/subscriptions/{subscription_id}/upgrade-runs", a.handleSubscriptionUpgradeRun)
	r.Post("/api/v1/subscriptions/{subscription_id}/wanted/{wanted_id}/smart-wait", a.handleSubscriptionSmartWait)
}

// ---------------------------------------------------------------------------
// JSON payload helpers
// ---------------------------------------------------------------------------

func readJSONObjectBody(r *http.Request) (map[string]any, []byte, error) {
	body, err := readBody(r)
	if err != nil {
		return nil, nil, err
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		return nil, body, fmt.Errorf("invalid json")
	}
	return obj, body, nil
}

func jsonInvalid(w http.ResponseWriter, r *http.Request, locale string) {
	validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
}

func valueInt(v any) (int64, bool) { return decodeJSONNumberInt(v) }

func parseSeasonsField(v any) ([]int, bool) {
	if v == nil {
		return nil, true
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]int, 0, len(arr))
	for _, item := range arr {
		n, ok := decodeJSONNumberInt(item)
		if !ok {
			return nil, false
		}
		out = append(out, int(n))
	}
	return out, true
}

func parseFloorsField(v any) (map[int]int, bool) {
	if v == nil {
		return map[int]int{}, true
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	out := map[int]int{}
	for k, raw := range obj {
		season, err := strconv.Atoi(strings.TrimSpace(k))
		n, ok := decodeJSONNumberInt(raw)
		if err != nil || !ok {
			return nil, false
		}
		out[season] = int(n)
	}
	return out, true
}

func parseCapsField(v any) (map[int]episodeCap, bool) {
	if v == nil {
		return map[int]episodeCap{}, true
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	out := map[int]episodeCap{}
	for k, raw := range obj {
		season, err := strconv.Atoi(strings.TrimSpace(k))
		if err != nil {
			return nil, false
		}
		spec, ok := raw.(map[string]any)
		if !ok {
			return nil, false
		}
		start := 1
		if sv, present := spec["start"]; present && sv != nil {
			n, ok := decodeJSONNumberInt(sv)
			if !ok || n < 1 {
				return nil, false
			}
			start = int(n)
		}
		var end *int
		if ev, present := spec["end"]; present && ev != nil {
			n, ok := decodeJSONNumberInt(ev)
			if !ok || n < 1 {
				return nil, false
			}
			e := int(n)
			end = &e
		}
		out[season] = episodeCap{Start: start, End: end}
	}
	return out, true
}

func parseTitleRef(ref string) (kind string, tmdbID int64, err error) {
	ref = strings.TrimSpace(ref)
	parts := strings.Split(ref, ":")
	if len(parts) != 3 || parts[0] != "tmdb" || (parts[1] != "movie" && parts[1] != "tv") {
		return "", 0, apperr.BadRequest("errors.discover.titleRefInvalid", nil)
	}
	id, perr := strconv.ParseInt(parts[2], 10, 64)
	if perr != nil || id <= 0 {
		return "", 0, apperr.BadRequest("errors.discover.titleRefInvalid", nil)
	}
	return parts[1], id, nil
}

// ---------------------------------------------------------------------------
// Wanted helpers
// ---------------------------------------------------------------------------

func (a *App) insertWanted(ctx context.Context, sub *subRow, unit expectedUnit, schedule *time.Time, priority int) (*wantedRow, error) {
	now := m3Now()
	if schedule == nil {
		schedule, priority = scheduleFor(sub.Kind, unit, time.Now().UTC())
	}
	var airDate any
	if unit.AirDate != nil {
		airDate = unit.AirDate.Format("2006-01-02")
	}
	var next any
	if schedule != nil {
		next = settings.FormatDBTime(schedule.UTC())
	}
	res, err := a.DB.SQL.ExecContext(ctx, `INSERT INTO wanted_item
		(created_at, updated_at, subscription_id, media_item_id, season_number, episode_number, status, air_date, priority, next_search_at, search_attempts, in_scope, upgrade_verify_failures, selection_version)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		now, now, sub.ID, sub.MediaItemID, unit.SeasonNumber, unit.EpisodeNumber, "wanted", airDate, priority, next, 0, 1, 0, 0)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return a.getWantedRow(ctx, id)
}

func (a *App) insertWantedList(ctx context.Context, sub *subRow, units []expectedUnit, moviePlan *movieScheduleResult) ([]*wantedRow, error) {
	var rows []*wantedRow
	for _, u := range units {
		var schedule *time.Time
		var priority int
		if moviePlan != nil {
			schedule, priority = moviePlan.Next, moviePlan.Priority
		} else {
			schedule, priority = scheduleFor(sub.Kind, u, time.Now().UTC())
		}
		row, err := a.insertWanted(ctx, sub, u, schedule, priority)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

type movieScheduleResult struct {
	Next     *time.Time
	Priority int
}

func (a *App) moviePlan(ctx context.Context, item *mediaItemRow) (*movieScheduleResult, error) {
	var release *time.Time
	if item != nil && item.ReleaseDate.Valid {
		if d, err := parseDateOnly(item.ReleaseDate.String); err == nil {
			release = &d
		}
	}
	status := ""
	if item != nil {
		status = item.Status.String
	}
	next, priority := movieSchedule(release, status, time.Now().UTC())
	return &movieScheduleResult{Next: next, Priority: priority}, nil
}

func (a *App) recordSimpleActivity(ctx context.Context, subID int64, activityType, key string, params, payload map[string]any) {
	_ = a.addActivity(ctx, subID, nil, activityType, key, params, payload)
}

func seasonReference(selected []int) map[string]any {
	if len(selected) == 0 {
		return map[string]any{"message_key": "subscription.scope.noSeasons", "params": map[string]any{}}
	}
	nums := make([]any, len(selected))
	for i, n := range selected {
		nums[i] = strconv.Itoa(n)
	}
	return map[string]any{"message_key": "subscription.scope.seasons", "params": map[string]any{
		"numbers": map[string]any{"message_list": nums, "separator_key": "common.list.separator"},
	}}
}

func cleanedReference(torrents, files int) map[string]any {
	parts := []any{}
	if torrents > 0 {
		parts = append(parts, map[string]any{"message_key": "activity.subscription.cleanupTorrents", "params": map[string]any{"count": torrents}})
	}
	if files > 0 {
		parts = append(parts, map[string]any{"message_key": "activity.subscription.cleanupFiles", "params": map[string]any{"count": files}})
	}
	return map[string]any{"message_list": parts, "separator_key": "activity.subscription.andSeparator"}
}

func (a *App) createdReference(item *mediaItemRow, kind string, selected []int, follow bool, rows []*wantedRow) map[string]any {
	now := time.Now().UTC()
	if kind == "movie" {
		var row *wantedRow
		if len(rows) > 0 {
			row = rows[0]
		}
		if row == nil {
			return map[string]any{"message_key": "activity.subscription.createdMovieEmpty", "params": map[string]any{"title": item.Title}}
		}
		if !row.NextSearchAt.Valid || strings.TrimSpace(row.NextSearchAt.String) == "" {
			return map[string]any{"message_key": "activity.subscription.createdMovieUndated", "params": map[string]any{"title": item.Title}}
		}
		ns, ok := parseDateTime(row.NextSearchAt.String)
		if !ok {
			return map[string]any{"message_key": "activity.subscription.createdMovieQueued", "params": map[string]any{"title": item.Title}}
		}
		if ns.After(now) {
			return map[string]any{"message_key": "activity.subscription.createdMovieScheduled", "params": map[string]any{"title": item.Title, "date": ns.Format("2006-01-02")}}
		}
		return map[string]any{"message_key": "activity.subscription.createdMovieQueued", "params": map[string]any{"title": item.Title}}
	}
	immediate, future, undated := 0, 0, 0
	for _, w := range rows {
		if !w.NextSearchAt.Valid || strings.TrimSpace(w.NextSearchAt.String) == "" {
			undated++
			continue
		}
		ns, ok := parseDateTime(w.NextSearchAt.String)
		if !ok || (ok && ns.After(now)) || !ns.After(now) {
			if ok && ns.After(now) {
				future++
			} else if ok {
				immediate++
			} else {
				undated++
			}
		}
	}
	parts := []any{}
	if immediate > 0 {
		parts = append(parts, map[string]any{"message_key": "activity.subscription.createdAired", "params": map[string]any{"count": immediate}})
	}
	if future > 0 {
		parts = append(parts, map[string]any{"message_key": "activity.subscription.createdFuture", "params": map[string]any{"count": future}})
	}
	if undated > 0 {
		parts = append(parts, map[string]any{"message_key": "activity.subscription.createdUndated", "params": map[string]any{"count": undated}})
	}
	var detail any = map[string]any{"message_key": "activity.subscription.createdNoEpisodes", "params": map[string]any{}}
	if len(parts) > 0 {
		detail = map[string]any{"message_list": parts, "separator_key": "common.list.issueSeparator"}
	}
	followStr := "no"
	if follow {
		followStr = "yes"
	}
	return map[string]any{"message_key": "activity.subscription.createdTv", "params": map[string]any{
		"title": item.Title, "seasons": seasonReference(selected), "follow": followStr, "count": len(rows), "detail": detail,
	}}
}

// ---------------------------------------------------------------------------
// Library / rule set selection
// ---------------------------------------------------------------------------

func (a *App) validateLibrary(ctx context.Context, kind string, libraryID int64) error {
	var libKind string
	err := a.DB.SQL.QueryRowContext(ctx, "SELECT kind FROM library WHERE id = ?", libraryID).Scan(&libKind)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.NotFound("errors.subscription.libraryMissing", map[string]any{"id": libraryID})
	}
	if err != nil {
		return err
	}
	if libKind != kind {
		return apperr.BadRequest("errors.subscription.libraryKindMismatch", nil)
	}
	return nil
}

func (a *App) pickLibraryForItem(ctx context.Context, kind string, item *mediaItemRow) (int64, map[string]any, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT id, name, match_rules FROM library WHERE kind = ? ORDER BY is_default DESC, sort_order, id", kind)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = rows.Close() }()
	var bestID int64
	var bestName string
	bestCount := 0
	var fallbackID int64
	for rows.Next() {
		var id int64
		var name, rulesRaw string
		if err := rows.Scan(&id, &name, &rulesRaw); err != nil {
			return 0, nil, err
		}
		if fallbackID == 0 {
			fallbackID = id
		}
		rules := parseJSONArray(rulesRaw)
		if len(rules) == 0 {
			continue
		}
		if rulesMatchKind(rules, kind) && len(rules) > bestCount {
			bestCount = len(rules)
			bestID = id
			bestName = name
		}
	}
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	if bestID != 0 {
		return bestID, map[string]any{"message_key": "library.routing.scopeCause", "params": map[string]any{"name": bestName}}, nil
	}
	return fallbackID, nil, nil
}

// rulesMatchKind conservatively evaluates the kind condition of scope rules.
func rulesMatchKind(rules []any, kind string) bool {
	for _, raw := range rules {
		rule, ok := raw.(map[string]any)
		if !ok {
			return false
		}
		if rule["field"] == "kind" {
			values := parseJSONArray(jsonTextOf(rule["values"]))
			found := false
			for _, v := range rule["values"].([]any) {
				if s, ok := v.(string); ok && s == kind {
					found = true
				}
			}
			_ = values
			for _, v := range rule["values"].([]any) {
				if s, ok := v.(string); ok && s == kind {
					found = true
				}
			}
			if !found {
				return false
			}
		}
	}
	return true
}

func (a *App) pickRuleSetForItem(ctx context.Context, kind string) (int64, bool, map[string]any, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT "+ruleSetCols+" FROM rule_set ORDER BY id")
	if err != nil {
		return 0, false, nil, err
	}
	defer func() { _ = rows.Close() }()
	var best *ruleSetRow
	bestCount := 0
	for rows.Next() {
		row, err := scanRuleSet(rows)
		if err != nil {
			return 0, false, nil, err
		}
		if row.IsDefault {
			continue
		}
		rules := parseJSONArray(row.MatchRules)
		if len(rules) == 0 {
			continue
		}
		if rulesMatchKind(rules, kind) && len(rules) > bestCount {
			bestCount = len(rules)
			best = row
		}
	}
	if err := rows.Err(); err != nil {
		return 0, false, nil, err
	}
	if best != nil {
		reason := map[string]any{"message_key": "subscription.ruleRoute.matched", "params": map[string]any{
			"name": ruleSetDisplayName("zh-Hans", best), "count": len(parseJSONArray(best.MatchRules)),
		}}
		return best.ID, true, reason, nil
	}
	def, err := a.ensureDefaultRuleSet(ctx)
	if err != nil {
		return 0, false, nil, err
	}
	return def.ID, false, nil, nil
}

// ---------------------------------------------------------------------------
// Create / update
// ---------------------------------------------------------------------------

type subscriptionInput struct {
	SelectedSeasons []int
	FollowFuture    bool
	RuleSetID       *int64
	LibraryID       *int64
	SelectionMode   string
	Floors          map[int]int
	Caps            map[int]episodeCap
	HasFloors       bool
	HasCaps         bool
	HasLibrary      bool
	HasRuleSet      bool
	HasFollow       bool
	HasSelected     bool
	SmartRevision   *int64
	SmartChoice     *smartChoice
}

func (a *App) createSubscription(ctx context.Context, kind string, tmdbID int64, doubanID string, in subscriptionInput, memberID *int64, libraryID *int64) (*subRow, error) {
	item, err := a.ensureSubscriptionItem(ctx, kind, tmdbID, doubanID)
	if err != nil {
		return nil, err
	}
	existing, err := a.getSubRowByMediaItem(ctx, item.ID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if memberID != nil && (!existing.CreatedByMemberID.Valid || existing.CreatedByMemberID.Int64 != *memberID) {
			now := m3Now()
			res, err := a.DB.SQL.ExecContext(ctx, `INSERT OR IGNORE INTO subscription_follower (created_at, updated_at, subscription_id, member_id) VALUES (?,?,?,?)`, now, now, existing.ID, *memberID)
			if err != nil {
				return nil, err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				_ = a.addActivity(ctx, existing.ID, nil, "created", "activity.subscription.newFollower", nil, nil)
			}
		}
		return existing, nil
	}
	if in.SelectionMode == "" {
		in.SelectionMode = "rules"
	}
	if in.SelectionMode != "rules" && in.SelectionMode != "smart" {
		return nil, apperr.BadRequest("errors.subscription.invalidMode", nil)
	}
	if in.SelectionMode == "smart" && in.HasRuleSet && in.RuleSetID != nil {
		return nil, apperr.BadRequest("errors.subscription.smartRuleConflict", nil)
	}
	var smartPolicy, smartOverrides sql.NullString
	if in.SelectionMode == "smart" {
		policy, overrides, err := a.freezeSmart(ctx, item, in.SmartRevision, in.SmartChoice, memberID == nil)
		if err != nil {
			return nil, err
		}
		smartPolicy = sql.NullString{String: policy, Valid: true}
		if overrides != "" {
			smartOverrides = sql.NullString{String: overrides, Valid: true}
		}
	}
	seasons, err := a.loadSeasons(ctx, item.ID)
	if err != nil {
		return nil, err
	}
	selected, err := validateSelection(kind, in.SelectedSeasons, seasons)
	if err != nil {
		return nil, err
	}
	episodes, err := a.loadEpisodes(ctx, item.ID)
	if err != nil {
		return nil, err
	}
	floors, err := validateFloors(kind, in.Floors, seasons, episodes)
	if err != nil {
		return nil, err
	}
	caps, err := validateCaps(kind, in.Caps, seasons, episodes, floors)
	if err != nil {
		return nil, err
	}
	if kind == "tv" && len(selected) == 0 && !in.FollowFuture {
		return nil, apperr.BadRequest("errors.subscription.seasonSelectionRequired", nil)
	}
	follow := in.FollowFuture
	if kind == "movie" {
		follow = false
	}
	ruleSetID := in.RuleSetID
	if ruleSetID != nil {
		row, err := a.getRuleSet(ctx, *ruleSetID)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, apperr.NotFound("errors.ruleSets.missing", map[string]any{"id": *ruleSetID})
		}
	}
	targetLibrary := in.LibraryID
	if targetLibrary == nil {
		picked, _, err := a.pickLibraryForItem(ctx, kind, item)
		if err != nil {
			return nil, err
		}
		if picked > 0 {
			targetLibrary = &picked
		}
	} else if err := a.validateLibrary(ctx, kind, *targetLibrary); err != nil {
		return nil, err
	}
	routeNote := map[string]any(nil)
	ruleNote := map[string]any(nil)
	if ruleSetID == nil && in.SelectionMode == "rules" {
		id, matched, reason, err := a.pickRuleSetForItem(ctx, kind)
		if err != nil {
			return nil, err
		}
		ruleSetID = &id
		if matched {
			ruleNote = reason
		}
	}
	now := m3Now()
	var ruleArg, libArg, memberArg any
	if in.SelectionMode == "smart" {
		ruleArg = nil
		ruleSetID = nil
	} else if ruleSetID != nil {
		ruleArg = *ruleSetID
	}
	if targetLibrary != nil {
		libArg = *targetLibrary
	}
	if memberID != nil {
		memberArg = *memberID
	}
	res, err := a.DB.SQL.ExecContext(ctx, `INSERT INTO subscription
		(created_at, updated_at, media_item_id, kind, selected_seasons, follow_future, rule_set_id, status, library_id, created_by_member_id, last_activity_at, selection_mode, smart_policy, episode_floors, episode_caps, smart_overrides)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		now, now, item.ID, kind, intSliceJSON(selected), boolInt(follow), ruleArg, "active", libArg, memberArg, now,
		in.SelectionMode, nullIfEmptyStr(smartPolicy), nullIfEmptyStr(sql.NullString{String: floorsJSON(floors), Valid: true}), nullIfEmptyStr(sql.NullString{String: capsJSON(caps), Valid: true}), nullIfEmptyStr(smartOverrides))
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	sub, err := a.getSubRow(ctx, id)
	if err != nil || sub == nil {
		return nil, err
	}
	units := expectedUnits(kind, episodes, selected, follow, floorsOf(sub), capsOf(sub), siteDate(time.Now().UTC()))
	owned, err := a.ownedUnits(ctx, item.ID)
	if err != nil {
		return nil, err
	}
	skippedOwned := 0
	var toCreate []expectedUnit
	for _, u := range units {
		if owned[[2]int{u.SeasonNumber, u.EpisodeNumber}] {
			skippedOwned++
			continue
		}
		toCreate = append(toCreate, u)
	}
	var plan *movieScheduleResult
	if kind == "movie" {
		plan, err = a.moviePlan(ctx, item)
		if err != nil {
			return nil, err
		}
	}
	rows, err := a.insertWantedList(ctx, sub, toCreate, plan)
	if err != nil {
		return nil, err
	}
	createdBase := a.createdReference(item, kind, selected, follow, rows)
	_ = a.addActivity(ctx, sub.ID, nil, "created", "activity.subscription.created", map[string]any{
		"base": createdBase, "hasOwned": yesNo(skippedOwned > 0), "owned": skippedOwned,
		"hasWindows": yesNo(len(capsOf(sub)) > 0), "windows": "", "hasRoute": yesNo(routeNote != nil), "route": nonNilRef(routeNote),
		"hasRule": yesNo(ruleNote != nil), "rule": nonNilRef(ruleNote),
	}, map[string]any{
		"selected_seasons": selected, "follow_future": follow, "wanted_total": len(rows),
		"owned_skipped": skippedOwned, "library_id": libArg,
	})
	if err := a.recomputeSubscriptionStatus(ctx, sub, item); err != nil {
		return nil, err
	}
	return sub, nil
}

func nonNilRef(v map[string]any) any {
	if v == nil {
		return ""
	}
	return v
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullIfEmptyStr(v sql.NullString) any {
	if !v.Valid || strings.TrimSpace(v.String) == "" || v.String == "null" {
		return nil
	}
	return v.String
}

func (a *App) ensureSubscriptionItem(ctx context.Context, kind string, tmdbID int64, doubanID string) (*mediaItemRow, error) {
	if a.Library != nil {
		id, err := a.Library.EnsureTMDBItem(ctx, kind, tmdbID, 0, doubanID)
		if err != nil {
			return nil, err
		}
		return a.getMediaItemRow(ctx, id)
	}
	item, err := a.getMediaItemRow(ctx, 0)
	_ = item
	return nil, err
}

func (a *App) recomputeSubscriptionStatus(ctx context.Context, sub *subRow, item *mediaItemRow) error {
	if sub.Status == "paused" {
		return nil
	}
	wanted, err := a.loadWanted(ctx, sub.ID, true)
	if err != nil {
		return err
	}
	hasOpen := false
	for _, w := range wanted {
		if w.Status == "wanted" {
			hasOpen = true
			break
		}
		if (w.Status == "grabbed" || w.Status == "downloaded") && w.InfoHash.Valid && w.InfoHash.String != "" {
			hasOpen = true
			break
		}
	}
	status := ""
	if item != nil && item.Status.Valid {
		status = item.Status.String
	}
	growing := sub.Kind == "tv" && sub.FollowFuture && status != "Ended" && status != "Canceled"
	episodes, err := a.loadEpisodes(ctx, sub.MediaItemID)
	if err != nil {
		return err
	}
	knownMax := episodeMaxBySeason(episodes)
	hinted := len(pickEpisodeHints(sub, knownMax)) > 0
	truncated := len(windowsOf(sub, knownMax)) > 0
	newStatus := "active"
	if !hasOpen && !growing && !hinted && !truncated {
		newStatus = "completed"
	}
	if sub.Status == newStatus {
		return nil
	}
	prev := sub.Status
	sub.Status = newStatus
	if _, err := a.DB.SQL.ExecContext(ctx, "UPDATE subscription SET status=?, updated_at=? WHERE id=?", newStatus, m3Now(), sub.ID); err != nil {
		return err
	}
	if newStatus == "completed" {
		_ = a.addActivity(ctx, sub.ID, nil, "completed", "activity.subscription.completed", nil, map[string]any{"previous_status": prev, "reason": "completed"})
	} else {
		key := "activity.subscription.reopened"
		if truncated && !hasOpen && !growing && !hinted {
			key = "activity.subscription.truncated"
		}
		_ = a.addActivity(ctx, sub.ID, nil, "reopened", key, nil, map[string]any{"previous_status": prev, "reason": "reopened"})
	}
	return nil
}

func (a *App) updateSubscription(ctx context.Context, sub *subRow, in subscriptionInput, memberID *int64) (*subRow, error) {
	item, err := a.getMediaItemRow(ctx, sub.MediaItemID)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, apperr.NotFound("errors.subscription.mediaMissing", nil)
	}
	newRuleSet := false
	if sub.SelectionMode == "smart" {
		if in.HasRuleSet && in.RuleSetID != nil && *in.RuleSetID != 0 {
			return nil, apperr.BadRequest("errors.subscription.smartRuleRebind", nil)
		}
	} else if in.HasRuleSet && in.RuleSetID != nil {
		if !sub.RuleSetID.Valid || sub.RuleSetID.Int64 != *in.RuleSetID {
			row, err := a.getRuleSet(ctx, *in.RuleSetID)
			if err != nil {
				return nil, err
			}
			if row == nil {
				return nil, apperr.NotFound("errors.ruleSets.missing", map[string]any{"id": *in.RuleSetID})
			}
			sub.RuleSetID = sql.NullInt64{Int64: *in.RuleSetID, Valid: true}
			newRuleSet = true
		}
	}
	if in.HasLibrary {
		if in.LibraryID != nil {
			if err := a.validateLibrary(ctx, sub.Kind, *in.LibraryID); err != nil {
				return nil, err
			}
			sub.LibraryID = sql.NullInt64{Int64: *in.LibraryID, Valid: true}
		} else {
			sub.LibraryID = sql.NullInt64{}
		}
	}
	seasons, err := a.loadSeasons(ctx, sub.MediaItemID)
	if err != nil {
		return nil, err
	}
	if in.HasSelected {
		selected, err := validateSelection(sub.Kind, in.SelectedSeasons, seasons)
		if err != nil {
			return nil, err
		}
		sub.SelectedSeasons = selected
	}
	if in.HasFollow {
		if sub.Kind == "tv" {
			sub.FollowFuture = in.FollowFuture
		} else {
			sub.FollowFuture = false
		}
	}
	episodes, err := a.loadEpisodes(ctx, sub.MediaItemID)
	if err != nil {
		return nil, err
	}
	floorsBefore := floorsOf(sub)
	capsBefore := capsOf(sub)
	if in.HasFloors {
		floors, err := validateFloors(sub.Kind, in.Floors, seasons, episodes)
		if err != nil {
			return nil, err
		}
		if len(floors) == 0 {
			sub.EpisodeFloors = sql.NullString{}
		} else {
			sub.EpisodeFloors = sql.NullString{String: floorsJSON(floors), Valid: true}
		}
	}
	if in.HasCaps {
		caps, err := validateCaps(sub.Kind, in.Caps, seasons, episodes, floorsOf(sub))
		if err != nil {
			return nil, err
		}
		if len(caps) == 0 {
			sub.EpisodeCaps = sql.NullString{}
		} else {
			sub.EpisodeCaps = sql.NullString{String: capsJSON(caps), Valid: true}
		}
	}
	caps := capsOf(sub)
	expected := expectedUnits(sub.Kind, episodes, sub.SelectedSeasons, sub.FollowFuture, floorsOf(sub), caps, siteDate(time.Now().UTC()))
	existing, err := a.loadWanted(ctx, sub.ID, false)
	if err != nil {
		return nil, err
	}
	existingKeys := map[[2]int]*wantedRow{}
	for _, w := range existing {
		existingKeys[[2]int{w.SeasonNumber, w.EpisodeNumber}] = w
	}
	knownKeys := map[[2]int]bool{}
	for _, e := range episodes {
		knownKeys[[2]int{e.SeasonNumber, e.EpisodeNumber}] = true
	}
	expectedKeys := map[[2]int]bool{}
	for _, u := range expected {
		expectedKeys[[2]int{u.SeasonNumber, u.EpisodeNumber}] = true
	}
	owned, err := a.ownedUnits(ctx, sub.MediaItemID)
	if err != nil {
		return nil, err
	}
	var toAdd []expectedUnit
	for _, u := range expected {
		k := [2]int{u.SeasonNumber, u.EpisodeNumber}
		if existingKeys[k] != nil || owned[k] {
			continue
		}
		toAdd = append(toAdd, u)
	}
	selectedSet := map[int]bool{}
	for _, s := range sub.SelectedSeasons {
		selectedSet[s] = true
	}
	createdAt, ok := parseDateTime(sub.CreatedAt)
	createdDate := siteDate(time.Now().UTC())
	if ok {
		createdDate = siteDate(createdAt)
	}
	airedAtCreation := lastAiredKey(episodes, createdDate)
	protectedByFollow := func(w *wantedRow) bool {
		if !sub.FollowFuture || w.SeasonNumber == 0 {
			return false
		}
		if !w.AirDate.Valid || strings.TrimSpace(w.AirDate.String) == "" {
			if airedAtCreation == nil {
				return true
			}
			return w.SeasonNumber > airedAtCreation[0] || (w.SeasonNumber == airedAtCreation[0] && w.EpisodeNumber > airedAtCreation[1])
		}
		d, err := parseDateOnly(w.AirDate.String)
		if err != nil {
			return false
		}
		return d.After(createdDate)
	}
	now := time.Now().UTC()
	nowStr := m3Now()
	reactivated, deactivated := 0, 0
	for _, w := range existing {
		target := true
		k := [2]int{w.SeasonNumber, w.EpisodeNumber}
		if cap, ok := caps[w.SeasonNumber]; ok && !cap.Covers(w.EpisodeNumber) {
			target = false
		} else if expectedKeys[k] {
			target = true
		} else if !knownKeys[k] && sub.Kind == "tv" {
			target = false
		} else {
			target = selectedSet[w.SeasonNumber] || protectedByFollow(w)
		}
		if w.InScope == target {
			continue
		}
		w.InScope = target
		var extra string
		if target {
			reactivated++
			if w.Status == "wanted" && w.AirDate.Valid && strings.TrimSpace(w.AirDate.String) != "" {
				if d, err := parseDateOnly(w.AirDate.String); err == nil && !d.After(siteDate(now)) {
					_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE wanted_item SET in_scope=1, search_attempts=0, next_search_at=?, updated_at=? WHERE id=?", nowStr, nowStr, w.ID)
					continue
				}
			}
			extra = ", search_attempts=0, next_search_at=?"
			_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE wanted_item SET in_scope=1"+extra+", updated_at=? WHERE id=?", nowStr, nowStr, w.ID)
		} else {
			deactivated++
			_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE wanted_item SET in_scope=0, updated_at=? WHERE id=?", nowStr, w.ID)
		}
	}
	var plan *movieScheduleResult
	if sub.Kind == "movie" {
		plan, err = a.moviePlan(ctx, item)
		if err != nil {
			return nil, err
		}
	}
	if _, err := a.insertWantedList(ctx, sub, toAdd, plan); err != nil {
		return nil, err
	}
	var ruleArg, libArg, smartPolicyArg, overridesArg any
	if sub.RuleSetID.Valid {
		ruleArg = sub.RuleSetID.Int64
	}
	if sub.LibraryID.Valid {
		libArg = sub.LibraryID.Int64
	}
	if sub.SmartPolicy.Valid {
		smartPolicyArg = sub.SmartPolicy.String
	}
	if sub.SmartOverrides.Valid && strings.TrimSpace(sub.SmartOverrides.String) != "" && sub.SmartOverrides.String != "null" {
		overridesArg = sub.SmartOverrides.String
	}
	_, err = a.DB.SQL.ExecContext(ctx, `UPDATE subscription SET updated_at=?, selected_seasons=?, follow_future=?, rule_set_id=?, library_id=?, episode_floors=?, episode_caps=?, smart_policy=?, smart_overrides=? WHERE id=?`,
		nowStr, intSliceJSON(sub.SelectedSeasons), boolInt(sub.FollowFuture), ruleArg, libArg,
		nullIfEmptyStr(sql.NullString{String: floorsJSON(floorsOf(sub)), Valid: true}),
		nullIfEmptyStr(sql.NullString{String: capsJSON(caps), Valid: true}), smartPolicyArg, overridesArg, sub.ID)
	if err != nil {
		return nil, err
	}
	sub.UpdatedAt = nowStr
	floorsAfter := floorsOf(sub)
	var floorsMsg any = map[string]any{"message_key": "activity.subscription.tmdbEpisodeCount", "params": map[string]any{}}
	if len(floorsAfter) > 0 {
		var seasonsList []int
		for s := range floorsAfter {
			seasonsList = append(seasonsList, s)
		}
		sort.Ints(seasonsList)
		items := []any{}
		for _, s := range seasonsList {
			items = append(items, map[string]any{"message_key": "activity.subscription.episodeFloor", "params": map[string]any{"season": s, "count": floorsAfter[s]}})
		}
		floorsMsg = map[string]any{"message_list": items, "separator_key": "common.list.separator"}
	}
	ruleRef := any("")
	if newRuleSet && sub.RuleSetID.Valid {
		if row, _ := a.getRuleSet(ctx, sub.RuleSetID.Int64); row != nil {
			ruleRef = map[string]any{"message_key": "subscription.rules.name", "params": map[string]any{"name": row.Name}}
		}
	}
	_ = a.addActivity(ctx, sub.ID, nil, "adjusted", "activity.subscription.adjusted", map[string]any{
		"seasons": seasonReference(sub.SelectedSeasons), "follow": yesNo(sub.FollowFuture),
		"ruleChanged": yesNo(newRuleSet), "rule": ruleRef,
		"floorsChanged": yesNo(hashFloorsInt(floorsAfter) != hashFloorsInt(floorsBefore)), "floors": floorsMsg,
		"capsChanged": yesNo(hashCapsInt(caps) != hashCapsInt(capsBefore)), "caps": map[string]any{"message_key": "subscription.cap.unlimited", "params": map[string]any{}},
		"added": len(toAdd), "reactivated": reactivated, "deactivated": deactivated,
	}, map[string]any{
		"selected_seasons": sub.SelectedSeasons, "follow_future": sub.FollowFuture, "rule_set_id": ruleArg,
		"episode_floors": sub.EpisodeFloors.String, "episode_caps": sub.EpisodeCaps.String,
		"added": len(toAdd), "reactivated": reactivated, "deactivated": deactivated,
	})
	if err := a.recomputeSubscriptionStatus(ctx, sub, item); err != nil {
		return nil, err
	}
	return sub, nil
}

func hashFloorsInt(m map[int]int) string {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%d=%d;", k, m[k])
	}
	return b.String()
}

func hashCapsInt(m map[int]episodeCap) string {
	return capsJSON(m)
}

// ---------------------------------------------------------------------------
// Views
// ---------------------------------------------------------------------------

func (a *App) subDetailView(ctx context.Context, locale string, sub *subRow, item *mediaItemRow, canManage bool) (map[string]any, error) {
	episodes, err := a.loadEpisodes(ctx, sub.MediaItemID)
	if err != nil {
		return nil, err
	}
	collection, _, err := a.seasonCollection(ctx, sub.MediaItemID, episodes, siteDate(time.Now().UTC()))
	if err != nil {
		return nil, err
	}
	counts, err := a.wantedCounts(ctx, sub.ID)
	if err != nil {
		return nil, err
	}
	view := a.subView(ctx, sub, item, counts, collection)
	view["can_manage"] = canManage
	view["forecast_pending"] = false
	view["smart_quality_note"] = nil
	view["smart_subtitle"] = nil
	wanted, err := a.loadWanted(ctx, sub.ID, true)
	if err != nil {
		return nil, err
	}
	timings, err := a.resourceTimings(ctx, sub.ID)
	if err != nil {
		return nil, err
	}
	knownMax := episodeMaxBySeason(episodes)
	views := make([]map[string]any, 0, len(wanted))
	for _, w := range wanted {
		wv := wantedView(w, timings[[2]int{w.SeasonNumber, w.EpisodeNumber}])
		wv["provisional"] = w.EpisodeNumber > knownMax[w.SeasonNumber]
		views = append(views, wv)
	}
	view["wanted"] = views
	if sub.Kind == "tv" {
		floors := floorsOf(sub)
		caps := capsOf(sub)
		seasonNums := map[int]bool{}
		for s := range knownMax {
			if s != 0 {
				seasonNums[s] = true
			}
		}
		for s := range floors {
			if s != 0 {
				seasonNums[s] = true
			}
		}
		var nums []int
		for s := range seasonNums {
			if tracksSeason(sub, s) {
				nums = append(nums, s)
			}
		}
		sort.Ints(nums)
		seasonViews := make([]map[string]any, 0, len(nums))
		for _, s := range nums {
			var floor any
			if v, ok := floors[s]; ok {
				floor = v
			}
			var window any
			if c, ok := caps[s]; ok {
				var end any
				if c.End != nil {
					end = *c.End
				}
				window = map[string]any{"start": c.Start, "end": end}
			}
			seasonViews = append(seasonViews, map[string]any{
				"season_number": s, "tmdb_count": knownMax[s], "floor": floor, "window": window,
			})
		}
		view["episode_seasons"] = seasonViews
		aired := airedCountBySeason(episodes, siteDate(time.Now().UTC()))
		airing := 0
		if item != nil && item.Status.Valid && (item.Status.String == "Returning Series" || item.Status.String == "In Production") {
			if len(aired) > 0 {
				best := 0
				for s := range aired {
					if s > best {
						best = s
					}
				}
				airing = best
			}
		}
		wins := windowsOf(sub, knownMax)
		if len(wins) > 0 {
			out := make([]map[string]any, 0, len(wins))
			for _, w := range wins {
				out = append(out, map[string]any{
					"season_number": w.SeasonNumber, "start": w.Start, "end": w.End, "total": w.Total, "airing": w.SeasonNumber == airing,
				})
			}
			view["episode_windows"] = out
		} else {
			view["episode_windows"] = nil
		}
		hints := pickEpisodeHints(sub, knownMax)
		if len(hints) > 0 {
			view["episode_hints"] = hints
		} else {
			view["episode_hints"] = []any{}
		}
	} else {
		view["episode_seasons"] = nil
		view["episode_hints"] = nil
		view["episode_windows"] = nil
	}
	if sub.SelectionMode == "smart" {
		a.decorateSmartDetail(ctx, locale, sub, item, view)
	}
	return view, nil
}

func (a *App) resourceTimings(ctx context.Context, subID int64) (map[[2]int]map[string]any, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT type, payload, created_at FROM subscription_activity WHERE subscription_id = ? AND type = 'grabbed' ORDER BY id DESC`, subID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[[2]int]map[string]any{}
	for rows.Next() {
		var typ, payloadRaw, createdAt string
		if err := rows.Scan(&typ, &payloadRaw, &createdAt); err != nil {
			return nil, err
		}
		payload := parseJSONObjectRaw(payloadRaw)
		if payload == nil {
			continue
		}
		siteID, _ := payload["site_id"].(string)
		torrentID, _ := payload["torrent_id"].(string)
		if siteID == "" || torrentID == "" {
			continue
		}
		unitsRaw, _ := payload["units"].([]any)
		if len(unitsRaw) == 0 {
			continue
		}
		publish := payloadTime(payload["resource_publish_time"])
		firstSeen := payloadTime(payload["resource_first_seen_at"])
		submitted := payloadTime(payload["submitted_at"])
		if submitted == nil {
			if t, ok := parseDateTime(createdAt); ok {
				submitted = &t
			}
		}
		if publish == nil && firstSeen == nil {
			continue
		}
		if submitted == nil {
			continue
		}
		timing := map[string]any{
			"site_id": siteID, "torrent_id": torrentID,
			"publish_time": timeOrNil(publish), "first_seen_at": timeOrNil(firstSeen), "submitted_at": timeOrNil(submitted),
			"publish_to_seen_seconds":   pentElapsed(publish, firstSeen),
			"seen_to_submit_seconds":    pentElapsed(firstSeen, submitted),
			"publish_to_submit_seconds": pentElapsed(publish, submitted),
			"dry_run":                   payload["dry_run"] == true,
		}
		for _, u := range unitsRaw {
			arr, ok := u.([]any)
			if !ok || len(arr) != 2 {
				continue
			}
			s, ok1 := decodeJSONNumberInt(arr[0])
			e, ok2 := decodeJSONNumberInt(arr[1])
			if !ok1 || !ok2 {
				continue
			}
			key := [2]int{int(s), int(e)}
			if _, exists := out[key]; !exists {
				out[key] = timing
			}
		}
	}
	return out, rows.Err()
}

func payloadTime(v any) *time.Time {
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return nil
	}
	t, ok := parseDateTime(s)
	if !ok {
		return nil
	}
	return &t
}

func timeOrNil(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func pentElapsed(a, b *time.Time) any {
	if a == nil || b == nil {
		return nil
	}
	return int64(b.Sub(*a).Seconds())
}

// pickEpisodeHints reads evidence capped to the season-level structure stored in
// episode_evidence. Evidence is optional metadata; unknown shapes yield no hints.
func pickEpisodeHints(sub *subRow, knownMax map[int]int) []map[string]any {
	if !sub.EpisodeEvidence.Valid || strings.TrimSpace(sub.EpisodeEvidence.String) == "" {
		return nil
	}
	ev := parseJSONObjectRaw(sub.EpisodeEvidence.String)
	if ev == nil {
		return nil
	}
	floors := floorsOf(sub)
	var out []map[string]any
	for k, v := range ev {
		if k == "douban_ref" {
			continue
		}
		season, err := strconv.Atoi(k)
		if err != nil {
			continue
		}
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		known := knownMax[season]
		floor := floors[season]
		if floor <= known {
			floor = known
		}
		if dismissed, ok := decodeJSONNumberInt(m["dismissed_at_count"]); ok && int(dismissed) >= floor {
			continue
		}
		var siteEpected, doubanCount int
		if n, ok := decodeJSONNumberInt(m["site_episode"]); ok {
			siteEpected = int(n)
		}
		if n, ok := decodeJSONNumberInt(m["douban_count"]); ok {
			doubanCount = int(n)
		}
		suggested := siteEpected
		if doubanCount > suggested {
			suggested = doubanCount
		}
		if suggested <= floor || suggested <= known {
			continue
		}
		siteTitle, _ := m["site_title"].(string)
		hint := map[string]any{
			"season_number": season, "tmdb_count": known, "suggested": suggested,
		}
		if floor > 0 {
			hint["floor"] = floor
		}
		if siteEpected > 0 {
			hint["site_episode"] = siteEpected
		}
		if siteTitle != "" {
			hint["site_title"] = siteTitle
		}
		if doubanCount > 0 {
			hint["douban_count"] = doubanCount
		}
		out = append(out, hint)
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["season_number"].(int) < out[j]["season_number"].(int) })
	return out
}

type episodeWindow struct {
	SeasonNumber int
	Start        int
	End          *int
	Total        int
}

func windowsOf(sub *subRow, knownMax map[int]int) []episodeWindow {
	caps := capsOf(sub)
	if len(caps) == 0 {
		return nil
	}
	floors := floorsOf(sub)
	var seasons []int
	for s := range caps {
		seasons = append(seasons, s)
	}
	sort.Ints(seasons)
	var out []episodeWindow
	for _, s := range seasons {
		c := caps[s]
		total := knownMax[s]
		if floors[s] > total {
			total = floors[s]
		}
		if c.Start <= 1 && (c.End == nil || *c.End >= total) {
			continue
		}
		out = append(out, episodeWindow{SeasonNumber: s, Start: c.Start, End: c.End, Total: total})
	}
	return out
}

// ---------------------------------------------------------------------------
// HTTP handlers: list/detail/create/update
// ---------------------------------------------------------------------------

func (a *App) subFromURL(w http.ResponseWriter, r *http.Request) (*subRow, bool) {
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "subscription_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.subscription.missing", map[string]any{"id": chi.URLParam(r, "subscription_id")}))
		return nil, false
	}
	sub, err := a.getSubRow(r.Context(), id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	if sub == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.subscription.missing", map[string]any{"id": id}))
		return nil, false
	}
	return sub, true
}

func (a *App) handleSubscriptionsList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	rows, err := a.listSubRows(ctx, kind)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	memberID := memberIDOf(p)
	var followed map[int64]bool
	if memberID != nil {
		followed = map[int64]bool{}
		frows, err := a.DB.SQL.QueryContext(ctx, "SELECT subscription_id FROM subscription_follower WHERE member_id = ?", *memberID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		for frows.Next() {
			var id int64
			_ = frows.Scan(&id)
			followed[id] = true
		}
		_ = frows.Close()
	}
	var mediaFilter int64
	if s := strings.TrimSpace(r.URL.Query().Get("media_item_id")); s != "" {
		n, ok := int64Param(s)
		if !ok {
			validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", "media_item_id"}, "Input should be a valid integer", s)})
			return
		}
		mediaFilter = n
	}
	type entry struct {
		view  map[string]any
		prio  int
		order int
	}
	today := siteDate(time.Now().UTC())
	var entries []entry
	for idx, sub := range rows {
		if memberID != nil {
			if !(sub.CreatedByMemberID.Valid && sub.CreatedByMemberID.Int64 == *memberID) && !followed[sub.ID] {
				continue
			}
		}
		if mediaFilter != 0 && sub.MediaItemID != mediaFilter {
			continue
		}
		item, err := a.getMediaItemRow(ctx, sub.MediaItemID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if item == nil {
			continue
		}
		episodes, err := a.loadEpisodes(ctx, item.ID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		collection, aired, err := a.seasonCollection(ctx, item.ID, episodes, today)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		counts, err := a.wantedCounts(ctx, sub.ID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		view := a.subView(ctx, sub, item, counts, collection)
		if sub.Kind == "tv" && sub.EpisodeCaps.Valid && strings.TrimSpace(sub.EpisodeCaps.String) != "" && sub.EpisodeCaps.String != "null" {
			_ = aired
			knownMax := episodeMaxBySeason(episodes)
			airing := 0
			if item.Status.Valid && (item.Status.String == "Returning Series" || item.Status.String == "In Production") {
				for s := range aired {
					if s > airing {
						airing = s
					}
				}
			}
			wins := windowsOf(sub, knownMax)
			if len(wins) > 0 {
				out := make([]map[string]any, 0, len(wins))
				for _, w := range wins {
					out = append(out, map[string]any{"season_number": w.SeasonNumber, "start": w.Start, "end": w.End, "total": w.Total, "airing": w.SeasonNumber == airing})
				}
				view["episode_windows"] = out
			}
		}
		prio := subListPriority(sub, view, collection)
		entries = append(entries, entry{view: view, prio: prio, order: idx})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].prio < entries[j].prio })
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.view)
	}
	writeOK(w, out, "")
}

func subListPriority(sub *subRow, view map[string]any, collection []map[string]any) int {
	if sub.Status == "paused" {
		return 2
	}
	seasons := []map[string]any{}
	selected := map[int]bool{}
	for _, s := range sub.SelectedSeasons {
		if s > 0 {
			selected[s] = true
		}
	}
	maxSeason := 0
	for _, s := range collection {
		sn, _ := s["season_number"].(int)
		if sn > 0 {
			seasons = append(seasons, s)
			if sn > maxSeason {
				maxSeason = sn
			}
		}
	}
	if len(selected) == 0 && len(seasons) > 0 {
		selected[maxSeason] = true
	}
	windows := map[int]map[string]any{}
	if raw, ok := view["episode_windows"].([]map[string]any); ok {
		for _, w := range raw {
			sn, _ := w["season_number"].(int)
			windows[sn] = w
		}
	}
	missing := false
	for _, s := range seasons {
		sn, _ := s["season_number"].(int)
		if !selected[sn] {
			continue
		}
		aired := intValue(s["aired_count"])
		owned := intValue(s["owned_count"])
		exp := aired
		if win, ok := windows[sn]; ok {
			end := aired
			if ev, has := win["end"]; has && ev != nil {
				if en := intValue(ev); en < end {
					end = en
				}
			}
			exp = end - intValue(win["start"]) + 1
			if exp < 0 {
				exp = 0
			}
		}
		if exp > owned {
			missing = true
			break
		}
	}
	if missing {
		return 0
	}
	if p, ok := view["progress"].(map[string]any); ok {
		if intValue(p["wanted"])+intValue(p["grabbed"])+intValue(p["downloaded"])+intValue(p["upgrading"]) > 0 {
			return 0
		}
	}
	if sub.Status == "completed" {
		return 3
	}
	if raw, ok := view["media"].(map[string]any); ok && raw["kind"] == "movie" {
		if p, ok := view["progress"].(map[string]any); ok && intValue(p["imported"]) > 0 {
			return 3
		}
	}
	return 0
}

func intValue(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	}
	return 0
}

func (a *App) handleSubscriptionCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireSubscribeCapability(w, r, p) {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	titleRef, _ := obj["title_ref"].(string)
	if strings.TrimSpace(titleRef) == "" {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "title_ref"}, "Field required", nil)})
		return
	}
	kind, tmdbID, err := parseTitleRef(titleRef)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	doubanID := ""
	if sourceRef, _ := obj["source_title_ref"].(string); strings.TrimSpace(sourceRef) != "" {
		parts := strings.Split(strings.TrimSpace(sourceRef), ":")
		if len(parts) != 3 || parts[0] != "douban" {
			writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.sourceRefRequired", nil))
			return
		}
		doubanID = parts[2]
	}
	item, err := a.ensureSubscriptionItem(ctx, kind, tmdbID, doubanID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if item == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.subscription.tmdbMissing", nil))
		return
	}
	in, err := parseSubscriptionCreatePayload(obj)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	memberID := memberIDOf(p)
	if memberID != nil {
		in.RuleSetID = nil
		in.HasRuleSet = false
		in.LibraryID = nil
		in.HasLibrary = false
	}
	var downloadRouting any
	if p.IsAdmin {
		preview, err := a.previewDispatchRoute(ctx, kind, in.LibraryID, &item.TMDBID.Int64, nil, nil, nil)
		if err == nil {
			downloadRouting = preview
		}
	}
	sub, err := a.createSubscription(ctx, kind, tmdbID, doubanID, in, memberID, in.LibraryID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	sub, _ = a.getSubRow(ctx, sub.ID)
	item, _ = a.getMediaItemRow(ctx, sub.MediaItemID)
	detail, err := a.subDetailView(ctx, locale, sub, item, canManageSub(p, sub))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"subscription": detail, "download_routing": downloadRouting}, i18n.T(locale, "subscription.operations.created", nil))
}

func parseSubscriptionCreatePayload(obj map[string]any) (subscriptionInput, error) {
	in := subscriptionInput{SelectionMode: "rules"}
	if raw, ok := obj["selection_mode"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok || (s != "rules" && s != "smart") {
			return in, apperr.BadRequest("errors.subscription.invalidMode", nil)
		}
		in.SelectionMode = s
	}
	if raw, present := obj["selected_seasons"]; present {
		seasons, ok := parseSeasonsField(raw)
		if !ok {
			return in, apperr.BadRequest("errors.subscription.invalidSelection", nil)
		}
		in.SelectedSeasons = seasons
		in.HasSelected = true
	}
	if raw, present := obj["follow_future"]; present && raw != nil {
		b, ok := raw.(bool)
		if !ok {
			return in, apperr.BadRequest("errors.subscription.invalidMode", nil)
		}
		in.FollowFuture = b
		in.HasFollow = true
	}
	if raw, present := obj["rule_set_id"]; present {
		in.HasRuleSet = true
		if raw != nil {
			n, ok := decodeJSONNumberInt(raw)
			if !ok {
				return in, apperr.BadRequest("errors.subscription.ruleInvalid", nil)
			}
			in.RuleSetID = &n
		}
	}
	if raw, present := obj["library_id"]; present {
		in.HasLibrary = true
		if raw != nil {
			n, ok := decodeJSONNumberInt(raw)
			if !ok {
				return in, apperr.BadRequest("errors.subscription.libraryMissing", nil)
			}
			in.LibraryID = &n
		}
	}
	in.HasFloors = true
	in.Floors = map[int]int{}
	if raw, present := obj["episode_floors"]; present && raw != nil {
		floors, ok := parseFloorsField(raw)
		if !ok {
			return in, apperr.BadRequest("errors.subscription.episodeFloorRange", nil)
		}
		in.Floors = floors
	}
	in.HasCaps = true
	in.Caps = map[int]episodeCap{}
	if raw, present := obj["episode_caps"]; present && raw != nil {
		caps, ok := parseCapsField(raw)
		if !ok {
			return in, apperr.BadRequest("errors.subscriptionCaps.range", nil)
		}
		in.Caps = caps
	}
	if in.SelectionMode == "smart" {
		if raw, present := obj["smart_profile_revision"]; present && raw != nil {
			n, ok := decodeJSONNumberInt(raw)
			if !ok || n < 1 {
				return in, apperr.BadRequest("errors.subscription.smartSettingsRequiredGeneral", nil)
			}
			in.SmartRevision = &n
		}
		choice := &smartChoice{}
		if s, ok := obj["smart_language_answer"].(string); ok && s != "" {
			choice.LanguageAnswer = s
		}
		if s, ok := obj["smart_resolution"].(string); ok && s != "" {
			choice.Resolution = s
		}
		if s, ok := obj["smart_source"].(string); ok && s != "" {
			choice.Source = s
		}
		if s, ok := obj["smart_scope"].(string); ok && s != "" {
			choice.Scope = s
		}
		if raw, present := obj["smart_memory_revision"]; present && raw != nil {
			if n, ok := decodeJSONNumberInt(raw); ok {
				choice.MemoryRevision = &n
			}
		}
		in.SmartChoice = choice
	}
	return in, nil
}

func parseSubscriptionUpdatePayload(obj map[string]any) (subscriptionInput, error) {
	in := subscriptionInput{}
	if raw, present := obj["selected_seasons"]; present {
		in.HasSelected = true
		seasons, ok := parseSeasonsField(raw)
		if !ok {
			return in, apperr.BadRequest("errors.subscription.invalidSelection", nil)
		}
		in.SelectedSeasons = seasons
	}
	if raw, present := obj["follow_future"]; present {
		in.HasFollow = true
		if raw != nil {
			b, ok := raw.(bool)
			if !ok {
				return in, apperr.BadRequest("errors.subscription.invalidMode", nil)
			}
			in.FollowFuture = b
		}
	}
	if raw, present := obj["rule_set_id"]; present {
		in.HasRuleSet = true
		if raw != nil {
			n, ok := decodeJSONNumberInt(raw)
			if !ok {
				return in, apperr.BadRequest("errors.subscription.ruleInvalid", nil)
			}
			in.RuleSetID = &n
		}
	}
	if raw, present := obj["library_id"]; present {
		in.HasLibrary = true
		if raw != nil {
			n, ok := decodeJSONNumberInt(raw)
			if !ok {
				return in, apperr.BadRequest("errors.subscription.libraryMissing", nil)
			}
			in.LibraryID = &n
		}
	}
	if raw, present := obj["episode_floors"]; present {
		in.HasFloors = true
		floors, ok := parseFloorsField(raw)
		if !ok {
			return in, apperr.BadRequest("errors.subscription.episodeFloorRange", nil)
		}
		in.Floors = floors
	}
	if raw, present := obj["episode_caps"]; present {
		in.HasCaps = true
		caps, ok := parseCapsField(raw)
		if !ok {
			return in, apperr.BadRequest("errors.subscriptionCaps.range", nil)
		}
		in.Caps = caps
	}
	return in, nil
}

// canManageSub mirrors _can_manage: admin or the member who initiated it.
func canManageSub(p *auth.Principal, sub *subRow) bool {
	if p == nil {
		return false
	}
	if p.IsAdmin {
		return true
	}
	return p.MemberID != 0 && sub.CreatedByMemberID.Valid && sub.CreatedByMemberID.Int64 == p.MemberID
}

func (a *App) handleSubscriptionGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	if err := a.assertCanView(ctx, sub, memberIDOf(p)); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	item, err := a.getMediaItemRow(ctx, sub.MediaItemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.subDetailView(ctx, locale, sub, item, p.IsAdmin || (p.MemberID != 0 && sub.CreatedByMemberID.Valid && sub.CreatedByMemberID.Int64 == p.MemberID))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "")
}

func (a *App) handleSubscriptionUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireSubscribeCapability(w, r, p) {
		return
	}
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	memberID := memberIDOf(p)
	if err := a.assertCanManage(sub, memberID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	in, err := parseSubscriptionUpdatePayload(obj)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if memberID != nil {
		in.HasRuleSet = false
		in.RuleSetID = nil
		in.HasLibrary = false
		in.LibraryID = nil
	}
	updated, err := a.updateSubscription(ctx, sub, in, memberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	item, _ := a.getMediaItemRow(ctx, updated.MediaItemID)
	view, err := a.subDetailView(ctx, locale, updated, item, true)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "subscription.operations.updated", nil))
}

// ---------------------------------------------------------------------------
// Tracking state / follow / hints / search / unsubscribe
// ---------------------------------------------------------------------------

func (a *App) handleSubscriptionTrackingState(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireSubscribeCapability(w, r, p) {
		return
	}
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	if err := a.assertCanManage(sub, memberIDOf(p)); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	state, _ := obj["state"].(string)
	if state != "active" && state != "paused" {
		validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"body", "state"}, "Input should be 'active' or 'paused'", state)})
		return
	}
	paused := state == "paused"
	previous := sub.Status
	if paused {
		_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE subscription SET status='paused', updated_at=? WHERE id=?", m3Now(), sub.ID)
		_ = a.addActivity(ctx, sub.ID, nil, "paused", "activity.subscription.paused", nil, map[string]any{"previous_status": previous, "reason": "paused"})
	} else {
		_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE subscription SET status='active', updated_at=? WHERE id=?", m3Now(), sub.ID)
		_ = a.addActivity(ctx, sub.ID, nil, "resumed", "activity.subscription.resumed", nil, map[string]any{"previous_status": previous, "reason": "resumed"})
		sub, _ = a.getSubRow(ctx, sub.ID)
		item, _ := a.getMediaItemRow(ctx, sub.MediaItemID)
		_ = a.recomputeSubscriptionStatus(ctx, sub, item)
	}
	sub, _ = a.getSubRow(ctx, sub.ID)
	item, _ := a.getMediaItemRow(ctx, sub.MediaItemID)
	view, err := a.subDetailView(ctx, locale, sub, item, true)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	key := "subscription.operations.resumed"
	if paused {
		key = "subscription.operations.paused"
	}
	writeOK(w, view, i18n.T(locale, key, nil))
}

func (a *App) handleSubscriptionFollowFuture(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireSubscribeCapability(w, r, p) {
		return
	}
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	if err := a.assertCanManage(sub, memberIDOf(p)); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	enabled, ok := obj["enabled"].(bool)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "enabled"}, "Field required", nil)})
		return
	}
	if sub.Kind != "tv" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.followFutureTvOnly", nil))
		return
	}
	if sub.FollowFuture != enabled {
		updated, err := a.updateSubscription(ctx, sub, subscriptionInput{HasFollow: true, FollowFuture: enabled}, memberIDOf(p))
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		sub = updated
	}
	item, _ := a.getMediaItemRow(ctx, sub.MediaItemID)
	view, err := a.subDetailView(ctx, locale, sub, item, true)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	key := "subscription.operations.autoRenewDisabled"
	if enabled {
		key = "subscription.operations.autoRenewEnabled"
	}
	writeOK(w, view, i18n.T(locale, key, nil))
}

func (a *App) handleSubscriptionEpisodeHintDismiss(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireSubscribeCapability(w, r, p) {
		return
	}
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	if err := a.assertCanManage(sub, memberIDOf(p)); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	seasonNum, ok := decodeJSONNumberInt(obj["season_number"])
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "season_number"}, "Field required", nil)})
		return
	}
	season := int(seasonNum)
	ev := parseJSONObjectRaw(sub.EpisodeEvidence.String)
	if ev == nil {
		ev = map[string]any{}
	}
	knownMax := map[int]int{}
	episodes, _ := a.loadEpisodes(ctx, sub.MediaItemID)
	knownMax = episodeMaxBySeason(episodes)
	hints := pickEpisodeHints(sub, knownMax)
	found := false
	for _, h := range hints {
		if h["season_number"] == season {
			found = true
			break
		}
	}
	if !found {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.noEpisodeHint", nil))
		return
	}
	floor := floorsOf(sub)[season]
	if floor <= knownMax[season] {
		floor = knownMax[season]
	}
	entry, _ := ev[strconv.Itoa(season)].(map[string]any)
	if entry == nil {
		entry = map[string]any{}
	}
	entry["dismissed_at_count"] = floor
	ev[strconv.Itoa(season)] = entry
	_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE subscription SET episode_evidence=?, updated_at=? WHERE id=?", jsonTextOf(ev), m3Now(), sub.ID)
	sub, _ = a.getSubRow(ctx, sub.ID)
	item, _ := a.getMediaItemRow(ctx, sub.MediaItemID)
	if err := a.recomputeSubscriptionStatus(ctx, sub, item); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.subDetailView(ctx, locale, sub, item, true)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "subscription.operations.episodeHintDismissed", nil))
}

func (a *App) handleSubscriptionSearchNow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireSubscribeCapability(w, r, p) {
		return
	}
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	if err := a.assertCanManage(sub, memberIDOf(p)); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if sub.Status == "paused" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.searchPaused", nil))
		return
	}
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	today := siteDate(now)
	wanted, err := a.loadWanted(ctx, sub.ID, true)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	reset := 0
	for _, w := range wanted {
		if w.Status != "wanted" {
			continue
		}
		if sub.Kind != "movie" {
			if !w.NextSearchAt.Valid || strings.TrimSpace(w.NextSearchAt.String) == "" {
				continue
			}
			if w.AirDate.Valid && strings.TrimSpace(w.AirDate.String) != "" {
				if d, err := parseDateOnly(w.AirDate.String); err == nil && d.After(today.AddDate(0, 0, earlyReleaseTolDays)) {
					continue
				}
			}
		}
		_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE wanted_item SET next_search_at=?, updated_at=? WHERE id=?", nowStr, nowStr, w.ID)
		reset++
	}
	if reset == 0 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.noSearchableGaps", nil))
		return
	}
	_ = a.addActivity(ctx, sub.ID, nil, "adjusted", "activity.subscription.searchNow", map[string]any{"count": reset, "upgrade": 0}, map[string]any{"reset_count": reset, "upgrade_reset_count": 0, "reason": "search_now"})
	writeOK(w, map[string]any{"reset_count": reset}, i18n.T(locale, "subscription.operations.gapsRequeued", map[string]any{"count": reset}))
}

func (a *App) handleSubscriptionUnsubscribe(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireSubscribeCapability(w, r, p) {
		return
	}
	if p.IsAdmin || p.MemberID == 0 {
		writeAppError(w, r, locale, apperr.Forbidden("errors.subscription.adminNoFollow", nil))
		return
	}
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	memberID := p.MemberID
	if !(sub.CreatedByMemberID.Valid && sub.CreatedByMemberID.Int64 == memberID) {
		res, err := a.DB.SQL.ExecContext(ctx, "DELETE FROM subscription_follower WHERE subscription_id=? AND member_id=?", sub.ID, memberID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if n, _ := res.RowsAffected(); n > 0 {
			writeOK(w, map[string]any{}, i18n.T(locale, "subscription.outcome.unfollowed", nil))
			return
		}
		writeAppError(w, r, locale, apperr.Forbidden("errors.subscription.deletePermission", nil))
		return
	}
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT member_id FROM subscription_follower WHERE subscription_id=? ORDER BY id", sub.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var heirs []int64
	for rows.Next() {
		var id int64
		_ = rows.Scan(&id)
		heirs = append(heirs, id)
	}
	_ = rows.Close()
	if len(heirs) > 0 {
		heir := heirs[0]
		_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE subscription SET created_by_member_id=?, updated_at=? WHERE id=?", heir, m3Now(), sub.ID)
		_, _ = a.DB.SQL.ExecContext(ctx, "DELETE FROM subscription_follower WHERE subscription_id=? AND member_id=?", sub.ID, heir)
		_ = a.addActivity(ctx, sub.ID, nil, "created", "activity.subscription.ownerTransferred", nil, nil)
		writeOK(w, map[string]any{}, i18n.T(locale, "subscription.outcome.handedOver", nil))
		return
	}
	_, _ = a.DB.SQL.ExecContext(ctx, "DELETE FROM subscription WHERE id=?", sub.ID)
	writeOK(w, map[string]any{}, i18n.T(locale, "subscription.outcome.unsubscribed", nil))
}

// ---------------------------------------------------------------------------
// Activities
// ---------------------------------------------------------------------------

func (a *App) handleSubscriptionActivities(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	if err := a.assertCanView(ctx, sub, memberIDOf(p)); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	limit := 100
	if s := strings.TrimSpace(r.URL.Query().Get("limit")); s != "" {
		n, ok := int64Param(s)
		if !ok || n < 1 || n > 500 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "limit"}, "Input should be between 1 and 500", s)})
			return
		}
		limit = int(n)
	}
	rows, err := a.loadActivities(ctx, sub.ID, limit)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, activityView(locale, row))
	}
	writeOK(w, out, "")
}

// ---------------------------------------------------------------------------
// Active downloads
// ---------------------------------------------------------------------------

func (a *App) handleSubscriptionActiveDownloads(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	memberID := memberIDOf(p)
	if err := a.assertCanView(ctx, sub, memberID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	wanted, err := a.loadWanted(ctx, sub.ID, true)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	type unitKey = [2]int
	byHash := map[string][]*wantedRow{}
	order := []string{}
	for _, w := range wanted {
		if w.Status != "grabbed" && w.Status != "downloaded" {
			continue
		}
		if !w.InfoHash.Valid || strings.TrimSpace(w.InfoHash.String) == "" {
			continue
		}
		h := strings.ToLower(strings.TrimSpace(w.InfoHash.String))
		if _, ok := byHash[h]; !ok {
			order = append(order, h)
		}
		byHash[h] = append(byHash[h], w)
	}
	if len(order) == 0 {
		writeOK(w, []any{}, "")
		return
	}
	// Query each enabled downloader once.
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT "+downloaderSelectCols+" FROM downloader_client WHERE enabled = 1 ORDER BY is_default DESC, id")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var dls []*downloaderRow
	for rows.Next() {
		row, err := scanDownloader(rows)
		if err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		dls = append(dls, row)
	}
	_ = rows.Close()
	type foundTorrent struct {
		dl *downloaderRow
		t  *downloaders.Torrent
	}
	found := map[string]foundTorrent{}
	for _, dl := range dls {
		if len(found) == len(order) {
			break
		}
		cfg := a.downloaderConfigFromRow(dl)
		torrents, err := downloaders.ListTorrents(ctx, cfg)
		if err != nil {
			continue
		}
		for _, t := range torrents {
			h := strings.ToLower(strings.TrimSpace(t.InfoHash))
			if _, want := byHash[h]; want {
				if _, exists := found[h]; !exists {
					tc := t
					found[h] = foundTorrent{dl: dl, t: &tc}
				}
			}
		}
	}
	out := make([]map[string]any, 0, len(order))
	for _, h := range order {
		ws := byHash[h]
		item := map[string]any{"info_hash": h, "state": "missing", "units": unitsView(ws)}
		if f, ok := found[h]; ok && f.t != nil {
			t := f.t
			state := torrentState(t)
			item["state"] = state
			item["name"] = t.Name
			item["progress"] = t.Progress
			item["size_bytes"] = t.SizeBytes
			item["dlspeed_bytes"] = t.DLSpeed
			item["eta_seconds"] = t.ETASeconds
			item["downloader_name"] = f.dl.Name
			if state == "error" {
				item["error_message"] = t.Error
			}
		}
		if memberID != nil {
			delete(item, "name")
			delete(item, "downloader_name")
			delete(item, "error_message")
		}
		out = append(out, item)
	}
	writeOK(w, out, "")
}

func unitsView(ws []*wantedRow) []map[string]any {
	out := make([]map[string]any, 0, len(ws))
	for _, w := range ws {
		out = append(out, map[string]any{"season_number": w.SeasonNumber, "episode_number": w.EpisodeNumber})
	}
	return out
}

func torrentState(t *downloaders.Torrent) string {
	state := strings.ToLower(strings.TrimSpace(t.State))
	switch state {
	case "downloading", "stalled", "paused", "completed", "error", "missing", "unknown":
		return state
	}
	if t.Progress >= 1 {
		return "completed"
	}
	if state == "" {
		return "unknown"
	}
	return "downloading"
}

// ---------------------------------------------------------------------------
// Cleanup: removal preview / delete / season cleanup
// ---------------------------------------------------------------------------

type cleanupTorrent struct {
	InfoHash       string
	DownloaderID   int64
	DownloaderName string
	Title          string
	HitAndRun      sql.NullBool
}

type cleanupFile struct {
	FileID    int64
	LibraryID int64
	Path      string
	SizeBytes int64
}

type cleanupRetained struct {
	Title   string
	Seasons []int
}

type cleanupPlan struct {
	MediaItemID int64
	Title       string
	Torrents    []cleanupTorrent
	Files       []cleanupFile
	Retained    []cleanupRetained
}

func (p *cleanupPlan) hitAndRunCount() int {
	n := 0
	for _, t := range p.Torrents {
		if !t.HitAndRun.Valid || t.HitAndRun.Bool {
			n++
		}
	}
	return n
}

func (p *cleanupPlan) libraryBytes() int64 {
	var total int64
	for _, f := range p.Files {
		total += f.SizeBytes
	}
	return total
}

func (a *App) buildCleanupPlan(ctx context.Context, sub *subRow, seasons map[int]bool) (*cleanupPlan, error) {
	item, err := a.getMediaItemRow(ctx, sub.MediaItemID)
	if err != nil {
		return nil, err
	}
	title := "订阅"
	if item != nil {
		title = item.Title
	} else {
		title = i18n.T("zh-Hans", "subscription.cleanup.itemFallback", map[string]any{"id": sub.MediaItemID})
	}
	scope := seasons
	if scope == nil {
		if sub.Kind == "movie" {
			scope = nil
		} else {
			scope = map[int]bool{}
			for _, s := range sub.SelectedSeasons {
				scope[s] = true
			}
			rows, err := a.DB.SQL.QueryContext(ctx, "SELECT DISTINCT season_number FROM wanted_item WHERE subscription_id=?", sub.ID)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var s int
				_ = rows.Scan(&s)
				scope[s] = true
			}
			_ = rows.Close()
		}
	}
	plan := &cleanupPlan{MediaItemID: sub.MediaItemID, Title: title}
	// Downloader names by id.
	dnames := map[int64]string{}
	dr, err := a.DB.SQL.QueryContext(ctx, "SELECT id, name FROM downloader_client")
	if err != nil {
		return nil, err
	}
	for dr.Next() {
		var id int64
		var name string
		_ = dr.Scan(&id, &name)
		dnames[id] = name
	}
	_ = dr.Close()
	arows, err := a.DB.SQL.QueryContext(ctx, `SELECT info_hash, downloader_id, torrent_title, download_name, hit_and_run, units
		FROM subscription_download_attempt WHERE subscription_id = ? ORDER BY id`, sub.ID)
	if err != nil {
		return nil, err
	}
	type attemptRow struct {
		infoHash     string
		dlID         sql.NullInt64
		title        sql.NullString
		downloadName sql.NullString
		hit          sql.NullBool
		units        string
	}
	var attempts []attemptRow
	for arows.Next() {
		var r attemptRow
		var hitInt sql.NullInt64
		if err := arows.Scan(&r.infoHash, &r.dlID, &r.title, &r.downloadName, &hitInt, &r.units); err != nil {
			_ = arows.Close()
			return nil, err
		}
		if hitInt.Valid {
			r.hit = sql.NullBool{Bool: hitInt.Int64 != 0, Valid: true}
		}
		attempts = append(attempts, r)
	}
	_ = arows.Close()
	seen := map[string]bool{}
	for _, at := range attempts {
		if !at.dlID.Valid {
			continue
		}
		key := fmt.Sprintf("%d:%s", at.dlID.Int64, strings.ToLower(at.infoHash))
		if seen[key] {
			continue
		}
		seen[key] = true
		tt := strings.TrimSpace(at.title.String)
		if tt == "" {
			tt = strings.TrimSpace(at.downloadName.String)
		}
		if tt == "" {
			tt = at.infoHash
		}
		covered := map[int]bool{}
		for _, u := range parseJSONArray(at.units) {
			arr, ok := u.([]any)
			if !ok || len(arr) != 2 {
				continue
			}
			if n, ok := decodeJSONNumberInt(arr[0]); ok {
				covered[int(n)] = true
			}
		}
		if seasons != nil {
			subset := len(covered) > 0
			for s := range covered {
				if !seasons[s] {
					subset = false
				}
			}
			if !subset {
				var ss []int
				for s := range covered {
					ss = append(ss, s)
				}
				sort.Ints(ss)
				plan.Retained = append(plan.Retained, cleanupRetained{Title: tt, Seasons: ss})
				continue
			}
		}
		name := dnames[at.dlID.Int64]
		if name == "" {
			name = i18n.T("zh-Hans", "subscription.cleanup.downloaderFallback", nil)
		}
		plan.Torrents = append(plan.Torrents, cleanupTorrent{
			InfoHash: strings.ToLower(at.infoHash), DownloaderID: at.dlID.Int64, DownloaderName: name,
			Title: tt, HitAndRun: at.hit,
		})
	}
	// Files.
	query := `SELECT id, library_id, file_path, size_bytes, season_number, state FROM library_file WHERE media_item_id = ? AND state != 'trashed'`
	args := []any{sub.MediaItemID}
	if scope != nil {
		if len(scope) == 0 {
			query += " AND 1 = 0"
		} else {
			var ss []int
			for s := range scope {
				ss = append(ss, s)
			}
			sort.Ints(ss)
			ph := make([]string, len(ss))
			for i, s := range ss {
				ph[i] = "?"
				args = append(args, s)
			}
			query += " AND season_number IN (" + strings.Join(ph, ",") + ")"
		}
	}
	query += " ORDER BY season_number, episode_number, id"
	frows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	for frows.Next() {
		var f cleanupFile
		var season int
		var state string
		if err := frows.Scan(&f.FileID, &f.LibraryID, &f.Path, &f.SizeBytes, &season, &state); err != nil {
			_ = frows.Close()
			return nil, err
		}
		plan.Files = append(plan.Files, f)
	}
	_ = frows.Close()
	return plan, nil
}

func (a *App) handleSubscriptionRemovalPreview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	seasons := map[int]bool(nil)
	if raw, present := r.URL.Query()["seasons"]; present {
		seasons = map[int]bool{}
		for _, s := range raw {
			for _, part := range strings.Split(s, ",") {
				n, err := strconv.Atoi(strings.TrimSpace(part))
				if err != nil {
					validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", "seasons"}, "Input should be a valid integer", part)})
					return
				}
				seasons[n] = true
			}
		}
	}
	plan, err := a.buildCleanupPlan(ctx, sub, seasons)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	titles := make([]any, 0, 5)
	for i, t := range plan.Torrents {
		if i >= 5 {
			break
		}
		titles = append(titles, t.Title)
	}
	var retained any
	if seasons != nil {
		list := make([]any, 0, len(plan.Retained))
		for _, rt := range plan.Retained {
			list = append(list, map[string]any{"title": rt.Title, "seasons": rt.Seasons})
		}
		retained = list
	}
	writeOK(w, map[string]any{
		"torrent_count": len(plan.Torrents), "torrent_titles": titles,
		"hit_and_run_count": plan.hitAndRunCount(), "library_file_count": len(plan.Files),
		"library_bytes": plan.libraryBytes(), "recycle_retention_days": 7,
		"retained_cross_season": retained,
	}, "")
}

func (a *App) enqueueCleanupJob(ctx context.Context, plan *cleanupPlan, deleteTorrents, deleteFiles bool, origin string, seasons []int) (string, bool, error) {
	var torrents []map[string]any
	if deleteTorrents {
		for _, t := range plan.Torrents {
			torrents = append(torrents, map[string]any{
				"info_hash": t.InfoHash, "downloader_id": t.DownloaderID, "downloader_name": t.DownloaderName, "title": t.Title,
			})
		}
	}
	var files []map[string]any
	if deleteFiles {
		for _, f := range plan.Files {
			files = append(files, map[string]any{"file_id": f.FileID, "library_id": f.LibraryID, "path": f.Path})
		}
	}
	if len(torrents) == 0 && len(files) == 0 {
		return "", false, nil
	}
	if origin == "" {
		origin = "web"
	}
	labelRef := map[string]any{"message_key": "subscription.cleanup.unsubscribeLabel", "params": map[string]any{}}
	if seasons != nil {
		labelRef = map[string]any{"message_key": "subscription.cleanup.seasonLabel", "params": map[string]any{"seasons": seasonReference(seasons)}}
	}
	subjectRef := map[string]any{"message_key": "subscription.cleanup.subject", "params": map[string]any{"title": plan.Title, "label": labelRef}}
	progress := jobs.DefaultProgress("subscription.cleanup.queued", nil)
	progress.Details = map[string]any{"torrent_total": len(torrents), "file_total": len(files), "title": plan.Title}
	rawProgress, _ := json.Marshal(progress)
	var progressMap map[string]any
	_ = json.Unmarshal(rawProgress, &progressMap)
	subject := plan.Title
	job, _, err := a.Jobs.Create(ctx, jobs.CreateArgs{
		JobType: subscriptionCleanupJobType,
		InputData: map[string]any{
			"media_item_id": plan.MediaItemID, "title": plan.Title, "torrents": torrents, "files": files,
		},
		Subject:         &subject,
		SubjectRef:      subjectRef,
		Resources:       []jobs.ResourceRef{{ResourceType: "media_item", ResourceID: strconv.FormatInt(plan.MediaItemID, 10), Relation: "target"}},
		HandlerRevision: "subscription.cleanup.v1",
		MaxAttempts:     1,
		Origin:          origin,
		Progress:        progressMap,
	})
	if err != nil {
		return "", false, err
	}
	a.Dispatcher.Wake()
	if err != nil {
		return "", false, err
	}
	return job.ID, true, nil
}

func (a *App) handleSubscriptionDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	delTorrents := queryBoolParam(r, "delete_torrents")
	delFiles := queryBoolParam(r, "delete_library_files")
	jobID := ""
	var plan *cleanupPlan
	if delTorrents || delFiles {
		var err error
		plan, err = a.buildCleanupPlan(ctx, sub, nil)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		id, created, err := a.enqueueCleanupJob(ctx, plan, delTorrents, delFiles, clientOrigin(r, p), nil)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if created {
			jobID = id
		}
	}
	if _, err := a.DB.SQL.ExecContext(ctx, "DELETE FROM subscription WHERE id = ?", sub.ID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	msg := i18n.T(locale, "subscription.outcome.deleted", nil)
	var cleanupJob any
	if jobID != "" {
		tc, fc := 0, 0
		if plan != nil {
			if delTorrents {
				tc = len(plan.Torrents)
			}
			if delFiles {
				fc = len(plan.Files)
			}
		}
		cleanupJob = jobID
		msg = i18n.T(locale, "subscription.outcome.deletedCleaning", map[string]any{
			"parts": cleanedReference(tc, fc),
		})
	}
	writeOK(w, map[string]any{"cleanup_job_id": cleanupJob}, msg)
}

func (a *App) handleSubscriptionSeasonCleanup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	seasons, ok := parseSeasonsField(obj["seasons"])
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "seasons"}, "Field required", nil)})
		return
	}
	scope := map[int]bool{}
	for _, s := range seasons {
		scope[s] = true
	}
	if len(scope) == 0 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.cleanupSeasonsRequired", nil))
		return
	}
	tracked := map[int]bool{}
	for _, s := range sub.SelectedSeasons {
		tracked[s] = true
	}
	wanted, _ := a.loadWanted(ctx, sub.ID, false)
	for _, w := range wanted {
		if w.InScope {
			tracked[w.SeasonNumber] = true
		}
	}
	var overlap []int
	for s := range scope {
		if tracked[s] {
			overlap = append(overlap, s)
		}
	}
	if len(overlap) > 0 {
		sort.Ints(overlap)
		nums := make([]any, len(overlap))
		for i, n := range overlap {
			nums[i] = strconv.Itoa(n)
		}
		writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.cleanupTrackedSeasons", map[string]any{"seasons": map[string]any{
			"message_key": "subscription.scope.seasons", "params": map[string]any{"numbers": map[string]any{"message_list": nums, "separator_key": "common.list.separator"}},
		}}))
		return
	}
	delTorrents := obj["delete_torrents"] == true
	delFiles := obj["delete_library_files"] == true
	plan, err := a.buildCleanupPlan(ctx, sub, scope)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	sortedScope := make([]int, 0, len(scope))
	for s := range scope {
		sortedScope = append(sortedScope, s)
	}
	sort.Ints(sortedScope)
	jobID, created, err := a.enqueueCleanupJob(ctx, plan, delTorrents, delFiles, clientOrigin(r, p), sortedScope)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	reset := 0
	if created {
		reset = a.resetCleanedWanted(ctx, sub.ID, scope, delTorrents && len(plan.Torrents) > 0, delFiles && len(plan.Files) > 0)
		_ = a.addActivity(ctx, sub.ID, nil, "adjusted", "activity.subscription.untrackCleanup", map[string]any{
			"seasons": seasonReference(sortedScope), "parts": cleanedReference(ifInt(delTorrents, len(plan.Torrents)), ifInt(delFiles, len(plan.Files))), "reset": reset,
		}, map[string]any{"seasons": sortedScope, "reset_wanted": reset, "cleanup_job_id": jobID})
		var cleanupJob any
		if jobID != "" {
			cleanupJob = jobID
		}
		writeOK(w, map[string]any{"cleanup_job_id": cleanupJob}, i18n.T(locale, "subscription.outcome.cleaning", map[string]any{
			"parts": cleanedReference(ifInt(delTorrents, len(plan.Torrents)), ifInt(delFiles, len(plan.Files))),
		}))
		return
	}
	writeOK(w, map[string]any{"cleanup_job_id": nil}, i18n.T(locale, "subscription.outcome.nothingToClean", nil))
}

func ifInt(cond bool, n int) int {
	if cond {
		return n
	}
	return 0
}

func (a *App) resetCleanedWanted(ctx context.Context, subID int64, seasons map[int]bool, torrentsDeleted, filesDeleted bool) int {
	if len(seasons) == 0 || (!torrentsDeleted && !filesDeleted) {
		return 0
	}
	statuses := []string{}
	if filesDeleted {
		statuses = append(statuses, "imported")
	}
	if torrentsDeleted {
		statuses = append(statuses, "grabbed", "downloaded")
	}
	now := m3Now()
	var ss []int
	for s := range seasons {
		ss = append(ss, s)
	}
	sort.Ints(ss)
	sph := make([]string, len(ss))
	args := []any{now, subID}
	for i, s := range ss {
		sph[i] = "?"
		args = append(args, s)
	}
	stph := make([]string, len(statuses))
	for i, st := range statuses {
		stph[i] = "?"
		args = append(args, st)
	}
	res, err := a.DB.SQL.ExecContext(ctx, `UPDATE wanted_item SET status='wanted', info_hash=NULL, grabbed_at=NULL, downloaded_at=NULL, imported_at=NULL,
		search_attempts=0, last_search_at=NULL, next_search_at=NULL, quality=NULL, upgrade_verify_failures=0, updated_at=?
		WHERE subscription_id=? AND in_scope=0 AND season_number IN (`+strings.Join(sph, ",")+`) AND status IN (`+strings.Join(stph, ",")+`)`, args...)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return int(n)
}

func queryBoolParam(r *http.Request, key string) bool {
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get(key)))
	return v == "true" || v == "1" || v == "yes"
}

// ---------------------------------------------------------------------------
// Today arrivals / recent arrivals
// ---------------------------------------------------------------------------

func medianPipelineMinutes(rows []importedTiming, startField, endField string, fallback int, max time.Duration) int {
	var vals []float64
	for _, r := range rows {
		start, end := r.GrabbedAt, r.ImportedAt
		if startField == "downloaded_at" {
			start = r.DownloadedAt
		}
		if !start.Valid || !end.Valid {
			continue
		}
		s, ok1 := parseDateTime(start.String)
		e, ok2 := parseDateTime(end.String)
		if !ok1 || !ok2 {
			continue
		}
		elapsed := e.Sub(s)
		if elapsed > 0 && elapsed <= max {
			vals = append(vals, elapsed.Minutes())
		}
	}
	if len(vals) == 0 {
		return fallback
	}
	sort.Float64s(vals)
	var med float64
	n := len(vals)
	if n%2 == 1 {
		med = vals[n/2]
	} else {
		med = (vals[n/2-1] + vals[n/2]) / 2
	}
	out := int(math.Round(med))
	if out < 1 {
		out = 1
	}
	return out
}

type importedTiming struct {
	GrabbedAt, DownloadedAt, ImportedAt sql.NullString
}

func (a *App) handleTodayArrivals(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	window := strings.TrimSpace(r.URL.Query().Get("window"))
	if window == "" {
		window = "focus"
	}
	if window != "focus" && window != "week" {
		validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"query", "window"}, "Input should be 'focus' or 'week'", window)})
		return
	}
	rows, err := a.listSubRows(ctx, "")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	memberID := memberIDOf(p)
	followed := map[int64]bool{}
	if memberID != nil {
		fr, _ := a.DB.SQL.QueryContext(ctx, "SELECT subscription_id FROM subscription_follower WHERE member_id = ?", *memberID)
		for fr != nil && fr.Next() {
			var id int64
			_ = fr.Scan(&id)
			followed[id] = true
		}
		if fr != nil {
			_ = fr.Close()
		}
	}
	now := time.Now().UTC()
	today := siteDate(now)
	horizon := today.AddDate(0, 0, upcomingWindowDays)
	type candidate struct {
		sub         *subRow
		item        *mediaItemRow
		wanted      *wantedRow
		expected    time.Time
		daysAhead   int
		releaseMin  int
		downloadMin int
	}
	var cands []candidate
	for _, sub := range rows {
		if memberID != nil && !(sub.CreatedByMemberID.Valid && sub.CreatedByMemberID.Int64 == *memberID) && !followed[sub.ID] {
			continue
		}
		item, err := a.getMediaItemRow(ctx, sub.MediaItemID)
		if err != nil || item == nil {
			continue
		}
		wanted, err := a.loadWanted(ctx, sub.ID, true)
		if err != nil {
			continue
		}
		// import timings
		trows, _ := a.DB.SQL.QueryContext(ctx, "SELECT grabbed_at, downloaded_at, imported_at FROM wanted_item WHERE subscription_id = ? AND imported_at IS NOT NULL", sub.ID)
		var timings []importedTiming
		for trows != nil && trows.Next() {
			var t importedTiming
			_ = trows.Scan(&t.GrabbedAt, &t.DownloadedAt, &t.ImportedAt)
			timings = append(timings, t)
		}
		if trows != nil {
			_ = trows.Close()
		}
		releaseMin := medianPipelineMinutes(timings, "grabbed_at", "imported_at", 60, 7*24*time.Hour)
		downloadMin := medianPipelineMinutes(timings, "downloaded_at", "imported_at", 10, 24*time.Hour)
		for _, w := range wanted {
			if w.Status != "wanted" && w.Status != "grabbed" && w.Status != "downloaded" {
				continue
			}
			var expected time.Time
			inPipeline := w.Status == "grabbed" || w.Status == "downloaded"
			if inPipeline {
				if !w.InfoHash.Valid || strings.TrimSpace(w.InfoHash.String) == "" {
					continue
				}
				expected = today
			} else {
				if sub.Status != "active" || item.Kind == "movie" {
					continue
				}
				var airDay *time.Time
				if w.AirDate.Valid && strings.TrimSpace(w.AirDate.String) != "" {
					if d, err := parseDateOnly(w.AirDate.String); err == nil {
						airDay = &d
					}
				}
				var predDay *time.Time
				if fc := parseJSONObjectRaw(w.ReleaseForecast.String); fc != nil {
					if pt := payloadTime(fc["predicted_at"]); pt != nil {
						d := siteDate(pt.Add(time.Duration(releaseMin) * time.Minute))
						predDay = &d
					}
				}
				var up []time.Time
				if airDay != nil && !airDay.Before(today) {
					up = append(up, *airDay)
				}
				if predDay != nil && !predDay.Before(today) {
					up = append(up, *predDay)
				}
				if len(up) == 0 {
					continue
				}
				expected = up[0]
				for _, d := range up[1:] {
					if d.Before(expected) {
						expected = d
					}
				}
				if expected.After(horizon) {
					continue
				}
			}
			cands = append(cands, candidate{sub: sub, item: item, wanted: w, expected: expected, daysAhead: int(expected.Sub(today).Hours() / 24), releaseMin: releaseMin, downloadMin: downloadMin})
		}
	}
	if window == "focus" {
		byKind := map[string][]candidate{}
		for _, c := range cands {
			byKind[c.item.Kind] = append(byKind[c.item.Kind], c)
		}
		cands = nil
		for _, list := range byKind {
			focus := list[0].expected
			anyToday := false
			minDay := focus
			for _, c := range list {
				if c.expected.Equal(today) {
					anyToday = true
				}
				if c.expected.Before(minDay) {
					minDay = c.expected
				}
			}
			if anyToday {
				focus = today
			} else {
				focus = minDay
			}
			for _, c := range list {
				if c.expected.Equal(focus) {
					cands = append(cands, c)
				}
			}
		}
	}
	statusOrder := map[string]int{"downloaded": 0, "grabbed": 1, "wanted": 2}
	sort.SliceStable(cands, func(i, j int) bool {
		if !cands[i].expected.Equal(cands[j].expected) {
			return cands[i].expected.Before(cands[j].expected)
		}
		so, sj := statusOrder[cands[i].wanted.Status], statusOrder[cands[j].wanted.Status]
		if so != sj {
			return so < sj
		}
		ti := forecastTime(cands[i].wanted)
		tj := forecastTime(cands[j].wanted)
		if ti != nil || tj != nil {
			if ti == nil {
				return false
			}
			if tj == nil {
				return true
			}
			if !ti.Equal(*tj) {
				return ti.Before(*tj)
			}
		}
		if cands[i].item.Title != cands[j].item.Title {
			return cands[i].item.Title < cands[j].item.Title
		}
		if cands[i].wanted.SeasonNumber != cands[j].wanted.SeasonNumber {
			return cands[i].wanted.SeasonNumber < cands[j].wanted.SeasonNumber
		}
		return cands[i].wanted.EpisodeNumber < cands[j].wanted.EpisodeNumber
	})
	out := make([]map[string]any, 0, len(cands))
	for _, c := range cands {
		var air any
		if c.wanted.AirDate.Valid && strings.TrimSpace(c.wanted.AirDate.String) != "" {
			air = strings.TrimSpace(c.wanted.AirDate.String)[:minInt(10, len(strings.TrimSpace(c.wanted.AirDate.String)))]
		}
		var forecast any
		if fc := parseJSONObjectRaw(c.wanted.ReleaseForecast.String); fc != nil {
			forecast = fc
		}
		out = append(out, map[string]any{
			"subscription_id": c.sub.ID, "wanted_id": c.wanted.ID, "media_title": c.item.Title, "media_kind": c.item.Kind,
			"season_number": c.wanted.SeasonNumber, "episode_number": c.wanted.EpisodeNumber, "status": c.wanted.Status,
			"air_date": air, "expected_day": c.expected.Format("2006-01-02"), "days_ahead": c.daysAhead,
			"release_forecast": forecast, "next_probe_at": nil, "info_hash": m3StringPtr(c.wanted.InfoHash),
			"grabbed_at": m3APITimePtr(c.wanted.GrabbedAt), "downloaded_at": m3APITimePtr(c.wanted.DownloadedAt),
			"estimated_release_to_import_minutes": c.releaseMin, "estimated_download_to_import_minutes": c.downloadMin,
		})
	}
	writeOK(w, out, "")
}

func forecastTime(w *wantedRow) *time.Time {
	fc := parseJSONObjectRaw(w.ReleaseForecast.String)
	if fc == nil {
		return nil
	}
	return payloadTime(fc["predicted_at"])
}

func (a *App) handleRecentArrivals(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	days := 7
	limit := 12
	if s := strings.TrimSpace(r.URL.Query().Get("days")); s != "" {
		n, ok := int64Param(s)
		if !ok || n < 1 || n > 30 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "days"}, "Input should be between 1 and 30", s)})
			return
		}
		days = int(n)
	}
	if s := strings.TrimSpace(r.URL.Query().Get("limit")); s != "" {
		n, ok := int64Param(s)
		if !ok || n < 1 || n > 50 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "limit"}, "Input should be between 1 and 50", s)})
			return
		}
		limit = int(n)
	}
	rows, err := a.listSubRows(ctx, "")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	memberID := memberIDOf(p)
	followed := map[int64]bool{}
	if memberID != nil {
		fr, _ := a.DB.SQL.QueryContext(ctx, "SELECT subscription_id FROM subscription_follower WHERE member_id = ?", *memberID)
		for fr != nil && fr.Next() {
			var id int64
			_ = fr.Scan(&id)
			followed[id] = true
		}
		if fr != nil {
			_ = fr.Close()
		}
	}
	cutoff := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
	playMember := int64(0)
	if p.MemberID != 0 {
		playMember = p.MemberID
	}
	type pick struct {
		sub        *subRow
		item       *mediaItemRow
		units      [][2]int
		importedAt time.Time
	}
	var picks []pick
	for _, sub := range rows {
		if memberID != nil && !(sub.CreatedByMemberID.Valid && sub.CreatedByMemberID.Int64 == *memberID) && !followed[sub.ID] {
			continue
		}
		wanted, err := a.loadWanted(ctx, sub.ID, true)
		if err != nil {
			continue
		}
		batch := map[[2]int]time.Time{}
		var maxImported time.Time
		for _, w := range wanted {
			if w.Status != "imported" || !w.ImportedAt.Valid {
				continue
			}
			it, ok := parseDateTime(w.ImportedAt.String)
			if !ok || it.Before(cutoff) {
				continue
			}
			k := [2]int{w.SeasonNumber, w.EpisodeNumber}
			batch[k] = it
			if it.After(maxImported) {
				maxImported = it
			}
		}
		if len(batch) == 0 {
			continue
		}
		// in-place units for this item
		inPlace := map[[2]int]bool{}
		ir, _ := a.DB.SQL.QueryContext(ctx, "SELECT DISTINCT season_number, episode_number FROM library_file WHERE media_item_id=? AND state='in_place'", sub.MediaItemID)
		for ir != nil && ir.Next() {
			var s, e int
			_ = ir.Scan(&s, &e)
			inPlace[[2]int{s, e}] = true
		}
		if ir != nil {
			_ = ir.Close()
		}
		var units [][2]int
		for k := range batch {
			if !inPlace[k] {
				continue
			}
			played := 0
			_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM playback_state WHERE member_id=? AND media_item_id=? AND season_number=? AND episode_number=? AND played=1", playMember, sub.MediaItemID, k[0], k[1]).Scan(&played)
			if played > 0 {
				continue
			}
			units = append(units, k)
		}
		if len(units) == 0 {
			continue
		}
		sort.Slice(units, func(i, j int) bool {
			if units[i][0] != units[j][0] {
				return units[i][0] < units[j][0]
			}
			return units[i][1] < units[j][1]
		})
		item, err := a.getMediaItemRow(ctx, sub.MediaItemID)
		if err != nil || item == nil {
			continue
		}
		picks = append(picks, pick{sub: sub, item: item, units: units, importedAt: maxImported})
	}
	sort.SliceStable(picks, func(i, j int) bool {
		if !picks[i].importedAt.Equal(picks[j].importedAt) {
			return picks[i].importedAt.After(picks[j].importedAt)
		}
		return picks[i].item.ID > picks[j].item.ID
	})
	if len(picks) > limit {
		picks = picks[:limit]
	}
	out := make([]map[string]any, 0, len(picks))
	for _, pk := range picks {
		display := pk.units[0]
		var epName any
		var still any
		if pk.item.Kind == "tv" {
			var name sql.NullString
			var stillFile, stillPath sql.NullString
			_ = a.DB.SQL.QueryRowContext(ctx, "SELECT name, still_file, still_path FROM media_episode WHERE media_item_id=? AND season_number=? AND episode_number=?", pk.item.ID, display[0], display[1]).Scan(&name, &stillFile, &stillPath)
			if name.Valid && name.String != "" {
				epName = name.String
			}
			if stillFile.Valid && stillFile.String != "" {
				still = a.assetURL(stillFile)
			} else if stillPath.Valid && stillPath.String != "" {
				still = tmdbImageURL(stillPath.String)
			}
		}
		var progressPercent any
		var posMs int64
		var durMs int64
		if pk.item.Kind == "tv" {
			var rt sql.NullInt64
			_ = a.DB.SQL.QueryRowContext(ctx, "SELECT runtime_minutes FROM media_episode WHERE media_item_id=? AND season_number=? AND episode_number=?", pk.item.ID, display[0], display[1]).Scan(&rt)
			if rt.Valid && rt.Int64 > 0 {
				durMs = rt.Int64 * 60000
			}
		} else if pk.item.Runtime.Valid && pk.item.Runtime.Int64 > 0 {
			durMs = pk.item.Runtime.Int64 * 60000
		}
		var durationSec sql.NullInt64
		_ = a.DB.SQL.QueryRowContext(ctx, "SELECT MAX(duration_seconds) FROM library_file WHERE media_item_id=? AND state='in_place' AND season_number=? AND episode_number=?", pk.item.ID, display[0], display[1]).Scan(&durationSec)
		if durationSec.Valid && durationSec.Int64 > 0 {
			durMs = durationSec.Int64 * 1000
		}
		_ = a.DB.SQL.QueryRowContext(ctx, "SELECT position_ms FROM playback_state WHERE member_id=? AND media_item_id=? AND season_number=? AND episode_number=?", playMember, pk.item.ID, display[0], display[1]).Scan(&posMs)
		if durMs > 0 && posMs > 0 {
			pct := int(posMs * 100 / durMs)
			if pct >= 1 && pct <= 99 {
				progressPercent = pct
			}
		}
		unitViews := make([]map[string]any, 0, len(pk.units))
		for _, u := range pk.units {
			unitViews = append(unitViews, map[string]any{"season_number": u[0], "episode_number": u[1]})
		}
		out = append(out, map[string]any{
			"subscription_id": pk.sub.ID, "media": a.mediaBriefView(ctx, pk.item),
			"season_number": display[0], "episode_number": display[1], "episode_name": epName,
			"still_url": still, "units": unitViews, "progress_percent": progressPercent,
			"imported_at": pk.importedAt.UTC().Format(time.RFC3339Nano),
		})
	}
	writeOK(w, out, "")
}

// ---------------------------------------------------------------------------
// Cleanup job handler
// ---------------------------------------------------------------------------

func (a *App) registerSubscriptionJobHandlers() {
	jobs.RegisterHandler(jobs.HandlerDef{
		JobType: subscriptionCleanupJobType,
		Handler: func(jctx *jobs.Context, input map[string]any) (map[string]any, error) {
			ctx := jctx.Context()
			title, _ := input["title"].(string)
			if title == "" {
				title = i18n.T("zh-Hans", "subscription.cleanup.titleFallback", nil)
			}
			torrents, _ := input["torrents"].([]any)
			files, _ := input["files"].([]any)
			total := len(torrents) + len(files)
			done := 0
			torrentRemoved := 0
			fileRecycled := 0
			var failures []string
			tick := func(phase, key string) {
				cur := done
				tot := total
				pct := 100.0
				if total > 0 {
					pct = math.Round(float64(done)/float64(total)*1000) / 10
				}
				_ = jctx.UpdateProgress(ctx, jobs.ProgressUpdate{
					Mode: "determinate", Phase: phase, MessageKey: key,
					MessageParams: map[string]any{"done": torrentRemoved, "total": len(torrents)},
					Current:       &cur, Total: &tot, Percent: &pct,
					Details: map[string]any{"title": title, "torrent_removed": torrentRemoved, "file_recycled": fileRecycled, "failed": len(failures)},
				})
			}
			for _, raw := range torrents {
				entry, ok := raw.(map[string]any)
				if !ok {
					done++
					continue
				}
				infoHash, _ := entry["info_hash"].(string)
				dlID, ok := decodeJSONNumberInt(entry["downloader_id"])
				name, _ := entry["title"].(string)
				if infoHash == "" || !ok {
					done++
					continue
				}
				row, err := a.getDownloaderRow(ctx, dlID)
				if err == nil && row != nil {
					err = downloaders.DeleteTorrent(ctx, a.downloaderConfigFromRow(row), infoHash, true)
					if err != nil {
						failures = append(failures, name+": "+err.Error())
					} else {
						torrentRemoved++
					}
				} else {
					failures = append(failures, name+": downloader missing")
				}
				done++
				if done == total || jctx.ProgressDue(time.Second) {
					tick("torrents", "subscription.cleanup.progressTorrents")
				}
			}
			for _, raw := range files {
				entry, ok := raw.(map[string]any)
				if !ok {
					done++
					continue
				}
				fid, ok := decodeJSONNumberInt(entry["file_id"])
				path, _ := entry["path"].(string)
				if !ok {
					done++
					continue
				}
				outcome, err := a.Library.TrashFile(ctx, fid, "subscription_cancelled", map[string]any{"kind": "subscription", "id": nil}, i18n.T("zh-Hans", "subscription.cleanup.recycleNote", nil))
				if err != nil {
					failures = append(failures, path+": "+err.Error())
				} else if outcome == "already_gone" {
					_, _ = a.DB.SQL.ExecContext(ctx, "DELETE FROM library_file WHERE id=?", fid)
				} else if outcome == "read_only" {
					failures = append(failures, path+": read only")
				} else {
					fileRecycled++
				}
				done++
				if done == total || jctx.ProgressDue(time.Second) {
					tick("library", "subscription.cleanup.progressFiles")
				}
			}
			parts := []any{}
			if len(torrents) > 0 {
				parts = append(parts, map[string]any{"message_key": "subscription.cleanup.removedTorrents", "params": map[string]any{"count": torrentRemoved}})
			}
			if len(files) > 0 {
				parts = append(parts, map[string]any{"message_key": "subscription.cleanup.recycledFiles", "params": map[string]any{"count": fileRecycled}})
			}
			if len(parts) == 0 {
				parts = append(parts, map[string]any{"message_key": "subscription.cleanup.nothing", "params": map[string]any{}})
			}
			params := map[string]any{"title": title, "parts": map[string]any{"message_list": parts, "separator_key": "common.list.separator"}, "failed": len(failures)}
			res := map[string]any{
				"torrent_removed": torrentRemoved, "file_recycled": fileRecycled, "failed": len(failures),
				"failures":    failures,
				"message_key": "subscription.cleanup.done", "message_params": params,
				"message": i18n.T("zh-Hans", "subscription.cleanup.done", resolveStoredParams("zh-Hans", params)),
			}
			return res, nil
		},
	})
}
