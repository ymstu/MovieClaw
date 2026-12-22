package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
)

// importWatchRule is the subset of ImportWatchView the tests assert on.
type importWatchRule struct {
	ID              int64          `json:"id"`
	SourcePath      string         `json:"source_path"`
	Strategy        string         `json:"strategy"`
	LibraryID       *int64         `json:"library_id"`
	LibraryName     *string        `json:"library_name"`
	TargetPath      *string        `json:"target_path"`
	Kind            *string        `json:"kind"`
	TargetLabel     string         `json:"target_label"`
	ProcessExisting bool           `json:"process_existing"`
	Stats           map[string]int `json:"stats"`
	ImportedFiles   int            `json:"imported_files"`
	ImportedWorks   int            `json:"imported_works"`
	CreatedAt       string         `json:"created_at"`
}

func decodeImportWatch(t *testing.T, raw []byte) importWatchRule {
	t.Helper()
	var out importWatchRule
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode ImportWatchView %q: %v", string(raw), err)
	}
	return out
}

func mustCreateRule(t *testing.T, app *App, body string) importWatchRule {
	t.Helper()
	rec := doRequest(t, app, http.MethodPost, "/api/v1/import-watch", body, nil, adminCookies(t, app)...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create rule status=%d body=%s", rec.Code, rec.Body.String())
	}
	return decodeImportWatch(t, mustJSON(t, rec.Body.Bytes()))
}

func mustJSON(t *testing.T, raw []byte) []byte {
	t.Helper()
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode envelope %q: %v", string(raw), err)
	}
	return env.Data
}

