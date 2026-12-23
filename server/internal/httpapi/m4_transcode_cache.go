package httpapi

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
)

const (
	transcodeCacheVersion = 2
	transcodeManifestName = "manifest.json"
	transcodeManifestFmt  = 1
	transcodeCacheRetain  = 24 * time.Hour
)

type sessionManifest struct {
	Format     int            `json:"format"`
	Key        string         `json:"key"`
	Components map[string]any `json:"components"`
	Boundaries []float64      `json:"boundaries"`
	DurationS  float64        `json:"duration_s"`
	Completed  []int          `json:"completed"`
	CreatedAt  float64        `json:"created_at"`
	LastUsedAt float64        `json:"last_used_at"`
}

func cacheComponents(plan *sessionPlan, fileID int64, sourcePath, hwBackend string, remote bool) map[string]any {
	source := map[string]any{"path": sourcePath, "size": nil, "mtime_ns": nil}
	if info, err := os.Stat(sourcePath); err == nil {
		source["size"] = info.Size()
		source["mtime_ns"] = info.ModTime().UnixNano()
	}
	backend := "local:" + hwBackend
	if hwBackend == "" {
		backend = "local:software"
	}
	if remote {
		backend = "remote:" + hwBackend
	}
	h := sha1.Sum([]byte(fmt.Sprintf("%v|%v", plan.Boundaries, plan.DurationSeconds)))
	video := map[string]any{
		"action": plan.VideoAction, "codec": plan.VideoCodec, "height": plan.Height,
		"bitrate_cap_bps": plan.BitrateCapBps, "burn_subtitle": plan.BurnSubtitle,
		"tone_map": plan.ToneMap,
	}
	audio := map[string]any{
		"action": plan.AudioAction, "codec": plan.AudioCodec, "track_ref": plan.AudioTrackRef,
		"channels": plan.AudioChannels, "downmix": plan.AudioDownmix,
	}
	return map[string]any{
		"version": transcodeCacheVersion, "file_id": fileID, "source": source,
		"tier": plan.Tier, "container": plan.Container, "video": video, "audio": audio,
		"backend": backend, "boundaries": hex.EncodeToString(h[:]),
	}
}

func cacheKey(components map[string]any) string {
	raw, _ := json.Marshal(components)
	h := sha1.Sum(raw)
	return hex.EncodeToString(h[:])[:24]
}

func componentsEqual(a, b map[string]any) bool {
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	var va, vb any
	_ = json.Unmarshal(ra, &va)
	_ = json.Unmarshal(rb, &vb)
	return reflect.DeepEqual(va, vb)
}

func loadSessionManifest(dir string) *sessionManifest {
	raw, err := os.ReadFile(filepath.Join(dir, transcodeManifestName))
	if err != nil {
		return nil
	}
	var m sessionManifest
	if err := json.Unmarshal(raw, &m); err != nil || m.Format != transcodeManifestFmt {
		return nil
	}
	if m.Components == nil {
		return nil
	}
	return &m
}

func (m *sessionManifest) save(dir string) {
	if m == nil {
		return
	}
	m.Format = transcodeManifestFmt
	raw, err := json.Marshal(m)
	if err != nil {
		return
	}
	tmp := filepath.Join(dir, "."+transcodeManifestName+".tmp")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, filepath.Join(dir, transcodeManifestName))
}

func (m *sessionManifest) usableSegments(dir string) map[int]bool {
	out := map[int]bool{}
	suffix := ".m4s"
	if c, _ := m.Components["container"].(string); c == "hls-ts" {
		suffix = ".ts"
	}
	for _, idx := range m.Completed {
		if info, err := os.Stat(filepath.Join(dir, fmt.Sprintf("seg%05d%s", idx, suffix))); err == nil && info.Mode().IsRegular() {
			out[idx] = true
		}
	}
	return out
}

