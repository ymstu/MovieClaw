// Package settings reads and writes app_setting rows with Python-compatible
// JSON serialization, secret-field encryption and timestamp formatting.
package settings

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/db"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
)

// Namespaces used by M0.
const (
	NSAdmin    = "auth.admin"
	NSLocale   = "auth.locale"
	NSSession  = "auth.session"
	NSJellyfin = "jellyfin.compat"
	NSHostKey  = "app.server.host_key"
)

// Store is the settings persistence facade.
type Store struct {
	DB   *db.DB
	Box  *cryptox.SecretBox
	keys sync.Mutex
}

// New creates a Store.
func New(database *db.DB, box *cryptox.SecretBox) *Store {
	return &Store{DB: database, Box: box}
}

// AdminAccount mirrors AdminAccountSetting (field order matters for JSON).
type AdminAccount struct {
	Username     string `json:"username"`
	PasswordHash string `json:"password_hash"`
	Nickname     string `json:"nickname"`
	CreatedAt    string `json:"created_at"`
}

// SessionSecret mirrors SessionSecretSetting.
type SessionSecret struct {
	Secret string `json:"secret"`
}

// AdminLocale mirrors AdminLocaleSetting.
type AdminLocale struct {
	LastLocale *string `json:"last_locale"`
}

// JellyfinCompat mirrors JellyfinCompatSetting.
type JellyfinCompat struct {
	Enabled            bool   `json:"enabled"`
	ServerID           string `json:"server_id"`
	PublishedServerURL string `json:"published_server_url"`
	ServerName         string `json:"server_name"`
}

// HostKey mirrors HostKeySetting (private_key is encrypted at rest).
type HostKey struct {
	PrivateKey string `json:"private_key"`
}

// GetRaw returns the stored value_json for namespace.
func (s *Store) GetRaw(ctx context.Context, namespace string) (string, bool, error) {
	var raw string
	err := s.DB.SQL.QueryRowContext(ctx,
		"SELECT value_json FROM app_setting WHERE namespace = ?", namespace,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return raw, true, nil
}

// SetRaw upserts namespace with Python-formatted JSON. created_at/updated_at
// use the same naive UTC microsecond format as SQLAlchemy.
func (s *Store) SetRaw(ctx context.Context, namespace, valueJSON string) error {
	now := FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, `
INSERT INTO app_setting (created_at, updated_at, namespace, value_json)
VALUES (?, ?, ?, ?)
ON CONFLICT(namespace) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at
`, now, now, namespace, valueJSON)
	return err
}

// Delete removes a namespace.
func (s *Store) Delete(ctx context.Context, namespace string) error {
	_, err := s.DB.SQL.ExecContext(ctx, "DELETE FROM app_setting WHERE namespace = ?", namespace)
	return err
}

// FormatDBTime formats a UTC time like SQLAlchemy's SQLite DATETIME storage.
func FormatDBTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000")
}

// ParseDBTime parses SQLAlchemy naive UTC timestamps.
func ParseDBTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05.999999999",
		time.RFC3339Nano,
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid datetime %q", raw)
}

// FormatAPITime serializes a DB timestamp as UTC ISO with +00:00, omitting
// microseconds when zero, matching Pydantic's datetime JSON output.
func FormatAPITime(t time.Time) string {
	t = t.UTC()
	if t.Nanosecond()/1000 == 0 {
		return t.Format("2006-01-02T15:04:05") + "+00:00"
	}
	return t.Format("2006-01-02T15:04:05.000000") + "+00:00"
}

func (s *Store) getJSON(ctx context.Context, namespace string, out any) (bool, error) {
	raw, ok, err := s.GetRaw(ctx, namespace)
	if err != nil || !ok {
		return ok, err
	}
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		return true, fmt.Errorf("decode setting %s: %w", namespace, err)
	}
	return true, nil
}

func (s *Store) setJSON(ctx context.Context, namespace string, value any) error {
	raw, err := pyjson.Spaced(value)
	if err != nil {
		return err
	}
	return s.SetRaw(ctx, namespace, string(raw))
}

// GetAdmin reads auth.admin fresh from the database.
func (s *Store) GetAdmin(ctx context.Context) (AdminAccount, error) {
	var account AdminAccount
	ok, err := s.getJSON(ctx, NSAdmin, &account)
	if err != nil {
		return AdminAccount{}, err
	}
	if !ok {
		return AdminAccount{}, nil
	}
	return account, nil
}

