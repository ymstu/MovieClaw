// Package events implements the persistent domain event log and consumer
// cursors/dead letters used for at-least-once internal delivery.
package events

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/movieclaw/movieclaw/server/internal/db"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

type Event struct {
	Seq        int64
	ID         string
	Name       string
	Version    string
	Payload    map[string]any
	OriginKind string
	OriginID   *string
	Chain      []string
	OccurredAt string
}

func NewID() string { return ulid.Make().String() }

type Store struct{ DB *db.DB }

func NewStore(database *db.DB) *Store { return &Store{DB: database} }

type EmitArg struct {
	Name       string
	Version    string
	Payload    map[string]any
	OriginKind string
	OriginID   *string
	Chain      []string
}

func (s *Store) Emit(ctx context.Context, arg EmitArg) (*Event, error) {
	if arg.Name == "" {
		return nil, errors.New("event name required")
	}
	if arg.Version == "" {
		arg.Version = "1"
	}
	if arg.OriginKind == "" {
		arg.OriginKind = "system"
	}
	if arg.Payload == nil {
		arg.Payload = map[string]any{}
	}
	if arg.Chain == nil {
		arg.Chain = []string{}
	}
	return s.emit(ctx, arg)
}

func (s *Store) emit(ctx context.Context, arg EmitArg) (*Event, error) {
	rawPayload, err := json.Marshal(arg.Payload)
	if err != nil {
		return nil, err
	}
	rawChain, _ := json.Marshal(arg.Chain)
	ev := &Event{ID: NewID(), Name: arg.Name, Version: arg.Version, Payload: arg.Payload, OriginKind: arg.OriginKind, OriginID: arg.OriginID, Chain: arg.Chain}
	ev.OccurredAt = settings.FormatDBTime(time.Now().UTC())
	res, err := s.DB.SQL.ExecContext(ctx, "INSERT INTO domain_event (id, name, version, payload, origin_kind, origin_id, chain, occurred_at) VALUES (?,?,?,?,?,?,?,?)", ev.ID, ev.Name, ev.Version, string(rawPayload), ev.OriginKind, nullStr(ev.OriginID), string(rawChain), ev.OccurredAt)
	if err != nil {
		return nil, err
	}
	ev.Seq, _ = res.LastInsertId()
	return ev, nil
}

func nullStr(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

func (s *Store) List(ctx context.Context, afterSeq int64, limit int) ([]Event, error) {
	if limit < 1 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.DB.SQL.QueryContext(ctx, "SELECT seq, id, name, version, payload, origin_kind, origin_id, chain, occurred_at FROM domain_event WHERE seq > ? ORDER BY seq LIMIT ?", afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Event
	for rows.Next() {
		var ev Event
		var payload, chain string
		var originID sql.NullString
		if err := rows.Scan(&ev.Seq, &ev.ID, &ev.Name, &ev.Version, &payload, &ev.OriginKind, &originID, &chain, &ev.OccurredAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(payload), &ev.Payload)
		_ = json.Unmarshal([]byte(chain), &ev.Chain)
		if originID.Valid {
			v := originID.String
			ev.OriginID = &v
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

type Consumer struct {
	ConsumerID    string
	EventName     string
	Cursor        int64
	Attempts      int
	NextAttemptAt *string
	LastError     *string
	LastSeenAt    string
	EventNames    []string
}

func (s *Store) RegisterConsumer(ctx context.Context, id, name string, names []string) error {
	if name == "" && len(names) > 0 {
		name = names[0]
	}
	if len(names) == 0 && name != "" {
		names = []string{name}
	}
	raw, _ := json.Marshal(names)
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, "INSERT INTO event_consumer (consumer_id, event_name, cursor, attempts, next_attempt_at, last_error, last_seen_at, event_names) VALUES (?,?,0,0,NULL,NULL,?,?) ON CONFLICT(consumer_id) DO UPDATE SET event_name=excluded.event_name, last_seen_at=excluded.last_seen_at, event_names=excluded.event_names", id, name, now, string(raw))
	return err
}

func (s *Store) GetConsumer(ctx context.Context, id string) (*Consumer, error) {
	row := s.DB.SQL.QueryRowContext(ctx, "SELECT consumer_id, event_name, cursor, attempts, next_attempt_at, last_error, last_seen_at, event_names FROM event_consumer WHERE consumer_id = ?", id)
	var c Consumer
	var next, lastErr sql.NullString
	var names string
	err := row.Scan(&c.ConsumerID, &c.EventName, &c.Cursor, &c.Attempts, &next, &lastErr, &c.LastSeenAt, &names)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if next.Valid {
		v := next.String
		c.NextAttemptAt = &v
	}
	if lastErr.Valid {
		v := lastErr.String
		c.LastError = &v
	}
	_ = json.Unmarshal([]byte(names), &c.EventNames)
	return &c, nil
}

func (s *Store) AdvanceCursor(ctx context.Context, id string, seq int64) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, "UPDATE event_consumer SET cursor = ?, attempts = 0, next_attempt_at = NULL, last_error = NULL, last_seen_at = ? WHERE consumer_id = ?", seq, now, id)
	return err
}

func (s *Store) FailConsumer(ctx context.Context, id string, seq int64, msg string, next time.Time) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, "UPDATE event_consumer SET cursor = ?, attempts = attempts + 1, last_error = ?, next_attempt_at = ?, last_seen_at = ? WHERE consumer_id = ?", seq, msg, settings.FormatDBTime(next), now, id)
	return err
}

type DeadLetter struct {
	ID         int64
	ConsumerID string
	EventSeq   int64
	EventID    string
	EventName  string
	Error      string
	Attempts   int
	CreatedAt  string
	ResolvedAt *string
	Resolution *string
}

func (s *Store) DeadLetter(ctx context.Context, consumerID string, ev *Event, msg string, attempts int) (int64, error) {
	now := settings.FormatDBTime(time.Now().UTC())
	res, err := s.DB.SQL.ExecContext(ctx, "INSERT INTO event_dead_letter (consumer_id, event_seq, event_id, event_name, error, attempts, created_at) VALUES (?,?,?,?,?,?,?)", consumerID, ev.Seq, ev.ID, ev.Name, msg, attempts, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) ResolveDeadLetter(ctx context.Context, id int64, resolution string) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, "UPDATE event_dead_letter SET resolved_at = ?, resolution = ? WHERE id = ? AND resolved_at IS NULL", now, resolution, id)
	return err
}
