package requests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// RoutingMode chooses between plugin defaults and administrator rules.
// Standard also preserves old installations with separate tier destinations.
type RoutingMode string

const (
	RoutingStandard RoutingMode = "standard"
	RoutingAdvanced RoutingMode = "advanced"
)

// RoutingSettings is the stored routing mode.
type RoutingSettings struct {
	PlanMovies, PlanSeries bool
	Mode                   RoutingMode
	Revision               int64
	UpdatedAt              time.Time
}

func (cfg RoutingSettings) plansActive(media MediaType) bool {
	return media == MediaTypeMovie && cfg.PlanMovies || media == MediaTypeSeries && cfg.PlanSeries
}

// StandardDestination is where Standard sends a media type: its one normal
// server and its one 4K server, either of which may be missing.
type StandardDestination struct {
	MediaType        MediaType
	HDIntegrationID  string
	UHDIntegrationID string
}

// RoutingOverview is the routing mode with what Standard would do: where it
// sends each media type, or why it cannot be used.
type RoutingOverview struct {
	RoutingSettings
	Standard []StandardDestination
	// StandardBlocker says why Standard cannot be used; empty when it can.
	StandardBlocker string
}

// RoutingModeStore reads and writes the routing mode. The PostgreSQL
// repository implements it.
type RoutingModeStore interface {
	GetRoutingSettings(ctx context.Context) (RoutingSettings, error)
	// UpdateRoutingModeConditional sets the mode when the revision still
	// matches expected (-1 to overwrite). Standard is refused with a
	// ValidationError when the servers do not allow it.
	UpdateRoutingModeConditional(ctx context.Context, mode RoutingMode, expected int64) (RoutingSettings, error)
}

var standardMediaTypes = []MediaType{MediaTypeMovie, MediaTypeSeries}

// Current routers declare their media types. Older tiered connections
// also choose a single media type in their saved settings.
func serverServes(in Integration, mediaType MediaType) bool {
	return integrationSupportsMediaType(in, mediaType) && serverKindMismatch(in, mediaType) == ""
}

// A provider choosing among connections must own the complete group.
// Each explicit tier can instead name its own provider.
func splitServices(hd, uhd Integration) bool {
	if !selfRouted(hd) && !selfRouted(uhd) {
		return false
	}
	return selfRouted(hd) != selfRouted(uhd) ||
		hd.InstallationID == nil || uhd.InstallationID == nil ||
		*hd.InstallationID != *uhd.InstallationID || hd.CapabilityID != uhd.CapabilityID
}

// standardLayout works out where Standard sends each media type from the
// enabled servers, and why Standard cannot be used when a media type has more
// than one normal or more than one 4K server, or its normal and 4K servers are
// different services and one of them picks its own server.
func standardLayout(integrations []Integration) ([]StandardDestination, string) {
	var out []StandardDestination
	var problems []string
	split := false
	for _, mediaType := range standardMediaTypes {
		var hd, uhd []Integration
		for _, in := range integrations {
			if !in.Enabled || !serverServes(in, mediaType) {
				continue
			}
			if is4KServer(in) {
				uhd = append(uhd, in)
			} else {
				hd = append(hd, in)
			}
		}
		noun := mediaTypePlural(mediaType)
		if len(hd) > 1 {
			problems = append(problems, fmt.Sprintf("%s can go to more than one server (%s)", capitalize(noun), serverNames(hd)))
		}
		if len(uhd) > 1 {
			problems = append(problems, fmt.Sprintf("more than one 4K server takes %s (%s)", noun, serverNames(uhd)))
		}
		if len(hd) > 1 || len(uhd) > 1 || len(hd)+len(uhd) == 0 {
			continue
		}
		if len(hd) == 1 && len(uhd) == 1 && splitServices(hd[0], uhd[0]) {
			split = true
			problems = append(problems, fmt.Sprintf("%s go to %s and their 4K versions to %s, which are different request services", noun, hd[0].Name, uhd[0].Name))
			continue
		}
		dest := StandardDestination{MediaType: mediaType}
		if len(hd) == 1 {
			dest.HDIntegrationID = hd[0].ID
		}
		if len(uhd) == 1 {
			dest.UHDIntegrationID = uhd[0].ID
		}
		out = append(out, dest)
	}
	if len(problems) > 0 {
		rule := ". Standard sends each request to one server, plus one server marked 4K"
		if split {
			rule += ", through one request service. Switch to Advanced routing to send them to different services"
		}
		return nil, capitalize(strings.Join(problems, "; ")) + rule + "."
	}
	return out, ""
}

