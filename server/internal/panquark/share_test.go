package panquark

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestParseShareURL(t *testing.T) {
	cases := []struct {
		raw, password, pwdID, passcode string
		wantErr                        bool
	}{
		{"https://pan.quark.cn/s/abc123?pwd=XY12", "", "abc123", "XY12", false},
		{"https://pan.quark.cn/s/abc123?foo=1&pwd=a%2Db", "", "abc123", "a-b", false},
		{"pan.quark.cn/s/abc123", "9999", "abc123", "9999", false},
		{"链接：https://pan.quark.cn/s/abc123 提取码：abcd", "", "abc123", "abcd", false},
		{"https://example.com/s/abc", "", "", "", true},
		{"", "", "", "", true},
	}
	for _, tc := range cases {
		got, err := ParseShareURL(tc.raw, tc.password)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseShareURL(%q) expected error", tc.raw)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseShareURL(%q): %v", tc.raw, err)
			continue
		}
		if got.PwdID != tc.pwdID || got.Passcode != tc.passcode || got.URL != "https://pan.quark.cn/s/"+tc.pwdID {
			t.Errorf("ParseShareURL(%q) = %+v", tc.raw, got)
		}
	}
}

func TestShareTokenTreeSaveAndSavedFIDs(t *testing.T) {
	var mu sync.Mutex
	var tokenBody map[string]any
	var saveBody map[string]any
	var tokenReferer, detailReferer, saveReferer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/1/clouddrive/share/sharepage/token":
			if r.Method != http.MethodPost || r.URL.Query().Get("pr") != "ucpro" || r.URL.Query().Get("fr") != "pc" {
				t.Errorf("token request method=%s query=%v", r.Method, r.URL.Query())
			}
			if r.Header.Get("Cookie") != "__pus=pus-1; __puus=puus-1" {
				t.Errorf("token cookie=%q", r.Header.Get("Cookie"))
			}
			mu.Lock()
			tokenReferer = r.Header.Get("Referer")
			_ = json.NewDecoder(r.Body).Decode(&tokenBody)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"stoken":"st-1","title":"Share"}}`))
		case "/1/clouddrive/share/sharepage/detail":
			mu.Lock()
			detailReferer = r.Header.Get("Referer")
			mu.Unlock()
			if r.URL.Query().Get("pwd_id") != "abc123" || r.URL.Query().Get("stoken") != "st-1" {
				t.Errorf("detail query=%v", r.URL.Query())
			}
			switch r.URL.Query().Get("pdir_fid") {
			case "0":
				_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"list":[
					{"fid":"dir-1","file_name":"Season 1","dir":true,"share_fid_token":"td1"},
					{"fid":"root-file","file_name":"Readme.txt","size":10,"dir":false,"share_fid_token":"tf0"}
				]}}`))
			case "dir-1":
				_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"list":[
					{"fid":"ep-1","file_name":"Show.S01E01.mkv","size":100,"file":true,"share_fid_token":"tf1"}
				]}}`))
			default:
				t.Errorf("unexpected pdir_fid=%q", r.URL.Query().Get("pdir_fid"))
				_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"list":[]}}`))
			}
		case "/1/clouddrive/share/sharepage/save":
			if r.Method != http.MethodPost {
				t.Errorf("save method=%s", r.Method)
			}
			mu.Lock()
			saveReferer = r.Header.Get("Referer")
			_ = json.NewDecoder(r.Body).Decode(&saveBody)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"task_id":"qt-share","status":2}}`))
		case "/1/clouddrive/task":
			if r.URL.Query().Get("task_id") != "qt-share" {
				t.Errorf("task id=%q", r.URL.Query().Get("task_id"))
			}
			_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"task_id":"qt-share","status":2,"progress":100,"save_as":{"save_as_top_fids":["saved-1"]}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{PanBase: srv.URL, DriveBase: srv.URL, UOPBase: srv.URL})
	cookie := "__pus=pus-1; __puus=puus-1"
	stoken, err := c.ShareToken(context.Background(), cookie, DefaultUA, "abc123", "XY12")
	if err != nil || stoken != "st-1" {
		t.Fatalf("ShareToken = %q, %v", stoken, err)
	}
	mu.Lock()
	if tokenBody["pwd_id"] != "abc123" || tokenBody["passcode"] != "XY12" || tokenBody["support_visit_limit_private_share"] != true {
		t.Fatalf("token body=%v", tokenBody)
	}
	if tokenReferer != "https://pan.quark.cn/s/abc123" {
		t.Fatalf("token referer=%q", tokenReferer)
	}
	mu.Unlock()

	files, err := c.ListShareTree(context.Background(), cookie, DefaultUA, "abc123", stoken)
	if err != nil {
		t.Fatalf("ListShareTree: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("files=%+v", files)
	}
	// Sorted by path: Season 1/Show... before Readme? 'R' < 'S', so Readme first.
	if files[0].FileName != "Readme.txt" || files[0].Path != "Readme.txt" || files[0].ParentID != "0" {
		t.Fatalf("file[0]=%+v", files[0])
	}
	if files[1].FileName != "Show.S01E01.mkv" || files[1].Path != "Season 1/Show.S01E01.mkv" || files[1].ParentID != "dir-1" {
		t.Fatalf("file[1]=%+v", files[1])
	}
	mu.Lock()
	if detailReferer != "https://pan.quark.cn/s/abc123" {
		t.Fatalf("detail referer=%q", detailReferer)
	}
	mu.Unlock()

	taskID, saved, err := c.SaveShareFile(context.Background(), cookie, DefaultUA, "abc123", stoken, "target-dir", files[1])
	if err != nil || taskID != "qt-share" {
		t.Fatalf("SaveShareFile = %q, %v", taskID, err)
	}
	if len(saved) != 0 {
		t.Fatalf("SaveShareFile saved=%v", saved)
	}
	mu.Lock()
	if saveReferer != "https://pan.quark.cn/s/abc123" {
		t.Fatalf("save referer=%q", saveReferer)
	}
	if saveBody["pwd_id"] != "abc123" || saveBody["stoken"] != "st-1" || saveBody["pdir_fid"] != "dir-1" ||
		saveBody["to_pdir_fid"] != "target-dir" || saveBody["scene"] != "link" {
		t.Fatalf("save body=%v", saveBody)
	}
	fids, _ := saveBody["fid_list"].([]any)
	tokens, _ := saveBody["fid_token_list"].([]any)
	if len(fids) != 1 || fids[0] != "ep-1" || len(tokens) != 1 || tokens[0] != "tf1" {
		t.Fatalf("save fids=%v tokens=%v", fids, tokens)
	}
	mu.Unlock()

	task, err := c.GetTask(context.Background(), cookie, DefaultUA, "qt-share")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if len(task.SavedFIDs) != 1 || task.SavedFIDs[0] != "saved-1" {
		t.Fatalf("SavedFIDs=%v", task.SavedFIDs)
	}

	// Empty task id with status 2 means the transfer completed synchronously.
	if _, _, err := c.SaveShareFile(context.Background(), cookie, DefaultUA, "abc123", stoken, "target-dir", ShareEntry{}); err == nil || !strings.Contains(err.Error(), "缺少转存令牌") {
		t.Fatalf("invalid share entry err=%v", err)
	}
}

func TestShareTokenClassifiesInvalidShare(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":400,"code":41008,"message":"分享链接已失效"}`))
	}))
	defer srv.Close()
	c := NewClient(Config{PanBase: srv.URL, DriveBase: srv.URL, UOPBase: srv.URL})
	_, err := c.ShareToken(context.Background(), "cookie", DefaultUA, "expired", "")
	if err == nil {
		t.Fatal("expected invalid share error")
	}
	var pe *Error
	if !errors.As(err, &pe) || pe.Kind != KindShareInvalid || pe.Message != "分享链接已失效" {
		t.Fatalf("err=%v", err)
	}
}

func TestSaveShareFileImmediateResponseReturnsSavedFIDs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/1/clouddrive/share/sharepage/save" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"finish":true,"save_as":{"save_as_top_fids":["saved-immediate"]}}}`))
	}))
	defer srv.Close()
	c := NewClient(Config{PanBase: srv.URL, DriveBase: srv.URL, UOPBase: srv.URL})
	entry := ShareEntry{FID: "fid-1", ShareFIDToken: "tok-1", ParentID: "0"}
	taskID, saved, err := c.SaveShareFile(context.Background(), "cookie", DefaultUA, "abc", "st", "target", entry)
	if err != nil || taskID != "" || len(saved) != 1 || saved[0] != "saved-immediate" {
		t.Fatalf("SaveShareFile = (%q, %v, %v)", taskID, saved, err)
	}
}
