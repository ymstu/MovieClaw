package library

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/pan115"
	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

// ShareImportInput describes one import request from a cloud share into a
// library. Cookie decryption is done by the HTTP/job layer so the library
// service never touches encrypted storage secrets.
type ShareImportInput struct {
	LibraryID int64
	AccountID *int64
	Provider  string
	Links     []string
	Title     string
	// TMDBID pins the imported files to a TMDB entry chosen on the detail
	// page. Zero falls back to name-based identification.
	TMDBID    int64
	BaseURL   string
	Cookie    string
	UserAgent string
	Client    *pan115.Client
}

// ShareImportResult is the job result payload.
type ShareImportResult struct {
	Sources      int      `json:"sources"`
	Files        int      `json:"files"`
	Imported     int      `json:"imported"`
	Skipped      int      `json:"skipped"`
	InvalidLinks []string `json:"invalid_links"`
}

// ShareSourceView is the API view of a library share source.
type ShareSourceView struct {
	ID            int64   `json:"id"`
	LibraryID     int64   `json:"library_id"`
	AccountID     *int64  `json:"account_id"`
	Provider      string  `json:"provider"`
	ShareCode     string  `json:"share_code"`
	ReceiveCode   string  `json:"receive_code"`
	ShareURL      string  `json:"share_url"`
	Title         string  `json:"title"`
	Status        string  `json:"status"`
	StatusMessage *string `json:"status_message"`
	LastCheckedAt *string `json:"last_checked_at"`
	FileCount     int64   `json:"file_count"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
}

// SharePlaybackInfo is the resolved share metadata needed to fetch a direct
// link for a library file.
type SharePlaybackInfo struct {
	ShareFileID   int64
	ShareSourceID int64
	LibraryID     int64
	AccountID     *int64
	ShareCode     string
	ReceiveCode   string
	FileID        string
	FilePath      string
	FileName      string
	SourceStatus  string
	PublicToken   string
}

// ShareHealthSource is one active share source plus its account binding.
type ShareHealthSource struct {
	ID            int64
	LibraryID     int64
	AccountID     *int64
	Provider      string
	ShareCode     string
	ReceiveCode   string
	Title         string
	Status        string
	LastCheckedAt *string
}

type virtualFileInfo struct {
	name string
	size int64
	mod  time.Time
}

func (v virtualFileInfo) Name() string       { return v.name }
func (v virtualFileInfo) Size() int64        { return v.size }
func (v virtualFileInfo) Mode() os.FileMode  { return 0o644 }
func (v virtualFileInfo) ModTime() time.Time { return v.mod }
func (v virtualFileInfo) IsDir() bool        { return false }
func (v virtualFileInfo) Sys() any           { return nil }

func shareCleanPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = path.Clean("/" + p)
	return strings.TrimPrefix(p, "/")
}

func newPublicToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func shareFileAllowed(entry pan115.ShareEntry, kind string) bool {
	if entry.IsDir || entry.ID == "" {
		return false
	}
	ext := strings.ToLower(filepath.Ext(entry.Name))
	if ext == ".strm" || !scanVideoExts[ext] {
		return false
	}
	if kind == "movie" || kind == "tv" {
		if strings.Contains(strings.ToLower(entry.Name), "sample") {
			return false
		}
	}
	for _, seg := range strings.Split(shareCleanPath(entry.Path), "/") {
		if seg != "" && scanSkipDir(seg, kind) {
			return false
		}
	}
	return true
}

type importProfileKey struct {
	kind   string
	tmdbID int64
}

// importCache deduplicates TMDB lookups and display-table writes while one
// share import ingests many files of the same show.
type importCache struct {
	profiles map[importProfileKey]*MediaProfile
	stored   map[importProfileKey]int64
	seasons  map[importProfileKey][]int
	search   map[importSearchKey][]*resolveCandidate
	details  map[importDetailKey]map[string]any
	scrape   *scrapeconf.ScrapeSetting
}

type importSearchKey struct {
	kind     string
	query    string
	language string
	year     int
}

type importDetailKey struct {
	kind     string
	tmdbID   int64
	language string
}

type importCacheContextKey struct{}

func withImportCache(ctx context.Context) (context.Context, *importCache) {
	cache := &importCache{
		profiles: map[importProfileKey]*MediaProfile{},
		stored:   map[importProfileKey]int64{},
		seasons:  map[importProfileKey][]int{},
		search:   map[importSearchKey][]*resolveCandidate{},
		details:  map[importDetailKey]map[string]any{},
	}
	return context.WithValue(ctx, importCacheContextKey{}, cache), cache
}

func importCacheFrom(ctx context.Context) *importCache {
	cache, _ := ctx.Value(importCacheContextKey{}).(*importCache)
	return cache
}

func fetchProfileCached(ctx context.Context, client *tmdb.Client, kind string, tmdbID int64, opts ProfileFetchOptions) (*MediaProfile, error) {
	cache := importCacheFrom(ctx)
	key := importProfileKey{kind: kind, tmdbID: tmdbID}
	if cache != nil {
		if profile, ok := cache.profiles[key]; ok {
			return profile, nil
		}
	}
	profile, err := FetchProfile(ctx, client, kind, tmdbID, opts)
	if err != nil {
		return nil, err
	}
	if cache != nil {
		cache.profiles[key] = profile
	}
	return profile, nil
}

func importCacheSetSeasons(ctx context.Context, kind string, tmdbID int64, profile *MediaProfile) {
	cache := importCacheFrom(ctx)
	if cache == nil || profile == nil || kind != "tv" {
		return
	}
	numbers := make([]int, 0, len(profile.Seasons))
	for _, season := range profile.Seasons {
		numbers = append(numbers, season.SeasonNumber)
	}
	sort.Ints(numbers)
	cache.seasons[importProfileKey{kind: kind, tmdbID: tmdbID}] = numbers
}

// ImportShare imports one or more 115 share links into a library. Normal
// libraries get .strm files pointing at the stable MovieClaw share playback
// endpoint; virtual libraries get library_file rows linked to share files.
func (s *Service) ImportShare(ctx context.Context, in ShareImportInput) (*ShareImportResult, error) {
	ctx, _ = withImportCache(ctx)
	meta, err := s.Meta(ctx, in.LibraryID)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, fmt.Errorf("library %d not found", in.LibraryID)
	}
	if meta.Source != "tmdb" || (meta.Kind != "movie" && meta.Kind != "tv") {
		return nil, fmt.Errorf("library %d does not support share import", in.LibraryID)
	}
	if in.Client == nil {
		return nil, errors.New("115 client is not configured")
	}
	provider := strings.TrimSpace(in.Provider)
	if provider == "" {
		provider = "115"
	}
	if provider != "115" {
		return nil, fmt.Errorf("unsupported share provider %q", provider)
	}
	if !meta.IsVirtual && len(meta.RootPaths) == 0 {
		return nil, fmt.Errorf("library %d has no root path", in.LibraryID)
	}
	if in.UserAgent == "" {
		in.UserAgent = pan115.DefaultUA
	}
	now := settings.FormatDBTime(time.Now().UTC())
	nowYear := time.Now().UTC().Year()
	result := &ShareImportResult{InvalidLinks: []string{}}
	summary := &ScanSummary{LibraryID: meta.ID, Errors: []string{}, ErrorMessageList: []any{}}
	seenSources := map[string]bool{}
	seenSourceIDs := map[int64]bool{}
	var sourceIDs []int64

	for _, raw := range in.Links {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		code, receive, perr := pan115.ParseShareURL(raw)
		if perr != nil {
			result.InvalidLinks = append(result.InvalidLinks, raw)
			continue
		}
		if seenSources[code] {
			continue
		}
		seenSources[code] = true
		existing, err := s.findImportShareSource(ctx, meta.ID, provider, code)
		if err != nil {
			return nil, err
		}
		var sourceID int64
		var listing *pan115.ShareListing
		switch {
		case existing != nil && existing.OriginCode != "" && existing.Reshared:
			// Already reshared earlier: reuse our own share link and skip
			// transferring again.
			sourceID = existing.ID
			listing, err = s.listShareForImport(ctx, sourceID, in, raw, existing.ShareCode, existing.ReceiveCode, result)
			if err != nil {
				return nil, err
			}
			if listing == nil {
				continue
			}
			title := strings.TrimSpace(listing.Title)
			if title == "" {
				title = existing.Title
			}
			if err := s.markShareSourceTitle(ctx, sourceID, title); err != nil {
				return nil, err
			}
		case existing != nil && existing.OriginCode == "":
			// Legacy sources created before reshare support keep their
			// original share link untouched.
			sourceID, err = s.upsertShareSource(ctx, meta.ID, in.AccountID, provider, code, receive, raw, in.Title, now)
			if err != nil {
				return nil, err
			}
			listing, err = s.listShareForImport(ctx, sourceID, in, raw, code, receive, result)
			if err != nil {
				return nil, err
			}
			if listing == nil {
				continue
			}
			title := strings.TrimSpace(listing.Title)
			if title == "" {
				title = strings.TrimSpace(in.Title)
			}
			if err := s.markShareSourceTitle(ctx, sourceID, title); err != nil {
				return nil, err
			}
		default:
			origCode := code
			origReceive := receive
			if existing != nil {
				origCode = existing.OriginCode
				if existing.OriginReceiveCode != "" {
					origReceive = existing.OriginReceiveCode
				}
			}
			sourceID, err = s.upsertImportShareSource(ctx, meta.ID, in.AccountID, provider, origCode, origReceive, raw, in.Title, now)
			if err != nil {
				return nil, err
			}
			listing, err = s.listShareForImport(ctx, sourceID, in, raw, origCode, origReceive, result)
			if err != nil {
				return nil, err
			}
			if listing == nil {
				continue
			}
			title := strings.TrimSpace(listing.Title)
			if title == "" {
				title = strings.TrimSpace(in.Title)
			}
			if err := s.markShareSourceTitle(ctx, sourceID, title); err != nil {
				return nil, err
			}
			allowed := make([]pan115.ShareEntry, 0, len(listing.Files))
			for _, entry := range listing.Files {
				if shareFileAllowed(entry, meta.Kind) {
					allowed = append(allowed, entry)
				}
			}
			if len(allowed) > 0 {
				ownedShare, newListing, rerr := s.reshareShare(ctx, in.Client, in.Cookie, in.UserAgent, origCode, origReceive, listing, allowed)
				if rerr != nil {
					_ = s.markShareSource(ctx, sourceID, "error", rerr.Error())
					return nil, rerr
				}
				newTitle := strings.TrimSpace(newListing.Title)
				if newTitle == "" {
					newTitle = title
				}
				if err := s.adoptOwnedShareSource(ctx, sourceID, ownedShare, origCode, origReceive, newTitle, now); err != nil {
					return nil, err
				}
				listing = newListing
			}
		}
		result.Sources++
		if !seenSourceIDs[sourceID] {
			seenSourceIDs[sourceID] = true
			sourceIDs = append(sourceIDs, sourceID)
		}
		for _, entry := range listing.Files {
			if !shareFileAllowed(entry, meta.Kind) {
				continue
			}
			result.Files++
			fileID, token, linkedID, err := s.upsertShareFile(ctx, sourceID, entry, now)
			if err != nil {
				return nil, err
			}
			if meta.IsVirtual {
				imported, skipped, err := s.importVirtualShareFile(ctx, meta, sourceID, fileID, linkedID, entry, token, now, nowYear, in.TMDBID, summary)
				if err != nil {
					return nil, err
				}
				if imported {
					result.Imported++
				}
				if skipped {
					result.Skipped++
				}
				continue
			}
			rel := shareCleanPath(entry.Path)
			if rel == "" {
				rel = entry.Name
			}
			dest := filepath.Join(meta.RootPaths[0], filepath.FromSlash(rel)) + ".strm"
			if !strings.HasPrefix(dest, filepath.Clean(meta.RootPaths[0])+string(os.PathSeparator)) {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return nil, err
			}
			base := strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
			if base == "" {
				return nil, errors.New("share import requires a base URL")
			}
			if in.TMDBID > 0 {
				if err := writePinnedIdentityNFO(strings.TrimSuffix(dest, ".strm")+".nfo", meta.Kind, in.TMDBID); err != nil {
					return nil, err
				}
			}
			content := base + "/api/v1/playback/share/" + token + "\n"
			if existing, rerr := os.ReadFile(dest); rerr == nil && string(existing) == content {
				result.Skipped++
				continue
			}
			if err := os.WriteFile(dest, []byte(content), 0o644); err != nil {
				return nil, err
			}
			result.Imported++
		}
	}
	if meta.IsVirtual {
		s.downloadImportedItemAssets(ctx, meta, sourceIDs)
		if err := s.RefreshStats(ctx, meta.ID); err != nil {
			return nil, err
		}
		s.emitFilesAdded(ctx, meta.ID, summary.addedFiles)
	}
	return result, nil
}

// downloadImportedItemAssets syncs artwork for every item touched by the
// imported share sources. It is best-effort: a missing image never fails the
// import job.
func (s *Service) downloadImportedItemAssets(ctx context.Context, meta *LibraryRoots, sourceIDs []int64) {
	if len(sourceIDs) == 0 || s.AssetsRoot() == "" {
		return
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(sourceIDs)), ",")
	args := make([]any, 0, len(sourceIDs)+1)
	args = append(args, meta.ID)
	for _, id := range sourceIDs {
		args = append(args, id)
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT lf.media_item_id
FROM library_file lf
JOIN library_share_file sf ON sf.library_file_id = lf.id
WHERE lf.library_id = ? AND sf.share_source_id IN (`+placeholders+`) AND lf.ignored_at IS NULL AND lf.media_item_id IS NOT NULL`, args...)
	if err != nil {
		return
	}
	var itemIDs []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			itemIDs = append(itemIDs, id)
		}
	}
	_ = rows.Close()
	if len(itemIDs) == 0 {
		return
	}
	setting, err := s.libraryScrapeSetting(ctx, meta)
	if err != nil {
		return
	}
	for _, itemID := range itemIDs {
		rec, err := s.loadItemRecord(ctx, itemID)
		if err != nil || rec == nil || rec.Source != "tmdb" {
			continue
		}
		var tally ScrapeTally
		s.downloadItemAssets(ctx, itemID, rec, setting, false, "", &tally)
	}
}

