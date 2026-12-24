-- M5 WASM plugin host extension tables.
-- Applied idempotently by internal/db after the frozen v0.54.0 baseline.
-- This intentionally does not reuse the legacy plugin callback/data tables and
-- does not change the frozen Alembic head c4e8a1d7f293.

CREATE TABLE IF NOT EXISTS wasm_plugin (
	id TEXT NOT NULL PRIMARY KEY,
	name TEXT NOT NULL,
	publisher TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 0,
	active_version TEXT,
	last_error TEXT,
	created_at DATETIME NOT NULL,
	updated_at DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS wasm_plugin_version (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
	plugin_id TEXT NOT NULL,
	version TEXT NOT NULL,
	api_version INTEGER NOT NULL,
	manifest_json TEXT NOT NULL,
	wasm_sha256 TEXT NOT NULL,
	package_sha256 TEXT NOT NULL,
	signature TEXT NOT NULL DEFAULT '',
	entrypoint TEXT NOT NULL,
	wasm_path TEXT NOT NULL,
	web_dir TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	created_at DATETIME NOT NULL,
	approved_at DATETIME,
	UNIQUE (plugin_id, version)
);

CREATE TABLE IF NOT EXISTS wasm_plugin_permission (
	plugin_id TEXT NOT NULL,
	permission TEXT NOT NULL,
	details_json TEXT NOT NULL DEFAULT '{}',
	approved INTEGER NOT NULL DEFAULT 0,
	approved_at DATETIME,
	PRIMARY KEY (plugin_id, permission)
);

CREATE TABLE IF NOT EXISTS wasm_plugin_setting (
	plugin_id TEXT NOT NULL,
	"key" TEXT NOT NULL,
	value_json TEXT NOT NULL,
	encrypted INTEGER NOT NULL DEFAULT 0,
	updated_at DATETIME NOT NULL,
	PRIMARY KEY (plugin_id, "key")
);

CREATE TABLE IF NOT EXISTS wasm_plugin_kv (
	plugin_id TEXT NOT NULL,
	namespace TEXT NOT NULL,
	"key" TEXT NOT NULL,
	value TEXT NOT NULL,
	updated_at DATETIME NOT NULL,
	PRIMARY KEY (plugin_id, namespace, "key")
);

CREATE TABLE IF NOT EXISTS wasm_plugin_log (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
	plugin_id TEXT NOT NULL,
	level TEXT NOT NULL,
	message TEXT NOT NULL,
	fields_json TEXT NOT NULL DEFAULT '{}',
	created_at DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS wasm_plugin_audit (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
	plugin_id TEXT NOT NULL,
	action TEXT NOT NULL,
	detail_json TEXT NOT NULL DEFAULT '{}',
	created_at DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS wasm_plugin_dead_letter (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
	plugin_id TEXT NOT NULL,
	event_seq INTEGER NOT NULL,
	event_id TEXT NOT NULL,
	event_name TEXT NOT NULL,
	error TEXT NOT NULL,
	attempts INTEGER NOT NULL,
	created_at DATETIME NOT NULL,
	resolved_at DATETIME,
	resolution TEXT
);

CREATE TABLE IF NOT EXISTS wasm_plugin_builtin (
	id TEXT NOT NULL PRIMARY KEY,
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at DATETIME NOT NULL,
	updated_at DATETIME NOT NULL
);

CREATE INDEX IF NOT EXISTS ix_wasm_plugin_version_plugin_id ON wasm_plugin_version (plugin_id, id);
CREATE INDEX IF NOT EXISTS ix_wasm_plugin_log_plugin_id ON wasm_plugin_log (plugin_id, id);
CREATE INDEX IF NOT EXISTS ix_wasm_plugin_audit_plugin_id ON wasm_plugin_audit (plugin_id, id);
CREATE INDEX IF NOT EXISTS ix_wasm_plugin_dead_letter_plugin_id ON wasm_plugin_dead_letter (plugin_id, id);
CREATE INDEX IF NOT EXISTS ix_wasm_plugin_kv_plugin_id ON wasm_plugin_kv (plugin_id, namespace);
