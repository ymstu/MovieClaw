// Package update implements the Go overlay update service: version checks,
// signed manifests, overlay staging/pruning and rollback bookkeeping.
package update

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/buildinfo"
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	prefsNamespace = "app.update_prefs"
	stateNamespace = "app.update_state"
	defaultKeep    = 5
	manifestName   = "manifest.json"
	signatureName  = "manifest.json.sig"
	releaseInfo    = "release-info.json"
	artifactName   = "movieclaw.tar.gz"
	backupKeep     = 5
	lastExitMaxAge = 7 * 24 * time.Hour
)

// Options configures the update service.
type Options struct {
	UpdatesDir     string
	CurrentVersion string
	CodeSource     string
	OverlayVersion string
	ImageRoot      string
	RuntimeVersion *int
	APIBaseURL     string
	DownloadMirror string
	ManifestPubKey string
	Repo           string
	DBPath         string
	Restart        func(code int)
	Now            func() time.Time
	Client         *http.Client
	RetryBackoffs  []time.Duration
	Store          *settings.Store
	Box            *cryptox.SecretBox
	ProcessToken   string
}

// Service is the app update domain service.
type Service struct {
	UpdatesDir     string
	CurrentVersion string
	CodeSource     string
	OverlayVersion string
	ImageRoot      string
	RuntimeVersion *int
	APIBaseURL     string
	DownloadMirror string
	ManifestPubKey string
	Repo           string
	DBPath         string
	Restart        func(code int)
	Now            func() time.Time
	Client         *http.Client
	RetryBackoffs  []time.Duration
	Store          *settings.Store
	Box            *cryptox.SecretBox

	processToken string
	progressMu   sync.Mutex
	progress     progressState
	etagMu       sync.Mutex
	etagCache    map[string]etagEntry
}

type etagEntry struct {
	etag string
	body []byte
}

type msgRef struct {
	Key    string         `json:"message_key,omitempty"`
	Params map[string]any `json:"params,omitempty"`
	Text   string         `json:"-"`
}

type progressState struct {
	phase         string
	detail        msgRef
	percent       *float64
	err           *msgRef
	targetVersion *string
}

// New constructs the update service.
func New(opts Options) *Service {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	current := opts.CurrentVersion
	if current == "" {
		current = buildinfo.Version
	}
	codeSource := opts.CodeSource
	if codeSource == "" {
		codeSource = "dev"
	}
	imageRoot := opts.ImageRoot
	if imageRoot == "" {
		imageRoot = "/app"
	}
	apiBase := opts.APIBaseURL
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	repo := opts.Repo
	if repo == "" {
		repo = "movieclaw/movieclaw"
	}
	token := opts.ProcessToken
	if token == "" {
		buf := make([]byte, 16)
		_, _ = rand.Read(buf)
		token = hex.EncodeToString(buf)
	}
	retryBackoffs := opts.RetryBackoffs
	if retryBackoffs == nil {
		retryBackoffs = []time.Duration{time.Second, 3 * time.Second}
	}
	if opts.UpdatesDir != "" {
		if abs, err := filepath.Abs(opts.UpdatesDir); err == nil {
			opts.UpdatesDir = abs
		}
	}
	if opts.DBPath != "" {
		if abs, err := filepath.Abs(opts.DBPath); err == nil {
			opts.DBPath = abs
		}
	}
	s := &Service{
		UpdatesDir:     opts.UpdatesDir,
		CurrentVersion: current,
		CodeSource:     codeSource,
		OverlayVersion: opts.OverlayVersion,
		ImageRoot:      imageRoot,
		RuntimeVersion: opts.RuntimeVersion,
		APIBaseURL:     strings.TrimRight(apiBase, "/"),
		DownloadMirror: opts.DownloadMirror,
		ManifestPubKey: opts.ManifestPubKey,
		Repo:           repo,
		DBPath:         opts.DBPath,
		Restart:        opts.Restart,
		Now:            now,
		Client:         client,
		RetryBackoffs:  retryBackoffs,
		Store:          opts.Store,
		Box:            opts.Box,
		processToken:   token,
		progress:       progressState{phase: "idle"},
		etagCache:      map[string]etagEntry{},
	}
	return s
}

