package httpapi

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	jfKindFixed          = 0x00
	jfKindLibrary        = 0x01
	jfKindItem           = 0x02
	jfKindSeason         = 0x03
	jfKindEpisode        = 0x04
	jfKindMediaSource    = 0x05
	jfKindPerson         = 0x06
	jfKindMemberUser     = 0x07
	jfKindCollection     = 0x08
	jfKindCollectionView = 0x09
	jfKindStudio         = 0x0a
	jfFixedUserID        = 1
	jfFixedRootID        = 2
	jfFixedCollectionsID = 3
	jfVersion            = "12.1.0"
)

func jfGUID(kind byte, id int64, season, episode int) string {
	var buf [16]byte
	buf[0] = 0x4d
	buf[1] = 0x43
	buf[2] = kind
	buf[3] = 0
	binary.BigEndian.PutUint64(buf[4:12], uint64(id))
	binary.BigEndian.PutUint16(buf[12:14], uint16(season))
	binary.BigEndian.PutUint16(buf[14:16], uint16(episode))
	return hex.EncodeToString(buf[:])
}

func jfParseGUID(raw string) (kind byte, id int64, season, episode int, ok bool) {
	raw = strings.TrimSpace(raw)
	raw = strings.ReplaceAll(raw, "-", "")
	if len(raw) != 32 {
		return 0, 0, 0, 0, false
	}
	buf, err := hex.DecodeString(raw)
	if err != nil || len(buf) != 16 || buf[0] != 0x4d || buf[1] != 0x43 {
		return 0, 0, 0, 0, false
	}
	return buf[2], int64(binary.BigEndian.Uint64(buf[4:12])),
		int(binary.BigEndian.Uint16(buf[12:14])), int(binary.BigEndian.Uint16(buf[14:16])), true
}

func jfRootGUID() string        { return jfGUID(jfKindFixed, jfFixedRootID, 0, 0) }
func jfCollectionsGUID() string { return jfGUID(jfKindFixed, jfFixedCollectionsID, 0, 0) }
func jfAdminGUID() string       { return jfGUID(jfKindFixed, jfFixedUserID, 0, 0) }

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(buf)
}

func jfEmpty(w http.ResponseWriter, status int) { w.WriteHeader(status) }

func jfTextError(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(text))
}

func jfTimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.0000000Z")
}

func jfTimestampFromDB(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	t, err := settings.ParseDBTime(raw)
	if err != nil {
		return raw
	}
	return jfTimestamp(t)
}

func jfStudioGUID(name string) string {
	sum := md5.Sum([]byte(strings.ToLower(strings.TrimSpace(name))))
	var digest [7]byte
	copy(digest[:], sum[:7])
	var entity [8]byte
	entity[0] = 0
	copy(entity[1:], digest[:])
	return jfGUID(jfKindStudio, int64(uint64(entity[0])<<56|uint64(entity[1])<<48|uint64(entity[2])<<40|uint64(entity[3])<<32|uint64(entity[4])<<24|uint64(entity[5])<<16|uint64(entity[6])<<8|uint64(entity[7])), 0, 0)
}

type jfEmbeddedChapter struct {
	StartMs int     `json:"start_ms"`
	EndMs   *int    `json:"end_ms"`
	Title   *string `json:"title"`
}

func jfEffectiveChapters(raw *string, durationSeconds *int, enabled bool) []any {
	type chap struct {
		startMs int
		title   string
		code    int
	}
	var embedded []chap
	if raw != nil && strings.TrimSpace(*raw) != "" && strings.TrimSpace(*raw) != "null" {
		var parsed []map[string]any
		if json.Unmarshal([]byte(*raw), &parsed) == nil {
			durMs := 0
			if durationSeconds != nil {
				durMs = *durationSeconds * 1000
			}
			for _, m := range parsed {
				sm, ok := m["start_ms"]
				if !ok {
					continue
				}
				var start int
				switch v := sm.(type) {
				case float64:
					start = int(v)
				case json.Number:
					if n, e := v.Int64(); e == nil {
						start = int(n)
					}
				default:
					continue
				}
				if durMs > 0 && start >= durMs {
					continue
				}
				title := ""
				if t, ok := m["title"].(string); ok {
					title = t
				}
				embedded = append(embedded, chap{startMs: start, title: title})
			}
		}
	}
	if len(embedded) >= 2 {
		sort.SliceStable(embedded, func(i, j int) bool { return embedded[i].startMs < embedded[j].startMs })
		out := make([]any, 0, len(embedded))
		for i, c := range embedded {
			name := c.title
			if name == "" {
				name = fmt.Sprintf("第 %d 章", i+1)
			}
			out = append(out, map[string]any{
				"StartPositionTicks": c.startMs * 10000,
				"Name":               name,
				"ImageDateModified":  "0001-01-01T00:00:00.0000000Z",
			})
		}
		return out
	}
	if !enabled || durationSeconds == nil || *durationSeconds <= 0 {
		return []any{}
	}
	dur := *durationSeconds
	count := 12
	switch {
	case dur < 90:
		count = 0
	case dur < 10*60:
		count = 3
	case dur < 40*60:
		count = 6
	case dur < 90*60:
		count = 8
	case dur < 180*60:
		count = 10
	}
	if count == 0 {
		return []any{}
	}
	out := make([]any, 0, count)
	totalMs := dur * 1000
	for i := 0; i < count; i++ {
		start := int(float64(totalMs) * (0.06 + 0.88*float64(i)/float64(count-1)))
		out = append(out, map[string]any{
			"StartPositionTicks": start * 10000,
			"Name":               fmt.Sprintf("第 %d 章", i+1),
			"ImageDateModified":  "0001-01-01T00:00:00.0000000Z",
		})
	}
	return out
}

func jfDateZ(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(raw) == 10 {
		return raw + "T00:00:00.0000000Z"
	}
	return raw
}

type jfLibrary struct {
	ID         int64
	Name       string
	Kind       string
	Collection string
}

func jfCollectionType(kind string) string {
	switch kind {
	case "movie":
		return "movies"
	case "tv":
		return "tvshows"
	case "video":
		return "homevideos"
	case "photo":
		return "photos"
	default:
		return ""
	}
}

