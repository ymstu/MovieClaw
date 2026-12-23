// Package auth implements MovieClaw's session authentication: Argon2id password
// verification, per-username login throttling, login_device tokens, legacy
// itsdangerous cookies and the browser accounts bag.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/db"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	SessionCookieName         = "movieclaw_session"
	AccountsCookieName        = "movieclaw_accounts"
	SessionTTLSeconds         = 7 * 24 * 3600
	SessionTTLRememberSeconds = 30 * 24 * 3600
	SessionSalt               = "movieclaw.session.v1"
	AccountsSalt              = "movieclaw.accounts.v1"
	TokenPrefix               = "mclaw_"
	MaxSavedAccounts          = 5
)

// Member is the subset of the member row needed by M0.
type Member struct {
	ID                  int64
	Username            string
	PasswordHash        string
	Nickname            string
	Status              string
	TokenVersion        int64
	LastLoginAt         *string
	AllowSubscribe      bool
	AllowSearch         bool
	AllowDirectDownload bool
	AllowVideoDownload  bool
	AllLibraries        bool
	ContentAgeLimit     *int
	AllowUnrated        bool
	LastLocale          *string
}

// DeviceRef is the request's login device snapshot.
type DeviceRef struct {
	ID       int64
	Kind     string
	Scope    string
	Name     string
	Locale   *string
	Timezone *string
}

// Interactive mirrors KindSpec.interactive for the device's kind.
func (d *DeviceRef) Interactive() bool {
	if d == nil {
		return true
	}
	spec, ok := Kinds[d.Kind]
	if !ok {
		return false
	}
	return spec.Interactive
}

// ShareGrant is the visitor grant attached to a public-share request.
type ShareGrant struct {
	ID           int64
	Slug         string
	LibraryID    *int64
	MediaItemID  *int64
	CollectionID *int64
	ExpiresAt    time.Time
}

// Principal is the authenticated request subject.
type Principal struct {
	Kind     string // admin / member / share
	Name     string
	MemberID int64
	IsAdmin  bool
	Member   *Member
	Device   *DeviceRef
	Legacy   bool
	Share    *ShareGrant
}

// Interactive mirrors Principal.interactive.
func (p *Principal) Interactive() bool {
	if p.Kind != "admin" && p.Kind != "member" {
		return false
	}
	return p.Device == nil || p.Device.Interactive()
}

// OwnerID returns member id or 0 for admin.
func (p *Principal) OwnerID() int64 {
	if p.Kind == "member" {
		return p.MemberID
	}
	if p.Kind == "share" {
		return -1
	}
	return 0
}

// KindSpec mirrors login_devices.KindSpec.
type KindSpec struct {
	Label       string
	Interactive bool
	Family      string
}

// Kinds mirrors login_devices.KINDS.
var Kinds = map[string]KindSpec{
	"web":       {"浏览器", true, "login"},
	"ios":       {"iOS App", true, "login"},
	"tvos":      {"Apple TV App", true, "login"},
	"macos":     {"Mac App", true, "login"},
	"android":   {"Android App", true, "login"},
	"androidtv": {"Android TV App", true, "login"},
	"windows":   {"Windows App", true, "login"},
	"cli":       {"命令行", false, "paired"},
	"worker":    {"转码器", false, "paired"},
	"manual":    {"手工令牌", false, "paired"},
}

// SavedAccount is one valid account in the browser bag.
type SavedAccount struct {
	Token     string
	Principal *Principal
}

// LoginThrottle mirrors the Python per-username throttle.
type LoginThrottle struct {
	Failures    int
	LockedUntil time.Time
}

// Service owns auth state.
type Service struct {
	DB    *db.DB
	Store *settings.Store

	mu       sync.Mutex
	throttle map[string]*LoginThrottle
	order    []string
	touched  map[int64]time.Time
}

// NewService creates the auth service.
func NewService(database *db.DB, store *settings.Store) *Service {
	return &Service{
		DB:       database,
		Store:    store,
		throttle: map[string]*LoginThrottle{},
		touched:  map[int64]time.Time{},
	}
}

