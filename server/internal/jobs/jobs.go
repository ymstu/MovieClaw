// Package jobs implements MovieClaw's persistent background job ledger:
// dedupe/conflict policies, leases and heartbeats, resource locks, retry and
// cancellation state transitions, event timeline and change notification.
package jobs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/db"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

type Status string

const (
	Queued      Status = "queued"
	Running     Status = "running"
	RetryWait   Status = "retry_wait"
	Cancelling  Status = "cancelling"
	Waiting     Status = "waiting"
	Blocked     Status = "blocked"
	Succeeded   Status = "succeeded"
	Failed      Status = "failed"
	Cancelled   Status = "cancelled"
	AllStatuses        = "queued,running,retry_wait,cancelling,waiting,blocked,succeeded,failed,cancelled"
)

func (s Status) Active() bool {
	switch s {
	case Queued, Running, RetryWait, Cancelling, Waiting, Blocked:
		return true
	}
	return false
}

func (s Status) Terminal() bool {
	return s == Succeeded || s == Failed || s == Cancelled
}

func (s Status) Valid() bool {
	switch s {
	case Queued, Running, RetryWait, Cancelling, Waiting, Blocked, Succeeded, Failed, Cancelled:
		return true
	}
	return false
}

var ActiveStatuses = []string{string(Queued), string(Running), string(RetryWait), string(Cancelling), string(Waiting), string(Blocked)}
var TerminalStatuses = []string{string(Succeeded), string(Failed), string(Cancelled)}

// ResourceRef is one job_resource row.
type ResourceRef struct {
	ResourceType string
	ResourceID   string
	Relation     string
}

// Progress mirrors JobProgressView. Pointer fields distinguish null from zero.
type Progress struct {
	Mode          string         `json:"mode"`
	Phase         string         `json:"phase"`
	Message       string         `json:"message"`
	MessageKey    *string        `json:"message_key"`
	MessageParams map[string]any `json:"message_params"`
	Current       *int           `json:"current"`
	Total         *int           `json:"total"`
	Percent       *float64       `json:"percent"`
	PhaseIndex    *int           `json:"phase_index"`
	PhaseCount    *int           `json:"phase_count"`
	Details       map[string]any `json:"details"`
}

// Error is the persisted job error object.
type ControlError struct {
	Kind          string // blocked / retry / failed
	Code          string
	MessageKey    string
	MessageParams map[string]any
	Message       string
	Details       map[string]any
	Actions       []map[string]any
	RetryDelay    time.Duration
	DelaySeconds  int
}

func (e *ControlError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.MessageKey != "" {
		return i18n.T("zh-Hans", e.MessageKey, e.MessageParams)
	}
	return e.Code
}

// DefaultProgress mirrors jobs.default_progress().
func DefaultProgress(messageKey string, params map[string]any) *Progress {
	if messageKey == "" {
		messageKey = "activity.jobs.queued"
	}
	if params == nil {
		params = map[string]any{}
	}
	return &Progress{
		Mode:          "waiting",
		Phase:         "queued",
		Message:       i18n.T("zh-Hans", messageKey, params),
		MessageKey:    &messageKey,
		MessageParams: params,
		Details:       map[string]any{},
	}
}

// Job is a full row of the job table.
type Job struct {
	ID                string
	JobType           string
	Subject           *string
	SubjectRef        json.RawMessage
	DefinitionVersion int
	HandlerRevision   string
	PromptRevision    *string
	ProviderRef       *string
	Status            Status
	InputData         map[string]any
	Progress          map[string]any
	Result            map[string]any
	Error             map[string]any
	Usage             map[string]any
	DedupeKey         *string
	ConflictPolicy    string
	Priority          int
	AvailableAt       string
	Attempt           int
	MaxAttempts       int
	ActorKind         *string
	ActorName         *string
	ActorID           *string
	Origin            string
	CorrelationID     *string
	ParentJobID       *string
	RootJobID         *string
	TriggeredByJobID  *string
	RetryOfJobID      *string
	LeaseOwner        *string
	LeaseExpiresAt    *string
	HeartbeatAt       *string
	CancelRequestedAt *string
	CancelRequestedBy *string
	StartedAt         *string
	FinishedAt        *string
	RetentionUntil    *string
	Revision          int
	DismissedAt       *string
	DismissedBy       *string
	CreatedAt         string
	UpdatedAt         string
}

