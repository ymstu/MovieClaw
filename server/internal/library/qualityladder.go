package library

import (
	"encoding/json"
	"strings"
)

// Quality ladder: the resolution / source / HDR / codec ordering that decides
// which duplicate copy is the best one to keep. Ported from
// movieclaw_matcher.decision (see docs/design/quality-upgrade.md §2/§14).
//
// Tri-state rule: a dimension nobody probed never counts as "worst". It drops
// out of the comparison (compareLadderAt) and out of the ranking vector
// (usableVectors), so a file whose source was not detected never loses to one
// that has it. Unknown is neither "known" nor "lowest".

const (
	// discSource is the structural "complete disc" media source (BDMV /
	// VIDEO_TS / ISO). Only the ledger container writes it, never name parsing.
	discSource = "Disc"
	// discTier sits above remux: a disc is what a remux was stripped from.
	discTier = 6
	// remuxTier is the remux tier; remux is a container, not a source.
	remuxTier = 5
	// userLowestSource is the "unknown, treat as lowest" manual annotation.
	userLowestSource = "user-lowest"
)

// defaultResolutionLadder is used when the rule set configures no resolutions.
var defaultResolutionLadder = []string{"4320p", "2160p", "1440p", "1080p", "720p", "576p", "480p"}

// sourceTiers maps a case-folded media source to its tier. Absent = unknown.
var sourceTiers = map[string]int{
	strings.ToLower(discSource): discTier,
	"remux":                     remuxTier,
	"uhd blu-ray":               4,
	"blu-ray":                   4,
	"hd-dvd":                    4,
	"web-dl":                    3,
	"webrip":                    2,
	"bdrip":                     2,
	"hdrip":                     2,
	"dvdrip":                    2,
	"hdtv":                      1,
	"hdtvrip":                   1,
	"tvrip":                     1,
	"dvd":                       1,
	userLowestSource:            0,
}

// mediaSourceChoiceTiers maps the rule set's media_sources values to tiers.
var mediaSourceChoiceTiers = map[string]int{
	"remux": remuxTier, "blu-ray": 4, "web-dl": 3, "rip": 2, "tv": 1,
}

// hdrDomain is the accepted HDR vocabulary, highest first.
var hdrDomain = []string{"DV", "HDR10+", "HDR10", "HLG", "SDR"}

// hdrImplies expands a format to the formats it can be played as.
var hdrImplies = map[string][]string{"DV": {"HDR10"}, "HDR10+": {"HDR10"}}

// videoCodecFamilies collapses codec spellings onto one ladder rung.
var videoCodecFamilies = map[string]string{
	"x265": "h265", "h.265": "h265", "hevc": "h265", "h265": "h265",
	"x264": "h264", "h.264": "h264", "avc": "h264", "h264": "h264",
	"av1": "av1",
}

// ladderDimensions is the accepted upgrade_ladder vocabulary.
var ladderDimensions = map[string]bool{
	"resolution": true, "source": true, "hdr": true, "video_codec": true, "platform": true,
}

// defaultLadder is the fallback dimension order (quality-upgrade.md §2).
var defaultLadder = []string{"resolution", "source"}

// RuleSpec is the lenient Go view of the rule_set.spec JSON column. Only the
// fields the duplicate engine consumes are read; unknown values are dropped
// instead of failing the whole rule set (same tolerance as the Python reader).
type RuleSpec struct {
	Resolutions   []string
	MediaSources  []string
	VideoCodecs   []string
	HDRLevels     []string
	Platforms     []string
	UpgradeLadder []string
	// KeepOld is upgrade_keep_old: keep the old version next to the new one.
	KeepOld bool
}

// parseRuleSpec reads rule_set.spec. A malformed or empty spec degrades to the
// neutral defaults, exactly like RuleSetSpec.model_validate failing in Python.
func parseRuleSpec(raw string) RuleSpec {
	var doc map[string]any
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &doc) != nil {
		return RuleSpec{UpgradeLadder: defaultLadder}
	}
	spec := RuleSpec{
		Resolutions:   stringList(doc["resolutions"]),
		MediaSources:  stringList(doc["media_sources"]),
		VideoCodecs:   stringList(doc["video_codecs"]),
		Platforms:     stringList(doc["platforms"]),
		UpgradeLadder: normalizeLadder(stringList(doc["upgrade_ladder"])),
		KeepOld:       boolValue(doc["upgrade_keep_old"]),
	}
	spec.HDRLevels = normalizeHDRLevels(stringList(doc["hdr_levels"]))
	return spec
}

