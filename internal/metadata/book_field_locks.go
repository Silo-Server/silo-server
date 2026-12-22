package metadata

import (
	"slices"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// DropLockedBookFields clears from result the values ebook and manga
// enrichment would store over a field the item locks. The groups match
// MergeMetadata, except that a book's authors stay under either the cast or
// the crew lock. A locked image slot keeps the image it shows; an empty one
// still fills.
func DropLockedBookFields(result *MetadataResult, locks catalog.ItemFieldLocks) {
	locked := func(field MetadataField) bool { return slices.Contains(locks.Fields, int(field)) }

	if locked(FieldOverview) {
		result.Overview, result.Tagline = "", ""
	}
	if locked(FieldReleaseDates) {
		result.Year, result.ReleaseDate = 0, ""
	}
	if locked(FieldGenres) {
		result.Genres = nil
	}
	if locked(FieldStudios) {
		result.Studios = nil
	}
	if locked(FieldContentRating) {
		result.ContentRating = ""
	}
	if locked(FieldRuntime) {
		result.Runtime = 0
	}
	if BookAuthorsLocked(locks) {
		result.People = nil
	}

	keepsImage := func(slot MetadataField, shown string) bool {
		return shown != "" && (locked(FieldImages) || locked(slot))
	}
	if keepsImage(FieldPoster, locks.PosterPath) {
		result.PosterPath, result.PosterThumbhash = "", ""
	}
	if keepsImage(FieldBackdrop, locks.BackdropPath) {
		result.BackdropPath, result.BackdropThumbhash = "", ""
	}
	if keepsImage(FieldLogo, locks.LogoPath) {
		result.LogoPath = ""
	}
}

// BookAuthorsLocked reports whether the item keeps its author credits.
func BookAuthorsLocked(locks catalog.ItemFieldLocks) bool {
	return slices.Contains(locks.Fields, int(FieldCast)) || slices.Contains(locks.Fields, int(FieldCrew))
}
