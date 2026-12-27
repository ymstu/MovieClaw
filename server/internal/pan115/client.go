// Package pan115 implements the small subset of the 115 web/share protocol
// MovieClaw needs: cookie validation, share directory snapshots and direct
// share download links. It is self-contained and does not depend on any
// external 115 SDK.
package pan115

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
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultWebAPIBase = "https://webapi.115.com"
	DefaultProAPIBase = "https://proapi.115.com"
	DefaultMyAPIBase  = "https://my.115.com"
	// DefaultUA is a desktop Chrome UA; 115 binds direct links to the UA used
	// when requesting them.
	DefaultUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"

	maxResponseBytes = 4 << 20
)

// Error kinds exposed to callers so HTTP/job layers can map user-facing text.
const (
	KindAuth            = "auth"
	KindRiskControl     = "risk_control"
	KindShareInvalid    = "share_invalid"
	KindAlreadyReceived = "already_received"
	KindNotFound        = "not_found"
	KindUpstream        = "upstream"
	KindParse           = "parse"
)

// Error is a classified 115 failure.
type Error struct {
	Kind    string
	Message string
	Errno   int
	Status  int
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Kind
}

// IsKind reports whether err is a classified 115 error of kind.
func IsKind(err error, kind string) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

// Config configures the client. Base URLs and intervals can be overridden in
// tests to point at a local mock 115 server.
type Config struct {
	WebAPIBase  string
	ProAPIBase  string
	MyAPIBase   string
	HTTPClient  *http.Client
	MinInterval time.Duration
	Cooldown    time.Duration
	LinkTTL     time.Duration
}

// Client talks to 115. All requests for one account are serialized and rate
// limited; risk-control responses put the account into a cooldown and stop
// retries immediately.
type Client struct {
	cfg        Config
	httpClient *http.Client

	mu       sync.Mutex
	accounts map[string]*accountState
	cache    map[string]cachedLink
}

type accountState struct {
	mu            sync.Mutex
	next          time.Time
	cooldownUntil time.Time
}

type cachedLink struct {
	url       string
	expiresAt time.Time
}

// AccountInfo is the masked identity returned by cookie validation.
type AccountInfo struct {
	UserID   string `json:"user_id"`
	UserName string `json:"user_name"`
}

