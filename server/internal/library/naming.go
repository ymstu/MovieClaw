package library

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
)

// NamingTemplates mirrors library.naming.NamingTemplates.
type NamingTemplates struct {
	EntryDir    string
	MovieFile   string
	SeasonDir   string
	EpisodeFile string
}

func defaultTemplates() NamingTemplates {
	return NamingTemplates{
		EntryDir:    "{title} ({year})",
		MovieFile:   "{title} ({year})",
		SeasonDir:   "Season {season:02d}",
		EpisodeFile: "{title} ({year}) - S{season:02d}E{episode:02d}",
	}
}

var forbiddenFolderChars = regexp.MustCompile(`[\\/:*?"<>|]`)
var whitespaceRun = regexp.MustCompile(`\s+`)
var namingTokenRe = regexp.MustCompile(`\{(\w+)(?::0(\d)d)?\}`)
var bracketGroupRe = regexp.MustCompile(`[(\[【][^()\[\]【】]*[)\]】]`)
var collapseLeadRe = regexp.MustCompile(`([(\[【])[\s\-–]+`)
var collapseTrailRe = regexp.MustCompile(`[\s\-–]+([)\]】])`)
var collapseDashesRe = regexp.MustCompile(`(?:\s*-\s*){2,}`)
var collapseSpacesRe = regexp.MustCompile(`\s{2,}`)
var seasonPosterRe = regexp.MustCompile(`^season(?:\d{2}|-specials)-poster\.jpg$`)

// SanitizeFolderName converts a title into a safe single path segment.
func SanitizeFolderName(name string) string {
	cleaned := forbiddenFolderChars.ReplaceAllString(name, " ")
	cleaned = whitespaceRun.ReplaceAllString(cleaned, " ")
	cleaned = strings.Trim(cleaned, " .")
	if cleaned == "" {
		return "未命名"
	}
	return cleaned
}

var titleTokens = []string{"title", "original_title", "english_title"}
var shrinkableTokens = []string{"title", "original_title", "english_title", "episode_title", "season_name", "release_name"}

const maxSegmentBytes = 200
const shrinkFloorBytes = 30

func namingValueString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	}
	return fmt.Sprint(v)
}

func tokenValue(ctx map[string]any, name, pad string) string {
	v, ok := ctx[name]
	if !ok || v == nil {
		return ""
	}
	raw := namingValueString(v)
	if raw == "" {
		return ""
	}
	text := SanitizeFolderName(raw)
	if pad != "" {
		allDigits := true
		for _, r := range text {
			if r < '0' || r > '9' {
				allDigits = false
				break
			}
		}
		if allDigits && text != "" {
			if n, err := strconv.Atoi(text); err == nil {
				text = fmt.Sprintf("%0*d", len(pad), n)
			}
		}
	}
	return text
}

func dropEmptyGroups(template string, ctx map[string]any) string {
	return bracketGroupRe.ReplaceAllStringFunc(template, func(group string) string {
		matches := namingTokenRe.FindAllStringSubmatch(group, -1)
		if len(matches) == 0 {
			return group
		}
		for _, m := range matches {
			pad := ""
			if m[2] != "" {
				pad = m[2]
			}
			if tokenValue(ctx, m[1], pad) != "" {
				return group
			}
		}
		return ""
	})
}

func collapseName(text string) string {
	text = collapseLeadRe.ReplaceAllString(text, "$1")
	text = collapseTrailRe.ReplaceAllString(text, "$1")
	text = collapseDashesRe.ReplaceAllString(text, " - ")
	text = collapseSpacesRe.ReplaceAllString(text, " ")
	return strings.Trim(text, " -–.")
}

func dedupeTitles(template string, ctx map[string]any) map[string]any {
	out := make(map[string]any, len(ctx))
	for k, v := range ctx {
		out[k] = v
	}
	isTitle := map[string]bool{}
	for _, t := range titleTokens {
		isTitle[t] = true
	}
	seen := map[string]bool{}
	for _, m := range namingTokenRe.FindAllStringSubmatch(template, -1) {
		name := m[1]
		if !isTitle[name] {
			continue
		}
		pad := ""
		if m[2] != "" {
			pad = m[2]
		}
		value := strings.ToLower(tokenValue(out, name, pad))
		if value == "" {
			continue
		}
		if seen[value] {
			out[name] = nil
		}
		seen[value] = true
	}
	return out
}

