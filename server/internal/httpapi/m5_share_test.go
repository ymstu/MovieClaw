package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/pan115"
	"github.com/movieclaw/movieclaw/server/internal/storageprov"
)

type mockEntry struct {
	ID       string
	ParentID string
	Name     string
	Size     int64
	IsDir    bool
	Sha1     string
	Deleted  bool
	Children []string
}

type mockShare struct {
	Code        string
	ReceiveCode string
	URL         string
	RootIDs     []string
	Permanent   bool
	Invalid     bool
}

type mockRecycleEntry struct {
	ID       string
	EntryID  string
	Name     string
	ParentID string
	Size     int64
	DTime    int64
}

type mock115 struct {
	server     *httptest.Server
	mu         sync.Mutex
	dead       bool
	folderName string
	fileName   string
	files      []string
	navHit     int
	snapHit    int
	downHit    int
	receiveHit int
	sendHit    int
	deleteHit  int
	revertHit  int
	mkdirHit   int

	deleteInvalidatesShare bool
	nextShare              int
	nextRecycle            int
	rootIDs                []string
	recentDirID            string
	cdnData                []byte
	drive                  map[string]*mockEntry
	shares                 map[string]*mockShare
	received               map[string]bool
	recycle                map[string]*mockRecycleEntry
}

func mockShareItem(e *mockEntry, parentID string) map[string]any {
	if e.IsDir {
		return map[string]any{"cid": e.ID, "pid": parentID, "n": e.Name, "s": 0, "fc": 0}
	}
	return map[string]any{"fid": e.ID, "cid": parentID, "pid": parentID, "n": e.Name, "s": e.Size, "fc": 1, "sha": e.Sha1}
}

func (m *mock115) childIDs(parentID string) []string {
	if parentID == "" || parentID == "0" {
		return m.rootIDs
	}
	if e := m.drive[parentID]; e != nil {
		return e.Children
	}
	return nil
}

func (m *mock115) childAdd(parentID, id string) {
	if parentID == "" || parentID == "0" {
		m.rootIDs = append(m.rootIDs, id)
		return
	}
	if e := m.drive[parentID]; e != nil {
		e.Children = append(e.Children, id)
	}
}

func (m *mock115) newID(prefix string) string {
	id := fmt.Sprintf("%s%d", prefix, len(m.drive)+1)
	for m.drive[id] != nil {
		id += "x"
	}
	return id
}

func (m *mock115) markSubtreeDeleted(id string) []string {
	var ids []string
	var walk func(string)
	walk = func(x string) {
		e := m.drive[x]
		if e == nil || e.Deleted {
			return
		}
		e.Deleted = true
		ids = append(ids, x)
		if e.IsDir {
			for _, child := range e.Children {
				walk(child)
			}
		}
	}
	walk(id)
	return ids
}

func (m *mock115) restoreSubtree(id string) {
	e := m.drive[id]
	if e == nil {
		return
	}
	e.Deleted = false
	if e.IsDir {
		for _, child := range e.Children {
			m.restoreSubtree(child)
		}
	}
}

