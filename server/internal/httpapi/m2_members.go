package httpapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

func (a *App) registerMemberWriteRoutes(r chi.Router) {
	r.Post("/api/v1/members", a.handleMemberCreate)
	r.Put("/api/v1/members/{member_id}", a.handleMemberUpdate)
	r.Delete("/api/v1/members/{member_id}", a.handleMemberDelete)
	r.Put("/api/v1/members/{member_id}/status", a.handleMemberStatus)
	r.Post("/api/v1/members/{member_id}/reset-password", a.handleMemberResetPassword)
	r.Post("/api/v1/members/{member_id}/sign-out", a.handleMemberSignOut)
	r.Get("/api/v1/members/{member_id}/avatar", a.handleMemberAvatar)
}

func (a *App) loadMemberView(w http.ResponseWriter, r *http.Request, id int64) (*memberView, bool) {
	v, err := a.memberView(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, localeFrom(r), apperr.NotFound("errors.members.missing", nil))
		return nil, false
	}
	if err != nil {
		writeAppError(w, r, localeFrom(r), err)
		return nil, false
	}
	return v, true
}

func (a *App) handleMemberCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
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
	strField := func(name string, required bool, minLen, maxLen int, def string) string {
		v, present := obj[name]
		if !present {
			if required {
				details = append(details, detail("missing", []string{"body", name}, "Field required", nil))
			}
			return def
		}
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", name}, "Input should be a valid string", v))
			return def
		}
		n := utf8.RuneCountInString(s)
		if n < minLen {
			details = append(details, detail("string_too_short", []string{"body", name}, "String should have at least "+strconv.Itoa(minLen)+" characters", s))
		}
		if maxLen > 0 && n > maxLen {
			details = append(details, detail("string_too_long", []string{"body", name}, "String should have at most "+strconv.Itoa(maxLen)+" characters", s))
		}
		return s
	}
	username := strings.TrimSpace(strField("username", true, 3, 32, ""))
	password := strField("password", true, 8, 128, "")
	nickname := strings.TrimSpace(strField("nickname", false, 0, 32, ""))
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	admin, err := a.Store.GetAdmin(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if strings.EqualFold(strings.TrimSpace(admin.Username), username) {
		writeAppError(w, r, locale, apperr.Conflict("errors.members.adminNameInUse", nil))
		return
	}
	var existing int
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM member WHERE lower(username) = lower(?)", username).Scan(&existing)
	if existing > 0 {
		writeAppError(w, r, locale, apperr.Conflict("errors.members.usernameInUse", nil))
		return
	}
	hash, err := cryptox.HashPassword(password)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	now := formatDBNow()
	res, err := a.DB.SQL.ExecContext(ctx, `
INSERT INTO member (created_at, updated_at, username, password_hash, nickname, avatar_path, status, token_version,
  last_login_at, allow_subscribe, allow_search, allow_direct_download, all_libraries, all_sites, ui_prefs,
  content_age_limit, allow_unrated, allow_video_download, last_locale)
VALUES (?,?,?,?,?,NULL,'active',0,NULL,1,0,0,1,1,NULL,NULL,0,1,NULL)`,
		now, now, username, hash, nickname)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	id, _ := res.LastInsertId()
	v, ok := a.loadMemberView(w, r, id)
	if !ok {
		return
	}
	writeOK(w, v, i18n.T(locale, "settings.members.created", nil))
}

func formatDBNow() string { return time.Now().UTC().Format("2006-01-02 15:04:05.000000") }

func parseOptionalBool(obj map[string]any, key string, details *[]map[string]any) (bool, bool) {
	v, present := obj[key]
	if !present || v == nil {
		return false, false
	}
	b, ok := v.(bool)
	if !ok {
		*details = append(*details, detail("bool_type", []string{"body", key}, "Input should be a valid boolean", v))
		return false, false
	}
	return b, true
}

