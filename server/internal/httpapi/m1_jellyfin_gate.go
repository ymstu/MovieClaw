package httpapi

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// jellyfinRouteTemplates lists the Jellyfin routes registered by this server in
// canonical casing; it drives the ASP.NET-style case normalization middleware.
var jellyfinRouteTemplates = []string{
	"/System/Info/Public", "/System/Ping", "/QuickConnect/Enabled",
	"/Branding/Configuration", "/Branding/Css", "/Branding/Css.css",
	"/Users/Public", "/Users/AuthenticateByName",
	"/Items/{item_id}/Images/{image_type}", "/Items/{item_id}/Images/{image_type}/{image_index}",
	"/Items/Counts", "/Items/Latest", "/Items/Root", "/Items/Filters", "/Items/Filters2",
	"/Items", "/Items/{item_id}", "/Items/{item_id}/PlaybackInfo",
	"/Items/{item_id}/Download", "/Items/{item_id}/File", "/Items/{item_id}/Similar",
	"/Users/Me", "/Users/{user_id}/Views", "/Users/{user_id}/Items",
	"/Users/{user_id}/Items/Latest", "/Users/{user_id}/Items/Root",
	"/Users/{user_id}/Items/Resume", "/Users/{user_id}/Items/{item_id}", "/Users/{user_id}",
	"/Users/{user_id}/GroupingOptions",
	"/UserViews", "/UserViews/GroupingOptions", "/UserItems/Resume",
	"/Shows/NextUp", "/Shows/{series_id}/Episodes", "/Shows/{series_id}/Seasons",
	"/DisplayPreferences/{display_preferences_id}", "/Sessions", "/Plugins", "/Packages",
	"/System/Info", "/System/Endpoint", "/Library/VirtualFolders", "/Persons", "/Persons/{name}", "/Search/Hints",
	"/MediaSegments/{item_id}", "/Sessions/Playing", "/Sessions/Playing/Progress",
	"/Sessions/Playing/Ping", "/Sessions/Playing/Stopped", "/Sessions/Capabilities",
	"/Sessions/Capabilities/Full", "/PlayingItems/{item_id}", "/PlayingItems/{item_id}/Progress",
	"/Users/{user_id}/PlayingItems/{item_id}", "/Users/{user_id}/PlayingItems/{item_id}/Progress",
	"/UserFavoriteItems/{item_id}", "/UserPlayedItems/{item_id}",
	"/Users/{user_id}/FavoriteItems/{item_id}", "/Users/{user_id}/PlayedItems/{item_id}",
	"/Videos/ActiveEncodings",
	"/Videos/{item_id}/stream", "/Videos/{item_id}/stream.{container}",
	"/Videos/{item_id}/Trickplay/{width}/{index}.jpg",
	"/Videos/{item_id}/master.m3u8", "/Videos/{item_id}/main.m3u8",
	"/Videos/{item_id}/hls1/main/{name}",
	"/Videos/{item_id}/{media_source_id}/Subtitles/{stream_index}/stream.{fmt}",
	"/Videos/{item_id}/{media_source_id}/Subtitles/{stream_index}/{start_ticks}/stream.{fmt}",
}

var (
	jellyfinLiteralSegments map[string]string
	jellyfinSegmentPrefixes map[string]string
	jellyfinQueryKeyMap     map[string]string
)

