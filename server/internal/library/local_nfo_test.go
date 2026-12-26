package library

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestNFO(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadLocalNFOEmbyFields(t *testing.T) {
	dir := t.TempDir()
	path := writeTestNFO(t, dir, "video.nfo", `<?xml version="1.0"?>
<customroot>
  <title>第一标题</title>
  <localtitle>本地标题</localtitle>
  <originaltitle>Original</originaltitle>
  <plot>剧情</plot>
  <outline>不该覆盖剧情</outline>
  <tagline>标语</tagline>
  <runtime>95 min extra</runtime>
  <genre>剧情/家庭</genre>
  <tag>春节</tag>
  <studio>Studio A</studio>
  <studio>Studio B</studio>
  <director>导演甲|导演乙</director>
  <director>导演丙, 导演丁</director>
  <writer>编剧甲, 编剧乙</writer>
  <credits>Credits A/Credits B</credits>
  <country>中国/美国</country>
  <mpaa>PG-13</mpaa>
  <year>1800</year>
  <ratings>
    <rating name="themoviedb" max="10" default="true"><value>8.2</value></rating>
    <rating name="imdb"><value>7</value></rating>
  </ratings>
  <rating>7.5</rating>
  <set><name>嵌套系列</name></set>
  <actor><name>演员甲</name><role>主角</role><thumb>https://img.example.com/a.jpg</thumb><tmdbid>123</tmdbid></actor>
  <actor><name>演员乙</name><role>配角</role><thumb>relative.jpg</thumb></actor>
</customroot>
https://example.com/after-closing-tag`)
	nfo := ReadLocalNFO(path)
	if nfo == nil {
		t.Fatal("ReadLocalNFO returned nil")
	}
	if nfo.Title == nil || *nfo.Title != "本地标题" {
		t.Fatalf("title=%v", nfo.Title)
	}
	if nfo.OriginalTitle == nil || *nfo.OriginalTitle != "Original" {
		t.Fatalf("originaltitle=%v", nfo.OriginalTitle)
	}
	if nfo.Plot == nil || *nfo.Plot != "剧情" {
		t.Fatalf("plot=%v", nfo.Plot)
	}
	if nfo.Tagline == nil || *nfo.Tagline != "标语" {
		t.Fatalf("tagline=%v", nfo.Tagline)
	}
	if nfo.RuntimeMinutes == nil || *nfo.RuntimeMinutes != 95 {
		t.Fatalf("runtime=%v", nfo.RuntimeMinutes)
	}
	if len(nfo.Genres) != 2 || nfo.Genres[0] != "剧情" || nfo.Genres[1] != "家庭" {
		t.Fatalf("genres=%v", nfo.Genres)
	}
	if len(nfo.Tags) != 1 || nfo.Tags[0] != "春节" {
		t.Fatalf("tags=%v", nfo.Tags)
	}
	if len(nfo.Studios) != 2 || nfo.Studios[1] != "Studio B" {
		t.Fatalf("studios=%v", nfo.Studios)
	}
	// Emby SplitNames: a value containing | or ; splits on |/;, otherwise on ,.
	if len(nfo.Directors) != 4 || nfo.Directors[0] != "导演甲" || nfo.Directors[3] != "导演丁" {
		t.Fatalf("directors=%v", nfo.Directors)
	}
	if len(nfo.Writers) != 4 || nfo.Writers[0] != "编剧甲" || nfo.Writers[3] != "Credits B" {
		t.Fatalf("writers=%v", nfo.Writers)
	}
	if len(nfo.OriginCountries) != 2 || nfo.OriginCountries[0] != "中国" {
		t.Fatalf("countries=%v", nfo.OriginCountries)
	}
	if nfo.ContentRating == nil || *nfo.ContentRating != "PG-13" {
		t.Fatalf("mpaa=%v", nfo.ContentRating)
	}
	// year 1800 is rejected (>1850 required); top-level rating after ratings wins.
	if nfo.Year != nil {
		t.Fatalf("year=%v, want nil", *nfo.Year)
	}
	if nfo.Rating == nil || *nfo.Rating < 7.49 || *nfo.Rating > 7.51 {
		t.Fatalf("rating=%v", nfo.Rating)
	}
	if nfo.SeriesName == nil || *nfo.SeriesName != "嵌套系列" {
		t.Fatalf("series=%v", nfo.SeriesName)
	}
	if len(nfo.Actors) != 2 {
		t.Fatalf("actors=%v", nfo.Actors)
	}
	if nfo.Actors[0].Thumb == nil || *nfo.Actors[0].Thumb != "https://img.example.com/a.jpg" {
		t.Fatalf("actor thumb=%v", nfo.Actors[0].Thumb)
	}
	if nfo.Actors[0].TMDbPersonID == nil || *nfo.Actors[0].TMDbPersonID != 123 {
		t.Fatalf("actor tmdb=%v", nfo.Actors[0].TMDbPersonID)
	}
	if nfo.Actors[1].Thumb != nil {
		t.Fatalf("relative thumb should be dropped: %v", *nfo.Actors[1].Thumb)
	}
}

func TestReadLocalNFOEmbyRatingOrderAndSetPlain(t *testing.T) {
	dir := t.TempDir()
	path := writeTestNFO(t, dir, "video.nfo", `<movie>
  <rating>7.5</rating>
  <ratings>
    <rating name="themoviedb" max="5" default="true"><value>4</value></rating>
    <rating name="other"><value>2</value></rating>
  </ratings>
  <set>裸文本系列</set>
  <year>2019</year>
</movie>`)
	nfo := ReadLocalNFO(path)
	if nfo == nil {
		t.Fatal("ReadLocalNFO returned nil")
	}
	// default=true overwrites the earlier top-level rating, value/max*10 = 8.
	if nfo.Rating == nil || *nfo.Rating < 7.99 || *nfo.Rating > 8.01 {
		t.Fatalf("rating=%v", nfo.Rating)
	}
	if nfo.SeriesName == nil || *nfo.SeriesName != "裸文本系列" {
		t.Fatalf("series=%v", nfo.SeriesName)
	}
	if nfo.Year == nil || *nfo.Year != 2019 {
		t.Fatalf("year=%v", nfo.Year)
	}
}

func TestReadLocalNFORequiresClosingTag(t *testing.T) {
	dir := t.TempDir()
	path := writeTestNFO(t, dir, "video.nfo", `<movie><title>没有闭合</title>`)
	if nfo := ReadLocalNFO(path); nfo != nil {
		t.Fatalf("expected nil for NFO without closing tag, got %+v", nfo)
	}
}

func TestLocalNFOPathEmbyRules(t *testing.T) {
	root := t.TempDir()
	// Mixed folder: only the video-stem NFO is used; movie.nfo is ignored.
	mixed := filepath.Join(root, "Mixed")
	if err := os.MkdirAll(mixed, 0o755); err != nil {
		t.Fatal(err)
	}
	videoA := filepath.Join(mixed, "a.mp4")
	videoB := filepath.Join(mixed, "b.mp4")
	_ = os.WriteFile(videoA, []byte("a"), 0o644)
	_ = os.WriteFile(videoB, []byte("b"), 0o644)
	movieNFO := writeTestNFO(t, mixed, "movie.nfo", `<movie><title>shared</title></movie>`)
	if got := LocalNFOPath(videoA, []string{root}, "mp4"); got != "" {
		t.Fatalf("mixed folder movie.nfo should not be used, got %q", got)
	}
	aNFO := writeTestNFO(t, mixed, "a.nfo", `<movie><title>a</title></movie>`)
	if got := LocalNFOPath(videoA, []string{root}, "mp4"); got != aNFO {
		t.Fatalf("mixed stem nfo=%q want %q", got, aNFO)
	}
	_ = movieNFO

	// Non-mixed folder: movie.nfo is the fallback when no stem NFO exists.
	alone := filepath.Join(root, "Alone")
	if err := os.MkdirAll(alone, 0o755); err != nil {
		t.Fatal(err)
	}
	aloneVideo := filepath.Join(alone, "clip.mp4")
	_ = os.WriteFile(aloneVideo, []byte("clip"), 0o644)
	aloneNFO := writeTestNFO(t, alone, "movie.nfo", `<movie><title>alone</title></movie>`)
	if got := LocalNFOPath(aloneVideo, []string{root}, "mp4"); got != aloneNFO {
		t.Fatalf("non-mixed movie.nfo=%q want %q", got, aloneNFO)
	}

	// A file directly under the library root is in the top parent (mixed):
	// movie.nfo in the root is not treated as its sidecar.
	rootVideo := filepath.Join(root, "root.mp4")
	_ = os.WriteFile(rootVideo, []byte("root"), 0o644)
	writeTestNFO(t, root, "movie.nfo", `<movie><title>root</title></movie>`)
	if got := LocalNFOPath(rootVideo, []string{root}, "mp4"); got != "" {
		t.Fatalf("root movie.nfo should not be used, got %q", got)
	}
	rootNFO := writeTestNFO(t, root, "root.nfo", `<movie><title>root</title></movie>`)
	if got := LocalNFOPath(rootVideo, []string{root}, "mp4"); got != rootNFO {
		t.Fatalf("root stem nfo=%q want %q", got, rootNFO)
	}

	// DVD disc path: VIDEO_TS/VIDEO_TS.nfo first.
	dvdDir := filepath.Join(root, "Disc")
	if err := os.MkdirAll(filepath.Join(dvdDir, "VIDEO_TS"), 0o755); err != nil {
		t.Fatal(err)
	}
	dvdNFO := writeTestNFO(t, filepath.Join(dvdDir, "VIDEO_TS"), "VIDEO_TS.nfo", `<movie><title>dvd</title></movie>`)
	if got := LocalNFOPath(filepath.Join(dvdDir, "VIDEO_TS", "VIDEO_TS.IFO"), []string{root}, "dvd"); got != dvdNFO {
		t.Fatalf("dvd nfo=%q want %q", got, dvdNFO)
	}
	// Emby disc items use the disc folder as their path.
	if got := LocalNFOPath(dvdDir, []string{root}, "dvd"); got != dvdNFO {
		t.Fatalf("dvd folder nfo=%q want %q", got, dvdNFO)
	}
	bluDir := filepath.Join(root, "Blu")
	if err := os.MkdirAll(filepath.Join(bluDir, "BDMV"), 0o755); err != nil {
		t.Fatal(err)
	}
	bluNFO := writeTestNFO(t, bluDir, "Blu.nfo", `<movie><title>blu</title></movie>`)
	if got := LocalNFOPath(bluDir, []string{root}, "bluray"); got != bluNFO {
		t.Fatalf("bluray folder nfo=%q want %q", got, bluNFO)
	}
	if got := LocalNFOPath(filepath.Join(bluDir, "BDMV", "index.bdmv"), []string{root}, "bluray"); got != bluNFO {
		t.Fatalf("bluray file nfo=%q want %q", got, bluNFO)
	}
}

func TestReadLocalNFOBareURLTruncation(t *testing.T) {
	dir := t.TempDir()
	path := writeTestNFO(t, dir, "video.nfo", `<movie><title>标题</title></movie> https://example.com/movie.nfo`)
	nfo := ReadLocalNFO(path)
	if nfo == nil || nfo.Title == nil || !strings.Contains(*nfo.Title, "标题") {
		t.Fatalf("nfo=%+v", nfo)
	}
}
