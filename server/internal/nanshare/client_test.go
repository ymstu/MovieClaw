package nanshare

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSearchRe0LoginCacheAndParsing(t *testing.T) {
	var logins atomic.Int32
	var searchBodies []map[string]any
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/login":
			if r.Method != http.MethodPost {
				t.Errorf("login method=%s", r.Method)
			}
			var req map[string]string
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["username"] != "alice" || req["password"] != "secret" {
				t.Errorf("login body=%v", req)
			}
			logins.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"token": "tok-1", "username": "alice"},
			})
		case "/api/discover/resource/options":
			if got := r.Header.Get("Authorization"); got != "Bearer tok-1" {
				t.Errorf("options auth=%q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"gying_account_id": "g",
				"hdhive_account":   "HDHive",
				"transfer":         map[string]any{},
			})
		case "/api/discover/resource/hdhive":
			if got := r.Header.Get("Authorization"); got != "Bearer tok-1" {
				t.Errorf("search auth=%q", got)
			}
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			searchBodies = append(searchBodies, req)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"resources": []map[string]any{
					{
						"key":                  "hdhive:abc",
						"slug":                 "abc",
						"source":               "hdhive",
						"title":                "奥德赛 (2026)",
						"pan_type":             "guangya",
						"pan_label":            "光鸭",
						"share_size":           "196.13 GiB",
						"video_resolution":     []string{"4K"},
						"unlock_points":        4,
						"is_unlocked":          false,
						"unlocked_users_count": 128,
						"links":                []string{},
						"validate_status":      "valid",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL + "/", Username: "alice", Password: "secret"})
	res, err := c.SearchRe0(context.Background(), 1368337, "movie")
	if err != nil {
		t.Fatalf("SearchRe0: %v", err)
	}
	if res.AccountName != "HDHive" || len(res.Resources) != 1 {
		t.Fatalf("result=%+v", res)
	}
	r := res.Resources[0]
	if r.Key != "hdhive:abc" || r.PanLabel != "光鸭" || r.Title != "奥德赛 (2026)" {
		t.Fatalf("resource=%+v", r)
	}
	if r.UnlockedUsersCount != float64(128) {
		t.Fatalf("unlocked_users_count=%v", r.UnlockedUsersCount)
	}
	if logins.Load() != 1 {
		t.Fatalf("logins=%d", logins.Load())
	}
	mu.Lock()
	if len(searchBodies) != 1 || searchBodies[0]["account_name"] != "HDHive" || searchBodies[0]["media_type"] != "movie" {
		t.Fatalf("search bodies=%v", searchBodies)
	}
	if searchBodies[0]["tmdb_id"].(float64) != 1368337 {
		t.Fatalf("tmdb_id=%v", searchBodies[0]["tmdb_id"])
	}
	mu.Unlock()

	// Second call reuses the cached token and explicit account name.
	c2 := NewClient(Config{BaseURL: srv.URL, Username: "alice", Password: "secret", AccountName: "HDHive"})
	if _, err := c2.SearchRe0(context.Background(), 550, "tv"); err != nil {
		t.Fatalf("second SearchRe0: %v", err)
	}
	if logins.Load() != 1 {
		t.Fatalf("token was not cached, logins=%d", logins.Load())
	}
}

