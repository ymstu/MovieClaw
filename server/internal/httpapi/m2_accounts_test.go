package httpapi

import (
	"net/http"
	"testing"
	"time"
)

func mergeCookies(base []*http.Cookie, add []*http.Cookie) []*http.Cookie {
	out := make([]*http.Cookie, 0, len(base)+len(add))
	seen := map[string]int{}
	for _, c := range base {
		seen[c.Name] = len(out)
		out = append(out, c)
	}
	for _, c := range add {
		if i, ok := seen[c.Name]; ok {
			out[i] = c
		} else {
			seen[c.Name] = len(out)
			out = append(out, c)
		}
	}
	return out
}

func TestAccountsHTTP(t *testing.T) {
	app := newAcceptanceTestApp(t)
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/auth/accounts", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown accounts status=%d", rec.Code)
	}
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/auth/accounts", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("accounts status=%d body=%s", rec.Code, rec.Body.String())
	}
	list := decodeJSON(t, rec)["data"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["active"] != true || list[0].(map[string]any)["role"] != "admin" {
		t.Fatalf("accounts=%v", list)
	}
	// Add member account to the same browser bag.
	loginRec := doRequest(t, app, http.MethodPost, "/api/v1/auth/login", `{"username":"family","password":"family-pass-1"}`, nil, admin...)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("member login status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	bag := mergeCookies(admin, loginRec.Result().Cookies())
	rec = doRequest(t, app, http.MethodGet, "/api/v1/auth/accounts", "", nil, bag...)
	if rec.Code != http.StatusOK {
		t.Fatalf("bag status=%d body=%s", rec.Code, rec.Body.String())
	}
	list = decodeJSON(t, rec)["data"].([]any)
	if len(list) != 2 {
		t.Fatalf("bag accounts=%v", list)
	}
	first := list[0].(map[string]any)
	if first["username"] != "family" || first["active"] != true || first["role"] != "member" {
		t.Fatalf("first account=%v", first)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/auth/accounts/switch", `{"username":"ADMIN"}`, nil, bag...)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["username"] != "admin" {
		t.Fatalf("switch data=%s", rec.Body.String())
	}
	bag = mergeCookies(bag, rec.Result().Cookies())
	rec = doRequest(t, app, http.MethodPost, "/api/v1/auth/accounts/switch", `{"username":"ghost"}`, nil, bag...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("switch missing status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.auth.otherAccountExpired" {
		t.Fatalf("switch missing key=%q", key)
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/auth/accounts/switch", `{"username":""}`, nil, bag...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("switch validation status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/auth/accounts/family", "", nil, bag...)
	if rec.Code != http.StatusOK {
		t.Fatalf("remove status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["username"] != "admin" {
		t.Fatalf("remove data=%s", rec.Body.String())
	}
	bag = mergeCookies(bag, rec.Result().Cookies())
	rec = doRequest(t, app, http.MethodGet, "/api/v1/auth/accounts", "", nil, bag...)
	if rec.Code != http.StatusOK || len(decodeJSON(t, rec)["data"].([]any)) != 1 {
		t.Fatalf("after remove status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/auth/accounts/missing", "", nil, bag...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("remove missing status=%d", rec.Code)
	}
	// Removing the last account clears both cookies and returns null data.
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/auth/accounts/admin", "", nil, bag...)
	if rec.Code != http.StatusOK || decodeJSON(t, rec)["data"] != nil {
		t.Fatalf("remove last status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestDevicesHTTP(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/auth/devices", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("devices status=%d body=%s", rec.Code, rec.Body.String())
	}
	devices := decodeJSON(t, rec)["data"].([]any)
	if len(devices) == 0 {
		t.Fatal("no devices")
	}
	first := devices[0].(map[string]any)
	currentID := first["id"].(string)
	if first["current"] != true || first["kind"] != "web" || first["renamable"] != true || first["owner_username"] != "admin" {
		t.Fatalf("current device=%v", first)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/auth/devices/current", "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["id"] != currentID {
		t.Fatalf("current status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPatch, "/api/v1/auth/devices/"+currentID, `{"name":"My Browser"}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["name"] != "My Browser" {
		t.Fatalf("rename status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPatch, "/api/v1/auth/devices/"+currentID, `{"name":""}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("rename validation status=%d", rec.Code)
	}
	// Another login is a second device that can be revoked.
	other := adminCookies(t, app)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/auth/devices", "", nil, admin...)
	var otherID string
	for _, item := range decodeJSON(t, rec)["data"].([]any) {
		m := item.(map[string]any)
		if m["current"] != true {
			otherID = m["id"].(string)
		}
	}
	if otherID == "" {
		t.Fatal("missing second device")
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/auth/devices/"+otherID, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = other
	// Member cannot list all members' devices nor cleanup all.
	fam := memberCookies(t, app)
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/auth/devices?all=true", "", nil, fam...); rec.Code != http.StatusForbidden {
		t.Fatalf("member all status=%d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/auth/devices/cleanup", `{"inactive_days":30,"all":true}`, nil, fam...); rec.Code != http.StatusForbidden {
		t.Fatalf("member cleanup all status=%d", rec.Code)
	}
	// Cleanup validation and dry run (current device preserved).
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/auth/devices/cleanup", `{"inactive_days":0}`, nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("cleanup validation status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/auth/devices/cleanup", `{"inactive_days":1,"dry_run":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cleanup dry status=%d body=%s", rec.Code, rec.Body.String())
	}
	prev := formatDBNow()
	old := time.Now().UTC().Add(-48 * time.Hour).Format("2006-01-02 15:04:05.000000")
	_ = prev
	if _, err := app.DB.SQL.Exec(`INSERT INTO login_device (created_at, updated_at, member_id, kind, name, token_hash, scope) VALUES (?,?,?,?,?,?,?)`,
		old, old, 0, "cli", "Old CLI", "hash-old-cli", "full"); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/auth/devices/cleanup", `{"inactive_days":1,"dry_run":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cleanup dry status=%d body=%s", rec.Code, rec.Body.String())
	}
	items := dataMap(t, rec)["devices"].([]any)
	foundOld := false
	for _, it := range items {
		if it.(map[string]any)["name"] == "Old CLI" {
			foundOld = true
		}
	}
	if !foundOld {
		t.Fatalf("cleanup items=%v", items)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/auth/devices/cleanup", `{"inactive_days":1}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cleanup status=%d body=%s", rec.Code, rec.Body.String())
	}
	var cnt int
	_ = app.DB.SQL.QueryRow("SELECT COUNT(*) FROM login_device WHERE token_hash = 'hash-old-cli'").Scan(&cnt)
	if cnt != 0 {
		t.Fatal("old device not cleaned")
	}
	// Jellyfin player rows appear as jf-* and are read-only for rename.
	if _, err := app.DB.SQL.Exec(`INSERT INTO jellyfin_device (created_at, updated_at, token, device_id, client, device_name, version, last_seen_at, member_id) VALUES (?,?,?,?,?,?,?,?,?)`,
		formatDBNow(), formatDBNow(), "tok", "dev", "Infuse", "Living Room", "8.0", formatDBNow(), 0); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/auth/devices", "", nil, admin...)
	var jfID string
	for _, it := range decodeJSON(t, rec)["data"].([]any) {
		m := it.(map[string]any)
		if m["kind"] == "jellyfin" {
			jfID = m["id"].(string)
		}
	}
	if jfID == "" {
		t.Fatalf("no jellyfin device: %s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPatch, "/api/v1/auth/devices/"+jfID, `{"name":"Nope"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("jf rename status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/auth/devices/"+jfID, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("jf delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A member cannot manage another owner's device.
	otherID = ""
	for _, it := range decodeJSON(t, doRequest(t, app, http.MethodGet, "/api/v1/auth/devices", "", nil, admin...))["data"].([]any) {
		m := it.(map[string]any)
		if m["current"] != true {
			otherID = m["id"].(string)
		}
	}
	if otherID != "" {
		if rec := doRequest(t, app, http.MethodDelete, "/api/v1/auth/devices/"+otherID, "", nil, fam...); rec.Code != http.StatusNotFound {
			t.Fatalf("cross-owner delete status=%d", rec.Code)
		}
	}
	_ = currentID
}
