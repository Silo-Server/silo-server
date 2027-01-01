package backup

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// stricterFlag is a security, access, sharing, or outbound switch inside a
// table a full restore otherwise restores as the backup has it. The restore
// keeps the stricter of the backup's and the live server's value, so it
// never turns back on what an admin, or a user, turned off since the
// backup: a disabled account or provider, a narrowed permission, a child
// profile, an unshared collection, a paused integration.
type stricterFlag struct {
	table, column string
	// stricter is the value that wins: false for a switch that grants or
	// sends something, true for one that requires or restricts.
	stricter bool
	// id is the SQL expression, over a row, that identifies it (t.id
	// when empty), and key one that names it besides: a restored row is the
	// live one only when both match. The carry runs only for the deployment
	// the backup came from, where the ids are the same rows.
	id, key string
	// scope limits the live rows that apply; everyRow for all.
	scope string
	// describe names a kept row in the restore's output.
	describe string
	// absentOff also sets the stricter value on a restored row the live
	// server no longer has (removed after the backup), described by
	// describeAbsent: it comes back, but never switched on. It is set for
	// every flag whose stricter value is off, unless rollsBack says why
	// such a row comes back as it was.
	absentOff      bool
	describeAbsent string
	rollsBack      string
	// addMissing is the column's definition, for a restriction added after
	// backups were taken. A backup without the column gets it added when a
	// live row holds the stricter value, so the live restriction is kept
	// rather than lifted by the column's default. Only a column whose
	// migration adds it with ADD COLUMN IF NOT EXISTS may set it: that
	// migration then runs over the restored database without failing.
	addMissing string
}

// whyAccountsRollBack is why account switches roll back with the account:
// a full restore returns every account as the backup has it, one deleted
// since included, and says so before the swap (AccountRollback).
const whyAccountsRollBack = "accounts roll back whole, as the restore reports before the swap"

// columnEnabled is the switch column most flagged tables name.
const columnEnabled = "enabled"

// columnDialogueProcessing is the library switch that lets the library's
// subtitle text go to the server's text provider.
const columnDialogueProcessing = "dialogue_processing_enabled"

// Tables more than one flag names.
const (
	tableLibraries           = "media_folders"
	tablePersonalCollections = "user_personal_collections"
)

// The keys a row is matched by. An account is matched by its name and when
// it was created, as sameAccount matches one: a live account created since
// the backup can hold an id, and even a name, that another account has in
// the backup. The time is written in UTC, so neither session's time zone
// changes it.
const (
	accountKey = `lower(coalesce(t.username, t.email, '')) || ' ' || to_char(t.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.US')`
	pluginKey  = `t.plugin_id`
	noKey      = `''`
	profileKey = `t.user_id::text`
)

// flag builds a stricterFlag matched by id alone (a same-deployment carry),
// described by what plus the row's id.
func flag(table, column string, stricter bool, what string) stricterFlag {
	return stricterFlag{table: table, column: column, stricter: stricter, key: noKey, scope: everyRow,
		describe: fmt.Sprintf(`format('%s %%s kept as this server has it (%s)', t.id)`, what, column)}
}

