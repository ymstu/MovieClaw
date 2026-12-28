// Package nanshare is a small adapter for the NanShare backend API. It only
// covers the read-only Re0 resource search flow: login, account resolution and
// search. No unlock, transfer or save operations are performed here.
package nanshare

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const maxResponseBytes = 8 << 20

// Config is the runtime configuration read from the nanshare-re0 built-in
// plugin settings.
type Config struct {
	BaseURL     string
	Username    string
	Password    string
	AccountName string
	Timeout     time.Duration
}

// Client talks to one NanShare instance. Tokens are cached in memory and
// shared across client instances with the same base URL and credentials.
type Client struct {
	cfg        Config
	httpClient *http.Client
}

// SearchResult is the normalized Re0 search response.
type SearchResult struct {
	AccountName string        `json:"account_name"`
	Resources   []Re0Resource `json:"resources"`
}

// Re0Resource keeps the fields MovieClaw displays. Flexible fields stay as
// generic JSON values because NanShare may return a string or an array.
type Re0Resource struct {
	Key                string     `json:"key"`
	Slug               string     `json:"slug,omitempty"`
	Source             string     `json:"source,omitempty"`
	Title              string     `json:"title,omitempty"`
	Name               string     `json:"name,omitempty"`
	PanType            string     `json:"pan_type,omitempty"`
	PanLabel           string     `json:"pan_label,omitempty"`
	ShareSize          string     `json:"share_size,omitempty"`
	VideoResolution    any        `json:"video_resolution,omitempty"`
	SubtitleLanguage   any        `json:"subtitle_language,omitempty"`
	SubtitleType       any        `json:"subtitle_type,omitempty"`
	ResourceSources    any        `json:"resource_sources,omitempty"`
	UnlockPoints       any        `json:"unlock_points,omitempty"`
	IsUnlocked         bool       `json:"is_unlocked"`
	ValidateStatus     string     `json:"validate_status,omitempty"`
	ValidateMessage    string     `json:"validate_message,omitempty"`
	MediaURL           string     `json:"media_url,omitempty"`
	Publisher          string     `json:"publisher,omitempty"`
	PublishTime        string     `json:"publish_time,omitempty"`
	IsOfficial         bool       `json:"is_official,omitempty"`
	UnlockedUsersCount any        `json:"unlocked_users_count,omitempty"`
	Links              StringList `json:"links,omitempty"`
}

// StringList unmarshals flexible string/array/object link fields.
type StringList []string

func (s *StringList) UnmarshalJSON(data []byte) error {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	out := []string{}
	appendLink := func(v any) {
		switch x := v.(type) {
		case string:
			if t := strings.TrimSpace(x); t != "" {
				out = append(out, t)
			}
		case map[string]any:
			for _, key := range []string{"url", "link", "share_url", "href"} {
				if t, ok := x[key].(string); ok && strings.TrimSpace(t) != "" {
					out = append(out, strings.TrimSpace(t))
					return
				}
			}
		}
	}
	switch v := raw.(type) {
	case string:
		appendLink(v)
	case []any:
		for _, item := range v {
			appendLink(item)
		}
	case map[string]any:
		appendLink(v)
	}
	*s = out
	return nil
}

// ShareFile is one file entry returned by NanShare's share-files endpoint.
type ShareFile struct {
	ID    any            `json:"id"`
	Name  string         `json:"name"`
	Size  any            `json:"size"`
	Path  string         `json:"path"`
	Extra map[string]any `json:"extra,omitempty"`
}

// ShareFilesResult is the normalized share-files response.
type ShareFilesResult struct {
	Success bool        `json:"success"`
	Files   []ShareFile `json:"files"`
}

