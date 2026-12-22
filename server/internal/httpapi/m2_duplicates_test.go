package httpapi

import (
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
}
