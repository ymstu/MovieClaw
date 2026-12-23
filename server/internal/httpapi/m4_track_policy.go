package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
)

// Default audio / subtitle track policy ported from movieclaw_playback.track_policy.

var jfOriginalAudioMatches = map[string][]string{"chi": {"chi", "yue"}}

var jfLanguageAliases = map[string]string{
	"zh": "chi", "en": "eng", "ja": "jpn", "ko": "kor", "fr": "fre", "de": "ger", "es": "spa",
	"ru": "rus", "it": "ita", "pt": "por", "th": "tha", "hi": "hin", "ar": "ara", "vi": "vie",
	"id": "ind", "ms": "may", "tr": "tur", "pl": "pol", "nl": "dut", "sv": "swe", "da": "dan",
	"no": "nor", "fi": "fin", "cs": "cze", "hu": "hun", "el": "gre", "he": "heb", "uk": "ukr",
	"ro": "rum", "fa": "per", "ta": "tam", "te": "tel", "tl": "tgl",
	"zho": "chi", "deu": "ger", "fra": "fre", "ces": "cze", "nld": "dut", "ell": "gre",
	"fas": "per", "ron": "rum", "msa": "may",
	"cmn": "chi", "chs": "chi", "cht": "chi", "zh-cn": "chi", "zh-sg": "chi", "zh-hans": "chi",
	"zh-tw": "chi", "zh-hk": "chi", "zh-mo": "chi", "zh-hant": "chi",
	"chinese": "chi", "mandarin": "chi", "english": "eng", "japanese": "jpn", "korean": "kor",
	"french": "fre", "german": "ger", "spanish": "spa", "russian": "rus", "italian": "ita",
	"portuguese": "por", "thai": "tha", "cantonese": "yue", "hindi": "hin", "arabic": "ara",
}

var jfUnknownLanguages = map[string]bool{"": true, "und": true, "unk": true, "mis": true, "mul": true, "zxx": true, "qaa": true}
var jfSimplifiedTags = map[string]bool{"chs": true, "zh-cn": true, "zh-sg": true, "zh-hans": true, "sc": true, "gb": true}
var jfTraditionalTags = map[string]bool{"cht": true, "zh-tw": true, "zh-hk": true, "zh-mo": true, "zh-hant": true, "tc": true, "big5": true}

func jfNormalizeLanguage(value string) string {
	lowered := strings.ReplaceAll(strings.TrimSpace(strings.ToLower(value)), "_", "-")
	if jfUnknownLanguages[lowered] {
		return ""
	}
	if code, ok := jfLanguageAliases[lowered]; ok {
		return code
	}
	base := lowered
	if i := strings.IndexByte(base, '-'); i >= 0 {
		base = base[:i]
	}
	if code, ok := jfLanguageAliases[base]; ok {
		return code
	}
	if len(base) == 3 {
		return base
	}
	return lowered
}

func jfScriptOfTag(value string) string {
	lowered := strings.ReplaceAll(strings.TrimSpace(strings.ToLower(value)), "_", "-")
	if jfSimplifiedTags[lowered] {
		return "hans"
	}
	if jfTraditionalTags[lowered] {
		return "hant"
	}
	return ""
}

func jfOriginalLanguageCode(value string) string {
	if strings.EqualFold(strings.TrimSpace(value), "cn") {
		return "yue"
	}
	return jfNormalizeLanguage(value)
}

func jfTrackContextBuild(libraryLocale, originalLanguage string) jfTrackContext {
	return jfTrackContext{
		LibraryLanguage:  jfNormalizeLanguage(libraryLocale),
		LibraryScript:    jfScriptOfTag(libraryLocale),
		OriginalLanguage: jfOriginalLanguageCode(originalLanguage),
	}
}

type jfTrackContext struct {
	LibraryLanguage  string
	LibraryScript    string
	OriginalLanguage string
}

