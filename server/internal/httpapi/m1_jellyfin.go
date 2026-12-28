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
	"unicode"
	"unicode/utf16"

	"github.com/go-chi/chi/v5"
	"golang.org/x/text/unicode/norm"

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

func jfNormalizeGUID(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	raw = strings.Trim(raw, "{}()")
	raw = strings.ReplaceAll(raw, "-", "")
	raw = strings.ToLower(raw)
	if len(raw) != 32 {
		return "", false
	}
	if _, err := hex.DecodeString(raw); err != nil {
		return "", false
	}
	return raw, true
}

func jfIsEmptyGUID(raw string) bool {
	norm, ok := jfNormalizeGUID(raw)
	return ok && norm == strings.Repeat("0", 32)
}

func jfParseGUID(raw string) (kind byte, id int64, season, episode int, ok bool) {
	norm, ok := jfNormalizeGUID(raw)
	if !ok {
		return 0, 0, 0, 0, false
	}
	buf, err := hex.DecodeString(norm)
	if err != nil || len(buf) != 16 || buf[0] != 0x4d || buf[1] != 0x43 || buf[2] > jfKindStudio {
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

func jfEffectiveChapters(raw *string, durationSeconds *int, enabled bool) []any {
	type chap struct {
		startMs int
		title   string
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
	ID                   int64
	Name                 string
	Kind                 string
	Collection           string
	StatsItemCount       int
	StatsEpisodeCount    int
	ExtractChapterImages bool
	DetectMediaSegments  bool
	RootPaths            []string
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
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT id, name, kind, stats_item_count, stats_episode_count, extract_chapter_images, detect_media_segments, root_paths FROM library ORDER BY sort_order, id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []jfLibrary
	for rows.Next() {
		var l jfLibrary
		var extract, detect int64
		var rootRaw sql.NullString
		if err := rows.Scan(&l.ID, &l.Name, &l.Kind, &l.StatsItemCount, &l.StatsEpisodeCount, &extract, &detect, &rootRaw); err != nil {
			return nil, err
		}
		l.ExtractChapterImages = extract != 0
		l.DetectMediaSegments = detect != 0
		if rootRaw.Valid {
			l.RootPaths = parseStringArray(rootRaw.String)
		}
		if l.Kind == "photo" {
			continue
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
	if cat, cerr := a.newJfCatalog(ctx, ownerID); cerr == nil {
		if virtual, verr := cat.virtualLibraries(); verr == nil {
			for _, v := range virtual {
				folders = append(folders, jfGUID(jfKindCollectionView, v.col.ID, 0, 0))
			}
		}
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
	r.Get(p+"/Items/{item_id}/Similar", a.jfSimilar)
	r.Get(p+"/Items/{item_id}/Download", a.jfDownload)
	r.Head(p+"/Items/{item_id}/Download", a.jfDownload)
	r.Get(p+"/Items/{item_id}/File", a.jfDownload)
	r.Head(p+"/Items/{item_id}/File", a.jfDownload)

	r.Get(p+"/Users/Me", a.jfUsersMe)
	r.Get(p+"/Users/{user_id}/Views", a.jfUserViews)
	r.Get(p+"/Users/{user_id}/GroupingOptions", a.jfGroupingOptions)
	r.Get(p+"/Users/{user_id}/Items", a.jfItems)
	r.Get(p+"/Users/{user_id}/Items/Latest", a.jfItemsLatest)
	r.Get(p+"/Users/{user_id}/Items/Root", a.jfItemsRoot)
	r.Get(p+"/Users/{user_id}/Items/Resume", a.jfResumeItems)
	r.Get(p+"/Users/{user_id}/Items/{item_id}", a.jfItemDetail)
	r.Get(p+"/Users/{user_id}", a.jfUserByID)

	r.Get(p+"/UserViews", a.jfUserViews)
	r.Get(p+"/UserViews/GroupingOptions", a.jfGroupingOptions)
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
	r.Get(p+"/System/Endpoint", a.jfSystemEndpoint)
	r.Get(p+"/Library/VirtualFolders", a.jfVirtualFolders)
	r.Get(p+"/Persons", a.jfPersons)
	r.Get(p+"/Persons/{name}", a.jfPersonByName)
	r.Get(p+"/Search/Hints", a.jfSearchHints)
	r.Get(p+"/MediaSegments/{item_id}", a.jfMediaSegments)
	r.Post(p+"/Sessions/Playing", a.jfPlayingStart)
	r.Post(p+"/Sessions/Playing/Progress", a.jfPlayingProgress)
	r.Post(p+"/Sessions/Playing/Ping", a.jfPlayingPing)
	r.Post(p+"/Sessions/Playing/Stopped", a.jfPlayingStopped)
	r.Post(p+"/Sessions/Capabilities", a.jfNoContent)
	r.Post(p+"/Sessions/Capabilities/Full", a.jfNoContent)
	r.Post(p+"/PlayingItems/{item_id}", a.jfPlayingItemStart)
	r.Post(p+"/PlayingItems/{item_id}/Progress", a.jfPlayingItemProgress)
	r.Delete(p+"/PlayingItems/{item_id}", a.jfPlayingItemStop)
	r.Post(p+"/Users/{user_id}/PlayingItems/{item_id}", a.jfPlayingItemStart)
	r.Post(p+"/Users/{user_id}/PlayingItems/{item_id}/Progress", a.jfPlayingItemProgress)
	r.Delete(p+"/Users/{user_id}/PlayingItems/{item_id}", a.jfPlayingItemStop)
	r.Post(p+"/UserFavoriteItems/{item_id}", a.jfFavoriteItem)
	r.Delete(p+"/UserFavoriteItems/{item_id}", a.jfFavoriteItem)
	r.Post(p+"/UserPlayedItems/{item_id}", a.jfPlayedItem)
	r.Delete(p+"/UserPlayedItems/{item_id}", a.jfPlayedItem)
	r.Post(p+"/Users/{user_id}/FavoriteItems/{item_id}", a.jfFavoriteItem)
	r.Delete(p+"/Users/{user_id}/FavoriteItems/{item_id}", a.jfFavoriteItem)
	r.Post(p+"/Users/{user_id}/PlayedItems/{item_id}", a.jfPlayedItem)
	r.Delete(p+"/Users/{user_id}/PlayedItems/{item_id}", a.jfPlayedItem)
	r.Delete(p+"/Videos/ActiveEncodings", a.jfActiveEncodings)
	r.Get(p+"/Videos/{item_id}/Trickplay/{width}/{index}.jpg", a.jfTrickplayTile)
	r.Get(p+"/Videos/{item_id}/stream", a.jfVideoStream)
	r.Head(p+"/Videos/{item_id}/stream", a.jfVideoStream)
	r.Get(p+"/Videos/{item_id}/stream.{container}", a.jfVideoStream)
	r.Head(p+"/Videos/{item_id}/stream.{container}", a.jfVideoStream)
	r.Get(p+"/Videos/{item_id}/master.m3u8", a.jfHLSMaster)
	r.Get(p+"/Videos/{item_id}/main.m3u8", a.jfHLSMain)
	r.Get(p+"/Videos/{item_id}/hls1/main/{name}", a.jfHLSSegment)
	r.Get(p+"/Videos/{item_id}/{media_source_id}/Subtitles/{stream_index}/stream.{fmt}", a.jfSubtitleStream)
	r.Get(p+"/Videos/{item_id}/{media_source_id}/Subtitles/{stream_index}/{start_ticks}/stream.{fmt}", a.jfSubtitleStream)
}

// --- public handlers ---

func (a *App) jfSystemInfoPublic(w http.ResponseWriter, r *http.Request) {
	compat, err := a.jfServer(r.Context())
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"LocalAddress": jellyfinLocalAddress(r, compat.PublishedServerURL), "ServerName": compat.ServerName,
		"Version":     jellyfinReportedVersion(r),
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
	port := 80
	if _, p, err := net.SplitHostPort(r.Host); err == nil {
		if n, convErr := strconv.Atoi(p); convErr == nil && n > 0 {
			port = n
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"LocalAddress": jellyfinLocalAddress(r, compat.PublishedServerURL), "ServerName": compat.ServerName,
		"Version":     jellyfinReportedVersion(r),
		"ProductName": "Jellyfin Server", "OperatingSystem": "", "Id": compat.ServerID,
		"StartupWizardCompleted": true, "HasPendingRestart": false, "IsShuttingDown": false,
		"SupportsLibraryMonitor": false, "WebSocketPortNumber": port, "CompletedInstallations": []any{},
	})
}

func (a *App) jfSystemEndpoint(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"IsLocal": true, "IsInNetwork": true})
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
				switch lk {
				case "username":
					username = s
				case "pw":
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
	ctx := r.Context()
	rawID := chi.URLParam(r, "item_id")
	kind, itemID, season, episode, ok := jfParseGUID(rawID)
	if !ok {
		jfEmpty(w, http.StatusNotFound)
		return
	}
	imageType := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "image_type")))
	index := 0
	if raw := chi.URLParam(r, "image_index"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			jfEmpty(w, http.StatusNotFound)
			return
		}
		index = n
	}
	ownerID := int64(0)
	if token := jellyfinTokenFromRequest(r); token != "" {
		if ident, valid := a.resolveJellyfinToken(r, token); valid {
			ownerID = ident.MemberID
		}
	}
	cat, err := a.newJfCatalog(ctx, ownerID)
	if err != nil {
		jfEmpty(w, http.StatusInternalServerError)
		return
	}
	switch kind {
	case jfKindLibrary:
		if imageType != "primary" {
			jfEmpty(w, http.StatusNotFound)
			return
		}
		if lib := cat.lib(itemID); lib == nil || !cat.visible[itemID] {
			jfEmpty(w, http.StatusNotFound)
			return
		}
		cover, err := a.ensureLibraryCover(ctx, itemID)
		if err != nil || cover == nil {
			jfEmpty(w, http.StatusNotFound)
			return
		}
		etag := `"` + cover.Key + `"`
		w.Header().Set("ETag", etag)
		if strings.TrimSpace(r.Header.Get("If-None-Match")) == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if !serveLocalFile(w, r, cover.Path, "image/jpeg", "public, max-age=31536000, immutable", "") {
			jfEmpty(w, http.StatusNotFound)
		}
	case jfKindItem:
		li, err := cat.loadItem(itemID)
		if err != nil || li == nil {
			jfEmpty(w, http.StatusNotFound)
			return
		}
		if !a.jfServeItemImage(w, r, li, imageType, index) {
			jfEmpty(w, http.StatusNotFound)
		}
	case jfKindSeason:
		b, err := cat.bundle(itemID)
		if err != nil || b == nil {
			jfEmpty(w, http.StatusNotFound)
			return
		}
		row, hasRow := b.seasons[season]
		if index == 0 && hasRow && a.jfServeAsset(w, r, row.PosterFile) {
			return
		}
		switch imageType {
		case "primary":
			if index == 0 && hasRow && a.jfServeTMDBImage(w, r, row.PosterPath, "w500") {
				return
			}
			if !a.jfServeItemImage(w, r, b.li, "primary", 0) {
				jfEmpty(w, http.StatusNotFound)
			}
		case "thumb":
			if !a.jfServeItemImage(w, r, b.li, "primary", index) {
				jfEmpty(w, http.StatusNotFound)
			}
		case "backdrop", "logo":
			if !a.jfServeItemImage(w, r, b.li, imageType, index) {
				jfEmpty(w, http.StatusNotFound)
			}
		default:
			jfEmpty(w, http.StatusNotFound)
		}
	case jfKindEpisode:
		b, err := cat.bundle(itemID)
		if err != nil || b == nil {
			jfEmpty(w, http.StatusNotFound)
			return
		}
		row, hasRow := b.episodes[[2]int{season, episode}]
		if index == 0 && hasRow && a.jfServeAsset(w, r, row.StillFile) {
			return
		}
		switch imageType {
		case "primary", "thumb":
			if index == 0 && hasRow && a.jfServeTMDBImage(w, r, row.StillPath, "w300") {
				return
			}
			if !a.jfServeItemImage(w, r, b.li, "backdrop", 0) {
				jfEmpty(w, http.StatusNotFound)
			}
		case "backdrop", "logo":
			if !a.jfServeItemImage(w, r, b.li, imageType, index) {
				jfEmpty(w, http.StatusNotFound)
			}
		default:
			jfEmpty(w, http.StatusNotFound)
		}
	case jfKindCollection, jfKindCollectionView:
		col, err := cat.loadCollection(itemID)
		if err != nil || col == nil || !cat.collectionVisible(col) {
			jfEmpty(w, http.StatusNotFound)
			return
		}
		cover := col.CoverItemID
		if cover == nil {
			ids, err := cat.resolveMembers(col)
			if err != nil || len(ids) == 0 {
				jfEmpty(w, http.StatusNotFound)
				return
			}
			cover = &ids[0]
		}
		li, err := cat.loadItem(*cover)
		if err != nil || li == nil {
			jfEmpty(w, http.StatusNotFound)
			return
		}
		if !a.jfServeItemImage(w, r, li, imageType, index) {
			jfEmpty(w, http.StatusNotFound)
		}
	case jfKindPerson:
		if !a.jfServePersonImage(w, r, cat, itemID, imageType) {
			jfEmpty(w, http.StatusNotFound)
		}
	default:
		jfEmpty(w, http.StatusNotFound)
	}
}

func (a *App) jfServeAsset(w http.ResponseWriter, r *http.Request, rel string) bool {
	if rel == "" || a.Cfg.MetadataDir == "" {
		return false
	}
	target, ok := resolveUnderRoot(filepath.Join(a.Cfg.MetadataDir, "images"), rel)
	if !ok {
		return false
	}
	return serveLocalFile(w, r, target, "", "public, max-age=86400", "")
}

func (a *App) jfServeItemImage(w http.ResponseWriter, r *http.Request, li *loadedItem, imageType string, index int) bool {
	if index == 0 {
		rel := ""
		switch imageType {
		case "primary":
			rel = derefStr(li.posterFile)
		case "backdrop":
			rel = derefStr(li.backdropFile)
		case "logo":
			rel = derefStr(li.logoFile)
		}
		if rel != "" && a.jfServeAsset(w, r, rel) {
			return true
		}
	}
	artworkKind := ""
	switch imageType {
	case "primary":
		artworkKind = "poster"
	case "thumb":
		artworkKind = "thumb"
	case "backdrop":
		artworkKind = "fanart"
	case "logo":
		artworkKind = "logo"
	}
	if artworkKind != "" {
		if paths, err := a.Library.LocalItemArtworks(r.Context(), li.view.LibraryID, li.view.MediaItemID, artworkKind); err == nil && index < len(paths) {
			if serveLocalFile(w, r, paths[index], localArtworkContentType(paths[index]), "public, max-age=3600", "") {
				return true
			}
		}
	}
	if index == 0 {
		switch imageType {
		case "primary":
			return a.jfServeTMDBImage(w, r, li.posterPath, "w500")
		case "thumb":
			return a.jfServeTMDBImage(w, r, derefStr(li.backdropPath), "w1280")
		case "backdrop":
			return a.jfServeTMDBImage(w, r, derefStr(li.backdropPath), "w1280")
		case "logo":
			return a.jfServeTMDBImage(w, r, derefStr(li.logoPath), "w500")
		}
	}
	return false
}

func (a *App) jfServeTMDBImage(w http.ResponseWriter, r *http.Request, tmdbPath, size string) bool {
	tmdbPath = strings.TrimSpace(tmdbPath)
	if tmdbPath == "" {
		return false
	}
	rawURL := tmdbPath
	if !strings.HasPrefix(tmdbPath, "http://") && !strings.HasPrefix(tmdbPath, "https://") {
		base := strings.TrimRight(a.discoverEffectiveTMDBImageBaseURL(r.Context()), "/")
		if base == "" {
			return false
		}
		if !strings.HasPrefix(tmdbPath, "/") {
			tmdbPath = "/" + tmdbPath
		}
		if size == "" {
			size = "original"
		}
		rawURL = base + "/" + size + tmdbPath
	}
	data, contentType, err := a.imageProxyGetOrFetch(r.Context(), rawURL)
	if err != nil {
		return false
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
	return true
}

func (a *App) jfServePersonImage(w http.ResponseWriter, r *http.Request, cat *jfCatalog, personID int64, imageType string) bool {
	if imageType != "primary" && imageType != "thumb" {
		return false
	}
	vis := cat.visibleIDs()
	if len(vis) == 0 {
		return false
	}
	ph, args := jfInClause(vis)
	args = append([]any{personID}, args...)
	var profilePath string
	err := a.DB.SQL.QueryRowContext(r.Context(), `
SELECT COALESCE(p.profile_path, '') FROM person p
WHERE p.id = ? AND EXISTS (
  SELECT 1 FROM media_item_person mip
  WHERE mip.person_id = p.id AND mip.media_item_id IN (
    SELECT lf.media_item_id FROM library_file lf
    WHERE lf.media_item_id IS NOT NULL AND lf.state = 'in_place' AND lf.ignored_at IS NULL
      AND lf.library_id IN (`+ph+`)
  )
)`, args...).Scan(&profilePath)
	if err != nil || profilePath == "" {
		return false
	}
	u := a.libraryPeopleAvatarURL(r.Context(), profilePath)
	if u == nil || *u == "" {
		return false
	}
	if strings.HasPrefix(*u, "/images/people/") {
		root := a.Cfg.PeopleImagesDir
		if root == "" {
			root = filepath.Join(a.Cfg.MetadataDir, "people")
		}
		rel := strings.TrimPrefix(*u, "/images/people/")
		if target, ok := resolveUnderRoot(root, rel); ok {
			return serveLocalFile(w, r, target, "", "public, max-age=86400", "")
		}
		return false
	}
	data, contentType, err := a.imageProxyGetOrFetch(r.Context(), *u)
	if err != nil {
		return false
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
	return true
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

func jfParseComma(raw string) []string {
	if raw == "" {
		return nil
	}
	out := make([]string, 0)
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func jfParsePipe(raw string) []string {
	if raw == "" {
		return nil
	}
	out := make([]string, 0)
	for _, p := range strings.Split(raw, "|") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func jfParseIntDefault(raw string, def int) int {
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return n
}

func jfQueryBoolPtr(q map[string][]string, key string) *bool {
	vals, ok := q[key]
	if !ok || len(vals) == 0 {
		return nil
	}
	b := strings.ToLower(strings.TrimSpace(vals[0])) == "true"
	return &b
}

func jfStringSet(vals []string) map[string]bool {
	out := map[string]bool{}
	for _, v := range vals {
		out[v] = true
	}
	return out
}

func jfCleanValue(value string) string {
	if strings.TrimSpace(value) == "" {
		return value
	}
	decomposed := norm.NFD.String(value)
	stripped := make([]rune, 0, len(decomposed))
	for _, r := range decomposed {
		if !unicode.Is(unicode.Mn, r) {
			stripped = append(stripped, r)
		}
	}
	cleaned := norm.NFC.String(string(stripped))
	var b strings.Builder
	lastSpace := false
	for _, r := range strings.ToLower(cleaned) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsSpace(r) {
			if unicode.IsSpace(r) {
				if !lastSpace {
					b.WriteByte(' ')
					lastSpace = true
				}
				continue
			}
			b.WriteRune(r)
			lastSpace = false
			continue
		}
		if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

type jfSearchTerm struct {
	raw     string
	cleaned string
	lowered string
}

func jfParseTerm(raw string) *jfSearchTerm {
	if raw == "" {
		return nil
	}
	return &jfSearchTerm{raw: raw, cleaned: jfCleanValue(raw), lowered: strings.ToLower(raw)}
}

func (t *jfSearchTerm) matches(name string, originalTitle string) bool {
	if t.cleaned != "" && name != "" && strings.Contains(jfCleanValue(name), t.cleaned) {
		return true
	}
	return t.lowered != "" && originalTitle != "" && strings.Contains(strings.ToLower(originalTitle), t.lowered)
}

type jfEntry struct {
	kind    string
	b       *jfBundle
	person  *jfPerson
	season  int
	episode int
}

var errJfNotFound = errors.New("jellyfin not found")

type jfCatalog struct {
	a        *App
	ctx      context.Context
	ownerID  int64
	serverID string
	libs     []jfLibrary
	libMap   map[int64]jfLibrary
	visible  map[int64]bool
	items    map[int64]*loadedItem
	bundles  map[int64]*jfBundle
}

func (a *App) newJfCatalog(ctx context.Context, ownerID int64) (*jfCatalog, error) {
	compat, err := a.jfServer(ctx)
	if err != nil {
		return nil, err
	}
	libs, err := a.jfVisibleLibraries(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	visible, err := a.Library.VisibleIDsForOwner(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	c := &jfCatalog{
		a: a, ctx: ctx, ownerID: ownerID, serverID: compat.ServerID,
		libs: libs, libMap: map[int64]jfLibrary{}, visible: visible,
		items: map[int64]*loadedItem{}, bundles: map[int64]*jfBundle{},
	}
	for _, l := range libs {
		c.libMap[l.ID] = l
	}
	return c, nil
}

func (c *jfCatalog) lib(id int64) *jfLibrary {
	if l, ok := c.libMap[id]; ok {
		return &l
	}
	return nil
}

func (c *jfCatalog) loadItem(itemID int64) (*loadedItem, error) {
	if li, ok := c.items[itemID]; ok {
		return li, nil
	}
	rows, err := c.a.DB.SQL.QueryContext(c.ctx, `
SELECT library_id, created_at, id FROM library_file
WHERE media_item_id = ? AND state = 'in_place' AND ignored_at IS NULL
ORDER BY created_at, id`, itemID)
	if err != nil {
		return nil, err
	}
	var libIDs []int64
	seen := map[int64]bool{}
	var primary int64
	for rows.Next() {
		var libID, fileID int64
		var created string
		if err := rows.Scan(&libID, &created, &fileID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !c.visible[libID] {
			continue
		}
		if primary == 0 {
			primary = libID
		}
		if !seen[libID] {
			seen[libID] = true
			libIDs = append(libIDs, libID)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if primary == 0 {
		c.items[itemID] = nil
		return nil, nil
	}
	li, err := c.a.loadItem(c.ctx, primary, itemID, c.ownerID)
	if err != nil {
		return nil, err
	}
	if li == nil {
		c.items[itemID] = nil
		return nil, nil
	}
	var files []fileRecord
	for _, lid := range libIDs {
		fs, err := c.a.loadFileRecords(c.ctx, lid, itemID)
		if err != nil {
			return nil, err
		}
		for _, f := range fs {
			if f.State == "in_place" {
				files = append(files, f)
			}
		}
	}
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].CreatedAtRaw != files[j].CreatedAtRaw {
			return files[i].CreatedAtRaw < files[j].CreatedAtRaw
		}
		return files[i].ID < files[j].ID
	})
	c.a.annotateShareFiles(c.ctx, files)
	li.files = files
	li.view.LibraryID = primary
	li.view.FileCount = len(files)
	c.items[itemID] = li
	return li, nil
}

func (c *jfCatalog) bundle(itemID int64) (*jfBundle, error) {
	if b, ok := c.bundles[itemID]; ok {
		return b, nil
	}
	li, err := c.loadItem(itemID)
	if err != nil || li == nil {
		c.bundles[itemID] = nil
		return nil, err
	}
	b := c.a.jfLoadBundle(c.ctx, c.ownerID, li)
	c.bundles[itemID] = b
	return b, nil
}

func (c *jfCatalog) loadBundles(ids []int64) ([]*jfBundle, error) {
	out := make([]*jfBundle, 0, len(ids))
	for _, id := range ids {
		b, err := c.bundle(id)
		if err != nil {
			return nil, err
		}
		if b != nil {
			out = append(out, b)
		}
	}
	return out, nil
}

func jfInClause(ids []int64) (string, []any) {
	if len(ids) == 0 {
		return "NULL", nil
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
	}
	return strings.Join(ph, ","), args
}

func (c *jfCatalog) visibleIDs() []int64 {
	ids := make([]int64, 0, len(c.visible))
	for id, ok := range c.visible {
		if ok {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func (c *jfCatalog) itemIDs(libraryID *int64) ([]int64, error) {
	vis := c.visibleIDs()
	if len(vis) == 0 {
		return nil, nil
	}
	ph, args := jfInClause(vis)
	query := `SELECT DISTINCT media_item_id FROM library_file
WHERE media_item_id IS NOT NULL AND state = 'in_place' AND ignored_at IS NULL
  AND library_id IN (` + ph + `)`
	if libraryID != nil {
		query += ` AND library_id = ?`
		args = append(args, *libraryID)
	}
	query += ` ORDER BY media_item_id ASC`
	rows, err := c.a.DB.SQL.QueryContext(c.ctx, query, args...)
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

func (c *jfCatalog) mediaItemExists(itemID int64) (bool, error) {
	var one int
	err := c.a.DB.SQL.QueryRowContext(c.ctx, "SELECT 1 FROM media_item WHERE id = ?", itemID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (c *jfCatalog) filesForRef(itemID int64, kind byte, season, episode int) ([]fileRecord, error) {
	limit, err := c.a.syncOwnerContentLimit(c.ctx, c.ownerID)
	if err != nil {
		return nil, err
	}
	if !limit.Unrestricted() {
		var rating sql.NullString
		qerr := c.a.DB.SQL.QueryRowContext(c.ctx, `SELECT content_rating FROM media_metadata WHERE media_item_id = ?`, itemID).Scan(&rating)
		if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return nil, qerr
		}
		var ratingPtr *string
		if rating.Valid {
			v := rating.String
			ratingPtr = &v
		}
		if !limit.Allows(ratingPtr) {
			return nil, nil
		}
	}
	vis := c.visibleIDs()
	if len(vis) == 0 {
		return nil, nil
	}
	ph, args := jfInClause(vis)
	rows, err := c.a.DB.SQL.QueryContext(c.ctx, `
SELECT DISTINCT library_id FROM library_file
WHERE media_item_id = ? AND state = 'in_place' AND ignored_at IS NULL
  AND library_id IN (`+ph+`)`, append([]any{itemID}, args...)...)
	if err != nil {
		return nil, err
	}
	var libIDs []int64
	for rows.Next() {
		var lid int64
		if err := rows.Scan(&lid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		libIDs = append(libIDs, lid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	var files []fileRecord
	for _, lid := range libIDs {
		fs, err := c.a.loadFileRecords(c.ctx, lid, itemID)
		if err != nil {
			return nil, err
		}
		for _, f := range fs {
			if f.State != "in_place" {
				continue
			}
			if kind == jfKindEpisode {
				if f.SeasonNumber != season || f.EpisodeNumber != episode {
					continue
				}
			} else if kind == jfKindItem {
				if f.SeasonNumber != 0 || f.EpisodeNumber != 0 {
					continue
				}
			}
			files = append(files, f)
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ID < files[j].ID })
	c.a.annotateShareFiles(c.ctx, files)
	return files, nil
}

func (a *App) annotateShareFiles(ctx context.Context, files []fileRecord) {
	hasNonLocal := false
	ids := make([]int64, 0, len(files))
	for i := range files {
		if !files[i].LocalBytes {
			hasNonLocal = true
		}
		ids = append(ids, files[i].ID)
	}
	if !hasNonLocal || len(ids) == 0 {
		return
	}
	ph, args := jfInClause(ids)
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT library_file_id, public_token FROM library_share_file
WHERE library_file_id IN (`+ph+`) ORDER BY id`, args...)
	if err != nil {
		return
	}
	tokens := map[int64]string{}
	for rows.Next() {
		var fileID int64
		var token string
		if rows.Scan(&fileID, &token) == nil && token != "" {
			if _, exists := tokens[fileID]; !exists {
				tokens[fileID] = token
			}
		}
	}
	_ = rows.Close()
	for i := range files {
		if token := tokens[files[i].ID]; token != "" {
			files[i].ShareToken = token
		}
	}
}

func (c *jfCatalog) filterIDsBySearch(ids []int64, search *jfSearchTerm) []int64 {
	if search == nil {
		return ids
	}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		var title string
		var orig sql.NullString
		if err := c.a.DB.SQL.QueryRowContext(c.ctx, `SELECT COALESCE(title, ''), original_title FROM media_item WHERE id = ?`, id).Scan(&title, &orig); err == nil {
			if search.matches(title, orig.String) {
				out = append(out, id)
			}
		}
	}
	return out
}

// hasVisibleCollection reports whether the viewer has at least one non-empty
// collection, which is what the reference /UserViews gate actually tests: the
// Python server keeps a builtin 「我的收藏」 collection per library (its startup
// plugin creates those rows) and only appends the 「合集」 view when some
// visible collection has a member. The Go seed carries no collection rows, so
// gating on the collection table alone drops the view even though the reference
// emits it (favorites on a shelved item). Evaluate the same rule directly:
// a visible collection whose membership rows point at shelved items, or the
// builtin favorites rule matching an owner favorite.
func (c *jfCatalog) hasVisibleCollection() (bool, error) {
	if len(c.visible) == 0 {
		return false, nil
	}
	if cols, err := c.visibleCollections(nil); err != nil {
		return false, err
	} else {
		for _, col := range cols {
			ids, rerr := c.resolveMembers(col)
			if rerr != nil {
				return false, rerr
			}
			if len(ids) > 0 {
				return true, nil
			}
		}
	}
	ids := make([]int64, 0, len(c.visible))
	for id := range c.visible {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	ph, libArgs := jfInClause(ids)
	var one int
	// List-driven collections: a member row that still has a shelved file in a
	// visible library.
	err := c.a.DB.SQL.QueryRowContext(c.ctx, `
SELECT 1 FROM collection c
JOIN collection_item ci ON ci.collection_id = c.id
JOIN library_file lf ON lf.media_item_id = ci.media_item_id
WHERE c.hidden = 0 AND (c.visibility != 'private' OR c.member_id = ?)
  AND lf.library_id IN (`+ph+`) AND lf.state != 'trashed' AND lf.ignored_at IS NULL
LIMIT 1`, append([]any{c.ownerID}, libArgs...)...).Scan(&one)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	// Builtin 「我的收藏」: an item-level favorite on a shelved item.
	err = c.a.DB.SQL.QueryRowContext(c.ctx, `
SELECT 1 FROM playback_state ps
JOIN media_item mi ON mi.id = ps.media_item_id
JOIN library_file lf ON lf.media_item_id = ps.media_item_id
WHERE ps.member_id = ? AND ps.is_favorite = 1
  AND lf.library_id IN (`+ph+`) AND lf.state != 'trashed' AND lf.ignored_at IS NULL
  AND lf.unidentified_code IS NULL
  AND ((mi.kind = 'tv' AND ps.season_number = -1 AND ps.episode_number = -1)
    OR (mi.kind != 'tv' AND ps.season_number = 0 AND ps.episode_number = 0))
LIMIT 1`, append([]any{c.ownerID}, libArgs...)...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func jfBundleSeasons(b *jfBundle) []int {
	seen := map[int]bool{}
	for _, u := range jfUnits(b.li) {
		seen[u[0]] = true
	}
	out := make([]int, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Ints(out)
	return out
}

func jfBuildEntries(bundles []*jfBundle, types map[string]bool, seasonScope *int, episodeScope *int) []jfEntry {
	entries := make([]jfEntry, 0)
	for _, b := range bundles {
		if b == nil {
			continue
		}
		kind := b.li.view.Kind
		if jfIsLeafKind(kind) {
			leaf := jfItemTypeOf(kind)
			if types[leaf] {
				for _, f := range b.li.files {
					if f.SeasonNumber == 0 && f.EpisodeNumber == 0 {
						entries = append(entries, jfEntry{kind: leaf, b: b, season: 0, episode: 0})
						break
					}
				}
			}
			continue
		}
		if types["Series"] {
			entries = append(entries, jfEntry{kind: "Series", b: b})
		}
		if types["Season"] {
			for _, s := range jfBundleSeasons(b) {
				if seasonScope == nil || *seasonScope == s {
					entries = append(entries, jfEntry{kind: "Season", b: b, season: s})
				}
			}
		}
		if types["Episode"] {
			for _, u := range jfUnits(b.li) {
				if seasonScope != nil && u[0] != *seasonScope {
					continue
				}
				if episodeScope != nil && u[1] != *episodeScope {
					continue
				}
				entries = append(entries, jfEntry{kind: "Episode", b: b, season: u[0], episode: u[1]})
			}
		}
	}
	return entries
}

func (c *jfCatalog) entriesForParent(parentRaw string, includeTypes map[string]bool, recursive *bool, search *jfSearchTerm) ([]jfEntry, bool, error) {
	if parentRaw == "" || jfIsEmptyGUID(parentRaw) {
		if search != nil || len(includeTypes) > 0 {
			types := includeTypes
			if len(types) == 0 {
				types = map[string]bool{"Movie": true, "Series": true, "Video": true}
			}
			ids, err := c.itemIDs(nil)
			if err != nil {
				return nil, false, err
			}
			bundles, err := c.loadBundles(ids)
			if err != nil {
				return nil, false, err
			}
			return jfBuildEntries(bundles, types, nil, nil), false, nil
		}
		return nil, true, nil
	}
	kind, id, season, _, ok := jfParseGUID(parentRaw)
	if !ok {
		return nil, false, errJfNotFound
	}
	if kind == jfKindFixed && id == jfFixedRootID {
		return nil, true, nil
	}
	switch kind {
	case jfKindLibrary:
		lib := c.lib(id)
		if lib == nil || !c.visible[id] {
			return nil, false, errJfNotFound
		}
		effective := recursive
		if len(includeTypes) > 0 && recursive == nil {
			t := true
			effective = &t
		}
		defaultTypes := map[string]bool{jfItemTypeOf(lib.Kind): true}
		var types map[string]bool
		if effective != nil && *effective {
			if len(includeTypes) > 0 {
				types = includeTypes
			} else if jfIsLeafKind(lib.Kind) {
				types = defaultTypes
			} else {
				types = map[string]bool{"Series": true, "Season": true, "Episode": true}
			}
		} else if len(includeTypes) > 0 {
			types = map[string]bool{}
			for k := range includeTypes {
				if defaultTypes[k] {
					types[k] = true
				}
			}
		} else {
			types = defaultTypes
		}
		ids, err := c.itemIDs(&id)
		if err != nil {
			return nil, false, err
		}
		bundles, err := c.loadBundles(ids)
		if err != nil {
			return nil, false, err
		}
		return jfBuildEntries(bundles, types, nil, nil), false, nil
	case jfKindFixed:
		if id == jfFixedCollectionsID {
			return []jfEntry{}, false, nil
		}
		return nil, false, errJfNotFound
	case jfKindCollection, jfKindCollectionView:
		col, cerr := c.loadCollection(id)
		if cerr != nil {
			return nil, false, cerr
		}
		if !c.collectionVisible(col) {
			return nil, false, errJfNotFound
		}
		ids, cerr := c.resolveMembers(col)
		if cerr != nil {
			return nil, false, cerr
		}
		ids = c.filterIDsBySearch(ids, search)
		bundles, cerr := c.loadBundles(ids)
		if cerr != nil {
			return nil, false, cerr
		}
		types := includeTypes
		if len(types) == 0 {
			types = map[string]bool{"Movie": true, "Series": true, "Video": true}
		}
		ordered := make([]*jfBundle, 0, len(ids))
		byID := map[int64]*jfBundle{}
		for _, b := range bundles {
			byID[b.li.view.MediaItemID] = b
		}
		for _, mid := range ids {
			if b := byID[mid]; b != nil {
				ordered = append(ordered, b)
			}
		}
		return jfBuildEntries(ordered, types, nil, nil), false, nil
	case jfKindItem:
		b, err := c.bundle(id)
		if err != nil {
			return nil, false, err
		}
		if b == nil {
			return nil, false, errJfNotFound
		}
		types := includeTypes
		if len(types) == 0 {
			types = map[string]bool{"Season": true}
		}
		return jfBuildEntries([]*jfBundle{b}, types, nil, nil), false, nil
	case jfKindSeason:
		b, err := c.bundle(id)
		if err != nil {
			return nil, false, err
		}
		if b == nil {
			return nil, false, errJfNotFound
		}
		s := season
		return jfBuildEntries([]*jfBundle{b}, map[string]bool{"Episode": true}, &s, nil), false, nil
	default:
		return nil, false, errJfNotFound
	}
}

func jfEntryDTO(serverID string, e jfEntry, opts jfDtoOptions) map[string]any {
	if e.kind == "Person" && e.person != nil {
		return jfPersonDTO(serverID, *e.person)
	}
	switch e.kind {
	case "Movie", "Video":
		return jfMovieDTO(serverID, e.b, opts)
	case "Series":
		return jfSeriesDTO(serverID, e.b, opts)
	case "Season":
		return jfSeasonDTO(serverID, e.b, e.season, opts)
	default:
		return jfEpisodeDTO(serverID, e.b, e.season, e.episode, opts)
	}
}

func jfEntryState(e jfEntry, season, episode int) (jfState, bool) {
	st, ok := e.b.states[[2]int{season, episode}]
	return st, ok
}

func jfEntryPlayed(e jfEntry) bool {
	if e.kind == "Person" {
		return false
	}
	if e.kind == "Movie" || e.kind == "Video" || e.kind == "Episode" {
		st, ok := jfEntryState(e, e.season, e.episode)
		return ok && st.Played
	}
	units := jfUnits(e.b.li)
	if e.kind == "Season" {
		filtered := units[:0]
		for _, u := range units {
			if u[0] == e.season {
				filtered = append(filtered, u)
			}
		}
		units = filtered
	}
	if len(units) == 0 {
		return true
	}
	for _, u := range units {
		st, ok := jfEntryState(e, u[0], u[1])
		if !ok || !st.Played {
			return false
		}
	}
	return true
}

func jfEntryResumable(e jfEntry) bool {
	if e.kind != "Movie" && e.kind != "Video" && e.kind != "Episode" {
		return false
	}
	st, ok := jfEntryState(e, e.season, e.episode)
	return ok && st.PositionMS > 0
}

func jfEntryFavorite(e jfEntry) bool {
	if e.kind == "Person" {
		return false
	}
	var s, ep int
	switch e.kind {
	case "Series":
		s, ep = -1, -1
	case "Season":
		s, ep = e.season, -1
	default:
		s, ep = e.season, e.episode
	}
	st, ok := jfEntryState(e, s, ep)
	return ok && st.IsFavorite
}

func jfEntrySearchMatch(e jfEntry, term *jfSearchTerm) bool {
	if term == nil {
		return true
	}
	if e.kind == "Person" && e.person != nil {
		return term.matches(e.person.Name, e.person.OriginalName)
	}
	if e.kind == "Episode" {
		row := e.b.episodes[[2]int{e.season, e.episode}]
		return term.matches(row.Name, "")
	}
	if e.kind == "Season" {
		row := e.b.seasons[e.season]
		return term.matches(row.Name, "")
	}
	return term.matches(e.b.li.view.Title, e.b.li.originalTitle)
}

func jfEntrySortName(e jfEntry) string {
	if e.kind == "Person" && e.person != nil {
		return strings.ToLower(e.person.Name)
	}
	if e.kind == "Episode" {
		row := e.b.episodes[[2]int{e.season, e.episode}]
		name := row.Name
		if name == "" {
			name = fmt.Sprintf("%04d%04d", e.season, e.episode)
		}
		return strings.ToLower(name)
	}
	if e.kind == "Season" {
		return fmt.Sprintf("%04d", e.season)
	}
	return strings.ToLower(e.b.li.view.Title)
}

func jfEntryPremiereDate(e jfEntry) string {
	if e.kind == "Episode" {
		row := e.b.episodes[[2]int{e.season, e.episode}]
		return row.AirDate
	}
	if e.b.li.metadata.ReleaseDate != nil {
		return *e.b.li.metadata.ReleaseDate
	}
	return ""
}

func jfEntryCommunityRating(e jfEntry) float64 {
	if e.kind == "Episode" {
		row := e.b.episodes[[2]int{e.season, e.episode}]
		if row.VoteAverage != nil {
			return *row.VoteAverage
		}
		return 0
	}
	if e.b.li.metadata.VoteAverage != nil {
		return *e.b.li.metadata.VoteAverage
	}
	return 0
}

func jfEntryUnits(e jfEntry) [][2]int {
	if e.kind == "Movie" || e.kind == "Video" || e.kind == "Episode" {
		return [][2]int{{e.season, e.episode}}
	}
	return jfUnits(e.b.li)
}

func jfEntryDateCreated(e jfEntry) string {
	best := ""
	for _, u := range jfEntryUnits(e) {
		for i := range e.b.li.files {
			f := &e.b.li.files[i]
			if f.SeasonNumber == u[0] && f.EpisodeNumber == u[1] {
				if f.CreatedAtRaw > best {
					best = f.CreatedAtRaw
				}
			}
		}
	}
	return best
}

func jfEntryDatePlayed(e jfEntry) string {
	best := ""
	for _, u := range jfEntryUnits(e) {
		if st, ok := jfEntryState(e, u[0], u[1]); ok && st.LastPlayedAt != nil && *st.LastPlayedAt > best {
			best = *st.LastPlayedAt
		}
	}
	return best
}

func jfCompareInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func jfCompareFloat(a, b float64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func jfSortCompare(name string, a, b jfEntry) int {
	switch name {
	case "SortName", "Name":
		return strings.Compare(jfEntrySortName(a), jfEntrySortName(b))
	case "ProductionYear":
		ya, yb := 0, 0
		if a.b.li.view.Year != nil {
			ya = *a.b.li.view.Year
		}
		if b.b.li.view.Year != nil {
			yb = *b.b.li.view.Year
		}
		return jfCompareInt(ya, yb)
	case "PremiereDate":
		return strings.Compare(jfEntryPremiereDate(a), jfEntryPremiereDate(b))
	case "CommunityRating":
		return jfCompareFloat(jfEntryCommunityRating(a), jfEntryCommunityRating(b))
	case "Runtime":
		return jfCompareInt(int(jfUnitRuntimeMS(a.b, a.season, a.episode)), int(jfUnitRuntimeMS(b.b, b.season, b.episode)))
	case "DateCreated":
		return strings.Compare(jfEntryDateCreated(a), jfEntryDateCreated(b))
	case "DatePlayed":
		return strings.Compare(jfEntryDatePlayed(a), jfEntryDatePlayed(b))
	case "ParentIndexNumber", "AiredEpisodeOrder", "IndexNumber":
		if c := jfCompareInt(a.season, b.season); c != 0 {
			return c
		}
		return jfCompareInt(a.episode, b.episode)
	}
	return 0
}

func jfSortEntries(entries []jfEntry, sortBy, sortOrders []string) []jfEntry {
	if len(sortBy) == 0 {
		return entries
	}
	if sortBy[0] == "Random" {
		return entries
	}
	sortable := map[string]bool{
		"SortName": true, "Name": true, "ProductionYear": true, "PremiereDate": true,
		"CommunityRating": true, "Runtime": true, "DateCreated": true, "DatePlayed": true,
		"ParentIndexNumber": true, "AiredEpisodeOrder": true, "IndexNumber": true,
	}
	result := entries
	for pos := len(sortBy) - 1; pos >= 0; pos-- {
		name := sortBy[pos]
		if !sortable[name] {
			continue
		}
		order := "Ascending"
		if pos < len(sortOrders) {
			order = sortOrders[pos]
		} else if len(sortOrders) > 0 {
			order = sortOrders[len(sortOrders)-1]
		}
		desc := strings.HasPrefix(strings.ToLower(order), "desc")
		sort.SliceStable(result, func(i, j int) bool {
			cmp := jfSortCompare(name, result[i], result[j])
			if desc {
				return cmp > 0
			}
			return cmp < 0
		})
	}
	return result
}

func jfPaginateEntries(entries []jfEntry, start, limit int) []jfEntry {
	if start < 0 {
		start = 0
	}
	if start > len(entries) {
		start = len(entries)
	}
	page := entries[start:]
	if limit >= 0 && limit < len(page) {
		page = page[:limit]
	}
	return page
}

func (a *App) jfUserViews(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	cat, err := a.newJfCatalog(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	items := make([]any, 0, len(cat.libs)+2)
	for _, l := range cat.libs {
		items = append(items, jfLibraryViewDTO(l, cat.serverID, a.jfLibraryCoverTag(ctx, l.ID)))
	}
	hasCollections, err := cat.hasVisibleCollection()
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if hasCollections {
		items = append(items, jfCollectionsViewDTO(cat.serverID))
	}
	virtual, err := cat.virtualLibraries()
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	for _, v := range virtual {
		items = append(items, jfVirtualLibraryViewDTO(cat.serverID, v, cat.coverPosterTag(v.CoverItemID)))
	}
	writeJSON(w, http.StatusOK, a.jfQueryResult(items, len(items), 0))
}

func jfItemsRootMap(serverID string) map[string]any {
	return map[string]any{
		"Name": "Media Folders", "ServerId": serverID, "Id": jfRootGUID(),
		"Type": "UserRootFolder", "MediaType": "Unknown", "IsFolder": true,
	}
}

func (a *App) jfItemsRoot(w http.ResponseWriter, r *http.Request) {
	compat, err := a.jfServer(r.Context())
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	writeJSON(w, http.StatusOK, jfItemsRootMap(compat.ServerID))
}

func jfBoxsetScope(parentRaw string, includeTypes map[string]bool) (bool, *int64) {
	var kind byte
	var id int64
	var hasRef bool
	if parentRaw != "" && !jfIsEmptyGUID(parentRaw) {
		if k, i, _, _, ok := jfParseGUID(parentRaw); ok {
			kind, id, hasRef = k, i, true
		}
	}
	if hasRef && kind == jfKindFixed && id == jfFixedCollectionsID {
		return true, nil
	}
	if len(includeTypes) != 1 || !includeTypes["BoxSet"] {
		return false, nil
	}
	if !hasRef {
		return true, nil
	}
	if kind == jfKindLibrary {
		return true, &id
	}
	return false, nil
}

func (a *App) jfItems(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	cat, err := a.newJfCatalog(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	q := r.URL.Query()
	opts := jfParseDtoOptions(r)
	includeTypes := jfStringSet(jfParseComma(q.Get("includeItemTypes")))
	excludeTypes := jfStringSet(jfParseComma(q.Get("excludeItemTypes")))
	recursive := jfQueryBoolPtr(q, "recursive")
	parentRaw := q.Get("parentId")
	idsRaw := jfParseComma(q.Get("ids"))
	searchTerm := jfParseTerm(q.Get("searchTerm"))
	personIDs := jfParseComma(q.Get("personIds"))
	startIndex := jfParseIntDefault(q.Get("startIndex"), 0)
	limit := jfParseIntDefault(q.Get("limit"), -1)
	sortBy := jfParseComma(q.Get("sortBy"))
	sortOrders := jfParseComma(q.Get("sortOrder"))

	boxset, boxsetLib := jfBoxsetScope(parentRaw, includeTypes)
	if boxset {
		dtos, total, berr := a.jfBoxsetPage(ctx, cat, boxsetLib, sortBy, sortOrders, startIndex, limit)
		if berr != nil {
			jfEmpty(w, 500)
			return
		}
		writeJSON(w, http.StatusOK, a.jfQueryResult(dtos, total, startIndex))
		return
	}

	var entries []jfEntry
	rootViews := false
	if len(idsRaw) > 0 {
		seenBundles := map[int64]*jfBundle{}
		var refs []struct {
			kind    byte
			id      int64
			season  int
			episode int
		}
		for _, raw := range idsRaw {
			k, id, s, ep, ok := jfParseGUID(raw)
			if !ok {
				continue
			}
			refs = append(refs, struct {
				kind    byte
				id      int64
				season  int
				episode int
			}{k, id, s, ep})
		}
		// Preload only visible items with in-place files.
		for _, ref := range refs {
			if ref.kind == jfKindLibrary {
				continue
			}
			if _, ok := seenBundles[ref.id]; ok {
				continue
			}
			b, err := cat.bundle(ref.id)
			if err != nil {
				jfEmpty(w, 500)
				return
			}
			seenBundles[ref.id] = b
		}
		for _, ref := range refs {
			b := seenBundles[ref.id]
			if b == nil {
				continue
			}
			switch ref.kind {
			case jfKindItem:
				entries = append(entries, jfEntry{kind: jfItemTypeOf(b.li.view.Kind), b: b})
			case jfKindSeason:
				entries = append(entries, jfEntry{kind: "Season", b: b, season: ref.season})
			case jfKindEpisode:
				entries = append(entries, jfEntry{kind: "Episode", b: b, season: ref.season, episode: ref.episode})
			}
		}
	} else {
		entries, rootViews, err = cat.entriesForParent(parentRaw, includeTypes, recursive, searchTerm)
		if errors.Is(err, errJfNotFound) {
			jfEmpty(w, 404)
			return
		}
		if err != nil {
			jfEmpty(w, 500)
			return
		}
	}
	if rootViews {
		items := make([]any, 0, len(cat.libs))
		for _, l := range cat.libs {
			items = append(items, jfLibraryViewDTO(l, cat.serverID, a.jfLibraryCoverTag(ctx, l.ID)))
		}
		writeJSON(w, http.StatusOK, a.jfQueryResult(items, len(items), 0))
		return
	}

	if len(personIDs) > 0 {
		ids := make([]int64, 0)
		for _, raw := range personIDs {
			if k, id, _, _, ok := jfParseGUID(raw); ok && k == jfKindPerson {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			ph, args := jfInClause(ids)
			rows, qerr := a.DB.SQL.QueryContext(ctx,
				"SELECT DISTINCT media_item_id FROM media_item_person WHERE person_id IN ("+ph+")", args...)
			if qerr == nil {
				allowed := map[int64]bool{}
				for rows.Next() {
					var mid int64
					if rows.Scan(&mid) == nil {
						allowed[mid] = true
					}
				}
				_ = rows.Close()
				filtered := entries[:0]
				for _, e := range entries {
					if allowed[e.b.li.view.MediaItemID] {
						filtered = append(filtered, e)
					}
				}
				entries = filtered
			}
		}
	}

	if len(excludeTypes) > 0 {
		filtered := entries[:0]
		for _, e := range entries {
			if !excludeTypes[e.kind] {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	if searchTerm != nil {
		filtered := entries[:0]
		for _, e := range entries {
			if jfEntrySearchMatch(e, searchTerm) {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	years := map[int]bool{}
	for _, y := range jfParseComma(q.Get("years")) {
		if n, err := strconv.Atoi(y); err == nil {
			years[n] = true
		}
	}
	if len(years) > 0 {
		filtered := entries[:0]
		for _, e := range entries {
			if e.b.li.view.Year != nil && years[*e.b.li.view.Year] {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	genres := jfStringSet(jfParsePipe(q.Get("genres")))
	if len(genres) > 0 {
		filtered := entries[:0]
		for _, e := range entries {
			if !e.b.li.hasMetadata {
				continue
			}
			matched := false
			for _, g := range jfMetaGenres(e.b.li.metadata.GenresRaw) {
				if genres[g] {
					matched = true
					break
				}
			}
			if matched {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	ratings := jfStringSet(jfParsePipe(q.Get("officialRatings")))
	if len(ratings) > 0 {
		filtered := entries[:0]
		for _, e := range entries {
			if !e.b.li.hasMetadata || e.b.li.metadata.ContentRating == nil {
				continue
			}
			if ratings[*e.b.li.metadata.ContentRating] {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	filters := jfStringSet(jfParseComma(q.Get("filters")))
	isPlayed := jfQueryBoolPtr(q, "isPlayed")
	isFavorite := jfQueryBoolPtr(q, "isFavorite")
	if filters["IsPlayed"] || (isPlayed != nil && *isPlayed) {
		filtered := entries[:0]
		for _, e := range entries {
			if jfEntryPlayed(e) {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	if filters["IsUnplayed"] || (isPlayed != nil && !*isPlayed) {
		filtered := entries[:0]
		for _, e := range entries {
			if !jfEntryPlayed(e) {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	if filters["IsResumable"] {
		filtered := entries[:0]
		for _, e := range entries {
			if jfEntryResumable(e) {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	if filters["IsFavorite"] || (isFavorite != nil && *isFavorite) {
		filtered := entries[:0]
		for _, e := range entries {
			if jfEntryFavorite(e) {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}

	var personEntries []jfEntry
	if includeTypes["Person"] && len(idsRaw) == 0 {
		personEntries, err = cat.personEntriesForSearch(searchTerm, nil)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
	}
	entries = jfSortEntries(entries, sortBy, sortOrders)
	entries = append(entries, personEntries...)
	total := len(entries)
	page := jfPaginateEntries(entries, startIndex, limit)
	items := make([]any, 0, len(page))
	for _, e := range page {
		items = append(items, jfEntryDTO(cat.serverID, e, opts))
	}
	writeJSON(w, http.StatusOK, a.jfQueryResult(items, total, startIndex))
}

func (a *App) jfBoxsetPage(ctx context.Context, cat *jfCatalog, libraryID *int64, sortBy, sortOrders []string, startIndex, limit int) ([]any, int, error) {
	cols, err := cat.visibleCollections(libraryID)
	if err != nil {
		return nil, 0, err
	}
	type row struct {
		col   *jfCollection
		count int
		cover *int64
	}
	var rows []row
	for _, col := range cols {
		ids, err := cat.resolveMembers(col)
		if err != nil {
			return nil, 0, err
		}
		if len(ids) == 0 {
			continue
		}
		cover := col.CoverItemID
		if cover == nil {
			v := ids[0]
			cover = &v
		}
		rows = append(rows, row{col: col, count: len(ids), cover: cover})
	}
	if len(sortBy) > 0 && sortBy[0] != "Random" {
		for pos := len(sortBy) - 1; pos >= 0; pos-- {
			name := sortBy[pos]
			if name != "SortName" && name != "Name" && name != "DateCreated" {
				continue
			}
			order := "Ascending"
			if pos < len(sortOrders) {
				order = sortOrders[pos]
			} else if len(sortOrders) > 0 {
				order = sortOrders[len(sortOrders)-1]
			}
			desc := strings.HasPrefix(strings.ToLower(order), "desc")
			sort.SliceStable(rows, func(i, j int) bool {
				var cmp int
				if name == "DateCreated" {
					cmp = strings.Compare(rows[i].col.CreatedAt, rows[j].col.CreatedAt)
				} else {
					cmp = strings.Compare(strings.ToLower(rows[i].col.Name), strings.ToLower(rows[j].col.Name))
				}
				if desc {
					return cmp > 0
				}
				return cmp < 0
			})
		}
	}
	total := len(rows)
	start := startIndex
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	page := rows[start:]
	if limit >= 0 && limit < len(page) {
		page = page[:limit]
	}
	out := make([]any, 0, len(page))
	for _, r := range page {
		if r.cover == nil && r.col.CoverItemID != nil {
			r.cover = r.col.CoverItemID
		}
		out = append(out, jfBoxsetDTO(cat.serverID, r.col, r.count, cat.coverPosterTag(r.cover)))
	}
	return out, total, nil
}

func (a *App) jfItemsCounts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	cat, err := a.newJfCatalog(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	var movieLibs, tvLibs []int64
	movieCount, seriesCount, episodeCount, videoCount := 0, 0, 0, 0
	for _, l := range cat.libs {
		switch l.Kind {
		case "movie":
			if l.StatsItemCount > 0 {
				movieLibs = append(movieLibs, l.ID)
				movieCount += l.StatsItemCount
			}
		case "tv":
			if l.StatsItemCount > 0 {
				tvLibs = append(tvLibs, l.ID)
				seriesCount += l.StatsItemCount
				episodeCount += l.StatsEpisodeCount
			}
		case "video":
			if l.StatsItemCount > 0 {
				videoCount += l.StatsItemCount
			}
		}
	}
	distinctItems := func(libIDs []int64) (int, error) {
		ph, args := jfInClause(libIDs)
		var n int
		err := a.DB.SQL.QueryRowContext(ctx, `
SELECT COUNT(*) FROM (
  SELECT DISTINCT media_item_id FROM library_file
  WHERE library_id IN (`+ph+`) AND media_item_id IS NOT NULL AND state = 'in_place'
)`, args...).Scan(&n)
		return n, err
	}
	if len(movieLibs) > 1 {
		if movieCount, err = distinctItems(movieLibs); err != nil {
			jfEmpty(w, 500)
			return
		}
	}
	if len(tvLibs) > 1 {
		if seriesCount, err = distinctItems(tvLibs); err != nil {
			jfEmpty(w, 500)
			return
		}
		ph, args := jfInClause(tvLibs)
		var n int
		if err := a.DB.SQL.QueryRowContext(ctx, `
SELECT COUNT(*) FROM (
  SELECT DISTINCT media_item_id, season_number, episode_number FROM library_file
  WHERE library_id IN (`+ph+`) AND media_item_id IS NOT NULL AND state = 'in_place'
)`, args...).Scan(&n); err != nil {
			jfEmpty(w, 500)
			return
		}
		episodeCount = n
	}
	movieCount += videoCount
	writeJSON(w, http.StatusOK, map[string]any{
		"MovieCount": movieCount, "SeriesCount": seriesCount, "EpisodeCount": episodeCount,
		"ArtistCount": 0, "ProgramCount": 0, "TrailerCount": 0, "SongCount": 0,
		"AlbumCount": 0, "MusicVideoCount": 0, "BoxSetCount": 0, "BookCount": 0,
		"ItemCount": movieCount + seriesCount + episodeCount,
	})
}

func (a *App) jfItemsFilters(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "Filters2") {
		writeJSON(w, http.StatusOK, map[string]any{"Genres": []any{}, "Tags": []any{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Genres": []any{}, "Tags": []any{}, "OfficialRatings": []any{}, "Years": []any{},
	})
}

func (a *App) jfItemsLatest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	cat, err := a.newJfCatalog(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	q := r.URL.Query()
	opts := jfParseDtoOptions(r)
	limit := jfParseIntDefault(q.Get("limit"), 20)
	groupItems := true
	if vals, ok := q["groupItems"]; ok && len(vals) > 0 {
		groupItems = strings.ToLower(strings.TrimSpace(vals[0])) == "true"
	}
	parentRaw := q.Get("parentId")
	var libraryID *int64
	var memberIDs []int64
	hasMemberIDs := false
	if parentRaw != "" {
		kind, id, _, _, ok := jfParseGUID(parentRaw)
		if ok {
			switch kind {
			case jfKindLibrary:
				if !cat.visible[id] {
					jfEmpty(w, 404)
					return
				}
				libraryID = &id
			case jfKindCollectionView:
				col, cerr := cat.loadCollection(id)
				if cerr != nil {
					jfEmpty(w, 500)
					return
				}
				if !cat.collectionVisible(col) {
					jfEmpty(w, 404)
					return
				}
				ids, cerr := cat.resolveMembers(col)
				if cerr != nil {
					jfEmpty(w, 500)
					return
				}
				memberIDs = ids
				hasMemberIDs = true
			}
		}
	}
	isPlayed := jfQueryBoolPtr(q, "isPlayed")
	playedFilter := false
	if isPlayed == nil {
		playedFilter = false
	} else {
		playedFilter = *isPlayed
	}
	vis := cat.visibleIDs()
	if len(vis) == 0 || (hasMemberIDs && len(memberIDs) == 0) {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	ph, args := jfInClause(vis)
	query := `
SELECT lf.media_item_id, lf.season_number, lf.episode_number, mi.kind,
       MAX(lf.created_at) AS latest_created, MIN(lf.id) AS min_id
FROM library_file lf
JOIN media_item mi ON mi.id = lf.media_item_id`
	if libraryID == nil && !hasMemberIDs {
		query += ` JOIN library lib ON lib.id = lf.library_id`
	}
	if isPlayed != nil {
		query += ` LEFT JOIN playback_state ps ON ps.media_item_id = lf.media_item_id
  AND ps.season_number = lf.season_number AND ps.episode_number = lf.episode_number
  AND ps.member_id = ?`
		args = append([]any{ownerID}, args...)
	}
	query += `
WHERE lf.media_item_id IS NOT NULL AND lf.state = 'in_place' AND lf.ignored_at IS NULL
  AND lf.unidentified_code IS NULL AND mi.kind != 'photo'
  AND lf.library_id IN (` + ph + `)`
	if libraryID != nil {
		query += ` AND lf.library_id = ?`
		args = append(args, *libraryID)
	} else if hasMemberIDs {
		mph, margs := jfInClause(memberIDs)
		query += ` AND lf.media_item_id IN (` + mph + `)`
		args = append(args, margs...)
	} else {
		query += ` AND lib.exclude_from_home = 0`
	}
	if isPlayed != nil {
		if playedFilter {
			query += ` AND ps.played = 1`
		} else {
			query += ` AND (ps.id IS NULL OR ps.played = 0)`
		}
	}
	query += `
GROUP BY lf.media_item_id, lf.season_number, lf.episode_number, mi.kind
ORDER BY latest_created DESC, min_id ASC, lf.media_item_id ASC, lf.season_number ASC, lf.episode_number ASC`
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	type latestCand struct {
		itemID          int64
		season, episode int
		kind            string
	}
	var candidates []latestCand
	for rows.Next() {
		var c latestCand
		var created string
		var minID int64
		if err := rows.Scan(&c.itemID, &c.season, &c.episode, &c.kind, &created, &minID); err != nil {
			_ = rows.Close()
			jfEmpty(w, 500)
			return
		}
		candidates = append(candidates, c)
	}
	_ = rows.Close()
	selected := make([]latestCand, 0)
	grouped := map[int64]int{}
	for _, c := range candidates {
		if len(selected) >= limit {
			break
		}
		if jfIsLeafKind(c.kind) {
			selected = append(selected, c)
			continue
		}
		if !groupItems {
			selected = append(selected, c)
			continue
		}
		if grouped[c.itemID] > 0 {
			grouped[c.itemID]++
			continue
		}
		grouped[c.itemID] = 1
		selected = append(selected, c)
	}
	ids := make([]int64, 0)
	seen := map[int64]bool{}
	for _, c := range selected {
		if !seen[c.itemID] {
			seen[c.itemID] = true
			ids = append(ids, c.itemID)
		}
	}
	bundles := map[int64]*jfBundle{}
	for _, id := range ids {
		b, err := cat.bundle(id)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		bundles[id] = b
	}
	dtos := make([]any, 0, len(selected))
	dtoCands := make([]latestCand, 0, len(selected))
	for _, c := range selected {
		b := bundles[c.itemID]
		if b == nil {
			continue
		}
		if jfIsLeafKind(c.kind) {
			dtos = append(dtos, jfMovieDTO(cat.serverID, b, opts))
		} else {
			dtos = append(dtos, jfEpisodeDTO(cat.serverID, b, c.season, c.episode, opts))
		}
		dtoCands = append(dtoCands, c)
	}
	if groupItems {
		for i, c := range dtoCands {
			dto, _ := dtos[i].(map[string]any)
			if dto == nil || dto["Type"] != "Episode" {
				continue
			}
			count := grouped[c.itemID]
			if count > 1 {
				series := jfSeriesDTO(cat.serverID, bundles[c.itemID], opts)
				series["ChildCount"] = count
				dtos[i] = series
			}
		}
	}
	writeJSON(w, http.StatusOK, dtos)
}

func (a *App) jfResumeItems(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	cat, err := a.newJfCatalog(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	q := r.URL.Query()
	opts := jfParseDtoOptions(r)
	mediaTypes := jfStringSet(jfParseComma(q.Get("mediaTypes")))
	startIndex := jfParseIntDefault(q.Get("startIndex"), 0)
	limit := jfParseIntDefault(q.Get("limit"), -1)
	if len(mediaTypes) > 0 && !mediaTypes["Video"] {
		writeJSON(w, http.StatusOK, a.jfQueryResult([]any{}, 0, startIndex))
		return
	}
	vis := cat.visibleIDs()
	type cand struct {
		itemID          int64
		season, episode int
	}
	var candidates []cand
	if len(vis) > 0 {
		ph, args := jfInClause(vis)
		query := `
SELECT ps.media_item_id, ps.season_number, ps.episode_number
FROM playback_state ps
JOIN media_item mi ON mi.id = ps.media_item_id
WHERE ps.member_id = ? AND ps.position_ms > 0
  AND EXISTS (
    SELECT 1 FROM library_file lf
    WHERE lf.media_item_id = ps.media_item_id
      AND lf.season_number = ps.season_number
      AND lf.episode_number = ps.episode_number
      AND lf.state = 'in_place' AND lf.ignored_at IS NULL
      AND lf.library_id IN (` + ph + `)
  )
  AND ((mi.kind = 'movie' AND ps.season_number = 0 AND ps.episode_number = 0) OR mi.kind = 'tv')
ORDER BY COALESCE(ps.last_played_at, mi.created_at) DESC, ps.media_item_id ASC,
         ps.season_number ASC, ps.episode_number ASC`
		args = append([]any{ownerID}, args...)
		rows, qerr := a.DB.SQL.QueryContext(ctx, query, args...)
		if qerr != nil {
			jfEmpty(w, 500)
			return
		}
		for rows.Next() {
			var c cand
			if err := rows.Scan(&c.itemID, &c.season, &c.episode); err != nil {
				_ = rows.Close()
				jfEmpty(w, 500)
				return
			}
			candidates = append(candidates, c)
		}
		_ = rows.Close()
	}
	total := len(candidates)
	if startIndex < 0 {
		startIndex = 0
	}
	if startIndex > total {
		startIndex = total
	}
	page := candidates[startIndex:]
	if limit >= 0 && limit < len(page) {
		page = page[:limit]
	}
	bundles := map[int64]*jfBundle{}
	for _, c := range page {
		if _, ok := bundles[c.itemID]; ok {
			continue
		}
		b, err := cat.bundle(c.itemID)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		bundles[c.itemID] = b
	}
	items := make([]any, 0, len(page))
	for _, c := range page {
		b := bundles[c.itemID]
		if b == nil {
			continue
		}
		if jfIsLeafKind(b.li.view.Kind) {
			has := false
			for _, f := range b.li.files {
				if f.SeasonNumber == 0 && f.EpisodeNumber == 0 {
					has = true
					break
				}
			}
			if !has {
				continue
			}
			items = append(items, jfMovieDTO(cat.serverID, b, opts))
			continue
		}
		has := false
		for _, f := range b.li.files {
			if f.SeasonNumber == c.season && f.EpisodeNumber == c.episode {
				has = true
				break
			}
		}
		if !has {
			continue
		}
		items = append(items, jfEpisodeDTO(cat.serverID, b, c.season, c.episode, opts))
	}
	writeJSON(w, http.StatusOK, a.jfQueryResult(items, total, startIndex))
}

func (a *App) jfItemDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	rawID := chi.URLParam(r, "item_id")
	if jfIsEmptyGUID(rawID) {
		compat, err := a.jfServer(ctx)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		writeJSON(w, http.StatusOK, jfItemsRootMap(compat.ServerID))
		return
	}
	kind, itemID, season, episode, ok := jfParseGUID(rawID)
	if !ok {
		jfEmpty(w, 404)
		return
	}
	cat, err := a.newJfCatalog(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	opts := jfAllFieldsOptions()
	switch kind {
	case jfKindLibrary:
		lib := cat.lib(itemID)
		if lib == nil || !cat.visible[itemID] {
			jfEmpty(w, 404)
			return
		}
		writeJSON(w, http.StatusOK, jfLibraryViewDTO(*lib, cat.serverID, a.jfLibraryCoverTag(ctx, itemID)))
		return
	case jfKindFixed:
		if itemID == jfFixedCollectionsID {
			writeJSON(w, http.StatusOK, jfCollectionsViewDTO(cat.serverID))
			return
		}
		jfEmpty(w, 404)
		return
	case jfKindCollection:
		col, err := cat.loadCollection(itemID)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		if !cat.collectionVisible(col) {
			jfEmpty(w, 404)
			return
		}
		ids, err := cat.resolveMembers(col)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		cover := col.CoverItemID
		if cover == nil && len(ids) > 0 {
			v := ids[0]
			cover = &v
		}
		writeJSON(w, http.StatusOK, jfBoxsetDTO(cat.serverID, col, len(ids), cat.coverPosterTag(cover)))
		return
	case jfKindCollectionView:
		col, err := cat.loadCollection(itemID)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		if !cat.collectionVisible(col) {
			jfEmpty(w, 404)
			return
		}
		ids, err := cat.resolveMembers(col)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		cover := col.CoverItemID
		if cover == nil && len(ids) > 0 {
			v := ids[0]
			cover = &v
		}
		var lib *jfLibrary
		if col.LibraryID != nil {
			lib = cat.lib(*col.LibraryID)
			if lib != nil && lib.Kind == "photo" {
				jfEmpty(w, 404)
				return
			}
		}
		ctype := ""
		if lib != nil {
			ctype = jfCollectionType(lib.Kind)
		}
		writeJSON(w, http.StatusOK, jfVirtualLibraryViewDTO(cat.serverID, jfVirtualLibrary{col: col, ChildCount: len(ids), CoverItemID: cover, CollectionType: ctype}, cat.coverPosterTag(cover)))
		return
	case jfKindPerson:
		var p jfPerson
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT id, name, COALESCE(original_name, ''), COALESCE(profile_path, '') FROM person WHERE id = ?`, itemID).
			Scan(&p.ID, &p.Name, &p.OriginalName, &p.ProfilePath)
		if errors.Is(err, sql.ErrNoRows) {
			jfEmpty(w, 404)
			return
		}
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		writeJSON(w, http.StatusOK, jfPersonDTO(cat.serverID, p))
		return
	}
	b, err := cat.bundle(itemID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if b == nil {
		jfEmpty(w, 404)
		return
	}
	var dto map[string]any
	switch kind {
	case jfKindItem:
		if jfIsLeafKind(b.li.view.Kind) {
			dto = jfMovieDTO(cat.serverID, b, opts)
		} else {
			dto = jfSeriesDTO(cat.serverID, b, opts)
		}
	case jfKindSeason:
		dto = jfSeasonDTO(cat.serverID, b, season, opts)
	case jfKindEpisode:
		has := false
		for _, f := range b.li.files {
			if f.SeasonNumber == season && f.EpisodeNumber == episode {
				has = true
				break
			}
		}
		if !has {
			jfEmpty(w, 404)
			return
		}
		dto = jfEpisodeDTO(cat.serverID, b, season, episode, opts)
	default:
		jfEmpty(w, 404)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

func jfSelectSource(files []fileRecord, mediaSourceID, itemRaw string) []fileRecord {
	if mediaSourceID == "" {
		return files
	}
	normalized := strings.ToLower(strings.ReplaceAll(mediaSourceID, "-", ""))
	for i := range files {
		if jfGUID(jfKindMediaSource, files[i].ID, 0, 0) == normalized {
			return []fileRecord{files[i]}
		}
	}
	itemNorm := strings.ToLower(strings.ReplaceAll(itemRaw, "-", ""))
	if normalized == itemNorm && len(files) > 0 {
		return []fileRecord{files[0]}
	}
	return nil
}

func jfApplySubtitleDelivery(source map[string]any, f *fileRecord, itemGUID, token string) {
	streams, _ := source["MediaStreams"].([]any)
	msGUID := jfGUID(jfKindMediaSource, f.ID, 0, 0)
	for _, raw := range streams {
		m, _ := raw.(map[string]any)
		if m == nil {
			continue
		}
		if t, _ := m["Type"].(string); t != "Subtitle" {
			continue
		}
		if ext, _ := m["IsExternal"].(bool); !ext {
			continue
		}
		codec, _ := m["Codec"].(string)
		fmtName := codec
		switch fmtName {
		case "subrip":
			fmtName = "srt"
		case "webvtt":
			fmtName = "vtt"
		}
		if fmtName == "" {
			fmtName = "srt"
		}
		idx, _ := m["Index"].(int)
		m["DeliveryMethod"] = "External"
		m["IsExternalUrl"] = false
		m["DeliveryUrl"] = fmt.Sprintf("/Videos/%s/%s/Subtitles/%d/0/Stream.%s?ApiKey=%s",
			itemGUID, msGUID, idx, fmtName, token)
	}
}

func (a *App) jfPlaybackInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	rawID := chi.URLParam(r, "item_id")
	kind, itemID, season, episode, ok := jfParseGUID(rawID)
	if !ok || (kind != jfKindItem && kind != jfKindEpisode) {
		jfEmpty(w, 404)
		return
	}
	var body map[string]any
	if r.Method == http.MethodPost {
		body = jfReadJSONObjectBody(r)
	}
	q := r.URL.Query()
	mediaSourceID, _ := jfQueryLookup(q, "mediaSourceId")
	if mediaSourceID == "" && body != nil {
		if raw, ok := jfMapLookup(body, "mediaSourceId"); ok && raw != nil {
			mediaSourceID = fmt.Sprint(raw)
		}
	}
	neg := parseNegotiation(q, body)
	ident := jfIdentityFromContext(ctx)
	memberID := ownerID
	if ident != nil {
		memberID = ident.MemberID
	}
	cat, err := a.newJfCatalog(ctx, memberID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	exists, err := cat.mediaItemExists(itemID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if !exists {
		jfEmpty(w, 404)
		return
	}
	files, err := cat.filesForRef(itemID, kind, season, episode)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	selected := jfSelectSource(files, mediaSourceID, rawID)
	if len(selected) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"MediaSources": []any{}, "ErrorCode": "NoCompatibleStream",
		})
		return
	}
	token := ""
	if ident != nil {
		token = ident.Token
	}
	unit := playbackUnitKey{ItemID: itemID}
	if kind == jfKindEpisode {
		unit.Season, unit.Episode = int64(season), int64(episode)
	}
	audioMem, subtitleMem := jfLoadRememberedTracks(ctx, a, memberID, itemID, unit)
	itemGUID := jfGUID(jfKindItem, itemID, 0, 0)
	if kind == jfKindEpisode {
		itemGUID = jfGUID(jfKindEpisode, itemID, season, episode)
	}
	playSessionID := randomHex(16)
	policy, _ := a.loadPlaybackPolicy(ctx)
	hw := a.jfHardwareForSegment(neg.SegmentContainer)
	sources := make([]any, 0, len(selected))
	for i := range selected {
		f := &selected[i]
		cloudInfo, _ := a.Library.CloudFileByLibraryFile(ctx, f.ID)
		source := jfMediaSourceDTO(f, cloudInfo == nil, false)
		if source == nil {
			continue
		}
		jfApplySubtitleDelivery(source, f, itemGUID, token)
		jfApplyDefaultTracks(source, f, itemID, a, ctx, memberID, unit, audioMem, subtitleMem)
		if cloudInfo != nil {
			// Cloud-backed files are served through the server relay, never by
			// probing a placeholder path or redirecting to Quark.
			source["Path"] = strings.TrimRight(httpBaseURL(r), "/") + "/api/v1/playback/cloud/" + cloudInfo.PublicToken
			source["Protocol"] = "Http"
			source["IsRemote"] = true
			source["SupportsDirectPlay"] = true
			source["SupportsDirectStream"] = true
			source["SupportsTranscoding"] = false
			name := cloudInfo.SelectedFileName
			if name == "" {
				name = cloudInfo.RemotePath
			}
			if name != "" {
				if ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), "."); ext != "" {
					source["Container"] = ext
				}
			}
			if cloudInfo.RemoteSize > 0 {
				source["Size"] = cloudInfo.RemoteSize
			}
		} else if f.ShareToken != "" {
			source["Path"] = strings.TrimRight(httpBaseURL(r), "/") + "/api/v1/playback/share/" + f.ShareToken
			source["SupportsDirectPlay"] = true
			source["SupportsDirectStream"] = true
			source["SupportsTranscoding"] = false
		} else if jfRecordIsDisc(f) {
			jfApplyDiscTranscoding(source, f, itemGUID, token, playSessionID, neg.AudioStreamIndex)
		} else {
			a.jfApplyTranscodeNegotiation(ctx, source, f, itemID, itemGUID, token, playSessionID, neg, policy, hw)
		}
		sources = append(sources, source)
	}
	if len(sources) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"MediaSources": []any{}, "ErrorCode": "NoCompatibleStream",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"MediaSources": sources, "PlaySessionId": playSessionID,
	})
}

func (a *App) jfRestoreSessionFromStream(ctx context.Context, ident *jfIdentity, unit playbackUnitKey) {
	if a.playActivity == nil || ident == nil || a.playActivity.hasSession(ident.DeviceID) {
		return
	}
	var lastSeen, startedAt sql.NullString
	var endPos sql.NullInt64
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT last_seen_at, end_position_ms, started_at FROM playback_log
WHERE member_id = ? AND device_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?
  AND ended_at IS NULL AND viewing_id IS NULL ORDER BY id DESC LIMIT 1`,
		ident.MemberID, ident.DeviceID, unit.ItemID, unit.Season, unit.Episode).Scan(&lastSeen, &endPos, &startedAt)
	if err != nil || !lastSeen.Valid {
		return
	}
	seen, perr := settings.ParseDBTime(lastSeen.String)
	if perr != nil || time.Since(seen).Seconds() >= 300 {
		return
	}
	var pos *int64
	if endPos.Valid {
		v := endPos.Int64
		pos = &v
	}
	var startPtr *time.Time
	if startedAt.Valid {
		if ts, err := settings.ParseDBTime(startedAt.String); err == nil {
			startPtr = &ts
		}
	}
	client := playbackClientInfo{Name: ident.Client, DeviceName: ident.DeviceName, DeviceID: ident.DeviceID, Version: ident.Version}
	a.playActivity.restoreSession(ident.DeviceID, ident.MemberID, client, unit, pos, startPtr)
}

func (a *App) jfVideoStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rawID := chi.URLParam(r, "item_id")
	kind, itemID, season, episode, ok := jfParseGUID(rawID)
	if !ok || (kind != jfKindItem && kind != jfKindEpisode) {
		jfEmpty(w, 404)
		return
	}
	q := r.URL.Query()
	if strings.ToLower(q.Get("static")) != "true" {
		jfTextError(w, http.StatusBadRequest, "Error processing request.")
		return
	}
	ident := jfIdentityFromContext(ctx)
	if ident != nil && a.playActivity != nil && a.playActivity.deviceEnded(ident.DeviceID) {
		jfTextError(w, http.StatusBadRequest, "播放已被管理员结束")
		return
	}
	memberID := a.jfCurrentOwner(r)
	if ident != nil {
		memberID = ident.MemberID
	}
	cat, err := a.newJfCatalog(ctx, memberID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	files, err := cat.filesForRef(itemID, kind, season, episode)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	selected := jfSelectSource(files, q.Get("mediaSourceId"), rawID)
	if len(selected) == 0 {
		jfEmpty(w, 404)
		return
	}
	f := &selected[0]
	if r.Method == http.MethodGet && f.DurationSeconds != nil && *f.DurationSeconds > 0 {
		a.scheduleTrickplay(f.ID, f.FilePath, *f.DurationSeconds, strings.ToLower(derefStr(f.Container)), 90*time.Second)
	}
	if f.ShareToken != "" || !f.LocalBytes {
		if cloudInfo, err := a.Library.CloudFileByLibraryFile(ctx, f.ID); err == nil && cloudInfo != nil {
			a.serveCloudPlayback(w, r, localeFrom(r), cloudInfo)
			return
		}
		if info, err := a.Library.SharePlaybackByLibraryFile(ctx, f.ID); err == nil && info != nil {
			a.serveShareRedirect(w, r, localeFrom(r), info)
			return
		}
	}
	if !f.LocalBytes {
		jfEmpty(w, 404)
		return
	}
	path := f.FilePath
	fileContainer := derefStr(f.Container)
	if jfIsStrm(f.FilePath) {
		source, ok := parseStrmFile(f.FilePath)
		if !ok {
			jfEmpty(w, 404)
			return
		}
		if source.remote != "" {
			if token := parseCloudTokenFromSTRM(source.remote); token != "" {
				cloudInfo, err := a.Library.CloudPlaybackByToken(ctx, token)
				if err != nil || cloudInfo == nil {
					jfEmpty(w, 404)
					return
				}
				a.serveCloudPlayback(w, r, localeFrom(r), cloudInfo)
				return
			}
			w.Header().Set("Location", source.remote)
			w.WriteHeader(http.StatusFound)
			return
		}
		if source.local == "" {
			jfEmpty(w, 404)
			return
		}
		path = source.local
		fileContainer = jfLocalStrmContainer(f.Container, path)
	}
	chosen := chi.URLParam(r, "container")
	if chosen == "" {
		chosen = q.Get("container")
	}
	if chosen == "" {
		chosen = fileContainer
	}
	if chosen == "" {
		chosen = filepath.Ext(path)
	}
	mime := mimeForContainer(chosen)
	unit := playbackUnitKey{ItemID: itemID}
	if kind == jfKindEpisode {
		unit.Season, unit.Episode = int64(season), int64(episode)
	}
	if jfRecordIsDisc(f) && !strings.EqualFold(derefStr(f.Container), "iso") {
		disc := jfDiscSourceFor(f, true)
		if disc == nil || len(disc.Clips) != 1 {
			jfEmpty(w, 404)
			return
		}
		clip := disc.Clips[0]
		if len(clip.ByteRanges) > 0 {
			serveFileWindows(w, r, clip.Path, clip.ByteRanges, "video/mp2t")
			return
		}
		info, err := os.Stat(clip.Path)
		if err != nil || !info.Mode().IsRegular() {
			jfEmpty(w, 404)
			return
		}
		serveFileWithRanges(w, r, clip.Path, info.Size(), "video/mp2t")
		return
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || !info.Mode().IsRegular() {
		jfEmpty(w, 404)
		return
	}
	size := info.Size()
	if ident != nil {
		if r.Method == http.MethodGet {
			a.jfRestoreSessionFromStream(ctx, ident, unit)
		}
		clientInfo := playbackClientInfo{Name: ident.Client, DeviceName: ident.DeviceName, DeviceID: ident.DeviceID, Version: ident.Version}
		meter := a.playActivity.registerStream(ident.DeviceID, streamKindPlay, ident.MemberID, unit, &f.ID, filepath.Base(path), size, clientInfo, jfRangeStart(r), nil)
		defer a.playActivity.unregisterStream(meter)
		serveJFBytes(w, r, path, size, mime, "", meter.add)
		return
	}
	serveFileWithRanges(w, r, path, size, mime)
}

func (a *App) jfShowEpisodes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	cat, err := a.newJfCatalog(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	q := r.URL.Query()
	opts := jfParseDtoOptions(r)
	var targetItemID int64
	var seasonScope *int
	seasonIDRaw := q.Get("seasonId")
	if seasonIDRaw != "" {
		sk, sid, ss, _, sok := jfParseGUID(seasonIDRaw)
		if !sok || sk != jfKindSeason {
			writeJSON(w, http.StatusNotFound, "No season exists with Id "+seasonIDRaw)
			return
		}
		targetItemID = sid
		s := ss
		seasonScope = &s
	} else {
		sk, sid, _, _, sok := jfParseGUID(chi.URLParam(r, "series_id"))
		if !sok || sk != jfKindItem {
			writeJSON(w, http.StatusNotFound, "Series not found")
			return
		}
		targetItemID = sid
		if sp := q.Get("season"); sp != "" {
			trimmed := strings.TrimPrefix(sp, "-")
			allDigits := trimmed != ""
			for _, c := range trimmed {
				if c < '0' || c > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				if n, err := strconv.Atoi(sp); err == nil {
					seasonScope = &n
				}
			}
		}
	}
	b, err := cat.bundle(targetItemID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if b == nil || b.li.view.Kind != "tv" {
		writeJSON(w, http.StatusNotFound, "Series not found")
		return
	}
	units := jfUnits(b.li)
	if seasonIDRaw != "" && seasonScope != nil {
		found := false
		for _, u := range units {
			if u[0] == *seasonScope {
				found = true
				break
			}
		}
		if !found {
			writeJSON(w, http.StatusNotFound, "No season exists with Id "+seasonIDRaw)
			return
		}
	}
	filtered := make([][2]int, 0, len(units))
	for _, u := range units {
		if seasonScope == nil || u[0] == *seasonScope {
			filtered = append(filtered, u)
		}
	}
	startIndex := jfParseIntDefault(q.Get("startIndex"), 0)
	limit := jfParseIntDefault(q.Get("limit"), -1)
	total := len(filtered)
	if startIndex < 0 {
		startIndex = 0
	}
	if startIndex > total {
		startIndex = total
	}
	page := filtered[startIndex:]
	if limit >= 0 && limit < len(page) {
		page = page[:limit]
	}
	items := make([]any, 0, len(page))
	for _, u := range page {
		items = append(items, jfEpisodeDTO(cat.serverID, b, u[0], u[1], opts))
	}
	writeJSON(w, http.StatusOK, a.jfQueryResult(items, total, startIndex))
}

func (a *App) jfShowSeasons(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	kind, itemID, _, _, ok := jfParseGUID(chi.URLParam(r, "series_id"))
	if !ok || kind != jfKindItem {
		jfEmpty(w, 404)
		return
	}
	cat, err := a.newJfCatalog(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	b, err := cat.bundle(itemID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if b == nil || b.li.view.Kind != "tv" {
		jfEmpty(w, 404)
		return
	}
	opts := jfParseDtoOptions(r)
	seasons := jfBundleSeasons(b)
	if isSpecial := jfQueryBoolPtr(r.URL.Query(), "isSpecialSeason"); isSpecial != nil && !*isSpecial {
		filtered := seasons[:0]
		for _, s := range seasons {
			if s != 0 {
				filtered = append(filtered, s)
			}
		}
		seasons = filtered
	}
	items := make([]any, 0, len(seasons))
	for _, s := range seasons {
		items = append(items, jfSeasonDTO(cat.serverID, b, s, opts))
	}
	writeJSON(w, http.StatusOK, a.jfQueryResult(items, len(items), 0))
}

func (a *App) jfEmptyArray(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, []any{})
}
func (a *App) jfNoContent(w http.ResponseWriter, r *http.Request) { jfEmpty(w, http.StatusNoContent) }
func (a *App) jfResumeEmpty(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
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

// Keep imported packages referenced where only some builds use them.
var _ = net.IP{}
