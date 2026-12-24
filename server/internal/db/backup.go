package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ReadAlembicRevision reads the single alembic_version row from a SQLite file.
func ReadAlembicRevision(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	if _, err := os.Stat(path); err != nil {
		return "", false
	}
	handle, err := sql.Open(driverName, "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return "", false
	}
	defer func() { _ = handle.Close() }()
	rows, err := handle.Query("SELECT version_num FROM alembic_version")
	if err != nil {
		return "", false
	}
	defer func() { _ = rows.Close() }()
	var versions []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return "", false
		}
		versions = append(versions, v)
	}
	if rows.Err() != nil || len(versions) != 1 {
		return "", false
	}
	return versions[0], true
}

// BackupSQLite writes a consistent snapshot of srcPath to dstPath using
// SQLite's VACUUM INTO (includes committed WAL transactions).
func BackupSQLite(ctx context.Context, srcPath, dstPath string) error {
	if srcPath == "" || dstPath == "" {
		return errors.New("empty sqlite path")
	}
	if _, err := os.Stat(srcPath); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	_ = os.Remove(dstPath)
	handle, err := sql.Open(driverName, "file:"+srcPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer func() { _ = handle.Close() }()
	quoted := strings.ReplaceAll(dstPath, "'", "''")
	if _, err := handle.ExecContext(ctx, "VACUUM INTO '"+quoted+"'"); err != nil {
		_ = os.Remove(dstPath)
		return err
	}
	return nil
}

// ValidateSQLiteBackup verifies quick_check and returns the backup's alembic
// revision. revision may be empty when the caller does not care.
func ValidateSQLiteBackup(path string) (string, error) {
	handle, err := sql.Open(driverName, "file:"+path+"?mode=ro")
	if err != nil {
		return "", err
	}
	defer func() { _ = handle.Close() }()
	var check string
	if err := handle.QueryRow("PRAGMA quick_check").Scan(&check); err != nil {
		return "", err
	}
	if !strings.EqualFold(strings.TrimSpace(check), "ok") {
		return "", fmt.Errorf("quick_check failed: %s", check)
	}
	var rev string
	if err := handle.QueryRow("SELECT version_num FROM alembic_version").Scan(&rev); err != nil {
		return "", err
	}
	return rev, nil
}

// RestoreSQLite replaces dbPath with backupPath. The caller must ensure no
// process has the database open (the restore runs after graceful shutdown).
func RestoreSQLite(backupPath, dbPath string) error {
	if _, err := ValidateSQLiteBackup(backupPath); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return err
	}
	tmp := dbPath + ".restore.tmp"
	src, err := os.Open(backupPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := dst.Sync(); err != nil {
		_ = dst.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(dbPath + suffix); err != nil && !os.IsNotExist(err) {
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, dbPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
