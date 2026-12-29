package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenAppliesBaselineAndVerifiesPragmas(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "amby.db")
	database, err := Open(ctx, path, 32)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = database.Close() }()

	var tables, domain, triggers, indexes int
	if err := database.SQL.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'library_search_fts_%' AND name NOT LIKE 'wasm_plugin%'",
	).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if err := database.SQL.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'library_search_%' AND name != 'alembic_version' AND name NOT LIKE 'wasm_plugin%'",
	).Scan(&domain); err != nil {
		t.Fatal(err)
	}
	if err := database.SQL.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_master WHERE type='trigger'",
	).Scan(&triggers); err != nil {
		t.Fatal(err)
	}
	if err := database.SQL.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_master WHERE type='index' AND sql IS NOT NULL AND name NOT LIKE 'ix_wasm_plugin%'",
	).Scan(&indexes); err != nil {
		t.Fatal(err)
	}
	var wasmTables int
	if err := database.SQL.QueryRowContext(ctx,
		"SELECT count(*) FROM sqlite_master WHERE type='table' AND name LIKE 'wasm_plugin%'",
	).Scan(&wasmTables); err != nil {
		t.Fatal(err)
	}
	if wasmTables != 9 {
		t.Errorf("wasm plugin extension tables = %d, want 9", wasmTables)
	}
	if tables != 93 {
		t.Errorf("explicit tables = %d, want 93", tables)
	}
	if domain != 88 {
		t.Errorf("domain tables = %d, want 88", domain)
	}
	if triggers != 8 {
		t.Errorf("triggers = %d, want 8", triggers)
	}
	if indexes != 231 {
		t.Errorf("explicit indexes = %d, want 231", indexes)
	}
	if err := database.ApplyExtensions(ctx); err != nil {
		t.Fatalf("ApplyExtensions second run: %v", err)
	}
	var thumbColumns int
	rows, err := database.SQL.QueryContext(ctx, "PRAGMA table_info(media_metadata)")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		if name == "thumb_file" {
			thumbColumns++
		}
	}
	_ = rows.Close()
	if thumbColumns != 1 {
		t.Errorf("media_metadata.thumb_file columns = %d, want 1", thumbColumns)
	}
	var head string
	if err := database.SQL.QueryRowContext(ctx, "SELECT version_num FROM alembic_version").Scan(&head); err != nil {
		t.Fatal(err)
	}
	if head != "c4e8a1d7f293" {
		t.Errorf("alembic head = %q", head)
	}
	// FTS5 is usable on the applied baseline.
	if _, err := database.SQL.ExecContext(ctx,
		"INSERT INTO library_search_fts(rowid, name_tokens) VALUES (1, 'g616d g6d62')"); err != nil {
		t.Fatalf("insert FTS row: %v", err)
	}
}

func TestUnknownAlembicRevisionRejected(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "amby.db")
	database, err := Open(ctx, path, 16)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.SQL.ExecContext(ctx,
		"UPDATE alembic_version SET version_num = 'deadbeef0000'"); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = Open(ctx, path, 16)
	if err == nil || !strings.Contains(err.Error(), "unsupported alembic revision") {
		t.Fatalf("expected unsupported alembic revision error, got %v", err)
	}
}

func TestApplyExtensionsRenamesLegacyOwnedByColumn(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "amby.db")
	database, err := Open(ctx, path, 16)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := database.SQL.ExecContext(ctx,
		"ALTER TABLE subscription_download_attempt RENAME COLUMN owned_by_amby TO owned_by_movieclaw"); err != nil {
		t.Fatalf("simulate legacy schema: %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database, err = Open(ctx, path, 16)
	if err != nil {
		t.Fatalf("reopen legacy DB: %v", err)
	}
	defer func() { _ = database.Close() }()
	rows, err := database.SQL.QueryContext(ctx, "PRAGMA table_info(subscription_download_attempt)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var hasNew, hasOld bool
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			t.Fatal(err)
		}
		if name == "owned_by_amby" {
			hasNew = true
		}
		if name == "owned_by_movieclaw" {
			hasOld = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !hasNew || hasOld {
		t.Fatalf("columns: owned_by_amby=%v owned_by_movieclaw=%v", hasNew, hasOld)
	}
}
