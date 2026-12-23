package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

var (
	pushStreamHeartbeat     = 25 * time.Second
	pushStreamMaxDuration   = time.Hour
	pushStreamPoll          = 5 * time.Second
	pushStreamProgressEvery = 30 * time.Second
	pushTestInterval        = 10 * time.Second
)

var (
	pushTestMu      sync.Mutex
	pushTestLastHit = map[int64]time.Time{}
)

func pushResetTestThrottle() {
	pushTestMu.Lock()
	defer pushTestMu.Unlock()
	pushTestLastHit = map[int64]time.Time{}
}

func (a *App) registerPushMeRoutes(r chi.Router) {
	r.Get("/api/v1/push/me", a.handlePushMeGet)
	r.Put("/api/v1/push/me/preferences", a.handlePushPreferencesPut)
	r.Put("/api/v1/push/me/muted-items/{item_id}", a.handlePushMuteItem)
	r.Delete("/api/v1/push/me/muted-items/{item_id}", a.handlePushUnmuteItem)
	r.Post("/api/v1/push/me/test", a.handlePushTest)
	r.Put("/api/v1/push/me/registration", a.handlePushRegistrationPut)
	r.Delete("/api/v1/push/me/registration", a.handlePushRegistrationDelete)
	r.Get("/api/v1/push/me/stream", a.handlePushStream)
	r.Post("/api/v1/push/me/ack", a.handlePushAck)
}

// ---------------------------------------------------------------------------
// Views
// ---------------------------------------------------------------------------

type pushEventView struct {
	Key         string `json:"key"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Group       string `json:"group"`
	GroupID     string `json:"group_id"`
	Enabled     bool   `json:"enabled"`
	Default     bool   `json:"default"`
}

type pushAttentionView struct {
	DeviceID   string `json:"device_id"`
	DeviceName string `json:"device_name"`
	Status     string `json:"status"`
	StatusText string `json:"status_text"`
}

type pushLibraryView struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type pushMutedItemView struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	Year  *int64 `json:"year"`
	Kind  string `json:"kind"`
}

type myPushView struct {
	InstanceReady bool                `json:"instance_ready"`
	IsAdmin       bool                `json:"is_admin"`
	Events        []pushEventView     `json:"events"`
	ReadyDevices  int                 `json:"ready_devices"`
	Libraries     []pushLibraryView   `json:"libraries"`
	LibraryIDs    []int64             `json:"library_ids"`
	Attention     []pushAttentionView `json:"attention"`
	MutedItems    []pushMutedItemView `json:"muted_items"`
	ImAccounts    int                 `json:"im_accounts"`
}

// pushAlertDevices mirrors services.push.notify.alert_devices.
func (a *App) pushAlertDevices(ctx context.Context, memberID *int64) ([]*pushDeviceRow, error) {
	devices, err := a.pushRegisteredDevices(ctx, memberID)
	if err != nil {
		return nil, err
	}
	deliverable := make([]*pushDeviceRow, 0, len(devices))
	for _, d := range devices {
		if d.token() == "" || d.topic() == "" || d.environment() == "" {
			continue
		}
		if d.permission() == "denied" {
			continue
		}
		types := d.types()
		if len(types) > 0 && !pushStrInSlice("alert", types) {
			continue
		}
		deliverable = append(deliverable, d)
	}
	newest := map[string]time.Time{}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT push_token, MAX(push_registered_at) FROM login_device
		WHERE push_token IS NOT NULL AND kind IN ('ios','android') GROUP BY push_token`)
	if err == nil {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var token string
			var at sql.NullString
			if err := rows.Scan(&token, &at); err != nil {
				continue
			}
			if at.Valid && at.String != "" {
				if t, err := settings.ParseDBTime(at.String); err == nil {
					key := strings.ToLower(token)
					if prev, ok := newest[key]; !ok || t.After(prev) {
						newest[key] = t
					}
				}
			}
		}
	}
	sort.SliceStable(deliverable, func(i, j int) bool {
		ri, rj := deliverable[i].registeredAt(), deliverable[j].registeredAt()
		if !ri.Equal(rj) {
			return ri.After(rj)
		}
		if deliverable[i].MemberID != deliverable[j].MemberID {
			return deliverable[i].MemberID < deliverable[j].MemberID
		}
		return deliverable[i].ID < deliverable[j].ID
	})
	out := make([]*pushDeviceRow, 0, len(deliverable))
	for _, d := range deliverable {
		key := strings.ToLower(d.token())
		if at, ok := newest[key]; ok {
			if d.registeredAt().Add(pushStaleRegistration).Before(at) {
				continue
			}
		}
		out = append(out, d)
	}
	return out, nil
}

