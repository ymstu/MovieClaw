package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestRuleSetsCRUDAndDefaults(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/rule-sets", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	list, ok := decodeJSON(t, rec)["data"].([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("rule sets=%v", decodeJSON(t, rec)["data"])
	}
	def := list[0].(map[string]any)
	defID := int64(def["id"].(float64))
	if def["is_default"] != true || def["name_key"] != "subscription.rules.defaultName" {
		t.Fatalf("default rule set=%v", def)
	}

	createBody := `{"name":"4K 优先","spec":{"resolutions":["2160p","1080p"],"media_sources":["blu-ray","WEB-DL","bogus"],"min_seeders":2,"cutoff_resolution":"2160p","upgrade_ladder":["resolution","bogus","source"]},"match_rules":[{"field":"kind","op":"any_of","values":["tv"]}]}`
	rec = doRequest(t, app, http.MethodPost, "/api/v1/rule-sets", createBody, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	created := dataMap(t, rec)
	customID := int64(created["id"].(float64))
	if created["name"] != "4K 优先" || created["is_default"] != false {
		t.Fatalf("created=%v", created)
	}
	spec := created["spec"].(map[string]any)
	if fmt.Sprint(spec["media_sources"]) != "[blu-ray web-dl]" {
		t.Fatalf("media_sources=%v", spec["media_sources"])
	}
	if spec["min_seeders"] != float64(2) || spec["cutoff_resolution"] != "2160p" {
		t.Fatalf("spec=%v", spec)
	}
	if fmt.Sprint(spec["upgrade_ladder"]) != "[resolution source]" {
		t.Fatalf("ladder=%v", spec["upgrade_ladder"])
	}
	rules := created["match_rules"].([]any)
	if len(rules) != 1 || rules[0].(map[string]any)["field"] != "kind" {
		t.Fatalf("match_rules=%v", rules)
	}

	// Duplicate name.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/rule-sets", `{"name":"4K 优先","spec":{}}`, nil, admin...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.ruleSets.nameInUse" {
		t.Fatalf("duplicate key=%s", key)
	}
	// Invalid spec: cutoff resolution not allowed.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/rule-sets", `{"name":"bad","spec":{"resolutions":["1080p"],"cutoff_resolution":"2160p"}}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad spec status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.ruleSets.invalidSpec" {
		t.Fatalf("bad spec key=%s", key)
	}
	// Missing name.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/rule-sets", `{"name":"  ","spec":{}}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty name status=%d", rec.Code)
	}

	// Update.
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/rule-sets/%d", customID), `{"spec":{"resolutions":["1080p"],"free_only":true},"match_rules":[{"field":"kind","op":"any_of","values":["movie","tv"]}]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", rec.Code, rec.Body.String())
	}
	updated := dataMap(t, rec)
	if updated["name"] != "4K 优先" {
		t.Fatalf("name changed: %v", updated)
	}
	if updated["spec"].(map[string]any)["free_only"] != true || len(updated["match_rules"].([]any)) != 0 {
		t.Fatalf("updated=%v", updated)
	}

	// Set default, then default cannot be deleted.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/rule-sets/%d/default", customID), "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["is_default"] != true {
		t.Fatalf("set default status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/rule-sets/%d", customID), "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("delete default status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.ruleSets.defaultDelete" {
		t.Fatalf("delete default key=%s", key)
	}
	// Restore default to seeded one.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/rule-sets/%d/default", defID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore default status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Referenced rule set cannot be deleted.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/subscriptions", fmt.Sprintf(`{"title_ref":"tmdb:tv:200","selected_seasons":[1],"rule_set_id":%d,"library_id":2}`, customID), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create sub with rule set status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/rule-sets/%d", customID), "", nil, admin...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete referenced status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.ruleSets.inUse" {
		t.Fatalf("delete referenced key=%s", key)
	}

	rec = doRequest(t, app, http.MethodDelete, "/api/v1/rule-sets/9999", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing status=%d", rec.Code)
	}
}

