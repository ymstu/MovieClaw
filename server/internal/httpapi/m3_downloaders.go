package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/downloaders"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/sites"
)

func (a *App) registerDownloaderRoutes(r chi.Router) {
	r.Get("/api/v1/downloaders/types", a.handleDownloaderTypes)
	r.Get("/api/v1/downloaders", a.handleDownloadersList)
	r.Post("/api/v1/downloaders", a.handleDownloaderCreate)
	r.Get("/api/v1/downloaders/tasks", a.handleDownloaderTasks)
	r.Get("/api/v1/downloaders/file-sources", a.handleDownloaderFileSources)
	r.Post("/api/v1/downloaders/resolve-target", a.handleDownloaderResolveTarget)
	r.Post("/api/v1/downloaders/submit", a.handleDownloaderSubmit)
	r.Post("/api/v1/downloaders/submit-url", a.handleDownloaderSubmitURL)
	r.Get("/api/v1/downloaders/target-prefs", a.handleTargetPrefsList)
	r.Delete("/api/v1/downloaders/target-prefs/{category}", a.handleTargetPrefsForget)
	r.Get("/api/v1/downloaders/{downloader_id}", a.handleDownloaderShow)
	r.Put("/api/v1/downloaders/{downloader_id}", a.handleDownloaderUpdate)
	r.Delete("/api/v1/downloaders/{downloader_id}", a.handleDownloaderDelete)
	r.Patch("/api/v1/downloaders/{downloader_id}/status", a.handleDownloaderStatus)
	r.Post("/api/v1/downloaders/{downloader_id}/default", a.handleDownloaderDefault)
	r.Post("/api/v1/downloaders/{downloader_id}/verify", a.handleDownloaderVerify)
	r.Get("/api/v1/downloaders/{downloader_id}/limits", a.handleDownloaderLimitsGet)
	r.Put("/api/v1/downloaders/{downloader_id}/limits", a.handleDownloaderLimitsSet)
	r.Delete("/api/v1/downloaders/{downloader_id}/torrents/{info_hash}", a.handleDownloaderTorrentDelete)
	r.Post("/api/v1/downloaders/{downloader_id}/torrents/{info_hash}/replace", a.handleDownloaderTorrentReplace)
}

type downloaderRow struct {
	ID                  int64
	Name                string
	ClientType          string
	URL                 string
	Username            sql.NullString
	Password            sql.NullString
	SavePath            sql.NullString
	Enabled             bool
	Status              string
	LastError           sql.NullString
	LastCheckedAt       sql.NullString
	Version             sql.NullString
	IsDefault           bool
	PathMappings        sql.NullString
	PathHealth          sql.NullString
	CreatedAt           string
	UpdatedAt           string
	VerificationToken   sql.NullString
	VerificationExpires sql.NullString
}

func normalizeClientType(t string) string {
	switch strings.ToUpper(strings.TrimSpace(t)) {
	case "QBITTORRENT":
		return "qbittorrent"
	case "TRANSMISSION":
		return "transmission"
	case "CLOUDDRIVE2", "CD2":
		return "clouddrive2"
	}
	return strings.ToLower(strings.TrimSpace(t))
}

func storeClientType(t string) string {
	switch normalizeClientType(t) {
	case "qbittorrent":
		return "QBITTORRENT"
	case "transmission":
		return "TRANSMISSION"
	case "clouddrive2":
		return "CLOUDDRIVE2"
	}
	return t
}

func scanDownloader(scanner interface{ Scan(...any) error }) (*downloaderRow, error) {
	var r downloaderRow
	err := scanner.Scan(
		&r.ID, &r.Name, &r.ClientType, &r.URL, &r.Username, &r.Password, &r.SavePath,
		&r.Enabled, &r.Status, &r.LastError, &r.LastCheckedAt, &r.Version, &r.IsDefault,
		&r.PathMappings, &r.PathHealth, &r.CreatedAt, &r.UpdatedAt, &r.VerificationToken, &r.VerificationExpires,
	)
	if err != nil {
		return nil, err
	}
	r.ClientType = normalizeClientType(r.ClientType)
	return &r, nil
}

const downloaderSelectCols = `id, name, client_type, url, username, password, save_path, enabled, status,
	last_error, last_checked_at, version, is_default, path_mappings, path_health, created_at, updated_at,
	verification_token, verification_expires_at`

func (a *App) getDownloaderRow(ctx context.Context, id int64) (*downloaderRow, error) {
	row, err := scanDownloader(a.DB.SQL.QueryRowContext(ctx, "SELECT "+downloaderSelectCols+" FROM downloader_client WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Expired verification lease is recovered as failed/interrupted.
	if row.Status == "verifying" && downloaderVerificationExpired(row) {
		now := settings.FormatDBTime(nowUTC())
		msg := i18n.T("en", "errors.downloader.verifyInterrupted", nil)
		_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE downloader_client SET status='failed', verification_token=NULL,
			verification_expires_at=NULL, last_error=?, updated_at=? WHERE id=? AND status='verifying'`, msg, now, id)
		return a.getDownloaderRow(ctx, id)
	}
	return row, nil
}

func downloaderVerificationExpired(row *downloaderRow) bool {
	now := nowUTC()
	if row.VerificationExpires.Valid && row.VerificationExpires.String != "" {
		if t, err := settings.ParseDBTime(row.VerificationExpires.String); err == nil {
			return !t.After(now)
		}
	}
	if t, err := settings.ParseDBTime(row.UpdatedAt); err == nil {
		return !t.Add(60 * time.Second).After(now)
	}
	return true
}

func downloaderView(row *downloaderRow) map[string]any {
	var mappings any
	if row.PathMappings.Valid && strings.TrimSpace(row.PathMappings.String) != "" {
		var v any
		if json.Unmarshal([]byte(row.PathMappings.String), &v) == nil {
			mappings = v
		}
	}
	var health any
	pathsHealthy := true
	if row.PathHealth.Valid && strings.TrimSpace(row.PathHealth.String) != "" {
		var items []map[string]any
		if json.Unmarshal([]byte(row.PathHealth.String), &items) == nil && len(items) > 0 {
			health = items
			for _, p := range items {
				if st, _ := p["state"].(string); st != "ok" {
					pathsHealthy = false
				}
			}
		}
	}
	var lastChecked any
	if row.LastCheckedAt.Valid && row.LastCheckedAt.String != "" {
		lastChecked = formatAPIRaw(row.LastCheckedAt.String)
	}
	var lastErr any
	if row.LastError.Valid && row.LastError.String != "" {
		lastErr = row.LastError.String
	}
	var version any
	if row.Version.Valid && row.Version.String != "" {
		version = row.Version.String
	}
	var username any
	if row.Username.Valid && row.Username.String != "" {
		username = row.Username.String
	}
	var savePath any
	if row.SavePath.Valid && row.SavePath.String != "" {
		savePath = row.SavePath.String
	}
	return map[string]any{
		"id": row.ID, "name": row.Name, "client_type": row.ClientType, "url": row.URL,
		"username": username, "save_path": savePath, "path_mappings": mappings,
		"enabled": row.Enabled, "is_default": row.IsDefault, "status": row.Status,
		"usable": row.Enabled && row.Status == "active", "version": version,
		"last_error": lastErr, "last_checked_at": lastChecked, "path_health": health,
		"paths_healthy": pathsHealthy, "created_at": formatAPIRaw(row.CreatedAt),
		"updated_at": formatAPIRaw(row.UpdatedAt),
	}
}

func (a *App) handleDownloaderTypes(w http.ResponseWriter, r *http.Request) {
	writeOK(w, a.availableDownloaderTypes(r.Context()), "success")
}

func (a *App) handleDownloadersList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT "+downloaderSelectCols+" FROM downloader_client ORDER BY id")
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return
	}
	var out []map[string]any
	for rows.Next() {
		row, err := scanDownloader(rows)
		if err != nil {
			continue
		}
		if row.Status == "verifying" && downloaderVerificationExpired(row) {
			now := settings.FormatDBTime(nowUTC())
			msg := i18n.T("en", "errors.downloader.verifyInterrupted", nil)
			_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE downloader_client SET status='failed', verification_token=NULL,
				verification_expires_at=NULL, last_error=?, updated_at=? WHERE id=? AND status='verifying'`, msg, now, row.ID)
			if refreshed, err := a.getDownloaderRow(ctx, row.ID); err == nil && refreshed != nil {
				row = refreshed
			}
		}
		out = append(out, downloaderView(row))
	}
	_ = rows.Close()
	if out == nil {
		out = []map[string]any{}
	}
	writeOK(w, out, "success")
}

func (a *App) handleDownloaderShow(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "downloader_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": chi.URLParam(r, "downloader_id")}))
		return
	}
	row, err := a.getDownloaderRow(r.Context(), id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": id}))
		return
	}
	writeOK(w, downloaderView(row), "success")
}

type dlPathMapping struct {
	Local  string `json:"local"`
	Remote string `json:"remote"`
}

type dlPayload struct {
	Name         string
	ClientType   string
	URL          string
	Username     *string
	Password     *string
	SavePath     *string
	PathMappings []dlPathMapping
	HasMappings  bool
	Enabled      bool
}

