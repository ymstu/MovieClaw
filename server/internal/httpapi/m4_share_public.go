package httpapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	shareCookieName       = "movieclaw_share"
	shareTokenSalt        = "movieclaw.share.v1"
	shareVisitorMemberID  = -1
	shareUnlockCookieTTL  = 7 * 24 * 3600
	shareMaxSlugLength    = 32
	shareMaxUnlockPassLen = 64
)

var shareImageVariants = map[string]bool{
	"landscape-card": true, "poster-card": true, "photo-tile": true, "photo-screen": true,
	"gallery-tile": true, "reel-still": true, "tv-landscape": true, "tv-poster": true,
}

const shareVariantMessage = "Input should be 'landscape-card', 'poster-card', 'photo-tile', 'photo-screen', 'gallery-tile', 'reel-still', 'tv-landscape' or 'tv-poster'"

type sharePublicView struct {
	RequiresPassword bool   `json:"requires_password"`
	Unlocked         bool   `json:"unlocked"`
	ExpiresAt        string `json:"expires_at"`
	MediaItemID      *int64 `json:"media_item_id"`
	CollectionID     *int64 `json:"collection_id"`
}

type shareUnlockPayload struct {
	S   string `json:"s"`
	PV  int    `json:"pv"`
	Exp int64  `json:"exp"`
}

type sharedCollectionItemView struct {
	MediaItemID int64   `json:"media_item_id"`
	Title       string  `json:"title"`
	Year        *int    `json:"year"`
	Kind        string  `json:"kind"`
	PosterURL   *string `json:"poster_url"`
}

type sharedCollectionView struct {
	Name      string                     `json:"name"`
	ItemCount int                        `json:"item_count"`
	Items     []sharedCollectionItemView `json:"items"`
}

type sharedFileView struct {
	ID              int64                `json:"id"`
	SizeBytes       int64                `json:"size_bytes"`
	Container       *string              `json:"container"`
	Resolution      *string              `json:"resolution"`
	VideoCodec      *string              `json:"video_codec"`
	HDR             *string              `json:"hdr"`
	BitDepth        *int                 `json:"bit_depth"`
	DurationSeconds *int                 `json:"duration_seconds"`
	MediaSource     *string              `json:"media_source"`
	SeasonNumber    int                  `json:"season_number"`
	EpisodeNumber   int                  `json:"episode_number"`
	Missing         bool                 `json:"missing"`
	State           string               `json:"state"`
	AudioStreams    []audioStreamView    `json:"audio_streams"`
	SubtitleStreams []subtitleStreamView `json:"subtitle_streams"`
	Chapters        any                  `json:"chapters"`
}

type sharedItemView struct {
	MediaItemID   int64            `json:"media_item_id"`
	Kind          string           `json:"kind"`
	TMDBID        *int64           `json:"tmdb_id"`
	IMDBID        *string          `json:"imdb_id"`
	DoubanID      *string          `json:"douban_id"`
	Title         string           `json:"title"`
	OriginalTitle string           `json:"original_title"`
	Year          *int             `json:"year"`
	PosterURL     *string          `json:"poster_url"`
	BackdropURL   *string          `json:"backdrop_url"`
	PrimaryAspect float64          `json:"primary_aspect"`
	LocalMeta     *itemMetaView    `json:"local_meta"`
	Files         []sharedFileView `json:"files"`
	Seasons       []int            `json:"seasons"`
	ExpiresAt     string           `json:"expires_at"`
}

func (a *App) registerSharePublicRoutes(r chi.Router) {
	r.Get("/api/v1/share/{slug}", a.handleShareProbe)
	r.Post("/api/v1/share/{slug}/unlock", a.handleShareUnlock)
	r.Get("/api/v1/share/{slug}/collection", a.handleShareCollection)
	r.Get("/api/v1/share/{slug}/item", a.handleShareItem)
	r.Get("/api/v1/share/{slug}/episodes", a.handleShareEpisodes)
	r.Get("/api/v1/share/{slug}/artwork", a.handleShareArtwork)
	r.Get("/api/v1/share/{slug}/images/assets/*", a.handleShareAsset)
	r.Get("/api/v1/share/{slug}/images/people/*", a.handleSharePersonAvatar)
	r.Get("/api/v1/share/{slug}/images/proxy", a.handleShareImageProxy)
	r.Get("/api/v1/share/{slug}/files/{file_id}/thumb", a.handleShareThumb)
	a.registerSharePlaybackRoutes(r)
}

