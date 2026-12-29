package httpapi

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func (a *App) registerLibraryRoutes(r chi.Router) {
	r.Get("/api/v1/libraries/{library_id}", a.handleLibraryGet)
	r.Get("/api/v1/libraries/{library_id}/items", a.handleLibraryItems)
	r.Get("/api/v1/libraries/{library_id}/items/{media_item_id}", a.handleLibraryItemDetail)
	r.Get("/api/v1/libraries/{library_id}/items/{media_item_id}/episodes", a.handleLibraryEpisodes)
	r.Get("/api/v1/libraries/{library_id}/facets", a.handleLibraryFacets)
	r.Get("/api/v1/libraries/{library_id}/item-index", a.handleLibraryItemIndex)
	r.Get("/api/v1/libraries/{library_id}/item-ids", a.handleLibraryItemIDs)
	r.Get("/api/v1/search/library", a.handleSearchLibrary)
}

func (a *App) visibleOrNotFound(w http.ResponseWriter, r *http.Request, locale string, p *auth.Principal, libID int64) bool {
	visible, err := a.Library.VisibleIDs(r.Context(), p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return false
	}
	if !visible[libID] {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": libID}))
		return false
	}
	return true
}

func (a *App) handleLibraryGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": chi.URLParam(r, "library_id")}))
		return
	}
	view, err := a.Library.Get(ctx, p, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if view == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": libID}))
		return
	}
	writeOK(w, view, "success")
}

type inventorySummary struct {
	SeasonCount       int  `json:"season_count"`
	EpisodeCount      int  `json:"episode_count"`
	SeasonNumber      int  `json:"season_number"`
	TotalEpisodeCount int  `json:"total_episode_count"`
	AllSeasonsOwned   bool `json:"all_seasons_owned"`
	AllEpisodesOwned  bool `json:"all_episodes_owned"`
}

type itemView struct {
	MediaItemID         int64             `json:"media_item_id"`
	Kind                string            `json:"kind"`
	LibraryID           int64             `json:"library_id"`
	Source              string            `json:"source"`
	TMDBID              *int64            `json:"tmdb_id"`
	Title               string            `json:"title"`
	Year                *int              `json:"year"`
	PosterURL           *string           `json:"poster_url"`
	ThumbURL            *string           `json:"thumb_url"`
	BackdropURL         *string           `json:"backdrop_url"`
	PrimaryAspect       float64           `json:"primary_aspect"`
	ReleaseDate         *string           `json:"release_date"`
	Rating              *apiFloat         `json:"rating"`
	PosterBlur          any               `json:"poster_blur"`
	PrimaryFileID       *int64            `json:"primary_file_id"`
	FileCount           int               `json:"file_count"`
	TotalSizeBytes      int64             `json:"total_size_bytes"`
	Seasons             []int             `json:"seasons"`
	EpisodeCount        int               `json:"episode_count"`
	Resolutions         []string          `json:"resolutions"`
	MissingCount        int               `json:"missing_count"`
	AirStatus           *string           `json:"air_status"`
	MissingEpisodeCount int               `json:"missing_episode_count"`
	AddedAt             string            `json:"added_at"`
	IsFavorite          bool              `json:"is_favorite"`
	RecentAddition      any               `json:"recent_addition"`
	InventorySummary    *inventorySummary `json:"inventory_summary"`
	ProbePendingCount   int               `json:"probe_pending_count"`
	DynamicRange        any               `json:"dynamic_range"`
	HasAtmos            any               `json:"has_atmos"`
	HasChineseSubtitle  any               `json:"has_chinese_subtitle"`
	ProgressPercent     any               `json:"progress_percent"`
	UnplayedCount       any               `json:"unplayed_count"`
}

type favoriteItemView struct {
	itemView
	FavoriteSeasonNumber  *int `json:"favorite_season_number"`
	FavoriteEpisodeNumber *int `json:"favorite_episode_number"`
}

type loadedItem struct {
	view              itemView
	originalTitle     string
	englishTitle      *string
	imdbID            *string
	doubanID          *string
	metadata          metaRecord
	files             []fileRecord
	itemCreatedAt     string
	status            *string
	posterPath        string
	logoURL           *string
	chapterImages     bool
	hasMetadata       bool
	metadataUpdatedAt string
	posterFile        *string
	backdropFile      *string
	logoFile          *string
	backdropPath      *string
	logoPath          *string
	posterWidth       *int
	posterHeight      *int
	contentRating     *string
	tagline           *string
}

type metaRecord struct {
	Overview        *string
	RuntimeMinutes  *int
	ReleaseDate     *string
	GenresRaw       string
	GenreIDsRaw     string
	OriginalLang    *string
	OriginCountries []string
	Studios         []string
	Directors       []string
	CastRaw         string
	VoteAverage     *float64
	ContentRating   *string
	Tagline         *string
	SeriesKey       *string
	SeriesName      *string
	NFOName         string
	ScrapedAt       *string
}

type fileRecord struct {
	ID               int64
	FilePath         string
	ShareToken       string
	SizeBytes        int64
	Container        *string
	Resolution       *string
	VideoCodec       *string
	HDR              *string
	BitDepth         *int
	DurationSeconds  *int
	BitRate          *int
	FrameRate        *float64
	ColorSpace       *string
	MediaSource      *string
	MediaSourceMan   bool
	ReleaseGroup     *string
	Source           *string
	SeasonNumber     int
	EpisodeNumber    int
	Missing          bool
	State            string
	PurgeAfter       *string
	TrashNote        *string
	Origin           json.RawMessage
	KeptAt           *string
	AudioStreamsRaw  string
	AudioValid       bool
	SubtitleStreams  string
	SubtitleValid    bool
	ChaptersRaw      *string
	ChapterImagesRaw *string
	ExternalSubsRaw  string
	FileMtimeNS      *int64
	AddedAt          string
	CreatedAtRaw     string
	LocalBytes       bool
	DiscPlaylist     *string
}

func nullStr(ns sql.NullString) *string {
	if ns.Valid {
		v := ns.String
		return &v
	}
	return nil
}

func nullInt64Ptr(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

func nullInt(ni sql.NullInt64) *int {
	if ni.Valid {
		v := int(ni.Int64)
		return &v
	}
	return nil
}

// apiFloat marshals like Python's json encoder: integral floats keep a ".0"
// tail (5.0, not 5). The reference API exposes rating as a Python float.
type apiFloat float64

func (f apiFloat) MarshalJSON() ([]byte, error) {
	s := strconv.FormatFloat(float64(f), 'f', -1, 64)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}
	return []byte(s), nil
}

func nullAPIFloat(v *float64) *apiFloat {
	if v == nil {
		return nil
	}
	out := apiFloat(*v)
	return &out
}

func nullFloat(nf sql.NullFloat64) *float64 {
	if nf.Valid {
		v := nf.Float64
		return &v
	}
	return nil
}

func (a *App) assetURL(rel sql.NullString) *string {
	if !rel.Valid || strings.TrimSpace(rel.String) == "" {
		return nil
	}
	version := int64(0)
	if info, err := os.Stat(filepath.Join(a.Cfg.MetadataDir, "images", rel.String)); err == nil {
		version = info.ModTime().Unix()
	}
	u := "/images/assets/" + rel.String + "?v=" + strconv.FormatInt(version, 10)
	return &u
}

