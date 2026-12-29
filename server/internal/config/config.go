// Package config loads runtime configuration from the environment and prepares
// the data/ directory layout compatible with the Python server.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config is the M0 runtime configuration.
type Config struct {
	AppName              string
	AppEnv               string
	Host                 string
	Port                 int
	DataDir              string
	DatabaseURL          string
	DatabasePath         string
	DBCacheMB            int
	MasterKey            string
	HasMasterKey         bool
	SecretKeyFile        string
	MediaDir             string
	MetadataDir          string
	PeopleImagesDir      string
	LogDir               string
	SessionCookieSecure  bool
	SchedulerEnabled     bool
	APIV1Prefix          string
	TranscodeDir         string
	PlaybackSubsCacheDir string
	TrickplayCacheDir    string
	ReelsCacheDir        string
	ReelsClipsDir        string
	ImageCacheDir        string
	ImageCacheMaxMB      int
	OfflineExportsDir    string
	PlaybackCuesCacheDir string
	AudioFingerprintDir  string
	SiteConfigsDir       string
	UpdatesDir           string
	WebPortFile          string
	WasmDir              string
	// PprofAddr enables the Go pprof HTTP listener when non-empty. Empty (the
	// default) keeps profiling endpoints off.
	PprofAddr string

	// External base URLs are configurable so tests and self-hosted deployments
	// can point at fake or reverse-proxied upstreams (AMB-008).
	TMDBAPIBaseURL       string
	TMDBImageBaseURL     string
	DoubanAPIBaseURL     string
	UpdateAPIBaseURL     string
	UpdateDownloadMirror string
	UpdateManifestPubKey string
	UpdateRepo           string

	// 115 protocol endpoints (overridable for local mock servers in tests).
	Pan115WebAPIBase string
	Pan115ProAPIBase string
	Pan115MyAPIBase  string

	// Quark protocol endpoints (overridable for local mock servers in tests).
	PanQuarkPanBase   string
	PanQuarkDriveBase string
	PanQuarkUOPBase   string
}

