package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestM4PeopleShow(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestSeedPersons(t, app)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	now := "2026-01-01 00:00:00.000000"

	// A second credit for Leo (tv, cast order 0) to check ordering across kinds.
	if _, err := app.DB.SQL.Exec(`INSERT INTO media_item_person (created_at, updated_at, id, media_item_id, person_id, department, character, credit_order)
VALUES (?, ?, 4, 2, 1, 'cast', 'Host', 0)`, now, now); err != nil {
		t.Fatal(err)
	}
	// An item with no library_file rows (orphan) is excluded from credits.
	if _, err := app.DB.SQL.Exec(`INSERT INTO media_item (id, created_at, updated_at, kind, tmdb_id, title, original_title, year, aliases, source, external_id)
VALUES (3, ?, ?, 'movie', 301, '无文件电影', 'No File Movie', 2019, '[]', 'tmdb', '301')`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO media_item_person (created_at, updated_at, id, media_item_id, person_id, department, character, credit_order)
VALUES (?, ?, 5, 3, 1, 'cast', 'Cameo', 3)`, now, now); err != nil {
		t.Fatal(err)
	}
	// Person only present in the tv library (used for visibility/worksMissing).
	if _, err := app.DB.SQL.Exec(`INSERT INTO person (created_at, updated_at, id, tmdb_person_id, name, original_name, profile_path)
VALUES (?, ?, 4, 104, '剧集演员', NULL, NULL)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO media_item_person (created_at, updated_at, id, media_item_id, person_id, department, character, credit_order)
VALUES (?, ?, 6, 2, 4, 'cast', NULL, 1)`, now, now); err != nil {
		t.Fatal(err)
	}
	// Person whose only credit is the fileless orphan item (used for worksMissing).
	if _, err := app.DB.SQL.Exec(`INSERT INTO person (created_at, updated_at, id, tmdb_person_id, name, original_name, profile_path)
VALUES (?, ?, 5, 105, '孤儿演员', NULL, NULL)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO media_item_person (created_at, updated_at, id, media_item_id, person_id, department, character, credit_order)
VALUES (?, ?, 7, 3, 5, 'cast', NULL, 0)`, now, now); err != nil {
		t.Fatal(err)
	}

	// Local poster and avatar assets take precedence over TMDB.
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET poster_file = '1/poster.jpg' WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	posterPath := filepath.Join(app.Cfg.MetadataDir, "images", "1", "poster.jpg")
	if err := os.MkdirAll(filepath.Dir(posterPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(posterPath, []byte("poster"), 0o644); err != nil {
		t.Fatal(err)
	}
	avatarPath := filepath.Join(app.Cfg.MetadataDir, "people", "original", "p1", "p1.jpg")
	if err := os.MkdirAll(filepath.Dir(avatarPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(avatarPath, []byte("avatar"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/people/101", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("people show status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["tmdb_person_id"] != float64(101) || data["name"] != "莱昂纳多·迪卡普里奥" ||
		data["original_name"] != "Leonardo DiCaprio" || data["avatar_url"] != "/images/people/original/p1/p1.jpg" {
		t.Fatalf("person view=%s", jsonString(data))
	}
	credits := data["credits"].([]any)
	if len(credits) != 2 {
		t.Fatalf("credits len=%d: %s", len(credits), jsonString(credits))
	}
	// cast order 0 (tv) -> cast order 1 (movie); fileless item is excluded.
	first := credits[0].(map[string]any)
	if first["media_item_id"] != float64(2) || first["kind"] != "tv" || first["tmdb_id"] != float64(200) ||
		first["title"] != "测试剧集" || first["year"] != float64(2024) || first["library_id"] != float64(2) ||
		first["department"] != "cast" || first["character"] != "Host" {
		t.Fatalf("first credit=%s", jsonString(first))
	}
	second := credits[1].(map[string]any)
	if second["media_item_id"] != float64(1) || second["kind"] != "movie" || second["tmdb_id"] != float64(300) ||
		second["title"] != "某电影" || second["year"] != float64(2020) || second["library_id"] != float64(1) ||
		second["character"] != "Dom Cobb" {
		t.Fatalf("second credit=%s", jsonString(second))
	}
	poster, _ := second["poster_url"].(string)
	if !strings.HasPrefix(poster, "/images/assets/1/poster.jpg?v=") {
		t.Fatalf("poster_url=%v", second["poster_url"])
	}
	for _, raw := range credits {
		if raw.(map[string]any)["media_item_id"] == float64(3) {
			t.Fatalf("fileless credit leaked: %s", jsonString(raw))
		}
	}

	// Reader-language title translation falls back to the primary title.
	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET title_translations = '{"en-US":"Some Movie EN"}' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	en := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/people/101", "", map[string]string{"Accept-Language": "en"}, admin...))
	enCredits := en["credits"].([]any)
	if got := enCredits[1].(map[string]any)["title"]; got != "Some Movie EN" {
		t.Fatalf("translated title=%v", got)
	}
	zh := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/people/101", "", map[string]string{"Accept-Language": "zh-CN"}, admin...))
	if got := zh["credits"].([]any)[1].(map[string]any)["title"]; got != "某电影" {
		t.Fatalf("zh title=%v", got)
	}

	// Director-only person (Nolan) is returned with department director.
	director := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/people/102", "", nil, admin...))
	dirCredits := director["credits"].([]any)
	if len(dirCredits) != 1 || dirCredits[0].(map[string]any)["department"] != "director" ||
		dirCredits[0].(map[string]any)["character"] != nil {
		t.Fatalf("director credits=%s", jsonString(dirCredits))
	}

	// Member without access to the tv library sees only the movie credit.
	if _, err := app.DB.SQL.Exec(`UPDATE library SET access_mode = 'selected' WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	memberData := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/people/101", "", nil, member...))
	memberCredits := memberData["credits"].([]any)
	if len(memberCredits) != 1 {
		t.Fatalf("member credits=%s", jsonString(memberCredits))
	}
	for _, raw := range memberCredits {
		if raw.(map[string]any)["library_id"] == float64(2) {
			t.Fatalf("hidden library leaked: %s", jsonString(raw))
		}
	}
	// Person only in the hidden library is worksMissing for the member, visible for admin.
	missingRec := doRequest(t, app, http.MethodGet, "/api/v1/people/104", "", nil, member...)
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("member worksMissing status=%d body=%s", missingRec.Code, missingRec.Body.String())
	}
	if _, _, key := errorFields(t, missingRec); key != "errors.people.worksMissing" {
		t.Fatalf("worksMissing key=%q", key)
	}
	adminTV := doRequest(t, app, http.MethodGet, "/api/v1/people/104", "", nil, admin...)
	if adminTV.Code != http.StatusOK {
		t.Fatalf("admin tv person status=%d body=%s", adminTV.Code, adminTV.Body.String())
	}
	// Person with only a fileless orphan credit is worksMissing even for admin.
	orphanRec := doRequest(t, app, http.MethodGet, "/api/v1/people/105", "", nil, admin...)
	if orphanRec.Code != http.StatusNotFound {
		t.Fatalf("orphan person status=%d body=%s", orphanRec.Code, orphanRec.Body.String())
	}
	if _, _, key := errorFields(t, orphanRec); key != "errors.people.worksMissing" {
		t.Fatalf("orphan worksMissing key=%q", key)
	}

	// Unknown person and invalid id.
	unknown := doRequest(t, app, http.MethodGet, "/api/v1/people/999999", "", nil, admin...)
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown person status=%d body=%s", unknown.Code, unknown.Body.String())
	}
	if _, _, key := errorFields(t, unknown); key != "errors.people.missing" {
		t.Fatalf("missing key=%q", key)
	}
	bad := doRequest(t, app, http.MethodGet, "/api/v1/people/abc", "", nil, admin...)
	if bad.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad id status=%d body=%s", bad.Code, bad.Body.String())
	}
	if body := decodeJSON(t, bad); body["code"] != "VALIDATION_ERROR" {
		t.Fatalf("bad id body=%s", bad.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/people/101", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status=%d", rec.Code)
	}
}
