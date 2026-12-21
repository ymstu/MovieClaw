package jobs

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/db"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"), 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return NewStore(d)
}

func waitStatus(t *testing.T, s *Store, id string, want Status) *Job {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		j, err := s.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if j != nil && j.Status == want {
			return j
		}
		time.Sleep(10 * time.Millisecond)
	}
	j, _ := s.Get(context.Background(), id)
	t.Fatalf("job %s did not reach %s (got %+v)", id, want, j)
	return nil
}

func TestCreateDedupeSecretAndEvents(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if _, _, err := s.Create(ctx, CreateArgs{JobType: "x", InputData: map[string]any{"api_key": "v"}}); err == nil {
		t.Fatal("expected secret rejection")
	}
	key := "dedupe"
	j, created, err := s.Create(ctx, CreateArgs{JobType: "x", DedupeKey: &key, ConflictPolicy: "return_existing"})
	if err != nil || !created {
		t.Fatalf("create %v %v", created, err)
	}
	again, created, err := s.Create(ctx, CreateArgs{JobType: "x", DedupeKey: &key})
	if err != nil || created || again.ID != j.ID {
		t.Fatalf("dedupe again=%v id=%s err=%v", created, again.ID, err)
	}
	if _, _, err := s.Create(ctx, CreateArgs{JobType: "x", DedupeKey: &key, ConflictPolicy: "reject"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("reject err=%v", err)
	}
	if _, created, err := s.Create(ctx, CreateArgs{JobType: "x", DedupeKey: &key, ConflictPolicy: "queue"}); err == nil || created {
		t.Fatalf("queue should hit active dedupe constraint: created=%v err=%v", created, err)
	}
	if j.MaxAttempts != 3 {
		t.Fatalf("default max attempts=%d", j.MaxAttempts)
	}
	evs, err := s.Events(ctx, j.ID, 0, 100)
	if err != nil || len(evs) != 1 || evs[0].EventType != "created" {
		t.Fatalf("events=%+v err=%v", evs, err)
	}
}

func TestDispatcherSuccessProgressAndView(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	d := NewDispatcher(s, 2)
	done := make(chan struct{})
	var gotInput map[string]any
	RegisterHandler(HandlerDef{JobType: "test.ok", Title: "测试成功", Handler: func(c *Context, input map[string]any) (map[string]any, error) {
		gotInput = input
		cur, tot := 1, 2
		if err := c.UpdateProgress(ctx, ProgressUpdate{Mode: "determinate", Phase: "work", MessageKey: "activity.jobs.queued", Current: &cur, Total: &tot}); err != nil {
			return nil, err
		}
		close(done)
		return map[string]any{"count": 2}, nil
	}})
	d.Start(ctx)
	t.Cleanup(func() { d.Close(context.Background()) })
	j, _, err := s.Create(ctx, CreateArgs{JobType: "test.ok", InputData: map[string]any{"path": "/x"}})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, j.ID, Succeeded)
	<-done
	if gotInput["path"] != "/x" {
		t.Fatalf("input=%v", gotInput)
	}
	final, _ := s.Get(ctx, j.ID)
	if final.Result["count"].(float64) != 2 {
		t.Fatalf("result=%v", final.Result)
	}
	view, err := s.ViewForJob(ctx, final)
	if err != nil {
		t.Fatal(err)
	}
	if view.JobTypeLabel == nil || *view.JobTypeLabel != "测试成功" {
		t.Fatalf("label=%v", view.JobTypeLabel)
	}
	evs, _ := s.Events(ctx, j.ID, 0, 100)
	hasProgress := false
	for _, e := range evs {
		if e.EventType == "progress" {
			hasProgress = true
		}
	}
	if !hasProgress || len(evs) < 4 || evs[len(evs)-1].EventType != "succeeded" {
		t.Fatalf("events=%+v", evs)
	}
}

