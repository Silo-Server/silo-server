package librarycombine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// What profiles chose for a library: playback languages and other settings,
// menus, changes to its page, and personal collections. A choice for the
// target wins over one for the source. The user store in files is not covered
// (RefusedUserStore).

// mentionsSQL is true for stored JSON that may name what the combine replaces.
// $1 are the IDs of that (mapping.replaced). It only spares reading the rest.
func mentionsSQL(column string) string {
	return `EXISTS (SELECT 1 FROM unnest($1::text[]) AS gone(id) WHERE strpos(` + column + `, gone.id) > 0)`
}

func overridesKey(library int) string { return "section_overrides:library:" + strconv.Itoa(library) }

// countChoices counts the choices for the source that will move, and those that
// go because the profile chose something for the target too.
func (m mapping) countChoices(ctx context.Context, q querier) (moved, removed int, err error) {
	err = q.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE NOT target_too), count(*) FILTER (WHERE target_too) FROM (
			SELECT EXISTS (SELECT 1 FROM user_library_playback_preferences t
			               WHERE t.library_id = $2 AND t.user_id = s.user_id AND t.profile_id = s.profile_id) AS target_too
			FROM user_library_playback_preferences s WHERE s.library_id = $1
			UNION ALL
			SELECT EXISTS (SELECT 1 FROM user_setting_values t
			               WHERE t.library_id = $2 AND t.user_id = s.user_id AND t.profile_id = s.profile_id AND t.key = s.key)
			FROM user_setting_values s WHERE s.library_id = $1
			UNION ALL
			SELECT false FROM user_settings s, jsonb_array_elements(s.value::jsonb) AS page(change)
			WHERE s.key = $3 GROUP BY s.user_id, page.change->>'ProfileID') chosen`, m.source, m.target, overridesKey(m.source)).Scan(&moved, &removed)
	if err != nil {
		return 0, 0, fmt.Errorf("counting what profiles chose: %w", err)
	}
	return moved, removed, nil
}

// moveSettings maps the settings that name libraries.
func (m mapping) moveSettings(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `
		SELECT id, key, value::text FROM user_setting_values WHERE key = ANY($2) AND `+mentionsSQL("value::text")+` ORDER BY id FOR UPDATE`,
		m.replaced(), librarySettings)
	if err != nil {
		return fmt.Errorf("reading settings: %w", err)
	}
	type setting struct {
		ID         int64
		Key, Value string
	}
	settings, err := pgx.CollectRows(rows, pgx.RowToStructByPos[setting])
	if err != nil {
		return fmt.Errorf("reading settings: %w", err)
	}
	var ids []int64
	var values []string
	for _, s := range settings {
		if value, changed := m.setting(s.Key, []byte(s.Value)); changed {
			ids, values = append(ids, s.ID), append(values, string(value))
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE user_setting_values v SET value = mapped.value::jsonb, revision = revision + 1, updated_at = now()
		FROM unnest($1::bigint[], $2::text[]) AS mapped(id, value) WHERE v.id = mapped.id`, ids, values); err != nil {
		return fmt.Errorf("updating settings: %w", err)
	}
	return nil
}

