package httpapi

import (
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Reels container index: mirrors movieclaw_playback.container_index for the
// metadata reels needs (keyframes, chapters, subtitle event times, byte
// ranges). It only reads headers and index tables, never media payload.

type reelKeyframe struct {
	TimeS  float64
	Offset int64
}

type reelTrack struct {
	Number   int
	Kind     string
	Codec    string
	Order    int
	Language *string
	Name     *string
}

type reelChapter struct {
	TimeS float64
	Title *string
}

type reelContainerIndex struct {
	Container      string
	FileSize       int64
	DurationS      float64
	Keyframes      []reelKeyframe
	Tracks         []reelTrack
	SubtitleEvents map[int][]float64
	Chapters       []reelChapter
	HeadEnd        int64
	IndexRange     *[2]int64
}

func (idx *reelContainerIndex) tracksOf(kind string) []reelTrack {
	out := make([]reelTrack, 0)
	for _, t := range idx.Tracks {
		if t.Kind == kind {
			out = append(out, t)
		}
	}
	return out
}

// Overridable in tests, matching the Python monkeypatch seam.
var reelReadContainerIndex = readReelContainerIndex

func readReelContainerIndex(path string) *reelContainerIndex {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return nil
	}
	fileSize := info.Size()
	suffix := strings.ToLower(filepath.Ext(path))
	matroska := suffix == ".mkv" || suffix == ".webm" || suffix == ".mka"
	mp4 := suffix == ".mp4" || suffix == ".m4v" || suffix == ".mov"
	if !matroska && !mp4 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var magic [4]byte
	_, _ = f.ReadAt(magic[:], 0)
	isEBML := magic[0] == 0x1A && magic[1] == 0x45 && magic[2] == 0xDF && magic[3] == 0xA3
	var idx *reelContainerIndex
	if isEBML || matroska {
		idx = readMatroskaIndex(f, fileSize)
	} else {
		idx = readMP4Index(f, fileSize)
	}
	if idx == nil || len(idx.Keyframes) == 0 {
		return nil
	}
	return idx
}

// --- Matroska / EBML ----------------------------------------------------------

const (
	ebmlHeaderID       = 0x1A45DFA3
	ebmlSegmentID      = 0x18538067
	ebmlSeekHeadID     = 0x114D9B74
	ebmlSeekID         = 0x4DBB
	ebmlSeekTargetID   = 0x53AB
	ebmlSeekPosition   = 0x53AC
	ebmlInfoID         = 0x1549A966
	ebmlTimestampScale = 0x2AD7B1
	ebmlDurationID     = 0x4489
	ebmlTracksID       = 0x1654AE6B
	ebmlTrackEntryID   = 0xAE
	ebmlTrackNumberID  = 0xD7
	ebmlTrackTypeID    = 0x83
	ebmlCodecID        = 0x86
	ebmlLanguageID     = 0x22B59C
	ebmlLanguageBCP47  = 0x22B59D
	ebmlNameID         = 0x536E
	ebmlChaptersID     = 0x1043A770
	ebmlEditionEntry   = 0x45B9
	ebmlChapterAtom    = 0xB6
	ebmlChapterTime    = 0x91
	ebmlChapterHidden  = 0x98
	ebmlChapterDisp    = 0x80
	ebmlChapString     = 0x85
	ebmlCuesID         = 0x1C53BB6B
	ebmlCuePointID     = 0xBB
	ebmlCueTimeID      = 0xB3
	ebmlCueTrackPosID  = 0xB7
	ebmlCueTrackID     = 0xF7
	ebmlCueClusterID   = 0xF1
	ebmlClusterID      = 0x1F43B675
)

const maxReelElementBytes = 64 << 20

func ebmlVint(data []byte, pos int, keepMarker bool) (uint64, int, bool, error) {
	if pos >= len(data) {
		return 0, pos, false, errors.New("ebml: out of range")
	}
	first := data[pos]
	if first == 0 {
		return 0, pos, false, errors.New("ebml: invalid vint")
	}
	length := 1
	mask := byte(0x80)
	for mask != 0 && first&mask == 0 {
		length++
		mask >>= 1
	}
	if mask == 0 || pos+length > len(data) {
		return 0, pos, false, errors.New("ebml: truncated vint")
	}
	var value uint64
	if keepMarker {
		value = uint64(first)
	} else {
		value = uint64(first & (mask - 1))
	}
	for i := 1; i < length; i++ {
		value = (value << 8) | uint64(data[pos+i])
	}
	unknown := false
	if !keepMarker && length < 8 {
		unknown = value == (uint64(1)<<(7*length))-1
	}
	return value, pos + length, unknown, nil
}

