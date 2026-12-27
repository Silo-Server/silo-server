// Package rules keeps the rules an administrator makes for a request system
// plugin. Silo decides which rules a request matches; the plugin says what a
// rule can set, and does it.
package rules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/requests/conditions"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

var (
	// ErrNotFound reports a rule that does not exist, or not for this plugin.
	ErrNotFound = errors.New("request rule not found")
	// ErrStale reports a rule that changed since it was read.
	ErrStale = errors.New("the request rule changed")
	// ErrTooMany reports a media type that has all the rules it can have.
	ErrTooMany = fmt.Errorf("a media type can have at most %d rules", contract.MaxRules)
	// ErrOrder reports an order that does not name every rule once.
	ErrOrder = errors.New("the order must list every rule of the media type once")
)

// AnyRevision saves over whatever revision a rule has.
const AnyRevision = -1

// Rule is one rule of a media type.
type Rule struct {
	ID         string
	MediaType  string
	Name       string
	Enabled    bool
	Conditions conditions.Conditions
	// Values are what the rule sets, by the plugin's field IDs.
	Values   map[string]any
	Revision int64
}

// Matching returns the enabled rules that apply to a request for a title with
// these facts, in their order.
func Matching(all []Rule, facts conditions.Facts, requester int) []Rule {
	return slices.DeleteFunc(slices.Clone(all), func(rule Rule) bool {
		return !rule.Enabled || !rule.Conditions.Matches(facts, requester)
	})
}

// Store keeps the rules in PostgreSQL.
type Store struct{ pool *pgxpool.Pool }

// NewStore builds the store.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const columns = `id, media_type, name, enabled, conditions, settings, revision`

func scan(row pgx.CollectableRow) (Rule, error) {
	var out Rule
	var narrow, values []byte
	if err := row.Scan(&out.ID, &out.MediaType, &out.Name, &out.Enabled, &narrow, &values, &out.Revision); err != nil {
		return out, err
	}
	return out, errors.Join(json.Unmarshal(narrow, &out.Conditions), json.Unmarshal(values, &out.Values))
}

// List returns the plugin's rules, by media type and in their order. An empty
// mediaType returns those of every one.
func (s *Store) List(ctx context.Context, owner requestsystem.Owner, mediaType string) ([]Rule, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+columns+` FROM request_system_rules
		WHERE plugin_id = $1 AND capability_id = $2 AND ($3 = '' OR media_type = $3)
		ORDER BY media_type, position, id`, owner.PluginID, owner.CapabilityID, mediaType)
	if err != nil {
		return nil, fmt.Errorf("reading request rules: %w", err)
	}
	out, err := pgx.CollectRows(rows, scan)
	if err != nil {
		return nil, fmt.Errorf("reading request rules: %w", err)
	}
	return out, nil
}

// Get returns one rule.
func (s *Store) Get(ctx context.Context, owner requestsystem.Owner, id string) (*Rule, error) {
	return one(ctx, s.pool, `SELECT `+columns+` FROM request_system_rules WHERE plugin_id = $1 AND capability_id = $2 AND id = $3`,
		owner.PluginID, owner.CapabilityID, id)
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func one(ctx context.Context, db querier, sql string, args ...any) (*Rule, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("reading a request rule: %w", err)
	}
	out, err := pgx.CollectExactlyOneRow(rows, scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading a request rule: %w", err)
	}
	return &out, nil
}

// lockOrder makes changes to a media type's list of rules take turns.
func lockOrder(ctx context.Context, tx pgx.Tx, owner requestsystem.Owner, mediaType string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('request_system_rules:' || $1 || ':' || $2 || ':' || $3, 0))`,
		owner.PluginID, owner.CapabilityID, mediaType); err != nil {
		return fmt.Errorf("locking request rules: %w", err)
	}
	return nil
}

// Create adds a rule after the media type's others.
func (s *Store) Create(ctx context.Context, owner requestsystem.Owner, rule Rule) (*Rule, error) {
	var out *Rule
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		out, err = create(ctx, tx, owner, rule)
		return err
	})
	return out, err
}

// Import initializes an empty rule list together with its plugin settings.
// Lock both built-in media types, including ones with no rules to copy.
func Import(ctx context.Context, tx pgx.Tx, owner requestsystem.Owner, rules []Rule) error {
	for _, media := range []string{"movie", "series"} {
		if err := lockOrder(ctx, tx, owner, media); err != nil {
			return err
		}
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM request_system_rules WHERE plugin_id=$1 AND capability_id=$2)`, owner.PluginID, owner.CapabilityID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return ErrStale
	}
	for _, rule := range rules {
		if _, err := create(ctx, tx, owner, rule); err != nil {
			return err
		}
	}
	return nil
}

