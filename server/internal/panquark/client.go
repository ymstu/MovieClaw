// Package panquark implements the small subset of the Quark web/drive protocol
// MovieClaw needs: cookie validation, QR code login and cookie exchange. It is
// self-contained and does not depend on any external Quark SDK.
package panquark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	DefaultPanBase   = "https://pan.quark.cn"
	DefaultDriveBase = "https://drive-pc.quark.cn"
	DefaultUOPBase   = "https://uop.quark.cn"
	DefaultScanURL   = "https://su.quark.cn/4_eMHBJ"
	// DefaultUA is a desktop Chrome UA used by the Quark web APIs.
	DefaultUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	// DownloadUA is Quark's desktop client UA. The web UA is rejected with
	// code 23018 ("download file size limit") for files above the web download
	// quota, while the client UA still mints a signed direct URL.
	DownloadUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) quark-cloud-drive/2.5.20 Chrome/100.0.4896.160 Electron/18.3.5.4-b478491100 Safari/537.36 Channel/pckk_other_ch"

	maxResponseBytes = 4 << 20
)

// Error kinds exposed to callers so HTTP layers can map user-facing text.
const (
	KindAuth         = "auth"
	KindRiskControl  = "risk_control"
	KindUpstream     = "upstream"
	KindParse        = "parse"
	KindShareInvalid = "share_invalid"
)

// Error is a classified Quark failure.
type Error struct {
	Kind    string
	Message string
	Status  int
	Code    int
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Kind
}

// Config configures the client. Base URLs can be overridden in tests to point
// at a local mock Quark server.
type Config struct {
	PanBase    string
	DriveBase  string
	UOPBase    string
	ScanURL    string
	HTTPClient *http.Client
	Now        func() time.Time
}

// Client talks to Quark. It only holds configuration; each request uses an
// explicit cookie or its own session, so one client can serve many accounts.
type Client struct {
	cfg        Config
	httpClient *http.Client
}

// AccountInfo is the identity returned by cookie validation.
type AccountInfo struct {
	UserID   string `json:"user_id"`
	UserName string `json:"user_name"`
}

// NewClient creates a client with production defaults.
func NewClient(cfg Config) *Client {
	cfg.PanBase = strings.TrimRight(strings.TrimSpace(cfg.PanBase), "/")
	cfg.DriveBase = strings.TrimRight(strings.TrimSpace(cfg.DriveBase), "/")
	cfg.UOPBase = strings.TrimRight(strings.TrimSpace(cfg.UOPBase), "/")
	cfg.ScanURL = strings.TrimRight(strings.TrimSpace(cfg.ScanURL), "/")
	if cfg.PanBase == "" {
		cfg.PanBase = DefaultPanBase
	}
	if cfg.DriveBase == "" {
		cfg.DriveBase = DefaultDriveBase
	}
	if cfg.UOPBase == "" {
		cfg.UOPBase = DefaultUOPBase
	}
	if cfg.ScanURL == "" {
		cfg.ScanURL = DefaultScanURL
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{cfg: cfg, httpClient: cfg.HTTPClient}
}

func (c *Client) now() time.Time {
	if c != nil && c.cfg.Now != nil {
		return c.cfg.Now()
	}
	return time.Now()
}

// NormalizeCookie validates and canonicalizes a Quark Cookie header. It keeps
// all submitted cookie pairs (browser sessions carry several fields Quark's
// APIs expect) and requires at least one of the web login cookies.
func NormalizeCookie(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("cookie 不能为空")
	}
	if len(s) >= 7 && strings.EqualFold(s[:7], "cookie:") {
		s = strings.TrimSpace(s[7:])
	}
	s = strings.NewReplacer("\r\n", ";", "\n", ";", "\r", ";").Replace(s)
	names := make([]string, 0, 8)
	values := map[string]string{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(part[:eq])
		value := strings.TrimSpace(part[eq+1:])
		if name == "" || strings.ContainsAny(name, " \t") || strings.ContainsAny(value, "\x00\r\n") {
			continue
		}
		if _, exists := values[name]; !exists {
			names = append(names, name)
		}
		values[name] = value
	}
	if len(names) == 0 {
		return "", errors.New("cookie 格式无效")
	}
	if values["__pus"] == "" && values["__puus"] == "" {
		return "", errors.New("cookie 缺少 __pus 或 __puus")
	}
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+values[name])
	}
	return strings.Join(parts, "; "), nil
}