func (s *Service) throttleFor(username string) *LoginThrottle {
	key := strings.ToLower(strings.TrimSpace(username))
	b := s.throttle[key]
	if b == nil {
		b = &LoginThrottle{}
		s.throttle[key] = b
		s.order = append(s.order, key)
	}
	return b
}

func (s *Service) ensureAllowed(username string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.throttleFor(username)
	remaining := time.Until(b.LockedUntil)
	if remaining > 0 {
		return apperr.New(429, "TOO_MANY_ATTEMPTS", "errors.auth.rateLimited",
			map[string]any{"seconds": int(remaining/time.Second) + 1})
	}
	return nil
}

func (s *Service) recordFailure(username string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.throttleFor(username)
	b.Failures++
	if b.Failures >= 5 {
		exp := b.Failures - 5
		if exp > 20 {
			exp = 20
		}
		delay := 30 * (1 << exp)
		if delay > 300 {
			delay = 300
		}
		b.LockedUntil = time.Now().Add(time.Duration(delay) * time.Second)
	}
}

func (s *Service) resetThrottle(username string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.throttle[strings.ToLower(strings.TrimSpace(username))]; b != nil {
		b.Failures = 0
		b.LockedUntil = time.Time{}
	}
}

// EnsureThrottleAllowed exposes the login throttle check to share password
// attempts, which use a separate key namespace (share:<slug>).
func (s *Service) EnsureThrottleAllowed(key string) error { return s.ensureAllowed(key) }

// RecordThrottleFailure records one failed attempt for key.
func (s *Service) RecordThrottleFailure(key string) { s.recordFailure(key) }

// ResetThrottle clears failed attempts for key.
func (s *Service) ResetThrottle(key string) { s.resetThrottle(key) }

// GetMember loads a member by id.
func (s *Service) GetMember(ctx context.Context, id int64) (*Member, error) {
	row := s.DB.SQL.QueryRowContext(ctx, `
SELECT id, username, password_hash, nickname, status, token_version, last_login_at,
       allow_subscribe, allow_search, allow_direct_download, allow_video_download,
       all_libraries, content_age_limit, allow_unrated, last_locale
FROM member WHERE id = ?`, id)
	return scanMember(row)
}

// GetMemberByUsername loads a member with SQLite lower() matching.
func (s *Service) GetMemberByUsername(ctx context.Context, username string) (*Member, error) {
	row := s.DB.SQL.QueryRowContext(ctx, `
SELECT id, username, password_hash, nickname, status, token_version, last_login_at,
       allow_subscribe, allow_search, allow_direct_download, allow_video_download,
       all_libraries, content_age_limit, allow_unrated, last_locale
FROM member WHERE lower(username) = ?`, strings.ToLower(strings.TrimSpace(username)))
	return scanMember(row)
}

func scanMember(row *sql.Row) (*Member, error) {
	var m Member
	var lastLogin, lastLocale sql.NullString
	var age sql.NullInt64
	var allowSub, allowSearch, allowDirect, allowVideo, allLibs, allowUnrated int64
	err := row.Scan(&m.ID, &m.Username, &m.PasswordHash, &m.Nickname, &m.Status, &m.TokenVersion,
		&lastLogin, &allowSub, &allowSearch, &allowDirect, &allowVideo, &allLibs, &age,
		&allowUnrated, &lastLocale)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.AllowSubscribe = allowSub != 0
	m.AllowSearch = allowSearch != 0
	m.AllowDirectDownload = allowDirect != 0
	m.AllowVideoDownload = allowVideo != 0
	m.AllLibraries = allLibs != 0
	m.AllowUnrated = allowUnrated != 0
	if lastLogin.Valid {
		m.LastLoginAt = &lastLogin.String
	}
	if lastLocale.Valid {
		m.LastLocale = &lastLocale.String
	}
	if age.Valid {
		v := int(age.Int64)
		m.ContentAgeLimit = &v
	}
	return &m, nil
}