func create(ctx context.Context, tx pgx.Tx, owner requestsystem.Owner, rule Rule) (*Rule, error) {
	id, err := idgen.NextID()
	if err != nil {
		return nil, err
	}
	if err := lockOrder(ctx, tx, owner, rule.MediaType); err != nil {
		return nil, err
	}
	var count, next int
	if err := tx.QueryRow(ctx, `
			SELECT count(*), coalesce(max(position) + 1, 0) FROM request_system_rules
			WHERE plugin_id = $1 AND capability_id = $2 AND media_type = $3`, owner.PluginID, owner.CapabilityID, rule.MediaType).Scan(&count, &next); err != nil {
		return nil, fmt.Errorf("counting request rules: %w", err)
	}
	if count >= contract.MaxRules {
		return nil, ErrTooMany
	}
	return one(ctx, tx, `
			INSERT INTO request_system_rules (id, plugin_id, capability_id, media_type, position, name, enabled, conditions, settings)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING `+columns,
		id, owner.PluginID, owner.CapabilityID, rule.MediaType, next, rule.Name, rule.Enabled, rule.Conditions, rule.Values)
}

// Update replaces what an administrator edits of a rule: its name, conditions,
// values and whether it is on. expected is the revision they read, or
// AnyRevision.
func (s *Store) Update(ctx context.Context, owner requestsystem.Owner, rule Rule, expected int64) (*Rule, error) {
	out, err := one(ctx, s.pool, `
		UPDATE request_system_rules SET name = $5, enabled = $6, conditions = $7, settings = $8, updated_at = now()
		WHERE plugin_id = $1 AND capability_id = $2 AND id = $3 AND ($4::bigint = -1 OR revision = $4)
		RETURNING `+columns, owner.PluginID, owner.CapabilityID, rule.ID, expected, rule.Name, rule.Enabled, rule.Conditions, rule.Values)
	if errors.Is(err, ErrNotFound) {
		return nil, s.missed(ctx, owner, rule.ID)
	}
	return out, err
}

// Delete removes a rule, under the same condition as Update.
func (s *Store) Delete(ctx context.Context, owner requestsystem.Owner, id string, expected int64) error {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM request_system_rules
		WHERE plugin_id = $1 AND capability_id = $2 AND id = $3 AND ($4::bigint = -1 OR revision = $4)`, owner.PluginID, owner.CapabilityID, id, expected)
	if err != nil {
		return fmt.Errorf("deleting a request rule: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return s.missed(ctx, owner, id)
	}
	return nil
}

// missed says why a write found no rule at the expected revision.
func (s *Store) missed(ctx context.Context, owner requestsystem.Owner, id string) error {
	if _, err := s.Get(ctx, owner, id); err != nil {
		return err
	}
	return ErrStale
}

// Reorder puts the rules of a media type in the order of ids, which names each
// of them once. A rule that keeps its place keeps its revision, so an editor
// open on it can still save.
func (s *Store) Reorder(ctx context.Context, owner requestsystem.Owner, mediaType string, ids []string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockOrder(ctx, tx, owner, mediaType); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT id FROM request_system_rules WHERE plugin_id = $1 AND capability_id = $2 AND media_type = $3
			FOR UPDATE`, owner.PluginID, owner.CapabilityID, mediaType)
		if err != nil {
			return fmt.Errorf("reading the order of request rules: %w", err)
		}
		have, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("reading the order of request rules: %w", err)
		}
		want := slices.Clone(ids)
		slices.Sort(have)
		slices.Sort(want)
		if !slices.Equal(have, want) {
			return ErrOrder
		}
		if _, err := tx.Exec(ctx, `
			UPDATE request_system_rules r SET position = o.position - 1
			FROM unnest($1::text[]) WITH ORDINALITY AS o(id, position)
			WHERE r.id = o.id AND r.position <> o.position - 1`, ids); err != nil {
			return fmt.Errorf("ordering request rules: %w", err)
		}
		return nil
	})
}
