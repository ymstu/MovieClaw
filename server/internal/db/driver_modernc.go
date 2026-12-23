//go:build !sqlite_mattn

package db

import (
	"fmt"
	"net/url"
	"strings"

	_ "modernc.org/sqlite"
)

const driverName = "sqlite"

// buildDSN configures modernc.org/sqlite pragmas per connection.
func buildDSN(path string, cacheMB int) string {
	escaped := strings.ReplaceAll(path, "?", "%3F")
	escaped = strings.ReplaceAll(escaped, "#", "%23")
	pragmas := []string{
		"_pragma=journal_mode(WAL)",
		"_pragma=busy_timeout(5000)",
		"_pragma=foreign_keys(ON)",
		"_pragma=synchronous(NORMAL)",
		"_txlock=immediate",
		fmt.Sprintf("_pragma=cache_size(%d)", -cacheMB*1024),
	}
	_ = url.PathEscape
	return "file:" + escaped + "?" + strings.Join(pragmas, "&")
}
