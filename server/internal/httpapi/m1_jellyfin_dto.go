package httpapi

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const jfTicksPerSecond = 10000000
const jfTicksPerMS = 10000

type jfDtoOptions struct {
	fields         map[string]bool
	enableUserData bool
	enableImages   bool
	allFields      bool
}

func (o jfDtoOptions) has(name string) bool {
	return o.allFields || o.fields[name]
}

func jfParseBoolParam(raw string) bool {
	return strings.ToLower(strings.TrimSpace(raw)) == "true"
}

func jfParseDtoOptions(r *http.Request) jfDtoOptions {
	q := r.URL.Query()
	opts := jfDtoOptions{
		fields:         map[string]bool{},
		enableUserData: true,
		enableImages:   true,
	}
	if raw := q.Get("fields"); raw != "" {
		for _, p := range strings.Split(raw, ",") {
			p = strings.TrimSpace(p)
			if p != "" {
				opts.fields[p] = true
			}
		}
	}
	if raw, ok := q["enableUserData"]; ok && len(raw) > 0 {
		opts.enableUserData = jfParseBoolParam(raw[0])
	}
	if raw, ok := q["enableImages"]; ok && len(raw) > 0 {
		opts.enableImages = jfParseBoolParam(raw[0])
	}
	return opts
}

func jfAllFieldsOptions() jfDtoOptions {
	return jfDtoOptions{fields: map[string]bool{}, enableUserData: true, enableImages: true, allFields: true}
}

func jfPythonISO(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	t, err := settings.ParseDBTime(raw)
	if err != nil {
		return raw
	}
	base := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		base += "." + fmtSixDigits(us)
	}
	return base
}

func fmtSixDigits(v int) string {
	s := strconv.Itoa(v)
	for len(s) < 6 {
		s = "0" + s
	}
	return s
}

func jfAssetTag(rel *string, updatedAt string) string {
	if rel == nil || *rel == "" {
		return ""
	}
	sum := md5.Sum([]byte(*rel + ":" + jfPythonISO(updatedAt)))
	return hex.EncodeToString(sum[:])
}

func jfTmdbTag(path string) string {
	if path == "" {
		return ""
	}
	sum := md5.Sum([]byte("tmdb:" + path))
	return hex.EncodeToString(sum[:])
}

func jfPosterTag(li *loadedItem) string {
	if t := jfAssetTag(li.posterFile, li.metadataUpdatedAt); t != "" {
		return t
	}
	return jfTmdbTag(li.posterPath)
}

func jfBackdropTag(li *loadedItem) string {
	if t := jfAssetTag(li.backdropFile, li.metadataUpdatedAt); t != "" {
		return t
	}
	return jfTmdbTag(derefStr(li.backdropPath))
}

func jfLogoTag(li *loadedItem) string {
	if t := jfAssetTag(li.logoFile, li.metadataUpdatedAt); t != "" {
		return t
	}
	return jfTmdbTag(derefStr(li.logoPath))
}

func jfPrimaryAspect(li *loadedItem) float64 {
	if li.posterWidth != nil && li.posterHeight != nil && *li.posterWidth > 0 && *li.posterHeight > 0 {
		return math.Round(float64(*li.posterWidth)/float64(*li.posterHeight)*10000) / 10000
	}
	if li.view.Source == "tmdb" {
		return math.Round(float64(2)/float64(3)*10000) / 10000
	}
	if li.view.Kind == "photo" {
		return math.Round(float64(4)/float64(3)*10000) / 10000
	}
	return math.Round(float64(16)/float64(9)*10000) / 10000
}

func jfItemTypeOf(kind string) string {
	switch kind {
	case "movie":
		return "Movie"
	case "tv":
		return "Series"
	case "video":
		return "Video"
	case "photo":
		return "Photo"
	default:
		return "Movie"
	}
}

func jfIsLeafKind(kind string) bool {
	return kind == "movie" || kind == "video"
}

func jfMetaGenres(raw string) []string {
	out := []string{}
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return out
	}
	var arr []any
	if json.Unmarshal([]byte(raw), &arr) != nil {
		return out
	}
	for _, v := range arr {
		switch x := v.(type) {
		case string:
			out = append(out, x)
		case map[string]any:
			if n, ok := x["name"].(string); ok {
				out = append(out, n)
			}
		}
	}
	return out
}

func jfApplyMetadataFields(dto map[string]any, li *loadedItem, opts jfDtoOptions) {
	if !li.hasMetadata {
		return
	}
	if li.metadata.ContentRating != nil && *li.metadata.ContentRating != "" {
		dto["OfficialRating"] = *li.metadata.ContentRating
	}
	if li.metadata.VoteAverage != nil && *li.metadata.VoteAverage > 0 {
		dto["CommunityRating"] = apiFloat(math.Round(*li.metadata.VoteAverage*10) / 10)
	}
	if li.metadata.ReleaseDate != nil && *li.metadata.ReleaseDate != "" {
		dto["PremiereDate"] = jfDateZ(*li.metadata.ReleaseDate)
	}
	if opts.has("Overview") && li.metadata.Overview != nil && *li.metadata.Overview != "" {
		dto["Overview"] = *li.metadata.Overview
	}
	if opts.has("Genres") {
		dto["Genres"] = jfMetaGenres(li.metadata.GenresRaw)
	}
	if opts.has("Studios") {
		studios := []any{}
		for _, s := range li.metadata.Studios {
			if strings.TrimSpace(s) != "" {
				studios = append(studios, map[string]any{"Name": s, "Id": jfStudioGUID(s)})
			}
		}
		dto["Studios"] = studios
	}
	if opts.has("Taglines") && li.metadata.Tagline != nil && *li.metadata.Tagline != "" {
		dto["Taglines"] = []string{*li.metadata.Tagline}
	}
}

func jfApplyProviderIDs(dto map[string]any, li *loadedItem, opts jfDtoOptions) {
	if !opts.has("ProviderIds") {
		return
	}
	providers := map[string]any{}
	if li.view.TMDBID != nil {
		providers["Tmdb"] = strconv.FormatInt(*li.view.TMDBID, 10)
	}
	if li.imdbID != nil && *li.imdbID != "" {
		providers["Imdb"] = *li.imdbID
	}
	dto["ProviderIds"] = providers
}

