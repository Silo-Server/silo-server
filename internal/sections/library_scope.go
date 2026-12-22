package sections

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/sections/recipes"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ValidateLibraryChoice refuses a library choice a row of the type cannot be
// saved with. A row of collections shows no titles, so it takes none.
func ValidateLibraryChoice(t SectionType, config json.RawMessage) error {
	choice, err := catalog.ParseLibraryChoice(config)
	if err != nil {
		return err
	}
	if choice != nil && HoldsCollections(t) {
		return errors.New("library_choice is not available on a row of collections")
	}
	return nil
}

// EffectiveOverrideConfig is the config an admin row runs with under a
// profile's override config. An override holding only a library choice is laid
// over the admin config, so the row keeps following the administrator's other
// settings; any other override config replaces the admin config whole, and an
// absent one leaves it.
func EffectiveOverrideConfig(base *PageSection, override json.RawMessage) json.RawMessage {
	admin := pageConfig(base.Scope, base.Config)
	if trimmed := bytes.TrimSpace(override); len(trimmed) == 0 || string(trimmed) == jsonNullLiteral {
		return admin
	}
	choice, ok := loneLibraryChoice(override)
	if !ok {
		return pageConfig(base.Scope, override)
	}
	if base.Scope == scopeLibrary {
		return admin
	}
	// The admin's own include keys stay in the merged config, where the choice
	// makes every reader ignore them. Removing them could turn a config in the
	// older filter format into one read as a query definition.
	merged := map[string]json.RawMessage{}
	if json.Unmarshal(admin, &merged) != nil || merged == nil {
		merged = map[string]json.RawMessage{}
	}
	merged[catalog.LibraryChoiceKey] = choice
	out, err := json.Marshal(merged)
	if err != nil {
		return admin
	}
	return out
}

