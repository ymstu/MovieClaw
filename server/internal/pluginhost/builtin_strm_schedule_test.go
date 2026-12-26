package pluginhost

import (
	"context"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func TestStrmBackfillIdleTaskIsNotDueEveryTick(t *testing.T) {
	ctx := context.Background()
	h := newTestHost(t, nil)
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	if _, err := h.db.SQL.Exec(
		`INSERT INTO scheduled_task (created_at, updated_at, task_key, enabled, trigger_type, interval_seconds, cron_expr, last_run_at, next_run_at)
		 VALUES (?,?,?,1,'interval',1,NULL,NULL,NULL)`,
		nowStr, nowStr, strmBackfillTaskKey,
	); err != nil {
		t.Fatalf("insert scheduled_task: %v", err)
	}
	runCount := func() int {
		t.Helper()
		var n int
		if err := h.db.SQL.QueryRow(`SELECT COUNT(*) FROM task_run WHERE task_key = ?`, strmBackfillTaskKey).Scan(&n); err != nil {
			t.Fatalf("count task_run: %v", err)
		}
		return n
	}

	// Idle (next_run_at NULL) must not be treated as due on every scheduler tick.
	if err := h.svc.RunDueSchedules(ctx, now); err != nil {
		t.Fatalf("run due schedules: %v", err)
	}
	if got := runCount(); got != 0 {
		t.Fatalf("idle strm task ran %d time(s), want 0", got)
	}

	// An explicit wakeup runs once, then returns to idle.
	if _, err := h.db.SQL.Exec(
		`UPDATE scheduled_task SET next_run_at = ? WHERE task_key = ?`,
		nowStr, strmBackfillTaskKey,
	); err != nil {
		t.Fatalf("schedule strm task: %v", err)
	}
	if err := h.svc.RunDueSchedules(ctx, now); err != nil {
		t.Fatalf("run scheduled strm task: %v", err)
	}
	if got := runCount(); got != 1 {
		t.Fatalf("scheduled strm task ran %d time(s), want 1", got)
	}
	var idle int
	if err := h.db.SQL.QueryRow(
		`SELECT COUNT(*) FROM scheduled_task WHERE task_key = ? AND next_run_at IS NULL`,
		strmBackfillTaskKey,
	).Scan(&idle); err != nil || idle != 1 {
		t.Fatalf("strm task should be idle after empty round: idle=%d err=%v", idle, err)
	}
	for i := 1; i <= 3; i++ {
		if err := h.svc.RunDueSchedules(ctx, now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("run idle tick %d: %v", i, err)
		}
	}
	if got := runCount(); got != 1 {
		t.Fatalf("idle strm task kept running: %d runs, want 1", got)
	}

	// A later event wakeup still works.
	next := settings.FormatDBTime(now.Add(4 * time.Second))
	if _, err := h.db.SQL.Exec(
		`UPDATE scheduled_task SET next_run_at = ? WHERE task_key = ?`,
		next, strmBackfillTaskKey,
	); err != nil {
		t.Fatalf("reschedule strm task: %v", err)
	}
	if err := h.svc.RunDueSchedules(ctx, now.Add(5*time.Second)); err != nil {
		t.Fatalf("run rescheduled strm task: %v", err)
	}
	if got := runCount(); got != 2 {
		t.Fatalf("rescheduled strm task ran %d time(s) total, want 2", got)
	}
}
