package httpapi

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

// dupFileSpec describes one library_file row the duplicate tests insert.
type dupFileSpec struct {
	libraryID    int64
	itemID       int64
	season       int
	episode      int
	path         string
	size         int64
	duration     *int64
	bitRate      *int64
	resolution   string
	mediaSource  string
	hdr          string
	videoCodec   string
	origin       string
	keptAt       *string
	state        string
	unidentified string
}

func insertDupFile(t *testing.T, app *App, spec dupFileSpec) int64 {
	t.Helper()
	now := testDBNow()
	state := spec.state
	if state == "" {
		state = "in_place"
	}
	var unidentified, mediaSource, hdr, origin, keptAt any
	if spec.unidentified != "" {
		unidentified = spec.unidentified
	}
	if spec.mediaSource != "" {
		mediaSource = spec.mediaSource
	}
	if spec.hdr != "" {
		hdr = spec.hdr
	}
	if spec.origin != "" {
		origin = spec.origin
	}
	if spec.keptAt != nil {
		keptAt = *spec.keptAt
	}
	res, err := app.DB.SQL.Exec(`INSERT INTO library_file (created_at, updated_at, library_id, media_item_id,
  season_number, episode_number, file_path, size_bytes, container, resolution, video_codec, hdr,
  duration_seconds, bit_rate, media_source, source, state, local_bytes, external_subtitles,
  unidentified_code, origin, kept_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'mkv', ?, ?, ?, ?, ?, ?, 'scanned', ?, 1, '[]', ?, ?, ?)`,
		now, now, spec.libraryID, spec.itemID, spec.season, spec.episode, spec.path, spec.size,
		nullIfEmpty(spec.resolution), nullIfEmpty(spec.videoCodec), hdr, spec.duration, spec.bitRate,
		mediaSource, state, unidentified, origin, keptAt)
	if err != nil {
		t.Fatalf("insert duplicate file: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

// writeDupTree writes real files so the detector's stat pass has something to
// fingerprint, and returns their paths.
func writeDupTree(t *testing.T, root string, names ...string) []string {
	t.Helper()
	out := make([]string, 0, len(names))
	for _, name := range names {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		out = append(out, path)
	}
	return out
}

// duplicateRows reads the conclusion table.
type duplicateRow struct {
	LibraryID     int64
	MediaItemID   int64
	SeasonNumber  int
	EpisodeNumber int
	Bucket        string
	Tier          string
	ReviewKind    *string
	FileIDs       []int64
	SuggestedID   int64
	SuggestReason *string
	ExtraFiles    int
	ExtraBytes    int64
}

func readDuplicateRows(t *testing.T, app *App) []duplicateRow {
	t.Helper()
	rows, err := app.DB.SQL.Query(`SELECT library_id, media_item_id, season_number, episode_number, bucket,
  tier, review_kind, file_ids, suggested_file_id, suggest_reason, extra_files, extra_bytes
FROM library_duplicate_unit ORDER BY media_item_id, season_number, episode_number`)
	if err != nil {
		t.Fatalf("query duplicate units: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []duplicateRow
	for rows.Next() {
		var row duplicateRow
		var fileIDsRaw string
		var reviewKind, reason *string
		if err := rows.Scan(&row.LibraryID, &row.MediaItemID, &row.SeasonNumber, &row.EpisodeNumber,
			&row.Bucket, &row.Tier, &reviewKind, &fileIDsRaw, &row.SuggestedID, &reason,
			&row.ExtraFiles, &row.ExtraBytes); err != nil {
			t.Fatalf("scan duplicate unit: %v", err)
		}
		_ = json.Unmarshal([]byte(fileIDsRaw), &row.FileIDs)
		row.ReviewKind = reviewKind
		row.SuggestReason = reason
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// runDuplicateScan enqueues a scan through the API and waits for it.
func runDuplicateScan(t *testing.T, app *App, admin []*http.Cookie) *jobs.Job {
	t.Helper()
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/scan", "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("scan status=%d body=%s", rec.Code, rec.Body.String())
	}
	jobID, _ := dataMap(t, rec)["job_id"].(string)
	if jobID == "" {
		t.Fatalf("scan body=%s", rec.Body.String())
	}
	job := waitJobDone(t, app, jobID)
	if job.Status != jobs.Succeeded {
		t.Fatalf("scan job=%+v error=%+v", job, job.Error)
	}
	return job
}

func TestDuplicateBucketIdenticalVsVersions(t *testing.T) {
	app := newAcceptanceTestApp(t)
	root := t.TempDir()

	movieID := insertTmdbItem(t, app, 1, "Identical Movie", 2020)
	hardA, hardB := writeDupTree(t, root, "Identical/Movie.mkv", "Identical/Movie copy.mkv")[0], ""
	// A hard link shares the inode: same bytes without matching sizes.
	hardB = filepath.Join(root, "Identical", "Movie (1).mkv")
	if err := os.Link(hardA, hardB); err != nil {
		t.Fatalf("hardlink: %v", err)
	}
	dur := int64(5400)
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: movieID, path: hardA, size: 10, duration: &dur})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: movieID, path: hardB, size: 99, duration: &dur})

	// Same size and duration within the tolerance, different files.
	sameID := insertTmdbItem(t, app, 1, "Same Fingerprint", 2021)
	same := writeDupTree(t, root, "Same/A.mkv", "Same/B.mkv")
	durA, durB := int64(1000), int64(1002)
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: sameID, path: same[0], size: 500, duration: &durA})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: sameID, path: same[1], size: 500, duration: &durB})

	// Different sizes are versions.
	diffID := insertTmdbItem(t, app, 1, "Different Sizes", 2022)
	diff := writeDupTree(t, root, "Diff/A.mkv", "Diff/B.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: diffID, path: diff[0], size: 500, duration: &durA})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: diffID, path: diff[1], size: 501, duration: &durA})

	// A duration gap beyond the tolerance is a version too.
	gapID := insertTmdbItem(t, app, 1, "Duration Gap", 2023)
	gap := writeDupTree(t, root, "Gap/A.mkv", "Gap/B.mkv")
	gapDur := int64(1010)
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: gapID, path: gap[0], size: 700, duration: &durA})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: gapID, path: gap[1], size: 700, duration: &gapDur})

	report, err := app.Library.DetectDuplicates(t.Context(), library.DuplicateDetectOptions{}, nil)
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	buckets := map[string]string{}
	for _, item := range report.Items {
		for _, season := range item.Seasons {
			for _, unit := range season.Units {
				buckets[item.Item.Title] = string(unit.Bucket)
			}
		}
	}
	if buckets["Identical Movie"] != "identical" {
		t.Fatalf("hardlink bucket=%q", buckets["Identical Movie"])
	}
	if buckets["Same Fingerprint"] != "identical" {
		t.Fatalf("same size+duration bucket=%q", buckets["Same Fingerprint"])
	}
	if buckets["Different Sizes"] != "versions" {
		t.Fatalf("different size bucket=%q", buckets["Different Sizes"])
	}
	if buckets["Duration Gap"] != "versions" {
		t.Fatalf("duration gap bucket=%q", buckets["Duration Gap"])
	}
}

