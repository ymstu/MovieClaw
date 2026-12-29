package httpapi

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/panquark"
)

type fakeCloudFile struct {
	FileNo   int
	FileName string
	Size     int64
	Path     string
	FID      string
}

type fakeCloudRename struct {
	FID  string
	Name string
}

type fakeQuarkCloud struct {
	t                *testing.T
	mu               sync.Mutex
	parseCalls       int
	submitCalls      int
	taskCalls        int
	downloadCalls    int
	cdnCalls         int
	cancelCalls      int
	downloadCallsURL int
	selected         []int
	lastTaskID       string
	baseURL          string

	parseStatus  int
	parseFiles   []fakeCloudFile
	taskStatus   int
	taskProgress int
	taskMessage  string
	taskPolls    int

	listEntries      map[string][]map[string]any
	collisionLastDir string
	lastCreatedDir   string
	mkdirNames       []string
	dirSeq           int
	renames          []fakeCloudRename
	moves            []fakeCloudMove

	shareTokenCalls   int
	shareDetailCalls  int
	shareSaveCalls    int
	shareTaskCalls    int
	shareTokenBody    map[string]any
	shareSaveBody     map[string]any
	shareReferers     []string
	shareEntries      map[string][]map[string]any
	shareSavedFID     string
	shareTokenStatus  int
	shareTokenCode    int
	shareTokenMessage string

	cdnUnauthorizedLeft int
}

type fakeCloudMove struct {
	FID  string
	Dest string
}