func newMock115(t *testing.T) *mock115 {
	t.Helper()
	m := &mock115{
		folderName: "Share Folder",
		fileName:   "Movie.mkv",
		drive:      map[string]*mockEntry{},
		shares:     map[string]*mockShare{},
		received:   map[string]bool{},
		recycle:    map[string]*mockRecycleEntry{},
	}
	m.recentDirID = "recent"
	m.drive[m.recentDirID] = &mockEntry{ID: m.recentDirID, ParentID: "0", Name: "最近接收", IsDir: true}
	m.rootIDs = append(m.rootIDs, m.recentDirID)
	invalidShare := func() map[string]any {
		return map[string]any{"state": false, "error": "分享不存在或已失效", "errno": 990002}
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cdn/movie.mkv" && r.Method == http.MethodGet {
			m.mu.Lock()
			data := m.cdnData
			m.mu.Unlock()
			if len(data) == 0 {
				http.NotFound(w, r)
				return
			}
			http.ServeContent(w, r, "movie.mkv", time.Time{}, bytes.NewReader(data))
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		encode := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch {
		case r.URL.Path == "/" && r.URL.Query().Get("ac") == "nav":
			m.navHit++
			if !strings.Contains(r.Header.Get("Cookie"), "UID=1001") {
				encode(map[string]any{"state": false, "error": "请重新登录", "errno": 99})
				return
			}
			encode(map[string]any{"state": true, "data": map[string]any{"user_id": "1001", "user_name": "tester"}})
		case r.URL.Path == "/files" && r.Method == http.MethodGet:
			cid := r.URL.Query().Get("cid")
			if cid == "" {
				cid = "0"
			}
			list := []map[string]any{}
			for _, id := range m.childIDs(cid) {
				e := m.drive[id]
				if e == nil || e.Deleted {
					continue
				}
				if e.IsDir {
					list = append(list, map[string]any{"cid": e.ID, "pid": cid, "n": e.Name, "s": 0, "fc": 0})
				} else {
					list = append(list, map[string]any{"fid": e.ID, "cid": cid, "pid": cid, "n": e.Name, "s": e.Size, "fc": 1, "sha": e.Sha1})
				}
			}
			encode(map[string]any{"state": true, "count": len(list), "data": list})
		case r.URL.Path == "/files/add" && r.Method == http.MethodPost:
			_ = r.ParseForm()
			pid := r.PostForm.Get("pid")
			if pid == "" {
				pid = "0"
			}
			name := r.PostForm.Get("cname")
			for _, id := range m.childIDs(pid) {
				if e := m.drive[id]; e != nil && !e.Deleted && e.IsDir && e.Name == name {
					encode(map[string]any{"state": true, "cid": e.ID})
					return
				}
			}
			id := m.newID("dir")
			m.drive[id] = &mockEntry{ID: id, ParentID: pid, Name: name, IsDir: true}
			m.childAdd(pid, id)
			m.mkdirHit++
			encode(map[string]any{"state": true, "cid": id})
		case r.URL.Path == "/share/receive" && r.Method == http.MethodPost:
			_ = r.ParseForm()
			shareCode := r.PostForm.Get("share_code")
			m.receiveHit++
			if m.dead || shareCode == "swdead" {
				encode(invalidShare())
				return
			}
			if m.received[shareCode] {
				encode(map[string]any{"state": false, "error": "文件已接收，无需重复接收！", "errno": 4100024})
				return
			}
			cid := r.PostForm.Get("cid")
			if cid == "" {
				cid = "0"
			}
			for _, fid := range strings.Split(r.PostForm.Get("file_id"), ",") {
				fid = strings.TrimSpace(fid)
				if fid == "" {
					continue
				}
				switch fid {
				case "d1":
					dirID := m.newID("d")
					dir := &mockEntry{ID: dirID, ParentID: cid, Name: m.folderName, IsDir: true}
					m.drive[dirID] = dir
					m.childAdd(cid, dirID)
					for _, name := range m.fileNames() {
						fileID := m.newID("f")
						file := &mockEntry{ID: fileID, ParentID: dirID, Name: name, Size: m.mediaSize(), Sha1: "abc"}
						m.drive[fileID] = file
						m.childAdd(dirID, fileID)
					}
				case "f1":
					fileID := m.newID("f")
					file := &mockEntry{ID: fileID, ParentID: cid, Name: m.fileName, Size: m.mediaSize(), Sha1: "abc"}
					m.drive[fileID] = file
					m.childAdd(cid, fileID)
				}
			}
			m.received[shareCode] = true
			encode(map[string]any{"state": true})
		case r.URL.Path == "/share/send" && r.Method == http.MethodPost:
			_ = r.ParseForm()
			ids := []string{}
			for _, id := range strings.Split(r.PostForm.Get("file_ids"), ",") {
				id = strings.TrimSpace(id)
				if id != "" {
					ids = append(ids, id)
				}
			}
			m.nextShare++
			code := fmt.Sprintf("swn%d", m.nextShare)
			receive := fmt.Sprintf("r%03d", m.nextShare)
			shareURL := fmt.Sprintf("https://115cdn.com/s/%s?password=%s", code, receive)
			m.shares[code] = &mockShare{Code: code, ReceiveCode: receive, URL: shareURL, RootIDs: ids}
			m.sendHit++
			encode(map[string]any{"state": true, "data": map[string]any{"share_code": code, "receive_code": receive, "share_url": shareURL}})
		case r.URL.Path == "/share/updateshare" && r.Method == http.MethodPost:
			_ = r.ParseForm()
			code := r.PostForm.Get("share_code")
			action := r.PostForm.Get("action")
			if action == "cancel" || action == "delete" {
				if sh := m.shares[code]; sh != nil {
					sh.Invalid = true
				}
				encode(map[string]any{"state": true})
				return
			}
			if sh := m.shares[code]; sh != nil {
				switch r.PostForm.Get("share_duration") {
				case "-1":
					sh.Permanent = true
				case "":
				default:
					sh.Permanent = false
				}
			}
			encode(map[string]any{"state": true})
		case r.URL.Path == "/rb/delete" && r.Method == http.MethodPost:
			_ = r.ParseForm()
			for k, vals := range r.PostForm {
				if !strings.HasPrefix(k, "fid[") {
					continue
				}
				for _, id := range vals {
					e := m.drive[id]
					if e == nil {
						continue
					}
					wasDeleted := e.Deleted
					affected := m.markSubtreeDeleted(id)
					if !wasDeleted {
						m.nextRecycle++
						rid := fmt.Sprintf("rb%d", m.nextRecycle)
						m.recycle[rid] = &mockRecycleEntry{
							ID: rid, EntryID: id, Name: e.Name, ParentID: e.ParentID, Size: e.Size, DTime: int64(1798390000 + m.nextRecycle),
						}
					}
					if m.deleteInvalidatesShare {
						for _, sh := range m.shares {
							for _, rid := range sh.RootIDs {
								for _, affectedID := range affected {
									if rid == affectedID {
										sh.Invalid = true
									}
								}
							}
						}
					}
				}
			}
			m.deleteHit++
			encode(map[string]any{"state": true, "error": 0, "errno": "0"})
		case r.URL.Path == "/rb" && r.Method == http.MethodGet:
			list := []map[string]any{}
			for rid, rec := range m.recycle {
				parentName := ""
				if rec.ParentID == m.recentDirID {
					parentName = "最近接收"
				} else if rec.ParentID == "0" || rec.ParentID == "" {
					parentName = "根目录"
				} else if pe := m.drive[rec.ParentID]; pe != nil {
					parentName = pe.Name
				}
				typ := "1"
				if e := m.drive[rec.EntryID]; e != nil && e.IsDir {
					typ = "2"
				}
				list = append(list, map[string]any{
					"id": rid, "file_name": rec.Name, "cid": rec.ParentID, "parent_name": parentName,
					"file_size": rec.Size, "dtime": rec.DTime, "type": typ, "status": "0",
				})
			}
			encode(map[string]any{"state": true, "count": len(list), "data": list})
		case r.URL.Path == "/rb/revert" && r.Method == http.MethodPost:
			_ = r.ParseForm()
			for k, vals := range r.PostForm {
				if !strings.HasPrefix(k, "rid[") {
					continue
				}
				for _, rid := range vals {
					if rec := m.recycle[rid]; rec != nil {
						m.restoreSubtree(rec.EntryID)
						delete(m.recycle, rid)
					}
				}
			}
			m.revertHit++
			encode(map[string]any{"state": true})
		case r.URL.Path == "/share/snap":
			m.snapHit++
			if m.dead {
				encode(invalidShare())
				return
			}
			shareCode := r.URL.Query().Get("share_code")
			if shareCode == "swdead" {
				encode(invalidShare())
				return
			}
			cid := r.URL.Query().Get("cid")
			if sh := m.shares[shareCode]; sh != nil {
				if sh.Invalid {
					encode(invalidShare())
					return
				}
				if cid == "" || cid == "0" {
					list := []map[string]any{}
					for _, id := range sh.RootIDs {
						if e := m.drive[id]; e != nil {
							list = append(list, mockShareItem(e, "0"))
						}
					}
					encode(map[string]any{
						"state": true,
						"data": map[string]any{
							// Real 115 reports share_state=0 right after creating a share.
							"share_state": 0,
							"shareinfo":   map[string]any{"share_title": "分享电影", "share_state": 0},
							"count":       len(list),
							"list":        list,
						},
					})
					return
				}
				list := []map[string]any{}
				if e := m.drive[cid]; e != nil && e.IsDir {
					for _, id := range e.Children {
						if child := m.drive[id]; child != nil {
							list = append(list, mockShareItem(child, cid))
						}
					}
				}
				encode(map[string]any{"state": true, "data": map[string]any{"share_state": 0, "shareinfo": map[string]any{"share_state": 0}, "count": len(list), "list": list}})
				return
			}
			if cid == "" || cid == "0" {
				encode(map[string]any{
					"state": true,
					"data": map[string]any{
						"share_state": 1,
						"shareinfo":   map[string]any{"share_title": "分享电影"},
						"count":       1,
						"list":        []map[string]any{{"cid": "d1", "pid": "0", "n": m.folderName, "s": 0, "fc": 0}},
					},
				})
				return
			}
			list := make([]map[string]any, 0)
			for i, name := range m.fileNames() {
				list = append(list, map[string]any{"fid": fmt.Sprintf("f%d", i+1), "cid": "d1", "pid": "d1", "n": name, "s": m.mediaSize(), "fc": 1, "sha": "abc"})
			}
			encode(map[string]any{
				"state": true,
				"data": map[string]any{
					"share_state": 1,
					"count":       len(list),
					"list":        list,
				},
			})
		case r.URL.Path == "/os_windows/2.0/share/downurl" && r.Method == http.MethodGet:
			m.downHit++
			if r.URL.Query().Get("share_code") == "" || r.URL.Query().Get("file_id") == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			link := "https://cdn.example.com/movie.mkv?ua=" + url.QueryEscape(r.Header.Get("User-Agent"))
			if len(m.cdnData) > 0 {
				link = m.server.URL + "/cdn/movie.mkv?ua=" + url.QueryEscape(r.Header.Get("User-Agent"))
			}
			encode(map[string]any{"state": true, "data": map[string]any{"url": map[string]any{"url": link}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mock115) setNames(folder, file string) {
	m.mu.Lock()
	m.folderName = folder
	m.fileName = file
	m.files = nil
	m.mu.Unlock()
}

func (m *mock115) setFiles(folder string, files ...string) {
	m.mu.Lock()
	m.folderName = folder
	m.files = append([]string(nil), files...)
	if len(files) > 0 {
		m.fileName = files[0]
	}
	m.mu.Unlock()
}

func (m *mock115) fileNames() []string {
	if len(m.files) > 0 {
		return m.files
	}
	return []string{m.fileName}
}

func (m *mock115) setDead(dead bool) {
	m.mu.Lock()
	m.dead = dead
	m.mu.Unlock()
}

func (m *mock115) setDeleteInvalidatesShare(v bool) {
	m.mu.Lock()
	m.deleteInvalidatesShare = v
	m.mu.Unlock()
}

func (m *mock115) setCDNData(data []byte) {
	m.mu.Lock()
	m.cdnData = append([]byte(nil), data...)
	m.mu.Unlock()
}

func (m *mock115) mediaSize() int64 {
	if len(m.cdnData) > 0 {
		return int64(len(m.cdnData))
	}
	return 12345
}

func (m *mock115) counts() (nav, snap, down int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.navHit, m.snapHit, m.downHit
}

func (m *mock115) writeCounts() (receive, send, del, mkdir int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.receiveHit, m.sendHit, m.deleteHit, m.mkdirHit
}

func newTest115Client(m *mock115) *pan115.Client {
	return pan115.NewClient(pan115.Config{
		WebAPIBase:  m.server.URL,
		ProAPIBase:  m.server.URL,
		MyAPIBase:   m.server.URL,
		MinInterval: time.Millisecond,
		Cooldown:    time.Minute,
		LinkTTL:     3 * time.Minute,
	})
}

func createTest115Account(t *testing.T, app *App, admin []*http.Cookie) int64 {
	t.Helper()
	rec := doRequest(t, app, http.MethodPost, "/api/v1/storage/accounts",
		`{"provider":"115","name":"我的115","cookie":"UID=1001; CID=2002; SEID=3003; KID=4004"}`, nil, admin...)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create account status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["user_name"] != "tester" || data["status"] != "ok" {
		t.Fatalf("account view=%v", data)
	}
	if _, ok := data["cookie"]; ok {
		t.Fatalf("account response must not contain cookie: %s", rec.Body.String())
	}
	return int64(data["id"].(float64))
}

func TestStorageAccountCRUDAndEncryption(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodPost, "/api/v1/storage/accounts",
		`{"provider":"115","name":"x","cookie":"UID=1001; CID=2002; SEID=3003; KID=4004"}`, nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member create status=%d", rec.Code)
	}
	id := createTest115Account(t, app, admin)
	var encrypted string
	if err := app.DB.SQL.QueryRow(`SELECT credentials_encrypted FROM storage_account WHERE id = ?`, id).Scan(&encrypted); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(encrypted, "enc::") || strings.Contains(encrypted, "UID=1001") {
		t.Fatalf("cookie not encrypted: %q", encrypted)
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/storage/accounts", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "UID=1001") {
		t.Fatalf("list leaked cookie: %s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/storage/accounts/%d", id), `{"name":"改名"}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["name"] != "改名" {
		t.Fatalf("update status=%d body=%s", rec.Code, rec.Body.String())
	}
	navBefore, _, _ := m.counts()
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/storage/accounts/%d/check", id), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("check status=%d body=%s", rec.Code, rec.Body.String())
	}
	navAfter, _, _ := m.counts()
	if navAfter != navBefore+1 {
		t.Fatalf("check should validate once: before=%d after=%d", navBefore, navAfter)
	}
	if rec := doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/storage/accounts/%d", id), "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("delete status=%d", rec.Code)
	}
}

func TestShareImportNormalLibraryWritesStrmAndRedirects(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	root := t.TempDir()
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		fmt.Sprintf(`{"name":"普通库","kind":"movie","root_paths":[%q]}`, root), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	// Wait for the initial empty scan to finish.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && app.Library.ActiveScanJobID(context.Background(), libID) != "" {
		time.Sleep(10 * time.Millisecond)
	}
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"],"title":"测试"}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	jobID := dataMap(t, rec)["job_id"].(string)
	waitJobDone(t, app, jobID)
	strmPath := filepath.Join(root, "Share Folder", "Movie.mkv.strm")
	raw, err := os.ReadFile(strmPath)
	if err != nil {
		t.Fatalf("read strm: %v", err)
	}
	content := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(content, "http://example.com/api/v1/playback/share/") {
		t.Fatalf("strm content=%q", content)
	}
	// Wait for the automatically enqueued scan to create library_file.
	deadline = time.Now().Add(5 * time.Second)
	var fileCount int
	for time.Now().Before(deadline) {
		_ = app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_file WHERE library_id = ?`, libID).Scan(&fileCount)
		if fileCount > 0 && app.Library.ActiveScanJobID(context.Background(), libID) == "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if fileCount == 0 {
		t.Fatal("normal library scan did not ingest the .strm file")
	}
	// The .strm URL redirects to the 115 CDN using the player's UA.
	path := strings.TrimPrefix(content, "http://example.com")
	rec = doRequest(t, app, http.MethodGet, path, "", map[string]string{"User-Agent": "TestPlayer/1.0"})
	if rec.Code != http.StatusFound {
		t.Fatalf("share redirect status=%d body=%s", rec.Code, rec.Body.String())
	}
	want := "https://cdn.example.com/movie.mkv?ua=" + url.QueryEscape("TestPlayer/1.0")
	if loc := rec.Header().Get("Location"); loc != want {
		t.Fatalf("Location=%q want %q", loc, want)
	}
	// Cached: a second redirect for the same UA must not hit 115 again.
	_, _, downBefore := m.counts()
	rec = doRequest(t, app, http.MethodGet, path, "", map[string]string{"User-Agent": "TestPlayer/1.0"})
	if rec.Code != http.StatusFound {
		t.Fatalf("second redirect status=%d", rec.Code)
	}
	_, _, downAfter := m.counts()
	if downAfter != downBefore {
		t.Fatalf("expected cached direct link: downurl hits %d -> %d", downBefore, downAfter)
	}
	// Share sources endpoint exposes the active source.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d/share-sources", libID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("sources status=%d body=%s", rec.Code, rec.Body.String())
	}
	items := dataMap(t, rec)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["status"] != "active" {
		t.Fatalf("sources=%v", items)
	}
}

func TestShareImportResharesToOwnedLinkAndDeletesTransfer(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))

	var shareCode, receiveCode, shareURL, originCode, originReceive string
	var isReshared int
	if err := app.DB.SQL.QueryRow(`
SELECT share_code, receive_code, COALESCE(share_url, ''), COALESCE(origin_share_code, ''),
       COALESCE(origin_receive_code, ''), is_reshared
FROM library_share_source WHERE library_id = ?`, libID).
		Scan(&shareCode, &receiveCode, &shareURL, &originCode, &originReceive, &isReshared); err != nil {
		t.Fatal(err)
	}
	if shareCode == "swtest" || receiveCode == "" || originCode != "swtest" || originReceive != "pw1" || isReshared != 1 {
		t.Fatalf("source not reshared: code=%q receive=%q url=%q origin=%q/%q is_reshared=%d",
			shareCode, receiveCode, shareURL, originCode, originReceive, isReshared)
	}
	if !strings.Contains(shareURL, shareCode) {
		t.Fatalf("share_url=%q does not reference new share code %q", shareURL, shareCode)
	}
	var shareFileID string
	if err := app.DB.SQL.QueryRow(`SELECT file_id FROM library_share_file WHERE share_source_id = (SELECT id FROM library_share_source WHERE library_id = ?) LIMIT 1`, libID).Scan(&shareFileID); err != nil {
		t.Fatal(err)
	}
	if shareFileID == "" || shareFileID == "f1" {
		t.Fatalf("share file id=%q, want id from new share", shareFileID)
	}
	receive, send, del, mkdir := m.writeCounts()
	if receive != 1 || send != 1 || del != 1 || mkdir != 1 {
		t.Fatalf("write counts receive=%d send=%d delete=%d mkdir=%d, want 1/1/1/1", receive, send, del, mkdir)
	}
	m.mu.Lock()
	sh := m.shares[shareCode]
	permanent := sh != nil && sh.Permanent
	recent := m.drive[m.recentDirID]
	recentChildren, recentDeleted := 0, 0
	var wrapper *mockEntry
	if recent != nil {
		recentChildren = len(recent.Children)
		for _, id := range recent.Children {
			child := m.drive[id]
			if child == nil {
				continue
			}
			if child.Deleted {
				recentDeleted++
			}
			if strings.HasPrefix(child.Name, "AmBy-") {
				wrapper = child
			}
		}
	}
	shareInWrapper := sh != nil && len(sh.RootIDs) > 0 && wrapper != nil
	if shareInWrapper {
		childSet := map[string]bool{}
		for _, id := range wrapper.Children {
			childSet[id] = true
		}
		for _, id := range sh.RootIDs {
			if !childSet[id] || id == wrapper.ID {
				shareInWrapper = false
				break
			}
		}
	}
	wrapperExists := false
	for _, e := range m.drive {
		if e.IsDir && !e.Deleted && strings.HasPrefix(e.Name, "AmBy-") {
			wrapperExists = true
			break
		}
	}
	m.mu.Unlock()
	if !permanent {
		t.Fatalf("new share %q is not permanent", shareCode)
	}
	if wrapperExists {
		t.Fatalf("unexpected live AmBy wrapper folder was left behind")
	}
	if recent == nil || recentChildren != 1 || recentDeleted != recentChildren {
		t.Fatalf("transferred wrapper in 最近接收 was not deleted: recent=%v children=%d deleted=%d", recent != nil, recentChildren, recentDeleted)
	}
	if wrapper == nil || !wrapper.Deleted || wrapper.Name != "AmBy-swtest" {
		t.Fatalf("wrapper folder missing or not deleted: %+v", wrapper)
	}
	if !shareInWrapper {
		t.Fatalf("owned share roots %v are not the children inside wrapper %v", sh.RootIDs, wrapper)
	}

	// Playback still goes through the normal share token flow and 302s to CDN.
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/external-link", fmt.Sprintf(`{"file_id":%d}`, fileID), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("external-link status=%d body=%s", rec.Code, rec.Body.String())
	}
	streamURL, _ := dataMap(t, rec)["stream_url"].(string)
	u, err := url.Parse(streamURL)
	if err != nil || u == nil || streamURL == "" {
		t.Fatalf("stream_url=%q err=%v", streamURL, err)
	}
	rec = doRequest(t, app, http.MethodGet, u.RequestURI(), "", map[string]string{"User-Agent": "OwnedSharePlayer/1.0"})
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "cdn.example.com") {
		t.Fatalf("stream status=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}

	// Re-importing the same original link reuses the owned share without
	// transferring or creating another share.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	receive2, send2, del2, mkdir2 := m.writeCounts()
	if receive2 != receive || send2 != send || del2 != del || mkdir2 != mkdir {
		t.Fatalf("re-import triggered another transfer/share: receive=%d send=%d delete=%d mkdir=%d", receive2, send2, del2, mkdir2)
	}
	var sourceCount int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_share_source WHERE library_id = ?`, libID).Scan(&sourceCount); err != nil {
		t.Fatal(err)
	}
	if sourceCount != 1 {
		t.Fatalf("source count=%d, want 1", sourceCount)
	}
}

func TestShareImportLeavesPreexistingRecentEntriesUntouched(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	// A user-owned folder with the same name already sits in 最近接收.
	m.mu.Lock()
	m.drive["keepdir"] = &mockEntry{ID: "keepdir", ParentID: m.recentDirID, Name: "Share Folder", IsDir: true}
	m.drive["keepfile"] = &mockEntry{ID: "keepfile", ParentID: "keepdir", Name: "keep.mkv", Size: 777}
	m.drive["keepdir"].Children = append(m.drive["keepdir"].Children, "keepfile")
	m.drive[m.recentDirID].Children = append(m.drive[m.recentDirID].Children, "keepdir")
	m.mu.Unlock()
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	m.mu.Lock()
	keepDir := m.drive["keepdir"]
	keepFile := m.drive["keepfile"]
	recent := m.drive[m.recentDirID]
	wrapperDeleted := false
	wrapperChildrenDeleted := false
	for _, id := range recent.Children {
		if id == "keepdir" {
			continue
		}
		if e := m.drive[id]; e != nil && strings.HasPrefix(e.Name, "AmBy-") && e.Deleted {
			wrapperDeleted = true
			wrapperChildrenDeleted = len(e.Children) > 0
			for _, childID := range e.Children {
				if child := m.drive[childID]; child == nil || !child.Deleted {
					wrapperChildrenDeleted = false
				}
			}
		}
	}
	m.mu.Unlock()
	if keepDir == nil || keepDir.Deleted || keepFile == nil || keepFile.Deleted {
		t.Fatalf("preexisting 最近接收 entries were deleted: dir=%+v file=%+v", keepDir, keepFile)
	}
	if !wrapperDeleted || !wrapperChildrenDeleted {
		t.Fatalf("newly transferred AmBy wrapper was not deleted from 最近接收 (wrapper=%v children=%v)", wrapperDeleted, wrapperChildrenDeleted)
	}
}

func TestShareImportCreatesRecentReceiveFolderWhenMissing(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	// Simulate a user who deleted the default 最近接收 folder.
	m.mu.Lock()
	m.drive[m.recentDirID].Deleted = true
	m.mu.Unlock()
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	receive, send, del, mkdir := m.writeCounts()
	if receive != 1 || send != 1 || del != 1 || mkdir != 2 {
		t.Fatalf("write counts receive=%d send=%d delete=%d mkdir=%d, want 1/1/1/2", receive, send, del, mkdir)
	}
	m.mu.Lock()
	var created *mockEntry
	for _, e := range m.drive {
		if e.IsDir && !e.Deleted && e.Name == "最近接收" {
			created = e
			break
		}
	}
	deleted := 0
	if created != nil {
		for _, id := range created.Children {
			if child := m.drive[id]; child != nil && child.Deleted {
				deleted++
			}
		}
	}
	m.mu.Unlock()
	if created == nil || len(created.Children) == 0 || deleted != len(created.Children) {
		t.Fatalf("recreated 最近接收 folder or cleanup invalid: folder=%+v deleted=%d", created, deleted)
	}
}

func TestLegacyShareSourceImportDoesNotReshare(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	now := "2026-01-01 00:00:00"
	if _, err := app.DB.SQL.Exec(`
INSERT INTO library_share_source (created_at, updated_at, library_id, account_id, provider, share_code, receive_code, share_url, title, status, last_checked_at, is_reshared)
VALUES (?,?,?,?,?,?,?,?,?,?,?,0)`,
		now, now, libID, accountID, "115", "swtest", "pw1", "https://115.com/s/swtest?password=pw1", "旧分享", "active", now); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	receive, send, del, mkdir := m.writeCounts()
	if receive != 0 || send != 0 || del != 0 || mkdir != 0 {
		t.Fatalf("legacy source must not be reshared: receive=%d send=%d delete=%d mkdir=%d", receive, send, del, mkdir)
	}
	var shareCode, origin string
	var isReshared int
	if err := app.DB.SQL.QueryRow(`SELECT share_code, COALESCE(origin_share_code, ''), is_reshared FROM library_share_source WHERE library_id = ?`, libID).
		Scan(&shareCode, &origin, &isReshared); err != nil {
		t.Fatal(err)
	}
	if shareCode != "swtest" || origin != "" || isReshared != 0 {
		t.Fatalf("legacy source changed: code=%q origin=%q is_reshared=%d", shareCode, origin, isReshared)
	}
}

func TestShareImportFailsWhenDeleteInvalidatesOwnedShare(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	m.setDeleteInvalidatesShare(true)
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	job := waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	if job.Status != "failed" {
		t.Fatalf("job status=%q, want failed when deleting transfer invalidates share", job.Status)
	}
	var status, shareCode string
	var isReshared int
	if err := app.DB.SQL.QueryRow(`SELECT status, share_code, is_reshared FROM library_share_source WHERE library_id = ?`, libID).
		Scan(&status, &shareCode, &isReshared); err != nil {
		t.Fatal(err)
	}
	if status != "error" || shareCode != "swtest" || isReshared != 0 {
		t.Fatalf("source after failed reshare: status=%q code=%q is_reshared=%d", status, shareCode, isReshared)
	}
	var files int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_file WHERE library_id = ?`, libID).Scan(&files); err != nil {
		t.Fatal(err)
	}
	if files != 0 {
		t.Fatalf("failed reshare imported %d files, want 0", files)
	}
}

