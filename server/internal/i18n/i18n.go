// Package i18n embeds the server locale catalogs, negotiates the request
// locale and renders the ICU message subset used by the API.
package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

//go:embed locales/*/*.json
var localeFS embed.FS

// SupportedLocales lists the locales embedded under locales/.
var SupportedLocales = []string{"zh-Hans", "en", "de", "es"}

var localeRe = regexp.MustCompile(`(?i)^(zh|en|de|es)(?:-[a-z0-9]{1,8})*$`)
var qualityRe = regexp.MustCompile(`^(?:0(?:\.\d{0,3})?|1(?:\.0{0,3})?)$`)

// NormalizeLocale maps any supported language tag to its server locale.
func NormalizeLocale(value string) (string, bool) {
	m := localeRe.FindStringSubmatch(strings.TrimSpace(value))
	if m == nil {
		return "", false
	}
	switch strings.ToLower(m[1]) {
	case "zh":
		return "zh-Hans", true
	case "en":
		return "en", true
	case "de":
		return "de", true
	case "es":
		return "es", true
	}
	return "", false
}

// Negotiate picks the best supported locale from an Accept-Language header.
func Negotiate(acceptLanguage string) string {
	if strings.TrimSpace(acceptLanguage) == "" {
		return "zh-Hans"
	}
	bestQ := -1.0
	bestLocale := "en"
	for _, part := range strings.Split(acceptLanguage, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		pieces := strings.Split(part, ";")
		tag := strings.TrimSpace(pieces[0])
		quality := "1"
		for _, p := range pieces[1:] {
			p = strings.TrimSpace(p)
			if strings.HasPrefix(p, "q=") {
				quality = p[2:]
				break
			}
		}
		if !qualityRe.MatchString(quality) {
			continue
		}
		q, err := strconv.ParseFloat(quality, 64)
		if err != nil || q <= 0 || q > 1 {
			continue
		}
		locale, ok := NormalizeLocale(tag)
		if !ok {
			continue
		}
		if q > bestQ {
			bestQ = q
			bestLocale = locale
		}
	}
	return bestLocale
}

var (
	cacheMu sync.Mutex
	cache   = map[string]map[string]string{}
)

// Messages returns the flattened catalog for locale.
func Messages(locale string) map[string]string {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if m, ok := cache[locale]; ok {
		return m
	}
	result := map[string]string{}
	entries, err := fs.ReadDir(localeFS, "locales/"+locale)
	if err != nil {
		cache[locale] = result
		return result
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := fs.ReadFile(localeFS, filepath.Join("locales", locale, entry.Name()))
		if err != nil {
			continue
		}
		var doc any
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		prefix := strings.TrimSuffix(entry.Name(), ".json")
		flatten(doc, prefix, result)
	}
	cache[locale] = result
	return result
}

func flatten(value any, prefix string, out map[string]string) {
	switch v := value.(type) {
	case string:
		out[prefix] = v
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			flatten(v[k], prefix+"."+k, out)
		}
	}
}

// T renders key in locale with params, falling back to en then zh-Hans.
func T(locale, key string, params map[string]any) string {
	locale, ok := NormalizeLocale(locale)
	if !ok {
		locale = "en"
	}
	msg, found := Messages(locale)[key]
	if !found && locale != "en" {
		msg, found = Messages("en")[key]
	}
	if !found && locale != "zh-Hans" {
		msg, found = Messages("zh-Hans")[key]
	}
	if !found {
		return key
	}
	return Render(locale, msg, params)
}

// Render formats an ICU message with the supported subset: arguments, number,
// plural and select (including nesting).
func Render(locale, message string, params map[string]any) string {
	if params == nil {
		params = map[string]any{}
	}
	return renderNodes(message, locale, params, nil)
}

