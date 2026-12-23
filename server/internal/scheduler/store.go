package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/db"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

type ScheduledTask struct {
	Key             string
	Enabled         bool
	TriggerType     TriggerType
	IntervalSeconds *int
	CronExpr        *string
	LastRunAt       *string
	NextRunAt       *string
}

type Store struct{ DB *db.DB }

func NewStore(database *db.DB) *Store { return &Store{DB: database} }

func (s *Store) SyncRegistry(ctx context.Context) error {
	now := settings.FormatDBTime(time.Now().UTC())
	for _, def := range Iter() {
		var exists int
		err := s.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM scheduled_task WHERE task_key = ?", def.Key).Scan(&exists)
		if err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		var interval any
		var cronExpr any
		if def.DefaultTriggerType == Interval {
			interval = def.DefaultIntervalSeconds
		} else {
			cronExpr = def.DefaultCron
		}
		_, err = s.DB.SQL.ExecContext(ctx, "INSERT INTO scheduled_task (created_at, updated_at, task_key, enabled, trigger_type, interval_seconds, cron_expr, last_run_at, next_run_at) VALUES (?,?,?,?,?,?,?,NULL,NULL)", now, now, def.Key, def.DefaultEnabled, string(def.DefaultTriggerType), interval, cronExpr)
		if err != nil {
			return err
		}
	}
	return nil
}

const taskColumns = "task_key, enabled, trigger_type, interval_seconds, cron_expr, last_run_at, next_run_at"

func scanTask(row interface{ Scan(...any) error }) (*ScheduledTask, error) {
	var t ScheduledTask
	var trig string
	var interval sql.NullInt64
	var cronExpr, last, next sql.NullString
	err := row.Scan(&t.Key, &t.Enabled, &trig, &interval, &cronExpr, &last, &next)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.TriggerType = TriggerType(trig)
	if interval.Valid {
		v := int(interval.Int64)
		t.IntervalSeconds = &v
	}
	if cronExpr.Valid {
		v := cronExpr.String
		t.CronExpr = &v
	}
	if last.Valid {
		v := last.String
		t.LastRunAt = &v
	}
	if next.Valid {
		v := next.String
		t.NextRunAt = &v
	}
	return &t, nil
}

func (s *Store) GetByKey(ctx context.Context, key string) (*ScheduledTask, error) {
	return scanTask(s.DB.SQL.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM scheduled_task WHERE task_key = ?", key))
}

func (s *Store) ListAll(ctx context.Context) ([]*ScheduledTask, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, "SELECT "+taskColumns+" FROM scheduled_task ORDER BY task_key")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*ScheduledTask
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		if t != nil {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

func (s *Store) UpdateSchedule(ctx context.Context, key string, enabled bool, trig TriggerType, interval *int, cronExpr *string) (*ScheduledTask, error) {
	now := settings.FormatDBTime(time.Now().UTC())
	var iv any
	var ce any
	if interval != nil {
		iv = *interval
	}
	if cronExpr != nil {
		ce = *cronExpr
	}
	_, err := s.DB.SQL.ExecContext(ctx, "UPDATE scheduled_task SET enabled = ?, trigger_type = ?, interval_seconds = ?, cron_expr = ?, updated_at = ? WHERE task_key = ?", enabled, string(trig), iv, ce, now, key)
	if err != nil {
		return nil, err
	}
	return s.GetByKey(ctx, key)
}

func (s *Store) UpdateNextRun(ctx context.Context, key string, next *string) error {
	now := settings.FormatDBTime(time.Now().UTC())
	var v any
	if next != nil {
		v = *next
	}
	_, err := s.DB.SQL.ExecContext(ctx, "UPDATE scheduled_task SET next_run_at = ?, updated_at = ? WHERE task_key = ?", v, now, key)
	return err
}

func (s *Store) MarkRun(ctx context.Context, key string, last time.Time) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, "UPDATE scheduled_task SET last_run_at = ?, updated_at = ? WHERE task_key = ?", settings.FormatDBTime(last), now, key)
	return err
}

type TaskRun struct {
	ID          int64
	TaskKey     string
	Status      string
	StartedAt   string
	FinishedAt  *string
	DurationMS  *int64
	Error       *string
	ErrorKey    *string
	ErrorParams map[string]any
}

func (s *Store) StartRun(ctx context.Context, key string, started time.Time) (int64, error) {
	res, err := s.DB.SQL.ExecContext(ctx, "INSERT INTO task_run (task_key, status, started_at, finished_at, duration_ms, error, error_key, error_params) VALUES (?, 'running', ?, NULL, NULL, NULL, NULL, '{}')", key, settings.FormatDBTime(started))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) FinishRun(ctx context.Context, id int64, status string, finished time.Time, durationMS int64, errMsg, errKey *string) error {
	now := settings.FormatDBTime(finished)
	var em, ek any
	if errMsg != nil {
		em = *errMsg
	}
	if errKey != nil {
		ek = *errKey
	}
	_, err := s.DB.SQL.ExecContext(ctx, "UPDATE task_run SET status = ?, finished_at = ?, duration_ms = ?, error = ?, error_key = ? WHERE id = ?", status, now, durationMS, em, ek, id)
	return err
}

func (s *Store) ReapOrphanRuns(ctx context.Context) (int64, error) {
	res, err := s.DB.SQL.ExecContext(ctx, "UPDATE task_run SET status = 'failed', finished_at = ?, error = ? WHERE status = 'running'", settings.FormatDBTime(time.Now().UTC()), "interrupted by restart")
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) CleanupRuns(ctx context.Context, olderThan time.Time) (int64, error) {
	res, err := s.DB.SQL.ExecContext(ctx, "DELETE FROM task_run WHERE started_at < ?", settings.FormatDBTime(olderThan))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