// SaveAdmin writes auth.admin.
func (s *Store) SaveAdmin(ctx context.Context, account AdminAccount) error {
	return s.setJSON(ctx, NSAdmin, account)
}

// GetSessionSecret returns the plaintext signing secret, generating and
// encrypting one on first use.
func (s *Store) GetSessionSecret(ctx context.Context) (string, error) {
	s.keys.Lock()
	defer s.keys.Unlock()
	var setting SessionSecret
	ok, err := s.getJSON(ctx, NSSession, &setting)
	if err != nil {
		return "", err
	}
	if ok && setting.Secret != "" {
		plain, err := s.Box.Decrypt(setting.Secret)
		if err != nil {
			return "", err
		}
		if plain != "" {
			return plain, nil
		}
	}
	secret, err := TokenURLSafe(48)
	if err != nil {
		return "", err
	}
	encrypted, err := s.Box.Encrypt(secret)
	if err != nil {
		return "", err
	}
	if err := s.setJSON(ctx, NSSession, SessionSecret{Secret: encrypted}); err != nil {
		return "", err
	}
	return secret, nil
}

// RotateSessionSecret replaces the signing secret.
func (s *Store) RotateSessionSecret(ctx context.Context) error {
	secret, err := TokenURLSafe(48)
	if err != nil {
		return err
	}
	encrypted, err := s.Box.Encrypt(secret)
	if err != nil {
		return err
	}
	return s.setJSON(ctx, NSSession, SessionSecret{Secret: encrypted})
}

// GetAdminLocale reads auth.locale.
func (s *Store) GetAdminLocale(ctx context.Context) (AdminLocale, error) {
	var locale AdminLocale
	if _, err := s.getJSON(ctx, NSLocale, &locale); err != nil {
		return AdminLocale{}, err
	}
	return locale, nil
}

// SetAdminLocale writes auth.locale.
func (s *Store) SetAdminLocale(ctx context.Context, locale string) error {
	return s.setJSON(ctx, NSLocale, AdminLocale{LastLocale: &locale})
}

// GetJellyfinCompat reads jellyfin.compat, generating a persistent server_id
// when absent.
func (s *Store) GetJellyfinCompat(ctx context.Context) (JellyfinCompat, error) {
	setting := JellyfinCompat{
		Enabled:            true,
		ServerName:         "MovieClaw",
		PublishedServerURL: "",
	}
	ok, err := s.getJSON(ctx, NSJellyfin, &setting)
	if err != nil {
		return JellyfinCompat{}, err
	}
	if !ok {
		// Defaults match the Pydantic model.
		setting.Enabled = true
		setting.ServerName = "MovieClaw"
	}
	if setting.ServerName == "" {
		setting.ServerName = "MovieClaw"
	}
	if setting.ServerID == "" {
		buf := make([]byte, 16)
		if _, err := rand.Read(buf); err != nil {
			return JellyfinCompat{}, err
		}
		setting.ServerID = hex.EncodeToString(buf)
		if err := s.setJSON(ctx, NSJellyfin, setting); err != nil {
			return JellyfinCompat{}, err
		}
	}
	return setting, nil
}

// GetHostPrivateKey returns the Ed25519 private key, generating and storing
// one encrypted on first use.
func (s *Store) GetHostPrivateKey(ctx context.Context) (ed25519.PrivateKey, error) {
	s.keys.Lock()
	defer s.keys.Unlock()
	var setting HostKey
	_, err := s.getJSON(ctx, NSHostKey, &setting)
	if err != nil {
		return nil, err
	}
	if setting.PrivateKey != "" {
		plain, err := s.Box.Decrypt(setting.PrivateKey)
		if err != nil {
			return nil, err
		}
		raw, err := base64.StdEncoding.DecodeString(plain)
		if err != nil {
			return nil, fmt.Errorf("decode host private key: %w", err)
		}
		if len(raw) != ed25519.SeedSize {
			return nil, fmt.Errorf("host private key must be %d bytes, got %d", ed25519.SeedSize, len(raw))
		}
		return ed25519.NewKeyFromSeed(raw), nil
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	raw := priv.Seed()
	encrypted, err := s.Box.Encrypt(base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		return nil, err
	}
	if err := s.setJSON(ctx, NSHostKey, HostKey{PrivateKey: encrypted}); err != nil {
		return nil, err
	}
	return priv, nil
}

// TokenURLSafe mirrors secrets.token_urlsafe(nbytes).
func TokenURLSafe(nbytes int) (string, error) {
	buf := make([]byte, nbytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
