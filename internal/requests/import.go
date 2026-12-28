package requests

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/requests/conditions"
)

// RouterSettings is one installation's enabled connections and the routes in
// use. Only the host sees the full rows. Callers must filter destinations
// before asking the plugin to translate them.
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
 WHERE enabled AND imported_config_id IS NULL
 AND installation_id=$1 AND plugin_id=$2 AND capability_id=$3 ORDER BY id`, installation, plugin, capability)
	if err != nil {
		return out, err
	}
	out.Connections, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Integration, error) { return r.scanIntegration(row) })
	if err != nil {
		return out, fmt.Errorf("reading connections for import: %w", err)
	}
	// Databases from before Standard mode used the routing rules.
	err = exec.QueryRow(ctx, `SELECT COALESCE((SELECT mode = 'advanced' FROM request_routing WHERE id), true)`).Scan(&out.Advanced)
	if err != nil {
		return out, fmt.Errorf("reading routing mode for import: %w", err)
	}
	if out.Advanced {
		out.Routes, err = listRoutes(ctx, exec)
	}
	return out, err
}

// Route describes a saved rule from the former built-in system.
type Route struct {
	ID         string
	MediaType  MediaType
	Position   int
	Name       string
	Enabled    bool
	IsFallback bool
	Conditions conditions.Conditions
	HD         RouteDestination
	UHD        RouteDestination
	// SkipUHD stops a matching title from getting a 4K copy at all, rather
	// than letting the 4K tier fall through to a later route.
	SkipUHD  bool
	Revision int64
}

// RouteDestination is a server and the settings a route overrides on it. An
// empty IntegrationID means the route has no destination for the tier.
type RouteDestination struct {
	IntegrationID string
	// Overrides replace keys of the server's plugin config for requests this
	// route sends, e.g. root_folder, quality_profile_id, tags, series_type.
	Overrides map[string]any
}

const routeColumns = `id, media_type, position, name, enabled, is_fallback, conditions,
	coalesce(hd_integration_id, ''), hd_overrides, coalesce(uhd_integration_id, ''), uhd_overrides,
	skip_uhd, revision`

func listRoutes(ctx context.Context, exec requestExecutor) ([]Route, error) {
	rows, err := exec.Query(ctx, `SELECT `+routeColumns+` FROM request_routes ORDER BY media_type, is_fallback, position, id`)
	if err != nil {
		return nil, fmt.Errorf("list request routes: %w", err)
	}
	return pgx.CollectRows(rows, scanRoute)
}

func scanRoute(row pgx.CollectableRow) (Route, error) {
	var route Route
	var conditions, hdOverrides, uhdOverrides []byte
	if err := row.Scan(&route.ID, &route.MediaType, &route.Position, &route.Name, &route.Enabled, &route.IsFallback,
		&conditions, &route.HD.IntegrationID, &hdOverrides, &route.UHD.IntegrationID, &uhdOverrides,
		&route.SkipUHD, &route.Revision); err != nil {
		return Route{}, fmt.Errorf("scan request route: %w", err)
	}
	if err := json.Unmarshal(conditions, &route.Conditions); err != nil {
		return Route{}, fmt.Errorf("decode route %s conditions: %w", route.ID, err)
	}
	if err := json.Unmarshal(hdOverrides, &route.HD.Overrides); err != nil {
		return Route{}, fmt.Errorf("decode route %s HD overrides: %w", route.ID, err)
	}
	if err := json.Unmarshal(uhdOverrides, &route.UHD.Overrides); err != nil {
		return Route{}, fmt.Errorf("decode route %s 4K overrides: %w", route.ID, err)
	}
	return route, nil
}
