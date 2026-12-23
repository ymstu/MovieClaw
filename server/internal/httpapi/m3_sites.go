package httpapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/sites"
)

func (a *App) registerSiteRoutes(r chi.Router) {
	r.Get("/api/v1/sites/catalog", a.handleSiteCatalog)
	r.Get("/api/v1/sites", a.handleSitesList)
	r.Post("/api/v1/sites", a.handleSiteAdd)
	r.Get("/api/v1/sites/sync-stats", a.handleSiteSyncStats)
	r.Get("/api/v1/sites/boost-pool", a.handleSiteBoostPool)
	r.Post("/api/v1/sites/boost-pool/cleanup", a.handleSiteBoostPoolCleanup)
	r.Get("/api/v1/sites/boost-stats", a.handleSiteBoostStats)
	r.Get("/api/v1/sites/{site_id}", a.handleSiteShow)
	r.Put("/api/v1/sites/{site_id}", a.handleSiteUpdate)
	r.Delete("/api/v1/sites/{site_id}", a.handleSiteDelete)
	r.Patch("/api/v1/sites/{site_id}/status", a.handleSiteStatus)
	r.Patch("/api/v1/sites/{site_id}/protection", a.handleSiteProtection)
	r.Patch("/api/v1/sites/{site_id}/ratio-boost", a.handleSiteRatioBoost)
	r.Patch("/api/v1/sites/{site_id}/ratio-boost/pause", a.handleSiteBoostPause)
	r.Post("/api/v1/sites/{site_id}/verify", a.handleSiteVerify)
	r.Post("/api/v1/sites/{site_id}/proxy", a.handleSiteProxy)
}

type siteProfileView struct {
	Username        string   `json:"username"`
	UserClass       string   `json:"user_class"`
	UploadedBytes   int64    `json:"uploaded_bytes"`
	DownloadedBytes int64    `json:"downloaded_bytes"`
	Ratio           *float64 `json:"ratio"`
	Bonus           *float64 `json:"bonus"`
	SeedingCount    int64    `json:"seeding_count"`
	LeechingCount   int64    `json:"leeching_count"`
	FetchedAt       string   `json:"fetched_at"`
}

type siteView struct {
	SiteID            string           `json:"site_id"`
	AuthType          string           `json:"auth_type"`
	Enabled           bool             `json:"enabled"`
	Status            string           `json:"status"`
	Usable            bool             `json:"usable"`
	Protected         bool             `json:"protected"`
	BoostEnabled      bool             `json:"boost_enabled"`
	BoostPaused       bool             `json:"boost_paused"`
	BoostBudgetBytes  int64            `json:"boost_budget_bytes"`
	BoostHoldDays     int64            `json:"boost_hold_days"`
	BoostDownloaderID *int64           `json:"boost_downloader_id"`
	LastVerifiedAt    *string          `json:"last_verified_at"`
	LastCheckedAt     *string          `json:"last_checked_at"`
	LastError         *string          `json:"last_error"`
	Profile           *siteProfileView `json:"profile"`
	CreatedAt         string           `json:"created_at"`
	UpdatedAt         string           `json:"updated_at"`
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func siteNullableTime(v sql.NullString) *string {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return nil
	}
	s := formatAPIRaw(v.String)
	return &s
}

func (a *App) siteProfile(ctx context.Context, siteID string) (*siteProfileView, error) {
	var p siteProfileView
	var ratio, bonus sql.NullFloat64
	var fetched string
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT username, user_class, uploaded_bytes, downloaded_bytes,
		ratio, bonus, seeding_count, leeching_count, fetched_at FROM site_user_profile WHERE site_id = ?`, siteID).
		Scan(&p.Username, &p.UserClass, &p.UploadedBytes, &p.DownloadedBytes, &ratio, &bonus, &p.SeedingCount, &p.LeechingCount, &fetched)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if ratio.Valid && !math.IsInf(ratio.Float64, 0) && !math.IsNaN(ratio.Float64) {
		v := ratio.Float64
		p.Ratio = &v
	}
	if bonus.Valid && !math.IsInf(bonus.Float64, 0) && !math.IsNaN(bonus.Float64) {
		v := bonus.Float64
		p.Bonus = &v
	}
	p.FetchedAt = formatAPIRaw(fetched)
	return &p, nil
}

func (a *App) siteViewFromRow(ctx context.Context, siteID string) (*siteView, error) {
	var v siteView
	var lastVerified, lastChecked, lastError sql.NullString
	var budget, hold int64
	var dlID sql.NullInt64
	var created, updated string
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT site_id, auth_type, enabled, status, protected, boost_enabled, boost_paused,
		boost_budget_bytes, boost_hold_days, boost_downloader_id, last_verified_at, last_checked_at, last_error, created_at, updated_at
		FROM site_credential WHERE site_id = ?`, siteID).Scan(
		&v.SiteID, &v.AuthType, &v.Enabled, &v.Status, &v.Protected, &v.BoostEnabled, &v.BoostPaused,
		&budget, &hold, &dlID, &lastVerified, &lastChecked, &lastError, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v.BoostBudgetBytes = budget
	v.BoostHoldDays = hold
	if dlID.Valid {
		id := dlID.Int64
		v.BoostDownloaderID = &id
	}
	v.Usable = v.Enabled && v.Status == "active"
	v.LastVerifiedAt = siteNullableTime(lastVerified)
	v.LastCheckedAt = siteNullableTime(lastChecked)
	if lastError.Valid && lastError.String != "" {
		s := lastError.String
		v.LastError = &s
	}
	v.CreatedAt = formatAPIRaw(created)
	v.UpdatedAt = formatAPIRaw(updated)
	p, err := a.siteProfile(ctx, siteID)
	if err != nil {
		return nil, err
	}
	v.Profile = p
	return &v, nil
}

