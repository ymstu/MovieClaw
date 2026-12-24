package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

var tipIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

type tipEventView struct {
	EventID string `json:"event_id"`
	Count   int64  `json:"count"`
	FirstAt string `json:"first_at"`
	LastAt  string `json:"last_at"`
}

type tipRecordView struct {
	TipID             string  `json:"tip_id"`
	DisplayCount      int64   `json:"display_count"`
	FirstDisplayedAt  *string `json:"first_displayed_at"`
	LastDisplayedAt   *string `json:"last_displayed_at"`
	InvalidatedAt     *string `json:"invalidated_at"`
	InvalidatedReason *string `json:"invalidated_reason"`
}

type tipStateView struct {
	Events []tipEventView  `json:"events"`
	Tips   []tipRecordView `json:"tips"`
}

func (a *App) registerTipsRoutes(r chi.Router) {
	r.Get("/api/v1/tips/state", a.handleTipsState)
	r.Delete("/api/v1/tips/state", a.handleTipsReset)
	r.Post("/api/v1/tips/events/{event_id}", a.handleTipDonate)
	r.Post("/api/v1/tips/{tip_id}/displays", a.handleTipDisplay)
	r.Post("/api/v1/tips/{tip_id}/invalidate", a.handleTipInvalidate)
}

func (a *App) validateTipPathID(w http.ResponseWriter, r *http.Request, locale, param, name string) (string, bool) {
	raw := chi.URLParam(r, param)
	if !tipIDPattern.MatchString(raw) {
		validationError(w, r, locale, []map[string]any{
			detail("string_pattern_mismatch", []string{"path", name}, "String should match pattern '^[a-z0-9][a-z0-9._-]{0,63}$'", raw),
		})
		return "", false
	}
	return raw, true
}

func (a *App) loadTipEvent(ctx context.Context, owner int64, eventID string) (tipEventView, error) {
	var v tipEventView
	var first, last string
	err := a.DB.SQL.QueryRowContext(ctx,
		`SELECT event_id, count, first_at, last_at FROM tip_event WHERE member_id = ? AND event_id = ?`,
		owner, eventID,
	).Scan(&v.EventID, &v.Count, &first, &last)
	if err != nil {
		return tipEventView{}, err
	}
	v.FirstAt = formatAPIRaw(first)
	v.LastAt = formatAPIRaw(last)
	return v, nil
}

func (a *App) loadTipRecord(ctx context.Context, owner int64, tipID string) (tipRecordView, error) {
	var v tipRecordView
	var first, last, invalidatedAt, reason sql.NullString
	err := a.DB.SQL.QueryRowContext(ctx,
		`SELECT tip_id, display_count, first_displayed_at, last_displayed_at, invalidated_at, invalidated_reason
		 FROM tip_record WHERE member_id = ? AND tip_id = ?`,
		owner, tipID,
	).Scan(&v.TipID, &v.DisplayCount, &first, &last, &invalidatedAt, &reason)
	if err != nil {
		return tipRecordView{}, err
	}
	if first.Valid && strings.TrimSpace(first.String) != "" {
		s := formatAPIRaw(first.String)
		v.FirstDisplayedAt = &s
	}
	if last.Valid && strings.TrimSpace(last.String) != "" {
		s := formatAPIRaw(last.String)
		v.LastDisplayedAt = &s
	}
	if invalidatedAt.Valid && strings.TrimSpace(invalidatedAt.String) != "" {
		s := formatAPIRaw(invalidatedAt.String)
		v.InvalidatedAt = &s
	}
	if reason.Valid && reason.String != "" {
		s := reason.String
		v.InvalidatedReason = &s
	}
	return v, nil
}

func (a *App) donateTipEvent(ctx context.Context, owner int64, eventID string) (tipEventView, error) {
	now := settings.FormatDBTime(nowUTC())
	_, err := a.DB.SQL.ExecContext(ctx, `
INSERT INTO tip_event (created_at, updated_at, member_id, event_id, count, first_at, last_at)
VALUES (?, ?, ?, ?, 1, ?, ?)
ON CONFLICT(member_id, event_id) DO UPDATE SET
	count = tip_event.count + 1,
	last_at = excluded.last_at,
	updated_at = excluded.updated_at`,
		now, now, owner, eventID, now, now)
	if err != nil {
		return tipEventView{}, err
	}
	return a.loadTipEvent(ctx, owner, eventID)
}

func (a *App) recordTipDisplay(ctx context.Context, owner int64, tipID string) (tipRecordView, error) {
	now := settings.FormatDBTime(nowUTC())
	_, err := a.DB.SQL.ExecContext(ctx, `
INSERT INTO tip_record (created_at, updated_at, member_id, tip_id, display_count, first_displayed_at, last_displayed_at)
VALUES (?, ?, ?, ?, 1, ?, ?)
ON CONFLICT(member_id, tip_id) DO UPDATE SET
	display_count = tip_record.display_count + 1,
	first_displayed_at = COALESCE(tip_record.first_displayed_at, excluded.first_displayed_at),
	last_displayed_at = excluded.last_displayed_at,
	updated_at = excluded.updated_at`,
		now, now, owner, tipID, now, now)
	if err != nil {
		return tipRecordView{}, err
	}
	return a.loadTipRecord(ctx, owner, tipID)
}

