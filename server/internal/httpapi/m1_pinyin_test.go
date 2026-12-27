package httpapi

import (
	"context"
	"net/http"
	"testing"
)

func TestSortPinyin(t *testing.T) {
	cases := map[string]string{
		"":           "",
		"三体":         "santi",
		"万里归途":       "wanliguitu",
		"重庆森林":       "chongqingsenlin",
		"银行家":        "yinhangjia",
		"The Matrix": "the matrix",
		"你好, World!": "nihao, world!",
		"流浪地球 2":     "liulangdiqiu 2",
	}
	for input, want := range cases {
		if got := sortPinyin(input); got != want {
			t.Errorf("sortPinyin(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestPinyinSortBackfillAndFallback(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	ctx := context.Background()

	if _, err := app.DB.SQL.Exec(`DELETE FROM cache_entry WHERE namespace = ?`, pinyinSortNamespace); err != nil {
		t.Fatalf("clear pinyin cache: %v", err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET title = ? WHERE id = 1`, "三体"); err != nil {
		t.Fatalf("update title: %v", err)
	}
	for _, title := range []string{"万里归途", "The Matrix"} {
		id := insertTmdbItem(t, app, 1, title, 2023)
		insertLibraryFile(t, app, 1, &id, "/media/"+title+".mkv", 1024, "mkv", nil)
	}

	// 未回填时，排序查询也要按 Go 端现算的拼音排序，而不是退回 UTF-8 码点
	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items?sort=title&order=asc&limit=10", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("items status=%d body=%s", rec.Code, rec.Body.String())
	}
	items := decodeJSON(t, rec)["data"].([]any)
	gotTitles := make([]string, 0, len(items))
	for _, raw := range items {
		gotTitles = append(gotTitles, raw.(map[string]any)["title"].(string))
	}
	wantTitles := []string{"三体", "The Matrix", "万里归途"}
	if len(gotTitles) != len(wantTitles) {
		t.Fatalf("titles=%v", gotTitles)
	}
	for i := range wantTitles {
		if gotTitles[i] != wantTitles[i] {
			t.Fatalf("titles=%v, want %v", gotTitles, wantTitles)
		}
	}

	// 回填只补缺口，不覆盖已有缓存
	if _, err := app.DB.SQL.Exec(`INSERT INTO cache_entry (namespace, cache_key, payload, fetched_at) VALUES (?, ?, ?, ?)
ON CONFLICT(namespace, cache_key) DO UPDATE SET payload = excluded.payload, fetched_at = excluded.fetched_at`,
		pinyinSortNamespace, "三体", "custom", testDBNow()); err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	if err := app.backfillPinyinSort(ctx); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	wantCache := map[string]string{
		"三体":         "custom",
		"万里归途":       "wanliguitu",
		"The Matrix": "the matrix",
	}
	for key, want := range wantCache {
		var got string
		if err := app.DB.SQL.QueryRow(`SELECT payload FROM cache_entry WHERE namespace = ? AND cache_key = ?`, pinyinSortNamespace, key).Scan(&got); err != nil {
			t.Fatalf("query cache %q: %v", key, err)
		}
		if got != want {
			t.Errorf("cache[%q] = %q, want %q", key, got, want)
		}
	}
	// 幂等：第二次启动没有缺口
	missing, err := app.missingPinyinSortTitles(ctx)
	if err != nil {
		t.Fatalf("missing titles: %v", err)
	}
	if len(missing) != 0 {
		t.Errorf("missing after backfill = %v", missing)
	}
}