func TestShareImportRestoresAmByWrapperFromRecycleWhenAlreadyReceived(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	// Simulate a previous attempt that transferred into AmBy-swtest, created
	// the share, deleted the wrapper, and failed before adopting the source.
	m.mu.Lock()
	m.received["swtest"] = true
	wrapper := &mockEntry{ID: "oldwrap", ParentID: m.recentDirID, Name: "AmBy-swtest", IsDir: true, Deleted: true, Size: 12345}
	folder := &mockEntry{ID: "oldfolder", ParentID: "oldwrap", Name: m.folderName, IsDir: true, Deleted: true, Size: 12345}
	file := &mockEntry{ID: "oldfile", ParentID: "oldfolder", Name: m.fileName, Size: m.mediaSize(), Sha1: "abc", Deleted: true}
	folder.Children = []string{"oldfile"}
	wrapper.Children = []string{"oldfolder"}
	m.drive["oldwrap"] = wrapper
	m.drive["oldfolder"] = folder
	m.drive["oldfile"] = file
	m.drive[m.recentDirID].Children = append(m.drive[m.recentDirID].Children, "oldwrap")
	m.recycle["rbw"] = &mockRecycleEntry{ID: "rbw", EntryID: "oldwrap", Name: "AmBy-swtest", ParentID: m.recentDirID, Size: 12345, DTime: 1798390001}
	m.mu.Unlock()

	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	job := waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	if job.Status == "failed" {
		t.Fatalf("import failed: %+v", job.Error)
	}
	receive, send, del, mkdir := m.writeCounts()
	if receive != 0 || send != 1 || del != 1 || mkdir != 0 {
		t.Fatalf("write counts receive=%d send=%d delete=%d mkdir=%d, want 0/1/1/0", receive, send, del, mkdir)
	}
	m.mu.Lock()
	reverts := m.revertHit
	sh := m.shares["swn1"]
	recent := m.drive[m.recentDirID]
	wrapperDeleted := false
	for _, id := range recent.Children {
		if e := m.drive[id]; e != nil && e.Name == "AmBy-swtest" {
			wrapperDeleted = e.Deleted
		}
	}
	m.mu.Unlock()
	if reverts != 1 || !wrapperDeleted {
		t.Fatalf("reverts=%d wrapperDeleted=%v, want 1/true", reverts, wrapperDeleted)
	}
	if sh == nil || len(sh.RootIDs) != 1 || sh.RootIDs[0] != "oldfolder" {
		t.Fatalf("owned share roots=%v, want child inside wrapper", sh)
	}
	var shareCode, path string
	var isReshared int
	if err := app.DB.SQL.QueryRow(`SELECT share_code, is_reshared FROM library_share_source WHERE library_id = ?`, libID).Scan(&shareCode, &isReshared); err != nil {
		t.Fatal(err)
	}
	if shareCode != "swn1" || isReshared != 1 {
		t.Fatalf("source code=%q is_reshared=%d", shareCode, isReshared)
	}
	if err := app.DB.SQL.QueryRow(`SELECT path FROM library_share_file WHERE share_source_id = (SELECT id FROM library_share_source WHERE library_id = ?) LIMIT 1`, libID).Scan(&path); err != nil {
		t.Fatal(err)
	}
	if path != "Share Folder/Movie.mkv" {
		t.Fatalf("share file path=%q, wrapper name leaked into share path", path)
	}
}

