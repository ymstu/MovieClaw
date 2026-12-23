package httpapi

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

func (a *App) registerCollectionMediaRoutes(r chi.Router) {
	r.Get("/api/v1/collections/{collection_id}/cover", a.handleCollectionCover)
	r.Get("/api/v1/collections/{collection_id}/gallery", a.handleCollectionGallery)
	r.Get("/api/v1/collections/{collection_id}/series", a.handleCollectionSeries)
}

func collectionContainsID(ids []int64, target int64) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}

func (a *App) handleCollectionCover(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, ok := collectionPathID(w, r, locale, "collection_id")
	if !ok {
		return
	}
	widthParam, details := collectionParseIntQuery(r, "w", collectionIntPtr(1), collectionIntPtr(10000))
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	scope, err := a.collectionScopeFor(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, ok := a.collectionLoadForWrite(w, r, locale, scope, id, false, false)
	if !ok {
		return
	}
	limit := 4
	items, err := a.collectionResolveItems(ctx, row, scope, collectionQuery{limit: &limit})
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	ids := loadedItemIDs(items)
	if row.CoverItemID != nil && !collectionContainsID(ids, *row.CoverItemID) {
		chosen, err := a.collectionResolveItems(ctx, row, scope, collectionQuery{onlyItemID: row.CoverItemID})
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		ids = append(loadedItemIDs(chosen), ids...)
	}
	head := collectionCoverHead(row, ids, 4)
	posterFiles := map[int64]string{}
	if len(head) > 0 {
		rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT media_item_id, poster_file FROM media_metadata
WHERE media_item_id IN (`+playlistPlaceholders(len(head))+`) AND poster_file IS NOT NULL AND poster_file != ''`,
			int64Args(head)...)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		for rows.Next() {
			var itemID int64
			var rel string
			if err := rows.Scan(&itemID, &rel); err != nil {
				_ = rows.Close()
				writeAppError(w, r, locale, err)
				return
			}
			posterFiles[itemID] = rel
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		_ = rows.Close()
	}
	root := filepath.Join(a.Cfg.MetadataDir, "images")
	var posterPaths []string
	for _, itemID := range head {
		rel := posterFiles[itemID]
		if rel == "" {
			continue
		}
		target, ok := resolveUnderRoot(root, rel)
		if !ok {
			continue
		}
		if info, err := os.Stat(target); err == nil && info.Mode().IsRegular() {
			posterPaths = append(posterPaths, target)
		}
		if len(posterPaths) >= 4 {
			break
		}
	}
	if len(posterPaths) == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.collections.coverUnavailable", nil))
		return
	}
	key, err := collectionCoverKey(posterPaths)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	dir := filepath.Join(a.Cfg.MetadataDir, "library-covers")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	target := filepath.Join(dir, fmt.Sprintf("collection-%d-%s.jpg", row.ID, key))
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		if err := renderCollectionCover(posterPaths, target); err != nil {
			writeAppError(w, r, locale, apperr.NotFound("errors.collections.coverUnavailable", nil))
			return
		}
	} else if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	wVal := 0
	if widthParam != nil {
		wVal = *widthParam
	}
	etag := `"` + key + `"`
	if wVal > 0 {
		etag = fmt.Sprintf(`"%s-w%d"`, key, wVal)
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data, err := os.ReadFile(target)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if wVal > 0 {
		if variant, ok := collectionCoverVariant(data, wVal); ok {
			data = variant
		}
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func collectionCoverKey(paths []string) (string, error) {
	h := md5.New()
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			_, _ = fmt.Fprintf(h, "%s:gone;", p)
			continue
		}
		_, _ = fmt.Fprintf(h, "%s:%d;", p, info.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func renderCollectionCover(paths []string, target string) error {
	var sources []*image.RGBA
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		img, _, err := image.Decode(f)
		_ = f.Close()
		if err != nil {
			continue
		}
		sources = append(sources, imageToRGBA(img))
		if len(sources) >= 4 {
			break
		}
	}
	if len(sources) == 0 {
		return errors.New("no decodable posters")
	}
	const canvasW, canvasH = 1260, 600
	canvas := image.NewRGBA(image.Rect(0, 0, canvasW, canvasH))
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{C: color.RGBA{R: 8, G: 10, B: 16, A: 255}}, image.Point{}, draw.Src)
	posterW := int(math.Round(canvasW * 0.225))
	posterH := posterW * 3 / 2
	gap := int(math.Round(canvasW * 0.02))
	count := len(sources)
	rowW := count*posterW + (count-1)*gap
	x := (canvasW - rowW) / 2
	y := int(math.Round(canvasH * 0.045))
	for i, src := range sources {
		drawCoverImage(canvas, src, image.Rect(x+i*(posterW+gap), y, x+i*(posterW+gap)+posterW, y+posterH))
	}
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".collection-cover-*.jpg")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := jpeg.Encode(tmp, canvas, &jpeg.Options{Quality: 88}); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpName, target)
}

func collectionCoverVariant(data []byte, requestedWidth int) ([]byte, bool) {
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}
	widths := []int{160, 240, 360, 480, 720, 960, 1280, 1920, 2560, 3840}
	snapped := widths[len(widths)-1]
	for _, rung := range widths {
		if requestedWidth <= rung {
			snapped = rung
			break
		}
	}
	src := imageToRGBA(img)
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	if snapped >= sw {
		return nil, false
	}
	dh := int(math.Round(float64(sh) * float64(snapped) / float64(sw)))
	if dh < 1 {
		dh = 1
	}
	scaled := scaleRGBA(src, snapped, dh)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: 80}); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

func imageToRGBA(img image.Image) *image.RGBA {
	b := img.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Src)
	return dst
}

func scaleRGBA(src *image.RGBA, dw, dh int) *image.RGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	if sw == 0 || sh == 0 || dw == 0 || dh == 0 {
		return dst
	}
	for y := 0; y < dh; y++ {
		sy := (float64(y)+0.5)*float64(sh)/float64(dh) - 0.5
		if sy < 0 {
			sy = 0
		}
		if sy > float64(sh-1) {
			sy = float64(sh - 1)
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= sh {
			y1 = sh - 1
		}
		fy := sy - float64(y0)
		for x := 0; x < dw; x++ {
			sx := (float64(x)+0.5)*float64(sw)/float64(dw) - 0.5
			if sx < 0 {
				sx = 0
			}
			if sx > float64(sw-1) {
				sx = float64(sw - 1)
			}
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= sw {
				x1 = sw - 1
			}
			fx := sx - float64(x0)
			p00 := src.RGBAAt(x0, y0)
			p10 := src.RGBAAt(x1, y0)
			p01 := src.RGBAAt(x0, y1)
			p11 := src.RGBAAt(x1, y1)
			blend := func(c00, c10, c01, c11 uint8) uint8 {
				top := float64(c00)*(1-fx) + float64(c10)*fx
				bottom := float64(c01)*(1-fx) + float64(c11)*fx
				return uint8(math.Round(top*(1-fy) + bottom*fy))
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: blend(p00.R, p10.R, p01.R, p11.R),
				G: blend(p00.G, p10.G, p01.G, p11.G),
				B: blend(p00.B, p10.B, p01.B, p11.B),
				A: 255,
			})
		}
	}
	return dst
}

func drawCoverImage(dst *image.RGBA, src *image.RGBA, rect image.Rectangle) {
	dw, dh := rect.Dx(), rect.Dy()
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	if sw == 0 || sh == 0 || dw <= 0 || dh <= 0 {
		return
	}
	scale := math.Max(float64(dw)/float64(sw), float64(dh)/float64(sh))
	rw := int(math.Round(float64(sw) * scale))
	rh := int(math.Round(float64(sh) * scale))
	if rw < dw {
		rw = dw
	}
	if rh < dh {
		rh = dh
	}
	scaled := scaleRGBA(src, rw, rh)
	left := (rw - dw) / 2
	top := (rh - dh) / 2
	draw.Draw(dst, rect, scaled, image.Pt(left, top), draw.Src)
}

func (a *App) handleCollectionGallery(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, ok := collectionPathID(w, r, locale, "collection_id")
	if !ok {
		return
	}
	q, details := collectionParseListQuery(r)
	var limitPtr *int
	if v, d := collectionParseIntQuery(r, "limit", collectionIntPtr(1), collectionIntPtr(100)); len(d) > 0 {
		details = append(details, d...)
	} else if v != nil {
		limitPtr = v
	}
	var offsetPtr *int
	if v, d := collectionParseIntQuery(r, "offset", collectionIntPtr(0), nil); len(d) > 0 {
		details = append(details, d...)
	} else if v != nil {
		offsetPtr = v
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	limit := 24
	if limitPtr != nil {
		limit = *limitPtr
	}
	q.limit = &limit
	if offsetPtr != nil {
		q.offset = *offsetPtr
	}
	scope, err := a.collectionScopeFor(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, ok := a.collectionLoadForWrite(w, r, locale, scope, id, false, false)
	if !ok {
		return
	}
	items, err := a.collectionResolveItems(ctx, row, scope, q)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	page := loadedItemIDs(items)
	if len(page) == 0 {
		writeOK(w, []map[string]any{}, "success")
		return
	}
	landing := map[int64]int64{}
	if row.LibraryID != nil {
		for _, itemID := range page {
			landing[itemID] = *row.LibraryID
		}
	} else {
		landing, err = a.collectionLandingLibraries(ctx, page, scope.visible)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	filtered := make([]int64, 0, len(page))
	for _, itemID := range page {
		if _, ok := landing[itemID]; ok {
			filtered = append(filtered, itemID)
		}
	}
	if len(filtered) == 0 {
		writeOK(w, []map[string]any{}, "success")
		return
	}
	groups, err := a.buildFavoriteGalleryGroups(ctx, filtered, landing, scope.memberID, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, groups, "success")
}

type collectionSeriesPartView struct {
	TMDBID      int64   `json:"tmdb_id"`
	Title       string  `json:"title"`
	ReleaseDate *string `json:"release_date"`
	PosterURL   *string `json:"poster_url"`
	MediaItemID *int64  `json:"media_item_id"`
	Subscribed  bool    `json:"subscribed"`
}

type collectionSeriesView struct {
	SeriesName *string                    `json:"series_name"`
	OwnedCount int                        `json:"owned_count"`
	Total      int                        `json:"total"`
	ImageURL   *string                    `json:"image_url"`
	Parts      []collectionSeriesPartView `json:"parts"`
	Available  bool                       `json:"available"`
}

func collectionSeriesKey(row *collectionRow) string {
	if row == nil || row.Builtin == nil || !strings.HasPrefix(*row.Builtin, "series:") {
		return ""
	}
	body := strings.TrimPrefix(*row.Builtin, "series:")
	if idx := strings.LastIndex(body, ":"); idx >= 0 {
		body = body[:idx]
	}
	return body
}

func stringFromAny(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func partInt64(part map[string]any, key string) int64 {
	v, ok := pyIntValue(part[key])
	if !ok {
		return 0
	}
	return v
}

func partString(part map[string]any, key string) string {
	s, _ := part[key].(string)
	return s
}

func partReleaseSortKey(part map[string]any) string {
	if s := partString(part, "release_date"); s != "" {
		return s
	}
	return "9999-12-31"
}

func (a *App) collectionScrapeLanguage(ctx context.Context, libID *int64) string {
	global, err := scrapeconf.LoadScrape(ctx, a.Store)
	if err != nil {
		global = scrapeconf.DefaultScrapeSetting()
	}
	overrides := map[string]any{}
	if libID != nil {
		var raw sql.NullString
		if a.DB.SQL.QueryRowContext(ctx, `SELECT scrape_overrides FROM library WHERE id = ?`, *libID).Scan(&raw) == nil &&
			raw.Valid && strings.TrimSpace(raw.String) != "" {
			_ = json.Unmarshal([]byte(raw.String), &overrides)
		}
	}
	merged := scrapeconf.MergeForLibrary(global, overrides, scrapeconf.ItemScopedOverridable())
	return scrapeconf.EffectiveLanguage(merged)
}

func (a *App) collectionSeriesParts(ctx context.Context, row *collectionRow) ([]map[string]any, *string) {
	if row.SeriesParts != nil {
		var parts []map[string]any
		if err := json.Unmarshal([]byte(*row.SeriesParts), &parts); err != nil || parts == nil {
			parts = []map[string]any{}
		}
		return parts, row.SeriesImage
	}
	key := collectionSeriesKey(row)
	if key == "" || !strings.HasPrefix(key, "tmdb:") {
		return []map[string]any{}, nil
	}
	tmdbID := strings.TrimPrefix(key, "tmdb:")
	language := a.collectionScrapeLanguage(ctx, row.LibraryID)
	data, err := tmdb.New().GetJSON(ctx, "collection/"+tmdbID, map[string]string{"language": language})
	if err != nil {
		return []map[string]any{}, nil
	}
	rawParts, _ := data["parts"].([]any)
	parts := make([]map[string]any, 0, len(rawParts))
	for _, raw := range rawParts {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		tmdbPartID, ok := pyIntValue(m["id"])
		if !ok || tmdbPartID == 0 {
			continue
		}
		title := stringFromAny(m["title"])
		if title == "" {
			title = stringFromAny(m["name"])
		}
		if title == "" {
			continue
		}
		var releaseDate any
		if s := stringFromAny(m["release_date"]); s != "" {
			releaseDate = s
		}
		var posterPath any
		if s := stringFromAny(m["poster_path"]); s != "" {
			posterPath = s
		}
		parts = append(parts, map[string]any{
			"tmdb_id":      tmdbPartID,
			"title":        title,
			"release_date": releaseDate,
			"poster_path":  posterPath,
		})
	}
	sort.SliceStable(parts, func(i, j int) bool {
		ri, rj := partReleaseSortKey(parts[i]), partReleaseSortKey(parts[j])
		if ri != rj {
			return ri < rj
		}
		return partInt64(parts[i], "tmdb_id") < partInt64(parts[j], "tmdb_id")
	})
	var imagePtr *string
	if s := stringFromAny(data["poster_path"]); s != "" {
		imagePtr = &s
	}
	raw, err := json.Marshal(parts)
	if err == nil {
		var imageArg any
		if imagePtr != nil {
			imageArg = *imagePtr
		}
		now := settings.FormatDBTime(time.Now().UTC())
		if _, err := a.DB.SQL.ExecContext(ctx,
			`UPDATE collection SET series_parts = ?, series_image = ?, updated_at = ? WHERE id = ?`,
			string(raw), imageArg, now, row.ID); err == nil {
			s := string(raw)
			row.SeriesParts = &s
			row.SeriesImage = imagePtr
		}
	}
	return parts, imagePtr
}

func collectionISODate(raw string) *string {
	if raw == "" {
		return nil
	}
	if _, err := time.Parse("2006-01-02", raw); err != nil {
		return nil
	}
	v := raw
	return &v
}

func (a *App) handleCollectionSeries(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, ok := collectionPathID(w, r, locale, "collection_id")
	if !ok {
		return
	}
	scope, err := a.collectionScopeFor(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, ok := a.collectionLoadForWrite(w, r, locale, scope, id, false, false)
	if !ok {
		return
	}
	if !collectionIsSeries(row) {
		writeOK(w, collectionSeriesView{Parts: []collectionSeriesPartView{}, Available: false}, "success")
		return
	}
	parts, seriesImage := a.collectionSeriesParts(ctx, row)
	if len(parts) == 0 {
		name := row.Name
		writeOK(w, collectionSeriesView{SeriesName: &name, Parts: []collectionSeriesPartView{}, Available: false}, "success")
		return
	}
	tmdbIDs := make([]int64, 0, len(parts))
	seen := map[int64]bool{}
	for _, part := range parts {
		id := partInt64(part, "tmdb_id")
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		tmdbIDs = append(tmdbIDs, id)
	}
	sort.Slice(tmdbIDs, func(i, j int) bool { return tmdbIDs[i] < tmdbIDs[j] })
	owned := map[int64]int64{}
	tracked := map[int64]bool{}
	if len(tmdbIDs) > 0 {
		args := int64Args(tmdbIDs)
		query := `SELECT mi.tmdb_id, mi.id FROM media_item mi WHERE mi.kind = 'movie' AND mi.tmdb_id IN (` + playlistPlaceholders(len(tmdbIDs)) + `)`
		if row.LibraryID != nil {
			query += ` AND EXISTS (SELECT 1 FROM library_file lf WHERE lf.media_item_id = mi.id AND lf.library_id = ? AND lf.state != 'trashed')`
			args = append(args, *row.LibraryID)
		}
		rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		for rows.Next() {
			var tmdbID sql.NullInt64
			var itemID int64
			if err := rows.Scan(&tmdbID, &itemID); err != nil {
				_ = rows.Close()
				writeAppError(w, r, locale, err)
				return
			}
			if tmdbID.Valid {
				owned[tmdbID.Int64] = itemID
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		_ = rows.Close()
		tRows, err := a.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT mi.tmdb_id FROM media_item mi
JOIN subscription s ON s.media_item_id = mi.id
WHERE mi.tmdb_id IN (`+playlistPlaceholders(len(tmdbIDs))+`)`, int64Args(tmdbIDs)...)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		for tRows.Next() {
			var tmdbID sql.NullInt64
			if err := tRows.Scan(&tmdbID); err != nil {
				_ = tRows.Close()
				writeAppError(w, r, locale, err)
				return
			}
			if tmdbID.Valid {
				tracked[tmdbID.Int64] = true
			}
		}
		if err := tRows.Err(); err != nil {
			_ = tRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		_ = tRows.Close()
	}
	ownedFiles := map[int64]sql.NullString{}
	if len(owned) > 0 {
		ownedIDs := make([]int64, 0, len(owned))
		for _, itemID := range owned {
			ownedIDs = append(ownedIDs, itemID)
		}
		sort.Slice(ownedIDs, func(i, j int) bool { return ownedIDs[i] < ownedIDs[j] })
		rows, err := a.DB.SQL.QueryContext(ctx, `SELECT media_item_id, poster_file FROM media_metadata WHERE media_item_id IN (`+playlistPlaceholders(len(ownedIDs))+`)`, int64Args(ownedIDs)...)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		for rows.Next() {
			var itemID int64
			var poster sql.NullString
			if err := rows.Scan(&itemID, &poster); err != nil {
				_ = rows.Close()
				writeAppError(w, r, locale, err)
				return
			}
			ownedFiles[itemID] = poster
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		_ = rows.Close()
	}
	views := make([]collectionSeriesPartView, 0, len(parts))
	ownedCount := 0
	for _, part := range parts {
		tmdbPartID := partInt64(part, "tmdb_id")
		var posterURL *string
		if itemID, ok := owned[tmdbPartID]; ok {
			if poster := ownedFiles[itemID]; poster.Valid && poster.String != "" {
				posterURL = a.assetURL(poster)
			}
		}
		if posterURL == nil {
			if pp := partString(part, "poster_path"); pp != "" {
				posterURL = a.tmdbImageURLSized(pp, "w500")
			}
		}
		var mediaItemID *int64
		if itemID, ok := owned[tmdbPartID]; ok {
			v := itemID
			mediaItemID = &v
			ownedCount++
		}
		views = append(views, collectionSeriesPartView{
			TMDBID:      tmdbPartID,
			Title:       partString(part, "title"),
			ReleaseDate: collectionISODate(partString(part, "release_date")),
			PosterURL:   posterURL,
			MediaItemID: mediaItemID,
			Subscribed:  tracked[tmdbPartID],
		})
	}
	var imageURL *string
	if seriesImage != nil && *seriesImage != "" {
		imageURL = a.tmdbImageURLSized(*seriesImage, "w500")
	}
	name := row.Name
	writeOK(w, collectionSeriesView{
		SeriesName: &name,
		OwnedCount: ownedCount,
		Total:      len(views),
		ImageURL:   imageURL,
		Parts:      views,
		Available:  true,
	}, "success")
}
