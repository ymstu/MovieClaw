// Package pluginhost implements the M5 WASM plugin host: signed .mcwasm/.wasm
// package parsing, the wazero runtime and ABI v1, capability-gated host
// functions, lifecycle persistence and event/schedule integration.
package pluginhost

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
)

// SupportedAPIVersion is the WASM ABI version implemented by this host.
const SupportedAPIVersion = 1

var (
	pluginIDRe    = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]{0,126}[a-z0-9])?$`)
	pluginVerRe   = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$`)
	identRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	sha256HexRe   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	domainNameRe  = regexp.MustCompile(`^(?i)[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*$`)
	httpMethodSet = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true}
)

// Manifest is the signed plugin manifest (manifest.json).
type Manifest struct {
	Schema      int         `json:"schema"`
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Version     string      `json:"version"`
	APIVersion  int         `json:"api_version"`
	Entrypoint  string      `json:"entrypoint"`
	SHA256      string      `json:"sha256"`
	Permissions Permissions `json:"permissions"`
	Signature   string      `json:"signature,omitempty"`
	Publisher   string      `json:"publisher,omitempty"`
	Description string      `json:"description,omitempty"`
	Homepage    string      `json:"homepage,omitempty"`
}

type Permissions struct {
	HTTP       *HTTPPermission       `json:"http,omitempty"`
	KV         *KVPermission         `json:"kv,omitempty"`
	Settings   *SettingsPermission   `json:"settings,omitempty"`
	Schedule   *SchedulePermission   `json:"schedule,omitempty"`
	Push       *PushPermission       `json:"push,omitempty"`
	Downloader *DownloaderPermission `json:"downloader,omitempty"`
	WebUI      *WebUIPermission      `json:"webui,omitempty"`
}

type HTTPPermission struct {
	Domains []string `json:"domains"`
	Methods []string `json:"methods"`
}

type KVPermission struct {
	Namespaces []string `json:"namespaces"`
}

type SettingsPermission struct {
	Schema string          `json:"schema,omitempty"`
	Fields []SettingsField `json:"fields,omitempty"`
}

type SettingsField struct {
	Key      string   `json:"key"`
	Label    string   `json:"label,omitempty"`
	Type     string   `json:"type"`
	Secret   bool     `json:"secret,omitempty"`
	Required bool     `json:"required,omitempty"`
	Default  any      `json:"default,omitempty"`
	Options  []string `json:"options,omitempty"`
	Minimum  *float64 `json:"minimum,omitempty"`
	Maximum  *float64 `json:"maximum,omitempty"`
	Integer  bool     `json:"integer,omitempty"`
	ItemType string   `json:"item_type,omitempty"`
}

type SettingsSchema struct {
	Fields []SettingsField `json:"fields"`
}

type SchedulePermission struct {
	Cron []string `json:"cron"`
}

type PushPermission struct {
	Events []string `json:"events"`
}

type DownloaderPermission struct {
	Drivers []string `json:"drivers"`
}

type WebUIPermission struct {
	Pages []string `json:"pages"`
}

// PermissionOrder is the fixed display order of capability names.
var PermissionOrder = []string{"http", "kv", "settings", "schedule", "push", "downloader", "webui"}

// DeclaredPermissions returns the sorted capability names declared by the
// manifest.
func (m Manifest) DeclaredPermissions() []string {
	var out []string
	if m.Permissions.HTTP != nil {
		out = append(out, "http")
	}
	if m.Permissions.KV != nil {
		out = append(out, "kv")
	}
	if m.Permissions.Settings != nil {
		out = append(out, "settings")
	}
	if m.Permissions.Schedule != nil {
		out = append(out, "schedule")
	}
	if m.Permissions.Push != nil {
		out = append(out, "push")
	}
	if m.Permissions.Downloader != nil {
		out = append(out, "downloader")
	}
	if m.Permissions.WebUI != nil {
		out = append(out, "webui")
	}
	return out
}

// PermissionDetails returns the JSON-serializable permission declaration.
func (m Manifest) PermissionDetails(name string) map[string]any {
	var v any
	switch name {
	case "http":
		v = m.Permissions.HTTP
	case "kv":
		v = m.Permissions.KV
	case "settings":
		if m.Permissions.Settings != nil {
			v = map[string]any{"fields": m.Permissions.Settings.Fields}
		}
	case "schedule":
		v = m.Permissions.Schedule
	case "push":
		v = m.Permissions.Push
	case "downloader":
		v = m.Permissions.Downloader
	case "webui":
		v = m.Permissions.WebUI
	}
	if v == nil {
		return map[string]any{}
	}
	raw, _ := json.Marshal(v)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string]any{}
	}
	return out
}