type ebmlElementHeader struct {
	ID        uint64
	HeaderLen int
	Size      uint64
	Unknown   bool
}

func parseEBMLHeader(data []byte) (ebmlElementHeader, error) {
	id, pos, _, err := ebmlVint(data, 0, true)
	if err != nil {
		return ebmlElementHeader{}, err
	}
	size, end, unknown, err := ebmlVint(data, pos, false)
	if err != nil {
		return ebmlElementHeader{}, err
	}
	return ebmlElementHeader{ID: id, HeaderLen: end, Size: size, Unknown: unknown}, nil
}

func readEBMLHeaderAt(f *os.File, offset, fileSize int64) (ebmlElementHeader, error) {
	if offset < 0 || offset >= fileSize {
		return ebmlElementHeader{}, errors.New("ebml: eof")
	}
	buf := make([]byte, 12)
	n, _ := f.ReadAt(buf, offset)
	if n < 2 {
		return ebmlElementHeader{}, errors.New("ebml: short header")
	}
	return parseEBMLHeader(buf[:n])
}

type ebmlChild struct {
	ID   uint64
	Body []byte
}

func ebmlChildren(data []byte) []ebmlChild {
	out := make([]ebmlChild, 0)
	pos := 0
	for pos < len(data) {
		id, p, _, err := ebmlVint(data, pos, true)
		if err != nil {
			break
		}
		size, q, unknown, err := ebmlVint(data, p, false)
		if err != nil || unknown {
			break
		}
		end := int64(q) + int64(size)
		if end > int64(len(data)) {
			break
		}
		out = append(out, ebmlChild{ID: id, Body: data[q:end]})
		pos = int(end)
	}
	return out
}

func ebmlUint(body []byte) uint64 {
	var v uint64
	for _, b := range body {
		v = (v << 8) | uint64(b)
	}
	return v
}

func ebmlFloat(body []byte) float64 {
	switch len(body) {
	case 4:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(body)))
	case 8:
		return math.Float64frombits(binary.BigEndian.Uint64(body))
	default:
		return 0
	}
}

func ebmlString(body []byte) string {
	return strings.TrimRight(string(body), "\x00")
}

func readReelElementAt(f *os.File, offset int64, wantID uint64, fileSize int64) ([]byte, int64, error) {
	h, err := readEBMLHeaderAt(f, offset, fileSize)
	if err != nil {
		return nil, 0, err
	}
	if h.ID != wantID {
		return nil, 0, errors.New("ebml: unexpected element id")
	}
	if h.Unknown {
		return nil, 0, errors.New("ebml: unknown element size")
	}
	total := int64(h.HeaderLen) + int64(h.Size)
	if h.Size > maxReelElementBytes || offset+total > fileSize {
		return nil, 0, errors.New("ebml: element too large or truncated")
	}
	data := make([]byte, h.Size)
	if _, err := f.ReadAt(data, offset+int64(h.HeaderLen)); err != nil {
		return nil, 0, err
	}
	return data, total, nil
}

