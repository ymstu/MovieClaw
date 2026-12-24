package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestImageProxyAuthValidationCacheAndErrors(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	origResolve := shareProxyResolve
	origClient := shareProxyClient
	defer func() {
		shareProxyResolve = origResolve
		shareProxyClient = origClient
	}()
	shareProxyResolve = func(_ context.Context, host string) ([]net.IP, error) {
		switch host {
		case "img.example.com", "image.tmdb.org":
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		case "intranet.evil.example":
			return []net.IP{net.ParseIP("10.0.0.8")}, nil
		}
		return nil, fmt.Errorf("no such host")
	}
	upstreamHits := map[string]int{}
	flakyAttempts := 0
	shareProxyClient = &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		Transport: shareProxyRoundTrip(func(req *http.Request) (*http.Response, error) {
			upstreamHits[req.URL.Path]++
			switch req.URL.Path {
			case "/a.jpg":
				return shareProxyTestResponse(200, "image/jpeg; charset=binary", "jpeg-a", nil), nil
			case "/b.png":
				return shareProxyTestResponse(200, "image/png", "png-b", nil), nil
			case "/html":
				return shareProxyTestResponse(200, "text/html", "<html>", nil), nil
			case "/flaky.jpg":
				flakyAttempts++
				if flakyAttempts < 3 {
					return nil, fmt.Errorf("connection reset by peer")
				}
				return shareProxyTestResponse(200, "image/jpeg", "jpeg-flaky", nil), nil
			}
			return shareProxyTestResponse(404, "", "", nil), nil
		}),
	}

	// Login is required before any query validation.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/images/proxy", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous proxy status=%d body=%s", rec.Code, rec.Body.String())
	}

	base := "/api/v1/images/proxy"
	for _, tc := range []struct {
		target string
		typ    string
	}{
		{base, "missing"},
		{base + "?url=", "string_too_short"},
		{base + "?url=" + strings.Repeat("a", 2049), "string_too_long"},
		{base + "?url=" + url.QueryEscape("https://image.tmdb.org/a.jpg") + "&variant=bad", "literal_error"},
		{base + "?url=" + url.QueryEscape("https://image.tmdb.org/a.jpg") + "&w=0", "greater_than_equal"},
		{base + "?url=" + url.QueryEscape("https://image.tmdb.org/a.jpg") + "&w=10001", "less_than_equal"},
	} {
		rec = doRequest(t, app, http.MethodGet, tc.target, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("proxy %s status=%d body=%s", tc.target, rec.Code, rec.Body.String())
		}
		if details := validationDetailList(t, rec); len(details) != 1 || details[0]["type"] != tc.typ {
			t.Fatalf("proxy %s details=%v", tc.target, details)
		}
	}

	for _, tc := range []struct {
		rawURL string
		key    string
	}{
		{"ftp://img.example.com/a.jpg", "errors.images.urlInvalid"},
		{"https://127.0.0.1/a.jpg", "errors.images.ipForbidden"},
		{"https://img.example.com:8443/a.jpg", "errors.images.portInvalid"},
		{"https://user:pass@img.example.com/a.jpg", "errors.images.urlInvalid"},
		{"https://intranet.evil.example/a.jpg", "errors.images.privateAddress"},
	} {
		rec = doRequest(t, app, http.MethodGet, base+"?url="+url.QueryEscape(tc.rawURL), "", nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("proxy %s status=%d body=%s", tc.rawURL, rec.Code, rec.Body.String())
		}
		if code, _, key := errorFields(t, rec); code != "BAD_REQUEST" || key != tc.key {
			t.Fatalf("proxy %s code/key=%q/%q want %q", tc.rawURL, code, key, tc.key)
		}
	}

	target := base + "?url=" + url.QueryEscape("https://image.tmdb.org/a.jpg") + "&w=240"
	rec = doRequest(t, app, http.MethodGet, target, "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "jpeg-a" {
		t.Fatalf("proxy hit status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Type") != "image/jpeg" ||
		rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("proxy headers ct=%q cc=%q", rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"))
	}
	sum := sha256.Sum256([]byte("https://image.tmdb.org/a.jpg"))
	digest := hex.EncodeToString(sum[:])
	cachePath := filepath.Join(app.Cfg.ImageCacheDir, digest[:2], digest)
	if data, err := os.ReadFile(cachePath); err != nil || string(data) != "jpeg-a" {
		t.Fatalf("cache content=%q err=%v", data, err)
	}
	if _, err := os.Stat(cachePath + ".json"); err != nil {
		t.Fatalf("cache metadata missing: %v", err)
	}
	if upstreamHits["/a.jpg"] != 1 {
		t.Fatalf("upstream a hits=%d", upstreamHits["/a.jpg"])
	}

	// Second request hits the disk cache without touching the upstream.
	rec = doRequest(t, app, http.MethodGet, target, "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "jpeg-a" {
		t.Fatalf("proxy cached status=%d body=%q", rec.Code, rec.Body.String())
	}
	if upstreamHits["/a.jpg"] != 1 {
		t.Fatalf("cached request reached upstream: hits=%d", upstreamHits["/a.jpg"])
	}

	rec = doRequest(t, app, http.MethodGet, base+"?url="+url.QueryEscape("https://image.tmdb.org/b.png")+"&variant=poster-card", "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "png-b" || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("proxy png status=%d ct=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodGet, base+"?url="+url.QueryEscape("https://image.tmdb.org/flaky.jpg"), "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "jpeg-flaky" || flakyAttempts != 3 {
		t.Fatalf("proxy flaky status=%d body=%q attempts=%d", rec.Code, rec.Body.String(), flakyAttempts)
	}

	rec = doRequest(t, app, http.MethodGet, base+"?url="+url.QueryEscape("https://image.tmdb.org/html"), "", nil, admin...)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("proxy html status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, key := errorFields(t, rec); code != "UPSTREAM_ERROR" || key != "errors.images.contentTypeInvalid" {
		t.Fatalf("proxy html code/key=%q/%q", code, key)
	}
}
