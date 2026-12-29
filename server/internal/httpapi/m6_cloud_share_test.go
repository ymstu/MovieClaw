package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/pluginhost"
)

func TestCloudShareImportPreparesSelectedFileOnPlay(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(560, "分享电影", 2024)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	fake.mu.Lock()
	fake.shareEntries = map[string][]map[string]any{
		"0": {
			{"fid": "sdir-1", "file_name": "Movie", "dir": true, "share_fid_token": "td1"},
			{"fid": "sreadme", "file_name": "Readme.txt", "size": 10, "dir": false, "share_fid_token": "tr"},
		},
		"sdir-1": {
			{"fid": "sfid-small", "file_name": "Movie.2024.sample.mkv", "size": 100, "file": true, "share_fid_token": "tf0"},
			{"fid": "sfid-1", "file_name": "Movie.2024.1080p.mkv", "size": 54321, "file": true, "share_fid_token": "tf1"},
		},
	}
	fake.shareSavedFID = "sfid-1"
	fake.mu.Unlock()
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"share_url":"https://pan.quark.cn/s/abc123?pwd=XY12","title":"分享电影","tmdb_id":560,"year":2024}`, accountID)
	result := importCloudForTest(t, app, admin, libID, body)
	files, _ := result["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("imported files=%v", result)
	}
	first, _ := files[0].(map[string]any)
	libraryFileID := int64(first["library_file_id"].(float64))
	fake.mu.Lock()
	if fake.shareTokenCalls != 1 || fake.shareDetailCalls != 2 || fake.shareSaveCalls != 0 {
		t.Fatalf("import should validate share: token=%d detail=%d save=%d",
			fake.shareTokenCalls, fake.shareDetailCalls, fake.shareSaveCalls)
	}
	fake.mu.Unlock()

	var sourceType, shareURL, sharePassword, infoHash string
	if err := app.DB.SQL.QueryRow(`SELECT source_type, share_url, share_password, info_hash FROM library_cloud_source WHERE library_id = ?`, libID).
		Scan(&sourceType, &shareURL, &sharePassword, &infoHash); err != nil {
		t.Fatal(err)
	}
	if sourceType != "quark_share" || shareURL != "https://pan.quark.cn/s/abc123" || sharePassword != "XY12" || infoHash != "quark-share:abc123" {
		t.Fatalf("source=%q url=%q pass=%q hash=%q", sourceType, shareURL, sharePassword, infoHash)
	}

	jobID, view := prepareCloudForTest(t, app, admin, libraryFileID)
	if jobID == "" {
		t.Fatalf("missing prepare job id: %v", view)
	}
	if job := waitJobDone(t, app, jobID); job.Status != jobs.Succeeded {
		t.Fatalf("prepare job status=%s err=%v", job.Status, job.Error)
	}
	view = waitCloudReady(t, app, admin, libraryFileID)
	if view["remote_file_id"] != "sfid-1" || view["save_resource"] != false {
		t.Fatalf("ready view=%v", view)
	}
	fake.mu.Lock()
	tokenBody := fake.shareTokenBody
	saveBody := fake.shareSaveBody
	tokenCalls, detailCalls, saveCalls := fake.shareTokenCalls, fake.shareDetailCalls, fake.shareSaveCalls
	referers := append([]string(nil), fake.shareReferers...)
	moves := append([]fakeCloudMove(nil), fake.moves...)
	shareSavedFID := fake.shareSavedFID
	fake.mu.Unlock()
	if tokenCalls != 2 || detailCalls != 4 || saveCalls != 1 {
		t.Fatalf("share calls token=%d detail=%d save=%d", tokenCalls, detailCalls, saveCalls)
	}
	if tokenBody["pwd_id"] != "abc123" || tokenBody["passcode"] != "XY12" || tokenBody["support_visit_limit_private_share"] != true {
		t.Fatalf("token body=%v", tokenBody)
	}
	fids, _ := saveBody["fid_list"].([]any)
	tokens, _ := saveBody["fid_token_list"].([]any)
	if len(fids) != 1 || fids[0] != "sfid-1" || len(tokens) != 1 || tokens[0] != "tf1" {
		t.Fatalf("save body=%v", saveBody)
	}
	if saveBody["pwd_id"] != "abc123" || saveBody["stoken"] != "st-fake" || saveBody["pdir_fid"] != "sdir-1" || saveBody["scene"] != "link" {
		t.Fatalf("save body=%v", saveBody)
	}
	if shareSavedFID != "sfid-1" {
		t.Fatalf("share saved fid=%q", shareSavedFID)
	}
	for _, referer := range referers {
		if referer != "https://pan.quark.cn/s/abc123" {
			t.Fatalf("share referer=%q", referer)
		}
	}
	if len(moves) != 0 {
		t.Fatalf("play-on-demand share import should not organize: moves=%v", moves)
	}
	var remoteDirPath string
	if err := app.DB.SQL.QueryRow(`SELECT remote_dir_path FROM library_cloud_file WHERE library_file_id = ?`, libraryFileID).Scan(&remoteDirPath); err != nil {
		t.Fatal(err)
	}
	if remoteDirPath != "/MovieClaw/云下载/分享电影 (2024) [tmdb-560]" {
		t.Fatalf("remote dir=%q", remoteDirPath)
	}
	playPath, _ := view["playback_url"].(string)
	play := doRequest(t, app, http.MethodGet, playPath, "", map[string]string{"Range": "bytes=0-3"})
	if play.Code != http.StatusPartialContent || play.Body.String() != "0123" {
		t.Fatalf("relay status=%d body=%q", play.Code, play.Body.String())
	}
}

func TestCloudShareImportSaveResourceAutoPreparesAndOrganizes(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(561, "分享保存电影", 2024)
	tmdb.mu.Lock()
	tmdb.movies[561]["original_language"] = "ja"
	tmdb.movies[561]["production_countries"] = []any{map[string]any{"iso_3166_1": "JP"}}
	tmdb.mu.Unlock()
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	rec := doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/storage/accounts/%d", accountID),
		`{"cloud_transfer_path":"/ShareTransfer","cloud_organize_path":"/ShareOrganize"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update storage status=%d body=%s", rec.Code, rec.Body.String())
	}
	fake.mu.Lock()
	fake.shareEntries = map[string][]map[string]any{
		"0": {
			{"fid": "sfid-save", "file_name": "Share.Movie.2024.mkv", "size": 1000, "file": true, "share_fid_token": "tsave"},
		},
	}
	fake.shareSavedFID = "sfid-save"
	fake.mu.Unlock()
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"share_url":"https://pan.quark.cn/s/save456","share_password":"SV01","title":"分享保存电影","tmdb_id":561,"year":2024,"save_resource":true}`, accountID)
	result := importCloudForTest(t, app, admin, libID, body)
	files, _ := result["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("imported files=%v", result)
	}
	first, _ := files[0].(map[string]any)
	cloudFileID := int64(first["id"].(float64))
	libraryFileID := int64(first["library_file_id"].(float64))
	view := waitCloudReady(t, app, admin, libraryFileID)
	if view["save_resource"] != true || view["remote_file_id"] != "sfid-save" {
		t.Fatalf("ready view=%v", view)
	}
	fake.mu.Lock()
	mkdirs := append([]string(nil), fake.mkdirNames...)
	moves := append([]fakeCloudMove(nil), fake.moves...)
	tokenBody := fake.shareTokenBody
	fake.mu.Unlock()
	if tokenBody["pwd_id"] != "save456" || tokenBody["passcode"] != "SV01" {
		t.Fatalf("token body=%v", tokenBody)
	}
	wantMkdirs := []string{"ShareTransfer", "分享保存电影 (2024) [tmdb-561]", "ShareOrganize", "日本电影", "分享保存电影 (2024) [tmdb-561]"}
	if strings.Join(mkdirs, "/") != strings.Join(wantMkdirs, "/") {
		t.Fatalf("mkdirs=%v want=%v", mkdirs, wantMkdirs)
	}
	if len(moves) != 1 || moves[0].FID != "sfid-save" {
		t.Fatalf("moves=%v", moves)
	}
	wantDir := "/ShareOrganize/日本电影/分享保存电影 (2024) [tmdb-561]"
	var remotePath, remoteDirPath string
	if err := app.DB.SQL.QueryRow(`SELECT remote_path, remote_dir_path FROM library_cloud_file WHERE id = ?`, cloudFileID).Scan(&remotePath, &remoteDirPath); err != nil {
		t.Fatal(err)
	}
	if remoteDirPath != wantDir || remotePath != wantDir+"/Share.Movie.2024.mkv" {
		t.Fatalf("remoteDir=%q remotePath=%q", remoteDirPath, remotePath)
	}
	playPath, _ := view["playback_url"].(string)
	play := doRequest(t, app, http.MethodGet, playPath, "", map[string]string{"Range": "bytes=0-3"})
	if play.Code != http.StatusPartialContent || play.Body.String() != "0123" {
		t.Fatalf("organized playback status=%d body=%q", play.Code, play.Body.String())
	}
}

func TestCloudShareOrganizeUsesConfiguredCategoryRules(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(563, "自定义分类电影", 2024)
	tmdb.mu.Lock()
	tmdb.movies[563]["original_language"] = "ko"
	tmdb.mu.Unlock()
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodPut, "/api/v1/scrape/config",
		`{"category_rules":{"movie_fallback":"未分类电影","rules":[{"name":"我的韩影","kinds":["movie"],"languages":["ko"]}]}}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save category rules status=%d body=%s", rec.Code, rec.Body.String())
	}
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/storage/accounts/%d", accountID),
		`{"cloud_transfer_path":"/ShareTransfer","cloud_organize_path":"/ShareOrganize"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update storage status=%d body=%s", rec.Code, rec.Body.String())
	}
	fake.mu.Lock()
	fake.shareEntries = map[string][]map[string]any{
		"0": {{"fid": "sfid-custom", "file_name": "Custom.Movie.2024.mkv", "size": 1000, "file": true, "share_fid_token": "tcustom"}},
	}
	fake.shareSavedFID = "sfid-custom"
	fake.mu.Unlock()
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"share_url":"https://pan.quark.cn/s/custom789","title":"自定义分类电影","tmdb_id":563,"year":2024,"save_resource":true}`, accountID)
	result := importCloudForTest(t, app, admin, libID, body)
	files, _ := result["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("imported files=%v", result)
	}
	first, _ := files[0].(map[string]any)
	cloudFileID := int64(first["id"].(float64))
	libraryFileID := int64(first["library_file_id"].(float64))
	waitCloudReady(t, app, admin, libraryFileID)
	wantDir := "/ShareOrganize/我的韩影/自定义分类电影 (2024) [tmdb-563]"
	var remoteDirPath string
	if err := app.DB.SQL.QueryRow(`SELECT remote_dir_path FROM library_cloud_file WHERE id = ?`, cloudFileID).Scan(&remoteDirPath); err != nil {
		t.Fatal(err)
	}
	if remoteDirPath != wantDir {
		t.Fatalf("remoteDir=%q want=%q", remoteDirPath, wantDir)
	}
}

