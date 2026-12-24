package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/procgroup"
)

func (a *App) registerM4PlaybackExtrasRoutes(r chi.Router) {
	r.Get("/api/v1/playback/files/{file_id}/fonts", a.handlePlaybackFontsList)
	r.Get("/api/v1/playback/files/{file_id}/fonts/{name}", a.handlePlaybackFontGet)
	r.Get("/api/v1/playback/files/{file_id}/disc", a.handlePlaybackDiscList)
	r.Get("/api/v1/playback/files/{file_id}/disc/*", a.handlePlaybackDiscFile)
	r.Get("/api/v1/playback/files/{file_id}/bluray", a.handlePlaybackBluray)
	r.Get("/api/v1/playback/files/{file_id}/bluray/{index}", a.handlePlaybackBlurayClip)
	r.Get("/api/v1/playback/files/{file_id}/trickplay", a.handlePlaybackTrickplay)
	r.Get("/api/v1/playback/files/{file_id}/trickplay/{name}", a.handlePlaybackTrickplaySheet)
	a.registerM4PlaybackSessionRoutes(r)
}

// --- shared signed URL helpers ---

func (a *App) requireQueryToken(w http.ResponseWriter, r *http.Request, locale string) (string, bool) {
	token := r.URL.Query().Get("token")
	if token == "" {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"query", "token"}, "Field required", nil)})
		return "", false
	}
	return token, true
}

func (a *App) requireStreamFile(w http.ResponseWriter, r *http.Request, locale string, errKey string) (*streamTokenPayload, *streamFile, bool) {
	ctx := r.Context()
	token, ok := a.requireQueryToken(w, r, locale)
	if !ok {
		return nil, nil, false
	}
	payload, valid := a.verifyStreamToken(ctx, token)
	fileID, idOK := int64Param(chi.URLParam(r, "file_id"))
	if !valid || !idOK || payload.F != fileID {
		writeAppError(w, r, locale, apperr.NotFound(errKey, nil))
		return nil, nil, false
	}
	file, err := a.loadStreamFile(ctx, fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return nil, nil, false
	}
	if file == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileMissing", nil))
		return nil, nil, false
	}
	return payload, file, true
}

// --- embedded fonts ---

var (
	safeFontNameRe = regexp.MustCompile(`^[\p{L}\p{N}_\-. ]{1,120}$`)
	fontMimeTypes  = map[string]bool{
		"application/x-truetype-font": true, "application/x-font-ttf": true,
		"application/x-font-otf": true, "application/font-sfnt": true,
		"application/vnd.ms-opentype": true, "application/font-woff": true,
		"font/ttf": true, "font/otf": true, "font/sfnt": true,
		"font/collection": true, "font/woff": true, "font/woff2": true,
	}
	fontSuffixes = map[string]bool{
		".ttf": true, ".otf": true, ".ttc": true, ".woff": true, ".woff2": true, ".pfb": true,
	}
)

func safeFontName(name string) string {
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	if name == "" || !safeFontNameRe.MatchString(name) {
		return ""
	}
	if !fontSuffixes[strings.ToLower(filepath.Ext(name))] {
		return ""
	}
	return name
}

func isFontAttachment(filename, mimetype string) bool {
	if fontMimeTypes[strings.ToLower(mimetype)] {
		return true
	}
	return fontSuffixes[strings.ToLower(filepath.Ext(filename))]
}

func (a *App) fontCacheDir(fileID int64) string {
	return filepath.Join(a.Cfg.PlaybackSubsCacheDir, "fonts", strconv.FormatInt(fileID, 10))
}

func (a *App) listFontCache(outDir string) []string {
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return nil
	}
	names := make([]string, 0)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

func (a *App) extractEmbeddedFonts(file *streamFile) []string {
	outDir := a.fontCacheDir(file.ID)
	if info, err := os.Stat(outDir); err == nil && info.IsDir() {
		return a.listFontCache(outDir)
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		return nil
	}
	info, err := os.Stat(file.FilePath)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	attachments := listFontAttachments(file.FilePath)
	if len(attachments) == 0 {
		_ = os.MkdirAll(outDir, 0o755)
		return nil
	}
	parent := filepath.Dir(outDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil
	}
	staging, err := os.MkdirTemp(parent, "."+filepath.Base(outDir)+".")
	if err != nil {
		return nil
	}
	defer func() { _ = os.RemoveAll(staging) }()
	args := []string{"-v", "error", "-y", "-nostdin"}
	for _, att := range attachments {
		args = append(args, fmt.Sprintf("-dump_attachment:t:%d", att.order), filepath.Join(staging, att.name))
	}
	args = append(args, "-i", file.FilePath, "-t", "0", "-f", "null", "-")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()
	_ = procgroup.Run(procgroup.CommandContext(ctx, "ffmpeg", args...))
	entries, err := os.ReadDir(staging)
	if err != nil {
		return nil
	}
	written := make([]string, 0)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			written = append(written, e.Name())
		}
	}
	sort.Strings(written)
	if len(written) == 0 {
		return nil
	}
	_ = os.RemoveAll(outDir)
	if err := os.Rename(staging, outDir); err != nil {
		return nil
	}
	return written
}

