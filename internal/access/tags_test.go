package access

import (
	"slices"
	"testing"
)

// The catalog compares stored tags exactly, so every spelling of a tag a
// client may send, lowercased by the client or not, must normalize alike.
func TestNormalizeTagsFoldsEveryClientSpelling(t *testing.T) {
	for _, spellings := range [][]string{
		{" Late \t NIGHT ", "late night"},
		{"ΟΔΟΣ", "οδος", "οδοσ"},       // final sigma, as JavaScript and Swift lowercase it
		{"İSTANBUL", "i\u0307stanbul"}, // dotted capital I, as JavaScript and Swift lowercase it
		{"Caf\u00e9", "cafe\u0301"},    // composed and decomposed accent
	} {
		want := NormalizeTags(spellings[:1])
		for _, spelling := range spellings[1:] {
			if got := NormalizeTags([]string{spelling}); !slices.Equal(got, want) {
				t.Errorf("NormalizeTags(%q) = %q, want %q like %q", spelling, got, want, spellings[0])
			}
		}
	}
	if got := NormalizeTags([]string{"Gore", " ", "gore", "Comfort"}); !slices.Equal(got, []string{"gore", "comfort"}) {
		t.Errorf("NormalizeTags dropped or kept the wrong entries: %q", got)
	}
}
