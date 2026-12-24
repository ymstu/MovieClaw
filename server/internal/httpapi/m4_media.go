package httpapi

import (
	"context"
	"database/sql"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
)

var m4ImageExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true,
	".gif": true, ".bmp": true, ".avif": true,
}

var m4ArtExts = []string{".jpg", ".jpeg", ".png", ".webp"}

type m4FileRow struct {
	ID               int64
	LibraryID        *int64
	MediaItemID      *int64
	FilePath         string
	State            string
	SizeBytes        int64
	Container        *string
	DurationSeconds  *int
	AudioStreamsRaw  string
	AudioValid       bool
	SubtitleStreams  string
	SubtitleValid    bool
	ExternalSubsRaw  string
	ChaptersRaw      *string
	ChapterImagesRaw *string
	FileMtimeNS      *int64
}

func (a *App) m4LoadFile(ctx context.Context, fileID int64) (*m4FileRow, error) {
	row := a.DB.SQL.QueryRowContext(ctx, `
SELECT id, library_id, media_item_id, file_path, state, size_bytes, container,
       duration_seconds, audio_streams, subtitle_streams, external_subtitles,
       chapters, chapter_images, file_mtime_ns
FROM library_file WHERE id = ?`, fileID)
	var f m4FileRow
	var libID, itemID, dur, mtime sql.NullInt64
	var container, audio, subs, ext, chapters, chapterImages sql.NullString
	err := row.Scan(&f.ID, &libID, &itemID, &f.FilePath, &f.State, &f.SizeBytes, &container,
		&dur, &audio, &subs, &ext, &chapters, &chapterImages, &mtime)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f.LibraryID = nullInt64Ptr(libID)
	f.MediaItemID = nullInt64Ptr(itemID)
	f.Container = nullStr(container)
	f.DurationSeconds = nullInt(dur)
	f.AudioValid = audio.Valid
	f.AudioStreamsRaw = audio.String
	f.SubtitleValid = subs.Valid
	f.SubtitleStreams = subs.String
	f.ExternalSubsRaw = ext.String
	f.ChaptersRaw = nullStr(chapters)
	f.ChapterImagesRaw = nullStr(chapterImages)
	f.FileMtimeNS = nullInt64Ptr(mtime)
	return &f, nil
}

func (a *App) registerM4MediaRoutes(r chi.Router) {
	r.Get("/api/v1/libraries/files/{file_id}/original", a.handleMediaFileOriginal)
	r.Get("/api/v1/libraries/files/{file_id}/thumb", a.handleMediaFileThumb)
	r.Get("/api/v1/libraries/files/{file_id}/subtitles/preview", a.handleSubtitlePreview)
	r.Delete("/api/v1/libraries/files/{file_id}/subtitles", a.handleSubtitleDelete)
	r.Post("/api/v1/libraries/files/{file_id}/subtitles/timing-calibration", a.handleSubtitleCalibrate)
	r.Get("/api/v1/libraries/{library_id}/items/{media_item_id}/segments", a.handleItemSegments)
	r.Get("/api/v1/libraries/{library_id}/items/{media_item_id}/relations", a.handleItemRelations)
	r.Post("/api/v1/libraries/{library_id}/chapter-images", a.handleLibraryChapterImages)
	r.Post("/api/v1/libraries/{library_id}/items/{media_item_id}/chapter-images", a.handleItemChapterImages)
	r.Get("/api/v1/images/proxy", a.handleImageProxy)
	r.Get("/api/v1/images/assets/*", a.handleImageAsset)
	r.Get("/api/v1/images/people/*", a.handleImagePerson)
}

func (a *App) m4LibraryVisible(ctx context.Context, p *auth.Principal, libID int64) (bool, error) {
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		return false, err
	}
	return visible[libID], nil
}

func (a *App) m4ItemVisible(ctx context.Context, p *auth.Principal, itemID int64) (bool, error) {
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		return false, err
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT library_id FROM library_file
WHERE media_item_id = ? AND library_id IS NOT NULL`, itemID)
	if err != nil {
		return false, err
	}
	libs := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return false, err
		}
		libs[id] = true
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if len(libs) == 0 {
		var scrape sql.NullInt64
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT scrape_library_id FROM media_item WHERE id = ?`, itemID).Scan(&scrape)
		if err == sql.ErrNoRows || (err == nil && !scrape.Valid) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		libs[scrape.Int64] = true
	}
	for id := range libs {
		if visible[id] {
			return true, nil
		}
	}
	return false, nil
}

