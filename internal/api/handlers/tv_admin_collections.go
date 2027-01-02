package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// tvFieldCollectionIDs is the member of a grants write that lists the
// collections.
const tvFieldCollectionIDs = "collection_ids"

// ListAdminTVCollections returns up to limit collections after the key, in
// lineup order, and whether more follow. A summary leaves out member lists.
func (h *TVAdminHandler) ListAdminTVCollections(ctx context.Context, after *tv.CollectionPageKey, limit int, summary bool) ([]tv.AdminCollection, bool, error) {
	collections, err := h.repo.ListAdminCollectionsPage(ctx, after, limit+1, summary)
	if err != nil {
		return nil, false, err
	}
	more := len(collections) > limit
	if more {
		collections = collections[:limit]
	}
	return collections, more, nil
}

// AdminTVCollectionOrder lists collection IDs in guide order.
func (h *TVAdminHandler) AdminTVCollectionOrder(ctx context.Context) ([]string, error) {
	return h.repo.CollectionOrder(ctx)
}

// ReplaceAdminTVCollectionOrder records the move once, without loading channel lists.
func (h *TVAdminHandler) ReplaceAdminTVCollectionOrder(ctx context.Context, expected, ids []string) error {
	var changed []string
	err := h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		var err error
		changed, err = repo.ReplaceCollectionOrder(ctx, expected, ids)
		if err != nil || len(changed) == 0 {
			return nil, err
		}
		return tvAuditEntries(auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVCollectionUpdated,
			auditmutation.TargetTVCollection, "order", http.StatusOK,
			auditmutation.Changes(map[string]any{tvFieldCollectionIDs: expected}, map[string]any{tvFieldCollectionIDs: ids})))
	})
	if err == nil && len(changed) > 0 {
		h.events.CollectionsChanged(ctx, changed...)
	}
	return err
}

// GetAdminTVCollection reads one collection with its channels.
func (h *TVAdminHandler) GetAdminTVCollection(ctx context.Context, id string) (tv.AdminCollection, error) {
	return h.repo.GetAdminCollection(ctx, id)
}

// CreateAdminTVCollection creates a collection: an empty one, or one that
// keeps live sources' groups in sync (in.Groups).
func (h *TVAdminHandler) CreateAdminTVCollection(ctx context.Context, in tv.Collection) (tv.AdminCollection, error) {
	return h.createCollection(ctx, in, func(repo *tv.Repository) (tv.Collection, error) {
		return repo.CreateCollectionWithinLimit(ctx, in)
	})
}

// CreateAdminTVCollectionFromGroup creates an ordinary collection of the
// switched-on channels a live source's group holds now: a one-off copy.
func (h *TVAdminHandler) CreateAdminTVCollectionFromGroup(ctx context.Context, in tv.Collection, sourceID, group string) (tv.AdminCollection, error) {
	return h.createCollection(ctx, in, func(repo *tv.Repository) (tv.Collection, error) {
		return repo.CreateCollectionFromGroupWithinLimit(ctx, in, sourceID, group)
	})
}

// createCollection creates a collection with create, records it, and answers
// it as it is read, its channels included.
func (h *TVAdminHandler) createCollection(ctx context.Context, in tv.Collection, create func(repo *tv.Repository) (tv.Collection, error)) (tv.AdminCollection, error) {
	if err := tv.ValidateCollection(in); err != nil {
		return tv.AdminCollection{}, err
	}
	var created tv.AdminCollection
	err := h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		collection, err := create(repo)
		if err != nil {
			return nil, err
		}
		if created, err = repo.GetAdminCollection(ctx, collection.ID); err != nil {
			return nil, err
		}
		return recordTVCollection(ctx, tx, nil, &created)
	})
	if err != nil {
		return tv.AdminCollection{}, err
	}
	slog.InfoContext(ctx, "TV collection created", "component", "tv", "tv_collection_id", created.ID)
	h.events.CollectionsChanged(ctx, created.ID)
	return created, nil
}