// ParseRuntimeVersion parses MOVIECLAW_RUNTIME_VERSION (digits only).
func ParseRuntimeVersion(raw string) *int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return nil
		}
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return nil
	}
	return &v
}

// ---------------------------------------------------------------------------
// Views
// ---------------------------------------------------------------------------

// LastAbnormalExit mirrors LastAbnormalExitView.
type LastAbnormalExit struct {
	At       int64  `json:"at"`
	Reason   string `json:"reason"`
	ExitCode int    `json:"exit_code"`
	Detail   string `json:"detail"`
}

// StatusView mirrors UpdateStatusView.
type StatusView struct {
	CurrentVersion        string            `json:"current_version"`
	CodeSource            string            `json:"code_source"`
	OverlayVersion        *string           `json:"overlay_version"`
	RuntimeVersion        *int              `json:"runtime_version"`
	CanUpdate             bool              `json:"can_update"`
	HasPrevious           bool              `json:"has_previous"`
	PreviousVersion       *string           `json:"previous_version"`
	BadVersions           []string          `json:"bad_versions"`
	ModelTag              *string           `json:"model_tag"`
	InactiveOverlayVer    *string           `json:"inactive_overlay_version"`
	InactiveOverlayReason *string           `json:"inactive_overlay_reason"`
	LastAbnormalExit      *LastAbnormalExit `json:"last_abnormal_exit"`
}

// CheckView mirrors UpdateCheckView.
type CheckView struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	Compatible      bool   `json:"compatible"`
	RequiresRuntime int    `json:"requires_runtime"`
	Changelog       string `json:"changelog"`
	PublishedAt     string `json:"published_at"`
	LatestKnownBad  bool   `json:"latest_known_bad"`
}

// PendingView mirrors PendingUpdateView.
type PendingView struct {
	AppVersion     *string `json:"app_version"`
	AppCompatible  bool    `json:"app_compatible"`
	AppChangelog   string  `json:"app_changelog"`
	AppPublishedAt string  `json:"app_published_at"`
	ModelTag       *string `json:"model_tag"`
	CheckedAt      *string `json:"checked_at"`
}

// ProgressView mirrors UpdateProgressView.
type ProgressView struct {
	Phase         string   `json:"phase"`
	Detail        string   `json:"detail"`
	Percent       *float64 `json:"percent"`
	Error         *string  `json:"error"`
	TargetVersion *string  `json:"target_version"`
}

// RollbackTarget mirrors RollbackTargetView.
type RollbackTarget struct {
	Kind          string  `json:"kind"`
	Version       *string `json:"version"`
	Changelog     *string `json:"changelog"`
	InstalledAt   *string `json:"installed_at"`
	SizeBytes     *int64  `json:"size_bytes"`
	SchemaAction  string  `json:"schema_action"`
	BackupTakenAt *string `json:"backup_taken_at"`
}

// RollbackOptions mirrors RollbackOptionsView.
type RollbackOptions struct {
	Targets          []RollbackTarget `json:"targets"`
	VersionsDirBytes int64            `json:"versions_dir_bytes"`
	KeepVersions     int              `json:"keep_versions"`
}

// GithubTokenView mirrors GithubTokenView.
type GithubTokenView struct {
	Configured bool   `json:"configured"`
	Masked     string `json:"masked"`
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func sanitizeVersion(version string) string {
	var b strings.Builder
	for _, r := range version {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

var versionRe = regexp.MustCompile(`^(\d+(?:\.\d+)*)(?:-([0-9A-Za-z.\-]+))?(?:\+.*)?$`)

func parseVersion(text string) ([]int, bool, []preSegment, bool) {
	m := versionRe.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return nil, false, nil, false
	}
	parts := strings.Split(m[1], ".")
	nums := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false, nil, false
		}
		nums[i] = n
	}
	pre := m[2]
	if pre == "" {
		return nums, true, nil, true
	}
	var segs []preSegment
	for _, seg := range strings.Split(pre, ".") {
		if n, err := strconv.Atoi(seg); err == nil && seg != "" && isDigits(seg) {
			segs = append(segs, preSegment{num: n, isNum: true})
		} else {
			segs = append(segs, preSegment{str: seg})
		}
	}
	return nums, false, segs, true
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}