// NewClient creates a client with production defaults.
func NewClient(cfg Config) *Client {
	cfg.WebAPIBase = strings.TrimRight(strings.TrimSpace(cfg.WebAPIBase), "/")
	cfg.ProAPIBase = strings.TrimRight(strings.TrimSpace(cfg.ProAPIBase), "/")
	cfg.MyAPIBase = strings.TrimRight(strings.TrimSpace(cfg.MyAPIBase), "/")
	if cfg.WebAPIBase == "" {
		cfg.WebAPIBase = DefaultWebAPIBase
	}
	if cfg.ProAPIBase == "" {
		cfg.ProAPIBase = DefaultProAPIBase
	}
	if cfg.MyAPIBase == "" {
		cfg.MyAPIBase = DefaultMyAPIBase
	}
	if cfg.MinInterval <= 0 {
		cfg.MinInterval = 800 * time.Millisecond
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 10 * time.Minute
	}
	if cfg.LinkTTL <= 0 {
		cfg.LinkTTL = 3 * time.Minute
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	return &Client{cfg: cfg, httpClient: client, accounts: map[string]*accountState{}, cache: map[string]cachedLink{}}
}

// ParseCookie validates and normalizes a pasted 115 cookie. All four fields
// UID, CID, SEID and KID are required by the share API.
func ParseCookie(raw string) (string, error) {
	parts := strings.Split(strings.ReplaceAll(raw, "\n", ";"), ";")
	values := map[string]string{}
	for _, part := range parts {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		key = strings.ToUpper(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		switch key {
		case "UID", "CID", "SEID", "KID":
			if value != "" {
				values[key] = value
			}
		}
	}
	var missing []string
	for _, key := range []string{"UID", "CID", "SEID", "KID"} {
		if values[key] == "" {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("missing cookie fields: %s", strings.Join(missing, ", "))
	}
	return fmt.Sprintf("UID=%s; CID=%s; SEID=%s; KID=%s", values["UID"], values["CID"], values["SEID"], values["KID"]), nil
}

func accountKey(cookie string) string {
	sum := sha256.Sum256([]byte(cookie))
	return hex.EncodeToString(sum[:16])
}

func (c *Client) state(cookie string) *accountState {
	key := accountKey(cookie)
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.accounts[key]
	if st == nil {
		st = &accountState{}
		c.accounts[key] = st
	}
	return st
}

func (c *Client) withAccount(ctx context.Context, cookie string, fn func() ([]byte, error)) ([]byte, error) {
	st := c.state(cookie)
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	if now.Before(st.cooldownUntil) {
		return nil, &Error{Kind: KindRiskControl, Message: "115 账号处于风控冷却中，请稍后再试"}
	}
	if wait := st.next.Sub(now); wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	body, err := fn()
	st.next = time.Now().Add(c.cfg.MinInterval)
	if err != nil {
		var pe *Error
		if errors.As(err, &pe) && pe.Kind == KindRiskControl {
			st.cooldownUntil = time.Now().Add(c.cfg.Cooldown)
		}
		return nil, err
	}
	return body, nil
}

func (c *Client) markError(cookie string, err error) {
	var pe *Error
	if errors.As(err, &pe) && pe.Kind == KindRiskControl {
		st := c.state(cookie)
		st.mu.Lock()
		st.cooldownUntil = time.Now().Add(c.cfg.Cooldown)
		st.mu.Unlock()
	}
}

func (c *Client) do(ctx context.Context, method, target, cookie, userAgent string, body io.Reader, contentType string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if userAgent == "" {
		userAgent = DefaultUA
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Referer", "https://115.com/")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, &Error{Kind: KindUpstream, Message: "请求 115 失败，请检查网络连接"}
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, &Error{Kind: KindUpstream, Message: "读取 115 响应失败"}
	}
	if len(data) > maxResponseBytes {
		return nil, &Error{Kind: KindUpstream, Message: "115 响应过大"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, &Error{Kind: KindAuth, Message: "115 登录状态已失效，请更新 Cookie", Status: resp.StatusCode}
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, &Error{Kind: KindNotFound, Message: "115 资源不存在", Status: resp.StatusCode}
		}
		return nil, &Error{Kind: KindUpstream, Message: fmt.Sprintf("115 接口返回 HTTP %d", resp.StatusCode), Status: resp.StatusCode}
	}
	return data, nil
}

// envelope is the common JSON response wrapper. 115 mixes bool/int/string
// values for the same fields across endpoints, so every field is decoded
// leniently instead of letting one type mismatch mask the real response.
type envelope struct {
	State    *bool
	Error    string
	ErrorMsg string
	Errno    int
	Data     json.RawMessage
}

func jsonLooseBool(raw json.RawMessage) *bool {
	if len(raw) == 0 {
		return nil
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return &b
	}
	var num json.Number
	if err := json.Unmarshal(raw, &num); err == nil {
		if n, err := num.Int64(); err == nil {
			v := n != 0
			return &v
		}
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true", "1":
			v := true
			return &v
		case "false", "0":
			v := false
			return &v
		}
	}
	return nil
}

func jsonLooseInt(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var num json.Number
	if err := json.Unmarshal(raw, &num); err == nil {
		if n, err := num.Int64(); err == nil {
			return int(n)
		}
		if f, err := num.Float64(); err == nil {
			return int(f)
		}
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		n, _ := strconv.Atoi(strings.TrimSpace(s))
		return n
	}
	return 0
}

func jsonLooseString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "0" {
			return ""
		}
		return s
	}
	var num json.Number
	if err := json.Unmarshal(raw, &num); err == nil {
		if num.String() == "0" {
			return ""
		}
		return num.String()
	}
	return ""
}

func parseEnvelope(body []byte) (*envelope, error) {
	body = bytes.TrimSpace(bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF}))
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, &Error{Kind: KindParse, Message: "115 返回了无法识别的数据"}
	}
	errnoRaw := raw["errno"]
	if len(errnoRaw) == 0 {
		errnoRaw = raw["errNo"]
	}
	env := &envelope{
		State:    jsonLooseBool(raw["state"]),
		Error:    jsonLooseString(raw["error"]),
		ErrorMsg: jsonLooseString(raw["error_msg"]),
		Errno:    jsonLooseInt(errnoRaw),
		Data:     raw["data"],
	}
	if env.State != nil && !*env.State {
		if env.ErrorMsg == "" && env.Error == "" {
			env.Error = jsonLooseString(raw["message"])
		}
		if env.ErrorMsg == "" && env.Error == "" {
			env.Error = jsonLooseString(raw["msg"])
		}
		return env, classifyMessage(env.ErrorMsg, env.Error, env.Errno)
	}
	return env, nil
}

