package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/pan115"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/storageprov"
)

type storageAccountView struct {
	ID                int64   `json:"id"`
	Provider          string  `json:"provider"`
	ProviderName      string  `json:"provider_name"`
	Name              string  `json:"name"`
	UserID            string  `json:"user_id"`
	UserName          string  `json:"user_name"`
	Status            string  `json:"status"`
	StatusMessage     *string `json:"status_message"`
	LastCheckedAt     *string `json:"last_checked_at"`
	CloudTransferPath string  `json:"cloud_transfer_path"`
	CloudOrganizePath string  `json:"cloud_organize_path"`
	CreatedAt         string  `json:"created_at"`
	UpdatedAt         string  `json:"updated_at"`
}

func (a *App) registerStorageAccountRoutes(r chi.Router) {
	r.Get("/api/v1/storage/providers", a.handleStorageProvidersList)
	r.Get("/api/v1/storage/accounts", a.handleStorageAccountsList)
	r.Post("/api/v1/storage/accounts", a.handleStorageAccountCreate)
	r.Put("/api/v1/storage/accounts/{account_id}", a.handleStorageAccountUpdate)
	r.Delete("/api/v1/storage/accounts/{account_id}", a.handleStorageAccountDelete)
	r.Post("/api/v1/storage/accounts/{account_id}/check", a.handleStorageAccountCheck)
	r.Post("/api/v1/storage/providers/{provider}/qr-logins", a.handleStorageQRLoginStart)
	r.Get("/api/v1/storage/providers/{provider}/qr-logins/{login_id}", a.handleStorageQRLoginStatus)
	r.Delete("/api/v1/storage/providers/{provider}/qr-logins/{login_id}", a.handleStorageQRLoginCancel)
}

func (a *App) requireStorageAdminLogin(w http.ResponseWriter, r *http.Request, locale string) bool {
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return false
	}
	return requireAdminPrincipal(w, r, p)
}

func pan115AppError(err error) *apperr.Error {
	var pe *pan115.Error
	if errors.As(err, &pe) {
		switch pe.Kind {
		case pan115.KindAuth, pan115.KindParse:
			return apperr.BadRequest("errors.storage.cookieInvalid", map[string]any{"reason": pe.Message})
		case pan115.KindRiskControl:
			return apperr.New(http.StatusTooManyRequests, "RISK_CONTROL", "errors.storage.riskControl", map[string]any{"reason": pe.Message})
		case pan115.KindShareInvalid:
			return apperr.New(http.StatusBadRequest, "SHARE_INVALID", "errors.storage.shareInvalid", map[string]any{"reason": pe.Message})
		default:
			return apperr.New(http.StatusBadGateway, "PAN115_UPSTREAM_ERROR", "errors.storage.upstream", map[string]any{"reason": pe.Message})
		}
	}
	return apperr.New(http.StatusBadGateway, "PAN115_UPSTREAM_ERROR", "errors.storage.upstream", map[string]any{"reason": err.Error()})
}

const storageAccountColumns = `id, provider, name, COALESCE(user_id, ''), COALESCE(user_name, ''),
	status, status_message, last_checked_at, COALESCE(cloud_transfer_path, ''), COALESCE(cloud_organize_path, ''), created_at, updated_at`

func scanStorageAccount(scanner interface{ Scan(...any) error }) (*storageAccountView, error) {
	var v storageAccountView
	var msg, checked sql.NullString
	if err := scanner.Scan(&v.ID, &v.Provider, &v.Name, &v.UserID, &v.UserName,
		&v.Status, &msg, &checked, &v.CloudTransferPath, &v.CloudOrganizePath, &v.CreatedAt, &v.UpdatedAt); err != nil {
		return nil, err
	}
	if msg.Valid {
		m := msg.String
		v.StatusMessage = &m
	}
	if checked.Valid && strings.TrimSpace(checked.String) != "" {
		c := formatAPIRaw(checked.String)
		v.LastCheckedAt = &c
	}
	if v.Provider == "quark" {
		v.CloudTransferPath = library.CloudTransferPath(v.CloudTransferPath)
		v.CloudOrganizePath = library.CloudOrganizePath(v.CloudOrganizePath)
	}
	v.CreatedAt = formatAPIRaw(v.CreatedAt)
	v.UpdatedAt = formatAPIRaw(v.UpdatedAt)
	return &v, nil
}

func (a *App) fillStorageProviderName(v *storageAccountView) {
	if p, ok := a.storageProviderRegistry().Get(v.Provider); ok {
		v.ProviderName = p.Descriptor().Name
		return
	}
	v.ProviderName = v.Provider
}

