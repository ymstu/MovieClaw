package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type discoverTestCall struct {
	Path   string
	Query  url.Values
	Header http.Header
}

type discoverTestServer struct {
	mu      sync.Mutex
	calls   []discoverTestCall
	handler http.HandlerFunc
}

func (s *discoverTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.calls = append(s.calls, discoverTestCall{Path: r.URL.Path, Query: r.URL.Query(), Header: r.Header.Clone()})
	s.mu.Unlock()
	s.handler(w, r)
}

func (s *discoverTestServer) Calls() []discoverTestCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]discoverTestCall, len(s.calls))
	copy(out, s.calls)
	return out
}

func writeDiscoverJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func fakeMovie(id int, overrides map[string]any) map[string]any {
	item := map[string]any{
		"id":             id,
		"title":          fmt.Sprintf("电影%d", id),
		"original_title": fmt.Sprintf("Movie %d", id),
		"release_date":   "2026-01-15",
		"vote_average":   7.84,
		"genre_ids":      []any{878, 28},
		"overview":       fmt.Sprintf("简介%d", id),
		"poster_path":    fmt.Sprintf("/p%d.jpg", id),
		"backdrop_path":  fmt.Sprintf("/b%d.jpg", id),
	}
	for k, v := range overrides {
		if v == nil {
			delete(item, k)
		} else {
			item[k] = v
		}
	}
	return item
}

func fakeTV(id int, overrides map[string]any) map[string]any {
	item := map[string]any{
		"id":             id,
		"name":           fmt.Sprintf("剧集%d", id),
		"original_name":  fmt.Sprintf("Show %d", id),
		"first_air_date": "2026-01-15",
		"vote_average":   8.44,
		"genre_ids":      []any{16},
		"overview":       fmt.Sprintf("剧集简介%d", id),
		"poster_path":    fmt.Sprintf("/tv%d.jpg", id),
		"backdrop_path":  fmt.Sprintf("/tvb%d.jpg", id),
	}
	for k, v := range overrides {
		if v == nil {
			delete(item, k)
		} else {
			item[k] = v
		}
	}
	return item
}

func fakeDoubanItem(id string, overrides map[string]any) map[string]any {
	item := map[string]any{
		"id":            id,
		"title":         "豆瓣电影" + id,
		"card_subtitle": "2026 / 中国大陆 / 剧情 科幻 / 某导演 / 某演员",
		"cover":         map[string]any{"url": "https://img.example/" + id + ".jpg"},
		"rating":        map[string]any{"value": 8.26},
		"description":   "简介" + id,
	}
	for k, v := range overrides {
		if v == nil {
			delete(item, k)
		} else {
			item[k] = v
		}
	}
	return item
}

func newDiscoverFakeTMDB(t *testing.T) (*discoverTestServer, string) {
	t.Helper()
	genres := map[string]any{"genres": []any{
		map[string]any{"id": 878, "name": "科幻"},
		map[string]any{"id": 28, "name": "动作"},
		map[string]any{"id": 16, "name": "动画"},
	}}
	tvGenres := map[string]any{"genres": []any{
		map[string]any{"id": 16, "name": "动画"},
	}}
	fullMovie := func(id int, overrides map[string]any) map[string]any {
		item := fakeMovie(id, overrides)
		item["backdrop_path"] = fmt.Sprintf("/b%d.jpg", id)
		if _, ok := overrides["overview"]; !ok {
			item["overview"] = fmt.Sprintf("简介%d", id)
		}
		return item
	}
	srv := &discoverTestServer{}
	srv.handler = func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/3/")
		switch path {
		case "genre/movie/list":
			writeDiscoverJSON(w, genres)
		case "genre/tv/list":
			writeDiscoverJSON(w, tvGenres)
		case "trending/movie/week":
			results := make([]any, 0)
			for i := 0; i < 8; i++ {
				id := 300 + i
				results = append(results, fullMovie(id, nil))
			}
			results = append(results, fullMovie(500, map[string]any{"backdrop_path": nil}))
			results = append(results, fullMovie(501, map[string]any{"overview": ""}))
			writeDiscoverJSON(w, map[string]any{"results": results})
		case "trending/tv/week":
			writeDiscoverJSON(w, map[string]any{"results": []any{fakeTV(200, nil)}})
		case "movie/popular":
			writeDiscoverJSON(w, map[string]any{
				"page": 2, "total_pages": 3, "total_results": 41,
				"results": []any{
					fakeMovie(300, nil), fakeMovie(301, nil), fakeMovie(302, nil),
					fakeMovie(999, nil), fakeMovie(42, nil),
				},
			})
		case "tv/popular":
			writeDiscoverJSON(w, map[string]any{
				"page": 1, "total_pages": 2, "total_results": 11,
				"results": []any{fakeTV(200, nil), fakeTV(201, nil)},
			})
		case "movie/now_playing", "movie/upcoming", "movie/top_rated", "tv/airing_today", "tv/on_the_air", "tv/top_rated":
			writeDiscoverJSON(w, map[string]any{
				"page": 1, "total_pages": 1, "total_results": 1,
				"results": []any{fakeMovie(300, nil)},
			})
		case "discover/movie":
			page := 1
			if raw := r.URL.Query().Get("page"); raw != "" {
				if _, err := fmt.Sscanf(raw, "%d", &page); err != nil || page < 1 {
					page = 1
				}
			}
			writeDiscoverJSON(w, map[string]any{
				"page": page, "total_pages": 4, "total_results": 66,
				"results": []any{fakeMovie(300, nil), fakeMovie(301, nil)},
			})
		case "discover/tv":
			writeDiscoverJSON(w, map[string]any{
				"page": 1, "total_pages": 2, "total_results": 12,
				"results": []any{fakeTV(200, nil)},
			})
		case "movie/300/images":
			writeDiscoverJSON(w, map[string]any{
				"logos": []any{
					map[string]any{"file_path": "/logo-en.png", "iso_639_1": "en"},
					map[string]any{"file_path": "/logo-zh.png", "iso_639_1": "zh"},
				},
			})
		case "movie/300":
			writeDiscoverJSON(w, map[string]any{
				"id": 300, "title": "The Matrix", "original_title": "The Matrix",
				"release_date": "1999-03-30", "vote_average": 8.76,
				"genres":                []any{map[string]any{"id": 878, "name": "科幻"}},
				"poster_path":           "/p300.jpg",
				"backdrop_path":         "/b300.jpg",
				"overview":              "简介300",
				"runtime":               136,
				"production_countries":  []any{map[string]any{"iso_3166_1": "US"}},
				"original_language":     "en",
				"belongs_to_collection": map[string]any{"id": 7, "name": "矩阵系列"},
				"credits": map[string]any{
					"crew": []any{
						map[string]any{"job": "Director", "name": "莉莉·沃卓斯基", "profile_path": "/director.jpg", "id": 9340},
						map[string]any{"job": "Writer", "name": "不是导演", "id": 1},
					},
					"cast": []any{
						map[string]any{"name": "演员0", "character": "角色0", "profile_path": "/p0.jpg"},
						map[string]any{"name": "无头像演员", "character": "路人"},
					},
				},
				"recommendations": map[string]any{"results": []any{fakeMovie(301, nil)}},
				"images": map[string]any{
					"backdrops": []any{map[string]any{"file_path": "/bd0.jpg", "width": 3840, "height": 2160}},
					"posters": []any{
						map[string]any{"file_path": "/p-en.jpg", "width": 2000, "height": 3000, "iso_639_1": "en"},
						map[string]any{"file_path": "/p-zh.jpg", "width": 2000, "height": 3000, "iso_639_1": "zh"},
						map[string]any{"file_path": "/p-null.jpg", "width": 2000, "height": 3000, "iso_639_1": nil},
					},
				},
				"videos": map[string]any{"results": []any{
					map[string]any{"key": "f1", "name": "Featurette", "site": "YouTube", "type": "Featurette", "official": true, "published_at": "2026-01-01"},
					map[string]any{"key": "t-old", "name": "Trailer 1", "site": "YouTube", "type": "Trailer", "official": true, "published_at": "2025-11-01"},
					map[string]any{"key": "t-new", "name": "Trailer 2", "site": "YouTube", "type": "Trailer", "official": true, "published_at": "2025-12-20"},
					map[string]any{"key": "t-fan", "name": "粉丝自制", "site": "YouTube", "type": "Trailer", "official": false, "published_at": "2026-02-01"},
					map[string]any{"key": "teaser", "name": "", "site": "YouTube", "type": "Teaser", "official": true, "published_at": "2025-08-01"},
					map[string]any{"key": "vimeo", "name": "Vimeo 版", "site": "Vimeo", "type": "Trailer", "official": true, "published_at": "2026-03-01"},
					map[string]any{"key": "recap", "name": "前情提要", "site": "YouTube", "type": "Recap", "official": true, "published_at": "2026-03-01"},
				}},
				"translations": map[string]any{"translations": []any{
					map[string]any{"iso_639_1": "zh", "iso_3166_1": "CN", "data": map[string]any{"title": "黑客帝国"}},
					map[string]any{"iso_639_1": "en", "iso_3166_1": "US", "data": map[string]any{"title": "The Matrix"}},
				}},
			})
		case "collection/7":
			writeDiscoverJSON(w, map[string]any{
				"id": 7, "name": "黑客帝国系列",
				"parts": []any{
					fakeMovie(302, map[string]any{"release_date": "2003-11-05"}),
					fakeMovie(300, map[string]any{"release_date": "1999-03-30"}),
					fakeMovie(301, map[string]any{"release_date": "2003-05-15"}),
				},
			})
		case "tv/200":
			writeDiscoverJSON(w, map[string]any{
				"id": 200, "name": "测试剧集", "original_name": "Test Show",
				"first_air_date": "2024-01-01", "vote_average": 8.4,
				"genres":      []any{map[string]any{"id": 16, "name": "动画"}},
				"poster_path": "/tv200.jpg", "backdrop_path": "/tvb200.jpg", "overview": "剧集简介",
				"number_of_seasons": 2,
				"origin_country":    []any{"CN"},
				"original_language": "en",
				"networks":          []any{map[string]any{"name": "HBO"}},
				"created_by":        []any{map[string]any{"id": 99, "name": "主创", "profile_path": "/creator.jpg"}},
				"credits":           map[string]any{"cast": []any{}},
				"aggregate_credits": map[string]any{"cast": []any{
					map[string]any{"id": 501, "name": "剧集主演", "profile_path": "/tv0.jpg", "roles": []any{map[string]any{"character": "主角", "episode_count": 16}}},
					map[string]any{"id": 502, "name": "客串演员", "roles": []any{map[string]any{"character": "过客", "episode_count": 1}}},
				}},
				"recommendations": map[string]any{"results": []any{}},
				"images":          map[string]any{"backdrops": []any{}, "posters": []any{}},
				"videos":          map[string]any{"results": []any{}},
				"translations":    map[string]any{"translations": []any{}},
			})
		case "person/9340":
			writeDiscoverJSON(w, map[string]any{
				"id": 9340, "name": "示例影人", "profile_path": "/person.jpg",
				"combined_credits": map[string]any{
					"cast": []any{
						fakeMovie(300, map[string]any{"release_date": "1999-03-30", "media_type": "movie"}),
						fakeTV(200, map[string]any{"first_air_date": "2024-04-01", "media_type": "tv"}),
						fakeMovie(100, map[string]any{"release_date": "2020-01-01", "media_type": "movie"}),
						fakeMovie(300, map[string]any{"release_date": "1990-01-01", "title": "旧重复条目", "media_type": "movie"}),
					},
					"crew": []any{},
				},
			})
		case "movie/404":
			w.WriteHeader(http.StatusNotFound)
			writeDiscoverJSON(w, map[string]any{"status_message": "not found"})
		case "movie/500":
			w.WriteHeader(http.StatusInternalServerError)
			writeDiscoverJSON(w, map[string]any{"status_message": "boom"})
		case "movie/401":
			w.WriteHeader(http.StatusUnauthorized)
			writeDiscoverJSON(w, map[string]any{"status_message": "unauthorized"})
		default:
			http.NotFound(w, r)
		}
	}
	server := httptest.NewServer(srv)
	t.Cleanup(server.Close)
	return srv, server.URL
}

