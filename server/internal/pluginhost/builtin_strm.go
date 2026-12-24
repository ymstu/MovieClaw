package pluginhost

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/events"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	strmRoundSeconds = 600
	strmOnFavorite   = 30
	strmJumpLimit    = 20
	strmRankPlayback = 0
	strmRankFavorite = 1
	strmRankView     = 2
)

var strmEventNames = []string{
	"library.files.added",
	"playback.started",
	"library.item.favorited",
	"library.item.viewed",
}

type strmJump struct {
	mediaItemID  int64
	season       *int
	afterEpisode *int
	remaining    int
	rank         int
}

func (j strmJump) sameKey(other strmJump) bool {
	return j.mediaItemID == other.mediaItemID && intPtrEqual(j.season, other.season) && intPtrEqual(j.afterEpisode, other.afterEpisode)
}

func intPtrEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

type strmPrefetchState struct {
	mu      sync.Mutex
	jumps   []strmJump
	running bool
	cancel  context.CancelFunc
	done    chan struct{}
}

type strmConfig struct {
	OnDemandOnly    bool
	IntervalSeconds float64
	NextEpisodes    int
	OnViewLimit     int
	SkipContainers  []string
}

func defaultStrmConfig() strmConfig {
	return strmConfig{
		IntervalSeconds: 3,
		NextEpisodes:    1,
		OnViewLimit:     1,
		SkipContainers:  []string{"ts", "m2ts", "iso"},
	}
}

func (s *Service) strmPrefetchConfig(ctx context.Context) strmConfig {
	cfg := defaultStrmConfig()
	def, ok := builtinDef(BuiltinStrmPrefetch)
	if !ok || def.Manifest.Permissions.Settings == nil {
		return cfg
	}
	values, err := s.settingsValues(ctx, BuiltinStrmPrefetch, def.Manifest, false)
	if err != nil {
		return cfg
	}
	if v, ok := values["on_demand_only"].(bool); ok {
		cfg.OnDemandOnly = v
	}
	if n, ok := numericValue(values["interval_seconds"]); ok && n >= 0.5 {
		cfg.IntervalSeconds = n
	}
	if n, ok := numericValue(values["next_episodes"]); ok && n >= 1 {
		cfg.NextEpisodes = int(n)
	}
	if n, ok := numericValue(values["on_view_limit"]); ok && n >= 1 {
		cfg.OnViewLimit = int(n)
	}
	if list, ok := values["skip_containers"]; ok {
		cfg.SkipContainers = stringList(list)
	}
	return cfg
}

