package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

// resolverVersion mirrors library_scan.RESOLVER_VERSION: the identification
// chain version stamped on every machine conclusion. Bump it when the chain
// changes meaningfully so existing rows become review candidates again.
const resolverVersion = 6

// UnidentifiedCandidateView is one candidate the resolver could not decide on.
type UnidentifiedCandidateView struct {
	TMDBID       int64    `json:"tmdb_id"`
	Title        string   `json:"title"`
	Year         *int     `json:"year"`
	EpisodeCount *int     `json:"episode_count"`
	Reasons      []string `json:"reasons"`
}

// UnidentifiedFileView is one row of the unidentified/ignored list.
type UnidentifiedFileView struct {
	ID            int64                       `json:"id"`
	LibraryID     int64                       `json:"library_id"`
	LibraryName   string                      `json:"library_name"`
	FilePath      string                      `json:"file_path"`
	SizeBytes     int64                       `json:"size_bytes"`
	SeasonNumber  int                         `json:"season_number"`
	EpisodeNumber int                         `json:"episode_number"`
	Reason        *string                     `json:"reason"`
	Code          *string                     `json:"code"`
	Candidates    []UnidentifiedCandidateView `json:"candidates"`
}

// UnidentifiedGroupView groups files by entry directory: a show whose whole
// season failed identification should be one row, not thirty.
type UnidentifiedGroupView struct {
	Key            string                      `json:"key"`
	Label          string                      `json:"label"`
	LibraryID      int64                       `json:"library_id"`
	LibraryName    string                      `json:"library_name"`
	FileCount      int                         `json:"file_count"`
	TotalSizeBytes int64                       `json:"total_size_bytes"`
	Files          []UnidentifiedFileView      `json:"files"`
	Reason         *string                     `json:"reason"`
	Code           *string                     `json:"code"`
	Candidates     []UnidentifiedCandidateView `json:"candidates"`
}

// ReviewItemView is one side of an identity review case.
type ReviewItemView struct {
	MediaItemID int64   `json:"media_item_id"`
	TMDBID      *int64  `json:"tmdb_id"`
	Title       string  `json:"title"`
	Year        *int    `json:"year"`
	PosterURL   *string `json:"poster_url"`
}

// ReviewGroupView is one identity review group.
type ReviewGroupView struct {
	Key            string         `json:"key"`
	Label          string         `json:"label"`
	LibraryID      int64          `json:"library_id"`
	LibraryName    string         `json:"library_name"`
	FileCount      int            `json:"file_count"`
	TotalSizeBytes int64          `json:"total_size_bytes"`
	FileIDs        []int64        `json:"file_ids"`
	Current        ReviewItemView `json:"current"`
	Suggestion     ReviewItemView `json:"suggestion"`
}

type unidentifiedRow struct {
	ID            int64
	LibraryID     int64
	FilePath      string
	SizeBytes     int64
	Season        int
	Episode       int
	MediaItemID   sql.NullInt64
	Reason        sql.NullString
	Message       sql.NullString
	Code          sql.NullString
	Candidates    sql.NullString
	ReviewSuggest sql.NullString
	IdentitySrc   sql.NullString
}

const unidentifiedColumns = `id, library_id, file_path, size_bytes, season_number, episode_number,
       media_item_id, unidentified_reason, unidentified_message, unidentified_code,
       unidentified_candidates, review_suggestion, identity_source`

func scanUnidentifiedRow(rows *sql.Rows) (unidentifiedRow, error) {
	var r unidentifiedRow
	err := rows.Scan(&r.ID, &r.LibraryID, &r.FilePath, &r.SizeBytes, &r.Season, &r.Episode,
		&r.MediaItemID, &r.Reason, &r.Message, &r.Code, &r.Candidates, &r.ReviewSuggest, &r.IdentitySrc)
	return r, err
}

