package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/nanshare"
	"github.com/movieclaw/movieclaw/server/internal/panquark"
	"github.com/movieclaw/movieclaw/server/internal/procgroup"
	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
	"github.com/movieclaw/movieclaw/server/internal/sites"
)

const cloudPrepareJobType = "library.cloud_prepare"

func (a *App) registerCloudImportRoutes(r chi.Router) {
	r.Post("/api/v1/libraries/{library_id}/cloud-import", a.handleLibraryCloudImport)
	r.Post("/api/v1/cloud-import/validate", a.handleCloudImportValidate)
	r.Get("/api/v1/library-files/{file_id}/cloud", a.handleLibraryFileCloudState)
	r.Post("/api/v1/library-files/{file_id}/cloud-prepare", a.handleCloudPrepare)
	r.Post("/api/v1/cloud-files/{cloud_file_id}/select-file", a.handleCloudSelectFile)
	r.Get("/api/v1/playback/cloud/{token}", a.handleCloudPlayback)
	r.Head("/api/v1/playback/cloud/{token}", a.handleCloudPlayback)
}

func (a *App) handleCloudImportValidate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var req struct {
		Provider       string   `json:"provider"`
		AccountID      int64    `json:"account_id"`
		MagnetURL      string   `json:"magnet_url"`
		ShareURL       string   `json:"share_url"`
		SharePassword  string   `json:"share_password"`
		SiteID         string   `json:"site_id"`
		DownloadURL    string   `json:"download_url"`
		NanShareSlug   string   `json:"nanshare_slug"`
		NanShareSource string   `json:"nanshare_source"`
		NanShareLinks  []string `json:"nanshare_links"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.storage.invalidRequest", nil))
		return
	}
	if req.Provider == "" {
		req.Provider = "quark"
	}
	if req.Provider != "quark" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.storage.providerUnsupported", map[string]any{"provider": req.Provider}))
		return
	}
	resolved, rerr := a.resolveCloudImportSource(ctx, cloudImportSourceRequest{
		MagnetURL: req.MagnetURL, ShareURL: req.ShareURL, SharePassword: req.SharePassword,
		SiteID: req.SiteID, DownloadURL: req.DownloadURL,
		NanShareSlug: req.NanShareSlug, NanShareSource: req.NanShareSource, NanShareLinks: req.NanShareLinks,
	})
	if rerr != nil {
		writeAppError(w, r, locale, rerr)
		return
	}
	if resolved.SourceType != library.CloudSourceTypeQuarkShare {
		writeOK(w, map[string]any{"valid": true}, "")
		return
	}
	account, err := a.loadStorageAccount(ctx, req.AccountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if account == nil || account.Provider != "quark" {
		writeAppError(w, r, locale, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": req.AccountID}))
		return
	}
	cookie, err := a.decryptStorageCookie(ctx, req.AccountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if _, aerr := a.quarkShareEntries(ctx, cookie, resolved); aerr != nil {
		writeAppError(w, r, locale, aerr)
		return
	}
	writeOK(w, map[string]any{"valid": true}, "")
}

func (a *App) handleLibraryCloudImport(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithoutCancel(r.Context())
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
		Provider       string   `json:"provider"`
		AccountID      int64    `json:"account_id"`
		MagnetURL      string   `json:"magnet_url"`
		ShareURL       string   `json:"share_url"`
		SharePassword  string   `json:"share_password"`
		SiteID         string   `json:"site_id"`
		DownloadURL    string   `json:"download_url"`
		NanShareSlug   string   `json:"nanshare_slug"`
		NanShareSource string   `json:"nanshare_source"`
		NanShareLinks  []string `json:"nanshare_links"`
		Title          string   `json:"title"`
		TMDBID         int64    `json:"tmdb_id"`
		Year           int      `json:"year"`
		Season         int      `json:"season"`
		Episodes       []int    `json:"episodes"`
		SaveResource   bool     `json:"save_resource"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.storage.invalidRequest", nil))
		return
	}
	resolved, rerr := a.resolveCloudImportSource(ctx, cloudImportSourceRequest{
		MagnetURL: req.MagnetURL, ShareURL: req.ShareURL, SharePassword: req.SharePassword,
		SiteID: req.SiteID, DownloadURL: req.DownloadURL,
		NanShareSlug: req.NanShareSlug, NanShareSource: req.NanShareSource, NanShareLinks: req.NanShareLinks,
	})
	if rerr != nil {
		writeAppError(w, r, locale, rerr)
		return
	}
	if req.Provider == "" {
		req.Provider = "quark"
	}
	if req.Provider != "quark" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.storage.providerUnsupported", map[string]any{"provider": req.Provider}))
		return
	}
	account, err := a.loadStorageAccount(ctx, req.AccountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if account == nil || account.Provider != "quark" {
		writeAppError(w, r, locale, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": req.AccountID}))
		return
	}
	var cookie string
	var shareEntries []panquark.ShareEntry
	if resolved.SourceType == library.CloudSourceTypeQuarkShare {
		cookie, err = a.decryptStorageCookie(ctx, req.AccountID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		var aerr *apperr.Error
		shareEntries, aerr = a.quarkShareEntries(ctx, cookie, resolved)
		if aerr != nil {
			writeAppError(w, r, locale, aerr)
			return
		}
	}
	if meta.Kind == "tv" && len(req.Episodes) == 0 {
		if cookie == "" {
			cookie, err = a.decryptStorageCookie(ctx, req.AccountID)
			if err != nil {
				writeAppError(w, r, locale, err)
				return
			}
		}
		season, episodes, derr := a.detectCloudSourceEpisodes(ctx, cookie, resolved, shareEntries, req.Season)
		if derr != nil {
			writeAppError(w, r, locale, apperr.BadRequest("errors.cloud.episodesDetectFailed", map[string]any{"reason": derr.Error()}))
			return
		}
		if len(episodes) == 0 {
			writeAppError(w, r, locale, apperr.BadRequest("errors.cloud.episodesNotFound", nil))
			return
		}
		req.Season, req.Episodes = season, episodes
	}
	res, err := a.Library.ImportCloudMagnet(ctx, library.CloudImportInput{
		LibraryID: libID, AccountID: req.AccountID, Provider: "quark",
		SourceType: resolved.SourceType, MagnetURL: resolved.MagnetURL,
		ShareURL: resolved.ShareURL, SharePassword: resolved.SharePassword,
		Title:  strings.TrimSpace(req.Title),
		TMDBID: req.TMDBID, Year: req.Year, Season: req.Season, Episodes: req.Episodes, BaseURL: httpBaseURL(r),
		SaveResource: req.SaveResource,
	})
	if err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.cloud.importFailed", map[string]any{"reason": err.Error()}))
		return
	}
	if !meta.IsVirtual {
		if _, _, err := a.enqueueScanJob(ctx, libID, meta.Name, "system", nil, nil, false, nil); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	if req.SaveResource {
		for _, file := range res.Files {
			rec, err := a.Library.CloudFileByID(ctx, file.ID)
			if err != nil {
				writeAppError(w, r, locale, err)
				return
			}
			if rec == nil {
				writeAppError(w, r, locale, apperr.NotFound("errors.cloud.notFound", nil))
				return
			}
			if _, err := a.ensureCloudPrepareWithOrigin(ctx, cloudRequestOrigin(r), rec); err != nil {
				writeAppError(w, r, locale, err)
				return
			}
		}
	}
	writeOK(w, map[string]any{"source_id": res.SourceID, "files": res.Files}, "")
}

type cloudImportSourceRequest struct {
	MagnetURL      string
	ShareURL       string
	SharePassword  string
	SiteID         string
	DownloadURL    string
	NanShareSlug   string
	NanShareSource string
	NanShareLinks  []string
}

type resolvedCloudImportSource struct {
	SourceType    string
	MagnetURL     string
	ShareURL      string
	SharePassword string
}

func (a *App) resolveCloudImportSource(ctx context.Context, req cloudImportSourceRequest) (*resolvedCloudImportSource, error) {
	shareURL := strings.TrimSpace(req.ShareURL)
	if shareURL != "" {
		return &resolvedCloudImportSource{
			SourceType: library.CloudSourceTypeQuarkShare,
			ShareURL:   shareURL, SharePassword: strings.TrimSpace(req.SharePassword),
		}, nil
	}
	magnetURL := strings.TrimSpace(req.MagnetURL)
	if magnetURL != "" {
		return &resolvedCloudImportSource{SourceType: "magnet", MagnetURL: magnetURL}, nil
	}
	siteID := strings.TrimSpace(req.SiteID)
	downloadURL := strings.TrimSpace(req.DownloadURL)
	if siteID != "" && downloadURL != "" {
		if strings.HasPrefix(downloadURL, "magnet:") {
			return &resolvedCloudImportSource{SourceType: "magnet", MagnetURL: downloadURL}, nil
		}
		cfg, ok := sites.Get(siteID)
		if !ok {
			return nil, apperr.NotFound("errors.network.siteUnknown", map[string]any{"id": siteID})
		}
		usable, _, err := a.siteUsable(ctx, siteID)
		if err != nil {
			return nil, err
		}
		if !usable {
			return nil, apperr.Conflict("errors.sites.accessDisabled", map[string]any{"site": siteID})
		}
		baseURL := strings.TrimRight(cfg.BaseURL, "/")
		if cfg.WebBaseURL != "" {
			baseURL = strings.TrimRight(cfg.WebBaseURL, "/")
		}
		if strings.HasPrefix(downloadURL, "/") && !strings.HasPrefix(downloadURL, "//") {
			downloadURL = baseURL + downloadURL
		}
		bu, err1 := url.Parse(baseURL)
		du, err2 := url.Parse(downloadURL)
		if err1 != nil || err2 != nil || !strings.EqualFold(bu.Hostname(), du.Hostname()) {
			return nil, apperr.BadRequest("errors.sites.downloadLinkMismatch", nil)
		}
		link, extra := "", ""
		if cfg.Framework == "uhdc" {
			link, extra, err = a.resolveUhdcLink(ctx, cfg, downloadURL)
		} else {
			link, err = a.resolveSiteMagnet(ctx, cfg, downloadURL)
		}
		if err != nil {
			return nil, apperr.BadRequest("errors.cloud.importFailed", map[string]any{"reason": err.Error()})
		}
		if strings.HasPrefix(link, "magnet:") {
			return &resolvedCloudImportSource{SourceType: "magnet", MagnetURL: link}, nil
		}
		if _, perr := panquark.ParseShareURL(link, extra); perr != nil {
			return nil, apperr.BadRequest("errors.cloud.importFailed", map[string]any{"reason": perr.Error()})
		}
		return &resolvedCloudImportSource{
			SourceType: library.CloudSourceTypeQuarkShare,
			ShareURL:   link, SharePassword: strings.TrimSpace(extra),
		}, nil
	}
	slug := strings.TrimSpace(req.NanShareSlug)
	if slug != "" {
		cfg, enabled, configured := a.nanShareConfig(ctx)
		if !enabled {
			return nil, apperr.New(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "nanshare.errors.disabled", nil)
		}
		if !configured {
			return nil, apperr.BadRequest("nanshare.errors.notConfigured", nil)
		}
		client := nanshare.NewClient(cfg)
		link, err := client.ResolveShareLink(ctx, req.NanShareSource, "quark", req.NanShareLinks, slug)
		if err != nil {
			return nil, apperr.New(http.StatusBadGateway, "NANSHARE_UPSTREAM_ERROR", "nanshare.errors.upstream", map[string]any{
				"reason": truncateNanShareError(err.Error()),
			})
		}
		if _, perr := panquark.ParseShareURL(link, ""); perr != nil {
			return nil, apperr.BadRequest("errors.cloud.importFailed", map[string]any{"reason": perr.Error()})
		}
		return &resolvedCloudImportSource{
			SourceType: library.CloudSourceTypeQuarkShare,
			ShareURL:   link,
		}, nil
	}
	return nil, apperr.BadRequest("errors.cloud.magnetRequired", nil)
}

func cloudQuarkAppError(err error) *apperr.Error {
	var pe *panquark.Error
	if errors.As(err, &pe) {
		switch pe.Kind {
		case panquark.KindShareInvalid:
			return apperr.New(http.StatusBadRequest, "CLOUD_SHARE_INVALID", "errors.cloud.shareInvalid", map[string]any{"reason": pe.Message})
		case panquark.KindAuth:
			return apperr.BadRequest("errors.storage.cookieInvalid", map[string]any{"reason": pe.Message})
		case panquark.KindRiskControl:
			return apperr.New(http.StatusTooManyRequests, "RISK_CONTROL", "errors.storage.riskControl", map[string]any{"reason": pe.Message})
		default:
			return apperr.New(http.StatusBadGateway, "PANQUARK_UPSTREAM_ERROR", "errors.storage.upstream", map[string]any{"reason": pe.Message})
		}
	}
	return apperr.New(http.StatusBadGateway, "PANQUARK_UPSTREAM_ERROR", "errors.storage.upstream", map[string]any{"reason": err.Error()})
}

func (a *App) quarkShareEntries(ctx context.Context, cookie string, resolved *resolvedCloudImportSource) ([]panquark.ShareEntry, *apperr.Error) {
	link, perr := panquark.ParseShareURL(resolved.ShareURL, resolved.SharePassword)
	if perr != nil {
		return nil, apperr.BadRequest("errors.cloud.shareInvalid", map[string]any{"reason": perr.Error()})
	}
	entries, err := a.listQuarkShareEntries(ctx, cookie, link)
	if err != nil {
		return nil, cloudQuarkAppError(err)
	}
	if len(entries) == 0 {
		return nil, apperr.BadRequest("errors.cloud.shareInvalid", map[string]any{"reason": "分享内没有文件"})
	}
	return entries, nil
}

func (a *App) listQuarkShareEntries(ctx context.Context, cookie string, link *panquark.ShareLink) ([]panquark.ShareEntry, error) {
	if a.PanQuark == nil {
		return nil, &panquark.Error{Kind: panquark.KindUpstream, Message: "夸克客户端未配置"}
	}
	stoken, err := a.PanQuark.ShareToken(ctx, cookie, panquark.DefaultUA, link.PwdID, link.Passcode)
	if err != nil {
		return nil, err
	}
	return a.PanQuark.ListShareTree(ctx, cookie, panquark.DefaultUA, link.PwdID, stoken)
}

func cloudShareVideoPaths(entries []panquark.ShareEntry) []string {
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !isCloudVideo(entry.FileName) && !isCloudVideo(entry.Path) {
			continue
		}
		p := strings.TrimSpace(entry.Path)
		if p == "" {
			p = entry.FileName
		}
		paths = append(paths, p)
	}
	return paths
}

// detectCloudSourceEpisodes lists the resource's video files from Quark and
// derives the season/episode numbers when the caller did not supply episodes.
func (a *App) detectCloudSourceEpisodes(ctx context.Context, cookie string, resolved *resolvedCloudImportSource, shareEntries []panquark.ShareEntry, preferredSeason int) (int, []int, error) {
	if a.PanQuark == nil {
		return 0, nil, errors.New("夸克客户端未配置")
	}
	var paths []string
	switch resolved.SourceType {
	case library.CloudSourceTypeQuarkShare:
		paths = cloudShareVideoPaths(shareEntries)
	case "magnet":
		parsed, err := a.PanQuark.ParseMagnet(ctx, cookie, panquark.DefaultUA, resolved.MagnetURL, "")
		if err != nil {
			return 0, nil, err
		}
		for _, file := range parsed.Files {
			name := strings.TrimSpace(file.FileName)
			if name == "" {
				name = path.Base(strings.TrimSpace(file.Path))
			}
			if !isCloudVideo(name) && !isCloudVideo(file.Path) {
				continue
			}
			p := strings.TrimSpace(file.Path)
			if p == "" {
				p = name
			}
			paths = append(paths, p)
		}
	default:
		return 0, nil, errors.New("不支持的云端来源")
	}
	season, episodes := library.DetectCloudEpisodes(paths, preferredSeason)
	return season, episodes, nil
}

// cloudFileAccess checks login, optional admin requirement and library
// visibility for a cloud-backed file request.
func (a *App) cloudFileAccess(w http.ResponseWriter, r *http.Request, libraryID int64, adminOnly bool) (*auth.Principal, bool) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return nil, false
	}
	if adminOnly && !requireAdminPrincipal(w, r, p) {
		return nil, false
	}
	if !a.visibleOrNotFound(w, r, locale, p, libraryID) {
		return nil, false
	}
	return p, true
}

