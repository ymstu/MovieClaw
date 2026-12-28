package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/panquark"
)

type fakeQuarkHTTP struct {
	mu           sync.Mutex
	waitingPolls int
	pollCalls    int
}

func newFakeQuarkHTTP(t *testing.T) (*fakeQuarkHTTP, *httptest.Server) {
	t.Helper()
	f := &fakeQuarkHTTP{waitingPolls: 1}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeQuarkHTTP) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/":
		_, _ = w.Write([]byte(`{"ok":true}`))
	case "/cas/ajax/getTokenForQrcodeLogin":
		_, _ = w.Write([]byte(`{"status":2000000,"data":{"members":{"token":"tok-1"}}}`))
	case "/cas/ajax/getServiceTicketByQrcodeToken":
		f.mu.Lock()
		f.pollCalls++
		waiting := f.pollCalls <= f.waitingPolls
		f.mu.Unlock()
		if waiting {
			_, _ = w.Write([]byte(`{"status":50004001}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":2000000,"data":{"members":{"service_ticket":"ticket-1"}}}`))
	case "/account/info":
		if r.URL.Query().Get("st") != "" {
			http.SetCookie(w, &http.Cookie{Name: "__pus", Value: "pus-1", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "puus-1", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "__uid", Value: "uid-1", Path: "/"})
			_, _ = w.Write([]byte(`{"success":true,"code":"OK","data":{"nickname":"扫码用户","uid":88888}}`))
			return
		}
		if !hasPair(r.Header.Get("Cookie"), "__pus=pus-1") || !hasPair(r.Header.Get("Cookie"), "__puus=puus-1") {
			_, _ = w.Write([]byte(`{"success":true,"code":"OK","data":{}}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"code":"OK","data":{"nickname":"扫码用户","uid":88888}}`))
	case "/account/user_login_method_info", "/1/clouddrive/config", "/1/clouddrive/file/sort":
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{}}`))
	case "/1/clouddrive/auth/pc/flush":
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{}}`))
	case "/1/clouddrive/member":
		if !hasPair(r.Header.Get("Cookie"), "__pus=pus-1") || !hasPair(r.Header.Get("Cookie"), "__puus=puus-1") {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status":401,"code":31001,"message":"login required"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"member_type":"MEMBER"}}`))
	default:
		http.NotFound(w, r)
	}
}

func hasPair(header, pair string) bool {
	for _, part := range strings.Split(header, ";") {
		if strings.TrimSpace(part) == pair {
			return true
		}
	}
	return false
}