func (a *App) invalidateTip(ctx context.Context, owner int64, tipID, reason string) (tipRecordView, error) {
	now := settings.FormatDBTime(nowUTC())
	_, err := a.DB.SQL.ExecContext(ctx, `
INSERT INTO tip_record (created_at, updated_at, member_id, tip_id, display_count, invalidated_at, invalidated_reason)
VALUES (?, ?, ?, ?, 0, ?, ?)
ON CONFLICT(member_id, tip_id) DO UPDATE SET
	invalidated_at = excluded.invalidated_at,
	invalidated_reason = excluded.invalidated_reason,
	updated_at = excluded.updated_at
WHERE tip_record.invalidated_at IS NULL`,
		now, now, owner, tipID, now, reason)
	if err != nil {
		return tipRecordView{}, err
	}
	return a.loadTipRecord(ctx, owner, tipID)
}

func (a *App) handleTipsState(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	owner := p.OwnerID()
	state := tipStateView{Events: []tipEventView{}, Tips: []tipRecordView{}}

	eventRows, err := a.DB.SQL.QueryContext(ctx,
		`SELECT event_id, count, first_at, last_at FROM tip_event WHERE member_id = ? ORDER BY id`, owner)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for eventRows.Next() {
		var v tipEventView
		var first, last string
		if err := eventRows.Scan(&v.EventID, &v.Count, &first, &last); err != nil {
			_ = eventRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		v.FirstAt = formatAPIRaw(first)
		v.LastAt = formatAPIRaw(last)
		state.Events = append(state.Events, v)
	}
	if err := eventRows.Err(); err != nil {
		_ = eventRows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = eventRows.Close()

	tipRows, err := a.DB.SQL.QueryContext(ctx,
		`SELECT tip_id, display_count, first_displayed_at, last_displayed_at, invalidated_at, invalidated_reason
		 FROM tip_record WHERE member_id = ? ORDER BY id`, owner)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for tipRows.Next() {
		var v tipRecordView
		var first, last, invalidatedAt, reason sql.NullString
		if err := tipRows.Scan(&v.TipID, &v.DisplayCount, &first, &last, &invalidatedAt, &reason); err != nil {
			_ = tipRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		if first.Valid && strings.TrimSpace(first.String) != "" {
			s := formatAPIRaw(first.String)
			v.FirstDisplayedAt = &s
		}
		if last.Valid && strings.TrimSpace(last.String) != "" {
			s := formatAPIRaw(last.String)
			v.LastDisplayedAt = &s
		}
		if invalidatedAt.Valid && strings.TrimSpace(invalidatedAt.String) != "" {
			s := formatAPIRaw(invalidatedAt.String)
			v.InvalidatedAt = &s
		}
		if reason.Valid && reason.String != "" {
			s := reason.String
			v.InvalidatedReason = &s
		}
		state.Tips = append(state.Tips, v)
	}
	if err := tipRows.Err(); err != nil {
		_ = tipRows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = tipRows.Close()

	writeOK(w, state, "success")
}

func (a *App) handleTipDonate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	eventID, ok := a.validateTipPathID(w, r, locale, "event_id", "event_id")
	if !ok {
		return
	}
	v, err := a.donateTipEvent(ctx, p.OwnerID(), eventID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, v, "success")
}

func (a *App) handleTipDisplay(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	tipID, ok := a.validateTipPathID(w, r, locale, "tip_id", "tip_id")
	if !ok {
		return
	}
	v, err := a.recordTipDisplay(ctx, p.OwnerID(), tipID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, v, "success")
}

func (a *App) handleTipInvalidate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	tipID, ok := a.validateTipPathID(w, r, locale, "tip_id", "tip_id")
	if !ok {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	reason := "action_performed"
	trimmed := strings.TrimSpace(string(body))
	if trimmed != "" && trimmed != "null" {
		var raw any
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&raw); err != nil {
			jsonInvalid(w, r, locale)
			return
		}
		obj, ok := raw.(map[string]any)
		if !ok {
			validationError(w, r, locale, []map[string]any{
				detail("model_attributes_type", []string{"body"}, "Input should be a valid dictionary or object to extract fields from", raw),
			})
			return
		}
		if v, present := obj["reason"]; present {
			s, ok := v.(string)
			if !ok {
				validationError(w, r, locale, []map[string]any{
					detail("string_type", []string{"body", "reason"}, "Input should be a valid string", v),
				})
				return
			}
			n := utf8.RuneCountInString(s)
			if n < 1 {
				validationError(w, r, locale, []map[string]any{
					detail("string_too_short", []string{"body", "reason"}, "String should have at least 1 character", s),
				})
				return
			}
			if n > 64 {
				validationError(w, r, locale, []map[string]any{
					detail("string_too_long", []string{"body", "reason"}, "String should have at most 64 characters", s),
				})
				return
			}
			reason = s
		}
	}
	v, err := a.invalidateTip(ctx, p.OwnerID(), tipID, reason)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, v, "success")
}

func (a *App) handleTipsReset(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	owner := p.OwnerID()
	tx, err := a.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "DELETE FROM tip_event WHERE member_id = ?", owner); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM tip_record WHERE member_id = ?", owner); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, nil, i18n.T(locale, "settings.tips.reset", nil))
}