// JobView mirrors JobView JSON field order.
type JobView struct {
	ID                string          `json:"id"`
	JobType           string          `json:"job_type"`
	JobTypeLabel      *string         `json:"job_type_label"`
	Subject           *string         `json:"subject"`
	DefinitionVersion int             `json:"definition_version"`
	HandlerRevision   string          `json:"handler_revision"`
	PromptRevision    *string         `json:"prompt_revision"`
	ProviderRef       *string         `json:"provider_ref"`
	Status            Status          `json:"status"`
	InputData         map[string]any  `json:"input_data"`
	Progress          json.RawMessage `json:"progress"`
	Result            map[string]any  `json:"result"`
	Error             map[string]any  `json:"error"`
	Usage             map[string]any  `json:"usage"`
	Resources         []ResourceView  `json:"resources"`
	Origin            string          `json:"origin"`
	ActorKind         *string         `json:"actor_kind"`
	ActorName         *string         `json:"actor_name"`
	ParentJobID       *string         `json:"parent_job_id"`
	RootJobID         *string         `json:"root_job_id"`
	RetryOfJobID      *string         `json:"retry_of_job_id"`
	Attempt           int             `json:"attempt"`
	MaxAttempts       int             `json:"max_attempts"`
	Revision          int             `json:"revision"`
	CancelRequestedAt *string         `json:"cancel_requested_at"`
	CancelRequestedBy *string         `json:"cancel_requested_by"`
	DismissedAt       *string         `json:"dismissed_at"`
	DismissedBy       *string         `json:"dismissed_by"`
	CreatedAt         string          `json:"created_at"`
	UpdatedAt         string          `json:"updated_at"`
	StartedAt         *string         `json:"started_at"`
	FinishedAt        *string         `json:"finished_at"`
}

type ResourceView struct {
	ResourceType string `json:"resource_type"`
	ResourceID   string `json:"resource_id"`
	Relation     string `json:"relation"`
}

type Event struct {
	ID        int64
	JobID     string
	Revision  int
	EventType string
	Payload   map[string]any
	CreatedAt string
}

type EventView struct {
	ID        int64          `json:"id"`
	JobID     string         `json:"job_id"`
	Revision  int            `json:"revision"`
	EventType string         `json:"event_type"`
	Payload   map[string]any `json:"payload"`
	CreatedAt string         `json:"created_at"`
}

// Store owns job persistence. OnChange is invoked after every committed change.
type Store struct {
	DB       *db.DB
	OnChange func()
}

func NewStore(database *db.DB) *Store { return &Store{DB: database} }

func (s *Store) notify() {
	if s.OnChange != nil {
		s.OnChange()
	}
}

var secretInputKeys = map[string]bool{
	"apikey": true, "authorization": true, "apitoken": true, "authtoken": true,
	"bearertoken": true, "clientsecret": true, "cookie": true, "credential": true,
	"credentials": true, "idtoken": true, "password": true, "privatekey": true,
	"refreshtoken": true, "secret": true, "sessiontoken": true, "token": true,
	"accesstoken": true,
}

func secretInputPath(value any, path string) string {
	switch v := value.(type) {
	case map[string]any:
		for k, child := range v {
			var norm strings.Builder
			for _, r := range strings.ToLower(k) {
				if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
					norm.WriteRune(r)
				}
			}
			childPath := path + "." + k
			if secretInputKeys[norm.String()] {
				return childPath
			}
			if found := secretInputPath(child, childPath); found != "" {
				return found
			}
		}
	case []any:
		for i, child := range v {
			if found := secretInputPath(child, path+"["+itoa(i)+"]"); found != "" {
				return found
			}
		}
	}
	return ""
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func NewJobID() string {
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	return "job_" + hex.EncodeToString(buf)
}

// ErrConflict mirrors JobFailed(code="JOB_CONFLICT").
var ErrConflict = errors.New("JOB_CONFLICT")

// CreateArgs holds all create_job parameters.
type CreateArgs struct {
	JobType           string
	InputData         map[string]any
	Subject           *string
	SubjectRef        any
	Resources         []ResourceRef
	DedupeKey         *string
	ConflictPolicy    string
	DefinitionVersion int
	HandlerRevision   string
	PromptRevision    *string
	ProviderRef       *string
	Priority          int
	MaxAttempts       int
	ActorKind         *string
	ActorName         *string
	ActorID           *string
	Origin            string
	CorrelationID     *string
	ParentJobID       *string
	RootJobID         *string
	TriggeredByJobID  *string
	RetryOfJobID      *string
	Progress          map[string]any
}

