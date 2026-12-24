package scheduler

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

type Service struct {
	Store   *Store
	mu      sync.Mutex
	cron    *cron.Cron
	entries map[string]cron.EntryID
	started bool

	runMu   sync.Mutex
	running map[string]bool
}

func NewService(store *Store) *Service {
	return &Service{Store: store, cron: cron.New(), entries: map[string]cron.EntryID{}}
}

type intervalSchedule struct {
	interval time.Duration
	anchor   time.Time
}

func (s intervalSchedule) Next(t time.Time) time.Time {
	base := s.anchor
	if base.IsZero() {
		return t.Add(s.interval)
	}
	next := base.Add(s.interval)
	for !next.After(t) {
		next = next.Add(s.interval)
	}
	return next
}

func (s *Service) buildSchedule(row *ScheduledTask) (cron.Schedule, error) {
	if row.TriggerType == Interval {
		if row.IntervalSeconds == nil || *row.IntervalSeconds <= 0 {
			return nil, fmt.Errorf("invalid interval for %s", row.Key)
		}
		var anchor time.Time
		if row.LastRunAt != nil {
			if t, err := settings.ParseDBTime(*row.LastRunAt); err == nil {
				anchor = t
			}
		}
		return intervalSchedule{interval: time.Duration(*row.IntervalSeconds) * time.Second, anchor: anchor}, nil
	}
	if row.TriggerType == Cron {
		if row.CronExpr == nil || strings.TrimSpace(*row.CronExpr) == "" {
			return nil, fmt.Errorf("missing cron for %s", row.Key)
		}
		return cron.ParseStandard(*row.CronExpr)
	}
	return nil, fmt.Errorf("unknown trigger type %s", row.TriggerType)
}

func (s *Service) Start(ctx context.Context) error {
	if err := s.Store.SyncRegistry(ctx); err != nil {
		return err
	}
	_, _ = s.Store.ReapOrphanRuns(ctx)
	s.mu.Lock()
	if !s.started {
		s.cron.Start()
		s.started = true
	}
	s.mu.Unlock()
	rows, err := s.Store.ListAll(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if !row.Enabled {
			continue
		}
		_, _ = s.Reschedule(ctx, row.Key)
	}
	return nil
}

func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return nil
	}
	s.started = false
	s.mu.Unlock()
	done := s.cron.Stop()
	select {
	case <-done.Done():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) Reschedule(ctx context.Context, key string) (bool, error) {
	row, err := s.Store.GetByKey(ctx, key)
	if err != nil {
		return false, err
	}
	def, ok := Get(key)
	if row == nil || !ok {
		return false, nil
	}
	s.mu.Lock()
	if id, exists := s.entries[key]; exists {
		s.cron.Remove(id)
		delete(s.entries, key)
	}
	sched, schErr := s.buildSchedule(row)
	if schErr != nil || !row.Enabled || !s.started {
		s.mu.Unlock()
		if schErr != nil {
			_ = s.Store.UpdateNextRun(ctx, key, nil)
			return false, schErr
		}
		_ = s.Store.UpdateNextRun(ctx, key, nil)
		return true, nil
	}
	id := s.cron.Schedule(sched, cron.FuncJob(func() { s.runTask(def) }))
	s.entries[key] = id
	s.mu.Unlock()
	next := s.cron.Entry(id).Next
	if !next.IsZero() {
		n := settings.FormatDBTime(next.UTC())
		_ = s.Store.UpdateNextRun(ctx, key, &n)
	} else {
		_ = s.Store.UpdateNextRun(ctx, key, nil)
	}
	return true, nil
}

func (s *Service) runTask(def TaskDefinition) {
	if !s.beginRun(def.Key) {
		return
	}
	defer s.endRun(def.Key)
	started := time.Now().UTC()
	id, err := s.Store.StartRun(context.Background(), def.Key, started)
	if err != nil {
		return
	}
	status := "success"
	var errMsg, errKey *string
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				status = "failed"
				msg := fmt.Sprintf("panic: %v", rec)
				errMsg = &msg
			}
		}()
		if def.Handler == nil {
			return
		}
		if err := def.Handler(context.Background()); err != nil {
			status = "failed"
			msg := err.Error()
			errMsg = &msg
		}
	}()
	finished := time.Now().UTC()
	dur := finished.Sub(started).Milliseconds()
	_ = s.Store.FinishRun(context.Background(), id, status, finished, dur, errMsg, errKey)
	_ = s.Store.MarkRun(context.Background(), def.Key, finished)
}

func (s *Service) beginRun(key string) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.running == nil {
		s.running = map[string]bool{}
	}
	if s.running[key] {
		return false
	}
	s.running[key] = true
	return true
}

func (s *Service) endRun(key string) {
	s.runMu.Lock()
	delete(s.running, key)
	s.runMu.Unlock()
}

// SortedKeys returns registered keys sorted by definition title.
func SortedKeys() []string {
	defs := Iter()
	sort.SliceStable(defs, func(i, j int) bool { return defs[i].Title < defs[j].Title })
	keys := make([]string, len(defs))
	for i, d := range defs {
		keys[i] = d.Key
	}
	return keys
}
