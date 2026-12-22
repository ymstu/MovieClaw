package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/jobs"
)

type reconcileFileRow struct {
	ID           int64
	MediaItemID  sql.NullInt64
	FilePath     string
	State        string
	MissingSince sql.NullString
	SizeBytes    int64
	FileMtimeNS  sql.NullInt64
}

func waitScanIdle(t *testing.T, app *App, libID int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if app.Library.ActiveScanJobID(context.Background(), libID) == "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("library %d scan did not finish", libID)
}

func createReconcileLibrary(t *testing.T, app *App, admin []*http.Cookie, name, root string, autoClear bool) int64 {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q,"kind":"video","root_paths":[%q],"auto_clear_missing":%t}`, name, root, autoClear)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create library status=%d body=%s", rec.Code, rec.Body.String())
	}
	id := int64(dataMap(t, rec)["id"].(float64))
	waitScanIdle(t, app, id)
	return id
}

func writeReconcileFile(t *testing.T, root, rel string, content []byte, mtime time.Time) string {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return path
}

func readReconcileRows(t *testing.T, app *App, libID int64) []reconcileFileRow {
	t.Helper()
	rows, err := app.DB.SQL.Query(`SELECT id, media_item_id, file_path, state, missing_since, size_bytes, file_mtime_ns
FROM library_file WHERE library_id = ? ORDER BY id`, libID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []reconcileFileRow
	for rows.Next() {
		var r reconcileFileRow
		if err := rows.Scan(&r.ID, &r.MediaItemID, &r.FilePath, &r.State, &r.MissingSince, &r.SizeBytes, &r.FileMtimeNS); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func setReconcileLibraryRoots(t *testing.T, app *App, libID int64, roots []string) {
	t.Helper()
	raw, err := json.Marshal(roots)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec("UPDATE library SET root_paths = ? WHERE id = ?", string(raw), libID); err != nil {
		t.Fatal(err)
	}
}

func insertReconcileDuplicate(t *testing.T, app *App, libID, mediaItemID int64, path string, size, mtimeNS int64) int64 {
	t.Helper()
	now := testDBNow()
	res, err := app.DB.SQL.Exec(`INSERT INTO library_file (created_at, updated_at, library_id, media_item_id,
  season_number, episode_number, file_path, size_bytes, container, source, state, identity_source,
  resolved_version, local_bytes, file_mtime_ns, external_subtitles)
VALUES (?,?,?,?,0,0,?,?,'mkv','scanned','in_place','local',6,1,?,'[]')`,
		now, now, libID, mediaItemID, path, size, mtimeNS)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func latestLibraryScanJobID(t *testing.T, app *App, libID int64) string {
	t.Helper()
	var id string
	err := app.DB.SQL.QueryRow(`SELECT j.id FROM job j JOIN job_resource r ON r.job_id = j.id
