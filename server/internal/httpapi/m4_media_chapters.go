package httpapi

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

type chapterView struct {
	Index     int     `json:"index"`
	StartMs   int64   `json:"start_ms"`
	EndMs     *int64  `json:"end_ms"`
	FrameMs   *int64  `json:"frame_ms"`
	Title     *string `json:"title"`
	Synthetic bool    `json:"synthetic"`
	ImageURL  *string `json:"image_url"`
}

func (a *App) chapterViewsForFile(f *fileRecord) any {
	if f == nil || !library.ChaptersPresent(f.ChaptersRaw) {
		return nil
	}
	images := library.ChapterImageMap(f.ChapterImagesRaw)
	chapters := library.EffectiveChapters(f.ChaptersRaw, f.DurationSeconds)
	views := make([]chapterView, 0, len(chapters))
	for _, c := range chapters {
		v := chapterView{
			Index:     c.Index,
			StartMs:   c.StartMs,
			EndMs:     c.EndMs,
			Title:     c.Title,
			Synthetic: c.Synthetic,
		}
		if entry, ok := images[c.StartMs]; ok && entry.Image != "" {
			v.FrameMs = entry.FrameMs
			v.ImageURL = a.assetURL(sql.NullString{String: entry.Image, Valid: true})
		}
		views = append(views, v)
	}
	return views
}

func (a *App) chapterLazyInFlight(itemID int64) bool {
	a.chapterMu.Lock()
	defer a.chapterMu.Unlock()
	return a.chapterInFlight[itemID]
}

func (a *App) scheduleItemChapterImages(itemID int64) bool {
	a.chapterMu.Lock()
	if a.chapterInFlight == nil {
		a.chapterInFlight = map[int64]bool{}
	}
	if a.chapterInFlight[itemID] {
		a.chapterMu.Unlock()
		return true
	}
	a.chapterInFlight[itemID] = true
	a.chapterMu.Unlock()
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		defer func() {
			a.chapterMu.Lock()
			delete(a.chapterInFlight, itemID)
			a.chapterMu.Unlock()
		}()
		ctx := a.closeCtx
		if ctx == nil {
			ctx = context.Background()
		}
		a.Library.RefreshChapterImagesForItem(ctx, itemID, false)
	}()
	return true
}

func (a *App) itemChaptersPending(ctx context.Context, li *loadedItem, itemID int64) bool {
	if !li.chapterImages {
		return false
	}
	if a.chapterLazyInFlight(itemID) {
		return true
	}
	if a.Library.ItemChapterJobActive(ctx, itemID) {
		return true
	}
	if a.Library.ItemNeedsStillsForItem(ctx, itemID) {
		return a.scheduleItemChapterImages(itemID)
	}
	return false
}

func parseForceQuery(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "t", "yes", "on":
		return true, true
	case "0", "false", "f", "no", "off":
		return false, true
	}
	return false, false
}

func (a *App) handleLibraryChapterImages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	force := false
	if raw, present := r.URL.Query()["force"]; present {
		value := ""
		if len(raw) > 0 {
			value = raw[0]
		}
		parsed, valid := parseForceQuery(value)
		if !valid {
			validationError(w, r, locale, []map[string]any{
				detail("bool_parsing", []string{"query", "force"}, "Input should be a valid boolean", value),
			})
			return
		}
		force = parsed
	}
	var name string
	var enabled int
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT name, COALESCE(extract_chapter_images, 0) FROM library WHERE id = ?`, libID).Scan(&name, &enabled)
	if err == sql.ErrNoRows {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if enabled == 0 {
		writeAppError(w, r, locale, apperr.Conflict("errors.library.chaptersDisabled", map[string]any{"name": name}))
		return
	}
	job, created, err := a.Library.EnqueueLibraryChapterImagesJob(ctx, libID, name, force, clientOrigin(r, p))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if a.Dispatcher != nil {
		a.Dispatcher.Wake()
	}
	msgKey := "library.operations.chaptersRunning"
	if created {
		msgKey = "library.operations.chaptersStarted"
	}
	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"started": true, "job_id": job.ID, "created": created,
	}, i18n.T(locale, msgKey, map[string]any{"name": name}))
}

func (a *App) handleItemChapterImages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	libID, ok1 := int64Param(chi.URLParam(r, "library_id"))
	itemID, ok2 := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok1 {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	var name string
	var enabled int
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT name, COALESCE(extract_chapter_images, 0) FROM library WHERE id = ?`, libID).Scan(&name, &enabled)
	if err == sql.ErrNoRows {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var title string
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT title FROM media_item WHERE id = ?`, itemID).Scan(&title)
	if err == sql.ErrNoRows || !ok2 {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemRemoved", nil))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var count int
	if err := a.DB.SQL.QueryRowContext(ctx, `
SELECT COUNT(*) FROM library_file WHERE library_id = ? AND media_item_id = ?`, libID, itemID).Scan(&count); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if count == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemHasNoFiles", map[string]any{"title": title}))
		return
	}
	if enabled == 0 {
		writeAppError(w, r, locale, apperr.Conflict("errors.library.chaptersDisabled", map[string]any{"name": name}))
		return
	}
	job, created, err := a.Library.EnqueueItemChapterImagesJob(ctx, itemID, title, true, 0, clientOrigin(r, p))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if a.Dispatcher != nil {
		a.Dispatcher.Wake()
	}
	msgKey := "library.operations.itemChaptersRunning"
	if created {
		msgKey = "library.operations.itemChaptersStarted"
	}
	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"started": true, "job_id": job.ID, "created": created,
	}, i18n.T(locale, msgKey, map[string]any{"title": title}))
}
