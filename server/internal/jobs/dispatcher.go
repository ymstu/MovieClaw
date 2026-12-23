package jobs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	LeaseSeconds     = 45
	HeartbeatSeconds = 15
	RecoverySeconds  = 15
	DefaultParallel  = 4
)

// Overridable in tests to exercise lease renewal/loss without real-time waits.
var (
	heartbeatInterval = HeartbeatSeconds * time.Second
	leaseDuration     = LeaseSeconds * time.Second
)

// HandlerFunc executes one job.
type HandlerFunc func(ctx *Context, input map[string]any) (map[string]any, error)

// HandlerDef describes a registered job type.
type HandlerDef struct {
	JobType            string
	Title              string
	MaxParallel        *int
	DefinitionVersions []int
	Handler            HandlerFunc
}

var (
	handlersMu sync.RWMutex
	handlers   = map[string]HandlerDef{}
)

// RegisterHandler installs a job handler in the process-wide registry.
func RegisterHandler(def HandlerDef) {
	if len(def.DefinitionVersions) == 0 {
		def.DefinitionVersions = []int{1}
	}
	handlersMu.Lock()
	handlers[def.JobType] = def
	handlersMu.Unlock()
}

func resolveHandler(jobType string) (HandlerDef, bool) {
	handlersMu.RLock()
	def, ok := handlers[jobType]
	handlersMu.RUnlock()
	return def, ok
}

// JobTypeLabel returns the registered display title for a job type.
func JobTypeLabel(jobType string) *string {
	if def, ok := resolveHandler(jobType); ok && def.Title != "" {
		t := def.Title
		return &t
	}
	return nil
}

func supportsVersion(def HandlerDef, version int) bool {
	for _, v := range def.DefinitionVersions {
		if v == version {
			return true
		}
	}
	return false
}

// ErrCancelled signals a safe-boundary cancellation.
var ErrCancelled = errors.New("job cancelled")

func storedFields(key string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{
		"message":        i18n.T("zh-Hans", key, params),
		"message_key":    key,
		"message_params": params,
	}
}

func (e *ControlError) asError() map[string]any {
	msg := e.Message
	if msg == "" && e.MessageKey != "" {
		msg = i18n.T("zh-Hans", e.MessageKey, e.MessageParams)
	}
	out := map[string]any{
		"code":    e.Code,
		"message": msg,
		"details": e.Details,
		"actions": e.Actions,
	}
	if out["details"] == nil {
		out["details"] = map[string]any{}
	}
	if out["actions"] == nil {
		out["actions"] = []map[string]any{}
	}
	if e.MessageKey != "" {
		params := e.MessageParams
		if params == nil {
			params = map[string]any{}
		}
		out["message_key"] = e.MessageKey
		out["message_params"] = params
	}
	return out
}

// Context is the narrow handler interface.
type Context struct {
	JobID     string
	attempt   int
	store     *Store
	lease     string
	leaseLost chan struct{}
	lostOnce  *sync.Once
	ctx       context.Context
	mu        sync.Mutex
	lastWrite time.Time
}

