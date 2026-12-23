package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/downloaders"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/sites"
)

// ---------------------------------------------------------------------------
// Smart preferences / policy / memory (pure rules mirroring smart_memory.py)
// ---------------------------------------------------------------------------

const (
	smartAlgorithmVersion  = 2
	smartDefaultUnderstood = "zh"
)

type smartPreferences struct {
	Resolution       string `json:"resolution"`
	Source           string `json:"source"`
	WaitSeconds      int    `json:"wait_seconds"`
	AllowUpgrade     bool   `json:"allow_upgrade"`
	StrictResolution bool   `json:"strict_resolution"`
}

func defaultSmartPreferences() smartPreferences {
	return smartPreferences{Resolution: "2160p", Source: "web-dl", WaitSeconds: 7200, AllowUpgrade: true, StrictResolution: false}
}

func parseSmartPreferencesRaw(raw string) (smartPreferences, bool) {
	p := defaultSmartPreferences()
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return p, true
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return p, false
	}
	if v, ok := obj["resolution"].(string); ok && v != "" {
		p.Resolution = v
	}
	if v, ok := obj["source"].(string); ok && v != "" {
		p.Source = v
	}
	if v, ok := decodeJSONNumberInt(obj["wait_seconds"]); ok {
		p.WaitSeconds = int(v)
	}
	if v, ok := obj["allow_upgrade"].(bool); ok {
		p.AllowUpgrade = v
	}
	if v, ok := obj["strict_resolution"].(bool); ok {
		p.StrictResolution = v
	}
	return p, true
}

func (p smartPreferences) valid() bool {
	if p.Resolution != "1080p" && p.Resolution != "2160p" {
		return false
	}
	if p.Source != "web-dl" && p.Source != "blu-ray" && p.Source != "remux" {
		return false
	}
	if p.WaitSeconds < 0 || p.WaitSeconds > 604800 {
		return false
	}
	return true
}

func (p smartPreferences) toMap() map[string]any {
	return map[string]any{
		"resolution":        p.Resolution,
		"source":            p.Source,
		"wait_seconds":      p.WaitSeconds,
		"allow_upgrade":     p.AllowUpgrade,
		"strict_resolution": p.StrictResolution,
	}
}

type smartLanguageAnswer struct {
	Key         string `json:"key"`
	Understood  bool   `json:"understood"`
	SourceTitle string `json:"source_title,omitempty"`
	At          string `json:"at,omitempty"`
}

type smartQualityHabit struct {
	Scope       string `json:"scope"`
	Value       string `json:"value"`
	Kind        string `json:"kind"`
	Resolution  string `json:"resolution,omitempty"`
	Source      string `json:"source,omitempty"`
	SourceTitle string `json:"source_title,omitempty"`
	At          string `json:"at,omitempty"`
}

func (h smartQualityHabit) key() string { return h.Scope + ":" + h.Kind + ":" + h.Value }

type smartMemory struct {
	Revision  int
	Languages []smartLanguageAnswer
	Habits    []smartQualityHabit
}