func (a *App) cloudFileVisible(w http.ResponseWriter, r *http.Request, libraryID int64) bool {
	_, ok := a.cloudFileAccess(w, r, libraryID, false)
	return ok
}

func (a *App) handleLibraryFileCloudState(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileMissing", nil))
		return
	}
	var libraryID int64
	if err := a.DB.SQL.QueryRowContext(ctx, `SELECT library_id FROM library_file WHERE id = ?`, fileID).Scan(&libraryID); err != nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileMissing", nil))
		return
	}
	if !a.cloudFileVisible(w, r, libraryID) {
		return
	}
	view, err := a.Library.CloudFileViewByLibraryFile(ctx, fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if view == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.cloud.notFound", nil))
		return
	}
	writeOK(w, view, "")
}

func (a *App) handleCloudPrepare(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileMissing", nil))
		return
	}
	var libraryID int64
	if err := a.DB.SQL.QueryRowContext(ctx, `SELECT library_id FROM library_file WHERE id = ?`, fileID).Scan(&libraryID); err != nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileMissing", nil))
		return
	}
	if _, ok := a.cloudFileAccess(w, r, libraryID, true); !ok {
		return
	}
	rec, err := a.Library.CloudFileByLibraryFile(ctx, fileID)
	if err != nil || rec == nil {
		if err == nil {
			err = apperr.NotFound("errors.cloud.notFound", nil)
		}
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.ensureCloudPrepare(ctx, r, rec)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "")
}