func renderNodes(msg, locale string, params map[string]any, hashValue *float64) string {
	var b strings.Builder
	for i := 0; i < len(msg); {
		c := msg[i]
		if c == '#' && hashValue != nil {
			b.WriteString(formatPlain(*hashValue))
			i++
			continue
		}
		if c != '{' {
			b.WriteByte(c)
			i++
			continue
		}
		end := matchingBrace(msg, i)
		if end < 0 {
			b.WriteString(msg[i:])
			break
		}
		content := msg[i+1 : end]
		i = end + 1
		parts := splitTopLevel(content, ',')
		name := strings.TrimSpace(parts[0])
		if len(parts) == 1 {
			b.WriteString(stringify(params[name]))
			continue
		}
		kind := strings.TrimSpace(parts[1])
		style := ""
		if len(parts) > 2 {
			style = strings.TrimSpace(strings.Join(parts[2:], ","))
		}
		switch kind {
		case "plural":
			value := toFloat(params[name])
			offset := 0.0
			if strings.HasPrefix(style, "offset:") {
				rest := strings.TrimPrefix(style, "offset:")
				if idx := strings.IndexAny(rest, " \t"); idx >= 0 {
					if n, err := strconv.ParseFloat(strings.TrimSpace(rest[:idx]), 64); err == nil {
						offset = n
					}
					style = strings.TrimSpace(rest[idx+1:])
				}
			}
			options := parseOptions(style)
			selector := "=" + formatExact(value)
			body, ok := options[selector]
			if !ok {
				selector = pluralCategory(locale, value-offset)
				body, ok = options[selector]
			}
			if !ok {
				body = options["other"]
			}
			hash := value - offset
			b.WriteString(renderNodes(body, locale, params, &hash))
		case "select":
			options := parseOptions(style)
			selector := stringify(params[name])
			body, ok := options[selector]
			if !ok {
				body = options["other"]
			}
			b.WriteString(renderNodes(body, locale, params, hashValue))
		case "number":
			value := toFloat(params[name])
			b.WriteString(formatNumber(value, style))
		default:
			b.WriteString(stringify(params[name]))
		}
	}
	return b.String()
}

func matchingBrace(s string, start int) int {
	depth := 0
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func splitTopLevel(s string, sep byte) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
		case sep:
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func parseOptions(style string) map[string]string {
	options := map[string]string{}
	i := 0
	for i < len(style) {
		for i < len(style) && (style[i] == ' ' || style[i] == '\t' || style[i] == '\n') {
			i++
		}
		if i >= len(style) {
			break
		}
		start := i
		for i < len(style) && style[i] != ' ' && style[i] != '\t' && style[i] != '\n' && style[i] != '{' {
			i++
		}
		key := style[start:i]
		for i < len(style) && style[i] != '{' {
			i++
		}
		if i >= len(style) {
			break
		}
		end := matchingBrace(style, i)
		if end < 0 {
			break
		}
		options[key] = style[i+1 : end]
		i = end + 1
	}
	return options
}

func pluralCategory(locale string, value float64) string {
	if locale == "zh-Hans" {
		return "other"
	}
	if value == 1 {
		return "one"
	}
	return "other"
}

func stringify(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return formatPlain(x)
	default:
		return fmt.Sprint(x)
	}
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	default:
		return 0
	}
}

func formatExact(v float64) string {
	if math.Trunc(v) == v {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func formatPlain(v float64) string {
	if math.Trunc(v) == v {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func formatNumber(v float64, style string) string {
	if style == "" {
		return formatPlain(v)
	}
	if strings.HasSuffix(style, "%") {
		pattern := strings.TrimSuffix(style, "%")
		decimals := decimalCount(pattern)
		return strconv.FormatFloat(v*100, 'f', decimals, 64) + "%"
	}
	pattern := style
	if idx := strings.Index(pattern, ";"); idx >= 0 {
		pattern = pattern[:idx]
	}
	pattern = strings.TrimPrefix(pattern, "+")
	decimals := decimalCount(pattern)
	return strconv.FormatFloat(v, 'f', decimals, 64)
}

func decimalCount(pattern string) int {
	if idx := strings.Index(pattern, "."); idx >= 0 {
		return len(pattern) - idx - 1
	}
	return 0
}