type importShareSource struct {
	ID                int64
	ShareCode         string
	ReceiveCode       string
	Title             string
	OriginCode        string
	OriginReceiveCode string
	Reshared          bool
}

func (s *Service) findImportShareSource(ctx context.Context, libraryID int64, provider, originCode string) (*importShareSource, error) {
	var src importShareSource
	err := s.DB.SQL.QueryRowContext(ctx, `
SELECT id, share_code, receive_code, COALESCE(title, ''), COALESCE(origin_share_code, ''),
       COALESCE(origin_receive_code, ''), COALESCE(is_reshared, 0)
FROM library_share_source
WHERE library_id = ? AND provider = ? AND origin_share_code = ?
ORDER BY id LIMIT 1`, libraryID, provider, originCode).Scan(&src.ID, &src.ShareCode, &src.ReceiveCode, &src.Title, &src.OriginCode, &src.OriginReceiveCode, &src.Reshared)
	if err == nil {
		return &src, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	src = importShareSource{}
	err = s.DB.SQL.QueryRowContext(ctx, `
SELECT id, share_code, receive_code, COALESCE(title, ''), COALESCE(is_reshared, 0)
FROM library_share_source
WHERE library_id = ? AND provider = ? AND share_code = ?
  AND (origin_share_code IS NULL OR origin_share_code = '')
ORDER BY id LIMIT 1`, libraryID, provider, originCode).Scan(&src.ID, &src.ShareCode, &src.ReceiveCode, &src.Title, &src.Reshared)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &src, nil
}

func (s *Service) listShareForImport(ctx context.Context, sourceID int64, in ShareImportInput, raw, listCode, listReceive string, result *ShareImportResult) (*pan115.ShareListing, error) {
	listing, err := in.Client.ListShare(ctx, in.Cookie, in.UserAgent, listCode, listReceive)
	if err != nil {
		if pan115.IsKind(err, pan115.KindShareInvalid) {
			_ = s.markShareSource(ctx, sourceID, "invalid", err.Error())
			result.InvalidLinks = append(result.InvalidLinks, raw)
			return nil, nil
		}
		if pan115.IsKind(err, pan115.KindAuth) {
			_ = s.markShareSource(ctx, sourceID, "error", err.Error())
		}
		return nil, err
	}
	return listing, nil
}

func (s *Service) upsertImportShareSource(ctx context.Context, libraryID int64, accountID *int64, provider, code, receive, rawURL, title, now string) (int64, error) {
	var acc any
	if accountID != nil {
		acc = *accountID
	}
	_, err := s.DB.SQL.ExecContext(ctx, `
INSERT INTO library_share_source (created_at, updated_at, library_id, account_id, provider, share_code, receive_code, share_url, title, status, last_checked_at, origin_share_code, origin_receive_code, is_reshared)
VALUES (?,?,?,?,?,?,?,?,?,'active',?,?,?,0)
ON CONFLICT(library_id, provider, share_code) DO UPDATE SET
  account_id = excluded.account_id,
  receive_code = excluded.receive_code,
  share_url = excluded.share_url,
  title = CASE WHEN excluded.title <> '' THEN excluded.title ELSE library_share_source.title END,
  origin_share_code = excluded.origin_share_code,
  origin_receive_code = excluded.origin_receive_code,
  updated_at = excluded.updated_at`,
		now, now, libraryID, acc, provider, code, receive, rawURL, strings.TrimSpace(title), now, code, receive)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.DB.SQL.QueryRowContext(ctx, `SELECT id FROM library_share_source WHERE library_id = ? AND provider = ? AND share_code = ?`, libraryID, provider, code).Scan(&id)
	return id, err
}

func (s *Service) adoptOwnedShareSource(ctx context.Context, sourceID int64, owned *pan115.OwnedShare, originCode, originReceive, title, now string) error {
	_, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_share_source SET share_code = ?, receive_code = ?, share_url = ?,
  origin_share_code = ?, origin_receive_code = ?, is_reshared = 1,
  title = CASE WHEN ? <> '' THEN ? ELSE title END,
  status = 'active', status_message = NULL, last_checked_at = ?, updated_at = ?
WHERE id = ?`, owned.ShareCode, owned.ReceiveCode, owned.ShareURL, originCode, originReceive,
		title, title, now, now, sourceID)
	return err
}

func topLevelEntriesForAllowed(listing *pan115.ShareListing, allowed []pan115.ShareEntry) []pan115.ShareEntry {
	roots := map[string]pan115.ShareEntry{}
	for _, e := range listing.Files {
		p := shareCleanPath(e.Path)
		if p == "" || strings.Contains(p, "/") {
			continue
		}
		roots[p] = e
	}
	seen := map[string]bool{}
	out := []pan115.ShareEntry{}
	for _, e := range allowed {
		p := shareCleanPath(e.Path)
		if p == "" {
			p = e.Name
		}
		root := strings.SplitN(p, "/", 2)[0]
		if r, ok := roots[root]; ok {
			if !seen[r.ID] {
				seen[r.ID] = true
				out = append(out, r)
			}
			continue
		}
		if !seen[e.ID] {
			seen[e.ID] = true
			out = append(out, e)
		}
	}
	return out
}

func landedNameMatches(expected string, isDir bool, actual string) bool {
	if expected == actual {
		return true
	}
	if isDir {
		for _, suffix := range []string{"(", "（", "_", " "} {
			if strings.HasPrefix(actual, expected+suffix) {
				return true
			}
		}
		return false
	}
	ext := path.Ext(expected)
	base := strings.TrimSuffix(expected, ext)
	if ext == "" {
		for _, suffix := range []string{"(", "（", "_", " "} {
			if strings.HasPrefix(actual, expected+suffix) {
				return true
			}
		}
		return false
	}
	if !strings.EqualFold(path.Ext(actual), ext) {
		return false
	}
	actualBase := strings.TrimSuffix(actual, path.Ext(actual))
	for _, suffix := range []string{"(", "（", "_", " "} {
		if strings.HasPrefix(actualBase, base+suffix) {
			return true
		}
	}
	return false
}

func matchLandedEntries(expected []pan115.ShareEntry, fresh []pan115.DirEntry) ([]pan115.DirEntry, bool) {
	out := make([]pan115.DirEntry, len(expected))
	used := make([]bool, len(fresh))
	matched := 0
	passes := []func(exp pan115.ShareEntry, cand pan115.DirEntry) bool{
		func(exp pan115.ShareEntry, cand pan115.DirEntry) bool {
			return cand.Name == exp.Name
		},
		func(exp pan115.ShareEntry, cand pan115.DirEntry) bool {
			return landedNameMatches(exp.Name, exp.IsDir, cand.Name)
		},
		func(exp pan115.ShareEntry, cand pan115.DirEntry) bool {
			return !exp.IsDir && exp.Sha1 != "" && cand.Sha1 != "" && strings.EqualFold(exp.Sha1, cand.Sha1)
		},
		func(exp pan115.ShareEntry, cand pan115.DirEntry) bool {
			return !exp.IsDir && exp.Size > 0 && cand.Size == exp.Size
		},
	}
	for _, pass := range passes {
		for i, exp := range expected {
			if out[i].ID != "" {
				continue
			}
			for j, cand := range fresh {
				if used[j] || cand.IsDir != exp.IsDir {
					continue
				}
				if !pass(exp, cand) {
					continue
				}
				out[i] = cand
				used[j] = true
				matched++
				break
			}
		}
	}
	return out, matched == len(expected)
}

func transferWrapperName(shareCode string) string {
	code := strings.TrimSpace(shareCode)
	var b strings.Builder
	for _, r := range code {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "AmBy-share"
	}
	return "AmBy-" + b.String()
}

func listRecycleCandidates(ctx context.Context, client *pan115.Client, cookie, ua string) ([]pan115.RecycleEntry, error) {
	var candidates []pan115.RecycleEntry
	const pageSize = 100
	for page, offset := 0, 0; page < 2; page++ {
		entries, total, err := client.ListRecycleBin(ctx, cookie, ua, offset, pageSize)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, entries...)
		offset += len(entries)
		if len(entries) == 0 || offset >= total {
			break
		}
	}
	return candidates, nil
}

func revertRecycle(ctx context.Context, client *pan115.Client, cookie, ua string, rids []string) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		lastErr = client.RevertRecycleBin(ctx, cookie, ua, rids)
		if lastErr == nil {
			return nil
		}
		if pan115.IsKind(lastErr, pan115.KindRiskControl) || !strings.Contains(lastErr.Error(), "还原操作尚未执行完成") {
			return lastErr
		}
		if attempt < 2 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
	}
	return lastErr
}

// tryRestoreWrapper reuses an AmBy-* wrapper left in 最近接收 or restores one
// moved to the recycle bin by a previous failed attempt. It only accepts a
// wrapper whose children match the expected top-level entries.
func tryRestoreWrapper(ctx context.Context, client *pan115.Client, cookie, ua, dirID, wrapperName string, before []pan115.DirEntry, expected []pan115.ShareEntry) (string, []pan115.DirEntry, bool, error) {
	for _, e := range before {
		if !e.IsDir || e.Name != wrapperName {
			continue
		}
		children, err := client.ListDir(ctx, cookie, ua, e.ID)
		if err != nil {
			return "", nil, false, err
		}
		matched, ok := matchLandedEntries(expected, children)
		if !ok {
			return "", nil, false, fmt.Errorf("临时转存目录 %s 已存在但内容不匹配，请先在 115 中清理后重试", wrapperName)
		}
		return e.ID, matched, true, nil
	}
	candidates, err := listRecycleCandidates(ctx, client, cookie, ua)
	if err != nil {
		return "", nil, false, err
	}
	var rid string
	for _, cand := range candidates {
		if strings.TrimSpace(cand.ParentID) != "" && strings.TrimSpace(cand.ParentID) != strings.TrimSpace(dirID) {
			continue
		}
		// An empty AmBy-* folder is just a failed attempt's placeholder; only
		// restore a wrapper that actually contains transferred files.
		if cand.Size <= 0 {
			continue
		}
		if cand.Name == wrapperName {
			rid = cand.ID
			break
		}
	}
	if rid == "" {
		return "", nil, false, nil
	}
	if err := revertRecycle(ctx, client, cookie, ua, []string{rid}); err != nil {
		return "", nil, false, err
	}
	entries, err := client.ListDir(ctx, cookie, ua, dirID)
	if err != nil {
		return "", nil, false, err
	}
	var wrapperID string
	for _, e := range entries {
		if e.IsDir && e.Name == wrapperName {
			wrapperID = e.ID
			break
		}
	}
	if wrapperID == "" {
		return "", nil, false, fmt.Errorf("115 回收站已还原临时目录 %s，但未在最近接收中找到", wrapperName)
	}
	children, err := client.ListDir(ctx, cookie, ua, wrapperID)
	if err != nil {
		return "", nil, false, err
	}
	matched, ok := matchLandedEntries(expected, children)
	if !ok {
		return "", nil, false, fmt.Errorf("还原的临时转存目录 %s 内容不匹配", wrapperName)
	}
	return wrapperID, matched, true, nil
}

func restoreTransferredFromRecycle(ctx context.Context, client *pan115.Client, cookie, ua, dirID string, expected []pan115.ShareEntry) error {
	candidates, err := listRecycleCandidates(ctx, client, cookie, ua)
	if err != nil {
		return err
	}
	matched := make([]pan115.RecycleEntry, len(expected))
	used := make([]bool, len(candidates))
	missing := 0
	for i, exp := range expected {
		for j, cand := range candidates {
			if used[j] {
				continue
			}
			if strings.TrimSpace(dirID) != "" && strings.TrimSpace(cand.ParentID) != "" && strings.TrimSpace(cand.ParentID) != strings.TrimSpace(dirID) {
				continue
			}
			if !landedNameMatches(exp.Name, exp.IsDir, cand.Name) {
				continue
			}
			if exp.Size > 0 && cand.Size > 0 && exp.Size != cand.Size {
				continue
			}
			matched[i] = cand
			used[j] = true
			break
		}
		if matched[i].ID == "" {
			missing++
		}
	}
	if missing > 0 {
		return fmt.Errorf("115 提示该分享已经转存过，但回收站中只找到 %d/%d 个可恢复的转存条目；请先在 115 回收站还原后重试", len(expected)-missing, len(expected))
	}
	rids := make([]string, 0, len(matched))
	for _, m := range matched {
		rids = append(rids, m.ID)
	}
	return revertRecycle(ctx, client, cookie, ua, rids)
}

func waitLandedEntries(ctx context.Context, client *pan115.Client, cookie, ua, dirID string, before map[string]bool, expected []pan115.ShareEntry) ([]pan115.DirEntry, error) {
	var last []pan115.DirEntry
	for attempt := 0; attempt < 4; attempt++ {
		entries, err := client.ListDir(ctx, cookie, ua, dirID)
		if err != nil {
			return last, err
		}
		fresh := make([]pan115.DirEntry, 0, len(entries))
		for _, e := range entries {
			if !before[e.ID] {
				fresh = append(fresh, e)
			}
		}
		matched, ok := matchLandedEntries(expected, fresh)
		last = matched
		if ok {
			return matched, nil
		}
		if attempt < 3 {
			select {
			case <-ctx.Done():
				return last, ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}
	count := 0
	for _, e := range last {
		if e.ID != "" {
			count++
		}
	}
	return last, fmt.Errorf("115 转存后未在目标目录确认到全部文件（%d/%d）", count, len(expected))
}

// reshareShare transfers the selected entries into a temporary AmBy-* folder
// under the account's recent-receive folder, creates a permanent share for the
// children inside that folder, deletes the temporary folder (and therefore the
// transferred copies), and returns the new share snapshot. Deleting happens
// before the snapshot is read so an invalidated share fails loudly instead of
// silently importing a dead source.
func (s *Service) reshareShare(ctx context.Context, client *pan115.Client, cookie, ua, shareCode, receiveCode string, listing *pan115.ShareListing, allowed []pan115.ShareEntry) (*pan115.OwnedShare, *pan115.ShareListing, error) {
	roots := topLevelEntriesForAllowed(listing, allowed)
	if len(roots) == 0 {
		return nil, nil, errors.New("分享内没有可转存的文件")
	}
	dirID, err := client.EnsureDir(ctx, cookie, ua, "0", "最近接收")
	if err != nil {
		return nil, nil, err
	}
	beforeEntries, err := client.ListDir(ctx, cookie, ua, dirID)
	if err != nil {
		return nil, nil, err
	}
	before := make(map[string]bool, len(beforeEntries))
	for _, e := range beforeEntries {
		before[e.ID] = true
	}
	wrapperName := transferWrapperName(shareCode)
	wrapperID, landed, landedInWrapper, err := tryRestoreWrapper(ctx, client, cookie, ua, dirID, wrapperName, beforeEntries, roots)
	if err != nil {
		return nil, nil, err
	}
	if !landedInWrapper {
		wrapperID, err = client.EnsureDir(ctx, cookie, ua, dirID, wrapperName)
		if err != nil {
			return nil, nil, err
		}
		children, lerr := client.ListDir(ctx, cookie, ua, wrapperID)
		if lerr != nil {
			return nil, nil, lerr
		}
		if len(children) > 0 {
			matched, ok := matchLandedEntries(roots, children)
			if !ok {
				return nil, nil, fmt.Errorf("临时转存目录 %s 已存在但内容不匹配，请先在 115 中清理后重试", wrapperName)
			}
			landed = matched
			landedInWrapper = true
		} else {
			ids := make([]string, 0, len(roots))
			for _, e := range roots {
				ids = append(ids, e.ID)
			}
			terr := client.TransferShareEntries(ctx, cookie, ua, shareCode, receiveCode, ids, wrapperID)
			switch {
			case terr == nil:
				landed, err = waitLandedEntries(ctx, client, cookie, ua, wrapperID, map[string]bool{}, roots)
				if err != nil {
					_ = client.DeleteFiles(ctx, cookie, ua, dirID, []string{wrapperID})
					return nil, nil, err
				}
				landedInWrapper = true
			case pan115.IsKind(terr, pan115.KindAlreadyReceived):
				// A legacy direct-transfer attempt left the entries in the
				// recycle bin without an AmBy-* wrapper. Remove the empty
				// wrapper and restore those exact entries instead.
				_ = client.DeleteFiles(ctx, cookie, ua, dirID, []string{wrapperID})
				if rerr := restoreTransferredFromRecycle(ctx, client, cookie, ua, dirID, roots); rerr != nil {
					return nil, nil, rerr
				}
				landed, err = waitLandedEntries(ctx, client, cookie, ua, dirID, before, roots)
				if err != nil {
					return nil, nil, err
				}
				landedInWrapper = false
			default:
				_ = client.DeleteFiles(ctx, cookie, ua, dirID, []string{wrapperID})
				return nil, nil, terr
			}
		}
	}
	landedIDs := make([]string, 0, len(landed))
	for _, e := range landed {
		if e.ID != "" {
			landedIDs = append(landedIDs, e.ID)
		}
	}
	deleteIDs := landedIDs
	if landedInWrapper && wrapperID != "" {
		deleteIDs = []string{wrapperID}
	}
	cleanup := func() {
		if len(deleteIDs) == 0 {
			return
		}
		cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = client.DeleteFiles(cctx, cookie, ua, dirID, deleteIDs)
	}
	owned, err := client.CreateShare(ctx, cookie, ua, landedIDs, true)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	if err := client.DeleteFiles(ctx, cookie, ua, dirID, deleteIDs); err != nil {
		_ = client.CancelShare(ctx, cookie, ua, owned.ShareCode)
		cleanup()
		return nil, nil, err
	}
	newListing, err := client.ListShare(ctx, cookie, ua, owned.ShareCode, owned.ReceiveCode)
	if err != nil {
		_ = client.CancelShare(ctx, cookie, ua, owned.ShareCode)
		return nil, nil, fmt.Errorf("转存再分享后无法读取新分享: %w", err)
	}
	renamedRoots := map[string]string{}
	for i, root := range roots {
		if i < len(landed) && landed[i].ID != "" && landed[i].Name != "" && landed[i].Name != root.Name {
			renamedRoots[root.Name] = landed[i].Name
		}
	}
	gotPaths := map[string]bool{}
	for _, e := range newListing.Files {
		if !e.IsDir {
			gotPaths[shareCleanPath(e.Path)] = true
		}
	}
	for _, e := range allowed {
		p := shareCleanPath(e.Path)
		parts := strings.SplitN(p, "/", 2)
		if actual, ok := renamedRoots[parts[0]]; ok {
			if len(parts) == 2 {
				p = actual + "/" + parts[1]
			} else {
				p = actual
			}
		}
		if !gotPaths[shareCleanPath(p)] {
			_ = client.CancelShare(ctx, cookie, ua, owned.ShareCode)
			return nil, nil, fmt.Errorf("转存再分享后的分享缺少文件: %s", e.Path)
		}
	}
	return owned, newListing, nil
}

func (s *Service) upsertShareSource(ctx context.Context, libraryID int64, accountID *int64, provider, code, receive, rawURL, title, now string) (int64, error) {
	var acc any
	if accountID != nil {
		acc = *accountID
	}
	_, err := s.DB.SQL.ExecContext(ctx, `
INSERT INTO library_share_source (created_at, updated_at, library_id, account_id, provider, share_code, receive_code, share_url, title, status, last_checked_at)
VALUES (?,?,?,?,?,?,?,?,?,'active',?)
ON CONFLICT(library_id, provider, share_code) DO UPDATE SET
  account_id = excluded.account_id,
  receive_code = excluded.receive_code,
  share_url = excluded.share_url,
  title = CASE WHEN excluded.title <> '' THEN excluded.title ELSE library_share_source.title END,
  updated_at = excluded.updated_at`,
		now, now, libraryID, acc, provider, code, receive, rawURL, strings.TrimSpace(title), now)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.DB.SQL.QueryRowContext(ctx, `SELECT id FROM library_share_source WHERE library_id = ? AND provider = ? AND share_code = ?`, libraryID, provider, code).Scan(&id)
	return id, err
}

func (s *Service) markShareSource(ctx context.Context, sourceID int64, status, message string) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_share_source SET status = ?, status_message = ?, last_checked_at = ?, updated_at = ? WHERE id = ?`,
		status, message, now, now, sourceID)
	return err
}

