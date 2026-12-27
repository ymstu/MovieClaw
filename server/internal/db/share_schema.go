package db

// ShareSchema is the idempotent schema extension for cloud storage accounts and
// library share sources (115 direct playback). It is applied on top of the
// frozen v0.54.0 baseline without changing the Alembic head.
const ShareSchema = `
CREATE TABLE IF NOT EXISTS storage_account (
  created_at DATETIME NOT NULL,
  updated_at DATETIME NOT NULL,
  id INTEGER PRIMARY KEY,
  provider VARCHAR NOT NULL,
  name VARCHAR NOT NULL,
  credentials_encrypted TEXT NOT NULL,
  user_id VARCHAR,
  user_name VARCHAR,
  status VARCHAR NOT NULL DEFAULT 'ok',
  status_message TEXT,
  last_checked_at DATETIME
);
CREATE TABLE IF NOT EXISTS library_share_source (
  created_at DATETIME NOT NULL,
  updated_at DATETIME NOT NULL,
  id INTEGER PRIMARY KEY,
  library_id INTEGER NOT NULL,
  account_id INTEGER,
  provider VARCHAR NOT NULL,
  share_code VARCHAR NOT NULL,
  receive_code VARCHAR NOT NULL DEFAULT '',
  share_url TEXT,
  title VARCHAR,
  status VARCHAR NOT NULL DEFAULT 'active',
  status_message TEXT,
  last_checked_at DATETIME,
  origin_share_code VARCHAR,
  origin_receive_code VARCHAR,
  is_reshared BOOLEAN NOT NULL DEFAULT 0,
  FOREIGN KEY(library_id) REFERENCES library (id) ON DELETE CASCADE,
  FOREIGN KEY(account_id) REFERENCES storage_account (id) ON DELETE SET NULL,
  UNIQUE(library_id, provider, share_code)
);
CREATE TABLE IF NOT EXISTS library_share_file (
  created_at DATETIME NOT NULL,
  updated_at DATETIME NOT NULL,
  id INTEGER PRIMARY KEY,
  share_source_id INTEGER NOT NULL,
  file_id VARCHAR NOT NULL,
  parent_id VARCHAR,
  path TEXT NOT NULL,
  name VARCHAR NOT NULL,
  size_bytes INTEGER NOT NULL DEFAULT 0,
  is_dir BOOLEAN NOT NULL DEFAULT 0,
  sha1 VARCHAR,
  public_token VARCHAR NOT NULL UNIQUE,
  library_file_id INTEGER,
  status VARCHAR NOT NULL DEFAULT 'active',
  FOREIGN KEY(share_source_id) REFERENCES library_share_source (id) ON DELETE CASCADE,
  FOREIGN KEY(library_file_id) REFERENCES library_file (id) ON DELETE SET NULL,
  UNIQUE(share_source_id, file_id)
);
CREATE INDEX IF NOT EXISTS ix_library_share_source_library ON library_share_source(library_id);
CREATE INDEX IF NOT EXISTS ix_library_share_file_source ON library_share_file(share_source_id);
CREATE INDEX IF NOT EXISTS ix_library_share_file_library_file ON library_share_file(library_file_id);
`
