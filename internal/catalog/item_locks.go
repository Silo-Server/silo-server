package catalog

import (
	"fmt"
	"strings"
)

// itemLockableAssignments writes an item's lockable fields in its conflict
// update. A refresh selects artwork and settles the item's identity between
// reading the item and writing it, so the locks are read from the row inside
// the write: an edit saved and locked in between must still win. A writer that
// replaces locked fields, as Reset to Provider does, clears the row's locks
// earlier in the same transaction. Artwork locks per slot
// (itemArtworkAssignments).
//
// The groups match metadata.MergeMetadata. original_language is not among
// them: FieldLanguage holds it for audiobook scans only, which read that lock
// under the row lock.
var itemLockableAssignments = func() string {
	const (
		releaseYear         = "year"
		digitalReleaseDate  = "digital_release_date"
		physicalReleaseDate = "physical_release_date"
	)
	assignments := []string{
		// Like metadata.canonicalMetadataLanguage: with both texts locked the
		// write changes neither, so a new language would mislabel them.
		fmt.Sprintf(`default_metadata_language = CASE
				WHEN %s AND %s AND COALESCE(media_items.default_metadata_language, '') <> ''
				THEN media_items.default_metadata_language
				ELSE COALESCE(NULLIF(EXCLUDED.default_metadata_language, ''), media_items.default_metadata_language) END`,
			itemFieldLockedSQL(fieldNameLocked), itemFieldLockedSQL(fieldOverviewLocked)),
		// Audiobook runtime is maintained from active files. Preserve the
		// current value even when a metadata request read an older one.
		fmt.Sprintf(`runtime = CASE WHEN media_items.type = 'audiobook' OR %s
				THEN media_items.runtime ELSE EXCLUDED.runtime END`, itemFieldLockedSQL(fieldRuntimeLocked)),
		// The age derives from the rating, so a locked rating keeps its own age.
		// When the write carries that same rating, its age is the current
		// derivation of it.
		fmt.Sprintf(`content_rating_age = CASE
				WHEN %s AND media_items.content_rating IS DISTINCT FROM EXCLUDED.content_rating
				THEN media_items.content_rating_age ELSE EXCLUDED.content_rating_age END`,
			itemFieldLockedSQL(fieldContentRatingLocked)),
		// A refresh infers a missing zone for an air time, a locked one too, so
		// an empty zone still fills while the air time is the one it read.
		fmt.Sprintf(`air_timezone = CASE
				WHEN %s AND (COALESCE(media_items.air_timezone, '') <> '' OR media_items.air_time IS DISTINCT FROM EXCLUDED.air_time)
				THEN media_items.air_timezone ELSE EXCLUDED.air_timezone END`,
			itemFieldLockedSQL(fieldAirScheduleLocked)),
	}
	for _, group := range []struct {
		field   int
		columns []string
	}{
		{fieldNameLocked, []string{childColumnTitle, childColumnSortTitle, childColumnOriginalTitle}},
		{fieldOverviewLocked, []string{childColumnOverview, childColumnOverviewLanguage, childColumnTagline, columnTaglineLanguage}},
		{fieldGenresLocked, []string{columnGenres}},
		{fieldStudiosLocked, []string{columnStudios, columnNetworks}},
		{fieldRatingLocked, []string{columnRatingIMDB, columnRatingTMDB, columnRatingRTCritic, columnRatingRTAudience}},
		{fieldTagsLocked, []string{columnCountries, columnKeywords}},
		{fieldContentRatingLocked, []string{columnContentRating}},
		{fieldAirScheduleLocked, []string{columnAirTime}},
		{fieldReleaseDatesLocked, []string{
			releaseYear, columnReleaseDate, digitalReleaseDate, physicalReleaseDate, columnFirstAirDate, columnLastAirDate,
		}},
	} {
		for _, column := range group.columns {
			assignments = append(assignments, column+" = "+
				lockedExpression(artworkItemsTable, childLockedColumn{column: column, field: group.field}))
		}
	}
	return strings.Join(assignments, ",\n\t\t\t")
}()

// itemFieldLockedSQL holds when the stored item locks field.
func itemFieldLockedSQL(field int) string {
	return fmt.Sprintf("%d = ANY(media_items.locked_fields)", field)
}
