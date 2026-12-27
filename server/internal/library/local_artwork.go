package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
)

// localArtworkNames mirrors Emby's LocalImageProvider naming rules. poster uses
// VideoImageFileNames; logo/thumb follow Emby's AddImage order; fanart has its
// own ordered backdrop lookup below.
var localArtworkNames = map[string][]string{
	"poster":      {"poster", "folder", "cover", "default", "movie"},
	"logo":        {"logo", "clearlogo"},
	"thumb":       {"landscape", "thumb"},
	"fanart":      nil,
	"extrafanart": nil,
}

type localArtworkRow struct {
	path      string
	container string
}

type localImageEntry struct {
	path  string
	isDir bool
	size  int64
}

type localImageListing struct {
	files map[string]localImageEntry
	dirs  map[string]localImageEntry
}

func (l *localImageListing) lookup(base string) string {
	if l == nil {
		return ""
	}
	base = strings.ToLower(base)
	for _, ext := range embyImageExts {
		if e, ok := l.files[base+ext]; ok && !e.isDir && e.size > 0 {
			return e.path
		}
	}
	return ""
}

func (l *localImageListing) findDir(name string) string {
	if l == nil {
		return ""
	}
	if e, ok := l.dirs[strings.ToLower(name)]; ok && e.isDir {
		return e.path
	}
	return ""
}

