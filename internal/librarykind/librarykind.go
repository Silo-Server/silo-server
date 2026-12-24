// Package librarykind is the single home of media_folders.type
// classification. The type column is free text ("movies", "TV", " Audiobooks "
// ...), so every consumer must apply the same normalization and vocabulary;
// scanner, libraryingest, and metadata previously kept private copies of these
// predicates that drifted apart.
//
// Predicates are strict: IsMovie does not include mixed libraries. Call sites
// that treat mixed libraries as movie-bearing must say so explicitly
// (IsMovie(t) || IsMixed(t)).
package librarykind

import (
	"slices"
	"strings"
)

// TypeBooks is the stored type of a books library. Writers store it exactly,
// so SQL may compare media_folders.type with it directly.
const TypeBooks = "books"

// TypeRenamedBooks replaces the type of a library that an older server let an
// admin call books. The name meant nothing there and the library was scanned
// for videos. This one means nothing here, so it is scanned as before.
const TypeRenamedBooks = "books-video"

// The formats a books library can hold (media_folders.book_formats). Each is
// also the media_items.type of its editions.
const (
	FormatAudiobook = "audiobook"
	FormatEbook     = "ebook"
)

// AllFormats returns both book formats, the default for a new library.
func AllFormats() []string {
	return []string{FormatAudiobook, FormatEbook}
}

// Kinds reports every classification of one media_folders.type value.
// Movie/TV/Mixed feed the video scan pipeline; Books/Podcast/Manga have
// dedicated scan pipelines and are never part of a mixed library. Which
// editions a books library holds is a setting of the library, not of its type:
// see HasAudiobooks and HasEbooks.
type Kinds struct {
	Movie   bool
	TV      bool
	Mixed   bool
	Books   bool
	Podcast bool
	Manga   bool
}

// Of resolves every predicate for one library type in a single call.
func Of(libraryType string) Kinds {
	return Kinds{
		Movie:   IsMovie(libraryType),
		TV:      IsTV(libraryType),
		Mixed:   IsMixed(libraryType),
		Books:   IsBooks(libraryType),
		Podcast: IsPodcast(libraryType),
		Manga:   IsManga(libraryType),
	}
}

func normalize(libraryType string) string {
	return strings.ToLower(strings.TrimSpace(libraryType))
}

// IsMovie reports whether the library type is a dedicated movie library.
func IsMovie(libraryType string) bool {
	switch normalize(libraryType) {
	case "movie", "movies":
		return true
	default:
		return false
	}
}

// IsTV reports whether the library type is a dedicated TV/series library.
func IsTV(libraryType string) bool {
	switch normalize(libraryType) {
	case "series", "tv", "show", "tvshows":
		return true
	default:
		return false
	}
}

// IsMixed reports whether the library type mixes movies and TV.
func IsMixed(libraryType string) bool {
	return normalize(libraryType) == "mixed"
}

// IsBooks reports whether the library type is a books library.
func IsBooks(libraryType string) bool {
	return normalize(libraryType) == TypeBooks
}

// HasAudiobooks reports whether a library of this type and formats holds
// audiobooks.
func HasAudiobooks(libraryType string, bookFormats []string) bool {
	return IsBooks(libraryType) && slices.Contains(bookFormats, FormatAudiobook)
}

// HasEbooks reports whether a library of this type and formats holds ebooks.
// Manga libraries store their chapters as ebook files but are not included.
func HasEbooks(libraryType string, bookFormats []string) bool {
	return IsBooks(libraryType) && slices.Contains(bookFormats, FormatEbook)
}

// RetiredBookFormat returns the format of a library whose type is one of the
// spellings the books type replaced (audiobook, audiobooks, ebook, ebooks). ok
// is false for every other type. The server stores none of them any more; they
// still arrive in requests and in exports and backups an older server wrote.
func RetiredBookFormat(libraryType string) (format string, ok bool) {
	switch normalize(libraryType) {
	case "audiobook", "audiobooks":
		return FormatAudiobook, true
	case "ebook", "ebooks":
		return FormatEbook, true
	default:
		return "", false
	}
}

// Imported is Current for a library an export or a backup describes. This
// server always names the formats of a books library, so a record without them
// comes from an older server and gets the name the migration gives a library
// called books that is in use.
func Imported(libraryType string, bookFormats []string) (string, []string) {
	if IsBooks(libraryType) && len(bookFormats) == 0 {
		return TypeRenamedBooks, nil
	}
	return Current(libraryType, bookFormats)
}

// Current returns the type and formats to store for a library, converting the
// retired spellings as the migration did. A books library without formats
// holds both, and formats mean nothing on any other type.
func Current(libraryType string, bookFormats []string) (string, []string) {
	if format, ok := RetiredBookFormat(libraryType); ok {
		return TypeBooks, []string{format}
	}
	if !IsBooks(libraryType) {
		return libraryType, nil
	}
	if formats, ok := NormalizeFormats(bookFormats); ok {
		return TypeBooks, formats
	}
	return TypeBooks, AllFormats()
}

// NormalizeFormats returns the formats in their stored order without repeats.
// ok is false when there is none, or when one is not a book format.
func NormalizeFormats(formats []string) (normalized []string, ok bool) {
	for _, format := range formats {
		if format != FormatAudiobook && format != FormatEbook {
			return nil, false
		}
	}
	for _, format := range AllFormats() {
		if slices.Contains(formats, format) {
			normalized = append(normalized, format)
		}
	}
	return normalized, len(normalized) > 0
}

// IsPodcast reports whether the library type is a podcast library.
func IsPodcast(libraryType string) bool {
	switch normalize(libraryType) {
	case "podcast", "podcasts":
		return true
	default:
		return false
	}
}

// IsManga reports whether the library type is a manga library.
func IsManga(libraryType string) bool {
	return normalize(libraryType) == "manga"
}