func serverNames(servers []Integration) string {
	names := make([]string, 0, len(servers))
	for _, in := range servers {
		names = append(names, in.Name)
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// standardRouteID names the route Standard routes a media type with. It is
// not stored; targets record it as the route that sent them.
func standardRouteID(mediaType MediaType) string { return "standard-" + string(mediaType) }

// standardRouteName is how targets and the preview name Standard's route.
const standardRouteName = "Standard"

// A provider chooses its default when there are no routes. Only older
// tiered connections need the host to synthesize explicit destinations.
func standardRoutes(integrations []Integration, layout []StandardDestination, mediaType MediaType) []Route {
	for _, dest := range layout {
		if dest.MediaType != mediaType {
			continue
		}
		for _, id := range []string{dest.HDIntegrationID, dest.UHDIntegrationID} {
			for _, in := range integrations {
				if in.ID == id && selfRouted(in) {
					return nil
				}
			}
		}
		routes := []Route{{
			ID: standardRouteID(mediaType), MediaType: mediaType, Position: 1000, Name: standardRouteName,
			Enabled: true, IsFallback: true,
			HD:  RouteDestination{IntegrationID: dest.HDIntegrationID},
			UHD: RouteDestination{IntegrationID: dest.UHDIntegrationID},
		}}
		if mediaType == MediaTypeSeries {
			routes = append([]Route{{
				ID: standardRouteID(mediaType) + "-anime", MediaType: mediaType, Position: 0, Name: standardRouteName,
				Enabled: true, Conditions: RouteConditions{Anime: new(true)},
				HD: legacyAnimeDestination(dest.HDIntegrationID), UHD: legacyAnimeDestination(dest.UHDIntegrationID),
			}}, routes...)
		}
		return routes
	}
	return nil
}

// isStandardRouting reports whether routes are Standard's for the media type.
func isStandardRouting(routes []Route, mediaType MediaType) bool {
	return len(routes) > 0 && routes[len(routes)-1].ID == standardRouteID(mediaType)
}

func (s *Service) routingModeStore() (RoutingModeStore, error) {
	store, ok := s.store.(RoutingModeStore)
	if !ok {
		return nil, fmt.Errorf("request store does not support routing modes")
	}
	return store, nil
}

// GetRoutingOverview returns the routing mode and what Standard would do.
func (s *Service) GetRoutingOverview(ctx context.Context, v Viewer) (*RoutingOverview, error) {
	if !v.IsAdmin {
		return nil, ErrForbidden
	}
	store, err := s.routingModeStore()
	if err != nil {
		return nil, err
	}
	settings, err := store.GetRoutingSettings(ctx)
	if err != nil {
		return nil, err
	}
	integrations, err := s.store.ListIntegrations(ctx)
	if err != nil {
		return nil, err
	}
	layout, blocker := standardLayout(integrations)
	return &RoutingOverview{RoutingSettings: settings, Standard: layout, StandardBlocker: blocker}, nil
}

// UpdateRoutingModeConditional switches between Standard and Advanced.
func (s *Service) UpdateRoutingModeConditional(ctx context.Context, v Viewer, mode RoutingMode, expected int64) (*RoutingOverview, error) {
	if !v.IsAdmin {
		return nil, ErrForbidden
	}
	if mode != RoutingStandard && mode != RoutingAdvanced {
		return nil, fmt.Errorf("%w: invalid routing mode", ErrInvalidInput)
	}
	store, err := s.routingModeStore()
	if err != nil {
		return nil, err
	}
	if _, err := store.UpdateRoutingModeConditional(ctx, mode, expected); err != nil {
		return nil, err
	}
	return s.GetRoutingOverview(ctx, v)
}

// lockRoutingMode orders changes to the routing mode and to the servers, so a
// server added while Standard is turned on cannot leave Standard on with two
// servers of a kind.
func lockRoutingMode(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('request-routing-mode'))`)
	return err
}

func (r *Repository) GetRoutingSettings(ctx context.Context) (RoutingSettings, error) {
	return scanRoutingSettings(r.pool.QueryRow(ctx, `SELECT mode, revision, updated_at, plan_movies, plan_series FROM request_routing WHERE id`))
}

func scanRoutingSettings(row pgx.Row) (RoutingSettings, error) {
	var out RoutingSettings
	err := row.Scan(&out.Mode, &out.Revision, &out.UpdatedAt, &out.PlanMovies, &out.PlanSeries)
	if errors.Is(err, pgx.ErrNoRows) {
		// The migration inserts the row; a database without it routes with
		// the rules, as before Standard existed.
		return RoutingSettings{Mode: RoutingAdvanced}, nil
	}
	if err != nil {
		return RoutingSettings{}, fmt.Errorf("get request routing mode: %w", err)
	}
	return out, nil
}

func (r *Repository) UpdateRoutingModeConditional(ctx context.Context, mode RoutingMode, expected int64) (RoutingSettings, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return RoutingSettings{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockRoutingMode(ctx, tx); err != nil {
		return RoutingSettings{}, err
	}
	if err := lockRevision(ctx, tx, `SELECT revision FROM request_routing WHERE id FOR UPDATE`, nil, expected, true); err != nil {
		return RoutingSettings{}, err
	}
	integrations, err := r.listIntegrations(ctx, tx)
	if err != nil {
		return RoutingSettings{}, err
	}
	layout, blocker := standardLayout(integrations)
	if mode == RoutingStandard && blocker != "" {
		return RoutingSettings{}, &ValidationError{FieldErrors: map[string]string{"mode": blocker}}
	}
	current, err := scanRoutingSettings(tx.QueryRow(ctx, `SELECT mode, revision, updated_at, plan_movies, plan_series FROM request_routing WHERE id`))
	if err != nil {
		return RoutingSettings{}, err
	}
	if current.Mode == RoutingStandard && mode == RoutingAdvanced {
		if err := seedAdvancedFromStandard(ctx, tx, layout, integrations); err != nil {
			return RoutingSettings{}, err
		}
	}
	if err := checkProfileDelegation(ctx, tx, mode, integrations, layout); err != nil {
		return RoutingSettings{}, err
	}
	out, err := setRoutingMode(ctx, tx, mode)
	if err != nil {
		return RoutingSettings{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return RoutingSettings{}, err
	}
	return out, nil
}

func setRoutingMode(ctx context.Context, tx pgx.Tx, mode RoutingMode) (RoutingSettings, error) {
	// Both manual and automatic transitions can resume rules paused under
	// Standard. The caller holds lockRoutingMode through commit.
	if mode == RoutingAdvanced {
		var dormant bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM request_routes r
 WHERE r.enabled AND r.actions <> '[]'::jsonb AND NOT EXISTS (
 SELECT 1 FROM request_routing m WHERE m.id AND
 ((r.media_type='movie' AND m.plan_movies) OR (r.media_type='series' AND m.plan_series))))`).Scan(&dormant); err != nil {
			return RoutingSettings{}, err
		}
		if dormant {
			return RoutingSettings{}, &ValidationError{FormError: "Enable request plans before resuming routing actions."}
		}
	}
	return scanRoutingSettings(tx.QueryRow(ctx, `
		INSERT INTO request_routing (id, mode, updated_at) VALUES (true, $1, now())
		ON CONFLICT (id) DO UPDATE SET mode = EXCLUDED.mode, updated_at = now()
		RETURNING mode, revision, updated_at, plan_movies, plan_series`, mode))
}

