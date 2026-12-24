package httpapi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/contracts"
	"github.com/movieclaw/movieclaw/server/internal/config"
	"github.com/movieclaw/movieclaw/server/internal/db"
)

// m6ResolveEntrypoint runs docker/entrypoint.sh resolve against a disposable
// app root/data dir so tests exercise the same overlay selection logic as the
// container image.
func m6ResolveEntrypoint(t *testing.T, appRoot, dataDir, runtime string) map[string]string {
	t.Helper()
	repoRoot, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	runtimeFile := filepath.Join(t.TempDir(), "runtime")
	if err := os.WriteFile(runtimeFile, []byte(runtime+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot, "docker", "entrypoint.sh"), "resolve")
	cmd.Env = append(os.Environ(),
		"MOVIECLAW_APP_ROOT="+appRoot,
		"MOVIECLAW_DATA_DIR="+dataDir,
		"MOVIECLAW_UPDATES_DIR="+filepath.Join(dataDir, "updates"),
		"MOVIECLAW_RUNTIME_FILE="+runtimeFile,
		"MOVIECLAW_WEB_PORT_FILE="+filepath.Join(dataDir, "config", "web-port"),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("entrypoint resolve failed: %v\n%s", err, out)
	}
	result := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			result[key] = value
		}
	}
	return result
}

func m6TarGzWithSymlink(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "movieclaw", Mode: 0o755, Size: 4, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("#!/\n")); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: "escape-link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd",
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestM6AcceptanceUpdateApplyAndEntrypointOverlayResolution(t *testing.T) {
	pub, priv := m6NewSigningKey(t)
	artifact := m6Artifact(t, "#!/bin/sh\necho v0.55.0\n")
	manifest := m6Manifest(t, "0.55.0", 1, artifact, nil)
	upstream := newM6Upstream(t, &m6Upstream{
		tag:         "v0.55.0",
		manifest:    manifest,
		sig:         m6Sign(priv, manifest),
		artifact:    artifact,
		body:        "## 0.55.0\n- acceptance overlay",
		publishedAt: "2026-12-01T08:00:00Z",
	})
	imageRoot := t.TempDir()
	m6WriteFile(t, filepath.Join(imageRoot, "VERSION"), []byte("0.54.0\n"), 0o644)
	m6WriteFile(t, filepath.Join(imageRoot, "bin", "movieclaw"), []byte("#!/bin/sh\n"), 0o755)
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

	// A tampered download must fail atomically and leave no overlay/current link.
	upstream.set(func(u *m6Upstream) { u.artifact = []byte("tampered") })
	rec := doRequest(t, app, http.MethodPost, "/api/v1/app/update/apply", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("tampered apply status=%d body=%s", rec.Code, rec.Body.String())
	}
	progress := m6WaitProgress(t, app, admin)
	if progress["phase"] != "failed" {
		t.Fatalf("tampered progress = %v", progress)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "versions", "v0.55.0")); !os.IsNotExist(err) {
		t.Fatalf("overlay installed despite tampered artifact: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(updatesDir, "current")); !os.IsNotExist(err) {
		t.Fatalf("current link created despite tampered artifact: %v", err)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "tmp")); !os.IsNotExist(err) {
		t.Fatalf("tmp dir left behind after failed update: %v", err)
	}
	upstream.set(func(u *m6Upstream) { u.artifact = artifact })

	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/apply", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("apply status=%d body=%s", rec.Code, rec.Body.String())
	}
	progress = m6WaitProgress(t, app, admin)
	if progress["phase"] != "restarting" || progress["target_version"] != "0.55.0" {
		t.Fatalf("progress = %v", progress)
	}
	m6RequireRestart(t, restarts, 43)

	finalDir := filepath.Join(updatesDir, "versions", "v0.55.0")
	if info, err := os.Stat(finalDir); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("overlay dir mode=%v err=%v, want 0755", info, err)
	}
	if info, err := os.Stat(filepath.Join(finalDir, "manifest.json")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("manifest mode=%v err=%v, want 0644", info, err)
	}
	if info, err := os.Stat(filepath.Join(finalDir, "release-info.json")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("release-info mode=%v err=%v, want 0644", info, err)
	}
	if info, err := os.Stat(filepath.Join(finalDir, "movieclaw")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("binary mode=%v err=%v, want 0755", info, err)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "versions", "v0.55.0.partial")); !os.IsNotExist(err) {
		t.Fatalf("partial dir left behind: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(updatesDir, "current.tmp")); !os.IsNotExist(err) {
		t.Fatalf("current.tmp left behind: %v", err)
	}
	if got := m6ReadLink(t, filepath.Join(updatesDir, "current")); got != finalDir {
		t.Fatalf("current -> %s, want %s", got, finalDir)
	}

	// Entrypoint resolution: valid current overlay, runtime mismatch, bad
	// marker fallback to previous overlay, and baseline fallback.
	wantBinary, err := filepath.EvalSymlinks(filepath.Join(finalDir, "movieclaw"))
	if err != nil {
		t.Fatal(err)
	}
	resolved := m6ResolveEntrypoint(t, imageRoot, app.Cfg.DataDir, "1")
	gotBinary, _ := filepath.EvalSymlinks(resolved["binary"])
	if resolved["source"] != "overlay" || resolved["version"] != "0.55.0" || gotBinary != wantBinary {
		t.Fatalf("resolve overlay = %v (want binary %s)", resolved, wantBinary)
	}
	resolved = m6ResolveEntrypoint(t, imageRoot, app.Cfg.DataDir, "2")
	if resolved["source"] != "baseline" || resolved["version"] != "" {
		t.Fatalf("resolve runtime mismatch = %v", resolved)
	}
	previousDir := m6WriteOverlay(t, updatesDir, "0.54.9", 1, nil, nil)
	m6Symlink(t, previousDir, filepath.Join(updatesDir, "previous"))
	m6WriteFile(t, filepath.Join(updatesDir, "state", "bad-0.55.0"), []byte("bad"), 0o644)
	wantPreviousBinary, err := filepath.EvalSymlinks(filepath.Join(previousDir, "movieclaw"))
	if err != nil {
		t.Fatal(err)
	}
	resolved = m6ResolveEntrypoint(t, imageRoot, app.Cfg.DataDir, "1")
	gotBinary, _ = filepath.EvalSymlinks(resolved["binary"])
	if resolved["source"] != "overlay" || resolved["version"] != "0.54.9" || gotBinary != wantPreviousBinary {
		t.Fatalf("resolve previous fallback = %v", resolved)
	}
	if err := os.Remove(filepath.Join(updatesDir, "state", "bad-0.55.0")); err != nil {
		t.Fatal(err)
	}

}