func (a *App) itemAssetURL(rel sql.NullString, path string) *string {
	if u := a.assetURL(rel); u != nil {
		return u
	}
	return tmdbImageURL(path)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanFileRecord(scanner rowScanner, f *fileRecord, extra ...any) error {
	var container, resolution, videoCodec, hdr, colorSpace, mediaSource, releaseGroup, source sql.NullString
	var bitDepth, dur, bitRate sql.NullInt64
	var frameRate sql.NullFloat64
	var mediaMan, local int64
	var missingSince, purgeAfter, origin, keptAt, audio, subtitles, chapters, chapterImages, externalSubs sql.NullString
	var state, created string
	var disc, trashContext sql.NullString
	var mtimeNS sql.NullInt64
	dest := make([]any, 0, len(extra)+33)
	dest = append(dest, extra...)
	dest = append(dest, &f.ID, &f.FilePath, &f.SizeBytes, &container, &resolution, &videoCodec, &hdr,
		&bitDepth, &dur, &bitRate, &frameRate, &colorSpace, &mediaSource, &mediaMan, &releaseGroup,
		&source, &f.SeasonNumber, &f.EpisodeNumber, &state, &missingSince, &purgeAfter, &origin,
		&keptAt, &audio, &subtitles, &chapters, &chapterImages, &externalSubs, &mtimeNS, &created, &local, &disc, &trashContext)
	if err := scanner.Scan(dest...); err != nil {
		return err
	}
	f.Container = nullStr(container)
	f.Resolution = nullStr(resolution)
	f.VideoCodec = nullStr(videoCodec)
	f.HDR = nullStr(hdr)
	f.BitDepth = nullInt(bitDepth)
	f.DurationSeconds = nullInt(dur)
	f.BitRate = nullInt(bitRate)
	f.FrameRate = nullFloat(frameRate)
	f.ColorSpace = nullStr(colorSpace)
	f.MediaSource = nullStr(mediaSource)
	f.MediaSourceMan = mediaMan != 0
	f.ReleaseGroup = nullStr(releaseGroup)
	f.Source = nullStr(source)
	f.State = state
	f.Missing = state == "missing"
	f.TrashNote = library.TrashNoteForFile(state, trashContext)
	f.PurgeAfter = nullStr(purgeAfter)
	if origin.Valid && strings.TrimSpace(origin.String) != "" && origin.String != "null" {
		f.Origin = json.RawMessage(origin.String)
	}
	f.KeptAt = nullStr(keptAt)
	f.AudioValid = audio.Valid
	if audio.Valid {
		f.AudioStreamsRaw = audio.String
	} else {
		f.AudioStreamsRaw = ""
	}
	f.SubtitleValid = subtitles.Valid
	if subtitles.Valid {
		f.SubtitleStreams = subtitles.String
	} else {
		f.SubtitleStreams = ""
	}
	f.ChaptersRaw = nullStr(chapters)
	f.ChapterImagesRaw = nullStr(chapterImages)
	if externalSubs.Valid {
		f.ExternalSubsRaw = externalSubs.String
	}
	f.FileMtimeNS = nullInt64Ptr(mtimeNS)
	f.AddedAt = formatAPIRaw(created)
	f.CreatedAtRaw = created
	f.LocalBytes = local != 0
	f.DiscPlaylist = nullStr(disc)
	return nil
}

func (a *App) loadFileRecords(ctx context.Context, libID, itemID int64) ([]fileRecord, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT id, file_path, size_bytes, container, resolution, video_codec, hdr, bit_depth,
       duration_seconds, bit_rate, frame_rate, color_space, media_source, media_source_manual,
       release_group, source, season_number, episode_number, state, missing_since,
       purge_after, origin, kept_at, audio_streams, subtitle_streams, chapters, chapter_images,
       external_subtitles, file_mtime_ns, created_at, local_bytes, disc_playlist, trash_context
FROM library_file
WHERE library_id = ? AND media_item_id = ? AND ignored_at IS NULL
ORDER BY id`, libID, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []fileRecord
	for rows.Next() {
		var f fileRecord
		if err := scanFileRecord(rows, &f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
func parseStringArray(raw string) []string {
	out := []string{}
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return out
	}
	var arr []any
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		var arr2 []string
		if json.Unmarshal([]byte(raw), &arr2) == nil {
			return arr2
		}
		return out
	}
	for _, v := range arr {
		switch x := v.(type) {
		case string:
			out = append(out, x)
		case map[string]any:
			if name, ok := x["name"].(string); ok {
				out = append(out, name)
			}
		}
	}
	return out
}

func (a *App) libraryItemIDs(ctx context.Context, libID int64, identity string) ([]int64, error) {
	identityCond := "unidentified_code IS NULL"
	if identity == wallIdentityProvisional {
		identityCond = "unidentified_code IS NOT NULL"
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT media_item_id FROM library_file
WHERE library_id = ? AND media_item_id IS NOT NULL AND ignored_at IS NULL AND state != 'trashed'
  AND `+identityCond+`
ORDER BY 1`, libID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

type titleSortRow struct {
	ID      int64
	Title   string
	SortKey string
}

// titleSortInitial mirrors Python's sort_key.title_initial: A-Z from the
// leading pinyin letter, everything else folded into "#".
func titleSortInitial(sortKey string) string {
	cleaned := strings.TrimSpace(sortKey)
	if cleaned == "" {
		return "#"
	}
	r, _ := utf8.DecodeRuneInString(cleaned)
	head := strings.ToUpper(string(r))
	if head >= "A" && head <= "Z" {
		return head
	}
	return "#"
}

func titleInitialRank(initial string) int {
	if initial == "#" {
		return 26
	}
	if len(initial) == 1 && initial[0] >= 'A' && initial[0] <= 'Z' {
		return int(initial[0] - 'A')
	}
	return 26
}

func compareTitleSortRows(a, b titleSortRow) int {
	ai, bi := titleInitialRank(titleSortInitial(a.SortKey)), titleInitialRank(titleSortInitial(b.SortKey))
	if ai != bi {
		if ai < bi {
			return -1
		}
		return 1
	}
	if a.SortKey != b.SortKey {
		if a.SortKey < b.SortKey {
			return -1
		}
		return 1
	}
	if a.ID < b.ID {
		return -1
	}
	if a.ID > b.ID {
		return 1
	}
	return 0
}

func sortTitleRows(rows []titleSortRow, order string) {
	asc := order != "desc"
	sort.Slice(rows, func(i, j int) bool {
		cmp := compareTitleSortRows(rows[i], rows[j])
		if asc {
			return cmp < 0
		}
		return cmp > 0
	})
}

func (a *App) libraryTitleSortRows(ctx context.Context, libID int64, identity string) ([]titleSortRow, error) {
	identityCond := "lf.unidentified_code IS NULL"
	if identity == wallIdentityProvisional {
		identityCond = "lf.unidentified_code IS NOT NULL"
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT mi.id, trim(mi.title), COALESCE(c.payload, '')
FROM library_file lf
JOIN media_item mi ON mi.id = lf.media_item_id
LEFT JOIN cache_entry c ON c.namespace = 'pinyin.sort' AND c.cache_key = trim(mi.title)
WHERE lf.library_id = ? AND lf.media_item_id IS NOT NULL
  AND lf.ignored_at IS NULL AND lf.state != 'trashed' AND `+identityCond+`
ORDER BY mi.id`, libID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []titleSortRow
	for rows.Next() {
		var r titleSortRow
		if err := rows.Scan(&r.ID, &r.Title, &r.SortKey); err != nil {
			return nil, err
		}
		if r.SortKey == "" {
			r.SortKey = pinyinSortKey(r.Title)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type titleSortCacheKey struct {
	libID    int64
	identity string
}

type titleSortCacheEntry struct {
	rows    []titleSortRow
	expires time.Time
}

func (a *App) sortedTitleRows(ctx context.Context, libID int64, order, identity string) ([]titleSortRow, error) {
	now := time.Now()
	key := titleSortCacheKey{libID: libID, identity: identity}
	a.titleSortMu.Lock()
	if entry, ok := a.titleSortCache[key]; ok && now.Before(entry.expires) {
		rows := entry.rows
		a.titleSortMu.Unlock()
		if order == "desc" {
			out := make([]titleSortRow, len(rows))
			for i := range rows {
				out[i] = rows[len(rows)-1-i]
			}
			return out, nil
		}
		return rows, nil
	}
	a.titleSortMu.Unlock()
	rows, err := a.libraryTitleSortRows(ctx, libID, identity)
	if err != nil {
		return nil, err
	}
	sortTitleRows(rows, "asc")
	a.titleSortMu.Lock()
	if a.titleSortCache == nil {
		a.titleSortCache = map[titleSortCacheKey]titleSortCacheEntry{}
	}
	a.titleSortCache[key] = titleSortCacheEntry{rows: rows, expires: time.Now().Add(10 * time.Second)}
	a.titleSortMu.Unlock()
	if order == "desc" {
		out := make([]titleSortRow, len(rows))
		for i := range rows {
			out[i] = rows[len(rows)-1-i]
		}
		return out, nil
	}
	return rows, nil
}

func libraryFiltersEmpty(f libraryFilters) bool {
	return len(f.genres) == 0 && len(f.countries) == 0 && len(f.decades) == 0 &&
		f.watch == "" && f.ratingGTE == nil && len(f.runtimes) == 0 &&
		len(f.languages) == 0 && len(f.resolution) == 0 && f.hdr == nil
}

func (a *App) scanItemRow(scanner rowScanner, libID int64, li *loadedItem) error {
	var kind, source, title, originalTitle, createdAt string
	var tmdbID, year sql.NullInt64
	var englishTitle, imdbID, doubanID, poster, backdrop, logo, status sql.NullString
	var overview, releaseDate, genres, genreIDs, originalLang, countries, studios sql.NullString
	var runtime sql.NullInt64
	var vote sql.NullFloat64
	var hasMetaInt int64
	var posterFile, thumbFile, backdropFile, logoFile, posterBlur sql.NullString
	var contentRating, tagline, metadataUpdatedAt, seriesKey, scrapedAt sql.NullString
	var directors, castRaw, nfoName, seriesName sql.NullString
	var posterWidth, posterHeight sql.NullInt64
	if err := scanner.Scan(&li.view.MediaItemID, &kind, &source, &tmdbID, &title, &originalTitle, &englishTitle,
		&imdbID, &doubanID, &year, &poster, &backdrop, &logo, &status, &createdAt,
		&overview, &runtime, &releaseDate, &genres, &genreIDs, &originalLang, &countries, &studios, &vote, &hasMetaInt,
		&posterFile, &thumbFile, &backdropFile, &logoFile, &posterBlur,
		&contentRating, &tagline, &posterWidth, &posterHeight, &metadataUpdatedAt,
		&seriesKey, &scrapedAt, &directors, &castRaw, &nfoName, &seriesName); err != nil {
		return err
	}
	li.view.Kind = kind
	li.view.LibraryID = libID
	li.view.Source = source
	li.view.TMDBID = nullInt64Ptr(tmdbID)
	li.view.Title = title
	li.view.Year = nullInt(year)
	li.view.PosterURL = a.itemAssetURL(posterFile, nullStringVal(poster))
	li.view.ThumbURL = a.assetURL(thumbFile)
	li.view.BackdropURL = a.itemAssetURL(backdropFile, nullStringVal(backdrop))
	li.logoURL = a.assetURL(logoFile)
	li.view.ReleaseDate = strPtrOrNil(apiDate(nullStringVal(releaseDate)))
	li.view.Rating = nullAPIFloat(nullFloat(vote))
	if posterBlur.Valid && posterBlur.String != "" {
		li.view.PosterBlur = posterBlur.String
	} else {
		li.view.PosterBlur = nil
	}
	li.view.Seasons = []int{}
	li.view.Resolutions = []string{}
	li.view.AddedAt = formatAPIRaw(createdAt)
	li.view.RecentAddition = nil
	li.view.ProbePendingCount = 0
	li.itemCreatedAt = createdAt
	li.hasMetadata = hasMetaInt != 0
	li.posterPath = nullStringVal(poster)
	li.backdropPath = nullStr(backdrop)
	li.logoPath = nullStr(logo)
	li.posterFile = nullStr(posterFile)
	li.backdropFile = nullStr(backdropFile)
	li.logoFile = nullStr(logoFile)
	li.posterWidth = nullInt(posterWidth)
	li.posterHeight = nullInt(posterHeight)
	li.view.PrimaryAspect = jfPrimaryAspect(li)
	li.metadataUpdatedAt = nullStringVal(metadataUpdatedAt)
	li.contentRating = nullStr(contentRating)
	li.tagline = nullStr(tagline)
	li.originalTitle = originalTitle
	li.englishTitle = nullStr(englishTitle)
	li.imdbID = nullStr(imdbID)
	li.doubanID = nullStr(doubanID)
	li.status = nullStr(status)
	li.metadata = metaRecord{
		Overview:        nullStr(overview),
		RuntimeMinutes:  nullInt(runtime),
		ReleaseDate:     strPtrOrNil(apiDate(nullStringVal(releaseDate))),
		GenresRaw:       nullStringVal(genres),
		GenreIDsRaw:     nullStringVal(genreIDs),
		OriginalLang:    nullStr(originalLang),
		OriginCountries: parseStringArray(nullStringVal(countries)),
		Studios:         parseStringArray(nullStringVal(studios)),
		VoteAverage:     nullFloat(vote),
		CastRaw:         nullStringVal(castRaw),
		Directors:       parseStringArray(nullStringVal(directors)),
		ContentRating:   nullStr(contentRating),
		Tagline:         nullStr(tagline),
		SeriesKey:       nullStr(seriesKey),
		SeriesName:      nullStr(seriesName),
		NFOName:         nullStringVal(nfoName),
		ScrapedAt:       nullStr(scrapedAt),
	}
	if strings.TrimSpace(li.metadata.GenresRaw) == "" {
		li.metadata.GenresRaw = "[]"
	}
	if strings.TrimSpace(li.metadata.CastRaw) == "" {
		li.metadata.CastRaw = "[]"
	}
	return nil
}

func finalizeLoadedItem(li *loadedItem, files []fileRecord, chapterFlag int, isFavorite bool, totalEp int) {
	li.chapterImages = chapterFlag != 0
	li.files = files
	li.view.FileCount = len(files)
	li.view.MissingCount = 0
	li.view.EpisodeCount = 0
	li.view.InventorySummary = nil
	li.view.AirStatus = nil
	var totalSize int64
	seasonSet := map[int]bool{}
	epSet := map[[2]int]bool{}
	resSet := map[string]bool{}
	var primaryFile *int64
	for i := range files {
		f := &files[i]
		totalSize += f.SizeBytes
		if f.SeasonNumber > 0 {
			seasonSet[f.SeasonNumber] = true
		}
		if f.EpisodeNumber > 0 {
			epSet[[2]int{f.SeasonNumber, f.EpisodeNumber}] = true
		}
		if f.Resolution != nil && *f.Resolution != "" {
			resSet[*f.Resolution] = true
		}
		if f.Missing {
			li.view.MissingCount++
		}
		if primaryFile == nil && !f.Missing {
			id := f.ID
			primaryFile = &id
		}
	}
	if primaryFile == nil && len(files) > 0 {
		id := files[0].ID
		primaryFile = &id
	}
	li.view.PrimaryFileID = primaryFile
	li.view.TotalSizeBytes = totalSize
	li.view.Seasons = []int{}
	for s := range seasonSet {
		li.view.Seasons = append(li.view.Seasons, s)
	}
	sort.Ints(li.view.Seasons)
	li.view.Resolutions = []string{}
	for r := range resSet {
		li.view.Resolutions = append(li.view.Resolutions, r)
	}
	sort.Slice(li.view.Resolutions, func(i, j int) bool { return li.view.Resolutions[i] > li.view.Resolutions[j] })
	probePending := 0
	for i := range files {
		f := &files[i]
		if f.State == "in_place" && !f.AudioValid && !strings.HasSuffix(strings.ToLower(f.FilePath), ".strm") {
			probePending++
		}
	}
	li.view.ProbePendingCount = probePending
	if li.view.Kind == "tv" {
		li.view.EpisodeCount = len(epSet)
		var maxSeason, maxEp int
		for k := range epSet {
			if k[0] > maxSeason {
				maxSeason = k[0]
			}
			if k[1] > maxEp {
				maxEp = k[1]
			}
		}
		if totalEp < maxEp {
			totalEp = maxEp
		}
		li.view.InventorySummary = &inventorySummary{
			SeasonCount: len(seasonSet), EpisodeCount: len(epSet), SeasonNumber: maxSeason,
			TotalEpisodeCount: totalEp, AllSeasonsOwned: len(seasonSet) > 0, AllEpisodesOwned: li.view.MissingCount == 0,
		}
		if li.status != nil {
			switch *li.status {
			case "Returning Series":
				v := "airing"
				li.view.AirStatus = &v
			case "Ended", "Canceled":
				v := "ended"
				li.view.AirStatus = &v
			}
		}
	}
	li.view.IsFavorite = isFavorite
}

const itemSelectColumns = `SELECT mi.id, mi.kind, mi.source, mi.tmdb_id, mi.title, mi.original_title, mi.english_title,
       mi.imdb_id, mi.douban_id, mi.year, mi.poster_path, mi.backdrop_path, mi.logo_path,
       mi.status, mi.created_at,
       mm.overview, mm.runtime_minutes, mm.release_date, mm.genres, mm.genre_ids, mm.original_language,
       mm.origin_countries, mm.studios, mm.vote_average, mm.media_item_id IS NOT NULL,
       mm.poster_file, mm.thumb_file, mm.backdrop_file, mm.logo_file, mm.poster_blur,
       mm.content_rating, mm.tagline, mm.poster_width, mm.poster_height, mm.updated_at,
       mm.series_key, mm.scraped_at, mm.directors, mm."cast", mm.nfo_name, mm.series_name
FROM media_item mi
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id`

func (a *App) loadItem(ctx context.Context, libID, itemID int64, ownerID int64) (*loadedItem, error) {
	row := a.DB.SQL.QueryRowContext(ctx, itemSelectColumns+`
WHERE mi.id = ? AND (
  EXISTS (SELECT 1 FROM library_file lf WHERE lf.library_id = ? AND lf.media_item_id = mi.id AND lf.ignored_at IS NULL)
)`, itemID, libID)
	var li loadedItem
	if err := a.scanItemRow(row, libID, &li); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	var chapterFlag int
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COALESCE(extract_chapter_images, 0) FROM library WHERE id = ?", libID).Scan(&chapterFlag)
	files, err := a.loadFileRecords(ctx, libID, itemID)
	if err != nil {
		return nil, err
	}
	totalEp := 0
	if li.view.Kind == "tv" {
		if err := a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM media_episode WHERE media_item_id = ?", itemID).Scan(&totalEp); err != nil {
			totalEp = 0
		}
	}
	var fav int
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM playback_state WHERE member_id = ? AND media_item_id = ? AND is_favorite = 1", ownerID, itemID).Scan(&fav)
	finalizeLoadedItem(&li, files, chapterFlag, fav > 0, totalEp)
	return &li, nil
}

func (a *App) loadItemsPage(ctx context.Context, libID int64, ids []int64, ownerID int64) ([]loadedItem, error) {
	if len(ids) == 0 {
		return []loadedItem{}, nil
	}
	rows, err := a.DB.SQL.QueryContext(ctx, itemSelectColumns+`
WHERE mi.id IN (`+playlistPlaceholders(len(ids))+`)`, int64Args(ids)...)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*loadedItem, len(ids))
	for rows.Next() {
		li := &loadedItem{}
		if err := a.scanItemRow(rows, libID, li); err != nil {
			_ = rows.Close()
			return nil, err
		}
		byID[li.view.MediaItemID] = li
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(byID) == 0 {
		return []loadedItem{}, nil
	}
	fileArgs := append([]any{libID}, int64Args(ids)...)
	fileRows, err := a.DB.SQL.QueryContext(ctx, `
SELECT lf.media_item_id, lf.id, lf.file_path, lf.size_bytes, lf.container, lf.resolution, lf.video_codec, lf.hdr, lf.bit_depth,
       lf.duration_seconds, lf.bit_rate, lf.frame_rate, lf.color_space, lf.media_source, lf.media_source_manual,
       lf.release_group, lf.source, lf.season_number, lf.episode_number, lf.state, lf.missing_since,
       lf.purge_after, lf.origin, lf.kept_at, lf.audio_streams, lf.subtitle_streams, lf.chapters, lf.chapter_images,
       lf.external_subtitles, lf.file_mtime_ns, lf.created_at, lf.local_bytes, lf.disc_playlist, lf.trash_context
FROM library_file lf
WHERE lf.library_id = ? AND lf.media_item_id IN (`+playlistPlaceholders(len(ids))+`) AND lf.ignored_at IS NULL
ORDER BY lf.media_item_id, lf.id`, fileArgs...)
	if err != nil {
		return nil, err
	}
	for fileRows.Next() {
		var itemID int64
		var f fileRecord
		if err := scanFileRecord(fileRows, &f, &itemID); err != nil {
			_ = fileRows.Close()
			return nil, err
		}
		if li := byID[itemID]; li != nil {
			li.files = append(li.files, f)
		}
	}
	if err := fileRows.Err(); err != nil {
		_ = fileRows.Close()
		return nil, err
	}
	_ = fileRows.Close()
	var chapterFlag int
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COALESCE(extract_chapter_images, 0) FROM library WHERE id = ?", libID).Scan(&chapterFlag)
	favSet := map[int64]bool{}
	favArgs := append([]any{ownerID}, int64Args(ids)...)
	favRows, err := a.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT media_item_id FROM playback_state
WHERE member_id = ? AND is_favorite = 1 AND media_item_id IN (`+playlistPlaceholders(len(ids))+`)`, favArgs...)
	if err != nil {
		return nil, err
	}
	for favRows.Next() {
		var id int64
		if err := favRows.Scan(&id); err != nil {
			_ = favRows.Close()
			return nil, err
		}
		favSet[id] = true
	}
	if err := favRows.Err(); err != nil {
		_ = favRows.Close()
		return nil, err
	}
	_ = favRows.Close()
	tvIDs := make([]int64, 0)
	for _, id := range ids {
		if li := byID[id]; li != nil && li.view.Kind == "tv" {
			tvIDs = append(tvIDs, id)
		}
	}
	epCounts := map[int64]int{}
	if len(tvIDs) > 0 {
		epRows, err := a.DB.SQL.QueryContext(ctx, `
SELECT media_item_id, COUNT(*) FROM media_episode
WHERE media_item_id IN (`+playlistPlaceholders(len(tvIDs))+`) GROUP BY media_item_id`, int64Args(tvIDs)...)
		if err != nil {
			return nil, err
		}
		for epRows.Next() {
			var id int64
			var count int
			if err := epRows.Scan(&id, &count); err != nil {
				_ = epRows.Close()
				return nil, err
			}
			epCounts[id] = count
		}
		if err := epRows.Err(); err != nil {
			_ = epRows.Close()
			return nil, err
		}
		_ = epRows.Close()
	}
	out := make([]loadedItem, 0, len(ids))
	for _, id := range ids {
		li := byID[id]
		if li == nil {
			continue
		}
		finalizeLoadedItem(li, li.files, chapterFlag, favSet[id], epCounts[id])
		out = append(out, *li)
	}
	return out, nil
}
func nullStringVal(ns sql.NullString) string {
	if ns.Valid {
		return ns.String
	}
	return ""
}

func (a *App) loadLibraryItems(ctx context.Context, libID int64, ownerID int64, identity string) ([]loadedItem, error) {
	ids, err := a.libraryItemIDs(ctx, libID, identity)
	if err != nil {
		return nil, err
	}
	out := make([]loadedItem, 0, len(ids))
	for _, id := range ids {
		li, err := a.loadItem(ctx, libID, id, ownerID)
		if err != nil {
			return nil, err
		}
		if li != nil {
			out = append(out, *li)
		}
	}
	return out, nil
}

const wallSortMessage = "Input should be 'title', 'added_at', 'release_date', 'release_date_asc', 'probing', 'rating', 'runtime', 'size', 'last_played' or 'random'"

const (
	wallIdentityConfirmed   = "confirmed"
	wallIdentityProvisional = "provisional"
)

var allowedWallSorts = map[string]bool{
	"title": true, "added_at": true, "release_date": true, "release_date_asc": true,
	"probing": true, "rating": true, "runtime": true, "size": true, "last_played": true, "random": true,
}

type libraryFilters struct {
	genres     map[string]bool
	countries  map[string]bool
	decades    map[string]bool
	watch      string
	ratingGTE  *float64
	runtimes   map[string]bool
	languages  map[string]bool
	resolution map[string]bool
	hdr        *bool
}

func splitCommaSet(raw string, upper bool) map[string]bool {
	out := map[string]bool{}
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if upper {
			p = strings.ToUpper(p)
		}
		out[p] = true
	}
	return out
}

func parseLibraryFilters(r *http.Request) libraryFilters {
	q := r.URL.Query()
	f := libraryFilters{
		genres:     splitCommaSet(q.Get("g"), false),
		countries:  splitCommaSet(q.Get("c"), false),
		decades:    splitCommaSet(q.Get("d"), false),
		watch:      q.Get("w"),
		runtimes:   splitCommaSet(q.Get("rt"), false),
		languages:  splitCommaSet(strings.ToLower(q.Get("lang")), false),
		resolution: splitCommaSet(q.Get("res"), false),
	}
	if v := strings.TrimSpace(q.Get("rating_gte")); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			f.ratingGTE = &n
		}
	}
	if v := q.Get("hdr"); v == "true" || v == "false" {
		b := v == "true"
		f.hdr = &b
	}
	return f
}