func (a *App) handleSiteCatalog(w http.ResponseWriter, r *http.Request) {
	items := []map[string]any{}
	for _, cfg := range sites.List() {
		reqs := []map[string]any{}
		for _, t := range cfg.SupportedAuthTypes {
			fields := sites.RequiredFields(t)
			if fields == nil {
				fields = []string{}
			}
			reqs = append(reqs, map[string]any{"auth_type": t, "required_fields": fields})
		}
		items = append(items, map[string]any{
			"site_id": cfg.SiteID, "display_name": cfg.DisplayName, "base_url": cfg.BaseURL,
			"supported_auth_types": reqs,
		})
	}
	writeOK(w, items, "success")
}

func (a *App) handleSitesList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT site_id FROM site_credential ORDER BY site_id")
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			writeAppError(w, r, localeFrom(r), err)
			return
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	views := []*siteView{}
	for _, id := range ids {
		v, err := a.siteViewFromRow(ctx, id)
		if err != nil {
			writeAppError(w, r, localeFrom(r), err)
			return
		}
		if v != nil {
			views = append(views, v)
		}
	}
	writeOK(w, views, "success")
}

func (a *App) handleSiteShow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	siteID := chi.URLParam(r, "site_id")
	v, err := a.siteViewFromRow(ctx, siteID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if v == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.sites.notConfigured", map[string]any{"id": siteID}))
		return
	}
	writeOK(w, v, "success")
}

type sitePayload struct {
	SiteID   string
	AuthType string
	Cookie   *string
	APIKey   *string
	Username *string
	Password *string
	Enabled  *bool
}

