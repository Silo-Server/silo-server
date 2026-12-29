package bookworks

import (
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

var nameSuffixes = []string{"jr", "sr", "ii", "iii", "iv", "md", "phd"}

// personKey reduces an author's name to its letters, so that "J.R.R.
// Tolkien", "J. R. R. Tolkien" and "Tolkien, J.R.R." are one person. It is
// empty for a name without letters or digits.
func personKey(name string) string {
	letters := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return unicode.ToLower(r)
			}
			return -1
		}, norm.NFD.String(s))
	}
	if last, first, ok := strings.Cut(name, ","); ok && !slices.Contains(nameSuffixes, letters(first)) {
		return letters(first) + letters(last)
	}
	return letters(name)
}