func shareSlugParam(w http.ResponseWriter, r *http.Request, locale string) (string, bool) {
	slug := chi.URLParam(r, "slug")
	if utf8.RuneCountInString(slug) > shareMaxSlugLength {
		validationError(w, r, locale, []map[string]any{
			detail("string_too_long", []string{"path", "slug"}, "String should have at most 32 characters", slug),
		})
		return "", false
	}
	return slug, true
}

func shareQueryRaw(r *http.Request, key string) (string, bool) {
	vals, present := r.URL.Query()[key]
	if !present {
		return "", false
	}
	if len(vals) == 0 {
		return "", true
	}
	return vals[0], true
}

func shareValidateW(r *http.Request, details *[]map[string]any) {
	raw, present := shareQueryRaw(r, "w")
	if !present {
		return
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		*details = append(*details, detail("int_parsing", []string{"query", "w"}, "Input should be a valid integer, unable to parse string as an integer", raw))
	} else if v < 1 {
		*details = append(*details, detail("greater_than_equal", []string{"query", "w"}, "Input should be greater than or equal to 1", raw))
	} else if v > 10000 {
		*details = append(*details, detail("less_than_equal", []string{"query", "w"}, "Input should be less than or equal to 10000", raw))
	}
}

func shareValidateVariant(r *http.Request, details *[]map[string]any) {
	raw, present := shareQueryRaw(r, "variant")
	if !present {
		return
	}
	if !shareImageVariants[raw] {
		*details = append(*details, detail("literal_error", []string{"query", "variant"}, shareVariantMessage, raw))
	}
}

func shareValidateOptionalInt(r *http.Request, key string, details *[]map[string]any) *int64 {
	raw, present := shareQueryRaw(r, key)
	if !present {
		return nil
	}
	v, ok := int64Param(raw)
	if !ok {
		*details = append(*details, detail("int_parsing", []string{"query", key}, "Input should be a valid integer, unable to parse string as an integer", raw))
		return nil
	}
	return &v
}

func (a *App) loadPublicShare(ctx context.Context, slug string) (*library.MediaShare, error) {
	row, err := a.Library.ShareBySlug(ctx, slug)
	if err != nil {
		return nil, err
	}
	if row == nil || row.RevokedAt != nil {
		return nil, apperr.New(http.StatusNotFound, "SHARE_NOT_FOUND", "errors.share.cancelled", nil)
	}
	if !row.ExpiresAt.After(time.Now().UTC()) {
		return nil, apperr.New(http.StatusNotFound, "SHARE_EXPIRED", "errors.share.expired", nil)
	}
	return row, nil
}

func (a *App) shareLoad(w http.ResponseWriter, r *http.Request, locale, slug string) (*library.MediaShare, bool) {
	row, err := a.loadPublicShare(r.Context(), slug)
	if err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	return row, true
}

func (a *App) sharePassword(row *library.MediaShare) (*string, error) {
	if row.PasswordEncrypted == nil || *row.PasswordEncrypted == "" {
		return nil, nil
	}
	plain, err := a.Box.Decrypt(*row.PasswordEncrypted)
	if err != nil {
		return nil, err
	}
	return &plain, nil
}

func (a *App) shareUnlocked(ctx context.Context, row *library.MediaShare, cookie string) (bool, error) {
	if row.PasswordEncrypted == nil || *row.PasswordEncrypted == "" {
		return true, nil
	}
	if cookie == "" {
		return false, nil
	}
	secret, err := a.Auth.GetSessionSecret(ctx)
	if err != nil {
		return false, err
	}
	var payload shareUnlockPayload
	if err := cryptox.NewURLSafeSerializer(secret, shareTokenSalt).Loads(cookie, &payload); err != nil {
		return false, nil
	}
	return payload.S == row.Slug && payload.PV == row.PasswordVersion && payload.Exp > time.Now().Unix(), nil
}