func parseSitePayload(w http.ResponseWriter, r *http.Request, locale string, needSiteID bool) (*sitePayload, bool) {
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
	p := &sitePayload{}
	var details []map[string]any
	strField := func(key string, dst **string, required bool) {
		v, present := obj[key]
		if !present || v == nil {
			if required {
				details = append(details, detail("missing", []string{"body", key}, "Field required", nil))
			}
			return
		}
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", key}, "Input should be a valid string", v))
			return
		}
		*dst = &s
	}
	strFieldReq := func(key string, dst *string) {
		v, present := obj[key]
		if !present || v == nil {
			details = append(details, detail("missing", []string{"body", key}, "Field required", nil))
			return
		}
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", key}, "Input should be a valid string", v))
			return
		}
		*dst = s
	}
	if needSiteID {
		strFieldReq("site_id", &p.SiteID)
	}
	strFieldReq("auth_type", &p.AuthType)
	if p.AuthType != "" {
		switch p.AuthType {
		case "cookie", "apikey", "credential":
		default:
			details = append(details, detail("enum", []string{"body", "auth_type"}, "Input should be 'cookie', 'apikey' or 'credential'", p.AuthType))
		}
	}
	strField("cookie", &p.Cookie, false)
	strField("api_key", &p.APIKey, false)
	strField("username", &p.Username, false)
	strField("password", &p.Password, false)
	if v, present := obj["enabled"]; present && v != nil {
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_type", []string{"body", "enabled"}, "Input should be a valid boolean", v))
		} else {
			p.Enabled = &b
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return nil, false
	}
	return p, true
}

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (a *App) configureSite(ctx context.Context, siteID string, p *sitePayload) (*siteView, error) {
	existing, err := a.siteViewFromRow(ctx, siteID)
	if err != nil {
		return nil, err
	}
	if existing != nil && existing.Status == "verifying" {
		return nil, apperr.Conflict("errors.sites.verifying", map[string]any{"id": siteID})
	}
	cfg, ok := sites.Get(siteID)
	if !ok {
		return nil, apperr.NotFound("errors.sites.missing", map[string]any{"id": siteID})
	}
	if !sites.AuthTypeSupported(cfg, p.AuthType) {
		supported := strings.Join(cfg.SupportedAuthTypes, "、")
		if supported == "" {
			supported = i18n.T("zh-Hans", "common.value.none", nil)
		}
		return nil, apperr.BadRequest("errors.sites.authTypeUnsupported", map[string]any{"id": siteID, "type": p.AuthType, "supported": supported})
	}
	values := map[string]*string{"cookie": p.Cookie, "api_key": p.APIKey, "username": p.Username, "password": p.Password}
	var missing []string
	for _, f := range sites.RequiredFields(p.AuthType) {
		v := values[f]
		if v == nil || strings.TrimSpace(*v) == "" {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		return nil, apperr.BadRequest("errors.sites.authFieldsRequired", map[string]any{"type": p.AuthType, "fields": strings.Join(missing, ", ")})
	}
	encrypt := func(v *string) (*string, error) {
		if v == nil || *v == "" {
			return nil, nil
		}
		tok, err := a.Box.Encrypt(*v)
		if err != nil {
			return nil, err
		}
		return &tok, nil
	}
	cookieEnc, err := encrypt(p.Cookie)
	if err != nil {
		return nil, err
	}
	apiKeyEnc, err := encrypt(p.APIKey)
	if err != nil {
		return nil, err
	}
	passEnc, err := encrypt(p.Password)
	if err != nil {
		return nil, err
	}
	now := settings.FormatDBTime(nowUTC())
	if existing == nil {
		enabled := true
		if p.Enabled != nil {
			enabled = *p.Enabled
		}
		_, err = a.DB.SQL.ExecContext(ctx, `INSERT INTO site_credential
			(created_at, updated_at, site_id, auth_type, cookie, api_key, username, password, enabled, status)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending')`,
			now, now, siteID, p.AuthType, cookieEnc, apiKeyEnc, p.Username, passEnc, boolToInt(enabled))
		if err != nil {
			return nil, err
		}
	} else {
		keepStatus := p.Enabled == nil && !existing.Enabled
		var enabledArg any
		if p.Enabled != nil {
			enabledArg = boolToInt(*p.Enabled)
		}
		status := existing.Status
		if !keepStatus {
			status = "pending"
		}
		if p.Enabled != nil {
			_, err = a.DB.SQL.ExecContext(ctx, `UPDATE site_credential SET updated_at=?, auth_type=?, cookie=?, api_key=?, username=?, password=?, enabled=?, status=?, last_error=CASE WHEN ? THEN NULL ELSE last_error END, last_error_ref=CASE WHEN ? THEN NULL ELSE last_error_ref END WHERE site_id=?`,
				now, p.AuthType, cookieEnc, apiKeyEnc, p.Username, passEnc, enabledArg, status, !keepStatus, !keepStatus, siteID)
		} else {
			_, err = a.DB.SQL.ExecContext(ctx, `UPDATE site_credential SET updated_at=?, auth_type=?, cookie=?, api_key=?, username=?, password=?, status=?, last_error=CASE WHEN ? THEN NULL ELSE last_error END, last_error_ref=CASE WHEN ? THEN NULL ELSE last_error_ref END WHERE site_id=?`,
				now, p.AuthType, cookieEnc, apiKeyEnc, p.Username, passEnc, status, !keepStatus, !keepStatus, siteID)
		}
		if err != nil {
			return nil, err
		}
	}
	_, _ = a.DB.SQL.ExecContext(ctx, "DELETE FROM site_cookie WHERE site_id = ?", siteID)
	_, _ = a.DB.SQL.ExecContext(ctx, `INSERT INTO site_sync_cursor (created_at, updated_at, site_id, tracking_since, sync_interval_seconds, next_sync_at, consecutive_failures)
		VALUES (?, ?, ?, ?, 900, NULL, 0) ON CONFLICT(site_id) DO NOTHING`, now, now, siteID, now)
	return a.siteViewFromRow(ctx, siteID)
}

func (a *App) startSiteVerification(ctx context.Context, siteID string) error {
	v, err := a.siteViewFromRow(ctx, siteID)
	if err != nil {
		return err
	}
	if v == nil {
		return apperr.NotFound("errors.sites.notConfigured", map[string]any{"id": siteID})
	}
	if v.Status == "verifying" {
		return apperr.Conflict("errors.sites.verifying", map[string]any{"id": siteID})
	}
	now := settings.FormatDBTime(nowUTC())
	_, err = a.DB.SQL.ExecContext(ctx, "UPDATE site_credential SET status='verifying', updated_at=? WHERE site_id=?", now, siteID)
	return err
}

func (a *App) handleSiteAdd(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := parseSitePayload(w, r, locale, true)
	if !ok {
		return
	}
	v, err := a.configureSite(ctx, p.SiteID, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.startSiteVerification(ctx, p.SiteID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	v, _ = a.siteViewFromRow(ctx, p.SiteID)
	a.verifySiteAsync(p.SiteID)
	writeOK(w, v, i18n.T(locale, "settings.sites.created", nil))
}

func (a *App) handleSiteUpdate(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	siteID := chi.URLParam(r, "site_id")
	p, ok := parseSitePayload(w, r, locale, false)
	if !ok {
		return
	}
	v, err := a.configureSite(ctx, siteID, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.startSiteVerification(ctx, siteID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	v, _ = a.siteViewFromRow(ctx, siteID)
	a.verifySiteAsync(siteID)
	writeOK(w, v, i18n.T(locale, "settings.sites.updated", nil))
}

func (a *App) handleSiteStatus(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	siteID := chi.URLParam(r, "site_id")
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
	res, err := a.DB.SQL.ExecContext(ctx, "UPDATE site_credential SET enabled=?, updated_at=? WHERE site_id=?", boolToInt(b), settings.FormatDBTime(nowUTC()), siteID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.sites.notConfigured", map[string]any{"id": siteID}))
		return
	}
	v, _ := a.siteViewFromRow(ctx, siteID)
	writeOK(w, v, "success")
}

func (a *App) handleSiteProtection(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	siteID := chi.URLParam(r, "site_id")
	body, _ := readBody(r)
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	b, isBool := obj["protected"].(bool)
	if _, present := obj["protected"]; !present || !isBool {
		validationError(w, r, locale, []map[string]any{detail("bool_type", []string{"body", "protected"}, "Input should be a valid boolean", obj["protected"])})
		return
	}
	res, err := a.DB.SQL.ExecContext(ctx, "UPDATE site_credential SET protected=?, updated_at=? WHERE site_id=?", boolToInt(b), settings.FormatDBTime(nowUTC()), siteID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.sites.notConfigured", map[string]any{"id": siteID}))
		return
	}
	v, _ := a.siteViewFromRow(ctx, siteID)
	writeOK(w, v, "success")
}

func (a *App) handleSiteRatioBoost(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	siteID := chi.URLParam(r, "site_id")
	body, _ := readBody(r)
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	var details []map[string]any
	enabled, okE := obj["enabled"].(bool)
	if _, present := obj["enabled"]; !present || !okE {
		details = append(details, detail("bool_type", []string{"body", "enabled"}, "Input should be a valid boolean", obj["enabled"]))
	}
	var budget *int64
	if v, present := obj["budget_bytes"]; present && v != nil {
		n, ok := jsonArgInt64(obj, "budget_bytes")
		if !ok {
			details = append(details, detail("int_type", []string{"body", "budget_bytes"}, "Input should be a valid integer", v))
		} else {
			budget = &n
		}
	}
	var hold *int64
	if v, present := obj["hold_days"]; present && v != nil {
		n, ok := jsonArgInt64(obj, "hold_days")
		if !ok {
			details = append(details, detail("int_type", []string{"body", "hold_days"}, "Input should be a valid integer", v))
		} else {
			hold = &n
		}
	}
	var dlID *int64
	if v, present := obj["downloader_id"]; present && v != nil {
		n, ok := jsonArgInt64(obj, "downloader_id")
		if !ok {
			details = append(details, detail("int_type", []string{"body", "downloader_id"}, "Input should be a valid integer", v))
		} else {
			dlID = &n
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if budget != nil && *budget < 1024*1024*1024 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.sites.seedingBudgetMinimum", nil))
		return
	}
	if hold != nil && (*hold < 0 || *hold > 30) {
		writeAppError(w, r, locale, apperr.BadRequest("errors.sites.seedingRetentionRange", nil))
		return
	}
	if dlID != nil {
		var enabled bool
		var name string
		err := a.DB.SQL.QueryRowContext(ctx, "SELECT enabled, name FROM downloader_client WHERE id = ?", *dlID).Scan(&enabled, &name)
		if errors.Is(err, sql.ErrNoRows) {
			writeAppError(w, r, locale, apperr.BadRequest("errors.sites.downloaderMissing", map[string]any{"id": *dlID}))
			return
		}
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if !enabled {
			writeAppError(w, r, locale, apperr.BadRequest("errors.sites.downloaderDisabled", map[string]any{"name": name}))
			return
		}
	}
	v, err := a.siteViewFromRow(ctx, siteID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if v == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.sites.notConfigured", map[string]any{"id": siteID}))
		return
	}
	now := settings.FormatDBTime(nowUTC())
	newBudget := v.BoostBudgetBytes
	if budget != nil {
		newBudget = *budget
	}
	newHold := v.BoostHoldDays
	if hold != nil {
		newHold = *hold
	}
	newDL := v.BoostDownloaderID
	if dlID != nil {
		newDL = dlID
	}
	paused := v.BoostPaused
	if !enabled && paused {
		paused = false
	}
	_, err = a.DB.SQL.ExecContext(ctx, `UPDATE site_credential SET boost_enabled=?, boost_budget_bytes=?, boost_hold_days=?,
		boost_downloader_id=?, boost_paused=?, updated_at=? WHERE site_id=?`,
		boolToInt(enabled), newBudget, newHold, newDL, boolToInt(paused), now, siteID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if enabled {
		_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE site_sync_cursor SET next_sync_at=NULL, updated_at=? WHERE site_id=?", now, siteID)
	}
	v, _ = a.siteViewFromRow(ctx, siteID)
	writeOK(w, v, "success")
}

func (a *App) handleSiteBoostPause(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	siteID := chi.URLParam(r, "site_id")
	body, _ := readBody(r)
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	paused, isBool := obj["paused"].(bool)
	if _, present := obj["paused"]; !present || !isBool {
		validationError(w, r, locale, []map[string]any{detail("bool_type", []string{"body", "paused"}, "Input should be a valid boolean", obj["paused"])})
		return
	}
	v, err := a.siteViewFromRow(ctx, siteID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if v == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.sites.notConfigured", map[string]any{"id": siteID}))
		return
	}
	if !v.BoostEnabled {
		writeAppError(w, r, locale, apperr.BadRequest("errors.sites.seedingDisabled", map[string]any{"id": siteID}))
		return
	}
	_, err = a.DB.SQL.ExecContext(ctx, "UPDATE site_credential SET boost_paused=?, updated_at=? WHERE site_id=?", boolToInt(paused), settings.FormatDBTime(nowUTC()), siteID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	v, _ = a.siteViewFromRow(ctx, siteID)
	msgKey := "settings.sites.boostResumed"
	if paused {
		msgKey = "settings.sites.boostPaused"
	}
	writeOK(w, v, i18n.T(locale, msgKey, nil))
}

func (a *App) handleSiteVerify(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	siteID := chi.URLParam(r, "site_id")
	if err := a.startSiteVerification(ctx, siteID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	v, _ := a.siteViewFromRow(ctx, siteID)
	a.verifySiteAsync(siteID)
	writeOK(w, v, i18n.T(locale, "settings.sites.retested", nil))
}

func (a *App) handleSiteDelete(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	siteID := chi.URLParam(r, "site_id")
	v, err := a.siteViewFromRow(ctx, siteID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if v == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.sites.notConfigured", map[string]any{"id": siteID}))
		return
	}
	if v.Status == "verifying" {
		writeAppError(w, r, locale, apperr.Conflict("errors.sites.verifying", map[string]any{"id": siteID}))
		return
	}
	for _, q := range []string{
		"DELETE FROM site_credential WHERE site_id = ?",
		"DELETE FROM site_cookie WHERE site_id = ?",
		"DELETE FROM site_user_profile WHERE site_id = ?",
	} {
		if _, err := a.DB.SQL.ExecContext(ctx, q, siteID); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	writeOK(w, map[string]any{"site_id": siteID}, i18n.T(locale, "settings.sites.deleted", nil))
}

func (a *App) handleSiteSyncStats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	counts := map[string]int64{}
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT site_id, COUNT(*) FROM site_torrent GROUP BY site_id")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for rows.Next() {
		var sid string
		var n int64
		if err := rows.Scan(&sid, &n); err == nil {
			counts[sid] = n
		}
	}
	_ = rows.Close()
	out := map[string]map[string]any{}
	curRows, err := a.DB.SQL.QueryContext(ctx, `SELECT site_id, tracking_since, last_sync_at, last_success_at, next_sync_at,
		sync_interval_seconds, last_new_count, last_error, consecutive_failures FROM site_sync_cursor`)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	seen := map[string]bool{}
	for curRows.Next() {
		var sid string
		var tracking, lastSync, lastSuccess, nextSync, lastErr sql.NullString
		var interval, lastNew, failures sql.NullInt64
		if err := curRows.Scan(&sid, &tracking, &lastSync, &lastSuccess, &nextSync, &interval, &lastNew, &lastErr, &failures); err != nil {
			continue
		}
		seen[sid] = true
		item := map[string]any{
			"torrent_count":         counts[sid],
			"tracking_since":        siteNullableTime(tracking),
			"last_sync_at":          siteNullableTime(lastSync),
			"last_success_at":       siteNullableTime(lastSuccess),
			"next_sync_at":          siteNullableTime(nextSync),
			"sync_interval_seconds": nil,
			"last_new_count":        nil,
			"last_error":            siteNullableTime(lastErr),
			"consecutive_failures":  int64(0),
		}
		if interval.Valid {
			item["sync_interval_seconds"] = interval.Int64
		}
		if lastNew.Valid {
			item["last_new_count"] = lastNew.Int64
		}
		if failures.Valid {
			item["consecutive_failures"] = failures.Int64
		}
		out[sid] = item
	}
	_ = curRows.Close()
	for sid, n := range counts {
		if !seen[sid] {
			out[sid] = map[string]any{
				"torrent_count": n, "tracking_since": nil, "last_sync_at": nil, "last_success_at": nil,
				"next_sync_at": nil, "sync_interval_seconds": nil, "last_new_count": nil,
				"last_error": nil, "consecutive_failures": int64(0),
			}
		}
	}
	writeOK(w, out, "success")
}

func (a *App) handleSiteBoostStats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	out := map[string]map[string]any{}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT c.site_id,
		SUM(CASE WHEN t.state='active' THEN 1 ELSE 0 END),
		SUM(CASE WHEN t.state='active' THEN t.size_bytes ELSE 0 END),
		MAX(c.boost_budget_bytes),
		COALESCE(SUM(t.uploaded_bytes),0),
		SUM(CASE WHEN t.evicted_at IS NOT NULL THEN 1 ELSE 0 END)
		FROM site_credential c LEFT JOIN ratio_boost_task t ON t.site_id=c.site_id
		WHERE c.boost_enabled=1 OR t.id IS NOT NULL GROUP BY c.site_id`)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for rows.Next() {
		var sid string
		var active, used, budget, uploaded, evicted sql.NullInt64
		if err := rows.Scan(&sid, &active, &used, &budget, &uploaded, &evicted); err != nil {
			continue
		}
		out[sid] = map[string]any{
			"active_count": active.Int64, "used_bytes": used.Int64, "budget_bytes": budget.Int64,
			"uploaded_bytes_total": uploaded.Int64, "evicted_count": evicted.Int64,
			"uploaded_bytes_24h": int64(0), "avg_used_bytes_24h": int64(0),
			"uploaded_bytes_7d": int64(0), "avg_used_bytes_7d": int64(0),
		}
	}
	_ = rows.Close()
	writeOK(w, out, "success")
}

func (a *App) handleSiteBoostPool(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	type taskRow struct {
		infoHash string
		siteID   string
		size     int64
		cleanup  sql.NullString
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT info_hash, site_id, size_bytes, cleanup_after FROM ratio_boost_task WHERE state='active' ORDER BY site_id, id`)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var tasks []taskRow
	for rows.Next() {
		var t taskRow
		if err := rows.Scan(&t.infoHash, &t.siteID, &t.size, &t.cleanup); err == nil {
			tasks = append(tasks, t)
		}
	}
	_ = rows.Close()
	siteAgg := map[string]map[string]any{}
	taskViews := []map[string]any{}
	now := nowUTC()
	for _, t := range tasks {
		sid := t.siteID
		if _, ok := siteAgg[sid]; !ok {
			siteAgg[sid] = map[string]any{
				"site_id": sid, "site_name": sid, "boost_enabled": false, "boost_paused": false,
				"task_count": int64(0), "size_bytes": int64(0), "deletable_count": int64(0),
				"deletable_bytes": int64(0), "protected_count": int64(0), "protected_bytes": int64(0),
				"protected_until": nil, "scheduled_count": int64(0),
			}
		}
		agg := siteAgg[sid]
		agg["task_count"] = agg["task_count"].(int64) + 1
		agg["size_bytes"] = agg["size_bytes"].(int64) + t.size
		protected := false
		if t.cleanup.Valid && t.cleanup.String != "" {
			if ts, err := settings.ParseDBTime(t.cleanup.String); err == nil && ts.After(now) {
				protected = true
			}
		}
		if protected {
			agg["protected_count"] = agg["protected_count"].(int64) + 1
			agg["protected_bytes"] = agg["protected_bytes"].(int64) + t.size
		} else {
			agg["deletable_count"] = agg["deletable_count"].(int64) + 1
			agg["deletable_bytes"] = agg["deletable_bytes"].(int64) + t.size
		}
		if t.cleanup.Valid && t.cleanup.String != "" {
			agg["scheduled_count"] = agg["scheduled_count"].(int64) + 1
		}
		taskViews = append(taskViews, map[string]any{
			"info_hash": t.infoHash, "site_id": sid, "protected_until": siteNullableTime(t.cleanup),
			"cleanup_scheduled": t.cleanup.Valid && t.cleanup.String != "",
		})
	}
	for sid, agg := range siteAgg {
		var name string
		var enabled, paused bool
		err := a.DB.SQL.QueryRowContext(ctx, "SELECT boost_enabled, boost_paused FROM site_credential WHERE site_id = ?", sid).Scan(&enabled, &paused)
		if err == nil {
			agg["boost_enabled"] = enabled
			agg["boost_paused"] = paused
		}
		if cfg, ok := sites.Get(sid); ok {
			name = cfg.DisplayName
		}
		agg["site_name"] = name
	}
	siteList := []map[string]any{}
	for _, agg := range siteAgg {
		siteList = append(siteList, agg)
	}
	sort.Slice(siteList, func(i, j int) bool { return siteList[i]["site_id"].(string) < siteList[j]["site_id"].(string) })
	writeOK(w, map[string]any{"sites": siteList, "tasks": taskViews}, "success")
}

func (a *App) handleSiteBoostPoolCleanup(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	body, _ := readBody(r)
	obj, _ := parseJSONObject(body)
	if obj == nil {
		obj = map[string]any{}
	}
	force, _ := obj["force"].(bool)
	disableBoost := true
	if v, ok := obj["disable_boost"].(bool); ok {
		disableBoost = v
	}
	var siteIDs []string
	if v, present := obj["site_ids"]; present && v != nil {
		if arr, ok := v.([]any); ok {
			for _, it := range arr {
				if s, ok := it.(string); ok {
					siteIDs = append(siteIDs, s)
				}
			}
		}
	}
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT site_id, info_hash, size_bytes, cleanup_after FROM ratio_boost_task WHERE state='active'")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	type item struct {
		sid, hash string
		size      int64
		cleanup   sql.NullString
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.sid, &it.hash, &it.size, &it.cleanup); err == nil {
			items = append(items, it)
		}
	}
	_ = rows.Close()
	filter := map[string]bool{}
	for _, sid := range siteIDs {
		filter[sid] = true
	}
	now := settings.FormatDBTime(nowUTC())
	nowT := nowUTC()
	var deleted, deletedBytes, scheduled int64
	var scheduledUntil *string
	disabled := []string{}
	doneSites := map[string]bool{}
	for _, it := range items {
		if len(filter) > 0 && !filter[it.sid] {
			continue
		}
		if disableBoost && !doneSites[it.sid] {
			doneSites[it.sid] = true
			res, _ := a.DB.SQL.ExecContext(ctx, "UPDATE site_credential SET boost_enabled=0, boost_paused=0, updated_at=? WHERE site_id=? AND boost_enabled=1", now, it.sid)
			if n, _ := res.RowsAffected(); n > 0 {
				disabled = append(disabled, it.sid)
			}
		}
		if it.cleanup.Valid && it.cleanup.String != "" {
			if ts, err := settings.ParseDBTime(it.cleanup.String); err == nil && ts.After(nowT) && !force {
				scheduled++
				if scheduledUntil == nil || it.cleanup.String > *scheduledUntil {
					s := it.cleanup.String
					scheduledUntil = &s
				}
				continue
			}
		}
		_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE ratio_boost_task SET state='evicted', evicted_at=?, evict_reason='manual_cleanup', updated_at=? WHERE info_hash=?", now, now, it.hash)
		deleted++
		deletedBytes += it.size
	}
	var until any
	if scheduledUntil != nil {
		until = formatAPIRaw(*scheduledUntil)
	}
	writeOK(w, map[string]any{
		"deleted_count": deleted, "deleted_bytes": deletedBytes, "scheduled_count": scheduled,
		"scheduled_until": until, "failed_count": int64(0), "disabled_sites": disabled,
	}, i18n.T(locale, "settings.sites.noBoostCleanup", nil))
}

// ---- site proxy ----

func proxyPathError(path string) string {
	if strings.TrimSpace(path) == "" {
		return "errors.sitePath.empty"
	}
	if strings.HasPrefix(path, "//") {
		return "errors.sitePath.protocolRelative"
	}
	if strings.Contains(path, "://") {
		return "errors.sitePath.scheme"
	}
	if strings.Contains(path, "\\") {
		return "errors.sitePath.backslash"
	}
	if strings.ContainsAny(path, "\r\n\t") {
		return "errors.sitePath.control"
	}
	return ""
}

func (a *App) handleSiteProxy(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	siteID := chi.URLParam(r, "site_id")
	cfg, ok := sites.Get(siteID)
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.network.siteUnknown", map[string]any{"id": siteID}))
		return
	}
	body, _ := readBody(r)
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	method, _ := obj["method"].(string)
	path, _ := obj["path"].(string)
	baseChoice, _ := obj["base"].(string)
	if baseChoice == "" {
		baseChoice = "web"
	}
	if method != "GET" && method != "POST" {
		validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"body", "method"}, "Input should be 'GET' or 'POST'", obj["method"])})
		return
	}
	if baseChoice != "web" && baseChoice != "api" {
		validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"body", "base"}, "Input should be 'web' or 'api'", obj["base"])})
		return
	}
	if msgKey := proxyPathError(path); msgKey != "" {
		writeAppError(w, r, locale, apperr.BadRequest(msgKey, nil))
		return
	}
	baseURL := cfg.BaseURL
	if baseChoice == "web" && cfg.WebBaseURL != "" {
		baseURL = cfg.WebBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	finalURL := baseURL + "/" + strings.TrimLeft(path, "/")
	bu, err1 := url.Parse(baseURL)
	fu, err2 := url.Parse(finalURL)
	if err1 != nil || err2 != nil || !strings.EqualFold(bu.Scheme, fu.Scheme) || !strings.EqualFold(bu.Hostname(), fu.Hostname()) {
		writeAppError(w, r, locale, apperr.BadRequest("errors.sites.relativePathRequired", nil))
		return
	}
	var status string
	var enabled bool
	var authType string
	var cookie, apiKey, username, password sql.NullString
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT status, enabled, auth_type, cookie, api_key, username, password FROM site_credential WHERE site_id = ?`, siteID).
		Scan(&status, &enabled, &authType, &cookie, &apiKey, &username, &password)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.Conflict("errors.sites.accessNotConfigured", map[string]any{"site": siteID}))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !enabled {
		writeAppError(w, r, locale, apperr.Conflict("errors.sites.accessDisabled", map[string]any{"site": siteID}))
		return
	}
	if status != "active" {
		writeAppError(w, r, locale, apperr.Conflict("errors.sites.accessNotVerified", map[string]any{"site": siteID, "status": status}))
		return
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
	req, err := http.NewRequestWithContext(ctx, method, finalURL, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if hv, ok := obj["headers"].(map[string]any); ok {
		for k, v := range hv {
			lower := strings.ToLower(k)
			if lower == "cookie" || lower == "authorization" || lower == "x-api-key" || lower == "proxy-authorization" || lower == "host" {
				continue
			}
			if s, ok := v.(string); ok {
				req.Header.Set(k, s)
			}
		}
	}
	switch authType {
	case "cookie":
		req.Header.Set("Cookie", decrypt(cookie))
	case "apikey":
		req.Header.Set("x-api-key", decrypt(apiKey))
	case "credential":
		req.SetBasicAuth(username.String, decrypt(password))
	}
	if bodyVal, present := obj["body"]; present && bodyVal != nil {
		switch bv := bodyVal.(type) {
		case map[string]any:
			raw, _ := json.Marshal(bv)
			req.Body = io.NopCloser(bytes.NewReader(raw))
			req.ContentLength = int64(len(raw))
			if req.Header.Get("Content-Type") == "" {
				req.Header.Set("Content-Type", "application/json")
			}
		case string:
			req.Body = io.NopCloser(strings.NewReader(bv))
			req.ContentLength = int64(len(bv))
		}
	}
	timeout := 30.0
	if v, ok := obj["timeout_seconds"].(json.Number); ok {
		if f, err := v.Float64(); err == nil && f >= 1 && f <= 120 {
			timeout = f
		}
	}
	client := &http.Client{Timeout: time.Duration(timeout * float64(time.Second)), Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "timeout") {
			writeAppError(w, r, locale, &apperr.Error{Status: 503, Code: "SERVICE_UNAVAILABLE", MessageKey: "errors.sites.requestTimeout", Params: map[string]any{"seconds": timeout}})
		} else {
			writeAppError(w, r, locale, &apperr.Error{Status: 503, Code: "SERVICE_UNAVAILABLE", MessageKey: "errors.sites.connectionFailed", Params: map[string]any{"error": err.Error()}})
		}
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024+1))
	truncated := len(raw) > 512*1024
	if truncated {
		raw = raw[:512*1024]
	}
	ct := resp.Header.Get("content-type")
	lowered := strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	headers := map[string]string{}
	for k, vs := range resp.Header {
		lk := strings.ToLower(k)
		if lk == "set-cookie" || lk == "www-authenticate" || lk == "proxy-authenticate" {
			continue
		}
		if len(vs) > 0 {
			headers[k] = vs[0]
		}
	}
	var text *string
	var parsed any
	if !(strings.HasPrefix(lowered, "application/octet-stream") || strings.HasPrefix(lowered, "image/") || strings.HasPrefix(lowered, "application/x-bittorrent")) {
		s := string(raw)
		text = &s
		if strings.Contains(lowered, "json") && !truncated {
			var p any
			if err := json.Unmarshal(raw, &p); err == nil {
				parsed = p
			}
		}
	}
	writeOK(w, map[string]any{
		"status_code": resp.StatusCode, "headers": headers, "text": text,
		"json_body": parsed, "truncated": truncated,
	}, "success")
}

// siteVerifyBaseURL is a test seam for the site verification upstream.
var siteVerifyBaseURL = func(cfg sites.SiteConfig) string { return cfg.BaseURL }

// verifySiteAsync performs a best-effort real verification in the background.
func (a *App) verifySiteAsync(siteID string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cfg, ok := sites.Get(siteID)
		if !ok {
			return
		}
		var authType string
		var cookie, apiKey, username, password sql.NullString
		err := a.DB.SQL.QueryRowContext(ctx, "SELECT auth_type, cookie, api_key, username, password FROM site_credential WHERE site_id = ?", siteID).
			Scan(&authType, &cookie, &apiKey, &username, &password)
		if err != nil {
			return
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
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(siteVerifyBaseURL(cfg), "/")+"/", nil)
		status := "failed"
		lastError := "errors.siteDiagnostic.network"
		var profile *siteProfileView
		if err == nil {
			switch authType {
			case "cookie":
				req.Header.Set("Cookie", decrypt(cookie))
			case "apikey":
				req.Header.Set("x-api-key", decrypt(apiKey))
			case "credential":
				req.SetBasicAuth(username.String, decrypt(password))
			}
			req.Header.Set("User-Agent", "MovieClaw/1.0")
			client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}}
			resp, reqErr := client.Do(req)
			if reqErr == nil {
				defer resp.Body.Close()
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
				if resp.StatusCode >= 200 && resp.StatusCode < 400 {
					status = "active"
					lastError = ""
					profile = &siteProfileView{Username: username.String, UserClass: "", FetchedAt: settings.FormatAPITime(nowUTC())}
					if profile.Username == "" {
						profile.Username = siteID
					}
				} else if resp.StatusCode == 401 || resp.StatusCode == 403 {
					lastError = "errors.siteDiagnostic.forbidden"
				} else if resp.StatusCode == 429 {
					lastError = "errors.siteDiagnostic.rateLimited"
				} else if resp.StatusCode >= 500 {
					lastError = "errors.siteDiagnostic.unavailable"
				} else {
					lastError = "errors.siteDiagnostic.http"
				}
			}
		}
		now := settings.FormatDBTime(nowUTC())
		if status == "active" {
			_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE site_credential SET status='active', last_error=NULL, last_error_ref=NULL, last_verified_at=?, last_checked_at=?, updated_at=? WHERE site_id=?`, now, now, now, siteID)
			if profile != nil {
				_, _ = a.DB.SQL.ExecContext(ctx, `INSERT INTO site_user_profile (created_at, updated_at, site_id, user_id, username, user_class, uploaded_bytes, downloaded_bytes, ratio, bonus, seeding_count, leeching_count, fetched_at)
					VALUES (?, ?, ?, '', ?, '', 0, 0, NULL, NULL, 0, 0, ?)
					ON CONFLICT(site_id) DO UPDATE SET username=excluded.username, fetched_at=excluded.fetched_at, updated_at=excluded.updated_at`,
					now, now, siteID, profile.Username, now)
			}
		} else {
			_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE site_credential SET status='failed', last_error=?, last_checked_at=?, updated_at=? WHERE site_id=?", lastError, now, now, siteID)
		}
	}()
}
