package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ReplaceItemCredits replaces an item's credits of one kind with the people
// named in names, in that order, and its admin field locks with
// lockedFields, in one transaction. A person is found or created by name,
// as the audiobook scanner credits people. Like UpdateCatalogItemMetadata it
// then announces the change, so caches and clients see it.
func (h *AdminHandler) ReplaceItemCredits(ctx context.Context, contentID string, kind models.PersonKind, names []string, lockedFields []int) error {
	if h == nil || h.pool == nil {
		return apiError(http.StatusServiceUnavailable, "unavailable", "Catalog metadata is not configured")
	}
	people := catalog.NewPersonRepository(h.pool)
	credits := make([]models.ItemPerson, 0, len(names))
	for i, name := range names {
		id, err := people.FindOrCreate(ctx, models.Person{Name: name})
		if err != nil {
			return fmt.Errorf("find or create person %q: %w", name, err)
		}
		credits = append(credits, models.ItemPerson{Person: models.Person{ID: id}, Kind: kind, SortOrder: i})
	}
	items := catalog.NewItemRepository(h.pool)
	tx, err := h.pool.BeginTx(ctx, catalog.MetadataCurationTxOptions(ctx))
	if err != nil {
		return fmt.Errorf("begin credits update: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	locked := append([]int{}, lockedFields...)
	if err := items.UpdateMetadataTx(ctx, tx, contentID, &catalog.MetadataUpdate{LockedFields: &locked}); err != nil {
		if errors.Is(err, catalog.ErrItemNotFound) {
			return apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		if errors.Is(err, access.ErrMetadataCurationScope) {
			return metadataCurationForbidden()
		}
		return err
	}
	if err := items.ReplacePeopleKindsTx(ctx, tx, contentID, []models.PersonKind{kind}, credits); err != nil {
		return err
	}
	if err := catalog.ExpectBookLinkTx(ctx, tx, contentID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit credits update: %w", err)
	}
	// A book takes its authors and narrators from its editions, and an author
	// can decide which book an edition belongs to. The edit stands when this
	// fails: the edition is noted, and a later run links it.
	if _, err := bookworks.NewService(h.pool).EnsureWork(ctx, contentID); err != nil {
		slog.WarnContext(ctx, "admin: failed to update the book of an edited item", "component", "api", "content_id", contentID, "error", err)
	}
	h.publishItemEdit(ctx, contentID)
	return nil
}