func TestShareImportRecoversLegacyDirectTransferFromRecycle(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	// Simulate the pre-wrapper failed attempt: the transferred folder itself
	// sits in the recycle bin and 115 reports the share as already received.
	m.mu.Lock()
	m.received["swtest"] = true
	folder := &mockEntry{ID: "oldfolder", ParentID: m.recentDirID, Name: m.folderName, IsDir: true, Deleted: true}
	file := &mockEntry{ID: "oldfile", ParentID: "oldfolder", Name: m.fileName, Size: m.mediaSize(), Sha1: "abc", Deleted: true}
	folder.Children = []string{"oldfile"}
	m.drive["oldfolder"] = folder
	m.drive["oldfile"] = file
	m.drive[m.recentDirID].Children = append(m.drive[m.recentDirID].Children, "oldfolder")
	m.recycle["rbf"] = &mockRecycleEntry{ID: "rbf", EntryID: "oldfolder", Name: m.folderName, ParentID: m.recentDirID, DTime: 1798390001}
	m.mu.Unlock()

	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	job := waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	if job.Status == "failed" {
		t.Fatalf("import failed: %+v", job.Error)
	}
	receive, send, del, mkdir := m.writeCounts()
	if receive != 1 || send != 1 || del != 2 || mkdir != 1 {
		t.Fatalf("write counts receive=%d send=%d delete=%d mkdir=%d, want 1/1/2/1", receive, send, del, mkdir)
	}
	m.mu.Lock()
	reverts := m.revertHit
	sh := m.shares["swn1"]
	folderDeleted := m.drive["oldfolder"] != nil && m.drive["oldfolder"].Deleted
	m.mu.Unlock()
	if reverts != 1 || !folderDeleted {
		t.Fatalf("reverts=%d folderDeleted=%v, want 1/true", reverts, folderDeleted)
	}
	if sh == nil || len(sh.RootIDs) != 1 || sh.RootIDs[0] != "oldfolder" {
		t.Fatalf("owned share roots=%v, want restored folder", sh)
	}
	var shareCode string
	var isReshared int
	if err := app.DB.SQL.QueryRow(`SELECT share_code, is_reshared FROM library_share_source WHERE library_id = ?`, libID).Scan(&shareCode, &isReshared); err != nil {
		t.Fatal(err)
	}
	if shareCode != "swn1" || isReshared != 1 {
		t.Fatalf("source code=%q is_reshared=%d", shareCode, isReshared)
	}
}

