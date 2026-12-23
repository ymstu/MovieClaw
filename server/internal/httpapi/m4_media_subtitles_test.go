package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

func m4TestStrPtr(v string) *string { return &v }

func m4TestSetFile(t *testing.T, app *App, id int64, path string, duration int, subtitleStreams, external string) {
	t.Helper()
	size := int64(0)
	if info, err := os.Stat(path); err == nil {
		size = info.Size()
	}
	if _, err := app.DB.SQL.Exec(`
UPDATE library_file SET file_path = ?, size_bytes = ?, duration_seconds = ?,
       subtitle_streams = ?, external_subtitles = ?, audio_streams = '[]', state = 'in_place'
WHERE id = ?`, path, size, duration, subtitleStreams, external, id); err != nil {
		t.Fatal(err)
	}
}

func m4TestLedger(entries ...m4SubtitleEntry) string {
	raw, err := json.Marshal(entries)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func m4TestSRT(cues int, firstStartMs, stepMs, durMs int, textPrefix string) string {
	var b strings.Builder
	for i := 0; i < cues; i++ {
		start := firstStartMs + i*stepMs
		end := start + durMs
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s %d\n\n", i+1, m4FormatSRTTime(start), m4FormatSRTTime(end), textPrefix, i+1)
	}
	return b.String()
}

func m4TestGBK(t *testing.T, text string) []byte {
	t.Helper()
	raw, _, err := transform.Bytes(simplifiedchinese.GBK.NewEncoder(), []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestM4SubtitlePreviewAndDelete(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	mediaDir := t.TempDir()
	videoPath := writeMediaFile(t, mediaDir, "Movie.mkv", []byte("video-bytes"))
	gbkPath := writeMediaFile(t, mediaDir, "Movie.chs.srt", m4TestGBK(t,
		"1\n00:00:01,250 --> 00:00:03,000\n<i>中文字幕</i>\nChinese subtitle\n\n2\n00:01:02,000 --> 00:01:04,500\n第二句对白\n"))
	assPath := writeMediaFile(t, mediaDir, "Movie.eng.ass", []byte("[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:00.50,0:00:02.00,Default,,0,0,0,,{\\i1}Hello{\\i0}\\NWorld\n"))
	badPath := writeMediaFile(t, mediaDir, "Movie.bad.srt", []byte("not a subtitle"))

	ledger := m4TestLedger(
		m4SubtitleEntry{Filename: "Movie.bad.srt", Format: "srt", Language: m4TestStrPtr("chi")},
		m4SubtitleEntry{Filename: "Movie.chs.srt", Format: "srt", Language: m4TestStrPtr("chi")},
		m4SubtitleEntry{Filename: "Movie.eng.ass", Format: "ass", Language: m4TestStrPtr("eng")},
		m4SubtitleEntry{Filename: "Movie.missing.srt", Format: "srt", Language: m4TestStrPtr("chi")},
	)
	streams := `[{"codec":"subrip","language":"chi"},{"codec":"hdmv_pgs_subtitle","language":"eng"},{"codec":"ass","language":"eng"}]`
	m4TestSetFile(t, app, 1, videoPath, 120, streams, ledger)
	// Make the video older than the cached embedded subtitle artifact.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(videoPath, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(app.Cfg.PlaybackSubsCacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(app.Cfg.PlaybackSubsCacheDir, "1.s0.srt")
	if err := os.WriteFile(artifact, []byte("1\n00:00:00,500 --> 00:00:01,800\nEmbedded line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// External GBK subtitle preview (member can view).
	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/subtitles/preview?track="+url.QueryEscape("external:Movie.chs.srt"), "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("external preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["format"] != "srt" || data["event_count"] != float64(2) {
		t.Fatalf("external preview data=%v", data)
	}
	if data["pending"] != nil {
		t.Fatalf("external preview pending=%v", data["pending"])
	}
	cues := data["cues"].([]any)
	first := cues[0].(map[string]any)
	if first["start_ms"] != float64(1250) || first["end_ms"] != float64(3000) || first["text"] != "中文字幕\nChinese subtitle" {
		t.Fatalf("first cue=%v", first)
	}
	second := cues[1].(map[string]any)
	if second["text"] != "第二句对白" {
		t.Fatalf("second cue=%v", second)
	}

	// ASS preview strips override tags and preserves line breaks.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/subtitles/preview?track="+url.QueryEscape("external:Movie.eng.ass"), "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("ass preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["format"] != "ass" || data["event_count"] != float64(1) {
		t.Fatalf("ass preview data=%v", data)
	}
	if got := data["cues"].([]any)[0].(map[string]any)["text"]; got != "Hello\nWorld" {
		t.Fatalf("ass cue text=%q", got)
	}

	// Embedded text preview reads the cached extraction artifact.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/subtitles/preview?track="+url.QueryEscape("embedded:0"), "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("embedded preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["format"] != "subrip" || data["event_count"] != float64(1) || data["cues"].([]any)[0].(map[string]any)["text"] != "Embedded line" {
		t.Fatalf("embedded preview data=%v", data)
	}

	// Graphic embedded track explains the OCR boundary.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/subtitles/preview?track="+url.QueryEscape("embedded:1"), "", map[string]string{"Accept-Language": "en"}, member...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("graphic preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, msg, key := errorFields(t, rec); key != "errors.subtitles.previewGraphic" || !strings.Contains(msg, "HDMV_PGS_SUBTITLE") {
		t.Fatalf("graphic preview key=%q msg=%q", key, msg)
	}

	// Track references must be in the ledger; load errors hide server paths.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/subtitles/preview?track="+url.QueryEscape("external:../secret.srt"), "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("untracked preview status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.subtitles.previewExternalMissing" {
		t.Fatalf("untracked preview key=%q", key)
	}
	for _, name := range []string{"Movie.missing.srt", "Movie.bad.srt"} {
		rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/subtitles/preview?track="+url.QueryEscape("external:"+name), "", nil, member...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("unreadable %s status=%d body=%s", name, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != "errors.subtitles.previewUnreadable" {
			t.Fatalf("unreadable %s key=%q", name, key)
		}
		if strings.Contains(rec.Body.String(), mediaDir) {
			t.Fatalf("unreadable response leaked server path: %s", rec.Body.String())
		}
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/subtitles/preview", "", nil, member...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing track status=%d", rec.Code)
	}

	// Library visibility applies to members, not admins.
	if _, err := app.DB.SQL.Exec(`UPDATE library SET access_mode = 'selected' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/subtitles/preview?track="+url.QueryEscape("external:Movie.chs.srt"), "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("hidden library preview status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.configMissing" {
		t.Fatalf("hidden library preview key=%q", key)
	}

	// Delete is admin-only and refreshes the ledger.
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/libraries/files/1/subtitles?filename="+url.QueryEscape("Movie.chs.srt"), "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	sizeBefore := int64(0)
	if info, err := os.Stat(gbkPath); err == nil {
		sizeBefore = info.Size()
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/libraries/files/1/subtitles?filename="+url.QueryEscape("Movie.chs.srt"), "", map[string]string{"Accept-Language": "en"}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["path"] != gbkPath || int64(data["freed_bytes"].(float64)) != sizeBefore {
		t.Fatalf("delete data=%v", data)
	}
	if _, err := os.Stat(gbkPath); !os.IsNotExist(err) {
		t.Fatalf("deleted subtitle still exists: %v", err)
	}
	var rawLedger string
	if err := app.DB.SQL.QueryRow(`SELECT external_subtitles FROM library_file WHERE id = 1`).Scan(&rawLedger); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rawLedger, "Movie.chs.srt") || !strings.Contains(rawLedger, "Movie.eng.ass") {
		t.Fatalf("ledger not refreshed: %s", rawLedger)
	}

	// Invalid, unattached and missing files.
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/libraries/files/1/subtitles?filename="+url.QueryEscape("../x.srt"), "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid filename status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.subtitles.filenameInvalid" {
		t.Fatalf("invalid filename key=%q", key)
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/libraries/files/1/subtitles?filename="+url.QueryEscape("Other.srt"), "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unattached delete status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.subtitles.deleteNotAttached" {
		t.Fatalf("unattached delete key=%q", key)
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/libraries/files/1/subtitles?filename="+url.QueryEscape("Movie.missing.srt"), "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing delete status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.subtitles.fileOffDisk" {
		t.Fatalf("missing delete key=%q", key)
	}
	_ = assPath
	_ = badPath
}

func TestM4SubtitleEmbeddedExtractionSchedulingAndFailureMemory(t *testing.T) {
	app := newAcceptanceTestApp(t)
	member := memberCookies(t, app)

	binDir := t.TempDir()
	counterPath := filepath.Join(t.TempDir(), "count")
	fakeFFmpeg := filepath.Join(binDir, "ffmpeg")
	script := fmt.Sprintf(`#!/bin/sh
echo x >> %q
out=""
for arg in "$@"; do out="$arg"; done
printf '1\n00:00:01,000 --> 00:00:02,000\nExtracted line\n' > "$out"
`, counterPath)
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	mediaDir := t.TempDir()
	videoPath := writeMediaFile(t, mediaDir, "Episode.mkv", []byte("video"))
	m4TestSetFile(t, app, 2, videoPath, 60, `[{"codec":"subrip","language":"eng"}]`, "[]")

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/2/subtitles/preview?track="+url.QueryEscape("embedded:0"), "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("first embedded preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["pending"] == nil || data["pending"] == "" || data["event_count"] != float64(0) {
		t.Fatalf("expected pending preview, got %v", data)
	}

	var ready map[string]any
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/2/subtitles/preview?track="+url.QueryEscape("embedded:0"), "", nil, member...)
		if rec.Code == http.StatusOK {
			data = dataMap(t, rec)
			if data["event_count"] == float64(1) {
				ready = data
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ready == nil {
		t.Fatalf("embedded extraction did not become ready")
	}
	if ready["pending"] != nil || ready["cues"].([]any)[0].(map[string]any)["text"] != "Extracted line" {
		t.Fatalf("ready preview=%v", ready)
	}
	if raw, err := os.ReadFile(counterPath); err != nil || strings.Count(string(raw), "x") != 1 {
		t.Fatalf("ffmpeg invocation count=%q err=%v", raw, err)
	}

	// A failing track is remembered by source stamp, so polling does not re-run ffmpeg.
	badCounter := filepath.Join(t.TempDir(), "bad-count")
	failScript := fmt.Sprintf("#!/bin/sh\necho x >> %q\nexit 1\n", badCounter)
	if err := os.WriteFile(fakeFFmpeg, []byte(failScript), 0o755); err != nil {
		t.Fatal(err)
	}
	video2 := writeMediaFile(t, mediaDir, "Bad.mkv", []byte("bad-video"))
	m4TestSetFile(t, app, 1, video2, 60, `[{"codec":"subrip","language":"eng"}]`, "[]")
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/subtitles/preview?track="+url.QueryEscape("embedded:0"), "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("bad first preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var failedRec bool
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/subtitles/preview?track="+url.QueryEscape("embedded:0"), "", nil, member...)
		if rec.Code == http.StatusBadRequest {
			if _, _, key := errorFields(t, rec); key == "errors.subtitles.previewUnreadable" {
				failedRec = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !failedRec {
		t.Fatalf("failing embedded extraction was not reported")
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/subtitles/preview?track="+url.QueryEscape("embedded:0"), "", nil, member...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("remembered failure status=%d", rec.Code)
	}
	if raw, err := os.ReadFile(badCounter); err != nil || strings.Count(string(raw), "x") != 1 {
		t.Fatalf("failing ffmpeg invocation count=%q err=%v", raw, err)
	}
}

func TestM4SubtitleTimingCalibration(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	mediaDir := t.TempDir()
	videoPath := filepath.Join(mediaDir, "Movie.mkv") // intentionally absent: forces subtitle-to-subtitle reference
	refText := m4TestSRT(60, 5000, 7000, 2000, "reference")
	targetText := m4TestSRT(60, 2000, 7000, 2000, "target")
	refPath := writeMediaFile(t, mediaDir, "Movie.eng.srt", []byte(refText))
	targetPath := writeMediaFile(t, mediaDir, "Movie.chs.srt", []byte(targetText))
	writeMediaFile(t, mediaDir, "Movie.short.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nonly line\n"))
	vttText := strings.ReplaceAll(m4TestSRT(60, 2000, 7000, 2000, "vtt target"), ",", ".")
	vttText = "WEBVTT\n\n" + strings.ReplaceAll(vttText, "-->", "-->")
	vttPath := writeMediaFile(t, mediaDir, "Movie.zh.vtt", []byte(vttText))

	ledger := m4TestLedger(
		m4SubtitleEntry{Filename: "Movie.chs.srt", Format: "srt", Language: m4TestStrPtr("chi")},
		m4SubtitleEntry{Filename: "Movie.eng.srt", Format: "srt", Language: m4TestStrPtr("eng")},
		m4SubtitleEntry{Filename: "Movie.short.srt", Format: "srt", Language: m4TestStrPtr("chi")},
		m4SubtitleEntry{Filename: "Movie.zh.vtt", Format: "vtt", Language: m4TestStrPtr("chi")},
	)
	m4TestSetFile(t, app, 1, videoPath, 0, "[]", ledger)

	// Member cannot calibrate.
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/files/1/subtitles/timing-calibration", `{"filename":"Movie.chs.srt"}`, nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member calibration status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Path traversal is rejected before any file lookup.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/files/999/subtitles/timing-calibration", `{"filename":"../x.srt"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal calibration status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.subtitles.filenameInvalid" {
		t.Fatalf("traversal calibration key=%q", key)
	}

	// Missing row / missing sidecar.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/files/999/subtitles/timing-calibration", `{"filename":"Movie.chs.srt"}`, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing row calibration status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.subtitles.fileMissing" {
		t.Fatalf("missing row calibration key=%q", key)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/files/1/subtitles/timing-calibration", `{"filename":"Movie.none.srt"}`, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing sidecar calibration status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.subtitles.externalMissing" {
		t.Fatalf("missing sidecar calibration key=%q", key)
	}

	// Too few cues returns a localized ok=false result.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/files/1/subtitles/timing-calibration", `{"filename":"Movie.short.srt"}`, map[string]string{"Accept-Language": "en"}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("tooFew calibration status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["ok"] != false || data["message_key"] != "library.subtitleCalibration.tooFew" || data["message"] != "There are too few subtitle cues for reliable calibration" {
		t.Fatalf("tooFew data=%v", data)
	}
	if env := decodeJSON(t, rec); env["message"] != data["message"] {
		t.Fatalf("tooFew envelope message=%v", env["message"])
	}

	// Subtitle-to-subtitle calibration rewrites the target SRT with the recovered offset.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/files/1/subtitles/timing-calibration", `{"filename":"Movie.chs.srt"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("calibration status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["ok"] != true || data["message_key"] != "library.subtitleCalibration.completed" {
		t.Fatalf("calibration data=%v", data)
	}
	offset := int(data["offset_ms"].(float64))
	if offset < 2950 || offset > 3050 {
		t.Fatalf("calibration offset_ms=%d data=%v", offset, data)
	}
	if scale := data["scale"].(float64); scale != 1.0 {
		t.Fatalf("calibration scale=%v", scale)
	}
	updated, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), "00:00:05,000 --> 00:00:07,000") || !strings.Contains(string(updated), "target 60") {
		t.Fatalf("calibrated SRT not shifted:\n%s", string(updated)[:min(len(updated), 400)])
	}
	if raw, err := os.ReadFile(refPath); err != nil || string(raw) != refText {
		t.Fatalf("reference subtitle changed: %v", err)
	}

	// VTT target goes through the non-SRT shift path and keeps its header.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/files/1/subtitles/timing-calibration", `{"filename":"Movie.zh.vtt"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("vtt calibration status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["ok"] != true || data["message_key"] != "library.subtitleCalibration.completed" {
		t.Fatalf("vtt calibration data=%v", data)
	}
	updated, err = os.ReadFile(vttPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(updated), "WEBVTT") || !strings.Contains(string(updated), "00:00:05.000 --> 00:00:07.000") {
		t.Fatalf("calibrated VTT not shifted:\n%s", string(updated)[:min(len(updated), 400)])
	}
}

