package requests

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// RouterSettings is one installation's enabled connections and the routes in
// use. Only the host sees the full rows. Callers must filter destinations
// before asking the router to translate them.
type RouterSettings struct {
	Connections []Integration
	Advanced    bool
	Routes      []Route
}

// RouterSettings reads the saved key only for connections of the named router.
// During the final save, read again within the transaction to catch edits made
// while the plugin was checking the proposed settings.
func (r *Repository) RouterSettings(ctx context.Context, tx pgx.Tx, installation int, plugin, capability string) (RouterSettings, error) {
	var exec requestExecutor = r.pool
	if tx != nil {
		exec = tx
	}
	var out RouterSettings
	rows, err := exec.Query(ctx, `SELECT `+integrationColumns+` FROM request_integrations
 WHERE enabled AND installation_id=$1 AND plugin_id=$2 AND capability_id=$3 ORDER BY id`, installation, plugin, capability)
	if err != nil {
		return out, err
	}
	out.Connections, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Integration, error) { return r.scanIntegration(row) })
	if err != nil {
		return out, fmt.Errorf("reading connections for import: %w", err)
	}
	mode, err := scanRoutingSettings(exec.QueryRow(ctx, `SELECT mode, revision, updated_at FROM request_routing WHERE id`))
	if err != nil {
		return out, err
	}
	out.Advanced = mode.Mode == RoutingAdvanced
	if out.Advanced {
		out.Routes, err = listRoutes(ctx, exec)
	}
	return out, err
}