func TestDispatcherCancelBlockedRetryAndRecovery(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	d := NewDispatcher(s, 2)

	started := make(chan struct{})
	RegisterHandler(HandlerDef{JobType: "test.cancel", Handler: func(c *Context, input map[string]any) (map[string]any, error) {
		close(started)
		for {
			if err := c.RaiseIfCancelled(ctx); err != nil {
				return nil, err
			}
			time.Sleep(5 * time.Millisecond)
		}
	}})
	RegisterHandler(HandlerDef{JobType: "test.blocked", Handler: func(c *Context, input map[string]any) (map[string]any, error) {
		return nil, &ControlError{Kind: "blocked", Code: "NEED_SETUP", MessageKey: "activity.jobs.queued"}
	}})
	RegisterHandler(HandlerDef{JobType: "test.retry", Handler: func(c *Context, input map[string]any) (map[string]any, error) {
		return nil, &ControlError{Kind: "retry", Code: "TEMP", Message: "temporary", DelaySeconds: 1}
	}})
	RegisterHandler(HandlerDef{JobType: "test.unknowndef", DefinitionVersions: []int{2}, Handler: func(c *Context, input map[string]any) (map[string]any, error) {
		return map[string]any{}, nil
	}})
	d.Start(ctx)
	t.Cleanup(func() { d.Close(context.Background()) })

	j, _, _ := s.Create(ctx, CreateArgs{JobType: "test.cancel"})
	<-started
	cancelled, changed, err := s.RequestCancel(ctx, j.ID, "admin", "")
	if err != nil || !changed || cancelled.Status != Cancelling {
		t.Fatalf("cancel status=%v changed=%v err=%v", cancelled.Status, changed, err)
	}
	final := waitStatus(t, s, j.ID, Cancelled)
	if final.FinishedAt == nil || final.RetentionUntil == nil {
		t.Fatalf("cancel final=%+v", final)
	}

	blocked, _, _ := s.Create(ctx, CreateArgs{JobType: "test.blocked"})
	finalBlocked := waitStatus(t, s, blocked.ID, Blocked)
	if finalBlocked.Error["code"] != "NEED_SETUP" {
		t.Fatalf("blocked error=%v", finalBlocked.Error)
	}
	requeued, created, err := s.Retry(ctx, finalBlocked, "admin", "admin", "web")
	if err != nil || created || requeued.ID != blocked.ID || requeued.Status != Queued {
		t.Fatalf("blocked retry created=%v job=%+v err=%v", created, requeued, err)
	}

	retryJob, _, _ := s.Create(ctx, CreateArgs{JobType: "test.retry", MaxAttempts: 1})
	finalRetry := waitStatus(t, s, retryJob.ID, Failed)
	if finalRetry.Error["code"] != "JOB_RETRY_EXHAUSTED" {
		t.Fatalf("retry error=%v", finalRetry.Error)
	}

	defJob, _, _ := s.Create(ctx, CreateArgs{JobType: "test.unknowndef"})
	finalDef := waitStatus(t, s, defJob.ID, Failed)
	if finalDef.Error["code"] != "JOB_DEFINITION_UNSUPPORTED" {
		t.Fatalf("def error=%v", finalDef.Error)
	}
}

