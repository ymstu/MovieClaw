package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
	"github.com/movieclaw/movieclaw/server/internal/sites"
	"github.com/movieclaw/movieclaw/server/internal/update"
)

func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"ALL_PROXY", "all_proxy", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(name, "")
	}
}

func sortedStringsFromAny(t *testing.T, raw any) []string {
	t.Helper()
	arr, ok := raw.([]any)
	if !ok {
		t.Fatalf("expected array, got %#v", raw)
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("expected string, got %#v", item)
		}
		out = append(out, s)
	}
	return out
}

func TestNetworkConfigDefaultsCatalogSaveAndValidation(t *testing.T) {
	clearProxyEnv(t)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/network/config", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous config status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/network/config", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member config status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/network/config", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("config status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["proxy_mode"] != "env" {
		t.Fatalf("proxy_mode=%v", data["proxy_mode"])
	}
	services := sortedStringsFromAny(t, data["proxy_services"])
	sort.Strings(services)
	if strings.Join(services, ",") != "fanart,github,image,tmdb" {
		t.Fatalf("default proxy_services=%v", services)
	}
	catalog, ok := data["services"].([]any)
	if !ok {
		t.Fatalf("services=%#v", data["services"])
	}
	ids := map[string]bool{}
	for _, item := range catalog {
		obj, _ := item.(map[string]any)
		id, _ := obj["id"].(string)
		ids[id] = true
		if id == "site:btbtla" && obj["label"] != "BT影视" {
			t.Fatalf("btbtla label=%v", obj["label"])
		}
	}
	for _, id := range []string{"tmdb", "image", "fanart", "llm", "web_search", "github", "site:btbtla"} {
		if !ids[id] {
			t.Fatalf("missing service catalog id %q in %v", id, ids)
		}
	}
	for _, removed := range []string{"site:clm17", "site:cilisousuo"} {
		if ids[removed] {
			t.Fatalf("removed service catalog id %q still present", removed)
		}
	}
	if ids["douban"] {
		t.Fatalf("douban must not be offered as a proxy service: %v", ids)
	}
	mirrors, _ := data["mirror_defaults"].(map[string]any)
	if !strings.HasPrefix(mirrors["tmdb_api_base_url"].(string), "http") {
		t.Fatalf("mirror_defaults=%v", mirrors)
	}
	presets, _ := data["pypi_index_presets"].(map[string]any)
	if presets["PyPI"] != defaultPypiIndex || presets["清华镜像"] != tsinghuaPypiIndex {
		t.Fatalf("pypi presets=%v", presets)
	}
	if data["env_proxy_detected"] != "" {
		t.Fatalf("env_proxy_detected=%v", data["env_proxy_detected"])
	}

	// Save manual proxy, dedupe services, encrypt proxy_url in storage.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/network/config", `{
		"proxy_mode":"manual",
		"proxy_url":" socks5://192.168.1.2:7891 ",
		"proxy_services":["tmdb","site:btbtla","tmdb","douban"],
		"tmdb_api_base_url":"https://tmdb.example.com",
		"tmdb_image_base_url":"https://img.example.com/",
		"douban_api_base_url":"https://douban.example.com/",
		"pypi_index_url":"https://pypi.tuna.tsinghua.edu.cn/simple/"
	}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save status=%d body=%s", rec.Code, rec.Body.String())
	}
	saved := dataMap(t, rec)
	if saved["proxy_mode"] != "manual" || saved["proxy_url"] != "socks5://192.168.1.2:7891" {
		t.Fatalf("saved proxy=%v/%v", saved["proxy_mode"], saved["proxy_url"])
	}
	gotServices := sortedStringsFromAny(t, saved["proxy_services"])
	if strings.Join(gotServices, ",") != "site:btbtla,tmdb" {
		t.Fatalf("saved services=%v", gotServices)
	}
	if saved["tmdb_api_base_url"] != "https://tmdb.example.com/3" ||
		saved["tmdb_image_base_url"] != "https://img.example.com/t/p" ||
		saved["douban_api_base_url"] != "https://douban.example.com/" ||
		saved["pypi_index_url"] != "https://pypi.tuna.tsinghua.edu.cn/simple" {
		t.Fatalf("normalized mirrors=%v", saved)
	}
	var stored string
	if err := app.DB.SQL.QueryRow(`SELECT value_json FROM app_setting WHERE namespace='network.egress'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "socks5://192.168.1.2:7891") || !strings.Contains(stored, "enc::") {
		t.Fatalf("proxy_url not encrypted in storage: %s", stored)
	}
	ctx := context.Background()
	if got := app.egressProxyURL(ctx, "tmdb", false); got != "socks5://192.168.1.2:7891" {
		t.Fatalf("tmdb proxy=%q", got)
	}
	if got := app.egressProxyURL(ctx, "site:btbtla", false); got != "socks5://192.168.1.2:7891" {
		t.Fatalf("site proxy=%q", got)
	}
	if got := app.egressProxyURL(ctx, "douban", false); got != "" {
		t.Fatalf("douban proxy=%q", got)
	}
	if got := app.egressProxyURL(ctx, "tmdb", true); got != "" {
		t.Fatalf("LAN scope proxy=%q", got)
	}

	// GET roundtrips the decrypted URL and normalized values.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/network/config", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("reload status=%d", rec.Code)
	}
	reloaded := dataMap(t, rec)
	if reloaded["proxy_url"] != "socks5://192.168.1.2:7891" || reloaded["tmdb_api_base_url"] != "https://tmdb.example.com/3" {
		t.Fatalf("reloaded=%v", reloaded)
	}

	// Omitting pypi_index_url preserves the stored value; an empty string clears it.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/network/config", `{"proxy_mode":"off"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("preserve pypi status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["pypi_index_url"] != "https://pypi.tuna.tsinghua.edu.cn/simple" {
		t.Fatalf("pypi not preserved: %v", dataMap(t, rec)["pypi_index_url"])
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/network/config", `{"proxy_mode":"off","pypi_index_url":""}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["pypi_index_url"] != "" {
		t.Fatalf("pypi clear status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := app.effectivePypiIndexURL(ctx); got != defaultPypiIndex {
		t.Fatalf("effective pypi=%q", got)
	}

	// Custom mirror paths are preserved.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/network/config", `{
		"proxy_mode":"off",
		"tmdb_api_base_url":"https://x.example.com/tmdb",
		"tmdb_image_base_url":"https://x.example.com/img/t/p/"
	}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("custom mirror status=%d body=%s", rec.Code, rec.Body.String())
	}
	custom := dataMap(t, rec)
	if custom["tmdb_api_base_url"] != "https://x.example.com/tmdb" ||
		custom["tmdb_image_base_url"] != "https://x.example.com/img/t/p" {
		t.Fatalf("custom mirror=%v", custom)
	}

	// Validation errors.
	cases := []struct {
		body string
		key  string
		msg  string
	}{
		{`{"proxy_mode":"manual","proxy_url":""}`, "errors.network.proxyRequired", ""},
		{`{"proxy_mode":"manual","proxy_url":"ftp://1.2.3.4:21"}`, "errors.network.proxySchemeInvalid", "协议不支持"},
		{`{"proxy_mode":"off","tmdb_api_base_url":"not-a-url"}`, "errors.network.httpUrlRequired", "TMDB 接口镜像"},
		{`{"proxy_mode":"off","pypi_index_url":"ftp://x.example/simple"}`, "errors.network.httpUrlRequired", "插件依赖包索引"},
	}
	for _, tc := range cases {
		rec = doRequest(t, app, http.MethodPut, "/api/v1/network/config", tc.body, nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("validation %s status=%d body=%s", tc.body, rec.Code, rec.Body.String())
		}
		code, msg, key := errorFields(t, rec)
		if code != "BAD_REQUEST" || key != tc.key || (tc.msg != "" && !strings.Contains(msg, tc.msg)) {
			t.Fatalf("validation %s code/key/msg=%q/%q/%q", tc.body, code, key, msg)
		}
	}
}