// Authenticate verifies credentials and returns an admin or member identity.
func (s *Service) Authenticate(ctx context.Context, username, password string) (admin *settings.AdminAccount, member *Member, err error) {
	if err := s.ensureAllowed(username); err != nil {
		return nil, nil, err
	}
	account, err := s.Store.GetAdmin(ctx)
	if err != nil {
		return nil, nil, err
	}
	if account.PasswordHash == "" {
		return nil, nil, apperr.BadRequest("errors.auth.setupRequired", nil)
	}
	if constantTimeStringEqual(username, account.Username) {
		if cryptox.VerifyPassword(password, account.PasswordHash) {
			s.resetThrottle(username)
			return &account, nil, nil
		}
		s.recordFailure(username)
		return nil, nil, apperr.Unauthorized("errors.auth.wrongPassword", nil)
	}
	m, err := s.GetMemberByUsername(ctx, username)
	if err != nil {
		return nil, nil, err
	}
	targetHash := account.PasswordHash
	if m != nil {
		targetHash = m.PasswordHash
	}
	ok := cryptox.VerifyPassword(password, targetHash)
	if m == nil || !ok {
		s.recordFailure(username)
		return nil, nil, apperr.Unauthorized("errors.auth.wrongPassword", nil)
	}
	if m.Status != "active" {
		return nil, nil, apperr.Unauthorized("errors.auth.accountDisabled", nil)
	}
	s.resetThrottle(username)
	now := settings.FormatDBTime(time.Now().UTC())
	if _, err := s.DB.SQL.ExecContext(ctx,
		"UPDATE member SET last_login_at = ?, updated_at = ? WHERE id = ?", now, now, m.ID,
	); err != nil {
		return nil, nil, err
	}
	m.LastLoginAt = &now
	return nil, m, nil
}

func constantTimeStringEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// clip mirrors login_devices._clip.
func clip(value string, limit int) string {
	trimmed := strings.TrimSpace(value)
	if len([]rune(trimmed)) > limit {
		trimmed = string([]rune(trimmed)[:limit])
	}
	return trimmed
}

// IssueWebSession creates a login_device row and returns the plaintext token.
func (s *Service) IssueWebSession(ctx context.Context, memberID int64, ttlSeconds int, userAgent, ip, locale string) (string, error) {
	now := time.Now().UTC()
	if _, err := s.DB.SQL.ExecContext(ctx,
		"DELETE FROM login_device WHERE expires_at IS NOT NULL AND expires_at <= ?",
		settings.FormatDBTime(now),
	); err != nil {
		return "", err
	}
	token, err := settings.TokenURLSafe(32)
	if err != nil {
		return "", err
	}
	token = TokenPrefix + token
	name := DescribeClient(userAgent, locale)
	if name == "" {
		name = i18n.T(locale, "player.watch.browser", nil)
	}
	if clipped := clip(name, 64); clipped != "" {
		name = clipped
	}
	expires := now.Add(time.Duration(ttlSeconds) * time.Second)
	var ua any
	if trimmed := clip(userAgent, 256); trimmed != "" {
		ua = trimmed
	}
	var ipVal any
	if strings.TrimSpace(ip) != "" {
		ipVal = ip
	}
	_, err = s.DB.SQL.ExecContext(ctx, `
INSERT INTO login_device
  (created_at, updated_at, member_id, kind, name, token_hash, scope,
   installation_id, client_version, platform, user_agent, last_seen_at, last_seen_ip,
   expires_at, push_stream)
VALUES (?, ?, ?, 'web', ?, ?, 'full', NULL, NULL, NULL, ?, ?, ?, ?, 0)
`, settings.FormatDBTime(now), settings.FormatDBTime(now), memberID, name, hashToken(token),
		ua, settings.FormatDBTime(now), ipVal, settings.FormatDBTime(expires))
	if err != nil {
		return "", err
	}
	return token, nil
}

