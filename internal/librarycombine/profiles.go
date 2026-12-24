package librarycombine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// What profiles chose is read and written through the user store, which keeps
// it in PostgreSQL or in a file for each account.

// profileChanges count what changes for the profiles of one or more accounts.
type profileChanges struct {
	loseSource, loseTarget, hide   int
	settingsMoved, settingsRemoved int
	collections, widened           int
}

func (c *profileChanges) add(o profileChanges) {
	c.loseSource += o.loseSource
	c.loseTarget += o.loseTarget
	c.hide += o.hide
	c.settingsMoved += o.settingsMoved
	c.settingsRemoved += o.settingsRemoved
	c.collections += o.collections
	c.widened += o.widened
}

// eachUser calls do for every account that may have stored something about one
// of the libraries. When each account has a file of its own, that is all of them.
func (s *Service) eachUser(ctx context.Context, m mapping, do func(ctx context.Context, userID int, store userstore.UserStore) error) error {
	query, args := `SELECT id FROM users ORDER BY id`, []any(nil)
	if shared, ok := s.stores.(interface{ StoresAccountsIn(*pgxpool.Pool) bool }); ok && shared.StoresAccountsIn(s.pool) {
		query, args = `
			SELECT DISTINCT user_id FROM (
				SELECT user_id FROM user_profile_allowed_libraries WHERE library_id IN ($1::int, $2::int)
				UNION ALL SELECT user_id FROM user_library_playback_preferences WHERE library_id = $1::int
				UNION ALL SELECT user_id FROM user_setting_values WHERE library_id = $1::int OR key = ANY($3)
				UNION ALL SELECT user_id FROM user_settings WHERE key LIKE 'section\_overrides:%'
				UNION ALL SELECT user_id FROM user_personal_collections
					WHERE concat(query_definition, source_config, display_query_definition) ~ `+definitionKeysSQL+`
			) u ORDER BY 1`, []any{m.source, m.target, librarySettings}
	}
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("listing accounts: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return fmt.Errorf("listing accounts: %w", err)
	}
	for _, id := range ids {
		store, err := s.stores.ForUser(ctx, id)
		if err != nil {
			return fmt.Errorf("opening the data of account %d: %w", id, err)
		}
		if err := do(ctx, id, store); err != nil {
			return fmt.Errorf("account %d: %w", id, err)
		}
	}
	return nil
}

// restrict takes both libraries from every profile that may see only one of
// them, and hides both for one that hid one of them. Without write, it only
// counts.
func (m mapping) restrict(ctx context.Context, store userstore.UserStore, write bool) (changes profileChanges, err error) {
	profiles, err := store.ListProfiles(ctx)
	if err != nil {
		return changes, fmt.Errorf("listing profiles: %w", err)
	}
	for _, p := range profiles {
		source, target := slices.Contains(p.AllowedLibraryIDs, m.source), slices.Contains(p.AllowedLibraryIDs, m.target)
		if source != target {
			if p.LibraryRestrictionsEnabled && source {
				changes.loseSource++
			} else if p.LibraryRestrictionsEnabled {
				changes.loseTarget++
			}
			if write {
				if err := allow(ctx, store, p, m.source, m.target); err != nil {
					return changes, err
				}
			}
		}
		hidden, err := store.GetSettingValue(ctx, userstore.SettingIdentity{Key: settingHiddenLibraries, Scope: settingscontract.ScopeProfile, ProfileID: p.ID})
		if err != nil {
			return changes, fmt.Errorf("reading the hidden libraries of profile %s: %w", p.ID, err)
		}
		if hidden == nil {
			continue
		}
		ids, _ := decode(hidden.Value).([]any)
		if source, target := m.names(ids); source != target {
			changes.hide++
			if write {
				other := m.source
				if source {
					other = m.target
				}
				if err := set(ctx, store, hidden, encode(append(ids, other))); err != nil {
					return changes, err
				}
			}
		}
	}
	return changes, nil
}

