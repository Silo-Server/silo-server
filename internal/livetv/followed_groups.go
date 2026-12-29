package livetv

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// fieldFollowedGroups is the field a followed groups error names.
const fieldFollowedGroups = "followed_groups"

// FollowedGroupsError answers why groups cannot be a source's followed
// groups, nil when they can: at most MaxFollowedGroups, each text of at
// most MaxGroupBytes (valid UTF-8, no NUL). Every store refuses the same.
func FollowedGroupsError(groups []string) error {
	if len(groups) > MaxFollowedGroups {
		return &FieldError{Field: fieldFollowedGroups, Detail: fmt.Sprintf("at most %d groups", MaxFollowedGroups)}
	}
	for _, g := range groups {
		if len(g) > MaxGroupBytes || !utf8.ValidString(g) || strings.ContainsRune(g, 0) {
			return &FieldError{Field: fieldFollowedGroups, Detail: fmt.Sprintf("each group is text of at most %d bytes", MaxGroupBytes)}
		}
	}
	return nil
}

// NormalizeFollowedGroups is followed groups as stored: each once, in byte
// order, empty and never nil for none.
func NormalizeFollowedGroups(groups []string) []string {
	out := slices.Clone(groups)
	if out == nil {
		out = []string{}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
