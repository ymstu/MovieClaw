package library

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/procgroup"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	localPosterMaxWidth   = 1280
	localThumbMaxWidth    = 1280
	localBackdropMaxWidth = 1920
	localPhotoMaxEdge     = 720
	localFFmpegTimeout    = 90 * time.Second
)

type localAssetFile struct {
	itemKind   string
	libraryID  int64
	filePath   string
	container  string
	duration   *int
	hdr        *string
	videoCodec string
}

// ensureLocalAssets absorbs local sidecar artwork and (when enabled) generates
// poster/backdrop JPEGs for a local item. Failures degrade to an empty asset
// slot so the next refresh can retry; they never fail the caller.
func (s *Service) ensureLocalAssets(ctx context.Context, itemID int64, force bool) error {
	root := s.AssetsRoot()
	if root == "" {
		return nil
	}
	var itemKind, itemSource string
	if err := s.DB.SQL.QueryRowContext(ctx, `SELECT kind, source FROM media_item WHERE id = ?`, itemID).Scan(&itemKind, &itemSource); err != nil {
		return nil
	}
	if itemSource != "local" {
		return nil
	}
	var chosen *localAssetFile
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT lf.library_id, lf.file_path, COALESCE(lf.container, ''), lf.duration_seconds, lf.hdr, COALESCE(lf.video_codec, '')
FROM library_file lf JOIN library l ON l.id = lf.library_id
WHERE lf.media_item_id = ? AND lf.state = 'in_place' AND lf.ignored_at IS NULL
  AND COALESCE(l.generate_thumbnails, 1) != 0
ORDER BY lf.file_path, lf.id`, itemID)
	if err != nil {
		return nil
	}
	for rows.Next() {
		var f localAssetFile
		var duration sql.NullInt64
		var hdr sql.NullString
		if err := rows.Scan(&f.libraryID, &f.filePath, &f.container, &duration, &hdr, &f.videoCodec); err != nil {
			continue
		}
		if duration.Valid {
			v := int(duration.Int64)
			f.duration = &v
		}
		if hdr.Valid {
			v := hdr.String
			f.hdr = &v
		}
		f.itemKind = itemKind
		chosen = &f
		break
	}
	_ = rows.Close()
	if chosen == nil {
		return nil
	}
	itemDir := s.itemAssetDir(itemID)
	if err := os.MkdirAll(itemDir, 0o755); err != nil {
		return nil
	}
	relPrefix := strconv.FormatInt(itemID, 10)
	posterDest := filepath.Join(itemDir, "poster.jpg")
	thumbDest := filepath.Join(itemDir, "thumb.jpg")
	backdropDest := filepath.Join(itemDir, "backdrop.jpg")

	var existingPoster, existingThumb, existingBackdrop, existingLogo, existingBlur sql.NullString
	var existingW, existingH sql.NullInt64
	_ = s.DB.SQL.QueryRowContext(ctx, `
SELECT poster_file, thumb_file, backdrop_file, logo_file, poster_blur, poster_width, poster_height
FROM media_metadata WHERE media_item_id = ?`, itemID).
		Scan(&existingPoster, &existingThumb, &existingBackdrop, &existingLogo, &existingBlur, &existingW, &existingH)

	posterRel := ""
	thumbRel := ""
	backdropRel := ""
	logoRel := ""
	var posterW, posterH *int
	posterBlur := ""

	posterReady := !force && existingPoster.Valid && existingPoster.String != "" && localAssetExists(root, existingPoster.String)
	thumbReady := !force && existingThumb.Valid && existingThumb.String != "" && localAssetExists(root, existingThumb.String)
	backdropReady := !force && existingBackdrop.Valid && existingBackdrop.String != "" && localAssetExists(root, existingBackdrop.String)
	logoReady := !force && existingLogo.Valid && existingLogo.String != "" && localAssetExists(root, existingLogo.String)

	if chosen.itemKind == "photo" || scanImageExts[strings.ToLower(filepath.Ext(chosen.filePath))] {
		if !posterReady {
			if w, h, ok := writePhotoThumbnail(chosen.filePath, posterDest); ok {
				posterRel = relPrefix + "/poster.jpg"
				posterW, posterH = &w, &h
				posterBlur = localPosterBlur(posterDest)
			} else if force {
				_ = os.Remove(posterDest)
			}
		} else {
			posterRel = existingPoster.String
			if existingW.Valid && existingH.Valid {
				w, h := int(existingW.Int64), int(existingH.Int64)
				posterW, posterH = &w, &h
			}
			if existingBlur.Valid {
				posterBlur = existingBlur.String
			}
		}
		if force {
			_ = os.Remove(backdropDest)
		}
	} else {
		isDisc := localVideoIsDisc(chosen.container)
		isStrm := strings.EqualFold(strings.TrimSpace(chosen.container), "strm")
		posterSidecars, _ := s.LocalItemArtworks(ctx, chosen.libraryID, itemID, "poster")
		thumbSidecars, _ := s.LocalItemArtworks(ctx, chosen.libraryID, itemID, "thumb")
		fanartSidecars, _ := s.LocalItemArtworks(ctx, chosen.libraryID, itemID, "fanart")
		logoSidecars, _ := s.LocalItemArtworks(ctx, chosen.libraryID, itemID, "logo")

		if !posterReady {
			posterBuilt := false
			if len(posterSidecars) > 0 {
				if w, h, ok := writePosterAsset(posterSidecars[0], posterDest); ok {
					posterW, posterH = &w, &h
					posterBuilt = true
				}
			}
			if !posterBuilt && len(thumbSidecars) > 0 {
				if w, h, ok := writePosterAsset(thumbSidecars[0], posterDest); ok {
					posterW, posterH = &w, &h
					posterBuilt = true
				}
			}
			if !posterBuilt && !isDisc && !isStrm && chosen.videoCodec != "" {
				if idx := ffprobeAttachedPicIndex(ctx, chosen.filePath); idx >= 0 {
					if localExtractAttachedPic(ctx, chosen.filePath, idx, posterDest) {
						if w, h, ok := imageDimensions(posterDest); ok {
							posterW, posterH = &w, &h
							posterBuilt = true
						}
					}
				}
			}
			if !posterBuilt && !isDisc && !isStrm && chosen.videoCodec != "" {
				if localGrabFrame(ctx, chosen.filePath, posterDest, chosen.duration, chosen.hdr) {
					if w, h, ok := imageDimensions(posterDest); ok {
						posterW, posterH = &w, &h
						posterBuilt = true
					}
				}
			}
			if posterBuilt {
				posterRel = relPrefix + "/poster.jpg"
				posterBlur = localPosterBlur(posterDest)
			} else {
				_ = os.Remove(posterDest)
			}
		} else {
			posterRel = existingPoster.String
			if existingW.Valid && existingH.Valid {
				w, h := int(existingW.Int64), int(existingH.Int64)
				posterW, posterH = &w, &h
			}
			if existingBlur.Valid {
				posterBlur = existingBlur.String
			}
		}

		if !backdropReady {
			if len(fanartSidecars) > 0 {
				if writeBackdropAsset(fanartSidecars[0], backdropDest) {
					backdropRel = relPrefix + "/backdrop.jpg"
				} else {
					_ = os.Remove(backdropDest)
				}
			} else {
				_ = os.Remove(backdropDest)
			}
		} else {
			backdropRel = existingBackdrop.String
		}

		if !thumbReady {
			if len(thumbSidecars) > 0 {
				if writeThumbAsset(thumbSidecars[0], thumbDest) {
					thumbRel = relPrefix + "/thumb.jpg"
				} else {
					_ = os.Remove(thumbDest)
				}
			} else {
				_ = os.Remove(thumbDest)
			}
		} else {
			thumbRel = existingThumb.String
		}

		if !logoReady {
			if len(logoSidecars) > 0 {
				if rel, ok := copyLogoAsset(logoSidecars[0], itemDir, relPrefix); ok {
					logoRel = rel
				}
			}
		} else {
			logoRel = existingLogo.String
		}
	}

	now := settings.FormatDBTime(time.Now().UTC())
	posterArg := any(nil)
	if posterRel != "" {
		posterArg = posterRel
	}
	backdropArg := any(nil)
	if backdropRel != "" {
		backdropArg = backdropRel
	}
	thumbArg := any(nil)
	if thumbRel != "" {
		thumbArg = thumbRel
	}
	logoArg := any(nil)
	if logoRel != "" {
		logoArg = logoRel
	}
	blurArg := any(nil)
	if posterBlur != "" {
		blurArg = posterBlur
	}
	_, _ = s.DB.SQL.ExecContext(ctx, `
UPDATE media_metadata SET updated_at = ?, poster_file = ?, backdrop_file = ?, thumb_file = ?, logo_file = ?,
  poster_width = ?, poster_height = ?, poster_blur = ?
WHERE media_item_id = ?`,
		now, posterArg, backdropArg, thumbArg, logoArg, nilIfInt(posterW), nilIfInt(posterH), blurArg, itemID)
	return nil
}

func localAssetExists(root, rel string) bool {
	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func imageDimensions(path string) (int, int, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer func() { _ = f.Close() }()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

func localEncodeJPEG(src image.Image, maxWidth, quality int) ([]byte, int, int, bool) {
	if src == nil {
		return nil, 0, 0, false
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, 0, 0, false
	}
	nw, nh := w, h
	if maxWidth > 0 && w > maxWidth {
		nw = maxWidth
		nh = int(math.Round(float64(h) * float64(maxWidth) / float64(w)))
		if nh < 1 {
			nh = 1
		}
	}
	out := image.NewRGBA(image.Rect(0, 0, nw, nh))
	bg := [3]float64{8, 10, 16}
	for y := 0; y < nh; y++ {
		sy := (float64(y)+0.5)*float64(h)/float64(nh) - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= h {
			y1 = h - 1
		}
		fy := sy - float64(y0)
		for x := 0; x < nw; x++ {
			sx := (float64(x)+0.5)*float64(w)/float64(nw) - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= w {
				x1 = w - 1
			}
			fx := sx - float64(x0)
			var r, g, bl, a float64
			for _, p := range []struct {
				dx, dy int
				wgt    float64
			}{{0, 0, (1 - fx) * (1 - fy)}, {1, 0, fx * (1 - fy)}, {0, 1, (1 - fx) * fy}, {1, 1, fx * fy}} {
				if p.wgt == 0 {
					continue
				}
				cx, cy := x0, y0
				if p.dx == 1 {
					cx = x1
				}
				if p.dy == 1 {
					cy = y1
				}
				cr, cg, cb, ca := src.At(b.Min.X+cx, b.Min.Y+cy).RGBA()
				r += float64(cr) / 257 * p.wgt
				g += float64(cg) / 257 * p.wgt
				bl += float64(cb) / 257 * p.wgt
				a += float64(ca) / 257 * p.wgt
			}
			alpha := a / 255
			r = r*alpha + bg[0]*(1-alpha)
			g = g*alpha + bg[1]*(1-alpha)
			bl = bl*alpha + bg[2]*(1-alpha)
			out.SetRGBA(x, y, color.RGBA{R: clampByte(r), G: clampByte(g), B: clampByte(bl), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: quality}); err != nil {
		return nil, 0, 0, false
	}
	return buf.Bytes(), nw, nh, true
}

func clampByte(v float64) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(math.Round(v))
}

func writePosterAsset(srcPath, dest string) (int, int, bool) {
	ext := strings.ToLower(filepath.Ext(srcPath))
	data, err := os.ReadFile(srcPath)
	if err != nil || len(data) == 0 {
		return 0, 0, false
	}
	if ext == ".jpg" || ext == ".jpeg" {
		if w, h, ok := imageDimensions(srcPath); ok {
			if err := os.WriteFile(dest, data, 0o644); err == nil {
				return w, h, true
			}
		}
	}
	if img, _, err := image.Decode(bytes.NewReader(data)); err == nil {
		if out, w, h, ok := localEncodeJPEG(img, 0, 85); ok {
			if err := os.WriteFile(dest, out, 0o644); err == nil {
				return w, h, true
			}
		}
	}
	if localFFmpegConvert(srcPath, dest) {
		if w, h, ok := imageDimensions(dest); ok {
			return w, h, true
		}
	}
	return 0, 0, false
}

func writeBackdropAsset(srcPath, dest string) bool {
	ext := strings.ToLower(filepath.Ext(srcPath))
	data, err := os.ReadFile(srcPath)
	if err != nil || len(data) == 0 {
		return false
	}
	if img, _, err := image.Decode(bytes.NewReader(data)); err == nil {
		if out, _, _, ok := localEncodeJPEG(img, localBackdropMaxWidth, 85); ok {
			return os.WriteFile(dest, out, 0o644) == nil
		}
	}
	if ext != "" && localFFmpegConvert(srcPath, dest) {
		return true
	}
	return false
}

func writeThumbAsset(srcPath, dest string) bool {
	data, err := os.ReadFile(srcPath)
	if err != nil || len(data) == 0 {
		return false
	}
	if img, _, err := image.Decode(bytes.NewReader(data)); err == nil {
		if out, _, _, ok := localEncodeJPEG(img, localThumbMaxWidth, 85); ok {
			return os.WriteFile(dest, out, 0o644) == nil
		}
	}
	if ext := strings.ToLower(filepath.Ext(srcPath)); ext != "" && localFFmpegConvert(srcPath, dest) {
		return true
	}
	return false
}

func writePhotoThumbnail(srcPath, dest string) (int, int, bool) {
	data, err := os.ReadFile(srcPath)
	if err != nil || len(data) == 0 {
		return 0, 0, false
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		if !localFFmpegConvert(srcPath, dest) {
			return 0, 0, false
		}
		return imageDimensions(dest)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	maxWidth := 0
	if w > h && w > localPhotoMaxEdge {
		maxWidth = localPhotoMaxEdge
	} else if h > localPhotoMaxEdge {
		// Limit the long edge for portrait photos as well.
		maxWidth = int(math.Round(float64(w) * float64(localPhotoMaxEdge) / float64(h)))
	}
	out, nw, nh, ok := localEncodeJPEG(img, maxWidth, 85)
	if !ok {
		return 0, 0, false
	}
	if err := os.WriteFile(dest, out, 0o644); err != nil {
		return 0, 0, false
	}
	return nw, nh, true
}

func localPosterBlur(posterPath string) string {
	data, err := os.ReadFile(posterPath)
	if err != nil {
		return ""
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return ""
	}
	out, _, _, ok := localEncodeJPEG(img, 16, 45)
	if !ok {
		return ""
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(out)
}

func copyLogoAsset(srcPath, itemDir, relPrefix string) (string, bool) {
	ext := strings.ToLower(filepath.Ext(srcPath))
	if ext == "" || !embyImageExtSet[ext] {
		ext = ".png"
	}
	dest := filepath.Join(itemDir, "logo"+ext)
	data, err := os.ReadFile(srcPath)
	if err != nil || len(data) == 0 {
		return "", false
	}
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		return "", false
	}
	return relPrefix + "/logo" + ext, true
}

func localFFmpegConvert(srcPath, dest string) bool {
	runCtx, cancel := context.WithTimeout(context.Background(), localFFmpegTimeout)
	defer cancel()
	cmd := procgroup.CommandContext(runCtx, "ffmpeg", "-v", "error", "-y", "-i", srcPath, "-frames:v", "1", "-q:v", "3", dest)
	if err := procgroup.Run(cmd); err != nil {
		_ = os.Remove(dest)
		return false
	}
	info, err := os.Stat(dest)
	return err == nil && info.Size() > 0
}

func ffprobeAttachedPicIndex(ctx context.Context, videoPath string) int {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"-v", "error", "-select_streams", "v", "-show_entries", "stream=index,disposition=attached_pic", "-of", "json", videoPath}
	out, err := procgroup.Output(procgroup.CommandContext(probeCtx, "ffprobe", args...))
	if err != nil {
		return -1
	}
	var payload struct {
		Streams []struct {
			Index       int            `json:"index"`
			Disposition map[string]any `json:"disposition"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &payload) != nil {
		return -1
	}
	for _, st := range payload.Streams {
		if v, ok := asInt(st.Disposition["attached_pic"]); ok && v == 1 {
			return st.Index
		}
	}
	return -1
}

