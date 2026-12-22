package tmdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestClientAuthModesAndRetry(t *testing.T) {
	var attempts int32
	var gotBearer, gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBearer = r.Header.Get("Authorization")
		gotKey = r.URL.Query().Get("api_key")
		if atomic.AddInt32(&attempts, 1) == 1 {
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id": 300, "title": "某电影"}`))
	}))
	defer srv.Close()
	t.Setenv("TMDB_API_BASE_URL", srv.URL)
	t.Setenv("TMDB_API_KEY", "plain-key")
	c := New()
	out, err := c.GetJSON(context.Background(), "movie/300", nil)
	if err != nil {
		t.Fatal(err)
	}
	if out["title"] != "某电影" || gotKey != "plain-key" || gotBearer != "" {
		t.Fatalf("out=%v key=%q bearer=%q", out, gotKey, gotBearer)
	}
	if atomic.LoadInt32(&attempts) != 2 {
		t.Fatalf("attempts=%d", attempts)
	}
	t.Setenv("TMDB_API_KEY", "eyJhbGciOiJIUzI1NiJ9.payload.sig")
	gotKey = ""
	if _, err := c.GetJSON(context.Background(), "movie/300", nil); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(gotBearer, "Bearer eyJ") || gotKey != "" {
		t.Fatalf("bearer=%q key=%q", gotBearer, gotKey)
	}
}

func TestClientErrorsAndImageURL(t *testing.T) {
	t.Setenv("TMDB_API_KEY", "")
	if _, err := New().GetJSON(context.Background(), "movie/1", nil); !strings.Contains(err.Error(), "尚未配置") {
		t.Fatalf("err=%v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/1":
			w.WriteHeader(http.StatusUnauthorized)
		case "/3/movie/2":
			w.WriteHeader(http.StatusNotFound)
		case "/t/p/w185/a.jpg":
			_, _ = w.Write([]byte("imgbytes"))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	t.Setenv("TMDB_API_BASE_URL", srv.URL+"/3")
	t.Setenv("TMDB_IMAGE_BASE_URL", srv.URL+"/t/p")
	t.Setenv("TMDB_API_KEY", "k")
	c := New()
	if _, err := c.GetJSON(context.Background(), "movie/1", nil); err == nil {
		t.Fatal("expected auth error")
	} else if e, ok := err.(*Error); !ok || e.Kind != "auth" {
		t.Fatalf("err=%T %v", err, err)
	}
	if _, err := c.GetJSON(context.Background(), "movie/2", nil); err == nil {
		t.Fatal("expected not found")
	} else if e, ok := err.(*Error); !ok || e.Kind != "not_found" {
		t.Fatalf("err=%T %v", err, err)
	}
	b, err := c.DownloadImage(context.Background(), "w185", "/a.jpg")
	if err != nil || string(b) != "imgbytes" {
		t.Fatalf("b=%q err=%v", b, err)
	}
	if ImageURL("w185", "/a.jpg") != srv.URL+"/t/p/w185/a.jpg" {
		t.Fatalf("image url=%q", ImageURL("w185", "/a.jpg"))
	}
}
