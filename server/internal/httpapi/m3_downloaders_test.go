package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeQB struct {
	mu       sync.Mutex
	version  string
	username string
	password string
	torrents []map[string]any
	added    []url.Values
	prefs    map[string]any
	dlLimit  int64
	ulLimit  int64
	altMode  int
}

func newFakeQB(t *testing.T) (*fakeQB, *httptest.Server) {
	t.Helper()
	f := &fakeQB{version: "v5.0.2", username: "admin", password: "s3cret", prefs: map[string]any{
		"queueing_enabled": true, "max_active_downloads": 3, "max_active_uploads": 2, "max_active_torrents": 5,
	}}
	mux := http.NewServeMux()
	requireAuth := func(w http.ResponseWriter, r *http.Request) bool {
		ck, err := r.Cookie("SID")
		if err != nil || ck.Value != "sid-ok" {
			w.WriteHeader(http.StatusForbidden)
			return false
		}
		return true
	}
	mux.HandleFunc("/api/v2/auth/login", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("username") != f.username || r.Form.Get("password") != f.password {
			_, _ = w.Write([]byte("Fails."))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid-ok", Path: "/"})
		_, _ = w.Write([]byte("Ok."))
	})
	mux.HandleFunc("/api/v2/app/version", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r) {
			return
		}
		_, _ = w.Write([]byte(f.version))
	})
	mux.HandleFunc("/api/v2/torrents/info", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r) {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(f.torrents)
	})
	mux.HandleFunc("/api/v2/torrents/add", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r) {
			return
		}
		_ = r.ParseMultipartForm(10 << 20)
		f.mu.Lock()
		f.added = append(f.added, r.MultipartForm.Value)
		f.mu.Unlock()
		_, _ = w.Write([]byte("Ok."))
	})
	mux.HandleFunc("/api/v2/torrents/delete", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r) {
			return
		}
		_ = r.ParseForm()
		hash := r.Form.Get("hashes")
		f.mu.Lock()
		out := f.torrents[:0]
		for _, t := range f.torrents {
			if t["hash"] != hash {
				out = append(out, t)
			}
		}
		f.torrents = out
		f.mu.Unlock()
		_, _ = w.Write([]byte("Ok."))
	})
	mux.HandleFunc("/api/v2/transfer/downloadLimit", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r) {
			return
		}
		if r.Method == http.MethodPost {
			_ = r.ParseForm()
			_, _ = fmt.Sscanf(r.Form.Get("limit"), "%d", &f.dlLimit)
		}
		_ = json.NewEncoder(w).Encode(f.dlLimit)
	})
	mux.HandleFunc("/api/v2/transfer/uploadLimit", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r) {
			return
		}
		if r.Method == http.MethodPost {
			_ = r.ParseForm()
			_, _ = fmt.Sscanf(r.Form.Get("limit"), "%d", &f.ulLimit)
		}
		_ = json.NewEncoder(w).Encode(f.ulLimit)
	})
	mux.HandleFunc("/api/v2/transfer/speedLimitsMode", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r) {
			return
		}
		if r.Method == http.MethodPost {
			f.altMode = 1 - f.altMode
		}
		_ = json.NewEncoder(w).Encode(f.altMode)
	})
	mux.HandleFunc("/api/v2/transfer/toggleSpeedLimitsMode", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r) {
			return
		}
		f.altMode = 1 - f.altMode
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/v2/app/setPreferences", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r) {
			return
		}
		_ = r.ParseForm()
		var p map[string]any
		_ = json.Unmarshal([]byte(r.Form.Get("json")), &p)
		f.mu.Lock()
		for k, v := range p {
			f.prefs[k] = v
		}
		f.mu.Unlock()
		_, _ = w.Write([]byte("Ok."))
	})
	mux.HandleFunc("/api/v2/app/preferences", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r) {
			return
		}
		if r.Method == http.MethodPost {
			_ = r.ParseForm()
			var p map[string]any
			_ = json.Unmarshal([]byte(r.Form.Get("json")), &p)
			f.mu.Lock()
			for k, v := range p {
				f.prefs[k] = v
			}
			f.mu.Unlock()
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(f.prefs)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, srv
}

func waitDownloaderStatus(t *testing.T, app *App, id int64, want string) map[string]any {
	t.Helper()
	admin := adminCookies(t, app)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/downloaders/%d", id), "", nil, admin...)
		if rec.Code == http.StatusOK {
			data := dataMap(t, rec)
			if data["status"] == want {
				return data
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("downloader %d did not reach %s", id, want)
	return nil
}

func TestDownloaderTypes(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/downloaders/types", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("types=%d body=%s", rec.Code, rec.Body.String())
	}
	var types []map[string]any
	if err := json.Unmarshal(mustJSON(t, rec.Body.Bytes()), &types); err != nil {
		t.Fatal(err)
	}
	if len(types) != 2 || types[0]["type"] != "qbittorrent" || types[1]["type"] != "transmission" {
		t.Fatalf("types=%v", types)
	}
}

func TestDownloaderCreateVerifyAndEncrypt(t *testing.T) {
	_, srv := newFakeQB(t)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	body := fmt.Sprintf(`{"name":"家里的 qBittorrent","client_type":"qbittorrent","url":"%s","username":"admin","password":"s3cret","save_path":"/downloads"}`, srv.URL)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/downloaders", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["status"] != "verifying" {
		t.Fatalf("initial status=%v", data["status"])
	}
	if _, ok := data["password"]; ok {
		t.Fatalf("password leaked: %v", data)
	}
	id := int64(data["id"].(float64))
	var stored string
	if err := app.DB.SQL.QueryRow(`SELECT password FROM downloader_client WHERE id=?`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored, "enc::") || strings.Contains(stored, "s3cret") {
		t.Fatalf("password not encrypted: %q", stored)
	}
	detail := waitDownloaderStatus(t, app, id, "active")
	if detail["usable"] != true || detail["version"] != "v5.0.2" || detail["last_error"] != nil || detail["last_checked_at"] == nil {
		t.Fatalf("active detail=%v", detail)
	}
	if detail["client_type"] != "qbittorrent" {
		t.Fatalf("client_type=%v", detail["client_type"])
	}
}

