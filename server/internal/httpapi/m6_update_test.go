package httpapi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/contracts"
	"github.com/movieclaw/movieclaw/server/internal/db"
)

// ---------------------------------------------------------------------------
// Fake GitHub / download upstream
// ---------------------------------------------------------------------------

type m6RecordedRequest struct {
	Method string
	Path   string
	Header http.Header
}

type m6Upstream struct {
	server *httptest.Server

	mu sync.Mutex
	// configurable responses (set before requests)
	tag             string
	manifest        []byte
	sig             []byte
	artifact        []byte
	body            string
	publishedAt     string
	includeSig      bool
	includeManifest bool
	etag            string
	releaseStatus   int
	releaseHeaders  http.Header
	manifestStatus  int
	artifactStatus  int

	// observations
	requests    []m6RecordedRequest
	api200      int
	notModified int
}

func newM6Upstream(t *testing.T, u *m6Upstream) *m6Upstream {
	t.Helper()
	if u.tag == "" {
		u.tag = "v0.55.0"
	}
	if u.body == "" {
		u.body = "Release notes for the new version"
	}
	if u.publishedAt == "" {
		u.publishedAt = "2026-12-01T08:00:00Z"
	}
	u.includeManifest = true
	u.includeSig = true
	u.server = httptest.NewServer(http.HandlerFunc(u.handle))
	t.Cleanup(u.server.Close)
	return u
}

func (u *m6Upstream) apiBase() string { return u.server.URL + "/github" }
func (u *m6Upstream) mirror() string  { return u.server.URL + "/mirror" }

func (u *m6Upstream) releaseJSON() map[string]any {
	assets := []map[string]any{}
	if u.includeManifest {
		assets = append(assets, map[string]any{
			"name":                 "manifest.json",
			"browser_download_url": u.server.URL + "/assets/manifest.json",
		})
	}
	if u.includeSig {
		assets = append(assets, map[string]any{
			"name":                 "manifest.json.sig",
			"browser_download_url": u.server.URL + "/assets/manifest.json.sig",
		})
	}
	return map[string]any{
		"tag_name":     u.tag,
		"draft":        false,
		"prerelease":   false,
		"body":         u.body,
		"published_at": u.publishedAt,
		"assets":       assets,
	}
}

