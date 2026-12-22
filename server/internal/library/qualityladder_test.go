package library

import "testing"

func intPtrForTest(v int) *int { return &v }

func TestQualityLadder(t *testing.T) {
	// Resolution rungs follow the built-in preference order.
	hi, ok := resolutionRank("2160p", RuleSpec{})
	if !ok {
		t.Fatal("2160p should be known")
	}
	mid, _ := resolutionRank("1080p", RuleSpec{})
	low, _ := resolutionRank("480p", RuleSpec{})
	if hi <= mid || mid <= low {
		t.Fatalf("resolution order hi=%d mid=%d low=%d", hi, mid, low)
	}
	if _, ok := resolutionRank("", RuleSpec{}); ok {
		t.Fatal("empty resolution must be unknown")
	}
	if _, ok := resolutionRank("9999p", RuleSpec{}); ok {
		t.Fatal("resolution outside the ladder must be unknown, not lowest")
	}
	// A configured list replaces the default and is order-sensitive.
	spec := RuleSpec{Resolutions: []string{"1080p", "720p"}}
	a, okA := resolutionRank("1080p", spec)
	b, okB := resolutionRank("720p", spec)
	if !okA || !okB || a <= b {
		t.Fatalf("configured ladder a=%d(%v) b=%d(%v)", a, okA, b, okB)
	}
	if _, ok := resolutionRank("2160p", spec); ok {
		t.Fatal("2160p is outside a 1080p/720p ladder and must be unknown")
	}

	// Source tiers: disc > remux > blu-ray > web-dl > rip > tv recording.
	tiers := []string{discSource, "remux", "blu-ray", "web-dl", "webrip", "hdtv"}
	prev := 1 << 30
	for _, source := range tiers {
		tier, ok := sourceTier(source)
		if !ok {
			t.Fatalf("source %q should be known", source)
		}
		if tier >= prev {
			t.Fatalf("source %q tier=%d not below previous %d", source, tier, prev)
		}
		prev = tier
	}
	if _, ok := sourceTier(""); ok {
		t.Fatal("empty source must be unknown")
	}
	if _, ok := sourceTier("something-else"); ok {
		t.Fatal("unknown source must be incomparable, not lowest")
	}

	// A configured source whitelist ranks by the user's list order.
	whitelist := RuleSpec{MediaSources: []string{"blu-ray", "web-dl"}}
	blu, ok := mediaSourceRank("blu-ray", whitelist)
	web, _ := mediaSourceRank("web-dl", whitelist)
	if !ok || blu <= web {
		t.Fatalf("whitelist order blu=%d web=%d", blu, web)
	}
	if _, ok := mediaSourceRank("remux", whitelist); ok {
		t.Fatal("a source outside the whitelist must be unknown")
	}
	if disc, ok := mediaSourceRank(discSource, whitelist); !ok || disc <= blu {
		t.Fatalf("disc must stay comparable and above the whitelist: %d(%v)", disc, ok)
	}
	if lowest, ok := mediaSourceRank(userLowestSource, whitelist); !ok || lowest != 0 {
		t.Fatalf("user-lowest must stay comparable at 0: %d(%v)", lowest, ok)
	}

	// Unknown never participates: both sides unknown is a tie and the
	// comparison continues; only one side unknown makes it incomparable.
	tieLeft := []*int{intPtrForTest(2), nil}
	tieRight := []*int{intPtrForTest(2), nil}
	if result, index, comparable := compareLadderAt(tieLeft, tieRight); !comparable || result != 0 || index != 2 {
		t.Fatalf("both-unknown tie result=%d index=%d comparable=%v", result, index, comparable)
	}
	// Tied first rung, second rung only one side detected: the comparison is
	// cut off there instead of treating the missing value as the worst.
	left := []*int{intPtrForTest(2), nil}
	right := []*int{intPtrForTest(2), intPtrForTest(5)}
	if _, index, comparable := compareLadderAt(left, right); comparable || index != 1 {
		t.Fatalf("one-sided unknown must be incomparable at the rung, got comparable=%v index=%d", comparable, index)
	}
	// A decided earlier rung wins before any unknown is reached.
	if result, index, comparable := compareLadderAt([]*int{intPtrForTest(3), nil}, []*int{intPtrForTest(1), intPtrForTest(5)}); !comparable || result != 1 || index != 0 {
		t.Fatalf("first rung must decide: result=%d index=%d comparable=%v", result, index, comparable)
	}
	if result, _, comparable := compareLadderAt([]*int{intPtrForTest(3)}, []*int{intPtrForTest(1)}); !comparable || result != 1 {
		t.Fatalf("higher rung must win: result=%d comparable=%v", result, comparable)
	}

	// usableVectors trims to the rungs everybody detected and only flags
	// "partial" when exactly one side had the rung.
	bothUnknown := map[int64][]*int{
		1: {intPtrForTest(2), nil},
		2: {intPtrForTest(1), nil},
	}
	trimmed, partial := usableVectors(bothUnknown)
	if partial {
		t.Fatal("a rung nobody detected is not partial")
	}
	if len(trimmed[1]) != 1 || trimmed[1][0] != 2 || trimmed[2][0] != 1 {
		t.Fatalf("trimmed=%v", trimmed)
	}
	singleSide := map[int64][]*int{
		1: {intPtrForTest(2), intPtrForTest(4)},
		2: {intPtrForTest(1), nil},
	}
	trimmed, partial = usableVectors(singleSide)
	if !partial {
		t.Fatal("a rung only one side detected must be partial")
	}
	if len(trimmed[1]) != 1 || len(trimmed[2]) != 1 {
		t.Fatalf("trimmed=%v", trimmed)
	}
	if _, partial := usableVectors(map[int64][]*int{}); partial {
		t.Fatal("empty unit is not partial")
	}

	// An HDR rung only applies when the rule set configures levels.
	plain := RuleSpec{}
	if dims := plain.effectiveLadder(); len(dims) != 2 || dims[0] != "resolution" || dims[1] != "source" {
		t.Fatalf("default ladder=%v", dims)
	}
	withHDR := RuleSpec{UpgradeLadder: []string{"resolution", "hdr", "source"}, HDRLevels: []string{"DV", "HDR10", "SDR"}}
	if dims := withHDR.effectiveLadder(); len(dims) != 3 {
		t.Fatalf("hdr ladder=%v", dims)
	}
	withoutLevels := RuleSpec{UpgradeLadder: []string{"hdr", "resolution"}}
	if dims := withoutLevels.effectiveLadder(); len(dims) != 1 || dims[0] != "resolution" {
		t.Fatalf("hdr without levels must be skipped: %v", dims)
	}
}
