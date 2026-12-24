package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func putJSON(t *testing.T, app *App, target, body string, cookies []*http.Cookie) map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodPut, target, body, nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT %s status=%d body=%s", target, rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func TestUIPreferencesDefaultsAndFloatFormatting(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/ui/preferences", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"transparency":0.49`, `"brightness":-0.36`, `"depth":28.0`, `"blur":13.0`, `"dark":0.69`, `"min_rating":0.0`} {
		if !strings.Contains(body, want) {
			t.Fatalf("default preferences missing %s: %s", want, body)
		}
	}
	data := dataMap(t, rec)
	if data["language"] != "auto" || data["theme"] != "silver" || data["theme_desktop"] != nil || data["theme_mobile"] != nil {
		t.Fatalf("default prefs=%v", data)
	}
	sidebar := data["sidebar"].(map[string]any)
	if sidebar["transparency"] != 0.49 || sidebar["brightness"] != -0.36 || sidebar["depth"] != 28.0 {
		t.Fatalf("sidebar=%v", sidebar)
	}
	nav := data["nav"].(map[string]any)
	if order, ok := nav["order"].([]any); !ok || len(order) != 0 || nav["hidden"] != nil {
		t.Fatalf("nav=%v", nav)
	}
	home := data["home"].(map[string]any)
	if rows, ok := home["rows"].([]any); !ok || len(rows) != 0 {
		t.Fatalf("home=%v", home)
	}
	badges := data["poster_badges"].(map[string]any)
	if badges["rating"] != false || badges["hover_only"] != false || badges["min_rating"] != 0.0 {
		t.Fatalf("badges=%v", badges)
	}
	if reels := data["reels"].(map[string]any); reels["use_clips"] != false {
		t.Fatalf("reels=%v", reels)
	}
}

func TestUIPreferencesUnknownFieldsAndPersistence(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	data := putJSON(t, app, "/api/v1/ui/preferences",
		`{"sidebar":{"transparency":0.6,"brightness":0.2,"future_knob":1},"search":{"poster_mode":true},"future_page":{}}`, admin)
	sidebar := data["sidebar"].(map[string]any)
	if sidebar["transparency"] != 0.6 || sidebar["depth"] != 28.0 {
		t.Fatalf("sidebar=%v", sidebar)
	}
	if _, ok := data["search"]; ok {
		t.Fatalf("unknown group leaked: %v", data)
	}
	if _, ok := data["future_page"]; ok {
		t.Fatalf("unknown group leaked: %v", data)
	}

	data = putJSON(t, app, "/api/v1/ui/preferences", `{}`, admin)
	if data["sidebar"].(map[string]any)["transparency"] != 0.49 || data["language"] != "auto" {
		t.Fatalf("empty PUT should reset defaults: %v", data)
	}

	data = putJSON(t, app, "/api/v1/ui/preferences", `{"sidebar":{"transparency":0.6,"brightness":0.2,"depth":60.0}}`, admin)
	saved := data["sidebar"].(map[string]any)
	if saved["depth"] != 60.0 {
		t.Fatalf("sidebar saved=%v", saved)
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/ui/preferences", "", nil, admin...)
	if dataMap(t, rec)["sidebar"].(map[string]any)["depth"] != 60.0 {
		t.Fatalf("sidebar not persisted: %s", rec.Body.String())
	}
}

func TestUIPreferencesRangeValidationNoPartialWrite(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	invalid := []string{
		`{"sidebar":{"transparency":1.5,"brightness":0.0}}`,
		`{"sidebar":{"transparency":0.0,"brightness":-2}}`,
		`{"sidebar":{"depth":5}}`,
		`{"sidebar":{"depth":120}}`,
		`{"scrim":{"blur":-1}}`,
		`{"scrim":{"blur":50}}`,
		`{"scrim":{"dark":-0.1}}`,
		`{"scrim":{"dark":1.5}}`,
		`{"poster_badges":{"rating":true,"min_rating":-1}}`,
		`{"poster_badges":{"rating":true,"min_rating":10.5}}`,
		`{"nav":{"order":[` + strings.Repeat(`"x",`, 64) + `"x"]}}`,
	}
	for _, body := range invalid {
		rec := doRequest(t, app, http.MethodPut, "/api/v1/ui/preferences", body, nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("PUT %s status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/ui/preferences", "", nil, admin...)
	data := dataMap(t, rec)
	if data["sidebar"].(map[string]any)["transparency"] != 0.49 || data["scrim"].(map[string]any)["blur"] != 13.0 {
		t.Fatalf("invalid writes polluted stored prefs: %s", rec.Body.String())
	}
}

func TestUIPreferencesThemesNavLanguageAndBadges(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	data := putJSON(t, app, "/api/v1/ui/preferences",
		`{"theme":"netflix","theme_desktop":"silver","theme_mobile":"netflix"}`, admin)
	if data["theme"] != "netflix" || data["theme_desktop"] != "silver" || data["theme_mobile"] != "netflix" {
		t.Fatalf("themes=%v", data)
	}
	data = putJSON(t, app, "/api/v1/ui/preferences", `{"theme":"netflix"}`, admin)
	if data["theme_desktop"] != nil || data["theme_mobile"] != nil {
		t.Fatalf("per-form theme defaults=%v", data)
	}
	data = putJSON(t, app, "/api/v1/ui/preferences", `{"theme_desktop":"future-theme","theme_mobile":null}`, admin)
	if data["theme_desktop"] != "future-theme" || data["theme_mobile"] != nil {
		t.Fatalf("unknown theme id=%v", data)
	}

	order := []string{"subscriptions", "library", "new", "removed-in-v2"}
	raw, _ := json.Marshal(map[string]any{"nav": map[string]any{"order": order}})
	data = putJSON(t, app, "/api/v1/ui/preferences", string(raw), admin)
	got := data["nav"].(map[string]any)["order"].([]any)
	if len(got) != 4 || got[0] != "subscriptions" || got[3] != "removed-in-v2" {
		t.Fatalf("nav order=%v", got)
	}

	data = putJSON(t, app, "/api/v1/ui/preferences", `{"language":"en"}`, admin)
	if data["language"] != "en" {
		t.Fatalf("language=%v", data)
	}
	// Old clients that do not send language must not reset it.
	data = putJSON(t, app, "/api/v1/ui/preferences", `{"theme":"silver"}`, admin)
	if data["language"] != "en" {
		t.Fatalf("old client reset language: %v", data)
	}
	rec := doRequest(t, app, http.MethodPut, "/api/v1/ui/preferences", `{"language":"ja"}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid language status=%d", rec.Code)
	}

	data = putJSON(t, app, "/api/v1/ui/preferences",
		`{"poster_badges":{"rating":true,"unwatched":true,"min_rating":6.5}}`, admin)
	badges := data["poster_badges"].(map[string]any)
	if badges["rating"] != true || badges["unwatched"] != true || badges["min_rating"] != 6.5 || badges["progress"] != false {
		t.Fatalf("badges=%v", badges)
	}
	data = putJSON(t, app, "/api/v1/ui/preferences", `{"poster_badges":{"resolution":true}}`, admin)
	badges = data["poster_badges"].(map[string]any)
	if badges["resolution"] != true || badges["rating"] != false {
		t.Fatalf("partial badges should fill defaults: %v", badges)
	}
	putJSON(t, app, "/api/v1/ui/preferences", `{"poster_badges":{"progress":true}}`, admin)
	data = putJSON(t, app, "/api/v1/ui/preferences", `{"theme":"silver","home":{"rows":[{"id":"up-next"}]}}`, admin)
	if data["poster_badges"].(map[string]any)["progress"] != true {
		t.Fatalf("old client reset poster badges: %v", data)
	}
	putJSON(t, app, "/api/v1/ui/preferences", `{"poster_badges":{"progress":false}}`, admin)

	data = putJSON(t, app, "/api/v1/ui/preferences", `{"reels":{"use_clips":true}}`, admin)
	if data["reels"].(map[string]any)["use_clips"] != true {
		t.Fatalf("reels=%v", data)
	}
	data = putJSON(t, app, "/api/v1/ui/preferences", `{"theme":"silver"}`, admin)
	if data["reels"].(map[string]any)["use_clips"] != true {
		t.Fatalf("old client reset reels: %v", data)
	}
	putJSON(t, app, "/api/v1/ui/preferences", `{"reels":{"use_clips":false}}`, admin)
}

