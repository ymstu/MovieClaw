package library

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func intPtrCh(v int) *int { return &v }

func TestChapterEffectiveAndSyntheticHelpers(t *testing.T) {
	if got := SynthCount(intPtrCh(89)); got != 0 {
		t.Fatalf("89s synth count=%d", got)
	}
	if got := SynthCount(intPtrCh(90)); got != 3 {
		t.Fatalf("90s synth count=%d", got)
	}
	if got := SynthCount(intPtrCh(10800)); got != 12 {
		t.Fatalf("10800s synth count=%d", got)
	}
	synth := SynthesizeChapters(intPtrCh(600))
	if len(synth) != 6 {
		t.Fatalf("600s synth=%d", len(synth))
	}
	if synth[0].StartMs != 36000 || *synth[0].EndMs != 141600 || synth[5].StartMs != 564000 || *synth[5].EndMs != 600000 {
		t.Fatalf("synth edges=%+v %+v", synth[0], synth[5])
	}

	embedded := `[{"start_ms":5000,"end_ms":9000,"title":"B"},{"start_ms":1000,"end_ms":2000,"title":""},{"start_ms":600000,"title":"late"}]`
	eff := EffectiveChapters(&embedded, intPtrCh(600))
	if len(eff) != 2 || eff[0].StartMs != 1000 || *eff[0].EndMs != 5000 || eff[0].Title != nil ||
		eff[1].StartMs != 5000 || *eff[1].EndMs != 9000 || eff[1].Title == nil || *eff[1].Title != "B" {
		t.Fatalf("effective=%+v", eff)
	}
	one := `[{"start_ms":1000}]`
	if got := EffectiveChapters(&one, intPtrCh(90)); len(got) != 3 || !got[0].Synthetic {
		t.Fatalf("single embedded falls back to synth: %+v", got)
	}
}

func TestChapterStillPlanAndCompleteness(t *testing.T) {
	chapters := []Chapter{{Index: 0, StartMs: 0}, {Index: 1, StartMs: 5000}}
	if planned, _ := StillPlan(chapters, intPtrCh(10)); len(planned) != 2 {
		t.Fatalf("planned=%d", len(planned))
	}
	if planned, reason := StillPlan(chapters, intPtrCh(3)); len(planned) != 1 || reason != "" {
		t.Fatalf("duration filter planned=%d reason=%q", len(planned), reason)
	}
	closeChapters := []Chapter{{Index: 0, StartMs: 0}, {Index: 1, StartMs: 500}}
	if planned, reason := StillPlan(closeChapters, intPtrCh(10)); len(planned) != 0 || reason == "" {
		t.Fatalf("close chapters planned=%d reason=%q", len(planned), reason)
	}
	many := make([]Chapter, 49)
	for i := range many {
		many[i] = Chapter{Index: i, StartMs: int64(i) * 5000}
	}
	if planned, reason := StillPlan(many, intPtrCh(600)); len(planned) != 0 || reason == "" {
		t.Fatalf("many chapters planned=%d reason=%q", len(planned), reason)
	}

	root := t.TempDir()
	itemID, fileID := int64(7), int64(9)
	row := ChapterFileRow{ID: fileID, MediaItemID: &itemID}
	if StillsComplete(row, root) {
		t.Fatalf("null chapters/images must be incomplete")
	}
	empty := `[]`
	row.Chapters, row.ChapterImages = &empty, &empty
	if !StillsComplete(row, root) {
		t.Fatalf("no planned chapters must be complete")
	}
	row.Chapters = &[]string{`[{"start_ms":0},{"start_ms":5000}]`}[0]
	tombstone := `[{"start_ms":0,"failed":true},{"start_ms":5000,"failed":true}]`
	row.ChapterImages = &tombstone
	if !StillsComplete(row, root) {
		t.Fatalf("tombstones must count as complete")
	}
	rel := ChapterImageRelPath(itemID, fileID, 0)
	withImage := `[{"start_ms":0,"frame_ms":1200,"image":"` + rel + `"},{"start_ms":5000,"failed":true}]`
	row.ChapterImages = &withImage
	if StillsComplete(row, root) {
		t.Fatalf("missing image file must be incomplete")
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !StillsComplete(row, root) {
		t.Fatalf("image file present must be complete")
	}
	row.State = "trashed"
	if StillsEligible(row) {
		t.Fatalf("trashed row must not be eligible")
	}
}

func TestChapterFilterChains(t *testing.T) {
	sdr := buildFilterChains(videoColor{}, "scale='min(960,iw)':-2", "thumbnail=n=5", "showinfo")
	if len(sdr) != 1 || strings.Contains(strings.Join(sdr[0], ","), "tonemapx") {
		t.Fatalf("sdr chains=%v", sdr)
	}
	hdr := buildFilterChains(videoColor{hdr: "HDR10"}, "scale", "thumbnail=n=5", "showinfo")
	if len(hdr) != 2 || !strings.Contains(strings.Join(hdr[0], ","), "tonemapx=tonemap=bt2390") {
		t.Fatalf("hdr chains=%v", hdr)
	}
	dvProfile := 8
	compat := buildFilterChains(videoColor{hdr: "Dolby Vision", dvProfile: &dvProfile, dvBackwardCompat: true},
		"scale", "thumbnail=n=5", "showinfo")
	if len(compat) != 2 {
		t.Fatalf("compat dv chains=%v", compat)
	}
	p5 := 5
	incompat := buildFilterChains(videoColor{hdr: "Dolby Vision", dvProfile: &p5, dvBackwardCompat: false},
		"scale", "thumbnail=n=5", "showinfo")
	if len(incompat) != 1 || !strings.Contains(strings.Join(incompat[0], ","), "tonemapx") {
		t.Fatalf("p5 chains=%v", incompat)
	}
	ignored := buildFilterChains(videoColor{hdr: "HDR10", dvProfile: &p5, dvBackwardCompat: false},
		"scale", "thumbnail=n=5", "showinfo")
	if len(ignored) != 2 || !strings.Contains(strings.Join(ignored[0], ","), "apply_dovi=0") {
		t.Fatalf("dv ignored chains=%v", ignored)
	}
}

func TestExtractFileStillsMissingFFmpegKeepsNull(t *testing.T) {
	emptyBin := t.TempDir()
	t.Setenv("PATH", emptyBin)
	root := t.TempDir()
	video := filepath.Join(root, "video.mkv")
	if err := os.WriteFile(video, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	images, missing := ExtractFileStills(
		context.Background(), video, 1, 2,
		[]Chapter{{Index: 0, StartMs: 0}, {Index: 1, StartMs: 5000}},
		intPtrCh(10), nil, filepath.Join(root, "images"), map[int64]ChapterImage{}, false,
	)
	if !missing || images != nil {
		t.Fatalf("missing ffmpeg images=%v missing=%v", images, missing)
	}
}
