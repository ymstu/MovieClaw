package library

import "testing"

func TestEvidenceCandidatesFallsBackToEntryDir(t *testing.T) {
	root := "/virtual/2"
	filePath := "/virtual/2/F1 2025 布拉德皮特 4K原盘REMUX 杜比视界 精修简体中字/FormuIa.1.The.Movie.2025.UHD.BluRay.REMUX.DV.HDR.HEVC.TrueHD7.1.Atmos-老K.mkv"
	candidates := evidenceCandidates("movie", root, filePath, false, 2026)
	if len(candidates) < 2 {
		t.Fatalf("candidates=%+v, want file name and directory readings", candidates)
	}
	if candidates[0].Title != "FormuIa 1 The Movie" || candidates[0].Year == nil || *candidates[0].Year != 2025 {
		t.Fatalf("primary=%+v", candidates[0])
	}
	if candidates[1].Title != "F1" || candidates[1].Year == nil || *candidates[1].Year != 2025 {
		t.Fatalf("fallback=%+v, want F1 2025", candidates[1])
	}
}

func TestDegradedEvidencesFixLookalikeTitle(t *testing.T) {
	year := 2025
	forms := degradedEvidences(&LocalEvidence{Title: "FormuIa 1 The Movie", Year: &year})
	titles := map[string]bool{}
	for _, form := range forms {
		titles[form.Title] = true
	}
	for _, want := range []string{"Formula 1 The Movie", "Formula 1"} {
		if !titles[want] {
			t.Fatalf("degraded forms=%v, want %q", titles, want)
		}
	}
}