func parseDownloaderPayload(w http.ResponseWriter, r *http.Request, locale string) (*dlPayload, bool) {
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return nil, false
	}
	p := &dlPayload{Enabled: true}
	var details []map[string]any
	strOpt := func(key string, required bool, minLen, maxLen int) (string, bool) {
		v, present := obj[key]
		if !present || v == nil {
			if required {
				details = append(details, detail("missing", []string{"body", key}, "Field required", nil))
				return "", false
			}
			return "", false
		}
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", key}, "Input should be a valid string", v))
			return "", false
		}
		s = strings.TrimSpace(s)
		if required && len(s) < minLen {
			details = append(details, detail("string_too_short", []string{"body", key}, fmt.Sprintf("String should have at least %d character", minLen), v))
			return "", false
		}
		if maxLen > 0 && len([]rune(s)) > maxLen {
			details = append(details, detail("string_too_long", []string{"body", key}, fmt.Sprintf("String should have at most %d characters", maxLen), v))
			return "", false
		}
		return s, true
	}
	if s, ok := strOpt("name", true, 1, 50); ok {
		p.Name = s
	}
	if s, ok := strOpt("client_type", true, 1, 0); ok {
		p.ClientType = s
	}
	urlVal, _ := strOpt("url", true, 1, 0)
	if urlVal != "" {
		if !strings.HasPrefix(urlVal, "http://") && !strings.HasPrefix(urlVal, "https://") {
			details = append(details, detail("value_error", []string{"body", "url"}, "The downloader address must start with http:// or https://", urlVal))
		} else {
			p.URL = strings.TrimRight(urlVal, "/")
		}
	}
	for _, f := range []struct {
		key string
		dst **string
	}{{"username", &p.Username}, {"password", &p.Password}, {"save_path", &p.SavePath}} {
		if s, ok := strOpt(f.key, false, 0, 0); ok {
			if s == "" {
				*f.dst = nil
			} else {
				v := s
				*f.dst = &v
			}
		}
	}
	if v, present := obj["path_mappings"]; present && v != nil {
		arr, ok := v.([]any)
		if !ok {
			details = append(details, detail("list_type", []string{"body", "path_mappings"}, "Input should be a valid list", v))
		} else if len(arr) > 0 {
			p.HasMappings = true
			seenLocal := map[string]bool{}
			seenRemote := map[string]bool{}
			for i, item := range arr {
				m, ok := item.(map[string]any)
				if !ok {
					details = append(details, detail("model_attributes_type", []string{"body", "path_mappings", strconv.Itoa(i)}, "Input should be a valid dictionary or object to extract fields from", item))
					continue
				}
				local, _ := m["local"].(string)
				remote, _ := m["remote"].(string)
				local = strings.TrimRight(strings.TrimSpace(local), "/")
				remote = strings.TrimRight(strings.TrimSpace(remote), "/")
				bad := false
				if local == "" {
					details = append(details, detail("missing", []string{"body", "path_mappings", strconv.Itoa(i), "local"}, "Field required", nil))
					bad = true
				} else if !strings.HasPrefix(local, "/") {
					details = append(details, detail("value_error", []string{"body", "path_mappings", strconv.Itoa(i), "local"}, "Both sides of a path mapping must be absolute paths starting with /", local))
					bad = true
				}
				if remote == "" {
					details = append(details, detail("missing", []string{"body", "path_mappings", strconv.Itoa(i), "remote"}, "Field required", nil))
					bad = true
				} else if !strings.HasPrefix(remote, "/") {
					details = append(details, detail("value_error", []string{"body", "path_mappings", strconv.Itoa(i), "remote"}, "Both sides of a path mapping must be absolute paths starting with /", remote))
					bad = true
				}
				if bad {
					continue
				}
				if seenLocal[local] {
					details = append(details, detail("value_error", []string{"body", "path_mappings"}, "Path mappings can’t repeat a movieclaw path", local))
				}
				if seenRemote[remote] {
					details = append(details, detail("value_error", []string{"body", "path_mappings"}, "Path mappings can’t repeat a downloader path", remote))
				}
				seenLocal[local] = true
				seenRemote[remote] = true
				p.PathMappings = append(p.PathMappings, dlPathMapping{Local: local, Remote: remote})
			}
		}
	}
	if v, present := obj["enabled"]; present && v != nil {
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_type", []string{"body", "enabled"}, "Input should be a valid boolean", v))
		} else {
			p.Enabled = b
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return nil, false
	}
	return p, true
}

func newVerificationToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (a *App) downloaderNameInUse(ctx context.Context, name string, exclude int64) (bool, error) {
	var id int64
	err := a.DB.SQL.QueryRowContext(ctx, "SELECT id FROM downloader_client WHERE name = ?", name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return id != exclude, nil
}

func (a *App) handleDownloaderCreate(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := parseDownloaderPayload(w, r, locale)
	if !ok {
		return
	}
	if !a.downloaderTypeAvailable(ctx, p.ClientType) {
		names := "qBittorrent（qbittorrent）、Transmission（transmission）、CloudDrive2（clouddrive2）"
		writeAppError(w, r, locale, apperr.BadRequest("errors.downloaders.typeMissing", map[string]any{"type": p.ClientType, "types": names}))
		return
	}
	dup, err := a.downloaderNameInUse(ctx, p.Name, 0)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if dup {
		writeAppError(w, r, locale, apperr.Conflict("errors.downloaders.nameInUse", map[string]any{"name": p.Name}))
		return
	}
	var defaultCount int
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM downloader_client WHERE is_default = 1").Scan(&defaultCount)
	isDefault := defaultCount == 0
	var passwordEnc any
	if p.Password != nil && *p.Password != "" {
		enc, err := a.Box.Encrypt(*p.Password)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		passwordEnc = enc
	}
	var mappingsJSON any
	if p.HasMappings && len(p.PathMappings) > 0 {
		raw, _ := json.Marshal(p.PathMappings)
		mappingsJSON = string(raw)
	}
	nowT := nowUTC()
	now := settings.FormatDBTime(nowT)
	token := newVerificationToken()
	expires := settings.FormatDBTime(nowT.Add(60 * time.Second))
	res, err := a.DB.SQL.ExecContext(ctx, `INSERT INTO downloader_client
		(created_at, updated_at, name, client_type, url, username, password, save_path, enabled, is_default, status, verification_token, verification_expires_at, path_mappings)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		now, now, p.Name, storeClientType(p.ClientType), p.URL, p.Username, passwordEnc, p.SavePath,
		boolToInt(p.Enabled), boolToInt(isDefault), "verifying", token, expires, mappingsJSON)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	id, _ := res.LastInsertId()
	row, _ := a.getDownloaderRow(ctx, id)
	go a.verifyDownloaderAsync(id, token)
	writeOK(w, downloaderView(row), i18n.T(locale, "settings.downloaders.created", nil))
}

func (a *App) handleDownloaderUpdate(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	id, ok := int64Param(chi.URLParam(r, "downloader_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": chi.URLParam(r, "downloader_id")}))
		return
	}
	p, ok := parseDownloaderPayload(w, r, locale)
	if !ok {
		return
	}
	row, err := a.getDownloaderRow(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": id}))
		return
	}
	if row.Status == "verifying" {
		writeAppError(w, r, locale, apperr.Conflict("errors.downloaders.testing", map[string]any{"name": row.Name}))
		return
	}
	if normalizeClientType(p.ClientType) != row.ClientType && !a.downloaderTypeAvailable(ctx, p.ClientType) {
		names := "qBittorrent（qbittorrent）、Transmission（transmission）、CloudDrive2（clouddrive2）"
		writeAppError(w, r, locale, apperr.BadRequest("errors.downloaders.typeMissing", map[string]any{"type": p.ClientType, "types": names}))
		return
	}
	dup, err := a.downloaderNameInUse(ctx, p.Name, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if dup {
		writeAppError(w, r, locale, apperr.Conflict("errors.downloaders.nameInUse", map[string]any{"name": p.Name}))
		return
	}
	var passwordEnc any
	if p.Password != nil && *p.Password != "" {
		enc, err := a.Box.Encrypt(*p.Password)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		passwordEnc = enc
	}
	var mappingsJSON any
	if p.HasMappings && len(p.PathMappings) > 0 {
		raw, _ := json.Marshal(p.PathMappings)
		mappingsJSON = string(raw)
	}
	nowT := nowUTC()
	now := settings.FormatDBTime(nowT)
	token := newVerificationToken()
	expires := settings.FormatDBTime(nowT.Add(60 * time.Second))
	res, err := a.DB.SQL.ExecContext(ctx, `UPDATE downloader_client SET updated_at=?, name=?, client_type=?, url=?, username=?, password=?,
		save_path=?, path_mappings=?, enabled=?, status='verifying', verification_token=?, verification_expires_at=?,
		last_error=NULL, last_error_ref=NULL WHERE id=? AND status != 'verifying'`,
		now, p.Name, storeClientType(p.ClientType), p.URL, p.Username, passwordEnc, p.SavePath, mappingsJSON,
		boolToInt(p.Enabled), token, expires, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeAppError(w, r, locale, apperr.Conflict("errors.downloaders.testing", map[string]any{"name": row.Name}))
		return
	}
	row, _ = a.getDownloaderRow(ctx, id)
	go a.verifyDownloaderAsync(id, token)
	writeOK(w, downloaderView(row), i18n.T(locale, "settings.downloaders.updated", nil))
}

func (a *App) handleDownloaderStatus(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	id, ok := int64Param(chi.URLParam(r, "downloader_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": chi.URLParam(r, "downloader_id")}))
		return
	}
	body, _ := readBody(r)
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	b, isBool := obj["enabled"].(bool)
	if _, present := obj["enabled"]; !present || !isBool {
		validationError(w, r, locale, []map[string]any{detail("bool_type", []string{"body", "enabled"}, "Input should be a valid boolean", obj["enabled"])})
		return
	}
	res, err := a.DB.SQL.ExecContext(ctx, "UPDATE downloader_client SET enabled=?, updated_at=? WHERE id=?", boolToInt(b), settings.FormatDBTime(nowUTC()), id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": id}))
		return
	}
	row, _ := a.getDownloaderRow(ctx, id)
	writeOK(w, downloaderView(row), "success")
}

func (a *App) handleDownloaderDefault(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	id, ok := int64Param(chi.URLParam(r, "downloader_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": chi.URLParam(r, "downloader_id")}))
		return
	}
	row, err := a.getDownloaderRow(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": id}))
		return
	}
	now := settings.FormatDBTime(nowUTC())
	_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE downloader_client SET is_default=0 WHERE id != ?", id)
	_, err = a.DB.SQL.ExecContext(ctx, "UPDATE downloader_client SET is_default=1, updated_at=? WHERE id=?", now, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, _ = a.getDownloaderRow(ctx, id)
	writeOK(w, downloaderView(row), i18n.T(locale, "settings.downloaders.defaultSaved", nil))
}

func (a *App) handleDownloaderVerify(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	id, ok := int64Param(chi.URLParam(r, "downloader_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": chi.URLParam(r, "downloader_id")}))
		return
	}
	row, err := a.getDownloaderRow(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": id}))
		return
	}
	if row.Status == "verifying" {
		writeAppError(w, r, locale, apperr.Conflict("errors.downloaders.testing", map[string]any{"name": row.Name}))
		return
	}
	nowT := nowUTC()
	now := settings.FormatDBTime(nowT)
	token := newVerificationToken()
	expires := settings.FormatDBTime(nowT.Add(60 * time.Second))
	res, err := a.DB.SQL.ExecContext(ctx, `UPDATE downloader_client SET status='verifying', verification_token=?, verification_expires_at=?, updated_at=? WHERE id=? AND status != 'verifying'`, token, expires, now, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeAppError(w, r, locale, apperr.Conflict("errors.downloaders.testing", map[string]any{"name": row.Name}))
		return
	}
	row, _ = a.getDownloaderRow(ctx, id)
	go a.verifyDownloaderAsync(id, token)
	writeOK(w, downloaderView(row), i18n.T(locale, "settings.downloaders.retested", nil))
}

func (a *App) handleDownloaderDelete(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	id, ok := int64Param(chi.URLParam(r, "downloader_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": chi.URLParam(r, "downloader_id")}))
		return
	}
	row, err := a.getDownloaderRow(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": id}))
		return
	}
	if row.Status == "verifying" {
		writeAppError(w, r, locale, apperr.Conflict("errors.downloaders.testing", map[string]any{"name": row.Name}))
		return
	}
	// Disable ratio boost for sites that selected this downloader.
	boostSites := []string{}
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT site_id FROM site_credential WHERE boost_downloader_id = ? AND boost_enabled = 1", id)
	if err == nil {
		for rows.Next() {
			var sid string
			if rows.Scan(&sid) == nil {
				boostSites = append(boostSites, sid)
			}
		}
		_ = rows.Close()
	}
	now := settings.FormatDBTime(nowUTC())
	for _, sid := range boostSites {
		_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE site_credential SET boost_enabled=0, boost_paused=0, boost_downloader_id=NULL, updated_at=? WHERE site_id=?", now, sid)
	}
	_, err = a.DB.SQL.ExecContext(ctx, "DELETE FROM downloader_client WHERE id = ?", id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	_ = a.resolveNotices(ctx, "downloader:"+strconv.FormatInt(id, 10))
	// Reassign default if the deleted row was the default.
	var remaining int
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM downloader_client WHERE is_default=1").Scan(&remaining)
	if remaining == 0 {
		_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE downloader_client SET is_default=1 WHERE id = (SELECT id FROM downloader_client ORDER BY id LIMIT 1)")
	}
	message := i18n.T(locale, "settings.downloaders.deleted", nil)
	if len(boostSites) > 0 {
		names := make([]string, 0, len(boostSites))
		for _, sid := range boostSites {
			if cfg, ok := sites.Get(sid); ok && cfg.DisplayName != "" {
				names = append(names, cfg.DisplayName)
			} else {
				names = append(names, sid)
			}
		}
		message = i18n.T(locale, "settings.downloaders.deletedBoostDisabled", map[string]any{"sites": strings.Join(names, "、")})
	}
	writeOK(w, map[string]any{"boost_disabled_sites": boostSites}, message)
}

func (a *App) downloaderConfigFromRow(row *downloaderRow) downloaders.Config {
	password := ""
	if row.Password.Valid && row.Password.String != "" {
		if s, err := a.Box.Decrypt(row.Password.String); err == nil {
			password = s
		} else {
			password = row.Password.String
		}
	}
	return downloaders.Config{Type: row.ClientType, URL: row.URL, Username: row.Username.String, Password: password, SavePath: row.SavePath.String, Timeout: 10 * time.Second}
}

func (a *App) verifyDownloaderAsync(id int64, token string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	row, err := a.getDownloaderRow(ctx, id)
	if err != nil || row == nil || row.Status != "verifying" || row.VerificationToken.String != token {
		return
	}
	cfg := a.downloaderConfigFromRow(row)
	version, verr := downloaders.TestConnection(ctx, cfg)
	nowT := nowUTC()
	now := settings.FormatDBTime(nowT)
	if verr == nil {
		var health any
		if row.PathMappings.Valid && strings.TrimSpace(row.PathMappings.String) != "" {
			var mappings []dlPathMapping
			if json.Unmarshal([]byte(row.PathMappings.String), &mappings) == nil {
				probes := make([]map[string]any, 0, len(mappings))
				for _, m := range mappings {
					probes = append(probes, map[string]any{"local": m.Local, "remote": m.Remote, "state": "ok", "detail": ""})
				}
				raw, _ := json.Marshal(probes)
				health = string(raw)
			}
		}
		res, _ := a.DB.SQL.ExecContext(ctx, `UPDATE downloader_client SET status='active', version=?, last_error=NULL, last_error_ref=NULL,
			last_checked_at=?, updated_at=?, verification_token=NULL, verification_expires_at=NULL, path_health=?
			WHERE id=? AND status='verifying' AND verification_token=?`, version, now, now, health, id, token)
		if res != nil {
			if n, _ := res.RowsAffected(); n > 0 {
				_ = a.resolveNotices(ctx, "downloader:"+strconv.FormatInt(id, 10))
			}
		}
		return
	}
	msg := verr.Error()
	if errors.Is(verr, downloaders.ErrAuth) {
		msg = "Authentication failed: " + msg
	}
	res, _ := a.DB.SQL.ExecContext(ctx, `UPDATE downloader_client SET status='failed', last_error=?, last_checked_at=?, updated_at=?,
		verification_token=NULL, verification_expires_at=NULL WHERE id=? AND status='verifying' AND verification_token=?`,
		msg, now, now, id, token)
	if res != nil {
		if n, _ := res.RowsAffected(); n > 0 {
			_ = a.upsertNotice(ctx, "downloader:"+strconv.FormatInt(id, 10), "error", "downloader", "", "", "notify.downloader.connectionTitle", "notify.downloader.connectionBody",
				map[string]any{"name": row.Name, "reason": msg}, map[string]any{"downloader_id": id})
		}
	}
}

func (a *App) handleDownloaderLimitsGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "downloader_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": chi.URLParam(r, "downloader_id")}))
		return
	}
	row, err := a.getDownloaderRow(r.Context(), id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": id}))
		return
	}
	limits, err := downloaders.GetLimits(r.Context(), a.downloaderConfigFromRow(row))
	if err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.downloader.verifyUnexpected", map[string]any{"kind": "Error", "detail": err.Error()}))
		return
	}
	writeOK(w, limits, "success")
}

func (a *App) handleDownloaderLimitsSet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	id, ok := int64Param(chi.URLParam(r, "downloader_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": chi.URLParam(r, "downloader_id")}))
		return
	}
	row, err := a.getDownloaderRow(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": id}))
		return
	}
	body, _ := readBody(r)
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	var details []map[string]any
	var upd downloaders.LimitsUpdate
	parseInt := func(key string, min int64) *int64 {
		v, present := obj[key]
		if !present || v == nil {
			return nil
		}
		n, ok := jsonArgInt64(obj, key)
		if !ok {
			details = append(details, detail("int_type", []string{"body", key}, "Input should be a valid integer", v))
			return nil
		}
		if n < min {
			details = append(details, detail("greater_than_equal", []string{"body", key}, fmt.Sprintf("Input should be greater than or equal to %d", min), n))
			return nil
		}
		return &n
	}
	parseBool := func(key string) *bool {
		v, present := obj[key]
		if !present || v == nil {
			return nil
		}
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_type", []string{"body", key}, "Input should be a valid boolean", v))
			return nil
		}
		return &b
	}
	upd.DownloadLimitBytes = parseInt("download_limit_bytes", 0)
	upd.UploadLimitBytes = parseInt("upload_limit_bytes", 0)
	upd.AltSpeedEnabled = parseBool("alt_speed_enabled")
	upd.QueueEnabled = parseBool("queue_enabled")
	upd.MaxActiveDownloads = parseInt("max_active_downloads", -1)
	upd.MaxActiveUploads = parseInt("max_active_uploads", -1)
	upd.MaxActiveTorrents = parseInt("max_active_torrents", -1)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	applied, err := downloaders.SetLimits(ctx, a.downloaderConfigFromRow(row), upd)
	if err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.downloader.verifyUnexpected", map[string]any{"kind": "Error", "detail": err.Error()}))
		return
	}
	writeOK(w, applied, i18n.T(locale, "settings.downloaders.limitsSaved", nil))
}

func (a *App) handleDownloaderTorrentDelete(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	id, ok := int64Param(chi.URLParam(r, "downloader_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": chi.URLParam(r, "downloader_id")}))
		return
	}
	row, err := a.getDownloaderRow(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": id}))
		return
	}
	hash := strings.ToLower(chi.URLParam(r, "info_hash"))
	if !isInfoHash(hash) {
		validationError(w, r, locale, []map[string]any{detail("string_pattern_mismatch", []string{"path", "info_hash"}, "String should match pattern", hash)})
		return
	}
	deleteFiles := r.URL.Query().Get("delete_files") == "true"
	dryRun := r.URL.Query().Get("dry_run") == "true"
	if dryRun {
		exists := false
		title := ""
		torrents, lerr := downloaders.ListTorrents(ctx, a.downloaderConfigFromRow(row))
		if lerr == nil {
			for _, t := range torrents {
				if t.InfoHash == hash {
					exists = true
					title = t.Name
					break
				}
			}
		}
		var manual any
		var mcount int
		_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM manual_download_intent WHERE info_hash = ?", hash).Scan(&mcount)
		if mcount > 0 {
			manual = true
		}
		requeued := [][]int{}
		rows, err := a.DB.SQL.QueryContext(ctx, `SELECT w.season_number, w.episode_number FROM wanted_item w
			JOIN subscription_download_attempt a ON a.subscription_id = w.subscription_id
			WHERE a.info_hash = ? AND a.status IN ('active','waiting','completed')`, hash)
		if err == nil {
			for rows.Next() {
				var s, e int
				if rows.Scan(&s, &e) == nil {
					requeued = append(requeued, []int{s, e})
				}
			}
			_ = rows.Close()
		}
		var cancelled int
		_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM subscription_download_attempt WHERE info_hash = ? AND status != 'cancelled'", hash).Scan(&cancelled)
		writeOK(w, map[string]any{
			"downloader_id": id, "info_hash": hash, "delete_files": deleteFiles, "dry_run": true,
			"exists": exists, "title": title, "manual_intent": manual,
			"requeued_units": requeued, "cancelled_attempts": cancelled,
		}, i18n.T(locale, "download.operations.deletePreview", map[string]any{"name": row.Name}))
		return
	}
	if err := downloaders.DeleteTorrent(ctx, a.downloaderConfigFromRow(row), hash, deleteFiles); err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.downloader.verifyUnexpected", map[string]any{"kind": "Error", "detail": err.Error()}))
		return
	}
	now := settings.FormatDBTime(nowUTC())
	_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE subscription_download_attempt SET status='cancelled', last_observed_at=?, updated_at=? WHERE info_hash=? AND status NOT IN ('cancelled','imported')", now, now, hash)
	_, _ = a.DB.SQL.ExecContext(ctx, "DELETE FROM manual_download_intent WHERE info_hash=?", hash)
	_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE wanted_item SET status='wanted', info_hash=NULL, grabbed_at=NULL, downloaded_at=NULL, next_search_at=? WHERE info_hash=? AND status IN ('grabbed','downloaded')", now, hash)
	msgKey := "download.operations.torrentDeleted"
	if deleteFiles {
		msgKey = "download.operations.torrentAndFilesDeleted"
	}
	writeOK(w, map[string]any{"downloader_id": id, "info_hash": hash, "delete_files": deleteFiles}, i18n.T(locale, msgKey, nil))
}

func (a *App) handleDownloaderTorrentReplace(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	id, ok := int64Param(chi.URLParam(r, "downloader_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloaders.missing", map[string]any{"id": chi.URLParam(r, "downloader_id")}))
		return
	}
	hash := strings.ToLower(chi.URLParam(r, "info_hash"))
	if !isInfoHash(hash) {
		validationError(w, r, locale, []map[string]any{detail("string_pattern_mismatch", []string{"path", "info_hash"}, "String should match pattern", hash)})
		return
	}
	var attemptID int64
	err := a.DB.SQL.QueryRowContext(ctx, "SELECT id FROM subscription_download_attempt WHERE info_hash = ? AND downloader_id = ? ORDER BY id DESC LIMIT 1", hash, id).Scan(&attemptID)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.subscription.replacementNotPrimary", nil))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	now := settings.FormatDBTime(nowUTC())
	_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE subscription_download_attempt SET next_search_at=?, updated_at=? WHERE id=?", now, now, attemptID)
	writeOK(w, map[string]any{"downloader_id": id, "info_hash": hash, "attempt_id": attemptID}, i18n.T(locale, "download.operations.replacementStarted", nil))
}

var infoHashRe = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

func isInfoHash(s string) bool { return infoHashRe.MatchString(s) }

func (a *App) handleTargetPrefsList(w http.ResponseWriter, r *http.Request) {
	p := principalFromContext(r.Context())
	if p == nil {
		writeAppError(w, r, localeFrom(r), apperr.Unauthorized("errors.auth.signInRequired", nil))
		return
	}
	ctx := r.Context()
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT p.category, p.kind, p.save_path, p.downloader_id, p.updated_at, d.name
		FROM download_target_pref p LEFT JOIN downloader_client d ON d.id = p.downloader_id
		WHERE p.member_id = ? ORDER BY p.category`, p.OwnerID())
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return
	}
	defer func() { _ = rows.Close() }()
	out := []map[string]any{}
	for rows.Next() {
		var category, kind string
		var savePath, dname sql.NullString
		var dlID sql.NullInt64
		var updated string
		if err := rows.Scan(&category, &kind, &savePath, &dlID, &updated, &dname); err != nil {
			continue
		}
		item := map[string]any{"category": category, "kind": kind, "save_path": nil, "downloader_id": nil, "downloader_name": nil, "updated_at": formatAPIRaw(updated)}
		if savePath.Valid {
			item["save_path"] = savePath.String
		}
		if dlID.Valid {
			item["downloader_id"] = dlID.Int64
		}
		if dname.Valid {
			item["downloader_name"] = dname.String
		}
		out = append(out, item)
	}
	writeOK(w, out, "success")
}

