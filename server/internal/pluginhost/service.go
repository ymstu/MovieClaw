package pluginhost

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/db"
	"github.com/movieclaw/movieclaw/server/internal/events"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	StatePending  = "pending"
	StateActive   = "active"
	StateDisabled = "disabled"
	StateFailed   = "failed"

	VersionPending    = "pending"
	VersionActive     = "active"
	VersionRolledBack = "rolled_back"
	VersionFailed     = "failed"
)

// Options configures the plugin host service.
type Options struct {
	DB         *db.DB
	Box        *cryptox.SecretBox
	DataDir    string
	PubKey     string
	HTTPClient *http.Client
	LookupIP   func(ctx context.Context, host string) ([]net.IP, error)
	Runtime    RuntimeOptions
	Library    *library.Service
	// DisableScheduler keeps event processing running but suppresses plugin
	// scheduled tasks (SCHEDULER_ENABLED=false).
	DisableScheduler bool
}

// Service owns the WASM plugin runtime, persistence and lifecycle.
type Service struct {
	db               *db.DB
	box              *cryptox.SecretBox
	events           *events.Store
	dataDir          string
	pubKey           string
	httpClient       *http.Client
	lookupIP         func(ctx context.Context, host string) ([]net.IP, error)
	opts             RuntimeOptions
	runtime          *runtimeManager
	library          *library.Service
	schedulerEnabled bool

	mu           sync.Mutex
	active       map[string]*pluginRuntime
	started      bool
	stopCh       chan struct{}
	wg           sync.WaitGroup
	schedMu      sync.Mutex
	schedRunning bool
	strm         strmPrefetchState
}

// New creates a plugin host service and prepares its runtime.
func New(ctx context.Context, opts Options) (*Service, error) {
	if opts.DB == nil || opts.Box == nil {
		return nil, errors.New("pluginhost: DB and Box are required")
	}
	if opts.DataDir == "" {
		opts.DataDir = "wasm-plugins"
	}
	if opts.Runtime.MaxMemoryPages == 0 {
		opts.Runtime.MaxMemoryPages = uint32(envUint("MOVIECLAW_WASM_MEMORY_MB", 64) * 16) // pages of 64 KiB
	}
	if opts.Runtime.CallTimeout <= 0 {
		opts.Runtime.CallTimeout = time.Duration(envInt("MOVIECLAW_WASM_TIMEOUT_MS", 5000)) * time.Millisecond
	}
	if opts.Runtime.EventTimeout <= 0 {
		opts.Runtime.EventTimeout = time.Duration(envInt("MOVIECLAW_WASM_EVENT_TIMEOUT_MS", 30000)) * time.Millisecond
	}
	if opts.Runtime.Fuel == 0 {
		opts.Runtime.Fuel = envUint("MOVIECLAW_WASM_FUEL", 200000)
	}
	if opts.Runtime.MaxInstances <= 0 {
		opts.Runtime.MaxInstances = envInt("MOVIECLAW_WASM_MAX_INSTANCES", 4)
	}
	svc := &Service{
		db:               opts.DB,
		box:              opts.Box,
		events:           events.NewStore(opts.DB),
		dataDir:          opts.DataDir,
		pubKey:           opts.PubKey,
		httpClient:       opts.HTTPClient,
		lookupIP:         opts.LookupIP,
		opts:             opts.Runtime,
		library:          opts.Library,
		schedulerEnabled: !opts.DisableScheduler,
		active:           map[string]*pluginRuntime{},
		stopCh:           make(chan struct{}),
	}
	rm, err := newRuntimeManager(ctx, svc, opts.Runtime)
	if err != nil {
		return nil, err
	}
	svc.runtime = rm
	if err := svc.ensureBuiltinRows(ctx); err != nil {
		return nil, err
	}
	return svc, nil
}

func envInt(key string, fallback int) int {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	return fallback
}

func envUint(key string, fallback uint64) uint64 {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if v, err := strconv.ParseUint(raw, 10, 64); err == nil && v > 0 {
			return v
		}
	}
	return fallback
}

// SetHTTPClient overrides the outbound HTTP client (used by tests/embedding).
func (s *Service) SetHTTPClient(client *http.Client) { s.httpClient = client }

// SetLookupIP overrides DNS resolution for SSRF validation.
func (s *Service) SetLookupIP(fn func(ctx context.Context, host string) ([]net.IP, error)) {
	s.lookupIP = fn
}

// Start restores active plugins and starts the background event/schedule loop.
func (s *Service) Start(ctx context.Context) {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()
	s.Restore(ctx)
	s.startBuiltins(ctx)
	s.wg.Add(1)
	go s.loop(ctx)
}

func (s *Service) loop(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		case <-ticker.C:
			pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			_ = s.ProcessEventsOnce(pctx)
			cancel()
			if s.schedulerEnabled {
				s.kickSchedules(ctx)
			}
		}
	}
}

func (s *Service) kickSchedules(ctx context.Context) {
	s.schedMu.Lock()
	if s.schedRunning {
		s.schedMu.Unlock()
		return
	}
	s.schedRunning = true
	s.schedMu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.schedMu.Lock()
			s.schedRunning = false
			s.schedMu.Unlock()
		}()
		sctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
		_ = s.RunDueSchedules(sctx, time.Now().UTC())
	}()
}

// Close stops background work and releases all plugin instances.
func (s *Service) Close(ctx context.Context) {
	s.stopStrmPrefetch(ctx)
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
	} else {
		s.started = false
		close(s.stopCh)
		s.mu.Unlock()
		s.wg.Wait()
	}
	s.mu.Lock()
	runtimes := make([]*pluginRuntime, 0, len(s.active))
	for id, rt := range s.active {
		runtimes = append(runtimes, rt)
		delete(s.active, id)
	}
	s.mu.Unlock()
	for _, rt := range runtimes {
		_ = rt.Close(ctx)
	}
	if s.runtime != nil {
		s.runtime.close(ctx)
	}
}

// Restore re-initializes active, enabled plugins after a restart.
func (s *Service) Restore(ctx context.Context) {
	rows, err := s.listPlugins(ctx)
	if err != nil {
		return
	}
	for _, p := range rows {
		if !p.Enabled || p.ActiveVersion == nil || *p.ActiveVersion == "" {
			continue
		}
		if _, err := s.startRuntime(ctx, p.ID, *p.ActiveVersion, p); err != nil {
			msg := err.Error()
			_, _ = s.db.SQL.ExecContext(ctx,
				`UPDATE wasm_plugin SET state = ?, enabled = 0, last_error = ?, updated_at = ? WHERE id = ?`,
				StateFailed, msg, settings.FormatDBTime(time.Now().UTC()), p.ID)
			_ = s.disablePluginSchedules(ctx, p.ID)
		}
	}
}

// ---------------------------------------------------------------------------
// Persistence rows
// ---------------------------------------------------------------------------

type pluginRow struct {
	ID            string
	Name          string
	Publisher     string
	Description   string
	State         string
	Enabled       bool
	ActiveVersion *string
	LastError     *string
	CreatedAt     string
	UpdatedAt     string
}

type versionRow struct {
	ID            int64
	PluginID      string
	Version       string
	APIVersion    int
	ManifestJSON  string
	Manifest      Manifest
	WasmSHA256    string
	PackageSHA256 string
	Signature     string
	Entrypoint    string
	WasmPath      string
	WebDir        string
	Status        string
	CreatedAt     string
	ApprovedAt    *string
}