func (a *App) jfVisibleLibraries(ctx context.Context, ownerID int64) ([]jfLibrary, error) {
	visible, err := a.Library.VisibleIDsForOwner(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT id, name, kind FROM library ORDER BY sort_order, id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []jfLibrary
	for rows.Next() {
		var l jfLibrary
		if err := rows.Scan(&l.ID, &l.Name, &l.Kind); err != nil {
			return nil, err
		}
		if visible[l.ID] {
			l.Collection = jfCollectionType(l.Kind)
			out = append(out, l)
		}
	}
	return out, rows.Err()
}

func (a *App) jfServer(ctx context.Context) (settings.JellyfinCompat, error) {
	return a.Store.GetJellyfinCompat(ctx)
}

type jfUserConfig struct {
	PlayDefaultAudioTrack      bool   `json:"PlayDefaultAudioTrack"`
	SubtitleLanguagePreference string `json:"SubtitleLanguagePreference"`
	DisplayMissingEpisodes     bool   `json:"DisplayMissingEpisodes"`
	GroupedFolders             []any  `json:"GroupedFolders"`
	SubtitleMode               string `json:"SubtitleMode"`
	DisplayCollectionsView     bool   `json:"DisplayCollectionsView"`
	EnableLocalPassword        bool   `json:"EnableLocalPassword"`
	OrderedViews               []any  `json:"OrderedViews"`
	LatestItemsExcludes        []any  `json:"LatestItemsExcludes"`
	MyMediaExcludes            []any  `json:"MyMediaExcludes"`
	HidePlayedInLatest         bool   `json:"HidePlayedInLatest"`
	RememberAudioSelections    bool   `json:"RememberAudioSelections"`
	RememberSubtitleSelections bool   `json:"RememberSubtitleSelections"`
	EnableNextEpisodeAutoPlay  bool   `json:"EnableNextEpisodeAutoPlay"`
}

func jfDefaultUserConfig() jfUserConfig {
	return jfUserConfig{
		PlayDefaultAudioTrack: true, SubtitleLanguagePreference: "", DisplayMissingEpisodes: false,
		GroupedFolders: []any{}, SubtitleMode: "Default", DisplayCollectionsView: true,
		EnableLocalPassword: false, OrderedViews: []any{}, LatestItemsExcludes: []any{},
		MyMediaExcludes: []any{}, HidePlayedInLatest: true, RememberAudioSelections: true,
		RememberSubtitleSelections: true, EnableNextEpisodeAutoPlay: true,
	}
}

type jfUserPolicy struct {
	IsAdministrator                bool     `json:"IsAdministrator"`
	IsHidden                       bool     `json:"IsHidden"`
	IsDisabled                     bool     `json:"IsDisabled"`
	BlockedTags                    []string `json:"BlockedTags"`
	AllowedTags                    []string `json:"AllowedTags"`
	EnableUserPreferenceAccess     bool     `json:"EnableUserPreferenceAccess"`
	AccessSchedules                []any    `json:"AccessSchedules"`
	BlockUnratedItems              []any    `json:"BlockUnratedItems"`
	EnableRemoteControlOfOthers    bool     `json:"EnableRemoteControlOfOtherUsers"`
	EnableSharedDeviceControl      bool     `json:"EnableSharedDeviceControl"`
	EnableRemoteAccess             bool     `json:"EnableRemoteAccess"`
	EnableLiveTvManagement         bool     `json:"EnableLiveTvManagement"`
	EnableLiveTvAccess             bool     `json:"EnableLiveTvAccess"`
	EnableMediaPlayback            bool     `json:"EnableMediaPlayback"`
	EnableAudioPlaybackTranscoding bool     `json:"EnableAudioPlaybackTranscoding"`
	EnableVideoPlaybackTranscoding bool     `json:"EnableVideoPlaybackTranscoding"`
	EnablePlaybackRemuxing         bool     `json:"EnablePlaybackRemuxing"`
	ForceRemoteSourceTranscoding   bool     `json:"ForceRemoteSourceTranscoding"`
	EnableContentDeletion          bool     `json:"EnableContentDeletion"`
	EnableContentDeletionFolders   []any    `json:"EnableContentDeletionFromFolders"`
	EnableContentDownloading       bool     `json:"EnableContentDownloading"`
	EnableSyncTranscoding          bool     `json:"EnableSyncTranscoding"`
	EnableMediaConversion          bool     `json:"EnableMediaConversion"`
	EnabledDevices                 []any    `json:"EnabledDevices"`
	EnableAllDevices               bool     `json:"EnableAllDevices"`
	EnabledChannels                []any    `json:"EnabledChannels"`
	EnableAllChannels              bool     `json:"EnableAllChannels"`
	EnabledFolders                 []string `json:"EnabledFolders"`
	EnableAllFolders               bool     `json:"EnableAllFolders"`
	InvalidLoginAttemptCount       int      `json:"InvalidLoginAttemptCount"`
	LoginAttemptsBeforeLockout     int      `json:"LoginAttemptsBeforeLockout"`
	MaxActiveSessions              int      `json:"MaxActiveSessions"`
	EnablePublicSharing            bool     `json:"EnablePublicSharing"`
	BlockedMediaFolders            []any    `json:"BlockedMediaFolders"`
	BlockedChannels                []any    `json:"BlockedChannels"`
	RemoteClientBitrateLimit       int      `json:"RemoteClientBitrateLimit"`
	AuthenticationProviderID       string   `json:"AuthenticationProviderId"`
	PasswordResetProviderID        string   `json:"PasswordResetProviderId"`
	SyncPlayAccess                 string   `json:"SyncPlayAccess"`
	EnableCollectionManagement     bool     `json:"EnableCollectionManagement"`
	EnableSubtitleManagement       bool     `json:"EnableSubtitleManagement"`
	EnableLyricManagement          bool     `json:"EnableLyricManagement"`
}

func jfPolicy(isAdmin, enableAllFolders bool, folders []string, enabledAllDevices bool) jfUserPolicy {
	if folders == nil {
		folders = []string{}
	}
	return jfUserPolicy{
		IsAdministrator: isAdmin, IsHidden: false, IsDisabled: false,
		BlockedTags: []string{}, AllowedTags: []string{}, EnableUserPreferenceAccess: true,
		AccessSchedules: []any{}, BlockUnratedItems: []any{},
		EnableRemoteControlOfOthers: false, EnableSharedDeviceControl: true,
		EnableRemoteAccess: true, EnableLiveTvManagement: true, EnableLiveTvAccess: true,
		EnableMediaPlayback: true, EnableAudioPlaybackTranscoding: true,
		EnableVideoPlaybackTranscoding: true, EnablePlaybackRemuxing: true,
		ForceRemoteSourceTranscoding: false, EnableContentDeletion: false,
		EnableContentDeletionFolders: []any{}, EnableContentDownloading: true,
		EnableSyncTranscoding: true, EnableMediaConversion: true,
		EnabledDevices: []any{}, EnableAllDevices: enabledAllDevices,
		EnabledChannels: []any{}, EnableAllChannels: true,
		EnabledFolders: folders, EnableAllFolders: enableAllFolders,
		InvalidLoginAttemptCount: 0, LoginAttemptsBeforeLockout: -1, MaxActiveSessions: 0,
		EnablePublicSharing: true, BlockedMediaFolders: []any{}, BlockedChannels: []any{},
		RemoteClientBitrateLimit: 0,
		AuthenticationProviderID: "Jellyfin.Server.Implementations.Users.DefaultAuthenticationProvider",
		PasswordResetProviderID:  "Jellyfin.Server.Implementations.Users.DefaultPasswordResetProvider",
		SyncPlayAccess:           "CreateAndJoinGroups", EnableCollectionManagement: false,
		EnableSubtitleManagement: false, EnableLyricManagement: false,
	}
}

type jfUserDTO struct {
	Name                      string       `json:"Name"`
	ServerID                  string       `json:"ServerId"`
	ID                        string       `json:"Id"`
	HasPassword               bool         `json:"HasPassword"`
	HasConfiguredPassword     bool         `json:"HasConfiguredPassword"`
	HasConfiguredEasyPassword bool         `json:"HasConfiguredEasyPassword"`
	EnableAutoLogin           bool         `json:"EnableAutoLogin"`
	Configuration             jfUserConfig `json:"Configuration"`
	Policy                    jfUserPolicy `json:"Policy"`
}

func (a *App) jfUserDTOFor(ctx context.Context, ownerID int64, publicAdmin bool) (*jfUserDTO, error) {
	compat, err := a.jfServer(ctx)
	if err != nil {
		return nil, err
	}
	libs, err := a.jfVisibleLibraries(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	folders := make([]string, 0, len(libs))
	for _, l := range libs {
		folders = append(folders, jfGUID(jfKindLibrary, l.ID, 0, 0))
	}
	isAdmin := ownerID == 0
	name := ""
	guid := jfAdminGUID()
	if isAdmin {
		admin, err := a.Store.GetAdmin(ctx)
		if err != nil {
			return nil, err
		}
		name = admin.Username
	} else {
		member, err := a.Auth.GetMember(ctx, ownerID)
		if err != nil {
			return nil, err
		}
		if member == nil {
			return nil, nil
		}
		name = member.Username
		guid = jfGUID(jfKindMemberUser, member.ID, 0, 0)
	}
	enableAll := false
	if isAdmin && publicAdmin {
		enableAll = true
		folders = []string{}
	}
	return &jfUserDTO{
		Name: name, ServerID: compat.ServerID, ID: guid,
		HasPassword: true, HasConfiguredPassword: true, HasConfiguredEasyPassword: false,
		EnableAutoLogin: false, Configuration: jfDefaultUserConfig(),
		Policy: jfPolicy(isAdmin, enableAll, folders, true),
	}, nil
}

func (a *App) jfMemberIDs(ctx context.Context) ([]int64, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT id FROM member WHERE status = 'active' ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// --- route registration ---

func (a *App) registerJellyfinRoutes(r chi.Router) {
	for _, prefix := range []string{"", "/emby"} {
		a.mountJellyfin(r, prefix)
	}
}

func (a *App) mountJellyfin(r chi.Router, p string) {
	// Public routes.
	r.Get(p+"/System/Info/Public", a.jfSystemInfoPublic)
	r.Get(p+"/System/Ping", a.jfSystemPing)
	r.Post(p+"/System/Ping", a.jfSystemPing)
	r.Get(p+"/QuickConnect/Enabled", a.jfQuickConnectEnabled)
	r.Get(p+"/Branding/Configuration", a.jfBrandingConfiguration)
	r.Get(p+"/Branding/Css", a.jfBrandingCSS)
	r.Get(p+"/Branding/Css.css", a.jfBrandingCSS)
	r.Get(p+"/Users/Public", a.jfUsersPublic)
	r.Post(p+"/Users/AuthenticateByName", a.jfAuthenticateByName)
	r.Get(p+"/Items/{item_id}/Images/{image_type}", a.jfItemImage)
	r.Head(p+"/Items/{item_id}/Images/{image_type}", a.jfItemImage)
	r.Get(p+"/Items/{item_id}/Images/{image_type}/{image_index}", a.jfItemImage)
	r.Head(p+"/Items/{item_id}/Images/{image_type}/{image_index}", a.jfItemImage)

	// Literal item routes must precede /Items/{item_id}.
	r.Get(p+"/Items/Counts", a.jfItemsCounts)
	r.Get(p+"/Items/Latest", a.jfItemsLatest)
	r.Get(p+"/Items/Root", a.jfItemsRoot)
	r.Get(p+"/Items/Filters", a.jfItemsFilters)
	r.Get(p+"/Items/Filters2", a.jfItemsFilters)
	r.Get(p+"/Items", a.jfItems)
	r.Get(p+"/Items/{item_id}", a.jfItemDetail)
	r.Get(p+"/Items/{item_id}/PlaybackInfo", a.jfPlaybackInfo)
	r.Post(p+"/Items/{item_id}/PlaybackInfo", a.jfPlaybackInfo)

	r.Get(p+"/Users/Me", a.jfUsersMe)
	r.Get(p+"/Users/{user_id}/Views", a.jfUserViews)
	r.Get(p+"/Users/{user_id}/Items", a.jfItems)
	r.Get(p+"/Users/{user_id}/Items/Latest", a.jfItemsLatest)
	r.Get(p+"/Users/{user_id}/Items/Root", a.jfItemsRoot)
	r.Get(p+"/Users/{user_id}/Items/Resume", a.jfResumeItems)
	r.Get(p+"/Users/{user_id}/Items/{item_id}", a.jfItemDetail)
	r.Get(p+"/Users/{user_id}", a.jfUserByID)

	r.Get(p+"/UserViews", a.jfUserViews)
	r.Get(p+"/UserViews/GroupingOptions", a.jfEmptyArray)
	r.Get(p+"/UserItems/Resume", a.jfResumeItems)
	r.Get(p+"/Shows/NextUp", a.jfResumeEmpty)
	r.Get(p+"/Shows/{series_id}/Episodes", a.jfShowEpisodes)
	r.Get(p+"/Shows/{series_id}/Seasons", a.jfShowSeasons)
	r.Get(p+"/DisplayPreferences/{display_preferences_id}", a.jfDisplayPreferences)
	r.Post(p+"/DisplayPreferences/{display_preferences_id}", a.jfDisplayPreferencesUpdate)
	r.Get(p+"/Sessions", a.jfEmptyArray)
	r.Get(p+"/Plugins", a.jfEmptyArray)
	r.Get(p+"/Packages", a.jfEmptyArray)
	r.Get(p+"/System/Info", a.jfSystemInfo)
	r.Get(p+"/System/Endpoint", a.jfEmptyArray)
	r.Get(p+"/Library/VirtualFolders", a.jfEmptyArray)
	r.Get(p+"/Persons", a.jfPersons)
	r.Get(p+"/Search/Hints", a.jfSearchHints)
	r.Get(p+"/MediaSegments/{item_id}", a.jfMediaSegments)
	r.Post(p+"/Sessions/Playing", a.jfNoContent)
	r.Post(p+"/Sessions/Playing/Progress", a.jfNoContent)
	r.Post(p+"/Sessions/Playing/Ping", a.jfNoContent)
	r.Post(p+"/Sessions/Playing/Stopped", a.jfNoContent)
	r.Post(p+"/Sessions/Capabilities", a.jfNoContent)
	r.Post(p+"/Sessions/Capabilities/Full", a.jfNoContent)
	r.Post(p+"/PlayingItems/{item_id}", a.jfNoContent)
	r.Post(p+"/PlayingItems/{item_id}/Progress", a.jfNoContent)
	r.Delete(p+"/PlayingItems/{item_id}", a.jfNoContent)
	r.Post(p+"/Users/{user_id}/PlayingItems/{item_id}", a.jfNoContent)
	r.Post(p+"/Users/{user_id}/PlayingItems/{item_id}/Progress", a.jfNoContent)
	r.Delete(p+"/Users/{user_id}/PlayingItems/{item_id}", a.jfNoContent)
	r.Post(p+"/UserFavoriteItems/{item_id}", a.jfNoContent)
	r.Delete(p+"/UserFavoriteItems/{item_id}", a.jfNoContent)
	r.Post(p+"/UserPlayedItems/{item_id}", a.jfNoContent)
	r.Delete(p+"/UserPlayedItems/{item_id}", a.jfNoContent)
	r.Post(p+"/Users/{user_id}/FavoriteItems/{item_id}", a.jfNoContent)
	r.Delete(p+"/Users/{user_id}/FavoriteItems/{item_id}", a.jfNoContent)
	r.Post(p+"/Users/{user_id}/PlayedItems/{item_id}", a.jfNoContent)
	r.Delete(p+"/Users/{user_id}/PlayedItems/{item_id}", a.jfNoContent)
	r.Get(p+"/Videos/{item_id}/stream", a.jfVideoStream)
	r.Head(p+"/Videos/{item_id}/stream", a.jfVideoStream)
	r.Get(p+"/Videos/{item_id}/stream.{container}", a.jfVideoStream)
	r.Head(p+"/Videos/{item_id}/stream.{container}", a.jfVideoStream)
	r.Get(p+"/Videos/{item_id}/main.m3u8", a.jfUnsupportedMedia)
	r.Get(p+"/Videos/{item_id}/master.m3u8", a.jfUnsupportedMedia)
	r.Get(p+"/Videos/{item_id}/hls1/main/{name}", a.jfUnsupportedMedia)
}

// --- public handlers ---

func (a *App) jfSystemInfoPublic(w http.ResponseWriter, r *http.Request) {
	compat, err := a.jfServer(r.Context())
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"LocalAddress": httpBaseURL(r), "ServerName": compat.ServerName, "Version": jfVersion,
		"ProductName": "Jellyfin Server", "OperatingSystem": "", "Id": compat.ServerID,
		"StartupWizardCompleted": true,
	})
}

func (a *App) jfSystemInfo(w http.ResponseWriter, r *http.Request) {
	compat, err := a.jfServer(r.Context())
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	port := 0
	if _, p, err := net.SplitHostPort(r.Host); err == nil {
		port, _ = strconv.Atoi(p)
	}
	if port == 0 {
		host, p2, err := net.SplitHostPort(r.Host)
		_ = host
		if err == nil {
			port, _ = strconv.Atoi(p2)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"LocalAddress": httpBaseURL(r), "ServerName": compat.ServerName, "Version": jfVersion,
		"ProductName": "Jellyfin Server", "OperatingSystem": "", "Id": compat.ServerID,
		"StartupWizardCompleted": true, "HasPendingRestart": false, "IsShuttingDown": false,
		"SupportsLibraryMonitor": false, "WebSocketPortNumber": port, "CompletedInstallations": []any{},
	})
}

func (a *App) jfSystemPing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, "Jellyfin Server")
}

