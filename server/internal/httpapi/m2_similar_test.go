package httpapi

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"testing"
)

type similarMetaOpts struct {
	Genres    []int
	Countries []string
	Language  string
	Studios   []string
	SeriesKey *string
	Rating    *string
	Runtime   *int
}

func intPtr(v int) *int { return &v }

func insertSimilarLibrary(t *testing.T, app *App, name, kind string, excludeFromHome bool, accessMode string, adminVisible bool) int64 {
	t.Helper()
	now := testDBNow()
	toInt := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	res, err := app.DB.SQL.Exec(`INSERT INTO library (created_at, updated_at, name, kind, root_paths, is_default, exclude_from_home, access_mode, admin_visible)
VALUES (?, ?, ?, ?, '[]', 0, ?, ?, ?)`, now, now, name, kind, toInt(excludeFromHome), accessMode, toInt(adminVisible))
	if err != nil {
		t.Fatalf("insert library: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func insertSimilarItem(t *testing.T, app *App, libraryID int64, kind, title string, year int) int64 {
	t.Helper()
	id := insertTmdbItem(t, app, libraryID, title, year)
	if kind != "movie" {
		if _, err := app.DB.SQL.Exec(`UPDATE media_item SET kind = ? WHERE id = ?`, kind, id); err != nil {
			t.Fatalf("set item kind: %v", err)
		}
	}
	mid := id
	insertLibraryFile(t, app, libraryID, &mid, fmt.Sprintf("/media/similar/%d.mkv", id), 1024, "mkv", nil)
	return id
}

func insertSimilarMeta(t *testing.T, app *App, itemID int64, opts similarMetaOpts) {
	t.Helper()
	genres := opts.Genres
	if genres == nil {
		genres = []int{}
	}
	countries := opts.Countries
	if countries == nil {
		countries = []string{}
	}
	studios := opts.Studios
	if studios == nil {
		studios = []string{}
	}
	genresJSON, err := json.Marshal(genres)
	if err != nil {
		t.Fatal(err)
	}
	countriesJSON, err := json.Marshal(countries)
	if err != nil {
		t.Fatal(err)
	}
	studiosJSON, err := json.Marshal(studios)
	if err != nil {
		t.Fatal(err)
	}
	var language, seriesKey, rating, runtime any
	if opts.Language != "" {
		language = opts.Language
	}
	if opts.SeriesKey != nil {
		seriesKey = *opts.SeriesKey
	}
	if opts.Rating != nil {
		rating = *opts.Rating
	}
	if opts.Runtime != nil {
		runtime = *opts.Runtime
	}
	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO media_metadata (created_at, updated_at, media_item_id, genres, genre_ids, origin_countries, original_language, studios, directors, cast, scrape_language, series_key, content_rating, runtime_minutes)
VALUES (?, ?, ?, '[]', ?, ?, ?, ?, '[]', '[]', 'zh-Hans', ?, ?, ?)`,
		now, now, itemID, string(genresJSON), string(countriesJSON), language, string(studiosJSON), seriesKey, rating, runtime); err != nil {
		t.Fatalf("insert media_metadata: %v", err)
	}
}

func similarPersonID(t *testing.T, app *App, tmdbPersonID int64) int64 {
	t.Helper()
	var id int64
	err := app.DB.SQL.QueryRow(`SELECT id FROM person WHERE tmdb_person_id = ?`, tmdbPersonID).Scan(&id)
	if err == nil {
		return id
	}
	if err != sql.ErrNoRows {
		t.Fatalf("select person: %v", err)
	}
	now := testDBNow()
	res, err := app.DB.SQL.Exec(`INSERT INTO person (created_at, updated_at, tmdb_person_id, name) VALUES (?, ?, ?, ?)`,
		now, now, tmdbPersonID, fmt.Sprintf("Person %d", tmdbPersonID))
	if err != nil {
		t.Fatalf("insert person: %v", err)
	}
	id, _ = res.LastInsertId()
	return id
}

func addSimilarCredit(t *testing.T, app *App, itemID, tmdbPersonID int64, department string, order int) {
	t.Helper()
	personID := similarPersonID(t, app, tmdbPersonID)
	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO media_item_person (created_at, updated_at, media_item_id, person_id, department, credit_order)
VALUES (?, ?, ?, ?, ?, ?)`, now, now, itemID, personID, department, order); err != nil {
		t.Fatalf("insert media_item_person: %v", err)
	}
}

func clearSimilarSeedItems(t *testing.T, app *App) {
	t.Helper()
	if _, err := app.DB.SQL.Exec(`DELETE FROM library_file WHERE id IN (1, 2)`); err != nil {
		t.Fatalf("clear seed library_file: %v", err)
	}
}

func getSimilarViews(t *testing.T, app *App, libraryID, itemID int64, query string, cookies ...*http.Cookie) []map[string]any {
	t.Helper()
	target := fmt.Sprintf("/api/v1/libraries/%d/items/%d/similar%s", libraryID, itemID, query)
	rec := doRequest(t, app, http.MethodGet, target, "", nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("similar status=%d body=%s", rec.Code, rec.Body.String())
	}
	var views []map[string]any
	if err := json.Unmarshal(mustJSON(t, rec.Body.Bytes()), &views); err != nil {
		t.Fatalf("decode similar: %v body=%s", err, rec.Body.String())
	}
	return views
}

func similarTitles(views []map[string]any) []string {
	titles := make([]string, 0, len(views))
	for _, v := range views {
		titles = append(titles, v["title"].(string))
	}
	return titles
}

func similarTitleSet(views []map[string]any) []string {
	titles := similarTitles(views)
	sort.Strings(titles)
	return titles
}

func TestSimilarRankingAndFilters(t *testing.T) {
	app := newAcceptanceTestApp(t)
	clearSimilarSeedItems(t, app)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	target := insertSimilarItem(t, app, 1, "movie", "Target", 2020)
	insertSimilarMeta(t, app, target, similarMetaOpts{
		Genres: []int{18, 80}, Countries: []string{"CN"}, Language: "zh", Rating: strPtr("PG"),
	})
	addSimilarCredit(t, app, target, 1, "director", 0)
	addSimilarCredit(t, app, target, 2, "cast", 0)
	addSimilarCredit(t, app, target, 3, "cast", 1)

	sameLead := insertSimilarItem(t, app, 1, "movie", "Same Lead", 2015)
	insertSimilarMeta(t, app, sameLead, similarMetaOpts{
		Genres: []int{18, 80}, Countries: []string{"CN"}, Language: "zh",
	})
	addSimilarCredit(t, app, sameLead, 2, "cast", 0)

	sameDirector := insertSimilarItem(t, app, 1, "movie", "Same Director", 2015)
	insertSimilarMeta(t, app, sameDirector, similarMetaOpts{
		Genres: []int{18}, Countries: []string{"CN"}, Language: "zh",
	})
	addSimilarCredit(t, app, sameDirector, 1, "director", 0)

	onlyDrama := insertSimilarItem(t, app, 1, "movie", "Only Drama", 1990)
	insertSimilarMeta(t, app, onlyDrama, similarMetaOpts{
		Genres: []int{18}, Countries: []string{"US"}, Language: "en",
	})

	animation := insertSimilarItem(t, app, 1, "movie", "Animation", 2020)
	insertSimilarMeta(t, app, animation, similarMetaOpts{
		Genres: []int{16, 80}, Countries: []string{"CN"}, Language: "zh",
	})
	addSimilarCredit(t, app, animation, 1, "director", 0)

	comedy := insertSimilarItem(t, app, 1, "movie", "Comedy", 2020)
	insertSimilarMeta(t, app, comedy, similarMetaOpts{
		Genres: []int{35}, Countries: []string{"CN"}, Language: "zh",
	})

	trashed := insertSimilarItem(t, app, 1, "movie", "Trashed", 2020)
	insertSimilarMeta(t, app, trashed, similarMetaOpts{
		Genres: []int{18, 80}, Countries: []string{"CN"}, Language: "zh",
	})
	addSimilarCredit(t, app, trashed, 1, "director", 0)
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET state = 'trashed' WHERE media_item_id = ?`, trashed); err != nil {
		t.Fatal(err)
	}

	unidentified := insertSimilarItem(t, app, 1, "movie", "Unidentified", 2020)
	insertSimilarMeta(t, app, unidentified, similarMetaOpts{
		Genres: []int{18, 80}, Countries: []string{"CN"}, Language: "zh",
	})
	addSimilarCredit(t, app, unidentified, 1, "director", 0)
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET unidentified_code = 'review' WHERE media_item_id = ?`, unidentified); err != nil {
		t.Fatal(err)
	}

	wrongKind := insertSimilarItem(t, app, 1, "tv", "Wrong Kind", 2020)
	insertSimilarMeta(t, app, wrongKind, similarMetaOpts{
		Genres: []int{18, 80}, Countries: []string{"CN"}, Language: "zh",
	})
	addSimilarCredit(t, app, wrongKind, 1, "director", 0)

	noMeta := insertSimilarItem(t, app, 1, "movie", "No Meta", 2020)
	addSimilarCredit(t, app, noMeta, 1, "director", 0)

	want := []string{"Same Lead", "Same Director", "Only Drama"}
	for name, cookies := range map[string][]*http.Cookie{"admin": admin, "member": member} {
		views := getSimilarViews(t, app, 1, target, "", cookies...)
		if got := similarTitles(views); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s titles=%v want %v body=%v", name, got, want, views)
		}
		for _, view := range views {
			if view["library_id"].(float64) != 1 {
				t.Fatalf("%s library_id=%v", name, view["library_id"])
			}
			if view["media_item_id"].(float64) == float64(target) {
				t.Fatalf("%s included target itself", name)
			}
		}
	}

	if got := similarTitles(getSimilarViews(t, app, 1, target, "?limit=1", admin...)); !reflect.DeepEqual(got, []string{"Same Lead"}) {
		t.Fatalf("limit=1 titles=%v", got)
	}
	if got := similarTitles(getSimilarViews(t, app, 1, target, "?limit=2", admin...)); !reflect.DeepEqual(got, []string{"Same Lead", "Same Director"}) {
		t.Fatalf("limit=2 titles=%v", got)
	}
}

func TestSimilarSeriesAndValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	clearSimilarSeedItems(t, app)
	admin := adminCookies(t, app)

	target := insertSimilarItem(t, app, 1, "movie", "Series Target", 2020)
	insertSimilarMeta(t, app, target, similarMetaOpts{
		Genres: []int{18}, SeriesKey: strPtr("tmdb:1"),
	})
	sameSeries := insertSimilarItem(t, app, 1, "movie", "Same Series", 2020)
	insertSimilarMeta(t, app, sameSeries, similarMetaOpts{
		Genres: []int{35}, SeriesKey: strPtr("tmdb:1"),
	})
	otherDrama := insertSimilarItem(t, app, 1, "movie", "Other Drama", 2020)
	insertSimilarMeta(t, app, otherDrama, similarMetaOpts{Genres: []int{18}})

	if got := similarTitles(getSimilarViews(t, app, 1, target, "", admin...)); !reflect.DeepEqual(got, []string{"Same Series", "Other Drama"}) {
		t.Fatalf("default titles=%v", got)
	}
	for _, query := range []string{"?exclude_series=true", "?exclude_series=1", "?exclude_series=yes", "?exclude_series=on"} {
		if got := similarTitles(getSimilarViews(t, app, 1, target, query, admin...)); !reflect.DeepEqual(got, []string{"Other Drama"}) {
			t.Fatalf("%s titles=%v", query, got)
		}
	}
	for _, query := range []string{"?exclude_series=false", "?exclude_series=0", "?exclude_series=no", "?exclude_series=off"} {
		if got := similarTitles(getSimilarViews(t, app, 1, target, query, admin...)); !reflect.DeepEqual(got, []string{"Same Series", "Other Drama"}) {
			t.Fatalf("%s titles=%v", query, got)
		}
	}

	if rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/1/items/%d/similar", target), "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon status=%d body=%s", rec.Code, rec.Body.String())
	}

	validationCases := []struct {
		query string
		typ   string
		loc   string
	}{
		{"?limit=0", "greater_than_equal", "query.limit"},
		{"?limit=31", "less_than_equal", "query.limit"},
		{"?limit=abc", "int_parsing", "query.limit"},
		{"?limit=", "int_parsing", "query.limit"},
		{"?exclude_series=maybe", "bool_parsing", "query.exclude_series"},
		{"?exclude_series=", "bool_parsing", "query.exclude_series"},
	}
	for _, tc := range validationCases {
		rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/1/items/%d/similar%s", target, tc.query), "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s status=%d body=%s", tc.query, rec.Code, rec.Body.String())
		}
		details := validationDetailList(t, rec)
		if len(details) != 1 || details[0]["type"] != tc.typ || detailLocation(details[0]) != tc.loc {
			t.Fatalf("%s details=%v", tc.query, details)
		}
	}

	if got := getSimilarViews(t, app, 1, 999999, "", admin...); len(got) != 0 {
		t.Fatalf("nonexistent item views=%v", got)
	}
	photo := insertSimilarItem(t, app, 1, "photo", "Photo Item", 2020)
	if got := getSimilarViews(t, app, 1, photo, "", admin...); len(got) != 0 {
		t.Fatalf("photo item views=%v", got)
	}
	noMeta := insertSimilarItem(t, app, 1, "movie", "Missing Metadata", 2020)
	if got := getSimilarViews(t, app, 1, noMeta, "", admin...); len(got) != 0 {
		t.Fatalf("missing metadata views=%v", got)
	}
}