// loneLibraryChoice is the raw library choice of an override config that holds
// nothing else.
func loneLibraryChoice(override json.RawMessage) (json.RawMessage, bool) {
	if !bytes.Contains(override, []byte(catalog.LibraryChoiceKey)) {
		return nil, false
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(override, &doc) != nil {
		return nil, false
	}
	choice, ok := doc[catalog.LibraryChoiceKey]
	return choice, ok && len(doc) == 1
}

// WithoutUnreachableChoices is a page's admin rows, less the ones out of the
// viewer's reach whose override only lays a library choice over them. Such a
// row still follows the administrator's config, so the choice must not bring
// back a row the administrator limited to libraries the viewer cannot open.
func WithoutUnreachableChoices(admin []*PageSection, overrides []ProfileSectionOverride, reachable func(*PageSection) bool) []*PageSection {
	chosen := map[string]bool{}
	for _, o := range overrides {
		if _, ok := loneLibraryChoice(o.Config); ok && o.SectionID != "" {
			chosen[o.SectionID] = true
		}
	}
	if len(chosen) == 0 {
		return admin
	}
	return slices.DeleteFunc(slices.Clone(admin), func(s *PageSection) bool { return chosen[s.ID] && !reachable(s) })
}

// pageConfig is a row's stored config as its page reads it: a library page
// shows its own library, so a library choice there means nothing.
func pageConfig(scope string, config json.RawMessage) json.RawMessage {
	if scope != scopeLibrary || !bytes.Contains(config, []byte(catalog.LibraryChoiceKey)) {
		return config
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(config, &doc) != nil || doc == nil {
		return config
	}
	delete(doc, catalog.LibraryChoiceKey)
	out, err := json.Marshal(doc)
	if err != nil {
		return config
	}
	return out
}

// ContinueWatchingChoiceConfig is the config the injected Next Up row takes:
// the library choice of the page's first Continue Watching row, or nil when it
// has none. The profile's hidden and removed rows count, so hiding Continue
// Watching does not change what Next Up shows. A row that shows only libraries
// the viewer has none of, or left out of Home, is passed over: Home never shows
// it, so nobody could tell why Next Up is gone. A row that leaves libraries out
// always counts, as passing it over would bring those back. The other arguments
// are as in ScopeHomeRows.
func ContinueWatchingChoiceConfig(admin []*PageSection, overrides []ProfileSectionOverride, homeExcluded []int, viewer catalog.AccessFilter, allLibraries func() (map[int]catalog.FolderKind, error)) json.RawMessage {
	shown := slices.Clone(overrides)
	for i := range shown {
		shown[i].Hidden, shown[i].Removed = false, false
	}
	for _, row := range Resolve(admin, shown) {
		if row.SectionType != SectionContinueWatching || ContinueTypeFromConfig(row.Config) != ContinueTypeWatching {
			continue
		}
		choice := catalog.ReadLibraryChoice(row.Config)
		if choice == nil {
			return nil
		}
		// A failed read keeps the choice; scoping Next Up by it then fails the page.
		if choice.Mode == catalog.LibraryChoiceOnly {
			if left, err := ScopeHomeRows([]ResolvedSection{row}, homeExcluded, viewer, allLibraries); err == nil && len(left) == 0 {
				continue
			}
		}
		config, err := json.Marshal(map[string]any{catalog.LibraryChoiceKey: choice})
		if err != nil {
			return nil
		}
		return config
	}
	return nil
}

// ScopeHomeRows applies the profile's Libraries on Home and each row's library
// choice to Home's rows of titles. It sets a row's LibraryScope to the
// enabled libraries the viewer can open that neither leaves out, and drops a
// row left with none that can hold its titles (rowItemTypes). Rows of
// collections, and rows with nothing left out, stay as they are; the fetcher
// applies a row's older include keys.
//
// The scope is a list of libraries to show, so a title stays while any copy
// the viewer can open is in one of them. AccessFilter.DisabledLibraryIDs would
// instead hide a title for having any copy in a library left out.
//
// allLibraries answers every library's kind by id. It is called at most once,
// and only when a row needs it.
func ScopeHomeRows(rows []ResolvedSection, homeExcluded []int, viewer catalog.AccessFilter, allLibraries func() (map[int]catalog.FolderKind, error)) ([]ResolvedSection, error) {
	var kinds map[int]catalog.FolderKind
	// accessible counts disabled libraries, so leaving one out narrows a row. An
	// "only" choice always does, or a disabled library it names would show.
	var accessible []int
	out := make([]ResolvedSection, 0, len(rows))
	for _, row := range rows {
		choice := catalog.ReadLibraryChoice(row.Config)
		narrows := len(homeExcluded) > 0 || (choice != nil && choice.Mode != catalog.LibraryChoiceAll)
		if HoldsCollections(row.SectionType) || !narrows {
			out = append(out, row)
			continue
		}
		if kinds == nil {
			var err error
			if kinds, err = allLibraries(); err != nil {
				return nil, err
			}
			accessible = narrowLibraryScope(slices.Sorted(maps.Keys(kinds)), viewer.AllowedLibraryIDs)
			accessible = without(accessible, viewer.DisabledLibraryIDs)
		}
		scope := without(accessible, homeExcluded)
		if choice != nil && choice.Mode == catalog.LibraryChoiceExcept {
			scope = without(scope, choice.LibraryIDs)
		}
		if include := ParseConfigFilters(row.Config).LibraryIDs(); len(include) > 0 {
			scope = narrowLibraryScope(scope, include)
		}
		// Ids of deleted or inaccessible libraries leave nothing out.
		narrowed := len(scope) < len(accessible) || (choice != nil && choice.Mode == catalog.LibraryChoiceOnly)
		scope = slices.DeleteFunc(scope, func(id int) bool { return !kinds[id].Enabled })
		itemTypes := rowItemTypes(row)
		if !slices.ContainsFunc(scope, func(id int) bool { return itemTypes == nil || libraryMayHold(kinds[id].Type, itemTypes) }) {
			continue
		}
		if narrowed {
			row.LibraryScope = scope
		}
		out = append(out, row)
	}
	if len(out) < len(rows) {
		// The hero may have been a row with nothing left to show.
		PickHero(out)
	}
	return out, nil
}

// rowItemTypes lists the item types a row can show, or nil when its type or
// config sets no limit. The web's rowLibraryKinds must agree with it:
// docs/design/schemas/home-row-libraries/v1/vectors.json holds the cases both are tested with.
func rowItemTypes(row ResolvedSection) []string {
	switch row.SectionType {
	case SectionContinueWatching:
		switch ContinueTypeFromConfig(row.Config) {
		case ContinueTypeListening:
			return []string{mediaScopeAudiobook}
		case ContinueTypeReading:
			return []string{mediaScopeEbook}
		default:
			return []string{mediaScopeMovie, mediaScopeEpisode}
		}
	case SectionNextUp:
		return []string{mediaScopeEpisode}
	case SectionNextInSeries:
		return []string{mediaScopeAudiobook}
	case SectionReturningShows:
		return []string{mediaScopeSeries}
	case SectionShortWatches, SectionAnniversaries:
		return []string{mediaScopeMovie}
	case SectionMoodCollection, SectionGenreRoulette:
		return []string{mediaScopeMovie, mediaScopeSeries}
	case SectionTrendingDiscover:
		var p recipes.TrendingDiscoverParams
		_ = json.Unmarshal(row.Config, &p)
		if p.FilterType == "" {
			return []string{mediaScopeMovie, mediaScopeSeries}
		}
		return catalog.MediaScopeItemTypes(p.FilterType)
	case SectionRecentlyAdded, SectionRecentlyReleased, SectionWatchlist, SectionFavorites,
		SectionGenre, SectionCustomFilter, SectionRandom:
		return catalog.MediaScopeItemTypes(ParseConfigFilters(row.Config).MediaScope)
	default:
		return nil
	}
}

// libraryMayHold reports whether a library of the type can hold an item of any
// of itemTypes. Only a dedicated library is known not to: a mixed library, or
// one of an unknown type, may hold anything. A manga library's chapters are
// ebooks.
func libraryMayHold(libraryType string, itemTypes []string) bool {
	kinds := librarykind.Of(libraryType)
	if kinds.Mixed || kinds == (librarykind.Kinds{}) {
		return true
	}
	return slices.ContainsFunc(itemTypes, func(itemType string) bool {
		switch itemType {
		case mediaScopeMovie:
			return kinds.Movie
		case mediaScopeSeries, mediaScopeEpisode:
			return kinds.TV
		case mediaScopeAudiobook:
			return kinds.Audiobook
		case mediaScopeEbook:
			return kinds.Ebook || kinds.Manga
		case mediaScopeManga:
			return kinds.Manga
		default:
			return true
		}
	})
}

// without returns ids less excluded, never nil.
func without(ids, excluded []int) []int {
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		if !slices.Contains(excluded, id) {
			out = append(out, id)
		}
	}
	return out
}

// HomeExcludedLibraries are the libraries the acting profile leaves out of
// every Home row (ui.home_libraries). Like NextUpMode, a request that passed
// viewer access answers from its scope without a store read. A failed read
// leaves nothing out: the setting is a preference, not access.
func HomeExcludedLibraries(ctx context.Context, store userstore.UserStore, adminDefaults settingsresolve.ServerSettings, profileID string) []int {
	if profileID == "" {
		return nil
	}
	if scope, ok := access.GetScope(ctx); ok && scope.ProfileID == profileID && scope.NextUpMode != "" {
		return scope.HomeExcludedLibraryIDs
	}
	if store == nil {
		return nil
	}
	return access.ResolveViewerPreferences(ctx, store, adminDefaults, profileID).HomeExcludedLibraryIDs
}
