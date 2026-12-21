package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Goose commits each Down separately. Check protected request data before
// removing any later migration, under the same schema lock as DownTo.
// The SQL migrations still guard each step for standalone Goose users.
// Request writers must be drained during a downgrade.
func checkRequestRollback(ctx context.Context, conn *sql.Conn, target int64) error {
	const (
		operations = 20261214002828
		identity   = 20261214002836
		activation = 20261214003202
		actions    = 20261214003758
		seasons    = 20261214005242
		retry      = 20261214005354
		choices    = 20261214110518
		versions   = 20261214122434
		profiles   = 20261214145643
		titles     = 20261214162155
	)
	if target >= titles {
		return nil
	}

	// An older installation may not have all of the columns yet. Run a
	// check only when its migration is installed and will be rolled back.
	checks := []struct {
		migrations []int64
		query      string
		reason     string
	}{
		{[]int64{titles}, `SELECT EXISTS (SELECT 1 FROM public.media_requests WHERE outcome='active' AND status<>'completed'
       GROUP BY media_type,provider,tmdb_id HAVING count(*)>1)`,
			"multiple active selections require a selection-aware server"},
		{[]int64{profiles}, `SELECT EXISTS (SELECT 1 FROM public.request_integrations WHERE profile_policies <> '{}') OR
        EXISTS (SELECT 1 FROM public.request_routes WHERE jsonb_path_exists(actions, '$[*].profile_policy'))`,
			"clear server and routing profile restrictions before downgrading"},
		{[]int64{versions}, `SELECT EXISTS (SELECT 1 FROM public.request_settings WHERE version_policy <> '{}') OR
        EXISTS (SELECT 1 FROM public.request_group_limits WHERE version_policy <> '{}') OR
        EXISTS (SELECT 1 FROM public.request_user_limits WHERE version_policy <> '{}') OR
        EXISTS (SELECT 1 FROM public.media_requests WHERE requester_choices ? 'intent') OR
        EXISTS (SELECT 1 FROM public.request_routes WHERE actions @> '[{"explicit_only":true}]')`,
			"a version-aware server is required for saved policies, routes or requests"},
		{[]int64{choices}, `SELECT EXISTS (SELECT 1 FROM public.request_integrations WHERE request_options <> '{}') OR
        EXISTS (SELECT 1 FROM public.media_requests WHERE requester_choices <> '{}')`,
			"a choice-aware server is required for saved request options"},
		{[]int64{actions, seasons, retry}, `SELECT EXISTS (SELECT 1 FROM public.request_routes WHERE actions <> '[]')`,
			"a plan-aware server is required for stored request actions"},
		{[]int64{operations, identity, activation, actions, seasons, retry}, `SELECT EXISTS (SELECT 1 FROM public.media_request_targets WHERE operation_key IS NOT NULL)`,
			"a plan-aware server is required for stored request operations"},
	}
	for _, check := range checks {
		var rollsBack bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM public.goose_db_version
           WHERE is_applied AND version_id > $1 AND version_id = ANY($2::bigint[]))`, target, check.migrations).Scan(&rollsBack); err != nil {
			return fmt.Errorf("reading applied request migrations: %w", err)
		}
		if !rollsBack {
			continue
		}
		var blocked bool
		if err := conn.QueryRowContext(ctx, check.query).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			return errors.New(check.reason)
		}
	}
	return nil
}