func (a *App) shareAccessFor(w http.ResponseWriter, r *http.Request, locale, slug string) (*library.MediaShare, bool) {
	row, ok := a.shareLoad(w, r, locale, slug)
	if !ok {
		return nil, false
	}
	unlocked, err := a.shareUnlocked(r.Context(), row, requestCookie(r, shareCookieName))
	if err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	if !unlocked {
		writeAppError(w, r, locale, apperr.New(http.StatusUnauthorized, "SHARE_LOCKED", "errors.share.passwordRequired", nil))
		return nil, false
	}
	return row, true
}

func (a *App) sharePublicResponse(row *library.MediaShare, unlocked bool) sharePublicView {
	view := sharePublicView{
		RequiresPassword: row.PasswordEncrypted != nil && *row.PasswordEncrypted != "",
		Unlocked:         unlocked,
		ExpiresAt:        settings.FormatAPITime(row.ExpiresAt),
	}
	if unlocked {
		view.MediaItemID = row.MediaItemID
		view.CollectionID = row.CollectionID
	}
	return view
}

func (a *App) handleShareProbe(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	slug, ok := shareSlugParam(w, r, locale)
	if !ok {
		return
	}
	row, ok := a.shareLoad(w, r, locale, slug)
	if !ok {
		return
	}
	unlocked, err := a.shareUnlocked(r.Context(), row, requestCookie(r, shareCookieName))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, a.sharePublicResponse(row, unlocked), "success")
}

func parseShareUnlockPayload(body []byte) (string, []map[string]any) {
	var raw any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return "", []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})}
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return "", []map[string]any{detail("model_attributes_type", []string{"body"}, "Input should be a valid dictionary or object to extract fields from", raw)}
	}
	v, present := obj["password"]
	if !present {
		return "", []map[string]any{detail("missing", []string{"body", "password"}, "Field required", raw)}
	}
	s, ok := v.(string)
	if !ok {
		return "", []map[string]any{detail("string_type", []string{"body", "password"}, "Input should be a valid string", v)}
	}
	if utf8.RuneCountInString(s) > shareMaxUnlockPassLen {
		return "", []map[string]any{detail("string_too_long", []string{"body", "password"}, "String should have at most 64 characters", s)}
	}
	return s, nil
}

func (a *App) shareCheckPassword(row *library.MediaShare, password string) error {
	key := "share:" + row.Slug
	if err := a.Auth.EnsureThrottleAllowed(key); err != nil {
		var appErr *apperr.Error
		if errors.As(err, &appErr) && appErr.Code == "TOO_MANY_ATTEMPTS" {
			return apperr.New(appErr.Status, appErr.Code, "errors.share.rateLimited", appErr.Params)
		}
		return err
	}
	expected, err := a.sharePassword(row)
	if err != nil {
		return err
	}
	if expected == nil {
		return nil
	}
	if subtle.ConstantTimeCompare([]byte(*expected), []byte(strings.TrimSpace(password))) != 1 {
		a.Auth.RecordThrottleFailure(key)
		return apperr.New(http.StatusUnauthorized, "SHARE_PASSWORD_INVALID", "errors.share.wrongPassword", nil)
	}
	a.Auth.ResetThrottle(key)
	return nil
}

func (a *App) shareIssueUnlockToken(ctx context.Context, row *library.MediaShare) (string, int, error) {
	now := time.Now().UTC()
	remaining := int(row.ExpiresAt.Sub(now).Seconds())
	maxAge := remaining
	if maxAge > shareUnlockCookieTTL {
		maxAge = shareUnlockCookieTTL
	}
	if maxAge < 1 {
		maxAge = 1
	}
	payload := shareUnlockPayload{S: row.Slug, PV: row.PasswordVersion, Exp: now.Unix() + int64(maxAge)}
	token, err := a.Auth.SignPayload(ctx, shareTokenSalt, payload)
	if err != nil {
		return "", 0, err
	}
	return token, maxAge, nil
}