func (m smartMemory) understood() []string {
	seen := map[string]bool{smartDefaultUnderstood: true}
	for _, a := range m.Languages {
		if a.Understood && a.Key != smartDefaultUnderstood {
			seen[a.Key] = true
		}
	}
	extra := make([]string, 0, len(seen)-1)
	for k := range seen {
		if k != smartDefaultUnderstood {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	return append([]string{smartDefaultUnderstood}, extra...)
}

func (m smartMemory) answered(key string) bool {
	if key == smartDefaultUnderstood {
		return true
	}
	for _, a := range m.Languages {
		if a.Key == key {
			return true
		}
	}
	return false
}

func (m smartMemory) withLanguage(key string, understood bool, sourceTitle string, now string) smartMemory {
	rest := make([]smartLanguageAnswer, 0, len(m.Languages)+1)
	for _, a := range m.Languages {
		if a.Key != key {
			rest = append(rest, a)
		}
	}
	rest = append(rest, smartLanguageAnswer{Key: key, Understood: understood, SourceTitle: sourceTitle, At: now})
	m.Languages = rest
	return m
}

func (m smartMemory) withHabit(h smartQualityHabit) smartMemory {
	rest := make([]smartQualityHabit, 0, len(m.Habits)+1)
	for _, old := range m.Habits {
		if old.key() != h.key() {
			rest = append(rest, old)
		}
	}
	rest = append(rest, h)
	m.Habits = rest
	return m
}

func (m smartMemory) withoutHabit(key string) smartMemory {
	rest := make([]smartQualityHabit, 0, len(m.Habits))
	for _, h := range m.Habits {
		if h.key() != key {
			rest = append(rest, h)
		}
	}
	m.Habits = rest
	return m
}

var smartLanguageLabels = map[string]string{
	"zh": "中文", "yue": "粤语", "en": "英语", "ja": "日语", "ko": "韩语", "fr": "法语",
	"de": "德语", "es": "西班牙语", "it": "意大利语", "ru": "俄语", "pt": "葡萄牙语",
	"hi": "印地语", "th": "泰语", "sv": "瑞典语", "da": "丹麦语", "no": "挪威语",
	"nl": "荷兰语", "pl": "波兰语", "tr": "土耳其语",
}

var smartCommonLanguages = []string{"en", "yue", "ja", "ko", "fr", "de", "es", "th"}

var smartLanguageKeys = map[string]string{
	"zh": "media.language.zh", "yue": "media.language.yue", "en": "media.language.en",
	"ja": "media.language.ja", "ko": "media.language.ko", "fr": "media.language.fr",
	"de": "media.language.de", "es": "media.language.es", "it": "media.language.it",
	"ru": "media.language.ru", "pt": "media.language.pt", "hi": "media.language.hi",
	"th": "media.language.th", "sv": "media.language.sv", "da": "media.language.da",
	"no": "media.language.no", "nl": "media.language.nl", "pl": "media.language.pl",
	"tr": "media.language.tr",
}

var smartCountryKeys = map[string]string{
	"CN": "media.regions.mainlandChina", "HK": "media.regions.hongKong", "TW": "media.regions.taiwan",
	"SG": "media.regions.singapore", "JP": "media.regions.japan", "KR": "media.regions.southKorea",
	"US": "subscription.smart.countryUnitedStates", "GB": "subscription.smart.countryUnitedKingdom",
	"FR": "media.regions.france", "DE": "media.regions.germany", "IT": "media.regions.italy",
	"ES": "media.regions.spain", "CA": "media.regions.canada", "AU": "media.regions.australia",
	"NZ": "media.regions.newZealand", "IE": "media.regions.ireland", "IN": "media.regions.india",
	"TH": "media.regions.thailand", "RU": "media.regions.russia",
}

func smartLanguageLabel(locale, key string) string {
	if k, ok := smartLanguageKeys[key]; ok {
		if v := i18n.T(locale, k, nil); v != "" && v != k {
			return v
		}
	}
	if v, ok := smartLanguageLabels[key]; ok {
		return v
	}
	return key
}

func smartLanguageKey(tmdbCode string) string {
	code := strings.ToLower(strings.TrimSpace(tmdbCode))
	if code == "" || code == "xx" || code == "zxx" || code == "und" {
		return ""
	}
	if code == "cn" {
		return "yue"
	}
	return code
}

func smartResolutionLabel(res string) string {
	if res == "2160p" {
		return "4K"
	}
	return res
}

func smartValueLabel(locale, field, value string) string {
	if field == "resolution" {
		return smartResolutionLabel(value)
	}
	switch value {
	case "blu-ray":
		return i18n.T(locale, "subscription.smart.bluray", nil)
	case "web-dl":
		return "WEB-DL"
	case "remux":
		return "Remux"
	}
	return value
}

func smartQualityText(locale, resolution, source string) string {
	r := smartValueLabel(locale, "resolution", resolution)
	s := smartValueLabel(locale, "source", source)
	proto := i18n.T(locale, "subscription.smart.quality", map[string]any{"resolution": r, "source": s})
	if proto == "" || proto == "subscription.smart.quality" {
		return r + " " + s
	}
	return proto
}

func smartCountryLabel(locale, code string) string {
	if k, ok := smartCountryKeys[strings.ToUpper(code)]; ok {
		if v := i18n.T(locale, k, nil); v != "" && v != k {
			return v
		}
	}
	return code
}

func smartScopeLabel(locale, scope, value, kind string) string {
	switch scope {
	case "kind":
		v := i18n.T(locale, "subscription.smart.scopeKind", map[string]any{"kind": kind})
		if v != "" && v != "subscription.smart.scopeKind" {
			return v
		}
		if kind == "tv" {
			return "所有剧集"
		}
		return "所有电影"
	case "region":
		v := i18n.T(locale, "subscription.smart.scopeRegion", map[string]any{"country": smartCountryLabel(locale, value), "kind": kind})
		if v != "" && v != "subscription.smart.scopeRegion" {
			return v
		}
		noun := "电影"
		if kind == "tv" {
			noun = "剧"
		}
		return smartCountryLabel(locale, value) + "的" + noun
	default:
		v := i18n.T(locale, "subscription.smart.scopeNetwork", map[string]any{"name": value, "kind": kind})
		if v != "" && v != "subscription.smart.scopeNetwork" {
			return v
		}
		noun := "电影"
		if kind == "tv" {
			noun = "剧"
		}
		return value + " 的" + noun
	}
}

type smartFacts struct {
	Kind      string
	Title     string
	Language  string
	Region    string
	Network   string
	SeriesKey string
}

func (f smartFacts) scopes() [][2]string {
	out := [][2]string{}
	if f.Kind == "tv" && f.Network != "" {
		out = append(out, [2]string{"network", f.Network})
	}
	if f.Region != "" {
		out = append(out, [2]string{"region", f.Region})
	}
	out = append(out, [2]string{"kind", f.Kind})
	return out
}

type smartQualityOverride struct {
	Resolution  string `json:"resolution,omitempty"`
	Source      string `json:"source,omitempty"`
	Origin      string `json:"origin,omitempty"`
	SeriesTitle string `json:"series_title,omitempty"`
}

type smartQuestion struct {
	Language        string `json:"language"`
	Prompt          string `json:"prompt"`
	SubtitlesLabel  string `json:"subtitles_label"`
	UnderstoodLabel string `json:"understood_label"`
}

type smartScopeOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

type smartResolved struct {
	Resolution         string
	Source             string
	WatchableLanguages []string
	QualityLabel       string
	QualityNote        string
	QualityShadow      string
	SubtitleLanguage   string
	SubtitleLine       string
	Question           *smartQuestion
	ScopeOptions       []smartScopeOption
}

func (r smartResolved) policy(prefs smartPreferences, kind string, profileRevision int) map[string]any {
	watchable := r.WatchableLanguages
	if watchable == nil {
		watchable = []string{}
	}
	return map[string]any{
		"resolution":          r.Resolution,
		"source":              r.Source,
		"wait_seconds":        prefs.WaitSeconds,
		"allow_upgrade":       prefs.AllowUpgrade,
		"strict_resolution":   prefs.StrictResolution,
		"algorithm_version":   smartAlgorithmVersion,
		"profile_revision":    profileRevision,
		"kind":                kind,
		"watchable_languages": watchable,
	}
}

func resolveSmart(locale string, prefs smartPreferences, facts smartFacts, memory smartMemory, override, series *smartQualityOverride) smartResolved {
	habits := map[string]smartQualityHabit{}
	for _, h := range memory.Habits {
		habits[h.key()] = h
	}
	type layer struct {
		note    string
		isHabit bool
		habit   smartQualityHabit
		// effective fields from override/habit
		resolution string
		source     string
		label      string
	}
	var layers []layer
	addOverride := func(o *smartQualityOverride, seriesLayer bool) {
		if o == nil || (o.Resolution == "" && o.Source == "") {
			return
		}
		note := i18n.T(locale, "subscription.smart.overrideNote", nil)
		if o.Origin == "series" && o.SeriesTitle != "" {
			note = i18n.T(locale, "subscription.smart.seriesNote", map[string]any{"title": o.SeriesTitle})
		} else if seriesLayer && o.SeriesTitle != "" {
			note = i18n.T(locale, "subscription.smart.seriesNote", map[string]any{"title": o.SeriesTitle})
		}
		if note == "" || strings.HasPrefix(note, "subscription.smart.") {
			if o.Origin == "series" && o.SeriesTitle != "" {
				note = "按《" + o.SeriesTitle + "》的设置"
			} else {
				note = "这部单独设置"
			}
		}
		layers = append(layers, layer{note: note, resolution: o.Resolution, source: o.Source})
	}
	addOverride(override, false)
	if series != nil {
		addOverride(series, true)
	}
	for _, sc := range facts.scopes() {
		h, ok := habits[sc[0]+":"+facts.Kind+":"+sc[1]]
		if !ok || (h.Resolution == "" && h.Source == "") {
			continue
		}
		label := smartScopeLabel(locale, h.Scope, h.Value, h.Kind)
		note := i18n.T(locale, "subscription.smart.habitNote", map[string]any{"scope": label})
		if note == "" || strings.HasPrefix(note, "subscription.smart.") {
			note = "按「" + label + "」的习惯"
		}
		layers = append(layers, layer{
			note: note, isHabit: true, habit: h, label: label,
			resolution: h.Resolution, source: h.Source,
		})
	}
	picked := map[string]string{}
	origin := map[string]string{}
	shadow := ""
	for _, l := range layers {
		for _, field := range []string{"resolution", "source"} {
			value := l.resolution
			if field == "source" {
				value = l.source
			}
			if value == "" {
				continue
			}
			if _, ok := picked[field]; !ok {
				picked[field] = value
				origin[field] = l.note
			} else if value != picked[field] && shadow == "" && l.isHabit {
				scopePart := l.label
				if scopePart == "" {
					scopePart = smartScopeLabel(locale, l.habit.Scope, l.habit.Value, l.habit.Kind)
				}
				valPart := smartValueLabel(locale, field, value)
				shadow = i18n.T(locale, "subscription.smart.habitShadow", map[string]any{"scope": scopePart, "value": valPart})
				if shadow == "" || strings.HasPrefix(shadow, "subscription.smart.") {
					shadow = "「" + scopePart + "」是 " + valPart
				}
			}
		}
	}
	resolution := picked["resolution"]
	if resolution == "" {
		resolution = prefs.Resolution
	}
	source := picked["source"]
	if source == "" {
		source = prefs.Source
	}
	var notes []string
	seenNote := map[string]bool{}
	for _, field := range []string{"resolution", "source"} {
		if n, ok := origin[field]; ok && !seenNote[n] {
			seenNote[n] = true
			notes = append(notes, n)
		}
	}
	sep := i18n.T(locale, "subscription.smart.noteSeparator", nil)
	if sep == "" || sep == "subscription.smart.noteSeparator" {
		sep = " · "
	}
	qualityLabel := i18n.T(locale, "subscription.smart.prefer", map[string]any{
		"quality": smartQualityText(locale, resolution, source),
	})
	if qualityLabel == "" || qualityLabel == "subscription.smart.prefer" {
		qualityLabel = "优先 " + smartQualityText(locale, resolution, source)
	}

	factsLang := facts.Language
	understood := memory.understood()
	watchable := []string{}
	line := ""
	var question *smartQuestion
	if factsLang != "" {
		langLabel := smartLanguageLabel(locale, factsLang)
		understoodIt := false
		for _, k := range understood {
			if k == factsLang {
				understoodIt = true
				break
			}
		}
		if understoodIt {
			if factsLang != smartDefaultUnderstood {
				line = i18n.T(locale, "subscription.smart.understoodLine", map[string]any{"language": langLabel})
				if line == "" || line == "subscription.smart.understoodLine" {
					line = langLabel + " · 不需要字幕"
				}
			}
		} else {
			watchable = append(watchable, understood...)
			acceptableLabels := make([]string, 0, len(understood))
			for _, k := range understood {
				acceptableLabels = append(acceptableLabels, smartLanguageLabel(locale, k))
			}
			orSep := i18n.T(locale, "media.language.or", nil)
			if orSep == "" || orSep == "media.language.or" {
				orSep = "或"
			}
			acceptable := strings.Join(acceptableLabels, orSep)
			line = i18n.T(locale, "subscription.smart.subtitlesLine", map[string]any{"language": langLabel, "acceptable": acceptable})
			if line == "" || line == "subscription.smart.subtitlesLine" {
				line = langLabel + " · 只下带" + acceptable + "字幕的"
			}
			if !memory.answered(factsLang) {
				prompt := i18n.T(locale, "subscription.smart.languageQuestion", map[string]any{"language": langLabel, "acceptable": acceptable})
				if prompt == "" || prompt == "subscription.smart.languageQuestion" {
					prompt = "这是" + langLabel + "片，要" + acceptable + "字幕吗？"
				}
				subLabel := i18n.T(locale, "subscription.smart.requireSubtitles", map[string]any{"acceptable": acceptable})
				if subLabel == "" || subLabel == "subscription.smart.requireSubtitles" {
					subLabel = "要，只下带" + acceptable + "字幕的"
				}
				undLabel := i18n.T(locale, "subscription.smart.understoodAnswer", map[string]any{"language": langLabel})
				if undLabel == "" || undLabel == "subscription.smart.understoodAnswer" {
					undLabel = "不用，我看得懂" + langLabel
				}
				question = &smartQuestion{Language: factsLang, Prompt: prompt, SubtitlesLabel: subLabel, UnderstoodLabel: undLabel}
			}
		}
	}
	scopeOptions := []smartScopeOption{{Value: "only", Label: func() string {
		v := i18n.T(locale, "subscription.smart.onlyTitle", nil)
		if v == "" || v == "subscription.smart.onlyTitle" {
			return "只这部"
		}
		return v
	}()}}
	scopes := facts.scopes()
	for i := len(scopes) - 1; i >= 0; i-- {
		sc := scopes[i]
		scopeOptions = append(scopeOptions, smartScopeOption{
			Value: sc[0] + ":" + facts.Kind + ":" + sc[1],
			Label: smartScopeLabel(locale, sc[0], sc[1], facts.Kind),
		})
	}
	return smartResolved{
		Resolution: resolution, Source: source, WatchableLanguages: watchable,
		QualityLabel: qualityLabel, QualityNote: strings.Join(notes, sep), QualityShadow: shadow,
		SubtitleLanguage: factsLang, SubtitleLine: line, Question: question, ScopeOptions: scopeOptions,
	}
}

// ---------------------------------------------------------------------------
// DB access for smart profiles / memory
// ---------------------------------------------------------------------------

type smartProfileRow struct {
	Kind        string
	Revision    int
	Preferences smartPreferences
}

func (a *App) getSmartProfile(ctx context.Context, kind string) (*smartProfileRow, error) {
	var rev int
	var raw string
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT revision, preferences FROM smart_profile WHERE kind = ?`, kind).Scan(&rev, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	prefs, _ := parseSmartPreferencesRaw(raw)
	return &smartProfileRow{Kind: kind, Revision: rev, Preferences: prefs}, nil
}

func smartConflictErr() error {
	return apperr.New(http.StatusConflict, "SMART_VERSION_CONFLICT", "errors.subscription.settingsChanged", nil)
}

func (a *App) saveSmartProfile(ctx context.Context, kind string, prefs smartPreferences, revision int) error {
	now := m3Now()
	prefsJSON := jsonTextOf(prefs.toMap())
	tx, err := a.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if revision == 0 {
		var existing int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM smart_profile WHERE kind = ?`, kind).Scan(&existing)
		if err == nil {
			return smartConflictErr()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO smart_profile (created_at, updated_at, kind, revision, preferences) VALUES (?,?,?,?,?)`,
			now, now, kind, 1, prefsJSON); err != nil {
			return err
		}
	} else {
		res, err := tx.ExecContext(ctx, `UPDATE smart_profile SET preferences = ?, revision = ?, updated_at = ? WHERE kind = ? AND revision = ?`,
			prefsJSON, revision+1, now, kind, revision)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return smartConflictErr()
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return a.applySmartToSubscriptions(ctx, []string{kind})
}

func (a *App) saveSmartDefaults(ctx context.Context, shared smartPreferences, movieWait, tvWait, movieRev, tvRev int) error {
	if movieWait%3600 != 0 || movieWait < 0 || movieWait > 604800 || tvWait%3600 != 0 || tvWait < 0 || tvWait > 604800 {
		return apperr.BadRequest("errors.subscription.waitLimit", nil)
	}
	now := m3Now()
	tx, err := a.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, item := range []struct {
		kind string
		wait int
		rev  int
	}{{"movie", movieWait, movieRev}, {"tv", tvWait, tvRev}} {
		prefs := shared
		prefs.WaitSeconds = item.wait
		prefsJSON := jsonTextOf(prefs.toMap())
		if item.rev == 0 {
			var existing int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM smart_profile WHERE kind = ?`, item.kind).Scan(&existing)
			if err == nil {
				return smartConflictErr()
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO smart_profile (created_at, updated_at, kind, revision, preferences) VALUES (?,?,?,?,?)`,
				now, now, item.kind, 1, prefsJSON); err != nil {
				return err
			}
		} else {
			res, err := tx.ExecContext(ctx, `UPDATE smart_profile SET preferences = ?, revision = ?, updated_at = ? WHERE kind = ? AND revision = ?`,
				prefsJSON, item.rev+1, now, item.kind, item.rev)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return smartConflictErr()
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return a.applySmartToSubscriptions(ctx, []string{"movie", "tv"})
}

func (a *App) loadSmartMemory(ctx context.Context) (smartMemory, error) {
	var rev int
	var langsRaw, habitsRaw string
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT revision, languages, habits FROM smart_memory WHERE id = 1`).Scan(&rev, &langsRaw, &habitsRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return smartMemory{Revision: 0, Languages: []smartLanguageAnswer{}, Habits: []smartQualityHabit{}}, nil
	}
	if err != nil {
		return smartMemory{}, err
	}
	m := smartMemory{Revision: rev}
	_ = json.Unmarshal([]byte(langsRaw), &m.Languages)
	_ = json.Unmarshal([]byte(habitsRaw), &m.Habits)
	if m.Languages == nil {
		m.Languages = []smartLanguageAnswer{}
	}
	if m.Habits == nil {
		m.Habits = []smartQualityHabit{}
	}
	return m, nil
}

func (a *App) storeSmartMemory(ctx context.Context, m smartMemory, expected int) error {
	now := m3Now()
	langsJSON := jsonTextOf(m.Languages)
	if m.Languages == nil {
		langsJSON = "[]"
	}
	habitsJSON := jsonTextOf(m.Habits)
	if m.Habits == nil {
		habitsJSON = "[]"
	}
	var existingRev int
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT revision FROM smart_memory WHERE id = 1`).Scan(&existingRev)
	if errors.Is(err, sql.ErrNoRows) {
		if expected != 0 {
			return smartConflictErr()
		}
		_, err = a.DB.SQL.ExecContext(ctx, `INSERT INTO smart_memory (created_at, updated_at, id, revision, languages, habits) VALUES (?,?,?,?,?,?)`,
			now, now, 1, expected+1, langsJSON, habitsJSON)
		return err
	}
	if err != nil {
		return err
	}
	res, err := a.DB.SQL.ExecContext(ctx, `UPDATE smart_memory SET languages = ?, habits = ?, revision = ?, updated_at = ? WHERE id = 1 AND revision = ?`,
		langsJSON, habitsJSON, expected+1, now, expected)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return smartConflictErr()
	}
	return nil
}

func (a *App) factsForSmart(ctx context.Context, item *mediaItemRow) smartFacts {
	facts := smartFacts{Kind: item.Kind, Title: item.Title}
	if item.OriginalLang.Valid {
		facts.Language = smartLanguageKey(item.OriginalLang.String)
	}
	if item.OriginCountry.Valid {
		for _, v := range parseJSONArray(item.OriginCountry.String) {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				facts.Region = strings.TrimSpace(s)
				break
			}
		}
	}
	if facts.Kind == "tv" && item.Studios.Valid {
		for _, v := range parseJSONArray(item.Studios.String) {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				facts.Network = strings.TrimSpace(s)
				break
			}
		}
	}
	if item.SeriesKey.Valid {
		facts.SeriesKey = strings.TrimSpace(item.SeriesKey.String)
	}
	return facts
}

func (a *App) seriesSmartOverride(ctx context.Context, facts smartFacts, excludeID int64) (*smartQualityOverride, error) {
	if facts.SeriesKey == "" {
		return nil, nil
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT s.id, s.smart_overrides, mi.title
		FROM subscription s JOIN media_item mi ON mi.id = s.media_item_id
		JOIN media_metadata mm ON mm.media_item_id = mi.id
		WHERE mm.series_key = ? AND s.selection_mode = 'smart' AND s.smart_overrides IS NOT NULL
		ORDER BY s.id DESC`, facts.SeriesKey)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var raw, title sql.NullString
		if err := rows.Scan(&id, &raw, &title); err != nil {
			return nil, err
		}
		if id == excludeID || !raw.Valid || strings.TrimSpace(raw.String) == "" {
			continue
		}
		var o smartQualityOverride
		if err := json.Unmarshal([]byte(raw.String), &o); err != nil {
			continue
		}
		if o.Resolution != "" || o.Source != "" {
			return &smartQualityOverride{Resolution: o.Resolution, Source: o.Source, Origin: "series", SeriesTitle: title.String}, nil
		}
	}
	return nil, rows.Err()
}

type smartPlanResult struct {
	Profile  *smartProfileRow
	Prefs    *smartPreferences
	Memory   smartMemory
	Facts    smartFacts
	Resolved *smartResolved
	Series   *smartQualityOverride
}

func (a *App) smartPlanFor(ctx context.Context, locale string, item *mediaItemRow, excludeSubID int64) (*smartPlanResult, error) {
	facts := a.factsForSmart(ctx, item)
	profile, err := a.getSmartProfile(ctx, facts.Kind)
	if err != nil {
		return nil, err
	}
	memory, err := a.loadSmartMemory(ctx)
	if err != nil {
		return nil, err
	}
	series, err := a.seriesSmartOverride(ctx, facts, excludeSubID)
	if err != nil {
		return nil, err
	}
	plan := &smartPlanResult{Profile: profile, Memory: memory, Facts: facts, Series: series}
	if profile != nil {
		prefs := profile.Preferences
		plan.Prefs = &prefs
		resolved := resolveSmart(locale, prefs, facts, memory, nil, series)
		plan.Resolved = &resolved
	}
	return plan, nil
}

type smartChoice struct {
	LanguageAnswer string
	Resolution     string
	Source         string
	Scope          string
	MemoryRevision *int64
}