func TestM4SubtitleParsersAndHelpers(t *testing.T) {
	// Sidecar discovery tokenization and filename matching.
	extra, ok := m4MatchSubtitleFilename("Movie.2024", "Movie.2024.chs.default.forced.srt")
	if !ok || extra != "chs.default.forced" {
		t.Fatalf("match extra=%q ok=%v", extra, ok)
	}
	lang, title, def, forced, sdh := m4ParseSubtitleTokens("某字幕组.特效.chs.default.forced.cc")
	if lang == nil || *lang != "chi" || title == nil || *title != "某字幕组.特效" || !def || !forced || !sdh {
		t.Fatalf("tokens lang=%v title=%v def=%v forced=%v sdh=%v", lang, title, def, forced, sdh)
	}
	if _, ok := m4MatchSubtitleFilename("Movie", "Movie2.srt"); ok {
		t.Fatal("stem collision without delimiter should not match")
	}
	// Parser linebreak handling and tag stripping.
	events, err := m4ParseSubtitleText("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\n<c.red>Hello</c> &amp; there\n", "vtt", true)
	if err != nil || len(events) != 1 || events[0].Text != "Hello & there" {
		t.Fatalf("vtt parse events=%v err=%v", events, err)
	}
	events, err = m4ParseSubtitleText("1\n00:00:01,000 --> 00:00:02,000\nline1\nline2\n", "srt", false)
	if err != nil || len(events) != 1 || events[0].Text != "line1 line2" {
		t.Fatalf("srt compact parse events=%v err=%v", events, err)
	}
	// Calibration math recovers a pure offset.
	reference := make([][2]int, 0, 40)
	t0 := 1000
	for i := 0; i < 40; i++ {
		reference = append(reference, [2]int{t0, t0 + 1800 + (i*137)%700})
		t0 += 5000 + (i*911)%3000
	}
	shifted := make([][2]int, len(reference))
	for i, iv := range reference {
		shifted[i] = [2]int{iv[0] - 3000, iv[1] - 3000}
	}
	cal := m4EstimateCalibration(reference, shifted, nil)
	if cal == nil || cal.Scale != 1.0 || cal.OffsetMs < 2950 || cal.OffsetMs > 3050 || cal.Score < 0.5 {
		t.Fatalf("calibration=%+v", cal)
	}
	applied := m4ApplyCalibration([]m4SubtitleEvent{{StartMs: 2000, EndMs: 3000, Text: "a"}, {StartMs: 500, EndMs: 900, Text: "b"}}, &m4Calibration{Scale: 1, OffsetMs: -1500})
	if applied[0].StartMs != 500 || applied[1].StartMs != 0 || applied[1].EndMs != 0 {
		t.Fatalf("applied=%v", applied)
	}
}
