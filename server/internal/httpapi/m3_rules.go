package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const ruleSetDefaultNameKey = "subscription.rules.defaultName"
const ruleSetDefaultSpec = `{"resolutions":["2160p","1080p"],"min_seeders":1}`

func (a *App) registerRuleSetRoutes(r chi.Router) {
	r.Get("/api/v1/rule-sets", a.handleRuleSetsList)
	r.Post("/api/v1/rule-sets", a.handleRuleSetCreate)
	r.Put("/api/v1/rule-sets/{rule_set_id}", a.handleRuleSetUpdate)
	r.Post("/api/v1/rule-sets/{rule_set_id}/default", a.handleRuleSetSetDefault)
	r.Delete("/api/v1/rule-sets/{rule_set_id}", a.handleRuleSetDelete)
}

type ruleSetRow struct {
	ID         int64
	Name       string
	NameKey    sql.NullString
	IsDefault  bool
	Spec       string
	MatchRules string
	CreatedAt  string
	UpdatedAt  string
}

func scanRuleSet(scanner interface{ Scan(...any) error }) (*ruleSetRow, error) {
	var r ruleSetRow
	var isDefault int64
	err := scanner.Scan(&r.ID, &r.Name, &r.NameKey, &isDefault, &r.Spec, &r.MatchRules, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, err
	}
	r.IsDefault = isDefault != 0
	return &r, nil
}

const ruleSetCols = `id, name, name_key, is_default, spec, match_rules, created_at, updated_at`