func TestUIPreferencesHomeRows(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	rows := []map[string]any{
		{"id": "up-next"},
		{"id": "favorites", "sort": "unwatched_first"},
		{"id": "libraries", "hidden": true},
		{"id": "lib:1", "sort": "release_date", "order": "asc", "name": ""},
		{"id": "row:8f2c", "library_id": 3, "sort": "rating", "unwatched": true, "name": "评分最高的动漫"},
		{"id": "row:a91e", "collection_id": 7, "sort": "release_date_asc", "name": "今晚看点轻松的"},
		{"id": "genres:movie"},
		{"id": "genres:tv", "hidden": true},
		{"id": "kind:movie", "sort": "rating", "unwatched": true},
		{"id": "row:k1", "media_kind": "tv", "sort": "random", "name": "今晚追哪部"},
	}
	raw, _ := json.Marshal(map[string]any{"home": map[string]any{"rows": rows}})
	data := putJSON(t, app, "/api/v1/ui/preferences", string(raw), admin)
	saved := data["home"].(map[string]any)["rows"].([]any)
	if len(saved) != len(rows) {
		t.Fatalf("saved rows=%v", saved)
	}
	first := saved[0].(map[string]any)
	for _, key := range []string{"sort", "order", "name", "unwatched", "unfinished", "hidden", "library_id", "collection_id", "media_kind"} {
		v, ok := first[key]
		if !ok || v != nil {
			t.Fatalf("row optional field %s should be explicit null: %v", key, first)
		}
	}
	row4 := saved[4].(map[string]any)
	if row4["name"] != "评分最高的动漫" || row4["unwatched"] != true || row4["order"] != nil {
		t.Fatalf("row4=%v", row4)
	}
	row5 := saved[5].(map[string]any)
	if row5["name"] != "今晚看点轻松的" || row5["collection_id"] != 7.0 {
		t.Fatalf("row5=%v", row5)
	}
	row3 := saved[3].(map[string]any)
	if row3["order"] != "asc" || row3["name"] != "" {
		t.Fatalf("row3=%v", row3)
	}
	if saved[7].(map[string]any)["hidden"] != true {
		t.Fatalf("genre hidden=%v", saved[7])
	}

	badRows := []map[string]any{
		{"id": "weird"},
		{"id": "row:x"},
		{"id": "row:x", "library_id": 1, "collection_id": 2},
		{"id": "lib:1", "sort": "rating", "order": "up"},
		{"id": "lib:1", "library_id": 1},
		{"id": "up-next", "sort": "rating"},
		{"id": "favorites", "sort": "random"},
		{"id": "lib:1", "sort": "size"},
		{"id": "row:x", "library_id": 1, "name": strings.Repeat("x", 41)},
		{"id": "kind:photo"},
		{"id": "kind:movie", "media_kind": "movie"},
		{"id": "row:x", "media_kind": "movie", "library_id": 1},
		{"id": "row:x", "media_kind": "photo"},
		{"id": "kind:tv", "sort": "size"},
		{"id": "genres:video"},
		{"id": "genres:movie", "sort": "rating"},
		{"id": "genres:tv", "media_kind": "tv"},
	}
	for _, row := range badRows {
		raw, _ := json.Marshal(map[string]any{"home": map[string]any{"rows": []map[string]any{row}}})
		rec := doRequest(t, app, http.MethodPut, "/api/v1/ui/preferences", string(raw), nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("bad row %v status=%d body=%s", row, rec.Code, rec.Body.String())
		}
	}
	dupRaw, _ := json.Marshal(map[string]any{"home": map[string]any{"rows": []map[string]any{{"id": "lib:1"}, {"id": "lib:1"}}}})
	if rec := doRequest(t, app, http.MethodPut, "/api/v1/ui/preferences", string(dupRaw), nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("duplicate rows status=%d", rec.Code)
	}
	many := make([]map[string]any, 129)
	for i := range many {
		many[i] = map[string]any{"id": "row:" + strings.Repeat("x", i%32+1) + string(rune('a'+i%26)), "library_id": 1}
	}
	// ids must be unique; use distinct ids
	for i := range many {
		many[i]["id"] = "row:" + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	manyRaw, _ := json.Marshal(map[string]any{"home": map[string]any{"rows": many}})
	if rec := doRequest(t, app, http.MethodPut, "/api/v1/ui/preferences", string(manyRaw), nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("129 rows status=%d", rec.Code)
	}
	// Stored prefs should remain the valid rows from before the rejected writes.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/ui/preferences", "", nil, admin...)
	if got := len(dataMap(t, rec)["home"].(map[string]any)["rows"].([]any)); got != len(rows) {
		t.Fatalf("rejected writes polluted rows: %d", got)
	}
	// Unknown targets are accepted.
	unknown := putJSON(t, app, "/api/v1/ui/preferences", `{"home":{"rows":[{"id":"lib:999"},{"id":"row:gone","collection_id":12345}]}}`, admin)
	if len(unknown["home"].(map[string]any)["rows"].([]any)) != 2 {
		t.Fatalf("unknown targets=%v", unknown)
	}
}

func TestUIPreferencesLegacyRatedRowAndMemberIsolation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if err := app.Store.SetRaw(context.Background(), "ui.preferences", `{"home":{"rows":[{"id":"rated"},{"id":"up-next"}]},"language":"en"}`); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/ui/preferences", "", nil, admin...)
	data := dataMap(t, rec)
	rows := data["home"].(map[string]any)["rows"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != "up-next" || data["language"] != "en" {
		t.Fatalf("legacy rated row not filtered: %s", rec.Body.String())
	}

	// Admin global prefs apply to admin only; member starts from defaults.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/ui/preferences", "", nil, member...)
	memberData := dataMap(t, rec)
	if memberData["language"] != "auto" || memberData["theme"] != "silver" {
		t.Fatalf("member should not inherit admin prefs: %v", memberData)
	}
	putJSON(t, app, "/api/v1/ui/preferences", `{"theme":"netflix","reels":{"use_clips":true}}`, member)
	putJSON(t, app, "/api/v1/ui/preferences", `{"theme":"silver"}`, member)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/ui/preferences", "", nil, member...)
	memberData = dataMap(t, rec)
	if memberData["theme"] != "silver" || memberData["reels"].(map[string]any)["use_clips"] != true {
		t.Fatalf("member old-client preservation failed: %v", memberData)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/ui/preferences", "", nil, admin...)
	if dataMap(t, rec)["theme"] != "silver" {
		t.Fatalf("member write leaked to admin")
	}
	if !reflect.DeepEqual(memberData["language"], "auto") {
		t.Fatalf("member language=%v", memberData["language"])
	}
}
