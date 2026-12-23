package httpapi

import (
	"context"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

type accountView struct {
	Username  string  `json:"username"`
	Nickname  string  `json:"nickname"`
	AvatarURL *string `json:"avatar_url"`
	Role      string  `json:"role"`
	Active    bool    `json:"active"`
}

func (a *App) registerAccountRoutes(r chi.Router) {
	r.Get("/api/v1/auth/accounts", a.handleAccountsList)
	r.Post("/api/v1/auth/accounts/switch", a.handleAccountsSwitch)
	r.Delete("/api/v1/auth/accounts/{username}", a.handleAccountsRemove)
}

func (a *App) savedAccounts(r *http.Request) ([]auth.SavedAccount, error) {
	return a.Auth.ResolveSavedAccounts(r.Context(),
		requestCookie(r, auth.AccountsCookieName),
		requestCookie(r, auth.SessionCookieName),
		clientAddress(r), r.UserAgent())
}

func findSavedAccount(accounts []auth.SavedAccount, username string) *auth.SavedAccount {
	wanted := strings.ToLower(strings.TrimSpace(username))
	for i := range accounts {
		if strings.ToLower(accounts[i].Principal.Name) == wanted {
			return &accounts[i]
		}
	}
	return nil
}

func (a *App) activateAccount(ctx context.Context, w http.ResponseWriter, accounts []auth.SavedAccount, target *auth.SavedAccount) (*sessionView, error) {
	if target == nil {
		appendDeleteCookie(w, auth.SessionCookieName)
		appendDeleteCookie(w, auth.AccountsCookieName)
		return nil, nil
	}
	a.setSessionCookie(w, target.Token, auth.SessionTTLRememberSeconds)
	ordered := []auth.SavedAccount{*target}
	for _, saved := range accounts {
		if saved.Token != target.Token {
			ordered = append(ordered, saved)
		}
	}
	if err := a.setAccountsCookie(ctx, w, ordered); err != nil {
		return nil, err
	}
	view, err := a.principalSessionView(ctx, target.Principal)
	if err != nil {
		return nil, err
	}
	return &view, nil
}

func (a *App) handleAccountsList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	accounts, err := a.savedAccounts(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views := make([]accountView, 0, len(accounts))
	for i, saved := range accounts {
		sv, err := a.principalSessionView(ctx, saved.Principal)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		avatar := sv.AvatarURL
		if avatar != nil {
			u := *avatar + "&account=" + sv.Username
			avatar = &u
		}
		views = append(views, accountView{
			Username: sv.Username, Nickname: sv.Nickname, AvatarURL: avatar,
			Role: sv.Role, Active: i == 0,
		})
	}
	writeOK(w, views, "success")
}

func (a *App) handleAccountsSwitch(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	raw, present := obj["username"]
	s, isStr := raw.(string)
	var details []map[string]any
	if !present {
		details = append(details, detail("missing", []string{"body", "username"}, "Field required", nil))
	} else if !isStr {
		details = append(details, detail("string_type", []string{"body", "username"}, "Input should be a valid string", raw))
	} else if n := utf8.RuneCountInString(s); n < 1 {
		details = append(details, detail("string_too_short", []string{"body", "username"}, "String should have at least 1 characters", s))
	} else if n > 32 {
		details = append(details, detail("string_too_long", []string{"body", "username"}, "String should have at most 32 characters", s))
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	accounts, err := a.savedAccounts(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	target := findSavedAccount(accounts, s)
	if target == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.auth.otherAccountExpired", nil))
		return
	}
	view, err := a.activateAccount(ctx, w, accounts, target)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, *view, i18n.T(locale, "auth.accounts.switched", map[string]any{"name": view.Nickname}))
}

func (a *App) handleAccountsRemove(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	username := chi.URLParam(r, "username")
	accounts, err := a.savedAccounts(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	target := findSavedAccount(accounts, username)
	if target == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.auth.accountNotInBrowser", nil))
		return
	}
	if err := a.Auth.RevokeToken(ctx, target.Token); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var remaining []auth.SavedAccount
	for _, saved := range accounts {
		if saved.Token != target.Token {
			remaining = append(remaining, saved)
		}
	}
	var next *auth.SavedAccount
	if len(remaining) > 0 {
		next = &remaining[0]
	}
	view, err := a.activateAccount(ctx, w, remaining, next)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if view == nil {
		writeOK(w, nil, i18n.T(locale, "auth.status.accountRemoved", nil))
		return
	}
	writeOK(w, *view, i18n.T(locale, "auth.status.accountRemoved", nil))
}
