package httpapi

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// jfIdentity is the authenticated Jellyfin device snapshot stored in the
// request context by guardJellyfin.
type jfIdentity struct {
	DeviceRowID int64
	MemberID    int64
	Token       string
	DeviceID    string
	Client      string
	DeviceName  string
	Version     string
}

type jfIdentityKey struct{}

func jfIdentityFromContext(ctx context.Context) *jfIdentity {
	id, _ := ctx.Value(jfIdentityKey{}).(*jfIdentity)
	return id
}

var jellyfinNamespaces = map[string]bool{
	"branding": true, "displaypreferences": true, "items": true, "library": true,
	"mediasegments": true, "packages": true, "persons": true, "playingitems": true,
	"plugins": true, "quickconnect": true, "search": true, "sessions": true,
	"shows": true, "system": true, "userfavoriteitems": true, "useritems": true,
	"userplayeditems": true, "users": true, "userviews": true, "videos": true,
}

// jellyfinRest returns the mount-relative path when the request targets the
// Jellyfin compatibility namespace (at "/" or the "/emby" mount).
func jellyfinRest(path string) (string, bool) {
	trimmed := strings.TrimPrefix(path, "/")
	if trimmed == "" {
		return "", false
	}
	segs := strings.Split(trimmed, "/")
	if strings.EqualFold(segs[0], "emby") {
		segs = segs[1:]
		if len(segs) == 0 {
			return "", false
		}
	}
	if !jellyfinNamespaces[strings.ToLower(segs[0])] {
		return "", false
	}
	return "/" + strings.Join(segs, "/"), true
}

func jfStatic(seg, want string) bool { return strings.EqualFold(seg, want) }

func jfSegs(rest string) []string { return strings.Split(strings.TrimPrefix(rest, "/"), "/") }

// jellyfinIsPublic matches the 13 public route templates from the frozen
// Jellyfin matrix. Matching is case-insensitive on static segments.
func jellyfinIsPublic(method, rest string) bool {
	m := strings.ToUpper(method)
	segs := jfSegs(rest)
	n := len(segs)
	if n < 2 {
		return false
	}
	first, second := segs[0], segs[1]
	if n == 2 {
		switch {
		case jfStatic(first, "branding") && (jfStatic(second, "configuration") || jfStatic(second, "css") || jfStatic(second, "css.css")):
			return m == "GET"
		case jfStatic(first, "quickconnect") && jfStatic(second, "enabled"):
			return m == "GET"
		}
	}
	if jfStatic(first, "system") {
		if n == 2 && jfStatic(second, "ping") {
			return m == "GET" || m == "POST"
		}
		if n == 3 && jfStatic(second, "info") && jfStatic(segs[2], "public") {
			return m == "GET"
		}
		return false
	}
	if jfStatic(first, "users") {
		if n == 2 && jfStatic(second, "public") {
			return m == "GET"
		}
		if n == 2 && jfStatic(second, "authenticatebyname") {
			return m == "POST"
		}
		return false
	}
	if jfStatic(first, "items") {
		// /Items/{item_id}/Images/{image_type}[/{image_index}]
		if n == 4 && jfStatic(segs[2], "images") && (m == "GET" || m == "HEAD") {
			return true
		}
		if n == 5 && jfStatic(segs[2], "images") && (m == "GET" || m == "HEAD") {
			return true
		}
	}
	return false
}

// parseJFAuthorization mirrors movieclaw_jellyfin.authhdr: a MediaBrowser/Emby
// header with comma-separated key=value pairs (quoted commas preserved).
func parseJFAuthorization(header string) (client, device, deviceID, version, token string) {
	header = strings.TrimSpace(header)
	if header == "" {
		return
	}
	space := strings.IndexAny(header, " \t")
	if space < 0 {
		return
	}
	scheme := strings.ToLower(header[:space])
	if scheme != "mediabrowser" && scheme != "emby" {
		return
	}
	rest := strings.TrimSpace(header[space+1:])
	var parts []string
	var cur strings.Builder
	inQuotes := false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == '"' {
			inQuotes = !inQuotes
			cur.WriteByte(c)
			continue
		}
		if c == ',' && !inQuotes {
			parts = append(parts, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	parts = append(parts, cur.String())
	vals := map[string]string{}
	for _, part := range parts {
		key, val, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = val[1 : len(val)-1]
		}
		if dec, err := url.QueryUnescape(val); err == nil {
			val = dec
		}
		if key != "" && val != "" {
			vals[key] = val
		}
	}
	return vals["Client"], vals["Device"], vals["DeviceId"], vals["Version"], vals["Token"]
}

func jellyfinTokenFromRequest(r *http.Request) string {
	for _, h := range []string{"Authorization", "X-Emby-Authorization"} {
		_, _, _, _, tok := parseJFAuthorization(r.Header.Get(h))
		if tok != "" {
			return tok
		}
	}
	if tok := strings.TrimSpace(r.Header.Get("X-Emby-Token")); tok != "" {
		return tok
	}
	if tok := strings.TrimSpace(r.Header.Get("X-MediaBrowser-Token")); tok != "" {
		return tok
	}
	q := r.URL.Query()
	if tok := q.Get("ApiKey"); tok != "" {
		return tok
	}
	return q.Get("api_key")
}

func (a *App) resolveJellyfinToken(r *http.Request, token string) (*jfIdentity, bool) {
	if token == "" {
		return nil, false
	}
	var ident jfIdentity
	ident.Token = token
	err := a.DB.SQL.QueryRowContext(r.Context(), `
SELECT id, member_id, device_id, client, device_name, version
FROM jellyfin_device WHERE token = ?`, token,
	).Scan(&ident.DeviceRowID, &ident.MemberID, &ident.DeviceID, &ident.Client, &ident.DeviceName, &ident.Version)
	if err == sql.ErrNoRows {
		return nil, false
	}
	if err != nil {
		return nil, false
	}
	if ident.MemberID != 0 {
		member, err := a.Auth.GetMember(r.Context(), ident.MemberID)
		if err != nil || member == nil || member.Status != "active" {
			return nil, false
		}
	}
	now := settings.FormatDBTime(nowUTC())
	_, _ = a.DB.SQL.ExecContext(r.Context(), "UPDATE jellyfin_device SET last_seen_at = ? WHERE id = ?", now, ident.DeviceRowID)
	return &ident, true
}

// guardJellyfin authenticates Jellyfin namespace paths before chi routing.
// Public routes pass anonymously; every other Jellyfin path requires a valid
// device token and answers an empty 401 otherwise.
func (a *App) guardJellyfin(w http.ResponseWriter, r *http.Request) bool {
	rest, ok := jellyfinRest(r.URL.Path)
	if !ok {
		return true
	}
	if jellyfinIsPublic(r.Method, rest) {
		return true
	}
	token := jellyfinTokenFromRequest(r)
	ident, valid := a.resolveJellyfinToken(r, token)
	if !valid {
		w.WriteHeader(http.StatusUnauthorized)
		return false
	}
	*r = *r.WithContext(context.WithValue(r.Context(), jfIdentityKey{}, ident))
	return true
}
