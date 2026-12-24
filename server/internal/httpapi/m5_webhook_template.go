package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// ---------------------------------------------------------------------------
// Minimal Handlebars renderer (Jellyfin webhook template subset)
// ---------------------------------------------------------------------------

type webhookTemplateError struct {
	Message string
	Key     string
	Params  map[string]any
}

func (e *webhookTemplateError) Error() string { return e.Message }

func newWebhookTemplateError(key string, params map[string]any) *webhookTemplateError {
	return &webhookTemplateError{
		Message: i18n.T("zh-Hans", key, params),
		Key:     key,
		Params:  params,
	}
}

var (
	webhookTagRe = regexp.MustCompile(`(?s)\{\{\{(.*?)\}\}\}|\{\{(.*?)\}\}`)
	webhookArgRe = regexp.MustCompile(`'[^']*'|"[^"]*"|\S+`)
)

func webhookHTMLEscape(text string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(text)
}

func webhookStringify(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		if v {
			return "True"
		}
		return "False"
	case json.Number:
		return v.String()
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

func webhookResolveArg(token string, values map[string]any) string {
	if len(token) >= 2 && (token[0] == '\'' || token[0] == '"') && token[len(token)-1] == token[0] {
		return token[1 : len(token)-1]
	}
	return webhookStringify(values[token])
}

func webhookQuoteURL(text string) string {
	const hexDigits = "0123456789ABCDEF"
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '-' || c == '~' {
			out.WriteByte(c)
			continue
		}
		out.WriteByte('%')
		out.WriteByte(hexDigits[c>>4])
		out.WriteByte(hexDigits[c&0x0f])
	}
	return out.String()
}

func webhookJSONEncodeString(text string) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(text); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func webhookApplyInline(name string, args []string, values map[string]any) (string, error) {
	resolved := make([]string, len(args))
	for i, arg := range args {
		resolved[i] = webhookResolveArg(arg, values)
	}
	first := ""
	if len(resolved) > 0 {
		first = resolved[0]
	}
	switch name {
	case "url_encode":
		return webhookQuoteURL(first), nil
	case "json_encode":
		return webhookJSONEncodeString(first)
	case "link_to":
		text := first
		if len(resolved) > 1 {
			text = resolved[1]
		}
		return `<a href="` + first + `">` + text + `</a>`, nil
	default:
		return "", newWebhookTemplateError("settings.webhook.template.unsupportedHelper", map[string]any{"name": name})
	}
}

func webhookBlockTruth(name string, args []string, values map[string]any) bool {
	if name == "if_equals" {
		left := ""
		if len(args) > 0 {
			left = webhookResolveArg(args[0], values)
		}
		right := ""
		if len(args) > 1 {
			right = webhookResolveArg(args[1], values)
		}
		return strings.EqualFold(left, right)
	}
	if len(args) > 0 {
		return webhookResolveArg(args[0], values) != ""
	}
	return false
}

type webhookTemplateBlock struct {
	name   string
	truth  bool
	inElse bool
}