// Context returns the execution context, which is canceled on graceful
// shutdown so long-running handlers can stop at a safe boundary.
func (c *Context) Context() context.Context {
	if c != nil && c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

func (c *Context) leaseLostNow() bool {
	select {
	case <-c.leaseLost:
		return true
	default:
		return false
	}
}

func (c *Context) markLeaseLost() {
	if c.lostOnce != nil {
		c.lostOnce.Do(func() { close(c.leaseLost) })
	}
}

// ProgressDue throttles high-frequency progress writes.
func (c *Context) ProgressDue(minInterval time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if !c.lastWrite.IsZero() && now.Sub(c.lastWrite) < minInterval {
		return false
	}
	c.lastWrite = now
	return true
}

// ProgressUpdate is a partial progress update.
type ProgressUpdate struct {
	Mode          string
	Phase         string
	Message       string
	MessageKey    string
	MessageParams map[string]any
	Current       *int
	Total         *int
	Percent       *float64
	PhaseIndex    *int
	PhaseCount    *int
	Details       map[string]any
	Usage         map[string]any
}

// UpdateProgress persists progress and appends a progress event.
func (c *Context) UpdateProgress(ctx context.Context, u ProgressUpdate) error {
	progress := map[string]any{
		"mode":  u.Mode,
		"phase": u.Phase,
	}
	if u.MessageKey != "" {
		for k, v := range storedFields(u.MessageKey, u.MessageParams) {
			progress[k] = v
		}
		if u.Message != "" {
			progress["message"] = u.Message
		}
	} else {
		progress["message"] = u.Message
	}
	progress["current"] = u.Current
	progress["total"] = u.Total
	progress["percent"] = u.Percent
	progress["phase_index"] = u.PhaseIndex
	progress["phase_count"] = u.PhaseCount
	if u.Details == nil {
		progress["details"] = map[string]any{}
	} else {
		progress["details"] = u.Details
	}
	tx, err := c.store.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := settings.FormatDBTime(time.Now().UTC())
	q := `UPDATE job SET revision = revision + 1, updated_at = ?, progress = ?`
	args := []any{now, encodeJSON(progress)}
	if u.Usage != nil {
		q += `, usage = ?`
		args = append(args, encodeJSON(u.Usage))
	}
	q += ` WHERE id = ? AND lease_owner = ? AND status NOT IN ('succeeded','failed','cancelled')`
	args = append(args, c.JobID, c.lease)
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var owner sql.NullString
		_ = tx.QueryRowContext(ctx, `SELECT lease_owner FROM job WHERE id = ?`, c.JobID).Scan(&owner)
		if !owner.Valid || owner.String != c.lease {
			c.markLeaseLost()
		}
		return nil
	}
	var rev int
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM job WHERE id = ?`, c.JobID).Scan(&rev); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_event (job_id, revision, event_type, payload, created_at) VALUES (?,?,?,?,?)`,
		c.JobID, rev, "progress", encodeJSON(progress), now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.store.notify()
	return nil
}

// CurrentProgress returns the persisted progress for checkpointed resume.
func (c *Context) CurrentProgress(ctx context.Context) map[string]any {
	var raw string
	var owner sql.NullString
	err := c.store.DB.SQL.QueryRowContext(ctx, `SELECT progress, lease_owner FROM job WHERE id = ?`, c.JobID).Scan(&raw, &owner)
	if err != nil || !owner.Valid || owner.String != c.lease {
		c.markLeaseLost()
		return progressJSON(DefaultProgress("activity.jobs.leaseLost", nil))
	}
	m := decodeMap(raw)
	if m == nil {
		return defaultProgressMap()
	}
	return m
}

// CancelRequested reports whether a cancellation was requested or the lease was lost.
func (c *Context) CancelRequested(ctx context.Context) bool {
	if c.leaseLostNow() {
		return true
	}
	var owner, cancelAt sql.NullString
	err := c.store.DB.SQL.QueryRowContext(ctx, `SELECT lease_owner, cancel_requested_at FROM job WHERE id = ?`, c.JobID).Scan(&owner, &cancelAt)
	if err != nil {
		return true
	}
	return !owner.Valid || owner.String != c.lease || cancelAt.Valid
}

// RaiseIfCancelled returns ErrCancelled when cancellation is pending.
func (c *Context) RaiseIfCancelled(ctx context.Context) error {
	if c.CancelRequested(ctx) {
		return ErrCancelled
	}
	return nil
}

// Dispatcher claims and runs jobs from SQLite.
type Dispatcher struct {
	store       *Store
	Owner       string
	MaxParallel int
	mu          sync.Mutex
	running     map[string]context.CancelFunc
	runningTyp  map[string]string
	wake        chan struct{}
	stop        chan struct{}
	stopped     chan struct{}
	closing     bool
	once        sync.Once
}

func NewDispatcher(store *Store, maxParallel int) *Dispatcher {
	if maxParallel < 1 {
		maxParallel = DefaultParallel
	}
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	return &Dispatcher{
		store:       store,
		Owner:       "worker_" + hex.EncodeToString(buf),
		MaxParallel: maxParallel,
		running:     map[string]context.CancelFunc{},
		runningTyp:  map[string]string{},
		wake:        make(chan struct{}, 1),
		stop:        make(chan struct{}),
		stopped:     make(chan struct{}),
	}
}

// Start recovers expired jobs and starts the scheduling loop.
func (d *Dispatcher) Start(ctx context.Context) {
	d.once.Do(func() {
		_ = d.RecoverExpired(ctx)
		_, _ = d.store.PurgeExpired(ctx)
		go d.loop()
	})
}