func (a *App) buildMyPushView(ctx context.Context, p *auth.Principal, locale string) (myPushView, error) {
	channels, _, err := a.loadPushChannelList(ctx, locale)
	if err != nil {
		return myPushView{}, err
	}
	pref, err := a.loadPushPreference(ctx, p.OwnerID())
	if err != nil {
		return myPushView{}, err
	}
	effective := pushEffectiveEvents(pref.Events)
	events := []pushEventView{}
	for _, spec := range pushEventsFor(p.IsAdmin) {
		events = append(events, pushEventView{
			Key:         spec.Key,
			Title:       i18n.T(locale, spec.TitleKey, nil),
			Description: i18n.T(locale, spec.DescKey, nil),
			Group:       i18n.T(locale, spec.GroupKey, nil),
			GroupID:     spec.GroupKey,
			Enabled:     effective[spec.Key],
			Default:     spec.Default,
		})
	}
	devices, err := a.pushDevicesByMember(ctx, p.OwnerID())
	if err != nil {
		return myPushView{}, err
	}
	readyTokens := map[string]bool{}
	for _, d := range devices {
		if d.PushStream {
			continue
		}
		status, _, _ := pushDeviceStatus(d, channels, locale)
		if status != "ok" {
			continue
		}
		if d.token() == "" || d.permission() == "denied" {
			continue
		}
		types := d.types()
		if len(types) > 0 && !pushStrInSlice("alert", types) {
			continue
		}
		if d.PushKeyID.Valid && d.PushKeyID.String != "" && a.pushDeviceKey(d) != nil {
			readyTokens[strings.ToLower(d.token())] = true
		}
	}
	streams := 0
	for _, d := range devices {
		if !d.PushStream {
			continue
		}
		status, _, _ := pushDeviceStatus(d, channels, locale)
		if status == "ok" {
			streams++
		}
	}
	readyDevices := len(readyTokens) + streams
	attention := []pushAttentionView{}
	for _, d := range devices {
		status, text, _ := pushDeviceStatus(d, channels, locale)
		switch status {
		case "unsupported_build", "permission_denied", "no_channel", "bad_token":
			attention = append(attention, pushAttentionView{
				DeviceID:   "ld-" + strconv.FormatInt(d.ID, 10),
				DeviceName: d.Name,
				Status:     status,
				StatusText: text,
			})
		}
	}
	visible, err := a.pushVisibleLibraryIDs(ctx, p)
	if err != nil {
		return myPushView{}, err
	}
	libRows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, name, kind FROM library ORDER BY sort_order, id`)
	if err != nil {
		return myPushView{}, err
	}
	libraries := []pushLibraryView{}
	visibleWatch := map[int64]bool{}
	for libRows.Next() {
		var id int64
		var name, kind string
		if err := libRows.Scan(&id, &name, &kind); err != nil {
			_ = libRows.Close()
			return myPushView{}, err
		}
		if !visible[id] || kind == "photo" {
			continue
		}
		libraries = append(libraries, pushLibraryView{ID: id, Name: name, Kind: kind})
		visibleWatch[id] = true
	}
	_ = libRows.Close()
	var libraryIDs []int64
	if pref.HasLibraryIDs {
		libraryIDs = []int64{}
		if pref.LibraryIDs != nil {
			for _, id := range pref.LibraryIDs {
				if visibleWatch[id] {
					libraryIDs = append(libraryIDs, id)
				}
			}
		}
	}
	muted := []pushMutedItemView{}
	for i := len(pref.Muted) - 1; i >= 0; i-- {
		id := pref.Muted[i]
		var title, kind string
		var year sql.NullInt64
		err := a.DB.SQL.QueryRowContext(ctx, "SELECT title, year, kind FROM media_item WHERE id = ?", id).Scan(&title, &year, &kind)
		if err != nil {
			continue
		}
		var yearPtr *int64
		if year.Valid {
			v := year.Int64
			yearPtr = &v
		}
		muted = append(muted, pushMutedItemView{ID: id, Title: title, Year: yearPtr, Kind: kind})
	}
	instanceReady := false
	for _, c := range channels {
		if c.Usable {
			instanceReady = true
			break
		}
	}
	if streams > 0 {
		instanceReady = true
	}
	return myPushView{
		InstanceReady: instanceReady,
		IsAdmin:       p.IsAdmin,
		Events:        events,
		ReadyDevices:  readyDevices,
		Libraries:     libraries,
		LibraryIDs:    libraryIDs,
		Attention:     attention,
		MutedItems:    muted,
		ImAccounts:    0,
	}, nil
}

// ---------------------------------------------------------------------------
// My push: show / preferences / muted items
// ---------------------------------------------------------------------------

func (a *App) handlePushMeGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	view, err := a.buildMyPushView(r.Context(), p, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handlePushPreferencesPut(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	changes := map[string]bool{}
	if rawEvents, present := obj["events"]; present && rawEvents != nil {
		eventsObj, ok := rawEvents.(map[string]any)
		if !ok {
			details = append(details, detail("dict_type", []string{"body", "events"}, "Input should be a valid dictionary", rawEvents))
		} else {
			for k, v := range eventsObj {
				b, ok := v.(bool)
				if !ok {
					details = append(details, detail("bool_parsing", []string{"body", "events", k}, "Input should be a valid boolean", v))
					continue
				}
				changes[k] = b
			}
		}
	}
	libraryPresent := false
	var libraryIDs []int64
	if rawLib, present := obj["library_ids"]; present {
		libraryPresent = true
		if rawLib != nil {
			arr, ok := rawLib.([]any)
			if !ok {
				details = append(details, detail("list_type", []string{"body", "library_ids"}, "Input should be a valid list", rawLib))
			} else {
				libraryIDs = []int64{}
				for _, item := range arr {
					n, ok := decodeJSONNumberInt(item)
					if !ok {
						details = append(details, detail("int_parsing", []string{"body", "library_ids", "0"}, "Input should be a valid integer", item))
						continue
					}
					libraryIDs = append(libraryIDs, n)
				}
			}
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	pref, err := a.loadPushPreference(ctx, p.OwnerID())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	allowed := map[string]bool{}
	for _, e := range pushEventsFor(p.IsAdmin) {
		allowed[e.Key] = true
	}
	for key, val := range changes {
		if mapped, ok := pushLegacyKeys[key]; ok {
			key = mapped
		}
		if allowed[key] {
			pref.Events[key] = val
		}
	}
	if libraryPresent {
		pref.HasLibraryIDs = true
		if libraryIDs == nil {
			pref.LibraryIDs = nil
		} else {
			seen := map[int64]bool{}
			sorted := []int64{}
			for _, id := range libraryIDs {
				if !seen[id] {
					seen[id] = true
					sorted = append(sorted, id)
				}
			}
			sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
			pref.LibraryIDs = sorted
		}
	}
	if err := a.savePushPreference(ctx, p.OwnerID(), pref); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.buildMyPushView(ctx, p, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handlePushMuteItem(w http.ResponseWriter, r *http.Request) {
	a.pushSetMuted(w, r, true)
}

func (a *App) handlePushUnmuteItem(w http.ResponseWriter, r *http.Request) {
	a.pushSetMuted(w, r, false)
}

func (a *App) pushSetMuted(w http.ResponseWriter, r *http.Request, muted bool) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "item_id"))
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"path", "item_id"}, "Input should be a valid integer", chi.URLParam(r, "item_id"))})
		return
	}
	if muted {
		var exists int
		err := a.DB.SQL.QueryRowContext(ctx, "SELECT 1 FROM media_item WHERE id = ?", itemID).Scan(&exists)
		if err == sql.ErrNoRows {
			writeAppError(w, r, locale, apperr.NotFound("errors.push.mediaMissing", nil))
			return
		} else if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	pref, err := a.loadPushPreference(ctx, p.OwnerID())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	next := make([]int64, 0, len(pref.Muted)+1)
	for _, id := range pref.Muted {
		if id != itemID {
			next = append(next, id)
		}
	}
	if muted {
		next = append(next, itemID)
	}
	if pref.ID == 0 && len(next) == 0 {
		view, verr := a.buildMyPushView(ctx, p, locale)
		if verr != nil {
			writeAppError(w, r, locale, verr)
			return
		}
		writeOK(w, view, "success")
		return
	}
	pref.Muted = next
	if pref.Events == nil {
		pref.Events = map[string]bool{}
	}
	if err := a.savePushPreference(ctx, p.OwnerID(), pref); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.buildMyPushView(ctx, p, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

// ---------------------------------------------------------------------------
// Push verification helpers
// ---------------------------------------------------------------------------

func (a *App) pushCurrentPushDevice(ctx context.Context, p *auth.Principal) (*pushDeviceRow, error) {
	if p.Device == nil {
		return nil, apperr.Forbidden("errors.push.appSignInRequired", nil)
	}
	if p.Device.Kind != "ios" && p.Device.Kind != "android" {
		return nil, apperr.Forbidden("errors.push.appOnly", nil)
	}
	d, err := a.pushDeviceByID(ctx, p.Device.ID)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, apperr.NotFound("errors.push.deviceMissing", nil)
	}
	return d, nil
}

func (a *App) pushStreamDevice(ctx context.Context, p *auth.Principal) (*pushDeviceRow, error) {
	if p.Device == nil || p.Device.Kind != "android" {
		return nil, apperr.NotFound("errors.push.realtimeUnavailable", nil)
	}
	d, err := a.pushCurrentPushDevice(ctx, p)
	if err != nil {
		return nil, err
	}
	if !d.PushStream {
		return nil, apperr.Conflict("errors.push.realtimeNotRegistered", nil)
	}
	return d, nil
}

// ---------------------------------------------------------------------------
// App registration
// ---------------------------------------------------------------------------

type pushRegistration struct {
	Permission       string
	Token            string
	Topic            string
	Environment      string
	Types            []string
	KeyID            string
	Key              string
	UnsupportedBuild bool
	Stream           *bool
}

type pushRegistrationView struct {
	Registered  bool    `json:"registered"`
	Status      string  `json:"status"`
	StatusText  string  `json:"status_text"`
	ChannelName *string `json:"channel_name"`
}

func pushValidateRegistration(locale string, permission string, token, topic, environment *string,
	types []string, keyID, key *string, unsupportedBuild bool, stream *bool) (pushRegistration, error) {
	permValues := strings.Join([]string{"authorized", "provisional", "ephemeral", "denied", "not_determined"}, " / ")
	if !pushStrInSlice(permission, []string{"authorized", "provisional", "ephemeral", "denied", "not_determined"}) {
		return pushRegistration{}, apperr.BadRequest("errors.push.permissionInvalid", map[string]any{"values": permValues})
	}
	reg := pushRegistration{Permission: permission, UnsupportedBuild: unsupportedBuild}
	tok := ""
	if token != nil {
		tok = *token
	}
	kid := ""
	if keyID != nil {
		kid = *keyID
	}
	keyVal := ""
	if key != nil {
		keyVal = *key
	}
	provided := 0
	for _, v := range []string{tok, kid, keyVal} {
		if v != "" {
			provided++
		}
	}
	if stream != nil && *stream {
		if provided > 0 {
			return pushRegistration{}, apperr.BadRequest("errors.push.realtimeNoToken", nil)
		}
		s := true
		reg.Stream = &s
		return reg, nil
	}
	reg.Stream = stream
	if provided == 0 {
		return reg, nil
	}
	if provided != 3 {
		return pushRegistration{}, apperr.BadRequest("errors.push.keyFieldsIncomplete", nil)
	}
	if !pushTokenPattern.MatchString(tok) {
		return pushRegistration{}, apperr.BadRequest("errors.push.tokenInvalid", nil)
	}
	topicVal := ""
	if topic != nil {
		topicVal = *topic
	}
	if !pushTopicPattern.MatchString(topicVal) {
		return pushRegistration{}, apperr.BadRequest("errors.push.topicInvalid", nil)
	}
	envVal := ""
	if environment != nil {
		envVal = *environment
	}
	if envVal != "production" && envVal != "development" {
		return pushRegistration{}, apperr.BadRequest("errors.push.environmentInvalid", nil)
	}
	if !pushKeyIDPattern.MatchString(kid) {
		return pushRegistration{}, apperr.BadRequest("errors.push.keyIdInvalid", nil)
	}
	if _, err := pushDecodeKey(keyVal); err != nil {
		return pushRegistration{}, apperr.BadRequest("errors.push.keyInvalid", nil)
	}
	seen := map[string]bool{}
	kinds := []string{}
	for _, t := range types {
		if (t == "alert" || t == "background") && !seen[t] {
			seen[t] = true
			kinds = append(kinds, t)
		}
	}
	if len(kinds) == 0 {
		kinds = []string{"alert"}
	}
	reg.Token = strings.ToLower(tok)
	reg.Topic = topicVal
	reg.Environment = envVal
	reg.Types = kinds
	reg.KeyID = kid
	reg.Key = keyVal
	return reg, nil
}

func (a *App) handlePushRegistrationPut(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	permission, ok := parsePushReqString(obj, "permission", 16, &details)
	token, _ := parsePushOptString(obj, "token", true, 400, &details)
	topic, _ := parsePushOptString(obj, "topic", true, 155, &details)
	environment, _ := parsePushOptString(obj, "environment", true, 16, &details)
	keyID, _ := parsePushOptString(obj, "key_id", true, 16, &details)
	key, _ := parsePushOptString(obj, "key", true, 64, &details)
	clientVersion, _ := parsePushOptString(obj, "client_version", true, 64, &details)
	unsupportedBuild := false
	if v, present := obj["unsupported_build"]; present && v != nil {
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_parsing", []string{"body", "unsupported_build"}, "Input should be a valid boolean", v))
		} else {
			unsupportedBuild = b
		}
	}
	var streamPtr *bool
	if v, present := obj["stream"]; present && v != nil {
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_parsing", []string{"body", "stream"}, "Input should be a valid boolean", v))
		} else {
			streamPtr = &b
		}
	}
	var types []string
	if v, present := obj["types"]; present && v != nil {
		arr, ok := v.([]any)
		if !ok {
			details = append(details, detail("list_type", []string{"body", "types"}, "Input should be a valid list", v))
		} else if len(arr) > 8 {
			details = append(details, detail("too_long", []string{"body", "types"}, "List should have at most 8 items after validation, not "+strconv.Itoa(len(arr)), v))
		} else {
			for i, item := range arr {
				s, ok := item.(string)
				if !ok {
					details = append(details, detail("string_type", []string{"body", "types", strconv.Itoa(i)}, "Input should be a valid string", item))
					continue
				}
				types = append(types, s)
			}
		}
	}
	if len(details) > 0 || !ok {
		validationError(w, r, locale, details)
		return
	}
	device, err := a.pushCurrentPushDevice(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if streamPtr != nil && *streamPtr && device.Kind != "android" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.push.androidOnly", nil))
		return
	}
	reg, err := pushValidateRegistration(locale, permission, token, topic, environment, types, keyID, key, unsupportedBuild, streamPtr)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	nowStr := settings.FormatDBTime(time.Now().UTC())
	pushPerm := reg.Permission
	pushTok := device.PushToken.String
	pushTopic := device.PushTopic.String
	pushEnv := device.PushEnvironment.String
	pushTypes := device.PushTypes.String
	pushKeyID := device.PushKeyID.String
	pushKey := device.PushKey.String
	pushProblem := device.PushProblem.String
	streamFlag := device.PushStream
	clearPushFields := func() {
		pushTok, pushTopic, pushEnv, pushTypes, pushKeyID, pushKey, pushProblem = "", "", "", "", "", "", ""
	}
	if reg.Stream != nil && !*reg.Stream && device.PushStream {
		streamFlag = false
		_, _ = a.DB.SQL.ExecContext(ctx, "DELETE FROM push_outbox WHERE login_device_id = ?", device.ID)
	}
	if reg.Stream != nil && *reg.Stream {
		clearPushFields()
		streamFlag = true
	} else if reg.Token != "" {
		if device.token() != reg.Token || device.environment() != reg.Environment {
			pushProblem = ""
		}
		pushTok = reg.Token
		pushTopic = reg.Topic
		pushEnv = reg.Environment
		typesJSON, _ := json.Marshal(reg.Types)
		pushTypes = string(typesJSON)
		pushKeyID = reg.KeyID
		enc, err := a.Box.Encrypt(reg.Key)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		pushKey = enc
	} else if reg.UnsupportedBuild {
		clearPushFields()
		pushProblem = "unsupported_build"
	} else {
		if reg.Permission == "denied" || reg.Permission == "not_determined" {
			clearPushFields()
		} else if device.problem() == "unsupported_build" {
			pushProblem = ""
		}
	}
	var clientVersionArg any
	if clientVersion != nil && strings.TrimSpace(*clientVersion) != "" {
		clientVersionArg = strings.TrimSpace(*clientVersion)
	}
	streamInt := 0
	if streamFlag {
		streamInt = 1
	}
	_, err = a.DB.SQL.ExecContext(ctx, `UPDATE login_device SET
		updated_at = ?, push_permission = ?, push_registered_at = ?,
		push_token = ?, push_topic = ?, push_environment = ?, push_types = ?,
		push_key_id = ?, push_key = ?, push_problem = ?, push_stream = ?,
		client_version = COALESCE(?, client_version)
		WHERE id = ?`,
		nowStr, pushPerm, nowStr,
		pushNullable(pushTok), pushNullable(pushTopic), pushNullable(pushEnv), pushNullable(pushTypes),
		pushNullable(pushKeyID), pushNullable(pushKey), pushNullable(pushProblem), streamInt,
		clientVersionArg, device.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	updated, err := a.pushDeviceByID(ctx, device.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	channels, _, err := a.loadPushChannelList(ctx, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	status, statusText, channelName := pushDeviceStatus(updated, channels, locale)
	var channelPtr *string
	if channelName != "" {
		v := channelName
		channelPtr = &v
	}
	writeOK(w, pushRegistrationView{
		Registered:  updated.token() != "" || updated.PushStream,
		Status:      status,
		StatusText:  statusText,
		ChannelName: channelPtr,
	}, "success")
}

func pushNullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (a *App) handlePushRegistrationDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if p.Device == nil || (p.Device.Kind != "ios" && p.Device.Kind != "android") {
		writeAppError(w, r, locale, apperr.NotFound("errors.push.registrationMissing", nil))
		return
	}
	device, err := a.pushCurrentPushDevice(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	_, _ = a.DB.SQL.ExecContext(ctx, "DELETE FROM push_outbox WHERE login_device_id = ?", device.ID)
	nowStr := settings.FormatDBTime(time.Now().UTC())
	_, err = a.DB.SQL.ExecContext(ctx, `UPDATE login_device SET updated_at = ?, push_token = NULL, push_topic = NULL,
		push_environment = NULL, push_types = NULL, push_key_id = NULL, push_key = NULL, push_problem = NULL,
		push_stream = 0, push_permission = NULL, push_registered_at = NULL WHERE id = ?`, nowStr, device.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, nil, "success")
}

// ---------------------------------------------------------------------------
// Test push and relay dispatch
// ---------------------------------------------------------------------------

type pushTestResultView struct {
	DeviceID   string `json:"device_id"`
	DeviceName string `json:"device_name"`
	Result     string `json:"result"`
	Message    string `json:"message"`
}

type pushTestView struct {
	Sent    int                  `json:"sent"`
	Results []pushTestResultView `json:"results"`
}

func (a *App) handlePushTest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	owner := p.OwnerID()
	now := time.Now()
	pushTestMu.Lock()
	if last, ok := pushTestLastHit[owner]; ok && now.Sub(last) < pushTestInterval {
		pushTestMu.Unlock()
		writeAppError(w, r, locale, apperr.BadRequest("errors.push.testThrottled", nil))
		return
	}
	pushTestLastHit[owner] = now
	pushTestMu.Unlock()

	title := i18n.T(locale, "notify.test.title", nil)
	body := i18n.T(locale, "notify.test.body", nil)
	server := a.pushServerIdentity(ctx)
	account := map[string]any{"id": strconv.FormatInt(owner, 10), "name": a.pushAccountName(ctx, owner)}
	results := []pushTestResultView{}
	sent := 0
	streams, err := a.pushStreamDevices(ctx, owner)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for _, d := range streams {
		payload := map[string]any{
			"event": "test", "title": title, "priority": "active", "body": body,
			"deeplink": "/settings/notifications", "thread": "system",
			"server": server, "account": account, "sent_at": time.Now().Unix(),
		}
		if _, err := a.enqueuePushOutbox(ctx, d.ID, payload); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		online := pushConnected(d.ID)
		result := "queued"
		msgKey := "push.outcome.streamQueued"
		if online {
			result = "ok"
			msgKey = "push.outcome.streamSent"
		}
		e := apperr.New(200, "OK", msgKey, nil)
		_ = e
		results = append(results, pushTestResultView{
			DeviceID: "ld-" + strconv.FormatInt(d.ID, 10), DeviceName: d.Name,
			Result: result, Message: i18n.T(locale, msgKey, nil),
		})
		if result == "ok" || result == "queued" {
			sent++
		}
		pushWakeOutbox(d.ID)
	}
	channels, _, err := a.loadPushChannelList(ctx, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	alertDevices, err := a.pushAlertDevices(ctx, &owner)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	type relayItem struct {
		device  *pushDeviceRow
		channel pushChannel
		message map[string]any
	}
	seenTokens := map[string]bool{}
	items := []relayItem{}
	for _, d := range alertDevices {
		token := strings.ToLower(d.token())
		if seenTokens[token] {
			continue
		}
		key := a.pushDeviceKey(d)
		if key == nil || !d.PushKeyID.Valid || d.PushKeyID.String == "" {
			continue
		}
		plaintext := map[string]any{
			"v": 1, "type": "alert", "title": title, "body": body,
			"open": "/settings/notifications", "thread": "system", "sound": "default",
			"server": server, "account": account, "sent_at": time.Now().Unix(),
		}
		rawPlain, err := json.Marshal(plaintext)
		if err != nil {
			continue
		}
		sealed, err := pushSeal(rawPlain, key, d.PushKeyID.String)
		if err != nil {
			continue
		}
		message := map[string]any{
			"id": pushRandomUUID(), "platform": "apns", "token": token,
			"topic": d.topic(), "environment": d.environment(), "type": "alert",
			"priority": 10, "expires_at": time.Now().Add(24 * time.Hour).Unix(),
			"payload": sealed, "aps": map[string]any{"sound": "default"},
		}
		seenTokens[token] = true
		candidates := pushRouteChannels(channels, d.topic(), "alert")
		if len(candidates) == 0 {
			results = append(results, pushTestResultView{
				DeviceID: "ld-" + strconv.FormatInt(d.ID, 10), DeviceName: d.Name,
				Result: "no_channel", Message: i18n.T(locale, "push.outcome.noChannel", nil),
			})
			continue
		}
		items = append(items, relayItem{device: d, channel: candidates[0], message: message})
	}
	// Group by channel and send one batch per channel.
	groupOrder := []string{}
	groups := map[string][]relayItem{}
	for _, item := range items {
		if _, ok := groups[item.channel.ID]; !ok {
			groupOrder = append(groupOrder, item.channel.ID)
		}
		groups[item.channel.ID] = append(groups[item.channel.ID], item)
	}
	for _, cid := range groupOrder {
		group := groups[cid]
		channel := group[0].channel
		for start := 0; start < len(group); start += channel.maxBatch() {
			end := start + channel.maxBatch()
			if end > len(group) {
				end = len(group)
			}
			batch := group[start:end]
			messages := make([]map[string]any, 0, len(batch))
			for _, it := range batch {
				messages = append(messages, it.message)
			}
			var resp *pushRelayResponse
			var callErr *pushRelayCallError
			var lastURL string
			for _, u := range channel.URLs {
				lastURL = u
				resp, callErr = pushPostRelay(ctx, u, channel.Bearer, messages, locale)
				if callErr == nil {
					break
				}
				if callErr.Network || callErr.Key == "push.relay.unavailable" || callErr.Key == "push.relay.mismatch" {
					continue
				}
				break
			}
			if callErr != nil {
				_ = lastURL
				rt := pushRuntimeFor(channel.ID)
				rt.recordFailure(pushRelayErrorText(locale, callErr), callErr.Network)
				msg := pushRelayErrorText(locale, callErr)
				for _, it := range batch {
					results = append(results, pushTestResultView{
						DeviceID: "ld-" + strconv.FormatInt(it.device.ID, 10), DeviceName: it.device.Name,
						Result: "failed", Message: msg,
					})
				}
				continue
			}
			pushRuntimeFor(channel.ID).recordSuccess()
			for i, it := range batch {
				result := map[string]any{}
				if i < len(resp.Results) {
					result = resp.Results[i]
				}
				code, _ := result["result"].(string)
				if code == "" {
					code = "failed"
				}
				msg, _ := result["message"].(string)
				if code == "ok" && msg == "" {
					msg = i18n.T(locale, "push.outcome.delivered", nil)
				}
				if code == "unregistered" {
					_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE login_device SET push_token = NULL, push_topic = NULL,
						push_environment = NULL, push_types = NULL, push_key_id = NULL, push_key = NULL, push_problem = NULL
						WHERE id = ? AND push_token = ?`, it.device.ID, it.device.token())
				} else if code == "bad_token" {
					_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE login_device SET push_problem = 'bad_token' WHERE id = ? AND push_token = ?`,
						it.device.ID, it.device.token())
				}
				results = append(results, pushTestResultView{
					DeviceID: "ld-" + strconv.FormatInt(it.device.ID, 10), DeviceName: it.device.Name,
					Result: code, Message: msg,
				})
				if code == "ok" {
					sent++
				}
			}
		}
	}
	writeOK(w, pushTestView{Sent: sent, Results: results}, "success")
}

// ---------------------------------------------------------------------------
// Realtime stream + outbox
// ---------------------------------------------------------------------------

func (a *App) handlePushAck(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	device, err := a.pushStreamDevice(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	var details []map[string]any
	var upTo int64
	if raw, present := obj["up_to"]; !present {
		details = append(details, detail("missing", []string{"body", "up_to"}, "Field required", obj))
	} else if n, ok := decodeJSONNumberInt(raw); !ok {
		details = append(details, detail("int_parsing", []string{"body", "up_to"}, "Input should be a valid integer", raw))
	} else if n < 0 {
		details = append(details, detail("greater_than_equal", []string{"body", "up_to"}, "Input should be greater than or equal to 0", raw))
	} else {
		upTo = n
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	nowStr := settings.FormatDBTime(time.Now().UTC())
	res, err := a.DB.SQL.ExecContext(ctx, `UPDATE push_outbox SET delivered_at = ?
		WHERE login_device_id = ? AND id <= ? AND delivered_at IS NULL`, nowStr, device.ID, upTo)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	acked, _ := res.RowsAffected()
	writeOK(w, map[string]any{"acked": acked}, "success")
}

func (a *App) handlePushStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	device, err := a.pushStreamDevice(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var cursor int64
	if r.URL.Query().Has("since") {
		n, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		if err != nil || n < 0 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "since"}, "Input should be greater than or equal to 0", r.URL.Query().Get("since"))})
			return
		}
		cursor = n
	}
	if last := strings.TrimSpace(r.Header.Get("Last-Event-ID")); last != "" {
		if n, err := strconv.ParseInt(last, 10, 64); err == nil && n >= 0 && n > cursor {
			cursor = n
		}
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAppError(w, r, locale, errStreamingUnsupported)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	writeFrame := func(s string) bool {
		if _, err := w.Write([]byte(s)); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if !writeFrame(": connected\n\n") {
		return
	}
	waiter, cleanup := pushSubscribeWaiter(device.ID)
	defer cleanup()
	started := time.Now()
	lastSent := started
	lastStatusSent := time.Time{}
	lastStatusJSON := ""
	lastStatusShape := ""
	for {
		if ctx.Err() != nil {
			return
		}
		snap := a.pushStatusSnapshot(ctx, p)
		body, _ := json.Marshal(snap)
		if string(body) != lastStatusJSON {
			shape := a.pushStatusShape(snap)
			now := time.Now()
			if lastStatusJSON == "" || shape != lastStatusShape || now.Sub(lastStatusSent) >= pushStreamProgressEvery {
				if !writeFrame("event: status\ndata: " + string(body) + "\n\n") {
					return
				}
				lastStatusJSON = string(body)
				lastStatusShape = shape
				lastStatusSent = time.Now()
				lastSent = lastStatusSent
			}
		}
		rows, err := a.pushPendingOutbox(ctx, device.ID, cursor)
		if err != nil {
			return
		}
		for _, row := range rows {
			var payload map[string]any
			if json.Unmarshal([]byte(row.payload), &payload) != nil {
				payload = map[string]any{}
			}
			data := map[string]any{"id": row.id}
			for k, v := range payload {
				if k == "id" {
					continue
				}
				data[k] = v
			}
			rawData, _ := json.Marshal(data)
			cursor = row.id
			if !writeFrame("id: " + strconv.FormatInt(row.id, 10) + "\nevent: notification\ndata: " + string(rawData) + "\n\n") {
				return
			}
			lastSent = time.Now()
		}
		if len(rows) >= 100 {
			continue
		}
		now := time.Now()
		if now.Sub(started) >= pushStreamMaxDuration {
			return
		}
		if now.Sub(lastSent) >= pushStreamHeartbeat {
			if !writeFrame(": heartbeat\n\n") {
				return
			}
			lastSent = time.Now()
		}
		wait := pushStreamPoll
		if remaining := pushStreamHeartbeat - time.Since(lastSent); remaining < wait {
			wait = remaining
		}
		if wait < 50*time.Millisecond {
			wait = 50 * time.Millisecond
		}
		if remaining := pushStreamMaxDuration - time.Since(started); remaining < wait {
			wait = remaining
		}
		if wait <= 0 {
			return
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-waiter:
			timer.Stop()
		case <-timer.C:
		}
	}
}

var errStreamingUnsupported = apperr.New(http.StatusInternalServerError, "INTERNAL_SERVER_ERROR", "", nil)

type pushOutboxRow struct {
	id      int64
	payload string
}

func (a *App) pushPendingOutbox(ctx context.Context, deviceID, after int64) ([]pushOutboxRow, error) {
	cutoff := settings.FormatDBTime(time.Now().UTC().Add(-pushOutboxRetention))
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, payload FROM push_outbox
		WHERE login_device_id = ? AND id > ? AND delivered_at IS NULL AND created_at >= ?
		ORDER BY id LIMIT 100`, deviceID, after, cutoff)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []pushOutboxRow
	for rows.Next() {
		var r pushOutboxRow
		var payload sql.NullString
		if err := rows.Scan(&r.id, &payload); err != nil {
			continue
		}
		r.payload = payload.String
		out = append(out, r)
	}
	return out, rows.Err()
}