func (s *Service) listPlugins(ctx context.Context) ([]*pluginRow, error) {
	rows, err := s.db.SQL.QueryContext(ctx,
		`SELECT id, name, publisher, description, state, enabled, active_version, last_error, created_at, updated_at FROM wasm_plugin ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*pluginRow
	for rows.Next() {
		p, err := scanPluginRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func scanPluginRow(row interface{ Scan(...any) error }) (*pluginRow, error) {
	var p pluginRow
	var active, lastErr sql.NullString
	err := row.Scan(&p.ID, &p.Name, &p.Publisher, &p.Description, &p.State, &p.Enabled, &active, &lastErr, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if active.Valid {
		v := active.String
		p.ActiveVersion = &v
	}
	if lastErr.Valid {
		v := lastErr.String
		p.LastError = &v
	}
	return &p, nil
}

func (s *Service) getPlugin(ctx context.Context, id string) (*pluginRow, error) {
	return scanPluginRow(s.db.SQL.QueryRowContext(ctx,
		`SELECT id, name, publisher, description, state, enabled, active_version, last_error, created_at, updated_at FROM wasm_plugin WHERE id = ?`, id))
}

func scanVersionRow(row interface{ Scan(...any) error }) (*versionRow, error) {
	var v versionRow
	var approved sql.NullString
	err := row.Scan(&v.ID, &v.PluginID, &v.Version, &v.APIVersion, &v.ManifestJSON, &v.WasmSHA256, &v.PackageSHA256,
		&v.Signature, &v.Entrypoint, &v.WasmPath, &v.WebDir, &v.Status, &v.CreatedAt, &approved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if approved.Valid {
		x := approved.String
		v.ApprovedAt = &x
	}
	if err := json.Unmarshal([]byte(v.ManifestJSON), &v.Manifest); err != nil {
		return nil, fmt.Errorf("decode manifest for %s@%s: %w", v.PluginID, v.Version, err)
	}
	return &v, nil
}

const versionColumns = `id, plugin_id, version, api_version, manifest_json, wasm_sha256, package_sha256, signature, entrypoint, wasm_path, web_dir, status, created_at, approved_at`

func (s *Service) getVersion(ctx context.Context, pluginID, version string) (*versionRow, error) {
	return scanVersionRow(s.db.SQL.QueryRowContext(ctx,
		`SELECT `+versionColumns+` FROM wasm_plugin_version WHERE plugin_id = ? AND version = ?`, pluginID, version))
}

func (s *Service) listVersions(ctx context.Context, pluginID string) ([]*versionRow, error) {
	rows, err := s.db.SQL.QueryContext(ctx,
		`SELECT `+versionColumns+` FROM wasm_plugin_version WHERE plugin_id = ? ORDER BY id`, pluginID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*versionRow
	for rows.Next() {
		v, err := scanVersionRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Service) latestPendingVersion(ctx context.Context, pluginID string) (*versionRow, error) {
	return scanVersionRow(s.db.SQL.QueryRowContext(ctx,
		`SELECT `+versionColumns+` FROM wasm_plugin_version WHERE plugin_id = ? AND status = ? ORDER BY id DESC LIMIT 1`,
		pluginID, VersionPending))
}

func (s *Service) approvedPermissions(ctx context.Context, pluginID string) (map[string]bool, error) {
	rows, err := s.db.SQL.QueryContext(ctx, `SELECT permission, approved FROM wasm_plugin_permission WHERE plugin_id = ?`, pluginID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		var approved bool
		if err := rows.Scan(&name, &approved); err != nil {
			return nil, err
		}
		out[name] = approved
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Files
// ---------------------------------------------------------------------------

func (s *Service) pluginDir(pluginID string) string {
	return filepath.Join(s.dataDir, pluginID)
}

func (s *Service) absDataPath(rel string) string {
	if rel == "" {
		return ""
	}
	return filepath.Join(s.dataDir, filepath.FromSlash(rel))
}

func (s *Service) writeVersionFiles(pluginID, version string, pkg *ParsedPackage) (wasmRel, webRel string, err error) {
	root := filepath.Join(s.pluginDir(pluginID), version)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(root)
		}
	}()
	wasmRel = filepath.ToSlash(filepath.Join(pluginID, version, "plugin.wasm"))
	wasmPath := filepath.Join(root, "plugin.wasm")
	if err := os.WriteFile(wasmPath, pkg.Wasm, 0o644); err != nil {
		return "", "", err
	}
	if len(pkg.WebFiles) > 0 {
		webRoot := filepath.Join(root, "web")
		if err := os.MkdirAll(webRoot, 0o755); err != nil {
			return "", "", err
		}
		for rel, data := range pkg.WebFiles {
			if !cleanRelativePath(rel) {
				return "", "", apperr.BadRequest("wasmPlugins.errors.pathTraversal", map[string]any{"path": rel})
			}
			dest := filepath.Join(webRoot, filepath.FromSlash(rel))
			if !strings.HasPrefix(dest, webRoot+string(filepath.Separator)) && dest != webRoot {
				return "", "", apperr.BadRequest("wasmPlugins.errors.pathTraversal", map[string]any{"path": rel})
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return "", "", err
			}
			if err := os.WriteFile(dest, data, 0o644); err != nil {
				return "", "", err
			}
		}
		webRel = filepath.ToSlash(filepath.Join(pluginID, version, "web"))
	}
	cleanup = false
	return wasmRel, webRel, nil
}

func (s *Service) readVersionWasm(v *versionRow) ([]byte, error) {
	path := s.absDataPath(v.WasmPath)
	if !strings.HasPrefix(path, s.dataDir) {
		return nil, apperr.BadRequest("wasmPlugins.errors.pathTraversal", map[string]any{"path": v.WasmPath})
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	return raw, nil
}

// ---------------------------------------------------------------------------
// Install / approve / enable / rollback / uninstall
// ---------------------------------------------------------------------------

// InstallPackage verifies and stores a package as a pending version.
func (s *Service) InstallPackage(ctx context.Context, filename string, data []byte, rawManifest, rawSignature string) (*PluginView, error) {
	pkg, err := ParsePackage(filename, data, rawManifest, rawSignature, s.pubKey)
	if err != nil {
		return nil, mapPluginError(err)
	}
	if _, reserved := builtinDef(pkg.Manifest.ID); reserved {
		return nil, apperr.Conflict("wasmPlugins.errors.builtinManaged", map[string]any{"plugin": pkg.Manifest.ID})
	}
	now := settings.FormatDBTime(time.Now().UTC())
	p, err := s.getPlugin(ctx, pkg.Manifest.ID)
	if err != nil {
		return nil, err
	}
	if p != nil {
		existing, err := s.getVersion(ctx, pkg.Manifest.ID, pkg.Manifest.Version)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			return nil, apperr.Conflict("wasmPlugins.errors.versionExists", map[string]any{"version": pkg.Manifest.Version})
		}
	}
	wasmRel, webRel, err := s.writeVersionFiles(pkg.Manifest.ID, pkg.Manifest.Version, pkg)
	if err != nil {
		return nil, mapPluginError(err)
	}
	manifestJSON := string(pkg.ManifestJSON)
	if len(pkg.ManifestJSON) == 0 {
		raw, _ := json.Marshal(pkg.Manifest)
		manifestJSON = string(raw)
	}
	if p == nil {
		_, err = s.db.SQL.ExecContext(ctx,
			`INSERT INTO wasm_plugin (id, name, publisher, description, state, enabled, active_version, last_error, created_at, updated_at)
			 VALUES (?,?,?,?,?,0,NULL,NULL,?,?)`,
			pkg.Manifest.ID, pkg.Manifest.Name, pkg.Manifest.Publisher, pkg.Manifest.Description, StatePending, now, now)
		if err != nil {
			_ = os.RemoveAll(filepath.Join(s.pluginDir(pkg.Manifest.ID), pkg.Manifest.Version))
			return nil, err
		}
	} else {
		_, err = s.db.SQL.ExecContext(ctx,
			`UPDATE wasm_plugin SET name = ?, publisher = ?, description = ?, updated_at = ? WHERE id = ?`,
			pkg.Manifest.Name, pkg.Manifest.Publisher, pkg.Manifest.Description, now, pkg.Manifest.ID)
		if err != nil {
			_ = os.RemoveAll(filepath.Join(s.pluginDir(pkg.Manifest.ID), pkg.Manifest.Version))
			return nil, err
		}
	}
	_, err = s.db.SQL.ExecContext(ctx,
		`INSERT INTO wasm_plugin_version (plugin_id, version, api_version, manifest_json, wasm_sha256, package_sha256, signature, entrypoint, wasm_path, web_dir, status, created_at, approved_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,NULL)`,
		pkg.Manifest.ID, pkg.Manifest.Version, pkg.Manifest.APIVersion, manifestJSON, pkg.WasmSHA256, pkg.PackageSHA256,
		pkg.Signature, pkg.Manifest.Entrypoint, wasmRel, webRel, VersionPending, now)
	if err != nil {
		_ = os.RemoveAll(filepath.Join(s.pluginDir(pkg.Manifest.ID), pkg.Manifest.Version))
		return nil, err
	}
	for _, name := range pkg.Manifest.DeclaredPermissions() {
		details, _ := json.Marshal(pkg.Manifest.PermissionDetails(name))
		_, err = s.db.SQL.ExecContext(ctx,
			`INSERT INTO wasm_plugin_permission (plugin_id, permission, details_json, approved, approved_at) VALUES (?,?,?,0,NULL)
			 ON CONFLICT(plugin_id, permission) DO UPDATE SET details_json = excluded.details_json`,
			pkg.Manifest.ID, name, string(details))
		if err != nil {
			return nil, err
		}
	}
	s.audit(ctx, pkg.Manifest.ID, "package.upload", map[string]any{"version": pkg.Manifest.Version, "sha256": pkg.WasmSHA256})
	return s.view(ctx, pkg.Manifest.ID)
}

// Approve approves a pending version and its declared permissions, then
// activates it (rolling back automatically when initialization fails).
func (s *Service) Approve(ctx context.Context, pluginID string, requestedPerms []string) (*PluginView, error) {
	if _, ok := builtinDef(pluginID); ok {
		return nil, apperr.Conflict("wasmPlugins.errors.builtinManaged", map[string]any{"plugin": pluginID})
	}
	p, err := s.getPlugin(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	v, err := s.latestPendingVersion(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, apperr.Conflict("wasmPlugins.errors.noPending", nil)
	}
	declared := v.Manifest.DeclaredPermissions()
	declaredSet := map[string]bool{}
	for _, n := range declared {
		declaredSet[n] = true
	}
	if requestedPerms == nil {
		requestedPerms = declared
	}
	reqSet := map[string]bool{}
	for _, n := range requestedPerms {
		if !declaredSet[n] {
			return nil, apperr.BadRequest("wasmPlugins.errors.permissionUnknown", map[string]any{"permission": n})
		}
		reqSet[n] = true
	}
	now := settings.FormatDBTime(time.Now().UTC())
	for _, n := range requestedPerms {
		if _, err := s.db.SQL.ExecContext(ctx,
			`UPDATE wasm_plugin_permission SET approved = 1, approved_at = ? WHERE plugin_id = ? AND permission = ?`, now, pluginID, n); err != nil {
			return nil, err
		}
	}
	approved, err := s.approvedPermissions(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	for n := range approved {
		approved[n] = approved[n] && declaredSet[n]
	}
	wasm, err := s.readVersionWasm(v)
	if err != nil {
		return nil, err
	}
	if _, err := s.runtime.compile(ctx, pluginID, v.Version, wasm); err != nil {
		s.markApproveFailure(ctx, p, v, err)
		return nil, err
	}
	// Disabled plugins keep the new approved version without starting it.
	shouldRun := p.Enabled || p.State == StatePending || p.ActiveVersion == nil
	if shouldRun {
		newRT, err := s.runtime.newPluginRuntime(ctx, pluginID, v.Version, v.Manifest, approved)
		if err != nil {
			s.markApproveFailure(ctx, p, v, err)
			return nil, err
		}
		s.mu.Lock()
		old := s.active[pluginID]
		s.active[pluginID] = newRT
		s.mu.Unlock()
		if old != nil {
			_ = old.Close(ctx)
		}
	}
	if p.ActiveVersion != nil && *p.ActiveVersion != "" && *p.ActiveVersion != v.Version {
		_, _ = s.db.SQL.ExecContext(ctx,
			`UPDATE wasm_plugin_version SET status = ? WHERE plugin_id = ? AND version = ?`, VersionRolledBack, pluginID, *p.ActiveVersion)
	}
	_, _ = s.db.SQL.ExecContext(ctx,
		`UPDATE wasm_plugin_version SET status = ?, approved_at = ? WHERE id = ?`, VersionActive, now, v.ID)
	newState := p.State
	enabled := p.Enabled
	if shouldRun {
		newState = StateActive
		enabled = true
	} else if p.State == StatePending {
		newState = StateDisabled
	}
	_, err = s.db.SQL.ExecContext(ctx,
		`UPDATE wasm_plugin SET state = ?, enabled = ?, active_version = ?, last_error = NULL, updated_at = ? WHERE id = ?`,
		newState, enabled, v.Version, now, pluginID)
	if err != nil {
		return nil, err
	}
	if shouldRun {
		s.syncPluginIntegration(ctx, pluginID, v.Manifest)
	}
	s.audit(ctx, pluginID, "package.approve", map[string]any{"version": v.Version, "permissions": requestedPerms})
	return s.view(ctx, pluginID)
}

func (s *Service) markApproveFailure(ctx context.Context, p *pluginRow, v *versionRow, err error) {
	now := settings.FormatDBTime(time.Now().UTC())
	_, _ = s.db.SQL.ExecContext(ctx, `UPDATE wasm_plugin_version SET status = ? WHERE id = ?`, VersionFailed, v.ID)
	if p.ActiveVersion == nil || *p.ActiveVersion == "" {
		_, _ = s.db.SQL.ExecContext(ctx,
			`UPDATE wasm_plugin SET state = ?, enabled = 0, last_error = ?, updated_at = ? WHERE id = ?`,
			StateFailed, truncate(err.Error(), 500), now, p.ID)
	} else {
		_, _ = s.db.SQL.ExecContext(ctx,
			`UPDATE wasm_plugin SET last_error = ?, updated_at = ? WHERE id = ?`, truncate(err.Error(), 500), now, p.ID)
	}
}

// SetEnabled enables or disables an approved plugin.
func (s *Service) SetEnabled(ctx context.Context, pluginID string, enabled bool) (*PluginView, error) {
	if _, ok := builtinDef(pluginID); ok {
		row, err := s.builtinRow(ctx, pluginID)
		if err != nil {
			return nil, err
		}
		if row != nil && row.Enabled == enabled {
			return s.builtinView(ctx, pluginID)
		}
		if err := s.setBuiltinEnabled(ctx, pluginID, enabled); err != nil {
			return nil, err
		}
		if enabled {
			s.onBuiltinEnabled(ctx, pluginID)
			s.audit(ctx, pluginID, "plugin.enable", map[string]any{"version": builtinVersion(pluginID)})
		} else {
			s.onBuiltinDisabled(ctx, pluginID)
			s.audit(ctx, pluginID, "plugin.disable", map[string]any{"version": builtinVersion(pluginID)})
		}
		return s.builtinView(ctx, pluginID)
	}
	p, err := s.getPlugin(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	if p.ActiveVersion == nil || *p.ActiveVersion == "" {
		return nil, apperr.Conflict("wasmPlugins.errors.notApproved", nil)
	}
	v, err := s.getVersion(ctx, pluginID, *p.ActiveVersion)
	if err != nil {
		return nil, err
	}
	if v == nil || v.Status == VersionPending {
		return nil, apperr.Conflict("wasmPlugins.errors.notApproved", nil)
	}
	now := settings.FormatDBTime(time.Now().UTC())
	if enabled {
		if _, err := s.startRuntime(ctx, pluginID, v.Version, p); err != nil {
			_, _ = s.db.SQL.ExecContext(ctx,
				`UPDATE wasm_plugin SET state = ?, enabled = 0, last_error = ?, updated_at = ? WHERE id = ?`,
				StateFailed, truncate(err.Error(), 500), now, pluginID)
			return nil, err
		}
		_, _ = s.db.SQL.ExecContext(ctx,
			`UPDATE wasm_plugin SET state = ?, enabled = 1, last_error = NULL, updated_at = ? WHERE id = ?`, StateActive, now, pluginID)
		s.syncPluginIntegration(ctx, pluginID, v.Manifest)
		s.audit(ctx, pluginID, "plugin.enable", map[string]any{"version": v.Version})
	} else {
		s.stopRuntime(ctx, pluginID)
		_ = s.disablePluginSchedules(ctx, pluginID)
		_, _ = s.db.SQL.ExecContext(ctx,
			`UPDATE wasm_plugin SET state = ?, enabled = 0, updated_at = ? WHERE id = ?`, StateDisabled, now, pluginID)
		s.audit(ctx, pluginID, "plugin.disable", map[string]any{"version": v.Version})
	}
	return s.view(ctx, pluginID)
}

func (s *Service) startRuntime(ctx context.Context, pluginID, version string, p *pluginRow) (*pluginRuntime, error) {
	v, err := s.getVersion(ctx, pluginID, version)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	approved, err := s.approvedPermissions(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	declared := map[string]bool{}
	for _, n := range v.Manifest.DeclaredPermissions() {
		declared[n] = true
	}
	for n := range approved {
		approved[n] = approved[n] && declared[n]
	}
	wasm, err := s.readVersionWasm(v)
	if err != nil {
		return nil, err
	}
	if _, err := s.runtime.compile(ctx, pluginID, version, wasm); err != nil {
		return nil, err
	}
	newRT, err := s.runtime.newPluginRuntime(ctx, pluginID, version, v.Manifest, approved)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	old := s.active[pluginID]
	s.active[pluginID] = newRT
	s.mu.Unlock()
	if old != nil {
		_ = old.Close(ctx)
	}
	return newRT, nil
}

func (s *Service) stopRuntime(ctx context.Context, pluginID string) {
	s.mu.Lock()
	rt := s.active[pluginID]
	delete(s.active, pluginID)
	s.mu.Unlock()
	if rt != nil {
		_ = rt.Close(ctx)
	}
}

// Rollback activates the previous approved version.
func (s *Service) Rollback(ctx context.Context, pluginID string) (*PluginView, error) {
	if _, ok := builtinDef(pluginID); ok {
		return nil, apperr.Conflict("wasmPlugins.errors.builtinManaged", map[string]any{"plugin": pluginID})
	}
	p, err := s.getPlugin(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	if p.ActiveVersion == nil || *p.ActiveVersion == "" {
		return nil, apperr.Conflict("wasmPlugins.errors.notApproved", nil)
	}
	versions, err := s.listVersions(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	var current *versionRow
	for _, v := range versions {
		if v.Version == *p.ActiveVersion {
			current = v
			break
		}
	}
	if current == nil {
		return nil, apperr.Conflict("wasmPlugins.errors.noRollback", nil)
	}
	var target *versionRow
	for i := len(versions) - 1; i >= 0; i-- {
		v := versions[i]
		if v.ID >= current.ID || v.ApprovedAt == nil {
			continue
		}
		if v.Status == VersionRolledBack || v.Status == VersionActive {
			target = v
			break
		}
	}
	if target == nil {
		return nil, apperr.Conflict("wasmPlugins.errors.noRollback", nil)
	}
	now := settings.FormatDBTime(time.Now().UTC())
	if p.Enabled {
		if _, err := s.startRuntime(ctx, pluginID, target.Version, p); err != nil {
			return nil, err
		}
	}
	_, _ = s.db.SQL.ExecContext(ctx,
		`UPDATE wasm_plugin_version SET status = ? WHERE plugin_id = ? AND version = ?`, VersionRolledBack, pluginID, *p.ActiveVersion)
	_, _ = s.db.SQL.ExecContext(ctx,
		`UPDATE wasm_plugin_version SET status = ? WHERE plugin_id = ? AND version = ?`, VersionActive, pluginID, target.Version)
	_, err = s.db.SQL.ExecContext(ctx,
		`UPDATE wasm_plugin SET active_version = ?, state = ?, last_error = NULL, updated_at = ? WHERE id = ?`,
		target.Version, map[bool]string{true: StateActive, false: StateDisabled}[p.Enabled], now, pluginID)
	if err != nil {
		return nil, err
	}
	if p.Enabled {
		s.syncPluginIntegration(ctx, pluginID, target.Manifest)
	}
	s.audit(ctx, pluginID, "package.rollback", map[string]any{"from": *p.ActiveVersion, "to": target.Version})
	return s.view(ctx, pluginID)
}

// Uninstall removes a plugin; plugin settings/KV/logs are kept unless purge is
// true.
func (s *Service) Uninstall(ctx context.Context, pluginID string, purge bool) error {
	if _, ok := builtinDef(pluginID); ok {
		return apperr.Conflict("wasmPlugins.errors.builtinManaged", map[string]any{"plugin": pluginID})
	}
	p, err := s.getPlugin(ctx, pluginID)
	if err != nil {
		return err
	}
	if p == nil {
		return apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	versions, _ := s.listVersions(ctx, pluginID)
	s.stopRuntime(ctx, pluginID)
	_ = s.disablePluginSchedules(ctx, pluginID)
	_, _ = s.db.SQL.ExecContext(ctx, `DELETE FROM scheduled_task WHERE task_key LIKE ?`, "wasm:"+pluginID+":%")
	_, _ = s.db.SQL.ExecContext(ctx, `DELETE FROM event_consumer WHERE consumer_id = ?`, consumerID(pluginID))
	for _, v := range versions {
		s.runtime.dropCompiled(ctx, pluginID, v.Version)
	}
	_ = os.RemoveAll(s.pluginDir(pluginID))
	_, _ = s.db.SQL.ExecContext(ctx, `DELETE FROM wasm_plugin_permission WHERE plugin_id = ?`, pluginID)
	_, _ = s.db.SQL.ExecContext(ctx, `DELETE FROM wasm_plugin_version WHERE plugin_id = ?`, pluginID)
	_, _ = s.db.SQL.ExecContext(ctx, `DELETE FROM wasm_plugin WHERE id = ?`, pluginID)
	if purge {
		for _, table := range []string{"wasm_plugin_setting", "wasm_plugin_kv", "wasm_plugin_log", "wasm_plugin_audit", "wasm_plugin_dead_letter"} {
			_, _ = s.db.SQL.ExecContext(ctx, `DELETE FROM `+table+` WHERE plugin_id = ?`, pluginID)
		}
	} else {
		s.audit(ctx, pluginID, "plugin.uninstall", map[string]any{"purge": false})
	}
	return nil
}

// ---------------------------------------------------------------------------
// Settings
// ---------------------------------------------------------------------------

type SettingsFieldView struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Type     string   `json:"type"`
	Secret   bool     `json:"secret"`
	Required bool     `json:"required"`
	Options  []string `json:"options,omitempty"`
	Minimum  *float64 `json:"minimum,omitempty"`
	Maximum  *float64 `json:"maximum,omitempty"`
	Integer  bool     `json:"integer,omitempty"`
	ItemType string   `json:"item_type,omitempty"`
	Value    any      `json:"value"`
	HasValue bool     `json:"has_value"`
}

type SettingsView struct {
	PluginID string              `json:"plugin_id"`
	Fields   []SettingsFieldView `json:"fields"`
	Values   map[string]any      `json:"values"`
}

const secretMask = "********"

func (s *Service) activeManifest(ctx context.Context, pluginID string) (*pluginRow, *versionRow, error) {
	p, err := s.getPlugin(ctx, pluginID)
	if err != nil {
		return nil, nil, err
	}
	if p == nil {
		return nil, nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	var v *versionRow
	if p.ActiveVersion != nil && *p.ActiveVersion != "" {
		v, err = s.getVersion(ctx, pluginID, *p.ActiveVersion)
		if err != nil {
			return nil, nil, err
		}
	}
	if v == nil {
		v, err = s.latestPendingVersion(ctx, pluginID)
		if err != nil {
			return nil, nil, err
		}
	}
	if v == nil {
		return nil, nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	return p, v, nil
}

func (s *Service) storedSettings(ctx context.Context, pluginID string) (map[string]storedSetting, error) {
	rows, err := s.db.SQL.QueryContext(ctx,
		`SELECT "key", value_json, encrypted FROM wasm_plugin_setting WHERE plugin_id = ?`, pluginID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]storedSetting{}
	for rows.Next() {
		var key, raw string
		var enc int
		if err := rows.Scan(&key, &raw, &enc); err != nil {
			return nil, err
		}
		var value any
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			continue
		}
		out[key] = storedSetting{Value: value, Encrypted: enc == 1}
	}
	return out, rows.Err()
}

type storedSetting struct {
	Value     any
	Encrypted bool
}

func (s *Service) settingsValues(ctx context.Context, pluginID string, manifest Manifest, includeSecrets bool) (map[string]any, error) {
	out := map[string]any{}
	if manifest.Permissions.Settings == nil {
		return out, nil
	}
	stored, err := s.storedSettings(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	for _, f := range manifest.Permissions.Settings.Fields {
		val, ok := stored[f.Key]
		if !ok {
			if f.Default != nil {
				out[f.Key] = normalizeSettingValue(f.Default)
			}
			continue
		}
		if f.Secret {
			if !includeSecrets {
				continue
			}
			plain, _ := val.Value.(string)
			if val.Encrypted && cryptox.IsEncrypted(plain) {
				if dec, err := s.box.Decrypt(plain); err == nil {
					plain = dec
				}
			}
			out[f.Key] = plain
			continue
		}
		out[f.Key] = val.Value
	}
	return out, nil
}

func (s *Service) pluginConfigJSON(ctx context.Context, pluginID string, manifest Manifest) ([]byte, error) {
	values, err := s.settingsValues(ctx, pluginID, manifest, false)
	if err != nil {
		return nil, err
	}
	cfg := map[string]any{
		"settings": values,
		"plugin": map[string]any{
			"id":      manifest.ID,
			"version": manifest.Version,
		},
	}
	return json.Marshal(cfg)
}

func (s *Service) GetSettings(ctx context.Context, pluginID string) (*SettingsView, error) {
	var manifest Manifest
	if def, ok := builtinDef(pluginID); ok {
		manifest = def.Manifest
	} else {
		_, v, err := s.activeManifest(ctx, pluginID)
		if err != nil {
			return nil, err
		}
		manifest = v.Manifest
	}
	view := &SettingsView{PluginID: pluginID, Values: map[string]any{}}
	if manifest.Permissions.Settings == nil {
		return view, nil
	}
	stored, err := s.storedSettings(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	for _, f := range manifest.Permissions.Settings.Fields {
		fv := SettingsFieldView{Key: f.Key, Label: f.Label, Type: f.Type, Secret: f.Secret, Required: f.Required, Options: f.Options,
			Minimum: f.Minimum, Maximum: f.Maximum, Integer: f.Integer, ItemType: f.ItemType}
		st, ok := stored[f.Key]
		switch {
		case f.Secret:
			if ok {
				plain, _ := st.Value.(string)
				if st.Encrypted && cryptox.IsEncrypted(plain) {
					if dec, err := s.box.Decrypt(plain); err == nil {
						plain = dec
					}
				}
				fv.HasValue = plain != ""
				if fv.HasValue {
					fv.Value = secretMask
				} else {
					fv.Value = ""
				}
			} else if def, ok := f.Default.(string); ok && def != "" {
				fv.HasValue = true
				fv.Value = secretMask
			} else {
				fv.Value = ""
			}
		case ok:
			fv.Value = st.Value
			fv.HasValue = true
		default:
			if f.Default != nil {
				fv.Value = normalizeSettingValue(f.Default)
				fv.HasValue = true
			} else {
				fv.Value = zeroValueForField(f)
			}
		}
		view.Fields = append(view.Fields, fv)
		view.Values[f.Key] = fv.Value
	}
	return view, nil
}

func zeroValueForField(f SettingsField) any {
	switch f.Type {
	case "boolean":
		return false
	case "number":
		return 0
	default:
		return ""
	}
}

// UpdateSettings validates and saves settings, then re-initializes the plugin.
type pendingSettingWrite struct {
	field SettingsField
	value any
}

func validateSettingWrites(manifest Manifest, values map[string]any) ([]pendingSettingWrite, error) {
	if manifest.Permissions.Settings == nil {
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidSettings", map[string]any{"reason": "plugin has no settings"})
	}
	var writes []pendingSettingWrite
	for key, raw := range values {
		f := manifest.SettingsFieldByKey(key)
		if f == nil {
			return nil, apperr.BadRequest("wasmPlugins.errors.invalidSettings", map[string]any{"reason": "unknown field " + key})
		}
		val := normalizeSettingValue(raw)
		if f.Secret {
			str, ok := val.(string)
			if !ok {
				return nil, apperr.BadRequest("wasmPlugins.errors.invalidSettings", map[string]any{"reason": "field " + key + " must be a string"})
			}
			if str == secretMask {
				continue
			}
			writes = append(writes, pendingSettingWrite{field: *f, value: str})
			continue
		}
		if !settingsValueMatches(*f, val) {
			return nil, apperr.BadRequest("wasmPlugins.errors.invalidSettings", map[string]any{"reason": "invalid value for " + key})
		}
		writes = append(writes, pendingSettingWrite{field: *f, value: val})
	}
	return writes, nil
}

func (s *Service) writeSettingWrites(ctx context.Context, pluginID string, writes []pendingSettingWrite) error {
	now := settings.FormatDBTime(time.Now().UTC())
	for _, w := range writes {
		storedValue := w.value
		encrypted := 0
		if w.field.Secret {
			if str, ok := w.value.(string); ok && str != "" {
				enc, err := s.box.Encrypt(str)
				if err != nil {
					return err
				}
				storedValue = enc
				encrypted = 1
			}
		}
		raw, err := json.Marshal(storedValue)
		if err != nil {
			return err
		}
		_, err = s.db.SQL.ExecContext(ctx,
			`INSERT INTO wasm_plugin_setting (plugin_id, "key", value_json, encrypted, updated_at) VALUES (?,?,?,?,?)
			 ON CONFLICT(plugin_id, "key") DO UPDATE SET value_json = excluded.value_json, encrypted = excluded.encrypted, updated_at = excluded.updated_at`,
			pluginID, w.field.Key, string(raw), encrypted, now)
		if err != nil {
			return err
		}
	}
	return nil
}

// UpdateSettings validates and saves settings, then re-initializes the plugin.
func (s *Service) UpdateSettings(ctx context.Context, pluginID string, values map[string]any) (*SettingsView, error) {
	if def, ok := builtinDef(pluginID); ok {
		writes, err := validateSettingWrites(def.Manifest, values)
		if err != nil {
			return nil, err
		}
		if err := s.writeSettingWrites(ctx, pluginID, writes); err != nil {
			return nil, err
		}
		s.audit(ctx, pluginID, "settings.update", map[string]any{"keys": sortedKeys(values)})
		s.onBuiltinConfigChanged(ctx, pluginID)
		return s.GetSettings(ctx, pluginID)
	}
	p, v, err := s.activeManifest(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	writes, err := validateSettingWrites(v.Manifest, values)
	if err != nil {
		return nil, err
	}
	stored, err := s.storedSettings(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if err := s.writeSettingWrites(ctx, pluginID, writes); err != nil {
		return nil, err
	}
	if p.Enabled {
		approved, err := s.approvedPermissions(ctx, pluginID)
		if err != nil {
			return nil, err
		}
		declared := map[string]bool{}
		for _, n := range v.Manifest.DeclaredPermissions() {
			declared[n] = true
		}
		for n := range approved {
			approved[n] = approved[n] && declared[n]
		}
		wasm, err := s.readVersionWasm(v)
		if err != nil {
			return nil, err
		}
		if _, err := s.runtime.compile(ctx, pluginID, v.Version, wasm); err != nil {
			return nil, err
		}
		newRT, err := s.runtime.newPluginRuntime(ctx, pluginID, v.Version, v.Manifest, approved)
		if err != nil {
			s.restoreSettings(ctx, pluginID, stored)
			return nil, err
		}
		s.mu.Lock()
		old := s.active[pluginID]
		s.active[pluginID] = newRT
		s.mu.Unlock()
		if old != nil {
			_ = old.Close(ctx)
		}
	}
	s.audit(ctx, pluginID, "settings.update", map[string]any{"keys": sortedKeys(values)})
	return s.GetSettings(ctx, pluginID)
}

// ResetSettings removes saved settings so schema defaults apply again.
func (s *Service) ResetSettings(ctx context.Context, pluginID string) (*SettingsView, error) {
	if def, ok := builtinDef(pluginID); ok {
		if def.Manifest.Permissions.Settings == nil {
			return nil, apperr.BadRequest("wasmPlugins.errors.invalidSettings", map[string]any{"reason": "plugin has no settings"})
		}
		if _, err := s.db.SQL.ExecContext(ctx, `DELETE FROM wasm_plugin_setting WHERE plugin_id = ?`, pluginID); err != nil {
			return nil, err
		}
		s.audit(ctx, pluginID, "settings.reset", map[string]any{})
		s.onBuiltinConfigChanged(ctx, pluginID)
		return s.GetSettings(ctx, pluginID)
	}
	p, v, err := s.activeManifest(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if v.Manifest.Permissions.Settings == nil {
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidSettings", map[string]any{"reason": "plugin has no settings"})
	}
	stored, err := s.storedSettings(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.SQL.ExecContext(ctx, `DELETE FROM wasm_plugin_setting WHERE plugin_id = ?`, pluginID); err != nil {
		return nil, err
	}
	if p.Enabled {
		approved, err := s.approvedPermissions(ctx, pluginID)
		if err != nil {
			return nil, err
		}
		declared := map[string]bool{}
		for _, n := range v.Manifest.DeclaredPermissions() {
			declared[n] = true
		}
		for n := range approved {
			approved[n] = approved[n] && declared[n]
		}
		wasm, err := s.readVersionWasm(v)
		if err != nil {
			return nil, err
		}
		if _, err := s.runtime.compile(ctx, pluginID, v.Version, wasm); err != nil {
			return nil, err
		}
		newRT, err := s.runtime.newPluginRuntime(ctx, pluginID, v.Version, v.Manifest, approved)
		if err != nil {
			s.restoreSettings(ctx, pluginID, stored)
			return nil, err
		}
		s.mu.Lock()
		old := s.active[pluginID]
		s.active[pluginID] = newRT
		s.mu.Unlock()
		if old != nil {
			_ = old.Close(ctx)
		}
	}
	s.audit(ctx, pluginID, "settings.reset", map[string]any{})
	return s.GetSettings(ctx, pluginID)
}

func (s *Service) restoreSettings(ctx context.Context, pluginID string, stored map[string]storedSetting) {
	now := settings.FormatDBTime(time.Now().UTC())
	_, _ = s.db.SQL.ExecContext(ctx, `DELETE FROM wasm_plugin_setting WHERE plugin_id = ?`, pluginID)
	for key, st := range stored {
		raw, _ := json.Marshal(st.Value)
		enc := 0
		if st.Encrypted {
			enc = 1
		}
		_, _ = s.db.SQL.ExecContext(ctx,
			`INSERT INTO wasm_plugin_setting (plugin_id, "key", value_json, encrypted, updated_at) VALUES (?,?,?,?,?)`,
			pluginID, key, string(raw), enc, now)
	}
}

func (s *Service) setSettingValue(ctx context.Context, pluginID string, f SettingsField, value any) error {
	storedValue := value
	encrypted := 0
	if f.Secret {
		if str, ok := value.(string); ok && str != "" {
			enc, err := s.box.Encrypt(str)
			if err != nil {
				return err
			}
			storedValue = enc
			encrypted = 1
		}
	}
	raw, err := json.Marshal(storedValue)
	if err != nil {
		return err
	}
	now := settings.FormatDBTime(time.Now().UTC())
	_, err = s.db.SQL.ExecContext(ctx,
		`INSERT INTO wasm_plugin_setting (plugin_id, "key", value_json, encrypted, updated_at) VALUES (?,?,?,?,?)
		 ON CONFLICT(plugin_id, "key") DO UPDATE SET value_json = excluded.value_json, encrypted = excluded.encrypted, updated_at = excluded.updated_at`,
		pluginID, f.Key, string(raw), encrypted, now)
	return err
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---------------------------------------------------------------------------
// Views, logs, dead letters, web
// ---------------------------------------------------------------------------

type PermissionView struct {
	Name     string         `json:"name"`
	Details  map[string]any `json:"details"`
	Approved bool           `json:"approved"`
}

type VersionView struct {
	Version    string  `json:"version"`
	APIVersion int     `json:"api_version"`
	Status     string  `json:"status"`
	SHA256     string  `json:"sha256"`
	CreatedAt  string  `json:"created_at"`
	ApprovedAt *string `json:"approved_at"`
}

type KVUsage struct {
	Keys  int   `json:"keys"`
	Bytes int64 `json:"bytes"`
}

type PluginView struct {
	ID                  string           `json:"id"`
	Name                string           `json:"name"`
	Publisher           string           `json:"publisher"`
	Description         string           `json:"description"`
	State               string           `json:"state"`
	Enabled             bool             `json:"enabled"`
	Version             string           `json:"version"`
	APIVersion          int              `json:"api_version"`
	ActiveVersion       *string          `json:"active_version"`
	PendingVersion      *string          `json:"pending_version,omitempty"`
	Permissions         []PermissionView `json:"permissions"`
	ApprovedPermissions []string         `json:"approved_permissions"`
	InstalledAt         string           `json:"installed_at"`
	UpdatedAt           string           `json:"updated_at"`
	LastError           *string          `json:"last_error"`
	KVUsage             KVUsage          `json:"kv_usage"`
	WebEnabled          bool             `json:"web_enabled"`
	Builtin             bool             `json:"builtin"`
	Removable           bool             `json:"removable"`
	Readme              string           `json:"readme,omitempty"`
	Versions            []VersionView    `json:"versions,omitempty"`
}

func (s *Service) view(ctx context.Context, pluginID string) (*PluginView, error) {
	p, err := s.getPlugin(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	versions, err := s.listVersions(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	var active *versionRow
	var pending *versionRow
	for _, v := range versions {
		if v.Status == VersionPending && pending == nil {
			pending = v
		}
		if p.ActiveVersion != nil && v.Version == *p.ActiveVersion {
			active = v
		}
	}
	primary := active
	if primary == nil {
		primary = pending
	}
	if primary == nil && len(versions) > 0 {
		primary = versions[len(versions)-1]
	}
	if primary == nil {
		return nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	view := &PluginView{
		ID: p.ID, Name: p.Name, Publisher: p.Publisher, Description: p.Description,
		State: p.State, Enabled: p.Enabled, Version: primary.Version, APIVersion: primary.APIVersion,
		ActiveVersion: p.ActiveVersion, InstalledAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
		LastError: p.LastError, Permissions: []PermissionView{}, ApprovedPermissions: []string{},
		WebEnabled: primary.Manifest.Permissions.WebUI != nil, Removable: true,
	}
	if pending != nil && (active == nil || pending.Version != active.Version) {
		v := pending.Version
		view.PendingVersion = &v
	}
	approvedMap, _ := s.approvedPermissions(ctx, pluginID)
	for _, name := range primary.Manifest.PermissionNamesSorted() {
		ap := approvedMap[name]
		view.Permissions = append(view.Permissions, PermissionView{Name: name, Details: primary.Manifest.PermissionDetails(name), Approved: ap})
		if ap {
			view.ApprovedPermissions = append(view.ApprovedPermissions, name)
		}
	}
	_ = s.db.SQL.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(LENGTH(value)), 0) FROM wasm_plugin_kv WHERE plugin_id = ?`, pluginID).Scan(&view.KVUsage.Keys, &view.KVUsage.Bytes)
	for _, v := range versions {
		view.Versions = append(view.Versions, VersionView{
			Version: v.Version, APIVersion: v.APIVersion, Status: v.Status, SHA256: v.WasmSHA256,
			CreatedAt: v.CreatedAt, ApprovedAt: v.ApprovedAt,
		})
	}
	if raw, err := os.ReadFile(filepath.Join(s.pluginDir(pluginID), primary.Version, "README.md")); err == nil {
		view.Readme = string(raw)
	}
	return view, nil
}

