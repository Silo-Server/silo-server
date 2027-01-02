package catalog

import (
	"errors"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/models"
)

// errPersonChanged reports that a person a credit resolved to was changed
// before the credit was written to them, and no longer matches it.
var errPersonChanged = errors.New("person changed while a credit was being saved")

// ExternalIDsConflict reports whether a and b carry external IDs that name two
// different people. TMDB IDs decide when both sides have one, then IMDb IDs, so
// a stale secondary ID cannot split a person who is already anchored. With
// neither pair to compare, neither the TVDB ID nor the Plex GUID may differ.
func ExternalIDsConflict(a, b models.Person) bool {
	if a.TmdbID != "" && b.TmdbID != "" {
		return a.TmdbID != b.TmdbID
	}
	if a.ImdbID != "" && b.ImdbID != "" {
		return a.ImdbID != b.ImdbID
	}
	return !idsCompatible(a.TvdbID, b.TvdbID) || !idsCompatible(a.PlexGUID, b.PlexGUID)
}

// PersonIDsConflictSQL is ExternalIDsConflict as an SQL condition between the
// people row named row and four text expressions holding another person's IDs.
// A write guarded by it holds under READ COMMITTED: PostgreSQL evaluates it
// again on a row another writer changed while the write waited.
func PersonIDsConflictSQL(row, tmdbID, imdbID, tvdbID, plexGUID string) string {
	return fmt.Sprintf(`(CASE
		WHEN COALESCE(%[1]s.tmdb_id, '') <> '' AND %[2]s <> '' THEN %[1]s.tmdb_id <> %[2]s
		WHEN COALESCE(%[1]s.imdb_id, '') <> '' AND %[3]s <> '' THEN %[1]s.imdb_id <> %[3]s
		ELSE (COALESCE(%[1]s.tvdb_id, '') <> '' AND %[4]s <> '' AND %[1]s.tvdb_id <> %[4]s)
			OR (COALESCE(%[1]s.plex_guid, '') <> '' AND %[5]s <> '' AND %[1]s.plex_guid <> %[5]s)
		END)`, row, tmdbID, imdbID, tvdbID, plexGUID)
}

// CanResolvePersonByName reports whether a name lookup may resolve a onto b:
// the names match, the external IDs do not conflict, and the two either share
// an ID or both have none, so that name-only credits reuse one person per name.
// A name alone never joins people who have external IDs.
func CanResolvePersonByName(a, b models.Person) bool {
	if !personNamesMatch(a.Name, b.Name) || ExternalIDsConflict(a, b) {
		return false
	}
	if !hasExternalPersonID(a) && !hasExternalPersonID(b) {
		return true
	}
	return sharedExternalPersonID(a, b)
}

// PersonExternalIDConflictError reports that an admin edit named an external ID
// another person already holds.
type PersonExternalIDConflictError struct {
	Field      string // "tmdb_id", "imdb_id" or "tvdb_id"
	HolderID   int64
	HolderName string
}

// Error is the sentence shown to the admin. It names the holder, never the
// submitted ID.
func (e *PersonExternalIDConflictError) Error() string {
	label := map[string]string{tmdbIDColumn: "TMDB ID", imdbIDColumn: "IMDb ID", tvdbIDColumn: "TVDB ID"}[e.Field]
	return fmt.Sprintf("%s is already assigned to %s (ID %d).", label, e.HolderName, e.HolderID)
}