func readMatroskaIndex(f *os.File, fileSize int64) *reelContainerIndex {
	head := make([]byte, 64*1024)
	n, _ := f.ReadAt(head, 0)
	head = head[:n]
	id, pos, _, err := ebmlVint(head, 0, true)
	if err != nil || id != ebmlHeaderID {
		return nil
	}
	size, pos, _, err := ebmlVint(head, pos, false)
	if err != nil {
		return nil
	}
	pos = int(int64(pos) + int64(size))
	id, pos, _, err = ebmlVint(head, pos, true)
	if err != nil || id != ebmlSegmentID {
		return nil
	}
	_, pos, _, err = ebmlVint(head, pos, false)
	if err != nil {
		return nil
	}
	segmentStart := int64(pos)

	positions := map[uint64]int64{}
	seekHeads := make([]int64, 0)
	var firstCluster int64 = -1
	cursor := segmentStart
	for i := 0; i < 64 && cursor < fileSize; i++ {
		h, err := readEBMLHeaderAt(f, cursor, fileSize)
		if err != nil {
			break
		}
		if h.ID == ebmlClusterID {
			firstCluster = cursor
			break
		}
		if h.Unknown {
			break
		}
		switch h.ID {
		case ebmlSeekHeadID:
			seekHeads = append(seekHeads, cursor)
		case ebmlInfoID, ebmlTracksID, ebmlChaptersID, ebmlCuesID:
			if _, ok := positions[h.ID]; !ok {
				positions[h.ID] = cursor
			}
		}
		cursor += int64(h.HeaderLen) + int64(h.Size)
	}

	visited := map[int64]bool{}
	for len(seekHeads) > 0 {
		at := seekHeads[0]
		seekHeads = seekHeads[1:]
		if visited[at] {
			continue
		}
		visited[at] = true
		data, _, err := readReelElementAt(f, at, ebmlSeekHeadID, fileSize)
		if err != nil {
			continue
		}
		for _, seek := range ebmlChildren(data) {
			if seek.ID != ebmlSeekID {
				continue
			}
			var targetID uint64
			var targetPos int64
			haveID, havePos := false, false
			for _, g := range ebmlChildren(seek.Body) {
				switch g.ID {
				case ebmlSeekTargetID:
					targetID = ebmlUint(g.Body)
					haveID = true
				case ebmlSeekPosition:
					targetPos = int64(ebmlUint(g.Body))
					havePos = true
				}
			}
			if !haveID || !havePos {
				continue
			}
			absolute := segmentStart + targetPos
			switch targetID {
			case ebmlSeekHeadID:
				seekHeads = append(seekHeads, absolute)
			case ebmlInfoID, ebmlTracksID, ebmlChaptersID, ebmlCuesID:
				if _, ok := positions[targetID]; !ok {
					positions[targetID] = absolute
				}
			}
		}
	}

	cuesOffset, ok := positions[ebmlCuesID]
	if !ok {
		return nil
	}

	timestampScale := uint64(1_000_000)
	var durationTicks float64
	if infoAt, ok := positions[ebmlInfoID]; ok {
		if data, _, err := readReelElementAt(f, infoAt, ebmlInfoID, fileSize); err == nil {
			for _, ch := range ebmlChildren(data) {
				switch ch.ID {
				case ebmlTimestampScale:
					if v := ebmlUint(ch.Body); v != 0 {
						timestampScale = v
					}
				case ebmlDurationID:
					durationTicks = ebmlFloat(ch.Body)
				}
			}
		}
	}
	tickS := float64(timestampScale) / 1_000_000_000

	tracks := make([]reelTrack, 0)
	if tracksAt, ok := positions[ebmlTracksID]; ok {
		if data, _, err := readReelElementAt(f, tracksAt, ebmlTracksID, fileSize); err == nil {
			orderByKind := map[string]int{}
			for _, entry := range ebmlChildren(data) {
				if entry.ID != ebmlTrackEntryID {
					continue
				}
				number := -1
				kindCode := uint64(0)
				codec := ""
				var language, bcp47, name *string
				for _, g := range ebmlChildren(entry.Body) {
					switch g.ID {
					case ebmlTrackNumberID:
						number = int(ebmlUint(g.Body))
					case ebmlTrackTypeID:
						kindCode = ebmlUint(g.Body)
					case ebmlCodecID:
						codec = ebmlString(g.Body)
					case ebmlLanguageID:
						v := ebmlString(g.Body)
						language = &v
					case ebmlLanguageBCP47:
						v := ebmlString(g.Body)
						bcp47 = &v
					case ebmlNameID:
						v := ebmlString(g.Body)
						name = &v
					}
				}
				if number < 0 {
					continue
				}
				kind := "other"
				switch kindCode {
				case 1:
					kind = "video"
				case 2:
					kind = "audio"
				case 17:
					kind = "subtitle"
				}
				order := orderByKind[kind]
				orderByKind[kind] = order + 1
				lang := language
				if bcp47 != nil && *bcp47 != "" {
					lang = bcp47
				}
				if name != nil && *name == "" {
					name = nil
				}
				tracks = append(tracks, reelTrack{
					Number: number, Kind: kind, Codec: codec, Order: order, Language: lang, Name: name,
				})
			}
		}
	}
	videoNumbers := map[int]bool{}
	subtitleNumbers := map[int]bool{}
	for _, t := range tracks {
		switch t.Kind {
		case "video":
			videoNumbers[t.Number] = true
		case "subtitle":
			subtitleNumbers[t.Number] = true
		}
	}

	chapters := make([]reelChapter, 0)
	if chaptersAt, ok := positions[ebmlChaptersID]; ok {
		if data, _, err := readReelElementAt(f, chaptersAt, ebmlChaptersID, fileSize); err == nil {
			for _, edition := range ebmlChildren(data) {
				if edition.ID != ebmlEditionEntry {
					continue
				}
				for _, atom := range ebmlChildren(edition.Body) {
					if atom.ID != ebmlChapterAtom {
						continue
					}
					var startNs uint64
					haveStart := false
					hidden := false
					var title *string
					for _, g := range ebmlChildren(atom.Body) {
						switch g.ID {
						case ebmlChapterTime:
							startNs = ebmlUint(g.Body)
							haveStart = true
						case ebmlChapterHidden:
							hidden = ebmlUint(g.Body) != 0
						case ebmlChapterDisp:
							if title == nil {
								for _, d := range ebmlChildren(g.Body) {
									if d.ID == ebmlChapString {
										v := ebmlString(d.Body)
										if v != "" {
											title = &v
										}
										break
									}
								}
							}
						}
					}
					if haveStart && !hidden {
						chapters = append(chapters, reelChapter{TimeS: float64(startNs) / 1e9, Title: title})
					}
				}
				break
			}
		}
	}
	sort.SliceStable(chapters, func(i, j int) bool { return chapters[i].TimeS < chapters[j].TimeS })

	cuesData, cuesLen, err := readReelElementAt(f, cuesOffset, ebmlCuesID, fileSize)
	if err != nil {
		return nil
	}
	cuesEnd := cuesOffset + cuesLen
	keyframeByTime := map[float64]int64{}
	subtitleEvents := map[int][]float64{}
	for n := range subtitleNumbers {
		subtitleEvents[n] = []float64{}
	}
	for _, point := range ebmlChildren(cuesData) {
		if point.ID != ebmlCuePointID {
			continue
		}
		var cueTime uint64
		haveTime := false
		type trackPos struct{ track, cluster uint64 }
		positionsInPoint := make([]trackPos, 0)
		for _, g := range ebmlChildren(point.Body) {
			switch g.ID {
			case ebmlCueTimeID:
				cueTime = ebmlUint(g.Body)
				haveTime = true
			case ebmlCueTrackPosID:
				var track, cluster uint64
				haveTrack, haveCluster := false, false
				for _, h := range ebmlChildren(g.Body) {
					switch h.ID {
					case ebmlCueTrackID:
						track = ebmlUint(h.Body)
						haveTrack = true
					case ebmlCueClusterID:
						cluster = ebmlUint(h.Body)
						haveCluster = true
					}
				}
				if haveTrack && haveCluster {
					positionsInPoint = append(positionsInPoint, trackPos{track, cluster})
				}
			}
		}
		if !haveTime {
			continue
		}
		timeS := float64(cueTime) * tickS
		for _, tp := range positionsInPoint {
			if videoNumbers[int(tp.track)] || len(videoNumbers) == 0 {
				if _, exists := keyframeByTime[timeS]; !exists {
					keyframeByTime[timeS] = segmentStart + int64(tp.cluster)
				}
			} else if subtitleNumbers[int(tp.track)] {
				subtitleEvents[int(tp.track)] = append(subtitleEvents[int(tp.track)], timeS)
			}
		}
	}
	times := make([]float64, 0, len(keyframeByTime))
	for t := range keyframeByTime {
		times = append(times, t)
	}
	sort.Float64s(times)
	keyframes := make([]reelKeyframe, 0, len(times))
	for _, t := range times {
		keyframes = append(keyframes, reelKeyframe{TimeS: t, Offset: keyframeByTime[t]})
	}
	durationS := durationTicks * tickS
	if durationS == 0 && len(keyframes) > 0 {
		durationS = keyframes[len(keyframes)-1].TimeS
	}
	headEnd := int64(1 << 20)
	if firstCluster >= 0 {
		headEnd = firstCluster
	} else if fileSize < headEnd {
		headEnd = fileSize
	}
	var indexRange *[2]int64
	if cuesEnd > headEnd {
		indexRange = &[2]int64{cuesOffset, cuesEnd}
	}
	for k, v := range subtitleEvents {
		sort.Float64s(v)
		subtitleEvents[k] = v
	}
	return &reelContainerIndex{
		Container: "matroska", FileSize: fileSize, DurationS: durationS,
		Keyframes: keyframes, Tracks: tracks, SubtitleEvents: subtitleEvents,
		Chapters: chapters, HeadEnd: headEnd, IndexRange: indexRange,
	}
}