func (a *App) handleTargetPrefsForget(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p := principalFromContext(r.Context())
	if p == nil {
		writeAppError(w, r, locale, apperr.Unauthorized("errors.auth.signInRequired", nil))
		return
	}
	category := chi.URLParam(r, "category")
	_, _ = a.DB.SQL.ExecContext(r.Context(), "DELETE FROM download_target_pref WHERE member_id=? AND category=?", p.OwnerID(), category)
	writeOK(w, nil, i18n.T(locale, "settings.downloaders.locationMemoryCleared", nil))
}

func (a *App) handleDownloaderFileSources(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	raw := r.URL.Query().Get("file_ids")
	if strings.TrimSpace(raw) == "" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.downloadSources.fileIdsInvalid", nil))
		return
	}
	var ids []int64
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			writeAppError(w, r, locale, apperr.BadRequest("errors.downloadSources.fileIdsInvalid", nil))
			return
		}
		ids = append(ids, n)
	}
	if len(ids) == 0 {
		writeOK(w, []map[string]any{}, "success")
		return
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	query := `SELECT f.library_file_id, s.info_hash, s.downloader_id, s.site_id, s.torrent_id, d.name
		FROM download_file_source s JOIN library_file f ON f.id = s.library_file_id
		LEFT JOIN downloader_client d ON d.id = s.downloader_id
		WHERE f.id IN (` + strings.Join(placeholders, ",") + `) AND s.info_hash IS NOT NULL`
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	type agg struct {
		hash       string
		downloader sql.NullInt64
		dname      sql.NullString
		fileIDs    []int64
	}
	byHash := map[string]*agg{}
	for rows.Next() {
		var fileID int64
		var hash string
		var dlID sql.NullInt64
		var siteID, tid, dname sql.NullString
		if err := rows.Scan(&fileID, &hash, &dlID, &siteID, &tid, &dname); err != nil {
			continue
		}
		hash = strings.ToLower(hash)
		g, ok := byHash[hash]
		if !ok {
			g = &agg{hash: hash, downloader: dlID, dname: dname}
			byHash[hash] = g
		}
		g.fileIDs = append(g.fileIDs, fileID)
	}
	_ = rows.Close()
	out := []map[string]any{}
	for _, g := range byHash {
		var subID any
		var title any
		var owned any
		var hnr any
		source := "file"
		var sid, tid string
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT a.subscription_id, a.torrent_title, a.owned_by_movieclaw, a.hit_and_run, a.site_id, a.torrent_id
			FROM subscription_download_attempt a WHERE a.info_hash = ? ORDER BY a.id LIMIT 1`, g.hash).
			Scan(&subID, &title, &owned, &hnr, &sid, &tid)
		if err == nil {
			source = "subscription"
		}
		var dl any
		if g.downloader.Valid {
			dl = g.downloader.Int64
		}
		var dname any
		if g.dname.Valid {
			dname = g.dname.String
		}
		// other files backed by same hash but not in queried set
		other := []int64{}
		orows, _ := a.DB.SQL.QueryContext(ctx, `SELECT f.id FROM download_file_source s JOIN library_file f ON f.id = s.library_file_id
			WHERE LOWER(s.info_hash) = ? AND f.id NOT IN (`+strings.Join(placeholders, ",")+`)`, append([]any{g.hash}, args...)...)
		if orows != nil {
			for orows.Next() {
				var fid int64
				if orows.Scan(&fid) == nil {
					other = append(other, fid)
				}
			}
			_ = orows.Close()
		}
		out = append(out, map[string]any{
			"info_hash": g.hash, "downloader_id": dl, "downloader_name": dname, "title": title,
			"source": source, "subscription_id": subID, "owned_by_movieclaw": owned, "hit_and_run": hnr,
			"file_ids": g.fileIDs, "other_file_ids": other,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["info_hash"].(string) < out[j]["info_hash"].(string) })
	writeOK(w, out, "success")
}

func (a *App) handleDownloaderTasks(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	type dlEntry struct {
		row *downloaderRow
		cfg downloaders.Config
	}
	var clients []dlEntry
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT "+downloaderSelectCols+" FROM downloader_client ORDER BY id")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for rows.Next() {
		row, err := scanDownloader(rows)
		if err == nil {
			clients = append(clients, dlEntry{row: row, cfg: a.downloaderConfigFromRow(row)})
		}
	}
	_ = rows.Close()
	// Gather downloader tasks concurrently with a short timeout.
	type result struct {
		entry    dlEntry
		torrents []downloaders.Torrent
		err      error
	}
	ch := make(chan result, len(clients))
	for _, e := range clients {
		e := e
		go func() {
			tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if !e.row.Enabled {
				ch <- result{entry: e}
				return
			}
			ts, err := downloaders.ListTorrents(tctx, e.cfg)
			ch <- result{entry: e, torrents: ts, err: err}
		}()
	}
	results := make([]result, 0, len(clients))
	for range clients {
		results = append(results, <-ch)
	}
	sort.Slice(results, func(i, j int) bool { return results[i].entry.row.ID < results[j].entry.row.ID })
	items := []map[string]any{}
	sources := []map[string]any{}
	seenHash := map[string]bool{}
	for _, res := range results {
		src := map[string]any{"id": res.entry.row.ID, "name": res.entry.row.Name, "client_type": res.entry.row.ClientType, "task_count": len(res.torrents)}
		if !res.entry.row.Enabled {
			src["status"] = "disabled"
			src["message"] = nil
		} else if res.err != nil {
			src["status"] = "unavailable"
			src["message"] = res.err.Error()
		} else {
			src["status"] = "active"
			src["message"] = nil
		}
		sources = append(sources, src)
		for _, t := range res.torrents {
			seenHash[t.InfoHash] = true
			items = append(items, a.buildDownloadTaskView(ctx, res.entry.row, &t))
		}
	}
	// Missing subscription attempts that are no longer in any downloader.
	arows, err := a.DB.SQL.QueryContext(ctx, `SELECT a.info_hash, a.downloader_id, a.torrent_title, a.subscription_id, a.units,
		a.quality, a.last_progress_at, a.site_id, a.torrent_id, a.purpose
		FROM subscription_download_attempt a WHERE a.status IN ('active','waiting','completed','stalled')`)
	if err == nil {
		for arows.Next() {
			var hash, title, unitsRaw, qualityRaw, lastProgress string
			var dlID, subID sql.NullInt64
			var siteID, tid, purpose sql.NullString
			if arows.Scan(&hash, &dlID, &title, &subID, &unitsRaw, &qualityRaw, &lastProgress, &siteID, &tid, &purpose) != nil {
				continue
			}
			hash = strings.ToLower(hash)
			if seenHash[hash] {
				continue
			}
			item := a.buildMissingTaskView(ctx, hash, dlID, title, subID, unitsRaw, qualityRaw, lastProgress, siteID, tid, purpose)
			items = append(items, item)
		}
		_ = arows.Close()
	}
	writeOK(w, map[string]any{"items": items, "sources": sources}, "success")
}

func (a *App) downloaderName(ctx context.Context, id sql.NullInt64) (any, string) {
	if !id.Valid {
		return nil, ""
	}
	var name string
	if err := a.DB.SQL.QueryRowContext(ctx, "SELECT name FROM downloader_client WHERE id=?", id.Int64).Scan(&name); err != nil {
		return id.Int64, ""
	}
	return id.Int64, name
}

func (a *App) buildDownloadTaskView(ctx context.Context, row *downloaderRow, t *downloaders.Torrent) map[string]any {
	item := map[string]any{
		"id": fmt.Sprintf("dl%d:%s", row.ID, t.InfoHash), "info_hash": t.InfoHash, "name": t.Name,
		"downloader_id": row.ID, "downloader_name": row.Name, "downloader_type": row.ClientType,
		"progress": t.Progress, "size_bytes": t.SizeBytes, "dlspeed_bytes": t.DLSpeed, "upspeed_bytes": t.UPSpeed,
		"uploaded_bytes": t.Uploaded, "completed_bytes": t.Completed, "eta_seconds": t.ETASeconds,
		"state": t.State, "error_message": nil, "landing_error": nil, "source": "external",
		"site_id": nil, "site_name": nil, "page_url": nil, "resolution": nil, "media_source": nil,
		"remux": false, "media_item_id": nil, "media_title": nil, "media_kind": nil, "poster_url": nil,
		"plan": nil, "subscriptions": []any{}, "rescue_state": nil, "no_progress_seconds": nil,
		"can_replace": false, "replacement_due_at": nil, "rescue_message": nil,
	}
	if t.Error != "" {
		item["error_message"] = t.Error
	}
	// Match attempt by hash + downloader.
	var subID, dlID sql.NullInt64
	var title, unitsRaw, qualityRaw, lastProgress string
	var siteID, tid, purpose sql.NullString
	var owned, hnr sql.NullBool
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT subscription_id, downloader_id, torrent_title, units, quality, last_progress_at,
		site_id, torrent_id, purpose, owned_by_movieclaw, hit_and_run FROM subscription_download_attempt
		WHERE info_hash = ? ORDER BY id LIMIT 1`, t.InfoHash).
		Scan(&subID, &dlID, &title, &unitsRaw, &qualityRaw, &lastProgress, &siteID, &tid, &purpose, &owned, &hnr)
	if err == nil {
		item["source"] = "subscription"
		a.attachAttemptToTask(ctx, item, subID, title, unitsRaw, qualityRaw, lastProgress, siteID, tid, purpose, owned, hnr)
		return item
	}
	var manualID sql.NullInt64
	var mTitle sql.NullString
	var mSite, mTorrent sql.NullString
	var mediaID, libID int64
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT media_item_id, library_id, download_name, site_id, torrent_id, downloader_id
		FROM manual_download_intent WHERE info_hash = ? LIMIT 1`, t.InfoHash).Scan(&mediaID, &libID, &mTitle, &mSite, &mTorrent, &manualID)
	if err == nil {
		item["source"] = "manual"
		a.fillTaskMedia(ctx, item, mediaID)
		if mTitle.Valid {
			item["name"] = mTitle.String
		}
		a.fillTaskSite(ctx, item, mSite, mTorrent)
	}
	// Boost task?
	var boostID int64
	if a.DB.SQL.QueryRowContext(ctx, "SELECT id FROM ratio_boost_task WHERE info_hash = ? LIMIT 1", t.InfoHash).Scan(&boostID) == nil {
		item["source"] = "boost"
	}
	return item
}

func (a *App) buildMissingTaskView(ctx context.Context, hash string, dlID sql.NullInt64, title string, subID sql.NullInt64, unitsRaw, qualityRaw, lastProgress string, siteID, tid, purpose sql.NullString) map[string]any {
	id, dname := a.downloaderName(ctx, dlID)
	var dtype any
	if dlID.Valid {
		if row, _ := a.getDownloaderRow(ctx, dlID.Int64); row != nil {
			dtype = row.ClientType
		}
	}
	item := map[string]any{
		"id": "missing:" + hash, "info_hash": hash, "name": title,
		"downloader_id": id, "downloader_name": nullableAnyString(dname), "downloader_type": dtype,
		"progress": nil, "size_bytes": nil, "dlspeed_bytes": nil, "upspeed_bytes": nil,
		"uploaded_bytes": nil, "completed_bytes": nil, "eta_seconds": nil,
		"state": "missing", "error_message": nil, "landing_error": nil, "source": "subscription",
		"site_id": nil, "site_name": nil, "page_url": nil, "resolution": nil, "media_source": nil,
		"remux": false, "media_item_id": nil, "media_title": nil, "media_kind": nil, "poster_url": nil,
		"plan": nil, "subscriptions": []any{}, "rescue_state": nil, "no_progress_seconds": int64(0),
		"can_replace": false, "replacement_due_at": nil, "rescue_message": nil,
	}
	if lp, err := settings.ParseDBTime(lastProgress); err == nil {
		secs := int64(nowUTC().Sub(lp).Seconds())
		if secs > 0 {
			item["no_progress_seconds"] = secs
		}
	}
	var owned, hnr sql.NullBool
	a.attachAttemptToTask(ctx, item, subID, title, unitsRaw, qualityRaw, lastProgress, siteID, tid, purpose, owned, hnr)
	return item
}

func nullableAnyString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (a *App) attachAttemptToTask(ctx context.Context, item map[string]any, subID sql.NullInt64, title, unitsRaw, qualityRaw, lastProgress string, siteID, tid, purpose sql.NullString, owned, hnr sql.NullBool) {
	if siteID.Valid && siteID.String != "" {
		item["site_id"] = siteID.String
		name := siteID.String
		if cfg, ok := sites.Get(siteID.String); ok && cfg.DisplayName != "" {
			name = cfg.DisplayName
		}
		item["site_name"] = name
		if tid.Valid && tid.String != "" {
			var detailURL sql.NullString
			if a.DB.SQL.QueryRowContext(ctx, "SELECT detail_url FROM site_torrent WHERE site_id=? AND torrent_id=?", siteID.String, tid.String).Scan(&detailURL) == nil && detailURL.Valid {
				item["page_url"] = detailURL.String
			}
		}
	}
	if qualityRaw != "" {
		var q map[string]any
		if json.Unmarshal([]byte(qualityRaw), &q) == nil {
			item["resolution"] = q["resolution"]
			item["media_source"] = q["media_source"]
			if remux, ok := q["remux"].(bool); ok {
				item["remux"] = remux
			}
		}
	}
	if subID.Valid {
		var mediaID int64
		var mediaTitle, kind string
		var poster sql.NullString
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT m.id, m.title, m.kind, m.poster_path FROM subscription s JOIN media_item m ON m.id=s.media_item_id WHERE s.id=?`, subID.Int64).
			Scan(&mediaID, &mediaTitle, &kind, &poster)
		if err == nil {
			item["media_item_id"] = mediaID
			item["media_title"] = mediaTitle
			item["media_kind"] = kind
			var posterURL any
			if poster.Valid && poster.String != "" {
				posterURL = tmdbImageURL(poster.String)
				item["poster_url"] = posterURL
			}
			units := []map[string]any{}
			// If attempt has units, use them; otherwise fallback to grabbed wanted items.
			if unitsRaw != "" && unitsRaw != "[]" && unitsRaw != "null" {
				var rawUnits [][]int
				if json.Unmarshal([]byte(unitsRaw), &rawUnits) == nil {
					for _, u := range rawUnits {
						if len(u) == 2 {
							units = append(units, map[string]any{"season_number": u[0], "episode_number": u[1], "status": "grabbed", "replaced": false, "content_missing": false})
						}
					}
				}
			}
			if len(units) == 0 {
				rows, _ := a.DB.SQL.QueryContext(ctx, "SELECT season_number, episode_number, status FROM wanted_item WHERE subscription_id=? AND info_hash=? AND status IN ('grabbed','downloaded')", subID.Int64, item["info_hash"])
				if rows != nil {
					for rows.Next() {
						var sn, en int
						var st string
						if rows.Scan(&sn, &en, &st) == nil {
							units = append(units, map[string]any{"season_number": sn, "episode_number": en, "status": st, "replaced": false, "content_missing": false})
						}
					}
					_ = rows.Close()
				}
			}
			purposeVal := "download"
			if purpose.Valid && purpose.String != "" {
				purposeVal = purpose.String
			}
			item["subscriptions"] = []map[string]any{{
				"id": subID.Int64, "media_item_id": mediaID, "media_title": mediaTitle, "media_kind": kind,
				"poster_url": posterURL, "purpose": purposeVal, "upgrade_keep_old": false, "units": units,
			}}
		}
	}
}

