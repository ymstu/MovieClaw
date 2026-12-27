package httpapi

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/config"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
)

func writeStorageFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x", size)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func storageDirByKey(t *testing.T, usage map[string]any, key string) map[string]any {
	t.Helper()
	dirs, ok := usage["dirs"].([]any)
	if !ok {
		t.Fatalf("usage.dirs = %T (%v)", usage["dirs"], usage["dirs"])
	}
	for _, raw := range dirs {
		dir := raw.(map[string]any)
		if dir["key"] == key {
			return dir
		}
	}
	t.Fatalf("storage dir %q missing from %v", key, usage["dirs"])
	return nil
}

func storageDirKeys(usage map[string]any) []string {
	dirs, _ := usage["dirs"].([]any)
	keys := make([]string, 0, len(dirs))
	for _, raw := range dirs {
		keys = append(keys, raw.(map[string]any)["key"].(string))
	}
	return keys
}

func pollStorageUsage(t *testing.T, app *App, cookies ...*http.Cookie) map[string]any {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		rec := doRequest(t, app, http.MethodGet, "/api/v1/app/storage", "", nil, cookies...)
		if rec.Code != http.StatusOK {
			t.Fatalf("storage usage status=%d body=%s", rec.Code, rec.Body.String())
		}
		data := dataMap(t, rec)
		if usage, ok := data["usage"].(map[string]any); ok && data["computing"] == false {
			return usage
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/app/storage", "", nil, cookies...)
	t.Fatalf("storage usage did not finish: %s", rec.Body.String())
	return nil
}

func TestM4StorageRegistryMatchesI18nAndPolicy(t *testing.T) {
	app := newAcceptanceTestApp(t)
	specs := storageRegistry(app.Cfg)
	if len(specs) != 19 {
		t.Fatalf("registry entries = %d, want 19", len(specs))
	}
	seen := map[string]bool{}
	forbidden := map[string]bool{
		"models": true, "cache.subtitle_gen": true, "plugins.patch": true,
		"plugins.local": true, "plugins.boot": true, "plugins.features": true,
		"plugins.safe_mode": true,
		"agent.workspace":   true, "agent.sessions": true, "agent.skills": true,
	}
	zh, en := i18n.Messages("zh-Hans"), i18n.Messages("en")
	for _, spec := range specs {
		if seen[spec.Key] {
			t.Fatalf("duplicate storage key %q", spec.Key)
		}
		seen[spec.Key] = true
		if forbidden[spec.Key] {
			t.Fatalf("removed storage key %q is registered", spec.Key)
		}
		switch spec.Group {
		case storageGroupData:
			if spec.Clearable || spec.Orphans != "" {
				t.Fatalf("%s: data directory must not be cleanable", spec.Key)
			}
		case storageGroupCache:
			if !spec.Clearable && spec.Orphans == "" {
				t.Fatalf("%s: cache directory needs a cleanup mode", spec.Key)
			}
			if spec.RebuildCost == storageCostNone {
				t.Fatalf("%s: cache directory needs a rebuild cost", spec.Key)
			}
		default:
			t.Fatalf("%s: unknown group %q", spec.Key, spec.Group)
		}
		for field, value := range map[string]string{
			"title": spec.Title, "summary": spec.Summary, "description": spec.Description,
		} {
			identity := ""
			for _, part := range strings.FieldsFunc(spec.Key, func(r rune) bool {
				return r == '.' || r == '_' || r == '-'
			}) {
				identity += strings.ToUpper(part[:1]) + part[1:]
			}
			messageKey := "settings.storage.directories." + strings.ToLower(identity[:1]) + identity[1:] + strings.ToUpper(field[:1]) + field[1:]
			if zh[messageKey] != value {
				t.Errorf("%s %s source default = %q, catalog = %q", spec.Key, field, value, zh[messageKey])
			}
			if en[messageKey] == "" {
				t.Errorf("%s %s missing English catalog entry", spec.Key, field)
			}
			for _, r := range en[messageKey] {
				if r >= 0x3400 && r <= 0x9fff {
					t.Errorf("%s %s English catalog contains CJK: %q", spec.Key, field, en[messageKey])
					break
				}
			}
			if got := storageDirectoryText("en", spec.Key, field, "fallback"); got != en[messageKey] {
				t.Errorf("%s %s en text = %q, want %q", spec.Key, field, got, en[messageKey])
			}
		}
	}
	if got := storageDirectoryText("en", "third.party", "title", "用户原始名称"); got != "用户原始名称" {
		t.Fatalf("unknown registration text = %q", got)
	}
}

func TestM4StorageUsageSnapshotAndUnregisteredE2E(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := app.Cfg.DataDir

	writeStorageFile(t, filepath.Join(app.Cfg.ImageCacheDir, "ab", "abc"), 100)
	writeStorageFile(t, filepath.Join(app.Cfg.ImageCacheDir, "ab", "abc.json"), 20)
	writeStorageFile(t, filepath.Join(root, "mystery", "junk.bin"), 7)
	writeStorageFile(t, filepath.Join(root, "cache", "unknown-cache", "x"), 5)

	// Auth surface: anonymous is 401, member is 403.
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/app/storage", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous storage status=%d body=%s", rec.Code, rec.Body.String())
	}
	member := memberCookies(t, app)
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/app/storage", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member storage status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/app/storage/cache.images/clean", `{"mode":"all"}`, nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member clean status=%d body=%s", rec.Code, rec.Body.String())
	}

	// The first read never blocks: it returns computing=true with no snapshot.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/app/storage", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("first storage status=%d body=%s", rec.Code, rec.Body.String())
	}
	first := dataMap(t, rec)
	if first["computing"] != true || first["usage"] != nil {
		t.Fatalf("first storage state = %v", first)
	}
	usage := pollStorageUsage(t, app, admin...)
	if usage["computed_at"].(float64) <= 0 || usage["disk_total"].(float64) <= 0 {
		t.Fatalf("usage timestamps/disk = %v", usage)
	}
	if usage["data_root"] != resolveStoragePath(root) {
		t.Fatalf("data_root = %v, want %v", usage["data_root"], resolveStoragePath(root))
	}
	images := storageDirByKey(t, usage, "cache.images")
	if images["bytes"] != float64(120) || images["entries"] != float64(1) || images["clearable"] != true ||
		images["orphan_aware"] != false || images["group"] != "cache" || images["rebuild_cost"] != "cheap" ||
		images["exists"] != true {
		t.Fatalf("cache.images = %v", images)
	}
	db := storageDirByKey(t, usage, "database")
	dbInfo, err := os.Stat(app.Cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	if db["exists"] != true || db["entries"] != float64(1) || db["bytes"].(float64) < float64(dbInfo.Size()) {
		t.Fatalf("database usage = %v (size=%d)", db, dbInfo.Size())
	}
	logs := storageDirByKey(t, usage, "logs")
	if logs["exists"] != true || logs["bytes"] != float64(0) {
		t.Fatalf("logs = %v", logs)
	}
	updates := storageDirByKey(t, usage, "updates")
	if updates["exists"] != false || updates["bytes"] != float64(0) || updates["entries"] != float64(0) {
		t.Fatalf("updates = %v", updates)
	}

	unregistered, ok := usage["unregistered"].([]any)
	if !ok || len(unregistered) != 2 {
		t.Fatalf("unregistered = %v", usage["unregistered"])
	}
	firstUnregistered := unregistered[0].(map[string]any)
	secondUnregistered := unregistered[1].(map[string]any)
	if filepath.Base(firstUnregistered["path"].(string)) != "unknown-cache" || firstUnregistered["bytes"] != float64(5) ||
		filepath.Base(secondUnregistered["path"].(string)) != "mystery" || secondUnregistered["bytes"] != float64(7) {
		t.Fatalf("unregistered = %v", unregistered)
	}

	var dataSum int64
	dirs, _ := usage["dirs"].([]any)
	for _, raw := range dirs {
		dir := raw.(map[string]any)
		if dir["group"] == "data" {
			dataSum += int64(dir["bytes"].(float64))
		}
	}
	if usage["cache_bytes"] != float64(120) {
		t.Fatalf("cache_bytes = %v", usage["cache_bytes"])
	}
	if usage["data_bytes"] != float64(dataSum+12) {
		t.Fatalf("data_bytes = %v, want %d", usage["data_bytes"], dataSum+12)
	}
	dirKeys := storageDirKeys(usage)
	if len(dirKeys) != 19 {
		t.Fatalf("usage dirs = %d, want 19: %v", len(dirKeys), dirKeys)
	}
	keys := strings.Join(dirKeys, ",")
	for _, removed := range []string{"models", "cache.subtitle_gen", "plugins.patch", "plugins.local", "plugins.boot", "plugins.features", "plugins.safe_mode", "agent.workspace", "agent.sessions", "agent.skills"} {
		if strings.Contains(keys, removed) {
			t.Fatalf("storage dirs contain removed key %q: %s", removed, keys)
		}
	}

	// No TTL: a plain read keeps the snapshot until refresh.
	writeStorageFile(t, filepath.Join(app.Cfg.ImageCacheDir, "new"), 99)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/storage", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cached storage status=%d body=%s", rec.Code, rec.Body.String())
	}
	cached := dataMap(t, rec)
	if cached["computing"] != false || dataMap(t, rec)["usage"].(map[string]any)["computed_at"] != usage["computed_at"] ||
		dataMap(t, rec)["usage"].(map[string]any)["cache_bytes"] != float64(120) {
		t.Fatalf("cached storage = %v", cached)
	}

	// Explicit refresh returns the old snapshot immediately and recomputes.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/storage?refresh=1", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh storage status=%d body=%s", rec.Code, rec.Body.String())
	}
	refreshing := dataMap(t, rec)
	if refreshing["computing"] != true || refreshing["usage"].(map[string]any)["cache_bytes"] != float64(120) {
		t.Fatalf("refresh state = %v", refreshing)
	}
	usage = pollStorageUsage(t, app, admin...)
	images = storageDirByKey(t, usage, "cache.images")
	if images["bytes"] != float64(219) || images["entries"] != float64(2) || usage["cache_bytes"] != float64(219) {
		t.Fatalf("refreshed images = %v cache_bytes=%v", images, usage["cache_bytes"])
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/app/storage?refresh=maybe", "", nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid refresh status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Localization follows the reader while the snapshot stays unchanged.
	enRec := doRequest(t, app, http.MethodGet, "/api/v1/app/storage", "", map[string]string{"Accept-Language": "en"}, admin...)
	if enRec.Code != http.StatusOK {
		t.Fatalf("en storage status=%d body=%s", enRec.Code, enRec.Body.String())
	}
	zhRec := doRequest(t, app, http.MethodGet, "/api/v1/app/storage", "", map[string]string{"Accept-Language": "zh-Hans"}, admin...)
	if zhRec.Code != http.StatusOK {
		t.Fatalf("zh storage status=%d body=%s", zhRec.Code, zhRec.Body.String())
	}
	enUsage, zhUsage := dataMap(t, enRec)["usage"].(map[string]any), dataMap(t, zhRec)["usage"].(map[string]any)
	if enUsage["computed_at"] != zhUsage["computed_at"] || enUsage["cache_bytes"] != zhUsage["cache_bytes"] {
		t.Fatalf("localized snapshot drifted: en=%v zh=%v", enUsage, zhUsage)
	}
	enDirs, zhDirs := enUsage["dirs"].([]any), zhUsage["dirs"].([]any)
	if len(enDirs) != len(zhDirs) {
		t.Fatalf("localized dir counts differ")
	}
	for idx := range enDirs {
		enDir, zhDir := enDirs[idx].(map[string]any), zhDirs[idx].(map[string]any)
		for _, field := range []string{"title", "summary", "description"} {
			if enDir[field] == zhDir[field] || enDir[field] == "" || zhDir[field] == "" {
				t.Fatalf("dir %v field %s en=%q zh=%q", enDir["key"], field, enDir[field], zhDir[field])
			}
		}
		if enDir["key"] != zhDir["key"] || enDir["bytes"] != zhDir["bytes"] || enDir["path"] != zhDir["path"] {
			t.Fatalf("dir %v non-text fields differ: en=%v zh=%v", enDir["key"], enDir, zhDir)
		}
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.ImageCacheDir, "new")); err != nil {
		t.Fatalf("usage read changed files: %v", err)
	}
}

