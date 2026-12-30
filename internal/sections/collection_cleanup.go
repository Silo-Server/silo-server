package sections

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
// time or not at all. So must a profile that saves a row of the collection.
const CollectionCleanupDelay = 3 * time.Minute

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
}

// CleanUp deletes the leftover collections that nothing shows or uses anymore,
// out of ids or, without any, of all, and returns how many it deleted. Those of
// a row that went less than CollectionCleanupDelay ago stay. It reads the
// accounts only when there is one to delete.
func (c *CollectionCleaner) CleanUp(ctx context.Context, ids ...string) (int, error) {
	leftovers, err := c.unused(ctx, ids)
	if err != nil {
		return 0, err
	}
	count := 0
	var errs []error
	for _, leftover := range leftovers {
		deleted, err := c.Collections.DeleteSectionLeftover(ctx, leftover)
		if err != nil {
			errs = append(errs, fmt.Errorf("deleting collection %s: %w", leftover.ID, err))
			continue
		}
		if deleted {
			count++
			slog.InfoContext(ctx, "deleted the collection of a deleted section", "component", "sections", "collection_id", leftover.ID, "title", leftover.Title)
			c.Preferences.DeleteForCollection(ctx, userstore.CollectionKindLibrary, leftover.ID)
		}
	}
	return count, errors.Join(errs...)
}

// unused returns the leftovers no page shows.
func (c *CollectionCleaner) unused(ctx context.Context, ids []string) ([]catalog.SectionLeftover, error) {
	leftovers, err := c.Collections.ListSectionLeftovers(ctx, ids, CollectionCleanupDelay)
	if err != nil || len(leftovers) == 0 || c.Stores == nil {
		return leftovers, err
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
		leftovers = slices.DeleteFunc(leftovers, func(l catalog.SectionLeftover) bool { return keepsCollection(live, overrides, freezes, l.ID) })
		if len(leftovers) == 0 {
			break
		}
	}
	return leftovers, nil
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