func parseOptionalIntList(obj map[string]any, key string, details *[]map[string]any) ([]int64, bool) {
	v, present := obj[key]
	if !present || v == nil {
		return nil, false
	}
	arr, ok := v.([]any)
	if !ok {
		*details = append(*details, detail("list_type", []string{"body", key}, "Input should be a valid list", v))
		return nil, false
	}
	out := make([]int64, 0, len(arr))
	for i, item := range arr {
		n, ok := jsonArgInt64(map[string]any{"v": item}, "v")
		if !ok {
			*details = append(*details, detail("int_parsing", []string{"body", key, strconv.Itoa(i)}, "Input should be a valid integer", item))
			continue
		}
		out = append(out, n)
	}
	return out, true
}

func parseOptionalStringList(obj map[string]any, key string, details *[]map[string]any) ([]string, bool) {
	v, present := obj[key]
	if !present || v == nil {
		return nil, false
	}
	arr, ok := v.([]any)
	if !ok {
		*details = append(*details, detail("list_type", []string{"body", key}, "Input should be a valid list", v))
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok {
			*details = append(*details, detail("string_type", []string{"body", key}, "Input should be a valid string", item))
			continue
		}
		out = append(out, s)
	}
	return out, true
}

func (a *App) handleMemberUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "member_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.members.missing", nil))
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
	var sets []string
	var args []any
	if v, present := obj["nickname"]; present {
		if v == nil {
			// null means no change
		} else if s, ok := v.(string); !ok {
			details = append(details, detail("string_type", []string{"body", "nickname"}, "Input should be a valid string", v))
		} else {
			if utf8.RuneCountInString(s) > 32 {
				details = append(details, detail("string_too_long", []string{"body", "nickname"}, "String should have at most 32 characters", s))
			}
			sets = append(sets, "nickname = ?")
			args = append(args, strings.TrimSpace(s))
		}
	}
	boolFields := []string{"allow_subscribe", "allow_search", "allow_direct_download", "allow_video_download", "all_libraries", "all_sites", "allow_unrated"}
	for _, f := range boolFields {
		if b, ok := parseOptionalBool(obj, f, &details); ok {
			sets = append(sets, f+" = ?")
			args = append(args, b)
		}
	}
	var libraryIDs []int64
	libProvided := false
	if v, exists := obj["library_ids"]; exists && v != nil {
		ids, ok := parseOptionalIntList(obj, "library_ids", &details)
		if ok {
			libraryIDs = ids
			libProvided = true
		}
	}
	var siteIDs []string
	siteProvided := false
	if v, exists := obj["site_ids"]; exists && v != nil {
		ids, ok := parseOptionalStringList(obj, "site_ids", &details)
		if ok {
			siteIDs = ids
			siteProvided = true
		}
	}
	if v, exists := obj["content_age_limit"]; exists && v != nil {
		n, ok := jsonArgInt64(obj, "content_age_limit")
		if !ok || n < -1 || n > 21 {
			details = append(details, detail("int_parsing", []string{"body", "content_age_limit"}, "Input should be between -1 and 21", v))
		} else {
			if n < 0 {
				sets = append(sets, "content_age_limit = NULL")
			} else {
				sets = append(sets, "content_age_limit = ?")
				args = append(args, int(n))
			}
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if _, err := a.Auth.GetMember(ctx, id); errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.members.missing", nil))
		return
	} else if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if libProvided {
		var unknown []int64
		for _, lid := range libraryIDs {
			var exists int
			_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM library WHERE id = ?", lid).Scan(&exists)
			if exists == 0 {
				unknown = append(unknown, lid)
			}
		}
		if len(unknown) > 0 {
			writeAppError(w, r, locale, apperr.BadRequest("errors.members.libraryMissing", map[string]any{"id": unknown}))
			return
		}
	}
	tx, err := a.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	sets = append(sets, "updated_at = ?")
	args = append(args, formatDBNow(), id)
	if _, err := tx.ExecContext(ctx, "UPDATE member SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if libProvided {
		_, _ = tx.ExecContext(ctx, "DELETE FROM member_library_access WHERE member_id = ?", id)
		for _, lid := range libraryIDs {
			_, _ = tx.ExecContext(ctx, "INSERT OR IGNORE INTO member_library_access (created_at, updated_at, member_id, library_id) VALUES (?,?,?,?)", formatDBNow(), formatDBNow(), id, lid)
		}
	}
	if siteProvided {
		_, _ = tx.ExecContext(ctx, "DELETE FROM member_site_access WHERE member_id = ?", id)
		for _, sid := range siteIDs {
			sid = strings.TrimSpace(sid)
			if sid == "" {
				continue
			}
			_, _ = tx.ExecContext(ctx, "INSERT OR IGNORE INTO member_site_access (created_at, updated_at, member_id, site_id) VALUES (?,?,?,?)", formatDBNow(), formatDBNow(), id, sid)
		}
	}
	if err := tx.Commit(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	v, ok := a.loadMemberView(w, r, id)
	if !ok {
		return
	}
	writeOK(w, v, i18n.T(locale, "settings.members.saved", nil))
}

func (a *App) handleMemberStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "member_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.members.missing", nil))
		return
	}
	body, _ := readBody(r)
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	enabled, has := obj["enabled"].(bool)
	if _, present := obj["enabled"]; !present {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "enabled"}, "Field required", nil)})
		return
	} else if !has {
		validationError(w, r, locale, []map[string]any{detail("bool_type", []string{"body", "enabled"}, "Input should be a valid boolean", obj["enabled"])})
		return
	}
	if _, err := a.Auth.GetMember(ctx, id); errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.members.missing", nil))
		return
	} else if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	status := "active"
	if !enabled {
		status = "disabled"
	}
	var removedDevices []int64
	if !enabled {
		removedDevices = a.loginDeviceIDsForMember(ctx, id)
	}
	tx, err := a.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	now := formatDBNow()
	if _, err := tx.ExecContext(ctx, "UPDATE member SET status = ?, token_version = token_version + 1, updated_at = ? WHERE id = ?", status, now, id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !enabled {
		_, _ = tx.ExecContext(ctx, "DELETE FROM login_device WHERE member_id = ?", id)
		_, _ = tx.ExecContext(ctx, "DELETE FROM jellyfin_device WHERE member_id = ?", id)
	}
	if err := tx.Commit(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	a.disconnectLoginDevices(removedDevices)
	v, ok := a.loadMemberView(w, r, id)
	if !ok {
		return
	}
	msgKey := "settings.members.enabled"
	if !enabled {
		msgKey = "settings.members.disabled"
	}
	writeOK(w, v, i18n.T(locale, msgKey, nil))
}

func (a *App) handleMemberResetPassword(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "member_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.members.missing", nil))
		return
	}
	m, err := a.Auth.GetMember(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.members.missing", nil))
		return
	} else if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	buf := make([]byte, 12)
	_, _ = rand.Read(buf)
	plaintext := base64.RawURLEncoding.EncodeToString(buf)
	hash, err := cryptox.HashPassword(plaintext)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	tx, err := a.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	now := formatDBNow()
	if _, err := tx.ExecContext(ctx, "UPDATE member SET password_hash = ?, token_version = token_version + 1, updated_at = ? WHERE id = ?", hash, now, id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	_, _ = tx.ExecContext(ctx, "DELETE FROM jellyfin_device WHERE member_id = ?", id)
	kinds := []string{}
	for k, spec := range auth.Kinds {
		if spec.Family == "login" {
			kinds = append(kinds, k)
		}
	}
	q := "DELETE FROM login_device WHERE member_id = ?"
	args := []any{id}
	if len(kinds) > 0 {
		q += " AND kind IN (" + placeholdersFor(kinds) + ")"
		for _, k := range kinds {
			args = append(args, k)
		}
	}
	_, _ = tx.ExecContext(ctx, q, args...)
	if err := tx.Commit(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"id": m.ID, "username": m.Username, "password": plaintext}, i18n.T(locale, "settings.members.passwordReset", nil))
}