func TestDownloaderUnreachableFails(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	body := `{"name":"bad","client_type":"qbittorrent","url":"http://127.0.0.1:1"}`
	rec := doRequest(t, app, http.MethodPost, "/api/v1/downloaders", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create=%d body=%s", rec.Code, rec.Body.String())
	}
	id := int64(dataMap(t, rec)["id"].(float64))
	detail := waitDownloaderStatus(t, app, id, "failed")
	if detail["usable"] != false || detail["last_error"] == nil || detail["last_checked_at"] == nil {
		t.Fatalf("failed detail=%v", detail)
	}
}

func TestDownloaderConflictsAndStaleRecovery(t *testing.T) {
	_, srv := newFakeQB(t)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	body := fmt.Sprintf(`{"name":"qB","client_type":"qbittorrent","url":"%s","username":"admin","password":"s3cret"}`, srv.URL)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/downloaders", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create=%d body=%s", rec.Code, rec.Body.String())
	}
	id := int64(dataMap(t, rec)["id"].(float64))
	waitDownloaderStatus(t, app, id, "active")

	// Duplicate name is a conflict.
	dup := doRequest(t, app, http.MethodPost, "/api/v1/downloaders", body, nil, admin...)
	if dup.Code != http.StatusConflict {
		t.Fatalf("dup=%d body=%s", dup.Code, dup.Body.String())
	}

	// Manually hold a live verification lease: update/delete/verify all 409.
	now := testDBNow()
	future := time.Now().UTC().Add(time.Minute).Format("2006-01-02 15:04:05.000000")
	if _, err := app.DB.SQL.Exec(`UPDATE downloader_client SET status='verifying', verification_token='tok', verification_expires_at=? WHERE id=?`, future, id); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPut, fmt.Sprintf("/api/v1/downloaders/%d", id), body},
		{http.MethodDelete, fmt.Sprintf("/api/v1/downloaders/%d", id), ""},
		{http.MethodPost, fmt.Sprintf("/api/v1/downloaders/%d/verify", id), ""},
	} {
		r := doRequest(t, app, tc.method, tc.path, tc.body, nil, admin...)
		if r.Code != http.StatusConflict {
			t.Fatalf("%s %s=%d body=%s", tc.method, tc.path, r.Code, r.Body.String())
		}
	}

	// Expire the lease: GET recovers to failed with interrupted error.
	past := time.Now().UTC().Add(-time.Minute).Format("2006-01-02 15:04:05.000000")
	if _, err := app.DB.SQL.Exec(`UPDATE downloader_client SET verification_expires_at=?, updated_at=? WHERE id=?`, past, now, id); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/downloaders/%d", id), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get=%d body=%s", rec.Code, rec.Body.String())
	}
	detail := dataMap(t, rec)
	if detail["status"] != "failed" || !strings.Contains(fmt.Sprint(detail["last_error"]), "interrupted") {
		t.Fatalf("recovered detail=%v", detail)
	}
}

func TestDownloaderLimitsAndTasks(t *testing.T) {
	f, srv := newFakeQB(t)
	f.torrents = []map[string]any{
		{"hash": "ABCDEF0123456789ABCDEF0123456789ABCDEF01", "name": "Movie.2024.1080p", "progress": 0.5, "size": 1000, "dlspeed": 10, "upspeed": 2, "uploaded": 5, "completed": 500, "eta": 100, "state": "downloading", "save_path": "/downloads", "category": "movieclaw", "amount_left": 500, "content_path": "/downloads/Movie"},
	}
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	body := fmt.Sprintf(`{"name":"qB","client_type":"qbittorrent","url":"%s","username":"admin","password":"s3cret"}`, srv.URL)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/downloaders", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create=%d body=%s", rec.Code, rec.Body.String())
	}
	id := int64(dataMap(t, rec)["id"].(float64))
	waitDownloaderStatus(t, app, id, "active")

	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/downloaders/%d/limits", id), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("limits get=%d body=%s", rec.Code, rec.Body.String())
	}
	lim := dataMap(t, rec)
	if lim["queue_enabled"] != true || lim["max_active_downloads"].(float64) != 3 {
		t.Fatalf("limits=%v", lim)
	}
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/downloaders/%d/limits", id), `{"download_limit_bytes":2048,"max_active_downloads":4,"alt_speed_enabled":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("limits put=%d body=%s", rec.Code, rec.Body.String())
	}
	lim = dataMap(t, rec)
	if lim["download_limit_bytes"].(float64) != 2048 || lim["max_active_downloads"].(float64) != 4 || lim["alt_speed_enabled"] != true {
		t.Fatalf("limits updated=%v", lim)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/downloaders/tasks", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("tasks=%d body=%s", rec.Code, rec.Body.String())
	}
	raw := string(mustJSON(t, rec.Body.Bytes()))
	if !strings.Contains(raw, "abcdef0123456789abcdef0123456789abcdef01") || !strings.Contains(raw, "Movie.2024.1080p") {
		t.Fatalf("tasks body=%s", raw)
	}
}
