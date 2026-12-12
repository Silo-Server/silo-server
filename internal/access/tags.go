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

// NormalizeTag is a custom tag as stored: trimmed, with each run of
// whitespace inside it collapsed to one space. "" means no tag.
func NormalizeTag(tag string) string {
	return strings.Join(strings.Fields(tag), " ")
}

// TagKey is the form tags are compared in: the normalized tag in lowercase,
// so "Gore", "gore" and " GORE " are one tag.
func TagKey(tag string) string {
	return strings.ToLower(NormalizeTag(tag))
}

// NormalizeTags normalizes each tag, drops empty ones, and keeps the first
// spelling of tags that share a TagKey, in the order given. It returns a
// non-nil slice, and reports false when a tag is longer than
// MaxCustomTagLength or more than MaxCustomTags remain.
func NormalizeTags(tags []string) ([]string, bool) {
	out := firstSpellings(tags)
	if len(out) > MaxCustomTags {
		return nil, false
	}
	for _, tag := range out {
		if utf8.RuneCountInString(tag) > MaxCustomTagLength {
			return nil, false
		}
	}
	return out, true
}

// DistinctTags returns the normalized tags, the first spelling of each
// TagKey, ordered by TagKey; nil when none remain. Catalog SQL matches them
// with lower() on both sides, so Go's and the database's case folding never
// have to agree.
func DistinctTags(tags []string) []string {
	out := firstSpellings(tags)
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	return out
}

// firstSpellings normalizes tags, drops empty ones and keeps the first
// spelling of each TagKey, in the order given; never nil.
func firstSpellings(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		tag = NormalizeTag(tag)
		key := strings.ToLower(tag)
		if _, dup := seen[key]; tag == "" || dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, tag)
	}
	return out
}

// TagKeys returns the TagKeys of tags, sorted and distinct, without empty
// ones; nil when none remain.
func TagKeys(tags []string) []string {
	var keys []string
	for _, tag := range tags {
		if key := TagKey(tag); key != "" {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}