func encodeJSON(v any) string {
	if v == nil {
		return "null"
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return string(raw)
}

func progressJSON(p *Progress) map[string]any {
	raw, _ := json.Marshal(p)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// Create inserts a job and its first event. It mirrors jobs.create_job.
func (s *Store) Create(ctx context.Context, args CreateArgs) (*Job, bool, error) {
	if args.InputData == nil {
		args.InputData = map[string]any{}
	}
	if args.Subject == nil && args.SubjectRef != nil {
		if m, ok := args.SubjectRef.(map[string]any); ok {
			if key, ok := m["message_key"].(string); ok && key != "" {
				params, _ := m["params"].(map[string]any)
				text := i18n.T("zh-Hans", key, params)
				args.Subject = &text
			}
		} else if str, ok := args.SubjectRef.(string); ok {
			args.Subject = &str
		}
	}
	if args.ConflictPolicy == "" {
		args.ConflictPolicy = "return_existing"
	}
	if args.ConflictPolicy != "return_existing" && args.ConflictPolicy != "reject" && args.ConflictPolicy != "queue" {
		return nil, false, errors.New("unsupported conflict policy")
	}
	if sp := secretInputPath(args.InputData, "input_data"); sp != "" {
		return nil, false, errors.New("job input contains secret field: " + sp)
	}
	if args.DefinitionVersion == 0 {
		args.DefinitionVersion = 1
	}
	if args.HandlerRevision == "" {
		args.HandlerRevision = "1"
	}
	if args.Origin == "" {
		args.Origin = "system"
	}
	if args.MaxAttempts < 1 {
		args.MaxAttempts = 3
	}
	if args.DedupeKey != nil && args.ConflictPolicy != "queue" {
		existing, err := s.findActiveByDedupe(ctx, *args.DedupeKey)
		if err != nil {
			return nil, false, err
		}
		if existing != nil {
			if args.ConflictPolicy == "reject" {
				return nil, false, ErrConflict
			}
			return existing, false, nil
		}
	}
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	progress := progressJSON(DefaultProgress("activity.jobs.queued", nil))
	if args.Progress != nil {
		progress = args.Progress
	}
	job := &Job{
		ID: NewJobID(), JobType: args.JobType, Subject: args.Subject,
		DefinitionVersion: args.DefinitionVersion, HandlerRevision: args.HandlerRevision,
		PromptRevision: args.PromptRevision, ProviderRef: args.ProviderRef,
		Status: Queued, InputData: args.InputData, Progress: progress,
		Usage: map[string]any{}, DedupeKey: args.DedupeKey, ConflictPolicy: args.ConflictPolicy,
		Priority: args.Priority, AvailableAt: nowStr, Attempt: 0, MaxAttempts: args.MaxAttempts,
		ActorKind: args.ActorKind, ActorName: args.ActorName, ActorID: args.ActorID,
		Origin: args.Origin, CorrelationID: args.CorrelationID, ParentJobID: args.ParentJobID,
		RootJobID: args.RootJobID, TriggeredByJobID: args.TriggeredByJobID,
		RetryOfJobID: args.RetryOfJobID, Revision: 1, CreatedAt: nowStr, UpdatedAt: nowStr,
	}
	if args.SubjectRef != nil {
		job.SubjectRef = json.RawMessage(encodeJSON(args.SubjectRef))
	}
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
INSERT INTO job (created_at, updated_at, id, job_type, definition_version, status, input_data, progress,
  result, error, dedupe_key, conflict_policy, priority, available_at, attempt, max_attempts,
  actor_kind, actor_name, actor_id, origin, correlation_id, parent_job_id, root_job_id,
  triggered_by_job_id, retry_of_job_id, revision, subject, handler_revision, prompt_revision,
  provider_ref, usage, subject_ref)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		nowStr, nowStr, job.ID, job.JobType, job.DefinitionVersion, string(job.Status),
		encodeJSON(job.InputData), encodeJSON(job.Progress), nil, nil, nullStr(job.DedupeKey), job.ConflictPolicy,
		job.Priority, job.AvailableAt, 0, job.MaxAttempts, nullStr(job.ActorKind), nullStr(job.ActorName),
		nullStr(job.ActorID), job.Origin, nullStr(job.CorrelationID), nullStr(job.ParentJobID),
		nullStr(job.RootJobID), nullStr(job.TriggeredByJobID), nullStr(job.RetryOfJobID), 1,
		nullStr(job.Subject), job.HandlerRevision, nullStr(job.PromptRevision), nullStr(job.ProviderRef),
		"{}", string(job.SubjectRef))
	if err != nil {
		if args.DedupeKey != nil && args.ConflictPolicy != "queue" {
			_ = tx.Rollback()
			if existing, e := s.findActiveByDedupe(ctx, *args.DedupeKey); e == nil && existing != nil {
				if args.ConflictPolicy == "reject" {
					return nil, false, ErrConflict
				}
				return existing, false, nil
			}
		}
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO job_event (job_id, revision, event_type, payload, created_at) VALUES (?,?,?,?,?)`,
		job.ID, 1, "created", encodeJSON(job.Progress), nowStr); err != nil {
		return nil, false, err
	}
	seen := map[string]bool{}
	for _, r := range args.Resources {
		if r.Relation == "" {
			r.Relation = "context"
		}
		key := r.ResourceType + "\x00" + r.ResourceID + "\x00" + r.Relation
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, err := tx.ExecContext(ctx, `
INSERT INTO job_resource (job_id, resource_type, resource_id, relation) VALUES (?,?,?,?)`,
			job.ID, r.ResourceType, r.ResourceID, r.Relation); err != nil {
			return nil, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	s.notify()
	return job, true, nil
}

func (s *Store) findActiveByDedupe(ctx context.Context, key string) (*Job, error) {
	row := s.DB.SQL.QueryRowContext(ctx, `
SELECT `+jobColumns+` FROM job
WHERE dedupe_key = ? AND status IN ('queued','running','retry_wait','cancelling','waiting','blocked')
ORDER BY created_at DESC LIMIT 1`, key)
	return scanJob(row)
}

const jobColumns = `id, job_type, subject, subject_ref, definition_version, handler_revision,
prompt_revision, provider_ref, status, input_data, progress, result, error, usage, dedupe_key,
conflict_policy, priority, available_at, attempt, max_attempts, actor_kind, actor_name, actor_id,
origin, correlation_id, parent_job_id, root_job_id, triggered_by_job_id, retry_of_job_id,
lease_owner, lease_expires_at, heartbeat_at, cancel_requested_at, cancel_requested_by,
started_at, finished_at, retention_until, revision, dismissed_at, dismissed_by, created_at, updated_at`

type rowScanner interface{ Scan(dest ...any) error }

func scanJob(row rowScanner) (*Job, error) {
	var j Job
	var subjectRef, inputData, progress, result, errObj, usage sql.NullString
	var leaseOwner, leaseExpires, heartbeat, cancelAt, cancelBy, startedAt, finishedAt, retention sql.NullString
	var dismissedAt, dismissedBy sql.NullString
	err := row.Scan(
		&j.ID, &j.JobType, &j.Subject, &subjectRef, &j.DefinitionVersion, &j.HandlerRevision,
		&j.PromptRevision, &j.ProviderRef, &j.Status, &inputData, &progress, &result, &errObj, &usage,
		&j.DedupeKey, &j.ConflictPolicy, &j.Priority, &j.AvailableAt, &j.Attempt, &j.MaxAttempts,
		&j.ActorKind, &j.ActorName, &j.ActorID, &j.Origin, &j.CorrelationID, &j.ParentJobID,
		&j.RootJobID, &j.TriggeredByJobID, &j.RetryOfJobID, &leaseOwner, &leaseExpires, &heartbeat,
		&cancelAt, &cancelBy, &startedAt, &finishedAt, &retention, &j.Revision, &dismissedAt,
		&dismissedBy, &j.CreatedAt, &j.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if subjectRef.Valid {
		j.SubjectRef = json.RawMessage(subjectRef.String)
	}
	j.InputData = decodeMap(inputData.String)
	j.Progress = decodeMap(progress.String)
	j.Result = decodeNullableMap(result)
	j.Error = decodeNullableMap(errObj)
	j.Usage = decodeMap(usage.String)
	if j.Usage == nil {
		j.Usage = map[string]any{}
	}
	j.LeaseOwner = nullString(leaseOwner)
	j.LeaseExpiresAt = nullString(leaseExpires)
	j.HeartbeatAt = nullString(heartbeat)
	j.CancelRequestedAt = nullString(cancelAt)
	j.CancelRequestedBy = nullString(cancelBy)
	j.StartedAt = nullString(startedAt)
	j.FinishedAt = nullString(finishedAt)
	j.RetentionUntil = nullString(retention)
	j.DismissedAt = nullString(dismissedAt)
	j.DismissedBy = nullString(dismissedBy)
	return &j, nil
}

func nullString(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func nullStr(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

func decodeMap(raw string) map[string]any {
	if strings.TrimSpace(raw) == "" || raw == "null" {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return map[string]any{}
	}
	return out
}

func decodeNullableMap(raw sql.NullString) map[string]any {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" || raw.String == "null" {
		return nil
	}
	return decodeMap(raw.String)
}

// Get returns a job by id or nil.
func (s *Store) Get(ctx context.Context, id string) (*Job, error) {
	row := s.DB.SQL.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM job WHERE id = ?`, id)
	return scanJob(row)
}

// ListQuery filters list_jobs.
type ListQuery struct {
	Statuses     []string
	JobType      string
	ResourceType string
	ResourceID   string
	Relation     string
	ActiveOnly   bool
	Limit        int
}

func (s *Store) List(ctx context.Context, q ListQuery) ([]*Job, error) {
	limit := q.Limit
	if limit < 1 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	sqlText := `SELECT ` + prefixed("j", jobColumns) + ` FROM job j`
	var args []any
	if q.ResourceType != "" || q.ResourceID != "" {
		sqlText += ` JOIN job_resource r ON r.job_id = j.id`
		if q.ResourceType != "" {
			sqlText += ` AND r.resource_type = ?`
			args = append(args, q.ResourceType)
		}
		if q.ResourceID != "" {
			sqlText += ` AND r.resource_id = ?`
			args = append(args, q.ResourceID)
		}
		if q.Relation != "" {
			sqlText += ` AND r.relation = ?`
			args = append(args, q.Relation)
		}
	}
	var conds []string
	if q.ActiveOnly {
		conds = append(conds, `j.status IN ('queued','running','retry_wait','cancelling','waiting','blocked')`)
	} else if len(q.Statuses) > 0 {
		ph := make([]string, len(q.Statuses))
		for i, st := range q.Statuses {
			ph[i] = "?"
			args = append(args, st)
		}
		conds = append(conds, `j.status IN (`+strings.Join(ph, ",")+`)`)
	}
	if q.JobType != "" {
		conds = append(conds, `j.job_type = ?`)
		args = append(args, q.JobType)
	}
	if len(conds) > 0 {
		sqlText += ` WHERE ` + strings.Join(conds, " AND ")
	}
	sqlText += ` ORDER BY j.created_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.DB.SQL.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	seen := map[string]bool{}
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		if j == nil || seen[j.ID] {
			continue
		}
		seen[j.ID] = true
		out = append(out, j)
	}
	return out, rows.Err()
}

func prefixed(alias, cols string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

// ResourcesForJobs batches job_resource rows.
func (s *Store) ResourcesForJobs(ctx context.Context, ids []string) (map[string][]ResourceRef, error) {
	out := map[string][]ResourceRef{}
	if len(ids) == 0 {
		return out, nil
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT job_id, resource_type, resource_id, relation FROM job_resource
WHERE job_id IN (`+strings.Join(ph, ",")+`) ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var jid string
		var r ResourceRef
		if err := rows.Scan(&jid, &r.ResourceType, &r.ResourceID, &r.Relation); err != nil {
			return nil, err
		}
		out[jid] = append(out[jid], r)
	}
	return out, rows.Err()
}

// View converts a job row to JobView. Bulky input keys are dropped for lists.
func View(j *Job, resources []ResourceRef, slimInput bool) JobView {
	progress := defaultProgressMap()
	label := JobTypeLabel(j.JobType)
	var stored map[string]any
	_ = json.Unmarshal([]byte(encodeJSON(j.Progress)), &stored)
	if _, hasMessage := stored["message"]; hasMessage {
		delete(progress, "message_key")
		delete(progress, "message_params")
	}
	for k, v := range stored {
		progress[k] = v
	}
	progressRaw, _ := json.Marshal(progress)
	input := j.InputData
	if input == nil {
		input = map[string]any{}
	}
	if slimInput {
		if _, ok := input["plan"]; ok {
			cp := map[string]any{}
			for k, v := range input {
				if k != "plan" {
					cp[k] = v
				}
			}
			input = cp
		}
	}
	var subject *string
	if j.Subject != nil {
		subject = j.Subject
	} else if len(j.SubjectRef) > 0 && string(j.SubjectRef) != "null" {
		var ref map[string]any
		if json.Unmarshal(j.SubjectRef, &ref) == nil {
			if key, ok := ref["message_key"].(string); ok {
				params, _ := ref["params"].(map[string]any)
				text := i18n.T("zh-Hans", key, params)
				subject = &text
			}
		}
	}
	rviews := make([]ResourceView, 0, len(resources))
	for _, r := range resources {
		rviews = append(rviews, ResourceView(r))
	}
	usage := j.Usage
	if usage == nil {
		usage = map[string]any{}
	}
	return JobView{
		ID: j.ID, JobType: j.JobType, JobTypeLabel: label, Subject: subject, DefinitionVersion: j.DefinitionVersion,
		HandlerRevision: j.HandlerRevision, PromptRevision: j.PromptRevision, ProviderRef: j.ProviderRef,
		Status: j.Status, InputData: input, Progress: json.RawMessage(progressRaw), Result: j.Result,
		Error: j.Error, Usage: usage, Resources: rviews, Origin: j.Origin, ActorKind: j.ActorKind,
		ActorName: j.ActorName, ParentJobID: j.ParentJobID, RootJobID: j.RootJobID,
		RetryOfJobID: j.RetryOfJobID, Attempt: j.Attempt, MaxAttempts: j.MaxAttempts,
		Revision: j.Revision, CancelRequestedAt: apiTimePtr(j.CancelRequestedAt),
		CancelRequestedBy: j.CancelRequestedBy, DismissedAt: apiTimePtr(j.DismissedAt),
		DismissedBy: j.DismissedBy, CreatedAt: apiTime(j.CreatedAt), UpdatedAt: apiTime(j.UpdatedAt),
		StartedAt: apiTimePtr(j.StartedAt), FinishedAt: apiTimePtr(j.FinishedAt),
	}
}

func defaultProgressMap() map[string]any {
	return map[string]any{
		"mode": "waiting", "phase": "queued", "message": i18n.T("zh-Hans", "activity.jobs.queued", nil),
		"message_key": "activity.jobs.queued", "message_params": map[string]any{},
		"current": nil, "total": nil, "percent": nil, "phase_index": nil, "phase_count": nil,
		"details": map[string]any{},
	}
}

func apiTime(raw string) string {
	t, err := settings.ParseDBTime(raw)
	if err != nil {
		return raw
	}
	return settings.FormatAPITime(t)
}

func apiTimePtr(raw *string) *string {
	if raw == nil {
		return nil
	}
	v := apiTime(*raw)
	return &v
}

// ViewForJob builds the full detail view.
func (s *Store) ViewForJob(ctx context.Context, j *Job) (JobView, error) {
	res, err := s.ResourcesForJobs(ctx, []string{j.ID})
	if err != nil {
		return JobView{}, err
	}
	return View(j, res[j.ID], false), nil
}

// ViewForJobs builds list views with slim input.
func (s *Store) ViewForJobs(ctx context.Context, jobs []*Job) ([]JobView, error) {
	ids := make([]string, 0, len(jobs))
	for _, j := range jobs {
		ids = append(ids, j.ID)
	}
	res, err := s.ResourcesForJobs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]JobView, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, View(j, res[j.ID], true))
	}
	return out, nil
}

// Events returns job events after cursor. jobID empty returns global events.
func (s *Store) Events(ctx context.Context, jobID string, after int64, limit int) ([]Event, error) {
	if limit < 1 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	q := `SELECT id, job_id, revision, event_type, payload, created_at FROM job_event WHERE id > ?`
	args := []any{after}
	if jobID != "" {
		q += ` AND job_id = ?`
		args = append(args, jobID)
	}
	q += ` ORDER BY id LIMIT ?`
	args = append(args, limit)
	rows, err := s.DB.SQL.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Event
	for rows.Next() {
		var e Event
		var payload string
		if err := rows.Scan(&e.ID, &e.JobID, &e.Revision, &e.EventType, &payload, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Payload = decodeMap(payload)
		if e.Payload == nil {
			e.Payload = map[string]any{}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// LatestEventID returns the global tail cursor.
func (s *Store) LatestEventID(ctx context.Context) (int64, error) {
	var v sql.NullInt64
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT MAX(id) FROM job_event`).Scan(&v)
	if err != nil {
		return 0, err
	}
	if !v.Valid {
		return 0, nil
	}
	return v.Int64, nil
}

