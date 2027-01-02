package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/pressly/goose/v3"

	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess/upgrade"
)

// liveAccessVersion sorts after the migration that adds the tables of live
// access settings.
const liveAccessVersion int64 = 20270101043000

// liveAccessMigration turns live TV allowances, collection grants and the
// access mode into live access settings, and puts the old tables aside: a
// server of the release before finds them gone, shows nobody any channel and
// so can't show one that the settings took away.
//
// Going back puts the old tables in place as they were. What was changed since
// is lost.
func liveAccessMigration() *goose.Migration {
	m := goose.NewGoMigration(liveAccessVersion, &goose.GoFunc{RunTx: convertLiveAccess}, &goose.GoFunc{RunTx: restoreAllowances})
	m.Source = fmt.Sprintf("%d_live_access_settings.go", liveAccessVersion)
	return m
}

// lockLiveAccessSQL locks everything that decides who had which channels. Each
// try waits a moment only and then lets go of what it got, so an edit that is
// running neither deadlocks with this nor leaves every read waiting behind it.
const lockLiveAccessSQL = `DO $$
DECLARE
    previous_timeout text := current_setting('lock_timeout');
    deadline timestamptz := clock_timestamp() + interval '30 seconds';
BEGIN
    LOOP
        BEGIN
            SET LOCAL lock_timeout = '100ms';
            LOCK TABLE public.%[1]s, public.%[2]s IN ACCESS EXCLUSIVE MODE;
            LOCK TABLE public.users, public.access_groups, public.user_profiles, public.tv_sources, public.tv_channels, public.tv_collections,
                public.tv_collection_channels, public.tv_collection_groups, public.tv_collection_left_out, public.tv_access_targets, public.tv_collection_allowed
                IN SHARE ROW EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
            IF clock_timestamp() >= deadline THEN
                RAISE;
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
    PERFORM set_config('lock_timeout', previous_timeout, true);
END;
$$`

const (
	allowancesTable     = "tv_access_allowances"
	grantsTable         = "tv_profile_collection_grants"
	allowancesAsideName = "tv_access_allowances_before_settings"
	grantsAsideName     = "tv_profile_collection_grants_before_settings"
)

func convertLiveAccess(ctx context.Context, tx *sql.Tx) error {
	run := func(statement string) error {
		_, err := tx.ExecContext(ctx, statement)
		return err
	}
	if err := run(fmt.Sprintf(lockLiveAccessSQL, allowancesTable, grantsTable)); err != nil {
		return fmt.Errorf("waiting for running changes to live TV access: %w", err)
	}
	if err := run(`
		CREATE TABLE public.tv_access_notice (
			only_row boolean PRIMARY KEY DEFAULT true CHECK (only_row),
			content jsonb NOT NULL,
			created_at timestamptz NOT NULL DEFAULT now(),
			dismissed_at timestamptz
		);
		-- Settings nobody decided by yet.
		DELETE FROM public.tv_access_targets;
		DELETE FROM public.tv_collection_allowed;
		UPDATE public.access_groups SET live_access = DEFAULT WHERE live_access <> 'none';
		UPDATE public.users SET live_access = NULL WHERE live_access IS NOT NULL`); err != nil {
		return err
	}
	old, err := upgrade.Load(ctx, func(ctx context.Context, statement string) (text string, err error) {
		err = tx.QueryRowContext(ctx, statement).Scan(&text)
		return text, err
	})
	if err != nil {
		return err
	}
	if err := upgrade.Store(ctx, func(ctx context.Context, statement, arg string) error {
		_, err := tx.ExecContext(ctx, statement, arg)
		return err
	}, liveaccess.Convert(old)); err != nil {
		return err
	}
	// A server without an account, and with nothing set up for Live, is being
	// installed: there is nothing to keep, and its Default Group starts as a
	// group made later does (access.GroupStore.Create). One that only has its
	// accounts removed keeps what its groups had.
	if err := run(`
		WITH fresh AS (
			UPDATE public.access_groups SET live_access = 'chosen'
			WHERE is_default AND NOT EXISTS (SELECT FROM public.users)
				AND NOT EXISTS (SELECT FROM public.tv_channels) AND NOT EXISTS (SELECT FROM public.` + allowancesTable + `)
				AND NOT EXISTS (SELECT FROM public.server_settings WHERE key = 'tv.access_mode')
			RETURNING id
		)
		INSERT INTO public.tv_access_targets (access_group_id, target) SELECT id, 'virtual' FROM fresh`); err != nil {
		return err
	}
	// An account that may have no live stream was shown no live channel. It is
	// now, and told why none plays.
	if err := run(`
		INSERT INTO public.tv_access_notice (content)
		SELECT jsonb_build_object('no_live_streams', count(*))
		FROM public.users u LEFT JOIN public.access_groups g ON g.id = u.access_group_id
		WHERE u.enabled AND u.reserved_live_streams = 0 AND COALESCE(u.conditional_live_streams, g.conditional_live_streams, -1) = 0
		HAVING count(*) > 0
		ON CONFLICT (only_row) DO UPDATE SET content = tv_access_notice.content || EXCLUDED.content`); err != nil {
		return err
	}
	return run(`
		DROP TRIGGER tv_access_allowances_to_grants ON public.` + allowancesTable + `;
		DROP TRIGGER tv_profile_collection_grants_to_allowances ON public.` + grantsTable + `;
		ALTER TABLE public.` + allowancesTable + ` RENAME TO ` + allowancesAsideName + `;
		ALTER TABLE public.` + grantsTable + ` RENAME TO ` + grantsAsideName)
}

func restoreAllowances(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(lockLiveAccessSQL, allowancesAsideName, grantsAsideName)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		-- The collections it made for a profile hold what that profile has by
		-- its allowances again.
		DELETE FROM public.tv_collections WHERE id IN (SELECT jsonb_array_elements_text(COALESCE(content -> 'collections', '[]')) FROM public.tv_access_notice);
		DROP TABLE public.tv_access_notice;
		DELETE FROM public.tv_access_targets;
		DELETE FROM public.tv_collection_allowed;
		UPDATE public.access_groups SET live_access = DEFAULT WHERE live_access <> 'none';
		UPDATE public.users SET live_access = NULL WHERE live_access IS NOT NULL;
		ALTER TABLE public.`+allowancesAsideName+` RENAME TO `+allowancesTable+`;
		ALTER TABLE public.`+grantsAsideName+` RENAME TO `+grantsTable+`;
		CREATE TRIGGER tv_profile_collection_grants_to_allowances AFTER INSERT OR UPDATE OR DELETE ON public.`+grantsTable+`
			FOR EACH ROW EXECUTE FUNCTION public.tv_grants_to_allowances();
		CREATE TRIGGER tv_access_allowances_to_grants AFTER INSERT OR UPDATE OR DELETE ON public.`+allowancesTable+`
			FOR EACH ROW EXECUTE FUNCTION public.tv_allowances_to_grants()`)
	return err
}
