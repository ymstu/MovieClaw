package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

type noticeRow struct {
	ID            int64
	CreatedAt     string
	UpdatedAt     string
	Severity      string
	Source        string
	Title         string
	Message       string
	TitleKey      sql.NullString
	MessageKey    sql.NullString
	MessageParams sql.NullString
	Payload       sql.NullString
}

type noticeView struct {
	ID            int64          `json:"id"`
	Severity      string         `json:"severity"`
	Source        string         `json:"source"`
	Title         string         `json:"title"`
	Message       string         `json:"message"`
	TitleKey      any            `json:"title_key"`
	MessageKey    any            `json:"message_key"`
	MessageParams map[string]any `json:"message_params"`
	Payload       map[string]any `json:"payload"`
	CreatedAt     any            `json:"created_at"`
	UpdatedAt     any            `json:"updated_at"`
}

func (a *App) registerSystemNoticeRoutes(r chi.Router) {
	r.Get("/api/v1/system/notices", a.handleNoticesList)
	r.Post("/api/v1/system/notices/{notice_id}/dismiss", a.handleNoticeDismiss)
}

func renderNoticeSourceMessage(text, key string, params map[string]any) string {
	if key == "" {
		return text
	}
	if _, ok := i18n.Messages("zh-Hans")[key]; !ok {
		return text
	}
	return i18n.T("zh-Hans", key, resolveStoredParams("zh-Hans", params))
}

func noticeJSONText(v any) string {
	if v == nil {
		return "{}"
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// upsertNotice mirrors services.system_notice.upsert_notice: one row per
// dedupe_key, dismissed rows stay silent, resolved rows reactivate.
func (a *App) upsertNotice(ctx context.Context, dedupeKey, severity, source, title, message, titleKey, messageKey string, params, payload map[string]any) error {
	if params == nil {
		params = map[string]any{}
	}
	if payload == nil {
		payload = map[string]any{}
	}
	title = renderNoticeSourceMessage(title, titleKey, params)
	message = renderNoticeSourceMessage(message, messageKey, params)
	var titleKeyVal, messageKeyVal any
	if titleKey != "" {
		titleKeyVal = titleKey
	}
	if messageKey != "" {
		messageKeyVal = messageKey
	}
	paramsJSON := noticeJSONText(params)
	payloadJSON := noticeJSONText(payload)
	now := settings.FormatDBTime(nowUTC())

	var id int64
	var status string
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT id, status FROM system_notice WHERE dedupe_key = ?`, dedupeKey).Scan(&id, &status)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = a.DB.SQL.ExecContext(ctx, `INSERT INTO system_notice
			(created_at, updated_at, dedupe_key, severity, source, title, message, payload, status, resolved_at, message_key, message_params, title_key)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'active', NULL, ?, ?, ?)`,
			now, now, dedupeKey, severity, source, title, message, payloadJSON, messageKeyVal, paramsJSON, titleKeyVal)
		return err
	}
	if err != nil {
		return err
	}
	if status == "dismissed" {
		return nil
	}
	_, err = a.DB.SQL.ExecContext(ctx, `UPDATE system_notice SET
		severity = ?, title = ?, message = ?, title_key = ?, message_key = ?, message_params = ?, payload = ?,
		status = 'active', resolved_at = NULL, updated_at = ?
		WHERE id = ?`,
		severity, title, message, titleKeyVal, messageKeyVal, paramsJSON, payloadJSON, now, id)
	return err
}

func (a *App) resolveNotices(ctx context.Context, dedupeKey string) error {
	now := settings.FormatDBTime(nowUTC())
	_, err := a.DB.SQL.ExecContext(ctx, `UPDATE system_notice SET status = 'resolved', resolved_at = ?, updated_at = ?
		WHERE dedupe_key = ? AND status != 'resolved'`, now, now, dedupeKey)
	return err
}

func (a *App) handleNoticesList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	rows, err := a.DB.SQL.QueryContext(r.Context(), `SELECT id, created_at, updated_at, severity, source, title, message,
		title_key, message_key, message_params, payload FROM system_notice WHERE status = 'active'`)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = rows.Close() }()
	list := make([]noticeRow, 0)
	for rows.Next() {
		var row noticeRow
		if err := rows.Scan(&row.ID, &row.CreatedAt, &row.UpdatedAt, &row.Severity, &row.Source,
			&row.Title, &row.Message, &row.TitleKey, &row.MessageKey, &row.MessageParams, &row.Payload); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	// Stable sorts mirror Python: newest first, then error group first.
	sort.SliceStable(list, func(i, j int) bool { return list[i].UpdatedAt > list[j].UpdatedAt })
	sort.SliceStable(list, func(i, j int) bool { return list[i].Severity == "error" && list[j].Severity != "error" })
	out := make([]noticeView, 0, len(list))
	for _, row := range list {
		params := map[string]any{}
		if row.MessageParams.Valid && strings.TrimSpace(row.MessageParams.String) != "" {
			if parsed := parseJSONObjectRaw(row.MessageParams.String); parsed != nil {
				params = parsed
			}
		}
		payload := map[string]any{}
		if row.Payload.Valid && strings.TrimSpace(row.Payload.String) != "" {
			if parsed := parseJSONObjectRaw(row.Payload.String); parsed != nil {
				payload = parsed
			}
		}
		out = append(out, noticeView{
			ID:            row.ID,
			Severity:      row.Severity,
			Source:        row.Source,
			Title:         renderStoredMessage(locale, row.Title, row.TitleKey, row.MessageParams),
			Message:       renderStoredMessage(locale, row.Message, row.MessageKey, row.MessageParams),
			TitleKey:      m3StringPtr(row.TitleKey),
			MessageKey:    m3StringPtr(row.MessageKey),
			MessageParams: params,
			Payload:       payload,
			CreatedAt:     m3APITime(row.CreatedAt),
			UpdatedAt:     m3APITime(row.UpdatedAt),
		})
	}
	writeOK(w, out, "success")
}

func (a *App) handleNoticeDismiss(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	rawID := chi.URLParam(r, "notice_id")
	noticeID, ok := int64Param(rawID)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"path", "notice_id"}, "Input should be a valid integer", rawID)})
		return
	}
	var status string
	err := a.DB.SQL.QueryRowContext(r.Context(), `SELECT status FROM system_notice WHERE id = ?`, noticeID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.notices.missing", map[string]any{"id": noticeID}))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if status == "active" {
		now := settings.FormatDBTime(nowUTC())
		if _, err := a.DB.SQL.ExecContext(r.Context(), `UPDATE system_notice SET status = 'dismissed', resolved_at = ?, updated_at = ? WHERE id = ?`, now, now, noticeID); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	writeOK(w, nil, i18n.T(locale, "notify.notices.dismissed", nil))
}
