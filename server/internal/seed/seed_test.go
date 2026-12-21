package seed

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestGenerateDeterministicFixture(t *testing.T) {
	ctx := context.Background()
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	s1, err := Generate(ctx, Options{DataDir: dir1, Items: 100, Files: 180})
	if err != nil {
		t.Fatalf("Generate 1: %v", err)
	}
	s2, err := Generate(ctx, Options{DataDir: dir2, Items: 100, Files: 180})
	if err != nil {
		t.Fatalf("Generate 2: %v", err)
	}
	if s1.MovieItems != s2.MovieItems || s1.TVFiles != s2.TVFiles || s1.TotalBytes != s2.TotalBytes {
		t.Fatalf("summary mismatch: %+v vs %+v", s1, s2)
	}
	if s1.MovieItems != 64 || s1.TVItems != 36 || s1.MovieFiles != 128 || s1.TVFiles != 52 {
		t.Fatalf("unexpected distribution: %+v", s1)
	}
	key, err := os.ReadFile(filepath.Join(dir1, ".secret_key"))
	if err != nil {
		t.Fatal(err)
	}
	if string(key) != FixedSecretKey {
		t.Fatalf(".secret_key = %q", key)
	}
	info, err := os.Stat(filepath.Join(dir1, ".secret_key"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf(".secret_key mode = %o, want 600", info.Mode().Perm())
	}
	for _, removed := range []string{"models", "plugins", "plugins.yaml", "SAFE_MODE"} {
		if _, err := os.Stat(filepath.Join(dir1, removed)); !os.IsNotExist(err) {
			t.Errorf("removed feature path %s should not exist", removed)
		}
	}

	rows := func(dir string) [][]any {
		db, err := sql.Open("sqlite", filepath.Join(dir, "movieclaw.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		queries := []string{
			"SELECT count(*) FROM media_item",
			"SELECT count(*) FROM media_metadata",
			"SELECT count(*) FROM library_file",
			"SELECT count(*) FROM library_search_document",
			"SELECT count(*) FROM library_search_name",
			"SELECT count(*) FROM library_search_fts",
			"SELECT count(*) FROM library_search_dirty",
			"SELECT count(*) FROM login_device",
			"SELECT username, all_libraries, allow_subscribe, allow_search FROM member",
			"SELECT namespace, value_json FROM app_setting ORDER BY namespace",
			"SELECT id, name, kind, stats_item_count, stats_file_count FROM library ORDER BY id",
			"SELECT document_id, normalized, pinyin, initials FROM library_search_name WHERE document_id=1",
			"SELECT rowid, name_tokens FROM library_search_fts WHERE rowid=1",
		}
		var out [][]any
		for _, q := range queries {
			r, err := db.Query(q)
			if err != nil {
				t.Fatalf("query %s: %v", q, err)
			}
			cols, _ := r.Columns()
			for r.Next() {
				vals := make([]any, len(cols))
				ptrs := make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				if err := r.Scan(ptrs...); err != nil {
					t.Fatal(err)
				}
				out = append(out, vals)
			}
			_ = r.Close()
		}
		return out
	}
	r1, r2 := rows(dir1), rows(dir2)
	if len(r1) != len(r2) {
		t.Fatalf("row dump length mismatch: %d vs %d", len(r1), len(r2))
	}
	for i := range r1 {
		a, b := r1[i], r2[i]
		if len(a) != len(b) {
			t.Fatalf("row %d width mismatch", i)
		}
		for j := range a {
			if stringify(a[j]) != stringify(b[j]) {
				t.Fatalf("row %d col %d mismatch: %v vs %v", i, j, a[j], b[j])
			}
		}
	}
}

func stringify(v any) string {
	switch x := v.(type) {
	case nil:
		return "<nil>"
	case []byte:
		return string(x)
	case string:
		return x
	default:
		return fmt.Sprintf("%v", x)
	}
}
