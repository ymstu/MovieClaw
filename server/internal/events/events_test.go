package events

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/db"
)

func TestDomainEventsULIDAndConsumers(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "events.db"), 8)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	s := NewStore(d)
	origin := "lib-1"
	ev, err := s.Emit(ctx, EmitArg{Name: "library.scanned", Payload: map[string]any{"count": 2}, OriginID: &origin})
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.ID) != 26 || ev.Seq != 1 {
		t.Fatalf("event = %+v", ev)
	}
	if _, err := s.Emit(ctx, EmitArg{}); err == nil {
		t.Fatal("empty name should fail")
	}
	if err := s.RegisterConsumer(ctx, "c1", "library.scanned", nil); err != nil {
		t.Fatal(err)
	}
	c, err := s.GetConsumer(ctx, "c1")
	if err != nil || c == nil || c.EventName != "library.scanned" {
		t.Fatalf("consumer=%+v err=%v", c, err)
	}
	if err := s.FailConsumer(ctx, "c1", ev.Seq, "boom", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	c, _ = s.GetConsumer(ctx, "c1")
	if c.Attempts != 1 || c.LastError == nil || *c.LastError != "boom" {
		t.Fatalf("failed consumer=%+v", c)
	}
	if _, err := s.DeadLetter(ctx, "c1", ev, "boom", 3); err != nil {
		t.Fatal(err)
	}
	var dl int
	_ = d.SQL.QueryRow("SELECT COUNT(*) FROM event_dead_letter WHERE consumer_id = 'c1'").Scan(&dl)
	if dl != 1 {
		t.Fatalf("dead letters = %d", dl)
	}
	events, err := s.List(ctx, 0, 10)
	if err != nil || len(events) != 1 || events[0].Payload["count"].(float64) != 2 {
		t.Fatalf("list=%+v err=%v", events, err)
	}
	if err := s.AdvanceCursor(ctx, "c1", ev.Seq); err != nil {
		t.Fatal(err)
	}
	c, _ = s.GetConsumer(ctx, "c1")
	if c.Cursor != ev.Seq || c.Attempts != 0 {
		t.Fatalf("advanced=%+v", c)
	}
}