// recordTransition advances revision and appends an event inside tx.
func recordTransition(ctx context.Context, tx *sql.Tx, jobID, eventType string, payload any, touchUpdated bool) error {
	now := settings.FormatDBTime(time.Now().UTC())
	if touchUpdated {
		_, err := tx.ExecContext(ctx, `UPDATE job SET revision = revision + 1, updated_at = ? WHERE id = ?`, now, jobID)
		if err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE job SET revision = revision + 1 WHERE id = ?`, jobID); err != nil {
			return err
		}
	}
	var rev int
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM job WHERE id = ?`, jobID).Scan(&rev); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO job_event (job_id, revision, event_type, payload, created_at) VALUES (?,?,?,?,?)`,
		jobID, rev, eventType, encodeJSON(payload), now)
	return err
}

// RequestCancel mirrors jobs.request_cancel.
func (s *Store) RequestCancel(ctx context.Context, jobID, requestedBy, reason string) (*Job, bool, error) {
	return s.RequestCancelReason(ctx, jobID, requestedBy, reason, "", nil)
}

// RequestCancelReason mirrors jobs.request_cancel with an i18n reason key.
func (s *Store) RequestCancelReason(ctx context.Context, jobID, requestedBy, reason, reasonKey string, reasonParams map[string]any) (*Job, bool, error) {
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE job SET id = id WHERE id = ?`, jobID); err != nil {
		return nil, false, err
	}
	j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM job WHERE id = ?`, jobID))
	if err != nil {
		return nil, false, err
	}
	if j == nil {
		return nil, false, nil
	}
	if j.Status.Terminal() {
		return j, false, nil
	}
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	progress := cloneMap(j.Progress)
	if j.Status == Queued || j.Status == RetryWait || j.Status == Waiting || j.Status == Blocked {
		progress["mode"] = "paused"
		progress["phase"] = "cancelled"
		if reasonKey != "" {
			if reasonParams == nil {
				reasonParams = map[string]any{}
			}
			progress["message"] = i18n.T("zh-Hans", reasonKey, reasonParams)
			progress["message_key"] = reasonKey
			progress["message_params"] = reasonParams
		} else if reason == "" {
			progress["message"] = i18n.T("zh-Hans", "activity.jobs.cancelled", nil)
			progress["message_key"] = "activity.jobs.cancelled"
			progress["message_params"] = map[string]any{}
		} else {
			progress["message"] = reason
			progress["message_key"] = nil
			progress["message_params"] = map[string]any{}
		}
		retention := settings.FormatDBTime(now.Add(90 * 24 * time.Hour))
		if _, err := tx.ExecContext(ctx, `
