package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/sites"
)

// UHDC (uhdc.top) exposes a signed JSON API. These credentials are embedded in
// the site's public web bundle; they identify the client, not a user account.
const (
	uhdcAPIKey   = "8235accc11"
	uhdcIdentity = "2cdeb209ca0251bbed56ed5cc3825556"
	uhdcSignKey  = "yagam2028api8x8m3m6n9p5x2r1swt"

	uhdcPageSize = 30
	uhdcMaxItems = 150
)

type uhdcEnvelope struct {
	Success bool            `json:"success"`
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type uhdcPageInfo struct {
	Total       int `json:"total"`
	CurrentPage int `json:"currentPage"`
	PageSize    int `json:"pageSize"`
	TotalPage   int `json:"totalPage"`
}

type uhdcListItem struct {
	Name          string          `json:"name"`
	IndexID       int64           `json:"index_id"`
	ID            string          `json:"id"`
	FileSize      string          `json:"file_size"`
	Img           string          `json:"img"`
	CreatedAt     string          `json:"created_at"`
	Year          int             `json:"year"`
	DownCond      int             `json:"down_cond"`
	DownType      int             `json:"down_type"`
	Format        json.RawMessage `json:"format_id"`
	Pixel         json.RawMessage `json:"pixel_id"`
	VideoCodec    json.RawMessage `json:"video_codec"`
	FrameRate     json.RawMessage `json:"frame_rate"`
	VideoStandard json.RawMessage `json:"video_standard_id"`
	AudioStandard json.RawMessage `json:"audio_standard_id"`
	Tags          json.RawMessage `json:"tag"`
	DownloadType  json.RawMessage `json:"download_type"`
}

type uhdcListData struct {
	Items    []uhdcListItem `json:"items"`
	PageInfo uhdcPageInfo   `json:"pageInfo"`
}

type uhdcDownloadData struct {
	BtnType   int    `json:"btn_type"`
	DownLink  string `json:"down_link"`
	DownExtra string `json:"down_extra"`
	DownMsg   string `json:"down_msg"`
}

// uhdcEncodeURIComponent matches JavaScript's encodeURIComponent, which the
// site uses when canonicalizing parameters for the request signature.
func uhdcEncodeURIComponent(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0f])
	}
	return b.String()
}

func uhdcSign(params map[string]string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, uhdcEncodeURIComponent(k)+"="+uhdcEncodeURIComponent(params[k]))
	}
	mac := hmac.New(sha1.New, []byte(uhdcSignKey))
	_, _ = mac.Write([]byte(strings.Join(parts, "&")))
	return hex.EncodeToString(mac.Sum(nil))
}

func uhdcNonce() string {
	const chars = "0123456789abcdefghijklmnopqrstuvwxyz"
	buf := make([]byte, 10)
	if _, err := rand.Read(buf); err != nil {
		n := time.Now().UnixNano()
		for i := range buf {
			buf[i] = byte(n % int64(len(chars)))
			n /= int64(len(chars))
		}
	}
	for i := range buf {
		buf[i] = chars[int(buf[i])%len(chars)]
	}
	return string(buf)
}

func uhdcSignedQuery(params map[string]string) string {
	p := make(map[string]string, len(params)+3)
	for k, v := range params {
		p[k] = v
	}
	p["timestamp"] = strconv.FormatInt(time.Now().Unix(), 10)
	p["nonce"] = uhdcNonce()
	p["sign"] = uhdcSign(p)
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, uhdcEncodeURIComponent(k)+"="+uhdcEncodeURIComponent(p[k]))
	}
	return strings.Join(parts, "&")
}

