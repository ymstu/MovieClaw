package httpapi

import (
	"encoding/binary"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"testing"
)

func ebmlIDBytes(id int) []byte {
	n := (bits.Len(uint(id)) + 7) / 8
	if n == 0 {
		n = 1
	}
	out := make([]byte, n)
	for i := n - 1; i >= 0; i-- {
		out[i] = byte(id)
		id >>= 8
	}
	return out
}

func ebmlEl(id int, payload []byte) []byte {
	out := append([]byte{}, ebmlIDBytes(id)...)
	out = append(out, 0x01)
	var size [7]byte
	v := uint64(len(payload))
	for i := 6; i >= 0; i-- {
		size[i] = byte(v)
		v >>= 8
	}
	out = append(out, size[:]...)
	return append(out, payload...)
}

func ebmlUintBytes(id, value, width int) []byte {
	if width <= 0 {
		width = (bits.Len(uint(value)) + 7) / 8
		if width == 0 {
			width = 1
		}
	}
	buf := make([]byte, width)
	v := uint64(value)
	for i := width - 1; i >= 0; i-- {
		buf[i] = byte(v)
		v >>= 8
	}
	return ebmlEl(id, buf)
}

func ebmlStringBytes(id int, text string) []byte {
	return ebmlEl(id, []byte(text))
}

func ebmlTrack(number, kind int, codec, language, name string) []byte {
	body := append([]byte{}, ebmlUintBytes(0xD7, number, 0)...)
	body = append(body, ebmlUintBytes(0x83, kind, 0)...)
	body = append(body, ebmlStringBytes(0x86, codec)...)
	if language != "" {
		body = append(body, ebmlStringBytes(0x22B59C, language)...)
	}
	if name != "" {
		body = append(body, ebmlStringBytes(0x536E, name)...)
	}
	return ebmlEl(0xAE, body)
}

type mkvTestLayout struct {
	base            int
	clusterAbs      []int
	cuesAbs         [2]int
	tailSeekheadAbs int
	hasTailSeekhead bool
}

type mkvTestCluster struct {
	startMs  int
	bodySize int
}

type mkvTestChapter struct {
	ms    int
	title string
}