func (a *App) ensureCloudPrepare(ctx context.Context, r *http.Request, rec *library.CloudFileRecord) (*library.CloudFileView, error) {
	return a.ensureCloudPrepareWithOrigin(ctx, cloudRequestOrigin(r), rec)
}

func (a *App) ensureCloudPrepareWithOrigin(ctx context.Context, origin string, rec *library.CloudFileRecord) (*library.CloudFileView, error) {
	if rec.State == library.CloudStateReady {
		return a.Library.CloudFileViewByID(ctx, rec.ID)
	}
	if rec.State == library.CloudStateNeedsSelect {
		view, err := a.Library.CloudFileViewByID(ctx, rec.ID)
		if err != nil {
			return nil, err
		}
		if len(view.Candidates) > 0 {
			return view, nil
		}
	}
	if task, _ := a.Library.ActiveCloudTask(ctx, rec.ID); task != nil {
		return a.cloudViewFromRecord(ctx, rec)
	}
	subject := rec.DisplayName
	dedupe := fmt.Sprintf("cloud_prepare:%d", rec.ID)
	progress := jobs.DefaultProgress("library.cloudImport.preparing", nil)
	rawProgress, _ := json.Marshal(progress)
	var progressMap map[string]any
	_ = json.Unmarshal(rawProgress, &progressMap)
	job, _, err := a.Jobs.Create(ctx, jobs.CreateArgs{
		JobType:         cloudPrepareJobType,
		InputData:       map[string]any{"cloud_file_id": rec.ID},
		Subject:         &subject,
		Resources:       []jobs.ResourceRef{{ResourceType: "library", ResourceID: strconv.FormatInt(rec.LibraryID, 10), Relation: "target"}},
		DedupeKey:       &dedupe,
		ConflictPolicy:  "return_existing",
		HandlerRevision: "library.cloud_prepare.v1",
		MaxAttempts:     1,
		Origin:          origin,
		Progress:        progressMap,
	})
	if err != nil {
		return nil, err
	}
	if a.Dispatcher != nil {
		a.Dispatcher.Wake()
	}
	view, err := a.cloudViewFromRecord(ctx, rec)
	if err != nil {
		return nil, err
	}
	view.JobID = job.ID
	return view, nil
}

func cloudRequestOrigin(r *http.Request) string {
	switch name := strings.ToLower(strings.TrimSpace(r.Header.Get("X-MovieClaw-Client"))); name {
	case "cli", "web", "scheduler":
		return name
	}
	return "web"
}

func (a *App) cloudViewFromRecord(ctx context.Context, rec *library.CloudFileRecord) (*library.CloudFileView, error) {
	return a.Library.CloudFileViewByID(ctx, rec.ID)
}

func (a *App) handleCloudSelectFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	cloudID, ok := int64Param(chi.URLParam(r, "cloud_file_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.cloud.notFound", nil))
		return
	}
	rec, err := a.Library.CloudFileByID(ctx, cloudID)
	if err != nil || rec == nil {
		if err == nil {
			err = apperr.NotFound("errors.cloud.notFound", nil)
		}
		writeAppError(w, r, locale, err)
		return
	}
	if _, ok := a.cloudFileAccess(w, r, rec.LibraryID, true); !ok {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var req struct {
		FileNo   int    `json:"file_no"`
		FileName string `json:"file_name"`
		Size     int64  `json:"size"`
	}
	if err := json.Unmarshal(body, &req); err != nil || strings.TrimSpace(req.FileName) == "" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.cloud.invalidSelection", nil))
		return
	}
	if err := a.Library.SaveCloudSelection(ctx, rec.ID, req.FileNo, req.FileName, req.Size); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	rec, err = a.Library.CloudFileByID(ctx, rec.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.ensureCloudPrepare(ctx, r, rec)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "")
}

func (a *App) registerCloudImportJobHandlers() {
	jobs.RegisterHandler(jobs.HandlerDef{
		JobType: cloudPrepareJobType,
		Title:   i18n.T("zh-Hans", "library.cloudImport.preparing", nil),
		Handler: func(jctx *jobs.Context, input map[string]any) (map[string]any, error) {
			ctx := jctx.Context()
			cloudID := inputInt64(input, "cloud_file_id")
			if cloudID <= 0 {
				return nil, &jobs.ControlError{Kind: "failed", Code: "CLOUD_FILE_NOT_FOUND", MessageKey: "errors.cloud.notFound"}
			}
			if a.PanQuark == nil {
				return nil, &jobs.ControlError{Kind: "failed", Code: "PANQUARK_UNAVAILABLE", MessageKey: "errors.storage.upstream", MessageParams: map[string]any{"reason": "client not configured"}}
			}
			rec, err := a.Library.CloudFileByID(ctx, cloudID)
			if err != nil || rec == nil {
				return nil, &jobs.ControlError{Kind: "failed", Code: "CLOUD_FILE_NOT_FOUND", MessageKey: "errors.cloud.notFound"}
			}
			if rec.AccountID == nil {
				return nil, &jobs.ControlError{Kind: "failed", Code: "ACCOUNT_REQUIRED", MessageKey: "errors.cloud.accountRequired"}
			}
			cookie, err := a.decryptStorageCookie(ctx, *rec.AccountID)
			if err != nil {
				return nil, &jobs.ControlError{Kind: "failed", Code: "STORAGE_ACCOUNT_MISSING", MessageKey: "errors.cloud.accountRequired"}
			}
			if err := a.runCloudPrepare(ctx, jctx, rec, cookie); err != nil {
				return nil, err
			}
			return map[string]any{"cloud_file_id": rec.ID, "state": "ok"}, nil
		},
	})
}