func (a *App) uhdcAPIGet(ctx context.Context, cfg sites.SiteConfig, path string, params map[string]string) (json.RawMessage, error) {
	base := strings.TrimRight(siteSearchBaseURL(cfg), "/")
	rawURL := base + path
	if query := uhdcSignedQuery(params); query != "" {
		rawURL += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	referer := strings.TrimRight(cfg.WebBaseURL, "/")
	if referer == "" {
		referer = strings.TrimRight(cfg.BaseURL, "/")
	}
	req.Header.Set("User-Agent", btBrowserUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	req.Header.Set("Referer", referer+"/")
	req.Header.Set("apikey", uhdcAPIKey)
	req.Header.Set("identity", uhdcIdentity)
	client := a.btSiteHTTPClient(ctx, cfg, 25*time.Second, true)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("uhdc: HTTP %d", resp.StatusCode)
	}
	var env uhdcEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("uhdc: invalid response")
	}
	if !env.Success {
		msg := strings.TrimSpace(env.Message)
		if msg == "" {
			msg = "request failed"
		}
		return nil, fmt.Errorf("uhdc: %s (code %d)", msg, env.Code)
	}
	return env.Data, nil
}

// uhdcRawNames extracts display names from the API's polymorphic label fields:
// they may be a single {name} object, an array of {name} objects, a plain
// string, or an empty array/null.
func uhdcRawNames(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			if text := strings.TrimSpace(x); text != "" {
				out = append(out, text)
			}
		case []any:
			for _, item := range x {
				walk(item)
			}
		case map[string]any:
			if name, ok := x["name"].(string); ok {
				if text := strings.TrimSpace(name); text != "" {
					out = append(out, text)
				}
			}
		}
	}
	walk(value)
	return out
}

// uhdcItemLabels collects the site's technical badges (format, pixel, codec,
// frame rate, HDR/audio standard and custom tags) in display priority order.
// Metadata such as year, genre and region is deliberately left out.
func uhdcItemLabels(it uhdcListItem) []string {
	labels := make([]string, 0, 12)
	labels = append(labels, uhdcRawNames(it.Format)...)
	labels = append(labels, uhdcRawNames(it.Pixel)...)
	labels = append(labels, uhdcRawNames(it.VideoCodec)...)
	labels = append(labels, uhdcRawNames(it.FrameRate)...)
	labels = append(labels, uhdcRawNames(it.VideoStandard)...)
	labels = append(labels, uhdcRawNames(it.AudioStandard)...)
	labels = append(labels, uhdcRawNames(it.Tags)...)
	return cleanSiteLabels(labels)
}

func uhdcDownloadTypeName(it uhdcListItem) string {
	names := uhdcRawNames(it.DownloadType)
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

func (a *App) fetchUhdcSearch(ctx context.Context, cfg sites.SiteConfig, keywords []string, page int) ([]map[string]any, *bool, error) {
	return a.fetchUhdcSearchByType(ctx, cfg, keywords, page, "1", false)
}

// uhdcQuarkSiteConfig builds the virtual site used only by the detail
// resource panel so UHDC Quark cloud resources stay separate from UHDC
// magnets without registering another configurable site.
func uhdcQuarkSiteConfig() (sites.SiteConfig, bool) {
	cfg, ok := sites.Get("uhdc")
	if !ok {
		return cfg, false
	}
	cfg.SiteID = "uhdc_quark"
	cfg.DisplayName = "UHDC夸克"
	return cfg, true
}

func (a *App) handleSearchUhdcQuark(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	owner, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireSearchCapability(w, r, owner) {
		return
	}
	cfg, ok := uhdcQuarkSiteConfig()
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.sites.notConfigured", map[string]any{"id": "uhdc"}))
		return
	}
	q := r.URL.Query()
	keyword := strings.TrimSpace(q.Get("keyword"))
	also := alsoKeywordsOf(keyword, q["also_keywords"])
	started := time.Now()
	items := []map[string]any{}
	hasMore := false
	var searchErr error
	if keyword != "" {
		terms := append([]string{keyword}, also...)
		var more *bool
		items, more, searchErr = a.fetchUhdcPanSearch(ctx, cfg, terms, 1)
		if searchErr == nil && len(items) == 0 {
			if fallback := siteSearchFallbackKeywords(terms); len(fallback) > 0 {
				if moreItems, moreMore, fallbackErr := a.fetchUhdcPanSearch(ctx, cfg, fallback, 1); fallbackErr == nil {
					items, more = moreItems, moreMore
				}
			}
		}
		if more != nil {
			hasMore = *more
		}
	}
	data := map[string]any{
		"site_id": cfg.SiteID, "site_name": cfg.DisplayName,
		"items": items, "has_more": hasMore,
		"elapsed_ms": time.Since(started).Milliseconds(), "error": nil,
	}
	if searchErr != nil {
		data["items"] = []map[string]any{}
		data["error"] = searchErr.Error()
	}
	writeOK(w, data, "")
}

