package pan115

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseShareURL(t *testing.T) {
	cases := []struct {
		in, code, pw string
		wantErr      bool
	}{
		{"https://115.com/s/sw60op83nuc?password=y909#", "sw60op83nuc", "y909", false},
		{"https://115cdn.com/s/abc123", "abc123", "", false},
		{"https://115.com/s/abc123?password=xy12&foo=1", "abc123", "xy12", false},
		{"https://115.com/s/abc123#z9x8", "abc123", "z9x8", false},
		{"abc123", "abc123", "", false},
		{"https://example.com/nope", "", "", true},
	}
	for _, tc := range cases {
		code, pw, err := ParseShareURL(tc.in)
		if (err != nil) != tc.wantErr || code != tc.code || pw != tc.pw {
			t.Errorf("ParseShareURL(%q) = (%q,%q,%v), want (%q,%q,err=%v)", tc.in, code, pw, err, tc.code, tc.pw, tc.wantErr)
		}
	}
}

func TestParseCookie(t *testing.T) {
	got, err := ParseCookie("foo=bar; uid=1; CID=2; SEID=3; KID=4")
	if err != nil || got != "UID=1; CID=2; SEID=3; KID=4" {
		t.Fatalf("ParseCookie = %q, %v", got, err)
	}
	if _, err := ParseCookie("UID=1; CID=2"); err == nil {
		t.Fatal("expected missing field error")
	}
}

func TestMockShareFlowAndRateLimit(t *testing.T) {
	var requests atomic.Int32
	var lastRequest atomic.Int64
	var minGap atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		_ = n
		now := time.Now().UnixNano()
		if prev := lastRequest.Swap(now); prev > 0 {
			gap := now - prev
			old := minGap.Load()
			if old == 0 || gap < old {
				minGap.CompareAndSwap(old, gap)
			}
		}
		switch {
		case r.URL.Path == "/" && r.URL.Query().Get("ac") == "nav":
			if !strings.Contains(r.Header.Get("Cookie"), "UID=1") {
				_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "error": "请重新登录", "errno": 99})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": map[string]any{"user_id": "10086", "user_name": "t***t"}})
		case r.URL.Path == "/share/snap":
			cid := r.URL.Query().Get("cid")
			if cid == "0" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true,
					"data": map[string]any{
						"share_state": 1,
						"shareinfo":   map[string]any{"share_title": "测试分享"},
						"count":       2,
						"list": []map[string]any{
							{"cid": "d1", "pid": "0", "n": "Season 1", "s": 0, "fc": 0},
							{"fid": "f1", "cid": 0, "pid": "0", "n": "movie.mkv", "s": 123, "fc": 1, "sha": "abc"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": map[string]any{
					"share_state": 1,
					"count":       1,
					"list":        []map[string]any{{"fid": "f2", "cid": "d1", "pid": "d1", "n": "S01E01.mkv", "s": 456, "fc": 1}},
				},
			})
		case r.URL.Path == "/os_windows/2.0/share/downurl" && r.Method == http.MethodGet:
			if r.URL.Query().Get("share_code") != "sw1" || r.URL.Query().Get("receive_code") != "pw1" || r.URL.Query().Get("file_id") != "f1" || r.URL.Query().Get("dl") != "1" {
				t.Errorf("query=%v", r.URL.Query())
			}
			if r.Header.Get("User-Agent") != "TestUA" {
				t.Errorf("ua=%q", r.Header.Get("User-Agent"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": map[string]any{
					"fid": "f1",
					"fn":  "movie.mkv",
					"fs":  "123",
					"url": map[string]any{"url": "https://cdnfhnfile.115cdn.net/test?t=1"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(Config{WebAPIBase: srv.URL, ProAPIBase: srv.URL, MyAPIBase: srv.URL, MinInterval: 30 * time.Millisecond, Cooldown: time.Minute})
	ctx := context.Background()
	cookie := "UID=1; CID=2; SEID=3; KID=4"

	info, err := client.ValidateCookie(ctx, cookie, "TestUA")
	if err != nil || info.UserID != "10086" || info.UserName != "t***t" {
		t.Fatalf("ValidateCookie = %+v, %v", info, err)
	}
	listing, err := client.ListShare(ctx, cookie, "TestUA", "sw1", "pw1")
	if err != nil {
		t.Fatalf("ListShare: %v", err)
	}
	if listing.Title != "测试分享" || len(listing.Files) != 3 {
		t.Fatalf("listing=%+v", listing)
	}
	var fileEntry ShareEntry
	for _, f := range listing.Files {
		if f.ID == "f2" {
			fileEntry = f
		}
	}
	if fileEntry.Path != "Season 1/S01E01.mkv" || fileEntry.IsDir {
		t.Fatalf("nested entry=%+v", fileEntry)
	}
	link, err := client.GetShareDownloadURL(ctx, cookie, "TestUA", "sw1", "pw1", "f1")
	if err != nil || link != "https://cdnfhnfile.115cdn.net/test?t=1" {
		t.Fatalf("GetShareDownloadURL = %q, %v", link, err)
	}
	before := requests.Load()
	// Cached link does not hit the upstream.
	if link2, err := client.GetShareDownloadURL(ctx, cookie, "TestUA", "sw1", "pw1", "f1"); err != nil || link2 != link {
		t.Fatalf("cached link = %q, %v", link2, err)
	}
	if requests.Load() != before {
		t.Fatal("cached link should not request upstream")
	}
	if minGap.Load() < int64(20*time.Millisecond) {
		t.Fatalf("requests were not rate limited: gap=%v", time.Duration(minGap.Load()))
	}
}

func TestRiskControlCooldownStopsRetries(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "error": "操作频繁，请稍后再试", "errno": 990001})
	}))
	defer srv.Close()
	client := NewClient(Config{WebAPIBase: srv.URL, ProAPIBase: srv.URL, MyAPIBase: srv.URL, MinInterval: time.Millisecond, Cooldown: time.Minute})
	cookie := "UID=1; CID=2; SEID=3; KID=4"
	_, err := client.ListShare(context.Background(), cookie, "TestUA", "sw1", "pw1")
	if !IsKind(err, KindRiskControl) {
		t.Fatalf("err=%v, want risk control", err)
	}
	_, err = client.ListShare(context.Background(), cookie, "TestUA", "sw1", "pw1")
	if !IsKind(err, KindRiskControl) {
		t.Fatalf("second err=%v, want risk control", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits=%d, want 1", hits.Load())
	}
}

func TestShareInvalidClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "error": "分享不存在或已失效", "errno": 990002})
	}))
	defer srv.Close()
	client := NewClient(Config{WebAPIBase: srv.URL, ProAPIBase: srv.URL, MyAPIBase: srv.URL, MinInterval: time.Millisecond})
	_, err := client.ListShare(context.Background(), "UID=1; CID=2; SEID=3; KID=4", "UA", "sw", "pw")
	if !IsKind(err, KindShareInvalid) {
		t.Fatalf("err=%v, want share invalid", err)
	}
}

func TestListShareAcceptsFreshShareStateZero(t *testing.T) {
	cases := []struct {
		name        string
		dataState   any
		infoState   any
		wantInvalid bool
	}{
		{"fresh share state 0", 0, 0, false},
		{"normal share state 1", 1, 1, false},
		{"boolean true", true, true, false},
		{"canceled state 4", 4, 4, true},
		{"violation state 6", 6, 6, true},
		{"expired state 7", 7, 7, true},
		{"boolean false", false, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true,
					"data": map[string]any{
						"share_state": tc.dataState,
						"shareinfo": map[string]any{
							"share_title":   "测试分享",
							"share_state":   tc.infoState,
							"forbid_reason": "",
						},
						"count": 1,
						"list": []map[string]any{
							{"fid": "f1", "cid": 0, "pid": "0", "n": "movie.mkv", "s": 123, "fc": 1, "sha": "abc"},
						},
					},
				})
			}))
			defer srv.Close()
			client := NewClient(Config{WebAPIBase: srv.URL, ProAPIBase: srv.URL, MyAPIBase: srv.URL, MinInterval: time.Millisecond})
			listing, err := client.ListShare(context.Background(), "UID=1; CID=2; SEID=3; KID=4", "UA", "sw1", "pw1")
			if tc.wantInvalid {
				if !IsKind(err, KindShareInvalid) {
					t.Fatalf("err=%v, want share invalid", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ListShare: %v", err)
			}
			if listing.Title != "测试分享" || len(listing.Files) != 1 {
				t.Fatalf("listing=%+v", listing)
			}
		})
	}
}

func TestParseEnvelopeAcceptsLooseFieldTypes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string // "" means success
	}{
		{"numeric zero error", `{"state":true,"error":0,"errno":"0","data":[]}`, ""},
		{"numeric state", `{"state":1,"error":"","errno":0}`, ""},
		{"string state", `{"state":"true","error":0}`, ""},
		{"errNo fallback auth", `{"state":false,"errNo":"99","message":"请重新登录"}`, KindAuth},
		{"numeric state false risk", `{"state":0,"error":"操作频繁，请稍后再试"}`, KindRiskControl},
		{"already received errno", `{"state":false,"error":"文件已接收，无需重复接收！","errno":4100024}`, KindAlreadyReceived},
		{"already received message", `{"state":false,"error":"你已经转存过该文件"}`, KindAlreadyReceived},
		{"revert not ready is not risk control", `{"state":false,"error":"还原操作尚未执行完成，请稍后再试"}`, KindUpstream},
		{"non json", `<html>blocked</html>`, KindParse},
	}
	for _, tc := range cases {
		_, err := parseEnvelope([]byte(tc.body))
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected err %v", tc.name, err)
			}
			continue
		}
		if !IsKind(err, tc.want) {
			t.Errorf("%s: err=%v, want kind %s", tc.name, err, tc.want)
		}
	}
}