// Carry each legacy destination into an empty fallback tier when the
// administrator reactivates Advanced routing. A paused rule may reference
// a server whose tier changed. Clear those references before seeding.
// A saved action list already names its destinations and takes precedence.
func seedAdvancedFromStandard(ctx context.Context, tx pgx.Tx, layout []StandardDestination, integrations []Integration) error {
	marked, unmarked := []string{}, []string{}
	for _, in := range integrations {
		switch {
		case selfRouted(in):
		case is4KServer(in):
			marked = append(marked, in.ID)
		default:
			unmarked = append(unmarked, in.ID)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE request_routes SET
			hd_integration_id = CASE WHEN hd_integration_id = ANY($1) THEN NULL ELSE hd_integration_id END,
			hd_overrides = CASE WHEN hd_integration_id = ANY($1) THEN '{}'::jsonb ELSE hd_overrides END,
			uhd_integration_id = CASE WHEN uhd_integration_id = ANY($2) THEN NULL ELSE uhd_integration_id END,
			uhd_overrides = CASE WHEN uhd_integration_id = ANY($2) THEN '{}'::jsonb ELSE uhd_overrides END
		WHERE hd_integration_id = ANY($1) OR uhd_integration_id = ANY($2)`, marked, unmarked); err != nil {
		return fmt.Errorf("clear routes to servers that changed tier: %w", err)
	}
	usable := func(id string, mediaType MediaType, fourK bool) *string {
		for _, in := range integrations {
			if in.ID != id {
				continue
			}
			if !selfRouted(in) && in.Enabled && serverServes(in, mediaType) && is4KServer(in) == fourK {
				return &id
			}
			return nil
		}
		return nil
	}
	for _, dest := range layout {
		hd := usable(dest.HDIntegrationID, dest.MediaType, false)
		uhd := usable(dest.UHDIntegrationID, dest.MediaType, true)
		if hd == nil && uhd == nil {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO request_routes (id, media_type, position, name, is_fallback, hd_integration_id, uhd_integration_id)
			VALUES ($1, $2, 1000, $3, true, $4, $5)
			ON CONFLICT (id) DO UPDATE SET
				hd_integration_id = coalesce(request_routes.hd_integration_id, EXCLUDED.hd_integration_id),
				uhd_integration_id = coalesce(request_routes.uhd_integration_id, EXCLUDED.uhd_integration_id)
			WHERE request_routes.actions = '[]'::jsonb AND (
				request_routes.hd_integration_id IS NULL
				OR (request_routes.uhd_integration_id IS NULL AND EXCLUDED.uhd_integration_id IS NOT NULL AND NOT request_routes.skip_uhd))`,
			FallbackRouteID(dest.MediaType), dest.MediaType, fallbackRouteName, hd, uhd); err != nil {
			return fmt.Errorf("carry standard routing into everything else: %w", err)
		}
	}
	return nil
}