func TestQuarkStorageQRLoginAndCookieFlow(t *testing.T) {
	app := newAcceptanceTestApp(t)
	_, srv := newFakeQuarkHTTP(t)
	now := time.Now()
	app.PanQuark = panquark.NewClient(panquark.Config{
		PanBase:   srv.URL,
		DriveBase: srv.URL,
		UOPBase:   srv.URL,
		Now:       func() time.Time { return now },
	})
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/storage/providers", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("providers status=%d body=%s", rec.Code, rec.Body.String())
	}
	var providers struct {
		Data struct {
			Items []struct {
				ID      string `json:"id"`
				QRLogin bool   `json:"qr_login"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &providers); err != nil {
		t.Fatal(err)
	}
	foundQuark := false
	for _, item := range providers.Data.Items {
		if item.ID == "quark" {
			foundQuark = true
			if !item.QRLogin {
				t.Fatalf("quark descriptor missing qr_login: %s", rec.Body.String())
			}
		}
	}
	if !foundQuark {
		t.Fatalf("quark provider not listed: %s", rec.Body.String())
	}

	if rec := doRequest(t, app, http.MethodPost, "/api/v1/storage/providers/quark/qr-logins", `{}`, nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member start status=%d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/storage/providers/115/qr-logins", `{}`, nil, admin...); rec.Code != http.StatusBadRequest {
		t.Fatalf("115 start status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/storage/providers/nope/qr-logins", `{}`, nil, admin...); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown start status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodPost, "/api/v1/storage/providers/quark/qr-logins", `{"name":"扫码账号"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("start status=%d body=%s", rec.Code, rec.Body.String())
	}
	start := dataMap(t, rec)
	loginID, _ := start["login_id"].(string)
	if loginID == "" || start["status"] != "waiting" || start["expires_in"].(float64) != 180 {
		t.Fatalf("start data=%v", start)
	}
	if image, _ := start["qr_image"].(string); !strings.HasPrefix(image, "data:image/png;base64,") {
		t.Fatalf("qr_image=%q", image)
	}
	if strings.Contains(rec.Body.String(), "__pus") {
		t.Fatalf("start leaked cookie: %s", rec.Body.String())
	}

	pollURL := "/api/v1/storage/providers/quark/qr-logins/" + loginID
	rec = doRequest(t, app, http.MethodGet, pollURL, "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["status"] != "waiting" {
		t.Fatalf("early poll status=%d body=%s", rec.Code, rec.Body.String())
	}
	now = now.Add(3 * time.Second)
	rec = doRequest(t, app, http.MethodGet, pollURL, "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["status"] != "waiting" {
		t.Fatalf("waiting poll status=%d body=%s", rec.Code, rec.Body.String())
	}
	now = now.Add(3 * time.Second)
	rec = doRequest(t, app, http.MethodGet, pollURL, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("confirm poll status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "__pus") {
		t.Fatalf("confirm leaked cookie: %s", rec.Body.String())
	}
	confirmed := dataMap(t, rec)
	if confirmed["status"] != "confirmed" || confirmed["created"] != true {
		t.Fatalf("confirm data=%v", confirmed)
	}
	account, _ := confirmed["account"].(map[string]any)
	if account == nil {
		t.Fatalf("confirm missing account: %s", rec.Body.String())
	}
	accountID := int64(account["id"].(float64))
	if account["provider"] != "quark" || account["provider_name"] != "夸克网盘" ||
		account["name"] != "扫码账号" || account["user_name"] != "扫码用户" ||
		account["user_id"] != "88888" || account["status"] != "ok" {
		t.Fatalf("account=%v", account)
	}

	var count int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM storage_account`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("account count=%d err=%v", count, err)
	}
	var encrypted string
	if err := app.DB.SQL.QueryRow(`SELECT credentials_encrypted FROM storage_account WHERE id = ?`, accountID).Scan(&encrypted); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(encrypted, "enc::") || strings.Contains(encrypted, "__pus") {
		t.Fatalf("cookie not encrypted: %q", encrypted)
	}
	plain, err := app.Box.Decrypt(encrypted)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"__pus=pus-1", "__puus=puus-1", "__uid=uid-1"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("stored credentials %q missing %q", plain, want)
		}
	}

	// Repeated polling is idempotent and does not create a second account.
	rec = doRequest(t, app, http.MethodGet, pollURL, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("repeat poll status=%d body=%s", rec.Code, rec.Body.String())
	}
	repeat := dataMap(t, rec)
	repeatAccount, _ := repeat["account"].(map[string]any)
	if repeat["status"] != "confirmed" || repeatAccount == nil || int64(repeatAccount["id"].(float64)) != accountID {
		t.Fatalf("repeat poll data=%v", repeat)
	}
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM storage_account`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("repeat created account: count=%d err=%v", count, err)
	}

	// Cancelling an active login removes the session.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/storage/providers/quark/qr-logins", `{}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("second start status=%d body=%s", rec.Code, rec.Body.String())
	}
	secondID := dataMap(t, rec)["login_id"].(string)
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/storage/providers/quark/qr-logins/"+secondID, "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["cancelled"] != true {
		t.Fatalf("cancel status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/storage/providers/quark/qr-logins/"+secondID, "", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("cancelled poll status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/storage/providers/quark/qr-logins/"+secondID, "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["cancelled"] != false {
		t.Fatalf("repeat cancel status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Re-login while editing updates the existing account and name.
	body := `{"account_id":` + storageQuarkNumber(accountID) + `,"name":"改名"}`
	rec = doRequest(t, app, http.MethodPost, "/api/v1/storage/providers/quark/qr-logins", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("relogin start status=%d body=%s", rec.Code, rec.Body.String())
	}
	reloginID := dataMap(t, rec)["login_id"].(string)
	now = now.Add(3 * time.Second)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/storage/providers/quark/qr-logins/"+reloginID, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("relogin poll status=%d body=%s", rec.Code, rec.Body.String())
	}
	relogin := dataMap(t, rec)
	reloginAccount, _ := relogin["account"].(map[string]any)
	if relogin["status"] != "confirmed" || relogin["created"] != false || reloginAccount == nil ||
		int64(reloginAccount["id"].(float64)) != accountID || reloginAccount["name"] != "改名" {
		t.Fatalf("relogin data=%v", relogin)
	}
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM storage_account`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("relogin count=%d err=%v", count, err)
	}

	// Cookie fallback remains available for Quark accounts.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/storage/accounts",
		`{"provider":"quark","name":"Cookie账号","cookie":"__pus=pus-1; __puus=puus-1; __uid=uid-1"}`, nil, admin...)
	if rec.Code != http.StatusCreated {
		t.Fatalf("cookie create status=%d body=%s", rec.Code, rec.Body.String())
	}
	cookieAccount := dataMap(t, rec)
	if cookieAccount["provider"] != "quark" || cookieAccount["provider_name"] != "夸克网盘" || cookieAccount["user_name"] != "扫码用户" {
		t.Fatalf("cookie account=%v", cookieAccount)
	}
	cookieID := int64(cookieAccount["id"].(float64))
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/storage/accounts/"+storageQuarkNumber(cookieID)+"/check", "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("cookie check status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodPost, "/api/v1/storage/accounts",
		`{"provider":"quark","name":"坏Cookie","cookie":"__pus=bad; __puus=bad"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "凭据无效") {
		t.Fatalf("invalid cookie status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/storage/accounts",
		`{"provider":"quark","name":"缺字段","cookie":"UID=1"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "__pus") {
		t.Fatalf("missing cookie fields status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func storageQuarkNumber(v int64) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}