func (a *App) ensureDefaultRuleSet(ctx context.Context) (*ruleSetRow, error) {
	row, err := scanRuleSet(a.DB.SQL.QueryRowContext(ctx, "SELECT "+ruleSetCols+" FROM rule_set WHERE is_default = 1 ORDER BY id LIMIT 1"))
	if err == nil {
		return row, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	now := settings.FormatDBTime(time.Now().UTC())
	name := i18n.T("zh-Hans", ruleSetDefaultNameKey, nil)
	res, err := a.DB.SQL.ExecContext(ctx, `INSERT INTO rule_set
		(created_at, updated_at, name, is_default, spec, match_rules, name_key) VALUES (?,?,?,?,?,?,?)`,
		now, now, name, 1, ruleSetDefaultSpec, "[]", ruleSetDefaultNameKey)
	if err != nil {
		// Another request may have seeded the default concurrently.
		row, rerr := scanRuleSet(a.DB.SQL.QueryRowContext(ctx, "SELECT "+ruleSetCols+" FROM rule_set WHERE is_default = 1 ORDER BY id LIMIT 1"))
		if rerr == nil {
			return row, nil
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return a.getRuleSet(ctx, id)
}

func (a *App) getRuleSet(ctx context.Context, id int64) (*ruleSetRow, error) {
	row, err := scanRuleSet(a.DB.SQL.QueryRowContext(ctx, "SELECT "+ruleSetCols+" FROM rule_set WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return row, err
}

func (a *App) ruleSetReferenceCount(ctx context.Context, id int64) (int, error) {
	var n int
	err := a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM subscription WHERE rule_set_id = ?", id).Scan(&n)
	return n, err
}

func ruleSetDisplayName(locale string, row *ruleSetRow) string {
	if row.NameKey.Valid && row.NameKey.String != "" {
		return i18n.T(locale, row.NameKey.String, nil)
	}
	return row.Name
}

func (a *App) ruleSetView(ctx context.Context, row *ruleSetRow, refCount int) map[string]any {
	spec := map[string]any{}
	if strings.TrimSpace(row.Spec) != "" {
		_ = json.Unmarshal([]byte(row.Spec), &spec)
	}
	matchRules := []any{}
	if strings.TrimSpace(row.MatchRules) != "" {
		_ = json.Unmarshal([]byte(row.MatchRules), &matchRules)
	}
	var nameKey any
	if row.NameKey.Valid && row.NameKey.String != "" {
		nameKey = row.NameKey.String
	}
	return map[string]any{
		"id": row.ID, "name": row.Name, "name_key": nameKey, "is_default": row.IsDefault,
		"spec": spec, "match_rules": matchRules, "reference_count": refCount,
	}
}

func (a *App) handleRuleSetsList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	if _, err := a.ensureDefaultRuleSet(ctx); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT "+ruleSetCols+" FROM rule_set ORDER BY id")
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = rows.Close() }()
	var list []*ruleSetRow
	for rows.Next() {
		row, err := scanRuleSet(rows)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, row := range list {
		refs, err := a.ruleSetReferenceCount(ctx, row.ID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		out = append(out, a.ruleSetView(ctx, row, refs))
	}
	writeOK(w, out, "")
}

func decodeJSONNumberInt(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		n, err := x.Int64()
		if err == nil {
			return n, true
		}
		f, err := x.Float64()
		if err == nil && math.Trunc(f) == f {
			return int64(f), true
		}
		return 0, false
	case float64:
		if math.Trunc(x) == x {
			return int64(x), true
		}
		return 0, false
	case int:
		return int64(x), true
	case int64:
		return x, true
	}
	return 0, false
}

var allowedMediaSources = map[string]bool{"remux": true, "blu-ray": true, "web-dl": true, "rip": true, "tv": true}
var allowedHDRLevels = map[string]bool{"DV": true, "HDR10+": true, "HDR10": true, "HLG": true, "SDR": true}
var allowedLadderDims = map[string]bool{"resolution": true, "source": true, "hdr": true, "video_codec": true, "platform": true}
var allowedHDRPolicies = map[string]bool{"any": true, "require": true, "forbid": true}

func ruleSpecInvalid(locale string, detail string) error {
	return apperr.BadRequest("errors.ruleSets.invalidSpec", map[string]any{"error": detail})
}

func stringListField(obj map[string]any, key string) ([]string, bool, error) {
	raw, ok := obj[key]
	if !ok || raw == nil {
		return nil, false, nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, true, fmt.Errorf("%s should be a list", key)
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok {
			return nil, true, fmt.Errorf("%s should be a list of strings", key)
		}
		out = append(out, s)
	}
	return out, true, nil
}

// normalizeRuleSetSpec mirrors RuleSetSpec.model_validate(...).model_dump(exclude_defaults=True).
func normalizeRuleSetSpec(locale string, obj map[string]any) (map[string]any, error) {
	if obj == nil {
		return map[string]any{}, nil
	}
	out := map[string]any{}
	listFields := []string{
		"resolutions", "media_sources", "video_codecs", "platforms", "platforms_block",
		"release_groups_allow", "release_groups_block", "hdr_levels", "hdr_block",
		"subtitle_languages_require", "audio_languages_require", "upgrade_ladder", "sites", "sites_block",
	}
	lists := map[string][]string{}
	for _, key := range listFields {
		vals, present, err := stringListField(obj, key)
		if err != nil {
			return nil, ruleSpecInvalid(locale, err.Error())
		}
		if !present {
			continue
		}
		lists[key] = vals
	}
	// Normalize media sources.
	if vals, ok := lists["media_sources"]; ok {
		seen := []string{}
		dedupe := map[string]bool{}
		for _, v := range vals {
			key := strings.ToLower(v)
			if allowedMediaSources[key] && !dedupe[key] {
				dedupe[key] = true
				seen = append(seen, key)
			}
		}
		lists["media_sources"] = seen
	}
	// Normalize HDR levels and blocks.
	normHDR := func(vals []string, allowP5 bool) []string {
		seen := []string{}
		dedupe := map[string]bool{}
		for _, v := range vals {
			key := strings.ToUpper(v)
			if key == "HDR" {
				key = "HDR10"
			}
			if key == "DV P5" || key == "DV-P5" || key == "DV_P5" {
				if !allowP5 {
					continue
				}
				key = "DV P5"
			}
			if (allowedHDRLevels[key] || key == "DV P5") && !dedupe[key] {
				dedupe[key] = true
				seen = append(seen, key)
			}
		}
		return seen
	}
	if vals, ok := lists["hdr_levels"]; ok {
		lists["hdr_levels"] = normHDR(vals, false)
	}
	if vals, ok := lists["hdr_block"]; ok {
		lists["hdr_block"] = normHDR(vals, true)
	}
	if vals, ok := lists["upgrade_ladder"]; ok {
		seen := []string{}
		dedupe := map[string]bool{}
		for _, v := range vals {
			if allowedLadderDims[v] && !dedupe[v] {
				dedupe[v] = true
				seen = append(seen, v)
			}
		}
		if len(seen) == 0 {
			seen = []string{"resolution", "source"}
		}
		lists["upgrade_ladder"] = seen
	}
	for _, key := range listFields {
		vals, ok := lists[key]
		if !ok {
			continue
		}
		if len(vals) > 0 {
			arr := make([]any, len(vals))
			for i, v := range vals {
				arr[i] = v
			}
			out[key] = arr
		}
	}
	boolFields := []string{"free_only", "exclude_hr", "upgrade_keep_old"}
	for _, key := range boolFields {
		raw, ok := obj[key]
		if !ok || raw == nil {
			continue
		}
		b, ok := raw.(bool)
		if !ok {
			return nil, ruleSpecInvalid(locale, fmt.Sprintf("%s should be a boolean", key))
		}
		if b {
			out[key] = true
		}
	}
	for _, key := range []string{"min_seeders", "size_min_mb", "size_max_mb"} {
		raw, ok := obj[key]
		if !ok || raw == nil {
			continue
		}
		n, ok := decodeJSONNumberInt(raw)
		if !ok {
			return nil, ruleSpecInvalid(locale, fmt.Sprintf("%s should be an integer", key))
		}
		out[key] = n
	}
	for _, key := range []string{"hdr", "dv"} {
		raw, ok := obj[key]
		if !ok || raw == nil {
			continue
		}
		s, ok := raw.(string)
		if !ok || !allowedHDRPolicies[s] {
			return nil, ruleSpecInvalid(locale, fmt.Sprintf("%s should be any/require/forbid", key))
		}
		if s != "any" {
			out[key] = s
		}
	}
	if raw, ok := obj["hr_unknown_policy"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok || (s != "lenient" && s != "strict") {
			return nil, ruleSpecInvalid(locale, "hr_unknown_policy should be lenient or strict")
		}
		if s != "lenient" {
			out["hr_unknown_policy"] = s
		}
	}
	if raw, ok := obj["upgrade_source"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok || (s != "web-dl" && s != "blu-ray" && s != "remux") {
			return nil, ruleSpecInvalid(locale, "upgrade_source should be web-dl/blu-ray/remux")
		}
		out["upgrade_source"] = s
	}
	if raw, ok := obj["cutoff_resolution"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return nil, ruleSpecInvalid(locale, "cutoff_resolution should be a string")
		}
		if strings.TrimSpace(s) != "" {
			out["cutoff_resolution"] = s
		}
	}
	// Upgrade target must be accepted by the rule set itself.
	if cutoff, ok := out["cutoff_resolution"].(string); ok {
		if res, ok := out["resolutions"].([]any); ok && len(res) > 0 {
			found := false
			for _, r := range res {
				if strings.EqualFold(r.(string), cutoff) {
					found = true
				}
			}
			if !found {
				return nil, ruleSpecInvalid(locale, fmt.Sprintf("洗版目标分辨率 %s 不在允许的分辨率列表中", cutoff))
			}
		}
	}
	if src, ok := out["upgrade_source"].(string); ok {
		if ms, ok := out["media_sources"].([]any); ok && len(ms) > 0 {
			found := false
			for _, m := range ms {
				if m.(string) == src {
					found = true
				}
			}
			if !found {
				return nil, ruleSpecInvalid(locale, fmt.Sprintf("洗版目标片源 %s 不在允许的片源列表中", src))
			}
		}
	}
	return out, nil
}

func scopeRef(locale string) string {
	return i18n.T(locale, "library.scope.applicability", nil)
}

func validateScopeRules(locale string, raw any) ([]any, error) {
	if raw == nil {
		return []any{}, nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, apperr.BadRequest("errors.ruleSets.scopeListRequired", nil)
	}
	if len(arr) == 0 {
		return []any{}, nil
	}
	var kindRule map[string]any
	hasKind := false
	for _, item := range arr {
		rule, ok := item.(map[string]any)
		if !ok {
			return nil, apperr.BadRequest("errors.ruleSets.scopeListRequired", nil)
		}
		if fld, _ := rule["field"].(string); fld == "kind" {
			if hasKind {
				return nil, apperr.BadRequest("errors.ruleSets.scopeFieldDuplicate", nil)
			}
			hasKind = true
			kindRule = rule
		}
	}
	cleaned := []any{}
	if hasKind {
		op, _ := kindRule["op"].(string)
		if op == "" {
			op = "any_of"
		}
		if op != "any_of" {
			return nil, apperr.BadRequest("errors.ruleSets.scopeOperator", nil)
		}
		values, ok := kindRule["values"].([]any)
		if !ok || len(values) == 0 {
			return nil, apperr.BadRequest("errors.ruleSets.scopeKindRequired", nil)
		}
		kindSet := map[string]bool{}
		for _, v := range values {
			s, ok := v.(string)
			if !ok || (s != "movie" && s != "tv") {
				return nil, apperr.BadRequest("errors.ruleSets.scopeKindInvalid", nil)
			}
			kindSet[s] = true
		}
		if len(kindSet) == 2 {
			// Both kinds = no type restriction; drop to keep specificity honest.
		} else {
			kinds := make([]any, 0, len(kindSet))
			for _, k := range []string{"movie", "tv"} {
				if kindSet[k] {
					kinds = append(kinds, k)
				}
			}
			cleaned = append(cleaned, map[string]any{"field": "kind", "op": "any_of", "values": kinds})
		}
	}
	// Validate remaining library-scope conditions.
	seenFields := map[string]bool{}
	scope := scopeRef(locale)
	for _, item := range arr {
		rule, _ := item.(map[string]any)
		fld, _ := rule["field"].(string)
		if fld == "kind" {
			continue
		}
		if fld != "genres" && fld != "origin_countries" {
			return nil, apperr.BadRequest("errors.library.scopeFieldUnsupported", map[string]any{"scope": scope, "field": fld})
		}
		op, _ := rule["op"].(string)
		if op == "" {
			op = "any_of"
		}
		if op != "any_of" {
			return nil, apperr.BadRequest("errors.library.scopeOperatorUnsupported", map[string]any{"scope": scope})
		}
		values, ok := rule["values"].([]any)
		if !ok || len(values) == 0 {
			fieldLabelKey := "library.scope.genre"
			if fld == "origin_countries" {
				fieldLabelKey = "library.scope.region"
			}
			return nil, apperr.BadRequest("errors.library.scopeValueRequired", map[string]any{
				"scope": scope, "field": i18n.T(locale, fieldLabelKey, nil),
			})
		}
		var cleanedVals []any
		if fld == "genres" {
			seen := map[int64]bool{}
			var ids []int64
			for _, v := range values {
				n, ok := decodeJSONNumberInt(v)
				if !ok {
					return nil, apperr.BadRequest("errors.library.scopeGenreInvalid", nil)
				}
				if !seen[n] {
					seen[n] = true
					ids = append(ids, n)
				}
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			for _, id := range ids {
				cleanedVals = append(cleanedVals, id)
			}
		} else {
			seen := map[string]bool{}
			var codes []string
			for _, v := range values {
				s, ok := v.(string)
				if !ok || strings.TrimSpace(s) == "" {
					return nil, apperr.BadRequest("errors.library.scopeRegionInvalid", nil)
				}
				code := strings.ToUpper(strings.TrimSpace(s))
				if !seen[code] {
					seen[code] = true
					codes = append(codes, code)
				}
			}
			sort.Strings(codes)
			for _, c := range codes {
				cleanedVals = append(cleanedVals, c)
			}
		}
		if seenFields[fld] {
			return nil, apperr.BadRequest("errors.library.scopeFieldDuplicate", map[string]any{"scope": scope})
		}
		seenFields[fld] = true
		cleaned = append(cleaned, map[string]any{"field": fld, "op": "any_of", "values": cleanedVals})
	}
	return cleaned, nil
}

func (a *App) handleRuleSetCreate(w http.ResponseWriter, r *http.Request) {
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
	name, _ := obj["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.ruleSets.nameRequired", nil))
		return
	}
	specRaw, _ := obj["spec"].(map[string]any)
	spec, err := normalizeRuleSetSpec(locale, specRaw)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	matchRaw, present := obj["match_rules"]
	if !present {
		matchRaw = nil
	}
	scope, err := validateScopeRules(locale, matchRaw)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	// Name uniqueness (case-sensitive, matching SQLite unique index).
	var existing int64
	if err := a.DB.SQL.QueryRowContext(ctx, "SELECT id FROM rule_set WHERE name = ?", name).Scan(&existing); err == nil {
		writeAppError(w, r, locale, apperr.Conflict("errors.ruleSets.nameInUse", map[string]any{"name": name}))
		return
	}
	specJSON, _ := json.Marshal(spec)
	scopeJSON, _ := json.Marshal(scope)
	now := settings.FormatDBTime(time.Now().UTC())
	res, err := a.DB.SQL.ExecContext(ctx, `INSERT INTO rule_set
		(created_at, updated_at, name, is_default, spec, match_rules) VALUES (?,?,?,?,?,?)`,
		now, now, name, 0, string(specJSON), string(scopeJSON))
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			writeAppError(w, r, locale, apperr.Conflict("errors.ruleSets.nameInUse", map[string]any{"name": name}))
			return
		}
		writeAppError(w, r, locale, err)
		return
	}
	id, _ := res.LastInsertId()
	row, err := a.getRuleSet(ctx, id)
	if err != nil || row == nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, a.ruleSetView(ctx, row, 0), i18n.T(locale, "subscription.rules.created", nil))
}

