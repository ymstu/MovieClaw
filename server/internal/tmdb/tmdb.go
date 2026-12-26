// Package tmdb implements the TMDB v3 client used by library scraping.
package tmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	DefaultAPIBaseURL   = "https://api.themoviedb.org/3"
	DefaultImageBaseURL = "https://image.tmdb.org/t/p"
	requestsPerSecond   = 20
	maxAttempts         = 3
)

var (
	ErrNotConfigured = errors.New("tmdb api key not configured")
	ErrAuth          = errors.New("tmdb api key rejected")
	ErrNotFound      = errors.New("tmdb resource not found")
	ErrNetwork       = errors.New("tmdb network error")
)

// Error carries a machine kind while keeping user-facing Chinese text.
type Error struct {
	Kind    string
	Status  int
	Message string
	Err     error
}

func (e *Error) Error() string { return e.Message }
func (e *Error) Unwrap() error { return e.Err }

// Configured reports whether an API key is currently configured.
func Configured() bool { return strings.TrimSpace(os.Getenv("TMDB_API_KEY")) != "" }

// APIKey returns the configured TMDB key.
func APIKey() string { return strings.TrimSpace(os.Getenv("TMDB_API_KEY")) }

// NormalizeBaseURL mirrors Python normalize_tmdb_base_url: trim, strip trailing
// slash, and append the documented suffix only when no path was supplied.
func NormalizeBaseURL(value, suffix string) string {
	v := strings.TrimSpace(value)
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return v
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if u.Path == "" {
		u.Path = suffix
	}
	return u.String()
}

// APIBaseURL resolves TMDB_API_BASE_URL at call time.
func APIBaseURL() string {
	if v := strings.TrimSpace(os.Getenv("TMDB_API_BASE_URL")); v != "" {
		return NormalizeBaseURL(v, "/3")
	}
	return DefaultAPIBaseURL
}

// ImageBaseURL resolves TMDB_IMAGE_BASE_URL at call time.
func ImageBaseURL() string {
	if v := strings.TrimSpace(os.Getenv("TMDB_IMAGE_BASE_URL")); v != "" {
		return NormalizeBaseURL(v, "/t/p")
	}
	return DefaultImageBaseURL
}

// Client is a minimal TMDB client with rate limiting and transient retries.
type Client struct {
	HTTP *http.Client
	// BaseURL / ImageBaseURL 为空时回落到环境变量与默认地址（tmdb.New 的既有口径）。
	// 搜索等需要遵循「设置 → 网络」里镜像覆盖与出口代理的调用方，通过显式字段传入。
	BaseURL      string
	ImageBaseURL string
	mu           sync.Mutex
	next         time.Time
}

// New creates a client with a 15s timeout.
func New() *Client {
	return &Client{HTTP: &http.Client{Timeout: 15 * time.Second}}
}

func (c *Client) apiBaseURL() string {
	if v := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"); v != "" {
		return v
	}
	return APIBaseURL()
}

func (c *Client) imageBaseURL() string {
	if v := strings.TrimRight(strings.TrimSpace(c.ImageBaseURL), "/"); v != "" {
		return v
	}
	return ImageBaseURL()
}

func (c *Client) wait(ctx context.Context) error {
	interval := time.Second / requestsPerSecond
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

func (c *Client) do(ctx context.Context, urlStr string, auth bool) ([]byte, error) {
	key := APIKey()
	if auth && key == "" {
		return nil, &Error{Kind: "not_configured", Message: "尚未配置 TMDB API Key", Err: ErrNotConfigured}
	}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(200<<uint(attempt-1)) * time.Millisecond
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
		}
		if err := c.wait(ctx); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
		if err != nil {
			return nil, &Error{Kind: "network", Message: "TMDB 请求地址无效", Err: err}
		}
		req.Header.Set("Accept", "application/json, image/*")
		if auth && strings.HasPrefix(key, "eyJ") {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			continue // transient network error
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, &Error{Kind: "not_found", Status: 404, Message: "TMDB 未找到该资源", Err: ErrNotFound}
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, &Error{Kind: "auth", Status: resp.StatusCode, Message: "TMDB API Key 无效或被拒绝", Err: ErrAuth}
		}
		if resp.StatusCode >= 400 {
			return nil, &Error{Kind: "http", Status: resp.StatusCode, Message: fmt.Sprintf("TMDB 服务返回异常状态码 %d", resp.StatusCode)}
		}
		return body, nil
	}
	return nil, &Error{Kind: "network", Message: "无法连通 TMDB，请检查网络或代理设置", Err: fmt.Errorf("%w: %v", ErrNetwork, lastErr)}
}

// GetJSON decodes a JSON object response.
func (c *Client) GetJSON(ctx context.Context, path string, params map[string]string) (map[string]any, error) {
	body, err := c.getRaw(ctx, path, params)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, &Error{Kind: "decode", Message: "TMDB 响应解析失败", Err: err}
	}
	return out, nil
}

// GetList decodes a JSON array response.
func (c *Client) GetList(ctx context.Context, path string, params map[string]string) ([]map[string]any, error) {
	body, err := c.getRaw(ctx, path, params)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, &Error{Kind: "decode", Message: "TMDB 响应解析失败", Err: err}
	}
	return out, nil
}

func (c *Client) getRaw(ctx context.Context, path string, params map[string]string) ([]byte, error) {
	key := APIKey()
	if key == "" {
		return nil, &Error{Kind: "not_configured", Message: "尚未配置 TMDB API Key", Err: ErrNotConfigured}
	}
	q := url.Values{}
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	if !strings.HasPrefix(key, "eyJ") {
		q.Set("api_key", key)
	}
	u := c.apiBaseURL() + "/" + strings.TrimLeft(path, "/")
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	return c.do(ctx, u, true)
}

// Download fetches raw image bytes from a full URL (or TMDB relative path when
// size is non-empty). Transient network failures are retried.
func (c *Client) Download(ctx context.Context, fullURL string) ([]byte, error) {
	return c.do(ctx, fullURL, false)
}

// DownloadImage downloads a TMDB image path at the given size.
func (c *Client) DownloadImage(ctx context.Context, size, path string) ([]byte, error) {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return c.Download(ctx, path)
	}
	return c.Download(ctx, c.ImageURL(size, path))
}

// ImageURL builds a TMDB image URL using this client's image base URL.
func (c *Client) ImageURL(size, path string) string {
	return imageURLWithBase(c.imageBaseURL(), size, path)
}

// ImageURL builds a TMDB image URL using the environment/default image base URL.
func ImageURL(size, path string) string {
	return imageURLWithBase(ImageBaseURL(), size, path)
}

func imageURLWithBase(base, size, path string) string {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	base = strings.TrimRight(base, "/")
	if size == "" {
		return base + "/" + strings.TrimLeft(path, "/")
	}
	return base + "/" + size + "/" + strings.TrimLeft(path, "/")
}

// RemoteImageURL builds a preview URL the same way Python does.
func RemoteImageURL(base, size, path string) string {
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	return strings.TrimRight(base, "/") + "/" + size + "/" + strings.TrimLeft(path, "/")
}

// IsAbsoluteImage reports whether a path is a full http(s) URL.
func IsAbsoluteImage(path string) bool {
	return strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://")
}
