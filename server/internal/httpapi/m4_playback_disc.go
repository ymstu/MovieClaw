package httpapi

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

const mplsClockHz = 45000

type discClip struct {
	ClipID     string
	Path       string
	InTime     int64
	OutTime    int64
	Timed      bool
	ByteRanges [][2]int64
}

type discSource struct {
	DiscDir      string
	PlaylistName string
	Clips        []discClip
	CLPI         map[string][]byte
	Image        string
}

type mplsPlayItem struct {
	ClipID  string
	InTime  int64
	OutTime int64
}

type mplsPlaylist struct {
	Name  string
	Items []mplsPlayItem
}

func (p *mplsPlaylist) durationSeconds() int64 {
	var total float64
	for _, item := range p.Items {
		if d := item.OutTime - item.InTime; d > 0 {
			total += float64(d) / mplsClockHz
		}
	}
	return int64(total + 0.5)
}

func (p *mplsPlaylist) hasLoops() bool {
	seen := map[string]bool{}
	for _, item := range p.Items {
		key := fmt.Sprintf("%s:%d", item.ClipID, item.InTime)
		if seen[key] {
			return true
		}
		seen[key] = true
	}
	return false
}

func parseMPLS(data []byte, name string) (*mplsPlaylist, error) {
	if len(data) < 20 || string(data[:4]) != "MPLS" {
		return nil, errors.New("invalid MPLS header")
	}
	playlistOffset := int(be32(data[8:12]))
	if playlistOffset+10 > len(data) {
		return nil, errors.New("MPLS playlist offset out of range")
	}
	sectionLen := int(be32(data[playlistOffset : playlistOffset+4]))
	sectionEnd := playlistOffset + 4 + sectionLen
	if sectionEnd > len(data) {
		return nil, errors.New("MPLS playlist length out of range")
	}
	pos := playlistOffset + 4
	if pos+6 > sectionEnd {
		return nil, errors.New("MPLS playlist header truncated")
	}
	pos += 2
	count := int(binary.BigEndian.Uint16(data[pos : pos+2]))
	pos += 4
	items := make([]mplsPlayItem, 0, count)
	for i := 0; i < count; i++ {
		if pos+2 > sectionEnd {
			return nil, errors.New("MPLS item length truncated")
		}
		itemLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		itemStart := pos + 2
		itemEnd := itemStart + itemLen
		if itemLen < 20 || itemEnd > sectionEnd {
			return nil, errors.New("MPLS play item truncated")
		}
		clipID := string(data[itemStart : itemStart+5])
		codec := string(data[itemStart+5 : itemStart+9])
		if !isDigits(clipID) || codec != "M2TS" {
			return nil, errors.New("invalid MPLS clip/codec id")
		}
		inTime := int64(be32(data[itemStart+12 : itemStart+16]))
		outTime := int64(be32(data[itemStart+16 : itemStart+20]))
		if outTime < inTime {
			return nil, errors.New("MPLS out_time before in_time")
		}
		items = append(items, mplsPlayItem{ClipID: clipID, InTime: inTime, OutTime: outTime})
		pos = itemEnd
	}
	if len(items) == 0 {
		return nil, errors.New("MPLS has no play items")
	}
	return &mplsPlaylist{Name: name, Items: items}, nil
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func selectMainPlaylist(playlists []*mplsPlaylist, streamSizes map[string]int64) *mplsPlaylist {
	bySequence := map[string]*mplsPlaylist{}
	for _, pl := range playlists {
		all := true
		keyParts := make([]string, 0, len(pl.Items))
		for _, item := range pl.Items {
			if _, ok := streamSizes[item.ClipID]; !ok {
				all = false
				break
			}
			keyParts = append(keyParts, item.ClipID)
		}
		if !all || pl.hasLoops() {
			continue
		}
		key := strings.Join(keyParts, "|")
		cur := bySequence[key]
		if cur == nil || pl.durationSeconds() > cur.durationSeconds() {
			bySequence[key] = pl
		}
	}
	if len(bySequence) == 0 {
		return nil
	}
	rankLess := func(a, b *mplsPlaylist) bool {
		ad, bd := a.durationSeconds(), b.durationSeconds()
		if ad != bd {
			return ad < bd
		}
		if len(a.Items) != len(b.Items) {
			return len(a.Items) < len(b.Items)
		}
		return a.Name < b.Name
	}
	var longest *mplsPlaylist
	for _, pl := range bySequence {
		if longest == nil || rankLess(longest, pl) {
			longest = pl
		}
	}
	sizeOf := func(pl *mplsPlaylist) int64 {
		seen := map[string]bool{}
		var total int64
		for _, item := range pl.Items {
			if !seen[item.ClipID] {
				seen[item.ClipID] = true
				total += streamSizes[item.ClipID]
			}
		}
		return total
	}
	var largest *mplsPlaylist
	for _, pl := range bySequence {
		if longest.durationSeconds()-pl.durationSeconds() > 60 {
			continue
		}
		if largest == nil {
			largest = pl
			continue
		}
		ls, cs := sizeOf(pl), sizeOf(largest)
		if ls > cs || (ls == cs && rankLess(largest, pl)) {
			largest = pl
		}
	}
	if largest != nil && float64(sizeOf(largest)) >= float64(sizeOf(longest))*1.5 {
		return largest
	}
	return longest
}

func be32(b []byte) uint32 { return binary.BigEndian.Uint32(b) }

func childDirCI(parent, name string) string {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !strings.EqualFold(entry.Name(), name) {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.IsDir() {
			return filepath.Join(parent, entry.Name())
		}
	}
	return ""
}

func listDirCI(dir string) []os.DirEntry {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	return entries
}

func readBlurayFolder(discDir string) *discSource {
	bdmv := childDirCI(discDir, "BDMV")
	if bdmv == "" {
		return nil
	}
	playlistDir := childDirCI(bdmv, "PLAYLIST")
	streamDir := childDirCI(bdmv, "STREAM")
	if playlistDir == "" || streamDir == "" {
		return nil
	}
	type streamFileInfo struct {
		path string
		size int64
	}
	streams := map[string]streamFileInfo{}
	sizes := map[string]int64{}
	for _, entry := range listDirCI(streamDir) {
		if !strings.EqualFold(filepath.Ext(entry.Name()), ".m2ts") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		stem := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		streams[stem] = streamFileInfo{path: filepath.Join(streamDir, entry.Name()), size: info.Size()}
		sizes[stem] = info.Size()
	}
	var playlists []*mplsPlaylist
	for _, entry := range listDirCI(playlistDir) {
		if !strings.EqualFold(filepath.Ext(entry.Name()), ".mpls") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(playlistDir, entry.Name()))
		if err != nil {
			continue
		}
		pl, err := parseMPLS(data, entry.Name())
		if err != nil {
			continue
		}
		playlists = append(playlists, pl)
	}
	selected := selectMainPlaylist(playlists, sizes)
	if selected == nil {
		return nil
	}
	clips := make([]discClip, 0, len(selected.Items))
	for _, item := range selected.Items {
		sf, ok := streams[item.ClipID]
		if !ok {
			return nil
		}
		clips = append(clips, discClip{
			ClipID: item.ClipID, Path: sf.path, InTime: item.InTime, OutTime: item.OutTime, Timed: true,
		})
	}
	return &discSource{
		DiscDir: discDir, PlaylistName: selected.Name, Clips: clips,
	}
}

