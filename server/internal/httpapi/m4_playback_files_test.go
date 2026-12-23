package httpapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func m4Token(t *testing.T, app *App, fileID int64) string {
	t.Helper()
	token, err := app.signStreamToken(context.Background(), 0, fileID, time.Now().Unix()+3600)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return token
}

func m4MPLS(items ...[3]any) []byte {
	body := new(bytes.Buffer)
	body.Write([]byte{0, 0})
	_ = binary.Write(body, binary.BigEndian, uint16(len(items)))
	body.Write([]byte{0, 0})
	for _, item := range items {
		clipID := item[0].(string)
		inTime := item[1].(uint32)
		outTime := item[2].(uint32)
		core := new(bytes.Buffer)
		core.WriteString(clipID)
		core.WriteString("M2TS")
		core.Write([]byte{0, 0, 0})
		_ = binary.Write(core, binary.BigEndian, inTime)
		_ = binary.Write(core, binary.BigEndian, outTime)
		_ = binary.Write(body, binary.BigEndian, uint16(core.Len()))
		body.Write(core.Bytes())
	}
	out := new(bytes.Buffer)
	out.WriteString("MPLS0100")
	_ = binary.Write(out, binary.BigEndian, uint32(20))
	out.Write(make([]byte, 8))
	_ = binary.Write(out, binary.BigEndian, uint32(body.Len()))
	out.Write(body.Bytes())
	return out.Bytes()
}

