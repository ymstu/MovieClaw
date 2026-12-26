package httpapi

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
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
	if len(types) != 3 || types[0]["type"] != "qbittorrent" || types[1]["type"] != "transmission" || types[2]["type"] != "clouddrive2" {
		t.Fatalf("types=%v", types)
	}
	if types[2]["url_label"] != "gRPC URL" {
		t.Fatalf("clouddrive2 type=%v", types[2])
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

func cd2TestAppendVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func cd2TestStrField(b []byte, num int, s string) []byte {
	if s == "" {
		return b
	}
	b = cd2TestAppendVarint(b, uint64(num)<<3|2)
	b = cd2TestAppendVarint(b, uint64(len(s)))
	return append(b, s...)
}

func cd2TestVarintField(b []byte, num int, v uint64) []byte {
	b = cd2TestAppendVarint(b, uint64(num)<<3)
	return cd2TestAppendVarint(b, v)
}

func cd2TestFrame(msg []byte) []byte {
	out := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(out[1:], uint32(len(msg)))
	return append(out, msg...)
}

func cd2TestWriteFrames(w http.ResponseWriter, msgs ...[]byte) {
	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Trailer", "Grpc-Status")
	w.WriteHeader(http.StatusOK)
	for _, m := range msgs {
		_, _ = w.Write(cd2TestFrame(m))
	}
	w.Header().Set("Grpc-Status", "0")
}

func cd2TestReadRequest(t *testing.T, r *http.Request) []byte {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 5 {
		t.Fatalf("missing gRPC frame: %q", raw)
	}
	n := int(binary.BigEndian.Uint32(raw[1:5]))
	if len(raw) < 5+n {
		t.Fatal("truncated gRPC frame")
	}
	return raw[5 : 5+n]
}

type cd2TestReq struct {
	strs   map[int][]string
	varint map[int]uint64
}

func cd2TestDecodeReq(t *testing.T, msg []byte) cd2TestReq {
	t.Helper()
	out := cd2TestReq{strs: map[int][]string{}, varint: map[int]uint64{}}
	b := msg
	for len(b) > 0 {
		key, n := binary.Uvarint(b)
		if n <= 0 {
			t.Fatal("bad protobuf key")
		}
		b = b[n:]
		num, wire := int(key>>3), int(key&7)
		switch wire {
		case 0:
			v, n := binary.Uvarint(b)
			if n <= 0 {
				t.Fatal("bad protobuf varint")
			}
			out.varint[num] = v
			b = b[n:]
		case 2:
			l, n := binary.Uvarint(b)
			if n <= 0 || uint64(len(b)-n) < l {
				t.Fatal("bad protobuf bytes")
			}
			out.strs[num] = append(out.strs[num], string(b[n:n+int(l)]))
			b = b[n+int(l):]
		default:
			t.Fatalf("unexpected wire type %d", wire)
		}
	}
	return out
}

func newFakeCD2(t *testing.T) (*httptest.Server, *[]string, *[]string) {
	t.Helper()
	var sources, removed []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/clouddrive.CloudDriveFileSrv/GetSubFiles":
			cd2TestWriteFrames(w)
		case "/clouddrive.CloudDriveFileSrv/AddOfflineFiles":
			req := cd2TestDecodeReq(t, cd2TestReadRequest(t, r))
			sources = append(sources, req.strs[1][0])
			var res []byte
			res = cd2TestVarintField(res, 1, 1)
			cd2TestWriteFrames(w, res)
		case "/clouddrive.CloudDriveFileSrv/ListOfflineFilesByPath":
			if len(removed) > 0 {
				cd2TestWriteFrames(w)
				return
			}
			var of []byte
			of = cd2TestStrField(of, 1, "Movie.2024.1080p")
			of = cd2TestVarintField(of, 2, 1000)
			of = cd2TestVarintField(of, 4, 2)
			of = cd2TestStrField(of, 5, "abcdef0123456789abcdef0123456789abcdef01")
			var reply []byte
			reply = cd2TestAppendVarint(reply, 1<<3|2)
			reply = cd2TestAppendVarint(reply, uint64(len(of)))
			reply = append(reply, of...)
			cd2TestWriteFrames(w, reply)
		case "/clouddrive.CloudDriveFileSrv/GetAllCloudApis":
			var api []byte
			api = cd2TestStrField(api, 1, "115open")
			api = cd2TestStrField(api, 2, "user-1")
			var reply []byte
			reply = cd2TestAppendVarint(reply, 1<<3|2)
			reply = cd2TestAppendVarint(reply, uint64(len(api)))
			reply = append(reply, api...)
			cd2TestWriteFrames(w, reply)
		case "/clouddrive.CloudDriveFileSrv/RemoveOfflineFiles":
			req := cd2TestDecodeReq(t, cd2TestReadRequest(t, r))
			if len(req.strs[4]) > 0 {
				removed = append(removed, req.strs[4][0])
			}
			var res []byte
			res = cd2TestVarintField(res, 1, 1)
			cd2TestWriteFrames(w, res)
		default:
			http.NotFound(w, r)
		}
	}))
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = p
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, &sources, &removed
}

func TestDownloaderCloudDrive2EndToEnd(t *testing.T) {
	srv, sources, removed := newFakeCD2(t)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	body := fmt.Sprintf(`{"name":"CD2","client_type":"clouddrive2","url":"%s","password":"tok","save_path":"/115/offline"}`, srv.URL)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/downloaders", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create=%d body=%s", rec.Code, rec.Body.String())
	}
	id := int64(dataMap(t, rec)["id"].(float64))
	detail := waitDownloaderStatus(t, app, id, "active")
	if detail["client_type"] != "clouddrive2" || detail["version"] != "CloudDrive2" || detail["save_path"] != "/115/offline" {
		t.Fatalf("detail=%v", detail)
	}

	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01&dn=Movie.2024.1080p"
	rec = doRequest(t, app, http.MethodPost, "/api/v1/downloaders/submit-url",
		fmt.Sprintf(`{"url":"%s","downloader_id":%d}`, magnet, id), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("submit=%d body=%s", rec.Code, rec.Body.String())
	}
	sub := dataMap(t, rec)
	if sub["info_hash"] != "abcdef0123456789abcdef0123456789abcdef01" || sub["already_exists"] != false {
		t.Fatalf("submit data=%v", sub)
	}
	if len(*sources) != 1 || (*sources)[0] != magnet {
		t.Fatalf("CD2 got sources=%v", *sources)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/downloaders/tasks", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("tasks=%d body=%s", rec.Code, rec.Body.String())
	}
	tasks := dataMap(t, rec)
	items, _ := tasks["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("tasks=%v", tasks)
	}
	item, _ := items[0].(map[string]any)
	if item["info_hash"] != "abcdef0123456789abcdef0123456789abcdef01" || item["state"] != "completed" ||
		item["downloader_type"] != "clouddrive2" || item["progress"].(float64) != 1 {
		t.Fatalf("task item=%v", item)
	}

	rec = doRequest(t, app, http.MethodDelete,
		fmt.Sprintf("/api/v1/downloaders/%d/torrents/abcdef0123456789abcdef0123456789abcdef01?delete_files=true", id),
		"", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(*removed) != 1 || (*removed)[0] != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("CD2 removed=%v", *removed)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/downloaders/tasks", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("tasks after delete=%d body=%s", rec.Code, rec.Body.String())
	}
	if items, _ := dataMap(t, rec)["items"].([]any); len(items) != 0 {
		t.Fatalf("tasks after delete=%v", items)
	}
}
