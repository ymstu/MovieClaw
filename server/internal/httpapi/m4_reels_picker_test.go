package httpapi

import (
	"math"
	"testing"
)

func reelTestIndex(duration float64, rate func(float64) float64, gop float64, chapters []reelChapter, container string) *reelContainerIndex {
	if rate == nil {
		rate = func(float64) float64 { return 1_000_000 }
	}
	headEnd := int64(4096)
	indexRange := [2]int64{10_000_000_000, 10_000_050_000}
	points := make([]reelKeyframe, 0)
	offset := headEnd
	t := 0.0
	for t < duration {
		points = append(points, reelKeyframe{TimeS: reelRound3(t), Offset: offset})
		offset += int64(rate(t) * gop)
		t += gop
	}
	return &reelContainerIndex{
		Container:  container,
		FileSize:   offset + 60_000 + 10_000_000_000,
		DurationS:  duration,
		Keyframes:  points,
		Chapters:   chapters,
		HeadEnd:    headEnd,
		IndexRange: &indexRange,
	}
}

func TestReelPickerBitratePeakInsideRegionWins(t *testing.T) {
	idx := reelTestIndex(6000, func(ts float64) float64 {
		if ts >= 2000 && ts < 2100 {
			return 2_000_000
		}
		return 1_000_000
	}, 2.0, nil, "matroska")
	pick := pickReelSegment(idx, "movie", nil, nil)
	if pick == nil {
		t.Fatal("pick nil")
	}
	if pick.Method != "bitrate" {
		t.Fatalf("method=%s", pick.Method)
	}
	if pick.StartS < 1985 || pick.StartS > 2060 {
		t.Fatalf("start=%v", pick.StartS)
	}
	if pick.Score <= 1+reelSpread {
		t.Fatalf("score=%v", pick.Score)
	}
	if d := pick.EndS - pick.StartS; d < reelMinS || d > reelMaxS {
		t.Fatalf("duration=%v", d)
	}
}

func TestReelPickerClimaxNeverPickedForMovies(t *testing.T) {
	idx := reelTestIndex(6000, func(ts float64) float64 {
		switch {
		case ts >= 5400 && ts < 5500:
			return 3_000_000
		case ts >= 1000 && ts < 1100:
			return 1_500_000
		default:
			return 1_000_000
		}
	}, 2.0, nil, "matroska")
	pick := pickReelSegment(idx, "movie", nil, nil)
	if pick == nil {
		t.Fatal("pick nil")
	}
	if pick.StartS > 6000*0.75 {
		t.Fatalf("start=%v", pick.StartS)
	}
	if pick.StartS < 985 || pick.StartS > 1060 {
		t.Fatalf("start=%v", pick.StartS)
	}
}

func TestReelPickerEpisodeRegionSkipsOpeningEnding(t *testing.T) {
	idx := reelTestIndex(2400, func(ts float64) float64 {
		switch {
		case ts < 120:
			return 3_000_000
		case ts >= 1200 && ts < 1260:
			return 1_300_000
		default:
			return 1_000_000
		}
	}, 2.0, nil, "matroska")
	pick := pickReelSegment(idx, "episode", nil, nil)
	if pick == nil {
		t.Fatal("pick nil")
	}
	if pick.StartS < 2400*0.10 {
		t.Fatalf("start=%v", pick.StartS)
	}
	if pick.StartS < 1185 || pick.StartS > 1230 {
		t.Fatalf("start=%v", pick.StartS)
	}
}

func TestReelPickerFlatBitrateFallsBackToChapter(t *testing.T) {
	chapters := []reelChapter{{TimeS: 0}, {TimeS: 600}, {TimeS: 1000}, {TimeS: 1800}}
	idx := reelTestIndex(3600, nil, 2.0, chapters, "matroska")
	pick := pickReelSegment(idx, "episode", nil, nil)
	if pick == nil {
		t.Fatal("pick nil")
	}
	if pick.Method != "chapter" || pick.StartS != 1000.0 {
		t.Fatalf("pick=%+v", pick)
	}
}

func TestReelPickerFlatBitrateWithoutChaptersUsesPosition(t *testing.T) {
	idx := reelTestIndex(3600, nil, 2.0, nil, "matroska")
	pick := pickReelSegment(idx, "episode", nil, nil)
	if pick == nil {
		t.Fatal("pick nil")
	}
	if pick.Method != "position" || pick.StartS < 1160 || pick.StartS > 1200 {
		t.Fatalf("pick=%+v", pick)
	}
}

func TestReelPickerStartAndEndLandInDialogueGap(t *testing.T) {
	idx := reelTestIndex(6000, func(ts float64) float64 {
		if ts >= 2040 && ts < 2100 {
			return 2_000_000
		}
		return 1_000_000
	}, 2.0, nil, "matroska")
	speech := make([]float64, 0)
	for ts := 1900; ts < 2200; ts += 2 {
		if (ts >= 2050 && ts < 2062) || (ts >= 2090 && ts < 2102) {
			continue
		}
		speech = append(speech, float64(ts))
	}
	pick := pickReelSegment(idx, "movie", speech, nil)
	if pick == nil {
		t.Fatal("pick nil")
	}
	if !(pick.StartS >= 2048+3 && pick.StartS < 2062) {
		t.Fatalf("start=%v", pick.StartS)
	}
	if !(pick.EndS >= 2088+3 && pick.EndS < 2102) {
		t.Fatalf("end=%v", pick.EndS)
	}
}

