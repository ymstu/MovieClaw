package library

import (
	"bytes"
	"encoding/xml"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// embyImageExts is the order Emby's LocalImageProvider uses when two files
// share the same stem with different extensions (first wins).
var embyImageExts = []string{".png", ".jpg", ".jpeg", ".webp", ".tbn", ".gif", ".svg"}

// LocalNFOActor is one <actor> node from a sidecar NFO.
type LocalNFOActor struct {
	Name         string
	Role         *string
	Thumb        *string
	SortOrder    *int
	TMDbPersonID *int64
}

// LocalNFO is the Emby MovieNfoParser view of a sidecar NFO. Pointers keep the
// "absent" state distinct from empty values. Identity fields (tmdbid /
// uniqueid) are deliberately not parsed: local content never acquires a remote
// identity from its NFO.
type LocalNFO struct {
	NfoName         string
	Title           *string
	OriginalTitle   *string
	SortTitle       *string
	Plot            *string
	Tagline         *string
	Year            *int
	ReleaseDate     *string
	RuntimeMinutes  *int
	Rating          *float64
	CriticRating    *float64
	Genres          []string
	Tags            []string
	Studios         []string
	Directors       []string
	Writers         []string
	OriginCountries []string
	ContentRating   *string
	SeriesName      *string
	Actors          []LocalNFOActor
}

// localIsInMixedFolder mirrors Emby's MovieResolver IsInMixedFolder rule for
// local-content libraries: a video directly under a library root is in the
// top parent (mixed), and a folder holding more than one direct video file is
// mixed. Folder-level (unprefixed) artwork is not used for mixed folders.
func localIsInMixedFolder(dir string, roots []string) bool {
	dir = filepath.Clean(dir)
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		if filepath.Clean(root) == dir {
			return true
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return true
	}
	videos := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if scanVideoExts[strings.ToLower(filepath.Ext(name))] {
			videos++
			if videos > 1 {
				return true
			}
		}
	}
	return false
}

func localRegularFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// LocalNFOPath resolves the sidecar NFO path Emby's MovieNfoSaver would use
// for a local video. It never walks above the containing folder.
func LocalNFOPath(videoPath string, roots []string, container string) string {
	videoPath = filepath.Clean(videoPath)
	dir := filepath.Dir(videoPath)
	container = strings.ToLower(strings.TrimSpace(container))
	if container == "dvd" || container == "bluray" {
		// Emby's disc item Path is the disc folder itself; accept either that
		// folder or a file inside VIDEO_TS/BDMV.
		discDir := videoPath
		if info, err := os.Stat(videoPath); (err == nil && !info.IsDir()) || (err != nil && filepath.Ext(videoPath) != "") {
			discDir = dir
			if base := strings.ToLower(filepath.Base(discDir)); base == "video_ts" || base == "bdmv" {
				discDir = filepath.Dir(discDir)
			}
		}
		if container == "dvd" {
			p := filepath.Join(discDir, "VIDEO_TS", "VIDEO_TS.nfo")
			if localRegularFile(p) {
				return p
			}
		}
		p := filepath.Join(discDir, filepath.Base(discDir)+".nfo")
		if localRegularFile(p) {
			return p
		}
		return ""
	}
	ext := filepath.Ext(videoPath)
	if ext != "" {
		p := strings.TrimSuffix(videoPath, ext) + ".nfo"
		if localRegularFile(p) {
			return p
		}
	}
	if !localIsInMixedFolder(dir, roots) {
		p := filepath.Join(dir, "movie.nfo")
		if localRegularFile(p) {
			return p
		}
	}
	return ""
}

