package httpapi

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/jobs"
)

func TestJobsHTTPLifecycleAndAuth(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/jobs", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member jobs list status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/jobs/health", "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("health status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/jobs?status=bogus", "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad status code=%d body=%s", rec.Code, rec.Body.String())
	}
	_, _, msgKey := errorFields(t, rec)
	if msgKey != "errors.jobs.statusInvalid" {
		t.Fatalf("message_key=%q", msgKey)
	}

	jobs.RegisterHandler(jobs.HandlerDef{JobType: "test.http.ok", Title: "测试作业", Handler: func(ctx *jobs.Context, input map[string]any) (map[string]any, error) {
		time.Sleep(30 * time.Millisecond)
		return map[string]any{"echo": input["v"]}, nil
	}})
	j, _, err := app.Jobs.Create(context.Background(), jobs.CreateArgs{JobType: "test.http.ok", InputData: map[string]any{"v": "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	wrec := doRequest(t, app, http.MethodGet, "/api/v1/jobs/"+j.ID+"/wait?wait_seconds=5", "", nil, admin...)
	if wrec.Code != http.StatusOK {
		t.Fatalf("wait status=%d body=%s", wrec.Code, wrec.Body.String())
	}
	deadlineRun := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadlineRun) {
		cur, _ := app.Jobs.Get(context.Background(), j.ID)
		if cur != nil && cur.Status == jobs.Succeeded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	srec := doRequest(t, app, http.MethodGet, "/api/v1/jobs/"+j.ID, "", nil, admin...)
	if srec.Code != http.StatusOK {
		t.Fatalf("show status=%d body=%s", srec.Code, srec.Body.String())
	}
	jobData := dataMap(t, srec)
	if jobData["status"] != "succeeded" {
		t.Fatalf("job status=%v", jobData["status"])
	}
	label, _ := jobData["job_type_label"].(string)
	if label != "测试作业" {
		t.Fatalf("label=%q", label)
	}
	er := doRequest(t, app, http.MethodGet, "/api/v1/jobs/"+j.ID+"/events", "", nil, admin...)
	if er.Code != http.StatusOK || len(dataMap(t, er)["items"].([]any)) < 3 {
		t.Fatalf("events status=%d body=%s", er.Code, er.Body.String())
	}
	lr := doRequest(t, app, http.MethodGet, "/api/v1/jobs?status=succeeded,queued&job_type=test.http.ok", "", nil, admin...)
	if lr.Code != http.StatusOK || len(dataMap(t, lr)["items"].([]any)) != 1 {
		t.Fatalf("list status=%d body=%s", lr.Code, lr.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/jobs/nope", "", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("missing status=%d", rec.Code)
	}

	jobs.RegisterHandler(jobs.HandlerDef{JobType: "test.http.fail", Handler: func(ctx *jobs.Context, input map[string]any) (map[string]any, error) {
		return nil, &jobs.ControlError{Kind: "failed", Code: "BOOM", Message: "failed for test"}
	}})
	fj, _, _ := app.Jobs.Create(context.Background(), jobs.CreateArgs{JobType: "test.http.fail"})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := app.Jobs.Get(context.Background(), fj.ID)
		if cur != nil && cur.Status == jobs.Failed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	drec := doRequest(t, app, http.MethodPost, "/api/v1/jobs/"+fj.ID+"/dismiss", `{"mute_source":false}`, nil, admin...)
	if drec.Code != http.StatusOK {
		t.Fatalf("dismiss status=%d body=%s", drec.Code, drec.Body.String())
	}
	ds := dataMap(t, drec)
	if ds["dismissed"] != true || ds["muted"] != false {
		t.Fatalf("dismiss data=%v", ds)
	}
	urec := doRequest(t, app, http.MethodPost, "/api/v1/jobs/"+fj.ID+"/undismiss", "", nil, admin...)
	if urec.Code != http.StatusOK {
		t.Fatalf("undismiss status=%d body=%s", urec.Code, urec.Body.String())
	}
	rrec := doRequest(t, app, http.MethodPost, "/api/v1/jobs/"+fj.ID+"/retry", "", nil, admin...)
	if rrec.Code != http.StatusOK {
		t.Fatalf("retry status=%d body=%s", rrec.Code, rrec.Body.String())
	}
	rs := dataMap(t, rrec)
	if rs["created"] != true {
		t.Fatalf("retry data=%v", rs)
	}
	arec := doRequest(t, app, http.MethodPost, "/api/v1/jobs/dismiss-all", `{}`, nil, admin...)
	if arec.Code != http.StatusOK {
		t.Fatalf("dismiss-all status=%d body=%s", arec.Code, arec.Body.String())
	}
}

func TestScheduledTasksHTTP(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/scheduled-tasks", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member tasks status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/scheduled-tasks", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("tasks status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	items, _ := body["data"].([]any)
	if len(items) == 0 {
		t.Fatalf("no scheduled tasks: %s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scheduled-tasks/nope", `{"enabled":true,"trigger_type":"interval","interval_seconds":60}`, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing task status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scheduled-tasks/cleanup_task_runs", `{"enabled":true,"trigger_type":"interval","interval_seconds":30}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("short interval status=%d body=%s", rec.Code, rec.Body.String())
	}
	_, _, key := errorFields(t, rec)
	if key != "errors.scheduledTasks.intervalMinimum" {
		t.Fatalf("interval key=%q", key)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scheduled-tasks/cleanup_task_runs", `{"enabled":true,"trigger_type":"cron","cron_expr":"bad cron"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad cron status=%d body=%s", rec.Code, rec.Body.String())
	}
	_, _, key = errorFields(t, rec)
	if key != "errors.scheduledTasks.cronInvalid" {
		t.Fatalf("cron key=%q", key)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scheduled-tasks/cleanup_task_runs", `{"enabled":true,"trigger_type":"interval","interval_seconds":120}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["trigger_type"] != "interval" || data["interval_seconds"].(float64) != 120 || data["next_run_at"] == nil {
		t.Fatalf("updated=%v", data)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scheduled-tasks/cleanup_task_runs", `{"enabled":false,"trigger_type":"cron","cron_expr":"0 3 * * *"}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["next_run_at"] != nil {
		t.Fatalf("disable status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestJobsStreamSSE(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	srv := httptest.NewServer(app.Router)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/jobs/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range admin {
		req.AddCookie(c)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("sse status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	lines := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	next := func() string {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("stream closed")
			}
			return l
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for SSE line")
		}
		return ""
	}
	if got := next(); got != "event: ready" {
		t.Fatalf("first line=%q", got)
	}
	if got := next(); !strings.HasPrefix(got, "data: ") {
		t.Fatalf("ready data=%q", got)
	}
	jobs.RegisterHandler(jobs.HandlerDef{JobType: "test.sse", Handler: func(ctx *jobs.Context, input map[string]any) (map[string]any, error) {
		return map[string]any{}, nil
	}})
	j, _, err := app.Jobs.Create(context.Background(), jobs.CreateArgs{JobType: "test.sse"})
	if err != nil {
		t.Fatal(err)
	}
	foundID := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		line := next()
		if strings.HasPrefix(line, "id: ") {
			foundID = true
		}
		if foundID && strings.Contains(line, j.ID) {
			break
		}
	}
	if !foundID {
		t.Fatal("no SSE job event received")
	}
}

func TestJobsStreamSSEAuthResumeAndHeartbeat(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/jobs/stream", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon stream status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/jobs/stream", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member stream status=%d body=%s", rec.Code, rec.Body.String())
	}

	oldInterval, oldMax := sseHeartbeatInterval, sseMaxDuration
	sseHeartbeatInterval = 50 * time.Millisecond
	sseMaxDuration = 300 * time.Millisecond
	t.Cleanup(func() {
		sseHeartbeatInterval = oldInterval
		sseMaxDuration = oldMax
	})

	srv := httptest.NewServer(app.Router)
	defer srv.Close()
	jobs.RegisterHandler(jobs.HandlerDef{JobType: "test.sse.resume", Handler: func(ctx *jobs.Context, input map[string]any) (map[string]any, error) {
		return map[string]any{}, nil
	}})
	first, _, err := app.Jobs.Create(context.Background(), jobs.CreateArgs{JobType: "test.sse.resume"})
	if err != nil {
		t.Fatal(err)
	}
	// Wait for the first job to settle so its events have a stable cursor.
	waitJobDone(t, app, first.ID)
	lastID, err := app.Jobs.LatestEventID(context.Background())
	if err != nil || lastID == 0 {
		t.Fatalf("latest event id=%d err=%v", lastID, err)
	}
	second, _, err := app.Jobs.Create(context.Background(), jobs.CreateArgs{JobType: "test.sse.resume"})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/jobs/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range admin {
		req.AddCookie(c)
	}
	req.Header.Set("Last-Event-ID", strconv.FormatInt(lastID, 10))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("resume status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	sc := bufio.NewScanner(resp.Body)
	gotEventID, gotJob, gotHeartbeat, closed := false, false, false, false
	deadline := time.After(3 * time.Second)
	lines := make(chan string, 64)
	go func() {
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	for !closed {
		select {
		case line, ok := <-lines:
			if !ok {
				closed = true
				break
			}
			if strings.HasPrefix(line, "id: ") && !strings.HasPrefix(line, "id: "+strconv.FormatInt(lastID, 10)) {
				gotEventID = true
			}
			if strings.Contains(line, second.ID) {
				gotJob = true
			}
			if line == ": heartbeat" {
				gotHeartbeat = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for SSE resume/heartbeat/close")
		}
	}
	if !gotEventID || !gotJob {
		t.Fatalf("resume missing events eventID=%v job=%v", gotEventID, gotJob)
	}
	if !gotHeartbeat {
		t.Fatal("no heartbeat emitted")
	}
}