func newDiscoverFakeDouban(t *testing.T) (*discoverTestServer, string) {
	t.Helper()
	srv := &discoverTestServer{}
	srv.handler = func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch path {
		case "/subject_collection/movie_real_time_hotest/items":
			writeDiscoverJSON(w, map[string]any{"subject_collection_items": []any{
				fakeDoubanItem("db-42", map[string]any{"title": "豆瓣电影", "original_title": "Douban Movie"}),
				fakeDoubanItem("1", nil),
				fakeDoubanItem("2", nil),
				fakeDoubanItem("3", nil),
				fakeDoubanItem("9", map[string]any{"type": "tv"}),
				fakeDoubanItem("8", map[string]any{"cover": map[string]any{}}),
			}})
		case "/subject_collection/movie_classic/items":
			writeDiscoverJSON(w, map[string]any{"subject_collection_items": []any{
				fakeDoubanItem("1", nil), fakeDoubanItem("2", nil),
			}})
		case "/subject_collection/movie_soon/items":
			w.WriteHeader(http.StatusInternalServerError)
			writeDiscoverJSON(w, map[string]any{"error": "boom"})
		case "/subject_collection/movie_top250/items":
			start := r.URL.Query().Get("start")
			switch start {
			case "0":
				writeDiscoverJSON(w, map[string]any{"subject_collection_items": []any{
					fakeDoubanItem("101", nil), fakeDoubanItem("102", nil), fakeDoubanItem("103", nil),
				}})
			case "3":
				writeDiscoverJSON(w, map[string]any{"subject_collection_items": []any{
					fakeDoubanItem("103", nil), fakeDoubanItem("104", nil),
				}})
			default:
				writeDiscoverJSON(w, map[string]any{"subject_collection_items": []any{}})
			}
		case "/movie/2133422":
			writeDiscoverJSON(w, map[string]any{
				"id": "2133422", "type": "movie", "title": "乘客", "original_title": "Passengers",
				"year": "2008", "rating": map[string]any{"value": 6.8},
				"cover_url": "https://img3.doubanio.com/passengers.jpg",
				"intro":     "一段旅程。",
				"genres":    []any{"剧情", "爱情"},
				"countries": []any{"美国"},
				"languages": []any{"英语"},
				"durations": []any{"125分钟"},
				"pubdate":   []any{"2008-10-10(美国)"},
				"aka":       []any{"Passengers", "乘客"},
				"directors": []any{map[string]any{"name": "罗德里戈·加西亚"}},
				"actors":    []any{map[string]any{"name": "安妮·海瑟薇"}, map[string]any{"name": "帕特里克·威尔森"}},
				"url":       "https://m.douban.com/movie/subject/2133422/",
			})
		case "/movie/2133422/celebrities":
			writeDiscoverJSON(w, map[string]any{
				"directors": []any{
					map[string]any{"name": "罗德里戈·加西亚", "character": "导演", "avatar": map[string]any{"large": "https://img.douban.test/d.jpg"}},
				},
				"actors": []any{
					map[string]any{"name": "安妮·海瑟薇", "character": "演员", "avatar": map[string]any{"large": "https://img.douban.test/a1.jpg"}},
					map[string]any{"name": "帕特里克·威尔森", "category": "演员", "character": "演员 Actor", "avatar": map[string]any{"large": "https://img.douban.test/a2.jpg"}},
					map[string]any{"name": "克里·杜瓦尔", "category": "演员", "character": "演员 Actress", "avatar": map[string]any{"large": "https://img.douban.test/a3.jpg"}},
					map[string]any{"name": "大卫·摩斯", "category": "演员", "character": "饰 阿金 Arkin", "avatar": map[string]any{"large": "https://img.douban.test/a4.jpg"}},
				},
			})
		case "/movie/2133423":
			writeDiscoverJSON(w, map[string]any{
				"id": "2133423", "type": "movie", "title": "流浪地球", "year": "2019",
				"rating": map[string]any{"value": 7.9}, "cover_url": "https://img3.doubanio.com/b.jpg",
				"directors": []any{map[string]any{"name": "郭帆"}},
				"actors":    []any{map[string]any{"name": "吴京"}, map[string]any{"name": "屈楚萧"}},
			})
		case "/movie/2133423/celebrities":
			w.WriteHeader(http.StatusInternalServerError)
			writeDiscoverJSON(w, map[string]any{"error": "boom"})
		case "/movie/999999":
			writeDiscoverJSON(w, map[string]any{"id": "999999", "title": "残缺条目"})
		default:
			http.NotFound(w, r)
		}
	}
	server := httptest.NewServer(srv)
	t.Cleanup(server.Close)
	return srv, server.URL
}