// ReadLocalNFO parses a sidecar NFO using Emby's BaseNfoParser/MovieNfoParser
// rules. The root element is not validated; a trailing bare URL after the last
// closing tag is ignored the same way MovieNfoParser does.
func ReadLocalNFO(path string) *LocalNFO {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	text := strings.TrimPrefix(string(raw), "\ufeff")
	text = strings.TrimLeft(text, " \n\r\t")
	idx := strings.LastIndex(text, "</")
	if idx == -1 {
		return nil
	}
	end := strings.Index(text[idx:], ">")
	if end == -1 {
		return nil
	}
	text = text[:idx+end+1]
	root := parseEmbyXMLTree(text)
	if root == nil {
		return nil
	}
	n := &LocalNFO{NfoName: filepath.Base(path)}
	for _, c := range root.Children {
		switch c.Name {
		case "title", "localtitle", "name":
			if v := strings.TrimSpace(c.Text); v != "" {
				n.Title = &v
			}
		case "originaltitle":
			if v := strings.TrimSpace(c.Text); v != "" {
				n.OriginalTitle = &v
			}
		case "sorttitle":
			if v := strings.TrimSpace(c.Text); v != "" {
				n.SortTitle = &v
			}
		case "biography", "plot", "review":
			if v := strings.TrimSpace(c.Text); v != "" {
				n.Plot = &v
			}
		case "outline":
			// Compatibility with scrapers that emit <outline>; Emby itself
			// has no outline branch.
			if n.Plot == nil {
				if v := strings.TrimSpace(c.Text); v != "" {
					n.Plot = &v
				}
			}
		case "tagline":
			if v := strings.TrimSpace(c.Text); v != "" {
				n.Tagline = &v
			}
		case "mpaa":
			if v := strings.TrimSpace(c.Text); v != "" {
				n.ContentRating = &v
			}
		case "runtime":
			fields := strings.Fields(strings.TrimSpace(c.Text))
			if len(fields) > 0 {
				if v, err := strconv.Atoi(fields[0]); err == nil && v > 0 {
					n.RuntimeMinutes = &v
				}
			}
		case "studio":
			if v := strings.TrimSpace(c.Text); v != "" {
				n.Studios = appendUniqueFold(n.Studios, v)
			}
		case "director":
			for _, name := range splitNFONames(c.Text) {
				n.Directors = appendUniqueFold(n.Directors, name)
			}
		case "writer":
			for _, name := range splitNFONames(c.Text) {
				n.Writers = appendUniqueFold(n.Writers, name)
			}
		case "credits":
			for _, name := range splitSlashNames(c.Text) {
				n.Writers = appendUniqueFold(n.Writers, name)
			}
		case "country", "placeofbirth":
			for _, name := range splitSlashNames(c.Text) {
				n.OriginCountries = appendUniqueFold(n.OriginCountries, name)
			}
		case "genre":
			for _, name := range splitSlashNames(c.Text) {
				n.Genres = appendUniqueFold(n.Genres, name)
			}
		case "style", "tag":
			if v := strings.TrimSpace(c.Text); v != "" {
				n.Tags = appendUniqueFold(n.Tags, v)
			}
		case "year":
			if v, err := strconv.Atoi(strings.TrimSpace(c.Text)); err == nil && v > 1850 {
				n.Year = &v
			}
		case "rating":
			if v, ok := parseLooseFloat(c.Text); ok {
				n.Rating = &v
			}
		case "aired", "formed", "premiered", "releasedate":
			if t, ok := parseLocalDate(c.Text); ok {
				s := t.Format("2006-01-02")
				n.ReleaseDate = &s
				y := t.Year()
				n.Year = &y
			}
		case "ratings":
			parseEmbyRatingsNode(c, n)
		case "set":
			if v := parseEmbySetName(c); v != "" {
				n.SeriesName = &v
			}
		case "actor":
			if actor, ok := parseEmbyActorNode(c); ok {
				n.Actors = append(n.Actors, actor)
				if len(n.Actors) >= maxNFOCast {
					return n
				}
			}
		}
	}
	return n
}

func parseEmbyXMLTree(text string) *xmlNode {
	dec := xml.NewDecoder(bytes.NewReader([]byte(text)))
	dec.Strict = false
	var root *xmlNode
	var stack []*xmlNode
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &xmlNode{Name: strings.ToLower(t.Name.Local), Attrs: map[string]string{}}
			for _, a := range t.Attr {
				n.Attrs[strings.ToLower(a.Name.Local)] = a.Value
			}
			if len(stack) == 0 {
				if root != nil {
					return root
				}
				root = n
			} else {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, n)
			}
			stack = append(stack, n)
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].Text += string(t)
			}
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	if len(stack) != 0 {
		return nil
	}
	return root
}