// stricterFlags are the switches the restore keeps at their stricter value.
// TestEveryTableIsClassifiedDB requires each to be a boolean column of a
// table the restore otherwise restores as the backup has it, and every
// other boolean column of such a table to be in restoredFlagColumns with
// the reason it is not one. Switches in credential tables come from the
// live server already (secretTables).
var stricterFlags = func() []stricterFlag {
	flags := []stricterFlag{
		{table: tableUsers, column: columnEnabled, stricter: false, key: accountKey, scope: everyRow,
			describe: `format('account %s kept disabled', t.username)`, rollsBack: whyAccountsRollBack},
		{table: tableUsers, column: "break_glass", stricter: false, key: accountKey, scope: everyRow,
			describe: `format('account %s kept without break-glass sign-in', t.username)`, rollsBack: whyAccountsRollBack},
		{table: tableUsers, column: "local_password_login_enabled", stricter: false, key: accountKey, scope: everyRow,
			describe: `format('account %s kept without password sign-in', t.username)`, rollsBack: whyAccountsRollBack},
		{table: tableUsers, column: "password_change_required", stricter: true, key: accountKey, scope: everyRow,
			describe: `format('account %s still must change its password', t.username)`},
		// An account an administrator pinned since the backup keeps the pin,
		// so turning a sign-in provider's group rules back on after the
		// restore doesn't move it.
		{table: tableUsers, column: "access_group_pinned", stricter: true, key: accountKey, scope: everyRow,
			describe: `format('account %s keeps the access group an administrator set', t.username)`},
		// Plugins run as the server: one an admin turned off stays off (its
		// carried sign-in links then sign no one in), and one removed since
		// the backup comes back off. Nothing a restore does turns one on.
		{table: "plugin_installations", column: columnEnabled, stricter: false, key: pluginKey, scope: everyRow,
			describe: `format('plugin %s kept off', t.plugin_id)`, absentOff: true,
			describeAbsent: `format('plugin %s restored off: removed after the backup', t.plugin_id)`},
		{table: "plugin_task_bindings", column: columnEnabled, stricter: false, key: `t.plugin_installation_id::text || ':' || t.capability_id`, scope: everyRow,
			describe: `format('plugin task %s kept off', t.capability_id)`},
		// A plugin catalog an admin turned off stays off, and one removed
		// since comes back off, so nothing installs or updates from it.
		// A library an admin turned off since stays hidden, and one deleted
		// since comes back disabled, for an admin to turn on deliberately:
		// an account with every library would otherwise see it at once.
		{table: tableLibraries, column: columnEnabled, stricter: false, key: noKey, scope: everyRow,
			describe: `format('library %s kept disabled', t.name)`, absentOff: true,
			describeAbsent: `format('library %s restored disabled: removed after the backup', t.name)`},
		// A library sends its subtitle text to the text provider when this is
		// on: one an admin turned off since stays off.
		{table: tableLibraries, column: columnDialogueProcessing, stricter: false, key: noKey, scope: everyRow,
			describe: `format('library %s kept without dialogue processing', t.name)`},
		// Autoscan accepts webhooks with a carried token: off, globally or
		// for one source, stays off.
		{table: "autoscan_settings", column: columnEnabled, stricter: false, key: noKey, scope: everyRow,
			describe: `'autoscan kept off'`},
		flag("autoscan_sources", columnEnabled, false, "autoscan source"),
		// Outbound integrations, with credentials restored beside them.
		flag("history_import_sources", columnEnabled, false, "history import source"),
		flag("request_integrations", columnEnabled, false, "request integration"),
		flag("request_system_settings", "share_requester_email", false, "requester email sharing"),
		flag("issue_tracker_connections", columnEnabled, false, "issue tracker connection"),
		flag("issue_tracker_connections", "match_by_email", false, "issue tracker email matching"),
		flag("issue_tracker_connections", "relay_comments", false, "issue tracker comment sharing"),
		flag("issue_tracker_connections", "show_tracker_messages", false, "issue tracker messages shown to reporters"),
		flag("request_routes", columnEnabled, false, "request route"),
		{table: "subtitle_provider_config", column: columnEnabled, stricter: false, id: "t.provider_name", key: noKey, scope: everyRow,
			describe: `format('subtitle provider %s kept off', t.provider_name)`},
		{table: "marker_provider_config", column: "contribute_enabled", stricter: false, id: "t.provider", key: noKey, scope: everyRow,
			describe: `format('marker sharing with %s kept off', t.provider)`},
		{table: "marker_provider_config", column: "contribute_auto_local", stricter: false, id: "t.provider", key: noKey, scope: everyRow,
			describe: `format('automatic marker sharing with %s kept off', t.provider)`},
		// What users may ask the server to request from the request apps.
		flag("request_settings", "requests_enabled", false, "requests"),
		flag("request_settings", "global_auto_approval_enabled", false, "requests"),
		flag("request_settings", "watchlist_requests", false, "requests"),
		// What users may report.
		flag("issue_settings", columnEnabled, false, "issue reporting"),
		// A child profile, and a profile's restrictions, never loosen.
		{table: tableUserProfiles, column: "is_child", stricter: true, key: profileKey, scope: everyRow,
			describe: `format('profile %s kept a child profile', t.name)`},
		{table: tableUserProfiles, column: "library_restrictions_enabled", stricter: true, key: profileKey, scope: everyRow,
			describe: `format('profile %s kept its library restriction', t.name)`},
		{table: tableUserProfiles, column: "require_advisory_age", stricter: true, key: profileKey, scope: everyRow,
			describe: `format('profile %s kept its advisory-age requirement', t.name)`},
		{table: tableUserProfiles, column: "requests_blocked", stricter: true, key: profileKey, scope: everyRow,
			describe:   `format('profile %s kept its block from requests', t.name)`,
			addMissing: "boolean NOT NULL DEFAULT false"},
		// A host who revoked guest seeking keeps control after a restore.
		{table: "watch_party_host_options", column: "guests_can_seek", stricter: false,
			id: `t.user_id::text || ':' || t.profile_id`, key: noKey, scope: everyRow,
			describe: `format('guest seeking for profile %s kept off', t.profile_id)`},
		// A collection its owner stopped sharing stays private, and one
		// deleted since comes back unshared.
		{table: tablePersonalCollections, column: "is_shared", stricter: false, key: noKey, scope: everyRow,
			describe: `format('personal collection %s kept unshared', t.id)`, absentOff: true,
			describeAbsent: `format('personal collection %s restored unshared: removed after the backup', t.id)`},
		{table: tablePersonalCollections, column: "include_in_server_collections", stricter: false, key: noKey, scope: everyRow,
			describe: `format('personal collection %s kept out of server collections', t.id)`, absentOff: true,
			describeAbsent: `format('personal collection %s restored out of server collections: removed after the backup', t.id)`},
	}
	// Per-account and per-group permissions never widen.
	for _, column := range []string{"download_allowed", "download_transcode_allowed", "transcode_allowed", "audio_transcode_allowed", "requests_allowed"} {
		what := strings.ReplaceAll(column, "_", " ")
		flags = append(flags,
			stricterFlag{table: tableUsers, column: column, stricter: false, key: accountKey, scope: everyRow,
				describe: fmt.Sprintf(`format('account %%s kept without %s', t.username)`, what), rollsBack: whyAccountsRollBack},
			stricterFlag{table: "access_groups", column: column, stricter: false, key: `t.name`, scope: everyRow,
				describe: fmt.Sprintf(`format('access group %%s kept without %s', t.name)`, what)})
	}
	// A profile that turned a notification off keeps it off.
	for _, column := range []string{columnEnabled, "notify_next_up"} {
		flags = append(flags, stricterFlag{table: "notification_preferences", column: column, stricter: false,
			id: `t.user_id::text || ':' || t.profile_id`, key: noKey, scope: everyRow,
			describe: fmt.Sprintf(`format('notifications of profile %%s kept off (%s)', t.profile_id)`, column)})
	}
	// A row removed since the backup comes back with an off switch off,
	// never on, unless the flag says why it rolls back as it was.
	for i := range flags {
		f := &flags[i]
		if f.stricter || f.rollsBack != "" {
			continue
		}
		f.absentOff = true
		if f.describeAbsent == "" {
			f.describeAbsent = fmt.Sprintf(`format('%s %%s restored with %s off: removed after the backup', %s)`, f.table, f.column, f.idOf())
		}
	}
	return flags
}()