func TestM4StorageSizeAndSidecarSemantics(t *testing.T) {
	root := t.TempDir()
	for _, key := range []string{
		"APP_NAME", "APP_ENV", "DATABASE_URL", "MASTER_KEY", "SECRET_KEY_FILE",
		"MEDIA_DIR", "METADATA_DIR", "LOG_DIR", "SESSION_COOKIE_SECURE",
		"PEOPLE_IMAGES_DIR", "MOVIECLAW_TRANSCODE_DIR", "MOVIECLAW_PLAYBACK_SUBS_CACHE_DIR",
		"MOVIECLAW_TRICKPLAY_CACHE_DIR", "MOVIECLAW_REELS_CACHE_DIR", "MOVIECLAW_REELS_CLIPS_DIR",
		"IMAGE_CACHE_DIR", "MOVIECLAW_OFFLINE_EXPORTS_DIR", "MOVIECLAW_PLAYBACK_CUES_CACHE_DIR",
		"MOVIECLAW_AUDIO_FINGERPRINT_DIR", "SITE_CONFIGS_DIR", "MOVIECLAW_UPDATES_DIR", "MOVIECLAW_WEB_PORT_FILE",
		"MOVIECLAW_WEB_DIR",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("MOVIECLAW_DATA_DIR", root)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	app := &App{Cfg: cfg}
	writeStorageFile(t, cfg.DatabasePath, 300)
	writeStorageFile(t, cfg.DatabasePath+"-wal", 50)
	writeStorageFile(t, cfg.DatabasePath+"-shm", 20)
	writeStorageFile(t, filepath.Join(cfg.ImageCacheDir, "ab", "abc"), 100)

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.bin")
	writeStorageFile(t, outsideFile, 1000)
	link := filepath.Join(cfg.ImageCacheDir, "link")
	if err := os.Symlink(outsideFile, link); err != nil {
		t.Fatal(err)
	}
	linkInfo, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}

	snap, err := app.computeStorageUsage()
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]storageDirUsage{}
	for _, d := range snap.Dirs {
		byKey[d.Key] = d
	}
	if got := byKey["database"].Bytes; got != 370 {
		t.Fatalf("database bytes=%d want 370", got)
	}
	if got := byKey["database"].Entries; got != 1 {
		t.Fatalf("database entries=%d want 1", got)
	}
	if got := byKey["cache.images"].Bytes; got != 100+linkInfo.Size() {
		t.Fatalf("cache.images bytes=%d want %d", got, 100+linkInfo.Size())
	}
	for _, u := range snap.Unregistered {
		if u.Path == cfg.DatabasePath+"-wal" || u.Path == cfg.DatabasePath+"-shm" {
			t.Fatalf("sqlite sidecar reported unregistered: %+v", u)
		}
	}
}