func TestSubscriptionCRUDAndSmartViews(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	// Validation: tv requires season selection unless following future.
	rec := doRequest(t, app, http.MethodPost, "/api/v1/subscriptions", `{"title_ref":"tmdb:tv:200","library_id":2}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("tv no seasons status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.subscription.seasonSelectionRequired" {
		t.Fatalf("tv no seasons key=%s", key)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/subscriptions", `{"title_ref":"bad-ref"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad title ref status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Create movie subscription (seed item 1).
	rec = doRequest(t, app, http.MethodPost, "/api/v1/subscriptions", `{"title_ref":"tmdb:movie:300","library_id":1}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create movie sub status=%d body=%s", rec.Code, rec.Body.String())
	}
	created := dataMap(t, rec)
	sub := created["subscription"].(map[string]any)
	movieID := int64(sub["id"].(float64))
	if sub["media"].(map[string]any)["kind"] != "movie" {
		t.Fatalf("movie media=%v", sub["media"])
	}
	if got := sub["media"].(map[string]any)["title"]; got != "某电影" {
		t.Fatalf("movie title=%q want %q", got, "某电影")
	}
	if created["download_routing"] == nil {
		t.Fatalf("admin create missing download_routing: %v", created)
	}

	// Create TV subscription (seed item 2 has owned S1E1).
	rec = doRequest(t, app, http.MethodPost, "/api/v1/subscriptions", `{"title_ref":"tmdb:tv:200","selected_seasons":[1],"library_id":2}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create tv sub status=%d body=%s", rec.Code, rec.Body.String())
	}
	tvSub := dataMap(t, rec)["subscription"].(map[string]any)
	tvID := int64(tvSub["id"].(float64))
	if tvSub["media"].(map[string]any)["kind"] != "tv" {
		t.Fatalf("tv sub=%v", tvSub)
	}

	// List filtered by kind.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/subscriptions?kind=tv", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	items, ok := decodeJSON(t, rec)["data"].([]any)
	if !ok || len(items) != 1 || items[0].(map[string]any)["media"].(map[string]any)["kind"] != "tv" {
		t.Fatalf("list tv=%v", decodeJSON(t, rec)["data"])
	}

	// Get detail.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/subscriptions/%d", movieID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", rec.Code, rec.Body.String())
	}
	detail := dataMap(t, rec)
	if detail["id"] != float64(movieID) || detail["media"].(map[string]any)["kind"] != "movie" {
		t.Fatalf("detail=%v", detail)
	}

	// Follow future toggle on TV.
	rec = doRequest(t, app, http.MethodPatch, fmt.Sprintf("/api/v1/subscriptions/%d/follow-future", tvID), `{"enabled":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("follow future status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["follow_future"] != true {
		t.Fatalf("follow future not applied: %v", dataMap(t, rec))
	}
	// Follow future toggle on movie is rejected.
	rec = doRequest(t, app, http.MethodPatch, fmt.Sprintf("/api/v1/subscriptions/%d/follow-future", movieID), `{"enabled":true}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("movie follow future status=%d body=%s", rec.Code, rec.Body.String())
	}

	// PATCH selected seasons.
	rec = doRequest(t, app, http.MethodPatch, fmt.Sprintf("/api/v1/subscriptions/%d", tvID), `{"selected_seasons":[1]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch sub status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Activities exist.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/subscriptions/%d/activities", tvID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("activities status=%d body=%s", rec.Code, rec.Body.String())
	}
	if data, ok := decodeJSON(t, rec)["data"].([]any); !ok || len(data) == 0 {
		t.Fatalf("activities=%v", decodeJSON(t, rec)["data"])
	}

	// Search-now with no searchable gaps is a bad request (only owned episode or no tickets).
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/subscriptions/%d/missing-resource-searches", tvID), "", nil, admin...)
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusOK {
		t.Fatalf("search now unexpected status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Delete TV subscription as admin (admin cannot unsubscribe; DELETE removes).
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/subscriptions/%d/following", tvID), "", nil, admin...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin unsubscribe status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/subscriptions/%d", tvID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete sub status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/subscriptions/%d", tvID), "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("deleted sub get status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Member can subscribe (allow_subscribe=1) and only sees own subscriptions.
	member := memberCookies(t, app)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/subscriptions", `{"title_ref":"tmdb:movie:300"}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("member create sub status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/subscriptions", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("member list status=%d body=%s", rec.Code, rec.Body.String())
	}
	if items, ok := decodeJSON(t, rec)["data"].([]any); !ok || len(items) != 1 {
		// The movie subscription already exists and is admin-owned; member create follows it instead of creating a new one.
		t.Fatalf("member list should include followed admin sub: %v", decodeJSON(t, rec)["data"])
	}
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/subscriptions/%d", movieID), "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("member detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["can_manage"] != false {
		t.Fatalf("member cannot manage admin sub: %v", dataMap(t, rec))
	}

	// Smart defaults/profile/memory views.
	for _, target := range []string{"/api/v1/subscriptions/smart-defaults", "/api/v1/subscriptions/smart-profiles/movie", "/api/v1/subscriptions/smart-profiles/tv", "/api/v1/subscriptions/smart-memory"} {
		rec = doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/subscriptions/smart-profiles/other", "", nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad smart kind status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Readiness and recent arrivals smoke endpoints.
	for _, target := range []string{"/api/v1/subscriptions/automation-readiness", "/api/v1/subscriptions/today-arrivals", "/api/v1/subscriptions/recent-arrivals", "/api/v1/subscriptions/download-routing-preview"} {
		rec = doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if rec.Code != http.StatusOK && rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}
	_ = strings.TrimSpace
}
