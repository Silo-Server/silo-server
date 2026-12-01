package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The administrator's personal collection operations on any account: list
// and read an account's collections with their definitions and titles, and
// create or replace a collection on a profile under a caller-chosen external
// reference. Reading one account and writing what it read into another
// replicates a collection. The household's own operations stay with the
// profile-scoped services.

// CollectionItemSkipNotVisible marks a title the target profile cannot see,
// or one no longer in the catalog. The write leaves it out.
const CollectionItemSkipNotVisible = "not_visible"

// AdminCollectionView is one native personal collection of an account.
// ItemCount is the stored title count, nil for a smart collection; ItemIDs,
// filled only by GetAdminOwnedCollection, lists the stored titles in order.
// PosterURL is a stored or image-URL poster only, never a collage; PosterSource
// says which (CollectionPosterNone, CollectionPosterStored, CollectionPosterURL).
type AdminCollectionView struct {
	ID                         string
	ProfileID                  string
	ProfileName                string
	Name                       string
	Description                string
	CollectionType             string
	IsShared                   bool
	IncludeInServerCollections bool
	QueryDefinition            string
	SortConfig                 string
	DisplayQueryDefinition     string
	SourceURL                  string
	ItemCount                  *int
	ItemIDs                    []string
	PosterURL                  string
	PosterThumbhash            string
	PosterSource               string
	ExternalRef                string
	CreatedAt                  string
	UpdatedAt                  string
}

// AdminCollectionPutCommand creates or replaces the collection named
// ExternalRef on ProfileID of account UserID. Request carries the same
// fields as a household's createCollection; ItemIDs is a manual collection's
// titles in order. PosterFrom, instead of Request.PosterSourceURL, takes the
// poster of another collection.
type AdminCollectionPutCommand struct {
	UserID      int
	ProfileID   string
	ExternalRef string
	Request     PersonalCollectionCreateRequest
	ItemIDs     []string
	PosterFrom  *AdminCollectionPosterFrom
}

// AdminCollectionItemSkip is a requested title the write left out, and why.
type AdminCollectionItemSkip struct {
	ItemID string
	Reason string
}

// AdminCollectionPutView is the write's outcome.
type AdminCollectionPutView struct {
	ID         string
	Created    bool
	ItemsAdded int
	Skipped    []AdminCollectionItemSkip
}

// AdminCollectionsAvailable reports whether this server can read and write
// any account's personal collections: every account's collections live in
// the PostgreSQL tables the catalog shares, and a profile's access can be
// resolved.
func (h *CollectionHandler) AdminCollectionsAvailable() bool {
	if h == nil || h.CollectionOwners == nil || h.Executor == nil || h.Executor.Pool == nil {
		return false
	}
	shared, ok := h.storeProvider.(interface{ StoresAccountsIn(*pgxpool.Pool) bool })
	return ok && shared.StoresAccountsIn(h.Executor.Pool)
}

func (h *CollectionHandler) adminStore(ctx context.Context, userID int) (userstore.UserStore, userstore.CollectionAdminStore, error) {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	admin, ok := store.(userstore.CollectionAdminStore)
	if !ok {
		return nil, nil, apiError(http.StatusNotImplemented, "unsupported", "This user store cannot administer collections")
	}
	return store, admin, nil
}

func profileNames(ctx context.Context, store userstore.UserStore) (map[string]string, error) {
	profiles, err := store.ListProfiles(ctx)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list profiles")
	}
	names := make(map[string]string, len(profiles))
	for _, p := range profiles {
		names[p.ID] = p.Name
	}
	return names, nil
}

func (h *CollectionHandler) adminCollectionView(ctx context.Context, c userstore.OwnedCollection, names map[string]string) AdminCollectionView {
	view := AdminCollectionView{
		ID: c.ID, ProfileID: c.CreatorProfileID, ProfileName: names[c.CreatorProfileID],
		Name: c.Name, Description: c.Description, CollectionType: c.CollectionType, IsShared: c.IsShared,
		IncludeInServerCollections: c.IncludeInServerCollections, ItemIDs: c.ItemIDs,
		QueryDefinition: c.QueryDefinition, SortConfig: c.SortConfig, DisplayQueryDefinition: c.DisplayQueryDefinition,
		SourceURL: c.SourceURL, PosterURL: personalCollectionPosterURL(ctx, h.ArtworkResolver, c.ID, c.PosterURL),
		PosterSource: posterSourceOf(c.ID, c.PosterURL), ExternalRef: c.ExternalRef, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
	}
	if view.PosterURL != "" {
		view.PosterThumbhash = c.PosterThumbhash
	}
	if c.CollectionType != collectionTypeSmart {
		view.ItemCount = new(c.StoredItems)
	}
	return view
}