func TestDuplicateSuggestReasons(t *testing.T) {
	app := newAcceptanceTestApp(t)
	root := t.TempDir()

	// ladder: same source, one copy at a higher resolution.
	ladderID := insertTmdbItem(t, app, 1, "Ladder Case", 2020)
	ladder := writeDupTree(t, root, "Ladder/1080.mkv", "Ladder/720.mkv")
	bitrateLow, bitrateHigh := int64(1000), int64(9000)
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: ladderID, path: ladder[0], size: 10, bitRate: &bitrateLow, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: ladderID, path: ladder[1], size: 10, bitRate: &bitrateHigh, resolution: "720p", mediaSource: "WEB-DL"})

	// bitrate: same tier, different measured bit rates.
	bitrateID := insertTmdbItem(t, app, 1, "Bitrate Case", 2021)
	bitrate := writeDupTree(t, root, "Bitrate/low.mkv", "Bitrate/high.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: bitrateID, path: bitrate[0], size: 10, bitRate: &bitrateLow, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: bitrateID, path: bitrate[1], size: 10, bitRate: &bitrateHigh, resolution: "1080p", mediaSource: "WEB-DL"})

	// origin: same tier and bit rate, one copy came from a subscription.
	originID := insertTmdbItem(t, app, 1, "Origin Case", 2022)
	origin := writeDupTree(t, root, "Origin/scan.mkv", "Origin/subscription.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: originID, path: origin[0], size: 10, bitRate: &bitrateLow, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: originID, path: origin[1], size: 10, bitRate: &bitrateLow, resolution: "1080p", mediaSource: "WEB-DL",
		origin: `{"kind": "subscription", "label": "订阅投递"}`})

	// naming: everything equal, one copy holds the standard name.
	namingID := insertTmdbItem(t, app, 1, "Naming Case", 2023)
	naming := writeDupTree(t, root, "Naming/Movie (2023) - 1080p.mkv", "Naming/Movie.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: namingID, path: naming[0], size: 10, bitRate: &bitrateLow, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: namingID, path: naming[1], size: 10, bitRate: &bitrateLow, resolution: "1080p", mediaSource: "WEB-DL"})

	// fallback: nothing separates the copies but the id.
	fallbackID := insertTmdbItem(t, app, 1, "Fallback Case", 2024)
	fallback := writeDupTree(t, root, "Fallback/a.mkv", "Fallback/b.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: fallbackID, path: fallback[0], size: 10, bitRate: &bitrateLow, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: fallbackID, path: fallback[1], size: 10, bitRate: &bitrateLow, resolution: "1080p", mediaSource: "WEB-DL"})

	report, err := app.Library.DetectDuplicates(t.Context(), library.DuplicateDetectOptions{}, nil)
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	type verdict struct {
		path   string
		basis  string
		reason string
	}
	got := map[string]verdict{}
	for _, item := range report.Items {
		for _, season := range item.Seasons {
			for _, unit := range season.Units {
				best := unit.SuggestedFile()
				reason := ""
				if best.SuggestReason != nil {
					reason = *best.SuggestReason
				}
				got[item.Item.Title] = verdict{best.Row.FilePath, best.SuggestBasis, reason}
			}
		}
	}
	cases := []struct {
		title string
		path  string
		basis string
		text  string
	}{
		{"Ladder Case", ladder[0], "ladder", "档位最高"},
		{"Bitrate Case", bitrate[1], "bitrate", "同档，实测码率更高"},
		{"Origin Case", origin[1], "origin", "同档，来源可追溯"},
		{"Naming Case", naming[1], "naming", "同档，占着标准文件名"},
		{"Fallback Case", fallback[1], "fallback", "同档，最近入库"},
	}
	for _, tc := range cases {
		v, ok := got[tc.title]
		if !ok {
			t.Fatalf("%s missing from report", tc.title)
		}
		if v.path != tc.path {
			t.Fatalf("%s kept %q want %q", tc.title, v.path, tc.path)
		}
		if v.basis != tc.basis {
			t.Fatalf("%s basis=%q want %q", tc.title, v.basis, tc.basis)
		}
		if v.reason != tc.text {
			t.Fatalf("%s reason=%q want %q", tc.title, v.reason, tc.text)
		}
	}
}

func TestDuplicateScanJob(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()

	itemID := insertTmdbItem(t, app, 1, "Scan Movie", 2020)
	paths := writeDupTree(t, root, "Scan/Movie.mkv", "Scan/Movie copy.mkv", "Scan/Other.mkv")
	dur := int64(5400)
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: itemID, path: paths[0], size: 100, duration: &dur, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: itemID, path: paths[1], size: 100, duration: &dur, resolution: "1080p", mediaSource: "WEB-DL"})
	// Unidentified and ignored rows never enter a unit.
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: itemID, path: paths[2], size: 100, duration: &dur,
		resolution: "1080p", mediaSource: "WEB-DL", unidentified: "tv"})

	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/scan", "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("scan status=%d body=%s", rec.Code, rec.Body.String())
	}
	first := dataMap(t, rec)
	if first["started"] != true || first["created"] != true {
		t.Fatalf("first scan=%v", first)
	}
	if msg, _ := decodeJSON(t, rec)["message"].(string); msg != "已开始扫描重复文件，可在任务中心继续观察" {
		t.Fatalf("scan message=%q", msg)
	}
	jobID := first["job_id"].(string)
	job := waitJobDone(t, app, jobID)
	if job.Status != jobs.Succeeded {
		t.Fatalf("scan job=%+v error=%+v", job, job.Error)
	}

	// An active scan is reused instead of queued twice (conflict_policy=return_existing).
	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO job (created_at, updated_at, id, job_type, definition_version,
  status, input_data, progress, conflict_policy, priority, available_at, attempt, max_attempts, origin,
  revision, usage, handler_revision, dedupe_key)
