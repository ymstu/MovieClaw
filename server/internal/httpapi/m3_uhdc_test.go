package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/sites"
)

func TestUhdcSignMatchesFrontend(t *testing.T) {
	params := map[string]string{
		"z":         "中文 (x)",
		"a":         "hello world",
		"timestamp": "1700000000",
		"nonce":     "abc123",
	}
	if got, want := uhdcSign(params), "7c69a014da939881ff7891622d94f75a2bf1cd88"; got != want {
		t.Fatalf("sign=%s want %s", got, want)
	}
	if got, want := uhdcEncodeURIComponent("中文 (x)"), "%E4%B8%AD%E6%96%87%20(x)"; got != want {
		t.Fatalf("encode=%s want %s", got, want)
	}
}

func TestUhdcSearchAndResolveMagnet(t *testing.T) {
	cfg, ok := sites.Get("uhdc")
	if !ok {
		t.Fatal("uhdc site missing from catalog")
	}
	if cfg.APIBaseURL != "https://api.uhdc.top/api" || cfg.WebBaseURL != "https://www.uhdc.top" {
		t.Fatalf("uhdc cfg=%+v", cfg)
	}
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01&dn=Movie.2023.2160p"
	var sawLists, sawDownload bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("apikey") != uhdcAPIKey || r.Header.Get("identity") != uhdcIdentity {
			t.Errorf("missing api credentials headers=%v", r.Header)
		}
		q := r.URL.Query()
		if q.Get("sign") == "" || q.Get("timestamp") == "" || q.Get("nonce") == "" {
			t.Errorf("missing signature params: %s", r.URL.RawQuery)
		}
		signed := map[string]string{}
		for k := range q {
			if k != "sign" {
				signed[k] = q.Get(k)
			}
		}
		if q.Get("sign") != uhdcSign(signed) {
			t.Errorf("bad signature query=%s", r.URL.RawQuery)
		}
		switch r.URL.Path {
		case "/api/v1/lists":
			sawLists = true
			if q.Get("name") != "流浪地球" || q.Get("type_id") != "0" || q.Get("down_type") != "1" || q.Get("page") != "1" {
				t.Errorf("lists params=%v", q)
			}
			_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{
				"items":[
					{"id":"1-517527","index_id":517527,"name":"<em>流浪地球</em>2[国语中字].2023.2160p","file_size":"47.09 GB","img":"https://img.example/p.jpg","created_at":"2026-09-24 00:18","year":2023,"down_cond":0,"down_type":1,"format_id":{"name":"WebDL"},"pixel_id":{"name":"4K"},"video_codec":{"name":"HEVC"},"frame_rate":{"name":"50FPS"},"video_standard_id":{"name":"杜比视界＆HDR"},"audio_standard_id":{"name":"杜比数字+"},"tag":[{"name":"特效字幕"},{"name":"国语配音"}],"web_platform":[],"update_status":{"name":"单集"},"category_id":{"name":"科幻"},"country_id":{"name":"大陆"}},
					{"id":"1-999999","index_id":999999,"name":"<em>流浪地球</em>付费版","file_size":"20 GB","down_cond":1,"down_type":1},
					{"id":"1-517527","index_id":517527,"name":"<em>流浪地球</em>2重复项","down_cond":0,"down_type":1}
				],
				"pageInfo":{"total":31,"currentPage":1,"pageSize":30,"totalPage":2}
			}}`))
		case "/api/v1/download":
			sawDownload = true
			switch q.Get("id") {
			case "1-517527":
				_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"btn_type":0,"down_type":1,"download_type":2,"down_link":"` + magnet + `","down_msg":""}}`))
			case "1-999999":
				_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"btn_type":1,"down_link":"","down_msg":"请登录"}}`))
			default:
				_, _ = w.Write([]byte(`{"success":false,"code":4001,"message":"参数错误2"}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	oldSearch := siteSearchBaseURL
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return srv.URL }
	t.Cleanup(func() { siteSearchBaseURL = oldSearch })

	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/search/torrents?keyword="+url.QueryEscape("流浪地球")+"&sites=uhdc", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("uhdc search status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["total"] != float64(1) {
		t.Fatalf("uhdc search total=%v items=%v", data["total"], data["items"])
	}
	item := data["items"].([]any)[0].(map[string]any)
	wantURL := cfg.WebBaseURL + "/resource/detail?id=1-517527"
	if item["site_id"] != "uhdc" || item["torrent_id"] != "1-517527" ||
		item["title"] != "流浪地球2[国语中字].2023.2160p" || item["size"] != "47.09 GB" ||
		item["download_url"] != wantURL || item["detail_url"] != wantURL ||
		item["poster_url"] != "https://img.example/p.jpg" {
		t.Fatalf("uhdc item=%v", item)
	}
	if item["size_bytes"].(float64) <= 0 {
		t.Fatalf("size_bytes=%v", item["size_bytes"])
	}
	attrs, ok := item["attrs"].(map[string]any)
	if !ok {
		t.Fatalf("uhdc attrs=%v", item["attrs"])
	}
	wantLabels := "[WebDL 4K HEVC 50FPS 杜比视界＆HDR 杜比数字+ 特效字幕 国语配音]"
	if got := fmt.Sprint(attrs["site_labels"]); got != wantLabels {
		t.Fatalf("site_labels=%s want %s", got, wantLabels)
	}
	if got := fmt.Sprint(attrs["titles_zh"]); got != "[]" {
		t.Fatalf("attrs should keep the standard TorrentAttrs shape, titles_zh=%s", got)
	}
	statuses := data["sites"].([]any)
	if len(statuses) != 1 || statuses[0].(map[string]any)["has_more"] != true {
		t.Fatalf("uhdc site status=%v", statuses)
	}

	// Magnet resolution goes through the signed download API.
	got, err := app.resolveSiteMagnet(context.Background(), cfg, wantURL)
	if err != nil || got != magnet {
		t.Fatalf("resolve magnet=%q err=%v", got, err)
	}
	if _, err := app.resolveSiteMagnet(context.Background(), cfg, cfg.WebBaseURL+"/resource/detail?id=1-999999"); err == nil {
		t.Fatal("expected login-only resource to be rejected")
	}
	if _, err := app.resolveSiteMagnet(context.Background(), cfg, cfg.WebBaseURL+"/resource/detail"); err == nil {
		t.Fatal("expected missing id to fail")
	}
	if !sawLists || !sawDownload {
		t.Fatalf("sawLists=%v sawDownload=%v", sawLists, sawDownload)
	}
}