// freezeSmart resolves the policy for a new smart subscription, writing admin
// answers into memory first (mirroring smart_memory.freeze_smart).
func (a *App) freezeSmart(ctx context.Context, item *mediaItemRow, revision *int64, choice *smartChoice, isAdmin bool) (string, string, error) {
	plan, err := a.smartPlanFor(ctx, "zh-Hans", item, 0)
	if err != nil {
		return "", "", err
	}
	if plan.Profile == nil || plan.Prefs == nil {
		return "", "", apperr.BadRequest("errors.subscription.smartSettingsRequiredGeneral", nil)
	}
	if revision == nil || *revision != int64(plan.Profile.Revision) {
		return "", "", smartConflictErr()
	}
	memory := plan.Memory
	facts := plan.Facts
	prefs := *plan.Prefs
	changed := false
	var override *smartQualityOverride
	if choice != nil && isAdmin {
		if choice.MemoryRevision != nil && *choice.MemoryRevision != int64(memory.Revision) {
			return "", "", smartConflictErr()
		}
		now := m3Now()
		if (choice.LanguageAnswer == "subtitles" || choice.LanguageAnswer == "understood") && facts.Language != "" && facts.Language != smartDefaultUnderstood {
			understood := choice.LanguageAnswer == "understood"
			var current *smartLanguageAnswer
			for i := range memory.Languages {
				if memory.Languages[i].Key == facts.Language {
					current = &memory.Languages[i]
					break
				}
			}
			if current == nil || current.Understood != understood {
				memory = memory.withLanguage(facts.Language, understood, facts.Title, now)
				changed = true
			}
		}
		baseline := resolveSmart("zh-Hans", prefs, facts, memory, nil, plan.Series)
		diffRes, diffSrc := "", ""
		if choice.Resolution != "" && choice.Resolution != baseline.Resolution {
			diffRes = choice.Resolution
		}
		if choice.Source != "" && choice.Source != baseline.Source {
			diffSrc = choice.Source
		}
		if diffRes != "" || diffSrc != "" {
			scope := choice.Scope
			if scope == "" {
				scope = "only"
			}
			if scope == "only" {
				override = &smartQualityOverride{Resolution: diffRes, Source: diffSrc, Origin: "only"}
			} else {
				var parsedScope, parsedValue string
				for _, sc := range facts.scopes() {
					if scope == sc[0]+":"+facts.Kind+":"+sc[1] {
						parsedScope, parsedValue = sc[0], sc[1]
						break
					}
				}
				if parsedScope == "" {
					return "", "", apperr.BadRequest("errors.subscription.memoryScopeMissing", nil)
				}
				key := parsedScope + ":" + facts.Kind + ":" + parsedValue
				var existing *smartQualityHabit
				for i := range memory.Habits {
					if memory.Habits[i].key() == key {
						existing = &memory.Habits[i]
						break
					}
				}
				merged := smartQualityHabit{Scope: parsedScope, Value: parsedValue, Kind: facts.Kind, SourceTitle: facts.Title, At: now}
				if existing != nil {
					merged.Resolution, merged.Source = existing.Resolution, existing.Source
				}
				if diffRes != "" {
					merged.Resolution = diffRes
				}
				if diffSrc != "" {
					merged.Source = diffSrc
				}
				memory = memory.withHabit(merged)
				changed = true
			}
		}
		if changed {
			if err := a.storeSmartMemory(ctx, memory, plan.Memory.Revision); err != nil {
				return "", "", err
			}
			memory.Revision = plan.Memory.Revision + 1
		}
	}
	if override == nil && plan.Series != nil {
		override = plan.Series
	}
	resolved := resolveSmart("zh-Hans", prefs, facts, memory, override, nil)
	policy := resolved.policy(prefs, facts.Kind, plan.Profile.Revision)
	overridesJSON := ""
	if override != nil {
		overridesJSON = jsonTextOf(override)
	}
	return jsonTextOf(policy), overridesJSON, nil
}

func (a *App) readSmartPolicy(sub *subRow) (map[string]any, bool) {
	if sub.SelectionMode != "smart" || !sub.SmartPolicy.Valid || strings.TrimSpace(sub.SmartPolicy.String) == "" {
		return nil, false
	}
	var policy map[string]any
	if err := json.Unmarshal([]byte(sub.SmartPolicy.String), &policy); err != nil {
		return nil, false
	}
	if k, _ := policy["kind"].(string); k != sub.Kind || k == "" {
		return nil, false
	}
	if r, _ := policy["resolution"].(string); r == "" {
		return nil, false
	}
	if s, _ := policy["source"].(string); s == "" {
		return nil, false
	}
	return policy, true
}

func (a *App) resolveSmartSubscription(ctx context.Context, locale string, sub *subRow, memory *smartMemory) (*smartResolved, map[string]any, bool) {
	item, err := a.getMediaItemRow(ctx, sub.MediaItemID)
	if err != nil || item == nil {
		return nil, nil, false
	}
	profile, err := a.getSmartProfile(ctx, sub.Kind)
	if err != nil || profile == nil {
		return nil, nil, false
	}
	var mem smartMemory
	if memory != nil {
		mem = *memory
	} else {
		mem, err = a.loadSmartMemory(ctx)
		if err != nil {
			return nil, nil, false
		}
	}
	facts := a.factsForSmart(ctx, item)
	var override *smartQualityOverride
	if sub.SmartOverrides.Valid && strings.TrimSpace(sub.SmartOverrides.String) != "" {
		var o smartQualityOverride
		if json.Unmarshal([]byte(sub.SmartOverrides.String), &o) == nil && (o.Resolution != "" || o.Source != "") {
			override = &o
		}
	}
	resolved := resolveSmart(locale, profile.Preferences, facts, mem, override, nil)
	policy := resolved.policy(profile.Preferences, sub.Kind, profile.Revision)
	return &resolved, policy, true
}

