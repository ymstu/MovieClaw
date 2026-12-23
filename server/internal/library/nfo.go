package library

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// NO_NFO is the nfo_fingerprint sentinel meaning "checked, no NFO present".
const NO_NFO = ""

const maxNFOCast = 40

// NfoIdentity is the identity declared by an entry-level NFO root element.
type NfoIdentity struct {
	Kind   string
	TMDBID *int64
}

type NfoActor struct {
	Name         string
	Role         *string
	Thumb        *string
	TMDbPersonID *int64
}

type EntryMetadata struct {
	Plot           *string
	Rating         *float64
	RuntimeMinutes *int
	Genres         []string
	Directors      []string
	Actors         []NfoActor
	SeriesName     *string
	NfoName        string
}

func (m *EntryMetadata) HasContent() bool {
	return m != nil && (m.Plot != nil || m.Rating != nil || m.RuntimeMinutes != nil || len(m.Genres) > 0 || len(m.Actors) > 0)
}

type EpisodeNfo struct {
	Title   *string
	Plot    *string
	Aired   *string
	Season  *int
	Episode *int
}

var nfoRootSliceRe = regexp.MustCompile(`(?s)<(movie|tvshow|episodedetails)[\s>].*?</(movie|tvshow|episodedetails)>`)

type xmlNode struct {
	Name     string
	Attrs    map[string]string
	Text     string
	Children []*xmlNode
}

func (n *xmlNode) child(name string) *xmlNode {
	lname := strings.ToLower(name)
	for _, c := range n.Children {
		if c.Name == lname {
			return c
		}
	}
	return nil
}

func (n *xmlNode) children(name string) []*xmlNode {
	lname := strings.ToLower(name)
	var out []*xmlNode
	for _, c := range n.Children {
		if c.Name == lname {
			out = append(out, c)
		}
	}
	return out
}

func (n *xmlNode) childText(name string) *string {
	c := n.child(name)
	if c == nil {
		return nil
	}
	v := strings.TrimSpace(c.Text)
	if v == "" {
		return nil
	}
	return &v
}