// ListAdminOwnedCollections lists the native personal collections the
// account's profiles made, of profileID only when it is set (404 when the
// account has no such profile), oldest first.
func (h *CollectionHandler) ListAdminOwnedCollections(ctx context.Context, userID int, profileID string, after *userstore.OwnedCollectionsPageKey, limit int) ([]AdminCollectionView, *userstore.OwnedCollectionsPageKey, error) {
	store, admin, err := h.adminStore(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	names, err := profileNames(ctx, store)
	if err != nil {
		return nil, nil, err
	}
	if _, ok := names[profileID]; profileID != "" && !ok {
		return nil, nil, apiError(http.StatusNotFound, "not_found", "Profile not found")
	}
	rows, more, err := admin.ListOwnedCollectionsPage(ctx, profileID, after, limit)
	if err != nil {
		return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list collections")
	}
	views := make([]AdminCollectionView, 0, len(rows))
	for _, row := range rows {
		views = append(views, h.adminCollectionView(ctx, row, names))
	}
	var next *userstore.OwnedCollectionsPageKey
	if more && len(rows) > 0 {
		last := rows[len(rows)-1]
		next = &userstore.OwnedCollectionsPageKey{CreatedAt: last.Created, ID: last.ID}
	}
	return views, next, nil
}

// GetAdminOwnedCollection reads one native personal collection of the
// account with its stored titles in order, everything a caller needs to
// write the same collection elsewhere.
func (h *CollectionHandler) GetAdminOwnedCollection(ctx context.Context, userID int, collectionID string) (AdminCollectionView, error) {
	store, admin, err := h.adminStore(ctx, userID)
	if err != nil {
		return AdminCollectionView{}, err
	}
	c, err := admin.GetOwnedCollection(ctx, collectionID)
	if errors.Is(err, userstore.ErrCollectionNotFound) {
		return AdminCollectionView{}, apiError(http.StatusNotFound, "not_found", "Collection not found")
	}
	if err != nil {
		return AdminCollectionView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load collection")
	}
	names, err := profileNames(ctx, store)
	if err != nil {
		return AdminCollectionView{}, err
	}
	view := h.adminCollectionView(ctx, *c, names)
	return view, nil
}

// PutAdminCollection creates or replaces the collection named by the
// command's ExternalRef on the profile, in one transaction. The definition is
// validated as createCollection validates it. A manual collection stores the
// requested titles the profile can see, in order, and reports the rest as
// skipped; a smart collection takes no titles. A replace keeps the
// collection's id. The poster, from poster_source_url or poster_from, is
// prepared before anything is written: an image URL is set in the write, an
// image is stored after the commit, and a replace without one clears it.
func (h *CollectionHandler) PutAdminCollection(ctx context.Context, cmd AdminCollectionPutCommand) (AdminCollectionPutView, error) {
	var none AdminCollectionPutView
	req := cmd.Request
	if req.Name == "" {
		return none, fieldError("name", "Collection name is required")
	}
	def, err := normalizeCollectionDefinition(req)
	if err != nil {
		return none, err
	}
	if def.collectionType == collectionTypeSmart && len(cmd.ItemIDs) > 0 {
		return none, fieldError("item_ids", "A smart collection takes no titles")
	}
	store, admin, err := h.adminStore(ctx, cmd.UserID)
	if err != nil {
		return none, err
	}
	profile, err := store.GetProfile(ctx, cmd.ProfileID)
	if err != nil {
		return none, apiError(http.StatusInternalServerError, "internal_error", "Failed to load profile")
	}
	if profile == nil {
		return none, errNoSuchCollectionProfile()
	}
	items, skipped, err := h.visibleItemsFor(ctx, cmd.UserID, cmd.ProfileID, cmd.ItemIDs)
	if err != nil {
		return none, err
	}
	poster, err := h.resolveAdminPoster(ctx, cmd)
	if err != nil {
		return none, err
	}
	result, err := admin.UpsertCollectionByRef(ctx, userstore.CollectionByRefInput{
		ProfileID: cmd.ProfileID, ExternalRef: cmd.ExternalRef, Name: req.Name, Description: req.Description,
		CollectionType: def.collectionType, IsShared: req.IsShared, IncludeInServerCollections: req.IncludeInServerCollections, QueryDefinition: def.query,
		SortConfig: def.sort, DisplayQueryDefinition: def.display, Items: items,
		PosterURL: poster.url, PosterThumbhash: poster.thumbhash, KeepPoster: poster.keepsPoster(),
	})
	if errors.Is(err, userstore.ErrCollectionProfileNotFound) {
		return none, errNoSuchCollectionProfile()
	}
	if err != nil {
		return none, apiError(http.StatusInternalServerError, "internal_error", "Failed to write collection")
	}
	if err := h.finishAdminPoster(ctx, store, result, cmd.ProfileID, poster); err != nil {
		return none, err
	}
	return AdminCollectionPutView{ID: result.ID, Created: result.Created, ItemsAdded: len(items), Skipped: skipped}, nil
}

func errNoSuchCollectionProfile() error {
	return fieldError("profile_id", "The account has no such profile")
}

// visibleItemsFor keeps the titles the profile can access, in order and
// without repeats, renumbered from 0, and lists the rest as skipped.
func (h *CollectionHandler) visibleItemsFor(ctx context.Context, userID int, profileID string, ids []string) ([]userstore.CollectionItemReplacement, []AdminCollectionItemSkip, error) {
	if len(ids) == 0 {
		return nil, nil, nil
	}
	if h.CollectionOwners == nil {
		return nil, nil, apiError(http.StatusServiceUnavailable, "unavailable", "Profile access is unavailable")
	}
	filter, err := h.CollectionOwners.OwnerFilter(ctx, userID, profileID)
	if err != nil {
		return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve the profile's access")
	}
	reader, err := h.accessibleIDsReader()
	if err != nil {
		return nil, nil, err
	}
	visible, err := reader.EnsureAccessibleIDs(ctx, ids, filter)
	if err != nil {
		return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to check collection item access")
	}
	kept := make([]userstore.CollectionItemReplacement, 0, len(visible))
	seen := make(map[string]bool, len(ids))
	var skipped []AdminCollectionItemSkip
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if !visible[id] {
			skipped = append(skipped, AdminCollectionItemSkip{ItemID: id, Reason: CollectionItemSkipNotVisible})
			continue
		}
		kept = append(kept, userstore.CollectionItemReplacement{MediaItemID: id, Position: len(kept)})
	}
	return kept, skipped, nil
}

