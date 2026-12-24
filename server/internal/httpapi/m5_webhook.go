package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/events"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const webhookNamespace = "webhook"

func (a *App) registerWebhookRoutes(r chi.Router) {
	r.Get("/api/v1/webhook", a.handleWebhookShow)
	r.Put("/api/v1/webhook", a.handleWebhookSet)
	r.Get("/api/v1/webhook/endpoints/{endpoint_id}/deliveries", a.handleWebhookDeliveries)
	r.Post("/api/v1/webhook/endpoints/{endpoint_id}/rotate-secret", a.handleWebhookRotateSecret)
	r.Post("/api/v1/webhook/endpoints/{endpoint_id}/test", a.handleWebhookTest)
}

func (a *App) requireWebhookAdmin(w http.ResponseWriter, r *http.Request, locale string) (*auth.Principal, bool) {
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return nil, false
	}
	if !requireAdminPrincipal(w, r, p) {
		return nil, false
	}
	return p, true
}

// ---------------------------------------------------------------------------
// Settings model and secret helpers
// ---------------------------------------------------------------------------

type webhookEndpoint struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	URL         string            `json:"url"`
	Format      string            `json:"format"`
	Enabled     bool              `json:"enabled"`
	Events      []string          `json:"events"`
	Secret      string            `json:"secret"`
	Template    string            `json:"template"`
	Headers     map[string]string `json:"headers"`
	EgressScope string            `json:"egress_scope"`
}

type webhookSetting struct {
	Enabled   bool              `json:"enabled"`
	Endpoints []webhookEndpoint `json:"endpoints"`
}

func webhookGenerateSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "mcwh_" + hex.EncodeToString(buf), nil
}

func webhookMaskSecret(secret string) string {
	if secret == "" {
		return ""
	}
	visible := len("mcwh_") + 4
	if len(secret) <= visible {
		return secret + "****"
	}
	return secret[:visible] + "****"
}

func (a *App) loadWebhookSetting(ctx context.Context) (webhookSetting, error) {
	setting := webhookSetting{Endpoints: []webhookEndpoint{}}
	raw, ok, err := a.Store.GetRaw(ctx, webhookNamespace)
	if err != nil {
		return setting, err
	}
	if !ok || strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "null" {
		return setting, nil
	}
	if err := json.Unmarshal([]byte(raw), &setting); err != nil {
		return webhookSetting{}, err
	}
	if setting.Endpoints == nil {
		setting.Endpoints = []webhookEndpoint{}
	}
	for i := range setting.Endpoints {
		ep := &setting.Endpoints[i]
		if ep.Format == "" {
			ep.Format = "movieclaw"
		}
		if ep.EgressScope == "" {
			ep.EgressScope = "lan"
		}
		if ep.Events == nil {
			ep.Events = []string{}
		}
		if ep.Headers == nil {
			ep.Headers = map[string]string{}
		}
		if ep.Secret != "" && cryptox.IsEncrypted(ep.Secret) {
			if plain, err := a.Box.Decrypt(ep.Secret); err == nil {
				ep.Secret = plain
			}
		}
	}
	return setting, nil
}

func (a *App) saveWebhookSetting(ctx context.Context, setting webhookSetting) error {
	stored := setting
	stored.Endpoints = make([]webhookEndpoint, len(setting.Endpoints))
	for i, ep := range setting.Endpoints {
		cp := ep
		if cp.Events == nil {
			cp.Events = []string{}
		}
		if cp.Headers == nil {
			cp.Headers = map[string]string{}
		}
		if cp.Secret != "" && !cryptox.IsEncrypted(cp.Secret) {
			encrypted, err := a.Box.Encrypt(cp.Secret)
			if err != nil {
				return err
			}
			cp.Secret = encrypted
		}
		stored.Endpoints[i] = cp
	}
	raw, err := pyjson.Spaced(stored)
	if err != nil {
		return err
	}
	return a.Store.SetRaw(ctx, webhookNamespace, string(raw))
}

// ---------------------------------------------------------------------------
// Event catalog
// ---------------------------------------------------------------------------

type webhookEventSpec struct {
	Name          string
	Key           string
	GroupKey      string
	Version       string
	HighFrequency bool
}

