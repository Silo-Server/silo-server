package sections

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ClassifySavedOverrides compares the overrides that every account saved
// before rows could lock with the server's pages, once: a field equal
// to the server's value stops pinning it, and any other change locks its row.
// Entries already compared are left alone. An override of a row its page lacks
// has nothing to be compared with: each run looks at it again, and writes only
// once the row is back. An
// account that cannot be read is logged and skipped; its overrides are compared
// on the next start or when the profile next saves the page.
//
// pages are the server's pages from before anybody could edit them on this
// version, so an edit made while this runs is not taken for a profile's change.
func ClassifySavedOverrides(ctx context.Context, pages *ServerPages, users userstore.UserLister, stores userstore.UserStoreProvider) error {
	accounts, err := users.List(ctx)
	if err != nil {
		return fmt.Errorf("listing accounts for section locks: %w", err)
	}
	read := func() (*ServerPages, error) { return pages, nil }
	for _, account := range accounts {
		store, err := stores.ForUser(ctx, account.ID)
		if err == nil {
			err = classifyAccount(ctx, store, read)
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

// ClassifyBeforeServing runs ClassifySavedOverrides and waits for it, so that no
// profile saves an override that was not compared yet next to an administrator's
// later edit. Past limit it returns and the pass goes on in the background with
// the same pages. A failure is logged and never keeps the server from starting.
func ClassifyBeforeServing(ctx context.Context, limit time.Duration, pages *ServerPages, users userstore.UserLister, stores userstore.UserStoreProvider) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := ClassifySavedOverrides(ctx, pages, users, stores); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "comparing saved section overrides failed", "component", "sections", "error", err)
		}
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		slog.WarnContext(ctx, "comparing saved section overrides continues in the background", "component", "sections", "waited", limit)
	}
}

// ClassifyAccountOverrides is ClassifySavedOverrides for one account, such as
// one whose older overrides were just restored, with the pages as they are now.
func ClassifyAccountOverrides(ctx context.Context, repo *Repository, store userstore.UserStore) error {
	return classifyAccount(ctx, store, sync.OnceValues(func() (*ServerPages, error) { return repo.ReadServerPages(ctx) }))
}

// errNothingToCompare leaves a page's saved overrides as they are.
var errNothingToCompare = errors.New("no section override to compare")

// classifyAccount calls read, for the server's pages, only when the account has
// something to compare. A page that fails does not keep the others from being
// compared; every failure is in the error.
func classifyAccount(ctx context.Context, store userstore.UserStore, read func() (*ServerPages, error)) error {
	overrides, err := store.ListAllSectionOverrides(ctx)
	if err != nil {
		return err
	}
	done := map[savedPage]bool{}
	freezes := map[string]Freeze{} // by record
	var failed []error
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
		pages, err := read()
		if err != nil {
			return err
		}
		err = store.UpdateSectionOverrides(ctx, page.profileID, page.scope, page.libraryID, func(saved userstore.SectionPage) ([]userstore.SectionOverride, error) {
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
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, errNothingToCompare) {
			failed = append(failed, fmt.Errorf("profile %s: %w", page.profileID, err))
		}
	}
	return errors.Join(failed...)
}