func (n *xmlNode) childTexts(name string) []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range n.children(name) {
		v := strings.TrimSpace(c.Text)
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func parseXMLTree(text string) *xmlNode {
	// Kodi allows junk after XML; prefer an explicit root element slice.
	slice := strings.TrimSpace(text)
	if m := nfoRootSliceRe.FindString(text); m != "" {
		slice = m
	}
	dec := xml.NewDecoder(bytes.NewReader([]byte(slice)))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose
	var root *xmlNode
	var stack []*xmlNode
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			if root != nil {
				break
			}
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
	return root
}

func readNFOFile(path string) *xmlNode {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return parseXMLTree(string(raw))
}

func toPositiveInt(raw *string) *int {
	if raw == nil {
		return nil
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(strings.ReplaceAll(*raw, ",", ".")), 64)
	if err != nil || v <= 0 {
		return nil
	}
	n := int(v)
	return &n
}

func toPositiveInt64(raw *string) *int64 {
	if raw == nil {
		return nil
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(strings.ReplaceAll(*raw, ",", ".")), 64)
	if err != nil || v <= 0 {
		return nil
	}
	n := int64(v)
	return &n
}

func toNonNegInt(raw *string) *int {
	if raw == nil {
		return nil
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(strings.ReplaceAll(*raw, ",", ".")), 64)
	if err != nil || v < 0 {
		return nil
	}
	n := int(v)
	return &n
}

func parseRatingNode(root *xmlNode) *float64 {
	type cand struct {
		priority int
		raw      *string
	}
	var cands []cand
	for _, ratings := range root.children("ratings") {
		for _, r := range ratings.children("rating") {
			name := strings.ToLower(r.Attrs["name"])
			p := 1
			if name == "themoviedb" {
				p = 0
			}
			cands = append(cands, cand{p, r.childText("value")})
		}
	}
	for i := 1; i < len(cands); i++ {
		for j := i; j > 0 && cands[j].priority < cands[j-1].priority; j-- {
			cands[j], cands[j-1] = cands[j-1], cands[j]
		}
	}
	cands = append(cands, cand{9, root.childText("rating")})
	for _, c := range cands {
		if c.raw == nil {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(strings.ReplaceAll(*c.raw, ",", ".")), 64)
		if err == nil && v > 0 && v <= 10 {
			r := math.Round(v*10) / 10
			return &r
		}
	}
	return nil
}

func parseSetName(root *xmlNode) *string {
	set := root.child("set")
	if set == nil {
		return nil
	}
	if name := set.childText("name"); name != nil {
		return name
	}
	if v := strings.TrimSpace(set.Text); v != "" {
		return &v
	}
	return nil
}

func rootTMDBID(root *xmlNode) *int64 {
	for _, u := range root.children("uniqueid") {
		if strings.EqualFold(u.Attrs["type"], "tmdb") {
			if v := toPositiveInt64(u.childTextDirect()); v != nil {
				return v
			}
		}
	}
	return toPositiveInt64(root.childText("tmdbid"))
}

func (n *xmlNode) childTextDirect() *string {
	v := strings.TrimSpace(n.Text)
	if v == "" {
		return nil
	}
	return &v
}

// ReadEntryIdentity parses an entry-level NFO's declared kind and TMDB id.
func ReadEntryIdentity(path string) *NfoIdentity {
	root := readNFOFile(path)
	if root == nil {
		return nil
	}
	var kind string
	switch root.Name {
	case "movie":
		kind = "movie"
	case "tvshow":
		kind = "tv"
	default:
		return nil
	}
	return &NfoIdentity{Kind: kind, TMDBID: rootTMDBID(root)}
}

// ReadTMDBID returns only the entry-level TMDB id from an NFO.
func ReadTMDBID(path string) *int64 {
	if id := ReadEntryIdentity(path); id != nil {
		return id.TMDBID
	}
	return nil
}

// ReadEntryMetadata parses an entry-level NFO's display fields.
func ReadEntryMetadata(path string) *EntryMetadata {
	root := readNFOFile(path)
	if root == nil || (root.Name != "movie" && root.Name != "tvshow") {
		return nil
	}
	m := &EntryMetadata{NfoName: filepath.Base(path)}
	m.Plot = root.childText("plot")
	if m.Plot == nil {
		m.Plot = root.childText("outline")
	}
	m.Rating = parseRatingNode(root)
	m.RuntimeMinutes = toPositiveInt(root.childText("runtime"))
	m.Genres = root.childTexts("genre")
	m.Directors = root.childTexts("director")
	m.SeriesName = parseSetName(root)
	for _, a := range root.children("actor") {
		name := a.childText("name")
		if name == nil {
			continue
		}
		actor := NfoActor{Name: *name}
		if role := a.childText("role"); role != nil {
			actor.Role = role
		}
		if thumb := a.childText("thumb"); thumb != nil && (strings.HasPrefix(strings.ToLower(*thumb), "http://") || strings.HasPrefix(strings.ToLower(*thumb), "https://")) {
			actor.Thumb = thumb
		}
		actor.TMDbPersonID = toPositiveInt64(a.childText("tmdbid"))
		m.Actors = append(m.Actors, actor)
		if len(m.Actors) >= maxNFOCast {
			break
		}
	}
	return m
}

// ReadEpisodeMetadata parses a sidecar episode NFO.
func ReadEpisodeMetadata(path string) *EpisodeNfo {
	root := readNFOFile(path)
	if root == nil || root.Name != "episodedetails" {
		return nil
	}
	e := &EpisodeNfo{Title: root.childText("title")}
	e.Plot = root.childText("plot")
	if e.Plot == nil {
		e.Plot = root.childText("outline")
	}
	e.Aired = root.childText("aired")
	e.Season = toNonNegInt(root.childText("season"))
	e.Episode = toPositiveInt(root.childText("episode"))
	return e
}

// NFOFingerprint returns "<mtime_ns>:<size>" or "" when missing.
func NFOFingerprint(path string) *string {
	st, err := os.Stat(path)
	if err != nil {
		return nil
	}
	v := fmt.Sprintf("%d:%d", st.ModTime().UnixNano(), st.Size())
	return &v
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func identityLines(rootTag string, itemID int64, tmdbID int64, title, originalTitle string, year *int, imdbID *string) []string {
	lines := []string{
		`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`,
		"<" + rootTag + ">",
		"  <title>" + xmlEscape(title) + "</title>",
		"  <originaltitle>" + xmlEscape(originalTitle) + "</originaltitle>",
	}
	if year != nil {
		lines = append(lines, fmt.Sprintf("  <year>%d</year>", *year))
	}
	lines = append(lines, fmt.Sprintf("  <tmdbid>%d</tmdbid>", tmdbID))
	lines = append(lines, fmt.Sprintf(`  <uniqueid type="tmdb" default="true">%d</uniqueid>`, tmdbID))
	if imdbID != nil && *imdbID != "" {
		lines = append(lines, `  <uniqueid type="imdb">`+xmlEscape(*imdbID)+`</uniqueid>`)
	}
	_ = itemID
	return lines
}

// RewriteIdentityNFO overwrites a conflicting NFO with a minimal identity NFO.
func RewriteIdentityNFO(nfoPath string, kind string, tmdbID int64, title, originalTitle string, year *int, imdbID *string) bool {
	rootTag := "tvshow"
	if kind == "movie" {
		rootTag = "movie"
	}
	lines := identityLines(rootTag, 0, tmdbID, title, originalTitle, year, imdbID)
	lines = append(lines, "</"+rootTag+">")
	if err := os.WriteFile(nfoPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		return false
	}
	return true
}

type NFOWriteItem struct {
	Kind          string
	TMDBID        int64
	Title         string
	OriginalTitle string
	Year          *int
	IMDBID        *string
}

type NFOWriteMeta struct {
	Overview        *string
	Tagline         *string
	RuntimeMinutes  *int
	ContentRating   *string
	ReleaseDate     *string
	VoteAverage     *float64
	VoteCount       *int
	SeriesName      *string
	Genres          []string
	Studios         []string
	OriginCountries []string
	Directors       []string
	Cast            []map[string]any
	ScrapedAt       *string
	NfoFingerprint  *string
	ImageBaseURL    string
	Absorbed        bool
}

func kindConflictingNFO(entryDir, kind string, tmdbID int64) string {
	other := "tvshow.nfo"
	if kind != "movie" {
		other = "movie.nfo"
	}
	p := filepath.Join(entryDir, other)
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		if id := ReadEntryIdentity(p); id != nil {
			// Existing opposite kind NFO with a different tmdb id is a conflict.
			if id.TMDBID == nil || *id.TMDBID != tmdbID {
				return p
			}
		} else {
			return p
		}
	}
	return ""
}

func coalesceBool(meta *NFOWriteMeta, fallback bool) bool {
	if meta == nil {
		return fallback
	}
	return meta.Absorbed
}

// WriteFullNFO writes the complete entry NFO, preserving mtime when content is
// unchanged and refusing conflicting/unabsorbed existing NFOs.
func WriteFullNFO(entryDir string, item NFOWriteItem, meta *NFOWriteMeta) *string {
	if st, err := os.Stat(entryDir); err != nil || !st.IsDir() {
		return nil
	}
	rootTag := "tvshow"
	nfoName := "tvshow.nfo"
	if item.Kind == "movie" {
		rootTag = "movie"
		nfoName = "movie.nfo"
	}
	nfoPath := filepath.Join(entryDir, nfoName)
	if kindConflictingNFO(entryDir, item.Kind, item.TMDBID) != "" {
		return nil
	}
	if st, err := os.Stat(nfoPath); err == nil && !st.IsDir() {
		if declared := ReadTMDBID(nfoPath); declared != nil && *declared != item.TMDBID {
			return nil
		}
		if meta == nil || meta.ScrapedAt == nil {
			return nil
		}
		if !coalesceBool(meta, false) {
			return nil
		}
	}
	lines := identityLines(rootTag, 0, item.TMDBID, item.Title, item.OriginalTitle, item.Year, item.IMDBID)
	if meta != nil {
		if meta.Overview != nil && *meta.Overview != "" {
			lines = append(lines, "  <plot>"+xmlEscape(*meta.Overview)+"</plot>")
		}
		if meta.Tagline != nil && *meta.Tagline != "" {
			lines = append(lines, "  <tagline>"+xmlEscape(*meta.Tagline)+"</tagline>")
		}
		if meta.RuntimeMinutes != nil && *meta.RuntimeMinutes > 0 {
			lines = append(lines, fmt.Sprintf("  <runtime>%d</runtime>", *meta.RuntimeMinutes))
		}
		if meta.ContentRating != nil && *meta.ContentRating != "" {
			lines = append(lines, "  <mpaa>"+xmlEscape(*meta.ContentRating)+"</mpaa>")
		}
		if meta.ReleaseDate != nil && *meta.ReleaseDate != "" {
			lines = append(lines, "  <premiered>"+xmlEscape(*meta.ReleaseDate)+"</premiered>")
		}
		if meta.VoteAverage != nil && *meta.VoteAverage > 0 {
			voteLine := ""
			if meta.VoteCount != nil && *meta.VoteCount > 0 {
				voteLine = fmt.Sprintf("\n      <votes>%d</votes>", *meta.VoteCount)
			}
			lines = append(lines, "  <ratings>\n"+
				`    <rating name="themoviedb" max="10" default="true">`+
				fmt.Sprintf("\n      <value>%s</value>", formatFloat(*meta.VoteAverage))+voteLine+
				"\n    </rating>\n  </ratings>")
		}
		if meta.SeriesName != nil && *meta.SeriesName != "" {
			lines = append(lines, "  <set>", "    <name>"+xmlEscape(*meta.SeriesName)+"</name>", "  </set>")
		}
		for _, g := range meta.Genres {
			lines = append(lines, "  <genre>"+xmlEscape(g)+"</genre>")
		}
		for _, s := range meta.Studios {
			lines = append(lines, "  <studio>"+xmlEscape(s)+"</studio>")
		}
		for _, c := range meta.OriginCountries {
			lines = append(lines, "  <country>"+xmlEscape(c)+"</country>")
		}
		for _, d := range meta.Directors {
			lines = append(lines, "  <director>"+xmlEscape(d)+"</director>")
		}
		count := 0
		for _, actor := range meta.Cast {
			if count >= maxNFOCast {
				break
			}
			name, _ := actor["name"].(string)
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			lines = append(lines, "  <actor>", "    <name>"+xmlEscape(name)+"</name>")
			if ch, _ := actor["character"].(string); ch != "" {
				lines = append(lines, "    <role>"+xmlEscape(ch)+"</role>")
			}
			if pp, _ := actor["profile_path"].(string); pp != "" && meta.ImageBaseURL != "" {
				lines = append(lines, "    <thumb>"+xmlEscape(strings.TrimRight(meta.ImageBaseURL, "/")+"/w300"+pp)+"</thumb>")
			}
			if pid, ok := intFromAny(actor["tmdb_person_id"]); ok && pid > 0 {
				lines = append(lines, fmt.Sprintf("    <tmdbid>%d</tmdbid>", pid))
			}
			if order, ok := intFromAny(actor["order"]); ok {
				lines = append(lines, fmt.Sprintf("    <order>%d</order>", order))
			}
			lines = append(lines, "  </actor>")
			count++
		}
	}
	lines = append(lines, "</"+rootTag+">")
	content := strings.Join(lines, "\n") + "\n"
	if existing, err := os.ReadFile(nfoPath); err == nil && string(existing) == content {
		return &nfoPath
	}
	if err := os.WriteFile(nfoPath, []byte(content), 0o644); err != nil {
		return nil
	}
	return &nfoPath
}

func formatFloat(v float64) string {
	s := strconv.FormatFloat(v, 'f', -1, 64)
	return s
}

type NFOWriteEpisode struct {
	Video          string
	Name           string
	SeasonNumber   int
	EpisodeNumber  int
	Overview       *string
	AirDate        *string
	RuntimeMinutes *int
	Absorbed       bool
}

// WriteEpisodeNFO writes <video>.nfo and returns the aligned path or nil.
func WriteEpisodeNFO(ep NFOWriteEpisode) *string {
	nfoPath := strings.TrimSuffix(ep.Video, filepath.Ext(ep.Video)) + ".nfo"
	if st, err := os.Stat(nfoPath); err == nil && !st.IsDir() {
		hasContent := (ep.Overview != nil && *ep.Overview != "") || ep.AirDate != nil
		if !ep.Absorbed || !hasContent {
			return nil
		}
	}
	lines := []string{
		`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`,
		"<episodedetails>",
		"  <title>" + xmlEscape(ep.Name) + "</title>",
		fmt.Sprintf("  <season>%d</season>", ep.SeasonNumber),
		fmt.Sprintf("  <episode>%d</episode>", ep.EpisodeNumber),
	}
	if ep.Overview != nil && *ep.Overview != "" {
		lines = append(lines, "  <plot>"+xmlEscape(*ep.Overview)+"</plot>")
	}
	if ep.AirDate != nil && *ep.AirDate != "" {
		lines = append(lines, "  <aired>"+xmlEscape(*ep.AirDate)+"</aired>")
	}
	if ep.RuntimeMinutes != nil && *ep.RuntimeMinutes > 0 {
		lines = append(lines, fmt.Sprintf("  <runtime>%d</runtime>", *ep.RuntimeMinutes))
	}
	lines = append(lines, "</episodedetails>")
	content := strings.Join(lines, "\n") + "\n"
	if existing, err := os.ReadFile(nfoPath); err == nil && string(existing) == content {
		return &nfoPath
	}
	if err := os.WriteFile(nfoPath, []byte(content), 0o644); err != nil {
		return nil
	}
	return &nfoPath
}

// EntryNPOCandidates returns entry NFO candidate paths in priority order.
func EntryNFOCandidates(kind, entryDir, root, filePath string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if entryDir != "" {
		name := "movie.nfo"
		if kind == "tv" {
			name = "tvshow.nfo"
		}
		add(filepath.Join(entryDir, name))
	}
	ext := filepath.Ext(filePath)
	if ext != "" {
		add(strings.TrimSuffix(filePath, ext) + ".nfo")
	}
	// Walk up to root for entry NFOs, matching kind first.
	cur := filepath.Dir(filePath)
	root = filepath.Clean(root)
	for {
		name := "movie.nfo"
		if kind == "tv" {
			name = "tvshow.nfo"
		}
		add(filepath.Join(cur, name))
		if filepath.Clean(cur) == root || filepath.Dir(cur) == cur {
			break
		}
		cur = filepath.Dir(cur)
	}
	return out
}
