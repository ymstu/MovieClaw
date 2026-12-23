package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func insertDriveAccount(t *testing.T, app *App, backend, name, method string) int64 {
	t.Helper()
	now := "2026-01-02 03:04:05.000000"
	res, err := app.DB.SQL.Exec(`
INSERT INTO drive_account (created_at, updated_at, backend, remote_user_id, name, credentials, login_method,
  login_detail, status, status_message, status_until, qps, daily_budget, read_slots, vip, quota_total, quota_used,
  profile_at, change_cursor)
VALUES (?, ?, ?, ?, ?, 'enc::secret', ?, NULL, 'ok', NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`,
		now, now, backend, "u-"+name, name, method)
	if err != nil {
		t.Fatalf("insert drive_account: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestDrivesDormantStatusSettingsAndLibraryFields(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/drives/backends", "", nil, admin...)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) == "" {
		t.Fatalf("backends status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if items, ok := body["data"].([]any); !ok || len(items) != 0 {
		t.Fatalf("backends data=%v", body["data"])
	}
	status := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/drives/status", "", nil, admin...))
	if status["active"] != false || status["accounts"].(float64) != 0 {
		t.Fatalf("status=%v", status)
	}
	settings := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/drives/settings", "", nil, admin...))
	if settings["remove_download_tasks"] != true {
		t.Fatalf("default settings=%v", settings)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/drives/settings", `{"remove_download_tasks":false}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("put settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["remove_download_tasks"] != false || decodeJSON(t, rec)["message"] != "已保存" {
		t.Fatalf("put settings body=%s", rec.Body.String())
	}
	if got := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/drives/settings", "", nil, admin...)); got["remove_download_tasks"] != false {
		t.Fatalf("persisted settings=%v", got)
	}
	if rec := doRequest(t, app, http.MethodPut, "/api/v1/drives/settings", `{"remove_download_tasks":"no"}`, nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	// null/omitted leaves the stored value alone.
	if rec := doRequest(t, app, http.MethodPut, "/api/v1/drives/settings", `{}`, nil, admin...); rec.Code != http.StatusOK || dataMap(t, rec)["remove_download_tasks"] != false {
		t.Fatalf("noop settings status=%d body=%s", rec.Code, rec.Body.String())
	}

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/drives/status", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member status=%d body=%s", rec.Code, rec.Body.String())
	} else if _, _, key := errorFields(t, rec); key != "errors.auth.adminRequired" {
		t.Fatalf("member error key=%s", key)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/drives/status", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Libraries keep the drive extension fields null while drive is dormant.
	root := t.TempDir()
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		fmt.Sprintf(`{"name":"电影","kind":"movie","root_paths":[%q]}`, root), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create library status=%d body=%s", rec.Code, rec.Body.String())
	}
	created := dataMap(t, rec)
	if created["cloud_folders"] != nil || created["cloud_upload"] != nil {
		t.Fatalf("created library cloud=%v %v", created["cloud_folders"], created["cloud_upload"])
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries", "", nil, admin...)
	list, _ := decodeJSON(t, rec)["data"].([]any)
	for _, raw := range list {
		lib := raw.(map[string]any)
		if lib["cloud_folders"] != nil || lib["cloud_upload"] != nil {
			t.Fatalf("listed library cloud=%v", lib)
		}
	}
	detail := dataMap(t, doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d", int64(created["id"].(float64))), "", nil, admin...))
	if detail["cloud_folders"] != nil {
		t.Fatalf("detail cloud=%v", detail["cloud_folders"])
	}
}

func TestDrivesAccountsListUpdateAndDelete(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	id := insertDriveAccount(t, app, "115", "网盘A", "scan")
	if _, err := app.DB.SQL.Exec(`
UPDATE drive_account SET login_detail='小程序端', status='rate_limited', status_message='太频繁',
  status_until='2026-01-02 04:00:00.000000', qps=5.5, daily_budget=800, read_slots=4, vip='VIP',
  quota_total=1000, quota_used=400, profile_at='2026-01-02 03:30:00.000000' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	cookieID := insertDriveAccount(t, app, "115", "网页盘", "cookie")

	status := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/drives/status", "", nil, admin...))
	if status["accounts"].(float64) != 2 {
		t.Fatalf("status=%v", status)
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/drives/accounts", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	raw := decodeJSON(t, rec)["data"].([]any)
	if len(raw) != 2 {
		t.Fatalf("accounts=%v", raw)
	}
	first := raw[0].(map[string]any)
	if first["id"].(float64) != float64(id) || first["backend"] != "115" || first["backend_title"] != "115" ||
		first["backend_available"] != false || first["accent_color"] != "" || first["login_method"] != "scan" ||
		first["login_detail"] != "小程序端" || first["status"] != "rate_limited" || first["status_message"] != "太频繁" ||
		first["qps"].(float64) != 5.5 || first["daily_budget"].(float64) != 800 || first["read_slots"].(float64) != 4 ||
		first["qps_custom"] != true || first["daily_budget_custom"] != true || first["read_slots_custom"] != true ||
		first["used_today"].(float64) != 0 || first["vip"] != "VIP" || first["quota_total"].(float64) != 1000 ||
		first["quota_used"].(float64) != 400 || first["status_until"] != "2026-01-02T04:00:00+00:00" ||
		first["profile_at"] != "2026-01-02T03:30:00+00:00" || first["created_at"] != "2026-01-02T03:04:05+00:00" {
		t.Fatalf("first account=%v", first)
	}
	if strings.Contains(rec.Body.String(), "credentials") || strings.Contains(rec.Body.String(), "enc::secret") {
		t.Fatalf("credentials leaked: %s", rec.Body.String())
	}
	second := raw[1].(map[string]any)
	if second["login_detail"] != "网页端" || second["qps"].(float64) != 1 || second["daily_budget"].(float64) != 5000 ||
		second["read_slots"].(float64) != 2 || second["qps_custom"] != false || second["status"] != "ok" {
		t.Fatalf("second account=%v", second)
	}

	url := fmt.Sprintf("/api/v1/drives/accounts/%d", id)
	rec = doRequest(t, app, http.MethodPatch, url, `{"name":"  新名字  ","qps":8,"daily_budget":2000,"read_slots":6}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	changed := dataMap(t, rec)
	if changed["name"] != "新名字" || changed["qps"].(float64) != 8 || changed["daily_budget"].(float64) != 2000 ||
		changed["read_slots"].(float64) != 6 || decodeJSON(t, rec)["message"] != "已保存" {
		t.Fatalf("patched=%v", changed)
	}
	rec = doRequest(t, app, http.MethodPatch, url, `{"reset":["qps","daily_budget","read_slots"],"unknown":1}`, nil, admin...)
	reset := dataMap(t, rec)
	if reset["qps"].(float64) != 1 || reset["daily_budget"].(float64) != 5000 || reset["read_slots"].(float64) != 2 ||
		reset["qps_custom"] != false || reset["daily_budget_custom"] != false || reset["read_slots_custom"] != false {
		t.Fatalf("reset=%v", reset)
	}
	longName := strings.Repeat("名", 70)
	rec = doRequest(t, app, http.MethodPatch, url, fmt.Sprintf(`{"name":%q}`, longName), nil, admin...)
	if got := dataMap(t, rec)["name"].(string); len([]rune(got)) != 60 {
		t.Fatalf("truncated name len=%d", len([]rune(got)))
	}

	for _, tc := range []struct {
		body string
		key  string
	}{
		{`{"name":"   "}`, "errors.driveLogin.nameRequired"},
		{`{"qps":0}`, "errors.driveLogin.invalidRate"},
		{`{"qps":20.1}`, "errors.driveLogin.invalidRate"},
		{`{"daily_budget":99}`, "errors.driveLogin.invalidBudget"},
		{`{"daily_budget":1000001}`, "errors.driveLogin.invalidBudget"},
		{`{"read_slots":0}`, "errors.driveLogin.invalidSlots"},
		{`{"read_slots":11}`, "errors.driveLogin.invalidSlots"},
	} {
		rec := doRequest(t, app, http.MethodPatch, url, tc.body, nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("patch %s status=%d body=%s", tc.body, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != tc.key {
			t.Fatalf("patch %s key=%s want=%s", tc.body, key, tc.key)
		}
	}
	for _, body := range []string{`{"qps":"fast"}`, `{"daily_budget":1.5}`, `{"reset":"qps"}`, `{"reset":[1]}`, `{"name":1}`} {
		if rec := doRequest(t, app, http.MethodPatch, url, body, nil, admin...); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid patch %s status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}
	if rec := doRequest(t, app, http.MethodPatch, "/api/v1/drives/accounts/9999", `{"name":"x"}`, nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("missing patch status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Deleting an account in use is refused with the library names.
	now := "2026-01-02 03:04:05.000000"
	if _, err := app.DB.SQL.Exec(`
INSERT INTO library_cloud_folder (created_at, updated_at, library_id, account_id, remote_dir_id, display_path, local_dir, is_primary, sort_order, dir_ids)
VALUES (?, ?, 1, ?, 'd1', '/电影', '/tmp/cloud', 0, 0, '[]')`, now, now, id); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodDelete, url, "", nil, admin...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("in-use delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.driveLogin.inUse" {
		t.Fatalf("in-use delete key=%s", key)
	}
	if _, err := app.DB.SQL.Exec(`DELETE FROM library_cloud_folder WHERE account_id=?`, id); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodDelete, url, "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["removed"] != true || decodeJSON(t, rec)["message"] != "已移除" {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodDelete, url, "", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cookieID <= 0 {
		t.Fatal("missing cookie account")
	}
}

func TestDrivesBackendUnavailableAndValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	id := insertDriveAccount(t, app, "open", "开放盘", "form")
	url := fmt.Sprintf("/api/v1/drives/accounts/%d", id)

	for _, tc := range []struct {
		method, path, body string
		status             int
		key                string
	}{
		{http.MethodGet, url + "/dirs", "", http.StatusConflict, "errors.driveLogin.backendUnavailable"},
		{http.MethodPost, url + "/refresh", "", http.StatusConflict, "errors.driveLogin.backendUnavailable"},
		{http.MethodGet, "/api/v1/drives/accounts/9999/dirs", "", http.StatusNotFound, "errors.drives.accountMissing"},
		{http.MethodPost, "/api/v1/drives/accounts/9999/refresh", "", http.StatusNotFound, "errors.drives.accountMissing"},
		{http.MethodPost, "/api/v1/drives/accounts/cookie", `{"backend":"115","cookie":"UID=u1"}`, http.StatusConflict, "errors.driveLogin.backendUnavailable"},
		{http.MethodPost, "/api/v1/drives/accounts/form", `{"backend":"open","values":{"client_id":"a"}}`, http.StatusConflict, "errors.driveLogin.backendUnavailable"},
		{http.MethodPost, "/api/v1/drives/logins", `{"backend":"115","options":{"device":"mini"}}`, http.StatusConflict, "errors.driveLogin.backendUnavailable"},
		{http.MethodGet, "/api/v1/drives/logins/nope", "", http.StatusNotFound, "errors.drives.loginExpired"},
	} {
		rec := doRequest(t, app, tc.method, tc.path, tc.body, nil, admin...)
		if rec.Code != tc.status {
			t.Fatalf("%s %s status=%d want=%d body=%s", tc.method, tc.path, rec.Code, tc.status, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != tc.key {
			t.Fatalf("%s %s key=%s want=%s", tc.method, tc.path, key, tc.key)
		}
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/drives/logins", `{"backend":"nope"}`, nil, admin...)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "没有安装能连接「nope」网盘的存储插件") {
		t.Fatalf("backend unavailable body=%s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/drives/logins/nope", "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["cancelled"] != true {
		t.Fatalf("cancel login status=%d body=%s", rec.Code, rec.Body.String())
	}

	for _, tc := range []struct {
		path, body string
	}{
		{"/api/v1/drives/accounts/cookie", `{"backend":"115"}`},
		{"/api/v1/drives/accounts/cookie", `{"cookie":"a=b"}`},
		{"/api/v1/drives/accounts/form", `{"backend":"open"}`},
		{"/api/v1/drives/accounts/form", `{"backend":"open","values":[]}`},
		{"/api/v1/drives/logins", `{}`},
		{"/api/v1/drives/logins", `{"backend":"115","options":{"x":1}}`},
		{"/api/v1/drives/logins", `{"backend":"115","relogin":"x"}`},
		{"/api/v1/drives/accounts/cookie", `not-json`},
	} {
		if rec := doRequest(t, app, http.MethodPost, tc.path, tc.body, nil, admin...); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid %s %s status=%d body=%s", tc.path, tc.body, rec.Code, rec.Body.String())
		}
	}
	// English error text follows Accept-Language.
	rec = doRequest(t, app, http.MethodGet, url+"/dirs", "", map[string]string{"Accept-Language": "en"}, admin...)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "No storage plugin is installed for the “open” cloud drive") {
		t.Fatalf("english conflict body=%s", rec.Body.String())
	}
}