var webhookEventSpecs = []webhookEventSpec{
	{"account.device.signed_in", "accountDeviceSignedIn", "account", "1.0", false},
	{"agent.run.finished", "agentRunFinished", "agent", "1.2", false},
	{"download.completed", "downloadCompleted", "download", "2.0", false},
	{"download.imported", "downloadImported", "download", "1.0", false},
	{"library.files.added", "libraryFilesAdded", "library", "2.0", false},
	{"library.file.local-released", "libraryFileLocalReleased", "library", "1.0", false},
	{"library.segments.updated", "librarySegmentsUpdated", "library", "1.0", false},
	{"library.item.favorited", "libraryItemFavorited", "favorites", "2.0", false},
	{"library.item.unfavorited", "libraryItemUnfavorited", "favorites", "1.0", false},
	{"library.item.viewed", "libraryItemViewed", "library", "2.0", true},
	{"library.ingest.completed", "libraryIngestCompleted", "library", "1.0", false},
	{"library.items.arrived", "libraryItemsArrived", "library", "1.0", false},
	{"library.item.deleted", "libraryItemDeleted", "library", "2.0", false},
	{"library.file.deleted", "libraryFileDeleted", "library", "2.0", false},
	{"library.file.trashed", "libraryFileTrashed", "trash", "2.0", false},
	{"library.file.restored", "libraryFileRestored", "trash", "2.0", false},
	{"library.file.purged", "libraryFilePurged", "trash", "2.0", false},
	{"library.item.moved", "libraryItemMoved", "library", "1.0", false},
	{"playback.started", "playbackStarted", "playback", "2.0", false},
	{"playback.stopped", "playbackStopped", "playback", "1.1", false},
	{"playback.completed", "playbackCompleted", "playback", "1.1", false},
	{"playback.progress", "playbackProgress", "playback", "1.0", true},
	{"playback.marked_played", "playbackMarkedPlayed", "playback", "1.0", false},
	{"playback.marked_unplayed", "playbackMarkedUnplayed", "playback", "1.0", false},
	{"subscription.created", "subscriptionCreated", "subscription", "2.0", false},
	{"subscription.deleted", "subscriptionDeleted", "subscription", "2.0", false},
	{"subscription.status_changed", "subscriptionStatusChanged", "subscription", "1.0", false},
	{"subscription.download_started", "subscriptionDownloadStarted", "subscription", "1.0", false},
	{"subscription.fulfilled", "subscriptionFulfilled", "subscription", "2.0", false},
	{"subscription.upgraded", "subscriptionUpgraded", "subscription", "1.0", false},
	{"subscription.identity_skipped", "subscriptionIdentitySkipped", "subscription", "1.0", false},
	{"subscription.awaiting_subtitles", "subscriptionAwaitingSubtitles", "subscription", "1.1", false},
	{"subscription.download_stuck", "subscriptionDownloadStuck", "subscription", "1.0", false},
	{"subscription.more_episodes", "subscriptionMoreEpisodes", "subscription", "1.0", false},
	{"system.alert.raised", "systemAlertRaised", "system", "1.1", false},
	{"system.alert.resolved", "systemAlertResolved", "system", "1.1", false},
	{"system.update.available", "systemUpdateAvailable", "system", "1.0", false},
	{"system.tip.suggested", "systemTipSuggested", "system", "1.0", false},
}

var webhookJellyfinTypes = map[string]string{
	"playback.started":         "PlaybackStart",
	"playback.stopped":         "PlaybackStop",
	"playback.progress":        "PlaybackProgress",
	"playback.marked_played":   "UserDataSaved",
	"playback.marked_unplayed": "UserDataSaved",
	"library.item.favorited":   "UserDataSaved",
	"library.item.unfavorited": "UserDataSaved",
}

var webhookLegacyNames = map[string]string{
	"item.favorited":   "library.item.favorited",
	"item.unfavorited": "library.item.unfavorited",
}

func webhookEventByName(name string) (webhookEventSpec, bool) {
	for _, spec := range webhookEventSpecs {
		if spec.Name == name {
			return spec, true
		}
	}
	return webhookEventSpec{}, false
}

