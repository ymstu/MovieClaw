package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/storageprov"
)

type storageQRState struct {
	mu        sync.Mutex
	Provider  string
	AccountID int64
	Name      string
	CreatedAt time.Time
	SavedID   int64
	Created   bool
}

func (a *App) resolveStorageQRProvider(r *http.Request) (storageprov.Provider, storageprov.QRLoginProvider, string, *apperr.Error) {
	providerID := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "provider")))
	provider, ok := a.storageProviderRegistry().Get(providerID)
	if !ok {
		return nil, nil, providerID, apperr.BadRequest("errors.storage.providerUnsupported", map[string]any{"provider": providerID})
	}
	qr, ok := provider.(storageprov.QRLoginProvider)
	if !ok {
		return nil, nil, providerID, apperr.BadRequest("errors.storage.qrUnsupported", nil)
	}
	return provider, qr, providerID, nil
}

func (a *App) pruneStorageQRs(now time.Time) {
	a.storageQRMu.Lock()
	defer a.storageQRMu.Unlock()
	for id, state := range a.storageQRs {
		if now.Sub(state.CreatedAt) > 10*time.Minute {
			delete(a.storageQRs, id)
		}
	}
}

func (a *App) handleStorageQRLoginStart(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !a.requireStorageAdminLogin(w, r, locale) {
		return
	}
	_, qrProvider, providerID, perr := a.resolveStorageQRProvider(r)
	if perr != nil {
		writeAppError(w, r, locale, perr)
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var req struct {
		Name      string `json:"name"`
		AccountID int64  `json:"account_id"`
	}
	if trimmed := strings.TrimSpace(string(body)); trimmed != "" {
		if err := json.Unmarshal(body, &req); err != nil {
			writeAppError(w, r, locale, apperr.BadRequest("errors.storage.invalidRequest", nil))
			return
		}
	}
	var existing *storageAccountView
	if req.AccountID > 0 {
		existing, err = a.loadStorageAccount(ctx, req.AccountID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if existing == nil || existing.Provider != providerID {
			writeAppError(w, r, locale, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": req.AccountID}))
			return
		}
	}
	start, serr := qrProvider.StartQRLogin(ctx)
	if serr != nil {
		writeAppError(w, r, locale, storageProviderAppError(serr))
		return
	}
	a.pruneStorageQRs(time.Now())
	a.storageQRMu.Lock()
	if a.storageQRs == nil {
		a.storageQRs = map[string]*storageQRState{}
	}
	a.storageQRs[start.ID] = &storageQRState{
		Provider:  providerID,
		AccountID: req.AccountID,
		Name:      strings.TrimSpace(req.Name),
		CreatedAt: time.Now(),
	}
	a.storageQRMu.Unlock()
	writeOK(w, map[string]any{
		"login_id":   start.ID,
		"provider":   providerID,
		"status":     "waiting",
		"qr_image":   start.Image,
		"expires_in": start.ExpiresIn,
	}, "")
}

func (a *App) handleStorageQRLoginStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if !a.requireStorageAdminLogin(w, r, locale) {
		return
	}
	provider, qrProvider, providerID, perr := a.resolveStorageQRProvider(r)
	if perr != nil {
		writeAppError(w, r, locale, perr)
		return
	}
	loginID := strings.TrimSpace(chi.URLParam(r, "login_id"))
	a.storageQRMu.Lock()
	state, ok := a.storageQRs[loginID]
	a.storageQRMu.Unlock()
	if !ok || state.Provider != providerID {
		writeAppError(w, r, locale, apperr.NotFound("errors.storage.qrLoginNotFound", nil))
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	a.storageQRMu.Lock()
	current := a.storageQRs[loginID]
	a.storageQRMu.Unlock()
	if current != state {
		writeAppError(w, r, locale, apperr.NotFound("errors.storage.qrLoginNotFound", nil))
		return
	}

	if state.SavedID > 0 {
		view, err := a.loadStorageAccount(ctx, state.SavedID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if view == nil {
			writeAppError(w, r, locale, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": state.SavedID}))
			return
		}
		writeOK(w, map[string]any{
			"login_id": loginID,
			"provider": providerID,
			"status":   "confirmed",
			"message":  "",
			"account":  view,
			"created":  state.Created,
		}, "")
		return
	}

	poll, err := qrProvider.PollQRLogin(ctx, loginID)
	if err != nil {
		writeAppError(w, r, locale, storageProviderAppError(err))
		return
	}
	if poll.Status != "confirmed" {
		resp := map[string]any{
			"login_id": loginID,
			"provider": providerID,
			"status":   poll.Status,
			"message":  poll.Message,
			"account":  nil,
			"created":  false,
		}
		if poll.Status == "expired" || poll.Status == "failed" {
			qrProvider.CancelQRLogin(loginID)
			a.storageQRMu.Lock()
			delete(a.storageQRs, loginID)
			a.storageQRMu.Unlock()
		}
		writeOK(w, resp, "")
		return
	}

	var existing *storageAccountView
	if state.AccountID > 0 {
		existing, err = a.loadStorageAccount(ctx, state.AccountID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if existing == nil || existing.Provider != providerID {
			writeAppError(w, r, locale, apperr.NotFound("errors.storage.accountNotFound", map[string]any{"id": state.AccountID}))
			return
		}
	}
	view, created, err := a.saveStorageAccountFromQR(ctx, provider, providerID, existing, state.Name, poll.Credentials, r.UserAgent())
	if err != nil {
		qrProvider.CancelQRLogin(loginID)
		a.storageQRMu.Lock()
		delete(a.storageQRs, loginID)
		a.storageQRMu.Unlock()
		var ae *apperr.Error
		if errors.As(err, &ae) {
			writeAppError(w, r, locale, ae)
			return
		}
		var se *storageprov.Error
		if errors.As(err, &se) {
			writeAppError(w, r, locale, storageProviderAppError(err))
			return
		}
		writeAppError(w, r, locale, err)
		return
	}
	qrProvider.CancelQRLogin(loginID)
	state.SavedID = view.ID
	state.Created = created
	writeOK(w, map[string]any{
		"login_id": loginID,
		"provider": providerID,
		"status":   "confirmed",
		"message":  "",
		"account":  view,
		"created":  created,
	}, "")
}

func (a *App) handleStorageQRLoginCancel(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if !a.requireStorageAdminLogin(w, r, locale) {
		return
	}
	_, qrProvider, providerID, perr := a.resolveStorageQRProvider(r)
	if perr != nil {
		writeAppError(w, r, locale, perr)
		return
	}
	loginID := strings.TrimSpace(chi.URLParam(r, "login_id"))
	a.storageQRMu.Lock()
	state, ok := a.storageQRs[loginID]
	a.storageQRMu.Unlock()
	if !ok || state.Provider != providerID {
		writeOK(w, map[string]any{"cancelled": false}, "")
		return
	}
	state.mu.Lock()
	a.storageQRMu.Lock()
	cancelled := a.storageQRs[loginID] == state
	if cancelled {
		delete(a.storageQRs, loginID)
	}
	a.storageQRMu.Unlock()
	state.mu.Unlock()
	if cancelled {
		qrProvider.CancelQRLogin(loginID)
	}
	writeOK(w, map[string]any{"cancelled": cancelled}, "")
}

func (a *App) saveStorageAccountFromQR(
	ctx context.Context,
	provider storageprov.Provider,
	providerID string,
	existing *storageAccountView,
	name string,
	credentials map[string]string,
	userAgent string,
) (*storageAccountView, bool, error) {
	normalized, err := provider.Normalize(credentials)
	if err != nil {
		return nil, false, err
	}
	info, err := provider.Validate(ctx, normalized, userAgent)
	if err != nil {
		return nil, false, err
	}
	encrypted, err := a.encryptStorageCredentials(normalized)
	if err != nil {
		return nil, false, err
	}
	now := settings.FormatDBTime(time.Now().UTC())
	if existing != nil {
		finalName := strings.TrimSpace(name)
		if finalName == "" {
			finalName = existing.Name
		}
		if _, err := a.DB.SQL.ExecContext(ctx, `
UPDATE storage_account SET updated_at = ?, name = ?, credentials_encrypted = ?, user_id = ?, user_name = ?,
  status = 'ok', status_message = NULL, last_checked_at = ? WHERE id = ?`,
			now, finalName, encrypted, info.UserID, info.UserName, now, existing.ID); err != nil {
			return nil, false, err
		}
		view, err := a.loadStorageAccount(ctx, existing.ID)
		if err != nil {
			return nil, false, err
		}
		return view, false, nil
	}
	finalName := strings.TrimSpace(name)
	if finalName == "" {
		finalName = info.UserName
	}
	if finalName == "" {
		finalName = provider.Descriptor().Name
	}
	res, err := a.DB.SQL.ExecContext(ctx, `
INSERT INTO storage_account (created_at, updated_at, provider, name, credentials_encrypted, user_id, user_name, status, status_message, last_checked_at)
VALUES (?,?,?,?,?,?,?,'ok',NULL,?)`, now, now, providerID, finalName, encrypted, info.UserID, info.UserName, now)
	if err != nil {
		return nil, false, err
	}
	id, _ := res.LastInsertId()
	view, err := a.loadStorageAccount(ctx, id)
	if err != nil {
		return nil, false, err
	}
	return view, true, nil
}