// Load reads configuration from environment variables.
func Load() (Config, error) {
	cfg := Config{
		AppName:              envOr("APP_NAME", "amby"),
		AppEnv:               envOr("APP_ENV", "production"),
		Host:                 envOr("APP_HOST", "0.0.0.0"),
		DataDir:              envOr("AMBY_DATA_DIR", "./data"),
		APIV1Prefix:          "/api/v1",
		MasterKey:            os.Getenv("MASTER_KEY"),
		SessionCookieSecure:  parseBool(os.Getenv("SESSION_COOKIE_SECURE")),
		SchedulerEnabled:     envBool("SCHEDULER_ENABLED", true),
		TMDBAPIBaseURL:       envOr("TMDB_API_BASE_URL", "https://api.themoviedb.org/3"),
		TMDBImageBaseURL:     envOr("TMDB_IMAGE_BASE_URL", "https://image.tmdb.org/t/p"),
		DoubanAPIBaseURL:     envOr("DOUBAN_API_BASE_URL", "https://m.douban.com/rexxar/api/v2"),
		UpdateAPIBaseURL:     envOr("UPDATE_API_BASE_URL", "https://api.github.com"),
		UpdateDownloadMirror: envOr("UPDATE_DOWNLOAD_MIRROR", ""),
		UpdateManifestPubKey: envOr("UPDATE_MANIFEST_PUBKEY", ""),
		UpdateRepo:           envOr("UPDATE_REPO", "ymstu/MovieClaw"),
		Pan115WebAPIBase:     os.Getenv("PAN115_WEBAPI_BASE"),
		Pan115ProAPIBase:     os.Getenv("PAN115_PROAPI_BASE"),
		Pan115MyAPIBase:      os.Getenv("PAN115_MY_API_BASE"),
		PanQuarkPanBase:      os.Getenv("PANQUARK_PAN_BASE"),
		PanQuarkDriveBase:    os.Getenv("PANQUARK_DRIVE_BASE"),
		PanQuarkUOPBase:      os.Getenv("PANQUARK_UOP_BASE"),
		PprofAddr:            envOr("AMBY_PPROF_ADDR", ""),
	}
	cfg.HasMasterKey = cfg.MasterKey != ""

	port, err := parseIntDefault("APP_PORT", 8000)
	if err != nil {
		return Config{}, err
	}
	cfg.Port = port

	cacheMB, err := parseIntDefault("AMBY_DB_CACHE_MB", 32)
	if err != nil {
		return Config{}, err
	}
	if cacheMB < 0 {
		return Config{}, fmt.Errorf("AMBY_DB_CACHE_MB must be >= 0")
	}
	cfg.DBCacheMB = cacheMB

	cfg.LogDir = envOr("LOG_DIR", filepath.Join(cfg.DataDir, "logs"))
	cfg.MediaDir = envOr("MEDIA_DIR", filepath.Join(cfg.DataDir, "uploads"))
	cfg.MetadataDir = envOr("METADATA_DIR", filepath.Join(cfg.DataDir, "metadata"))
	cfg.PeopleImagesDir = envOr("PEOPLE_IMAGES_DIR", filepath.Join(cfg.MetadataDir, "people"))
	cfg.SecretKeyFile = envOr("SECRET_KEY_FILE", filepath.Join(cfg.DataDir, ".secret_key"))
	cfg.TranscodeDir = envOr("AMBY_TRANSCODE_DIR", filepath.Join(cfg.DataDir, "transcodes"))
	cfg.PlaybackSubsCacheDir = envOr("AMBY_PLAYBACK_SUBS_CACHE_DIR", filepath.Join(cfg.DataDir, "cache", "playback-subs"))
	cfg.TrickplayCacheDir = envOr("AMBY_TRICKPLAY_CACHE_DIR", filepath.Join(cfg.DataDir, "cache", "playback-trickplay"))
	cfg.ReelsCacheDir = envOr("AMBY_REELS_CACHE_DIR", filepath.Join(cfg.DataDir, "cache", "reels"))
	cfg.ReelsClipsDir = envOr("AMBY_REELS_CLIPS_DIR", filepath.Join(cfg.DataDir, "cache", "reels-clips"))
	cfg.ImageCacheDir = envOr("IMAGE_CACHE_DIR", filepath.Join(cfg.DataDir, "cache", "images"))
	imageCacheMaxMB, err := parseIntDefault("IMAGE_CACHE_MAX_MB", 2048)
	if err != nil {
		return Config{}, err
	}
	if imageCacheMaxMB < 1 {
		return Config{}, fmt.Errorf("IMAGE_CACHE_MAX_MB must be >= 1")
	}
	cfg.ImageCacheMaxMB = imageCacheMaxMB
	cfg.OfflineExportsDir = envOr("AMBY_OFFLINE_EXPORTS_DIR", filepath.Join(cfg.DataDir, "cache", "offline-exports"))
	cfg.PlaybackCuesCacheDir = envOr("AMBY_PLAYBACK_CUES_CACHE_DIR", filepath.Join(cfg.DataDir, "cache", "playback_cues"))
	cfg.AudioFingerprintDir = envOr("AMBY_AUDIO_FINGERPRINT_DIR", filepath.Join(cfg.DataDir, "cache", "audio-fingerprints"))
	cfg.SiteConfigsDir = envOr("SITE_CONFIGS_DIR", filepath.Join(cfg.DataDir, "site-configs"))
	cfg.UpdatesDir = envOr("AMBY_UPDATES_DIR", filepath.Join(cfg.DataDir, "updates"))
	cfg.WebPortFile = envOr("AMBY_WEB_PORT_FILE", filepath.Join(cfg.DataDir, "config", "web-port"))
	cfg.WasmDir = envOr("AMBY_WASM_PLUGINS_DIR", filepath.Join(cfg.DataDir, "wasm-plugins"))

	if raw := os.Getenv("DATABASE_URL"); raw != "" {
		cfg.DatabaseURL = raw
	} else {
		dbPath := filepath.Join(cfg.DataDir, "amby.db")
		if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
			// Keep existing data when an installation upgrades from a build
			// that stored the database as movieclaw.db.
			legacyPath := filepath.Join(cfg.DataDir, "movieclaw.db")
			if _, legacyErr := os.Stat(legacyPath); legacyErr == nil {
				dbPath = legacyPath
			}
		}
		cfg.DatabaseURL = "sqlite+aiosqlite:///" + dbPath
	}
	path, err := SQLitePath(cfg.DatabaseURL, cfg.DataDir)
	if err != nil {
		return Config{}, err
	}
	cfg.DatabasePath = path
	return cfg, nil
}

// SQLitePath extracts the filesystem path from a SQLite DATABASE_URL. Unknown
// schemes are rejected; non-SQLite databases are outside M0.
func SQLitePath(raw, dataDir string) (string, error) {
	for _, prefix := range []string{"sqlite+aiosqlite:///", "sqlite:///"} {
		if strings.HasPrefix(raw, prefix) {
			path := strings.TrimPrefix(raw, prefix)
			if path == "" {
				return "", fmt.Errorf("empty sqlite database path")
			}
			return path, nil
		}
	}
	if strings.HasPrefix(raw, "sqlite:") {
		return "", fmt.Errorf("unsupported sqlite database url %q", raw)
	}
	if strings.Contains(raw, "://") {
		return "", fmt.Errorf("only SQLite is supported in M0: %q", raw)
	}
	if raw != "" {
		return raw, nil
	}
	return filepath.Join(dataDir, "amby.db"), nil
}

// EnsureDataLayout creates the data/ directories used by M0.
func (c Config) EnsureDataLayout() error {
	dirs := []string{
		c.DataDir,
		c.LogDir,
		c.MediaDir,
		c.MetadataDir,
		filepath.Join(c.DataDir, "cache", "images"),
		filepath.Dir(c.SecretKeyFile),
	}
	if dir := filepath.Dir(c.DatabasePath); dir != "" && dir != "." {
		dirs = append(dirs, dir)
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create data directory %s: %w", dir, err)
		}
	}
	return nil
}

func envOr(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok && value != "" {
		return value
	}
	return fallback
}

func parseIntDefault(key string, fallback int) (int, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%s: invalid integer: %w", key, err)
	}
	return value, nil
}

func envBool(key string, fallback bool) bool {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback
	}
	return parseBool(raw)
}

func parseBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