func webhookRenderTemplate(template string, values map[string]any) (string, error) {
	var out strings.Builder
	var stack []webhookTemplateBlock
	pos := 0
	pendingTrim := false

	emit := func(text string) {
		if pendingTrim {
			text = strings.TrimLeftFunc(text, unicode.IsSpace)
			pendingTrim = false
		}
		if text == "" {
			return
		}
		for _, layer := range stack {
			if layer.truth == layer.inElse {
				return
			}
		}
		out.WriteString(text)
	}

	matches := webhookTagRe.FindAllStringSubmatchIndex(template, -1)
	for _, match := range matches {
		literal := template[pos:match[0]]
		rawInner := ""
		escape := true
		if match[2] >= 0 {
			rawInner = template[match[2]:match[3]]
			escape = false
		} else if match[4] >= 0 {
			rawInner = template[match[4]:match[5]]
		}
		inner := strings.TrimSpace(rawInner)
		if strings.HasPrefix(inner, "~") {
			literal = strings.TrimRightFunc(literal, unicode.IsSpace)
			inner = strings.TrimSpace(inner[1:])
		}
		trimAfter := strings.HasSuffix(inner, "~")
		if trimAfter {
			inner = strings.TrimSpace(inner[:len(inner)-1])
		}
		emit(literal)

		if strings.HasPrefix(inner, "!") {
			pendingTrim = pendingTrim || trimAfter
			pos = match[1]
			continue
		}
		switch {
		case strings.HasPrefix(inner, "#"):
			parts := webhookArgRe.FindAllString(inner[1:], -1)
			name := ""
			var args []string
			if len(parts) > 0 {
				name = parts[0]
				args = parts[1:]
			}
			if name != "if_equals" && name != "if_exist" {
				return "", newWebhookTemplateError("settings.webhook.template.unsupportedBlock", map[string]any{"name": name})
			}
			stack = append(stack, webhookTemplateBlock{name: name, truth: webhookBlockTruth(name, args, values)})
		case strings.HasPrefix(inner, "/"):
			name := strings.TrimSpace(inner[1:])
			if len(stack) == 0 || stack[len(stack)-1].name != name {
				return "", newWebhookTemplateError("settings.webhook.template.closingMismatch", map[string]any{"tag": "{{/" + name + "}}"})
			}
			stack = stack[:len(stack)-1]
		case inner == "else":
			if len(stack) == 0 {
				return "", newWebhookTemplateError("settings.webhook.template.elseOutside", map[string]any{"tag": "{{else}}"})
			}
			if stack[len(stack)-1].inElse {
				return "", newWebhookTemplateError("settings.webhook.template.duplicateElse", map[string]any{"tag": "{{else}}"})
			}
			stack[len(stack)-1].inElse = true
		default:
			parts := webhookArgRe.FindAllString(inner, -1)
			if len(parts) > 1 {
				text, err := webhookApplyInline(parts[0], parts[1:], values)
				if err != nil {
					return "", err
				}
				emit(text)
			} else {
				text := ""
				if len(parts) == 1 {
					text = webhookStringify(values[parts[0]])
				}
				if escape {
					text = webhookHTMLEscape(text)
				}
				emit(text)
			}
		}
		pendingTrim = pendingTrim || trimAfter
		pos = match[1]
	}
	emit(template[pos:])
	if len(stack) > 0 {
		return "", newWebhookTemplateError("settings.webhook.template.unclosed", map[string]any{"tag": "{{/if_…}}"})
	}
	return out.String(), nil
}

// ---------------------------------------------------------------------------
// Jellyfin-compatible formatter
// ---------------------------------------------------------------------------

type webhookJFTarget struct {
	Level   string
	Season  *int
	Episode *int
}

func webhookMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func webhookIntPtr(v any) *int {
	switch x := v.(type) {
	case nil:
		return nil
	case int:
		return &x
	case int64:
		n := int(x)
		return &n
	case float64:
		if x != float64(int(x)) {
			return nil
		}
		n := int(x)
		return &n
	case json.Number:
		n, err := x.Int64()
		if err != nil {
			return nil
		}
		v := int(n)
		return &v
	default:
		return nil
	}
}

func webhookIntVal(v any) int {
	if p := webhookIntPtr(v); p != nil {
		return *p
	}
	return 0
}

func webhookBoolVal(v any) bool {
	b, _ := v.(bool)
	return b
}

func webhookStringVal(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return webhookStringify(v)
}

func webhookTargetFor(media map[string]any, season *int, episode *int, level string) webhookJFTarget {
	if level == "" {
		kind, _ := media["kind"].(string)
		if kind == "movie" || season == nil {
			if kind == "movie" {
				level = "movie"
			} else {
				level = "series"
			}
		} else if episode != nil {
			level = "episode"
		} else {
			level = "season"
		}
	}
	return webhookJFTarget{Level: level, Season: season, Episode: episode}
}

func webhookJFTargets(name string, data map[string]any) []webhookJFTarget {
	media := webhookMap(data["media"])
	if strings.HasPrefix(name, "library.item.") {
		return []webhookJFTarget{webhookTargetFor(media, webhookIntPtr(data["season"]), webhookIntPtr(data["episode"]), webhookStringVal(data["level"]))}
	}
	if strings.HasPrefix(name, "playback.marked_") {
		units, _ := data["units"].([]any)
		if len(units) == 0 {
			return []webhookJFTarget{webhookTargetFor(media, nil, nil, "")}
		}
		out := make([]webhookJFTarget, 0, len(units))
		for _, raw := range units {
			unit := webhookMap(raw)
			out = append(out, webhookTargetFor(media, webhookIntPtr(unit["season"]), webhookIntPtr(unit["episode"]), "episode"))
		}
		return out
	}
	if data["unit"] == nil {
		return []webhookJFTarget{webhookTargetFor(media, nil, nil, "movie")}
	}
	unit := webhookMap(data["unit"])
	return []webhookJFTarget{webhookTargetFor(media, webhookIntPtr(unit["season"]), webhookIntPtr(unit["episode"]), "episode")}
}

