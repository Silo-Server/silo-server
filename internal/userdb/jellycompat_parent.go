package userdb

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func (s *SQLiteUserStore) ApplyJellycompatParent(ctx context.Context, profileID string, edit userstore.JellycompatParentEdit) error {
	if edit.Played && len(edit.Targets) > 0 {
		return s.withPlaybackWrite(ctx, func(tx preferenceSettingsExecutor, writtenAt time.Time) error {
			if _, err := markWatchedBatchTx(ctx, tx, profileID, edit.Targets, edit.History, writtenAt, playbackOrder{}); err != nil {
				return err
			}
			return setJellycompatFavorite(ctx, tx, profileID, edit.MediaItemID, edit.IsFavorite)
		})
	}
	return s.withImmediateSettingsTransaction(ctx, func(tx preferenceSettingsExecutor) error {
		if len(edit.Targets) > 0 {
			ids := make([]string, 0, len(edit.Targets))
			for _, target := range edit.Targets {
				ids = append(ids, target.MediaItemID)
			}
			if err := clearWatchedState(ctx, tx, profileID, ids, time.Now().UTC()); err != nil {
				return err
			}
		}
		return setJellycompatFavorite(ctx, tx, profileID, edit.MediaItemID, edit.IsFavorite)
	})
}
