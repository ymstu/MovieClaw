package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/pan115"
)

const shareImportJobType = "library.share_import"

func (a *App) registerShareImportRoutes(r chi.Router) {
	r.Get("/api/v1/libraries/{library_id}/share-sources", a.handleLibraryShareSourcesList)
	r.Post("/api/v1/libraries/{library_id}/share-import", a.handleLibraryShareImport)
}

func (a *App) handleLibraryShareSourcesList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	libID, ok := int64Param(chi.URLParam(r, "library_id"))
	if !ok {
		libraryConflictNotFound(w, r, locale, 0)
		return
	}
	if !a.visibleOrNotFound(w, r, locale, p, libID) {
		return
	}
	items, err := a.Library.ListShareSources(ctx, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"items": items}, "")
}

func (a *App) handleLibraryShareImport(w http.ResponseWriter, r *http.Request) {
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
	meta, err := a.Library.Meta(ctx, libID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if meta == nil {
		libraryConflictNotFound(w, r, locale, libID)
		return
	}
	if meta.Source != "tmdb" || (meta.Kind != "movie" && meta.Kind != "tv") {
		writeAppError(w, r, locale, apperr.BadRequest("errors.share.libraryUnsupported", nil))
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var req struct {
		Provider  string   `json:"provider"`
		AccountID int64    `json:"account_id"`
		Links     []string `json:"links"`
		Title     string   `json:"title"`
		TMDBID    int64    `json:"tmdb_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.storage.invalidRequest", nil))
		return
	}
	if req.Provider == "" {
		req.Provider = "115"
	}
	if req.Provider != "115" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.storage.providerUnsupported", map[string]any{"provider": req.Provider}))
		return
	}
	if req.AccountID <= 0 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.share.accountRequired", nil))
		return
	}
	account, err := a.loadStorageAccount(ctx, req.AccountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if account == nil || account.Provider != "115" {
		writeAppError(w, r, locale, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": req.AccountID}))
		return
	}
	links := make([]string, 0, len(req.Links))
	seen := map[string]bool{}
	for _, raw := range req.Links {
		t := strings.TrimSpace(raw)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		links = append(links, t)
	}
	if len(links) == 0 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.share.linksRequired", nil))
		return
	}
	if len(links) > 20 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.share.tooManyLinks", nil))
		return
	}
	if req.TMDBID < 0 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.storage.invalidRequest", nil))
		return
	}
	origin := clientOrigin(r, p)
	input := map[string]any{
		"library_id": libID,
		"account_id": req.AccountID,
		"provider":   "115",
		"links":      links,
		"title":      strings.TrimSpace(req.Title),
		"tmdb_id":    req.TMDBID,
		"base_url":   httpBaseURL(r),
	}
	subject := meta.Name
	progress := jobs.DefaultProgress("library.shareImport.queued", nil)
	rawProgress, _ := json.Marshal(progress)
	var progressMap map[string]any
	_ = json.Unmarshal(rawProgress, &progressMap)
	job, created, err := a.Jobs.Create(ctx, jobs.CreateArgs{
		JobType:         shareImportJobType,
		InputData:       input,
		Subject:         &subject,
		Resources:       []jobs.ResourceRef{{ResourceType: "library", ResourceID: strconv.FormatInt(libID, 10), Relation: "target"}},
		ConflictPolicy:  "queue",
		HandlerRevision: "library.share_import.v1",
		MaxAttempts:     1,
		Origin:          origin,
		Progress:        progressMap,
	})
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if a.Dispatcher != nil {
		a.Dispatcher.Wake()
	}
	writeOK(w, map[string]any{"job_id": job.ID, "created": created, "library_id": libID}, "")
}

func (a *App) registerShareImportJobHandlers() {
	jobs.RegisterHandler(jobs.HandlerDef{
		JobType: shareImportJobType,
		Title:   i18n.T("zh-Hans", "library.shareImport.subject", nil),
		Handler: func(jctx *jobs.Context, input map[string]any) (map[string]any, error) {
			ctx := jctx.Context()
			libID := inputInt64(input, "library_id")
			accountID := inputInt64(input, "account_id")
			if libID <= 0 {
				return nil, &jobs.ControlError{Kind: "failed", Code: "LIBRARY_NOT_FOUND", MessageKey: "library.scan.libraryMissingJob"}
			}
			meta, err := a.Library.Meta(ctx, libID)
			if err != nil {
				return nil, err
			}
			if meta == nil {
				return nil, &jobs.ControlError{Kind: "failed", Code: "LIBRARY_NOT_FOUND", MessageKey: "library.scan.libraryMissingJob"}
			}
			if accountID <= 0 {
				return nil, &jobs.ControlError{Kind: "failed", Code: "ACCOUNT_REQUIRED", MessageKey: "errors.share.accountRequired"}
			}
			cookie, err := a.decryptStorageCookie(ctx, accountID)
			if err != nil {
				return nil, &jobs.ControlError{Kind: "failed", Code: "STORAGE_ACCOUNT_MISSING", MessageKey: "errors.storage.accountNotFound", MessageParams: map[string]any{"id": accountID}}
			}
			links := stringSliceInput(input["links"])
			baseURL, _ := input["base_url"].(string)
			title, _ := input["title"].(string)
			tmdbID := inputInt64(input, "tmdb_id")
			if a.Pan115 == nil {
				return nil, &jobs.ControlError{Kind: "failed", Code: "PAN115_UNAVAILABLE", MessageKey: "errors.storage.upstream", MessageParams: map[string]any{"reason": "client not configured"}}
			}
			acc := accountID
			res, err := a.Library.ImportShare(ctx, library.ShareImportInput{
				LibraryID: libID,
				AccountID: &acc,
				Provider:  "115",
				Links:     links,
				Title:     title,
				TMDBID:    tmdbID,
				BaseURL:   baseURL,
				Cookie:    cookie,
				UserAgent: pan115.DefaultUA,
				Client:    a.Pan115,
			})
			if err != nil {
				return nil, &jobs.ControlError{Kind: "failed", Code: "SHARE_IMPORT_FAILED", MessageKey: "library.shareImport.failed", MessageParams: map[string]any{"reason": err.Error()}}
			}
			if !meta.IsVirtual {
				if _, _, err := a.enqueueScanJob(ctx, libID, meta.Name, "system", nil, nil, false, nil); err != nil {
					return nil, err
				}
			}
			params := map[string]any{"imported": res.Imported, "skipped": res.Skipped, "files": res.Files}
			return map[string]any{
				"sources": res.Sources, "files": res.Files, "imported": res.Imported, "skipped": res.Skipped,
				"invalid_links":  res.InvalidLinks,
				"message_key":    "library.shareImport.done",
				"message":        i18n.T("zh-Hans", "library.shareImport.done", params),
				"message_params": params,
			}, nil
		},
	})
}

func stringSliceInput(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	return nil
}

// handleSharePlaybackRedirect is the stable capability-token endpoint written
// into normal-library .strm files. It needs no session: the random token is
// the capability.
func (a *App) handleSharePlaybackRedirect(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	token := strings.TrimSpace(chi.URLParam(r, "token"))
	if token == "" {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileMissing", nil))
		return
	}
	info, err := a.Library.SharePlaybackByToken(r.Context(), token)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if info == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileMissing", nil))
		return
	}
	a.serveShareRedirect(w, r, locale, info)
}

// shareBackedFile reports whether a library file is backed by a 115 share.
// Such files live only in the share record, so playback must go through the
// share 302 redirect rather than probing/transcoding a local path.
func (a *App) shareBackedFile(ctx context.Context, fileID int64) (bool, error) {
	info, err := a.Library.SharePlaybackByLibraryFile(ctx, fileID)
	if err != nil {
		return false, err
	}
	return info != nil, nil
}

// probeSharePlaybackFile lazily probes a share-backed file through the 115
// CDN direct link so playback gets real codecs, resolution, tracks, duration
// and chapters. Any failure is ignored: direct 302 playback still proceeds.
func (a *App) probeSharePlaybackFile(ctx context.Context, file *streamFile, userAgent string) *streamFile {
	if file == nil || a.Pan115 == nil {
		return file
	}
	if file.VideoCodec != nil && strings.TrimSpace(*file.VideoCodec) != "" {
		return file
	}
	info, err := a.Library.SharePlaybackByLibraryFile(ctx, file.ID)
	if err != nil || info == nil || info.AccountID == nil || info.SourceStatus == "invalid" {
		return file
	}
	cookie, err := a.decryptStorageCookie(ctx, *info.AccountID)
	if err != nil {
		return file
	}
	ua := strings.TrimSpace(userAgent)
	if ua == "" {
		ua = pan115.DefaultUA
	}
	target, err := a.Pan115.GetShareDownloadURL(ctx, cookie, ua, info.ShareCode, info.ReceiveCode, info.FileID)
	if err != nil {
		return file
	}
	res, err := a.Library.ProbeShareFile(ctx, file.ID, target, ua, true)
	if err != nil || res == nil || res.Status != "probed" {
		return file
	}
	reloaded, err := a.loadStreamFile(ctx, file.ID)
	if err != nil || reloaded == nil {
		return file
	}
	return reloaded
}

func (a *App) serveShareRedirect(w http.ResponseWriter, r *http.Request, locale string, info *library.SharePlaybackInfo) {
	ctx := r.Context()
	if info.SourceStatus == "invalid" {
		writeAppError(w, r, locale, apperr.New(http.StatusGone, "SHARE_INVALID", "errors.storage.shareInvalid", map[string]any{"reason": "分享链接已失效"}))
		return
	}
	if info.AccountID == nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.share.accountRequired", nil))
		return
	}
	cookie, err := a.decryptStorageCookie(ctx, *info.AccountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if a.Pan115 == nil {
		writeAppError(w, r, locale, apperr.New(http.StatusBadGateway, "PAN115_UPSTREAM_ERROR", "errors.storage.upstream", map[string]any{"reason": "client not configured"}))
		return
	}
	refresh := r.URL.Query().Get("refresh") == "1" || strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-cache")
	var target string
	if refresh {
		target, err = a.Pan115.RefreshShareDownloadURL(ctx, cookie, r.UserAgent(), info.ShareCode, info.ReceiveCode, info.FileID)
	} else {
		target, err = a.Pan115.GetShareDownloadURL(ctx, cookie, r.UserAgent(), info.ShareCode, info.ReceiveCode, info.FileID)
	}
	if err != nil {
		status := "error"
		if pan115.IsKind(err, pan115.KindShareInvalid) {
			status = "invalid"
		}
		_ = a.Library.MarkShareSourceStatus(ctx, info.ShareSourceID, status, err.Error())
		writeAppError(w, r, locale, pan115AppError(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusFound)
}

func isOwnSharePlaybackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return strings.HasPrefix(u.Path, "/api/v1/playback/share/")
}

// runShareHealthCheck revalidates every share source sequentially through the
// rate-limited 115 client. Risk-control responses stop the run immediately.
func (a *App) runShareHealthCheck(ctx context.Context) error {
	if a.Pan115 == nil {
		return nil
	}
	sources, err := a.Library.ListShareSourcesForHealth(ctx)
	if err != nil {
		return err
	}
	for _, src := range sources {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if src.Provider != "115" {
			continue
		}
		if src.AccountID == nil {
			_ = a.Library.MarkShareSourceStatus(ctx, src.ID, "error", "存储账号已删除")
			continue
		}
		cookie, derr := a.decryptStorageCookie(ctx, *src.AccountID)
		if derr != nil {
			_ = a.Library.MarkShareSourceStatus(ctx, src.ID, "error", "存储账号不可用")
			continue
		}
		if _, lerr := a.Pan115.ListShare(ctx, cookie, pan115.DefaultUA, src.ShareCode, src.ReceiveCode); lerr != nil {
			if pan115.IsKind(lerr, pan115.KindRiskControl) {
				// Stop the whole run: retrying would only aggravate risk control.
				return nil
			}
			status := "error"
			if pan115.IsKind(lerr, pan115.KindShareInvalid) {
				status = "invalid"
			}
			_ = a.Library.MarkShareSourceStatus(ctx, src.ID, status, lerr.Error())
			continue
		}
		_ = a.Library.MarkShareSourceStatus(ctx, src.ID, "active", "")
	}
	return nil
}
