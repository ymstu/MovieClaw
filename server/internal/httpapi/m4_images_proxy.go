package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
)

type imageProxyFlight struct {
	done        chan struct{}
	data        []byte
	contentType string
	err         error
}

type imageProxyCacheMeta struct {
	CacheKey    string `json:"cache_key"`
	ContentType string `json:"content_type"`
	FetchedAt   int64  `json:"fetched_at"`
	URL         string `json:"url,omitempty"`
}

var (
	imageProxyFlightsMu sync.Mutex
	imageProxyFlights   = map[string]*imageProxyFlight{}
)

func (a *App) handleImageProxy(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	var details []map[string]any
	rawURL, present := shareQueryRaw(r, "url")
	if !present {
		details = append(details, detail("missing", []string{"query", "url"}, "Field required", nil))
	} else if utf8.RuneCountInString(rawURL) < 1 {
		details = append(details, detail("string_too_short", []string{"query", "url"}, "String should have at least 1 character", rawURL))
	} else if utf8.RuneCountInString(rawURL) > 2048 {
		details = append(details, detail("string_too_long", []string{"query", "url"}, "String should have at most 2048 characters", rawURL))
	}
	shareValidateVariant(r, &details)
	shareValidateW(r, &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	data, contentType, err := a.imageProxyGetOrFetch(r.Context(), rawURL)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func imageProxyPaths(cacheDir, rawURL string) (dir, contentPath, metaPath string) {
	sum := sha256.Sum256([]byte(rawURL))
	digest := hex.EncodeToString(sum[:])
	dir = filepath.Join(cacheDir, digest[:2])
	contentPath = filepath.Join(dir, digest)
	return dir, contentPath, contentPath + ".json"
}

func readImageProxyCache(contentPath, metaPath string) ([]byte, string, bool) {
	stat, err := os.Stat(contentPath)
	if err != nil || !stat.Mode().IsRegular() {
		return nil, "", false
	}
	rawMeta, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, "", false
	}
	var meta imageProxyCacheMeta
	if err := json.Unmarshal(rawMeta, &meta); err != nil || !strings.HasPrefix(meta.ContentType, "image/") {
		return nil, "", false
	}
	data, err := os.ReadFile(contentPath)
	if err != nil {
		return nil, "", false
	}
	if time.Since(stat.ModTime()) >= time.Hour {
		now := time.Now()
		_ = os.Chtimes(contentPath, now, now)
	}
	return data, meta.ContentType, true
}

func writeImageProxyAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func (a *App) storeImageProxyCache(dir, contentPath, metaPath, rawURL string, data []byte, contentType string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := writeImageProxyAtomic(contentPath, data); err != nil {
		return err
	}
	meta, err := json.Marshal(imageProxyCacheMeta{
		CacheKey:    rawURL,
		ContentType: contentType,
		FetchedAt:   time.Now().Unix(),
		URL:         rawURL,
	})
	if err != nil {
		return err
	}
	if err := writeImageProxyAtomic(metaPath, meta); err != nil {
		return err
	}
	a.purgeImageProxyCacheIfNeeded()
	return nil
}

func (a *App) purgeImageProxyCacheIfNeeded() {
	maxBytes := int64(a.Cfg.ImageCacheMaxMB) * 1024 * 1024
	if maxBytes <= 0 {
		return
	}
	metaPaths, err := filepath.Glob(filepath.Join(a.Cfg.ImageCacheDir, "*", "*.json"))
	if err != nil {
		return
	}
	type entry struct {
		mtime float64
		size  int64
		meta  string
	}
	entries := make([]entry, 0, len(metaPaths))
	var total int64
	for _, metaPath := range metaPaths {
		contentPath := strings.TrimSuffix(metaPath, ".json")
		contentStat, err := os.Stat(contentPath)
		if err != nil || !contentStat.Mode().IsRegular() {
			continue
		}
		metaStat, err := os.Stat(metaPath)
		if err != nil {
			continue
		}
		size := contentStat.Size() + metaStat.Size()
		entries = append(entries, entry{mtime: float64(contentStat.ModTime().UnixNano()), size: size, meta: metaPath})
		total += size
	}
	if total <= maxBytes {
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].mtime < entries[j].mtime })
	target := maxBytes * 9 / 10
	for _, e := range entries {
		if total <= target {
			break
		}
		_ = os.Remove(e.meta)
		_ = os.Remove(strings.TrimSuffix(e.meta, ".json"))
		total -= e.size
	}
}

func (a *App) imageProxyFetchWithRetry(ctx context.Context, rawURL string) ([]byte, string, error) {
	const attempts = 4
	var lastErr error
	for i := 0; i < attempts; i++ {
		data, contentType, err := a.shareProxyFetch(ctx, rawURL)
		if err == nil {
			return data, contentType, nil
		}
		lastErr = err
		var appErr *apperr.Error
		if !errors.As(err, &appErr) || appErr.MessageKey != "errors.images.remoteLoadFailed" {
			return nil, "", err
		}
		if i < attempts-1 {
			timer := time.NewTimer(time.Duration(i+1) * 100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, "", ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, "", lastErr
}

func (a *App) imageProxyGetOrFetch(ctx context.Context, rawURL string) ([]byte, string, error) {
	dir, contentPath, metaPath := imageProxyPaths(a.Cfg.ImageCacheDir, rawURL)
	if data, contentType, ok := readImageProxyCache(contentPath, metaPath); ok {
		return data, contentType, nil
	}

	imageProxyFlightsMu.Lock()
	if flight, ok := imageProxyFlights[contentPath]; ok {
		imageProxyFlightsMu.Unlock()
		select {
		case <-flight.done:
			return flight.data, flight.contentType, flight.err
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	flight := &imageProxyFlight{done: make(chan struct{})}
	imageProxyFlights[contentPath] = flight
	imageProxyFlightsMu.Unlock()

	if data, contentType, ok := readImageProxyCache(contentPath, metaPath); ok {
		flight.data, flight.contentType = data, contentType
	} else {
		data, contentType, err := a.imageProxyFetchWithRetry(ctx, rawURL)
		if err == nil {
			_ = a.storeImageProxyCache(dir, contentPath, metaPath, rawURL, data, contentType)
		}
		flight.data, flight.contentType, flight.err = data, contentType, err
	}
	close(flight.done)
	imageProxyFlightsMu.Lock()
	delete(imageProxyFlights, contentPath)
	imageProxyFlightsMu.Unlock()
	return flight.data, flight.contentType, flight.err
}