func (a *App) runCloudPrepare(ctx context.Context, jctx *jobs.Context, rec *library.CloudFileRecord, cookie string) error {
	if cloudJobCancelled(ctx, jctx) {
		return jobs.ErrCancelled
	}
	// Resume an in-flight Quark task after a restart or timeout.
	if active, _ := a.Library.ActiveCloudTask(ctx, rec.ID); active != nil && active.QuarkTaskID != "" {
		if err := a.Library.SetCloudState(ctx, rec.ID, library.CloudStateDownloading, ""); err != nil {
			return err
		}
		return a.pollCloudTask(ctx, jctx, rec, active.ID, active.QuarkTaskID, cookie)
	}
	if rec.SourceType == library.CloudSourceTypeQuarkShare {
		return a.runCloudSharePrepare(ctx, jctx, rec, cookie)
	}
	if err := a.Library.SetCloudState(ctx, rec.ID, library.CloudStateParsing, ""); err != nil {
		return err
	}
	if jctx != nil {
		_ = jctx.UpdateProgress(ctx, jobs.ProgressUpdate{
			Mode: "indeterminate", Phase: "parsing", MessageKey: "library.cloudImport.parsing",
		})
	}
	parsed, err := a.PanQuark.ParseMagnet(ctx, cookie, panquark.DefaultUA, rec.MagnetURL, rec.Title)
	if err != nil {
		return a.failCloudPrepare(ctx, rec, err)
	}
	if cloudJobCancelled(ctx, jctx) {
		_ = a.Library.SetCloudState(context.Background(), rec.ID, library.CloudStatePending, "")
		return jobs.ErrCancelled
	}
	if len(parsed.Files) == 0 {
		return a.failCloudPrepare(ctx, rec, errors.New("磁力没有可下载的文件"))
	}
	selected := selectCloudFile(rec, parsed.Files)
	if selected == nil {
		candidates := cloudCandidates(rec, parsed.Files)
		jobID := ""
		if jctx != nil {
			jobID = jctx.JobID
		}
		if _, err := a.Library.SaveCloudCandidates(ctx, rec.ID, jobID, candidates); err != nil {
			return err
		}
		if err := a.Library.SetCloudState(ctx, rec.ID, library.CloudStateNeedsSelect, ""); err != nil {
			return err
		}
		return nil
	}
	if rec.SelectedFileNo == nil || rec.SelectedFileName != selected.FileName {
		if err := a.Library.SaveCloudSelection(ctx, rec.ID, selected.FileNo, selected.FileName, selected.Size); err != nil {
			return err
		}
	}
	rec.SelectedFileNo = &selected.FileNo
	rec.SelectedFileName = selected.FileName
	rec.SelectedFileSize = selected.Size
	dirID, folderPath, err := a.ensureCloudFolder(ctx, rec, cookie)
	if err != nil {
		return a.failCloudPrepare(ctx, rec, err)
	}
	rec.RemoteDirID = dirID
	rec.RemoteDirPath = folderPath
	jobID := ""
	if jctx != nil {
		jobID = jctx.JobID
	}
	taskID, err := a.Library.CreateCloudTask(ctx, rec.ID, jobID, library.CloudStateDownloading)
	if err != nil {
		return err
	}
	taskIDQuark, _, _, err := a.PanQuark.SubmitOffline(ctx, cookie, panquark.DefaultUA, parsed.Token, dirID, rec.Title, []int{selected.FileNo})
	if err != nil {
		_ = a.Library.FinishCloudTask(ctx, taskID, library.CloudStateFailed, err.Error(), 0)
		return a.failCloudPrepare(ctx, rec, err)
	}
	if err := a.Library.UpdateCloudTask(ctx, taskID, taskIDQuark, library.CloudStateDownloading, 0, ""); err != nil {
		return err
	}
	if err := a.Library.SetCloudState(ctx, rec.ID, library.CloudStateDownloading, ""); err != nil {
		return err
	}
	return a.pollCloudTask(ctx, jctx, rec, taskID, taskIDQuark, cookie)
}

func (a *App) runCloudSharePrepare(ctx context.Context, jctx *jobs.Context, rec *library.CloudFileRecord, cookie string) error {
	if err := a.Library.SetCloudState(ctx, rec.ID, library.CloudStateParsing, ""); err != nil {
		return err
	}
	if jctx != nil {
		_ = jctx.UpdateProgress(ctx, jobs.ProgressUpdate{
			Mode: "indeterminate", Phase: "parsing", MessageKey: "library.cloudImport.parsingShare",
		})
	}
	link, err := panquark.ParseShareURL(rec.ShareURL, rec.SharePassword)
	if err != nil {
		return a.failCloudPrepare(ctx, rec, err)
	}
	stoken, err := a.PanQuark.ShareToken(ctx, cookie, panquark.DefaultUA, link.PwdID, link.Passcode)
	if err != nil {
		return a.failCloudPrepare(ctx, rec, err)
	}
	entries, err := a.PanQuark.ListShareTree(ctx, cookie, panquark.DefaultUA, link.PwdID, stoken)
	if err != nil {
		return a.failCloudPrepare(ctx, rec, err)
	}
	if cloudJobCancelled(ctx, jctx) {
		_ = a.Library.SetCloudState(context.Background(), rec.ID, library.CloudStatePending, "")
		return jobs.ErrCancelled
	}
	if len(entries) == 0 {
		return a.failCloudPrepare(ctx, rec, errors.New("夸克分享没有可下载的文件"))
	}
	files := make([]panquark.OfflineFile, 0, len(entries))
	entryByNo := make(map[int]panquark.ShareEntry, len(entries))
	for i, entry := range entries {
		fileNo := i + 1
		files = append(files, panquark.OfflineFile{
			FileNo: fileNo, FileName: entry.FileName, Size: entry.Size, Path: entry.Path,
		})
		entryByNo[fileNo] = entry
	}
	selected := selectCloudFile(rec, files)
	if selected == nil {
		candidates := cloudCandidates(rec, files)
		jobID := ""
		if jctx != nil {
			jobID = jctx.JobID
		}
		if _, err := a.Library.SaveCloudCandidates(ctx, rec.ID, jobID, candidates); err != nil {
			return err
		}
		if err := a.Library.SetCloudState(ctx, rec.ID, library.CloudStateNeedsSelect, ""); err != nil {
			return err
		}
		return nil
	}
	if rec.SelectedFileNo == nil || *rec.SelectedFileNo != selected.FileNo || rec.SelectedFileName != selected.FileName {
		if err := a.Library.SaveCloudSelection(ctx, rec.ID, selected.FileNo, selected.FileName, selected.Size); err != nil {
			return err
		}
	}
	rec.SelectedFileNo = &selected.FileNo
	rec.SelectedFileName = selected.FileName
	rec.SelectedFileSize = selected.Size
	entry, ok := entryByNo[selected.FileNo]
	if !ok {
		return a.failCloudPrepare(ctx, rec, errors.New("没有找到选中的夸克分享文件"))
	}
	dirID, folderPath, err := a.ensureCloudFolder(ctx, rec, cookie)
	if err != nil {
		return a.failCloudPrepare(ctx, rec, err)
	}
	rec.RemoteDirID = dirID
	rec.RemoteDirPath = folderPath
	jobID := ""
	if jctx != nil {
		jobID = jctx.JobID
	}
	taskID, err := a.Library.CreateCloudTask(ctx, rec.ID, jobID, library.CloudStateDownloading)
	if err != nil {
		return err
	}
	taskIDQuark, savedFIDs, err := a.PanQuark.SaveShareFile(ctx, cookie, panquark.DefaultUA, link.PwdID, stoken, dirID, entry)
	if err != nil {
		_ = a.Library.FinishCloudTask(ctx, taskID, library.CloudStateFailed, err.Error(), 0)
		return a.failCloudPrepare(ctx, rec, err)
	}
	if taskIDQuark == "" {
		if err := a.Library.UpdateCloudTask(ctx, taskID, "", library.CloudStateReady, 100, ""); err != nil {
			return err
		}
		return a.finishCloudDownload(ctx, jctx, rec, taskID, &panquark.OfflineTask{Status: 2, Progress: 100, SavedFIDs: savedFIDs}, cookie)
	}
	if err := a.Library.UpdateCloudTask(ctx, taskID, taskIDQuark, library.CloudStateDownloading, 0, ""); err != nil {
		return err
	}
	if err := a.Library.SetCloudState(ctx, rec.ID, library.CloudStateDownloading, ""); err != nil {
		return err
	}
	return a.pollCloudTask(ctx, jctx, rec, taskID, taskIDQuark, cookie)
}