func clpiPathForStream(streamPath string) string {
	if !strings.EqualFold(filepath.Ext(streamPath), ".m2ts") {
		return ""
	}
	streamDir := filepath.Dir(streamPath)
	bdmvDir := filepath.Dir(streamDir)
	if !strings.EqualFold(filepath.Base(streamDir), "STREAM") || !strings.EqualFold(filepath.Base(bdmvDir), "BDMV") {
		return ""
	}
	stem := strings.TrimSuffix(filepath.Base(streamPath), filepath.Ext(streamPath))
	findCLPI := func(dir string) string {
		if dir == "" {
			return ""
		}
		for _, entry := range listDirCI(dir) {
			if strings.EqualFold(filepath.Ext(entry.Name()), ".clpi") &&
				strings.EqualFold(strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())), stem) {
				return filepath.Join(dir, entry.Name())
			}
		}
		return ""
	}
	if dir := childDirCI(bdmvDir, "CLIPINF"); dir != "" {
		if p := findCLPI(dir); p != "" {
			return p
		}
	}
	if backup := childDirCI(bdmvDir, "BACKUP"); backup != "" {
		if dir := childDirCI(backup, "CLIPINF"); dir != "" {
			return findCLPI(dir)
		}
	}
	return ""
}

func readCLPIEntryPointsForStream(streamPath string) [][2]int64 {
	path := clpiPathForStream(streamPath)
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	points, err := parseCLPIEntryPoints(data)
	if err != nil {
		return nil
	}
	return points
}

