package tv

import "context"

// A profile is named by its account and its id (user_profiles' key). Every
// row here goes when the profile does.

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
