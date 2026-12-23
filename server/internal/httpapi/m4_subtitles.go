package httpapi

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

var jfSubtitleMIME = map[string]string{
	"srt": "application/x-subrip",
	"vtt": "text/vtt",
	"ass": "text/x-ssa",
	"ssa": "text/x-ssa",
}

func jfNormalizeSubtitleFormat(value string) string {
	v := strings.ToLower(strings.TrimSpace(value))
	switch v {
	case "subrip":
		return "srt"
	case "webvtt":
		return "vtt"
	}
	return v
}

func jfExternalSubtitleRef(f *fileRecord, track string) (path, format string, ok bool) {
	if !strings.HasPrefix(track, "external:") {
		return "", "", false
	}
	filename := strings.TrimPrefix(track, "external:")
	if filename == "" {
		return "", "", false
	}
	for _, e := range jfParseExternalSubs(f.ExternalSubsRaw) {
		if e.Filename != filename {
			continue
		}
		fmtLower := strings.ToLower(e.Format)
		if _, supported := jfSubtitleMIME[fmtLower]; !supported {
			return "", "", false
		}
		return filepath.Join(filepath.Dir(f.FilePath), filename), fmtLower, true
	}
	return "", "", false
}

func (a *App) jfSubtitleStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := jfIdentityFromContext(ctx)
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	q := r.URL.Query()
	itemIDRaw := chi.URLParam(r, "item_id")
	if v := q.Get("itemId"); v != "" {
		itemIDRaw = v
	}
	mediaSourceID := chi.URLParam(r, "media_source_id")
	if v := q.Get("mediaSourceId"); v != "" {
		mediaSourceID = v
	}
	indexRaw := chi.URLParam(r, "stream_index")
	if v := q.Get("index"); v != "" {
		indexRaw = v
	}
	streamIndex, err := strconv.Atoi(indexRaw)
	if err != nil {
		jfEmpty(w, 404)
		return
	}
	outFormat := chi.URLParam(r, "fmt")
	if vals, ok := q["format"]; ok {
		if len(vals) > 0 && vals[0] != "" {
			outFormat = vals[0]
		} else {
			outFormat = ""
		}
	}
	if outFormat != "" {
		outFormat = jfNormalizeSubtitleFormat(outFormat)
	}
	kind, itemID, season, episode, ok := jfParseGUID(itemIDRaw)
	if !ok || (kind != jfKindItem && kind != jfKindEpisode) {
		jfEmpty(w, 404)
		return
	}
	cat, err := a.newJfCatalog(ctx, ident.MemberID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	files, err := cat.filesForRef(itemID, kind, season, episode)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	selected := jfSelectSource(files, mediaSourceID, itemIDRaw)
	if len(selected) == 0 {
		jfEmpty(w, 404)
		return
	}
	f := &selected[0]
	track := jfSubtitleTrackForIndex(f, streamIndex)
	if track == "" {
		jfEmpty(w, 404)
		return
	}
	path, format, ok := jfExternalSubtitleRef(f, track)
	if !ok {
		// Embedded extraction is intentionally not implemented in Go; document difference.
		jfEmpty(w, 404)
		return
	}
	target := format
	if outFormat != "" {
		target = outFormat
	}
	if target != format {
		switch format + "->" + target {
		case "srt->vtt", "vtt->srt", "ass->vtt", "ssa->vtt":
		default:
			jfEmpty(w, 404)
			return
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		jfEmpty(w, 404)
		return
	}
	text := jfDecodeSubtitleText(raw)
	if target != format {
		converted, err := jfConvertSubtitle(text, format, target)
		if err != nil {
			jfEmpty(w, 404)
			return
		}
		text = converted
	}
	if target == "vtt" {
		text = jfApplyDefaultCueLine(text)
	}
	mimeType := jfSubtitleMIME[target]
	if mimeType == "" {
		jfEmpty(w, 404)
		return
	}
	w.Header().Set("Content-Type", mimeType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(text))
}

// --- subtitle encoding normalization ---

const jfCommonCJK = "的一是不了人我在有他这中大来上国个到说们为子和你地出道也时年得就那要下以" +
	"生会自着去之过家学对可她里后小么心多天而能好都然没日于起还发成事只作当想" +
	"看文无开手十用主行方又如前所本见经头面公同三已老从动两长知民样现分将外但" +
	"身些与高意进把法此实回二理美点月明其种声全工己话儿者向情部正名定女问力机" +
	"给等几很业最间新什打便位因重被走电四第门相次东西再平真听世气信北少关并内" +
	"加化由却代军产入先山五太水万市眼体别处总才场师书比住员九笑性通目华报立马" +
	"命张活难神数件安表原车白应路期叫死常提感金何更反题必论字幕电影视对白话讲"

var jfCommonCJKSet = func() map[rune]bool {
	m := make(map[rune]bool)
	for _, r := range jfCommonCJK {
		m[r] = true
	}
	return m
}()

func jfDecodeWith(enc encoding.Encoding, raw []byte, replace bool) (string, error) {
	dec := enc.NewDecoder()
	if replace {
		out, _, err := transform.Bytes(dec, raw)
		if err != nil {
			return strings.ToValidUTF8(string(raw), "\uFFFD"), nil
		}
		return string(out), nil
	}
	out, _, err := transform.Bytes(dec, raw)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func jfChineseDecodeScore(text string) float64 {
	total, common := 0, 0
	for _, r := range text {
		if r >= 0x4e00 && r <= 0x9fff {
			total++
			if jfCommonCJKSet[r] {
				common++
			}
		}
	}
	if total == 0 {
		return 0
	}
	return float64(common) / float64(total)
}

func jfPickChineseEncoding(raw []byte) string {
	type scored struct {
		name  string
		score float64
	}
	var cands []scored
	for _, candidate := range []struct {
		name string
		enc  encoding.Encoding
	}{
		{"gb18030", simplifiedchinese.GB18030},
		{"big5hkscs", traditionalchinese.Big5},
	} {
		text, _ := jfDecodeWith(candidate.enc, raw, true)
		bad := strings.Count(text, "\uFFFD")
		limit := len([]rune(text)) / 50
		if limit < 8 {
			limit = 8
		}
		if bad > limit {
			continue
		}
		cands = append(cands, scored{candidate.name, jfChineseDecodeScore(text)})
	}
	bestName, bestScore := "", -1.0
	for _, c := range cands {
		if c.score > bestScore || (c.score == bestScore && c.name > bestName) {
			bestName, bestScore = c.name, c.score
		}
	}
	if bestScore >= 0.25 {
		if bestName == "gb18030" {
			return "gb18030"
		}
		return "big5"
	}
	return ""
}

func jfPlausibleText(text string) bool {
	if text == "" {
		return false
	}
	total, good := 0, 0
	for _, r := range text {
		if r == utf8.RuneError {
			return false
		}
		total++
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == ' ':
			good++
		case r >= 0x20 && r <= 0x7e:
			good++
		case r >= 0x00a0, r >= 0x2000 && r <= 0x206f, r >= 0x3000 && r <= 0x30ff,
			r >= 0x4e00 && r <= 0x9fff, r >= 0xac00 && r <= 0xd7af, r >= 0xff00 && r <= 0xffef:
			good++
		}
	}
	return total > 0 && float64(good)/float64(total) >= 0.9
}

func jfDetectLegacyEncoding(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	// UTF-16 BOM or NUL pattern.
	if bytes.HasPrefix(raw, []byte{0xff, 0xfe}) || bytes.HasPrefix(raw, []byte{0xfe, 0xff}) {
		text, err := jfDecodeWith(unicode.UTF16(unicode.LittleEndian, unicode.UseBOM), raw, true)
		if err == nil && text != "" {
			return "utf-16"
		}
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		if text, err := jfDecodeWith(unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM), raw, true); err == nil && jfPlausibleText(text) {
			return "utf-16-le"
		}
		if text, err := jfDecodeWith(unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM), raw, true); err == nil && jfPlausibleText(text) {
			return "utf-16-be"
		}
		return ""
	}
	candidates := []struct {
		name string
		enc  encoding.Encoding
	}{
		{"euc-kr", korean.EUCKR},
		{"shift_jis", japanese.ShiftJIS},
		{"big5", traditionalchinese.Big5},
		{"gb18030", simplifiedchinese.GB18030},
		{"windows-1252", charmap.Windows1252},
	}
	for _, c := range candidates {
		text, err := jfDecodeWith(c.enc, raw, false)
		if err == nil && jfPlausibleText(text) {
			return c.name
		}
	}
	return ""
}