UPDATE job SET cancel_requested_at = ?, cancel_requested_by = ?, status = 'cancelled',
  finished_at = ?, retention_until = ?, progress = ?, updated_at = ? WHERE id = ?`,
			nowStr, requestedBy, nowStr, retention, encodeJSON(progress), nowStr, jobID); err != nil {
			return nil, false, err
		}
		if err := recordTransition(ctx, tx, jobID, "cancelled", progress, false); err != nil {
			return nil, false, err
		}
	} else {
		progress["mode"] = "waiting"
		progress["message"] = i18n.T("zh-Hans", "activity.jobs.cancelling", nil)
		progress["message_key"] = "activity.jobs.cancelling"
		progress["message_params"] = map[string]any{}
		if _, err := tx.ExecContext(ctx, `
UPDATE job SET cancel_requested_at = ?, cancel_requested_by = ?, status = 'cancelling', progress = ?, updated_at = ? WHERE id = ?`,
			nowStr, requestedBy, encodeJSON(progress), nowStr, jobID); err != nil {
			return nil, false, err
		}
		if err := recordTransition(ctx, tx, jobID, "cancel_requested", progress, false); err != nil {
			return nil, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	s.notify()
	updated, err := s.Get(ctx, jobID)
	return updated, true, err
}

func cloneMap(in map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		out[k] = v
	}
	return out
}

// Dismiss mirrors jobs.dismiss_job. Only failed jobs are dismissable.
func (s *Store) Dismiss(ctx context.Context, jobID, dismissedBy string) (*Job, bool, error) {
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM job WHERE id = ?`, jobID))
	if err != nil {
		return nil, false, err
	}
	if j == nil {
		return nil, false, nil
	}
	if j.Status != Failed {
		return nil, false, &ControlError{Code: "JOB_NOT_DISMISSABLE", MessageKey: "activity.jobs.dismissFailedOnly", Message: i18n.T("zh-Hans", "activity.jobs.dismissFailedOnly", nil)}
	}
	if j.DismissedAt != nil {
		return j, false, nil
	}
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	retention := settings.FormatDBTime(now.Add(90 * 24 * time.Hour))
	if _, err := tx.ExecContext(ctx, `
UPDATE job SET dismissed_at = ?, dismissed_by = ?, retention_until = ? WHERE id = ?`,
		nowStr, dismissedBy, retention, jobID); err != nil {
		return nil, false, err
	}
	if err := recordTransition(ctx, tx, jobID, "dismissed", map[string]any{"dismissed_by": dismissedBy}, false); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	s.notify()
	updated, err := s.Get(ctx, jobID)
	return updated, true, err
}

