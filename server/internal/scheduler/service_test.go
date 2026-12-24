package scheduler

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/db"
)

func TestRunTaskSkipsOverlappingSameKey(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "scheduler.db"), 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	key := "test.overlap." + t.Name()
	firstStarted := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	def := TaskDefinition{
		Key: key,
		Handler: func(context.Context) error {
			if calls.Add(1) == 1 {
				close(firstStarted)
				<-release
			}
			return nil
		},
	}
	Register(def)
	store := NewStore(database)
	if err := store.SyncRegistry(ctx); err != nil {
		t.Fatal(err)
	}
	svc := NewService(store)

	firstDone := make(chan struct{})
	go func() {
		svc.runTask(def)
		close(firstDone)
	}()
	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first run did not start")
	}

	overlapDone := make(chan struct{})
	go func() {
		svc.runTask(def)
		close(overlapDone)
	}()
	select {
	case <-overlapDone:
	case <-time.After(3 * time.Second):
		t.Fatal("overlapping run blocked instead of being skipped")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("handler calls during overlap = %d, want 1", got)
	}
	var runs int
	if err := database.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_run WHERE task_key = ?`, key).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Fatalf("task_run rows during overlap = %d, want 1", runs)
	}

	close(release)
	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("first run did not finish")
	}

	svc.runTask(def)
	if got := calls.Load(); got != 2 {
		t.Fatalf("handler calls after completion = %d, want 2", got)
	}
}
