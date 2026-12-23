package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/jobs"
)

func newReelClipTestApp(t *testing.T) *App {
	t.Helper()
	app := newReelTestApp(t)
	app.reelClipNoWorker = true
	app.reelClipPoll = 10 * time.Millisecond
	mediaDir := t.TempDir()
	for _, spec := range []struct {
		id   int64
		name string
	}{
		{1, "movie.mkv"},
		{2, "show.mkv"},
	} {
		p := writeMediaFile(t, mediaDir, spec.name, []byte("FAKE"))
		setFileRow(t, app, spec.id, p, "mkv")
	}
	return app
}

func addReelClipMovie(t *testing.T, app *App, title string) (itemID, fileID int64) {
	t.Helper()
	itemID = insertTmdbItem(t, app, 1, title, 2021)
	path := writeMediaFile(t, t.TempDir(), fmt.Sprintf("movie-%d.mkv", itemID), []byte("FAKE"))
	fileID = insertLibraryFile(t, app, 1, &itemID, path, int64(len("FAKE")), "mkv", nil)
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET duration_seconds=3600, frame_rate=50, audio_streams='[]', subtitle_streams='[]' WHERE id=?`, fileID); err != nil {
		t.Fatal(err)
	}
	return itemID, fileID
}

func useReelClipIndex(t *testing.T, app *App) {
	t.Helper()
	idx := reelTestIndex(3600, func(ts float64) float64 {
		if ts >= 1800 && ts < 1900 {
			return 2_000_000
		}
		return 1_000_000
	}, 2.0, nil, "matroska")
	prev := reelReadContainerIndex
	reelReadContainerIndex = func(string) *reelContainerIndex { return idx }
	t.Cleanup(func() { reelReadContainerIndex = prev })
}

func waitReelClip(t *testing.T, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func reelClipTestEnable(t *testing.T, app *App, admin []*http.Cookie, on bool) map[string]any {
	t.Helper()
	body := fmt.Sprintf(`{"reel_clips_enabled":%t}`, on)
	rec := doRequest(t, app, http.MethodPut, "/api/v1/playback/policy", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("policy put %t status=%d body=%s", on, rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func reelClipTestPolicy(t *testing.T, app *App, cookies []*http.Cookie) map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodGet, "/api/v1/reels/clips/policy", "", nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clip policy status=%d body=%s", rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func setReelGlobalPrefs(t *testing.T, app *App, raw string) {
	t.Helper()
	if err := app.Store.SetRaw(context.Background(), "ui.preferences", raw); err != nil {
		t.Fatal(err)
	}
}

func setReelMemberPrefs(t *testing.T, app *App, memberID int64, raw string) {
	t.Helper()
	if _, err := app.DB.SQL.Exec(`UPDATE member SET ui_prefs=? WHERE id=?`, raw, memberID); err != nil {
		t.Fatal(err)
	}
}

func reelClipTestJobs(t *testing.T, app *App, admin []*http.Cookie, query string) []map[string]any {
	t.Helper()
	target := "/api/v1/jobs?job_type=reels.clips"
	if query != "" {
		target += "&" + query
	}
	rec := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("jobs %s status=%d body=%s", query, rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	raw, _ := data["items"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, it := range raw {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func reelClipTestFirstJob(t *testing.T, app *App, admin []*http.Cookie, query string) map[string]any {
	t.Helper()
	list := reelClipTestJobs(t, app, admin, query)
	if len(list) == 0 {
		return nil
	}
	return list[0]
}

func reelClipTestWaitPlanned(t *testing.T, app *App, wantQueued int) {
	t.Helper()
	waitReelClip(t, fmt.Sprintf("planned queue=%d", wantQueued), func() bool {
		m := app.clips
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.planned && len(m.queued) == wantQueued
	})
}

func reelClipTestSnapshot(app *App) (pending int, queued map[int64]int, tiers [reelClipTierCount][]int64, preempt, drop bool) {
	m := app.clips
	m.mu.Lock()
	defer m.mu.Unlock()
	pending = m.pendingLocked()
	queued = make(map[int64]int, len(m.queued))
	for k, v := range m.queued {
		queued[k] = v
	}
	for i := range m.tiers {
		tiers[i] = append([]int64(nil), m.tiers[i]...)
	}
	return pending, queued, tiers, m.preempt, m.dropCurrent
}

func reelTestMakeClip(t *testing.T, app *App, itemID int64, payload []byte) reelClipInfo {
	t.Helper()
	ctx := context.Background()
	libs, err := app.reelClipLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	filesByItem, err := app.reelFilesOf(ctx, []int64{itemID}, sortedLibIDs(libs))
	if err != nil {
		t.Fatal(err)
	}
	files := filesByItem[itemID]
	if len(files) == 0 {
		t.Fatalf("no files for item %d", itemID)
	}
	kind := reelUnitKind(libs[files[0].LibraryID])
	file := reelChooseFile(files, kind)
	if file == nil {
		t.Fatalf("no chosen file for item %d", itemID)
	}
	call := app.reelStartSegmentCall(reelFileRefFromFile(file, kind))
	<-call.done
	seg := call.seg
	if seg == nil {
		t.Fatalf("no segment for item %d", itemID)
	}
	part := filepath.Join(app.Cfg.ReelsClipsDir, fmt.Sprintf("%d", file.ID), ".tmp.part")
	if err := os.MkdirAll(filepath.Dir(part), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := app.reelClipInstall(file, seg, part)
	if err != nil {
		t.Fatalf("install clip: %v", err)
	}
	return info
}

func reelClipTestItemIDs(t *testing.T, feed map[string]any) []int64 {
	t.Helper()
	raw, _ := feed["items"].([]any)
	out := make([]int64, 0, len(raw))
	for _, it := range raw {
		m, _ := it.(map[string]any)
		title, _ := m["title"].(map[string]any)
		id, _ := title["media_item_id"].(float64)
		out = append(out, int64(id))
	}
	return out
}

func TestReelsClipsSwitchPlansLibraryAndProgress(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	useReelClipIndex(t, app)
	addReelClipMovie(t, app, "电影A")
	addReelClipMovie(t, app, "电影B")

	polRec := doRequest(t, app, http.MethodGet, "/api/v1/playback/policy", "", nil, admin...)
	if polRec.Code != http.StatusOK {
		t.Fatalf("policy get status=%d body=%s", polRec.Code, polRec.Body.String())
	}
	policy := dataMap(t, polRec)
	if policy["reel_clips_enabled"] != false || policy["reel_clips_progress"] != nil {
		t.Fatalf("default policy=%v", policy)
	}
	feed := reelTestFeed(t, app, admin, "modes=seek,clip")
	if got := reelClipTestItemIDs(t, feed); len(got) != 4 {
		t.Fatalf("feed items=%v", got)
	}
	for _, raw := range feed["items"].([]any) {
		play := raw.(map[string]any)["play"].(map[string]any)
		if play["mode"] != "seek" || play["clip_url"] != nil {
			t.Fatalf("disabled play=%v", play)
		}
	}
	if feed["clips"] != nil {
		t.Fatalf("disabled clips=%v", feed["clips"])
	}
	if p := reelTestPreview(t, app, admin, 1, "modes=seek,clip"); p == nil || p["play"].(map[string]any)["mode"] != "seek" {
		t.Fatalf("disabled preview=%v", p)
	}
	if pending, _, _, _, _ := reelClipTestSnapshot(app); pending != 0 {
		t.Fatalf("disabled pending=%d", pending)
	}

	data := reelClipTestEnable(t, app, admin, true)
	if data["reel_clips_enabled"] != true {
		t.Fatalf("enabled policy=%v", data)
	}
	prog := data["reel_clips_progress"].(map[string]any)
	if prog["ready"].(float64) != 0 || prog["total"].(float64) != 4 || prog["state"] != "running" {
		t.Fatalf("enabled progress=%v", prog)
	}
	job := reelClipTestFirstJob(t, app, admin, "active_only=true")
	if job == nil {
		t.Fatal("no active clip job")
	}
	if job["subject"] != "片段预切" || job["origin"] != "user" {
		t.Fatalf("job=%v", job)
	}
	reelClipTestWaitPlanned(t, app, 4)
	_, queued, _, _, _ := reelClipTestSnapshot(app)
	for _, id := range []int64{1, 2, 3, 4} {
		if _, ok := queued[id]; !ok {
			t.Fatalf("queued missing %d: %v", id, queued)
		}
	}

	reelClipTestEnable(t, app, admin, false)
	waitReelClip(t, "queue cleared on disable", func() bool {
		pending, _, _, _, _ := reelClipTestSnapshot(app)
		return pending == 0
	})
	waitReelClip(t, "job cancelled on disable", func() bool {
		j := reelClipTestFirstJob(t, app, admin, "active_only=false")
		if j == nil || j["status"] != "cancelled" {
			return false
		}
		by, _ := j["cancel_requested_by"].(string)
		return strings.HasPrefix(by, "system:")
	})
}

func TestReelsClipsJobProgressAndFinish(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	useReelClipIndex(t, app)
	addReelClipMovie(t, app, "电影A")
	addReelClipMovie(t, app, "电影B")
	reelClipTestEnable(t, app, admin, true)
	job := reelClipTestFirstJob(t, app, admin, "active_only=true")
	if job == nil {
		t.Fatal("no active clip job")
	}
	reelClipTestWaitPlanned(t, app, 4)

	reelTestMakeClip(t, app, 1, []byte("MP4CLIP!"))
	var progressed map[string]any
	waitReelClip(t, "job progress current=1", func() bool {
		j := reelClipTestFirstJob(t, app, admin, "active_only=false")
		if j == nil {
			return false
		}
		progress, _ := j["progress"].(map[string]any)
		if progress == nil || progress["current"] != float64(1) {
			return false
		}
		progressed = j
		return true
	})
	prog := progressed["progress"].(map[string]any)
	if prog["message"] != "已切 1 / 4 部" {
		t.Fatalf("progress message=%v", prog["message"])
	}
	details := prog["details"].(map[string]any)
	if details["remaining"].(float64) != 4 {
		t.Fatalf("progress details=%v", details)
	}
	for _, id := range []int64{2, 3, 4} {
		reelTestMakeClip(t, app, id, []byte("MP4CLIP!"))
	}
	app.clips.clear()
	var done map[string]any
	waitReelClip(t, "job succeeded", func() bool {
		j := reelClipTestFirstJob(t, app, admin, "active_only=false")
		if j == nil || j["status"] != "succeeded" {
			return false
		}
		done = j
		return true
	})
	result := done["result"].(map[string]any)
	if result["message"] != "新切 4 部，共 4 / 4 部有片段" {
		t.Fatalf("result=%v", result)
	}
}

func TestReelsClipsCancelRetryAndNoAutoRestart(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	useReelClipIndex(t, app)
	addReelClipMovie(t, app, "电影A")
	addReelClipMovie(t, app, "电影B")
	reelClipTestEnable(t, app, admin, true)
	reelClipTestWaitPlanned(t, app, 4)
	job := reelClipTestFirstJob(t, app, admin, "active_only=true")
	if job == nil {
		t.Fatal("no active clip job")
	}
	setReelGlobalPrefs(t, app, `{"reels":{"use_clips":true}}`)

	m := app.clips
	m.mu.Lock()
	m.current = m.popLocked(reelClipTierOther)
	m.mu.Unlock()
	if m.current == nil {
		t.Fatal("no current job to simulate")
	}
	cutting := m.current.itemID
	rec := doRequest(t, app, http.MethodPost, "/api/v1/jobs/"+job["id"].(string)+"/cancel", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitReelClip(t, "job cancelled", func() bool {
		j := reelClipTestFirstJob(t, app, admin, "active_only=false")
		return j != nil && j["status"] == "cancelled"
	})
	pending, queued, _, preempt, drop := reelClipTestSnapshot(app)
	if pending != 1 || len(queued) != 0 || !preempt || !drop {
		t.Fatalf("queue after cancel pending=%d queued=%v preempt=%v drop=%v", pending, queued, preempt, drop)
	}
	if pol := reelClipTestEnable(t, app, admin, true); pol["reel_clips_enabled"] != true {
		t.Fatalf("policy after cancel=%v", pol)
	}
	m.mu.Lock()
	m.current = nil
	m.plannedPools = map[string]time.Time{}
	m.mu.Unlock()
	var rest int64
	for _, id := range []int64{1, 2, 3, 4} {
		if id != cutting {
			rest = id
			break
		}
	}
	if p := reelTestPreview(t, app, admin, rest, "modes=seek,clip"); p != nil {
		t.Fatalf("preview missing should be nil: %v", p)
	}
	_, _, tiers, _, _ := reelClipTestSnapshot(app)
	if len(tiers[reelClipTierNow]) == 0 || tiers[reelClipTierNow][0] != rest {
		t.Fatalf("tier now=%v", tiers[reelClipTierNow])
	}
	feed := reelTestFeed(t, app, admin, "modes=seek,clip")
	if len(reelClipTestItemIDs(t, feed)) != 0 {
		t.Fatalf("feed before clips=%v", feed)
	}
	time.Sleep(50 * time.Millisecond)
	if active := reelClipTestJobs(t, app, admin, "active_only=true"); len(active) != 0 {
		t.Fatalf("feed auto-started job: %v", active)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/jobs/"+job["id"].(string)+"/retry", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("retry status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitReelClip(t, "retry repopulates queue", func() bool {
		_, queued, _, _, _ := reelClipTestSnapshot(app)
		if len(queued) != 4 {
			return false
		}
		for _, id := range []int64{1, 2, 3, 4} {
			if _, ok := queued[id]; !ok {
				return false
			}
		}
		return true
	})
	m.mu.Lock()
	_, cancelled := m.userCancelled["film"]
	m.mu.Unlock()
	if cancelled {
		t.Fatal("user_cancelled not cleared after retry")
	}
}

func TestReelsClipsJobResumesAfterRestart(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	useReelClipIndex(t, app)
	addReelClipMovie(t, app, "电影A")
	addReelClipMovie(t, app, "电影B")
	reelClipTestEnable(t, app, admin, true)
	reelClipTestWaitPlanned(t, app, 4)
	reelTestMakeClip(t, app, 1, []byte("MP4CLIP!"))
	old := app.Dispatcher
	old.Close(context.Background())
	app.Dispatcher = nil
	var paused map[string]any
	waitReelClip(t, "job paused on shutdown", func() bool {
		j := reelClipTestFirstJob(t, app, admin, "active_only=false")
		if j == nil || j["status"] != "queued" {
			return false
		}
		progress, _ := j["progress"].(map[string]any)
		if progress == nil || progress["message"] != "服务正在重启，启动后会自动继续" {
			return false
		}
		paused = j
		return true
	})
	if paused == nil {
		t.Fatal("missing paused job")
	}
	// New process: in-memory queue/registry are gone.
	app.clips = newReelClipManager(app)
	d := jobs.NewDispatcher(app.Jobs, jobs.DefaultParallel)
	app.Dispatcher = d
	app.Jobs.OnChange = func() {
		app.JobHub.Notify()
		d.Wake()
	}
	d.Start(context.Background())
	waitReelClip(t, "restart plans remaining three", func() bool {
		m := app.clips
		m.mu.Lock()
		defer m.mu.Unlock()
		if !m.planned || len(m.queued) != 3 {
			return false
		}
		for _, id := range []int64{2, 3, 4} {
			if _, ok := m.queued[id]; !ok {
				return false
			}
		}
		return true
	})
	var running map[string]any
	waitReelClip(t, "restarted job progress current=1", func() bool {
		j := reelClipTestFirstJob(t, app, admin, "active_only=false")
		if j == nil || j["status"] != "running" || j["attempt"] != float64(1) {
			return false
		}
		progress, _ := j["progress"].(map[string]any)
		if progress == nil || progress["current"] != float64(1) {
			return false
		}
		running = j
		return true
	})
	if running == nil {
		t.Fatal("missing running job")
	}
	for _, id := range []int64{2, 3, 4} {
		reelTestMakeClip(t, app, id, []byte("MP4CLIP!"))
	}
	app.clips.clear()
	var done map[string]any
	waitReelClip(t, "restarted job succeeded", func() bool {
		j := reelClipTestFirstJob(t, app, admin, "active_only=false")
		if j == nil || j["status"] != "succeeded" {
			return false
		}
		done = j
		return true
	})
	result := done["result"].(map[string]any)
	if result["message"] != "新切 4 部，共 4 / 4 部有片段" {
		t.Fatalf("restart result=%v", result)
	}
}

func TestReelsClipsNoNewJobWhenNothingLeft(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	useReelClipIndex(t, app)
	reelTestMakeClip(t, app, 1, []byte("MP4CLIP!"))
	reelTestMakeClip(t, app, 2, []byte("MP4CLIP!"))
	reelClipTestEnable(t, app, admin, true)
	var done map[string]any
	waitReelClip(t, "job succeeded with nothing to cut", func() bool {
		j := reelClipTestFirstJob(t, app, admin, "active_only=false")
		if j == nil || j["status"] != "succeeded" {
			return false
		}
		done = j
		return true
	})
	result := done["result"].(map[string]any)
	if result["message"] != "新切 0 部，共 2 / 2 部有片段" {
		t.Fatalf("result=%v", result)
	}
	setReelGlobalPrefs(t, app, `{"reels":{"use_clips":true}}`)
	app.clips.mu.Lock()
	app.clips.plannedPools = map[string]time.Time{}
	app.clips.mu.Unlock()
	feed := reelTestFeed(t, app, admin, "modes=seek,clip")
	if feed["clips"].(map[string]any)["state"] != "done" {
		t.Fatalf("feed=%v", feed)
	}
	time.Sleep(50 * time.Millisecond)
	if all := reelClipTestJobs(t, app, admin, "active_only=false"); len(all) != 1 {
		t.Fatalf("jobs=%d %v", len(all), all)
	}
}

func TestReelsClipsFeedModePagingAndRoute(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	useReelClipIndex(t, app)
	addReelClipMovie(t, app, "电影A")
	addReelClipMovie(t, app, "电影B")
	reelClipTestEnable(t, app, admin, true)
	setReelGlobalPrefs(t, app, `{"reels":{"use_clips":true}}`)
	reelClipTestWaitPlanned(t, app, 4)
	info := reelTestMakeClip(t, app, 1, []byte("MP4CLIP!"))
	data := reelTestFeed(t, app, admin, "modes=seek,clip")
	ids := reelClipTestItemIDs(t, data)
	if len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("clip feed ids=%v", ids)
	}
	if data["has_more"] != false {
		t.Fatalf("has_more=%v", data["has_more"])
	}
	clips := data["clips"].(map[string]any)
	if clips["ready"].(float64) != 1 || clips["total"].(float64) != 4 {
		t.Fatalf("clips=%v", clips)
	}
	item := data["items"].([]any)[0].(map[string]any)
	play := item["play"].(map[string]any)
	prefix := fmt.Sprintf("%s?token=", info.urlPath())
	if play["mode"] != "clip" || !strings.HasPrefix(play["clip_url"].(string), prefix) {
		t.Fatalf("play=%v", play)
	}
	if play["clip_size_bytes"].(float64) != float64(info.SizeBytes) || len(play["prefetch"].([]any)) != 0 {
		t.Fatalf("play=%v", play)
	}
	if !strings.HasPrefix(play["stream_url"].(string), fmt.Sprintf("/api/v1/playback/files/%d/stream?token=", info.FileID)) {
		t.Fatalf("stream=%v", play["stream_url"])
	}
	seg := item["segment"].(map[string]any)
	if int64(seg["start_ms"].(float64)) != info.StartMS {
		t.Fatalf("segment=%v", seg)
	}
	clipURL := play["clip_url"].(string)
	rec := doRequest(t, app, http.MethodGet, clipURL, "", map[string]string{"Range": "bytes=0-7"})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("clip range status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "MP4CLIP!" || rec.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("clip range body=%q type=%q", rec.Body.String(), rec.Header().Get("Content-Type"))
	}

	// Old apps keep getting originals while clips are on.
	old := reelTestFeed(t, app, admin, "modes=seek")
	if len(reelClipTestItemIDs(t, old)) != 4 || old["clips"] != nil {
		t.Fatalf("old feed=%v", old)
	}
	for _, raw := range old["items"].([]any) {
		p := raw.(map[string]any)["play"].(map[string]any)
		if p["mode"] != "seek" || p["clip_url"] != nil {
			t.Fatalf("old play=%v", p)
		}
	}
}

func TestReelsClipsFeedPagingFollowsDrawOrder(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	useReelClipIndex(t, app)
	for i := 0; i < 6; i++ {
		addReelClipMovie(t, app, fmt.Sprintf("电影%d", i))
	}
	reelClipTestEnable(t, app, admin, true)
	setReelGlobalPrefs(t, app, `{"reels":{"use_clips":true}}`)
	reelClipTestWaitPlanned(t, app, 8)
	cut := []int64{1, 3, 4, 5, 6}
	for _, id := range cut {
		reelTestMakeClip(t, app, id, []byte("MP4CLIP!"))
	}
	first := reelTestFeed(t, app, admin, "modes=seek,clip&limit=2")
	seen := reelClipTestItemIDs(t, first)
	page := first
	offset := int64(page["next_offset"].(float64))
	for page["has_more"] == true {
		next := reelTestFeed(t, app, admin, fmt.Sprintf("modes=seek,clip&limit=2&seed=%d&offset=%d", int64(first["seed"].(float64)), offset))
		seen = append(seen, reelClipTestItemIDs(t, next)...)
		page = next
		offset = int64(page["next_offset"].(float64))
	}
	if len(seen) != len(cut) {
		t.Fatalf("seen=%v cut=%v", seen, cut)
	}
	cutSet := map[int64]bool{}
	for _, id := range cut {
		cutSet[id] = true
	}
	for _, id := range seen {
		if !cutSet[id] {
			t.Fatalf("seen unexpected id %d (%v)", id, seen)
		}
	}
	seek := reelTestFeed(t, app, admin, fmt.Sprintf("modes=seek&limit=20&seed=%d", int64(first["seed"].(float64))))
	want := make([]int64, 0, len(cut))
	for _, id := range reelClipTestItemIDs(t, seek) {
		if cutSet[id] {
			want = append(want, id)
		}
	}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Fatalf("seen=%v want=%v", seen, want)
	}
}

func TestReelsClipsEmptyPageAndReplacedSource(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	useReelClipIndex(t, app)
	addReelClipMovie(t, app, "电影A")
	reelClipTestEnable(t, app, admin, true)
	setReelGlobalPrefs(t, app, `{"reels":{"use_clips":true}}`)
	reelClipTestWaitPlanned(t, app, 3)
	empty := reelTestFeed(t, app, admin, "modes=seek,clip")
	if len(reelClipTestItemIDs(t, empty)) != 0 || empty["has_more"] != false {
		t.Fatalf("empty feed=%v", empty)
	}
	clips := empty["clips"].(map[string]any)
	if clips["ready"].(float64) != 0 || clips["total"].(float64) != 3 || clips["state"] != "running" {
		t.Fatalf("empty clips=%v", clips)
	}
	reelTestMakeClip(t, app, 1, []byte("MP4CLIP!"))
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET size_bytes = size_bytes + 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	data := reelTestFeed(t, app, admin, "modes=seek,clip")
	if len(reelClipTestItemIDs(t, data)) != 0 {
		t.Fatalf("replaced source should not be served: %v", data)
	}
	_, queued, _, _, _ := reelClipTestSnapshot(app)
	if queued[1] != reelClipTierHome {
		t.Fatalf("replaced source queue=%v", queued)
	}
}

func TestReelsClipsPreviewAndRouteChecks(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	useReelClipIndex(t, app)
	_, added := addReelClipMovie(t, app, "电影A")
	ready := int64(1)
	reelClipTestEnable(t, app, admin, true)
	setReelGlobalPrefs(t, app, `{"reels":{"use_clips":true}}`)
	reelClipTestWaitPlanned(t, app, 3)
	info := reelTestMakeClip(t, app, 1, []byte("MP4CLIP!"))
	item := reelTestPreview(t, app, admin, 1, "modes=seek,clip&source=resume")
	if item == nil {
		t.Fatal("preview clip nil")
	}
	play := item["play"].(map[string]any)
	if play["mode"] != "clip" || !strings.HasPrefix(play["clip_url"].(string), info.urlPath()+"?token=") {
		t.Fatalf("preview play=%v", play)
	}
	if play["subtitle"] != nil {
		t.Fatalf("preview subtitle=%v", play["subtitle"])
	}
	if seg := item["segment"].(map[string]any); seg["method"] != "bitrate" {
		t.Fatalf("preview segment=%v", seg)
	}
	if p := reelTestPreview(t, app, admin, ready, "modes=seek,clip"); p == nil || p["play"].(map[string]any)["mode"] != "clip" {
		t.Fatalf("preview ready=%v", p)
	}
	missing := added
	if p := reelTestPreview(t, app, admin, missing, "modes=seek,clip"); p != nil {
		t.Fatalf("preview missing=%v", p)
	}
	_, _, tiers, _, _ := reelClipTestSnapshot(app)
	if len(tiers[reelClipTierNow]) == 0 || tiers[reelClipTierNow][0] != missing {
		t.Fatalf("preview queue now=%v", tiers[reelClipTierNow])
	}
	if p := reelTestPreview(t, app, admin, missing, "modes=seek"); p == nil || p["play"].(map[string]any)["mode"] != "seek" {
		t.Fatalf("old preview=%v", p)
	}

	feed := reelTestFeed(t, app, admin, "modes=seek,clip")
	clipURL := feed["items"].([]any)[0].(map[string]any)["play"].(map[string]any)["clip_url"].(string)
	token := extractTokenFromURL(t, clipURL)
	cases := []string{
		info.urlPath() + "?token=bogus",
		fmt.Sprintf("/api/v1/reels/clips/%d/1.mp4?token=%s", info.FileID, token),
		fmt.Sprintf("/api/v1/reels/clips/%d/%d.mp4?token=%s", info.FileID+1, info.StartMS, token),
	}
	for _, u := range cases {
		rec := doRequest(t, app, http.MethodGet, u, "", nil, admin...)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("route %s status=%d body=%s", u, rec.Code, rec.Body.String())
		}
	}
}

func TestReelsClipsStatsDisableDeleteAndRegistryRebuild(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	useReelClipIndex(t, app)
	reelClipTestEnable(t, app, admin, true)
	info1 := reelTestMakeClip(t, app, 1, []byte(strings.Repeat("x", 1000)))
	statsRec := doRequest(t, app, http.MethodGet, "/api/v1/reels/clips/stats", "", nil, admin...)
	if statsRec.Code != http.StatusOK {
		t.Fatalf("stats status=%d body=%s", statsRec.Code, statsRec.Body.String())
	}
	stats := dataMap(t, statsRec)
	if stats["count"].(float64) != 1 || stats["bytes"].(float64) != 1000 {
		t.Fatalf("stats=%v", stats)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/reels/clips/stats", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member stats status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodDelete, "/api/v1/reels/clips", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	reelClipTestEnable(t, app, admin, false)
	waitReelClip(t, "disable cancels active job", func() bool {
		return len(reelClipTestJobs(t, app, admin, "active_only=true")) == 0
	})
	if _, err := os.Stat(app.reelClipPath(info1)); err != nil {
		t.Fatalf("disable should keep clip file: %v", err)
	}
	reelTestMakeClip(t, app, 2, []byte("yyyyyyyyyy"))
	prog := reelClipTestEnable(t, app, admin, true)["reel_clips_progress"].(map[string]any)
	if prog["ready"].(float64) != 2 || prog["total"].(float64) != 2 || prog["state"] != "done" {
		t.Fatalf("progress after re-enable=%v", prog)
	}
	delRec := doRequest(t, app, http.MethodDelete, "/api/v1/reels/clips", "", nil, admin...)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", delRec.Code, delRec.Body.String())
	}
	del := dataMap(t, delRec)
	if del["count"].(float64) != 2 || del["bytes"].(float64) != 1010 {
		t.Fatalf("delete stats=%v", del)
	}
	if _, err := os.Stat(app.reelClipPath(info1)); !os.IsNotExist(err) {
		t.Fatalf("clip should be deleted: %v", err)
	}
	after := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/reels/clips/stats", "", nil, admin...))
	if after["count"].(float64) != 0 || after["bytes"].(float64) != 0 {
		t.Fatalf("stats after delete=%v", after)
	}

	// Registry rebuild from disk after a restart, and prune when storage clears.
	info2 := reelTestMakeClip(t, app, 1, []byte("z"))
	app.clips.reg = newReelClipRegistry()
	ready := app.reelClipReadyItemIDs()
	if !ready[1] || ready[2] {
		t.Fatalf("rebuilt ready=%v", ready)
	}
	got := app.reelClipForFile(info2.FileID, info2.StartMS)
	if got == nil || got.SizeBytes != info2.SizeBytes {
		t.Fatalf("rebuilt clip_for_file=%v", got)
	}
	if err := os.Remove(app.reelClipPath(info2)); err != nil {
		t.Fatal(err)
	}
	if ready := app.reelClipReadyItemIDs(); len(ready) != 0 {
		t.Fatalf("ready after delete file=%v", ready)
	}
}

func TestReelsClipsQueueFPSAndCommandSpec(t *testing.T) {
	m := newReelClipManager(nil)
	for _, item := range []int64{1, 2, 3} {
		m.put(item, reelClipTierLibrary)
	}
	m.put(2, reelClipTierHome)
	if got := fmt.Sprint(m.tiers[reelClipTierHome]); got != "[2]" {
		t.Fatalf("upgrade home=%v", got)
	}
	m.put(2, reelClipTierLibrary)
	if m.queued[2] != reelClipTierHome {
		t.Fatalf("downgrade queued=%v", m.queued)
	}
	m.mu.Lock()
	m.current = &reelClipJob{itemID: 9, tier: reelClipTierLibrary}
	m.mu.Unlock()
	for _, item := range []int64{10, 11, 12, 13} {
		m.put(item, reelClipTierNow)
	}
	if got := fmt.Sprint(m.tiers[reelClipTierNow]); got != "[13 12 11]" {
		t.Fatalf("now tiers=%v", got)
	}
	if got := fmt.Sprint(m.tiers[reelClipTierHome]); got != "[10 2]" {
		t.Fatalf("home tiers=%v", got)
	}
	if !m.preempt {
		t.Fatal("preempt not set")
	}
	m.put(11, reelClipTierNow)
	if got := fmt.Sprint(m.tiers[reelClipTierNow]); got != "[11 13 12]" {
		t.Fatalf("now promote=%v", got)
	}
	job := m.pop(reelClipTierNow)
	if job == nil || job.itemID != 11 || job.tier != reelClipTierNow {
		t.Fatalf("pop now=%v", job)
	}
	m.tiers[reelClipTierNow] = nil
	delete(m.queued, 13)
	delete(m.queued, 12)
	if job := m.pop(reelClipTierNow); job != nil {
		t.Fatalf("pop now empty=%v", job)
	}
	job = m.pop(reelClipTierOther)
	if job == nil || job.itemID != 10 || job.tier != reelClipTierHome {
		t.Fatalf("pop other=%v", job)
	}
	m.mu.Lock()
	m.requeueFrontLocked(10, reelClipTierHome)
	first := m.tiers[reelClipTierHome][0]
	m.mu.Unlock()
	if first != 10 {
		t.Fatalf("requeue front=%d", first)
	}

	if reelClipAllowedTier(reelClipLoadTranscoding) != -1 ||
		reelClipAllowedTier(reelClipLoadPlaying) != reelClipTierNow ||
		reelClipAllowedTier(reelClipLoadIdle) != reelClipTierOther {
		t.Fatal("allowed tiers mismatch")
	}
	fpsCases := []struct {
		in   *float64
		want *float64
	}{
		{floatPtr(60), floatPtr(30)},
		{floatPtr(59.94), floatPtr(29.97)},
		{floatPtr(50), floatPtr(25)},
		{floatPtr(30), nil},
		{floatPtr(29.97), nil},
		{floatPtr(24), nil},
		{nil, nil},
	}
	for _, tc := range fpsCases {
		got := reelClipOutputFPS(tc.in)
		if fmt.Sprint(derefFloat(got)) != fmt.Sprint(derefFloat(tc.want)) {
			t.Fatalf("output_fps(%v)=%v want %v", derefFloat(tc.in), derefFloat(got), derefFloat(tc.want))
		}
	}
	audio := "0:a:1?"
	cmd := reelClipBuildCommand([]string{"-ss", "12.000", "-i", "/media/a.mkv"}, 45,
		[]string{"bwdif", "null", reelClipScaleFilter(), "format=yuv420p"},
		floatPtr(30), floatPtr(60), &audio, "/tmp/out.mp4")
	joined := strings.Join(cmd, " ")
	for _, want := range []string{
		"-ss 12.000 -i /media/a.mkv -t 45.000",
		"bwdif,scale='min(1920,iw)':-2:flags=lanczos,format=yuv420p,fps=30",
		"-c:v libx264 -preset faster -crf 23 -maxrate 5000k -bufsize 10000k",
		"-g 60 -keyint_min 60",
		"-map 0:a:1? ",
		"-c:a aac -b:a 128k -ac 2 -ar 48000",
		"-af loudnorm=I=-23:TP=-2:LRA=9,afade=t=in:d=0.15,afade=t=out:st=44.500:d=0.5",
		"-movflags +faststart",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("command missing %q: %s", want, joined)
		}
	}
	if !strings.HasSuffix(cmd[len(cmd)-1], "out.mp4") {
		t.Fatalf("dest=%v", cmd[len(cmd)-1])
	}
	silent := strings.Join(reelClipBuildCommand([]string{"-i", "x"}, 30, []string{"null"}, nil, floatPtr(24), nil, "/tmp/o.mp4"), " ")
	if strings.Contains(silent, "-c:a") || !strings.Contains(silent, "-g 48") {
		t.Fatalf("silent command=%s", silent)
	}
}

func floatPtr(v float64) *float64 { return &v }
func derefFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func TestReelsClipsTwoLevelPrefsAndLegacyFallback(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	useReelClipIndex(t, app)
	_, added := addReelClipMovie(t, app, "电影A")
	ready := int64(1)
	reelClipTestEnable(t, app, admin, true)
	reelClipTestWaitPlanned(t, app, 3)
	_ = reelTestMakeClip(t, app, 1, []byte("MP4CLIP!"))
	member := memberCookies(t, app)

	// Admin off + member on: originals, no clip progress, no tier-0 queue.
	if pol := reelClipTestPolicy(t, app, member); pol["allowed"] != true || pol["preferred"] != false || pol["effective"] != false {
		t.Fatalf("member default policy=%v", pol)
	}
	setReelMemberPrefs(t, app, 1, `{"reels":{"use_clips":true}}`)
	if pol := reelClipTestPolicy(t, app, member); pol["allowed"] != true || pol["preferred"] != true || pol["effective"] != true {
		t.Fatalf("member on policy=%v", pol)
	}
	feed := reelTestFeed(t, app, member, "modes=seek,clip")
	if ids := reelClipTestItemIDs(t, feed); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("member clip feed=%v", feed)
	}
	if feed["items"].([]any)[0].(map[string]any)["play"].(map[string]any)["mode"] != "clip" {
		t.Fatalf("member feed play=%v", feed)
	}
	if feed["clips"].(map[string]any)["ready"].(float64) != 1 || feed["clips"].(map[string]any)["total"].(float64) != 3 {
		t.Fatalf("member feed clips=%v", feed["clips"])
	}
	if item := reelTestPreview(t, app, member, 1, "modes=seek,clip"); item == nil || item["play"].(map[string]any)["mode"] != "clip" {
		t.Fatalf("member preview ready=%v", item)
	}
	missing := added
	if item := reelTestPreview(t, app, member, missing, "modes=seek,clip"); item != nil {
		t.Fatalf("member preview missing=%v", item)
	}
	_, _, tiers, _, _ := reelClipTestSnapshot(app)
	if len(tiers[reelClipTierNow]) == 0 || tiers[reelClipTierNow][0] != missing {
		t.Fatalf("member tier now=%v", tiers[reelClipTierNow])
	}
	setReelMemberPrefs(t, app, 1, `{"reels":{"use_clips":false}}`)
	if pol := reelClipTestPolicy(t, app, member); pol["preferred"] != false || pol["effective"] != false {
		t.Fatalf("member off policy=%v", pol)
	}
	offFeed := reelTestFeed(t, app, member, "modes=seek,clip")
	if offFeed["clips"] != nil || len(reelClipTestItemIDs(t, offFeed)) != 3 {
		t.Fatalf("member off feed=%v", offFeed)
	}
	if item := reelTestPreview(t, app, member, ready, "modes=seek,clip"); item == nil || item["play"].(map[string]any)["mode"] != "seek" {
		t.Fatalf("member off preview=%v", item)
	}
	if pol := reelClipTestEnable(t, app, admin, false); pol["reel_clips_enabled"] != false {
		t.Fatalf("disable policy=%v", pol)
	}
	waitReelClip(t, "disable cancels active job", func() bool {
		return len(reelClipTestJobs(t, app, admin, "active_only=true")) == 0
	})
	if pol := reelClipTestPolicy(t, app, member); pol["allowed"] != false || pol["effective"] != false {
		t.Fatalf("admin off policy=%v", pol)
	}
	setReelMemberPrefs(t, app, 1, `{"reels":{"use_clips":true}}`)
	clipOnly := reelTestFeed(t, app, member, "modes=clip")
	if len(reelClipTestItemIDs(t, clipOnly)) != 0 || clipOnly["clips"] != nil {
		t.Fatalf("clip only admin off=%v", clipOnly)
	}
	if item := reelTestPreview(t, app, member, ready, "modes=seek,clip"); item == nil || item["play"].(map[string]any)["mode"] != "seek" {
		t.Fatalf("admin off preview=%v", item)
	}

	// Legacy/malformed member prefs never 500 and fall back safely.
	reelClipTestEnable(t, app, admin, true)
	reelClipTestWaitPlanned(t, app, 2)
	for _, tc := range []struct {
		raw      string
		expected bool
	}{
		{`{"theme":"silver","home":{"rows":[{"id":"rated"},{"id":"up-next"}]},"poster_badges":{"rating":true,"my_rating":true}}`, false},
		{`{"theme":"silver","home":{"rows":[{"id":"rated"},{"id":"up-next"}]},"reels":{"use_clips":true}}`, true},
		{`{"home":{"rows":[{"id":"legacy_unknown"}]},"reels":null}`, false},
		{`{"reels":"bad"}`, false},
		{`{"reels":{"use_clips":"not-a-bool"}}`, false},
		{`["not-a-dict"]`, false},
		{`{"home":{"rows":[{"id":"legacy_unknown"}]},"reels":{"use_clips":true}}`, true},
	} {
		setReelMemberPrefs(t, app, 1, tc.raw)
		pol := reelClipTestPolicy(t, app, member)
		if pol["preferred"] != tc.expected || pol["effective"] != tc.expected {
			t.Fatalf("prefs %s policy=%v", tc.raw, pol)
		}
		f := reelTestFeed(t, app, member, "modes=seek,clip")
		item := reelTestPreview(t, app, member, ready, "modes=seek,clip")
		if tc.expected {
			if f["clips"] == nil || item == nil || item["play"].(map[string]any)["mode"] != "clip" {
				t.Fatalf("prefs %s expected clip feed=%v preview=%v", tc.raw, f, item)
			}
		} else if f["clips"] != nil || item == nil || item["play"].(map[string]any)["mode"] != "seek" {
			t.Fatalf("prefs %s expected seek feed=%v preview=%v", tc.raw, f, item)
		}
	}

	// Legacy/corrupt admin global prefs.
	for _, tc := range []struct {
		raw      string
		expected bool
	}{
		{`{"home":{"rows":[{"id":"legacy_unknown"}]},"reels":null}`, false},
		{`{"language":"legacy-unknown","reels":{"use_clips":true}}`, true},
		{`{broken json`, false},
	} {
		setReelGlobalPrefs(t, app, tc.raw)
		pol := reelClipTestPolicy(t, app, admin)
		if pol["preferred"] != tc.expected {
			t.Fatalf("global prefs %s policy=%v", tc.raw, pol)
		}
		f := reelTestFeed(t, app, admin, "modes=seek,clip")
		if tc.expected && f["clips"] == nil {
			t.Fatalf("global prefs %s expected clip feed", tc.raw)
		}
		if !tc.expected && f["clips"] != nil {
			t.Fatalf("global prefs %s expected seek feed", tc.raw)
		}
	}

	// Pure parser table mirrors member_prefers_clips tests.
	for _, tc := range []struct {
		raw      string
		expected bool
	}{
		{`null`, false}, {`{}`, false}, {`{"theme":"silver"}`, false},
		{`{"reels":{}}`, false}, {`{"reels":null}`, false}, {`{"reels":"yes"}`, false},
		{`{"reels":{"use_clips":null}}`, false}, {`{"reels":{"use_clips":"not-a-bool"}}`, false},
		{`["unexpected"]`, false}, {`{"home":{"rows":[{"id":"rated"}]}}`, false},
		{`{"home":{"rows":[{"id":"rated"}]},"reels":{"use_clips":true}}`, true},
		{`{"home":{"rows":[{"id":"unknown-legacy"}]}}`, false},
		{`{"home":{"rows":[{"id":"unknown-legacy"}]},"reels":{"use_clips":true}}`, true},
	} {
		parsed, ok := decodeReelPrefsJSON(tc.raw)
		if !ok {
			t.Fatalf("decode %s", tc.raw)
		}
		if got := reelClipUseClipsFromRaw(parsed); got != tc.expected {
			t.Fatalf("use_clips_from_raw(%s)=%v want %v", tc.raw, got, tc.expected)
		}
	}
}

func TestReelsClipsMemberIsolationAndTurningOffKeepsQueue(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	useReelClipIndex(t, app)
	addReelClipMovie(t, app, "电影A")
	ready := int64(1)
	reelClipTestEnable(t, app, admin, true)
	reelClipTestWaitPlanned(t, app, 3)
	info := reelTestMakeClip(t, app, 1, []byte("MP4CLIP!"))
	for _, name := range []string{"alice", "bob"} {
		body := fmt.Sprintf(`{"username":%q,"password":"password123","nickname":%q}`, name, name)
		rec := doRequest(t, app, http.MethodPost, "/api/v1/members", body, nil, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("create %s status=%d body=%s", name, rec.Code, rec.Body.String())
		}
	}
	alice := loginAccount(t, app, "alice", "password123")
	bob := loginAccount(t, app, "bob", "password123")
	if _, err := app.DB.SQL.Exec(`UPDATE member SET ui_prefs=? WHERE username='bob'`, `{"reels":{"use_clips":true}}`); err != nil {
		t.Fatal(err)
	}
	if pol := reelClipTestPolicy(t, app, bob); pol["preferred"] != true || pol["effective"] != true {
		t.Fatalf("bob policy=%v", pol)
	}
	bobFeed := reelTestFeed(t, app, bob, "modes=seek,clip")
	if ids := reelClipTestItemIDs(t, bobFeed); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("bob feed=%v", bobFeed)
	}
	play := bobFeed["items"].([]any)[0].(map[string]any)["play"].(map[string]any)
	if play["mode"] != "clip" || !strings.HasPrefix(play["clip_url"].(string), info.urlPath()+"?token=") {
		t.Fatalf("bob play=%v", play)
	}
	if item := reelTestPreview(t, app, bob, ready, "modes=seek,clip"); item == nil || item["play"].(map[string]any)["mode"] != "clip" {
		t.Fatalf("bob preview=%v", item)
	}
	if pol := reelClipTestPolicy(t, app, alice); pol["preferred"] != false || pol["effective"] != false {
		t.Fatalf("alice policy=%v", pol)
	}
	aliceFeed := reelTestFeed(t, app, alice, "modes=seek,clip")
	if aliceFeed["clips"] != nil || len(reelClipTestItemIDs(t, aliceFeed)) != 3 {
		t.Fatalf("alice feed=%v", aliceFeed)
	}
	if item := reelTestPreview(t, app, alice, ready, "modes=seek,clip"); item == nil || item["play"].(map[string]any)["mode"] != "seek" {
		t.Fatalf("alice preview=%v", item)
	}
	if again := reelTestFeed(t, app, bob, "modes=seek,clip"); reelClipTestItemIDs(t, again)[0] != 1 {
		t.Fatalf("bob feed after alice=%v", again)
	}

	// Turning a member's preference off leaves queue, job, files and stats intact.
	_, queuedBefore, _, _, _ := reelClipTestSnapshot(app)
	jobBefore := reelClipTestFirstJob(t, app, admin, "active_only=true")
	if _, err := app.DB.SQL.Exec(`UPDATE member SET ui_prefs=? WHERE username='bob'`, `{"reels":{"use_clips":false}}`); err != nil {
		t.Fatal(err)
	}
	if f := reelTestFeed(t, app, bob, "modes=seek,clip"); f["clips"] != nil {
		t.Fatalf("bob off feed=%v", f)
	}
	_, queuedAfter, _, _, _ := reelClipTestSnapshot(app)
	if fmt.Sprint(queuedBefore) != fmt.Sprint(queuedAfter) {
		t.Fatalf("queue changed %v -> %v", queuedBefore, queuedAfter)
	}
	jobAfter := reelClipTestFirstJob(t, app, admin, "active_only=true")
	if jobAfter == nil || jobBefore == nil || jobAfter["id"] != jobBefore["id"] {
		t.Fatalf("job changed %v -> %v", jobBefore, jobAfter)
	}
	if _, err := os.Stat(app.reelClipPath(info)); err != nil {
		t.Fatalf("clip file removed: %v", err)
	}
	stats := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/reels/clips/stats", "", nil, admin...))
	if stats["count"].(float64) != 1 || stats["bytes"].(float64) != float64(info.SizeBytes) {
		t.Fatalf("stats=%v", stats)
	}
	if pol := reelClipTestEnable(t, app, admin, true); pol["reel_clips_enabled"] != true {
		t.Fatalf("policy=%v", pol)
	}
}

func writeFakeFFmpeg(t *testing.T, dir, body string) {
	t.Helper()
	path := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestReelsClipsGenerateInstallAndFailure(t *testing.T) {
	app := newReelClipTestApp(t)
	useReelClipIndex(t, app)
	fakeDir := t.TempDir()
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	logPath := filepath.Join(t.TempDir(), "ffmpeg.log")
	writeFakeFFmpeg(t, fakeDir, `
last=""
is_probe=0
is_fix=0
for a in "$@"; do
  last="$a"
  case "$a" in
    *ebur128*|*-encoders*) is_probe=1 ;;
    volume=*) is_fix=1 ;;
  esac
