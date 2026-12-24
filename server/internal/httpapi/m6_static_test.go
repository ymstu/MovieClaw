package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestM6StaticFrontendHostedByGo(t *testing.T) {
	webDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<html>movieclaw</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(webDir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "assets", "app.js"), []byte("console.log('ok')"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOVIECLAW_WEB_DIR", webDir)
	app := newTestApp(t)
	t.Setenv("MOVIECLAW_WEB_DIR", webDir)
	app.WebDir = staticWebDir()

	root := doRequest(t, app, http.MethodGet, "/", "", nil)
	if root.Code != http.StatusOK || root.Body.String() != "<html>movieclaw</html>" {
		t.Fatalf("root status=%d body=%q", root.Code, root.Body.String())
	}
	if cc := root.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("root cache-control=%q", cc)
	}
	spa := doRequest(t, app, http.MethodGet, "/library/1", "", nil)
	if spa.Code != http.StatusOK || spa.Body.String() != "<html>movieclaw</html>" {
		t.Fatalf("spa fallback status=%d body=%q", spa.Code, spa.Body.String())
	}
	if cc := spa.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("spa cache-control=%q", cc)
	}
	asset := doRequest(t, app, http.MethodGet, "/assets/app.js", "", nil)
	if asset.Code != http.StatusOK || asset.Body.String() != "console.log('ok')" {
		t.Fatalf("asset status=%d body=%q", asset.Code, asset.Body.String())
	}
	if cc := asset.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Fatalf("asset cache-control=%q", cc)
	}
	missingAsset := doRequest(t, app, http.MethodGet, "/assets/missing.js", "", nil)
	if missingAsset.Code != http.StatusNotFound || !strings.Contains(missingAsset.Body.String(), `"detail":"Not Found"`) {
		t.Fatalf("missing asset status=%d body=%q", missingAsset.Code, missingAsset.Body.String())
	}
	apiMissing := doRequest(t, app, http.MethodGet, "/api/v1/nope", "", nil)
	if apiMissing.Code != http.StatusNotFound || !strings.Contains(apiMissing.Body.String(), `"detail":"Not Found"`) {
		t.Fatalf("api missing status=%d body=%q", apiMissing.Code, apiMissing.Body.String())
	}
	jellyfinPage := doRequest(t, app, http.MethodGet, "/sessions/42", "", nil)
	if jellyfinPage.Code != http.StatusOK || jellyfinPage.Body.String() != "<html>movieclaw</html>" {
		t.Fatalf("sessions page status=%d body=%q", jellyfinPage.Code, jellyfinPage.Body.String())
	}
	jellyfinAPI := doRequest(t, app, http.MethodGet, "/library/virtualfolders", "", nil)
	if jellyfinAPI.Code != http.StatusUnauthorized {
		t.Fatalf("jellyfin api status=%d body=%q", jellyfinAPI.Code, jellyfinAPI.Body.String())
	}
	post := doRequest(t, app, http.MethodPost, "/", "", nil)
	if post.Code != http.StatusNotFound {
		t.Fatalf("POST / status=%d body=%q", post.Code, post.Body.String())
	}
}