func (a *App) handleRuleSetUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "rule_set_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.ruleSets.missing", map[string]any{"id": chi.URLParam(r, "rule_set_id")}))
		return
	}
	row, err := a.getRuleSet(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.ruleSets.missing", map[string]any{"id": id}))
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
	name, _ := obj["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		name = row.Name
	}
	specRaw, _ := obj["spec"].(map[string]any)
	spec, err := normalizeRuleSetSpec(locale, specRaw)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	scopeJSON := row.MatchRules
	if raw, present := obj["match_rules"]; present && raw != nil {
		scope, err := validateScopeRules(locale, raw)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		b, _ := json.Marshal(scope)
		scopeJSON = string(b)
	}
	var dup int64
	if err := a.DB.SQL.QueryRowContext(ctx, "SELECT id FROM rule_set WHERE name = ? AND id != ?", name, id).Scan(&dup); err == nil {
		writeAppError(w, r, locale, apperr.Conflict("errors.ruleSets.nameInUse", map[string]any{"name": name}))
		return
	}
	nameKey := any(row.NameKey.String)
	if !row.NameKey.Valid || row.NameKey.String == "" {
		nameKey = nil
	}
	if name != row.Name {
		nameKey = nil
	}
	specJSON, _ := json.Marshal(spec)
	now := settings.FormatDBTime(time.Now().UTC())
	if _, err := a.DB.SQL.ExecContext(ctx, `UPDATE rule_set SET updated_at=?, name=?, name_key=?, spec=?, match_rules=? WHERE id=?`,
		now, name, nameKey, string(specJSON), scopeJSON, id); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			writeAppError(w, r, locale, apperr.Conflict("errors.ruleSets.nameInUse", map[string]any{"name": name}))
			return
		}
		writeAppError(w, r, locale, err)
		return
	}
	updated, err := a.getRuleSet(ctx, id)
	if err != nil || updated == nil {
		writeAppError(w, r, locale, err)
		return
	}
	refs, _ := a.ruleSetReferenceCount(ctx, id)
	writeOK(w, a.ruleSetView(ctx, updated, refs), i18n.T(locale, "subscription.rules.updated", nil))
}

