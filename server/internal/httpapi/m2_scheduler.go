package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/robfig/cron/v3"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/scheduler"
)

const minScheduledInterval = 60

func (a *App) registerSchedulerRoutes(r chi.Router) {
	r.Get("/api/v1/scheduled-tasks", a.handleScheduledTasksList)
	r.Put("/api/v1/scheduled-tasks/{task_key}", a.handleScheduledTaskUpdate)
}

func (a *App) registerSchedulerTasks() {
	scheduler.Register(scheduler.TaskDefinition{
		Key: "cleanup_task_runs", Title: "清理定时任务执行历史",
		TitleKey:           "settings.scheduledTasks.catalog.cleanupTaskRunsTitle",
		Description:        "删除超过保留期的 task_run 历史记录",
		DescriptionKey:     "settings.scheduledTasks.catalog.cleanupTaskRunsDescription",
		DefaultTriggerType: scheduler.Cron,
		DefaultCron:        "30 4 * * *",
		DefaultEnabled:     true,
		Handler: func(ctx context.Context) error {
			_, err := a.Scheduler.Store.CleanupRuns(ctx, time.Now().UTC().Add(-30*24*time.Hour))
			return err
		},
	})
	scheduler.Register(scheduler.TaskDefinition{
		Key: "library_reconcile", Title: "媒体库对账",
		TitleKey:               "settings.scheduledTasks.catalog.libraryReconcileTitle",
		Description:            "定期把媒体库台账与磁盘对齐：新文件增量入账，消失的文件标记 missing",
		DescriptionKey:         "settings.scheduledTasks.catalog.libraryReconcileDescription",
		DefaultTriggerType:     scheduler.Interval,
		DefaultIntervalSeconds: 21600,
		DefaultEnabled:         true,
		Handler: func(ctx context.Context) error {
			return a.reconcileAllLibraries(ctx)
		},
	})
	scheduler.Register(scheduler.TaskDefinition{
		Key: "library_recycle_purge", Title: "回收站到期清理",
		TitleKey:               "settings.scheduledTasks.catalog.libraryRecyclePurgeTitle",
		Description:            "删除超过保留期的待回收文件；待回收期间已消失的行顺带收敛",
		DescriptionKey:         "settings.scheduledTasks.catalog.libraryRecyclePurgeDescription",
		DefaultTriggerType:     scheduler.Interval,
		DefaultIntervalSeconds: 3600,
		DefaultEnabled:         true,
		Handler: func(ctx context.Context) error {
			_, err := a.Library.PurgeDueTrashed(ctx, time.Now().UTC())
			return err
		},
	})
	scheduler.Register(scheduler.TaskDefinition{
		Key: "share_health", Title: "分享链接健康巡检",
		TitleKey:               "settings.scheduledTasks.catalog.shareHealthTitle",
		Description:            "定期检查媒体库的 115 分享链接是否仍然有效，失效链接会被标记出来",
		DescriptionKey:         "settings.scheduledTasks.catalog.shareHealthDescription",
		DefaultTriggerType:     scheduler.Interval,
		DefaultIntervalSeconds: 86400,
		DefaultEnabled:         true,
		Handler: func(ctx context.Context) error {
			return a.runShareHealthCheck(ctx)
		},
	})
}

func (a *App) reconcileAllLibraries(ctx context.Context) error {
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT id FROM library WHERE COALESCE(is_virtual, 0) = 0 ORDER BY sort_order, id")
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, id := range ids {
		active, err := a.activeLibraryJobs(ctx, id)
		if err != nil {
			return err
		}
		if len(active) > 0 {
			continue
		}
		if _, err := a.Library.RunScan(ctx, nil, id); err != nil {
			return err
		}
	}
	return nil
}

func scheduledTaskView(ctx context.Context, locale string, row *scheduler.ScheduledTask, def scheduler.TaskDefinition) map[string]any {
	title := def.Title
	if def.TitleKey != "" {
		title = i18n.T(locale, def.TitleKey, nil)
	}
	desc := def.Description
	if def.DescriptionKey != "" {
		desc = i18n.T(locale, def.DescriptionKey, nil)
	}
	var lastRun, nextRun any
	if row.LastRunAt != nil {
		lastRun = formatAPIRaw(*row.LastRunAt)
	}
	if row.NextRunAt != nil {
		nextRun = formatAPIRaw(*row.NextRunAt)
	}
	return map[string]any{
		"key": row.Key, "title": title, "description": desc,
		"enabled": row.Enabled, "trigger_type": string(row.TriggerType),
		"interval_seconds": row.IntervalSeconds, "cron_expr": row.CronExpr,
		"last_run_at": lastRun, "next_run_at": nextRun,
	}
}