func (a *App) handleShareUnlock(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	slug, ok := shareSlugParam(w, r, locale)
	if !ok {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	password, details := parseShareUnlockPayload(body)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	row, ok := a.shareLoad(w, r, locale, slug)
	if !ok {
		return
	}
	if err := a.shareCheckPassword(row, password); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row.PasswordEncrypted != nil && *row.PasswordEncrypted != "" {
		token, maxAge, err := a.shareIssueUnlockToken(ctx, row)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		path := a.Cfg.APIV1Prefix + "/share/" + slug
		appendSetCookiePath(w, shareCookieName, token, path, maxAge, a.Cfg.SessionCookieSecure)
	}
	writeOK(w, a.sharePublicResponse(row, true), i18n.T(locale, "library.shares.unlocked", nil))
}

// -- visibility and grant helpers -------------------------------------------

func (a *App) shareCoversItem(ctx context.Context, row *library.MediaShare, itemID int64) (bool, error) {
	if row.CollectionID == nil {
		return row.MediaItemID != nil && *row.MediaItemID == itemID, nil
	}
	collection, err := a.loadCollectionRow(ctx, *row.CollectionID)
	if err != nil {
		return false, err
	}
	if collection == nil {
		return false, nil
	}
	items, err := a.collectionResolveItems(ctx, collection, &collectionScope{}, collectionQuery{onlyItemID: &itemID})
	if err != nil {
		return false, err
	}
	return len(items) > 0, nil
}

func (a *App) shareVisibleLibraries(ctx context.Context, row *library.MediaShare) (map[int64]bool, error) {
	if row.LibraryID != nil {
		return map[int64]bool{*row.LibraryID: true}, nil
	}
	return a.Library.VisibleIDs(ctx, &auth.Principal{Kind: "admin", IsAdmin: true})
}

func (a *App) assertShareItemVisible(ctx context.Context, row *library.MediaShare, itemID int64) error {
	covers, err := a.shareCoversItem(ctx, row, itemID)
	if err != nil {
		return err
	}
	if !covers {
		return apperr.NotFound("errors.library.itemMissing", nil)
	}
	libs := map[int64]bool{}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT library_id FROM library_file
WHERE media_item_id = ? AND library_id IS NOT NULL`, itemID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var libID int64
		if err := rows.Scan(&libID); err != nil {
			_ = rows.Close()
			return err
		}
		libs[libID] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(libs) == 0 {
		var scrape sql.NullInt64
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT scrape_library_id FROM media_item WHERE id = ?`, itemID).Scan(&scrape)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if !scrape.Valid {
			return nil
		}
		libs[scrape.Int64] = true
	}
	visible, err := a.shareVisibleLibraries(ctx, row)
	if err != nil {
		return err
	}
	for libID := range libs {
		if visible[libID] {
			return nil
		}
	}
	return apperr.NotFound("errors.library.itemMissing", nil)
}

func (a *App) shareResolveItem(row *library.MediaShare, itemParam *int64) (int64, error) {
	if row.CollectionID == nil {
		if row.MediaItemID == nil {
			return 0, apperr.NotFound("errors.share.mediaMissing", nil)
		}
		return *row.MediaItemID, nil
	}
	if itemParam == nil {
		return 0, apperr.NotFound("errors.share.collectionItemRequired", nil)
	}
	return *itemParam, nil
}

func (a *App) shareSharedLibrary(ctx context.Context, row *library.MediaShare, itemID int64) (int64, error) {
	if row.LibraryID != nil {
		return *row.LibraryID, nil
	}
	var libID int64
	err := a.DB.SQL.QueryRowContext(ctx, `
SELECT library_id FROM library_file
WHERE media_item_id = ? AND state != 'trashed' AND library_id IS NOT NULL
LIMIT 1`, itemID).Scan(&libID)
	if err == sql.ErrNoRows {
		return 0, apperr.NotFound("errors.share.mediaMissing", nil)
	}
	if err != nil {
		return 0, err
	}
	return libID, nil
}