// libraryNames loads id → name for every library.
func (s *Service) libraryNames(ctx context.Context) (map[int64]string, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `SELECT id, name FROM library`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

// libraryRoots loads id → root paths for entry-directory grouping.
func (s *Service) libraryRoots(ctx context.Context) (map[int64][]string, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `SELECT id, root_paths FROM library`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64][]string{}
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var roots []string
		_ = json.Unmarshal([]byte(raw), &roots)
		out[id] = roots
	}
	return out, rows.Err()
}

// renderStored renders a stored reason in the reader's locale: the reference is
// the source of truth, the plain text is only a fallback for legacy rows.
func renderStored(locale, text string, message string) string {
	if strings.TrimSpace(message) != "" {
		var ref struct {
			MessageKey    string         `json:"message_key"`
			MessageParams map[string]any `json:"message_params"`
		}
		if err := json.Unmarshal([]byte(message), &ref); err == nil && ref.MessageKey != "" {
			return i18n.T(locale, ref.MessageKey, ref.MessageParams)
		}
	}
	return text
}

func candidatesOf(raw string) []UnidentifiedCandidateView {
	out := []UnidentifiedCandidateView{}
	if strings.TrimSpace(raw) == "" || raw == "null" {
		return out
	}
	var stored []ResolveCandidate
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return out
	}
	for _, c := range stored {
		reasons := c.Reasons
		if reasons == nil {
			reasons = []string{}
		}
		out = append(out, UnidentifiedCandidateView{
			TMDBID: c.TMDBID, Title: c.Title, Year: c.Year,
			EpisodeCount: c.EpisodeCount, Reasons: reasons,
		})
	}
	return out
}

// ListUnidentified mirrors GET /libraries/identification/unidentified-files.
func (s *Service) ListUnidentified(ctx context.Context, locale string, libraryID *int64) ([]UnidentifiedGroupView, error) {
	query := `SELECT ` + unidentifiedColumns + ` FROM library_file
WHERE unidentified_code IS NOT NULL AND ignored_at IS NULL AND state = 'in_place'`
	args := []any{}
	if libraryID != nil {
		query += ` AND library_id = ?`
		args = append(args, *libraryID)
	}
	return s.groupUnidentified(ctx, locale, query+` ORDER BY file_path`, args...)
}

// ListIgnored mirrors GET /libraries/identification/ignored-files.
func (s *Service) ListIgnored(ctx context.Context, locale string, libraryID *int64) ([]UnidentifiedGroupView, error) {
	query := `SELECT ` + unidentifiedColumns + ` FROM library_file WHERE ignored_at IS NOT NULL`
	args := []any{}
	if libraryID != nil {
		query += ` AND library_id = ?`
		args = append(args, *libraryID)
	}
	return s.groupUnidentified(ctx, locale, query+` ORDER BY file_path`, args...)
}

