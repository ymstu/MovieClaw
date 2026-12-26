package contracts

// RemovedRoute is an API endpoint that existed in v0.54.0 but is intentionally
// not implemented by the Go rewrite. The router must return a normal 404 for it.
type RemovedRoute struct {
	Method      string
	Path        string
	OperationID string
}

// RemovedRoutes is the frozen list of endpoints removed with NER seed parsing,
// local ASR subtitle generation, PP-OCR screen-text recognition and the legacy
// Python/.mcplugin ecosystem. See docs/rewrite-go/contract-delta.md.
var RemovedRoutes = []RemovedRoute{
	{"GET", "/api/v1/app/plugins", "app.plugins.list"},
	{"GET", "/api/v1/app/plugins/callbacks", "app.plugins.callbacks.list"},
	{"DELETE", "/api/v1/app/plugins/callbacks/{key_id}", "app.plugins.callbacks.revoke"},
	{"POST", "/api/v1/app/plugins/callbacks/{key_id}/rotate", "app.plugins.callbacks.rotate"},
	{"POST", "/api/v1/app/plugins/dead-letters/{letter_id}/dismiss", "app.plugins.dead-letters.dismiss"},
	{"POST", "/api/v1/app/plugins/dead-letters/{letter_id}/replay", "app.plugins.dead-letters.replay"},
	{"GET", "/api/v1/app/plugins/market", "app.plugins.market.list"},
	{"POST", "/api/v1/app/plugins/market/refresh", "app.plugins.market.refresh"},
	{"GET", "/api/v1/app/plugins/market/{plugin_id}", "app.plugins.market.show"},
	{"GET", "/api/v1/app/plugins/market/{plugin_id}/icon", "app.plugins.market.icon"},
	{"POST", "/api/v1/app/plugins/market/{plugin_id}/install", "app.plugins.market.install"},
	{"GET", "/api/v1/app/plugins/market/{plugin_id}/screenshots/{index}", "app.plugins.market.screenshot"},
	{"GET", "/api/v1/app/plugins/packages", "app.plugins.packages.list"},
	{"POST", "/api/v1/app/plugins/packages", "app.plugins.packages.upload"},
	{"DELETE", "/api/v1/app/plugins/packages/{entry_id}", "app.plugins.packages.uninstall"},
	{"POST", "/api/v1/app/plugins/packages/{entry_id}/approve", "app.plugins.packages.approve"},
	{"POST", "/api/v1/app/plugins/packages/{entry_id}/dependencies/retry", "app.plugins.packages.retry-dependencies"},
	{"DELETE", "/api/v1/app/plugins/packages/{entry_id}/pending", "app.plugins.packages.discard"},
	{"POST", "/api/v1/app/plugins/packages/{entry_id}/rollback", "app.plugins.packages.rollback"},
	{"GET", "/api/v1/app/plugins/pages", "app.plugins.pages.list"},
	{"POST", "/api/v1/app/plugins/safe-mode/exit", "app.plugins.safe-mode.exit"},
	{"GET", "/api/v1/app/plugins/{entry_id}", "app.plugins.show"},
	{"DELETE", "/api/v1/app/plugins/{entry_id}/bundled", "app.plugins.bundled.uninstall"},
	{"POST", "/api/v1/app/plugins/{entry_id}/bundled/restore", "app.plugins.bundled.restore"},
	{"PUT", "/api/v1/app/plugins/{entry_id}/enabled", "app.plugins.switch"},
	{"GET", "/api/v1/app/plugins/{entry_id}/settings", "app.plugins.settings.show"},
	{"PUT", "/api/v1/app/plugins/{entry_id}/settings", "app.plugins.settings.update"},
	{"DELETE", "/api/v1/app/plugins/{entry_id}/web", "app.plugins.web.revoke"},
	{"PUT", "/api/v1/app/plugins/{entry_id}/web", "app.plugins.web.update"},
	{"POST", "/api/v1/app/update/model/apply", "app.update.model-apply"},
	{"POST", "/api/v1/app/update/model/check", "app.update.model-check"},
	{"GET", "/api/v1/libraries/files/{file_id}/subtitles/generation-preview", "library.subtitles.preview-generation"},
	{"POST", "/api/v1/libraries/files/{file_id}/subtitles/generations", "library.subtitles.generate"},
	{"GET", "/api/v1/plugins/{entry_id}/web", "ui.apps.root"},
	{"GET", "/api/v1/plugins/{entry_id}/web/{path}", "ui.apps.file"},
	{"GET", "/api/v1/ui/apps", "ui.apps.list"},
	{"POST", "/api/v1/ui/apps/{entry_id}/errors", "ui.apps.errors.report"},
	// PT tracker features removed in favor of built-in public BT sites.
	{"POST", "/api/v1/sites", "site.add"},
	{"PUT", "/api/v1/sites/{site_id}", "site.update"},
	{"DELETE", "/api/v1/sites/{site_id}", "site.delete"},
	{"PATCH", "/api/v1/sites/{site_id}/protection", "site.protection.set"},
	{"POST", "/api/v1/sites/{site_id}/proxy", "site.proxy.request"},
	{"PATCH", "/api/v1/sites/{site_id}/ratio-boost", "site.ratio-boost.set"},
	{"PATCH", "/api/v1/sites/{site_id}/ratio-boost/pause", "site.ratio-boost.pause"},
	{"GET", "/api/v1/sites/sync-stats", "site.stats"},
	{"GET", "/api/v1/sites/boost-pool", "site.boost-pool.show"},
	{"POST", "/api/v1/sites/boost-pool/cleanup", "site.boost-pool.cleanup"},
	{"GET", "/api/v1/sites/boost-stats", "site.boost-stats"},
	{"GET", "/api/v1/extension/ping", "extension.ping"},
	{"GET", "/api/v1/extension/sites", "extension.sites.list"},
	{"POST", "/api/v1/extension/cookies", "extension.cookies.push"},
	{"GET", "/api/v1/extension/token", "extension.token.show"},
	{"POST", "/api/v1/extension/token", "extension.token.create"},
	{"DELETE", "/api/v1/extension/token", "extension.token.revoke"},
}

// RemovedEnvVars are environment variables belonging to removed features. The
// Go server never reads them.
var RemovedEnvVars = []string{
	"MOVIECLAW_OCR_DIR",
	"MOVIECLAW_ASR_DIR",
	"MOVIECLAW_VAD_DIR",
	"MOVIECLAW_SUBTITLE_GEN_CACHE_DIR",
	"MOVIECLAW_MODELS_DIR",
	"MOVIECLAW_NER_DIR",
	"MOVIECLAW_SAFE_MODE",
	"MOVIECLAW_PLUGIN_UID",
	"PLUGIN_CATALOG_URL",
	"PLUGIN_CATALOG_ALLOW_UNSIGNED",
}

// RemovedTables are legacy plugin tables retained in the v0.54.0 baseline for
// upgrade compatibility but never used by the Go implementation.
var RemovedTables = []string{"plugin_callback", "plugin_data"}

// RemovedStoragePaths are data/-relative paths owned by removed features.
// Upgrades keep them on disk for rollback, but Go ignores them: they are not
// registered in the storage panel, not reported as unregistered strays, and
// never created or cleaned.
var RemovedStoragePaths = []string{
	"models",
	"cache/subtitle_gen",
	"plugins",
	"plugins.yaml",
	"plugins-boot.json",
	"plugins-features.json",
	"SAFE_MODE",
}