// shareAssertItemInLibrary mirrors Python _item_rows: the item must exist and
// have at least one ledger row in the given library.
func (a *App) shareAssertItemInLibrary(ctx context.Context, libID, itemID int64) error {
	var one int
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT 1 FROM library WHERE id = ?`, libID).Scan(&one)
	if err == sql.ErrNoRows {
		return apperr.NotFound("errors.library.configMissing", map[string]any{"id": libID})
	}
	if err != nil {
		return err
	}
	var title string
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT title FROM media_item WHERE id = ?`, itemID).Scan(&title)
	if err == sql.ErrNoRows {
		return apperr.NotFound("errors.library.itemRemoved", nil)
	}
	if err != nil {
		return err
	}
	err = a.DB.SQL.QueryRowContext(ctx, `
SELECT 1 FROM library_file WHERE library_id = ? AND media_item_id = ? LIMIT 1`, libID, itemID).Scan(&one)
	if err == sql.ErrNoRows {
		return apperr.NotFound("errors.library.itemHasNoFiles", map[string]any{"title": title})
	}
	return err
}

func (a *App) shareRequireLibrary(ctx context.Context, libID int64) error {
	var one int
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT 1 FROM library WHERE id = ?`, libID).Scan(&one)
	if err == sql.ErrNoRows {
		return apperr.NotFound("errors.library.configMissing", map[string]any{"id": libID})
	}
	return err
}

// -- URL rewriting and item projection --------------------------------------

func shareQuote(raw string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&0x0f])
	}
	return b.String()
}

func shareRewriteURL(raw *string, slug string, libraryID, mediaItemID int64) *string {
	if raw == nil {
		return nil
	}
	u := *raw
	if u == "" {
		return raw
	}
	if strings.HasPrefix(u, "http") {
		v := "/share/" + slug + "/images/proxy?url=" + shareQuote(u)
		return &v
	}
	if strings.HasPrefix(u, "/images/assets/") {
		v := "/share/" + slug + "/images/assets/" + u[len("/images/assets/"):]
		return &v
	}
	if strings.HasPrefix(u, "/images/people/") {
		v := "/share/" + slug + "/images/people/" + u[len("/images/people/"):]
		return &v
	}
	artPrefix := fmt.Sprintf("/libraries/%d/items/%d/artwork", libraryID, mediaItemID)
	if strings.HasPrefix(u, artPrefix) {
		v := "/share/" + slug + "/artwork" + u[len(artPrefix):]
		return &v
	}
	const thumbPrefix = "/libraries/files/"
	if strings.HasPrefix(u, thumbPrefix) && strings.HasSuffix(u, "/thumb") {
		v := "/share/" + slug + "/files/" + u[len(thumbPrefix):]
		return &v
	}
	return nil
}

func shareGrantLibraryID(row *library.MediaShare) int64 {
	if row.LibraryID == nil {
		return 0
	}
	return *row.LibraryID
}

func rewriteShareCredits(items []any, rw func(*string) *string) []any {
	out := make([]any, 0, len(items))
	for _, raw := range items {
		m, ok := raw.(map[string]any)
		if !ok {
			out = append(out, raw)
			continue
		}
		cp := make(map[string]any, len(m))
		for k, v := range m {
			cp[k] = v
		}
		if s, ok := cp["thumb_url"].(string); ok && s != "" {
			if rewritten := rw(&s); rewritten == nil {
				cp["thumb_url"] = nil
			} else {
				cp["thumb_url"] = *rewritten
			}
		}
		out = append(out, cp)
	}
	return out
}

func rewriteShareChapters(raw any, rw func(*string) *string) any {
	if raw == nil {
		return nil
	}
	list, ok := raw.([]chapterView)
	if !ok {
		return raw
	}
	out := make([]chapterView, len(list))
	copy(out, list)
	for i := range out {
		out[i].ImageURL = rw(out[i].ImageURL)
	}
	return out
}

func (a *App) projectSharedItem(detail itemDetailView, row *library.MediaShare) sharedItemView {
	rw := func(u *string) *string {
		return shareRewriteURL(u, row.Slug, shareGrantLibraryID(row), detail.MediaItemID)
	}
	var localMeta *itemMetaView
	if detail.LocalMeta != nil {
		cp := *detail.LocalMeta
		cp.NFOName = ""
		cp.DirectorCredits = rewriteShareCredits(cp.DirectorCredits, rw)
		cp.Actors = rewriteShareCredits(cp.Actors, rw)
		localMeta = &cp
	}
	files := make([]sharedFileView, 0, len(detail.Files))
	for _, f := range detail.Files {
		subs := make([]subtitleStreamView, 0, len(f.SubtitleStreams))
		for _, s := range f.SubtitleStreams {
			s.FileName = nil
			subs = append(subs, s)
		}
		var audio []audioStreamView
		if f.AudioStreams != nil {
			audio = append([]audioStreamView(nil), f.AudioStreams...)
		}
		files = append(files, sharedFileView{
			ID: f.ID, SizeBytes: f.SizeBytes, Container: f.Container, Resolution: f.Resolution,
			VideoCodec: f.VideoCodec, HDR: f.HDR, BitDepth: f.BitDepth,
			DurationSeconds: f.DurationSeconds, MediaSource: f.MediaSource,
			SeasonNumber: f.SeasonNumber, EpisodeNumber: f.EpisodeNumber,
			Missing: f.Missing, State: f.State, AudioStreams: audio,
			SubtitleStreams: subs, Chapters: rewriteShareChapters(f.Chapters, rw),
		})
	}
	seasons := detail.Seasons
	if seasons == nil {
		seasons = []int{}
	}
	return sharedItemView{
		MediaItemID: detail.MediaItemID, Kind: detail.Kind, TMDBID: detail.TMDBID,
		IMDBID: detail.IMDBID, DoubanID: detail.DoubanID, Title: detail.Title,
		OriginalTitle: detail.OriginalTitle, Year: detail.Year,
		PosterURL: rw(detail.PosterURL), BackdropURL: rw(detail.BackdropURL),
		PrimaryAspect: detail.PrimaryAspect, LocalMeta: localMeta, Files: files,
		Seasons: seasons, ExpiresAt: settings.FormatAPITime(row.ExpiresAt),
	}
}

func (a *App) shareLoadItemDetail(ctx context.Context, row *library.MediaShare, itemID int64) (itemDetailView, error) {
	libID, err := a.shareSharedLibrary(ctx, row, itemID)
	if err != nil {
		return itemDetailView{}, err
	}
	if err := a.shareRequireLibrary(ctx, libID); err != nil {
		return itemDetailView{}, err
	}
	li, err := a.loadItem(ctx, libID, itemID, shareVisitorMemberID)
	if err != nil {
		return itemDetailView{}, err
	}
	if li == nil {
		var title string
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT title FROM media_item WHERE id = ?`, itemID).Scan(&title)
		if err == sql.ErrNoRows {
			return itemDetailView{}, apperr.NotFound("errors.library.itemRemoved", nil)
		}
		if err != nil {
			return itemDetailView{}, err
		}
		return itemDetailView{}, apperr.NotFound("errors.library.itemHasNoFiles", map[string]any{"title": title})
	}
	return a.buildItemDetail(ctx, li, libID, false), nil
}