func TestShareImportAlreadyReceivedWithoutRecycleEntryFailsClearly(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	m.mu.Lock()
	m.received["swtest"] = true
	m.mu.Unlock()
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	job := waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	if job.Status != "failed" {
		t.Fatalf("job status=%q, want failed", job.Status)
	}
	msg, _ := job.Error["message"].(string)
	if !strings.Contains(msg, "回收站中只找到 0/1") {
		t.Fatalf("job error=%q, want clear recycle-bin message", msg)
	}
	var status, shareCode string
	var isReshared int
	if err := app.DB.SQL.QueryRow(`SELECT status, share_code, is_reshared FROM library_share_source WHERE library_id = ?`, libID).
		Scan(&status, &shareCode, &isReshared); err != nil {
		t.Fatal(err)
	}
	if status != "error" || shareCode != "swtest" || isReshared != 0 {
		t.Fatalf("source status=%q code=%q is_reshared=%d", status, shareCode, isReshared)
	}
}

func TestVirtualLibraryImportAndPlayback(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := dataMap(t, rec)
	if view["is_virtual"] != true {
		t.Fatalf("view=%v", view)
	}
	libID := int64(view["id"].(float64))
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))

	var fileID int64
	var localBytes int64
	var syntheticPath string
	if err := app.DB.SQL.QueryRow(`SELECT id, local_bytes, file_path FROM library_file WHERE library_id = ? LIMIT 1`, libID).
		Scan(&fileID, &localBytes, &syntheticPath); err != nil {
		t.Fatalf("virtual library_file missing: %v", err)
	}
	if localBytes != 0 || !strings.HasPrefix(syntheticPath, "/virtual/") {
		t.Fatalf("local_bytes=%d path=%q", localBytes, syntheticPath)
	}
	var linked int64
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_share_file WHERE library_file_id = ?`, fileID).Scan(&linked); err != nil || linked != 1 {
		t.Fatalf("share file link count=%d err=%v", linked, err)
	}
	// Playback goes through the normal stream token flow and 302s to CDN.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/external-link",
		fmt.Sprintf(`{"file_id":%d}`, fileID), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("external-link status=%d body=%s", rec.Code, rec.Body.String())
	}
	streamURL, _ := dataMap(t, rec)["stream_url"].(string)
	if streamURL == "" {
		t.Fatalf("stream_url missing: %s", rec.Body.String())
	}
	u, err := url.Parse(streamURL)
	if err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, u.RequestURI(), "", map[string]string{"User-Agent": "VirtualPlayer/2.0"})
	if rec.Code != http.StatusFound {
		t.Fatalf("virtual stream status=%d body=%s", rec.Code, rec.Body.String())
	}
	want := "https://cdn.example.com/movie.mkv?ua=" + url.QueryEscape("VirtualPlayer/2.0")
	if loc := rec.Header().Get("Location"); loc != want {
		t.Fatalf("Location=%q want %q", loc, want)
	}
	// Health check marks a dead share invalid and does not delete metadata.
	m.setDead(true)
	if err := app.runShareHealthCheck(context.Background()); err != nil {
		t.Fatalf("health check: %v", err)
	}
	var status string
	if err := app.DB.SQL.QueryRow(`SELECT status FROM library_share_source WHERE library_id = ?`, libID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "invalid" {
		t.Fatalf("source status=%q want invalid", status)
	}
	var items int
	_ = app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_file WHERE library_id = ?`, libID).Scan(&items)
	if items != 1 {
		t.Fatalf("health check must not delete library files: %d", items)
	}
}