func TestM4StorageCleanModesBusyAndOrphansE2E(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	// Clean all removes direct children but keeps the directory.
	writeStorageFile(t, filepath.Join(app.Cfg.ImageCacheDir, "ab", "abc"), 100)
	writeStorageFile(t, filepath.Join(app.Cfg.ImageCacheDir, "jellyfin-scaled", "old.jpg"), 40)
	pollStorageUsage(t, app, admin...)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/app/storage/cache.images/clean", `{"mode":"all"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clean images status=%d body=%s", rec.Code, rec.Body.String())
	}
	clean := dataMap(t, rec)
	if clean["key"] != "cache.images" || clean["mode"] != "all" || clean["removed"] != float64(2) ||
		clean["freed_bytes"] != float64(140) || clean["skipped_busy"] != float64(0) {
		t.Fatalf("clean images = %v", clean)
	}
	if decodeJSON(t, rec)["message"] != i18n.T("zh-Hans", "settings.storage.cleaned", nil) {
		t.Fatalf("clean message = %v", decodeJSON(t, rec)["message"])
	}
	if info, err := os.Stat(app.Cfg.ImageCacheDir); err != nil || !info.IsDir() {
		t.Fatalf("image cache dir removed: %v", err)
	}
	if children, _ := os.ReadDir(app.Cfg.ImageCacheDir); len(children) != 0 {
		t.Fatalf("image cache not empty: %v", children)
	}
	// Clean marks the snapshot stale and recomputes in the background.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/storage", "", nil, admin...)
	state := dataMap(t, rec)
	if state["computing"] != true || state["usage"].(map[string]any)["cache_bytes"] != float64(140) {
		t.Fatalf("post-clean state = %v", state)
	}
	if usage := pollStorageUsage(t, app, admin...); usage["cache_bytes"] != float64(0) {
		t.Fatalf("post-clean cache_bytes = %v", usage["cache_bytes"])
	}

	// Busy active transcode session directories are skipped.
	writeStorageFile(t, filepath.Join(app.Cfg.TranscodeDir, "live-session", "seg0.ts"), 30)
	writeStorageFile(t, filepath.Join(app.Cfg.TranscodeDir, "dead-session", "seg0.ts"), 30)
	app.sessionMu.Lock()
	app.sessions["busy-test"] = &transcodeSession{ID: "busy-test", Dir: filepath.Join(app.Cfg.TranscodeDir, "live-session")}
	app.sessionMu.Unlock()
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/storage/transcodes/clean", `{"mode":"all"}`, nil, admin...)
	app.sessionMu.Lock()
	delete(app.sessions, "busy-test")
	app.sessionMu.Unlock()
	if rec.Code != http.StatusOK {
		t.Fatalf("clean transcodes status=%d body=%s", rec.Code, rec.Body.String())
	}
	clean = dataMap(t, rec)
	if clean["removed"] != float64(1) || clean["skipped_busy"] != float64(1) || clean["freed_bytes"] != float64(30) {
		t.Fatalf("clean transcodes = %v", clean)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.TranscodeDir, "live-session")); err != nil {
		t.Fatalf("busy session removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.TranscodeDir, "dead-session")); !os.IsNotExist(err) {
		t.Fatalf("dead session survived: %v", err)
	}

	// Orphans by LibraryFile respects busy staging and non-integer names.
	var existingFileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file ORDER BY id LIMIT 1`).Scan(&existingFileID); err != nil {
		t.Fatal(err)
	}
	existingName := strconv.FormatInt(existingFileID, 10)
	writeStorageFile(t, filepath.Join(app.Cfg.TrickplayCacheDir, existingName, "index.json"), 10)
	writeStorageFile(t, filepath.Join(app.Cfg.TrickplayCacheDir, "999999999", "index.json"), 10)
	writeStorageFile(t, filepath.Join(app.Cfg.TrickplayCacheDir, ".999999999.deadbeef.part", "sprite_0.jpg"), 10)
	writeStorageFile(t, filepath.Join(app.Cfg.TrickplayCacheDir, "notes.txt"), 10)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/storage/cache.trickplay/clean", `{"mode":"orphans"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clean trickplay status=%d body=%s", rec.Code, rec.Body.String())
	}
	clean = dataMap(t, rec)
	if clean["removed"] != float64(1) || clean["freed_bytes"] != float64(10) || clean["skipped_busy"] != float64(1) {
		t.Fatalf("clean trickplay = %v", clean)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.TrickplayCacheDir, existingName)); err != nil {
		t.Fatalf("existing file entry removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.TrickplayCacheDir, "999999999")); !os.IsNotExist(err) {
		t.Fatalf("orphan trickplay entry survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.TrickplayCacheDir, ".999999999.deadbeef.part")); err != nil {
		t.Fatalf("staging dir removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.TrickplayCacheDir, "notes.txt")); err != nil {
		t.Fatalf("non-integer entry removed: %v", err)
	}

	// Orphans by MediaItem.
	var mediaItemID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM media_item ORDER BY id LIMIT 1`).Scan(&mediaItemID); err != nil {
		t.Fatal(err)
	}
	itemName := strconv.FormatInt(mediaItemID, 10)
	imagesDir := filepath.Join(app.Cfg.MetadataDir, "images")
	writeStorageFile(t, filepath.Join(imagesDir, itemName, "poster.jpg"), 10)
	writeStorageFile(t, filepath.Join(imagesDir, "999999999", "old.jpg"), 10)
	writeStorageFile(t, filepath.Join(imagesDir, "notint", "keep.jpg"), 10)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/storage/metadata.images/clean", `{"mode":"orphans"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clean metadata.images status=%d body=%s", rec.Code, rec.Body.String())
	}
	clean = dataMap(t, rec)
	if clean["removed"] != float64(1) || clean["freed_bytes"] != float64(10) {
		t.Fatalf("clean metadata.images = %v", clean)
	}
	if _, err := os.Stat(filepath.Join(imagesDir, itemName)); err != nil {
		t.Fatalf("existing media item dir removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(imagesDir, "999999999")); !os.IsNotExist(err) {
		t.Fatalf("orphan media item dir survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(imagesDir, "notint")); err != nil {
		t.Fatalf("non-integer media item dir removed: %v", err)
	}

	// Orphans by profile tier: global "original" plus a library override keeps
	// both original and h632; w185 is unused.
	if _, err := app.DB.SQL.Exec(`UPDATE library SET scrape_overrides = '{"profile_size":"h632"}' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	peopleDir := app.Cfg.PeopleImagesDir
	writeStorageFile(t, filepath.Join(peopleDir, "original", "a.jpg"), 10)
	writeStorageFile(t, filepath.Join(peopleDir, "h632", "a.jpg"), 10)
	writeStorageFile(t, filepath.Join(peopleDir, "w185", "a.jpg"), 10)
	writeStorageFile(t, filepath.Join(peopleDir, "notes.txt"), 10)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/storage/metadata.people/clean", `{"mode":"orphans"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clean metadata.people status=%d body=%s", rec.Code, rec.Body.String())
	}
	clean = dataMap(t, rec)
	if clean["removed"] != float64(1) || clean["freed_bytes"] != float64(10) {
		t.Fatalf("clean metadata.people = %v", clean)
	}
	for _, keep := range []string{"original", "h632", "notes.txt"} {
		if _, err := os.Stat(filepath.Join(peopleDir, keep)); err != nil {
			t.Fatalf("people %s removed: %v", keep, err)
		}
	}
	if _, err := os.Stat(filepath.Join(peopleDir, "w185")); !os.IsNotExist(err) {
		t.Fatalf("unused profile tier survived: %v", err)
	}

	// Fonts with a staging child are busy for clean all.
	writeStorageFile(t, filepath.Join(app.Cfg.PlaybackSubsCacheDir, "fonts", "1.part"), 10)
	writeStorageFile(t, filepath.Join(app.Cfg.PlaybackSubsCacheDir, "1.srt"), 10)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/storage/cache.playback_subs/clean", `{"mode":"all"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clean playback_subs status=%d body=%s", rec.Code, rec.Body.String())
	}
	clean = dataMap(t, rec)
	if clean["removed"] != float64(1) || clean["skipped_busy"] != float64(1) || clean["freed_bytes"] != float64(10) {
		t.Fatalf("clean playback_subs = %v", clean)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.PlaybackSubsCacheDir, "fonts")); err != nil {
		t.Fatalf("busy fonts removed: %v", err)
	}

	// Forbidden modes, unknown keys and localization of refusal messages.
	uploadsFile := filepath.Join(app.Cfg.MediaDir, "avatar.jpg")
	writeStorageFile(t, uploadsFile, 10)
	cases := []struct {
		key, mode, locale string
		status            int
		code, msgKey      string
		contains          string
	}{
		{"uploads", "all", "en", http.StatusBadRequest, "BAD_REQUEST", "errors.storage.clearForbidden", "Uploaded files"},
		{"uploads", "all", "zh-Hans", http.StatusBadRequest, "BAD_REQUEST", "errors.storage.clearForbidden", "上传文件"},
		{"metadata.images", "all", "en", http.StatusBadRequest, "BAD_REQUEST", "errors.storage.clearForbidden", "Scraped image assets"},
		{"cache.images", "orphans", "en", http.StatusBadRequest, "BAD_REQUEST", "errors.storage.orphanCleanupUnsupported", "Image cache"},
		{"cache.images", "orphans", "zh-Hans", http.StatusBadRequest, "BAD_REQUEST", "errors.storage.orphanCleanupUnsupported", "图片缓存"},
		{"nope", "all", "en", http.StatusNotFound, "RESOURCE_NOT_FOUND", "errors.storage.directoryUnknown", "nope"},
		{"models", "all", "en", http.StatusNotFound, "RESOURCE_NOT_FOUND", "errors.storage.directoryUnknown", "models"},
	}
	for _, tc := range cases {
		rec := doRequest(t, app, http.MethodPost, "/api/v1/app/storage/"+tc.key+"/clean",
			`{"mode":"`+tc.mode+`"}`, map[string]string{"Accept-Language": tc.locale}, admin...)
		if rec.Code != tc.status {
			t.Fatalf("%s/%s (%s) status=%d body=%s", tc.key, tc.mode, tc.locale, rec.Code, rec.Body.String())
		}
		code, msg, key := errorFields(t, rec)
		if code != tc.code || key != tc.msgKey || !strings.Contains(msg, tc.contains) {
			t.Fatalf("%s/%s (%s) code=%q key=%q msg=%q", tc.key, tc.mode, tc.locale, code, key, msg)
		}
	}
	if _, err := os.Stat(uploadsFile); err != nil {
		t.Fatalf("refused clean changed uploads: %v", err)
	}
	// Body validation runs before the key lookup, matching FastAPI.
	for _, body := range []string{`{}`, `{"mode":"bogus"}`, `not-json`} {
		rec := doRequest(t, app, http.MethodPost, "/api/v1/app/storage/nope/clean", body, nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid body %q status=%d body=%s", body, rec.Code, rec.Body.String())
		}
		if body == `{"mode":"bogus"}` {
			if code, _, _ := errorFields(t, rec); code != "VALIDATION_ERROR" {
				t.Fatalf("invalid mode code=%q", code)
			}
		}
	}
}

func TestM4StorageCleanLeavesRemovedPathsAlone(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := app.Cfg.DataDir
	removedFiles := []string{
		filepath.Join(root, "models", "ner", "current", "model.bin"),
		filepath.Join(root, "cache", "subtitle_gen", "1", "checkpoint.json"),
		filepath.Join(root, "plugins", "local", "main.py"),
		filepath.Join(root, "plugins.yaml"),
		filepath.Join(root, "plugins-boot.json"),
		filepath.Join(root, "plugins-features.json"),
		filepath.Join(root, "SAFE_MODE"),
	}
	for _, path := range removedFiles {
		writeStorageFile(t, path, 11)
	}
	usage := pollStorageUsage(t, app, admin...)
	keys := strings.Join(storageDirKeys(usage), ",")
	for _, removed := range []string{"models", "cache.subtitle_gen", "plugins.patch", "plugins.local", "plugins.boot", "plugins.features", "plugins.safe_mode", "agent.workspace", "agent.sessions", "agent.skills"} {
		if strings.Contains(keys, removed) {
			t.Fatalf("storage dirs contain removed key %q: %s", removed, keys)
		}
	}
	if unregistered, _ := usage["unregistered"].([]any); len(unregistered) != 0 {
		t.Fatalf("removed paths reported as unregistered: %v", unregistered)
	}
	// Cleaning a registered sibling cache must not touch removed paths.
	writeStorageFile(t, filepath.Join(app.Cfg.ImageCacheDir, "old"), 5)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/app/storage/cache.images/clean", `{"mode":"all"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clean images status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, path := range removedFiles {
		if info, err := os.Stat(path); err != nil || info.Size() != 11 {
			t.Fatalf("removed-feature path %s changed: info=%v err=%v", path, info, err)
		}
	}
}

func TestM4StorageFailureKeepsSnapshotAndLocalizesError(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	writeStorageFile(t, filepath.Join(app.Cfg.ImageCacheDir, "user-image"), 37)
	original := pollStorageUsage(t, app, admin...)
	if original["cache_bytes"] != float64(37) {
		t.Fatalf("original cache_bytes=%v", original["cache_bytes"])
	}

	previous := storageComputeUsage
	storageComputeUsage = func(*App) (*storageSnapshot, error) {
		return nil, errors.New("raw disk error 原始原因")
	}
	defer func() { storageComputeUsage = previous }()

	rec := doRequest(t, app, http.MethodGet, "/api/v1/app/storage?refresh=1", "", map[string]string{"Accept-Language": "en"}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
	started := dataMap(t, rec)
	if started["computing"] != true || started["error"] != nil {
		t.Fatalf("refresh start state=%v", started)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec = doRequest(t, app, http.MethodGet, "/api/v1/app/storage", "", map[string]string{"Accept-Language": "en"}, admin...)
		state := dataMap(t, rec)
		if state["computing"] == false {
			if state["error"] == nil {
				t.Fatalf("missing error after failure: %v", state)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("failed compute did not settle: %v", state)
		}
		time.Sleep(20 * time.Millisecond)
	}

	var errorTexts []string
	for _, locale := range []string{"en", "zh-Hans", "en"} {
		rec = doRequest(t, app, http.MethodGet, "/api/v1/app/storage", "", map[string]string{"Accept-Language": locale}, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("error read status=%d body=%s", rec.Code, rec.Body.String())
		}
		state := dataMap(t, rec)
		if state["computing"] != false || state["error"] == nil {
			t.Fatalf("error state (%s)=%v", locale, state)
		}
		usage := state["usage"].(map[string]any)
		if usage["computed_at"] != original["computed_at"] || usage["cache_bytes"] != original["cache_bytes"] {
			t.Fatalf("snapshot changed after failed compute (%s): %v", locale, usage)
		}
		msg := state["error"].(string)
		if !strings.Contains(msg, "raw disk error 原始原因") {
			t.Fatalf("error message lost raw cause (%s): %q", locale, msg)
		}
		errorTexts = append(errorTexts, msg)
	}
	if errorTexts[0] != errorTexts[2] || errorTexts[0] == errorTexts[1] {
		t.Fatalf("localized errors = %q", errorTexts)
	}
	if errorTexts[1] != "统计数据目录占用失败：raw disk error 原始原因" {
		t.Fatalf("zh error = %q", errorTexts[1])
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.ImageCacheDir, "user-image")); err != nil {
		t.Fatalf("failed compute changed files: %v", err)
	}

	// A successful explicit refresh clears the error and replaces the snapshot.
	storageComputeUsage = previous
	writeStorageFile(t, filepath.Join(app.Cfg.ImageCacheDir, "second"), 50)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/storage?refresh=1", "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["error"] != nil {
		t.Fatalf("recovery refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
	usage := pollStorageUsage(t, app, admin...)
	if usage["cache_bytes"] != float64(87) {
		t.Fatalf("recovered cache_bytes=%v", usage["cache_bytes"])
	}
}

func TestM4LibraryScanEnqueuesChapterJob(t *testing.T) {
	installFakeChapterTools(t)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()
	writeMediaFile(t, root, "movie.mkv", []byte("video-bytes"))

	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"Chapter Hook","kind":"video","source":"local","root_paths":["`+root+`"],"extract_chapter_images":true}`,
		nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && app.Library.ActiveScanJobID(context.Background(), libID) != "" {
		time.Sleep(20 * time.Millisecond)
	}
	var chapterJobID, inputRaw, dedupe, origin, status string
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		err := app.DB.SQL.QueryRow(`
SELECT id, COALESCE(input_data, ''), COALESCE(dedupe_key, ''), COALESCE(origin, ''), status
FROM job WHERE job_type = 'library.chapter_images' ORDER BY created_at DESC, id DESC LIMIT 1`).
			Scan(&chapterJobID, &inputRaw, &dedupe, &origin, &status)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if chapterJobID == "" {
		t.Fatal("scan did not enqueue library.chapter_images job")
	}
	if !strings.Contains(inputRaw, `"force":false`) || !strings.Contains(inputRaw, `"library_id":`+strconv.FormatInt(libID, 10)) {
		t.Fatalf("chapter job input=%s", inputRaw)
	}
	if dedupe != "library.chapter_images:"+strconv.FormatInt(libID, 10) || origin != "system" {
		t.Fatalf("chapter job dedupe=%q origin=%q", dedupe, origin)
	}
	var resType, resID, relation string
	if err := app.DB.SQL.QueryRow(`
SELECT resource_type, resource_id, relation FROM job_resource WHERE job_id = ?`, chapterJobID).
		Scan(&resType, &resID, &relation); err != nil {
		t.Fatal(err)
	}
	if resType != "library" || resID != strconv.FormatInt(libID, 10) || relation != "context" {
		t.Fatalf("chapter job resource = %s:%s/%s", resType, resID, relation)
	}
	if j := waitJobDone(t, app, chapterJobID); j.Status != jobs.Succeeded {
		t.Fatalf("chapter job status=%s error=%v", j.Status, j.Error)
	}
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? ORDER BY id LIMIT 1`, libID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	_, images := waitForChapterImages(t, app, fileID)
	if !strings.Contains(images, "chapters/") {
		t.Fatalf("chapter_images=%s", images)
	}

	// Disabled switch and non-playable photo libraries do not enqueue the job.
	disabledRoot := t.TempDir()
	writeMediaFile(t, disabledRoot, "disabled.mkv", []byte("video-bytes"))
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"Chapter Hook Off","kind":"video","source":"local","root_paths":["`+disabledRoot+`"],"extract_chapter_images":false}`,
		nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create disabled library status=%d body=%s", rec.Code, rec.Body.String())
	}
	disabledID := int64(dataMap(t, rec)["id"].(float64))

	photoRoot := t.TempDir()
	writeMediaFile(t, photoRoot, "photo.jpg", []byte("image-bytes"))
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"Chapter Hook Photo","kind":"photo","source":"local","root_paths":["`+photoRoot+`"],"extract_chapter_images":true}`,
		nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create photo library status=%d body=%s", rec.Code, rec.Body.String())
	}
	photoID := int64(dataMap(t, rec)["id"].(float64))

	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && (app.Library.ActiveScanJobID(context.Background(), disabledID) != "" ||
		app.Library.ActiveScanJobID(context.Background(), photoID) != "") {
		time.Sleep(20 * time.Millisecond)
	}
	for _, id := range []int64{disabledID, photoID} {
		var count int
		if err := app.DB.SQL.QueryRow(`
SELECT COUNT(*) FROM job j JOIN job_resource r ON r.job_id = j.id
WHERE j.job_type = 'library.chapter_images' AND r.resource_type = 'library' AND r.resource_id = ?`,
			strconv.FormatInt(id, 10)).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("library %d unexpectedly enqueued %d chapter jobs", id, count)
		}
	}
}