func (a *App) m4CheckFileVisibility(w http.ResponseWriter, r *http.Request, locale string, p *auth.Principal, f *m4FileRow, missingKey string) bool {
	if f.LibraryID == nil {
		return true
	}
	ok, err := a.m4LibraryVisible(r.Context(), p, *f.LibraryID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return false
	}
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound(missingKey, map[string]any{"id": *f.LibraryID}))
		return false
	}
	return true
}

func serveLocalFile(w http.ResponseWriter, r *http.Request, path, mediaType, cacheControl, disposition string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	if disposition != "" {
		w.Header().Set("Content-Disposition", disposition)
	}
	if mediaType == "" {
		mediaType = mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
	}
	w.Header().Set("Content-Type", mediaType)
	http.ServeContent(w, r, filepath.Base(path), info.ModTime(), f)
	return true
}

func (a *App) handleMediaFileOriginal(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.imageRecordMissing", nil))
		return
	}
	f, err := a.m4LoadFile(r.Context(), fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if f == nil || !m4ImageExts[strings.ToLower(filepath.Ext(f.FilePath))] {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.imageRecordMissing", nil))
		return
	}
	if !a.m4CheckFileVisibility(w, r, locale, p, f, "errors.library.configMissing") {
		return
	}
	if !m4IsRegularFile(f.FilePath) {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.imageMissing", nil))
		return
	}
	download := parseLooseBool(r.URL.Query().Get("download"))
	disposition := ""
	if download {
		disposition = "attachment; filename*=UTF-8''" + url.PathEscape(filepath.Base(f.FilePath))
	}
	if !serveLocalFile(w, r, f.FilePath, "", "private, max-age=3600", disposition) {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.imageMissing", nil))
	}
}

func parseLooseBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func m4IsRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func m4FindEpisodeThumb(videoPath string) (string, bool) {
	dir := filepath.Dir(videoPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	byLower := map[string]string{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		byLower[strings.ToLower(entry.Name())] = filepath.Join(dir, entry.Name())
	}
	stem := strings.ToLower(strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath)))
	for _, ext := range m4ArtExts {
		if found, ok := byLower[stem+"-thumb"+ext]; ok {
			return found, true
		}
	}
	return "", false
}

func (a *App) handleMediaFileThumb(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.fileMissing", nil))
		return
	}
	f, err := a.m4LoadFile(r.Context(), fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if f == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.fileMissing", nil))
		return
	}
	if !a.m4CheckFileVisibility(w, r, locale, p, f, "errors.library.configMissing") {
		return
	}
	thumb, ok := m4FindEpisodeThumb(f.FilePath)
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.thumbnailMissing", nil))
		return
	}
	if !serveLocalFile(w, r, thumb, "", "private, max-age=3600", "") {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.thumbnailMissing", nil))
	}
}

func resolveUnderRoot(root, rel string) (string, bool) {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\x00") {
		return "", false
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	if resolvedRoot, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootAbs = resolvedRoot
	}
	targetAbs, err := filepath.Abs(filepath.Join(rootAbs, filepath.FromSlash(rel)))
	if err != nil {
		return "", false
	}
	if targetAbs != rootAbs && !strings.HasPrefix(targetAbs, rootAbs+string(os.PathSeparator)) {
		return "", false
	}
	target, err := filepath.EvalSymlinks(targetAbs)
	if err != nil {
		return "", false
	}
	if target != rootAbs && !strings.HasPrefix(target, rootAbs+string(os.PathSeparator)) {
		return "", false
	}
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return target, true
}

func (a *App) handleImageAsset(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	rel := chi.URLParam(r, "*")
	target, ok := resolveUnderRoot(filepath.Join(a.Cfg.MetadataDir, "images"), rel)
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.images.assetMissing", nil))
		return
	}
	head := strings.SplitN(rel, "/", 2)[0]
	if itemID, err := strconv.ParseInt(head, 10, 64); err == nil && itemID > 0 && !p.IsAdmin {
		visible, err := a.m4ItemVisible(r.Context(), p, itemID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if !visible {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.itemMissing", nil))
			return
		}
	}
	if !serveLocalFile(w, r, target, "", "public, max-age=86400", "") {
		writeAppError(w, r, locale, apperr.NotFound("errors.images.assetMissing", nil))
	}
}

func (a *App) handleImagePerson(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	root := a.Cfg.PeopleImagesDir
	if root == "" {
		root = filepath.Join(a.Cfg.MetadataDir, "people")
	}
	target, ok := resolveUnderRoot(root, chi.URLParam(r, "*"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.images.avatarMissing", nil))
		return
	}
	if !serveLocalFile(w, r, target, "", "public, max-age=31536000, immutable", "") {
		writeAppError(w, r, locale, apperr.NotFound("errors.images.avatarMissing", nil))
	}
}
