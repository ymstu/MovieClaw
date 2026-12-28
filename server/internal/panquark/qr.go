package panquark

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

const (
	qrClientID   = "532"
	qrDuration   = 180 * time.Second
	qrPollDelay  = 2 * time.Second
	qrSaveWindow = 5 * time.Minute
	qrMaxSession = 16
)

var (
	// ErrQRTooManySessions indicates the in-memory QR session table is full.
	ErrQRTooManySessions = errors.New("too many Quark login requests, try again later")
)

var quarkAuthCookieNames = []string{"__pus", "__puus", "__kp", "__kps", "__ktd", "__uid"}

// QRStart is returned when a new QR login session is created.
type QRStart struct {
	ID        string
	URL       string
	Image     string
	ExpiresIn int
}

// QRPoll is the state of an existing QR login session. Cookie is set once
// Status is "confirmed".
type QRPoll struct {
	Status  string // waiting | confirmed | expired | failed
	Message string
	Cookie  string
}

type qrClient struct {
	cfg    Config
	http   *http.Client
	raw    *http.Client
	panURL *url.URL
	drvURL *url.URL
	uopURL *url.URL

	token string
}

func newQRClient(cfg Config) *qrClient {
	jar, _ := cookiejar.New(nil)
	base := cfg.HTTPClient
	if base == nil {
		base = &http.Client{Timeout: 15 * time.Second}
	}
	withJar := *base
	withJar.Jar = jar
	withJar.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	raw := *base
	raw.Jar = nil
	panURL, _ := url.Parse(cfg.PanBase)
	drvURL, _ := url.Parse(cfg.DriveBase)
	uopURL, _ := url.Parse(cfg.UOPBase)
	return &qrClient{
		cfg:    cfg,
		http:   &withJar,
		raw:    &raw,
		panURL: panURL,
		drvURL: drvURL,
		uopURL: uopURL,
	}
}

func uuid4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return hex.EncodeToString([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func randomID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return uuid4()
	}
	return hex.EncodeToString(b[:])
}

func (q *qrClient) casQuery() url.Values {
	return url.Values{
		"client_id":  {qrClientID},
		"v":          {"1.2"},
		"request_id": {uuid4()},
	}
}

func (q *qrClient) do(ctx context.Context, client *http.Client, endpoint, cookie, userAgent, referer string) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, errors.New("cannot build the Quark request")
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Origin", "https://pan.quark.cn")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, errors.New("cannot reach the Quark service")
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		if ctx.Err() != nil {
			return resp, nil, ctx.Err()
		}
		return resp, nil, errors.New("read the Quark response")
	}
	return resp, body, nil
}