func renderNameOnce(template string, ctx map[string]any) string {
	text := dropEmptyGroups(template, ctx)
	text = namingTokenRe.ReplaceAllStringFunc(text, func(tok string) string {
		m := namingTokenRe.FindStringSubmatch(tok)
		pad := ""
		if m[2] != "" {
			pad = m[2]
		}
		return tokenValue(ctx, m[1], pad)
	})
	return SanitizeFolderName(collapseName(text))
}

func cutBytes(text string, limit int) string {
	if limit < 0 {
		limit = 0
	}
	b := []byte(text)
	if len(b) <= limit {
		return text
	}
	cut := string(b[:limit])
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}

// RenderName renders one naming template segment.
func RenderName(template string, context map[string]any) string {
	ctx := dedupeTitles(template, context)
	text := renderNameOnce(template, ctx)
	for i := 0; i < len(shrinkableTokens)*2; i++ {
		over := len(text) - maxSegmentBytes
		if over <= 0 {
			return text
		}
		bestName := ""
		bestSize := -1
		sizes := map[string]int{}
		for _, n := range shrinkableTokens {
			size := len(tokenValue(ctx, n, ""))
			sizes[n] = size
			if size > bestSize {
				bestSize = size
				bestName = n
			}
		}
		if bestSize <= shrinkFloorBytes {
			break
		}
		keep := bestSize - over
		if keep < shrinkFloorBytes {
			keep = shrinkFloorBytes
		}
		truncated := strings.Trim(cutBytes(tokenValue(ctx, bestName, ""), keep), " .-")
		ctx[bestName] = truncated
		text = renderNameOnce(template, ctx)
	}
	return SanitizeFolderName(cutBytes(text, maxSegmentBytes))
}

// ItemContext builds the template context for one media item.
type ItemContext struct {
	Title         string
	OriginalTitle string
	EnglishTitle  string
	Year          *int
	TMDBID        *int64
	IMDBID        string
	DoubanID      string
}

func (ic ItemContext) Map() map[string]any {
	out := map[string]any{
		"title":          ic.Title,
		"original_title": nil,
		"english_title":  nil,
		"year":           nil,
		"tmdb_id":        nil,
		"imdb_id":        nil,
		"douban_id":      nil,
	}
	if ic.OriginalTitle != "" {
		out["original_title"] = ic.OriginalTitle
	}
	if ic.EnglishTitle != "" {
		out["english_title"] = ic.EnglishTitle
	}
	if ic.Year != nil {
		out["year"] = *ic.Year
	}
	if ic.TMDBID != nil {
		out["tmdb_id"] = *ic.TMDBID
	}
	if ic.IMDBID != "" {
		out["imdb_id"] = ic.IMDBID
	}
	if ic.DoubanID != "" {
		out["douban_id"] = ic.DoubanID
	}
	return out
}

// FileAttrs builds the template attributes from ledger columns.
type FileAttrs struct {
	Resolution   *string
	MediaSource  *string
	ReleaseGroup *string
	VideoCodec   *string
	HDR          *string
	BitDepth     *int
	AudioStreams []any
	SiteID       *string
	ReleaseName  *string
}

var codecLabels = map[string]string{
	"hevc": "HEVC", "h264": "H.264", "av1": "AV1", "vp9": "VP9",
	"mpeg2video": "MPEG-2", "vc1": "VC-1",
}
var hdrLabels = map[string]string{"Dolby Vision": "DV"}
var audioCodecLabels = map[string]string{
	"aac": "AAC", "ac3": "DD", "eac3": "DDP", "truehd": "TrueHD",
	"dts": "DTS", "flac": "FLAC", "opus": "Opus", "mp3": "MP3", "lpcm": "LPCM",
}
var genericAudioProfiles = map[string]bool{"lc": true, "main": true, "high": true, "baseline": true, "main 10": true}
var channelLabels = map[int]string{1: "1.0", 2: "2.0", 6: "5.1", 7: "6.1", 8: "7.1"}

