package httpapi

import (
	"context"
	"database/sql"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

type devicePushView struct {
	Status     string `json:"status"`
	StatusText string `json:"status_text"`
}

type loginDeviceView struct {
	ID            string          `json:"id"`
	Kind          string          `json:"kind"`
	KindLabel     string          `json:"kind_label"`
	Family        string          `json:"family"`
	Name          string          `json:"name"`
	Scope         string          `json:"scope"`
	Platform      *string         `json:"platform"`
	ClientVersion *string         `json:"client_version"`
	CreatedAt     string          `json:"created_at"`
	LastSeenAt    *string         `json:"last_seen_at"`
	LastSeenIP    *string         `json:"last_seen_ip"`
	ExpiresAt     *string         `json:"expires_at"`
	Current       bool            `json:"current"`
	Connected     bool            `json:"connected"`
	Renamable     bool            `json:"renamable"`
	OwnerID       int64           `json:"owner_id"`
	OwnerUsername string          `json:"owner_username"`
	OwnerNickname string          `json:"owner_nickname"`
	Push          *devicePushView `json:"push"`
}

func (a *App) registerDeviceRoutes(r chi.Router) {
	r.Get("/api/v1/auth/devices", a.handleDevicesList)
	r.Post("/api/v1/auth/devices/cleanup", a.handleDevicesCleanup)
	r.Get("/api/v1/auth/devices/current", a.handleDeviceCurrentGet)
	r.Delete("/api/v1/auth/devices/current", a.handleDeviceCurrentDelete)
	r.Patch("/api/v1/auth/devices/{device_id}", a.handleDeviceRename)
	r.Delete("/api/v1/auth/devices/{device_id}", a.handleDeviceRevoke)
}

func deviceKindLabel(locale, kind, fallback string) string {
	if spec, ok := auth.Kinds[kind]; ok && fallback == "" {
		fallback = spec.Label
	}
	key := "auth.deviceKind." + kind
	if kind == "jellyfin" {
		key = "auth.deviceKind.player"
	}
	if msg := i18n.T(locale, key, nil); msg != key && msg != "" {
		return msg
	}
	if fallback != "" {
		return fallback
	}
	return kind
}

func nullableString(v sql.NullString) *string {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return nil
	}
	s := v.String
	return &s
}

func nullableTime(v sql.NullString) *string {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return nil
	}
	return formatAPIRawPtr(v.String)
}

func (a *App) ownerLabels(ctx context.Context) (map[int64][2]string, error) {
	admin, err := a.Store.GetAdmin(ctx)
	if err != nil {
		return nil, err
	}
	labels := map[int64][2]string{}
	nickname := admin.Nickname
	if nickname == "" {
		nickname = admin.Username
	}
	labels[0] = [2]string{admin.Username, nickname}
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT id, username, nickname FROM member")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var username string
		var nickname sql.NullString
		if err := rows.Scan(&id, &username, &nickname); err != nil {
			return nil, err
		}
		nick := nickname.String
		if nick == "" {
			nick = username
		}
		labels[id] = [2]string{username, nick}
	}
	return labels, rows.Err()
}

func ownerLabelsFor(labels map[int64][2]string, memberID int64, locale string) (string, string) {
	if pair, ok := labels[memberID]; ok {
		return pair[0], pair[1]
	}
	return "#" + strconv.FormatInt(memberID, 10), i18n.T(locale, "auth.status.deletedMember", nil)
}