func (d *Dispatcher) Wake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *Dispatcher) loop() {
	defer close(d.stopped)
	lastCleanup := time.Now()
	lastRecovery := time.Now()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-d.stop:
			return
		case <-ticker.C:
		case <-d.wake:
		}
		ctx := context.Background()
		if time.Since(lastCleanup) >= time.Hour {
			_, _ = d.store.PurgeExpired(ctx)
			lastCleanup = time.Now()
		}
		if time.Since(lastRecovery) >= RecoverySeconds*time.Second {
			_ = d.RecoverExpired(ctx)
			lastRecovery = time.Now()
		}
		for {
			if d.isClosing() {
				return
			}
			d.mu.Lock()
			full := len(d.running) >= d.MaxParallel
			d.mu.Unlock()
			if full {
				break
			}
			jobID, lease, jobType, ok := d.claimOne(ctx)
			if !ok {
				break
			}
			execCtx, cancel := context.WithCancel(context.Background())
			d.mu.Lock()
			d.running[jobID] = cancel
			d.runningTyp[jobID] = jobType
			d.mu.Unlock()
			go d.execute(execCtx, jobID, lease, jobType)
		}
	}
}

func (d *Dispatcher) isClosing() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closing
}

// Close pauses running jobs back to queued and stops the loop.
func (d *Dispatcher) Close(ctx context.Context) {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return
	}
	d.closing = true
	cancels := make([]context.CancelFunc, 0, len(d.running))
	for _, c := range d.running {
		cancels = append(cancels, c)
	}
	d.mu.Unlock()
	close(d.stop)
	<-d.stopped
	for _, c := range cancels {
		c()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		d.mu.Lock()
		n := len(d.running)
		d.mu.Unlock()
		if n == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Any still-running jobs are paused explicitly.
	d.mu.Lock()
	ids := make([]string, 0, len(d.running))
	for id := range d.running {
		ids = append(ids, id)
	}
	d.mu.Unlock()
	for _, id := range ids {
		d.pauseOrphan(ctx, id)
	}
}

func (d *Dispatcher) pauseOrphan(ctx context.Context, jobID string) {
	var lease sql.NullString
	if err := d.store.DB.SQL.QueryRowContext(ctx, `SELECT lease_owner FROM job WHERE id = ? AND status = 'running'`, jobID).Scan(&lease); err != nil || !lease.Valid {
		return
	}
	if strings.HasPrefix(lease.String, d.Owner+":") {
		d.pauseForShutdown(ctx, jobID, lease.String)
	}
}

func (d *Dispatcher) done(jobID string) {
	d.mu.Lock()
	delete(d.running, jobID)
	delete(d.runningTyp, jobID)
	d.mu.Unlock()
	d.Wake()
}

// ActiveWorkers reports the count of locally executing jobs.
func (d *Dispatcher) ActiveWorkers() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.running)
}

// Health returns the JobWorkerHealthView payload.
func (d *Dispatcher) Health(ctx context.Context) (map[string]any, error) {
	counts, oldest, err := d.store.CountsByStatus(ctx)
	if err != nil {
		return nil, err
	}
	var owner any
	if d != nil {
		owner = d.Owner
	}
	var oldestSeconds any
	if oldest != "" {
		if t, err := settings.ParseDBTime(oldest); err == nil {
			s := int(time.Since(t).Seconds())
			if s < 0 {
				s = 0
			}
			oldestSeconds = s
		}
	}
	running := d != nil && !d.isClosing()
	var ownerVal any
	if owner != nil {
		ownerVal = owner
	}
	return map[string]any{
		"running":               running,
		"owner":                 ownerVal,
		"active_workers":        d.ActiveWorkers(),
		"counts":                counts,
		"oldest_queued_seconds": oldestSeconds,
	}, nil
}

