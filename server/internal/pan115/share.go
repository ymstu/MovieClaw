package pan115

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// ShareEntry is one file or directory in a 115 share snapshot.
type ShareEntry struct {
	ID       string `json:"id"`
	ParentID string `json:"parent_id"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	IsDir    bool   `json:"is_dir"`
	Sha1     string `json:"sha1,omitempty"`
}

// ShareListing is the flattened recursive share snapshot.
type ShareListing struct {
	Title string       `json:"title"`
	Files []ShareEntry `json:"files"`
}

// ParseShareURL accepts a 115 share link or a bare share code and returns the
// share code and receive/password code.
func ParseShareURL(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", fmt.Errorf("empty share link")
	}
	// A bare code (no URL/punctuation) is accepted directly.
	if !strings.ContainsAny(raw, "/?&#:") {
		return raw, "", nil
	}
	code := ""
	for _, marker := range []string{"/s/", "share_code=", "/share/"} {
		if pos := strings.Index(raw, marker); pos >= 0 {
			rest := raw[pos+len(marker):]
			if end := strings.IndexAny(rest, "?&#/"); end >= 0 {
				rest = rest[:end]
			}
			rest = strings.TrimSpace(rest)
			if rest != "" {
				code = rest
				break
			}
		}
	}
	if code == "" {
		return "", "", fmt.Errorf("cannot parse share code from %q", raw)
	}
	receive := ""
	if hash := strings.Index(raw, "#"); hash >= 0 {
		receive = strings.TrimSpace(raw[hash+1:])
		if end := strings.IndexAny(receive, "?&#"); end >= 0 {
			receive = receive[:end]
		}
	}
	if receive == "" {
		for _, marker := range []string{"password=", "pwd=", "receive_code=", "code="} {
			if pos := strings.Index(raw, marker); pos >= 0 {
				rest := raw[pos+len(marker):]
				if end := strings.IndexAny(rest, "&#"); end >= 0 {
					rest = rest[:end]
				}
				receive = strings.TrimSpace(rest)
				if receive != "" {
					break
				}
			}
		}
	}
	return code, receive, nil
}

// ListShare fetches the complete recursive snapshot of a share. The first page
// also validates whether the share is still alive.
func (c *Client) ListShare(ctx context.Context, cookie, userAgent, shareCode, receiveCode string) (*ShareListing, error) {
	normalized, err := ParseCookie(cookie)
	if err != nil {
		return nil, &Error{Kind: KindAuth, Message: "115 Cookie 无效"}
	}
	listing := &ShareListing{Files: []ShareEntry{}}
	seenDirs := map[string]bool{}
	if err := c.listShareDir(ctx, normalized, userAgent, shareCode, receiveCode, "0", "", 0, listing, seenDirs); err != nil {
		return nil, err
	}
	return listing, nil
}

func (c *Client) listShareDir(ctx context.Context, cookie, ua, shareCode, receiveCode, dirID, prefix string, depth int, out *ShareListing, seen map[string]bool) error {
	if depth > 8 || len(out.Files) > 5000 {
		return nil
	}
	offset := 0
	const limit = 100
	for page := 0; page < 50; page++ {
		entries, total, err := c.shareSnapPage(ctx, cookie, ua, shareCode, receiveCode, dirID, offset, limit, out)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			entry.Path = entry.Name
			if prefix != "" {
				entry.Path = prefix + "/" + entry.Name
			}
			if entry.IsDir {
				if entry.ID == "" || seen[entry.ID] {
					continue
				}
				seen[entry.ID] = true
				out.Files = append(out.Files, entry)
				if err := c.listShareDir(ctx, cookie, ua, shareCode, receiveCode, entry.ID, entry.Path, depth+1, out, seen); err != nil {
					return err
				}
				continue
			}
			if entry.ID == "" {
				continue
			}
			out.Files = append(out.Files, entry)
			if len(out.Files) >= 5000 {
				return nil
			}
		}
		offset += len(entries)
		if len(entries) == 0 || offset >= total {
			return nil
		}
	}
	return nil
}

type flexString string

func (s *flexString) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*s = ""
		return nil
	}
	var str string
	if err := json.Unmarshal(b, &str); err == nil {
		*s = flexString(str)
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(b, &num); err == nil {
		*s = flexString(num.String())
		return nil
	}
	return fmt.Errorf("pan115: cannot decode %s as string", string(b))
}

type flexInt int

func (i *flexInt) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*i = 0
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(b, &num); err == nil {
		if n, err := num.Int64(); err == nil {
			*i = flexInt(n)
			return nil
		}
	}
	var str string
	if err := json.Unmarshal(b, &str); err == nil {
		var n int
		if _, err := fmt.Sscan(strings.TrimSpace(str), &n); err == nil {
			*i = flexInt(n)
			return nil
		}
	}
	return fmt.Errorf("pan115: cannot decode %s as int", string(b))
}

type snapItem struct {
	FileID   flexString `json:"fid"`
	DirID    flexString `json:"cid"`
	ParentID flexString `json:"pid"`
	Name     string     `json:"n"`
	Size     any        `json:"s"`
	IsFile   *flexInt   `json:"fc"`
	Sha1     string     `json:"sha"`
}

func (c *Client) shareSnapPage(ctx context.Context, cookie, ua, shareCode, receiveCode, dirID string, offset, limit int, listing *ShareListing) ([]ShareEntry, int, error) {
	q := url.Values{}
	q.Set("share_code", shareCode)
	q.Set("receive_code", receiveCode)
	q.Set("cid", dirID)
	q.Set("offset", fmt.Sprintf("%d", offset))
	q.Set("limit", fmt.Sprintf("%d", limit))
	q.Set("asc", "1")
	q.Set("format", "json")
	target := c.cfg.WebAPIBase + "/share/snap?" + q.Encode()
	body, err := c.withAccount(ctx, cookie, func() ([]byte, error) {
		return c.do(ctx, http.MethodGet, target, cookie, ua, nil, "")
	})
	if err != nil {
		return nil, 0, err
	}
	env, err := parseEnvelope(body)
	if err != nil {
		c.markError(cookie, err)
		return nil, 0, err
	}
	var data struct {
		ShareState any `json:"share_state"`
		ShareInfo  struct {
			Title        string `json:"share_title"`
			ShareState   any    `json:"share_state"`
			ForbidReason string `json:"forbid_reason"`
		} `json:"shareinfo"`
		Count int        `json:"count"`
		List  []snapItem `json:"list"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return nil, 0, &Error{Kind: KindParse, Message: "115 分享目录返回格式异常"}
	}
	// 115 uses 0 for a freshly created/normal share and 1 for an older normal
	// share; both remain playable. Canceled/expired/violation states are 4/7/6.
	if !shareStateUsable(data.ShareState) || !shareStateUsable(data.ShareInfo.ShareState) {
		reason := data.ShareInfo.ForbidReason
		if reason == "" {
			reason = "分享链接已失效"
		}
		return nil, 0, &Error{Kind: KindShareInvalid, Message: reason}
	}
	if listing != nil && listing.Title == "" && strings.TrimSpace(data.ShareInfo.Title) != "" {
		listing.Title = strings.TrimSpace(data.ShareInfo.Title)
	}
	out := make([]ShareEntry, 0, len(data.List))
	for _, item := range data.List {
		entry := ShareEntry{
			ID:       string(item.FileID),
			ParentID: string(item.ParentID),
			Name:     item.Name,
			Size:     anyInt64(item.Size),
			Sha1:     item.Sha1,
		}
		if item.IsFile != nil {
			entry.IsDir = *item.IsFile == 0
		} else {
			entry.IsDir = item.FileID == "" && item.DirID != ""
		}
		if entry.IsDir {
			entry.ID = string(item.DirID)
			if entry.ID == "" {
				entry.ID = string(item.FileID)
			}
		}
		if entry.ID == "" {
			continue
		}
		out = append(out, entry)
	}
	return out, data.Count, nil
}

