package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func nowUTC() time.Time { return time.Now().UTC() }

func formatAPIRaw(raw string) string {
	t, err := settings.ParseDBTime(raw)
	if err != nil {
		return raw
	}
	return settings.FormatAPITime(t)
}

func formatAPIRawPtr(raw string) *string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	v := formatAPIRaw(raw)
	return &v
}

func apiDate(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if t, err := settings.ParseDBTime(raw); err == nil {
		return t.Format("2006-01-02")
	}
	if len(raw) >= 10 {
		if _, err := time.Parse("2006-01-02", raw[:10]); err == nil {
			return raw[:10]
		}
	}
	return raw
}

func int64Param(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// normalizeHTTPOrigin mirrors the Python API server-address normalization:
// only http/https, a non-empty hostname, no credentials, valid port; strips
// path, default port and lowercases the host.
func normalizeHTTPOrigin(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\r\n\t ") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	if u.User != nil {
		return "", false
	}
	host := u.Hostname()
	if host == "" {
		return "", false
	}
	host = strings.ToLower(host)
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if port == "" {
		return scheme + "://" + host, true
	}
	if port == "80" && scheme == "http" || port == "443" && scheme == "https" {
		return scheme + "://" + host, true
	}
	return scheme + "://" + host + ":" + port, true
}

func httpBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "127.0.0.1"
	}
	fallback := scheme + "://" + host
	fwdHost := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0])
	fwdProto := strings.TrimSpace(strings.ToLower(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]))
	if fwdHost == "" {
		fwdHost = host
	}
	if fwdProto == "" {
		fwdProto = scheme
	}
	if origin, ok := normalizeHTTPOrigin(fwdProto + "://" + fwdHost); ok {
		return origin
	}
	return fallback
}

// jellyfinLocalAddress mirrors movieclaw_jellyfin _local_address: the
// published URL wins, otherwise echo the first forwarded scheme/host without
// extra validation (matching the reference compatibility layer).
func jellyfinLocalAddress(r *http.Request, published string) string {
	if strings.TrimSpace(published) != "" {
		return strings.TrimRight(published, "/")
	}
	fwdHost := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0])
	fwdProto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	host := fwdHost
	if host == "" {
		host = r.Host
	}
	scheme := fwdProto
	if scheme == "" {
		scheme = "http"
		if r.TLS != nil {
			scheme = "https"
		}
	}
	return scheme + "://" + host
}

// jellyfinReportedVersion mirrors movieclaw_jellyfin.identity.reported_version.
func jellyfinReportedVersion(r *http.Request) string {
	client, _, _, _, _ := parseJFAuthorization(r.Header.Get("Authorization"))
	if client == "" {
		client, _, _, _, _ = parseJFAuthorization(r.Header.Get("X-Emby-Authorization"))
	}
	fp := strings.ToLower(r.Header.Get("User-Agent") + " " + client)
	if strings.Contains(fp, "infuse") || strings.Contains(fp, "vidhub") {
		return "10.10.7"
	}
	return "12.1.0"
}

const tmdbImageBase = "https://image.tmdb.org/t/p/original"

func tmdbImageURL(path string) *string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return &path
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := tmdbImageBase + path
	return &u
}

// pythonGenres renders the stored genres JSON array as the Python str(dict)
// list that the reference API exposes in item views.
func pythonGenres(raw string) []string {
	out := []string{}
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return out
	}
	var items []any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&items); err != nil {
		return out
	}
	for _, it := range items {
		switch v := it.(type) {
		case string:
			out = append(out, v)
		case map[string]any:
			id := v["id"]
			name, _ := v["name"].(string)
			var idText string
			switch n := id.(type) {
			case json.Number:
				idText = n.String()
			case float64:
				idText = strconv.FormatInt(int64(n), 10)
			case nil:
				idText = "None"
			default:
				idText = fmt.Sprint(n)
			}
			out = append(out, fmt.Sprintf("{'id': %s, 'name': '%s'}", idText, strings.ReplaceAll(name, "'", "\\'")))
		}
	}
	return out
}

func strPtrOrNil(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	v := s
	return &v
}

func parseJSONObject(body []byte) (map[string]any, bool) {
	var raw any
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return nil, false
	}
	obj, ok := raw.(map[string]any)
	return obj, ok
}

func jsonArgInt64(obj map[string]any, key string) (int64, bool) {
	v, ok := obj[key]
	if !ok || v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(x), true
	case string:
		return int64Param(x)
	}
	return 0, false
}

func mimeForContainer(container string) string {
	ext := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(container), "."))
	if ext == "" {
		return "application/octet-stream"
	}
	switch ext {
	case "mkv":
		return "video/x-matroska"
	case "mp4":
		return "video/mp4"
	case "m4v":
		return "video/x-m4v"
	case "ts", "m2ts":
		return "video/mp2t"
	case "avi":
		return "video/x-msvideo"
	case "mov":
		return "video/quicktime"
	case "webm":
		return "video/webm"
	case "wmv":
		return "video/x-ms-wmv"
	case "flv":
		return "video/x-flv"
	case "mpg", "mpeg":
		return "video/mpeg"
	case "iso":
		return "application/x-iso9660-image"
	default:
		return "video/" + ext
	}
}