func buildItemFilterState(ctx context.Context, a *App, li *loadedItem, ownerID int64) (played bool, position int64, favorite bool) {
	var playedInt, pos int64
	row := a.DB.SQL.QueryRowContext(ctx, `SELECT played, position_ms, is_favorite FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = 0 AND episode_number = 0`, ownerID, li.view.MediaItemID)
	var favInt int64
	if err := row.Scan(&playedInt, &pos, &favInt); err != nil {
		return false, 0, li.view.IsFavorite
	}
	return playedInt != 0, pos, favInt != 0
}

func matchLibraryFilters(ctx context.Context, a *App, li *loadedItem, ownerID int64, f libraryFilters, q string) bool {
	if len(f.genres) > 0 {
		var gs []map[string]any
		if json.Unmarshal([]byte(li.metadata.GenresRaw), &gs) == nil {
			matched := false
			for _, g := range gs {
				id := strings.TrimSuffix(strings.TrimSuffix(formatAnyNumber(g["id"]), ".0"), ".00")
				if f.genres[id] {
					matched = true
				}
			}
			if !matched {
				return false
			}
		} else if len(f.genres) > 0 {
			return false
		}
	}
	if len(f.countries) > 0 {
		matched := false
		for _, c := range li.metadata.OriginCountries {
			if f.countries[strings.ToUpper(c)] {
				matched = true
			}
		}
		if !matched {
			return false
		}
	}
	if len(f.decades) > 0 {
		dec := decadeOf(li.view.Year)
		if !f.decades[dec] {
			return false
		}
	}
	if len(f.resolution) > 0 {
		matched := false
		for _, res := range li.view.Resolutions {
			if f.resolution[res] {
				matched = true
			}
		}
		if !matched {
			return false
		}
	}
	if len(f.languages) > 0 {
		lang := ""
		if li.metadata.OriginalLang != nil {
			lang = strings.ToLower(*li.metadata.OriginalLang)
		}
		if !f.languages[lang] {
			return false
		}
	}
	if len(f.runtimes) > 0 {
		rt := runtimeBucket(li.metadata.RuntimeMinutes)
		if !f.runtimes[rt] {
			return false
		}
	}
	if f.ratingGTE != nil {
		if li.metadata.VoteAverage == nil || *li.metadata.VoteAverage < *f.ratingGTE {
			return false
		}
	}
	if f.hdr != nil {
		isHDR := false
		for _, file := range li.files {
			if file.HDR != nil && *file.HDR != "" && !strings.EqualFold(*file.HDR, "sdr") {
				isHDR = true
			}
		}
		if isHDR != *f.hdr {
			return false
		}
	}
	if f.watch != "" {
		played, pos, fav := buildItemFilterState(ctx, a, li, ownerID)
		switch f.watch {
		case "favorite":
			if !fav {
				return false
			}
		case "played":
			if !played {
				return false
			}
		case "unwatched":
			if played || pos > 0 {
				return false
			}
		case "unfinished":
			if played || pos <= 0 {
				return false
			}
		case "watching":
			if played || pos <= 0 {
				return false
			}
		case "seen":
			if !played && pos <= 0 {
				return false
			}
		}
	}
	if q != "" {
		needle := strings.ToLower(strings.TrimSpace(q))
		hay := strings.ToLower(strings.Join([]string{li.view.Title, li.originalTitle, derefStr(li.englishTitle)}, " "))
		if !strings.Contains(hay, needle) {
			// search-name pinyin / initials
			var matched int
			_ = a.DB.SQL.QueryRowContext(ctx, `
SELECT COUNT(*) FROM library_search_document d
JOIN library_search_name n ON n.document_id = d.id
WHERE d.entity_kind = 'media' AND d.entity_id = ?
  AND (lower(n.normalized) LIKE '%' || ? || '%' OR lower(n.pinyin) LIKE ? || '%' OR lower(n.initials) LIKE ? || '%')`,
				li.view.MediaItemID, needle, needle, needle).Scan(&matched)
			if matched == 0 {
				return false
			}
		}
	}
	return true
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func formatAnyNumber(v any) string {
	switch x := v.(type) {
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case string:
		return x
	}
	return ""
}

func decadeOf(year *int) string {
	if year == nil {
		return ""
	}
	y := *year
	switch {
	case y >= 2020:
		return "2020s"
	case y >= 2010:
		return "2010s"
	case y >= 2000:
		return "2000s"
	case y >= 1990:
		return "1990s"
	default:
		return "earlier"
	}
}

func runtimeBucket(runtime *int) string {
	if runtime == nil {
		return ""
	}
	m := *runtime
	switch {
	case m <= 60:
		return "lte60"
	case m <= 90:
		return "60to90"
	case m <= 120:
		return "90to120"
	default:
		return "gt120"
	}
}

func sortLoadedItems(items []loadedItem, sortKey, order string) {
	asc := order == "asc"
	less := func(i, j int) bool {
		a, b := &items[i], &items[j]
		switch sortKey {
		case "added_at":
			if a.view.AddedAt != b.view.AddedAt {
				if asc {
					return a.view.AddedAt < b.view.AddedAt
				}
				return a.view.AddedAt > b.view.AddedAt
			}
		case "release_date", "release_date_asc":
			da, db := derefStr(a.view.ReleaseDate), derefStr(b.view.ReleaseDate)
			if da != db {
				if sortKey == "release_date_asc" {
					return da < db
				}
				return da > db
			}
		case "rating":
			ra, rb := -1.0, -1.0
			if a.metadata.VoteAverage != nil {
				ra = *a.metadata.VoteAverage
			}
			if b.metadata.VoteAverage != nil {
				rb = *b.metadata.VoteAverage
			}
			if ra != rb {
				if asc {
					return ra < rb
				}
				return ra > rb
			}
		case "runtime":
			ra, rb := 0, 0
			if a.metadata.RuntimeMinutes != nil {
				ra = *a.metadata.RuntimeMinutes
			}
			if b.metadata.RuntimeMinutes != nil {
				rb = *b.metadata.RuntimeMinutes
			}
			if ra != rb {
				if asc {
					return ra < rb
				}
				return ra > rb
			}
		case "size":
			if a.view.TotalSizeBytes != b.view.TotalSizeBytes {
				if asc {
					return a.view.TotalSizeBytes < b.view.TotalSizeBytes
				}
				return a.view.TotalSizeBytes > b.view.TotalSizeBytes
			}
		case "title":
			if a.view.Title != b.view.Title {
				if asc {
					return a.view.Title < b.view.Title
				}
				return a.view.Title > b.view.Title
			}
		}
		return false
	}
	stable := sort.SliceStable
	if sortKey == "random" {
		return
	}
	// Natural directions: title asc by default, others desc unless overridden.
	naturalAsc := sortKey == "title" || sortKey == "runtime" || sortKey == "release_date_asc"
	if order == "" {
		asc = naturalAsc
	}
	if sortKey == "release_date_asc" {
		asc = true
	}
	stable(items, func(i, j int) bool {
		// override asc within less by closure ordering
		a, b := &items[i], &items[j]
		cmp := compareLoaded(a, b, sortKey)
		if asc {
			return cmp < 0
		}
		return cmp > 0
	})
	_ = less
}

func compareLoaded(a, b *loadedItem, sortKey string) int {
	switch sortKey {
	case "title":
		ta, tb := strings.ToLower(strings.TrimSpace(a.view.Title)), strings.ToLower(strings.TrimSpace(b.view.Title))
		if ta < tb {
			return -1
		} else if ta > tb {
			return 1
		}
	case "added_at":
		if a.view.AddedAt < b.view.AddedAt {
			return -1
		} else if a.view.AddedAt > b.view.AddedAt {
			return 1
		}
	case "release_date", "release_date_asc":
		da, db := derefStr(a.view.ReleaseDate), derefStr(b.view.ReleaseDate)
		if da < db {
			return -1
		} else if da > db {
			return 1
		}
	case "rating":
		ra, rb := -1.0, -1.0
		if a.metadata.VoteAverage != nil {
			ra = *a.metadata.VoteAverage
		}
		if b.metadata.VoteAverage != nil {
			rb = *b.metadata.VoteAverage
		}
		if ra < rb {
			return -1
		} else if ra > rb {
			return 1
		}
	case "runtime":
		ra, rb := 0, 0
		if a.metadata.RuntimeMinutes != nil {
			ra = *a.metadata.RuntimeMinutes
		}
		if b.metadata.RuntimeMinutes != nil {
			rb = *b.metadata.RuntimeMinutes
		}
		if ra < rb {
			return -1
		} else if ra > rb {
			return 1
		}
	case "size":
		if a.view.TotalSizeBytes < b.view.TotalSizeBytes {
			return -1
		} else if a.view.TotalSizeBytes > b.view.TotalSizeBytes {
			return 1
		}
	}
	if a.view.MediaItemID < b.view.MediaItemID {
		return -1
	}
	if a.view.MediaItemID > b.view.MediaItemID {
		return 1
	}
	return 0
}

func (a *App) handleLibraryItems(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok || !a.visibleOrNotFound(w, r, locale, p, libID) {
		if !ok {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": chi.URLParam(r, "library_id")}))
		}
		return
	}
	q := r.URL.Query()
	identity := q.Get("identity")
	if identity == "" {
		identity = wallIdentityConfirmed
	}
	if identity != wallIdentityConfirmed && identity != wallIdentityProvisional {
		validationError(w, r, locale, []map[string]any{
			detail("literal_error", []string{"query", "identity"}, "Input should be 'confirmed' or 'provisional'", identity),
		})
		return
	}
	sortKey := q.Get("sort")
	if sortKey == "" {
		sortKey = "title"
	}
	if !allowedWallSorts[sortKey] {
		validationError(w, r, locale, []map[string]any{
			detail("literal_error", []string{"query", "sort"}, wallSortMessage, sortKey),
		})
		return
	}
	order := q.Get("order")
	if order != "" && order != "asc" && order != "desc" {
		validationError(w, r, locale, []map[string]any{
			detail("literal_error", []string{"query", "order"}, "Input should be 'asc' or 'desc'", order),
		})
		return
	}
	if raw := q.Get("offset"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			validationError(w, r, locale, []map[string]any{
				detail("int_parsing", []string{"query", "offset"}, "Input should be a valid integer, unable to parse string as an integer", raw),
			})
			return
		}
		if v < 0 {
			validationError(w, r, locale, []map[string]any{
				detail("greater_than_equal", []string{"query", "offset"}, "Input should be greater than or equal to 0", raw),
			})
			return
		}
	}
	if raw := q.Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			validationError(w, r, locale, []map[string]any{
				detail("int_parsing", []string{"query", "limit"}, "Input should be a valid integer, unable to parse string as an integer", raw),
			})
			return
		}
		if v < 1 {
			validationError(w, r, locale, []map[string]any{
				detail("greater_than_equal", []string{"query", "limit"}, "Input should be greater than or equal to 1", raw),
			})
			return
		}
		if v > 200 {
			validationError(w, r, locale, []map[string]any{
				detail("less_than_equal", []string{"query", "limit"}, "Input should be less than or equal to 200", raw),
			})
			return
		}
	}
	if raw := q.Get("rating_gte"); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			validationError(w, r, locale, []map[string]any{
				detail("float_parsing", []string{"query", "rating_gte"}, "Input should be a valid number, unable to parse string as a number", raw),
			})
			return
		}
		if v < 0 {
			validationError(w, r, locale, []map[string]any{
				detail("greater_than_equal", []string{"query", "rating_gte"}, "Input should be greater than or equal to 0", raw),
			})
			return
		}
		if v > 10 {
			validationError(w, r, locale, []map[string]any{
				detail("less_than_equal", []string{"query", "rating_gte"}, "Input should be less than or equal to 10", raw),
			})
			return
		}
	}
	filters := parseLibraryFilters(r)
	search := strings.TrimSpace(q.Get("q"))
	offset := 0
	if v, ok := int64Param(q.Get("offset")); ok && v > 0 {
		offset = int(v)
	}
	limit := -1
	if raw := q.Get("limit"); raw != "" {
		v, _ := strconv.Atoi(raw)
		limit = v
	}
	if sortKey == "title" && search == "" && libraryFiltersEmpty(filters) {
		rows, err := a.sortedTitleRows(ctx, libID, order, identity)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if offset > len(rows) {
			offset = len(rows)
		}
		end := len(rows)
		if limit >= 0 && offset+limit < end {
			end = offset + limit
		}
		pageIDs := make([]int64, 0, end-offset)
		for _, row := range rows[offset:end] {
			pageIDs = append(pageIDs, row.ID)
		}
		items, err := a.loadItemsPage(ctx, libID, pageIDs, p.OwnerID())
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		views := make([]itemView, 0, len(items))
		for _, it := range items {
			views = append(views, it.view)
		}
		writeOK(w, views, "success")
		return
	}
	items, err := a.loadLibraryItems(ctx, libID, p.OwnerID(), identity)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	filtered := make([]loadedItem, 0, len(items))
	for i := range items {
		if matchLibraryFilters(ctx, a, &items[i], p.OwnerID(), filters, search) {
			filtered = append(filtered, items[i])
		}
	}
	sortLoadedItems(filtered, sortKey, order)
	if limit < 0 {
		limit = len(filtered)
	}
	if offset > len(filtered) {
		offset = len(filtered)
	}
	end := offset + limit
	if end > len(filtered) {
		end = len(filtered)
	}
	views := make([]itemView, 0, end-offset)
	for _, it := range filtered[offset:end] {
		views = append(views, it.view)
	}
	writeOK(w, views, "success")
}