func (a *App) loadStorageAccount(ctx context.Context, id int64) (*storageAccountView, error) {
	v, err := scanStorageAccount(a.DB.SQL.QueryRowContext(ctx, `SELECT `+storageAccountColumns+` FROM storage_account WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.fillStorageProviderName(v)
	return v, nil
}

func (a *App) encryptStorageCredentials(credentials map[string]string) (string, error) {
	raw, err := json.Marshal(credentials)
	if err != nil {
		return "", err
	}
	return a.Box.Encrypt(string(raw))
}

func (a *App) decryptStorageCredentials(ctx context.Context, id int64) (string, map[string]string, error) {
	var provider, encrypted string
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT provider, credentials_encrypted FROM storage_account WHERE id = ?`, id).Scan(&provider, &encrypted)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": id})
	}
	if err != nil {
		return "", nil, err
	}
	plain, err := a.Box.Decrypt(encrypted)
	if err != nil {
		return provider, nil, err
	}
	var credentials map[string]string
	if json.Unmarshal([]byte(plain), &credentials) == nil && len(credentials) > 0 {
		return provider, credentials, nil
	}
	// Older rows encrypted the raw 115 Cookie string directly.
	return provider, map[string]string{"cookie": plain}, nil
}

func (a *App) decryptStorageCookie(ctx context.Context, id int64) (string, error) {
	_, credentials, err := a.decryptStorageCredentials(ctx, id)
	if err != nil {
		return "", err
	}
	cookie := strings.TrimSpace(credentials["cookie"])
	if cookie == "" {
		return "", apperr.BadRequest("errors.storage.credentialInvalid", map[string]any{"reason": "missing cookie"})
	}
	return cookie, nil
}

func (a *App) handleStorageProvidersList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if !a.requireStorageAdminLogin(w, r, locale) {
		return
	}
	writeOK(w, map[string]any{"items": a.storageProviderRegistry().List()}, "")
}

func (a *App) handleStorageAccountsList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if !a.requireStorageAdminLogin(w, r, locale) {
		return
	}
	rows, err := a.DB.SQL.QueryContext(r.Context(), `SELECT `+storageAccountColumns+` FROM storage_account ORDER BY id`)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = rows.Close() }()
	items := []storageAccountView{}
	for rows.Next() {
		v, err := scanStorageAccount(rows)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		a.fillStorageProviderName(v)
		items = append(items, *v)
	}
	if err := rows.Err(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"items": items}, "")
}