func (a *App) applySmartToSubscriptions(ctx context.Context, kinds []string) error {
	memory, err := a.loadSmartMemory(ctx)
	if err != nil {
		return err
	}
	query := `SELECT ` + subCols + ` FROM subscription WHERE selection_mode = 'smart'`
	args := []any{}
	if len(kinds) > 0 {
		ph := make([]string, len(kinds))
		for i, k := range kinds {
			ph[i] = "?"
			args = append(args, k)
		}
		query += " AND kind IN (" + strings.Join(ph, ",") + ")"
	}
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	var subs []*subRow
	for rows.Next() {
		sub, err := scanSubRow(rows)
		if err != nil {
			_ = rows.Close()
			return err
		}
		subs = append(subs, sub)
	}
	_ = rows.Close()
	now := m3Now()
	nowTime := time.Now().UTC()
	for _, sub := range subs {
		_, policy, ok := a.resolveSmartSubscription(ctx, "zh-Hans", sub, &memory)
		if !ok {
			continue
		}
		newJSON := jsonTextOf(policy)
		oldJSON := ""
		if sub.SmartPolicy.Valid && strings.TrimSpace(sub.SmartPolicy.String) != "" {
			var old map[string]any
			if json.Unmarshal([]byte(sub.SmartPolicy.String), &old) == nil {
				oldJSON = jsonTextOf(old)
			}
		}
		if oldJSON == newJSON {
			continue
		}
		if _, err := a.DB.SQL.ExecContext(ctx, `UPDATE subscription SET smart_policy = ?, updated_at = ? WHERE id = ?`, newJSON, now, sub.ID); err != nil {
			return err
		}
		_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE wanted_item SET next_selection_at = ? WHERE subscription_id = ? AND status = 'wanted' AND next_selection_at > ?`,
			settings.FormatDBTime(nowTime), sub.ID, settings.FormatDBTime(nowTime))
		if sub.Status == "completed" {
			continue
		}
		waitRef := map[string]any{"message_key": "subscription.smart.noWait", "params": map[string]any{}}
		if ws := int(intValue(policy["wait_seconds"])); ws > 0 {
			waitRef = map[string]any{"message_key": "subscription.smart.waitHours", "params": map[string]any{"count": ws / 3600}}
		}
		res, _ := policy["resolution"].(string)
		src, _ := policy["source"].(string)
		subsYes := "no"
		if wl, ok := policy["watchable_languages"].([]string); ok && len(wl) > 0 {
			subsYes = "yes"
		} else if arr, ok := policy["watchable_languages"].([]any); ok && len(arr) > 0 {
			subsYes = "yes"
		}
		upYes := "no"
		if b, _ := policy["allow_upgrade"].(bool); b {
			upYes = "yes"
		}
		_ = a.addActivity(ctx, sub.ID, nil, "adjusted", "subscription.smart.policyAdjusted", map[string]any{
			"wait": waitRef, "target": res + " " + src, "subtitles": subsYes, "upgrade": upYes,
		}, map[string]any{"smart_policy": policy})
	}
	return nil
}

func (a *App) smartPlanView(ctx context.Context, locale string, item *mediaItemRow, isAdmin bool) (map[string]any, error) {
	plan, err := a.smartPlanFor(ctx, locale, item, 0)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"configured": false, "allow_upgrade": true, "profile_revision": 0,
		"memory_revision": plan.Memory.Revision, "resolution": nil, "source": nil,
		"quality_label": nil, "quality_note": nil, "quality_shadow": nil, "wait_label": nil,
		"subtitle_language": nil, "subtitle_language_label": nil, "subtitle_understood": nil,
		"subtitle_line": nil, "question": nil, "subtitle_edit_question": nil,
		"scope_options": []any{}, "can_edit": isAdmin,
	}
	if plan.Profile == nil || plan.Prefs == nil || plan.Resolved == nil {
		return out, nil
	}
	prefs := *plan.Prefs
	resolved := *plan.Resolved
	out["configured"] = true
	out["allow_upgrade"] = prefs.AllowUpgrade
	out["profile_revision"] = plan.Profile.Revision
	out["resolution"] = resolved.Resolution
	out["source"] = resolved.Source
	out["quality_label"] = resolved.QualityLabel
	if resolved.QualityNote != "" {
		out["quality_note"] = resolved.QualityNote
	}
	if resolved.QualityShadow != "" {
		out["quality_shadow"] = resolved.QualityShadow
	}
	waitStr := i18n.T(locale, "subscription.smart.asap", nil)
	if prefs.WaitSeconds > 0 {
		if prefs.WaitSeconds%86400 == 0 {
			waitStr = i18n.T(locale, "subscription.smart.waitDays", map[string]any{"count": prefs.WaitSeconds / 86400})
		} else {
			waitStr = i18n.T(locale, "subscription.smart.waitHours", map[string]any{"count": prefs.WaitSeconds / 3600})
		}
	}
	up := "no"
	if prefs.AllowUpgrade {
		up = "yes"
	}
	strict := "no"
	if prefs.StrictResolution {
		strict = "yes"
	}
	resLabel := "1080p"
	if resolved.Resolution == "2160p" {
		resLabel = "4K"
	}
	waitLabel := i18n.T(locale, "subscription.smart.waitPlan", map[string]any{
		"wait": waitStr, "upgrade": up, "strict": strict, "resolution": resLabel,
	})
	out["wait_label"] = waitLabel
	if resolved.SubtitleLanguage != "" {
		langLabel := smartLanguageLabel(locale, resolved.SubtitleLanguage)
		out["subtitle_language"] = resolved.SubtitleLanguage
		out["subtitle_language_label"] = langLabel
		out["subtitle_understood"] = len(resolved.WatchableLanguages) == 0
		if resolved.SubtitleLine != "" {
			out["subtitle_line"] = resolved.SubtitleLine
		}
		if isAdmin {
			var subLabel string
			if len(resolved.WatchableLanguages) > 0 {
				labels := make([]string, 0, len(resolved.WatchableLanguages))
				for _, k := range resolved.WatchableLanguages {
					labels = append(labels, smartLanguageLabel(locale, k))
				}
				orSep := i18n.T(locale, "media.language.or", nil)
				subLabel = i18n.T(locale, "subscription.smart.requireSubtitles", map[string]any{"acceptable": strings.Join(labels, orSep)})
			} else {
				subLabel = i18n.T(locale, "subscription.smart.genericRequireSubtitles", nil)
			}
			out["subtitle_edit_question"] = map[string]any{
				"language":         resolved.SubtitleLanguage,
				"prompt":           i18n.T(locale, "subscription.smart.editLanguageQuestion", map[string]any{"language": langLabel}),
				"subtitles_label":  subLabel,
				"understood_label": i18n.T(locale, "subscription.smart.understoodAnswer", map[string]any{"language": langLabel}),
			}
		}
	}
	if resolved.Question != nil && isAdmin {
		out["question"] = map[string]any{
			"language": resolved.Question.Language, "prompt": resolved.Question.Prompt,
			"subtitles_label": resolved.Question.SubtitlesLabel, "understood_label": resolved.Question.UnderstoodLabel,
		}
	}
	opts := make([]any, 0, len(resolved.ScopeOptions))
	for _, o := range resolved.ScopeOptions {
		opts = append(opts, map[string]any{"value": o.Value, "label": o.Label})
	}
	out["scope_options"] = opts
	return out, nil
}

func (a *App) decorateSmartDetail(ctx context.Context, locale string, sub *subRow, item *mediaItemRow, view map[string]any) {
	policy, ok := a.readSmartPolicy(sub)
	if !ok {
		view["smart_status"] = "invalid_policy"
		view["smart_policy"] = nil
		return
	}
	view["smart_status"] = "active"
	view["smart_policy"] = policy
	resolved, _, ok := a.resolveSmartSubscription(ctx, locale, sub, nil)
	if !ok || resolved == nil {
		return
	}
	if resolved.QualityNote != "" {
		view["smart_quality_note"] = resolved.QualityNote
	}
	if resolved.SubtitleLanguage != "" && resolved.SubtitleLine != "" {
		view["smart_subtitle"] = map[string]any{
			"language":       resolved.SubtitleLanguage,
			"language_label": smartLanguageLabel(locale, resolved.SubtitleLanguage),
			"line":           resolved.SubtitleLine,
			"understood":     len(resolved.WatchableLanguages) == 0,
		}
	}
}

// ---------------------------------------------------------------------------
// Smart defaults / profile / memory handlers
// ---------------------------------------------------------------------------

func validationDetails(body any) []map[string]any { return nil }

func (a *App) smartDefaultsView(ctx context.Context, locale string) (map[string]any, error) {
	movie, err := a.getSmartProfile(ctx, "movie")
	if err != nil {
		return nil, err
	}
	tv, err := a.getSmartProfile(ctx, "tv")
	if err != nil {
		return nil, err
	}
	base := defaultSmartPreferences()
	if movie != nil {
		base = movie.Preferences
	} else if tv != nil {
		base = tv.Preferences
	}
	movieRev, tvRev := 0, 0
	movieWait, tvWait := 86400, 10800
	if movie != nil {
		movieRev = movie.Revision
		movieWait = movie.Preferences.WaitSeconds
	}
	if tv != nil {
		tvRev = tv.Revision
		tvWait = tv.Preferences.WaitSeconds
	}
	return map[string]any{
		"configured":         movie != nil && tv != nil,
		"movie_revision":     movieRev,
		"tv_revision":        tvRev,
		"resolution":         base.Resolution,
		"source":             base.Source,
		"allow_upgrade":      base.AllowUpgrade,
		"strict_resolution":  base.StrictResolution,
		"movie_wait_seconds": movieWait,
		"tv_wait_seconds":    tvWait,
	}, nil
}

func (a *App) handleSmartDefaultsGet(w http.ResponseWriter, r *http.Request) {
	p := principalFromContext(r.Context())
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	view, err := a.smartDefaultsView(r.Context(), localeFrom(r))
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return
	}
	writeOK(w, view, "")
}

func (a *App) handleSmartDefaultsPut(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	shared := defaultSmartPreferences()
	if v, ok := obj["resolution"].(string); !ok || (v != "1080p" && v != "2160p") {
		details = append(details, detail("literal_error", []string{"body", "resolution"}, "Input should be '1080p' or '2160p'", obj["resolution"]))
	} else {
		shared.Resolution = v
	}
	if v, ok := obj["source"].(string); !ok || (v != "web-dl" && v != "blu-ray" && v != "remux") {
		details = append(details, detail("literal_error", []string{"body", "source"}, "Input should be 'web-dl', 'blu-ray' or 'remux'", obj["source"]))
	} else {
		shared.Source = v
	}
	reqInt := func(key string) (int, bool) {
		v, present := obj[key]
		if !present || v == nil {
			details = append(details, detail("missing", []string{"body", key}, "Field required", nil))
			return 0, false
		}
		n, ok := decodeJSONNumberInt(v)
		if !ok {
			details = append(details, detail("int_parsing", []string{"body", key}, "Input should be a valid integer", v))
			return 0, false
		}
		return int(n), true
	}
	movieRev, ok1 := reqInt("movie_revision")
	tvRev, ok2 := reqInt("tv_revision")
	movieWait, ok3 := reqInt("movie_wait_seconds")
	tvWait, ok4 := reqInt("tv_wait_seconds")
	if ok1 && movieRev < 0 {
		details = append(details, detail("greater_than_equal", []string{"body", "movie_revision"}, "Input should be greater than or equal to 0", obj["movie_revision"]))
	}
	if ok2 && tvRev < 0 {
		details = append(details, detail("greater_than_equal", []string{"body", "tv_revision"}, "Input should be greater than or equal to 0", obj["tv_revision"]))
	}
	if ok3 && (movieWait < 0 || movieWait > 604800) {
		details = append(details, detail("greater_than_equal", []string{"body", "movie_wait_seconds"}, "Input should be between 0 and 604800", obj["movie_wait_seconds"]))
	}
	if ok4 && (tvWait < 0 || tvWait > 604800) {
		details = append(details, detail("greater_than_equal", []string{"body", "tv_wait_seconds"}, "Input should be between 0 and 604800", obj["tv_wait_seconds"]))
	}
	if v, present := obj["allow_upgrade"]; present && v != nil {
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_parsing", []string{"body", "allow_upgrade"}, "Input should be a valid boolean", v))
		} else {
			shared.AllowUpgrade = b
		}
	}
	if v, present := obj["strict_resolution"]; present && v != nil {
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_parsing", []string{"body", "strict_resolution"}, "Input should be a valid boolean", v))
		} else {
			shared.StrictResolution = b
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if err := a.saveSmartDefaults(ctx, shared, movieWait, tvWait, movieRev, tvRev); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.smartDefaultsView(ctx, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "")
}

func (a *App) handleSmartProfileGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	kind := chi.URLParam(r, "kind")
	if kind != "movie" && kind != "tv" {
		validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"path", "kind"}, "Input should be 'movie' or 'tv'", kind)})
		return
	}
	row, err := a.getSmartProfile(ctx, kind)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var prefs any
	rev := 0
	if row != nil {
		rev = row.Revision
		prefs = row.Preferences.toMap()
	}
	writeOK(w, map[string]any{"kind": kind, "revision": rev, "preferences": prefs}, "")
}

func (a *App) handleSmartProfilePut(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	kind := chi.URLParam(r, "kind")
	if kind != "movie" && kind != "tv" {
		validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"path", "kind"}, "Input should be 'movie' or 'tv'", kind)})
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	var revision int
	if v, present := obj["revision"]; !present || v == nil {
		details = append(details, detail("missing", []string{"body", "revision"}, "Field required", nil))
	} else if n, ok := decodeJSONNumberInt(v); !ok {
		details = append(details, detail("int_parsing", []string{"body", "revision"}, "Input should be a valid integer", v))
	} else if n < 0 {
		details = append(details, detail("greater_than_equal", []string{"body", "revision"}, "Input should be greater than or equal to 0", v))
	} else {
		revision = int(n)
	}
	prefs := defaultSmartPreferences()
	prefRaw, present := obj["preferences"]
	if !present || prefRaw == nil {
		details = append(details, detail("missing", []string{"body", "preferences"}, "Field required", nil))
	} else if pm, ok := prefRaw.(map[string]any); !ok {
		details = append(details, detail("dict_type", []string{"body", "preferences"}, "Input should be a valid dictionary", prefRaw))
	} else {
		if v, ok := pm["resolution"]; ok && v != nil {
			s, ok := v.(string)
			if !ok || (s != "1080p" && s != "2160p") {
				details = append(details, detail("literal_error", []string{"body", "preferences", "resolution"}, "Input should be '1080p' or '2160p'", v))
			} else {
				prefs.Resolution = s
			}
		}
		if v, ok := pm["source"]; ok && v != nil {
			s, ok := v.(string)
			if !ok || (s != "web-dl" && s != "blu-ray" && s != "remux") {
				details = append(details, detail("literal_error", []string{"body", "preferences", "source"}, "Input should be 'web-dl', 'blu-ray' or 'remux'", v))
			} else {
				prefs.Source = s
			}
		}
		if v, ok := pm["wait_seconds"]; ok && v != nil {
			n, ok := decodeJSONNumberInt(v)
			if !ok {
				details = append(details, detail("int_parsing", []string{"body", "preferences", "wait_seconds"}, "Input should be a valid integer", v))
			} else if n < 0 || n > 604800 {
				details = append(details, detail("greater_than_equal", []string{"body", "preferences", "wait_seconds"}, "Input should be between 0 and 604800", v))
			} else {
				prefs.WaitSeconds = int(n)
			}
		}
		if v, ok := pm["allow_upgrade"]; ok && v != nil {
			b, ok := v.(bool)
			if !ok {
				details = append(details, detail("bool_parsing", []string{"body", "preferences", "allow_upgrade"}, "Input should be a valid boolean", v))
			} else {
				prefs.AllowUpgrade = b
			}
		}
		if v, ok := pm["strict_resolution"]; ok && v != nil {
			b, ok := v.(bool)
			if !ok {
				details = append(details, detail("bool_parsing", []string{"body", "preferences", "strict_resolution"}, "Input should be a valid boolean", v))
			} else {
				prefs.StrictResolution = b
			}
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if prefs.WaitSeconds%3600 != 0 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.waitLimit", nil))
		return
	}
	if err := a.saveSmartProfile(ctx, kind, prefs, revision); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, err := a.getSmartProfile(ctx, kind)
	if err != nil || row == nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"kind": kind, "revision": row.Revision, "preferences": row.Preferences.toMap()}, "")
}

func (a *App) smartMemoryView(ctx context.Context, locale string) (map[string]any, error) {
	memory, err := a.loadSmartMemory(ctx)
	if err != nil {
		return nil, err
	}
	languages := []any{map[string]any{"key": smartDefaultUnderstood, "label": smartLanguageLabel(locale, smartDefaultUnderstood), "removable": false}}
	var understood []smartLanguageAnswer
	keySet := map[string]bool{smartDefaultUnderstood: true}
	for _, a := range memory.Languages {
		if a.Understood && a.Key != smartDefaultUnderstood {
			understood = append(understood, a)
			keySet[a.Key] = true
		}
	}
	sort.SliceStable(understood, func(i, j int) bool { return understood[i].At < understood[j].At })
	for _, ans := range understood {
		item := map[string]any{"key": ans.Key, "label": smartLanguageLabel(locale, ans.Key), "removable": true}
		if ans.SourceTitle != "" {
			item["source_title"] = ans.SourceTitle
		} else {
			item["source_title"] = nil
		}
		languages = append(languages, item)
	}
	addable := []any{}
	for _, k := range smartCommonLanguages {
		if !keySet[k] {
			addable = append(addable, map[string]any{"key": k, "label": smartLanguageLabel(locale, k)})
		}
	}
	habits := []any{}
	for _, h := range memory.Habits {
		if h.Resolution == "" && h.Source == "" {
			continue
		}
		var qlabel string
		if h.Resolution != "" && h.Source != "" {
			qlabel = smartQualityText(locale, h.Resolution, h.Source)
		} else if h.Resolution != "" {
			qlabel = smartResolutionLabel(h.Resolution)
		} else {
			qlabel = smartValueLabel(locale, "source", h.Source)
		}
		var sourceTitle any
		if h.SourceTitle != "" {
			sourceTitle = h.SourceTitle
		}
		habits = append(habits, map[string]any{
			"key": h.key(), "label": smartScopeLabel(locale, h.Scope, h.Value, h.Kind),
			"quality_label": qlabel, "source_title": sourceTitle,
		})
	}
	return map[string]any{
		"revision":          memory.Revision,
		"languages":         languages,
		"addable_languages": addable,
		"habits":            habits,
	}, nil
}

func (a *App) handleSmartMemoryGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !requireAdminPrincipal(w, r, principalFromContext(ctx)) {
		return
	}
	view, err := a.smartMemoryView(ctx, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "")
}

func (a *App) handleSmartMemoryPatch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !requireAdminPrincipal(w, r, principalFromContext(ctx)) {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	revRaw, present := obj["revision"]
	var revision int
	if !present || revRaw == nil {
		details = append(details, detail("missing", []string{"body", "revision"}, "Field required", nil))
	} else if n, ok := decodeJSONNumberInt(revRaw); !ok {
		details = append(details, detail("int_parsing", []string{"body", "revision"}, "Input should be a valid integer", revRaw))
	} else if n < 0 {
		details = append(details, detail("greater_than_equal", []string{"body", "revision"}, "Input should be greater than or equal to 0", revRaw))
	} else {
		revision = int(n)
	}
	var language *string
	if v, ok := obj["language"]; ok && v != nil {
		s, ok := v.(string)
		if !ok || len(s) < 1 || len(s) > 16 {
			details = append(details, detail("string_type", []string{"body", "language"}, "Input should be a valid string", v))
		} else {
			language = &s
		}
	}
	var understood *bool
	if v, ok := obj["understood"]; ok && v != nil {
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_parsing", []string{"body", "understood"}, "Input should be a valid boolean", v))
		} else {
			understood = &b
		}
	}
	var removeHabit *string
	if v, ok := obj["remove_habit"]; ok && v != nil {
		s, ok := v.(string)
		if !ok || len(s) > 200 {
			details = append(details, detail("string_type", []string{"body", "remove_habit"}, "Input should be a valid string", v))
		} else {
			removeHabit = &s
		}
	}
	if len(details) == 0 {
		if (language == nil) == (removeHabit == nil) {
			details = append(details, detail("value_error", []string{"body"}, i18n.T(locale, "errors.subscriptionInput.languageOneChange", nil), nil))
		} else if language != nil && understood == nil {
			details = append(details, detail("value_error", []string{"body"}, i18n.T(locale, "errors.subscriptionInput.languageUnderstood", nil), nil))
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	memory, err := a.loadSmartMemory(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if revision != memory.Revision {
		writeAppError(w, r, locale, smartConflictErr())
		return
	}
	expected := memory.Revision
	if language != nil {
		key := strings.ToLower(strings.TrimSpace(*language))
		if key == smartDefaultUnderstood {
			writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.chineseRequired", nil))
			return
		}
		if _, ok := smartLanguageLabels[key]; !ok {
			writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.languageUnsupported", nil))
			return
		}
		sourceTitle := ""
		for _, a := range memory.Languages {
			if a.Key == key {
				sourceTitle = a.SourceTitle
				break
			}
		}
		memory = memory.withLanguage(key, *understood, sourceTitle, m3Now())
	} else {
		found := false
		for _, h := range memory.Habits {
			if h.key() == *removeHabit {
				found = true
				break
			}
		}
		if !found {
			writeAppError(w, r, locale, apperr.NotFound("errors.subscription.habitMissing", nil))
			return
		}
		memory = memory.withoutHabit(*removeHabit)
	}
	if err := a.storeSmartMemory(ctx, memory, expected); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	memory.Revision = expected + 1
	if err := a.applySmartToSubscriptions(ctx, []string{"movie", "tv"}); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.smartMemoryView(ctx, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "")
}

// ---------------------------------------------------------------------------
// Title preview
// ---------------------------------------------------------------------------

func (a *App) handleTitlePreview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireSubscribeCapability(w, r, p) {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	titleRef, _ := obj["title_ref"].(string)
	if strings.TrimSpace(titleRef) == "" {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "title_ref"}, "Field required", nil)})
		return
	}
	kind, tmdbID, err := parseTitleRef(titleRef)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if a.Library == nil {
		writeAppError(w, r, locale, apperr.New(http.StatusBadGateway, "UPSTREAM_ERROR", "errors.tmdb.notConfiguredDiscover", nil))
		return
	}
	id, err := a.Library.EnsureTMDBItem(ctx, kind, tmdbID, 0, "")
	if err != nil {
		var ae *apperr.Error
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			writeOK(w, map[string]any{"status": "not_found"}, "")
			return
		}
		writeAppError(w, r, locale, err)
		return
	}
	item, err := a.getMediaItemRow(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if item == nil {
		writeOK(w, map[string]any{"status": "not_found"}, "")
		return
	}
	episodes, err := a.loadEpisodes(ctx, item.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	collection, _, err := a.seasonCollection(ctx, item.ID, episodes, siteDate(time.Now().UTC()))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	smartView, err := a.smartPlanView(ctx, locale, item, p.IsAdmin)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var existingID any
	if sub, _ := a.getSubRowByMediaItem(ctx, item.ID); sub != nil {
		existingID = sub.ID
	}
	movieOwned := false
	if kind == "movie" {
		owned, err := a.ownedUnits(ctx, item.ID)
		if err == nil && owned[[2]int{0, 0}] {
			movieOwned = true
		}
	}
	writeOK(w, map[string]any{
		"status":                   "ready",
		"smart":                    smartView,
		"media":                    a.mediaBriefView(ctx, item),
		"seasons":                  collection,
		"existing_subscription_id": existingID,
		"movie_owned":              movieOwned,
		"suggested_seasons":        []int{},
		"candidates":               []any{},
		"douban_episodes":          nil,
	}, "")
}

// ---------------------------------------------------------------------------
// Dispatch routing preview / automation readiness
// ---------------------------------------------------------------------------

type routingLibrary struct {
	ID        int64
	Name      string
	Kind      string
	RootPaths []string
	IsDefault bool
	Source    string
}

func (l routingLibrary) primaryRoot() string {
	if len(l.RootPaths) == 0 {
		return ""
	}
	return strings.TrimRight(l.RootPaths[0], "/")
}

func (a *App) loadRoutingLibrary(ctx context.Context, id int64) (*routingLibrary, error) {
	var lib routingLibrary
	var rootsRaw string
	var isDefault int64
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT id, name, kind, root_paths, is_default, source FROM library WHERE id = ?`, id).
		Scan(&lib.ID, &lib.Name, &lib.Kind, &rootsRaw, &isDefault, &lib.Source)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	lib.IsDefault = isDefault != 0
	_ = json.Unmarshal([]byte(rootsRaw), &lib.RootPaths)
	return &lib, nil
}