// ResolveShareLink asks NanShare to resolve a Re0 resource into its real
// cloud-drive share URL. It is read-only for MovieClaw's own storage.
func (c *Client) ResolveShareLink(ctx context.Context, source, panType string, links []string, slug string) (string, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		source = "hdhive"
	}
	panType = strings.TrimSpace(panType)
	if panType == "" {
		panType = "quark"
	}
	if len(links) == 0 && strings.TrimSpace(slug) == "" {
		return "", errors.New("nanshare: slug or links is required")
	}
	cleanLinks := make([]string, 0, len(links))
	for _, link := range links {
		if t := strings.TrimSpace(link); t != "" {
			cleanLinks = append(cleanLinks, t)
		}
	}
	payload, _ := json.Marshal(map[string]any{
		"source":   source,
		"pan_type": panType,
		"links":    cleanLinks,
		"link":     "",
		"slug":     strings.TrimSpace(slug),
	})
	status, body, err := c.authorized(ctx, http.MethodPost, "/api/discover/resource/resolve-link", payload)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("nanshare: resolve-link failed (HTTP %d)", status)
	}
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", errors.New("nanshare: invalid resolve-link response")
	}
	shareURL := findStringKey(doc, "share_url", 0)
	if shareURL == "" {
		shareURL = findStringKey(doc, "url", 0)
	}
	if shareURL == "" {
		return "", errors.New("nanshare: resolve-link response has no share_url")
	}
	return shareURL, nil
}

// ShareFiles calls NanShare's share-files endpoint, which unlocks the resource
// when needed and returns the parsed file list.
func (c *Client) ShareFiles(ctx context.Context, source, panType string, links []string, slug string) (*ShareFilesResult, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		source = "hdhive"
	}
	panType = strings.TrimSpace(panType)
	if panType == "" {
		panType = "115"
	}
	payload, _ := json.Marshal(map[string]any{
		"source":   source,
		"pan_type": panType,
		"links":    links,
		"slug":     slug,
	})
	status, body, err := c.authorized(ctx, http.MethodPost, "/api/discover/resource/share-files", payload)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("nanshare: share-files failed (HTTP %d)", status)
	}
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, errors.New("nanshare: invalid share-files response")
	}
	filesRaw, ok := findFiles(doc, 0)
	if !ok {
		return nil, errors.New("nanshare: share-files response has no files")
	}
	raw, err := json.Marshal(filesRaw)
	if err != nil {
		return nil, err
	}
	files := []ShareFile{}
	if err := json.Unmarshal(raw, &files); err != nil {
		return nil, errors.New("nanshare: invalid share-files list")
	}
	if files == nil {
		files = []ShareFile{}
	}
	success := true
	if m, ok := doc.(map[string]any); ok {
		if v, ok := m["success"].(bool); ok {
			success = v
		}
		if data, ok := m["data"].(map[string]any); ok {
			if v, ok := data["success"].(bool); ok {
				success = v
			}
		}
	}
	if !success && len(files) == 0 {
		return nil, errors.New("nanshare: share-files returned success=false")
	}
	return &ShareFilesResult{Success: success, Files: files}, nil
}

func findFiles(doc any, depth int) (any, bool) {
	if depth > 5 {
		return nil, false
	}
	switch v := doc.(type) {
	case map[string]any:
		if child, ok := v["files"]; ok {
			if arr, ok := child.([]any); ok {
				return arr, true
			}
		}
		for _, key := range []string{"data", "result"} {
			if child, ok := v[key]; ok {
				if arr, ok := findFiles(child, depth+1); ok {
					return arr, true
				}
			}
		}
	case []any:
		return v, true
	}
	return nil, false
}

type tokenCache struct {
	mu     sync.Mutex
	tokens map[string]string
}

var sharedTokens = &tokenCache{tokens: map[string]string{}}

func (c *tokenCache) key(cfg Config) string {
	sum := sha256.Sum256([]byte(cfg.BaseURL + "\x00" + cfg.Username + "\x00" + cfg.Password))
	return hex.EncodeToString(sum[:])
}

func (c *tokenCache) clear(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.tokens, key)
}

// NewClient creates a client. The default timeout is 30 seconds.
func NewClient(cfg Config) *Client {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.Username = strings.TrimSpace(cfg.Username)
	cfg.AccountName = strings.TrimSpace(cfg.AccountName)
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Client{cfg: cfg, httpClient: &http.Client{Timeout: timeout}}
}