// movePageChanges maps how profiles changed pages, and adds what they did to the
// source's page to the target's.
func (m mapping) movePageChanges(ctx context.Context, tx pgx.Tx) error {
	from, to := overridesKey(m.source), overridesKey(m.target)
	users, err := collect[int](ctx, tx, `
		SELECT DISTINCT user_id FROM user_settings WHERE starts_with(key, 'section_overrides:') AND (key = $2 OR `+mentionsSQL("value")+`) ORDER BY 1`,
		m.replaced(), from)
	if err != nil {
		return err
	}
	for _, user := range users {
		if err := pgstore.LockSectionOverrides(ctx, tx, user); err != nil {
			return err
		}
		//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
		rows, err := tx.Query(ctx, `SELECT key, value FROM user_settings WHERE user_id = $1 AND starts_with(key, 'section_overrides:')`, user)
		if err != nil {
			return fmt.Errorf("reading the changed pages of account %d: %w", user, err)
		}
		pages, changed := make(map[string][]userstore.SectionOverride), make(map[string]bool)
		var key, value string
		if _, err := pgx.ForEachRow(rows, []any{&key, &value}, func() error {
			var page []userstore.SectionOverride
			if json.Unmarshal([]byte(value), &page) == nil { // else the app cannot read it either
				pages[key], changed[key] = page, m.pageChanges(page)
			}
			return nil
		}); err != nil {
			return fmt.Errorf("reading the changed pages of account %d: %w", user, err)
		}
		for _, o := range pages[from] {
			changed[to] = true
			if o.SectionID != "" && slices.ContainsFunc(pages[to], func(t userstore.SectionOverride) bool {
				return t.ProfileID == o.ProfileID && t.SectionID == o.SectionID
			}) {
				continue
			}
			// Its place was one on the other page.
			o.LibraryID, o.Position = strconv.Itoa(m.target), nil
			pages[to] = append(pages[to], o)
		}
		for key := range changed {
			if key == from || !changed[key] {
				continue
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO user_settings (user_id, key, value) VALUES ($1, $2, $3) ON CONFLICT (user_id, key) DO UPDATE SET value = EXCLUDED.value`,
				user, key, string(encode(pages[key]))); err != nil {
				return fmt.Errorf("writing the changed pages of account %d: %w", user, err)
			}
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM user_settings WHERE key = $1`, from); err != nil {
		return fmt.Errorf("removing the changes to the page of library %d: %w", m.source, err)
	}
	return nil
}

// pageChanges maps the definitions of a page's changes in place.
func (m mapping) pageChanges(page []userstore.SectionOverride) (changed bool) {
	for i := range page {
		if twin := m.sections[page[i].SectionID]; twin != "" {
			page[i].SectionID, changed = twin, true
		}
		for _, config := range []*string{&page[i].Config, &page[i].UserConfig} {
			if mapped, differs, _ := m.definition(*config); differs {
				*config, changed = mapped, true
			}
		}
	}
	return changed
}

// personalCollections maps the rules and sources of personal collections, and
// returns which change. Without write, it only returns them.
func (m mapping) personalCollections(ctx context.Context, q querier, write bool) (changed []string, widened int, err error) {
	names, lock := m.concerned(), ""
	if write {
		names, lock = m.replaced(), " FOR UPDATE"
	}
	rows, err := q.Query(ctx, `
		SELECT user_id, id, collection_type, query_definition::text, source_config::text, COALESCE(display_query_definition::text, '')
		FROM user_personal_collections WHERE `+mentionsSQL("concat(query_definition, source_config, display_query_definition)")+`
		ORDER BY user_id, id`+lock, names)
	if err != nil {
		return nil, 0, fmt.Errorf("reading personal collections: %w", err)
	}
	type collection struct {
		User                           int
		ID, Type, Query, Source, Shown string
	}
	collections, err := pgx.CollectRows(rows, pgx.RowToStructByPos[collection])
	if err != nil {
		return nil, 0, fmt.Errorf("reading personal collections: %w", err)
	}
	for _, c := range collections {
		query, a, wider := m.definition(c.Query)
		source, b, _ := m.definition(c.Source)
		shown, d, _ := m.definition(c.Shown)
		if wider && c.Type == collectionSmart {
			widened++
		}
		if !a && !b && !d {
			continue
		}
		changed = append(changed, fmt.Sprintf("%d/%s", c.User, c.ID))
		if !write {
			continue
		}
		if _, err := q.Exec(ctx, `
			UPDATE user_personal_collections SET query_definition = $3, source_config = $4, display_query_definition = NULLIF($5, '')::jsonb, updated_at = now()
			WHERE user_id = $1 AND id = $2`, c.User, c.ID, query, source, shown); err != nil {
			return nil, 0, fmt.Errorf("updating personal collection %s: %w", c.ID, err)
		}
	}
	return changed, widened, nil
}