func (a *App) defaultRoutingLibrary(ctx context.Context, kind string) (*routingLibrary, error) {
	var id int64
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT id FROM library WHERE kind = ? ORDER BY is_default DESC, sort_order, id LIMIT 1`, kind).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a.loadRoutingLibrary(ctx, id)
}

func resolveDispatchRuleFromList(rules []*library.ImportWatchRule, libraryID int64, kind string) *library.ImportWatchRule {
	if libraryID != 0 {
		for _, r := range rules {
			if r.LibraryID != nil && *r.LibraryID == libraryID {
				return r
			}
		}
	}
	if kind != "" {
		for _, r := range rules {
			if r.LibraryID == nil && r.TargetPath == nil && r.Kind != nil && *r.Kind == kind {
				return r
			}
		}
		for _, r := range rules {
			if r.TargetPath != nil && r.Kind != nil && *r.Kind == kind {
				return r
			}
		}
	}
	return nil
}

func (a *App) listImportWatchRules(ctx context.Context) ([]*library.ImportWatchRule, error) {
	if a.Library != nil {
		return a.Library.ListRules(ctx)
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, source_path, strategy, library_id, kind, target_path, process_existing, baseline_done, created_at, updated_at FROM import_watch ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*library.ImportWatchRule
	for rows.Next() {
		var r library.ImportWatchRule
		var libID, pe, bd sql.NullInt64
		var kind, target sql.NullString
		if err := rows.Scan(&r.ID, &r.SourcePath, &r.Strategy, &libID, &kind, &target, &pe, &bd, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		if libID.Valid {
			v := libID.Int64
			r.LibraryID = &v
		}
		if kind.Valid {
			v := kind.String
			r.Kind = &v
		}
		if target.Valid {
			v := target.String
			r.TargetPath = &v
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

func (a *App) pathMappingsCover(path string, mappingsRaw sql.NullString) bool {
	if !mappingsRaw.Valid || strings.TrimSpace(mappingsRaw.String) == "" {
		return true
	}
	var mappings []dlPathMapping
	if json.Unmarshal([]byte(mappingsRaw.String), &mappings) != nil {
		return true
	}
	for _, m := range mappings {
		if path == m.Local || strings.HasPrefix(path, strings.TrimRight(m.Local, "/")+"/") {
			return true
		}
	}
	return false
}

func (a *App) previewDispatchRoute(ctx context.Context, kind string, libraryID *int64, tmdbID *int64, title *string, year *int64, downloaderID *int64) (map[string]any, error) {
	var lib *routingLibrary
	var routeMatched any
	var routeReason any
	var routeReasonKey any
	var routeReasonParams map[string]any
	var ruleSetID any
	var ruleSetName any
	var ruleSetMatched any
	var ruleSetReason any
	var ruleSetReasonKey any
	var ruleSetReasonParams map[string]any
	routedItemTitle := ""
	var routedItemYear *int64
	if libraryID == nil && tmdbID != nil {
		var item *mediaItemRow
		if kind != "" && tmdbID != nil {
			var id int64
			if err := a.DB.SQL.QueryRowContext(ctx, `SELECT id FROM media_item WHERE source='tmdb' AND kind=? AND external_id=?`, kind, strconv.FormatInt(*tmdbID, 10)).Scan(&id); err == nil {
				item, _ = a.getMediaItemRow(ctx, id)
			}
		}
		if item != nil {
			pickedID, reason, err := a.pickLibraryForItem(ctx, kind, item)
			if err != nil {
				return nil, err
			}
			if pickedID != 0 {
				lib, _ = a.loadRoutingLibrary(ctx, pickedID)
			}
			if reason != nil {
				routeMatched = true
				routeReasonKey, _ = reason["message_key"].(string)
				routeReasonParams, _ = reason["params"].(map[string]any)
				if k, _ := reason["message_key"].(string); k != "" {
					routeReason = i18n.T("zh-Hans", k, routeReasonParams)
				}
			} else {
				routeMatched = false
			}
			routedItemTitle = item.Title
			if item.Year.Valid {
				y := item.Year.Int64
				routedItemYear = &y
			}
			rsID, matched, rsReason, err := a.pickRuleSetForItem(ctx, kind)
			if err != nil {
				return nil, err
			}
			if rsID != 0 {
				ruleSetID = rsID
				if row, _ := a.getRuleSet(ctx, rsID); row != nil {
					ruleSetName = ruleSetDisplayName("zh-Hans", row)
				}
				ruleSetMatched = matched
				if rsReason != nil {
					ruleSetReasonKey, _ = rsReason["message_key"].(string)
					ruleSetReasonParams, _ = rsReason["params"].(map[string]any)
					if k, _ := rsReason["message_key"].(string); k != "" {
						ruleSetReason = i18n.T("zh-Hans", k, ruleSetReasonParams)
					}
				}
			}
		}
		if lib == nil {
			lib, _ = a.defaultRoutingLibrary(ctx, kind)
		}
	} else if libraryID != nil {
		var err error
		lib, err = a.loadRoutingLibrary(ctx, *libraryID)
		if err != nil {
			return nil, err
		}
		if lib == nil {
			return nil, apperr.NotFound("errors.subscription.libraryMissing", map[string]any{"id": *libraryID})
		}
		if kind != "" && lib.Kind != kind {
			return nil, apperr.BadRequest("errors.subscription.libraryKindMismatch", nil)
		}
	} else {
		lib, _ = a.defaultRoutingLibrary(ctx, kind)
	}
	if routedItemTitle == "" && itemTitleFromTMDB(ctx, a, kind, tmdbID) != "" {
		routedItemTitle = itemTitleFromTMDB(ctx, a, kind, tmdbID)
	}
	rules, err := a.listImportWatchRules(ctx)
	if err != nil {
		return nil, err
	}
	libID := int64(0)
	if lib != nil {
		libID = lib.ID
	}
	rule := resolveDispatchRuleFromList(rules, libID, kind)
	mode := "downloader_default"
	base := ""
	entryDir := ""
	var stagingPath any
	if rule != nil {
		mode = "watch"
		base = rule.SourcePath
		if rule.TargetPath != nil && *rule.TargetPath != "" {
			stagingPath = *rule.TargetPath
		}
	}
	entryTitle := routedItemTitle
	if entryTitle == "" && title != nil {
		entryTitle = *title
	}
	entryYear := routedItemYear
	if entryYear == nil && year != nil {
		entryYear = year
	}
	if entryTitle != "" && lib != nil {
		entryDir, _ = deriveLibraryPath(ctx, a.DB.SQL, lib.ID, entryTitle, entryYear)
	}
	if rule == nil {
		if lib != nil {
			root := lib.primaryRoot()
			if entryTitle != "" {
				if entryDir != "" {
					mode = "inplace"
					base = entryDir
				} else {
					mode = "downloader_default"
					base = ""
				}
			} else {
				base = root
				if base != "" {
					mode = "inplace"
				}
			}
		}
	}
	var dl *downloaderRow
	if downloaderID != nil {
		dl, _ = a.getDownloaderRow(ctx, *downloaderID)
	} else {
		row, err := scanDownloader(a.DB.SQL.QueryRowContext(ctx, "SELECT "+downloaderSelectCols+" FROM downloader_client WHERE is_default = 1 AND enabled = 1 AND status = 'active' ORDER BY id LIMIT 1"))
		if err == nil {
			dl = row
		}
	}
	ok := true
	var warningKey any
	warningParams := map[string]any{}
	warning := ""
	setWarning := func(key string, params map[string]any) {
		ok = false
		warningKey = key
		warningParams = params
		if params == nil {
			params = map[string]any{}
		}
		warning = i18n.T("zh-Hans", key, params)
	}
	if dl == nil {
		if downloaderID != nil {
			setWarning("download.preview.downloaderMissing", map[string]any{"id": *downloaderID})
		} else {
			setWarning("download.preview.defaultMissing", nil)
		}
	} else if !dl.Enabled || dl.Status != "active" {
		setWarning("download.preview.downloaderUnavailable", map[string]any{"name": dl.Name})
	} else if base == "" {
		setWarning("download.preview.noRoot", nil)
	} else if lib == nil {
		if stagingPath != nil {
			setWarning("download.preview.noStagingLibrary", nil)
		} else {
			setWarning("download.preview.noWatchLibrary", nil)
		}
	} else if dl.PathMappings.Valid && strings.TrimSpace(dl.PathMappings.String) != "" && !a.pathMappingsCover(base, dl.PathMappings) {
		setWarning("download.preview.unmapped", map[string]any{"path": base, "name": dl.Name})
	}
	var libIDVal, libNameVal, dlNameVal any
	if lib != nil {
		libIDVal = lib.ID
		libNameVal = lib.Name
	}
	if dl != nil {
		dlNameVal = dl.Name
	}
	return map[string]any{
		"mode": mode, "path": nilIfEmpty(base), "entry_dir": nilIfEmpty(entryDir), "staging_path": stagingPath,
		"library_id": libIDVal, "library_name": libNameVal, "downloader_name": dlNameVal,
		"route_matched": routeMatched, "route_reason": routeReason,
		"route_reason_key": routeReasonKey, "route_reason_params": routeReasonParams,
		"rule_set_id": ruleSetID, "rule_set_name": ruleSetName, "rule_set_matched": ruleSetMatched,
		"rule_set_reason": ruleSetReason, "rule_set_reason_key": ruleSetReasonKey, "rule_set_reason_params": ruleSetReasonParams,
		"ok": ok, "warning": nilIfEmpty(warning), "warning_key": warningKey,
		"warning_params": func() any {
			if warningKey == nil {
				return nil
			}
			return warningParams
		}(),
	}, nil
}

func itemTitleFromTMDB(ctx context.Context, a *App, kind string, tmdbID *int64) string {
	if tmdbID == nil || kind == "" {
		return ""
	}
	var title string
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT title FROM media_item WHERE source='tmdb' AND kind=? AND external_id=?`, kind, strconv.FormatInt(*tmdbID, 10)).Scan(&title)
	return title
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (a *App) handleDownloadRoutingPreview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !requireAdminPrincipal(w, r, principalFromContext(ctx)) {
		return
	}
	q := r.URL.Query()
	kind := strings.TrimSpace(q.Get("kind"))
	var details []map[string]any
	if kind == "" {
		details = append(details, detail("missing", []string{"query", "kind"}, "Field required", nil))
	} else if kind != "movie" && kind != "tv" {
		details = append(details, detail("literal_error", []string{"query", "kind"}, "Input should be 'movie' or 'tv'", kind))
	}
	var libID, tmdbID, year *int64
	parseOptInt := func(key string) *int64 {
		raw := strings.TrimSpace(q.Get(key))
		if raw == "" {
			return nil
		}
		n, ok := int64Param(raw)
		if !ok {
			details = append(details, detail("int_parsing", []string{"query", key}, "Input should be a valid integer", raw))
			return nil
		}
		return &n
	}
	libID = parseOptInt("library_id")
	tmdbID = parseOptInt("tmdb_id")
	year = parseOptInt("year")
	var title *string
	if s := strings.TrimSpace(q.Get("title")); s != "" {
		title = &s
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	preview, err := a.previewDispatchRoute(ctx, kind, libID, tmdbID, title, year, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, preview, "")
}

