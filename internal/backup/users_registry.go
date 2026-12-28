package backup

import (
	"strings"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/usercollections"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
	"github.com/Silo-Server/silo-server/internal/watchstate"
)

// userDataTypes are the per-profile data types a restore set and a profile
// export carry, each implemented by the package that owns its tables, in
// the order an import applies them.
var userDataTypes = []userdata.Type{
	watchstate.BackupData{},
	catalog.RatingsBackupData{},
	watchlist.BackupData{},
	usercollections.BackupData{},
	pgstore.DismissalsBackupData{},
	pgstore.PreferencesBackupData{NormalizeSort: catalog.NormalizeCollectionSortPreference},
	// After the preferences: an On Now row names the Home section it
	// follows, which the preferences' section overrides bring in.
	tv.HomeRowsBackupData{},
	notifications.BackupData{},
}

func userDataType(id string) (userdata.Type, bool) { return userdata.Find(userDataTypes, id) }

// UserDataTypeIDs lists the data type ids in import order.
func UserDataTypeIDs() []string {
	out := make([]string, len(userDataTypes))
	for i, t := range userDataTypes {
		out[i] = t.ID()
	}
	return out
}

// accountFieldTables are the tables the account and profile fields of a
// user document read and a restore writes: identity, login, and access.
// user_login_identifiers is kept by a trigger on users.
var accountFieldTables = strings.Fields(`users user_login_identifiers user_profiles user_profile_allowed_libraries
	backup_restored_accounts backup_restored_profiles`)

// tableDownloads is the downloads table, named once.
const tableDownloads = "downloads"

// Reasons shared by several excluded tables.
const (
	excludedPush           = "push registrations"
	excludedDownloads      = "offline downloads"
	excludedPlayback       = "playback sessions"
	excludedPlaybackLogs   = "playback logs"
	excludedLogs           = "logs"
	excludedRequests       = "media requests are not restored"
	excludedSignIn         = "external sign-in state"
	excludedRecommendation = "derived; rebuilt by recommendations"
	excludedCollage        = "derived collages, regenerated on read"
	excludedRevision       = "revision counters of this server"
	excludedBooks          = "beta Books data, outside the restore"
	excludedHistoryImport  = "history-import credentials"
	excludedDashboard      = "administrator dashboard layout"
	excludedDiscord        = "a Discord link is an external sign-in"
	excludedAllowances     = "rating-limit exceptions, granted again by the household manager"
	excludedTVState        = "TV guide state naming this server's channels and collections"
)

