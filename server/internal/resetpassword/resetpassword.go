// Package resetpassword implements the offline administrator password reset
// (`amby reset-password`). It requires direct access to the data/ directory,
// the same trust boundary as the master key file, and must never be exposed
// over HTTP.
package resetpassword

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/amby/amby/server/internal/auth"
	"github.com/amby/amby/server/internal/config"
	"github.com/amby/amby/server/internal/cryptox"
	"github.com/amby/amby/server/internal/db"
	"github.com/amby/amby/server/internal/i18n"
	"github.com/amby/amby/server/internal/settings"
)

const (
	MinPasswordLength = 8
	MaxPasswordLength = 128
)

// IO carries the process streams for Run.
type IO struct {
	In  *os.File
	Out io.Writer
	Err io.Writer
}

func writeLine(w io.Writer, args ...any) {
	_, _ = fmt.Fprintln(w, args...)
}

// Run executes `amby reset-password [--show] [--password PASSWORD]`.
func Run(args []string, ioStreams IO) int {
	if ioStreams.In == nil {
		ioStreams.In = os.Stdin
	}
	if ioStreams.Out == nil {
		ioStreams.Out = os.Stdout
	}
	if ioStreams.Err == nil {
		ioStreams.Err = os.Stderr
	}
	baseLocale := terminalLocale()
	if baseLocale == "" {
		baseLocale = "zh-Hans"
	}

	var show bool
	var supplied string
	fs := flag.NewFlagSet("reset-password", flag.ContinueOnError)
	fs.SetOutput(ioStreams.Err)
	fs.Usage = func() {
		writeLine(ioStreams.Err, i18n.T(baseLocale, "auth.resetPassword.description", nil))
		writeLine(ioStreams.Err, i18n.T(baseLocale, "auth.resetPassword.examples", nil))
		writeLine(ioStreams.Err, "  docker exec -it amby amby reset-password")
		writeLine(ioStreams.Err, "  docker exec -it amby amby reset-password --show")
		writeLine(ioStreams.Err)
		writeLine(ioStreams.Err, "Usage:")
		writeLine(ioStreams.Err, "  amby reset-password [--show] [--password PASSWORD]")
		writeLine(ioStreams.Err)
		fs.PrintDefaults()
	}
	fs.BoolVar(&show, "show", false, i18n.T(baseLocale, "auth.resetPassword.showHelp", nil))
	fs.StringVar(&supplied, "password", "", i18n.T(baseLocale, "auth.resetPassword.passwordHelp", nil))
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	passwordSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "password" {
			passwordSet = true
		}
	})

	cfg, err := config.Load()
	if err != nil {
		writeLine(ioStreams.Err, err)
		return 1
	}
	if _, err := os.Stat(cfg.DatabasePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			abs, absErr := absPath(cfg.DatabasePath)
			if absErr != nil {
				abs = cfg.DatabasePath
			}
			writeLine(ioStreams.Err, i18n.T(baseLocale, "auth.resetPassword.dataDirMissing", map[string]any{"path": abs}))
			return 1
		}
		writeLine(ioStreams.Err, err)
		return 1
	}

	ctx := context.Background()
	box, err := cryptox.OpenSecretBox(cfg.MasterKey, cfg.SecretKeyFile)
	if err != nil {
		writeLine(ioStreams.Err, err)
		return 1
	}
	database, err := db.Open(ctx, cfg.DatabasePath, cfg.DBCacheMB)
	if err != nil {
		writeLine(ioStreams.Err, err)
		return 1
	}
	defer func() { _ = database.Close() }()
	store := settings.New(database, box)

	locale := terminalLocale()
	if locale == "" {
		if adminLocale, err := store.GetAdminLocale(ctx); err == nil && adminLocale.LastLocale != nil {
			if normalized, ok := i18n.NormalizeLocale(*adminLocale.LastLocale); ok {
				locale = normalized
			}
		}
	}
	if locale == "" {
		locale = "zh-Hans"
	}

	admin, err := store.GetAdmin(ctx)
	if err != nil {
		writeLine(ioStreams.Err, err)
		return 1
	}
	if admin.PasswordHash == "" {
		writeLine(ioStreams.Err, i18n.T(locale, "auth.resetPassword.notInitialized", nil))
		return 1
	}
	if show {
		writeLine(ioStreams.Out, i18n.T(locale, "auth.resetPassword.username", map[string]any{"username": admin.Username}))
		return 0
	}

	var newPassword string
	generated := false
	if passwordSet {
		newPassword = supplied
	} else if !isTerminal(ioStreams.In) {
		newPassword, err = settings.TokenURLSafe(12)
		if err != nil {
			writeLine(ioStreams.Err, err)
			return 1
		}
		generated = true
	} else {
		newPassword, err = promptPassword(ioStreams.In, ioStreams.Out, locale)
		if err != nil {
			writeLine(ioStreams.Err, err)
			return 1
		}
	}
	if count := len([]rune(newPassword)); count < MinPasswordLength {
		writeLine(ioStreams.Err, i18n.T(locale, "auth.resetPassword.tooShort", map[string]any{"min": MinPasswordLength}))
		return 1
	} else if count > MaxPasswordLength {
		writeLine(ioStreams.Err, i18n.T(locale, "auth.resetPassword.tooLong", map[string]any{"max": MaxPasswordLength}))
		return 1
	}

	hash, err := cryptox.HashPassword(newPassword)
	if err != nil {
		writeLine(ioStreams.Err, err)
		return 1
	}
	admin.PasswordHash = hash
	if err := store.SaveAdmin(ctx, admin); err != nil {
		writeLine(ioStreams.Err, err)
		return 1
	}
	if err := store.RotateSessionSecret(ctx); err != nil {
		writeLine(ioStreams.Err, err)
		return 1
	}
	if err := revokeAdminSessions(ctx, database); err != nil {
		writeLine(ioStreams.Err, err)
		return 1
	}

	writeLine(ioStreams.Out, i18n.T(locale, "auth.resetPassword.done", nil))
	writeLine(ioStreams.Out, i18n.T(locale, "auth.resetPassword.doneUsername", map[string]any{"username": admin.Username}))
	if generated {
		writeLine(ioStreams.Out, i18n.T(locale, "auth.resetPassword.donePassword", map[string]any{"password": newPassword}))
		writeLine(ioStreams.Out, i18n.T(locale, "auth.resetPassword.generatedHint", nil))
	}
	writeLine(ioStreams.Out, i18n.T(locale, "auth.resetPassword.sessionsHint", nil))
	return 0
}

