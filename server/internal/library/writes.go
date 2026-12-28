package library

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// WriteInput is the validated payload used to create or update a library.
type WriteInput struct {
	Name            string
	Kind            string
	Source          *string
	RootPaths       []string
	MatchRules      json.RawMessage
	ScrapeOverrides map[string]any
	HasOverrides    bool
	SourceConfig    map[string]any
	HasSourceConfig bool

	IsVirtual *bool

	AutoClearMissing      *bool
	RealtimeWatch         *bool
	GenerateThumbnails    *bool
	ExtractChapterImages  *bool
	DetectMediaSegments   *bool
	ExcludeFromHome       *bool
	AutoSeriesCollections *bool
	AccessMode            *string
	AdminVisible          *bool
	MemberIDs             *[]int64
	KeepLocal             *bool
}

var supportedKinds = map[string]bool{"movie": true, "tv": true, "video": true, "photo": true}

func defaultSource(kind string) string {
	switch kind {
	case "movie", "tv":
		return "tmdb"
	default:
		return "local"
	}
}

func profileKeySupported(kind, source string) bool {
	switch kind + "/" + source {
	case "movie/tmdb", "tv/tmdb", "video/local", "photo/local":
		return true
	}
	return false
}

func cleanRoots(name string, roots []string, allowEmpty bool) ([]string, error) {
	if strings.TrimSpace(name) == "" {
		return nil, apperr.BadRequest("errors.library.nameRequired", nil)
	}
	cleaned := make([]string, 0, len(roots))
	for _, p := range roots {
		p = strings.TrimSpace(p)
		if p != "" {
			cleaned = append(cleaned, p)
		}
	}
	if len(cleaned) == 0 && !allowEmpty {
		return nil, apperr.BadRequest("errors.library.rootsRequired", nil)
	}
	seen := map[string]bool{}
	for _, p := range cleaned {
		if !strings.HasPrefix(p, "/") {
			return nil, apperr.BadRequest("errors.library.absoluteRootRequired", map[string]any{"path": p})
		}
		if seen[p] {
			return nil, apperr.BadRequest("errors.library.rootsDuplicate", nil)
		}
		seen[p] = true
	}
	return cleaned, nil
}

