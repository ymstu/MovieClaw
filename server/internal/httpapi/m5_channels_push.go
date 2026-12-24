package httpapi

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

var pushLegacyChannelEvents = map[string]string{
	"push_dispatch": "subscription.download_started",
	"push_imported": "subscription.fulfilled",
}

type channelPushConfigView struct {
	PushDispatch bool `json:"push_dispatch"`
	PushImported bool `json:"push_imported"`
}

func (a *App) registerChannelPushRoutes(r chi.Router) {
	r.Get("/api/v1/channels/im/push-config", a.handleChannelPushConfigGet)
	r.Put("/api/v1/channels/im/push-config", a.handleChannelPushConfigUpdate)
}

func (a *App) requireChannelPushAdmin(w http.ResponseWriter, r *http.Request, locale string) (*auth.Principal, bool) {
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return nil, false
	}
	if !requireAdminPrincipal(w, r, p) {
		return nil, false
	}
	return p, true
}

func (a *App) buildLegacyPushConfig(ctx context.Context) (channelPushConfigView, error) {
	pref, err := a.loadPushPreference(ctx, 0)
	if err != nil {
		return channelPushConfigView{}, err
	}
	effective := pushEffectiveEvents(pref.Events)
	return channelPushConfigView{
		PushDispatch: effective[pushLegacyChannelEvents["push_dispatch"]],
		PushImported: effective[pushLegacyChannelEvents["push_imported"]],
	}, nil
}

func (a *App) handleChannelPushConfigGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireChannelPushAdmin(w, r, locale); !ok {
		return
	}
	view, err := a.buildLegacyPushConfig(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleChannelPushConfigUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if _, ok := a.requireChannelPushAdmin(w, r, locale); !ok {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	changes := map[string]bool{}
	for _, key := range []string{"push_dispatch", "push_imported"} {
		raw, present := obj[key]
		if !present {
			details = append(details, detail("missing", []string{"body", key}, "Field required", obj))
			continue
		}
		b, ok := raw.(bool)
		if !ok {
			details = append(details, detail("bool_parsing", []string{"body", key}, "Input should be a valid boolean", raw))
			continue
		}
		changes[key] = b
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	pref, err := a.loadPushPreference(ctx, 0)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for legacyKey, eventKey := range pushLegacyChannelEvents {
		pref.Events[eventKey] = changes[legacyKey]
	}
	if err := a.savePushPreference(ctx, 0, pref); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.buildLegacyPushConfig(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "settings.appPush.saved", nil))
}
