package library

import (
	"reflect"
	"testing"
)

const (
	testDrama       = 18
	testCrime       = 80
	testComedy      = 35
	testAnimation   = 16
	testDocumentary = 99
)

func testIntSet(vals ...int) map[int]bool {
	out := map[int]bool{}
	for _, v := range vals {
		out[v] = true
	}
	return out
}

func testStringSet(vals ...string) map[string]bool {
	out := map[string]bool{}
	for _, v := range vals {
		out[v] = true
	}
	return out
}

func testPersonSet(vals ...int64) map[int64]bool {
	out := map[int64]bool{}
	for _, v := range vals {
		out[v] = true
	}
	return out
}

func testIntPtr(v int) *int          { return &v }
func testStringPtr(v string) *string { return &v }

func TestRankSimilarSharedDirectorOutranksGenre(t *testing.T) {
	target := SimilarProfile{
		Genres:    testIntSet(testDrama, testCrime),
		Directors: testPersonSet(1),
	}
	candidates := map[int64]SimilarProfile{
		10: {Genres: testIntSet(testDrama, testCrime)},
		11: {Genres: testIntSet(testDrama), Directors: testPersonSet(1)},
	}
	if got := RankSimilar(target, candidates, 10, false); !reflect.DeepEqual(got, []int64{11, 10}) {
		t.Fatalf("rank=%v want [11 10]", got)
	}
}

func TestRankSimilarHardBoundaries(t *testing.T) {
	target := SimilarProfile{Genres: testIntSet(testDrama), Cast: testPersonSet(7)}
	candidates := map[int64]SimilarProfile{
		20: {Genres: testIntSet(testDrama, testAnimation), Cast: testPersonSet(7)},
		21: {Genres: testIntSet(testDrama, testDocumentary), Cast: testPersonSet(7)},
		22: {Genres: testIntSet(10764), Cast: testPersonSet(7)},
		23: {Genres: testIntSet(testDrama)},
	}
	if got := RankSimilar(target, candidates, 10, false); !reflect.DeepEqual(got, []int64{23}) {
		t.Fatalf("rank=%v want [23]", got)
	}
}

func TestRankSimilarNoSubstantiveOverlap(t *testing.T) {
	target := SimilarProfile{
		Genres:    testIntSet(testDrama),
		Countries: testStringSet("CN"),
		Language:  testStringPtr("zh"),
		Year:      testIntPtr(2020),
		SeriesKey: testStringPtr(""),
	}
	candidates := map[int64]SimilarProfile{
		30: {
			Genres:    testIntSet(testComedy),
			Countries: testStringSet("CN"),
			Language:  testStringPtr("zh"),
			Year:      testIntPtr(2020),
			SeriesKey: testStringPtr(""),
		},
	}
	if got := RankSimilar(target, candidates, 10, false); len(got) != 0 {
		t.Fatalf("rank=%v want empty", got)
	}
}

func TestRankSimilarRareGenreCountsMore(t *testing.T) {
	target := SimilarProfile{Genres: testIntSet(testDrama, testCrime)}
	candidates := map[int64]SimilarProfile{
		40: {Genres: testIntSet(testDrama, testComedy)},
		41: {Genres: testIntSet(testCrime, testComedy)},
	}
	for i := 0; i < 20; i++ {
		candidates[int64(100+i)] = SimilarProfile{Genres: testIntSet(testDrama)}
	}
	ranked := RankSimilar(target, candidates, 30, false)
	idx40, idx41 := -1, -1
	for i, id := range ranked {
		if id == 40 {
			idx40 = i
		}
		if id == 41 {
			idx41 = i
		}
	}
	if idx41 < 0 || idx40 < 0 || idx41 >= idx40 {
		t.Fatalf("ranked=%v want 41 before 40", ranked)
	}
}

func TestRankSimilarSameSeriesFirstAndExcludeSeries(t *testing.T) {
	target := SimilarProfile{
		Genres:    testIntSet(testDrama),
		SeriesKey: testStringPtr("tmdb:1"),
	}
	candidates := map[int64]SimilarProfile{
		50: {Genres: testIntSet(testDrama), Directors: testPersonSet(3)},
		51: {Genres: testIntSet(testComedy), SeriesKey: testStringPtr("tmdb:1")},
	}
	if got := RankSimilar(target, candidates, 10, false); len(got) == 0 || got[0] != 51 {
		t.Fatalf("rank=%v want 51 first", got)
	}

	candidates = map[int64]SimilarProfile{
		52: {Genres: testIntSet(testDrama), SeriesKey: testStringPtr("tmdb:1")},
		53: {Genres: testIntSet(testDrama)},
	}
	if got := RankSimilar(target, candidates, 10, false); !reflect.DeepEqual(got, []int64{52, 53}) {
		t.Fatalf("rank=%v want [52 53]", got)
	}
	if got := RankSimilar(target, candidates, 10, true); !reflect.DeepEqual(got, []int64{53}) {
		t.Fatalf("exclude series rank=%v want [53]", got)
	}
}