type preSegment struct {
	isNum bool
	num   int
	str   string
}

func comparePre(a, b []preSegment) int {
	for i := 0; i < len(a) || i < len(b); i++ {
		if i >= len(a) {
			return -1
		}
		if i >= len(b) {
			return 1
		}
		if a[i].isNum != b[i].isNum {
			if a[i].isNum {
				return -1
			}
			return 1
		}
		if a[i].isNum {
			if a[i].num != b[i].num {
				if a[i].num < b[i].num {
					return -1
				}
				return 1
			}
		} else if a[i].str != b[i].str {
			if a[i].str < b[i].str {
				return -1
			}
			return 1
		}
	}
	return 0
}

// IsNewer reports whether candidate is newer than current using the same
// semver subset as the Python reference implementation.
func IsNewer(candidate, current string) bool {
	cNums, cStable, cPre, cOK := parseVersion(candidate)
	bNums, bStable, bPre, bOK := parseVersion(current)
	if !cOK || !bOK {
		return strings.TrimSpace(candidate) != strings.TrimSpace(current)
	}
	width := len(cNums)
	if len(bNums) > width {
		width = len(bNums)
	}
	for i := 0; i < width; i++ {
		var cn, bn int
		if i < len(cNums) {
			cn = cNums[i]
		}
		if i < len(bNums) {
			bn = bNums[i]
		}
		if cn != bn {
			return cn > bn
		}
	}
	if cStable != bStable {
		return cStable
	}
	if cStable {
		return false
	}
	return comparePre(cPre, bPre) > 0
}

func (s *Service) stateDir() string    { return filepath.Join(s.UpdatesDir, "state") }
func (s *Service) versionsDir() string { return filepath.Join(s.UpdatesDir, "versions") }
func (s *Service) backupDir() string   { return filepath.Join(s.UpdatesDir, "backup") }

func (s *Service) isMarkedBad(version string) bool {
	_, err := os.Stat(filepath.Join(s.stateDir(), "bad-"+sanitizeVersion(version)))
	return err == nil
}

func linkTarget(link string) (string, bool) {
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return "", false
	}
	target, err := os.Readlink(link)
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	return filepath.Clean(target), true
}

func linkTargetName(link string) string {
	target, ok := linkTarget(link)
	if !ok {
		return ""
	}
	return filepath.Base(target)
}

func atomicSymlink(target, link string, allowFallback bool) error {
	tmp := link + ".tmp"
	if info, err := os.Lstat(tmp); err == nil {
		if info.IsDir() {
			return errors.New("symlink temp path is a directory")
		}
		_ = os.Remove(tmp)
	}
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err == nil {
		return nil
	} else if !errors.Is(err, syscall.EXDEV) || !allowFallback {
		_ = os.Remove(tmp)
		return err
	}
	if info, lerr := os.Lstat(link); lerr == nil && info.IsDir() {
		_ = os.Remove(tmp)
		return errors.New("refusing to replace a directory with a symlink")
	}
	if rerr := os.Remove(link); rerr != nil && !os.IsNotExist(rerr) {
		_ = os.Remove(tmp)
		return rerr
	}
	if rerr := os.Rename(tmp, link); rerr != nil {
		_ = os.Remove(tmp)
		return rerr
	}
	return nil
}

func localISO(t time.Time) string {
	return t.Local().Format("2006-01-02T15:04:05-07:00")
}

func normalizeISO(raw string) *string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	raw = strings.ReplaceAll(raw, "Z", "+00:00")
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04:05.999999999-07:00",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			out := settings.FormatAPITime(t.UTC())
			return &out
		}
	}
	return &raw
}

func strPtr(s string) *string { return &s }

func errorRef(err error) msgRef {
	var appErr *apperr.Error
	if errors.As(err, &appErr) && appErr.MessageKey != "" {
		return msgRef{Key: appErr.MessageKey, Params: appErr.Params}
	}
	return msgRef{Text: err.Error()}
}

