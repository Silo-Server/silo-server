package requests

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// RebindOrphanedIntegrations points every server whose plugin installation no
// longer exists at the current installation of the same plugin, when that
// installation provides the server's request router capability. Uninstalling
// a plugin and installing it again gives it a new installation id, and
// request_integrations.installation_id has no foreign key, so without this
// the servers keep the old id: the editor finds no settings, status checks
// fail, and their live requests never settle.
//
// Servers follow their own plugin_id only: another plugin offering the same
// capability never receives a server, or its API key. The rebind advances the
// row's revision, so an editor opened on the old id saves as stale. It is
// idempotent and returns the ids of the servers it rebound.
func (r *Repository) RebindOrphanedIntegrations(ctx context.Context) ([]string, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin rebind request integrations: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockRoutingMode(ctx, tx); err != nil {
		return nil, err
	}
	rebound, err := rebindOrphanedIntegrations(ctx, tx, nil)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit rebind request integrations: %w", err)
	}
	return rebound, nil
}

// rebindOrphanedIntegrations runs the rebind for every server, or for the one
// server id names. The caller holds the routing mode lock.
func rebindOrphanedIntegrations(ctx context.Context, tx pgx.Tx, id *string) ([]string, error) {
	// Lock the orphaned servers in id order first, as a route save does with
	// FOR SHARE, so rebinding several servers cannot deadlock with it. The
	// update then touches only the servers locked here. FOR NO KEY UPDATE is
	// the lock the update takes anyway (it changes no key column), and unlike
	// FOR UPDATE it lets a target being recorded for one of these servers
	// still check its foreign key, so the two cannot deadlock either.
	rows, err := tx.Query(ctx, `
		SELECT i.id FROM request_integrations i
		WHERE i.plugin_id <> '' AND i.installation_id IS NOT NULL
			AND ($1::text IS NULL OR i.id = $1)
			AND NOT EXISTS (SELECT 1 FROM plugin_installations p WHERE p.id = i.installation_id)
		ORDER BY i.id
		FOR NO KEY UPDATE`, id)
	if err != nil {
		return nil, fmt.Errorf("lock orphaned request integrations: %w", err)
	}
	orphaned, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("lock orphaned request integrations: %w", err)
	}
	if len(orphaned) == 0 {
		return nil, nil
	}
	// Hold the installations these servers can move to. An uninstall that
	// committed after the update chose an installation, but before the
	// plugin_id trigger read it, would make the trigger record no plugin, and
	// the server would never follow a later reinstall. FOR KEY SHARE blocks
	// the uninstall's delete until this commits, but not a plugin update.
	rows, err = tx.Query(ctx, `
		SELECT p.id FROM plugin_installations p
		WHERE p.plugin_id IN (SELECT i.plugin_id FROM request_integrations i WHERE i.id = ANY($1))
		ORDER BY p.id
		FOR KEY SHARE OF p`, orphaned)
	if err != nil {
		return nil, fmt.Errorf("lock request router installations: %w", err)
	}
	installations, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("lock request router installations: %w", err)
	}
	if len(installations) == 0 {
		return nil, nil
	}
	rows, err = tx.Query(ctx, `
		WITH candidates AS (
			SELECT i.id, min(p.id) AS installation_id, count(DISTINCT p.id) AS matches
			FROM request_integrations i
			JOIN plugin_installations p ON p.plugin_id = i.plugin_id
			JOIN plugin_capabilities pc
				ON pc.plugin_installation_id = p.id
				AND pc.capability_type = 'request_router.v1'
				AND pc.capability_id = i.capability_id
			WHERE i.id = ANY($1) AND p.id = ANY($2)
				AND NOT EXISTS (SELECT 1 FROM plugin_installations p WHERE p.id = i.installation_id)
			GROUP BY i.id
		)
		UPDATE request_integrations i
		SET installation_id = c.installation_id, updated_at = now()
		FROM candidates c
		WHERE i.id = c.id AND c.matches = 1
		RETURNING i.id`, orphaned, installations)
	if err != nil {
		return nil, fmt.Errorf("rebind request integrations: %w", err)
	}
	rebound, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("rebind request integrations: %w", err)
	}
	return rebound, nil
}

// integrationUnbound reports whether no plugin installation backs the server,
// so no plugin will ever report on its live targets again. The caller rebinds
// the server first.
func integrationUnbound(ctx context.Context, tx pgx.Tx, id string) (bool, error) {
	var unbound bool
	if err := tx.QueryRow(ctx, `
		SELECT NOT EXISTS (
			SELECT 1 FROM request_integrations i
			JOIN plugin_installations p ON p.id = i.installation_id
			WHERE i.id = $1
		)`, id).Scan(&unbound); err != nil {
		return false, fmt.Errorf("check request integration installation: %w", err)
	}
	return unbound, nil
}