func classifyMessage(messages ...any) error {
	var msg string
	errno := 0
	for _, v := range messages {
		switch x := v.(type) {
		case string:
			if msg == "" {
				msg = strings.TrimSpace(x)
			}
		case int:
			if errno == 0 {
				errno = x
			}
		}
	}
	lower := strings.ToLower(msg)
	authHints := []string{"请重新登录", "登录超时", "登录失效", "登录已失效", "cookie", "unauthorized", "not login"}
	for _, hint := range authHints {
		if strings.Contains(lower, hint) || strings.Contains(msg, hint) {
			return &Error{Kind: KindAuth, Message: "115 登录状态已失效，请更新 Cookie", Errno: errno}
		}
	}
	// Reverting a just-deleted item returns a transient "not finished yet"
	// message that also contains "稍后再试"; it must not trigger the account
	// risk-control cooldown.
	if strings.Contains(msg, "还原操作尚未执行完成") {
		return &Error{Kind: KindUpstream, Message: msg, Errno: errno}
	}
	riskHints := []string{"风控", "操作频繁", "访问频繁", "请求频繁", "频率过快", "操作过快", "限制访问", "稍后再试", "验证账号", "请验证"}
	for _, hint := range riskHints {
		if strings.Contains(msg, hint) {
			return &Error{Kind: KindRiskControl, Message: "115 触发访问限制，已暂停该账号的请求", Errno: errno}
		}
	}
	if errno == 99 || errno == 40140115 || errno == 40140116 || errno == 40140119 || errno == 40140120 {
		return &Error{Kind: KindAuth, Message: "115 登录状态已失效，请更新 Cookie", Errno: errno}
	}
	if errno == 4100024 || strings.Contains(msg, "无需重复接收") || strings.Contains(msg, "已经接收") ||
		strings.Contains(msg, "已转存过") || strings.Contains(msg, "已经转存过") || strings.Contains(msg, "已接收过") {
		if msg == "" {
			msg = "115 提示该分享已经转存过"
		}
		return &Error{Kind: KindAlreadyReceived, Message: msg, Errno: errno}
	}
	invalidHints := []string{"分享不存在", "分享已失效", "分享已过期", "已取消", "已失效", "已过期", "提取码", "密码", "参数错误", "分享码", "违规"}
	for _, hint := range invalidHints {
		if strings.Contains(msg, hint) {
			return &Error{Kind: KindShareInvalid, Message: "115 分享链接无效或已失效", Errno: errno}
		}
	}
	if strings.Contains(msg, "不存在") || strings.Contains(lower, "not found") {
		return &Error{Kind: KindNotFound, Message: "115 文件不存在", Errno: errno}
	}
	if msg == "" {
		msg = fmt.Sprintf("115 接口错误（errno=%d）", errno)
	}
	return &Error{Kind: KindUpstream, Message: msg, Errno: errno}
}

// ValidateCookie checks a cookie once against 115 and returns the account
// identity. Callers should cache the result in storage instead of validating
// on every request.
func (c *Client) ValidateCookie(ctx context.Context, cookie, userAgent string) (*AccountInfo, error) {
	normalized, err := ParseCookie(cookie)
	if err != nil {
		return nil, &Error{Kind: KindAuth, Message: "Cookie 缺少必要字段（UID、CID、SEID、KID）"}
	}
	target := c.cfg.MyAPIBase + "/?ct=ajax&ac=nav"
	body, err := c.withAccount(ctx, normalized, func() ([]byte, error) {
		return c.do(ctx, http.MethodGet, target, normalized, userAgent, nil, "")
	})
	if err != nil {
		return nil, err
	}
	env, err := parseEnvelope(body)
	if err != nil {
		c.markError(normalized, err)
		return nil, err
	}
	var data map[string]any
	if len(env.Data) > 0 {
		_ = json.Unmarshal(env.Data, &data)
	}
	info := &AccountInfo{
		UserID:   firstString(data, "user_id", "userid", "uid", "id"),
		UserName: firstString(data, "user_name", "username", "uname", "name", "display_name"),
	}
	if info.UserID == "" && info.UserName == "" {
		return nil, &Error{Kind: KindParse, Message: "115 未返回账号信息，请检查 Cookie 是否有效"}
	}
	return info, nil
}

func firstString(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, key := range keys {
		if v, ok := m[key]; ok {
			switch x := v.(type) {
			case string:
				if strings.TrimSpace(x) != "" {
					return strings.TrimSpace(x)
				}
			case float64:
				return fmt.Sprintf("%.0f", x)
			case json.Number:
				return x.String()
			}
		}
	}
	for _, v := range m {
		if child, ok := v.(map[string]any); ok {
			if s := firstString(child, keys...); s != "" {
				return s
			}
		}
	}
	return ""
}

func formEncode(values url.Values) string { return values.Encode() }
