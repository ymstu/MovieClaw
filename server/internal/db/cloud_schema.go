package db

// CloudSchema is the idempotent schema extension for magnet resources that are
// imported into a library without downloading, then prepared on first play
// through Quark's single-file offline download. It is applied on top of the
// frozen v0.54.0 baseline without changing the Alembic head.
const CloudSchema = `
CREATE TABLE IF NOT EXISTS library_cloud_source (
  created_at DATETIME NOT NULL,
  updated_at DATETIME NOT NULL,
  id INTEGER PRIMARY KEY,
  library_id INTEGER NOT NULL,
  account_id INTEGER,
  provider VARCHAR NOT NULL,
  source_type VARCHAR NOT NULL DEFAULT 'magnet',
  magnet_url TEXT NOT NULL DEFAULT '',
  share_url TEXT NOT NULL DEFAULT '',
  share_password TEXT NOT NULL DEFAULT '',
  info_hash VARCHAR NOT NULL,
  title TEXT,
  tmdb_id INTEGER NOT NULL DEFAULT 0,
  year INTEGER NOT NULL DEFAULT 0,
  kind VARCHAR NOT NULL DEFAULT 'movie',
  save_resource BOOLEAN NOT NULL DEFAULT 0,
  FOREIGN KEY(library_id) REFERENCES library (id) ON DELETE CASCADE,
  FOREIGN KEY(account_id) REFERENCES storage_account (id) ON DELETE SET NULL,
  UNIQUE(library_id, provider, info_hash)
);
CREATE TABLE IF NOT EXISTS library_cloud_file (
  created_at DATETIME NOT NULL,
  updated_at DATETIME NOT NULL,
  id INTEGER PRIMARY KEY,
  source_id INTEGER NOT NULL,
  library_file_id INTEGER,
  strm_path TEXT,
  public_token VARCHAR NOT NULL UNIQUE,
  logical_key VARCHAR NOT NULL,
  season INTEGER,
  episode INTEGER,
  display_name TEXT,
  state VARCHAR NOT NULL DEFAULT 'pending',
  selected_file_no INTEGER,
  selected_file_name TEXT,
  selected_file_size INTEGER NOT NULL DEFAULT 0,
  remote_dir_id VARCHAR,
  remote_dir_path TEXT,
  remote_file_id VARCHAR,
  remote_path TEXT,
  remote_size INTEGER NOT NULL DEFAULT 0,
  error_message TEXT,
  prepared_at DATETIME,
  FOREIGN KEY(source_id) REFERENCES library_cloud_source (id) ON DELETE CASCADE,
  FOREIGN KEY(library_file_id) REFERENCES library_file (id) ON DELETE SET NULL,
  UNIQUE(source_id, logical_key)
);
CREATE TABLE IF NOT EXISTS library_cloud_task (
  created_at DATETIME NOT NULL,
  updated_at DATETIME NOT NULL,
  id INTEGER PRIMARY KEY,
  cloud_file_id INTEGER NOT NULL,
  job_id VARCHAR,
  quark_task_id VARCHAR,
  state VARCHAR NOT NULL DEFAULT 'queued',
  progress INTEGER NOT NULL DEFAULT 0,
  candidates_json TEXT,
  attempt INTEGER NOT NULL DEFAULT 1,
  error_message TEXT,
  finished_at DATETIME,
  FOREIGN KEY(cloud_file_id) REFERENCES library_cloud_file (id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS ix_library_cloud_source_library ON library_cloud_source(library_id);
CREATE INDEX IF NOT EXISTS ix_library_cloud_file_source ON library_cloud_file(source_id);
CREATE INDEX IF NOT EXISTS ix_library_cloud_file_library_file ON library_cloud_file(library_file_id);
CREATE INDEX IF NOT EXISTS ix_library_cloud_file_strm_path ON library_cloud_file(strm_path);
CREATE INDEX IF NOT EXISTS ix_library_cloud_task_file ON library_cloud_task(cloud_file_id);
`