func parseCLPIEntryPoints(data []byte) ([][2]int64, error) {
	if len(data) < 20 || string(data[:4]) != "HDMV" {
		return nil, errors.New("invalid CLPI header")
	}
	cpiOffset := int(be32(data[16:20]))
	if cpiOffset == 0 {
		return nil, nil
	}
	if cpiOffset+4 > len(data) {
		return nil, errors.New("CLPI CPI offset out of range")
	}
	cpiLen := int(be32(data[cpiOffset : cpiOffset+4]))
	if cpiLen == 0 {
		return nil, nil
	}
	cpiEnd := cpiOffset + 4 + cpiLen
	if cpiEnd > len(data) {
		return nil, errors.New("CLPI CPI length out of range")
	}
	epMapPos := cpiOffset + 4 + 2
	if epMapPos+2 > cpiEnd {
		return nil, errors.New("CLPI EP_map header truncated")
	}
	streamCount := int(data[epMapPos+1])
	pos := epMapPos + 2
	type epEntry struct {
		pid         uint16
		coarseCount int
		fineCount   int
		start       uint32
	}
	entries := make([]epEntry, 0, streamCount)
	for i := 0; i < streamCount; i++ {
		if pos+12 > cpiEnd {
			return nil, errors.New("CLPI EP_map entry truncated")
		}
		raw := new(big.Int).SetBytes(data[pos : pos+12])
		shift := func(n uint) *big.Int { return new(big.Int).Rsh(new(big.Int).Set(raw), n) }
		pid := uint16(shift(80).Uint64())
		coarse := int(shift(50).Uint64() & 0xFFFF)
		fine := int(shift(32).Uint64() & 0x3FFFF)
		start := uint32(raw.Uint64() & 0xFFFFFFFF)
		entries = append(entries, epEntry{pid: pid, coarseCount: coarse, fineCount: fine, start: start})
		pos += 12
	}
	if len(entries) == 0 {
		return nil, nil
	}
	chosen := entries[0]
	foundPrimary := false
	for _, e := range entries {
		if e.pid == 0x1011 {
			chosen = e
			foundPrimary = true
			break
		}
		if e.pid < chosen.pid {
			chosen = e
		}
	}
	if !foundPrimary {
		for _, e := range entries {
			if e.pid < chosen.pid {
				chosen = e
			}
		}
	}
	streamPos := epMapPos + int(chosen.start)
	if streamPos+4 > cpiEnd {
		return nil, errors.New("CLPI EP_map stream table truncated")
	}
	fineStart := int(be32(data[streamPos : streamPos+4]))
	coarsePos := streamPos + 4
	if coarsePos+chosen.coarseCount*8 > cpiEnd {
		return nil, errors.New("CLPI coarse table truncated")
	}
	type coarseRow struct {
		fineFrom  int
		ptsCoarse uint64
		spnCoarse uint64
	}
	coarse := make([]coarseRow, 0, chosen.coarseCount)
	for i := 0; i < chosen.coarseCount; i++ {
		off := coarsePos + i*8
		raw := binary.BigEndian.Uint64(data[off : off+8])
		coarse = append(coarse, coarseRow{
			fineFrom:  int(raw >> 46),
			ptsCoarse: (raw >> 32) & 0x3FFF,
			spnCoarse: raw & 0xFFFFFFFF,
		})
	}
	finePos := streamPos + fineStart
	if finePos+chosen.fineCount*4 > cpiEnd {
		return nil, errors.New("CLPI fine table truncated")
	}
	type fineRow struct {
		ptsFine uint64
		spnFine uint64
	}
	fine := make([]fineRow, 0, chosen.fineCount)
	for i := 0; i < chosen.fineCount; i++ {
		off := finePos + i*4
		raw := uint64(be32(data[off : off+4]))
		fine = append(fine, fineRow{
			ptsFine: (raw >> 17) & 0x7FF,
			spnFine: raw & 0x1FFFF,
		})
	}
	points := map[int64]int64{}
	for i, cr := range coarse {
		fineTo := chosen.fineCount
		if i+1 < len(coarse) {
			fineTo = coarse[i+1].fineFrom
		}
		if fineTo > chosen.fineCount {
			fineTo = chosen.fineCount
		}
		for j := cr.fineFrom; j < fineTo; j++ {
			if j < 0 || j >= len(fine) {
				continue
			}
			fr := fine[j]
			pts := int64(((cr.ptsCoarse & ^uint64(1)) << 18) + (fr.ptsFine << 8))
			spn := int64((cr.spnCoarse & ^uint64(0x1FFFF)) + fr.spnFine)
			if _, exists := points[pts]; !exists {
				points[pts] = spn
			}
		}
	}
	keys := make([]int64, 0, len(points))
	for k := range points {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	out := make([][2]int64, 0, len(keys))
	for _, k := range keys {
		out = append(out, [2]int64{k, points[k]})
	}
	return out, nil
}

// --- disc directory tree (direct play) ---

var discFilePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^BDMV/(?:index|MovieObject)\.bdmv$`),
	regexp.MustCompile(`(?i)^BDMV/PLAYLIST/\d{5}\.mpls$`),
	regexp.MustCompile(`(?i)^BDMV/CLIPINF/\d{5}\.clpi$`),
	regexp.MustCompile(`(?i)^BDMV/STREAM/\d{5}\.m2ts$`),
	regexp.MustCompile(`(?i)^VIDEO_TS/(?:VIDEO_TS|VTS_\d{2}_\d)\.(?:IFO|BUP|VOB)$`),
}

func discPathAllowed(rel string) bool {
	for _, re := range discFilePatterns {
		if re.MatchString(rel) {
			return true
		}
	}
	return false
}

type discTreeEntry struct {
	Rel  string
	Path string
	Size int64
}

type discTreeCacheEntry struct {
	at      time.Time
	entries map[string]discTreeEntry
}

var (
	discTreeMu    sync.Mutex
	discTreeCache = map[string]discTreeCacheEntry{}
)

func discTree(discDir string) map[string]discTreeEntry {
	discTreeMu.Lock()
	if cached, ok := discTreeCache[discDir]; ok && time.Since(cached.at) < 30*time.Second {
		discTreeMu.Unlock()
		return cached.entries
	}
	discTreeMu.Unlock()

	found := map[string]discTreeEntry{}
	type layer struct {
		dir    string
		relDir string
	}
	var layers []layer
	if bdmv := childDirCI(discDir, "BDMV"); bdmv != "" {
		layers = append(layers, layer{bdmv, filepath.Base(bdmv)})
		for _, name := range []string{"PLAYLIST", "CLIPINF", "STREAM"} {
			if child := childDirCI(bdmv, name); child != "" {
				layers = append(layers, layer{child, filepath.Base(bdmv) + "/" + filepath.Base(child)})
			}
		}
	}
	if videoTS := childDirCI(discDir, "VIDEO_TS"); videoTS != "" {
		layers = append(layers, layer{videoTS, filepath.Base(videoTS)})
	}
	for _, l := range layers {
		for _, entry := range listDirCI(l.dir) {
			rel := l.relDir + "/" + entry.Name()
			if !discPathAllowed(rel) {
				continue
			}
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			found[strings.ToUpper(rel)] = discTreeEntry{
				Rel: rel, Path: filepath.Join(l.dir, entry.Name()), Size: info.Size(),
			}
		}
	}
	discTreeMu.Lock()
	discTreeCache[discDir] = discTreeCacheEntry{at: time.Now(), entries: found}
	discTreeMu.Unlock()
	return found
}

// --- UDF / ISO bluray source ---

const (
	udfSector       = 2048
	udfMaxVDSSector = 256
	udfMaxDirBytes  = 8 << 20
	udfMaxAEDDepth  = 16
)

type udfError struct{ msg string }

func (e *udfError) Error() string { return e.msg }

type udfEntry struct {
	Name     string
	IsDir    bool
	ICBBlock uint32
	ICBRef   uint16
}

type udfExtent struct {
	Block   uint32
	Length  uint32
	LongRef *uint16
}

type udfPartMap struct {
	IsMetadata        bool
	PhysicalPartition uint16
	MetadataFileBlock uint32
}

type udfFileEntry struct {
	PartRef     uint16
	Size        int64
	Extents     []udfExtent
	Embedded    []byte
	HasEmbedded bool
}

type udfMetaExtent struct {
	Start  int64
	Blocks uint32
}

type udfReader struct {
	f           *os.File
	physStart   map[uint16]int64
	maps        []udfPartMap
	metaExtents []udfMetaExtent
	rootBlock   uint32
	rootRef     uint16
}

func le16(b []byte, i int) uint16 { return binary.LittleEndian.Uint16(b[i : i+2]) }
func le32(b []byte, i int) uint32 { return binary.LittleEndian.Uint32(b[i : i+4]) }
func le64(b []byte, i int) uint64 { return binary.LittleEndian.Uint64(b[i : i+8]) }
func udfTag(b []byte) int {
	if len(b) < 2 {
		return -1
	}
	return int(le16(b, 0))
}

func newUDFReader(f *os.File) (*udfReader, error) {
	r := &udfReader{f: f, physStart: map[uint16]int64{}}
	if err := r.parseVolumeStructure(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *udfReader) readAt(offset int64, length int) ([]byte, error) {
	if offset < 0 || length < 0 {
		return nil, &udfError{"negative UDF read"}
	}
	buf := make([]byte, length)
	n, err := r.f.ReadAt(buf, offset)
	if n != length {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, &udfError{fmt.Sprintf("short UDF read: %v", err)}
	}
	return buf, nil
}

func (r *udfReader) sector(n int64) ([]byte, error) {
	return r.readAt(n*udfSector, udfSector)
}

func (r *udfReader) parseVolumeStructure() error {
	avdp, err := r.sector(256)
	if err != nil {
		return err
	}
	if udfTag(avdp) != 2 {
		return &udfError{"not a UDF image"}
	}
	vdsLen, vdsLoc := le32(avdp, 16), le32(avdp, 20)
	count := int(vdsLen / udfSector)
	if count < 1 {
		count = 1
	}
	if count > udfMaxVDSSector {
		count = udfMaxVDSSector
	}
	var lvd []byte
	for i := 0; i < count; i++ {
		d, err := r.sector(int64(vdsLoc) + int64(i))
		if err != nil {
			return err
		}
		switch udfTag(d) {
		case 5:
			r.physStart[le16(d, 22)] = int64(le32(d, 188))
		case 6:
			lvd = d
		case 8:
			i = count
		}
	}
	if lvd == nil {
		return &udfError{"missing logical volume descriptor"}
	}
	fsdBlock, fsdRef := le32(lvd, 252), le16(lvd, 256)
	off := 440
	partCount := int(le32(lvd, 268))
	if partCount > 64 {
		partCount = 64
	}
	for i := 0; i < partCount; i++ {
		if off+2 > len(lvd) {
			break
		}
		kind, length := lvd[off], int(lvd[off+1])
		if length == 0 || off+length > len(lvd) {
			break
		}
		switch {
		case kind == 1 && length >= 6:
			r.maps = append(r.maps, udfPartMap{PhysicalPartition: le16(lvd, off+4)})
		case kind == 2 && length >= 44:
			r.maps = append(r.maps, udfPartMap{
				IsMetadata: true, PhysicalPartition: le16(lvd, off+38),
				MetadataFileBlock: le32(lvd, off+40),
			})
		default:
			r.maps = append(r.maps, udfPartMap{})
		}
		off += length
	}
	for _, pm := range r.maps {
		if !pm.IsMetadata {
			continue
		}
		start, ok := r.physStart[pm.PhysicalPartition]
		if !ok {
			continue
		}
		meta, err := r.parseFileEntry(start+int64(pm.MetadataFileBlock), nil)
		if err != nil {
			return err
		}
		for _, ext := range meta.Extents {
			r.metaExtents = append(r.metaExtents, udfMetaExtent{
				Start: start + int64(ext.Block), Blocks: ext.Length / udfSector,
			})
		}
	}
	fsdSector, err := r.resolve(fsdBlock, fsdRef)
	if err != nil {
		return err
	}
	fsd, err := r.sector(fsdSector)
	if err != nil {
		return err
	}
	if udfTag(fsd) != 256 {
		return &udfError{"missing file set descriptor"}
	}
	r.rootBlock, r.rootRef = le32(fsd, 404), le16(fsd, 408)
	return nil
}

func (r *udfReader) resolve(block uint32, partRef uint16) (int64, error) {
	if int(partRef) >= len(r.maps) {
		return 0, &udfError{"UDF partition ref out of range"}
	}
	pm := r.maps[partRef]
	if !pm.IsMetadata {
		start, ok := r.physStart[pm.PhysicalPartition]
		if !ok {
			return 0, &udfError{"UDF physical partition missing"}
		}
		return start + int64(block), nil
	}
	remaining := block
	for _, ext := range r.metaExtents {
		if remaining < ext.Blocks {
			return ext.Start + int64(remaining), nil
		}
		remaining -= ext.Blocks
	}
	return 0, &udfError{"UDF metadata block out of range"}
}

func (r *udfReader) parseFileEntry(sector int64, recordingPartRef *uint16) (udfFileEntry, error) {
	d, err := r.sector(sector)
	if err != nil {
		return udfFileEntry{}, err
	}
	tag := udfTag(d)
	if tag != 261 && tag != 266 {
		return udfFileEntry{}, &udfError{fmt.Sprintf("not a UDF file entry: tag=%d", tag)}
	}
	adType := int(le16(d, 34) & 0x07)
	size := int64(le64(d, 56))
	eaOff, adOff, base := 168, 172, 176
	if tag == 266 {
		eaOff, adOff, base = 208, 212, 216
	}
	lEA, lAD := int(le32(d, eaOff)), int(le32(d, adOff))
	start := base + lEA
	var out udfFileEntry
	if recordingPartRef != nil {
		out.PartRef = *recordingPartRef
	}
	out.Size = size
	if adType == 3 {
		end := start + lAD
		if start < 0 || start > len(d) {
			return out, nil
		}
		if end > len(d) {
			end = len(d)
		}
		out.Embedded = append([]byte(nil), d[start:end]...)
		out.HasEmbedded = true
		return out, nil
	}
	if err := r.parseAlloc(d, start, lAD, adType, recordingPartRef, &out.Extents, 0); err != nil {
		return out, err
	}
	return out, nil
}

func (r *udfReader) parseAlloc(buf []byte, start, length, adType int, recordingPartRef *uint16, out *[]udfExtent, depth int) error {
	stride := 8
	if adType == 1 {
		stride = 16
	}
	p, end := start, start+length
	if end > len(buf) {
		end = len(buf)
	}
	for p+stride <= end {
		field := le32(buf, p)
		extType := (field >> 30) & 0x3
		extLen := field & 0x3FFFFFFF
		block := le32(buf, p+4)
		var longRef *uint16
		if adType == 1 {
			v := le16(buf, p+8)
			longRef = &v
		}
		if extType == 3 {
			ref := recordingPartRef
			if longRef != nil {
				ref = longRef
			}
			if depth >= udfMaxAEDDepth || extLen == 0 || ref == nil {
				return nil
			}
			aedSector, err := r.resolve(block, *ref)
			if err != nil {
				return err
			}
			aed, err := r.sector(aedSector)
			if err != nil {
				return err
			}
			if udfTag(aed) == 258 {
				return r.parseAlloc(aed, 24, int(le32(aed, 20)), adType, recordingPartRef, out, depth+1)
			}
			return nil
		}
		if extLen == 0 {
			return nil
		}
		*out = append(*out, udfExtent{Block: block, Length: extLen, LongRef: longRef})
		p += stride
	}
	return nil
}

func (r *udfReader) readFileEntry(block uint32, partRef uint16) (udfFileEntry, error) {
	sector, err := r.resolve(block, partRef)
	if err != nil {
		return udfFileEntry{}, err
	}
	ref := partRef
	fe, err := r.parseFileEntry(sector, &ref)
	if err != nil {
		return udfFileEntry{}, err
	}
	fe.PartRef = partRef
	return fe, nil
}

func (r *udfReader) list(path []string) ([]udfEntry, error) {
	block, partRef := r.rootBlock, r.rootRef
	for _, name := range path {
		entries, err := r.readDirectory(block, partRef)
		if err != nil {
			return nil, err
		}
		var match *udfEntry
		for i := range entries {
			if entries[i].IsDir && entries[i].Name == name {
				match = &entries[i]
				break
			}
		}
		if match == nil {
			for i := range entries {
				if entries[i].IsDir && strings.EqualFold(entries[i].Name, name) {
					match = &entries[i]
					break
				}
			}
		}
		if match == nil {
			return nil, &udfError{"UDF directory missing: " + name}
		}
		block, partRef = match.ICBBlock, match.ICBRef
	}
	return r.readDirectory(block, partRef)
}

func (r *udfReader) size(entry udfEntry) (int64, error) {
	fe, err := r.readFileEntry(entry.ICBBlock, entry.ICBRef)
	if err != nil {
		return 0, err
	}
	return fe.Size, nil
}

func (r *udfReader) byteRanges(entry udfEntry) ([][2]int64, error) {
	fe, err := r.readFileEntry(entry.ICBBlock, entry.ICBRef)
	if err != nil {
		return nil, err
	}
	if fe.HasEmbedded {
		return nil, nil
	}
	var ranges [][2]int64
	remaining := fe.Size
	for _, ext := range fe.Extents {
		if remaining <= 0 {
			break
		}
		ref := fe.PartRef
		if ext.LongRef != nil {
			ref = *ext.LongRef
		}
		sector, err := r.resolve(ext.Block, ref)
		if err != nil {
			return nil, err
		}
		start := sector * udfSector
		length := int64(ext.Length)
		if length > remaining {
			length = remaining
		}
		remaining -= length
		if len(ranges) > 0 && ranges[len(ranges)-1][0]+ranges[len(ranges)-1][1] == start {
			ranges[len(ranges)-1][1] += length
		} else {
			ranges = append(ranges, [2]int64{start, length})
		}
	}
	return ranges, nil
}

func (r *udfReader) read(entry udfEntry, limit int64) ([]byte, error) {
	fe, err := r.readFileEntry(entry.ICBBlock, entry.ICBRef)
	if err != nil {
		return nil, err
	}
	if fe.Size > limit {
		return nil, &udfError{fmt.Sprintf("UDF file too large: %s", entry.Name)}
	}
	if fe.HasEmbedded {
		if fe.Size < int64(len(fe.Embedded)) {
			return fe.Embedded[:fe.Size], nil
		}
		return fe.Embedded, nil
	}
	out := make([]byte, 0, fe.Size)
	for _, ext := range fe.Extents {
		if int64(len(out)) >= fe.Size {
			break
		}
		ref := fe.PartRef
		if ext.LongRef != nil {
			ref = *ext.LongRef
		}
		sector, err := r.resolve(ext.Block, ref)
		if err != nil {
			return nil, err
		}
		want := int64(ext.Length)
		if remain := fe.Size - int64(len(out)); want > remain {
			want = remain
		}
		chunk, err := r.readAt(sector*udfSector, int(want))
		if err != nil {
			return nil, err
		}
		out = append(out, chunk...)
	}
	if int64(len(out)) < fe.Size {
		return nil, &udfError{"UDF file data incomplete"}
	}
	return out, nil
}

func (r *udfReader) readDirectory(block uint32, partRef uint16) ([]udfEntry, error) {
	fe, err := r.readFileEntry(block, partRef)
	if err != nil {
		return nil, err
	}
	var data []byte
	if fe.HasEmbedded {
		if fe.Size < int64(len(fe.Embedded)) {
			data = fe.Embedded[:fe.Size]
		} else {
			data = fe.Embedded
		}
	} else {
		var chunks []byte
		for _, ext := range fe.Extents {
			if len(chunks)+int(ext.Length) > udfMaxDirBytes {
				return nil, &udfError{"UDF directory too large"}
			}
			ref := fe.PartRef
			if ext.LongRef != nil {
				ref = *ext.LongRef
			}
			sector, err := r.resolve(ext.Block, ref)
			if err != nil {
				return nil, err
			}
			chunk, err := r.readAt(sector*udfSector, int(ext.Length))
			if err != nil {
				return nil, err
			}
			chunks = append(chunks, chunk...)
		}
		data = chunks
	}
	var entries []udfEntry
	p := 0
	for p+38 <= len(data) {
		if udfTag(data[p:p+16]) != 257 {
			break
		}
		chars, lfi := data[p+18], int(data[p+19])
		icbBlock, icbRef := le32(data, p+24), le16(data, p+28)
		liu := int(le16(data, p+36))
		nameOff := p + 38 + liu
		if lfi > 0 && chars&0x08 == 0 && nameOff+lfi <= len(data) {
			raw := data[nameOff+1 : nameOff+lfi]
			var name string
			if data[nameOff] == 16 {
				name = decodeUTF16BE(raw)
			} else {
				name = string(raw)
			}
			entries = append(entries, udfEntry{
				Name: name, IsDir: chars&0x02 != 0, ICBBlock: icbBlock, ICBRef: icbRef,
			})
		}
		fidLen := 38 + liu + lfi
		p += fidLen + ((4 - fidLen%4) % 4)
	}
	return entries, nil
}

func decodeUTF16BE(raw []byte) string {
	if len(raw)%2 != 0 {
		raw = raw[:len(raw)-1]
	}
	units := make([]uint16, 0, len(raw)/2)
	for i := 0; i+1 < len(raw); i += 2 {
		units = append(units, binary.BigEndian.Uint16(raw[i:i+2]))
	}
	return string(utf16.Decode(units))
}

func readBlurayISO(imagePath string) *discSource {
	f, err := os.Open(imagePath)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	reader, err := newUDFReader(f)
	if err != nil {
		return nil
	}
	top, err := reader.list(nil)
	if err != nil {
		return nil
	}
	hasBDMV := false
	for _, entry := range top {
		if entry.IsDir && strings.EqualFold(entry.Name, "BDMV") {
			hasBDMV = true
			break
		}
	}
	if !hasBDMV {
		return nil
	}
	streamEntries, err := reader.list([]string{"BDMV", "STREAM"})
	if err != nil {
		return nil
	}
	streams := map[string]udfEntry{}
	sizes := map[string]int64{}
	for _, entry := range streamEntries {
		if entry.IsDir || !strings.EqualFold(filepath.Ext(entry.Name), ".m2ts") {
			continue
		}
		stem := strings.TrimSuffix(entry.Name, filepath.Ext(entry.Name))
		size, err := reader.size(entry)
		if err != nil {
			continue
		}
		streams[stem] = entry
		sizes[stem] = size
	}
	playlistEntries, err := reader.list([]string{"BDMV", "PLAYLIST"})
	if err != nil {
		return nil
	}
	var playlists []*mplsPlaylist
	for _, entry := range playlistEntries {
		if entry.IsDir || !strings.EqualFold(filepath.Ext(entry.Name), ".mpls") {
			continue
		}
		data, err := reader.read(entry, udfMaxDirBytes)
		if err != nil {
			continue
		}
		pl, err := parseMPLS(data, entry.Name)
		if err != nil {
			continue
		}
		playlists = append(playlists, pl)
	}
	selected := selectMainPlaylist(playlists, sizes)
	if selected == nil {
		return nil
	}
	clpis := map[string][]byte{}
	if clpiEntries, err := reader.list([]string{"BDMV", "CLIPINF"}); err == nil {
		for _, entry := range clpiEntries {
			if entry.IsDir || !strings.EqualFold(filepath.Ext(entry.Name), ".clpi") {
				continue
			}
			data, err := reader.read(entry, udfMaxDirBytes)
			if err == nil {
				stem := strings.TrimSuffix(entry.Name, filepath.Ext(entry.Name))
				clpis[stem] = data
			}
		}
	}
	clips := make([]discClip, 0, len(selected.Items))
	for _, item := range selected.Items {
		entry, ok := streams[item.ClipID]
		if !ok {
			return nil
		}
		ranges, err := reader.byteRanges(entry)
		if err != nil || len(ranges) == 0 {
			return nil
		}
		clips = append(clips, discClip{
			ClipID: item.ClipID, Path: imagePath, InTime: item.InTime, OutTime: item.OutTime,
			Timed: true, ByteRanges: ranges,
		})
	}
	return &discSource{
		DiscDir: imagePath, PlaylistName: selected.Name, Clips: clips, CLPI: clpis, Image: "bluray",
	}
}

func (s *discSource) clipEntryPoints(clip discClip) [][2]int64 {
	if s.CLPI != nil {
		data := s.CLPI[clip.ClipID]
		if len(data) == 0 {
			return nil
		}
		points, err := parseCLPIEntryPoints(data)
		if err != nil {
			return nil
		}
		return points
	}
	return readCLPIEntryPointsForStream(clip.Path)
}

func (s *discSource) clipDuration(clip discClip) float64 {
	d := float64(clip.OutTime-clip.InTime) / mplsClockHz
	if d < 0 {
		return 0
	}
	return d
}

func (s *discSource) durationSeconds() float64 {
	total := 0.0
	for _, clip := range s.Clips {
		if clip.Timed {
			total += s.clipDuration(clip)
		} else if clip.OutTime > clip.InTime {
			total += s.clipDuration(clip)
		}
	}
	return total
}

func (s *discSource) clipReadURL(clip discClip) string {
	if len(clip.ByteRanges) == 0 {
		return clip.Path
	}
	parts := make([]string, 0, len(clip.ByteRanges))
	for _, rng := range clip.ByteRanges {
		parts = append(parts, fmt.Sprintf("subfile,,start,%d,end,%d,,:%s", rng[0], rng[1], clip.Path))
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return "concat:" + strings.Join(parts, "|")
}

func (s *discSource) concatList() string {
	return discConcatList(s, func(_ int, clip discClip) string { return s.clipReadURL(clip) }, nil)
}

func discSourceForFile(file *streamFile) *discSource {
	container := strings.ToLower(strings.TrimSpace(derefStr(file.Container)))
	switch container {
	case "bluray":
		return readBlurayFolder(file.FilePath)
	case "iso":
		return readBlurayISO(file.FilePath)
	default:
		return nil
	}
}

func serveFileWindows(w http.ResponseWriter, r *http.Request, path string, windows [][2]int64, contentType string) {
	f, err := os.Open(path)
	if err != nil {
		writePlainNotFound(w)
		return
	}
	defer func() { _ = f.Close() }()
	var size int64
	for _, win := range windows {
		size += win[1]
	}
	h := w.Header()
	h.Set("Accept-Ranges", "bytes")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	h.Set("Content-Type", contentType)
	ranges, rangeErr := parseRangeHeader(r.Header.Get("Range"), size)
	if rangeErr != nil {
		if errors.Is(rangeErr, errUnsatisfiableRange) {
			h.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		body := "Only support bytes range"
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.WriteHeader(http.StatusBadRequest)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, body)
		}
		return
	}
	start, length := int64(0), size
	status := http.StatusOK
	if len(ranges) == 1 {
		start = ranges[0].start
		length = ranges[0].end - ranges[0].start + 1
		status = http.StatusPartialContent
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", ranges[0].start, ranges[0].end, size))
	} else if len(ranges) > 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"detail": "multiple ranges not supported"})
		return
	}
	h.Set("Content-Length", fmt.Sprintf("%d", length))
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	copyWindowsRange(r.Context(), w, f, windows, start, length)
}

func copyWindowsRange(ctx interface{ Done() <-chan struct{} }, w io.Writer, f *os.File, windows [][2]int64, start, length int64) {
	buf := make([]byte, 64*1024)
	skip := start
	remaining := length
	for _, win := range windows {
		if remaining <= 0 {
			return
		}
		winLen := win[1]
		if skip >= winLen {
			skip -= winLen
			continue
		}
		pos := win[0] + skip
		skip = 0
		avail := winLen - (pos - win[0])
		if avail > remaining {
			avail = remaining
		}
		for avail > 0 {
			select {
			case <-ctx.Done():
				return
			default:
			}
			chunk := int64(len(buf))
			if chunk > avail {
				chunk = avail
			}
			n, err := f.ReadAt(buf[:chunk], pos)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return
				}
				pos += int64(n)
				avail -= int64(n)
				remaining -= int64(n)
			}
			if err != nil {
				return
			}
		}
	}
}