WHERE r.resource_type='library' AND r.resource_id=? AND r.relation='target' AND j.job_type='library.scan'
ORDER BY j.rowid DESC LIMIT 1`, fmt.Sprint(libID)).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func runReconcile(t *testing.T, app *App, admin []*http.Cookie, libID int64, oldRoot, newRoot string) *jobs.Job {
	t.Helper()
	body := fmt.Sprintf(`{"old_root":%q,"new_root":%q}`, oldRoot, newRoot)
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/path-reconciliations", libID), body, nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("reconcile start status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["started"] != true {
		t.Fatalf("reconcile data=%v", data)
	}
	jobID, _ := data["job_id"].(string)
	if jobID == "" {
		t.Fatalf("reconcile missing job_id: %v", data)
	}
	job := waitJobDone(t, app, jobID)
	if job.Status != jobs.Succeeded {
		t.Fatalf("reconcile job=%+v error=%+v result=%+v", job, job.Error, job.Result)
	}
	return job
}

func assertResultInt(t *testing.T, result map[string]any, key string, want int) {
	t.Helper()
	v, ok := result[key]
	if !ok {
		t.Fatalf("result missing %s: %v", key, result)
	}
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("result %s not number: %v", key, v)
	}
	if int(f) != want {
		t.Fatalf("result %s=%v want %d (all=%v)", key, v, want, result)
	}
}

func resultHasErrorKey(result map[string]any, key string) bool {
	list, _ := result["error_messages"].([]any)
	for _, item := range list {
		m, ok := item.(map[string]any)
		if ok && m["message_key"] == key {
			return true
		}
	}
	return false
}

func TestPathReconcileValidationAndPreviewReadOnly(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	oldRoot := filepath.Join(t.TempDir(), "old-mount")
	newRoot := filepath.Join(t.TempDir(), "new-mount")
	mtime := time.Unix(1700000000, 0).UTC()
	oldFile := writeReconcileFile(t, oldRoot, "某电影 (2020)/movie.mkv", []byte("movie-bytes"), mtime)
	libID := createReconcileLibrary(t, app, admin, "Reconcile Preview", oldRoot, false)
	rows := readReconcileRows(t, app, libID)
	if len(rows) != 1 {
		t.Fatalf("initial rows=%d want 1", len(rows))
	}
	oldRow := rows[0]
	if oldRow.FilePath != oldFile || !oldRow.MediaItemID.Valid {
		t.Fatalf("initial row=%+v", oldRow)
	}
	newFile := writeReconcileFile(t, newRoot, "某电影 (2020)/movie.mkv", []byte("movie-bytes"), mtime)
	dupID := insertReconcileDuplicate(t, app, libID, oldRow.MediaItemID.Int64, newFile, int64(len("movie-bytes")), mtime.UnixNano())
	setReconcileLibraryRoots(t, app, libID, []string{newRoot})
	if err := os.RemoveAll(oldRoot); err != nil {
		t.Fatal(err)
	}

	previewURL := fmt.Sprintf("/api/v1/libraries/%d/path-reconciliation-preview", libID)
	startURL := fmt.Sprintf("/api/v1/libraries/%d/path-reconciliations", libID)
	validBody := fmt.Sprintf(`{"old_root":%q,"new_root":%q}`, oldRoot+"/", newRoot+"/")

	if rec := doRequest(t, app, http.MethodPost, previewURL, validBody, nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, startURL, validBody, nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member start status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodPost, previewURL, fmt.Sprintf(`{"old_root":%q}`, oldRoot), nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing field status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, previewURL, `{"old_root":123,"new_root":"/media"}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("non-string status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, previewURL, `{"old_root":"relative","new_root":"/media"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("relative root status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.absoluteRootRequired" {
		t.Fatalf("relative root key=%q", key)
	}
	rec = doRequest(t, app, http.MethodPost, previewURL, fmt.Sprintf(`{"old_root":%q,"new_root":%q}`, newRoot, newRoot), nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("old still configured status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.oldRootStillConfigured" {
		t.Fatalf("old still configured key=%q", key)
	}
	rec = doRequest(t, app, http.MethodPost, previewURL, fmt.Sprintf(`{"old_root":%q,"new_root":"/not/configured/root"}`, oldRoot), nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("target not configured status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.targetRootNotConfigured" {
		t.Fatalf("target not configured key=%q", key)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/999999/path-reconciliation-preview", validBody, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing library status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.configMissing" {
		t.Fatalf("missing library key=%q", key)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/999999/path-reconciliations", validBody, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing library start status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.configMissing" {
		t.Fatalf("missing library start key=%q", key)
	}

	rec = doRequest(t, app, http.MethodPost, previewURL, validBody, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if int64(data["library_id"].(float64)) != libID || data["old_root"] != oldRoot || data["new_root"] != newRoot {
		t.Fatalf("preview identity=%v", data)
	}
	if data["same_path_candidates"].(float64) != 1 || data["safe_merges"].(float64) != 1 ||
		data["marked_missing"].(float64) != 0 || data["old_rows_to_delete_from_ledger"].(float64) != 1 ||
		data["disk_files_to_delete"].(float64) != 0 {
		t.Fatalf("preview counts=%v", data)
	}
	conflicts, ok := data["conflicts"].([]any)
	if !ok || len(conflicts) != 0 {
		t.Fatalf("preview conflicts=%v", data["conflicts"])
	}
	unconfirmed, ok := data["unconfirmed"].([]any)
	if !ok || len(unconfirmed) != 0 {
		t.Fatalf("preview unconfirmed=%v", data["unconfirmed"])
	}
	after := readReconcileRows(t, app, libID)
	if len(after) != 2 || after[0].ID != oldRow.ID || after[1].ID != dupID {
		t.Fatalf("preview mutated rows=%+v", after)
	}
	if _, err := os.Stat(newFile); err != nil {
		t.Fatalf("preview touched disk: %v", err)
	}
}

func TestPathReconcileExecuteRelinksUnavailableRoot(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	oldRoot := filepath.Join(t.TempDir(), "old-mount")
	newRoot := filepath.Join(t.TempDir(), "new-mount")
	mtime := time.Unix(1700000100, 0).UTC()
	oldFile := writeReconcileFile(t, oldRoot, "Inception (2010)/movie.mkv", []byte("movie-data"), mtime)
	libID := createReconcileLibrary(t, app, admin, "Reconcile Execute", oldRoot, false)
	rows := readReconcileRows(t, app, libID)
	if len(rows) != 1 {
		t.Fatalf("initial rows=%d want 1", len(rows))
	}
	oldRow := rows[0]
	newFile := writeReconcileFile(t, newRoot, "Inception (2010)/movie.mkv", []byte("movie-data"), mtime)
	setReconcileLibraryRoots(t, app, libID, []string{newRoot})
	if err := os.RemoveAll(oldRoot); err != nil {
		t.Fatal(err)
	}

	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO job (created_at, updated_at, id, job_type, definition_version,
  status, input_data, progress, conflict_policy, priority, available_at, attempt, max_attempts, origin,
  revision, usage, handler_revision, dedupe_key)
VALUES (?,?,?,'library.scan',1,'running','{}','{"phase":"walking"}','return_existing',0,?,1,3,'web',1,'{}',
  'library.scan.v1','reconcile-busy')`, now, now, "job_reconcile_busy", now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO job_resource (job_id, resource_type, resource_id, relation)
VALUES ('job_reconcile_busy','library',?,'target')`, fmt.Sprint(libID)); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"old_root":%q,"new_root":%q}`, oldRoot+"/", newRoot+"/")
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/path-reconciliations", libID), body, nil, admin...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("busy reconcile status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.busyPhase" {
		t.Fatalf("busy reconcile key=%q", key)
	}
	if _, err := app.DB.SQL.Exec("DELETE FROM job WHERE id = 'job_reconcile_busy'"); err != nil {
		t.Fatal(err)
	}

	job := runReconcile(t, app, admin, libID, oldRoot, newRoot)
	assertResultInt(t, job.Result, "root_relinked", 1)
	assertResultInt(t, job.Result, "scanned", 0)
	assertResultInt(t, job.Result, "removed_root_marked_missing", 0)
	rows = readReconcileRows(t, app, libID)
	if len(rows) != 1 {
		t.Fatalf("rows after reconcile=%+v", rows)
	}
	if rows[0].ID != oldRow.ID || rows[0].FilePath != newFile || rows[0].MediaItemID.Int64 != oldRow.MediaItemID.Int64 {
		t.Fatalf("relinked row=%+v want id=%d path=%s item=%d", rows[0], oldRow.ID, newFile, oldRow.MediaItemID.Int64)
	}
	if _, err := os.Stat(newFile); err != nil {
		t.Fatalf("new file missing: %v", err)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("old root unexpectedly present: %v", err)
	}
}

func TestPathReconcileAliasRootViaUpdate(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	realRoot := filepath.Join(t.TempDir(), "media", "movies")
	mtime := time.Unix(1700000300, 0).UTC()
	file := writeReconcileFile(t, realRoot, "Alias Movie (2020)/movie.mkv", []byte("alias-bytes"), mtime)
	libID := createReconcileLibrary(t, app, admin, "Alias Update", realRoot, false)
	rows := readReconcileRows(t, app, libID)
	if len(rows) != 1 {
		t.Fatalf("initial rows=%d want 1", len(rows))
	}
	oldRow := rows[0]
	aliasRoot := filepath.Join(t.TempDir(), "mounted-movies")
	if err := os.Symlink(realRoot, aliasRoot); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"name":"Alias Update","kind":"video","root_paths":[%q]}`, aliasRoot)
	rec := doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/libraries/%d", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", rec.Code, rec.Body.String())
	}
	jobID := latestLibraryScanJobID(t, app, libID)
	job := waitJobDone(t, app, jobID)
	if job.Status != jobs.Succeeded {
		t.Fatalf("alias scan job=%+v error=%+v", job, job.Error)
	}
	assertResultInt(t, job.Result, "root_relinked", 1)
	assertResultInt(t, job.Result, "scanned", 0)
	rows = readReconcileRows(t, app, libID)
	if len(rows) != 1 {
		t.Fatalf("rows after alias update=%+v", rows)
	}
	wantPath := filepath.Join(aliasRoot, "Alias Movie (2020)", "movie.mkv")
	if rows[0].ID != oldRow.ID || rows[0].FilePath != wantPath || rows[0].MediaItemID.Int64 != oldRow.MediaItemID.Int64 {
		t.Fatalf("alias row=%+v want id=%d path=%s item=%d", rows[0], oldRow.ID, wantPath, oldRow.MediaItemID.Int64)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("underlying file missing: %v", err)
	}
}

func TestPathReconcileRemovedRootScenarios(t *testing.T) {
	mtime := time.Unix(1700000200, 0).UTC()

	t.Run("merge duplicate despite mtime mismatch", func(t *testing.T) {
		app := newAcceptanceTestApp(t)
		admin := adminCookies(t, app)
		oldRoot := filepath.Join(t.TempDir(), "old-mount")
		newRoot := filepath.Join(t.TempDir(), "new-mount")
		writeReconcileFile(t, oldRoot, "Movie (2020)/movie.mkv", []byte("old-bytes"), mtime)
		libID := createReconcileLibrary(t, app, admin, "Removed Merge", oldRoot, false)
		oldRows := readReconcileRows(t, app, libID)
		if len(oldRows) != 1 {
			t.Fatalf("initial rows=%d want 1", len(oldRows))
		}
		oldRow := oldRows[0]
		newFile := writeReconcileFile(t, newRoot, "Movie (2020)/movie.mkv", []byte("old-bytes"), mtime.Add(time.Hour))
		newInfo, err := os.Stat(newFile)
		if err != nil {
			t.Fatal(err)
		}
		dupID := insertReconcileDuplicate(t, app, libID, oldRow.MediaItemID.Int64, newFile, newInfo.Size(), newInfo.ModTime().UnixNano())
		setReconcileLibraryRoots(t, app, libID, []string{newRoot})
		if err := os.RemoveAll(oldRoot); err != nil {
			t.Fatal(err)
		}
		job := runReconcile(t, app, admin, libID, oldRoot, newRoot)
		assertResultInt(t, job.Result, "root_relinked", 1)
		assertResultInt(t, job.Result, "removed_root_marked_missing", 0)
		assertResultInt(t, job.Result, "removed_root_conflicts", 0)
		rows := readReconcileRows(t, app, libID)
		if len(rows) != 1 || rows[0].ID != dupID || rows[0].FilePath != newFile {
			t.Fatalf("merged rows=%+v", rows)
		}
		if rows[0].MediaItemID.Int64 != oldRow.MediaItemID.Int64 || rows[0].State != "in_place" || rows[0].MissingSince.Valid {
			t.Fatalf("merged row=%+v", rows[0])
		}
	})

	t.Run("conflicting duplicate keeps both rows", func(t *testing.T) {
		app := newAcceptanceTestApp(t)
		admin := adminCookies(t, app)
		oldRoot := filepath.Join(t.TempDir(), "old-mount")
		newRoot := filepath.Join(t.TempDir(), "new-mount")
		writeReconcileFile(t, oldRoot, "Movie (2020)/movie.mkv", []byte("old-bytes"), mtime)
		libID := createReconcileLibrary(t, app, admin, "Removed Conflict", oldRoot, false)
		oldRows := readReconcileRows(t, app, libID)
		if len(oldRows) != 1 {
			t.Fatalf("initial rows=%d want 1", len(oldRows))
		}
		oldRow := oldRows[0]
		otherItemID := int64(1)
		if oldRow.MediaItemID.Int64 == otherItemID {
			otherItemID = 2
		}
		newFile := writeReconcileFile(t, newRoot, "Movie (2020)/movie.mkv", []byte("old-bytes"), mtime.Add(time.Hour))
		newInfo, err := os.Stat(newFile)
		if err != nil {
			t.Fatal(err)
		}
		dupID := insertReconcileDuplicate(t, app, libID, otherItemID, newFile, newInfo.Size(), newInfo.ModTime().UnixNano())
		setReconcileLibraryRoots(t, app, libID, []string{newRoot})
		if err := os.RemoveAll(oldRoot); err != nil {
			t.Fatal(err)
		}
		job := runReconcile(t, app, admin, libID, oldRoot, newRoot)
		assertResultInt(t, job.Result, "root_relinked", 0)
		assertResultInt(t, job.Result, "removed_root_conflicts", 1)
		assertResultInt(t, job.Result, "removed_root_marked_missing", 0)
		if !resultHasErrorKey(job.Result, "library.scan.removedRootConflict") {
			t.Fatalf("conflict error missing: %v", job.Result["error_messages"])
		}
		rows := readReconcileRows(t, app, libID)
		if len(rows) != 2 {
			t.Fatalf("conflict rows=%+v", rows)
		}
		byID := map[int64]reconcileFileRow{rows[0].ID: rows[0], rows[1].ID: rows[1]}
		if _, ok := byID[oldRow.ID]; !ok {
			t.Fatalf("old row missing: %+v", rows)
		}
		if _, ok := byID[dupID]; !ok {
			t.Fatalf("duplicate row missing: %+v", rows)
		}
		for _, row := range rows {
			if row.State != "in_place" || row.MissingSince.Valid {
				t.Fatalf("conflict row changed=%+v", row)
			}
		}
	})

	t.Run("missing auto clears only with trusted new root", func(t *testing.T) {
		app := newAcceptanceTestApp(t)
		admin := adminCookies(t, app)
		oldRoot := filepath.Join(t.TempDir(), "old-mount")
		newRoot := filepath.Join(t.TempDir(), "new-mount")
		oldFile := writeReconcileFile(t, oldRoot, "Movie A (2020)/a.mkv", []byte("old-bytes"), mtime)
		libID := createReconcileLibrary(t, app, admin, "Removed AutoClear", oldRoot, true)
		oldRows := readReconcileRows(t, app, libID)
		if len(oldRows) != 1 {
			t.Fatalf("initial rows=%d want 1", len(oldRows))
		}
		oldRow := oldRows[0]
		newFile := writeReconcileFile(t, newRoot, "Movie B (2020)/b.mkv", []byte("a distinct movie payload"), mtime.Add(time.Hour))
		setReconcileLibraryRoots(t, app, libID, []string{newRoot})
		if err := os.RemoveAll(oldRoot); err != nil {
			t.Fatal(err)
		}
		job := runReconcile(t, app, admin, libID, oldRoot, newRoot)
		assertResultInt(t, job.Result, "scanned", 1)
		assertResultInt(t, job.Result, "removed_root_marked_missing", 1)
		assertResultInt(t, job.Result, "removed_root_cleared", 1)
		rows := readReconcileRows(t, app, libID)
		if len(rows) != 1 || rows[0].FilePath != newFile || rows[0].State != "in_place" {
			t.Fatalf("auto-clear rows=%+v", rows)
		}
		if rows[0].ID == oldRow.ID {
			t.Fatalf("old row was not replaced: %+v", rows)
		}
		if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
			t.Fatalf("old file unexpectedly present: %v", err)
		}
	})

	t.Run("missing keeps ledger without auto clear", func(t *testing.T) {
		app := newAcceptanceTestApp(t)
		admin := adminCookies(t, app)
		oldRoot := filepath.Join(t.TempDir(), "old-mount")
		newRoot := filepath.Join(t.TempDir(), "new-mount")
		oldFile := writeReconcileFile(t, oldRoot, "Movie A (2020)/a.mkv", []byte("old-bytes"), mtime)
		libID := createReconcileLibrary(t, app, admin, "Removed Keep", oldRoot, false)
		oldRows := readReconcileRows(t, app, libID)
		if len(oldRows) != 1 {
			t.Fatalf("initial rows=%d want 1", len(oldRows))
		}
		oldRow := oldRows[0]
		newFile := writeReconcileFile(t, newRoot, "Movie B (2020)/b.mkv", []byte("a distinct movie payload"), mtime.Add(time.Hour))
		setReconcileLibraryRoots(t, app, libID, []string{newRoot})
		if err := os.RemoveAll(oldRoot); err != nil {
			t.Fatal(err)
		}
		job := runReconcile(t, app, admin, libID, oldRoot, newRoot)
		assertResultInt(t, job.Result, "scanned", 1)
		assertResultInt(t, job.Result, "removed_root_marked_missing", 1)
		assertResultInt(t, job.Result, "removed_root_cleared", 0)
		rows := readReconcileRows(t, app, libID)
		if len(rows) != 2 {
			t.Fatalf("keep rows=%+v", rows)
		}
		byID := map[int64]reconcileFileRow{rows[0].ID: rows[0], rows[1].ID: rows[1]}
		kept, ok := byID[oldRow.ID]
		if !ok || kept.FilePath != oldFile || kept.State != "missing" || !kept.MissingSince.Valid {
			t.Fatalf("kept missing row=%+v", kept)
		}
		foundNew := false
		for _, row := range rows {
			if row.FilePath == newFile && row.State == "in_place" {
				foundNew = true
			}
		}
		if !foundNew {
			t.Fatalf("new row missing: %+v", rows)
		}
	})

	t.Run("accessible old root is not marked missing", func(t *testing.T) {
		app := newAcceptanceTestApp(t)
		admin := adminCookies(t, app)
		oldRoot := filepath.Join(t.TempDir(), "old-mount")
		newRoot := filepath.Join(t.TempDir(), "new-mount")
		oldFile := writeReconcileFile(t, oldRoot, "Movie (2020)/movie.mkv", []byte("old-bytes"), mtime)
		libID := createReconcileLibrary(t, app, admin, "Removed Accessible", oldRoot, false)
		oldRows := readReconcileRows(t, app, libID)
		if len(oldRows) != 1 {
			t.Fatalf("initial rows=%d want 1", len(oldRows))
		}
		oldRow := oldRows[0]
		newFile := writeReconcileFile(t, newRoot, "Movie (2020)/movie.mkv", []byte("a distinct replacement payload"), mtime.Add(time.Hour))
		setReconcileLibraryRoots(t, app, libID, []string{newRoot})
		job := runReconcile(t, app, admin, libID, oldRoot, newRoot)
		assertResultInt(t, job.Result, "removed_root_marked_missing", 0)
		assertResultInt(t, job.Result, "removed_root_cleared", 0)
		rows := readReconcileRows(t, app, libID)
		if len(rows) != 2 {
			t.Fatalf("accessible rows=%+v", rows)
		}
		byID := map[int64]reconcileFileRow{rows[0].ID: rows[0], rows[1].ID: rows[1]}
		oldKept, ok := byID[oldRow.ID]
		if !ok || oldKept.FilePath != oldFile || oldKept.State != "in_place" || oldKept.MissingSince.Valid {
			t.Fatalf("old accessible row=%+v", oldKept)
		}
		foundNew := false
		for _, row := range rows {
			if row.FilePath == newFile && row.State == "in_place" {
				foundNew = true
			}
		}
		if !foundNew {
			t.Fatalf("new row missing: %+v", rows)
		}
	})

	t.Run("empty new root marks missing without auto clear", func(t *testing.T) {
		app := newAcceptanceTestApp(t)
		admin := adminCookies(t, app)
		oldRoot := filepath.Join(t.TempDir(), "old-mount")
		newRoot := filepath.Join(t.TempDir(), "new-mount")
		if err := os.MkdirAll(newRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		writeReconcileFile(t, oldRoot, "Movie (2020)/movie.mkv", []byte("old-bytes"), mtime)
		libID := createReconcileLibrary(t, app, admin, "Removed EmptyRoot", oldRoot, true)
		setReconcileLibraryRoots(t, app, libID, []string{newRoot})
		if err := os.RemoveAll(oldRoot); err != nil {
			t.Fatal(err)
		}
		job := runReconcile(t, app, admin, libID, oldRoot, newRoot)
		assertResultInt(t, job.Result, "removed_root_marked_missing", 1)
		assertResultInt(t, job.Result, "removed_root_cleared", 0)
		rows := readReconcileRows(t, app, libID)
		if len(rows) != 1 || rows[0].State != "missing" || !rows[0].MissingSince.Valid {
			t.Fatalf("empty root rows=%+v", rows)
		}
	})

	t.Run("unconfirmed new row is cleaned when safe", func(t *testing.T) {
		app := newAcceptanceTestApp(t)
		admin := adminCookies(t, app)
		oldRoot := filepath.Join(t.TempDir(), "old-mount")
		newRoot := filepath.Join(t.TempDir(), "new-mount")
		writeReconcileFile(t, oldRoot, "Unknown/mystery.mkv", []byte("old-bytes"), mtime)
		libID := createReconcileLibrary(t, app, admin, "Removed Unconfirmed", oldRoot, true)
		oldRows := readReconcileRows(t, app, libID)
		if len(oldRows) != 1 {
			t.Fatalf("initial rows=%d want 1", len(oldRows))
		}
		oldRow := oldRows[0]
		if _, err := app.DB.SQL.Exec(`UPDATE library_file SET unidentified_code = 'tmdb_missing' WHERE id = ?`, oldRow.ID); err != nil {
			t.Fatal(err)
		}
		newFile := writeReconcileFile(t, newRoot, "Unknown/mystery.mkv", []byte("a newer, different media payload"), mtime.Add(time.Hour))
		newInfo, err := os.Stat(newFile)
		if err != nil {
			t.Fatal(err)
		}
		dupID := insertReconcileDuplicate(t, app, libID, oldRow.MediaItemID.Int64, newFile, newInfo.Size(), newInfo.ModTime().UnixNano())
		setReconcileLibraryRoots(t, app, libID, []string{newRoot})
		if err := os.RemoveAll(oldRoot); err != nil {
			t.Fatal(err)
		}
		job := runReconcile(t, app, admin, libID, oldRoot, newRoot)
		assertResultInt(t, job.Result, "removed_root_marked_missing", 1)
		assertResultInt(t, job.Result, "removed_root_cleared", 1)
		assertResultInt(t, job.Result, "removed_root_conflicts", 0)
		rows := readReconcileRows(t, app, libID)
		if len(rows) != 1 || rows[0].ID != dupID || rows[0].FilePath != newFile {
			t.Fatalf("unconfirmed rows=%+v", rows)
		}
	})

	t.Run("unreadable new root never auto clears", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("unreadable directory test requires non-root user")
		}
		app := newAcceptanceTestApp(t)
		admin := adminCookies(t, app)
		oldRoot := filepath.Join(t.TempDir(), "old-mount")
		newRoot := filepath.Join(t.TempDir(), "new-mount")
		writeReconcileFile(t, oldRoot, "Movie A (2020)/a.mkv", []byte("old-bytes"), mtime)
		libID := createReconcileLibrary(t, app, admin, "Removed Unreadable", oldRoot, true)
		oldRows := readReconcileRows(t, app, libID)
		if len(oldRows) != 1 {
			t.Fatalf("initial rows=%d want 1", len(oldRows))
		}
		oldRow := oldRows[0]
		writeReconcileFile(t, newRoot, "Movie B (2020)/b.mkv", []byte("a distinct movie payload"), mtime.Add(time.Hour))
		blocked := filepath.Join(newRoot, "blocked")
		if err := os.MkdirAll(blocked, 0o755); err != nil {
			t.Fatal(err)
		}
		writeReconcileFile(t, blocked, "hidden.mkv", []byte("hidden"), mtime)
		if err := os.Chmod(blocked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })
		setReconcileLibraryRoots(t, app, libID, []string{newRoot})
		if err := os.RemoveAll(oldRoot); err != nil {
			t.Fatal(err)
		}
		job := runReconcile(t, app, admin, libID, oldRoot, newRoot)
		assertResultInt(t, job.Result, "removed_root_marked_missing", 1)
		assertResultInt(t, job.Result, "removed_root_cleared", 0)
		rows := readReconcileRows(t, app, libID)
		byID := map[int64]reconcileFileRow{}
		for _, row := range rows {
			byID[row.ID] = row
		}
		kept, ok := byID[oldRow.ID]
		if !ok || kept.State != "missing" || !kept.MissingSince.Valid {
			t.Fatalf("unreadable kept row=%+v rows=%+v", kept, rows)
		}
	})
}