func (a *App) handleScheduledTasksList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	rows, err := a.Scheduler.Store.ListAll(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	type pair struct {
		title string
		view  map[string]any
	}
	var items []pair
	for _, row := range rows {
		def, ok := scheduler.Get(row.Key)
		if !ok {
			continue
		}
		items = append(items, pair{title: def.Title, view: scheduledTaskView(ctx, locale, row, def)})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].title < items[j].title })
	views := make([]map[string]any, 0, len(items))
	for _, it := range items {
		views = append(views, it.view)
	}
	writeOK(w, views, "success")
}

func (a *App) handleScheduledTaskUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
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
	var details []map[string]any
	enabled, hasEnabled := obj["enabled"].(bool)
	if _, present := obj["enabled"]; !present {
		details = append(details, detail("missing", []string{"body", "enabled"}, "Field required", nil))
	} else if !hasEnabled {
		details = append(details, detail("bool_type", []string{"body", "enabled"}, "Input should be a valid boolean", obj["enabled"]))
	}
	trigRaw, present := obj["trigger_type"]
	var trig string
	if !present {
		details = append(details, detail("missing", []string{"body", "trigger_type"}, "Field required", nil))
	} else if s, ok := trigRaw.(string); !ok {
		details = append(details, detail("string_type", []string{"body", "trigger_type"}, "Input should be a valid string", trigRaw))
	} else if s != "interval" && s != "cron" {
		details = append(details, detail("enum", []string{"body", "trigger_type"}, "Input should be 'interval' or 'cron'", s))
	} else {
		trig = s
	}
	var interval *int
	if v, exists := obj["interval_seconds"]; exists && v != nil {
		switch n := v.(type) {
		case json.Number:
			if i, err := n.Int64(); err == nil {
				iv := int(i)
				interval = &iv
			} else {
				details = append(details, detail("int_parsing", []string{"body", "interval_seconds"}, "Input should be a valid integer", v))
			}
		default:
			details = append(details, detail("int_type", []string{"body", "interval_seconds"}, "Input should be a valid integer", v))
		}
	}
	var cronExpr *string
	if v, exists := obj["cron_expr"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", "cron_expr"}, "Input should be a valid string", v))
		} else {
			cronExpr = &s
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	key := chi.URLParam(r, "task_key")
	def, found := scheduler.Get(key)
	if !found {
		writeAppError(w, r, locale, apperr.NotFound("errors.scheduledTasks.missing", nil))
		return
	}
	var finalInterval *int
	var finalCron *string
	if trig == "interval" {
		if interval == nil || *interval < minScheduledInterval {
			writeAppError(w, r, locale, apperr.BadRequest("errors.scheduledTasks.intervalMinimum", map[string]any{"minimum": minScheduledInterval}))
			return
		}
		finalInterval = interval
	} else {
		trimmed := ""
		if cronExpr != nil {
			trimmed = strings.TrimSpace(*cronExpr)
		}
		if trimmed == "" {
			writeAppError(w, r, locale, apperr.BadRequest("errors.scheduledTasks.cronRequired", nil))
			return
		}
		if _, err := cron.ParseStandard(trimmed); err != nil {
			writeAppError(w, r, locale, apperr.BadRequest("errors.scheduledTasks.cronInvalid", map[string]any{"error": err.Error()}))
			return
		}
		finalCron = &trimmed
	}
	row, err := a.Scheduler.Store.UpdateSchedule(ctx, key, enabled, scheduler.TriggerType(trig), finalInterval, finalCron)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.scheduledTasks.missing", nil))
		return
	}
	if _, err := a.Scheduler.Reschedule(ctx, key); err == nil {
		if refreshed, err := a.Scheduler.Store.GetByKey(ctx, key); err == nil && refreshed != nil {
			row = refreshed
		}
	}
	writeOK(w, scheduledTaskView(ctx, locale, row, def), i18n.T(locale, "settings.scheduledTasks.saved", nil))
}

// ensure strconv referenced for future field parsing helpers.
var _ = strconv.Itoa