func worstStatus(statuses []string) string {
	rank := map[string]int{"ok": 0, "warn": 1, "error": 2}
	worst := "ok"
	for _, s := range statuses {
		if rank[s] > rank[worst] {
			worst = s
		}
	}
	return worst
}

func (a *App) handleAutomationReadiness(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !requireAdminPrincipal(w, r, principalFromContext(ctx)) {
		return
	}
	var siteTotal, siteActive int
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN enabled=1 AND status='active' THEN 1 ELSE 0 END),0) FROM site_credential`).Scan(&siteTotal, &siteActive)
	siteCheck := map[string]any{
		"key": "sites", "label": i18n.T(locale, "subscription.health.search", nil),
		"status": "ok", "detail": i18n.T(locale, "subscription.health.activeSites", map[string]any{"count": siteActive}),
		"fix_section": nil,
	}
	if siteActive == 0 {
		siteCheck["status"] = "error"
		if siteTotal == 0 {
			siteCheck["detail"] = i18n.T(locale, "subscription.health.noSites", nil)
		} else {
			siteCheck["detail"] = i18n.T(locale, "subscription.health.brokenSites", nil)
		}
		siteCheck["fix_section"] = "sites"
	}
	var dl *downloaderRow
	if row, err := scanDownloader(a.DB.SQL.QueryRowContext(ctx, "SELECT "+downloaderSelectCols+" FROM downloader_client WHERE is_default = 1 AND enabled = 1 AND status = 'active' ORDER BY id LIMIT 1")); err == nil {
		dl = row
	}
	var dlTotal int
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM downloader_client`).Scan(&dlTotal)
	rules, _ := a.listImportWatchRules(ctx)
	libRows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, name, kind, root_paths, is_default, source FROM library ORDER BY id`)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var libs []routingLibrary
	for libRows.Next() {
		var lib routingLibrary
		var rootsRaw string
		var isDefault int64
		if err := libRows.Scan(&lib.ID, &lib.Name, &lib.Kind, &rootsRaw, &isDefault, &lib.Source); err != nil {
			_ = libRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		lib.IsDefault = isDefault != 0
		_ = json.Unmarshal([]byte(rootsRaw), &lib.RootPaths)
		if lib.Source == "tmdb" && (lib.Kind == "movie" || lib.Kind == "tv") {
			libs = append(libs, lib)
		}
	}
	_ = libRows.Close()
	var pipelines []map[string]any
	var issues []map[string]any
	fixLabels := map[string]string{"sites": "subscription.health.goSites", "downloaders": "subscription.health.goDownloaders", "import-watch": "subscription.health.goWatch", "libraries": "subscription.health.goLibraries"}
	if st, _ := siteCheck["status"].(string); st != "ok" {
		issues = append(issues, map[string]any{
			"key": "sites", "status": st, "title": i18n.T(locale, "subscription.health.sitesIssue", nil),
			"detail": siteCheck["detail"], "affected_libraries": []string{},
			"options": []map[string]any{{
				"title": i18n.T(locale, "subscription.health.sitesFix", nil), "why": i18n.T(locale, "subscription.health.sitesWhy", nil),
				"steps": i18n.T(locale, "subscription.health.sitesSteps", nil), "fix_section": "sites", "fix_label": i18n.T(locale, fixLabels["sites"], nil),
			}},
		})
	}
	if dl == nil {
		issues = append(issues, map[string]any{
			"key": "downloader", "status": "error", "title": i18n.T(locale, "subscription.health.downloaderIssue", nil),
			"detail": i18n.T(locale, "subscription.health.downloaderDetail", nil), "affected_libraries": []string{},
			"options": []map[string]any{{
				"title": i18n.T(locale, "subscription.health.downloaderFix", nil), "why": i18n.T(locale, "subscription.health.downloaderWhy", nil),
				"steps": i18n.T(locale, "subscription.health.downloaderSteps", nil), "fix_section": "downloaders", "fix_label": i18n.T(locale, fixLabels["downloaders"], nil),
			}},
		})
	}
	var mappingAffected []string
	var otherHits []map[string]any
	for _, lib := range libs {
		var checks []map[string]any
		if dl == nil {
			checks = append(checks, map[string]any{"key": "downloader", "label": i18n.T(locale, "subscription.health.downloader", nil), "status": "error", "detail": i18n.T(locale, "subscription.health.noDownloader", nil), "fix_section": "downloaders"})
		} else {
			checks = append(checks, map[string]any{"key": "downloader", "label": i18n.T(locale, "subscription.health.downloader", nil), "status": "ok", "detail": i18n.T(locale, "subscription.health.downloaderReady", map[string]any{"name": dl.Name}), "fix_section": nil})
		}
		rule := resolveDispatchRuleFromList(rules, lib.ID, lib.Kind)
		mode := "downloader_default"
		base := ""
		var staging any
		if rule != nil {
			mode = "watch"
			base = rule.SourcePath
			if rule.TargetPath != nil && *rule.TargetPath != "" {
				staging = *rule.TargetPath
			} else {
				staging = nil
			}
		} else if root := lib.primaryRoot(); root != "" {
			mode = "inplace"
			base = root
		}
		if base == "" {
			checks = append(checks, map[string]any{"key": "dispatch_dir", "label": i18n.T(locale, "subscription.health.dispatch", nil), "status": "error", "detail": i18n.T(locale, "subscription.health.noRoot", nil), "fix_section": "libraries"})
		} else if mode == "watch" {
			detail := i18n.T(locale, "subscription.health.watchImport", map[string]any{"base": base})
			if staging != nil {
				detail = i18n.T(locale, "subscription.health.watchStaging", map[string]any{"base": base, "staging": staging})
			}
			checks = append(checks, map[string]any{"key": "dispatch_dir", "label": i18n.T(locale, "subscription.health.dispatch", nil), "status": "ok", "detail": detail, "fix_section": nil})
		} else {
			checks = append(checks, map[string]any{"key": "dispatch_dir", "label": i18n.T(locale, "subscription.health.dispatch", nil), "status": "ok", "detail": i18n.T(locale, "subscription.health.directImport", map[string]any{"base": base}), "fix_section": nil})
		}
		if dl != nil && base != "" && dl.PathMappings.Valid && strings.TrimSpace(dl.PathMappings.String) != "" {
			if a.pathMappingsCover(base, dl.PathMappings) {
				checks = append(checks, map[string]any{"key": "mapping", "label": i18n.T(locale, "subscription.health.mapping", nil), "status": "ok", "detail": i18n.T(locale, "subscription.health.mappingReady", map[string]any{"name": dl.Name}), "fix_section": nil})
			} else {
				detail := i18n.T(locale, "subscription.health.mappingMissing", map[string]any{"base": base, "name": dl.Name, "anchor": base})
				checks = append(checks, map[string]any{"key": "mapping", "label": i18n.T(locale, "subscription.health.mapping", nil), "status": "error", "detail": detail, "fix_section": "downloaders"})
				mappingAffected = append(mappingAffected, lib.Name)
			}
		}
		if rule != nil {
			anchor := lib.primaryRoot()
			anchorKey := "subscription.health.rootAnchor"
			anchorParams := map[string]any{"library": lib.Name}
			if rule.TargetPath != nil && *rule.TargetPath != "" {
				anchor = *rule.TargetPath
				anchorKey = "subscription.health.outputAnchor"
				anchorParams = map[string]any{}
			}
			if rule.Strategy == "hardlink" && anchor != "" {
				var stSrc, stAnchor syscall.Stat_t
				err1 := statDev(rule.SourcePath, &stSrc)
				err2 := statDev(anchor, &stAnchor)
				if err1 != nil || err2 != nil {
					checks = append(checks, map[string]any{"key": "transfer_disk", "label": i18n.T(locale, "subscription.health.hardlinkDisk", nil), "status": "warn", "detail": i18n.T(locale, "subscription.health.diskUnavailable", map[string]any{"source": rule.SourcePath, "anchor": i18n.T(locale, anchorKey, anchorParams)}), "fix_section": "import-watch"})
				} else if stSrc.Dev == stAnchor.Dev {
					checks = append(checks, map[string]any{"key": "transfer_disk", "label": i18n.T(locale, "subscription.health.hardlinkDisk", nil), "status": "ok", "detail": i18n.T(locale, "subscription.health.sameDisk", map[string]any{"anchor": i18n.T(locale, anchorKey, anchorParams)}), "fix_section": nil})
				} else {
					targetText := i18n.T(locale, "subscription.health.libraryRoot", map[string]any{"library": lib.Name})
					if rule.TargetPath != nil && *rule.TargetPath != "" {
						targetText = i18n.T(locale, "subscription.health.targetPath", map[string]any{"target": *rule.TargetPath})
					}
					checks = append(checks, map[string]any{"key": "transfer_disk", "label": i18n.T(locale, "subscription.health.hardlinkDisk", nil), "status": "error", "detail": i18n.T(locale, "subscription.health.differentDisk", map[string]any{"target": targetText}), "fix_section": "import-watch"})
				}
			}
			checks = append(checks, map[string]any{"key": "watch_active", "label": i18n.T(locale, "subscription.health.watch", nil), "status": "warn", "detail": i18n.T(locale, "subscription.health.watchInactive", nil), "fix_section": "import-watch"})
		}
		statuses := make([]string, 0, len(checks))
		for _, c := range checks {
			if s, ok := c["status"].(string); ok {
				statuses = append(statuses, s)
			}
			if s, _ := c["status"].(string); s != "ok" && c["key"] != "mapping" && c["key"] != "downloader" {
				otherHits = append(otherHits, map[string]any{"pipeline_status": s, "check": c, "library": lib.Name})
			}
		}
		status := worstStatus(statuses)
		narrative := i18n.T(locale, "subscription.health.noRootNarrative", nil)
		if mode == "watch" && rule != nil && staging != nil {
			hasRoot := "no"
			if lib.primaryRoot() != "" {
				hasRoot = "yes"
			}
			narrative = i18n.T(locale, "subscription.health.stagingNarrative", map[string]any{"base": base, "target": staging, "strategy": rule.Strategy, "root": lib.primaryRoot(), "hasRoot": hasRoot})
		} else if mode == "watch" && rule != nil {
			if lib.primaryRoot() == "" {
				narrative = i18n.T(locale, "subscription.health.watchNoRootNarrative", map[string]any{"base": base})
			} else {
				narrative = i18n.T(locale, "subscription.health.watchNarrative", map[string]any{"base": base, "root": lib.primaryRoot(), "strategy": rule.Strategy})
			}
		} else if mode == "inplace" {
			narrative = i18n.T(locale, "subscription.health.directNarrative", map[string]any{"base": base})
		}
		pipelines = append(pipelines, map[string]any{
			"library_id": lib.ID, "library_name": lib.Name, "kind": lib.Kind, "is_default": lib.IsDefault,
			"mode": mode, "path": nilIfEmpty(base), "library_root": nilIfEmpty(lib.primaryRoot()),
			"staging_path": staging, "status": status, "narrative": narrative, "checks": checks,
		})
	}
	if len(mappingAffected) > 0 && dl != nil {
		issues = append(issues, map[string]any{
			"key": "mapping", "status": "error",
			"title":              i18n.T(locale, "subscription.health.mappingIssue", map[string]any{"name": dl.Name}),
			"detail":             i18n.T(locale, "subscription.health.mappingDetail", map[string]any{"count": len(mappingAffected)}),
			"affected_libraries": mappingAffected,
			"options": []map[string]any{
				{
					"title": i18n.T(locale, "subscription.health.mappingFix", nil), "why": i18n.T(locale, "subscription.health.mappingWhy", nil),
					"steps": i18n.T(locale, "subscription.health.mappingSteps", map[string]any{"anchor": ""}), "fix_section": "downloaders",
					"fix_label": i18n.T(locale, "subscription.health.goMapping", nil),
				},
				{
					"title": i18n.T(locale, "subscription.health.watchFix", nil), "why": i18n.T(locale, "subscription.health.watchWhy", nil),
					"steps": i18n.T(locale, "subscription.health.watchSteps", map[string]any{"kinds": ""}), "fix_section": "import-watch",
					"fix_label": i18n.T(locale, "subscription.health.goRule", nil),
				},
			},
		})
	}
	seenOther := map[string]bool{}
	titles := map[string]string{
		"dispatch_dir/error":  "subscription.health.rootIssue",
		"transfer_disk/error": "subscription.health.diskIssue",
		"transfer_disk/warn":  "subscription.health.diskPending",
		"watch_active/warn":   "subscription.health.watchIssue",
	}
	for _, hit := range otherHits {
		c := hit["check"].(map[string]any)
		key, _ := c["key"].(string)
		st, _ := c["status"].(string)
		groupKey := key + "/" + st
		if seenOther[groupKey] {
			continue
		}
		seenOther[groupKey] = true
		var affected []string
		for _, h2 := range otherHits {
			c2 := h2["check"].(map[string]any)
			if c2["key"] == key && c2["status"] == st {
				affected = append(affected, h2["library"].(string))
			}
		}
		titleKey := titles[key+"/"+st]
		title := i18n.T(locale, titleKey, nil)
		if title == "" || title == titleKey {
			title, _ = c["label"].(string)
		}
		section, _ := c["fix_section"].(string)
		if section == "" {
			section = "libraries"
		}
		issues = append(issues, map[string]any{
			"key": key, "status": st, "title": title, "detail": c["detail"], "affected_libraries": affected,
			"options": []map[string]any{{
				"title": i18n.T(locale, "subscription.health.handleCheck", map[string]any{"label": c["label"]}),
				"why":   "", "steps": c["detail"], "fix_section": section,
				"fix_label": i18n.T(locale, fixLabels[section]+fallbackString(fixLabels[section] == ""), nil),
			}},
		})
	}
	rank := map[string]int{"error": 2, "warn": 1, "ok": 0}
	sort.SliceStable(issues, func(i, j int) bool {
		return rank[issues[i]["status"].(string)] > rank[issues[j]["status"].(string)]
	})
	overallStatuses := []string{siteCheck["status"].(string)}
	errorCount, warnCount := 0, 0
	for _, p := range pipelines {
		st := p["status"].(string)
		overallStatuses = append(overallStatuses, st)
		if st == "error" {
			errorCount++
		} else if st == "warn" {
			warnCount++
		}
	}
	overall := worstStatus(overallStatuses)
	if dl == nil {
		overall = "error"
	}
	if pipelines == nil {
		pipelines = []map[string]any{}
	}
	if issues == nil {
		issues = []map[string]any{}
	}
	writeOK(w, map[string]any{
		"status": overall, "error_count": errorCount, "warn_count": warnCount,
		"site_check": siteCheck, "downloader_ok": dl != nil,
		"sites_configured": siteTotal > 0, "downloaders_configured": dlTotal > 0,
		"issues": issues, "libraries": pipelines,
	}, "")
}

func fallbackString(b bool) string {
	if b {
		return "subscription.health.goFix"
	}
	return ""
}

func statDev(path string, out *syscall.Stat_t) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		*out = *st
		return nil
	}
	return errors.New("no stat")
}

// ---------------------------------------------------------------------------
// Manual grab selected torrent
// ---------------------------------------------------------------------------

var grabEpisodeRe = regexp.MustCompile(`(?i)s(\d{1,2})e(\d{1,3})`)
var grabSeasonRe = regexp.MustCompile(`(?i)s(\d{1,2})(?:[^a-z0-9]|$)`)

func parseGrabUnits(title string, sub *subRow, wanted []*wantedRow) []*wantedRow {
	if sub.Kind == "movie" {
		for _, w := range wanted {
			if w.SeasonNumber == 0 && w.EpisodeNumber == 0 {
				return []*wantedRow{w}
			}
		}
		return nil
	}
	if m := grabEpisodeRe.FindStringSubmatch(title); len(m) == 3 {
		s, _ := strconv.Atoi(m[1])
		e, _ := strconv.Atoi(m[2])
		var out []*wantedRow
		for _, w := range wanted {
			if w.SeasonNumber == s && (w.EpisodeNumber == e || w.EpisodeNumber == 0) {
				out = append(out, w)
			}
		}
		if len(out) == 0 {
			for _, w := range wanted {
				if w.SeasonNumber == s && w.EpisodeNumber == e {
					out = append(out, w)
				}
			}
		}
		return out
	}
	if m := grabSeasonRe.FindStringSubmatch(title); len(m) == 2 {
		s, _ := strconv.Atoi(m[1])
		var out []*wantedRow
		for _, w := range wanted {
			if w.SeasonNumber == s {
				out = append(out, w)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if len(wanted) > 0 {
		return wanted
	}
	return nil
}

func (a *App) handleSubscriptionGrabSelected(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireSubscribeCapability(w, r, p) {
		return
	}
	if !requireDirectDownloadCapability(w, r, p) {
		return
	}
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	reqStr := func(key string) string {
		v, present := obj[key]
		if !present || v == nil {
			details = append(details, detail("missing", []string{"body", key}, "Field required", nil))
			return ""
		}
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			details = append(details, detail("string_too_short", []string{"body", key}, "String should have at least 1 character", v))
			return ""
		}
		return s
	}
	siteID := reqStr("site_id")
	torrentID := reqStr("torrent_id")
	title := reqStr("title")
	downloadURL, _ := obj["download_url"].(string)
	var replaceFileID *int64
	if v, present := obj["replace_file_id"]; present && v != nil {
		n, ok := decodeJSONNumberInt(v)
		if !ok {
			details = append(details, detail("int_parsing", []string{"body", "replace_file_id"}, "Input should be a valid integer", v))
		} else {
			replaceFileID = &n
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	memberID := memberIDOf(p)
	if replaceFileID != nil {
		var fileItem int64
		var state string
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT media_item_id, state FROM library_file WHERE id = ?`, *replaceFileID).Scan(&fileItem, &state)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (state != "in_place" || fileItem != sub.MediaItemID)) {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.fileMissing", nil))
			return
		}
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	if err := a.assertCanManage(sub, memberID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if sub.Status == "paused" && replaceFileID == nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.manualGrabPaused", nil))
		return
	}
	// Site usable check.
	var status string
	var enabled bool
	err = a.DB.SQL.QueryRowContext(ctx, "SELECT status, enabled FROM site_credential WHERE site_id = ?", siteID).Scan(&status, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.Conflict("errors.sites.accessNotConfigured", map[string]any{"site": siteID}))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !enabled {
		writeAppError(w, r, locale, apperr.Conflict("errors.sites.accessDisabled", map[string]any{"site": siteID}))
		return
	}
	if status != "active" {
		writeAppError(w, r, locale, apperr.Conflict("errors.sites.accessNotVerified", map[string]any{"site": siteID, "status": status}))
		return
	}
	cfg, okSite := sites.Get(siteID)
	if !okSite {
		writeAppError(w, r, locale, apperr.NotFound("errors.network.siteUnknown", map[string]any{"id": siteID}))
		return
	}
	dlURL := strings.TrimSpace(downloadURL)
	if dlURL == "" {
		dlURL = strings.TrimSpace(title)
	}
	if !strings.HasPrefix(dlURL, "http://") && !strings.HasPrefix(dlURL, "https://") && !strings.HasPrefix(dlURL, "magnet:") {
		writeAppError(w, r, locale, apperr.BadRequest("errors.torrent.downloadUrlMissing", nil))
		return
	}
	if !strings.HasPrefix(dlURL, "magnet:") {
		baseURL := strings.TrimRight(cfg.BaseURL, "/")
		if cfg.WebBaseURL != "" {
			baseURL = strings.TrimRight(cfg.WebBaseURL, "/")
		}
		if strings.HasPrefix(dlURL, "/") && !strings.HasPrefix(dlURL, "//") {
			dlURL = baseURL + dlURL
		}
		bu, err1 := url.Parse(baseURL)
		du, err2 := url.Parse(dlURL)
		if err1 != nil || err2 != nil || !strings.EqualFold(bu.Hostname(), du.Hostname()) {
			writeAppError(w, r, locale, apperr.BadRequest("errors.sites.downloadLinkMismatch", nil))
			return
		}
	}
	wanted, err := a.loadWanted(ctx, sub.ID, true)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var open []*wantedRow
	if replaceFileID != nil {
		var s, e int
		_ = a.DB.SQL.QueryRowContext(ctx, `SELECT season_number, episode_number FROM library_file WHERE id = ?`, *replaceFileID).Scan(&s, &e)
		for _, w := range wanted {
			if w.SeasonNumber == s && w.EpisodeNumber == e {
				open = append(open, w)
				break
			}
		}
	} else {
		for _, w := range wanted {
			if w.Status == "wanted" {
				open = append(open, w)
			}
		}
	}
	covered := parseGrabUnits(title, sub, open)
	if len(covered) == 0 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.unitsNotCovered", nil))
		return
	}
	var dl *downloaderRow
	dl, err = a.chooseDownloader(ctx, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	item, _ := a.getMediaItemRow(ctx, sub.MediaItemID)
	var savePath string
	libID := int64(0)
	if sub.LibraryID.Valid {
		libID = sub.LibraryID.Int64
	} else if item != nil {
		libID, _, _ = a.pickLibraryForItem(ctx, sub.Kind, item)
	}
	if libID != 0 {
		rules, _ := a.listImportWatchRules(ctx)
		rule := resolveDispatchRuleFromList(rules, libID, sub.Kind)
		if rule != nil {
			savePath = rule.SourcePath
		} else {
			entryTitle := ""
			var entryYear *int64
			if item != nil {
				entryTitle = item.Title
				if item.Year.Valid {
					y := item.Year.Int64
					entryYear = &y
				}
			}
			if entryTitle == "" {
				entryTitle = title
			}
			savePath, _ = deriveLibraryPath(ctx, a.DB.SQL, libID, entryTitle, entryYear)
		}
	} else if dl.SavePath.Valid {
		savePath = dl.SavePath.String
	}
	var torrentBytes []byte
	if strings.HasPrefix(dlURL, "magnet:") {
		torrentBytes = []byte(dlURL)
	} else {
		torrentBytes, err = a.fetchSiteTorrent(ctx, siteID, dlURL)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	infoHash := torrentInfoHash(torrentBytes)
	result, err := downloaders.Add(ctx, a.downloaderConfigFromRow(dl), downloaders.AddRequest{
		TorrentData: torrentBytes, SavePath: translateSavePath(savePath, dl.PathMappings),
		Category: "movieclaw", Tags: []string{"movieclaw-manual"},
	})
	if err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.downloader.verifyUnexpected", map[string]any{"kind": "Error", "detail": err.Error()}))
		return
	}
	if result.InfoHash != "" {
		infoHash = result.InfoHash
	}
	if infoHash == "" {
		infoHash = strings.ToLower(torrentID)
	}
	now := m3Now()
	unitsJSON := make([][2]int, 0, len(covered))
	unitViews := make([]map[string]any, 0, len(covered))
	for _, w := range covered {
		_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE wanted_item SET status='grabbed', info_hash=?, grabbed_at=?, next_search_at=NULL, updated_at=? WHERE id=?`,
			infoHash, now, now, w.ID)
		unitsJSON = append(unitsJSON, [2]int{w.SeasonNumber, w.EpisodeNumber})
		unitViews = append(unitViews, map[string]any{"season_number": w.SeasonNumber, "episode_number": w.EpisodeNumber})
	}
	_, _ = a.DB.SQL.ExecContext(ctx, `INSERT OR IGNORE INTO subscription_download_attempt
		(created_at, updated_at, subscription_id, downloader_id, info_hash, site_id, torrent_id, torrent_title, units, quality,
		 owned_by_movieclaw, status, last_progress_at, search_attempts, purpose, manual, content_missing, save_path)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		now, now, sub.ID, dl.ID, infoHash, siteID, torrentID, title, jsonTextOf(unitsJSON), "{}",
		1, "active", now, 0, "download", 1, "{}", savePath)
	_ = a.addActivity(ctx, sub.ID, nil, "grabbed", "activity.subscription.grabbed", map[string]any{
		"title": title, "units": unitsRefOf(covered),
	}, map[string]any{"site_id": siteID, "torrent_id": torrentID, "info_hash": infoHash, "units": unitsJSON, "manual": true})
	if item != nil {
		_ = a.recomputeSubscriptionStatus(ctx, sub, item)
	}
	writeOK(w, map[string]any{"units": unitViews}, i18n.T(locale, "subscription.operations.dispatched", map[string]any{"count": len(unitViews)}))
}