func (a *App) loginDeviceIDsForMember(ctx context.Context, memberID int64) []int64 {
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT id FROM login_device WHERE member_id = ?", memberID)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

func (a *App) disconnectLoginDevices(ids []int64) {
	if a.workers == nil {
		return
	}
	for _, id := range ids {
		a.workers.disconnectDevice(id, "errors.workers.deviceRevoked")
	}
}

func placeholdersFor(in []string) string {
	parts := make([]string, len(in))
	for i := range in {
		parts[i] = "?"
	}
	return strings.Join(parts, ",")
}

func (a *App) handleMemberSignOut(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "member_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.members.missing", nil))
		return
	}
	m, err := a.Auth.GetMember(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.members.missing", nil))
		return
	} else if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	removedDevices := a.loginDeviceIDsForMember(ctx, id)
	tx, err := a.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	var jf, ld int64
	_ = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM jellyfin_device WHERE member_id = ?", id).Scan(&jf)
	_, _ = tx.ExecContext(ctx, "DELETE FROM jellyfin_device WHERE member_id = ?", id)
	res, _ := tx.ExecContext(ctx, "DELETE FROM login_device WHERE member_id = ?", id)
	ld, _ = res.RowsAffected()
	if _, err := tx.ExecContext(ctx, "UPDATE member SET token_version = token_version + 1, updated_at = ? WHERE id = ?", formatDBNow(), id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	a.disconnectLoginDevices(removedDevices)
	count := int(jf + ld)
	nickname := m.Nickname
	if nickname == "" {
		nickname = m.Username
	}
	msg := i18n.T(locale, "settings.members.noActiveDevices", map[string]any{"name": nickname})
	if count > 0 {
		msg = i18n.T(locale, "settings.members.devicesSignedOut", map[string]any{"name": nickname, "count": count})
	}
	v, ok := a.loadMemberView(w, r, id)
	if !ok {
		return
	}
	writeOK(w, v, msg)
}