// Undismiss mirrors jobs.undismiss_job.
func (s *Store) Undismiss(ctx context.Context, jobID string) (*Job, bool, error) {
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM job WHERE id = ?`, jobID))
	if err != nil {
		return nil, false, err
	}
	if j == nil {
		return nil, false, nil
	}
	if j.DismissedAt == nil {
		return j, false, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE job SET dismissed_at = NULL, dismissed_by = NULL, retention_until = NULL WHERE id = ?`, jobID); err != nil {
		return nil, false, err
	}
	if err := recordTransition(ctx, tx, jobID, "undismissed", map[string]any{}, false); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	s.notify()
	updated, err := s.Get(ctx, jobID)
	return updated, true, err
}

// DismissFailed dismisses all currently failed, undismissed jobs.
func (s *Store) DismissFailed(ctx context.Context, dismissedBy, jobType string) ([]*Job, error) {
	q := `SELECT id FROM job WHERE status = 'failed' AND dismissed_at IS NULL`
	var args []any
	if jobType != "" {
		q += ` AND job_type = ?`
		args = append(args, jobType)
	}
	rows, err := s.DB.SQL.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	if len(ids) == 0 {
		return []*Job{}, nil
	}
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	retention := settings.FormatDBTime(now.Add(90 * 24 * time.Hour))
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE job SET dismissed_at = ?, dismissed_by = ?, retention_until = ? WHERE id = ?`,
			nowStr, dismissedBy, retention, id); err != nil {
			return nil, err
		}
		if err := recordTransition(ctx, tx, id, "dismissed", map[string]any{"dismissed_by": dismissedBy}, false); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.notify()
	var out []*Job
	for _, id := range ids {
		j, err := s.Get(ctx, id)
		if err == nil && j != nil {
			out = append(out, j)
		}
	}
	return out, nil
}

// Retry mirrors jobs.retry_job. Blocked jobs are re-queued in place.
func (s *Store) Retry(ctx context.Context, source *Job, actorKind, actorName, origin string) (*Job, bool, error) {
	if source.Status == Blocked {
		tx, err := s.DB.SQL.BeginTx(ctx, nil)
		if err != nil {
			return nil, false, err
		}
		defer func() { _ = tx.Rollback() }()
		nowStr := settings.FormatDBTime(time.Now().UTC())
		progress := cloneMap(source.Progress)
		progress["mode"] = "waiting"
		progress["phase"] = "queued"
		progress["message"] = i18n.T("zh-Hans", "activity.jobs.requeued", nil)
		progress["message_key"] = "activity.jobs.requeued"
		progress["message_params"] = map[string]any{}
		if _, err := tx.ExecContext(ctx, `
UPDATE job SET status = 'queued', available_at = ?, error = NULL, retention_until = NULL, progress = ?, updated_at = ? WHERE id = ?`,
			nowStr, encodeJSON(progress), nowStr, source.ID); err != nil {
			return nil, false, err
		}
		if err := recordTransition(ctx, tx, source.ID, "unblocked", progress, false); err != nil {
			return nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return nil, false, err
		}
		s.notify()
		updated, err := s.Get(ctx, source.ID)
		return updated, false, err
	}
	if source.Status != Failed && source.Status != Cancelled {
		return nil, false, &ControlError{Code: "JOB_NOT_RETRYABLE", MessageKey: "activity.jobs.retryFinishedOnly", Message: i18n.T("zh-Hans", "activity.jobs.retryFinishedOnly", nil)}
	}
	res, _ := s.ResourcesForJobs(ctx, []string{source.ID})
	root := source.RootJobID
	if root == nil {
		id := source.ID
		root = &id
	}
	actorK := actorKind
	actorN := actorName
	if actorK == "" {
		actorK = ""
	}
	args := CreateArgs{
		JobType: source.JobType, InputData: source.InputData, Subject: source.Subject,
		Resources: res[source.ID], DedupeKey: source.DedupeKey, ConflictPolicy: source.ConflictPolicy,
		DefinitionVersion: source.DefinitionVersion, HandlerRevision: source.HandlerRevision,
		PromptRevision: source.PromptRevision, ProviderRef: source.ProviderRef,
		Priority: source.Priority, MaxAttempts: source.MaxAttempts,
		ActorName: nilIfEmpty(actorN), Origin: origin, CorrelationID: source.CorrelationID,
		ParentJobID: source.ParentJobID, RootJobID: root, TriggeredByJobID: source.TriggeredByJobID,
	}
	if actorK != "" {
		args.ActorKind = &actorK
	} else if source.ActorKind != nil {
		args.ActorKind = source.ActorKind
	}
	if args.Origin == "" {
		args.Origin = source.Origin
	}
	created, isNew, err := s.Create(ctx, args)
	if err != nil {
		return nil, false, err
	}
	if isNew {
		if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE job SET retry_of_job_id = ? WHERE id = ?`, source.ID, created.ID); err != nil {
			return nil, false, err
		}
		created.RetryOfJobID = &source.ID
	}
	return created, isNew, nil
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Health mirrors jobs.dispatcher_health counts, without dispatcher info.
func (s *Store) CountsByStatus(ctx context.Context) (map[string]int, string, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `SELECT status FROM job WHERE status IN ('queued','running','retry_wait','cancelling','waiting','blocked')`)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rows.Close() }()
	counts := map[string]int{}
	for _, st := range strings.Split(AllStatuses, ",") {
		counts[st] = 0
	}
	for rows.Next() {
		var st string
		if err := rows.Scan(&st); err != nil {
			return nil, "", err
		}
		counts[st]++
	}
	var oldest sql.NullString
	err = s.DB.SQL.QueryRowContext(ctx, `
SELECT created_at FROM job WHERE status IN ('queued','retry_wait') ORDER BY created_at LIMIT 1`).Scan(&oldest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, "", err
	}
	return counts, oldest.String, rows.Err()
}

// PurgeExpired deletes terminal jobs past retention and detaches child refs.
func (s *Store) PurgeExpired(ctx context.Context) (int, error) {
	nowStr := settings.FormatDBTime(time.Now().UTC())
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id FROM job WHERE status IN ('succeeded','failed','cancelled') AND retention_until IS NOT NULL AND retention_until < ?`, nowStr)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	if len(ids) == 0 {
		return 0, nil
	}
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		for _, col := range []string{"parent_job_id", "root_job_id", "triggered_by_job_id", "retry_of_job_id"} {
			if _, err := tx.ExecContext(ctx, `UPDATE job SET `+col+` = NULL WHERE `+col+` = ?`, id); err != nil {
				return 0, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM job WHERE id = ?`, id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(ids), nil
}

// Hub broadcasts change notifications to SSE/wait subscribers.
type Hub struct {
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
}

func NewHub() *Hub { return &Hub{subs: map[chan struct{}]struct{}{}} }

func (h *Hub) Subscribe() chan struct{} {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *Hub) Unsubscribe(ch chan struct{}) {
	h.mu.Lock()
	delete(h.subs, ch)
	h.mu.Unlock()
}

func (h *Hub) Notify() {
	h.mu.Lock()
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	h.mu.Unlock()
}
