package httpapi

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const libraryCoverMaxPosters = 4

// libraryCoverRenderMu serializes collage rendering so concurrent UserViews and
// image requests do not render the same library cover more than once.
var libraryCoverRenderMu sync.Mutex

type libraryCoverAsset struct {
	Path string
	Key  string
}

func customCoverKey(path string, modTime time.Time) string {
	sum := md5.Sum([]byte(fmt.Sprintf("custom:%s:%d", path, modTime.UnixNano())))
	return hex.EncodeToString(sum[:])
}

func (a *App) libraryCoverDir() string {
	if a.Cfg.MetadataDir == "" {
		return ""
	}
	return filepath.Join(a.Cfg.MetadataDir, "library-covers")
}

// ensureLibraryCover returns the custom cover when present, otherwise a cached
// shelf collage of up to four recent local posters. The key doubles as the
// Jellyfin Primary image tag and the web cover ETag.
func (a *App) ensureLibraryCover(ctx context.Context, libraryID int64) (*libraryCoverAsset, error) {
	if p := a.customCoverPath(libraryID); p != "" {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			return &libraryCoverAsset{Path: p, Key: customCoverKey(p, info.ModTime())}, nil
		}
	}
	posters, err := a.selectLibraryCoverPosters(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	if len(posters) == 0 {
		a.dropLibraryCollages(libraryID, "")
		return nil, nil
	}
	key := coverPathsKey(posters)
	dir := a.libraryCoverDir()
	if dir == "" {
		return nil, nil
	}
	target := filepath.Join(dir, fmt.Sprintf("%d-%s.jpg", libraryID, key))
	if _, err := os.Stat(target); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err := renderLibraryCoverIfMissing(dir, target, posters); err != nil {
			return nil, nil
		}
	}
	a.dropLibraryCollages(libraryID, target)
	return &libraryCoverAsset{Path: target, Key: key}, nil
}

func renderLibraryCoverIfMissing(dir, target string, posters []string) error {
	libraryCoverRenderMu.Lock()
	defer libraryCoverRenderMu.Unlock()
	if _, err := os.Stat(target); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return renderCollectionCover(posters, target)
}

func (a *App) selectLibraryCoverPosters(ctx context.Context, libraryID int64) ([]string, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT md.poster_file, MAX(lf.created_at)
FROM media_metadata md
JOIN library_file lf ON lf.media_item_id = md.media_item_id
WHERE lf.library_id = ? AND lf.state = 'in_place'
  AND md.poster_file IS NOT NULL AND md.poster_file != ''
GROUP BY md.media_item_id, md.poster_file
ORDER BY MAX(lf.created_at) DESC, md.media_item_id DESC`, libraryID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type candidate struct {
		rel       string
		createdAt time.Time
	}
	var all []candidate
	for rows.Next() {
		var rel, created string
		if err := rows.Scan(&rel, &created); err != nil {
			return nil, err
		}
		t, _ := settings.ParseDBTime(created)
		all = append(all, candidate{rel: rel, createdAt: t})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	cutoff := libraryCoverDayCutoff()
	var before, today []string
	for _, row := range all {
		if !row.createdAt.IsZero() && !row.createdAt.Before(cutoff) {
			today = append(today, row.rel)
		} else {
			before = append(before, row.rel)
		}
	}
	for i, j := 0, len(today)-1; i < j; i, j = i+1, j-1 {
		today[i], today[j] = today[j], today[i]
	}
	ordered := append(before, today...)
	root := filepath.Join(a.Cfg.MetadataDir, "images")
	var posters []string
	for _, rel := range ordered {
		if target, ok := resolveUnderRoot(root, rel); ok {
			posters = append(posters, target)
		}
		if len(posters) >= libraryCoverMaxPosters {
			break
		}
	}
	return posters, nil
}

func libraryCoverDayCutoff() time.Time {
	loc, err := time.LoadLocation(discoverTimezone())
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	now := time.Now().In(loc)
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	return midnight.UTC()
}

func coverPathsKey(paths []string) string {
	h := md5.New()
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil {
			_, _ = fmt.Fprintf(h, "%s:%d;", p, info.ModTime().UnixNano())
		} else {
			_, _ = fmt.Fprintf(h, "%s:gone;", p)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (a *App) dropLibraryCollages(libraryID int64, keep string) {
	dir := a.libraryCoverDir()
	if dir == "" {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(dir, fmt.Sprintf("%d-*.jpg", libraryID)))
	for _, p := range matches {
		if keep != "" && p == keep {
			continue
		}
		_ = os.Remove(p)
	}
}

func (a *App) jfLibraryCoverTag(ctx context.Context, libraryID int64) string {
	cover, err := a.ensureLibraryCover(ctx, libraryID)
	if err != nil || cover == nil {
		return ""
	}
	return cover.Key
}
