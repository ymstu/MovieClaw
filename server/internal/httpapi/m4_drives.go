package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const driveReleaseNamespace = "drives.release"

func (a *App) registerM4DrivesRoutes(r chi.Router) {
	r.Get("/api/v1/drives/backends", a.handleDriveBackends)
	r.Get("/api/v1/drives/status", a.handleDriveStatus)
	r.Get("/api/v1/drives/settings", a.handleDriveSettingsGet)
	r.Put("/api/v1/drives/settings", a.handleDriveSettingsSet)
	r.Get("/api/v1/drives/accounts", a.handleDriveAccountsList)
	r.Post("/api/v1/drives/accounts/cookie", a.handleDriveCookieLogin)
	r.Post("/api/v1/drives/accounts/form", a.handleDriveFormLogin)
	r.Patch("/api/v1/drives/accounts/{account_id}", a.handleDriveAccountUpdate)
	r.Delete("/api/v1/drives/accounts/{account_id}", a.handleDriveAccountDelete)
	r.Get("/api/v1/drives/accounts/{account_id}/dirs", a.handleDriveAccountDirs)
	r.Post("/api/v1/drives/accounts/{account_id}/refresh", a.handleDriveAccountRefresh)
	r.Post("/api/v1/drives/logins", a.handleDriveLoginStart)
	r.Get("/api/v1/drives/logins/{login_id}", a.handleDriveLoginStatus)
	r.Delete("/api/v1/drives/logins/{login_id}", a.handleDriveLoginCancel)
}

func (a *App) requireDriveAdmin(w http.ResponseWriter, r *http.Request, locale string) (*auth.Principal, bool) {
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return nil, false
	}
	if !requireAdminPrincipal(w, r, p) {
		return nil, false
	}
	return p, true
}

func (a *App) handleDriveBackends(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
		return
	}
	writeOK(w, []any{}, "success")
}

func (a *App) handleDriveStatus(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
		return
	}
	var count int64
	if err := a.DB.SQL.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM drive_account`).Scan(&count); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"active": false, "accounts": count}, "success")
}

type driveReleaseSetting struct {
	RemoveDownloadTasks bool `json:"remove_download_tasks"`
}

func (a *App) loadDriveReleaseSetting(ctx context.Context) (driveReleaseSetting, error) {
	s := driveReleaseSetting{RemoveDownloadTasks: true}
	raw, ok, err := a.Store.GetRaw(ctx, driveReleaseNamespace)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return s, err
	}
	var stored struct {
		RemoveDownloadTasks *bool `json:"remove_download_tasks"`
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return s, nil
	}
	if stored.RemoveDownloadTasks != nil {
		s.RemoveDownloadTasks = *stored.RemoveDownloadTasks
	}
	return s, nil
}

func (a *App) handleDriveSettingsGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
		return
	}
	cur, err := a.loadDriveReleaseSetting(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, cur, "success")
}

func (a *App) handleDriveSettingsSet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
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
	cur, err := a.loadDriveReleaseSetting(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var details []map[string]any
	update, hasUpdate := parseOptionalBool(obj, "remove_download_tasks", &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if hasUpdate {
		cur.RemoveDownloadTasks = update
		raw, err := pyjson.Spaced(cur)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if err := a.Store.SetRaw(ctx, driveReleaseNamespace, string(raw)); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	writeOK(w, cur, i18n.T(locale, "settings.drives.saved", nil))
}

type driveAccountRow struct {
	ID            int64
	Backend       string
	Name          string
	LoginMethod   string
	LoginDetail   sql.NullString
	Status        string
	StatusMessage sql.NullString
	StatusUntil   sql.NullString
	QPS           sql.NullFloat64
	DailyBudget   sql.NullInt64
	ReadSlots     sql.NullInt64
	VIP           sql.NullString
	QuotaTotal    sql.NullInt64
	QuotaUsed     sql.NullInt64
	ProfileAt     sql.NullString
	CreatedAt     string
}

const driveAccountColumns = `id, backend, name, login_method, login_detail, status, status_message, status_until, qps, daily_budget, read_slots, vip, quota_total, quota_used, profile_at, created_at`

func scanDriveAccount(scanner interface{ Scan(...any) error }) (driveAccountRow, error) {
	var row driveAccountRow
	err := scanner.Scan(&row.ID, &row.Backend, &row.Name, &row.LoginMethod, &row.LoginDetail,
		&row.Status, &row.StatusMessage, &row.StatusUntil, &row.QPS, &row.DailyBudget,
		&row.ReadSlots, &row.VIP, &row.QuotaTotal, &row.QuotaUsed, &row.ProfileAt, &row.CreatedAt)
	return row, err
}

func (a *App) loadDriveAccount(ctx context.Context, id int64) (*driveAccountRow, error) {
	row, err := scanDriveAccount(a.DB.SQL.QueryRowContext(ctx,
		`SELECT `+driveAccountColumns+` FROM drive_account WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func driveNullableString(v sql.NullString) any {
	if !v.Valid {
		return nil
	}
	return v.String
}

