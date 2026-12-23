//go:build sqlite_mattn

package db

import (
	"fmt"
	"net/url"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

const driverName = "sqlite3"

// buildDSN configures mattn/go-sqlite3 pragmas per connection. Build with
// -tags "sqlite_mattn sqlite_fts5" so the bundled SQLite includes FTS5.
func buildDSN(path string, cacheMB int) string {
	escaped := strings.ReplaceAll(path, "?", "%3F")
	escaped = strings.ReplaceAll(escaped, "#", "%23")
	q := url.Values{}
	q.Set("_journal_mode", "WAL")
	q.Set("_busy_timeout", "5000")
	q.Set("_foreign_keys", "on")
	q.Set("_synchronous", "NORMAL")
	q.Set("_cache_size", fmt.Sprintf("%d", -cacheMB*1024))
	q.Set("_txlock", "immediate")
	return "file:" + escaped + "?" + q.Encode()
}
