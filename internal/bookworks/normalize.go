package bookworks

import (
	"regexp"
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

// differentParts reports whether two normalized titles differ only in their
// numbers: "Part 1" and "Part 2" of one recording carry the same series
// position but are not two editions of the book.
func differentParts(a, b string) bool {
	aWords, aNumbers := splitNumbers(a)
	bWords, bNumbers := splitNumbers(b)
	return slices.Equal(aWords, bWords) && !slices.Equal(aNumbers, bNumbers)
}

func splitNumbers(title string) (words, numbers []string) {
	for _, word := range strings.Fields(title) {
		if strings.Trim(word, "0123456789") == "" {
			numbers = append(numbers, word)
		} else {
			words = append(words, word)
		}
	}
	return words, numbers
}

// boxSetPattern matches the title of several books sold as one, which often
// carries the series position of its first.
var boxSetPattern = regexp.MustCompile(`\b(box(ed)? ?set|omnibus|trilogy|collection|complete series|books [0-9]+ (to )?[0-9]+)\b`)

func isBoxSet(normalizedTitle string) bool { return boxSetPattern.MatchString(normalizedTitle) }