func renderValue(locale string, v any) any {
	switch x := v.(type) {
	case map[string]any:
		if key, ok := x["message_key"].(string); ok && key != "" {
			params, _ := x["params"].(map[string]any)
			if params == nil {
				params, _ = x["message_params"].(map[string]any)
			}
			return i18n.T(locale, key, renderParams(locale, params))
		}
		if list, ok := x["message_list"].([]any); ok {
			sepKey, _ := x["separator_key"].(string)
			if sepKey == "" {
				sepKey = "common.list.separator"
			}
			parts := make([]string, 0, len(list))
			for _, item := range list {
				parts = append(parts, fmt.Sprint(renderValue(locale, item)))
			}
			sep := i18n.T(locale, sepKey, nil)
			if sep == sepKey {
				sep = "、"
			}
			return strings.Join(parts, sep)
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = renderValue(locale, item)
		}
		return out
	default:
		return v
	}
}

func renderParams(locale string, params map[string]any) map[string]any {
	if params == nil {
		return nil
	}
	out := make(map[string]any, len(params))
	for k, v := range params {
		out[k] = renderValue(locale, v)
	}
	return out
}

func renderRef(locale string, ref msgRef) string {
	if ref.Key == "" {
		return ref.Text
	}
	return i18n.T(locale, ref.Key, renderParams(locale, ref.Params))
}

func refMap(key string, params map[string]any) map[string]any {
	return map[string]any{"message_key": key, "params": params}
}

// ---------------------------------------------------------------------------
// Preferences and state
// ---------------------------------------------------------------------------

// Prefs mirrors AppUpdatePrefsSetting.
type Prefs struct {
	KeepVersions int    `json:"keep_versions"`
	GithubToken  string `json:"github_token"`
}

// State mirrors AppUpdateStateSetting.
type State struct {
	CheckedAt        string `json:"checked_at"`
	AppLatestVersion string `json:"app_latest_version"`
	AppCompatible    bool   `json:"app_compatible"`
	AppChangelog     string `json:"app_changelog"`
	AppPublishedAt   string `json:"app_published_at"`
	ModelLatestTag   string `json:"model_latest_tag"`
	AppPushedVersion string `json:"app_pushed_version"`
	BaselineVersion  string `json:"baseline_version"`
}

func (s *Service) LoadPrefs(ctx context.Context) (Prefs, error) {
	prefs := Prefs{KeepVersions: defaultKeep}
	if s.Store == nil {
		return prefs, errors.New("settings store unavailable")
	}
	raw, ok, err := s.Store.GetRaw(ctx, prefsNamespace)
	if err != nil {
		return prefs, err
	}
	if !ok || strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "null" {
		return prefs, nil
	}
	if err := json.Unmarshal([]byte(raw), &prefs); err != nil {
		return prefs, fmt.Errorf("decode %s: %w", prefsNamespace, err)
	}
	if prefs.KeepVersions < 2 || prefs.KeepVersions > 20 {
		prefs.KeepVersions = defaultKeep
	}
	if prefs.GithubToken != "" && cryptox.IsEncrypted(prefs.GithubToken) && s.Box != nil {
		if plain, err := s.Box.Decrypt(prefs.GithubToken); err == nil {
			prefs.GithubToken = plain
		}
	}
	return prefs, nil
}

func (s *Service) SavePrefs(ctx context.Context, prefs Prefs) error {
	if s.Store == nil {
		return errors.New("settings store unavailable")
	}
	stored := prefs
	if stored.KeepVersions < 2 || stored.KeepVersions > 20 {
		stored.KeepVersions = defaultKeep
	}
	if stored.GithubToken != "" && !cryptox.IsEncrypted(stored.GithubToken) {
		if s.Box == nil {
			return errors.New("secret box unavailable")
		}
		encrypted, err := s.Box.Encrypt(stored.GithubToken)
		if err != nil {
			return err
		}
		stored.GithubToken = encrypted
	}
	raw, err := pyjson.Spaced(stored)
	if err != nil {
		return err
	}
	return s.Store.SetRaw(ctx, prefsNamespace, string(raw))
}