func (a *App) fillTaskMedia(ctx context.Context, item map[string]any, mediaID int64) {
	var title, kind string
	var poster sql.NullString
	if a.DB.SQL.QueryRowContext(ctx, "SELECT title, kind, poster_path FROM media_item WHERE id=?", mediaID).Scan(&title, &kind, &poster) == nil {
		item["media_item_id"] = mediaID
		item["media_title"] = title
		item["media_kind"] = kind
		if poster.Valid && poster.String != "" {
			item["poster_url"] = tmdbImageURL(poster.String)
		}
	}
}

func (a *App) fillTaskSite(ctx context.Context, item map[string]any, siteID, tid sql.NullString) {
	if !siteID.Valid || siteID.String == "" {
		return
	}
	item["site_id"] = siteID.String
	name := siteID.String
	if cfg, ok := sites.Get(siteID.String); ok && cfg.DisplayName != "" {
		name = cfg.DisplayName
	}
	item["site_name"] = name
	if tid.Valid && tid.String != "" {
		var detailURL sql.NullString
		if a.DB.SQL.QueryRowContext(ctx, "SELECT detail_url FROM site_torrent WHERE site_id=? AND torrent_id=?", siteID.String, tid.String).Scan(&detailURL) == nil && detailURL.Valid {
			item["page_url"] = detailURL.String
		}
	}
}

