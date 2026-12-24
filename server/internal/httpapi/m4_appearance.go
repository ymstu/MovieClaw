package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
)

const maxBackdropBytes = 10 * 1024 * 1024

var maxBackdropCount = 20

var backdropContentTypeExt = map[string]string{
	"image/jpeg": ".jpg",
	"image/png":  ".png",
	"image/webp": ".webp",
	"image/avif": ".avif",
	"image/gif":  ".gif",
}

var backdropExtContentType = map[string]string{
	".jpg":  "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
	".avif": "image/avif",
	".gif":  "image/gif",
}

var backdropIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

type backdropItemView struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

type appearanceView struct {
	ActiveID  *string            `json:"active_id"`
	ActiveURL *string            `json:"active_url"`
	Backdrops []backdropItemView `json:"backdrops"`
}

func (a *App) registerAppearanceRoutes(r chi.Router) {
	r.Get("/api/v1/appearance", a.handleAppearanceGet)
	r.Post("/api/v1/appearance/backdrops", a.handleAppearanceUpload)
	r.Put("/api/v1/appearance/active", a.handleAppearanceSetActive)
	r.Delete("/api/v1/appearance/backdrops/{backdrop_id}", a.handleAppearanceDelete)
	r.Get("/api/v1/appearance/backdrops/{backdrop_id}", a.handleAppearanceBackdrop)
}

// optionalLogin mirrors the Python optional_login dependency: no credentials
// yields an anonymous request, while invalid credentials still return 401.
func (a *App) optionalLogin(w http.ResponseWriter, r *http.Request, locale string) (*auth.Principal, bool) {
	ctx := r.Context()
	token := requestCookie(r, auth.SessionCookieName)
	var p *auth.Principal
	var err error
	if token != "" {
		p, err = a.Auth.VerifyCookieToken(ctx, token, clientAddress(r), r.UserAgent(), true)
	} else if bearer := bearerToken(r); bearer != "" {
		p, err = a.Auth.VerifyBearerDeviceToken(ctx, bearer, clientAddress(r), r.UserAgent(), true)
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	if p == nil {
		return nil, true
	}
	if err := a.Auth.RecordRequestLanguage(ctx, p, locale, r.Header.Get("x-movieclaw-timezone")); err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	return p, true
}

// optionalLoginIgnoreInvalid is the stale-credential-tolerant variant used by
// public theme styles/assets and the theme script gate.
func (a *App) optionalLoginIgnoreInvalid(r *http.Request) *auth.Principal {
	ctx := r.Context()
	token := requestCookie(r, auth.SessionCookieName)
	var p *auth.Principal
	var err error
	if token != "" {
		p, err = a.Auth.VerifyCookieToken(ctx, token, clientAddress(r), r.UserAgent(), true)
	} else if bearer := bearerToken(r); bearer != "" {
		p, err = a.Auth.VerifyBearerDeviceToken(ctx, bearer, clientAddress(r), r.UserAgent(), true)
	}
	if err != nil {
		return nil
	}
	if p != nil {
		_ = a.Auth.RecordRequestLanguage(ctx, p, localeFrom(r), r.Header.Get("x-movieclaw-timezone"))
	}
	return p
}

func appearanceMemberScope(p *auth.Principal) *int64 {
	if p != nil && p.Kind == "member" {
		id := p.MemberID
		return &id
	}
	return nil
}

func (a *App) appearanceGalleryDir(memberID *int64) string {
	gallery := filepath.Join(a.Cfg.MediaDir, "backdrops")
	if memberID == nil {
		return gallery
	}
	return filepath.Join(gallery, "members", strconv.FormatInt(*memberID, 10))
}

func (a *App) appearanceMarkerPath(memberID *int64) string {
	return filepath.Join(a.appearanceGalleryDir(memberID), ".active")
}

func isSupportedBackdropType(contentType string) bool {
	_, ok := backdropContentTypeExt[contentType]
	return ok
}

func isValidBackdropID(id string) bool {
	return backdropIDRe.MatchString(id)
}

func backdropContentTypeFor(path string) string {
	if ct, ok := backdropExtContentType[strings.ToLower(filepath.Ext(path))]; ok {
		return ct
	}
	return "application/octet-stream"
}

func newBackdropID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (a *App) migrateLegacyBackdrop(memberID *int64) {
	if memberID != nil {
		return
	}
	media := a.Cfg.MediaDir
	if info, err := os.Stat(media); err != nil || !info.IsDir() {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(media, "backdrop.*"))
	sort.Strings(matches)
	for _, path := range matches {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		gallery := a.appearanceGalleryDir(nil)
		if err := os.MkdirAll(gallery, 0o755); err != nil {
			continue
		}
		newID, err := newBackdropID()
		if err != nil {
			continue
		}
		ext := strings.ToLower(filepath.Ext(path))
		target := filepath.Join(gallery, newID+ext)
		if err := os.Rename(path, target); err != nil {
			continue
		}
		_ = a.writeActiveBackdrop(&newID, nil)
	}
}

func (a *App) writeActiveBackdrop(backdropID *string, memberID *int64) error {
	marker := a.appearanceMarkerPath(memberID)
	if backdropID == nil {
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	return os.WriteFile(marker, []byte(*backdropID), 0o644)
}

func (a *App) findBackdropFile(backdropID string, memberID *int64) string {
	if !isValidBackdropID(backdropID) {
		return ""
	}
	gallery := a.appearanceGalleryDir(memberID)
	entries, err := os.ReadDir(gallery)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, backdropID+".") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		return filepath.Join(gallery, name)
	}
	return ""
}