func cloudJobCancelled(ctx context.Context, jctx *jobs.Context) bool {
	return ctx.Err() != nil || (jctx != nil && jctx.CancelRequested(ctx))
}

func cloudPercent(raw int) int {
	if raw <= 0 {
		return 0
	}
	if raw <= 100 {
		return raw
	}
	if raw <= 1000 {
		return raw / 10
	}
	return 100
}

func (a *App) ensureCloudFolder(ctx context.Context, rec *library.CloudFileRecord, cookie string) (string, string, error) {
	if rec.RemoteDirID != "" {
		return rec.RemoteDirID, rec.RemoteDirPath, nil
	}
	var configured string
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT COALESCE(cloud_transfer_path, '') FROM storage_account WHERE id = ?`, *rec.AccountID).Scan(&configured)
	root := library.CloudTransferPath(configured)
	folder := library.CloudFolderPath(root, rec.Title, rec.Year, rec.TMDBID, rec.Kind, rec.Season)
	dirID, err := a.PanQuark.EnsureDir(ctx, cookie, panquark.DefaultUA, folder)
	if err != nil {
		return "", "", err
	}
	if err := a.Library.UpdateCloudFileDir(ctx, rec.ID, dirID, folder); err != nil {
		return "", "", err
	}
	return dirID, folder, nil
}

func (a *App) pollCloudTask(ctx context.Context, jctx *jobs.Context, rec *library.CloudFileRecord, taskID int64, quarkTaskID, cookie string) error {
	deadline := time.Now().Add(60 * time.Minute)
	lastProgress := -1
	for {
		if cloudJobCancelled(ctx, jctx) {
			cancelCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = a.PanQuark.CancelTask(cancelCtx, cookie, panquark.DefaultUA, quarkTaskID)
			cancel()
			_ = a.Library.FinishCloudTask(context.Background(), taskID, "cancelled", "", maxInt(lastProgress, 0))
			_ = a.Library.SetCloudState(context.Background(), rec.ID, library.CloudStatePending, "")
			return jobs.ErrCancelled
		}
		task, err := a.PanQuark.GetTask(ctx, cookie, panquark.DefaultUA, quarkTaskID)
		if err != nil {
			if ctx.Err() != nil {
				_ = a.Library.SetCloudState(context.Background(), rec.ID, library.CloudStatePending, "")
				return ctx.Err()
			}
			_ = a.Library.FinishCloudTask(ctx, taskID, library.CloudStateFailed, err.Error(), maxInt(lastProgress, 0))
			return a.failCloudPrepare(ctx, rec, err)
		}
		progress := cloudPercent(task.Progress)
		if progress != lastProgress {
			lastProgress = progress
			_ = a.Library.UpdateCloudTask(ctx, taskID, quarkTaskID, library.CloudStateDownloading, progress, "")
			if jctx != nil && jctx.ProgressDue(500*time.Millisecond) {
				pct := float64(progress)
				_ = jctx.UpdateProgress(ctx, jobs.ProgressUpdate{
					Mode: "determinate", Phase: "downloading", MessageKey: "library.cloudImport.downloading",
					Percent: &pct, Current: &progress, Total: cloudIntPtr(100),
				})
			}
		}
		switch task.Status {
		case 2:
			return a.finishCloudDownload(ctx, jctx, rec, taskID, task, cookie)
		case 3, 4:
			msg := strings.TrimSpace(task.Message)
			if msg == "" {
				msg = "夸克离线下载失败"
			}
			_ = a.Library.FinishCloudTask(ctx, taskID, library.CloudStateFailed, msg, maxInt(progress, 0))
			return a.failCloudPrepare(ctx, rec, errors.New(msg))
		}
		if time.Now().After(deadline) {
			_ = a.Library.FinishCloudTask(ctx, taskID, library.CloudStateFailed, "等待夸克离线下载超时", maxInt(progress, 0))
			return a.failCloudPrepare(ctx, rec, errors.New("等待夸克离线下载超时，请稍后重试"))
		}
		select {
		case <-ctx.Done():
			_ = a.Library.SetCloudState(context.Background(), rec.ID, library.CloudStatePending, "")
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func cloudIntPtr(v int) *int { return &v }

func (a *App) finishCloudDownload(ctx context.Context, jctx *jobs.Context, rec *library.CloudFileRecord, taskID int64, task *panquark.OfflineTask, cookie string) error {
	remoteFID, remoteName, remoteSize := "", "", int64(0)
	for _, f := range task.Files {
		if f.FID == "" {
			continue
		}
		if rec.SelectedFileName == "" || f.FileName == rec.SelectedFileName {
			remoteFID, remoteName, remoteSize = f.FID, f.FileName, f.Size
			break
		}
	}
	saved := map[string]bool{}
	for _, id := range task.SavedFIDs {
		if id != "" {
			saved[id] = true
		}
	}
	if remoteFID == "" && rec.RemoteDirID != "" {
		entries, err := a.PanQuark.ListDir(ctx, cookie, panquark.DefaultUA, rec.RemoteDirID)
		if err == nil {
			for _, e := range entries {
				if e.IsDir || e.ID == "" {
					continue
				}
				if saved[e.ID] || e.Name == rec.SelectedFileName || (rec.SelectedFileName == "" && e.Size == rec.SelectedFileSize) {
					remoteFID, remoteName, remoteSize = e.ID, e.Name, e.Size
					break
				}
			}
		}
	}
	// Share transfers report the top-level saved fid in the task result; the
	// target folder listing may lag behind. Trust that fid with the selected
	// logical name/size so playback can proceed without waiting for the listing.
	if remoteFID == "" && len(task.SavedFIDs) > 0 {
		for _, id := range task.SavedFIDs {
			if strings.TrimSpace(id) == "" {
				continue
			}
			remoteFID = strings.TrimSpace(id)
			remoteName = rec.SelectedFileName
			remoteSize = rec.SelectedFileSize
			break
		}
	}
	if remoteFID == "" {
		err := errors.New("夸克任务已完成，但没有找到选中的文件")
		_ = a.Library.FinishCloudTask(ctx, taskID, library.CloudStateFailed, err.Error(), 100)
		return a.failCloudPrepare(ctx, rec, err)
	}
	if remoteName == "" {
		remoteName = rec.SelectedFileName
	}
	finalName, err := a.reconcileCloudRemoteName(ctx, rec, remoteFID, remoteName, cookie)
	if err != nil {
		_ = a.Library.FinishCloudTask(ctx, taskID, library.CloudStateFailed, err.Error(), 100)
		return a.failCloudPrepare(ctx, rec, err)
	}
	remotePath := strings.TrimRight(rec.RemoteDirPath, "/") + "/" + finalName
	if rec.SaveResource {
		organizedFID, dirID, dirPath, name, err := a.organizeCloudFile(ctx, jctx, rec, cookie, remoteFID, finalName)
		if err != nil {
			_ = a.Library.FinishCloudTask(ctx, taskID, library.CloudStateFailed, err.Error(), 100)
			return a.failCloudPrepare(ctx, rec, err)
		}
		remoteFID, finalName = organizedFID, name
		remotePath = strings.TrimRight(dirPath, "/") + "/" + finalName
		if err := a.Library.UpdateCloudFileDir(ctx, rec.ID, dirID, dirPath); err != nil {
			return err
		}
	}
	if err := a.Library.MarkCloudReady(ctx, rec.ID, remoteFID, remotePath, remoteSize); err != nil {
		return err
	}
	return a.Library.FinishCloudTask(ctx, taskID, library.CloudStateReady, "", 100)
}

// organizeCloudFile moves a completed save download from the transfer folder
// into the categorized organize folder.
func (a *App) organizeCloudFile(ctx context.Context, jctx *jobs.Context, rec *library.CloudFileRecord, cookie, remoteFID, fileName string) (string, string, string, string, error) {
	if jctx != nil {
		_ = jctx.UpdateProgress(ctx, jobs.ProgressUpdate{
			Mode: "indeterminate", Phase: "organizing", MessageKey: "library.cloudImport.organizing",
		})
	}
	var organizeConfigured string
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT COALESCE(cloud_organize_path, '') FROM storage_account WHERE id = ?`, *rec.AccountID).Scan(&organizeConfigured)
	meta := a.Library.CloudMediaMeta(ctx, rec.Kind, rec.TMDBID)
	setting := scrapeconf.DefaultScrapeSetting()
	if a.Store != nil {
		if loaded, err := scrapeconf.LoadScrape(ctx, a.Store); err == nil {
			setting = loaded
		}
	}
	category := library.CloudCategory(setting.CategoryRules, rec.Kind, meta)
	destFolder := library.CloudOrganizeFolderPath(organizeConfigured, category, rec.Title, rec.Year, rec.TMDBID, rec.Kind, rec.Season)
	destDirID, err := a.PanQuark.EnsureDir(ctx, cookie, panquark.DefaultUA, destFolder)
	if err != nil {
		return "", "", "", "", err
	}
	if entries, lerr := a.PanQuark.ListDir(ctx, cookie, panquark.DefaultUA, destDirID); lerr == nil {
		taken := map[string]bool{}
		for _, e := range entries {
			if e.IsDir || e.ID == "" || e.ID == remoteFID {
				continue
			}
			taken[e.Name] = true
		}
		if taken[fileName] {
			target := cloudCollisionName(fileName, remoteFID)
			if err := a.PanQuark.RenameFile(ctx, cookie, panquark.DefaultUA, remoteFID, target); err != nil {
				return "", "", "", "", err
			}
			fileName = target
		}
	}
	if err := a.PanQuark.MoveFile(ctx, cookie, panquark.DefaultUA, remoteFID, destDirID); err != nil {
		return "", "", "", "", err
	}
	return remoteFID, destDirID, destFolder, fileName, nil
}