func (u *m6Upstream) handle(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.requests = append(u.requests, m6RecordedRequest{
		Method: r.Method,
		Path:   r.URL.Path,
		Header: r.Header.Clone(),
	})
	path := r.URL.Path
	writeJSON := func(status int, value any) {
		raw, _ := json.Marshal(value)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(raw)
	}
	if strings.HasPrefix(path, "/github/repos/movieclaw/movieclaw") {
		if u.releaseStatus != 0 {
			for k, values := range u.releaseHeaders {
				for _, v := range values {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(u.releaseStatus)
			return
		}
		if u.etag != "" {
			w.Header().Set("ETag", u.etag)
			if r.Header.Get("If-None-Match") == u.etag {
				u.notModified++
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		u.api200++
		switch {
		case strings.HasSuffix(path, "/git/matching-refs/tags/v"):
			writeJSON(http.StatusOK, []map[string]any{{"ref": "refs/tags/" + u.tag}})
		case strings.HasSuffix(path, "/releases/tags/"+u.tag):
			writeJSON(http.StatusOK, u.releaseJSON())
		case strings.HasSuffix(path, "/releases"):
			writeJSON(http.StatusOK, []map[string]any{u.releaseJSON()})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	if strings.Contains(path, "manifest.json.sig") {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(u.sig)
		return
	}
	if strings.Contains(path, "manifest.json") {
		if u.manifestStatus != 0 {
			w.WriteHeader(u.manifestStatus)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(u.manifest)
		return
	}
	if strings.HasSuffix(path, ".tar.gz") {
		if u.artifactStatus != 0 {
			w.WriteHeader(u.artifactStatus)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(u.artifact)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func (u *m6Upstream) recorded() []m6RecordedRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]m6RecordedRequest(nil), u.requests...)
}

func (u *m6Upstream) counts() (api200, notModified int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.api200, u.notModified
}

func (u *m6Upstream) set(fn func(u *m6Upstream)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	fn(u)
}

// ---------------------------------------------------------------------------
// Artifact / manifest / overlay helpers
// ---------------------------------------------------------------------------

type m6TarEntry struct {
	Name     string
	Data     []byte
	Mode     int64
	Typeflag byte
}

func m6TarGz(t *testing.T, entries ...m6TarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		mode := entry.Mode
		if mode == 0 {
			mode = 0o644
		}
		typeflag := entry.Typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     entry.Name,
			Mode:     mode,
			Size:     int64(len(entry.Data)),
			Typeflag: typeflag,
		}
		if typeflag != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if typeflag == tar.TypeReg {
			if _, err := tw.Write(entry.Data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func m6Artifact(t *testing.T, content string) []byte {
	t.Helper()
	return m6TarGz(t, m6TarEntry{Name: "movieclaw", Data: []byte(content), Mode: 0o755})
}

func m6NewSigningKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func m6Sign(priv ed25519.PrivateKey, raw []byte) []byte {
	return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw)))
}

func m6Manifest(t *testing.T, version string, requiresRuntime int, artifact []byte, overrides map[string]any) []byte {
	t.Helper()
	sum := sha256.Sum256(artifact)
	files := map[string]any{
		"movieclaw.tar.gz": map[string]any{
			"sha256": hex.EncodeToString(sum[:]),
			"size":   len(artifact),
		},
	}
	obj := map[string]any{
		"version":          version,
		"requires_runtime": requiresRuntime,
		"files":            files,
		"alembic_heads":    []string{contracts.AlembicHead},
	}
	for k, v := range overrides {
		obj[k] = v
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func m6WriteFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

func m6WriteOverlay(t *testing.T, updatesDir, version string, requiresRuntime int, heads []string, info map[string]any) string {
	t.Helper()
	vdir := filepath.Join(updatesDir, "versions", "v"+version)
	if err := os.MkdirAll(vdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if len(heads) == 0 {
		heads = []string{contracts.AlembicHead}
	}
	manifest := map[string]any{
		"version":          version,
		"requires_runtime": requiresRuntime,
		"files": map[string]any{
			"movieclaw.tar.gz": map[string]any{"sha256": strings.Repeat("0", 64), "size": 1},
		},
		"alembic_heads": heads,
	}
	raw, _ := json.Marshal(manifest)
	m6WriteFile(t, filepath.Join(vdir, "manifest.json"), raw, 0o644)
	m6WriteFile(t, filepath.Join(vdir, "movieclaw"), []byte("#!/bin/sh\n"), 0o755)
	if info != nil {
		infoRaw, _ := json.Marshal(info)
		m6WriteFile(t, filepath.Join(vdir, "release-info.json"), infoRaw, 0o644)
	}
	return vdir
}

func m6Symlink(t *testing.T, target, link string) {
	t.Helper()
	_ = os.Remove(link)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func m6ReadLink(t *testing.T, link string) string {
	t.Helper()
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("readlink %s: %v", link, err)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	return filepath.Clean(target)
}

func m6WriteBackup(t *testing.T, app *App, updatesDir, fromVersion, revision, takenAt string, seq int) string {
	t.Helper()
	backupDir := filepath.Join(updatesDir, "backup")
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(backupDir, fmt.Sprintf("movieclaw-v%s-20260101-1200%02d000000.db", fromVersion, seq))
	if err := db.BackupSQLite(context.Background(), app.Cfg.DatabasePath, path); err != nil {
		t.Fatalf("backup sqlite: %v", err)
	}
	sidecar, _ := json.Marshal(map[string]any{
		"from_version": fromVersion,
		"alembic_rev":  revision,
		"taken_at":     takenAt,
	})
	m6WriteFile(t, path+".json", sidecar, 0o644)
	return path
}

func m6WaitProgress(t *testing.T, app *App, admin []*http.Cookie) map[string]any {
	t.Helper()
	var last map[string]any
	m5WaitFor(t, 8*time.Second, "update progress terminal phase", func() bool {
		rec := doRequest(t, app, http.MethodGet, "/api/v1/app/update/progress", "", nil, admin...)
		if rec.Code != http.StatusOK {
			return false
		}
		last = dataMap(t, rec)
		phase, _ := last["phase"].(string)
		return phase == "restarting" || phase == "failed"
	})
	return last
}

func m6CaptureRestart(app *App) chan int {
	ch := make(chan int, 4)
	app.Restart = func(code int) {
		select {
		case ch <- code:
		default:
		}
	}
	return ch
}

func m6RequireRestart(t *testing.T, ch chan int, want int) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("restart exit code = %d, want %d", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for restart exit code %d", want)
	}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestM6UpdatePermissionsRemovedModelRoutesAndDevMode(t *testing.T) {
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	type route struct {
		method string
		path   string
		body   string
	}
	routes := []route{
		{http.MethodGet, "/api/v1/app/update/status", ""},
		{http.MethodPost, "/api/v1/app/update/check", ""},
		{http.MethodGet, "/api/v1/app/update/pending", ""},
		{http.MethodPost, "/api/v1/app/update/apply", ""},
		{http.MethodGet, "/api/v1/app/update/progress", ""},
		{http.MethodPost, "/api/v1/app/update/last-exit/dismiss", ""},
		{http.MethodGet, "/api/v1/app/update/rollback/options", ""},
		{http.MethodPost, "/api/v1/app/update/rollback", "{}"},
		{http.MethodPut, "/api/v1/app/update/retention", `{"keep_versions":5}`},
		{http.MethodGet, "/api/v1/app/update/github-token", ""},
		{http.MethodPut, "/api/v1/app/update/github-token", `{"token":""}`},
	}
	for _, rt := range routes {
		rec := doRequest(t, app, rt.method, rt.path, rt.body, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("anon %s %s status=%d body=%s", rt.method, rt.path, rec.Code, rec.Body.String())
		}
		rec = doRequest(t, app, rt.method, rt.path, rt.body, nil, member...)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("member %s %s status=%d body=%s", rt.method, rt.path, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != "errors.auth.adminRequired" {
			t.Fatalf("member %s %s error key=%s", rt.method, rt.path, key)
		}
	}

	// Removed NER model update operations stay 404.
	for _, path := range []string{"/api/v1/app/update/model/check", "/api/v1/app/update/model/apply"} {
		rec := doRequest(t, app, http.MethodPost, path, "{}", nil, admin...)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("removed route %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
	}

	// Dev mode: status works but update/rollback are unsupported.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/app/update/status", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("dev status=%d body=%s", rec.Code, rec.Body.String())
	}
	status := dataMap(t, rec)
	if status["current_version"] != contracts.Version || status["code_source"] != "dev" ||
		status["can_update"] != false || status["runtime_version"] != nil || status["overlay_version"] != nil {
		t.Fatalf("dev status = %v", status)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/apply", "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("dev apply status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.appUpdate.deploymentUnsupported" {
		t.Fatalf("dev apply key=%s", key)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/update/rollback/options", "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("dev rollback options status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.appUpdate.rollbackUnsupported" {
		t.Fatalf("dev rollback options key=%s", key)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback", `{"target":"0.1.0"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("dev rollback status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.appUpdate.rollbackUnsupported" {
		t.Fatalf("dev rollback key=%s", key)
	}
}

func TestM6UpdateCheckSignedManifestPendingTokenAndETag(t *testing.T) {
	pub, priv := m6NewSigningKey(t)
	artifact := m6Artifact(t, "#!/bin/sh\necho v0.55.0\n")
	manifest := m6Manifest(t, "0.55.0", 1, artifact, nil)
	upstream := newM6Upstream(t, &m6Upstream{
		tag:         "v0.55.0",
		manifest:    manifest,
		sig:         m6Sign(priv, manifest),
		artifact:    artifact,
		body:        "## v0.55.0\n- signed updates",
		publishedAt: "2026-12-01T08:00:00Z",
		etag:        `"release-etag-1"`,
	})
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("UPDATE_API_BASE_URL", upstream.apiBase())
	t.Setenv("UPDATE_DOWNLOAD_MIRROR", upstream.mirror())
	t.Setenv("UPDATE_MANIFEST_PUBKEY", base64.StdEncoding.EncodeToString(pub))
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)

	// Save a GitHub token: stored encrypted and returned masked.
	const token = "ghp_1234567890abcd"
	rec := doRequest(t, app, http.MethodPut, "/api/v1/app/update/github-token", `{"token":"`+token+`"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save token status=%d body=%s", rec.Code, rec.Body.String())
	}
	tokenView := dataMap(t, rec)
	if tokenView["configured"] != true || tokenView["masked"] != "****abcd" {
		t.Fatalf("token view = %v", tokenView)
	}
	var rawPrefs string
	if err := app.DB.SQL.QueryRow("SELECT value_json FROM app_setting WHERE namespace = 'app.update_prefs'").Scan(&rawPrefs); err != nil {
		t.Fatalf("read prefs: %v", err)
	}
	if strings.Contains(rawPrefs, token) || !strings.Contains(rawPrefs, "enc::") {
		t.Fatalf("token not encrypted at rest: %s", rawPrefs)
	}
	var prefs map[string]any
	if err := json.Unmarshal([]byte(rawPrefs), &prefs); err != nil {
		t.Fatal(err)
	}
	if prefs["keep_versions"].(float64) != 5 {
		t.Fatalf("default keep_versions = %v", prefs["keep_versions"])
	}

	// Invalid tokens are rejected before persistence.
	for _, body := range []string{`{"token":"ghp bad"}`, `{"token":"令牌"}`} {
		rec = doRequest(t, app, http.MethodPut, "/api/v1/app/update/github-token", body, nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid token %s status=%d body=%s", body, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != "errors.appUpdate.tokenInvalid" {
			t.Fatalf("invalid token key=%s", key)
		}
	}
	tooLong := strings.Repeat("a", 256)
	rec = doRequest(t, app, http.MethodPut, "/api/v1/app/update/github-token", `{"token":"`+tooLong+`"}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("too long token status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Check update: signed manifest via mirror, ETag, token header on API only.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/check", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("check status=%d body=%s", rec.Code, rec.Body.String())
	}
	check := dataMap(t, rec)
	if check["current_version"] != contracts.Version || check["latest_version"] != "0.55.0" ||
		check["update_available"] != true || check["compatible"] != true ||
		check["requires_runtime"].(float64) != 1 || check["changelog"] != "## v0.55.0\n- signed updates" ||
		check["published_at"] != "2026-12-01T08:00:00Z" || check["latest_known_bad"] != false {
		t.Fatalf("check view = %v", check)
	}

	// Pending snapshot is recorded and readable offline.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/update/pending", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("pending status=%d body=%s", rec.Code, rec.Body.String())
	}
	pending := dataMap(t, rec)
	if pending["app_version"] != "0.55.0" || pending["app_compatible"] != true ||
		pending["app_changelog"] != "## v0.55.0\n- signed updates" ||
		pending["app_published_at"] != "2026-12-01T08:00:00Z" ||
		pending["model_tag"] != nil {
		t.Fatalf("pending view = %v", pending)
	}
	if checkedAt, _ := pending["checked_at"].(string); !strings.HasSuffix(checkedAt, "+00:00") {
		t.Fatalf("checked_at = %v", pending["checked_at"])
	}

	requests := upstream.recorded()
	seenAPI, seenManifest := false, false
	for _, req := range requests {
		if strings.HasPrefix(req.Path, "/github/") {
			seenAPI = true
			if req.Header.Get("Authorization") != "Bearer "+token {
				t.Fatalf("API request missing bearer token: %s auth=%q", req.Path, req.Header.Get("Authorization"))
			}
		}
		if strings.Contains(req.Path, "manifest.json") {
			seenManifest = true
			if !strings.Contains(req.Path, "/mirror/") {
				t.Fatalf("signed manifest did not use mirror: %s", req.Path)
			}
			if req.Header.Get("Authorization") != "" {
				t.Fatalf("manifest request leaked auth header: %s", req.Path)
			}
		}
	}
	if !seenAPI || !seenManifest {
		t.Fatalf("expected API and manifest requests, got %+v", requests)
	}

	// Second check hits ETag cache (304) and does not consume API quota again.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/check", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("second check status=%d body=%s", rec.Code, rec.Body.String())
	}
	api200, notModified := upstream.counts()
	if api200 != 2 || notModified < 2 {
		t.Fatalf("etag counters api200=%d notModified=%d, want 2 and >=2", api200, notModified)
	}

	// Clear token: view and stored value are cleared, next check is anonymous.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/app/update/github-token", `{"token":""}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear token status=%d body=%s", rec.Code, rec.Body.String())
	}
	tokenView = dataMap(t, rec)
	if tokenView["configured"] != false || tokenView["masked"] != "" {
		t.Fatalf("cleared token view = %v", tokenView)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/update/github-token", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get token status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["configured"] != false {
		t.Fatalf("get token after clear = %s", rec.Body.String())
	}
	if err := app.DB.SQL.QueryRow("SELECT value_json FROM app_setting WHERE namespace = 'app.update_prefs'").Scan(&rawPrefs); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rawPrefs, token) || strings.Contains(rawPrefs, "enc::") {
		t.Fatalf("token still stored after clear: %s", rawPrefs)
	}
	before := len(upstream.recorded())
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/check", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("anonymous check status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, req := range upstream.recorded()[before:] {
		if req.Header.Get("Authorization") != "" {
			t.Fatalf("anonymous request carried auth: %+v", req)
		}
	}
}

func TestM6UpdateCheckSignedErrorCases(t *testing.T) {
	pub, priv := m6NewSigningKey(t)
	artifact := m6Artifact(t, "#!/bin/sh\necho v0.55.0\n")
	manifest := m6Manifest(t, "0.55.0", 1, artifact, nil)
	upstream := newM6Upstream(t, &m6Upstream{
		tag:      "v0.55.0",
		manifest: manifest,
		sig:      m6Sign(priv, manifest),
		artifact: artifact,
	})
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("UPDATE_API_BASE_URL", upstream.apiBase())
	t.Setenv("UPDATE_DOWNLOAD_MIRROR", upstream.mirror())
	t.Setenv("UPDATE_MANIFEST_PUBKEY", base64.StdEncoding.EncodeToString(pub))
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)

	reset := func() {
		upstream.set(func(u *m6Upstream) {
			u.tag = "v0.55.0"
			u.manifest = manifest
			u.sig = m6Sign(priv, manifest)
			u.artifact = artifact
			u.includeManifest = true
			u.includeSig = true
			u.releaseStatus = 0
			u.releaseHeaders = nil
			u.manifestStatus = 0
		})
		app.Update.ManifestPubKey = base64.StdEncoding.EncodeToString(pub)
	}

	expectError := func(name, key string) {
		t.Helper()
		rec := doRequest(t, app, http.MethodPost, "/api/v1/app/update/check", "", nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status=%d body=%s", name, rec.Code, rec.Body.String())
		}
		if _, _, got := errorFields(t, rec); got != key {
			t.Fatalf("%s: message_key=%q want %q", name, got, key)
		}
	}

	// Invalid signature.
	reset()
	upstream.set(func(u *m6Upstream) { u.sig = []byte(base64.StdEncoding.EncodeToString(make([]byte, 64))) })
	expectError("bad signature", "errors.appUpdate.signatureInvalid")

	// Missing signature asset.
	reset()
	upstream.set(func(u *m6Upstream) { u.includeSig = false })
	expectError("missing signature", "errors.appUpdate.signatureMissing")

	// Invalid public key configuration.
	reset()
	app.Update.ManifestPubKey = "not-base64"
	expectError("invalid public key", "errors.appUpdate.publicKeyInvalid")

	// Manifest asset missing from release.
	reset()
	upstream.set(func(u *m6Upstream) { u.includeManifest = false })
	expectError("missing manifest", "errors.appUpdate.manifestMissing")

	// Manifest download failure.
	reset()
	upstream.set(func(u *m6Upstream) { u.manifestStatus = http.StatusBadGateway })
	expectError("manifest download failure", "errors.appUpdate.manifestDownloadFailed")

	// Manifest/tag version mismatch.
	reset()
	upstream.set(func(u *m6Upstream) {
		u.tag = "v0.56.0"
		u.manifest = manifest
		u.sig = m6Sign(priv, manifest)
	})
	expectError("version mismatch", "errors.appUpdate.versionMismatch")

	// Invalid manifest (sha256 mandatory).
	reset()
	badManifest := []byte(`{"version":"0.55.0","requires_runtime":1,"files":{"movieclaw.tar.gz":{"sha256":""}}}`)
	upstream.set(func(u *m6Upstream) {
		u.manifest = badManifest
		u.sig = m6Sign(priv, badManifest)
	})
	expectError("invalid manifest", "errors.appUpdate.manifestInvalid")

	// Path traversal in artifact name is rejected as invalid manifest.
	reset()
	traversal := []byte(`{"version":"0.55.0","requires_runtime":1,"files":{"../evil.tar.gz":{"sha256":"` + strings.Repeat("a", 64) + `"}}}`)
	upstream.set(func(u *m6Upstream) {
		u.manifest = traversal
		u.sig = m6Sign(priv, traversal)
	})
	expectError("traversal manifest", "errors.appUpdate.manifestInvalid")

	// GitHub quota exhausted.
	reset()
	upstream.set(func(u *m6Upstream) {
		u.releaseStatus = http.StatusForbidden
		u.releaseHeaders = http.Header{
			"X-Ratelimit-Remaining": {"0"},
			"X-Ratelimit-Reset":     {strconv.FormatInt(time.Now().Unix()+600, 10)},
		}
	})
	expectError("quota exhausted", "errors.github.quotaExhausted")

	// GitHub token rejected.
	reset()
	rec := doRequest(t, app, http.MethodPut, "/api/v1/app/update/github-token", `{"token":"ghp_1234567890abcd"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save token status=%d body=%s", rec.Code, rec.Body.String())
	}
	upstream.set(func(u *m6Upstream) { u.releaseStatus = http.StatusUnauthorized })
	expectError("token rejected", "errors.github.tokenRejected")

	// Missing release fallback (no releases at all) surfaces status error or noRelease.
	reset()
	upstream.set(func(u *m6Upstream) {
		u.releaseStatus = http.StatusInternalServerError
	})
	expectError("unexpected status", "errors.github.statusUnexpected")
}

func TestM6UpdateCheckUnsignedDirectAndRuntimeMismatch(t *testing.T) {
	artifact := m6Artifact(t, "#!/bin/sh\necho v0.55.0\n")
	manifest := m6Manifest(t, "0.55.0", 2, artifact, nil)
	upstream := newM6Upstream(t, &m6Upstream{
		tag:        "v0.55.0",
		manifest:   manifest,
		artifact:   artifact,
		includeSig: false,
	})
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("UPDATE_API_BASE_URL", upstream.apiBase())
	t.Setenv("UPDATE_DOWNLOAD_MIRROR", upstream.mirror())
	t.Setenv("UPDATE_MANIFEST_PUBKEY", "")
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)

	rec := doRequest(t, app, http.MethodPost, "/api/v1/app/update/check", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("unsigned check status=%d body=%s", rec.Code, rec.Body.String())
	}
	check := dataMap(t, rec)
	if check["update_available"] != true || check["compatible"] != false || check["requires_runtime"].(float64) != 2 {
		t.Fatalf("unsigned check view = %v", check)
	}
	seenManifest := false
	for _, req := range upstream.recorded() {
		if strings.Contains(req.Path, "manifest.json") {
			seenManifest = true
			if strings.Contains(req.Path, "/mirror/") {
				t.Fatalf("unsigned manifest must be fetched directly, got %s", req.Path)
			}
		}
	}
	if !seenManifest {
		t.Fatal("manifest was not requested")
	}

	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/apply", "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("runtime mismatch apply status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.appUpdate.runtimeRequired" {
		t.Fatalf("runtime mismatch key=%s", key)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/update/progress", "", nil, admin...)
	if dataMap(t, rec)["phase"] != "idle" {
		t.Fatalf("progress after rejected apply = %s", rec.Body.String())
	}
}

func TestM6UpdateApplySuccessHashFailureAndProgress(t *testing.T) {
	pub, priv := m6NewSigningKey(t)
	goodArtifact := m6Artifact(t, "#!/bin/sh\necho v0.55.0\n")
	manifest := m6Manifest(t, "0.55.0", 1, goodArtifact, nil)
	upstream := newM6Upstream(t, &m6Upstream{
		tag:         "v0.55.0",
		manifest:    manifest,
		sig:         m6Sign(priv, manifest),
		artifact:    goodArtifact,
		body:        "## Changes\n- one click update",
		publishedAt: "2026-12-01T08:00:00Z",
	})
	imageRoot := t.TempDir()
	m6WriteFile(t, filepath.Join(imageRoot, "VERSION"), []byte("0.54.0\n"), 0o644)
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "baseline")
	t.Setenv("MOVIECLAW_APP_ROOT", imageRoot)
	t.Setenv("UPDATE_API_BASE_URL", upstream.apiBase())
	t.Setenv("UPDATE_DOWNLOAD_MIRROR", upstream.mirror())
	t.Setenv("UPDATE_MANIFEST_PUBKEY", base64.StdEncoding.EncodeToString(pub))
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	restarts := m6CaptureRestart(app)
	updatesDir := app.Cfg.UpdatesDir

	// Baseline startup recorded baseline_version in app.update_state.
	var stateRaw string
	if err := app.DB.SQL.QueryRow("SELECT value_json FROM app_setting WHERE namespace = 'app.update_state'").Scan(&stateRaw); err != nil {
		t.Fatalf("read update state: %v", err)
	}
	var state map[string]any
	if err := json.Unmarshal([]byte(stateRaw), &state); err != nil {
		t.Fatal(err)
	}
	if state["baseline_version"] != contracts.Version {
		t.Fatalf("baseline_version = %v", state["baseline_version"])
	}

	// Tampered artifact: checksum failure aborts before switching anything.
	upstream.set(func(u *m6Upstream) { u.artifact = []byte("tampered") })
	rec := doRequest(t, app, http.MethodPost, "/api/v1/app/update/apply", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("apply tampered status=%d body=%s", rec.Code, rec.Body.String())
	}
	progress := m6WaitProgress(t, app, admin)
	if progress["phase"] != "failed" || progress["target_version"] != "0.55.0" {
		t.Fatalf("tampered progress = %v", progress)
	}
	errText, _ := progress["error"].(string)
	if errText == "" || !strings.Contains(errText, "movieclaw.tar.gz") {
		t.Fatalf("tampered progress error = %q", errText)
	}
	if _, err := os.Lstat(filepath.Join(updatesDir, "current")); !os.IsNotExist(err) {
		t.Fatalf("current link exists after checksum failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "versions", "v0.55.0")); !os.IsNotExist(err) {
		t.Fatalf("version dir exists after checksum failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "tmp")); !os.IsNotExist(err) {
		t.Fatalf("tmp dir left behind after checksum failure: %v", err)
	}
	select {
	case code := <-restarts:
		t.Fatalf("unexpected restart %d after failure", code)
	default:
	}

	// Retry with good artifact: installs overlay, backs up SQLite, clears bad markers.
	m6WriteFile(t, filepath.Join(updatesDir, "state", "bad-0.55.0"), []byte("bad"), 0o644)
	m6WriteFile(t, filepath.Join(updatesDir, "state", "failures-0.55.0"), []byte("1"), 0o644)
	upstream.set(func(u *m6Upstream) { u.artifact = goodArtifact })
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/apply", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("apply status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["message"] != "更新已开始，可通过进度接口跟踪" {
		t.Fatalf("apply message = %v", body["message"])
	}
	progress = m6WaitProgress(t, app, admin)
	if progress["phase"] != "restarting" || progress["target_version"] != "0.55.0" ||
		progress["error"] != nil || progress["percent"] != nil {
		t.Fatalf("success progress = %v", progress)
	}
	detail, _ := progress["detail"].(string)
	if !strings.Contains(detail, "0.55.0") {
		t.Fatalf("success detail = %q", detail)
	}
	m6RequireRestart(t, restarts, 43)

	finalDir := filepath.Join(updatesDir, "versions", "v0.55.0")
	binary, err := os.Stat(filepath.Join(finalDir, "movieclaw"))
	if err != nil || !binary.Mode().IsRegular() || binary.Mode()&0o111 == 0 {
		t.Fatalf("installed binary stat=%v err=%v", binary, err)
	}
	if got := m6ReadLink(t, filepath.Join(updatesDir, "current")); got != finalDir {
		t.Fatalf("current -> %s, want %s", got, finalDir)
	}
	if _, err := os.Lstat(filepath.Join(updatesDir, "previous")); !os.IsNotExist(err) {
		t.Fatalf("previous should not exist on first update: %v", err)
	}
	storedManifest, err := os.ReadFile(filepath.Join(finalDir, "manifest.json"))
	if err != nil || !bytes.Equal(storedManifest, manifest) {
		t.Fatalf("stored manifest mismatch: %v", err)
	}
	infoRaw, err := os.ReadFile(filepath.Join(finalDir, "release-info.json"))
	if err != nil {
		t.Fatal(err)
	}
	var releaseInfo map[string]any
	if err := json.Unmarshal(infoRaw, &releaseInfo); err != nil {
		t.Fatal(err)
	}
	if releaseInfo["version"] != "0.55.0" || releaseInfo["changelog"] != "## Changes\n- one click update" ||
		releaseInfo["published_at"] != "2026-12-01T08:00:00Z" || releaseInfo["installed_at"] == "" {
		t.Fatalf("release-info = %v", releaseInfo)
	}
	for _, marker := range []string{"bad-0.55.0", "failures-0.55.0"} {
		if _, err := os.Stat(filepath.Join(updatesDir, "state", marker)); !os.IsNotExist(err) {
			t.Fatalf("%s marker not cleared: %v", marker, err)
		}
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "tmp")); !os.IsNotExist(err) {
		t.Fatalf("tmp dir left behind: %v", err)
	}

	backups, err := filepath.Glob(filepath.Join(updatesDir, "backup", "movieclaw-v"+contracts.Version+"-*.db"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups = %v err=%v", backups, err)
	}
	sidecarRaw, err := os.ReadFile(backups[0] + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var sidecar map[string]any
	if err := json.Unmarshal(sidecarRaw, &sidecar); err != nil {
		t.Fatal(err)
	}
	if sidecar["from_version"] != contracts.Version || sidecar["alembic_rev"] != contracts.AlembicHead || sidecar["taken_at"] == "" {
		t.Fatalf("backup sidecar = %v", sidecar)
	}
	if rev, err := db.ValidateSQLiteBackup(backups[0]); err != nil || rev != contracts.AlembicHead {
		t.Fatalf("backup validation rev=%q err=%v", rev, err)
	}

	// Status now surfaces the installed-but-not-running overlay.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/update/status", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("status after apply=%d body=%s", rec.Code, rec.Body.String())
	}
	status := dataMap(t, rec)
	if status["inactive_overlay_version"] != "0.55.0" {
		t.Fatalf("inactive overlay = %v", status)
	}
	if reason, _ := status["inactive_overlay_reason"].(string); !strings.Contains(reason, "重启") {
		t.Fatalf("inactive reason = %v", status["inactive_overlay_reason"])
	}
}

func TestM6UpdateApplyTarTraversalRejected(t *testing.T) {
	pub, priv := m6NewSigningKey(t)
	badArtifact := m6TarGz(t,
		m6TarEntry{Name: "movieclaw", Data: []byte("#!/bin/sh\n"), Mode: 0o755},
		m6TarEntry{Name: "../escape", Data: []byte("bad")},
	)
	manifest := m6Manifest(t, "0.55.0", 1, badArtifact, nil)
	upstream := newM6Upstream(t, &m6Upstream{
		tag:      "v0.55.0",
		manifest: manifest,
		sig:      m6Sign(priv, manifest),
		artifact: badArtifact,
	})
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("UPDATE_API_BASE_URL", upstream.apiBase())
	t.Setenv("UPDATE_DOWNLOAD_MIRROR", upstream.mirror())
	t.Setenv("UPDATE_MANIFEST_PUBKEY", base64.StdEncoding.EncodeToString(pub))
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	restarts := m6CaptureRestart(app)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/app/update/apply", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("apply traversal status=%d body=%s", rec.Code, rec.Body.String())
	}
	progress := m6WaitProgress(t, app, admin)
	if progress["phase"] != "failed" {
		t.Fatalf("traversal progress = %v", progress)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.UpdatesDir, "escape")); !os.IsNotExist(err) {
		t.Fatalf("traversal wrote outside version dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.UpdatesDir, "versions", "v0.55.0")); !os.IsNotExist(err) {
		t.Fatalf("version dir exists after traversal failure: %v", err)
	}
	select {
	case code := <-restarts:
		t.Fatalf("unexpected restart %d", code)
	default:
	}
}

func TestM6UpdateLastExitStatusAndDismiss(t *testing.T) {
	imageRoot := t.TempDir()
	m6WriteFile(t, filepath.Join(imageRoot, "VERSION"), []byte("0.53.0\n"), 0o644)
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "overlay")
	t.Setenv("MOVIECLAW_OVERLAY_VERSION", contracts.Version)
	t.Setenv("MOVIECLAW_APP_ROOT", imageRoot)
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	updatesDir := app.Cfg.UpdatesDir

	runningDir := m6WriteOverlay(t, updatesDir, contracts.Version, 1, nil, nil)
	m6WriteOverlay(t, updatesDir, "0.53.5", 1, nil, map[string]any{"changelog": "old", "installed_at": "2026-11-01T00:00:00+00:00"})
	inactiveDir := m6WriteOverlay(t, updatesDir, "0.55.0", 2, nil, nil)
	m6Symlink(t, inactiveDir, filepath.Join(updatesDir, "current"))
	m6Symlink(t, filepath.Join(updatesDir, "versions", "v0.53.5"), filepath.Join(updatesDir, "previous"))
	m6WriteFile(t, filepath.Join(updatesDir, "state", "bad-0.9.0"), []byte("bad"), 0o644)
	now := time.Now().Unix()
	lastExit := map[string]any{
		"ts":        now,
		"reason":    "startup_failure",
		"exit_code": 137,
		"detail":    "启动阶段失败",
	}
	lastExitRaw, _ := json.Marshal(lastExit)
	m6WriteFile(t, filepath.Join(updatesDir, "state", "last-exit.json"), lastExitRaw, 0o644)
	_ = runningDir

	rec := doRequest(t, app, http.MethodGet, "/api/v1/app/update/status", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	status := dataMap(t, rec)
	if status["current_version"] != contracts.Version || status["code_source"] != "overlay" ||
		status["overlay_version"] != contracts.Version || status["runtime_version"].(float64) != 1 ||
		status["can_update"] != true || status["has_previous"] != true ||
		status["previous_version"] != "0.53.5" || status["model_tag"] != nil ||
		status["inactive_overlay_version"] != "0.55.0" {
		t.Fatalf("status = %v", status)
	}
	if reason, _ := status["inactive_overlay_reason"].(string); !strings.Contains(reason, "runtime 2") {
		t.Fatalf("inactive reason = %v", status["inactive_overlay_reason"])
	}
	bad, _ := status["bad_versions"].([]any)
	if len(bad) != 1 || bad[0] != "0.9.0" {
		t.Fatalf("bad_versions = %v", status["bad_versions"])
	}
	exit, _ := status["last_abnormal_exit"].(map[string]any)
	if exit == nil || exit["reason"] != "startup_failure" || exit["exit_code"].(float64) != 137 ||
		exit["detail"] != "启动阶段失败" || exit["at"].(float64) != float64(now) {
		t.Fatalf("last_abnormal_exit = %v", status["last_abnormal_exit"])
	}

	// Dismiss removes the record and returns the acknowledgement message.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/last-exit/dismiss", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("dismiss status=%d body=%s", rec.Code, rec.Body.String())
	}
	if decodeJSON(t, rec)["message"] != "已确认，该告警不再展示" {
		t.Fatalf("dismiss message = %s", rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "state", "last-exit.json")); !os.IsNotExist(err) {
		t.Fatalf("last-exit.json still exists: %v", err)
	}

	// Records older than 7 days are ignored.
	oldExit, _ := json.Marshal(map[string]any{
		"ts":        time.Now().Add(-8 * 24 * time.Hour).Unix(),
		"reason":    "api_crash",
		"exit_code": 1,
		"detail":    "old",
	})
	m6WriteFile(t, filepath.Join(updatesDir, "state", "last-exit.json"), oldExit, 0o644)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/update/status", "", nil, admin...)
	if dataMap(t, rec)["last_abnormal_exit"] != nil {
		t.Fatalf("stale last_abnormal_exit shown: %s", rec.Body.String())
	}
}

func TestM6UpdateRollbackOptionsAndSwitch(t *testing.T) {
	imageRoot := t.TempDir()
	m6WriteFile(t, filepath.Join(imageRoot, "VERSION"), []byte("0.53.0\n"), 0o644)
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "overlay")
	t.Setenv("MOVIECLAW_OVERLAY_VERSION", contracts.Version)
	t.Setenv("MOVIECLAW_APP_ROOT", imageRoot)
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	restarts := m6CaptureRestart(app)
	updatesDir := app.Cfg.UpdatesDir

	runningDir := m6WriteOverlay(t, updatesDir, contracts.Version, 1, nil, nil)
	switchDir := m6WriteOverlay(t, updatesDir, "0.53.5", 1, nil, map[string]any{
		"changelog":    "## 0.53.5",
		"installed_at": "2026-11-01T00:00:00+00:00",
	})
	m6WriteOverlay(t, updatesDir, "0.53.1", 1, nil, nil)
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "current"))

	m6WriteBackup(t, app, updatesDir, "0.53.5", contracts.AlembicHead, "2026-11-02T00:00:00+00:00", 1)
	m6WriteBackup(t, app, updatesDir, "0.53.0", contracts.AlembicHead, "2026-10-02T00:00:00+00:00", 2)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/app/update/rollback/options", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback options status=%d body=%s", rec.Code, rec.Body.String())
	}
	options := dataMap(t, rec)
	if options["keep_versions"].(float64) != 5 || options["versions_dir_bytes"].(float64) <= 0 {
		t.Fatalf("options summary = %v", options)
	}
	targets, _ := options["targets"].([]any)
	if len(targets) != 3 {
		t.Fatalf("targets = %v", options["targets"])
	}
	byVersion := map[string]map[string]any{}
	for _, raw := range targets {
		target := raw.(map[string]any)
		key := fmt.Sprint(target["kind"])
		if v, ok := target["version"].(string); ok {
			key += ":" + v
		}
		byVersion[key] = target
	}
	switchTarget := byVersion["version:0.53.5"]
	if switchTarget == nil || switchTarget["schema_action"] != "switch" ||
		switchTarget["changelog"] != "## 0.53.5" || switchTarget["installed_at"] != "2026-11-01T00:00:00+00:00" ||
		switchTarget["backup_taken_at"] != "2026-11-02T00:00:00+00:00" ||
		switchTarget["size_bytes"].(float64) <= 0 {
		t.Fatalf("switch target = %v", switchTarget)
	}
	unknownTarget := byVersion["version:0.53.1"]
	if unknownTarget == nil || unknownTarget["schema_action"] != "unknown" || unknownTarget["backup_taken_at"] != nil {
		t.Fatalf("unknown target = %v", unknownTarget)
	}
	baselineTarget := byVersion["baseline:0.53.0"]
	if baselineTarget == nil || baselineTarget["schema_action"] != "switch" || baselineTarget["size_bytes"] != nil ||
		baselineTarget["changelog"] != nil || baselineTarget["installed_at"] != nil {
		t.Fatalf("baseline target = %v", baselineTarget)
	}
	if _, ok := byVersion["version:"+contracts.Version]; ok {
		t.Fatalf("running version listed as rollback target: %v", options["targets"])
	}

	// Rollback to the running version and to an unavailable target are rejected.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback", `{"target":"`+contracts.Version+`"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rollback running status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.appUpdate.targetRunning" {
		t.Fatalf("rollback running key=%s", key)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback", `{"target":"9.9.9"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rollback missing target status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.appUpdate.targetUnavailable" {
		t.Fatalf("rollback missing key=%s", key)
	}

	// Switch rollback to v0.53.5 keeps the database and swaps links atomically.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback", `{"target":"0.53.5"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback switch status=%d body=%s", rec.Code, rec.Body.String())
	}
	message, _ := decodeJSON(t, rec)["message"].(string)
	if !strings.Contains(message, "0.53.5") {
		t.Fatalf("rollback message = %q", message)
	}
	m6RequireRestart(t, restarts, 43)
	if got := m6ReadLink(t, filepath.Join(updatesDir, "current")); got != switchDir {
		t.Fatalf("current -> %s, want %s", got, switchDir)
	}
	if got := m6ReadLink(t, filepath.Join(updatesDir, "previous")); got != runningDir {
		t.Fatalf("previous -> %s, want %s", got, runningDir)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "state", "restore-pending.json")); !os.IsNotExist(err) {
		t.Fatalf("switch rollback staged restore unexpectedly: %v", err)
	}
	// A safety backup of the running version was taken.
	backups, _ := filepath.Glob(filepath.Join(updatesDir, "backup", "movieclaw-v"+contracts.Version+"-*.db"))
	if len(backups) == 0 {
		t.Fatal("rollback did not back up current database")
	}
	sidecarRaw, err := os.ReadFile(backups[len(backups)-1] + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var sidecar map[string]any
	if err := json.Unmarshal(sidecarRaw, &sidecar); err != nil {
		t.Fatal(err)
	}
	if sidecar["from_version"] != contracts.Version || sidecar["alembic_rev"] != contracts.AlembicHead {
		t.Fatalf("rollback backup sidecar = %v", sidecar)
	}
}

func TestM6UpdateRollbackRestorePendingAndExecution(t *testing.T) {
	imageRoot := t.TempDir()
	m6WriteFile(t, filepath.Join(imageRoot, "VERSION"), []byte("0.53.0\n"), 0o644)
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "overlay")
	t.Setenv("MOVIECLAW_OVERLAY_VERSION", contracts.Version)
	t.Setenv("MOVIECLAW_APP_ROOT", imageRoot)
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	restarts := m6CaptureRestart(app)
	updatesDir := app.Cfg.UpdatesDir

	runningDir := m6WriteOverlay(t, updatesDir, contracts.Version, 1, nil, nil)
	targetDir := m6WriteOverlay(t, updatesDir, "0.53.5", 1, []string{contracts.AlembicHead}, map[string]any{
		"changelog":    "## 0.53.5",
		"installed_at": "2026-11-01T00:00:00+00:00",
	})
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "current"))

	backupPath := m6WriteBackup(t, app, updatesDir, "0.53.5", contracts.AlembicHead, "2026-11-02T00:00:00+00:00", 1)
	// Simulate the database having advanced past the target version's known schema.
	if _, err := app.DB.SQL.Exec("UPDATE alembic_version SET version_num = ?", "newrev"); err != nil {
		t.Fatalf("advance alembic revision: %v", err)
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/app/update/rollback/options", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("options status=%d body=%s", rec.Code, rec.Body.String())
	}
	targets := dataMap(t, rec)["targets"].([]any)
	foundRestore := false
	for _, raw := range targets {
		target := raw.(map[string]any)
		if target["kind"] == "version" && target["version"] == "0.53.5" {
			if target["schema_action"] != "restore" || target["backup_taken_at"] != "2026-11-02T00:00:00+00:00" {
				t.Fatalf("restore target = %v", target)
			}
			foundRestore = true
		}
	}
	if !foundRestore {
		t.Fatalf("restore target missing: %v", targets)
	}

	// Cross-migration rollback without backup restore is rejected.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback", `{"target":"0.53.5"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rollback without restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.appUpdate.rollbackRequiresBackup" {
		t.Fatalf("rollback without restore key=%s", key)
	}

	// Restore rollback stages a pending restore; links switch only after shutdown.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback", `{"target":"0.53.5","restore_backup":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	message, _ := decodeJSON(t, rec)["message"].(string)
	if !strings.Contains(message, "恢复") || !strings.Contains(message, "0.53.5") {
		t.Fatalf("rollback restore message = %q", message)
	}
	m6RequireRestart(t, restarts, 43)
	if got := m6ReadLink(t, filepath.Join(updatesDir, "current")); got != runningDir {
		t.Fatalf("current changed before shutdown: %s", got)
	}
	pendingRaw, err := os.ReadFile(filepath.Join(updatesDir, "state", "restore-pending.json"))
	if err != nil {
		t.Fatalf("restore-pending.json missing: %v", err)
	}
	var pending map[string]any
	if err := json.Unmarshal(pendingRaw, &pending); err != nil {
		t.Fatal(err)
	}
	if pending["backup"] != backupPath || pending["target"] != "v0.53.5" ||
		pending["revision"] != contracts.AlembicHead || pending["process"] == "" ||
		pending["requested_at"].(float64) <= 0 {
		t.Fatalf("pending restore = %v", pending)
	}
	links := pending["links"].(map[string]any)
	if links["current"] != targetDir || links["previous"] != runningDir {
		t.Fatalf("pending links = %v", links)
	}

	// Simulate graceful shutdown: DB closed, then pending restore executes.
	if err := app.DB.Close(); err != nil {
		t.Fatal(err)
	}
	app.Update.ExecutePendingRestore()
	if _, err := os.Stat(filepath.Join(updatesDir, "state", "restore-pending.json")); !os.IsNotExist(err) {
		t.Fatalf("pending restore not consumed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "state", "restore-in-progress.json")); !os.IsNotExist(err) {
		t.Fatalf("restore journal not cleared: %v", err)
	}
	if rev, ok := db.ReadAlembicRevision(app.Cfg.DatabasePath); !ok || rev != contracts.AlembicHead {
		t.Fatalf("restored database revision=%q ok=%v, want %q", rev, ok, contracts.AlembicHead)
	}
	if got := m6ReadLink(t, filepath.Join(updatesDir, "current")); got != targetDir {
		t.Fatalf("current after restore -> %s, want %s", got, targetDir)
	}
	if got := m6ReadLink(t, filepath.Join(updatesDir, "previous")); got != runningDir {
		t.Fatalf("previous after restore -> %s, want %s", got, runningDir)
	}
	// Archive of the pre-restore database exists with the advanced revision.
	backups, _ := filepath.Glob(filepath.Join(updatesDir, "backup", "movieclaw-v"+contracts.Version+"-*.db"))
	archivedNewRev := false
	for _, path := range backups {
		raw, err := os.ReadFile(path + ".json")
		if err != nil {
			continue
		}
		var sidecar map[string]any
		if json.Unmarshal(raw, &sidecar) == nil && sidecar["alembic_rev"] == "newrev" {
			archivedNewRev = true
		}
	}
	if !archivedNewRev {
		t.Fatalf("no archive backup with advanced revision found in %v", backups)
	}
}

func TestM6UpdateRetentionPrunesVersionsBackupsAndMarkers(t *testing.T) {
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "overlay")
	t.Setenv("MOVIECLAW_OVERLAY_VERSION", contracts.Version)
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	updatesDir := app.Cfg.UpdatesDir

	runningDir := m6WriteOverlay(t, updatesDir, contracts.Version, 1, nil, nil)
	for _, version := range []string{"0.1.0", "0.2.0", "0.3.0", "0.4.0", "0.5.0"} {
		m6WriteOverlay(t, updatesDir, version, 1, nil, nil)
	}
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "current"))
	m6Symlink(t, filepath.Join(updatesDir, "versions", "v0.5.0"), filepath.Join(updatesDir, "previous"))
	m6WriteFile(t, filepath.Join(updatesDir, "state", "bad-0.4.0"), []byte("bad"), 0o644)
	m6WriteFile(t, filepath.Join(updatesDir, "state", "failures-0.4.0"), []byte("2"), 0o644)

	backupPaths := map[string]string{}
	seq := 0
	for _, version := range []string{"0.1.0", "0.2.0", "0.3.0", "0.4.0", "0.5.0", contracts.Version} {
		seq++
		path := m6WriteBackup(t, app, updatesDir, version, contracts.AlembicHead, "2026-11-01T00:00:00+00:00", seq)
		backupPaths[version] = path
		mod := time.Now().Add(time.Duration(seq) * time.Minute)
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}

	// Validation bounds.
	for _, body := range []string{`{"keep_versions":1}`, `{"keep_versions":21}`, `{}`, `{"keep_versions":"5"}`} {
		rec := doRequest(t, app, http.MethodPut, "/api/v1/app/update/retention", body, nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("retention %s status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}

	rec := doRequest(t, app, http.MethodPut, "/api/v1/app/update/retention", `{"keep_versions":2}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("retention status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg, _ := decodeJSON(t, rec)["message"].(string); !strings.Contains(msg, "2") {
		t.Fatalf("retention message = %q", msg)
	}
	remaining := map[string]bool{}
	entries, err := os.ReadDir(filepath.Join(updatesDir, "versions"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		remaining[entry.Name()] = true
	}
	if !remaining["v"+contracts.Version] || !remaining["v0.5.0"] || len(remaining) != 2 {
		t.Fatalf("remaining versions = %v", remaining)
	}
	for _, marker := range []string{"bad-0.4.0", "failures-0.4.0"} {
		if _, err := os.Stat(filepath.Join(updatesDir, "state", marker)); !os.IsNotExist(err) {
			t.Fatalf("marker %s not removed: %v", marker, err)
		}
	}
	// Oldest backup (removed version) pruned; retained versions keep their backups.
	if _, err := os.Stat(backupPaths["0.1.0"]); !os.IsNotExist(err) {
		t.Fatalf("old backup not pruned: %v", err)
	}
	if _, err := os.Stat(backupPaths["0.1.0"] + ".json"); !os.IsNotExist(err) {
		t.Fatalf("old backup sidecar not pruned: %v", err)
	}
	if _, err := os.Stat(backupPaths["0.5.0"]); err != nil {
		t.Fatalf("retained backup missing: %v", err)
	}
	if _, err := os.Stat(backupPaths[contracts.Version]); err != nil {
		t.Fatalf("running backup missing: %v", err)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/update/rollback/options", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("options status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["keep_versions"].(float64) != 2 {
		t.Fatalf("keep_versions not persisted: %s", rec.Body.String())
	}
	var rawPrefs string
	if err := app.DB.SQL.QueryRow("SELECT value_json FROM app_setting WHERE namespace = 'app.update_prefs'").Scan(&rawPrefs); err != nil {
		t.Fatal(err)
	}
	var prefs map[string]any
	if err := json.Unmarshal([]byte(rawPrefs), &prefs); err != nil {
		t.Fatal(err)
	}
	if prefs["keep_versions"].(float64) != 2 {
		t.Fatalf("stored keep_versions = %v", prefs["keep_versions"])
	}
}

func TestM6UpdatePruneStaleOverlays(t *testing.T) {
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "2")
	app := newAcceptanceTestAppRaw(t)
	updatesDir := app.Cfg.UpdatesDir

	staleDir := m6WriteOverlay(t, updatesDir, "0.1.0", 1, nil, nil)
	keepDir := m6WriteOverlay(t, updatesDir, "0.2.0", 2, nil, nil)
	m6WriteOverlay(t, updatesDir, "0.3.0", 3, nil, nil)
	m6Symlink(t, staleDir, filepath.Join(updatesDir, "current"))
	m6Symlink(t, keepDir, filepath.Join(updatesDir, "previous"))
	m6WriteFile(t, filepath.Join(updatesDir, "state", "bad-0.1.0"), []byte("bad"), 0o644)
	m6WriteFile(t, filepath.Join(updatesDir, "state", "failures-0.2.0"), []byte("1"), 0o644)
	backup := m6WriteBackup(t, app, updatesDir, "0.1.0", contracts.AlembicHead, "2026-11-01T00:00:00+00:00", 1)

	app.Update.PruneStaleOverlays()

	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("stale overlay not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "versions", "v0.2.0")); err != nil {
		t.Fatalf("matching runtime overlay removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "versions", "v0.3.0")); err != nil {
		t.Fatalf("newer runtime overlay removed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(updatesDir, "current")); !os.IsNotExist(err) {
		t.Fatalf("current link to stale overlay not removed: %v", err)
	}
	if got := m6ReadLink(t, filepath.Join(updatesDir, "previous")); got != keepDir {
		t.Fatalf("previous link = %s, want %s", got, keepDir)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "state", "bad-0.1.0")); !os.IsNotExist(err) {
		t.Fatalf("stale bad marker not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "state", "failures-0.2.0")); err != nil {
		t.Fatalf("non-stale marker removed: %v", err)
	}
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("stale overlay backup should be retained: %v", err)
	}
}

func TestM6UpdateBaselineRollbackSwitch(t *testing.T) {
	imageRoot := t.TempDir()
	m6WriteFile(t, filepath.Join(imageRoot, "VERSION"), []byte("0.53.0\n"), 0o644)
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "overlay")
	t.Setenv("MOVIECLAW_OVERLAY_VERSION", contracts.Version)
	t.Setenv("MOVIECLAW_APP_ROOT", imageRoot)
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	restarts := m6CaptureRestart(app)
	updatesDir := app.Cfg.UpdatesDir

	runningDir := m6WriteOverlay(t, updatesDir, contracts.Version, 1, nil, nil)
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "current"))
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "previous"))

	rec := doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback", `{"target":"baseline"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("baseline switch status=%d body=%s", rec.Code, rec.Body.String())
	}
	message, _ := decodeJSON(t, rec)["message"].(string)
	if !strings.Contains(message, "镜像内置") {
		t.Fatalf("baseline switch message = %q", message)
	}
	m6RequireRestart(t, restarts, 43)
	if _, err := os.Lstat(filepath.Join(updatesDir, "current")); !os.IsNotExist(err) {
		t.Fatalf("current link still exists after baseline switch: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(updatesDir, "previous")); !os.IsNotExist(err) {
		t.Fatalf("previous link still exists after baseline switch: %v", err)
	}
	if info, err := os.Stat(runningDir); err != nil || !info.IsDir() {
		t.Fatalf("running overlay directory removed: %v", err)
	}
}

func TestM6UpdateBaselineRollbackRestore(t *testing.T) {
	imageRoot := t.TempDir()
	m6WriteFile(t, filepath.Join(imageRoot, "VERSION"), []byte("0.53.0\n"), 0o644)
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "overlay")
	t.Setenv("MOVIECLAW_OVERLAY_VERSION", contracts.Version)
	t.Setenv("MOVIECLAW_APP_ROOT", imageRoot)
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	restarts := m6CaptureRestart(app)
	updatesDir := app.Cfg.UpdatesDir

	runningDir := m6WriteOverlay(t, updatesDir, contracts.Version, 1, nil, nil)
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "current"))
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "previous"))
	backupPath := m6WriteBackup(t, app, updatesDir, "0.53.0", contracts.AlembicHead, "2026-11-02T00:00:00+00:00", 1)
	if _, err := app.DB.SQL.Exec("UPDATE alembic_version SET version_num = ?", "newrev"); err != nil {
		t.Fatalf("advance alembic revision: %v", err)
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/app/update/rollback/options", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("options status=%d body=%s", rec.Code, rec.Body.String())
	}
	found := false
	for _, raw := range dataMap(t, rec)["targets"].([]any) {
		target := raw.(map[string]any)
		if target["kind"] == "baseline" {
			if target["version"] != "0.53.0" || target["schema_action"] != "restore" ||
				target["backup_taken_at"] != "2026-11-02T00:00:00+00:00" || target["size_bytes"] != nil {
				t.Fatalf("baseline target = %v", target)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("baseline target missing: %v", targets(t, rec))
	}

	// Cross-migration baseline rollback requires restoring the paired backup.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback", `{"target":"baseline"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("baseline without restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.appUpdate.rollbackRequiresBackup" {
		t.Fatalf("baseline without restore key=%s", key)
	}

	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback", `{"target":"baseline","restore_backup":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("baseline restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	message, _ := decodeJSON(t, rec)["message"].(string)
	if !strings.Contains(message, "镜像内置") {
		t.Fatalf("baseline restore message = %q", message)
	}
	m6RequireRestart(t, restarts, 43)
	pendingRaw, err := os.ReadFile(filepath.Join(updatesDir, "state", "restore-pending.json"))
	if err != nil {
		t.Fatalf("restore-pending.json missing: %v", err)
	}
	var pending map[string]any
	if err := json.Unmarshal(pendingRaw, &pending); err != nil {
		t.Fatal(err)
	}
	if pending["backup"] != backupPath || pending["revision"] != contracts.AlembicHead {
		t.Fatalf("pending restore = %v", pending)
	}
	links := pending["links"].(map[string]any)
	if links["current"] != nil || links["previous"] != runningDir {
		t.Fatalf("pending links = %v", links)
	}
	if got := m6ReadLink(t, filepath.Join(updatesDir, "current")); got != runningDir {
		t.Fatalf("current changed before shutdown: %s", got)
	}

	if err := app.DB.Close(); err != nil {
		t.Fatal(err)
	}
	app.Update.ExecutePendingRestore()
	if _, err := os.Stat(filepath.Join(updatesDir, "state", "restore-pending.json")); !os.IsNotExist(err) {
		t.Fatalf("pending restore not consumed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "state", "restore-in-progress.json")); !os.IsNotExist(err) {
		t.Fatalf("restore journal not cleared: %v", err)
	}
	if rev, ok := db.ReadAlembicRevision(app.Cfg.DatabasePath); !ok || rev != contracts.AlembicHead {
		t.Fatalf("restored database revision=%q ok=%v, want %q", rev, ok, contracts.AlembicHead)
	}
	if _, err := os.Lstat(filepath.Join(updatesDir, "current")); !os.IsNotExist(err) {
		t.Fatalf("current link exists after baseline restore: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(updatesDir, "previous")); !os.IsNotExist(err) {
		t.Fatalf("previous link exists after baseline restore: %v", err)
	}
}

func TestM6UpdateBaselineRestoreFallsBackToRecordedVersion(t *testing.T) {
	// Images built before /app/VERSION existed must still resolve the baseline
	// version from state so cross-migration baseline restore can find its backup.
	imageRoot := t.TempDir()
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "overlay")
	t.Setenv("MOVIECLAW_OVERLAY_VERSION", contracts.Version)
	t.Setenv("MOVIECLAW_APP_ROOT", imageRoot)
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	restarts := m6CaptureRestart(app)
	updatesDir := app.Cfg.UpdatesDir

	state, err := app.Update.LoadState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state.BaselineVersion = "0.53.0"
	if err := app.Update.SaveState(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	runningDir := m6WriteOverlay(t, updatesDir, contracts.Version, 1, nil, nil)
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "current"))
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "previous"))
	m6WriteBackup(t, app, updatesDir, "0.53.0", contracts.AlembicHead, "2026-11-02T00:00:00+00:00", 1)
	if _, err := app.DB.SQL.Exec("UPDATE alembic_version SET version_num = ?", "newrev"); err != nil {
		t.Fatalf("advance alembic revision: %v", err)
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/app/update/rollback/options", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("options status=%d body=%s", rec.Code, rec.Body.String())
	}
	found := false
	for _, raw := range dataMap(t, rec)["targets"].([]any) {
		target := raw.(map[string]any)
		if target["kind"] == "baseline" && target["version"] == "0.53.0" && target["schema_action"] == "restore" {
			found = true
		}
	}
	if !found {
		t.Fatalf("baseline target missing recorded version: %v", targets(t, rec))
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback", `{"target":"baseline","restore_backup":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("baseline restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	m6RequireRestart(t, restarts, 43)
	if err := app.DB.Close(); err != nil {
		t.Fatal(err)
	}
	app.Update.ExecutePendingRestore()
	if rev, ok := db.ReadAlembicRevision(app.Cfg.DatabasePath); !ok || rev != contracts.AlembicHead {
		t.Fatalf("restored database revision=%q ok=%v, want %q", rev, ok, contracts.AlembicHead)
	}
}

func targets(t *testing.T, rec *httptest.ResponseRecorder) []any {
	t.Helper()
	list, _ := dataMap(t, rec)["targets"].([]any)
	return list
}

func TestM6UpdateInterruptedRestoreRecoveryAndCommitPoint(t *testing.T) {
	imageRoot := t.TempDir()
	m6WriteFile(t, filepath.Join(imageRoot, "VERSION"), []byte("0.53.0\n"), 0o644)
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "overlay")
	t.Setenv("MOVIECLAW_OVERLAY_VERSION", contracts.Version)
	t.Setenv("MOVIECLAW_APP_ROOT", imageRoot)
	app := newAcceptanceTestAppRaw(t)
	updatesDir := app.Cfg.UpdatesDir
	runningDir := m6WriteOverlay(t, updatesDir, contracts.Version, 1, nil, nil)
	targetDir := m6WriteOverlay(t, updatesDir, "0.53.5", 1, nil, nil)
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "current"))
	m6Symlink(t, targetDir, filepath.Join(updatesDir, "previous"))

	// Prepare an archive of the pre-restore database carrying "newrev".
	if _, err := app.DB.SQL.Exec("UPDATE alembic_version SET version_num = ?", "newrev"); err != nil {
		t.Fatalf("advance alembic revision: %v", err)
	}
	archive := m6WriteBackup(t, app, updatesDir, contracts.Version, "newrev", "2026-12-01T00:00:00+00:00", 1)
	// Simulate the database restore having partially happened before crash.
	if _, err := app.DB.SQL.Exec("UPDATE alembic_version SET version_num = ?", "oldrev"); err != nil {
		t.Fatalf("set old revision: %v", err)
	}
	oldBackup := m6WriteBackup(t, app, updatesDir, contracts.Version, "oldrev", "2026-12-01T00:01:00+00:00", 2)
	if err := app.DB.Close(); err != nil {
		t.Fatal(err)
	}
	writeJournal := func(armedCurrent string) {
		t.Helper()
		journal := map[string]any{
			"archive":       archive,
			"revision":      "newrev",
			"db":            app.Cfg.DatabasePath,
			"original":      map[string]any{"current": runningDir, "previous": targetDir},
			"armed_current": armedCurrent,
		}
		raw, _ := json.Marshal(journal)
		m6WriteFile(t, filepath.Join(updatesDir, "state", "restore-in-progress.json"), raw, 0o644)
	}

	// Crash before the boot link switch: undo DB restore and restore original links.
	writeJournal(runningDir)
	if err := app.Update.RecoverInterruptedRestore(); err != nil {
		t.Fatalf("recover interrupted restore: %v", err)
	}
	if rev, ok := db.ReadAlembicRevision(app.Cfg.DatabasePath); !ok || rev != "newrev" {
		t.Fatalf("recovered database revision=%q ok=%v, want newrev", rev, ok)
	}
	if got := m6ReadLink(t, filepath.Join(updatesDir, "current")); got != runningDir {
		t.Fatalf("current after recovery -> %s, want %s", got, runningDir)
	}
	if got := m6ReadLink(t, filepath.Join(updatesDir, "previous")); got != targetDir {
		t.Fatalf("previous after recovery -> %s, want %s", got, targetDir)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "state", "restore-in-progress.json")); !os.IsNotExist(err) {
		t.Fatalf("journal not cleared: %v", err)
	}

	// Crash after the boot link switch: the commit point wins and the old
	// database must not be restored over the new one.
	if err := db.RestoreSQLite(oldBackup, app.Cfg.DatabasePath); err != nil {
		t.Fatalf("restore oldrev database: %v", err)
	}
	m6Symlink(t, targetDir, filepath.Join(updatesDir, "current"))
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "previous"))
	writeJournal(runningDir)
	if err := app.Update.RecoverInterruptedRestore(); err != nil {
		t.Fatalf("recover committed restore: %v", err)
	}
	if rev, ok := db.ReadAlembicRevision(app.Cfg.DatabasePath); !ok || rev != "oldrev" {
		t.Fatalf("committed restore database revision=%q ok=%v, want oldrev", rev, ok)
	}
	if got := m6ReadLink(t, filepath.Join(updatesDir, "current")); got != targetDir {
		t.Fatalf("committed current -> %s, want %s", got, targetDir)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "state", "restore-in-progress.json")); !os.IsNotExist(err) {
		t.Fatalf("committed journal not cleared: %v", err)
	}
}
