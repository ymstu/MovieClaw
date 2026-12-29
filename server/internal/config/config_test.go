package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExternalBaseURLSeamsAreConfigurable(t *testing.T) {
	for _, key := range []string{
		"APP_NAME", "APP_ENV", "DATABASE_URL", "MASTER_KEY", "SECRET_KEY_FILE",
		"MEDIA_DIR", "METADATA_DIR", "LOG_DIR", "SESSION_COOKIE_SECURE",
		"TMDB_API_BASE_URL", "TMDB_IMAGE_BASE_URL", "DOUBAN_API_BASE_URL",
		"UPDATE_API_BASE_URL", "UPDATE_DOWNLOAD_MIRROR", "UPDATE_MANIFEST_PUBKEY", "UPDATE_REPO",
		"SCHEDULER_ENABLED",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("AMBY_DATA_DIR", t.TempDir())
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SchedulerEnabled {
		t.Fatalf("scheduler should default enabled")
	}
	if cfg.TMDBAPIBaseURL != "https://api.themoviedb.org/3" ||
		cfg.TMDBImageBaseURL != "https://image.tmdb.org/t/p" ||
		cfg.DoubanAPIBaseURL != "https://m.douban.com/rexxar/api/v2" ||
		cfg.UpdateAPIBaseURL != "https://api.github.com" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	// Fake upstream endpoints can be injected entirely through the environment.
	t.Setenv("TMDB_API_BASE_URL", "http://127.0.0.1:19001/3")
	t.Setenv("TMDB_IMAGE_BASE_URL", "http://127.0.0.1:19001/t/p")
	t.Setenv("DOUBAN_API_BASE_URL", "http://127.0.0.1:19001/douban")
	t.Setenv("UPDATE_API_BASE_URL", "http://127.0.0.1:19001/github")
	t.Setenv("UPDATE_DOWNLOAD_MIRROR", "http://127.0.0.1:19001/mirror/")
	t.Setenv("UPDATE_MANIFEST_PUBKEY", "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg=")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TMDBAPIBaseURL != "http://127.0.0.1:19001/3" ||
		cfg.TMDBImageBaseURL != "http://127.0.0.1:19001/t/p" ||
		cfg.DoubanAPIBaseURL != "http://127.0.0.1:19001/douban" ||
		cfg.UpdateAPIBaseURL != "http://127.0.0.1:19001/github" ||
		cfg.UpdateDownloadMirror != "http://127.0.0.1:19001/mirror/" ||
		cfg.UpdateManifestPubKey != "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg=" {
		t.Fatalf("env overrides not applied: %+v", cfg)
	}
}

func TestSchedulerEnabledEnv(t *testing.T) {
	t.Setenv("AMBY_DATA_DIR", t.TempDir())
	t.Setenv("SCHEDULER_ENABLED", "false")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SchedulerEnabled {
		t.Fatalf("SCHEDULER_ENABLED=false not honored")
	}
	t.Setenv("SCHEDULER_ENABLED", "true")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SchedulerEnabled {
		t.Fatalf("SCHEDULER_ENABLED=true not honored")
	}
}

func TestLegacyDatabaseFileIsReusedOnUpgrade(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	dir := t.TempDir()
	t.Setenv("AMBY_DATA_DIR", dir)
	legacy := filepath.Join(dir, "movieclaw.db")
	if err := os.WriteFile(legacy, []byte("legacy"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabasePath != legacy {
		t.Fatalf("DatabasePath = %q, want legacy %q", cfg.DatabasePath, legacy)
	}

	current := filepath.Join(dir, "amby.db")
	if err := os.WriteFile(current, []byte("current"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabasePath != current {
		t.Fatalf("DatabasePath = %q, want current %q", cfg.DatabasePath, current)
	}
}

func TestPprofAddrDefaultsOffAndReadsEnv(t *testing.T) {
	t.Setenv("AMBY_DATA_DIR", t.TempDir())
	t.Setenv("AMBY_PPROF_ADDR", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PprofAddr != "" {
		t.Fatalf("pprof should default off, got %q", cfg.PprofAddr)
	}
	t.Setenv("AMBY_PPROF_ADDR", "127.0.0.1:6060")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PprofAddr != "127.0.0.1:6060" {
		t.Fatalf("AMBY_PPROF_ADDR not honored: %q", cfg.PprofAddr)
	}
}
