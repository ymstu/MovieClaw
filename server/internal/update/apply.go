package update

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/db"
)

type releaseInfoFile struct {
	Version     string `json:"version"`
	Changelog   string `json:"changelog"`
	PublishedAt string `json:"published_at"`
	InstalledAt string `json:"installed_at"`
}

type backupSidecarFile struct {
	FromVersion string `json:"from_version"`
	AlembicRev  string `json:"alembic_rev"`
	TakenAt     string `json:"taken_at"`
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func verifySHA256(path, expected string) error {
	actual, err := sha256File(path)
	if err != nil {
		return err
	}
	if !strings.EqualFold(actual, strings.TrimSpace(expected)) {
		return newUpdateError("settings.update.checksumFailed", map[string]any{"name": filepath.Base(path)})
	}
	return nil
}

func extractTarGz(tarPath, dest string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	cleanDest := filepath.Clean(dest)
	var total int64
	const maxTotal = 512 << 20
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name := hdr.Name
		if filepath.IsAbs(name) {
			return newUpdateError("settings.update.layoutInvalid", map[string]any{"path": name})
		}
		clean := filepath.Clean(name)
		if clean == "." {
			continue
		}
		if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
			return newUpdateError("settings.update.layoutInvalid", map[string]any{"path": name})
		}
		target := filepath.Join(cleanDest, clean)
		if target != cleanDest && !strings.HasPrefix(target, cleanDest+string(os.PathSeparator)) {
			return newUpdateError("settings.update.layoutInvalid", map[string]any{"path": name})
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				mode = 0o755
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			n, copyErr := io.Copy(out, io.LimitReader(tr, maxTotal-total+1))
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			total += n
			if total > maxTotal {
				return newUpdateError("settings.update.layoutInvalid", map[string]any{"path": name})
			}
		default:
			// Reject symlinks, hardlinks, devices and other dangerous members.
			return newUpdateError("settings.update.layoutInvalid", map[string]any{"path": name})
		}
	}
}

func validateLayout(versionDir string) error {
	info, err := os.Stat(filepath.Join(versionDir, "movieclaw"))
	if err != nil || !info.Mode().IsRegular() {
		return newUpdateError("settings.update.layoutInvalid", map[string]any{"path": "movieclaw"})
	}
	return nil
}

func (s *Service) ensureDatabaseKnown(manifest *Manifest) error {
	if s.DBPath == "" {
		return nil
	}
	rev, ok := db.ReadAlembicRevision(s.DBPath)
	if !ok || rev == "" {
		return nil
	}
	for _, head := range manifest.AlembicHeads {
		if head == rev {
			return nil
		}
	}
	return newUpdateError("settings.update.migrationUnknown", map[string]any{
		"revision": rev, "version": manifest.Version,
	})
}

func (s *Service) backupDatabase(ctx context.Context) (string, error) {
	if s.DBPath == "" {
		return "", nil
	}
	if info, err := os.Stat(s.DBPath); err != nil || info.IsDir() {
		return "", nil
	}
	backupDir := s.backupDir()
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return "", newUpdateError("settings.update.backupFailed", map[string]any{"error": err.Error()})
	}
	now := s.Now()
	stamp := now.Local().Format("20060102-150405000000")
	target := filepath.Join(backupDir, fmt.Sprintf("movieclaw-v%s-%s.db", sanitizeVersion(s.CurrentVersion), stamp))
	if err := db.BackupSQLite(ctx, s.DBPath, target); err != nil {
		_ = os.Remove(target)
		return "", newUpdateError("settings.update.backupFailed", map[string]any{"error": err.Error()})
	}
	rev, _ := db.ReadAlembicRevision(target)
	sidecar := backupSidecarFile{
		FromVersion: s.CurrentVersion,
		AlembicRev:  rev,
		TakenAt:     localISO(now),
	}
	raw, err := json.Marshal(sidecar)
	if err != nil {
		return "", newUpdateError("settings.update.backupFailed", map[string]any{"error": err.Error()})
	}
	if err := os.WriteFile(target+".json", raw, 0o644); err != nil {
		return "", newUpdateError("settings.update.backupFailed", map[string]any{"error": err.Error()})
	}
	log.Printf("update: backed up database to %s", target)
	return target, nil
}