func (a *App) handleLibraryItemDetail(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok1 := int64Param(chi.URLParam(r, "library_id"))
	itemID, ok2 := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok1 || !ok2 || !a.visibleOrNotFound(w, r, locale, p, libID) {
		if !ok1 || !ok2 {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.itemNotFound", nil))
		}
		return
	}
	li, err := a.loadItem(ctx, libID, itemID, p.OwnerID())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if li == nil {
		var title string
		if err := a.DB.SQL.QueryRowContext(ctx, `SELECT title FROM media_item WHERE id = ?`, itemID).Scan(&title); err == nil {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.itemHasNoFiles", map[string]any{"title": title}))
		} else {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.itemRemoved", nil))
		}
		return
	}
	pending := a.itemChaptersPending(ctx, li, itemID)
	detail := a.buildItemDetail(ctx, li, libID, pending)
	if paths, err := a.Library.LocalItemArtworks(ctx, libID, itemID, "extrafanart"); err == nil && len(paths) > 0 {
		detail.LocalBackdrops = make([]string, 0, len(paths))
		for i := range paths {
			detail.LocalBackdrops = append(detail.LocalBackdrops, fmt.Sprintf("/libraries/%d/items/%d/artwork?kind=extrafanart&index=%d", libID, itemID, i))
		}
	}
	if p.IsAdmin {
		if meta, err := a.Library.Meta(ctx, libID); err == nil && meta != nil {
			seen := map[string]bool{}
			dirs := make([]any, 0)
			for _, f := range li.files {
				entry := library.EntryDirOf(meta.RootPaths, f.FilePath)
				if entry == "" && f.Container != nil && (*f.Container == "bluray" || *f.Container == "dvd") {
					entry = f.FilePath
				}
				if entry != "" && !seen[entry] {
					seen[entry] = true
					dirs = append(dirs, entry)
				}
			}
			detail.EntryDirs = dirs
		}
	}
	a.emitItemEvent(ctx, "library.item.viewed", p.OwnerID(), itemID, nil, nil, clientRefForRequest(r, ""), nil)
	writeOK(w, detail, "success")
}

