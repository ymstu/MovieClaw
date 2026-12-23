package library

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// MediaShare mirrors the media_share table row for item shares.
type MediaShare struct {
	ID                int64
	Slug              string
	MediaItemID       *int64
	CollectionID      *int64
	LibraryID         *int64
	CreatedByMemberID int64
	PasswordEncrypted *string
	PasswordVersion   int
	ExpiresAt         time.Time
	RevokedAt         *time.Time
	ViewCount         int
	LastAccessedAt    *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

const mediaShareColumns = `id, slug, media_item_id, collection_id, library_id,
	created_by_member_id, password_encrypted, password_version, expires_at,
	revoked_at, view_count, last_accessed_at, created_at, updated_at`

func scanMediaShare(scanner interface{ Scan(...any) error }) (*MediaShare, error) {
	var row MediaShare
	var mediaItemID, collectionID, libraryID sql.NullInt64
	var passwordEncrypted, revokedAt, lastAccessedAt sql.NullString
	var expiresAt, createdAt, updatedAt string
	if err := scanner.Scan(
		&row.ID, &row.Slug, &mediaItemID, &collectionID, &libraryID,
		&row.CreatedByMemberID, &passwordEncrypted, &row.PasswordVersion, &expiresAt,
		&revokedAt, &row.ViewCount, &lastAccessedAt, &createdAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	row.MediaItemID = shareNullInt64(mediaItemID)
	row.CollectionID = shareNullInt64(collectionID)
	row.LibraryID = shareNullInt64(libraryID)
	if passwordEncrypted.Valid {
		v := passwordEncrypted.String
		row.PasswordEncrypted = &v
	}
	expires, err := settings.ParseDBTime(expiresAt)
	if err != nil {
		return nil, err
	}
	row.ExpiresAt = expires
	created, err := settings.ParseDBTime(createdAt)
	if err != nil {
		return nil, err
	}
	row.CreatedAt = created
	updated, err := settings.ParseDBTime(updatedAt)
	if err != nil {
		return nil, err
	}
	row.UpdatedAt = updated
	if revokedAt.Valid && strings.TrimSpace(revokedAt.String) != "" {
		t, err := settings.ParseDBTime(revokedAt.String)
		if err != nil {
			return nil, err
		}
		row.RevokedAt = &t
	}
	if lastAccessedAt.Valid && strings.TrimSpace(lastAccessedAt.String) != "" {
		t, err := settings.ParseDBTime(lastAccessedAt.String)
		if err != nil {
			return nil, err
		}
		row.LastAccessedAt = &t
	}
	return &row, nil
}

func shareNullInt64(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

func mediaShareActive(row *MediaShare, now time.Time) bool {
	return row.RevokedAt == nil && row.ExpiresAt.After(now)
}

func newShareSlug() (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// ActiveItemShare returns the active share for a media item, if any.
func (s *Service) ActiveItemShare(ctx context.Context, mediaItemID int64) (*MediaShare, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT `+mediaShareColumns+`
FROM media_share
WHERE media_item_id = ? AND revoked_at IS NULL
ORDER BY id DESC`, mediaItemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	now := time.Now().UTC()
	for rows.Next() {
		row, err := scanMediaShare(rows)
		if err != nil {
			return nil, err
		}
		if mediaShareActive(row, now) {
			return row, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nil, nil
}

// ActiveCollectionShare returns the active share for a collection, if any.
func (s *Service) ActiveCollectionShare(ctx context.Context, collectionID int64) (*MediaShare, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT `+mediaShareColumns+`
FROM media_share
WHERE collection_id = ? AND revoked_at IS NULL
ORDER BY id DESC`, collectionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	now := time.Now().UTC()
	for rows.Next() {
		row, err := scanMediaShare(rows)
		if err != nil {
			return nil, err
		}
		if mediaShareActive(row, now) {
			return row, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nil, nil
}

// ListActiveShares returns every active share, newest first.
func (s *Service) ListActiveShares(ctx context.Context) ([]*MediaShare, error) {
	now := settings.FormatDBTime(time.Now().UTC())
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT `+mediaShareColumns+`
FROM media_share
WHERE revoked_at IS NULL AND expires_at > ?
ORDER BY id DESC`, now)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*MediaShare
	for rows.Next() {
		row, err := scanMediaShare(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func shareArg(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func (s *Service) insertShare(ctx context.Context, mediaItemID, collectionID, libraryID *int64, expiresInDays int, passwordEncrypted *string, createdByMemberID int64) (*MediaShare, error) {
	slug, err := newShareSlug()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	expires := now.Add(time.Duration(expiresInDays) * 24 * time.Hour)
	nowStr := settings.FormatDBTime(now)
	var password any
	if passwordEncrypted != nil {
		password = *passwordEncrypted
	}
	res, err := s.DB.SQL.ExecContext(ctx, `
INSERT INTO media_share (
  slug, media_item_id, collection_id, library_id, created_by_member_id, password_encrypted,
  password_version, expires_at, view_count, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, 1, ?, 0, ?, ?)`,
		slug, shareArg(mediaItemID), shareArg(collectionID), shareArg(libraryID), createdByMemberID, password,
		settings.FormatDBTime(expires), nowStr, nowStr)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return s.ShareByID(ctx, id)
}

// CreateItemShare creates a share for a media item unless an active one exists.
func (s *Service) CreateItemShare(ctx context.Context, libraryID, mediaItemID int64, expiresInDays int, passwordEncrypted *string, createdByMemberID int64) (*MediaShare, bool, error) {
	existing, err := s.ActiveItemShare(ctx, mediaItemID)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		return existing, false, nil
	}
	row, err := s.insertShare(ctx, &mediaItemID, nil, &libraryID, expiresInDays, passwordEncrypted, createdByMemberID)
	if err != nil {
		return nil, false, err
	}
	return row, true, nil
}

// CreateCollectionShare creates a share for a collection unless an active one exists.
func (s *Service) CreateCollectionShare(ctx context.Context, collectionID int64, libraryID *int64, expiresInDays int, passwordEncrypted *string, createdByMemberID int64) (*MediaShare, bool, error) {
	existing, err := s.ActiveCollectionShare(ctx, collectionID)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		return existing, false, nil
	}
	row, err := s.insertShare(ctx, nil, &collectionID, libraryID, expiresInDays, passwordEncrypted, createdByMemberID)
	if err != nil {
		return nil, false, err
	}
	return row, true, nil
}

// ShareByID returns a share row by primary key, or nil when missing.
func (s *Service) ShareByID(ctx context.Context, id int64) (*MediaShare, error) {
	row := s.DB.SQL.QueryRowContext(ctx, `SELECT `+mediaShareColumns+` FROM media_share WHERE id = ?`, id)
	share, err := scanMediaShare(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return share, err
}

// ShareBySlug returns a share row by slug, or nil when missing.
func (s *Service) ShareBySlug(ctx context.Context, slug string) (*MediaShare, error) {
	row := s.DB.SQL.QueryRowContext(ctx, `SELECT `+mediaShareColumns+` FROM media_share WHERE slug = ?`, slug)
	share, err := scanMediaShare(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return share, err
}

// TouchShareView increments view_count and records the last access time.
func (s *Service) TouchShareView(ctx context.Context, id int64) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, `
UPDATE media_share
SET view_count = view_count + 1, last_accessed_at = ?, updated_at = ?
WHERE id = ?`, now, now, id)
	return err
}

// RevokeShare marks a share revoked and bumps the password version. It is
// idempotent: an already revoked share is left untouched.
func (s *Service) RevokeShare(ctx context.Context, id int64) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, `
UPDATE media_share
SET revoked_at = ?, password_version = password_version + 1, updated_at = ?
WHERE id = ? AND revoked_at IS NULL`, now, now, id)
	return err
}
