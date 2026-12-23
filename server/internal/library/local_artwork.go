package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
)

var localArtworkExts = []string{".jpg", ".jpeg", ".png", ".webp"}

type localArtworkRule struct {
	suffixes []string
	dirNames []string
}

// localArtworkRules mirrors the Kodi/Jellyfin naming convention in
// services/library/artwork.py.
var localArtworkRules = map[string]localArtworkRule{
	"poster": {
		suffixes: []string{"", "-poster", "-folder", "-cover", "-default", "-movie"},
		dirNames: []string{"poster", "folder", "cover", "default", "movie"},
	},
	"fanart": {
		suffixes: []string{"-fanart", "-backdrop"},
		dirNames: []string{"fanart", "backdrop", "background"},
	},
}

type localArtworkRow struct {
	path      string
	container string
}

// LocalItemArtwork resolves the local poster/fanart file in the item's entry
// directories, mirroring services/library/items.py local_item_artwork. An empty
// path with nil error means no local artwork was found.
func (s *Service) LocalItemArtwork(ctx context.Context, libraryID, itemID int64, kind string) (string, error) {
	if _, ok := localArtworkRules[kind]; !ok {
		return "", nil
	}
	var itemKind, title string
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT kind, title FROM media_item WHERE id = ?`, itemID).Scan(&itemKind, &title)
	if err == sql.ErrNoRows {
		return "", apperr.NotFound("errors.library.itemRemoved", nil)
	}
	if err != nil {
		return "", err
	}
	var rootsRaw sql.NullString
	err = s.DB.SQL.QueryRowContext(ctx, `SELECT root_paths FROM library WHERE id = ?`, libraryID).Scan(&rootsRaw)
	if err == sql.ErrNoRows {
		return "", apperr.NotFound("errors.library.configMissing", map[string]any{"id": libraryID})
	}
	if err != nil {
		return "", err
	}
	var roots []string
	if rootsRaw.Valid && strings.TrimSpace(rootsRaw.String) != "" {
		_ = json.Unmarshal([]byte(rootsRaw.String), &roots)
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT file_path, container FROM library_file
WHERE library_id = ? AND media_item_id = ?
ORDER BY season_number, episode_number, id`, libraryID, itemID)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	var files []localArtworkRow
	for rows.Next() {
		var r localArtworkRow
		var container sql.NullString
		if err := rows.Scan(&r.path, &container); err != nil {
			return "", err
		}
		r.path = filepath.Clean(r.path)
		if container.Valid {
			r.container = container.String
		}
		files = append(files, r)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", apperr.NotFound("errors.library.itemHasNoFiles", map[string]any{"title": title})
	}
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.path)
	}
	var entryDirs []string
	seenEntry := map[string]bool{}
	for _, f := range files {
		entry := localEntryDirOf(roots, f.path)
		if entry == "" && (f.container == "bluray" || f.container == "dvd") {
			entry = f.path
		}
		if entry != "" && !seenEntry[entry] {
			seenEntry[entry] = true
			entryDirs = append(entryDirs, entry)
		}
	}
	if len(entryDirs) == 0 {
		for _, p := range paths {
			parent := filepath.Dir(p)
			if !seenEntry[parent] {
				seenEntry[parent] = true
				entryDirs = append(entryDirs, parent)
			}
		}
	}
	cache := map[string]map[string]string{}
	for _, entry := range entryDirs {
		info, err := os.Stat(entry)
		if err != nil || !info.IsDir() {
			continue
		}
		if found := findLocalArtwork(entry, kind, paths, itemKind, cache); found != "" {
			return found, nil
		}
	}
	return "", nil
}

// EntryDirOf exposes entry directory resolution to API detail views.
func EntryDirOf(roots []string, filePath string) string {
	return localEntryDirOf(roots, filePath)
}

// localEntryDirOf returns the entry directory of a file for the first root
// containing it, or "" when it has none / is outside every root.
func localEntryDirOf(roots []string, filePath string) string {
	filePath = filepath.Clean(filePath)
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		root = filepath.Clean(root)
		if !pathUnderRoot(filePath, root) {
			continue
		}
		dirs := entryDirs(root, filePath)
		if len(dirs) > 0 {
			return dirs[0]
		}
		return ""
	}
	return ""
}

func localArtworkListing(dir string, cache map[string]map[string]string) map[string]string {
	if cached, ok := cache[dir]; ok {
		return cached
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		cache[dir] = nil
		return nil
	}
	names := map[string]string{}
	for _, entry := range entries {
		full := filepath.Join(dir, entry.Name())
		info, err := os.Stat(full)
		if err != nil || info.IsDir() {
			continue
		}
		names[strings.ToLower(entry.Name())] = full
	}
	cache[dir] = names
	return names
}

func localArtworkOwned(entryDir string, ownFiles []string, cache map[string]map[string]string) bool {
	listing := localArtworkListing(entryDir, cache)
	if listing == nil {
		return false
	}
	own := map[string]bool{}
	entryClean := filepath.Clean(entryDir)
	for _, p := range ownFiles {
		if filepath.Dir(p) == entryClean {
			own[strings.ToLower(filepath.Base(p))] = true
		}
	}
	for name := range listing {
		if own[name] {
			continue
		}
		if scanVideoExts[strings.ToLower(filepath.Ext(name))] {
			return false
		}
	}
	return true
}

func findLocalArtwork(entryDir, kind string, ownFiles []string, mediaKind string, cache map[string]map[string]string) string {
	rule, ok := localArtworkRules[kind]
	if !ok {
		return ""
	}
	suffixes := rule.suffixes
	if mediaKind == "tv" && kind == "poster" {
		suffixes = nil
	}
	for _, video := range ownFiles {
		if len(suffixes) == 0 {
			break
		}
		listing := localArtworkListing(filepath.Dir(video), cache)
		if len(listing) == 0 {
			continue
		}
		base := filepath.Base(video)
		stem := strings.ToLower(strings.TrimSuffix(base, filepath.Ext(base)))
		for _, suffix := range suffixes {
			for _, ext := range localArtworkExts {
				if found, ok := listing[stem+suffix+ext]; ok {
					return found
				}
			}
		}
	}
	listing := localArtworkListing(entryDir, cache)
	if len(listing) == 0 || !localArtworkOwned(entryDir, ownFiles, cache) {
		return ""
	}
	for _, name := range rule.dirNames {
		for _, ext := range localArtworkExts {
			if found, ok := listing[name+ext]; ok {
				return found
			}
		}
	}
	return ""
}
