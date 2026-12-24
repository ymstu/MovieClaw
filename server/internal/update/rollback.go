package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/contracts"
	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/db"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

const (
	restorePendingName    = "restore-pending.json"
	restoreInProgressName = "restore-in-progress.json"
	restorePendingTTL     = 600
)

type restoreLinks struct {
	Current  *string `json:"current"`
	Previous *string `json:"previous"`
}

type restorePending struct {
	Backup      string       `json:"backup"`
	Target      string       `json:"target"`
	RequestedAt float64      `json:"requested_at"`
	Process     string       `json:"process"`
	Revision    string       `json:"revision"`
	Links       restoreLinks `json:"links"`
}

type restoreJournal struct {
	Archive      string       `json:"archive"`
	Revision     string       `json:"revision"`
	DB           string       `json:"db"`
	Original     restoreLinks `json:"original"`
	ArmedCurrent *string      `json:"armed_current"`
}

func (s *Service) releaseInfoOf(vdir string) map[string]any {
	raw, err := os.ReadFile(filepath.Join(vdir, releaseInfo))
	if err != nil {
		return map[string]any{}
	}
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil {
		return map[string]any{}
	}
	return data
}

func dirSize(path string) int64 {
	var total int64
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func (s *Service) classifyTarget(version, liveRev string) (string, *string) {
	if version == "" {
		return "unknown", nil
	}
	backup := s.latestBackupFor(version)
	if backup == "" {
		return "unknown", nil
	}
	sidecar := s.backupSidecar(backup)
	taken := ""
	if v, ok := sidecar["taken_at"].(string); ok {
		taken = v
	}
	if taken == "" {
		if info, err := os.Stat(backup); err == nil {
			taken = localISO(info.ModTime())
		}
	}
	rev, _ := sidecar["alembic_rev"].(string)
	var takenPtr *string
	if taken != "" {
		takenPtr = strPtr(taken)
	}
	if rev != "" && liveRev != "" && rev == liveRev {
		return "switch", takenPtr
	}
	return "restore", takenPtr
}

func (s *Service) imageVersion() string {
	for _, name := range []string{"VERSION", "version"} {
		raw, err := os.ReadFile(filepath.Join(s.ImageRoot, name))
		if err == nil {
			if v := strings.TrimSpace(string(raw)); v != "" {
				return v
			}
		}
	}
	return ""
}

// baselineVersion resolves the image baseline version from /app/VERSION when
// present, falling back to the baseline version recorded in state for images
// built before that file existed.
func (s *Service) baselineVersion(ctx context.Context) string {
	if v := s.imageVersion(); v != "" {
		return v
	}
	if state, err := s.LoadState(ctx); err == nil {
		return state.BaselineVersion
	}
	return ""
}

func (s *Service) baselineRevisions() []string {
	raw, err := os.ReadFile(filepath.Join(s.ImageRoot, "alembic-revisions.json"))
	if err == nil {
		var revisions []string
		if json.Unmarshal(raw, &revisions) == nil && len(revisions) > 0 {
			return revisions
		}
	}
	return []string{contracts.AlembicHead}
}

func readManifestHeads(vdir string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(vdir, manifestName))
	if err != nil {
		return nil, err
	}
	var wire struct {
		Version         string   `json:"version"`
		RequiresRuntime *int     `json:"requires_runtime"`
		AlembicHeads    []string `json:"alembic_heads"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, err
	}
	if wire.Version == "" || wire.RequiresRuntime == nil {
		return nil, errors.New("manifest corrupt")
	}
	if len(wire.AlembicHeads) == 0 {
		return []string{contracts.AlembicHead}, nil
	}
	return wire.AlembicHeads, nil
}

// RollbackOptions builds the rollback target selector data.
func (s *Service) RollbackOptions(ctx context.Context) (RollbackOptions, error) {
	if s.RuntimeVersion == nil {
		return RollbackOptions{}, apperr.BadRequest("errors.appUpdate.rollbackUnsupported", nil)
	}
	prefs, err := s.LoadPrefs(ctx)
	if err != nil {
		return RollbackOptions{}, err
	}
	liveRev, _ := db.ReadAlembicRevision(s.DBPath)
	running := s.OverlayVersion
	targets := []RollbackTarget{}
	var totalBytes int64
	var dirs []string
	if entries, err := os.ReadDir(s.versionsDir()); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				dirs = append(dirs, entry.Name())
			}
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
	for _, name := range dirs {
		vdir := filepath.Join(s.versionsDir(), name)
		size := dirSize(vdir)
		totalBytes += size
		version, usable, _ := s.overlayState(vdir)
		if !usable || version == "" || version == running {
			continue
		}
		info := s.releaseInfoOf(vdir)
		action, taken := s.classifyTarget(version, liveRev)
		target := RollbackTarget{
			Kind:          "version",
			Version:       strPtr(version),
			SizeBytes:     &size,
			SchemaAction:  action,
			BackupTakenAt: taken,
		}
		if v, ok := info["changelog"].(string); ok && v != "" {
			target.Changelog = strPtr(v)
		}
		if v, ok := info["installed_at"].(string); ok && v != "" {
			target.InstalledAt = strPtr(v)
		}
		targets = append(targets, target)
	}
	if running != "" {
		imageVersion := s.baselineVersion(ctx)
		action, taken := s.classifyTarget(imageVersion, liveRev)
		target := RollbackTarget{
			Kind:          "baseline",
			SchemaAction:  action,
			BackupTakenAt: taken,
		}
		if imageVersion != "" {
			target.Version = strPtr(imageVersion)
		}
		targets = append(targets, target)
	}
	return RollbackOptions{Targets: targets, VersionsDirBytes: totalBytes, KeepVersions: prefs.KeepVersions}, nil
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func ptrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func sameLinkPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (s *Service) stageRestore(backup, targetLabel, revision, targetDir, runningDir string) error {
	if err := os.MkdirAll(s.stateDir(), 0o755); err != nil {
		return err
	}
	pending := restorePending{
		Backup:      backup,
		Target:      targetLabel,
		RequestedAt: float64(s.Now().UnixNano()) / 1e9,
		Process:     s.processToken,
		Revision:    revision,
		Links: restoreLinks{
			Current:  ptrOrNil(targetDir),
			Previous: ptrOrNil(runningDir),
		},
	}
	raw, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(s.stateDir(), restorePendingName), raw, 0o644)
}

func (s *Service) switchRollbackLinks(targetDir, runningDir string, paired bool) error {
	current := filepath.Join(s.UpdatesDir, "current")
	previous := filepath.Join(s.UpdatesDir, "previous")
	if targetDir == "" {
		prior, hasPrior := linkTarget(previous)
		if err := os.Remove(previous); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := os.Remove(current); err != nil && !os.IsNotExist(err) {
			if hasPrior {
				_ = atomicSymlink(prior, previous, !paired)
			}
			return err
		}
		return nil
	}
	if runningDir != "" {
		if err := atomicSymlink(runningDir, previous, !paired); err != nil {
			return err
		}
	}
	return atomicSymlink(targetDir, current, !paired)
}

// Rollback handles the frozen rollback endpoint semantics.
func (s *Service) Rollback(ctx context.Context, target *string, restoreBackup bool, locale string) (string, error) {
	if s.RuntimeVersion == nil {
		return "", apperr.BadRequest("errors.appUpdate.rollbackUnsupported", nil)
	}
	if s.progressBusy() {
		return "", apperr.BadRequest("errors.appUpdate.rollbackWhileUpdating", nil)
	}
	if target == nil || strings.TrimSpace(*target) == "" {
		if restoreBackup {
			return "", apperr.BadRequest("errors.appUpdate.noRollbackTarget", nil)
		}
		previous := filepath.Join(s.UpdatesDir, "previous")
		if pTarget, ok := linkTarget(previous); ok {
			version, usable, _ := s.overlayState(pTarget)
			if usable && version != s.OverlayVersion {
				return s.rollbackTo(ctx, version, false, locale)
			}
		}
		if s.OverlayVersion != "" {
			return s.rollbackTo(ctx, "baseline", false, locale)
		}
		return s.rollbackTo(ctx, "", false, locale)
	}
	return s.rollbackTo(ctx, strings.TrimSpace(*target), restoreBackup, locale)
}

func (s *Service) rollbackTo(ctx context.Context, target string, restoreBackup bool, locale string) (string, error) {
	if target == "" {
		return "", apperr.BadRequest("errors.appUpdate.noRollbackTarget", nil)
	}
	current := filepath.Join(s.UpdatesDir, "current")
	if info, err := os.Lstat(current); err == nil && info.Mode()&os.ModeSymlink == 0 {
		return "", apperr.BadRequest("errors.appUpdate.currentLinkInvalid", nil)
	}
	running := s.OverlayVersion
	var targetDir, targetLabel, restoreVersion string
	var revisions []string
	if target == "baseline" {
		if running == "" {
			return "", apperr.BadRequest("errors.appUpdate.builtinRunning", nil)
		}
		targetLabel = i18n.T(locale, "settings.update.builtinVersion", nil)
		restoreVersion = s.baselineVersion(ctx)
		revisions = s.baselineRevisions()
	} else {
		if target == running {
			return "", apperr.BadRequest("errors.appUpdate.targetRunning", map[string]any{"version": target})
		}
		targetDir = filepath.Join(s.versionsDir(), "v"+sanitizeVersion(target))
		version, usable, reason := s.overlayState(targetDir)
		if !usable {
			var reasonParam any = ""
			if reason != nil {
				reasonParam = refMap(reason.Key, reason.Params)
			}
			return "", apperr.BadRequest("errors.appUpdate.targetUnavailable", map[string]any{
				"version": target, "reason": reasonParam,
			})
		}
		if version != target {
			return "", apperr.BadRequest("errors.appUpdate.rollbackVersionMismatch", map[string]any{
				"target": target, "version": version,
			})
		}
		heads, err := readManifestHeads(targetDir)
		if err != nil {
			return "", apperr.BadRequest("errors.appUpdate.rollbackDatabaseUnverified", nil)
		}
		revisions = heads
		restoreVersion = target
		targetLabel = "v" + target
	}
	liveRev, liveOK := db.ReadAlembicRevision(s.DBPath)
	if !liveOK || liveRev == "" || len(revisions) == 0 {
		return "", apperr.BadRequest("errors.appUpdate.rollbackDatabaseUnverified", nil)
	}
	backupPath := ""
	revisionForStage := ""
	if restoreBackup {
		if restoreVersion != "" {
			backupPath = s.latestBackupFor(restoreVersion)
		}
		revision := ""
		sidecar := map[string]any{}
		if backupPath != "" {
			revision, _ = db.ReadAlembicRevision(backupPath)
			sidecar = s.backupSidecar(backupPath)
		}
		sideRev, _ := sidecar["alembic_rev"].(string)
		sideFrom, _ := sidecar["from_version"].(string)
		if backupPath == "" || revision == "" || !containsString(revisions, revision) ||
			sideRev != revision || sideFrom != restoreVersion {
			if target == "baseline" {
				return "", apperr.BadRequest("errors.appUpdate.builtinBackupMissing", nil)
			}
			return "", apperr.BadRequest("errors.appUpdate.backupMissing", map[string]any{"version": restoreVersion})
		}
		revisionForStage = revision
	} else if !containsString(revisions, liveRev) {
		return "", apperr.BadRequest("errors.appUpdate.rollbackRequiresBackup", nil)
	}

	if _, err := s.backupDatabase(ctx); err != nil {
		return "", err
	}
	runningDir := ""
	if running != "" {
		candidate := filepath.Join(s.versionsDir(), "v"+sanitizeVersion(running))
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			runningDir = candidate
		}
	}
	var detail msgRef
	if backupPath != "" {
		if err := s.stageRestore(backupPath, targetLabel, revisionForStage, targetDir, runningDir); err != nil {
			return "", err
		}
		var targetParam any = targetLabel
		if target == "baseline" {
			targetParam = refMap("settings.update.builtinVersion", nil)
		}
		detail = msgRef{Key: "settings.update.rollbackRestore", Params: map[string]any{"target": targetParam}}
	} else {
		if err := s.switchRollbackLinks(targetDir, runningDir, false); err != nil {
			return "", err
		}
		var targetParam any = targetLabel
		if target == "baseline" {
			targetParam = refMap("settings.update.builtinVersion", nil)
		}
		detail = msgRef{Key: "settings.update.rollbackSwitch", Params: map[string]any{"target": targetParam}}
	}
	message := renderRef(locale, detail)
	log.Printf("update: rollback scheduled: %s", message)
	s.setProgress("restarting", detail, nil, nil, nil)
	if s.Restart != nil {
		s.Restart(43)
	}
	return message, nil
}

// ---------------------------------------------------------------------------
// Restore execution after graceful shutdown
// ---------------------------------------------------------------------------

func linkTargetPtr(link string) *string {
	target, ok := linkTarget(link)
	if !ok {
		return nil
	}
	return &target
}

func bootLink(path string) (*string, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return nil, fmt.Errorf("expected a boot symlink: %s", path)
	}
	target, ok := linkTarget(path)
	if !ok {
		return nil, fmt.Errorf("unreadable boot symlink: %s", path)
	}
	return &target, nil
}

func (s *Service) armRestore(archive string) error {
	updates := s.UpdatesDir
	current := filepath.Join(updates, "current")
	previous := filepath.Join(updates, "previous")
	originalCurrent, err := bootLink(current)
	if err != nil {
		return err
	}
	originalPrevious, err := bootLink(previous)
	if err != nil {
		return err
	}
	rev, ok := db.ReadAlembicRevision(archive)
	if !ok || rev == "" {
		return errors.New("current database archive has no verified revision")
	}
	journalPath := filepath.Join(s.stateDir(), restoreInProgressName)
	if s.OverlayVersion != "" {
		runningDir := filepath.Join(s.versionsDir(), "v"+sanitizeVersion(s.OverlayVersion))
		if _, usable, _ := s.overlayState(runningDir); !usable {
			return errors.New("the running overlay cannot be selected again")
		}
		if cur := linkTargetPtr(current); cur == nil || *cur != runningDir {
			if err := atomicSymlink(runningDir, current, false); err != nil {
				return err
			}
		}
	} else if originalCurrent == nil {
		// Point current at the journal file (not an overlay directory) so a
		// restart during the restore cannot adopt an overlay.
		if err := atomicSymlink(journalPath, current, false); err != nil {
			return err
		}
	}
	armedCurrent := linkTargetPtr(current)
	journal := restoreJournal{
		Archive:      archive,
		Revision:     rev,
		DB:           s.DBPath,
		Original:     restoreLinks{Current: originalCurrent, Previous: originalPrevious},
		ArmedCurrent: armedCurrent,
	}
	raw, err := json.Marshal(journal)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.stateDir(), 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(s.stateDir(), restoreInProgressName+".tmp")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, journalPath)
}

// ExecutePendingRestore applies a staged database restore. It must be called
// after the database has been closed during graceful shutdown.
func (s *Service) ExecutePendingRestore() {
	pendingPath := filepath.Join(s.stateDir(), restorePendingName)
	raw, err := os.ReadFile(pendingPath)
	if err != nil {
		return
	}
	_ = os.Remove(pendingPath)
	var data restorePending
	if err := json.Unmarshal(raw, &data); err != nil {
		log.Printf("update: ignoring unreadable restore request: %v", err)
		return
	}
	if data.Process != s.processToken {
		log.Printf("update: ignoring restore request from another process")
		return
	}
	if elapsed := s.Now().Sub(time.Unix(0, int64(data.RequestedAt*1e9))); elapsed > restorePendingTTL*time.Second {
		log.Printf("update: ignoring stale restore request")
		return
	}
	if data.Revision == "" || data.Backup == "" || s.DBPath == "" {
		log.Printf("update: ignoring incomplete restore request")
		return
	}
	if info, err := os.Stat(data.Backup); err != nil || info.IsDir() {
		log.Printf("update: restore backup missing: %s", data.Backup)
		return
	}
	if info, err := os.Stat(s.DBPath); err != nil || info.IsDir() {
		log.Printf("update: restore database missing: %s", s.DBPath)
		return
	}
	targetDir := ""
	if data.Links.Current != nil {
		targetDir = *data.Links.Current
		if _, usable, _ := s.overlayState(targetDir); !usable {
			log.Printf("update: staged rollback target no longer available: %s", targetDir)
			return
		}
	}
	runningDir := ""
	if data.Links.Previous != nil {
		runningDir = *data.Links.Previous
	}
	archive, err := s.backupDatabase(context.Background())
	if err != nil || archive == "" {
		log.Printf("update: failed to archive current database before restore: %v", err)
		return
	}
	if err := s.armRestore(archive); err != nil {
		log.Printf("update: failed to arm restore journal: %v", err)
		return
	}
	rev, err := db.ValidateSQLiteBackup(data.Backup)
	if err != nil || rev != data.Revision {
		log.Printf("update: restore backup validation failed (revision=%q, want=%q, err=%v)", rev, data.Revision, err)
		s.recoverInterruptedRestore()
		return
	}
	if err := db.RestoreSQLite(data.Backup, s.DBPath); err != nil {
		log.Printf("update: database restore failed: %v", err)
		s.recoverInterruptedRestore()
		return
	}
	if err := s.switchRollbackLinks(targetDir, runningDir, true); err != nil {
		log.Printf("update: boot link switch failed after restore: %v", err)
		s.recoverInterruptedRestore()
		return
	}
	log.Printf("update: restored database backup %s", filepath.Base(data.Backup))
	s.recoverInterruptedRestore()
}

// RecoverInterruptedRestore undoes an interrupted restore or clears a
// completed restore journal. Call before opening the database.
func (s *Service) RecoverInterruptedRestore() error {
	if s.RuntimeVersion == nil {
		return nil
	}
	journalPath := filepath.Join(s.stateDir(), restoreInProgressName)
	raw, err := os.ReadFile(journalPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var journal restoreJournal
	if err := json.Unmarshal(raw, &journal); err != nil {
		return fmt.Errorf("corrupt restore journal: %w", err)
	}
	current := linkTargetPtr(filepath.Join(s.UpdatesDir, "current"))
	if !sameLinkPtr(current, journal.ArmedCurrent) {
		// The link switch is the commit point; the restore already completed.
		if err := os.Remove(journalPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if journal.DB == "" || journal.Archive == "" {
		return errors.New("restore journal is incomplete")
	}
	if info, err := os.Stat(journal.DB); err != nil || info.IsDir() {
		return fmt.Errorf("cannot recover rollback: original SQLite database is missing: %s", journal.DB)
	}
	if rev, ok := db.ReadAlembicRevision(journal.Archive); !ok || rev != journal.Revision {
		return fmt.Errorf("cannot recover rollback: archive revision mismatch")
	}
	if err := db.RestoreSQLite(journal.Archive, journal.DB); err != nil {
		return fmt.Errorf("failed to undo interrupted restore: %w", err)
	}
	for _, item := range []struct {
		name   string
		link   string
		target *string
	}{
		{"previous", filepath.Join(s.UpdatesDir, "previous"), journal.Original.Previous},
		{"current", filepath.Join(s.UpdatesDir, "current"), journal.Original.Current},
	} {
		cur := linkTargetPtr(item.link)
		if sameLinkPtr(cur, item.target) {
			continue
		}
		if item.target == nil {
			_ = os.Remove(item.link)
		} else if err := atomicSymlink(*item.target, item.link, false); err != nil {
			return fmt.Errorf("failed to restore %s link: %w", item.name, err)
		}
	}
	if err := os.Remove(journalPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	log.Printf("update: undid interrupted database restore")
	return nil
}

func (s *Service) recoverInterruptedRestore() {
	if err := s.RecoverInterruptedRestore(); err != nil {
		log.Printf("update: recover interrupted restore failed: %v", err)
	}
}

// String helper for debug logging.
func (s *Service) String() string {
	return fmt.Sprintf("update[%s]", s.UpdatesDir)
}