// allow takes libraries off the list of a profile. The list may become empty,
// which means none.
func allow(ctx context.Context, store userstore.UserStore, p userstore.Profile, without ...int) error {
	left := slices.DeleteFunc(slices.Clone(p.AllowedLibraryIDs), func(id int) bool { return slices.Contains(without, id) })
	if err := store.UpdateProfile(ctx, p.ID, userstore.UpdateProfileInput{AllowedLibraryIDs: &left}); err != nil {
		return fmt.Errorf("updating the libraries of profile %s: %w", p.ID, err)
	}
	return nil
}

// errChosenMeanwhile makes the caller read an account again: a person changed a
// setting between reading and writing it.
var errChosenMeanwhile = errors.New("a setting changed while the libraries were combined")

func set(ctx context.Context, store userstore.UserStore, was *userstore.SettingValue, value json.RawMessage) error {
	setter, ok := store.(userstore.SettingValueCompareAndSetter)
	if !ok {
		return errors.New("the user store cannot replace a setting")
	}
	_, err := setter.CompareAndSetSettingValue(ctx, was.SettingIdentity, value, was.Revision)
	if errors.Is(err, userstore.ErrSettingValueRevisionConflict) {
		return errChosenMeanwhile
	}
	if err != nil {
		return fmt.Errorf("updating setting %s: %w", was.Key, err)
	}
	return nil
}

// settle moves what an account's profiles chose for the source to the target.
// Where a profile chose something for both, its choice for the target stays.
// Without write, it only counts.
func (m mapping) settle(ctx context.Context, store userstore.UserStore, write bool) (changes profileChanges, err error) {
	profiles, err := store.ListProfiles(ctx)
	if err != nil {
		return changes, fmt.Errorf("listing profiles: %w", err)
	}
	for _, p := range profiles {
		if write && slices.Contains(p.AllowedLibraryIDs, m.source) {
			if err := allow(ctx, store, p, m.source); err != nil {
				return changes, err
			}
		}
		for _, step := range []func(context.Context, userstore.UserStore, string, bool) (profileChanges, error){m.playback, m.pageOverrides, m.personalCollections} {
			step, err := step(ctx, store, p.ID, write)
			if err != nil {
				return changes, fmt.Errorf("profile %s: %w", p.ID, err)
			}
			changes.add(step)
		}
	}
	step, err := m.settingValues(ctx, store, write)
	changes.add(step)
	return changes, err
}

// chosen counts a choice for the source that moves, or that goes because there
// is one for the target.
func chosen(both bool) profileChanges {
	if both {
		return profileChanges{settingsRemoved: 1}
	}
	return profileChanges{settingsMoved: 1}
}

func (m mapping) playback(ctx context.Context, store userstore.UserStore, profileID string, write bool) (changes profileChanges, err error) {
	source, err := store.GetLibraryPlaybackPreference(ctx, profileID, m.source)
	if err != nil || source == nil {
		return changes, err
	}
	target, err := store.GetLibraryPlaybackPreference(ctx, profileID, m.target)
	if err != nil {
		return changes, err
	}
	changes = chosen(target != nil)
	if !write {
		return changes, nil
	}
	if target == nil {
		source.LibraryID = m.target
		if err := store.UpsertLibraryPlaybackPreference(ctx, *source); err != nil {
			return changes, err
		}
	}
	return changes, store.DeleteLibraryPlaybackPreference(ctx, profileID, m.source)
}