func driveNullableAPITime(v sql.NullString) any {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return nil
	}
	t, err := settings.ParseDBTime(v.String)
	if err != nil {
		return nil
	}
	return settings.FormatAPITime(t)
}

func driveNullableInt(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

func (a *App) driveAccountView(locale string, row *driveAccountRow) map[string]any {
	qps := 1.0
	if row.QPS.Valid {
		qps = row.QPS.Float64
	}
	budget := int64(5000)
	if row.DailyBudget.Valid {
		budget = row.DailyBudget.Int64
	}
	slots := int64(2)
	if row.ReadSlots.Valid {
		slots = row.ReadSlots.Int64
	}
	detail := driveNullableString(row.LoginDetail)
	if row.LoginMethod == "cookie" {
		detail = i18n.T(locale, "settings.driveLogin.webLogin", nil)
	}
	createdAt := row.CreatedAt
	if t, err := settings.ParseDBTime(row.CreatedAt); err == nil {
		createdAt = settings.FormatAPITime(t)
	}
	return map[string]any{
		"id":                  row.ID,
		"backend":             row.Backend,
		"backend_title":       row.Backend,
		"backend_available":   false,
		"accent_color":        "",
		"name":                row.Name,
		"login_method":        row.LoginMethod,
		"login_detail":        detail,
		"status":              row.Status,
		"status_message":      driveNullableString(row.StatusMessage),
		"status_until":        driveNullableAPITime(row.StatusUntil),
		"qps":                 qps,
		"daily_budget":        budget,
		"read_slots":          slots,
		"qps_custom":          row.QPS.Valid,
		"daily_budget_custom": row.DailyBudget.Valid,
		"read_slots_custom":   row.ReadSlots.Valid,
		"used_today":          0,
		"vip":                 driveNullableString(row.VIP),
		"quota_total":         driveNullableInt(row.QuotaTotal),
		"quota_used":          driveNullableInt(row.QuotaUsed),
		"profile_at":          driveNullableAPITime(row.ProfileAt),
		"created_at":          createdAt,
	}
}

func (a *App) handleDriveAccountsList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
		return
	}
	rows, err := a.DB.SQL.QueryContext(r.Context(), `SELECT `+driveAccountColumns+` FROM drive_account ORDER BY id`)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = rows.Close() }()
	out := []map[string]any{}
	for rows.Next() {
		row, err := scanDriveAccount(rows)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		out = append(out, a.driveAccountView(locale, &row))
	}
	if err := rows.Err(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, out, "success")
}

func parseDriveOptionalString(obj map[string]any, key string, details *[]map[string]any) (string, bool) {
	v, present := obj[key]
	if !present || v == nil {
		return "", false
	}
	s, ok := v.(string)
	if !ok {
		*details = append(*details, detail("string_type", []string{"body", key}, "Input should be a valid string", v))
		return "", false
	}
	return s, true
}

func parseDriveOptionalFloat(obj map[string]any, key string, details *[]map[string]any) (float64, bool) {
	v, present := obj[key]
	if !present || v == nil {
		return 0, false
	}
	if _, isBool := v.(bool); isBool {
		*details = append(*details, detail("float_parsing", []string{"body", key}, "Input should be a valid number", v))
		return 0, false
	}
	f, ok := jsonArgFloat(v)
	if !ok {
		*details = append(*details, detail("float_parsing", []string{"body", key}, "Input should be a valid number", v))
		return 0, false
	}
	return f, true
}