// Reasons a boolean column is restored as the backup has it.
const (
	whyFacts      = "facts about media or a file"
	whyHistory    = "history and progress"
	whyQueue      = "work queue state"
	whyPlayback   = "a profile's playback preference"
	whyProcessing = "how a library is processed"
	whyShown      = "presentation"
	whyKey        = "the singleton's key"
	whyDerived    = "derived, and recomputed"
	whyMigration  = "a migration's record"
	whyRouting    = "routing between request apps the integration switches gate"
)

// restoredFlagColumns are the boolean columns of restored tables that are
// not stricterFlags, each with why the backup's value is the one to keep.
var restoredFlagColumns = map[string]string{
	"access_groups.is_default":                                "which group new accounts join; the invitation carry compares the policy it grants",
	"admin_playback_history.compat_origin":                    whyHistory,
	"admin_playback_history.completed":                        whyHistory,
	"admin_playback_history.history_removed":                  whyHistory,
	"admin_playback_history.measured":                         whyHistory,
	"admin_playback_history.route_facts_recorded":             whyHistory,
	"autoscan_settings.id":                                    whyKey,
	"custom_overlays.default_enabled":                         whyShown,
	"download_artifacts.progress_unavailable":                 whyFacts,
	"download_artifacts.tone_map_dv_bl_compat_id_present":     whyFacts,
	"download_artifacts.tone_map_dv_bl_present":               whyFacts,
	"download_artifacts.tone_map_dv_config_present":           whyFacts,
	"download_artifacts.tone_map_dv_rpu_present":              whyFacts,
	"download_artifacts.tone_map_preflight_required":          whyFacts,
	"download_subscriptions.active":                           "a user's own automatic downloads to their own devices",
	"download_subscriptions.delete_watched":                   "a user's own download preference",
	"downloaded_subtitles.hearing_impaired":                   whyFacts,
	"ebook_enrichment_state.requeue_requested":                whyQueue,
	"embedded_subtitle_tracks.has_override_tags":              whyFacts,
	"episode_catalog_entries.file_sort_override":              whyFacts,
	"episode_catalog_entries.has_dolby_vision":                whyFacts,
	"episode_catalog_entries.has_hdr":                         whyFacts,
	"episode_catalog_entries.has_non_dolby_vision":            whyFacts,
	"episode_catalog_entries.has_non_hdr":                     whyFacts,
	"episodes.unlisted":                                       whyFacts,
	"item_videos.is_official":                                 whyFacts,
	"library_collections.featured":                            whyShown,
	"library_collections.hide_watched":                        whyShown,
	"library_collections.poster_auto_generated":               whyShown,
	"library_collections.poster_from_template":                whyShown,
	"library_provider_chains.enabled":                         "orders metadata providers; each provider's plugin switch and credentials gate it",
	"local_metadata_default_on_chain_backup.enabled":          whyMigration,
	"local_metadata_default_on_chain_backup.up_enabled":       whyMigration,
	"marker_contributions.claim_active":                       whyQueue,
	"marker_provider_config.fetch_enabled":                    "fetching markers sends nothing of the server's",
	"media_files.hdr":                                         whyFacts,
	"media_files.multiple_pps":                                whyFacts,
	"media_folders.allow_empty_cleanup_once":                  "a one-shot scan instruction",
	"media_folders.auto_translate_metadata":                   whyProcessing,
	"media_folders.box_sets_enabled":                          whyShown,
	"media_folders.box_sets_in_search":                        whyShown,
	"media_folders.chapter_thumbnails_enabled":                whyProcessing,
	"media_folders.intro_detection_enabled":                   whyProcessing,
	"media_folders.realtime_monitoring":                       whyProcessing,
	"media_folders.trickplay_enabled":                         whyProcessing,
	"media_folders.trickplay_generate":                        whyProcessing,
	"media_group_locations.is_primary":                        whyFacts,
	"media_items.episode_metadata_incomplete":                 whyFacts,
	"media_request_targets.is_anime":                          whyFacts,
	"media_requests.is_anime":                                 whyFacts,
	"movie_match_queue.lease_forced_rerun":                    whyQueue,
	"movie_match_queue.rerun_requested":                       whyQueue,
	"page_sections.enabled":                                   whyShown,
	"page_sections.featured":                                  whyShown,
	"page_sections.web_only":                                  whyShown,
	"playback_start_refusals.settings_dependent":              whyHistory,
	"playback_plan_outcomes.failed":                           whyHistory,
	"playback_plan_outcomes.first_frame":                      whyHistory,
	"playback_plan_outcomes.route_conflict":                   whyHistory,
	"profile_series_interest.next_up_candidate":               whyDerived,
	"profile_set_edits.replaced_owner":                        "a record that the person ended an owner's override; it grants nothing",
	"request_routes.is_fallback":                              whyRouting,
	"request_routes.skip_uhd":                                 whyRouting,
	"request_routing.id":                                      whyKey,
	"request_settings.force_dual_quality":                     "what a request asks for, not whether one may be made",
	"request_settings.id":                                     whyKey,
	"request_system_settings.id":                              whyKey,
	"request_system_settings.ready":                           "what the plugin last said of itself; it is asked again at start",
	"request_system_usage.withdrawn":                          "part of what already counts against a request limit",
	"issue_settings.id":                                       whyKey,
	"issue_tracker_connections.last_check_ok":                 "the last connection test's result",
	"issue_tracker_connections.relays_messages":               "what the tracker's plugin last declared",
	"media_issues.tracker_generation_rebase":                  "set by a restore so status changes wait for the tracker's newer ones",
	"media_issues.tracker_create_attempted":                   "whether a tracker may hold a copy, which keeps the issue from being dropped",
	"media_issues.filing_held":                                "whether the tracker held the last create for an administrator's check",
	"series_root_match_queue.lease_forced_rerun":              whyQueue,
	"series_root_match_queue.rerun_requested":                 whyQueue,
	"tv_channels.enabled":                                     "a scheduled channel plays library files, and library, rating and title policy decide each play",
	"tv_channels.present":                                     "whether the source still lists the channel",
	"tv_collections.default_visible":                          "whether a collection is listed for a profile by default; it grants nothing: a child profile needs a grant (profileLimits.looserThan compares those) and library policy decides each scheduled slot",
	"tv_sources.changes_heavily":                              "a source's refresh setting: whether a refresh that shrinks it is applied, not held; it reaches nothing and grants nothing",
	"tv_sources.infer_program_kinds":                          "whether guides name a kind the guide data does not state; it colors a guide, reaches nothing and grants nothing",
	"tv_sources.enabled":                                      "the built-in scheduled source connects nowhere; a live source connects only to the address the live server holds for it, and one the live server lacks is restored turned off (secretTables)",
	"tv_epg_sources.enabled":                                  "a guide source fetches only from the address the live server holds for it, and one the live server lacks is restored turned off (secretTables)",
	"tv_channels.name_overridden":                             "whether an administrator named the channel; it decides what a source refresh writes, not who may watch",
	"tv_channels.number_overridden":                           "whether an administrator numbered the channel; it decides what a source refresh writes, not who may watch",
	"tv_home_rows.enabled":                                    "whether a profile shows its own On Now row; it grants nothing, the channels in it are filtered by the profile's live TV access on every read",
	"tv_home_row_choices.hidden":                              "whether a profile hides an administrator's On Now row; it grants nothing",
	"tv_home_row_choices.placed":                              "whether a profile moved an administrator's On Now row; it grants nothing",
	"user_downloads.transcoded":                               whyFacts,
	"user_library_playback_preferences.show_forced_subtitles": whyPlayback,
	"user_login_identifiers.legacy_duplicate":                 whyMigration,
	"user_personal_collections.native":                        "a collection's origin",
	"user_profiles.auto_play_next_preview":                    whyPlayback,
	"user_profiles.auto_skip_credits":                         whyPlayback,
	"user_profiles.auto_skip_intro":                           whyPlayback,
	"user_profiles.auto_skip_recap":                           whyPlayback,
	"user_profiles.is_primary":                                "the household parent; exactly one per account",
	"user_profiles.remove_watched_from_watchlist":             "a watchlist preference",
	"user_profiles.show_forced_subtitles":                     whyPlayback,
	"user_series_playback_preferences.hdr":                    whyPlayback,
	"user_subtitle_preferences.show_forced_subtitles":         whyPlayback,
	"user_watch_history.completed":                            whyHistory,
	"user_watch_progress.completed":                           whyHistory,
	"user_watch_progress.hide_from_continue":                  "a Home preference",
	"user_watch_progress.last_hdr":                            whyHistory,
	"watch_party_host_options.auto_advance":                   whyPlayback,
	"watch_together_history.completed":                        whyHistory,
	"watch_together_history.hidden":                           "a Watch Party picker preference",
	"users.access_group_assignment_pending":                   "a retry marker for the provider access-group sweep, which acts only while a mapping is on, and every mapping is restored turned off (pauseGroupMappings)",
	"users.is_owner":                                          "exactly one owner; the credential carry refuses keys of an account with more authority",
}