func (a *App) jfQuickConnectEnabled(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, false)
}

func (a *App) jfBrandingConfiguration(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"SplashscreenEnabled": false})
}

func (a *App) jfBrandingCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte("/* MovieClaw Jellyfin compatibility layer */\n"))
	}
}

func (a *App) jfUsersPublic(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	users := []jfUserDTO{}
	admin, err := a.jfUserDTOFor(ctx, 0, true)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if admin != nil {
		users = append(users, *admin)
	}
	ids, err := a.jfMemberIDs(ctx)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	for _, id := range ids {
		u, err := a.jfUserDTOFor(ctx, id, false)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		if u != nil {
			users = append(users, *u)
		}
	}
	writeJSON(w, http.StatusOK, users)
}

type jfSessionInfo struct {
	ID                    string   `json:"Id"`
	UserID                string   `json:"UserId"`
	UserName              string   `json:"UserName"`
	Client                string   `json:"Client"`
	DeviceID              string   `json:"DeviceId"`
	DeviceName            string   `json:"DeviceName"`
	ApplicationVersion    string   `json:"ApplicationVersion"`
	ServerID              string   `json:"ServerId"`
	PlayableMediaTypes    []string `json:"PlayableMediaTypes"`
	SupportedCommands     []string `json:"SupportedCommands"`
	LastActivityDate      string   `json:"LastActivityDate"`
	LastPlaybackCheckIn   string   `json:"LastPlaybackCheckIn"`
	IsActive              bool     `json:"IsActive"`
	SupportsMediaControl  bool     `json:"SupportsMediaControl"`
	SupportsRemoteControl bool     `json:"SupportsRemoteControl"`
	HasCustomDeviceName   bool     `json:"HasCustomDeviceName"`
}

type jfLoginResponse struct {
	User        *jfUserDTO    `json:"User"`
	SessionInfo jfSessionInfo `json:"SessionInfo"`
	AccessToken string        `json:"AccessToken"`
	ServerID    string        `json:"ServerId"`
}