func (s *Service) LoadState(ctx context.Context) (State, error) {
	var state State
	if s.Store == nil {
		return state, nil
	}
	raw, ok, err := s.Store.GetRaw(ctx, stateNamespace)
	if err != nil || !ok {
		return state, err
	}
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "null" {
		return state, nil
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return state, fmt.Errorf("decode %s: %w", stateNamespace, err)
	}
	return state, nil
}

func (s *Service) SaveState(ctx context.Context, state State) error {
	if s.Store == nil {
		return nil
	}
	raw, err := pyjson.Spaced(state)
	if err != nil {
		return err
	}
	return s.Store.SetRaw(ctx, stateNamespace, string(raw))
}

// ---------------------------------------------------------------------------
// Progress
// ---------------------------------------------------------------------------

func (s *Service) setProgress(phase string, detail msgRef, percent *float64, errRef *msgRef, target *string) {
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	s.progress.phase = phase
	s.progress.detail = detail
	s.progress.percent = percent
	s.progress.err = errRef
	s.progress.targetVersion = target
}

func (s *Service) progressBusy() bool {
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	switch s.progress.phase {
	case "checking", "downloading", "verifying", "applying", "restarting":
		return true
	}
	return false
}

// Progress returns the current update progress view.
func (s *Service) Progress(locale string) ProgressView {
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	view := ProgressView{
		Phase:         s.progress.phase,
		Detail:        renderRef(locale, s.progress.detail),
		TargetVersion: s.progress.targetVersion,
	}
	if s.progress.percent != nil {
		p := *s.progress.percent
		view.Percent = &p
	}
	if s.progress.err != nil {
		e := renderRef(locale, *s.progress.err)
		view.Error = &e
	}
	return view
}

// ResetProgressForTests resets progress to idle.
func (s *Service) ResetProgressForTests() {
	s.setProgress("idle", msgRef{}, nil, nil, nil)
}

// ---------------------------------------------------------------------------
// Status / pending / last exit
// ---------------------------------------------------------------------------