// standardBeforeSave reads, in a transaction that is about to add or change a
// server, whether Standard is on and where it sends requests. Pass the result
// to finishServerRouting after the save.
func (r *Repository) standardBeforeSave(ctx context.Context, tx pgx.Tx) (layout []StandardDestination, settings RoutingSettings, err error) {
	if err := lockRoutingMode(ctx, tx); err != nil {
		return nil, RoutingSettings{}, err
	}
	current, err := scanRoutingSettings(tx.QueryRow(ctx, `SELECT mode, revision, updated_at, plan_movies, plan_series FROM request_routing WHERE id FOR UPDATE`))
	if err != nil || current.Mode != RoutingStandard {
		return nil, current, err
	}
	integrations, err := r.listIntegrations(ctx, tx)
	if err != nil {
		return nil, current, err
	}
	layout, _ = standardLayout(integrations)
	return layout, current, nil
}

// ensureRoutesStillFit refuses, under the routing-mode lock taken by
// standardBeforeSave and the server's row lock, a server update that leaves a
// route sending it requests it would no longer take: the other media type, or
// under Advanced the other version. The service checks the same before the
// save; this catches a route saved, or Advanced turned on, in between.
func ensureRoutesStillFit(ctx context.Context, tx pgx.Tx, in Integration, cfg RoutingSettings) error {
	var raw []byte
	var stored Integration
	// FOR UPDATE before reading the routes: a route save holds its servers
	// FOR SHARE (ensureDestinationsFit), so one in flight commits first and
	// its route is read below.
	// Match the installation binding trigger. The editor cannot supply the
	// owner, and an unchanged orphan keeps its original plugin ID.
	err := tx.QueryRow(ctx, `
		SELECT plugin_config, profile_policies, plugin_id, capability_id,
			CASE WHEN installation_id IS NOT DISTINCT FROM $2 THEN plugin_id
			     ELSE coalesce((SELECT plugin_id FROM plugin_installations WHERE id = $2), '') END
		FROM request_integrations WHERE id = $1 FOR UPDATE`, in.ID, in.InstallationID).
		Scan(&raw, &stored.ProfilePolicies, &stored.PluginID, &stored.CapabilityID, &in.PluginID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read request integration %s: %w", in.ID, err)
	}
	if err := cfg.validateProfileActivation(in.ProfilePolicies, stored.ProfilePolicies); err != nil {
		return err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &stored.PluginConfig); err != nil {
			return fmt.Errorf("decode request integration %s config: %w", in.ID, err)
		}
	}
	routes, err := listRoutes(ctx, tx)
	if err != nil {
		return err
	}
	fields := routeKindConflicts(in, routes)
	if cfg.Mode != RoutingStandard && legacyTierChanged(stored, in) {
		if msg := tierConflict(in, routes); msg != "" {
			fields[legacyTierField(in)] = msg
		}
	}
	if len(fields) > 0 {
		return &ValidationError{FieldErrors: fields}
	}
	return nil
}

