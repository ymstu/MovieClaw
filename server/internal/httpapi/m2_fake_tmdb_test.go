package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/jobs"
)

// fakeTMDB is a self-contained TMDB stand-in for the M2 scrape tests. It serves
// only what the identification chain and the scrape pipeline actually request,
// and records the calls so a test can assert the chain really ran.
type fakeTMDB struct {
	server *httptest.Server
	mu     sync.Mutex
	calls  []string
	// movies maps a TMDB id to its payload; tv shows use shows.
	movies map[int64]map[string]any
	shows  map[int64]map[string]any
	// searchResults maps a normalized query to the ids to return.
	searchResults map[string][]int64
	// imageBytes is served for every /t/p/... request.
	imageBytes []byte
	failFetch  bool
}

func newFakeTMDB(t testing.TB) *fakeTMDB {
	t.Helper()
	f := &fakeTMDB{
		movies:        map[int64]map[string]any{},
		shows:         map[int64]map[string]any{},
		searchResults: map[string][]int64{},
		// Minimal JPEG magic: enough for the format check.
		imageBytes: []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	t.Setenv("TMDB_API_KEY", "m2-test-key")
	t.Setenv("TMDB_API_BASE_URL", f.server.URL)
	t.Setenv("TMDB_IMAGE_BASE_URL", f.server.URL+"/t/p")
	return f
}

func (f *fakeTMDB) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls = append(f.calls, r.URL.Path)
	fail := f.failFetch
	f.mu.Unlock()

	if strings.HasPrefix(r.URL.Path, "/t/p/") {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(f.imageBytes)
		return
	}
	if r.URL.Query().Get("api_key") != "m2-test-key" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if fail {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/3")
	segments := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "/configuration/languages":
		_, _ = w.Write([]byte(`[{"iso_639_1":"zh","name":"中文","english_name":"Chinese"}]`))
		return
	case path == "/configuration/countries":
		_, _ = w.Write([]byte(`[{"iso_3166_1":"CN","native_name":"中国","english_name":"China"}]`))
		return
	case len(segments) == 2 && segments[0] == "search":
		f.writeSearch(w, segments[1], r.URL.Query().Get("query"))
		return
	case len(segments) >= 2 && segments[0] == "movie":
		f.writeDetail(w, f.movies, segments)
		return
	case len(segments) >= 2 && segments[0] == "tv":
		f.writeDetail(w, f.shows, segments)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func (f *fakeTMDB) writeSearch(w http.ResponseWriter, kind, query string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pool := f.movies
	if kind == "tv" {
		pool = f.shows
	}
	ids := f.searchResults[strings.ToLower(strings.TrimSpace(query))]
	results := make([]any, 0, len(ids))
	for _, id := range ids {
		entry := pool[id]
		if entry == nil {
			continue
		}
		results = append(results, map[string]any{
			"id": id, "title": entry["title"], "name": entry["name"],
			"original_title": entry["original_title"], "original_name": entry["original_name"],
			"release_date": entry["release_date"], "first_air_date": entry["first_air_date"],
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
}

func (f *fakeTMDB) writeDetail(w http.ResponseWriter, pool map[int64]map[string]any, segments []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var id int64
	if _, err := fmt.Sscan(segments[1], &id); err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	entry := pool[id]
	if entry == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// Season and images sub-resources.
	if len(segments) >= 3 {
		switch segments[2] {
		case "images":
			_ = json.NewEncoder(w).Encode(entry["images"])
			return
		case "external_ids":
			_ = json.NewEncoder(w).Encode(map[string]any{"tvdb_id": entry["tvdb_id"]})
			return
		case "season":
			var number int
			_, _ = fmt.Sscan(segments[3], &number)
			for _, raw := range entry["seasons"].([]any) {
				season := raw.(map[string]any)
				if int(season["season_number"].(int)) == number {
					_ = json.NewEncoder(w).Encode(season)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}
	_ = json.NewEncoder(w).Encode(entry)
}

// addMovie registers a movie payload plus its search entry.
func (f *fakeTMDB) addMovie(id int64, title string, year int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.movies[id] = map[string]any{
		"id": id, "title": title, "original_title": title,
		"release_date": fmt.Sprintf("%d-05-01", year), "runtime": 95,
		"overview": "简介", "status": "Released",
		"genres":             []any{map[string]any{"id": 18, "name": "剧情"}},
		"external_ids":       map[string]any{"imdb_id": "tt0000001"},
		"alternative_titles": map[string]any{"titles": []any{}},
		"translations":       map[string]any{"translations": []any{}},
		"poster_path":        "/fake-poster.jpg",
		"backdrop_path":      "/fake-backdrop.jpg",
		"images": map[string]any{
			"posters": []any{map[string]any{
				"file_path": "/fake-poster.jpg", "width": 1000, "height": 1500,
				"iso_639_1": "zh", "vote_average": 8.0, "vote_count": 10,
			}},
			"backdrops": []any{map[string]any{
				"file_path": "/fake-backdrop.jpg", "width": 1920, "height": 1080,
				"iso_639_1": "", "vote_average": 7.0, "vote_count": 5,
			}},
			"logos": []any{map[string]any{
				"file_path": "/fake-logo.png", "width": 800, "height": 310,
				"iso_639_1": "zh", "vote_average": 6.0, "vote_count": 2,
			}},
		},
	}
	f.searchResults[strings.ToLower(title)] = append(f.searchResults[strings.ToLower(title)], id)
}

// addShow registers a TV payload with one season and its search entry.
func (f *fakeTMDB) addShow(id int64, title string, year int, episodes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	episodeList := make([]any, 0, episodes)
	for i := 1; i <= episodes; i++ {
		episodeList = append(episodeList, map[string]any{
			"episode_number": i, "name": fmt.Sprintf("第 %d 集", i),
			"air_date": fmt.Sprintf("%d-05-%02d", year, i), "runtime": 45,
			"overview": "分集简介", "still_path": fmt.Sprintf("/fake-still-%d.jpg", i),
		})
	}
	f.shows[id] = map[string]any{
		"id": id, "name": title, "original_name": title,
		"first_air_date": fmt.Sprintf("%d-05-01", year),
		"overview":       "剧集简介", "status": "Returning Series",
		"genres":             []any{map[string]any{"id": 18, "name": "剧情"}},
		"external_ids":       map[string]any{"tvdb_id": 900},
		"alternative_titles": map[string]any{"titles": []any{}},
		"translations":       map[string]any{"translations": []any{}},
		"poster_path":        "/fake-poster.jpg",
		"backdrop_path":      "/fake-backdrop.jpg",
		"images": map[string]any{
			"posters":   []any{map[string]any{"file_path": "/fake-poster.jpg", "width": 1000, "height": 1500, "iso_639_1": "zh", "vote_average": 8.0, "vote_count": 10}},
			"backdrops": []any{map[string]any{"file_path": "/fake-backdrop.jpg", "width": 1920, "height": 1080, "iso_639_1": "", "vote_average": 7.0, "vote_count": 5}},
			"logos":     []any{},
		},
		"seasons": []any{map[string]any{
			"season_number": 1, "name": "第 1 季",
			"air_date": fmt.Sprintf("%d-05-01", year), "overview": "第一季",
			"poster_path": "/fake-season-1.jpg", "episodes": episodeList,
			"images": map[string]any{"posters": []any{map[string]any{"file_path": "/fake-season-1.jpg", "width": 1000, "height": 1500, "iso_639_1": "zh"}}},
		}},
	}
	f.searchResults[strings.ToLower(title)] = append(f.searchResults[strings.ToLower(title)], id)
}

func (f *fakeTMDB) callCount(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, call := range f.calls {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeTMDB) setFail(fail bool) {
	f.mu.Lock()
	f.failFetch = fail
	f.mu.Unlock()
}

// libraryFixture points library 1 at a temp root and returns that root.
func libraryFixture(t testing.TB, app *App) string {
	t.Helper()
	root := t.TempDir()
	if _, err := app.DB.SQL.Exec("UPDATE library SET root_paths = ? WHERE id = 1", fmt.Sprintf(`[%q]`, root)); err != nil {
		t.Fatal(err)
	}
	return root
}

// runScanJob enqueues a scan through the API and waits for it to finish.
func runScanJob(t *testing.T, app *App, admin []*http.Cookie, libraryID int64) map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/scan", libraryID), "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("scan status=%d body=%s", rec.Code, rec.Body.String())
	}
	jobID, _ := dataMap(t, rec)["job_id"].(string)
	if jobID == "" {
		t.Fatalf("scan job id missing: %s", rec.Body.String())
	}
	waitRec := doRequest(t, app, http.MethodGet, "/api/v1/jobs/"+jobID+"/wait?wait_seconds=20", "", nil, admin...)
	if waitRec.Code != http.StatusOK {
		t.Fatalf("wait status=%d body=%s", waitRec.Code, waitRec.Body.String())
	}
	return waitForJob(t, app, admin, jobID)
}

// waitForJob blocks until the job leaves the active states and returns its
// result payload.
func waitForJob(t *testing.T, app *App, admin []*http.Cookie, jobID string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := app.Jobs.Get(t.Context(), jobID)
		if err != nil {
			t.Fatalf("get job %s: %v", jobID, err)
		}
		if cur != nil {
			switch cur.Status {
			case jobs.Succeeded:
				if cur.Result == nil {
					return map[string]any{}
				}
				return cur.Result
			case jobs.Failed:
				show := doRequest(t, app, http.MethodGet, "/api/v1/jobs/"+jobID, "", nil, admin...)
				t.Fatalf("job %s failed: %s", jobID, show.Body.String())
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish in time", jobID)
	return nil
}

// scanRow is the subset of library_file the tests assert on.
type scanRow struct {
	ID            int64
	MediaItemID   *int64
	IdentitySrc   *string
	UnidentCode   *string
	UnidentReason *string
	Season        int
	Episode       int
}

func readFileRow(t *testing.T, app *App, path string) scanRow {
	t.Helper()
	var row scanRow
	var mediaItemID, code, reason, ident any
	err := app.DB.SQL.QueryRow(`
SELECT id, media_item_id, identity_source, unidentified_code, unidentified_reason, season_number, episode_number
FROM library_file WHERE file_path = ?`, path).
		Scan(&row.ID, &mediaItemID, &ident, &code, &reason, &row.Season, &row.Episode)
	if err != nil {
		t.Fatalf("read ledger row %s: %v", path, err)
	}
	if v, ok := mediaItemID.(int64); ok {
		row.MediaItemID = &v
	}
	if v, ok := ident.(string); ok {
		row.IdentitySrc = &v
	}
	if v, ok := code.(string); ok {
		row.UnidentCode = &v
	}
	if v, ok := reason.(string); ok {
		row.UnidentReason = &v
	}
	return row
}

func writeVideo(t testing.TB, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return writeMediaFile(t, dir, name, []byte("video-bytes"))
}

func readStringField(t testing.TB, app *App, query string, args ...any) string {
	t.Helper()
	var value string
	if err := app.DB.SQL.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatalf("query %s: %v", query, err)
	}
	return value
}

var _ = filepath.Join
