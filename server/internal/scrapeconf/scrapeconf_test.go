package scrapeconf

import "testing"

func TestDefaultCategoryRulesMatchLegacyDefaults(t *testing.T) {
	def := DefaultScrapeSetting().CategoryRules
	if def.MovieFallback != "其他电影" || def.TVFallback != "其他剧" {
		t.Fatalf("fallbacks=%+v", def)
	}
	if len(def.Rules) != 17 {
		t.Fatalf("rules=%d want 17", len(def.Rules))
	}
	if def.Rules[0].Name != "动画电影" || def.Rules[0].Kinds[0] != "movie" {
		t.Fatalf("first rule=%+v", def.Rules[0])
	}
}

func TestApplyPatchCategoryRules(t *testing.T) {
	base := DefaultScrapeSetting()
	patch := map[string]any{
		"category_rules": map[string]any{
			"movie_fallback": "其他影片",
			"tv_fallback":    "",
			"rules": []any{
				map[string]any{
					"name":      " 华语科幻 ",
					"kinds":     []any{"movie", "movie", "TV"},
					"genre_ids": []any{float64(878), float64(878), float64(28)},
					"languages": []any{"ZH", " en "},
					"countries": []any{"cn", " US "},
				},
			},
		},
	}
	got, errs := ApplyPatch("zh-Hans", base, patch)
	if len(errs) > 0 {
		t.Fatalf("unexpected errors: %+v", errs)
	}
	rules := got.CategoryRules
	if rules.MovieFallback != "其他影片" || rules.TVFallback != "" {
		t.Fatalf("fallbacks=%+v", rules)
	}
	if len(rules.Rules) != 1 {
		t.Fatalf("rules=%+v", rules.Rules)
	}
	rule := rules.Rules[0]
	if rule.Name != "华语科幻" {
		t.Fatalf("name=%q", rule.Name)
	}
	if len(rule.Kinds) != 2 || rule.Kinds[0] != "movie" || rule.Kinds[1] != "tv" {
		t.Fatalf("kinds=%v", rule.Kinds)
	}
	if len(rule.GenreIDs) != 2 || rule.GenreIDs[0] != 878 || rule.GenreIDs[1] != 28 {
		t.Fatalf("genres=%v", rule.GenreIDs)
	}
	if len(rule.Languages) != 2 || rule.Languages[0] != "zh" || rule.Languages[1] != "en" {
		t.Fatalf("languages=%v", rule.Languages)
	}
	if len(rule.Countries) != 2 || rule.Countries[0] != "CN" || rule.Countries[1] != "US" {
		t.Fatalf("countries=%v", rule.Countries)
	}
	// untouched fields keep base values
	if got.NamingMovieFile != base.NamingMovieFile || got.PosterMode != base.PosterMode {
		t.Fatalf("base fields changed: %+v", got)
	}
}

func TestApplyPatchCategoryRuleValidation(t *testing.T) {
	base := DefaultScrapeSetting()
	cases := []struct {
		name string
		raw  map[string]any
	}{
		{"missing name", map[string]any{"category_rules": map[string]any{"rules": []any{map[string]any{"languages": []any{"ja"}}}}}},
		{"name with slash", map[string]any{"category_rules": map[string]any{"rules": []any{map[string]any{"name": "a/b", "languages": []any{"ja"}}}}}},
		{"no condition", map[string]any{"category_rules": map[string]any{"rules": []any{map[string]any{"name": "空规则", "kinds": []any{"movie"}}}}}},
		{"bad kind", map[string]any{"category_rules": map[string]any{"rules": []any{map[string]any{"name": "x", "kinds": []any{"anime"}, "languages": []any{"ja"}}}}}},
		{"bad genre", map[string]any{"category_rules": map[string]any{"rules": []any{map[string]any{"name": "x", "genre_ids": []any{0}}}}}},
		{"bad language", map[string]any{"category_rules": map[string]any{"rules": []any{map[string]any{"name": "x", "languages": []any{"english"}}}}}},
		{"bad country", map[string]any{"category_rules": map[string]any{"rules": []any{map[string]any{"name": "x", "countries": []any{"CHN"}}}}}},
		{"fallback slash", map[string]any{"category_rules": map[string]any{"movie_fallback": "a\\b"}}},
	}
	for _, tc := range cases {
		if _, errs := ApplyPatch("zh-Hans", base, tc.raw); len(errs) == 0 {
			t.Errorf("%s: expected validation error", tc.name)
		}
	}
}