type probeRecord struct {
	service string
	request *http.Request
}

func TestNetworkProbeTargetsAndClassification(t *testing.T) {
	clearProxyEnv(t)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	var records []probeRecord
	status := http.StatusOK
	var probeErr error
	origFactory := networkProbeClientFactory
	networkProbeClientFactory = func(_ *App, _ context.Context, service string) *http.Client {
		return &http.Client{Transport: shareProxyRoundTrip(func(req *http.Request) (*http.Response, error) {
			records = append(records, probeRecord{service: service, request: req.Clone(context.Background())})
			if probeErr != nil {
				return nil, probeErr
			}
			return shareProxyTestResponse(status, "application/json", `{}`, nil), nil
		})}
	}
	defer func() { networkProbeClientFactory = origFactory }()

	probe := func(service string) (*httptest.ResponseRecorder, map[string]any) {
		rec := doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"`+service+`"}`, nil, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("probe %s status=%d body=%s", service, rec.Code, rec.Body.String())
		}
		return rec, dataMap(t, rec)
	}
	last := func() *http.Request { return records[len(records)-1].request }

	// TMDB with bearer key and with plain key.
	t.Setenv("TMDB_API_BASE_URL", "http://tmdb.test")
	t.Setenv("TMDB_API_KEY", "eyJhbGciOiJIUzI1NiJ9.payload.sig")
	probe("tmdb")
	if got := last().URL.String(); got != "http://tmdb.test/3/configuration" {
		t.Fatalf("tmdb bearer url=%q", got)
	}
	if got := last().Header.Get("Authorization"); got != "Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig" {
		t.Fatalf("tmdb auth=%q", got)
	}
	t.Setenv("TMDB_API_KEY", "plain-key")
	probe("tmdb")
	if got := last().URL.String(); got != "http://tmdb.test/3/configuration?api_key=plain-key" {
		t.Fatalf("tmdb plain url=%q", got)
	}

	// Douban and image effective mirror URLs.
	t.Setenv("DOUBAN_API_BASE_URL", "http://douban.test/v2/")
	probe("douban")
	if got := last().URL.String(); got != "http://douban.test/v2/subject_collection/movie_hot_gaia/items?start=0&count=1" {
		t.Fatalf("douban url=%q", got)
	}
	if last().Header.Get("Referer") != "https://m.douban.com/movie/" || !strings.Contains(last().Header.Get("User-Agent"), "iPhone") {
		t.Fatalf("douban headers=%v", last().Header)
	}
	t.Setenv("TMDB_IMAGE_BASE_URL", "http://img.test")
	probe("image")
	if got := last().URL.String(); got != "http://img.test/t/p" {
		t.Fatalf("image url=%q", got)
	}

	// Fanart carries saved key in a header.
	probe("fanart")
	if got := last().URL.String(); got != "https://webservice.fanart.tv/v3/movies/550" || last().Header.Get("api-key") != "" {
		t.Fatalf("fanart no-key url=%q headers=%v", got, last().Header)
	}
	if err := scrapeconf.SaveFanart(context.Background(), app.Store, scrapeconf.FanartSetting{APIKey: "bad-key"}); err != nil {
		t.Fatal(err)
	}
	probe("fanart")
	if last().Header.Get("api-key") != "bad-key" {
		t.Fatalf("fanart key header=%q", last().Header.Get("api-key"))
	}

	// Web search provider probe URL.
	probe("web_search")
	if got := last().URL.String(); got != "https://api.tavily.com/search" {
		t.Fatalf("web_search default=%q", got)
	}
	if err := app.Store.SetRaw(context.Background(), "agent.web_search", `{"provider":"exa","api_key":""}`); err != nil {
		t.Fatal(err)
	}
	probe("web_search")
	if got := last().URL.String(); got != "https://api.exa.ai/search" {
		t.Fatalf("web_search exa=%q", got)
	}

	// LLM probe requires a provider; the seeded fixture's key is not decryptable.
	if _, err := app.DB.SQL.Exec(`DELETE FROM llm_provider`); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"llm"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("llm unconfigured status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.llm.providerRequired" {
		t.Fatalf("llm unconfigured key=%q", key)
	}
	encKey, err := app.Box.Encrypt("llm-secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO llm_provider (id, created_at, updated_at, provider_type, base_url, api_key, default_model, status, name, api_protocol)
		VALUES (9, '2026-01-01 00:00:00.000000', '2026-01-01 00:00:00.000000', 'deepseek', '', ?, 'deepseek-chat', 'OK', 'DS', 'chat_completions')`, encKey); err != nil {
		t.Fatal(err)
	}
	probe("llm")
	if got := last().URL.String(); got != "https://api.deepseek.com/models" || last().Header.Get("Authorization") != "Bearer llm-secret" {
		t.Fatalf("llm preset url=%q auth=%q", got, last().Header.Get("Authorization"))
	}
	if _, err := app.DB.SQL.Exec(`UPDATE llm_provider SET provider_type='chatgpt' WHERE id=9`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"llm"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("llm chatgpt status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.llm.chatgptNetworkProbe" {
		t.Fatalf("llm chatgpt key=%q", key)
	}

	// Telegram/Discord accounts.
	for _, service := range []string{"telegram", "discord"} {
		rec = doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"`+service+`"}`, nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s missing status=%d", service, rec.Code)
		}
		if _, _, key := errorFields(t, rec); key != "errors.network.botMissing" {
			t.Fatalf("%s missing key=%q", service, key)
		}
	}
	tokenEnc, err := app.Box.Encrypt(`{"token":"test-bot-token"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, service := range []string{"telegram", "discord"} {
		if _, err := app.DB.SQL.Exec(`INSERT INTO channel_account (id, created_at, updated_at, channel_id, account_id, token, base_url, status)
			VALUES (?, '2026-01-01 00:00:00.000000', '2026-01-01 00:00:00.000000', ?, 'acc', ?, '', 'active')`, map[string]int{"telegram": 1, "discord": 2}[service], service, tokenEnc); err != nil {
			t.Fatal(err)
		}
	}
	probe("telegram")
	if got := last().URL.String(); got != "https://api.telegram.org/bottest-bot-token/getMe" {
		t.Fatalf("telegram url=%q", got)
	}
	probe("discord")
	if got := last().URL.String(); got != "https://discord.com/api/v10/users/@me" || last().Header.Get("Authorization") != "Bot test-bot-token" {
		t.Fatalf("discord url=%q auth=%q", got, last().Header.Get("Authorization"))
	}

	// Feishu host selection and malformed credentials.
	probe("feishu")
	if got := last().URL.String(); got != "https://open.feishu.cn/" {
		t.Fatalf("feishu default url=%q", got)
	}
	feishuEnc, err := app.Box.Encrypt(`{"webhook_url":"https://open.larksuite.com/open-apis/bot/v2/hook/token-123"}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO channel_account (id, created_at, updated_at, channel_id, account_id, token, base_url, status)
		VALUES (3, '2026-01-01 00:00:00.000000', '2026-01-01 00:00:00.000000', 'feishu', 'acc', ?, '', 'active')`, feishuEnc); err != nil {
		t.Fatal(err)
	}
	probe("feishu")
	if got := last().URL.String(); got != "https://open.larksuite.com/" {
		t.Fatalf("feishu lark url=%q", got)
	}
	badEnc, err := app.Box.Encrypt(`{"app_id":"cli_app","app_secret":"app-secret","domain":"lark"}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE channel_account SET token=? WHERE id=3`, badEnc); err != nil {
		t.Fatal(err)
	}
	probe("feishu")
	if got := last().URL.String(); got != "https://open.larksuite.com/" {
		t.Fatalf("feishu app lark url=%q", got)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE channel_account SET token='enc::broken' WHERE id=3`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"feishu"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("feishu broken status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.network.feishuCredentialsInvalid" {
		t.Fatalf("feishu broken key=%q", key)
	}

	// Cloud and push.
	probe("movieclaw_cloud")
	if got := last().URL.String(); got != "https://api.movieclaw.io/.well-known/movieclaw-cloud" {
		t.Fatalf("cloud url=%q", got)
	}
	t.Setenv("MOVIECLAW_CLOUD_URL", "https://cloud.example.com/")
	probe("movieclaw_cloud")
	if got := last().URL.String(); got != "https://cloud.example.com/.well-known/movieclaw-cloud" {
		t.Fatalf("custom cloud url=%q", got)
	}
	t.Setenv("MOVIECLAW_CLOUD_URL", "")
	probe("movieclaw_push")
	if got := last().URL.String(); got != "https://push.movieclaw.io/v1/info" || last().Header.Get("Authorization") != "" {
		t.Fatalf("push default url=%q headers=%v", got, last().Header)
	}
	if err := app.Store.SetRaw(context.Background(), pushChannelsNamespace, `{"official_enabled":false,"relays":[
		{"id":"lan","url":"http://192.168.1.5:8080","enabled":true},
		{"id":"off","url":"https://off.example.com","enabled":false},
		{"id":"wan","url":"https://relay.example.com","enabled":true}
	]}`); err != nil {
		t.Fatal(err)
	}
	probe("movieclaw_push")
	if got := last().URL.String(); got != "https://relay.example.com/v1/info" {
		t.Fatalf("push relay url=%q", got)
	}
	if err := app.Store.SetRaw(context.Background(), pushChannelsNamespace, `{"official_enabled":false,"relays":[{"id":"lan","url":"http://192.168.1.5:8080","enabled":true}]}`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"movieclaw_push"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("push lan status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.network.relayNotAffected" {
		t.Fatalf("push lan key=%q", key)
	}
	if err := app.Store.SetRaw(context.Background(), pushChannelsNamespace, `{"official_enabled":true,"relays":[]}`); err != nil {
		t.Fatal(err)
	}

	// Webhook.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"webhook"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("webhook missing status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.network.webhookMissing" {
		t.Fatalf("webhook missing key=%q", key)
	}
	if err := app.Store.SetRaw(context.Background(), webhookNamespace, `{"enabled":true,"endpoints":[
		{"id":"off","url":"http://off.test/hook","enabled":false},
		{"id":"on","url":"http://receiver.test/hook","enabled":true,"headers":{"X-Test":"1"}}
	]}`); err != nil {
		t.Fatal(err)
	}
	probe("webhook")
	if got := last().URL.String(); got != "http://receiver.test/hook" || last().Header.Get("X-Test") != "1" {
		t.Fatalf("webhook url=%q headers=%v", got, last().Header)
	}

	// GitHub.
	if err := app.Update.SavePrefs(context.Background(), update.Prefs{KeepVersions: 3, GithubToken: "ghp_token"}); err != nil {
		t.Fatal(err)
	}
	probe("github")
	if got := last().URL.String(); got != "https://api.github.com/repos/movieclaw/movieclaw/releases?per_page=1" {
		t.Fatalf("github url=%q", got)
	}
	if last().Header.Get("Accept") != "application/vnd.github+json" ||
		last().Header.Get("User-Agent") != "movieclaw-updater" ||
		last().Header.Get("Authorization") != "Bearer ghp_token" {
		t.Fatalf("github headers=%v", last().Header)
	}

	// PyPI and site.
	probe("pypi")
	if got := last().URL.String(); got != "https://pypi.org/simple/pip/" ||
		last().Header.Get("Accept") != "application/vnd.pypi.simple.v1+json, text/html;q=0.1" {
		t.Fatalf("pypi url=%q headers=%v", got, last().Header)
	}
	if rec = doRequest(t, app, http.MethodPut, "/api/v1/network/config", `{"proxy_mode":"off","pypi_index_url":"https://mirror.example/simple/"}`, nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("save pypi status=%d body=%s", rec.Code, rec.Body.String())
	}
	probe("pypi")
	if got := last().URL.String(); got != "https://mirror.example/simple/pip/" {
		t.Fatalf("pypi mirror url=%q", got)
	}
	probe("site:btbtla")
	cfg, ok := sites.Get("btbtla")
	if !ok || last().URL.String() != cfg.BaseURL {
		t.Fatalf("site probe url=%q cfg=%v", last().URL.String(), cfg)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"site:unknown"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("site unknown status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.network.siteUnknown" {
		t.Fatalf("site unknown key=%q", key)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"nope"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.network.serviceUnknown" {
		t.Fatalf("unknown key=%q", key)
	}

	// Classification and failure modes.
	status = http.StatusOK
	_, result := probe("tmdb")
	if result["ok"] != true || result["message_key"] != "settings.network.responses.validKey" || result["latency_ms"] == nil {
		t.Fatalf("tmdb 200 result=%v", result)
	}
	status = http.StatusUnauthorized
	_, result = probe("tmdb")
	if result["ok"] != true || result["message_key"] != "settings.network.responses.invalidTmdbKey" {
		t.Fatalf("tmdb 401 result=%v", result)
	}
	status = http.StatusServiceUnavailable
	_, result = probe("tmdb")
	if result["ok"] != true || result["message_key"] != "settings.network.responses.http" {
		t.Fatalf("tmdb 503 result=%v", result)
	}
	status = http.StatusUnauthorized
	if err := app.Store.SetRaw(context.Background(), "metadata.fanart", `{"api_key":""}`); err != nil {
		t.Fatal(err)
	}
	// SaveFanart writes encrypted key; clear it by loading/emptying via SaveFanart.
	if err := scrapeconf.SaveFanart(context.Background(), app.Store, scrapeconf.FanartSetting{APIKey: ""}); err != nil {
		t.Fatal(err)
	}
	_, result = probe("fanart")
	if result["message_key"] != "settings.network.responses.missingFanartKey" {
		t.Fatalf("fanart missing key result=%v", result)
	}
	if err := scrapeconf.SaveFanart(context.Background(), app.Store, scrapeconf.FanartSetting{APIKey: "bad-key"}); err != nil {
		t.Fatal(err)
	}
	_, result = probe("fanart")
	if result["message_key"] != "settings.network.responses.invalidFanartKey" {
		t.Fatalf("fanart invalid key result=%v", result)
	}
	status = http.StatusForbidden
	_, result = probe("github")
	if result["message_key"] != "settings.network.responses.githubLimit" {
		t.Fatalf("github 403 result=%v", result)
	}
	status = http.StatusOK
	_, result = probe("movieclaw_cloud")
	if result["message_key"] != "settings.network.responses.cloud" {
		t.Fatalf("cloud result=%v", result)
	}
	_, result = probe("movieclaw_push")
	if result["message_key"] != "settings.network.responses.push" {
		t.Fatalf("push result=%v", result)
	}
	_, result = probe("telegram")
	if result["message_key"] != "settings.network.responses.http" {
		t.Fatalf("telegram 200 result=%v", result)
	}
	status = http.StatusUnauthorized
	_, result = probe("telegram")
	if result["message_key"] != "settings.network.responses.bot" {
		t.Fatalf("telegram 401 result=%v", result)
	}
	status = http.StatusOK
	_, result = probe("web_search")
	if result["message_key"] != "settings.network.responses.search" {
		t.Fatalf("web_search result=%v", result)
	}
	status = http.StatusTooManyRequests
	_, result = probe("github")
	if result["message_key"] != "settings.network.responses.githubLimit" {
		t.Fatalf("github 429 result=%v", result)
	}

	probeErr = &url.Error{Op: "Get", URL: "http://x", Err: context.DeadlineExceeded}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"image"}`, nil, admin...)
	result = dataMap(t, rec)
	if result["ok"] != false || result["latency_ms"] != nil || result["message_key"] != "settings.network.responses.timeout" {
		t.Fatalf("timeout result=%v", result)
	}
	probeErr = errors.New("Raw external reason 原始原因")
	rec = doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"image"}`, nil, admin...)
	result = dataMap(t, rec)
	if result["ok"] != false || result["latency_ms"] != nil || result["message_key"] != "settings.network.responses.failed" {
		t.Fatalf("failed result=%v", result)
	}
	params, _ := result["message_params"].(map[string]any)
	if params["error"] != "Raw external reason 原始原因" || params["kind"] != "ConnectError" {
		t.Fatalf("failed params=%v", result["message_params"])
	}

	// Validation and auth.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing service status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":""}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty service status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"tmdb"}`, nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member probe status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/network/test", `{"service":"tmdb"}`, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous probe status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestNetworkStoredEgressShapeAndPlaintextProxyCompatibility(t *testing.T) {
	clearProxyEnv(t)
	app := newAcceptanceTestApp(t)
	ctx := context.Background()
	// Legacy plaintext proxy_url remains readable.
	if err := app.Store.SetRaw(ctx, networkEgressNamespace, `{"proxy_mode":"manual","proxy_url":"http://legacy.proxy:8080","proxy_services":["tmdb"]}`); err != nil {
		t.Fatal(err)
	}
	setting, err := app.loadNetworkEgressSetting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if setting.ProxyURL != "http://legacy.proxy:8080" || setting.ProxyMode != "manual" {
		t.Fatalf("legacy setting=%+v", setting)
	}
	if got := app.egressProxyURL(ctx, "tmdb", false); got != "http://legacy.proxy:8080" {
		t.Fatalf("legacy proxy=%q", got)
	}
	// Unknown service catalog SQL does not break config view.
	raw, err := json.Marshal(setting)
	if err != nil || len(raw) == 0 {
		t.Fatal(err)
	}
}

func TestDoubanNeverUsesEgressProxy(t *testing.T) {
	clearProxyEnv(t)
	app := newAcceptanceTestApp(t)
	ctx := context.Background()

	// Even a legacy stored config that still lists douban must not proxy Douban.
	if err := app.Store.SetRaw(ctx, networkEgressNamespace, `{"proxy_mode":"manual","proxy_url":"http://127.0.0.1:7891","proxy_services":["douban","image","fanart"]}`); err != nil {
		t.Fatal(err)
	}
	setting, err := app.loadNetworkEgressSetting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(setting.ProxyServices, ",") != "image,fanart" {
		t.Fatalf("loaded proxy_services=%v", setting.ProxyServices)
	}
	if got := app.egressProxyURL(ctx, "douban", false); got != "" {
		t.Fatalf("douban egress proxy=%q", got)
	}

	// Douban hosts bypass the image proxy; other image hosts still use it.
	for _, host := range []string{"img3.doubanio.com", "img1.douban.com", "doubanio.com"} {
		if got := imageEgressServiceForHost(host); got != "" {
			t.Fatalf("imageEgressServiceForHost(%q)=%q", host, got)
		}
		transport, ok := app.imageProxyHTTPClient(ctx, host).Transport.(*http.Transport)
		if !ok || transport.Proxy != nil {
			t.Fatalf("%s should use a direct transport: %#v", host, transport)
		}
	}
	for _, host := range []string{"image.tmdb.org", "assets.fanart.tv"} {
		if got := imageEgressServiceForHost(host); got == "" {
			t.Fatalf("imageEgressServiceForHost(%q) should be proxied", host)
		}
		transport, ok := app.imageProxyHTTPClient(ctx, host).Transport.(*http.Transport)
		if !ok || transport.Proxy == nil {
			t.Fatalf("%s should use the configured proxy: %#v", host, transport)
		}
	}
}