func init() {
	jellyfinLiteralSegments = map[string]string{"emby": "emby"}
	jellyfinSegmentPrefixes = map[string]string{}
	for _, tmpl := range jellyfinRouteTemplates {
		for _, seg := range strings.Split(strings.TrimPrefix(tmpl, "/"), "/") {
			if seg == "" {
				continue
			}
			if i := strings.IndexByte(seg, '{'); i >= 0 {
				if i > 0 {
					prefix := seg[:i]
					jellyfinSegmentPrefixes[strings.ToLower(prefix)] = prefix
				}
				continue
			}
			jellyfinLiteralSegments[strings.ToLower(seg)] = seg
		}
	}
	keys := []string{
		"parentId", "includeItemTypes", "excludeItemTypes", "recursive", "startIndex", "limit",
		"sortBy", "sortOrder", "fields", "filters", "searchTerm", "genres", "years",
		"officialRatings", "ids", "isPlayed", "isFavorite", "enableUserData", "enableImages",
		"imageTypeLimit", "enableImageTypes", "enableTotalRecordCount", "mediaTypes", "seasonId",
		"season", "isSpecialSeason", "seriesId", "personIds", "groupItems", "static", "container",
		"mediaSourceId", "includeSegmentTypes", "maxStreamingBitrate", "enableDirectPlay",
		"enableDirectStream", "enableTranscoding", "allowVideoStreamCopy", "allowAudioStreamCopy",
		"startTimeTicks", "audioStreamIndex", "subtitleStreamIndex", "videoBitrate", "maxHeight",
		"maxWidth", "width", "height", "fillWidth", "fillHeight", "deviceId", "itemId", "index",
		"startPositionTicks", "ApiKey", "api_key", "playSessionId", "tag", "imageIndex",
		"datePlayed", "positionTicks", "positionMs", "userId", "format", "client", "nameStartsWith",
		"nameLessThan", "nameStartsWithOrGreater", "personTypes", "excludePersonTypes",
		"appearsInItemId", "includePeople", "includeMedia", "includeGenres", "includeStudios",
		"includeArtists", "isMovie", "isSeries", "isNews", "isKids", "isSports",
		"allowVideoStreamCopy", "allowAudioStreamCopy", "hasSegments", "mediaSourceId",
		"startTicks", "startTimeTicks", "audioStreamIndex", "subtitleStreamIndex", "playSessionId",
		"stream_index", "download", "relay", "deviceProfile",
	}
	jellyfinQueryKeyMap = make(map[string]string, len(keys))
	for _, k := range keys {
		jellyfinQueryKeyMap[strings.ToLower(k)] = k
	}
}

func jellyfinNamespacePath(path string) bool {
	trimmed := strings.TrimPrefix(path, "/")
	if trimmed == "" {
		return false
	}
	first := trimmed
	if i := strings.IndexByte(first, '/'); i >= 0 {
		first = first[:i]
	}
	lower := strings.ToLower(first)
	if lower == "emby" {
		return true
	}
	return jellyfinNamespaces[lower]
}

func normalizeJellyfinSegment(seg string) string {
	if seg == "" {
		return seg
	}
	lower := strings.ToLower(seg)
	if canon, ok := jellyfinLiteralSegments[lower]; ok {
		return canon
	}
	for pfxLower, pfx := range jellyfinSegmentPrefixes {
		if strings.HasPrefix(lower, pfxLower) {
			return pfx + seg[len(pfx):]
		}
	}
	return seg
}

func normalizeJellyfinPath(path string) string {
	parts := strings.Split(path, "/")
	for i := range parts {
		if i == 0 && parts[i] == "" {
			continue
		}
		parts[i] = normalizeJellyfinSegment(parts[i])
	}
	return strings.Join(parts, "/")
}

func normalizeJellyfinQuery(raw string) string {
	if raw == "" {
		return raw
	}
	parts := strings.Split(raw, "&")
	for i, part := range parts {
		if part == "" {
			continue
		}
		key, val, hasEq := strings.Cut(part, "=")
		decoded, err := url.QueryUnescape(key)
		if err != nil {
			decoded = key
		}
		canon, ok := jellyfinQueryKeyMap[strings.ToLower(decoded)]
		if !ok {
			continue
		}
		if hasEq {
			parts[i] = canon + "=" + val
		} else {
			parts[i] = canon
		}
	}
	return strings.Join(parts, "&")
}

// normalizeJellyfinRequest mirrors the Python JellyfinCaseNormalizer ASGI
// middleware: static path segments and known query keys are canonicalized.
func normalizeJellyfinRequest(r *http.Request) {
	if !jellyfinNamespacePath(r.URL.Path) {
		return
	}
	r.URL.Path = normalizeJellyfinPath(r.URL.Path)
	r.URL.RawPath = ""
	if r.URL.RawQuery != "" {
		r.URL.RawQuery = normalizeJellyfinQuery(r.URL.RawQuery)
	}
}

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