func stringList(value any) []string {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func boolValue(value any) bool {
	b, _ := value.(bool)
	return b
}

// normalizeLadder drops unknown and repeated dimensions, falling back to the
// default pair when nothing survives (an empty ladder would stop every
// comparison).
func normalizeLadder(dims []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(dims))
	for _, dim := range dims {
		if !ladderDimensions[dim] || seen[dim] {
			continue
		}
		seen[dim] = true
		out = append(out, dim)
	}
	if len(out) == 0 {
		return defaultLadder
	}
	return out
}

// canonicalHDR normalizes one HDR tag to the vocabulary spelling.
func canonicalHDR(value string) string {
	upper := strings.ToUpper(strings.TrimSpace(value))
	switch upper {
	case "HDR":
		return "HDR10"
	case "DOLBY VISION":
		return "DV"
	}
	return upper
}

// normalizeHDRLevels keeps the values inside the vocabulary, order preserved.
func normalizeHDRLevels(values []string) []string {
	known := map[string]string{}
	for _, level := range hdrDomain {
		known[strings.ToLower(level)] = level
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		canon, ok := known[strings.ToLower(canonicalHDR(value))]
		if !ok {
			continue
		}
		dup := false
		for _, existing := range out {
			if existing == canon {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, canon)
		}
	}
	return out
}

// effectiveLadder returns the dimensions that actually participate: a
// dimension whose preference list is empty is skipped, not treated as unknown
// (that would truncate the whole ladder). resolution and source always apply.
func (s RuleSpec) effectiveLadder() []string {
	dims := make([]string, 0, len(s.UpgradeLadder))
	for _, dim := range s.UpgradeLadder {
		switch dim {
		case "hdr":
			if len(s.HDRLevels) == 0 {
				continue
			}
		case "video_codec":
			if len(s.VideoCodecs) == 0 {
				continue
			}
		case "platform":
			if len(s.Platforms) == 0 {
				continue
			}
		}
		dims = append(dims, dim)
	}
	if len(dims) == 0 {
		return defaultLadder
	}
	return dims
}

// sourceTier maps a media source to its tier; unknown returns false so the
// caller treats it as incomparable instead of lowest.
func sourceTier(mediaSource string) (int, bool) {
	if strings.TrimSpace(mediaSource) == "" {
		return 0, false
	}
	tier, ok := sourceTiers[strings.ToLower(mediaSource)]
	return tier, ok
}

// mediaSourceRank is the source rung (higher is better). Unknown, or a source
// outside the configured whitelist, is incomparable (false).
func mediaSourceRank(mediaSource string, spec RuleSpec) (int, bool) {
	tier, ok := sourceTier(mediaSource)
	if !ok {
		return 0, false
	}
	if len(spec.MediaSources) == 0 {
		return tier, true
	}
	if tier == 0 {
		return 0, true
	}
	if tier == discTier {
		return len(spec.MediaSources) + 1, true
	}
	ladder := make([]int, 0, len(spec.MediaSources))
	for _, value := range spec.MediaSources {
		choice, ok := mediaSourceChoiceTiers[value]
		if !ok {
			continue
		}
		ladder = append(ladder, choice)
	}
	for i, choice := range ladder {
		if choice == tier {
			return len(ladder) - i, true
		}
	}
	return 0, false
}

// resolutionRank is the resolution rung; a resolution outside the preference
// order is incomparable.
func resolutionRank(resolution string, spec RuleSpec) (int, bool) {
	if strings.TrimSpace(resolution) == "" {
		return 0, false
	}
	ladder := spec.Resolutions
	if len(ladder) == 0 {
		ladder = defaultResolutionLadder
	}
	key := strings.ToLower(resolution)
	for i, value := range ladder {
		if strings.ToLower(value) == key {
			return len(ladder) - i, true
		}
	}
	return 0, false
}

// codecFamily collapses a codec spelling onto its family.
func codecFamily(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	key := strings.ToLower(value)
	if family, ok := videoCodecFamilies[key]; ok {
		return family
	}
	return key
}

// codecLadder deduplicates the configured codecs by family.
func codecLadder(spec RuleSpec) []string {
	ladder := make([]string, 0, len(spec.VideoCodecs))
	for _, value := range spec.VideoCodecs {
		family := codecFamily(value)
		if family == "" {
			continue
		}
		dup := false
		for _, existing := range ladder {
			if existing == family {
				dup = true
				break
			}
		}
		if !dup {
			ladder = append(ladder, family)
		}
	}
	return ladder
}

// rankIn returns the rung of value in ladder (higher is better); a value that
// is absent from the ladder is incomparable.
func rankIn(ladder []string, value string) (int, bool) {
	if strings.TrimSpace(value) == "" {
		return 0, false
	}
	for i, entry := range ladder {
		if entry == value {
			return len(ladder) - i, true
		}
	}
	return 0, false
}

