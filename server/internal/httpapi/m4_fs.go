package httpapi

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
)

type fsEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type fsBrowseView struct {
	Path    string    `json:"path"`
	Parent  *string   `json:"parent"`
	Entries []fsEntry `json:"entries"`
}

func (a *App) registerM4FSRoutes(r chi.Router) {
	r.Get("/api/v1/fs/browse", a.handleFSBrowse)
}

// handleFSBrowse mirrors services/fs browse: list only visible subdirectories
// of a server directory for the directory picker. Read-only; hidden entries
// and files are omitted.
func (a *App) handleFSBrowse(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	raw := r.URL.Query().Get("path")
	if raw == "" {
		raw = "/"
	}
	expanded := expandTilde(raw)
	if !filepath.IsAbs(expanded) {
		writeAppError(w, r, locale, apperr.BadRequest("errors.fs.absolutePathRequired", map[string]any{"path": expanded}))
		return
	}
	// filepath.Clean also collapses a leading "//" to "/", matching the
	// reference route's POSIX normpath handling.
	target := filepath.Clean(expanded)
	info, err := os.Stat(target)
	if err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.fs.directoryMissing", map[string]any{"path": target}))
		return
	}
	if !info.IsDir() {
		writeAppError(w, r, locale, apperr.BadRequest("errors.fs.notDirectory", map[string]any{"path": target}))
		return
	}

	dirEntries, err := os.ReadDir(target)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			writeAppError(w, r, locale, apperr.BadRequest("errors.fs.directoryForbidden", map[string]any{"path": target}))
			return
		}
		writeAppError(w, r, locale, err)
		return
	}
	entries := make([]fsEntry, 0, len(dirEntries))
	for _, entry := range dirEntries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(target, name)
		// Follow symlinks like the reference implementation; skip entries
		// whose stat fails (broken link, permission denied).
		child, err := os.Stat(full)
		if err != nil || !child.IsDir() {
			continue
		}
		entries = append(entries, fsEntry{Name: name, Path: full})
	}
	sort.Slice(entries, func(i, j int) bool {
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	var parent *string
	if p := filepath.Dir(target); p != target {
		parent = &p
	}
	writeOK(w, fsBrowseView{Path: target, Parent: parent, Entries: entries}, "success")
}

func expandTilde(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if path == "~" {
		return home
	}
	return home + path[1:]
}