// ValidateCookie checks a Quark cookie against the drive API and returns the
// account identity shown in Settings.
func (c *Client) ValidateCookie(ctx context.Context, cookie, userAgent string) (AccountInfo, error) {
	if c == nil {
		return AccountInfo{}, &Error{Kind: KindUpstream, Message: "client not configured"}
	}
	if userAgent == "" {
		userAgent = DefaultUA
	}
	memberURL := c.cfg.DriveBase + "/1/clouddrive/member?pr=ucpro&fr=pc"
	status, body, err := c.getJSON(ctx, memberURL, cookie, userAgent, "https://pan.quark.cn/")
	if err != nil {
		return AccountInfo{}, err
	}
	var member struct {
		Status  int             `json:"status"`
		Code    *int            `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &member); err != nil {
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return AccountInfo{}, &Error{Kind: KindAuth, Message: "Cookie 已失效", Status: status}
		}
		return AccountInfo{}, &Error{Kind: KindParse, Message: "夸克返回了无法识别的响应", Status: status}
	}
	code := 0
	if member.Code != nil {
		code = *member.Code
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden || member.Status == http.StatusUnauthorized || code == 31001 || code == 11002 {
		return AccountInfo{}, &Error{Kind: KindAuth, Message: firstNonEmpty(member.Message, "Cookie 已失效"), Status: status, Code: code}
	}
	if status >= http.StatusInternalServerError || member.Status >= http.StatusInternalServerError {
		return AccountInfo{}, &Error{Kind: KindUpstream, Message: firstNonEmpty(member.Message, fmt.Sprintf("HTTP %d", status)), Status: status, Code: code}
	}
	if (member.Status != 0 && member.Status != http.StatusOK) || (member.Code != nil && code != 0) {
		kind := KindUpstream
		if code == 31001 || code == 11002 || member.Status == http.StatusUnauthorized {
			kind = KindAuth
		}
		return AccountInfo{}, &Error{Kind: kind, Message: firstNonEmpty(member.Message, "Cookie 无效"), Status: status, Code: code}
	}
	if len(member.Data) == 0 || string(member.Data) == "null" || string(member.Data) == "{}" {
		return AccountInfo{}, &Error{Kind: KindAuth, Message: "Cookie 已失效", Status: status, Code: code}
	}

	info := AccountInfo{}
	accountURL := c.cfg.PanBase + "/account/info?fr=pc&platform=pc"
	if status2, body2, err := c.getJSON(ctx, accountURL, cookie, userAgent, "https://pan.quark.cn/"); err == nil && status2 >= 200 && status2 < 300 {
		var account struct {
			Success bool   `json:"success"`
			Code    any    `json:"code"`
			Message string `json:"message"`
			Data    struct {
				Nickname string          `json:"nickname"`
				UID      json.RawMessage `json:"uid"`
			} `json:"data"`
		}
		if json.Unmarshal(body2, &account) == nil && account.Success {
			info.UserName = strings.TrimSpace(account.Data.Nickname)
			info.UserID = rawJSONString(account.Data.UID)
		}
	}
	return info, nil
}

func rawJSONString(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return strings.TrimSpace(str)
	}
	var num json.Number
	if json.Unmarshal(raw, &num) == nil {
		return num.String()
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func (c *Client) getJSON(ctx context.Context, endpoint, cookie, userAgent, referer string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, &Error{Kind: KindUpstream, Message: "无法构建夸克请求"}
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("User-Agent", userAgent)
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return 0, nil, &Error{Kind: KindUpstream, Message: "无法连接夸克服务"}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, nil, &Error{Kind: KindUpstream, Message: "读取夸克响应失败", Status: resp.StatusCode}
	}
	if resp.StatusCode >= 500 {
		return resp.StatusCode, body, nil
	}
	return resp.StatusCode, body, nil
}

func parseQueryEndpoint(base, path string, query url.Values) string {
	if len(query) == 0 {
		return base + path
	}
	return base + path + "?" + query.Encode()
}