func (s *Service) groupUnidentified(ctx context.Context, locale, query string, args ...any) ([]UnidentifiedGroupView, error) {
	names, err := s.libraryNames(ctx)
	if err != nil {
		return nil, err
	}
	roots, err := s.libraryRoots(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	groups := map[string]*UnidentifiedGroupView{}
	order := []string{}
	for rows.Next() {
		r, err := scanUnidentifiedRow(rows)
		if err != nil {
			return nil, err
		}
		entry := entryDirOf(roots[r.LibraryID], r.FilePath)
		key := entry
		label := filepath.Base(r.FilePath)
		if entry != "" {
			label = filepath.Base(entry)
		} else {
			key = r.FilePath
		}
		file := UnidentifiedFileView{
			ID: r.ID, LibraryID: r.LibraryID, LibraryName: names[r.LibraryID],
			FilePath: r.FilePath, SizeBytes: r.SizeBytes, SeasonNumber: r.Season,
			EpisodeNumber: r.Episode, Candidates: candidatesOf(r.Candidates.String),
		}
		if r.Reason.Valid || r.Message.Valid {
			text := renderStored(locale, r.Reason.String, r.Message.String)
			file.Reason = &text
		}
		if r.Code.Valid && r.Code.String != "" {
			code := r.Code.String
			file.Code = &code
		}
		group := groups[key]
		if group == nil {
			group = &UnidentifiedGroupView{
				Key: key, Label: label, LibraryID: r.LibraryID,
				LibraryName: names[r.LibraryID], Files: []UnidentifiedFileView{},
			}
			groups[key] = group
			order = append(order, key)
		}
		group.FileCount++
		group.TotalSizeBytes += r.SizeBytes
		group.Files = append(group.Files, file)
		if group.Reason == nil {
			group.Reason = file.Reason
		}
		if group.Code == nil {
			group.Code = file.Code
		}
		if len(group.Candidates) == 0 {
			group.Candidates = file.Candidates
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]UnidentifiedGroupView, 0, len(order))
	for _, key := range order {
		group := groups[key]
		if group.Candidates == nil {
			group.Candidates = []UnidentifiedCandidateView{}
		}
		out = append(out, *group)
	}
	return out, nil
}

// ListReviewCases mirrors GET /libraries/identification/review-cases.
func (s *Service) ListReviewCases(ctx context.Context, libraryID *int64) ([]ReviewGroupView, error) {
	names, err := s.libraryNames(ctx)
	if err != nil {
		return nil, err
	}
	roots, err := s.libraryRoots(ctx)
	if err != nil {
		return nil, err
	}
	query := `SELECT ` + unidentifiedColumns + ` FROM library_file WHERE review_suggestion IS NOT NULL`
	args := []any{}
	if libraryID != nil {
		query += ` AND library_id = ?`
		args = append(args, *libraryID)
	}
	rows, err := s.DB.SQL.QueryContext(ctx, query+` ORDER BY file_path`, args...)
	if err != nil {
		return nil, err
	}
	var candidates []unidentifiedRow
	for rows.Next() {
		r, err := scanUnidentifiedRow(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		candidates = append(candidates, r)
	}
	_ = rows.Close()

	groups := map[string]*ReviewGroupView{}
	order := []string{}
	for _, r := range candidates {
		var suggestion struct {
			MediaItemID int64   `json:"media_item_id"`
			TMDBID      *int64  `json:"tmdb_id"`
			Title       string  `json:"title"`
			Year        *int    `json:"year"`
			PosterPath  *string `json:"poster_path"`
		}
		if err := json.Unmarshal([]byte(r.ReviewSuggest.String), &suggestion); err != nil || suggestion.MediaItemID == 0 {
			continue
		}
		current, err := s.reviewItem(ctx, r.MediaItemID.Int64)
		if err != nil || current == nil {
			continue
		}
		entry := entryDirOf(roots[r.LibraryID], r.FilePath)
		entryKey := entry
		label := filepath.Base(r.FilePath)
		if entry != "" {
			label = filepath.Base(entry)
		} else {
			entryKey = r.FilePath
		}
		key := entryKey + "::" + strconv.FormatInt(r.MediaItemID.Int64, 10) + "->" + strconv.FormatInt(suggestion.MediaItemID, 10)
		group := groups[key]
		if group == nil {
			group = &ReviewGroupView{
				Key: key, Label: label, LibraryID: r.LibraryID,
				LibraryName: names[r.LibraryID], FileIDs: []int64{},
				Current: *current,
				Suggestion: ReviewItemView{
					MediaItemID: suggestion.MediaItemID, TMDBID: suggestion.TMDBID,
					Title: suggestion.Title, Year: suggestion.Year,
					PosterURL: tmdbPreviewURL(suggestion.PosterPath),
				},
			}
			groups[key] = group
			order = append(order, key)
		}
		group.FileCount++
		group.TotalSizeBytes += r.SizeBytes
		group.FileIDs = append(group.FileIDs, r.ID)
	}
	out := make([]ReviewGroupView, 0, len(order))
	for _, key := range order {
		out = append(out, *groups[key])
	}
	return out, nil
}

func tmdbPreviewURL(path *string) *string {
	if path == nil || *path == "" {
		return nil
	}
	u := tmdb.RemoteImageURL(tmdb.ImageBaseURL(), "w185", *path)
	return &u
}

func (s *Service) reviewItem(ctx context.Context, itemID int64) (*ReviewItemView, error) {
	if itemID <= 0 {
		return nil, nil
	}
	var title string
	var tmdbID sql.NullInt64
	var year sql.NullInt64
	var poster sql.NullString
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT title, tmdb_id, year, poster_path FROM media_item WHERE id = ?`, itemID).
		Scan(&title, &tmdbID, &year, &poster)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	view := &ReviewItemView{MediaItemID: itemID, Title: title}
	if tmdbID.Valid {
		v := tmdbID.Int64
		view.TMDBID = &v
	}
	if year.Valid {
		v := int(year.Int64)
		view.Year = &v
	}
	view.PosterURL = tmdbPreviewURL(nullStrPtr(poster))
	return view, nil
}

// ClaimInput is the validated payload of a manual title assignment.
type ClaimInput struct {
	FileIDs        []int64
	TMDBID         int64
	TargetKind     string
	ExplicitUnit   *[2]int
	SeasonOverride *int
}

// ClaimFiles mirrors library_claim.claim_files: attach a file (or a whole
// entry) to a TMDB item, correct contradicting NFOs on disk and reconcile the
// ledger. Returns the item title, how many files were claimed and the item ids
// left without files (orphans for the caller to clean up).
func (s *Service) ClaimFiles(ctx context.Context, in ClaimInput) (string, int, []int64, error) {
	if len(in.FileIDs) == 0 {
		return "", 0, nil, apperr.NotFound("errors.library.claimRecordsMissing", nil)
	}
	var rows []claimRow
	libraryIDs := map[int64]bool{}
	for _, fid := range in.FileIDs {
		var r claimRow
		err := s.DB.SQL.QueryRowContext(ctx, `SELECT id, library_id, file_path, media_item_id, season_number, episode_number, unidentified_code, container
FROM library_file WHERE id = ?`, fid).Scan(&r.ID, &r.LibraryID, &r.FilePath, &r.MediaItemID, &r.Season, &r.Episode, &r.Code, &r.Container)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return "", 0, nil, err
		}
		rows = append(rows, r)
		libraryIDs[r.LibraryID] = true
	}
	if len(rows) == 0 {
		if len(in.FileIDs) == 1 {
			return "", 0, nil, apperr.NotFound("errors.library.recordMissing", map[string]any{"id": in.FileIDs[0]})
		}
		return "", 0, nil, apperr.NotFound("errors.library.claimRecordsMissing", nil)
	}
	if len(libraryIDs) > 1 {
		return "", 0, nil, apperr.BadRequest("errors.library.claimSameLibrary", nil)
	}
	meta, err := s.Meta(ctx, rows[0].LibraryID)
	if err != nil {
		return "", 0, nil, err
	}
	if meta == nil {
		return "", 0, nil, apperr.NotFound("errors.library.configMissing", map[string]any{"id": rows[0].LibraryID})
	}
	scraped := meta.Kind == "movie" || meta.Kind == "tv"
	if !scraped {
		return "", 0, nil, apperr.BadRequest("errors.library.localClaimUnsupported", map[string]any{"name": meta.Name})
	}
	if in.TargetKind != "" && in.TargetKind != meta.Kind {
		return "", 0, nil, apperr.BadRequest("errors.library.claimKindMismatch", map[string]any{"target": in.TargetKind, "library": meta.Kind})
	}
	movie := meta.Kind == "movie"
	if in.ExplicitUnit != nil && movie && (in.ExplicitUnit[0] != 0 || in.ExplicitUnit[1] != 0) {
		return "", 0, nil, apperr.BadRequest("errors.library.movieEpisodeUnneeded", nil)
	}
	if in.SeasonOverride != nil && movie {
		return "", 0, nil, apperr.BadRequest("errors.library.movieSeasonUnneeded", nil)
	}
	if in.ExplicitUnit == nil && in.SeasonOverride == nil {
		for _, r := range rows {
			if r.Code.Valid && r.Code.String == "unit_unresolved" {
				return "", 0, nil, apperr.BadRequest("errors.library.claimSeasonRequired", nil)
			}
		}
	}

	setting, err := s.libraryScrapeSetting(ctx, meta)
	if err != nil {
		return "", 0, nil, err
	}
	itemID, profile, err := s.storeItemProfile(ctx, meta.Kind, in.TMDBID, meta.ID, setting)
	if err != nil {
		return "", 0, nil, err
	}
	title := profile.Title
	displaced := map[int64]bool{}
	now := settings.FormatDBTime(time.Now().UTC())
	for _, r := range rows {
		season, episode := r.Season, r.Episode
		switch {
		case in.ExplicitUnit != nil:
			season, episode = in.ExplicitUnit[0], in.ExplicitUnit[1]
		case movie:
			season, episode = 0, 0
		case in.SeasonOverride != nil:
			season = *in.SeasonOverride
		}
		if r.MediaItemID.Valid && r.MediaItemID.Int64 != itemID {
			displaced[r.MediaItemID.Int64] = true
		}
		if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET media_item_id = ?, season_number = ?, episode_number = ?,
  unidentified_reason = NULL, unidentified_message = NULL, unidentified_code = NULL,
  unidentified_candidates = NULL, identity_source = 'manual', resolved_version = ?,
  review_suggestion = NULL, updated_at = ?
WHERE id = ?`, itemID, season, episode, resolverVersion, now, r.ID); err != nil {
			return "", 0, nil, err
		}
	}
	s.correctConflictingNFOS(rows2NFO(rows), meta, profile)
	if err := s.RefreshStats(ctx, meta.ID); err != nil {
		return "", 0, nil, err
	}
	orphans := make([]int64, 0, len(displaced))
	for id := range displaced {
		orphans = append(orphans, id)
	}
	sort.Slice(orphans, func(i, j int) bool { return orphans[i] < orphans[j] })
	return title, len(rows), orphans, nil
}

