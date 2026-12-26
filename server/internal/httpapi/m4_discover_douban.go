package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

var doubanFullCollectionLimits = map[string]int{
	"movie_top250":     250,
	"movie_high_score": 500,
}

var (
	doubanLimiterMu   sync.Mutex
	doubanLimiterLast time.Time
)

// doubanWait enforces the 1 request/second budget used by the Python client.
func doubanWait(ctx context.Context) error {
	doubanLimiterMu.Lock()
	now := time.Now()
	slot := doubanLimiterLast.Add(time.Second)
	if slot.Before(now) {
		slot = now
	}
	doubanLimiterLast = slot
	doubanLimiterMu.Unlock()
	wait := time.Until(slot)
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type discoverDoubanClient struct {
	baseURL string
	http    *http.Client
}

func (a *App) newDiscoverDoubanClient(ctx context.Context) *discoverDoubanClient {
	return &discoverDoubanClient{
		baseURL: strings.TrimRight(a.discoverEffectiveDoubanBaseURL(ctx), "/"),
		// 豆瓣始终直连：不走「设置 → 网络」代理，也不继承环境变量代理。
		http: egressHTTPClientForProxy(nil, 20*time.Second, true, nil),
	}
}

func doubanNetworkMessage(what string) string {
	return fmt.Sprintf("无法连通豆瓣（%s）。请检查服务器网络；如所在网络不通，可在「设置 → 网络」配置豆瓣接口镜像地址", what)
}

func doubanGenericMessage(what string) string {
	return fmt.Sprintf("访问豆瓣%s失败，请稍后重试", what)
}

func (c *discoverDoubanClient) getJSON(ctx context.Context, path string, params map[string]string, what string) (map[string]any, *discoverErr) {
	q := url.Values{}
	for k, v := range params {
		q.Set(k, v)
	}
	rawURL := strings.TrimRight(c.baseURL, "/") + "/" + strings.TrimLeft(path, "/")
	if enc := q.Encode(); enc != "" {
		rawURL += "?" + enc
	}
	if err := doubanWait(ctx); err != nil {
		return nil, newDiscoverErr("douban_network", doubanNetworkMessage(what))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, newDiscoverErr("douban_generic", doubanGenericMessage(what))
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15")
	req.Header.Set("Referer", "https://m.douban.com/movie/")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, newDiscoverErr("douban_network", doubanNetworkMessage(what))
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, newDiscoverErr("douban_network", doubanNetworkMessage(what))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newDiscoverErr("douban_generic", doubanGenericMessage(what))
	}
	var out map[string]any
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, newDiscoverErr("douban_generic", doubanGenericMessage(what))
	}
	return out, nil
}

func (c *discoverDoubanClient) collection(ctx context.Context, collectionID string, count, start int) (map[string]any, *discoverErr) {
	return c.getJSON(ctx, "/subject_collection/"+collectionID+"/items", map[string]string{
		"start":      fmt.Sprintf("%d", start),
		"count":      fmt.Sprintf("%d", count),
		"items_only": "1",
		"for_mobile": "1",
	}, "榜单")
}

func (c *discoverDoubanClient) detail(ctx context.Context, doubanID string) (map[string]any, *discoverErr) {
	data, err := c.getJSON(ctx, "/movie/"+doubanID, map[string]string{"for_mobile": "1"}, "详情")
	if err != nil {
		return nil, err
	}
	if !discoverTruthy(data["id"]) || strings.TrimSpace(discoverStringOf(data["title"])) == "" {
		return nil, newDiscoverErr("douban_generic", "豆瓣未返回有效的条目详情")
	}
	return data, nil
}

func (c *discoverDoubanClient) celebrities(ctx context.Context, doubanID string) (map[string]any, *discoverErr) {
	return c.getJSON(ctx, "/movie/"+doubanID+"/celebrities", map[string]string{"for_mobile": "1"}, "演职员表")
}

func (a *App) doubanDiscoverRow(ctx context.Context, locale, mediaType, collectionID string) ([]discoverCard, *discoverErr) {
	_ = locale
	client := a.newDiscoverDoubanClient(ctx)
	data, derr := client.collection(ctx, collectionID, 30, 0)
	if derr != nil {
		return nil, derr
	}
	items := make([]discoverCard, 0)
	for _, raw := range discoverArrayOfMaps(data["subject_collection_items"]) {
		if card, ok := doubanCardFromRaw(raw, mediaType); ok {
			items = append(items, card)
		}
	}
	if len(items) < 4 {
		items = []discoverCard{}
	}
	return items, nil
}

