package httpapi

import (
	"net/http"
	"testing"
)

func TestMembersWriteHTTP(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	rec := doRequest(t, app, http.MethodPost, "/api/v1/members", `{"username":"newbie","password":"password123","nickname":"New"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	created := dataMap(t, rec)
	id := int64(created["id"].(float64))
	if created["username"] != "newbie" || created["allow_subscribe"] != true || created["all_libraries"] != true || created["allow_search"] != false {
		t.Fatalf("created=%v", created)
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/members", `{"username":"Admin","password":"password123"}`, nil, admin...); rec.Code != http.StatusConflict {
		t.Fatalf("admin name conflict status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/members", `{"username":"newbie","password":"password123"}`, nil, admin...); rec.Code != http.StatusConflict {
		t.Fatalf("dup name status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/members", `{"username":"x","password":"short"}`, nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("validation status=%d body=%s", rec.Code, rec.Body.String())
	}
	path := "/api/v1/members/" + itoaTest(id)
	rec = doRequest(t, app, http.MethodPut, path, `{"nickname":"Renamed","allow_search":true,"all_libraries":false,"library_ids":[1]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", rec.Code, rec.Body.String())
	}
	upd := dataMap(t, rec)
	if upd["nickname"] != "Renamed" || upd["allow_search"] != true || upd["all_libraries"] != false {
		t.Fatalf("updated=%v", upd)
	}
	if ids, _ := upd["library_ids"].([]any); len(ids) != 1 || ids[0].(float64) != 1 {
		t.Fatalf("library_ids=%v", upd["library_ids"])
	}
	rec = doRequest(t, app, http.MethodPut, path, `{"library_ids":[9999]}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing lib status=%d body=%s", rec.Code, rec.Body.String())
	}
	_, _, key := errorFields(t, rec)
	if key != "errors.members.libraryMissing" {
		t.Fatalf("key=%q", key)
	}
	rec = doRequest(t, app, http.MethodPut, path+"/status", `{"enabled":false}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["status"] != "disabled" {
		t.Fatalf("disable status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, path+"/reset-password", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	rs := dataMap(t, rec)
	if rs["username"] != "newbie" || len(rs["password"].(string)) < 8 {
		t.Fatalf("reset=%v", rs)
	}
	rec = doRequest(t, app, http.MethodPost, path+"/sign-out", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("signout status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, path+"/avatar", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("avatar status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodDelete, path, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, path, "", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("deleted get status=%d", rec.Code)
	}
}

func itoaTest(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