// RevokeToken deletes the login_device row for a token plaintext.
func (s *Service) RevokeToken(ctx context.Context, token string) error {
	if !strings.HasPrefix(token, TokenPrefix) {
		return nil
	}
	_, err := s.DB.SQL.ExecContext(ctx, "DELETE FROM login_device WHERE token_hash = ?", hashToken(token))
	return err
}

// GetSessionSecret reads the signing secret.
func (s *Service) GetSessionSecret(ctx context.Context) (string, error) {
	return s.Store.GetSessionSecret(ctx)
}

// SignPayload signs obj with the session/accounts serializer.
func (s *Service) SignPayload(ctx context.Context, salt string, obj any) (string, error) {
	secret, err := s.GetSessionSecret(ctx)
	if err != nil {
		return "", err
	}
	return cryptox.NewURLSafeSerializer(secret, salt).Dumps(obj)
}

// ResolveDevice resolves a login_device token.
func (s *Service) ResolveDevice(ctx context.Context, token string) (*DeviceRef, *Member, bool, error) {
	var d DeviceRef
	var memberID int64
	var expires, locale, timezone sql.NullString
	err := s.DB.SQL.QueryRowContext(ctx, `
SELECT id, member_id, kind, name, scope, expires_at, locale, timezone
FROM login_device WHERE token_hash = ?`, hashToken(token),
	).Scan(&d.ID, &memberID, &d.Kind, &d.Name, &d.Scope, &expires, &locale, &timezone)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	if expires.Valid {
		t, err := settings.ParseDBTime(expires.String)
		if err != nil {
			return nil, nil, false, err
		}
		if !t.After(time.Now().UTC()) {
			return nil, nil, false, nil
		}
	}
	if locale.Valid {
		d.Locale = &locale.String
	}
	if timezone.Valid {
		d.Timezone = &timezone.String
	}
	if memberID == 0 {
		return &d, nil, true, nil
	}
	member, err := s.GetMember(ctx, memberID)
	if err != nil {
		return nil, nil, false, err
	}
	if member == nil || member.Status != "active" {
		return nil, nil, false, nil
	}
	return &d, member, true, nil
}

// Touch records device activity, throttled to one write per minute per device.
func (s *Service) Touch(ctx context.Context, device *DeviceRef, ip, userAgent string) error {
	if device == nil {
		return nil
	}
	s.mu.Lock()
	last, ok := s.touched[device.ID]
	if ok && time.Since(last) < 60*time.Second {
		s.mu.Unlock()
		return nil
	}
	s.touched[device.ID] = time.Now()
	s.mu.Unlock()
	now := settings.FormatDBTime(time.Now().UTC())
	var ipVal, uaVal any
	if strings.TrimSpace(ip) != "" {
		ipVal = ip
	}
	if clipped := clip(userAgent, 256); clipped != "" {
		uaVal = clipped
	}
	_, err := s.DB.SQL.ExecContext(ctx, `
UPDATE login_device
SET last_seen_at = ?,
    last_seen_ip = COALESCE(?, last_seen_ip),
    user_agent = COALESCE(?, user_agent)
WHERE id = ?`, now, ipVal, uaVal, device.ID)
	return err
}

// VerifyBearerDeviceToken resolves a login-device token presented as a Bearer
// credential on business routes (App, CLI, paired devices).
func (s *Service) VerifyBearerDeviceToken(ctx context.Context, token, ip, userAgent string, touch bool) (*Principal, error) {
	if token == "" {
		return nil, apperr.Unauthorized("errors.auth.deviceTokenInvalid", nil)
	}
	device, member, ok, err := s.ResolveDevice(ctx, token)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apperr.Unauthorized("errors.auth.deviceTokenInvalid", nil)
	}
	if touch {
		if err := s.Touch(ctx, device, ip, userAgent); err != nil {
			return nil, err
		}
	}
	if member == nil {
		admin, err := s.Store.GetAdmin(ctx)
		if err != nil {
			return nil, err
		}
		return &Principal{Kind: "admin", Name: admin.Username, IsAdmin: true, Device: device}, nil
	}
	return &Principal{Kind: "member", Name: member.Username, MemberID: member.ID, Member: member, Device: device}, nil
}