func TestUhdcQuarkPanelResourcesSeparateAndResolve(t *testing.T) {
	cfg, ok := sites.Get("uhdc")
	if !ok {
		t.Fatal("uhdc site missing from catalog")
	}
	if _, ok := sites.Get("uhdc_quark"); ok {
		t.Fatal("UHDC quark must not be registered as a separate site")
	}
	quarkCfg, ok := uhdcQuarkSiteConfig()
	if !ok || quarkCfg.SiteID != "uhdc_quark" || quarkCfg.DisplayName != "UHDC夸克" {
		t.Fatalf("uhdc quark virtual config=%+v ok=%v", quarkCfg, ok)
	}
	var magnetHits, panHits atomic.Int32
	var parallelMode atomic.Bool
	var arrived atomic.Int32
	bothArrived := make(chan struct{})
	var closeBoth sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/api/v1/lists":
			if parallelMode.Load() {
				if arrived.Add(1) == 2 {
					closeBoth.Do(func() { close(bothArrived) })
				}
				select {
				case <-bothArrived:
				case <-time.After(time.Second):
					http.Error(w, "magnet and quark searches ran serially", http.StatusGatewayTimeout)
					return
				}
			}
			switch q.Get("down_type") {
			case "1":
				magnetHits.Add(1)
				_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"items":[
					{"id":"1-517527","index_id":517527,"name":"<em>新聊斋</em>磁力版","down_cond":0,"down_type":1}
				],"pageInfo":{"total":1,"currentPage":1,"pageSize":30,"totalPage":1}}}`))
			case "4":
				panHits.Add(1)
				if q.Get("name") != "新聊斋" {
					t.Errorf("pan lists keyword=%q", q.Get("name"))
				}
				_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"items":[
					{"id":"2-395041","index_id":395041,"name":"✨️全集更6集 <em>新聊斋</em> (2026) 4K","img":"https://img.example/pan.jpg","year":2026,"down_cond":0,"down_type":4,"format_id":[],"pixel_id":{"name":"4K"},"video_codec":[],"frame_rate":{"name":"24FPS"},"video_standard_id":{"name":"SDR"},"audio_standard_id":[],"tag":[],"download_type":{"id":6,"name":"夸克网盘"}},
					{"id":"2-395039","index_id":395039,"name":"<em>新聊斋</em> 迅雷云盘版","down_cond":0,"down_type":4,"download_type":{"id":8,"name":"迅雷云盘"}},
					{"id":"2-395099","index_id":395099,"name":"<em>新聊斋</em> 付费夸克","down_cond":1,"down_type":4,"download_type":{"id":6,"name":"夸克网盘"}},
					{"id":"2-395042","index_id":395042,"name":"<em>新聊斋</em> 需登录夸克","down_cond":0,"down_type":4,"download_type":{"id":6,"name":"夸克网盘"}}
				],"pageInfo":{"total":4,"currentPage":1,"pageSize":30,"totalPage":2}}}`))
			default:
				t.Errorf("unexpected down_type=%q", q.Get("down_type"))
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/api/v1/download":
			switch q.Get("id") {
			case "2-395041":
				_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"btn_type":0,"down_type":4,"download_type":6,"down_link":"https://pan.quark.cn/s/abc123?pwd=zzzz","down_extra":"zzzz","down_msg":""}}`))
			case "2-395042":
				_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"btn_type":1,"down_type":4,"download_type":6,"down_link":"","down_msg":"请先登录再下载该资源"}}`))
			default:
				_, _ = w.Write([]byte(`{"success":false,"code":4001,"message":"参数错误2"}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	oldSearch := siteSearchBaseURL
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return srv.URL }
	t.Cleanup(func() { siteSearchBaseURL = oldSearch })

	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	// Global torrent search still returns only UHDC magnet resources.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/search/torrents?keyword="+url.QueryEscape("新聊斋")+"&sites=uhdc", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	items := data["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["site_id"] != "uhdc" {
		t.Fatalf("magnet items=%v", items)
	}
	if statuses := data["sites"].([]any); len(statuses) != 1 || statuses[0].(map[string]any)["site_id"] != "uhdc" {
		t.Fatalf("magnet statuses=%v", statuses)
	}
	if magnetHits.Load() != 1 || panHits.Load() != 0 {
		t.Fatalf("global search hits magnet=%d pan=%d, want 1/0", magnetHits.Load(), panHits.Load())
	}

	// Detail panel streams magnet and Quark resources in one request while the
	// two UHDC list calls run concurrently.
	magnetHits.Store(0)
	panHits.Store(0)
	parallelMode.Store(true)
	rec = doRequest(t, app, http.MethodGet,
		"/api/v1/search/torrents/stream?keyword="+url.QueryEscape("新聊斋")+"&sites=uhdc&include_uhdc_quark=true&no_history=true&fresh=1",
		"", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("stream status=%d body=%s", rec.Code, rec.Body.String())
	}
	if magnetHits.Load() != 1 || panHits.Load() != 1 {
		t.Fatalf("stream hits magnet=%d pan=%d, want 1/1", magnetHits.Load(), panHits.Load())
	}
	siteResults := map[string]map[string]any{}
	doneSites := map[string]map[string]any{}
	event := ""
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(line, "event: ") {
			event = strings.TrimPrefix(line, "event: ")
			continue
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &payload); err != nil {
			t.Fatalf("decode %s event %q: %v", event, line, err)
		}
		switch event {
		case "site_result":
			siteResults[payload["site_id"].(string)] = payload
		case "done":
			for _, raw := range payload["sites"].([]any) {
				st := raw.(map[string]any)
				doneSites[st["site_id"].(string)] = st
			}
		}
	}
	magnetResult, ok := siteResults["uhdc"]
	if !ok {
		t.Fatalf("missing uhdc site_result: %s", rec.Body.String())
	}
	if magnetItems := magnetResult["items"].([]any); len(magnetItems) != 1 || magnetItems[0].(map[string]any)["site_id"] != "uhdc" {
		t.Fatalf("magnet result=%v", magnetResult)
	}
	quarkResult, ok := siteResults["uhdc_quark"]
	if !ok {
		t.Fatalf("missing uhdc_quark site_result: %s", rec.Body.String())
	}
	quarkItems := quarkResult["items"].([]any)
	if len(quarkItems) != 2 {
		t.Fatalf("quark items=%v", quarkItems)
	}
	quark := quarkItems[0].(map[string]any)
	wantDetail := cfg.WebBaseURL + "/resource/detail?id=2-395041"
	if quark["site_id"] != "uhdc_quark" || quark["site_name"] != "UHDC夸克" || quark["torrent_id"] != "2-395041" ||
		quark["title"] != "✨️全集更6集 新聊斋 (2026) 4K" ||
		quark["detail_url"] != wantDetail || quark["download_url"] != nil ||
		quark["poster_url"] != "https://img.example/pan.jpg" {
		t.Fatalf("quark item=%v", quark)
	}
	if got := fmt.Sprint(quark["attrs"].(map[string]any)["site_labels"]); got != "[4K 24FPS SDR]" {
		t.Fatalf("quark site_labels=%s", got)
	}
	if st := doneSites["uhdc_quark"]; st == nil || st["site_name"] != "UHDC夸克" || st["count"] != float64(2) || st["has_more"] != true {
		t.Fatalf("done uhdc_quark status=%v", st)
	}
	if st := doneSites["uhdc"]; st == nil || st["count"] != float64(1) || st["has_more"] != false {
		t.Fatalf("done uhdc status=%v", st)
	}

	// Resolve endpoint on the real UHDC site returns the Quark share link and extraction code.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/sites/uhdc/resolve-download", fmt.Sprintf(`{"url":%q}`, wantDetail), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve status=%d body=%s", rec.Code, rec.Body.String())
	}
	resolved := dataMap(t, rec)
	if resolved["url"] != "https://pan.quark.cn/s/abc123?pwd=zzzz" || resolved["extra"] != "zzzz" {
		t.Fatalf("resolved=%v", resolved)
	}
	// Login-gated resources surface the site message.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/sites/uhdc/resolve-download", fmt.Sprintf(`{"url":%q}`, cfg.WebBaseURL+"/resource/detail?id=2-395042"), nil, admin...)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "请先登录再下载该资源") {
		t.Fatalf("login-gated resolve status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestUhdcQuarkFollowsUhdcSiteProxy(t *testing.T) {
	clearProxyEnv(t)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodPut, "/api/v1/network/config",
		`{"proxy_mode":"manual","proxy_url":"socks5://192.168.1.2:7891","proxy_services":["site:uhdc"]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save proxy status=%d body=%s", rec.Code, rec.Body.String())
	}
	cfg, ok := sites.Get("uhdc")
	if !ok {
		t.Fatal("uhdc site missing")
	}
	quarkCfg, ok := uhdcQuarkSiteConfig()
	if !ok {
		t.Fatal("uhdc quark virtual config missing")
	}
	for _, tc := range []struct {
		name string
		cfg  sites.SiteConfig
	}{{"uhdc", cfg}, {"uhdc_quark", quarkCfg}} {
		client := app.btSiteHTTPClient(context.Background(), tc.cfg, time.Second, true)
		transport, ok := client.Transport.(*http.Transport)
		if !ok || transport.Proxy == nil {
			t.Fatalf("%s proxy transport=%#v", tc.name, client.Transport)
		}
		req, _ := http.NewRequest(http.MethodGet, "https://api.uhdc.top/api/api/v1/lists", nil)
		proxyURL, err := transport.Proxy(req)
		if err != nil || proxyURL == nil || proxyURL.String() != "socks5://192.168.1.2:7891" {
			t.Fatalf("%s proxy=%v err=%v", tc.name, proxyURL, err)
		}
	}
}

func TestDownloaderSubmitMagnetForUhdcSite(t *testing.T) {
	cfg, ok := sites.Get("uhdc")
	if !ok {
		t.Fatal("uhdc site missing from catalog")
	}
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01&dn=Movie.2023.2160p"
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/download" || r.URL.Query().Get("id") != "1-517527" {
			t.Errorf("unexpected api request path=%s query=%s", r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"btn_type":0,"down_link":"` + magnet + `"}}`))
	}))
	defer apiSrv.Close()
	oldSearch := siteSearchBaseURL
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return apiSrv.URL }
	t.Cleanup(func() { siteSearchBaseURL = oldSearch })

	srv, sources, _ := newFakeCD2(t)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	body := fmt.Sprintf(`{"name":"CD2","client_type":"clouddrive2","url":"%s","password":"tok","save_path":"/115/offline"}`, srv.URL)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/downloaders", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create downloader=%d body=%s", rec.Code, rec.Body.String())
	}
	id := int64(dataMap(t, rec)["id"].(float64))
	waitDownloaderStatus(t, app, id, "active")

	dlURL := cfg.WebBaseURL + "/resource/detail?id=1-517527"
	rec = doRequest(t, app, http.MethodPost, "/api/v1/downloaders/submit",
		fmt.Sprintf(`{"site_id":"uhdc","download_url":"%s"}`, dlURL), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("submit=%d body=%s", rec.Code, rec.Body.String())
	}
	sub := dataMap(t, rec)
	if sub["info_hash"] != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("submit data=%v", sub)
	}
	if len(*sources) != 1 || (*sources)[0] != magnet {
		t.Fatalf("CD2 got sources=%v", *sources)
	}
}

func TestUhdcSearchSkipsNonFreeAndMergesKeywords(t *testing.T) {
	cfg, _ := sites.Get("uhdc")
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		var payload string
		switch name {
		case "流浪地球":
			payload = `{"success":true,"code":200,"data":{"items":[{"id":"1-1","name":"<em>流浪地球</em>","down_cond":0,"down_type":1}],"pageInfo":{"totalPage":1}}}`
		case "The Wandering Earth":
			payload = `{"success":true,"code":200,"data":{"items":[{"id":"1-2","name":"The Wandering Earth","down_cond":0,"down_type":1},{"id":"1-3","name":"Paid","down_cond":2,"down_type":1}],"pageInfo":{"totalPage":1}}}`
		default:
			payload = `{"success":true,"code":200,"data":{"items":[],"pageInfo":{"totalPage":0}}}`
		}
		_, _ = w.Write([]byte(payload))
	}))
	defer apiSrv.Close()
	oldSearch := siteSearchBaseURL
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return apiSrv.URL }
	t.Cleanup(func() { siteSearchBaseURL = oldSearch })

	app := newAcceptanceTestApp(t)
	items, hasMore, err := app.fetchSiteSearch(context.Background(), cfg, []string{"流浪地球", "The Wandering Earth"}, 1)
	if err != nil {
		t.Fatalf("fetch uhdc: %v", err)
	}
	if len(items) != 2 || hasMore == nil || *hasMore {
		t.Fatalf("items=%v hasMore=%v", items, hasMore)
	}
	ids := []string{items[0]["torrent_id"].(string), items[1]["torrent_id"].(string)}
	if strings.Join(ids, ",") != "1-1,1-2" {
		t.Fatalf("ids=%v", ids)
	}
}

func TestUhdcItemLabelsDeduplicatesAndCaps(t *testing.T) {
	item := uhdcListItem{
		Format: json.RawMessage(`{"name":" 4K "}`),
		Pixel:  json.RawMessage(`{"name":"4K"}`),
		Tags:   json.RawMessage(`[{"name":"中字"},{"name":""},{"name":" 中字 "}]`),
		Year:   2024,
	}
	labels := uhdcItemLabels(item)
	if got, want := strings.Join(labels, "|"), "4K|中字"; got != want {
		t.Fatalf("labels=%s want %s", got, want)
	}
	if siteSearchAttrs(nil) != nil {
		t.Fatal("empty labels should leave attrs nil")
	}
	many := uhdcListItem{Tags: json.RawMessage(`[{"name":"a"},{"name":"b"},{"name":"c"},{"name":"d"},{"name":"e"},{"name":"f"},{"name":"g"},{"name":"h"},{"name":"i"},{"name":"j"},{"name":"k"},{"name":"l"},{"name":"m"},{"name":"n"},{"name":"o"},{"name":"p"},{"name":"q"},{"name":"r"}]`)}
	if got := len(uhdcItemLabels(many)); got != siteLabelMaxCount {
		t.Fatalf("labels len=%d want %d", got, siteLabelMaxCount)
	}
}

func TestUhdcSearchFallsBackToBaseTitle(t *testing.T) {
	cfg, _ := sites.Get("uhdc")
	var names []string
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		names = append(names, name)
		if name == "仙逆" {
			_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"items":[{"id":"1-1","name":"<em>仙逆</em>.年番1[第172集]","down_cond":0,"down_type":1}],"pageInfo":{"totalPage":1}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"items":[],"pageInfo":{"totalPage":0}}}`))
	}))
	defer apiSrv.Close()
	oldSearch := siteSearchBaseURL
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return apiSrv.URL }
	t.Cleanup(func() { siteSearchBaseURL = oldSearch })

	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/search/torrents?keyword="+url.QueryEscape("仙逆 年番5")+"&sites=uhdc", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("fallback search status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	items := data["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["torrent_id"] != "1-1" {
		t.Fatalf("fallback items=%v", items)
	}
	if got, want := strings.Join(names, "|"), "仙逆 年番5|仙逆"; got != want {
		t.Fatalf("queried names=%s want %s", got, want)
	}
	if got := cfg.SiteID; got != "uhdc" {
		t.Fatalf("site id=%s", got)
	}
}
