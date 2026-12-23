package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
)

func (a *App) registerJobRoutes(r chi.Router) {
	r.Get("/api/v1/jobs", a.handleJobsList)
	r.Post("/api/v1/jobs/dismiss-all", a.handleJobsDismissAll)
	r.Get("/api/v1/jobs/health", a.handleJobsHealth)
	r.Get("/api/v1/jobs/stream", a.handleJobsStream)
	r.Get("/api/v1/jobs/{job_id}", a.handleJobShow)
	r.Post("/api/v1/jobs/{job_id}/cancel", a.handleJobCancel)
	r.Post("/api/v1/jobs/{job_id}/retry", a.handleJobRetry)
	r.Post("/api/v1/jobs/{job_id}/dismiss", a.handleJobDismiss)
	r.Post("/api/v1/jobs/{job_id}/undismiss", a.handleJobUndismiss)
	r.Get("/api/v1/jobs/{job_id}/events", a.handleJobEvents)
	r.Get("/api/v1/jobs/{job_id}/wait", a.handleJobWait)
}

func jobNotFound() error { return apperr.NotFound("errors.jobs.missing", nil) }

func (a *App) jobView(ctx context.Context, j *jobs.Job) (jobs.JobView, error) {
	return a.Jobs.ViewForJob(ctx, j)
}

func (a *App) handleJobsList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	q := jobs.ListQuery{
		JobType:      r.URL.Query().Get("job_type"),
		ResourceType: r.URL.Query().Get("resource_type"),
		ResourceID:   r.URL.Query().Get("resource_id"),
	}
	if raw := r.URL.Query().Get("status"); raw != "" {
		for _, tok := range strings.Split(raw, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" {
				continue
			}
			if !jobs.Status(tok).Valid() {
				allowed := strings.Join(strings.Split(jobs.AllStatuses, ","), "、")
				writeAppError(w, r, locale, apperr.BadRequest("errors.jobs.statusInvalid", map[string]any{"values": allowed}))
				return
			}
			q.Statuses = append(q.Statuses, tok)
		}
	}
	switch strings.ToLower(r.URL.Query().Get("active_only")) {
	case "", "false", "0", "no":
	case "true", "1", "yes":
		q.ActiveOnly = true
	default:
		validationError(w, r, locale, []map[string]any{detail("bool_parsing", []string{"query", "active_only"}, "Input should be a valid boolean", r.URL.Query().Get("active_only"))})
		return
	}
	q.Limit = 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 200 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "limit"}, "Input should be greater than or equal to 1 and less than or equal to 200", raw)})
			return
		}
		q.Limit = n
	}
	rows, err := a.Jobs.List(ctx, q)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views, err := a.Jobs.ViewForJobs(ctx, rows)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"items": views}, "success")
}

func (a *App) handleJobsHealth(w http.ResponseWriter, r *http.Request) {
	data, err := a.Dispatcher.Health(r.Context())
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return
	}
	writeOK(w, data, "success")
}

var (
	sseHeartbeatInterval = 30 * time.Second
	sseMaxDuration       = time.Hour
)

func (a *App) handleJobsStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAppError(w, r, locale, errors.New("streaming unsupported"))
		return
	}
	cursor := int64(0)
	resume := false
	if r.URL.Query().Has("after") {
		n, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		if err != nil || n < 0 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "after"}, "Input should be greater than or equal to 0", r.URL.Query().Get("after"))})
			return
		}
		cursor = n
		resume = true
	}
	if last := strings.TrimSpace(r.Header.Get("Last-Event-ID")); last != "" {
		if n, err := strconv.ParseInt(last, 10, 64); err == nil && n >= 0 {
			if n > cursor {
				cursor = n
			}
			resume = true
		}
	}
	if !resume {
		latest, err := a.Jobs.LatestEventID(ctx)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		cursor = latest
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if !resume {
		_, _ = w.Write([]byte("event: ready\ndata: " + strconv.FormatInt(cursor, 10) + "\n\n"))
		flusher.Flush()
	}
	sub := a.JobHub.Subscribe()
	defer a.JobHub.Unsubscribe(sub)
	timer := time.NewTicker(sseHeartbeatInterval)
	defer timer.Stop()
	deadline := time.Now().Add(sseMaxDuration)
	for {
		if ctx.Err() != nil || time.Now().After(deadline) {
			return
		}
		evs, err := a.Jobs.Events(ctx, "", cursor, 200)
		if err != nil {
			return
		}
		if len(evs) > 0 {
			for _, ev := range evs {
				cursor = ev.ID
				payload := map[string]any{
					"id":         ev.ID,
					"job_id":     ev.JobID,
					"revision":   ev.Revision,
					"event_type": ev.EventType,
					"payload":    ev.Payload,
					"created_at": formatAPIRaw(ev.CreatedAt),
				}
				raw, err := pyjson.Compact(payload)
				if err != nil {
					return
				}
				if _, err := w.Write([]byte("id: " + strconv.FormatInt(ev.ID, 10) + "\nevent: job\ndata: " + string(raw) + "\n\n")); err != nil {
					return
				}
			}
			flusher.Flush()
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if _, err := w.Write([]byte(": heartbeat\n\n")); err != nil {
				return
			}
			flusher.Flush()
		case <-sub:
		}
	}
}