func (a *App) doubanFullCollection(ctx context.Context, locale, collectionID string) ([]discoverCard, *discoverErr) {
	_ = locale
	limit, ok := doubanFullCollectionLimits[collectionID]
	if !ok {
		return nil, newDiscoverErr("douban_generic", "该榜单不存在或未开放完整浏览")
	}
	client := a.newDiscoverDoubanClient(ctx)
	items := make([]discoverCard, 0)
	seen := map[string]bool{}
	start := 0
	for start < limit {
		data, derr := client.collection(ctx, collectionID, limit-start, start)
		if derr != nil {
			if len(items) == 0 {
				return nil, derr
			}
			break
		}
		rawItems := discoverArrayOfMaps(data["subject_collection_items"])
		if len(rawItems) == 0 {
			break
		}
		for _, raw := range rawItems {
			if card, ok := doubanCardFromRaw(raw, "movie"); ok {
				if !seen[card.ID] {
					seen[card.ID] = true
					items = append(items, card)
				}
			}
		}
		start += len(rawItems)
	}
	if len(items) == 0 {
		return nil, newDiscoverErr("douban_generic", "豆瓣暂未返回该榜单数据，请稍后重试")
	}
	return items, nil
}

func doubanCardFromRaw(raw map[string]any, kind string) (discoverCard, bool) {
	rawType := discoverStringOf(raw["type"])
	if rawType != "" && rawType != kind {
		return discoverCard{}, false
	}
	id := discoverIDString(raw["id"])
	title := discoverStringOf(raw["title"])
	subtitle := discoverStringOf(raw["card_subtitle"])
	yearText := ""
	if y := raw["year"]; discoverTruthy(y) {
		yearText = discoverStringOf(y)
	} else {
		yearText = strings.SplitN(subtitle, " / ", 2)[0]
	}
	poster := ""
	if cover := discoverMapOf(raw["cover"]); cover != nil {
		poster = discoverStringOf(cover["url"])
	}
	if poster == "" {
		if pic := discoverMapOf(raw["pic"]); pic != nil {
			poster = discoverStringOf(pic["large"])
		}
	}
	if poster == "" {
		poster = discoverStringOf(raw["cover_url"])
	}
	year, ok := discoverYearFromText(yearText)
	if id == "" || title == "" || !ok || poster == "" {
		return discoverCard{}, false
	}
	genres := discoverArrayOfStrings(raw["genres"])
	if len(genres) == 0 {
		parts := strings.Split(subtitle, " / ")
		genreText := ""
		if len(parts) > 2 {
			genreText = parts[2]
		}
		genres = strings.Fields(genreText)
	}
	if len(genres) > 3 {
		genres = genres[:3]
	}
	var backdrop *string
	if arr, ok := raw["photos"].([]any); ok && len(arr) > 0 {
		switch first := arr[0].(type) {
		case map[string]any:
			value := discoverStringOf(first["large"])
			if value == "" {
				value = discoverStringOf(first["url"])
			}
			if value != "" {
				backdrop = &value
			}
		case string:
			if first != "" {
				backdrop = &first
			}
		}
	}
	rating := 0.0
	if ratingMap := discoverMapOf(raw["rating"]); ratingMap != nil {
		rating = discoverFloatValue(ratingMap["value"])
	}
	rating = math.Round(rating*10) / 10
	originalTitle := discoverStringOf(raw["original_title"])
	if originalTitle == "" {
		originalTitle = title
	}
	overview := discoverStringOf(raw["description"])
	if overview == "" {
		overview = discoverStringOf(raw["info"])
	}
	if overview == "" {
		overview = subtitle
	}
	return discoverCard{
		ID:            id,
		Source:        "douban",
		Type:          kind,
		Title:         title,
		OriginalTitle: originalTitle,
		Year:          year,
		Rating:        rating,
		Genres:        genres,
		Overview:      strings.TrimSpace(overview),
		PosterURL:     poster,
		BackdropURL:   backdrop,
	}, true
}