func AudioLabel(streams []any) *string {
	if len(streams) == 0 {
		return nil
	}
	var picked map[string]any
	for _, s := range streams {
		m, ok := s.(map[string]any)
		if !ok {
			continue
		}
		if isDefault, _ := m["default"].(bool); isDefault {
			picked = m
			break
		}
		if picked == nil {
			picked = m
		}
	}
	if picked == nil {
		return nil
	}
	codec := strings.ToLower(namingValueString(picked["codec"]))
	if strings.HasPrefix(codec, "pcm_") {
		codec = "lpcm"
	}
	var base string
	if codec != "" {
		if label, ok := audioCodecLabels[codec]; ok {
			base = label
		} else {
			base = strings.ToUpper(codec)
		}
	}
	profile := namingValueString(picked["profile"])
	var name string
	if strings.Contains(strings.ToLower(profile), "atmos") {
		if base != "" {
			name = base + " Atmos"
		} else {
			name = "Atmos"
		}
	} else if profile != "" && !genericAudioProfiles[strings.ToLower(profile)] {
		name = profile
	} else {
		name = base
	}
	layout := strings.TrimSpace(strings.Split(namingValueString(picked["channel_layout"]), "(")[0])
	var chanLabel string
	if layout != "" && layout[0] >= '0' && layout[0] <= '9' {
		chanLabel = layout
	} else if ch, ok := picked["channels"]; ok {
		if n, ok := intFromAny(ch); ok {
			if label, ok := channelLabels[n]; ok {
				chanLabel = label
			} else {
				chanLabel = fmt.Sprintf("%dch", n)
			}
		}
	}
	parts := []string{}
	if name != "" {
		parts = append(parts, name)
	}
	if chanLabel != "" {
		parts = append(parts, chanLabel)
	}
	if len(parts) == 0 {
		return nil
	}
	out := strings.Join(parts, " ")
	return &out
}

func intFromAny(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), true
	case int:
		return x, true
	case int64:
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		return int(n), err == nil
	}
	return 0, false
}

func fileAttrContext(a FileAttrs, base map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	setStr := func(key string, p *string) {
		if p != nil && *p != "" {
			out[key] = *p
		} else {
			out[key] = nil
		}
	}
	setStr("resolution", a.Resolution)
	setStr("media_source", a.MediaSource)
	setStr("release_group", a.ReleaseGroup)
	if a.VideoCodec != nil && *a.VideoCodec != "" {
		v := *a.VideoCodec
		if label, ok := codecLabels[v]; ok {
			out["video_codec"] = label
		} else {
			out["video_codec"] = strings.ToUpper(v)
		}
	} else {
		out["video_codec"] = nil
	}
	if a.HDR != nil && *a.HDR != "" {
		v := *a.HDR
		if label, ok := hdrLabels[v]; ok {
			out["hdr"] = label
		} else {
			out["hdr"] = v
		}
	} else {
		out["hdr"] = nil
	}
	if a.BitDepth != nil && *a.BitDepth > 0 {
		out["bit_depth"] = fmt.Sprintf("%dbit", *a.BitDepth)
	} else {
		out["bit_depth"] = nil
	}
	if label := AudioLabel(a.AudioStreams); label != nil {
		out["audio"] = *label
	} else {
		out["audio"] = nil
	}
	setStr("site", a.SiteID)
	setStr("release_name", a.ReleaseName)
	return out
}

func entryDirName(item ItemContext, tpl NamingTemplates) string {
	return RenderName(tpl.EntryDir, item.Map())
}

func movieFileName(item ItemContext, tpl NamingTemplates, attrs FileAttrs) string {
	return RenderName(tpl.MovieFile, fileAttrContext(attrs, item.Map()))
}

func seasonDirName(season int, item ItemContext, seasonName string, tpl NamingTemplates) string {
	ctx := item.Map()
	ctx["season"] = season
	if seasonName != "" {
		ctx["season_name"] = seasonName
	} else {
		ctx["season_name"] = nil
	}
	return RenderName(tpl.SeasonDir, ctx)
}