func (s *Service) applyDownloaded(ctx context.Context, manifest *Manifest, downloadDir string, keepVersions int, release *githubRelease) error {
	version := manifest.Version
	updates := s.UpdatesDir
	versionsDir := s.versionsDir()
	finalDir := filepath.Join(versionsDir, "v"+sanitizeVersion(version))
	partialDir := filepath.Join(versionsDir, "v"+sanitizeVersion(version)+".partial")

	s.setProgress("verifying", msgRef{Key: "settings.update.verifying"}, nil, nil, strPtr(version))
	for _, name := range manifest.RequiredFiles() {
		file := manifest.Files[name]
		if err := verifySHA256(filepath.Join(downloadDir, name), file.SHA256); err != nil {
			return err
		}
	}
	s.setProgress("applying", msgRef{Key: "settings.update.applying"}, nil, nil, strPtr(version))
	_ = os.RemoveAll(partialDir)
	if err := extractTarGz(filepath.Join(downloadDir, manifest.Artifact), partialDir); err != nil {
		_ = os.RemoveAll(partialDir)
		return err
	}
	if err := os.WriteFile(filepath.Join(partialDir, manifestName), manifest.Raw, 0o644); err != nil {
		_ = os.RemoveAll(partialDir)
		return err
	}
	_ = os.Chmod(filepath.Join(partialDir, manifestName), 0o644)
	if err := validateLayout(partialDir); err != nil {
		_ = os.RemoveAll(partialDir)
		return err
	}
	_ = os.Chmod(partialDir, 0o755)
	_ = os.Chmod(filepath.Join(partialDir, "movieclaw"), 0o755)
	if err := s.ensureDatabaseKnown(manifest); err != nil {
		_ = os.RemoveAll(partialDir)
		return err
	}
	changelog, publishedAt := "", ""
	if release != nil {
		changelog = release.Body
		publishedAt = release.PublishedAt
	}
	info := releaseInfoFile{
		Version:     version,
		Changelog:   changelog,
		PublishedAt: publishedAt,
		InstalledAt: localISO(s.Now()),
	}
	infoRaw, err := json.Marshal(info)
	if err != nil {
		_ = os.RemoveAll(partialDir)
		return err
	}
	if err := os.WriteFile(filepath.Join(partialDir, releaseInfo), infoRaw, 0o644); err != nil {
		_ = os.RemoveAll(partialDir)
		return err
	}
	_ = os.Chmod(filepath.Join(partialDir, releaseInfo), 0o644)

	marker := sanitizeVersion(version)
	_ = os.Remove(filepath.Join(s.stateDir(), "bad-"+marker))
	_ = os.Remove(filepath.Join(s.stateDir(), "failures-"+marker))

	if _, err := s.backupDatabase(ctx); err != nil {
		_ = os.RemoveAll(partialDir)
		return err
	}

	_ = os.RemoveAll(finalDir)
	if err := os.Rename(partialDir, finalDir); err != nil {
		_ = os.RemoveAll(partialDir)
		return err
	}
	current := filepath.Join(updates, "current")
	previous := filepath.Join(updates, "previous")
	var prevTarget string
	running := s.OverlayVersion
	if running != "" {
		runningDir := filepath.Join(versionsDir, "v"+sanitizeVersion(running))
		if info, err := os.Stat(runningDir); err == nil && info.IsDir() && filepath.Base(runningDir) != filepath.Base(finalDir) {
			prevTarget = runningDir
		}
	}
	if prevTarget == "" {
		if curTarget, ok := linkTarget(current); ok && filepath.Base(curTarget) != filepath.Base(finalDir) {
			if _, usable, _ := s.overlayState(curTarget); usable {
				prevTarget = curTarget
			}
		}
	}
	if prevTarget != "" {
		if err := atomicSymlink(prevTarget, previous, true); err != nil {
			return newUpdateError("settings.update.symlinkFailed", map[string]any{"source": prevTarget, "target": previous, "code": 1, "error": err.Error()})
		}
	}
	if err := atomicSymlink(finalDir, current, true); err != nil {
		return newUpdateError("settings.update.symlinkFailed", map[string]any{"source": finalDir, "target": current, "code": 1, "error": err.Error()})
	}
	s.pruneVersions(ctx, keepVersions, running)
	log.Printf("update: version v%s installed", version)
	return nil
}