func newFakeQuarkCloud(t *testing.T) (*fakeQuarkCloud, *httptest.Server) {
	t.Helper()
	f := &fakeQuarkCloud{
		t:             t,
		taskStatus:    2,
		parseFiles:    []fakeCloudFile{{FileNo: 7, FileName: "Movie.2024.1080p.mkv", Size: 12345, Path: "Movie.2024.1080p.mkv", FID: "fid-1"}},
		listEntries:   map[string][]map[string]any{},
		shareEntries:  map[string][]map[string]any{},
		shareSavedFID: "fid-1",
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	f.baseURL = srv.URL
	t.Cleanup(srv.Close)
	return f, srv
}

func decodeWGRequest(t *testing.T, r *http.Request) []byte {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	bin, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(bin) < 18 {
		t.Fatalf("bad wg body: %v len=%d", err, len(bin))
	}
	body := bin[2:]
	key := []byte("e21247a68938d36f")
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	plain := make([]byte, len(body))
	cipher.NewCBCDecrypter(block, key).CryptBlocks(plain, body)
	pad := int(plain[len(plain)-1])
	return plain[:len(plain)-pad]
}

func (f *fakeQuarkCloud) parseResponseLocked() string {
	files := make([]map[string]any, 0, len(f.parseFiles))
	for _, file := range f.parseFiles {
		files = append(files, map[string]any{
			"file_no": file.FileNo, "file_name": file.FileName, "size": file.Size, "path": file.Path,
		})
	}
	payload := map[string]any{
		"token": "tok-1", "finished": true, "files": files, "title": "Movie", "total_size": 12345,
		"resource_info": map[string]any{"download_task_finish": 0},
	}
	raw, _ := json.Marshal(map[string]any{"status": 200, "code": 0, "data": payload})
	return string(raw)
}

func (f *fakeQuarkCloud) selectedFileLocked() *fakeCloudFile {
	if len(f.selected) == 0 {
		return nil
	}
	want := f.selected[0]
	for i := range f.parseFiles {
		if f.parseFiles[i].FileNo == want {
			return &f.parseFiles[i]
		}
	}
	return nil
}

func (f *fakeQuarkCloud) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/1/clouddrive/offline/download/parse":
		f.mu.Lock()
		f.parseCalls++
		status := f.parseStatus
		body := f.parseResponseLocked()
		f.mu.Unlock()
		if r.Header.Get("X-U-Content-Encoding") != "wg" {
			http.Error(w, "missing wg header", http.StatusBadRequest)
			return
		}
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"status":401,"code":31001,"message":"Cookie 已失效"}`))
			return
		}
		_, _ = w.Write([]byte(body))
	case "/1/clouddrive/offline/download/submit":
		plain := decodeWGRequest(f.t, r)
		var body struct {
			SelectedFiles []int `json:"selected_files"`
		}
		_ = json.Unmarshal(plain, &body)
		f.mu.Lock()
		f.submitCalls++
		f.selected = body.SelectedFiles
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"task_id":"qt-1","fid":"fid-1","dir_fid":"dir-1"}}`))
	case "/1/clouddrive/task":
		queryTaskID := r.URL.Query().Get("task_id")
		f.mu.Lock()
		if queryTaskID == "qt-share" {
			f.shareTaskCalls++
			status := f.taskStatus
			progress := f.taskProgress
			if progress == 0 {
				progress = 1000
			}
			msg := f.taskMessage
			saved := f.shareSavedFID
			f.mu.Unlock()
			data := map[string]any{
				"task_id": "qt-share", "status": status, "progress": progress, "message": msg,
			}
			if status == 2 {
				data["save_as"] = map[string]any{"save_as_top_fids": []string{saved}}
			}
			raw, _ := json.Marshal(map[string]any{"status": 200, "code": 0, "data": data})
			_, _ = w.Write(raw)
			return
		}
		f.taskCalls++
		f.taskPolls++
		f.lastTaskID = queryTaskID
		status := f.taskStatus
		progress := f.taskProgress
		if progress == 0 {
			progress = 1000
		}
		msg := f.taskMessage
		var list []map[string]any
		if status == 2 {
			if file := f.selectedFileLocked(); file != nil {
				fid := file.FID
				if fid == "" {
					fid = fmt.Sprintf("fid-%d", file.FileNo)
				}
				list = append(list, map[string]any{
					"fid": fid, "file_name": file.FileName, "pdir_fid": "dir-1", "size": file.Size,
				})
			} else {
				list = append(list, map[string]any{
					"fid": "fid-1", "file_name": "Movie.2024.1080p.mkv", "pdir_fid": "dir-1", "size": 12345,
				})
			}
		}
		f.mu.Unlock()
		raw, _ := json.Marshal(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{
				"task_id": "qt-1", "status": status, "progress": progress, "message": msg,
				"offdl_result": map[string]any{"list": list},
			},
		})
		_, _ = w.Write(raw)
	case "/1/clouddrive/task/status":
		f.mu.Lock()
		f.cancelCalls++
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{}}`))
	case "/1/clouddrive/file/sort":
		parent := r.URL.Query().Get("pdir_fid")
		f.mu.Lock()
		entries := append([]map[string]any(nil), f.listEntries[parent]...)
		if f.collisionLastDir != "" && parent == f.lastCreatedDir {
			entries = append(entries, map[string]any{
				"fid": "existing-1", "file_name": f.collisionLastDir, "size": 99, "file": true, "dir": false,
			})
		}
		f.mu.Unlock()
		raw, _ := json.Marshal(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{"list": entries, "metadata": map[string]any{"_total": len(entries)}},
		})
		_, _ = w.Write(raw)
	case "/1/clouddrive/share/sharepage/token":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.shareTokenCalls++
		f.shareTokenBody = body
		f.shareReferers = append(f.shareReferers, r.Header.Get("Referer"))
		status, code, message := f.shareTokenStatus, f.shareTokenCode, f.shareTokenMessage
		f.mu.Unlock()
		if status != 0 || code != 0 {
			raw, _ := json.Marshal(map[string]any{"status": status, "code": code, "message": message})
			_, _ = w.Write(raw)
			return
		}
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"stoken":"st-fake","title":"Share"}}`))
	case "/1/clouddrive/share/sharepage/detail":
		parent := r.URL.Query().Get("pdir_fid")
		f.mu.Lock()
		f.shareDetailCalls++
		f.shareReferers = append(f.shareReferers, r.Header.Get("Referer"))
		entries := append([]map[string]any(nil), f.shareEntries[parent]...)
		f.mu.Unlock()
		raw, _ := json.Marshal(map[string]any{"status": 200, "code": 0, "data": map[string]any{"list": entries}})
		_, _ = w.Write(raw)
	case "/1/clouddrive/share/sharepage/save":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.shareSaveCalls++
		f.shareSaveBody = body
		f.shareReferers = append(f.shareReferers, r.Header.Get("Referer"))
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"task_id":"qt-share","status":0}}`))
	case "/1/clouddrive/file":
		var body struct {
			FileName string `json:"file_name"`
			PdirFID  string `json:"pdir_fid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.dirSeq++
		fid := fmt.Sprintf("dir-%d", f.dirSeq)
		f.lastCreatedDir = fid
		f.mkdirNames = append(f.mkdirNames, body.FileName)
		f.mu.Unlock()
		raw, _ := json.Marshal(map[string]any{"status": 200, "code": 0, "data": map[string]any{"fid": fid}})
		_, _ = w.Write(raw)
	case "/1/clouddrive/file/rename":
		var body struct {
			FID      string `json:"fid"`
			FileName string `json:"file_name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.renames = append(f.renames, fakeCloudRename{FID: body.FID, Name: body.FileName})
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{}}`))
	case "/1/clouddrive/file/move":
		var body struct {
			Filelist  []string `json:"filelist"`
			ToPdirFID string   `json:"to_pdir_fid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		for _, fid := range body.Filelist {
			f.moves = append(f.moves, fakeCloudMove{FID: fid, Dest: body.ToPdirFID})
		}
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"task_id":"move-1","finish":true}}`))
	case "/1/clouddrive/file/download":
		f.mu.Lock()
		f.downloadCallsURL++
		url := fmt.Sprintf("%s/cdn/file.mkv?u=%d", f.baseURL, f.downloadCallsURL)
		f.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"status":200,"code":0,"data":[{"fid":"fid-1","download_url":%q}]}`, url)
	case "/cdn/file.mkv":
		f.mu.Lock()
		f.downloadCalls++
		f.cdnCalls++
		unauthorized := f.cdnUnauthorizedLeft > 0
		if unauthorized {
			f.cdnUnauthorizedLeft--
		}
		f.mu.Unlock()
		if unauthorized {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		data := []byte("0123456789")
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Accept-Ranges", "bytes")
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
			start, _ := strconv.Atoi(parts[0])
			end := len(data) - 1
			if len(parts) == 2 && parts[1] != "" {
				if n, err := strconv.Atoi(parts[1]); err == nil && n < end {
					end = n
				}
			}
			if start >= len(data) || start > end {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
			w.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
			w.WriteHeader(http.StatusPartialContent)
			if r.Method != http.MethodHead {
				_, _ = w.Write(data[start : end+1])
			}
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	default:
		http.NotFound(w, r)
	}
}

func createTestQuarkAccount(t *testing.T, app *App, name string) int64 {
	t.Helper()
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	enc, err := app.Box.Encrypt(`{"cookie":"__pus=pus-1; __puus=puus-1"}`)
	if err != nil {
		t.Fatal(err)
	}
	res, err := app.DB.SQL.Exec(`INSERT INTO storage_account (created_at, updated_at, provider, name, credentials_encrypted, user_id, user_name, status) VALUES (?,?,?,?,?,?,?,?)`,
		now, now, "quark", name, enc, "88888", "夸克用户", "ok")
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestCloudMagnetImportPreparesSingleFileOnPlayAndRelays(t *testing.T) {
	app := newAcceptanceTestApp(t)
	tmdb := newFakeTMDB(t)
	tmdb.addMovie(550, "测试电影", 2024)
	fake, srv := newFakeQuarkCloud(t)
	app.PanQuark = panquark.NewClient(panquark.Config{PanBase: srv.URL, DriveBase: srv.URL, UOPBase: srv.URL})
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")

	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"云端虚拟库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01&dn=Movie.2024.1080p"
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"测试电影","tmdb_id":550}`, accountID, magnet)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cloud import status=%d body=%s", rec.Code, rec.Body.String())
	}
	fake.mu.Lock()
	if fake.parseCalls != 0 || fake.submitCalls != 0 || fake.taskCalls != 0 {
		t.Fatalf("import called Quark: parse=%d submit=%d task=%d", fake.parseCalls, fake.submitCalls, fake.taskCalls)
	}
	fake.mu.Unlock()

	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? AND ignored_at IS NULL LIMIT 1`, libID).Scan(&fileID); err != nil {
		t.Fatalf("virtual library file not created: %v", err)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/library-files/%d/cloud-prepare", fileID), `{}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("prepare status=%d body=%s", rec.Code, rec.Body.String())
	}
	jobID, _ := dataMap(t, rec)["job_id"].(string)
	if jobID == "" {
		t.Fatalf("prepare missing job_id: %s", rec.Body.String())
	}
	waitJobDone(t, app, jobID)

	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/library-files/%d/cloud", fileID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cloud state status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := dataMap(t, rec)
	if view["state"] != "ready" || view["remote_file_id"] != "fid-1" {
		t.Fatalf("cloud view=%v", view)
	}
	fake.mu.Lock()
	if fake.submitCalls != 1 || len(fake.selected) != 1 || fake.selected[0] != 7 {
		t.Fatalf("selected files=%v submit=%d", fake.selected, fake.submitCalls)
	}
	if fake.lastTaskID != "qt-1" {
		t.Fatalf("task id=%q", fake.lastTaskID)
	}
	fake.mu.Unlock()

	playPath, _ := view["playback_url"].(string)
	rec = doRequest(t, app, http.MethodGet, playPath, "", map[string]string{"Range": "bytes=0-3"})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("relay status=%d body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Fatalf("relay returned redirect: %q", loc)
	}
	if rec.Body.String() != "0123" || rec.Header().Get("Content-Range") != "bytes 0-3/10" {
		t.Fatalf("relay body=%q headers=%v", rec.Body.String(), rec.Header())
	}

	rec = doRequest(t, app, http.MethodGet, playPath, "", map[string]string{"Range": "bytes=0-"})
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "0123456789" ||
		rec.Header().Get("Content-Range") != "bytes 0-9/10" || rec.Header().Get("Content-Length") != "10" {
		t.Fatalf("open-range relay status=%d body=%q headers=%v", rec.Code, rec.Body.String(), rec.Header())
	}

	rec = doRequest(t, app, http.MethodGet, playPath, "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "0123456789" || rec.Header().Get("Content-Length") != "10" {
		t.Fatalf("full relay status=%d body=%q headers=%v", rec.Code, rec.Body.String(), rec.Header())
	}

	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/library-files/%d/cloud-prepare", fileID), `{}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["state"] != "ready" {
		t.Fatalf("second prepare status=%d body=%s", rec.Code, rec.Body.String())
	}
	fake.mu.Lock()
	if fake.submitCalls != 1 {
		t.Fatalf("second prepare created another task: %d", fake.submitCalls)
	}
	fake.mu.Unlock()
}

