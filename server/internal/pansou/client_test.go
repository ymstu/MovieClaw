package pansou

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSearchMergedByTypeAndCloudTypesFilter(t *testing.T) {
	var gotQuery map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method=%s", r.Method)
		}
		if r.URL.Path != "/api/search" {
			t.Errorf("path=%s", r.URL.Path)
		}
		gotQuery = map[string]string{}
		for key, values := range r.URL.Query() {
			gotQuery[key] = strings.Join(values, ",")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    0,
			"message": "success",
			"data": map[string]any{
				"total": 2,
				"merged_by_type": map[string]any{
					"quark": []map[string]any{
						{"url": "https://pan.quark.cn/s/abc", "password": "1111", "note": "流浪地球2 4K", "datetime": "2026-12-20T00:00:00Z", "source": "t.me/demo"},
						{"url": "https://pan.quark.cn/s/abc", "password": "1111", "note": "duplicate"},
					},
					"115": []map[string]any{
						{"url": "https://115.com/s/xyz", "password": "", "note": "流浪地球2 原盘", "datetime": "2026-12-19T00:00:00Z", "source": "t.me/other"},
					},
					"baidu": []map[string]any{
						{"url": "https://pan.baidu.com/s/1xyz", "password": "2222", "note": "流浪地球2 1080p"},
					},
				},
			},
		})
	}))
	defer srv.Close()

	c := NewClient(Config{
		BaseURL:    srv.URL + "/",
		CloudTypes: []string{"Quark", "115", "quark"},
	})
	res, err := c.Search(context.Background(), " 流浪地球2 ")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if gotQuery["kw"] != "流浪地球2" || gotQuery["res"] != "all" {
		t.Fatalf("query=%v", gotQuery)
	}
	if gotQuery["cloud_types"] != "quark,115" {
		t.Fatalf("cloud_types=%q", gotQuery["cloud_types"])
	}
	if res.Keyword != "流浪地球2" {
		t.Fatalf("keyword=%q", res.Keyword)
	}
	// Upstream returned baidu too, but the client-side allowlist filters it out.
	if len(res.Resources) != 2 {
		t.Fatalf("resources=%+v", res.Resources)
	}
	first := res.Resources[0]
	if first.PanType != "115" || first.Title != "流浪地球2 原盘" || first.URL != "https://115.com/s/xyz" {
		t.Fatalf("first=%+v", first)
	}
	if first.PanLabel == "" || first.Source != "t.me/other" || len(first.Links) != 1 {
		t.Fatalf("first meta=%+v", first)
	}
	second := res.Resources[1]
	if second.PanType != "quark" || second.Password != "1111" || second.Title != "流浪地球2 4K" {
		t.Fatalf("second=%+v", second)
	}
	if second.Key != "quark:https://pan.quark.cn/s/abc" {
		t.Fatalf("second key=%q", second.Key)
	}
}

func TestSearchResultsFallbackAndAllCloudTypes(t *testing.T) {
	var gotQuery map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = map[string]string{}
		for key, values := range r.URL.Query() {
			gotQuery[key] = strings.Join(values, ",")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"merged_by_type": map[string]any{},
				"results": []map[string]any{
					{
						"unique_id": "u1",
						"title":     "流浪地球2",
						"content":   "4K 版本",
						"channel":   "telegram",
						"datetime":  "2026-12-18T12:00:00Z",
						"links": []map[string]any{
							{"type": "tianyi", "url": "https://cloud.189.cn/web/share?code=abc", "password": "p1", "datetime": "2026-12-18T12:00:00Z", "work_title": "流浪地球2 天翼"},
							{"type": "aliyun", "url": "https://www.aliyundrive.com/s/abc", "password": ""},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, CloudTypes: []string{"all"}})
	res, err := c.Search(context.Background(), "流浪地球2")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if _, ok := gotQuery["cloud_types"]; ok {
		t.Fatalf("cloud_types should be omitted for all: %v", gotQuery)
	}
	if len(res.Resources) != 2 {
		t.Fatalf("resources=%+v", res.Resources)
	}
	first := res.Resources[0]
	if first.PanType != "tianyi" || first.PanLabel != "天翼云盘" || first.Title != "流浪地球2 天翼" {
		t.Fatalf("first=%+v", first)
	}
	if first.Password != "p1" || first.Source != "telegram" || first.PublishTime == "" {
		t.Fatalf("first meta=%+v", first)
	}
	second := res.Resources[1]
	if second.PanType != "aliyun" || second.Title != "流浪地球2" || second.Content != "4K 版本" {
		t.Fatalf("second=%+v", second)
	}
}

func TestSearchValidatesInputAndErrors(t *testing.T) {
	cases := []struct {
		name   string
		cfg    Config
		kw     string
		status int
		body   string
		want   string
	}{
		{name: "missing base url", cfg: Config{}, kw: "x", want: "base_url is required"},
		{name: "invalid scheme", cfg: Config{BaseURL: "ftp://x"}, kw: "x", want: "must start with"},
		{name: "empty keyword", cfg: Config{BaseURL: "http://example.com"}, kw: "  ", want: "keyword is required"},
		{name: "upstream status", cfg: Config{BaseURL: "http://example.com"}, kw: "x", status: http.StatusInternalServerError, body: "boom", want: "HTTP 500"},
		{name: "invalid json", cfg: Config{BaseURL: "http://example.com"}, kw: "x", status: 200, body: "{", want: "invalid search response"},
		{name: "upstream code", cfg: Config{BaseURL: "http://example.com"}, kw: "x", status: 200, body: `{"code":2,"message":"bad request"}`, want: "upstream error: bad request"},
		{name: "missing data", cfg: Config{BaseURL: "http://example.com"}, kw: "x", status: 200, body: `{"code":0}`, want: "no data"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.status != 0 {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()
				tc.cfg.BaseURL = srv.URL
			}
			_, err := NewClient(tc.cfg).Search(context.Background(), tc.kw)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v, want contains %q", err, tc.want)
			}
		})
	}
}