func (s *Service) pruneVersions(ctx context.Context, keepVersions int, running string) {
	versionsDir := s.versionsDir()
	entries, err := os.ReadDir(versionsDir)
	if err != nil {
		return
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, entry.Name())
		}
	}
	sort.SliceStable(dirs, func(i, j int) bool {
		a, b := strings.TrimPrefix(dirs[i], "v"), strings.TrimPrefix(dirs[j], "v")
		if IsNewer(a, b) {
			return true
		}
		if IsNewer(b, a) {
			return false
		}
		return dirs[i] < dirs[j]
	})
	referenced := map[string]bool{}
	for _, link := range []string{"current", "previous"} {
		if name := linkTargetName(filepath.Join(s.UpdatesDir, link)); name != "" {
			referenced[name] = true
		}
	}
	if running == "" {
		running = s.OverlayVersion
	}
	if running != "" {
		referenced["v"+sanitizeVersion(running)] = true
	}
	var healthy []string
	for _, name := range dirs {
		version := strings.TrimPrefix(name, "v")
		if !s.isMarkedBad(version) {
			healthy = append(healthy, name)
		}
	}
	keepN := keepVersions
	if keepN < 1 {
		keepN = 1
	}
	keep := map[string]bool{}
	for i, name := range healthy {
		if i < keepN {
			keep[name] = true
		}
	}
	for name := range referenced {
		keep[name] = true
	}
	for _, name := range dirs {
		if !keep[name] {
			_ = os.RemoveAll(filepath.Join(versionsDir, name))
		}
	}
	remaining := map[string]bool{}
	if entries, err := os.ReadDir(versionsDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				remaining[entry.Name()] = true
			}
		}
	}
	if markers, err := os.ReadDir(s.stateDir()); err == nil {
		for _, marker := range markers {
			name := marker.Name()
			if !strings.HasPrefix(name, "bad-") && !strings.HasPrefix(name, "failures-") {
				continue
			}
			suffix := name[strings.Index(name, "-")+1:]
			if !remaining["v"+suffix] {
				_ = os.Remove(filepath.Join(s.stateDir(), name))
			}
		}
	}
	retained := map[string]bool{}
	for name := range remaining {
		retained[strings.TrimPrefix(name, "v")] = true
	}
	s.pruneBackups(retained)
}

func (s *Service) backupFromVersion(backup string) string {
	raw, err := os.ReadFile(backup + ".json")
	if err == nil {
		var sidecar map[string]any
		if json.Unmarshal(raw, &sidecar) == nil {
			if v, ok := sidecar["from_version"].(string); ok && v != "" {
				return v
			}
		}
	}
	name := filepath.Base(backup)
	if !strings.HasPrefix(name, "movieclaw-v") || !strings.HasSuffix(name, ".db") {
		return ""
	}
	core := strings.TrimSuffix(strings.TrimPrefix(name, "movieclaw-v"), ".db")
	idx := strings.LastIndex(core, "-")
	if idx < 0 {
		return ""
	}
	core = core[:idx]
	idx = strings.LastIndex(core, "-")
	if idx < 0 {
		return ""
	}
	return core[:idx]
}

func (s *Service) latestBackupFor(version string) string {
	entries, err := os.ReadDir(s.backupDir())
	if err != nil {
		return ""
	}
	var best string
	var bestTime int64
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "movieclaw-") || !strings.HasSuffix(name, ".db") {
			continue
		}
		path := filepath.Join(s.backupDir(), name)
		if s.backupFromVersion(path) != version {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if best == "" || info.ModTime().UnixNano() > bestTime {
			best = path
			bestTime = info.ModTime().UnixNano()
		}
	}
	return best
}

func (s *Service) backupSidecar(backup string) map[string]any {
	raw, err := os.ReadFile(backup + ".json")
	if err != nil {
		return map[string]any{}
	}
	var sidecar map[string]any
	if json.Unmarshal(raw, &sidecar) != nil {
		return map[string]any{}
	}
	return sidecar
}

func (s *Service) pruneBackups(retained map[string]bool) {
	entries, err := os.ReadDir(s.backupDir())
	if err != nil {
		return
	}
	type item struct {
		path    string
		modTime int64
	}
	var backups []item
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "movieclaw-") || !strings.HasSuffix(name, ".db") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		backups = append(backups, item{path: filepath.Join(s.backupDir(), name), modTime: info.ModTime().UnixNano()})
	}
	sort.SliceStable(backups, func(i, j int) bool { return backups[i].modTime > backups[j].modTime })
	keep := map[string]bool{}
	for i, b := range backups {
		if i < backupKeep {
			keep[b.path] = true
		}
	}
	matched := map[string]bool{}
	for _, b := range backups {
		version := s.backupFromVersion(b.path)
		if version != "" && retained[version] && !matched[version] {
			keep[b.path] = true
			matched[version] = true
		}
	}
	for _, b := range backups {
		if !keep[b.path] {
			_ = os.Remove(b.path)
			_ = os.Remove(b.path + ".json")
		}
	}
}