func (a *App) appendLoginDevices(ctx context.Context, views []loginDeviceView, principal *auth.Principal, ownerFilter *int64, labels map[int64][2]string, locale string) ([]loginDeviceView, error) {
	query := `SELECT id, member_id, kind, name, scope, platform, client_version, created_at,
       last_seen_at, last_seen_ip, expires_at FROM login_device`
	var args []any
	if ownerFilter != nil {
		query += " WHERE member_id = ?"
		args = append(args, *ownerFilter)
	}
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	connected := map[int64]bool{}
	if a.workers != nil {
		connected = a.workers.connectedLoginDeviceIDs()
	}
	now := time.Now().UTC()
	for rows.Next() {
		var id, memberID int64
		var kind, name, scope, createdAt string
		var platform, clientVersion, lastSeen, lastSeenIP, expiresAt sql.NullString
		if err := rows.Scan(&id, &memberID, &kind, &name, &scope, &platform, &clientVersion, &createdAt, &lastSeen, &lastSeenIP, &expiresAt); err != nil {
			return nil, err
		}
		if expiresAt.Valid {
			if t, err := settings.ParseDBTime(expiresAt.String); err == nil && !t.After(now) {
				continue
			}
		}
		spec, ok := auth.Kinds[kind]
		if !ok {
			spec = auth.KindSpec{Label: kind, Family: "paired"}
		}
		username, nickname := ownerLabelsFor(labels, memberID, locale)
		firstName := name
		if firstName == "" {
			firstName = i18n.T(locale, "auth.device.unnamed", nil)
		}
		views = append(views, loginDeviceView{
			ID:            "ld-" + strconv.FormatInt(id, 10),
			Kind:          kind,
			KindLabel:     deviceKindLabel(locale, kind, spec.Label),
			Family:        spec.Family,
			Name:          firstName,
			Scope:         scope,
			Platform:      nullableString(platform),
			ClientVersion: nullableString(clientVersion),
			CreatedAt:     formatAPIRaw(createdAt),
			LastSeenAt:    nullableTime(lastSeen),
			LastSeenIP:    nullableString(lastSeenIP),
			ExpiresAt:     nullableTime(expiresAt),
			Current:       principal.Device != nil && principal.Device.ID == id,
			Connected:     connected[id],
			Renamable:     true,
			OwnerID:       memberID,
			OwnerUsername: username,
			OwnerNickname: nickname,
		})
	}
	return views, rows.Err()
}

func (a *App) appendJellyfinDevices(ctx context.Context, views []loginDeviceView, ownerFilter *int64, labels map[int64][2]string, locale string) ([]loginDeviceView, error) {
	query := `SELECT id, member_id, client, device_name, version, created_at, last_seen_at FROM jellyfin_device`
	var args []any
	if ownerFilter != nil {
		query += " WHERE member_id = ?"
		args = append(args, *ownerFilter)
	}
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	playerLabel := deviceKindLabel(locale, "jellyfin", "")
	for rows.Next() {
		var id, memberID int64
		var client, deviceName, version, createdAt string
		var lastSeen sql.NullString
		if err := rows.Scan(&id, &memberID, &client, &deviceName, &version, &createdAt, &lastSeen); err != nil {
			return nil, err
		}
		username, nickname := ownerLabelsFor(labels, memberID, locale)
		label := client
		if label == "" {
			label = playerLabel
		}
		viewName := deviceName
		if viewName == "" {
			viewName = label
		}
		var versionPtr *string
		if strings.TrimSpace(version) != "" {
			versionPtr = &version
		}
		views = append(views, loginDeviceView{
			ID:            "jf-" + strconv.FormatInt(id, 10),
			Kind:          "jellyfin",
			KindLabel:     label,
			Family:        "login",
			Name:          viewName,
			Scope:         "full",
			Platform:      nil,
			ClientVersion: versionPtr,
			CreatedAt:     formatAPIRaw(createdAt),
			LastSeenAt:    nullableTime(lastSeen),
			LastSeenIP:    nil,
			ExpiresAt:     nil,
			Current:       false,
			Connected:     false,
			Renamable:     false,
			OwnerID:       memberID,
			OwnerUsername: username,
			OwnerNickname: nickname,
		})
	}
	return views, rows.Err()
}

func deviceSortValue(v loginDeviceView) time.Time {
	if v.LastSeenAt != nil {
		if t, err := settings.ParseDBTime(*v.LastSeenAt); err == nil {
			return t
		}
	}
	if t, err := settings.ParseDBTime(v.CreatedAt); err == nil {
		return t
	}
	return time.Time{}
}

func sortDevices(views []loginDeviceView) {
	sort.SliceStable(views, func(i, j int) bool {
		if views[i].Current != views[j].Current {
			return views[i].Current
		}
		return deviceSortValue(views[i]).After(deviceSortValue(views[j]))
	})
}

