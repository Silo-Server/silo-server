package dialogue

import (
	"math/rand/v2"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// targetedAlphabet holds the runes the known second-pass changes need: jamo
// (leading, vowel, trailing), a syllable, kana with voicing marks, format
// runes, apostrophes, Indic vowel signs that compose canonically, Cherokee
// letters of both cases, and plain letters.
var targetedAlphabet = []rune{
	'\u1100', '\u1112', '\u1161', '\u1175', '\u11a8', '\u11c2', '\uac00', '\u304b', '\u30ab', '\u3099', '\u309a', '\u30fc', '\u200d', '\u200c', '\u00ad', '\u2060', '\ufeff', '\u2019', '\u02bc', '\u0b47', '\u0b3e', '\u0bc6', '\u0bbe', '\u0d46', '\u0d3e', '\u13eb', '\uabbb', '\u13f2', '\u13fa', '\u13a0', '\uab70', '\u00e9',
	'\'', 'a', 'e', ' ', '.', '-',
}

func targetedString(rng *rand.Rand) string {
	var b strings.Builder
	for range 1 + rng.IntN(6) {
		b.WriteRune(targetedAlphabet[rng.IntN(len(targetedAlphabet))])
	}
	return b.String()
}

// wideString draws assigned code points from every plane, with some ASCII
// letters and apostrophes so the word rules run.
func wideString(rng *rand.Rand) string {
	n := 1 + rng.IntN(8)
	var b strings.Builder
	for utf8.RuneCountInString(b.String()) < n {
		switch rng.IntN(4) {
		case 0:
			b.WriteRune(rune('a' + rng.IntN(26)))
		case 1:
			b.WriteRune([]rune{'\'', '\u2019', '\u200d', ' '}[rng.IntN(4)])
		default:
			r := rune(rng.IntN(0x110000))
			if utf8.ValidRune(r) && unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Zs, unicode.Cf) {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// TestNormalize pins the form a cue is stored in.
func TestNormalize(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"Don't", "dont"},
		{"rock’n’roll", "rocknroll"},
		{"'tis the 'season'", "tis the season"},
		{"ÉCOLE  Café", "ecole cafe"},
		{"Straße", "strasse"},
		{"Hello, World!", "hello world"},
		{"ＡＢＣ１２３", "abc123"},
		{"ﬁnd", "find"},
		{"ｶﾞ", "ガ"},
		{"♪ ♪", ""},
		{"", ""},
	} {
		if got := Normalize(tc.in); got != tc.want {
			t.Errorf("Normalize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestNormalizeIsIdempotent pins that a normalized text normalizes to itself:
// a zero-width joiner or an apostrophe between jamo left them uncomposed until
// the second pass, and golang.org/x/text's case folding swapped Cherokee
// capitals and small letters on every pass.
func TestNormalizeIsIdempotent(t *testing.T) {
	t.Run("the known seeds", func(t *testing.T) {
		for _, tc := range []struct{ name, in, want string }{
			{"a joiner between jamo", "\u1100\u200d\u1161abc", "\uac00abc"},
			{"an apostrophe between jamo", "\u1100'\u1161abc", "\uac00abc"},
			{"a typographic apostrophe between jamo", "\u1100\u2019\u1161abc", "\uac00abc"},
			{"a joiner between kana and its voicing mark", "\u304b\u200d\u3099", "\u304c"},
			{"the composed spelling a viewer types", "\uac00abc", "\uac00abc"},
			{"a joiner before a trailing jamo", "\uac00\u200d\u11a8", "\uac01"},
			{"a Tamil vowel sign across a format rune", "\u0bc6\ufeff\u0bbe", "\u0bca"},
			{"a small Cherokee letter", "\uabbb", "\u13eb"},
			{"a Cherokee capital", "\u13eb", "\u13eb"},
			{"a small Cherokee letter and a joiner", "\uabbb\u200dj", "\u13ebj"},
			{"the second small Cherokee letter", "\u13fa", "\u13f2"},
			{"the second Cherokee capital", "\u13f2", "\u13f2"},
			{"the third small Cherokee letter", "\uab70", "\u13a0"},
			{"the third Cherokee capital", "\u13a0", "\u13a0"},
		} {
			once := Normalize(tc.in)
			if once != tc.want {
				t.Errorf("%s: Normalize(%+q) = %+q, want %+q", tc.name, tc.in, once, tc.want)
			}
			if twice := Normalize(once); twice != once {
				t.Errorf("%s: Normalize(Normalize(%+q)) = %+q, want %+q", tc.name, tc.in, twice, once)
			}
		}
	})

	for _, gen := range []struct {
		name string
		fn   func(*rand.Rand) string
	}{{"targeted", targetedString}, {"wide", wideString}} {
		t.Run(gen.name+" random inputs", func(t *testing.T) {
			rng := rand.New(rand.NewPCG(1, 2))
			bad := 0
			for range 200_000 {
				in := gen.fn(rng)
				once := Normalize(in)
				if twice := Normalize(once); twice != once {
					if bad++; bad <= 5 {
						t.Errorf("Normalize(%+q) = %+q, then %+q", in, once, twice)
					}
				}
			}
			if bad > 0 {
				t.Errorf("%d inputs changed on a second pass", bad)
			}
		})
	}
}
