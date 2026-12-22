package sections

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ClassifySavedOverrides compares the overrides that every account saved
// before rows could lock with the server's current pages, once: a field equal
// to the server's value stops pinning it, and any other change locks its row.
// Entries already compared are left alone, so later runs find nothing to do. An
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

// classifyAccount reads the server's pages only when the account needs them
// and pages is nil, and returns them for the next account.
func classifyAccount(ctx context.Context, repo *Repository, store userstore.UserStore, pages *ServerPages) (*ServerPages, error) {
	enumerator, ok := store.(userstore.SectionOverrideEnumerator)
	if !ok {
		return pages, errors.New("section override enumeration is not supported")
	}
	overrides, err := enumerator.ListAllSectionOverrides(ctx)
	if err != nil {
		return pages, err
	}
	type savedPage struct{ profileID, scope, libraryID string }
	done := map[savedPage]bool{}
	for _, o := range overrides {
		page := savedPage{o.ProfileID, o.Scope, o.LibraryID}
		if o.SectionID == "" || o.Lock != nil || done[page] {
			continue
		}
		done[page] = true
		var libraryID *int
		if o.Scope == scopeLibrary {
			id, err := strconv.Atoi(o.LibraryID)
			if err != nil {
				continue // no reader ever asks for this page
			}
			libraryID = &id
		}
		if pages == nil {
			if pages, err = repo.ReadServerPages(ctx); err != nil {
				return nil, err
			}
		}
		live := pages.Page(o.Scope, libraryID)
		err := store.UpdateSectionOverrides(ctx, page.profileID, page.scope, page.libraryID, func(saved userstore.SectionPage) ([]userstore.SectionOverride, error) {
			selected := live
			if rows, frozen, err := FrozenPage(saved.Freeze, o.Scope, libraryID); err != nil {
				return nil, err
			} else if frozen {
				selected = SelectedPage{Rows: rows}
			}
			return NormalizeOverrides(selected, saved.Overrides, saved.Overrides, len(saved.Overrides)), nil
		})
		if err != nil {
			return pages, err
		}
	}
	return pages, nil
}
