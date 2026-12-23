package sites

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

//go:embed catalog/*.yaml
var catalogFS embed.FS

// SiteConfig is the built-in site catalog entry used by M3.
type SiteConfig struct {
	SiteID             string
	DisplayName        string
	BaseURL            string
	WebBaseURL         string
	Framework          string
	SupportedAuthTypes []string
}

var (
	catalog       []SiteConfig
	catalogByID   map[string]SiteConfig
	catalogLoaded bool
)

var defaultAuthByFramework = map[string][]string{
	"api":      {"apikey"},
	"nexusphp": {"cookie", "credential"},
}

func unquoteYAML(v string) string {
	v = strings.TrimSpace(v)
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		return v[1 : len(v)-1]
	}
	return v
}

func parseSiteYAML(raw string) (SiteConfig, bool) {
	var cfg SiteConfig
	var supported []string
	hasSupported := false
	inAuth := false
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if indent == 0 {
			inAuth = strings.HasPrefix(trimmed, "auth:")
			key, val, ok := strings.Cut(trimmed, ":")
			if !ok {
				continue
			}
			val = unquoteYAML(val)
			switch key {
			case "site_id":
				cfg.SiteID = val
			case "display_name":
				cfg.DisplayName = val
			case "base_url":
				cfg.BaseURL = val
			case "web_base_url":
				cfg.WebBaseURL = val
			case "framework":
				cfg.Framework = val
			}
			continue
		}
		if inAuth {
			key, val, ok := strings.Cut(trimmed, ":")
			if ok && strings.TrimSpace(key) == "supported" {
				hasSupported = true
				val = strings.TrimSpace(val)
				if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
					val = val[1 : len(val)-1]
				}
				for _, part := range strings.Split(val, ",") {
					p := strings.ToLower(strings.TrimSpace(unquoteYAML(part)))
					if p == "cookie" || p == "apikey" || p == "credential" {
						supported = append(supported, p)
					}
				}
			}
		}
	}
	if cfg.SiteID == "" {
		return SiteConfig{}, false
	}
	if hasSupported {
		cfg.SupportedAuthTypes = supported
	} else {
		cfg.SupportedAuthTypes = append([]string(nil), defaultAuthByFramework[cfg.Framework]...)
	}
	return cfg, true
}

func loadCatalog() {
	if catalogLoaded {
		return
	}
	catalogLoaded = true
	catalogByID = map[string]SiteConfig{}
	entries, err := fs.ReadDir(catalogFS, "catalog")
	if err != nil {
		return
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		data, err := catalogFS.ReadFile("catalog/" + name)
		if err != nil {
			continue
		}
		cfg, ok := parseSiteYAML(string(data))
		if !ok {
			continue
		}
		if _, exists := catalogByID[cfg.SiteID]; !exists {
			catalog = append(catalog, cfg)
		} else {
			for i := range catalog {
				if catalog[i].SiteID == cfg.SiteID {
					catalog[i] = cfg
				}
			}
		}
		catalogByID[cfg.SiteID] = cfg
	}
}

// List returns all built-in site configs in registry order.
func List() []SiteConfig {
	loadCatalog()
	out := make([]SiteConfig, len(catalog))
	copy(out, catalog)
	return out
}

// Get returns a built-in site config by id.
func Get(siteID string) (SiteConfig, bool) {
	loadCatalog()
	cfg, ok := catalogByID[siteID]
	return cfg, ok
}

// RequiredFields mirrors movieclaw_api.services.auth_factory.required_fields.
func RequiredFields(authType string) []string {
	switch authType {
	case "cookie":
		return []string{"cookie"}
	case "apikey":
		return []string{"api_key"}
	case "credential":
		return []string{"username", "password"}
	}
	return nil
}

// RegistrableDomain mirrors the API's simplified registrable-domain helper.
func RegistrableDomain(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if i := strings.Index(host, ":"); i >= 0 {
		host = host[:i]
	}
	parts := []string{}
	for _, p := range strings.Split(host, ".") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) <= 2 {
		return strings.Join(parts, ".")
	}
	lastTwo := strings.Join(parts[len(parts)-2:], ".")
	switch lastTwo {
	case "co.uk", "org.uk", "gov.uk", "ac.uk", "me.uk", "com.cn", "net.cn", "org.cn", "gov.cn", "com.hk", "com.tw", "com.au", "co.jp", "co.kr":
		return strings.Join(parts[len(parts)-3:], ".")
	}
	return lastTwo
}

// AuthTypeSupported checks whether the catalog site supports authType.
func AuthTypeSupported(cfg SiteConfig, authType string) bool {
	for _, t := range cfg.SupportedAuthTypes {
		if t == authType {
			return true
		}
	}
	return false
}

func (c SiteConfig) String() string {
	return fmt.Sprintf("%s (%s)", c.SiteID, c.DisplayName)
}