// --- MP4 / MOV ----------------------------------------------------------------

type mp4Box struct {
	Kind       string
	BodyStart  int
	BodyEnd    int
	Start      int
	HeaderSize int
}

func mp4Boxes(data []byte, start, end int) []mp4Box {
	out := make([]mp4Box, 0)
	pos := start
	for pos+8 <= end {
		size := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		kind := string(data[pos+4 : pos+8])
		header := 8
		if size == 1 {
			if pos+16 > end {
				break
			}
			size64 := binary.BigEndian.Uint64(data[pos+8 : pos+16])
			if size64 > uint64(end-pos) {
				break
			}
			size = int(size64)
			header = 16
		} else if size == 0 {
			size = end - pos
		}
		if size < header || pos+size > end {
			break
		}
		out = append(out, mp4Box{Kind: kind, BodyStart: pos + header, BodyEnd: pos + size, Start: pos, HeaderSize: header})
		pos += size
	}
	return out
}

func mp4FindBox(data []byte, start, end int, kind string) (mp4Box, bool) {
	for _, b := range mp4Boxes(data, start, end) {
		if b.Kind == kind {
			return b, true
		}
	}
	return mp4Box{}, false
}

func mp4FullBoxVersion(data []byte, bodyStart int) byte {
	if bodyStart >= len(data) {
		return 0
	}
	return data[bodyStart]
}