// RecoverExpired requeues running/cancelling jobs whose lease expired.
func (d *Dispatcher) RecoverExpired(ctx context.Context) error {
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	rows, err := d.store.DB.SQL.QueryContext(ctx, `
SELECT `+jobColumns+` FROM job
WHERE status IN ('running','cancelling') AND lease_expires_at IS NOT NULL AND lease_expires_at < ?`, nowStr)
	if err != nil {
		return err
	}
	var candidates []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			_ = rows.Close()
			return err
		}
		if j != nil {
			candidates = append(candidates, j)
		}
	}
	_ = rows.Close()
	recovered := 0
	nowStr = settings.FormatDBTime(time.Now().UTC())
	for _, cand := range candidates {
		progress := cloneMap(cand.Progress)
		progress["mode"] = "waiting"
		progress["phase"] = "resuming"
		for k, v := range storedFields("activity.jobs.resumed", nil) {
			progress[k] = v
		}
		tx, err := d.store.DB.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
UPDATE job SET status = 'queued', available_at = ?, attempt = MAX(0, attempt - 1),
  lease_owner = NULL, lease_expires_at = NULL, progress = ?, updated_at = ?
WHERE id = ? AND status IN ('running','cancelling') AND lease_expires_at IS NOT NULL AND lease_expires_at < ?`,
			nowStr, encodeJSON(progress), nowStr, cand.ID, nowStr)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			_ = tx.Rollback()
			continue
		}
		if err := recordTransition(ctx, tx, cand.ID, "recovered", progress, false); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		recovered++
	}
	_, _ = d.store.DB.SQL.ExecContext(ctx, `DELETE FROM job_lock WHERE lease_expires_at < ?`, nowStr)
	if recovered > 0 {
		d.store.notify()
	}
	return nil
}

func (d *Dispatcher) claimOne(ctx context.Context) (string, string, string, bool) {
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	leaseUntil := settings.FormatDBTime(now.Add(leaseDuration))

	d.mu.Lock()
	runningIDs := make([]string, 0, len(d.running))
	for id := range d.running {
		runningIDs = append(runningIDs, id)
	}
	runningTypeCounts := map[string]int{}
	for _, t := range d.runningTyp {
		runningTypeCounts[t]++
	}
	d.mu.Unlock()
	var saturated []string
	for t, cnt := range runningTypeCounts {
		if def, ok := resolveHandler(t); ok && def.MaxParallel != nil && cnt >= *def.MaxParallel {
			saturated = append(saturated, t)
		}
	}

	tx, err := d.store.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return "", "", "", false
	}
	defer func() { _ = tx.Rollback() }()
	q := `SELECT ` + prefixed("j", jobColumns) + ` FROM job j
WHERE j.status IN ('queued','retry_wait') AND j.available_at <= ?
  AND NOT EXISTS (
    SELECT 1 FROM job_resource r JOIN job_lock l ON l.lock_key = r.resource_type || ':' || r.resource_id
    WHERE r.job_id = j.id AND r.relation = 'target' AND l.lease_expires_at >= ?
  )`
	args := []any{nowStr, nowStr}
	if len(saturated) > 0 {
		q += ` AND j.job_type NOT IN (` + placeholders(len(saturated)) + `)`
		for _, t := range saturated {
			args = append(args, t)
		}
	}
	if len(runningIDs) > 0 {
		q += ` AND j.id NOT IN (` + placeholders(len(runningIDs)) + `)`
		for _, id := range runningIDs {
			args = append(args, id)
		}
	}
	q += ` ORDER BY j.priority DESC, j.created_at ASC LIMIT 10`
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return "", "", "", false
	}
	var candidates []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			_ = rows.Close()
			return "", "", "", false
		}
		if j != nil {
			candidates = append(candidates, j)
		}
	}
	_ = rows.Close()
	_, _ = tx.ExecContext(ctx, `DELETE FROM job_lock WHERE lease_expires_at < ?`, nowStr)
	for _, cand := range candidates {
		rrows, err := tx.QueryContext(ctx, `SELECT resource_type, resource_id FROM job_resource WHERE job_id = ? AND relation = 'target' ORDER BY resource_type, resource_id`, cand.ID)
		if err != nil {
			return "", "", "", false
		}
		lockSet := map[string]bool{}
		for rrows.Next() {
			var rt, rid string
			if rrows.Scan(&rt, &rid) == nil {
				lockSet[rt+":"+rid] = true
			}
		}
		_ = rrows.Close()
		lockKeys := make([]string, 0, len(lockSet))
		for k := range lockSet {
			lockKeys = append(lockKeys, k)
		}
		if len(lockKeys) > 0 {
			var occupied int
			err = tx.QueryRowContext(ctx, `SELECT 1 FROM job_lock WHERE lock_key IN (`+placeholders(len(lockKeys))+`) LIMIT 1`, toAny(lockKeys)...).Scan(&occupied)
			if err == nil {
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return "", "", "", false
			}
		}
		lease := d.Owner + ":" + randomHex(16)
		res, err := tx.ExecContext(ctx, `
UPDATE job SET status = 'running', lease_owner = ?, lease_expires_at = ?, heartbeat_at = ?,
  started_at = COALESCE(started_at, ?), attempt = attempt + 1, updated_at = ?
WHERE id = ? AND status IN ('queued','retry_wait')`,
			lease, leaseUntil, nowStr, nowStr, nowStr, cand.ID)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		blocked := false
		for _, key := range lockKeys {
			if _, err := tx.ExecContext(ctx, `INSERT INTO job_lock (lock_key, job_id, lease_expires_at) VALUES (?,?,?)`, key, cand.ID, leaseUntil); err != nil {
				blocked = true
				break
			}
		}
		if blocked {
			continue
		}
		if err := recordTransition(ctx, tx, cand.ID, "started", map[string]any{"attempt": cand.Attempt + 1, "owner": d.Owner}, false); err != nil {
			continue
		}
		if err := tx.Commit(); err != nil {
			return "", "", "", false
		}
		d.store.notify()
		return cand.ID, lease, cand.JobType, true
	}
	return "", "", "", false
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func placeholders(n int) string {
	return strings.TrimRight(strings.Repeat("?,", n), ",")
}

func toAny(in []string) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

func (d *Dispatcher) execute(execCtx context.Context, jobID, lease, jobType string) {
	defer d.done(jobID)
	hbStop := make(chan struct{})
	leaseLost := make(chan struct{})
	var hbLostOnce sync.Once
	var hbWG sync.WaitGroup
	hbWG.Add(1)
	jobCtx, cancelJob := context.WithCancel(execCtx)
	defer cancelJob()
	go func() {
		defer hbWG.Done()
		d.heartbeat(jobCtx, jobID, lease, hbStop, leaseLost, &hbLostOnce, cancelJob)
	}()
	defer func() {
		close(hbStop)
		hbWG.Wait()
	}()

	job, err := d.store.Get(jobCtx, jobID)
	if err != nil || job == nil {
		return
	}
	input := job.InputData
	hc := &Context{JobID: jobID, attempt: job.Attempt, store: d.store, lease: lease, leaseLost: leaseLost, lostOnce: &hbLostOnce, ctx: jobCtx}
	def, ok := resolveHandler(jobType)
	if !ok {
		blockedErr := &ControlError{
			Kind: "blocked", Code: "JOB_HANDLER_UNAVAILABLE",
			MessageKey: "activity.jobs.handlerUnavailable",
			Actions: []map[string]any{
				{"type": "update_runtime", "label": "检查更新", "label_key": "activity.jobs.update"},
				{"type": "retry_job", "label": "更新后重试", "label_key": "activity.jobs.retryAfterUpdate"},
			},
		}
		d.finishControlled(context.Background(), jobID, lease, Blocked, blockedErr)
		return
	}
	if !supportsVersion(def, job.DefinitionVersion) {
		failErr := &ControlError{Kind: "failed", Code: "JOB_DEFINITION_UNSUPPORTED", MessageKey: "activity.jobs.definitionUnsupported",
			Actions: []map[string]any{{"type": "handoff_agent", "label": "交给 Agent", "label_key": "activity.jobs.agent"}},
			Details: map[string]any{"definition_version": job.DefinitionVersion, "supported_versions": def.DefinitionVersions}}
		d.finishControlled(context.Background(), jobID, lease, Failed, failErr)
		return
	}
	result, err := func() (res map[string]any, retErr error) {
		defer func() {
			if rec := recover(); rec != nil {
				retErr = fmt.Errorf("panic: %v", rec)
			}
		}()
		return def.Handler(hc, input)
	}()
	if leaseLostNow(leaseLost) {
		return
	}
	if err != nil {
		var ce *ControlError
		switch {
		case errors.Is(err, ErrCancelled) || errors.Is(err, context.Canceled):
			// A context canceled by shutdown pauses the job back to the queue;
			// a user cancellation is recorded as cancelled.
			if d.isClosing() || execCtx.Err() != nil {
				d.pauseForShutdown(context.Background(), jobID, lease)
			} else {
				d.finishCancelled(context.Background(), jobID, lease)
			}
		case errors.As(err, &ce):
			switch ce.Kind {
			case "blocked":
				d.finishControlled(context.Background(), jobID, lease, Blocked, ce)
			case "retry":
				d.finishRetry(context.Background(), jobID, lease, ce)
			default:
				d.finishControlled(context.Background(), jobID, lease, Failed, ce)
			}
		default:
			if errors.Is(err, context.Canceled) {
				d.pauseForShutdown(context.Background(), jobID, lease)
			} else {
				d.finishUnexpected(context.Background(), jobID, lease)
			}
		}
		return
	}
	d.finishSuccess(context.Background(), jobID, lease, result)
}

func leaseLostNow(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (d *Dispatcher) heartbeat(ctx context.Context, jobID, lease string, stop <-chan struct{}, lost chan struct{}, lostOnce *sync.Once, cancel context.CancelFunc) {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now().UTC()
			nowStr := settings.FormatDBTime(now)
			leaseStr := settings.FormatDBTime(now.Add(leaseDuration))
			tx, err := d.store.DB.SQL.BeginTx(context.Background(), nil)
			if err != nil {
				continue
			}
			res, err := tx.ExecContext(context.Background(), `UPDATE job SET heartbeat_at = ?, lease_expires_at = ? WHERE id = ? AND lease_owner = ?`, nowStr, leaseStr, jobID, lease)
			if err != nil {
				_ = tx.Rollback()
				continue
			}
			if n, _ := res.RowsAffected(); n == 0 {
				_ = tx.Rollback()
				lostOnce.Do(func() { close(lost) })
				cancel()
				return
			}
			_, _ = tx.ExecContext(context.Background(), `UPDATE job_lock SET lease_expires_at = ? WHERE job_id = ?`, leaseStr, jobID)
			if err := tx.Commit(); err != nil {
				continue
			}
		}
	}
}

func (d *Dispatcher) loadOwnedTx(ctx context.Context, jobID, lease string) (*sql.Tx, *Job, error) {
	tx, err := d.store.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE job SET id = id WHERE id = ?`, jobID); err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM job WHERE id = ?`, jobID))
	if err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	if j == nil || j.LeaseOwner == nil || *j.LeaseOwner != lease {
		_ = tx.Rollback()
		return nil, nil, nil
	}
	return tx, j, nil
}

func releaseJobLocks(ctx context.Context, tx *sql.Tx, jobID string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM job_lock WHERE job_id = ?`, jobID)
	return err
}