func stringList(v any) []string {
	var out []string
	switch items := v.(type) {
	case []string:
		out = append(out, items...)
	case []any:
		for _, item := range items {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
	}
	if out == nil {
		return []string{}
	}
	return out
}

func (s *Service) startBuiltins(ctx context.Context) {
	if !s.IsBuiltinEnabled(ctx, BuiltinStrmPrefetch) {
		s.setStrmTaskEnabled(ctx, false)
		return
	}
	s.setStrmTaskEnabled(ctx, true)
	_ = s.registerStrmConsumer(ctx, true)
	s.strmBackfillIfPending(ctx)
}

func (s *Service) onBuiltinEnabled(ctx context.Context, id string) {
	if id != BuiltinStrmPrefetch {
		return
	}
	s.setStrmTaskEnabled(ctx, true)
	_ = s.registerStrmConsumer(ctx, true)
	s.strmBackfillIfPending(ctx)
}

func (s *Service) onBuiltinDisabled(ctx context.Context, id string) {
	if id != BuiltinStrmPrefetch {
		return
	}
	s.cancelStrmRun(ctx, true)
	s.setStrmTaskEnabled(ctx, false)
	s.strm.mu.Lock()
	s.strm.jumps = nil
	s.strm.mu.Unlock()
	s.skipStrmEvents(ctx)
}

func (s *Service) onBuiltinConfigChanged(ctx context.Context, id string) {
	if id != BuiltinStrmPrefetch {
		return
	}
	if !s.IsBuiltinEnabled(ctx, id) {
		return
	}
	s.cancelStrmRun(ctx, true)
	s.strm.mu.Lock()
	s.strm.jumps = nil
	s.strm.mu.Unlock()
	s.strmBackfillIfPending(ctx)
}

func (s *Service) stopStrmPrefetch(ctx context.Context) {
	s.cancelStrmRun(ctx, false)
}

func (s *Service) cancelStrmRun(ctx context.Context, wait bool) {
	s.strm.mu.Lock()
	cancel := s.strm.cancel
	done := s.strm.done
	s.strm.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if wait && done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
}

func (s *Service) setStrmTaskEnabled(ctx context.Context, enabled bool) {
	now := settings.FormatDBTime(time.Now().UTC())
	var exists int
	if err := s.db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM scheduled_task WHERE task_key = ?`, strmBackfillTaskKey).Scan(&exists); err != nil {
		return
	}
	if exists > 0 {
		if enabled {
			_, _ = s.db.SQL.ExecContext(ctx,
				`UPDATE scheduled_task SET enabled = 1, trigger_type = 'interval', interval_seconds = 1, cron_expr = NULL, updated_at = ? WHERE task_key = ?`,
				now, strmBackfillTaskKey)
		} else {
			_, _ = s.db.SQL.ExecContext(ctx,
				`UPDATE scheduled_task SET enabled = 0, next_run_at = NULL, updated_at = ? WHERE task_key = ?`,
				now, strmBackfillTaskKey)
		}
		return
	}
	_, _ = s.db.SQL.ExecContext(ctx,
		`INSERT INTO scheduled_task (created_at, updated_at, task_key, enabled, trigger_type, interval_seconds, cron_expr, last_run_at, next_run_at)
		 VALUES (?,?,?,?, 'interval', 1, NULL, NULL, NULL)`,
		now, now, strmBackfillTaskKey, enabled)
}

func (s *Service) scheduleStrmBackfill(ctx context.Context, delay time.Duration) {
	if !s.IsBuiltinEnabled(ctx, BuiltinStrmPrefetch) {
		return
	}
	s.setStrmTaskEnabled(ctx, true)
	now := time.Now().UTC()
	target := settings.FormatDBTime(now.Add(delay))
	_, _ = s.db.SQL.ExecContext(ctx,
		`UPDATE scheduled_task SET enabled = 1,
		 next_run_at = CASE WHEN next_run_at IS NULL OR next_run_at > ? THEN ? ELSE next_run_at END,
		 updated_at = ? WHERE task_key = ?`,
		target, target, settings.FormatDBTime(now), strmBackfillTaskKey)
}

func (s *Service) registerStrmConsumer(ctx context.Context, skipHistory bool) error {
	if err := s.events.RegisterConsumer(ctx, strmBackfillConsumer, "", strmEventNames); err != nil {
		return err
	}
	if skipHistory {
		var maxSeq int64
		_ = s.db.SQL.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM domain_event`).Scan(&maxSeq)
		_, _ = s.db.SQL.ExecContext(ctx,
			`UPDATE event_consumer SET cursor = CASE WHEN cursor < ? THEN ? ELSE cursor END, last_seen_at = ? WHERE consumer_id = ?`,
			maxSeq, maxSeq, settings.FormatDBTime(time.Now().UTC()), strmBackfillConsumer)
	}
	return nil
}

