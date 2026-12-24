package httpapi

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	pushChannelsNamespace = "push.channels"
	pushCloudNamespace    = "cloud"
	pushOfficialID        = "official"
	pushOfficialTopic     = "io.movieclaw.app"
	pushSupportedProtocol = 1
	pushOutboxMaxPending  = 200
	pushOutboxRetention   = 7 * 24 * time.Hour
	pushStaleRegistration = 7 * 24 * time.Hour
	pushImageSalt         = "movieclaw.push.image.v1"
	pushImageTTLSec       = 7 * 24 * 3600
)

var (
	pushKeyIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
	pushTokenPattern = regexp.MustCompile(`^[0-9a-fA-F]{32,400}$`)
	pushTopicPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,154}$`)
)

type pushRelayInfo struct {
	Protocol     int            `json:"protocol"`
	Software     string         `json:"software"`
	Aud          string         `json:"aud"`
	Topics       []string       `json:"topics"`
	Environments []string       `json:"environments"`
	Types        []string       `json:"types"`
	AuthMode     string         `json:"auth_mode"`
	MaxBatch     int            `json:"max_batch"`
	Limits       map[string]int `json:"limits"`
	FetchedAt    *string        `json:"fetched_at"`
}

type pushRelaySetting struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	URL       string         `json:"url"`
	Token     string         `json:"token"`
	Enabled   bool           `json:"enabled"`
	Info      *pushRelayInfo `json:"info"`
	CreatedAt *string        `json:"created_at"`
}

type pushChannelsSetting struct {
	OfficialEnabled bool               `json:"official_enabled"`
	OfficialInfo    *pushRelayInfo     `json:"official_info"`
	Relays          []pushRelaySetting `json:"relays"`
	CollapseKey     string             `json:"collapse_key"`
}

type pushCloudConfig struct {
	Connected          bool
	Pairing            bool
	InstanceName       string
	AccessToken        string
	Scopes             []string
	UnsupportedMessage string
	Endpoints          []string
	Limits             map[string]int
}

type pushChannel struct {
	ID            string
	Kind          string
	Name          string
	Enabled       bool
	URLs          []string
	Bearer        string
	Info          *pushRelayInfo
	LAN           bool
	Usable        bool
	Problem       string
	ProblemKey    string
	ProblemParams map[string]any
	TokenHint     *string
}

func (c pushChannel) topics() []string {
	if c.Info != nil && len(c.Info.Topics) > 0 {
		return append([]string(nil), c.Info.Topics...)
	}
	if c.Kind == "official" {
		return []string{pushOfficialTopic}
	}
	return []string{}
}

func (c pushChannel) supports(topic, pushType string) bool {
	found := false
	for _, t := range c.topics() {
		if t == topic {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	if c.Info != nil && len(c.Info.Types) > 0 {
		ok := false
		for _, t := range c.Info.Types {
			if t == pushType {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func (c pushChannel) maxBatch() int {
	if c.Info == nil || c.Info.MaxBatch <= 0 {
		return 100
	}
	if c.Info.MaxBatch > 100 {
		return 100
	}
	return c.Info.MaxBatch
}

type pushDeviceBlock struct {
	Until         time.Time
	Message       string
	MessageKey    string
	MessageParams map[string]any
}

type pushChannelRuntime struct {
	LastSuccessAt        *time.Time
	LastError            string
	LastErrorAt          *time.Time
	ConsecutiveFailures  int
	Unreachable          bool
	Quota                map[string]any
	BlockedUntil         *time.Time
	BlockedMessage       string
	BlockedMessageKey    string
	BlockedMessageParams map[string]any
	DeviceBlocks         map[string]pushDeviceBlock
}

type pushRuntimeState struct {
	LastSuccessAt        *time.Time
	LastError            string
	ConsecutiveFailures  int
	Quota                map[string]any
	Blocked              bool
	BlockedMessage       string
	BlockedMessageKey    string
	BlockedMessageParams map[string]any
}

var (
	pushRuntimeMu sync.Mutex
	pushRuntime   = map[string]*pushChannelRuntime{}
)

func pushRuntimeFor(id string) *pushChannelRuntime {
	pushRuntimeMu.Lock()
	defer pushRuntimeMu.Unlock()
	rt := pushRuntime[id]
	if rt == nil {
		rt = &pushChannelRuntime{}
		pushRuntime[id] = rt
	}
	return rt
}

func pushRuntimeStateFor(id string) pushRuntimeState {
	pushRuntimeMu.Lock()
	defer pushRuntimeMu.Unlock()
	rt := pushRuntime[id]
	if rt == nil {
		return pushRuntimeState{}
	}
	blocked := rt.BlockedUntil != nil && rt.BlockedUntil.After(time.Now().UTC())
	return pushRuntimeState{
		LastSuccessAt:        rt.LastSuccessAt,
		LastError:            rt.LastError,
		ConsecutiveFailures:  rt.ConsecutiveFailures,
		Quota:                rt.Quota,
		Blocked:              blocked,
		BlockedMessage:       rt.BlockedMessage,
		BlockedMessageKey:    rt.BlockedMessageKey,
		BlockedMessageParams: rt.BlockedMessageParams,
	}
}

func (rt *pushChannelRuntime) recordSuccess(quota map[string]any) {
	pushRuntimeMu.Lock()
	defer pushRuntimeMu.Unlock()
	now := time.Now().UTC()
	rt.LastSuccessAt = &now
	rt.ConsecutiveFailures = 0
	rt.LastError = ""
	rt.Unreachable = false
	rt.Quota = quota
}

func (rt *pushChannelRuntime) recordFailure(msg string, unreachable bool) {
	pushRuntimeMu.Lock()
	defer pushRuntimeMu.Unlock()
	now := time.Now().UTC()
	rt.ConsecutiveFailures++
	rt.LastError = msg
	rt.LastErrorAt = &now
	rt.Unreachable = unreachable
}

func (rt *pushChannelRuntime) blocked() bool {
	pushRuntimeMu.Lock()
	defer pushRuntimeMu.Unlock()
	return rt.BlockedUntil != nil && rt.BlockedUntil.After(time.Now().UTC())
}

func (rt *pushChannelRuntime) blockedState() (bool, string, string, map[string]any) {
	pushRuntimeMu.Lock()
	defer pushRuntimeMu.Unlock()
	if rt.BlockedUntil == nil || !rt.BlockedUntil.After(time.Now().UTC()) {
		return false, "", "", nil
	}
	return true, rt.BlockedMessage, rt.BlockedMessageKey, rt.BlockedMessageParams
}

func (rt *pushChannelRuntime) blockChannel(until time.Time, msg, key string, params map[string]any) {
	pushRuntimeMu.Lock()
	defer pushRuntimeMu.Unlock()
	u := until
	rt.BlockedUntil = &u
	rt.BlockedMessage = msg
	rt.BlockedMessageKey = key
	rt.BlockedMessageParams = params
}

func (rt *pushChannelRuntime) deviceBlock(token string) (bool, string, string, map[string]any) {
	pushRuntimeMu.Lock()
	defer pushRuntimeMu.Unlock()
	if rt.DeviceBlocks == nil {
		return false, "", "", nil
	}
	entry, ok := rt.DeviceBlocks[token]
	if !ok {
		return false, "", "", nil
	}
	if !entry.Until.After(time.Now().UTC()) {
		delete(rt.DeviceBlocks, token)
		return false, "", "", nil
	}
	return true, entry.Message, entry.MessageKey, entry.MessageParams
}

func (rt *pushChannelRuntime) blockDevice(token string, until time.Time, msg, key string, params map[string]any) {
	pushRuntimeMu.Lock()
	defer pushRuntimeMu.Unlock()
	if rt.DeviceBlocks == nil {
		rt.DeviceBlocks = map[string]pushDeviceBlock{}
	}
	rt.DeviceBlocks[token] = pushDeviceBlock{
		Until: until, Message: msg, MessageKey: key, MessageParams: params,
	}
}

func pushResetRuntime() {
	pushRuntimeMu.Lock()
	defer pushRuntimeMu.Unlock()
	pushRuntime = map[string]*pushChannelRuntime{}
}

func pushIsEncrypted(value string) bool { return strings.HasPrefix(value, "enc::") }

func (a *App) loadPushChannels(ctx context.Context) (pushChannelsSetting, error) {
	cfg := pushChannelsSetting{OfficialEnabled: true, Relays: []pushRelaySetting{}}
	raw, ok, err := a.Store.GetRaw(ctx, pushChannelsNamespace)
	if err != nil || !ok {
		return cfg, err
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return cfg, nil
	}
	if cfg.Relays == nil {
		cfg.Relays = []pushRelaySetting{}
	}
	for i := range cfg.Relays {
		tok := cfg.Relays[i].Token
		if tok != "" && pushIsEncrypted(tok) {
			if plain, derr := a.Box.Decrypt(tok); derr == nil {
				cfg.Relays[i].Token = plain
			}
		}
	}
	return cfg, nil
}

func (a *App) savePushChannels(ctx context.Context, cfg pushChannelsSetting) error {
	stored := cfg
	stored.Relays = make([]pushRelaySetting, len(cfg.Relays))
	for i, r := range cfg.Relays {
		r.Token = strings.TrimSpace(r.Token)
		if r.Token != "" && !pushIsEncrypted(r.Token) {
			enc, err := a.Box.Encrypt(r.Token)
			if err != nil {
				return err
			}
			r.Token = enc
		}
		stored.Relays[i] = r
	}
	raw, err := pyjson.Spaced(stored)
	if err != nil {
		return err
	}
	return a.Store.SetRaw(ctx, pushChannelsNamespace, string(raw))
}

func (a *App) loadPushCloud(ctx context.Context) pushCloudConfig {
	cfg := pushCloudConfig{Limits: map[string]int{}}
	raw, ok, err := a.Store.GetRaw(ctx, pushCloudNamespace)
	if err != nil || !ok {
		return cfg
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return cfg
	}
	secret, _ := obj["instance_secret"].(string)
	instanceID, _ := obj["instance_id"].(string)
	cfg.Connected = secret != "" && instanceID != ""
	cfg.InstanceName, _ = obj["instance_name"].(string)
	cfg.AccessToken, _ = obj["access_token"].(string)
	cfg.UnsupportedMessage, _ = obj["unsupported_message"].(string)
	if scopes, ok := obj["scopes"].([]any); ok {
		for _, s := range scopes {
			if str, ok := s.(string); ok {
				cfg.Scopes = append(cfg.Scopes, str)
			}
		}
	}
	if limits, ok := obj["limits"].(map[string]any); ok {
		for k, v := range limits {
			if n, ok := decodeJSONNumberInt(v); ok {
				cfg.Limits[k] = int(n)
			}
		}
	}
	if disc, ok := obj["discovery"].(map[string]any); ok {
		if eps, ok := disc["push_endpoints"].([]any); ok {
			for _, e := range eps {
				if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
					cfg.Endpoints = append(cfg.Endpoints, s)
				}
			}
		}
	}
	return cfg
}

func pushNeedsToken(authMode string) bool {
	return authMode != "none" && authMode != "issuer" && authMode != ""
}

func pushMaskToken(token string) *string {
	if token == "" {
		return nil
	}
	parts := strings.SplitN(token, "_", 3)
	if len(parts) == 3 && parts[0] == "mcpush" {
		head := parts[1]
		if len(head) > 4 {
			head = head[:4]
		}
		v := "mcpush_" + head + "…"
		return &v
	}
	runes := []rune(token)
	if len(runes) > 4 {
		runes = runes[:4]
	}
	v := string(runes) + "…"
	return &v
}

func pushPopulateI18nError(locale, key string, params map[string]any) string {
	return i18n.T(locale, key, params)
}

// loadPushChannelList builds the official + custom channel list.
func (a *App) loadPushChannelList(ctx context.Context, locale string) ([]pushChannel, pushCloudConfig, error) {
	cloud := a.loadPushCloud(ctx)
	config, err := a.loadPushChannels(ctx)
	if err != nil {
		return nil, cloud, err
	}
	var problemKey string
	var problemParams map[string]any
	authMode := ""
	if config.OfficialInfo != nil {
		authMode = config.OfficialInfo.AuthMode
	}
	openRelay := authMode == "none"
	connected := cloud.Connected
	bearer := cloud.AccessToken
	switch {
	case !connected:
		if cloud.Pairing {
			problemKey = "push.channels.connecting"
		} else {
			problemKey = "push.channels.disconnected"
		}
	case openRelay:
		if len(cloud.Endpoints) == 0 {
			problemKey = "push.channels.noEndpoints"
		}
	case cloud.UnsupportedMessage != "":
		problemKey = ""
	case !pushStrInSlice("push", cloud.Scopes):
		problemKey = "push.channels.noScope"
	case bearer == "":
		problemKey = "push.channels.expired"
	case len(cloud.Endpoints) == 0:
		problemKey = "push.channels.noEndpoints"
	}
	problem := ""
	if problemKey != "" {
		problem = pushPopulateI18nError(locale, problemKey, problemParams)
	} else if cloud.UnsupportedMessage != "" {
		problem = cloud.UnsupportedMessage
	}
	urls := []string{}
	if connected {
		urls = append(urls, cloud.Endpoints...)
	}
	official := pushChannel{
		ID:            pushOfficialID,
		Kind:          "official",
		Name:          i18n.T(locale, "push.channels.official", nil),
		Enabled:       config.OfficialEnabled,
		URLs:          urls,
		Bearer:        bearer,
		Info:          config.OfficialInfo,
		LAN:           false,
		Usable:        config.OfficialEnabled && problemKey == "" && cloud.UnsupportedMessage == "",
		Problem:       problem,
		ProblemKey:    problemKey,
		ProblemParams: problemParams,
	}
	if openRelay {
		official.Bearer = ""
	}
	channels := []pushChannel{official}
	for _, r := range config.Relays {
		relayInfo := r.Info
		var rk string
		var rp map[string]any
		switch {
		case relayInfo == nil:
			rk = "push.relay.neverConnected"
		case relayInfo.Protocol != pushSupportedProtocol:
			rk = "push.relay.protocol"
			rp = map[string]any{"version": relayInfo.Protocol, "supported": pushSupportedProtocol}
		case relayInfo.AuthMode == "issuer":
			rk = "push.relay.issuerUse"
		case pushNeedsToken(relayInfo.AuthMode) && r.Token == "":
			rk = "push.relay.missingToken"
		}
		rtext := ""
		if rk != "" {
			rtext = i18n.T(locale, rk, rp)
		}
		bearer := ""
		if relayInfo == nil || relayInfo.AuthMode != "none" {
			bearer = r.Token
		}
		name := r.Name
		if name == "" {
			name = r.URL
		}
		channels = append(channels, pushChannel{
			ID:            r.ID,
			Kind:          "custom",
			Name:          name,
			Enabled:       r.Enabled,
			URLs:          []string{r.URL},
			Bearer:        bearer,
			Info:          relayInfo,
			LAN:           true,
			Usable:        r.Enabled && rk == "",
			Problem:       rtext,
			ProblemKey:    rk,
			ProblemParams: rp,
			TokenHint:     pushMaskToken(r.Token),
		})
	}
	return channels, cloud, nil
}

func pushStrInSlice(v string, list []string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func pushRouteChannels(channels []pushChannel, topic, pushType string) []pushChannel {
	var out []pushChannel
	for _, c := range channels {
		if c.Usable && c.supports(topic, pushType) {
			out = append(out, c)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Headers / registered devices
// ---------------------------------------------------------------------------

type pushDeviceRow struct {
	ID               int64
	MemberID         int64
	Kind             string
	Name             string
	ClientVersion    sql.NullString
	PushToken        sql.NullString
	PushTopic        sql.NullString
	PushEnvironment  sql.NullString
	PushTypes        sql.NullString
	PushKeyID        sql.NullString
	PushKey          sql.NullString
	PushPermission   sql.NullString
	PushProblem      sql.NullString
	PushRegisteredAt sql.NullString
	PushStream       bool
	Locale           sql.NullString
	Timezone         sql.NullString
}

const pushDeviceColumns = `id, member_id, kind, name, client_version, push_token, push_topic,
	push_environment, push_types, push_key_id, push_key, push_permission, push_problem,
	push_registered_at, push_stream, locale, timezone`

func scanPushDevice(scanner interface{ Scan(...any) error }) (*pushDeviceRow, error) {
	var d pushDeviceRow
	var stream int64
	err := scanner.Scan(&d.ID, &d.MemberID, &d.Kind, &d.Name, &d.ClientVersion,
		&d.PushToken, &d.PushTopic, &d.PushEnvironment, &d.PushTypes, &d.PushKeyID,
		&d.PushKey, &d.PushPermission, &d.PushProblem, &d.PushRegisteredAt,
		&stream, &d.Locale, &d.Timezone)
	if err != nil {
		return nil, err
	}
	d.PushStream = stream != 0
	return &d, nil
}

func (d *pushDeviceRow) token() string {
	if !d.PushToken.Valid {
		return ""
	}
	return d.PushToken.String
}

func (d *pushDeviceRow) topic() string {
	if !d.PushTopic.Valid {
		return ""
	}
	return d.PushTopic.String
}

func (d *pushDeviceRow) permission() string {
	if !d.PushPermission.Valid {
		return ""
	}
	return d.PushPermission.String
}

func (d *pushDeviceRow) problem() string {
	if !d.PushProblem.Valid {
		return ""
	}
	return d.PushProblem.String
}

func (d *pushDeviceRow) environment() string {
	if !d.PushEnvironment.Valid {
		return ""
	}
	return d.PushEnvironment.String
}

func (d *pushDeviceRow) registeredAt() time.Time {
	if !d.PushRegisteredAt.Valid || strings.TrimSpace(d.PushRegisteredAt.String) == "" {
		return time.Unix(0, 0).UTC()
	}
	if t, err := settings.ParseDBTime(d.PushRegisteredAt.String); err == nil {
		return t
	}
	return time.Unix(0, 0).UTC()
}

func (d *pushDeviceRow) types() []string {
	if !d.PushTypes.Valid || strings.TrimSpace(d.PushTypes.String) == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(d.PushTypes.String), &out); err != nil {
		return nil
	}
	return out
}

func (a *App) pushDeviceByID(ctx context.Context, id int64) (*pushDeviceRow, error) {
	row := a.DB.SQL.QueryRowContext(ctx, "SELECT "+pushDeviceColumns+" FROM login_device WHERE id = ?", id)
	d, err := scanPushDevice(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return d, err
}

func (a *App) pushDevicesByMember(ctx context.Context, memberID int64) ([]*pushDeviceRow, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT "+pushDeviceColumns+` FROM login_device
		WHERE member_id = ? AND kind IN ('ios','android') ORDER BY id`, memberID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*pushDeviceRow
	for rows.Next() {
		d, err := scanPushDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (a *App) pushRegisteredDevices(ctx context.Context, memberID *int64) ([]*pushDeviceRow, error) {
	query := "SELECT " + pushDeviceColumns + ` FROM login_device
		WHERE push_token IS NOT NULL AND kind IN ('ios','android')`
	var args []any
	if memberID != nil {
		query += " AND member_id = ?"
		args = append(args, *memberID)
	}
	query += " ORDER BY id"
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*pushDeviceRow
	for rows.Next() {
		d, err := scanPushDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (a *App) pushStreamDevices(ctx context.Context, memberID int64) ([]*pushDeviceRow, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT "+pushDeviceColumns+` FROM login_device
		WHERE push_stream = 1 AND kind = 'android' AND member_id = ? ORDER BY id`, memberID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*pushDeviceRow
	for rows.Next() {
		d, err := scanPushDevice(rows)
		if err != nil {
			return nil, err
		}
		if d.permission() != "denied" {
			out = append(out, d)
		}
	}
	return out, rows.Err()
}

func pushDeviceStatus(d *pushDeviceRow, channels []pushChannel, locale string) (string, string, string) {
	if d.token() == "" && d.problem() == "unsupported_build" {
		return "unsupported_build", i18n.T(locale, "auth.devicePush.unsupportedBuild", nil), ""
	}
	if d.permission() == "denied" {
		return "permission_denied", i18n.T(locale, "auth.devicePush.permissionDenied", nil), ""
	}
	if d.PushStream {
		return "ok", i18n.T(locale, "auth.devicePush.ready", nil), i18n.T(locale, "auth.devicePush.realtime", nil)
	}
	if d.token() == "" || d.topic() == "" {
		return "not_registered", i18n.T(locale, "auth.devicePush.notRegistered", nil), ""
	}
	if d.problem() == "bad_token" {
		return "bad_token", i18n.T(locale, "auth.devicePush.badToken", nil), ""
	}
	candidates := pushRouteChannels(channels, d.topic(), "alert")
	if len(candidates) == 0 {
		return "no_channel", i18n.T(locale, "auth.devicePush.noChannel", nil), ""
	}
	channel := candidates[0]
	name := channel.Name
	if channel.Kind == "official" {
		name = i18n.T(locale, "push.channels.official", nil)
	}
	return "ok", i18n.T(locale, "auth.devicePush.ready", nil), name
}

// ---------------------------------------------------------------------------
// Preference rows and event specs
// ---------------------------------------------------------------------------

type pushEventSpec struct {
	Key       string
	TitleKey  string
	DescKey   string
	GroupKey  string
	Default   bool
	AdminOnly bool
}

var pushEventSpecs = []pushEventSpec{
	{"subscription.fulfilled", "notify.preferences.importedTitle", "notify.preferences.importedDescription", "notify.groups.subscriptions", true, false},
	{"subscription.download_started", "notify.preferences.startedTitle", "notify.preferences.startedDescription", "notify.groups.subscriptions", false, false},
	{"subscription.identity_skipped", "notify.preferences.identitySkippedTitle", "notify.preferences.identitySkippedDescription", "notify.groups.subscriptions", true, false},
	{"subscription.awaiting_subtitles", "notify.preferences.subtitlesTitle", "notify.preferences.subtitlesDescription", "notify.groups.subscriptions", true, false},
	{"subscription.upgraded", "notify.preferences.upgradedTitle", "notify.preferences.upgradedDescription", "notify.groups.subscriptions", false, false},
	{"subscription.completed", "notify.preferences.completedTitle", "notify.preferences.completedDescription", "notify.groups.subscriptions", true, false},
	{"subscription.download_stuck", "notify.preferences.stuckTitle", "notify.preferences.stuckDescription", "notify.groups.subscriptions", true, false},
	{"subscription.more_episodes", "notify.preferences.moreEpisodesTitle", "notify.preferences.moreEpisodesDescription", "notify.groups.subscriptions", true, false},
	{"library.items.arrived", "notify.preferences.libraryArrivedTitle", "notify.preferences.libraryArrivedDescription", "notify.groups.library", false, false},
	{"account.device.signed_in", "notify.preferences.deviceSignedInTitle", "notify.preferences.deviceSignedInDescription", "notify.groups.security", true, false},
	{"system.alert.raised", "notify.preferences.alertRaisedTitle", "notify.preferences.alertRaisedDescription", "notify.groups.admin", true, true},
	{"system.alert.resolved", "notify.preferences.alertResolvedTitle", "notify.preferences.alertResolvedDescription", "notify.groups.admin", true, true},
	{"system.update.available", "notify.preferences.updateTitle", "notify.preferences.updateDescription", "notify.groups.admin", true, true},
	{"system.tip.suggested", "notify.preferences.tipTitle", "notify.preferences.tipDescription", "notify.groups.admin", true, true},
	{"agent.run.finished", "notify.preferences.agentFinishedTitle", "notify.preferences.agentFinishedDescription", "notify.groups.agent", true, true},
}

var pushLegacyKeys = map[string]string{
	"imported":         "subscription.fulfilled",
	"download_started": "subscription.download_started",
	"identity_skipped": "subscription.identity_skipped",
	"upgraded":         "subscription.upgraded",
	"library_new":      "library.items.arrived",
	"new_device":       "account.device.signed_in",
	"system_alert":     "system.alert.raised",
	"new_version":      "system.update.available",
	"usage_tip":        "system.tip.suggested",
}

func pushEventsFor(isAdmin bool) []pushEventSpec {
	var out []pushEventSpec
	for _, e := range pushEventSpecs {
		if isAdmin || !e.AdminOnly {
			out = append(out, e)
		}
	}
	return out
}

type pushPreferenceRow struct {
	ID            int64
	Events        map[string]bool
	LibraryIDs    []int64
	HasLibraryIDs bool
	Muted         []int64
}

func parsePushIntList(raw sql.NullString) []int64 {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" || strings.TrimSpace(raw.String) == "null" {
		return nil
	}
	var arr []any
	if err := json.Unmarshal([]byte(raw.String), &arr); err != nil {
		return nil
	}
	var out []int64
	for _, v := range arr {
		if n, ok := decodeJSONNumberInt(v); ok {
			out = append(out, n)
		}
	}
	return out
}

func (a *App) loadPushPreference(ctx context.Context, memberID int64) (*pushPreferenceRow, error) {
	var eventsRaw, libRaw, mutedRaw sql.NullString
	var id int64
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT id, events, library_ids, muted_item_ids FROM push_preference WHERE member_id = ?`, memberID).
		Scan(&id, &eventsRaw, &libRaw, &mutedRaw)
	if err == sql.ErrNoRows {
		return &pushPreferenceRow{Events: map[string]bool{}}, nil
	}
	if err != nil {
		return nil, err
	}
	row := &pushPreferenceRow{ID: id, Events: map[string]bool{}}
	if eventsRaw.Valid && strings.TrimSpace(eventsRaw.String) != "" {
		var m map[string]any
		if json.Unmarshal([]byte(eventsRaw.String), &m) == nil {
			for k, v := range m {
				if b, ok := v.(bool); ok {
					row.Events[k] = b
				}
			}
		}
	}
	if libRaw.Valid && strings.TrimSpace(libRaw.String) != "" && strings.TrimSpace(libRaw.String) != "null" {
		row.HasLibraryIDs = true
		row.LibraryIDs = parsePushIntList(libRaw)
		if row.LibraryIDs == nil {
			row.LibraryIDs = []int64{}
		}
	}
	row.Muted = parsePushIntList(mutedRaw)
	return row, nil
}