func parseEmbyRatingsNode(node *xmlNode, n *LocalNFO) {
	for _, r := range node.children("rating") {
		name := strings.TrimSpace(r.Attrs["name"])
		if name == "" {
			continue
		}
		ratingMax := 10.0
		if v, ok := parseLooseFloat(r.Attrs["max"]); ok && v > 0 {
			ratingMax = v
		}
		val := 0.0
		if raw := r.childText("value"); raw != nil {
			if v, ok := parseLooseFloat(*raw); ok {
				val = v
			}
		}
		if val <= 0 {
			continue
		}
		v := val / ratingMax * 10
		if strings.EqualFold(name, "tomatometerallcritics") {
			cp := v * 10
			n.CriticRating = &cp
			continue
		}
		if strings.EqualFold(r.Attrs["default"], "true") || n.Rating == nil {
			cp := v
			n.Rating = &cp
		}
	}
}

func parseEmbySetName(set *xmlNode) string {
	if name := set.childText("name"); name != nil {
		return strings.TrimSpace(*name)
	}
	return strings.TrimSpace(set.Text)
}

func parseEmbyActorNode(node *xmlNode) (LocalNFOActor, bool) {
	var actor LocalNFOActor
	name := ""
	role := ""
	thumb := ""
	for _, c := range node.Children {
		switch c.Name {
		case "name":
			name = c.Text
		case "role":
			if v := strings.TrimSpace(c.Text); v != "" {
				role = v
			}
		case "thumb":
			if v := strings.TrimSpace(c.Text); v != "" {
				thumb = v
			}
		case "sortorder":
			if v, err := strconv.Atoi(strings.TrimSpace(c.Text)); err == nil {
				actor.SortOrder = &v
			}
		default:
			if strings.HasSuffix(strings.ToLower(c.Name), "id") {
				if c.Name == "tmdbid" {
					if v, err := strconv.ParseInt(strings.TrimSpace(c.Text), 10, 64); err == nil && v > 0 {
						actor.TMDbPersonID = &v
					}
				}
			}
		}
	}
	actor.Name = strings.TrimSpace(name)
	if actor.Name == "" {
		return actor, false
	}
	if role != "" {
		actor.Role = &role
	}
	// Local sidecars keep http(s) avatar URLs only (relative paths have no
	// serving channel); this matches the existing detail-page contract.
	if lower := strings.ToLower(thumb); strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		actor.Thumb = &thumb
	}
	return actor, true
}

// splitNFONames mirrors Emby BaseNfoParser.SplitNames.
func splitNFONames(value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	sep := []string{","}
	if strings.ContainsAny(value, "|;") {
		sep = []string{"|", ";"}
	}
	value = strings.Trim(value, ",|;")
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.FieldsFunc(value, func(r rune) bool {
		for _, s := range sep {
			if string(r) == s {
				return true
			}
		}
		return false
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func splitSlashNames(value string) []string {
	parts := strings.Split(value, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func appendUniqueFold(list []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return list
	}
	lower := strings.ToLower(value)
	for _, existing := range list {
		if strings.ToLower(existing) == lower {
			return list
		}
	}
	return append(list, value)
}

func parseLooseFloat(raw string) (float64, bool) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.ReplaceAll(text, ",", "."), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// parseLocalDate accepts the same loose date forms as the Python reference:
// YYYY-MM-DD, ISO timestamps, YYYY, and YYYY:MM:DD hh:mm:ss.
func parseLocalDate(raw string) (time.Time, bool) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return time.Time{}, false
	}
	head := text
	if len(head) > 10 {
		head = head[:10]
	}
	if len(text) >= 10 && text[4] == ':' {
		head = strings.ReplaceAll(head, ":", "-")
	}
	if t, err := time.Parse("2006-01-02", head); err == nil {
		return t, true
	}
	if len(text) >= 4 && allDigits(text[:4]) {
		y, _ := strconv.Atoi(text[:4])
		if y >= 1900 && y <= 2100 {
			return time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC), true
		}
	}
	return time.Time{}, false
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
