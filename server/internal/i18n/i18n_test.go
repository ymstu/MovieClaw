package i18n

import "testing"

func TestNegotiate(t *testing.T) {
	cases := map[string]string{
		"":                  "zh-Hans",
		"   ":               "zh-Hans",
		"en-US,en;q=0.9":    "en",
		"zh-CN,zh;q=0.9":    "zh-Hans",
		"de;q=0.5,en;q=0.9": "en",
		"fr-FR,ja;q=0.8":    "en",
		"es;q=0":            "en",
		"es-419":            "es",
		"EN":                "en",
	}
	for input, want := range cases {
		if got := Negotiate(input); got != want {
			t.Errorf("Negotiate(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestMessagesAndICU(t *testing.T) {
	if got := T("zh-Hans", "auth.status.signedIn", nil); got != "登录成功" {
		t.Fatalf("signedIn = %q", got)
	}
	if got := T("en", "auth.status.signedIn", nil); got != "Signed in" {
		t.Fatalf("en signedIn = %q", got)
	}
	if got := T("zh-Hans", "auth.status.signedOutSwitched", map[string]any{"name": "viewer"}); got != "已退出登录，已切换到 viewer" {
		t.Fatalf("signedOutSwitched = %q", got)
	}
	// ICU plural/select/number subset.
	if got := Render("zh-Hans", "已切换 {name}", map[string]any{"name": "abc"}); got != "已切换 abc" {
		t.Fatalf("Render = %q", got)
	}
	if got := Render("en", "{count, plural, =0 {none} other {# items}}", map[string]any{"count": 3}); got != "3 items" {
		t.Fatalf("plural = %q", got)
	}
	if got := Render("en", "{has, select, yes {yes} other {no}}", map[string]any{"has": "yes"}); got != "yes" {
		t.Fatalf("select = %q", got)
	}
}