type claimRow struct {
	ID          int64
	LibraryID   int64
	FilePath    string
	MediaItemID sql.NullInt64
	Season      int
	Episode     int
	Code        sql.NullString
	Container   sql.NullString
}

type claimNFOFile struct {
	Path      string
	Container string
}

func rows2NFO(rows []claimRow) []claimNFOFile {
	out := make([]claimNFOFile, 0, len(rows))
	for _, r := range rows {
		out = append(out, claimNFOFile{Path: r.FilePath, Container: r.Container.String})
	}
	return out
}

// correctConflictingNFOS rewrites entry NFOs inside the claimed scope that
// declare a different TMDB id. Without this the next scan reads the poisoned
// NFO back and the manual decision never sticks.
func (s *Service) correctConflictingNFOS(files []claimNFOFile, meta *LibraryRoots, profile *MediaProfile) {
	seen := map[string]bool{}
	for _, f := range files {
		root := ""
		for _, candidate := range meta.RootPaths {
			if pathUnderRoot(f.Path, candidate) {
				root = filepath.Clean(candidate)
				break
			}
		}
		if root == "" {
			continue
		}
		isDisc := f.Container == "bluray" || f.Container == "dvd"
		entry := entryDirOf(meta.RootPaths, f.Path)
		if entry == "" {
			if isDisc {
				entry = f.Path
			} else {
				entry = filepath.Dir(f.Path)
			}
		}
		for _, nfoPath := range EntryNFOCandidates(meta.Kind, entry, root, f.Path) {
			if seen[nfoPath] {
				continue
			}
			seen[nfoPath] = true
			identity := ReadEntryIdentity(nfoPath)
			if identity == nil || identity.TMDBID == nil || *identity.TMDBID == profile.TMDBID {
				continue
			}
			inScope := filepath.Dir(nfoPath) == entry || (!isDisc && filepath.Dir(nfoPath) == filepath.Dir(f.Path))
			if identity.Kind != meta.Kind || !inScope {
				continue
			}
			RewriteIdentityNFO(nfoPath, meta.Kind, profile.TMDBID, profile.Title, profile.OriginalTitle, profile.Year, profile.IMDBID)
		}
	}
}

