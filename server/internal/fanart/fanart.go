// Package fanart implements the Fanart.tv v3 client used as a supplementary
// image source, normalizing responses into the same shape as TMDB images so the
// picker can rank both sources with one rule set (docs/design/image-sources.md).
package fanart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultAPIBaseURL = "https://webservice.fanart.tv/v3"
	AssetPrefix       = "https://assets.fanart.tv/"
	// probeMovieID is The Fight Club: always present, never delisted.
	probeMovieID = 550

	posterWidth     = 1000
	posterHeight    = 1426
	backgroundWidth = 1920
	background4K    = 3840
	backgroundH     = 1080
	background4KH   = 2160
	hdLogoWidth     = 800
	hdLogoHeight    = 310
	sdLogoWidth     = 400
	sdLogoHeight    = 155
)

var (
	// ErrAuth means the API key was rejected (HTTP 401).
	ErrAuth = errors.New("fanart api key rejected")
	// ErrNetwork means Fanart.tv is unreachable.
	ErrNetwork = errors.New("fanart network error")
)

// Error carries a user-facing Chinese message.
type Error struct {
	Kind    string
	Message string
	Err     error
}

func (e *Error) Error() string { return e.Message }
func (e *Error) Unwrap() error { return e.Err }

// Images is one item's Fanart artwork, normalized to TMDB image shape.
type Images struct {
	Posters       []map[string]any
	Backdrops     []map[string]any
	Logos         []map[string]any
	SeasonPosters map[int][]map[string]any
}

// IsEmpty reports whether the item has no artwork at all.
func (i *Images) IsEmpty() bool {
	return i == nil || (len(i.Posters) == 0 && len(i.Backdrops) == 0 && len(i.Logos) == 0 && len(i.SeasonPosters) == 0)
}

// PreviewURL maps an original asset URL to the official thumbnail URL.
func PreviewURL(url string) string {
	return strings.Replace(url, "/fanart/", "/preview/", 1)
}

// IsAsset reports whether the path is on the Fanart image host (the artwork
// selection endpoint only accepts absolute URLs from there).
func IsAsset(path string) bool {
	return strings.HasPrefix(path, AssetPrefix)
}

// Client is a Fanart.tv v3 client: one request per item, short timeout, no
// retries (Fanart is supplementary; a slow source must not stall a whole
// library refresh).
type Client struct {
	BaseURL string
	HTTP    *http.Client
	APIKey  string

	mu   sync.Mutex
	next time.Time
}

// New creates a client with a 8s timeout.
func New(apiKey string) *Client {
	base := strings.TrimSpace(os.Getenv("FANART_API_BASE_URL"))
	if base == "" {
		base = DefaultAPIBaseURL
	}
	return &Client{
		BaseURL: strings.TrimRight(base, "/"),
		HTTP:    &http.Client{Timeout: 8 * time.Second},
		APIKey:  strings.TrimSpace(apiKey),
	}
}

// Configured reports whether a key is present.
func (c *Client) Configured() bool { return c != nil && c.APIKey != "" }

func (c *Client) wait(ctx context.Context) error {
	const interval = time.Second / 5
	c.mu.Lock()
	now := time.Now()
	if c.next.After(now) {
		d := c.next.Sub(now)
		c.next = c.next.Add(interval)
		c.mu.Unlock()
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
		return nil
	}
	c.next = now.Add(interval)
	c.mu.Unlock()
	return nil
}