func (s *Service) skipStrmEvents(ctx context.Context) {
	var maxSeq int64
	_ = s.db.SQL.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM domain_event`).Scan(&maxSeq)
	_, _ = s.db.SQL.ExecContext(ctx,
		`UPDATE event_consumer SET cursor = CASE WHEN cursor < ? THEN ? ELSE cursor END, last_seen_at = ? WHERE consumer_id = ?`,
		maxSeq, maxSeq, settings.FormatDBTime(time.Now().UTC()), strmBackfillConsumer)
}

func (s *Service) strmBackfillIfPending(ctx context.Context) {
	cfg := s.strmPrefetchConfig(ctx)
	if cfg.OnDemandOnly {
		return
	}
	page, err := s.strmPending(ctx, cfg, 1, library.StrmPendingFilter{})
	if err != nil || page == nil || len(page.Items) == 0 {
		return
	}
	s.scheduleStrmBackfill(ctx, 0)
}

func (s *Service) strmPending(ctx context.Context, cfg strmConfig, limit int, filter library.StrmPendingFilter) (*library.StrmPendingView, error) {
	if s.library == nil {
		return &library.StrmPendingView{Items: []library.StrmPendingItem{}}, nil
	}
	filter.Limit = limit
	filter.ExcludeContainer = cfg.SkipContainers
	var cursor string
	for {
		filter.Cursor = cursor
		page, err := s.library.ListStrmPending(ctx, filter)
		if err != nil {
			return nil, err
		}
		if len(page.Items) > 0 || page.NextCursor == nil || *page.NextCursor == cursor {
			return page, nil
		}
		cursor = *page.NextCursor
	}
}

func (s *Service) strmJumpRequest(ctx context.Context, cfg strmConfig, mediaItemID int64, season *int, afterEpisode *int, limit, rank int) error {
	if limit <= 0 || mediaItemID <= 0 {
		return nil
	}
	s.strm.mu.Lock()
	running := s.strm.running
	s.strm.mu.Unlock()
	if !running {
		filter := library.StrmPendingFilter{MediaItemID: &mediaItemID, Season: season}
		page, err := s.strmPending(ctx, cfg, 1, filter)
		if err != nil {
			return err
		}
		if len(page.Items) == 0 {
			return nil
		}
	}
	jump := strmJump{mediaItemID: mediaItemID, season: season, afterEpisode: afterEpisode, remaining: limit, rank: rank}
	s.strm.mu.Lock()
	others := make([]strmJump, 0, len(s.strm.jumps))
	for _, j := range s.strm.jumps {
		if !j.sameKey(jump) {
			others = append(others, j)
		}
	}
	at := len(others)
	for i, j := range others {
		if j.rank >= rank {
			at = i
			break
		}
	}
	others = append(others, strmJump{})
	copy(others[at+1:], others[at:])
	others[at] = jump
	if len(others) > strmJumpLimit {
		others = others[:strmJumpLimit]
	}
	s.strm.jumps = others
	s.strm.mu.Unlock()
	if !running {
		s.scheduleStrmBackfill(ctx, 0)
	}
	return nil
}

func (s *Service) strmFindJumpTargetLocked(ctx context.Context, cfg strmConfig, jump strmJump) (*int64, error) {
	filter := library.StrmPendingFilter{MediaItemID: &jump.mediaItemID, Season: jump.season, Order: "episode"}
	var cursor string
	for {
		filter.Cursor = cursor
		page, err := s.strmPending(ctx, cfg, 200, filter)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			if jump.afterEpisode == nil {
				id := item.FileID
				return &id, nil
			}
			season := 0
			if jump.season != nil {
				season = *jump.season
			}
			if item.Season > season || (item.Season == season && item.Episode > *jump.afterEpisode) {
				id := item.FileID
				return &id, nil
			}
		}
		if page.NextCursor == nil || *page.NextCursor == cursor {
			return nil, nil
		}
		cursor = *page.NextCursor
	}
}

func (s *Service) strmNextJump(ctx context.Context, cfg strmConfig) (*int64, error) {
	s.strm.mu.Lock()
	defer s.strm.mu.Unlock()
	for len(s.strm.jumps) > 0 {
		jump := s.strm.jumps[0]
		if jump.remaining > 0 {
			target, err := s.strmFindJumpTargetLocked(ctx, cfg, jump)
			if err != nil {
				return nil, err
			}
			if target != nil {
				jump.remaining--
				if jump.remaining <= 0 {
					s.strm.jumps = s.strm.jumps[1:]
				} else {
					s.strm.jumps[0] = jump
				}
				return target, nil
			}
		}
		s.strm.jumps = s.strm.jumps[1:]
	}
	return nil, nil
}

func (s *Service) strmAnyJumpRemaining() bool {
	s.strm.mu.Lock()
	defer s.strm.mu.Unlock()
	for _, j := range s.strm.jumps {
		if j.remaining > 0 {
			return true
		}
	}
	return false
}

func (s *Service) strmBackfillRound(ctx context.Context, cfg strmConfig) (probed, failed int, more bool, err error) {
	started := time.Now()
	var last int64
	for time.Since(started) < strmRoundSeconds*time.Second {
		if ctx.Err() != nil {
			return probed, failed, false, ctx.Err()
		}
		fileID, err := s.strmNextJump(ctx, cfg)
		if err != nil {
			return probed, failed, false, err
		}
		if fileID == nil {
			if cfg.OnDemandOnly {
				return probed, failed, false, nil
			}
			page, err := s.strmPending(ctx, cfg, 1, library.StrmPendingFilter{})
			if err != nil {
				return probed, failed, false, err
			}
			if len(page.Items) == 0 {
				return probed, failed, false, nil
			}
			id := page.Items[0].FileID
			fileID = &id
		}
		if *fileID == last {
			return probed, failed, true, errors.New("strm probe result was not recorded")
		}
		last = *fileID
		if s.library == nil {
			return probed, failed, false, nil
		}
		res, perr := s.library.ProbeStrmFile(ctx, *fileID, true)
		if perr != nil {
			if ctx.Err() != nil {
				return probed, failed, false, ctx.Err()
			}
			failed++
		} else if res != nil && (res.Status == "probed" || res.Status == "ready") {
			probed++
		} else {
			failed++
		}
		interval := time.Duration(cfg.IntervalSeconds * float64(time.Second))
		if interval <= 0 {
			interval = time.Second
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return probed, failed, false, ctx.Err()
		case <-timer.C:
		}
	}
	if cfg.OnDemandOnly && !s.strmAnyJumpRemaining() {
		return probed, failed, false, nil
	}
	return probed, failed, true, nil
}

func (s *Service) runStrmBackfillTask(ctx context.Context, taskKey string) error {
	if !s.IsBuiltinEnabled(ctx, BuiltinStrmPrefetch) {
		s.setStrmTaskEnabled(ctx, false)
		return nil
	}
	cfg := s.strmPrefetchConfig(ctx)
	if cfg.OnDemandOnly && !s.strmAnyJumpRemaining() {
		_, _ = s.db.SQL.ExecContext(ctx,
			`UPDATE scheduled_task SET next_run_at = NULL, updated_at = ? WHERE task_key = ?`,
			settings.FormatDBTime(time.Now().UTC()), taskKey)
		if s.strmAnyJumpRemaining() {
			s.scheduleStrmBackfill(ctx, 0)
		}
		return nil
	}
	started := time.Now().UTC()
	res, err := s.db.SQL.ExecContext(ctx,
		`INSERT INTO task_run (task_key, status, started_at, finished_at, duration_ms, error, error_key, error_params)
		 VALUES (?, 'running', ?, NULL, NULL, NULL, NULL, '{}')`, taskKey, settings.FormatDBTime(started))
	var runID int64
	if err == nil {
		runID, _ = res.LastInsertId()
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.strm.mu.Lock()
	s.strm.running = true
	s.strm.cancel = cancel
	s.strm.done = done
	s.strm.mu.Unlock()

	probed, failed, more, runErr := s.strmBackfillRound(runCtx, cfg)
	finished := time.Now().UTC()
	dur := finished.Sub(started).Milliseconds()
	status := "succeeded"
	var errMsg any
	if runErr != nil {
		status = "failed"
		errMsg = truncate(runErr.Error(), 1000)
		if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
			status = "cancelled"
			errMsg = nil
		}
	}
	if runID != 0 {
		_, _ = s.db.SQL.ExecContext(ctx,
			`UPDATE task_run SET status = ?, finished_at = ?, duration_ms = ?, error = ? WHERE id = ?`,
			status, settings.FormatDBTime(finished), dur, errMsg, runID)
	}
	s.strm.mu.Lock()
	s.strm.running = false
	s.strm.cancel = nil
	s.strm.done = nil
	s.strm.mu.Unlock()
	cancel()
	close(done)

	enabled, _ := s.builtinEnabled(ctx, BuiltinStrmPrefetch)
	nowStr := settings.FormatDBTime(finished)
	var next any
	if !enabled {
		_, _ = s.db.SQL.ExecContext(ctx,
			`UPDATE scheduled_task SET enabled = 0, last_run_at = ?, next_run_at = NULL, updated_at = ? WHERE task_key = ?`,
			nowStr, nowStr, taskKey)
	} else {
		if runErr != nil && status == "failed" {
			next = settings.FormatDBTime(finished.Add(300 * time.Second))
		} else if (more || s.strmAnyJumpRemaining()) && runErr == nil {
			// A jump request that arrived while the round was finishing must
			// not be lost; schedule an immediate follow-up round.
			if more {
				next = settings.FormatDBTime(finished.Add(time.Second))
			} else {
				next = nowStr
			}
		}
		if next != nil {
			_, _ = s.db.SQL.ExecContext(ctx,
				`UPDATE scheduled_task SET last_run_at = ?, next_run_at = ?, updated_at = ? WHERE task_key = ?`,
				nowStr, next, nowStr, taskKey)
		} else {
			// Preserve a wakeup scheduled by a concurrent event after this
			// round finished; only clear the stale due timestamp.
			_, _ = s.db.SQL.ExecContext(ctx,
				`UPDATE scheduled_task SET last_run_at = ?, next_run_at = CASE WHEN next_run_at IS NOT NULL AND next_run_at > ? THEN next_run_at ELSE NULL END, updated_at = ? WHERE task_key = ?`,
				nowStr, nowStr, nowStr, taskKey)
		}
	}
	s.logBuiltin(ctx, BuiltinStrmPrefetch, "info", "strm-prefetch backfill", map[string]any{
		"probed": probed, "failed": failed, "remaining": more, "status": status,
	})
	return nil
}

func (s *Service) logBuiltin(ctx context.Context, pluginID, level, message string, fields map[string]any) {
	raw, _ := json.Marshal(fields)
	_, _ = s.db.SQL.ExecContext(ctx,
		`INSERT INTO wasm_plugin_log (plugin_id, level, message, fields_json, created_at) VALUES (?,?,?,?,?)`,
		pluginID, level, truncate(message, 4096), string(raw), settings.FormatDBTime(time.Now().UTC()))
}

// processBuiltinEvents delivers domain events to compiled-in plugin consumers.
func (s *Service) processBuiltinEvents(ctx context.Context) error {
	if !s.IsBuiltinEnabled(ctx, BuiltinStrmPrefetch) {
		return nil
	}
	consumer, err := s.events.GetConsumer(ctx, strmBackfillConsumer)
	if err != nil {
		return err
	}
	if consumer == nil {
		if err := s.registerStrmConsumer(ctx, true); err != nil {
			return err
		}
		consumer, _ = s.events.GetConsumer(ctx, strmBackfillConsumer)
		if consumer == nil {
			return nil
		}
	}
	names := consumer.EventNames
	if len(names) == 0 {
		names = strmEventNames
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
	args := make([]any, 0, len(names)+2)
	args = append(args, consumer.Cursor)
	for _, n := range names {
		args = append(args, n)
	}
	args = append(args, 50)
	rows, err := s.db.SQL.QueryContext(ctx,
		`SELECT seq, id, name, version, payload, origin_kind, origin_id, chain, occurred_at
		 FROM domain_event WHERE seq > ? AND name IN (`+placeholders+`) ORDER BY seq LIMIT ?`, args...)
	if err != nil {
		return err
	}
	var pending []*events.Event
	for rows.Next() {
		var ev events.Event
		var payload, chain string
		var originID sql.NullString
		if err := rows.Scan(&ev.Seq, &ev.ID, &ev.Name, &ev.Version, &payload, &ev.OriginKind, &originID, &chain, &ev.OccurredAt); err != nil {
			continue
		}
		_ = json.Unmarshal([]byte(payload), &ev.Payload)
		_ = json.Unmarshal([]byte(chain), &ev.Chain)
		if originID.Valid {
			x := originID.String
			ev.OriginID = &x
		}
		pending = append(pending, &ev)
	}
	_ = rows.Close()
	for _, ev := range pending {
		var lastErr error
		attempts := 0
		for attempt := 1; attempt <= 3; attempt++ {
			attempts = attempt
			if lastErr = s.handleStrmEvent(ctx, ev); lastErr == nil {
				break
			}
		}
		if lastErr != nil {
			now := settings.FormatDBTime(time.Now().UTC())
			_, _ = s.db.SQL.ExecContext(ctx,
				`INSERT INTO wasm_plugin_dead_letter (plugin_id, event_seq, event_id, event_name, error, attempts, created_at)
				 VALUES (?,?,?,?,?,?,?)`,
				BuiltinStrmPrefetch, ev.Seq, ev.ID, ev.Name, truncate(lastErr.Error(), 1000), attempts, now)
		}
		_ = s.events.AdvanceCursor(ctx, strmBackfillConsumer, ev.Seq)
	}
	return nil
}

func (s *Service) handleStrmEvent(ctx context.Context, ev *events.Event) error {
	if !s.IsBuiltinEnabled(ctx, BuiltinStrmPrefetch) {
		return nil
	}
	cfg := s.strmPrefetchConfig(ctx)
	switch ev.Name {
	case "library.files.added":
		if cfg.OnDemandOnly {
			return nil
		}
		files, _ := ev.Payload["files"].([]any)
		for _, raw := range files {
			f, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if strm, _ := f["strm"].(bool); strm {
				s.scheduleStrmBackfill(ctx, 0)
				break
			}
		}
	case "playback.started":
		mediaID, ok := payloadMediaID(ev.Payload)
		if !ok {
			return nil
		}
		season, episode := payloadSeasonEpisode(ev.Payload, true)
		if season != nil && *season > 0 {
			var after *int
			if episode != nil {
				after = episode
			}
			return s.strmJumpRequest(ctx, cfg, mediaID, season, after, cfg.NextEpisodes, strmRankPlayback)
		}
	case "library.item.favorited":
		mediaID, ok := payloadMediaID(ev.Payload)
		if !ok {
			return nil
		}
		season, _ := payloadSeasonEpisode(ev.Payload, false)
		return s.strmJumpRequest(ctx, cfg, mediaID, season, nil, strmOnFavorite, strmRankFavorite)
	case "library.item.viewed":
		mediaID, ok := payloadMediaID(ev.Payload)
		if !ok {
			return nil
		}
		season, _ := payloadSeasonEpisode(ev.Payload, false)
		return s.strmJumpRequest(ctx, cfg, mediaID, season, nil, cfg.OnViewLimit, strmRankView)
	}
	return nil
}

func payloadMediaID(payload map[string]any) (int64, bool) {
	if media, ok := payload["media"].(map[string]any); ok {
		if id, ok := intFromAny(media["id"]); ok {
			return id, true
		}
	}
	if id, ok := intFromAny(payload["media_item_id"]); ok {
		return id, true
	}
	return 0, false
}

func payloadSeasonEpisode(payload map[string]any, preferUnit bool) (*int, *int) {
	read := func(m map[string]any) (*int, *int) {
		if m == nil {
			return nil, nil
		}
		var season, episode *int
		for _, key := range []string{"season", "season_number"} {
			if n, ok := intFromAny(m[key]); ok {
				v := int(n)
				season = &v
				break
			}
		}
		for _, key := range []string{"episode", "episode_number"} {
			if n, ok := intFromAny(m[key]); ok {
				v := int(n)
				episode = &v
				break
			}
		}
		return season, episode
	}
	if preferUnit {
		if unit, ok := payload["unit"].(map[string]any); ok {
			if s, e := read(unit); s != nil || e != nil {
				return s, e
			}
		}
	}
	return read(payload)
}

func intFromAny(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case float32:
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case string:
		i, err := strconv.ParseInt(n, 10, 64)
		return i, err == nil
	}
	return 0, false
}

func (s *Service) finishLegacyStrmItemTask(ctx context.Context, taskKey string, now time.Time) {
	nowStr := settings.FormatDBTime(now)
	_, _ = s.db.SQL.ExecContext(ctx,
		`INSERT INTO task_run (task_key, status, started_at, finished_at, duration_ms, error, error_key, error_params)
		 VALUES (?, 'succeeded', ?, ?, 0, NULL, NULL, '{}')`, taskKey, nowStr, nowStr)
	_, _ = s.db.SQL.ExecContext(ctx,
		`UPDATE scheduled_task SET enabled = 0, last_run_at = ?, next_run_at = NULL, updated_at = ? WHERE task_key = ?`,
		nowStr, nowStr, taskKey)
}