func (s *Service) markShareSourceTitle(ctx context.Context, sourceID int64, title string) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_share_source SET title = CASE WHEN ? <> '' THEN ? ELSE title END, status = 'active',
  status_message = NULL, last_checked_at = ?, updated_at = ? WHERE id = ?`,
		title, title, now, now, sourceID)
	return err
}

func (s *Service) upsertShareFile(ctx context.Context, sourceID int64, entry pan115.ShareEntry, now string) (int64, string, sql.NullInt64, error) {
	token, err := newPublicToken()
	if err != nil {
		return 0, "", sql.NullInt64{}, err
	}
	var id int64
	var storedToken string
	var linked sql.NullInt64
	err = s.DB.SQL.QueryRowContext(ctx, `
INSERT INTO library_share_file (created_at, updated_at, share_source_id, file_id, parent_id, path, name, size_bytes, is_dir, sha1, public_token, status)
VALUES (?,?,?,?,?,?,?,?,0,?,?,'active')
ON CONFLICT(share_source_id, file_id) DO UPDATE SET
  updated_at = excluded.updated_at,
  parent_id = excluded.parent_id,
  path = excluded.path,
  name = excluded.name,
  size_bytes = excluded.size_bytes,
  sha1 = excluded.sha1,
  status = 'active'