func (a *App) handleJobShow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	j, err := a.Jobs.Get(ctx, chi.URLParam(r, "job_id"))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if j == nil {
		writeAppError(w, r, locale, jobNotFound())
		return
	}
	view, err := a.jobView(ctx, j)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleJobWait(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	afterRev := 0
	if raw := r.URL.Query().Get("after_revision"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "after_revision"}, "Input should be greater than or equal to 0", raw)})
			return
		}
		afterRev = n
	}
	waitSeconds := 25.0
	if raw := r.URL.Query().Get("wait_seconds"); raw != "" {
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil || f < 0.1 || f > 30 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "wait_seconds"}, "Input should be between 0.1 and 30", raw)})
			return
		}
		waitSeconds = f
	}
	jobID := chi.URLParam(r, "job_id")
	deadline := time.Now().Add(time.Duration(waitSeconds * float64(time.Second)))
	sub := a.JobHub.Subscribe()
	defer a.JobHub.Unsubscribe(sub)
	for {
		j, err := a.Jobs.Get(ctx, jobID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if j == nil {
			writeAppError(w, r, locale, jobNotFound())
			return
		}
		if j.Revision > afterRev {
			view, err := a.jobView(ctx, j)
			if err != nil {
				writeAppError(w, r, locale, err)
				return
			}
			writeOK(w, map[string]any{"changed": true, "job": view}, "success")
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			view, err := a.jobView(ctx, j)
			if err != nil {
				writeAppError(w, r, locale, err)
				return
			}
			writeOK(w, map[string]any{"changed": false, "job": view}, "success")
			return
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-sub:
			timer.Stop()
		}
	}
}

func (a *App) handleJobEvents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	jobID := chi.URLParam(r, "job_id")
	j, err := a.Jobs.Get(ctx, jobID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if j == nil {
		writeAppError(w, r, locale, jobNotFound())
		return
	}
	after := int64(0)
	if raw := r.URL.Query().Get("after"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "after"}, "Input should be greater than or equal to 0", raw)})
			return
		}
		after = n
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 500 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "limit"}, "Input should be between 1 and 500", raw)})
			return
		}
		limit = n
	}
	evs, err := a.Jobs.Events(ctx, jobID, after, limit)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	items := make([]map[string]any, 0, len(evs))
	for _, ev := range evs {
		payload := ev.Payload
		if payload == nil {
			payload = map[string]any{}
		}
		items = append(items, map[string]any{
			"id": ev.ID, "job_id": ev.JobID, "revision": ev.Revision,
			"event_type": ev.EventType, "payload": payload, "created_at": formatAPIRaw(ev.CreatedAt),
		})
	}
	writeOK(w, map[string]any{"items": items}, "success")
}

func controlErrToApp(err error) *apperr.Error {
	var ce *jobs.ControlError
	if errors.As(err, &ce) {
		key := ce.MessageKey
		switch ce.Code {
		case "JOB_NOT_DISMISSABLE":
			return apperr.BadRequest("activity.jobs.dismissFailedOnly", nil)
		case "JOB_NOT_RETRYABLE":
			return apperr.BadRequest("activity.jobs.retryFinishedOnly", nil)
		}
		if key != "" {
			return apperr.BadRequest(key, ce.MessageParams)
		}
		return &apperr.Error{Status: 400, Code: "BAD_REQUEST", Message: ce.Message}
	}
	return nil
}