// GetShareDownloadURL returns a 115 CDN direct link bound to userAgent. Links
// are cached by (share, file, UA) and concurrent requests for the same key are
// serialized by the per-account limiter.
func (c *Client) GetShareDownloadURL(ctx context.Context, cookie, userAgent, shareCode, receiveCode, fileID string) (string, error) {
	return c.getShareDownloadURL(ctx, cookie, userAgent, shareCode, receiveCode, fileID, false)
}

// RefreshShareDownloadURL bypasses the cache and fetches a fresh direct link.
func (c *Client) RefreshShareDownloadURL(ctx context.Context, cookie, userAgent, shareCode, receiveCode, fileID string) (string, error) {
	return c.getShareDownloadURL(ctx, cookie, userAgent, shareCode, receiveCode, fileID, true)
}

func (c *Client) getShareDownloadURL(ctx context.Context, cookie, userAgent, shareCode, receiveCode, fileID string, refresh bool) (string, error) {
	normalized, err := ParseCookie(cookie)
	if err != nil {
		return "", &Error{Kind: KindAuth, Message: "115 Cookie 无效"}
	}
	if userAgent == "" {
		userAgent = DefaultUA
	}
	key := linkCacheKey(shareCode, receiveCode, fileID, userAgent)
	if refresh {
		c.InvalidateLink(shareCode, receiveCode, fileID, userAgent)
	}
	if !refresh {
		if url := c.cachedLink(key); url != "" {
			return url, nil
		}
	}
	var result string
	_, err = c.withAccount(ctx, normalized, func() ([]byte, error) {
		if !refresh {
			if url := c.cachedLink(key); url != "" {
				result = url
				return nil, nil
			}
		}
		url, err := c.fetchShareDownloadURL(ctx, normalized, userAgent, shareCode, receiveCode, fileID)
		if err != nil {
			return nil, err
		}
		result = url
		return nil, nil
	})
	if err != nil {
		return "", err
	}
	c.storeLink(key, result)
	return result, nil
}

