package httpapi

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fsBrowseTarget(path string) string {
	if path == "" {
		return "/api/v1/fs/browse"
	}
	return "/api/v1/fs/browse?path=" + url.QueryEscape(path)
}

func fsEntryNames(t *testing.T, data map[string]any) []string {
	t.Helper()
	raw, ok := data["entries"].([]any)
	if !ok {
		t.Fatalf("entries = %T (%v)", data["entries"], data["entries"])
	}
	names := make([]string, 0, len(raw))
	for _, item := range raw {
		entry := item.(map[string]any)
		names = append(names, entry["name"].(string))
	}
	return names
}

func TestFSBrowseListsVisibleDirectories(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	root := filepath.Join(t.TempDir(), "media")
	for _, dir := range []string{"Movies", "anime", ".hidden"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if rec := doRequest(t, app, http.MethodGet, fsBrowseTarget(root), "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous browse status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, fsBrowseTarget(root), "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member browse status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodGet, fsBrowseTarget(root), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin browse status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["path"] != root {
		t.Fatalf("path = %v, want %q", data["path"], root)
	}
	if data["parent"] != filepath.Dir(root) {
		t.Fatalf("parent = %v, want %q", data["parent"], filepath.Dir(root))
	}
	names := fsEntryNames(t, data)
	if strings.Join(names, ",") != "anime,Movies" {
		t.Fatalf("entries = %v, want [anime Movies]", names)
	}
	entries := data["entries"].([]any)
	moviePath := entries[1].(map[string]any)["path"]
	if moviePath != filepath.Join(root, "Movies") {
		t.Fatalf("Movies path = %v", moviePath)
	}

	// A leading double slash is normalized to a single slash.
	rec = doRequest(t, app, http.MethodGet, fsBrowseTarget("/"+root), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("double slash status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec)["path"]; got != root {
		t.Fatalf("double slash path = %v, want %q", got, root)
	}
}

func TestFSBrowseDefaultsToRootAndFollowsSymlinks(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, fsBrowseTarget(""), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("root browse status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["path"] != "/" {
		t.Fatalf("root path = %v, want /", data["path"])
	}
	if parent, present := data["parent"]; !present || parent != nil {
		t.Fatalf("root parent = %v (present=%v), want null", parent, present)
	}

	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(dir, "linked")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	rec = doRequest(t, app, http.MethodGet, fsBrowseTarget(dir), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("symlink browse status=%d body=%s", rec.Code, rec.Body.String())
	}
	if names := fsEntryNames(t, dataMap(t, rec)); strings.Join(names, ",") != "linked,real" {
		t.Fatalf("symlink entries = %v, want [linked real]", names)
	}
}

func TestFSBrowseRejectsBadPaths(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	cases := []struct {
		name    string
		path    string
		key     string
		message string
	}{
		{"relative", "relative/path", "errors.fs.absolutePathRequired", "绝对路径"},
		{"missing", filepath.Join(t.TempDir(), "missing"), "errors.fs.directoryMissing", "目录不存在"},
	}
	for _, tc := range cases {
		rec := doRequest(t, app, http.MethodGet, fsBrowseTarget(tc.path), "", nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
		_, msg, key := errorFields(t, rec)
		if key != tc.key || !strings.Contains(msg, tc.message) || !strings.Contains(msg, tc.path) {
			t.Fatalf("%s msg/key=%q/%q", tc.name, msg, key)
		}
	}

	filePath := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, app, http.MethodGet, fsBrowseTarget(filePath), "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("file status=%d body=%s", rec.Code, rec.Body.String())
	}
	_, msg, key := errorFields(t, rec)
	if key != "errors.fs.notDirectory" || !strings.Contains(msg, "不是目录") {
		t.Fatalf("file msg/key=%q/%q", msg, key)
	}
}