func TestSearchRe0ReloginOn401(t *testing.T) {
	var logins atomic.Int32
	var searchCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/login":
			n := logins.Add(1)
			token := "old"
			if n > 1 {
				token = "new"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"token": token, "username": "alice"}})
		case "/api/discover/resource/hdhive":
			if searchCalls.Add(1) == 1 {
				if got := r.Header.Get("Authorization"); got != "Bearer old" {
					t.Errorf("first auth=%q", got)
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"detail":"expired"}`))
				return
			}
			if got := r.Header.Get("Authorization"); got != "Bearer new" {
				t.Errorf("retry auth=%q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"resources": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Username: "alice", Password: "secret", AccountName: "HDHive"})
	res, err := c.SearchRe0(context.Background(), 1, "movie")
	if err != nil {
		t.Fatalf("SearchRe0: %v", err)
	}
	if res.Resources == nil || len(res.Resources) != 0 {
		t.Fatalf("resources=%#v", res.Resources)
	}
	if logins.Load() != 2 || searchCalls.Load() != 2 {
		t.Fatalf("logins=%d searchCalls=%d", logins.Load(), searchCalls.Load())
	}
}

func TestSearchRe0NestedResponseAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/api/discover/resource/hdhive":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"resources": []map[string]any{
						{"slug": "x", "source": "hdhive", "name": "片名", "pan_type": "115", "links": []string{"https://example.invalid/a"}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, Username: "u", Password: "p", AccountName: "HDHive"})
	res, err := c.SearchRe0(context.Background(), 1, "movie")
	if err != nil {
		t.Fatalf("SearchRe0: %v", err)
	}
	if len(res.Resources) != 1 || res.Resources[0].Key != "hdhive:x" || res.Resources[0].PanLabel != "115" {
		t.Fatalf("resource=%+v", res.Resources)
	}

	if _, err := c.SearchRe0(context.Background(), 0, "movie"); err == nil {
		t.Fatal("expected error for zero tmdb id")
	}
	if _, err := c.SearchRe0(context.Background(), 1, "person"); err == nil {
		t.Fatal("expected error for invalid media type")
	}
	bad := NewClient(Config{BaseURL: srv.URL, Username: "u"})
	if _, err := bad.SearchRe0(context.Background(), 1, "movie"); err == nil || !strings.Contains(err.Error(), "username and password") {
		t.Fatalf("missing password error=%v", err)
	}
}

func TestSearchRe0Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"token": "tok"}})
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, Username: "u", Password: "p", AccountName: "HDHive", Timeout: 20 * time.Millisecond})
	if _, err := c.SearchRe0(context.Background(), 1, "movie"); err == nil {
		t.Fatal("expected timeout error")
	}
}

func TestStringListParsingAndShareFiles(t *testing.T) {
	var raw StringList
	if err := json.Unmarshal([]byte(`"https://115.com/s/a"`), &raw); err != nil || len(raw) != 1 {
		t.Fatalf("string link=%v err=%v", raw, err)
	}
	raw = nil
	if err := json.Unmarshal([]byte(`[{"url":"https://115.com/s/b"},"https://115.com/s/c"]`), &raw); err != nil || len(raw) != 2 || raw[0] != "https://115.com/s/b" {
		t.Fatalf("mixed links=%v err=%v", raw, err)
	}
	var shareReq map[string]any
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/api/discover/resource/share-files":
			mu.Lock()
			_ = json.NewDecoder(r.Body).Decode(&shareReq)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"files": []map[string]any{
					{"id": "f1", "name": "Movie.mkv", "size": 123, "path": "/Movie.mkv", "extra": map[string]any{"share_code": "swx"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, Username: "u", Password: "p", AccountName: "HDHive"})
	res, err := c.ShareFiles(context.Background(), "hdhive", "115", []string{"https://115.com/s/swx"}, "slug-1")
	if err != nil {
		t.Fatalf("ShareFiles: %v", err)
	}
	if !res.Success || len(res.Files) != 1 || res.Files[0].Name != "Movie.mkv" {
		t.Fatalf("result=%+v", res)
	}
	mu.Lock()
	if shareReq["source"] != "hdhive" || shareReq["pan_type"] != "115" || shareReq["slug"] != "slug-1" {
		t.Fatalf("request=%v", shareReq)
	}
	mu.Unlock()
}

func TestResolveShareLinkPayloadAndErrors(t *testing.T) {
	var resolveReq map[string]any
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/api/discover/resource/resolve-link":
			mu.Lock()
			_ = json.NewDecoder(r.Body).Decode(&resolveReq)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"result": map[string]any{"share_url": "https://pan.quark.cn/s/abc123?pwd=XY12"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, Username: "u", Password: "p"})
	got, err := c.ResolveShareLink(context.Background(), "", "", nil, "slug-1")
	if err != nil || got != "https://pan.quark.cn/s/abc123?pwd=XY12" {
		t.Fatalf("ResolveShareLink = %q, %v", got, err)
	}
	mu.Lock()
	if resolveReq["source"] != "hdhive" || resolveReq["pan_type"] != "quark" || resolveReq["slug"] != "slug-1" {
		t.Fatalf("request=%v", resolveReq)
	}
	links, ok := resolveReq["links"].([]any)
	if !ok || len(links) != 0 {
		t.Fatalf("links=%#v (want empty array)", resolveReq["links"])
	}
	mu.Unlock()
	if _, err := c.ResolveShareLink(context.Background(), "hdhive", "quark", nil, ""); err == nil {
		t.Fatal("expected error without slug or links")
	}
}
