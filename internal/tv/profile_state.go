package tv

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// A profile is named by its account and its id (user_profiles' key). Every
// row here goes when the profile does.

// CollectionGrant is an administrator's decision to let a profile see a
// collection's channels: the profile's own allowance of the collection
// (tv_access_allowances). A child profile sees no channel without one.
type CollectionGrant struct {
	CollectionID string
	// GrantedByUserID is the granting account; nil once that account is gone.
	GrantedByUserID *int
	GrantedAt       time.Time
}

func scanCollectionGrant(row pgx.CollectableRow) (CollectionGrant, error) {
	var g CollectionGrant
	err := row.Scan(&g.CollectionID, &g.GrantedByUserID, &g.GrantedAt)
	return g, err
}

// AddFavorite marks a channel as the profile's favorite. Marking it again
// changes nothing. A profile or channel that does not exist answers
// ErrInvalidInput.
func (r *Repository) AddFavorite(ctx context.Context, userID int, profileID, channelID string) error {
	return exec(ctx, r.db, `
		INSERT INTO tv_profile_favorites (user_id, profile_id, channel_id) VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING`, userID, profileID, channelID)
}

// RemoveFavorite clears the mark; a channel that was not a favorite is no
// error.
func (r *Repository) RemoveFavorite(ctx context.Context, userID int, profileID, channelID string) error {
	return exec(ctx, r.db, `
		DELETE FROM tv_profile_favorites WHERE user_id = $1 AND profile_id = $2 AND channel_id = $3`,
		userID, profileID, channelID)
}

// HideCollection hides a collection from the profile's own guide. Hiding it
// again changes nothing. A profile or collection that does not exist answers
// ErrInvalidInput.
func (r *Repository) HideCollection(ctx context.Context, userID int, profileID, collectionID string) error {
	return exec(ctx, r.db, `
		INSERT INTO tv_profile_hidden_collections (user_id, profile_id, collection_id) VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING`, userID, profileID, collectionID)
}

// ShowCollection undoes HideCollection; a collection that was not hidden is
// no error.
func (r *Repository) ShowCollection(ctx context.Context, userID int, profileID, collectionID string) error {
	return exec(ctx, r.db, `
		DELETE FROM tv_profile_hidden_collections WHERE user_id = $1 AND profile_id = $2 AND collection_id = $3`,
		userID, profileID, collectionID)
}

const collectionGrantColumns = `collection_id, granted_by_user_id, granted_at`

// grantsTable is the grants as a table: the profiles' own collection
// allowances. Read it with an alias.
const grantsTable = `(SELECT user_id, profile_id, collection_id, granted_by_user_id, granted_at FROM tv_access_allowances
	WHERE profile_id IS NOT NULL AND target = 'collection')`

// ListCollectionGrants returns the collections granted to the profile.
func (r *Repository) ListCollectionGrants(ctx context.Context, userID int, profileID string) ([]CollectionGrant, error) {
	return queryAll(ctx, r.db, scanCollectionGrant, `
		SELECT `+collectionGrantColumns+` FROM `+grantsTable+` g
		WHERE user_id = $1 AND profile_id = $2
		ORDER BY collection_id`, userID, profileID)
}

// GrantedChannelIDs returns the channels of every collection granted to the
// profile, each once, whatever their state: the caller filters disabled
// channels and applies the access rules.
func (r *Repository) GrantedChannelIDs(ctx context.Context, userID int, profileID string) ([]string, error) {
	return queryAll(ctx, r.db, pgx.RowTo[string], `
		SELECT DISTINCT cc.channel_id
		FROM `+grantsTable+` g
		JOIN tv_collection_members cc ON cc.collection_id = g.collection_id
		WHERE g.user_id = $1 AND g.profile_id = $2
		ORDER BY cc.channel_id`, userID, profileID)
}
