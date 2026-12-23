package library

import (
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

// Stored message rendering: ledger JSON keeps a Chinese rollback value next to
// its message_key, and responses render it in the reader's language. Ported
// from i18n/stored.py (localize_fields / stored_message).

// localizedFieldNames are the fields i18n.stored.localize_fields rewrites.
var localizedFieldNames = []string{
	"message", "label", "title", "reason", "source_desc", "error", "detail",
	"route_reason", "rule_set_reason", "warning",
}

// LocalizeStoredFields renders the marked fields of a stored snapshot in the
// reader's language. It never mutates the input.
func LocalizeStoredFields(locale string, value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	out := make(map[string]any, len(value))
	for k, v := range value {
		out[k] = v
	}
	for _, field := range localizedFieldNames {
		text, ok := value[field].(string)
		if !ok {
			continue
		}
		key, _ := value[field+"_key"].(string)
		if key == "" && field != "message" {
			continue
		}
		params := map[string]any{}
		if raw, ok := value[field+"_params"].(map[string]any); ok {
			params = raw
		} else if raw, ok := value["message_params"].(map[string]any); ok {
			params = raw
		}
		if key != "" {
			out[field] = i18n.T(locale, key, params)
			continue
		}
		if legacyKey, ok := legacyMessageKey(text); ok {
			out[field] = i18n.T(locale, legacyKey, nil)
		}
	}
	return out
}

// LocalizeOptionalText renders one stored message reference, if any. A legacy
// plain Chinese sentence is reverse-looked-up so old rows follow the reader too.
func LocalizeOptionalText(locale string, value *string) *string {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil
	}
	if key, ok := legacyMessageKey(*value); ok {
		rendered := i18n.T(locale, key, nil)
		return &rendered
	}
	return value
}

// LocalizeStoredField renders one named field of a stored JSON object.
func LocalizeStoredField(locale string, value map[string]any, field string) *string {
	if value == nil {
		return nil
	}
	text, _ := value[field].(string)
	key, _ := value[field+"_key"].(string)
	if key != "" {
		params := map[string]any{}
		if raw, ok := value[field+"_params"].(map[string]any); ok {
			params = raw
		} else if raw, ok := value["message_params"].(map[string]any); ok {
			params = raw
		}
		rendered := i18n.T(locale, key, params)
		return &rendered
	}
	if text == "" {
		return nil
	}
	if legacyKey, ok := legacyMessageKey(text); ok {
		rendered := i18n.T(locale, legacyKey, nil)
		return &rendered
	}
	return &text
}