func episodeFileName(item ItemContext, season, episode int, seasonName, episodeTitle string, attrs FileAttrs, tpl NamingTemplates) string {
	ctx := fileAttrContext(attrs, item.Map())
	ctx["season"] = season
	ctx["episode"] = episode
	if seasonName != "" {
		ctx["season_name"] = seasonName
	} else {
		ctx["season_name"] = nil
	}
	if episodeTitle != "" {
		ctx["episode_title"] = episodeTitle
	} else {
		ctx["episode_title"] = nil
	}
	return RenderName(tpl.EpisodeFile, ctx)
}

// EffectiveTemplates resolves builtin defaults -> global scrape setting ->
// library scrape_overrides.
func (s *Service) EffectiveTemplates(ctx context.Context, libID int64) NamingTemplates {
	tpl := defaultTemplates()
	global := scrapeconf.DefaultScrapeSetting()
	if s.Store != nil {
		if loaded, err := scrapeconf.LoadScrape(ctx, s.Store); err == nil {
			global = loaded
		}
	}
	pick := func(globalVal, overrideVal string) string {
		if strings.TrimSpace(overrideVal) != "" {
			return strings.TrimSpace(overrideVal)
		}
		if strings.TrimSpace(globalVal) != "" {
			return strings.TrimSpace(globalVal)
		}
		return ""
	}
	overrides := map[string]any{}
	if libID > 0 {
		var raw string
		if err := s.DB.SQL.QueryRowContext(ctx, "SELECT COALESCE(scrape_overrides, '') FROM library WHERE id = ?", libID).Scan(&raw); err == nil && strings.TrimSpace(raw) != "" {
			_ = json.Unmarshal([]byte(raw), &overrides)
		}
	}
	ov := func(key string) string {
		if v, ok := overrides[key]; ok {
			if str, ok := v.(string); ok {
				return str
			}
		}
		return ""
	}
	if v := pick(global.NamingEntryDir, ov("naming_entry_dir")); v != "" {
		tpl.EntryDir = v
	}
	if v := pick(global.NamingMovieFile, ov("naming_movie_file")); v != "" {
		tpl.MovieFile = v
	}
	if v := pick(global.NamingSeasonDir, ov("naming_season_dir")); v != "" {
		tpl.SeasonDir = v
	}
	if v := pick(global.NamingEpisodeFile, ov("naming_episode_file")); v != "" {
		tpl.EpisodeFile = v
	}
	return tpl
}

// SidecarSkipExts are video extensions that are independent versions, not
// sidecars of a main file.
var sidecarSkipExts = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".ts": true, ".m2ts": true, ".wmv": true,
	".mov": true, ".flv": true, ".rmvb": true, ".mpg": true, ".mpeg": true, ".m4v": true,
	".webm": true, ".strm": true, ".iso": true,
}
var sidecarBifTail = regexp.MustCompile(`(?i)^-\d+(?:-\d+)*\.bif$`)

// SidecarTail returns the suffix to append to the new main stem, or "" when
// entry is not a sidecar of main.
func SidecarTail(mainPath, entryPath string) string {
	if mainPath == entryPath {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(entryPath))
	if sidecarSkipExts[ext] {
		return ""
	}
	mainName := filepath.Base(mainPath)
	entryName := filepath.Base(entryPath)
	mainExt := filepath.Ext(mainName)
	stem := strings.TrimSuffix(mainName, mainExt)
	if !strings.HasPrefix(entryName, stem) {
		return ""
	}
	tail := entryName[len(stem):]
	if strings.HasPrefix(entryName, stem+".") || strings.HasPrefix(entryName, stem+"-thumb.") {
		return tail
	}
	if sidecarBifTail.MatchString(tail) {
		return tail
	}
	return ""
}

// FindSidecars returns sidebar entries for mainPath sorted by name.
func FindSidecars(mainPath string) []string {
	if !filepath.IsAbs(mainPath) {
		return nil
	}
	info, err := os.Stat(mainPath)
	if err == nil && info.IsDir() {
		return nil
	}
	if filepath.Ext(mainPath) == "" {
		return nil
	}
	dirEntries, err := os.ReadDir(filepath.Dir(mainPath))
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(dirEntries))
	for _, e := range dirEntries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	var out []string
	for _, name := range names {
		full := filepath.Join(filepath.Dir(mainPath), name)
		if SidecarTail(mainPath, full) != "" {
			out = append(out, full)
		}
	}
	return out
}
