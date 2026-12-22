package library

import (
	"math"
	"sort"
	"strings"
)

// Image selection rules mirroring movieclaw_media/library.py (docs/design/
// metadata.md 6.3). Language tiers always win over source order: a language
// tier with candidates decides the pick, and source order only orders the
// candidates inside that tier.

func imageString(image map[string]any, key string) string {
	if image == nil {
		return ""
	}
	v, _ := image[key].(string)
	return strings.TrimSpace(v)
}

func imageInt(image map[string]any, key string) int {
	if image == nil {
		return 0
	}
	switch v := image[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

func imageFloat(image map[string]any, key string) float64 {
	if image == nil {
		return 0
	}
	switch v := image[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	}
	return 0
}

// imageSource reports the candidate's origin (Fanart candidates carry
// source="fanart"; TMDB payloads do not).
func imageSource(image map[string]any) string {
	if s := imageString(image, "source"); s != "" {
		return s
	}
	return "tmdb"
}

// weightedScore is average × log(votes+1): plain vote_average lets a single
// 10/10 vote outrank a well-known image.
func weightedScore(image map[string]any) float64 {
	return imageFloat(image, "vote_average") * math.Log(imageFloat(image, "vote_count")+1)
}

func imageScore(image map[string]any) float64 {
	if imageSource(image) == "fanart" {
		return imageFloat(image, "likes")
	}
	return weightedScore(image)
}

// sortedCandidates filters by width, falling back to the unfiltered pool when
// nothing passes (a small image beats no image).
func sortedCandidates(images []map[string]any, minWidth int, sources []string) []map[string]any {
	pool := make([]map[string]any, 0, len(images))
	for _, image := range images {
		if imageInt(image, "width") >= minWidth {
			pool = append(pool, image)
		}
	}
	if len(pool) == 0 {
		pool = append(pool, images...)
	}
	order := map[string]int{}
	for i, name := range sources {
		order[name] = i
	}
	sort.SliceStable(pool, func(i, j int) bool {
		oi, okI := order[imageSource(pool[i])]
		if !okI {
			oi = len(order)
		}
		oj, okJ := order[imageSource(pool[j])]
		if !okJ {
			oj = len(order)
		}
		if oi != oj {
			return oi < oj
		}
		return imageScore(pool[i]) > imageScore(pool[j])
	})
	return pool
}

// pickByTiers returns the best candidate of the first language tier that has
// any candidate; falls back to the overall best.
func pickByTiers(images []map[string]any, langs []string, minWidth int, sources []string) *string {
	for _, lang := range langs {
		var pool []map[string]any
		for _, image := range images {
			if imageString(image, "iso_639_1") == lang {
				pool = append(pool, image)
			}
		}
		if len(pool) > 0 {
			ranked := sortedCandidates(pool, minWidth, sources)
			if path := imageString(ranked[0], "file_path"); path != "" {
				return &path
			}
			return nil
		}
	}
	ranked := sortedCandidates(images, minWidth, sources)
	if len(ranked) == 0 {
		return nil
	}
	path := imageString(ranked[0], "file_path")
	if path == "" {
		return nil
	}
	return &path
}

// tierOrdered concatenates candidates tier by tier (each tier sorted), then
// appends the remaining languages.
func tierOrdered(images []map[string]any, langs []string, minWidth int, sources []string) []map[string]any {
	ordered := make([]map[string]any, 0, len(images))
	used := make([]bool, len(images))
	for _, lang := range langs {
		var pool []map[string]any
		var idx []int
		for i, image := range images {
			if !used[i] && imageString(image, "iso_639_1") == lang {
				pool = append(pool, image)
				idx = append(idx, i)
			}
		}
		if len(pool) == 0 {
			continue
		}
		ranked := sortedCandidates(pool, minWidth, sources)
		ordered = append(ordered, ranked...)
		rankedSet := map[string]bool{}
		for _, image := range ranked {
			rankedSet[imageString(image, "file_path")+"\x00"+imageString(image, "source")] = true
		}
		for _, i := range idx {
			if rankedSet[imageString(images[i], "file_path")+"\x00"+imageString(images[i], "source")] {
				used[i] = true
			}
		}
	}
	var rest []map[string]any
	for i, image := range images {
		if !used[i] {
			rest = append(rest, image)
		}
	}
	if len(rest) > 0 {
		ordered = append(ordered, sortedCandidates(rest, minWidth, sources)...)
	}
	return ordered
}

func imageList(m map[string]any, key string) []map[string]any {
	raw, _ := m[key].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if entry, ok := item.(map[string]any); ok {
			out = append(out, entry)
		}
	}
	return out
}

func imagesOf(data map[string]any) map[string]any {
	images, _ := data["images"].(map[string]any)
	return images
}

func pickBackdrop(data map[string]any, langs []string, minWidth int, sources []string) *string {
	images := imageList(imagesOf(data), "backdrops")
	if len(images) == 0 {
		return nil
	}
	return pickByTiers(images, langs, minWidth, sources)
}

func pickPoster(data map[string]any, langs []string, minWidth int, sources []string) *string {
	images := imageList(imagesOf(data), "posters")
	if len(images) == 0 {
		return nil
	}
	return pickByTiers(images, langs, minWidth, sources)
}

func pngLogos(images map[string]any) []map[string]any {
	var out []map[string]any
	for _, logo := range imageList(images, "logos") {
		if strings.HasSuffix(strings.ToLower(imageString(logo, "file_path")), ".png") {
			out = append(out, logo)
		}
	}
	return out
}

// pickLogo returns nil when the payload has no image set (unknown, keep the
// previous value) and "" when a logo was looked for but none fits.
func pickLogo(data map[string]any, primaryLanguage string, originalLanguage *string, langs []string, extra []map[string]any, sources []string) *string {
	images, ok := data["images"].(map[string]any)
	if !ok {
		return nil
	}
	logos := append(pngLogos(images), extra...)
	tiers := logoLangs(langs, primaryLanguage, originalLanguage)
	for _, lang := range tiers {
		var pool []map[string]any
		for _, logo := range logos {
			if imageString(logo, "iso_639_1") == lang {
				pool = append(pool, logo)
			}
		}
		if len(pool) > 0 {
			ranked := sortedCandidates(pool, 0, sources)
			path := imageString(ranked[0], "file_path")
			return &path
		}
	}
	empty := ""
	return &empty
}

func logoLangs(tokens []string, primaryLanguage string, originalLanguage *string) []string {
	if len(tokens) == 0 {
		tokens = []string{"meta", "en", "orig", "null"}
	}
	orig := ""
	if originalLanguage != nil {
		orig = *originalLanguage
	}
	return resolveImageLangTokens(tokens, primaryLanguage, orig)
}

// resolveImageLangTokens maps preference tokens to TMDB image language values
// ("" = no text / null), preserving order and dropping duplicates.
func resolveImageLangTokens(tokens []string, primaryLanguage, originalLanguage string) []string {
	out := []string{}
	seen := map[string]bool{}
	primary := strings.Split(primaryLanguage, "-")[0]
	for _, tok := range tokens {
		val := ""
		switch tok {
		case "meta":
			val = primary
		case "orig":
			val = strings.TrimSpace(originalLanguage)
			if val == "" {
				continue
			}
		case "null":
			val = ""
		default:
			val = tok
		}
		if !seen[val] {
			seen[val] = true
			out = append(out, val)
		}
	}
	return out
}

// listImageCandidates returns posters and backdrops ordered exactly like the
// automatic picker (the first entry is what the default strategy chooses).
func listImageCandidates(data map[string]any, posterLangs, backdropLangs []string, posterMinWidth, backdropMinWidth int, posterSources, backdropSources []string) ([]map[string]any, []map[string]any) {
	images := imagesOf(data)
	posters := imageList(images, "posters")
	backdrops := imageList(images, "backdrops")
	var posterList, backdropList []map[string]any
	if len(posters) > 0 {
		posterList = tierOrdered(posters, posterLangs, posterMinWidth, posterSources)
	}
	if len(backdrops) > 0 {
		backdropList = tierOrdered(backdrops, backdropLangs, backdropMinWidth, backdropSources)
	}
	return posterList, backdropList
}

// listLogoCandidates returns PNG logos ordered by the automatic logo tiers;
// languages outside the tiers come last (manual selection can still use them).
func listLogoCandidates(data map[string]any, primaryLanguage string, originalLanguage *string, langs []string, sources []string) []map[string]any {
	logos := pngLogos(imagesOf(data))
	if len(logos) == 0 {
		return nil
	}
	return tierOrdered(logos, logoLangs(langs, primaryLanguage, originalLanguage), 0, sources)
}
