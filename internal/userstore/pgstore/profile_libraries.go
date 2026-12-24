package pgstore

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

type profileLibraryExecutor interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// attachAllowedLibraries fills AllowedLibraryIDs for every profile with a
// single batched query, avoiding the N+1 round trip a per-profile lookup
// would create.
func (s *PostgresUserStore) attachAllowedLibraries(ctx context.Context, profiles []userstore.Profile) error {
	if len(profiles) == 0 {
		return nil
	}
	ids := make([]string, len(profiles))
	for i := range profiles {
		ids[i] = profiles[i].ID
	}
	rows, err := s.pool.Query(ctx,
		`SELECT profile_id, library_id
		FROM user_profile_allowed_libraries
		WHERE user_id = $1 AND profile_id = ANY($2)
		ORDER BY library_id ASC`,
		s.userID,
		ids,
	)
	if err != nil {
		return fmt.Errorf("listing allowed libraries for user %d: %w", s.userID, err)
	}
	defer rows.Close()

	var allowedLibraries []userstore.ProfileAllowedLibrary
	for rows.Next() {
		var allowedLibrary userstore.ProfileAllowedLibrary
		if err := rows.Scan(&allowedLibrary.ProfileID, &allowedLibrary.LibraryID); err != nil {
			return fmt.Errorf("scanning allowed library for user %d: %w", s.userID, err)
		}
		allowedLibraries = append(allowedLibraries, allowedLibrary)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating allowed libraries for user %d: %w", s.userID, err)
	}
	userstore.AttachAllowedLibraries(profiles, allowedLibraries)
	return nil
}

// replaceProfileAllowedLibraries writes only the libraries that change. A
// library delete locks its media_folders row and then removes the rows here
// that name it. Rewriting a row the list keeps would hold that row while its
// foreign key waits for the library, so the two would deadlock. Additions come
// first so the save holds no removed row while it waits for another library.
//
// Callers hold the account's preference-settings lock or create the profile, so
// the rows compared here are the ones changed.
func replaceProfileAllowedLibraries(ctx context.Context, q profileLibraryExecutor, userID int, profileID string, libraryIDs []int) error {
	if libraryIDs == nil {
		// pgx binds nil as NULL, and "<> ALL (NULL)" would remove nothing.
		libraryIDs = []int{}
	}
	if _, err := q.Exec(ctx, `
		INSERT INTO user_profile_allowed_libraries (user_id, profile_id, library_id)
		SELECT $1, $2, wanted.id
		FROM unnest($3::int[]) AS wanted(id)
		WHERE NOT EXISTS (
			SELECT 1 FROM user_profile_allowed_libraries kept
			WHERE kept.user_id = $1 AND kept.profile_id = $2 AND kept.library_id = wanted.id
		)
		ORDER BY wanted.id`,
		userID,
		profileID,
		libraryIDs,
	); err != nil {
		return fmt.Errorf("adding allowed libraries for profile %s: %w", profileID, err)
	}
	if _, err := q.Exec(ctx, `
		DELETE FROM user_profile_allowed_libraries
		WHERE user_id = $1 AND profile_id = $2 AND library_id <> ALL ($3::int[])`,
		userID,
		profileID,
		libraryIDs,
	); err != nil {
		return fmt.Errorf("removing allowed libraries for profile %s: %w", profileID, err)
	}
	return nil
}
