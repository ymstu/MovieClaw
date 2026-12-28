// Package pansou is a small adapter for the PanSou search API. It performs
// read-only keyword searches and normalizes the cloud-drive links returned by
// the upstream service.
package pansou

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const maxResponseBytes = 16 << 20

// Config is the runtime configuration read from the pansou built-in plugin
// settings.
type Config struct {
	BaseURL    string
	CloudTypes []string
	Timeout    time.Duration
}

// Client talks to one PanSou instance.
type Client struct {
	cfg        Config
	httpClient *http.Client
}

// SearchResult is the normalized PanSou search response.
type SearchResult struct {
	Keyword   string     `json:"keyword"`
	Total     int        `json:"total"`
	Resources []Resource `json:"resources"`
}

// Resource is one share link normalized from PanSou's results. The fields
// intentionally mirror the Re0 resource shape where they overlap so the web
// resource panel can group both sources the same way.
type Resource struct {
	Key         string   `json:"key"`
	Title       string   `json:"title,omitempty"`
	Name        string   `json:"name,omitempty"`
	Content     string   `json:"content,omitempty"`
	PanType     string   `json:"pan_type"`
	PanLabel    string   `json:"pan_label"`
	URL         string   `json:"url,omitempty"`
	Links       []string `json:"links,omitempty"`
	Password    string   `json:"password,omitempty"`
	Source      string   `json:"source,omitempty"`
	PublishTime string   `json:"publish_time,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Images      []string `json:"images,omitempty"`
}

// NewClient creates a client. The default timeout is 30 seconds.
func NewClient(cfg Config) *Client {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.CloudTypes = normalizeCloudTypes(cfg.CloudTypes)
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

func normalizeCloudTypes(values []string) []string {
	out := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, raw := range values {
		value := strings.ToLower(strings.TrimSpace(raw))
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	if seen["all"] {
		return []string{}
	}
	return out
}

func (c *Client) validate() error {
	if c.cfg.BaseURL == "" {
		return errors.New("pansou: base_url is required")
	}
	if !strings.HasPrefix(c.cfg.BaseURL, "http://") && !strings.HasPrefix(c.cfg.BaseURL, "https://") {
		return errors.New("pansou: base_url must start with http:// or https://")
	}
	return nil
}

func (c *Client) searchURL(keyword string) (string, error) {
	u, err := url.Parse(c.cfg.BaseURL)
	if err != nil {
		return "", fmt.Errorf("pansou: invalid base_url: %w", err)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/search"
	q := u.Query()
	q.Set("kw", keyword)
	q.Set("res", "all")
	if len(c.cfg.CloudTypes) > 0 {
		q.Set("cloud_types", strings.Join(c.cfg.CloudTypes, ","))
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Search searches PanSou for keyword. It is read-only.
func (c *Client) Search(ctx context.Context, keyword string) (*SearchResult, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, errors.New("pansou: keyword is required")
	}
	rawURL, err := c.searchURL(keyword)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "MovieClaw")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxResponseBytes {
		return nil, errors.New("pansou: response is too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("pansou: search failed (HTTP %d)", resp.StatusCode)
	}
	result, err := parseResponse(body)
	if err != nil {
		return nil, err
	}
	result.Keyword = keyword
	if len(c.cfg.CloudTypes) > 0 {
		allowed := make(map[string]bool, len(c.cfg.CloudTypes))
		for _, t := range c.cfg.CloudTypes {
			allowed[t] = true
		}
		filtered := result.Resources[:0]
		for _, resource := range result.Resources {
			if cloudTypeAllowed(resource.PanType, allowed) {
				filtered = append(filtered, resource)
			}
		}
		result.Resources = filtered
	}
	return result, nil
}

func cloudTypeAllowed(panType string, allowed map[string]bool) bool {
	t := strings.ToLower(strings.TrimSpace(panType))
	if allowed[t] {
		return true
	}
	switch t {
	case "tianyi":
		return allowed["cloud189"]
	case "cloud189":
		return allowed["tianyi"]
	}
	return false
}

func parseResponse(body []byte) (*SearchResult, error) {
	var envelope struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, errors.New("pansou: invalid search response")
	}
	if envelope.Code != 0 {
		message := strings.TrimSpace(envelope.Message)
		if message == "" {
			message = fmt.Sprintf("code %d", envelope.Code)
		}
		return nil, fmt.Errorf("pansou: upstream error: %s", message)
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return nil, errors.New("pansou: search response has no data")
	}
	var data struct {
		Total        json.RawMessage `json:"total"`
		MergedByType json.RawMessage `json:"merged_by_type"`
		Results      json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return nil, errors.New("pansou: invalid search data")
	}
	resources := []Resource{}
	if len(data.MergedByType) > 0 && string(data.MergedByType) != "null" {
		merged, err := parseMergedByType(data.MergedByType)
		if err != nil {
			return nil, err
		}
		resources = merged
	}
	if len(resources) == 0 && len(data.Results) > 0 && string(data.Results) != "null" {
		results, err := parseResults(data.Results)
		if err != nil {
			return nil, err
		}
		resources = results
	}
	if len(data.MergedByType) == 0 && len(data.Results) == 0 {
		return nil, errors.New("pansou: search response has no results")
	}
	total := len(resources)
	if len(data.Total) > 0 && string(data.Total) != "null" {
		var n int
		if err := json.Unmarshal(data.Total, &n); err == nil && n >= 0 {
			total = n
		}
	}
	return &SearchResult{Total: total, Resources: resources}, nil
}

type mergedEntry struct {
	URL      string   `json:"url"`
	Password string   `json:"password"`
	Note     string   `json:"note"`
	Datetime string   `json:"datetime"`
	Source   string   `json:"source"`
	Tags     []string `json:"tags"`
	Images   []string `json:"images"`
}

func parseMergedByType(raw json.RawMessage) ([]Resource, error) {
	var groups map[string]json.RawMessage
	if err := json.Unmarshal(raw, &groups); err != nil {
		return nil, errors.New("pansou: invalid merged_by_type")
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.SliceStable(keys, func(i, j int) bool {
		ri, rj := cloudTypeOrder(keys[i]), cloudTypeOrder(keys[j])
		if ri != rj {
			return ri < rj
		}
		return keys[i] < keys[j]
	})
	out := []Resource{}
	seen := map[string]bool{}
	for _, typeKey := range keys {
		panType := strings.ToLower(strings.TrimSpace(typeKey))
		if panType == "" {
			panType = "others"
		}
		var entries []mergedEntry
		if err := json.Unmarshal(groups[typeKey], &entries); err != nil {
			return nil, errors.New("pansou: invalid merged_by_type entries")
		}
		for _, entry := range entries {
			link := strings.TrimSpace(entry.URL)
			if link == "" {
				continue
			}
			key := panType + ":" + link
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, newResource(panType, entry.Note, "", link, entry.Password, entry.Source, entry.Datetime, entry.Tags, entry.Images, key))
		}
	}
	return out, nil
}

type resultItem struct {
	UniqueID string   `json:"unique_id"`
	Title    string   `json:"title"`
	Content  string   `json:"content"`
	Channel  string   `json:"channel"`
	Datetime string   `json:"datetime"`
	Tags     []string `json:"tags"`
	Images   []string `json:"images"`
	Links    []struct {
		Type      string `json:"type"`
		URL       string `json:"url"`
		Password  string `json:"password"`
		Datetime  string `json:"datetime"`
		WorkTitle string `json:"work_title"`
	} `json:"links"`
}

func parseResults(raw json.RawMessage) ([]Resource, error) {
	var items []resultItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, errors.New("pansou: invalid results")
	}
	out := []Resource{}
	seen := map[string]bool{}
	for _, item := range items {
		for _, link := range item.Links {
			target := strings.TrimSpace(link.URL)
			if target == "" {
				continue
			}
			panType := strings.ToLower(strings.TrimSpace(link.Type))
			if panType == "" {
				panType = "others"
			}
			title := strings.TrimSpace(link.WorkTitle)
			if title == "" {
				title = strings.TrimSpace(item.Title)
			}
			if title == "" {
				title = strings.TrimSpace(item.Content)
			}
			content := strings.TrimSpace(item.Content)
			if content == title {
				content = ""
			}
			published := strings.TrimSpace(link.Datetime)
			if published == "" {
				published = strings.TrimSpace(item.Datetime)
			}
			source := strings.TrimSpace(item.Channel)
			key := panType + ":" + target
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, newResource(panType, title, content, target, link.Password, source, published, item.Tags, item.Images, key))
			_ = item.UniqueID
		}
	}
	return out, nil
}

func newResource(panType, title, content, link, password, source, published string, tags, images []string, key string) Resource {
	title = strings.TrimSpace(title)
	if title == "" {
		title = strings.TrimSpace(content)
	}
	if title == "" {
		title = link
	}
	if tags == nil {
		tags = []string{}
	}
	if images == nil {
		images = []string{}
	}
	return Resource{
		Key:         key,
		Title:       title,
		Name:        title,
		Content:     strings.TrimSpace(content),
		PanType:     panType,
		PanLabel:    panLabel(panType),
		URL:         link,
		Links:       []string{link},
		Password:    strings.TrimSpace(password),
		Source:      strings.TrimSpace(source),
		PublishTime: strings.TrimSpace(published),
		Tags:        tags,
		Images:      images,
	}
}

func cloudTypeOrder(panType string) int {
	switch strings.ToLower(strings.TrimSpace(panType)) {
	case "115":
		return 0
	case "123":
		return 1
	case "quark":
		return 2
	case "cloud189", "tianyi":
		return 3
	case "guangya":
		return 4
	case "ed2k":
		return 5
	case "aliyun":
		return 6
	case "baidu":
		return 7
	case "uc":
		return 8
	case "xunlei":
		return 9
	case "pikpak":
		return 10
	case "mobile":
		return 11
	case "magnet":
		return 12
	case "others":
		return 13
	default:
		return 20
	}
}

func panLabel(panType string) string {
	switch strings.ToLower(strings.TrimSpace(panType)) {
	case "115":
		return "115"
	case "123":
		return "123"
	case "quark":
		return "夸克"
	case "baidu":
		return "百度网盘"
	case "aliyun":
		return "阿里云盘"
	case "cloud189", "tianyi":
		return "天翼云盘"
	case "guangya":
		return "光鸭"
	case "uc":
		return "UC 网盘"
	case "xunlei":
		return "迅雷云盘"
	case "pikpak":
		return "PikPak"
	case "mobile":
		return "移动云盘"
	case "ed2k":
		return "ED2K"
	case "magnet":
		return "磁力链接"
	case "others":
		return "其他"
	default:
		return panType
	}
}
