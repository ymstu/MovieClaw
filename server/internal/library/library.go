// Package library implements the M0 read-only media library listing path with
// the same access matrix and LibraryView JSON shape as the Python server.
package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/db"
	"github.com/movieclaw/movieclaw/server/internal/events"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/settings"

	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

// Capabilities mirrors LibraryCapabilitiesView.
type Capabilities struct {
	Scraped            bool    `json:"scraped"`
	Episodic           bool    `json:"episodic"`
	Naming             bool    `json:"naming"`
	Subscribable       bool    `json:"subscribable"`
	WriteNFO           bool    `json:"write_nfo"`
	DefaultAspect      float64 `json:"default_aspect"`
	JellyfinCollection string  `json:"jellyfin_collection"`
	Playable           bool    `json:"playable"`
}

// Stats mirrors LibraryStats.
type Stats struct {
	ItemCount         int64 `json:"item_count"`
	FileCount         int64 `json:"file_count"`
	TotalSizeBytes    int64 `json:"total_size_bytes"`
	UnidentifiedCount int64 `json:"unidentified_count"`
	MissingCount      int64 `json:"missing_count"`
	IgnoredCount      int64 `json:"ignored_count"`
}

// View mirrors LibraryView field order exactly.
type View struct {
	ID                    int64           `json:"id"`
	Name                  string          `json:"name"`
	Kind                  string          `json:"kind"`
	Source                string          `json:"source"`
	SourceTitle           *string         `json:"source_title"`
	SourceIcon            *string         `json:"source_icon"`
	SourceConfigured      bool            `json:"source_configured"`
	LastSourceSyncAt      *string         `json:"last_source_sync_at"`
	Capabilities          Capabilities    `json:"capabilities"`
	GenerateThumbnails    bool            `json:"generate_thumbnails"`
	ExtractChapterImages  bool            `json:"extract_chapter_images"`
	DetectMediaSegments   bool            `json:"detect_media_segments"`
	ExcludeFromHome       bool            `json:"exclude_from_home"`
	AutoSeriesCollections bool            `json:"auto_series_collections"`
	AccessMode            string          `json:"access_mode"`
	AdminVisible          bool            `json:"admin_visible"`
	MemberIDs             []int64         `json:"member_ids"`
	ViewerAccess          bool            `json:"viewer_access"`
	RootPaths             []string        `json:"root_paths"`
	PrimaryRoot           *string         `json:"primary_root"`
	IsDefault             bool            `json:"is_default"`
	MatchRules            json.RawMessage `json:"match_rules"`
	AutoClearMissing      bool            `json:"auto_clear_missing"`
	RealtimeWatch         bool            `json:"realtime_watch"`
	KeepLocal             *bool           `json:"keep_local"`
	NetworkMount          bool            `json:"network_mount"`
	CustomCover           bool            `json:"custom_cover"`
	ScrapeOverrides       json.RawMessage `json:"scrape_overrides"`
	Stats                 Stats           `json:"stats"`
	Scanning              bool            `json:"scanning"`
	ScanProgress          any             `json:"scan_progress"`
	LastScan              any             `json:"last_scan"`
	Organizing            bool            `json:"organizing"`
	OrganizeProgress      any             `json:"organize_progress"`
	LastOrganize          any             `json:"last_organize"`
	MetadataRefresh       any             `json:"metadata_refresh"`
	ChapterJob            any             `json:"chapter_job"`
	CloudUpload           any             `json:"cloud_upload"`
	CloudFolders          any             `json:"cloud_folders"`
	CreatedAt             string          `json:"created_at"`
	UpdatedAt             string          `json:"updated_at"`
	IsVirtual             bool            `json:"is_virtual"`
}

// Service serves library reads.
type Service struct {
	DB          *db.DB
	Auth        *auth.Service
	MediaDir    string
	MetadataDir string
	Store       *settings.Store
	// Jobs is the job ledger, used by import-watch entry actions to cancel or
	// resume the ingest job bound to a ledger row.
	Jobs *jobs.Store
	// Events is the domain event log; scan ingestion publishes
	// library.files.added for media helper plugins such as STRM prefetch.
	Events *events.Store
	// TMDBClient creates the TMDB client used by scan/scrape. When nil the
	// default direct client is used; httpapi wires the network egress proxy
	// here so library scraping honors Settings → Network.
	TMDBClient func(ctx context.Context) *tmdb.Client
}