// Validate checks manifest fields and permission declarations.
func (m Manifest) Validate() error {
	if m.Schema != 1 {
		return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "unsupported schema"})
	}
	if !pluginIDRe.MatchString(m.ID) || strings.Contains(m.ID, "..") {
		return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid id"})
	}
	if strings.TrimSpace(m.Name) == "" || utf8.RuneCountInString(m.Name) > 128 {
		return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid name"})
	}
	if !pluginVerRe.MatchString(m.Version) {
		return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid version"})
	}
	if m.APIVersion != SupportedAPIVersion {
		return apperr.BadRequest("wasmPlugins.errors.apiVersion", map[string]any{
			"got": m.APIVersion, "supported": SupportedAPIVersion,
		})
	}
	if m.Entrypoint == "" {
		m.Entrypoint = "plugin.wasm"
	}
	if !cleanRelativePath(m.Entrypoint) {
		return apperr.BadRequest("wasmPlugins.errors.pathTraversal", map[string]any{"path": m.Entrypoint})
	}
	if !sha256HexRe.MatchString(m.SHA256) {
		return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid sha256"})
	}
	if p := m.Permissions.HTTP; p != nil {
		if len(p.Domains) == 0 {
			return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "http domains required"})
		}
		for _, d := range p.Domains {
			if !domainNameRe.MatchString(d) || strings.ContainsAny(d, "/:") {
				return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid http domain"})
			}
		}
		for _, method := range p.Methods {
			if !httpMethodSet[strings.ToUpper(method)] {
				return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid http method"})
			}
		}
	}
	if p := m.Permissions.KV; p != nil {
		for _, ns := range p.Namespaces {
			if !identRe.MatchString(ns) {
				return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid kv namespace"})
			}
		}
	}
	if p := m.Permissions.Settings; p != nil {
		seen := map[string]bool{}
		for _, f := range p.Fields {
			if !identRe.MatchString(f.Key) || seen[f.Key] {
				return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid settings field"})
			}
			seen[f.Key] = true
			switch f.Type {
			case "string", "number", "boolean", "select", "list":
			default:
				return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid settings field type"})
			}
			if f.Type == "select" && len(f.Options) == 0 {
				return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "select options required"})
			}
			if f.Type == "list" && f.ItemType != "" && f.ItemType != "string" {
				return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "unsupported list item type"})
			}
			if f.Default != nil && !settingsValueMatches(f, f.Default) {
				return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid settings default"})
			}
		}
	}
	if p := m.Permissions.Schedule; p != nil {
		for _, expr := range p.Cron {
			if strings.TrimSpace(expr) == "" {
				return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "empty cron"})
			}
		}
	}
	if p := m.Permissions.Push; p != nil {
		for _, ev := range p.Events {
			if strings.TrimSpace(ev) == "" {
				return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid event"})
			}
		}
	}
	if p := m.Permissions.WebUI; p != nil {
		for _, page := range p.Pages {
			if !identRe.MatchString(page) {
				return apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid web page"})
			}
		}
	}
	return nil
}

// PermissionNamesSorted returns declared permission names in a stable order.
func (m Manifest) PermissionNamesSorted() []string {
	names := m.DeclaredPermissions()
	order := map[string]int{}
	for i, n := range PermissionOrder {
		order[n] = i
	}
	sort.SliceStable(names, func(i, j int) bool { return order[names[i]] < order[names[j]] })
	return names
}

func cleanRelativePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsRune(p, 0) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func settingsValueMatches(f SettingsField, value any) bool {
	switch f.Type {
	case "string":
		_, ok := value.(string)
		return ok
	case "number":
		n, ok := numericValue(value)
		if !ok {
			return false
		}
		if f.Integer && math.Trunc(n) != n {
			return false
		}
		if f.Minimum != nil && n < *f.Minimum {
			return false
		}
		if f.Maximum != nil && n > *f.Maximum {
			return false
		}
		return true
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "select":
		s, ok := value.(string)
		if !ok {
			return false
		}
		for _, opt := range f.Options {
			if opt == s {
				return true
			}
		}
		return false
	case "list":
		switch items := value.(type) {
		case []string:
			return true
		case []any:
			for _, item := range items {
				if _, ok := item.(string); !ok {
					return false
				}
			}
			return true
		}
		return false
	}
	return false
}

func numericValue(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	}
	return 0, false
}

// SettingsFieldByKey finds a settings field.
func (m Manifest) SettingsFieldByKey(key string) *SettingsField {
	if m.Permissions.Settings == nil {
		return nil
	}
	for i := range m.Permissions.Settings.Fields {
		if m.Permissions.Settings.Fields[i].Key == key {
			return &m.Permissions.Settings.Fields[i]
		}
	}
	return nil
}

var errInvalidManifest = errors.New("invalid manifest")

func parseManifest(raw []byte) (Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return m, fmt.Errorf("%w: %v", errInvalidManifest, err)
	}
	if m.Entrypoint == "" {
		m.Entrypoint = "plugin.wasm"
	}
	return m, nil
}