func jfDecodeByEncodingName(name string, raw []byte) (string, bool) {
	var enc encoding.Encoding
	switch name {
	case "gb18030", "gbk", "gb2312":
		enc = simplifiedchinese.GB18030
	case "big5", "big5hkscs":
		enc = traditionalchinese.Big5
	case "euc-kr":
		enc = korean.EUCKR
	case "shift_jis":
		enc = japanese.ShiftJIS
	case "windows-1252":
		enc = charmap.Windows1252
	case "utf-16":
		enc = unicode.UTF16(unicode.LittleEndian, unicode.UseBOM)
	case "utf-16-le":
		enc = unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM)
	case "utf-16-be":
		enc = unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM)
	default:
		return "", false
	}
	text, _ := jfDecodeWith(enc, raw, true)
	return text, true
}

func jfSplitLinesKeepEnds(raw []byte) [][]byte {
	var lines [][]byte
	for len(raw) > 0 {
		idx := bytes.IndexAny(raw, "\r\n")
		if idx < 0 {
			lines = append(lines, raw)
			break
		}
		end := idx + 1
		if raw[idx] == '\r' && idx+1 < len(raw) && raw[idx+1] == '\n' {
			end++
		}
		lines = append(lines, raw[:end])
		raw = raw[end:]
	}
	return lines
}