// finishServerRouting turns Advanced on when a saved server leaves a media
// type with two servers of a kind, and gives Everything else the servers
// Standard was using before, so requests keep going where they went. It
// refuses the save when that cannot be kept for a plugin that routes itself.
func (r *Repository) finishServerRouting(ctx context.Context, tx pgx.Tx, before []StandardDestination, mode RoutingMode, created *Integration) error {
	integrations, err := r.listIntegrations(ctx, tx)
	if err != nil {
		return err
	}
	if created != nil {
		if err := defaultFirstServer(ctx, tx, *created, integrations); err != nil {
			return err
		}
	}
	layout, blocker := standardLayout(integrations)
	if mode == RoutingStandard && blocker != "" {
		if err := seedAdvancedFromStandard(ctx, tx, before, integrations); err != nil {
			return err
		}
		if err := ensureSelfRoutedOwnerKept(ctx, tx, before, integrations); err != nil {
			return err
		}
		if _, err := setRoutingMode(ctx, tx, RoutingAdvanced); err != nil {
			return fmt.Errorf("turn advanced routing on: %w", err)
		}
		mode = RoutingAdvanced
	}
	return checkProfileDelegation(ctx, tx, mode, integrations, layout)
}

// Delegation lets a plugin choose between connections. The host cannot
// apply a profile ID until it knows the connection, so reject this combination
// while the routing lock still covers both the mode and the server list.
func checkProfileDelegation(ctx context.Context, tx pgx.Tx, mode RoutingMode, integrations []Integration, layout []StandardDestination) error {
	for _, media := range standardMediaTypes {
		count := 0
		restricted := false
		for _, in := range integrations {
			if !eligibleRouterConnection(in, media) {
				continue
			}
			count++
			restricted = restricted || in.restrictedProfiles(media)
		}
		if count < 2 || !restricted {
			continue
		}
		routed := len(standardRoutes(integrations, layout, media)) > 0
		if mode == RoutingAdvanced {
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM request_routes WHERE media_type=$1 AND enabled)`, media).Scan(&routed); err != nil {
				return err
			}
		}
		if !routed {
			return &ValidationError{FormError: "Choose an explicit destination for " + mediaTypePlural(media) + " in Advanced routing before restricting quality profiles across multiple servers."}
		}
	}
	return nil
}

// When a server edit enables Advanced routing, a second provider cannot
// silently take over a previously delegated media type. The administrator
// must choose its destination first.
func ensureSelfRoutedOwnerKept(ctx context.Context, tx pgx.Tx, before []StandardDestination, integrations []Integration) error {
	type service struct {
		installation int
		capability   string
	}
	for _, dest := range before {
		owners := map[service]bool{}
		var ownerNames []string
		delegated := false
		for _, in := range integrations {
			if in.ID != dest.HDIntegrationID && in.ID != dest.UHDIntegrationID || in.InstallationID == nil {
				continue
			}
			if selfRouted(in) {
				delegated = true
			}
			owners[service{*in.InstallationID, in.CapabilityID}] = true
			ownerNames = append(ownerNames, in.Name)
		}
		if !delegated {
			continue
		}
		var routed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM request_routes WHERE media_type = $1)`, dest.MediaType).Scan(&routed); err != nil {
			return fmt.Errorf("check routing rules: %w", err)
		}
		if routed {
			continue
		}
		var rivals []Integration
		for _, in := range integrations {
			if eligibleRouterConnection(in, dest.MediaType) && !owners[service{*in.InstallationID, in.CapabilityID}] {
				rivals = append(rivals, in)
			}
		}
		if len(rivals) == 0 {
			continue
		}
		slices.Sort(ownerNames)
		noun := mediaTypePlural(dest.MediaType)
		return &ValidationError{FormError: fmt.Sprintf(
			"%s go to %s, which picks their server itself. With %s also taking %s, no routing rule would say which one gets them. Switch to Advanced routing and set Everything else for %s first.",
			capitalize(noun), strings.Join(ownerNames, ", "), serverNames(rivals), noun, noun)}
	}
	return nil
}