// reconcileCloudRemoteName keeps the original filename when possible. Quark
// renames colliding offline downloads; restore the selected filename when the
// folder is free, otherwise rename to a short deterministic hash suffix.
func (a *App) reconcileCloudRemoteName(ctx context.Context, rec *library.CloudFileRecord, remoteFID, remoteName, cookie string) (string, error) {
	desired := strings.TrimSpace(rec.SelectedFileName)
	if desired == "" {
		desired = remoteName
	}
	if a.PanQuark == nil || rec.RemoteDirID == "" {
		return remoteName, nil
	}
	entries, err := a.PanQuark.ListDir(ctx, cookie, panquark.DefaultUA, rec.RemoteDirID)
	if err != nil {
		return remoteName, nil
	}
	taken := map[string]bool{}
	for _, e := range entries {
		if e.IsDir || e.ID == "" || e.ID == remoteFID {
			continue
		}
		taken[e.Name] = true
	}
	target := desired
	if taken[target] {
		target = cloudCollisionName(desired, remoteFID)
	}
	if remoteName == target {
		return remoteName, nil
	}
	if err := a.PanQuark.RenameFile(ctx, cookie, panquark.DefaultUA, remoteFID, target); err != nil {
		return remoteName, err
	}
	return target, nil
}

func cloudCollisionName(name, seed string) string {
	ext := ""
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		ext = name[i:]
		name = name[:i]
	}
	sum := sha256.Sum256([]byte(seed + ":" + name))
	return name + "-" + hex.EncodeToString(sum[:4]) + ext
}