func (a *App) fetchUhdcPanSearch(ctx context.Context, cfg sites.SiteConfig, keywords []string, page int) ([]map[string]any, *bool, error) {
	return a.fetchUhdcSearchByType(ctx, cfg, keywords, page, "4", true)
}

func (a *App) fetchUhdcSearchByType(ctx context.Context, cfg sites.SiteConfig, keywords []string, page int, downType string, quarkOnly bool) ([]map[string]any, *bool, error) {
	if page < 1 {
		page = 1
	}
	webBase := strings.TrimRight(cfg.WebBaseURL, "/")
	if webBase == "" {
		webBase = strings.TrimRight(cfg.BaseURL, "/")
	}
	terms := make([]string, 0, len(keywords))
	for _, keyword := range keywords {
		if keyword = strings.TrimSpace(keyword); keyword != "" {
			terms = append(terms, keyword)
		}
	}
	type keywordResult struct {
		data uhdcListData
		err  error
	}
	results := make([]keywordResult, len(terms))
	var wg sync.WaitGroup
	for i, keyword := range terms {
		wg.Add(1)
		go func(idx int, kw string) {
			defer wg.Done()
			raw, err := a.uhdcAPIGet(ctx, cfg, "/api/v1/lists", map[string]string{
				"type_id":   "0",
				"page":      strconv.Itoa(page),
				"pageSize":  strconv.Itoa(uhdcPageSize),
				"name":      kw,
				"down_type": downType,
			})
			if err != nil {
				results[idx].err = err
				return
			}
			var data uhdcListData
			if err := json.Unmarshal(raw, &data); err != nil {
				results[idx].err = fmt.Errorf("uhdc: invalid list response")
				return
			}
			results[idx].data = data
		}(i, keyword)
	}
	wg.Wait()

	items := []map[string]any{}
	seen := map[string]bool{}
	hasMore := false
	anyOK := false
	lastErr := ""
	for _, result := range results {
		if result.err != nil {
			if lastErr == "" {
				lastErr = result.err.Error()
			}
			continue
		}
		data := result.data
		anyOK = true
		if data.PageInfo.TotalPage > page {
			hasMore = true
		}
		for _, it := range data.Items {
			// down_cond == 0 marks resources that can be downloaded without
			// login, VIP or coins; only those are exposed.
			if it.DownCond != 0 {
				continue
			}
			switch downType {
			case "1":
				if it.DownType != 0 && it.DownType != 1 {
					continue
				}
			case "4":
				if it.DownType != 0 && it.DownType != 4 {
					continue
				}
				if quarkOnly && !strings.Contains(uhdcDownloadTypeName(it), "夸克") {
					continue
				}
			}
			id := strings.TrimSpace(it.ID)
			if id == "" && it.IndexID > 0 {
				id = strconv.FormatInt(it.IndexID, 10)
			}
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			title := stripHTMLTight(it.Name)
			size := strings.TrimSpace(it.FileSize)
			detailURL := webBase + "/resource/detail?id=" + url.QueryEscape(id)
			var poster any
			if img := strings.TrimSpace(it.Img); img != "" {
				poster = img
			}
			var uploadTime any
			if ts := strings.TrimSpace(it.CreatedAt); ts != "" {
				if _, err := time.Parse("2006-01-02 15:04", ts); err == nil {
					uploadTime = ts
				}
			}
			var downloadURL any = detailURL
			if quarkOnly {
				// UHDC 网盘资源不能交给下载器；链接需要登录 UHDC 后按需解析。
				downloadURL = nil
			}
			items = append(items, map[string]any{
				"torrent_id": id, "title": title, "subtitle": "",
				"category": nil, "site_category_id": nil, "site_category_name": nil,
				"size": size, "size_bytes": parseSizeText(size),
				"seeders": int64(0), "leechers": int64(0), "snatched": int64(0),
				"upload_time": uploadTime, "uploader": "", "poster_url": poster, "image_urls": []string{},
				"free": false, "free_deadline": nil, "download_volume_factor": 1.0, "upload_volume_factor": 1.0,
				"hit_and_run": nil, "detail_url": detailURL, "download_url": downloadURL,
				"site_id": cfg.SiteID, "site_name": cfg.DisplayName, "attrs": siteSearchAttrs(uhdcItemLabels(it)),
			})
			if len(items) >= uhdcMaxItems {
				break
			}
		}
		if len(items) >= uhdcMaxItems {
			break
		}
	}
	if !anyOK {
		if lastErr == "" {
			lastErr = "site request failed"
		}
		return nil, nil, fmt.Errorf("%s", lastErr)
	}
	return items, &hasMore, nil
}