func buildMKVTestFile(t *testing.T, path string, durationMs int, clusters []mkvTestCluster, subtitleMs []int, chapters []mkvTestChapter, cuesInSeekhead, tailSeekhead bool) mkvTestLayout {
	t.Helper()
	infoBody := append([]byte{}, ebmlUintBytes(0x2AD7B1, 1_000_000, 0)...)
	dur := make([]byte, 8)
	binary.BigEndian.PutUint64(dur, math.Float64bits(float64(durationMs)))
	infoBody = append(infoBody, ebmlEl(0x4489, dur)...)
	info := ebmlEl(0x1549A966, infoBody)

	tracksBody := append([]byte{}, ebmlTrack(1, 1, "V_MPEGH/ISO/HEVC", "", "")...)
	tracksBody = append(tracksBody, ebmlTrack(2, 2, "A_AAC", "eng", "")...)
	tracksBody = append(tracksBody, ebmlTrack(3, 17, "S_HDMV/PGS", "chi", "简体")...)
	tracks := ebmlEl(0x1654AE6B, tracksBody)

	var atoms []byte
	for _, ch := range chapters {
		atomBody := append([]byte{}, ebmlUintBytes(0x91, ch.ms*1_000_000, 0)...)
		atomBody = append(atomBody, ebmlEl(0x80, ebmlStringBytes(0x85, ch.title))...)
		atoms = append(atoms, ebmlEl(0xB6, atomBody)...)
	}
	chaptersEl := ebmlEl(0x1043A770, ebmlEl(0x45B9, atoms))

	clusterBytes := make([][]byte, 0, len(clusters))
	for _, c := range clusters {
		body := append([]byte{}, ebmlUintBytes(0xE7, c.startMs, 0)...)
		body = append(body, make([]byte, c.bodySize)...)
		clusterBytes = append(clusterBytes, ebmlEl(0x1F43B675, body))
	}

	seekhead := func(pos map[int]int) []byte {
		var entries []byte
		for _, elementID := range []int{0x1549A966, 0x1654AE6B, 0x1043A770, 0x1C53BB6B, 0x114D9B74} {
			if elementID == 0x1C53BB6B && !cuesInSeekhead {
				continue
			}
			if elementID == 0x114D9B74 && !tailSeekhead {
				continue
			}
			body := append([]byte{}, ebmlEl(0x53AB, ebmlIDBytes(elementID))...)
			body = append(body, ebmlUintBytes(0x53AC, pos[elementID], 8)...)
			entries = append(entries, ebmlEl(0x4DBB, body)...)
		}
		return ebmlEl(0x114D9B74, entries)
	}

	headLen := len(seekhead(map[int]int{}))
	pos := map[int]int{}
	cursor := headLen
	pos[0x1549A966] = cursor
	cursor += len(info)
	pos[0x1654AE6B] = cursor
	cursor += len(tracks)
	pos[0x1043A770] = cursor
	cursor += len(chaptersEl)
	clusterPos := make([]int, 0, len(clusterBytes))
	for _, cb := range clusterBytes {
		clusterPos = append(clusterPos, cursor)
		cursor += len(cb)
	}
	clusterOf := func(ms int) int {
		idx := 0
		for i, c := range clusters {
			if c.startMs <= ms {
				idx = i
			}
		}
		return clusterPos[idx]
	}
	var points []byte
	for i, c := range clusters {
		body := append([]byte{}, ebmlUintBytes(0xB3, c.startMs, 0)...)
		tp := append([]byte{}, ebmlUintBytes(0xF7, 1, 0)...)
		tp = append(tp, ebmlUintBytes(0xF1, clusterPos[i], 8)...)
		body = append(body, ebmlEl(0xB7, tp)...)
		points = append(points, ebmlEl(0xBB, body)...)
	}
	for _, ms := range subtitleMs {
		body := append([]byte{}, ebmlUintBytes(0xB3, ms, 0)...)
		tp := append([]byte{}, ebmlUintBytes(0xF7, 3, 0)...)
		tp = append(tp, ebmlUintBytes(0xF1, clusterOf(ms), 8)...)
		body = append(body, ebmlEl(0xB7, tp)...)
		points = append(points, ebmlEl(0xBB, body)...)
	}
	cues := ebmlEl(0x1C53BB6B, points)
	pos[0x1C53BB6B] = cursor
	var tail []byte
	hasTail := false
	tailAbs := 0
	if tailSeekhead {
		pos[0x114D9B74] = cursor + len(cues)
		tailAbs = pos[0x114D9B74]
		hasTail = true
		var entries []byte
		for _, p := range clusterPos {
			body := append([]byte{}, ebmlEl(0x53AB, ebmlIDBytes(0x1F43B675))...)
			body = append(body, ebmlUintBytes(0x53AC, p, 8)...)
			entries = append(entries, ebmlEl(0x4DBB, body)...)
		}
		tail = ebmlEl(0x114D9B74, entries)
	}
	segmentBody := append([]byte{}, seekhead(pos)...)
	segmentBody = append(segmentBody, info...)
	segmentBody = append(segmentBody, tracks...)
	segmentBody = append(segmentBody, chaptersEl...)
	for _, cb := range clusterBytes {
		segmentBody = append(segmentBody, cb...)
	}
	segmentBody = append(segmentBody, cues...)
	segmentBody = append(segmentBody, tail...)

	ebml := ebmlEl(0x1A45DFA3, ebmlStringBytes(0x4282, "matroska"))
	segHeader := append([]byte{}, ebmlIDBytes(0x18538067)...)
	segHeader = append(segHeader, 0x01)
	var sz [7]byte
	v := uint64(len(segmentBody))
	for i := 6; i >= 0; i-- {
		sz[i] = byte(v)
		v >>= 8
	}
	segHeader = append(segHeader, sz[:]...)
	if err := os.WriteFile(path, append(append([]byte{}, ebml...), append(segHeader, segmentBody...)...), 0o644); err != nil {
		t.Fatal(err)
	}
	base := len(ebml) + len(segHeader)
	clusterAbs := make([]int, len(clusterPos))
	for i, p := range clusterPos {
		clusterAbs[i] = base + p
	}
	return mkvTestLayout{
		base:            base,
		clusterAbs:      clusterAbs,
		cuesAbs:         [2]int{base + pos[0x1C53BB6B], base + pos[0x1C53BB6B] + len(cues)},
		tailSeekheadAbs: base + tailAbs,
		hasTailSeekhead: hasTail,
	}
}

func TestReelContainerMatroskaIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "film.mkv")
	layout := buildMKVTestFile(t, path, 600_000,
		[]mkvTestCluster{{0, 1000}, {2000, 3000}, {4000, 500}},
		[]int{1500, 2500, 4100},
		[]mkvTestChapter{{0, "开场"}, {4000, "第二幕"}},
		true, false)
	idx := readReelContainerIndex(path)
	if idx == nil {
		t.Fatal("index nil")
	}
	if idx.Container != "matroska" {
		t.Fatalf("container=%s", idx.Container)
	}
	if math.Abs(idx.DurationS-600.0) > 1e-6 {
		t.Fatalf("duration=%v", idx.DurationS)
	}
	if len(idx.Keyframes) != 3 {
		t.Fatalf("keyframes=%+v", idx.Keyframes)
	}
	for i, wantTime := range []float64{0, 2, 4} {
		if idx.Keyframes[i].TimeS != wantTime || idx.Keyframes[i].Offset != int64(layout.clusterAbs[i]) {
			t.Fatalf("kf[%d]=%+v want time %v offset %d", i, idx.Keyframes[i], wantTime, layout.clusterAbs[i])
		}
	}
	subs := idx.SubtitleEvents[3]
	if len(subs) != 3 || subs[0] != 1.5 || subs[1] != 2.5 || subs[2] != 4.1 {
		t.Fatalf("subtitle events=%v", idx.SubtitleEvents)
	}
	if len(idx.Chapters) != 2 || idx.Chapters[0].TimeS != 0 || idx.Chapters[0].Title == nil || *idx.Chapters[0].Title != "开场" || idx.Chapters[1].TimeS != 4 || *idx.Chapters[1].Title != "第二幕" {
		t.Fatalf("chapters=%+v", idx.Chapters)
	}
	if idx.HeadEnd != int64(layout.clusterAbs[0]) {
		t.Fatalf("headEnd=%d want %d", idx.HeadEnd, layout.clusterAbs[0])
	}
	if idx.IndexRange == nil || idx.IndexRange[0] != int64(layout.cuesAbs[0]) || idx.IndexRange[1] != int64(layout.cuesAbs[1]) {
		t.Fatalf("indexRange=%v want %v", idx.IndexRange, layout.cuesAbs)
	}
	if len(idx.Tracks) != 3 {
		t.Fatalf("tracks=%+v", idx.Tracks)
	}
	wantTracks := []struct {
		number int
		kind   string
		order  int
		lang   string
	}{
		{1, "video", 0, ""},
		{2, "audio", 0, "eng"},
		{3, "subtitle", 0, "chi"},
	}
	for i, w := range wantTracks {
		tr := idx.Tracks[i]
		lang := ""
		if tr.Language != nil {
			lang = *tr.Language
		}
		if tr.Number != w.number || tr.Kind != w.kind || tr.Order != w.order || lang != w.lang {
			t.Fatalf("track[%d]=%+v want %+v", i, tr, w)
		}
	}
}

