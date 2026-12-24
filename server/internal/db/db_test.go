package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenAppliesBaselineAndVerifiesPragmas(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "movieclaw.db")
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
	if tables != 87 {
		t.Errorf("explicit tables = %d, want 87", tables)
	}
	if domain != 82 {
		t.Errorf("domain tables = %d, want 82", domain)
	}
	if triggers != 8 {
		t.Errorf("triggers = %d, want 8", triggers)
	}
	if indexes != 222 {
		t.Errorf("explicit indexes = %d, want 222", indexes)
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
	path := filepath.Join(t.TempDir(), "movieclaw.db")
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
