package access

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// Custom tag bounds. A title or a profile holds at most MaxCustomTags tags of
// at most MaxCustomTagLength characters each.
const (
	MaxCustomTags      = 50
	MaxCustomTagLength = 64
)

// NormalizeTags returns custom tags in the one form they are stored and
// compared in: each trimmed, with every run of whitespace inside it collapsed
// to one space, and in lowercase, so "Gore", "gore" and " GORE " are one tag.
// Empty tags and repeats are dropped and the order is kept. Never nil.
//
// Case folds here, in Go, and nowhere else: the catalog compares stored tags
// exactly, so neither the database's locale nor the client's matters.
func NormalizeTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		tag = strings.ToLower(strings.Join(strings.Fields(tag), " "))
		if tag != "" && !slices.Contains(out, tag) {
			out = append(out, tag)
		}
	}
	return out
}

// TagsWithinBounds reports whether tags, as NormalizeTags returns them, are
// at most MaxCustomTags tags of at most MaxCustomTagLength characters each.
func TagsWithinBounds(tags []string) bool {
	if len(tags) > MaxCustomTags {
		return false
	}
	for _, tag := range tags {
		if utf8.RuneCountInString(tag) > MaxCustomTagLength {
			return false
		}
	}
	return true
}