VALUES (?,?,?,'library.duplicate-scan',1,'queued','{}','{}','return_existing',-10,?,1,2,'web',1,'{}',
  'library.duplicate-scan.v1','library.duplicate-scan')`, now, now, "job_dup_active", now); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/scan", "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("second scan status=%d body=%s", rec.Code, rec.Body.String())
	}
	second := dataMap(t, rec)
	if second["created"] != false {
		t.Fatalf("second scan created=%v want false", second["created"])
	}
	if second["job_id"] != "job_dup_active" {
		t.Fatalf("second scan job=%v want job_dup_active", second["job_id"])
	}
	if msg, _ := decodeJSON(t, rec)["message"].(string); msg != "重复扫描正在进行中" {
		t.Fatalf("second scan message=%q", msg)
	}
	if _, err := app.DB.SQL.Exec(`DELETE FROM job WHERE id = 'job_dup_active'`); err != nil {
		t.Fatal(err)
	}

	rows := readDuplicateRows(t, app)
	if len(rows) != 1 {
		t.Fatalf("conclusion rows=%d want 1: %+v", len(rows), rows)
	}
	row := rows[0]
	if row.LibraryID != 1 || row.MediaItemID != itemID || row.SeasonNumber != 0 || row.EpisodeNumber != 0 {
		t.Fatalf("row keys=%+v", row)
	}
	if row.Bucket != "identical" || row.Tier != "safe" || row.ReviewKind != nil {
		t.Fatalf("row bucket/tier/kind=%q/%q/%v", row.Bucket, row.Tier, row.ReviewKind)
	}
	if len(row.FileIDs) != 2 {
		t.Fatalf("row file_ids=%v", row.FileIDs)
	}
	if row.SuggestedID != row.FileIDs[0] {
		t.Fatalf("suggested=%d want the standard name %d", row.SuggestedID, row.FileIDs[0])
	}
	// Identical copies tie on the ladder, so the tie-breakers decide: the copy
	// without the "copy" suffix holds the standard name.
	if row.SuggestReason == nil || *row.SuggestReason != "同档，占着标准文件名" {
		t.Fatalf("suggest reason=%v", row.SuggestReason)
	}
	if row.ExtraFiles != 1 || row.ExtraBytes != 100 {
		t.Fatalf("extra=%d/%d", row.ExtraFiles, row.ExtraBytes)
	}

	// An empty library rebuilds the table to zero rows and reports the empty text.
	if _, err := app.DB.SQL.Exec(`DELETE FROM library_duplicate_unit`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`DELETE FROM library_file WHERE id IN (?, ?)`, row.FileIDs[0], row.FileIDs[1]); err != nil {
		t.Fatal(err)
	}
	job = runDuplicateScan(t, app, admin)
	if job.Result["units"].(float64) != 0 {
		t.Fatalf("empty scan result=%v", job.Result)
	}
	if job.Result["message_key"] != "library.duplicateScan.empty" {
		t.Fatalf("empty scan message_key=%v", job.Result["message_key"])
	}
	if rows := readDuplicateRows(t, app); len(rows) != 0 {
		t.Fatalf("empty scan rows=%+v", rows)
	}
}

func TestDuplicateListSummary(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()

	// One safe unit, one suggested unit, two review units of different kinds.
	safeDur := int64(5400)
	safeID := insertTmdbItem(t, app, 1, "Safe Movie", 2020)
	safe := writeDupTree(t, root, "Safe/A.mkv", "Safe/B.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: safeID, path: safe[0], size: 100, duration: &safeDur, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: safeID, path: safe[1], size: 100, duration: &safeDur, resolution: "1080p", mediaSource: "WEB-DL"})

	suggestedID := insertTmdbItem(t, app, 1, "Suggested Movie", 2021)
	suggested := writeDupTree(t, root, "Suggested/2160.mkv", "Suggested/1080.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: suggestedID, path: suggested[0], size: 300, resolution: "2160p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: suggestedID, path: suggested[1], size: 200, resolution: "1080p", mediaSource: "WEB-DL"})

	reviewID := insertTmdbItem(t, app, 1, "Review Movie", 2022)
	review := writeDupTree(t, root, "Review/A.mkv", "Review/B.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: reviewID, path: review[0], size: 400, resolution: "2160p", mediaSource: "WEB-DL", hdr: "HDR10"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: reviewID, path: review[1], size: 400, resolution: "2160p", mediaSource: "WEB-DL"})

	runDuplicateScan(t, app, admin)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	tiers := data["tiers"].([]any)
	if len(tiers) != 3 {
		t.Fatalf("tiers=%v", tiers)
	}
	wantTiers := []struct {
		key   string
		units float64
		label string
	}{
		{"safe", 1, "可以放心清理"},
		{"suggested", 1, "建议清理"},
		{"review", 1, "需要你决定"},
	}
	for i, want := range wantTiers {
		tier := tiers[i].(map[string]any)
		if tier["key"] != want.key || tier["units"].(float64) != want.units {
			t.Fatalf("tier[%d]=%v want %s/%v", i, tier, want.key, want.units)
		}
		if tier["label"] != want.label {
			t.Fatalf("tier[%d] label=%v", i, tier["label"])
		}
		if hint, _ := tier["hint"].(string); hint == "" {
			t.Fatalf("tier[%d] hint empty", i)
		}
	}
	groups := data["review_groups"].([]any)
	if len(groups) != 1 {
		t.Fatalf("review groups=%v", groups)
	}
	group := groups[0].(map[string]any)
	if group["key"] != "hdr" || group["units"].(float64) != 1 {
		t.Fatalf("review group=%v", group)
	}
	if group["label"] != "HDR 与 SDR 并存" {
		t.Fatalf("review group label=%v", group["label"])
	}
	if data["total_units"].(float64) != 3 || data["total_files"].(float64) != 3 || data["total_items"].(float64) != 3 {
		t.Fatalf("totals=%v/%v/%v", data["total_units"], data["total_files"], data["total_items"])
	}
	if data["total_bytes"].(float64) != 700 {
		t.Fatalf("total_bytes=%v want 700", data["total_bytes"])
	}
	items := data["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("items=%v", items)
	}

	// limit=0 returns the summary only.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files?limit=0", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("limit=0 status=%d", rec.Code)
	}
	data = dataMap(t, rec)
	if items := data["items"].([]any); len(items) != 0 {
		t.Fatalf("limit=0 items=%v", items)
	}
	if data["total_items"].(float64) != 3 {
		t.Fatalf("limit=0 total_items=%v", data["total_items"])
	}
	scan := data["scan"].(map[string]any)
	if scan["status"] != "succeeded" || scan["scanned_at"] == nil {
		t.Fatalf("scan state=%v", scan)
	}

	// Stored Chinese text follows the reader's language, including the ledger
	// rollback sentence kept beside the message key.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files", "", map[string]string{"Accept-Language": "en-US,en;q=0.9"}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("en list status=%d", rec.Code)
	}
	data = dataMap(t, rec)
	enTiers := data["tiers"].([]any)
	if label := enTiers[0].(map[string]any)["label"]; label != "Safe to clean" {
		t.Fatalf("en safe label=%v", label)
	}
	if hint := enTiers[2].(map[string]any)["hint"].(string); hint == "" || hint == "各有各的好，机器不替你决定。同一种取舍的放在一组，一次回答一批。" {
		t.Fatalf("en review hint=%q", hint)
	}
	enGroup := data["review_groups"].([]any)[0].(map[string]any)
	if enGroup["label"] != "HDR and SDR" {
		t.Fatalf("en review group label=%v", enGroup["label"])
	}
	// Every suggested file carries the reason in the reader's language; the
	// ledger stores the Chinese source text, so a leaked Chinese sentence means
	// the reverse lookup failed.
	reasons := duplicateSuggestReasons(data)
	if len(reasons) != 3 {
		t.Fatalf("en suggest reasons=%v", reasons)
	}
	for _, reason := range reasons {
		if strings.Contains(reason, "同档") || strings.Contains(reason, "档位最高") {
			t.Fatalf("en suggest reason=%q was not localized", reason)
		}
	}
}

// duplicateSuggestReasons collects the non-empty suggest_reason values.
func duplicateSuggestReasons(data map[string]any) []string {
	out := []string{}
	for _, item := range data["items"].([]any) {
		for _, season := range item.(map[string]any)["seasons"].([]any) {
			for _, unit := range season.(map[string]any)["units"].([]any) {
				for _, file := range unit.(map[string]any)["files"].([]any) {
					if reason, ok := file.(map[string]any)["suggest_reason"].(string); ok && reason != "" {
						out = append(out, reason)
					}
				}
			}
		}
	}
	return out
}

func TestDuplicateListStaleHydration(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()

	itemID := insertTmdbItem(t, app, 1, "Stale Movie", 2020)
	paths := writeDupTree(t, root, "Stale/A.mkv", "Stale/B.mkv", "Stale/C.mkv")
	fileA := insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: itemID, path: paths[0], size: 100, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: itemID, path: paths[1], size: 100, resolution: "1080p", mediaSource: "WEB-DL"})
	runDuplicateScan(t, app, admin)

	if total, items, err := app.Library.ListDuplicateItems(t.Context(), library.DuplicateListFilter{Limit: 20}); err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("fresh list total=%d items=%d err=%v", total, len(items), err)
	}

	// Adding a file changes the live set: the stored conclusion is stale and
	// must disappear (not be deleted) until the next scan.
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: itemID, path: paths[2], size: 100, resolution: "1080p", mediaSource: "WEB-DL"})
	total, items, err := app.Library.ListDuplicateItems(t.Context(), library.DuplicateListFilter{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Fatalf("stale total=%d want the pre-pagination count", total)
	}
	if len(items) != 0 {
		t.Fatalf("stale unit must not be displayed: %+v", items)
	}
	if rows := readDuplicateRows(t, app); len(rows) != 1 {
		t.Fatalf("stale unit must not be deleted: %+v", rows)
	}

	// Removing the extra file again restores it, then a show unit with
	// episode 0 is always treated as stale.
	if _, err := app.DB.SQL.Exec(`DELETE FROM library_file WHERE id = ?`, fileA); err != nil {
		t.Fatal(err)
	}
	tvID := insertTmdbItem(t, app, 2, "Unparsed Show", 2021)
	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET kind = 'tv' WHERE id = ?`, tvID); err != nil {
		t.Fatal(err)
	}
	tvPaths := writeDupTree(t, root, "Show/E01.mkv", "Show/E02.mkv")
	for _, p := range tvPaths {
		insertDupFile(t, app, dupFileSpec{libraryID: 2, itemID: tvID, path: p, size: 50, resolution: "1080p", mediaSource: "WEB-DL"})
	}
	// A hand-written conclusion row for a unit the detector would never create.
	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO library_duplicate_unit (created_at, updated_at, library_id,
  media_item_id, season_number, episode_number, bucket, tier, file_ids, suggested_file_id,
  extra_files, extra_bytes, scanned_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		now, now, 2, tvID, 1, 0, "identical", "safe", "[1]", 1, 1, 50, now); err != nil {
		t.Fatal(err)
	}
	total, items, err = app.Library.ListDuplicateItems(t.Context(), library.DuplicateListFilter{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("episode 0 show unit must not be displayed: %+v", items)
	}
	_ = total
}