func TestM6AcceptanceRollbackSwitchRestoreAndTraversalRejection(t *testing.T) {
	imageRoot := t.TempDir()
	m6WriteFile(t, filepath.Join(imageRoot, "VERSION"), []byte("0.54.0\n"), 0o644)
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "overlay")
	t.Setenv("MOVIECLAW_OVERLAY_VERSION", "0.55.0")
	t.Setenv("MOVIECLAW_APP_ROOT", imageRoot)
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	restarts := m6CaptureRestart(app)
	updatesDir := app.Cfg.UpdatesDir

	runningDir := m6WriteOverlay(t, updatesDir, "0.55.0", 1, nil, map[string]any{
		"changelog": "## 0.55.0",
	})
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "current"))
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "previous"))
	backupPath := m6WriteBackup(t, app, updatesDir, "0.54.0", contracts.AlembicHead, "2026-12-01T00:00:00+00:00", 1)

	// Traversal-like targets must be sanitized and never escape versions/.
	for _, target := range []string{"../../tmp/evil", "0.55.0/../../../evil", ".."} {
		rec := doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback",
			`{"target":"`+target+`"}`, nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("target %q status=%d body=%s", target, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != "errors.appUpdate.targetUnavailable" {
			t.Fatalf("target %q key=%s", target, key)
		}
	}
	if entries, err := os.ReadDir(updatesDir); err != nil {
		t.Fatal(err)
	} else {
		for _, entry := range entries {
			switch entry.Name() {
			case "versions", "backup", "state", "current", "previous":
			default:
				t.Fatalf("unexpected path created in updates dir: %s", entry.Name())
			}
		}
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "versions", "v.._.._.._tmp_evil")); !os.IsNotExist(err) {
		t.Fatalf("traversal target created a version dir: %v", err)
	}

	// Same Alembic revision -> baseline target is a direct switch.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/app/update/rollback/options", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("options status=%d body=%s", rec.Code, rec.Body.String())
	}
	baseline := m6FindRollbackTarget(t, rec, "baseline")
	if baseline["version"] != "0.54.0" || baseline["schema_action"] != "switch" ||
		baseline["backup_taken_at"] != "2026-12-01T00:00:00+00:00" {
		t.Fatalf("baseline switch target = %v", baseline)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback", `{"target":"baseline"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch status=%d body=%s", rec.Code, rec.Body.String())
	}
	m6RequireRestart(t, restarts, 43)
	if _, err := os.Lstat(filepath.Join(updatesDir, "current")); !os.IsNotExist(err) {
		t.Fatalf("current link remains after switch: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(updatesDir, "previous")); !os.IsNotExist(err) {
		t.Fatalf("previous link remains after switch: %v", err)
	}
	if info, err := os.Stat(runningDir); err != nil || !info.IsDir() {
		t.Fatalf("overlay dir removed after switch: %v", err)
	}
	if _, err := os.Stat(backupPath); err != nil {
		t.Fatalf("pre-rollback backup missing: %v", err)
	}
}