var (
	doubanCJKPattern       = regexp.MustCompile(`[\x{3400}-\x{9fff}\x{3040}-\x{30ff}\x{ac00}-\x{d7af}]`)
	doubanLatinRoleTail    = regexp.MustCompile(`\s+[A-Za-z][A-Za-z0-9 .'’-]*$`)
	doubanDurationPattern  = regexp.MustCompile(`^(\d+)分钟$`)
	doubanPlaceholderRoles = map[string]bool{
		"演员": true, "配音": true, "配音演员": true, "导演": true,
		"编剧": true, "制片人": true, "主演": true,
		"actor": true, "actress": true, "voice": true,
		"voice actor": true, "voice actress": true,
		"director": true, "writer": true, "producer": true,
	}
)

func doubanStripLatinTail(text string) string {
	if !doubanCJKPattern.MatchString(text) {
		return text
	}
	return strings.TrimSpace(doubanLatinRoleTail.ReplaceAllString(text, ""))
}

func doubanNormalizeRole(person map[string]any) *string {
	raw, ok := person["character"].(string)
	if !ok {
		return nil
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	hasPrefix := strings.HasPrefix(raw, "饰 ") || strings.HasPrefix(raw, "饰演 ")
	role := raw
	role = strings.TrimPrefix(role, "饰 ")
	role = strings.TrimPrefix(role, "饰演 ")
	role = doubanStripLatinTail(strings.TrimSpace(role))
	if role == "" {
		return nil
	}
	if !hasPrefix {
		folded := strings.ToLower(role)
		if doubanPlaceholderRoles[folded] {
			return nil
		}
		if categoryRaw, ok := person["category"].(string); ok {
			category := doubanStripLatinTail(strings.TrimSpace(categoryRaw))
			if category != "" && folded == strings.ToLower(category) {
				return nil
			}
		}
	}
	return &role
}

func doubanPeopleMembers(people any) []discoverCastMember {
	arr, ok := people.([]any)
	if !ok {
		return []discoverCastMember{}
	}
	if len(arr) > 16 {
		arr = arr[:16]
	}
	members := make([]discoverCastMember, 0, len(arr))
	for _, item := range arr {
		person, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name := strings.TrimSpace(discoverStringOf(person["name"]))
		if name == "" {
			continue
		}
		avatar := ""
		rawAvatar, hasAvatar := person["avatar"]
		useCover := !hasAvatar
		if !useCover {
			switch av := rawAvatar.(type) {
			case nil:
				useCover = true
			case string:
				useCover = av == ""
			case map[string]any:
				useCover = len(av) == 0
			default:
				useCover = !discoverTruthy(rawAvatar)
			}
		}
		if useCover {
			rawAvatar = person["cover_url"]
		}
		switch av := rawAvatar.(type) {
		case map[string]any:
			for _, key := range []string{"large", "normal", "small"} {
				if v := discoverStringOf(av[key]); v != "" {
					avatar = v
					break
				}
			}
		case string:
			avatar = av
		}
		var avatarPtr *string
		if avatar != "" {
			x := avatar
			avatarPtr = &x
		}
		members = append(members, discoverCastMember{
			Name:      name,
			Role:      doubanNormalizeRole(person),
			AvatarURL: avatarPtr,
		})
	}
	return members
}

func doubanIntOrNil(v any) (int64, bool) {
	if v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		if f, err := x.Float64(); err == nil && f == math.Trunc(f) {
			return int64(f), true
		}
	case float64:
		if x == math.Trunc(x) {
			return int64(x), true
		}
	case int:
		return int64(x), true
	case int64:
		return x, true
	}
	return 0, false
}