type fileDetailView struct {
	ID                int64                `json:"id"`
	FilePath          string               `json:"file_path"`
	FileName          string               `json:"file_name"`
	SizeBytes         int64                `json:"size_bytes"`
	Container         *string              `json:"container"`
	Resolution        *string              `json:"resolution"`
	VideoCodec        *string              `json:"video_codec"`
	HDR               *string              `json:"hdr"`
	BitDepth          *int                 `json:"bit_depth"`
	DurationSeconds   *int                 `json:"duration_seconds"`
	BitRate           *int                 `json:"bit_rate"`
	FrameRate         *float64             `json:"frame_rate"`
	ColorSpace        *string              `json:"color_space"`
	MediaSource       *string              `json:"media_source"`
	MediaSourceManual bool                 `json:"media_source_manual"`
	ReleaseGroup      *string              `json:"release_group"`
	Source            *string              `json:"source"`
	SeasonNumber      int                  `json:"season_number"`
	EpisodeNumber     int                  `json:"episode_number"`
	Missing           bool                 `json:"missing"`
	State             string               `json:"state"`
	PurgeAfter        *string              `json:"purge_after"`
	TrashNote         *string              `json:"trash_note"`
	Origin            any                  `json:"origin"`
	KeptAt            *string              `json:"kept_at"`
	AudioStreams      []audioStreamView    `json:"audio_streams"`
	SubtitleStreams   []subtitleStreamView `json:"subtitle_streams"`
	PlaybackDefaults  *playbackDefaults    `json:"playback_defaults"`
	Chapters          any                  `json:"chapters"`
	Cloud             any                  `json:"cloud"`
	AddedAt           string               `json:"added_at"`
}

type audioStreamView struct {
	Codec         string  `json:"codec"`
	Profile       *string `json:"profile"`
	Channels      *int    `json:"channels"`
	ChannelLayout *string `json:"channel_layout"`
	Language      *string `json:"language"`
	Title         *string `json:"title"`
	Default       bool    `json:"default"`
}

type subtitleStreamView struct {
	Codec    string  `json:"codec"`
	Language *string `json:"language"`
	Title    *string `json:"title"`
	Forced   bool    `json:"forced"`
	Default  bool    `json:"default"`
	Empty    bool    `json:"empty"`
	External bool    `json:"external"`
	FileName *string `json:"file_name"`
}

type playbackDefaults struct {
	AudioTrack     *string `json:"audio_track"`
	AudioReason    *string `json:"audio_reason"`
	AudioNote      *string `json:"audio_note"`
	SubtitleTrack  *string `json:"subtitle_track"`
	SubtitleReason *string `json:"subtitle_reason"`
	SubtitleNote   *string `json:"subtitle_note"`
}

func parseAudioStreams(raw string) []audioStreamView {
	out := []audioStreamView{}
	var arr []map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&arr); err != nil {
		return out
	}
	for _, m := range arr {
		var v audioStreamView
		if s, ok := m["codec"].(string); ok {
			v.Codec = s
		}
		if s, ok := m["profile"].(string); ok {
			v.Profile = &s
		}
		if n, ok := m["channels"].(json.Number); ok {
			if i, err := n.Int64(); err == nil {
				iv := int(i)
				v.Channels = &iv
			}
		}
		if s, ok := m["channel_layout"].(string); ok {
			v.ChannelLayout = &s
		}
		if s, ok := m["language"].(string); ok {
			v.Language = &s
		}
		if s, ok := m["title"].(string); ok {
			v.Title = &s
		}
		if b, ok := m["default"].(bool); ok {
			v.Default = b
		}
		out = append(out, v)
	}
	return out
}

func parseSubtitleStreams(raw string) []subtitleStreamView {
	out := []subtitleStreamView{}
	var arr []map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&arr); err != nil {
		return out
	}
	for _, m := range arr {
		var v subtitleStreamView
		if s, ok := m["codec"].(string); ok {
			v.Codec = s
		}
		if s, ok := m["language"].(string); ok {
			v.Language = &s
		}
		if s, ok := m["title"].(string); ok {
			v.Title = &s
		}
		if b, ok := m["forced"].(bool); ok {
			v.Forced = b
		}
		if b, ok := m["default"].(bool); ok {
			v.Default = b
		}
		if b, ok := m["empty"].(bool); ok {
			v.Empty = b
		}
		if b, ok := m["external"].(bool); ok {
			v.External = b
		}
		if s, ok := m["file_name"].(string); ok {
			v.FileName = &s
		}
		out = append(out, v)
	}
	return out
}

var defaultOrigin = map[string]any{
	"kind": "watch_import", "label": "监听目录导入", "detail": "来源种子未记录",
}

func decodeCastRaw(raw string) []map[string]any {
	out := []map[string]any{}
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return []map[string]any{}
	}
	for i, actor := range out {
		if _, ok := actor["nfo_thumb"]; !ok {
			if legacy, ok := actor["thumb"]; ok {
				actor["nfo_thumb"] = legacy
			}
		}
		if _, ok := actor["order"]; !ok {
			actor["order"] = i
		}
	}
	return out
}