func readMP4Index(f *os.File, fileSize int64) *reelContainerIndex {
	const maxMoovBytes = 256 << 20
	var moovStart, moovEnd int64 = -1, -1
	var firstMdatBody int64 = -1
	cursor := int64(0)
	for i := 0; i < 64 && cursor+8 <= fileSize; i++ {
		hdr := make([]byte, 16)
		n, _ := f.ReadAt(hdr, cursor)
		if n < 8 {
			break
		}
		size := int64(binary.BigEndian.Uint32(hdr[0:4]))
		kind := string(hdr[4:8])
		header := int64(8)
		if size == 1 {
			if n < 16 {
				break
			}
			size = int64(binary.BigEndian.Uint64(hdr[8:16]))
			header = 16
		} else if size == 0 {
			size = fileSize - cursor
		}
		if size < header {
			return nil
		}
		if kind == "moov" {
			moovStart, moovEnd = cursor, cursor+size
		} else if kind == "mdat" && firstMdatBody < 0 {
			firstMdatBody = cursor + header
		} else if kind == "moof" {
			return nil
		}
		if moovStart >= 0 && firstMdatBody >= 0 {
			break
		}
		cursor += size
	}
	if moovStart < 0 {
		return nil
	}
	if moovEnd-moovStart > maxMoovBytes {
		return nil
	}
	data := make([]byte, moovEnd-moovStart)
	if _, err := f.ReadAt(data, moovStart); err != nil {
		return nil
	}
	root := mp4Boxes(data, 0, len(data))
	if len(root) == 0 {
		return nil
	}
	bodyStart := root[0].BodyStart

	movieTimescale := uint32(0)
	movieDuration := uint64(0)
	if mvhd, ok := mp4FindBox(data, bodyStart, len(data), "mvhd"); ok {
		s := mvhd.BodyStart
		if mp4FullBoxVersion(data, s) == 1 {
			if s+32 <= len(data) {
				movieTimescale = binary.BigEndian.Uint32(data[s+20 : s+24])
				movieDuration = binary.BigEndian.Uint64(data[s+24 : s+32])
			}
		} else if s+20 <= len(data) {
			movieTimescale = binary.BigEndian.Uint32(data[s+12 : s+16])
			movieDuration = uint64(binary.BigEndian.Uint32(data[s+16 : s+20]))
		}
	}

	tracks := make([]reelTrack, 0)
	keyframes := make([]reelKeyframe, 0)
	subtitleEvents := map[int][]float64{}
	orderByKind := map[string]int{}
	videoDone := false
	for _, box := range mp4Boxes(data, bodyStart, len(data)) {
		if box.Kind != "trak" {
			continue
		}
		track := parseMP4Track(data, box.BodyStart, box.BodyEnd)
		if track == nil {
			continue
		}
		order := orderByKind[track.kind]
		orderByKind[track.kind] = order + 1
		tracks = append(tracks, reelTrack{
			Number: track.id, Kind: track.kind, Codec: track.codec, Order: order, Language: track.language,
		})
		if track.kind == "video" && !videoDone {
			keyframes = mp4Keyframes(track.data, track.tables, track.timescale)
			videoDone = true
		} else if track.kind == "subtitle" {
			subtitleEvents[track.id] = mp4SubtitleEvents(track.data, track.tables, track.timescale)
		}
	}
	chapters := mp4NeroChapters(data, bodyStart)
	durationS := 0.0
	if movieTimescale != 0 {
		durationS = float64(movieDuration) / float64(movieTimescale)
	}
	if durationS == 0 && len(keyframes) > 0 {
		durationS = keyframes[len(keyframes)-1].TimeS
	}
	var headEnd int64
	var indexRange *[2]int64
	if firstMdatBody < 0 || moovStart < firstMdatBody {
		headEnd = moovEnd
	} else {
		headEnd = firstMdatBody
		indexRange = &[2]int64{moovStart, moovEnd}
	}
	return &reelContainerIndex{
		Container: "mp4", FileSize: fileSize, DurationS: durationS,
		Keyframes: keyframes, Tracks: tracks, SubtitleEvents: subtitleEvents,
		Chapters: chapters, HeadEnd: headEnd, IndexRange: indexRange,
	}
}

