package requests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

func (r *Repository) GetRoute(ctx context.Context, id string) (*Route, error) {
	route, err := scanRoute(r.pool.QueryRow(ctx, `SELECT `+routeColumns+` FROM request_routes WHERE id = $1`, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &route, nil
}

// SaveRouteConditional inserts or replaces a route. expected is the revision
// the editor read: zero creates, -1 overwrites whatever is there.
func (r *Repository) SaveRouteConditional(ctx context.Context, route Route, expected int64) (*Route, error) {
	conditions, _ := json.Marshal(route.Conditions)
	hdOverrides, err := json.Marshal(nonNilOverrides(route.HD.Overrides))
	if err != nil {
		return nil, err
	}
	uhdOverrides, err := json.Marshal(nonNilOverrides(route.UHD.Overrides))
	if err != nil {
		return nil, err
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if len(route.Actions) > 0 {
		if err := requireActionActivation(ctx, tx, route.MediaType); err != nil {
			return nil, err
		}
	}
	// Only a create (expected 0) or the fallback's first save may find no
	// row; a rule deleted under an editor must not come back.
	allowMissing := expected == 0 || route.IsFallback
	// Servers before the route row, the order a server save that turns
	// Advanced on takes them in.
	if err := ensureDestinationsFit(ctx, tx, route); err != nil {
		return nil, err
	}
	if err := lockRevision(ctx, tx, `SELECT revision FROM request_routes WHERE id = $1 FOR UPDATE`, []any{route.ID}, expected, allowMissing); err != nil {
		return nil, err
	}
	// A missing row cannot be locked, so two first saves of the fallback can
	// both get here; the revision predicate lets only one of them win.
	saved, err := scanRoute(tx.QueryRow(ctx, `
		INSERT INTO request_routes (id, media_type, position, name, enabled, is_fallback, conditions,
			hd_integration_id, hd_overrides, uhd_integration_id, uhd_overrides, skip_uhd,actions)
		VALUES ($1, $2, $3, $4, $5, $6, $7, nullif($8, ''), $9, nullif($10, ''), $11, $12,coalesce($14::jsonb,'[]'))
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name, enabled = EXCLUDED.enabled, conditions = EXCLUDED.conditions,
			hd_integration_id = EXCLUDED.hd_integration_id, hd_overrides = EXCLUDED.hd_overrides,
			uhd_integration_id = EXCLUDED.uhd_integration_id, uhd_overrides = EXCLUDED.uhd_overrides,
			skip_uhd = EXCLUDED.skip_uhd, actions=EXCLUDED.actions,updated_at = now()
		WHERE ($13::bigint = -1 OR request_routes.revision = $13::bigint) AND ($14 IS NOT NULL OR request_routes.actions='[]')
		RETURNING `+routeColumns,
		route.ID, route.MediaType, route.Position, route.Name, route.Enabled, route.IsFallback, conditions,
		route.HD.IntegrationID, hdOverrides, route.UHD.IntegrationID, uhdOverrides, route.SkipUHD, expected, route.Actions))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrStaleRevision
	}
	if err != nil {
		return nil, fmt.Errorf("save request route: %w", err)
	}
	return &saved, tx.Commit(ctx)
}

// Order the activation read before destination locks, as the offline
// cutover does. A pause racing this save must either observe the committed
// action or make the save fail before any action can be written.
func requireActionActivation(ctx context.Context, tx pgx.Tx, media MediaType) error {
	if err := lockRoutingMode(ctx, tx); err != nil {
		return err
	}
	cfg, err := scanRoutingSettings(tx.QueryRow(ctx, `SELECT mode, revision, updated_at, plan_movies, plan_series FROM request_routing WHERE id FOR SHARE`))
	if err != nil {
		return err
	}
	if !cfg.plansActive(media) {
		return &ValidationError{FieldErrors: map[string]string{"actions": "Enable request plans for this media type before saving actions."}}
	}
	return nil
}

// ensureDestinationsFit checks the route's servers again inside the save,
// holding their rows FOR SHARE: a change to a server's type, media types or 4K
// switch committed since validateRoute is seen here, and one still in flight
// waits for this save and then finds the route (ensureRoutesStillFit).
func ensureDestinationsFit(ctx context.Context, tx pgx.Tx, route Route) error {
	ids := make([]string, 0, 2)
	actionIDs := map[string]bool{}
	for _, a := range route.Actions {
		if !a.Skip {
			ids = append(ids, a.IntegrationID)
			actionIDs[a.IntegrationID] = true
		}
	}
	for _, id := range []string{route.HD.IntegrationID, route.UHD.IntegrationID} {
		if id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id, name, supported_media_types, plugin_config, profile_policies, plugin_id, capability_id FROM request_integrations WHERE id = ANY($1) ORDER BY id FOR SHARE`, ids)
	if err != nil {
		return fmt.Errorf("lock route servers: %w", err)
	}
	defer rows.Close()
	fields := map[string]string{}
	for rows.Next() {
		var in Integration
		var raw []byte
		if err := rows.Scan(&in.ID, &in.Name, &in.SupportedMediaTypes, &raw, &in.ProfilePolicies, &in.PluginID, &in.CapabilityID); err != nil {
			return fmt.Errorf("scan route server: %w", err)
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &in.PluginConfig); err != nil {
				return fmt.Errorf("decode route server %s config: %w", in.ID, err)
			}
		}
		if !route.profilesFit(in) {
			fields["actions"] = "Choose quality profiles permitted by the server."
		}
		if actionIDs[in.ID] && serverServes(in, route.MediaType) {
			delete(actionIDs, in.ID)
		}
		for field, uhd := range map[string]bool{fieldHD: false, fieldUHD: true} {
			dest := route.HD
			if uhd {
				dest = route.UHD
			}
			if dest.IntegrationID == in.ID {
				if msg := destinationMismatch(in, route.MediaType, uhd); msg != "" {
					fields[field+".integration_id"] = msg
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(actionIDs) > 0 {
		fields["actions"] = "The destination changed. Refresh and try again."
	}
	if len(fields) > 0 {
		return &ValidationError{FieldErrors: fields}
	}
	return nil
}

func nonNilOverrides(overrides map[string]any) map[string]any {
	if overrides == nil {
		return map[string]any{}
	}
	return overrides
}

func (r *Repository) DeleteRouteConditional(ctx context.Context, id string, expected int64) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockRevision(ctx, tx, `SELECT revision FROM request_routes WHERE id = $1 FOR UPDATE`, []any{id}, expected, false); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM request_routes WHERE id = $1 AND NOT is_fallback`, id); err != nil {
		return fmt.Errorf("delete request route: %w", err)
	}
	return tx.Commit(ctx)
}

func (r *Repository) ReorderRoutes(ctx context.Context, mediaType MediaType, ids []string) error {
	if _, err := r.pool.Exec(ctx, `
		UPDATE request_routes r SET position = o.position - 1, updated_at = now()
		FROM unnest($2::text[]) WITH ORDINALITY AS o(id, position)
		WHERE r.id = o.id AND r.media_type = $1 AND NOT r.is_fallback
	`, mediaType, ids); err != nil {
		return fmt.Errorf("reorder request routes: %w", err)
	}
	return nil
}
