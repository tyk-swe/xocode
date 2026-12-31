package searchtext

import (
	"slices"
	"strings"
	"testing"
)

func TestNormalizeUnicodeFoldingAndPunctuation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{"CAFÉ au lait", "cafe au lait"},
		{"résumé naïve über", "resume naive uber"},
		{"Łódź Øresund Đorđe Ħamrun Ŧest ıstanbul", "lodz oresund dorde hamrun test istanbul"},
		{"Straße Æon Œuvre Þorn", "strasse aeon oeuvre thorn"},
		{"don’t ‘quote’ “double” foo—bar", `don't 'quote' "double" foo-bar`},
		{"ﬁle ﬂow ＡＢＣ", "file flow abc"},
		{"東京タワーとがく", "東京タワーとがく"},
		{"한글 테스트", "한글 테스트"},
	}

	for _, tc := range cases {
		if got := Normalize(tc.in); got != tc.want {
			t.Errorf("Normalize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeMarkdownDecoding(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{"See [Retry Guide](https://example.com/docs/retry_(v2)) now", "see retry guide now"},
		{"Image ![System Diagram](https://img.test/a.png) here", "image system diagram here"},
		{`Escaped foo\_bar and \[tag\] and \*star\*`, "escaped foo_bar and [tag] and *star*"},
		{`Code arr[0] = (a + b) and C:\Users\name`, `code arr[0] = (a + b) and c:\users\name`},
		{"Link [Café résumé](https://x.test/path)!", "link cafe resume!"},
	}

	for _, tc := range cases {
		if got := NormalizeMarkdown(tc.in); got != tc.want {
			t.Errorf("NormalizeMarkdown(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCJKBigrams(t *testing.T) {
	t.Parallel()

	if got := CJKBigrams("hello world 123"); got != "" {
		t.Fatalf("expected empty bigrams for ASCII, got %q", got)
	}
	if got := CJKBigrams("界"); got != "" {
		t.Fatalf("expected empty bigrams for single CJK rune, got %q", got)
	}
	if got := CJKBigrams("東京タワー"); got != "東京 京タ タワ ワー" {
		t.Fatalf("CJKBigrams Japanese = %q", got)
	}
	if got := CJKBigrams("検索と検索"); got != "検索 索と と検" {
		t.Fatalf("CJKBigrams dedupe = %q", got)
	}
	if got := CJKBigrams("한글 테스트"); got != "한글 테스 스트" {
		t.Fatalf("CJKBigrams Korean = %q", got)
	}
}

func TestParseQuery(t *testing.T) {
	t.Parallel()

	quoted := ParseQuery(`"Café au lait"`)
	if !quoted.Quoted || !slices.Equal(quoted.Tokens, []string{"cafe au lait"}) {
		t.Fatalf("quoted query = %+v", quoted)
	}

	multi := ParseQuery("  Billing   RETRY  billing ")
	if multi.Quoted || !slices.Equal(multi.Tokens, []string{"billing", "retry"}) {
		t.Fatalf("multi query = %+v", multi)
	}

	inline := ParseQuery(`"billing retry" prod`)
	if inline.Quoted || !slices.Equal(inline.Tokens, []string{"billing retry", "prod"}) {
		t.Fatalf("inline phrase query = %+v", inline)
	}

	special := ParseQuery(`with "quoted"`)
	if special.Quoted || !slices.Equal(special.Tokens, []string{"with", `"quoted"`}) {
		t.Fatalf("special query = %+v", special)
	}

	empty := ParseQuery(`""`)
	if len(empty.Tokens) != 0 {
		t.Fatalf("empty quoted query = %+v", empty)
	}
}

func TestFindMatchRangeMapsMultiByteAndMarkdownOffsets(t *testing.T) {
	t.Parallel()

	original := strings.Repeat("界", 50) + " [Café Guide](https://example.com/very/long/url) and résumé"
	q := ParseQuery("resume")
	start, length, ok := FindMatchRange(original, true, q)
	if !ok {
		t.Fatal("expected match for resume")
	}
	runes := []rune(original)
	got := string(runes[start : start+length])
	if got != "résumé" {
		t.Fatalf("mapped slice = %q (start=%d len=%d), want %q", got, start, length, "résumé")
	}

	qLink := ParseQuery("cafe guide")
	start, length, ok = FindMatchRange(original, true, qLink)
	if !ok {
		t.Fatal("expected match for cafe guide")
	}
	got = string(runes[start : start+length])
	if got != "Café Guide" {
		t.Fatalf("mapped link slice = %q, want %q", got, "Café Guide")
	}
}

func TestScoreField(t *testing.T) {
	t.Parallel()

	exact, ok := ScoreField("billing", "billing")
	if !ok || exact != QualityExact {
		t.Fatalf("exact = (%d, %v)", exact, ok)
	}
	prefix, ok := ScoreField("billing-service", "billing")
	if !ok || prefix != QualityPrefix {
		t.Fatalf("prefix = (%d, %v)", prefix, ok)
	}
	boundary, ok := ScoreField("fix/billing-bug", "billing")
	if !ok || boundary != QualityWordBoundary {
		t.Fatalf("boundary = (%d, %v)", boundary, ok)
	}
	sub, ok := ScoreField("rebilling", "billing")
	if !ok || sub != QualitySubstring {
		t.Fatalf("substring = (%d, %v)", sub, ok)
	}
	if _, ok := ScoreField("unrelated", "billing"); ok {
		t.Fatal("expected no match")
	}
}
