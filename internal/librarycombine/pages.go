package librarycombine

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/sections"
)

const (
	collectionSmart  = "smart"
	collectionManual = "manual" // both a type and a management mode
)

// change is a stored definition as it has to be after the combine.
type change struct {
	id     string
	config string
}

// rowChanges say what happens to the rows of the home and library pages.
type rowChanges struct {
	// home rows name the source and keep their place.
	home []string
	// generated home rows were made by Silo for the source, and go.
	generated []string
	// moved rows of the source's page go to the end of the target's.
	moved []string
	// twins are rows of the source's page that the target's has too, with the
	// row that stays.
	twins map[string]string
	// configs are all the definitions that change.
	configs []change
	widened int
}

func (m mapping) planRows(ctx context.Context, q querier) (*rowChanges, error) {
	rows, err := q.Query(ctx, `
		SELECT id, scope, COALESCE(library_id, 0)::int, section_type, media_types, config::text FROM page_sections
		WHERE library_id IN ($1::int, $2::int) OR config::text ~ `+definitionKeysSQL+`
		ORDER BY position, id`, m.source, m.target)
	if err != nil {
		return nil, fmt.Errorf("reading page rows: %w", err)
	}
	type row struct {
		ID, Scope  string
		Library    int
		Type       string
		MediaTypes []string
		Config     string
	}
	stored, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		return nil, fmt.Errorf("reading page rows: %w", err)
	}
	out := &rowChanges{twins: make(map[string]string)}
	key := func(r row, config string) string { return fmt.Sprintf("%s %q %s", r.Type, r.MediaTypes, config) }
	target := make(map[string]string)
	for _, r := range stored {
		if r.Library == m.target {
			config, _, _ := m.definition(r.Config)
			target[key(r, config)] = r.ID
		}
	}
	for _, r := range stored {
		made, generated := sections.ParseGeneratedHomeLibraryRecentConfig([]byte(r.Config))
		if generated && r.Library == 0 {
			if made == m.source {
				out.generated = append(out.generated, r.ID)
			}
			continue // the target's keeps saying "in this library"
		}
		config, changed, widened := m.definition(r.Config)
		if r.Library == m.source {
			if twin := target[key(r, config)]; twin != "" {
				out.twins[r.ID] = twin
				continue
			}
			out.moved = append(out.moved, r.ID)
		}
		if widened {
			out.widened++
		}
		if changed {
			out.configs = append(out.configs, change{r.ID, config})
			if r.Library == 0 {
				out.home = append(out.home, r.ID)
			}
		}
	}
	return out, nil
}

// collectionChanges say what happens to the server's collections.
type collectionChanges struct {
	// moved are the collections shown in the source.
	moved []string
	// twins are collections that Silo keeps for each of the two libraries. The
	// source's go, and the target's take their place.
	twins   map[string]string
	queries []change
	sources []change
	keys    map[string]string
	widened int
}

func (m mapping) planCollections(ctx context.Context, q querier) (*collectionChanges, error) {
	rows, err := q.Query(ctx, `
		SELECT c.id, c.collection_type, c.management_mode, c.management_key, c.query_definition::text, c.source_config::text,
		       COALESCE((SELECT array_agg(l.library_id) FROM library_collection_libraries l WHERE l.collection_id = c.id), ARRAY[c.library_id])
		FROM library_collections c
		WHERE c.library_id IN ($1::int, $2::int)
		   OR EXISTS (SELECT 1 FROM library_collection_libraries l WHERE l.collection_id = c.id AND l.library_id IN ($1::int, $2::int))
		   OR c.management_key ~ ('library:' || $1::int || '(:|$)')
		   OR c.query_definition::text ~ `+definitionKeysSQL+` OR c.source_config::text ~ `+definitionKeysSQL+`
		ORDER BY c.id`, m.source, m.target)
	if err != nil {
		return nil, fmt.Errorf("reading collections: %w", err)
	}
	type collection struct {
		ID, Type, Mode, Key string
		Query, Source       string
		Libraries           []int
	}
	stored, err := pgx.CollectRows(rows, pgx.RowToStructByPos[collection])
	if err != nil {
		return nil, fmt.Errorf("reading collections: %w", err)
	}
	out := &collectionChanges{twins: make(map[string]string), keys: make(map[string]string)}
	managed := make(map[string]string)
	for _, c := range stored {
		if c.Mode != collectionManual && c.Key != "" {
			managed[c.Key] = c.ID
		}
	}
	for _, c := range stored {
		if key := m.managementKey(c.Key); key != c.Key {
			if twin := managed[key]; twin != "" && c.Mode != collectionManual {
				out.twins[c.ID] = twin
				continue
			}
			out.keys[c.ID] = key
		}
		source, target := slices.Contains(c.Libraries, m.source), slices.Contains(c.Libraries, m.target)
		if source {
			out.moved = append(out.moved, c.ID)
		}
		query, changed, widened := m.definition(c.Query)
		if changed {
			out.queries = append(out.queries, change{c.ID, query})
		}
		// A smart collection takes books only from the libraries it is in.
		if c.Type == collectionSmart && (widened || source != target) {
			out.widened++
		}
		if config, changed, _ := m.definition(c.Source); changed {
			out.sources = append(out.sources, change{c.ID, config})
		}
	}
	return out, nil
}
