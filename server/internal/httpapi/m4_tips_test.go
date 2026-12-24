package httpapi

import (
	"net/http"
	"sync"
	"testing"
)

func TestTipsStateLifecycleAndIsolation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/tips/state", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("state status=%d body=%s", rec.Code, rec.Body.String())
	}
	state := dataMap(t, rec)
	if ev, ok := state["events"].([]any); !ok || len(ev) != 0 {
		t.Fatalf("empty events=%v", state["events"])
	}
	if tips, ok := state["tips"].([]any); !ok || len(tips) != 0 {
		t.Fatalf("empty tips=%v", state["tips"])
	}

	firstRec := doRequest(t, app, http.MethodPost, "/api/v1/tips/events/player.opened", "", nil, admin...)
	if firstRec.Code != http.StatusOK {
		t.Fatalf("donate status=%d body=%s", firstRec.Code, firstRec.Body.String())
	}
	first := dataMap(t, firstRec)
	if first["count"] != 1.0 {
		t.Fatalf("first=%v", first)
	}
	firstAt, _ := first["first_at"].(string)
	if len(firstAt) < 6 || firstAt[len(firstAt)-6:] != "+00:00" {
		t.Fatalf("first_at=%q", firstAt)
	}
	second := dataMap(t, doRequest(t, app, http.MethodPost, "/api/v1/tips/events/player.opened", "", nil, admin...))
	if second["count"] != 2.0 || second["first_at"] != first["first_at"] {
		t.Fatalf("second=%v", second)
	}

	shown := dataMap(t, doRequest(t, app, http.MethodPost, "/api/v1/tips/library.filter/displays", "", nil, admin...))
	if shown["display_count"] != 1.0 || shown["invalidated_at"] != nil {
		t.Fatalf("shown=%v", shown)
	}
	shownAgain := dataMap(t, doRequest(t, app, http.MethodPost, "/api/v1/tips/library.filter/displays", "", nil, admin...))
	if shownAgain["display_count"] != 2.0 || shownAgain["first_displayed_at"] != shown["first_displayed_at"] {
		t.Fatalf("shownAgain=%v", shownAgain)
	}
	gone := dataMap(t, doRequest(t, app, http.MethodPost, "/api/v1/tips/library.filter/invalidate", `{"reason":"closed"}`, nil, admin...))
	if gone["invalidated_reason"] != "closed" || gone["display_count"] != 2.0 {
		t.Fatalf("gone=%v", gone)
	}
	repeat := dataMap(t, doRequest(t, app, http.MethodPost, "/api/v1/tips/library.filter/invalidate", `{"reason":"action_performed"}`, nil, admin...))
	if repeat["invalidated_reason"] != "closed" || repeat["invalidated_at"] != gone["invalidated_at"] {
		t.Fatalf("repeat=%v", repeat)
	}

	// Invalidate before ever shown.
	never := dataMap(t, doRequest(t, app, http.MethodPost, "/api/v1/tips/search.history/invalidate", "", nil, admin...))
	if never["display_count"] != 0.0 || never["first_displayed_at"] != nil || never["invalidated_reason"] != "action_performed" {
		t.Fatalf("never=%v", never)
	}
	// Unknown reason accepted.
	unknown := doRequest(t, app, http.MethodPost, "/api/v1/tips/a/invalidate", `{"reason":"max_displays"}`, nil, admin...)
	if unknown.Code != http.StatusOK || dataMap(t, unknown)["invalidated_reason"] != "max_displays" {
		t.Fatalf("unknown reason status=%d body=%s", unknown.Code, unknown.Body.String())
	}

	// Bad identifiers.
	for _, bad := range []string{"Player", "-x", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "%E4%B8%AD%E6%96%87"} {
		if rec := doRequest(t, app, http.MethodPost, "/api/v1/tips/events/"+bad, "", nil, admin...); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("bad event %q status=%d body=%s", bad, rec.Code, rec.Body.String())
		}
		if rec := doRequest(t, app, http.MethodPost, "/api/v1/tips/"+bad+"/displays", "", nil, admin...); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("bad tip %q status=%d body=%s", bad, rec.Code, rec.Body.String())
		}
	}

	// Member state is isolated.
	memberState := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/tips/state", "", nil, member...))
	if len(memberState["events"].([]any)) != 0 || len(memberState["tips"].([]any)) != 0 {
		t.Fatalf("member should be empty: %v", memberState)
	}
	doRequest(t, app, http.MethodPost, "/api/v1/tips/events/x", "", nil, member...)
	doRequest(t, app, http.MethodPost, "/api/v1/tips/events/x", "", nil, member...)
	memberState = dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/tips/state", "", nil, member...))
	if got := memberState["events"].([]any)[0].(map[string]any)["count"]; got != 2.0 {
		t.Fatalf("member count=%v", got)
	}
	reset := doRequest(t, app, http.MethodDelete, "/api/v1/tips/state", "", nil, member...)
	if reset.Code != http.StatusOK {
		t.Fatalf("reset status=%d body=%s", reset.Code, reset.Body.String())
	}
	body := decodeJSON(t, reset)
	if body["data"] != nil || body["message"] != "使用提示已重置" {
		t.Fatalf("reset body=%v", body)
	}
	memberState = dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/tips/state", "", nil, member...))
	if len(memberState["events"].([]any)) != 0 || len(memberState["tips"].([]any)) != 0 {
		t.Fatalf("member after reset=%v", memberState)
	}
	adminState := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/tips/state", "", nil, admin...))
	if got := adminState["events"].([]any)[0].(map[string]any)["count"]; got != 2.0 {
		t.Fatalf("admin state should remain: %v", adminState)
	}
}

func TestTipsConcurrentDonations(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	const n = 24
	var wg sync.WaitGroup
	errs := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := doRequest(t, app, http.MethodPost, "/api/v1/tips/events/burst", "", nil, admin...)
			if rec.Code != http.StatusOK {
				errs <- rec.Body.String()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent donate failed: %s", e)
	}
	state := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/tips/state", "", nil, admin...))
	if got := state["events"].([]any)[0].(map[string]any)["count"]; got != float64(n) {
		t.Fatalf("count=%v want %d", got, n)
	}
}