func TestM6AcceptanceRollbackRestorePendingAndExecution(t *testing.T) {
	imageRoot := t.TempDir()
	m6WriteFile(t, filepath.Join(imageRoot, "VERSION"), []byte("0.54.0\n"), 0o644)
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "overlay")
	t.Setenv("MOVIECLAW_OVERLAY_VERSION", "0.55.0")
	t.Setenv("MOVIECLAW_APP_ROOT", imageRoot)
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	restarts := m6CaptureRestart(app)
	updatesDir := app.Cfg.UpdatesDir

	runningDir := m6WriteOverlay(t, updatesDir, "0.55.0", 1, nil, map[string]any{
		"changelog": "## 0.55.0",
	})
	m6Symlink(t, runningDir, filepath.Join(updatesDir, "current"))
	backupPath := m6WriteBackup(t, app, updatesDir, "0.54.0", contracts.AlembicHead, "2026-12-01T00:00:00+00:00", 1)

	// Simulated cross-migration schema -> only paired backup restore works.
	if _, err := app.DB.SQL.Exec("UPDATE alembic_version SET version_num = ?", "newrev"); err != nil {
		t.Fatalf("advance alembic revision: %v", err)
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/app/update/rollback/options", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore options status=%d body=%s", rec.Code, rec.Body.String())
	}
	baseline := m6FindRollbackTarget(t, rec, "baseline")
	if baseline["schema_action"] != "restore" || baseline["backup_taken_at"] != "2026-12-01T00:00:00+00:00" {
		t.Fatalf("baseline restore target = %v", baseline)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback", `{"target":"baseline"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("restore without confirmation status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.appUpdate.rollbackRequiresBackup" {
		t.Fatalf("restore without confirmation key=%s", key)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/rollback",
		`{"target":"baseline","restore_backup":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	m6RequireRestart(t, restarts, 43)
	raw, err := os.ReadFile(filepath.Join(updatesDir, "state", "restore-pending.json"))
	if err != nil {
		t.Fatalf("restore-pending.json missing: %v", err)
	}
	var pending map[string]any
	if err := json.Unmarshal(raw, &pending); err != nil {
		t.Fatal(err)
	}
	if pending["backup"] != backupPath || pending["revision"] != contracts.AlembicHead {
		t.Fatalf("pending restore = %v", pending)
	}
	if err := app.DB.Close(); err != nil {
		t.Fatal(err)
	}
	app.Update.ExecutePendingRestore()
	if _, err := os.Stat(filepath.Join(updatesDir, "state", "restore-pending.json")); !os.IsNotExist(err) {
		t.Fatalf("restore-pending not consumed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(updatesDir, "state", "restore-in-progress.json")); !os.IsNotExist(err) {
		t.Fatalf("restore journal not cleared: %v", err)
	}
	if rev, ok := db.ReadAlembicRevision(app.Cfg.DatabasePath); !ok || rev != contracts.AlembicHead {
		t.Fatalf("restored revision=%q ok=%v, want %q", rev, ok, contracts.AlembicHead)
	}
	if _, err := os.Lstat(filepath.Join(updatesDir, "current")); !os.IsNotExist(err) {
		t.Fatalf("current link exists after restore: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(updatesDir, "previous")); !os.IsNotExist(err) {
		t.Fatalf("previous link exists after restore: %v", err)
	}
}

func m6FindRollbackTarget(t *testing.T, rec *httptest.ResponseRecorder, kind string) map[string]any {
	t.Helper()
	targets, ok := dataMap(t, rec)["targets"].([]any)
	if !ok {
		t.Fatalf("rollback targets missing: %s", rec.Body.String())
	}
	for _, raw := range targets {
		target, ok := raw.(map[string]any)
		if ok && target["kind"] == kind {
			return target
		}
	}
	t.Fatalf("rollback target kind=%s not found in %s", kind, rec.Body.String())
	return nil
}

func TestM6AcceptanceSecuritySecretKeyAndUpdateNegatives(t *testing.T) {
	// Corrupt .secret_key must fail closed and never be overwritten.
	dir := t.TempDir()
	badKey := filepath.Join(dir, ".secret_key")
	original := []byte("not-a-valid-fernet-key")
	if err := os.WriteFile(badKey, original, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"MASTER_KEY", "SECRET_KEY_FILE", "DATABASE_URL", "MOVIECLAW_UPDATES_DIR",
		"MOVIECLAW_WEB_PORT_FILE", "MOVIECLAW_WEB_DIR", "APP_NAME", "APP_ENV",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("MOVIECLAW_DATA_DIR", dir)
	t.Setenv("SECRET_KEY_FILE", badKey)
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if _, err := New(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "secret key") {
		t.Fatalf("corrupt secret key startup err = %v", err)
	}
	after, err := os.ReadFile(badKey)
	if err != nil || !bytes.Equal(after, original) {
		t.Fatalf("corrupt secret key was overwritten: %q err=%v", after, err)
	}
	if info, err := os.Stat(badKey); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("secret key mode changed: %v err=%v", info, err)
	}

	// Manifest version injection is rejected even with a valid signature.
	pub, priv := m6NewSigningKey(t)
	artifact := m6Artifact(t, "#!/bin/sh\necho v0.55.0\n")
	badVersion := m6Manifest(t, "../evil", 1, artifact, nil)
	upstream := newM6Upstream(t, &m6Upstream{
		tag:      "v0.55.0",
		manifest: badVersion,
		sig:      m6Sign(priv, badVersion),
		artifact: artifact,
	})
	t.Setenv("MOVIECLAW_RUNTIME_VERSION", "1")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "baseline")
	t.Setenv("UPDATE_API_BASE_URL", upstream.apiBase())
	t.Setenv("UPDATE_DOWNLOAD_MIRROR", upstream.mirror())
	t.Setenv("UPDATE_MANIFEST_PUBKEY", base64.StdEncoding.EncodeToString(pub))
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/app/update/check", "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("version injection status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.appUpdate.manifestInvalid" {
		t.Fatalf("version injection key=%s", key)
	}

	// Tar symlink members are rejected before any overlay is installed.
	symlinkArtifact := m6TarGzWithSymlink(t)
	symlinkManifest := m6Manifest(t, "0.55.0", 1, symlinkArtifact, nil)
	upstream.set(func(u *m6Upstream) {
		u.manifest = symlinkManifest
		u.sig = m6Sign(priv, symlinkManifest)
		u.artifact = symlinkArtifact
	})
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/apply", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("symlink apply status=%d body=%s", rec.Code, rec.Body.String())
	}
	progress := m6WaitProgress(t, app, admin)
	if progress["phase"] != "failed" {
		t.Fatalf("symlink tar progress = %v", progress)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.UpdatesDir, "versions", "v0.55.0")); !os.IsNotExist(err) {
		t.Fatalf("overlay installed despite symlink member: %v", err)
	}

	// GitHub token stays encrypted/masked and is never written to logs.
	goodManifest := m6Manifest(t, "0.55.0", 1, artifact, nil)
	upstream.set(func(u *m6Upstream) {
		u.manifest = goodManifest
		u.sig = m6Sign(priv, goodManifest)
		u.artifact = artifact
	})
	var logs bytes.Buffer
	oldOutput := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(oldOutput)
	const token = "ghp_m6acceptance_secret_9876"
	rec = doRequest(t, app, http.MethodPut, "/api/v1/app/update/github-token",
		`{"token":"`+token+`"}`, nil, admin...)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), token) {
		t.Fatalf("token save leaked or failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var stored string
	if err := app.DB.SQL.QueryRow("SELECT value_json FROM app_setting WHERE namespace = 'app.update_prefs'").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, token) || !strings.Contains(stored, "enc::") {
		t.Fatalf("token not encrypted at rest: %s", stored)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/update/check", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("check with token status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(logs.String(), token) {
		t.Fatalf("token leaked into logs: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "audit update.check") {
		t.Fatalf("expected update audit log, got %q", logs.String())
	}
}

func TestM6AcceptanceSecretKeyFreshCreate0600(t *testing.T) {
	dir := t.TempDir()
	for _, key := range []string{
		"MASTER_KEY", "SECRET_KEY_FILE", "DATABASE_URL", "MOVIECLAW_UPDATES_DIR",
		"MOVIECLAW_WEB_PORT_FILE", "MOVIECLAW_WEB_DIR", "APP_NAME", "APP_ENV",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("MOVIECLAW_DATA_DIR", dir)
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	app, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("fresh startup: %v", err)
	}
	defer func() { _ = app.Close() }()
	info, err := os.Stat(cfg.SecretKeyFile)
	if err != nil {
		t.Fatalf("secret key missing: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secret key mode = %o, want 600", info.Mode().Perm())
	}
}

// keep time import used if future assertions add timeouts
var _ = time.Second
