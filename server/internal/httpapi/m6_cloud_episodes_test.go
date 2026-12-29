package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/auth"
)

func TestCloudTVShareImportAutoDetectsEpisodes(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addShow(910, "自动检测分享剧集", 2024, 2)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	fake.mu.Lock()
	fake.shareEntries = map[string][]map[string]any{
		"0": {
			{"fid": "sdir-season", "file_name": "Season 2", "dir": true, "share_fid_token": "tdir"},
			{"fid": "sreadme", "file_name": "Readme.txt", "size": 10, "dir": false, "share_fid_token": "tr"},
		},
		"sdir-season": {
			{"fid": "sfid-1", "file_name": "Auto.Show.S02E01.1080p.mkv", "size": 100, "file": true, "share_fid_token": "t1"},
			{"fid": "sfid-2", "file_name": "Auto.Show.S02E02.1080p.mkv", "size": 110, "file": true, "share_fid_token": "t2"},
			{"fid": "sfid-sample", "file_name": "Auto.Show.S02E02.sample.mkv", "size": 5, "file": true, "share_fid_token": "ts"},
		},
	}
	fake.mu.Unlock()
	libID := createCloudLibrary(t, app, admin, "tv", true, "")
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"share_url":"https://pan.quark.cn/s/tvdetect1","title":"自动检测分享剧集","tmdb_id":910,"year":2024,"season":1}`, accountID)
	result := importCloudForTest(t, app, admin, libID, body)
	files, _ := result["files"].([]any)
	if len(files) != 2 {
		t.Fatalf("imported files=%v", result)
	}
	gotKeys := map[string]bool{}
	for _, raw := range files {
		file, _ := raw.(map[string]any)
		key, _ := file["logical_key"].(string)
		gotKeys[key] = true
	}
	if !gotKeys["S02E01"] || !gotKeys["S02E02"] || len(gotKeys) != 2 {
		t.Fatalf("logical keys=%v", gotKeys)
	}
	fake.mu.Lock()
	tokenCalls, detailCalls := fake.shareTokenCalls, fake.shareDetailCalls
	fake.mu.Unlock()
	if tokenCalls != 1 || detailCalls < 2 {
		t.Fatalf("detect share calls token=%d detail=%d", tokenCalls, detailCalls)
	}
}

func TestCloudTVMagnetImportAutoDetectsEpisodes(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addShow(911, "自动检测磁力剧集", 2024, 1)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	fake.mu.Lock()
	fake.parseFiles = []fakeCloudFile{
		{FileNo: 41, FileName: "Detect.Show.EP01.mkv", Size: 100, Path: "Detect.Show.EP01.mkv", FID: "fid-41"},
		{FileNo: 42, FileName: "Detect.Show.EP02.mkv", Size: 110, Path: "Detect.Show.EP02.mkv", FID: "fid-42"},
		{FileNo: 43, FileName: "Detect.Show.EP02.sample.mkv", Size: 10, Path: "Detect.Show.EP02.sample.mkv", FID: "fid-43"},
	}
	fake.mu.Unlock()
	libID := createCloudLibrary(t, app, admin, "tv", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF18&dn=Detect"
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"自动检测磁力剧集","tmdb_id":911,"year":2024,"season":1}`, accountID, magnet)
	result := importCloudForTest(t, app, admin, libID, body)
	files, _ := result["files"].([]any)
	if len(files) != 2 {
		t.Fatalf("imported files=%v", result)
	}
	gotKeys := map[string]bool{}
	for _, raw := range files {
		file, _ := raw.(map[string]any)
		key, _ := file["logical_key"].(string)
		gotKeys[key] = true
	}
	if !gotKeys["S01E01"] || !gotKeys["S01E02"] || len(gotKeys) != 2 {
		t.Fatalf("logical keys=%v", gotKeys)
	}
	fake.mu.Lock()
	parseCalls := fake.parseCalls
	fake.mu.Unlock()
	if parseCalls != 1 {
		t.Fatalf("parse calls=%d", parseCalls)
	}
}

func TestCloudTVImportWithoutEpisodesFailsWhenUndetectable(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addShow(912, "无法检测剧集", 2024, 1)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	fake.mu.Lock()
	fake.parseFiles = []fakeCloudFile{
		{FileNo: 51, FileName: "Show.mp4", Size: 100, Path: "Show.mp4", FID: "fid-51"},
	}
	fake.mu.Unlock()
	libID := createCloudLibrary(t, app, admin, "tv", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF19&dn=Show"
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"无法检测剧集","tmdb_id":912,"year":2024,"season":1}`, accountID, magnet)
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID), body, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "未能自动检测到集数") {
		t.Fatalf("body=%s", rec.Body.String())
	}
}

func TestCloudTVImportCompletesWhenClientContextCanceled(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	const totalEpisodes = 12
	tmdb.addShow(913, "后台导入剧集", 2024, totalEpisodes)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	entries := make([]map[string]any, 0, totalEpisodes)
	for ep := 1; ep <= totalEpisodes; ep++ {
		entries = append(entries, map[string]any{
			"fid": fmt.Sprintf("sfid-%d", ep), "file_name": fmt.Sprintf("Background.Show.S01E%02d.mkv", ep),
			"size": 100, "file": true, "share_fid_token": fmt.Sprintf("t%d", ep),
		})
	}
	fake.mu.Lock()
	fake.shareEntries = map[string][]map[string]any{"0": entries}
	fake.mu.Unlock()
	libID := createCloudLibrary(t, app, admin, "tv", true, "")

	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"share_url":"https://pan.quark.cn/s/tvbg1","title":"后台导入剧集","tmdb_id":913,"year":2024,"season":1}`, accountID)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(withPrincipal(ctx, &auth.Principal{Kind: "admin", Name: "admin", IsAdmin: true}))
	rec := httptest.NewRecorder()
	app.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var count int
	if err := app.DB.SQL.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM library_file WHERE library_id = ?`, libID).Scan(&count); err != nil {
		t.Fatalf("count library files: %v", err)
	}
	if count != totalEpisodes {
		t.Fatalf("library files=%d want %d", count, totalEpisodes)
	}
	if calls := tmdb.callCount("/3/tv/913"); calls >= totalEpisodes {
		t.Fatalf("tmdb profile fetched %d times, expected cached reuse", calls)
	}
}
