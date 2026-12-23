package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

var favoriteSortNaturalAsc = map[string]bool{
	"favorited_at": false,
	"title":        true,
	"added_at":     false,
	"release_date": false,
	"rating":       false,
	"runtime":      true,
	"size":         false,
	"last_played":  false,
}

func favoriteSortAscending(sortKey, order string) bool {
	if order == "" {
		return favoriteSortNaturalAsc[sortKey]
	}
	return order == "asc"
}

func (a *App) favoriteGalleryLanding(ctx context.Context, ids []int64, visible []int64) (map[int64]int64, error) {
	out := map[int64]int64{}
	if len(ids) == 0 || len(visible) == 0 {
		return out, nil
	}
	args := append(int64Args(ids), int64Args(visible)...)
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT lf.media_item_id, l.id FROM library_file lf
JOIN library l ON l.id = lf.library_id
WHERE lf.media_item_id IN (`+playlistPlaceholders(len(ids))+`)
  AND lf.state = 'in_place'
  AND l.id IN (`+playlistPlaceholders(len(visible))+`)
ORDER BY l.sort_order ASC, l.id ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var itemID, libID int64
		if err := rows.Scan(&itemID, &libID); err != nil {
			return nil, err
		}
		if _, ok := out[itemID]; !ok {
			out[itemID] = libID
		}
	}
	return out, rows.Err()
}

func idTieDir(ascending, naturalAsc bool) string {
	flipped := ascending != naturalAsc
	if flipped {
		return "ASC"
	}
	return "DESC"
}