done
echo "$@" >> `+logPath+`
if [ "$is_probe" = 1 ]; then
  echo "I: -25.0 LUFS" >&2
  exit 0
fi
printf 'FAKEMP4DATA' > "$last"
exit 0
`)
	ctx := context.Background()
	libs, err := app.reelClipLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	filesByItem, err := app.reelFilesOf(ctx, []int64{1}, sortedLibIDs(libs))
	if err != nil {
		t.Fatal(err)
	}
	file := filesByItem[1][0]
	seg := &reelSegment{FileID: file.ID, StartMS: 20000, EndMS: 50000, Method: "bitrate", Score: 1}
	info, err := app.reelClipGenerate(ctx, &file, seg, nil)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if st, err := os.Stat(app.reelClipPath(info)); err != nil || st.Size() != info.SizeBytes || info.SizeBytes == 0 {
		t.Fatalf("clip file=%v info=%v", st, info)
	}
	if ready := app.reelClipReadyClip(&file, seg); ready == nil || ready.StartMS != 20000 {
		t.Fatalf("ready_clip=%v", ready)
	}
	sidecar := app.reelClipPath(info) + ".json"
	raw, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	if record["v"].(float64) != float64(reelClipVersion) || record["media_item_id"].(float64) != 1 ||
		record["file_id"].(float64) != float64(file.ID) || record["start_ms"].(float64) != 20000 {
		t.Fatalf("sidecar=%v", record)
	}
	// Re-cut at a different start: old file and sidecar are deleted.
	moved := &reelSegment{FileID: file.ID, StartMS: 30000, EndMS: 60000, Method: "bitrate", Score: 1}
	if _, err := app.reelClipGenerate(ctx, &file, moved, nil); err != nil {
		t.Fatalf("re-generate: %v", err)
	}
	if _, err := os.Stat(app.reelClipPath(info)); !os.IsNotExist(err) {
		t.Fatalf("old clip still exists: %v", err)
	}
	folder := filepath.Join(app.Cfg.ReelsClipsDir, fmt.Sprintf("%d", file.ID))
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("folder entries=%v", names)
	}
	logRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logRaw)
	if !strings.Contains(logText, "-vf bwdif=mode=send_frame:deint=interlaced,scale='min(1920,iw)':-2:flags=lanczos,format=yuv420p") ||
		!strings.Contains(logText, "-af loudnorm=I=-23:TP=-2:LRA=9") ||
		!strings.Contains(logText, "volume=2.00dB,alimiter=limit=0.79:level=false") {
		t.Fatalf("ffmpeg log=%s", logText)
	}

	// Failure path records a clip error with stderr tail and removes the part.
	writeFakeFFmpeg(t, fakeDir, `echo "decoder exploded" >&2; exit 1`)
	badSeg := &reelSegment{FileID: file.ID, StartMS: 40000, EndMS: 70000, Method: "bitrate", Score: 1}
	if _, err := app.reelClipGenerate(ctx, &file, badSeg, nil); err == nil {
		t.Fatal("expected generation failure")
	} else if !strings.Contains(err.Error(), "decoder exploded") {
		t.Fatalf("error=%v", err)
	}
	if entries, _ := os.ReadDir(folder); len(entries) != 2 {
		t.Fatalf("failure left temp files: %v", entries)
	}
}

func TestReelsClipsEndToEndPreviewQueuesThenServes(t *testing.T) {
	app := newReelClipTestApp(t)
	admin := adminCookies(t, app)
	useReelClipIndex(t, app)
	fakeDir := t.TempDir()
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeFakeFFmpeg(t, fakeDir, `
last=""
is_probe=0
for a in "$@"; do
  last="$a"
  case "$a" in
    *ebur128*|*-encoders*) is_probe=1 ;;
  esac