// insertEntry writes one ingest_entry row straight into the ledger.
func insertEntry(t *testing.T, app *App, entryPath, status string, imported int) int64 {
	t.Helper()
	now := "2026-01-02 03:04:05.000000"
	res, err := app.DB.SQL.Exec(`
INSERT INTO ingest_entry (created_at, updated_at, library_id, entry_path, fingerprint, status, message,
  imported_count, attempted_at, unresolved_files)
VALUES (?,?,NULL,?,?,?,NULL,?,?, '[]')`, now, now, entryPath, "1:1:1", status, imported, now)
	if err != nil {
		t.Fatalf("insert ingest_entry: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestImportWatchCRUD(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	source := t.TempDir()
	custom := t.TempDir()
	second := t.TempDir()

	// Library-bound rule: target_label is the library name.
	libRule := mustCreateRule(t, app, fmt.Sprintf(
		`{"source_path":%q,"strategy":"copy","library_id":1}`, source))
	if libRule.LibraryID == nil || *libRule.LibraryID != 1 {
		t.Fatalf("library_id=%v", libRule.LibraryID)
	}
	if libRule.LibraryName == nil || *libRule.LibraryName != "验收电影库" {
		t.Fatalf("library_name=%v", libRule.LibraryName)
	}
	if libRule.TargetLabel != "验收电影库" {
		t.Fatalf("library target_label=%q", libRule.TargetLabel)
	}
	if libRule.Kind != nil {
		t.Fatalf("library-bound kind should be null, got %v", *libRule.Kind)
	}
	if libRule.CreatedAt == "" || !strings.HasSuffix(libRule.CreatedAt, "+00:00") {
		t.Fatalf("created_at=%q", libRule.CreatedAt)
	}
	if libRule.ProcessExisting != true {
		t.Fatalf("process_existing default=%v", libRule.ProcessExisting)
	}

	// Automatic-routing rule: label names the kind.
	autoRule := mustCreateRule(t, app, fmt.Sprintf(
		`{"source_path":%q,"strategy":"copy","kind":"movie"}`, second))
	if autoRule.TargetLabel != "自动路由（电影）" {
		t.Fatalf("auto target_label=%q", autoRule.TargetLabel)
	}
	if autoRule.LibraryID != nil || autoRule.TargetPath != nil {
		t.Fatalf("auto rule targets: %+v", autoRule)
	}

	// Custom-directory rule: label carries the kind and the path.
	customTarget := t.TempDir()
	customRule := mustCreateRule(t, app, fmt.Sprintf(
		`{"source_path":%q,"strategy":"copy","kind":"tv","target_path":%q}`, custom, customTarget))
	if want := "自定义目录（剧集 · " + customTarget + "）"; customRule.TargetLabel != want {
		t.Fatalf("custom target_label=%q want=%q", customRule.TargetLabel, want)
	}

	// Ledger stats: two direct children counted, a nested path ignored.
	insertEntry(t, app, filepath.Join(source, "A.mkv"), "imported", 2)
	insertEntry(t, app, filepath.Join(source, "B.mkv"), "pending", 0)
	insertEntry(t, app, filepath.Join(source, "nested", "C.mkv"), "failed", 0)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/import-watch", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listed []importWatchRule
	if err := json.Unmarshal(mustJSON(t, rec.Body.Bytes()), &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("list len=%d body=%s", len(listed), rec.Body.String())
	}
	byID := map[int64]importWatchRule{}
	for _, r := range listed {
		byID[r.ID] = r
	}
	stats := byID[libRule.ID].Stats
	if stats["imported"] != 1 || stats["pending"] != 1 || stats["failed"] != 0 || stats["skipped"] != 0 || stats["ignored"] != 0 {
		t.Fatalf("stats=%v", stats)
	}
	if byID[libRule.ID].ImportedFiles != 2 {
		t.Fatalf("imported_files=%d", byID[libRule.ID].ImportedFiles)
	}
	if byID[libRule.ID].Stats["failed"] != 0 {
		t.Fatalf("nested entry leaked into stats: %v", byID[libRule.ID].Stats)
	}
	labels := map[string]bool{}
	for _, r := range listed {
		labels[r.TargetLabel] = true
	}
	if len(labels) != 3 {
		t.Fatalf("three label states expected, got %v", labels)
	}

	// The destination label follows the reader's locale (Python i18n test).
	rec = doRequest(t, app, http.MethodGet, "/api/v1/import-watch", "", map[string]string{"Accept-Language": "en"}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("en list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var english []importWatchRule
	if err := json.Unmarshal(mustJSON(t, rec.Body.Bytes()), &english); err != nil {
		t.Fatalf("decode en list: %v", err)
	}
	enLabels := map[string]bool{}
	for _, r := range english {
		enLabels[r.TargetLabel] = true
	}
	for _, want := range []string{"验收电影库", "Automatic routing (Movie)", "Custom folder (Series · " + customTarget + ")"} {
		if !enLabels[want] {
			t.Fatalf("en label %q missing from %v", want, enLabels)
		}
	}

	// Baseline starts false and resets when the source directory changes.
	if _, err := app.DB.SQL.Exec(`UPDATE import_watch SET baseline_done = 1 WHERE id = ?`, libRule.ID); err != nil {
		t.Fatal(err)
	}
	newSource := t.TempDir()
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/import-watch/%d", libRule.ID), fmt.Sprintf(
		`{"source_path":%q,"strategy":"copy","library_id":1}`, newSource), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", rec.Code, rec.Body.String())
	}
	updated := decodeImportWatch(t, mustJSON(t, rec.Body.Bytes()))
	if updated.SourcePath != newSource {
		t.Fatalf("updated source=%q", updated.SourcePath)
	}
	var baseline int
	if err := app.DB.SQL.QueryRow(`SELECT baseline_done FROM import_watch WHERE id = ?`, libRule.ID).Scan(&baseline); err != nil {
		t.Fatal(err)
	}
	if baseline != 0 {
		t.Fatalf("baseline_done not reset after source change: %d", baseline)
	}

	// A no-op update keeps the baseline stamped.
	if _, err := app.DB.SQL.Exec(`UPDATE import_watch SET baseline_done = 1 WHERE id = ?`, libRule.ID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/import-watch/%d", libRule.ID), fmt.Sprintf(
		`{"source_path":%q,"strategy":"copy","library_id":1}`, newSource), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("second update status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := app.DB.SQL.QueryRow(`SELECT baseline_done FROM import_watch WHERE id = ?`, libRule.ID).Scan(&baseline); err != nil {
		t.Fatal(err)
	}
	if baseline != 1 {
		t.Fatalf("baseline_done should survive an unchanged update: %d", baseline)
	}

	// Delete returns data: {} and the rule is gone.
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/import-watch/%d", autoRule.ID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if body := decodeJSON(t, rec); body["message"] != i18n.T("zh-Hans", "settings.importWatch.deleted", nil) {
		t.Fatalf("delete message=%v", body["message"])
	}
	if data := dataMap(t, rec); len(data) != 0 {
		t.Fatalf("delete data=%v", data)
	}
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/import-watch/%d", autoRule.ID), "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second delete status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestImportWatchValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	source := t.TempDir()

	existing := mustCreateRule(t, app, fmt.Sprintf(`{"source_path":%q,"strategy":"copy","library_id":1}`, source))

	cases := []struct {
		name   string
		body   string
		key    string
		status int
	}{
		{
			"relative source",
			`{"source_path":"relative/path","strategy":"copy","library_id":1}`,
			"errors.importWatch.sourceAbsolute",
			http.StatusBadRequest,
		},
		{
			"invalid strategy",
			`{"source_path":"/tmp/x","strategy":"move","library_id":1}`,
			"",
			http.StatusUnprocessableEntity,
		},
		{
			"library and target together",
			fmt.Sprintf(`{"source_path":%q,"strategy":"copy","library_id":1,"target_path":%q}`, t.TempDir(), t.TempDir()),
			"errors.importWatch.targetConflict",
			http.StatusBadRequest,
		},
		{
			"custom target without kind",
			fmt.Sprintf(`{"source_path":%q,"strategy":"copy","target_path":%q}`, t.TempDir(), t.TempDir()),
			"errors.importWatch.targetKindRequired",
			http.StatusBadRequest,
		},
		{
			"auto route without kind",
			fmt.Sprintf(`{"source_path":%q,"strategy":"copy"}`, t.TempDir()),
			"errors.importWatch.routeKindRequired",
			http.StatusBadRequest,
		},
		{
			"duplicate source",
			fmt.Sprintf(`{"source_path":%q,"strategy":"copy","library_id":2}`, source),
			"errors.importWatch.sourceDuplicate",
			http.StatusBadRequest,
		},
		{
			"relative target",
			fmt.Sprintf(`{"source_path":%q,"strategy":"copy","kind":"movie","target_path":"relative/out"}`, t.TempDir()),
			"errors.importWatch.targetAbsolute",
			http.StatusBadRequest,
		},
		{
			"missing library",
			fmt.Sprintf(`{"source_path":%q,"strategy":"copy","library_id":999999}`, t.TempDir()),
			"errors.importWatch.libraryMissing",
			http.StatusNotFound,
		},
		{
			"source inside library root",
			`{"source_path":"/media/acceptance/movies/sub","strategy":"copy","library_id":1}`,
			"errors.importWatch.sourceOverlapsLibrary",
			http.StatusBadRequest,
		},
	}
	for _, tc := range cases {
		rec := doRequest(t, app, http.MethodPost, "/api/v1/import-watch", tc.body, nil, admin...)
		if rec.Code != tc.status {
			t.Fatalf("%s status=%d want=%d body=%s", tc.name, rec.Code, tc.status, rec.Body.String())
		}
		if tc.key == "" {
			continue
		}
		_, msg, key := errorFields(t, rec)
		if key != tc.key {
			t.Fatalf("%s message_key=%q want=%q body=%s", tc.name, key, tc.key, rec.Body.String())
		}
		if msg == "" || msg == tc.key {
			t.Fatalf("%s message not localized: %q", tc.name, msg)
		}
	}

	// A second custom rule of the same kind is rejected with the rendered text.
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/import-watch", fmt.Sprintf(
		`{"source_path":%q,"strategy":"copy","kind":"tv","target_path":%q}`,
		t.TempDir(), filepath.Join(t.TempDir(), "out")), nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("custom rule status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/import-watch", fmt.Sprintf(
		`{"source_path":%q,"strategy":"copy","kind":"tv","target_path":%q}`,
		t.TempDir(), filepath.Join(t.TempDir(), "out")), nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate custom status=%d body=%s", rec.Code, rec.Body.String())
	}
	_, msg, key := errorFields(t, rec)
	if key != "errors.importWatch.customRuleExists" {
		t.Fatalf("custom duplicate key=%q body=%s", key, rec.Body.String())
	}
	if !strings.Contains(msg, "剧集") {
		t.Fatalf("custom duplicate message not rendered: %q", msg)
	}

	// The English locale renders the same key in English.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/import-watch",
		`{"source_path":"relative/path","strategy":"copy"}`, map[string]string{"Accept-Language": "en"}, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("en relative status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, msg, _ := errorFields(t, rec); msg != "The source directory must be an absolute path" {
		t.Fatalf("en message=%q", msg)
	}

	// Updating a missing rule is 404.
	if rec := doRequest(t, app, http.MethodPut, "/api/v1/import-watch/999999", fmt.Sprintf(
		`{"source_path":%q,"strategy":"copy","library_id":1}`, t.TempDir()), nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("update missing status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = existing
}

func TestImportWatchEntriesList(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	source := t.TempDir()
	other := t.TempDir()
	rule := mustCreateRule(t, app, fmt.Sprintf(`{"source_path":%q,"strategy":"copy","library_id":1}`, source))

	insertEntry(t, app, filepath.Join(source, "Direct.One.mkv"), "imported", 3)
	insertEntry(t, app, filepath.Join(source, "Direct.Two.mkv"), "pending", 0)
	insertEntry(t, app, filepath.Join(source, "Season 1", "Nested.mkv"), "failed", 0)
	insertEntry(t, app, filepath.Join(other, "Elsewhere.mkv"), "failed", 0)

	rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/import-watch/%d/entries", rule.ID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("entries status=%d body=%s", rec.Code, rec.Body.String())
	}
	var view struct {
		Counts  map[string]int `json:"counts"`
		Entries []struct {
			ID              int64    `json:"id"`
			Name            string   `json:"name"`
			EntryPath       string   `json:"entry_path"`
			Status          string   `json:"status"`
			ImportedCount   int      `json:"imported_count"`
			AttemptedAt     string   `json:"attempted_at"`
			UnresolvedFiles []string `json:"unresolved_files"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(mustJSON(t, rec.Body.Bytes()), &view); err != nil {
		t.Fatalf("decode entries: %v", err)
	}
	if len(view.Entries) != 2 {
		t.Fatalf("entries=%+v", view.Entries)
	}
	for _, entry := range view.Entries {
		if entry.Name != filepath.Base(entry.EntryPath) {
			t.Fatalf("name=%q entry_path=%q", entry.Name, entry.EntryPath)
		}
		if entry.UnresolvedFiles == nil {
			t.Fatalf("unresolved_files should be an empty list: %+v", entry)
		}
		if entry.AttemptedAt == "" {
			t.Fatalf("attempted_at empty: %+v", entry)
		}
	}
	if view.Counts["imported"] != 1 || view.Counts["pending"] != 1 || view.Counts["failed"] != 0 {
		t.Fatalf("counts=%v", view.Counts)
	}

	// Status filter narrows the rows but keeps the full counts.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/import-watch/%d/entries?status=imported", rule.ID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(mustJSON(t, rec.Body.Bytes()), &view); err != nil {
		t.Fatalf("decode filtered: %v", err)
	}
	if len(view.Entries) != 1 || view.Entries[0].Status != "imported" || view.Entries[0].ImportedCount != 3 {
		t.Fatalf("filtered entries=%+v", view.Entries)
	}
	if view.Counts["imported"] != 1 || view.Counts["pending"] != 1 {
		t.Fatalf("filtered counts=%v", view.Counts)
	}

	// An unknown status is a 422 like the frozen enum.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/import-watch/%d/entries?status=bogus", rule.ID), "", nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A missing rule is 404.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/import-watch/999999/entries", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing rule entries status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestImportWatchEntryIgnoreRestore(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	source := t.TempDir()
	mustCreateRule(t, app, fmt.Sprintf(`{"source_path":%q,"strategy":"copy","library_id":1}`, source))

	pendingPath := filepath.Join(source, "Pending.mkv")
	pendingID := insertEntry(t, app, pendingPath, "pending", 0)
	if _, err := app.DB.SQL.Exec(`UPDATE ingest_entry SET fingerprint = 'abc:1:99' WHERE id = ?`, pendingID); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/ignore", pendingID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("ignore status=%d body=%s", rec.Code, rec.Body.String())
	}
	if body := decodeJSON(t, rec); body["message"] != i18n.T("zh-Hans", "settings.importWatch.ignored", nil) {
		t.Fatalf("ignore message=%v", body["message"])
	}
	ignored := dataMap(t, rec)
	if ignored["status"] != "ignored" {
		t.Fatalf("ignore status=%v", ignored["status"])
	}
	msg, _ := ignored["message"].(string)
	if !strings.Contains(msg, "已手动忽略") {
		t.Fatalf("ignore message=%q", msg)
	}
	var storedRef, storedMessage string
	if err := app.DB.SQL.QueryRow(`SELECT message, message_ref FROM ingest_entry WHERE id = ?`, pendingID).
		Scan(&storedMessage, &storedRef); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(storedRef, "library.ingest.ignoredManually") {
		t.Fatalf("message_ref=%q", storedRef)
	}

	// The English reader gets the English conclusion from the same stored row.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/import-watch/%d/entries", sourceRuleID(t, app, source)), "", map[string]string{"Accept-Language": "en"}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("en entries status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Ignored manually") {
		t.Fatalf("en conclusion not localized: %s", rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/restore", pendingID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	restored := dataMap(t, rec)
	if restored["status"] != "pending" {
		t.Fatalf("restore status=%v", restored["status"])
	}
	var fingerprint string
	if err := app.DB.SQL.QueryRow(`SELECT fingerprint FROM ingest_entry WHERE id = ?`, pendingID).Scan(&fingerprint); err != nil {
		t.Fatal(err)
	}
	if fingerprint != "" {
		t.Fatalf("restore must clear the fingerprint, got %q", fingerprint)
	}

	// An imported entry rejects all three actions.
	importedID := insertEntry(t, app, filepath.Join(source, "Done.mkv"), "imported", 1)
	for _, action := range []string{"ignore", "restore", "claim"} {
		body := ""
		if action == "claim" {
			body = `{"tmdb_id":300}`
		}
		rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/%s", importedID, action), body, nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s imported status=%d body=%s", action, rec.Code, rec.Body.String())
		}
		_, msg, key := errorFields(t, rec)
		want := map[string]string{
			"ignore":  "errors.ingest.importedIgnore",
			"restore": "errors.ingest.importedRestore",
			"claim":   "errors.ingest.importedClaim",
		}[action]
		if key != want {
			t.Fatalf("%s key=%q want=%q", action, key, want)
		}
		if msg == "" {
			t.Fatalf("%s message empty", action)
		}
	}

	// A missing entry is 404 for all three.
	for _, action := range []string{"ignore", "restore", "claim"} {
		body := ""
		if action == "claim" {
			body = `{"tmdb_id":300}`
		}
		rec := doRequest(t, app, http.MethodPost, "/api/v1/import-watch/entries/999999/"+action, body, nil, admin...)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s missing status=%d body=%s", action, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != "errors.ingest.entryMissing" {
			t.Fatalf("%s missing key=%q", action, key)
		}
	}
}

// sourceRuleID looks a rule up by source path for locale-switching assertions.
func sourceRuleID(t *testing.T, app *App, source string) int64 {
	t.Helper()
	var id int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM import_watch WHERE source_path = ?`, source).Scan(&id); err != nil {
		t.Fatalf("rule for %q: %v", source, err)
	}
	return id
}

func TestImportWatchClaim(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	source := t.TempDir()
	rule := mustCreateRule(t, app, fmt.Sprintf(`{"source_path":%q,"strategy":"copy","library_id":1}`, source))

	// Entry missing -> 404.
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/import-watch/entries/999999/claim", `{"tmdb_id":300}`, nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("missing entry status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Missing tmdb_id -> 422.
	entryPath := filepath.Join(source, "Some.Movie.2020.1080p.mkv")
	entryID := insertEntry(t, app, entryPath, "pending", 0)
	if err := os.WriteFile(entryPath, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/claim", entryID), `{}`, nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing tmdb_id status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Rule deleted -> 400 ruleRemoved.
	if rec := doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/import-watch/%d", rule.ID), "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("delete rule status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/claim", entryID), `{"tmdb_id":300}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rule removed status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.ingest.ruleRemoved" {
		t.Fatalf("rule removed key=%q body=%s", key, rec.Body.String())
	}

	// Source entry gone -> 400 sourceMissing.
	rule = mustCreateRule(t, app, fmt.Sprintf(`{"source_path":%q,"strategy":"copy","library_id":1}`, source))
	if err := os.Remove(entryPath); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/claim", entryID), `{"tmdb_id":300}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("source missing status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.ingest.sourceMissing" {
		t.Fatalf("source missing key=%q body=%s", key, rec.Body.String())
	}

	// Still downloading (marker file inside the entry) -> 400 stillDownloading.
	// Python's _snapshot only sees markers inside the entry itself.
	if err := os.MkdirAll(entryPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entryPath, "video.mkv"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(entryPath, "video.mkv.!qb")
	if err := os.WriteFile(marker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/claim", entryID), `{"tmdb_id":300}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("still downloading status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.ingest.stillDownloading" {
		t.Fatalf("still downloading key=%q body=%s", key, rec.Body.String())
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	// Collection entry needs an explicit file when several are unresolved.
	if _, err := app.DB.SQL.Exec(`UPDATE ingest_entry SET unresolved_files = '["a.mkv","b.mkv"]' WHERE id = ?`, entryID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/claim", entryID), `{"tmdb_id":300}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("collection file required status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.ingest.collectionFileRequired" {
		t.Fatalf("collection key=%q body=%s", key, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/claim", entryID), `{"tmdb_id":300,"entry_file":"zzz.mkv"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("file not unclaimed status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.ingest.fileNotUnclaimed" {
		t.Fatalf("file not unclaimed key=%q body=%s", key, rec.Body.String())
	}

	// Happy path: the claim persists the identity and does not error.
	if _, err := app.DB.SQL.Exec(`UPDATE ingest_entry SET unresolved_files = '[]' WHERE id = ?`, entryID); err != nil {
		t.Fatal(err)
	}
	fake := newFakeTMDB(t)
	fake.addMovie(300, "Claimed Movie", 2020)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/claim", entryID), `{"tmdb_id":300}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := dataMap(t, rec)
	if view["status"] != "pending" {
		t.Fatalf("claim status=%v", view["status"])
	}
	if msg, _ := view["message"].(string); !strings.Contains(msg, "已认领") {
		t.Fatalf("claim message=%q", msg)
	}
	var claimedTMDB int64
	var claimedKind string
	if err := app.DB.SQL.QueryRow(`SELECT claimed_tmdb_id, claimed_kind FROM ingest_entry WHERE id = ?`, entryID).
		Scan(&claimedTMDB, &claimedKind); err != nil {
		t.Fatal(err)
	}
	if claimedTMDB != 300 || claimedKind != "movie" {
		t.Fatalf("claimed=%d/%q", claimedTMDB, claimedKind)
	}

	// Claiming a collection file records it in claimed_files only.
	if _, err := app.DB.SQL.Exec(`UPDATE ingest_entry SET unresolved_files = '["a.mkv"]', claimed_tmdb_id = NULL, claimed_kind = NULL WHERE id = ?`, entryID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/claim", entryID), `{"tmdb_id":300,"entry_file":"a.mkv"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("collection claim status=%d body=%s", rec.Code, rec.Body.String())
	}
	var claimedFiles string
	if err := app.DB.SQL.QueryRow(`SELECT claimed_files FROM ingest_entry WHERE id = ?`, entryID).Scan(&claimedFiles); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(claimedFiles, "a.mkv") || !strings.Contains(claimedFiles, "300") {
		t.Fatalf("claimed_files=%q", claimedFiles)
	}

	// A single unresolved file may be claimed without naming it (Python's
	// `file = file or unresolved[0]`).
	if _, err := app.DB.SQL.Exec(`UPDATE ingest_entry SET claimed_files = NULL WHERE id = ?`, entryID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/claim", entryID), `{"tmdb_id":300}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("implicit collection claim status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := app.DB.SQL.QueryRow(`SELECT claimed_files FROM ingest_entry WHERE id = ?`, entryID).Scan(&claimedFiles); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(claimedFiles, "a.mkv") {
		t.Fatalf("implicit claimed_files=%q", claimedFiles)
	}
}

// TestImportWatchEntryActionsDriveJobs covers the job side of the ledger
// actions: claim/restore wake a blocked ingest job in place, ignore cancels it.
func TestImportWatchEntryActionsDriveJobs(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	source := t.TempDir()
	mustCreateRule(t, app, fmt.Sprintf(`{"source_path":%q,"strategy":"copy","library_id":1}`, source))

	jobs.RegisterHandler(jobs.HandlerDef{JobType: "test.ingest.blocked",
		Handler: func(c *jobs.Context, input map[string]any) (map[string]any, error) {
			return nil, &jobs.ControlError{Kind: "blocked", Code: "NEED_IDENTITY", MessageKey: "activity.jobs.queued"}
		}})

	entryPath := filepath.Join(source, "Job.Movie.2020.mkv")
	entryID := insertEntry(t, app, entryPath, "pending", 0)
	if err := os.WriteFile(entryPath, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	blockedJob := func() string {
		job, _, err := app.Jobs.Create(context.Background(), jobs.CreateArgs{
			JobType: "test.ingest.blocked",
			Resources: []jobs.ResourceRef{{
				ResourceType: "ingest_entry",
				ResourceID:   strconv.FormatInt(entryID, 10),
				Relation:     "context",
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			cur, err := app.Jobs.Get(context.Background(), job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if cur != nil && cur.Status == jobs.Blocked {
				return job.ID
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("job %s never blocked", job.ID)
		return ""
	}
	hasEvent := func(jobID, eventType string) bool {
		evs, err := app.Jobs.Events(context.Background(), jobID, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range evs {
			if ev.EventType == eventType {
				return true
			}
		}
		return false
	}

	fake := newFakeTMDB(t)
	fake.addMovie(300, "Claimed Movie", 2020)

	claimJob := blockedJob()
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/claim", entryID), `{"tmdb_id":300}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !hasEvent(claimJob, "unblocked") {
		t.Fatalf("claim did not wake the blocked job %s", claimJob)
	}

	restoreJob := blockedJob()
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/restore", entryID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !hasEvent(restoreJob, "unblocked") {
		t.Fatalf("restore did not wake the blocked job %s", restoreJob)
	}

	ignoreJob := blockedJob()
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/import-watch/entries/%d/ignore", entryID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("ignore status=%d body=%s", rec.Code, rec.Body.String())
	}
	cur, err := app.Jobs.Get(context.Background(), ignoreJob)
	if err != nil {
		t.Fatal(err)
	}
	if cur == nil || cur.Status != jobs.Cancelled {
		t.Fatalf("ignore left job %s in %v, want cancelled", ignoreJob, cur)
	}
}

func TestImportWatchEntriesDoNotLeakNestedRules(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	parent := t.TempDir()
	child := filepath.Join(parent, "child")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	parentRule := mustCreateRule(t, app, fmt.Sprintf(`{"source_path":%q,"strategy":"copy","library_id":1}`, parent))
	childRule := mustCreateRule(t, app, fmt.Sprintf(`{"source_path":%q,"strategy":"copy","library_id":2}`, child))

	insertEntry(t, app, filepath.Join(child, "Inner.mkv"), "pending", 0)
	insertEntry(t, app, filepath.Join(parent, "Outer.mkv"), "pending", 0)

	countFor := func(ruleID int64) int {
		rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/import-watch/%d/entries", ruleID), "", nil, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("entries status=%d body=%s", rec.Code, rec.Body.String())
		}
		var view struct {
			Entries []json.RawMessage `json:"entries"`
		}
		if err := json.Unmarshal(mustJSON(t, rec.Body.Bytes()), &view); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return len(view.Entries)
	}
	if got := countFor(parentRule.ID); got != 1 {
		t.Fatalf("parent entries=%d want 1", got)
	}
	if got := countFor(childRule.ID); got != 1 {
		t.Fatalf("child entries=%d want 1", got)
	}
}