func jfUTF8Line(line []byte) (string, bool) {
	if !utf8.Valid(line) {
		return "", false
	}
	text := string(line)
	for _, r := range text {
		if r < 0x80 {
			continue
		}
		if (r >= 0x2000 && r <= 0x9fff) || (r >= 0xff00 && r <= 0xffef) {
			continue
		}
		return "", false
	}
	return text, true
}

func jfDecodeSubtitleText(raw []byte) string {
	if utf8.Valid(raw) {
		return string(raw)
	}
	if !bytes.ContainsRune(raw, 0) && bytes.IndexByte(raw, 0) < 0 {
		lines := jfSplitLinesKeepEnds(raw)
		texts := make([]*string, len(lines))
		var legacy []byte
		for i, line := range lines {
			if t, ok := jfUTF8Line(line); ok {
				texts[i] = &t
			} else {
				legacy = append(legacy, line...)
			}
		}
		encName := jfPickChineseEncoding(legacy)
		if encName == "" {
			encName = jfDetectLegacyEncoding(legacy)
		}
		if encName != "" {
			var b strings.Builder
			for i, line := range lines {
				if texts[i] != nil {
					b.WriteString(*texts[i])
				} else if text, ok := jfDecodeByEncodingName(encName, line); ok {
					b.WriteString(text)
				} else {
					b.WriteString(strings.ToValidUTF8(string(line), "\uFFFD"))
				}
			}
			return b.String()
		}
	}
	if encName := jfDetectLegacyEncoding(raw); encName != "" {
		if text, ok := jfDecodeByEncodingName(encName, raw); ok {
			return text
		}
	}
	return strings.ToValidUTF8(string(raw), "\uFFFD")
}

// --- subtitle conversion ---

func jfConvertSubtitle(text, from, to string) (string, error) {
	switch from + "->" + to {
	case "srt->vtt":
		return jfSrtToVTT(text), nil
	case "vtt->srt":
		return jfVTTToSRT(text), nil
	case "ass->vtt", "ssa->vtt":
		return jfAssToVTT(text), nil
	}
	return "", errors.New("unsupported subtitle conversion")
}

func jfNormalizeNewlines(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n")
}

var jfSrtTimeRe = regexp.MustCompile(`(\d{1,2}:\d{2}:\d{2}),(\d{3})`)

func jfSrtToVTT(text string) string {
	text = jfNormalizeNewlines(text)
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines)+2)
	out = append(out, "WEBVTT", "")
	for _, line := range lines {
		if strings.Contains(line, "-->") {
			line = jfSrtTimeRe.ReplaceAllString(line, "$1.$2")
		}
		out = append(out, line)
	}
	result := strings.Join(out, "\n")
	if !strings.HasSuffix(result, "\n") {
		result += "\n"
	}
	return result
}

func jfParseVTTTimestamp(s string) (string, bool) {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, ":")
	if len(parts) == 2 {
		s = "00:" + s
	}
	if len(parts) < 2 || len(parts) > 3 {
		return "", false
	}
	if !strings.Contains(s, ".") {
		s += ".000"
	}
	converted := strings.Replace(s, ".", ",", 1)
	return converted, true
}

