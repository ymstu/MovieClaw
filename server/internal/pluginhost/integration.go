package pluginhost

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/movieclaw/movieclaw/server/internal/events"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func consumerID(pluginID string) string { return "wasm:" + pluginID }

func scheduleKey(pluginID, expr string) string {
	sum := sha256.Sum256([]byte(expr))
	return "wasm:" + pluginID + ":" + hex.EncodeToString(sum[:8])
}

func sha256Sum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// syncPluginIntegration registers manifest-declared schedules and event
// subscriptions for an active plugin.
func (s *Service) syncPluginIntegration(ctx context.Context, pluginID string, manifest Manifest) {
	if manifest.Permissions.Schedule != nil {
		for _, expr := range manifest.Permissions.Schedule.Cron {
			_ = s.upsertPluginSchedule(ctx, pluginID, strings.TrimSpace(expr), true)
		}
	}
	if manifest.Permissions.Push != nil && len(manifest.Permissions.Push.Events) > 0 {
		_ = s.events.RegisterConsumer(ctx, consumerID(pluginID), "", manifest.Permissions.Push.Events)
	}
}

func (s *Service) upsertPluginSchedule(ctx context.Context, pluginID, expr string, enabled bool) error {
	if _, err := cron.ParseStandard(expr); err != nil {
		return err
	}
	key := scheduleKey(pluginID, expr)
	now := settings.FormatDBTime(time.Now().UTC())
	var exists int
	if err := s.db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM scheduled_task WHERE task_key = ?`, key).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		_, err := s.db.SQL.ExecContext(ctx,
			`UPDATE scheduled_task SET enabled = ?, trigger_type = 'cron', cron_expr = ?, interval_seconds = NULL, updated_at = ? WHERE task_key = ?`,
			enabled, expr, now, key)
		return err
	}
	_, err := s.db.SQL.ExecContext(ctx,
		`INSERT INTO scheduled_task (created_at, updated_at, task_key, enabled, trigger_type, interval_seconds, cron_expr, last_run_at, next_run_at)
		 VALUES (?,?,?,?, 'cron', NULL, ?, NULL, NULL)`,
		now, now, key, enabled, expr)
	return err
}

func (s *Service) disablePluginSchedules(ctx context.Context, pluginID string) error {
	_, err := s.db.SQL.ExecContext(ctx,
		`UPDATE scheduled_task SET enabled = 0, updated_at = ? WHERE task_key LIKE ?`,
		settings.FormatDBTime(time.Now().UTC()), "wasm:"+pluginID+":%")
	return err
}

func eventPayload(ev *events.Event) map[string]any {
	return map[string]any{
		"seq":         ev.Seq,
		"id":          ev.ID,
		"name":        ev.Name,
		"version":     ev.Version,
		"payload":     ev.Payload,
		"origin_kind": ev.OriginKind,
		"origin_id":   ev.OriginID,
		"chain":       ev.Chain,
		"occurred_at": ev.OccurredAt,
	}
}

func (s *Service) getDomainEvent(ctx context.Context, seq int64) (*events.Event, error) {
	var ev events.Event
	var payload, chain string
	var originID sql.NullString
	err := s.db.SQL.QueryRowContext(ctx,
		`SELECT seq, id, name, version, payload, origin_kind, origin_id, chain, occurred_at FROM domain_event WHERE seq = ?`, seq).
		Scan(&ev.Seq, &ev.ID, &ev.Name, &ev.Version, &payload, &ev.OriginKind, &originID, &chain, &ev.OccurredAt)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(payload), &ev.Payload)
	_ = json.Unmarshal([]byte(chain), &ev.Chain)
	if originID.Valid {
		v := originID.String
		ev.OriginID = &v
	}
	return &ev, nil
}

// ProcessEventsOnce delivers pending domain events to enabled plugin
// consumers. Failed events are retried up to 3 times before entering the dead
// letter table.
func (s *Service) ProcessEventsOnce(ctx context.Context) error {
	plugins, err := s.listPlugins(ctx)
	if err != nil {
		return err
	}
	for _, p := range plugins {
		if !p.Enabled || p.State != StateActive || p.ActiveVersion == nil {
			continue
		}
		v, err := s.getVersion(ctx, p.ID, *p.ActiveVersion)
		if err != nil || v == nil || v.Manifest.Permissions.Push == nil {
			continue
		}
		declared := v.Manifest.Permissions.Push.Events
		if len(declared) == 0 {
			continue
		}
		cid := consumerID(p.ID)
		consumer, err := s.events.GetConsumer(ctx, cid)
		if err != nil {
			continue
		}
		if consumer == nil {
			if err := s.events.RegisterConsumer(ctx, cid, "", declared); err != nil {
				continue
			}
			consumer, _ = s.events.GetConsumer(ctx, cid)
			if consumer == nil {
				continue
			}
		}
		names := consumer.EventNames
		if len(names) == 0 {
			names = declared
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
			continue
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
			payload, _ := json.Marshal(map[string]any{"type": "event", "event": eventPayload(ev)})
			var lastErr error
			attempts := 0
			for attempt := 1; attempt <= 3; attempt++ {
				attempts = attempt
				if _, lastErr = s.Invoke(ctx, p.ID, payload, true); lastErr == nil {
					break
				}
			}
			if lastErr == nil {
				_ = s.events.AdvanceCursor(ctx, cid, ev.Seq)
				continue
			}
			now := settings.FormatDBTime(time.Now().UTC())
			_, _ = s.db.SQL.ExecContext(ctx,
				`INSERT INTO wasm_plugin_dead_letter (plugin_id, event_seq, event_id, event_name, error, attempts, created_at)
				 VALUES (?,?,?,?,?,?,?)`,
				p.ID, ev.Seq, ev.ID, ev.Name, truncate(lastErr.Error(), 1000), attempts, now)
			_ = s.events.AdvanceCursor(ctx, cid, ev.Seq)
		}
	}
	if err := s.processBuiltinEvents(ctx); err != nil {
		return err
	}
	return nil
}

// RunDueSchedules executes due plugin scheduled tasks and records task_run
// rows using the existing scheduler tables.
func (s *Service) RunDueSchedules(ctx context.Context, now time.Time) error {
	now = now.UTC()
	nowStr := settings.FormatDBTime(now)
	rows, err := s.db.SQL.QueryContext(ctx,
		`SELECT task_key, cron_expr FROM scheduled_task
		 WHERE (task_key LIKE 'wasm:%' OR task_key IN ('strm-prefetch:backfill','strm-prefetch:item'))
		   AND enabled = 1
		   AND (
		     (next_run_at IS NOT NULL AND next_run_at <= ?)
		     OR (next_run_at IS NULL AND task_key <> 'strm-prefetch:backfill')
		   )
		 ORDER BY task_key`, nowStr)
	if err != nil {
		return err
	}
	type dueTask struct{ key, cron string }
	var due []dueTask
	for rows.Next() {
		var key string
		var expr sql.NullString
		if err := rows.Scan(&key, &expr); err != nil {
			continue
		}
		due = append(due, dueTask{key: key, cron: expr.String})
	}
	_ = rows.Close()
	for _, task := range due {
		if task.key == strmBackfillTaskKey {
			_ = s.runStrmBackfillTask(ctx, task.key)
			continue
		}
		if task.key == "strm-prefetch:item" {
			s.finishLegacyStrmItemTask(ctx, task.key, now)
			continue
		}
		rest := strings.TrimPrefix(task.key, "wasm:")
		idx := strings.Index(rest, ":")
		if idx <= 0 {
			continue
		}
		pluginID := rest[:idx]
		p, err := s.getPlugin(ctx, pluginID)
		if err != nil || p == nil || !p.Enabled || p.State != StateActive {
			_, _ = s.db.SQL.ExecContext(ctx, `UPDATE scheduled_task SET enabled = 0, updated_at = ? WHERE task_key = ?`, nowStr, task.key)
			continue
		}
		payload, _ := json.Marshal(map[string]any{"type": "schedule", "task_key": task.key, "cron": task.cron})
		started := time.Now().UTC()
		res, err := s.db.SQL.ExecContext(ctx,
			`INSERT INTO task_run (task_key, status, started_at, finished_at, duration_ms, error, error_key, error_params)
			 VALUES (?, 'running', ?, NULL, NULL, NULL, NULL, '{}')`, task.key, settings.FormatDBTime(started))
		var runID int64
		if err == nil {
			runID, _ = res.LastInsertId()
		}
		runErr := error(nil)
		if runID != 0 {
			_, runErr = s.Invoke(ctx, pluginID, payload, true)
		} else {
			runErr = err
		}
		finished := time.Now().UTC()
		dur := finished.Sub(started).Milliseconds()
		status := "succeeded"
		var errMsg any
		if runErr != nil {
			status = "failed"
			errMsg = truncate(runErr.Error(), 1000)
		}
		if runID != 0 {
			_, _ = s.db.SQL.ExecContext(ctx,
				`UPDATE task_run SET status = ?, finished_at = ?, duration_ms = ?, error = ? WHERE id = ?`,
				status, settings.FormatDBTime(finished), dur, errMsg, runID)
		}
		var next any
		if sched, perr := cron.ParseStandard(task.cron); perr == nil {
			next = settings.FormatDBTime(sched.Next(now))
		}
		_, _ = s.db.SQL.ExecContext(ctx,
			`UPDATE scheduled_task SET last_run_at = ?, next_run_at = ?, updated_at = ? WHERE task_key = ?`,
			settings.FormatDBTime(finished), next, nowStr, task.key)
	}
	return nil
}
