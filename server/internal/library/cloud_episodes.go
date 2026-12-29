package library

import (
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	cloudStandaloneEpisodeRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:ep|e)[\s._-]?(\d{1,3})(?:[^a-z0-9]|$)`)
	cloudDashEpisodeRe       = regexp.MustCompile(`(?:^|\s-\s)(\d{1,3})(?:\s*[\[\(]|$)`)
	cloudLeadingEpisodeRe    = regexp.MustCompile(`(?i)^(\d{1,3})(?:\s*-\s*|\s+)(?:4k|8k|\d{3,4}p)(?:[^a-z0-9]|$)`)
	cloudNumericStemRe       = regexp.MustCompile(`^\d{1,3}$`)
)

func cloudStandaloneEpisode(stem string) int {
	if m := cloudStandaloneEpisodeRe.FindStringSubmatch(stem); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	if m := cloudDashEpisodeRe.FindStringSubmatch(stem); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	if m := cloudLeadingEpisodeRe.FindStringSubmatch(strings.TrimSpace(stem)); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	if cloudNumericStemRe.MatchString(strings.TrimSpace(stem)) {
		if n, err := strconv.Atoi(strings.TrimSpace(stem)); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func cloudSeasonFromPath(dir string) (int, bool) {
	for _, seg := range strings.Split(dir, "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if m := scanSeasonDir.FindStringSubmatch(seg); m != nil {
			for _, g := range m[1:] {
				if g == "" {
					continue
				}
				if n, err := strconv.Atoi(g); err == nil && n >= 0 {
					return n, true
				}
			}
		}
		if m := packSeasonRe.FindStringSubmatch(seg); m != nil {
			for _, g := range m[1:] {
				if g == "" {
					continue
				}
				if n, err := strconv.Atoi(g); err == nil && n >= 0 {
					return n, true
				}
			}
		}
	}
	return 0, false
}

// cloudEpisodeMarker extracts (season, episode) from one cloud video path.
// Season is -1 when the path carries no season marker.
func cloudEpisodeMarker(raw string) (int, int, bool) {
	p := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return 0, 0, false
	}
	parts := strings.Split(p, "/")
	name := parts[len(parts)-1]
	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".strm" || !scanVideoExts[ext] {
		return 0, 0, false
	}
	if strings.Contains(strings.ToLower(name), "sample") {
		return 0, 0, false
	}
	for _, seg := range parts[:len(parts)-1] {
		if seg != "" && scanSkipDir(seg, "tv") {
			return 0, 0, false
		}
	}
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	parsed := parseMediaText(stem, time.Now().UTC().Year())
	episode := parsed.Episode
	if episode <= 0 {
		episode = cloudStandaloneEpisode(stem)
	}
	if episode <= 0 {
		return 0, 0, false
	}
	season := parsed.Season
	explicitSeason := scanEpisodeSE.MatchString(stem) || scanEpisodeX.MatchString(stem)
	if !explicitSeason && len(parts) > 1 {
		if s, ok := cloudSeasonFromPath(strings.Join(parts[:len(parts)-1], "/")); ok {
			season, explicitSeason = s, true
		}
	}
	if !explicitSeason {
		season = -1
	}
	return season, episode, true
}

// CloudPathNumericEpisode extracts an episode number from cloud video names
// that use a bare number or a leading number followed by a quality marker
// (for example "01.mkv" or "194 4k.mp4").
func CloudPathNumericEpisode(raw string) (int, bool) {
	p := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return 0, false
	}
	parts := strings.Split(p, "/")
	name := parts[len(parts)-1]
	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".strm" || !scanVideoExts[ext] {
		return 0, false
	}
	if strings.Contains(strings.ToLower(name), "sample") {
		return 0, false
	}
	for _, seg := range parts[:len(parts)-1] {
		if seg != "" && scanSkipDir(seg, "tv") {
			return 0, false
		}
	}
	stem := strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name)))
	if cloudNumericStemRe.MatchString(stem) {
		if n, err := strconv.Atoi(stem); err == nil && n > 0 {
			return n, true
		}
	}
	if m := cloudLeadingEpisodeRe.FindStringSubmatch(stem); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}

func sortedEpisodeSet(set map[int]bool) []int {
	out := make([]int, 0, len(set))
	for ep := range set {
		out = append(out, ep)
	}
	sort.Ints(out)
	return out
}

// DetectCloudEpisodes inspects cloud video paths and returns the season and
// sorted episode numbers for the resource. preferredSeason wins when it has
// detected episodes; a resource with a single detected season overrides it so
// default season 1 inputs still work for season packs of another season.
func DetectCloudEpisodes(paths []string, preferredSeason int) (int, []int) {
	bySeason := map[int]map[int]bool{}
	for _, p := range paths {
		season, episode, ok := cloudEpisodeMarker(p)
		if !ok {
			continue
		}
		if bySeason[season] == nil {
			bySeason[season] = map[int]bool{}
		}
		bySeason[season][episode] = true
	}
	if len(bySeason) == 0 {
		return 0, nil
	}
	known := make([]int, 0, len(bySeason))
	for season := range bySeason {
		if season >= 0 {
			known = append(known, season)
		}
	}
	sort.Ints(known)
	mergeSeasonless := func(season int, eps map[int]bool) []int {
		merged := make(map[int]bool, len(eps))
		for ep := range eps {
			merged[ep] = true
		}
		if len(known) <= 1 {
			for ep := range bySeason[-1] {
				merged[ep] = true
			}
		}
		return sortedEpisodeSet(merged)
	}
	if preferredSeason >= 0 {
		if eps := bySeason[preferredSeason]; len(eps) > 0 {
			return preferredSeason, mergeSeasonless(preferredSeason, eps)
		}
	}
	if len(known) == 1 {
		return known[0], mergeSeasonless(known[0], bySeason[known[0]])
	}
	if len(known) == 0 {
		season := preferredSeason
		if season < 0 {
			season = 1
		}
		return season, sortedEpisodeSet(bySeason[-1])
	}
	return 0, nil
}