func (c *Client) get(ctx context.Context, path string) (map[string]any, error) {
	if err := c.wait(ctx); err != nil {
		return nil, err
	}
	url := c.BaseURL + "/" + strings.TrimLeft(path, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, &Error{Kind: "network", Message: "Fanart.tv 请求地址无效", Err: err}
	}
	req.Header.Set("Accept", "application/json")
	// The key travels in a header, never a query parameter: request logs print
	// full URLs, which would put the credential in plain text.
	req.Header.Set("api-key", c.APIKey)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, &Error{Kind: "network", Message: "无法连通 Fanart.tv（webservice.fanart.tv）", Err: fmt.Errorf("%w: %v", ErrNetwork, err)}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, &Error{Kind: "auth", Message: "Fanart.tv API Key 无效或已被撤销", Err: ErrAuth}
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode >= 400 {
		return nil, &Error{Kind: "http", Message: fmt.Sprintf("Fanart.tv 返回异常状态码 %d", resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, &Error{Kind: "network", Message: "Fanart.tv 响应读取失败", Err: err}
	}
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, &Error{Kind: "decode", Message: "Fanart.tv 返回的数据无法解析", Err: err}
	}
	if strings.EqualFold(asString(data["status"]), "error") {
		return nil, nil
	}
	return data, nil
}

// MovieImages returns a movie's artwork; nil when Fanart has no entry.
func (c *Client) MovieImages(ctx context.Context, tmdbID int64) (*Images, error) {
	data, err := c.get(ctx, "movies/"+strconv.FormatInt(tmdbID, 10))
	if err != nil || data == nil {
		return nil, err
	}
	return parseMovie(data), nil
}

// TVImages returns a show's artwork by TVDB id; nil when absent.
func (c *Client) TVImages(ctx context.Context, tvdbID int64) (*Images, error) {
	data, err := c.get(ctx, "tv/"+strconv.FormatInt(tvdbID, 10))
	if err != nil || data == nil {
		return nil, err
	}
	return parseTV(data), nil
}

// Verify checks the key against a movie that always has artwork.
func (c *Client) Verify(ctx context.Context) error {
	_, err := c.get(ctx, "movies/"+strconv.Itoa(probeMovieID))
	return err
}

func asString(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func asFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f
	}
	return 0
}

// language maps Fanart's three spellings of "no language" to nil.
func language(raw any) any {
	value := strings.ToLower(strings.TrimSpace(asString(raw)))
	switch value {
	case "", "00", "xx":
		return nil
	}
	return value
}

func image(entry map[string]any, width, height int) map[string]any {
	url := asString(entry["url"])
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		return nil
	}
	// Older Fanart URLs are plain http; the asset host is https-only now.
	if strings.HasPrefix(url, "http://") {
		url = "https://" + strings.TrimPrefix(url, "http://")
	}
	likes := 0
	if raw, ok := entry["likes"]; ok {
		likes = int(asFloat(raw))
	}
	return map[string]any{
		"file_path": url, "iso_639_1": language(entry["lang"]),
		"width": width, "height": height, "likes": likes, "source": "fanart",
	}
}

func collect(data map[string]any, key string, width, height int) []map[string]any {
	raw, _ := data[key].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if img := image(entry, width, height); img != nil {
			out = append(out, img)
		}
	}
	return out
}

// logos keeps every HD logo and fills in SD logos only for languages HD lacks:
// dropping SD wholesale would discard a Chinese logo that only exists in SD.
func logos(data map[string]any, hdKey, sdKey string) []map[string]any {
	hd := collect(data, hdKey, hdLogoWidth, hdLogoHeight)
	seen := map[any]bool{}
	for _, logo := range hd {
		seen[logo["iso_639_1"]] = true
	}
	out := hd
	for _, logo := range collect(data, sdKey, sdLogoWidth, sdLogoHeight) {
		if seen[logo["iso_639_1"]] {
			continue
		}
		out = append(out, logo)
	}
	return out
}

func parseMovie(data map[string]any) *Images {
	backdrops := collect(data, "movie4kbackground", background4K, background4KH)
	backdrops = append(backdrops, collect(data, "moviebackground", backgroundWidth, backgroundH)...)
	return &Images{
		Posters:   collect(data, "movieposter", posterWidth, posterHeight),
		Backdrops: backdrops,
		Logos:     logos(data, "hdmovielogo", "movielogo"),
	}
}

func parseTV(data map[string]any) *Images {
	backdrops := collect(data, "show4kbackground", background4K, background4KH)
	backdrops = append(backdrops, collect(data, "showbackground", backgroundWidth, backgroundH)...)
	seasons := map[int][]map[string]any{}
	raw, _ := data["seasonposter"].([]any)
	for _, item := range raw {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		season := asString(entry["season"])
		number, err := strconv.Atoi(season)
		if err != nil {
			continue // "all" and other generic season art is dropped
		}
		if img := image(entry, posterWidth, posterHeight); img != nil {
			seasons[number] = append(seasons[number], img)
		}
	}
	return &Images{
		Posters:       collect(data, "tvposter", posterWidth, posterHeight),
		Backdrops:     backdrops,
		Logos:         logos(data, "hdtvlogo", "clearlogo"),
		SeasonPosters: seasons,
	}
}