func localExtractAttachedPic(ctx context.Context, videoPath string, streamIndex int, dest string) bool {
	runCtx, cancel := context.WithTimeout(ctx, localFFmpegTimeout)
	defer cancel()
	cmd := procgroup.CommandContext(runCtx, "ffmpeg", "-v", "error", "-y",
		"-i", videoPath, "-map", fmt.Sprintf("0:%d", streamIndex), "-frames:v", "1", "-q:v", "3", dest)
	if err := procgroup.Run(cmd); err != nil {
		_ = os.Remove(dest)
		return false
	}
	info, err := os.Stat(dest)
	return err == nil && info.Size() > 0
}

func localGrabFrame(ctx context.Context, videoPath, dest string, durationSeconds *int, hdr *string) bool {
	position := 10.0
	if durationSeconds != nil && *durationSeconds > 0 {
		position = math.Max(1.0, float64(*durationSeconds)*0.1)
	}
	chains := FilterChainsForVideo(ctx, videoPath, hdr, "scale='min(1280,iw)':-2", "thumbnail=n=24")
	if len(chains) == 0 {
		return false
	}
	baseChain := chains[len(chains)-1]
	primaryChain := chains[0]
	attempts := []struct {
		seek  float64
		chain []string
	}{
		{position, primaryChain},
		{position, baseChain},
		{0, baseChain},
	}
	for _, attempt := range attempts {
		runCtx, cancel := context.WithTimeout(ctx, localFFmpegTimeout)
		cmd := procgroup.CommandContext(runCtx, "ffmpeg", "-v", "error", "-y",
			"-ss", fmt.Sprintf("%.3f", attempt.seek), "-i", videoPath,
			"-an", "-sn", "-vf", strings.Join(attempt.chain, ","),
			"-frames:v", "1", "-q:v", "3", dest)
		err := procgroup.Run(cmd)
		cancel()
		if err != nil {
			_ = os.Remove(dest)
			continue
		}
		if info, statErr := os.Stat(dest); statErr == nil && info.Size() > 0 {
			return true
		}
	}
	return false
}

// ensureLocalAssetsForLibrary runs the scan-time asset pass with a small worker
// pool for local video items whose poster/backdrop/thumb are still missing.
func (s *Service) ensureLocalAssetsForLibrary(ctx context.Context, libID int64) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT mi.id
FROM media_item mi
JOIN library_file lf ON lf.media_item_id = mi.id
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE lf.library_id = ? AND lf.state = 'in_place' AND lf.ignored_at IS NULL
  AND mi.source = 'local'
  AND (mm.poster_file IS NULL OR mm.backdrop_file IS NULL OR mm.thumb_file IS NULL)
ORDER BY mi.id`, libID)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	if len(ids) == 0 {
		return
	}
	workers := 3
	if len(ids) < workers {
		workers = len(ids)
	}
	ch := make(chan int64)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range ch {
				_ = s.ensureLocalAssets(ctx, id, false)
			}
		}()
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		ch <- id
	}
	close(ch)
	wg.Wait()
}