func unitsRefOf(ws []*wantedRow) any {
	parts := make([]any, 0, len(ws))
	for _, w := range ws {
		if w.SeasonNumber == 0 && w.EpisodeNumber == 0 {
			continue
		}
		parts = append(parts, map[string]any{"message_key": "activity.subscription.singleUnit", "params": map[string]any{"season": w.SeasonNumber, "episode": w.EpisodeNumber}})
	}
	if len(parts) == 0 {
		return map[string]any{"message_key": "activity.subscription.movieUnit", "params": map[string]any{}}
	}
	return map[string]any{"message_list": parts, "separator_key": "common.list.separator"}
}

// ---------------------------------------------------------------------------
// Upgrade run
// ---------------------------------------------------------------------------

func renderUpgradeTargetLabel(locale string, policy map[string]any, ruleSpec map[string]any) string {
	if policy != nil {
		res, _ := policy["resolution"].(string)
		src, _ := policy["source"].(string)
		if res != "" && src != "" {
			qlabel := i18n.T(locale, "subscription.smart.prefer", map[string]any{"quality": smartQualityText(locale, res, src)})
			if qlabel != "" && qlabel != "subscription.smart.prefer" {
				return qlabel
			}
			return "优先 " + smartQualityText(locale, res, src)
		}
		return ""
	}
	if ruleSpec == nil {
		return ""
	}
	if _, ok := ruleSpec["upgrade_source"].(string); !ok {
		return ""
	}
	res, _ := ruleSpec["cutoff_resolution"].(string)
	if res == "" {
		if arr, ok := ruleSpec["resolutions"].([]any); ok && len(arr) > 0 {
			res, _ = arr[0].(string)
		}
	}
	if res == "" {
		res = "1080p"
	}
	src, _ := ruleSpec["upgrade_source"].(string)
	qlabel := i18n.T(locale, "subscription.smart.prefer", map[string]any{"quality": smartQualityText(locale, res, src)})
	if qlabel != "" && qlabel != "subscription.smart.prefer" {
		return qlabel
	}
	return "优先 " + smartQualityText(locale, res, src)
}