// ResolveReview mirrors library_claim.resolve_review.
func (s *Service) ResolveReview(ctx context.Context, fileIDs []int64, accept bool) (int, string, []int64, error) {
	now := settings.FormatDBTime(time.Now().UTC())
	type pendingRow struct {
		ID          int64
		LibraryID   int64
		MediaItemID sql.NullInt64
		Suggestion  string
	}
	var pending []pendingRow
	libraryIDs := map[int64]bool{}
	for _, fid := range fileIDs {
		var r pendingRow
		err := s.DB.SQL.QueryRowContext(ctx, `SELECT id, library_id, media_item_id, review_suggestion FROM library_file WHERE id = ?`, fid).
			Scan(&r.ID, &r.LibraryID, &r.MediaItemID, &r.Suggestion)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return 0, "", nil, err
		}
		if strings.TrimSpace(r.Suggestion) == "" || r.Suggestion == "null" {
			continue
		}
		pending = append(pending, r)
		libraryIDs[r.LibraryID] = true
	}
	if len(pending) == 0 {
		return 0, "", nil, apperr.NotFound("errors.library.reviewAlreadyHandled", nil)
	}
	displaced := map[int64]bool{}
	accepted := map[int64]bool{}
	title := ""
	for _, r := range pending {
		if accept {
			var suggestion struct {
				MediaItemID int64  `json:"media_item_id"`
				Title       string `json:"title"`
			}
			if json.Unmarshal([]byte(r.Suggestion), &suggestion) == nil && suggestion.MediaItemID > 0 {
				if r.MediaItemID.Valid && r.MediaItemID.Int64 != suggestion.MediaItemID {
					displaced[r.MediaItemID.Int64] = true
				}
				accepted[suggestion.MediaItemID] = true
				if suggestion.Title != "" {
					title = suggestion.Title
				}
				if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET media_item_id = ? WHERE id = ?`, suggestion.MediaItemID, r.ID); err != nil {
					return 0, "", nil, err
				}
			}
		}
		if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET identity_source = 'manual', resolved_version = ?, review_suggestion = NULL, updated_at = ? WHERE id = ?`,
			resolverVersion, now, r.ID); err != nil {
			return 0, "", nil, err
		}
	}
	ids := make([]int64, 0, len(libraryIDs))
	for id := range libraryIDs {
		ids = append(ids, id)
	}
	for _, id := range ids {
		if err := s.RefreshStats(ctx, id); err != nil {
			return 0, "", nil, err
		}
	}
	orphans := make([]int64, 0, len(displaced))
	for id := range displaced {
		orphans = append(orphans, id)
	}
	sort.Slice(orphans, func(i, j int) bool { return orphans[i] < orphans[j] })
	return len(pending), title, orphans, nil
}