func parseDriveOptionalInt(obj map[string]any, key string, details *[]map[string]any) (int64, bool) {
	v, present := obj[key]
	if !present || v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil && f == float64(int64(f)) {
			return int64(f), true
		}
	case float64:
		if x == float64(int64(x)) {
			return int64(x), true
		}
	}
	*details = append(*details, detail("int_parsing", []string{"body", key}, "Input should be a valid integer, unable to parse string as an integer", v))
	return 0, false
}

func parseDriveRequiredString(obj map[string]any, key string, details *[]map[string]any) (string, bool) {
	v, present := obj[key]
	if !present {
		*details = append(*details, detail("missing", []string{"body", key}, "Field required", nil))
		return "", false
	}
	s, ok := v.(string)
	if !ok {
		*details = append(*details, detail("string_type", []string{"body", key}, "Input should be a valid string", v))
		return "", false
	}
	return s, true
}

func parseDriveRelogin(obj map[string]any, details *[]map[string]any) {
	v, present := obj["relogin"]
	if !present || v == nil {
		return
	}
	switch x := v.(type) {
	case json.Number:
		if _, err := x.Int64(); err == nil {
			return
		}
	case float64:
		if x == float64(int64(x)) {
			return
		}
	}
	*details = append(*details, detail("int_parsing", []string{"body", "relogin"}, "Input should be a valid integer, unable to parse string as an integer", v))
}

func driveBackendUnavailable(backend string) *apperr.Error {
	return apperr.Conflict("errors.driveLogin.backendUnavailable", map[string]any{"type": backend})
}

