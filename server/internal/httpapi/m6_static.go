package httpapi

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// backendJellyfinPath mirrors the nginx Jellyfin locations: only those paths
// belong to the compatibility API; other paths under the same first segment
// (for example /library/<id> or /sessions/<id>) are frontend pages.
func backendJellyfinPath(path string) bool {
	trimmed := strings.TrimPrefix(path, "/")
	if trimmed == "" {
		return false
	}
	rawSegs := strings.Split(trimmed, "/")
	if strings.EqualFold(rawSegs[0], "emby") {
		return true
	}
	rest, ok := jellyfinRest(path)
	if !ok {
		return false
	}
	segs := strings.Split(strings.TrimPrefix(strings.ToLower(rest), "/"), "/")
	switch segs[0] {
	case "search":
		return len(segs) >= 2 && segs[1] == "hints"
	case "sessions":
		return len(segs) == 1 || (len(segs) >= 2 && (segs[1] == "capabilities" || segs[1] == "playing"))
	case "library":
		if len(segs) < 2 {
			return false
		}
		switch segs[1] {
		case "virtualfolders", "mediafolders", "physicalpaths", "refresh":
			return true
		}
		return false
	}
	return true
}

func (a *App) staticFrontendRequest(r *http.Request) bool {
	if a.WebDir == "" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	p := r.URL.Path
	if p == "/api" || strings.HasPrefix(p, "/api/") || p == "/mcp" || strings.HasPrefix(p, "/mcp/") {
		return false
	}
	if _, ok := jellyfinRest(p); ok && backendJellyfinPath(p) {
		return false
	}
	return true
}

func staticWebDir() string {
	raw := strings.TrimSpace(os.Getenv("MOVIECLAW_WEB_DIR"))
	if raw == "" {
		return ""
	}
	if abs, err := filepath.Abs(raw); err == nil {
		return abs
	}
	return raw
}

// serveStatic hosts the static frontend (MOVIECLAW_WEB_DIR) from the Go
// process so startup/shutdown and health supervision stay in sync with the
// API. Unknown non-API routes fall back to index.html for client-side routing;
// missing asset paths keep the normal 404 behavior.
func (a *App) serveStatic(w http.ResponseWriter, r *http.Request) bool {
	if a.WebDir == "" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	p := r.URL.Path
	if p == "" {
		p = "/"
	}
	if p == "/api" || strings.HasPrefix(p, "/api/") || p == "/mcp" || strings.HasPrefix(p, "/mcp/") {
		return false
	}
	root := filepath.Clean(a.WebDir)
	clean := path.Clean("/" + p)
	rel := strings.TrimPrefix(clean, "/")
	if rel == "" || rel == "." {
		rel = "index.html"
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	if full != root && !strings.HasPrefix(full, root+string(os.PathSeparator)) {
		return false
	}
	info, err := os.Stat(full)
	if err == nil && info.IsDir() {
		full = filepath.Join(full, "index.html")
		info, err = os.Stat(full)
	}
	if err != nil || info.IsDir() {
		if path.Ext(rel) != "" {
			return false
		}
		index := filepath.Join(root, "index.html")
		indexInfo, indexErr := os.Stat(index)
		if indexErr != nil || indexInfo.IsDir() {
			return false
		}
		full = index
	}
	if filepath.Base(full) == "index.html" {
		// The SPA shell references content-hashed bundles; always revalidate it
		// so a fresh deploy cannot leave a browser holding stale asset names.
		w.Header().Set("Cache-Control", "no-cache")
	} else if strings.HasPrefix(rel, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeFile(w, r, full)
	return true
}