func setupFakeTMDBEnv(t *testing.T, serverURL string) {
	t.Helper()
	t.Setenv("TMDB_API_KEY", "test-key")
	t.Setenv("TMDB_API_BASE_URL", serverURL)
	t.Setenv("TMDB_IMAGE_BASE_URL", serverURL)
	t.Setenv("TMDB_REGION", "")
	t.Setenv("SCHEDULER_TIMEZONE", "")
}

func setupFakeDoubanEnv(t *testing.T, serverURL string) {
	t.Helper()
	t.Setenv("DOUBAN_API_BASE_URL", serverURL)
}

func insertDiscoverLibrary(t *testing.T, app *App, name, kind string, sortOrder int, accessMode string) int64 {
	t.Helper()
	now := testDBNow()
	res, err := app.DB.SQL.Exec(`INSERT INTO library (created_at, updated_at, name, kind, root_paths, is_default, exclude_from_home, access_mode, admin_visible, sort_order)
VALUES (?, ?, ?, ?, '[]', 0, 0, ?, 1, ?)`, now, now, name, kind, accessMode, sortOrder)
	if err != nil {
		t.Fatalf("insert library: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func insertDiscoverMediaItem(t *testing.T, app *App, kind string, tmdbID *int64, doubanID, title string) int64 {
	t.Helper()
	now := testDBNow()
	var tmdb any
	if tmdbID != nil {
		tmdb = *tmdbID
	}
	var douban any
	source := "tmdb"
	if doubanID != "" {
		douban = doubanID
		source = "douban"
	}
	res, err := app.DB.SQL.Exec(`INSERT INTO media_item (created_at, updated_at, kind, tmdb_id, douban_id, title, original_title, year, aliases, status, source, external_id)
VALUES (?, ?, ?, ?, ?, ?, ?, 2024, '[]', 'Released', ?, ?)`, now, now, kind, tmdb, douban, title, title, source, fmt.Sprintf("discover-%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatalf("insert media_item: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func int64Pointer(v int64) *int64 { return &v }

func jsonBodyMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v (%s)", err, rec.Body.String())
	}
	return body
}

func TestDiscoverRegionLifecycleAndPermissions(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	t.Setenv("TMDB_REGION", "")

	rec := doRequest(t, app, http.MethodGet, "/api/v1/discover/region", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous region status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/region", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("region status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["region"] != "CN" || data["can_edit"] != true {
		t.Fatalf("default region=%v", data)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/region", "", nil, member...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["can_edit"] != false {
		t.Fatalf("member region status=%d body=%s", rec.Code, rec.Body.String())
	}

	if rec := doRequest(t, app, http.MethodPut, "/api/v1/discover/region", `{"region":"US"}`, nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member PUT region status=%d body=%s", rec.Code, rec.Body.String())
	}

	for _, body := range []string{`{}`, `{"region":""}`, `{"region":"china"}`, `{"region":"1A"}`, `{"region":" us "}`} {
		rec := doRequest(t, app, http.MethodPut, "/api/v1/discover/region", body, nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("PUT region %s status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/discover/region", `{"region":"1A"}`, nil, admin...)
	body := jsonBodyMap(t, rec)
	details := body["details"].([]any)
	firstDetail := details[0].(map[string]any)
	if !strings.Contains(firstDetail["message"].(string), "1A") {
		t.Fatalf("country validation detail=%v", firstDetail)
	}

	rec = doRequest(t, app, http.MethodPut, "/api/v1/discover/region", `{"region":"us"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT region us status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["region"] != "US" || data["can_edit"] != true {
		t.Fatalf("saved region=%v", data)
	}
	if got := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/discover/region", "", nil, admin...))["region"]; got != "US" {
		t.Fatalf("region after save=%v", got)
	}
	var raw string
	if err := app.DB.SQL.QueryRow(`SELECT value_json FROM app_setting WHERE namespace = 'discover.preferences'`).Scan(&raw); err != nil {
		t.Fatalf("load discover prefs: %v", err)
	}
	if !strings.Contains(raw, `"US"`) {
		t.Fatalf("stored discover prefs=%s", raw)
	}
	if rec := doRequest(t, app, http.MethodPut, "/api/v1/discover/region", `{"region":"bad"}`, nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid PUT polluted status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, doRequest(t, app, http.MethodGet, "/api/v1/discover/region", "", nil, admin...))["region"]; got != "US" {
		t.Fatalf("invalid PUT changed region=%v", got)
	}

	t.Setenv("TMDB_REGION", "JP")
	app2 := newAcceptanceTestApp(t)
	admin2 := adminCookies(t, app2)
	if got := dataMap(t, doRequest(t, app2, http.MethodGet, "/api/v1/discover/region", "", nil, admin2...))["region"]; got != "JP" {
		t.Fatalf("env fallback region=%v", got)
	}
}

func TestDiscoverCollectionsListAndRefValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	t.Setenv("TMDB_API_KEY", "")

	rec := doRequest(t, app, http.MethodGet, "/api/v1/discover/collections?media_type=movie&provider=tmdb", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("collections status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["provider"] != "tmdb" || data["media_type"] != "movie" {
		t.Fatalf("collections envelope=%v", data)
	}
	collections := data["collections"].([]any)
	if len(collections) != 20 {
		t.Fatalf("tmdb movie collections len=%d", len(collections))
	}
	first := collections[0].(map[string]any)
	if first["collection_ref"] != "tmdb:movie:featured-weekly" || first["name"] != "本周精选" || first["description"] == "" ||
		first["default_limit"] != 6.0 || first["supports_full_listing"] != false || first["is_ranked"] != false {
		t.Fatalf("featured descriptor=%v", first)
	}
	second := collections[1].(map[string]any)
	if second["collection_ref"] != "tmdb:movie:trending-day" || second["is_ranked"] != true || second["default_limit"] != 20.0 || second["supports_full_listing"] != true {
		t.Fatalf("trending descriptor=%v", second)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections?media_type=movie&provider=douban", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("douban collections status=%d body=%s", rec.Code, rec.Body.String())
	}
	collections = dataMap(t, rec)["collections"].([]any)
	if len(collections) != 12 {
		t.Fatalf("douban movie collections len=%d", len(collections))
	}
	first = collections[0].(map[string]any)
	if first["collection_ref"] != "douban:movie:movie_real_time_hotest" || first["default_limit"] != 30.0 || first["supports_full_listing"] != false || first["is_ranked"] != true {
		t.Fatalf("douban first descriptor=%v", first)
	}
	foundTop250 := false
	for _, raw := range collections {
		c := raw.(map[string]any)
		if c["collection_ref"] == "douban:movie:movie_top250" {
			foundTop250 = true
			if c["supports_full_listing"] != true || c["default_limit"] != 30.0 {
				t.Fatalf("top250 descriptor=%v", c)
			}
		}
	}
	if !foundTop250 {
		t.Fatalf("missing douban top250 descriptor")
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections?media_type=tv&provider=tmdb", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("tmdb tv collections status=%d body=%s", rec.Code, rec.Body.String())
	}
	collections = dataMap(t, rec)["collections"].([]any)
	if len(collections) != 20 || collections[1].(map[string]any)["collection_ref"] != "tmdb:tv:trending-day" {
		t.Fatalf("tmdb tv collections=%v", collections[:2])
	}

	for _, target := range []string{
		"/api/v1/discover/collections",
		"/api/v1/discover/collections?media_type=book&provider=tmdb",
		"/api/v1/discover/collections?media_type=movie",
		"/api/v1/discover/collections?media_type=movie&provider=all",
	} {
		rec := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/discover/collections", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous collections status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/not-a-ref/titles", "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid collection ref status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, _ := errorFields(t, rec)
	if code != "BAD_REQUEST" || !strings.Contains(msg, "list-collections") {
		t.Fatalf("invalid collection ref code=%s msg=%s", code, msg)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/not-a-ref/titles?limit=0", "", nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("query validation should precede ref parse: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/tmdb:movie:does-not-exist/titles", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown collection status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, _ = errorFields(t, rec)
	if code != "RESOURCE_NOT_FOUND" || !strings.Contains(msg, "片单") {
		t.Fatalf("unknown collection code=%s msg=%s", code, msg)
	}
}

func TestDiscoverTMDBCollectionsFiltersAndTitles(t *testing.T) {
	fake, fakeURL := newDiscoverFakeTMDB(t)
	setupFakeTMDBEnv(t, fakeURL)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	// Featured hero: filters entries without backdrop/overview and caps at 6.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/tmdb:movie:featured-weekly/titles", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("featured status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["returned_count"] != 6.0 || data["total_results"] != 6.0 || data["truncated"] != false || data["page"] != 1.0 || data["total_pages"] != 1.0 || data["has_more"] != false {
		t.Fatalf("featured page=%v", data)
	}
	titles := data["titles"].([]any)
	if len(titles) != 6 {
		t.Fatalf("featured titles len=%d", len(titles))
	}
	firstTitle := titles[0].(map[string]any)
	if firstTitle["title_ref"] != "tmdb:movie:300" || firstTitle["provider"] != "tmdb" || firstTitle["external_id"] != "300" || firstTitle["media_type"] != "movie" {
		t.Fatalf("featured first title=%v", firstTitle)
	}
	if firstTitle["library_status"].(map[string]any)["media_item_id"] != 1.0 {
		t.Fatalf("featured first library status=%v", firstTitle["library_status"])
	}
	if _, exists := firstTitle["library_links"]; exists {
		t.Fatalf("collection title leaked library_links: %v", firstTitle)
	}

	// Native TMDB pagination with limit truncation.
	// The frontend percent-encodes collection refs (tmdb%3Amovie%3A...).
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/tmdb%3Amovie%3Afeatured-weekly/titles", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("encoded featured status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec)["returned_count"]; got != 6.0 {
		t.Fatalf("encoded featured returned_count=%v", got)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/tmdb:movie:popular/titles?limit=2&page=2", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("popular status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["returned_count"] != 2.0 || data["truncated"] != true || data["page"] != 2.0 || data["total_pages"] != 3.0 || data["total_results"] != 41.0 || data["has_more"] != true {
		t.Fatalf("popular page=%v", data)
	}
	titles = data["titles"].([]any)
	if len(titles) != 2 || titles[0].(map[string]any)["title_ref"] != "tmdb:movie:300" || titles[1].(map[string]any)["title_ref"] != "tmdb:movie:301" {
		t.Fatalf("popular titles=%v", titles)
	}
	if titles[0].(map[string]any)["library_status"].(map[string]any)["media_item_id"] != 1.0 {
		t.Fatalf("popular 300 status=%v", titles[0])
	}
	if titles[1].(map[string]any)["library_status"] != nil {
		t.Fatalf("popular 301 should be absent from library: %v", titles[1])
	}
	collection := data["collection"].(map[string]any)
	if collection["collection_ref"] != "tmdb:movie:popular" || collection["name"] != "热门电影" {
		t.Fatalf("popular descriptor=%v", collection)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/tmdb:tv:popular/titles", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("tv popular status=%d body=%s", rec.Code, rec.Body.String())
	}
	titles = dataMap(t, rec)["titles"].([]any)
	if len(titles) != 2 || titles[0].(map[string]any)["title_ref"] != "tmdb:tv:200" || titles[1].(map[string]any)["title_ref"] != "tmdb:tv:201" {
		t.Fatalf("tv popular titles=%v", titles)
	}
	if titles[0].(map[string]any)["library_status"].(map[string]any)["media_item_id"] != 2.0 || titles[1].(map[string]any)["library_status"] != nil {
		t.Fatalf("tv popular statuses=%v", titles)
	}

	// Unknown whitelisted ID fails before any upstream request.
	before := len(fake.Calls())
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/tmdb:movie:does-not-exist/titles", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown tmdb collection status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := len(fake.Calls()); got != before {
		t.Fatalf("unknown collection hit upstream: %d -> %d", before, got)
	}

	// Row specs use dynamic parameters and the configured timezone/region.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/tmdb:tv:airing-today/titles", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("airing-today status=%d body=%s", rec.Code, rec.Body.String())
	}
	call := fake.Calls()[len(fake.Calls())-1]
	if call.Path != "/3/tv/airing_today" || call.Query.Get("timezone") != "Asia/Shanghai" {
		t.Fatalf("airing-today call=%+v", call)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/tmdb:movie:short-runtime/titles", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("short-runtime status=%d body=%s", rec.Code, rec.Body.String())
	}
	call = fake.Calls()[len(fake.Calls())-1]
	if call.Path != "/3/discover/movie" || call.Query.Get("with_runtime.lte") != "90" || call.Query.Get("vote_count.gte") != "100" || call.Query.Get("sort_by") != "popularity.desc" {
		t.Fatalf("short-runtime call=%+v", call)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/tmdb:movie:now-playing/titles", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("now-playing status=%d body=%s", rec.Code, rec.Body.String())
	}
	call = fake.Calls()[len(fake.Calls())-1]
	if call.Path != "/3/movie/now_playing" || call.Query.Get("region") != "CN" {
		t.Fatalf("now-playing call=%+v", call)
	}

	// Filter options and combined filtered discovery.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/filters?media_type=movie", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("filters status=%d body=%s", rec.Code, rec.Body.String())
	}
	genres := dataMap(t, rec)["genres"].([]any)
	if len(genres) != 3 || genres[0].(map[string]any)["id"] != 878.0 || genres[0].(map[string]any)["name"] != "科幻" {
		t.Fatalf("filter genres=%v", genres)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/titles?media_type=movie&genre_ids=878&genre_ids=28&origin_country=jp&year=2025&rating_gte=7&runtime_lte=90&sort=rating&page=3", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered titles status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["media_type"] != "movie" || data["page"] != 3.0 || data["total_pages"] != 4.0 || data["total_results"] != 66.0 || data["has_more"] != true {
		t.Fatalf("filtered page=%v", data)
	}
	titles = data["titles"].([]any)
	if len(titles) != 2 || titles[0].(map[string]any)["title_ref"] != "tmdb:movie:300" || titles[0].(map[string]any)["library_status"] == nil || titles[1].(map[string]any)["library_status"] != nil {
		t.Fatalf("filtered titles=%v", titles)
	}
	call = fake.Calls()[len(fake.Calls())-1]
	if call.Path != "/3/discover/movie" {
		t.Fatalf("filtered call path=%s", call.Path)
	}
	wantQuery := map[string]string{
		"language": "zh-CN", "include_adult": "false", "sort_by": "vote_average.desc", "page": "3",
		"include_video": "false", "region": "CN", "with_genres": "878|28", "with_origin_country": "JP",
		"primary_release_year": "2025", "vote_average.gte": "7.0", "with_runtime.lte": "90", "vote_count.gte": "50",
	}
	for k, want := range wantQuery {
		if got := call.Query.Get(k); got != want {
			t.Fatalf("filtered query %s=%q want %q (all=%v)", k, got, want, call.Query)
		}
	}

	before = len(fake.Calls())
	for _, target := range []string{
		"/api/v1/discover/filters",
		"/api/v1/discover/filters?media_type=book",
		"/api/v1/discover/titles?media_type=book",
		"/api/v1/discover/titles?media_type=movie&origin_country=JPN",
		"/api/v1/discover/titles?media_type=movie&origin_country=1A",
		"/api/v1/discover/titles?media_type=movie&year=1800",
		"/api/v1/discover/titles?media_type=movie&year=2101",
		"/api/v1/discover/titles?media_type=movie&rating_gte=11",
		"/api/v1/discover/titles?media_type=movie&runtime_lte=0",
		"/api/v1/discover/titles?media_type=movie&sort=bad",
		"/api/v1/discover/titles?media_type=movie&page=501",
		"/api/v1/discover/titles?media_type=movie&genre_ids=abc",
	} {
		rec := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}
	if got := len(fake.Calls()); got != before {
		t.Fatalf("validation errors hit upstream: %d -> %d", before, got)
	}
}

func TestDiscoverTMDBDetailPersonAndInventory(t *testing.T) {
	fake, fakeURL := newDiscoverFakeTMDB(t)
	setupFakeTMDBEnv(t, fakeURL)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	// Multi-library + missing file + ambiguous anchor + restricted library + douban anchor.
	lib3 := insertDiscoverLibrary(t, app, "次要电影库", "movie", 2, "everyone")
	insertLibraryFile(t, app, lib3, int64Pointer(1), "/media/secondary/movie.mkv", 1024, "mkv", nil)
	missingID := insertLibraryFile(t, app, 1, int64Pointer(1), "/media/acceptance/movies/missing.mkv", 1024, "mkv", nil)
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET state = 'missing' WHERE id = ?`, missingID); err != nil {
		t.Fatal(err)
	}
	m7 := insertDiscoverMediaItem(t, app, "movie", int64Pointer(301), "", "Recommendation")
	insertLibraryFile(t, app, 1, int64Pointer(m7), "/media/acceptance/movies/rec.mkv", 1024, "mkv", nil)
	lib4 := insertDiscoverLibrary(t, app, "限制电影库", "movie", 3, "restricted")
	m9 := insertDiscoverMediaItem(t, app, "movie", int64Pointer(302), "", "Restricted Movie")
	insertLibraryFile(t, app, lib4, int64Pointer(m9), "/media/restricted/r.mkv", 1024, "mkv", nil)
	a999 := insertDiscoverMediaItem(t, app, "movie", int64Pointer(999), "", "Ambiguous A")
	b999 := insertDiscoverMediaItem(t, app, "movie", int64Pointer(999), "", "Ambiguous B")
	insertLibraryFile(t, app, 1, int64Pointer(a999), "/media/acceptance/movies/a999.mkv", 1024, "mkv", nil)
	insertLibraryFile(t, app, 1, int64Pointer(b999), "/media/acceptance/movies/b999.mkv", 1024, "mkv", nil)
	db42 := insertDiscoverMediaItem(t, app, "movie", nil, "db-42", "豆瓣电影")
	insertLibraryFile(t, app, 1, int64Pointer(db42), "/media/acceptance/movies/db42.mkv", 1024, "mkv", nil)

	statusOf := func(title map[string]any) map[string]any {
		raw, _ := title["library_status"].(map[string]any)
		return raw
	}
	checkStatus := func(label string, title map[string]any, mediaItemID, libraries, files float64) {
		t.Helper()
		status := statusOf(title)
		if status == nil {
			t.Fatalf("%s missing library_status: %v", label, title)
		}
		if status["media_item_id"] != mediaItemID || status["library_count"] != libraries || status["file_count"] != files {
			t.Fatalf("%s library_status=%v want item=%v libs=%v files=%v", label, status, mediaItemID, libraries, files)
		}
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/tmdb:movie:popular/titles", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin popular status=%d body=%s", rec.Code, rec.Body.String())
	}
	titles := dataMap(t, rec)["titles"].([]any)
	byRef := map[string]map[string]any{}
	for _, raw := range titles {
		title := raw.(map[string]any)
		byRef[title["title_ref"].(string)] = title
	}
	checkStatus("admin 300", byRef["tmdb:movie:300"], 1, 2, 2)
	checkStatus("admin 301", byRef["tmdb:movie:301"], float64(m7), 1, 1)
	checkStatus("admin 302", byRef["tmdb:movie:302"], float64(m9), 1, 1)
	if statusOf(byRef["tmdb:movie:999"]) != nil || statusOf(byRef["tmdb:movie:42"]) != nil {
		t.Fatalf("ambiguous/missing anchors should be nil: 999=%v 42=%v", byRef["tmdb:movie:999"], byRef["tmdb:movie:42"])
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/tmdb:movie:popular/titles", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("member popular status=%d body=%s", rec.Code, rec.Body.String())
	}
	byRef = map[string]map[string]any{}
	for _, raw := range dataMap(t, rec)["titles"].([]any) {
		title := raw.(map[string]any)
		byRef[title["title_ref"].(string)] = title
	}
	checkStatus("member 300", byRef["tmdb:movie:300"], 1, 2, 2)
	checkStatus("member 301", byRef["tmdb:movie:301"], float64(m7), 1, 1)
	if statusOf(byRef["tmdb:movie:302"]) != nil {
		t.Fatalf("member must not see restricted library: %v", byRef["tmdb:movie:302"])
	}

	// Movie detail: metadata, videos, images, collection, recommendations and links.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/titles/tmdb%3Amovie%3A300", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("movie detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	detail := dataMap(t, rec)
	title := detail["title"].(map[string]any)
	if title["title_ref"] != "tmdb:movie:300" || title["provider"] != "tmdb" || title["external_id"] != "300" ||
		title["media_type"] != "movie" || title["title"] != "The Matrix" || title["original_title"] != "The Matrix" ||
		title["release_year"] != 1999.0 || title["provider_rating"] != 8.8 || title["extent_label"] != "136 分钟" ||
		title["overview"] != "简介300" || title["poster_url"] != fakeURL+"/t/p/w500/p300.jpg" ||
		title["backdrop_url"] != fakeURL+"/t/p/w1280/b300.jpg" {
		t.Fatalf("movie detail title=%v", title)
	}
	if genres := title["genres"].([]any); len(genres) != 1 || genres[0] != "科幻" {
		t.Fatalf("movie detail genres=%v", genres)
	}
	checkStatus("detail 300", title, 1, 2, 2)

	metadata := detail["metadata"].(map[string]any)
	if metadata["country"] != "美国" || metadata["language"] != "英语" || metadata["released"] != "1999-03-30" ||
		metadata["english_title"] != "The Matrix" || metadata["chinese_title"] != "黑客帝国" || metadata["network"] != nil {
		t.Fatalf("movie metadata=%v", metadata)
	}
	directors := metadata["directors"].([]any)
	if len(directors) != 1 || directors[0] != "莉莉·沃卓斯基" {
		t.Fatalf("directors=%v", directors)
	}
	directorCredits := metadata["director_credits"].([]any)
	if len(directorCredits) != 1 {
		t.Fatalf("director_credits=%v", directorCredits)
	}
	director := directorCredits[0].(map[string]any)
	if director["name"] != "莉莉·沃卓斯基" || director["role"] != nil || director["avatar_url"] != fakeURL+"/t/p/w185/director.jpg" || director["tmdb_person_id"] != 9340.0 {
		t.Fatalf("director credit=%v", director)
	}
	cast := metadata["cast"].([]any)
	if len(cast) != 2 {
		t.Fatalf("cast=%v", cast)
	}
	cast0 := cast[0].(map[string]any)
	cast1 := cast[1].(map[string]any)
	if cast0["name"] != "演员0" || cast0["role"] != "角色0" || cast0["avatar_url"] != fakeURL+"/t/p/w185/p0.jpg" ||
		cast1["name"] != "无头像演员" || cast1["role"] != "路人" || cast1["avatar_url"] != nil {
		t.Fatalf("cast values=%v", cast)
	}
	if aliases := metadata["aliases"].([]any); len(aliases) != 0 {
		t.Fatalf("aliases=%v", aliases)
	}
	if metadata["source_url"] != nil {
		t.Fatalf("source_url=%v", metadata["source_url"])
	}

	videos := detail["videos"].([]any)
	wantVideoKeys := []string{"t-new", "t-old", "t-fan", "teaser", "f1"}
	if len(videos) != len(wantVideoKeys) {
		t.Fatalf("videos=%v", videos)
	}
	for i, want := range wantVideoKeys {
		if got := videos[i].(map[string]any)["key"]; got != want {
			t.Fatalf("video[%d] key=%v want %s", i, got, want)
		}
	}
	v0 := videos[0].(map[string]any)
	if v0["kind"] != "预告片" || v0["name"] != "Trailer 2" || v0["embed_url"] != "https://www.youtube-nocookie.com/embed/t-new" ||
		v0["watch_url"] != "https://www.youtube.com/watch?v=t-new" || v0["thumbnail_url"] != "https://i.ytimg.com/vi/t-new/hqdefault.jpg" {
		t.Fatalf("video0=%v", v0)
	}
	teaser := videos[3].(map[string]any)
	if teaser["kind"] != "先导预告" || teaser["name"] != "先导预告" {
		t.Fatalf("teaser localized=%v", teaser)
	}

	if detail["backdrop_original_url"] != fakeURL+"/t/p/original/b300.jpg" {
		t.Fatalf("backdrop_original_url=%v", detail["backdrop_original_url"])
	}
	if detail["logo_url"] != nil {
		t.Fatalf("detail should not carry separate logo_url: %v", detail["logo_url"])
	}
	wantMovieLogoURL := *discoverTitleLogoURL("tmdb", "movie", "300")
	if title["logo_url"] != wantMovieLogoURL {
		t.Fatalf("title logo_url=%v want %s", title["logo_url"], wantMovieLogoURL)
	}
	resolvedLogo, logoErr := app.resolveDiscoverTitleLogo(context.Background(), "zh-Hans", "movie", "300")
	if logoErr != nil || resolvedLogo != fakeURL+"/t/p/w500/logo-zh.png" {
		t.Fatalf("resolved logo=%q err=%v", resolvedLogo, logoErr)
	}
	backdrops := detail["backdrops"].([]any)
	if len(backdrops) != 1 {
		t.Fatalf("backdrops=%v", backdrops)
	}
	backdrop := backdrops[0].(map[string]any)
	if backdrop["preview_url"] != fakeURL+"/t/p/w780/bd0.jpg" || backdrop["full_url"] != fakeURL+"/t/p/original/bd0.jpg" ||
		backdrop["width"] != 3840.0 || backdrop["height"] != 2160.0 {
		t.Fatalf("backdrop=%v", backdrop)
	}
	posters := detail["posters"].([]any)
	if len(posters) != 3 {
		t.Fatalf("posters=%v", posters)
	}
	wantPosters := []string{"/p-zh.jpg", "/p-en.jpg", "/p-null.jpg"}
	for i, suffix := range wantPosters {
		p := posters[i].(map[string]any)
		if p["preview_url"] != fakeURL+"/t/p/w342"+suffix || p["full_url"] != fakeURL+"/t/p/original"+suffix {
			t.Fatalf("poster[%d]=%v want suffix %s", i, p, suffix)
		}
	}

	collection := detail["collection"].(map[string]any)
	if collection["id"] != "7" || collection["name"] != "黑客帝国系列" {
		t.Fatalf("collection=%v", collection)
	}
	collectionTitles := collection["titles"].([]any)
	wantCollectionRefs := []string{"tmdb:movie:300", "tmdb:movie:301", "tmdb:movie:302"}
	if len(collectionTitles) != len(wantCollectionRefs) {
		t.Fatalf("collection titles=%v", collectionTitles)
	}
	for i, want := range wantCollectionRefs {
		if got := collectionTitles[i].(map[string]any)["title_ref"]; got != want {
			t.Fatalf("collection title[%d]=%v want %s", i, got, want)
		}
		if _, exists := collectionTitles[i].(map[string]any)["library_links"]; exists {
			t.Fatalf("collection title leaked library_links: %v", collectionTitles[i])
		}
	}
	checkStatus("collection 301", collectionTitles[1].(map[string]any), float64(m7), 1, 1)
	checkStatus("collection 302", collectionTitles[2].(map[string]any), float64(m9), 1, 1)

	recommendations := detail["recommendations"].([]any)
	if len(recommendations) != 1 {
		t.Fatalf("recommendations=%v", recommendations)
	}
	recTitle := recommendations[0].(map[string]any)
	if recTitle["title_ref"] != "tmdb:movie:301" {
		t.Fatalf("recommendation=%v", recTitle)
	}
	if _, exists := recTitle["library_links"]; exists {
		t.Fatalf("recommendation leaked library_links: %v", recTitle)
	}
	checkStatus("recommendation 301", recTitle, float64(m7), 1, 1)

	links := detail["library_links"].([]any)
	if len(links) != 2 {
		t.Fatalf("library_links=%v", links)
	}
	link0 := links[0].(map[string]any)
	link1 := links[1].(map[string]any)
	if link0["library_id"] != 1.0 || link0["library_name"] != "验收电影库" || link0["media_item_id"] != 1.0 ||
		link1["library_id"] != float64(lib3) || link1["library_name"] != "次要电影库" || link1["media_item_id"] != 1.0 {
		t.Fatalf("library_links values=%v", links)
	}

	// TV detail: seasons, network, origin country, creator and links.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/titles/tmdb:tv:200", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("tv detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	detail = dataMap(t, rec)
	title = detail["title"].(map[string]any)
	if title["title_ref"] != "tmdb:tv:200" || title["media_type"] != "tv" || title["title"] != "测试剧集" ||
		title["original_title"] != "Test Show" || title["release_year"] != 2024.0 || title["provider_rating"] != 8.4 ||
		title["extent_label"] != "2 季" || title["poster_url"] != fakeURL+"/t/p/w500/tv200.jpg" ||
		title["backdrop_url"] != fakeURL+"/t/p/w1280/tvb200.jpg" {
		t.Fatalf("tv detail title=%v", title)
	}
	if genres := title["genres"].([]any); len(genres) != 1 || genres[0] != "动画" {
		t.Fatalf("tv detail genres=%v", genres)
	}
	if wantTVLogoURL := *discoverTitleLogoURL("tmdb", "tv", "200"); title["logo_url"] != wantTVLogoURL {
		t.Fatalf("tv title logo_url=%v want %s", title["logo_url"], wantTVLogoURL)
	}
	checkStatus("tv detail 200", title, 2, 1, 1)
	metadata = detail["metadata"].(map[string]any)
	if metadata["country"] != "中国大陆" || metadata["language"] != "英语" || metadata["released"] != "2024-01-01" || metadata["network"] != "HBO" {
		t.Fatalf("tv metadata=%v", metadata)
	}
	directorCredits = metadata["director_credits"].([]any)
	if len(directorCredits) != 1 {
		t.Fatalf("tv creators=%v", directorCredits)
	}
	creator := directorCredits[0].(map[string]any)
	if creator["name"] != "主创" || creator["avatar_url"] != fakeURL+"/t/p/w185/creator.jpg" || creator["tmdb_person_id"] != 99.0 {
		t.Fatalf("tv creator=%v", creator)
	}
	tvCast := metadata["cast"].([]any)
	if len(tvCast) != 2 {
		t.Fatalf("tv cast=%v", tvCast)
	}
	tvCast0 := tvCast[0].(map[string]any)
	tvCast1 := tvCast[1].(map[string]any)
	if tvCast0["name"] != "剧集主演" || tvCast0["role"] != "主角" || tvCast0["avatar_url"] != fakeURL+"/t/p/w185/tv0.jpg" ||
		tvCast1["name"] != "客串演员" || tvCast1["role"] != "过客" || tvCast1["avatar_url"] != nil {
		t.Fatalf("tv cast values=%v", tvCast)
	}
	if detail["collection"] != nil {
		t.Fatalf("tv detail collection=%v", detail["collection"])
	}
	links = detail["library_links"].([]any)
	if len(links) != 1 || links[0].(map[string]any)["library_id"] != 2.0 || links[0].(map[string]any)["library_name"] != "验收剧集库" {
		t.Fatalf("tv library_links=%v", links)
	}

	// Person detail: complete credits, newest first, dedup by media type + id.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/people/9340", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("person status=%d body=%s", rec.Code, rec.Body.String())
	}
	person := dataMap(t, rec)
	if person["tmdb_person_id"] != 9340.0 || person["name"] != "示例影人" || person["avatar_url"] != fakeURL+"/t/p/w300/person.jpg" {
		t.Fatalf("person=%v", person)
	}
	personTitles := person["titles"].([]any)
	wantPersonRefs := []string{"tmdb:tv:200", "tmdb:movie:100", "tmdb:movie:300"}
	if len(personTitles) != len(wantPersonRefs) {
		t.Fatalf("person titles=%v", personTitles)
	}
	for i, want := range wantPersonRefs {
		if got := personTitles[i].(map[string]any)["title_ref"]; got != want {
			t.Fatalf("person title[%d]=%v want %s", i, got, want)
		}
	}
	checkStatus("person tv200", personTitles[0].(map[string]any), 2, 1, 1)
	if statusOf(personTitles[1].(map[string]any)) != nil {
		t.Fatalf("person unowned credit should be nil: %v", personTitles[1])
	}
	checkStatus("person movie300", personTitles[2].(map[string]any), 1, 2, 2)

	before := len(fake.Calls())
	for _, target := range []string{
		"/api/v1/discover/titles/438631",
		"/api/v1/discover/titles/tmdb:book:1",
		"/api/v1/discover/titles/tmdb:movie:abc",
	} {
		rec := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
		code, msg, _ := errorFields(t, rec)
		if code != "BAD_REQUEST" || !strings.Contains(msg, "title_ref") {
			t.Fatalf("GET %s code=%s msg=%s", target, code, msg)
		}
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/discover/people/abc", "", nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid person id status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := len(fake.Calls()); got != before {
		t.Fatalf("invalid refs hit upstream: %d -> %d", before, got)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/titles/tmdb:movie:404", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("tmdb 404 status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, _, _ := errorFields(t, rec)
	if code != "RESOURCE_NOT_FOUND" {
		t.Fatalf("tmdb 404 code=%s", code)
	}
}

func TestDiscoverDoubanCollectionsDetailAndInventory(t *testing.T) {
	fake, fakeURL := newDiscoverFakeDouban(t)
	setupFakeDoubanEnv(t, fakeURL)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	db42 := insertDiscoverMediaItem(t, app, "movie", nil, "db-42", "豆瓣电影")
	insertLibraryFile(t, app, 1, int64Pointer(db42), "/media/acceptance/movies/db42.mkv", 1024, "mkv", nil)
	detailItem := insertDiscoverMediaItem(t, app, "movie", nil, "2133422", "乘客")
	insertLibraryFile(t, app, 1, int64Pointer(detailItem), "/media/acceptance/movies/passengers.mkv", 1024, "mkv", nil)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/discover/collections?media_type=movie&provider=douban", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("douban collections status=%d body=%s", rec.Code, rec.Body.String())
	}
	collections := dataMap(t, rec)["collections"].([]any)
	if len(collections) != 12 {
		t.Fatalf("douban collections len=%d", len(collections))
	}
	first := collections[0].(map[string]any)
	if first["collection_ref"] != "douban:movie:movie_real_time_hotest" || first["name"] != "豆瓣实时热门电影" || first["is_ranked"] != true || first["default_limit"] != 30.0 || first["supports_full_listing"] != false {
		t.Fatalf("douban first collection=%v", first)
	}

	// Regular row uses first page only and drops wrong-type/missing-poster items.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/douban:movie:movie_real_time_hotest/titles?limit=20", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("douban row status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["returned_count"] != 4.0 || data["truncated"] != false || data["total_results"] != 4.0 || data["page"] != 1.0 || data["total_pages"] != 1.0 || data["has_more"] != false {
		t.Fatalf("douban row page=%v", data)
	}
	titles := data["titles"].([]any)
	wantRefs := []string{"douban:db-42", "douban:1", "douban:2", "douban:3"}
	if len(titles) != len(wantRefs) {
		t.Fatalf("douban row titles=%v", titles)
	}
	for i, want := range wantRefs {
		if got := titles[i].(map[string]any)["title_ref"]; got != want {
			t.Fatalf("douban title[%d]=%v want %s", i, got, want)
		}
	}
	title0 := titles[0].(map[string]any)
	if title0["provider"] != "douban" || title0["external_id"] != "db-42" || title0["media_type"] != "movie" ||
		title0["title"] != "豆瓣电影" || title0["original_title"] != "Douban Movie" || title0["release_year"] != 2026.0 ||
		title0["provider_rating"] != 8.3 || title0["overview"] != "简介db-42" || title0["poster_url"] != "https://img.example/db-42.jpg" ||
		title0["backdrop_url"] != nil || title0["extent_label"] != "" {
		t.Fatalf("douban title0=%v", title0)
	}
	if genres := title0["genres"].([]any); len(genres) != 2 || genres[0] != "剧情" || genres[1] != "科幻" {
		t.Fatalf("douban title0 genres=%v", genres)
	}
	status := title0["library_status"].(map[string]any)
	if status["media_item_id"] != float64(db42) || status["library_count"] != 1.0 || status["file_count"] != 1.0 {
		t.Fatalf("douban title0 status=%v", status)
	}
	if titles[1].(map[string]any)["library_status"] != nil {
		t.Fatalf("douban title1 status=%v", titles[1])
	}
	call := fake.Calls()[len(fake.Calls())-1]
	if call.Path != "/subject_collection/movie_real_time_hotest/items" || call.Query.Get("start") != "0" || call.Query.Get("count") != "30" ||
		call.Query.Get("items_only") != "1" || call.Query.Get("for_mobile") != "1" {
		t.Fatalf("douban row call=%+v", call)
	}
	if !strings.Contains(call.Header.Get("User-Agent"), "iPhone") || call.Header.Get("Referer") != "https://m.douban.com/movie/" {
		t.Fatalf("douban row headers=%v", call.Header)
	}

	// Sparse row is cleared so the frontend collapses it.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/douban:movie:movie_classic/titles?limit=20", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("sparse douban row status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if len(data["titles"].([]any)) != 0 || data["returned_count"] != 0.0 || data["total_results"] != 0.0 {
		t.Fatalf("sparse douban row=%v", data)
	}

	// Full listing aggregates pages, dedups IDs and advances by returned count.
	beforeCalls := len(fake.Calls())
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/douban:movie:movie_top250/titles?limit=250", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("douban full listing status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["returned_count"] != 4.0 || data["total_results"] != 4.0 || data["truncated"] != false || data["has_more"] != false {
		t.Fatalf("douban full listing=%v", data)
	}
	titles = data["titles"].([]any)
	wantFullRefs := []string{"douban:101", "douban:102", "douban:103", "douban:104"}
	if len(titles) != len(wantFullRefs) {
		t.Fatalf("douban full titles=%v", titles)
	}
	for i, want := range wantFullRefs {
		if got := titles[i].(map[string]any)["title_ref"]; got != want {
			t.Fatalf("douban full title[%d]=%v want %s", i, got, want)
		}
	}
	fullCalls := fake.Calls()[beforeCalls:]
	if len(fullCalls) != 3 {
		t.Fatalf("douban full calls=%+v", fullCalls)
	}
	wantStarts := []string{"0", "3", "5"}
	wantCounts := []string{"250", "247", "245"}
	for i := range fullCalls {
		if fullCalls[i].Path != "/subject_collection/movie_top250/items" || fullCalls[i].Query.Get("start") != wantStarts[i] || fullCalls[i].Query.Get("count") != wantCounts[i] {
			t.Fatalf("douban full call[%d]=%+v", i, fullCalls[i])
		}
	}

	// Douban generic HTTP failure maps to 502 UPSTREAM_ERROR.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/douban:movie:movie_soon/titles", "", nil, admin...)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("douban 500 status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, _ := errorFields(t, rec)
	if code != "UPSTREAM_ERROR" || !strings.Contains(msg, "访问豆瓣榜单失败") {
		t.Fatalf("douban 500 code=%s msg=%s", code, msg)
	}

	// Detail maps fields, roles, credits and inventory links.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/titles/douban:2133422", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("douban detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	detail := dataMap(t, rec)
	title := detail["title"].(map[string]any)
	if title["title_ref"] != "douban:2133422" || title["provider"] != "douban" || title["external_id"] != "2133422" ||
		title["media_type"] != "movie" || title["title"] != "乘客" || title["original_title"] != "Passengers" ||
		title["release_year"] != 2008.0 || title["provider_rating"] != 6.8 || title["extent_label"] != "125分钟" ||
		title["overview"] != "一段旅程。" || title["poster_url"] != "https://img3.doubanio.com/passengers.jpg" || title["backdrop_url"] != nil {
		t.Fatalf("douban detail title=%v", title)
	}
	if genres := title["genres"].([]any); len(genres) != 2 || genres[0] != "剧情" || genres[1] != "爱情" {
		t.Fatalf("douban detail genres=%v", genres)
	}
	status = title["library_status"].(map[string]any)
	if status["media_item_id"] != float64(detailItem) || status["library_count"] != 1.0 || status["file_count"] != 1.0 {
		t.Fatalf("douban detail status=%v", status)
	}
	metadata := detail["metadata"].(map[string]any)
	if metadata["country"] != "美国" || metadata["language"] != "英语" || metadata["released"] != "2008-10-10(美国)" ||
		metadata["source_url"] != "https://m.douban.com/movie/subject/2133422/" || metadata["english_title"] != nil || metadata["chinese_title"] != nil {
		t.Fatalf("douban detail metadata=%v", metadata)
	}
	aliases := metadata["aliases"].([]any)
	if len(aliases) != 2 || aliases[0] != "Passengers" || aliases[1] != "乘客" {
		t.Fatalf("douban aliases=%v", aliases)
	}
	directorCredits := metadata["director_credits"].([]any)
	if len(directorCredits) != 1 {
		t.Fatalf("douban director_credits=%v", directorCredits)
	}
	director := directorCredits[0].(map[string]any)
	if director["name"] != "罗德里戈·加西亚" || director["role"] != nil || director["avatar_url"] != "https://img.douban.test/d.jpg" || director["tmdb_person_id"] != nil {
		t.Fatalf("douban director=%v", director)
	}
	cast := metadata["cast"].([]any)
	wantCast := [][2]any{
		{"安妮·海瑟薇", nil}, {"帕特里克·威尔森", nil}, {"克里·杜瓦尔", nil}, {"大卫·摩斯", "阿金"},
	}
	if len(cast) != len(wantCast) {
		t.Fatalf("douban cast=%v", cast)
	}
	for i, want := range wantCast {
		member := cast[i].(map[string]any)
		if member["name"] != want[0] || member["role"] != want[1] {
			t.Fatalf("douban cast[%d]=%v want %v", i, member, want)
		}
	}
	if len(detail["videos"].([]any)) != 0 || len(detail["backdrops"].([]any)) != 0 || len(detail["posters"].([]any)) != 0 ||
		len(detail["recommendations"].([]any)) != 0 || detail["collection"] != nil {
		t.Fatalf("douban detail media collections should be empty: %v", detail)
	}
	links := detail["library_links"].([]any)
	if len(links) != 1 || links[0].(map[string]any)["library_id"] != 1.0 || links[0].(map[string]any)["library_name"] != "验收电影库" ||
		links[0].(map[string]any)["media_item_id"] != float64(detailItem) {
		t.Fatalf("douban detail links=%v", links)
	}

	// Celebrity endpoint failure degrades to plain names without failing detail.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/titles/douban:2133423", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("douban fallback detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	detail = dataMap(t, rec)
	metadata = detail["metadata"].(map[string]any)
	directorCredits = metadata["director_credits"].([]any)
	director = directorCredits[0].(map[string]any)
	if director["name"] != "郭帆" || director["avatar_url"] != nil || director["role"] != nil {
		t.Fatalf("douban fallback director=%v", director)
	}
	cast = metadata["cast"].([]any)
	if len(cast) != 2 || cast[0].(map[string]any)["name"] != "吴京" || cast[0].(map[string]any)["role"] != nil ||
		cast[1].(map[string]any)["name"] != "屈楚萧" || cast[0].(map[string]any)["avatar_url"] != nil {
		t.Fatalf("douban fallback cast=%v", cast)
	}
	if detail["title"].(map[string]any)["library_status"] != nil || len(detail["library_links"].([]any)) != 0 {
		t.Fatalf("douban fallback should have no inventory: %v", detail)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/titles/douban:999999", "", nil, admin...)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("douban incomplete detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, _ = errorFields(t, rec)
	if code != "UPSTREAM_ERROR" || !strings.Contains(msg, "缺少年份或海报") {
		t.Fatalf("douban incomplete detail code=%s msg=%s", code, msg)
	}
}

func TestDiscoverUpstreamErrorMapping(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	// Missing TMDB key returns actionable 502 guidance.
	t.Setenv("TMDB_API_KEY", "")
	rec := doRequest(t, app, http.MethodGet, "/api/v1/discover/filters?media_type=movie", "", nil, admin...)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("no key status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, _ := errorFields(t, rec)
	if code != "UPSTREAM_ERROR" || !strings.Contains(msg, "TMDB_API_KEY") {
		t.Fatalf("no key code=%s msg=%s", code, msg)
	}

	// TMDB network failure maps to structured UPSTREAM_UNREACHABLE.
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	t.Setenv("TMDB_API_KEY", "test-key")
	t.Setenv("TMDB_API_BASE_URL", closedURL)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/filters?media_type=movie", "", nil, admin...)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("tmdb unreachable status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, _ = errorFields(t, rec)
	body := jsonBodyMap(t, rec)
	if code != "UPSTREAM_UNREACHABLE" || !strings.Contains(msg, "无法连通 TMDB") {
		t.Fatalf("tmdb unreachable code=%s msg=%s", code, msg)
	}
	details := body["details"].([]any)
	detail := details[0].(map[string]any)
	if detail["service"] != "tmdb" || detail["hint"] == "" {
		t.Fatalf("tmdb unreachable details=%v", details)
	}

	// TMDB 404 -> 404; 500/401 -> 502 UPSTREAM_ERROR.
	_, fakeURL := newDiscoverFakeTMDB(t)
	setupFakeTMDBEnv(t, fakeURL)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/titles/tmdb:movie:404", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("tmdb 404 status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/titles/tmdb:movie:500", "", nil, admin...)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("tmdb 500 status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, _ = errorFields(t, rec)
	if code != "UPSTREAM_ERROR" || !strings.Contains(msg, "500") {
		t.Fatalf("tmdb 500 code=%s msg=%s", code, msg)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/titles/tmdb:movie:401", "", nil, admin...)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("tmdb 401 status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, _ = errorFields(t, rec)
	if code != "UPSTREAM_ERROR" || !strings.Contains(msg, "API Key") {
		t.Fatalf("tmdb 401 code=%s msg=%s", code, msg)
	}

	// Douban network failure maps to structured UPSTREAM_UNREACHABLE.
	closedDouban := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedDoubanURL := closedDouban.URL
	closedDouban.Close()
	setupFakeDoubanEnv(t, closedDoubanURL)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/discover/collections/douban:movie:movie_real_time_hotest/titles", "", nil, admin...)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("douban unreachable status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, _ = errorFields(t, rec)
	body = jsonBodyMap(t, rec)
	if code != "UPSTREAM_UNREACHABLE" || !strings.Contains(msg, "无法连通豆瓣") {
		t.Fatalf("douban unreachable code=%s msg=%s", code, msg)
	}
	details = body["details"].([]any)
	detail = details[0].(map[string]any)
	if detail["service"] != "douban" || detail["hint"] == "" {
		t.Fatalf("douban unreachable details=%v", details)
	}
}

func TestDiscoverResolveTitleLogoDeduplicatesConcurrentRequests(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/3/movie/300/images" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		calls++
		mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		writeDiscoverJSON(w, map[string]any{
			"logos": []any{map[string]any{"file_path": "/logo.png", "iso_639_1": "zh"}},
		})
	}))
	t.Cleanup(srv.Close)
	setupFakeTMDBEnv(t, srv.URL)
	app := newAcceptanceTestApp(t)

	const workers = 4
	results := make(chan string, workers)
	errs := make(chan *discoverErr, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			logo, derr := app.resolveDiscoverTitleLogo(context.Background(), "zh-Hans", "movie", "300")
			if derr != nil {
				errs <- derr
				return
			}
			results <- logo
		}()
	}
	wg.Wait()
	close(results)
	close(errs)

	for derr := range errs {
		t.Fatalf("resolve logo error: %v", derr)
	}
	want := srv.URL + "/t/p/w500/logo.png"
	for got := range results {
		if got != want {
			t.Fatalf("resolved logo=%q want %q", got, want)
		}
	}
	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("TMDB images calls=%d want 1", gotCalls)
	}
}