done
if [ "$is_probe" = 1 ]; then
  echo "I: -23.0 LUFS" >&2
  exit 0
fi
dd if=/dev/zero of="$last" bs=4096 count=1 2>/dev/null
exit 0
`)
	reelClipTestEnable(t, app, admin, true)
	setReelGlobalPrefs(t, app, `{"reels":{"use_clips":true}}`)
	reelClipTestWaitPlanned(t, app, 2)
	if item := reelTestPreview(t, app, admin, 1, "modes=seek,clip"); item != nil {
		t.Fatalf("preview before cut=%v", item)
	}
	_, _, tiers, _, _ := reelClipTestSnapshot(app)
	if len(tiers[reelClipTierNow]) == 0 || tiers[reelClipTierNow][0] != 1 {
		t.Fatalf("preview did not queue tier now: %v", tiers)
	}
	app.reelClipNoWorker = false
	app.clips.startWorker()
	var item map[string]any
	waitReelClip(t, "preview clip served after cut", func() bool {
		item = reelTestPreview(t, app, admin, 1, "modes=seek,clip")
		return item != nil
	})
	play := item["play"].(map[string]any)
	if play["mode"] != "clip" || play["subtitle"] != nil {
		t.Fatalf("preview play=%v", play)
	}
	seg := item["segment"].(map[string]any)
	durMS := seg["end_ms"].(float64) - seg["start_ms"].(float64)
	if durMS < 30000 || durMS > 60000 {
		t.Fatalf("clip duration=%v", durMS)
	}
	rec := doRequest(t, app, http.MethodGet, play["clip_url"].(string), "", map[string]string{"Range": "bytes=0-1023"})
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 1024 {
		t.Fatalf("clip range status=%d len=%d", rec.Code, rec.Body.Len())
	}
	feed := reelTestFeed(t, app, admin, "modes=seek,clip")
	found := false
	for _, id := range reelClipTestItemIDs(t, feed) {
		if id == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("clip feed missing item: %v", feed)
	}
	if feed["clips"].(map[string]any)["ready"].(float64) < 1 {
		t.Fatalf("clip feed progress=%v", feed["clips"])
	}
	// Make sure the URL helper is still exercised for token parsing.
	if token := extractTokenFromURL(t, play["clip_url"].(string)); token == "" {
		t.Fatal("empty clip token")
	}
}