func (a *App) failCloudPrepare(ctx context.Context, rec *library.CloudFileRecord, err error) error {
	var pe *panquark.Error
	if errors.As(err, &pe) && pe.Kind == panquark.KindAuth && rec.AccountID != nil {
		now := time.Now().UTC().Format("2006-01-02 15:04:05")
		_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE storage_account SET status = 'auth_expired', status_message = ?, updated_at = ? WHERE id = ?`, pe.Message, now, *rec.AccountID)
	}
	_ = a.Library.SetCloudState(ctx, rec.ID, library.CloudStateFailed, err.Error())
	return &jobs.ControlError{Kind: "failed", Code: "CLOUD_PREPARE_FAILED", MessageKey: "errors.cloud.prepareFailed", MessageParams: map[string]any{"reason": err.Error()}}
}

func selectCloudFile(rec *library.CloudFileRecord, files []panquark.OfflineFile) *panquark.OfflineFile {
	videos := make([]panquark.OfflineFile, 0, len(files))
	for _, f := range files {
		if isCloudVideo(f.FileName) || isCloudVideo(f.Path) {
			videos = append(videos, f)
		}
	}
	pool := videos
	if len(pool) == 0 {
		pool = files
	}
	if rec.SelectedFileName != "" {
		for i := range pool {
			if pool[i].FileName == rec.SelectedFileName && (rec.SelectedFileSize == 0 || pool[i].Size == rec.SelectedFileSize) {
				return &pool[i]
			}
		}
	}
	if rec.SelectedFileNo != nil {
		for i := range pool {
			if pool[i].FileNo == *rec.SelectedFileNo {
				return &pool[i]
			}
		}
	}
	if rec.Kind == "tv" && rec.Season != nil && rec.Episode != nil {
		want := fmt.Sprintf("S%02dE%02d", *rec.Season, *rec.Episode)
		var matches []panquark.OfflineFile
		for _, f := range videos {
			if strings.Contains(strings.ToUpper(f.FileName), want) || strings.Contains(strings.ToUpper(f.Path), want) {
				matches = append(matches, f)
			}
		}
		if len(matches) == 0 {
			for _, f := range videos {
				p := strings.TrimSpace(f.Path)
				if p == "" {
					p = f.FileName
				}
				if episode, ok := library.CloudPathNumericEpisode(p); ok && episode == *rec.Episode {
					matches = append(matches, f)
				}
			}
		}
		if len(matches) > 0 {
			return largestCloudFile(matches)
		}
		return nil
	}
	if len(videos) > 0 {
		return largestCloudFile(videos)
	}
	if len(files) == 1 {
		return &files[0]
	}
	return nil
}

func largestCloudFile(files []panquark.OfflineFile) *panquark.OfflineFile {
	best := 0
	for i := 1; i < len(files); i++ {
		if files[i].Size > files[best].Size {
			best = i
		}
	}
	return &files[best]
}

func cloudCandidates(rec *library.CloudFileRecord, files []panquark.OfflineFile) []library.CloudCandidate {
	out := make([]library.CloudCandidate, 0, len(files))
	for _, f := range files {
		if !isCloudVideo(f.FileName) {
			continue
		}
		out = append(out, library.CloudCandidate{FileNo: f.FileNo, FileName: f.FileName, Size: f.Size, Path: f.Path})
	}
	if len(out) == 0 {
		for _, f := range files {
			out = append(out, library.CloudCandidate{FileNo: f.FileNo, FileName: f.FileName, Size: f.Size, Path: f.Path})
		}
	}
	return out
}

func isCloudVideo(name string) bool {
	ext := strings.ToLower(name)
	if i := strings.LastIndexByte(ext, '.'); i >= 0 {
		ext = ext[i:]
	}
	switch ext {
	case ".mkv", ".mp4", ".m4v", ".mov", ".avi", ".ts", ".m2ts", ".wmv", ".flv", ".webm", ".rmvb", ".mpg", ".mpeg":
		return true
	}
	return false
}

func (a *App) handleCloudPlayback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	token := strings.TrimSpace(chi.URLParam(r, "token"))
	if token == "" {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileMissing", nil))
		return
	}
	rec, err := a.Library.CloudPlaybackByToken(ctx, token)
	if err != nil || rec == nil {
		if err == nil {
			err = apperr.NotFound("errors.playback.fileMissing", nil)
		}
		writeAppError(w, r, locale, err)
		return
	}
	a.serveCloudPlayback(w, r, locale, rec)
}

func (a *App) cloudRelaySourceURL(publicToken string) string {
	port := a.Cfg.Port
	if port <= 0 {
		port = 8000
	}
	return fmt.Sprintf("http://127.0.0.1:%d/api/v1/playback/cloud/%s", port, publicToken)
}

// probeCloudKeyframePeriod samples the first few keyframes through the local
// relay so copy-mode HLS segment plans line up with the source GOP length.
func (a *App) probeCloudKeyframePeriod(ctx context.Context, rec *library.CloudFileRecord) float64 {
	if rec == nil || strings.TrimSpace(rec.PublicToken) == "" {
		return 0
	}
	if rec.KeyframePeriod > 0 {
		return rec.KeyframePeriod
	}
	source := a.cloudRelaySourceURL(rec.PublicToken)
	period := 0.0
	for _, interval := range []string{"0%+4.5", "0%+16"} {
		probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		args := []string{
			"-v", "error", "-select_streams", "v:0", "-skip_frame", "nokey",
			"-read_intervals", interval, "-show_entries", "frame=pts_time", "-of", "csv=p=0",
			source,
		}
		out, err := procgroup.Output(procgroup.CommandContext(probeCtx, "ffprobe", args...))
		cancel()
		if err != nil {
			continue
		}
		if period = parseKeyframePeriodOutput(out); period > 0 {
			break
		}
	}
	if period > 0 {
		rec.KeyframePeriod = period
		_ = a.Library.SetCloudKeyframePeriod(ctx, rec.ID, period)
	}
	return period
}

func parseKeyframePeriodOutput(out []byte) float64 {
	var times []float64
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if i := strings.IndexByte(line, ','); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if f, err := strconv.ParseFloat(line, 64); err == nil {
			times = append(times, f)
		}
	}
	var diffs []float64
	for i := 1; i < len(times); i++ {
		if d := times[i] - times[i-1]; d > 0.5 {
			diffs = append(diffs, d)
		}
	}
	if len(diffs) == 0 {
		return 0
	}
	sort.Float64s(diffs)
	return diffs[len(diffs)/2]
}

// probeCloudPlaybackFile lazily ffprobes a ready cloud file through the local
// relay so playback decisions have real container/codec/duration metadata.
func (a *App) probeCloudPlaybackFile(ctx context.Context, file *streamFile, rec *library.CloudFileRecord) *streamFile {
	if file == nil || rec == nil || rec.State != library.CloudStateReady || strings.TrimSpace(rec.PublicToken) == "" {
		return file
	}
	if file.VideoCodec != nil && strings.TrimSpace(*file.VideoCodec) != "" {
		return file
	}
	res, err := a.Library.ProbeShareFile(ctx, file.ID, a.cloudRelaySourceURL(rec.PublicToken), "", false)
	if err != nil || res == nil || res.Status != "probed" {
		return file
	}
	reloaded, err := a.loadStreamFile(ctx, file.ID)
	if err != nil || reloaded == nil {
		return file
	}
	return reloaded
}

func (a *App) serveCloudPlayback(w http.ResponseWriter, r *http.Request, locale string, rec *library.CloudFileRecord) {
	ctx := r.Context()
	if rec.State != library.CloudStateReady || strings.TrimSpace(rec.RemoteFileID) == "" {
		writeAppError(w, r, locale, apperr.New(http.StatusConflict, "CLOUD_NOT_READY", "errors.cloud.notReady", nil))
		return
	}
	if rec.AccountID == nil || a.PanQuark == nil {
		writeAppError(w, r, locale, apperr.New(http.StatusBadGateway, "CLOUD_UPSTREAM_ERROR", "errors.cloud.prepareFailed", map[string]any{"reason": "client not configured"}))
		return
	}
	cookie, err := a.decryptStorageCookie(ctx, *rec.AccountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.proxyCloudDownload(w, r, cookie, rec.RemoteFileID); err != nil {
		var pe *panquark.Error
		if errors.As(err, &pe) && pe.Kind == panquark.KindAuth {
			now := time.Now().UTC().Format("2006-01-02 15:04:05")
			_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE storage_account SET status = 'auth_expired', status_message = ?, updated_at = ? WHERE id = ?`, pe.Message, now, *rec.AccountID)
		}
		writeAppError(w, r, locale, apperr.New(http.StatusBadGateway, "CLOUD_UPSTREAM_ERROR", "errors.cloud.prepareFailed", map[string]any{"reason": err.Error()}))
	}
}

var cloudRelayHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 20 * time.Second,
		MaxIdleConnsPerHost:   8,
	},
}

const (
	cloudRelayChunkSize      int64 = 10 << 20
	cloudDownloadURLCacheTTL       = 240 * time.Second
)

type cloudDownloadURLCacheEntry struct {
	url     string
	expires time.Time
}