func TestShareImportInvalidLinkMarksSourceInvalid(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	m.setDead(true)
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库2","kind":"tv","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swdead?password=pw"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	job := waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	if job.Status != "succeeded" {
		t.Fatalf("job=%+v", job)
	}
	var status string
	if err := app.DB.SQL.QueryRow(`SELECT status FROM library_share_source WHERE library_id = ?`, libID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "invalid" {
		t.Fatalf("source status=%q want invalid", status)
	}
}

func TestVirtualLibraryScrapesTMDBMetadata(t *testing.T) {
	app := newAcceptanceTestApp(t)
	upstream := newFakeTMDB(t)
	upstream.addMovie(501, "Some Movie", 2020)
	m := newMock115(t)
	m.setNames("Some Movie (2020)", "Some.Movie.2020.1080p.mkv")
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟影视库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))

	var title, source, identity string
	if err := app.DB.SQL.QueryRow(`
SELECT m.title, m.source, f.identity_source
FROM library_file f JOIN media_item m ON m.id = f.media_item_id
WHERE f.library_id = ? LIMIT 1`, libID).Scan(&title, &source, &identity); err != nil {
		t.Fatalf("virtual library metadata not scraped: %v", err)
	}
	if title != "Some Movie" || source != "tmdb" || identity != "resolved" {
		t.Fatalf("title=%q source=%q identity=%q", title, source, identity)
	}
	if upstream.callCount("/3/search/movie") == 0 || upstream.callCount("/3/movie/501") == 0 {
		t.Fatalf("TMDB was not called: %v", upstream.calls)
	}
	var poster string
	if err := app.DB.SQL.QueryRow(`SELECT COALESCE(m.poster_path, '') FROM media_item m JOIN library_file f ON f.media_item_id = m.id WHERE f.library_id = ? LIMIT 1`, libID).Scan(&poster); err != nil {
		t.Fatal(err)
	}
	if poster == "" {
		t.Fatal("scraped movie has no poster_path")
	}
	// Virtual library validation: root paths are rejected.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"bad","kind":"movie","is_virtual":true,"root_paths":["/tmp"]}`, nil, admin...)
	if rec.Code == http.StatusOK {
		t.Fatalf("virtual library accepted root paths: %s", rec.Body.String())
	}
	// A virtual library cannot switch to a regular library.
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/libraries/%d", libID),
		fmt.Sprintf(`{"name":"虚拟影视库","kind":"movie","root_paths":[%q],"is_virtual":false}`, t.TempDir()), nil, admin...)
	if rec.Code == http.StatusOK {
		t.Fatalf("virtual library switched to regular: %s", rec.Body.String())
	}
}

