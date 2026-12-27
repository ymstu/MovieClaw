package httpapi

import "strings"

const (
	siteLabelMaxCount = 16
	siteLabelMaxRunes = 32
)

// cleanSiteLabels trims, truncates, dedupes and caps site-provided labels.
func cleanSiteLabels(values []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range values {
		text := strings.TrimSpace(raw)
		if text == "" {
			continue
		}
		if runes := []rune(text); len(runes) > siteLabelMaxRunes {
			text = string(runes[:siteLabelMaxRunes])
		}
		if seen[text] {
			continue
		}
		seen[text] = true
		out = append(out, text)
		if len(out) >= siteLabelMaxCount {
			break
		}
	}
	return out
}

// siteSearchAttrs returns the standard TorrentAttrs shape with the site's own
// labels carried in attrs.site_labels. Other fields stay empty because Go does
// not derive title/technical attributes from release names.
func siteSearchAttrs(labels []string) map[string]any {
	labels = cleanSiteLabels(labels)
	if len(labels) == 0 {
		return nil
	}
	return map[string]any{
		"media_type": nil, "content_type": nil,
		"titles_zh": []string{}, "titles_en": []string{}, "title_candidates": []string{},
		"year": nil, "seasons": []int{}, "episodes": []int{}, "episodes_total": nil, "complete": nil,
		"resolution": nil, "video_codec": nil, "hdr": []string{}, "media_source": nil, "remux": false,
		"audio": []string{}, "subtitle_languages": []string{}, "subtitle_carriers": []string{},
		"audio_languages": []string{}, "platforms": []string{}, "release_group": nil,
		"site_labels": labels,
	}
}