// pageOverrides maps how a profile changed the home page, and appends what it
// did to the source's page to the target's.
func (m mapping) pageOverrides(ctx context.Context, store userstore.UserStore, profileID string, write bool) (changes profileChanges, err error) {
	const home, library = "home", "library"
	from, to := strconv.Itoa(m.source), strconv.Itoa(m.target)
	stored, err := store.ListSectionOverrides(ctx, profileID, home, "")
	if err != nil {
		return changes, err
	}
	if m.overrides(stored) && write {
		if err := store.SaveSectionOverrides(ctx, profileID, home, "", nil, stored); err != nil {
			return changes, err
		}
	}
	source, err := store.ListSectionOverrides(ctx, profileID, library, from)
	if err != nil {
		return changes, err
	}
	target, err := store.ListSectionOverrides(ctx, profileID, library, to)
	if err != nil {
		return changes, err
	}
	changed := m.overrides(target)
	m.overrides(source)
	for _, o := range source {
		if twin := m.sections[o.SectionID]; twin != "" {
			o.SectionID = twin
		}
		// A file keeps the ID of a change once, so the moved one gets its own. It
		// says that this one moved already, in a run that stopped here.
		o.ID += "-" + to
		if slices.ContainsFunc(target, func(t userstore.SectionOverride) bool {
			return t.ID == o.ID || o.SectionID != "" && t.SectionID == o.SectionID
		}) {
			continue
		}
		// Its place was one on the other page.
		o.LibraryID, o.Position = to, nil
		target = append(target, o)
	}
	if len(source) > 0 {
		changes.settingsMoved++
	}
	if !write || !changed && len(source) == 0 {
		return changes, nil
	}
	if err := store.SaveSectionOverrides(ctx, profileID, library, to, nil, target); err != nil {
		return changes, err
	}
	return changes, store.ResetSectionOverrides(ctx, profileID, library, from)
}

// overrides maps the definitions of a profile's rows in place.
func (m mapping) overrides(rows []userstore.SectionOverride) (changed bool) {
	for i := range rows {
		for _, config := range []*string{&rows[i].Config, &rows[i].UserConfig} {
			mapped, differs, _ := m.definition(*config)
			if differs {
				*config, changed = mapped, true
			}
		}
	}
	return changed
}

func (m mapping) personalCollections(ctx context.Context, store userstore.UserStore, profileID string, write bool) (changes profileChanges, err error) {
	collections, err := store.ListCollections(ctx, profileID)
	if err != nil {
		return changes, err
	}
	for _, c := range collections {
		if c.CreatorProfileID != profileID {
			continue // shared by another profile, which has its own turn
		}
		query, queryChanged, widened := m.definition(c.QueryDefinition)
		if widened && c.CollectionType == collectionSmart {
			changes.widened++
		}
		source, sourceChanged, _ := m.definition(c.SourceConfig)
		display, displayChanged, _ := m.definition(c.DisplayQueryDefinition)
		if !queryChanged && !sourceChanged && !displayChanged {
			continue
		}
		changes.collections++
		if !write {
			continue
		}
		update := userstore.UpdateCollectionInput{ID: c.ID, RequestProfileID: profileID}
		if queryChanged {
			update.QueryDefinition = &query
		}
		if sourceChanged {
			update.SourceConfig = &source
		}
		if displayChanged {
			update.DisplayQueryDefinition = &display
		}
		if err := store.UpdateCollection(ctx, update); err != nil {
			return changes, err
		}
	}
	return changes, nil
}

// settingValues maps the settings that name libraries, and moves the values
// that are set for the source.
func (m mapping) settingValues(ctx context.Context, store userstore.UserStore, write bool) (changes profileChanges, err error) {
	values, err := store.ListAllSettingValues(ctx)
	if err != nil {
		return changes, fmt.Errorf("listing settings: %w", err)
	}
	stored := make(map[userstore.SettingIdentity]bool, len(values))
	for _, v := range values {
		stored[v.SettingIdentity] = true
	}
	for _, v := range values {
		if v.Scope == settingscontract.ScopeProfileLibrary && v.LibraryID == m.source {
			to := v.SettingIdentity
			to.LibraryID = m.target
			changes.add(chosen(stored[to]))
			if write && !stored[to] {
				if _, err := store.UpsertSettingValue(ctx, to, v.Value); err != nil {
					return changes, fmt.Errorf("moving setting %s: %w", v.Key, err)
				}
			}
			continue
		}
		if !write || !slices.Contains(librarySettings, v.Key) {
			continue
		}
		if mapped, changed := m.setting(v.Key, v.Value); changed {
			if err := set(ctx, store, &v, mapped); err != nil {
				return changes, err
			}
		}
	}
	if write {
		if _, err := store.DeleteSettingValuesForLibrary(ctx, m.source); err != nil {
			return changes, fmt.Errorf("removing the settings of library %d: %w", m.source, err)
		}
	}
	return changes, nil
}