// liveFlags is what readStricterFlags reads for one flag: the live rows at
// its stricter value, and, for an absentOff flag, every live row, each a
// JSON array of {id, key}.
type liveFlags struct {
	stricter, present string
}

// idOf is a flag's row id expression.
func (f stricterFlag) idOf() string {
	if f.id != "" {
		return f.id
	}
	return "t.id::text"
}

// readStricterFlags reads each flag's live rows in the live snapshot tx.
func readStricterFlags(ctx context.Context, tx pgx.Tx) ([]liveFlags, error) {
	out := make([]liveFlags, len(stricterFlags))
	for i, f := range stricterFlags {
		rows := fmt.Sprintf(`SELECT coalesce(json_agg(json_build_object('id', %s, 'key', %s)), '[]')::text FROM %s t`, f.idOf(), f.key, f.table)
		if err := tx.QueryRow(ctx, rows+fmt.Sprintf(` WHERE t.%s = $1 AND %s`, f.column, f.scope), f.stricter).Scan(&out[i].stricter); err != nil {
			return nil, fmt.Errorf("%s.%s: %w", f.table, f.column, err)
		}
		out[i].present = "[]"
		if f.absentOff {
			if err := tx.QueryRow(ctx, rows).Scan(&out[i].present); err != nil {
				return nil, fmt.Errorf("%s: %w", f.table, err)
			}
		}
	}
	return out, nil
}