func mp4Language(code uint16) *string {
	if code == 0 {
		return nil
	}
	letters := string([]byte{
		byte(((code >> 10) & 0x1F) + 0x60),
		byte(((code >> 5) & 0x1F) + 0x60),
		byte((code & 0x1F) + 0x60),
	})
	if letters == "und" || letters == "```" {
		return nil
	}
	return &letters
}

type parsedMP4Track struct {
	id        int
	kind      string
	codec     string
	language  *string
	timescale uint32
	data      []byte
	tables    map[string]mp4Box
}

func parseMP4Track(data []byte, start, end int) *parsedMP4Track {
	tkhd, ok := mp4FindBox(data, start, end, "tkhd")
	if !ok {
		return nil
	}
	trackID := 0
	off := tkhd.BodyStart
	if mp4FullBoxVersion(data, off) == 1 {
		off += 20
	} else {
		off += 12
	}
	if off+4 > len(data) {
		return nil
	}
	trackID = int(binary.BigEndian.Uint32(data[off : off+4]))
	mdia, ok := mp4FindBox(data, start, end, "mdia")
	if !ok {
		return nil
	}
	var timescale uint32
	var language *string
	if mdhd, ok := mp4FindBox(data, mdia.BodyStart, mdia.BodyEnd, "mdhd"); ok {
		s := mdhd.BodyStart
		if mp4FullBoxVersion(data, s) == 1 {
			if s+34 <= len(data) {
				timescale = binary.BigEndian.Uint32(data[s+20 : s+24])
				language = mp4Language(binary.BigEndian.Uint16(data[s+32 : s+34]))
			}
		} else if s+22 <= len(data) {
			timescale = binary.BigEndian.Uint32(data[s+12 : s+16])
			language = mp4Language(binary.BigEndian.Uint16(data[s+20 : s+22]))
		}
	}
	handler := ""
	if hdlr, ok := mp4FindBox(data, mdia.BodyStart, mdia.BodyEnd, "hdlr"); ok {
		if hdlr.BodyStart+12 <= len(data) {
			handler = string(data[hdlr.BodyStart+8 : hdlr.BodyStart+12])
		}
	}
	kind := "other"
	switch handler {
	case "vide":
		kind = "video"
	case "soun":
		kind = "audio"
	case "subt", "sbtl", "text", "clcp":
		kind = "subtitle"
	}
	minf, ok := mp4FindBox(data, mdia.BodyStart, mdia.BodyEnd, "minf")
	if !ok || timescale == 0 {
		return nil
	}
	stbl, ok := mp4FindBox(data, minf.BodyStart, minf.BodyEnd, "stbl")
	if !ok {
		return nil
	}
	tables := map[string]mp4Box{}
	for _, b := range mp4Boxes(data, stbl.BodyStart, stbl.BodyEnd) {
		tables[b.Kind] = b
	}
	codec := ""
	if stsd, ok := tables["stsd"]; ok {
		sd := stsd.BodyStart
		if sd+16 <= len(data) && binary.BigEndian.Uint32(data[sd+4:sd+8]) > 0 {
			codec = strings.TrimSpace(string(data[sd+12 : sd+16]))
		}
	}
	return &parsedMP4Track{id: trackID, kind: kind, codec: codec, language: language, timescale: timescale, data: data, tables: tables}
}