func jfVTTToSRT(text string) string {
	text = jfNormalizeNewlines(text)
	lines := strings.Split(text, "\n")
	start := 0
	if len(lines) > 0 && strings.HasPrefix(strings.TrimSpace(lines[0]), "WEBVTT") {
		start = 1
	}
	// skip header metadata until first blank line
	for start < len(lines) && strings.TrimSpace(lines[start]) != "" {
		start++
	}
	// split remaining into blank-line separated blocks
	var blocks [][]string
	var cur []string
	for _, line := range lines[start:] {
		if strings.TrimSpace(line) == "" {
			if len(cur) > 0 {
				blocks = append(blocks, cur)
				cur = nil
			}
			continue
		}
		cur = append(cur, line)
	}
	if len(cur) > 0 {
		blocks = append(blocks, cur)
	}
	var out []string
	index := 1
	for _, block := range blocks {
		timingIdx := -1
		for i, line := range block {
			if strings.Contains(line, "-->") {
				timingIdx = i
				break
			}
		}
		if timingIdx < 0 {
			continue
		}
		left, right, _ := strings.Cut(block[timingIdx], "-->")
		leftStart, leftOK := jfParseVTTTimestamp(left)
		rightFields := strings.Fields(strings.TrimSpace(right))
		if !leftOK || len(rightFields) == 0 {
			continue
		}
		rightEnd, rightOK := jfParseVTTTimestamp(rightFields[0])
		if !rightOK {
			continue
		}
		out = append(out, strconv.Itoa(index), leftStart+" --> "+rightEnd)
		out = append(out, block[timingIdx+1:]...)
		out = append(out, "")
		index++
	}
	result := strings.Join(out, "\n")
	if !strings.HasSuffix(result, "\n") {
		result += "\n"
	}
	return result
}

var jfAssTagRe = regexp.MustCompile(`\{[^}]*\}`)

func jfAssTimeToVTT(raw string) string {
	raw = strings.TrimSpace(raw)
	parts := strings.Split(raw, ":")
	if len(parts) != 3 {
		return ""
	}
	h, _ := strconv.Atoi(parts[0])
	minutes := parts[1]
	secParts := strings.SplitN(parts[2], ".", 2)
	sec, _ := strconv.Atoi(secParts[0])
	ms := 0
	if len(secParts) == 2 {
		frac := secParts[1]
		if len(frac) == 2 {
			frac += "0"
		}
		for len(frac) < 3 {
			frac += "0"
		}
		ms, _ = strconv.Atoi(frac[:3])
	}
	return formatAssVTT(h, minutes, sec, ms)
}

func formatAssVTT(h int, minutes string, sec, ms int) string {
	return strings.Join([]string{
		pad2(h), minutes, pad2(sec),
	}, ":") + "." + pad3(ms)
}

func pad2(n int) string {
	s := strconv.Itoa(n)
	if len(s) < 2 {
		s = "0" + s
	}
	return s
}

func pad3(n int) string {
	s := strconv.Itoa(n)
	for len(s) < 3 {
		s = "0" + s
	}
	return s
}

func jfAssToVTT(text string) string {
	text = jfNormalizeNewlines(text)
	lines := strings.Split(text, "\n")
	fields := []string{"layer", "start", "end", "style", "name", "marginl", "marginr", "marginv", "effect", "text"}
	var cues []string
	inEvents := false
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inEvents = strings.EqualFold(strings.Trim(line, "[]"), "Events")
			continue
		}
		if !inEvents {
			continue
		}
		if strings.HasPrefix(strings.ToLower(line), "format:") {
			parts := strings.Split(line[len("format:"):], ",")
			for i := range parts {
				parts[i] = strings.ToLower(strings.TrimSpace(parts[i]))
			}
			fields = parts
			continue
		}
		if !strings.HasPrefix(line, "Dialogue:") {
			continue
		}
		body := strings.TrimPrefix(strings.TrimSpace(line[len("Dialogue:"):]), " ")
		parts := strings.SplitN(body, ",", len(fields))
		if len(parts) < len(fields) {
			continue
		}
		values := map[string]string{}
		for i, f := range fields {
			if i < len(parts) {
				values[f] = parts[i]
			}
		}
		start := jfAssTimeToVTT(values["start"])
		end := jfAssTimeToVTT(values["end"])
		if start == "" || end == "" {
			continue
		}
		textBody := jfAssTagRe.ReplaceAllString(values["text"], "")
		textBody = strings.ReplaceAll(textBody, `\N`, "\n")
		textBody = strings.ReplaceAll(textBody, `\n`, "\n")
		textBody = strings.ReplaceAll(textBody, `\h`, " ")
		cues = append(cues, start+" --> "+end+"\n"+textBody)
	}
	if len(cues) == 0 {
		return "WEBVTT\n"
	}
	return "WEBVTT\n\n" + strings.Join(cues, "\n\n") + "\n"
}

func jfApplyDefaultCueLine(text string) string {
	endedNewline := strings.HasSuffix(text, "\n")
	// Python splitlines() drops the trailing empty element and splits on line boundaries.
	normalized := jfNormalizeNewlines(text)
	lines := strings.Split(normalized, "\n")
	if endedNewline && len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.Contains(line, "-->") && !strings.Contains(line, "line:") {
			out = append(out, strings.TrimRight(line, " \t\r\n\v\f")+" line:84%")
		} else {
			out = append(out, line)
		}
	}
	res := strings.Join(out, "\n")
	if endedNewline {
		res += "\n"
	}
	return res
}