type fontAttachment struct {
	order int
	name  string
}

func listFontAttachments(path string) []fontAttachment {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := procgroup.Output(procgroup.CommandContext(ctx, "ffprobe", "-v", "error", "-print_format", "json",
		"-select_streams", "t", "-show_entries", "stream_tags=filename,mimetype", path))
	if err != nil {
		return nil
	}
	var parsed struct {
		Streams []struct {
			Tags map[string]any `json:"tags"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &parsed) != nil {
		return nil
	}
	seen := map[string]bool{}
	fonts := make([]fontAttachment, 0)
	for order, stream := range parsed.Streams {
		filename, _ := stream.Tags["filename"].(string)
		mimetype, _ := stream.Tags["mimetype"].(string)
		if !isFontAttachment(filename, mimetype) {
			continue
		}
		name := safeFontName(filename)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		fonts = append(fonts, fontAttachment{order: order, name: name})
	}
	return fonts
}

type playbackFontsView struct {
	Fonts []string `json:"fonts"`
}

func (a *App) handlePlaybackFontsList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	_, file, ok := a.requireStreamFile(w, r, locale, "errors.playback.fontUrlExpired")
	if !ok {
		return
	}
	token := r.URL.Query().Get("token")
	names := a.extractEmbeddedFonts(file)
	urls := make([]string, 0, len(names))
	for _, name := range names {
		urls = append(urls, fmt.Sprintf("/api/v1/playback/files/%d/fonts/%s?token=%s",
			file.ID, quotePython(name), token))
	}
	writeOK(w, playbackFontsView{Fonts: urls}, "success")
}

func (a *App) handlePlaybackFontGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	token, ok := a.requireQueryToken(w, r, locale)
	if !ok {
		return
	}
	ctx := r.Context()
	payload, valid := a.verifyStreamToken(ctx, token)
	fileID, idOK := int64Param(chi.URLParam(r, "file_id"))
	if !valid || !idOK || payload.F != fileID {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fontUrlExpired", nil))
		return
	}
	name := chi.URLParam(r, "name")
	safe := safeFontName(name)
	if safe == "" || safe != name {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fontMissing", nil))
		return
	}
	target := filepath.Join(a.fontCacheDir(fileID), safe)
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fontMissing", nil))
		return
	}
	serveFileWithRanges(w, r, target, info.Size(), "font/sfnt")
}

// --- disc directory direct play ---

func (a *App) discFileOwner(w http.ResponseWriter, r *http.Request, locale string, containers map[string]bool) (*streamTokenPayload, *streamFile, bool) {
	payload, file, ok := a.requireStreamFile(w, r, locale, "errors.playback.urlExpired")
	if !ok {
		return nil, nil, false
	}
	container := strings.ToLower(derefStr(file.Container))
	if !containers[container] {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.notDiscDirectory", nil))
		return nil, nil, false
	}
	return payload, file, true
}

var (
	discFolderContainers = map[string]bool{"bluray": true, "dvd": true}
	blurayContainers     = map[string]bool{"bluray": true, "iso": true}
)

type discFileView struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	URL  string `json:"url"`
}

type discListingView struct {
	Files    []discFileView `json:"files"`
	Playlist *string        `json:"playlist"`
}

func quotePythonPath(s string) string {
	return strings.ReplaceAll(quotePython(s), "%2F", "/")
}

func (a *App) handlePlaybackDiscList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	_, file, ok := a.discFileOwner(w, r, locale, discFolderContainers)
	if !ok {
		return
	}
	tree := discTree(file.FilePath)
	if len(tree) == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.discDirectoryUnreadable", nil))
		return
	}
	disc := discSourceForFile(file)
	var playlist *string
	if disc != nil {
		p := disc.PlaylistName
		playlist = &p
	}
	entries := make([]discTreeEntry, 0, len(tree))
	for _, entry := range tree {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Rel < entries[j].Rel })
	token := r.URL.Query().Get("token")
	files := make([]discFileView, 0, len(entries))
	for _, entry := range entries {
		files = append(files, discFileView{
			Path: entry.Rel,
			Size: entry.Size,
			URL: fmt.Sprintf("/api/v1/playback/files/%d/disc/%s?token=%s",
				file.ID, quotePythonPath(entry.Rel), token),
		})
	}
	writeOK(w, discListingView{Files: files, Playlist: playlist}, "success")
}

func (a *App) handlePlaybackDiscFile(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	_, file, ok := a.discFileOwner(w, r, locale, discFolderContainers)
	if !ok {
		return
	}
	rel := strings.TrimPrefix(chi.URLParam(r, "*"), "/")
	if !discPathAllowed(rel) {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.discFileMissing", nil))
		return
	}
	entry, exists := discTree(file.FilePath)[strings.ToUpper(rel)]
	if !exists {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.discFileMissing", nil))
		return
	}
	mediaType := "application/octet-stream"
	if strings.EqualFold(filepath.Ext(entry.Path), ".m2ts") {
		mediaType = "video/mp2t"
	}
	serveFileWithRanges(w, r, entry.Path, entry.Size, mediaType)
}

// --- bluray clip manifest ---

type blurayClipView struct {
	URL      string  `json:"url"`
	InTime   int64   `json:"in_time"`
	OutTime  int64   `json:"out_time"`
	EntryPts []int64 `json:"entry_pts"`
	EntrySpn []int64 `json:"entry_spn"`
}

type blurayStreamView struct {
	Ref      string  `json:"ref"`
	PID      *int    `json:"pid"`
	Codec    *string `json:"codec"`
	Language *string `json:"language"`
	Channels *int    `json:"channels"`
}

type blurayView struct {
	Playlist  string             `json:"playlist"`
	Clips     []blurayClipView   `json:"clips"`
	Audio     []blurayStreamView `json:"audio"`
	Subtitles []blurayStreamView `json:"subtitles"`
}

func parseBlurayStreams(raw string) []blurayStreamView {
	out := []blurayStreamView{}
	var arr []map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&arr); err != nil {
		return out
	}
	toInt := func(v any) *int {
		switch t := v.(type) {
		case json.Number:
			if n, err := t.Int64(); err == nil {
				iv := int(n)
				return &iv
			}
		case float64:
			if t == math.Trunc(t) {
				iv := int(t)
				return &iv
			}
		}
		return nil
	}
	toStr := func(v any) *string {
		if s, ok := v.(string); ok && s != "" {
			return &s
		}
		return nil
	}
	for i, m := range arr {
		out = append(out, blurayStreamView{
			Ref:      fmt.Sprintf("embedded:%d", i),
			PID:      toInt(m["pid"]),
			Codec:    toStr(m["codec"]),
			Language: toStr(m["language"]),
			Channels: toInt(m["channels"]),
		})
	}
	return out
}

func (a *App) bluraySource(w http.ResponseWriter, r *http.Request, locale string) (*streamFile, *discSource, bool) {
	_, file, ok := a.discFileOwner(w, r, locale, blurayContainers)
	if !ok {
		return nil, nil, false
	}
	disc := discSourceForFile(file)
	if disc == nil || len(disc.Clips) == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.discMainUnreadable", nil))
		return nil, nil, false
	}
	return file, disc, true
}

func (a *App) handlePlaybackBluray(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	file, disc, ok := a.bluraySource(w, r, locale)
	if !ok {
		return
	}
	token := r.URL.Query().Get("token")
	clips := make([]blurayClipView, 0, len(disc.Clips))
	for i, clip := range disc.Clips {
		points := disc.clipEntryPoints(clip)
		if len(points) == 0 {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.clipInfoUnreadable", nil))
			return
		}
		pts := make([]int64, 0, len(points))
		spn := make([]int64, 0, len(points))
		for _, p := range points {
			pts = append(pts, p[0])
			spn = append(spn, p[1])
		}
		clips = append(clips, blurayClipView{
			URL:    fmt.Sprintf("/api/v1/playback/files/%d/bluray/%d?token=%s", file.ID, i, token),
			InTime: clip.InTime, OutTime: clip.OutTime, EntryPts: pts, EntrySpn: spn,
		})
	}
	writeOK(w, blurayView{
		Playlist: disc.PlaylistName, Clips: clips,
		Audio:     parseBlurayStreams(file.AudioRaw),
		Subtitles: parseBlurayStreams(file.SubtitleRaw),
	}, "success")
}

func (a *App) handlePlaybackBlurayClip(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	_, disc, ok := a.bluraySource(w, r, locale)
	if !ok {
		return
	}
	index, err := strconv.ParseInt(chi.URLParam(r, "index"), 10, 64)
	if err != nil || index < 0 || index >= int64(len(disc.Clips)) {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.clipMissing", nil))
		return
	}
	clip := disc.Clips[index]
	var size int64
	for _, win := range clip.ByteRanges {
		size += win[1]
	}
	if len(clip.ByteRanges) == 0 {
		info, statErr := os.Stat(clip.Path)
		if statErr != nil || !info.Mode().IsRegular() {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.clipFileMissing", nil))
			return
		}
		size = info.Size()
	}
	serveDiscWindows(w, r, clip.Path, clip.ByteRanges, size, "video/mp2t")
}

// --- trickplay ---

type trickplayIndex struct {
	IntervalMs int      `json:"interval_ms"`
	TileWidth  int      `json:"tile_width"`
	TileHeight int      `json:"tile_height"`
	Columns    int      `json:"columns"`
	Rows       int      `json:"rows"`
	Sheets     []string `json:"sheets"`
	Count      int      `json:"count"`
}

type trickplayView struct {
	Ready      bool     `json:"ready"`
	IntervalMs int      `json:"interval_ms"`
	TileWidth  int      `json:"tile_width"`
	TileHeight int      `json:"tile_height"`
	Columns    int      `json:"columns"`
	Rows       int      `json:"rows"`
	Count      int      `json:"count"`
	Sheets     []string `json:"sheets"`
}

const (
	trickplayIntervalS = 10
	trickplayColumns   = 10
	trickplayRows      = 10
	trickplayThumbW    = 320
)

func (a *App) trickplayDir(fileID int64) string {
	return filepath.Join(a.Cfg.TrickplayCacheDir, strconv.FormatInt(fileID, 10))
}

func (a *App) loadTrickplayIndex(fileID int64) *trickplayIndex {
	raw, err := os.ReadFile(filepath.Join(a.trickplayDir(fileID), "index.json"))
	if err != nil {
		return nil
	}
	var idx trickplayIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return nil
	}
	if idx.Sheets == nil {
		idx.Sheets = []string{}
	}
	return &idx
}

func buildTrickplayIndex(durationSeconds int, sheetWidth, sheetHeight int, sheets []string) trickplayIndex {
	count := int(math.Ceil(float64(durationSeconds) / trickplayIntervalS))
	if count < 1 {
		count = 1
	}
	capacity := len(sheets) * trickplayColumns * trickplayRows
	if count > capacity {
		count = capacity
	}
	return trickplayIndex{
		IntervalMs: trickplayIntervalS * 1000,
		TileWidth:  sheetWidth / trickplayColumns,
		TileHeight: sheetHeight / trickplayRows,
		Columns:    trickplayColumns,
		Rows:       trickplayRows,
		Sheets:     sheets,
		Count:      count,
	}
}

func (a *App) generateTrickplay(fileID int64, filePath string, durationSeconds int, container string) *trickplayIndex {
	if existing := a.loadTrickplayIndex(fileID); existing != nil {
		return existing
	}
	if durationSeconds <= 0 || container == "bluray" || container == "dvd" || container == "iso" {
		return nil
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil
	}
	info, err := os.Stat(filePath)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	root := a.Cfg.TrickplayCacheDir
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil
	}
	staging, err := os.MkdirTemp(root, fmt.Sprintf(".%d.", fileID))
	if err != nil {
		return nil
	}
	defer func() { _ = os.RemoveAll(staging) }()
	parent := a.closeCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 7200*time.Second)
	defer cancel()
	args := []string{
		"-v", "error", "-y", "-nostdin", "-skip_frame", "nokey", "-readrate", "4",
		"-i", filePath, "-an", "-sn", "-dn",
		"-vf", fmt.Sprintf("fps=1/%d,scale=%d:-2,tile=%dx%d", trickplayIntervalS, trickplayThumbW, trickplayColumns, trickplayRows),
		"-qscale:v", "5", filepath.Join(staging, "sprite_%03d.jpg"),
	}
	_ = procgroup.Run(procgroup.CommandContext(ctx, "ffmpeg", args...))
	entries, err := os.ReadDir(staging)
	if err != nil {
		return nil
	}
	sheets := make([]string, 0)
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "sprite_") && strings.HasSuffix(name, ".jpg") {
			if info, err := e.Info(); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
				sheets = append(sheets, name)
			}
		}
	}
	sort.Strings(sheets)
	if len(sheets) == 0 {
		return nil
	}
	width, height, ok := probeImageSize(filepath.Join(staging, sheets[0]))
	if !ok {
		return nil
	}
	idx := buildTrickplayIndex(durationSeconds, width, height, sheets)
	raw, err := json.Marshal(idx)
	if err != nil {
		return nil
	}
	if err := os.WriteFile(filepath.Join(staging, "index.json"), raw, 0o644); err != nil {
		return nil
	}
	outDir := a.trickplayDir(fileID)
	_ = os.RemoveAll(outDir)
	if err := os.Rename(staging, outDir); err != nil {
		return nil
	}
	return &idx
}

func probeImageSize(path string) (int, int, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := procgroup.Output(procgroup.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height", "-of", "csv=p=0", path))
	if err != nil {
		return 0, 0, false
	}
	parts := strings.Split(strings.TrimSpace(string(out)), ",")
	if len(parts) < 2 {
		return 0, 0, false
	}
	w, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

func (a *App) scheduleTrickplay(fileID int64, filePath string, durationSeconds int, container string, delay time.Duration) {
	a.trickplayMu.Lock()
	if a.trickplayInFlight == nil {
		a.trickplayInFlight = map[int64]bool{}
	}
	if a.trickplayInFlight[fileID] || a.loadTrickplayIndex(fileID) != nil {
		a.trickplayMu.Unlock()
		return
	}
	a.trickplayInFlight[fileID] = true
	a.trickplayMu.Unlock()
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		defer func() {
			a.trickplayMu.Lock()
			delete(a.trickplayInFlight, fileID)
			a.trickplayMu.Unlock()
		}()
		policy, err := a.loadPlaybackPolicy(context.Background())
		if err == nil && !policy.TrickplayEnabled {
			return
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-a.reaperStop:
				timer.Stop()
				return
			case <-a.closeCtx.Done():
				timer.Stop()
				return
			}
		}
		_ = a.generateTrickplay(fileID, filePath, durationSeconds, container)
	}()
}

func (a *App) handlePlaybackTrickplay(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	_, file, ok := a.requireStreamFile(w, r, locale, "errors.playback.previewUrlExpired")
	if !ok {
		return
	}
	token := r.URL.Query().Get("token")
	idx := a.loadTrickplayIndex(file.ID)
	if idx == nil {
		duration := 0
		if file.DurationSeconds != nil {
			duration = *file.DurationSeconds
		}
		a.scheduleTrickplay(file.ID, file.FilePath, duration, strings.ToLower(derefStr(file.Container)), 0)
		writeOK(w, trickplayView{Ready: false, Sheets: []string{}}, "success")
		return
	}
	sheets := make([]string, 0, len(idx.Sheets))
	for _, name := range idx.Sheets {
		sheets = append(sheets, fmt.Sprintf("/api/v1/playback/files/%d/trickplay/%s?token=%s",
			file.ID, quotePython(name), token))
	}
	writeOK(w, trickplayView{
		Ready: true, IntervalMs: idx.IntervalMs, TileWidth: idx.TileWidth,
		TileHeight: idx.TileHeight, Columns: idx.Columns, Rows: idx.Rows,
		Count: idx.Count, Sheets: sheets,
	}, "success")
}

var trickplaySheetRe = regexp.MustCompile(`^sprite_\d{3}\.jpg$`)

func (a *App) handlePlaybackTrickplaySheet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	token, ok := a.requireQueryToken(w, r, locale)
	if !ok {
		return
	}
	payload, valid := a.verifyStreamToken(r.Context(), token)
	fileID, idOK := int64Param(chi.URLParam(r, "file_id"))
	if !valid || !idOK || payload.F != fileID {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.previewUrlExpired", nil))
		return
	}
	name := chi.URLParam(r, "name")
	if !trickplaySheetRe.MatchString(name) {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.previewMissing", nil))
		return
	}
	target := filepath.Join(a.trickplayDir(fileID), name)
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.previewMissing", nil))
		return
	}
	serveFileWithRanges(w, r, target, info.Size(), "image/jpeg")
}

// serveDiscWindows publishes a whole file when windows is empty, otherwise the
// concatenated byte windows of the image file.
func serveDiscWindows(w http.ResponseWriter, r *http.Request, path string, windows [][2]int64, size int64, contentType string) {
	if len(windows) == 0 {
		serveFileWithRanges(w, r, path, size, contentType)
		return
	}
	serveFileWindows(w, r, path, windows, contentType)
}
