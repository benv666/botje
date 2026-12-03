package format

// Hand-written tests for deliberate divergences from the Perl code and
// for behavior the goldens cannot cover (see doc.go in this package).

import (
	"math"
	"slices"
	"strings"
	"testing"
)

// The Perl wrapText corrupts UTF-8 when a multibyte word is joined with
// a following word ('use bytes' concat, live bug). Fixed in Go: same
// split points, intact bytes.
func TestWrapTextMultibyteJoinFixed(t *testing.T) {
	got := WrapText("mixed 🍺 beer éééé words here", 10)
	want := []string{"mixed", "🍺 beer", "éééé", "words", "here"}
	if !slices.Equal(got, want) {
		t.Errorf("WrapText = %q, want %q", got, want)
	}
}

// {i}/{u}/{I} are debug-log tags; the Perl subColorTags would replace
// them with literal words like "ignore" (latent bug, no module hits it).
// Go strips them.
func TestIgnoreTagsStripped(t *testing.T) {
	for _, f := range []func(string) string{ToANSI, ToIRC} {
		if got := f("{i}a{u}b{I}c"); got != "abc" {
			t.Errorf("ignore tags: got %q, want abc", got)
		}
	}
}

// {n} (deterministic per-word color) is only used on the console log
// path in Perl; no IRC module output uses it. Go strips the tag and
// keeps the word.
func TestColoredNameTagStripped(t *testing.T) {
	if got := ToIRC("{n}BenV said hi"); got != "BenV said hi" {
		t.Errorf("ToIRC({n}...) = %q, want tag stripped", got)
	}
}

func TestTruncateIRC(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"short unchanged", "hello", 510, "hello"},
		{"exact fit", strings.Repeat("a", 10), 10, strings.Repeat("a", 10)},
		{"ascii cut", strings.Repeat("a", 20), 10, strings.Repeat("a", 10)},
		{"no mid-rune cut", "aaaaaaaaa🍺", 12, "aaaaaaaaa"},
		{"rune exact fit", "aaaaaaaa🍺", 12, "aaaaaaaa🍺"},
		{"no mid-cluster cut", "aaaaaaaaéx", 10, "aaaaaaaa"},
		{"cluster fits whole", "aaaaaaaaé", 11, "aaaaaaaaé"},
		{"empty", "", 510, ""},
	} {
		if got := TruncateIRC(tc.in, tc.max); got != tc.want {
			t.Errorf("%s: TruncateIRC(%q, %d) = %q, want %q", tc.name, tc.in, tc.max, got, tc.want)
		}
	}
}

func TestWrapTextEmpty(t *testing.T) {
	if got := WrapText("", 448); len(got) != 0 {
		t.Errorf("WrapText(\"\") = %q, want empty", got)
	}
}

func TestStrip(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain text", "plain text"},
		{"{y}BTC{/} up {g}5%{/}", "BTC up 5%"},
		{"unknown {q} tag", "unknown  tag"},
		{"mirc \x0304red\x03 and \x0303,01green\x0f done", "mirc red and green done"},
		{"bold\x02 rev\x16 ital\x1d under\x1f", "bold rev ital under"},
		{"ansi \x1b[31mred\x1b[0m", "ansi red"},
		{"{B}both{/} \x0312worlds\x0f", "both worlds"},
	}
	for _, c := range cases {
		if got := Strip(c.in); got != c.want {
			t.Errorf("Strip(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSparklineColored(t *testing.T) {
	tags := []string{"{g}", "{g}", "{R}", "{/}"}
	got := SparklineColored([]float64{1, 2, 8, 3}, 1, func(i int) string { return tags[i] })
	// tags only where they change; same bars as the plain Sparkline
	want := "{g}▁▁{R}█{/}▂"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	plain := Strip(Sparkline([]float64{1, 2, 8, 3}, 1)[0])
	if Strip(got[0]) != plain {
		t.Fatalf("bars differ from Sparkline: %q vs %q", Strip(got[0]), plain)
	}
}

func TestSparklineUnknown(t *testing.T) {
	nan := math.NaN()
	tags := []string{"{k}", "{g}", "{k}", "{R}"}
	got := SparklineColored([]float64{nan, 1, nan, 8}, 2, func(i int) string { return tags[i] })
	// ? sits above a thin bar; unknowns stay out of the scale: 1 and 8
	// span the full height
	want := []string{"{k}?{g} {k}?{R}█", "{k}▁{g}▁{k}▁{R}█"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestSparklineUnknownOneRow(t *testing.T) {
	got := SparklineColored([]float64{math.NaN(), 1}, 1, func(int) string { return "{/}" })
	if !strings.HasPrefix(got[0], "{/}?") || strings.Count(got[0], "?") != 1 {
		t.Fatalf("got %q", got)
	}
}

func TestDarkGreyTag(t *testing.T) {
	if got := ToIRC("{k}?{/}"); got != "\x0314?\x0f" {
		t.Fatalf("ToIRC = %q", got)
	}
	if got := ToANSI("{k}?{/}"); got != "\x1b[90m?\x1b[0m" {
		t.Fatalf("ToANSI = %q", got)
	}
}