func (a *App) savePushPreference(ctx context.Context, memberID int64, row *pushPreferenceRow) error {
	now := m3Now()
	eventsJSON, _ := json.Marshal(row.Events)
	var libArg any
	if row.HasLibraryIDs && row.LibraryIDs != nil {
		b, _ := json.Marshal(row.LibraryIDs)
		libArg = string(b)
	}
	var mutedArg any
	if len(row.Muted) > 0 {
		b, _ := json.Marshal(row.Muted)
		mutedArg = string(b)
	}
	if row.ID == 0 {
		res, err := a.DB.SQL.ExecContext(ctx, `INSERT INTO push_preference
			(created_at, updated_at, member_id, events, library_ids, muted_item_ids) VALUES (?,?,?,?,?,?)`,
			now, now, memberID, string(eventsJSON), libArg, mutedArg)
		if err != nil {
			return err
		}
		if id, err := res.LastInsertId(); err == nil {
			row.ID = id
		}
		return nil
	}
	_, err := a.DB.SQL.ExecContext(ctx, `UPDATE push_preference SET events=?, library_ids=?, muted_item_ids=?, updated_at=? WHERE id=?`,
		string(eventsJSON), libArg, mutedArg, now, row.ID)
	return err
}

func pushEffectiveEvents(overrides map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, e := range pushEventSpecs {
		if v, ok := overrides[e.Key]; ok {
			out[e.Key] = v
		} else {
			out[e.Key] = e.Default
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Library visibility / identity
// ---------------------------------------------------------------------------

func (a *App) pushVisibleLibraryIDs(ctx context.Context, p *auth.Principal) (map[int64]bool, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT id, access_mode, admin_visible FROM library")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type libFlag struct {
		id           int64
		accessMode   string
		adminVisible bool
	}
	var flags []libFlag
	for rows.Next() {
		var f libFlag
		var admin int64
		if err := rows.Scan(&f.id, &f.accessMode, &admin); err != nil {
			return nil, err
		}
		f.adminVisible = admin != 0
		flags = append(flags, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	visible := map[int64]bool{}
	if p.IsAdmin {
		for _, f := range flags {
			if f.adminVisible {
				visible[f.id] = true
			}
		}
		return visible, nil
	}
	granted := map[int64]bool{}
	grows, err := a.DB.SQL.QueryContext(ctx, "SELECT library_id FROM member_library_access WHERE member_id = ?", p.MemberID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = grows.Close() }()
	for grows.Next() {
		var id int64
		if err := grows.Scan(&id); err == nil {
			granted[id] = true
		}
	}
	for _, f := range flags {
		switch f.accessMode {
		case "everyone":
			visible[f.id] = true
		case "restricted":
			if granted[f.id] {
				visible[f.id] = true
			}
		}
	}
	return visible, nil
}

func (a *App) pushServerIdentity(ctx context.Context) map[string]any {
	id, name := "", a.Cfg.AppName
	raw, ok, err := a.Store.GetRaw(ctx, settings.NSJellyfin)
	if err == nil && ok {
		var compat settings.JellyfinCompat
		if json.Unmarshal([]byte(raw), &compat) == nil {
			id = compat.ServerID
			if compat.ServerName != "" {
				name = compat.ServerName
			}
		}
	}
	if cloud := a.loadPushCloud(ctx); cloud.InstanceName != "" {
		name = cloud.InstanceName
	}
	return map[string]any{"id": id, "name": name}
}

func (a *App) pushAccountName(ctx context.Context, memberID int64) string {
	if memberID == 0 {
		admin, err := a.Store.GetAdmin(ctx)
		if err == nil {
			if admin.Nickname != "" {
				return admin.Nickname
			}
			if admin.Username != "" {
				return admin.Username
			}
		}
		return i18n.T("zh-Hans", "notify.groups.admin", nil)
	}
	var username string
	var nickname sql.NullString
	if err := a.DB.SQL.QueryRowContext(ctx, "SELECT username, nickname FROM member WHERE id = ?", memberID).Scan(&username, &nickname); err != nil {
		return ""
	}
	if nickname.Valid && nickname.String != "" {
		return nickname.String
	}
	return username
}

// ---------------------------------------------------------------------------
// Outbox and crypto helpers
// ---------------------------------------------------------------------------

var (
	pushWaiterMu sync.Mutex
	pushWaiters  = map[int64]map[chan struct{}]struct{}{}
)

func pushSubscribeWaiter(deviceID int64) (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	pushWaiterMu.Lock()
	if pushWaiters[deviceID] == nil {
		pushWaiters[deviceID] = map[chan struct{}]struct{}{}
	}
	pushWaiters[deviceID][ch] = struct{}{}
	pushWaiterMu.Unlock()
	return ch, func() {
		pushWaiterMu.Lock()
		delete(pushWaiters[deviceID], ch)
		if len(pushWaiters[deviceID]) == 0 {
			delete(pushWaiters, deviceID)
		}
		pushWaiterMu.Unlock()
	}
}

func pushWakeOutbox(deviceID int64) {
	pushWaiterMu.Lock()
	defer pushWaiterMu.Unlock()
	for ch := range pushWaiters[deviceID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func pushConnected(deviceID int64) bool {
	pushWaiterMu.Lock()
	defer pushWaiterMu.Unlock()
	return len(pushWaiters[deviceID]) > 0
}

func (a *App) enqueuePushOutbox(ctx context.Context, deviceID int64, payload map[string]any) (int64, error) {
	now := time.Now().UTC()
	raw, _ := json.Marshal(payload)
	res, err := a.DB.SQL.ExecContext(ctx, `INSERT INTO push_outbox (login_device_id, created_at, payload) VALUES (?,?,?)`,
		deviceID, settings.FormatDBTime(now), string(raw))
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	cutoff := settings.FormatDBTime(now.Add(-pushOutboxRetention))
	_, _ = a.DB.SQL.ExecContext(ctx, `DELETE FROM push_outbox WHERE delivered_at IS NOT NULL OR created_at < ?`, cutoff)
	var keepFrom int64
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT id FROM push_outbox WHERE login_device_id = ? ORDER BY id DESC LIMIT 1 OFFSET ?`,
		deviceID, pushOutboxMaxPending-1).Scan(&keepFrom)
	if err == nil {
		_, _ = a.DB.SQL.ExecContext(ctx, `DELETE FROM push_outbox WHERE login_device_id = ? AND id < ?`, deviceID, keepFrom)
	}
	return id, nil
}

func pushB64URL(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}

func pushB64URLDecode(text string) ([]byte, error) {
	if strings.ContainsAny(text, "+/=") || strings.TrimSpace(text) != text {
		return nil, fmt.Errorf("not base64url")
	}
	for _, r := range text {
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return nil, fmt.Errorf("not base64url")
		}
	}
	b, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil {
		if b2, err2 := base64.URLEncoding.DecodeString(text); err2 == nil {
			return b2, nil
		}
		return nil, err
	}
	return b, nil
}

func pushDecodeKey(text string) ([]byte, error) {
	key, err := pushB64URLDecode(text)
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("key must be 32 bytes")
	}
	return key, nil
}

func (a *App) pushDeviceKey(d *pushDeviceRow) []byte {
	if !d.PushKey.Valid || d.PushKey.String == "" {
		return nil
	}
	plain, err := a.Box.Decrypt(d.PushKey.String)
	if err != nil {
		return nil
	}
	key, err := pushDecodeKey(plain)
	if err != nil {
		return nil
	}
	return key
}

func pushSeal(plaintext []byte, key []byte, keyID string) (string, error) {
	if !pushKeyIDPattern.MatchString(keyID) {
		return "", fmt.Errorf("bad key id")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	aad := []byte("v1." + keyID)
	sealed := gcm.Seal(nil, nonce, plaintext, aad)
	return "v1." + keyID + "." + pushB64URL(nonce) + "." + pushB64URL(sealed), nil
}

func pushRandomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func pushRandomUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// ---------------------------------------------------------------------------
// Relay info/probe helpers
// ---------------------------------------------------------------------------

func pushNormalizeRelayURL(raw string) (string, string) {
	value := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", "push.relay.scheme"
	}
	if u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return "", "push.relay.query"
	}
	return value, ""
}

func pushIsLANURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
	}
	if host == "localhost" || !strings.Contains(host, ".") {
		return true
	}
	for _, suffix := range []string{".local", ".lan", ".home", ".home.arpa", ".internal", ".localdomain"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func pushParseRelayInfo(body map[string]any, now time.Time) (*pushRelayInfo, string) {
	proto, ok := decodeJSONNumberInt(body["protocol"])
	if !ok {
		return nil, "push.relay.invalidInfo"
	}
	info := &pushRelayInfo{
		Protocol: int(proto), MaxBatch: 100, Topics: []string{}, Environments: []string{},
		Types: []string{}, Limits: map[string]int{}, FetchedAt: pushPtrTime(now),
	}
	if s, ok := body["software"].(string); ok {
		info.Software = s
	}
	if s, ok := body["aud"].(string); ok {
		info.Aud = s
	}
	if arr, ok := body["topics"].([]any); ok {
		for _, v := range arr {
			if s, ok := v.(string); ok {
				info.Topics = append(info.Topics, s)
			}
		}
	}
	if arr, ok := body["environments"].([]any); ok {
		for _, v := range arr {
			if s, ok := v.(string); ok {
				info.Environments = append(info.Environments, s)
			}
		}
	}
	if types, ok := body["types"].(map[string]any); ok {
		for k := range types {
			info.Types = append(info.Types, k)
		}
		sort.Strings(info.Types)
	}
	if auth, ok := body["auth"].(map[string]any); ok {
		if s, ok := auth["mode"].(string); ok {
			info.AuthMode = s
		}
	}
	if mb, ok := decodeJSONNumberInt(body["max_batch"]); ok && mb > 0 {
		info.MaxBatch = int(mb)
	}
	if limits, ok := body["limits"].(map[string]any); ok {
		for k, v := range limits {
			if n, ok := decodeJSONNumberInt(v); ok {
				info.Limits[k] = int(n)
			}
		}
	}
	return info, ""
}

func pushPtrTime(t time.Time) *string {
	v := t.UTC().Format("2006-01-02T15:04:05.000000Z")
	return &v
}

func pushRelayIncompatibility(info *pushRelayInfo) (string, map[string]any) {
	if info.Protocol != pushSupportedProtocol {
		return "push.relay.protocol", map[string]any{"version": info.Protocol, "supported": pushSupportedProtocol}
	}
	if info.AuthMode == "issuer" {
		return "push.relay.issuerAdd", nil
	}
	return "", nil
}