// VerifyLegacySession verifies a pre-device itsdangerous session cookie.
func (s *Service) VerifyLegacySession(ctx context.Context, token string) (*Principal, error) {
	secret, err := s.GetSessionSecret(ctx)
	if err != nil {
		return nil, err
	}
	serializer := cryptox.NewURLSafeSerializer(secret, SessionSalt)
	var payload map[string]any
	if err := serializer.Loads(token, &payload); err != nil {
		return nil, apperr.Unauthorized("errors.auth.sessionInvalid", nil)
	}
	if payload == nil {
		return nil, apperr.Unauthorized("errors.auth.sessionExpired", nil)
	}
	exp := int64(numberValue(payload["exp"]))
	if exp < time.Now().Unix() {
		return nil, apperr.Unauthorized("errors.auth.sessionExpired", nil)
	}
	if k, _ := payload["k"].(string); k != "member" {
		name := ""
		if u, ok := payload["u"]; ok && u != nil {
			name = valueString(u)
		}
		return &Principal{Kind: "admin", Name: name, IsAdmin: true, Legacy: true}, nil
	}
	memberID := int64(numberValue(payload["mid"]))
	member, err := s.GetMember(ctx, memberID)
	if err != nil {
		return nil, err
	}
	if member == nil || member.Status != "active" {
		return nil, apperr.Unauthorized("errors.auth.sessionRevoked", nil)
	}
	ver := int64(-1)
	if raw, ok := payload["ver"]; ok && raw != nil {
		ver = int64(numberValue(raw))
	}
	if ver != member.TokenVersion {
		return nil, apperr.Unauthorized("errors.auth.sessionRevoked", nil)
	}
	return &Principal{Kind: "member", Name: member.Username, MemberID: member.ID, Member: member, Legacy: true}, nil
}

// VerifyCookieToken mirrors verify_cookie_token.
func (s *Service) VerifyCookieToken(ctx context.Context, token, ip, userAgent string, touch bool) (*Principal, error) {
	if token == "" {
		return nil, apperr.Unauthorized("errors.auth.signInRequired", nil)
	}
	if !strings.HasPrefix(token, TokenPrefix) {
		return s.VerifyLegacySession(ctx, token)
	}
	device, member, ok, err := s.ResolveDevice(ctx, token)
	if err != nil {
		return nil, err
	}
	if !ok || device.Kind != "web" {
		return nil, apperr.Unauthorized("errors.auth.sessionRevoked", nil)
	}
	if touch {
		if err := s.Touch(ctx, device, ip, userAgent); err != nil {
			return nil, err
		}
	}
	if member == nil {
		admin, err := s.Store.GetAdmin(ctx)
		if err != nil {
			return nil, err
		}
		return &Principal{Kind: "admin", Name: admin.Username, IsAdmin: true, Device: device}, nil
	}
	return &Principal{Kind: "member", Name: member.Username, MemberID: member.ID, Member: member, Device: device}, nil
}

func numberValue(v any) float64 {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case float64:
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	default:
		return 0
	}
}

func valueString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return ""
	}
}

// LegacySessionToken builds an itsdangerous session token (used by tests and
// the differential harness). Field order mirrors Python dict insertion order.
func LegacySessionToken(secret, username string, exp int64) (string, error) {
	payload := struct {
		U   string `json:"u"`
		Exp int64  `json:"exp"`
	}{U: username, Exp: exp}
	return cryptox.NewURLSafeSerializer(secret, SessionSalt).Dumps(payload)
}

// AccountsToken encodes the browser account bag.
func (s *Service) AccountsToken(ctx context.Context, accounts []SavedAccount) (string, error) {
	limit := len(accounts)
	if limit > MaxSavedAccounts {
		limit = MaxSavedAccounts
	}
	tokens := make([]string, 0, limit)
	for _, a := range accounts[:limit] {
		tokens = append(tokens, a.Token)
	}
	payload := struct {
		T []string `json:"t"`
	}{T: tokens}
	return s.SignPayload(ctx, AccountsSalt, payload)
}