func TestReelContainerMatroskaUnsupportedCases(t *testing.T) {
	dir := t.TempDir()
	noIndex := filepath.Join(dir, "noindex.mkv")
	buildMKVTestFile(t, noIndex, 10_000, []mkvTestCluster{{0, 10}}, nil, nil, false, false)
	if readReelContainerIndex(noIndex) != nil {
		t.Fatal("cues missing from seekhead should be unsupported")
	}

	disguised := filepath.Join(dir, "disguised.mp4")
	buildMKVTestFile(t, disguised, 600_000, []mkvTestCluster{{0, 1000}, {2000, 3000}}, nil, nil, true, false)
	idx := readReelContainerIndex(disguised)
	if idx == nil || idx.Container != "matroska" {
		t.Fatalf("magic sniffing failed: %+v", idx)
	}

	truncated := filepath.Join(dir, "truncated.mkv")
	layout := buildMKVTestFile(t, truncated, 10_000,
		[]mkvTestCluster{{0, 1000}, {2000, 3000}, {4000, 500}}, []int{1500}, nil, true, false)
	data, err := os.ReadFile(truncated)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(truncated, data[:layout.clusterAbs[len(layout.clusterAbs)-1]+100], 0o644); err != nil {
		t.Fatal(err)
	}
	if readReelContainerIndex(truncated) != nil {
		t.Fatal("truncated file should be unsupported")
	}

	garbage := filepath.Join(dir, "fake.mkv")
	if err := os.WriteFile(garbage, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if readReelContainerIndex(garbage) != nil {
		t.Fatal("garbage mkv should be unsupported")
	}

	unsupported := filepath.Join(dir, "clip.ts")
	if err := os.WriteFile(unsupported, make([]byte, 188*10), 0o644); err != nil {
		t.Fatal(err)
	}
	if readReelContainerIndex(unsupported) != nil {
		t.Fatal("ts should be unsupported")
	}
}

func TestReelContainerMatroskaTruncatedTailSeekheadSkipped(t *testing.T) {
	for _, keep := range []int{20, 0} {
		dir := t.TempDir()
		path := filepath.Join(dir, "tail.mkv")
		layout := buildMKVTestFile(t, path, 10_000,
			[]mkvTestCluster{{0, 1000}, {2000, 3000}, {4000, 500}},
			[]int{1500, 4100},
			[]mkvTestChapter{{0, "开场"}},
			true, true)
		if !layout.hasTailSeekhead {
			t.Fatal("expected tail seekhead")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data[:layout.tailSeekheadAbs+keep], 0o644); err != nil {
			t.Fatal(err)
		}
		idx := readReelContainerIndex(path)
		if idx == nil {
			t.Fatalf("keep=%d: index nil", keep)
		}
		if len(idx.Keyframes) != 3 || idx.Keyframes[0].Offset != int64(layout.clusterAbs[0]) || idx.Keyframes[2].Offset != int64(layout.clusterAbs[2]) {
			t.Fatalf("keep=%d keyframes=%+v", keep, idx.Keyframes)
		}
		subs := idx.SubtitleEvents[3]
		if len(subs) != 2 || subs[0] != 1.5 || subs[1] != 4.1 {
			t.Fatalf("keep=%d subs=%v", keep, idx.SubtitleEvents)
		}
		if idx.IndexRange == nil || idx.IndexRange[0] != int64(layout.cuesAbs[0]) || idx.IndexRange[1] != int64(layout.cuesAbs[1]) {
			t.Fatalf("keep=%d indexRange=%v", keep, idx.IndexRange)
		}
	}
}

// --- MP4 synthetic fixtures ---------------------------------------------------

func mp4TestBox(kind string, payload []byte) []byte {
	out := make([]byte, 8, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(8+len(payload)))
	copy(out[4:8], kind)
	return append(out, payload...)
}

func mp4FullBox(kind string, payload []byte, version byte) []byte {
	body := make([]byte, 4, 4+len(payload))
	body[0] = version
	return mp4TestBox(kind, append(body, payload...))
}

func mp4U32(v uint32) []byte {
	out := make([]byte, 4)
	binary.BigEndian.PutUint32(out, v)
	return out
}

func mp4U64(v uint64) []byte {
	out := make([]byte, 8)
	binary.BigEndian.PutUint64(out, v)
	return out
}

func mp4U16(v uint16) []byte {
	out := make([]byte, 2)
	binary.BigEndian.PutUint16(out, v)
	return out
}

func mp4TrakTest(trackID int, handler, codec string, timescale int, deltas, sizes, chunkOffsets []int, perChunk int, sync []int) []byte {
	tkhdBody := append([]byte{}, mp4U32(0)...)
	tkhdBody = append(tkhdBody, mp4U32(0)...)
	tkhdBody = append(tkhdBody, mp4U32(uint32(trackID))...)
	tkhdBody = append(tkhdBody, mp4U32(0)...)
	tkhdBody = append(tkhdBody, make([]byte, 64)...)
	tkhd := mp4FullBox("tkhd", tkhdBody, 0)
	lang := uint16(((int('c') - 0x60) << 10) | ((int('h') - 0x60) << 5) | (int('i') - 0x60))
	total := 0
	for _, d := range deltas {
		total += d
	}
	mdhdBody := append([]byte{}, mp4U32(0)...)
	mdhdBody = append(mdhdBody, mp4U32(0)...)
	mdhdBody = append(mdhdBody, mp4U32(uint32(timescale))...)
	mdhdBody = append(mdhdBody, mp4U32(uint32(total))...)
	mdhdBody = append(mdhdBody, mp4U16(lang)...)
	mdhdBody = append(mdhdBody, mp4U16(0)...)
	mdhd := mp4FullBox("mdhd", mdhdBody, 0)
	hdlrBody := append([]byte{}, mp4U32(0)...)
	hdlrBody = append(hdlrBody, []byte(handler)...)
	hdlrBody = append(hdlrBody, make([]byte, 13)...)
	hdlr := mp4FullBox("hdlr", hdlrBody, 0)
	stsdPayload := append([]byte{}, mp4U32(1)...)
	stsdPayload = append(stsdPayload, mp4TestBox(codec, make([]byte, 16))...)
	stsd := mp4FullBox("stsd", stsdPayload, 0)
	sttsPayload := append([]byte{}, mp4U32(uint32(len(deltas)))...)
	for _, d := range deltas {
		sttsPayload = append(sttsPayload, mp4U32(1)...)
		sttsPayload = append(sttsPayload, mp4U32(uint32(d))...)
	}
	stts := mp4FullBox("stts", sttsPayload, 0)
	stszPayload := append([]byte{}, mp4U32(0)...)
	stszPayload = append(stszPayload, mp4U32(uint32(len(sizes)))...)
	for _, s := range sizes {
		stszPayload = append(stszPayload, mp4U32(uint32(s))...)
	}
	stsz := mp4FullBox("stsz", stszPayload, 0)
	stscPayload := append([]byte{}, mp4U32(1)...)
	stscPayload = append(stscPayload, mp4U32(1)...)
	stscPayload = append(stscPayload, mp4U32(uint32(perChunk))...)
	stscPayload = append(stscPayload, mp4U32(1)...)
	stsc := mp4FullBox("stsc", stscPayload, 0)
	stcoPayload := append([]byte{}, mp4U32(uint32(len(chunkOffsets)))...)
	for _, o := range chunkOffsets {
		stcoPayload = append(stcoPayload, mp4U32(uint32(o))...)
	}
	stco := mp4FullBox("stco", stcoPayload, 0)
	tables := append([]byte{}, stsd...)
	tables = append(tables, stts...)
	tables = append(tables, stsz...)
	tables = append(tables, stsc...)
	tables = append(tables, stco...)
	if sync != nil {
		stssPayload := append([]byte{}, mp4U32(uint32(len(sync)))...)
		for _, s := range sync {
			stssPayload = append(stssPayload, mp4U32(uint32(s))...)
		}
		tables = append(tables, mp4FullBox("stss", stssPayload, 0)...)
	}
	minf := mp4TestBox("minf", mp4TestBox("stbl", tables))
	mdia := mp4TestBox("mdia", append(append(append([]byte{}, mdhd...), hdlr...), minf...))
	return mp4TestBox("trak", append(append([]byte{}, tkhd...), mdia...))
}

type mp4TestLayout struct {
	keyframeOffsets []int
	mdatBody        int
	moov            [2]int
}

func buildMP4TestFile(t *testing.T, path string, moovFirst bool) mp4TestLayout {
	t.Helper()
	videoSizes := []int{5000, 100, 100, 4000, 100, 100}
	subSizes := []int{20, 2, 30, 2}
	ftyp := mp4TestBox("ftyp", []byte("isom\x00\x00\x02\x00isomavc1"))
	moov := func(videoChunks, subChunks []int) []byte {
		mvhdBody := append([]byte{}, mp4U32(0)...)
		mvhdBody = append(mvhdBody, mp4U32(0)...)
		mvhdBody = append(mvhdBody, mp4U32(1000)...)
		mvhdBody = append(mvhdBody, mp4U32(6000)...)
		mvhdBody = append(mvhdBody, make([]byte, 80)...)
		mvhd := mp4FullBox("mvhd", mvhdBody, 0)
		video := mp4TrakTest(1, "vide", "hvc1", 1000,
			[]int{1000, 1000, 1000, 1000, 1000, 1000},
			videoSizes, videoChunks, 3, []int{1, 4})
		subs := mp4TrakTest(2, "sbtl", "tx3g", 1000,
			[]int{1000, 1500, 1000, 2500},
			subSizes, subChunks, 1, nil)
		chplPayload := append([]byte{}, mp4U32(0)...)
		chplPayload = append(chplPayload, 2)
		chplPayload = append(chplPayload, mp4U64(0)...)
		chplPayload = append(chplPayload, 2)
		chplPayload = append(chplPayload, []byte("OP")...)
		chplPayload = append(chplPayload, mp4U64(30_000_000)...)
		chplPayload = append(chplPayload, 3)
		chplPayload = append(chplPayload, []byte("ACT")...)
		chpl := mp4FullBox("chpl", chplPayload, 1)
		body := append([]byte{}, mvhd...)
		body = append(body, video...)
		body = append(body, subs...)
		body = append(body, mp4TestBox("udta", chpl)...)
		return mp4TestBox("moov", body)
	}
	moovLen := len(moov([]int{0, 0}, []int{0, 0, 0, 0}))
	var media []byte
	for _, s := range videoSizes[:3] {
		media = append(media, make([]byte, s)...)
		for i := len(media) - s; i < len(media); i++ {
			media[i] = 0x11
		}
	}
	for _, s := range subSizes {
		start := len(media)
		media = append(media, make([]byte, s)...)
		for i := start; i < len(media); i++ {
			media[i] = 0x22
		}
	}
	for _, s := range videoSizes[3:] {
		start := len(media)
		media = append(media, make([]byte, s)...)
		for i := start; i < len(media); i++ {
			media[i] = 0x33
		}
	}
	mdatHeader := 8
	mdatStart := len(ftyp)
	if moovFirst {
		mdatStart += moovLen
	}
	body := mdatStart + mdatHeader
	v1 := body
	var subChunks []int
	p := v1
	for _, s := range videoSizes[:3] {
		p += s
	}
	for _, s := range subSizes {
		subChunks = append(subChunks, p)
		p += s
	}
	v2 := p
	moovBytes := moov([]int{v1, v2}, subChunks)
	mdat := mp4TestBox("mdat", media)
	var data []byte
	if moovFirst {
		data = append(append(append([]byte{}, ftyp...), moovBytes...), mdat...)
	} else {
		data = append(append(append([]byte{}, ftyp...), mdat...), moovBytes...)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	moovStart := len(ftyp)
	if !moovFirst {
		moovStart += len(mdat)
	}
	return mp4TestLayout{
		keyframeOffsets: []int{v1, v2},
		mdatBody:        body,
		moov:            [2]int{moovStart, moovStart + len(moovBytes)},
	}
}

func TestReelContainerMP4Index(t *testing.T) {
	for _, moovFirst := range []bool{true, false} {
		path := filepath.Join(t.TempDir(), "episode.mp4")
		layout := buildMP4TestFile(t, path, moovFirst)
		idx := readReelContainerIndex(path)
		if idx == nil {
			t.Fatalf("moovFirst=%v: index nil", moovFirst)
		}
		if idx.Container != "mp4" {
			t.Fatalf("container=%s", idx.Container)
		}
		if math.Abs(idx.DurationS-6.0) > 1e-6 {
			t.Fatalf("duration=%v", idx.DurationS)
		}
		if len(idx.Keyframes) != 2 ||
			idx.Keyframes[0].TimeS != 0 || idx.Keyframes[0].Offset != int64(layout.keyframeOffsets[0]) ||
			idx.Keyframes[1].TimeS != 3 || idx.Keyframes[1].Offset != int64(layout.keyframeOffsets[1]) {
			t.Fatalf("keyframes=%+v want offsets %v", idx.Keyframes, layout.keyframeOffsets)
		}
		subs := idx.SubtitleEvents[2]
		if len(subs) != 2 || subs[0] != 0.0 || subs[1] != 2.5 {
			t.Fatalf("subtitle events=%v", idx.SubtitleEvents)
		}
		if len(idx.Chapters) != 2 || idx.Chapters[0].TimeS != 0 || idx.Chapters[0].Title == nil || *idx.Chapters[0].Title != "OP" ||
			idx.Chapters[1].TimeS != 3 || *idx.Chapters[1].Title != "ACT" {
			t.Fatalf("chapters=%+v", idx.Chapters)
		}
		if len(idx.Tracks) != 2 {
			t.Fatalf("tracks=%+v", idx.Tracks)
		}
		video, sub := idx.Tracks[0], idx.Tracks[1]
		if video.Kind != "video" || video.Codec != "hvc1" || video.Language == nil || *video.Language != "chi" {
			t.Fatalf("video track=%+v", video)
		}
		if sub.Kind != "subtitle" || sub.Codec != "tx3g" || sub.Language == nil || *sub.Language != "chi" {
			t.Fatalf("sub track=%+v", sub)
		}
		if moovFirst {
			if idx.HeadEnd != int64(layout.moov[1]) || idx.IndexRange != nil {
				t.Fatalf("moov-first headEnd=%d indexRange=%v", idx.HeadEnd, idx.IndexRange)
			}
		} else {
			if idx.HeadEnd != int64(layout.mdatBody) {
				t.Fatalf("mdat-first headEnd=%d want %d", idx.HeadEnd, layout.mdatBody)
			}
			if idx.IndexRange == nil || idx.IndexRange[0] != int64(layout.moov[0]) || idx.IndexRange[1] != int64(layout.moov[1]) {
				t.Fatalf("mdat-first indexRange=%v want %v", idx.IndexRange, layout.moov)
			}
		}
	}
}
