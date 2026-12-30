package sections

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// CollectionCleanupDelay is how long after a row is deleted its collection is
// checked and deleted. A profile that was freezing its pages or locking the row
// at that moment read the row before it went, and must store it within that
// time or not at all.
const CollectionCleanupDelay = 3 * time.Minute

// leftoverCollectionAge is how old a collection no row shows must be before
// the scheduled cleanup takes it: a new one may still be waiting for its row.
const leftoverCollectionAge = 24 * time.Hour

// CollectionCleaner deletes the collections the server made for rows that no
// page shows anymore: no server row, and no row a profile froze, locked or
// built. When that is unknown the collections stay.
type CollectionCleaner struct {
	Pages       serverPagesReader
	Collections *catalog.LibraryCollectionRepository
	// Users and Stores read what profiles saved. Without Stores profiles save
	// nothing.
	Users  userstore.UserLister
	Stores userstore.UserStoreProvider
	// Preferences forgets the sort choices for a deleted collection; optional.
	Preferences *userstore.CollectionSortPreferenceCleaner
	// Delay is how long CleanUpLeftovers waits before it deletes.
	Delay time.Duration
}

// CleanUp deletes the given collections that no page shows, and returns how
// many it deleted.
func (c *CollectionCleaner) CleanUp(ctx context.Context, ids ...string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	return c.cleanUp(ctx, ids, time.Now())
}

// CleanUpLeftovers deletes every collection that outlived its row: a profile
// still showed it when the row went, or the server stopped before its cleanup.
// It reads the accounts only when there is such a collection.
func (c *CollectionCleaner) CleanUpLeftovers(ctx context.Context) (int, error) {
	before := time.Now().Add(-leftoverCollectionAge)
	ids, err := c.unused(ctx, nil, before)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	// The row may have gone a moment ago.
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-time.After(c.Delay):
	}
	return c.cleanUp(ctx, ids, before)
}

func (c *CollectionCleaner) cleanUp(ctx context.Context, ids []string, before time.Time) (int, error) {
	ids, err := c.unused(ctx, ids, before)
	if err != nil {
		return 0, err
	}
	count := 0
	var errs []error
	for _, id := range ids {
		deleted, err := c.Collections.DeleteSectionManagedIfUnreferenced(ctx, id)
		if err != nil {
			if !errors.Is(err, catalog.ErrLibraryCollectionNotFound) && !errors.Is(err, catalog.ErrLibraryCollectionInUse) {
				errs = append(errs, fmt.Errorf("deleting collection %s: %w", id, err))
			}
			continue
		}
		if deleted {
			count++
			c.Preferences.DeleteForCollection(ctx, userstore.CollectionKindLibrary, id)
		}
	}
	return count, errors.Join(errs...)
}

// unused returns the collections made for a row before the given time that no
// page shows, out of ids or, when nil, of all.
func (c *CollectionCleaner) unused(ctx context.Context, ids []string, before time.Time) ([]string, error) {
	ids, err := c.Collections.ListUnreferencedSectionManaged(ctx, ids, before)
	if err != nil || len(ids) == 0 || c.Stores == nil {
		return ids, err
	}
	if c.Users == nil {
		return nil, errors.New("no account list to check collection use")
	}
	live, err := c.Pages.ReadServerPages(ctx)
	if err != nil {
		return nil, err
	}
	accounts, err := c.Users.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing accounts for collection use: %w", err)
	}
	for _, account := range accounts {
		overrides, freezes, err := savedSections(ctx, c.Stores, account.ID)
		if err != nil {
			return nil, fmt.Errorf("reading account %d for collection use: %w", account.ID, err)
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return keepsCollection(live, overrides, freezes, id) })
		if len(ids) == 0 {
			break
		}
	}
	return ids, nil
}

// keepsCollection reports whether a page of the account may show the
// collection. The id anywhere in a freeze counts: keeping an unused collection
// is harmless. A saved change counts only while its row is on the page.
func keepsCollection(live *ServerPages, overrides map[savedPage][]userstore.SectionOverride, freezes map[string]string, id string) bool {
	for record := range maps.Values(freezes) {
		if strings.Contains(record, id) {
			return true
		}
	}
	for page, saved := range overrides {
		for _, o := range saved {
			named := strings.Contains(o.Config, id) || strings.Contains(o.UserConfig, id) || (o.Lock != nil && o.Lock.Base != nil && strings.Contains(string(o.Lock.Base.Config), id))
			if named && (o.SectionID == "" || pageHasRow(live, freezes[page.profileID], page, o.SectionID)) {
				return true
			}
		}
	}
	return false
}

// pageHasRow reports whether the row is on the profile's page: the server's,
// where a row that is turned off can return, or the one its freeze kept. A
// freeze that cannot be read may have it.
func pageHasRow(live *ServerPages, freeze string, page savedPage, rowID string) bool {
	has := func(row *PageSection) bool { return row.ID == rowID }
	libraryID, ok := page.library()
	if !ok {
		return false
	}
	if slices.ContainsFunc(live.stored[userstore.SectionFreezePageKey(libraryID)], has) {
		return true
	}
	if freeze == "" {
		return false
	}
	frozen, err := allFrozenPages(page.profileID, freeze)
	return err != nil || slices.ContainsFunc(frozen[page], has)
}