func (q *qrClient) start(ctx context.Context) (string, error) {
	if _, _, err := q.do(ctx, q.http, q.cfg.UOPBase+"/", "", DefaultUA, "https://pan.quark.cn/"); err != nil {
		return "", &Error{Kind: KindUpstream, Message: "无法连接夸克网盘"}
	}
	if _, _, err := q.do(ctx, q.http, q.cfg.PanBase+"/", "", DefaultUA, "https://pan.quark.cn/"); err != nil {
		return "", &Error{Kind: KindUpstream, Message: "无法连接夸克网盘"}
	}
	endpoint := parseQueryEndpoint(q.cfg.UOPBase, "/cas/ajax/getTokenForQrcodeLogin", q.casQuery())
	resp, body, err := q.do(ctx, q.http, endpoint, "", DefaultUA, "https://pan.quark.cn/")
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", &Error{Kind: KindUpstream, Message: "无法获取夸克登录二维码"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &Error{Kind: KindUpstream, Message: fmt.Sprintf("夸克登录服务返回 HTTP %d", resp.StatusCode), Status: resp.StatusCode}
	}
	var out struct {
		Status  int    `json:"status"`
		Message string `json:"message"`
		Data    struct {
			Members struct {
				Token string `json:"token"`
			} `json:"members"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", &Error{Kind: KindParse, Message: "夸克登录服务返回了无法识别的响应"}
	}
	if out.Status != 2000000 || strings.TrimSpace(out.Data.Members.Token) == "" {
		return "", &Error{Kind: KindUpstream, Message: firstNonEmpty(out.Message, "获取夸克登录二维码失败")}
	}
	q.token = strings.TrimSpace(out.Data.Members.Token)
	query := url.Values{
		"token":        {q.token},
		"client_id":    {qrClientID},
		"ssb":          {"weblogin"},
		"uc_param_str": {""},
		"uc_biz_str":   {"S:custom|OPT:SAREA@0|OPT:IMMERSIVE@1|OPT:BACK_BTN_STYLE@0"},
	}
	return q.cfg.ScanURL + "?" + query.Encode(), nil
}

func (q *qrClient) poll(ctx context.Context) (status, cookie, message string, err error) {
	if q.token == "" {
		return "expired", "", "", nil
	}
	query := q.casQuery()
	query.Set("token", q.token)
	endpoint := parseQueryEndpoint(q.cfg.UOPBase, "/cas/ajax/getServiceTicketByQrcodeToken", query)
	resp, body, reqErr := q.do(ctx, q.http, endpoint, "", DefaultUA, "https://pan.quark.cn/")
	if reqErr != nil {
		if ctx.Err() != nil {
			return "", "", "", ctx.Err()
		}
		// Network hiccups are transient; let the caller keep polling.
		return "waiting", "", "", nil
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return "waiting", "", "", nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "failed", "", fmt.Sprintf("夸克登录服务返回 HTTP %d", resp.StatusCode), nil
	}
	var out struct {
		Status  int    `json:"status"`
		Message string `json:"message"`
		Data    struct {
			Members struct {
				Ticket string `json:"service_ticket"`
			} `json:"members"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "failed", "", "夸克登录服务返回了无法识别的响应", nil
	}
	switch out.Status {
	case 50004001, 50004003:
		return "waiting", "", "", nil
	case 50004002:
		q.token = ""
		return "expired", "", firstNonEmpty(out.Message, "二维码已过期"), nil
	case 50004004:
		q.token = ""
		return "failed", "", firstNonEmpty(out.Message, "扫码登录已取消"), nil
	case 2000000:
		ticket := strings.TrimSpace(out.Data.Members.Ticket)
		if ticket == "" {
			return "failed", "", "扫码成功但未获取到登录票据，请刷新二维码", nil
		}
		q.token = ""
		cookie, err := q.exchange(ctx, ticket)
		if err != nil {
			return "failed", "", err.Error(), nil
		}
		return "confirmed", cookie, "", nil
	default:
		return "failed", "", firstNonEmpty(out.Message, fmt.Sprintf("夸克登录状态异常（%d）", out.Status)), nil
	}
}

func (q *qrClient) exchange(ctx context.Context, ticket string) (string, error) {
	_, _, _ = q.do(ctx, q.http, q.cfg.UOPBase+"/", "", DefaultUA, "https://pan.quark.cn/")
	_, _, _ = q.do(ctx, q.http, q.cfg.PanBase+"/", "", DefaultUA, "https://pan.quark.cn/")
	query := url.Values{"st": {ticket}, "lw": {"scan"}}
	endpoint := parseQueryEndpoint(q.cfg.PanBase, "/account/info", query)
	resp, body, err := q.do(ctx, q.http, endpoint, "", DefaultUA, "https://pan.quark.cn/")
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("获取夸克登录凭据失败，请刷新二维码")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("获取夸克登录凭据失败（HTTP %d），请刷新二维码", resp.StatusCode)
	}
	var out struct {
		Success bool            `json:"success"`
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &out) == nil && !out.Success {
		code := rawJSONString(out.Code)
		if strings.Contains(code, "50051") || strings.Contains(code, "AUTH_ERROR") {
			return "", errors.New("登录授权已过期，请刷新二维码")
		}
		return "", errors.New(firstNonEmpty(out.Message, "夸克拒绝了登录授权，请刷新二维码"))
	}

	// Complete the web session so the drive API also issues __puus.
	_, _, _ = q.do(ctx, q.http, q.cfg.PanBase+"/account/user_login_method_info?fr=pc&platform=pc", "", DefaultUA, "https://pan.quark.cn/")
	_, _, _ = q.do(ctx, q.http, q.cfg.DriveBase+"/1/clouddrive/auth/pc/flush?pr=ucpro&fr=pc&uc_param_str=", "", DefaultUA, "https://pan.quark.cn/")

	auth := map[string]string{}
	q.collectAuthCookies(auth)
	if auth["__puus"] == "" && auth["__pus"] != "" {
		q.completeAuthCookies(ctx, auth)
	}
	cookie := quarkAuthHeader(auth)
	if cookie == "" {
		return "", errors.New("扫码成功但未获得夸克登录 Cookie，请刷新二维码")
	}
	return cookie, nil
}