func doubanAscii(s string) bool {
	if s == "" {
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func (a *App) doubanTitleDetail(ctx context.Context, locale, doubanID string) (*discoverDetail, *discoverErr) {
	_ = locale
	client := a.newDiscoverDoubanClient(ctx)
	data, derr := client.detail(ctx, doubanID)
	if derr != nil {
		return nil, derr
	}
	kind := "movie"
	if discoverStringOf(data["type"]) == "tv" || discoverTruthy(data["is_tv"]) {
		kind = "tv"
	}
	yearText := discoverStringOf(data["year"])
	cover := discoverStringOf(data["cover_url"])
	if cover == "" {
		if pic := discoverMapOf(data["pic"]); pic != nil {
			cover = discoverStringOf(pic["large"])
		}
	}
	year, ok := discoverYearFromText(yearText)
	if !ok || cover == "" {
		return nil, newDiscoverErr("douban_generic", "该豆瓣条目缺少年份或海报，暂时无法展示详情")
	}
	rating := 0.0
	if ratingMap := discoverMapOf(data["rating"]); ratingMap != nil {
		rating = discoverFloatValue(ratingMap["value"])
	}
	rating = math.Round(rating*10) / 10
	aliases := make([]string, 0)
	if arr, ok := data["aka"].([]any); ok {
		for _, item := range arr {
			if !discoverTruthy(item) {
				continue
			}
			aliases = append(aliases, discoverStringOf(item))
		}
	}
	title := discoverStringOf(data["title"])
	originalTitle := discoverStringOf(data["original_title"])
	if originalTitle == "" {
		for _, alias := range aliases {
			if doubanAscii(alias) {
				originalTitle = alias
				break
			}
		}
	}
	if originalTitle == "" {
		originalTitle = title
	}
	genres := discoverArrayOfStrings(data["genres"])
	if len(genres) > 3 {
		genres = genres[:3]
	}
	episodesRaw := data["episodes_count"]
	if !discoverTruthy(episodesRaw) {
		episodesRaw = data["webisode_count"]
	}
	episodes, episodesIsInt := doubanIntOrNil(episodesRaw)
	if !discoverTruthy(episodesRaw) {
		episodesIsInt = false
	}
	extent := ""
	var extentKey string
	var extentParams map[string]int
	if kind == "movie" {
		if durations := discoverArrayOfStrings(data["durations"]); len(durations) > 0 {
			extent = durations[0]
			if match := doubanDurationPattern.FindStringSubmatch(extent); match != nil {
				var minutes int
				if _, err := fmt.Sscanf(match[1], "%d", &minutes); err == nil {
					extentKey = "media.extent.compactMinutes"
					extentParams = map[string]int{"count": minutes}
				}
			}
		}
	} else if discoverTruthy(episodesRaw) {
		extent = fmt.Sprintf("%s 集", discoverStringOf(episodesRaw))
		if episodesIsInt && episodes > 0 {
			extentKey = "media.extent.episodes"
			extentParams = map[string]int{"count": int(episodes)}
		}
	}
	card := discoverCard{
		ID:            discoverIDString(data["id"]),
		Source:        "douban",
		Type:          kind,
		Title:         title,
		OriginalTitle: originalTitle,
		Year:          year,
		Rating:        rating,
		Genres:        genres,
		Extent:        extent,
		ExtentKey:     extentKey,
		ExtentParams:  extentParams,
		Overview:      strings.TrimSpace(discoverStringOf(data["intro"])),
		PosterURL:     cover,
	}

	var celebrityData map[string]any
	if cd, cerr := client.celebrities(ctx, doubanID); cerr == nil {
		celebrityData = cd
	}
	directorPeople := any(nil)
	if celebrityData != nil && discoverTruthy(celebrityData["directors"]) {
		directorPeople = celebrityData["directors"]
	} else {
		directorPeople = data["directors"]
	}
	directorCredits := doubanPeopleMembers(directorPeople)
	if len(directorCredits) > 3 {
		directorCredits = directorCredits[:3]
	}
	directors := make([]string, 0, len(directorCredits))
	for _, person := range directorCredits {
		directors = append(directors, person.Name)
	}
	actorPeople := any(nil)
	if celebrityData != nil && discoverTruthy(celebrityData["actors"]) {
		actorPeople = celebrityData["actors"]
	} else {
		actorPeople = data["actors"]
	}
	cast := doubanPeopleMembers(actorPeople)
	released := discoverStringOf(data["release_date"])
	if released == "" {
		if pubdates := discoverArrayOfStrings(data["pubdate"]); len(pubdates) > 0 {
			released = pubdates[0]
		}
	}
	sourceURL := discoverStringOf(data["url"])
	if sourceURL == "" {
		sourceURL = discoverStringOf(data["sharing_url"])
	}
	var sourceURLPtr *string
	if sourceURL != "" {
		x := sourceURL
		sourceURLPtr = &x
	}
	facts := discoverFacts{
		Directors:       directors,
		DirectorCredits: directorCredits,
		Cast:            cast,
		Country:         strings.Join(discoverArrayOfStrings(data["countries"]), " / "),
		Language:        strings.Join(discoverArrayOfStrings(data["languages"]), " / "),
		Released:        released,
		Aliases:         aliases,
		SourceURL:       sourceURLPtr,
	}
	return &discoverDetail{
		Card:         card,
		Facts:        facts,
		Videos:       []discoverVideo{},
		Backdrops:    []discoverImage{},
		Posters:      []discoverImage{},
		Collection:   nil,
		Related:      []discoverCard{},
		LibraryLinks: []discoverLibraryLink{},
	}, nil
}