func (a *App) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	jobID := chi.URLParam(r, "job_id")
	j, cancelled, err := a.Jobs.RequestCancel(ctx, jobID, p.Name, "")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if j == nil {
		writeAppError(w, r, locale, jobNotFound())
		return
	}
	view, err := a.jobView(ctx, j)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	msgKey := "activity.jobActions.alreadyFinished"
	if cancelled {
		msgKey = "activity.jobActions.cancelRequested"
	}
	writeOK(w, map[string]any{"cancelled": cancelled, "job": view}, i18n.T(locale, msgKey, nil))
}

func clientOrigin(r *http.Request, p *auth.Principal) string {
	if p.Kind == "agent" {
		return "agent"
	}
	name := strings.ToLower(strings.TrimSpace(r.Header.Get("X-MovieClaw-Client")))
	switch name {
	case "cli", "web", "agent", "scheduler":
		return name
	}
	if p.Device != nil && (p.Device.Kind == "cli" || p.Device.Kind == "manual") {
		return "cli"
	}
	return "web"
}

func (a *App) handleJobRetry(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	jobID := chi.URLParam(r, "job_id")
	source, err := a.Jobs.Get(ctx, jobID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if source == nil {
		writeAppError(w, r, locale, jobNotFound())
		return
	}
	wasBlocked := source.Status == jobs.Blocked
	createdJob, created, err := a.Jobs.Retry(ctx, source, p.Kind, p.Name, clientOrigin(r, p))
	if err != nil {
		if ae := controlErrToApp(err); ae != nil {
			writeAppError(w, r, locale, ae)
			return
		}
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.jobView(ctx, createdJob)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	msgKey := "activity.jobs.conflict"
	if wasBlocked {
		msgKey = "activity.jobActions.resumed"
	} else if created {
		msgKey = "activity.jobActions.requeued"
	}
	writeOK(w, map[string]any{"created": created, "job": view}, i18n.T(locale, msgKey, nil))
}

func (a *App) handleJobDismiss(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	mute := false
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed != "" && trimmed != "null" {
		obj, ok := parseJSONObject(body)
		if !ok {
			validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
			return
		}
		if v, present := obj["mute_source"]; present && v != nil {
			b, ok := v.(bool)
			if !ok {
				validationError(w, r, locale, []map[string]any{detail("bool_type", []string{"body", "mute_source"}, "Input should be a valid boolean", v)})
				return
			}
			mute = b
		}
	}
	_ = mute
	jobID := chi.URLParam(r, "job_id")
	j, dismissed, err := a.Jobs.Dismiss(ctx, jobID, p.Name)
	if err != nil {
		if ae := controlErrToApp(err); ae != nil {
			writeAppError(w, r, locale, ae)
			return
		}
		writeAppError(w, r, locale, err)
		return
	}
	if j == nil {
		writeAppError(w, r, locale, jobNotFound())
		return
	}
	view, err := a.jobView(ctx, j)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	msgKey := "activity.jobActions.alreadyDismissed"
	if dismissed {
		msgKey = "activity.jobActions.dismissed"
	}
	writeOK(w, map[string]any{"dismissed": dismissed, "muted": false, "job": view}, i18n.T(locale, msgKey, nil))
}

func (a *App) handleJobUndismiss(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	jobID := chi.URLParam(r, "job_id")
	j, restored, err := a.Jobs.Undismiss(ctx, jobID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if j == nil {
		writeAppError(w, r, locale, jobNotFound())
		return
	}
	view, err := a.jobView(ctx, j)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	msgKey := "activity.jobActions.notDismissed"
	if restored {
		msgKey = "activity.jobActions.restored"
	}
	writeOK(w, map[string]any{"dismissed": false, "muted": false, "job": view}, i18n.T(locale, msgKey, nil))
}

func (a *App) handleJobsDismissAll(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	jobType := ""
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed != "" && trimmed != "null" {
		obj, ok := parseJSONObject(body)
		if !ok {
			validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
			return
		}
		if v, present := obj["job_type"]; present && v != nil {
			s, ok := v.(string)
			if !ok {
				validationError(w, r, locale, []map[string]any{detail("string_type", []string{"body", "job_type"}, "Input should be a valid string", v)})
				return
			}
			jobType = s
		}
	}
	rows, err := a.Jobs.DismissFailed(ctx, p.Name, jobType)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views, err := a.Jobs.ViewForJobs(ctx, rows)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	msg := i18n.T(locale, "activity.jobActions.dismissNone", nil)
	if len(rows) > 0 {
		msg = i18n.T(locale, "activity.jobActions.dismissAll", map[string]any{"count": len(rows)})
	}
	writeOK(w, map[string]any{"dismissed": len(rows), "jobs": views}, msg)
}

func (a *App) registerJobHandlers() {
	jobs.RegisterHandler(jobs.HandlerDef{
		JobType: "library.scan",
		Handler: func(jctx *jobs.Context, input map[string]any) (map[string]any, error) {
			libID := inputInt64(input, "library_id")
			if libID <= 0 {
				return nil, &jobs.ControlError{Kind: "failed", Code: "LIBRARY_NOT_FOUND", MessageKey: "library.scan.libraryMissingJob"}
			}
			res, err := a.Library.RunScan(jctx.Context(), jctx, libID)
			if err != nil {
				return nil, err
			}
			added := 0
			if v, ok := res["scanned"].(float64); ok {
				added = int(v)
			}
			identified := 0
			if v, ok := res["identified"].(float64); ok {
				identified = int(v)
			}
			errorCount := 0
			if arr, ok := res["errors"].([]any); ok {
				errorCount = len(arr)
			}
			params := map[string]any{"added": added, "identified": identified, "errors": errorCount}
			res["message_key"] = "library.scan.done"
			res["message"] = i18n.T("zh-Hans", "library.scan.done", params)
			res["message_params"] = params
			// Chapters are a playable-content concern: image libraries have none.
			if a.Library.Jobs != nil {
				if meta, err := a.Library.Meta(jctx.Context(), libID); err == nil && meta != nil && meta.ExtractChapterImages && meta.Playable() {
					if _, _, err := a.Library.EnqueueLibraryChapterImagesJob(jctx.Context(), libID, meta.Name, false, "system"); err != nil {
						return nil, err
					}
					if a.Dispatcher != nil {
						a.Dispatcher.Wake()
					}
				}
			}
			return res, nil
		},
	})
	jobs.RegisterHandler(jobs.HandlerDef{
		JobType: "library.organize",
		Handler: func(jctx *jobs.Context, input map[string]any) (map[string]any, error) {
			libID := inputInt64(input, "library_id")
			if libID <= 0 {
				return nil, &jobs.ControlError{Kind: "failed", Code: "LIBRARY_NOT_FOUND", MessageKey: "library.organize.libraryMissing"}
			}
			if a.Library.ActiveScanJobID(jctx.Context(), libID) != "" {
				return nil, &jobs.ControlError{Kind: "retry", Code: "LIBRARY_SCANNING", MessageKey: "library.organize.scanRetry", DelaySeconds: 10}
			}
			plan := library.PlanFromJobInput(input, libID)
			res, err := a.Library.RunOrganize(jctx.Context(), jctx, libID, plan)
			if err != nil {
				return nil, err
			}
			raw, _ := json.Marshal(res)
			out := map[string]any{}
			_ = json.Unmarshal(raw, &out)
			params := map[string]any{"count": res.Renamed, "errors": len(res.Errors)}
			for k, v := range storedFieldsFor("library.organize.completed", params) {
				out[k] = v
			}
			return out, nil
		},
	})
	jobs.RegisterHandler(jobs.HandlerDef{
		JobType: library.ChapterJobType,
		Handler: func(jctx *jobs.Context, input map[string]any) (map[string]any, error) {
			libID := inputInt64(input, "library_id")
			if libID <= 0 {
				return nil, &jobs.ControlError{Kind: "failed", Code: "LIBRARY_NOT_FOUND", MessageKey: "library.chapters.libraryMissing"}
			}
			force, _ := input["force"].(bool)
			return a.Library.RunLibraryChapterImagesJob(jctx.Context(), jctx, libID, force)
		},
	})
	jobs.RegisterHandler(jobs.HandlerDef{
		JobType: library.ItemChapterJobType,
		Handler: func(jctx *jobs.Context, input map[string]any) (map[string]any, error) {
			itemID := inputInt64(input, "media_item_id")
			if itemID <= 0 {
				return nil, &jobs.ControlError{Kind: "failed", Code: "MEDIA_ITEM_NOT_FOUND", MessageKey: "library.chapters.itemMissing"}
			}
			force := true
			if v, ok := input["force"].(bool); ok {
				force = v
			}
			return a.Library.RunItemChapterImagesJob(jctx.Context(), jctx, itemID, force)
		},
	})
	jobs.RegisterHandler(jobs.HandlerDef{
		JobType: "library.duplicate-scan",
		Title:   i18n.T("zh-Hans", "library.duplicateScan.subject", nil),
		Handler: func(jctx *jobs.Context, _ map[string]any) (map[string]any, error) {
			return a.Library.RunDuplicateScanJob(jctx.Context(), jctx)
		},
	})
	jobs.RegisterHandler(jobs.HandlerDef{
		JobType: "library.metadata.refresh",
		Handler: func(jctx *jobs.Context, input map[string]any) (map[string]any, error) {
			ctx := jctx.Context()
			libID := inputInt64(input, "library_id")
			if libID <= 0 {
				return nil, &jobs.ControlError{Kind: "failed", Code: "LIBRARY_NOT_FOUND", MessageKey: "library.scan.libraryMissingJob"}
			}
			if name, ok := a.libraryName(ctx, libID); !ok {
				return nil, &jobs.ControlError{Kind: "failed", Code: "LIBRARY_NOT_FOUND", MessageKey: "library.scan.libraryMissingJob", MessageParams: map[string]any{"name": name}}
			}
			targets, err := a.Library.LibraryRefreshTargets(ctx, libID)
			if err != nil {
				return nil, err
			}
			cancelled := func() bool { return ctx.Err() != nil || jctx.CancelRequested(ctx) }
			failed, err := a.Library.RefreshLibraryMetadata(ctx, cancelled, targets, func(rep library.RefreshReport) {
				if jctx == nil || !jctx.ProgressDue(120*time.Millisecond) {
					return
				}
				details := map[string]any{"failed": rep.Failed}
				if rep.Active {
					details["active_item_id"] = rep.ItemID
					details["active_title"] = rep.Title
					phase := rep.Phase
					if phase == "" {
						phase = "library.scrape.phase.queued"
					}
					details["active_phase"] = phase
				}
				current, total := rep.Done, rep.Total
				key := "library.scrape.progressDone"
				params := map[string]any{"done": rep.Done, "total": rep.Total}
				if rep.Active {
					key = "library.scrape.progressItem"
					params = map[string]any{"title": rep.Title, "phase": i18n.T("zh-Hans", details["active_phase"].(string), nil), "others": 0}
				}
				_ = jctx.UpdateProgress(ctx, jobs.ProgressUpdate{
					Mode: "determinate", Phase: "scraping", MessageKey: key, MessageParams: params,
					Current: &current, Total: &total, Details: details,
				})
			})
			if err != nil {
				return nil, err
			}
			params := map[string]any{"total": len(targets), "failed": failed}
			return map[string]any{
				"total": len(targets), "failed": failed,
				"message_key":    "library.scrape.finished",
				"message":        i18n.T("zh-Hans", "library.scrape.finished", params),
				"message_params": params,
			}, nil
		},
	})
	jobs.RegisterHandler(jobs.HandlerDef{
		JobType: "media.metadata.refresh",
		Handler: func(jctx *jobs.Context, input map[string]any) (map[string]any, error) {
			ctx := jctx.Context()
			itemID := inputInt64(input, "media_item_id")
			if itemID <= 0 {
				return nil, &jobs.ControlError{Kind: "failed", Code: "ITEM_NOT_FOUND", MessageKey: "errors.library.itemMissing"}
			}
			title := ""
			_ = a.DB.SQL.QueryRowContext(ctx, `SELECT title FROM media_item WHERE id = ?`, itemID).Scan(&title)
			ok, err := a.Library.RefreshItemMetadata(ctx, itemID)
			if err != nil {
				params := map[string]any{"title": title}
				return nil, &jobs.ControlError{
					Kind: "failed", Code: "ITEM_REFRESH_FAILED", MessageKey: "library.scrape.itemFailed",
					MessageParams: params,
				}
			}
			if !ok {
				params := map[string]any{"title": title}
				return nil, &jobs.ControlError{
					Kind: "failed", Code: "ITEM_NOT_FOUND", MessageKey: "library.scrape.itemFailed",
					MessageParams: params,
				}
			}
			params := map[string]any{"title": title}
			return map[string]any{
				"media_item_id":  itemID,
				"message_key":    "library.scrape.itemFinished",
				"message":        i18n.T("zh-Hans", "library.scrape.itemFinished", params),
				"message_params": params,
			}, nil
		},
	})
}

func inputInt64(input map[string]any, key string) int64 {
	v, ok := input[key]
	if !ok || v == nil {
		return 0
	}
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int:
		return int64(x)
	case int64:
		return x
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	}
	return 0
}