func (a *App) handleDevicesList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	all := r.URL.Query().Get("all")
	allMembers := false
	if all != "" {
		b, err := strconv.ParseBool(all)
		if err != nil {
			validationError(w, r, locale, []map[string]any{detail("bool_parsing", []string{"query", "all"}, "Input should be a valid boolean", all)})
			return
		}
		allMembers = b
	}
	if allMembers && !p.IsAdmin {
		writeAppError(w, r, locale, apperr.Forbidden("errors.auth.allDevicesAdmin", nil))
		return
	}
	var ownerFilter *int64
	if !allMembers {
		owner := p.OwnerID()
		ownerFilter = &owner
	}
	labels, err := a.ownerLabels(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views, err := a.appendLoginDevices(ctx, nil, p, ownerFilter, labels, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views, err = a.appendJellyfinDevices(ctx, views, ownerFilter, labels, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	sortDevices(views)
	if views == nil {
		views = []loginDeviceView{}
	}
	writeOK(w, views, "success")
}

func (a *App) findOwnedDevice(w http.ResponseWriter, r *http.Request, locale string, p *auth.Principal) (id string, kind string, name string, ownerID int64, found bool) {
	deviceID := chi.URLParam(r, "device_id")
	if strings.HasPrefix(deviceID, "jf-") {
		num, err := strconv.ParseInt(deviceID[3:], 10, 64)
		if err == nil {
			var memberID int64
			var client, deviceName sql.NullString
			qerr := a.DB.SQL.QueryRowContext(r.Context(), "SELECT member_id, client, device_name FROM jellyfin_device WHERE id = ?", num).Scan(&memberID, &client, &deviceName)
			if qerr == nil {
				if !p.IsAdmin && p.OwnerID() != memberID {
					writeAppError(w, r, locale, apperr.NotFound("errors.auth.deviceMissing", nil))
					return "", "", "", 0, false
				}
				n := deviceName.String
				if n == "" {
					n = client.String
				}
				return deviceID, "jellyfin", n, memberID, true
			}
		}
	} else if strings.HasPrefix(deviceID, "ld-") {
		num, err := strconv.ParseInt(deviceID[3:], 10, 64)
		if err == nil {
			var memberID int64
			var name string
			qerr := a.DB.SQL.QueryRowContext(r.Context(), "SELECT member_id, name FROM login_device WHERE id = ?", num).Scan(&memberID, &name)
			if qerr == nil {
				if !p.IsAdmin && p.OwnerID() != memberID {
					writeAppError(w, r, locale, apperr.NotFound("errors.auth.deviceMissing", nil))
					return "", "", "", 0, false
				}
				return deviceID, "login", name, memberID, true
			}
		}
	}
	writeAppError(w, r, locale, apperr.NotFound("errors.auth.deviceMissing", nil))
	return "", "", "", 0, false
}

func (a *App) deviceViewByID(ctx context.Context, deviceID string, p *auth.Principal, labels map[int64][2]string, locale string) (*loginDeviceView, error) {
	if strings.HasPrefix(deviceID, "jf-") {
		num, _ := strconv.ParseInt(deviceID[3:], 10, 64)
		var memberID int64
		var client, deviceName, version, createdAt string
		var lastSeen sql.NullString
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT member_id, client, device_name, version, created_at, last_seen_at FROM jellyfin_device WHERE id = ?`, num).
			Scan(&memberID, &client, &deviceName, &version, &createdAt, &lastSeen)
		if err != nil {
			return nil, err
		}
		username, nickname := ownerLabelsFor(labels, memberID, locale)
		return &loginDeviceView{
			ID: deviceID, Kind: "jellyfin", KindLabel: deviceKindLabel(locale, "jellyfin", ""), Family: "login",
			Name: deviceName, Scope: "full", ClientVersion: nullableString(sql.NullString{String: version, Valid: true}),
			CreatedAt: formatAPIRaw(createdAt), LastSeenAt: nullableTime(lastSeen), Renamable: false,
			OwnerID: memberID, OwnerUsername: username, OwnerNickname: nickname,
		}, nil
	}
	num, err := strconv.ParseInt(strings.TrimPrefix(deviceID, "ld-"), 10, 64)
	if err != nil {
		return nil, sql.ErrNoRows
	}
	var id, memberID int64
	var kind, name, scope, createdAt string
	var platform, clientVersion, lastSeen, lastSeenIP, expiresAt sql.NullString
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT id, member_id, kind, name, scope, platform, client_version, created_at, last_seen_at, last_seen_ip, expires_at FROM login_device WHERE id = ?`, num).
		Scan(&id, &memberID, &kind, &name, &scope, &platform, &clientVersion, &createdAt, &lastSeen, &lastSeenIP, &expiresAt)
	if err != nil {
		return nil, err
	}
	spec, ok := auth.Kinds[kind]
	if !ok {
		spec = auth.KindSpec{Label: kind, Family: "paired"}
	}
	username, nickname := ownerLabelsFor(labels, memberID, locale)
	return &loginDeviceView{
		ID: "ld-" + strconv.FormatInt(id, 10), Kind: kind, KindLabel: deviceKindLabel(locale, kind, spec.Label),
		Family: spec.Family, Name: name, Scope: scope, Platform: nullableString(platform),
		ClientVersion: nullableString(clientVersion), CreatedAt: formatAPIRaw(createdAt),
		LastSeenAt: nullableTime(lastSeen), LastSeenIP: nullableString(lastSeenIP), ExpiresAt: nullableTime(expiresAt),
		Current: p.Device != nil && p.Device.ID == id, Renamable: true,
		OwnerID: memberID, OwnerUsername: username, OwnerNickname: nickname,
	}, nil
}

func (a *App) handleDeviceCurrentGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if p.Device == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.auth.legacyDeviceSession", nil))
		return
	}
	labels, err := a.ownerLabels(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.deviceViewByID(ctx, "ld-"+strconv.FormatInt(p.Device.ID, 10), p, labels, locale)
	if err == sql.ErrNoRows {
		writeAppError(w, r, locale, apperr.NotFound("errors.auth.deviceMissing", nil))
		return
	} else if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleDeviceCurrentDelete(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if p.Device == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.auth.legacyDeviceSignOut", nil))
		return
	}
	var name string
	err := a.DB.SQL.QueryRowContext(ctx, "SELECT name FROM login_device WHERE id = ?", p.Device.ID).Scan(&name)
	if err == sql.ErrNoRows {
		writeAppError(w, r, locale, apperr.NotFound("errors.auth.deviceMissing", nil))
		return
	} else if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if _, err := a.DB.SQL.ExecContext(ctx, "DELETE FROM login_device WHERE id = ?", p.Device.ID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if a.workers != nil {
		a.workers.disconnectDevice(p.Device.ID, "errors.workers.deviceRevoked")
	}
	writeOK(w, nil, i18n.T(locale, "auth.sessions.revoked", map[string]any{"name": name}))
}

func (a *App) handleDeviceRename(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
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
	raw, present := obj["name"]
	s, isStr := raw.(string)
	var details []map[string]any
	if !present {
		details = append(details, detail("missing", []string{"body", "name"}, "Field required", nil))
	} else if !isStr {
		details = append(details, detail("string_type", []string{"body", "name"}, "Input should be a valid string", raw))
	} else if len([]rune(s)) < 1 {
		details = append(details, detail("string_too_short", []string{"body", "name"}, "String should have at least 1 characters", s))
	} else if len([]rune(s)) > 64 {
		details = append(details, detail("string_too_long", []string{"body", "name"}, "String should have at most 64 characters", s))
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	id, kind, _, _, found := a.findOwnedDevice(w, r, locale, p)
	if !found {
		return
	}
	if kind == "jellyfin" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.auth.playerNameReadOnly", nil))
		return
	}
	if _, err := a.DB.SQL.ExecContext(ctx, "UPDATE login_device SET name = ?, updated_at = ? WHERE id = ?", strings.TrimSpace(s), formatDBNow(), strings.TrimPrefix(id, "ld-")); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	labels, err := a.ownerLabels(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.deviceViewByID(ctx, id, p, labels, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "auth.status.deviceRenamed", nil))
}

func (a *App) handleDeviceRevoke(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, kind, name, _, found := a.findOwnedDevice(w, r, locale, p)
	if !found {
		return
	}
	if kind == "jellyfin" {
		_, err := a.DB.SQL.ExecContext(ctx, "DELETE FROM jellyfin_device WHERE id = ?", strings.TrimPrefix(id, "jf-"))
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	} else {
		rawID := strings.TrimPrefix(id, "ld-")
		if _, err := a.DB.SQL.ExecContext(ctx, "DELETE FROM login_device WHERE id = ?", rawID); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if a.workers != nil {
			if n, err := strconv.ParseInt(rawID, 10, 64); err == nil {
				a.workers.disconnectDevice(n, "errors.workers.deviceRevoked")
			}
		}
	}
	writeOK(w, nil, i18n.T(locale, "auth.status.deviceRevoked", map[string]any{"name": name}))
}

type deviceCleanupItem struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	OwnerNickname string `json:"owner_nickname"`
}

type deviceCleanupView struct {
	Devices []deviceCleanupItem `json:"devices"`
}

func (a *App) handleDevicesCleanup(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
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
	var details []map[string]any
	daysVal, present := obj["inactive_days"]
	if !present {
		details = append(details, detail("missing", []string{"body", "inactive_days"}, "Field required", nil))
	}
	days, ok := jsonArgInt64(obj, "inactive_days")
	if present && !ok {
		details = append(details, detail("int_parsing", []string{"body", "inactive_days"}, "Input should be a valid integer", daysVal))
	} else if present && (days < 1 || days > 3650) {
		details = append(details, detail("greater_than_equal", []string{"body", "inactive_days"}, "Input should be between 1 and 3650", daysVal))
	}
	all, allPresent := obj["all"]
	allMembers := false
	if allPresent {
		b, ok := all.(bool)
		if !ok {
			details = append(details, detail("bool_type", []string{"body", "all"}, "Input should be a valid boolean", all))
		} else {
			allMembers = b
		}
	}
	dryVal, dryPresent := obj["dry_run"]
	dryRun := false
	if dryPresent {
		b, ok := dryVal.(bool)
		if !ok {
			details = append(details, detail("bool_type", []string{"body", "dry_run"}, "Input should be a valid boolean", dryVal))
		} else {
			dryRun = b
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if allMembers && !p.IsAdmin {
		writeAppError(w, r, locale, apperr.Forbidden("errors.auth.cleanupDevicesAdmin", nil))
		return
	}
	labels, err := a.ownerLabels(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	cutoff := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
	var ownerFilter *int64
	if !allMembers {
		o := p.OwnerID()
		ownerFilter = &o
	}
	items := []deviceCleanupItem{}
	var removeLogin []int64
	var removeJellyfin []int64

	loginQuery := "SELECT id, member_id, name, created_at, last_seen_at FROM login_device"
	var args []any
	if ownerFilter != nil {
		loginQuery += " WHERE member_id = ?"
		args = append(args, *ownerFilter)
	}
	rows, err := a.DB.SQL.QueryContext(ctx, loginQuery, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	now := time.Now().UTC()
	for rows.Next() {
		var id, memberID int64
		var name, createdAt string
		var lastSeen sql.NullString
		if err := rows.Scan(&id, &memberID, &name, &createdAt, &lastSeen); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		if p.Device != nil && p.Device.ID == id {
			continue
		}
		ref := createdAt
		if lastSeen.Valid && lastSeen.String != "" {
			ref = lastSeen.String
		}
		t, err := settings.ParseDBTime(ref)
		if err != nil || !t.Before(cutoff) || t.After(now) {
			continue
		}
		_, nick := ownerLabelsFor(labels, memberID, locale)
		items = append(items, deviceCleanupItem{ID: "ld-" + strconv.FormatInt(id, 10), Name: name, OwnerNickname: nick})
		removeLogin = append(removeLogin, id)
	}
	_ = rows.Close()

	jfQuery := "SELECT id, member_id, device_name, client, created_at, last_seen_at FROM jellyfin_device"
	args = nil
	if ownerFilter != nil {
		jfQuery += " WHERE member_id = ?"
		args = append(args, *ownerFilter)
	}
	jrows, err := a.DB.SQL.QueryContext(ctx, jfQuery, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for jrows.Next() {
		var id, memberID int64
		var deviceName, client, createdAt string
		var lastSeen sql.NullString
		if err := jrows.Scan(&id, &memberID, &deviceName, &client, &createdAt, &lastSeen); err != nil {
			_ = jrows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		ref := createdAt
		if lastSeen.Valid && lastSeen.String != "" {
			ref = lastSeen.String
		}
		t, err := settings.ParseDBTime(ref)
		if err != nil || !t.Before(cutoff) || t.After(now) {
			continue
		}
		name := deviceName
		if name == "" {
			name = client
		}
		_, nick := ownerLabelsFor(labels, memberID, locale)
		items = append(items, deviceCleanupItem{ID: "jf-" + strconv.FormatInt(id, 10), Name: name, OwnerNickname: nick})
		removeJellyfin = append(removeJellyfin, id)
	}
	_ = jrows.Close()

	if !dryRun {
		for _, id := range removeLogin {
			if _, err := a.DB.SQL.ExecContext(ctx, "DELETE FROM login_device WHERE id = ?", id); err != nil {
				writeAppError(w, r, locale, err)
				return
			}
			if a.workers != nil {
				a.workers.disconnectDevice(id, "errors.workers.deviceRevoked")
			}
		}
		for _, id := range removeJellyfin {
			if _, err := a.DB.SQL.ExecContext(ctx, "DELETE FROM jellyfin_device WHERE id = ?", id); err != nil {
				writeAppError(w, r, locale, err)
				return
			}
		}
	}
	hasDevices := "no"
	if len(items) > 0 {
		hasDevices = "yes"
	}
	msg := i18n.T(locale, "auth.status.devicesCleaned", map[string]any{
		"hasDevices": hasDevices, "count": len(items), "days": int(days),
	})
	writeOK(w, deviceCleanupView{Devices: items}, msg)
}
