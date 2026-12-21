// Package seed generates the deterministic SQLite fixture used by the M0
// benchmark and differential tests. It never commits binary database files.
package seed

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/db"
)

const (
	DefaultItems = 37000
	DefaultFiles = 70000

	// FixedSecretKey is the deterministic .secret_key used by generated fixtures.
	FixedSecretKey = "IUIqPc6v3_vsUvsCi08pVl65fgJcwMNylQBTG4ofASI="
	// FixedPasswordHash is an Argon2id hash of "movieclaw-m0-pass" produced by
	// pwdlib's recommended parameters (m=65536,t=3,p=4).
	FixedPasswordHash = "$argon2id$v=19$m=65536,t=3,p=4$OkRSoAExUWg6fYIqZ9Ax7g$G+lLfr2um3ETFW5AYIBu3qdoCJQh7XoNpUF/SH+Q2Hk"
	// FixedServerID is the Jellyfin compatibility server id.
	FixedServerID = "e1d187256d85e3ee74d5c4b76d7c8e8e"
	// FixedSessionSecretCipher is a Fernet ciphertext (with enc:: prefix) that
	// decrypts to the deterministic session signing secret.
	FixedSessionSecretCipher = "enc::gAAAAABrKW3AvybFUn4HQ0Eem4bi76Q3r7jbaJbObFL6LtdCLmf1SOd0ka9A2wxBOxyUhgOc-P4exFqLPSzhyeNq9MiIwyxUSPRHKGUMYk_4F2H4IbM1ErueHRuvZ2UpEUT0u-lnaTAD97psAXY-z5QW2UoOcNLd5OtC2QSTOBb4POoRgI3yaYw="
	// FixedHostKeyCipher decrypts to base64(raw bytes 0..31), an Ed25519 seed.
	FixedHostKeyCipher = "enc::gAAAAABrKXBezCCWdtdyoNzwvjOSuihJGVFozeKrVBWAanZS5atihTJSNt9V4BOPDoiDG5UNSE6_4zKqeEb01DvrgvdE-meZPWIAiV4-WSFZWQcFMziu6GC4ePwl3_HHFxJl2rR2hGg4"
)

var baseTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

var titleWords = []string{
	"amber", "beacon", "cinder", "drifter", "ember", "fable", "glacier", "harbor",
	"indigo", "juniper", "kestrel", "lantern", "meadow", "nebula", "orchard", "prism",
	"quartz", "river", "solstice", "thistle", "umbra", "velvet", "willow", "xenon",
	"yarrow", "zephyr", "acorn", "breeze", "cobalt", "dusk", "echo", "falcon",
	"grove", "horizon", "iris", "jade", "kelp", "lumen", "moss", "north",
	"opal", "pebble", "quill", "ridge", "sage", "tide", "unity", "violet",
	"wisp", "aurora", "birch", "cove", "delta", "elm", "fern", "gale",
	"haven", "inlet", "jasper", "knoll", "lark", "marsh", "nectar", "oasis",
}

// Options controls fixture generation.
type Options struct {
	DataDir string
	DBPath  string
	Items   int
	Files   int
	// Profile selects the deterministic seed layout. Empty or "default" is the
	// M0 benchmark fixture; "acceptance" is the small manifest fixture.
	Profile string
}

// Summary reports what was generated.
type Summary struct {
	DBPath     string
	Items      int
	Files      int
	MovieItems int
	TVItems    int
	MovieFiles int
	TVFiles    int
	SearchDocs int
	MemberID   int64
	SecretKey  string
	TotalBytes int64
}

type itemInfo struct {
	id      int64
	kind    string
	library int64
	title   string
	year    int
}