// keepStricterFlags sets, in the restored database, each flag of a row
// that is also live at its stricter value, and records what it kept.
func keepStricterFlags(ctx context.Context, tx pgx.Tx, live []liveFlags, result *CarriedCredentials) error {
	for i, f := range stricterFlags {
		// A backup taken before the column existed has nothing to keep;
		// the restored server adds it with its default when it migrates,
		// unless the flag adds it here to keep a live restriction.
		has, err := columnExists(ctx, tx, f.table, f.column)
		if err != nil {
			return err
		}
		if !has {
			if f.addMissing == "" || live[i].stricter == "[]" {
				continue
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS %s %s`, f.table, f.column, f.addMissing)); err != nil {
				return fmt.Errorf("%s.%s: %w", f.table, f.column, err)
			}
		}
		sql := fmt.Sprintf(`UPDATE %[1]s t SET %[2]s = $2 FROM json_to_recordset($1::json) AS l(id text, key text)
			WHERE %[5]s = l.id AND %[3]s = l.key AND t.%[2]s IS DISTINCT FROM $2 RETURNING %[4]s`, f.table, f.column, f.key, f.describe, f.idOf())
		names, err := collectKept(ctx, tx, sql, live[i].stricter, f.stricter)
		if err != nil {
			return fmt.Errorf("%s.%s: %w", f.table, f.column, err)
		}
		result.Stricter = append(result.Stricter, names...)
		if f.table == "plugin_installations" && len(names) > 0 {
			result.pluginProvisionRestricted = true
		}
		if !f.absentOff {
			continue
		}
		sql = fmt.Sprintf(`UPDATE %[1]s t SET %[2]s = $2 WHERE t.%[2]s IS DISTINCT FROM $2 AND NOT EXISTS (
			SELECT 1 FROM json_to_recordset($1::json) AS l(id text, key text) WHERE %[5]s = l.id AND %[3]s = l.key) RETURNING %[4]s`,
			f.table, f.column, f.key, f.describeAbsent, f.idOf())
		if names, err = collectKept(ctx, tx, sql, live[i].present, f.stricter); err != nil {
			return fmt.Errorf("%s.%s: %w", f.table, f.column, err)
		}
		result.Stricter = append(result.Stricter, names...)
		if f.table == "plugin_installations" && len(names) > 0 {
			result.pluginProvisionRestricted = true
		}
	}
	return nil
}

// turnOffDialogueProcessing turns the switch off on every restored library and
// records which were on. It runs when no live server's flags are kept
// (stricterFlags): a foreign full restore or a separate restore keeps the
// destination's own AI settings, so a library's consent to the backed-up
// server's text provider does not move with it.
func turnOffDialogueProcessing(ctx context.Context, tx pgx.Tx, result *CarriedCredentials) error {
	// A backup taken before the column existed has nothing to turn off.
	has, err := columnExists(ctx, tx, tableLibraries, columnDialogueProcessing)
	if err != nil || !has {
		return err
	}
	names, err := collectKept(ctx, tx, fmt.Sprintf(`UPDATE %[1]s SET %[2]s = false WHERE %[2]s RETURNING name`, tableLibraries, columnDialogueProcessing))
	if err != nil {
		return fmt.Errorf("%s.%s: %w", tableLibraries, columnDialogueProcessing, err)
	}
	result.DialogueOff = append(result.DialogueOff, names...)
	return nil
}

// collectKept runs an UPDATE … RETURNING a description of each row.
func collectKept(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