func mp4SampleTimes(data []byte, tables map[string]mp4Box) []uint64 {
	stts, ok := tables["stts"]
	if !ok {
		return nil
	}
	s := stts.BodyStart
	if s+8 > len(data) {
		return nil
	}
	count := int(binary.BigEndian.Uint32(data[s+4 : s+8]))
	times := make([]uint64, 0)
	var now uint64
	for i := 0; i < count && s+8+i*8+8 <= len(data); i++ {
		n := binary.BigEndian.Uint32(data[s+8+i*8 : s+12+i*8])
		delta := uint64(binary.BigEndian.Uint32(data[s+12+i*8 : s+16+i*8]))
		for j := uint32(0); j < n; j++ {
			times = append(times, now)
			now += delta
		}
	}
	return times
}

func mp4SampleSizes(data []byte, tables map[string]mp4Box, sampleCount int) []uint64 {
	stsz, ok := tables["stsz"]
	if !ok {
		return nil
	}
	s := stsz.BodyStart
	if s+12 > len(data) {
		return nil
	}
	uniform := binary.BigEndian.Uint32(data[s+4 : s+8])
	count := int(binary.BigEndian.Uint32(data[s+8 : s+12]))
	if uniform != 0 {
		out := make([]uint64, count)
		for i := range out {
			out[i] = uint64(uniform)
		}
		if sampleCount >= 0 && len(out) > sampleCount {
			out = out[:sampleCount]
		}
		return out
	}
	usable := count
	if sampleCount >= 0 && sampleCount < usable {
		usable = sampleCount
	}
	if s+12+usable*4 > len(data) {
		usable = (len(data) - (s + 12)) / 4
	}
	out := make([]uint64, usable)
	for i := 0; i < usable; i++ {
		out[i] = uint64(binary.BigEndian.Uint32(data[s+12+i*4 : s+16+i*4]))
	}
	return out
}