func (a *App) handleStorageAccountCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !a.requireStorageAdminLogin(w, r, locale) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var req struct {
		Provider          string            `json:"provider"`
		Name              string            `json:"name"`
		Credentials       map[string]string `json:"credentials"`
		Cookie            string            `json:"cookie"`
		CloudTransferPath string            `json:"cloud_transfer_path"`
		CloudOrganizePath string            `json:"cloud_organize_path"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.storage.invalidRequest", nil))
		return
	}
	req.Provider = strings.ToLower(strings.TrimSpace(req.Provider))
	if req.Provider == "" {
		req.Provider = "115"
	}
	provider, ok := a.storageProviderRegistry().Get(req.Provider)
	if !ok {
		writeAppError(w, r, locale, apperr.BadRequest("errors.storage.providerUnsupported", map[string]any{"provider": req.Provider}))
		return
	}
	credentials := req.Credentials
	if credentials == nil {
		credentials = map[string]string{}
	}
	if strings.TrimSpace(req.Cookie) != "" {
		if _, exists := credentials["cookie"]; !exists {
			credentials["cookie"] = req.Cookie
		}
	}
	normalized, nerr := provider.Normalize(credentials)
	if nerr != nil {
		writeAppError(w, r, locale, storageProviderAppError(nerr))
		return
	}
	info, verr := provider.Validate(ctx, normalized, r.UserAgent())
	if verr != nil {
		writeAppError(w, r, locale, storageProviderAppError(verr))
		return
	}
	encrypted, err := a.encryptStorageCredentials(normalized)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = info.UserName
	}
	if name == "" {
		name = provider.Descriptor().Name
	}
	cloudTransferPath := ""
	cloudOrganizePath := ""
	if req.Provider == "quark" {
		cloudTransferPath = library.CloudTransferPath(req.CloudTransferPath)
		cloudOrganizePath = library.CloudOrganizePath(req.CloudOrganizePath)
	}
	now := settings.FormatDBTime(time.Now().UTC())
	res, err := a.DB.SQL.ExecContext(ctx, `
INSERT INTO storage_account (created_at, updated_at, provider, name, credentials_encrypted, user_id, user_name, status, status_message, last_checked_at, cloud_transfer_path, cloud_organize_path)
VALUES (?,?,?,?,?,?,?,'ok',NULL,?,?,?)`, now, now, req.Provider, name, encrypted, info.UserID, info.UserName, now, cloudTransferPath, cloudOrganizePath)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	id, _ := res.LastInsertId()
	view, err := a.loadStorageAccount(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, view, "")
}

func (a *App) handleStorageAccountUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !a.requireStorageAdminLogin(w, r, locale) {
		return
	}
	id, ok := int64Param(chi.URLParam(r, "account_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": 0}))
		return
	}
	existing, err := a.loadStorageAccount(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if existing == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": id}))
		return
	}
	provider, ok := a.storageProviderRegistry().Get(existing.Provider)
	if !ok {
		writeAppError(w, r, locale, apperr.BadRequest("errors.storage.providerUnsupported", map[string]any{"provider": existing.Provider}))
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var req struct {
		Name              *string           `json:"name"`
		Credentials       map[string]string `json:"credentials"`
		Cookie            *string           `json:"cookie"`
		CloudTransferPath *string           `json:"cloud_transfer_path"`
		CloudOrganizePath *string           `json:"cloud_organize_path"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.storage.invalidRequest", nil))
		return
	}
	now := settings.FormatDBTime(time.Now().UTC())
	name := existing.Name
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		name = strings.TrimSpace(*req.Name)
	}
	cloudTransferPath := ""
	cloudOrganizePath := ""
	if existing.Provider == "quark" {
		cloudTransferPath = existing.CloudTransferPath
		cloudOrganizePath = existing.CloudOrganizePath
		if req.CloudTransferPath != nil {
			cloudTransferPath = library.CloudTransferPath(*req.CloudTransferPath)
		}
		if req.CloudOrganizePath != nil {
			cloudOrganizePath = library.CloudOrganizePath(*req.CloudOrganizePath)
		}
	}
	credentials := req.Credentials
	if credentials == nil {
		credentials = map[string]string{}
	}
	if req.Cookie != nil && strings.TrimSpace(*req.Cookie) != "" {
		if _, exists := credentials["cookie"]; !exists {
			credentials["cookie"] = *req.Cookie
		}
	}
	if len(credentials) > 0 {
		normalized, nerr := provider.Normalize(credentials)
		if nerr != nil {
			writeAppError(w, r, locale, storageProviderAppError(nerr))
			return
		}
		info, verr := provider.Validate(ctx, normalized, r.UserAgent())
		if verr != nil {
			writeAppError(w, r, locale, storageProviderAppError(verr))
			return
		}
		encrypted, err := a.encryptStorageCredentials(normalized)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		_, err = a.DB.SQL.ExecContext(ctx, `
UPDATE storage_account SET updated_at = ?, name = ?, credentials_encrypted = ?, user_id = ?, user_name = ?,
  status = 'ok', status_message = NULL, last_checked_at = ?, cloud_transfer_path = ?, cloud_organize_path = ? WHERE id = ?`,
			now, name, encrypted, info.UserID, info.UserName, now, cloudTransferPath, cloudOrganizePath, id)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	} else {
		if _, err := a.DB.SQL.ExecContext(ctx, `UPDATE storage_account SET updated_at = ?, name = ?, cloud_transfer_path = ?, cloud_organize_path = ? WHERE id = ?`, now, name, cloudTransferPath, cloudOrganizePath, id); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	view, err := a.loadStorageAccount(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "")
}

func (a *App) handleStorageAccountDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !a.requireStorageAdminLogin(w, r, locale) {
		return
	}
	id, ok := int64Param(chi.URLParam(r, "account_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": 0}))
		return
	}
	res, err := a.DB.SQL.ExecContext(ctx, `DELETE FROM storage_account WHERE id = ?`, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": id}))
		return
	}
	writeOK(w, map[string]any{}, "")
}

func (a *App) handleStorageAccountCheck(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !a.requireStorageAdminLogin(w, r, locale) {
		return
	}
	id, ok := int64Param(chi.URLParam(r, "account_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": 0}))
		return
	}
	existing, err := a.loadStorageAccount(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if existing == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": id}))
		return
	}
	provider, ok := a.storageProviderRegistry().Get(existing.Provider)
	if !ok {
		writeAppError(w, r, locale, apperr.BadRequest("errors.storage.providerUnsupported", map[string]any{"provider": existing.Provider}))
		return
	}
	_, credentials, err := a.decryptStorageCredentials(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	now := settings.FormatDBTime(time.Now().UTC())
	info, verr := provider.Validate(ctx, credentials, r.UserAgent())
	if verr != nil {
		status, msg := "error", verr.Error()
		var se *storageprov.Error
		if errors.As(verr, &se) && se.Kind == storageprov.KindInvalidCredentials {
			status = "expired"
		}
		_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE storage_account SET status = ?, status_message = ?, last_checked_at = ?, updated_at = ? WHERE id = ?`,
			status, msg, now, now, id)
		writeAppError(w, r, locale, storageProviderAppError(verr))
		return
	}
	_, err = a.DB.SQL.ExecContext(ctx, `
UPDATE storage_account SET status = 'ok', status_message = NULL, user_id = ?, user_name = ?, last_checked_at = ?, updated_at = ? WHERE id = ?`,
		info.UserID, info.UserName, now, now, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.loadStorageAccount(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "")
}