func (s *Service) downloadAndApply(manifest *Manifest, keepVersions int, release *githubRelease) {
	version := manifest.Version
	tmpDir := filepath.Join(s.UpdatesDir, "tmp")
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	defer cleanup()
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		s.setProgress("failed", msgRef{}, nil, &msgRef{Key: "settings.update.downloadFailed"}, strPtr(version))
		return
	}
	base := fmt.Sprintf("https://github.com/%s/releases/download/v%s", s.Repo, version)
	required := manifest.RequiredFiles()
	var total int64
	for _, name := range required {
		total += manifest.Files[name].Size
	}
	var done int64
	for _, name := range required {
		url := s.mirrorURL(base + "/" + name)
		s.setProgress("downloading", msgRef{Key: "settings.update.downloading", Params: map[string]any{"name": name}}, percentOf(done, total), nil, strPtr(version))
		req, err := newDownloadRequest(url)
		if err != nil {
			s.failUpdate(version, newUpdateError("settings.update.downloadFailed", nil))
			return
		}
		resp, err := s.Client.Do(req)
		if err != nil {
			s.failUpdate(version, newUpdateError("settings.update.downloadFailed", nil))
			return
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			s.failUpdate(version, newUpdateError("settings.update.downloadFailed", nil))
			return
		}
		out, err := os.OpenFile(filepath.Join(tmpDir, name), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			_ = resp.Body.Close()
			s.failUpdate(version, err)
			return
		}
		buf := make([]byte, 256*1024)
		var readErr error
		for {
			n, err := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := out.Write(buf[:n]); werr != nil {
					readErr = werr
					break
				}
				done += int64(n)
				s.setProgress("downloading", msgRef{Key: "settings.update.downloading", Params: map[string]any{"name": name}}, percentOf(done, total), nil, strPtr(version))
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					readErr = err
				}
				break
			}
		}
		_ = resp.Body.Close()
		closeErr := out.Close()
		if readErr != nil || closeErr != nil {
			s.failUpdate(version, newUpdateError("settings.update.downloadFailed", nil))
			return
		}
	}
	ctx := context.Background()
	if err := s.applyDownloaded(ctx, manifest, tmpDir, keepVersions, release); err != nil {
		s.failUpdate(version, err)
		return
	}
	cleanup()
	s.setProgress("restarting", msgRef{Key: "settings.update.installed", Params: map[string]any{"version": version}}, nil, nil, strPtr(version))
	if s.Restart != nil {
		s.Restart(43)
	}
}

func newDownloadRequest(url string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "movieclaw-updater")
	return req, nil
}

func percentOf(done, total int64) *float64 {
	if total <= 0 {
		return nil
	}
	p := float64(done) / float64(total) * 100
	if p > 100 {
		p = 100
	}
	return &p
}

func (s *Service) failUpdate(version string, err error) {
	ref := errorRef(err)
	s.setProgress("failed", msgRef{}, nil, &ref, strPtr(version))
}

// StartUpdate validates and launches the background download/apply flow.
func (s *Service) StartUpdate(ctx context.Context, locale string) (ProgressView, error) {
	if s.RuntimeVersion == nil {
		return ProgressView{}, apperr.BadRequest("errors.appUpdate.deploymentUnsupported", nil)
	}
	if s.progressBusy() {
		return ProgressView{}, apperr.BadRequest("errors.appUpdate.alreadyRunning", nil)
	}
	s.setProgress("checking", msgRef{Key: "settings.update.checking"}, nil, nil, nil)
	release, manifest, err := s.fetchLatestRelease(ctx)
	if err != nil {
		s.setProgress("idle", msgRef{}, nil, nil, nil)
		return ProgressView{}, err
	}
	if !IsNewer(manifest.Version, s.CurrentVersion) {
		s.setProgress("idle", msgRef{}, nil, nil, nil)
		return ProgressView{}, apperr.BadRequest("errors.appUpdate.alreadyLatest", map[string]any{"version": s.CurrentVersion})
	}
	if manifest.RequiresRuntime != *s.RuntimeVersion {
		s.setProgress("idle", msgRef{}, nil, nil, nil)
		return ProgressView{}, apperr.BadRequest("errors.appUpdate.runtimeRequired", map[string]any{
			"version": manifest.Version, "required": manifest.RequiresRuntime, "current": *s.RuntimeVersion,
		})
	}
	prefs, err := s.LoadPrefs(ctx)
	if err != nil {
		s.setProgress("idle", msgRef{}, nil, nil, nil)
		return ProgressView{}, err
	}
	keep := prefs.KeepVersions
	go s.downloadAndApply(manifest, keep, release)
	return s.Progress(locale), nil
}