func (a *App) jfAuthenticateByName(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hdr := r.Header.Get("Authorization")
	if hdr == "" {
		hdr = r.Header.Get("X-Emby-Authorization")
	}
	client, device, deviceID, version, _ := parseJFAuthorization(hdr)
	if client == "" || device == "" || deviceID == "" || version == "" {
		jfTextError(w, http.StatusBadRequest, "Error processing request.")
		return
	}
	body, err := readBody(r)
	if err != nil {
		jfTextError(w, http.StatusBadRequest, "Error processing request.")
		return
	}
	username, password := "", ""
	if obj, ok := parseJSONObject(body); ok {
		for k, v := range obj {
			lk := strings.ToLower(k)
			if s, ok := v.(string); ok {
				if lk == "username" {
					username = s
				} else if lk == "pw" {
					password = s
				}
			}
		}
	}
	admin, member, err := a.Auth.Authenticate(ctx, username, password)
	if err != nil {
		jfTextError(w, http.StatusUnauthorized, "Error processing request.")
		return
	}
	ownerID := int64(0)
	if member != nil {
		ownerID = member.ID
	}
	_ = admin
	compat, err := a.jfServer(ctx)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	token := randomHex(16)
	now := settings.FormatDBTime(nowUTC())
	var existingID int64
	err = a.DB.SQL.QueryRowContext(ctx, "SELECT id FROM jellyfin_device WHERE device_id = ?", deviceID).Scan(&existingID)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = a.DB.SQL.ExecContext(ctx, `INSERT INTO jellyfin_device
(created_at, updated_at, token, device_id, client, device_name, version, last_seen_at, member_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, now, now, token, deviceID, client, device, version, now, ownerID)
	} else if err == nil {
		_, err = a.DB.SQL.ExecContext(ctx, `UPDATE jellyfin_device
SET updated_at = ?, token = ?, client = ?, device_name = ?, version = ?, last_seen_at = ?, member_id = ?
WHERE id = ?`, now, token, client, device, version, now, ownerID, existingID)
	}
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	userDTO, err := a.jfUserDTOFor(ctx, ownerID, false)
	if err != nil || userDTO == nil {
		jfEmpty(w, 500)
		return
	}
	sessionTime := jfTimestamp(nowUTC())
	session := jfSessionInfo{
		ID: randomHex(16), UserID: userDTO.ID, UserName: userDTO.Name, Client: client,
		DeviceID: deviceID, DeviceName: device, ApplicationVersion: version, ServerID: compat.ServerID,
		PlayableMediaTypes: []string{}, SupportedCommands: []string{},
		LastActivityDate: sessionTime, LastPlaybackCheckIn: sessionTime, IsActive: true,
		SupportsMediaControl: false, SupportsRemoteControl: false, HasCustomDeviceName: false,
	}
	writeJSON(w, http.StatusOK, jfLoginResponse{
		User: userDTO, SessionInfo: session, AccessToken: token, ServerID: compat.ServerID,
	})
}

func (a *App) jfItemImage(w http.ResponseWriter, r *http.Request) {
	jfEmpty(w, http.StatusNotFound)
}

// --- users ---

func (a *App) jfCurrentOwner(r *http.Request) int64 {
	if id := jfIdentityFromContext(r.Context()); id != nil {
		return id.MemberID
	}
	return 0
}

func (a *App) jfUsersMe(w http.ResponseWriter, r *http.Request) {
	u, err := a.jfUserDTOFor(r.Context(), a.jfCurrentOwner(r), false)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if u == nil {
		jfEmpty(w, 401)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

func (a *App) jfUserByID(w http.ResponseWriter, r *http.Request) {
	kind, id, _, _, ok := jfParseGUID(chi.URLParam(r, "user_id"))
	if !ok {
		jfEmpty(w, 404)
		return
	}
	var ownerID int64
	switch kind {
	case jfKindFixed:
		if id != jfFixedUserID {
			jfEmpty(w, 404)
			return
		}
		ownerID = 0
	case jfKindMemberUser:
		ownerID = id
	default:
		jfEmpty(w, 404)
		return
	}
	u, err := a.jfUserDTOFor(r.Context(), ownerID, false)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if u == nil {
		jfEmpty(w, 404)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

// --- items & views ---

func (a *App) jfQueryResult(items []any, total, start int) map[string]any {
	return map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": start}
}

func (a *App) jfLibraryFolderDTO(ctx context.Context, lib jfLibrary, serverID string, ownerID int64) map[string]any {
	ids, _ := a.libraryItemIDs(ctx, lib.ID)
	count := len(ids)
	guid := jfGUID(jfKindLibrary, lib.ID, 0, 0)
	return map[string]any{
		"Name": lib.Name, "ServerId": serverID, "Id": guid, "Type": "CollectionFolder",
		"MediaType": "Unknown", "IsFolder": true, "CollectionType": lib.Collection,
		"ImageTags": map[string]any{}, "BackdropImageTags": []any{}, "ParentId": jfRootGUID(),
		"ChildCount": count, "RecursiveItemCount": count,
		"UserData": map[string]any{
			"PlaybackPositionTicks": 0, "PlayCount": 0, "IsFavorite": false, "Played": false,
			"Key": guid, "ItemId": guid,
		},
	}
}

func (a *App) jfCollectionsFolderDTO(serverID string) map[string]any {
	guid := jfCollectionsGUID()
	return map[string]any{
		"Name": "合集", "ServerId": serverID, "Id": guid, "Type": "CollectionFolder",
		"MediaType": "Unknown", "IsFolder": true, "CollectionType": "boxsets",
		"ImageTags": map[string]any{}, "BackdropImageTags": []any{}, "ParentId": jfRootGUID(),
		"UserData": map[string]any{
			"PlaybackPositionTicks": 0, "PlayCount": 0, "IsFavorite": false, "Played": false,
			"Key": guid, "ItemId": guid,
		},
	}
}

func posterTag(source, posterPath string) string {
	if posterPath == "" {
		return ""
	}
	sum := md5.Sum([]byte(source + ":" + posterPath))
	return hex.EncodeToString(sum[:])
}

func (a *App) jfUserData(ctx context.Context, itemID int64, season, episode int, ownerID int64, serverIDUnused string) map[string]any {
	var pos, played, playCount, fav int64
	var lastPlayed sql.NullString
	err := a.DB.SQL.QueryRowContext(ctx, `
SELECT position_ms, played, play_count, is_favorite, last_played_at FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		ownerID, itemID, season, episode).Scan(&pos, &played, &playCount, &fav, &lastPlayed)
	ud := map[string]any{
		"PlaybackPositionTicks": pos * 10000,
		"PlayCount":             playCount,
		"IsFavorite":            fav != 0,
		"Played":                played != 0,
	}
	if err != nil {
		ud["Played"] = false
	}
	return ud
}

func (a *App) jfItemSummaryDTO(ctx context.Context, li *loadedItem, serverID string, ownerID int64) map[string]any {
	guid := jfGUID(jfKindItem, li.view.MediaItemID, 0, 0)
	base := map[string]any{
		"Name": li.view.Title, "ServerId": serverID, "Id": guid,
	}
	var runTicks int64
	for i := range li.files {
		if li.files[i].DurationSeconds != nil {
			runTicks = int64(*li.files[i].DurationSeconds) * 10000000
			break
		}
	}
	if li.view.Kind == "tv" {
		base["Type"] = "Series"
		base["MediaType"] = "Unknown"
		base["IsFolder"] = true
		base["LocationType"] = "FileSystem"
		if li.view.Year != nil {
			base["ProductionYear"] = *li.view.Year
		}
		status := "Continuing"
		if li.view.AirStatus != nil && *li.view.AirStatus == "ended" {
			status = "Ended"
		}
		base["Status"] = status
		if runTicks > 0 {
			base["RunTimeTicks"] = runTicks
		}
		if li.view.ReleaseDate != nil {
			base["PremiereDate"] = jfDateZ(*li.view.ReleaseDate)
		}
		base["PrimaryImageAspectRatio"] = li.view.PrimaryAspect
		tags := map[string]any{}
		if tag := posterTag(li.view.Source, li.posterPath); tag != "" {
			tags["Primary"] = tag
		}
		base["ImageTags"] = tags
		base["BackdropImageTags"] = []any{}
		ud := a.jfUserData(ctx, li.view.MediaItemID, 0, 0, ownerID, serverID)
		ud["UnplayedItemCount"] = li.view.EpisodeCount
		ud["Key"] = guid
		ud["ItemId"] = guid
		if _, hasPos := ud["PlaybackPositionTicks"].(int64); !hasPos || ud["PlaybackPositionTicks"].(int64) == 0 {
			ud["PlayedPercentage"] = 0.0
			ud["Played"] = false
		}
		base["UserData"] = ud
		return base
	}
	base["Type"] = "Movie"
	base["MediaType"] = "Video"
	base["IsFolder"] = false
	base["LocationType"] = "FileSystem"
	base["VideoType"] = "VideoFile"
	if li.files != nil && len(li.files) > 0 && li.files[0].Container != nil {
		base["Container"] = *li.files[0].Container
	}
	if li.view.Year != nil {
		base["ProductionYear"] = *li.view.Year
	}
	if runTicks > 0 {
		base["RunTimeTicks"] = runTicks
	}
	if li.view.ReleaseDate != nil {
		base["PremiereDate"] = jfDateZ(*li.view.ReleaseDate)
	}
	base["PrimaryImageAspectRatio"] = li.view.PrimaryAspect
	tags := map[string]any{}
	if tag := posterTag(li.view.Source, li.posterPath); tag != "" {
		tags["Primary"] = tag
	}
	base["ImageTags"] = tags
	base["BackdropImageTags"] = []any{}
	ud := a.jfUserData(ctx, li.view.MediaItemID, 0, 0, ownerID, serverID)
	ud["Key"] = guid
	ud["ItemId"] = guid
	if pos, _ := ud["PlaybackPositionTicks"].(int64); pos > 0 && runTicks > 0 {
		ud["PlayedPercentage"] = float64(pos) / float64(runTicks) * 100
	}
	if li.view.IsFavorite {
		ud["IsFavorite"] = true
	}
	var lastPlayed sql.NullString
	if err := a.DB.SQL.QueryRowContext(ctx, `SELECT last_played_at FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = 0 AND episode_number = 0`, ownerID, li.view.MediaItemID).Scan(&lastPlayed); err == nil && lastPlayed.Valid {
		ud["LastPlayedDate"] = jfTimestampFromDB(lastPlayed.String)
	}
	base["UserData"] = ud
	return base
}