func TestVirtualLibraryFallsBackToEntryDirForObfuscatedFilename(t *testing.T) {
	app := newAcceptanceTestApp(t)
	upstream := newFakeTMDB(t)
	upstream.addMovie(911430, "F1", 2025)
	m := newMock115(t)
	m.setNames("F1 2025 布拉德皮特 4K原盘REMUX 杜比视界 精修简体中字", "FormuIa.1.The.Movie.2025.UHD.BluRay.REMUX.DV.HDR.HEVC.TrueHD7.1.Atmos-老K.mkv")
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟电影库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))

	var title, source, identity, externalID string
	if err := app.DB.SQL.QueryRow(`
SELECT m.title, m.source, f.identity_source, COALESCE(m.external_id, '')
FROM library_file f JOIN media_item m ON m.id = f.media_item_id
WHERE f.library_id = ? LIMIT 1`, libID).Scan(&title, &source, &identity, &externalID); err != nil {
		t.Fatalf("virtual library metadata not scraped: %v", err)
	}
	if title != "F1" || source != "tmdb" || identity != "resolved" || externalID != "911430" {
		t.Fatalf("title=%q source=%q identity=%q external=%q", title, source, identity, externalID)
	}
}

func installFakeShareFFProbe(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "ffprobe.log")
	script := `#!/bin/sh
printf '%s\n' "$@" > "` + logPath + `"
echo '{"streams":[{"codec_type":"video","codec_name":"hevc","width":3840,"height":2160,"avg_frame_rate":"24000/1001","pix_fmt":"yuv420p10le","color_primaries":"bt2020","color_space":"bt2020nc","color_transfer":"smpte2084","disposition":{"default":1}},{"codec_type":"audio","codec_name":"truehd","channels":8,"channel_layout":"7.1","disposition":{"default":1},"tags":{"language":"eng","title":"Atmos"}},{"codec_type":"subtitle","codec_name":"subrip","disposition":{"default":0},"tags":{"language":"chi","title":"简体"}}],"format":{"format_name":"matroska,webm","duration":"9360.5","bit_rate":"60000000"},"chapters":[{"id":1,"start_time":"0","end_time":"120","tags":{"title":"Opening"}}]}'
`
	probePath := filepath.Join(binDir, "ffprobe")
	if err := os.WriteFile(probePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

func TestVirtualLibraryPlaybackForcesDirectRedirect(t *testing.T) {
	app := newAcceptanceTestApp(t)
	probeLog := installFakeShareFFProbe(t)
	m := newMock115(t)
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库直连","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	// A browser capability that cannot match the unprobed codec must still be
	// planned as direct: virtual files have no local path to transcode.
	payload := fmt.Sprintf(`{"file_id":%d,"capability":{"video":[{"codec":"avc1","max_height":1080}],"audio":[],"containers":["mp4"]},"max_height":480,"burn_requested":true}`, fileID)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/decide", payload, map[string]string{"User-Agent": "BrowserPlayer/1.0"}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("decide status=%d body=%s", rec.Code, rec.Body.String())
	}
	decision := dataMap(t, rec)
	if decision["tier"] != float64(0) || decision["outcome"] != "plan" {
		t.Fatalf("decide should force direct tier 0, got %v", decision)
	}
	audioTracks, _ := decision["audio_tracks"].([]any)
	subtitles, _ := decision["subtitles"].([]any)
	if len(audioTracks) != 1 || len(subtitles) != 1 {
		t.Fatalf("probed tracks missing: audio=%v subtitles=%v", decision["audio_tracks"], decision["subtitles"])
	}
	var codec, resolution string
	var duration int
	var chapters string
	if err := app.DB.SQL.QueryRow(`SELECT video_codec, resolution, duration_seconds, chapters FROM library_file WHERE id = ?`, fileID).
		Scan(&codec, &resolution, &duration, &chapters); err != nil {
		t.Fatal(err)
	}
	if codec != "hevc" || resolution != "2160p" || duration != 9360 || !strings.Contains(chapters, "Opening") {
		t.Fatalf("probe not persisted: codec=%q resolution=%q duration=%d chapters=%s", codec, resolution, duration, chapters)
	}
	argsRaw, err := os.ReadFile(probeLog)
	if err != nil {
		t.Fatalf("ffprobe log: %v", err)
	}
	if !strings.Contains(string(argsRaw), "cdn.example.com/movie.mkv") || !strings.Contains(string(argsRaw), "-user_agent") {
		t.Fatalf("ffprobe args=%s", argsRaw)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/sessions", payload, map[string]string{"User-Agent": "BrowserPlayer/1.0"}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("session status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	decision, _ = data["decision"].(map[string]any)
	streamURL, _ := data["stream_url"].(string)
	if decision["tier"] != float64(0) || streamURL == "" {
		t.Fatalf("session should be direct with stream_url, got %s", rec.Body.String())
	}
	source, _ := data["source"].(map[string]any)
	if source["resolution"] != "2160p" || source["video_codec"] != "hevc" {
		t.Fatalf("session source not probed: %v", data["source"])
	}
	u, err := url.Parse(streamURL)
	if err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, u.RequestURI(), "", map[string]string{"User-Agent": "BrowserPlayer/1.0"})
	if rec.Code != http.StatusFound {
		t.Fatalf("stream status=%d body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "cdn.example.com") {
		t.Fatalf("Location=%q, want mock CDN redirect", loc)
	}
	if _, _, down := m.counts(); down != 1 {
		t.Fatalf("probe + redirect should share one cached 115 link, downurl hits=%d", down)
	}
}

func TestVirtualLibraryImportPinsTMDBIDFromDetailPage(t *testing.T) {
	app := newAcceptanceTestApp(t)
	upstream := newFakeTMDB(t)
	upstream.addMovie(501, "Some Movie", 2020)
	m := newMock115(t)
	// The release name is not searchable at all; the TMDB id from the detail
	// page must be enough to scrape the right movie.
	m.setNames("分享目录", "FormuIa.1.The.Movie.2025.UHD.BluRay.REMUX.mkv")
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"],"tmdb_id":501}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	var title, source, identity, externalID string
	if err := app.DB.SQL.QueryRow(`
SELECT m.title, m.source, f.identity_source, COALESCE(m.external_id, '')
FROM library_file f JOIN media_item m ON m.id = f.media_item_id
WHERE f.library_id = ? LIMIT 1`, libID).Scan(&title, &source, &identity, &externalID); err != nil {
		t.Fatalf("pinned virtual import not scraped: %v", err)
	}
	if title != "Some Movie" || source != "tmdb" || identity != "resolved" || externalID != "501" {
		t.Fatalf("title=%q source=%q identity=%q external=%q", title, source, identity, externalID)
	}
}

func TestNormalLibraryShareImportWritesPinnedNFO(t *testing.T) {
	app := newAcceptanceTestApp(t)
	upstream := newFakeTMDB(t)
	upstream.addMovie(502, "Pinned Movie", 2021)
	m := newMock115(t)
	m.setNames("Unsearchable Folder", "FormuIa.1.The.Movie.2021.mkv")
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	root := t.TempDir()
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		fmt.Sprintf(`{"name":"普通库","kind":"movie","root_paths":[%q]}`, root), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && app.Library.ActiveScanJobID(context.Background(), libID) != "" {
		time.Sleep(10 * time.Millisecond)
	}
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"],"tmdb_id":502}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	nfoPath := filepath.Join(root, "Unsearchable Folder", "FormuIa.1.The.Movie.2021.mkv.nfo")
	if _, err := os.Stat(nfoPath); err != nil {
		t.Fatalf("pinned nfo not written: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	var title, externalID string
	for time.Now().Before(deadline) {
		err := app.DB.SQL.QueryRow(`
SELECT m.title, COALESCE(m.external_id, '')
FROM library_file f JOIN media_item m ON m.id = f.media_item_id
WHERE f.library_id = ? LIMIT 1`, libID).Scan(&title, &externalID)
		if err == nil && app.Library.ActiveScanJobID(context.Background(), libID) == "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if title != "Pinned Movie" || externalID != "502" {
		t.Fatalf("normal library not pinned to TMDB: title=%q external=%q", title, externalID)
	}
}

type fakeStorageProvider struct{}

func (fakeStorageProvider) Descriptor() storageprov.Descriptor {
	return storageprov.Descriptor{
		ID:   "quark",
		Name: "Quark",
		Fields: []storageprov.Field{
			{Key: "cookie", Label: "Cookie", Type: "textarea", Required: true, Secret: true},
		},
	}
}

func (fakeStorageProvider) Normalize(credentials map[string]string) (map[string]string, error) {
	cookie := strings.TrimSpace(credentials["cookie"])
	if cookie == "" {
		return nil, &storageprov.Error{Kind: storageprov.KindInvalidCredentials, Message: "cookie required"}
	}
	return map[string]string{"cookie": cookie}, nil
}

func (fakeStorageProvider) Validate(ctx context.Context, credentials map[string]string, userAgent string) (storageprov.AccountInfo, error) {
	return storageprov.AccountInfo{UserID: "q1", UserName: "quark-user"}, nil
}

func TestStorageProvidersListAndGenericCredentials(t *testing.T) {
	app := newAcceptanceTestApp(t)
	m := newMock115(t)
	app.Pan115 = newTest115Client(m)
	app.StorageProviders.Register(fakeStorageProvider{})
	admin := adminCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/storage/providers", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("providers status=%d body=%s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	if !strings.Contains(raw, `"id":"115"`) || !strings.Contains(raw, `"id":"quark"`) {
		t.Fatalf("providers body=%s", raw)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/storage/accounts",
		`{"provider":"quark","name":"我的夸克","credentials":{"cookie":"  QUARKCOOKIE=abc  "}}`, nil, admin...)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create generic status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["provider"] != "quark" || data["provider_name"] != "Quark" || data["user_name"] != "quark-user" {
		t.Fatalf("generic account view=%v", data)
	}
	id := int64(data["id"].(float64))
	var encrypted string
	if err := app.DB.SQL.QueryRow(`SELECT credentials_encrypted FROM storage_account WHERE id = ?`, id).Scan(&encrypted); err != nil {
		t.Fatal(err)
	}
	plain, err := app.Box.Decrypt(encrypted)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plain, `"cookie":"QUARKCOOKIE=abc"`) || strings.Contains(encrypted, "QUARKCOOKIE") {
		t.Fatalf("credentials not normalized/encrypted: plain=%q encrypted=%q", plain, encrypted)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/storage/accounts/%d/check", id), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("check generic status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestLibraryItemDetailReturnsCastAndDirectorAvatars(t *testing.T) {
	app := newAcceptanceTestApp(t)
	upstream := newFakeTMDB(t)
	upstream.addMovie(503, "Avatar Movie", 2022)
	upstream.mu.Lock()
	upstream.movies[503]["credits"] = map[string]any{
		"cast": []any{
			map[string]any{"id": 287, "name": "布拉德·皮特", "character": "Sonny Hayes", "profile_path": "/pitt.jpg"},
		},
		"crew": []any{
			map[string]any{"id": 9340, "name": "导演甲", "job": "Director", "department": "Directing", "profile_path": "/director.jpg"},
		},
	}
	upstream.mu.Unlock()
	m := newMock115(t)
	m.setNames("分享目录", "Avatar.Movie.2022.mkv")
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟库","kind":"movie","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"],"tmdb_id":503}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	var itemID int64
	if err := app.DB.SQL.QueryRow(`SELECT media_item_id FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&itemID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d/items/%d", libID, itemID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	meta, _ := dataMap(t, rec)["local_meta"].(map[string]any)
	actors, _ := meta["actors"].([]any)
	if len(actors) != 1 {
		t.Fatalf("actors=%v", meta["actors"])
	}
	actor := actors[0].(map[string]any)
	thumb, _ := actor["thumb_url"].(string)
	if actor["name"] != "布拉德·皮特" || actor["role"] != "Sonny Hayes" || actor["tmdb_person_id"] != 287.0 ||
		!strings.HasSuffix(thumb, "/pitt.jpg") {
		t.Fatalf("actor view=%v", actor)
	}
	directors, _ := meta["director_credits"].([]any)
	if len(directors) != 1 {
		t.Fatalf("director_credits=%v", meta["director_credits"])
	}
	director := directors[0].(map[string]any)
	dirThumb, _ := director["thumb_url"].(string)
	if director["name"] != "导演甲" || director["tmdb_person_id"] != 9340.0 || !strings.HasSuffix(dirThumb, "/director.jpg") {
		t.Fatalf("director view=%v", director)
	}
}