func jfTrackContextFor(a *App, ctx context.Context, f *fileRecord, itemID int64) jfTrackContext {
	var original sql.NullString
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT original_language FROM media_metadata WHERE media_item_id = ?`, itemID).Scan(&original)
	locale := ""
	global, err := scrapeconf.LoadScrape(ctx, a.Store)
	if err == nil {
		overrides := map[string]any{}
		var raw sql.NullString
		var libID int64
		if a.DB.SQL.QueryRowContext(ctx, `SELECT library_id FROM library_file WHERE id = ?`, f.ID).Scan(&libID) == nil &&
			a.DB.SQL.QueryRowContext(ctx, `SELECT scrape_overrides FROM library WHERE id = ?`, libID).Scan(&raw) == nil && raw.Valid && strings.TrimSpace(raw.String) != "" {
			_ = json.Unmarshal([]byte(raw.String), &overrides)
		}
		merged := scrapeconf.MergeForLibrary(global, overrides, scrapeconf.LibraryOverridable())
		locale = scrapeconf.EffectiveLanguage(merged)
	} else {
		locale = scrapeconf.EffectiveLanguage(scrapeconf.DefaultScrapeSetting())
	}
	return jfTrackContextBuild(locale, original.String)
}

var (
	jfLatinTokenRe = regexp.MustCompile(`[a-z]+`)
)

func jfLatinTokens(text string) map[string]bool {
	out := map[string]bool{}
	for _, tok := range jfLatinTokenRe.FindAllString(strings.ToLower(text), -1) {
		out[tok] = true
	}
	return out
}

func jfHasWord(text string, words []string) bool {
	lowered := strings.ToLower(text)
	tokens := jfLatinTokens(lowered)
	for _, word := range words {
		ascii := true
		for _, r := range word {
			if r >= 0x80 {
				ascii = false
				break
			}
		}
		if ascii && !strings.Contains(word, " ") {
			if tokens[word] {
				return true
			}
		} else if strings.Contains(lowered, word) {
			return true
		}
	}
	return false
}

var (
	jfCantoneseWords   = []string{"粤语", "粵語", "粤", "粵", "cantonese"}
	jfMandarinWords    = []string{"国语", "國語", "普通话", "普通話", "mandarin"}
	jfSimplifiedWords  = []string{"简", "簡", "simplified"}
	jfTraditionalWords = []string{"繁", "traditional"}
	jfChineseWords     = []string{"中文", "中字", "chinese", "华语", "華語"}
	jfBilingualWords   = []string{"双语", "雙語", "中英", "简英", "繁英", "簡英", "bilingual"}
	jfBilingualChiEng  = []string{"中英", "简英", "繁英", "簡英"}
	jfSDHWords         = []string{"听障", "聽障", "hearing impaired"}
	jfCommentaryWords  = []string{"commentary", "评论", "評論", "导评", "導評", "解说", "解說", "花絮"}
	jfDescriptionWords = []string{"audio description", "descriptive", "口述", "描述音轨", "描述音軌"}
	jfPartialWords     = []string{"signs", "songs", "特效", "歌词", "歌詞", "forced", "强制", "強制", "foreign"}
)

type jfPolicySubtitle struct {
	Ref        string
	Order      int
	External   bool
	AI         bool
	Default    bool
	Languages  map[string]bool
	Script     string
	Bilingual  bool
	Partial    bool
	SDH        bool
	Commentary bool
}

func jfIsAIGenerated(title string) bool {
	marker := strings.ToLower(strings.TrimSpace(title))
	return marker == "ai" || marker == "asr" || strings.HasPrefix(marker, "ai-")
}

func jfSubtitleFrom(ref string, order int, external bool, language string, texts []string, defaultFlag, forced, sdh, ai bool) jfPolicySubtitle {
	text := strings.Join(texts, " ")
	tokens := jfLatinTokens(text)
	languages := map[string]bool{}
	if code := jfNormalizeLanguage(language); code != "" {
		languages[code] = true
	}
	script := jfScriptOfTag(language)
	for token := range tokens {
		switch {
		case jfSimplifiedTags[token] || token == "hans":
			if script == "" {
				script = "hans"
			}
			languages["chi"] = true
		case jfTraditionalTags[token] || token == "hant":
			if script == "" {
				script = "hant"
			}
			languages["chi"] = true
		case token == "eng" || token == "english":
			languages["eng"] = true
		case token == "jpn" || token == "japanese":
			languages["jpn"] = true
		case token == "kor" || token == "korean":
			languages["kor"] = true
		}
	}
	if jfHasWord(text, jfSimplifiedWords) {
		if script == "" {
			script = "hans"
		}
		languages["chi"] = true
	}
	if jfHasWord(text, jfTraditionalWords) {
		if script == "" {
			script = "hant"
		}
		languages["chi"] = true
	}
	if jfHasWord(text, jfChineseWords) {
		languages["chi"] = true
	}
	bilingual := jfHasWord(text, jfBilingualWords) || len(languages) > 1
	if bilingual && jfHasWord(text, jfBilingualChiEng) {
		languages["chi"] = true
		languages["eng"] = true
	}
	return jfPolicySubtitle{
		Ref: ref, Order: order, External: external, AI: ai, Default: defaultFlag,
		Languages: languages, Script: script, Bilingual: bilingual,
		Partial:    forced || jfHasWord(text, jfPartialWords),
		SDH:        sdh || tokens["sdh"] || jfHasWord(text, jfSDHWords),
		Commentary: jfHasWord(text, jfCommentaryWords),
	}
}

func jfExternalMarks(filePath, filename string) string {
	base := filepath.Base(filename)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	videoBase := filepath.Base(filePath)
	videoStem := strings.TrimSuffix(videoBase, filepath.Ext(videoBase))
	if videoStem != "" && strings.HasPrefix(strings.ToLower(stem), strings.ToLower(videoStem)) {
		return strings.TrimLeft(stem[len(videoStem):], ".")
	}
	return ""
}

func jfPolicySubtitles(f *fileRecord) []jfPolicySubtitle {
	result := []jfPolicySubtitle{}
	order := 0
	for index, raw := range parseSubtitleStreams(f.SubtitleStreams) {
		if raw.Empty {
			continue
		}
		texts := []string{}
		if raw.Title != nil {
			texts = append(texts, *raw.Title)
		}
		lang := ""
		if raw.Language != nil {
			lang = *raw.Language
		}
		result = append(result, jfSubtitleFrom(embeddedTrackRef(index), order, false, lang, texts, raw.Default, raw.Forced, false, false))
		order++
	}
	for _, entry := range jfParseExternalSubs(f.ExternalSubsRaw) {
		if entry.Filename == "" {
			continue
		}
		texts := []string{entry.Title, jfExternalMarks(f.FilePath, entry.Filename)}
		result = append(result, jfSubtitleFrom(externalTrackRef(entry.Filename), order, true, entry.Language, texts, entry.Default, entry.Forced, entry.SDH, jfIsAIGenerated(entry.Title)))
		order++
	}
	return result
}

func embeddedTrackRef(index int) string   { return "embedded:" + itoa(index) }
func externalTrackRef(name string) string { return "external:" + name }

func jfParseEmbeddedTrack(track string) (int, bool) {
	if !strings.HasPrefix(track, "embedded:") {
		return 0, false
	}
	raw := strings.TrimPrefix(track, "embedded:")
	if raw == "" {
		return 0, false
	}
	n := 0
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	if n < 0 {
		return 0, false
	}
	return n, true
}

func jfParseExternalTrack(track string) (string, bool) {
	if !strings.HasPrefix(track, "external:") {
		return "", false
	}
	name := strings.TrimPrefix(track, "external:")
	return name, name != ""
}

func jfAudioPolicyLanguage(au audioStreamView) string {
	title := ""
	if au.Title != nil {
		title = *au.Title
	}
	if jfHasWord(title, jfCantoneseWords) {
		return "yue"
	}
	lang := ""
	if au.Language != nil {
		lang = *au.Language
	}
	code := jfNormalizeLanguage(lang)
	if (code == "" || code == "chi") && jfHasWord(title, jfMandarinWords) {
		return "chi"
	}
	if code == "" && jfHasWord(title, jfChineseWords) {
		return "chi"
	}
	return code
}

func jfAudioPolicySpecial(au audioStreamView) bool {
	title := ""
	if au.Title != nil {
		title = *au.Title
	}
	return jfHasWord(title, jfCommentaryWords) || jfHasWord(title, jfDescriptionWords)
}

func jfAudioPolicyQuality(au audioStreamView) (int, int) {
	codec := strings.ToLower(au.Codec)
	profile := ""
	if au.Profile != nil {
		profile = strings.ToLower(*au.Profile)
	}
	tier := 0
	switch {
	case codec == "truehd" || codec == "mlp" || codec == "flac" || codec == "alac" || strings.HasPrefix(codec, "pcm_") || (codec == "dts" && (strings.Contains(profile, "hd ma") || strings.Contains(profile, "dts:x"))):
		tier = 3
	case codec == "eac3" || (codec == "dts" && strings.Contains(profile, "hd")):
		tier = 2
	case codec == "dts" || codec == "ac3":
		tier = 1
	}
	channels := 2
	if au.Channels != nil {
		channels = *au.Channels
	}
	return tier, channels
}

type jfAudioChoice struct {
	Index  *int
	Reason string
	Ref    string
}

type jfSubtitleChoice struct {
	Ref    string
	Reason string
}

func (c jfAudioChoice) trackRef() string {
	if c.Index == nil {
		return ""
	}
	return embeddedTrackRef(*c.Index)
}

func jfAudioExists(f *fileRecord, ref string) bool {
	k, ok := jfParseEmbeddedTrack(ref)
	return ok && k >= 0 && k < len(parseAudioStreams(f.AudioStreamsRaw))
}

func jfSubtitleTrackExists(f *fileRecord, ref string) bool {
	if k, ok := jfParseEmbeddedTrack(ref); ok {
		streams := parseSubtitleStreams(f.SubtitleStreams)
		return k >= 0 && k < len(streams) && !streams[k].Empty
	}
	if name, ok := jfParseExternalTrack(ref); ok {
		for _, e := range jfParseExternalSubs(f.ExternalSubsRaw) {
			if e.Filename == name {
				return true
			}
		}
	}
	return false
}

func jfDefaultAudio(f *fileRecord, context jfTrackContext) jfAudioChoice {
	streams := parseAudioStreams(f.AudioStreamsRaw)
	if len(streams) == 0 {
		return jfAudioChoice{Reason: "none"}
	}
	usable := []int{}
	for i := range streams {
		if streams[i].Codec != "" {
			usable = append(usable, i)
		}
	}
	if len(usable) == 0 {
		for i := range streams {
			usable = append(usable, i)
		}
	}
	normal := []int{}
	for _, i := range usable {
		if !jfAudioPolicySpecial(streams[i]) {
			normal = append(normal, i)
		}
	}
	if len(normal) == 0 {
		normal = usable
	}
	flagged := -1
	for _, i := range normal {
		if streams[i].Default {
			flagged = i
			break
		}
	}
	container := normal[0]
	reason := "first"
	if flagged >= 0 {
		container = flagged
		reason = "default_flag"
	}
	legacy := jfAudioChoice{Index: &container, Reason: reason}
	original := context.OriginalLanguage
	if original == "" {
		return legacy
	}
	wanted := jfOriginalAudioMatches[original]
	if wanted == nil {
		wanted = []string{original}
	}
	contains := func(list []string, v string) bool {
		for _, x := range list {
			if x == v {
				return true
			}
		}
		return false
	}
	current := jfAudioPolicyLanguage(streams[container])
	if contains(wanted, current) {
		return jfAudioChoice{Index: &container, Reason: "original_language"}
	}
	if current == "" {
		return legacy
	}
	matched := []int{}
	for _, i := range normal {
		if contains(wanted, jfAudioPolicyLanguage(streams[i])) {
			matched = append(matched, i)
		}
	}
	if len(matched) == 0 {
		return legacy
	}
	best := matched[0]
	bestTier, bestCh := jfAudioPolicyQuality(streams[best])
	for _, i := range matched[1:] {
		tier, ch := jfAudioPolicyQuality(streams[i])
		if tier > bestTier || (tier == bestTier && (ch > bestCh || (ch == bestCh && i < best))) {
			best, bestTier, bestCh = i, tier, ch
		}
	}
	return jfAudioChoice{Index: &best, Reason: "original_language"}
}

func jfPolicyBestSubtitle(subs []jfPolicySubtitle, context jfTrackContext) jfPolicySubtitle {
	best := subs[0]
	rank := func(s jfPolicySubtitle) [7]int {
		scriptRank := 0
		if context.LibraryScript != "" && s.Script != context.LibraryScript {
			if s.Script == "" {
				scriptRank = 1
			} else {
				scriptRank = 2
			}
		}
		boolInt := func(b bool) int {
			if b {
				return 1
			}
			return 0
		}
		return [7]int{scriptRank, boolInt(s.SDH), boolInt(!s.AI), boolInt(!s.External), boolInt(s.Bilingual), boolInt(!s.Default), s.Order}
	}
	better := func(a, b jfPolicySubtitle) bool {
		ra, rb := rank(a), rank(b)
		for i := range ra {
			if ra[i] != rb[i] {
				return ra[i] < rb[i]
			}
		}
		return false
	}
	for _, s := range subs[1:] {
		if better(s, best) {
			best = s
		}
	}
	return best
}

func jfLegacySubtitle(f *fileRecord) jfSubtitleChoice {
	type candidate struct {
		ref      string
		external bool
		ai       bool
		def      bool
		forced   bool
		order    int
		embedded bool
	}
	var candidates []candidate
	order := 0
	subs := parseSubtitleStreams(f.SubtitleStreams)
	for k, raw := range subs {
		if raw.Empty {
			continue
		}
		candidates = append(candidates, candidate{ref: embeddedTrackRef(k), def: raw.Default, forced: raw.Forced, order: order, embedded: true})
		order++
	}
	for _, entry := range jfParseExternalSubs(f.ExternalSubsRaw) {
		if entry.Filename == "" {
			continue
		}
		candidates = append(candidates, candidate{ref: externalTrackRef(entry.Filename), external: true, ai: jfIsAIGenerated(entry.Title), def: entry.Default, forced: entry.Forced, order: order})
		order++
	}
	eligible := []candidate{}
	for _, c := range candidates {
		if c.external || c.def || c.forced {
			eligible = append(eligible, c)
		}
	}
	if len(eligible) == 0 {
		return jfSubtitleChoice{Reason: "none"}
	}
	less := func(a, b candidate) bool {
		boolInt := func(v bool) int {
			if v {
				return 1
			}
			return 0
		}
		ka := [5]int{boolInt(!a.external), boolInt(!a.ai), boolInt(!a.def), boolInt(a.forced), a.order}
		kb := [5]int{boolInt(!b.external), boolInt(!b.ai), boolInt(!b.def), boolInt(b.forced), b.order}
		for i := range ka {
			if ka[i] != kb[i] {
				return ka[i] < kb[i]
			}
		}
		return false
	}
	best := eligible[0]
	for _, c := range eligible[1:] {
		if less(c, best) {
			best = c
		}
	}
	reason := "forced_only"
	if best.external {
		reason = "external"
	} else if best.def {
		reason = "default_flag"
	}
	return jfSubtitleChoice{Ref: best.ref, Reason: reason}
}

func jfPlayingAudioLanguage(f *fileRecord, context jfTrackContext, audioRef string) string {
	streams := parseAudioStreams(f.AudioStreamsRaw)
	k, ok := jfParseEmbeddedTrack(audioRef)
	if !ok || k < 0 || k >= len(streams) {
		choice := jfDefaultAudio(f, context)
		if choice.Index == nil {
			return context.OriginalLanguage
		}
		k = *choice.Index
	}
	if k < 0 || k >= len(streams) {
		return context.OriginalLanguage
	}
	if lang := jfAudioPolicyLanguage(streams[k]); lang != "" {
		return lang
	}
	return context.OriginalLanguage
}

func jfDefaultSubtitle(f *fileRecord, context jfTrackContext, audioRef string) jfSubtitleChoice {
	if context.LibraryLanguage != "" {
		audio := jfPlayingAudioLanguage(f, context, audioRef)
		subs := jfPolicySubtitles(f)
		candidates := []jfPolicySubtitle{}
		for _, s := range subs {
			if !s.Commentary && s.Languages[context.LibraryLanguage] {
				candidates = append(candidates, s)
			}
		}
		full := []jfPolicySubtitle{}
		partial := []jfPolicySubtitle{}
		for _, s := range candidates {
			if !s.Partial {
				full = append(full, s)
			} else {
				partial = append(partial, s)
			}
		}
		sameLanguage := audio == context.LibraryLanguage
		if sameLanguage && context.LibraryLanguage != "chi" {
			if len(partial) > 0 {
				return jfSubtitleChoice{Ref: jfPolicyBestSubtitle(partial, context).Ref, Reason: "forced"}
			}
			return jfOffUnlessUnlabeled(f, subs, "same_language_off")
		}
		if len(full) > 0 {
			return jfSubtitleChoice{Ref: jfPolicyBestSubtitle(full, context).Ref, Reason: "library_language"}
		}
		if sameLanguage {
			if len(partial) > 0 {
				return jfSubtitleChoice{Ref: jfPolicyBestSubtitle(partial, context).Ref, Reason: "forced"}
			}
			return jfOffUnlessUnlabeled(f, subs, "no_language_match")
		}
	}
	return jfLegacySubtitle(f)
}

func jfOffUnlessUnlabeled(f *fileRecord, subs []jfPolicySubtitle, reason string) jfSubtitleChoice {
	legacy := jfLegacySubtitle(f)
	if legacy.Ref != "" {
		for _, s := range subs {
			if s.Ref == legacy.Ref && len(s.Languages) == 0 {
				return legacy
			}
		}
	}
	return jfSubtitleChoice{Reason: reason}
}

func jfResolveAudio(f *fileRecord, remembered string, context jfTrackContext) jfAudioChoice {
	if jfAudioExists(f, remembered) {
		k, _ := jfParseEmbeddedTrack(remembered)
		return jfAudioChoice{Index: &k, Reason: "remembered"}
	}
	return jfDefaultAudio(f, context)
}

func jfResolveSubtitle(f *fileRecord, remembered string, context jfTrackContext, audioRef string) jfSubtitleChoice {
	if remembered == "off" {
		return jfSubtitleChoice{Ref: "off", Reason: "remembered"}
	}
	if remembered != "" && jfSubtitleTrackExists(f, remembered) {
		return jfSubtitleChoice{Ref: remembered, Reason: "remembered"}
	}
	return jfDefaultSubtitle(f, context, audioRef)
}

func jfDefaultSubtitleOrOff(f *fileRecord, context jfTrackContext, audioRef string) string {
	ref := jfDefaultSubtitle(f, context, audioRef).Ref
	if ref == "" {
		return "off"
	}
	return ref
}

func jfFilmSubtitleIndex(f *fileRecord, ref string) (int, bool) {
	externals := jfParseExternalSubs(f.ExternalSubsRaw)
	audio := parseAudioStreams(f.AudioStreamsRaw)
	subs := parseSubtitleStreams(f.SubtitleStreams)
	if name, ok := jfParseExternalTrack(ref); ok {
		for i, e := range externals {
			if e.Filename == name {
				return i, true
			}
		}
		return 0, false
	}
	if k, ok := jfParseEmbeddedTrack(ref); ok {
		if k >= 0 && k < len(subs) {
			return len(externals) + 1 + len(audio) + k, true
		}
	}
	return 0, false
}

func jfAudioIndexForRef(f *fileRecord, ref string) (int, bool) {
	k, ok := jfParseEmbeddedTrack(ref)
	if !ok {
		return 0, false
	}
	audio := parseAudioStreams(f.AudioStreamsRaw)
	if k < 0 || k >= len(audio) {
		return 0, false
	}
	return len(jfParseExternalSubs(f.ExternalSubsRaw)) + 1 + k, true
}

func jfLoadRememberedTracks(ctx context.Context, a *App, memberID, itemID int64, unit playbackUnitKey) (string, string) {
	var audio, subtitle sql.NullString
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT audio_track, subtitle_track FROM playback_state WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		memberID, itemID, unit.Season, unit.Episode).Scan(&audio, &subtitle)
	if err != nil && err != sql.ErrNoRows {
		return "", ""
	}
	aout, sout := "", ""
	if audio.Valid {
		aout = audio.String
	}
	if subtitle.Valid {
		sout = subtitle.String
	}
	return aout, sout
}

func jfApplyDefaultTracks(source map[string]any, f *fileRecord, itemID int64, a *App, ctx context.Context, memberID int64, unit playbackUnitKey, audioMem, subtitleMem string) {
	context := jfTrackContextFor(a, ctx, f, itemID)
	audio := jfResolveAudio(f, audioMem, context)
	if audio.Index != nil {
		source["DefaultAudioStreamIndex"] = len(jfParseExternalSubs(f.ExternalSubsRaw)) + 1 + *audio.Index
	}
	track := jfResolveSubtitle(f, subtitleMem, context, audio.trackRef())
	if track.Ref == "off" {
		source["DefaultSubtitleStreamIndex"] = -1
	} else if track.Ref != "" {
		if index, ok := jfFilmSubtitleIndex(f, track.Ref); ok {
			source["DefaultSubtitleStreamIndex"] = index
		}
	}
}

func jfUntouchedChoice(f *fileRecord, kind, ref string, context jfTrackContext, playingAudio string) bool {
	container := strings.ToLower(strings.TrimSpace(derefStr(f.Container)))
	if container == "bluray" || container == "dvd" || container == "iso" {
		return false
	}
	if kind == "audio" {
		if len(parseAudioStreams(f.AudioStreamsRaw)) == 0 {
			return false
		}
		choice := jfDefaultAudio(f, context)
		return ref == choice.trackRef()
	}
	if !f.SubtitleValid {
		return false
	}
	choice := jfDefaultSubtitleOrOff(f, context, playingAudio)
	return ref == choice
}

// jfApplyReportedTracks mirrors playback_state.apply_track_selection: only
// non-default track choices are remembered; reporting the untouched default
// clears memory instead.
func (a *App) jfApplyReportedTracks(ctx context.Context, memberID, itemID int64, unit playbackUnitKey, files []fileRecord, audioReported, subtitleReported *string) {
	if audioReported == nil && subtitleReported == nil {
		return
	}
	var curAudio, curSub sql.NullString
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT audio_track, subtitle_track FROM playback_state WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		memberID, itemID, unit.Season, unit.Episode).Scan(&curAudio, &curSub)
	curAudioStr, curSubStr := "", ""
	if curAudio.Valid {
		curAudioStr = curAudio.String
	}
	if curSub.Valid {
		curSubStr = curSub.String
	}
	contexts := make([]jfTrackContext, len(files))
	for i := range files {
		contexts[i] = jfTrackContextFor(a, ctx, &files[i], itemID)
	}
	newAudio, newSub := curAudioStr, curSubStr
	changed := false
	if audioReported != nil && *audioReported != curAudioStr {
		untouched := false
		for i := range files {
			if jfUntouchedChoice(&files[i], "audio", *audioReported, contexts[i], "") {
				untouched = true
				break
			}
		}
		value := *audioReported
		if untouched {
			value = ""
		}
		if value != curAudioStr {
			newAudio = value
			changed = true
		}
	}
	if subtitleReported != nil && *subtitleReported != curSubStr {
		playingAudio := curAudioStr
		if audioReported != nil {
			playingAudio = *audioReported
		}
		untouched := false
		for i := range files {
			if jfUntouchedChoice(&files[i], "subtitle", *subtitleReported, contexts[i], playingAudio) {
				untouched = true
				break
			}
		}
		value := *subtitleReported
		if untouched {
			value = ""
		}
		if value != curSubStr {
			newSub = value
			changed = true
		}
	}
	if !changed {
		return
	}
	now := formatDBNow()
	var aVal, sVal any
	if newAudio != "" {
		aVal = newAudio
	}
	if newSub != "" {
		sVal = newSub
	}
	_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET audio_track = ?, subtitle_track = ?, updated_at = ? WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		aVal, sVal, now, memberID, itemID, unit.Season, unit.Episode)
}