func (q *qrClient) collectAuthCookies(auth map[string]string) {
	for _, host := range []*url.URL{q.panURL, q.drvURL, q.uopURL} {
		if host == nil {
			continue
		}
		for _, ck := range q.http.Jar.Cookies(host) {
			if ck.Value == "" || ck.Valid() != nil {
				continue
			}
			for _, name := range quarkAuthCookieNames {
				if ck.Name == name {
					auth[name] = ck.Value
					break
				}
			}
		}
	}
}

func mergeAuthCookies(auth map[string]string, cookies []*http.Cookie) {
	for _, ck := range cookies {
		if ck.Value == "" {
			continue
		}
		for _, name := range quarkAuthCookieNames {
			if ck.Name == name {
				auth[name] = ck.Value
				break
			}
		}
	}
}

func quarkAuthHeader(auth map[string]string) string {
	parts := make([]string, 0, len(auth))
	for _, name := range quarkAuthCookieNames {
		if v := strings.TrimSpace(auth[name]); v != "" {
			parts = append(parts, name+"="+v)
		}
	}
	return strings.Join(parts, "; ")
}

func (q *qrClient) completeAuthCookies(ctx context.Context, auth map[string]string) {
	configBase := q.cfg.DriveBase
	if configBase == DefaultDriveBase {
		configBase = "https://drive.quark.cn"
	}
	steps := []struct {
		endpoint string
		referer  string
	}{
		{configBase + "/1/clouddrive/config?pr=ucpro&fr=pc", "https://pan.quark.cn/"},
		{q.cfg.DriveBase + "/1/clouddrive/file/sort?pr=ucpro&fr=pc&uc_param_str=&pdir_fid=0&_page=1&_size=50&_fetch_total=1", "https://pan.quark.cn/"},
	}
	for _, step := range steps {
		resp, _, err := q.do(ctx, q.raw, step.endpoint, quarkAuthHeader(auth), DefaultUA, step.referer)
		if err != nil || resp == nil {
			continue
		}
		mergeAuthCookies(auth, resp.Cookies())
		if auth["__puus"] != "" {
			return
		}
	}
}

// QRManager tracks active Quark QR login sessions in memory without exposing
// cookies to callers until the login is confirmed.
type QRManager struct {
	mu       sync.Mutex
	sessions map[string]*qrSession
	client   *Client
}

type qrSession struct {
	qr        *qrClient
	expiresAt time.Time
	nextPoll  time.Time
	inFlight  bool
	cookie    string
	confirmed bool
}

// NewQRManager creates a manager that issues QR sessions using this client's
// endpoint configuration.
func (c *Client) NewQRManager() *QRManager {
	return &QRManager{sessions: map[string]*qrSession{}, client: c}
}

func (m *QRManager) now() time.Time {
	if m.client != nil {
		return m.client.now()
	}
	return time.Now()
}

func (m *QRManager) findLocked(id string, now time.Time) *qrSession {
	s := m.sessions[id]
	if s != nil && !now.Before(s.expiresAt) {
		delete(m.sessions, id)
		return nil
	}
	return s
}