func (s *Service) decodeSavedTokens(ctx context.Context, accountsCookie string) ([]string, error) {
	if accountsCookie == "" {
		return nil, nil
	}
	secret, err := s.GetSessionSecret(ctx)
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	if err := cryptox.NewURLSafeSerializer(secret, AccountsSalt).Loads(accountsCookie, &payload); err != nil {
		return nil, nil
	}
	raw, ok := payload["t"].([]any)
	if !ok {
		return nil, nil
	}
	var tokens []string
	for _, item := range raw {
		if s, ok := item.(string); ok && s != "" {
			tokens = append(tokens, s)
		}
	}
	return tokens, nil
}

// ResolveSavedAccounts mirrors resolve_saved_accounts.
func (s *Service) ResolveSavedAccounts(ctx context.Context, accountsCookie, activeToken, ip, userAgent string) ([]SavedAccount, error) {
	tokens, err := s.decodeSavedTokens(ctx, accountsCookie)
	if err != nil {
		return nil, err
	}
	candidates := make([]string, 0, 1+len(tokens))
	if activeToken != "" {
		candidates = append(candidates, activeToken)
	}
	candidates = append(candidates, tokens...)
	seen := map[string]bool{}
	var result []SavedAccount
	for _, token := range candidates {
		principal, err := s.VerifyCookieToken(ctx, token, ip, userAgent, false)
		if err != nil {
			var appErr *apperr.Error
			if errors.As(err, &appErr) {
				continue
			}
			return nil, err
		}
		key := AccountKey(principal)
		if seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, SavedAccount{Token: token, Principal: principal})
		if len(result) >= MaxSavedAccounts {
			break
		}
	}
	return result, nil
}

// AccountKey mirrors account_key.
func AccountKey(p *Principal) string {
	if p.Kind == "member" && p.Member != nil {
		return "member:" + strconv.FormatInt(p.MemberID, 10)
	}
	return "admin"
}

// MergeSavedAccount mirrors merge_saved_account.
func MergeSavedAccount(accounts []SavedAccount, token string, principal *Principal) []SavedAccount {
	key := AccountKey(principal)
	merged := []SavedAccount{{Token: token, Principal: principal}}
	for _, a := range accounts {
		if AccountKey(a.Principal) == key {
			continue
		}
		merged = append(merged, a)
	}
	if len(merged) > MaxSavedAccounts {
		merged = merged[:MaxSavedAccounts]
	}
	return merged
}

// RecordRequestLanguage mirrors record_request_language.
func (s *Service) RecordRequestLanguage(ctx context.Context, p *Principal, locale, timezone string) error {
	if !p.Interactive() {
		return nil
	}
	tz := ""
	if timezone != "" && len(timezone) <= 64 {
		if _, err := time.LoadLocation(timezone); err == nil {
			tz = timezone
		}
	}
	deviceChanged := p.Device != nil && (p.Device.Locale == nil || *p.Device.Locale != locale ||
		(tz != "" && (p.Device.Timezone == nil || *p.Device.Timezone != tz)))
	memberChanged := p.Member != nil && (p.Member.LastLocale == nil || *p.Member.LastLocale != locale)
	if deviceChanged || memberChanged {
		if deviceChanged {
			if tz != "" {
				_, err := s.DB.SQL.ExecContext(ctx, "UPDATE login_device SET locale = ?, timezone = ? WHERE id = ?", locale, tz, p.Device.ID)
				if err != nil {
					return err
				}
			} else {
				_, err := s.DB.SQL.ExecContext(ctx, "UPDATE login_device SET locale = ? WHERE id = ?", locale, p.Device.ID)
				if err != nil {
					return err
				}
			}
			p.Device.Locale = &locale
			if tz != "" {
				p.Device.Timezone = &tz
			}
		}
		if memberChanged {
			if _, err := s.DB.SQL.ExecContext(ctx, "UPDATE member SET last_locale = ? WHERE id = ?", locale, p.MemberID); err != nil {
				return err
			}
			p.Member.LastLocale = &locale
		}
	}
	if p.Kind == "admin" {
		current, err := s.Store.GetAdminLocale(ctx)
		if err != nil {
			return err
		}
		if current.LastLocale == nil || *current.LastLocale != locale {
			if err := s.Store.SetAdminLocale(ctx, locale); err != nil {
				return err
			}
		}
	}
	return nil
}