func (a *App) jfEpisodeDTO(ctx context.Context, li *loadedItem, season, episode int, serverID string, ownerID int64) map[string]any {
	var epName, airDate string
	var epNumber int
	var overview, still sql.NullString
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT episode_number, name, overview, air_date FROM media_episode
WHERE media_item_id = ? AND season_number = ? AND episode_number = ?`, li.view.MediaItemID, season, episode).Scan(&epNumber, &epName, &overview, &airDate)
	if err != nil {
		epNumber = episode
		epName = fmt.Sprintf("第 %d 集", episode)
	}
	_ = still
	var seasonName string
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT name FROM media_season WHERE media_item_id = ? AND season_number = ?", li.view.MediaItemID, season).Scan(&seasonName)
	if seasonName == "" {
		seasonName = fmt.Sprintf("第 %d 季", season)
	}
	guid := jfGUID(jfKindEpisode, li.view.MediaItemID, season, episode)
	seasonGUID := jfGUID(jfKindSeason, li.view.MediaItemID, season, 0)
	itemGUID := jfGUID(jfKindItem, li.view.MediaItemID, 0, 0)
	var runTicks int64
	for i := range li.files {
		f := &li.files[i]
		if f.SeasonNumber == season && f.EpisodeNumber == episode && f.DurationSeconds != nil {
			runTicks = int64(*f.DurationSeconds) * 10000000
		}
	}
	dto := map[string]any{
		"Name": epName, "ServerId": serverID, "Id": guid, "Type": "Episode",
		"MediaType": "Video", "IsFolder": false, "LocationType": "FileSystem",
		"VideoType": "VideoFile", "IndexNumber": epNumber, "ParentIndexNumber": season,
		"SeriesId": itemGUID, "SeasonId": seasonGUID, "SeriesName": li.view.Title,
		"SeasonName": seasonName, "ImageTags": map[string]any{}, "BackdropImageTags": []any{},
	}
	for i := range li.files {
		if li.files[i].SeasonNumber == season && li.files[i].EpisodeNumber == episode && li.files[i].Container != nil {
			dto["Container"] = *li.files[i].Container
			break
		}
	}
	if airDate != "" {
		dto["PremiereDate"] = jfDateZ(apiDate(airDate))
	}
	if li.view.Year != nil {
		dto["ProductionYear"] = *li.view.Year
	}
	if runTicks > 0 {
		dto["RunTimeTicks"] = runTicks
	}
	ud := a.jfUserData(ctx, li.view.MediaItemID, season, episode, ownerID, serverID)
	ud["Key"] = guid
	ud["ItemId"] = guid
	dto["UserData"] = ud
	return dto
}

func (a *App) jfSeasonDTO(ctx context.Context, li *loadedItem, season int, serverID string, ownerID int64) map[string]any {
	var seasonName, airDate string
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT name, air_date FROM media_season WHERE media_item_id = ? AND season_number = ?", li.view.MediaItemID, season).Scan(&seasonName, &airDate)
	if seasonName == "" {
		seasonName = fmt.Sprintf("第 %d 季", season)
	}
	guid := jfGUID(jfKindSeason, li.view.MediaItemID, season, 0)
	var epCount int
	_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM media_episode WHERE media_item_id = ? AND season_number = ?", li.view.MediaItemID, season).Scan(&epCount)
	if epCount == 0 {
		seen := map[int]bool{}
		for i := range li.files {
			if li.files[i].SeasonNumber == season && li.files[i].EpisodeNumber > 0 {
				seen[li.files[i].EpisodeNumber] = true
			}
		}
		epCount = len(seen)
	}
	dto := map[string]any{
		"Name": seasonName, "ServerId": serverID, "Id": guid, "Type": "Season",
		"MediaType": "Unknown", "IsFolder": true, "LocationType": "FileSystem",
		"IndexNumber": season, "SeriesId": jfGUID(jfKindItem, li.view.MediaItemID, 0, 0),
		"SeriesName": li.view.Title, "ChildCount": epCount,
	}
	if airDate != "" {
		dto["PremiereDate"] = jfDateZ(apiDate(airDate))
	}
	if li.view.Year != nil {
		dto["ProductionYear"] = *li.view.Year
	}
	dto["ImageTags"] = map[string]any{}
	dto["BackdropImageTags"] = []any{}
	ud := a.jfUserData(ctx, li.view.MediaItemID, 0, 0, ownerID, serverID)
	ud["UnplayedItemCount"] = epCount
	ud["Key"] = guid
	ud["ItemId"] = guid
	ud["PlayedPercentage"] = 0.0
	ud["Played"] = false
	dto["UserData"] = ud
	return dto
}

func (a *App) jfUserViews(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	if uid := chi.URLParam(r, "user_id"); uid != "" {
		kind, id, _, _, ok := jfParseGUID(uid)
		if !ok {
			jfEmpty(w, 404)
			return
		}
		if kind == jfKindFixed && id == jfFixedUserID {
			ownerID = 0
		} else if kind == jfKindMemberUser {
			ownerID = id
		} else {
			jfEmpty(w, 404)
			return
		}
	}
	compat, err := a.jfServer(ctx)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	libs, err := a.jfVisibleLibraries(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	items := make([]any, 0, len(libs)+1)
	for _, l := range libs {
		items = append(items, a.jfLibraryFolderDTO(ctx, l, compat.ServerID, ownerID))
	}
	items = append(items, a.jfCollectionsFolderDTO(compat.ServerID))
	writeJSON(w, http.StatusOK, a.jfQueryResult(items, len(items), 0))
}

func (a *App) jfItemsRoot(w http.ResponseWriter, r *http.Request) {
	compat, err := a.jfServer(r.Context())
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Name": "Media Folders", "ServerId": compat.ServerID, "Id": jfRootGUID(),
		"Type": "UserRootFolder", "MediaType": "Unknown", "IsFolder": true,
	})
}

func (a *App) jfItems(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	if uid := chi.URLParam(r, "user_id"); uid != "" {
		kind, id, _, _, ok := jfParseGUID(uid)
		if !ok {
			jfEmpty(w, 404)
			return
		}
		if kind == jfKindFixed && id == jfFixedUserID {
			ownerID = 0
		} else if kind == jfKindMemberUser {
			ownerID = id
		} else {
			jfEmpty(w, 404)
			return
		}
	}
	compat, err := a.jfServer(ctx)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	libs, err := a.jfVisibleLibraries(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	q := r.URL.Query()
	parent := strings.TrimSpace(q.Get("ParentId"))
	start := 0
	if v, err := strconv.Atoi(q.Get("StartIndex")); err == nil && v > 0 {
		start = v
	}
	limit := 0
	if v, err := strconv.Atoi(q.Get("Limit")); err == nil && v > 0 {
		limit = v
	}
	includeTypes := map[string]bool{}
	for _, t := range strings.Split(q.Get("IncludeItemTypes"), ",") {
		t = strings.TrimSpace(t)
		if t != "" {
			includeTypes[strings.ToLower(t)] = true
		}
	}
	search := strings.ToLower(strings.TrimSpace(q.Get("SearchTerm")))
	filterDTO := func(items []any, itemTypes []string) []any {
		if search == "" && len(includeTypes) == 0 {
			return items
		}
		out := make([]any, 0, len(items))
		for i, it := range items {
			m, _ := it.(map[string]any)
			name, _ := m["Name"].(string)
			if search != "" && !strings.Contains(strings.ToLower(name), search) {
				continue
			}
			if len(includeTypes) > 0 && i < len(itemTypes) && !includeTypes[strings.ToLower(itemTypes[i])] {
				continue
			}
			out = append(out, it)
		}
		return out
	}
	_ = filterDTO
	var items []any
	var types []string
	paginate := func() {
		total := len(items)
		_slice := items
		if start > total {
			start = total
		}
		_slice = _slice[start:]
		if limit > 0 && limit < len(_slice) {
			_slice = _slice[:limit]
		}
		if _slice == nil {
			_slice = []any{}
		}
		writeJSON(w, http.StatusOK, a.jfQueryResult(_slice, total, start))
	}
	if parent == "" || parent == jfRootGUID() {
		for _, l := range libs {
			items = append(items, a.jfLibraryFolderDTO(ctx, l, compat.ServerID, ownerID))
			types = append(types, "CollectionFolder")
		}
		paginate()
		return
	}
	if parent == jfCollectionsGUID() {
		paginate()
		return
	}
	kind, id, season, episode, ok := jfParseGUID(parent)
	if !ok {
		jfEmpty(w, 404)
		return
	}
	switch kind {
	case jfKindLibrary:
		var target *jfLibrary
		for i := range libs {
			if libs[i].ID == id {
				target = &libs[i]
			}
		}
		if target == nil {
			jfEmpty(w, 404)
			return
		}
		loaded, err := a.loadLibraryItems(ctx, id, ownerID)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		for i := range loaded {
			li := &loaded[i]
			if li.view.Kind == "tv" {
				// episodes for tv libraries are shown when requested; series by default
				dto := a.jfItemSummaryDTO(ctx, li, compat.ServerID, ownerID)
				items = append(items, dto)
				types = append(types, "Series")
			} else {
				items = append(items, a.jfItemSummaryDTO(ctx, li, compat.ServerID, ownerID))
				types = append(types, "Movie")
			}
		}
		items, _ = filterByTypesAndSearch(items, types, includeTypes, search)
		paginate()
		return
	case jfKindItem:
		// Find item in visible libraries.
		var li *loadedItem
		for _, l := range libs {
			loaded, err := a.loadItem(ctx, l.ID, id, ownerID)
			if err == nil && loaded != nil {
				li = loaded
				break
			}
		}
		if li == nil {
			jfEmpty(w, 404)
			return
		}
		if li.view.Kind == "tv" {
			for _, s := range li.view.Seasons {
				items = append(items, a.jfSeasonDTO(ctx, li, s, compat.ServerID, ownerID))
				types = append(types, "Season")
			}
		} else {
			items = append(items, a.jfItemSummaryDTO(ctx, li, compat.ServerID, ownerID))
			types = append(types, "Movie")
		}
		items, _ = filterByTypesAndSearch(items, types, includeTypes, search)
		paginate()
		return
	case jfKindSeason:
		var li *loadedItem
		for _, l := range libs {
			loaded, err := a.loadItem(ctx, l.ID, id, ownerID)
			if err == nil && loaded != nil {
				li = loaded
				break
			}
		}
		if li == nil {
			jfEmpty(w, 404)
			return
		}
		epSet := map[int]bool{}
		rows, err := a.DB.SQL.QueryContext(ctx, "SELECT episode_number FROM media_episode WHERE media_item_id = ? AND season_number = ? ORDER BY episode_number", id, season)
		if err == nil {
			for rows.Next() {
				var e int
				if rows.Scan(&e) == nil {
					epSet[e] = true
				}
			}
			_ = rows.Close()
		}
		if len(epSet) == 0 {
			for i := range li.files {
				if li.files[i].SeasonNumber == season && li.files[i].EpisodeNumber > 0 {
					epSet[li.files[i].EpisodeNumber] = true
				}
			}
		}
		var eps []int
		for e := range epSet {
			eps = append(eps, e)
		}
		sortInts(eps)
		for _, e := range eps {
			items = append(items, a.jfEpisodeDTO(ctx, li, season, e, compat.ServerID, ownerID))
			types = append(types, "Episode")
		}
		items, _ = filterByTypesAndSearch(items, types, includeTypes, search)
		paginate()
		return
	case jfKindEpisode:
		_ = episode
		jfEmpty(w, 404)
		return
	}
	jfEmpty(w, 404)
}

func sortInts(v []int) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j] < v[j-1]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

func filterByTypesAndSearch(items []any, types []string, includeTypes map[string]bool, search string) ([]any, []string) {
	if search == "" && len(includeTypes) == 0 {
		return items, types
	}
	out := make([]any, 0, len(items))
	outTypes := make([]string, 0, len(types))
	for i, it := range items {
		m, _ := it.(map[string]any)
		name, _ := m["Name"].(string)
		if search != "" && !strings.Contains(strings.ToLower(name), search) {
			continue
		}
		if len(includeTypes) > 0 && i < len(types) && !includeTypes[strings.ToLower(types[i])] {
			continue
		}
		out = append(out, it)
		if i < len(types) {
			outTypes = append(outTypes, types[i])
		}
	}
	return out, outTypes
}

func (a *App) jfItemsCounts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	libs, err := a.jfVisibleLibraries(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	movies, series, episodes := 0, 0, 0
	for _, l := range libs {
		loaded, err := a.loadLibraryItems(ctx, l.ID, ownerID)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		for i := range loaded {
			switch loaded[i].view.Kind {
			case "movie":
				movies++
			case "tv":
				series++
				var cnt int
				_ = a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM media_episode WHERE media_item_id = ?", loaded[i].view.MediaItemID).Scan(&cnt)
				if cnt == 0 {
					cnt = loaded[i].view.EpisodeCount
				}
				episodes += cnt
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"MovieCount": movies, "SeriesCount": series, "EpisodeCount": episodes,
		"ArtistCount": 0, "ProgramCount": 0, "TrailerCount": 0, "SongCount": 0,
		"AlbumCount": 0, "MusicVideoCount": 0, "BoxSetCount": 0, "BookCount": 0,
		"ItemCount": movies + series + episodes,
	})
}

func (a *App) jfItemsLatest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	compat, err := a.jfServer(ctx)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	libs, err := a.jfVisibleLibraries(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	limit := 20
	if v, err := strconv.Atoi(r.URL.Query().Get("Limit")); err == nil && v > 0 {
		limit = v
	}
	parent := strings.TrimSpace(r.URL.Query().Get("ParentId"))
	if parent != "" && parent != jfRootGUID() {
		pk, pid, _, _, pok := jfParseGUID(parent)
		if !pok {
			jfEmpty(w, 404)
			return
		}
		if pk == jfKindLibrary {
			filtered := libs[:0]
			for _, l := range libs {
				if l.ID == pid {
					filtered = append(filtered, l)
				}
			}
			if len(filtered) == 0 {
				jfEmpty(w, 404)
				return
			}
			libs = filtered
		} else if pk == jfKindItem {
			// Latest scoped to a series: its episodes.
			li, _, lerr := a.findVisibleLoadedItem(ctx, ownerID, pid)
			if lerr != nil {
				jfEmpty(w, 500)
				return
			}
			if li == nil {
				jfEmpty(w, 404)
				return
			}
			out := []any{}
			rows, qerr := a.DB.SQL.QueryContext(ctx, `SELECT season_number, episode_number FROM media_episode WHERE media_item_id = ? ORDER BY season_number, episode_number`, pid)
			if qerr == nil {
				for rows.Next() {
					var sn, en int
					if rows.Scan(&sn, &en) == nil && len(out) < limit {
						out = append(out, a.jfEpisodeDTO(ctx, li, sn, en, compat.ServerID, ownerID))
					}
				}
				_ = rows.Close()
			}
			writeJSON(w, http.StatusOK, out)
			return
		} else {
			jfEmpty(w, 404)
			return
		}
	}
	items := []any{}
	for _, l := range libs {
		loaded, err := a.loadLibraryItems(ctx, l.ID, ownerID)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		for i := range loaded {
			li := &loaded[i]
			if li.view.Kind == "tv" {
				for _, s := range li.view.Seasons {
					var eps []int
					rows, err := a.DB.SQL.QueryContext(ctx, "SELECT episode_number FROM media_episode WHERE media_item_id = ? AND season_number = ? ORDER BY episode_number", li.view.MediaItemID, s)
					if err == nil {
						for rows.Next() {
							var e int
							if rows.Scan(&e) == nil {
								eps = append(eps, e)
							}
						}
						_ = rows.Close()
					}
					for _, e := range eps {
						if len(items) >= limit {
							break
						}
						items = append(items, a.jfEpisodeDTO(ctx, li, s, e, compat.ServerID, ownerID))
					}
				}
			} else {
				if len(items) >= limit {
					break
				}
				items = append(items, a.jfItemSummaryDTO(ctx, li, compat.ServerID, ownerID))
			}
		}
	}
	writeJSON(w, http.StatusOK, items)
}

func (a *App) jfItemsFilters(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"Genres": []any{}, "Tags": []any{}, "OfficialRatings": []any{}, "Years": []any{}})
}

func (a *App) jfEmptyArray(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, []any{})
}
func (a *App) jfNoContent(w http.ResponseWriter, r *http.Request) { jfEmpty(w, http.StatusNoContent) }
func (a *App) jfUnsupportedMedia(w http.ResponseWriter, r *http.Request) {
	jfEmpty(w, http.StatusNotFound)
}
func (a *App) jfResumeEmpty(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
}

func (a *App) jfResumeItems(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	if uid := chi.URLParam(r, "user_id"); uid != "" {
		kind, id, _, _, ok := jfParseGUID(uid)
		if !ok {
			jfEmpty(w, 404)
			return
		}
		if kind == jfKindFixed && id == jfFixedUserID {
			ownerID = 0
		} else if kind == jfKindMemberUser {
			ownerID = id
		} else {
			jfEmpty(w, 404)
			return
		}
	}
	compat, err := a.jfServer(ctx)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	visible, err := a.Library.VisibleIDsForOwner(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	start := 0
	if v, err := strconv.Atoi(r.URL.Query().Get("startIndex")); err == nil && v > 0 {
		start = v
	}
	limit := -1
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v >= 0 {
		limit = v
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT ps.media_item_id, ps.season_number, ps.episode_number, mi.kind
FROM playback_state ps
JOIN media_item mi ON mi.id = ps.media_item_id
WHERE ps.member_id = ? AND ps.position_ms > 0
  AND EXISTS (
    SELECT 1 FROM library_file lf
    WHERE lf.media_item_id = ps.media_item_id
      AND lf.season_number = ps.season_number
      AND lf.episode_number = ps.episode_number
      AND lf.ignored_at IS NULL
      AND lf.state IN ('in_place','kept')
  )
  AND ((mi.kind = 'movie' AND ps.season_number = 0 AND ps.episode_number = 0) OR mi.kind = 'tv')
ORDER BY COALESCE(ps.last_played_at, mi.created_at) DESC, ps.media_item_id ASC,
         ps.season_number ASC, ps.episode_number ASC`, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	type resumeRow struct {
		itemID  int64
		season  int
		episode int
		kind    string
	}
	var all []resumeRow
	for rows.Next() {
		var rr resumeRow
		if rows.Scan(&rr.itemID, &rr.season, &rr.episode, &rr.kind) == nil {
			// Filter to visible libraries using a representative file.
			var libID int64
			if err := a.DB.SQL.QueryRowContext(ctx, `SELECT library_id FROM library_file
WHERE media_item_id = ? AND season_number = ? AND episode_number = ? AND ignored_at IS NULL LIMIT 1`,
				rr.itemID, rr.season, rr.episode).Scan(&libID); err == nil && visible[libID] {
				all = append(all, rr)
			}
		}
	}
	_ = rows.Close()
	total := len(all)
	if start > total {
		start = total
	}
	page := all[start:]
	if limit >= 0 && limit < len(page) {
		page = page[:limit]
	}
	out := []any{}
	for _, rr := range page {
		li, _, err := a.findVisibleLoadedItem(ctx, ownerID, rr.itemID)
		if err != nil || li == nil {
			continue
		}
		if rr.kind == "tv" {
			out = append(out, a.jfEpisodeDTO(ctx, li, rr.season, rr.episode, compat.ServerID, ownerID))
		} else {
			out = append(out, a.jfItemSummaryDTO(ctx, li, compat.ServerID, ownerID))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"Items": out, "TotalRecordCount": total, "StartIndex": start})
}
func (a *App) jfPersons(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
}
func (a *App) jfSearchHints(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"SearchHints": []any{}, "TotalRecordCount": 0})
}
func (a *App) jfMediaSegments(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
}