func m4CLPIWithEPMap(streams map[int][]int) []byte {
	pids := make([]int, 0, len(streams))
	for pid := range streams {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	entryArea := 2 + 12*len(pids)
	var entries bytes.Buffer
	var tables bytes.Buffer
	for _, pid := range pids {
		ptsList := append([]int(nil), streams[pid]...)
		sort.Ints(ptsList)
		type coarse struct{ fineFrom, ptsCoarse int }
		var coarseRows []coarse
		var fine []int
		for _, pts := range ptsList {
			pc := pts >> 18
			if len(coarseRows) == 0 || coarseRows[len(coarseRows)-1].ptsCoarse != pc {
				coarseRows = append(coarseRows, coarse{len(fine), pc})
			}
			fine = append(fine, (pts>>8)&0x7FF)
		}
		table := new(bytes.Buffer)
		fineStart := 4 + 8*len(coarseRows)
		_ = binary.Write(table, binary.BigEndian, uint32(fineStart))
		for _, cr := range coarseRows {
			raw := (uint64(cr.fineFrom) << 46) | (uint64(cr.ptsCoarse) << 32)
			_ = binary.Write(table, binary.BigEndian, raw)
		}
		for _, pf := range fine {
			_ = binary.Write(table, binary.BigEndian, uint32(pf)<<17)
		}
		startAddr := entryArea + tables.Len()
		raw := new(big.Int)
		raw.Or(raw, new(big.Int).Lsh(big.NewInt(int64(pid)), 80))
		raw.Or(raw, new(big.Int).Lsh(big.NewInt(1), 66))
		raw.Or(raw, new(big.Int).Lsh(big.NewInt(int64(len(coarseRows))), 50))
		raw.Or(raw, new(big.Int).Lsh(big.NewInt(int64(len(fine))), 32))
		raw.Or(raw, big.NewInt(int64(startAddr)))
		entry := make([]byte, 12)
		raw.FillBytes(entry)
		entries.Write(entry)
		tables.Write(table.Bytes())
	}
	epMap := new(bytes.Buffer)
	epMap.Write([]byte{0, byte(len(pids))})
	epMap.Write(entries.Bytes())
	epMap.Write(tables.Bytes())
	cpiBody := new(bytes.Buffer)
	cpiBody.Write([]byte{0, 1})
	cpiBody.Write(epMap.Bytes())
	out := new(bytes.Buffer)
	out.WriteString("HDMV0200")
	out.Write(make([]byte, 8))
	_ = binary.Write(out, binary.BigEndian, uint32(28))
	out.Write(make([]byte, 8))
	_ = binary.Write(out, binary.BigEndian, uint32(cpiBody.Len()))
	out.Write(cpiBody.Bytes())
	return out.Bytes()
}

func m4FixtureDisc(t *testing.T, dir string) string {
	t.Helper()
	disc := filepath.Join(dir, "Movie (2020)")
	for _, sub := range []string{"BDMV/PLAYLIST", "BDMV/STREAM", "BDMV/CLIPINF"} {
		if err := os.MkdirAll(filepath.Join(disc, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, clip := range []string{"00001", "00002"} {
		if err := os.WriteFile(filepath.Join(disc, "BDMV", "STREAM", clip+".m2ts"),
			bytes.Repeat([]byte("M2TS"), 64), 0o644); err != nil {
			t.Fatal(err)
		}
		pts := make([]int, 75)
		for k := range pts {
			pts[k] = 45000 * 4 * k
		}
		if err := os.WriteFile(filepath.Join(disc, "BDMV", "CLIPINF", clip+".clpi"),
			m4CLPIWithEPMap(map[int][]int{0x1011: pts}), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mpls := m4MPLS(
		[3]any{"00001", uint32(0), uint32(45000 * 300)},
		[3]any{"00002", uint32(0), uint32(45000 * 300)},
	)
	if err := os.WriteFile(filepath.Join(disc, "BDMV", "PLAYLIST", "00001.mpls"), mpls, 0o644); err != nil {
		t.Fatal(err)
	}
	return disc
}

func TestM4PlaybackFontsCacheAndValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	dir := t.TempDir()
	media := writeMediaFile(t, dir, "movie.mkv", []byte("fake"))
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE ignored_at IS NULL ORDER BY id LIMIT 1`).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	setFileRow(t, app, fileID, media, "mkv")
	fontDir := filepath.Join(app.Cfg.PlaybackSubsCacheDir, "fonts", jsonNumber(fileID))
	if err := os.MkdirAll(fontDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fontDir, "Noto Sans.ttf"), []byte("FONT-BYTES"), 0o644); err != nil {
		t.Fatal(err)
	}
	token := m4Token(t, app, fileID)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/"+jsonNumber(fileID)+"/fonts?token="+token, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("fonts list status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	fonts := data["fonts"].([]any)
	if len(fonts) != 1 || !strings.Contains(fonts[0].(string), "Noto%20Sans.ttf") {
		t.Fatalf("fonts=%v", data)
	}
	fontURL := fonts[0].(string)
	rec = doRequest(t, app, http.MethodGet, fontURL, "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "FONT-BYTES" {
		t.Fatalf("font get status=%d body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "font/sfnt" {
		t.Fatalf("font content-type=%q", ct)
	}
	// Path traversal and bad names never resolve to the cache file.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/files/"+jsonNumber(fileID)+"/fonts/..%2FNoto%20Sans.ttf?token="+token, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("traversal status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/files/"+jsonNumber(fileID)+"/fonts?token=forged.xx", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("bad token status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["message_key"] != "errors.playback.fontUrlExpired" {
		t.Fatalf("bad token body=%s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/files/999999/fonts?token=forged.xx", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing file status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Empty cache for a file pointing at nothing: no fonts, no ffmpeg wait.
	var otherID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE id != ? AND ignored_at IS NULL ORDER BY id LIMIT 1`, fileID).Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	setFileRow(t, app, otherID, filepath.Join(dir, "missing.mkv"), "mkv")
	token2 := m4Token(t, app, otherID)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/files/"+jsonNumber(otherID)+"/fonts?token="+token2, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty fonts status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec)["fonts"].([]any); len(got) != 0 {
		t.Fatalf("empty fonts=%v", got)
	}
}

func jsonNumber(v int64) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestM4PlaybackDiscFolderAndBlurayManifest(t *testing.T) {
	app := newAcceptanceTestApp(t)
	dir := t.TempDir()
	disc := m4FixtureDisc(t, dir)
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE ignored_at IS NULL ORDER BY id LIMIT 1`).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	setFileRow(t, app, fileID, disc, "bluray")
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET audio_streams = ? WHERE id = ?`,
		`[{"codec":"aac","channels":2,"language":"eng","pid":4352,"default":true}]`, fileID); err != nil {
		t.Fatal(err)
	}
	token := m4Token(t, app, fileID)
	base := "/api/v1/playback/files/" + jsonNumber(fileID)

	rec := doRequest(t, app, http.MethodGet, base+"/disc?token="+token, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("disc list status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["playlist"] != "00001.mpls" {
		t.Fatalf("disc playlist=%v", data["playlist"])
	}
	files := data["files"].([]any)
	paths := map[string]string{}
	for _, raw := range files {
		f := raw.(map[string]any)
		paths[f["path"].(string)] = f["url"].(string)
	}
	for _, want := range []string{
		"BDMV/PLAYLIST/00001.mpls", "BDMV/CLIPINF/00001.clpi",
		"BDMV/STREAM/00001.m2ts", "BDMV/STREAM/00002.m2ts",
	} {
		if _, ok := paths[want]; !ok {
			t.Fatalf("missing disc file %s in %v", want, paths)
		}
	}
	clipURL := paths["BDMV/STREAM/00001.m2ts"]
	part := doRequest(t, app, http.MethodGet, clipURL, "", map[string]string{"Range": "bytes=0-3"})
	if part.Code != http.StatusPartialContent || part.Body.String() != "M2TS" {
		t.Fatalf("disc range status=%d body=%q", part.Code, part.Body.String())
	}
	bad := doRequest(t, app, http.MethodGet, base+"/disc/BDMV/STREAM/99999.m2ts?token="+token, "", nil)
	if bad.Code != http.StatusNotFound || !strings.Contains(bad.Body.String(), "discFileMissing") {
		t.Fatalf("bad disc path status=%d body=%s", bad.Code, bad.Body.String())
	}
	bad = doRequest(t, app, http.MethodGet, base+"/disc/BDMV/META/DL/bdmt_eng.xml?token="+token, "", nil)
	if bad.Code != http.StatusNotFound {
		t.Fatalf("non-whitelist status=%d body=%s", bad.Code, bad.Body.String())
	}

	rec = doRequest(t, app, http.MethodGet, base+"/bluray?token="+token, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bluray manifest status=%d body=%s", rec.Code, rec.Body.String())
	}
	manifest := dataMap(t, rec)
	if manifest["playlist"] != "00001.mpls" {
		t.Fatalf("bluray playlist=%v", manifest["playlist"])
	}
	clips := manifest["clips"].([]any)
	if len(clips) != 2 {
		t.Fatalf("clips=%v", clips)
	}
	first := clips[0].(map[string]any)
	pts := first["entry_pts"].([]any)
	spn := first["entry_spn"].([]any)
	if len(pts) != 75 || len(spn) != 75 {
		t.Fatalf("entry points len pts=%d spn=%d", len(pts), len(spn))
	}
	if pts[0].(float64) != 0 {
		t.Fatalf("first entry_pts=%v", pts[0])
	}
	audio := manifest["audio"].([]any)
	if len(audio) != 1 {
		t.Fatalf("audio=%v", audio)
	}
	a0 := audio[0].(map[string]any)
	if a0["ref"] != "embedded:0" || a0["pid"].(float64) != 4352 || a0["language"] != "eng" || a0["channels"].(float64) != 2 {
		t.Fatalf("audio view=%v", a0)
	}
	u := first["url"].(string)
	part = doRequest(t, app, http.MethodGet, u, "", map[string]string{"Range": "bytes=0-3"})
	if part.Code != http.StatusPartialContent || part.Body.String() != "M2TS" {
		t.Fatalf("bluray clip range status=%d body=%q", part.Code, part.Body.String())
	}
	missingClip := doRequest(t, app, http.MethodGet, base+"/bluray/2?token="+token, "", nil)
	if missingClip.Code != http.StatusNotFound || !strings.Contains(missingClip.Body.String(), "clipMissing") {
		t.Fatalf("missing clip status=%d body=%s", missingClip.Code, missingClip.Body.String())
	}
	// Non-disc container is rejected for disc endpoints.
	plain := writeMediaFile(t, dir, "plain.mkv", []byte("x"))
	var plainID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE id != ? AND ignored_at IS NULL ORDER BY id LIMIT 1`, fileID).Scan(&plainID); err != nil {
		t.Fatal(err)
	}
	setFileRow(t, app, plainID, plain, "mkv")
	plainToken := m4Token(t, app, plainID)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/files/"+jsonNumber(plainID)+"/disc?token="+plainToken, "", nil)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "notDiscDirectory") {
		t.Fatalf("non-disc status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// --- minimal UDF image builder for ISO bluray tests ---

type m4UDF struct {
	metadata   bool
	sectors    map[int][]byte
	nextPhys   int
	metaBlocks []int
	metaRef    uint16
}

const m4Sector = 2048
const m4PartStart = 300

type m4FileSpec struct {
	data []byte
	size int64
}

func newM4UDF(metadata bool) *m4UDF {
	ref := uint16(0)
	if metadata {
		ref = 1
	}
	return &m4UDF{metadata: metadata, sectors: map[int][]byte{}, metaRef: ref}
}

func (u *m4UDF) allocPhys(count int) int {
	block := u.nextPhys
	u.nextPhys += count
	return block
}

func (u *m4UDF) metaBlock() int {
	phys := u.allocPhys(1)
	if !u.metadata {
		return phys
	}
	u.metaBlocks = append(u.metaBlocks, phys)
	return len(u.metaBlocks) - 1
}

func (u *m4UDF) writePhys(block int, data []byte) {
	limit := len(data)
	if limit == 0 {
		limit = 1
	}
	for i := 0; i < limit; i += m4Sector {
		end := i + m4Sector
		var chunk []byte
		if end <= len(data) {
			chunk = data[i:end]
		} else {
			chunk = make([]byte, m4Sector)
			copy(chunk, data[i:])
		}
		u.sectors[m4PartStart+block+i/m4Sector] = chunk
	}
}

func (u *m4UDF) writeMeta(block int, data []byte) {
	if u.metadata {
		u.writePhys(u.metaBlocks[block], data)
	} else {
		u.writePhys(block, data)
	}
}

func m4Tag(id uint16) []byte {
	buf := make([]byte, m4Sector)
	binary.LittleEndian.PutUint16(buf[:2], id)
	return buf
}

func m4FE(size int64, ads []byte, adType uint16) []byte {
	fe := m4Tag(261)
	binary.LittleEndian.PutUint16(fe[34:36], adType)
	binary.LittleEndian.PutUint64(fe[56:64], uint64(size))
	binary.LittleEndian.PutUint32(fe[172:176], uint32(len(ads)))
	copy(fe[176:], ads)
	return fe
}

func (u *m4UDF) file(spec m4FileSpec) int {
	data := spec.data
	size := spec.size
	if size == 0 {
		size = int64(len(data))
	}
	blocks := (len(data) + m4Sector - 1) / m4Sector
	if blocks < 1 {
		blocks = 1
	}
	phys := u.allocPhys(blocks)
	u.writePhys(phys, data)
	ads := new(bytes.Buffer)
	_ = binary.Write(ads, binary.LittleEndian, uint32(len(data)))
	_ = binary.Write(ads, binary.LittleEndian, uint32(phys))
	if u.metadata {
		ads.Write([]byte{0, 0, 0, 0, 0, 0, 0, 0})
		feBlock := u.metaBlock()
		u.writeMeta(feBlock, m4FE(size, ads.Bytes(), 1))
		return feBlock
	}
	feBlock := u.metaBlock()
	u.writeMeta(feBlock, m4FE(size, ads.Bytes(), 0))
	return feBlock
}

func (u *m4UDF) fid(name string, block int, parent, isDir bool) []byte {
	var encoded []byte
	if name != "" {
		encoded = append([]byte{0x08}, []byte(name)...)
	}
	fid := make([]byte, 38)
	binary.LittleEndian.PutUint16(fid[:2], 257)
	chars := byte(0)
	if parent {
		chars |= 0x08
	}
	if isDir {
		chars |= 0x02
	}
	fid[18] = chars
	fid[19] = byte(len(encoded))
	binary.LittleEndian.PutUint32(fid[24:28], uint32(block))
	binary.LittleEndian.PutUint16(fid[28:30], u.metaRef)
	fid = append(fid, encoded...)
	for len(fid)%4 != 0 {
		fid = append(fid, 0)
	}
	return fid
}

func (u *m4UDF) directory(children map[string]struct {
	block int
	isDir bool
}) int {
	fids := new(bytes.Buffer)
	fids.Write(u.fid("", 0, true, true))
	names := make([]string, 0, len(children))
	for name := range children {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ch := children[name]
		fids.Write(u.fid(name, ch.block, false, ch.isDir))
	}
	dataBlock := u.metaBlock()
	u.writeMeta(dataBlock, fids.Bytes())
	ad := new(bytes.Buffer)
	_ = binary.Write(ad, binary.LittleEndian, uint32(fids.Len()))
	_ = binary.Write(ad, binary.LittleEndian, uint32(dataBlock))
	feBlock := u.metaBlock()
	u.writeMeta(feBlock, m4FE(int64(fids.Len()), ad.Bytes(), 0))
	return feBlock
}

func (u *m4UDF) tree(spec map[string]any) int {
	children := map[string]struct {
		block int
		isDir bool
	}{}
	for name, value := range spec {
		switch v := value.(type) {
		case map[string]any:
			children[name] = struct {
				block int
				isDir bool
			}{u.tree(v), true}
		case []byte:
			children[name] = struct {
				block int
				isDir bool
			}{u.file(m4FileSpec{data: v}), false}
		case m4FileSpec:
			children[name] = struct {
				block int
				isDir bool
			}{u.file(v), false}
		default:
			panic("unsupported UDF node")
		}
	}
	return u.directory(children)
}

func (u *m4UDF) build(spec map[string]any) []byte {
	root := u.tree(spec)
	fsd := m4Tag(256)
	binary.LittleEndian.PutUint32(fsd[404:408], uint32(root))
	binary.LittleEndian.PutUint16(fsd[408:410], u.metaRef)
	fsdBlock := u.metaBlock()
	u.writeMeta(fsdBlock, fsd)

	lvd := m4Tag(6)
	binary.LittleEndian.PutUint32(lvd[252:256], uint32(fsdBlock))
	binary.LittleEndian.PutUint16(lvd[256:258], u.metaRef)
	maps := []byte{1, 6, 0, 0, 0, 0}
	if u.metadata {
		metaFile := u.allocPhys(1)
		ads := new(bytes.Buffer)
		for _, phys := range u.metaBlocks {
			_ = binary.Write(ads, binary.LittleEndian, uint32(m4Sector))
			_ = binary.Write(ads, binary.LittleEndian, uint32(phys))
		}
		u.writePhys(metaFile, m4FE(int64(len(u.metaBlocks)*m4Sector), ads.Bytes(), 0))
		type2 := make([]byte, 64)
		type2[0], type2[1] = 2, 64
		binary.LittleEndian.PutUint32(type2[40:44], uint32(metaFile))
		maps = append(maps, type2...)
	}
	count := uint32(1)
	if u.metadata {
		count = 2
	}
	binary.LittleEndian.PutUint32(lvd[268:272], count)
	copy(lvd[440:], maps)
	pd := m4Tag(5)
	binary.LittleEndian.PutUint32(pd[188:192], m4PartStart)
	u.sectors[257] = pd
	u.sectors[258] = lvd
	u.sectors[259] = m4Tag(8)
	avdp := m4Tag(2)
	binary.LittleEndian.PutUint32(avdp[16:20], 3*m4Sector)
	binary.LittleEndian.PutUint32(avdp[20:24], 257)
	u.sectors[256] = avdp
	last := 0
	for sector := range u.sectors {
		if sector > last {
			last = sector
		}
	}
	out := make([]byte, (last+1)*m4Sector)
	for sector, data := range u.sectors {
		copy(out[sector*m4Sector:(sector+1)*m4Sector], data)
	}
	return out
}

func m4BlurayImage(t *testing.T, metadata bool) ([]byte, []byte, []byte) {
	t.Helper()
	first := bytes.Repeat([]byte{1}, 3*m4Sector+100)
	second := bytes.Repeat([]byte{2}, 2*m4Sector)
	clock := 45000
	makeCLPI := func(in, out int) []byte {
		pts := []int{}
		for k := 0; k < (out-in)/clock/2; k++ {
			pts = append(pts, in+clock*2*k)
		}
		return m4CLPIWithEPMap(map[int][]int{0x1011: pts})
	}
	clpi1 := makeCLPI(clock*10, clock*610)
	clpi2 := makeCLPI(clock*10, clock*310)
	decoy := m4MPLS([3]any{"00009", uint32(0), uint32(clock * 60)},
		[3]any{"00009", uint32(0), uint32(clock * 60)})
	main := m4MPLS(
		[3]any{"00001", uint32(clock * 10), uint32(clock * 610)},
		[3]any{"00002", uint32(clock * 10), uint32(clock * 310)},
	)
	spec := map[string]any{
		"BDMV": map[string]any{
			"PLAYLIST": map[string]any{
				"00800.mpls": main,
				"00152.mpls": decoy,
			},
			"CLIPINF": map[string]any{
				"00001.clpi": clpi1,
				"00002.clpi": clpi2,
			},
			"STREAM": map[string]any{
				"00001.m2ts": first,
				"00002.m2ts": second,
				"00009.m2ts": make([]byte, m4Sector),
			},
		},
		"CERTIFICATE": map[string]any{},
	}
	return newM4UDF(metadata).build(spec), first, second
}

func TestM4PlaybackBlurayISOUDF(t *testing.T) {
	for _, metadata := range []bool{false, true} {
		app := newAcceptanceTestApp(t)
		dir := t.TempDir()
		image, first, second := m4BlurayImage(t, metadata)
		isoPath := writeMediaFile(t, dir, "movie.iso", image)
		var fileID int64
		if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE ignored_at IS NULL ORDER BY id LIMIT 1`).Scan(&fileID); err != nil {
			t.Fatal(err)
		}
		setFileRow(t, app, fileID, isoPath, "iso")
		token := m4Token(t, app, fileID)
		base := "/api/v1/playback/files/" + jsonNumber(fileID)
		rec := doRequest(t, app, http.MethodGet, base+"/bluray?token="+token, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("iso metadata=%v bluray status=%d body=%s", metadata, rec.Code, rec.Body.String())
		}
		data := dataMap(t, rec)
		if data["playlist"] != "00800.mpls" {
			t.Fatalf("iso metadata=%v playlist=%v", metadata, data["playlist"])
		}
		clips := data["clips"].([]any)
		if len(clips) != 2 {
			t.Fatalf("iso clips=%v", clips)
		}
		for i, want := range [][]byte{first, second} {
			clip := clips[i].(map[string]any)
			u := clip["url"].(string)
			resp := doRequest(t, app, http.MethodGet, u, "", nil)
			if resp.Code != http.StatusOK || !bytes.Equal(resp.Body.Bytes(), want) {
				t.Fatalf("iso metadata=%v clip %d status=%d len=%d want=%d", metadata, i, resp.Code, resp.Body.Len(), len(want))
			}
		}
	}
}

func TestM4PlaybackTrickplayIndexAndSheets(t *testing.T) {
	app := newAcceptanceTestApp(t)
	dir := t.TempDir()
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE ignored_at IS NULL ORDER BY id LIMIT 1`).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	media := writeMediaFile(t, dir, "movie.mkv", []byte("fake"))
	setFileRow(t, app, fileID, media, "mkv")
	tpDir := filepath.Join(app.Cfg.TrickplayCacheDir, jsonNumber(fileID))
	if err := os.MkdirAll(tpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	index := map[string]any{
		"interval_ms": 10000, "tile_width": 320, "tile_height": 180,
		"columns": 10, "rows": 10, "count": 120, "sheets": []string{"sprite_000.jpg", "sprite_001.jpg"},
	}
	raw, _ := json.Marshal(index)
	if err := os.WriteFile(filepath.Join(tpDir, "index.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tpDir, "sprite_000.jpg"), []byte("JPEG"), 0o644); err != nil {
		t.Fatal(err)
	}
	token := m4Token(t, app, fileID)
	base := "/api/v1/playback/files/" + jsonNumber(fileID)
	rec := doRequest(t, app, http.MethodGet, base+"/trickplay?token="+token, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("trickplay status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["ready"] != true || data["interval_ms"].(float64) != 10000 || data["count"].(float64) != 120 {
		t.Fatalf("trickplay view=%v", data)
	}
	sheets := data["sheets"].([]any)
	if len(sheets) != 2 || !strings.Contains(sheets[0].(string), "sprite_000.jpg") {
		t.Fatalf("sheets=%v", sheets)
	}
	sheetURL := sheets[0].(string)
	rec = doRequest(t, app, http.MethodGet, sheetURL, "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "JPEG" {
		t.Fatalf("sheet status=%d body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("sheet content-type=%q", ct)
	}
	rec = doRequest(t, app, http.MethodGet, base+"/trickplay/evil.jpg?token="+token, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("bad sheet status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/trickplay?token=bad.tok", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("bad trickplay token status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Not ready yet: quick ready=false, always returns all default fields.
	var otherID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE id != ? AND ignored_at IS NULL ORDER BY id LIMIT 1`, fileID).Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	setFileRow(t, app, otherID, filepath.Join(dir, "gone.mkv"), "mkv")
	otherToken := m4Token(t, app, otherID)
	start := time.Now()
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/files/"+jsonNumber(otherID)+"/trickplay?token="+otherToken, "", nil)
	if rec.Code != http.StatusOK || time.Since(start) > 2*time.Second {
		t.Fatalf("not-ready trickplay status=%d elapsed=%v", rec.Code, time.Since(start))
	}
	data = dataMap(t, rec)
	if data["ready"] != false || data["interval_ms"].(float64) != 0 || len(data["sheets"].([]any)) != 0 {
		t.Fatalf("not-ready view=%v", data)
	}
	_ = math.Ceil
}