RETURNING id, public_token, library_file_id`,
		now, now, sourceID, entry.ID, entry.ParentID, shareCleanPath(entry.Path), entry.Name, entry.Size, entry.Sha1, token).
		Scan(&id, &storedToken, &linked)
	if err != nil {
		return 0, "", sql.NullInt64{}, err
	}
	return id, storedToken, linked, nil
}

func writePinnedIdentityNFO(path, kind string, tmdbID int64) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	root := "movie"
	if kind == "tv" {
		root = "tvshow"
	}
	body := fmt.Sprintf("<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>\n<%s>\n  <tmdbid>%d</tmdbid>\n  <uniqueid type=\"tmdb\" default=\"true\">%d</uniqueid>\n</%s>\n", root, tmdbID, tmdbID, root)
	return os.WriteFile(path, []byte(body), 0o644)
}

func (s *Service) importVirtualShareFile(ctx context.Context, meta *LibraryRoots, sourceID, shareFileID int64, linked sql.NullInt64, entry pan115.ShareEntry, token, now string, nowYear int, tmdbID int64, summary *ScanSummary) (bool, bool, error) {
	rel := shareCleanPath(entry.Path)
	if rel == "" {
		rel = entry.Name
	}
	root := filepath.Join("/virtual", strconv.FormatInt(meta.ID, 10))
	synthetic := filepath.Join(root, filepath.FromSlash(rel))
	if linked.Valid {
		var n int
		if err := s.DB.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_file WHERE id = ? AND library_id = ? AND ignored_at IS NULL`, linked.Int64, meta.ID).Scan(&n); err == nil && n > 0 {
			return false, true, nil
		}
	}
	var existing int64
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT id FROM library_file WHERE library_id = ? AND file_path = ? AND ignored_at IS NULL ORDER BY id LIMIT 1`, meta.ID, synthetic).Scan(&existing)
	if err == nil && existing > 0 {
		_, uerr := s.DB.SQL.ExecContext(ctx, `UPDATE library_share_file SET library_file_id = ?, updated_at = ? WHERE id = ?`, existing, now, shareFileID)
		return false, uerr == nil, uerr
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, false, err
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(entry.Name)), ".")
	f := scanFile{
		path: synthetic,
		root: root,
		rel:  rel,
		info: virtualFileInfo{name: filepath.Base(synthetic), size: entry.Size, mod: time.Now().UTC()},
	}
	var ingestErr error
	if tmdbID > 0 {
		ingestErr = s.ingestPinnedScrapedFile(ctx, meta, f, ext, now, nowYear, tmdbID, summary)
	} else {
		ingestErr = s.ingestScrapedFile(ctx, meta, f, ext, now, nowYear, summary)
	}
	if ingestErr != nil {
		return false, false, ingestErr
	}
	var fileID int64
	if err := s.DB.SQL.QueryRowContext(ctx, `SELECT id FROM library_file WHERE library_id = ? AND file_path = ? ORDER BY id DESC LIMIT 1`, meta.ID, synthetic).Scan(&fileID); err != nil {
		return false, false, err
	}
	if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_share_file SET library_file_id = ?, updated_at = ? WHERE id = ?`, fileID, now, shareFileID); err != nil {
		return false, false, err
	}
	return true, false, nil
}