// ---- submit / resolve-target ----

type submitPayload struct {
	SiteID       string
	DownloadURL  string
	TorrentID    *string
	LibraryID    *int64
	Title        *string
	Year         *int64
	Subtitle     *string
	SavePath     *string
	DownloaderID *int64
	AutoRoute    bool
	MediaKind    *string
	TMDBID       *int64
	Category     *string
}

func parseSubmitPayload(w http.ResponseWriter, r *http.Request, locale string) (*submitPayload, bool) {
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return nil, false
	}
	p := &submitPayload{}
	var details []map[string]any
	reqStr := func(key string) string {
		v, present := obj[key]
		if !present || v == nil {
			details = append(details, detail("missing", []string{"body", key}, "Field required", nil))
			return ""
		}
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", key}, "Input should be a valid string", v))
			return ""
		}
		if s == "" {
			details = append(details, detail("string_too_short", []string{"body", key}, "String should have at least 1 character", v))
		}
		return s
	}
	p.SiteID = reqStr("site_id")
	p.DownloadURL = reqStr("download_url")
	optStr := func(key string) *string {
		v, present := obj[key]
		if !present || v == nil {
			return nil
		}
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", key}, "Input should be a valid string", v))
			return nil
		}
		return &s
	}
	p.TorrentID = optStr("torrent_id")
	p.Title = optStr("title")
	p.Subtitle = optStr("subtitle")
	p.SavePath = optStr("save_path")
	p.Category = optStr("category")
	if p.SavePath != nil {
		s := strings.TrimRight(strings.TrimSpace(*p.SavePath), "/")
		if !strings.HasPrefix(s, "/") {
			details = append(details, detail("value_error", []string{"body", "save_path"}, "The save folder must be an absolute path starting with /", *p.SavePath))
		} else {
			p.SavePath = &s
		}
	}
	for _, f := range []struct {
		key string
		dst **int64
	}{{"library_id", &p.LibraryID}, {"year", &p.Year}, {"downloader_id", &p.DownloaderID}, {"tmdb_id", &p.TMDBID}} {
		if v, present := obj[f.key]; present && v != nil {
			n, ok := jsonArgInt64(obj, f.key)
			if !ok {
				details = append(details, detail("int_type", []string{"body", f.key}, "Input should be a valid integer", v))
			} else {
				*f.dst = &n
			}
		}
	}
	if v, present := obj["auto_route"]; present && v != nil {
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_type", []string{"body", "auto_route"}, "Input should be a valid boolean", v))
		} else {
			p.AutoRoute = b
		}
	}
	if v, present := obj["media_kind"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", "media_kind"}, "Input should be a valid string", v))
		} else if s != "movie" && s != "tv" {
			details = append(details, detail("enum", []string{"body", "media_kind"}, "Input should be 'movie' or 'tv'", s))
		} else {
			p.MediaKind = &s
		}
	}
	if p.AutoRoute {
		if p.MediaKind == nil || p.TMDBID == nil || p.Title == nil || *p.Title == "" {
			details = append(details, detail("value_error", []string{"body"}, "Smart import needs a media type, TMDB ID and title", nil))
		}
		if p.LibraryID != nil || p.SavePath != nil {
			details = append(details, detail("value_error", []string{"body"}, "Smart import can’t also set a library or save folder", nil))
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return nil, false
	}
	return p, true
}

func (a *App) chooseDownloader(ctx context.Context, id *int64) (*downloaderRow, error) {
	var row *downloaderRow
	var err error
	if id != nil {
		row, err = a.getDownloaderRow(ctx, *id)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, apperr.BadRequest("errors.sites.downloaderMissing", map[string]any{"id": *id})
		}
		if !row.Enabled {
			return nil, apperr.BadRequest("errors.sites.downloaderDisabled", map[string]any{"name": row.Name})
		}
		return row, nil
	}
	row, err = scanDownloader(a.DB.SQL.QueryRowContext(ctx, "SELECT "+downloaderSelectCols+" FROM downloader_client WHERE is_default = 1 LIMIT 1"))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apperr.BadRequest("errors.downloaders.noImportTarget", nil)
	}
	if err != nil {
		return nil, err
	}
	row.ClientType = normalizeClientType(row.ClientType)
	if !row.Enabled {
		return nil, apperr.BadRequest("errors.sites.downloaderDisabled", map[string]any{"name": row.Name})
	}
	return row, nil
}

func translateSavePath(path string, mappingsRaw sql.NullString) string {
	if path == "" || !mappingsRaw.Valid || mappingsRaw.String == "" {
		return path
	}
	var mappings []dlPathMapping
	if json.Unmarshal([]byte(mappingsRaw.String), &mappings) != nil {
		return path
	}
	best := ""
	remote := ""
	for _, m := range mappings {
		if (path == m.Local || strings.HasPrefix(path, strings.TrimRight(m.Local, "/")+"/")) && len(m.Local) > len(best) {
			best = m.Local
			remote = m.Remote
		}
	}
	if best == "" {
		return path
	}
	return remote + strings.TrimPrefix(path, strings.TrimRight(best, "/"))
}

func deriveLibraryPath(ctx context.Context, db *sql.DB, libraryID int64, title string, year *int64) (string, error) {
	var rootPathsRaw string
	if err := db.QueryRowContext(ctx, "SELECT root_paths FROM library WHERE id = ?", libraryID).Scan(&rootPathsRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", apperr.NotFound("errors.subscription.libraryMissing", map[string]any{"id": libraryID})
		}
		return "", err
	}
	var roots []string
	_ = json.Unmarshal([]byte(rootPathsRaw), &roots)
	if len(roots) == 0 {
		return "", nil
	}
	base := strings.TrimRight(roots[0], "/")
	if title == "" {
		return base, nil
	}
	name := title
	if year != nil && *year > 0 {
		name = fmt.Sprintf("%s (%d)", title, *year)
	}
	return base + "/" + name, nil
}