// excludedUserTables are the per-user tables neither a restore set nor a
// profile export carries, with the reason. The coverage test fails for any
// table with a user_id or profile_id column that is neither claimed by a
// data type or the account and profile fields nor listed here.
var excludedUserTables = map[string]string{
	// Sessions, credentials, devices, and links to outside accounts.
	"auth_sessions":                    "login sessions",
	"auth_person_keys":                 "app keys: a full restore carries them; an account restored from a restore set enrolls again",
	"auth_device_keys":                 "app keys: a full restore carries them; an account restored from a restore set enrolls again",
	"auth_grant_uses":                  "IDs of grants another app redeemed, kept until each grant expires",
	"auth_app_codes":                   "one-time app codes, which live ten minutes",
	"auth_sign_in_links":               "one-time sign-in links, which live a day",
	tableAPIKeys:                       "API keys",
	"oauth_completions":                excludedSignIn,
	"oauth_link_tickets":               excludedSignIn,
	"oauth_pending_links":              "external sign-in links",
	"plugin_auth_identities":           "external sign-in links",
	"password_reset_tokens":            "credentials",
	"user_devices":                     "device registrations",
	"user_device_settings":             "settings bound to device registrations",
	"push_devices":                     excludedPush,
	"apple_push_installations":         excludedPush,
	"android_push_installations":       excludedPush,
	"web_push_subscriptions":           excludedPush,
	"push_profile_set_wakes":           "when the account was last sent a profile set wake, a one-minute limit",
	"watch_provider_connections":       "watch-provider credentials",
	"watch_provider_auth_sessions":     "watch-provider credentials",
	"history_import_connect_sessions":  excludedHistoryImport,
	"history_import_plex_sessions":     excludedHistoryImport,
	"history_import_runs":              "history-import run records",
	"webhook_sync_connections":         "webhook credentials",
	"notification_webhooks":            "webhook destinations and secrets",
	"notification_plugin_destinations": "plugin destinations and their secrets",
	"notification_discord_prefs":       excludedDiscord,
	"notification_discord_link_state":  excludedDiscord,
	"notification_email_prefs":         "an email destination must be verified on this server",
	"notification_email_verifications": "email verification state",
	"userdb_import_receipts":           "SQLite import receipts of this server",
	// Exceptions to a profile's rating limit name this server's titles and
	// collections and widen what the profile sees; the household manager
	// grants them again rather than a single-account restore or a profile
	// import bringing them in. A full restore carries them, checked by
	// profileLimits.looserThan.
	"profile_title_allowances":             excludedAllowances,
	"profile_collection_allowances":        excludedAllowances,
	"profile_server_collection_allowances": excludedAllowances,
	// TV favorites and hidden collections name this server's channels and
	// collections. A Live allowance (a collection grant is a profile's
	// allowance of a collection) widens what a profile reaches, so an
	// administrator allows it again; a full restore carries it, checked by
	// profileLimits.looserThan. An access group's allowances have no
	// account column: they go and come with the group's table.
	"tv_profile_favorites":          excludedTVState,
	"tv_profile_hidden_collections": excludedTVState,
	"tv_access_allowances":          "Live allowances, allowed again by an administrator",
	// The grants of the build before allowances, kept equal to the
	// profiles' collection allowances while servers of that build may run.
	tableTVGrants: "TV collection grants, as the Live allowances",
	// Downloads, playback, and logs.
	tableDownloads:                       excludedDownloads,
	"user_downloads":                     excludedDownloads,
	"download_subscriptions":             excludedDownloads,
	"download_change_events":             excludedDownloads,
	"download_storage_events":            excludedDownloads,
	"playback_connections":               excludedPlayback,
	"playback_plan_outcomes":             excludedPlaybackLogs,
	"playback_remote_capacity":           excludedPlayback,
	"playback_remote_history":            excludedPlaybackLogs,
	"playback_remote_profiles":           "saved groups and control state bound to device logins on this server",
	"playback_route_events":              excludedPlaybackLogs,
	"playback_session_lifecycle":         excludedPlaybackLogs,
	"playback_sessions_sync":             excludedPlayback,
	"playback_shuffles":                  excludedPlayback,
	"playback_start_refusals":            excludedPlaybackLogs,
	"playback_stop_commits":              excludedPlaybackLogs,
	"playback_v3_attempts":               excludedPlaybackLogs,
	"jellycompat_playback_sessions":      excludedPlayback,
	"jellycompat_sessions":               "login sessions",
	"admin_playback_history":             excludedPlaybackLogs,
	"tv_live_history":                    excludedPlaybackLogs,
	"activity_log":                       excludedLogs,
	"media_transfers":                    excludedLogs,
	"download_transfers":                 excludedLogs,
	"api_client_usage_hourly":            "API usage summaries of activity logs",
	"operational_logs":                   excludedLogs,
	"policy_decisions":                   excludedLogs,
	"marker_edit_audit":                  excludedLogs,
	"client_diagnostic_reports":          excludedLogs,
	"notification_deliveries":            "notification delivery log",
	"notification_inbox_clocks":          "notification delivery state",
	"watchlist_title_promotions":         "notification delivery state: recent watchlist promotions",
	"watch_together_suggestion_receipts": "watch-together receipts",
	// Full backups preserve these records and the identities they refer to.
	// A single profile moving to a new household must choose its controls again.
	"watch_party_host_options":  "the host grants control to guests on this server",
	"watch_together_dismissals": "picker dismissals reference this server's catalog",
	"watch_together_history":    "group bookmarks bind the original profile group and file timeline",
	// Derived state rebuilt from the data that is carried.
	"user_aggregates":                          "derived; rebuilt by the reconciler",
	"user_last_activity":                       "derived from activity",
	"progress_bootstrap_snapshots":             "derived from watch progress",
	"user_progress_sync_state":                 "client progress-sync state",
	"recommendation_cache":                     excludedRecommendation,
	"user_taste_clusters":                      excludedRecommendation,
	"user_taste_profiles":                      excludedRecommendation,
	"profile_series_interest":                  "derived from watch progress and history",
	"profile_set_detached_overrides":           "retained owner edits follow the local profile on full restore, and restore sets carry no sync IDs",
	"profile_set_edits":                        "edits to profiles from a profile set; a full restore carries them, and a restore set carries no sync IDs",
	"user_personal_collection_poster_variants": excludedCollage,
	"user_personal_collection_smart_collages":  excludedCollage,
	"user_collection_revisions":                excludedRevision,
	"user_collection_order_revisions":          excludedRevision,
	"user_setting_mutations":                   "setting write idempotency records",
	"user_setting_migration_rejects":           "settings migration records",
	// Data that names this server, or that the 1.0 restore does not cover.
	"jellycompat_displayprefs":         "Jellyfin client display state",
	"user_profile_onboarding":          "a restored profile repeats onboarding tours",
	"request_system_deleted_titles":    excludedRequests,
	"request_system_archive":           excludedRequests,
	"request_system_follows":           excludedRequests,
	"request_system_records":           excludedRequests,
	"request_system_usage":             excludedRequests,
	"request_system_actions":           excludedRequests,
	"request_system_events":            excludedRequests,
	"request_system_notices":           excludedRequests,
	"media_issue_reports":              "reported issues belong to the server's queue, not the profile",
	"media_issue_tracker_shares":       "issue reporting's daily limit on this server",
	"request_user_limits":              "request limits are administered per server",
	"request_permission_scopes":        "request permissions name this server's request system; the administrator and the household manager set them again",
	"admin_dashboard_layouts":          excludedDashboard,
	"admin_dashboard_layout_revisions": excludedDashboard,
	"abs_bookmarks":                    excludedBooks,
	"abs_ereader_devices":              excludedBooks,
	"abs_media_item_shares":            excludedBooks,
	"abs_hidden_continue_series":       excludedBooks,
	"abs_playback_sessions":            excludedBooks,
	"abs_rss_feeds":                    excludedBooks,
	"abs_sessions":                     excludedBooks,
	"ebook_reader_annotations":         excludedBooks,
	"ebook_reader_config":              excludedBooks,
	"ebook_reader_progress":            excludedBooks,
}