func buildFileDetail(f *fileRecord, chapters any) fileDetailView {
	var audio []audioStreamView
	if f.AudioValid {
		audio = parseAudioStreams(f.AudioStreamsRaw)
	}
	subs := parseSubtitleStreams(f.SubtitleStreams)
	var defaults *playbackDefaults
	container := strings.ToLower(derefStr(f.Container))
	isDisc := container == "bluray" || container == "dvd" || container == "iso"
	if f.State == "in_place" && f.AudioValid && f.SubtitleValid && !isDisc {
		d := playbackDefaults{}
		if len(audio) > 0 {
			t, r, n := "embedded:0", "original_language", "影片原声"
			d.AudioTrack = &t
			d.AudioReason = &r
			d.AudioNote = &n
		}
		if len(subs) > 0 {
			t, r, n := "embedded:0", "library_language", "媒体库语言的字幕"
			d.SubtitleTrack = &t
			d.SubtitleReason = &r
			d.SubtitleNote = &n
		}
		defaults = &d
	}
	var origin any = defaultOrigin
	if len(f.Origin) > 0 {
		var parsed any
		dec := json.NewDecoder(strings.NewReader(string(f.Origin)))
		dec.UseNumber()
		if dec.Decode(&parsed) == nil {
			origin = parsed
		}
	} else if f.Source != nil && *f.Source == "scanned" {
		origin = map[string]any{"kind": "scan", "label": "存量扫描发现（非本系统入库）", "detail": nil}
	}
	return fileDetailView{
		ID: f.ID, FilePath: f.FilePath, FileName: filepath.Base(f.FilePath), SizeBytes: f.SizeBytes,
		Container: f.Container, Resolution: f.Resolution, VideoCodec: f.VideoCodec, HDR: f.HDR,
		BitDepth: f.BitDepth, DurationSeconds: f.DurationSeconds, BitRate: f.BitRate,
		FrameRate: f.FrameRate, ColorSpace: f.ColorSpace, MediaSource: f.MediaSource,
		MediaSourceManual: f.MediaSourceMan, ReleaseGroup: f.ReleaseGroup, Source: f.Source,
		SeasonNumber: f.SeasonNumber, EpisodeNumber: f.EpisodeNumber, Missing: f.Missing,
		State: f.State, PurgeAfter: f.PurgeAfter, TrashNote: f.TrashNote, Origin: origin,
		KeptAt: f.KeptAt, AudioStreams: audio, SubtitleStreams: subs, PlaybackDefaults: defaults,
		Chapters: chapters, Cloud: nil, AddedAt: f.AddedAt,
	}
}

type itemMetaView struct {
	Plot            *string   `json:"plot"`
	Rating          *apiFloat `json:"rating"`
	RuntimeMinutes  *int      `json:"runtime_minutes"`
	Genres          []string  `json:"genres"`
	Directors       []string  `json:"directors"`
	DirectorCredits []any     `json:"director_credits"`
	Actors          []any     `json:"actors"`
	NFOName         string    `json:"nfo_name"`
	Source          string    `json:"source"`
}

type itemDetailView struct {
	MediaItemID   int64   `json:"media_item_id"`
	Kind          string  `json:"kind"`
	Source        string  `json:"source"`
	TMDBID        *int64  `json:"tmdb_id"`
	IMDBID        *string `json:"imdb_id"`
	DoubanID      *string `json:"douban_id"`
	Title         string  `json:"title"`
	OriginalTitle string  `json:"original_title"`
	EnglishTitle  *string `json:"english_title"`
	ChineseTitle  *string `json:"chinese_title"`
	Year          *int    `json:"year"`
	ReleaseDate   *string `json:"release_date"`
	PosterURL     *string `json:"poster_url"`
	ThumbURL      *string `json:"thumb_url"`
	BackdropURL   *string `json:"backdrop_url"`
	// 本地剧照只取条目目录 extrafanart 子目录里的图片；为空时前端回退 TMDB 剧照
	LocalBackdrops     []string         `json:"local_backdrops"`
	LogoURL            *string          `json:"logo_url"`
	PrimaryAspect      float64          `json:"primary_aspect"`
	LocalMeta          *itemMetaView    `json:"local_meta"`
	EntryDirs          []any            `json:"entry_dirs"`
	Files              []fileDetailView `json:"files"`
	FileCount          int              `json:"file_count"`
	TotalSizeBytes     int64            `json:"total_size_bytes"`
	Seasons            []int            `json:"seasons"`
	Scraping           bool             `json:"scraping"`
	ScrapingPhase      any              `json:"scraping_phase"`
	ChaptersPending    bool             `json:"chapters_pending"`
	SeriesName         any              `json:"series_name"`
	SeriesCollectionID any              `json:"series_collection_id"`
	Collections        []any            `json:"collections"`
	AirStatus          *string          `json:"air_status"`
}

type libraryActorView struct {
	Name         string  `json:"name"`
	Role         *string `json:"role"`
	ThumbURL     *string `json:"thumb_url"`
	TmdbPersonID *int64  `json:"tmdb_person_id"`
}

type libraryDirectorView struct {
	Name         string  `json:"name"`
	ThumbURL     *string `json:"thumb_url"`
	TmdbPersonID int64   `json:"tmdb_person_id"`
}

// libraryPeopleAvatarURL resolves a TMDB profile path (or a TMDB image URL)
// to a local /images/people asset when downloaded, otherwise to the effective
// TMDB image base. Non-TMDB URLs are returned unchanged.
func (a *App) libraryPeopleAvatarURL(ctx context.Context, raw string) *string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	v := raw
	path := reelProfilePathOf(&v)
	if path == "" {
		if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
			u := raw
			return &u
		}
		return nil
	}
	tier := "original"
	if setting, err := scrapeconf.LoadScrape(ctx, a.Store); err == nil {
		if size := scrapeconf.EffectiveProfileSize(setting); size != "" {
			tier = size
		}
	}
	root := a.Cfg.PeopleImagesDir
	if root == "" {
		root = filepath.Join(a.Cfg.MetadataDir, "people")
	}
	for _, candidate := range []string{tier, "original", "h632", "w185", "w45"} {
		rel := reelAvatarRel(path, candidate)
		if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err == nil && !info.IsDir() {
			u := "/images/people/" + rel
			return &u
		}
	}
	base := strings.TrimRight(a.discoverEffectiveTMDBImageBaseURL(ctx), "/")
	if base == "" {
		return nil
	}
	u := base + "/" + tier + path
	return &u
}

func (a *App) buildItemActors(ctx context.Context, castRaw string) []any {
	actors := []any{}
	for _, actor := range decodeCastRaw(castRaw) {
		name, _ := actor["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		view := libraryActorView{Name: name}
		if character, ok := actor["character"].(string); ok && strings.TrimSpace(character) != "" {
			role := strings.TrimSpace(character)
			view.Role = &role
		}
		nfo, _ := actor["nfo_thumb"].(string)
		if nfo == "" {
			nfo, _ = actor["thumb"].(string)
		}
		profile, _ := actor["profile_path"].(string)
		nfoPath := nfo
		if nfo != "" && reelProfilePathOf(&nfoPath) == "" {
			// Non-TMDB NFO avatar: hand it through as-is.
			u := nfo
			view.ThumbURL = &u
		} else {
			source := nfo
			if source == "" {
				source = profile
			}
			view.ThumbURL = a.libraryPeopleAvatarURL(ctx, source)
		}
		if id, ok := actor["tmdb_person_id"].(float64); ok && id > 0 {
			pid := int64(id)
			view.TmdbPersonID = &pid
		} else if id, ok := actor["tmdb_person_id"].(int64); ok && id > 0 {
			pid := id
			view.TmdbPersonID = &pid
		}
		actors = append(actors, view)
	}
	return actors
}

func (a *App) buildItemDirectorCredits(ctx context.Context, itemID int64) []any {
	out := []any{}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT p.name, COALESCE(p.profile_path, ''), p.tmdb_person_id
FROM media_item_person mip
JOIN person p ON p.id = mip.person_id
WHERE mip.media_item_id = ? AND mip.department = 'director'
ORDER BY mip.credit_order, mip.id`, itemID)
	if err != nil {
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name, profile string
		var tmdbID int64
		if err := rows.Scan(&name, &profile, &tmdbID); err != nil {
			continue
		}
		out = append(out, libraryDirectorView{
			Name:         name,
			ThumbURL:     a.libraryPeopleAvatarURL(ctx, profile),
			TmdbPersonID: tmdbID,
		})
	}
	return out
}

func (a *App) buildItemDetail(ctx context.Context, li *loadedItem, libID int64, chaptersPending bool) itemDetailView {
	files := make([]fileDetailView, 0, len(li.files))
	for i := range li.files {
		var chapters any
		if li.chapterImages {
			chapters = a.chapterViewsForFile(&li.files[i])
		}
		files = append(files, buildFileDetail(&li.files[i], chapters))
	}
	genres := pythonGenres(li.metadata.GenresRaw)
	if genres == nil {
		genres = []string{}
	}
	directors := []string{}
	if li.metadata.Directors != nil {
		directors = li.metadata.Directors
	}
	actors := a.buildItemActors(ctx, li.metadata.CastRaw)
	directorCredits := a.buildItemDirectorCredits(ctx, li.view.MediaItemID)
	detail := itemDetailView{
		MediaItemID: li.view.MediaItemID, Kind: li.view.Kind, Source: li.view.Source,
		TMDBID: li.view.TMDBID, IMDBID: li.imdbID, DoubanID: li.doubanID,
		Title: li.view.Title, OriginalTitle: li.originalTitle, EnglishTitle: li.englishTitle,
		ChineseTitle: nil, Year: li.view.Year, ReleaseDate: li.view.ReleaseDate,
		PosterURL:   li.view.PosterURL,
		ThumbURL:    li.view.ThumbURL,
		BackdropURL: li.view.BackdropURL, LocalBackdrops: []string{}, LogoURL: li.logoURL, PrimaryAspect: li.view.PrimaryAspect,
		LocalMeta: nil,
		EntryDirs: []any{}, Files: files, FileCount: li.view.FileCount,
		TotalSizeBytes: li.view.TotalSizeBytes, Seasons: li.view.Seasons,
		Scraping: false, ScrapingPhase: nil, ChaptersPending: chaptersPending,
		SeriesName: li.metadata.SeriesName, SeriesCollectionID: nil, Collections: []any{},
		AirStatus: li.view.AirStatus,
	}
	if li.hasMetadata {
		source := "db"
		if strings.TrimSpace(li.metadata.NFOName) != "" {
			source = "nfo"
		}
		detail.LocalMeta = &itemMetaView{
			Plot: li.metadata.Overview, Rating: nullAPIFloat(li.metadata.VoteAverage),
			RuntimeMinutes: li.metadata.RuntimeMinutes, Genres: genres,
			Directors: directors, DirectorCredits: directorCredits, Actors: actors,
			NFOName: li.metadata.NFOName, Source: source,
		}
	}
	if detail.Seasons == nil {
		detail.Seasons = []int{}
	}
	return detail
}

type libraryEpisodeView struct {
	EpisodeNumber  int     `json:"episode_number"`
	Name           string  `json:"name"`
	Overview       *string `json:"overview"`
	AirDate        *string `json:"air_date"`
	StillURL       *string `json:"still_url"`
	Owned          bool    `json:"owned"`
	FileIDs        []int64 `json:"file_ids"`
	PositionMs     int64   `json:"position_ms"`
	Played         bool    `json:"played"`
	ProgressPct    *int    `json:"progress_percent"`
	SiteSeasonNote *string `json:"site_season_note"`
}

type episodesResponse struct {
	SeasonNumber  int                  `json:"season_number"`
	Episodes      []libraryEpisodeView `json:"episodes"`
	ResumeEpisode any                  `json:"resume_episode"`
	AirSchedule   any                  `json:"air_schedule"`
}

func (a *App) buildEpisodes(ctx context.Context, itemID int64, seasonNumber int, ownerID int64) (episodesResponse, error) {
	resp := episodesResponse{SeasonNumber: seasonNumber, Episodes: []libraryEpisodeView{}, ResumeEpisode: nil, AirSchedule: nil}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT episode_number, name, overview, air_date, still_file, still_path
FROM media_episode WHERE media_item_id = ? AND season_number = ? ORDER BY episode_number`, itemID, seasonNumber)
	if err != nil {
		return resp, err
	}
	type epRow struct {
		number               int
		name                 string
		overview, airDate    *string
		stillFile, stillPath sql.NullString
	}
	var eps []epRow
	for rows.Next() {
		var e epRow
		var name string
		var overview, airDate sql.NullString
		if err := rows.Scan(&e.number, &name, &overview, &airDate, &e.stillFile, &e.stillPath); err != nil {
			_ = rows.Close()
			return resp, err
		}
		e.name = name
		e.overview = nullStr(overview)
		e.airDate = strPtrOrNil(apiDate(nullStringVal(airDate)))
		eps = append(eps, e)
	}
	_ = rows.Close()
	playedAt := make([]sql.NullString, len(eps))
	for i, e := range eps {
		stillPath := ""
		if e.stillPath.Valid {
			stillPath = e.stillPath.String
		}
		ev := libraryEpisodeView{EpisodeNumber: e.number, Name: e.name, Overview: e.overview, AirDate: e.airDate, StillURL: a.itemAssetURL(e.stillFile, stillPath), FileIDs: []int64{}, SiteSeasonNote: nil}
		frows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, duration_seconds FROM library_file
WHERE media_item_id = ? AND season_number = ? AND episode_number = ? AND ignored_at IS NULL ORDER BY id`, itemID, seasonNumber, e.number)
		if err == nil {
			for frows.Next() {
				var fid int64
				var dur sql.NullInt64
				if frows.Scan(&fid, &dur) == nil {
					ev.FileIDs = append(ev.FileIDs, fid)
					ev.Owned = true
				}
			}
			_ = frows.Close()
		}
		var pos, playedInt, count int64
		var lastPlayed sql.NullString
		err = a.DB.SQL.QueryRowContext(ctx, `SELECT position_ms, played, play_count, last_played_at FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
			ownerID, itemID, seasonNumber, e.number).Scan(&pos, &playedInt, &count, &lastPlayed)
		if err == nil {
			ev.PositionMs = pos
			ev.Played = playedInt != 0
			playedAt[i] = lastPlayed
		}
		resp.Episodes = append(resp.Episodes, ev)
	}
	// 本季接着看的那一集（与首页「接下来继续」同规则）：锚点是本季最近播放的
	// 那一集；它没看完（或看完后重看到一半）就是它，看完了往后找第一个没看完
	// 且有片源的，往后都看完了停在锚点本身。本季没播放过为 null。
	anchorIndex := -1
	var anchorAt time.Time
	var anchorEpisode int
	for i := range resp.Episodes {
		if !playedAt[i].Valid {
			continue
		}
		t, err := settings.ParseDBTime(playedAt[i].String)
		if err != nil {
			continue
		}
		ep := resp.Episodes[i].EpisodeNumber
		if anchorIndex < 0 || t.After(anchorAt) || (t.Equal(anchorAt) && ep >= anchorEpisode) {
			anchorIndex = i
			anchorAt = t
			anchorEpisode = ep
		}
	}
	if anchorIndex >= 0 {
		resume := anchorEpisode
		for _, ev := range resp.Episodes {
			if ev.EpisodeNumber < anchorEpisode || !ev.Owned {
				continue
			}
			if !ev.Played || ev.PositionMs > 0 {
				resume = ev.EpisodeNumber
				break
			}
		}
		resp.ResumeEpisode = resume
	}
	return resp, nil
}