// hdrRanks returns the rungs the file can be played as, expanding the
// implication table only for formats the user already accepts.
func hdrRanks(hdr string, spec RuleSpec) []int {
	if len(spec.HDRLevels) == 0 {
		return nil
	}
	values := map[string]bool{}
	if strings.TrimSpace(hdr) == "" {
		values["SDR"] = true
	} else {
		values[canonicalHDR(hdr)] = true
	}
	accepted := map[string]bool{}
	for _, level := range spec.HDRLevels {
		accepted[strings.ToUpper(level)] = true
	}
	for value := range values {
		if !accepted[value] {
			continue
		}
		for _, implied := range hdrImplies[value] {
			values[implied] = true
		}
	}
	out := make([]int, 0, len(values))
	for value := range values {
		if rank, ok := rankIn(spec.HDRLevels, value); ok {
			out = append(out, rank)
		}
	}
	return out
}

// ladderVector is one file's rung per effective dimension; nil means the
// dimension is unknown for this file (incomparable, never "lowest").
func ladderVector(file ladderInput, spec RuleSpec) []*int {
	dims := spec.effectiveLadder()
	out := make([]*int, 0, len(dims))
	for _, dim := range dims {
		out = append(out, dimensionRank(file, dim, spec))
	}
	return out
}

// ladderInput is the ledger projection the ladder compares.
type ladderInput struct {
	Resolution  string
	MediaSource string
	HDR         string
	VideoCodec  string
}

func dimensionRank(file ladderInput, dim string, spec RuleSpec) *int {
	switch dim {
	case "resolution":
		if rank, ok := resolutionRank(file.Resolution, spec); ok {
			return &rank
		}
	case "source":
		if rank, ok := mediaSourceRank(file.MediaSource, spec); ok {
			return &rank
		}
	case "hdr":
		ranks := hdrRanks(file.HDR, spec)
		if len(ranks) > 0 {
			best := ranks[0]
			for _, rank := range ranks[1:] {
				if rank > best {
					best = rank
				}
			}
			return &best
		}
	case "video_codec":
		if rank, ok := rankIn(codecLadder(spec), codecFamily(file.VideoCodec)); ok {
			return &rank
		}
	case "platform":
		// The ledger has no platform column (platforms come from release-name
		// parsing, which Go does not do), so this rung is always unknown and
		// therefore never orders anything.
		return nil
	}
	return nil
}

// compareLadderAt compares two vectors lexicographically. It returns the
// result (1 = left better, -1 = right better, 0 = equal on every rung), the
// index that decided it (len(left) when nothing did), and whether the two are
// comparable at all. A rung both sides leave unknown is a tie and the
// comparison continues; a rung only one side knows is incomparable.
func compareLadderAt(left, right []*int) (result, index int, comparable bool) {
	width := len(left)
	if len(right) < width {
		width = len(right)
	}
	for i := 0; i < width; i++ {
		a, b := left[i], right[i]
		if a == nil && b == nil {
			continue
		}
		if a == nil || b == nil {
			return 0, i, false
		}
		if *a != *b {
			if *a > *b {
				return 1, i, true
			}
			return -1, i, true
		}
	}
	return 0, width, true
}

// usableVectors trims every vector to the rungs that *every* file in the unit
// detected, and reports whether anything was trimmed because only one side had
// it. That single-sided rung is what makes a unit "incomplete specifications":
// the ladder was compared with a rung missing, so the verdict is not strong
// enough for batch cleanup.
func usableVectors(vectors map[int64][]*int) (map[int64][]int, bool) {
	trimmed := map[int64][]int{}
	if len(vectors) == 0 {
		return trimmed, false
	}
	width := 0
	for _, vector := range vectors {
		width = len(vector)
		break
	}
	usable := make([]int, 0, width)
	partial := false
	for i := 0; i < width; i++ {
		all, some := true, false
		for _, vector := range vectors {
			if i >= len(vector) || vector[i] == nil {
				all = false
				continue
			}
			some = true
		}
		switch {
		case all:
			usable = append(usable, i)
		case some:
			partial = true
		}
	}
	for id, vector := range vectors {
		kept := make([]int, 0, len(usable))
		for _, i := range usable {
			kept = append(kept, *vector[i])
		}
		trimmed[id] = kept
	}
	return trimmed, partial
}

// compareIntVectors orders two already-trimmed vectors (higher wins).
func compareIntVectors(left, right []int) int {
	width := len(left)
	if len(right) < width {
		width = len(right)
	}
	for i := 0; i < width; i++ {
		if left[i] != right[i] {
			if left[i] > right[i] {
				return 1
			}
			return -1
		}
	}
	switch {
	case len(left) > len(right):
		return 1
	case len(left) < len(right):
		return -1
	}
	return 0
}