// accessibleIDsReader answers which of a list of titles a viewer may access,
// with the predicates of GetByIDsWithAccess but without reading the rows.
type accessibleIDsReader interface {
	EnsureAccessibleIDs(ctx context.Context, contentIDs []string, filter catalog.AccessFilter) (map[string]bool, error)
}

// accessibleIDsReader is the injected item reader when it can answer by ID,
// else the catalog behind the executor.
func (h *CollectionHandler) accessibleIDsReader() (accessibleIDsReader, error) {
	if reader, ok := h.ItemReader.(accessibleIDsReader); ok {
		return reader, nil
	}
	if h.Executor != nil && h.Executor.Pool != nil {
		return catalog.NewItemRepository(h.Executor.Pool), nil
	}
	return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Catalog access is unavailable")
}

// DeleteAdminCollectionsByRef deletes every collection on the account named
// ref, of profileID only when it is set, else on any profile, with its
// artwork. It answers how many it deleted; none is not an error.
func (h *CollectionHandler) DeleteAdminCollectionsByRef(ctx context.Context, userID int, profileID, ref string) (int, error) {
	store, admin, err := h.adminStore(ctx, userID)
	if err != nil {
		return 0, err
	}
	ids, err := admin.CollectionIDsByExternalRef(ctx, profileID, ref)
	if err != nil {
		return 0, apiError(http.StatusInternalServerError, "internal_error", "Failed to find collections")
	}
	deleted := make([]string, 0, len(ids))
	// The artwork of every committed delete goes, also when a later one
	// fails: a retry no longer finds those collections to clean up after.
	defer func() { removeDeletedCollectionArtwork(ctx, h.ArtworkStore, userCollectionImagePrefix, deleted...) }()
	for _, id := range ids {
		if err := store.DeleteCollection(ctx, id); err != nil {
			return len(deleted), apiError(http.StatusInternalServerError, "internal_error", "Failed to delete collection")
		}
		deleted = append(deleted, id)
	}
	return len(deleted), nil
}