func (d *Dispatcher) setCancelled(ctx context.Context, tx *sql.Tx, j *Job) error {
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	retention := settings.FormatDBTime(now.Add(90 * 24 * time.Hour))
	progress := cloneMap(j.Progress)
	progress["mode"] = "paused"
	progress["phase"] = "cancelled"
	for k, v := range storedFields("activity.jobs.cancelledSaved", nil) {
		progress[k] = v
	}
	if _, err := tx.ExecContext(ctx, `UPDATE job SET status = 'cancelled', finished_at = ?, retention_until = ?, progress = ?, updated_at = ? WHERE id = ?`,
		nowStr, retention, encodeJSON(progress), nowStr, j.ID); err != nil {
		return err
	}
	return recordTransition(ctx, tx, j.ID, "cancelled", progress, false)
}

func (d *Dispatcher) finishSuccess(ctx context.Context, jobID, lease string, result map[string]any) {
	tx, j, err := d.loadOwnedTx(ctx, jobID, lease)
	if err != nil || j == nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	if j.CancelRequestedAt != nil {
		if err := d.setCancelled(ctx, tx, j); err != nil {
			return
		}
	} else {
		now := time.Now().UTC()
		nowStr := settings.FormatDBTime(now)
		retention := settings.FormatDBTime(now.Add(30 * 24 * time.Hour))
		if result == nil {
			result = map[string]any{}
		}
		progress := cloneMap(j.Progress)
		progress["mode"] = "determinate"
		progress["phase"] = "completed"
		if msg, ok := result["message"]; ok {
			progress["message"] = msg
			progress["message_key"] = result["message_key"]
			if params, ok := result["message_params"]; ok {
				progress["message_params"] = params
			} else {
				progress["message_params"] = map[string]any{}
			}
		} else {
			for k, v := range storedFields("activity.jobs.completed", nil) {
				progress[k] = v
			}
		}
		progress["percent"] = 100.0
		_, err := tx.ExecContext(ctx, `UPDATE job SET status = 'succeeded', result = ?, error = NULL, finished_at = ?, retention_until = ?, progress = ?, updated_at = ? WHERE id = ?`,
			encodeJSON(result), nowStr, retention, encodeJSON(progress), nowStr, jobID)
		if err != nil {
			return
		}
		if err := recordTransition(ctx, tx, jobID, "succeeded", result, false); err != nil {
			return
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE job SET lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`, jobID); err != nil {
		return
	}
	if err := releaseJobLocks(ctx, tx, jobID); err != nil {
		return
	}
	if tx.Commit() == nil {
		d.store.notify()
	}
}

func (d *Dispatcher) finishCancelled(ctx context.Context, jobID, lease string) {
	tx, j, err := d.loadOwnedTx(ctx, jobID, lease)
	if err != nil || j == nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	if err := d.setCancelled(ctx, tx, j); err != nil {
		return
	}
	_, _ = tx.ExecContext(ctx, `UPDATE job SET lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`, jobID)
	if err := releaseJobLocks(ctx, tx, jobID); err != nil {
		return
	}
	if tx.Commit() == nil {
		d.store.notify()
	}
}

func (d *Dispatcher) finishControlled(ctx context.Context, jobID, lease string, status Status, ce *ControlError) {
	tx, j, err := d.loadOwnedTx(ctx, jobID, lease)
	if err != nil || j == nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	if j.CancelRequestedAt != nil {
		_ = d.setCancelled(ctx, tx, j)
		_, _ = tx.ExecContext(ctx, `UPDATE job SET lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`, jobID)
		_ = releaseJobLocks(ctx, tx, jobID)
		if tx.Commit() == nil {
			d.store.notify()
		}
		return
	}
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	retention := settings.FormatDBTime(now.Add(90 * 24 * time.Hour))
	errObj := ce.asError()
	var finished any
	if status == Failed {
		finished = nowStr
	}
	if ce.MessageKey != "" {
		for k, v := range storedFields(ce.MessageKey, ce.MessageParams) {
			errObj[k] = v
		}
	}
	progress := cloneMap(j.Progress)
	progress["mode"] = "paused"
	progress["phase"] = string(status)
	progress["message"] = errObj["message"]
	progress["message_key"] = ce.MessageKey
	if ce.MessageKey != "" {
		progress["message_params"] = ce.MessageParams
	} else {
		progress["message_params"] = map[string]any{}
	}
	q := `UPDATE job SET status = ?, error = ?, finished_at = ?, retention_until = ?, progress = ?, updated_at = ?`
	args := []any{string(status), encodeJSON(errObj), finished, retention, encodeJSON(progress), nowStr}
	if status != Failed {
		q = `UPDATE job SET status = ?, error = ?, retention_until = ?, progress = ?, updated_at = ?`
		args = []any{string(status), encodeJSON(errObj), retention, encodeJSON(progress), nowStr}
	}
	q += `, lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`
	args = append(args, jobID)
	if _, err := tx.ExecContext(ctx, q, args...); err != nil {
		return
	}
	if err := recordTransition(ctx, tx, jobID, string(status), errObj, false); err != nil {
		return
	}
	if err := releaseJobLocks(ctx, tx, jobID); err != nil {
		return
	}
	if tx.Commit() == nil {
		d.store.notify()
	}
}

func (d *Dispatcher) finishRetry(ctx context.Context, jobID, lease string, ce *ControlError) {
	tx, j, err := d.loadOwnedTx(ctx, jobID, lease)
	if err != nil || j == nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	if j.CancelRequestedAt != nil {
		_ = d.setCancelled(ctx, tx, j)
		_, _ = tx.ExecContext(ctx, `UPDATE job SET lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`, jobID)
		_ = releaseJobLocks(ctx, tx, jobID)
		if tx.Commit() == nil {
			d.store.notify()
		}
		return
	}
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	errObj := ce.asError()
	var eventType string
	if j.Attempt >= j.MaxAttempts {
		terminal := &ControlError{
			Kind: "failed", Code: "JOB_RETRY_EXHAUSTED",
			MessageKey: "activity.jobs.retryExhausted",
			MessageParams: map[string]any{
				"reason": func() any {
					if ce.MessageKey != "" {
						return map[string]any{"message_key": ce.MessageKey, "params": ce.MessageParams, "message": ce.Error()}
					}
					return ce.Error()
				}(),
			},
			Actions: ce.Actions,
		}
		errObj = terminal.asError()
		for k, v := range storedFields(terminal.MessageKey, terminal.MessageParams) {
			errObj[k] = v
		}
		retention := settings.FormatDBTime(now.Add(90 * 24 * time.Hour))
		_, err = tx.ExecContext(ctx, `UPDATE job SET status = 'failed', error = ?, finished_at = ?, retention_until = ? WHERE id = ?`,
			encodeJSON(errObj), nowStr, retention, jobID)
		eventType = "failed"
	} else {
		delay := ce.DelaySeconds
		if delay < 1 {
			delay = 15
		}
		avail := settings.FormatDBTime(now.Add(time.Duration(delay) * time.Second))
		_, err = tx.ExecContext(ctx, `UPDATE job SET status = 'retry_wait', error = ?, available_at = ? WHERE id = ?`,
			encodeJSON(errObj), avail, jobID)
		eventType = "retry_scheduled"
	}
	if err != nil {
		return
	}
	progress := cloneMap(j.Progress)
	progress["mode"] = "waiting"
	progress["phase"] = eventType
	if eventType == "failed" {
		progress["phase"] = "failed"
	} else {
		progress["phase"] = "retry_wait"
	}
	progress["message"] = errObj["message"]
	progress["message_key"] = errObj["message_key"]
	params, _ := errObj["message_params"].(map[string]any)
	if params == nil {
		params = map[string]any{}
	}
	progress["message_params"] = params
	if _, err := tx.ExecContext(ctx, `UPDATE job SET progress = ?, updated_at = ?, lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`, encodeJSON(progress), nowStr, jobID); err != nil {
		return
	}
	if err := recordTransition(ctx, tx, jobID, eventType, errObj, false); err != nil {
		return
	}
	if err := releaseJobLocks(ctx, tx, jobID); err != nil {
		return
	}
	if tx.Commit() == nil {
		d.store.notify()
	}
}

func (d *Dispatcher) finishUnexpected(ctx context.Context, jobID, lease string) {
	tx, j, err := d.loadOwnedTx(ctx, jobID, lease)
	if err != nil || j == nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	if j.CancelRequestedAt != nil {
		_ = d.setCancelled(ctx, tx, j)
		_, _ = tx.ExecContext(ctx, `UPDATE job SET lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`, jobID)
		_ = releaseJobLocks(ctx, tx, jobID)
		if tx.Commit() == nil {
			d.store.notify()
		}
		return
	}
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	var messageFields map[string]any
	var eventType string
	if j.Attempt < j.MaxAttempts {
		delay := 5 * (1 << j.Attempt)
		if delay > 60 {
			delay = 60
		}
		avail := settings.FormatDBTime(now.Add(time.Duration(delay) * time.Second))
		messageFields = storedFields("activity.jobs.unexpectedRetry", nil)
		eventType = "retry_scheduled"
		_, err = tx.ExecContext(ctx, `UPDATE job SET status = 'retry_wait', available_at = ? WHERE id = ?`, avail, jobID)
	} else {
		retention := settings.FormatDBTime(now.Add(90 * 24 * time.Hour))
		messageFields = storedFields("activity.jobs.unexpectedFailed", nil)
		eventType = "failed"
		_, err = tx.ExecContext(ctx, `UPDATE job SET status = 'failed', finished_at = ?, retention_until = ? WHERE id = ?`, nowStr, retention, jobID)
	}
	if err != nil {
		return
	}
	errObj := map[string]any{
		"code": "JOB_UNEXPECTED_ERROR",
	}
	for k, v := range messageFields {
		errObj[k] = v
	}
	errObj["details"] = map[string]any{}
	errObj["actions"] = []map[string]any{
		{"type": "retry_job", "label": "重试", "label_key": "activity.jobs.retry"},
		{"type": "inspect_logs", "label": "查看日志", "label_key": "activity.jobs.logs"},
		{"type": "handoff_agent", "label": "交给 Agent", "label_key": "activity.jobs.agent"},
	}
	progress := cloneMap(j.Progress)
	if j.Attempt < j.MaxAttempts {
		progress["mode"] = "waiting"
		progress["phase"] = "retry_wait"
	} else {
		progress["mode"] = "paused"
		progress["phase"] = "failed"
	}
	for k, v := range messageFields {
		progress[k] = v
	}
	_, _ = tx.ExecContext(ctx, `UPDATE job SET error = ?, progress = ?, updated_at = ?, lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`,
		encodeJSON(errObj), encodeJSON(progress), nowStr, jobID)
	if err := recordTransition(ctx, tx, jobID, eventType, errObj, false); err != nil {
		return
	}
	_ = releaseJobLocks(ctx, tx, jobID)
	if tx.Commit() == nil {
		d.store.notify()
	}
}

func (d *Dispatcher) pauseForShutdown(ctx context.Context, jobID, lease string) {
	tx, j, err := d.loadOwnedTx(ctx, jobID, lease)
	if err != nil || j == nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	nowStr := settings.FormatDBTime(time.Now().UTC())
	progress := cloneMap(j.Progress)
	progress["mode"] = "waiting"
	progress["phase"] = "resuming"
	for k, v := range storedFields("activity.jobs.restarting", nil) {
		progress[k] = v
	}
	_, err = tx.ExecContext(ctx, `UPDATE job SET status = 'queued', available_at = ?, attempt = MAX(0, attempt - 1), progress = ?, updated_at = ?, lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`,
		nowStr, encodeJSON(progress), nowStr, jobID)
	if err != nil {
		return
	}
	if err := recordTransition(ctx, tx, jobID, "paused", progress, false); err != nil {
		return
	}
	if err := releaseJobLocks(ctx, tx, jobID); err != nil {
		return
	}
	if tx.Commit() == nil {
		d.store.notify()
	}
}