// assignCacheDirectory chooses a deterministic cache directory for VOD sessions
// when caching is enabled. It mirrors the Python manifest semantics closely
// enough for same-process reuse and cold-cache retention.
func (a *App) assignCacheDirectory(sess *transcodeSession, file *streamFile, opts sessionStartOptions) {
	plan := sess.plan
	remote := opts.UseRemote
	components := cacheComponents(plan, file.ID, sess.SourcePath, opts.HWBackend, remote)
	key := cacheKey(components)
	a.sessionMu.Lock()
	inUse := map[string]bool{}
	for _, s := range a.sessions {
		if s.Dir != "" {
			inUse[filepath.Base(s.Dir)] = true
		}
	}
	a.sessionMu.Unlock()
	dir := filepath.Join(a.Cfg.TranscodeDir, key)
	if inUse[key] {
		dir = filepath.Join(a.Cfg.TranscodeDir, key+"~"+sess.ID)
		sess.Dir = dir
		now := float64(time.Now().UnixNano()) / 1e9
		sess.manifest = &sessionManifest{
			Key: key, Components: components, Boundaries: plan.Boundaries,
			DurationS: plan.DurationSeconds, CreatedAt: now, LastUsedAt: now,
		}
		return
	}
	sess.Dir = dir
	if existing := loadSessionManifest(dir); existing != nil && componentsEqual(existing.Components, components) {
		usable := existing.usableSegments(dir)
		sess.CompletedSegments = usable
		sess.CacheHit = true
		sess.CachedSegments = len(usable)
		existing.Completed = existing.Completed[:0]
		for idx := range usable {
			existing.Completed = append(existing.Completed, idx)
		}
		sort.Ints(existing.Completed)
		now := float64(time.Now().UnixNano()) / 1e9
		existing.LastUsedAt = now
		sess.manifest = existing
		_ = os.Remove(filepath.Join(dir, livePlaylistName))
		return
	}
	if _, err := os.Stat(dir); err == nil {
		_ = os.RemoveAll(dir)
	}
	now := float64(time.Now().UnixNano()) / 1e9
	sess.manifest = &sessionManifest{
		Key: key, Components: components, Boundaries: plan.Boundaries,
		DurationS: plan.DurationSeconds, CreatedAt: now, LastUsedAt: now,
	}
}

func (a *App) saveSessionManifest(sess *transcodeSession) {
	if sess == nil || sess.manifest == nil || sess.Dir == "" {
		return
	}
	a.syncCompleted(sess)
	sess.mu.Lock()
	completed := make([]int, 0, len(sess.CompletedSegments))
	for idx := range sess.CompletedSegments {
		completed = append(completed, idx)
	}
	sort.Ints(completed)
	sess.mu.Unlock()
	sess.manifest.Completed = completed
	sess.manifest.LastUsedAt = float64(time.Now().UnixNano()) / 1e9
	if info, err := os.Stat(sess.Dir); err == nil && info.IsDir() {
		sess.manifest.save(sess.Dir)
	}
}

// evictColdCache removes orphan/expired cache directories and trims the cache
// down to quota, never touching directories owned by active sessions.
func (a *App) evictColdCache(quotaBytes int64) int {
	root := a.Cfg.TranscodeDir
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	active := map[string]bool{}
	a.sessionMu.Lock()
	for _, s := range a.sessions {
		if s.Dir != "" {
			active[filepath.Base(s.Dir)] = true
		}
	}
	a.sessionMu.Unlock()
	now := time.Now()
	removed := 0
	type survivor struct {
		path string
		size int64
		last time.Time
	}
	var survivors []survivor
	for _, e := range entries {
		if !e.IsDir() || active[e.Name()] {
			continue
		}
		dir := filepath.Join(root, e.Name())
		manifest := loadSessionManifest(dir)
		stale := manifest == nil
		if manifest != nil {
			last := time.Unix(0, int64(manifest.LastUsedAt*float64(time.Second)))
			if now.Sub(last) > transcodeCacheRetain {
				stale = true
			} else {
				survivors = append(survivors, survivor{dir, dirSizeBytes(dir), last})
				continue
			}
		}
		if stale {
			_ = os.RemoveAll(dir)
			removed++
		}
	}
	if quotaBytes > 0 {
		usage := usageBytes(root)
		sort.Slice(survivors, func(i, j int) bool { return survivors[i].last.Before(survivors[j].last) })
		for _, s := range survivors {
			if usage <= quotaBytes {
				break
			}
			_ = os.RemoveAll(s.path)
			usage -= s.size
			removed++
		}
	}
	return removed
}

// Keep strings imported for container comparisons in future cache revisions.
var _ = strings.TrimSpace