func (s *Service) tmdbClient(ctx context.Context) *tmdb.Client {
	if s.TMDBClient != nil {
		if client := s.TMDBClient(ctx); client != nil {
			return client
		}
	}
	return tmdb.New()
}

// NewService creates the library service.
func NewService(database *db.DB, authSvc *auth.Service, mediaDir, metadataDir string, store *settings.Store) *Service {
	return &Service{DB: database, Auth: authSvc, MediaDir: mediaDir, MetadataDir: metadataDir, Store: store}
}

// List returns libraries visible to the principal (or all manageable libraries
// for admins with scope=all), matching GET /api/v1/libraries.
func (s *Service) List(ctx context.Context, p *auth.Principal, kind, scope string) ([]View, error) {
	query := `
SELECT id, name, kind, source, source_config, last_source_sync_at, root_paths, is_default,
       match_rules, auto_clear_missing, realtime_watch, keep_local, access_mode, admin_visible,
       stats_item_count, stats_file_count, stats_total_size_bytes, stats_unidentified_count,
       stats_missing_count, stats_ignored_count, generate_thumbnails, extract_chapter_images,
       detect_media_segments, exclude_from_home, auto_series_collections, scrape_overrides,
       created_at, updated_at, COALESCE(is_virtual, 0)
FROM library`
	var args []any
	if kind != "" {
		query += " WHERE kind = ?"
		args = append(args, kind)
	}
	query += " ORDER BY sort_order, id"
	rows, err := s.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var all []View
	for rows.Next() {
		var v View
		var sourceConfig, lastSync, rootPaths, matchRules, scrapeOverrides sql.NullString
		var keepLocal sql.NullInt64
		var genThumb, extractCh, detectSeg, excludeHome, autoSeries, autoClear, realtime int64
		var accessMode string
		var adminVisible int64
		var isVirtual int64
		if err := rows.Scan(&v.ID, &v.Name, &v.Kind, &v.Source, &sourceConfig, &lastSync,
			&rootPaths, &v.IsDefault, &matchRules, &autoClear, &realtime, &keepLocal,
			&accessMode, &adminVisible, &v.Stats.ItemCount, &v.Stats.FileCount,
			&v.Stats.TotalSizeBytes, &v.Stats.UnidentifiedCount, &v.Stats.MissingCount,
			&v.Stats.IgnoredCount, &genThumb, &extractCh, &detectSeg, &excludeHome,
			&autoSeries, &scrapeOverrides, &v.CreatedAt, &v.UpdatedAt, &isVirtual); err != nil {
			return nil, err
		}
		v.IsVirtual = isVirtual != 0
		v.GenerateThumbnails = genThumb != 0
		v.ExtractChapterImages = extractCh != 0
		v.DetectMediaSegments = detectSeg != 0
		v.ExcludeFromHome = excludeHome != 0
		v.AutoSeriesCollections = autoSeries != 0
		v.AutoClearMissing = autoClear != 0
		v.RealtimeWatch = realtime != 0
		v.AccessMode = accessMode
		v.AdminVisible = adminVisible != 0
		if keepLocal.Valid {
			b := keepLocal.Int64 != 0
			v.KeepLocal = &b
		}
		v.MemberIDs = []int64{}
		v.RootPaths = []string{}
		if rootPaths.Valid && rootPaths.String != "" {
			_ = json.Unmarshal([]byte(rootPaths.String), &v.RootPaths)
		}
		if len(v.RootPaths) > 0 {
			root := v.RootPaths[0]
			v.PrimaryRoot = &root
		}
		if matchRules.Valid && strings.TrimSpace(matchRules.String) != "" {
			v.MatchRules = json.RawMessage(matchRules.String)
		} else {
			v.MatchRules = json.RawMessage("[]")
		}
		if scrapeOverrides.Valid && strings.TrimSpace(scrapeOverrides.String) != "" {
			v.ScrapeOverrides = json.RawMessage(scrapeOverrides.String)
		} else {
			v.ScrapeOverrides = json.RawMessage("{}")
		}
		v.SourceTitle = nil
		v.SourceIcon = nil
		v.SourceConfigured = false
		v.LastSourceSyncAt = nil
		v.Capabilities = capabilitiesFor(v.Kind, v.Source)
		if v.IsVirtual {
			v.Capabilities = virtualCapabilities(v.Kind)
		}
		v.NetworkMount = onNetworkMount(v.RootPaths)
		v.CustomCover = s.hasCustomCover(v.ID)
		v.CreatedAt = formatAPI(v.CreatedAt)
		v.UpdatedAt = formatAPI(v.UpdatedAt)
		all = append(all, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	visible, err := s.visibleLibraryIDs(ctx, p)
	if err != nil {
		return nil, err
	}
	memberIDsByLib := map[int64][]int64{}
	if p.IsAdmin {
		memberIDsByLib, err = s.memberIDsByLibrary(ctx)
		if err != nil {
			return nil, err
		}
	}
	result := make([]View, 0, len(all))
	for _, v := range all {
		if scope != "all" || !p.IsAdmin {
			if !visible[v.ID] {
				continue
			}
		}
		v.ViewerAccess = visible[v.ID]
		if p.IsAdmin {
			if ids, ok := memberIDsByLib[v.ID]; ok {
				v.MemberIDs = ids
			}
		}
		if !p.IsAdmin {
			v.RootPaths = []string{}
			v.PrimaryRoot = nil
		}
		s.attachJobStates(ctx, &v)
		result = append(result, v)
	}
	return result, nil
}

func formatAPI(raw string) string {
	t, err := settings.ParseDBTime(raw)
	if err != nil {
		return raw
	}
	return settings.FormatAPITime(t)
}

func (s *Service) hasCustomCover(id int64) bool {
	if s.MediaDir == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(s.MediaDir, "library-covers", strconv.FormatInt(id, 10)+".jpg"))
	return err == nil && !info.IsDir()
}

func (s *Service) memberIDsByLibrary(ctx context.Context) (map[int64][]int64, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, "SELECT library_id, member_id FROM member_library_access ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64][]int64{}
	for rows.Next() {
		var libID, memberID int64
		if err := rows.Scan(&libID, &memberID); err != nil {
			return nil, err
		}
		out[libID] = append(out[libID], memberID)
	}
	return out, rows.Err()
}

func (s *Service) visibleLibraryIDs(ctx context.Context, p *auth.Principal) (map[int64]bool, error) {
	type libFlag struct {
		id           int64
		accessMode   string
		adminVisible bool
	}
	rows, err := s.DB.SQL.QueryContext(ctx, "SELECT id, access_mode, admin_visible FROM library")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var flags []libFlag
	for rows.Next() {
		var f libFlag
		var admin int64
		if err := rows.Scan(&f.id, &f.accessMode, &admin); err != nil {
			return nil, err
		}
		f.adminVisible = admin != 0
		flags = append(flags, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	visible := map[int64]bool{}
	if p.Share != nil {
		if p.Share.LibraryID == nil {
			for _, f := range flags {
				if f.adminVisible {
					visible[f.id] = true
				}
			}
			return visible, nil
		}
		visible[*p.Share.LibraryID] = true
		return visible, nil
	}
	if p.Kind == "admin" {
		for _, f := range flags {
			if f.adminVisible {
				visible[f.id] = true
			}
		}
		return visible, nil
	}
	if p.Member == nil {
		for _, f := range flags {
			if f.accessMode == "everyone" {
				visible[f.id] = true
			}
		}
		return visible, nil
	}
	granted := map[int64]bool{}
	grows, err := s.DB.SQL.QueryContext(ctx, "SELECT library_id FROM member_library_access WHERE member_id = ?", p.MemberID)
	if err != nil {
		return nil, err
	}
	for grows.Next() {
		var id int64
		if err := grows.Scan(&id); err != nil {
			_ = grows.Close()
			return nil, err
		}
		granted[id] = true
	}
	if err := grows.Err(); err != nil {
		_ = grows.Close()
		return nil, err
	}
	_ = grows.Close()
	if p.Member.AllLibraries {
		for _, f := range flags {
			if f.accessMode == "everyone" {
				visible[f.id] = true
			}
		}
	}
	for id := range granted {
		visible[id] = true
	}
	return visible, nil
}

func capabilitiesFor(kind, source string) Capabilities {
	switch kind + "/" + source {
	case "movie/tmdb":
		return Capabilities{Scraped: true, Episodic: false, Naming: true, Subscribable: true, WriteNFO: true, DefaultAspect: 0.6667, JellyfinCollection: "movies", Playable: true}
	case "tv/tmdb":
		return Capabilities{Scraped: true, Episodic: true, Naming: true, Subscribable: true, WriteNFO: true, DefaultAspect: 0.6667, JellyfinCollection: "tvshows", Playable: true}
	case "video/local":
		return Capabilities{Scraped: false, Episodic: false, Naming: false, Subscribable: false, WriteNFO: false, DefaultAspect: 1.7778, JellyfinCollection: "homevideos", Playable: true}
	case "photo/local":
		return Capabilities{Scraped: false, Episodic: false, Naming: false, Subscribable: false, WriteNFO: false, DefaultAspect: 1.3333, JellyfinCollection: "photos", Playable: false}
	}
	// Conservative fallback for unknown/external sources.
	aspect := 1.7778
	if kind == "movie" {
		aspect = 0.6667
	}
	collection := "homevideos"
	if kind == "photo" {
		collection = "photos"
	}
	return Capabilities{
		Episodic:           kind == "tv",
		DefaultAspect:      aspect,
		JellyfinCollection: collection,
		Playable:           kind != "photo",
	}
}

func virtualCapabilities(kind string) Capabilities {
	return Capabilities{
		Scraped: true, Episodic: kind == "tv", Naming: false, Subscribable: false,
		WriteNFO: false, DefaultAspect: 0.6667,
		JellyfinCollection: map[bool]string{true: "tvshows", false: "movies"}[kind == "tv"],
		Playable:           true,
	}
}

// network mount classification mirrors services/library/mounts.py.
var networkFSTypes = map[string]bool{
	"nfs": true, "nfs4": true, "cifs": true, "smb3": true, "smbfs": true,
	"ncpfs": true, "afs": true, "9p": true, "davfs": true, "sshfs": true,
}

func onNetworkMount(rootPaths []string) bool {
	mounts := systemMounts()
	for _, root := range rootPaths {
		if mountKindOf(root, mounts) == "network" {
			return true
		}
	}
	return false
}

type mountEntry struct {
	point  string
	fstype string
}

func systemMounts() []mountEntry {
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil
	}
	var entries []mountEntry
	for _, line := range strings.Split(string(raw), "\n") {
		parts := strings.Fields(line)
		if len(parts) < 3 {
			continue
		}
		entries = append(entries, mountEntry{point: unescapeMount(parts[1]), fstype: parts[2]})
	}
	sort.SliceStable(entries, func(i, j int) bool { return len(entries[i].point) > len(entries[j].point) })
	return entries
}

func unescapeMount(field string) string {
	var b strings.Builder
	for i := 0; i < len(field); i++ {
		if field[i] == '\\' && i+3 < len(field) &&
			field[i+1] >= '0' && field[i+1] <= '7' &&
			field[i+2] >= '0' && field[i+2] <= '7' &&
			field[i+3] >= '0' && field[i+3] <= '7' {
			v := (field[i+1]-'0')*64 + (field[i+2]-'0')*8 + (field[i+3] - '0')
			b.WriteByte(v)
			i += 3
		} else {
			b.WriteByte(field[i])
		}
	}
	return b.String()
}

func mountKindOf(path string, mounts []mountEntry) string {
	if len(mounts) == 0 {
		return "unknown"
	}
	for _, m := range mounts {
		if path == m.point || (strings.HasPrefix(path, m.point) && (strings.HasSuffix(m.point, "/") || len(path) > len(m.point) && path[len(m.point)] == '/')) {
			return classifyFS(m.fstype)
		}
	}
	return "unknown"
}

func classifyFS(fstype string) string {
	if fstype == "fuse.mergerfs" {
		return "local"
	}
	if networkFSTypes[fstype] || strings.HasPrefix(fstype, "fuse") || strings.HasPrefix(fstype, "nfs") {
		return "network"
	}
	return "local"
}