func TestSimilarLibraryScopeAndVisibility(t *testing.T) {
	app := newAcceptanceTestApp(t)
	clearSimilarSeedItems(t, app)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	excludedLib := insertSimilarLibrary(t, app, "Excluded Home", "movie", true, "everyone", true)
	selectedLib := insertSimilarLibrary(t, app, "Selected Movies", "movie", false, "selected", true)

	target := insertSimilarItem(t, app, 1, "movie", "Scope Target", 2020)
	insertSimilarMeta(t, app, target, similarMetaOpts{Genres: []int{18}})
	addSimilarCredit(t, app, target, 1, "director", 0)

	visibleCandidate := insertSimilarItem(t, app, 1, "movie", "Visible Candidate", 2020)
	insertSimilarMeta(t, app, visibleCandidate, similarMetaOpts{Genres: []int{18}})
	addSimilarCredit(t, app, visibleCandidate, 1, "director", 0)

	excludedCandidate := insertSimilarItem(t, app, excludedLib, "movie", "Excluded Home Candidate", 2020)
	insertSimilarMeta(t, app, excludedCandidate, similarMetaOpts{Genres: []int{18}})
	addSimilarCredit(t, app, excludedCandidate, 1, "director", 0)

	privateCandidate := insertSimilarItem(t, app, selectedLib, "movie", "Private Candidate", 2020)
	insertSimilarMeta(t, app, privateCandidate, similarMetaOpts{Genres: []int{18}})
	addSimilarCredit(t, app, privateCandidate, 1, "director", 0)

	privateTarget := insertSimilarItem(t, app, selectedLib, "movie", "Private Target", 2020)
	insertSimilarMeta(t, app, privateTarget, similarMetaOpts{Genres: []int{18}})

	scrapePrivate := insertTmdbItem(t, app, selectedLib, "Scrape Private", 2020)
	noLedgerNoScrape := insertTmdbItem(t, app, 1, "No Ledger", 2020)
	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET scrape_library_id = NULL WHERE id = ?`, noLedgerNoScrape); err != nil {
		t.Fatal(err)
	}

	// Home-scope excludes libraries marked exclude_from_home; admin still sees selected libs.
	if got := similarTitleSet(getSimilarViews(t, app, 1, target, "", admin...)); !reflect.DeepEqual(got, []string{"Private Candidate", "Private Target", "Visible Candidate"}) {
		t.Fatalf("admin lib1 titles=%v", got)
	}
	if got := similarTitleSet(getSimilarViews(t, app, 1, target, "", member...)); !reflect.DeepEqual(got, []string{"Visible Candidate"}) {
		t.Fatalf("member lib1 titles=%v", got)
	}

	// Current library is unioned into the scope even when excluded from home.
	if got := similarTitleSet(getSimilarViews(t, app, excludedLib, target, "", member...)); !reflect.DeepEqual(got, []string{"Excluded Home Candidate", "Visible Candidate"}) {
		t.Fatalf("member excluded-lib titles=%v", got)
	}
	if got := similarTitleSet(getSimilarViews(t, app, excludedLib, target, "", admin...)); !reflect.DeepEqual(got, []string{"Excluded Home Candidate", "Private Candidate", "Private Target", "Visible Candidate"}) {
		t.Fatalf("admin excluded-lib titles=%v", got)
	}
	if got := similarTitleSet(getSimilarViews(t, app, selectedLib, target, "", admin...)); !reflect.DeepEqual(got, []string{"Private Candidate", "Private Target", "Visible Candidate"}) {
		t.Fatalf("admin selected-lib titles=%v", got)
	}

	// Invisible library.
	rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d/items/%d/similar", selectedLib, target), "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("member invisible lib status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.configMissing" {
		t.Fatalf("member invisible lib key=%q", key)
	}

	// Item only present in a library invisible to the member.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/1/items/%d/similar", privateTarget), "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("member invisible item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemMissing" {
		t.Fatalf("member invisible item key=%q", key)
	}
	if got := getSimilarViews(t, app, 1, privateTarget, "", admin...); len(got) == 0 {
		t.Fatalf("admin visible item expected candidates, got empty")
	}

	// No ledger row: fall back to scrape_library_id.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/1/items/%d/similar", scrapePrivate), "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("member scrape-lib item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemMissing" {
		t.Fatalf("member scrape-lib item key=%q", key)
	}
	if got := getSimilarViews(t, app, 1, scrapePrivate, "", admin...); len(got) != 0 {
		t.Fatalf("admin scrape-lib item views=%v", got)
	}
	// No ledger and no scrape library: visible to everyone, no metadata -> empty.
	if got := getSimilarViews(t, app, 1, noLedgerNoScrape, "", member...); len(got) != 0 {
		t.Fatalf("no-ledger item views=%v", got)
	}
	if got := getSimilarViews(t, app, 1, noLedgerNoScrape, "", admin...); len(got) != 0 {
		t.Fatalf("admin no-ledger item views=%v", got)
	}
}

func TestSimilarContentLimit(t *testing.T) {
	app := newAcceptanceTestApp(t)
	clearSimilarSeedItems(t, app)
	if _, err := app.DB.SQL.Exec(`UPDATE member SET content_age_limit = 12, allow_unrated = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	target := insertSimilarItem(t, app, 1, "movie", "Limit Target", 2020)
	insertSimilarMeta(t, app, target, similarMetaOpts{Genres: []int{18}, Rating: strPtr("PG")})

	allowed := insertSimilarItem(t, app, 1, "movie", "Allowed PG", 2020)
	insertSimilarMeta(t, app, allowed, similarMetaOpts{Genres: []int{18}, Rating: strPtr("PG")})
	unrated := insertSimilarItem(t, app, 1, "movie", "Unrated", 2020)
	insertSimilarMeta(t, app, unrated, similarMetaOpts{Genres: []int{18}})
	restricted := insertSimilarItem(t, app, 1, "movie", "Restricted R", 2020)
	insertSimilarMeta(t, app, restricted, similarMetaOpts{Genres: []int{18}, Rating: strPtr("R")})
	numeric := insertSimilarItem(t, app, 1, "movie", "Numeric 12", 2020)
	insertSimilarMeta(t, app, numeric, similarMetaOpts{Genres: []int{18}, Rating: strPtr("12")})
	fsk12 := insertSimilarItem(t, app, 1, "movie", "FSK 12", 2020)
	insertSimilarMeta(t, app, fsk12, similarMetaOpts{Genres: []int{18}, Rating: strPtr("FSK12")})

	if got := similarTitleSet(getSimilarViews(t, app, 1, target, "", member...)); !reflect.DeepEqual(got, []string{"Allowed PG", "Numeric 12"}) {
		t.Fatalf("member allow_unrated=0 titles=%v", got)
	}

	if _, err := app.DB.SQL.Exec(`UPDATE member SET allow_unrated = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	member = memberCookies(t, app)
	if got := similarTitleSet(getSimilarViews(t, app, 1, target, "", member...)); !reflect.DeepEqual(got, []string{"Allowed PG", "Numeric 12", "Unrated"}) {
		t.Fatalf("member allow_unrated=1 titles=%v", got)
	}

	if got := similarTitleSet(getSimilarViews(t, app, 1, target, "", admin...)); !reflect.DeepEqual(got, []string{"Allowed PG", "FSK 12", "Numeric 12", "Restricted R", "Unrated"}) {
		t.Fatalf("admin titles=%v", got)
	}

	// Target above the viewer's limit is hidden (404), admin remains unrestricted.
	highTarget := insertSimilarItem(t, app, 1, "movie", "High Target", 2020)
	insertSimilarMeta(t, app, highTarget, similarMetaOpts{Genres: []int{18}, Rating: strPtr("R")})
	rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/1/items/%d/similar", highTarget), "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("member restricted target status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemMissing" {
		t.Fatalf("member restricted target key=%q", key)
	}
	if got := getSimilarViews(t, app, 1, highTarget, "", admin...); len(got) == 0 {
		t.Fatalf("admin restricted target expected candidates")
	}

	// Unrated target follows allow_unrated.
	unratedTarget := insertSimilarItem(t, app, 1, "movie", "Unrated Target", 2020)
	insertSimilarMeta(t, app, unratedTarget, similarMetaOpts{Genres: []int{18}})
	if got := getSimilarViews(t, app, 1, unratedTarget, "", member...); len(got) == 0 {
		t.Fatalf("member allow_unrated=1 expected candidates")
	}
	if _, err := app.DB.SQL.Exec(`UPDATE member SET allow_unrated = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	member = memberCookies(t, app)
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/1/items/%d/similar", unratedTarget), "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("member unrated target status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemMissing" {
		t.Fatalf("member unrated target key=%q", key)
	}

	// Target visibility uses normalized rating age (FSK12 == 12), while candidate
	// filtering mirrors Python's raw ratings_at_or_below SQL set (FSK12 excluded).
	fskTarget := insertSimilarItem(t, app, 1, "movie", "FSK Target", 2020)
	insertSimilarMeta(t, app, fskTarget, similarMetaOpts{Genres: []int{18}, Rating: strPtr("FSK12")})
	if got := similarTitleSet(getSimilarViews(t, app, 1, fskTarget, "", member...)); !reflect.DeepEqual(got, []string{"Allowed PG", "Limit Target", "Numeric 12"}) {
		t.Fatalf("member FSK target titles=%v", got)
	}
}

func TestSimilarTVKindAndEpisodeFormat(t *testing.T) {
	app := newAcceptanceTestApp(t)
	clearSimilarSeedItems(t, app)
	admin := adminCookies(t, app)

	target := insertSimilarItem(t, app, 2, "tv", "TV Target", 2020)
	insertSimilarMeta(t, app, target, similarMetaOpts{Genres: []int{35, 18}, Runtime: intPtr(22)})

	shortEp := insertSimilarItem(t, app, 2, "tv", "Short Ep", 2020)
	insertSimilarMeta(t, app, shortEp, similarMetaOpts{Genres: []int{35, 18}, Runtime: intPtr(25)})
	longEp := insertSimilarItem(t, app, 2, "tv", "Long Ep", 2020)
	insertSimilarMeta(t, app, longEp, similarMetaOpts{Genres: []int{35, 18}, Runtime: intPtr(60)})
	movieIntruder := insertSimilarItem(t, app, 2, "movie", "Movie Intruder", 2020)
	insertSimilarMeta(t, app, movieIntruder, similarMetaOpts{Genres: []int{35, 18}, Runtime: intPtr(25)})

	if got := similarTitles(getSimilarViews(t, app, 2, target, "", admin...)); !reflect.DeepEqual(got, []string{"Short Ep", "Long Ep"}) {
		t.Fatalf("tv titles=%v", got)
	}
}
