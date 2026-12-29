package resetpassword

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/amby/amby/server/internal/cryptox"
	"github.com/amby/amby/server/internal/db"
	"github.com/amby/amby/server/internal/settings"
)

func prepareEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AMBY_DATA_DIR", dir)
	t.Setenv("DATABASE_URL", "")
	t.Setenv("MASTER_KEY", "")
	t.Setenv("SECRET_KEY_FILE", "")
	t.Setenv("LC_ALL", "")
	t.Setenv("LC_MESSAGES", "")
	t.Setenv("LANG", "en")
	return dir
}

func initApp(t *testing.T, dir string) (*db.DB, *settings.Store, string) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(dir, "amby.db")
	database, err := db.Open(ctx, path, 16)
	if err != nil {
		t.Fatal(err)
	}
	box, err := cryptox.OpenSecretBox("", filepath.Join(dir, ".secret_key"))
	if err != nil {
		t.Fatal(err)
	}
	store := settings.New(database, box)
	hash, err := cryptox.HashPassword("old-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveAdmin(ctx, settings.AdminAccount{
		Username: "admin", PasswordHash: hash, Nickname: "Boss", CreatedAt: "2026-01-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	secret, err := store.GetSessionSecret(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return database, store, secret
}

func openPipe(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})
	return r
}

func TestResetPasswordRevokesAdminSessionsKeepsPairedDevices(t *testing.T) {
	dir := prepareEnv(t)
	ctx := context.Background()
	database, store, oldSecret := initApp(t, dir)
	defer func() { _ = database.Close() }()

	now := settings.FormatDBTime(time.Now().UTC())
	insert := func(query string, args ...any) {
		t.Helper()
		if _, err := database.SQL.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	insert(`INSERT INTO login_device (created_at, updated_at, member_id, kind, name, token_hash, scope, push_stream)
	VALUES (?, ?, 0, 'web', 'Browser', 'h-web', 'full', 0)`, now, now)
	insert(`INSERT INTO login_device (created_at, updated_at, member_id, kind, name, token_hash, scope, push_stream)
	VALUES (?, ?, 0, 'cli', 'CLI', 'h-cli', 'full', 0)`, now, now)
	insert(`INSERT INTO login_device (created_at, updated_at, member_id, kind, name, token_hash, scope, push_stream)
	VALUES (?, ?, 1, 'web', 'Member browser', 'h-member', 'full', 0)`, now, now)
	insert(`INSERT INTO jellyfin_device (created_at, updated_at, token, device_id, client, device_name, version, member_id)
	VALUES (?, ?, 'jf-admin', 'd1', 'c', 'n', 'v', 0)`, now, now)
	insert(`INSERT INTO jellyfin_device (created_at, updated_at, token, device_id, client, device_name, version, member_id)
	VALUES (?, ?, 'jf-member', 'd2', 'c', 'n', 'v', 1)`, now, now)

	var out, errOut bytes.Buffer
	code := Run([]string{"--password", "new-password-123"}, IO{In: openPipe(t), Out: &out, Err: &errOut})
	if code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errOut.String())
	}
	admin, err := store.GetAdmin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if admin.Username != "admin" || admin.Nickname != "Boss" || admin.CreatedAt != "2026-01-01T00:00:00Z" {
		t.Fatalf("admin profile changed: %+v", admin)
	}
	if !cryptox.VerifyPassword("new-password-123", admin.PasswordHash) {
		t.Fatal("new password does not verify")
	}
	if cryptox.VerifyPassword("old-password", admin.PasswordHash) {
		t.Fatal("old password still verifies")
	}
	newSecret, err := store.GetSessionSecret(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if newSecret == oldSecret || newSecret == "" {
		t.Fatalf("session secret was not rotated")
	}

	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := database.SQL.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := count(`SELECT count(*) FROM login_device WHERE token_hash = 'h-web'`); got != 0 {
		t.Fatalf("admin web device survived: %d", got)
	}
	if got := count(`SELECT count(*) FROM login_device WHERE token_hash = 'h-cli'`); got != 1 {
		t.Fatalf("admin cli device removed: %d", got)
	}
	if got := count(`SELECT count(*) FROM login_device WHERE token_hash = 'h-member'`); got != 1 {
		t.Fatalf("member device removed: %d", got)
	}
	if got := count(`SELECT count(*) FROM jellyfin_device WHERE token = 'jf-admin'`); got != 0 {
		t.Fatalf("admin jellyfin device survived: %d", got)
	}
	if got := count(`SELECT count(*) FROM jellyfin_device WHERE token = 'jf-member'`); got != 1 {
		t.Fatalf("member jellyfin device removed: %d", got)
	}
	if !strings.Contains(out.String(), "admin") {
		t.Fatalf("output missing username: %s", out.String())
	}
}

func TestShowAndNonInteractiveGeneratedPassword(t *testing.T) {
	dir := prepareEnv(t)
	database, store, _ := initApp(t, dir)
	defer func() { _ = database.Close() }()

	var out, errOut bytes.Buffer
	if code := Run([]string{"--show"}, IO{In: openPipe(t), Out: &out, Err: &errOut}); code != 0 {
		t.Fatalf("show exit %d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "admin") {
		t.Fatalf("show output=%q", out.String())
	}

	out.Reset()
	errOut.Reset()
	if code := Run(nil, IO{In: openPipe(t), Out: &out, Err: &errOut}); code != 0 {
		t.Fatalf("generate exit %d stderr=%s", code, errOut.String())
	}
	match := regexp.MustCompile(`New password: (\S+)`).FindStringSubmatch(out.String())
	if match == nil {
		t.Fatalf("generated password not printed: %q", out.String())
	}
	admin, err := store.GetAdmin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !cryptox.VerifyPassword(match[1], admin.PasswordHash) {
		t.Fatalf("generated password %q does not verify", match[1])
	}
}

func TestValidationErrorsDoNotCreateDatabase(t *testing.T) {
	dir := prepareEnv(t)
	var out, errOut bytes.Buffer
	code := Run([]string{"--show"}, IO{In: openPipe(t), Out: &out, Err: &errOut})
	if code != 1 || !strings.Contains(errOut.String(), "Database file not found") {
		t.Fatalf("missing dir exit=%d stderr=%q", code, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "amby.db")); !os.IsNotExist(err) {
		t.Fatalf("reset created a database in the wrong directory: %v", err)
	}

	initApp(t, dir)
	out.Reset()
	errOut.Reset()
	code = Run([]string{"--password", "short"}, IO{In: openPipe(t), Out: &out, Err: &errOut})
	if code != 1 || !strings.Contains(errOut.String(), "at least 8") {
		t.Fatalf("short password exit=%d stderr=%q", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = Run([]string{"--password", strings.Repeat("x", 129)}, IO{In: openPipe(t), Out: &out, Err: &errOut})
	if code != 1 || !strings.Contains(errOut.String(), "at most 128") {
		t.Fatalf("long password exit=%d stderr=%q", code, errOut.String())
	}

	emptyDir := t.TempDir()
	t.Setenv("AMBY_DATA_DIR", emptyDir)
	ctx := context.Background()
	path := filepath.Join(emptyDir, "amby.db")
	database, err := db.Open(ctx, path, 16)
	if err != nil {
		t.Fatal(err)
	}
	_ = database.Close()
	out.Reset()
	errOut.Reset()
	code = Run([]string{"--password", "new-password-123"}, IO{In: openPipe(t), Out: &out, Err: &errOut})
	if code != 1 || !strings.Contains(errOut.String(), "set up") {
		t.Fatalf("uninitialized exit=%d stderr=%q", code, errOut.String())
	}
}
