package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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

func apiNow() string { return settings.FormatAPITime(nowUTC()) }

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

func httpBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = strings.Split(proto, ",")[0]
	}
	host := r.Host
	if host == "" {
		host = "127.0.0.1"
	}
	return scheme + "://" + host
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

func formatPythonFloat(v float64) string {
	if v == float64(int64(v)) {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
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

func jsonArgString(obj map[string]any, key string) (string, bool) {
	v, ok := obj[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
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

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func baseName(path string) string { return filepath.Base(path) }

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