func jfApplyItemImages(dto map[string]any, li *loadedItem, opts jfDtoOptions) {
	if !opts.enableImages {
		return
	}
	tags := map[string]any{}
	if poster := jfPosterTag(li); poster != "" {
		tags["Primary"] = poster
		dto["PrimaryImageAspectRatio"] = apiFloat(jfPrimaryAspect(li))
	}
	if logo := jfLogoTag(li); logo != "" {
		tags["Logo"] = logo
	}
	dto["ImageTags"] = tags
	backdrops := []any{}
	if bd := jfBackdropTag(li); bd != "" {
		backdrops = append(backdrops, bd)
	}
	dto["BackdropImageTags"] = backdrops
}

type jfState struct {
	PositionMS   int64
	Played       bool
	PlayCount    int
	IsFavorite   bool
	LastPlayedAt *string
}

type jfEpisodeRow struct {
	Name           string
	Overview       string
	AirDate        string
	RuntimeMinutes *int
	VoteAverage    *float64
	StillFile      string
	StillPath      string
	UpdatedAt      string
}

type jfSeasonRow struct {
	Name       string
	AirDate    string
	PosterFile string
	PosterPath string
	UpdatedAt  string
}

type jfBundle struct {
	li           *loadedItem
	a            *App
	ctx          context.Context
	states       map[[2]int]jfState
	seasons      map[int]jfSeasonRow
	episodes     map[[2]int]jfEpisodeRow
	peopleLoaded bool
	people       []jfBundlePerson
}

type jfBundlePerson struct {
	person     jfPerson
	department string
	character  string
	order      int
}

func (b *jfBundle) loadPeople() {
	if b.peopleLoaded {
		return
	}
	b.peopleLoaded = true
	rows, err := b.a.DB.SQL.QueryContext(b.ctx, `
SELECT p.id, p.name, COALESCE(p.original_name, ''), COALESCE(p.profile_path, ''),
       mip.department, COALESCE(mip.character, ''), mip.credit_order
FROM media_item_person mip
JOIN person p ON p.id = mip.person_id
WHERE mip.media_item_id = ?`, b.li.view.MediaItemID)
	if err != nil {
		return
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var bp jfBundlePerson
		if rows.Scan(&bp.person.ID, &bp.person.Name, &bp.person.OriginalName, &bp.person.ProfilePath,
			&bp.department, &bp.character, &bp.order) == nil {
			b.people = append(b.people, bp)
		}
	}
	sort.SliceStable(b.people, func(i, j int) bool {
		di, dj := 1, 1
		if b.people[i].department == "cast" {
			di = 0
		}
		if b.people[j].department == "cast" {
			dj = 0
		}
		if di != dj {
			return di < dj
		}
		return b.people[i].order < b.people[j].order
	})
}

func jfApplyPeople(dto map[string]any, b *jfBundle, opts jfDtoOptions) {
	if !opts.has("People") {
		return
	}
	b.loadPeople()
	if len(b.people) == 0 {
		return
	}
	out := make([]any, 0, len(b.people))
	for _, bp := range b.people {
		entry := map[string]any{
			"Name": bp.person.Name,
			"Id":   jfGUID(jfKindPerson, bp.person.ID, 0, 0),
			"Type": "Director",
		}
		if bp.department == "cast" {
			entry["Type"] = "Actor"
		}
		if bp.character != "" {
			entry["Role"] = bp.character
		}
		if bp.person.ProfilePath != "" {
			sum := md5.Sum([]byte(bp.person.ProfilePath))
			entry["PrimaryImageTag"] = hex.EncodeToString(sum[:])
		}
		out = append(out, entry)
	}
	dto["People"] = out
}

func (a *App) jfLoadBundle(ctx context.Context, ownerID int64, li *loadedItem) *jfBundle {
	b := &jfBundle{
		li:       li,
		a:        a,
		ctx:      ctx,
		states:   a.jfLoadStates(ctx, ownerID, li.view.MediaItemID),
		seasons:  map[int]jfSeasonRow{},
		episodes: map[[2]int]jfEpisodeRow{},
	}
	if rows, err := a.DB.SQL.QueryContext(ctx, `SELECT season_number, name, COALESCE(CAST(air_date AS TEXT), ''), COALESCE(poster_file, ''), COALESCE(poster_path, ''), updated_at
FROM media_season WHERE media_item_id = ?`, li.view.MediaItemID); err == nil {
		for rows.Next() {
			var season int
			var r jfSeasonRow
			if rows.Scan(&season, &r.Name, &r.AirDate, &r.PosterFile, &r.PosterPath, &r.UpdatedAt) == nil {
				b.seasons[season] = r
			}
		}
		_ = rows.Close()
	}
	if rows, err := a.DB.SQL.QueryContext(ctx, `SELECT season_number, episode_number, name, COALESCE(overview, ''),
       COALESCE(CAST(air_date AS TEXT), ''), runtime_minutes, vote_average, COALESCE(still_file, ''), COALESCE(still_path, ''), updated_at
FROM media_episode WHERE media_item_id = ?`, li.view.MediaItemID); err == nil {
		for rows.Next() {
			var season, episode int
			var name, overview, airDate, still, stillPath, updated string
			var runtime sql.NullInt64
			var vote sql.NullFloat64
			if rows.Scan(&season, &episode, &name, &overview, &airDate, &runtime, &vote, &still, &stillPath, &updated) == nil {
				b.episodes[[2]int{season, episode}] = jfEpisodeRow{
					Name: name, Overview: overview, AirDate: airDate,
					RuntimeMinutes: nullInt(runtime), VoteAverage: nullFloat(vote),
					StillFile: still, StillPath: stillPath, UpdatedAt: updated,
				}
			}
		}
		_ = rows.Close()
	}
	return b
}