func (s *Service) overlayState(vdir string) (string, bool, *msgRef) {
	manifestPath := filepath.Join(vdir, manifestName)
	info, err := os.Stat(vdir)
	if err != nil || !info.IsDir() {
		return "", false, &msgRef{Key: "settings.update.manifestMissing"}
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", false, &msgRef{Key: "settings.update.manifestMissing"}
	}
	var wire struct {
		Version         string `json:"version"`
		RequiresRuntime *int   `json:"requires_runtime"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil || wire.Version == "" || wire.RequiresRuntime == nil {
		return "", false, &msgRef{Key: "settings.update.manifestCorrupt"}
	}
	version := wire.Version
	if s.RuntimeVersion != nil && *wire.RequiresRuntime != *s.RuntimeVersion {
		if *wire.RequiresRuntime > *s.RuntimeVersion {
			return version, false, &msgRef{Key: "settings.update.runtimeNewer", Params: map[string]any{"required": *wire.RequiresRuntime, "current": *s.RuntimeVersion}}
		}
		return version, false, &msgRef{Key: "settings.update.runtimeOlder", Params: map[string]any{"required": *wire.RequiresRuntime, "current": *s.RuntimeVersion}}
	}
	if s.isMarkedBad(version) {
		return version, false, &msgRef{Key: "settings.update.markedBad"}
	}
	return version, true, nil
}

func (s *Service) readLastAbnormalExit(locale string) *LastAbnormalExit {
	path := filepath.Join(s.stateDir(), "last-exit.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil
	}
	var ts int64
	switch v := data["ts"].(type) {
	case float64:
		ts = int64(v)
	case json.Number:
		ts, _ = v.Int64()
	}
	if ts == 0 {
		if v, ok := data["at"].(float64); ok {
			ts = int64(v)
		}
	}
	if ts == 0 || s.Now().Unix()-ts > int64(lastExitMaxAge/time.Second) {
		return nil
	}
	reason, _ := data["reason"].(string)
	exitCode := 1
	switch v := data["exit_code"].(type) {
	case float64:
		exitCode = int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			exitCode = int(n)
		}
	}
	detail := ""
	switch v := data["detail"].(type) {
	case string:
		detail = v
	case map[string]any:
		detail = fmt.Sprint(renderValue(locale, v))
	}
	return &LastAbnormalExit{At: ts, Reason: reason, ExitCode: exitCode, Detail: detail}
}

// Status builds the update status view.
func (s *Service) Status(locale string) StatusView {
	bad := []string{}
	if entries, err := os.ReadDir(s.stateDir()); err == nil {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "bad-") {
				bad = append(bad, strings.TrimPrefix(entry.Name(), "bad-"))
			}
		}
	}
	sort.Strings(bad)

	var previousVersion *string
	previous := filepath.Join(s.UpdatesDir, "previous")
	if target, ok := linkTarget(previous); ok {
		if version, usable, _ := s.overlayState(target); usable {
			previousVersion = strPtr(version)
		}
	}
	running := s.OverlayVersion
	var inactiveVersion, inactiveReason *string
	current := filepath.Join(s.UpdatesDir, "current")
	if target, ok := linkTarget(current); ok {
		version, usable, reason := s.overlayState(target)
		if version != "" && version != running {
			inactiveVersion = strPtr(version)
			if !usable && reason != nil {
				inactiveReason = strPtr(renderRef(locale, *reason))
			} else {
				inactiveReason = strPtr(i18n.T(locale, "settings.update.awaitingRestart", nil))
			}
		}
	}
	var overlayVersion *string
	if running != "" {
		overlayVersion = strPtr(running)
	}
	var runtimeVersion *int
	if s.RuntimeVersion != nil {
		v := *s.RuntimeVersion
		runtimeVersion = &v
	}
	return StatusView{
		CurrentVersion:        s.CurrentVersion,
		CodeSource:            s.CodeSource,
		OverlayVersion:        overlayVersion,
		RuntimeVersion:        runtimeVersion,
		CanUpdate:             s.RuntimeVersion != nil,
		HasPrevious:           previousVersion != nil,
		PreviousVersion:       previousVersion,
		BadVersions:           bad,
		ModelTag:              nil,
		InactiveOverlayVer:    inactiveVersion,
		InactiveOverlayReason: inactiveReason,
		LastAbnormalExit:      s.readLastAbnormalExit(locale),
	}
}

// DismissLastAbnormalExit removes the last-exit record.
func (s *Service) DismissLastAbnormalExit() {
	_ = os.Remove(filepath.Join(s.stateDir(), "last-exit.json"))
}

// Pending returns the last check snapshot filtered by the current version.
func (s *Service) Pending(ctx context.Context) (PendingView, error) {
	state, err := s.LoadState(ctx)
	if err != nil {
		return PendingView{}, err
	}
	var appVersion *string
	if state.AppLatestVersion != "" && IsNewer(state.AppLatestVersion, s.CurrentVersion) {
		appVersion = strPtr(state.AppLatestVersion)
	}
	view := PendingView{
		AppVersion:     appVersion,
		ModelTag:       nil,
		CheckedAt:      normalizeISO(state.CheckedAt),
		AppCompatible:  false,
		AppChangelog:   "",
		AppPublishedAt: "",
	}
	if appVersion != nil {
		view.AppCompatible = state.AppCompatible
		view.AppChangelog = state.AppChangelog
		view.AppPublishedAt = state.AppPublishedAt
	}
	return view, nil
}

func (s *Service) recordCheck(ctx context.Context, view CheckView) error {
	state, err := s.LoadState(ctx)
	if err != nil {
		return err
	}
	available := view.UpdateAvailable && !view.LatestKnownBad
	state.CheckedAt = settings.FormatAPITime(s.Now().UTC())
	if available {
		state.AppLatestVersion = view.LatestVersion
		state.AppCompatible = view.Compatible
		state.AppChangelog = view.Changelog
		state.AppPublishedAt = view.PublishedAt
		if state.AppPushedVersion != view.LatestVersion {
			state.AppPushedVersion = view.LatestVersion
		}
	} else {
		state.AppLatestVersion = ""
		state.AppCompatible = false
		state.AppChangelog = ""
		state.AppPublishedAt = ""
	}
	return s.SaveState(ctx, state)
}

// ---------------------------------------------------------------------------
// GitHub token, retention, baseline/stale cleanup
// ---------------------------------------------------------------------------

func maskToken(token string) string {
	if token == "" {
		return ""
	}
	if len(token) >= 12 {
		return "****" + token[len(token)-4:]
	}
	return "****"
}

// GithubTokenView returns the masked token configuration.
func (s *Service) GithubTokenView(ctx context.Context) (GithubTokenView, error) {
	prefs, err := s.LoadPrefs(ctx)
	if err != nil {
		return GithubTokenView{}, err
	}
	token := strings.TrimSpace(prefs.GithubToken)
	return GithubTokenView{Configured: token != "", Masked: maskToken(token)}, nil
}

// SaveGithubToken saves or clears the GitHub token.
func (s *Service) SaveGithubToken(ctx context.Context, token string) (GithubTokenView, error) {
	token = strings.TrimSpace(token)
	if token != "" {
		for _, r := range token {
			if r > 127 || r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f' {
				return GithubTokenView{}, apperr.BadRequest("errors.appUpdate.tokenInvalid", nil)
			}
		}
	}
	prefs, err := s.LoadPrefs(ctx)
	if err != nil {
		return GithubTokenView{}, err
	}
	prefs.GithubToken = token
	if err := s.SavePrefs(ctx, prefs); err != nil {
		return GithubTokenView{}, err
	}
	return GithubTokenView{Configured: token != "", Masked: maskToken(token)}, nil
}

// SaveRetention stores keep_versions and prunes immediately.
func (s *Service) SaveRetention(ctx context.Context, keep int) error {
	prefs, err := s.LoadPrefs(ctx)
	if err != nil {
		return err
	}
	prefs.KeepVersions = keep
	if err := s.SavePrefs(ctx, prefs); err != nil {
		return err
	}
	s.pruneVersions(ctx, keep, s.OverlayVersion)
	return nil
}

// RecordBaselineVersion records the running baseline version in state.
func (s *Service) RecordBaselineVersion(ctx context.Context) {
	if s.CodeSource != "baseline" {
		return
	}
	state, err := s.LoadState(ctx)
	if err != nil || state.BaselineVersion == s.CurrentVersion {
		return
	}
	state.BaselineVersion = s.CurrentVersion
	_ = s.SaveState(ctx, state)
}

// PruneStaleOverlays removes overlays built for an older image runtime.
func (s *Service) PruneStaleOverlays() {
	if s.RuntimeVersion == nil {
		return
	}
	runtime := *s.RuntimeVersion
	versionsDir := s.versionsDir()
	entries, err := os.ReadDir(versionsDir)
	if err != nil {
		return
	}
	stale := map[string]string{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		vdir := filepath.Join(versionsDir, entry.Name())
		raw, err := os.ReadFile(filepath.Join(vdir, manifestName))
		if err != nil {
			continue
		}
		var wire struct {
			Version         string `json:"version"`
			RequiresRuntime *int   `json:"requires_runtime"`
		}
		if json.Unmarshal(raw, &wire) != nil || wire.Version == "" || wire.RequiresRuntime == nil {
			continue
		}
		if *wire.RequiresRuntime < runtime {
			stale[entry.Name()] = wire.Version
		}
	}
	if len(stale) == 0 {
		return
	}
	for _, link := range []string{"current", "previous"} {
		p := filepath.Join(s.UpdatesDir, link)
		if name := linkTargetName(p); name != "" {
			if _, ok := stale[name]; ok {
				_ = os.Remove(p)
			}
		}
	}
	for name := range stale {
		_ = os.RemoveAll(filepath.Join(versionsDir, name))
	}
	if markers, err := os.ReadDir(s.stateDir()); err == nil {
		for _, marker := range markers {
			name := marker.Name()
			if !strings.HasPrefix(name, "bad-") && !strings.HasPrefix(name, "failures-") {
				continue
			}
			suffix := name[strings.Index(name, "-")+1:]
			if _, ok := stale["v"+suffix]; ok {
				_ = os.Remove(filepath.Join(s.stateDir(), name))
			}
		}
	}
}