func webhookNormalizeEvents(names []string) []string {
	out := make([]string, 0, len(names))
	seen := map[string]bool{}
	for _, name := range names {
		if mapped, ok := webhookLegacyNames[name]; ok {
			name = mapped
		}
		if seen[name] {
			continue
		}
		if _, ok := webhookEventByName(name); !ok {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

type webhookCatalogEntry struct {
	Event             string `json:"event"`
	Group             string `json:"group"`
	Label             string `json:"label"`
	JellyfinSupported bool   `json:"jellyfin_supported"`
	DefaultOn         bool   `json:"default_on"`
}

func webhookCatalogView(locale string) []webhookCatalogEntry {
	out := make([]webhookCatalogEntry, 0, len(webhookEventSpecs))
	for _, spec := range webhookEventSpecs {
		_, jellyfin := webhookJellyfinTypes[spec.Name]
		out = append(out, webhookCatalogEntry{
			Event:             spec.Name,
			Group:             i18n.T(locale, "settings.webhook.groups."+spec.GroupKey, nil),
			Label:             i18n.T(locale, "settings.webhook.events."+spec.Key, nil),
			JellyfinSupported: jellyfin,
			DefaultOn:         !spec.HighFrequency,
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// Views
// ---------------------------------------------------------------------------

type webhookDeliveryView struct {
	EventID    string `json:"event_id"`
	Event      string `json:"event"`
	OK         bool   `json:"ok"`
	StatusCode *int   `json:"status_code"`
	DurationMs int    `json:"duration_ms"`
	Attempts   int    `json:"attempts"`
	Error      string `json:"error"`
	At         string `json:"at"`
}

type webhookEndpointView struct {
	ID           string               `json:"id"`
	Name         string               `json:"name"`
	URL          string               `json:"url"`
	Format       string               `json:"format"`
	Enabled      bool                 `json:"enabled"`
	Events       []string             `json:"events"`
	Template     string               `json:"template"`
	Headers      map[string]string    `json:"headers"`
	EgressScope  string               `json:"egress_scope"`
	SecretMasked string               `json:"secret_masked"`
	Secret       *string              `json:"secret"`
	LastDelivery *webhookDeliveryView `json:"last_delivery"`
}

type webhookConfigView struct {
	Enabled   bool                  `json:"enabled"`
	Endpoints []webhookEndpointView `json:"endpoints"`
	Catalog   []webhookCatalogEntry `json:"catalog"`
}

func (a *App) webhookEndpointView(ep webhookEndpoint, reveal *string, locale string) webhookEndpointView {
	events := webhookNormalizeEvents(ep.Events)
	headers := ep.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	view := webhookEndpointView{
		ID:           ep.ID,
		Name:         ep.Name,
		URL:          ep.URL,
		Format:       ep.Format,
		Enabled:      ep.Enabled,
		Events:       events,
		Template:     ep.Template,
		Headers:      headers,
		EgressScope:  ep.EgressScope,
		SecretMasked: webhookMaskSecret(ep.Secret),
		Secret:       reveal,
	}
	records := a.webhookDeliveries.recent(ep.ID)
	if len(records) > 0 {
		v := a.webhookDeliveryView(records[0], locale)
		view.LastDelivery = &v
	}
	return view
}

func (a *App) webhookConfigView(setting webhookSetting, reveal map[string]string, locale string) webhookConfigView {
	endpoints := make([]webhookEndpointView, 0, len(setting.Endpoints))
	for _, ep := range setting.Endpoints {
		var revealed *string
		if secret, ok := reveal[ep.ID]; ok {
			revealed = &secret
		}
		endpoints = append(endpoints, a.webhookEndpointView(ep, revealed, locale))
	}
	return webhookConfigView{
		Enabled:   setting.Enabled,
		Endpoints: endpoints,
		Catalog:   webhookCatalogView(locale),
	}
}

func (a *App) webhookDeliveryView(rec webhookDeliveryRecord, locale string) webhookDeliveryView {
	return webhookDeliveryView{
		EventID:    rec.EventID,
		Event:      rec.Event,
		OK:         rec.ok(),
		StatusCode: rec.StatusCode,
		DurationMs: rec.DurationMs,
		Attempts:   rec.Attempts,
		Error:      rec.errorText(locale),
		At:         settings.FormatAPITime(rec.At),
	}
}

// ---------------------------------------------------------------------------
// Payload parsing (Pydantic-compatible defaults and validation errors)
// ---------------------------------------------------------------------------

type webhookEndpointPayload struct {
	ID          string
	Name        string
	URL         string
	Format      string
	Enabled     bool
	Events      []string
	Template    string
	Headers     map[string]string
	EgressScope string
}

type webhookConfigPayload struct {
	Enabled   bool
	Endpoints []webhookEndpointPayload
}

func webhookParseStringField(obj map[string]any, key string, def string, loc []string, details *[]map[string]any) string {
	raw, present := obj[key]
	if !present {
		return def
	}
	s, ok := raw.(string)
	if !ok {
		*details = append(*details, detail("string_type", append(loc, key), "Input should be a valid string", raw))
		return def
	}
	return s
}

func webhookParseBoolField(obj map[string]any, key string, def bool, loc []string, details *[]map[string]any) bool {
	raw, present := obj[key]
	if !present {
		return def
	}
	b, ok := raw.(bool)
	if !ok {
		*details = append(*details, detail("bool_type", append(loc, key), "Input should be a valid boolean", raw))
		return def
	}
	return b
}

func webhookParseEnumField(obj map[string]any, key string, def string, allowed []string, loc []string, details *[]map[string]any) string {
	raw, present := obj[key]
	if !present {
		return def
	}
	s, ok := raw.(string)
	if !ok {
		*details = append(*details, detail("string_type", append(loc, key), "Input should be a valid string", raw))
		return def
	}
	for _, item := range allowed {
		if s == item {
			return s
		}
	}
	*details = append(*details, detail("literal_error", append(loc, key), "Input should be '"+strings.Join(allowed, "' or '")+"'", raw))
	return def
}

func webhookParseStringList(obj map[string]any, key string, loc []string, details *[]map[string]any) []string {
	raw, present := obj[key]
	if !present {
		return []string{}
	}
	arr, ok := raw.([]any)
	if !ok {
		*details = append(*details, detail("list_type", append(loc, key), "Input should be a valid list", raw))
		return []string{}
	}
	out := make([]string, 0, len(arr))
	for i, item := range arr {
		s, ok := item.(string)
		if !ok {
			*details = append(*details, detail("string_type", append(loc, key, itoa(i)), "Input should be a valid string", item))
			continue
		}
		out = append(out, s)
	}
	return out
}

func webhookParseStringMap(obj map[string]any, key string, loc []string, details *[]map[string]any) map[string]string {
	raw, present := obj[key]
	if !present {
		return map[string]string{}
	}
	m, ok := raw.(map[string]any)
	if !ok {
		*details = append(*details, detail("dict_type", append(loc, key), "Input should be a valid dictionary", raw))
		return map[string]string{}
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		s, ok := v.(string)
		if !ok {
			*details = append(*details, detail("string_type", append(loc, key, k), "Input should be a valid string", v))
			continue
		}
		out[k] = s
	}
	return out
}

func webhookParseConfigPayload(obj map[string]any) (webhookConfigPayload, []map[string]any) {
	var details []map[string]any
	payload := webhookConfigPayload{
		Enabled:   webhookParseBoolField(obj, "enabled", false, []string{"body"}, &details),
		Endpoints: []webhookEndpointPayload{},
	}
	rawEndpoints, present := obj["endpoints"]
	if !present {
		return payload, details
	}
	arr, ok := rawEndpoints.([]any)
	if !ok {
		details = append(details, detail("list_type", []string{"body", "endpoints"}, "Input should be a valid list", rawEndpoints))
		return payload, details
	}
	for i, raw := range arr {
		loc := []string{"body", "endpoints", itoa(i)}
		item, ok := raw.(map[string]any)
		if !ok {
			details = append(details, detail("dict_type", loc, "Input should be a valid dictionary", raw))
			continue
		}
		ep := webhookEndpointPayload{
			ID:          webhookParseStringField(item, "id", "", loc, &details),
			Name:        webhookParseStringField(item, "name", "", loc, &details),
			URL:         webhookParseStringField(item, "url", "", loc, &details),
			Format:      webhookParseEnumField(item, "format", "movieclaw", []string{"movieclaw", "jellyfin"}, loc, &details),
			Enabled:     webhookParseBoolField(item, "enabled", true, loc, &details),
			Events:      webhookParseStringList(item, "events", loc, &details),
			Template:    webhookParseStringField(item, "template", "", loc, &details),
			Headers:     webhookParseStringMap(item, "headers", loc, &details),
			EgressScope: webhookParseEnumField(item, "egress_scope", "lan", []string{"lan", "wan"}, loc, &details),
		}
		payload.Endpoints = append(payload.Endpoints, ep)
	}
	return payload, details
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

func (a *App) handleWebhookShow(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWebhookAdmin(w, r, locale); !ok {
		return
	}
	setting, err := a.loadWebhookSetting(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, a.webhookConfigView(setting, nil, locale), "success")
}

func (a *App) handleWebhookSet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWebhookAdmin(w, r, locale); !ok {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	payload, details := webhookParseConfigPayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	view, err := a.saveWebhookConfig(r.Context(), payload, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) saveWebhookConfig(ctx context.Context, payload webhookConfigPayload, locale string) (webhookConfigView, error) {
	current, err := a.loadWebhookSetting(ctx)
	if err != nil {
		return webhookConfigView{}, err
	}
	existing := map[string]webhookEndpoint{}
	for _, ep := range current.Endpoints {
		existing[ep.ID] = ep
	}
	endpoints := make([]webhookEndpoint, 0, len(payload.Endpoints))
	reveal := map[string]string{}
	for _, item := range payload.Endpoints {
		mapped := make([]string, len(item.Events))
		for i, name := range item.Events {
			if legacy, ok := webhookLegacyNames[name]; ok {
				name = legacy
			}
			mapped[i] = name
		}
		unknown := []any{}
		for _, name := range mapped {
			if _, ok := webhookEventByName(name); !ok {
				unknown = append(unknown, name)
			}
		}
		if len(unknown) > 0 {
			return webhookConfigView{}, apperr.BadRequest("errors.webhook.eventsUnknown", map[string]any{
				"events": map[string]any{"message_list": unknown, "separator_key": "common.list.separator"},
			})
		}
		if item.Format == "jellyfin" {
			unmappable := []any{}
			for _, name := range mapped {
				if _, ok := webhookJellyfinTypes[name]; !ok {
					unmappable = append(unmappable, name)
				}
			}
			if len(unmappable) > 0 {
				return webhookConfigView{}, apperr.BadRequest("errors.webhook.jellyfinEventsUnsupported", map[string]any{
					"events": map[string]any{"message_list": unmappable, "separator_key": "common.list.separator"},
				})
			}
		}
		endpointID := ""
		secret := ""
		if item.ID != "" {
			if prior, ok := existing[item.ID]; ok {
				secret = prior.Secret
				endpointID = item.ID
			}
		}
		if endpointID == "" {
			endpointID = events.NewID()
		}
		if item.Format == "movieclaw" && secret == "" {
			generated, err := webhookGenerateSecret()
			if err != nil {
				return webhookConfigView{}, err
			}
			secret = generated
			reveal[endpointID] = secret
		}
		headers := item.Headers
		if headers == nil {
			headers = map[string]string{}
		}
		endpoints = append(endpoints, webhookEndpoint{
			ID:          endpointID,
			Name:        item.Name,
			URL:         item.URL,
			Format:      item.Format,
			Enabled:     item.Enabled,
			Events:      mapped,
			Secret:      secret,
			Template:    item.Template,
			Headers:     headers,
			EgressScope: item.EgressScope,
		})
	}
	setting := webhookSetting{Enabled: payload.Enabled, Endpoints: endpoints}
	if err := a.saveWebhookSetting(ctx, setting); err != nil {
		return webhookConfigView{}, err
	}
	return a.webhookConfigView(setting, reveal, locale), nil
}

func (a *App) findWebhookEndpoint(ctx context.Context, endpointID string) (webhookSetting, *webhookEndpoint, error) {
	setting, err := a.loadWebhookSetting(ctx)
	if err != nil {
		return setting, nil, err
	}
	for i := range setting.Endpoints {
		if setting.Endpoints[i].ID == endpointID {
			return setting, &setting.Endpoints[i], nil
		}
	}
	return setting, nil, apperr.NotFound("errors.webhook.endpointMissing", map[string]any{"id": endpointID})
}

func (a *App) handleWebhookRotateSecret(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWebhookAdmin(w, r, locale); !ok {
		return
	}
	endpointID := chi.URLParam(r, "endpoint_id")
	setting, endpoint, err := a.findWebhookEndpoint(r.Context(), endpointID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if endpoint.Format != "movieclaw" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.webhook.signatureUnavailable", nil))
		return
	}
	secret, err := webhookGenerateSecret()
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	endpoint.Secret = secret
	if err := a.saveWebhookSetting(r.Context(), setting); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, a.webhookEndpointView(*endpoint, &secret, locale), "success")
}

func (a *App) handleWebhookTest(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWebhookAdmin(w, r, locale); !ok {
		return
	}
	endpointID := chi.URLParam(r, "endpoint_id")
	_, endpoint, err := a.findWebhookEndpoint(r.Context(), endpointID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	record := a.webhookDeliverTest(r.Context(), *endpoint, locale)
	writeOK(w, a.webhookDeliveryView(record, locale), "success")
}

func (a *App) handleWebhookDeliveries(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireWebhookAdmin(w, r, locale); !ok {
		return
	}
	endpointID := chi.URLParam(r, "endpoint_id")
	if _, _, err := a.findWebhookEndpoint(r.Context(), endpointID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	records := a.webhookDeliveries.recent(endpointID)
	views := make([]webhookDeliveryView, 0, len(records))
	for _, rec := range records {
		views = append(views, a.webhookDeliveryView(rec, locale))
	}
	writeOK(w, views, "success")
}
