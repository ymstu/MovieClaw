package httpapi

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

type releaseLabelRule struct {
	pattern *regexp.Regexp
	label   string
}

func newReleaseRules(pairs ...string) []releaseLabelRule {
	if len(pairs)%2 != 0 {
		panic("release label rules must be pattern/label pairs")
	}
	rules := make([]releaseLabelRule, 0, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		rules = append(rules, releaseLabelRule{
			pattern: regexp.MustCompile(`(?i)` + pairs[i]),
			label:   pairs[i+1],
		})
	}
	return rules
}

var (
	releaseResolutionRules = newReleaseRules(
		`\b(?:4320P|8K)\b`, "8K",
		`\b(?:2160P|4K|UHD)\b|\b3840X2160\b`, "4K",
		`\b1440P\b`, "1440p",
		`\b1080P\b|\b1920X1080\b`, "1080p",
		`\b1080I\b`, "1080i",
		`\b720P\b`, "720p",
		`\b576P\b`, "576p",
		`\b480P\b`, "480p",
	)
	releaseSourceRules = newReleaseRules(
		`\bBLU\s*RAY\b|\bBLURAY\b`, "Blu-ray",
		`\bWEB\s*DL\b|\bWEBDL\b`, "WEB-DL",
		`\bWEB\s*RIP\b|\bWEBRIP\b`, "WEBRip",
		`\bBDRIP\b|\bBRRIP\b`, "BDRip",
		`\bHDRIP\b`, "HDRip",
		`\bDVDRIP\b`, "DVDRip",
		`\bHDTV\b`, "HDTV",
		`\bTVRIP\b`, "TVRip",
		`\bHD\s*DVD\b`, "HD-DVD",
		`\bDVD\b`, "DVD",
	)
	releaseCodecRules = newReleaseRules(
		`\bHEVC\b`, "HEVC",
		`\bH\s*265\b|\bH265\b`, "H.265",
		`\bX\s*265\b|\bX265\b`, "x265",
		`\bH\s*264\b|\bH264\b`, "H.264",
		`\bX\s*264\b|\bX264\b`, "x264",
		`\bAVC\b`, "AVC",
		`\bAV1\b`, "AV1",
		`\bVP9\b`, "VP9",
		`\bVC\s*1\b`, "VC-1",
		`\bMPEG\s*2\b`, "MPEG-2",
		`\bMPEG\s*4\b`, "MPEG-4",
		`\bXVID\b`, "XviD",
		`\bDIVX\b`, "DivX",
	)
	releaseHdrRules = newReleaseRules(
		`\bDOLBY\s*VISION\b|\bDOVI\b|\bDV\b|杜比视界`, "DV",
		`\bHDR10\s*PLUS\b|\bHDR10PLUS\b`, "HDR10+",
		`\bHDR10\b`, "HDR10",
		`\bHDR\s*VIVID\b`, "HDR Vivid",
		`\bHLG\b`, "HLG",
		`\bHDR\b`, "HDR",
	)
	releaseExtraFormatRules = newReleaseRules(
		`\bREMUX\b`, "REMUX",
		`\bHFR\b`, "HFR",
		`\b10\s*BIT\b`, "10bit",
	)
	releaseAudioRules = newReleaseRules(
		`\bDTS\s*HD\s*MA\d*|\bDTSHDMA\d*`, "DTS-HD MA",
		`\bDTS\s*HD\d*|\bDTSHD\d*`, "DTS-HD",
		`\bDTS\s*X\d*|\bDTSX\d*`, "DTS:X",
		`\bDTS\d*`, "DTS",
		`\bTRUE\s*HD\d*|\bTRUEHD\d*`, "TrueHD",
		`\bATMOS\b|\bATOMS\b|全景声`, "Atmos",
		`\bDDP\d*|\bEAC3\d*|\bE\s*AC\s*3\d*|\bDD\s*PLUS\d*`, "DDP",
		`\bAC3\d*|\bAC\s*3\d*|\bDD\d*`, "DD",
		`\bAAC\d*`, "AAC",
		`\bFLAC\b`, "FLAC",
		`\bLPCM\b|\bPCM\b`, "LPCM",
		`\bOPUS\b`, "OPUS",
		`\bMP3\b`, "MP3",
	)
	releaseSubtitleLanguageRules = newReleaseRules(
		`特效字幕`, "特效字幕",
		`中文字幕|简繁英字幕|简繁英双语字幕|简繁字幕|双语字幕|中英双语字幕|中英双字|中英字幕|中字`, "中字",
		`国语音轨|国语配音|国语`, "国语",
		`粤语`, "粤语",
	)
)

// normalizeReleaseTitle uppercases a release name and turns punctuation into
// spaces so simple word-boundary patterns can match tokens like WEB-DL or
// H.265 without lookarounds (Go's regexp is RE2).
func normalizeReleaseTitle(title string) string {
	var b strings.Builder
	b.Grow(len(title))
	space := true
	for _, r := range strings.ToUpper(title) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			space = false
		case r == '+':
			if !space {
				b.WriteByte(' ')
			}
			b.WriteString("PLUS ")
			space = true
		default:
			if !space {
				b.WriteByte(' ')
				space = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func maskReleaseMatch(text string, start, end int) string {
	runes := []rune(text)
	rs := utf8.RuneCountInString(text[:start])
	re := rs + utf8.RuneCountInString(text[start:end])
	for i := rs; i < re && i < len(runes); i++ {
		runes[i] = ' '
	}
	return string(runes)
}

func applyReleaseRules(text string, rules []releaseLabelRule, multi bool) []string {
	masked := text
	var out []string
	for _, rule := range rules {
		loc := rule.pattern.FindStringIndex(masked)
		if loc == nil {
			continue
		}
		out = append(out, rule.label)
		masked = maskReleaseMatch(masked, loc[0], loc[1])
		if !multi {
			break
		}
	}
	return out
}

// btFormatLabels extracts video-format tags from a BT release title, keeping
// only technical specs (resolution, source, codec, HDR, audio, subtitle marks)
// and leaving out years, genres and other metadata.
func btFormatLabels(title string) []string {
	text := normalizeReleaseTitle(title)
	if text == "" {
		return nil
	}
	var labels []string
	labels = append(labels, applyReleaseRules(text, releaseResolutionRules, false)...)
	labels = append(labels, applyReleaseRules(text, releaseSourceRules, false)...)
	labels = append(labels, applyReleaseRules(text, releaseCodecRules, false)...)
	labels = append(labels, applyReleaseRules(text, releaseHdrRules, true)...)
	labels = append(labels, applyReleaseRules(text, releaseExtraFormatRules, true)...)
	labels = append(labels, applyReleaseRules(text, releaseAudioRules, true)...)
	labels = append(labels, applyReleaseRules(text, releaseSubtitleLanguageRules, true)...)
	return cleanSiteLabels(labels)
}
