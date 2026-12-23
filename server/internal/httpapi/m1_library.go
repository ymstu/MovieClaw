package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/library"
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
	OriginalLang    *string
	OriginCountries []string
	Studios         []string
	Directors       []string
	CastRaw         string
	VoteAverage     *float64
	ContentRating   *string
	Tagline         *string
}

type fileRecord struct {
	ID               int64
	FilePath         string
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
		var container, resolution, videoCodec, hdr, colorSpace, mediaSource, releaseGroup, source sql.NullString
		var bitDepth, dur, bitRate sql.NullInt64
		var frameRate sql.NullFloat64
		var mediaMan, local int64
		var missingSince, purgeAfter, origin, keptAt, audio, subtitles, chapters, chapterImages, externalSubs sql.NullString
		var state, created string
		var disc, trashContext sql.NullString
		var mtimeNS sql.NullInt64
		if err := rows.Scan(&f.ID, &f.FilePath, &f.SizeBytes, &container, &resolution, &videoCodec, &hdr,
			&bitDepth, &dur, &bitRate, &frameRate, &colorSpace, &mediaSource, &mediaMan, &releaseGroup,
			&source, &f.SeasonNumber, &f.EpisodeNumber, &state, &missingSince, &purgeAfter, &origin,
			&keptAt, &audio, &subtitles, &chapters, &chapterImages, &externalSubs, &mtimeNS, &created, &local, &disc, &trashContext); err != nil {
			return nil, err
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

func (a *App) libraryItemIDs(ctx context.Context, libID int64) ([]int64, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT media_item_id FROM library_file
WHERE library_id = ? AND media_item_id IS NOT NULL AND ignored_at IS NULL AND state != 'trashed'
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

func (a *App) loadItem(ctx context.Context, libID, itemID int64, ownerID int64) (*loadedItem, error) {
	row := a.DB.SQL.QueryRowContext(ctx, `
SELECT mi.id, mi.kind, mi.source, mi.tmdb_id, mi.title, mi.original_title, mi.english_title,
       mi.imdb_id, mi.douban_id, mi.year, mi.poster_path, mi.backdrop_path, mi.logo_path,
       mi.status, mi.created_at,
       mm.overview, mm.runtime_minutes, mm.release_date, mm.genres, mm.original_language,
       mm.origin_countries, mm.studios, mm.vote_average, mm.media_item_id IS NOT NULL,
       mm.poster_file, mm.backdrop_file, mm.logo_file, mm.poster_blur,
       mm.content_rating, mm.tagline, mm.poster_width, mm.poster_height, mm.updated_at
FROM media_item mi
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE mi.id = ? AND (
  EXISTS (SELECT 1 FROM library_file lf WHERE lf.library_id = ? AND lf.media_item_id = mi.id AND lf.ignored_at IS NULL)
)`, itemID, libID)
	var li loadedItem
	var kind, source, title, originalTitle, createdAt string
	var tmdbID, year sql.NullInt64
	var englishTitle, imdbID, doubanID, poster, backdrop, logo, status sql.NullString
	var overview, releaseDate, genres, originalLang, countries, studios sql.NullString
	var runtime sql.NullInt64
	var vote sql.NullFloat64
	var hasMetaInt int64
	var posterFile, backdropFile, logoFile, posterBlur sql.NullString
	var contentRating, tagline, metadataUpdatedAt sql.NullString
	var posterWidth, posterHeight sql.NullInt64
	err := row.Scan(&li.view.MediaItemID, &kind, &source, &tmdbID, &title, &originalTitle, &englishTitle,
		&imdbID, &doubanID, &year, &poster, &backdrop, &logo, &status, &createdAt,
		&overview, &runtime, &releaseDate, &genres, &originalLang, &countries, &studios, &vote, &hasMetaInt,
		&posterFile, &backdropFile, &logoFile, &posterBlur,
		&contentRating, &tagline, &posterWidth, &posterHeight, &metadataUpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	li.view.Kind = kind
	li.view.LibraryID = libID
	li.view.Source = source
	li.view.TMDBID = nullInt64Ptr(tmdbID)
	li.view.Title = title
	li.view.Year = nullInt(year)
	li.view.PosterURL = a.itemAssetURL(posterFile, nullStringVal(poster))
	li.view.BackdropURL = a.itemAssetURL(backdropFile, nullStringVal(backdrop))
	li.logoURL = a.assetURL(logoFile)
	li.view.PrimaryAspect = 0.6667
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
		OriginalLang:    nullStr(originalLang),
		OriginCountries: parseStringArray(nullStringVal(countries)),
		Studios:         parseStringArray(nullStringVal(studios)),
		VoteAverage:     nullFloat(vote),
		CastRaw:         "[]",
		ContentRating:   nullStr(contentRating),
		Tagline:         nullStr(tagline),
	}
	if strings.TrimSpace(li.metadata.GenresRaw) == "" {
		li.metadata.GenresRaw = "[]"
	}
	var chapterFlag int
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COALESCE(extract_chapter_images, 0) FROM library WHERE id = ?", libID).Scan(&chapterFlag)
	li.chapterImages = chapterFlag != 0
	files, err := a.loadFileRecords(ctx, libID, itemID)
	if err != nil {
		return nil, err
	}
	li.files = files
	li.view.FileCount = len(files)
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
	for s := range seasonSet {
		li.view.Seasons = append(li.view.Seasons, s)
	}
	sort.Ints(li.view.Seasons)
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
	if kind == "tv" {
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
		totalEp := 0
		if err := a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM media_episode WHERE media_item_id = ?", itemID).Scan(&totalEp); err != nil {
			totalEp = maxEp
		}
		if totalEp < maxEp {
			totalEp = maxEp
		}
		li.view.InventorySummary = &inventorySummary{
			SeasonCount: len(seasonSet), EpisodeCount: len(epSet), SeasonNumber: maxSeason,
			TotalEpisodeCount: totalEp, AllSeasonsOwned: len(seasonSet) > 0, AllEpisodesOwned: li.view.MissingCount == 0,
		}
		if status.Valid {
			switch status.String {
			case "Returning Series":
				v := "airing"
				li.view.AirStatus = &v
			case "Ended", "Canceled":
				v := "ended"
				li.view.AirStatus = &v
			}
		}
	}
	var fav int
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM playback_state WHERE member_id = ? AND media_item_id = ? AND is_favorite = 1", ownerID, itemID).Scan(&fav)
	li.view.IsFavorite = fav > 0
	return &li, nil
}

func nullStringVal(ns sql.NullString) string {
	if ns.Valid {
		return ns.String
	}
	return ""
}

func (a *App) loadLibraryItems(ctx context.Context, libID int64, ownerID int64) ([]loadedItem, error) {
	ids, err := a.libraryItemIDs(ctx, libID)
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
	items, err := a.loadLibraryItems(ctx, libID, p.OwnerID())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	filters := parseLibraryFilters(r)
	search := strings.TrimSpace(q.Get("q"))
	filtered := make([]loadedItem, 0, len(items))
	for i := range items {
		if matchLibraryFilters(ctx, a, &items[i], p.OwnerID(), filters, search) {
			filtered = append(filtered, items[i])
		}
	}
	sortLoadedItems(filtered, sortKey, order)
	offset := 0
	if v, ok := int64Param(q.Get("offset")); ok && v > 0 {
		offset = int(v)
	}
	limit := len(filtered)
	if raw := q.Get("limit"); raw != "" {
		v, _ := strconv.Atoi(raw)
		limit = v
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
	detail := buildItemDetail(li, libID)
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

func buildFileDetail(f *fileRecord) fileDetailView {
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
	var chapters any
	if f.ChaptersRaw != nil && strings.TrimSpace(*f.ChaptersRaw) != "" && *f.ChaptersRaw != "null" {
		var parsed any
		dec := json.NewDecoder(strings.NewReader(*f.ChaptersRaw))
		dec.UseNumber()
		if dec.Decode(&parsed) == nil {
			chapters = parsed
		}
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

func itemChaptersPending(li *loadedItem) bool {
	if !li.chapterImages {
		return false
	}
	for i := range li.files {
		f := &li.files[i]
		if f.State != "in_place" {
			continue
		}
		switch strings.ToLower(derefStr(f.Container)) {
		case "bluray", "dvd", "iso":
			continue
		}
		if strings.HasSuffix(strings.ToLower(f.FilePath), ".strm") {
			continue
		}
		if f.ChaptersRaw == nil || f.ChapterImagesRaw == nil {
			return true
		}
	}
	return false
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
	MediaItemID        int64            `json:"media_item_id"`
	Kind               string           `json:"kind"`
	Source             string           `json:"source"`
	TMDBID             *int64           `json:"tmdb_id"`
	IMDBID             *string          `json:"imdb_id"`
	DoubanID           *string          `json:"douban_id"`
	Title              string           `json:"title"`
	OriginalTitle      string           `json:"original_title"`
	EnglishTitle       *string          `json:"english_title"`
	ChineseTitle       *string          `json:"chinese_title"`
	Year               *int             `json:"year"`
	PosterURL          *string          `json:"poster_url"`
	BackdropURL        *string          `json:"backdrop_url"`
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

func buildItemDetail(li *loadedItem, libID int64) itemDetailView {
	files := make([]fileDetailView, 0, len(li.files))
	for i := range li.files {
		files = append(files, buildFileDetail(&li.files[i]))
	}
	genres := pythonGenres(li.metadata.GenresRaw)
	if genres == nil {
		genres = []string{}
	}
	directors := []string{}
	if li.metadata.Directors != nil {
		directors = li.metadata.Directors
	}
	detail := itemDetailView{
		MediaItemID: li.view.MediaItemID, Kind: li.view.Kind, Source: li.view.Source,
		TMDBID: li.view.TMDBID, IMDBID: li.imdbID, DoubanID: li.doubanID,
		Title: li.view.Title, OriginalTitle: li.originalTitle, EnglishTitle: li.englishTitle,
		ChineseTitle: nil, Year: li.view.Year, PosterURL: li.view.PosterURL,
		BackdropURL: li.view.BackdropURL, LogoURL: li.logoURL, PrimaryAspect: li.view.PrimaryAspect,
		LocalMeta: nil,
		EntryDirs: []any{}, Files: files, FileCount: li.view.FileCount,
		TotalSizeBytes: li.view.TotalSizeBytes, Seasons: li.view.Seasons,
		Scraping: false, ScrapingPhase: nil, ChaptersPending: itemChaptersPending(li),
		SeriesName: nil, SeriesCollectionID: nil, Collections: []any{},
		AirStatus: li.view.AirStatus,
	}
	if li.hasMetadata {
		detail.LocalMeta = &itemMetaView{
			Plot: li.metadata.Overview, Rating: nullAPIFloat(li.metadata.VoteAverage),
			RuntimeMinutes: li.metadata.RuntimeMinutes, Genres: genres,
			Directors: directors, DirectorCredits: []any{}, Actors: []any{},
			NFOName: "", Source: "db",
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
SELECT episode_number, name, overview, air_date, still_path
FROM media_episode WHERE media_item_id = ? AND season_number = ? ORDER BY episode_number`, itemID, seasonNumber)
	if err != nil {
		return resp, err
	}
	type epRow struct {
		number                   int
		name                     string
		overview, airDate, still *string
	}
	var eps []epRow
	for rows.Next() {
		var e epRow
		var name string
		var overview, airDate, still sql.NullString
		if err := rows.Scan(&e.number, &name, &overview, &airDate, &still); err != nil {
			_ = rows.Close()
			return resp, err
		}
		e.name = name
		e.overview = nullStr(overview)
		e.airDate = strPtrOrNil(apiDate(nullStringVal(airDate)))
		e.still = nullStr(still)
		eps = append(eps, e)
	}
	_ = rows.Close()
	for _, e := range eps {
		ev := libraryEpisodeView{EpisodeNumber: e.number, Name: e.name, Overview: e.overview, AirDate: e.airDate, StillURL: nil, FileIDs: []int64{}, SiteSeasonNote: nil}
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
		err = a.DB.SQL.QueryRowContext(ctx, `SELECT position_ms, played, play_count FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
			ownerID, itemID, seasonNumber, e.number).Scan(&pos, &playedInt, &count)
		if err == nil {
			ev.PositionMs = pos
			ev.Played = playedInt != 0
		}
		resp.Episodes = append(resp.Episodes, ev)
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
	items, err := a.loadLibraryItems(ctx, libID, p.OwnerID())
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
	items, err := a.loadLibraryItems(ctx, libID, p.OwnerID())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	counts := map[string]int{}
	var initialsOrder []string
	for _, it := range items {
		initial := ""
		var initials sql.NullString
		err := a.DB.SQL.QueryRowContext(ctx, `
SELECT n.initials FROM library_search_document d JOIN library_search_name n ON n.document_id = d.id
WHERE d.entity_kind = 'media' AND d.entity_id = ? ORDER BY n.id LIMIT 1`, it.view.MediaItemID).Scan(&initials)
		if err == nil && initials.Valid && initials.String != "" {
			initial = strings.ToUpper(string([]rune(initials.String)[:1]))
		} else if it.view.Title != "" {
			initial = strings.ToUpper(string([]rune(it.view.Title)[:1]))
		} else {
			initial = "#"
		}
		if counts[initial] == 0 {
			initialsOrder = append(initialsOrder, initial)
		}
		counts[initial]++
	}
	sort.Strings(initialsOrder)
	var entries []indexEntry
	offset := 0
	for _, init := range initialsOrder {
		entries = append(entries, indexEntry{Initial: init, Count: counts[init], Offset: offset})
		offset += counts[init]
	}
	if entries == nil {
		entries = []indexEntry{}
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
	}
	q := strings.TrimSpace(rawQ)
	needle := compactLibrarySearch(q)
	if needle == "" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.library.searchRequired", nil))
		return
	}
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	// Search matching names from the precomputed index.
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT d.entity_id, n.source_field, n.raw_name, n.normalized, n.pinyin, n.initials
FROM library_search_document d JOIN library_search_name n ON n.document_id = d.id
WHERE d.entity_kind = 'media'`)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	type nameRow struct {
		entityID                                           int64
		sourceField, rawName, normalized, pinyin, initials string
	}
	var names []nameRow
	for rows.Next() {
		var n nameRow
		if err := rows.Scan(&n.entityID, &n.sourceField, &n.rawName, &n.normalized, &n.pinyin, &n.initials); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		names = append(names, n)
	}
	_ = rows.Close()
	type hit struct {
		entityID int64
		match    searchMatch
	}
	var hits []hit
	seen := map[int64]bool{}
	for _, n := range names {
		if seen[n.entityID] {
			continue
		}
		norm := compactLibrarySearch(n.normalized)
		py := compactLibrarySearch(n.pinyin)
		ini := compactLibrarySearch(n.initials)
		matchType := ""
		switch {
		case norm == needle:
			matchType = "text_exact"
		case strings.HasPrefix(norm, needle):
			matchType = "text_prefix"
		case len([]rune(needle)) >= 2 && strings.Contains(norm, needle):
			matchType = "text_contains"
		case ini == needle:
			matchType = "initials_exact"
		case strings.HasPrefix(py, needle) || strings.HasPrefix(ini, needle):
			matchType = "pinyin_prefix"
		}
		if matchType == "" {
			continue
		}
		seen[n.entityID] = true
		label, key := "名称匹配", "search.match.text"
		switch matchType {
		case "initials_exact":
			label, key = "首字母匹配", "search.match.initials"
		case "pinyin_prefix":
			label, key = "拼音匹配", "search.match.pinyin"
		}
		hits = append(hits, hit{entityID: n.entityID, match: searchMatch{
			Type: matchType, SourceField: n.sourceField, MatchedName: n.rawName,
			Label: label, LabelKey: key, LabelParams: map[string]any{}, PersonID: nil,
		}})
	}
	results := make([]searchResultItem, 0, len(hits))
	suggestions := make([]searchSuggestion, 0, len(hits))
	// Find each item in its visible library (prefer first visible library).
	libs, err := a.Library.List(ctx, p, "", "visible")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for _, h := range hits {
		var libID int64
		var item *loadedItem
		for _, lv := range libs {
			if !visible[lv.ID] {
				continue
			}
			li, err := a.loadItem(ctx, lv.ID, h.entityID, p.OwnerID())
			if err != nil {
				writeAppError(w, r, locale, err)
				return
			}
			if li != nil {
				// search view always reports is_favorite=false in the reference
				li.view.IsFavorite = false
				item = li
				libID = lv.ID
				break
			}
		}
		if item == nil {
			continue
		}
		_ = libID
		results = append(results, searchResultItem{Item: item.view, LibraryIDs: []int64{item.view.LibraryID}, Match: h.match})
		id := item.view.MediaItemID
		suggestions = append(suggestions, searchSuggestion{Type: "title", Text: item.view.Title, Label: h.match.Label, MediaItemID: &id, PersonID: nil})
	}
	writeOK(w, librarySearchView{
		Query: q, PersonID: nil, Items: results, People: []any{}, Suggestions: suggestions,
		NextCursor: nil, IndexPending: false,
	}, "success")
}

// Keep imports used even when build tags vary.
var _ = settings.FormatAPITime
var _ = context.Background