// quarkDownloadURL reuses a freshly minted Quark download URL across the
// multiple range requests ffmpeg makes for one file. Quark signs URLs for a
// few minutes, so the cache TTL stays well below that and callers refresh on
// 401/403.
func (a *App) quarkDownloadURL(ctx context.Context, cookie, fid string, refresh bool) (string, error) {
	if !refresh {
		a.cloudURLCacheMu.Lock()
		entry, ok := a.cloudURLCache[fid]
		a.cloudURLCacheMu.Unlock()
		if ok && time.Now().Before(entry.expires) {
			return entry.url, nil
		}
	}
	downloadURL, err := a.PanQuark.GetDownloadURL(ctx, cookie, panquark.DownloadUA, fid)
	if err != nil {
		return "", err
	}
	a.cloudURLCacheMu.Lock()
	if a.cloudURLCache == nil {
		a.cloudURLCache = map[string]cloudDownloadURLCacheEntry{}
	}
	a.cloudURLCache[fid] = cloudDownloadURLCacheEntry{url: downloadURL, expires: time.Now().Add(cloudDownloadURLCacheTTL)}
	a.cloudURLCacheMu.Unlock()
	return downloadURL, nil
}

// openEndedRangeStart parses an open-ended "bytes=start-" Range header. Quark's
// CDN throttles these (and full-file GETs) to ~100 KB/s, while bounded ranges
// run at full speed, so the relay converts them into sequential chunks.
func openEndedRangeStart(raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(strings.ToLower(raw), "bytes=") {
		return 0, false
	}
	spec := strings.TrimSpace(raw[len("bytes="):])
	if spec == "" || strings.Contains(spec, ",") {
		return 0, false
	}
	start, end, ok := strings.Cut(spec, "-")
	if !ok || start == "" || strings.TrimSpace(end) != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(start), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func parseContentRangeTotal(header string) int64 {
	i := strings.LastIndexByte(header, '/')
	if i < 0 {
		return 0
	}
	total, err := strconv.ParseInt(strings.TrimSpace(header[i+1:]), 10, 64)
	if err != nil || total < 0 {
		return 0
	}
	return total
}

func (a *App) proxyCloudDownload(w http.ResponseWriter, r *http.Request, cookie, fid string) error {
	ctx := r.Context()
	if r.Method == http.MethodGet {
		rangeHeader := strings.TrimSpace(r.Header.Get("Range"))
		if rangeHeader == "" {
			return a.proxyCloudOpenRange(w, r, cookie, fid, 0, false)
		}
		if start, ok := openEndedRangeStart(rangeHeader); ok {
			return a.proxyCloudOpenRange(w, r, cookie, fid, start, true)
		}
	}
	downloadURL, err := a.quarkDownloadURL(ctx, cookie, fid, false)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		method := r.Method
		req, err := http.NewRequestWithContext(ctx, method, downloadURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Cookie", cookie)
		req.Header.Set("User-Agent", panquark.DownloadUA)
		req.Header.Set("Referer", "https://pan.quark.cn/")
		req.Header.Set("Accept", "*/*")
		if rng := r.Header.Get("Range"); rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := cloudRelayHTTPClient.Do(req)
		if err != nil {
			return err
		}
		if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && attempt == 0 {
			_ = resp.Body.Close()
			downloadURL, err = a.quarkDownloadURL(ctx, cookie, fid, true)
			if err != nil {
				return err
			}
			continue
		}
		if method == http.MethodHead && resp.StatusCode == http.StatusMethodNotAllowed && attempt == 0 {
			_ = resp.Body.Close()
			req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
			req2.Header = req.Header.Clone()
			resp, err = cloudRelayHTTPClient.Do(req2)
			if err != nil {
				return err
			}
			copyCloudHeaders(w.Header(), resp.Header)
			w.WriteHeader(resp.StatusCode)
			_ = resp.Body.Close()
			return nil
		}
		if resp.StatusCode >= 400 {
			_ = resp.Body.Close()
			return fmt.Errorf("夸克下载失败（HTTP %d）", resp.StatusCode)
		}
		copyCloudHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, resp.Body)
		}
		_ = resp.Body.Close()
		return nil
	}
	return errors.New("夸克下载直链刷新失败")
}

// proxyCloudOpenRange streams an open-ended (or full-file) request by fetching
// bounded 4 MiB ranges from Quark one after another. Response headers are sent
// from the first chunk; once the body starts, upstream errors just end the
// stream so the client can retry.
func (a *App) proxyCloudOpenRange(w http.ResponseWriter, r *http.Request, cookie, fid string, start int64, ranged bool) error {
	ctx := r.Context()
	downloadURL, err := a.quarkDownloadURL(ctx, cookie, fid, false)
	if err != nil {
		return err
	}
	fetch := func(from, to int64) (*http.Response, error) {
		for attempt := 0; attempt < 2; attempt++ {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Cookie", cookie)
			req.Header.Set("User-Agent", panquark.DownloadUA)
			req.Header.Set("Referer", "https://pan.quark.cn/")
			req.Header.Set("Accept", "*/*")
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to))
			resp, err := cloudRelayHTTPClient.Do(req)
			if err != nil {
				return nil, err
			}
			if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && attempt == 0 {
				_ = resp.Body.Close()
				downloadURL, err = a.quarkDownloadURL(ctx, cookie, fid, true)
				if err != nil {
					return nil, err
				}
				continue
			}
			if resp.StatusCode >= 400 {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("夸克下载失败（HTTP %d）", resp.StatusCode)
			}
			return resp, nil
		}
		return nil, errors.New("夸克下载直链刷新失败")
	}
	first, err := fetch(start, start+cloudRelayChunkSize-1)
	if err != nil {
		return err
	}
	if first.StatusCode != http.StatusPartialContent {
		// Upstream ignored the Range header: relay the full body as-is.
		defer func() { _ = first.Body.Close() }()
		copyCloudHeaders(w.Header(), first.Header)
		w.WriteHeader(first.StatusCode)
		_, _ = io.Copy(w, first.Body)
		return nil
	}
	total := parseContentRangeTotal(first.Header.Get("Content-Range"))
	header := w.Header()
	for _, name := range []string{"Content-Type", "ETag", "Last-Modified"} {
		if v := first.Header.Get(name); v != "" {
			header.Set(name, v)
		}
	}
	header.Set("Accept-Ranges", "bytes")
	header.Set("Cache-Control", "no-store")
	if total > 0 {
		header.Set("Content-Length", strconv.FormatInt(total-start, 10))
	}
	if ranged {
		if total > 0 {
			header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, total-1, total))
		}
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	offset := start
	body := first.Body
	for {
		n, copyErr := io.Copy(w, body)
		_ = body.Close()
		offset += n
		flush()
		if copyErr != nil || ctx.Err() != nil {
			return nil
		}
		if total > 0 && offset >= total {
			return nil
		}
		nextEnd := offset + cloudRelayChunkSize - 1
		if total > 0 && nextEnd >= total {
			nextEnd = total - 1
		}
		next, ferr := fetch(offset, nextEnd)
		if ferr != nil {
			return nil
		}
		if next.StatusCode != http.StatusPartialContent {
			_ = next.Body.Close()
			return nil
		}
		body = next.Body
	}
}

func copyCloudHeaders(dst, src http.Header) {
	for _, name := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "ETag", "Content-Encoding"} {
		if v := src.Get(name); v != "" {
			dst.Set(name, v)
		}
	}
	dst.Set("Cache-Control", "no-store")
}

// cloudBackedFile reports whether a library file is backed by a Quark cloud
// source. Such files are played through the relay, never probed as local files.
func (a *App) cloudBackedFile(ctx context.Context, fileID int64) (bool, error) {
	rec, err := a.Library.CloudFileByLibraryFile(ctx, fileID)
	if err != nil {
		return false, err
	}
	return rec != nil, nil
}

// parseCloudTokenFromSTRM extracts a cloud playback token from a .strm URL.
func parseCloudTokenFromSTRM(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	const prefix = "/api/v1/playback/cloud/"
	if !strings.HasPrefix(u.Path, prefix) {
		return ""
	}
	return strings.TrimPrefix(u.Path, prefix)
}
