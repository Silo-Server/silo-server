package abs

import (
	"encoding/base64"
	"net/url"
	"strings"
)

// FilterKind is the group of an ABS `filter=` query value: the part before
// the first dot for the value-carrying groups, or the whole value for the
// bare ones such as "issues".
type FilterKind string

// Value-carrying filter groups, in the order real ABS matches them
// (libraryFilters.getFilteredLibraryItems).
const (
	FilterGenres           FilterKind = "genres"
	FilterTags             FilterKind = "tags"
	FilterSeries           FilterKind = "series"
	FilterAuthors          FilterKind = "authors"
	FilterProgress         FilterKind = "progress"
	FilterNarrators        FilterKind = "narrators"
	FilterPublishers       FilterKind = "publishers"
	FilterPublishedDecades FilterKind = "publishedDecades"
	FilterMissing          FilterKind = "missing"
	FilterLanguages        FilterKind = "languages"
	FilterTracks           FilterKind = "tracks"
	FilterEbooks           FilterKind = "ebooks"
)

// Bare filter groups. ABS takes any filter outside the value-carrying groups
// as a group of its own; these are the ones its book query knows. "recent"
// is what the Recently Added shelf filters on.
const (
	FilterIssues    FilterKind = "issues"
	FilterFeedOpen  FilterKind = "feed-open"
	FilterShareOpen FilterKind = "share-open"
	FilterAbridged  FilterKind = "abridged"
	FilterExplicit  FilterKind = "explicit"
	FilterRecent    FilterKind = "recent"
)

var valueFilterGroups = []FilterKind{
	FilterGenres, FilterTags, FilterSeries, FilterAuthors, FilterProgress, FilterNarrators,
	FilterPublishers, FilterPublishedDecades, FilterMissing, FilterLanguages, FilterTracks, FilterEbooks,
}

// SentinelNoSeries is the series filter value for books without a series.
const SentinelNoSeries = "no-series"

// Filter is a parsed ABS `filter=` query value. Value is the decoded value of
// a value-carrying group and empty for a bare group.
type Filter struct {
	Kind  FilterKind
	Value string
}

// ParseFilter reads an ABS `filter=` value as real ABS does: a value-carrying
// group is followed by a value that is URL-decoded and then base64-decoded
// (libraryFilters.decode). The query string was already URL-decoded once, but
// clients such as the official Android app encode the value's padding again,
// so "%3D" arrives here and must still become "=". Any other filter is a group
// of its own with no value.
//
// Older or hand-written clients send progress states and no-series in the
// clear; those known plain values are taken as is.
func ParseFilter(raw string) Filter {
	if raw == "" {
		return Filter{}
	}
	for _, group := range valueFilterGroups {
		rest, ok := strings.CutPrefix(raw, string(group)+".")
		if !ok {
			continue
		}
		if rest == SentinelNoSeries || (group == FilterProgress && isProgressValue(rest)) {
			return Filter{Kind: group, Value: rest}
		}
		return Filter{Kind: group, Value: decodeFilterValue(rest)}
	}
	return Filter{Kind: FilterKind(raw)}
}

// decodeFilterValue mirrors Node's Buffer.from(decodeURIComponent(v),
// 'base64'): characters outside the base64 alphabets are skipped, both the
// standard and URL-safe alphabets decode, and decoding stops at padding. A
// value that fails to URL-decode decodes to nothing.
func decodeFilterValue(v string) string {
	unescaped, err := url.PathUnescape(v)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, r := range unescaped {
		switch {
		case r == '=':
			return decodeBase64Prefix(b.String())
		case r == '-':
			b.WriteByte('+')
		case r == '_':
			b.WriteByte('/')
		case r == '+', r == '/', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	return decodeBase64Prefix(b.String())
}

func decodeBase64Prefix(s string) string {
	if len(s)%4 == 1 {
		// A lone trailing character carries no whole byte; Node drops it.
		s = s[:len(s)-1]
	}
	out, err := base64.RawStdEncoding.DecodeString(s)
	if err != nil {
		return ""
	}
	return string(out)
}

func isProgressValue(v string) bool {
	switch v {
	case ProgressInProgress, ProgressAudioInProgress, ProgressFinished, ProgressNotStarted, ProgressNotFinished,
		ProgressEbookInProgress, ProgressEbookFinished:
		return true
	}
	return false
}

// ItemsQuery carries the ABS /libraries/{id}/items options the store applies
// in SQL: the parsed filter and the requested sort. UserID and ProfileID name
// the viewer whose listening progress the progress filter and the progress
// sorts read; a progress filter matches only that profile's rows.
// SkipHiddenProgress leaves out progress the viewer hid from Continue
// Listening, as ABS does for the home shelf.
type ItemsQuery struct {
	Filter             Filter
	Sort               string
	Desc               bool
	UserID             string
	ProfileID          string
	SkipHiddenProgress bool
}

// Progress filter values real ABS clients send (libraryItemsBookFilters.js).
// audio-in-progress is in-progress restricted to books with audio, which every
// Silo audiobook is. The ebook-* values match books without audio files, so
// they match nothing here.
const (
	ProgressInProgress      = "in-progress"
	ProgressAudioInProgress = "audio-in-progress"
	ProgressFinished        = "finished"
	ProgressNotStarted      = "not-started"
	ProgressNotFinished     = "not-finished"
	ProgressEbookInProgress = "ebook-in-progress"
	ProgressEbookFinished   = "ebook-finished"
)

// Sort keys of the ABS library items list (libraryItemsBookFilters.getOrder).
const (
	SortAddedAt           = "addedAt"
	SortSize              = "size"
	SortBirthtime         = "birthtimeMs"
	SortMtime             = "mtimeMs"
	SortDuration          = "media.duration"
	SortPublishedYear     = "media.metadata.publishedYear"
	SortAuthorNameLF      = "media.metadata.authorNameLF"
	SortAuthorName        = "media.metadata.authorName"
	SortTitle             = "media.metadata.title"
	SortSequence          = "sequence"
	SortProgress          = "progress"
	SortProgressCreatedAt = "progress.createdAt"
	SortProgressFinished  = "progress.finishedAt"
	SortRandom            = "random"
)
