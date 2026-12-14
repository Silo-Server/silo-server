package requests

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ChangePlanActivation is for coordinated offline cutovers. It neither
// rewrites rules nor migrates existing operations between protocols. The
// caller must first drain request writers, including older server versions.
func (r *Repository) ChangePlanActivation(ctx context.Context, media MediaType, enable bool, expected int64) (RoutingSettings, error) {
	if media != MediaTypeMovie && media != MediaTypeSeries {
		return RoutingSettings{}, ErrInvalidMediaType
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return RoutingSettings{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockRoutingMode(ctx, tx); err != nil {
		return RoutingSettings{}, err
	}
	cfg, err := scanRoutingSettings(tx.QueryRow(ctx, `SELECT mode, revision, updated_at, plan_movies, plan_series FROM request_routing WHERE id FOR UPDATE`))
	if err != nil {
		return RoutingSettings{}, err
	}
	if cfg.Revision != expected {
		return RoutingSettings{}, ErrStaleRevision
	}
	// The offline command reads declarations and routes without launching plugins
	// or decrypting credentials. Keep this snapshot stable until the flag commits.
	if _, err := tx.Exec(ctx, `LOCK TABLE request_routes, request_settings, request_integrations, plugin_installations, plugin_capabilities IN SHARE MODE`); err != nil {
		return RoutingSettings{}, err
	}
	if err := checkPlanChange(ctx, tx, media, cfg.Mode, enable); err != nil {
		return RoutingSettings{}, err
	}
	if media == MediaTypeMovie {
		cfg.PlanMovies = enable
	} else {
		cfg.PlanSeries = enable
	}
	updated, err := scanRoutingSettings(tx.QueryRow(ctx, `UPDATE request_routing SET plan_movies=$1,plan_series=$2,updated_at=now()
 WHERE id RETURNING mode,revision,updated_at,plan_movies,plan_series`, cfg.PlanMovies, cfg.PlanSeries))
	if err != nil {
		return RoutingSettings{}, err
	}
	return updated, tx.Commit(ctx)
}

func checkPlanChange(ctx context.Context, tx pgx.Tx, media MediaType, mode RoutingMode, enable bool) error {
	if enable {
		return checkPlanProviders(ctx, tx, media, mode)
	}
	if mode != RoutingAdvanced {
		return nil
	}
	var actions bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM request_routes WHERE enabled AND media_type=$1 AND actions <> '[]'::jsonb)`, media).Scan(&actions); err != nil {
		return err
	}
	if actions {
		return errors.New("switch to compatible routes before pausing a media type with active actions")
	}
	return nil
}

func checkPlanProviders(ctx context.Context, tx pgx.Tx, media MediaType, mode RoutingMode) error {
	rows, err := tx.Query(ctx, `SELECT i.id, i.installation_id, i.capability_id, i.plugin_config,
 coalesce(c.metadata->'request_router'->'fulfillment'->>'revision',''),
 (i.api_key_ref<>'' OR c.metadata->'request_router'->>'api_key_optional'='true') IS TRUE,
 (i.base_url<>'' OR c.metadata->'request_router'->>'base_url_optional'='true') IS TRUE
 FROM request_integrations i
 LEFT JOIN plugin_installations p ON p.id=i.installation_id AND p.enabled AND (i.plugin_id='' OR i.plugin_id=p.plugin_id)
 LEFT JOIN plugin_capabilities c ON c.plugin_installation_id=p.id AND c.capability_type='request_router.v1' AND c.capability_id=i.capability_id
 WHERE i.enabled AND (cardinality(i.supported_media_types)=0 OR $1=ANY(i.supported_media_types))
 ORDER BY i.id`, media)
	if err != nil {
		return err
	}
	defer rows.Close()
	var providers []Integration
	for rows.Next() {
		in := Integration{Enabled: true, SupportedMediaTypes: []string{string(media)}}
		var rev string
		var keyOK, urlOK bool
		if err := rows.Scan(&in.ID, &in.InstallationID, &in.CapabilityID, &in.PluginConfig, &rev, &keyOK, &urlOK); err != nil {
			return err
		}
		if rev != "1" || !keyOK || !urlOK {
			return fmt.Errorf("integration %s needs an enabled revision 1 router and its required credentials", in.ID)
		}
		providers = append(providers, in)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(providers) == 0 {
		return errors.New("no compatible enabled destination")
	}

	var force bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM request_settings WHERE id AND force_dual_quality)`).Scan(&force); err != nil {
		return err
	}
	if mode == RoutingStandard {
		layout, blocker := standardLayout(providers)
		if blocker != "" {
			return errors.New("review incompatible Standard destinations before enabling request plans")
		}
		return checkImportedRoutes(providers, standardRoutes(providers, layout, media), force)
	}
	all, err := listRoutes(ctx, tx)
	if err != nil {
		return err
	}
	var routes []Route
	for _, route := range all {
		if route.MediaType == media && route.Enabled {
			routes = append(routes, route)
		}
	}
	return checkImportedRoutes(providers, routes, force)
}

// Legacy self-routing providers could issue a second order based on the
// viewer's ceiling. Require a deliberate destination or skip before replacing
// that behavior with the provider's new default.
func checkImportedRoutes(providers []Integration, routes []Route, force bool) error {
	known := map[string]bool{}
	needsChoice := force
	for _, in := range providers {
		known[in.ID] = true
		needsChoice = needsChoice || boolConfig(in.PluginConfig, configSupports4K)
	}
	if len(routes) == 0 && len(providers) > 1 {
		return errors.New("set explicit destinations for multiple request servers")
	}
	actions := hasActions(routes)
	fallback := false
	for _, route := range routes {
		if actions != (len(route.Actions) > 0) {
			return errors.New("convert mixed legacy and action rules before enabling request plans")
		}
		if route.IsFallback {
			fallback = true
			if len(route.Actions) > 0 || route.SkipUHD || route.UHD.IntegrationID != "" {
				needsChoice = false
			}
		}
		for _, dest := range []string{route.HD.IntegrationID, route.UHD.IntegrationID} {
			if dest != "" && !known[dest] {
				return errors.New("a request route references an unavailable server")
			}
		}
		for _, a := range route.Actions {
			if !a.Skip && !known[a.IntegrationID] {
				return errors.New("a request action references an unavailable server")
			}
		}
	}
	if len(routes) > 0 && !fallback {
		return errors.New("configure the fallback route before enabling request plans")
	}
	if needsChoice {
		return errors.New("review dual acquisition and explicitly route or skip the 4K copy before enabling request plans")
	}
	return nil
}