func TestReelPickerPrefetchRanges(t *testing.T) {
	idx := reelTestIndex(6000, func(ts float64) float64 {
		if ts >= 2000 && ts < 2100 {
			return 2_000_000
		}
		return 1_000_000
	}, 2.0, nil, "matroska")
	pick := pickReelSegment(idx, "movie", nil, nil)
	if pick == nil {
		t.Fatal("pick nil")
	}
	ranges := map[string]reelByteRange{}
	for _, r := range pick.Prefetch {
		ranges[r.Purpose] = r
	}
	head := ranges["head"]
	if head.Offset != 0 || head.Length != 4096 {
		t.Fatalf("head=%+v", head)
	}
	ir := ranges["index"]
	if ir.Offset != 10_000_000_000 || ir.Length != 50_000 {
		t.Fatalf("index=%+v", ir)
	}
	var startPoint *reelKeyframe
	for i := range idx.Keyframes {
		if idx.Keyframes[i].TimeS == pick.StartS {
			startPoint = &idx.Keyframes[i]
			break
		}
	}
	if startPoint == nil {
		t.Fatalf("no keyframe at start %v", pick.StartS)
	}
	start := ranges["start"]
	if start.Offset != startPoint.Offset {
		t.Fatalf("start offset=%d want %d", start.Offset, startPoint.Offset)
	}
	wantLen := float64(8_000_000 + (1 << 20))
	if math.Abs(float64(start.Length)-wantLen)/wantLen > 0.01 {
		t.Fatalf("start length=%d want ~%v", start.Length, wantLen)
	}
}

func TestReelPickerLongGOPPrefetchInterpolates(t *testing.T) {
	idx := reelTestIndex(6000, func(ts float64) float64 {
		if ts >= 2000 && ts < 2100 {
			return 2_000_000
		}
		return 1_000_000
	}, 10.0, nil, "matroska")
	pick := pickReelSegment(idx, "movie", nil, nil)
	if pick == nil {
		t.Fatal("pick nil")
	}
	var start *reelByteRange
	for i := range pick.Prefetch {
		if pick.Prefetch[i].Purpose == "start" {
			start = &pick.Prefetch[i]
		}
	}
	if start == nil {
		t.Fatal("no start range")
	}
	pos := -1
	for i, k := range idx.Keyframes {
		if k.TimeS == pick.StartS {
			pos = i
			break
		}
	}
	if pos < 0 || pos+1 >= len(idx.Keyframes) {
		t.Fatalf("start keyframe pos=%d", pos)
	}
	gopBytes := idx.Keyframes[pos+1].Offset - idx.Keyframes[pos].Offset
	want := 0.4*float64(gopBytes) + float64(1<<20)
	if math.Abs(float64(start.Length)-want)/want > 0.01 {
		t.Fatalf("start length=%d want ~%v", start.Length, want)
	}
	if start.Length >= gopBytes {
		t.Fatalf("length=%d gop=%d", start.Length, gopBytes)
	}
}

func TestReelPickerMP4StartRangeReachesBack(t *testing.T) {
	idx := reelTestIndex(6000, func(ts float64) float64 {
		if ts >= 2000 && ts < 2100 {
			return 2_000_000
		}
		return 1_000_000
	}, 2.0, nil, "mp4")
	pick := pickReelSegment(idx, "movie", nil, nil)
	if pick == nil {
		t.Fatal("pick nil")
	}
	var start *reelByteRange
	for i := range pick.Prefetch {
		if pick.Prefetch[i].Purpose == "start" {
			start = &pick.Prefetch[i]
		}
	}
	if start == nil {
		t.Fatal("no start range")
	}
	var startPoint reelKeyframe
	for _, k := range idx.Keyframes {
		if k.TimeS == pick.StartS {
			startPoint = k
			break
		}
	}
	if start.Offset >= startPoint.Offset {
		t.Fatalf("mp4 start offset=%d keyframe=%d", start.Offset, startPoint.Offset)
	}
}

func TestReelPickerIndexInsideHeadNotFetchedTwice(t *testing.T) {
	idx := reelTestIndex(6000, nil, 2.0, nil, "matroska")
	idx.IndexRange = nil
	pick := pickReelSegment(idx, "movie", nil, nil)
	if pick == nil {
		t.Fatal("pick nil")
	}
	purposes := make([]string, 0, len(pick.Prefetch))
	for _, r := range pick.Prefetch {
		purposes = append(purposes, r.Purpose)
	}
	if len(purposes) != 2 || purposes[0] != "head" || purposes[1] != "start" {
		t.Fatalf("purposes=%v", purposes)
	}
}

func TestReelPickerTooShortAndShortClip(t *testing.T) {
	short := reelTestIndex(20, nil, 2.0, nil, "matroska")
	if pickReelSegment(short, "movie", nil, nil) != nil {
		t.Fatal("expected nil for too-short index")
	}
	clip := reelTestIndex(80, nil, 2.0, nil, "matroska")
	pick := pickReelSegment(clip, "episode", nil, nil)
	if pick == nil {
		t.Fatal("short clip pick nil")
	}
	if pick.StartS < 0 || pick.EndS > 80 {
		t.Fatalf("pick=%+v", pick)
	}
}

func TestReelReanchorPickKeepsMethod(t *testing.T) {
	idx := reelTestIndex(6000, nil, 2.0, nil, "matroska")
	pick := &reelSegmentPick{StartS: 100, EndS: 145, Method: "chapter", Score: 0}
	next := reanchorReelPick(idx, pick, 200, nil, nil)
	if next.Method != "chapter" || next.StartS != 200 || next.EndS != 245 {
		t.Fatalf("reanchor=%+v", next)
	}
}
