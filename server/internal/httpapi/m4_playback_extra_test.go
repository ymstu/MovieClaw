package httpapi

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func TestPlaybackHardwareProbeNoFfmpegCacheAndRefresh(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	binDir := t.TempDir()
	t.Setenv("PATH", binDir)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/hardware", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member hardware status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/hardware?refresh=maybe", "", nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad refresh status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/hardware", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("no ffmpeg status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["hardware_available"] != false {
		t.Fatalf("no ffmpeg available=%v", data)
	}
	backends := data["backends"].([]any)
	if len(backends) != 4 {
		t.Fatalf("backends=%v", backends)
	}
	names := []string{"vaapi", "qsv", "nvenc", "videotoolbox"}
	for i, raw := range backends {
		b := raw.(map[string]any)
		if b["name"] != names[i] || b["available"] != false || b["label"] == "" || b["detail"] == "" {
			t.Fatalf("backend[%d]=%v", i, b)
		}
	}

	fake := `#!/bin/sh
case "$*" in
  *-encoders*)
    printf ' V..... h264_vaapi\n V..... h264_qsv\n V..... h264_nvenc\n V..... h264_videotoolbox\n'
    exit 0
    ;;
  *) exit 0 ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "ffmpeg"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}

	// Cached until refresh is requested.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/hardware", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cached hardware status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec)["hardware_available"]; got != false {
		t.Fatalf("cached probe should stay unavailable: %v", got)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/hardware?refresh=true", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh hardware status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["hardware_available"] != true {
		t.Fatalf("refresh should detect available backend: %v", data)
	}
	for _, raw := range data["backends"].([]any) {
		b := raw.(map[string]any)
		if b["name"] == "videotoolbox" && b["available"] != true {
			t.Fatalf("videotoolbox backend=%v", b)
		}
	}
}

func TestPlaybackActivitySessionsDownloadsAndEnd(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	var loginDeviceID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM login_device WHERE member_id = 1 ORDER BY id DESC LIMIT 1`).Scan(&loginDeviceID); err != nil {
		t.Fatalf("login device: %v", err)
	}
	devID := fmt.Sprintf("ld-%d", loginDeviceID)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/activity", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member activity status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/activity?scope=bad", "", nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad scope status=%d body=%s", rec.Code, rec.Body.String())
	}

	ua := "MovieClaw-iOS/1.2.3 (iPhone; iOS 18.0)"
	rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/progress",
		`{"media_item_id":1,"season_number":0,"episode_number":0,"event":"start","file_id":1,"position_ms":120000,"device_id":"browser-1"}`,
		map[string]string{"User-Agent": ua}, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("progress start status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/progress",
		`{"media_item_id":1,"season_number":0,"episode_number":0,"event":"progress","file_id":1,"position_ms":600000,"paused":true,"device_id":"`+devID+`"}`,
		map[string]string{"User-Agent": ua}, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("progress status=%d body=%s", rec.Code, rec.Body.String())
	}

	dlClient := playbackClientInfo{Name: "MovieClaw Web", DeviceName: "Chrome", DeviceID: "dl-device"}
	fileID := int64(1)
	unit := playbackUnitKey{ItemID: 1}
	m1 := app.playActivity.registerStream("dl-device", streamKindDownload, 1, unit, &fileID, "/media/acceptance/movies/Some.Movie.2020.1080p.mkv", 1000, dlClient, 100, nil)
	m1.add(400)
	m2 := app.playActivity.registerStream("dl-device", streamKindDownload, 1, unit, &fileID, "/media/acceptance/movies/Some.Movie.2020.1080p.mkv", 1000, dlClient, 0, nil)
	m2.add(200)

	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/activity", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("activity status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	sessions := data["sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("sessions=%v", sessions)
	}
	s := sessions[0].(map[string]any)
	if s["device_id"] != devID || s["revocable"] != true || s["member_name"] != "family" ||
		s["client"] != "MovieClaw iOS" || s["device_name"] != "iPhone · iOS 18.0" || s["client_version"] != "1.2.3" ||
		s["paused"] != true || s["position_ms"].(float64) != 600000 || s["duration_ms"].(float64) != 5700000 ||
		s["progress_percent"].(float64) != 11 || s["play_method"] != "local" {
		t.Fatalf("session=%v", s)
	}
	media := s["media"].(map[string]any)
	if media["media_item_id"].(float64) != 1 || media["library_id"].(float64) != 1 || media["browsable"] != true ||
		media["kind"] != "movie" || media["title"] != "某电影" || media["year"].(float64) != 2020 || media["poster_url"] == nil {
		t.Fatalf("session media=%v", media)
	}
	fileSpec := s["file"].(map[string]any)
	if fileSpec["resolution"] != "1080p" || fileSpec["video_codec"] != "h264" || fileSpec["container"] != "mkv" ||
		fileSpec["size_bytes"].(float64) != 1048576 {
		t.Fatalf("file=%v", fileSpec)
	}
	if s["delivery"].(map[string]any)["mode"] != "direct" {
		t.Fatalf("delivery=%v", s["delivery"])
	}

	downloads := data["downloads"].([]any)
	if len(downloads) != 1 {
		t.Fatalf("downloads=%v", downloads)
	}
	d := downloads[0].(map[string]any)
	if d["device_id"] != "dl-device" || d["file_name"] != "/media/acceptance/movies/Some.Movie.2020.1080p.mkv" ||
		d["size_bytes"].(float64) != 1000 || d["bytes_sent"].(float64) != 600 ||
		d["position_bytes"].(float64) != 500 || d["progress_percent"].(float64) != 50 ||
		d["connections"].(float64) != 2 {
		t.Fatalf("download=%v", d)
	}

	// Ending a live session stops it and suppresses stale progress during the grace window.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/activity/sessions/"+devID+"/end", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("end session status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/activity/sessions/"+devID+"/end", "", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("second end status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/progress",
		`{"media_item_id":1,"season_number":0,"episode_number":0,"event":"progress","file_id":1,"position_ms":700000,"device_id":"`+devID+`"}`,
		map[string]string{"User-Agent": ua}, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("stale progress status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/activity", "", nil, admin...)
	if got := len(dataMap(t, rec)["sessions"].([]any)); got != 0 {
		t.Fatalf("ended session should stay hidden during grace, got %d", got)
	}

	// Hiding the library folds sessions/downloads out of the visible view only.
	if _, err := app.DB.SQL.Exec(`UPDATE library SET admin_visible = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/progress",
		`{"media_item_id":1,"season_number":0,"episode_number":0,"event":"start","file_id":1,"position_ms":0,"device_id":"`+devID+`"}`,
		map[string]string{"User-Agent": ua}, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("restart progress status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/activity", "", nil, admin...)
	data = dataMap(t, rec)
	if len(data["sessions"].([]any)) != 0 || data["hidden_session_count"].(float64) != 1 {
		t.Fatalf("visible hidden sessions=%v", data)
	}
	if len(data["downloads"].([]any)) != 0 || data["hidden_download_count"].(float64) != 1 {
		t.Fatalf("visible hidden downloads=%v", data)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/activity?scope=all", "", nil, admin...)
	data = dataMap(t, rec)
	if len(data["sessions"].([]any)) != 1 || data["hidden_session_count"].(float64) != 0 ||
		len(data["downloads"].([]any)) != 1 || data["hidden_download_count"].(float64) != 0 {
		t.Fatalf("all scope activity=%v", data)
	}
	if sess := data["sessions"].([]any)[0].(map[string]any); sess["media"].(map[string]any)["browsable"] != false {
		t.Fatalf("scope=all session should be unbrowsable: %v", sess)
	}
}

func TestPlaybackAttemptGetFieldsAndNotFound(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/attempts/missing", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member attempt status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/attempts/missing", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing attempt status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.playback.historyMissing" {
		t.Fatalf("missing attempt key=%s", key)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/attempts/"+strings.Repeat("x", 65), "", nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("long attempt status=%d body=%s", rec.Code, rec.Body.String())
	}

	created := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	ended := created.Add(15 * time.Minute)
	insertQoeRow(t, app, qoeSeed{
		AttemptID: "attempt-detail", Created: created, Ended: &ended, MemberID: 1, Tier: 2,
		Status: "finished", Outcome: "watched", Client: "web", Origin: "home", LabScenario: "",
		MediaItemID: int64Ptr(1), SeasonNumber: int64Ptr(0), EpisodeNumber: int64Ptr(0), LibraryFileID: int64Ptr(1),
		DegradedFrom: int64Ptr(1), Engine: "ffmpeg", Route: "direct", SourceClass: "1080p", NetworkClass: "home",
		Interface: "wifi", AppVersion: "1.2.3", FirstFrameMs: int64Ptr(850), PlayingMs: int64Ptr(900000),
		UserWaitMs: 1200, SeekInCount: 2, SeekInP90: int64Ptr(450), SeekInMax: int64Ptr(700), SeekOutCount: 1,
		SeekOutP90: int64Ptr(600), SeekOutMax: int64Ptr(600), RebufferCount: 1, RebufferMs: 300,
		FreezeCount: 2, FreezeMs: 500, ReconnectCount: 1, ReconnectMs: 100, InterruptCount: 1,
		ErrorKind: "network", ErrorCategory: "client", ErrorStage: "play", AvoidableLoss: boolPtr(false),
		MisguessCount: 0, Undisturbed: boolPtr(true), WatchedMs: 600000, Detail: `{"seeks":[{"ms":400,"outcome":"landed","buffered":true}],"judgement":{"reasons":["seek_slow"]}}`, LogTail: "tail-line",
	})

	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/attempts/attempt-detail", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("attempt status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	for _, excluded := range []string{"id", "updated_at", "ttff_ms", "hw_backend", "dropped_frames", "total_frames", "seek_count", "metric_version"} {
		if _, ok := data[excluded]; ok {
			t.Fatalf("attempt view should not expose %s: %v", excluded, data)
		}
	}
	if data["attempt_id"] != "attempt-detail" || data["status"] != "finished" || data["outcome"] != "watched" ||
		data["client"] != "web" || data["origin"] != "home" || data["member_id"].(float64) != 1 ||
		data["media_item_id"].(float64) != 1 || data["tier"].(float64) != 2 || data["degraded_from"].(float64) != 1 ||
		data["engine"] != "ffmpeg" || data["route"] != "direct" || data["source_class"] != "1080p" ||
		data["network_class"] != "home" || data["interface"] != "wifi" || data["app_version"] != "1.2.3" ||
		data["first_frame_ms"].(float64) != 850 || data["playing_ms"].(float64) != 900000 ||
		data["user_wait_ms"].(float64) != 1200 || data["seek_in_count"].(float64) != 2 ||
		data["seek_in_p90_ms"].(float64) != 450 || data["seek_in_max_ms"].(float64) != 700 ||
		data["seek_out_count"].(float64) != 1 || data["seek_out_p90_ms"].(float64) != 600 ||
		data["seek_out_max_ms"].(float64) != 600 || data["rebuffer_count"].(float64) != 1 ||
		data["rebuffer_ms"].(float64) != 300 || data["freeze_count"].(float64) != 2 ||
		data["freeze_ms"].(float64) != 500 || data["reconnect_count"].(float64) != 1 ||
		data["reconnect_ms"].(float64) != 100 || data["interrupt_count"].(float64) != 1 ||
		data["error_kind"] != "network" || data["error_category"] != "client" || data["error_stage"] != "play" ||
		data["avoidable_loss"] != false || data["undisturbed"] != true || data["watched_ms"].(float64) != 600000 ||
		data["log_tail"] != "tail-line" {
		t.Fatalf("attempt view=%v", data)
	}
	if data["created_at"] != settings.FormatAPITime(created) || data["ended_at"] != settings.FormatAPITime(ended) {
		t.Fatalf("attempt times=%v/%v", data["created_at"], data["ended_at"])
	}
	detail := data["detail"].(map[string]any)
	if len(detail["seeks"].([]any)) != 1 || detail["judgement"].(map[string]any)["reasons"].([]any)[0] != "seek_slow" {
		t.Fatalf("attempt detail=%v", detail)
	}
}

type qoeSeed struct {
	AttemptID      string
	Created        time.Time
	Ended          *time.Time
	MemberID       int64
	Tier           int
	Status         string
	Outcome        string
	Client         string
	Origin         string
	LabScenario    string
	MediaItemID    *int64
	SeasonNumber   *int64
	EpisodeNumber  *int64
	LibraryFileID  *int64
	DegradedFrom   *int64
	Engine         string
	Route          string
	SourceClass    string
	NetworkClass   string
	Interface      string
	AppVersion     string
	FirstFrameMs   *int64
	PlayingMs      *int64
	UserWaitMs     int64
	SeekInCount    int64
	SeekInP90      *int64
	SeekInMax      *int64
	SeekOutCount   int64
	SeekOutP90     *int64
	SeekOutMax     *int64
	RebufferCount  int64
	RebufferMs     int64
	FreezeCount    int64
	FreezeMs       int64
	ReconnectCount int64
	ReconnectMs    int64
	InterruptCount int64
	ErrorKind      string
	ErrorCategory  string
	ErrorStage     string
	AvoidableLoss  *bool
	MisguessCount  int64
	Undisturbed    *bool
	WatchedMs      int64
	Detail         string
	LogTail        string
	MetricVersion  int
}

func int64Ptr(v int64) *int64 { return &v }
func boolPtr(v bool) *bool    { return &v }

func insertQoeRow(t *testing.T, app *App, q qoeSeed) {
	t.Helper()
	if q.Created.IsZero() {
		q.Created = time.Now().UTC()
	}
	if q.MemberID == 0 && q.AttemptID != "" {
		q.MemberID = 0
	}
	if q.Status == "" {
		q.Status = "finished"
	}
	if q.Outcome == "" {
		q.Outcome = "watched"
	}
	if q.MetricVersion == 0 {
		q.MetricVersion = 2
	}
	if q.Detail == "" {
		q.Detail = "{}"
	}
	var ended any
	if q.Ended != nil {
		ended = settings.FormatDBTime(*q.Ended)
	}
	nullInt := func(p *int64) any {
		if p == nil {
			return nil
		}
		return *p
	}
	nullBool := func(p *bool) any {
		if p == nil {
			return nil
		}
		return *p
	}
	query := `INSERT INTO playback_metric
(created_at, updated_at, member_id, library_file_id, tier, degraded_from, engine, hw_backend, ttff_ms,
 rebuffer_ms, rebuffer_count, seek_count, dropped_frames, total_frames, watched_ms, attempt_id, status, outcome,
 origin, client, lab_scenario, metric_version, media_item_id, season_number, episode_number, source_class, route,
 network_class, interface, app_version, first_frame_ms, playing_ms, user_wait_ms, seek_in_count, seek_in_p90_ms,
 seek_in_max_ms, seek_out_count, seek_out_p90_ms, seek_out_max_ms, freeze_count, freeze_ms, reconnect_count,
 reconnect_ms, interrupt_count, error_kind, error_category, error_stage, avoidable_loss, misguess_count,
 undisturbed, ended_at, detail, log_tail) VALUES (` + strings.TrimSuffix(strings.Repeat("?, ", 53), ", ") + `)`
	_, err := app.DB.SQL.Exec(query,
		settings.FormatDBTime(q.Created), settings.FormatDBTime(q.Created), q.MemberID, nullInt(q.LibraryFileID), q.Tier, nullInt(q.DegradedFrom),
		q.Engine, "", nil, q.RebufferMs, q.RebufferCount, 0, nil, nil, q.WatchedMs, q.AttemptID, q.Status, q.Outcome,
		q.Origin, q.Client, q.LabScenario, q.MetricVersion, nullInt(q.MediaItemID), nullInt(q.SeasonNumber), nullInt(q.EpisodeNumber),
		q.SourceClass, q.Route, q.NetworkClass, q.Interface, q.AppVersion, nullInt(q.FirstFrameMs), nullInt(q.PlayingMs), q.UserWaitMs,
		q.SeekInCount, nullInt(q.SeekInP90), nullInt(q.SeekInMax), q.SeekOutCount, nullInt(q.SeekOutP90), nullInt(q.SeekOutMax),
		q.FreezeCount, q.FreezeMs, q.ReconnectCount, q.ReconnectMs, q.InterruptCount, q.ErrorKind, q.ErrorCategory, q.ErrorStage,
		nullBool(q.AvoidableLoss), q.MisguessCount, nullBool(q.Undisturbed), ended, q.Detail, q.LogTail)
	if err != nil {
		t.Fatalf("insert playback_metric: %v", err)
	}
}

func TestPlaybackQoeStatsAggregatesAndExcludesLabAndOldVersions(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/stats/qoe", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member qoe status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, q := range []string{"days=0", "worst=-1", "include_lab=maybe", "group_by=bad"} {
		if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/stats/qoe?"+q, "", nil, admin...); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("qoe %s status=%d body=%s", q, rec.Code, rec.Body.String())
		}
	}

	now := time.Now().UTC()
	for i := 0; i < 31; i++ {
		um := true
		if i >= 24 {
			um = false
		}
		loss := false
		if i < 2 {
			loss = true
		}
		outcome := "watched"
		switch i {
		case 28:
			outcome = "abnormal_exit"
		case 29:
			outcome = "failed"
		case 30:
			outcome = "exit_before_start"
		}
		sourceClass := "1080p"
		if i >= 20 {
			sourceClass = "720p"
		}
		detail := "{}"
		switch i {
		case 0:
			detail = `{"seeks":[{"ms":100,"outcome":"landed","buffered":true},{"ms":200,"outcome":"landed","buffered":false},{"ms":999,"outcome":"aborted","buffered":true}],"judgement":{"reasons":["startup_slow","seek_slow"]}}`
		case 1:
			detail = `{"seeks":[{"ms":300,"outcome":"landed","buffered":true}],"judgement":{"reasons":["startup_slow"]}}`
		}
		var seekInMax, seekOutMax *int64
		if i == 29 {
			seekInMax = int64Ptr(5000)
		}
		if i == 30 {
			seekOutMax = int64Ptr(3000)
		}
		var interrupts int64
		if i == 0 || i == 24 {
			interrupts = 1
		}
		var misguess int64
		if i == 2 {
			misguess = 1
		}
		insertQoeRow(t, app, qoeSeed{
			AttemptID: fmt.Sprintf("att-%02d", i), Created: now.Add(-time.Hour), Tier: 1,
			Status: "finished", Outcome: outcome, Client: "web", SourceClass: sourceClass, NetworkClass: "home",
			Interface: "wifi", AppVersion: "1.0", FirstFrameMs: int64Ptr(int64((i + 1) * 100)),
			InterruptCount: interrupts, WatchedMs: 3_600_000, AvoidableLoss: boolPtr(loss), Undisturbed: boolPtr(um),
			MisguessCount: misguess, SeekInMax: seekInMax, SeekOutMax: seekOutMax, Detail: detail,
		})
	}
	insertQoeRow(t, app, qoeSeed{
		AttemptID: "att-started", Created: now.Add(-time.Minute), Status: "started", Outcome: "", SourceClass: "720p",
		Client: "web", Interface: "wifi", AppVersion: "1.0",
	})
	insertQoeRow(t, app, qoeSeed{
		AttemptID: "att-unreported", Created: now.Add(-7 * time.Hour), Status: "started", Outcome: "", SourceClass: "unknown",
		Client: "web", Interface: "wifi", AppVersion: "1.0",
	})
	insertQoeRow(t, app, qoeSeed{
		AttemptID: "att-lab", Created: now.Add(-time.Minute), Status: "finished", Outcome: "watched", SourceClass: "1080p",
		LabScenario: "lab-run", Undisturbed: boolPtr(true), WatchedMs: 1000,
	})
	insertQoeRow(t, app, qoeSeed{
		AttemptID: "att-v1", Created: now.Add(-time.Minute), Status: "finished", Outcome: "watched", SourceClass: "1080p",
		MetricVersion: 1, Undisturbed: boolPtr(true), WatchedMs: 1000,
	})
	insertQoeRow(t, app, qoeSeed{
		AttemptID: "att-old", Created: now.Add(-8 * 24 * time.Hour), Status: "finished", Outcome: "watched", SourceClass: "1080p",
		Undisturbed: boolPtr(true), WatchedMs: 1000,
	})

	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/stats/qoe?days=7&worst=3&group_by=source_class", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("qoe status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["days"].(float64) != 7 || data["include_lab"] != false || data["group_by"] != "source_class" || data["since"] == "" {
		t.Fatalf("qoe header=%v", data)
	}
	overall := data["overall"].(map[string]any)
	if overall["attempts"].(float64) != 33 || overall["reported"].(float64) != 31 ||
		overall["unreported"].(float64) != 1 || overall["in_progress"].(float64) != 1 ||
		overall["small_sample"] != false || overall["undisturbed_rate"].(float64) != 0.7742 ||
		overall["failure_rate"].(float64) != 0.0323 || overall["exit_before_start_rate"].(float64) != 0.0323 ||
		overall["abnormal_exit_rate"].(float64) != 0.0323 || overall["avoidable_loss_rate"].(float64) != 0.0645 ||
		overall["misguess_rate"].(float64) != 0.0323 || overall["interrupts_per_hour"].(float64) != 0.065 ||
		overall["samples"] != nil {
		t.Fatalf("overall=%v", overall)
	}
	ff := overall["first_frame_ms"].(map[string]any)
	if ff["p50"].(float64) != 1600 || ff["p90"].(float64) != 2800 || ff["p99"].(float64) != 3100 || ff["count"].(float64) != 31 {
		t.Fatalf("first_frame=%v", ff)
	}
	inBuf := overall["seek_in_buffer_ms"].(map[string]any)
	if inBuf["p50"].(float64) != 100 || inBuf["p90"].(float64) != 300 || inBuf["p99"].(float64) != 300 || inBuf["count"].(float64) != 2 {
		t.Fatalf("seek_in_buffer=%v", inBuf)
	}
	outBuf := overall["seek_out_buffer_ms"].(map[string]any)
	if outBuf["p50"].(float64) != 200 || outBuf["count"].(float64) != 1 {
		t.Fatalf("seek_out_buffer=%v", outBuf)
	}

	groups := data["groups"].([]any)
	if len(groups) != 3 {
		t.Fatalf("groups=%v", groups)
	}
	g0 := groups[0].(map[string]any)
	if g0["key"] != "1080p" || g0["label"] != "1080p" || g0["attempts"].(float64) != 20 ||
		g0["small_sample"] != true || g0["first_frame_ms"] != nil || g0["undisturbed_rate"] != nil ||
		g0["interrupts_per_hour"] != nil || g0["samples"] == nil {
		t.Fatalf("1080p group=%v", g0)
	}
	if samples := g0["samples"].([]any); len(samples) != 20 {
		t.Fatalf("1080p samples=%d", len(samples))
	}
	g1 := groups[1].(map[string]any)
	if g1["key"] != "720p" || g1["attempts"].(float64) != 12 || g1["small_sample"] != true {
		t.Fatalf("720p group=%v", g1)
	}
	if groups[2].(map[string]any)["key"] != "unknown" {
		t.Fatalf("tail groups=%v", groups)
	}

	reasons := data["reasons"].([]any)
	if len(reasons) != 2 || reasons[0].(map[string]any)["reason"] != "startup_slow" ||
		reasons[0].(map[string]any)["count"].(float64) != 2 ||
		reasons[1].(map[string]any)["reason"] != "seek_slow" || reasons[1].(map[string]any)["label"] == "" {
		t.Fatalf("reasons=%v", reasons)
	}
	worst := data["worst"].([]any)
	if len(worst) != 3 {
		t.Fatalf("worst=%v", worst)
	}
	if worst[0].(map[string]any)["attempt_id"] != "att-29" ||
		worst[1].(map[string]any)["attempt_id"] != "att-30" ||
		worst[2].(map[string]any)["attempt_id"] != "att-28" {
		t.Fatalf("worst order=%v", worst)
	}
	w0 := worst[0].(map[string]any)
	if w0["created_at"] == "" || w0["outcome"] != "failed" || w0["tier"].(float64) != 1 {
		t.Fatalf("worst row=%v", w0)
	}

	// Lab records are opt-in.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/stats/qoe?days=7&include_lab=true", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("include_lab status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["include_lab"] != true || data["overall"].(map[string]any)["attempts"].(float64) != 34 {
		t.Fatalf("include_lab overview=%v", data)
	}
	// Other group columns build labels from raw key values when no translation exists.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/stats/qoe?days=7&group_by=client", "", nil, admin...)
	data = dataMap(t, rec)
	if len(data["groups"].([]any)) != 1 {
		t.Fatalf("client groups=%v", data["groups"])
	}
	clientGroup := data["groups"].([]any)[0].(map[string]any)
	if clientGroup["key"] != "web" || clientGroup["label"] != "web" || clientGroup["attempts"].(float64) != 33 || clientGroup["small_sample"] != false {
		t.Fatalf("client group=%v", clientGroup)
	}
}