func (a *App) handleDriveAccountUpdate(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
		return
	}
	accountID, ok := collectionPathID(w, r, locale, "account_id")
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
	name, hasName := parseDriveOptionalString(obj, "name", &details)
	qps, hasQPS := parseDriveOptionalFloat(obj, "qps", &details)
	budget, hasBudget := parseDriveOptionalInt(obj, "daily_budget", &details)
	slots, hasSlots := parseDriveOptionalInt(obj, "read_slots", &details)
	reset := []string{}
	if v, present := obj["reset"]; present {
		arr, ok := v.([]any)
		if !ok {
			details = append(details, detail("list_type", []string{"body", "reset"}, "Input should be a valid list", v))
		} else {
			for i, item := range arr {
				s, ok := item.(string)
				if !ok {
					details = append(details, detail("string_type", []string{"body", "reset", strconv.Itoa(i)}, "Input should be a valid string", item))
					continue
				}
				reset = append(reset, s)
			}
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	row, err := a.loadDriveAccount(ctx, accountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.drives.accountMissing", nil))
		return
	}
	if hasName {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			writeAppError(w, r, locale, apperr.BadRequest("errors.driveLogin.nameRequired", nil))
			return
		}
		if utf8.RuneCountInString(trimmed) > 60 {
			trimmed = string([]rune(trimmed)[:60])
		}
		row.Name = trimmed
	}
	if hasQPS {
		if qps < 0.1 || qps > 20 {
			writeAppError(w, r, locale, apperr.BadRequest("errors.driveLogin.invalidRate", nil))
			return
		}
		row.QPS = sql.NullFloat64{Float64: qps, Valid: true}
	}
	if hasBudget {
		if budget < 100 || budget > 1_000_000 {
			writeAppError(w, r, locale, apperr.BadRequest("errors.driveLogin.invalidBudget", nil))
			return
		}
		row.DailyBudget = sql.NullInt64{Int64: budget, Valid: true}
	}
	if hasSlots {
		if slots < 1 || slots > 10 {
			writeAppError(w, r, locale, apperr.BadRequest("errors.driveLogin.invalidSlots", nil))
			return
		}
		row.ReadSlots = sql.NullInt64{Int64: slots, Valid: true}
	}
	for _, key := range reset {
		switch key {
		case "qps":
			row.QPS = sql.NullFloat64{}
		case "daily_budget":
			row.DailyBudget = sql.NullInt64{}
		case "read_slots":
			row.ReadSlots = sql.NullInt64{}
		}
	}
	_, err = a.DB.SQL.ExecContext(ctx, `
UPDATE drive_account SET name = ?, qps = ?, daily_budget = ?, read_slots = ?, updated_at = ? WHERE id = ?`,
		row.Name, nullableFloat(row.QPS), nullableInt(row.DailyBudget), nullableInt(row.ReadSlots), formatDBNow(), accountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	updated, err := a.loadDriveAccount(ctx, accountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, a.driveAccountView(locale, updated), i18n.T(locale, "settings.drives.saved", nil))
}

func nullableFloat(v sql.NullFloat64) any {
	if !v.Valid {
		return nil
	}
	return v.Float64
}

func nullableInt(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

func (a *App) handleDriveAccountDelete(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
		return
	}
	accountID, ok := collectionPathID(w, r, locale, "account_id")
	if !ok {
		return
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT l.name FROM library_cloud_folder f LEFT JOIN library l ON l.id = f.library_id
WHERE f.account_id = ? ORDER BY f.id`, accountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	names := []string{}
	seen := map[string]bool{}
	for rows.Next() {
		var name sql.NullString
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		n := ""
		if name.Valid {
			n = name.String
		}
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = rows.Close()
	if len(names) > 0 {
		items := make([]any, len(names))
		for i, n := range names {
			items[i] = n
		}
		writeAppError(w, r, locale, apperr.Conflict("errors.driveLogin.inUse", map[string]any{
			"names": map[string]any{"message_list": items, "separator_key": "errors.driveLogin.librarySeparator"},
		}))
		return
	}
	res, err := a.DB.SQL.ExecContext(ctx, `DELETE FROM drive_account WHERE id = ?`, accountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.drives.accountMissing", nil))
		return
	}
	writeOK(w, map[string]any{"removed": true}, i18n.T(locale, "settings.drives.removed", nil))
}

func (a *App) handleDriveAccountDirs(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
		return
	}
	accountID, ok := collectionPathID(w, r, locale, "account_id")
	if !ok {
		return
	}
	row, err := a.loadDriveAccount(ctx, accountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.drives.accountMissing", nil))
		return
	}
	writeAppError(w, r, locale, driveBackendUnavailable(row.Backend))
}

func (a *App) handleDriveAccountRefresh(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
		return
	}
	accountID, ok := collectionPathID(w, r, locale, "account_id")
	if !ok {
		return
	}
	row, err := a.loadDriveAccount(ctx, accountID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.drives.accountMissing", nil))
		return
	}
	writeAppError(w, r, locale, driveBackendUnavailable(row.Backend))
}

func (a *App) handleDriveCookieLogin(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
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
	backend, _ := parseDriveRequiredString(obj, "backend", &details)
	_, _ = parseDriveRequiredString(obj, "cookie", &details)
	parseDriveRelogin(obj, &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	writeAppError(w, r, locale, driveBackendUnavailable(backend))
}

func (a *App) handleDriveFormLogin(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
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
	backend, _ := parseDriveRequiredString(obj, "backend", &details)
	if v, present := obj["values"]; !present {
		details = append(details, detail("missing", []string{"body", "values"}, "Field required", nil))
	} else if _, ok := v.(map[string]any); !ok {
		details = append(details, detail("dict_type", []string{"body", "values"}, "Input should be a valid dictionary", v))
	}
	parseDriveRelogin(obj, &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	writeAppError(w, r, locale, driveBackendUnavailable(backend))
}

func (a *App) handleDriveLoginStart(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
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
	backend, _ := parseDriveRequiredString(obj, "backend", &details)
	if v, present := obj["options"]; present {
		if m, ok := v.(map[string]any); !ok {
			details = append(details, detail("dict_type", []string{"body", "options"}, "Input should be a valid dictionary", v))
		} else {
			for k, item := range m {
				if _, ok := item.(string); !ok {
					details = append(details, detail("string_type", []string{"body", "options", k}, "Input should be a valid string", item))
				}
			}
		}
	}
	parseDriveRelogin(obj, &details)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	writeAppError(w, r, locale, driveBackendUnavailable(backend))
}

func (a *App) handleDriveLoginStatus(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
		return
	}
	writeAppError(w, r, locale, apperr.NotFound("errors.drives.loginExpired", nil))
}

func (a *App) handleDriveLoginCancel(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireDriveAdmin(w, r, locale); !ok {
		return
	}
	writeOK(w, map[string]any{"cancelled": true}, "success")
}