func TestRankSimilarLeadPairOutranksSupporting(t *testing.T) {
	target := SimilarProfile{
		Genres: testIntSet(testComedy),
		Cast:   testPersonSet(1, 2),
		Leads:  testPersonSet(1, 2),
	}
	candidates := map[int64]SimilarProfile{
		60: {Genres: testIntSet(testCrime), Cast: testPersonSet(1, 2)},
		61: {Genres: testIntSet(testDrama), Cast: testPersonSet(1), Leads: testPersonSet(1)},
	}
	if got := RankSimilar(target, candidates, 10, false); !reflect.DeepEqual(got, []int64{61, 60}) {
		t.Fatalf("rank=%v want [61 60]", got)
	}
}

func TestRankSimilarCountryLanguageOnlyWithGenre(t *testing.T) {
	scifi, action := 878, 28
	target := SimilarProfile{
		Genres:    testIntSet(scifi, action, testDrama),
		Countries: testStringSet("CN"),
		Language:  testStringPtr("zh"),
	}
	candidates := map[int64]SimilarProfile{
		70: {
			Genres:    testIntSet(testDrama),
			Countries: testStringSet("CN"),
			Language:  testStringPtr("zh"),
		},
		71: {
			Genres:    testIntSet(scifi, action),
			Countries: testStringSet("US"),
			Language:  testStringPtr("en"),
		},
	}
	if got := RankSimilar(target, candidates, 10, false); !reflect.DeepEqual(got, []int64{71, 70}) {
		t.Fatalf("rank=%v want [71 70]", got)
	}
}

func TestRankSimilarAudienceAndEpisodeFormat(t *testing.T) {
	target := SimilarProfile{Genres: testIntSet(testComedy), Audience: testIntPtr(0)}
	candidates := map[int64]SimilarProfile{
		80: {Genres: testIntSet(testComedy), Audience: testIntPtr(2)},
		81: {Genres: testIntSet(testComedy), Audience: testIntPtr(0)},
		82: {Genres: testIntSet(testComedy)},
	}
	if got := RankSimilar(target, candidates, 10, false); !reflect.DeepEqual(got, []int64{81, 82, 80}) {
		t.Fatalf("rank=%v want [81 82 80]", got)
	}

	target = SimilarProfile{Genres: testIntSet(testComedy, testDrama), EpisodeMinutes: testIntPtr(22)}
	candidates = map[int64]SimilarProfile{
		95: {Genres: testIntSet(testComedy, testDrama), EpisodeMinutes: testIntPtr(60)},
		96: {Genres: testIntSet(testComedy, testDrama), EpisodeMinutes: testIntPtr(25)},
		97: {Genres: testIntSet(testComedy, testDrama)},
	}
	if got := RankSimilar(target, candidates, 10, false); !reflect.DeepEqual(got, []int64{96, 97, 95}) {
		t.Fatalf("episode rank=%v want [96 97 95]", got)
	}
}

func TestRankSimilarRareStudioCountsMore(t *testing.T) {
	target := SimilarProfile{
		Genres:  testIntSet(testDrama),
		Studios: testStringSet("Blumhouse", "Universal"),
	}
	candidates := map[int64]SimilarProfile{
		90: {Genres: testIntSet(testDrama), Studios: testStringSet("Universal")},
		91: {Genres: testIntSet(testDrama), Studios: testStringSet("Blumhouse")},
	}
	for i := 0; i < 10; i++ {
		candidates[int64(200+i)] = SimilarProfile{
			Genres:  testIntSet(testComedy),
			Studios: testStringSet("Universal"),
		}
	}
	if got := RankSimilar(target, candidates, 2, false); !reflect.DeepEqual(got, []int64{91, 90}) {
		t.Fatalf("rank=%v want [91 90]", got)
	}
}

func TestRatingAgeAndAudience(t *testing.T) {
	cases := []struct {
		raw  string
		want *int
	}{
		{"PG-13", testIntPtr(13)},
		{"pg-13", testIntPtr(13)},
		{"FSK16", testIntPtr(16)},
		{"16+", testIntPtr(16)},
		{"TV-MA", testIntPtr(17)},
		{"99", nil},
		{"unknown", nil},
		{"", nil},
	}
	for _, tc := range cases {
		got := RatingAge(testStringPtr(tc.raw))
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("RatingAge(%q)=%v want %v", tc.raw, got, tc.want)
		}
	}
	if got := AudienceOf(testStringPtr("PG")); got == nil || *got != 0 {
		t.Errorf("PG audience=%v want 0", got)
	}
	if got := AudienceOf(testStringPtr("PG-13")); got == nil || *got != 1 {
		t.Errorf("PG-13 audience=%v want 1", got)
	}
	if got := AudienceOf(testStringPtr("R")); got == nil || *got != 2 {
		t.Errorf("R audience=%v want 2", got)
	}
	if got := AudienceOf(testStringPtr("unknown")); got != nil {
		t.Errorf("unknown audience=%v want nil", got)
	}
	limit := &ContentLimit{MaxAge: testIntPtr(12), AllowUnrated: true}
	if !limit.Allows(testStringPtr("PG")) || limit.Allows(testStringPtr("R")) || !limit.Allows(nil) {
		t.Errorf("content limit allows mismatch")
	}
	limit.AllowUnrated = false
	if limit.Allows(nil) {
		t.Errorf("unrated should be denied")
	}
}