func (a *App) pushStatusSnapshot(ctx context.Context, p *auth.Principal) map[string]any {
	identity := a.pushServerIdentity(ctx)
	now := time.Now().UTC()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	visible, err := a.pushVisibleLibraryIDs(ctx, p)
	if err != nil {
		visible = map[int64]bool{}
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT f.library_id, f.media_item_id, f.season_number, f.episode_number
		FROM library_file f JOIN library l ON l.id = f.library_id
		WHERE f.created_at >= ? AND f.state = 'in_place' AND f.media_item_id IS NOT NULL
		AND f.unidentified_code IS NULL AND l.kind != 'photo'`, settings.FormatDBTime(dayStart))
	type unit struct{ item, season, episode int64 }
	units := map[unit]bool{}
	updatedItems := map[int64]bool{}
	if err == nil {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var libID, itemID, season, episode int64
			if err := rows.Scan(&libID, &itemID, &season, &episode); err != nil {
				continue
			}
			if !visible[libID] {
				continue
			}
			units[unit{itemID, season, episode}] = true
			updatedItems[itemID] = true
		}
	}
	var downloads any
	if p.IsAdmin {
		downloads = map[string]any{
			"active": 0, "speed": 0, "progress": nil,
			"items": []any{},
		}
	}
	return map[string]any{
		"server": identity["name"],
		"today": map[string]any{
			"imported": len(units),
			"updated":  len(updatedItems),
		},
		"downloads": downloads,
	}
}

func (a *App) pushStatusShape(snap map[string]any) string {
	body, _ := json.Marshal(snap)
	return string(body)
}