func (a *App) uhdcDownloadInfo(ctx context.Context, cfg sites.SiteConfig, pageURL string) (*uhdcDownloadData, error) {
	id := ""
	if u, err := url.Parse(pageURL); err == nil {
		id = strings.TrimSpace(u.Query().Get("id"))
	}
	if id == "" {
		return nil, fmt.Errorf("uhdc: missing resource id")
	}
	raw, err := a.uhdcAPIGet(ctx, cfg, "/api/v1/download", map[string]string{"id": id})
	if err != nil {
		return nil, err
	}
	var data uhdcDownloadData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("uhdc: invalid download response")
	}
	if data.BtnType != 0 {
		msg := strings.TrimSpace(data.DownMsg)
		if msg == "" {
			msg = "resource requires login, VIP or coins"
		}
		return nil, fmt.Errorf("%s", msg)
	}
	return &data, nil
}

func (a *App) resolveUhdcMagnet(ctx context.Context, cfg sites.SiteConfig, pageURL string) (string, error) {
	data, err := a.uhdcDownloadInfo(ctx, cfg, pageURL)
	if err != nil {
		return "", err
	}
	link := strings.TrimSpace(data.DownLink)
	if !strings.HasPrefix(strings.ToLower(link), "magnet:") {
		if msg := strings.TrimSpace(data.DownMsg); msg != "" {
			return "", fmt.Errorf("%s", msg)
		}
		return "", fmt.Errorf("uhdc: magnet not found")
	}
	return link, nil
}

// resolveUhdcLink resolves any download link (magnet or cloud-drive share)
// together with the optional extraction code.
func (a *App) resolveUhdcLink(ctx context.Context, cfg sites.SiteConfig, pageURL string) (string, string, error) {
	data, err := a.uhdcDownloadInfo(ctx, cfg, pageURL)
	if err != nil {
		return "", "", err
	}
	link := strings.TrimSpace(data.DownLink)
	lower := strings.ToLower(link)
	if !strings.HasPrefix(lower, "magnet:") && !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		if msg := strings.TrimSpace(data.DownMsg); msg != "" {
			return "", "", fmt.Errorf("%s", msg)
		}
		return "", "", fmt.Errorf("uhdc: download link not found")
	}
	return link, strings.TrimSpace(data.DownExtra), nil
}