// List returns all installed WASM plugins and compiled-in built-in plugins.
func (s *Service) List(ctx context.Context) ([]*PluginView, error) {
	rows, err := s.listPlugins(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*PluginView, 0, len(rows)+3)
	for _, p := range rows {
		v, err := s.view(ctx, p.ID)
		if err != nil {
			continue
		}
		out = append(out, v)
	}
	return s.mergeBuiltinViews(ctx, out)
}

// Get returns one plugin view.
func (s *Service) Get(ctx context.Context, pluginID string) (*PluginView, error) {
	if v, err := s.builtinView(ctx, pluginID); err != nil || v != nil {
		return v, err
	}
	return s.view(ctx, pluginID)
}

type LogEntry struct {
	ID        int64          `json:"id"`
	Level     string         `json:"level"`
	Message   string         `json:"message"`
	Fields    map[string]any `json:"fields"`
	CreatedAt string         `json:"created_at"`
}

type AuditEntry struct {
	ID        int64          `json:"id"`
	Action    string         `json:"action"`
	Detail    map[string]any `json:"detail"`
	CreatedAt string         `json:"created_at"`
}

type LogsView struct {
	Logs  []LogEntry   `json:"logs"`
	Audit []AuditEntry `json:"audit"`
}

// Logs returns recent plugin logs and audit entries.
func (s *Service) Logs(ctx context.Context, pluginID string, limit int) (*LogsView, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if exists, err := s.pluginExists(ctx, pluginID); err != nil {
		return nil, err
	} else if !exists {
		return nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	out := &LogsView{Logs: []LogEntry{}, Audit: []AuditEntry{}}
	rows, err := s.db.SQL.QueryContext(ctx,
		`SELECT id, level, message, fields_json, created_at FROM wasm_plugin_log WHERE plugin_id = ? ORDER BY id DESC LIMIT ?`, pluginID, limit)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var e LogEntry
		var raw string
		if err := rows.Scan(&e.ID, &e.Level, &e.Message, &raw, &e.CreatedAt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = json.Unmarshal([]byte(raw), &e.Fields)
		if e.Fields == nil {
			e.Fields = map[string]any{}
		}
		out.Logs = append(out.Logs, e)
	}
	_ = rows.Close()
	arows, err := s.db.SQL.QueryContext(ctx,
		`SELECT id, action, detail_json, created_at FROM wasm_plugin_audit WHERE plugin_id = ? ORDER BY id DESC LIMIT ?`, pluginID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = arows.Close() }()
	for arows.Next() {
		var e AuditEntry
		var raw string
		if err := arows.Scan(&e.ID, &e.Action, &raw, &e.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(raw), &e.Detail)
		if e.Detail == nil {
			e.Detail = map[string]any{}
		}
		out.Audit = append(out.Audit, e)
	}
	return out, arows.Err()
}

type DeadLetterView struct {
	ID         int64   `json:"id"`
	PluginID   string  `json:"plugin_id"`
	EventSeq   int64   `json:"event_seq"`
	EventID    string  `json:"event_id"`
	EventName  string  `json:"event_name"`
	Error      string  `json:"error"`
	Attempts   int     `json:"attempts"`
	CreatedAt  string  `json:"created_at"`
	ResolvedAt *string `json:"resolved_at"`
	Resolution *string `json:"resolution"`
}

// DeadLetters lists plugin event dead letters.
func (s *Service) DeadLetters(ctx context.Context, pluginID string) ([]DeadLetterView, error) {
	if exists, err := s.pluginExists(ctx, pluginID); err != nil {
		return nil, err
	} else if !exists {
		return nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	rows, err := s.db.SQL.QueryContext(ctx,
		`SELECT id, plugin_id, event_seq, event_id, event_name, error, attempts, created_at, resolved_at, resolution
		 FROM wasm_plugin_dead_letter WHERE plugin_id = ? ORDER BY id DESC`, pluginID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []DeadLetterView{}
	for rows.Next() {
		var d DeadLetterView
		var resolvedAt, resolution sql.NullString
		if err := rows.Scan(&d.ID, &d.PluginID, &d.EventSeq, &d.EventID, &d.EventName, &d.Error, &d.Attempts, &d.CreatedAt, &resolvedAt, &resolution); err != nil {
			return nil, err
		}
		if resolvedAt.Valid {
			v := resolvedAt.String
			d.ResolvedAt = &v
		}
		if resolution.Valid {
			v := resolution.String
			d.Resolution = &v
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ReplayDeadLetter re-delivers a dead-lettered event to the plugin.
func (s *Service) ReplayDeadLetter(ctx context.Context, pluginID string, letterID int64) error {
	if _, ok := builtinDef(pluginID); ok {
		return apperr.Conflict("wasmPlugins.errors.builtinManaged", map[string]any{"plugin": pluginID})
	}
	var seq int64
	var eventID, eventName string
	var resolved sql.NullString
	err := s.db.SQL.QueryRowContext(ctx,
		`SELECT event_seq, event_id, event_name, resolved_at FROM wasm_plugin_dead_letter WHERE id = ? AND plugin_id = ?`,
		letterID, pluginID).Scan(&seq, &eventID, &eventName, &resolved)
	if err != nil {
		if isNoRows(err) {
			return apperr.NotFound("wasmPlugins.errors.notFound", nil)
		}
		return err
	}
	if resolved.Valid {
		return apperr.Conflict("wasmPlugins.errors.alreadyResolved", nil)
	}
	ev, err := s.getDomainEvent(ctx, seq)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{
		"type":  "event",
		"event": eventPayload(ev),
	})
	if _, err := s.Invoke(ctx, pluginID, payload, true); err != nil {
		_, _ = s.db.SQL.ExecContext(ctx,
			`UPDATE wasm_plugin_dead_letter SET attempts = attempts + 1, error = ? WHERE id = ?`, truncate(err.Error(), 500), letterID)
		return err
	}
	now := settings.FormatDBTime(time.Now().UTC())
	_, _ = s.db.SQL.ExecContext(ctx,
		`UPDATE wasm_plugin_dead_letter SET resolved_at = ?, resolution = 'replayed' WHERE id = ?`, now, letterID)
	s.audit(ctx, pluginID, "dead_letter.replay", map[string]any{"letter_id": letterID, "event": eventName})
	return nil
}

// WebAsset is a static web file from an installed package.
type WebAsset struct {
	Data        []byte
	ContentType string
	ETag        string
}

// WebFile resolves a static file from the plugin's web/ directory.
func (s *Service) WebFile(ctx context.Context, pluginID, relPath string) (*WebAsset, error) {
	if _, ok := builtinDef(pluginID); ok {
		return nil, apperr.Forbidden("wasmPlugins.errors.webDenied", nil)
	}
	_, v, err := s.activeManifest(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if v.Manifest.Permissions.WebUI == nil || v.WebDir == "" {
		return nil, apperr.NotFound("wasmPlugins.errors.webDenied", nil)
	}
	approved, err := s.approvedPermissions(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if !approved["webui"] {
		return nil, apperr.Forbidden("wasmPlugins.errors.webDenied", nil)
	}
	if relPath == "" || strings.HasSuffix(relPath, "/") {
		relPath += "index.html"
	}
	relPath = strings.TrimPrefix(relPath, "/")
	if !cleanRelativePath(relPath) {
		return nil, apperr.BadRequest("wasmPlugins.errors.pathTraversal", map[string]any{"path": relPath})
	}
	webRoot := filepath.Clean(s.absDataPath(v.WebDir))
	dest := filepath.Join(webRoot, filepath.FromSlash(relPath))
	if !strings.HasPrefix(dest, webRoot+string(filepath.Separator)) {
		return nil, apperr.BadRequest("wasmPlugins.errors.pathTraversal", map[string]any{"path": relPath})
	}
	raw, err := os.ReadFile(dest)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
		}
		return nil, err
	}
	return &WebAsset{Data: raw, ContentType: contentTypeFor(relPath), ETag: etagFor(raw)}, nil
}

// RenderPage invokes the optional mc_render_page export.
func (s *Service) RenderPage(ctx context.Context, pluginID, page string) (*WebAsset, error) {
	if _, ok := builtinDef(pluginID); ok {
		return nil, apperr.Forbidden("wasmPlugins.errors.webDenied", nil)
	}
	_, v, err := s.activeManifest(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if v.Manifest.Permissions.WebUI == nil {
		return nil, apperr.Forbidden("wasmPlugins.errors.webDenied", nil)
	}
	approved, err := s.approvedPermissions(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if !approved["webui"] {
		return nil, apperr.Forbidden("wasmPlugins.errors.webDenied", nil)
	}
	allowed := false
	for _, p := range v.Manifest.Permissions.WebUI.Pages {
		if p == page {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, apperr.Forbidden("wasmPlugins.errors.webDenied", nil)
	}
	rt := s.runtimeFor(pluginID)
	if rt == nil {
		return nil, apperr.Conflict("wasmPlugins.errors.notActive", nil)
	}
	raw, err := rt.RenderPage(ctx, page)
	if err != nil {
		return nil, err
	}
	return &WebAsset{Data: raw, ContentType: "text/html; charset=utf-8", ETag: etagFor(raw)}, nil
}

func (s *Service) runtimeFor(pluginID string) *pluginRuntime {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[pluginID]
}

// Invoke calls mc_handle on an enabled plugin (used by events, schedules and
// diagnostics).
func (s *Service) Invoke(ctx context.Context, pluginID string, payload []byte, event bool) ([]byte, error) {
	p, err := s.getPlugin(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, apperr.NotFound("wasmPlugins.errors.notFound", nil)
	}
	if !p.Enabled || p.State != StateActive {
		return nil, apperr.Conflict("wasmPlugins.errors.notActive", nil)
	}
	rt := s.runtimeFor(pluginID)
	if rt == nil {
		return nil, apperr.Conflict("wasmPlugins.errors.notActive", nil)
	}
	return rt.Handle(ctx, payload, event)
}

func (s *Service) audit(ctx context.Context, pluginID, action string, detail map[string]any) {
	raw, _ := json.Marshal(detail)
	_, _ = s.db.SQL.ExecContext(ctx,
		`INSERT INTO wasm_plugin_audit (plugin_id, action, detail_json, created_at) VALUES (?,?,?,?)`,
		pluginID, action, string(raw), settings.FormatDBTime(time.Now().UTC()))
}

func isNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }

func errorsAs(err error, target any) bool { return errors.As(err, target) }

func contentTypeFor(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".txt", ".md":
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

func etagFor(data []byte) string {
	sum := sha256Sum(data)
	return `"` + sum[:16] + `"`
}