// Generate writes a fresh deterministic database and data/ layout.
func Generate(ctx context.Context, opts Options) (Summary, error) {
	if opts.DataDir == "" {
		opts.DataDir = "./data"
	}
	if opts.Profile == "acceptance" {
		return generateAcceptance(ctx, opts)
	}
	if opts.Items <= 0 {
		return Summary{}, fmt.Errorf("items must be > 0")
	}
	if opts.Files < 0 {
		return Summary{}, fmt.Errorf("files must be >= 0")
	}
	if opts.Files > 2*opts.Items {
		return Summary{}, fmt.Errorf("files (%d) cannot exceed 2*items (%d)", opts.Files, 2*opts.Items)
	}
	if opts.DBPath == "" {
		opts.DBPath = filepath.Join(opts.DataDir, "movieclaw.db")
	}
	movieItems := opts.Items * 24000 / 37000
	tvItems := opts.Items - movieItems
	movieFiles := opts.Files
	if maxMovieFiles := movieItems * 2; movieFiles > maxMovieFiles {
		movieFiles = maxMovieFiles
	}
	tvFiles := opts.Files - movieFiles
	if tvFiles > tvItems*2 {
		return Summary{}, fmt.Errorf("tv files (%d) cannot exceed 2*tv items (%d)", tvFiles, tvItems*2)
	}

	// Data layout compatible with the Python server, without any removed
	// feature directories.
	for _, dir := range []string{
		opts.DataDir,
		filepath.Join(opts.DataDir, "logs"),
		filepath.Join(opts.DataDir, "uploads"),
		filepath.Join(opts.DataDir, "metadata"),
		filepath.Join(opts.DataDir, "cache", "images"),
		filepath.Dir(opts.DBPath),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return Summary{}, fmt.Errorf("create directory %s: %w", dir, err)
		}
	}
	keyPath := filepath.Join(opts.DataDir, ".secret_key")
	if err := os.WriteFile(keyPath, []byte(FixedSecretKey), 0o600); err != nil {
		return Summary{}, fmt.Errorf("write .secret_key: %w", err)
	}
	_ = os.Chmod(keyPath, 0o600)

	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(opts.DBPath + suffix); err != nil && !os.IsNotExist(err) {
			return Summary{}, fmt.Errorf("remove existing database %s: %w", opts.DBPath+suffix, err)
		}
	}

	database, err := db.Open(ctx, opts.DBPath, 32)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = database.Close() }()

	summary, err := populate(ctx, database, opts, movieItems, tvItems, movieFiles, tvFiles)
	if err != nil {
		return Summary{}, err
	}
	summary.DBPath = opts.DBPath
	summary.SecretKey = keyPath

	// Fold WAL back into the main database so the fixture is a single file.
	if _, err := database.SQL.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return Summary{}, fmt.Errorf("wal checkpoint: %w", err)
	}
	return summary, nil
}

