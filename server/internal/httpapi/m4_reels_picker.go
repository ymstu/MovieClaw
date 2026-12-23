package httpapi

import (
	"math"
	"sort"
)

// Reels segment picker: pure functions ported from
// movieclaw_api.services.reels.picker. Times are seconds on the original
// file timeline; byte ranges are absolute file offsets.

const (
	reelTargetS     = 45.0
	reelMinS        = 30.0
	reelMaxS        = 60.0
	reelWindowStepS = 5.0
	reelSpread      = 0.08
)

type reelByteRange struct {
	Offset  int64
	Length  int64
	Purpose string
}

type reelSegmentPick struct {
	StartS   float64
	EndS     float64
	Method   string
	Score    float64
	Prefetch []reelByteRange
}

func reelRound3(v float64) float64 {
	return math.RoundToEven(v*1000) / 1000
}

func reelBisectLeft(times []float64, x float64) int {
	return sort.Search(len(times), func(i int) bool { return times[i] >= x })
}

func reelBisectRight(times []float64, x float64) int {
	return sort.Search(len(times), func(i int) bool { return times[i] > x })
}

func reelMedian(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func pickReelSegment(index *reelContainerIndex, kind string, speechEvents []float64, durationS *float64) *reelSegmentPick {
	duration := index.DurationS
	if duration == 0 && durationS != nil {
		duration = *durationS
	}
	if duration < reelMinS+5 {
		return nil
	}
	times := make([]float64, 0, len(index.Keyframes))
	if len(index.Keyframes) >= 2 {
		for _, k := range index.Keyframes {
			times = append(times, k.TimeS)
		}
	}
	speech := make([]float64, 0, len(speechEvents))
	if len(speechEvents) > 0 {
		speech = append(speech, speechEvents...)
		sort.Float64s(speech)
	}
	loRatio, hiRatio := 0.05, 0.75
	if kind == "episode" {
		loRatio, hiRatio = 0.10, 0.80
	}
	lo, hi := duration*loRatio, duration*hiRatio
	if hi-lo < reelTargetS+5 {
		lo = 0
		hi = math.Max(0, duration-reelMinS)
	}
	latestStart := lo
	if hi-lo >= reelTargetS {
		latestStart = math.Max(lo, hi-reelTargetS)
	}
	method, score, target := reelChooseTarget(index, times, lo, latestStart)
	start := target
	if len(times) > 0 {
		start = reelSnapStart(index, times, speech, target, lo, math.Max(latestStart, lo))
	}
	end := reelChooseEnd(speech, start, duration)
	return &reelSegmentPick{
		StartS:   reelRound3(start),
		EndS:     reelRound3(end),
		Method:   method,
		Score:    reelRound3(score),
		Prefetch: reelPrefetchRanges(index, times, start),
	}
}

func reanchorReelPick(index *reelContainerIndex, pick *reelSegmentPick, startS float64, speechEvents []float64, durationS *float64) *reelSegmentPick {
	duration := index.DurationS
	if duration == 0 && durationS != nil {
		duration = *durationS
	}
	times := make([]float64, 0, len(index.Keyframes))
	for _, k := range index.Keyframes {
		times = append(times, k.TimeS)
	}
	speech := make([]float64, 0, len(speechEvents))
	if len(speechEvents) > 0 {
		speech = append(speech, speechEvents...)
		sort.Float64s(speech)
	}
	return &reelSegmentPick{
		StartS:   reelRound3(startS),
		EndS:     reelRound3(reelChooseEnd(speech, startS, duration)),
		Method:   pick.Method,
		Score:    pick.Score,
		Prefetch: reelPrefetchRanges(index, times, startS),
	}
}

func reelPrefetchFor(index *reelContainerIndex, startS float64) []reelByteRange {
	times := make([]float64, 0, len(index.Keyframes))
	for _, k := range index.Keyframes {
		times = append(times, k.TimeS)
	}
	return reelPrefetchRanges(index, times, startS)
}

func reelWindowRate(index *reelContainerIndex, times []float64, start, length float64) float64 {
	i := reelBisectLeft(times, start)
	j := reelBisectLeft(times, start+length)
	if j >= len(times) {
		j = len(times) - 1
	}
	if i >= j || i < 0 || j < 0 || i >= len(index.Keyframes) || j >= len(index.Keyframes) {
		return 0
	}
	k1, k2 := index.Keyframes[i], index.Keyframes[j]
	span := k2.TimeS - k1.TimeS
	if span <= 0 || k2.Offset <= k1.Offset {
		return 0
	}
	return float64(k2.Offset-k1.Offset) / span
}

func reelChooseTarget(index *reelContainerIndex, times []float64, lo, latestStart float64) (string, float64, float64) {
	type window struct {
		start float64
		rate  float64
	}
	windows := make([]window, 0)
	for s := lo; s <= latestStart+1e-6; s += reelWindowStepS {
		rate := reelWindowRate(index, times, s, reelTargetS)
		if rate > 0 {
			windows = append(windows, window{s, rate})
		}
	}
	if len(windows) > 0 {
		rates := make([]float64, 0, len(windows))
		for _, w := range windows {
			rates = append(rates, w.rate)
		}
		mid := reelMedian(rates)
		best := windows[0]
		for _, w := range windows[1:] {
			if w.rate > best.rate {
				best = w
			}
		}
		if mid > 0 && (best.rate-mid)/mid >= reelSpread {
			return "bitrate", best.rate / mid, best.start
		}
	}
	anchor := lo + (latestStart-lo)/3
	var inRegion []float64
	for _, c := range index.Chapters {
		if c.TimeS >= lo && c.TimeS <= latestStart {
			inRegion = append(inRegion, c.TimeS)
		}
	}
	if len(inRegion) > 0 {
		best := inRegion[0]
		bestDist := math.Abs(best - anchor)
		for _, c := range inRegion[1:] {
			if d := math.Abs(c - anchor); d < bestDist {
				best, bestDist = c, d
			}
		}
		return "chapter", 0, best
	}
	return "position", 0, anchor
}

func reelIsQuiet(speech []float64, t float64) bool {
	if len(speech) == 0 {
		return true
	}
	i := reelBisectRight(speech, t) - 1
	if i < 0 {
		return true
	}
	prev := speech[i]
	nxt := math.Inf(1)
	if i+1 < len(speech) {
		nxt = speech[i+1]
	}
	return t-prev >= math.Min(3.0, nxt-prev)
}

func reelSilenceBefore(speech []float64, t float64) float64 {
	i := reelBisectRight(speech, t) - 1
	if i >= 0 {
		return t - speech[i]
	}
	return math.Inf(1)
}

func reelSnapStart(index *reelContainerIndex, times []float64, speech []float64, target, lo, hi float64) float64 {
	windowLo := math.Max(lo, target-15)
	windowHi := math.Min(hi, target+10)
	start := reelBisectLeft(times, windowLo)
	end := reelBisectRight(times, windowHi)
	candidates := append([]float64(nil), times[start:end]...)
	if len(candidates) == 0 {
		i := reelBisectRight(times, target) - 1
		if i < 0 {
			i = 0
		}
		if i >= len(times) {
			i = len(times) - 1
		}
		return times[i]
	}
	var chapters []float64
	for _, c := range index.Chapters {
		if c.TimeS >= target-20 && c.TimeS <= target+10 && c.TimeS >= lo && c.TimeS <= hi {
			chapters = append(chapters, c.TimeS)
		}
	}
	if len(chapters) > 0 {
		chapter := chapters[0]
		bestDist := math.Abs(chapter - target)
		for _, c := range chapters[1:] {
			if d := math.Abs(c - target); d < bestDist {
				chapter, bestDist = c, d
			}
		}
		i := reelBisectRight(times, chapter+0.05) - 1
		if i >= 0 && times[i] >= windowLo-20 {
			return times[i]
		}
	}
	quiet := make([]float64, 0)
	for _, t := range candidates {
		if reelIsQuiet(speech, t) {
			quiet = append(quiet, t)
		}
	}
	if len(quiet) == 0 && len(speech) > 0 {
		wideLo := math.Max(lo, target-25)
		wideHi := math.Min(hi, target+25)
		ws := reelBisectLeft(times, wideLo)
		we := reelBisectRight(times, wideHi)
		for _, t := range times[ws:we] {
			if reelIsQuiet(speech, t) {
				quiet = append(quiet, t)
			}
		}
	}
	if len(quiet) > 0 {
		best := quiet[0]
		bestDist := math.Abs(best - target)
		for _, t := range quiet[1:] {
			if d := math.Abs(t - target); d < bestDist {
				best, bestDist = t, d
			}
		}
		return best
	}
	if len(speech) > 0 {
		best := candidates[0]
		bestSilence := reelSilenceBefore(speech, best)
		bestDist := math.Abs(best - target)
		for _, t := range candidates[1:] {
			sil := reelSilenceBefore(speech, t)
			dist := math.Abs(t - target)
			if sil > bestSilence || (sil == bestSilence && dist < bestDist) {
				best, bestSilence, bestDist = t, sil, dist
			}
		}
		return best
	}
	best := candidates[0]
	bestDist := math.Abs(best - target)
	for _, t := range candidates[1:] {
		if d := math.Abs(t - target); d < bestDist {
			best, bestDist = t, d
		}
	}
	return best
}

func reelChooseEnd(speech []float64, start, duration float64) float64 {
	earliest := start + reelMinS
	latest := math.Min(start+reelMaxS, duration-1)
	goal := math.Min(start+reelTargetS, latest)
	if latest <= earliest {
		return math.Max(start+1, latest)
	}
	if len(speech) == 0 {
		return goal
	}
	steps := int((latest-earliest)/0.5) + 1
	candidates := make([]float64, 0, steps)
	for i := 0; i < steps; i++ {
		candidates = append(candidates, earliest+float64(i)*0.5)
	}
	var quiet []float64
	for _, t := range candidates {
		if reelIsQuiet(speech, t) {
			quiet = append(quiet, t)
		}
	}
	if len(quiet) > 0 {
		best := quiet[0]
		bestDist := math.Abs(best - goal)
		for _, t := range quiet[1:] {
			if d := math.Abs(t - goal); d < bestDist {
				best, bestDist = t, d
			}
		}
		return best
	}
	best := candidates[0]
	bestSilence := reelSilenceBefore(speech, best)
	bestDist := math.Abs(best - goal)
	for _, t := range candidates[1:] {
		sil := reelSilenceBefore(speech, t)
		dist := math.Abs(t - goal)
		if sil > bestSilence || (sil == bestSilence && dist < bestDist) {
			best, bestSilence, bestDist = t, sil, dist
		}
	}
	return best
}

func reelPrefetchRanges(index *reelContainerIndex, times []float64, start float64) []reelByteRange {
	if (index.Container != "matroska" && index.Container != "mp4") || len(times) == 0 {
		return []reelByteRange{}
	}
	const (
		headCap       = 32 << 20
		indexCap      = 64 << 20
		startCap      = 64 << 20
		startFallback = 8 << 20
		margin        = 1 << 20
	)
	ranges := make([]reelByteRange, 0, 3)
	head := index.HeadEnd
	if head > headCap {
		head = headCap
	}
	if head > index.FileSize {
		head = index.FileSize
	}
	if head > 0 {
		ranges = append(ranges, reelByteRange{Offset: 0, Length: head, Purpose: "head"})
	}
	if index.IndexRange != nil {
		begin, end := index.IndexRange[0], index.IndexRange[1]
		length := end - begin
		if length > indexCap {
			length = indexCap
		}
		ranges = append(ranges, reelByteRange{Offset: begin, Length: length, Purpose: "index"})
	}
	i := reelBisectRight(times, start+1e-3) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(index.Keyframes) {
		i = len(index.Keyframes) - 1
	}
	begin := index.Keyframes[i].Offset
	if index.Container == "mp4" {
		rate := reelWindowRate(index, times, math.Max(0, start-5), 10)
		trim := rate
		if trim > 2<<20 {
			trim = 2 << 20
		}
		if trim > 0 {
			begin -= int64(trim)
			if begin < 0 {
				begin = 0
			}
		}
	}
	goal := start + 4.0
	j := reelBisectLeft(times, goal)
	var length int64
	if j > 0 && j < len(times) {
		k0, k1 := index.Keyframes[j-1], index.Keyframes[j]
		span := k1.TimeS - k0.TimeS
		fraction := 1.0
		if span > 0 {
			fraction = (goal - k0.TimeS) / span
		}
		if fraction < 0 {
			fraction = 0
		}
		if fraction > 1 {
			fraction = 1
		}
		endOffset := k0.Offset + int64(float64(k1.Offset-k0.Offset)*fraction)
		length = endOffset - begin + margin
	} else {
		length = startFallback
	}
	if length <= margin {
		length = startFallback
	}
	if length > startCap {
		length = startCap
	}
	if remaining := index.FileSize - begin; length > remaining {
		length = remaining
	}
	if length > 0 {
		ranges = append(ranges, reelByteRange{Offset: begin, Length: length, Purpose: "start"})
	}
	return ranges
}