func (a *App) listBackdrops(memberID *int64) []string {
	a.migrateLegacyBackdrop(memberID)
	gallery := a.appearanceGalleryDir(memberID)
	entries, err := os.ReadDir(gallery)
	if err != nil {
		return nil
	}
	type item struct {
		path  string
		mtime int64
		name  string
	}
	items := make([]item, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		stem := strings.TrimSuffix(name, filepath.Ext(name))
		if stem == "" || !isValidBackdropID(stem) {
			continue
		}
		items = append(items, item{path: filepath.Join(gallery, name), mtime: info.ModTime().UnixNano(), name: name})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].mtime != items[j].mtime {
			return items[i].mtime < items[j].mtime
		}
		return items[i].name < items[j].name
	})
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.path)
	}
	return out
}

func (a *App) findBackdrop(backdropID string, memberID *int64) string {
	a.migrateLegacyBackdrop(memberID)
	return a.findBackdropFile(backdropID, memberID)
}

func (a *App) getActiveBackdropID(memberID *int64) *string {
	a.migrateLegacyBackdrop(memberID)
	raw, err := os.ReadFile(a.appearanceMarkerPath(memberID))
	if err != nil {
		return nil
	}
	id := strings.TrimSpace(string(raw))
	if a.findBackdropFile(id, memberID) == "" {
		return nil
	}
	return &id
}

func (a *App) saveBackdrop(data []byte, contentType string, memberID *int64) error {
	a.migrateLegacyBackdrop(memberID)
	ext := backdropContentTypeExt[contentType]
	gallery := a.appearanceGalleryDir(memberID)
	if err := os.MkdirAll(gallery, 0o755); err != nil {
		return err
	}
	id, err := newBackdropID()
	if err != nil {
		return err
	}
	target := filepath.Join(gallery, id+ext)
	if err := os.WriteFile(target, data, 0o644); err != nil {
		return err
	}
	return a.writeActiveBackdrop(&id, memberID)
}

func (a *App) setActiveBackdrop(backdropID *string, memberID *int64) bool {
	a.migrateLegacyBackdrop(memberID)
	if backdropID != nil && a.findBackdropFile(*backdropID, memberID) == "" {
		return false
	}
	return a.writeActiveBackdrop(backdropID, memberID) == nil
}

func (a *App) removeBackdrop(backdropID string, memberID *int64) bool {
	a.migrateLegacyBackdrop(memberID)
	path := a.findBackdropFile(backdropID, memberID)
	if path == "" {
		return false
	}
	active := a.getActiveBackdropID(memberID)
	wasActive := active != nil && *active == backdropID
	if err := os.Remove(path); err != nil {
		return false
	}
	if wasActive {
		_ = a.writeActiveBackdrop(nil, memberID)
	}
	return true
}

func (a *App) removeMemberBackdropGallery(memberID int64) {
	id := memberID
	_ = os.RemoveAll(a.appearanceGalleryDir(&id))
}