// SetHTTPClient overrides the HTTP client (used by tests/embedding).
func (c *Client) SetHTTPClient(client *http.Client) {
	if client != nil {
		c.httpClient = client
	}
}

func (c *Client) validate() error {
	if c.cfg.BaseURL == "" {
		return errors.New("nanshare: base_url is required")
	}
	if !strings.HasPrefix(c.cfg.BaseURL, "http://") && !strings.HasPrefix(c.cfg.BaseURL, "https://") {
		return errors.New("nanshare: base_url must start with http:// or https://")
	}
	if c.cfg.Username == "" || c.cfg.Password == "" {
		return errors.New("nanshare: username and password are required")
	}
	return nil
}

func (c *Client) tokenKey() string { return sharedTokens.key(c.cfg) }

func (c *Client) login(ctx context.Context) (string, error) {
	payload, _ := json.Marshal(map[string]string{
		"username": c.cfg.Username,
		"password": c.cfg.Password,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+"/api/session/login", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	status, body, err := c.do(req)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("nanshare: login failed (HTTP %d)", status)
	}
	token := extractToken(body)
	if token == "" {
		return "", errors.New("nanshare: login response is missing token")
	}
	return token, nil
}

func extractToken(body []byte) string {
	var env struct {
		Token       string          `json:"token"`
		AccessToken string          `json:"access_token"`
		Data        json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return ""
	}
	if env.Token != "" {
		return env.Token
	}
	if env.AccessToken != "" {
		return env.AccessToken
	}
	if len(env.Data) == 0 {
		return ""
	}
	var inner struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(env.Data, &inner); err != nil {
		return ""
	}
	if inner.Token != "" {
		return inner.Token
	}
	return inner.AccessToken
}

func (c *Client) getToken(ctx context.Context, force bool) (string, error) {
	if err := c.validate(); err != nil {
		return "", err
	}
	key := c.tokenKey()
	// Serialize logins for the same credential set so concurrent requests do
	// not trigger a burst of login calls.
	sharedTokens.mu.Lock()
	defer sharedTokens.mu.Unlock()
	if !force {
		if token := sharedTokens.tokens[key]; token != "" {
			return token, nil
		}
	}
	// login() acquires no cache lock; it is called while holding the lock.
	token, err := c.login(ctx)
	if err != nil {
		return "", err
	}
	sharedTokens.tokens[key] = token
	return token, nil
}

func (c *Client) do(req *http.Request) (int, []byte, error) {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if len(body) > maxResponseBytes {
		return resp.StatusCode, nil, errors.New("nanshare: response is too large")
	}
	return resp.StatusCode, body, nil
}

func (c *Client) authorized(ctx context.Context, method, path string, payload []byte) (int, []byte, error) {
	token, err := c.getToken(ctx, false)
	if err != nil {
		return 0, nil, err
	}
	status, body, err := c.sendAuthorized(ctx, method, path, payload, token)
	if err != nil {
		return 0, nil, err
	}
	if status != http.StatusUnauthorized {
		return status, body, nil
	}
	// Token expired or was rotated by NanShare: re-login once and retry.
	sharedTokens.clear(c.tokenKey())
	token, err = c.getToken(ctx, true)
	if err != nil {
		return 0, nil, err
	}
	return c.sendAuthorized(ctx, method, path, payload, token)
}

func (c *Client) sendAuthorized(ctx context.Context, method, path string, payload []byte, token string) (int, []byte, error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.do(req)
}

// ResolveAccountName reads the configured HDHive/Re0 account name from
// NanShare's resource search options.
func (c *Client) ResolveAccountName(ctx context.Context) (string, error) {
	status, body, err := c.authorized(ctx, http.MethodGet, "/api/discover/resource/options", nil)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("nanshare: options failed (HTTP %d)", status)
	}
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", errors.New("nanshare: invalid options response")
	}
	if name := findStringKey(doc, "hdhive_account", 0); name != "" {
		return name, nil
	}
	if name := findStringKey(doc, "account_name", 0); name != "" {
		return name, nil
	}
	return "", nil
}