// MarkIgnored mirrors LibraryFileRepository.mark_ignored: never delete the row
// (the scanner treats "no row" as a new file), and detach a provisional local
// anchor so an ignored file disappears from the poster wall.
func (s *Service) MarkIgnored(ctx context.Context, fileIDs []int64) (int, []int64, error) {
	now := settings.FormatDBTime(time.Now().UTC())
	marked := 0
	libraryIDs := map[int64]bool{}
	displaced := map[int64]bool{}
	for _, fid := range fileIDs {
		var libraryID int64
		var mediaItemID sql.NullInt64
		var code sql.NullString
		var ignored sql.NullString
		err := s.DB.SQL.QueryRowContext(ctx, `SELECT library_id, media_item_id, unidentified_code, ignored_at FROM library_file WHERE id = ?`, fid).
			Scan(&libraryID, &mediaItemID, &code, &ignored)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return 0, nil, err
		}
		if ignored.Valid {
			continue
		}
		if code.Valid && mediaItemID.Valid {
			displaced[mediaItemID.Int64] = true
			if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET media_item_id = NULL, identity_source = NULL, resolved_version = NULL, review_suggestion = NULL WHERE id = ?`, fid); err != nil {
				return 0, nil, err
			}
		}
		if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET ignored_at = ?, updated_at = ? WHERE id = ?`, now, now, fid); err != nil {
			return 0, nil, err
		}
		marked++
		libraryIDs[libraryID] = true
	}
	for id := range libraryIDs {
		if err := s.RefreshStats(ctx, id); err != nil {
			return 0, nil, err
		}
	}
	return marked, keysOf(displaced), nil
}