// Start creates a fresh QR login session and returns its opaque ID and image.
func (m *QRManager) Start(ctx context.Context) (*QRStart, error) {
	if m.client == nil {
		return nil, &Error{Kind: KindUpstream, Message: "client not configured"}
	}
	id := randomID()
	now := m.now()
	m.mu.Lock()
	if m.sessions == nil {
		m.sessions = map[string]*qrSession{}
	}
	for sid := range m.sessions {
		m.findLocked(sid, now)
	}
	if len(m.sessions) >= qrMaxSession {
		m.mu.Unlock()
		return nil, ErrQRTooManySessions
	}
	sess := &qrSession{qr: newQRClient(m.client.cfg), expiresAt: now.Add(qrDuration), inFlight: true}
	m.sessions[id] = sess
	m.mu.Unlock()

	qrURL, err := sess.qr.start(ctx)
	if err != nil {
		m.Cancel(id)
		return nil, err
	}
	png, err := qrcode.Encode(qrURL, qrcode.Medium, 320)
	if err != nil {
		m.Cancel(id)
		return nil, &Error{Kind: KindParse, Message: "无法生成登录二维码"}
	}
	m.mu.Lock()
	now = m.now()
	sess.expiresAt = now.Add(qrDuration)
	sess.nextPoll = now.Add(qrPollDelay)
	sess.inFlight = false
	m.mu.Unlock()
	return &QRStart{
		ID:        id,
		URL:       qrURL,
		Image:     "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
		ExpiresIn: int(qrDuration / time.Second),
	}, nil
}

// Poll checks the QR scan state. Once confirmed it returns the login cookie
// until the caller cancels or removes the session.
func (m *QRManager) Poll(ctx context.Context, id string) (*QRPoll, error) {
	m.mu.Lock()
	now := m.now()
	sess := m.findLocked(id, now)
	if sess == nil {
		m.mu.Unlock()
		return &QRPoll{Status: "expired", Message: "二维码已过期，请刷新"}, nil
	}
	if sess.confirmed && sess.cookie != "" {
		m.mu.Unlock()
		return &QRPoll{Status: "confirmed", Cookie: sess.cookie}, nil
	}
	if sess.inFlight || now.Before(sess.nextPoll) {
		m.mu.Unlock()
		return &QRPoll{Status: "waiting"}, nil
	}
	sess.inFlight = true
	deadline := sess.expiresAt
	m.mu.Unlock()

	pollCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	status, cookie, message, pollErr := sess.qr.poll(pollCtx)

	m.mu.Lock()
	now = m.now()
	if m.sessions[id] != sess {
		m.mu.Unlock()
		return &QRPoll{Status: "expired", Message: "二维码已过期，请刷新"}, nil
	}
	switch {
	case pollErr != nil:
		sess.inFlight = false
		sess.nextPoll = now.Add(qrPollDelay)
		m.mu.Unlock()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return &QRPoll{Status: "waiting"}, nil
	case !now.Before(deadline):
		delete(m.sessions, id)
		m.mu.Unlock()
		return &QRPoll{Status: "expired", Message: "二维码已过期，请刷新"}, nil
	case status == "waiting":
		sess.inFlight = false
		sess.nextPoll = now.Add(qrPollDelay)
		m.mu.Unlock()
		return &QRPoll{Status: "waiting"}, nil
	case status == "confirmed" && cookie != "":
		sess.inFlight = false
		sess.confirmed = true
		sess.cookie = cookie
		sess.expiresAt = now.Add(qrSaveWindow)
		m.mu.Unlock()
		return &QRPoll{Status: "confirmed", Cookie: cookie}, nil
	case status == "expired":
		delete(m.sessions, id)
		m.mu.Unlock()
		return &QRPoll{Status: "expired", Message: firstNonEmpty(message, "二维码已过期，请刷新")}, nil
	default:
		delete(m.sessions, id)
		m.mu.Unlock()
		return &QRPoll{Status: "failed", Message: firstNonEmpty(message, "扫码登录失败，请刷新二维码")}, nil
	}
}

// Cancel removes a QR login session.
func (m *QRManager) Cancel(id string) {
	m.mu.Lock()
	delete(m.sessions, id)
	m.mu.Unlock()
}