// SearchRe0 searches Re0 resources for a TMDB title. It is read-only.
func (c *Client) SearchRe0(ctx context.Context, tmdbID int64, mediaType string) (*SearchResult, error) {
	if tmdbID <= 0 {
		return nil, errors.New("nanshare: tmdb_id must be positive")
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType != "movie" && mediaType != "tv" {
		return nil, errors.New("nanshare: media_type must be movie or tv")
	}
	account := c.cfg.AccountName
	if account == "" {
		resolved, err := c.ResolveAccountName(ctx)
		if err != nil {
			return nil, err
		}
		account = resolved
	}
	if account == "" {
		return nil, errors.New("nanshare: Re0 account is not configured")
	}
	payload, _ := json.Marshal(map[string]any{
		"tmdb_id":      tmdbID,
		"media_type":   mediaType,
		"account_name": account,
	})
	status, body, err := c.authorized(ctx, http.MethodPost, "/api/discover/resource/hdhive", payload)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("nanshare: Re0 search failed (HTTP %d)", status)
	}
	resources, err := parseResources(body)
	if err != nil {
		return nil, err
	}
	for i := range resources {
		normalizeResource(&resources[i])
	}
	return &SearchResult{AccountName: account, Resources: resources}, nil
}

func parseResources(body []byte) ([]Re0Resource, error) {
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, errors.New("nanshare: invalid Re0 search response")
	}
	raw, ok := findResources(doc, 0)
	if !ok {
		return nil, errors.New("nanshare: Re0 search response has no resources")
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var out []Re0Resource
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, errors.New("nanshare: invalid Re0 resource list")
	}
	if out == nil {
		out = []Re0Resource{}
	}
	return out, nil
}

func findResources(doc any, depth int) (any, bool) {
	if depth > 4 {
		return nil, false
	}
	switch v := doc.(type) {
	case []any:
		return v, true
	case map[string]any:
		for _, key := range []string{"resources", "items", "list", "results", "data"} {
			if child, ok := v[key]; ok {
				if child == nil {
					if key == "resources" {
						return []any{}, true
					}
					continue
				}
				if arr, ok := child.([]any); ok {
					return arr, true
				}
				if res, ok := findResources(child, depth+1); ok {
					return res, true
				}
			}
		}
	}
	return nil, false
}

func findStringKey(doc any, key string, depth int) string {
	if depth > 6 {
		return ""
	}
	switch v := doc.(type) {
	case map[string]any:
		if raw, ok := v[key]; ok {
			if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
		for _, child := range v {
			if s := findStringKey(child, key, depth+1); s != "" {
				return s
			}
		}
	case []any:
		for _, child := range v {
			if s := findStringKey(child, key, depth+1); s != "" {
				return s
			}
		}
	}
	return ""
}

func normalizeResource(r *Re0Resource) {
	if r.PanLabel == "" {
		r.PanLabel = panLabel(r.PanType)
	}
	if r.Title == "" {
		r.Title = r.Name
	}
	if r.Name == "" {
		r.Name = r.Title
	}
	if r.Key == "" {
		switch {
		case r.Slug != "" && r.Source != "":
			r.Key = r.Source + ":" + r.Slug
		case r.Slug != "":
			r.Key = r.Slug
		default:
			r.Key = r.Source + ":" + r.Title + ":" + r.PanType
		}
	}
}

func panLabel(panType string) string {
	switch strings.ToLower(strings.TrimSpace(panType)) {
	case "115":
		return "115"
	case "123":
		return "123 云盘"
	case "quark":
		return "夸克"
	case "cloud189":
		return "天翼云盘"
	case "guangya":
		return "光鸭"
	case "ed2k":
		return "ed2k"
	default:
		return panType
	}
}