func TestCloudShareTVPrepareMatchesNumericEpisodeFilenames(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addShow(920, "数字集分享剧", 2026, 2)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	fake.mu.Lock()
	fake.shareEntries = map[string][]map[string]any{
		"0": {
			{"fid": "sdir-num", "file_name": "数字集分享剧", "dir": true, "share_fid_token": "tdir"},
		},
		"sdir-num": {
			{"fid": "sfid-01", "file_name": "01.mkv", "size": 1000, "file": true, "share_fid_token": "t1"},
			{"fid": "sfid-02", "file_name": "02.mkv", "size": 1200, "file": true, "share_fid_token": "t2"},
		},
	}
	fake.shareSavedFID = "sfid-02"
	fake.mu.Unlock()
	libID := createCloudLibrary(t, app, admin, "tv", true, "")
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"share_url":"https://pan.quark.cn/s/tvnum1","title":"数字集分享剧","tmdb_id":920,"year":2026,"season":1}`, accountID)
	result := importCloudForTest(t, app, admin, libID, body)
	files, _ := result["files"].([]any)
	if len(files) != 2 {
		t.Fatalf("imported files=%v", result)
	}
	var ep2FileID int64
	for _, raw := range files {
		file, _ := raw.(map[string]any)
		if int(file["episode"].(float64)) == 2 {
			ep2FileID = int64(file["library_file_id"].(float64))
		}
	}
	if ep2FileID == 0 {
		t.Fatalf("missing episode 2 library file: %v", files)
	}
	jobID, _ := prepareCloudForTest(t, app, admin, ep2FileID)
	if jobID == "" {
		t.Fatal("missing prepare job id")
	}
	if job := waitJobDone(t, app, jobID); job.Status != jobs.Succeeded {
		t.Fatalf("prepare job status=%s err=%v", job.Status, job.Error)
	}
	view := waitCloudReady(t, app, admin, ep2FileID)
	if view["selected_file_name"] != "02.mkv" {
		t.Fatalf("ready view=%v", view)
	}
	fake.mu.Lock()
	saveBody := fake.shareSaveBody
	saveCalls := fake.shareSaveCalls
	fake.mu.Unlock()
	fids, _ := saveBody["fid_list"].([]any)
	if saveCalls != 1 || len(fids) != 1 || fids[0] != "sfid-02" {
		t.Fatalf("save calls=%d body=%v", saveCalls, saveBody)
	}
}

func TestCloudSourceValidateRejectsInvalidQuarkShare(t *testing.T) {
	app, fake, _ := newCloudTestApp(t)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	fake.mu.Lock()
	fake.shareEntries = map[string][]map[string]any{
		"0": {
			{"fid": "vsfid-1", "file_name": "Valid.Show.S01E01.mkv", "size": 100, "file": true, "share_fid_token": "vt1"},
		},
	}
	fake.mu.Unlock()
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"share_url":"https://pan.quark.cn/s/check01"}`, accountID)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/cloud-import/validate", body, nil, admin...)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"valid":true`) {
		t.Fatalf("valid share status=%d body=%s", rec.Code, rec.Body.String())
	}
	fake.mu.Lock()
	tokenCalls, detailCalls := fake.shareTokenCalls, fake.shareDetailCalls
	fake.shareTokenStatus = 400
	fake.shareTokenCode = 41008
	fake.shareTokenMessage = "分享链接已失效"
	fake.mu.Unlock()
	if tokenCalls != 1 || detailCalls != 1 {
		t.Fatalf("validate share calls token=%d detail=%d", tokenCalls, detailCalls)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/cloud-import/validate", body, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid share status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"code":"CLOUD_SHARE_INVALID"`) ||
		!strings.Contains(rec.Body.String(), "夸克分享链接无效或已失效") ||
		!strings.Contains(rec.Body.String(), "分享链接已失效") {
		t.Fatalf("invalid share body=%s", rec.Body.String())
	}

	fake.mu.Lock()
	fake.shareTokenStatus = 0
	fake.shareTokenCode = 0
	fake.shareTokenMessage = ""
	fake.shareEntries = map[string][]map[string]any{}
	fake.mu.Unlock()
	rec = doRequest(t, app, http.MethodPost, "/api/v1/cloud-import/validate", body, nil, admin...)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "分享内没有文件") {
		t.Fatalf("empty share status=%d body=%s", rec.Code, rec.Body.String())
	}

	fake.mu.Lock()
	fake.shareEntries = map[string][]map[string]any{
		"0": {
			{"fid": "vsfid-1", "file_name": "Valid.Show.S01E01.mkv", "size": 100, "file": true, "share_fid_token": "vt1"},
		},
	}
	fake.mu.Unlock()
	rec = doRequest(t, app, http.MethodPost, "/api/v1/cloud-import/validate", body, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous validate status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestCloudShareImportRejectsInvalidQuarkShare(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(564, "失效分享电影", 2024)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	fake.mu.Lock()
	fake.shareTokenStatus = 400
	fake.shareTokenCode = 41008
	fake.shareTokenMessage = "分享链接已失效"
	fake.mu.Unlock()
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"share_url":"https://pan.quark.cn/s/expired01","title":"失效分享电影","tmdb_id":564,"year":2024}`, accountID)
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID), body, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "夸克分享链接无效或已失效") || !strings.Contains(rec.Body.String(), "分享链接已失效") {
		t.Fatalf("body=%s", rec.Body.String())
	}
	var sources int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_cloud_source WHERE library_id = ?`, libID).Scan(&sources); err != nil {
		t.Fatal(err)
	}
	if sources != 0 {
		t.Fatalf("invalid share created %d sources", sources)
	}

	fake.mu.Lock()
	fake.shareTokenStatus = 0
	fake.shareTokenCode = 0
	fake.shareTokenMessage = ""
	fake.shareEntries = map[string][]map[string]any{}
	fake.mu.Unlock()
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID), body, nil, admin...)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "分享内没有文件") {
		t.Fatalf("empty share status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestCloudImportRe0QuarkShareResolvesViaNanShare(t *testing.T) {
	var resolveBody map[string]any
	var resolveCalls int
	nanshareSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"token": "ns-token"}})
		case "/api/discover/resource/resolve-link":
			if r.Header.Get("Authorization") != "Bearer ns-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			resolveCalls++
			_ = json.NewDecoder(r.Body).Decode(&resolveBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"share_url": "https://pan.quark.cn/s/reoshare?pwd=RR11"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer nanshareSrv.Close()

	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(562, "Re0分享电影", 2024)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	settingsBody := fmt.Sprintf(`{"values":{"base_url":%q,"username":"alice","password":"secret","account_name":"","timeout_seconds":15}}`, nanshareSrv.URL)
	rec := doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/"+pluginhost.BuiltinNanShareRe0+"/settings", settingsBody, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save nanshare settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	fake.mu.Lock()
	fake.shareEntries = map[string][]map[string]any{
		"0": {
			{"fid": "sfid-re0", "file_name": "Re0.Movie.2024.mkv", "size": 2000, "file": true, "share_fid_token": "tre0"},
		},
	}
	fake.shareSavedFID = "sfid-re0"
	fake.mu.Unlock()
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"nanshare_slug":"re0slug","nanshare_source":"hdhive","nanshare_links":[],"title":"Re0分享电影","tmdb_id":562,"year":2024}`, accountID)
	result := importCloudForTest(t, app, admin, libID, body)
	if resolveCalls != 1 {
		t.Fatalf("resolve-link calls=%d", resolveCalls)
	}
	if resolveBody["slug"] != "re0slug" || resolveBody["source"] != "hdhive" || resolveBody["pan_type"] != "quark" {
		t.Fatalf("resolve body=%v", resolveBody)
	}
	links, ok := resolveBody["links"].([]any)
	if !ok || len(links) != 0 {
		t.Fatalf("resolve links=%v", resolveBody["links"])
	}
	var sourceType, shareURL, sharePassword string
	if err := app.DB.SQL.QueryRow(`SELECT source_type, share_url, share_password FROM library_cloud_source WHERE library_id = ?`, libID).
		Scan(&sourceType, &shareURL, &sharePassword); err != nil {
		t.Fatal(err)
	}
	if sourceType != "quark_share" || shareURL != "https://pan.quark.cn/s/reoshare" || sharePassword != "RR11" {
		t.Fatalf("source=%q url=%q pass=%q", sourceType, shareURL, sharePassword)
	}
	files, _ := result["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("imported files=%v", result)
	}
	libraryFileID := int64(files[0].(map[string]any)["library_file_id"].(float64))
	jobID, _ := prepareCloudForTest(t, app, admin, libraryFileID)
	if job := waitJobDone(t, app, jobID); job.Status != jobs.Succeeded {
		t.Fatalf("prepare job status=%s err=%v", job.Status, job.Error)
	}
	view := waitCloudReady(t, app, admin, libraryFileID)
	if view["remote_file_id"] != "sfid-re0" {
		t.Fatalf("ready view=%v", view)
	}
}