func (a *App) handleLibraryEpisodes(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok1 := int64Param(chi.URLParam(r, "library_id"))
	itemID, ok2 := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok1 || !ok2 || !a.visibleOrNotFound(w, r, locale, p, libID) {
		if !ok1 || !ok2 {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.itemNotFound", nil))
		}
		return
	}
	seasonRaw, has := r.URL.Query()["season_number"]
	if !has || len(seasonRaw) == 0 || strings.TrimSpace(seasonRaw[0]) == "" {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"query", "season_number"}, "Field required", nil)})
		return
	}
	season, err := strconv.Atoi(seasonRaw[0])
	if err != nil {
		validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", "season_number"}, "Input should be a valid integer", seasonRaw[0])})
		return
	}
	resp, err := a.buildEpisodes(ctx, itemID, season, p.OwnerID())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, resp, "success")
}

type facetValue struct {
	Value string `json:"value"`
	Label string `json:"label"`
	Count int    `json:"count"`
}

type libraryFacetsView struct {
	Total       int          `json:"total"`
	Genres      []facetValue `json:"genres"`
	Countries   []facetValue `json:"countries"`
	Decades     []facetValue `json:"decades"`
	Watch       []facetValue `json:"watch"`
	Ratings     []any        `json:"ratings"`
	Runtimes    []any        `json:"runtimes"`
	Languages   []any        `json:"languages"`
	Resolutions []any        `json:"resolutions"`
	HDR         []any        `json:"hdr"`
	Stock       []any        `json:"stock"`
}

var countryLabels = map[string]string{
	"CN": "中国大陆", "US": "美国", "JP": "日本", "KR": "韩国", "GB": "英国",
	"FR": "法国", "DE": "德国", "HK": "中国香港", "TW": "中国台湾", "IN": "印度",
	"IT": "意大利", "ES": "西班牙", "CA": "加拿大", "AU": "澳大利亚", "RU": "俄罗斯",
}

func (a *App) handleLibraryFacets(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok || !a.visibleOrNotFound(w, r, locale, p, libID) {
		if !ok {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": chi.URLParam(r, "library_id")}))
		}
		return
	}
	items, err := a.loadLibraryItems(ctx, libID, p.OwnerID(), wallIdentityConfirmed)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	genres := map[string]*facetValue{}
	countries := map[string]*facetValue{}
	decadeCount := map[string]int{}
	watch := map[string]int{"unwatched": 0, "unfinished": 0, "watching": 0, "played": 0, "favorite": 0}
	for i := range items {
		it := &items[i]
		var gs []map[string]any
		if json.Unmarshal([]byte(it.metadata.GenresRaw), &gs) == nil {
			for _, g := range gs {
				id := formatAnyNumber(g["id"])
				name, _ := g["name"].(string)
				if genres[id] == nil {
					genres[id] = &facetValue{Value: id, Label: name}
				}
				genres[id].Count++
			}
		}
		for _, c := range it.metadata.OriginCountries {
			code := strings.ToUpper(c)
			label := countryLabels[code]
			if label == "" {
				label = code
			}
			if countries[code] == nil {
				countries[code] = &facetValue{Value: code, Label: label}
			}
			countries[code].Count++
		}
		decadeCount[decadeOf(it.view.Year)]++
		played, pos, fav := buildItemFilterState(ctx, a, it, p.OwnerID())
		if !played && pos <= 0 {
			watch["unwatched"]++
		}
		if !played && pos > 0 {
			watch["unfinished"]++
			watch["watching"]++
		}
		if played {
			watch["played"]++
		}
		if fav {
			watch["favorite"]++
		}
	}
	genreList := make([]facetValue, 0, len(genres))
	for _, v := range genres {
		genreList = append(genreList, *v)
	}
	sort.Slice(genreList, func(i, j int) bool {
		if genreList[i].Count != genreList[j].Count {
			return genreList[i].Count > genreList[j].Count
		}
		return genreList[i].Value < genreList[j].Value
	})
	countryList := make([]facetValue, 0, len(countries))
	for _, v := range countries {
		countryList = append(countryList, *v)
	}
	sort.Slice(countryList, func(i, j int) bool {
		if countryList[i].Count != countryList[j].Count {
			return countryList[i].Count > countryList[j].Count
		}
		return countryList[i].Value < countryList[j].Value
	})
	decs := []facetValue{
		{Value: "2020s", Label: "2020s", Count: decadeCount["2020s"]},
		{Value: "2010s", Label: "2010s", Count: decadeCount["2010s"]},
		{Value: "2000s", Label: "2000s", Count: decadeCount["2000s"]},
		{Value: "1990s", Label: "1990s", Count: decadeCount["1990s"]},
		{Value: "earlier", Label: "更早", Count: decadeCount["earlier"]},
	}
	watchOrder := []struct{ value, label string }{
		{"unwatched", "未看"}, {"unfinished", "未看完"}, {"watching", "在看"},
		{"played", "已看完"}, {"favorite", "我收藏的"},
	}
	watchList := make([]facetValue, 0, len(watchOrder))
	for _, w := range watchOrder {
		watchList = append(watchList, facetValue{Value: w.value, Label: w.label, Count: watch[w.value]})
	}
	writeOK(w, libraryFacetsView{
		Total: len(items), Genres: genreList, Countries: countryList, Decades: decs,
		Watch: watchList, Ratings: []any{}, Runtimes: []any{}, Languages: []any{},
		Resolutions: []any{}, HDR: []any{}, Stock: []any{},
	}, "success")
}

type indexEntry struct {
	Initial string `json:"initial"`
	Count   int    `json:"count"`
	Offset  int    `json:"offset"`
}