// LocalItemArtwork resolves the first local artwork file for an item, mirroring
// Emby's LocalImageProvider. Supported kinds are poster, fanart, thumb and logo.
// An empty path with nil error means no local artwork was found.
func (s *Service) LocalItemArtwork(ctx context.Context, libraryID, itemID int64, kind string) (string, error) {
	paths, err := s.LocalItemArtworks(ctx, libraryID, itemID, kind)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

// LocalItemArtworks resolves all local artwork candidates for an item in Emby
// order (poster primary, logo, thumb, backdrops including numbered/extrafanart).
func (s *Service) LocalItemArtworks(ctx context.Context, libraryID, itemID int64, kind string) ([]string, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if _, ok := localArtworkNames[kind]; !ok {
		return nil, nil
	}
	var itemKind, title string
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT kind, title FROM media_item WHERE id = ?`, itemID).Scan(&itemKind, &title)
	if err == sql.ErrNoRows {
		return nil, apperr.NotFound("errors.library.itemRemoved", nil)
	}
	if err != nil {
		return nil, err
	}
	var rootsRaw sql.NullString
	err = s.DB.SQL.QueryRowContext(ctx, `SELECT root_paths FROM library WHERE id = ?`, libraryID).Scan(&rootsRaw)
	if err == sql.ErrNoRows {
		return nil, apperr.NotFound("errors.library.configMissing", map[string]any{"id": libraryID})
	}
	if err != nil {
		return nil, err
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
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var files []localArtworkRow
	for rows.Next() {
		var r localArtworkRow
		var container sql.NullString
		if err := rows.Scan(&r.path, &container); err != nil {
			return nil, err
		}
		r.path = filepath.Clean(r.path)
		if container.Valid {
			r.container = container.String
		}
		files = append(files, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, apperr.NotFound("errors.library.itemHasNoFiles", map[string]any{"title": title})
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
	cache := map[string]*localImageListing{}
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		if info, err := os.Stat(p); err != nil || info.IsDir() || info.Size() <= 0 {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, entry := range entryDirs {
		info, err := os.Stat(entry)
		if err != nil || !info.IsDir() {
			continue
		}
		for _, found := range findLocalArtworks(entry, kind, paths, itemKind, roots, cache) {
			add(found)
		}
	}
	return out, nil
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

func localImageListingFor(dir string, cache map[string]*localImageListing) *localImageListing {
	if cached, ok := cache[dir]; ok {
		return cached
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		cache[dir] = nil
		return nil
	}
	listing := &localImageListing{files: map[string]localImageEntry{}, dirs: map[string]localImageEntry{}}
	for _, entry := range entries {
		full := filepath.Join(dir, entry.Name())
		info, err := os.Stat(full)
		if err != nil {
			continue
		}
		key := strings.ToLower(entry.Name())
		if info.IsDir() {
			listing.dirs[key] = localImageEntry{path: full, isDir: true}
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		listing.files[key] = localImageEntry{path: full, size: info.Size()}
	}
	cache[dir] = listing
	return listing
}

func localVideoStem(video string) string {
	base := filepath.Base(video)
	return strings.ToLower(strings.TrimSuffix(base, filepath.Ext(base)))
}

func localVideoIsDisc(container string) bool {
	switch strings.ToLower(strings.TrimSpace(container)) {
	case "bluray", "dvd", "iso":
		return true
	}
	return false
}

// localVideoEntries returns the video files that are not disc containers. Disc
// entries are represented by their directory and do not have a file stem.
func localArtworkVideos(ownFiles []string, entryDir string) []string {
	var out []string
	for _, p := range ownFiles {
		ext := strings.ToLower(filepath.Ext(p))
		if !scanVideoExts[ext] || ext == ".strm" {
			continue
		}
		if entryDir != "" && !pathUnderRoot(p, entryDir) {
			continue
		}
		out = append(out, p)
	}
	return out
}

func findLocalArtworks(entryDir, kind string, ownFiles []string, mediaKind string, roots []string, cache map[string]*localImageListing) []string {
	if _, ok := localArtworkNames[kind]; !ok {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	videos := localArtworkVideos(ownFiles, entryDir)
	// TV series posters are show-level only: episode sidecars never become the
	// series poster. Fanart still accepts episode sidecars (existing contract).
	allowVideoSidecar := mediaKind != "tv" || kind != "poster"

	switch kind {
	case "poster":
		if allowVideoSidecar {
			// Exact stem first, then every {stem}-{name}, then directory names.
			for _, video := range videos {
				listing := localImageListingFor(filepath.Dir(video), cache)
				add(listing.lookup(localVideoStem(video)))
			}
			for _, video := range videos {
				listing := localImageListingFor(filepath.Dir(video), cache)
				stem := localVideoStem(video)
				for _, name := range localArtworkNames["poster"] {
					add(listing.lookup(stem + "-" + name))
				}
			}
		}
		dirNames := localArtworkNames["poster"]
		if mediaKind == "tv" {
			// Emby's SeriesImageFileNames.
			dirNames = []string{"poster", "folder", "cover", "default", "show"}
		}
		for _, dir := range localArtworkDirectories(entryDir, videos) {
			if localIsInMixedFolder(dir, roots) {
				continue
			}
			listing := localImageListingFor(dir, cache)
			for _, name := range dirNames {
				add(listing.lookup(name))
			}
		}
	case "logo", "thumb":
		if allowVideoSidecar {
			for _, video := range videos {
				dir := filepath.Dir(video)
				listing := localImageListingFor(dir, cache)
				stem := localVideoStem(video)
				mixed := localIsInMixedFolder(dir, roots)
				for _, name := range localArtworkNames[kind] {
					before := len(out)
					add(listing.lookup(stem + "-" + name))
					if !mixed {
						add(listing.lookup(name))
					}
					if len(out) > before {
						break
					}
				}
			}
		}
		if kind == "thumb" {
			for _, dir := range localArtworkDirectories(entryDir, videos) {
				if localIsInMixedFolder(dir, roots) {
					continue
				}
				listing := localImageListingFor(dir, cache)
				for _, name := range localArtworkNames["thumb"] {
					add(listing.lookup(name))
				}
			}
		}
	case "extrafanart":
		for _, dir := range localArtworkDirectories(entryDir, videos) {
			addLocalExtraFanart(dir, cache, add)
		}
	case "fanart":
		for _, video := range videos {
			dir := filepath.Dir(video)
			listing := localImageListingFor(dir, cache)
			mixed := localIsInMixedFolder(dir, roots)
			stem := localVideoStem(video)
			addBackdropGroup := func(first, subsequent string) {
				add(listing.lookup(stem + "-" + first))
				addNumbered := func(prefix string) {
					misses := 0
					for i := 1; i <= 20; i++ {
						p := listing.lookup(prefix + strconvItoa(i))
						if p == "" {
							misses++
							if misses >= 3 {
								break
							}
							continue
						}
						misses = 0
						add(p)
					}
				}
				addNumbered(stem + "-" + subsequent)
				if !mixed {
					add(listing.lookup(first))
					addNumbered(subsequent)
				}
			}
			// Emby's first AddImage call uses imagePrefix + stem + "-fanart"
			// (i.e. {stem}-{stem}-fanart); keep it for fidelity.
			add(listing.lookup(stem + "-" + stem + "-fanart"))
			if !mixed {
				add(listing.lookup(stem + "-fanart"))
			}
			addBackdropGroup("fanart", "fanart-")
			addBackdropGroup("background", "background-")
			addBackdropGroup("art", "art-")
			addLocalExtraFanart(dir, cache, add)
			addBackdropGroup("backdrop", "backdrop")
		}
		// Directory-level backdrops only when the directory belongs to the item.
		// The video's own directory was already covered above; this adds the
		// entry directory for multi-directory items (e.g. TV shows) and discs.
		for _, dir := range localArtworkDirectories(entryDir, videos) {
			if localIsInMixedFolder(dir, roots) {
				continue
			}
			listing := localImageListingFor(dir, cache)
			for _, group := range []struct{ first, subsequent string }{
				{"fanart", "fanart-"},
				{"background", "background-"},
				{"art", "art-"},
				{"backdrop", "backdrop"},
			} {
				add(listing.lookup(group.first))
				misses := 0
				for i := 1; i <= 20; i++ {
					p := listing.lookup(group.subsequent + strconvItoa(i))
					if p == "" {
						misses++
						if misses >= 3 {
							break
						}
						continue
					}
					misses = 0
					add(p)
				}
			}
		}
	}
	return out
}

// addLocalExtraFanart appends image files inside dir/extrafanart in file-name
// order. Non-image files and empty files are ignored.
func addLocalExtraFanart(dir string, cache map[string]*localImageListing, add func(string)) {
	listing := localImageListingFor(dir, cache)
	extra := listing.findDir("extrafanart")
	if extra == "" {
		return
	}
	extListing := localImageListingFor(extra, cache)
	if extListing == nil {
		return
	}
	var names []string
	for name, e := range extListing.files {
		if e.size <= 0 || e.isDir {
			continue
		}
		ext := strings.ToLower(filepath.Ext(name))
		if !embyImageExtSet[ext] {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		add(extListing.files[name].path)
	}
}

var embyImageExtSet = func() map[string]bool {
	out := map[string]bool{}
	for _, ext := range embyImageExts {
		out[ext] = true
	}
	return out
}()

func localArtworkDirectories(entryDir string, videos []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(dir string) {
		if dir != "" && !seen[dir] {
			seen[dir] = true
			out = append(out, dir)
		}
	}
	if entryDir != "" {
		if info, err := os.Stat(entryDir); err == nil && info.IsDir() {
			add(entryDir)
		}
	}
	for _, v := range videos {
		add(filepath.Dir(v))
	}
	return out
}

func strconvItoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}
