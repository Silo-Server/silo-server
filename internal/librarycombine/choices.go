package librarycombine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// What profiles chose for a library: playback languages and other settings,
// menus, changes to its page, and personal collections. A choice for the
// target wins over one for the source. The user store in files is not covered
// (RefusedUserStore).

// mentionsSQL is true for stored JSON that may name what the combine replaces.
// $1 are the IDs of that (mapping.replaced). It only spares reading the rest, as
// mentions does.
func mentionsSQL(column string) string {
	return `EXISTS (SELECT 1 FROM unnest($1::text[]) AS gone(id) WHERE strpos(` + column + `, gone.id) > 0)`
}

func (m mapping) mentions(definition string) bool {
	return slices.ContainsFunc(m.replaced(), func(id string) bool { return strings.Contains(definition, id) })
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

// moveChoices maps what people chose. finishCollections and finishRows have to
// come first: r.m says after them what took the place of a collection or row.
func (r *run) moveChoices(ctx context.Context, tx pgx.Tx) error {
	if err := r.m.moveSettings(ctx, tx); err != nil {
		return err
	}
	if err := r.m.movePageChanges(ctx, tx); err != nil {
		return err
	}
	return r.m.movePersonalCollections(ctx, tx)
}

// moveSettings maps the settings that name libraries.
func (m mapping) moveSettings(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `
		SELECT id, key, value::text FROM user_setting_values WHERE key = ANY($2) AND `+mentionsSQL("value::text")+` ORDER BY id`,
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
	type page struct {
		user int
		key  string
	}
	from, to := overridesKey(m.source), overridesKey(m.target)
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := tx.Query(ctx, `
		SELECT s.user_id, s.key, s.value FROM user_settings s
		WHERE starts_with(s.key, 'section_overrides:') AND (`+mentionsSQL("s.value")+` OR s.key = $2
		   OR s.key = $3 AND EXISTS (SELECT 1 FROM user_settings o WHERE o.user_id = s.user_id AND o.key = $2))
		ORDER BY s.user_id, s.key`, m.replaced(), from, to)
	if err != nil {
		return fmt.Errorf("reading changed pages: %w", err)
	}
	pages, changed := make(map[page][]userstore.SectionOverride), make(map[page]bool)
	var stored []page // in the order of their key, which is also the fastest to write
	var at page
	var value string
	if _, err := pgx.ForEachRow(rows, []any{&at.user, &at.key, &value}, func() error {
		var changes []userstore.SectionOverride
		if json.Unmarshal([]byte(value), &changes) == nil { // else the app cannot read it either
			stored = append(stored, at)
			pages[at], changed[at] = changes, m.pageChanges(changes)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("reading changed pages: %w", err)
	}
	for _, source := range stored {
		if source.key != from {
			continue
		}
		target := page{source.user, to}
		if _, ok := pages[target]; !ok {
			stored = append(stored, target)
		}
		for _, o := range pages[source] {
			if o.SectionID != "" && slices.ContainsFunc(pages[target], func(t userstore.SectionOverride) bool {
				return t.ProfileID == o.ProfileID && t.SectionID == o.SectionID
			}) {
				continue
			}
			// Its place was one on the other page.
			o.LibraryID, o.Position = strconv.Itoa(m.target), nil
			pages[target], changed[target] = append(pages[target], o), true
		}
	}
	var users []int
	var keys, values []string
	for _, at := range stored {
		if at.key != from && changed[at] {
			users, keys, values = append(users, at.user), append(keys, at.key), append(values, string(encode(pages[at])))
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO user_settings (user_id, key, value) SELECT * FROM unnest($1::int[], $2::text[], $3::text[])
		ON CONFLICT (user_id, key) DO UPDATE SET value = EXCLUDED.value`, users, keys, values); err != nil {
		return fmt.Errorf("writing changed pages: %w", err)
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
			if !m.mentions(*config) {
				continue
			}
			if mapped, differs, _ := m.definition(*config); differs {
				*config, changed = mapped, true
			}
		}
	}
	return changed
}

// personalCollection is one with its definitions as they are after the combine.
type personalCollection struct {
	User                           int
	ID, Type, Query, Source, Shown string
}

// personalCollections returns the personal collections that change, of those
// that name one of the IDs, and how many rules will take more books.
func (m mapping) personalCollections(ctx context.Context, q querier, ids []string) (changed []personalCollection, widened int, err error) {
	rows, err := q.Query(ctx, `
		SELECT user_id, id, collection_type, query_definition::text, source_config::text, COALESCE(display_query_definition::text, '')
		FROM user_personal_collections WHERE `+mentionsSQL("concat(query_definition, source_config, display_query_definition)")+`
		ORDER BY user_id, id`, ids)
	if err != nil {
		return nil, 0, fmt.Errorf("reading personal collections: %w", err)
	}
	stored, err := pgx.CollectRows(rows, pgx.RowToStructByPos[personalCollection])
	if err != nil {
		return nil, 0, fmt.Errorf("reading personal collections: %w", err)
	}
	for _, c := range stored {
		differs := false
		for i, definition := range []*string{&c.Query, &c.Source, &c.Shown} {
			mapped, mappedDiffers, wider := m.definition(*definition)
			if i == 0 && wider && c.Type == collectionSmart {
				widened++
			}
			if mappedDiffers {
				*definition, differs = mapped, true
			}
		}
		if differs {
			changed = append(changed, c)
		}
	}
	return changed, widened, nil
}

func (m mapping) movePersonalCollections(ctx context.Context, tx pgx.Tx) error {
	changed, _, err := m.personalCollections(ctx, tx, m.replaced())
	if err != nil {
		return err
	}
	users := make([]int, len(changed))
	var columns [4][]string
	for i, c := range changed {
		users[i] = c.User
		for n, value := range []string{c.ID, c.Query, c.Source, c.Shown} {
			columns[n] = append(columns[n], value)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE user_personal_collections c SET query_definition = n.query::jsonb, source_config = n.source::jsonb,
			display_query_definition = NULLIF(n.shown, '')::jsonb, updated_at = now()
		FROM unnest($1::int[], $2::text[], $3::text[], $4::text[], $5::text[]) AS n(user_id, id, query, source, shown)
		WHERE c.user_id = n.user_id AND c.id = n.id`, users, columns[0], columns[1], columns[2], columns[3]); err != nil {
		return fmt.Errorf("updating personal collections: %w", err)
	}
	return nil
}