func (a *App) handleLibraryItemIndex(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok || !a.visibleOrNotFound(w, r, locale, p, libID) {
		if !ok {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": chi.URLParam(r, "library_id")}))
		}
		return
	}
	rows, err := a.sortedTitleRows(ctx, libID, "asc", wallIdentityConfirmed)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	counts := map[string]int{}
	for _, row := range rows {
		counts[titleSortInitial(row.SortKey)]++
	}
	entries := make([]indexEntry, 0, 27)
	offset := 0
	for _, initial := range "ABCDEFGHIJKLMNOPQRSTUVWXYZ" {
		key := string(initial)
		if count := counts[key]; count > 0 {
			entries = append(entries, indexEntry{Initial: key, Count: count, Offset: offset})
			offset += count
		}
	}
	if count := counts["#"]; count > 0 {
		entries = append(entries, indexEntry{Initial: "#", Count: count, Offset: offset})
	}
	writeOK(w, entries, "success")
}
func (a *App) handleLibraryItemIDs(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok || !a.visibleOrNotFound(w, r, locale, p, libID) {
		if !ok {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": chi.URLParam(r, "library_id")}))
		}
		return
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT media_item_id FROM library_file
WHERE library_id = ? AND media_item_id IS NOT NULL AND ignored_at IS NULL ORDER BY media_item_id`, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = rows.Close() }()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		ids = append(ids, id)
	}
	writeOK(w, ids, "success")
}

type searchMatch struct {
	Type        string         `json:"type"`
	SourceField string         `json:"source_field"`
	MatchedName string         `json:"matched_name"`
	Label       string         `json:"label"`
	LabelKey    string         `json:"label_key"`
	LabelParams map[string]any `json:"label_params"`
	PersonID    any            `json:"person_id"`
}

type searchSuggestion struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Label       string `json:"label"`
	MediaItemID *int64 `json:"media_item_id"`
	PersonID    any    `json:"person_id"`
}

type searchResultItem struct {
	Item       itemView    `json:"item"`
	LibraryIDs []int64     `json:"library_ids"`
	Match      searchMatch `json:"match"`
}

type librarySearchView struct {
	Query        string             `json:"query"`
	PersonID     any                `json:"person_id"`
	Items        []searchResultItem `json:"items"`
	People       []any              `json:"people"`
	Suggestions  []searchSuggestion `json:"suggestions"`
	NextCursor   any                `json:"next_cursor"`
	IndexPending bool               `json:"index_pending"`
}

func compactLibrarySearch(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(value) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isASCIIString(s string) bool {
	for _, r := range s {
		if r > 127 {
			return false
		}
	}
	return true
}

func searchQueryTokens(query string) string {
	tokens := map[string]bool{}
	addHex := func(part string) {
		tokens["g"+hex.EncodeToString([]byte(part))] = true
	}
	words := []string{}
	var word strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(query)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			word.WriteRune(r)
		} else if word.Len() > 0 {
			words = append(words, word.String())
			word.Reset()
		}
	}
	if word.Len() > 0 {
		words = append(words, word.String())
	}
	for _, w := range words {
		runes := []rune(w)
		for i := 0; i < len(runes); {
			ascii := runes[i] < 128 && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]))
			j := i + 1
			for j < len(runes) {
				next := runes[j] < 128 && (unicode.IsLetter(runes[j]) || unicode.IsDigit(runes[j]))
				if next != ascii {
					break
				}
				j++
			}
			part := runes[i:j]
			if len(part) == 1 {
				addHex(string(part))
			} else {
				for k := 0; k+1 < len(part); k++ {
					addHex(string(part[k : k+2]))
				}
			}
			i = j
		}
	}
	if len(tokens) == 0 {
		return ""
	}
	list := make([]string, 0, len(tokens))
	for t := range tokens {
		list = append(list, t)
	}
	sort.Strings(list)
	return strings.Join(list, " AND ")
}

func searchFieldOrder(field string) int {
	switch field {
	case "title":
		return 0
	case "original_title":
		return 1
	case "english_title":
		return 2
	case "alias":
		return 3
	default:
		return 0
	}
}

type searchNameMatch struct {
	matchType string
	tier      int
	label     string
	labelKey  string
}

func matchSearchName(needle, norm, py, ini string) (searchNameMatch, bool) {
	type variant struct {
		value string
		kind  string
		tier  int
	}
	variants := []variant{
		{norm, "text", 0},
		{py, "pinyin", 1},
	}
	if ini != "" {
		variants = append(variants, variant{ini, "initials", 2})
	}
	labelFor := func(kind string) (string, string) {
		switch kind {
		case "pinyin":
			return "拼音匹配", "search.match.pinyin"
		case "initials":
			return "首字母匹配", "search.match.initials"
		default:
			return "名称匹配", "search.match.text"
		}
	}
	for _, v := range variants {
		if v.value != "" && needle == v.value {
			label, key := labelFor(v.kind)
			return searchNameMatch{v.kind + "_exact", v.tier, label, key}, true
		}
	}
	for _, v := range variants {
		if v.value != "" && strings.HasPrefix(v.value, needle) {
			label, key := labelFor(v.kind)
			return searchNameMatch{v.kind + "_prefix", 3 + v.tier, label, key}, true
		}
	}
	if len([]rune(needle)) >= 2 || !isASCIIString(needle) {
		for _, v := range variants {
			if v.value != "" && strings.Contains(v.value, needle) {
				label, key := labelFor(v.kind)
				return searchNameMatch{v.kind + "_contains", 6 + v.tier, label, key}, true
			}
		}
	}
	return searchNameMatch{}, false
}

func (a *App) searchVisibleLibraries(ctx context.Context, ids []int64, visible map[int64]bool) (map[int64][]int64, error) {
	out := map[int64][]int64{}
	for start := 0; start < len(ids); start += 400 {
		end := start + 400
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		query := `SELECT DISTINCT lf.media_item_id, lf.library_id FROM library_file lf
WHERE lf.media_item_id IN (` + playlistPlaceholders(len(chunk)) + `)
  AND lf.state = 'in_place' AND lf.unidentified_code IS NULL AND lf.ignored_at IS NULL
ORDER BY lf.media_item_id, lf.library_id`
		rows, err := a.DB.SQL.QueryContext(ctx, query, int64Args(chunk)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var itemID, libID int64
			if err := rows.Scan(&itemID, &libID); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if visible != nil && !visible[libID] {
				continue
			}
			libs := out[itemID]
			if len(libs) == 0 || libs[len(libs)-1] != libID {
				out[itemID] = append(libs, libID)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

func (a *App) handleSearchLibrary(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	rawQ := r.URL.Query().Get("q")
	if utf8.RuneCountInString(rawQ) > 100 {
		validationError(w, r, locale, []map[string]any{
			detail("string_too_long", []string{"query", "q"}, "String should have at most 100 characters", rawQ),
		})
		return
	}
	limit := 24
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		v, err := strconv.Atoi(rawLimit)
		if err != nil {
			validationError(w, r, locale, []map[string]any{
				detail("int_parsing", []string{"query", "limit"}, "Input should be a valid integer, unable to parse string as an integer", rawLimit),
			})
			return
		}
		if v < 1 {
			validationError(w, r, locale, []map[string]any{
				detail("greater_than_equal", []string{"query", "limit"}, "Input should be greater than or equal to 1", rawLimit),
			})
			return
		}
		if v > 100 {
			validationError(w, r, locale, []map[string]any{
				detail("less_than_equal", []string{"query", "limit"}, "Input should be less than or equal to 100", rawLimit),
			})
			return
		}
		limit = v
	}
	q := strings.TrimSpace(rawQ)
	needle := compactLibrarySearch(q)
	if needle == "" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.library.searchRequired", nil))
		return
	}
	hi := needle + "\U0010ffff"
	candidates := `SELECT document_id FROM library_search_name WHERE normalized >= ? AND normalized < ?
UNION SELECT document_id FROM library_search_name WHERE pinyin >= ? AND pinyin < ?
UNION SELECT document_id FROM library_search_name WHERE initials >= ? AND initials < ?`
	args := []any{needle, hi, needle, hi, needle, hi}
	if tokens := searchQueryTokens(q); tokens != "" && (utf8.RuneCountInString(needle) > 1 || !isASCIIString(needle)) {
		candidates += ` UNION SELECT rowid FROM library_search_fts WHERE name_tokens MATCH ?`
		args = append(args, tokens)
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
WITH candidates(document_id) AS (`+candidates+`)
SELECT d.entity_id, n.source_field, n.raw_name, n.normalized, n.pinyin, n.initials
FROM library_search_document d JOIN library_search_name n ON n.document_id = d.id
WHERE d.entity_kind = 'media' AND d.id IN (SELECT document_id FROM candidates)`, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	type hit struct {
		entityID int64
		match    searchMatch
		tier     int
		fieldOrd int
		normLen  int
	}
	best := map[int64]hit{}
	for rows.Next() {
		var entityID int64
		var sourceField, rawName, normalized, pinyin, initials string
		if err := rows.Scan(&entityID, &sourceField, &rawName, &normalized, &pinyin, &initials); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		nm, ok := matchSearchName(needle, compactLibrarySearch(normalized), compactLibrarySearch(pinyin), compactLibrarySearch(initials))
		if !ok {
			continue
		}
		h := hit{
			entityID: entityID,
			match: searchMatch{
				Type: nm.matchType, SourceField: sourceField, MatchedName: rawName,
				Label: nm.label, LabelKey: nm.labelKey, LabelParams: map[string]any{}, PersonID: nil,
			},
			tier: nm.tier, fieldOrd: searchFieldOrder(sourceField),
			normLen: utf8.RuneCountInString(compactLibrarySearch(normalized)),
		}
		prev, exists := best[entityID]
		if !exists || h.tier < prev.tier ||
			(h.tier == prev.tier && (h.fieldOrd < prev.fieldOrd ||
				(h.fieldOrd == prev.fieldOrd && (h.normLen < prev.normLen ||
					(h.normLen == prev.normLen && h.entityID < prev.entityID))))) {
			best[entityID] = h
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = rows.Close()
	hits := make([]hit, 0, len(best))
	for _, h := range best {
		hits = append(hits, h)
	}
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.tier != b.tier {
			return a.tier < b.tier
		}
		if a.fieldOrd != b.fieldOrd {
			return a.fieldOrd < b.fieldOrd
		}
		if a.normLen != b.normLen {
			return a.normLen < b.normLen
		}
		return a.entityID < b.entityID
	})
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	hitIDs := make([]int64, 0, len(hits))
	for _, h := range hits {
		hitIDs = append(hitIDs, h.entityID)
	}
	libsByItem, err := a.searchVisibleLibraries(ctx, hitIDs, visible)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	results := make([]searchResultItem, 0, limit)
	suggestions := make([]searchSuggestion, 0, limit)
	for _, h := range hits {
		if len(results) >= limit {
			break
		}
		libIDs := libsByItem[h.entityID]
		if len(libIDs) == 0 {
			continue
		}
		li, err := a.loadItem(ctx, libIDs[0], h.entityID, p.OwnerID())
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if li == nil {
			continue
		}
		// search view always reports is_favorite=false in the reference
		li.view.IsFavorite = false
		results = append(results, searchResultItem{Item: li.view, LibraryIDs: libIDs, Match: h.match})
		id := li.view.MediaItemID
		suggestions = append(suggestions, searchSuggestion{Type: "title", Text: li.view.Title, Label: h.match.Label, MediaItemID: &id, PersonID: nil})
	}
	if len(suggestions) > 5 {
		suggestions = suggestions[:5]
	}
	writeOK(w, librarySearchView{
		Query: q, PersonID: nil, Items: results, People: []any{}, Suggestions: suggestions,
		NextCursor: nil, IndexPending: false,
	}, "success")
}

// Keep imports used even when build tags vary.
var _ = settings.FormatAPITime
var _ = context.Background