func mp4SampleOffsets(data []byte, tables map[string]mp4Box, sizes []uint64) []int64 {
	var chunkOffsets []int64
	if stco, ok := tables["stco"]; ok {
		s := stco.BodyStart
		if s+8 <= len(data) {
			n := int(binary.BigEndian.Uint32(data[s+4 : s+8]))
			for i := 0; i < n && s+8+i*4+4 <= len(data); i++ {
				chunkOffsets = append(chunkOffsets, int64(binary.BigEndian.Uint32(data[s+8+i*4:s+12+i*4])))
			}
		}
	} else if co64, ok := tables["co64"]; ok {
		s := co64.BodyStart
		if s+8 <= len(data) {
			n := int(binary.BigEndian.Uint32(data[s+4 : s+8]))
			for i := 0; i < n && s+8+i*8+8 <= len(data); i++ {
				chunkOffsets = append(chunkOffsets, int64(binary.BigEndian.Uint64(data[s+8+i*8:s+16+i*8])))
			}
		}
	} else {
		return nil
	}
	stsc, ok := tables["stsc"]
	if !ok {
		return nil
	}
	s := stsc.BodyStart
	if s+8 > len(data) {
		return nil
	}
	n := int(binary.BigEndian.Uint32(data[s+4 : s+8]))
	type run struct{ firstChunk, perChunk int }
	runs := make([]run, 0, n)
	for i := 0; i < n && s+8+i*12+12 <= len(data); i++ {
		first := int(binary.BigEndian.Uint32(data[s+8+i*12 : s+12+i*12]))
		per := int(binary.BigEndian.Uint32(data[s+12+i*12 : s+16+i*12]))
		runs = append(runs, run{first, per})
	}
	offsets := make([]int64, 0, len(sizes))
	sample := 0
	for r, rr := range runs {
		lastChunk := len(chunkOffsets)
		if r+1 < len(runs) {
			lastChunk = runs[r+1].firstChunk - 1
		}
		for chunk := rr.firstChunk; chunk <= lastChunk; chunk++ {
			if chunk-1 >= len(chunkOffsets) {
				break
			}
			pos := chunkOffsets[chunk-1]
			for j := 0; j < rr.perChunk; j++ {
				if sample >= len(sizes) {
					return offsets
				}
				offsets = append(offsets, pos)
				pos += int64(sizes[sample])
				sample++
			}
		}
	}
	return offsets
}

func mp4Keyframes(data []byte, tables map[string]mp4Box, timescale uint32) []reelKeyframe {
	times := mp4SampleTimes(data, tables)
	if len(times) == 0 {
		return nil
	}
	sizes := mp4SampleSizes(data, tables, len(times))
	offsets := mp4SampleOffsets(data, tables, sizes)
	usable := len(times)
	if len(offsets) < usable {
		usable = len(offsets)
	}
	sync := make([]int, 0)
	if stss, ok := tables["stss"]; ok {
		s := stss.BodyStart
		if s+8 <= len(data) {
			n := int(binary.BigEndian.Uint32(data[s+4 : s+8]))
			for i := 0; i < n && s+8+i*4+4 <= len(data); i++ {
				sync = append(sync, int(binary.BigEndian.Uint32(data[s+8+i*4:s+12+i*4]))-1)
			}
		}
	} else {
		for i := 0; i < usable; i++ {
			sync = append(sync, i)
		}
	}
	out := make([]reelKeyframe, 0, len(sync))
	for _, i := range sync {
		if i >= 0 && i < usable {
			out = append(out, reelKeyframe{TimeS: float64(times[i]) / float64(timescale), Offset: offsets[i]})
		}
	}
	return out
}

func mp4SubtitleEvents(data []byte, tables map[string]mp4Box, timescale uint32) []float64 {
	times := mp4SampleTimes(data, tables)
	if len(times) == 0 {
		return nil
	}
	sizes := mp4SampleSizes(data, tables, len(times))
	out := make([]float64, 0)
	for i := 0; i < len(times) && i < len(sizes); i++ {
		if sizes[i] > 2 {
			out = append(out, float64(times[i])/float64(timescale))
		}
	}
	return out
}

func mp4NeroChapters(data []byte, bodyStart int) []reelChapter {
	udta, ok := mp4FindBox(data, bodyStart, len(data), "udta")
	if !ok {
		return nil
	}
	chpl, ok := mp4FindBox(data, udta.BodyStart, udta.BodyEnd, "chpl")
	if !ok {
		return nil
	}
	s, e := chpl.BodyStart, chpl.BodyEnd
	if s+5 > e {
		return nil
	}
	version := data[s]
	p := s + 4
	if version != 0 {
		p += 4
	}
	if p >= e {
		return nil
	}
	count := int(data[p])
	p++
	out := make([]reelChapter, 0, count)
	for i := 0; i < count && p+9 <= e; i++ {
		start := binary.BigEndian.Uint64(data[p : p+8])
		length := int(data[p+8])
		if p+9+length > e {
			break
		}
		title := string(data[p+9 : p+9+length])
		var titlePtr *string
		if title != "" {
			titlePtr = &title
		}
		out = append(out, reelChapter{TimeS: float64(start) / 1e7, Title: titlePtr})
		p += 9 + length
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TimeS < out[j].TimeS })
	return out
}
