package sections

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ClassifySavedOverrides compares the overrides that every account saved
// before rows could lock with the server's current pages, once: a field equal
// to the server's value stops pinning it, and any other change locks its row.
// Entries already compared are left alone. An override of a row its page lacks
// has nothing to be compared with: each run looks at it again, and writes only
// once the row is back. An
// account that cannot be read is logged and skipped; its overrides are compared
// on the next start or when the profile next saves the page.
func ClassifySavedOverrides(ctx context.Context, repo *Repository, users userstore.UserLister, stores userstore.UserStoreProvider) error {
	accounts, err := users.List(ctx)
	if err != nil {
		return fmt.Errorf("listing accounts for section locks: %w", err)
	}
	var pages *ServerPages
	for _, account := range accounts {
		store, err := stores.ForUser(ctx, account.ID)
		if err == nil {
			pages, err = classifyAccount(ctx, repo, store, pages)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			slog.WarnContext(ctx, "comparing saved section overrides failed", "component", "sections", "user_id", account.ID, "error", err)
		}
	}
	return nil
}

// ClassifyAccountOverrides is ClassifySavedOverrides for one account, such as
// one whose older overrides were just restored.
func ClassifyAccountOverrides(ctx context.Context, repo *Repository, store userstore.UserStore) error {
	_, err := classifyAccount(ctx, repo, store, nil)
	return err
}

// errNothingToCompare leaves a page's saved overrides as they are.
var errNothingToCompare = errors.New("no section override to compare")

// classifyAccount reads the server's pages only when the account needs them
// and pages is nil, and returns them for the next account.
func classifyAccount(ctx context.Context, repo *Repository, store userstore.UserStore, pages *ServerPages) (*ServerPages, error) {
	overrides, err := store.ListAllSectionOverrides(ctx)
	if err != nil {
		return pages, err
	}
	done := map[savedPage]bool{}
	freezes := map[string]Freeze{} // by record
	for _, o := range overrides {
		page := savedPage{o.ProfileID, o.Scope, o.LibraryID}
		if o.SectionID == "" || o.Lock != nil || done[page] {
			continue
		}
		done[page] = true
		libraryID, ok := page.library()
		if !ok {
			continue
		}
		if pages == nil {
			if pages, err = repo.ReadServerPages(ctx); err != nil {
				return nil, err
			}
		}
		err := store.UpdateSectionOverrides(ctx, page.profileID, page.scope, page.libraryID, func(saved userstore.SectionPage) ([]userstore.SectionOverride, error) {
			freeze, ok := freezes[saved.Freeze]
			if !ok {
				if freeze, err = ParseFreeze(saved.Freeze); err != nil {
					return nil, err
				}
				freezes[saved.Freeze] = freeze
			}
			selected, err := freeze.Select(page.scope, libraryID, func() (SelectedPage, error) { return pages.Page(page.scope, libraryID), nil })
			if err != nil {
				return nil, err
			}
			if !NeedsNormalizing(selected, saved.Overrides) {
				return nil, errNothingToCompare
			}
			return NormalizeOverrides(selected, saved.Overrides, saved.Overrides, len(saved.Overrides)), nil
		})
		if err != nil && !errors.Is(err, errNothingToCompare) {
			return pages, err
		}
	}
	return pages, nil
}