func jfDisplayPreferencesGUID(raw string) string {
	runes := []rune(raw)
	units := utf16.Encode(runes)
	buf := make([]byte, 0, len(units)*2)
	for _, u := range units {
		buf = append(buf, byte(u), byte(u>>8))
	}
	sum := md5.Sum(buf)
	// .NET Guid(byte[]) / uuid.UUID(bytes_le=...) little-endian field layout.
	le := func(b []byte) []byte {
		out := make([]byte, len(b))
		for i := range b {
			out[i] = b[len(b)-1-i]
		}
		return out
	}
	ordered := append(append(append(append([]byte{}, le(sum[0:4])...), le(sum[4:6])...), le(sum[6:8])...), sum[8:16]...)
	h := hex.EncodeToString(ordered)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func (a *App) jfDisplayPreferences(w http.ResponseWriter, r *http.Request) {
	client := r.URL.Query().Get("client")
	uuid := jfDisplayPreferencesGUID(chi.URLParam(r, "display_preferences_id"))
	writeJSON(w, http.StatusOK, map[string]any{
		"Id": uuid, "SortBy": "SortName", "RememberIndexing": false,
		"PrimaryImageHeight": 250, "PrimaryImageWidth": 250,
		"CustomPrefs": map[string]any{
			"chromecastVersion": "stable", "skipForwardLength": "30000", "skipBackLength": "10000",
			"enableNextVideoInfoOverlay": "False", "tvhome": nil, "dashboardTheme": nil,
		},
		"ScrollDirection": "Horizontal", "ShowBackdrop": true, "RememberSorting": false,
		"SortOrder": "Ascending", "ShowSidebar": false, "Client": client,
	})
}

func (a *App) jfDisplayPreferencesUpdate(w http.ResponseWriter, r *http.Request) {
	jfEmpty(w, http.StatusNoContent)
}

// --- item detail / playback info / stream ---

func (a *App) jfStreamsAndSource(file *fileRecord, serverID string, playbackInfo bool) ([]any, map[string]any) {
	streams := []any{}
	index := 0
	if file.VideoCodec != nil || file.Resolution != nil {
		res := derefStr(file.Resolution)
		codec := derefStr(file.VideoCodec)
		codecUpper := strings.ToUpper(codec)
		title := strings.TrimSpace(res + " " + codecUpper + " SDR")
		streams = append(streams, map[string]any{
			"IsInterlaced": false, "IsHearingImpaired": false, "IsOriginal": false,
			"IsTextSubtitleStream": false, "SupportsExternalStream": false,
			"Type": "Video", "Index": index, "IsDefault": true, "IsForced": false, "IsExternal": false,
			"VideoRange": "SDR", "VideoRangeType": "SDR", "DisplayTitle": title,
			"Codec": strings.ToLower(codec), "Width": 1920, "Height": 1080,
		})
		index++
	}
	audioStreams := parseAudioStreams(file.AudioStreamsRaw)
	defaultAudio := -1
	for i, au := range audioStreams {
		lang := ""
		if au.Language != nil {
			lang = languageLabel(*au.Language)
		}
		disp := strings.TrimSpace(strings.ToUpper(au.Codec))
		if lang != "" {
			disp = lang + " - " + strings.ToUpper(au.Codec)
			if au.Default {
				disp += " - Default"
			}
		} else if au.Default {
			disp += " - Default"
		}
		m := map[string]any{
			"IsInterlaced": false, "IsHearingImpaired": false, "IsOriginal": false,
			"IsTextSubtitleStream": false, "SupportsExternalStream": false,
			"Type": "Audio", "Index": index, "IsDefault": au.Default, "IsForced": false,
			"IsExternal": false, "DisplayTitle": disp, "Codec": au.Codec,
		}
		if au.Language != nil {
			m["Language"] = *au.Language
		}
		if au.Channels != nil {
			m["Channels"] = *au.Channels
		}
		if au.Default && defaultAudio < 0 {
			defaultAudio = index
		}
		streams = append(streams, m)
		index++
		if i == 0 && defaultAudio < 0 {
			defaultAudio = index - 1
		}
	}
	subs := parseSubtitleStreams(file.SubtitleStreams)
	defaultSub := -1
	for _, su := range subs {
		lang := ""
		if su.Language != nil {
			lang = languageLabel(*su.Language)
		}
		disp := strings.ToUpper(su.Codec)
		if lang != "" {
			disp = lang + " - " + strings.ToUpper(su.Codec)
			if su.Default {
				disp = lang + " - Default - " + strings.ToUpper(su.Codec)
			}
		}
		m := map[string]any{
			"IsInterlaced": false, "IsHearingImpaired": false, "IsOriginal": false,
			"IsTextSubtitleStream": true, "SupportsExternalStream": true,
			"Type": "Subtitle", "Index": index, "IsDefault": su.Default, "IsForced": su.Forced,
			"IsExternal": su.External, "DisplayTitle": disp, "Codec": su.Codec,
		}
		if su.Language != nil {
			m["Language"] = *su.Language
		}
		if su.Default && defaultSub < 0 {
			defaultSub = index
		}
		streams = append(streams, m)
		index++
	}
	if defaultSub < 0 && len(subs) > 0 {
		defaultSub = index - len(subs)
	}
	var runTicks int64
	if file.DurationSeconds != nil {
		runTicks = int64(*file.DurationSeconds) * 10000000
	}
	container := derefStr(file.Container)
	name := strings.TrimSpace(derefStr(file.Resolution) + " " + strings.ToUpper(derefStr(file.VideoCodec)))
	source := map[string]any{
		"Protocol": "File", "Id": jfGUID(jfKindMediaSource, file.ID, 0, 0), "Path": file.FilePath,
		"Type": "Default", "Size": file.SizeBytes, "Name": name, "IsRemote": false,
		"RunTimeTicks": runTicks, "ReadAtNativeFramerate": false, "IgnoreDts": false,
		"IgnoreIndex": false, "GenPtsInput": false, "SupportsTranscoding": playbackInfo,
		"SupportsDirectStream": true, "SupportsDirectPlay": true, "IsInfiniteStream": false,
		"UseMostCompatibleTranscodingProfile": false, "RequiresOpening": false,
		"RequiresClosing": false, "RequiresLooping": false, "SupportsProbing": false,
		"VideoType": "VideoFile", "MediaStreams": streams, "MediaAttachments": []any{},
		"Formats": []any{}, "RequiredHttpHeaders": map[string]any{},
		"TranscodingSubProtocol": "http", "HasSegments": false, "Container": container,
		"DefaultAudioStreamIndex": defaultAudio,
	}
	if playbackInfo && defaultSub >= 0 {
		source["DefaultSubtitleStreamIndex"] = defaultSub
	}
	return streams, source
}

func languageLabel(code string) string {
	switch strings.ToLower(code) {
	case "zho", "chi", "zh":
		return "Chinese"
	case "eng", "en":
		return "English"
	case "jpn", "ja":
		return "Japanese"
	case "kor", "ko":
		return "Korean"
	case "fra", "fre", "fr":
		return "French"
	case "deu", "ger", "de":
		return "German"
	case "spa", "es":
		return "Spanish"
	default:
		return code
	}
}

func (a *App) findVisibleLoadedItem(ctx context.Context, ownerID, itemID int64) (*loadedItem, *jfLibrary, error) {
	libs, err := a.jfVisibleLibraries(ctx, ownerID)
	if err != nil {
		return nil, nil, err
	}
	for i := range libs {
		li, err := a.loadItem(ctx, libs[i].ID, itemID, ownerID)
		if err != nil {
			return nil, nil, err
		}
		if li != nil {
			return li, &libs[i], nil
		}
	}
	return nil, nil, nil
}

func (a *App) jfItemDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	if uid := chi.URLParam(r, "user_id"); uid != "" {
		kind, id, _, _, ok := jfParseGUID(uid)
		if ok && kind == jfKindMemberUser {
			ownerID = id
		}
	}
	kind, itemID, season, episode, ok := jfParseGUID(chi.URLParam(r, "item_id"))
	if !ok {
		jfEmpty(w, 404)
		return
	}
	if kind != jfKindItem && kind != jfKindEpisode {
		jfEmpty(w, 404)
		return
	}
	li, lib, err := a.findVisibleLoadedItem(ctx, ownerID, itemID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if li == nil || lib == nil {
		jfEmpty(w, 404)
		return
	}
	compat, err := a.jfServer(ctx)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	guid := jfGUID(jfKindItem, itemID, 0, 0)
	if kind == jfKindEpisode {
		guid = jfGUID(jfKindEpisode, itemID, season, episode)
	}
	dto := map[string]any{
		"Name": li.view.Title, "ServerId": compat.ServerID, "Id": guid,
		"Type": "Movie", "MediaType": "Video", "IsFolder": false, "CanDownload": true,
		"CanDelete": false, "LocationType": "FileSystem", "VideoType": "VideoFile",
		"PrimaryImageAspectRatio": li.view.PrimaryAspect,
		"BackdropImageTags":       []any{},
	}
	if li.view.Kind == "tv" {
		dto["Type"] = "Series"
		dto["MediaType"] = "Unknown"
		dto["IsFolder"] = true
		if li.view.Year != nil {
			dto["ProductionYear"] = *li.view.Year
		}
	} else if len(li.files) > 0 {
		f := &li.files[0]
		dto["Container"] = derefStr(f.Container)
		dto["Width"] = 1920
		dto["Height"] = 1080
		dto["IsHD"] = true
		if li.view.Year != nil {
			dto["ProductionYear"] = *li.view.Year
		}
		if li.view.ReleaseDate != nil {
			dto["PremiereDate"] = jfDateZ(*li.view.ReleaseDate)
		}
		dto["OriginalTitle"] = li.originalTitle
		if li.metadata.Overview != nil {
			dto["Overview"] = *li.metadata.Overview
		}
		var runTicks int64
		if f.DurationSeconds != nil {
			runTicks = int64(*f.DurationSeconds) * 10000000
		}
		if runTicks > 0 {
			dto["RunTimeTicks"] = runTicks
		}
		genres := []any{}
		var gs []map[string]any
		if json.Unmarshal([]byte(li.metadata.GenresRaw), &gs) == nil {
			for _, g := range gs {
				genres = append(genres, map[string]any{"id": g["id"], "name": g["name"]})
			}
		}
		dto["Genres"] = genres
		studios := []any{}
		for _, st := range li.metadata.Studios {
			if strings.TrimSpace(st) != "" {
				studios = append(studios, map[string]any{"Name": st, "Id": jfStudioGUID(st)})
			}
		}
		dto["Studios"] = studios
		providers := map[string]any{}
		if li.view.TMDBID != nil {
			providers["Tmdb"] = strconv.FormatInt(*li.view.TMDBID, 10)
		} else if li.view.Source != "" {
			if ext := strconv.FormatInt(itemID, 10); ext != "" {
				providers[strings.Title(li.view.Source)] = ext
			}
		}
		dto["ProviderIds"] = providers
		tags := map[string]any{}
		if tag := posterTag(li.view.Source, li.posterPath); tag != "" {
			tags["Primary"] = tag
		}
		dto["ImageTags"] = tags
		dto["ParentId"] = jfGUID(jfKindLibrary, lib.ID, 0, 0)
		dto["Path"] = f.FilePath
		created := li.itemCreatedAt
		if created != "" {
			dto["DateCreated"] = jfTimestampFromDB(created)
		}
		streams, source := a.jfStreamsAndSource(f, compat.ServerID, false)
		dto["MediaSources"] = []any{source}
		dto["MediaStreams"] = streams
		dto["Chapters"] = jfEffectiveChapters(f.ChaptersRaw, f.DurationSeconds, li.chapterImages)
		dto["Trickplay"] = map[string]any{}
	}
	ud := a.jfUserData(ctx, itemID, 0, 0, ownerID, compat.ServerID)
	ud["Key"] = guid
	ud["ItemId"] = guid
	var lastPlayed sql.NullString
	if err := a.DB.SQL.QueryRowContext(ctx, `SELECT last_played_at FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = 0 AND episode_number = 0`, ownerID, itemID).Scan(&lastPlayed); err == nil && lastPlayed.Valid {
		ud["LastPlayedDate"] = jfTimestampFromDB(lastPlayed.String)
	}
	if pos, _ := ud["PlaybackPositionTicks"].(int64); pos > 0 && len(li.files) > 0 && li.files[0].DurationSeconds != nil {
		ud["PlayedPercentage"] = float64(pos) / float64(int64(*li.files[0].DurationSeconds)*10000000) * 100
	}
	dto["UserData"] = ud
	writeJSON(w, http.StatusOK, dto)
}

func (a *App) jfPlaybackInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	kind, itemID, season, episode, ok := jfParseGUID(chi.URLParam(r, "item_id"))
	if !ok || (kind != jfKindItem && kind != jfKindEpisode) {
		jfEmpty(w, 404)
		return
	}
	li, _, err := a.findVisibleLoadedItem(ctx, ownerID, itemID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if li == nil || len(li.files) == 0 {
		jfEmpty(w, 404)
		return
	}
	var file *fileRecord
	for i := range li.files {
		f := &li.files[i]
		if kind == jfKindEpisode && f.SeasonNumber == season && f.EpisodeNumber == episode {
			file = f
			break
		}
	}
	if file == nil {
		file = &li.files[0]
	}
	_, source := a.jfStreamsAndSource(file, "", true)
	writeJSON(w, http.StatusOK, map[string]any{
		"MediaSources": []any{source}, "PlaySessionId": randomHex(16),
	})
}

func (a *App) jfVideoStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	if strings.TrimSpace(r.URL.Query().Get("static")) != "true" {
		jfTextError(w, http.StatusBadRequest, "Error processing request.")
		return
	}
	rawID := chi.URLParam(r, "item_id")
	kind, itemID, season, episode, ok := jfParseGUID(rawID)
	if !ok {
		jfEmpty(w, 404)
		return
	}
	var file *streamFile
	var err error
	if kind == jfKindMediaSource {
		file, err = a.loadStreamFile(ctx, itemID)
	} else {
		var li *loadedItem
		li, _, err = a.findVisibleLoadedItem(ctx, ownerID, itemID)
		if err == nil && li == nil {
			jfEmpty(w, 404)
			return
		}
		if err == nil && li != nil {
			if kind == jfKindEpisode {
				file, err = a.findFileForItem(ctx, itemID, int64(season), int64(episode), true)
			} else {
				file, err = a.findFileForItem(ctx, itemID, 0, 0, false)
			}
		}
	}
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if file == nil {
		jfEmpty(w, 404)
		return
	}
	visible, err := a.Library.VisibleIDsForOwner(ctx, ownerID)
	if err != nil || !visible[file.LibraryID] {
		jfEmpty(w, 404)
		return
	}
	path := file.FilePath
	container := derefStr(file.Container)
	if strings.EqualFold(filepath.Ext(file.FilePath), ".strm") {
		source, ok := parseStrmFile(file.FilePath)
		if !ok {
			jfEmpty(w, 404)
			return
		}
		if source.remote != "" {
			http.Redirect(w, r, source.remote, http.StatusFound)
			return
		}
		path = source.local
		if container == "" || strings.EqualFold(container, "strm") {
			container = strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
		}
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		jfEmpty(w, 404)
		return
	}
	serveFileWithRanges(w, r, path, info.Size(), mimeForContainer(container))
}