// UnfollowAdminTVCollection makes a collection that follows a source group
// an ordinary one, if it still has revision: it keeps the channels it holds
// now, and the source's later changes no longer touch it.
func (h *TVAdminHandler) UnfollowAdminTVCollection(ctx context.Context, id string, revision int64) (tv.AdminCollection, error) {
	return h.changeCollection(ctx, id, func(repo *tv.Repository) error {
		_, err := repo.UnfollowCollection(ctx, id, revision)
		return err
	})
}

// UpdateAdminTVCollection writes in's name, sort order, channel order and
// default visibility if the collection still has in.Revision.
func (h *TVAdminHandler) UpdateAdminTVCollection(ctx context.Context, in tv.Collection) (tv.AdminCollection, error) {
	if err := tv.ValidateCollection(in); err != nil {
		return tv.AdminCollection{}, err
	}
	return h.changeCollection(ctx, in.ID, func(repo *tv.Repository) error {
		_, err := repo.UpdateCollection(ctx, in)
		return err
	})
}

// ReplaceAdminTVCollectionContents makes contents everything the collection
// holds, if it still has revision.
func (h *TVAdminHandler) ReplaceAdminTVCollectionContents(ctx context.Context, id string, revision int64, contents tv.CollectionContents) (tv.AdminCollection, error) {
	return h.changeCollection(ctx, id, func(repo *tv.Repository) error {
		_, err := repo.ReplaceCollectionContents(ctx, id, revision, contents)
		return err
	})
}

// ReplaceAdminTVCollectionChannels makes channelIDs, in that order, the
// collection's own channel list if the collection still has revision. The
// list is replaced, never reordered in place.
func (h *TVAdminHandler) ReplaceAdminTVCollectionChannels(ctx context.Context, id string, revision int64, channelIDs []string) (tv.AdminCollection, error) {
	if len(channelIDs) > tv.MaxCollectionChannels {
		return tv.AdminCollection{}, &tv.FieldError{Field: "channel_ids", Detail: fmt.Sprintf("must have at most %d entries", tv.MaxCollectionChannels)}
	}
	return h.changeCollection(ctx, id, func(repo *tv.Repository) error {
		_, err := repo.ReplaceCollectionChannels(ctx, id, revision, channelIDs)
		if errors.Is(err, tv.ErrInvalidInput) {
			return &tv.FieldError{Field: "channel_ids", Detail: "names a channel twice or one that does not exist"}
		}
		return err
	})
}

// changeCollection applies change to one collection and records what it
// changed.
func (h *TVAdminHandler) changeCollection(ctx context.Context, id string, change func(repo *tv.Repository) error) (tv.AdminCollection, error) {
	var after tv.AdminCollection
	err := h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		before, err := repo.GetAdminCollection(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := change(repo); err != nil {
			return nil, err
		}
		if after, err = repo.GetAdminCollection(ctx, id); err != nil {
			return nil, err
		}
		return recordTVCollection(ctx, tx, &before, &after)
	})
	if err != nil {
		return tv.AdminCollection{}, err
	}
	slog.InfoContext(ctx, "TV collection updated", "component", "tv", "tv_collection_id", id)
	h.events.CollectionsChanged(ctx, id)
	return after, nil
}

// DeleteAdminTVCollection removes the collection if it still has revision,
// and with it its channel list and every profile's grant and hidden mark for
// it. Its channels stay.
func (h *TVAdminHandler) DeleteAdminTVCollection(ctx context.Context, id string, revision int64) error {
	err := h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		before, err := repo.GetAdminCollection(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := repo.DeleteCollection(ctx, id, revision); err != nil {
			return nil, err
		}
		return recordTVCollection(ctx, tx, &before, nil)
	})
	if err == nil {
		slog.InfoContext(ctx, "TV collection deleted", "component", "tv", "tv_collection_id", id)
		h.events.CollectionsChanged(ctx, id)
	}
	return err
}
