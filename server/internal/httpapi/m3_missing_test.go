package httpapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func TestMissingRedownload(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	// Member is forbidden.
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-redownloads", `{"library_id":2,"media_item_id":2}`, nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Validation.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-redownloads", `{"library_id":2}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing media_item_id status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Unknown media item.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-redownloads", `{"library_id":2,"media_item_id":999}`, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemMissing" {
		t.Fatalf("missing item key=%s", key)
	}
	// No missing files.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-redownloads", `{"library_id":2,"media_item_id":2}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("no missing status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.noMissingFiles" {
		t.Fatalf("no missing key=%s", key)
	}

	// Insert two missing episode files for the TV item.
	now := settings.FormatDBTime(time.Now().UTC())
	for i, ep := range []int{2, 3} {
		_, err := app.DB.SQL.Exec(`INSERT INTO library_file
			(id, created_at, updated_at, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, source, state, external_subtitles, local_bytes)
			VALUES (?,?,?,?,?,?,?,?,?, 'scan', 'missing', '[]', 0)`,
			100+i, now, now, 2, 2, 1, ep, fmt.Sprintf("/media/acceptance/tv/Test.Show.S01E%02d.mkv", ep), 1048576)
		if err != nil {
			t.Fatalf("insert missing file: %v", err)
		}
	}

	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-redownloads", `{"library_id":2,"media_item_id":2}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("redownload status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	subID := int64(data["subscription_id"].(float64))
	if subID == 0 || data["requeued"] != float64(2) {
		t.Fatalf("redownload data=%v", data)
	}
	var selected string
	var libID int64
	if err := app.DB.SQL.QueryRow(`SELECT selected_seasons, library_id FROM subscription WHERE id = ?`, subID).Scan(&selected, &libID); err != nil {
		t.Fatalf("load subscription: %v", err)
	}
	if libID != 2 {
		t.Fatalf("subscription library=%d want 2", libID)
	}
	var wantedCount int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM wanted_item WHERE subscription_id = ? AND season_number = 1 AND episode_number IN (2,3) AND status = 'wanted'`, subID).Scan(&wantedCount); err != nil {
		t.Fatal(err)
	}
	if wantedCount != 2 {
		t.Fatalf("wanted count=%d want 2 (selected=%s)", wantedCount, selected)
	}
	var activityCount int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM subscription_activity WHERE subscription_id = ?`, subID).Scan(&activityCount); err != nil {
		t.Fatal(err)
	}
	if activityCount == 0 {
		t.Fatal("expected activity row for requeued missing files")
	}

	// Idempotent second call: already wanted and scheduled now.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-redownloads", `{"library_id":2,"media_item_id":2}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("second redownload status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["subscription_id"] != float64(subID) {
		t.Fatalf("second call created new subscription: %v", dataMap(t, rec))
	}

	// A terminal ticket is reset back to wanted.
	if _, err := app.DB.SQL.Exec(`UPDATE wanted_item SET status = 'imported' WHERE subscription_id = ? AND episode_number = 2`, subID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/missing-redownloads", `{"library_id":2,"media_item_id":2}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset redownload status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["requeued"] != float64(1) {
		t.Fatalf("reset requeued=%v", dataMap(t, rec))
	}
	var status string
	if err := app.DB.SQL.QueryRow(`SELECT status FROM wanted_item WHERE subscription_id = ? AND episode_number = 2`, subID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "wanted" {
		t.Fatalf("ticket status=%s want wanted", status)
	}
}
