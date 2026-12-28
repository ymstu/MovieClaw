package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/sites"
)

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
		{"type":"preset","id":"p1","name":"国剧","visible":true,"categories":["tv"],"site_ids":["btbtla"],"poster_mode":true}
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
		switch r.URL.Path {
		case "/search/Test/":
			_, _ = w.Write([]byte(`<div class="module-item"><a class="module-item-title" href="/detail/111.html" title="Test.Movie.2024.1080p.BluRay"></a></div>`))
		case "/detail/111.html":
			_, _ = w.Write([]byte(`<div class="module-row-info"><a class="module-row-text copy" href="/tdown/222.html" title="Test.Movie.2024.1080p.BluRay"><h4>Test.Movie.2024.1080p.BluRay <span>[1.0 GB]</span></h4></a></div>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer searchSrv.Close()
	oldSearch := siteSearchBaseURL
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return searchSrv.URL }
	t.Cleanup(func() { siteSearchBaseURL = oldSearch })

	rec := doRequest(t, app, http.MethodGet, "/api/v1/search/torrents?keyword=Test&sites=btbtla", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("torrents status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["keyword"] != "Test" || data["total"] != float64(1) {
		t.Fatalf("torrents data=%v", data)
	}
	items := data["items"].([]any)
	item := items[0].(map[string]any)
	if item["torrent_id"] != "222" || item["site_id"] != "btbtla" || item["title"] != "Test.Movie.2024.1080p.BluRay" {
		t.Fatalf("item=%v", item)
	}
	if item["download_url"] != searchSrv.URL+"/tdown/222.html" {
		t.Fatalf("download_url=%v", item["download_url"])
	}
	if item["size_bytes"] != float64(1073741824) {
		t.Fatalf("size_bytes=%v", item["size_bytes"])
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
	rec = doRequest(t, app, http.MethodGet, "/api/v1/search/torrents/stream?keyword=Test&sites=btbtla&fresh=1", "", nil, admin...)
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
	rec = doRequest(t, app, http.MethodGet, "/api/v1/search/torrents/stream?keyword=Test&sites=btbtla", "", map[string]string{"Last-Event-ID": "2"}, admin...)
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
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		searchSrv.Close()
	})
	oldSearch := siteSearchBaseURL
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return searchSrv.URL }
	t.Cleanup(func() { siteSearchBaseURL = oldSearch })

	oldHeartbeat, oldMax := searchStreamHeartbeat, searchStreamMaxDuration
	searchStreamHeartbeat = 50 * time.Millisecond
	searchStreamMaxDuration = 250 * time.Millisecond
	t.Cleanup(func() {
		searchStreamHeartbeat = oldHeartbeat
		searchStreamMaxDuration = oldMax
	})

	started := time.Now()
	rec := doRequest(t, app, http.MethodGet, "/api/v1/search/torrents/stream?keyword=Heartbeat&sites=btbtla&fresh=1", "", nil, admin...)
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

func TestSearchBtbtlaRelevanceAndRows(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	card := func(id, title, year string) string {
		return `<div class="module-item">
			<div class="module-item-cover">
				<div class="module-item-pic"><a href="/detail/` + id + `.html" title="` + title + `"></a>
				<img data-src="https://img.example/` + id + `.jpg"></div>
				<div class="module-item-caption"><span>` + year + `</span><span class="video-class">剧情</span><span>美国</span></div>
				<div class="module-item-content"><div class="module-item-style video-name"><a href="/detail/` + id + `.html" title="` + title + `">` + title + `</a></div></div>
			</div>
			<div class="module-item-titlebox"><a href="/detail/` + id + `.html" class="module-item-title" title="` + title + `">` + title + `</a></div>
		</div>`
	}
	row := func(id, title string) string {
		return `<div class="module-row-info"><a class="module-row-text copy" href="/tdown/` + id + `.html" title="` + title + `"><h4>` + title + ` <span>[8.00GB]</span></h4></a></div>`
	}

	var targetDetails atomic.Int32
	searchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/奥德赛/":
			_, _ = w.Write([]byte(`<div class="module-items">` +
				card("100", "2001太空漫游", "") +
				card("400", "阿赫德的膝盖", "") +
				card("200", "奥德赛", "2026") +
				card("500", "奥德赛", "2016") +
				card("300", "极地奥德赛", "2020") +
				`</div>`))
		case "/search/The Odyssey/":
			_, _ = w.Write([]byte(`<div class="module-items">` +
				card("200", "奥德赛", "2026") +
				card("500", "奥德赛", "2016") +
				`</div>`))
		case "/detail/200.html":
			targetDetails.Add(1)
			var b strings.Builder
			for i := 1; i <= 10; i++ {
				b.WriteString(row(fmt.Sprintf("20%02d", i), fmt.Sprintf("The.Odyssey.2026.1080p.%d", i)))
			}
			_, _ = w.Write([]byte(b.String()))
		case "/detail/300.html":
			_, _ = w.Write([]byte(row("3001", "Arctic.Odyssey.2020.1080p")))
		case "/detail/500.html":
			_, _ = w.Write([]byte(row("5001", "The.Odyssey.2016.1080p")))
		case "/detail/100.html":
			_, _ = w.Write([]byte(row("1001", "2001.A.Space.Odyssey.1968.1080p")))
		case "/detail/400.html":
			_, _ = w.Write([]byte(row("4001", "Aheds.Knee.2021.1080p")))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer searchSrv.Close()
	oldSearch := siteSearchBaseURL
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return searchSrv.URL }
	t.Cleanup(func() { siteSearchBaseURL = oldSearch })

	rec := doRequest(t, app, http.MethodGet,
		"/api/v1/search/torrents?keyword="+url.QueryEscape("奥德赛")+"&also_keywords=The+Odyssey&sites=btbtla", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("btbtla search status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	items := data["items"].([]any)
	if len(items) != 12 {
		t.Fatalf("items len=%d want 12: %v", len(items), items)
	}
	if targetDetails.Load() != 1 {
		t.Fatalf("target detail fetched %d times, want 1", targetDetails.Load())
	}
	first := items[0].(map[string]any)
	if first["torrent_id"] != "2001" || first["subtitle"] != "奥德赛" {
		t.Fatalf("first item=%v", first)
	}
	// All 10 rows of the target work must be kept (old adapter capped at 8).
	for i := 0; i < 10; i++ {
		it := items[i].(map[string]any)
		if it["torrent_id"] != fmt.Sprintf("20%02d", i+1) {
			t.Fatalf("item[%d]=%v", i, it)
		}
	}
	if items[10].(map[string]any)["torrent_id"] != "5001" || items[11].(map[string]any)["torrent_id"] != "3001" {
		t.Fatalf("tail order=%v / %v", items[10], items[11])
	}
	for _, it := range items {
		id := it.(map[string]any)["torrent_id"]
		if id == "1001" || id == "4001" {
			t.Fatalf("unrelated work leaked into results: %v", it)
		}
	}
}

func TestSearchBtbtlaAdapter(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	searchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/流浪地球/":
			_, _ = w.Write([]byte(`<div class="module-items">
				<div class="module-item"><a class="module-item-title" href="/detail/111.html" title="流浪地球"></a>
				<img data-src="https://img.example/p.jpg"></div>
			</div>`))
		case "/detail/111.html":
			_, _ = w.Write([]byte(`<div class="module-downlist"><div class="module-row-one active">
				<div class="module-row-info"><a class="module-row-text copy" href="/tdown/222.html" title="《流浪地球》The.Wandering.Earth.2019.2160p.WEB-DL.H265.HDR.DDP5.1.Atmos 7.95GB.torrent"><h4>流浪地球[第27-28集][国语配音+中文字幕].The.Wandering.Earth.2019.2160p.WEB-DL.H265.HDR.DDP5.1.Atmos <span>[7.95GB]</span></h4></a></div>
			</div></div>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer searchSrv.Close()
	oldSearch := siteSearchBaseURL
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return searchSrv.URL }
	t.Cleanup(func() { siteSearchBaseURL = oldSearch })

	// btbtla: search page -> detail page -> tdown links.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/search/torrents?keyword="+url.QueryEscape("流浪地球")+"&sites=btbtla", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("btbtla search status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	items := data["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("btbtla items=%v", items)
	}
	item := items[0].(map[string]any)
	if item["site_id"] != "btbtla" || item["torrent_id"] != "222" || item["size"] != "7.95GB" ||
		item["title"] != "流浪地球[第27-28集][国语配音+中文字幕].The.Wandering.Earth.2019.2160p.WEB-DL.H265.HDR.DDP5.1.Atmos" ||
		item["download_url"] != searchSrv.URL+"/tdown/222.html" || item["poster_url"] != "https://img.example/p.jpg" {
		t.Fatalf("btbtla item=%v", item)
	}
	attrs, ok := item["attrs"].(map[string]any)
	if !ok {
		t.Fatalf("btbtla attrs=%v", item["attrs"])
	}
	if got, want := fmt.Sprint(attrs["site_labels"]), "[4K WEB-DL H.265 HDR Atmos DDP 中字 国语]"; got != want {
		t.Fatalf("btbtla site_labels=%s want %s", got, want)
	}

	// Disabled site is skipped entirely.
	rec = doRequest(t, app, http.MethodPatch, "/api/v1/sites/btbtla/status", `{"enabled":false}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable btbtla status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/search/torrents?keyword="+url.QueryEscape("流浪地球")+"&sites=btbtla", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled search status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["total"] != float64(0) || len(data["sites"].([]any)) != 0 {
		t.Fatalf("disabled search data=%v", data)
	}
}

func TestSearchBtbtlaKeywordsRunInParallel(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	var arrived atomic.Int32
	allArrived := make(chan struct{})
	card := func(id, title string) string {
		return `<div class="module-item"><a class="module-item-title" href="/detail/` + id + `.html" title="` + title + `"></a></div>`
	}
	row := func(id, title string) string {
		return `<div class="module-row-info"><a class="module-row-text copy" href="/tdown/` + id + `.html" title="` + title + `"><h4>` + title + ` <span>[1.00GB]</span></h4></a></div>`
	}
	searchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/奥德赛/", "/search/The Odyssey/":
			if arrived.Add(1) == 2 {
				close(allArrived)
			}
			select {
			case <-allArrived:
			case <-time.After(time.Second):
				http.Error(w, "keywords searched serially", http.StatusGatewayTimeout)
				return
			}
			if strings.Contains(r.URL.Path, "Odyssey") {
				_, _ = w.Write([]byte(card("222", "The Odyssey")))
			} else {
				_, _ = w.Write([]byte(card("111", "奥德赛")))
			}
		case "/detail/111.html":
			_, _ = w.Write([]byte(row("1111", "The.Odyssey.2026.1080p")))
		case "/detail/222.html":
			_, _ = w.Write([]byte(row("2221", "The.Odyssey.2026.2160p")))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer searchSrv.Close()
	oldSearch := siteSearchBaseURL
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return searchSrv.URL }
	t.Cleanup(func() { siteSearchBaseURL = oldSearch })

	rec := doRequest(t, app, http.MethodGet,
		"/api/v1/search/torrents?keyword="+url.QueryEscape("奥德赛")+"&also_keywords=The+Odyssey&sites=btbtla", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("btbtla search status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["total"] != float64(2) {
		t.Fatalf("btbtla parallel search data=%v", data)
	}
	if arrived.Load() != 2 || strings.Contains(rec.Body.String(), "searched serially") {
		t.Fatalf("both keyword requests should run concurrently: arrived=%d body=%s", arrived.Load(), rec.Body.String())
	}
}

func TestSearchBtbtlaPanelUsesExactWorkAllRows(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	card := func(id, title string) string {
		return `<div class="module-item"><a class="module-item-title" href="/detail/` + id + `.html" title="` + title + `"></a></div>`
	}
	row := func(id, title string) string {
		return `<div class="module-row-info"><a class="module-row-text copy" href="/tdown/` + id + `.html" title="` + title + `"><h4>` + title + ` <span>[1.00GB]</span></h4></a></div>`
	}
	var prefixDetails atomic.Int32
	searchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/新聊斋/":
			_, _ = w.Write([]byte(`<div class="module-items">` +
				card("400", "新聊斋之僵尸新娘") +
				card("500", "新聊斋") +
				`</div>`))
		case "/detail/500.html":
			var b strings.Builder
			for i := 0; i < 133; i++ {
				b.WriteString(row(fmt.Sprintf("5%03d", i), fmt.Sprintf("新聊斋.2026.%03d.1080p", i)))
			}
			_, _ = w.Write([]byte(b.String()))
		case "/detail/400.html":
			prefixDetails.Add(1)
			_, _ = w.Write([]byte(row("4001", "新聊斋之僵尸新娘.2026.1080p")))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer searchSrv.Close()
	oldSearch := siteSearchBaseURL
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return searchSrv.URL }
	t.Cleanup(func() { siteSearchBaseURL = oldSearch })

	rec := doRequest(t, app, http.MethodGet,
		"/api/v1/search/torrents/stream?keyword="+url.QueryEscape("新聊斋")+"&sites=btbtla&include_pan=true&no_history=true&fresh=1",
		"", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("btbtla panel stream status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sitePayload map[string]any
	event := ""
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(line, "event: ") {
			event = strings.TrimPrefix(line, "event: ")
			continue
		}
		if event == "site_result" && strings.HasPrefix(line, "data: ") {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &sitePayload); err != nil {
				t.Fatalf("decode site_result: %v", err)
			}
		}
	}
	if sitePayload == nil {
		t.Fatalf("missing btbtla site_result: %s", rec.Body.String())
	}
	items := sitePayload["items"].([]any)
	if len(items) != 133 {
		t.Fatalf("btbtla panel items=%d want 133", len(items))
	}
	if got := items[0].(map[string]any)["torrent_id"]; got != "5000" {
		t.Fatalf("first btbtla panel item=%v", got)
	}
	if got := items[132].(map[string]any)["torrent_id"]; got != "5132" {
		t.Fatalf("last btbtla panel item=%v", got)
	}
	if prefixDetails.Load() != 0 {
		t.Fatalf("prefix work detail fetched %d times, want 0", prefixDetails.Load())
	}
}

func TestSiteSearchFallbackKeywords(t *testing.T) {
	cases := []struct {
		terms []string
		want  string
	}{
		{[]string{"仙逆 年番5"}, "仙逆"},
		{[]string{"仙逆 第六季"}, "仙逆"},
		{[]string{"仙逆 第233-284集"}, "仙逆"},
		{[]string{"仙逆（年番5）"}, "仙逆"},
		{[]string{"Some Show Season 2"}, "Some Show"},
		{[]string{"流浪地球2"}, ""},
		{[]string{"The Wandering Earth II"}, ""},
		{[]string{"仙逆 年番5", "仙逆"}, ""},
	}
	for _, tc := range cases {
		if got := strings.Join(siteSearchFallbackKeywords(tc.terms), "|"); got != tc.want {
			t.Errorf("terms=%v got=%q want=%q", tc.terms, got, tc.want)
		}
	}
}
