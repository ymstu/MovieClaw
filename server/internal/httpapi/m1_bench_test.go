package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/config"
	"github.com/movieclaw/movieclaw/server/internal/seed"
)

func newBenchAcceptanceApp(b *testing.B) *App {
	b.Helper()
	dir := b.TempDir()
	for _, key := range []string{
		"APP_NAME", "APP_ENV", "DATABASE_URL", "MASTER_KEY", "SECRET_KEY_FILE",
		"MEDIA_DIR", "METADATA_DIR", "LOG_DIR", "SESSION_COOKIE_SECURE",
	} {
		b.Setenv(key, "")
	}
	b.Setenv("MOVIECLAW_DATA_DIR", dir)
	if _, err := seed.Generate(context.Background(), seed.Options{DataDir: dir, Profile: "acceptance"}); err != nil {
		b.Fatalf("seed acceptance: %v", err)
	}
	cfg, err := config.Load()
	if err != nil {
		b.Fatalf("config.Load: %v", err)
	}
	app, err := New(context.Background(), cfg)
	if err != nil {
		b.Fatalf("httpapi.New: %v", err)
	}
	b.Cleanup(func() { _ = app.Close() })
	return app
}

func benchRequest(app *App, method, target, body string, cookies []*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	app.Router.ServeHTTP(rec, req)
	return rec
}

func benchLogin(b *testing.B, app *App) []*http.Cookie {
	b.Helper()
	rec := benchRequest(app, http.MethodPost, "/api/v1/auth/login", `{"username":"admin","password":"s3cret-pass"}`, nil)
	if rec.Code != http.StatusOK {
		b.Fatalf("bench login status=%d body=%s", rec.Code, rec.Body.String())
	}
	return rec.Result().Cookies()
}

func benchGet(b *testing.B, app *App, target string, cookies []*http.Cookie) {
	for i := 0; i < b.N; i++ {
		rec := benchRequest(app, http.MethodGet, target, "", cookies)
		if rec.Code != http.StatusOK {
			b.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkM1Libraries(b *testing.B) {
	app := newBenchAcceptanceApp(b)
	cookies := benchLogin(b, app)
	b.ReportAllocs()
	b.ResetTimer()
	benchGet(b, app, "/api/v1/libraries", cookies)
}

func BenchmarkM1LibraryItems(b *testing.B) {
	app := newBenchAcceptanceApp(b)
	cookies := benchLogin(b, app)
	b.ReportAllocs()
	b.ResetTimer()
	benchGet(b, app, "/api/v1/libraries/1/items?page=1&page_size=60", cookies)
}

func BenchmarkM1Search(b *testing.B) {
	app := newBenchAcceptanceApp(b)
	cookies := benchLogin(b, app)
	b.ReportAllocs()
	b.ResetTimer()
	benchGet(b, app, "/api/v1/search/library?q=mdy", cookies)
}

func BenchmarkM1ItemDetail(b *testing.B) {
	app := newBenchAcceptanceApp(b)
	cookies := benchLogin(b, app)
	b.ReportAllocs()
	b.ResetTimer()
	benchGet(b, app, "/api/v1/libraries/1/items/1", cookies)
}