func TestRecoveryDismissRetryAndPurge(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	now := time.Now().UTC()
	expired := settings.FormatDBTime(now.Add(-time.Minute))
	j, _, err := s.Create(ctx, CreateArgs{JobType: "test.recover"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.SQL.Exec(`UPDATE job SET status='running', attempt=1, lease_owner='w:1', lease_expires_at=?, started_at=? WHERE id=?`, expired, expired, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.SQL.Exec(`INSERT INTO job_lock (lock_key, job_id, lease_expires_at) VALUES ('library:1', ?, ?)`, j.ID, expired); err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(s, 1)
	if err := d.RecoverExpired(ctx); err != nil {
		t.Fatal(err)
	}
	rec, _ := s.Get(ctx, j.ID)
	if rec.Status != Queued || rec.Attempt != 0 || rec.LeaseOwner != nil {
		t.Fatalf("recovered=%+v", rec)
	}
	var locks int
	_ = s.DB.SQL.QueryRow(`SELECT COUNT(*) FROM job_lock WHERE job_id=?`, j.ID).Scan(&locks)
	if locks != 0 {
		t.Fatalf("locks=%d", locks)
	}
	evs, _ := s.Events(ctx, j.ID, 0, 10)
	if evs[len(evs)-1].EventType != "recovered" {
		t.Fatalf("events=%+v", evs)
	}

	// Failure terminal -> dismiss -> undismiss -> purge expired.
	failed, _, _ := s.Create(ctx, CreateArgs{JobType: "x"})
	_, _ = s.DB.SQL.Exec(`UPDATE job SET status='failed', retention_until=NULL WHERE id=?`, failed.ID)
	// Dismiss requires failed.
	dismissed, changed, err := s.Dismiss(ctx, failed.ID, "admin")
	if err != nil || !changed || dismissed.DismissedAt == nil {
		t.Fatalf("dismiss changed=%v err=%v", changed, err)
	}
	again, changed, _ := s.Dismiss(ctx, failed.ID, "admin")
	if changed || again.DismissedAt == nil {
		t.Fatal("dismiss should be idempotent")
	}
	_, changed, err = s.Undismiss(ctx, failed.ID)
	if err != nil || !changed {
		t.Fatalf("undismiss %v %v", changed, err)
	}
	child, _, _ := s.Create(ctx, CreateArgs{JobType: "x", RetryOfJobID: &failed.ID})
	old := settings.FormatDBTime(now.Add(-time.Hour))
	_, _ = s.DB.SQL.Exec(`UPDATE job SET status='failed', retention_until=? WHERE id IN (?,?)`, old, failed.ID, failed.ID)
	_, _ = s.DB.SQL.Exec(`UPDATE job SET retention_until=? WHERE id=?`, old, child.ID)
	n, err := s.PurgeExpired(ctx)
	if err != nil || n != 1 {
		t.Fatalf("purge n=%d err=%v", n, err)
	}
	c, _ := s.Get(ctx, child.ID)
	if c != nil && c.RetryOfJobID != nil {
		t.Fatalf("child still references purged job: %v", *c.RetryOfJobID)
	}
}

func TestDismissRequiresFailedAndHubNotifies(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	hub := NewHub()
	var mu sync.Mutex
	count := 0
	s.OnChange = func() { mu.Lock(); count++; mu.Unlock(); hub.Notify() }
	ch := hub.Subscribe()
	defer hub.Unsubscribe(ch)
	j, _, _ := s.Create(ctx, CreateArgs{JobType: "x"})
	if _, _, err := s.Dismiss(ctx, j.ID, "admin"); err == nil {
		t.Fatal("dismiss non-failed should fail")
	}
	select {
	case <-ch:
	default:
		t.Fatal("expected hub notification")
	}
	mu.Lock()
	defer mu.Unlock()
	if count == 0 {
		t.Fatal("OnChange not called")
	}
}

func TestDispatcherHeartbeatRenewsLeaseAndDetectsLeaseLoss(t *testing.T) {
	oldHB, oldLease := heartbeatInterval, leaseDuration
	heartbeatInterval = 20 * time.Millisecond
	leaseDuration = 200 * time.Millisecond
	t.Cleanup(func() {
		heartbeatInterval = oldHB
		leaseDuration = oldLease
	})

	ctx := context.Background()
	s := newTestStore(t)
	started := make(chan struct{})
	lost := make(chan struct{})
	renewed := make(chan struct{})
	hold := make(chan struct{})
	RegisterHandler(HandlerDef{JobType: "test.heartbeat", Handler: func(hc *Context, input map[string]any) (map[string]any, error) {
		close(started)
		// Wait for the first heartbeat renewal.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			j, err := s.Get(ctx, hc.JobID)
			if err == nil && j != nil && j.HeartbeatAt != nil && j.LeaseExpiresAt != nil {
				if expires, err := settings.ParseDBTime(*j.LeaseExpiresAt); err == nil && expires.After(time.Now().Add(150*time.Millisecond)) {
					close(renewed)
					break
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		<-hold
		for time.Now().Before(time.Now().Add(2 * time.Second)) {
			if hc.CancelRequested(ctx) {
				close(lost)
				return nil, ErrCancelled
			}
			time.Sleep(10 * time.Millisecond)
		}
		return map[string]any{}, nil
	}})

	j, _, err := s.Create(ctx, CreateArgs{JobType: "test.heartbeat"})
	if err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(s, 1)
	d.Start(ctx)
	defer d.Close(ctx)

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not start")
	}
	select {
	case <-renewed:
	case <-time.After(3 * time.Second):
		t.Fatal("heartbeat did not renew lease")
	}
	// Simulate another worker stealing the lease.
	owner := "intruder:lease"
	if _, err := s.DB.SQL.Exec(`UPDATE job SET lease_owner = ? WHERE id = ?`, owner, j.ID); err != nil {
		t.Fatal(err)
	}
	close(hold)
	select {
	case <-lost:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not observe lease loss")
	}
	deadline := time.Now().Add(3 * time.Second)
	for d.ActiveWorkers() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	rec, err := s.Get(ctx, j.ID)
	if err != nil || rec == nil {
		t.Fatalf("get job err=%v", err)
	}
	if rec.LeaseOwner == nil || *rec.LeaseOwner != owner {
		t.Fatalf("lease ownership overwritten after loss: %+v", rec.LeaseOwner)
	}
	if rec.Status == Succeeded || rec.Status == Failed || rec.Status == Cancelled {
		t.Fatalf("lost lease must not finalize job, status=%s", rec.Status)
	}
}
