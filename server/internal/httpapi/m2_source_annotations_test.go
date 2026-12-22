package httpapi

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func insertAnnotationFile(t *testing.T, app *App, libraryID, itemID int64, season, episode int, filePath string, size int64, mediaSource *string, manual bool, state string) int64 {
	t.Helper()
	now := testDBNow()
	if state == "" {
		state = "in_place"
	}
	var source any
	if mediaSource != nil {
		source = *mediaSource
	}
	var manualValue int
	if manual {
		manualValue = 1
	}
	res, err := app.DB.SQL.Exec(`INSERT INTO library_file (created_at, updated_at, library_id, media_item_id,
  season_number, episode_number, file_path, size_bytes, container, source, state, local_bytes,
  external_subtitles, media_source, media_source_manual)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'mkv', 'scanned', ?, 1, '[]', ?, ?)`,
		now, now, libraryID, itemID, season, episode, filePath, size, state, source, manualValue)
	if err != nil {
		t.Fatalf("insert annotation file: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func annotationFileState(t *testing.T, app *App, id int64) (sql.NullString, bool) {
	t.Helper()
	var source sql.NullString
	var manual int64
	if err := app.DB.SQL.QueryRow(`SELECT media_source, media_source_manual FROM library_file WHERE id = ?`, id).Scan(&source, &manual); err != nil {
		t.Fatalf("read annotation file %d: %v", id, err)
	}
	return source, manual != 0
}

func validationDetailList(t *testing.T, rec *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	body := decodeJSON(t, rec)
	if body["code"] != "VALIDATION_ERROR" {
		t.Fatalf("code=%v body=%s", body["code"], rec.Body.String())
	}
	raw, ok := body["details"].([]any)
	if !ok {
		t.Fatalf("details is not a list: %s", rec.Body.String())
	}
	out := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		out = append(out, entry.(map[string]any))
	}
	return out
}

func detailLocation(entry map[string]any) string {
	parts := make([]string, 0, 3)
	for _, raw := range entry["location"].([]any) {
		parts = append(parts, raw.(string))
	}
	return strings.Join(parts, ".")
}

func TestMediaSourceAnnotationCandidatesAndUpdate(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	itemID := insertTmdbItem(t, app, 1, "Annotation Show", 2024)
	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET kind = 'tv' WHERE id = ?`, itemID); err != nil {
		t.Fatal(err)
	}
	otherItemID := insertTmdbItem(t, app, 1, "Other Show", 2024)

	hdtv := "HDTV"
	webdl := "WEB-DL"
	manualEp1 := insertAnnotationFile(t, app, 1, itemID, 1, 1, "/media/tv/Show/S01E01.a.mkv", 300, &hdtv, true, "")
	unknownEp1 := insertAnnotationFile(t, app, 1, itemID, 1, 1, "/media/tv/Show/S01E01.mkv", 100, nil, false, "")
	unknownEp2 := insertAnnotationFile(t, app, 1, itemID, 1, 2, "/media/tv/Show/S01E02.mkv", 200, nil, false, "")
	knownEp2 := insertAnnotationFile(t, app, 1, itemID, 1, 2, "/media/tv/Show/S01E02.known.mkv", 250, &webdl, false, "")
	missingEp3 := insertAnnotationFile(t, app, 1, itemID, 1, 3, "/media/tv/Show/S01E03.mkv", 400, nil, false, "missing")
	otherSeason := insertAnnotationFile(t, app, 1, itemID, 2, 1, "/media/tv/Show/S02E01.mkv", 500, nil, false, "")
	otherItem := insertAnnotationFile(t, app, 1, otherItemID, 1, 1, "/media/tv/Other/S01E01.mkv", 600, nil, false, "")

	rec := doRequest(t, app, http.MethodGet,
		fmt.Sprintf("/api/v1/libraries/media-source-annotations/candidates?media_item_id=%d&season_number=1", itemID),
		"", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("candidates status=%d body=%s", rec.Code, rec.Body.String())
	}
	var views []map[string]any
	if err := json.Unmarshal(mustJSON(t, rec.Body.Bytes()), &views); err != nil {
		t.Fatalf("decode candidates: %v", err)
	}
	if len(views) != 3 {
		t.Fatalf("candidates=%v want 3", views)
	}
	order := []int64{manualEp1, unknownEp1, unknownEp2}
	for i, wantID := range order {
		if int64(views[i]["file_id"].(float64)) != wantID {
			t.Fatalf("candidate[%d]=%v want id %d", i, views[i], wantID)
		}
	}
	if views[0]["file_name"] != "S01E01.a.mkv" || views[0]["episode_number"].(float64) != 1 ||
		views[0]["size_bytes"].(float64) != 300 || views[0]["media_source"] != "HDTV" ||
		views[0]["media_source_manual"] != true {
		t.Fatalf("manual candidate=%v", views[0])
	}
	if views[1]["file_name"] != "S01E01.mkv" || views[1]["media_source"] != nil ||
		views[1]["media_source_manual"] != false {
		t.Fatalf("unknown candidate=%v", views[1])
	}
	if views[2]["episode_number"].(float64) != 2 || views[2]["size_bytes"].(float64) != 200 {
		t.Fatalf("second episode candidate=%v", views[2])
	}

	// Season defaults to 0 and an item with no season-0 files yields [].
	rec = doRequest(t, app, http.MethodGet,
		fmt.Sprintf("/api/v1/libraries/media-source-annotations/candidates?media_item_id=%d", itemID),
		"", nil, admin...)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("default season status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Annotate the whole season as Blu-ray.
	body := fmt.Sprintf(`{"media_item_id":%d,"season_number":1,"media_source":"Blu-ray"}`, itemID)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/media-source-annotations", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("annotate status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["files"].(float64) != 3 || data["snapshots"].(float64) != 0 {
		t.Fatalf("annotate data=%v", data)
	}
	if msg := decodeJSON(t, rec)["message"]; msg != "已将 3 个文件的片源标注为 Blu-ray，并刷新 0 个单元的质量快照" {
		t.Fatalf("annotate message=%q", msg)
	}
	for _, id := range order {
		source, manual := annotationFileState(t, app, id)
		if !source.Valid || source.String != "Blu-ray" || !manual {
			t.Fatalf("file %d source=%v manual=%v", id, source, manual)
		}
	}
	if source, manual := annotationFileState(t, app, knownEp2); !source.Valid || source.String != "WEB-DL" || manual {
		t.Fatalf("known non-manual file was changed: %v manual=%v", source, manual)
	}
	for _, id := range []int64{missingEp3, otherSeason, otherItem} {
		if source, manual := annotationFileState(t, app, id); source.Valid || manual {
			t.Fatalf("out-of-scope file %d was changed: %v manual=%v", id, source, manual)
		}
	}

	// Manual rows stay in the candidate pool; known parsed rows stay out.
	rec = doRequest(t, app, http.MethodGet,
		fmt.Sprintf("/api/v1/libraries/media-source-annotations/candidates?media_item_id=%d&season_number=1", itemID),
		"", nil, admin...)
	if err := json.Unmarshal(mustJSON(t, rec.Body.Bytes()), &views); err != nil {
		t.Fatalf("decode candidates after annotate: %v", err)
	}
	if len(views) != 3 {
		t.Fatalf("candidates after annotate=%v", views)
	}
	for _, view := range views {
		if view["media_source"] != "Blu-ray" || view["media_source_manual"] != true {
			t.Fatalf("annotated candidate=%v", view)
		}
	}

	// Repeating the same annotation is idempotent.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/media-source-annotations", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("repeat annotate status=%d body=%s", rec.Code, rec.Body.String())
	}
	if data = dataMap(t, rec); data["files"].(float64) != 3 {
		t.Fatalf("repeat data=%v", data)
	}

	// Changing the manual value (WEB-DL -> WEBRip) updates manual rows again.
	body = fmt.Sprintf(`{"media_item_id":%d,"season_number":1,"media_source":"WEBRip"}`, itemID)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/media-source-annotations", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("reannotate status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, id := range order {
		source, manual := annotationFileState(t, app, id)
		if !source.Valid || source.String != "WEBRip" || !manual {
			t.Fatalf("file %d after reannotate source=%v manual=%v", id, source, manual)
		}
	}
	if source, manual := annotationFileState(t, app, knownEp2); !source.Valid || source.String != "WEB-DL" || manual {
		t.Fatalf("known non-manual file changed after reannotate: %v manual=%v", source, manual)
	}

	// user-lowest renders the localized label in both locales.
	body = fmt.Sprintf(`{"media_item_id":%d,"season_number":1,"media_source":"user-lowest"}`, itemID)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/media-source-annotations", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("user-lowest status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeJSON(t, rec)["message"]; msg != "已将 3 个文件的片源标注为 最低档（人工标注），并刷新 0 个单元的质量快照" {
		t.Fatalf("user-lowest zh message=%q", msg)
	}
	if source, manual := annotationFileState(t, app, unknownEp1); !source.Valid || source.String != "user-lowest" || !manual {
		t.Fatalf("user-lowest stored source=%v manual=%v", source, manual)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/media-source-annotations", body,
		map[string]string{"Accept-Language": "en"}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("user-lowest en status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeJSON(t, rec)["message"]; msg != "Marked the release source for 3 files as Lowest quality (manually marked) and refreshed quality snapshots for 0 units" {
		t.Fatalf("user-lowest en message=%q", msg)
	}
}

func TestMediaSourceAnnotationErrorsAndAuth(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	// Missing item is a localized 404 with the id parameter.
	body := `{"media_item_id":999999,"season_number":0,"media_source":"WEB-DL"}`
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/media-source-annotations", body, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing item status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, key := errorFields(t, rec)
	if code != "RESOURCE_NOT_FOUND" || key != "errors.library.itemIdMissing" || msg != "条目不存在：id=999999" {
		t.Fatalf("missing item code=%q key=%q msg=%q", code, key, msg)
	}
	if params, _ := decodeJSON(t, rec)["params"].(map[string]any); params["id"].(float64) != 999999 {
		t.Fatalf("missing item params=%v", params)
	}
	rec = doRequest(t, app, http.MethodGet,
		"/api/v1/libraries/media-source-annotations/candidates?media_item_id=999999&season_number=0",
		"", nil, admin...)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("missing item candidates status=%d body=%s", rec.Code, rec.Body.String())
	}

	// GET query validation.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/media-source-annotations/candidates", "", nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing query status=%d body=%s", rec.Code, rec.Body.String())
	}
	details := validationDetailList(t, rec)
	if len(details) != 1 || details[0]["type"] != "missing" || detailLocation(details[0]) != "query.media_item_id" {
		t.Fatalf("missing query details=%v", details)
	}
	for _, tc := range []struct {
		url string
		typ string
		loc string
	}{
		{"/api/v1/libraries/media-source-annotations/candidates?media_item_id=abc", "int_parsing", "query.media_item_id"},
		{"/api/v1/libraries/media-source-annotations/candidates?media_item_id=1&season_number=-1", "greater_than_equal", "query.season_number"},
		{"/api/v1/libraries/media-source-annotations/candidates?media_item_id=1&season_number=abc", "int_parsing", "query.season_number"},
	} {
		rec = doRequest(t, app, http.MethodGet, tc.url, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s status=%d body=%s", tc.url, rec.Code, rec.Body.String())
		}
		details = validationDetailList(t, rec)
		if len(details) != 1 || details[0]["type"] != tc.typ || detailLocation(details[0]) != tc.loc {
			t.Fatalf("%s details=%v", tc.url, details)
		}
	}

	// POST body validation.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/media-source-annotations", `{}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty body status=%d body=%s", rec.Code, rec.Body.String())
	}
	details = validationDetailList(t, rec)
	if len(details) != 3 {
		t.Fatalf("empty body details=%v", details)
	}
	for i, field := range []string{"media_item_id", "season_number", "media_source"} {
		if details[i]["type"] != "missing" || detailLocation(details[i]) != "body."+field {
			t.Fatalf("empty body detail[%d]=%v want missing body.%s", i, details[i], field)
		}
	}
	for _, tc := range []struct {
		name string
		body string
		typ  string
		loc  string
	}{
		{"negative season", `{"media_item_id":1,"season_number":-1,"media_source":"WEB-DL"}`, "greater_than_equal", "body.season_number"},
		{"bad literal", `{"media_item_id":1,"season_number":0,"media_source":"DVD"}`, "literal_error", "body.media_source"},
		{"non-string literal", `{"media_item_id":1,"season_number":0,"media_source":5}`, "literal_error", "body.media_source"},
		{"non-int item", `{"media_item_id":"x","season_number":0,"media_source":"WEB-DL"}`, "int_type", "body.media_item_id"},
	} {
		rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/media-source-annotations", tc.body, nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s status=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
		details = validationDetailList(t, rec)
		if len(details) != 1 || details[0]["type"] != tc.typ || detailLocation(details[0]) != tc.loc {
			t.Fatalf("%s details=%v", tc.name, details)
		}
		if tc.typ == "literal_error" && !strings.Contains(details[0]["message"].(string), "Remux") {
			t.Fatalf("%s literal message=%v", tc.name, details[0]["message"])
		}
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/media-source-annotations", `not json`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid json status=%d body=%s", rec.Code, rec.Body.String())
	}
	if details = validationDetailList(t, rec); len(details) != 1 || details[0]["type"] != "json_invalid" {
		t.Fatalf("invalid json details=%v", details)
	}

	// Admin-only routes: members are forbidden and anonymous callers are 401.
	candidatesURL := "/api/v1/libraries/media-source-annotations/candidates?media_item_id=1&season_number=0"
	rec = doRequest(t, app, http.MethodGet, candidatesURL, "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member candidates status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/media-source-annotations",
		`{"media_item_id":1,"season_number":0,"media_source":"WEB-DL"}`, nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member annotate status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, candidatesURL, "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon candidates status=%d body=%s", rec.Code, rec.Body.String())
	}
}
