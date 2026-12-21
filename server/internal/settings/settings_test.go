package settings

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/db"
)

func TestTimeFormattingMatchesPython(t *testing.T) {
	// SQLAlchemy naive UTC storage format.
	if got, want := FormatDBTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		"2026-01-01 00:00:00.000000"; got != want {
		t.Fatalf("FormatDBTime = %q, want %q", got, want)
	}
	// Python datetime.isoformat() for aware UTC timestamps.
	cases := []struct {
		in   string
		want string
	}{
		{"2026-01-01 00:00:00.000000", "2026-01-01T00:00:00+00:00"},
		{"2026-12-22 18:46:18.123456", "2026-12-22T18:46:18.123456+00:00"},
		{"2026-01-01T00:00:00+00:00", "2026-01-01T00:00:00+00:00"},
	}
	for _, tc := range cases {
		parsed, err := ParseDBTime(tc.in)
		if err != nil {
			t.Fatalf("ParseDBTime(%q): %v", tc.in, err)
		}
		if got := FormatAPITime(parsed); got != tc.want {
			t.Errorf("FormatAPITime(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if _, err := ParseDBTime("not-a-date"); err == nil {
		t.Fatal("invalid timestamp accepted")
	}
}

func TestReadsPythonEncryptedSettingsAndWritesCompatibleRows(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "movieclaw.db")
	database, err := db.Open(ctx, path, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	box, err := cryptox.NewSecretBoxWithKey("IUIqPc6v3_vsUvsCi08pVl65fgJcwMNylQBTG4ofASI=")
	if err != nil {
		t.Fatal(err)
	}
	store := New(database, box)
	// Python-generated ciphertext vectors stored in the M0 seed fixture.
	if err := store.SetRaw(ctx, NSSession, `{"secret": "enc::gAAAAABrKW3AvybFUn4HQ0Eem4bi76Q3r7jbaJbObFL6LtdCLmf1SOd0ka9A2wxBOxyUhgOc-P4exFqLPSzhyeNq9MiIwyxUSPRHKGUMYk_4F2H4IbM1ErueHRuvZ2UpEUT0u-lnaTAD97psAXY-z5QW2UoOcNLd5OtC2QSTOBb4POoRgI3yaYw="}`); err != nil {
		t.Fatal(err)
	}
	secret, err := store.GetSessionSecret(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if secret != "jubBsxgMhMIA8bLBRyg8RI9Ju4Fm9dLhPWYk0uu7-L-y-_SBYve5e8YJKkP1gxSJ" {
		t.Fatalf("GetSessionSecret = %q", secret)
	}
	// Writing a new encrypted setting round-trips through the same Fernet format.
	if err := store.RotateSessionSecret(ctx); err != nil {
		t.Fatal(err)
	}
	rotated, err := store.GetSessionSecret(ctx)
	if err != nil || rotated == "" || rotated == secret {
		t.Fatalf("rotated secret = %q, %v", rotated, err)
	}
	var raw string
	if err := database.SQL.QueryRowContext(ctx,
		"SELECT value_json FROM app_setting WHERE namespace = ?", NSSession).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, `"secret": "enc::`) {
		t.Fatalf("session secret not encrypted at rest: %s", raw)
	}
	var updatedAt string
	if err := database.SQL.QueryRowContext(ctx,
		"SELECT CAST(updated_at AS TEXT) FROM app_setting WHERE namespace = ?", NSSession).Scan(&updatedAt); err != nil {
		t.Fatal(err)
	}
	if len(updatedAt) != len("2006-01-02 15:04:05.000000") || updatedAt[10] != ' ' {
		t.Fatalf("updated_at format = %q", updatedAt)
	}
	if _, err := ParseDBTime(updatedAt); err != nil {
		t.Fatalf("updated_at not parseable: %v", err)
	}
}
