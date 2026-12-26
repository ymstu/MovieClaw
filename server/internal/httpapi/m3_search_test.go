package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/sites"
)

func setupActiveMTeam(t *testing.T, app *App, admin []*http.Cookie, searchSrv string) {
	t.Helper()
	oldVerify := siteVerifyBaseURL
	oldSearch := siteSearchBaseURL
	fakeVerify := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(fakeVerify.Close)
	siteVerifyBaseURL = func(cfg sites.SiteConfig) string { return fakeVerify.URL }
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return searchSrv }
	t.Cleanup(func() {
		siteVerifyBaseURL = oldVerify
		siteSearchBaseURL = oldSearch
	})
	rec := doRequest(t, app, http.MethodPost, "/api/v1/sites", `{"site_id":"mteam","auth_type":"apikey","api_key":"secret-key"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create site status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitSiteStatus(t, app, "mteam", "active")
}

func TestSearchPresets(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	// Member without search capability is forbidden.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/search/presets", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member presets status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/search/presets", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("presets status=%d body=%s", rec.Code, rec.Body.String())
	}
	presets := dataMap(t, rec)["presets"].([]any)
	if len(presets) != 7 {
		t.Fatalf("default presets len=%d", len(presets))
	}

	// Member cannot update presets.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/search/presets", `{"presets":[]}`, nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member put presets status=%d", rec.Code)
	}

	body := `{"presets":[
		{"type":"category","id":"movie","visible":true},
		{"type":"category","id":"tv","visible":true},
		{"type":"preset","id":"p1","name":"国剧","visible":true,"categories":["tv"],"site_ids":["mteam"],"poster_mode":true}
	]}`
	rec = doRequest(t, app, http.MethodPut, "/api/v1/search/presets", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("put presets status=%d body=%s", rec.Code, rec.Body.String())
	}
	saved := dataMap(t, rec)["presets"].([]any)
	// Missing builtin categories are appended in canonical order.
	if len(saved) != 8 {
		t.Fatalf("saved presets len=%d: %v", len(saved), saved)
	}
	var custom map[string]any
	for _, tab := range saved {
		m := tab.(map[string]any)
		if m["type"] == "preset" {
			custom = m
		}
	}
	if custom == nil || custom["name"] != "国剧" || custom["poster_mode"] != true {
		t.Fatalf("custom preset=%v", custom)
	}

	rec = doRequest(t, app, http.MethodPut, "/api/v1/search/presets", `{"presets":[
		{"type":"preset","id":"p1","name":"同名","categories":["tv"]},
		{"type":"preset","id":"p2","name":"同名","categories":["tv"]}
	]}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate name status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.search.duplicatePresetName" {
		t.Fatalf("duplicate name key=%s", key)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/search/presets", `{"presets":[
		{"type":"preset","id":"p1","name":"ok","categories":["tv"],"site_ids":["nope"]}
	]}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown site status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.search.presetSitesMissing" {
		t.Fatalf("unknown site key=%s", key)
	}
}