func populate(ctx context.Context, database *db.DB, opts Options, movieItems, tvItems, movieFiles, tvFiles int) (Summary, error) {
	conn, err := database.SQL.Conn(ctx)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = tx.Rollback() }()

	baseDB := FormatDBTime(baseTime)

	// app_setting rows. Python SettingStore serializes with spaces after ':' and ','.
	settingRows := []struct {
		id        int64
		namespace string
		value     string
	}{
		{1, "push.arrivals", `{"started_at": "2026-01-01T00:00:00.000000", "marks": {}, "held": {}}`},
		{2, "jellyfin.compat", `{"enabled": true, "server_id": "` + FixedServerID + `", "published_server_url": "", "server_name": "MovieClaw"}`},
		{3, "auth.admin", `{"username": "admin", "password_hash": "` + FixedPasswordHash + `", "nickname": "admin", "created_at": "2026-01-01T00:00:00+00:00"}`},
		{4, "auth.session", `{"secret": "` + FixedSessionSecretCipher + `"}`},
		{5, "auth.locale", `{"last_locale": "zh-Hans"}`},
		{6, "app.server.host_key", `{"private_key": "` + FixedHostKeyCipher + `"}`},
	}
	for _, row := range settingRows {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO app_setting (id, created_at, updated_at, namespace, value_json)
VALUES (?, ?, ?, ?, ?)`, row.id, baseDB, baseDB, row.namespace, row.value); err != nil {
			return Summary{}, fmt.Errorf("insert app_setting %s: %w", row.namespace, err)
		}
	}

	// Libraries.
	if _, err := tx.ExecContext(ctx, `
INSERT INTO library (
  id, created_at, updated_at, name, kind, root_paths, is_default, write_media_assets,
  match_rules, sort_order, auto_clear_missing, stats_item_count, stats_episode_count,
  stats_file_count, stats_total_size_bytes, stats_unidentified_count, stats_missing_count,
  stats_ignored_count, stats_refreshed_at, realtime_watch, scrape_overrides, source,
  generate_thumbnails, exclude_from_home, access_mode, admin_visible,
  extract_chapter_images, auto_series_collections, detect_media_segments, keep_local,
  source_config, last_source_sync_at
) VALUES
 (1, ?, ?, '电影库', 'movie', '["/media/movies"]', 1, 1, '[]', 0, 0, ?, 0, ?, 0, 0, 0, 0, ?, 1, NULL, 'tmdb', 1, 0, 'everyone', 1, 1, 1, 1, 0, NULL, NULL),
 (2, ?, ?, '剧集库', 'tv', '["/media/tv"]', 0, 1, '[]', 1, 0, ?, 0, ?, 0, 0, 0, 0, ?, 1, NULL, 'tmdb', 1, 0, 'everyone', 1, 1, 1, 1, 0, NULL, NULL)
`, baseDB, baseDB, movieItems, movieFiles, baseDB, baseDB, baseDB, tvItems, tvFiles, baseDB); err != nil {
		return Summary{}, fmt.Errorf("insert libraries: %w", err)
	}

	// Member + whitelist.
	if _, err := tx.ExecContext(ctx, `
INSERT INTO member (
  id, created_at, updated_at, username, password_hash, nickname, avatar_path, status,
  token_version, last_login_at, allow_subscribe, allow_search, allow_direct_download,
  all_libraries, all_sites, ui_prefs, content_age_limit, allow_unrated, allow_video_download,
  last_locale
) VALUES (1, ?, ?, 'viewer', ?, 'viewer', NULL, 'active', 0, NULL, 1, 0, 0, 0, 0, NULL, NULL, 0, 1, NULL)
`, baseDB, baseDB, FixedPasswordHash); err != nil {
		return Summary{}, fmt.Errorf("insert member: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO member_library_access (id, created_at, updated_at, member_id, library_id)
VALUES (1, ?, ?, 1, 1)`, baseDB, baseDB); err != nil {
		return Summary{}, fmt.Errorf("insert member_library_access: %w", err)
	}

	// Prepared statements for bulk inserts.
	itemStmt, err := tx.PrepareContext(ctx, `
INSERT INTO media_item (
  id, created_at, updated_at, kind, tmdb_id, imdb_id, douban_id, title, original_title,
  year, aliases, status, poster_path, backdrop_path, metadata_refreshed_at,
  next_refresh_at, scrape_library_id, source, external_id, identity_twins, english_title,
  logo_path, title_translations, season_mapping
) VALUES (?, ?, ?, ?, ?, NULL, NULL, ?, ?, ?, '[]', NULL, NULL, NULL, ?, NULL, NULL, 'tmdb', ?, NULL, NULL, NULL, NULL, NULL)
`)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = itemStmt.Close() }()
	metaStmt, err := tx.PrepareContext(ctx, `
INSERT INTO media_metadata (
  id, created_at, updated_at, media_item_id, overview, tagline, genres, runtime_minutes,
  release_date, content_rating, original_language, origin_countries, studios, vote_average,
  vote_count, directors, "cast", poster_file, backdrop_file, scraped_at, scrape_language,
  poster_locked, backdrop_locked, genre_ids, poster_width, poster_height, series_key,
  series_name, nfo_name, nfo_fingerprint, nfo_mirror_fingerprint, logo_file, logo_locked
) VALUES (?, ?, ?, ?, ?, NULL, '[]', ?, ?, 'PG-13', 'en', '[]', '[]', ?, ?, '[]', '[]', ?, ?, ?, 'en-US', 0, 0, '[]', 500, 750, NULL, NULL, NULL, NULL, NULL, NULL, 0)
`)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = metaStmt.Close() }()
	fileStmt, err := tx.PrepareContext(ctx, `
INSERT INTO library_file (
  id, created_at, updated_at, library_id, media_item_id, season_number, episode_number,
  file_path, size_bytes, container, resolution, video_codec, hdr, bit_depth,
  duration_seconds, bit_rate, media_source, release_group, source, state, local_bytes,
  file_mtime_ns
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'mkv', ?, ?, ?, ?, ?, ?, 'bluray', 'M0', 'scanned', 'in_place', 1, ?)
`)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = fileStmt.Close() }()
	docStmt, err := tx.PrepareContext(ctx, `
INSERT INTO library_search_document (id, entity_kind, entity_id, index_version)
VALUES (?, 'media', ?, 2)
`)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = docStmt.Close() }()
	nameStmt, err := tx.PrepareContext(ctx, `
INSERT INTO library_search_name (document_id, source_field, raw_name, normalized, pinyin, initials)
VALUES (?, 'title', ?, ?, ?, ?)
`)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = nameStmt.Close() }()
	ftsStmt, err := tx.PrepareContext(ctx, `
INSERT INTO library_search_fts (rowid, name_tokens) VALUES (?, ?)
`)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = ftsStmt.Close() }()

	items := make([]itemInfo, 0, opts.Items)
	for i := 0; i < opts.Items; i++ {
		id := int64(i + 1)
		kind := "movie"
		libraryID := int64(1)
		if i >= movieItems {
			kind = "tv"
			libraryID = int64(2)
		}
		title := makeTitle(id)
		year := 2000 + int(id%25)
		created := baseTime.Add(time.Duration(id) * time.Second)
		createdStr := FormatDBTime(created)
		refreshed := FormatDBTime(baseTime.Add(time.Duration(id) * time.Minute))
		if _, err := itemStmt.ExecContext(ctx,
			id, createdStr, createdStr, kind, id, title, title, year, refreshed, fmt.Sprintf("%d", id),
		); err != nil {
			return Summary{}, fmt.Errorf("insert media_item %d: %w", id, err)
		}
		overview := "Seed overview for " + title
		runtime := 90 + int(id%60)
		releaseDate := fmt.Sprintf("%04d-%02d-%02d", year, 1+(id%12), 1+(id%28))
		voteAverage := 5.0 + float64(id%50)/10.0
		voteCount := 100 + int(id%9000)
		if _, err := metaStmt.ExecContext(ctx,
			id, createdStr, createdStr, id, overview, runtime, releaseDate, voteAverage, voteCount,
			fmt.Sprintf("poster-%d.jpg", id), fmt.Sprintf("backdrop-%d.jpg", id), createdStr,
		); err != nil {
			return Summary{}, fmt.Errorf("insert media_metadata %d: %w", id, err)
		}
		items = append(items, itemInfo{id: id, kind: kind, library: libraryID, title: title, year: year})

		if _, err := docStmt.ExecContext(ctx, id, id); err != nil {
			return Summary{}, fmt.Errorf("insert search document %d: %w", id, err)
		}
		text, pinyin, initials := nameForms(title)
		if _, err := nameStmt.ExecContext(ctx, id, title, text, pinyin, initials); err != nil {
			return Summary{}, fmt.Errorf("insert search name %d: %w", id, err)
		}
		if _, err := ftsStmt.ExecContext(ctx, id, nameTokens(text, pinyin, initials)); err != nil {
			return Summary{}, fmt.Errorf("insert search fts %d: %w", id, err)
		}
	}

	// Allocate files deterministically: first pass one per item, second pass a
	// second file for the earliest items until the budget is exhausted.
	fileID := int64(0)
	itemIndex := 0
	var totalBytes int64
	addFile := func(item itemInfo, part int) error {
		fileID++
		slug := strings.ReplaceAll(strings.ToLower(item.title), " ", "-")
		season, episode := 0, 0
		if item.kind == "tv" {
			season, episode = 1, part
		}
		var path string
		if item.kind == "movie" {
			path = fmt.Sprintf("/media/movies/%s/%s-part%d.mkv", slug, slug, part)
		} else {
			path = fmt.Sprintf("/media/tv/%s/%s-S01E%02d.mkv", slug, slug, part)
		}
		size := int64(1_000_000_000) + (fileID%997)*1_000_000 + fileID
		created := baseTime.Add(time.Duration(item.id)*time.Second + time.Duration(part)*time.Minute)
		createdStr := FormatDBTime(created)
		resolution := "1080p"
		codec := "h264"
		hdr := ""
		bitDepth := 8
		if fileID%7 == 0 {
			resolution = "2160p"
			codec = "hevc"
			hdr = "HDR10"
			bitDepth = 10
		}
		duration := 5400 + int(item.id%3600)
		bitRate := 8_000_000 + int(item.id%4)*2_000_000
		mtime := created.UnixNano()
		if _, err := fileStmt.ExecContext(ctx,
			fileID, createdStr, createdStr, item.library, item.id, season, episode, path, size,
			resolution, codec, hdr, bitDepth, duration, bitRate, mtime,
		); err != nil {
			return fmt.Errorf("insert library_file %d: %w", fileID, err)
		}
		totalBytes += size
		return nil
	}

	// First pass: one file per item while budget remains.
	remaining := opts.Files
	itemIndex = 0
	for itemIndex < len(items) && remaining > 0 {
		if err := addFile(items[itemIndex], 1); err != nil {
			return Summary{}, err
		}
		itemIndex++
		remaining--
	}
	// Second pass: second file for the earliest items.
	itemIndex = 0
	for itemIndex < len(items) && remaining > 0 {
		if err := addFile(items[itemIndex], 2); err != nil {
			return Summary{}, err
		}
		itemIndex++
		remaining--
	}

	// Update library stats from generated rows.
	for _, lib := range []struct {
		id    int64
		items int
		files int
	}{{1, movieItems, movieFiles}, {2, tvItems, tvFiles}} {
		var size int64
		if err := tx.QueryRowContext(ctx,
			"SELECT COALESCE(sum(size_bytes), 0) FROM library_file WHERE library_id = ?", lib.id,
		).Scan(&size); err != nil {
			return Summary{}, err
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE library SET stats_item_count = ?, stats_file_count = ?, stats_total_size_bytes = ?,
                  stats_refreshed_at = ?
WHERE id = ?`, lib.items, lib.files, size, baseDB, lib.id); err != nil {
			return Summary{}, err
		}
	}

	// The fixture index is fully up to date: clear dirty markers produced by
	// the media_item insert trigger.
	if _, err := tx.ExecContext(ctx, "DELETE FROM library_search_dirty"); err != nil {
		return Summary{}, fmt.Errorf("clear search dirty table: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Summary{}, err
	}
	return Summary{
		Items:      opts.Items,
		Files:      opts.Files,
		MovieItems: movieItems,
		TVItems:    tvItems,
		MovieFiles: movieFiles,
		TVFiles:    tvFiles,
		SearchDocs: opts.Items,
		MemberID:   1,
		TotalBytes: totalBytes,
	}, nil
}

func makeTitle(id int64) string {
	n := len(titleWords)
	i := int(id - 1)
	first := titleWords[i%n]
	second := titleWords[(i*7+3)%n]
	return fmt.Sprintf("%s %s %05d", first, second, id)
}

// FormatDBTime mirrors SQLAlchemy's naive UTC DATETIME storage format.
func FormatDBTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000")
}

// nameForms reproduces search_matching.name_forms for ASCII titles:
// text=compact lowercase, pinyin=text, initials=first char of each word when
// the title has more than one word.
func nameForms(raw string) (text, pinyin, initials string) {
	var b strings.Builder
	for _, r := range strings.ToLower(raw) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	text = b.String()
	pinyin = text
	words := strings.FieldsFunc(strings.ToLower(raw), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	if len(words) > 1 {
		var ib strings.Builder
		for _, w := range words {
			ib.WriteByte(w[0])
		}
		initials = ib.String()
	}
	return text, pinyin, initials
}

func grams(value string) map[string]struct{} {
	out := map[string]struct{}{}
	runes := []rune(value)
	for _, r := range runes {
		out["g"+fmt.Sprintf("%x", []byte(string(r)))] = struct{}{}
	}
	for i := 0; i+1 < len(runes); i++ {
		out["g"+fmt.Sprintf("%x", []byte(string(runes[i:i+2])))] = struct{}{}
	}
	return out
}

func nameTokens(text, pinyin, initials string) string {
	all := map[string]struct{}{}
	for _, value := range []string{text, pinyin, initials} {
		for token := range grams(value) {
			all[token] = struct{}{}
		}
	}
	tokens := make([]string, 0, len(all))
	for token := range all {
		tokens = append(tokens, token)
	}
	sort.Strings(tokens)
	return strings.Join(tokens, " ")
}

// generateAcceptance writes the small deterministic acceptance seed described
// by server/acceptance/fixtures/seed_manifest.json.
func generateAcceptance(ctx context.Context, opts Options) (Summary, error) {
	if opts.DBPath == "" {
		opts.DBPath = filepath.Join(opts.DataDir, "movieclaw.db")
	}
	for _, dir := range []string{
		opts.DataDir,
		filepath.Join(opts.DataDir, "logs"),
		filepath.Join(opts.DataDir, "uploads"),
		filepath.Join(opts.DataDir, "metadata"),
		filepath.Join(opts.DataDir, "cache", "images"),
		filepath.Dir(opts.DBPath),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return Summary{}, fmt.Errorf("create directory %s: %w", dir, err)
		}
	}
	keyPath := filepath.Join(opts.DataDir, ".secret_key")
	if err := os.WriteFile(keyPath, []byte(FixedSecretKey), 0o600); err != nil {
		return Summary{}, fmt.Errorf("write .secret_key: %w", err)
	}
	_ = os.Chmod(keyPath, 0o600)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(opts.DBPath + suffix); err != nil && !os.IsNotExist(err) {
			return Summary{}, fmt.Errorf("remove existing database %s: %w", opts.DBPath+suffix, err)
		}
	}
	database, err := db.Open(ctx, opts.DBPath, 32)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = database.Close() }()

	const (
		adminHash  = "$argon2id$v=19$m=65536,t=3,p=4$YWNjZXB0YW5jZS1zYWx0MQ$+Vo/PmQmETy130Gus3H/WCYd9N7VuwBR0exDTIpnGF0"
		memberHash = "$argon2id$v=19$m=65536,t=3,p=4$YWNjZXB0YW5jZS1zYWx0Mg$HmZ9AD5H2Ljv7xGe//Ewikm7bE4X0RBPZG5uJ9EYjlg"
		ts         = "2026-01-01 00:00:00.000000"
	)
	conn, err := database.SQL.Conn(ctx)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = tx.Rollback() }()
	statements := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO app_setting (id, created_at, updated_at, namespace, value_json) VALUES (?, ?, ?, ?, ?)`,
			[]any{1, ts, ts, "auth.admin", `{"username": "admin", "password_hash": "` + adminHash + `", "nickname": "Admin", "created_at": "2026-01-01T00:00:00Z"}`}},
		{`INSERT INTO app_setting (id, created_at, updated_at, namespace, value_json) VALUES (?, ?, ?, ?, ?)`,
			[]any{2, ts, ts, "jellyfin.compat", `{"enabled": true, "server_id": "0123456789abcdef0123456789abcdef", "published_server_url": "", "server_name": "MovieClaw"}`}},
		{`INSERT INTO member (id, created_at, updated_at, username, password_hash, nickname, avatar_path, status, token_version, last_login_at, allow_subscribe, allow_search, allow_direct_download, all_libraries, all_sites, ui_prefs, content_age_limit, allow_unrated, allow_video_download, last_locale)
VALUES (1, ?, ?, 'family', ?, 'Family', NULL, 'active', 0, NULL, 1, 0, 0, 1, 1, NULL, NULL, 0, 1, NULL)`,
			[]any{ts, ts, memberHash}},
		{`INSERT INTO library (id, created_at, updated_at, name, kind, root_paths, is_default, write_media_assets, match_rules, sort_order, auto_clear_missing, stats_item_count, stats_episode_count, stats_file_count, stats_total_size_bytes, stats_unidentified_count, stats_missing_count, stats_ignored_count, stats_refreshed_at, realtime_watch, scrape_overrides, source, generate_thumbnails, exclude_from_home, access_mode, admin_visible, extract_chapter_images, auto_series_collections, keep_local, source_config, last_source_sync_at)
VALUES (1, ?, ?, '验收电影库', 'movie', '["/media/acceptance/movies"]', 1, 1, '[]', 0, 0, 1, 0, 1, 1048576, 0, 0, 0, ?, 1, NULL, 'tmdb', 1, 0, 'everyone', 1, 1, 1, 0, NULL, NULL)`,
			[]any{ts, ts, ts}},
		{`INSERT INTO library (id, created_at, updated_at, name, kind, root_paths, is_default, write_media_assets, match_rules, sort_order, auto_clear_missing, stats_item_count, stats_episode_count, stats_file_count, stats_total_size_bytes, stats_unidentified_count, stats_missing_count, stats_ignored_count, stats_refreshed_at, realtime_watch, scrape_overrides, source, generate_thumbnails, exclude_from_home, access_mode, admin_visible, extract_chapter_images, auto_series_collections, keep_local, source_config, last_source_sync_at)
VALUES (2, ?, ?, '验收剧集库', 'tv', '["/media/acceptance/tv"]', 0, 1, '[]', 1, 0, 1, 1, 1, 1048576, 0, 0, 0, ?, 1, NULL, 'tmdb', 1, 0, 'everyone', 1, 1, 1, 0, NULL, NULL)`,
			[]any{ts, ts, ts}},
		{`INSERT INTO media_item (id, created_at, updated_at, kind, tmdb_id, title, original_title, year, aliases, status, poster_path, backdrop_path, scrape_library_id, source, external_id)
VALUES (1, ?, ?, 'movie', 300, '某电影', 'Some Movie', 2020, '[]', 'Released', '/fixture-poster.jpg', NULL, 1, 'tmdb', '300')`,
			[]any{ts, ts}},
		{`INSERT INTO media_item (id, created_at, updated_at, kind, tmdb_id, title, original_title, year, aliases, status, poster_path, backdrop_path, scrape_library_id, source, external_id)
VALUES (2, ?, ?, 'tv', 200, '测试剧集', 'Test Show', 2024, '[]', 'Returning Series', '/fixture-poster.jpg', NULL, 2, 'tmdb', '200')`,
			[]any{ts, ts}},
		{`INSERT INTO media_metadata (id, created_at, updated_at, media_item_id, overview, genres, runtime_minutes, release_date, content_rating, original_language, origin_countries, studios, vote_average, vote_count, directors, "cast", scraped_at, scrape_language, genre_ids)
VALUES (1, ?, ?, 1, '一部用于验收的假电影。', '[{"id": 18, "name": "剧情"}]', 95, '2020-05-01', NULL, 'zh', '["CN"]', '["Acceptance Studio"]', NULL, NULL, '[]', '[]', ?, 'zh-Hans', '[18]')`,
			[]any{ts, ts, ts}},
		{`INSERT INTO media_metadata (id, created_at, updated_at, media_item_id, overview, genres, runtime_minutes, release_date, content_rating, original_language, origin_countries, studios, vote_average, vote_count, directors, "cast", scraped_at, scrape_language, genre_ids)
VALUES (2, ?, ?, 2, '一部用于验收的假剧集。', '[{"id": 18, "name": "剧情"}]', 45, '2024-01-01', NULL, 'zh', '["CN"]', '["Acceptance Studio"]', NULL, NULL, '[]', '[]', ?, 'zh-Hans', '[18]')`,
			[]any{ts, ts, ts}},
		{`INSERT INTO media_season (id, created_at, updated_at, media_item_id, season_number, name, air_date, episode_count)
VALUES (1, ?, ?, 2, 1, '第 1 季', '2024-01-01', 1)`, []any{ts, ts}},
		{`INSERT INTO media_episode (id, created_at, updated_at, media_item_id, season_number, episode_number, name, air_date, runtime_minutes)
VALUES (1, ?, ?, 2, 1, 1, 'E1', '2024-01-01', 45)`, []any{ts, ts}},
		{`INSERT INTO library_file (id, created_at, updated_at, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, container, resolution, video_codec, duration_seconds, source, state, audio_streams, subtitle_streams, external_subtitles, local_bytes)
VALUES (1, ?, ?, 1, 1, 0, 0, '/media/acceptance/movies/Some.Movie.2020.1080p.mkv', 1048576, 'mkv', '1080p', 'h264', 5700, 'scan', 'in_place', ?, ?, '[]', 1)`,
			[]any{ts, ts, `[{"codec": "aac", "language": "zho", "default": true}]`, `[{"codec": "subrip", "language": "zho", "default": true}]`}},
		{`INSERT INTO library_file (id, created_at, updated_at, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, container, resolution, video_codec, duration_seconds, source, state, audio_streams, subtitle_streams, external_subtitles, local_bytes)
VALUES (2, ?, ?, 2, 2, 1, 1, '/media/acceptance/tv/Test.Show.S01E01.1080p.mkv', 1048576, 'mkv', '1080p', 'h264', 2700, 'scan', 'in_place', ?, ?, '[]', 1)`,
			[]any{ts, ts, `[{"codec": "aac", "language": "zho", "default": true}]`, `[{"codec": "subrip", "language": "zho", "default": true}]`}},
		{`INSERT INTO playback_state (id, created_at, updated_at, member_id, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite, last_played_at, favorited_at)
VALUES (1, ?, ?, 0, 1, 0, 0, 60000, 0, 0, 1, '2026-01-01 00:00:00.000000', '2026-01-01 00:00:00.000000')`,
			[]any{ts, ts}},
		{`INSERT INTO site_credential (id, created_at, updated_at, site_id, auth_type, cookie, enabled, status)
VALUES (1, ?, ?, 'acceptance-cookie', 'COOKIE', 'enc::gAAAAABrKW7IBXCQZ3jfSrTEy0cSgSGvtafbDr3nHyV0FN7BbVDlFM33s4idQ1hpfOjqb-K6fu6AUoXOHCMee2-ri6augdH5kYRty9cU56OnFrSwau8JLUM=', 1, 'PENDING'),
       (2, ?, ?, 'acceptance-legacy', 'COOKIE', 'legacy-plaintext-secret', 1, 'PENDING')`,
			[]any{ts, ts, ts, ts}},
		{`INSERT INTO llm_provider (id, created_at, updated_at, provider_type, base_url, api_key, default_model, status, name, api_protocol)
VALUES (1, ?, ?, 'openai', 'http://127.0.0.1:18080/v1', 'enc::gAAAAABrKW7ISVvaL3gWasdbzSVMacFgCEoBWm2aeKvWNWdRtLEY0vwodcwq_vTRzmfQL6a2ixf8tfuAIeQmPyK5iSlWa-_jy_6_ro7i5HczgoIXOn94MYE=', 'fixture-model', 'OK', 'Acceptance OpenAI', 'chat_completions')`,
			[]any{ts, ts}},
		{`INSERT INTO library_search_document (id, entity_kind, entity_id, index_version) VALUES (1, 'media', 1, 2), (2, 'media', 2, 2)`, nil},
		{`INSERT INTO library_search_name (document_id, source_field, raw_name, normalized, pinyin, initials) VALUES
(1, 'title', '某电影', '某电影', 'moudianying', 'mdy'),
(2, 'title', '测试剧集', '测试剧集', 'ceshijuji', 'csjj')`, nil},
		{`INSERT INTO library_search_fts (rowid, name_tokens) VALUES (1, '某电影 moudianying mdy'), (2, '测试剧集 ceshijuji csjj')`, nil},
	}
	for _, st := range statements {
		if _, err := tx.ExecContext(ctx, st.sql, st.args...); err != nil {
			return Summary{}, fmt.Errorf("acceptance seed: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM library_search_dirty"); err != nil {
		return Summary{}, err
	}
	if err := tx.Commit(); err != nil {
		return Summary{}, err
	}
	if _, err := database.SQL.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return Summary{}, err
	}
	return Summary{
		DBPath: opts.DBPath, Items: 2, Files: 2, MovieItems: 1, TVItems: 1,
		MovieFiles: 1, TVFiles: 1, SearchDocs: 2, MemberID: 1, TotalBytes: 2 * 1048576, SecretKey: keyPath,
	}, nil
}

// Base64Raw returns the base64 of the deterministic host key seed bytes.
func Base64Raw() string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i)
	}
	return base64.StdEncoding.EncodeToString(raw)
}