func rootsOverlap(a, b string) bool {
	a = strings.TrimRight(a, "/")
	b = strings.TrimRight(b, "/")
	if a == "" {
		a = "/"
	}
	if b == "" {
		b = "/"
	}
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func (s *Service) assertNameAvailable(ctx context.Context, name string, excludeID int64) error {
	var id int64
	err := s.DB.SQL.QueryRowContext(ctx, "SELECT id FROM library WHERE name = ?", name).Scan(&id)
	if err == nil && id != excludeID {
		return apperr.Conflict("errors.library.nameInUse", map[string]any{"name": name})
	}
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	return nil
}

func (s *Service) assertRootsClear(ctx context.Context, roots []string, excludeID int64) error {
	rows, err := s.DB.SQL.QueryContext(ctx, "SELECT id, name, root_paths FROM library")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type other struct {
		id    int64
		name  string
		roots []string
	}
	var others []other
	for rows.Next() {
		var o other
		var raw string
		if err := rows.Scan(&o.id, &o.name, &raw); err != nil {
			return err
		}
		_ = json.Unmarshal([]byte(raw), &o.roots)
		others = append(others, o)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, o := range others {
		if o.id == excludeID {
			continue
		}
		for _, root := range roots {
			for _, otherRoot := range o.roots {
				if rootsOverlap(root, otherRoot) {
					return apperr.BadRequest("errors.library.rootOverlapsLibrary", map[string]any{
						"name": o.name, "root": root, "other": otherRoot, "sourceName": o.name,
					})
				}
			}
		}
	}
	return nil
}

var libraryOverridable = map[string]bool{
	"language_priority": true, "cert_country_priority": true, "poster_mode": true,
	"poster_language_priority": true, "backdrop_language_priority": true,
	"poster_min_width": true, "backdrop_min_width": true,
	"poster_size": true, "backdrop_size": true, "still_size": true, "profile_size": true,
	"image_quality": true, "logo_language_priority": true, "fanart_enabled": true,
	"poster_source_order": true, "backdrop_source_order": true, "logo_source_order": true,
	"season_poster_source_order": true, "naming_entry_dir": true, "naming_movie_file": true,
	"naming_season_dir": true, "naming_episode_file": true, "mirror_images": true,
	"mirror_nfo": true, "mirror_episode_thumbs": true,
}

func (s *Service) validateOverrides(ctx context.Context, raw map[string]any) (map[string]any, error) {
	if raw == nil {
		return map[string]any{}, nil
	}
	var unknown []string
	for k := range raw {
		if !libraryOverridable[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, apperr.BadRequest("errors.library.overrideUnsupported", map[string]any{"fields": strings.Join(unknown, "、")})
	}
	cleaned := map[string]any{}
	for k, v := range raw {
		switch tv := v.(type) {
		case string:
			if strings.TrimSpace(tv) == "" {
				continue
			}
		case []any:
			if len(tv) == 0 {
				continue
			}
		}
		if v == nil {
			continue
		}
		cleaned[k] = v
	}
	if len(cleaned) == 0 {
		return map[string]any{}, nil
	}
	if err := scrapeconf.ValidateOverrides(cleaned); err != nil {
		return nil, apperr.BadRequest("errors.library.scrapeOverridesInvalid", map[string]any{"detail": err.Error()})
	}
	return cleaned, nil
}

func (s *Service) validateMemberIDs(ctx context.Context, raw []int64) ([]int64, error) {
	ids := make([]int64, 0, len(raw))
	seen := map[int64]bool{}
	for _, id := range raw {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	var missing []string
	for _, id := range ids {
		var n int
		if err := s.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM member WHERE id = ?", id).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			missing = append(missing, fmt.Sprint(id))
		}
	}
	if len(missing) > 0 {
		return nil, apperr.BadRequest("errors.library.visibleMembersMissing", map[string]any{"members": strings.Join(missing, ", ")})
	}
	return ids, nil
}

// Create inserts a library and its builtin favorites collection.
func (s *Service) Create(ctx context.Context, in WriteInput) (*View, error) {
	if !supportedKinds[in.Kind] {
		return nil, apperr.BadRequest("errors.library.kindUnsupported", map[string]any{"kind": in.Kind})
	}
	source := defaultSource(in.Kind)
	if in.Source != nil && *in.Source != "" {
		source = *in.Source
	}
	if !profileKeySupported(in.Kind, source) {
		return nil, apperr.BadRequest("errors.library.kindSourceUnsupported", map[string]any{"kind": in.Kind, "source": source})
	}
	if in.HasSourceConfig && in.SourceConfig != nil {
		return nil, apperr.BadRequest("errors.library.sourceConfigUnsupported", map[string]any{"source": source})
	}
	virtual := in.IsVirtual != nil && *in.IsVirtual
	if virtual {
		if (in.Kind != "movie" && in.Kind != "tv") || source != "tmdb" {
			return nil, apperr.BadRequest("errors.library.virtualUnsupported", nil)
		}
	}
	roots, err := cleanRoots(in.Name, in.RootPaths, virtual)
	if err != nil {
		return nil, err
	}
	if virtual && len(roots) > 0 {
		return nil, apperr.BadRequest("errors.library.virtualRootsNotAllowed", nil)
	}
	if !virtual {
		if err := s.assertRootsClear(ctx, roots, 0); err != nil {
			return nil, err
		}
	}
	name := strings.TrimSpace(in.Name)
	if err := s.assertNameAvailable(ctx, name, 0); err != nil {
		return nil, err
	}
	var overridesJSON any
	if in.HasOverrides {
		ov, err := s.validateOverrides(ctx, in.ScrapeOverrides)
		if err != nil {
			return nil, err
		}
		if len(ov) > 0 {
			overridesJSON = ov
		}
	}
	mode := "everyone"
	if in.AccessMode != nil {
		if *in.AccessMode != "everyone" && *in.AccessMode != "selected" {
			return nil, apperr.BadRequest("errors.library.visibilityInvalid", map[string]any{"value": *in.AccessMode})
		}
		mode = *in.AccessMode
	}
	var members []int64
	if in.MemberIDs != nil {
		members, err = s.validateMemberIDs(ctx, *in.MemberIDs)
		if err != nil {
			return nil, err
		}
	}
	boolOr := func(p *bool, def bool) bool {
		if p == nil {
			return def
		}
		return *p
	}
	realtime := boolOr(in.RealtimeWatch, true)
	if realtime && onNetworkMount(roots) {
		realtime = false
	}
	genThumbnails := boolOr(in.GenerateThumbnails, true)
	extractChapters := boolOr(in.ExtractChapterImages, false)
	detectSegments := boolOr(in.DetectMediaSegments, true)
	autoClearMissing := boolOr(in.AutoClearMissing, false)
	keepLocal := boolOr(in.KeepLocal, false)
	if virtual {
		realtime = false
		genThumbnails = false
		extractChapters = false
		detectSegments = false
		autoClearMissing = false
		keepLocal = false
	}
	matchRules := in.MatchRules
	if len(matchRules) == 0 {
		matchRules = json.RawMessage("[]")
	}
	now := settings.FormatDBTime(time.Now().UTC())
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var hasDefault int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM library WHERE kind = ? AND is_default = 1", in.Kind).Scan(&hasDefault); err != nil {
		return nil, err
	}
	var maxSort int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(sort_order), 0) FROM library").Scan(&maxSort); err != nil {
		return nil, err
	}
	var ovParam any
	if overridesJSON != nil {
		raw, _ := json.Marshal(overridesJSON)
		ovParam = string(raw)
	}
	rootsRaw, _ := json.Marshal(roots)
	res, err := tx.ExecContext(ctx, `
INSERT INTO library (created_at, updated_at, name, kind, root_paths, is_default, write_media_assets,
  match_rules, sort_order, auto_clear_missing, realtime_watch, scrape_overrides, source,
  generate_thumbnails, exclude_from_home, access_mode, admin_visible, extract_chapter_images,
  auto_series_collections, detect_media_segments, keep_local, source_config, is_virtual)
VALUES (?,?,?,?,?,?,1,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		now, now, name, in.Kind, string(rootsRaw), boolToInt(hasDefault == 0), string(matchRules),
		maxSort+1, boolToInt(autoClearMissing), boolToInt(realtime), ovParam, source,
		boolToInt(genThumbnails), boolToInt(boolOr(in.ExcludeFromHome, false)),
		mode, boolToInt(boolOr(in.AdminVisible, true)), boolToInt(extractChapters),
		boolToInt(boolOr(in.AutoSeriesCollections, true)), boolToInt(detectSegments),
		boolToInt(keepLocal), nil, boolToInt(virtual))
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	for _, mid := range members {
		if _, err := tx.ExecContext(ctx, `INSERT INTO member_library_access (created_at, updated_at, library_id, member_id) VALUES (?,?,?,?)`, now, now, id, mid); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO collection (name, library_id, rules, sort, visibility, member_id, builtin, position, hidden, created_at, updated_at)
VALUES (?, ?, '[]', 'added_at', 'household', 0, ?, -1, 0, ?, ?)`,
		favoritesTitle(), id, fmt.Sprintf("favorites:%d", id), now, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Get(ctx, &auth.Principal{Kind: "admin", IsAdmin: true}, id)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func favoritesTitle() string { return "我的收藏" }

// Update mutates an existing library while preserving optional fields that were
// not supplied by the caller.
func (s *Service) Update(ctx context.Context, id int64, in WriteInput) (*View, error) {
	row, err := s.rawLibrary(ctx, id)
	if err != nil || row == nil {
		if err != nil {
			return nil, err
		}
		return nil, apperr.NotFound("errors.library.configMissing", map[string]any{"id": id})
	}
	if in.HasSourceConfig && in.SourceConfig != nil {
		return nil, apperr.BadRequest("errors.library.sourceConfigUnsupported", map[string]any{"source": row.source})
	}
	if in.IsVirtual != nil && *in.IsVirtual != row.isVirtual {
		return nil, apperr.BadRequest("errors.library.virtualImmutable", nil)
	}
	roots, err := cleanRoots(in.Name, in.RootPaths, row.isVirtual)
	if err != nil {
		return nil, err
	}
	if row.isVirtual && len(roots) > 0 {
		return nil, apperr.BadRequest("errors.library.virtualRootsNotAllowed", nil)
	}
	if !row.isVirtual {
		if err := s.assertRootsClear(ctx, roots, id); err != nil {
			return nil, err
		}
	}
	if row.isVirtual {
		f := false
		in.RealtimeWatch, in.GenerateThumbnails, in.ExtractChapterImages = &f, &f, &f
		in.DetectMediaSegments, in.AutoClearMissing, in.KeepLocal = &f, &f, &f
	}
	name := strings.TrimSpace(in.Name)
	if err := s.assertNameAvailable(ctx, name, id); err != nil {
		return nil, err
	}
	var overridesParam any
	if in.HasOverrides {
		ov, err := s.validateOverrides(ctx, in.ScrapeOverrides)
		if err != nil {
			return nil, err
		}
		if len(ov) > 0 {
			raw, _ := json.Marshal(ov)
			overridesParam = string(raw)
		}
	}
	var members []int64
	if in.MemberIDs != nil {
		members, err = s.validateMemberIDs(ctx, *in.MemberIDs)
		if err != nil {
			return nil, err
		}
	}
	mode := ""
	if in.AccessMode != nil {
		if *in.AccessMode != "everyone" && *in.AccessMode != "selected" {
			return nil, apperr.BadRequest("errors.library.visibilityInvalid", map[string]any{"value": *in.AccessMode})
		}
		mode = *in.AccessMode
	}
	matchRules := in.MatchRules
	if len(matchRules) == 0 {
		matchRules = json.RawMessage("[]")
	}
	if in.RealtimeWatch != nil && *in.RealtimeWatch && onNetworkMount(roots) {
		f := false
		in.RealtimeWatch = &f
	}
	rootsRaw, _ := json.Marshal(roots)
	now := settings.FormatDBTime(time.Now().UTC())
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	set := []string{"name = ?", "root_paths = ?", "match_rules = ?", "updated_at = ?"}
	args := []any{name, string(rootsRaw), string(matchRules), now}
	addBool := func(col string, p *bool) {
		if p != nil {
			set = append(set, col+" = ?")
			args = append(args, boolToInt(*p))
		}
	}
	addBool("auto_clear_missing", in.AutoClearMissing)
	addBool("realtime_watch", in.RealtimeWatch)
	addBool("generate_thumbnails", in.GenerateThumbnails)
	addBool("extract_chapter_images", in.ExtractChapterImages)
	addBool("detect_media_segments", in.DetectMediaSegments)
	addBool("exclude_from_home", in.ExcludeFromHome)
	addBool("auto_series_collections", in.AutoSeriesCollections)
	addBool("admin_visible", in.AdminVisible)
	addBool("keep_local", in.KeepLocal)
	if in.AccessMode != nil {
		set = append(set, "access_mode = ?")
		args = append(args, mode)
	}
	if in.HasOverrides {
		set = append(set, "scrape_overrides = ?")
		args = append(args, overridesParam)
	}
	if in.HasSourceConfig {
		var sc any
		if len(in.SourceConfig) > 0 {
			raw, _ := json.Marshal(in.SourceConfig)
			sc = string(raw)
		}
		set = append(set, "source_config = ?")
		args = append(args, sc)
	}
	args = append(args, id)
	if _, err := tx.ExecContext(ctx, "UPDATE library SET "+strings.Join(set, ", ")+" WHERE id = ?", args...); err != nil {
		return nil, err
	}
	if in.MemberIDs != nil {
		if _, err := tx.ExecContext(ctx, "DELETE FROM member_library_access WHERE library_id = ?", id); err != nil {
			return nil, err
		}
		for _, mid := range members {
			if _, err := tx.ExecContext(ctx, `INSERT INTO member_library_access (created_at, updated_at, library_id, member_id) VALUES (?,?,?,?)`, now, now, id, mid); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Get(ctx, &auth.Principal{Kind: "admin", IsAdmin: true}, id)
}

type rawLibrary struct {
	id           int64
	name         string
	kind         string
	source       string
	roots        []string
	isDefault    bool
	writeAssets  bool
	genThumbs    bool
	overridesRaw sql.NullString
	isVirtual    bool
}

func (s *Service) rawLibrary(ctx context.Context, id int64) (*rawLibrary, error) {
	var r rawLibrary
	var rootsRaw string
	var isDef int
	var writeAssets, genThumbs sql.NullInt64
	var isVirtual int64
	err := s.DB.SQL.QueryRowContext(ctx, "SELECT id, name, kind, source, root_paths, is_default, write_media_assets, generate_thumbnails, scrape_overrides, COALESCE(is_virtual, 0) FROM library WHERE id = ?", id).
		Scan(&r.id, &r.name, &r.kind, &r.source, &rootsRaw, &isDef, &writeAssets, &genThumbs, &r.overridesRaw, &isVirtual)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.isDefault = isDef != 0
	r.isVirtual = isVirtual != 0
	r.writeAssets = !writeAssets.Valid || writeAssets.Int64 != 0
	r.genThumbs = !genThumbs.Valid || genThumbs.Int64 != 0
	_ = json.Unmarshal([]byte(rootsRaw), &r.roots)
	return &r, nil
}

// LibraryRoots is exported root metadata used by scanners and organize jobs.
type LibraryRoots struct {
	ID                    int64
	Name                  string
	Kind                  string
	Source                string
	RootPaths             []string
	AutoClear             bool
	WriteMediaAssets      bool
	GenerateThumbs        bool
	ExtractChapterImages  bool
	AutoSeriesCollections bool
	ScrapeOverrides       map[string]any
	IsVirtual             bool
}

// Playable reports whether the library's kind/source profile supports video
// playback (and therefore chapter images).
func (m *LibraryRoots) Playable() bool {
	if m == nil {
		return false
	}
	return capabilitiesFor(m.Kind, m.Source).Playable
}

// Meta loads the scan-relevant library configuration.
func (s *Service) Meta(ctx context.Context, id int64) (*LibraryRoots, error) {
	var m LibraryRoots
	var rootsRaw string
	var autoClear, extractChapters int
	var writeAssets, genThumbs, autoSeries, isVirtual int
	var overridesRaw sql.NullString
	err := s.DB.SQL.QueryRowContext(ctx, "SELECT id, name, kind, source, root_paths, auto_clear_missing, write_media_assets, generate_thumbnails, COALESCE(extract_chapter_images, 0), COALESCE(auto_series_collections, 1), scrape_overrides, COALESCE(is_virtual, 0) FROM library WHERE id = ?", id).
		Scan(&m.ID, &m.Name, &m.Kind, &m.Source, &rootsRaw, &autoClear, &writeAssets, &genThumbs, &extractChapters, &autoSeries, &overridesRaw, &isVirtual)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.AutoClear = autoClear != 0
	m.WriteMediaAssets = writeAssets != 0
	m.GenerateThumbs = genThumbs != 0
	m.ExtractChapterImages = extractChapters != 0
	m.AutoSeriesCollections = autoSeries != 0
	m.IsVirtual = isVirtual != 0
	_ = json.Unmarshal([]byte(rootsRaw), &m.RootPaths)
	if overridesRaw.Valid && strings.TrimSpace(overridesRaw.String) != "" {
		_ = json.Unmarshal([]byte(overridesRaw.String), &m.ScrapeOverrides)
	}
	return &m, nil
}

// Reorder rewrites the library display order.
func (s *Service) Reorder(ctx context.Context, orderedIDs []int64) error {
	rows, err := s.DB.SQL.QueryContext(ctx, "SELECT id FROM library")
	if err != nil {
		return err
	}
	existing := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		existing[id] = true
	}
	_ = rows.Close()
	seen := map[int64]bool{}
	for _, id := range orderedIDs {
		if seen[id] {
			return apperr.BadRequest("errors.library.sortDuplicate", nil)
		}
		seen[id] = true
	}
	if len(orderedIDs) != len(existing) {
		return apperr.BadRequest("errors.library.sortListChanged", nil)
	}
	for id := range existing {
		if !seen[id] {
			return apperr.BadRequest("errors.library.sortListChanged", nil)
		}
	}
	now := settings.FormatDBTime(time.Now().UTC())
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for i, id := range orderedIDs {
		if _, err := tx.ExecContext(ctx, "UPDATE library SET sort_order = ?, updated_at = ? WHERE id = ?", i+1, now, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetDefault marks a library as the default for its kind.
func (s *Service) SetDefault(ctx context.Context, id int64) (*View, error) {
	row, err := s.rawLibrary(ctx, id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, apperr.NotFound("errors.library.configMissing", map[string]any{"id": id})
	}
	now := settings.FormatDBTime(time.Now().UTC())
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "UPDATE library SET is_default = 0, updated_at = ? WHERE kind = ? AND id != ?", now, row.kind, id); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE library SET is_default = 1, updated_at = ? WHERE id = ?", now, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Get(ctx, &auth.Principal{Kind: "admin", IsAdmin: true}, id)
}

// Delete removes a library and promotes the earliest remaining default of its kind.
func (s *Service) Delete(ctx context.Context, id int64) error {
	row, err := s.rawLibrary(ctx, id)
	if err != nil {
		return err
	}
	if row == nil {
		return apperr.NotFound("errors.library.configMissing", map[string]any{"id": id})
	}
	now := settings.FormatDBTime(time.Now().UTC())
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	strmPaths, err := s.cleanupCloudForLibrary(ctx, tx, id)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM library WHERE id = ?", id); err != nil {
		return err
	}
	if row.isDefault {
		var nextID int64
		err := tx.QueryRowContext(ctx, "SELECT id FROM library WHERE kind = ? ORDER BY created_at, id LIMIT 1", row.kind).Scan(&nextID)
		if err == nil {
			if _, err := tx.ExecContext(ctx, "UPDATE library SET is_default = 1, updated_at = ? WHERE id = ?", now, nextID); err != nil {
				return err
			}
		} else if err != sql.ErrNoRows {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	removeCloudStrmPaths(strmPaths)
	if s.MediaDir != "" {
		_ = os.Remove(filepath.Join(s.MediaDir, "library-covers", fmt.Sprintf("%d.jpg", id)))
	}
	removeLibraryCollages(s.MetadataDir, id)
	return nil
}

func removeLibraryCollages(metadataDir string, id int64) {
	if metadataDir == "" {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(metadataDir, "library-covers", fmt.Sprintf("%d-*.jpg", id)))
	for _, p := range matches {
		_ = os.Remove(p)
	}
}

// SaveCover stores a normalized JPEG cover for the library.
func (s *Service) SaveCover(id int64, jpeg []byte) error {
	if s.MediaDir == "" {
		return fmt.Errorf("media dir not configured")
	}
	dir := filepath.Join(s.MediaDir, "library-covers")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.jpg", id)), jpeg, 0o644); err != nil {
		return err
	}
	removeLibraryCollages(s.MetadataDir, id)
	return nil
}

// ClearCover removes a custom cover; it returns false when none exists.
func (s *Service) ClearCover(id int64) (bool, error) {
	if s.MediaDir == "" {
		return false, nil
	}
	p := filepath.Join(s.MediaDir, "library-covers", fmt.Sprintf("%d.jpg", id))
	err := os.Remove(p)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func shortDigest(text string) string {
	h := sha1.Sum([]byte(text))
	return hex.EncodeToString(h[:])[:20]
}