func qualityAboveTarget(quality map[string]any, targetRes, targetSource string) (covered bool, comparable bool) {
	resRank := map[string]int{"480p": 1, "576p": 2, "720p": 3, "1080p": 4, "1440p": 5, "2160p": 6}
	srcRank := map[string]int{"hdtv": 1, "dvd": 1, "webrip": 2, "bdrip": 2, "hdrip": 2, "web-dl": 3, "blu-ray": 4, "uhd blu-ray": 4, "hd-dvd": 4, "remux": 5, "disc": 6}
	curRes, _ := quality["resolution"].(string)
	curSrc, _ := quality["media_source"].(string)
	if rem, _ := quality["remux"].(bool); rem {
		curSrc = "remux"
	}
	cr, ok1 := resRank[strings.ToLower(curRes)]
	sr, ok2 := srcRank[strings.ToLower(curSrc)]
	tr, ok3 := resRank[targetRes]
	ts, ok4 := srcRank[targetSource]
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return false, false
	}
	return cr >= tr && sr >= ts, true
}

func (a *App) handleSubscriptionUpgradeRun(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireSubscribeCapability(w, r, p) {
		return
	}
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	if err := a.assertCanManage(sub, memberIDOf(p)); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var requestedRuleSetID *int64
	if raw, present := obj["rule_set_id"]; present && raw != nil {
		n, ok := decodeJSONNumberInt(raw)
		if !ok {
			validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"body", "rule_set_id"}, "Input should be a valid integer", raw)})
			return
		}
		requestedRuleSetID = &n
	}
	if !p.IsAdmin {
		requestedRuleSetID = nil
	}
	if sub.Status == "paused" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.upgradePaused", nil))
		return
	}
	var targetRes, targetSource string
	targetLabel := ""
	responseRuleSetID := int64(0)
	if sub.SelectionMode == "smart" {
		if requestedRuleSetID != nil && *requestedRuleSetID != 0 {
			writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.smartRuleRebindShort", nil))
			return
		}
		requestedRuleSetID = nil
		pol, valid := a.readSmartPolicy(sub)
		if !valid {
			writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.ruleInvalid", nil))
			return
		}
		targetRes, _ = pol["resolution"].(string)
		targetSource, _ = pol["source"].(string)
		targetLabel = renderUpgradeTargetLabel(locale, pol, nil)
		responseRuleSetID = 0
	} else {
		if requestedRuleSetID != nil && *requestedRuleSetID != 0 && (!sub.RuleSetID.Valid || sub.RuleSetID.Int64 != *requestedRuleSetID) {
			row, err := a.getRuleSet(ctx, *requestedRuleSetID)
			if err != nil {
				writeAppError(w, r, locale, err)
				return
			}
			if row == nil {
				writeAppError(w, r, locale, apperr.NotFound("errors.subscription.ruleMissing", map[string]any{"id": *requestedRuleSetID}))
				return
			}
			specObj := map[string]any{}
			if err := json.Unmarshal([]byte(row.Spec), &specObj); err != nil {
				writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.ruleParseFailed", map[string]any{"name": row.Name, "error": err.Error()}))
				return
			}
			if _, ok := specObj["upgrade_source"].(string); !ok {
				writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.ruleTargetRequired", map[string]any{"name": row.Name}))
				return
			}
			_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE subscription SET rule_set_id=?, updated_at=? WHERE id=?`, row.ID, m3Now(), sub.ID)
			sub.RuleSetID = sql.NullInt64{Int64: row.ID, Valid: true}
		}
		if !sub.RuleSetID.Valid {
			writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.ruleInvalid", nil))
			return
		}
		row, err := a.getRuleSet(ctx, sub.RuleSetID.Int64)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if row == nil {
			writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.ruleInvalid", nil))
			return
		}
		specObj := map[string]any{}
		if err := json.Unmarshal([]byte(row.Spec), &specObj); err != nil {
			writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.ruleParseFailed", map[string]any{"name": row.Name, "error": err.Error()}))
			return
		}
		src, ok := specObj["upgrade_source"].(string)
		if !ok || src == "" {
			writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.upgradeTargetRequired", nil))
			return
		}
		targetSource = src
		targetRes, _ = specObj["cutoff_resolution"].(string)
		if targetRes == "" {
			if arr, ok := specObj["resolutions"].([]any); ok && len(arr) > 0 {
				targetRes, _ = arr[0].(string)
			}
		}
		if targetRes == "" {
			targetRes = "1080p"
		}
		targetLabel = renderUpgradeTargetLabel(locale, nil, specObj)
		responseRuleSetID = row.ID
	}
	wanted, err := a.loadWanted(ctx, sub.ID, true)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	now := m3Now()
	counts := map[string]int{"upgradable": 0, "at_cutoff": 0, "in_flight": 0, "not_comparable": 0, "missing": 0}
	units := make([]map[string]any, 0, len(wanted))
	for _, w := range wanted {
		state := "missing"
		var currentLabel any
		if w.Status == "imported" {
			if q := parseJSONObjectRaw(w.Quality.String); q == nil || len(q) == 0 {
				state = "not_comparable"
			} else {
				currentRes, _ := q["resolution"].(string)
				currentSrc, _ := q["media_source"].(string)
				if rem, _ := q["remux"].(bool); rem {
					currentSrc = "remux"
				}
				if currentRes != "" {
					currentLabel = smartQualityText(locale, currentRes, currentSrc)
				}
				above, comparable := qualityAboveTarget(q, targetRes, targetSource)
				if !comparable {
					state = "not_comparable"
				} else if above {
					state = "at_cutoff"
				} else {
					state = "upgradable"
					_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE wanted_item SET priority=0, next_search_at=?, updated_at=? WHERE id=?`, now, now, w.ID)
				}
			}
		}
		counts[state]++
		units = append(units, map[string]any{
			"season_number": w.SeasonNumber, "episode_number": w.EpisodeNumber, "state": state,
			"current_label": currentLabel, "target_label": targetLabel,
		})
	}
	var parts []any
	if counts["upgradable"] > 0 {
		parts = append(parts, map[string]any{"message_key": "subscription.upgrade.summaryUpgradable", "params": map[string]any{"count": counts["upgradable"]}})
	}
	if counts["in_flight"] > 0 {
		parts = append(parts, map[string]any{"message_key": "subscription.upgrade.summaryInFlight", "params": map[string]any{"count": counts["in_flight"]}})
	}
	if counts["at_cutoff"] > 0 {
		parts = append(parts, map[string]any{"message_key": "subscription.upgrade.summaryAtCutoff", "params": map[string]any{"count": counts["at_cutoff"]}})
	}
	if counts["not_comparable"] > 0 {
		parts = append(parts, map[string]any{"message_key": "subscription.upgrade.summaryUnknown", "params": map[string]any{"count": counts["not_comparable"]}})
	}
	if counts["missing"] > 0 {
		parts = append(parts, map[string]any{"message_key": "subscription.upgrade.summaryMissing", "params": map[string]any{"count": counts["missing"]}})
	}
	var summaryRef map[string]any
	if len(parts) == 0 {
		summaryRef = map[string]any{"message_key": "subscription.upgrade.noUnits", "params": map[string]any{}}
	} else {
		summaryRef = map[string]any{"message_key": "subscription.upgrade.summary", "params": map[string]any{
			"parts": map[string]any{"message_list": parts, "separator_key": "subscription.upgrade.summarySeparator"},
		}}
	}
	summary := i18n.T(locale, summaryRef["message_key"].(string), resolveStoredParams(locale, summaryRef["params"].(map[string]any)))
	targetRef := map[string]any{"message_key": "subscription.smart.prefer", "params": map[string]any{"quality": smartQualityText(locale, targetRes, targetSource)}}
	_ = a.addActivity(ctx, sub.ID, nil, "adjusted", "activity.subscription.upgradeRequested", map[string]any{
		"target": targetRef, "summary": summaryRef,
	}, map[string]any{"reason": "upgrade_run", "counts": counts, "rule_set_id": responseRuleSetID})
	writeOK(w, map[string]any{
		"target_label": targetLabel, "rule_set_id": responseRuleSetID, "summary": summary,
		"counts": counts, "units": units,
	}, summary)
}

// ---------------------------------------------------------------------------
// Smart wait
// ---------------------------------------------------------------------------

func selectionMessagesPresent(locale string, state map[string]any, messagesRaw sql.NullString) map[string]any {
	if state == nil {
		return nil
	}
	out := map[string]any{}
	for k, v := range state {
		out[k] = v
	}
	if messagesRaw.Valid && strings.TrimSpace(messagesRaw.String) != "" {
		var msgs map[string]any
		if json.Unmarshal([]byte(messagesRaw.String), &msgs) == nil {
			for _, field := range []string{"wait_explanation", "choice_explanation", "identity_explanation"} {
				if out[field] != nil && msgs[field] != nil {
					out[field] = resolveStoredParam(locale, msgs[field])
				}
			}
		}
	}
	return out
}

func (a *App) handleSubscriptionSmartWait(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p := principalFromContext(ctx)
	if !requireSubscribeCapability(w, r, p) {
		return
	}
	sub, ok := a.subFromURL(w, r)
	if !ok {
		return
	}
	if err := a.assertCanManage(sub, memberIDOf(p)); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	wantedID, ok := int64Param(chi.URLParam(r, "wanted_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.subscription.episodeMissing", nil))
		return
	}
	row, err := a.getWantedRow(ctx, wantedID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil || row.SubscriptionID != sub.ID {
		writeAppError(w, r, locale, apperr.NotFound("errors.subscription.episodeMissing", nil))
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	var version int
	if v, present := obj["version"]; !present || v == nil {
		details = append(details, detail("missing", []string{"body", "version"}, "Field required", nil))
	} else if n, ok := decodeJSONNumberInt(v); !ok {
		details = append(details, detail("int_parsing", []string{"body", "version"}, "Input should be a valid integer", v))
	} else if n < 0 {
		details = append(details, detail("greater_than_equal", []string{"body", "version"}, "Input should be greater than or equal to 0", v))
	} else {
		version = int(n)
	}
	extendSeconds := 0
	if v, present := obj["extend_seconds"]; present && v != nil {
		n, ok := decodeJSONNumberInt(v)
		if !ok {
			details = append(details, detail("int_parsing", []string{"body", "extend_seconds"}, "Input should be a valid integer", v))
		} else if n < 0 || n > 259200 {
			details = append(details, detail("greater_than_equal", []string{"body", "extend_seconds"}, "Input should be between 0 and 259200", v))
		} else {
			extendSeconds = int(n)
		}
	}
	var candidateKey string
	if v, present := obj["candidate_key"]; present && v != nil {
		s, ok := v.(string)
		if !ok || len(s) > 256 {
			details = append(details, detail("string_type", []string{"body", "candidate_key"}, "Input should be a valid string", v))
		} else {
			candidateKey = s
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if (extendSeconds != 0) == (candidateKey != "") {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subscription.waitActionRequired", nil))
		return
	}
	if sub.SelectionMode != "smart" || !row.SelectionState.Valid || strings.TrimSpace(row.SelectionState.String) == "" {
		writeAppError(w, r, locale, smartConflictErr())
		return
	}
	if !row.InScope || row.Status != "wanted" || sub.Status != "active" {
		writeAppError(w, r, locale, smartConflictErr())
		return
	}
	state := parseJSONObjectRaw(row.SelectionState.String)
	if state == nil {
		writeAppError(w, r, locale, smartConflictErr())
		return
	}
	if reason, _ := state["reason"].(string); reason == "identity_unconfirmed" {
		writeAppError(w, r, locale, smartConflictErr())
		return
	}
	oldDeadline := state["deadline"]
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	var nextAt string
	if candidateKey != "" {
		curKey, _ := state["candidate_key"].(string)
		if curKey != candidateKey {
			writeAppError(w, r, locale, smartConflictErr())
			return
		}
		state["reason"] = "manual_requested"
		state["forced_candidate"] = candidateKey
		nextAt = nowStr
	} else {
		deadline, err := parseAnyTime(state["deadline"])
		if err != nil {
			writeAppError(w, r, locale, smartConflictErr())
			return
		}
		deadline = deadline.Add(time.Duration(extendSeconds) * time.Second)
		obsEnd, err := parseAnyTime(state["observation_end"])
		if err != nil {
			obsEnd = deadline
		}
		_ = obsEnd
		state["deadline"] = deadline.UTC().Format(time.RFC3339Nano)
		state["observation_end"] = deadline.UTC().Format(time.RFC3339Nano)
		state["reason"] = "user_extended"
		state["manual_extended"] = true
		nextAt = settings.FormatDBTime(deadline.UTC())
	}
	res, err := a.DB.SQL.ExecContext(ctx, `UPDATE wanted_item SET selection_state=?, selection_version=?, next_selection_at=?, updated_at=?
		WHERE id=? AND selection_version=? AND status='wanted' AND in_scope=1
		AND subscription_id IN (SELECT id FROM subscription WHERE status='active')`,
		jsonTextOf(state), version+1, nextAt, nowStr, row.ID, version)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		writeAppError(w, r, locale, smartConflictErr())
		return
	}
	key := "activity.subscription.smartWaitExtended"
	if candidateKey != "" {
		key = "activity.subscription.smartCandidateRequested"
	}
	_ = a.addActivity(ctx, sub.ID, row.ID, "adjusted", key, nil, map[string]any{
		"old_deadline": oldDeadline, "deadline": state["deadline"], "selection_version": version + 1,
	})
	view := selectionMessagesPresent(locale, state, row.SelectionMessages)
	writeOK(w, map[string]any{"selection_state": view, "selection_version": version + 1}, "")
}

func parseAnyTime(v any) (time.Time, error) {
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return time.Time{}, errors.New("empty")
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t, nil
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t, nil
		}
		if t, err := time.Parse("2006-01-02T15:04:05", s); err == nil {
			return t.UTC(), nil
		}
		if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, errors.New("bad time")
}

// keep math import used by cleanup helpers in this package
var _ = math.Round
var _ = fmt.Sprintf