func (a *App) handleRuleSetSetDefault(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "rule_set_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.ruleSets.missing", map[string]any{"id": chi.URLParam(r, "rule_set_id")}))
		return
	}
	row, err := a.getRuleSet(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.ruleSets.missing", map[string]any{"id": id}))
		return
	}
	if !row.IsDefault {
		tx, err := a.DB.SQL.BeginTx(ctx, nil)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		now := settings.FormatDBTime(time.Now().UTC())
		if _, err := tx.ExecContext(ctx, "UPDATE rule_set SET is_default=0, updated_at=? WHERE is_default=1", now); err != nil {
			_ = tx.Rollback()
			writeAppError(w, r, locale, err)
			return
		}
		if _, err := tx.ExecContext(ctx, "UPDATE rule_set SET is_default=1, updated_at=? WHERE id=?", now, id); err != nil {
			_ = tx.Rollback()
			writeAppError(w, r, locale, err)
			return
		}
		if err := tx.Commit(); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		row, _ = a.getRuleSet(ctx, id)
	}
	refs, _ := a.ruleSetReferenceCount(ctx, id)
	msg := i18n.T(locale, "subscription.rules.defaultSaved", map[string]any{"name": ruleSetDisplayName(locale, row)})
	writeOK(w, a.ruleSetView(ctx, row, refs), msg)
}

func (a *App) handleRuleSetDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "rule_set_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.ruleSets.missing", map[string]any{"id": chi.URLParam(r, "rule_set_id")}))
		return
	}
	row, err := a.getRuleSet(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.ruleSets.missing", map[string]any{"id": id}))
		return
	}
	if row.IsDefault {
		writeAppError(w, r, locale, apperr.BadRequest("errors.ruleSets.defaultDelete", nil))
		return
	}
	refs, err := a.ruleSetReferenceCount(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if refs > 0 {
		writeAppError(w, r, locale, apperr.Conflict("errors.ruleSets.inUse", map[string]any{"name": ruleSetDisplayName(locale, row), "count": refs}))
		return
	}
	if _, err := a.DB.SQL.ExecContext(ctx, "DELETE FROM rule_set WHERE id = ?", id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{}, i18n.T(locale, "subscription.rules.deleted", nil))
}
