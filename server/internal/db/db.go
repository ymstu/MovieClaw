// Package db opens the SQLite database with the production PRAGMA set, verifies
// the Alembic head and can initialize a fresh database from the frozen schema
// baseline.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/amby/amby/server/contracts"
)

// DB wraps the SQLite handle with resolved configuration.
type DB struct {
	SQL     *sql.DB
	Path    string
	Driver  string
	CacheMB int
}

// Open opens the SQLite database at path with the configured page cache.
// A brand-new empty database is initialized from the frozen schema baseline.
// Existing databases must be at the known Alembic head; unknown revisions are
// rejected.
func Open(ctx context.Context, path string, cacheMB int) (*DB, error) {
	if cacheMB <= 0 {
		cacheMB = 32
	}
	if path == "" {
		return nil, errors.New("empty sqlite path")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
	}
	dsn := buildDSN(path, cacheMB)
	sqlDB, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	sqlDB.SetMaxOpenConns(8)
	d := &DB{SQL: sqlDB, Path: path, Driver: driverName, CacheMB: cacheMB}
	if err := d.verifyPragmas(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if err := d.verifyFTS5(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if err := d.ensureSchema(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return d, nil
}

// Close closes the underlying pool.
func (d *DB) Close() error {
	if d == nil || d.SQL == nil {
		return nil
	}
	return d.SQL.Close()
}

func (d *DB) verifyPragmas(ctx context.Context) error {
	checks := []struct {
		pragma string
		want   string
	}{
		{"journal_mode", "wal"},
		{"busy_timeout", "5000"},
		{"foreign_keys", "1"},
		{"synchronous", "1"},
		{"cache_size", fmt.Sprintf("%d", -d.CacheMB*1024)},
	}
	for _, check := range checks {
		var got string
		if err := d.SQL.QueryRowContext(ctx, "PRAGMA "+check.pragma).Scan(&got); err != nil {
			return fmt.Errorf("read PRAGMA %s: %w", check.pragma, err)
		}
		if !strings.EqualFold(strings.TrimSpace(got), check.want) {
			return fmt.Errorf("PRAGMA %s = %q, want %q", check.pragma, got, check.want)
		}
	}
	return nil
}

func (d *DB) verifyFTS5(ctx context.Context) error {
	conn, err := d.SQL.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "CREATE VIRTUAL TABLE temp.fts5_probe USING fts5(x)"); err != nil {
		return fmt.Errorf("sqlite FTS5 unavailable: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "DROP TABLE temp.fts5_probe"); err != nil {
		return err
	}
	return nil
}

func (d *DB) ensureSchema(ctx context.Context) error {
	var tableCount int
	if err := d.SQL.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'",
	).Scan(&tableCount); err != nil {
		return fmt.Errorf("inspect schema: %w", err)
	}
	if tableCount == 0 {
		if err := d.ApplyBaseline(ctx); err != nil {
			return err
		}
	}
	if err := d.CheckAlembicHead(ctx); err != nil {
		return err
	}
	return d.ApplyExtensions(ctx)
}

// ApplyExtensions applies the idempotent Go-side schema extensions (M5 WASM
// plugin host tables and the local thumb asset column) without changing the
// frozen Alembic head.
func (d *DB) ApplyExtensions(ctx context.Context) error {
	stmts, err := SplitSQL(contracts.WasmPluginSchema)
	if err != nil {
		return fmt.Errorf("split wasm plugin schema: %w", err)
	}
	for _, stmt := range stmts {
		if _, err := d.SQL.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("apply wasm plugin schema: %w\nstatement: %.120s", err, stmt)
		}
	}
	if err := d.ensureColumn(ctx, "media_metadata", "thumb_file", "VARCHAR"); err != nil {
		return fmt.Errorf("apply media_metadata.thumb_file extension: %w", err)
	}
	shareStmts, err := SplitSQL(ShareSchema)
	if err != nil {
		return fmt.Errorf("split share schema: %w", err)
	}
	for _, stmt := range shareStmts {
		if _, err := d.SQL.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("apply share schema: %w\nstatement: %.120s", err, stmt)
		}
	}
	cloudStmts, err := SplitSQL(CloudSchema)
	if err != nil {
		return fmt.Errorf("split cloud schema: %w", err)
	}
	for _, stmt := range cloudStmts {
		if _, err := d.SQL.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("apply cloud schema: %w\nstatement: %.120s", err, stmt)
		}
	}
	if err := d.ensureColumn(ctx, "library", "is_virtual", "BOOLEAN DEFAULT 0 NOT NULL"); err != nil {
		return fmt.Errorf("apply library.is_virtual extension: %w", err)
	}
	for _, col := range []struct{ name, def string }{
		{"cloud_root_fid", "VARCHAR"},
		{"cloud_root_path", "TEXT"},
		{"cloud_transfer_path", "TEXT"},
		{"cloud_organize_path", "TEXT"},
	} {
		if err := d.ensureColumn(ctx, "storage_account", col.name, col.def); err != nil {
			return fmt.Errorf("apply storage_account.%s extension: %w", col.name, err)
		}
	}
	if _, err := d.SQL.ExecContext(ctx, `UPDATE storage_account SET cloud_transfer_path = cloud_root_path WHERE provider = 'quark' AND COALESCE(cloud_transfer_path, '') = '' AND COALESCE(cloud_root_path, '') <> ''`); err != nil {
		return fmt.Errorf("migrate storage_account.cloud_transfer_path: %w", err)
	}
	for _, col := range []struct{ name, def string }{
		{"remote_dir_id", "VARCHAR"},
		{"remote_dir_path", "TEXT"},
	} {
		if err := d.ensureColumn(ctx, "library_cloud_file", col.name, col.def); err != nil {
			return fmt.Errorf("apply library_cloud_file.%s extension: %w", col.name, err)
		}
	}
	if err := d.ensureColumn(ctx, "library_cloud_file", "keyframe_period", "REAL"); err != nil {
		return fmt.Errorf("apply library_cloud_file.keyframe_period extension: %w", err)
	}
	if err := d.ensureColumn(ctx, "library_cloud_source", "year", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("apply library_cloud_source.year extension: %w", err)
	}
	if err := d.ensureColumn(ctx, "library_cloud_source", "save_resource", "BOOLEAN NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("apply library_cloud_source.save_resource extension: %w", err)
	}
	for _, col := range []struct{ name, def string }{
		{"share_url", "TEXT NOT NULL DEFAULT ''"},
		{"share_password", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := d.ensureColumn(ctx, "library_cloud_source", col.name, col.def); err != nil {
			return fmt.Errorf("apply library_cloud_source.%s extension: %w", col.name, err)
		}
	}
	for _, col := range []struct{ name, def string }{
		{"origin_share_code", "VARCHAR"},
		{"origin_receive_code", "VARCHAR"},
		{"is_reshared", "BOOLEAN NOT NULL DEFAULT 0"},
	} {
		if err := d.ensureColumn(ctx, "library_share_source", col.name, col.def); err != nil {
			return fmt.Errorf("apply library_share_source.%s extension: %w", col.name, err)
		}
	}
	if _, err := d.SQL.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS ix_library_share_source_origin ON library_share_source(library_id, provider, origin_share_code)`); err != nil {
		return fmt.Errorf("apply library_share_source origin index: %w", err)
	}
	if err := d.renameColumnIfExists(ctx, "storage_account", "cookie_encrypted", "credentials_encrypted"); err != nil {
		return fmt.Errorf("apply storage_account.credentials_encrypted extension: %w", err)
	}
	if err := d.renameColumnIfExists(ctx, "subscription_download_attempt", "owned_by_movieclaw", "owned_by_amby"); err != nil {
		return fmt.Errorf("apply subscription_download_attempt.owned_by_amby extension: %w", err)
	}
	return nil
}

// renameColumnIfExists migrates an older extension column in place so existing
// databases keep their rows while fresh databases use the new name.
func (d *DB) renameColumnIfExists(ctx context.Context, table, oldName, newName string) error {
	rows, err := d.SQL.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return err
	}
	hasOld, hasNew := false, false
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if strings.EqualFold(name, oldName) {
			hasOld = true
		}
		if strings.EqualFold(name, newName) {
			hasNew = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if !hasOld || hasNew {
		return nil
	}
	_, err = d.SQL.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s", table, oldName, newName))
	return err
}

func (d *DB) ensureColumn(ctx context.Context, table, column, definition string) error {
	rows, err := d.SQL.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if strings.EqualFold(name, column) {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if found {
		return nil
	}
	_, err = d.SQL.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition))
	return err
}

// CheckAlembicHead reads alembic_version and rejects any revision other than
// the frozen baseline head.
func (d *DB) CheckAlembicHead(ctx context.Context) error {
	rows, err := d.SQL.QueryContext(ctx, "SELECT version_num FROM alembic_version")
	if err != nil {
		return fmt.Errorf("read alembic_version (database not initialized?): %w", err)
	}
	defer func() { _ = rows.Close() }()
	var versions []string
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return err
		}
		versions = append(versions, version)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(versions) != 1 {
		return fmt.Errorf("unsupported alembic state: expected single head %s, got %v", contracts.AlembicHead, versions)
	}
	if versions[0] != contracts.AlembicHead {
		return fmt.Errorf("unsupported alembic revision %q: Go server requires %s", versions[0], contracts.AlembicHead)
	}
	return nil
}

// ApplyBaseline replays the frozen schema baseline on a single connection.
// The baseline disables foreign keys while creating tables and re-enables them
// in the same connection before returning.
func (d *DB) ApplyBaseline(ctx context.Context) error {
	conn, err := d.SQL.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON") }()
	stmts, err := SplitSQL(contracts.SchemaBaseline)
	if err != nil {
		return err
	}
	for _, stmt := range stmts {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("apply schema baseline: %w\nstatement: %.120s", err, stmt)
		}
	}
	return nil
}

// SplitSQL splits a SQLite script into executable statements. It understands
// quoted strings/identifiers, line and block comments, and CREATE TRIGGER
// bodies whose internal semicolons must not split the statement.
func SplitSQL(script string) ([]string, error) {
	var stmts []string
	var cur strings.Builder
	inSingle, inDouble, inBacktick, inBracket := false, false, false, false
	lineComment, blockComment := false, false
	triggerMode := false
	triggerBegin := 0
	caseDepth := 0
	flush := func() {
		stmt := strings.TrimSpace(cur.String())
		cur.Reset()
		triggerMode = false
		triggerBegin = 0
		caseDepth = 0
		if stmt != "" {
			stmts = append(stmts, stmt)
		}
	}
	isWordChar := func(b byte) bool {
		return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
	}
	upperPrefix := func() string {
		text := strings.ToUpper(cur.String())
		var b strings.Builder
		for i := 0; i < len(text); i++ {
			c := text[i]
			if c == '-' && i+1 < len(text) && text[i+1] == '-' {
				for i < len(text) && text[i] != '\n' {
					i++
				}
				b.WriteByte(' ')
				continue
			}
			if c == '/' && i+1 < len(text) && text[i+1] == '*' {
				i += 2
				for i+1 < len(text) && (text[i] != '*' || text[i+1] != '/') {
					i++
				}
				i++
				b.WriteByte(' ')
				continue
			}
			if c == '\n' || c == '\t' || c == '\r' {
				c = ' '
			}
			b.WriteByte(c)
		}
		s := strings.Join(strings.Fields(b.String()), " ")
		if len(s) > 40 {
			s = s[:40]
		}
		return s
	}
	checkTrigger := func() {
		if triggerMode {
			return
		}
		p := upperPrefix()
		if strings.HasPrefix(p, "CREATE TRIGGER ") ||
			strings.HasPrefix(p, "CREATE TEMP TRIGGER ") ||
			strings.HasPrefix(p, "CREATE TEMPORARY TRIGGER ") {
			triggerMode = true
		}
	}

	for i := 0; i < len(script); i++ {
		c := script[i]
		if lineComment {
			cur.WriteByte(c)
			if c == '\n' {
				lineComment = false
			}
			continue
		}
		if blockComment {
			cur.WriteByte(c)
			if c == '*' && i+1 < len(script) && script[i+1] == '/' {
				cur.WriteByte('/')
				i++
				blockComment = false
			}
			continue
		}
		if inSingle {
			cur.WriteByte(c)
			if c == '\'' {
				if i+1 < len(script) && script[i+1] == '\'' {
					cur.WriteByte('\'')
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if inDouble {
			cur.WriteByte(c)
			if c == '"' {
				if i+1 < len(script) && script[i+1] == '"' {
					cur.WriteByte('"')
					i++
				} else {
					inDouble = false
				}
			}
			continue
		}
		if inBacktick {
			cur.WriteByte(c)
			if c == '`' {
				inBacktick = false
			}
			continue
		}
		if inBracket {
			cur.WriteByte(c)
			if c == ']' {
				inBracket = false
			}
			continue
		}
		if c == '-' && i+1 < len(script) && script[i+1] == '-' {
			cur.WriteString("--")
			i++
			lineComment = true
			continue
		}
		if c == '/' && i+1 < len(script) && script[i+1] == '*' {
			cur.WriteString("/*")
			i++
			blockComment = true
			continue
		}
		switch c {
		case '\'':
			inSingle = true
			cur.WriteByte(c)
			continue
		case '"':
			inDouble = true
			cur.WriteByte(c)
			continue
		case '`':
			inBacktick = true
			cur.WriteByte(c)
			continue
		case '[':
			inBracket = true
			cur.WriteByte(c)
			continue
		}
		if isWordChar(c) {
			start := i
			for i+1 < len(script) && isWordChar(script[i+1]) {
				i++
			}
			word := script[start : i+1]
			cur.WriteString(word)
			if triggerMode {
				switch strings.ToUpper(word) {
				case "BEGIN":
					triggerBegin++
				case "CASE":
					caseDepth++
				case "END":
					if caseDepth > 0 {
						caseDepth--
					} else if triggerBegin > 0 {
						triggerBegin--
					}
				}
			}
			checkTrigger()
			continue
		}
		cur.WriteByte(c)
		if c == ';' {
			// Comments only appear inside trigger definitions in the baseline,
			// which is handled by triggerMode. Split normal statements and
			// trigger statements whose BEGIN/END block has closed.
			if !triggerMode || (triggerBegin == 0 && caseDepth == 0 && strings.Contains(strings.ToUpper(cur.String()), "BEGIN")) {
				flush()
			}
		}
		checkTrigger()
	}
	if inSingle || inDouble || inBacktick || inBracket || blockComment {
		return nil, errors.New("unterminated quote or comment in SQL script")
	}
	if rest := strings.TrimSpace(cur.String()); rest != "" {
		stmts = append(stmts, rest)
	}
	return stmts, nil
}