// ListShareSources returns the share sources of a library with file counts.
func (s *Service) ListShareSources(ctx context.Context, libraryID int64) ([]ShareSourceView, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT s.id, s.library_id, s.account_id, s.provider, s.share_code, s.receive_code, COALESCE(s.share_url, ''),
       COALESCE(s.title, ''), s.status, s.status_message, s.last_checked_at, s.created_at, s.updated_at,
       (SELECT COUNT(*) FROM library_share_file f WHERE f.share_source_id = s.id AND f.is_dir = 0)
FROM library_share_source s WHERE s.library_id = ? ORDER BY s.id`, libraryID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []ShareSourceView{}
	for rows.Next() {
		var v ShareSourceView
		var account sql.NullInt64
		var msg, checked sql.NullString
		if err := rows.Scan(&v.ID, &v.LibraryID, &account, &v.Provider, &v.ShareCode, &v.ReceiveCode, &v.ShareURL,
			&v.Title, &v.Status, &msg, &checked, &v.CreatedAt, &v.UpdatedAt, &v.FileCount); err != nil {
			return nil, err
		}
		if account.Valid {
			id := account.Int64
			v.AccountID = &id
		}
		if msg.Valid {
			m := msg.String
			v.StatusMessage = &m
		}
		if checked.Valid && strings.TrimSpace(checked.String) != "" {
			c := formatAPI(checked.String)
			v.LastCheckedAt = &c
		}
		v.CreatedAt = formatAPI(v.CreatedAt)
		v.UpdatedAt = formatAPI(v.UpdatedAt)
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanSharePlayback(scanner interface{ Scan(...any) error }) (*SharePlaybackInfo, error) {
	var info SharePlaybackInfo
	var account sql.NullInt64
	if err := scanner.Scan(&info.ShareFileID, &info.ShareSourceID, &info.LibraryID, &account,
		&info.ShareCode, &info.ReceiveCode, &info.FileID, &info.FilePath, &info.FileName, &info.SourceStatus, &info.PublicToken); err != nil {
		return nil, err
	}
	if account.Valid {
		id := account.Int64
		info.AccountID = &id
	}
	return &info, nil
}

const sharePlaybackSelect = `
SELECT f.id, s.id, s.library_id, s.account_id, s.share_code, s.receive_code, f.file_id, f.path, f.name, s.status, f.public_token
FROM library_share_file f
JOIN library_share_source s ON s.id = f.share_source_id`

// SharePlaybackByToken resolves a stable public .strm capability token.
func (s *Service) SharePlaybackByToken(ctx context.Context, token string) (*SharePlaybackInfo, error) {
	info, err := scanSharePlayback(s.DB.SQL.QueryRowContext(ctx, sharePlaybackSelect+` WHERE f.public_token = ?`, token))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return info, err
}

// SharePlaybackByLibraryFile resolves the share file linked to a library file.
func (s *Service) SharePlaybackByLibraryFile(ctx context.Context, libraryFileID int64) (*SharePlaybackInfo, error) {
	info, err := scanSharePlayback(s.DB.SQL.QueryRowContext(ctx, sharePlaybackSelect+` WHERE f.library_file_id = ? ORDER BY f.id LIMIT 1`, libraryFileID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return info, err
}

// MarkShareSourceStatus records a health/playback status transition.
func (s *Service) MarkShareSourceStatus(ctx context.Context, sourceID int64, status, message string) error {
	return s.markShareSource(ctx, sourceID, status, message)
}

// ListShareSourcesForHealth returns every share source with its account binding.
func (s *Service) ListShareSourcesForHealth(ctx context.Context) ([]ShareHealthSource, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id, library_id, account_id, provider, share_code, receive_code, COALESCE(title, ''), status, last_checked_at
FROM library_share_source ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ShareHealthSource
	for rows.Next() {
		var h ShareHealthSource
		var account sql.NullInt64
		var checked sql.NullString
		if err := rows.Scan(&h.ID, &h.LibraryID, &account, &h.Provider, &h.ShareCode, &h.ReceiveCode, &h.Title, &h.Status, &checked); err != nil {
			return nil, err
		}
		if account.Valid {
			id := account.Int64
			h.AccountID = &id
		}
		if checked.Valid && strings.TrimSpace(checked.String) != "" {
			c := checked.String
			h.LastCheckedAt = &c
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