func TestDuplicateListFilters(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()

	alphaDur := int64(5400)
	alphaID := insertTmdbItem(t, app, 1, "Alpha Dupe", 2020)
	alpha := writeDupTree(t, root, "Alpha/A.mkv", "Alpha/B.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: alphaID, path: alpha[0], size: 100, duration: &alphaDur, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: alphaID, path: alpha[1], size: 100, duration: &alphaDur, resolution: "1080p", mediaSource: "WEB-DL"})

	betaID := insertTmdbItem(t, app, 1, "Beta Dupe", 2021)
	beta := writeDupTree(t, root, "Beta/A.mkv", "Beta/B.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: betaID, path: beta[0], size: 100, resolution: "2160p", mediaSource: "WEB-DL", hdr: "HDR10"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: betaID, path: beta[1], size: 100, resolution: "2160p", mediaSource: "WEB-DL"})

	tvID := insertTmdbItem(t, app, 2, "Gamma Show", 2022)
	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET kind = 'tv' WHERE id = ?`, tvID); err != nil {
		t.Fatal(err)
	}
	tv := writeDupTree(t, root, "Gamma/E01.mkv", "Gamma/E01.alt.mkv")
	tvDur := int64(2700)
	for _, p := range tv {
		insertDupFile(t, app, dupFileSpec{libraryID: 2, itemID: tvID, season: 1, episode: 1, path: p, size: 60, duration: &tvDur, resolution: "1080p", mediaSource: "WEB-DL"})
	}
	runDuplicateScan(t, app, admin)

	cases := []struct {
		query string
		items int
	}{
		{"", 3},
		{"?tier=safe", 2},
		{"?tier=review", 1},
		{"?review_kind=hdr", 1},
		{"?library_id=2", 1},
		{fmt.Sprintf("?media_item_id=%d", betaID), 1},
		{"?q=alpha", 1},
		{"?q=Gamma", 1},
		{"?offset=2", 1},
		{"?limit=1", 1},
	}
	for _, tc := range cases {
		rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files"+tc.query, "", nil, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", tc.query, rec.Code, rec.Body.String())
		}
		data := dataMap(t, rec)
		if got := len(data["items"].([]any)); got != tc.items {
			t.Fatalf("%s items=%d want %d body=%s", tc.query, got, tc.items, rec.Body.String())
		}
	}

	// Invalid enum values are a localized 400.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files?tier=nope", "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad tier status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, msg, key := errorFields(t, rec); key != "errors.duplicates.tierInvalid" || msg != "tier 只能是 safe / suggested / review" {
		t.Fatalf("bad tier key=%q msg=%q", key, msg)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files?review_kind=nope", "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad review_kind status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.duplicates.reviewKindInvalid" {
		t.Fatalf("bad review_kind key=%q", key)
	}
	// Localized: the English reader sees the English sentence.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files?tier=nope", "", map[string]string{"Accept-Language": "en"}, admin...)
	if _, msg, _ := errorFields(t, rec); msg != "tier must be safe / suggested / review" {
		t.Fatalf("english tier message=%q", msg)
	}

	// limit is 0..100.
	for _, query := range []string{"?limit=-1", "?limit=101", "?limit=abc", "?offset=-1"} {
		rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files"+query, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s status=%d want 422 body=%s", query, rec.Code, rec.Body.String())
		}
	}
}

func TestDuplicateScanState(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files?limit=0", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("state status=%d", rec.Code)
	}
	scan := dataMap(t, rec)["scan"].(map[string]any)
	if scan["status"] != nil || scan["scanned_at"] != nil || scan["job_id"] != nil {
		t.Fatalf("never-scanned state=%v", scan)
	}

	now := testDBNow()
	insertJob := func(id, status, progress, result, errJSON string) {
		if _, err := app.DB.SQL.Exec(`INSERT INTO job (created_at, updated_at, id, job_type, definition_version,
  status, input_data, progress, result, error, conflict_policy, priority, available_at, attempt,
  max_attempts, origin, revision, usage, handler_revision)
VALUES (?,?,?,'library.duplicate-scan',1,?,'{}',?,?,?,'return_existing',-10,?,1,2,'web',1,'{}','library.duplicate-scan.v1')`,
			now, now, id, status, progress, result, errJSON, now); err != nil {
			t.Fatal(err)
		}
	}
	insertJob("job_dup_running", "running",
		`{"mode":"determinate","phase":"fingerprint","message":"比对文件指纹","message_key":"library.duplicateScan.fingerprint","percent":42.5}`,
		"null", "null")
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files?limit=0", "", nil, admin...)
	scan = dataMap(t, rec)["scan"].(map[string]any)
	if scan["status"] != "running" || scan["job_id"] != "job_dup_running" || scan["percent"].(float64) != 42.5 {
		t.Fatalf("running state=%v", scan)
	}
	if scan["message"] != "比对文件指纹" {
		t.Fatalf("running message=%v", scan["message"])
	}

	// A failure is reported instead of silently falling back to "never scanned".
	if _, err := app.DB.SQL.Exec(`UPDATE job SET status = 'failed', error = '{"message":"重复扫描炸了"}' WHERE id = 'job_dup_running'`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files?limit=0", "", nil, admin...)
	scan = dataMap(t, rec)["scan"].(map[string]any)
	if scan["status"] != "failed" || scan["message"] != "重复扫描炸了" {
		t.Fatalf("failed state=%v", scan)
	}

	// A succeeded job supplies the timestamp and the held-back counters.
	if _, err := app.DB.SQL.Exec(`DELETE FROM job`); err != nil {
		t.Fatal(err)
	}
	insertJob("job_dup_ok", "succeeded", `{"message":"done"}`, `{"upgrading_units":3,"keep_old_items":2,"units":4,"files":5}`, "null")
	if _, err := app.DB.SQL.Exec(`UPDATE job SET finished_at = '2026-02-03 04:05:06.000000' WHERE id = 'job_dup_ok'`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files?limit=0", "", nil, admin...)
	scan = dataMap(t, rec)["scan"].(map[string]any)
	if scan["status"] != "succeeded" || scan["scanned_at"] != "2026-02-03T04:05:06+00:00" {
		t.Fatalf("succeeded state=%v", scan)
	}
	if scan["upgrading_units"].(float64) != 3 || scan["keep_old_items"].(float64) != 2 {
		t.Fatalf("succeeded counters=%v", scan)
	}
}

func TestDuplicateListAuth(t *testing.T) {
	app := newAcceptanceTestApp(t)
	member := memberCookies(t, app)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/duplicate-files", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member list status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/scan", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member scan status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve", `{"media_item_id":1,"keep_all":true}`, nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member resolve status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve-all", `{"tier":"safe"}`, nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member resolve-all status=%d", rec.Code)
	}
}

// dupFileState reads the recycle/kept columns of one library_file row.
func dupFileState(t *testing.T, app *App, fileID int64) (state, path string, keptAt *string, trashContext *string) {
	t.Helper()
	var kept, ctxRaw sql.NullString
	if err := app.DB.SQL.QueryRow(`SELECT state, file_path, kept_at, trash_context FROM library_file WHERE id = ?`, fileID).
		Scan(&state, &path, &kept, &ctxRaw); err != nil {
		t.Fatalf("read library_file %d: %v", fileID, err)
	}
	if kept.Valid {
		v := kept.String
		keptAt = &v
	}
	if ctxRaw.Valid {
		v := ctxRaw.String
		trashContext = &v
	}
	return state, path, keptAt, trashContext
}

func TestDuplicateResolveKeepFile(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()

	itemID := insertTmdbItem(t, app, 1, "Resolve Movie", 2020)
	paths := writeDupTree(t, root, "Resolve/1080.mkv", "Resolve/720.mkv")
	keepID := insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: itemID, path: paths[1], size: 500, resolution: "720p", mediaSource: "WEB-DL"})
	removeID := insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: itemID, path: paths[0], size: 1000, resolution: "1080p", mediaSource: "WEB-DL"})
	runDuplicateScan(t, app, admin)
	if rows := readDuplicateRows(t, app); len(rows) != 1 {
		t.Fatalf("conclusion rows=%+v", rows)
	}

	// The user explicitly keeps the lower-quality copy, even though it was not
	// the machine's suggestion.
	body := fmt.Sprintf(`{"media_item_id":%d,"keep_file_id":%d}`, itemID, keepID)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["done"].(float64) != 1 || data["remaining"].(float64) != 0 {
		t.Fatalf("resolve data=%v", data)
	}
	if failed := data["failed"].([]any); len(failed) != 0 {
		t.Fatalf("resolve failed=%v", failed)
	}
	if msg, _ := decodeJSON(t, rec)["message"].(string); msg != "已移入回收站 1 个文件" {
		t.Fatalf("resolve message=%q", msg)
	}

	state, keepPath, keptAt, _ := dupFileState(t, app, keepID)
	if state != "in_place" || keepPath != paths[1] || keptAt != nil {
		t.Fatalf("kept row state=%q path=%q kept=%v", state, keepPath, keptAt)
	}
	if _, err := os.Stat(paths[1]); err != nil {
		t.Fatalf("kept file missing: %v", err)
	}
	state, trashPath, _, ctxRaw := dupFileState(t, app, removeID)
	if state != "trashed" || trashPath == paths[0] {
		t.Fatalf("removed row state=%q path=%q", state, trashPath)
	}
	if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
		t.Fatalf("removed file still at original path: %v", err)
	}
	if _, err := os.Stat(trashPath); err != nil {
		t.Fatalf("trashed file missing at %q: %v", trashPath, err)
	}
	if ctxRaw == nil || !strings.Contains(*ctxRaw, "duplicate_cleanup") || !strings.Contains(*ctxRaw, "重复清理") {
		t.Fatalf("trash context=%v", ctxRaw)
	}
	if rows := readDuplicateRows(t, app); len(rows) != 0 {
		t.Fatalf("conclusion row must be forgotten after decision: %+v", rows)
	}
}

func TestDuplicateResolveKeepAll(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()

	itemID := insertTmdbItem(t, app, 1, "Keep All Movie", 2021)
	paths := writeDupTree(t, root, "KeepAll/A.mkv", "KeepAll/B.mkv")
	dur := int64(1200)
	aID := insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: itemID, path: paths[0], size: 100, duration: &dur, resolution: "1080p", mediaSource: "WEB-DL"})
	bID := insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: itemID, path: paths[1], size: 100, duration: &dur, resolution: "1080p", mediaSource: "WEB-DL"})
	runDuplicateScan(t, app, admin)

	body := fmt.Sprintf(`{"media_item_id":%d,"keep_all":true}`, itemID)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve keep_all status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["done"].(float64) != 2 {
		t.Fatalf("keep_all data=%v", data)
	}
	if msg, _ := decodeJSON(t, rec)["message"].(string); msg != "已标记「都留着」：2 个文件不再列为重复" {
		t.Fatalf("keep_all message=%q", msg)
	}
	for _, id := range []int64{aID, bID} {
		state, _, keptAt, _ := dupFileState(t, app, id)
		if state != "in_place" || keptAt == nil {
			t.Fatalf("file %d state=%q kept=%v", id, state, keptAt)
		}
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("keep_all touched disk: %v", err)
		}
	}
	if rows := readDuplicateRows(t, app); len(rows) != 0 {
		t.Fatalf("conclusion row must be forgotten: %+v", rows)
	}
	// A fresh scan skips fully kept units.
	runDuplicateScan(t, app, admin)
	if rows := readDuplicateRows(t, app); len(rows) != 0 {
		t.Fatalf("kept unit reappeared: %+v", rows)
	}
}

func TestDuplicateResolveTVSeasonVersion(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()

	tvID := insertTmdbItem(t, app, 2, "Resolve Show", 2022)
	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET kind = 'tv' WHERE id = ?`, tvID); err != nil {
		t.Fatal(err)
	}
	ep1 := writeDupTree(t, root, "Show/S01E01.1080.mkv", "Show/S01E01.720.mkv")
	ep2 := writeDupTree(t, root, "Show/S01E02.1080.mkv", "Show/S01E02.720.mkv")
	ep1Keep := insertDupFile(t, app, dupFileSpec{libraryID: 2, itemID: tvID, season: 1, episode: 1, path: ep1[1], size: 500, resolution: "720p", mediaSource: "WEB-DL"})
	ep1Remove := insertDupFile(t, app, dupFileSpec{libraryID: 2, itemID: tvID, season: 1, episode: 1, path: ep1[0], size: 1000, resolution: "1080p", mediaSource: "WEB-DL"})
	ep2Keep := insertDupFile(t, app, dupFileSpec{libraryID: 2, itemID: tvID, season: 1, episode: 2, path: ep2[0], size: 1000, resolution: "1080p", mediaSource: "WEB-DL"})
	ep2Remove := insertDupFile(t, app, dupFileSpec{libraryID: 2, itemID: tvID, season: 1, episode: 2, path: ep2[1], size: 500, resolution: "720p", mediaSource: "WEB-DL"})
	runDuplicateScan(t, app, admin)

	// Read the version_key from the list endpoint before any decision; a
	// season exposes version keys only while it has at least two episodes.
	rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/duplicate-files?media_item_id=%d", tvID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	items := dataMap(t, rec)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("list items=%v", items)
	}
	seasons := items[0].(map[string]any)["seasons"].([]any)
	versions := seasons[0].(map[string]any)["versions"].([]any)
	versionKey := ""
	for _, raw := range versions {
		v := raw.(map[string]any)
		if v["key"].(string) == "1080p WEB-DL|存量扫描发现（非本系统入库）" {
			versionKey = v["key"].(string)
			break
		}
	}
	if versionKey == "" {
		t.Fatalf("1080p version key not found in %v", versions)
	}

	// Keeping one file without saying which episode is ambiguous when the
	// season has more than one unit.
	body := fmt.Sprintf(`{"media_item_id":%d,"season_number":1,"keep_file_id":%d}`, tvID, ep1Keep)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve", body, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("episode required status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "library.duplicates.episodeRequired" {
		t.Fatalf("episode required key=%q", key)
	}

	// A file that is not in the unit is rejected instead of deleting from a
	// stale conclusion.
	body = fmt.Sprintf(`{"media_item_id":%d,"season_number":1,"episode_number":1,"keep_file_id":999999}`, tvID)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve", body, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("file changed status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "library.duplicates.fileChanged" {
		t.Fatalf("file changed key=%q", key)
	}

	// Decide episode 1 only.
	body = fmt.Sprintf(`{"media_item_id":%d,"season_number":1,"episode_number":1,"keep_file_id":%d}`, tvID, ep1Keep)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("ep1 resolve status=%d body=%s", rec.Code, rec.Body.String())
	}
	if state, _, _, _ := dupFileState(t, app, ep1Remove); state != "trashed" {
		t.Fatalf("ep1 removed state=%q", state)
	}
	if state, _, _, _ := dupFileState(t, app, ep2Keep); state != "in_place" {
		t.Fatalf("ep2 must be untouched state=%q", state)
	}
	if rows := readDuplicateRows(t, app); len(rows) != 1 || rows[0].EpisodeNumber != 2 {
		t.Fatalf("rows after ep1=%+v", rows)
	}

	// Keep that version for the rest of the season.
	body = fmt.Sprintf(`{"media_item_id":%d,"season_number":1,"keep_version":%q}`, tvID, versionKey)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("version resolve status=%d body=%s", rec.Code, rec.Body.String())
	}
	if state, _, _, _ := dupFileState(t, app, ep2Remove); state != "trashed" {
		t.Fatalf("ep2 removed state=%q", state)
	}
	if state, _, _, _ := dupFileState(t, app, ep2Keep); state != "in_place" {
		t.Fatalf("ep2 kept state=%q", state)
	}
	if rows := readDuplicateRows(t, app); len(rows) != 0 {
		t.Fatalf("rows after version resolve=%+v", rows)
	}

	// The unit is gone: deciding again reports that the unit changed.
	body = fmt.Sprintf(`{"media_item_id":%d,"season_number":1,"keep_all":true}`, tvID)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve", body, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unit changed status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "library.duplicates.unitChanged" {
		t.Fatalf("unit changed key=%q", key)
	}

	// A version key that is not present in the season is rejected.
	otherID := insertTmdbItem(t, app, 2, "Other Show", 2023)
	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET kind = 'tv' WHERE id = ?`, otherID); err != nil {
		t.Fatal(err)
	}
	other := writeDupTree(t, root, "Other/E01a.mkv", "Other/E01b.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 2, itemID: otherID, season: 1, episode: 1, path: other[0], size: 100, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 2, itemID: otherID, season: 1, episode: 1, path: other[1], size: 200, resolution: "720p", mediaSource: "WEB-DL"})
	body = fmt.Sprintf(`{"media_item_id":%d,"season_number":1,"keep_version":"2160p WEB-DL|存量扫描发现（非本系统入库）"}`, otherID)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve", body, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("version changed status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "library.duplicates.versionChanged" {
		t.Fatalf("version changed key=%q", key)
	}
}

func TestDuplicateResolveValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()
	itemID := insertTmdbItem(t, app, 1, "Validate Movie", 2020)
	paths := writeDupTree(t, root, "Validate/A.mkv", "Validate/B.mkv")
	fileA := insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: itemID, path: paths[0], size: 100, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: itemID, path: paths[1], size: 200, resolution: "720p", mediaSource: "WEB-DL"})
	runDuplicateScan(t, app, admin)

	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve", `{}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing media_item_id status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve", fmt.Sprintf(`{"media_item_id":%d}`, itemID), nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("no keep choice status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.duplicates.keepChoiceRequired" {
		t.Fatalf("no keep choice key=%q", key)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve",
		fmt.Sprintf(`{"media_item_id":%d,"keep_file_id":%d,"keep_all":true}`, itemID, fileA), nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("two choices status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve",
		fmt.Sprintf(`{"media_item_id":%d,"keep_version":"1080p"}`, itemID), nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad version key status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.duplicates.versionKeyRequired" {
		t.Fatalf("bad version key key=%q", key)
	}
	for _, body := range []string{
		fmt.Sprintf(`{"media_item_id":%d,"season_number":null,"keep_all":true}`, itemID),
		fmt.Sprintf(`{"media_item_id":%d,"keep_all":null}`, itemID),
		fmt.Sprintf(`{"media_item_id":%d,"keep_all":true,"season_number":"x"}`, itemID),
	} {
		rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve", body, nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid payload %s status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}

	// resolve-all validation.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve-all", `{}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("resolve-all missing tier status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve-all", `{"tier":"nope"}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("resolve-all bad tier status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve-all", `{"tier":"safe","review_kind":"hdr"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("review_kind scope status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.duplicates.reviewKindScope" {
		t.Fatalf("review_kind scope key=%q", key)
	}
	for _, body := range []string{
		`{"tier":"review","review_kind":"nope"}`,
		`{"tier":"safe","keep_all":null}`,
		`{"tier":"safe","library_id":"x"}`,
	} {
		rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve-all", body, nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("resolve-all invalid %s status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}
}

