package library

import "testing"

// Ledger rows store the Chinese source sentence beside the message key. Reading
// them back must render the reader's language, which relies on the reverse
// lookup agreeing with i18n.stored.legacy_keys.
func TestLocalizeStoredDuplicateReasons(t *testing.T) {
	cases := []struct {
		stored string
		wantEN string
		wantDE string
	}{
		{"档位最高", "Highest quality tier", "Höchste Qualitätsstufe"},
		{"同档，最近入库", "Same tier: most recently imported", ""},
		{"同档，占着标准文件名", "Same tier: uses the standard filename", ""},
		{"规格没探全，实测码率更高", "Incomplete specifications: higher measured bitrate", ""},
	}
	for _, tc := range cases {
		stored := tc.stored
		if got := LocalizeOptionalText("en", &stored); got == nil || *got != tc.wantEN {
			t.Fatalf("%q en=%v want %q", tc.stored, got, tc.wantEN)
		}
		if tc.wantDE == "" {
			continue
		}
		if got := LocalizeOptionalText("de", &stored); got == nil || *got != tc.wantDE {
			t.Fatalf("%q de=%v want %q", tc.stored, got, tc.wantDE)
		}
	}
	// A sentence the catalog does not know is left untouched.
	unknown := "完全自定义的一句话"
	if got := LocalizeOptionalText("en", &unknown); got == nil || *got != unknown {
		t.Fatalf("unknown text=%v", got)
	}
}