// DetachAndIgnore mirrors LibraryFileRepository.detach_and_ignore.
func (s *Service) DetachAndIgnore(ctx context.Context, fileIDs []int64) (int, []int64, error) {
	now := settings.FormatDBTime(time.Now().UTC())
	detached := 0
	libraryIDs := map[int64]bool{}
	displaced := map[int64]bool{}
	for _, fid := range fileIDs {
		var libraryID int64
		var mediaItemID sql.NullInt64
		var ignored sql.NullString
		err := s.DB.SQL.QueryRowContext(ctx, `SELECT library_id, media_item_id, ignored_at FROM library_file WHERE id = ?`, fid).
			Scan(&libraryID, &mediaItemID, &ignored)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return 0, nil, err
		}
		if mediaItemID.Valid {
			displaced[mediaItemID.Int64] = true
		}
		ignoredAt := now
		if ignored.Valid {
			ignoredAt = ignored.String
		}
		if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET media_item_id = NULL, unidentified_reason = NULL, unidentified_message = NULL,
  unidentified_code = NULL, unidentified_candidates = NULL, identity_source = NULL,
  resolved_version = NULL, review_suggestion = NULL, ignored_at = ?, updated_at = ?
WHERE id = ?`, ignoredAt, now, fid); err != nil {
			return 0, nil, err
		}
		detached++
		libraryIDs[libraryID] = true
	}
	if detached == 0 {
		return 0, nil, apperr.NotFound("errors.library.recordsMissing", nil)
	}
	for id := range libraryIDs {
		if err := s.RefreshStats(ctx, id); err != nil {
			return 0, nil, err
		}
	}
	return detached, keysOf(displaced), nil
}

// RestoreIgnored clears the ignore flag so the next scan retries identification.
func (s *Service) RestoreIgnored(ctx context.Context, fileIDs []int64) (int, error) {
	now := settings.FormatDBTime(time.Now().UTC())
	restored := 0
	libraryIDs := map[int64]bool{}
	for _, fid := range fileIDs {
		var libraryID int64
		var ignored sql.NullString
		err := s.DB.SQL.QueryRowContext(ctx, `SELECT library_id, ignored_at FROM library_file WHERE id = ?`, fid).
			Scan(&libraryID, &ignored)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return 0, err
		}
		if !ignored.Valid {
			continue
		}
		if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET ignored_at = NULL, updated_at = ? WHERE id = ?`, now, fid); err != nil {
			return 0, err
		}
		restored++
		libraryIDs[libraryID] = true
	}
	if restored == 0 {
		return 0, apperr.NotFound("errors.library.ignoredRecordsMissing", nil)
	}
	for id := range libraryIDs {
		if err := s.RefreshStats(ctx, id); err != nil {
			return 0, err
		}
	}
	return restored, nil
}

// IgnoreAllUnidentified mirrors POST identification/unidentified-file-ignores.
func (s *Service) IgnoreAllUnidentified(ctx context.Context, libraryID int64) (int, []int64, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id FROM library_file
WHERE library_id = ? AND unidentified_code IS NOT NULL AND ignored_at IS NULL AND state = 'in_place'`, libraryID)
	if err != nil {
		return 0, nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, nil, err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	if len(ids) == 0 {
		return 0, nil, nil
	}
	return s.MarkIgnored(ctx, ids)
}

func keysOf(m map[int64]bool) []int64 {
	out := make([]int64, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