func linkCacheKey(shareCode, receiveCode, fileID, ua string) string {
	sum := sha256.Sum256([]byte(shareCode + "\x00" + receiveCode + "\x00" + fileID + "\x00" + ua))
	return hex.EncodeToString(sum[:])
}

func (c *Client) cachedLink(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.cache[key]
	if !ok || time.Now().After(item.expiresAt) {
		if ok {
			delete(c.cache, key)
		}
		return ""
	}
	return item.url
}

func (c *Client) storeLink(key, link string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cache) > 2000 {
		now := time.Now()
		for k, v := range c.cache {
			if now.After(v.expiresAt) {
				delete(c.cache, k)
			}
		}
	}
	c.cache[key] = cachedLink{url: link, expiresAt: time.Now().Add(c.cfg.LinkTTL)}
}

// InvalidateLink drops a cached link (used when playback reports a failure).
func (c *Client) InvalidateLink(shareCode, receiveCode, fileID, userAgent string) {
	if userAgent == "" {
		userAgent = DefaultUA
	}
	key := linkCacheKey(shareCode, receiveCode, fileID, userAgent)
	c.mu.Lock()
	delete(c.cache, key)
	c.mu.Unlock()
}

func (c *Client) fetchShareDownloadURL(ctx context.Context, cookie, ua, shareCode, receiveCode, fileID string) (string, error) {
	if ua == "" {
		ua = DefaultUA
	}
	q := url.Values{}
	q.Set("file_id", fileID)
	q.Set("share_code", shareCode)
	if receiveCode != "" {
		q.Set("receive_code", receiveCode)
	}
	q.Set("dl", "1")
	// The desktop app endpoint returns a direct link without receiving the
	// shared file into 最近接收. The browser /app/share/downurl endpoint does
	// receive a copy, so it must not be used for playback.
	target := c.cfg.ProAPIBase + "/os_windows/2.0/share/downurl?" + q.Encode()
	body, err := c.do(ctx, http.MethodGet, target, cookie, ua, nil, "")
	if err != nil {
		return "", err
	}
	env, err := parseEnvelope(body)
	if err != nil {
		return "", err
	}
	var raw any
	if err := json.Unmarshal(env.Data, &raw); err != nil {
		return "", &Error{Kind: KindParse, Message: "115 直链响应格式异常"}
	}
	link := extractDownloadURL(raw, fileID)
	if link == "" {
		return "", &Error{Kind: KindParse, Message: "115 直链响应缺少下载地址"}
	}
	return link, nil
}

func extractDownloadURL(raw any, fileID string) string {
	if m, ok := raw.(map[string]any); ok {
		if child, ok := m[fileID]; ok {
			if u := extractDownloadURL(child, ""); u != "" {
				return u
			}
		}
		if u, ok := m["url"].(string); ok && strings.HasPrefix(u, "http") {
			return u
		}
		if nested, ok := m["url"].(map[string]any); ok {
			if u, ok := nested["url"].(string); ok && strings.HasPrefix(u, "http") {
				return u
			}
		}
		for _, v := range m {
			if u := extractDownloadURL(v, ""); u != "" {
				return u
			}
		}
	}
	if arr, ok := raw.([]any); ok {
		for _, v := range arr {
			if u := extractDownloadURL(v, ""); u != "" {
				return u
			}
		}
	}
	if s, ok := raw.(string); ok && strings.HasPrefix(s, "http") {
		return s
	}
	return ""
}

func shareStateUsable(v any) bool {
	state := strings.ToLower(strings.TrimSpace(anyString(v)))
	return state == "" || state == "0" || state == "1" || state == "true"
}

func anyString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return fmt.Sprintf("%.0f", x)
	case json.Number:
		return x.String()
	}
	return ""
}

func anyInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		var n int64
		_, _ = fmt.Sscan(strings.TrimSpace(x), &n)
		return n
	}
	return 0
}

func cleanSharePath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = path.Clean("/" + p)
	return strings.TrimPrefix(p, "/")
}