func webhookJFTargetGUID(target webhookJFTarget, mediaID int) string {
	switch target.Level {
	case "season":
		season := 0
		if target.Season != nil {
			season = *target.Season
		}
		return jfGUID(jfKindSeason, int64(mediaID), season, 0)
	case "episode":
		season, episode := 0, 0
		if target.Season != nil {
			season = *target.Season
		}
		if target.Episode != nil {
			episode = *target.Episode
		}
		return jfGUID(jfKindEpisode, int64(mediaID), season, episode)
	default:
		return jfGUID(jfKindItem, int64(mediaID), 0, 0)
	}
}

func webhookUserGUID(memberID int) string {
	if memberID == 0 {
		return jfAdminGUID()
	}
	return jfGUID(jfKindMemberUser, int64(memberID), 0, 0)
}

func webhookFormatHHMMSS(ms *int) string {
	if ms == nil || *ms <= 0 {
		return "00:00:00"
	}
	seconds := *ms / 1000
	return fmt.Sprintf("%02d:%02d:%02d", seconds/3600, (seconds%3600)/60, seconds%60)
}

func webhookISOWithOffset(t time.Time) string {
	_, offset := t.Zone()
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	base := t.Format("2006-01-02T15:04:05")
	if t.Nanosecond()/1000 != 0 {
		base = t.Format("2006-01-02T15:04:05.000000")
	}
	return fmt.Sprintf("%s%s%02d:%02d", base, sign, offset/3600, (offset%3600)/60)
}

var webhookJFItemTypes = map[string]string{
	"movie":   "Movie",
	"episode": "Episode",
	"season":  "Season",
	"series":  "Series",
}

func webhookJFVariables(notificationType string, data map[string]any, target webhookJFTarget, occurredAt time.Time, server webhookServerInfo, username, episodeTitle string, completed, favorite bool) map[string]any {
	media := webhookMap(data["media"])
	client := webhookMap(data["client"])
	mediaID := webhookIntVal(media["id"])
	memberID := webhookIntVal(data["member_id"])
	title := webhookStringVal(media["title"])
	name := title
	if target.Level == "episode" && episodeTitle != "" {
		name = episodeTitle
	}
	var year any = ""
	if y := webhookIntVal(media["year"]); y != 0 {
		year = y
	}
	var tmdb any = ""
	if v := media["tmdb_id"]; v != nil {
		tmdb = v
	}
	var imdb any = ""
	if v := media["imdb_id"]; v != nil {
		imdb = v
	}
	duration := webhookIntVal(data["duration_ms"])
	position := webhookIntVal(data["position_ms"])
	clientName := webhookStringVal(client["name"])
	values := map[string]any{
		"ServerId":              server.ID,
		"ServerName":            server.Name,
		"ServerVersion":         server.Version,
		"ServerUrl":             server.URL,
		"NotificationType":      notificationType,
		"UserId":                webhookUserGUID(memberID),
		"NotificationUsername":  username,
		"Username":              username,
		"DeviceName":            webhookStringVal(client["device_name"]),
		"DeviceId":              webhookStringVal(client["device_id"]),
		"ClientName":            clientName,
		"Client":                clientName,
		"Timestamp":             webhookISOWithOffset(occurredAt.In(time.Local)),
		"UtcTimestamp":          settings.FormatAPITime(occurredAt.UTC()),
		"ItemId":                webhookJFTargetGUID(target, mediaID),
		"ItemType":              webhookJFItemTypes[target.Level],
		"Name":                  name,
		"Overview":              "",
		"Year":                  year,
		"Provider_tmdb":         tmdb,
		"Provider_imdb":         imdb,
		"RunTime":               webhookFormatHHMMSS(&duration),
		"RunTimeTicks":          int64(duration) * 10_000,
		"PlaybackPosition":      webhookFormatHHMMSS(&position),
		"PlaybackPositionTicks": int64(position) * 10_000,
		"PlayedToCompletion":    completed,
		"Played":                webhookBoolVal(data["played"]),
		"PlayCount":             webhookIntVal(data["play_count"]),
		"Favorite":              favorite,
		"IsPaused":              false,
	}
	if target.Level == "episode" {
		season, episode := 0, 0
		if target.Season != nil {
			season = *target.Season
		}
		if target.Episode != nil {
			episode = *target.Episode
		}
		values["SeriesName"] = title
		values["SeriesId"] = jfGUID(jfKindItem, int64(mediaID), 0, 0)
		values["SeasonNumber"] = season
		values["SeasonNumber00"] = fmt.Sprintf("%02d", season)
		values["SeasonNumber000"] = fmt.Sprintf("%03d", season)
		values["EpisodeNumber"] = episode
		values["EpisodeNumber00"] = fmt.Sprintf("%02d", episode)
		values["EpisodeNumber000"] = fmt.Sprintf("%03d", episode)
	}
	return values
}

