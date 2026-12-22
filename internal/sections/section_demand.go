package sections

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

type serverPagesReader interface {
	ReadServerPages(context.Context) (*ServerPages, error)
}

// SectionDemandLister finds the effective configs of every section of a type
// that a page shows, from server sections and what profiles changed, locked or
// froze, so background refreshers (trending snapshots, seasonal lists) know
// what to fetch. It deliberately reads current state on every scheduled run so
// missed save-time refreshes recover without a separate demand index.
type SectionDemandLister struct {
	server serverPagesReader
	users  userstore.UserLister
	stores userstore.UserStoreProvider
	logger *slog.Logger
}

func NewSectionDemandLister(server serverPagesReader, users userstore.UserLister, stores userstore.UserStoreProvider) *SectionDemandLister {
	return &SectionDemandLister{server: server, users: users, stores: stores, logger: slog.Default().With("component", "sections.section_demand")}
}

// ListTrendingDiscoverConfigs lists the effective trending_discover configs.
func (l *SectionDemandLister) ListTrendingDiscoverConfigs(ctx context.Context) ([]json.RawMessage, error) {
	return l.ListConfigs(ctx, SectionTrendingDiscover)
}

// ListSeasonalConfigs lists the effective seasonal_themed configs.
func (l *SectionDemandLister) ListSeasonalConfigs(ctx context.Context) ([]json.RawMessage, error) {
	return l.ListConfigs(ctx, SectionSeasonalThemed)
}

// ListConfigs returns the effective config of every section of sectionType a
// page shows: the enabled server sections, and the pages of every profile that
// changed or froze one, whose rows the server may no longer have.
func (l *SectionDemandLister) ListConfigs(ctx context.Context, sectionType SectionType) ([]json.RawMessage, error) {
	pages, err := l.server.ReadServerPages(ctx)
	if err != nil {
		return nil, err
	}
	var configs []json.RawMessage
	seen := map[string]bool{}
	add := func(config json.RawMessage) {
		if !seen[string(config)] {
			seen[string(config)] = true
			configs = append(configs, config)
		}
	}
	for _, rows := range pages.stored {
		for _, row := range rows {
			if row.Enabled && row.SectionType == sectionType {
				add(row.Config)
			}
		}
	}
	if l.users == nil || l.stores == nil {
		return configs, nil
	}

	users, err := l.users.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing users for section demand: %w", err)
	}
	for _, user := range users {
		overrides, freezes, err := savedSections(ctx, l.stores, user.ID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			l.logger.WarnContext(ctx, "section demand: skipping unreadable account", "user_id", user.ID, "error", err)
			continue
		}
		for page, rows := range l.savedPages(ctx, pages, overrides, freezes) {
			saved := overrides[page]
			for _, row := range Resolve(ApplyLocks(rows, saved), OverridesOf(saved)) {
				if row.SectionType == sectionType {
					add(row.Config)
				}
			}
		}
	}
	return configs, nil
}

// savedPage is one page of one profile. scope and libraryID are as stored.
type savedPage struct{ profileID, scope, libraryID string }

// library is the page's library, nil for Home. ok is false for a page no
// reader ever asks for.
func (p savedPage) library() (id *int, ok bool) {
	if p.scope != scopeLibrary {
		return nil, true
	}
	library, err := strconv.Atoi(p.libraryID)
	return &library, err == nil
}

// savedSections reads an account's overrides, by page, and its freeze records,
// by profile.
func savedSections(ctx context.Context, stores userstore.UserStoreProvider, userID int) (map[savedPage][]userstore.SectionOverride, map[string]string, error) {
	store, err := stores.ForUser(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	all, err := store.ListAllSectionOverrides(ctx)
	if err != nil {
		return nil, nil, err
	}
	overrides := map[savedPage][]userstore.SectionOverride{}
	for _, o := range all {
		page := savedPage{o.ProfileID, o.Scope, o.LibraryID}
		overrides[page] = append(overrides[page], o)
	}
	freezes, err := store.ListSectionFreezes(ctx)
	return overrides, freezes, err
}

// savedPages returns the server rows, live or frozen, of every page a profile
// of the account customized or froze.
func (l *SectionDemandLister) savedPages(ctx context.Context, live *ServerPages, overrides map[savedPage][]userstore.SectionOverride, freezes map[string]string) map[savedPage][]*PageSection {
	out := map[savedPage][]*PageSection{}
	for page := range overrides {
		if libraryID, ok := page.library(); ok {
			out[page] = live.Page(page.scope, libraryID).Rows
		}
	}
	for profileID, record := range freezes {
		frozen, err := allFrozenPages(profileID, record)
		if err != nil {
			l.logger.WarnContext(ctx, "section demand: skipping an unreadable freeze", "profile_id", profileID, "error", err)
			continue
		}
		maps.Copy(out, frozen)
	}
	return out
}

// allFrozenPages returns the rows of every page of a profile's freeze record.
func allFrozenPages(profileID, record string) (map[savedPage][]*PageSection, error) {
	freeze, err := ParseFreeze(record)
	if err != nil {
		return nil, err
	}
	out := make(map[savedPage][]*PageSection, len(freeze.pages))
	for key := range freeze.pages {
		libraryID, ok := userstore.ParseSectionFreezePageKey(key)
		if !ok {
			return nil, fmt.Errorf("section freeze names page %q", key)
		}
		page := savedPage{profileID: profileID, scope: scopeHome}
		if libraryID != nil {
			page.scope, page.libraryID = scopeLibrary, strconv.Itoa(*libraryID)
		}
		frozen, _, err := freeze.Page(page.scope, libraryID)
		if err != nil {
			return nil, err
		}
		out[page] = frozen.Rows
	}
	return out, nil
}

// ProfilesKeepCollection reports whether a freeze or a locked row of any
// profile may still show the library collection. An account that cannot be read
// is an error: its rows are unknown.
func ProfilesKeepCollection(ctx context.Context, users userstore.UserLister, stores userstore.UserStoreProvider, collectionID string) (bool, error) {
	accounts, err := users.List(ctx)
	if err != nil {
		return false, fmt.Errorf("listing accounts for collection use: %w", err)
	}
	for _, account := range accounts {
		overrides, freezes, err := savedSections(ctx, stores, account.ID)
		if err != nil {
			return false, fmt.Errorf("reading account %d for collection use: %w", account.ID, err)
		}
		// The id anywhere in a record counts: keeping an unused collection is
		// harmless.
		for _, record := range freezes {
			if strings.Contains(record, collectionID) {
				return true, nil
			}
		}
		for _, page := range overrides {
			for _, o := range page {
				if o.Lock != nil && o.Lock.Base != nil && strings.Contains(string(o.Lock.Base.Config), collectionID) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