// -- collection / item / episodes -------------------------------------------

func (a *App) handleShareCollection(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	slug, ok := shareSlugParam(w, r, locale)
	if !ok {
		return
	}
	row, ok := a.shareAccessFor(w, r, locale, slug)
	if !ok {
		return
	}
	if row.CollectionID == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.share.notCollection", nil))
		return
	}
	collection, err := a.loadCollectionRow(ctx, *row.CollectionID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if collection == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.collections.missing", nil))
		return
	}
	items, err := a.collectionResolveItems(ctx, collection, &collectionScope{}, collectionQuery{})
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views := make([]sharedCollectionItemView, 0, len(items))
	for i := range items {
		li := &items[i]
		views = append(views, sharedCollectionItemView{
			MediaItemID: li.view.MediaItemID,
			Title:       li.view.Title,
			Year:        li.view.Year,
			Kind:        li.view.Kind,
			PosterURL:   shareRewriteURL(li.view.PosterURL, row.Slug, 0, li.view.MediaItemID),
		})
	}
	if err := a.Library.TouchShareView(ctx, row.ID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, sharedCollectionView{Name: collection.Name, ItemCount: len(views), Items: views}, "success")
}

func (a *App) handleShareItem(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	slug, ok := shareSlugParam(w, r, locale)
	if !ok {
		return
	}
	row, ok := a.shareAccessFor(w, r, locale, slug)
	if !ok {
		return
	}
	var details []map[string]any
	itemParam := shareValidateOptionalInt(r, "item", &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	itemID, err := a.shareResolveItem(row, itemParam)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.assertShareItemVisible(ctx, row, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	detail, err := a.shareLoadItemDetail(ctx, row, itemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view := a.projectSharedItem(detail, row)
	if err := a.Library.TouchShareView(ctx, row.ID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleShareEpisodes(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	slug, ok := shareSlugParam(w, r, locale)
	if !ok {
		return
	}
	row, ok := a.shareAccessFor(w, r, locale, slug)
	if !ok {
		return
	}
	var details []map[string]any
	seasonRaw, present := shareQueryRaw(r, "season_number")
	if !present {
		details = append(details, detail("missing", []string{"query", "season_number"}, "Field required", nil))
	} else if season, ok := int64Param(seasonRaw); !ok {
		details = append(details, detail("int_parsing", []string{"query", "season_number"}, "Input should be a valid integer", seasonRaw))
	} else if season < 0 {
		details = append(details, detail("greater_than_equal", []string{"query", "season_number"}, "Input should be greater than or equal to 0", seasonRaw))
	}
	itemParam := shareValidateOptionalInt(r, "item", &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	season, _ := int64Param(seasonRaw)
	itemID, err := a.shareResolveItem(row, itemParam)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.assertShareItemVisible(ctx, row, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	libID, err := a.shareSharedLibrary(ctx, row, itemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.shareAssertItemInLibrary(ctx, libID, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	resp, err := a.buildEpisodes(ctx, itemID, int(season), shareVisitorMemberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for i := range resp.Episodes {
		resp.Episodes[i].StillURL = shareRewriteURL(resp.Episodes[i].StillURL, row.Slug, shareGrantLibraryID(row), itemID)
	}
	writeOK(w, resp, "success")
}

// -- images -----------------------------------------------------------------

func shareValidateAssetQuery(r *http.Request, details *[]map[string]any) {
	shareValidateVariant(r, details)
	shareValidateW(r, details)
	if raw, present := shareQueryRaw(r, "v"); present {
		if utf8.RuneCountInString(raw) > 32 {
			*details = append(*details, detail("string_too_long", []string{"query", "v"}, "String should have at most 32 characters", raw))
		}
	}
}

func (a *App) handleShareArtwork(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	slug, ok := shareSlugParam(w, r, locale)
	if !ok {
		return
	}
	row, ok := a.shareAccessFor(w, r, locale, slug)
	if !ok {
		return
	}
	kind := "poster"
	if raw, present := shareQueryRaw(r, "kind"); present {
		kind = raw
	}
	var details []map[string]any
	if kind != "poster" && kind != "fanart" {
		details = append(details, detail("literal_error", []string{"query", "kind"}, "Input should be 'poster' or 'fanart'", kind))
	}
	itemParam := shareValidateOptionalInt(r, "item", &details)
	shareValidateW(r, &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	itemID, err := a.shareResolveItem(row, itemParam)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row.CollectionID != nil {
		if err := a.assertShareItemVisible(ctx, row, itemID); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	libID, err := a.shareSharedLibrary(ctx, row, itemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.shareAssertItemInLibrary(ctx, libID, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	path, err := a.Library.LocalItemArtwork(ctx, libID, itemID, kind)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if path == "" {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.localArtworkMissing", nil))
		return
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.localArtworkMissing", nil))
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	serveFileWithRanges(w, r, path, info.Size(), localArtworkContentType(path))
}

func shareAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (a *App) handleShareAsset(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	slug, ok := shareSlugParam(w, r, locale)
	if !ok {
		return
	}
	row, ok := a.shareAccessFor(w, r, locale, slug)
	if !ok {
		return
	}
	var details []map[string]any
	shareValidateAssetQuery(r, &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	rel := chi.URLParam(r, "*")
	head := strings.SplitN(rel, "/", 2)[0]
	if !shareAllDigits(head) {
		writeAppError(w, r, locale, apperr.NotFound("errors.share.artworkMissing", nil))
		return
	}
	itemID, err := strconv.ParseInt(head, 10, 64)
	if err != nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.share.artworkMissing", nil))
		return
	}
	if err := a.assertShareItemVisible(ctx, row, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	target, ok := resolveUnderRoot(filepath.Join(a.Cfg.MetadataDir, "images"), rel)
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.images.assetMissing", nil))
		return
	}
	if !serveLocalFile(w, r, target, "", "public, max-age=86400", "") {
		writeAppError(w, r, locale, apperr.NotFound("errors.images.assetMissing", nil))
	}
}

func (a *App) handleSharePersonAvatar(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	slug, ok := shareSlugParam(w, r, locale)
	if !ok {
		return
	}
	if _, ok := a.shareAccessFor(w, r, locale, slug); !ok {
		return
	}
	var details []map[string]any
	shareValidateW(r, &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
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

func (a *App) handleShareImageProxy(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	slug, ok := shareSlugParam(w, r, locale)
	if !ok {
		return
	}
	if _, ok := a.shareAccessFor(w, r, locale, slug); !ok {
		return
	}
	var details []map[string]any
	rawURL, present := shareQueryRaw(r, "url")
	if !present {
		details = append(details, detail("missing", []string{"query", "url"}, "Field required", nil))
	} else if utf8.RuneCountInString(rawURL) < 1 {
		details = append(details, detail("string_too_short", []string{"query", "url"}, "String should have at least 1 character", rawURL))
	} else if utf8.RuneCountInString(rawURL) > 2048 {
		details = append(details, detail("string_too_long", []string{"query", "url"}, "String should have at most 2048 characters", rawURL))
	}
	shareValidateVariant(r, &details)
	shareValidateW(r, &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	data, contentType, err := a.shareProxyFetch(ctx, rawURL)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (a *App) handleShareThumb(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	slug, ok := shareSlugParam(w, r, locale)
	if !ok {
		return
	}
	row, ok := a.shareAccessFor(w, r, locale, slug)
	if !ok {
		return
	}
	rawFileID := chi.URLParam(r, "file_id")
	fileID, ok := int64Param(rawFileID)
	var details []map[string]any
	if !ok {
		details = append(details, detail("int_parsing", []string{"path", "file_id"}, "Input should be a valid integer, unable to parse string as an integer", rawFileID))
	}
	shareValidateW(r, &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	f, err := a.m4LoadFile(ctx, fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if f == nil || f.MediaItemID == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.share.fileMissing", nil))
		return
	}
	if row.LibraryID != nil && (f.LibraryID == nil || *f.LibraryID != *row.LibraryID) {
		writeAppError(w, r, locale, apperr.NotFound("errors.share.fileMissing", nil))
		return
	}
	if err := a.assertShareItemVisible(ctx, row, *f.MediaItemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if f.LibraryID != nil {
		visible, err := a.shareVisibleLibraries(ctx, row)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if !visible[*f.LibraryID] {
			writeAppError(w, r, locale, apperr.NotFound("errors.library.configMissing", map[string]any{"id": *f.LibraryID}))
			return
		}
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