func TestDuplicateResolveAllTiersAndStale(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()
	dur := int64(1200)

	// Two identical (safe) movies.
	safeItem1 := insertTmdbItem(t, app, 1, "Safe One", 2020)
	safe1 := writeDupTree(t, root, "Safe1/A.mkv", "Safe1/B.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: safeItem1, path: safe1[0], size: 100, duration: &dur, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: safeItem1, path: safe1[1], size: 100, duration: &dur, resolution: "1080p", mediaSource: "WEB-DL"})
	safeItem2 := insertTmdbItem(t, app, 1, "Safe Two", 2021)
	safe2 := writeDupTree(t, root, "Safe2/A.mkv", "Safe2/B.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: safeItem2, path: safe2[0], size: 100, duration: &dur, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: safeItem2, path: safe2[1], size: 100, duration: &dur, resolution: "1080p", mediaSource: "WEB-DL"})

	// One ladder-suggested movie.
	suggestItem := insertTmdbItem(t, app, 1, "Suggested One", 2022)
	suggest := writeDupTree(t, root, "Suggest/1080.mkv", "Suggest/720.mkv")
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: suggestItem, path: suggest[0], size: 1000, resolution: "1080p", mediaSource: "WEB-DL"})
	insertDupFile(t, app, dupFileSpec{libraryID: 1, itemID: suggestItem, path: suggest[1], size: 500, resolution: "720p", mediaSource: "WEB-DL"})
	runDuplicateScan(t, app, admin)

	// Resolve the whole safe tier in one batch.
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve-all", `{"tier":"safe"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve-all safe status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["done"].(float64) != 2 || data["remaining"].(float64) != 0 {
		t.Fatalf("resolve-all safe data=%v", data)
	}
	if msg, _ := decodeJSON(t, rec)["message"].(string); msg != "已移入回收站 2 个文件" {
		t.Fatalf("resolve-all safe message=%q", msg)
	}
	rows := readDuplicateRows(t, app)
	if len(rows) != 1 || rows[0].Tier != "suggested" {
		t.Fatalf("rows after safe cleanup=%+v", rows)
	}
	// One file of each safe movie survives on disk.
	for _, pair := range [][]string{safe1, safe2} {
		remaining := 0
		for _, p := range pair {
			if _, err := os.Stat(p); err == nil {
				remaining++
			}
		}
		if remaining != 1 {
			t.Fatalf("safe pair %v remaining=%d", pair, remaining)
		}
	}

	// Keep the whole suggested tier: mark kept and touch no files.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve-all", `{"tier":"suggested","keep_all":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve-all suggested keep_all status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["done"].(float64) != 2 {
		t.Fatalf("resolve-all suggested data=%v", data)
	}
	for _, p := range suggest {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("keep_all touched disk: %v", err)
		}
	}
	if rows := readDuplicateRows(t, app); len(rows) != 0 {
		t.Fatalf("rows after keep_all=%+v", rows)
	}

	// A stale conclusion is never acted on; the response says to rescan.
	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO library_duplicate_unit (created_at, updated_at, library_id,
  media_item_id, season_number, episode_number, bucket, tier, file_ids, suggested_file_id,
  extra_files, extra_bytes, scanned_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		now, now, 1, suggestItem, 0, 0, "versions", "review", "[999999]", 1, 1, 50, now); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve-all", `{"tier":"review"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("stale resolve-all status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg, _ := decodeJSON(t, rec)["message"].(string); msg != "这一组的结果已经过期（库里有过改动），请重新扫描" {
		t.Fatalf("stale message=%q", msg)
	}

	// An oversized single unit cannot fit any batch; the response explains the
	// per-item path instead of saying zero files were moved.
	if _, err := app.DB.SQL.Exec(`DELETE FROM library_duplicate_unit WHERE file_ids = '[999999]'`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO library_duplicate_unit (created_at, updated_at, library_id,
  media_item_id, season_number, episode_number, bucket, tier, file_ids, suggested_file_id,
  extra_files, extra_bytes, scanned_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		now, now, 1, safeItem1, 0, 0, "versions", "review", "[1,2]", 1, 501, 50, now); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/duplicate-files/resolve-all", `{"tier":"review","keep_all":false}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("oversized resolve-all status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["done"].(float64) != 0 || data["remaining"].(float64) != 501 {
		t.Fatalf("oversized data=%v", data)
	}
	if msg, _ := decodeJSON(t, rec)["message"].(string); !strings.Contains(msg, "超过单次上限") {
		t.Fatalf("oversized message=%q", msg)
	}
}