func (a *App) jfLoadStates(ctx context.Context, ownerID, itemID int64) map[[2]int]jfState {
	out := map[[2]int]jfState{}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT season_number, episode_number, position_ms, played, play_count, is_favorite, last_played_at
FROM playback_state WHERE member_id = ? AND media_item_id = ?`, ownerID, itemID)
	if err != nil {
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s, e int
		var st jfState
		var played, count, fav int64
		var last sql.NullString
		if rows.Scan(&s, &e, &st.PositionMS, &played, &count, &fav, &last) == nil {
			st.Played = played != 0
			st.PlayCount = int(count)
			st.IsFavorite = fav != 0
			st.LastPlayedAt = nullStr(last)
			out[[2]int{s, e}] = st
		}
	}
	return out
}

func jfUnitRuntimeMS(b *jfBundle, season, episode int) int64 {
	for i := range b.li.files {
		f := &b.li.files[i]
		if f.SeasonNumber == season && f.EpisodeNumber == episode && f.DurationSeconds != nil && *f.DurationSeconds != 0 {
			return int64(*f.DurationSeconds) * 1000
		}
	}
	if !jfIsLeafKind(b.li.view.Kind) {
		if ep, ok := b.episodes[[2]int{season, episode}]; ok && ep.RuntimeMinutes != nil && *ep.RuntimeMinutes != 0 {
			return int64(*ep.RuntimeMinutes) * 60000
		}
	}
	if b.li.hasMetadata && b.li.metadata.RuntimeMinutes != nil && *b.li.metadata.RuntimeMinutes != 0 {
		return int64(*b.li.metadata.RuntimeMinutes) * 60000
	}
	return 0
}

func jfLeafUserData(b *jfBundle, season, episode int, guid string) map[string]any {
	st, ok := b.states[[2]int{season, episode}]
	runtimeMS := jfUnitRuntimeMS(b, season, episode)
	ud := map[string]any{
		"PlaybackPositionTicks": int64(0),
		"PlayCount":             0,
		"IsFavorite":            false,
		"Played":                false,
		"Key":                   guid,
		"ItemId":                guid,
	}
	if ok {
		ud["PlaybackPositionTicks"] = st.PositionMS * jfTicksPerMS
		ud["PlayCount"] = st.PlayCount
		ud["IsFavorite"] = st.IsFavorite
		ud["Played"] = st.Played
		if st.PositionMS > 0 && runtimeMS > 0 {
			pct := float64(st.PositionMS) / float64(runtimeMS) * 100
			if pct > 0 {
				ud["PlayedPercentage"] = apiFloat(pct)
			}
		}
		if st.LastPlayedAt != nil && *st.LastPlayedAt != "" {
			ud["LastPlayedDate"] = jfTimestampFromDB(*st.LastPlayedAt)
		}
	}
	return ud
}

func jfUnits(li *loadedItem) [][2]int {
	seen := map[[2]int]bool{}
	var out [][2]int
	for i := range li.files {
		f := &li.files[i]
		k := [2]int{f.SeasonNumber, f.EpisodeNumber}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out
}

func jfFolderUserData(b *jfBundle, guid string, season *int) map[string]any {
	units := jfUnits(b.li)
	played, total := 0, 0
	var last *string
	for _, u := range units {
		if season != nil && u[0] != *season {
			continue
		}
		total++
		if st, ok := b.states[u]; ok {
			if st.Played {
				played++
			}
			if st.LastPlayedAt != nil && *st.LastPlayedAt != "" {
				if last == nil || *st.LastPlayedAt > *last {
					v := *st.LastPlayedAt
					last = &v
				}
			}
		}
	}
	sentinel := [2]int{-1, -1}
	if season != nil {
		sentinel = [2]int{*season, -1}
	}
	fav := false
	if st, ok := b.states[sentinel]; ok {
		fav = st.IsFavorite
	}
	ud := map[string]any{
		"PlaybackPositionTicks": 0,
		"PlayCount":             0,
		"IsFavorite":            fav,
		"UnplayedItemCount":     total - played,
		"Key":                   guid,
		"ItemId":                guid,
	}
	if total > 0 {
		ud["PlayedPercentage"] = apiFloat(float64(played) / float64(total) * 100)
		ud["Played"] = played >= total
	} else {
		ud["Played"] = true
	}
	if last != nil {
		ud["LastPlayedDate"] = jfTimestampFromDB(*last)
	}
	return ud
}

func jfLanguageDisplay(code *string) string {
	if code == nil || *code == "" {
		return ""
	}
	m := map[string]string{
		"chi": "Chinese", "zho": "Chinese", "eng": "English", "jpn": "Japanese",
		"kor": "Korean", "fre": "French", "fra": "French", "ger": "German",
		"deu": "German", "spa": "Spanish", "rus": "Russian", "ita": "Italian",
		"por": "Portuguese", "tha": "Thai", "hin": "Hindi", "ara": "Arabic",
		"can": "Cantonese", "yue": "Cantonese",
	}
	low := strings.ToLower(*code)
	if v, ok := m[low]; ok {
		return v
	}
	if low == "" {
		return ""
	}
	return strings.ToUpper(low[:1]) + strings.ToLower(low[1:])
}

func jfProtocolBitrate(f *fileRecord) *int {
	if f.BitRate != nil && *f.BitRate > 0 && *f.BitRate < (1<<31) {
		v := *f.BitRate
		return &v
	}
	return nil
}

func jfResolutionWH(res string) (int, int, bool) {
	switch res {
	case "4320p":
		return 7680, 4320, true
	case "2160p":
		return 3840, 2160, true
	case "1440p":
		return 2560, 1440, true
	case "1080p":
		return 1920, 1080, true
	case "720p":
		return 1280, 720, true
	case "480p":
		return 720, 480, true
	}
	return 0, 0, false
}

func jfVideoRange(f *fileRecord) (string, string) {
	if f.HDR == nil || *f.HDR == "" {
		if (f.VideoCodec != nil && *f.VideoCodec != "") || (f.Resolution != nil && *f.Resolution != "") || (f.BitDepth != nil && *f.BitDepth != 0) {
			return "SDR", "SDR"
		}
		return "Unknown", "Unknown"
	}
	norm := strings.ToUpper(*f.HDR)
	if strings.Contains(norm, "HLG") {
		return "HDR", "HLG"
	}
	if strings.Contains(norm, "DOLBY") || norm == "DV" || strings.Contains(norm, "DOVI") {
		return "HDR", "DOVI"
	}
	return "HDR", "HDR10"
}

func jfEmbeddedSubtitleFormat(codec string) string {
	c := strings.ToLower(codec)
	switch c {
	case "ass", "ssa":
		return "ass"
	case "subrip", "srt", "mov_text", "text", "webvtt", "vtt":
		return "srt"
	case "hdmv_pgs_subtitle", "pgs", "pgssub":
		return "sup"
	}
	return ""
}

func jfWithRequiredFlags(stream map[string]any) map[string]any {
	codec, _ := stream["Codec"].(string)
	isText := false
	if t, _ := stream["Type"].(string); t == "Subtitle" {
		f := jfEmbeddedSubtitleFormat(codec)
		isText = f == "srt" || f == "ass"
	}
	base := map[string]any{
		"IsInterlaced":           false,
		"IsHearingImpaired":      false,
		"IsOriginal":             false,
		"IsTextSubtitleStream":   isText,
		"SupportsExternalStream": isText,
	}
	for k, v := range stream {
		base[k] = v
	}
	return base
}

type jfExternalSub struct {
	Filename string
	Format   string
	Language string
	Title    string
	Default  bool
	Forced   bool
	SDH      bool
}

func jfParseExternalSubs(raw string) []jfExternalSub {
	var arr []map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(raw)), &arr) != nil {
		return nil
	}
	out := make([]jfExternalSub, 0, len(arr))
	for _, m := range arr {
		var e jfExternalSub
		if s, ok := m["filename"].(string); ok {
			e.Filename = s
		}
		if s, ok := m["format"].(string); ok {
			e.Format = s
		}
		if s, ok := m["language"].(string); ok {
			e.Language = s
		}
		if s, ok := m["title"].(string); ok {
			e.Title = s
		}
		e.Default, _ = m["default"].(bool)
		e.Forced, _ = m["forced"].(bool)
		e.SDH, _ = m["sdh"].(bool)
		out = append(out, e)
	}
	return out
}

func jfMediaStreamsDTO(f *fileRecord) []any {
	streams := []any{}
	index := 0
	// External subtitles first.
	for _, e := range jfParseExternalSubs(f.ExternalSubsRaw) {
		fmtLower := strings.ToLower(e.Format)
		codec := fmtLower
		switch fmtLower {
		case "srt":
			codec = "subrip"
		case "vtt":
			codec = "webvtt"
		}
		var langPtr *string
		if e.Language != "" {
			v := e.Language
			langPtr = &v
		}
		langDisplay := jfLanguageDisplay(langPtr)
		parts := []string{}
		if langDisplay != "" {
			parts = append(parts, langDisplay)
		} else if e.Title != "" {
			parts = append(parts, e.Title)
		} else {
			parts = append(parts, "Und")
		}
		if langDisplay != "" && e.Title != "" {
			parts = append(parts, e.Title)
		}
		if e.Default {
			parts = append(parts, "Default")
		}
		if e.Forced {
			parts = append(parts, "Forced")
		}
		if codec != "" {
			parts = append(parts, strings.ToUpper(codec))
		}
		parts = append(parts, "External")
		m := map[string]any{
			"Type": "Subtitle", "Index": index, "IsDefault": e.Default, "IsForced": e.Forced,
			"IsHearingImpaired": e.SDH, "IsExternal": true, "SupportsExternalStream": true,
			"IsTextSubtitleStream": true, "DisplayTitle": strings.Join(parts, " - "),
		}
		if e.Filename != "" {
			if filepath.IsAbs(e.Filename) {
				m["Path"] = e.Filename
			} else {
				m["Path"] = filepath.Join(filepath.Dir(f.FilePath), e.Filename)
			}
		}
		if codec != "" {
			m["Codec"] = codec
		}
		if e.Language != "" {
			m["Language"] = e.Language
		}
		if e.Title != "" {
			m["Title"] = e.Title
		}
		streams = append(streams, jfWithRequiredFlags(m))
		index++
	}
	// Video stream is always emitted.
	videoRange, rangeType := jfVideoRange(f)
	codec := strings.ToLower(derefStr(f.VideoCodec))
	resText := strings.ReplaceAll(strings.ReplaceAll(derefStr(f.Resolution), "2160p", "4K"), "4320p", "8K")
	titleParts := []string{}
	if resText != "" {
		titleParts = append(titleParts, resText)
	}
	if codec != "" {
		titleParts = append(titleParts, strings.ToUpper(codec))
	}
	if videoRange != "" && videoRange != "Unknown" {
		titleParts = append(titleParts, videoRange)
	}
	disp := strings.Join(titleParts, " ")
	if disp == "" {
		disp = "Video"
	}
	v := map[string]any{
		"Type": "Video", "Index": index, "IsDefault": true, "IsForced": false, "IsExternal": false,
		"VideoRange": videoRange, "VideoRangeType": rangeType, "DisplayTitle": disp,
	}
	if codec != "" {
		v["Codec"] = codec
	}
	if f.BitDepth != nil && *f.BitDepth != 0 {
		v["BitDepth"] = *f.BitDepth
	}
	if br := jfProtocolBitrate(f); br != nil {
		v["BitRate"] = *br
	}
	if w, h, ok := jfResolutionWH(derefStr(f.Resolution)); ok {
		v["Width"] = w
		v["Height"] = h
	}
	streams = append(streams, jfWithRequiredFlags(v))
	index++
	// Audio streams.
	for _, au := range parseAudioStreams(f.AudioStreamsRaw) {
		acodec := strings.ToLower(au.Codec)
		lang := jfLanguageDisplay(au.Language)
		parts := []string{}
		if lang != "" {
			parts = append(parts, lang)
		}
		if au.Profile != nil && *au.Profile != "" {
			parts = append(parts, *au.Profile)
		} else if acodec != "" {
			parts = append(parts, strings.ToUpper(acodec))
		}
		if au.ChannelLayout != nil && *au.ChannelLayout != "" {
			parts = append(parts, *au.ChannelLayout)
		} else if au.Channels != nil && *au.Channels != 0 {
			parts = append(parts, strconv.Itoa(*au.Channels)+" ch")
		}
		if au.Default {
			parts = append(parts, "Default")
		}
		disp := strings.Join(parts, " - ")
		if disp == "" {
			disp = "Audio"
		}
		m := map[string]any{
			"Type": "Audio", "Index": index, "IsDefault": au.Default, "IsForced": false,
			"IsExternal": false, "DisplayTitle": disp,
		}
		if acodec != "" {
			m["Codec"] = acodec
		}
		if au.Language != nil && *au.Language != "" {
			m["Language"] = *au.Language
		}
		if au.Profile != nil && *au.Profile != "" {
			m["Profile"] = *au.Profile
		}
		if au.Channels != nil && *au.Channels != 0 {
			m["Channels"] = *au.Channels
		}
		if au.ChannelLayout != nil && *au.ChannelLayout != "" {
			m["ChannelLayout"] = *au.ChannelLayout
		}
		streams = append(streams, jfWithRequiredFlags(m))
		index++
	}
	// Embedded subtitles.
	for _, su := range parseSubtitleStreams(f.SubtitleStreams) {
		scodec := strings.ToLower(su.Codec)
		lang := jfLanguageDisplay(su.Language)
		parts := []string{}
		if lang != "" {
			parts = append(parts, lang)
		} else {
			parts = append(parts, "Und")
		}
		if su.Default {
			parts = append(parts, "Default")
		}
		if su.Forced {
			parts = append(parts, "Forced")
		}
		if scodec != "" {
			parts = append(parts, strings.ToUpper(scodec))
		}
		m := map[string]any{
			"Type": "Subtitle", "Index": index, "IsDefault": su.Default, "IsForced": su.Forced,
			"IsExternal": false, "DisplayTitle": strings.Join(parts, " - "),
		}
		if scodec != "" {
			m["Codec"] = scodec
		}
		if su.Language != nil && *su.Language != "" {
			m["Language"] = *su.Language
		}
		streams = append(streams, jfWithRequiredFlags(m))
		index++
	}
	return streams
}

func jfVersionName(f *fileRecord) string {
	parts := []string{}
	if f.Resolution != nil && *f.Resolution != "" {
		parts = append(parts, *f.Resolution)
	}
	if f.VideoCodec != nil && *f.VideoCodec != "" {
		parts = append(parts, strings.ToUpper(*f.VideoCodec))
	}
	if f.HDR != nil && *f.HDR != "" {
		parts = append(parts, *f.HDR)
	}
	if len(parts) > 0 {
		return strings.Join(parts, " ")
	}
	base := filepath.Base(f.FilePath)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

func jfIsStrm(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), ".strm")
}

func jfIsDisc(f *fileRecord) bool {
	c := strings.ToLower(derefStr(f.Container))
	return c == "bluray" || c == "dvd" || c == "iso"
}

func jfMediaSourceDTO(f *fileRecord, resolveStrm bool, supportsTranscoding bool) map[string]any {
	streams := jfMediaStreamsDTO(f)
	defaultAudio := -1
	for _, raw := range streams {
		m, _ := raw.(map[string]any)
		if t, _ := m["Type"].(string); t == "Audio" {
			idx, _ := m["Index"].(int)
			if def, _ := m["IsDefault"].(bool); def {
				defaultAudio = idx
				break
			}
			if defaultAudio < 0 {
				defaultAudio = idx
			}
		}
	}
	isStrm := jfIsStrm(f.FilePath)
	source := map[string]any{
		"Protocol": "File", "Id": jfGUID(jfKindMediaSource, f.ID, 0, 0), "Path": f.FilePath,
		"Type": "Default", "Name": jfVersionName(f), "IsRemote": false,
		"ReadAtNativeFramerate": false, "IgnoreDts": false, "IgnoreIndex": false, "GenPtsInput": false,
		"SupportsTranscoding": supportsTranscoding, "SupportsDirectStream": true, "SupportsDirectPlay": true,
		"IsInfiniteStream": false, "UseMostCompatibleTranscodingProfile": false,
		"RequiresOpening": false, "RequiresClosing": false, "RequiresLooping": false,
		"SupportsProbing": false, "VideoType": "VideoFile", "MediaStreams": streams,
		"MediaAttachments": []any{}, "Formats": []any{}, "RequiredHttpHeaders": map[string]any{},
		"TranscodingSubProtocol": "http", "HasSegments": false,
	}
	if f.SizeBytes != 0 {
		source["Size"] = f.SizeBytes
	}
	if f.DurationSeconds != nil && *f.DurationSeconds != 0 {
		source["RunTimeTicks"] = int64(*f.DurationSeconds) * jfTicksPerSecond
	}
	if f.Container != nil && *f.Container != "" && !isStrm {
		source["Container"] = *f.Container
	}
	if br := jfProtocolBitrate(f); br != nil {
		source["Bitrate"] = *br
	}
	if defaultAudio >= 0 {
		source["DefaultAudioStreamIndex"] = defaultAudio
	}
	if isStrm {
		source["Protocol"] = "Http"
		source["IsRemote"] = true
		if resolveStrm {
			link, ok := parseStrmFile(f.FilePath)
			if !ok {
				return nil
			}
			if link.remote != "" {
				source["Path"] = link.remote
				clean := strings.Split(link.remote, "?")[0]
				ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(clean)), ".")
				if ext != "" {
					source["Container"] = ext
				}
			} else if link.local != "" {
				info, err := os.Stat(link.local)
				if err != nil || info.IsDir() {
					return nil
				}
				source["Size"] = info.Size()
				source["Protocol"] = "File"
				source["IsRemote"] = false
				cont := derefStr(f.Container)
				if cont == "" || strings.EqualFold(cont, "strm") {
					cont = strings.TrimPrefix(strings.ToLower(filepath.Ext(link.local)), ".")
				}
				source["Container"] = cont
			} else {
				return nil
			}
		}
	} else if f.ShareToken != "" {
		source["Protocol"] = "Http"
		source["IsRemote"] = true
		source["Path"] = "/api/v1/playback/share/" + f.ShareToken
	} else if f.FileMtimeNS != nil {
		sum := md5.Sum([]byte(strconv.FormatInt(*f.FileMtimeNS, 10)))
		source["ETag"] = hex.EncodeToString(sum[:])
	}
	if jfRecordIsDisc(f) && !strings.EqualFold(derefStr(f.Container), "iso") && (resolveStrm || f.DiscPlaylist != nil) {
		if !jfApplyDiscSource(source, f, true) {
			if resolveStrm {
				return nil
			}
		}
	}
	return source
}

// --- DTO builders ---

func jfCommon(serverID, guid, name, itemType, mediaType string) map[string]any {
	return map[string]any{
		"Name": name, "ServerId": serverID, "Id": guid, "Type": itemType, "MediaType": mediaType,
	}
}

func jfApplyLeafMediaFields(dto map[string]any, files []fileRecord, opts jfDtoOptions) {
	if opts.has("CanDownload") {
		dto["CanDownload"] = len(files) > 0 && !jfIsDisc(&files[0])
	}
	if opts.has("CanDelete") {
		dto["CanDelete"] = false
	}
	dto["LocationType"] = "FileSystem"
	dto["VideoType"] = "VideoFile"
	if len(files) > 0 {
		f := &files[0]
		if f.Container != nil && *f.Container != "" && !jfIsStrm(f.FilePath) {
			dto["Container"] = *f.Container
		}
		if jfIsDisc(f) && !strings.EqualFold(derefStr(f.Container), "iso") {
			// With a disc-playlist ledger entry, advertise m2ts only for a single
			// clip and omit Container for multi-clip discs; legacy rows without a
			// ledger stay as their stored container until playback reads the disc.
			if disc := jfDiscSourceFor(f, false); disc != nil {
				if len(disc.Clips) == 1 {
					dto["Container"] = "m2ts"
				} else {
					delete(dto, "Container")
				}
			}
		}
		if w, h, ok := jfResolutionWH(derefStr(f.Resolution)); ok {
			if opts.has("Width") {
				dto["Width"] = w
			}
			if opts.has("Height") {
				dto["Height"] = h
			}
			if opts.has("IsHD") && h >= 720 {
				dto["IsHD"] = true
			}
		}
	}
}

func jfApplyChapters(dto map[string]any, b *jfBundle, files []fileRecord, opts jfDtoOptions) {
	if !opts.has("Chapters") || len(files) == 0 {
		return
	}
	f := &files[0]
	dto["Chapters"] = jfEffectiveChapters(f.ChaptersRaw, f.DurationSeconds, b.li.chapterImages)
}

func jfApplyTrickplay(a *App, dto map[string]any, files []fileRecord, opts jfDtoOptions) {
	if !opts.has("Trickplay") {
		return
	}
	if a == nil {
		dto["Trickplay"] = map[string]any{}
		return
	}
	dto["Trickplay"] = jfTrickplayManifest(a, files)
}

func jfApplyMediaSources(dto map[string]any, files []fileRecord, opts jfDtoOptions) {
	if !opts.has("MediaSources") && !opts.has("MediaStreams") {
		return
	}
	sources := make([]any, 0, len(files))
	for i := range files {
		if s := jfMediaSourceDTO(&files[i], false, false); s != nil {
			sources = append(sources, s)
		}
	}
	if opts.has("MediaSources") {
		dto["MediaSources"] = sources
	}
	if opts.has("MediaStreams") && len(sources) > 0 {
		if first, ok := sources[0].(map[string]any); ok {
			dto["MediaStreams"] = first["MediaStreams"]
		}
	}
}

func jfFilesForUnit(li *loadedItem, season, episode int) []fileRecord {
	out := make([]fileRecord, 0)
	for i := range li.files {
		if li.files[i].SeasonNumber == season && li.files[i].EpisodeNumber == episode {
			out = append(out, li.files[i])
		}
	}
	return out
}

func jfMovieDTO(serverID string, b *jfBundle, opts jfDtoOptions) map[string]any {
	li := b.li
	guid := jfGUID(jfKindItem, li.view.MediaItemID, 0, 0)
	dto := jfCommon(serverID, guid, li.view.Title, jfItemTypeOf(li.view.Kind), "Video")
	dto["IsFolder"] = false
	files := jfFilesForUnit(li, 0, 0)
	jfApplyLeafMediaFields(dto, files, opts)
	if li.view.Year != nil && *li.view.Year != 0 {
		dto["ProductionYear"] = *li.view.Year
	}
	if rt := jfUnitRuntimeMS(b, 0, 0); rt > 0 {
		dto["RunTimeTicks"] = rt * jfTicksPerMS
	}
	if li.originalTitle != "" && opts.has("OriginalTitle") {
		dto["OriginalTitle"] = li.originalTitle
	}
	jfApplyMetadataFields(dto, li, opts)
	jfApplyProviderIDs(dto, li, opts)
	jfApplyItemImages(dto, li, opts)
	if opts.has("ParentId") && li.view.LibraryID != 0 {
		dto["ParentId"] = jfGUID(jfKindLibrary, li.view.LibraryID, 0, 0)
	}
	if opts.has("Path") && len(files) > 0 {
		dto["Path"] = files[0].FilePath
	}
	if opts.has("DateCreated") && len(files) > 0 {
		minCreated := ""
		for i := range files {
			c := files[i].CreatedAtRaw
			if c != "" && (minCreated == "" || c < minCreated) {
				minCreated = c
			}
		}
		if minCreated != "" {
			dto["DateCreated"] = jfTimestampFromDB(minCreated)
		}
	}
	jfApplyMediaSources(dto, files, opts)
	jfApplyChapters(dto, b, files, opts)
	jfApplyTrickplay(b.a, dto, files, opts)
	jfApplyPeople(dto, b, opts)
	if opts.enableUserData {
		dto["UserData"] = jfLeafUserData(b, 0, 0, guid)
	}
	return dto
}

func jfSeriesDTO(serverID string, b *jfBundle, opts jfDtoOptions) map[string]any {
	li := b.li
	guid := jfGUID(jfKindItem, li.view.MediaItemID, 0, 0)
	dto := jfCommon(serverID, guid, li.view.Title, "Series", "Unknown")
	dto["IsFolder"] = true
	if opts.has("CanDownload") {
		dto["CanDownload"] = false
	}
	if opts.has("CanDelete") {
		dto["CanDelete"] = false
	}
	dto["LocationType"] = "FileSystem"
	if li.view.Year != nil && *li.view.Year != 0 {
		dto["ProductionYear"] = *li.view.Year
	}
	if li.status != nil {
		status := strings.ToLower(strings.TrimSpace(*li.status))
		if status != "" {
			if status == "ended" || status == "canceled" {
				dto["Status"] = "Ended"
			} else {
				dto["Status"] = "Continuing"
			}
		}
	}
	if li.hasMetadata && li.metadata.RuntimeMinutes != nil && *li.metadata.RuntimeMinutes != 0 {
		dto["RunTimeTicks"] = int64(*li.metadata.RuntimeMinutes) * 60000 * jfTicksPerMS
	}
	if li.originalTitle != "" && opts.has("OriginalTitle") {
		dto["OriginalTitle"] = li.originalTitle
	}
	jfApplyMetadataFields(dto, li, opts)
	jfApplyProviderIDs(dto, li, opts)
	jfApplyItemImages(dto, li, opts)
	if opts.has("ParentId") && li.view.LibraryID != 0 {
		dto["ParentId"] = jfGUID(jfKindLibrary, li.view.LibraryID, 0, 0)
	}
	if opts.has("ChildCount") {
		seasons := map[int]bool{}
		for _, u := range jfUnits(li) {
			seasons[u[0]] = true
		}
		dto["ChildCount"] = len(seasons)
	}
	if opts.has("RecursiveItemCount") {
		dto["RecursiveItemCount"] = len(jfUnits(li))
	}
	jfApplyPeople(dto, b, opts)
	if opts.enableUserData {
		dto["UserData"] = jfFolderUserData(b, guid, nil)
	}
	return dto
}

func jfApplyParentLogo(dto map[string]any, li *loadedItem) {
	if logo := jfLogoTag(li); logo != "" {
		dto["ParentLogoItemId"] = jfGUID(jfKindItem, li.view.MediaItemID, 0, 0)
		dto["ParentLogoImageTag"] = logo
	}
}

func jfSeasonDTO(serverID string, b *jfBundle, season int, opts jfDtoOptions) map[string]any {
	li := b.li
	guid := jfGUID(jfKindSeason, li.view.MediaItemID, season, 0)
	row, hasRow := b.seasons[season]
	name := row.Name
	if name == "" {
		if season == 0 {
			name = "Specials"
		} else {
			name = "Season " + strconv.Itoa(season)
		}
	}
	dto := jfCommon(serverID, guid, name, "Season", "Unknown")
	dto["IsFolder"] = true
	if opts.has("CanDownload") {
		dto["CanDownload"] = false
	}
	if opts.has("CanDelete") {
		dto["CanDelete"] = false
	}
	dto["LocationType"] = "FileSystem"
	dto["IndexNumber"] = season
	dto["SeriesId"] = jfGUID(jfKindItem, li.view.MediaItemID, 0, 0)
	dto["SeriesName"] = li.view.Title
	seasonUnits := 0
	for _, u := range jfUnits(li) {
		if u[0] == season {
			seasonUnits++
		}
	}
	dto["ChildCount"] = seasonUnits
	if opts.has("RecursiveItemCount") {
		dto["RecursiveItemCount"] = seasonUnits
	}
	if opts.has("ParentId") {
		dto["ParentId"] = jfGUID(jfKindItem, li.view.MediaItemID, 0, 0)
	}
	if hasRow && row.AirDate != "" {
		d := apiDate(row.AirDate)
		dto["PremiereDate"] = jfDateZ(d)
		if len(d) >= 4 {
			if y, err := strconv.Atoi(d[:4]); err == nil {
				dto["ProductionYear"] = y
			}
		}
	}
	if opts.enableImages {
		tags := map[string]any{}
		var posterFile *string
		if hasRow && row.PosterFile != "" {
			p := row.PosterFile
			posterFile = &p
		}
		seasonPoster := jfAssetTag(posterFile, row.UpdatedAt)
		if seasonPoster == "" && hasRow {
			seasonPoster = jfTmdbTag(row.PosterPath)
		}
		if seasonPoster != "" {
			tags["Primary"] = seasonPoster
		}
		dto["ImageTags"] = tags
		dto["BackdropImageTags"] = []any{}
		if sp := jfPosterTag(li); sp != "" {
			dto["SeriesPrimaryImageTag"] = sp
		}
		if sb := jfBackdropTag(li); sb != "" {
			dto["ParentBackdropItemId"] = jfGUID(jfKindItem, li.view.MediaItemID, 0, 0)
			dto["ParentBackdropImageTags"] = []string{sb}
		}
		jfApplyParentLogo(dto, li)
	}
	if opts.enableUserData {
		s := season
		dto["UserData"] = jfFolderUserData(b, guid, &s)
	}
	return dto
}

func jfEpisodeDTO(serverID string, b *jfBundle, season, episode int, opts jfDtoOptions) map[string]any {
	li := b.li
	guid := jfGUID(jfKindEpisode, li.view.MediaItemID, season, episode)
	row, hasRow := b.episodes[[2]int{season, episode}]
	name := row.Name
	if name == "" {
		name = "Episode " + strconv.Itoa(episode)
	}
	dto := jfCommon(serverID, guid, name, "Episode", "Video")
	dto["IsFolder"] = false
	files := jfFilesForUnit(li, season, episode)
	jfApplyLeafMediaFields(dto, files, opts)
	dto["IndexNumber"] = episode
	dto["ParentIndexNumber"] = season
	dto["SeriesId"] = jfGUID(jfKindItem, li.view.MediaItemID, 0, 0)
	dto["SeasonId"] = jfGUID(jfKindSeason, li.view.MediaItemID, season, 0)
	dto["SeriesName"] = li.view.Title
	if opts.has("ParentId") {
		dto["ParentId"] = jfGUID(jfKindSeason, li.view.MediaItemID, season, 0)
	}
	seasonRow, hasSeasonRow := b.seasons[season]
	seasonName := seasonRow.Name
	if seasonName == "" {
		if season == 0 {
			seasonName = "Specials"
		} else {
			seasonName = "Season " + strconv.Itoa(season)
		}
	}
	dto["SeasonName"] = seasonName
	if hasRow && row.AirDate != "" {
		d := apiDate(row.AirDate)
		dto["PremiereDate"] = jfDateZ(d)
		if len(d) >= 4 {
			if y, err := strconv.Atoi(d[:4]); err == nil {
				dto["ProductionYear"] = y
			}
		}
	}
	if rt := jfUnitRuntimeMS(b, season, episode); rt > 0 {
		dto["RunTimeTicks"] = rt * jfTicksPerMS
	}
	if opts.has("Overview") && hasRow && row.Overview != "" {
		dto["Overview"] = row.Overview
	}
	if hasRow && row.VoteAverage != nil && *row.VoteAverage > 0 {
		dto["CommunityRating"] = apiFloat(math.Round(*row.VoteAverage*10) / 10)
	}
	if opts.enableImages {
		tags := map[string]any{}
		var still *string
		if hasRow && row.StillFile != "" {
			s := row.StillFile
			still = &s
		}
		tag := jfAssetTag(still, row.UpdatedAt)
		if tag == "" && hasRow {
			tag = jfTmdbTag(row.StillPath)
		}
		if tag != "" {
			tags["Primary"] = tag
		}
		dto["ImageTags"] = tags
		dto["BackdropImageTags"] = []any{}
		var seasonPosterFile *string
		if hasSeasonRow && seasonRow.PosterFile != "" {
			p := seasonRow.PosterFile
			seasonPosterFile = &p
		}
		seasonPoster := jfAssetTag(seasonPosterFile, seasonRow.UpdatedAt)
		if seasonPoster == "" && hasSeasonRow {
			seasonPoster = jfTmdbTag(seasonRow.PosterPath)
		}
		seriesPoster := jfPosterTag(li)
		if seasonPoster != "" {
			dto["ParentPrimaryImageItemId"] = jfGUID(jfKindSeason, li.view.MediaItemID, season, 0)
			dto["ParentPrimaryImageTag"] = seasonPoster
		} else if seriesPoster != "" {
			dto["ParentPrimaryImageItemId"] = jfGUID(jfKindItem, li.view.MediaItemID, 0, 0)
			dto["ParentPrimaryImageTag"] = seriesPoster
		}
		if seriesPoster != "" {
			dto["SeriesPrimaryImageTag"] = seriesPoster
		}
		if sb := jfBackdropTag(li); sb != "" {
			dto["ParentBackdropItemId"] = jfGUID(jfKindItem, li.view.MediaItemID, 0, 0)
			dto["ParentBackdropImageTags"] = []string{sb}
		}
		jfApplyParentLogo(dto, li)
	}
	if opts.has("Path") && len(files) > 0 {
		dto["Path"] = files[0].FilePath
	}
	if opts.has("DateCreated") && len(files) > 0 {
		minCreated := ""
		for i := range files {
			c := files[i].CreatedAtRaw
			if c != "" && (minCreated == "" || c < minCreated) {
				minCreated = c
			}
		}
		if minCreated != "" {
			dto["DateCreated"] = jfTimestampFromDB(minCreated)
		}
	}
	jfApplyMediaSources(dto, files, opts)
	jfApplyChapters(dto, b, files, opts)
	jfApplyTrickplay(b.a, dto, files, opts)
	jfApplyPeople(dto, b, opts)
	if opts.enableUserData {
		dto["UserData"] = jfLeafUserData(b, season, episode, guid)
	}
	return dto
}

func jfLibraryViewDTO(lib jfLibrary, serverID, coverTag string) map[string]any {
	guid := jfGUID(jfKindLibrary, lib.ID, 0, 0)
	recursive := lib.StatsEpisodeCount
	if jfIsLeafKind(lib.Kind) {
		recursive = lib.StatsItemCount
	}
	tags := map[string]any{}
	if coverTag != "" {
		tags["Primary"] = coverTag
	}
	return map[string]any{
		"Name": lib.Name, "ServerId": serverID, "Id": guid, "Type": "CollectionFolder",
		"MediaType": "Unknown", "IsFolder": true, "CollectionType": lib.Collection,
		"ImageTags": tags, "BackdropImageTags": []any{}, "ParentId": jfRootGUID(),
		"ChildCount": lib.StatsItemCount, "RecursiveItemCount": recursive,
		"UserData": map[string]any{
			"PlaybackPositionTicks": 0, "PlayCount": 0, "IsFavorite": false, "Played": false,
			"Key": guid, "ItemId": guid,
		},
	}
}

func jfCollectionsViewDTO(serverID string) map[string]any {
	guid := jfCollectionsGUID()
	return map[string]any{
		"Name": "合集", "ServerId": serverID, "Id": guid, "Type": "CollectionFolder",
		"MediaType": "Unknown", "IsFolder": true, "CollectionType": "boxsets",
		"ImageTags": map[string]any{}, "BackdropImageTags": []any{}, "ParentId": jfRootGUID(),
		"UserData": map[string]any{
			"PlaybackPositionTicks": 0, "PlayCount": 0, "IsFavorite": false, "Played": false,
			"Key": guid, "ItemId": guid,
		},
	}
}