func (a *App) backdropURL(path string) string {
	info, err := os.Stat(path)
	var version int64
	if err == nil {
		version = info.ModTime().UnixNano()
	}
	name := filepath.Base(path)
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	return a.Cfg.APIV1Prefix + "/appearance/backdrops/" + stem + "?v=" + strconv.FormatInt(version, 10)
}

func (a *App) appearanceView(memberID *int64) appearanceView {
	paths := a.listBackdrops(memberID)
	items := make([]backdropItemView, 0, len(paths))
	for _, path := range paths {
		name := filepath.Base(path)
		stem := strings.TrimSuffix(name, filepath.Ext(name))
		items = append(items, backdropItemView{ID: stem, URL: a.backdropURL(path)})
	}
	activeID := a.getActiveBackdropID(memberID)
	var activeURL *string
	if activeID != nil {
		for i := range items {
			if items[i].ID == *activeID {
				u := items[i].URL
				activeURL = &u
				break
			}
		}
	}
	if activeURL == nil {
		activeID = nil
	}
	return appearanceView{ActiveID: activeID, ActiveURL: activeURL, Backdrops: items}
}

func (a *App) handleAppearanceGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.optionalLogin(w, r, locale)
	if !ok {
		return
	}
	writeOK(w, a.appearanceView(appearanceMemberScope(p)), "success")
}

func (a *App) handleAppearanceUpload(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if err := r.ParseMultipartForm(12 << 20); err != nil {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "file"}, "Field required", map[string]any{})})
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "file"}, "Field required", map[string]any{})})
		return
	}
	defer func() { _ = file.Close() }()
	contentType := ""
	if header != nil {
		contentType = header.Header.Get("Content-Type")
	}
	if !isSupportedBackdropType(contentType) {
		writeAppError(w, r, locale, apperr.BadRequest("errors.appearance.imageFormatUnsupported", nil))
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBackdropBytes+1))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(data) == 0 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.appearance.imageEmpty", nil))
		return
	}
	if len(data) > maxBackdropBytes {
		limitMB := maxBackdropBytes / (1024 * 1024)
		writeAppError(w, r, locale, apperr.BadRequest("errors.appearance.imageTooLarge", map[string]any{"limit": limitMB}))
		return
	}
	memberID := appearanceMemberScope(p)
	if len(a.listBackdrops(memberID)) >= maxBackdropCount {
		writeAppError(w, r, locale, apperr.BadRequest("errors.appearance.backgroundLimit", map[string]any{"limit": maxBackdropCount}))
		return
	}
	if err := a.saveBackdrop(data, contentType, memberID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, a.appearanceView(memberID), "success")
}

func (a *App) handleAppearanceSetActive(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	var backdropID *string
	if raw, present := obj["backdrop_id"]; present && raw != nil {
		s, ok := raw.(string)
		if !ok {
			validationError(w, r, locale, []map[string]any{detail("string_type", []string{"body", "backdrop_id"}, "Input should be a valid string", raw)})
			return
		}
		backdropID = &s
	}
	memberID := appearanceMemberScope(p)
	if !a.setActiveBackdrop(backdropID, memberID) {
		writeAppError(w, r, locale, apperr.NotFound("errors.appearance.backgroundRemovedRefresh", nil))
		return
	}
	writeOK(w, a.appearanceView(memberID), "success")
}

func (a *App) handleAppearanceDelete(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	memberID := appearanceMemberScope(p)
	if !a.removeBackdrop(chi.URLParam(r, "backdrop_id"), memberID) {
		writeAppError(w, r, locale, apperr.NotFound("errors.appearance.backgroundRemoved", nil))
		return
	}
	writeOK(w, a.appearanceView(memberID), "success")
}

func (a *App) handleAppearanceBackdrop(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.optionalLogin(w, r, locale)
	if !ok {
		return
	}
	path := a.findBackdrop(chi.URLParam(r, "backdrop_id"), appearanceMemberScope(p))
	if path == "" {
		writeAppError(w, r, locale, apperr.NotFound("errors.appearance.backgroundRemoved", nil))
		return
	}
	if !serveLocalFile(w, r, path, backdropContentTypeFor(path), "private, max-age=31536000", "") {
		writeAppError(w, r, locale, apperr.NotFound("errors.appearance.backgroundRemoved", nil))
	}
}
