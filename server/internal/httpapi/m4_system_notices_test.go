package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func insertNoticeRow(t *testing.T, app *App, id int64, dedupeKey, severity, source, title, message, titleKey, messageKey, params, payload, status, createdAt, updatedAt string) {
	t.Helper()
	_, err := app.DB.SQL.Exec(`INSERT INTO system_notice
		(id, created_at, updated_at, dedupe_key, severity, source, title, message, payload, status, resolved_at, message_key, message_params, title_key)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?)`,
		id, createdAt, updatedAt, dedupeKey, severity, source, title, message, payload, status,
		noticeNullIfEmpty(messageKey), params, noticeNullIfEmpty(titleKey))
	if err != nil {
		t.Fatal(err)
	}
}

func noticeNullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func waitNotices(t *testing.T, app *App, admin []*http.Cookie, desc string, pred func([]any) bool) []any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec := doRequest(t, app, http.MethodGet, "/api/v1/system/notices", "", nil, admin...)
		if rec.Code == http.StatusOK {
			list, _ := decodeJSON(t, rec)["data"].([]any)
			if pred(list) {
				return list
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSystemNoticesListOrderingLocalizationAndDismiss(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	insertNoticeRow(t, app, 1, "downloader:1", "error", "downloader", "", "", "notify.downloader.connectionTitle", "notify.downloader.connectionBody",
		`{"name":"qb","reason":"boom"}`, `{"downloader_id":1}`, "active", "2026-01-02 10:00:00.000000", "2026-01-02 10:00:00.000000")
	insertNoticeRow(t, app, 2, "legacy:2", "warning", "system", "旧标题", "旧消息", "", "",
		`{}`, `{"key":"v"}`, "active", "2026-01-03 10:00:00.000000", "2026-01-03 10:00:00.000000")
	insertNoticeRow(t, app, 3, "downloader:3", "error", "downloader", "", "", "notify.downloader.connectionTitle", "notify.downloader.connectionBody",
		`{"name":"qb3","reason":"down"}`, `{"downloader_id":3}`, "active", "2026-01-04 10:00:00.000000", "2026-01-04 10:00:00.000000")
	insertNoticeRow(t, app, 4, "resolved:4", "error", "system", "resolved", "resolved", "", "", `{}`, `{}`, "resolved", "2026-01-05 10:00:00.000000", "2026-01-05 10:00:00.000000")

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/system/notices", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member notices status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/system/notices", "", map[string]string{"Accept-Language": "zh-Hans"}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("notices status=%d body=%s", rec.Code, rec.Body.String())
	}
	list := decodeJSON(t, rec)["data"].([]any)
	if len(list) != 3 {
		t.Fatalf("active notices=%v", list)
	}
	if list[0].(map[string]any)["id"] != 3.0 || list[1].(map[string]any)["id"] != 1.0 || list[2].(map[string]any)["id"] != 2.0 {
		t.Fatalf("notice order=%v", list)
	}
	first := list[0].(map[string]any)
	if first["severity"] != "error" || first["source"] != "downloader" || first["title_key"] != "notify.downloader.connectionTitle" ||
		first["message_key"] != "notify.downloader.connectionBody" || first["title"] != "下载器「qb3」连接失败" ||
		!strings.Contains(first["message"].(string), "下载器「qb3」连接测试失败：down") {
		t.Fatalf("localized notice=%v", first)
	}
	if params := first["message_params"].(map[string]any); params["name"] != "qb3" || params["reason"] != "down" {
		t.Fatalf("message_params=%v", params)
	}
	if payload := first["payload"].(map[string]any); payload["downloader_id"] != 3.0 {
		t.Fatalf("payload=%v", payload)
	}
	if first["created_at"] == nil || first["updated_at"] == nil {
		t.Fatalf("timestamps missing: %v", first)
	}
	legacy := list[2].(map[string]any)
	if legacy["title"] != "旧标题" || legacy["message"] != "旧消息" || legacy["title_key"] != nil || legacy["message_key"] != nil {
		t.Fatalf("legacy notice=%v", legacy)
	}
	if payload := legacy["payload"].(map[string]any); payload["key"] != "v" {
		t.Fatalf("legacy payload=%v", payload)
	}

	// English readers get localized stored messages without rewriting the row.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/system/notices", "", map[string]string{"Accept-Language": "en"}, admin...)
	enList := decodeJSON(t, rec)["data"].([]any)
	enFirst := enList[0].(map[string]any)
	if enFirst["title"] != "Downloader qb3 could not connect" || enFirst["message"] != "Connection test failed for downloader qb3: down" {
		t.Fatalf("english notice=%v", enFirst)
	}

	// Dismiss an active notice: hidden from list, state persisted.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/system/notices/1/dismiss", "", map[string]string{"Accept-Language": "zh-Hans"}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("dismiss status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeJSON(t, rec)["message"]; msg != "已忽略该事项" {
		t.Fatalf("dismiss message=%v", msg)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/system/notices", "", nil, admin...)
	list = decodeJSON(t, rec)["data"].([]any)
	if len(list) != 2 {
		t.Fatalf("dismissed notice still active: %v", list)
	}
	var status string
	var resolvedAt any
	if err := app.DB.SQL.QueryRow(`SELECT status, resolved_at FROM system_notice WHERE id=1`).Scan(&status, &resolvedAt); err != nil {
		t.Fatal(err)
	}
	if status != "dismissed" || resolvedAt == nil {
		t.Fatalf("dismiss state status=%s resolved=%v", status, resolvedAt)
	}
	// Dismissing again or dismissing a resolved row is idempotent.
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/system/notices/1/dismiss", "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("repeat dismiss status=%d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/system/notices/4/dismiss", "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("resolved dismiss status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/system/notices/999/dismiss", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing dismiss status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.notices.missing" {
		t.Fatalf("missing dismiss key=%s", key)
	}
}

func TestSystemNoticesDownloaderLifecycle(t *testing.T) {
	_, srv := newFakeQB(t)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	badBody := `{"name":"qb","client_type":"qbittorrent","url":"http://127.0.0.1:1"}`
	rec := doRequest(t, app, http.MethodPost, "/api/v1/downloaders", badBody, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create=%d body=%s", rec.Code, rec.Body.String())
	}
	id := int64(dataMap(t, rec)["id"].(float64))
	waitDownloaderStatus(t, app, id, "failed")
	list := waitNotices(t, app, admin, "failure notice", func(l []any) bool { return len(l) == 1 })
	notice := list[0].(map[string]any)
	noticeID := notice["id"].(float64)
	if notice["source"] != "downloader" || notice["severity"] != "error" || !strings.Contains(notice["title"].(string), "连接失败") {
		t.Fatalf("failure notice=%v", notice)
	}
	if payload := notice["payload"].(map[string]any); payload["downloader_id"] != float64(id) {
		t.Fatalf("notice payload=%v", payload)
	}

	// Repeated failures dedupe to a single row.
	for i := 0; i < 2; i++ {
		if rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/downloaders/%d/verify", id), "", nil, admin...); rec.Code != http.StatusOK {
			t.Fatalf("verify status=%d body=%s", rec.Code, rec.Body.String())
		}
		waitDownloaderStatus(t, app, id, "failed")
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/system/notices", "", nil, admin...)
	if len(decodeJSON(t, rec)["data"].([]any)) != 1 {
		t.Fatalf("repeated failures should dedupe")
	}

	// Dismiss stays silent while the problem persists.
	if rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/system/notices/%.0f/dismiss", noticeID), "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("dismiss status=%d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/downloaders/%d/verify", id), "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("verify after dismiss status=%d", rec.Code)
	}
	waitDownloaderStatus(t, app, id, "failed")
	rec = doRequest(t, app, http.MethodGet, "/api/v1/system/notices", "", nil, admin...)
	if len(decodeJSON(t, rec)["data"].([]any)) != 0 {
		t.Fatalf("dismissed notice should stay silent")
	}

	// Fixing the URL resolves the dismissed notice too.
	okBody := fmt.Sprintf(`{"name":"qb","client_type":"qbittorrent","url":"%s","username":"admin","password":"s3cret"}`, srv.URL)
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/downloaders/%d", id), okBody, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update ok=%d body=%s", rec.Code, rec.Body.String())
	}
	waitDownloaderStatus(t, app, id, "active")
	waitNotices(t, app, admin, "resolved notice", func(l []any) bool { return len(l) == 0 })
	var status string
	if err := app.DB.SQL.QueryRow(`SELECT status FROM system_notice WHERE id=?`, int64(noticeID)).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "resolved" {
		t.Fatalf("resolved status=%q", status)
	}

	// Relapse reactivates the same row.
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/downloaders/%d", id), badBody, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update bad=%d body=%s", rec.Code, rec.Body.String())
	}
	waitDownloaderStatus(t, app, id, "failed")
	list = waitNotices(t, app, admin, "reactivated notice", func(l []any) bool { return len(l) == 1 })
	if list[0].(map[string]any)["id"] != noticeID {
		t.Fatalf("reactivated notice id=%v want %v", list[0].(map[string]any)["id"], noticeID)
	}

	// Deleting the downloader resolves its notice.
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/downloaders/%d", id), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete downloader status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitNotices(t, app, admin, "deleted downloader notice", func(l []any) bool { return len(l) == 0 })
}