func (a *App) handleDownloaderSubmit(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := parseSubmitPayload(w, r, locale)
	if !ok {
		return
	}
	principal := principalFromContext(ctx)
	if principal != nil && !principal.IsAdmin {
		if p.SavePath != nil {
			writeAppError(w, r, locale, apperr.Forbidden("errors.downloaders.memberSavePath", nil))
			return
		}
		if p.DownloaderID != nil {
			writeAppError(w, r, locale, apperr.Forbidden("errors.downloaders.memberDownloader", nil))
			return
		}
		if p.AutoRoute {
			writeAppError(w, r, locale, apperr.Forbidden("errors.downloaders.memberSmartImport", nil))
			return
		}
	}
	// Verify site usable.
	var status string
	var enabled bool
	err := a.DB.SQL.QueryRowContext(ctx, "SELECT status, enabled FROM site_credential WHERE site_id = ?", p.SiteID).Scan(&status, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.Conflict("errors.sites.accessNotConfigured", map[string]any{"site": p.SiteID}))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !enabled {
		writeAppError(w, r, locale, apperr.Conflict("errors.sites.accessDisabled", map[string]any{"site": p.SiteID}))
		return
	}
	if status != "active" {
		writeAppError(w, r, locale, apperr.Conflict("errors.sites.accessNotVerified", map[string]any{"site": p.SiteID, "status": status}))
		return
	}
	cfg, ok := sites.Get(p.SiteID)
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.network.siteUnknown", map[string]any{"id": p.SiteID}))
		return
	}
	// Validate download URL belongs to site.
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if cfg.WebBaseURL != "" {
		baseURL = strings.TrimRight(cfg.WebBaseURL, "/")
	}
	dlURL := p.DownloadURL
	if strings.HasPrefix(dlURL, "/") && !strings.HasPrefix(dlURL, "//") {
		dlURL = baseURL + dlURL
	}
	bu, err1 := url.Parse(baseURL)
	du, err2 := url.Parse(dlURL)
	if err1 != nil || err2 != nil || !strings.EqualFold(bu.Hostname(), du.Hostname()) {
		writeAppError(w, r, locale, apperr.BadRequest("errors.sites.downloadLinkMismatch", nil))
		return
	}
	row, err := a.chooseDownloader(ctx, p.DownloaderID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	savePath := ""
	if p.SavePath != nil {
		savePath = *p.SavePath
	} else if p.LibraryID != nil {
		title := ""
		if p.Title != nil {
			title = *p.Title
		}
		derived, err := deriveLibraryPath(ctx, a.DB.SQL, *p.LibraryID, title, p.Year)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		savePath = derived
	} else if row.SavePath.Valid {
		savePath = row.SavePath.String
	}
	// Fetch torrent bytes using site credentials.
	torrentBytes, ferr := a.fetchSiteTorrent(ctx, p.SiteID, dlURL)
	if ferr != nil {
		writeAppError(w, r, locale, ferr)
		return
	}
	infoHash := torrentInfoHash(torrentBytes)
	result, err := downloaders.Add(ctx, a.downloaderConfigFromRow(row), downloaders.AddRequest{
		TorrentData: torrentBytes, SavePath: translateSavePath(savePath, row.PathMappings),
		Category: "movieclaw", Tags: []string{"movieclaw-manual"},
	})
	if err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.downloader.verifyUnexpected", map[string]any{"kind": "Error", "detail": err.Error()}))
		return
	}
	if result.InfoHash == "" {
		result.InfoHash = infoHash
	}
	if result.InfoHash == "" && p.TorrentID != nil {
		result.InfoHash = strings.ToLower(*p.TorrentID)
	}
	// Remember target pref if category given and admin.
	if principal != nil && principal.IsAdmin && p.Category != nil && *p.Category != "" {
		kind := "default"
		var prefPath any
		var prefDL any
		if p.AutoRoute {
			kind = "smart"
		} else if p.SavePath != nil {
			kind = "dir"
			prefPath = *p.SavePath
		}
		if p.DownloaderID != nil {
			prefDL = *p.DownloaderID
		}
		now := settings.FormatDBTime(nowUTC())
		_, _ = a.DB.SQL.ExecContext(ctx, `INSERT INTO download_target_pref (created_at, updated_at, member_id, category, kind, save_path, downloader_id)
			VALUES (?,?,?,?,?,?,?) ON CONFLICT(member_id, category) DO UPDATE SET kind=excluded.kind, save_path=excluded.save_path,
			downloader_id=excluded.downloader_id, updated_at=excluded.updated_at`,
			now, now, principal.OwnerID(), *p.Category, kind, prefPath, prefDL)
	}
	// Remember download watch for push.
	if result.InfoHash != "" && principal != nil {
		a.rememberPushWatch(ctx, principal.OwnerID(), result.InfoHash, savePath, result.Name)
	}
	var outPath any
	if savePath != "" {
		outPath = translateSavePath(savePath, row.PathMappings)
	}
	msgKey := "download.operations.submitted"
	if result.AlreadyExists {
		msgKey = "download.operations.alreadyAdded"
	}
	writeOK(w, map[string]any{
		"info_hash": result.InfoHash, "name": result.Name, "already_exists": result.AlreadyExists,
		"downloader_id": row.ID, "downloader_name": row.Name, "save_path": outPath,
	}, i18n.T(locale, msgKey, map[string]any{"name": row.Name}))
}

func (a *App) fetchSiteTorrent(ctx context.Context, siteID, rawURL string) ([]byte, error) {
	var authType string
	var cookie, apiKey, username, password sql.NullString
	err := a.DB.SQL.QueryRowContext(ctx, "SELECT auth_type, cookie, api_key, username, password FROM site_credential WHERE site_id=?", siteID).
		Scan(&authType, &cookie, &apiKey, &username, &password)
	if err != nil {
		return nil, err
	}
	decrypt := func(v sql.NullString) string {
		if !v.Valid || v.String == "" {
			return ""
		}
		if s, err := a.Box.Decrypt(v.String); err == nil {
			return s
		}
		return v.String
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, apperr.BadRequest("errors.sites.relativePathRequired", nil)
	}
	switch authType {
	case "cookie":
		req.Header.Set("Cookie", decrypt(cookie))
	case "apikey":
		req.Header.Set("x-api-key", decrypt(apiKey))
	case "credential":
		req.SetBasicAuth(username.String, decrypt(password))
	}
	req.Header.Set("User-Agent", "MovieClaw/1.0")
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "errors.sites.connectionFailed", map[string]any{"error": err.Error()})
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, apperr.New(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "errors.sites.authenticationFailed", map[string]any{"error": fmt.Sprintf("HTTP %d", resp.StatusCode)})
	}
	return body, nil
}

// torrentInfoHash computes the BT v1 infohash from a bencoded .torrent's info dict.
func torrentInfoHash(data []byte) string {
	if len(data) == 0 || data[0] != 'd' {
		return ""
	}
	idx := 1
	for idx < len(data) && data[idx] != 'e' {
		k, next, ok := bencodeRead(data, idx)
		if !ok {
			return ""
		}
		key := string(data[k[0]:k[1]])
		vStart := next
		_, vEnd, ok := bencodeRead(data, vStart)
		if !ok {
			return ""
		}
		if key == "info" {
			sum := sha1.Sum(data[vStart:vEnd])
			return hex.EncodeToString(sum[:])
		}
		idx = vEnd
	}
	return ""
}

// bencodeRead returns span of the value and the next index.
func bencodeRead(data []byte, i int) ([2]int, int, bool) {
	if i >= len(data) {
		return [2]int{}, i, false
	}
	switch c := data[i]; {
	case c == 'i':
		j := i + 1
		for j < len(data) && data[j] != 'e' {
			j++
		}
		if j >= len(data) {
			return [2]int{}, i, false
		}
		return [2]int{i, j + 1}, j + 1, true
	case c == 'l' || c == 'd':
		j := i + 1
		for j < len(data) && data[j] != 'e' {
			_, next, ok := bencodeRead(data, j)
			if !ok {
				return [2]int{}, i, false
			}
			j = next
		}
		if j >= len(data) {
			return [2]int{}, i, false
		}
		return [2]int{i, j + 1}, j + 1, true
	case c >= '0' && c <= '9':
		colon := i
		for colon < len(data) && data[colon] != ':' {
			colon++
		}
		if colon >= len(data) {
			return [2]int{}, i, false
		}
		n, err := strconv.Atoi(string(data[i:colon]))
		if err != nil || n < 0 {
			return [2]int{}, i, false
		}
		end := colon + 1 + n
		if end > len(data) {
			return [2]int{}, i, false
		}
		return [2]int{i, end}, end, true
	}
	return [2]int{}, i, false
}

func magnetInfoHash(raw string) string {
	if !strings.HasPrefix(strings.ToLower(raw), "magnet:") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	xt := u.Query().Get("xt")
	if !strings.HasPrefix(strings.ToLower(xt), "urn:btih:") {
		return ""
	}
	h := strings.TrimPrefix(xt[len("urn:btih:"):], "")
	if len(h) == 40 {
		return strings.ToLower(h)
	}
	// base32 32 chars
	if len(h) == 32 {
		const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
		var out []byte
		bits := 0
		val := 0
		for _, ch := range strings.ToUpper(h) {
			idx := strings.IndexRune(alphabet, ch)
			if idx < 0 {
				return ""
			}
			val = (val << 5) | idx
			bits += 5
			if bits >= 8 {
				bits -= 8
				out = append(out, byte(val>>bits))
			}
		}
		if len(out) == 20 {
			return hex.EncodeToString(out)
		}
	}
	return strings.ToLower(h)
}

