package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// insertMissingFile writes one library_file row with the given state.
func insertMissingFile(t *testing.T, app *App, libraryID int64, mediaItemID *int64, filePath string, season, episode int, size int64, state string) int64 {
	t.Helper()
	now := testDBNow()
	var mid any
	if mediaItemID != nil {
		mid = *mediaItemID
	}
	res, err := app.DB.SQL.Exec(`INSERT INTO library_file (created_at, updated_at, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, container, video_codec, source, state, local_bytes, external_subtitles)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'mkv', 'h264', 'scanned', ?, 1, '[]')`, now, now, libraryID, mid, season, episode, filePath, size, state)
	if err != nil {
		t.Fatalf("insert library_file: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

// insertSubscription anchors a rules-mode subscription on one media item.
func insertSubscription(t *testing.T, app *App, mediaItemID, libraryID int64) int64 {
	t.Helper()
	now := testDBNow()
	res, err := app.DB.SQL.Exec(`INSERT INTO rule_set (created_at, updated_at, name, is_default, spec, match_rules)
VALUES (?, ?, 'missing test', 0, '{}', '[]')`, now, now)
	if err != nil {
		t.Fatalf("insert rule_set: %v", err)
	}
	ruleSetID, _ := res.LastInsertId()
	res, err = app.DB.SQL.Exec(`INSERT INTO subscription (created_at, updated_at, media_item_id, kind, selected_seasons, follow_future, rule_set_id, status, library_id, selection_mode)
VALUES (?, ?, ?, 'movie', '[]', 0, ?, 'active', ?, 'rules')`, now, now, mediaItemID, ruleSetID, libraryID)
	if err != nil {
		t.Fatalf("insert subscription: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestMissingList(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	posterDir := filepath.Join(app.Cfg.MetadataDir, "images", "poster")
	if err := os.MkdirAll(posterDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(posterDir, "zeta.jpg"), []byte("jpeg"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Two identified items plus one unidentified missing row.
	zetaID := insertTmdbItem(t, app, 1, "Zeta", 2021)
	alphaID := insertTmdbItem(t, app, 1, "Alpha", 1999)
	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET poster_path = '/zeta-poster.jpg' WHERE id = ?`, zetaID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO media_metadata (created_at, updated_at, media_item_id, genres, origin_countries, studios, directors, cast, scrape_language, poster_file)
VALUES (?, ?, ?, '[]', '[]', '[]', '[]', '[]', 'zh-CN', 'poster/zeta.jpg')`, testDBNow(), testDBNow(), zetaID); err != nil {
		t.Fatal(err)
	}

	zetaSeason2 := insertMissingFile(t, app, 1, &zetaID, "/media/acceptance/movies/Zeta/S02E01.mkv", 2, 1, 2048, "missing")
	zetaSeason1 := insertMissingFile(t, app, 1, &zetaID, "/media/acceptance/movies/Zeta/S01E02.mkv", 1, 2, 1024, "missing")
	zetaInPlace := insertMissingFile(t, app, 1, &zetaID, "/media/acceptance/movies/Zeta/S01E01.mkv", 1, 1, 512, "in_place")
	alphaMissing := insertMissingFile(t, app, 1, &alphaID, "/media/acceptance/movies/Alpha/Alpha.mkv", 0, 0, 4096, "missing")
	unidentified := insertMissingFile(t, app, 1, nil, "/media/acceptance/movies/Loose.mkv", 0, 0, 64, "missing")
	// Another library's missing row must not leak into library 1.
	otherLib := insertMissingFile(t, app, 2, &alphaID, "/media/acceptance/tv/Other.mkv", 0, 0, 32, "missing")

	subID := insertSubscription(t, app, zetaID, 1)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/missing", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("missing list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var views []map[string]any
	if err := json.Unmarshal(mustJSON(t, rec.Body.Bytes()), &views); err != nil {
		t.Fatalf("decode missing list: %v", err)
	}
	if len(views) != 2 {
		t.Fatalf("views=%d want 2 body=%s", len(views), rec.Body.String())
	}
	// Sorted by title.
	if views[0]["title"] != "Alpha" || views[1]["title"] != "Zeta" {
		t.Fatalf("title order=%v, %v", views[0]["title"], views[1]["title"])
	}
	if views[0]["media_item_id"].(float64) != float64(alphaID) {
		t.Fatalf("alpha id=%v", views[0]["media_item_id"])
	}
	if views[0]["kind"] != "movie" || views[0]["year"].(float64) != 1999 {
		t.Fatalf("alpha view=%v", views[0])
	}
	if views[0]["subscription_id"] != nil {
		t.Fatalf("alpha subscription_id=%v want null", views[0]["subscription_id"])
	}
	alphaFiles := views[0]["files"].([]any)
	if len(alphaFiles) != 1 {
		t.Fatalf("alpha files=%v", alphaFiles)
	}
	alphaFile := alphaFiles[0].(map[string]any)
	if alphaFile["id"].(float64) != float64(alphaMissing) ||
		alphaFile["file_path"] != "/media/acceptance/movies/Alpha/Alpha.mkv" ||
		alphaFile["size_bytes"].(float64) != 4096 {
		t.Fatalf("alpha file=%v", alphaFile)
	}

	// Zeta: local poster asset wins over the TMDB path, subscription is reported.
	if views[1]["subscription_id"].(float64) != float64(subID) {
		t.Fatalf("zeta subscription_id=%v want %d", views[1]["subscription_id"], subID)
	}
	if views[1]["tmdb_id"] == nil {
		t.Fatalf("zeta tmdb_id missing: %v", views[1])
	}
	poster, _ := views[1]["poster_url"].(string)
	if !strings.HasPrefix(poster, "/images/assets/poster/zeta.jpg?v=") {
		t.Fatalf("zeta poster_url=%q", poster)
	}
	// Files sorted by (season, episode) and only missing rows.
	zetaFiles := views[1]["files"].([]any)
	if len(zetaFiles) != 2 {
		t.Fatalf("zeta files=%v", zetaFiles)
	}
	first := zetaFiles[0].(map[string]any)
	second := zetaFiles[1].(map[string]any)
	if first["id"].(float64) != float64(zetaSeason1) || second["id"].(float64) != float64(zetaSeason2) {
		t.Fatalf("zeta file order=%v then %v", first["id"], second["id"])
	}
	if first["season_number"].(float64) != 1 || first["episode_number"].(float64) != 2 ||
		second["season_number"].(float64) != 2 || second["episode_number"].(float64) != 1 {
		t.Fatalf("zeta season/episode=%v %v", first, second)
	}
	for _, view := range views {
		for _, raw := range view["files"].([]any) {
			id := int64(raw.(map[string]any)["id"].(float64))
			if id == zetaInPlace || id == unidentified || id == otherLib {
				t.Fatalf("non-missing/unidentified/foreign row leaked: %d", id)
			}
		}
	}

	// A missing item without any poster keeps poster_url null.
	alphaPoster := views[0]["poster_url"]
	if alphaPoster != nil {
		t.Fatalf("alpha poster_url=%v want null", alphaPoster)
	}
}

func TestMissingListEmptyAnd404(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/2/missing", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty list status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.TrimSpace(string(mustJSON(t, rec.Body.Bytes()))) != "[]" {
		t.Fatalf("empty list body=%s", rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/999999/missing", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing library status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.configMissing" {
		t.Fatalf("missing library key=%q body=%s", key, rec.Body.String())
	}
}

func TestMissingClear(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	root := t.TempDir()
	zetaID := insertTmdbItem(t, app, 1, "Zeta", 2021)
	alphaID := insertTmdbItem(t, app, 1, "Alpha", 1999)

	zetaPath := filepath.Join(root, "Zeta", "Zeta.mkv")
	alphaPath := filepath.Join(root, "Alpha", "Alpha.mkv")
	keepPath := filepath.Join(root, "Zeta", "Zeta.kept.mkv")
	for _, p := range []string{zetaPath, alphaPath, keepPath} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	insertMissingFile(t, app, 1, &zetaID, zetaPath, 0, 0, 4, "missing")
	insertMissingFile(t, app, 1, &zetaID, filepath.Join(root, "Zeta", "Zeta.2.mkv"), 0, 0, 4, "missing")
	insertMissingFile(t, app, 1, &alphaID, alphaPath, 0, 0, 4, "missing")
	keptID := insertMissingFile(t, app, 1, &zetaID, keepPath, 0, 0, 4, "in_place")
	if err := app.Library.RefreshStats(t.Context(), 1); err != nil {
		t.Fatal(err)
	}

	// Clearing one item only removes that item's missing rows.
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-record-clearances",
		fmt.Sprintf(`{"library_id":1,"media_item_id":%d}`, alphaID), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cleared := dataMap(t, rec)["cleared"].(float64); cleared != 1 {
		t.Fatalf("clear item cleared=%v want 1", cleared)
	}
	if _, err := os.Stat(alphaPath); err != nil {
		t.Fatalf("clear must not touch disk: %v", err)
	}
	var alphaRows int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_file WHERE media_item_id = ? AND state = 'missing'`, alphaID).Scan(&alphaRows); err != nil {
		t.Fatal(err)
	}
	if alphaRows != 0 {
		t.Fatalf("alpha missing rows=%d", alphaRows)
	}
	var zetaRows int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_file WHERE media_item_id = ? AND state = 'missing'`, zetaID).Scan(&zetaRows); err != nil {
		t.Fatal(err)
	}
	if zetaRows != 2 {
		t.Fatalf("zeta missing rows=%d want 2", zetaRows)
	}

	// Clearing the whole library removes the rest and refreshes the stats.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-record-clearances", `{"library_id":1}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear library status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cleared := dataMap(t, rec)["cleared"].(float64); cleared != 2 {
		t.Fatalf("clear library cleared=%v want 2", cleared)
	}
	if msg, _ := decodeJSON(t, rec)["message"].(string); !strings.Contains(msg, "2") {
		t.Fatalf("clear message=%q", msg)
	}
	var missingCount, fileCount, keptRows int
	if err := app.DB.SQL.QueryRow(`SELECT stats_missing_count, stats_file_count FROM library WHERE id = 1`).
		Scan(&missingCount, &fileCount); err != nil {
		t.Fatal(err)
	}
	if missingCount != 0 {
		t.Fatalf("stats_missing_count=%d want 0", missingCount)
	}
	// The seeded acceptance library already has one in_place file; the missing
	// rows never counted and the in_place row survives.
	if fileCount != 2 {
		t.Fatalf("stats_file_count=%d want 2", fileCount)
	}
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_file WHERE id = ?`, keptID).Scan(&keptRows); err != nil {
		t.Fatal(err)
	}
	if keptRows != 1 {
		t.Fatalf("in_place row removed by clear")
	}

	// Second call finds nothing.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-record-clearances", `{"library_id":1}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("second clear status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cleared := dataMap(t, rec)["cleared"].(float64); cleared != 0 {
		t.Fatalf("second clear cleared=%v want 0", cleared)
	}

	// Missing library -> 404.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-record-clearances", `{"library_id":999999}`, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing library clear status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.configMissing" {
		t.Fatalf("missing library clear key=%q", key)
	}

	// library_id is required and must be an integer.
	for _, body := range []string{`{}`, `{"library_id":"abc"}`, `{"library_id":1,"media_item_id":"abc"}`} {
		rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-record-clearances", body, nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("payload %s status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}
}

// treeSnapshot lists the relative paths of everything under root.
func treeSnapshot(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func TestMissingClearDoesNotTouchDisk(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	root := t.TempDir()
	itemID := insertTmdbItem(t, app, 1, "Disk Safe", 2020)
	paths := []string{
		filepath.Join(root, "Movie", "Movie.mkv"),
		filepath.Join(root, "Movie", "Extras", "Making Of.mkv"),
		filepath.Join(root, "Show", "Season 1", "S01E01.mkv"),
	}
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("payload"), 0o644); err != nil {
			t.Fatal(err)
		}
		insertMissingFile(t, app, 1, &itemID, p, 0, 0, 7, "missing")
	}
	before := treeSnapshot(t, root)

	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-record-clearances", `{"library_id":1}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cleared := dataMap(t, rec)["cleared"].(float64); cleared != float64(len(paths)) {
		t.Fatalf("cleared=%v want %d", cleared, len(paths))
	}

	after := treeSnapshot(t, root)
	if len(before) != len(after) {
		t.Fatalf("disk changed: before=%v after=%v", before, after)
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("disk changed at %d: %q -> %q", i, before[i], after[i])
		}
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("file %s gone after clear: %v", p, err)
		}
	}
}