func (a *App) webhookJellyfinLookups(ctx context.Context, data map[string]any, wanted []webhookJFTarget, server webhookServerInfo) (string, map[[2]int]string, error) {
	username := server.Username
	memberID := webhookIntVal(data["member_id"])
	if memberID != 0 {
		var name sql.NullString
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT username FROM member WHERE id = ?`, memberID).Scan(&name)
		if err != nil && err != sql.ErrNoRows {
			return "", nil, err
		}
		if name.Valid && name.String != "" {
			username = name.String
		}
	}
	pairs := map[[2]int]bool{}
	for _, target := range wanted {
		if target.Level == "episode" && target.Season != nil && target.Episode != nil {
			pairs[[2]int{*target.Season, *target.Episode}] = true
		}
	}
	titles := map[[2]int]string{}
	mediaID := webhookIntVal(webhookMap(data["media"])["id"])
	if len(pairs) > 0 && mediaID != 0 {
		rows, err := a.DB.SQL.QueryContext(ctx,
			`SELECT season_number, episode_number, name FROM media_episode WHERE media_item_id = ?`, mediaID)
		if err != nil {
			return "", nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var season, episode int
			var name string
			if err := rows.Scan(&season, &episode, &name); err != nil {
				return "", nil, err
			}
			key := [2]int{season, episode}
			if pairs[key] && name != "" {
				titles[key] = name
			}
		}
		if err := rows.Err(); err != nil {
			return "", nil, err
		}
	}
	return username, titles, nil
}

func (a *App) webhookJellyfinRender(ctx context.Context, info webhookDeliveryInfo, data map[string]any, server webhookServerInfo, template string) ([]webhookOutboundRequest, error) {
	isTest := info.Name == "webhook.test"
	notificationType := ""
	if isTest {
		notificationType = "PlaybackStop"
	} else {
		notificationType = webhookJellyfinTypes[info.Name]
	}
	if notificationType == "" {
		return nil, nil
	}
	targetName := info.Name
	if isTest {
		targetName = "playback.stopped"
	}
	wanted := webhookJFTargets(targetName, data)
	username, titles, err := a.webhookJellyfinLookups(ctx, data, wanted, server)
	if err != nil {
		return nil, err
	}
	occurredAt, err := time.Parse(time.RFC3339Nano, info.OccurredAt)
	if err != nil {
		occurredAt = time.Now().UTC()
	}
	headers := http.Header{}
	headers.Set("Content-Type", "application/json; charset=utf-8")
	headers.Set("User-Agent", "MovieClaw/"+server.Version)
	out := make([]webhookOutboundRequest, 0, len(wanted))
	for _, target := range wanted {
		episodeTitle := ""
		if target.Level == "episode" && target.Season != nil && target.Episode != nil {
			episodeTitle = titles[[2]int{*target.Season, *target.Episode}]
		}
		values := webhookJFVariables(
			notificationType, data, target, occurredAt, server, username, episodeTitle,
			webhookBoolVal(data["completed"]), info.Name == "library.item.favorited",
		)
		body, err := webhookRenderTemplate(template, values)
		if err != nil {
			return nil, err
		}
		out = append(out, webhookOutboundRequest{Body: []byte(body), Headers: headers.Clone()})
	}
	return out, nil
}