func TestSearchTitlesTMDBAndDouban(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/search/multi") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"id":777,"media_type":"movie","title":"星际穿越","release_date":"2014-11-05","vote_average":8.46,"poster_path":"/poster.jpg"},{"id":888,"media_type":"person","name":"Someone"}]}`))
	}))
	defer tmdbSrv.Close()
	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body><ul class="search_results_subjects"><li><a href="/movie/subject/12345/"><img src="https://img9.doubanio.com/view/photo/s_ratio_poster/public/p1.jpg"><span class="subject-title"> 测试电影 </span><span class="rating-stars" data-rating="75"></span></a></li></ul></body></html>`))
	}))
	defer doubanSrv.Close()
	t.Setenv("TMDB_API_KEY", "test-key")
	t.Setenv("TMDB_API_BASE_URL", tmdbSrv.URL)
	t.Setenv("TMDB_IMAGE_BASE_URL", "https://image.tmdb.org/t/p")
	oldDouban := doubanSearchBaseURL
	doubanSearchBaseURL = doubanSrv.URL
	t.Cleanup(func() { doubanSearchBaseURL = oldDouban })

	rec := doRequest(t, app, http.MethodPost, "/api/v1/search/titles", `{"query":"星际","save_history":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("titles status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["query"] != "星际" || data["history_id"] == nil {
		t.Fatalf("titles data=%v", data)
	}
	providers := data["providers"].([]any)
	if len(providers) != 2 {
		t.Fatalf("providers=%v", providers)
	}
	for _, p := range providers {
		m := p.(map[string]any)
		if m["success"] != true || m["result_count"] != float64(1) {
			t.Fatalf("provider=%v", m)
		}
	}
	titles := data["titles"].([]any)
	if len(titles) != 2 {
		t.Fatalf("titles=%v", titles)
	}
	byProvider := map[string]map[string]any{}
	for _, item := range titles {
		m := item.(map[string]any)
		byProvider[m["provider"].(string)] = m
	}
	tmdb := byProvider["tmdb"]
	if tmdb["title"] != "星际穿越" || tmdb["release_year"] != float64(2014) || tmdb["provider_rating"] != float64(8.5) {
		t.Fatalf("tmdb title=%v", tmdb)
	}
	if !strings.HasPrefix(fmt.Sprint(tmdb["poster_url"]), "https://image.tmdb.org/t/p/w342/") {
		t.Fatalf("tmdb poster=%v", tmdb["poster_url"])
	}
	douban := byProvider["douban"]
	if douban["title"] != "测试电影" || douban["provider_rating"] != float64(7.5) {
		t.Fatalf("douban title=%v", douban)
	}
	if !strings.Contains(fmt.Sprint(douban["poster_url"]), "/m_ratio_poster/") {
		t.Fatalf("douban poster=%v", douban["poster_url"])
	}

	// Titles history snapshot is readable.
	histID := int64(data["history_id"].(float64))
	histRec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/search/history/%d/results", histID), "", nil, admin...)
	if histRec.Code != http.StatusOK {
		t.Fatalf("titles history results status=%d body=%s", histRec.Code, histRec.Body.String())
	}
	hist := dataMap(t, histRec)
	if hist["vertical"] != "titles" || hist["total"] != float64(2) {
		t.Fatalf("titles history=%v", hist)
	}

	// One provider failing keeps the other result and its status.
	t.Setenv("TMDB_API_KEY", "")
	rec = doRequest(t, app, http.MethodPost, "/api/v1/search/titles", `{"query":"星际"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("partial titles status=%d body=%s", rec.Code, rec.Body.String())
	}
	partial := dataMap(t, rec)
	statuses := partial["providers"].([]any)
	if len(statuses) != 2 {
		t.Fatalf("partial providers=%v", statuses)
	}
	var okCount, failCount int
	for _, p := range statuses {
		m := p.(map[string]any)
		if m["success"] == true {
			okCount++
		} else {
			failCount++
		}
	}
	if okCount != 1 || failCount != 1 || len(partial["titles"].([]any)) != 1 {
		t.Fatalf("partial result=%v", partial)
	}

	// Provider validation.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/search/titles", `{"query":"x","provider":"bad"}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad provider status=%d", rec.Code)
	}
}