func (a *App) handleMemberDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "member_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.members.missing", nil))
		return
	}
	if _, err := a.Auth.GetMember(ctx, id); errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.members.missing", nil))
		return
	} else if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if matches, _ := filepath.Glob(filepath.Join(a.Cfg.MediaDir, "avatar-member-"+strconv.FormatInt(id, 10)+".*")); matches != nil {
		for _, p := range matches {
			_ = os.Remove(p)
		}
	}
	a.removeMemberBackdropGallery(id)
	removedDevices := a.loginDeviceIDsForMember(ctx, id)
	tx, err := a.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	_, _ = tx.ExecContext(ctx, "DELETE FROM login_device WHERE member_id = ?", id)
	_, _ = tx.ExecContext(ctx, "DELETE FROM jellyfin_device WHERE member_id = ?", id)
	_, _ = tx.ExecContext(ctx, "DELETE FROM playback_state WHERE member_id = ?", id)
	_, _ = tx.ExecContext(ctx, "DELETE FROM search_history WHERE member_id = ?", id)
	_, _ = tx.ExecContext(ctx, "DELETE FROM tip_event WHERE member_id = ?", id)
	_, _ = tx.ExecContext(ctx, "DELETE FROM tip_record WHERE member_id = ?", id)
	_, _ = tx.ExecContext(ctx, "UPDATE collection SET created_by_member_id = 0 WHERE created_by_member_id = ?", id)
	if _, err := tx.ExecContext(ctx, "DELETE FROM member WHERE id = ?", id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	a.disconnectLoginDevices(removedDevices)
	writeOK(w, nil, i18n.T(locale, "settings.members.deleted", nil))
}

var memberAvatarTypes = map[string]string{
	".jpg": "image/jpeg", ".png": "image/png", ".webp": "image/webp",
	".avif": "image/avif", ".gif": "image/gif",
}

func (a *App) handleMemberAvatar(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "member_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.members.avatarMissing", nil))
		return
	}
	stem := filepath.Join(a.Cfg.MediaDir, "avatar-member-"+strconv.FormatInt(id, 10))
	for _, ext := range []string{".jpg", ".png", ".webp", ".avif", ".gif"} {
		path := stem + ext
		info, err := os.Stat(path)
		if err == nil && !info.IsDir() {
			raw, err := os.ReadFile(path)
			if err != nil {
				writeAppError(w, r, locale, err)
				return
			}
			w.Header().Set("Content-Type", memberAvatarTypes[ext])
			w.Header().Set("Cache-Control", "private, max-age=31536000")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
	}
	writeAppError(w, r, locale, apperr.NotFound("errors.members.avatarMissing", nil))
}