func (a *App) handleDownloaderSubmitURL(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	body, _ := readBody(r)
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	var details []map[string]any
	urlVal, _ := obj["url"].(string)
	urlVal = strings.TrimSpace(urlVal)
	if urlVal == "" {
		if _, present := obj["url"]; !present {
			details = append(details, detail("missing", []string{"body", "url"}, "Field required", nil))
		} else {
			details = append(details, detail("string_too_short", []string{"body", "url"}, "String should have at least 1 character", obj["url"]))
		}
	} else if len(urlVal) > 4096 {
		details = append(details, detail("string_too_long", []string{"body", "url"}, "String should have at most 4096 characters", urlVal))
	}
	var dlID *int64
	if v, present := obj["downloader_id"]; present && v != nil {
		n, ok := jsonArgInt64(obj, "downloader_id")
		if !ok || n < 1 {
			details = append(details, detail("greater_than_equal", []string{"body", "downloader_id"}, "Input should be greater than or equal to 1", v))
		} else {
			dlID = &n
		}
	}
	var libraryID *int64
	if v, present := obj["library_id"]; present && v != nil {
		n, ok := jsonArgInt64(obj, "library_id")
		if !ok || n < 1 {
			details = append(details, detail("greater_than_equal", []string{"body", "library_id"}, "Input should be greater than or equal to 1", v))
		} else {
			libraryID = &n
		}
	}
	var title *string
	if v, present := obj["title"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", "title"}, "Input should be a valid string", v))
		} else {
			title = &s
		}
	}
	var year *int64
	if v, present := obj["year"]; present && v != nil {
		n, ok := jsonArgInt64(obj, "year")
		if !ok || n < 1888 || n > 2100 {
			details = append(details, detail("greater_than_equal", []string{"body", "year"}, "Input should be between 1888 and 2100", v))
		} else {
			year = &n
		}
	}
	var savePath *string
	if v, present := obj["save_path"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", "save_path"}, "Input should be a valid string", v))
		} else {
			s = strings.TrimRight(strings.TrimSpace(s), "/")
			if !strings.HasPrefix(s, "/") {
				details = append(details, detail("value_error", []string{"body", "save_path"}, "The save folder must be an absolute path starting with /", v))
			} else {
				savePath = &s
			}
		}
	}
	category := "movieclaw"
	if v, present := obj["category"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", "category"}, "Input should be a valid string", v))
		} else {
			s = strings.TrimSpace(s)
			if len(s) < 1 || len([]rune(s)) > 64 {
				details = append(details, detail("string_length", []string{"body", "category"}, "String should be between 1 and 64 characters", v))
			} else {
				category = s
			}
		}
	}
	tags := []string{}
	if v, present := obj["tags"]; present && v != nil {
		arr, ok := v.([]any)
		if !ok {
			details = append(details, detail("list_type", []string{"body", "tags"}, "Input should be a valid list", v))
		} else {
			seen := map[string]bool{}
			for i, it := range arr {
				s, ok := it.(string)
				if !ok {
					details = append(details, detail("string_type", []string{"body", "tags", strconv.Itoa(i)}, "Input should be a valid string", it))
					continue
				}
				s = strings.TrimSpace(s)
				if s != "" && !seen[s] {
					seen[s] = true
					tags = append(tags, s)
				}
			}
		}
	}
	owner := "manual"
	if v, present := obj["owner"]; present && v != nil {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			owner = strings.TrimSpace(s)
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	isMagnet := strings.HasPrefix(strings.ToLower(urlVal), "magnet:")
	if !isMagnet {
		u, err := url.Parse(urlVal)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			writeAppError(w, r, locale, apperr.BadRequest("errors.sites.downloadLinkMismatch", nil))
			return
		}
	}
	row, err := a.chooseDownloader(ctx, dlID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	effectiveSavePath := ""
	if savePath != nil {
		effectiveSavePath = *savePath
	} else if libraryID != nil {
		titleText := ""
		if title != nil {
			titleText = *title
		}
		derived, err := deriveLibraryPath(ctx, a.DB.SQL, *libraryID, titleText, year)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		effectiveSavePath = derived
	} else if row.SavePath.Valid {
		effectiveSavePath = row.SavePath.String
	}
	addReq := downloaders.AddRequest{
		SavePath: translateSavePath(effectiveSavePath, row.PathMappings), Category: category,
		Tags: append([]string{"movieclaw-direct"}, tags...),
	}
	infoHash := ""
	if isMagnet {
		addReq.URL = urlVal
		infoHash = magnetInfoHash(urlVal)
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlVal, nil)
		if err != nil {
			writeAppError(w, r, locale, apperr.BadRequest("errors.sites.downloadLinkMismatch", nil))
			return
		}
		client := &http.Client{Timeout: 30 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			writeAppError(w, r, locale, apperr.New(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "errors.sites.connectionFailed", map[string]any{"error": err.Error()}))
			return
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if resp.StatusCode >= 400 || len(data) == 0 {
			writeAppError(w, r, locale, apperr.BadRequest("errors.sites.downloadLinkMismatch", nil))
			return
		}
		addReq.TorrentData = data
		infoHash = torrentInfoHash(data)
	}
	result, err := downloaders.Add(ctx, a.downloaderConfigFromRow(row), addReq)
	if err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.downloader.verifyUnexpected", map[string]any{"kind": "Error", "detail": err.Error()}))
		return
	}
	if result.InfoHash == "" {
		result.InfoHash = infoHash
	}
	_ = owner
	principal := principalFromContext(ctx)
	if result.InfoHash != "" && principal != nil {
		a.rememberPushWatch(ctx, principal.OwnerID(), result.InfoHash, effectiveSavePath, result.Name)
	}
	var outPath any
	if effectiveSavePath != "" {
		outPath = translateSavePath(effectiveSavePath, row.PathMappings)
	}
	msgKey := "download.operations.submitted"
	if result.AlreadyExists {
		msgKey = "download.operations.alreadyAdded"
	}
	writeOK(w, map[string]any{
		"info_hash": result.InfoHash, "name": result.Name, "already_exists": result.AlreadyExists,
		"downloader_id": row.ID, "downloader_name": row.Name, "save_path": outPath,
	}, i18n.T(locale, msgKey, map[string]any{"name": row.Name}))
}

func (a *App) handleDownloaderResolveTarget(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	body, _ := readBody(r)
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	var details []map[string]any
	kind, _ := obj["kind"].(string)
	title, _ := obj["title"].(string)
	hint, _ := obj["hint"].(string)
	var year *int64
	if v, present := obj["year"]; present && v != nil {
		n, ok := jsonArgInt64(obj, "year")
		if !ok || n < 1888 || n > 2100 {
			details = append(details, detail("greater_than_equal", []string{"body", "year"}, "Input should be between 1888 and 2100", v))
		} else {
			year = &n
		}
	}
	if kind != "" && kind != "movie" && kind != "tv" {
		details = append(details, detail("enum", []string{"body", "kind"}, "Input should be 'movie' or 'tv'", kind))
	}
	hint = strings.TrimSpace(hint)
	hasIdentity := kind != "" && title != "" && year != nil
	if !hasIdentity && hint == "" {
		details = append(details, detail("value_error", []string{"body"}, "Missing identification clues: give a type, title and year, or a search keyword", nil))
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	// Local resolution against media_item by title/year/kind (no external TMDB).
	candidates := []map[string]any{}
	if hasIdentity {
		rows, _ := a.DB.SQL.QueryContext(r.Context(), "SELECT tmdb_id, kind, title, year FROM media_item WHERE kind=? AND LOWER(title)=LOWER(?)", kind, title)
		if rows != nil {
			for rows.Next() {
				var tmdbID sql.NullInt64
				var k, t string
				var y sql.NullInt64
				if rows.Scan(&tmdbID, &k, &t, &y) == nil && tmdbID.Valid {
					var yv any
					if y.Valid {
						yv = y.Int64
					}
					candidates = append(candidates, map[string]any{"tmdb_id": tmdbID.Int64, "kind": k, "title": t, "year": yv})
				}
			}
			_ = rows.Close()
		}
		if len(candidates) == 0 && hint != "" {
			rows, _ = a.DB.SQL.QueryContext(r.Context(), "SELECT tmdb_id, kind, title, year FROM media_item WHERE LOWER(title) LIKE LOWER(?) LIMIT 10", "%"+hint+"%")
			if rows != nil {
				for rows.Next() {
					var tmdbID sql.NullInt64
					var k, t string
					var y sql.NullInt64
					if rows.Scan(&tmdbID, &k, &t, &y) == nil && tmdbID.Valid {
						var yv any
						if y.Valid {
							yv = y.Int64
						}
						candidates = append(candidates, map[string]any{"tmdb_id": tmdbID.Int64, "kind": k, "title": t, "year": yv})
					}
				}
				_ = rows.Close()
			}
		}
	}
	if len(candidates) == 0 {
		status := "not_found"
		msgKey := "download.operations.identityNotFound"
		if hint != "" {
			status = "not_found"
		}
		writeOK(w, map[string]any{"status": status, "candidates": candidates}, i18n.T(locale, msgKey, nil))
		return
	}
	if len(candidates) > 1 {
		writeOK(w, map[string]any{"status": "ambiguous", "candidates": candidates}, i18n.T(locale, "download.operations.identityNeedsConfirmation", nil))
		return
	}
	cand := candidates[0]
	var libID any
	var libName any
	var path any
	mode := "downloader_default"
	okFlag := false
	var libRowID int64
	var libTitle string
	if a.DB.SQL.QueryRowContext(r.Context(), "SELECT id, name FROM library WHERE kind=? ORDER BY is_default DESC, id LIMIT 1", kind).Scan(&libRowID, &libTitle) == nil {
		libID = libRowID
		libName = libTitle
		derived, _ := deriveLibraryPath(r.Context(), a.DB.SQL, libRowID, title, year)
		path = derived
		mode = "inplace"
		okFlag = true
	}
	writeOK(w, map[string]any{
		"status": "ready", "tmdb_id": cand["tmdb_id"], "kind": cand["kind"], "title": title, "year": year,
		"candidates": candidates, "library_id": libID, "library_name": libName, "mode": mode,
		"path": path, "entry_dir": path, "staging_path": nil, "route_matched": nil,
		"route_reason_key": nil, "route_reason_params": nil, "route_reason": nil,
		"ok": okFlag, "warning_key": nil, "warning_params": nil, "warning": nil,
	}, i18n.T(locale, "download.operations.targetPreviewed", nil))
}

// rememberPushWatch stores a download watch row for push completion notifications.
func (a *App) rememberPushWatch(ctx context.Context, memberID int64, infoHash, savePath, name string) {
	if infoHash == "" {
		return
	}
	now := settings.FormatDBTime(nowUTC())
	_, _ = a.DB.SQL.ExecContext(ctx, `INSERT INTO push_download_watch (created_at, updated_at, member_id, info_hash, save_path, download_name, batch_ids)
		VALUES (?,?,?,?,?,?, '[]') ON CONFLICT(member_id, info_hash) DO UPDATE SET save_path=excluded.save_path,
		download_name=excluded.download_name, updated_at=excluded.updated_at`,
		now, now, memberID, infoHash, nullableStr(savePath), nullableStr(name))
}

func nullableStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

var _ = json.Valid