func TestSearchTorrentsStreamAndHistory(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	searchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/torrent/search" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("x-api-key") != "secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"message":"SUCCESS","data":{"data":[
			{"id":"12345","name":"Test.Movie.2024.1080p.BluRay","smallDescr":"sub","category":410,"size":1073741824,
			 "status":{"discount":"FREE","seeders":12,"leechers":3,"timesCompleted":7},
			 "imageList":["https://img.example/1.jpg"],"createdDate":"2024-05-01 12:00:00"}
		],"totalPages":1}}`))
	}))
	defer searchSrv.Close()
	setupActiveMTeam(t, app, admin, searchSrv.URL)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/search/torrents?keyword=Test&sites=mteam", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("torrents status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["keyword"] != "Test" || data["total"] != float64(1) {
		t.Fatalf("torrents data=%v", data)
	}
	items := data["items"].([]any)
	item := items[0].(map[string]any)
	if item["torrent_id"] != "12345" || item["site_id"] != "mteam" || item["free"] != true || item["download_volume_factor"] != float64(0) {
		t.Fatalf("item=%v", item)
	}
	if item["detail_url"] != "https://tp.m-team.cc/detail/12345" {
		t.Fatalf("detail_url=%v", item["detail_url"])
	}
	siteStatuses := data["sites"].([]any)
	if len(siteStatuses) != 1 || siteStatuses[0].(map[string]any)["error"] != nil || siteStatuses[0].(map[string]any)["count"] != float64(1) {
		t.Fatalf("sites=%v", siteStatuses)
	}

	// History recorded by synchronous search.
	histRec := doRequest(t, app, http.MethodGet, "/api/v1/search/history?vertical=torrents", "", nil, admin...)
	if histRec.Code != http.StatusOK {
		t.Fatalf("history status=%d body=%s", histRec.Code, histRec.Body.String())
	}
	histList, ok := decodeJSON(t, histRec)["data"].([]any)
	if !ok || len(histList) != 1 {
		t.Fatalf("history list=%v", decodeJSON(t, histRec)["data"])
	}
	histItem := histList[0].(map[string]any)
	if histItem["keyword"] != "Test" || histItem["vertical"] != "torrents" {
		t.Fatalf("history item=%v", histItem)
	}
	histID := int64(histItem["id"].(float64))
	resRec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/search/history/%d/results", histID), "", nil, admin...)
	if resRec.Code != http.StatusOK {
		t.Fatalf("history results status=%d body=%s", resRec.Code, resRec.Body.String())
	}
	resData := dataMap(t, resRec)
	if resData["vertical"] != "torrents" || resData["total"] != float64(1) {
		t.Fatalf("history results=%v", resData)
	}

	// SSE stream.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/search/torrents/stream?keyword=Test&sites=mteam&fresh=1", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("stream status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("stream content-type=%q", ct)
	}
	stream := rec.Body.String()
	for _, want := range []string{"event: start", "event: site_result", "event: done", "Test.Movie.2024.1080p.BluRay"} {
		if !strings.Contains(stream, want) {
			t.Fatalf("stream missing %q: %s", want, stream)
		}
	}
	// Replay from Last-Event-ID skips earlier events.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/search/torrents/stream?keyword=Test&sites=mteam", "", map[string]string{"Last-Event-ID": "2"}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("replay status=%d", rec.Code)
	}
	replay := rec.Body.String()
	if strings.Contains(replay, "event: start") || !strings.Contains(replay, "event: done") {
		t.Fatalf("replay should resume after id 2: %s", replay)
	}

	// Delete history row then clear.
	delRec := doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/search/history/%d", histID), "", nil, admin...)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete history status=%d body=%s", delRec.Code, delRec.Body.String())
	}
	clearRec := doRequest(t, app, http.MethodDelete, "/api/v1/search/history?vertical=torrents", "", nil, admin...)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("clear history status=%d body=%s", clearRec.Code, clearRec.Body.String())
	}
}

func TestSearchTorrentsStreamHeartbeatAndMaxDuration(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	release := make(chan struct{})
	searchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		searchSrv.Close()
	})
	setupActiveMTeam(t, app, admin, searchSrv.URL)

	oldHeartbeat, oldMax := searchStreamHeartbeat, searchStreamMaxDuration
	searchStreamHeartbeat = 50 * time.Millisecond
	searchStreamMaxDuration = 250 * time.Millisecond
	t.Cleanup(func() {
		searchStreamHeartbeat = oldHeartbeat
		searchStreamMaxDuration = oldMax
	})

	started := time.Now()
	rec := doRequest(t, app, http.MethodGet, "/api/v1/search/torrents/stream?keyword=Heartbeat&sites=mteam&fresh=1", "", nil, admin...)
	elapsed := time.Since(started)
	if rec.Code != http.StatusOK {
		t.Fatalf("stream status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: start") || !strings.Contains(body, "event: site_start") {
		t.Fatalf("stream missing initial events: %s", body)
	}
	if !strings.Contains(body, ": heartbeat") {
		t.Fatalf("stream missing heartbeat: %s", body)
	}
	if elapsed < 200*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("stream duration=%v, want capped near 250ms", elapsed)
	}
}

func TestSearchTitlesTMDBUsesEffectiveMirrorAndEgressProxy(t *testing.T) {
	clearProxyEnv(t)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.Host != "tmdb.internal.test" || r.URL.Path != "/3/search/multi" {
			http.Error(w, "unexpected target "+r.Host+r.URL.Path, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"id":777,"media_type":"movie","title":"星际穿越","release_date":"2014-11-05","vote_average":8.46,"poster_path":"/poster.jpg"}]}`))
	}))
	defer proxySrv.Close()
	var envHits atomic.Int32
	envSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		envHits.Add(1)
		http.Error(w, "env mirror must not be used", http.StatusInternalServerError)
	}))
	defer envSrv.Close()

	t.Setenv("TMDB_API_KEY", "test-key")
	t.Setenv("TMDB_API_BASE_URL", envSrv.URL)
	t.Setenv("TMDB_IMAGE_BASE_URL", "http://env-img.invalid/t/p")
	if err := app.saveNetworkEgressSetting(context.Background(), networkEgressSetting{
		ProxyMode:        "manual",
		ProxyURL:         proxySrv.URL,
		ProxyServices:    []string{"tmdb"},
		TMDBAPIBaseURL:   "http://tmdb.internal.test/3",
		TMDBImageBaseURL: "http://img.internal.test/t/p",
	}); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, app, http.MethodPost, "/api/v1/search/titles", `{"query":"星际","provider":"tmdb"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	titles := data["titles"].([]any)
	if len(titles) != 1 {
		t.Fatalf("titles=%v", titles)
	}
	title := titles[0].(map[string]any)
	if got := fmt.Sprint(title["poster_url"]); got != "http://img.internal.test/t/p/w342/poster.jpg" {
		t.Fatalf("poster_url=%q", got)
	}
	if proxyHits.Load() == 0 {
		t.Fatal("TMDB search did not use the configured egress proxy")
	}
	if envHits.Load() != 0 {
		t.Fatalf("TMDB search hit the env mirror instead of network.egress override: hits=%d", envHits.Load())
	}
}

func TestSearchDoubanTitlesBypassesProxy(t *testing.T) {
	clearProxyEnv(t)
	app := newAcceptanceTestApp(t)

	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body><ul class="search_results_subjects"><li><a href="/movie/subject/12345/"><img src="https://img9.doubanio.com/view/photo/s_ratio_poster/public/p1.jpg"><span class="subject-title">测试电影</span></a></li></ul></body></html>`))
	}))
	defer proxySrv.Close()

	// Both env proxy and configured egress proxy point at a server that would
	// answer successfully if Douban used it.
	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	if err := app.saveNetworkEgressSetting(context.Background(), networkEgressSetting{
		ProxyMode:     "manual",
		ProxyURL:      proxySrv.URL,
		ProxyServices: []string{"image", "tmdb"},
	}); err != nil {
		t.Fatal(err)
	}
	oldDouban := doubanSearchBaseURL
	doubanSearchBaseURL = "http://douban-search.invalid"
	t.Cleanup(func() { doubanSearchBaseURL = oldDouban })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := app.searchDoubanTitles(ctx, "星际"); err == nil {
		t.Fatal("expected direct lookup to fail for unresolvable .invalid host (it must not use the proxy)")
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("Douban title search used the proxy: hits=%d", proxyHits.Load())
	}

	// Discover client is direct too.
	transport, ok := app.newDiscoverDoubanClient(ctx).http.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil {
		t.Fatalf("discover Douban client should be direct: %#v", transport)
	}
}