func TestCookieUIDUsesNumericPrefix(t *testing.T) {
	got := cookieUID("UID=341972467_A1_1785000000_abc; CID=2; SEID=3; KID=4")
	if got != "341972467" {
		t.Fatalf("cookieUID = %q, want numeric prefix", got)
	}
	if got := cookieUID("UID=1001; CID=2; SEID=3; KID=4"); got != "1001" {
		t.Fatalf("cookieUID plain = %q", got)
	}
}

func TestDeleteFilesHandlesLooseAndNonJSONResponses(t *testing.T) {
	var mode atomic.Int32 // 0 loose JSON, 1 HTML with entry gone, 2 HTML with entry present
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rb/delete":
			if mode.Load() == 0 {
				_, _ = w.Write([]byte(`{"state":true,"error":0,"errno":"0"}`))
				return
			}
			_, _ = w.Write([]byte(`<html>gateway</html>`))
		case "/files":
			list := []map[string]any{}
			if mode.Load() == 2 {
				list = append(list, map[string]any{"fid": "f1", "cid": "recent", "n": "movie.mkv", "s": 1})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "count": len(list), "data": list})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client := NewClient(Config{WebAPIBase: srv.URL, ProAPIBase: srv.URL, MyAPIBase: srv.URL, MinInterval: time.Millisecond})
	cookie := "UID=1; CID=2; SEID=3; KID=4"
	ctx := context.Background()
	if err := client.DeleteFiles(ctx, cookie, "UA", "recent", []string{"f1"}); err != nil {
		t.Fatalf("loose JSON delete: %v", err)
	}
	mode.Store(1)
	if err := client.DeleteFiles(ctx, cookie, "UA", "recent", []string{"f1"}); err != nil {
		t.Fatalf("HTML response with entry gone should be treated as success: %v", err)
	}
	mode.Store(2)
	if err := client.DeleteFiles(ctx, cookie, "UA", "recent", []string{"f1"}); !IsKind(err, KindParse) {
		t.Fatalf("HTML response with entry still present: err=%v, want parse error", err)
	}
}

func TestTransferShareReturnsAlreadyReceivedAndRecycleBinAPIs(t *testing.T) {
	var revertForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/share/receive":
			_, _ = w.Write([]byte(`{"state":false,"error":"文件已接收，无需重复接收！","errno":4100024}`))
		case "/rb":
			if r.Method != http.MethodGet {
				t.Errorf("/rb method=%s", r.Method)
			}
			_, _ = w.Write([]byte(`{"state":true,"count":1,"data":[{"id":"r1","file_name":"AmBy-sw1","cid":"recent","parent_name":"最近接收","file_size":"12345","dtime":"1798390001"}]}`))
		case "/rb/revert":
			_ = r.ParseForm()
			revertForm = r.PostForm
			_, _ = w.Write([]byte(`{"state":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client := NewClient(Config{WebAPIBase: srv.URL, ProAPIBase: srv.URL, MyAPIBase: srv.URL, MinInterval: time.Millisecond})
	cookie := "UID=341972467_A1_xxx; CID=2; SEID=3; KID=4"
	ctx := context.Background()
	if err := client.TransferShareEntries(ctx, cookie, "UA", "sw1", "pw1", []string{"f1"}, "recent"); !IsKind(err, KindAlreadyReceived) {
		t.Fatalf("TransferShareEntries err=%v, want KindAlreadyReceived", err)
	}
	entries, count, err := client.ListRecycleBin(ctx, cookie, "UA", 0, 100)
	if err != nil || count != 1 || len(entries) != 1 || entries[0].ID != "r1" || entries[0].Size != 12345 || entries[0].ParentID != "recent" {
		t.Fatalf("ListRecycleBin = %+v, count=%d, err=%v", entries, count, err)
	}
	if err := client.RevertRecycleBin(ctx, cookie, "UA", []string{"r1"}); err != nil {
		t.Fatalf("RevertRecycleBin: %v", err)
	}
	if revertForm.Get("rid[0]") != "r1" {
		t.Fatalf("revert form=%v", revertForm)
	}
}