var (
	appUAPattern      = regexp.MustCompile(`MovieClaw-(iOS|tvOS|macOS|AndroidTV|Android|HarmonyOS)/([0-9A-Za-z._+-]+)`)
	appSysPattern     = regexp.MustCompile(`\b(iOS|iPadOS|tvOS|macOS|Android) ([0-9.]+)`)
	harmonySysPattern = regexp.MustCompile(`\b(OpenHarmony|HarmonyOS)[- ]([0-9.]+)`)
	appModelPattern   = regexp.MustCompile(`MovieClaw-[^/]+/\S+ \(([^;)]+);`)
)

var appClients = map[string][2]string{
	"iOS":       {"MovieClaw iOS", "iPhone"},
	"tvOS":      {"MovieClaw Apple TV", "Apple TV"},
	"macOS":     {"MovieClaw Mac", "Mac"},
	"Android":   {"MovieClaw Android", "Android"},
	"AndroidTV": {"MovieClaw Android TV", "Android TV"},
	"HarmonyOS": {"MovieClaw HarmonyOS", "HarmonyOS"},
}

var browsers = [][2]string{{"Edg/", "Edge"}, {"OPR/", "Opera"}, {"Firefox/", "Firefox"}, {"Chrome/", "Chrome"}, {"Safari/", "Safari"}}
var platforms = [][2]string{{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"}, {"Windows", "Windows"}, {"Macintosh", "macOS"}, {"CrOS", "ChromeOS"}, {"Linux", "Linux"}}

// DescribeUserAgent mirrors describe_user_agent.
func DescribeUserAgent(userAgent, locale string) string {
	browser := ""
	for _, b := range browsers {
		if strings.Contains(userAgent, b[0]) {
			browser = b[1]
			break
		}
	}
	if browser == "" {
		browser = i18n.T(locale, "player.watch.browser", nil)
	}
	platform := ""
	for _, p := range platforms {
		if strings.Contains(userAgent, p[0]) {
			platform = p[1]
			break
		}
	}
	if platform != "" {
		return browser + " · " + platform
	}
	return browser
}

// DescribeClient mirrors describe_client / web_client_info.
func DescribeClient(userAgent, locale string) string {
	m := appUAPattern.FindStringSubmatch(userAgent)
	if m == nil {
		return DescribeUserAgent(userAgent, locale)
	}
	platform := m[1]
	version := m[2]
	names := appClients[platform]
	clientName, device := names[0], names[1]
	if platform == "iOS" {
		for _, p := range platforms {
			if strings.Contains(userAgent, p[0]) {
				device = p[1]
				break
			}
		}
	} else if strings.HasPrefix(platform, "Android") || platform == "HarmonyOS" {
		if model := appModelPattern.FindStringSubmatch(userAgent); model != nil && strings.TrimSpace(model[1]) != "" {
			device = strings.TrimSpace(model[1])
		}
	}
	var osName, sysVersion string
	if sys := appSysPattern.FindStringSubmatch(userAgent); sys != nil {
		osName, sysVersion = sys[1], sys[2]
	} else if sys := harmonySysPattern.FindStringSubmatch(userAgent); sys != nil {
		osName = sys[1]
		if osName == "OpenHarmony" {
			osName = "HarmonyOS"
		}
		sysVersion = sys[2]
	}
	if osName != "" {
		osLabel := osName + " " + sysVersion
		if device == osName {
			device = osLabel
		} else {
			device = device + " · " + osLabel
		}
	}
	if version != "" {
		return clientName + " · " + device
	}
	return device
}