func TestCloudSTRMImportNotReadyRejectsExternalPlayback(t *testing.T) {
	app := newAcceptanceTestApp(t)
	tmdb := newFakeTMDB(t)
	tmdb.addMovie(551, "STRM电影", 2024)
	_, srv := newFakeQuarkCloud(t)
	app.PanQuark = panquark.NewClient(panquark.Config{PanBase: srv.URL, DriveBase: srv.URL, UOPBase: srv.URL})
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	root := t.TempDir()
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		fmt.Sprintf(`{"name":"云端STRM库","kind":"movie","source":"tmdb","root_paths":[%q]}`, root), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && app.Library.ActiveScanJobID(context.Background(), libID) != "" {
		time.Sleep(10 * time.Millisecond)
	}
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF02&dn=STRM.Movie"
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"STRM电影","tmdb_id":551}`, accountID, magnet)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cloud import status=%d body=%s", rec.Code, rec.Body.String())
	}
	deadline = time.Now().Add(5 * time.Second)
	var count int
	for time.Now().Before(deadline) {
		_ = app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_file WHERE library_id = ?`, libID).Scan(&count)
		if count > 0 && app.Library.ActiveScanJobID(context.Background(), libID) == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if count == 0 {
		t.Fatal("STRM cloud import was not scanned into library_file")
	}
	var strmPath string
	if err := app.DB.SQL.QueryRow(`SELECT file_path FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&strmPath); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(strmPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "/api/v1/playback/cloud/") {
		t.Fatalf("strm content=%q", raw)
	}
	playPath := strings.TrimSpace(strings.TrimPrefix(string(raw), "http://example.com"))
	rec = doRequest(t, app, http.MethodGet, playPath, "", map[string]string{"Range": "bytes=0-3"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("not-ready relay status=%d body=%s", rec.Code, rec.Body.String())
	}
}