func absPath(path string) (string, error) {
	return filepath.Abs(path)
}

func revokeAdminSessions(ctx context.Context, database *db.DB) error {
	tx, err := database.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "DELETE FROM jellyfin_device WHERE member_id = 0"); err != nil {
		return err
	}
	kinds := []string{}
	for kind, spec := range auth.Kinds {
		if spec.Family == "login" {
			kinds = append(kinds, kind)
		}
	}
	if len(kinds) > 0 {
		sort.Strings(kinds)
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(kinds)), ",")
		args := []any{}
		for _, kind := range kinds {
			args = append(args, kind)
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM login_device WHERE member_id = 0 AND kind IN ("+placeholders+")", args...,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func terminalLocale() string {
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		value := strings.ToLower(os.Getenv(name))
		switch {
		case strings.HasPrefix(value, "zh"):
			return "zh-Hans"
		case strings.HasPrefix(value, "en"):
			return "en"
		case strings.HasPrefix(value, "de"):
			return "de"
		case strings.HasPrefix(value, "es"):
			return "es"
		}
	}
	return ""
}

func isTerminal(in *os.File) bool {
	info, err := in.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func promptPassword(in *os.File, out io.Writer, locale string) (string, error) {
	for {
		first, err := readHidden(in, out, i18n.T(locale, "auth.resetPassword.prompt", nil))
		if err != nil {
			return "", err
		}
		if len([]rune(first)) < MinPasswordLength {
			writeLine(out, i18n.T(locale, "auth.resetPassword.tooShortRetry", map[string]any{"min": MinPasswordLength}))
			continue
		}
		second, err := readHidden(in, out, i18n.T(locale, "auth.resetPassword.confirm", nil))
		if err != nil {
			return "", err
		}
		if first != second {
			writeLine(out, i18n.T(locale, "auth.resetPassword.mismatch", nil))
			continue
		}
		return first, nil
	}
}

func readHidden(in *os.File, out io.Writer, prompt string) (string, error) {
	_, _ = fmt.Fprint(out, prompt)
	if isTerminal(in) {
		cmd := exec.Command("stty", "-echo")
		cmd.Stdin = in
		if err := cmd.Run(); err == nil {
			defer restoreEcho(in)
		}
	}
	reader := bufio.NewReader(in)
	line, err := reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", err
	}
	writeLine(out)
	return strings.TrimRight(line, "\r\n"), nil
}

func restoreEcho(in *os.File) {
	cmd := exec.Command("stty", "echo")
	cmd.Stdin = in
	_ = cmd.Run()
}