func (a *App) jfShowEpisodes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	kind, itemID, season, _, ok := jfParseGUID(chi.URLParam(r, "series_id"))
	if !ok || kind != jfKindItem {
		jfEmpty(w, 404)
		return
	}
	li, _, err := a.findVisibleLoadedItem(ctx, ownerID, itemID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if li == nil {
		jfEmpty(w, 404)
		return
	}
	compat, err := a.jfServer(ctx)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	var items []any
	if r.URL.Query().Get("SeasonId") != "" {
		if sk, sid, ss, _, sok := jfParseGUID(r.URL.Query().Get("SeasonId")); sok && sk == jfKindSeason && sid == itemID {
			season = ss
		}
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT season_number, episode_number FROM media_episode
WHERE media_item_id = ? ORDER BY season_number, episode_number`, itemID)
	if err == nil {
		for rows.Next() {
			var s, e int
			if rows.Scan(&s, &e) == nil {
				if season > 0 && s != season {
					continue
				}
				items = append(items, a.jfEpisodeDTO(ctx, li, s, e, compat.ServerID, ownerID))
			}
		}
		_ = rows.Close()
	}
	if items == nil {
		items = []any{}
	}
	writeJSON(w, http.StatusOK, a.jfQueryResult(items, len(items), 0))
}

func (a *App) jfShowSeasons(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	kind, itemID, _, _, ok := jfParseGUID(chi.URLParam(r, "series_id"))
	if !ok || kind != jfKindItem {
		jfEmpty(w, 404)
		return
	}
	li, _, err := a.findVisibleLoadedItem(ctx, ownerID, itemID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if li == nil {
		jfEmpty(w, 404)
		return
	}
	compat, _ := a.jfServer(ctx)
	items := []any{}
	for _, s := range li.view.Seasons {
		items = append(items, a.jfSeasonDTO(ctx, li, s, compat.ServerID, ownerID))
	}
	writeJSON(w, http.StatusOK, a.jfQueryResult(items, len(items), 0))
}

// Keep imported packages referenced where only some builds use them.
var _ = auth.Member{}
var _ = net.IP{}