func (a *App) sortFavoriteIDs(ctx context.Context, ids []int64, sortKey, order string, memberID int64, visible []int64) ([]int64, error) {
	if len(ids) == 0 {
		return ids, nil
	}
	ascending := favoriteSortAscending(sortKey, order)
	if sortKey == "title" || sortKey == "probing" {
		type titleRow struct {
			id    int64
			title string
		}
		rows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, title FROM media_item WHERE id IN (`+playlistPlaceholders(len(ids))+`)`, int64Args(ids)...)
		if err != nil {
			return nil, err
		}
		var list []titleRow
		for rows.Next() {
			var r titleRow
			if err := rows.Scan(&r.id, &r.title); err != nil {
				_ = rows.Close()
				return nil, err
			}
			list = append(list, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		sort.SliceStable(list, func(i, j int) bool {
			ti := strings.ToLower(strings.TrimSpace(list[i].title))
			tj := strings.ToLower(strings.TrimSpace(list[j].title))
			if ti != tj {
				return ti < tj
			}
			return list[i].id < list[j].id
		})
		ordered := make([]int64, 0, len(list))
		for _, r := range list {
			ordered = append(ordered, r.id)
		}
		if !ascending {
			for i, j := 0, len(ordered)-1; i < j; i, j = i+1, j-1 {
				ordered[i], ordered[j] = ordered[j], ordered[i]
			}
		}
		placed := map[int64]bool{}
		for _, id := range ordered {
			placed[id] = true
		}
		for _, id := range ids {
			if !placed[id] {
				ordered = append(ordered, id)
			}
		}
		return ordered, nil
	}

	idPlaceholders := playlistPlaceholders(len(ids))
	visPlaceholders := playlistPlaceholders(len(visible))
	scope := `lf.media_item_id IN (` + idPlaceholders + `) AND lf.state != 'trashed'`
	var args []any
	if sortKey == "last_played" {
		args = append(args, memberID)
	}
	args = append(args, int64Args(ids)...)
	if len(visible) > 0 {
		scope += ` AND lf.library_id IN (` + visPlaceholders + `)`
		args = append(args, int64Args(visible)...)
	} else {
		scope += ` AND 1 = 0`
	}
	dir := "DESC"
	if ascending {
		dir = "ASC"
	}
	var query string
	switch sortKey {
	case "added_at":
		idDir := "DESC"
		if ascending {
			idDir = "ASC"
		}
		query = `SELECT lf.media_item_id, MAX(lf.created_at) AS m FROM library_file lf WHERE ` + scope + ` GROUP BY lf.media_item_id ORDER BY m ` + dir + `, lf.media_item_id ` + idDir
	case "release_date":
		if ascending {
			query = `SELECT lf.media_item_id, MAX(mm.release_date) AS m FROM library_file lf
JOIN media_item mi ON mi.id = lf.media_item_id
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE ` + scope + ` GROUP BY lf.media_item_id
ORDER BY (m IS NULL) ASC, m ASC, MAX(mi.year) ASC, MAX(mi.title) ASC, lf.media_item_id ASC`
		} else {
			query = `SELECT lf.media_item_id, MAX(mm.release_date) AS m FROM library_file lf
JOIN media_item mi ON mi.id = lf.media_item_id
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE ` + scope + ` GROUP BY lf.media_item_id
ORDER BY m DESC, MAX(mi.year) DESC, MAX(mi.title) DESC, lf.media_item_id DESC`
		}
	case "rating":
		query = `SELECT lf.media_item_id, MAX(mm.vote_average) AS m FROM library_file lf
JOIN media_item mi ON mi.id = lf.media_item_id
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE ` + scope + ` GROUP BY lf.media_item_id ORDER BY (m IS NULL) ASC, m ` + dir + `, lf.media_item_id ` + idTieDir(ascending, false)
	case "runtime":
		query = `SELECT lf.media_item_id, MAX(mm.runtime_minutes) AS m FROM library_file lf
JOIN media_item mi ON mi.id = lf.media_item_id
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE ` + scope + ` GROUP BY lf.media_item_id ORDER BY (m IS NULL) ASC, m ` + dir + `, lf.media_item_id ` + idTieDir(ascending, true)
	case "size":
		query = `SELECT lf.media_item_id, SUM(lf.size_bytes) AS m FROM library_file lf
WHERE ` + scope + ` GROUP BY lf.media_item_id ORDER BY (m IS NULL) ASC, m ` + dir + `, lf.media_item_id ` + idTieDir(ascending, false)
	default: // last_played
		query = `SELECT lf.media_item_id, MAX((SELECT MAX(ps.last_played_at) FROM playback_state ps WHERE ps.media_item_id = lf.media_item_id AND ps.member_id = ?)) AS m
FROM library_file lf WHERE ` + scope + ` GROUP BY lf.media_item_id
ORDER BY (m IS NULL) ASC, m ` + dir + `, lf.media_item_id ` + idTieDir(ascending, false)
	}
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var ordered []int64
	for rows.Next() {
		var id int64
		var measure sql.NullString
		if err := rows.Scan(&id, &measure); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ordered = append(ordered, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	placed := map[int64]bool{}
	for _, id := range ordered {
		placed[id] = true
	}
	for _, id := range ids {
		if !placed[id] {
			ordered = append(ordered, id)
		}
	}
	return ordered, nil
}

type galleryItem struct {
	ID           int64
	Kind         string
	Title        string
	Year         sql.NullInt64
	PosterPath   sql.NullString
	BackdropPath sql.NullString
	Source       string
}

type galleryFile struct {
	ID              int64
	LibraryID       int64
	Season          int64
	Episode         int64
	DurationSeconds sql.NullInt64
	Chapters        sql.NullString
	ChapterImages   sql.NullString
}

type galleryChapter struct {
	Index   int
	StartMs int64
	Title   string
}

func gallerySynthCount(durationSeconds *int64) int {
	if durationSeconds == nil || *durationSeconds <= 0 {
		return 0
	}
	d := *durationSeconds
	switch {
	case d < 90:
		return 0
	case d < 10*60:
		return 3
	case d < 40*60:
		return 6
	case d < 90*60:
		return 8
	case d < 180*60:
		return 10
	default:
		return 12
	}
}

func galleryEffectiveChapters(embedded []map[string]any, durationSeconds *int64) []galleryChapter {
	type embeddedChapter struct {
		start int64
		title string
	}
	rows := make([]embeddedChapter, 0, len(embedded))
	for _, c := range embedded {
		raw, ok := c["start_ms"]
		if !ok {
			continue
		}
		start, ok := pyIntValue(raw)
		if !ok {
			continue
		}
		if durationSeconds != nil && *durationSeconds != 0 && start >= *durationSeconds*1000 {
			continue
		}
		title := ""
		if s, ok := c["title"].(string); ok && s != "" {
			title = s
		}
		rows = append(rows, embeddedChapter{start: start, title: title})
	}
	if len(rows) < 2 {
		count := gallerySynthCount(durationSeconds)
		if count == 0 {
			return nil
		}
		totalMs := *durationSeconds * 1000
		out := make([]galleryChapter, 0, count)
		for i := 0; i < count; i++ {
			start := int64(float64(totalMs) * (0.06 + 0.88*float64(i)/float64(count-1)))
			out = append(out, galleryChapter{Index: i, StartMs: start})
		}
		return out
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].start < rows[j].start })
	out := make([]galleryChapter, 0, len(rows))
	for i, row := range rows {
		out = append(out, galleryChapter{Index: i, StartMs: row.start, Title: row.title})
	}
	return out
}

func galleryChapterImageMap(raw sql.NullString) map[int64]map[string]any {
	out := map[int64]map[string]any{}
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return out
	}
	var arr []any
	if json.Unmarshal([]byte(raw.String), &arr) != nil {
		return out
	}
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		startRaw, ok := m["start_ms"]
		if !ok || !pyTruthy(m["image"]) {
			continue
		}
		start, ok := pyIntValue(startRaw)
		if !ok {
			continue
		}
		out[start] = m
	}
	return out
}

func decodeJSONMaps(raw sql.NullString) []map[string]any {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	var arr []any
	if json.Unmarshal([]byte(raw.String), &arr) != nil {
		return nil
	}
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func (a *App) handlePlaybackFavoritesGallery(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	q := r.URL.Query()
	limitParam, d1 := parseHistoryQueryInt(q, "limit", 1, 100)
	offsetParam, d2 := parseHistoryQueryInt(q, "offset", 0, 0)
	details := append([]map[string]any{}, d1...)
	details = append(details, d2...)
	sortKey := strings.TrimSpace(q.Get("sort"))
	if sortKey == "" {
		sortKey = "favorited_at"
	}
	if _, valid := favoriteSortNaturalAsc[sortKey]; !valid || sortKey == "probing" {
		details = append(details, detail("literal_error", []string{"query", "sort"}, "Input should be 'favorited_at', 'title', 'added_at', 'release_date', 'rating', 'runtime', 'size' or 'last_played'", sortKey))
	}
	order := strings.TrimSpace(q.Get("order"))
	if order != "" && order != "asc" && order != "desc" {
		details = append(details, detail("literal_error", []string{"query", "order"}, "Input should be 'asc' or 'desc'", order))
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	limit := int64(24)
	if limitParam != nil {
		limit = *limitParam
	}
	offset := int64(0)
	if offsetParam != nil {
		offset = *offsetParam
	}
	visibleSet, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(visibleSet) == 0 {
		writeOK(w, []map[string]any{}, "success")
		return
	}
	visible := make([]int64, 0, len(visibleSet))
	for id := range visibleSet {
		visible = append(visible, id)
	}
	sort.Slice(visible, func(i, j int) bool { return visible[i] < visible[j] })
	memberID := p.OwnerID()

	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT media_item_id FROM playback_state
WHERE member_id = ? AND is_favorite = 1
ORDER BY (favorited_at IS NULL) ASC, favorited_at DESC, id DESC`, memberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	seen := map[int64]bool{}
	var latest []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		if !seen[id] {
			seen[id] = true
			latest = append(latest, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = rows.Close()
	if len(latest) == 0 {
		writeOK(w, []map[string]any{}, "success")
		return
	}
	landing, err := a.favoriteGalleryLanding(ctx, latest, visible)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	ordered := make([]int64, 0, len(latest))
	for _, id := range latest {
		if _, ok := landing[id]; ok {
			ordered = append(ordered, id)
		}
	}
	if len(ordered) == 0 {
		writeOK(w, []map[string]any{}, "success")
		return
	}
	if sortKey != "favorited_at" {
		ordered, err = a.sortFavoriteIDs(ctx, ordered, sortKey, order, memberID, visible)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	} else if order == "asc" {
		for i, j := 0, len(ordered)-1; i < j; i, j = i+1, j-1 {
			ordered[i], ordered[j] = ordered[j], ordered[i]
		}
	}
	start := int(offset)
	if start > len(ordered) {
		start = len(ordered)
	}
	end := start + int(limit)
	if end > len(ordered) {
		end = len(ordered)
	}
	page := ordered[start:end]
	if len(page) == 0 {
		writeOK(w, []map[string]any{}, "success")
		return
	}
	groups, err := a.buildFavoriteGalleryGroups(ctx, page, landing, memberID, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, groups, "success")
}

func (a *App) buildFavoriteGalleryGroups(ctx context.Context, page []int64, landing map[int64]int64, memberID int64, locale string) ([]map[string]any, error) {
	items := map[int64]galleryItem{}
	itemRows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, kind, title, year, poster_path, backdrop_path, source FROM media_item WHERE id IN (`+playlistPlaceholders(len(page))+`)`, int64Args(page)...)
	if err != nil {
		return nil, err
	}
	for itemRows.Next() {
		var it galleryItem
		if err := itemRows.Scan(&it.ID, &it.Kind, &it.Title, &it.Year, &it.PosterPath, &it.BackdropPath, &it.Source); err != nil {
			_ = itemRows.Close()
			return nil, err
		}
		items[it.ID] = it
	}
	if err := itemRows.Err(); err != nil {
		_ = itemRows.Close()
		return nil, err
	}
	_ = itemRows.Close()

	favoriteIDs := map[int64]bool{}
	favRows, err := a.DB.SQL.QueryContext(ctx, `SELECT ps.media_item_id, mi.kind, ps.season_number, ps.episode_number
FROM playback_state ps JOIN media_item mi ON mi.id = ps.media_item_id
WHERE ps.member_id = ? AND ps.is_favorite = 1 AND ps.media_item_id IN (`+playlistPlaceholders(len(page))+`)`, append([]any{memberID}, int64Args(page)...)...)
	if err != nil {
		return nil, err
	}
	for favRows.Next() {
		var id, season, episode int64
		var kind string
		if err := favRows.Scan(&id, &kind, &season, &episode); err != nil {
			_ = favRows.Close()
			return nil, err
		}
		if kind == "tv" {
			if season == -1 && episode == -1 {
				favoriteIDs[id] = true
			}
		} else if season == 0 && episode == 0 {
			favoriteIDs[id] = true
		}
	}
	if err := favRows.Err(); err != nil {
		_ = favRows.Close()
		return nil, err
	}
	_ = favRows.Close()

	type metaRow struct {
		PosterFile   sql.NullString
		PosterWidth  sql.NullInt64
		PosterHeight sql.NullInt64
		BackdropFile sql.NullString
	}
	meta := map[int64]metaRow{}
	metaRows, err := a.DB.SQL.QueryContext(ctx, `SELECT media_item_id, poster_file, poster_width, poster_height, backdrop_file FROM media_metadata WHERE media_item_id IN (`+playlistPlaceholders(len(page))+`)`, int64Args(page)...)
	if err != nil {
		return nil, err
	}
	for metaRows.Next() {
		var id int64
		var r metaRow
		if err := metaRows.Scan(&id, &r.PosterFile, &r.PosterWidth, &r.PosterHeight, &r.BackdropFile); err != nil {
			_ = metaRows.Close()
			return nil, err
		}
		meta[id] = r
	}
	if err := metaRows.Err(); err != nil {
		_ = metaRows.Close()
		return nil, err
	}
	_ = metaRows.Close()

	libSet := map[int64]bool{}
	for _, id := range page {
		if lib, ok := landing[id]; ok {
			libSet[lib] = true
		}
	}
	libs := make([]int64, 0, len(libSet))
	for id := range libSet {
		libs = append(libs, id)
	}
	sort.Slice(libs, func(i, j int) bool { return libs[i] < libs[j] })
	filesByItem := map[int64][]galleryFile{}
	if len(libs) > 0 {
		args := append(int64Args(libs), int64Args(page)...)
		fileRows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, media_item_id, library_id, season_number, episode_number, duration_seconds, chapters, chapter_images
FROM library_file
WHERE state = 'in_place' AND library_id IN (`+playlistPlaceholders(len(libs))+`) AND media_item_id IN (`+playlistPlaceholders(len(page))+`)
ORDER BY season_number, episode_number, id`, args...)
		if err != nil {
			return nil, err
		}
		for fileRows.Next() {
			var f galleryFile
			var itemID int64
			if err := fileRows.Scan(&f.ID, &itemID, &f.LibraryID, &f.Season, &f.Episode, &f.DurationSeconds, &f.Chapters, &f.ChapterImages); err != nil {
				_ = fileRows.Close()
				return nil, err
			}
			if landing[itemID] == f.LibraryID {
				filesByItem[itemID] = append(filesByItem[itemID], f)
			}
		}
		if err := fileRows.Err(); err != nil {
			_ = fileRows.Close()
			return nil, err
		}
		_ = fileRows.Close()
	}

	chapterLibraries := map[int64]bool{}
	if len(libs) > 0 {
		chRows, err := a.DB.SQL.QueryContext(ctx, `SELECT id FROM library WHERE extract_chapter_images = 1 AND id IN (`+playlistPlaceholders(len(libs))+`)`, int64Args(libs)...)
		if err != nil {
			return nil, err
		}
		for chRows.Next() {
			var id int64
			if err := chRows.Scan(&id); err != nil {
				_ = chRows.Close()
				return nil, err
			}
			chapterLibraries[id] = true
		}
		if err := chRows.Err(); err != nil {
			_ = chRows.Close()
			return nil, err
		}
		_ = chRows.Close()
	}

	tvIDs := []int64{}
	for _, id := range page {
		if it, ok := items[id]; ok && it.Kind == "tv" {
			tvIDs = append(tvIDs, id)
		}
	}
	type stillInfo struct {
		url  string
		name string
	}
	stills := map[playbackUnitKey]stillInfo{}
	if len(tvIDs) > 0 {
		stRows, err := a.DB.SQL.QueryContext(ctx, `SELECT media_item_id, season_number, episode_number, name, still_file, still_path FROM media_episode WHERE media_item_id IN (`+playlistPlaceholders(len(tvIDs))+`)`, int64Args(tvIDs)...)
		if err != nil {
			return nil, err
		}
		for stRows.Next() {
			var itemID, season, episode int64
			var name string
			var stillFile, stillPath sql.NullString
			if err := stRows.Scan(&itemID, &season, &episode, &name, &stillFile, &stillPath); err != nil {
				_ = stRows.Close()
				return nil, err
			}
			var url *string
			if stillFile.Valid && strings.TrimSpace(stillFile.String) != "" {
				url = a.assetURL(stillFile)
			} else if stillPath.Valid && strings.TrimSpace(stillPath.String) != "" {
				url = a.tmdbImageURLSized(stillPath.String, "original")
			}
			if url == nil {
				continue
			}
			stills[playbackUnitKey{ItemID: itemID, Season: season, Episode: episode}] = stillInfo{url: *url, name: strings.TrimSpace(name)}
		}
		if err := stRows.Err(); err != nil {
			_ = stRows.Close()
			return nil, err
		}
		_ = stRows.Close()
	}

	groups := make([]map[string]any, 0, len(page))
	for _, itemID := range page {
		it, ok := items[itemID]
		if !ok {
			continue
		}
		mr := meta[itemID]
		images := []map[string]any{}
		posterURL := a.assetURL(mr.PosterFile)
		if posterURL == nil {
			posterURL = a.tmdbImageURLSized(it.PosterPath.String, "original")
		}
		if posterURL != nil {
			aspect := roundFloat(2.0/3.0, 4)
			if mr.PosterWidth.Valid && mr.PosterHeight.Valid && mr.PosterWidth.Int64 != 0 && mr.PosterHeight.Int64 != 0 {
				aspect = roundFloat(float64(mr.PosterWidth.Int64)/float64(mr.PosterHeight.Int64), 4)
			} else if it.Source != "tmdb" {
				aspect = roundFloat(16.0/9.0, 4)
			}
			images = append(images, map[string]any{
				"kind": "poster", "url": *posterURL, "aspect": aspect,
				"label":  i18n.T(locale, "library.gallery.poster", nil),
				"season": nil, "episode": nil, "t_seconds": nil,
			})
		}
		backdropURL := a.assetURL(mr.BackdropFile)
		if backdropURL == nil {
			backdropURL = a.tmdbImageURLSized(it.BackdropPath.String, "original")
		}
		if backdropURL != nil {
			images = append(images, map[string]any{
				"kind": "backdrop", "url": *backdropURL, "aspect": roundFloat(16.0/9.0, 4),
				"label":  i18n.T(locale, "library.gallery.backdrop", nil),
				"season": nil, "episode": nil, "t_seconds": nil,
			})
		}
		isTV := it.Kind == "tv"
		showChapters := chapterLibraries[landing[itemID]]
		seenUnits := map[[2]int64]bool{}
		for _, f := range filesByItem[itemID] {
			if isTV && !seenUnits[[2]int64{f.Season, f.Episode}] {
				seenUnits[[2]int64{f.Season, f.Episode}] = true
				if still, ok := stills[playbackUnitKey{ItemID: itemID, Season: f.Season, Episode: f.Episode}]; ok {
					nameArg := "no"
					if still.name != "" {
						nameArg = "yes"
					}
					images = append(images, map[string]any{
						"kind": "still", "url": still.url, "aspect": roundFloat(16.0/9.0, 4),
						"label": i18n.T(locale, "library.gallery.episode", map[string]any{
							"episode": f.Episode, "name": nameArg, "title": still.name,
						}),
						"season": f.Season, "episode": f.Episode, "t_seconds": nil,
					})
				}
			}
			if !f.Chapters.Valid || !showChapters {
				continue
			}
			var durPtr *int64
			if f.DurationSeconds.Valid {
				v := f.DurationSeconds.Int64
				durPtr = &v
			}
			embedded := decodeJSONMaps(f.Chapters)
			imageMap := galleryChapterImageMap(f.ChapterImages)
			for _, chapter := range galleryEffectiveChapters(embedded, durPtr) {
				entry, ok := imageMap[chapter.StartMs]
				if !ok {
					continue
				}
				rel, _ := entry["image"].(string)
				if rel == "" {
					continue
				}
				tSeconds := float64(chapter.StartMs) / 1000
				if frameRaw, has := entry["frame_ms"]; has {
					switch frameRaw.(type) {
					case float64, json.Number, int, int64:
						if ms, ok := pyIntValue(frameRaw); ok {
							tSeconds = float64(ms) / 1000
						}
					}
				}
				label := chapter.Title
				if label == "" {
					label = i18n.T(locale, "library.gallery.chapter", map[string]any{"index": chapter.Index + 1})
				}
				var seasonArg, episodeArg any
				if isTV {
					seasonArg, episodeArg = f.Season, f.Episode
				}
				url := a.assetURL(sql.NullString{String: rel, Valid: true})
				if url == nil {
					continue
				}
				images = append(images, map[string]any{
					"kind": "chapter", "url": *url, "aspect": roundFloat(16.0/9.0, 4),
					"label": label, "season": seasonArg, "episode": episodeArg, "t_seconds": tSeconds,
				})
			}
		}
		var year any
		if it.Year.Valid {
			year = it.Year.Int64
		}
		groups = append(groups, map[string]any{
			"media_item_id": itemID,
			"library_id":    landing[itemID],
			"kind":          it.Kind,
			"title":         it.Title,
			"year":          year,
			"is_favorite":   favoriteIDs[itemID],
			"images":        images,
		})
	}
	return groups, nil
}
