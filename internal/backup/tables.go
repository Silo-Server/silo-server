package backup

import "strings"

// Every table of the schema is classified once, so a new one cannot reach a
// backup or a restore without someone deciding how:
//
//   - secretTables: tables holding a bearer secret, a capability, or a link
//     that grants access or reaches a device, each left out of the dump,
//     carried from the live server on a full restore, or restored with a
//     reason;
//   - liveTables: tables a restore takes from the live server by a step
//     of their own;
//   - loggedTables: logs and queues the dump leaves out;
//   - restoredDataTables: the server's data, restored as the backup has it;
//   - serverStateTables: state of the running server (caches, queues, job,
//     lease, and lock state, revisions, samples, receipts), restored as the
//     backup has it and rebuilt or reconciled by the server;
//   - stricterFlags (credentials_stricter.go): security switches inside a
//     table restored as the backup has it, which a full restore keeps at
//     the stricter of the backup's and the live server's value.
//
// TestEveryTableIsClassifiedDB reads every table after the migrations and
// fails on one in none of the lists, in more than one, or on a listed name
// that is not a table. A layer that adds a table classifies it here.

// liveTables are restored from the live server by a step of their own
// rather than as the backup has them: the custom access policies
// (CarryPolicies), whose documents and versions reference each other and
// carry as one unit.
var liveTables = []string{"policy_documents", "policy_document_versions"}

// loggedTables are the logs and queues whose rows the dump leaves out:
// large, rebuildable, or disposable. Fingerprints and their packing cursor are left out
// unless backup.include_intro_fingerprints (excludedTableData).
var loggedTables = []string{"activity_log", "operational_logs", "policy_decisions", "catalog_search_index_events",
	// What each account downloaded, kept 90 days.
	"media_transfers",
	// Files being sent: nothing is being sent by a server just restored.
	"download_transfers",
	// Writes to the live Meilisearch index: a restore forces a rebuild, whose
	// publish deletes the rows.
	"catalog_search_unconfirmed_writes", tableIntroFingerprints, tableMarkerPackingCursor,
	// Upload sessions: their parts live outside the backup.
	"backup_uploads", "backup_upload_parts", "backup_upload_attempts",
	// Leases of task runs in progress, the backup's own among them: a
	// restored lease would record a run of the backed-up server as interrupted.
	"task_execution_leases",
	// The live TV owner and its private peer address belong to this run.
	"tv_live_coordinator", "tv_live_peers",
	// A pending player must claim capacity again on the restored server.
	"playback_remote_capacity",
	// Provisioning status and placement from the current deployment must not
	// be replayed by a restored backup.
	tablePluginProvisionStatus, "plugin_provision_placement",
	// Plugin builds for other platforms: a server fetches its own again
	// from the catalog.
	"plugin_platform_archives",
	// TV program timelines: the next schedule run or guide sync rebuilds them.
	"tv_epg_programs",
	// Stamps used to validate the projection cache in this database.
	"tv_lineup_generation",
	// What a guide document listed, rebuilt by its next refresh; and live
	// channels' stream and logo addresses, which the next source refresh
	// writes again. A backup carries the lineup and never an address.
	"tv_epg_source_channels", "tv_channel_locators",
	// How unevenly live channels arrive here, measured again as they play.
	"tv_channel_gaps",
	// How long each live channel's guide channel has been missing: it dates
	// the listings above, which are not restored either.
	"tv_channel_guide_misses",
	// Which TV images are in object storage, and which could not be had:
	// fetched again after a restore, as provider artwork is.
	"tv_image_objects", "tv_image_failures",
	// Seasons the marker run may skip, by row version: a restore writes every
	// row again, so they would describe rows that no longer exist.
	"marker_season_checks",
	// When each account was last sent a profile set wake: a one-minute
	// limit, meaningless by the time a backup is restored.
	"push_profile_set_wakes",
	// Dialogue transcripts, digests, recaps and their translations: derived
	// from media files, rebuilt on demand.
	"dialogue_transcripts", "dialogue_digests", "dialogue_recaps", "dialogue_recap_translations",
	"dialogue_digest_translations"}

const (
	tableIntroFingerprints   = "media_intro_fingerprints"
	tableMarkerPackingCursor = "marker_packing_cursor"
)

// restoredDataTables are the server's data: the library, catalog,
// metadata, accounts and profiles with their data, and configuration.
var restoredDataTables = strings.Fields(`
	abs_bookmarks abs_ereader_devices abs_hidden_continue_series access_groups admin_dashboard_layouts admin_playback_history ai_usage_daily anime_ids
	audiobook_chapter_overrides audiobook_series book_info_files autoscan_settings autoscan_sources client_diagnostic_reports custom_overlay_items custom_overlays dashboard_metric_daily
	dashboard_node_egress_daily download_artifacts
	download_subscriptions downloaded_subtitles downloads ebook_reader_annotations ebook_reader_config
	ebook_reader_progress ebook_series embedded_subtitle_tracks episode_availability
	episode_catalog_entries episode_libraries episode_localizations episodes external_subtitle_timings
	history_import_user_mappings item_availability item_people item_theme_songs item_videos
	jellycompat_displayprefs library_collection_items library_collection_libraries
	library_provider_chains literary_work_items literary_work_match_decisions literary_works
	local_metadata_default_on_chain_backup manga_chapters marker_provider_config media_extras
	media_file_trickplay media_files media_folder_paths media_folders media_group_locations
	media_group_overrides media_identity_overrides media_item_aliases media_item_backdrops
	media_item_groups media_item_libraries media_item_localizations media_item_provider_ids
	media_item_rating_sources media_item_roots media_item_tmdb_collections media_item_work_ids media_items
	media_issue_activity media_issue_reports media_issue_tracker_inbound media_issue_tracker_outbox media_issues issue_settings
	media_request_events media_request_follows media_request_targets media_requests
	media_root_overrides movie_availability notification_preferences observed_media_locations
	overlay_images page_sections people playback_plan_outcomes playback_remote_profiles playback_start_refusals
	plugin_archives plugin_capabilities plugin_installations
	 plugin_task_bindings podcast_feeds 
	 profile_series_interest profile_series_notification_mutes profile_set_detached_overrides profile_set_edits request_group_limits
	request_routes request_routing request_settings request_user_limits scanned_media_groups
	scanned_media_roots season_localizations seasons series_custom_episode_slots
	series_custom_season_uploads series_custom_seasons series_episode_orders server_settings skipped_media_roots
	stale_media_ids task_schedules task_triggers tmdb_movie_collections
	tv_access_allowances tv_channel_delays tv_channels tv_collection_channels tv_collection_groups tv_collection_left_out tv_collections tv_home_row_choices tv_home_rows tv_live_history tv_profile_collection_grants tv_profile_favorites
	tv_profile_hidden_collections tv_virtual_rules user_audio_preferences
	user_collection_sort_preferences user_device_settings user_devices user_downloads
	user_dropped_series user_favorites user_history_hidden_items user_history_removed_files user_home_item_dismissals
	user_library_playback_preferences user_login_identifiers user_not_interested
	user_personal_collection_items user_personal_collection_profiles user_personal_collections
	user_profile_allowed_libraries user_profile_onboarding profile_title_allowances profile_collection_allowances profile_server_collection_allowances user_ratings
	user_series_playback_preferences user_setting_values user_settings user_subtitle_preferences
	user_watch_history user_watch_progress user_watchlist user_watchlist_titles
	watch_party_host_options watch_together_dismissals watch_together_history
	watchlist_title_aliases watchlist_titles
	request_system_records request_system_keys request_system_usage request_system_settings
	request_permission_systems request_permission_scopes request_permission_settings
	plugin_auth_group_mappings plugin_auth_group_rules`)

// serverStateTables describe the running server rather than its data.
var serverStateTables = strings.Fields(`
	abs_author_counts_refresh admin_dashboard_layout_revisions attachment_bitrate_backfill_state audiobook_group_stats_refresh admin_jobs anime_ids_refresh backup_restore_items
	api_client_usage_hourly artwork_revision_gc_candidates artwork_revision_gc_dormant_cursor
	audiobook_item_file_stats autoscan_events autoscan_webhook_deliveries blob_gc_queue
	catalog_item_change_drain catalog_item_change_events catalog_search_index_state
	dashboard_metric_samples dashboard_node_egress_samples download_artifact_orphans
	download_change_drain download_change_events
	download_storage_events download_storage_samples ebook_enrichment_reconcile_cursors
	goose_db_version hdr10_plus_backfill_no_frame history_import_runs image_ladder_backfill_state intro_season_analysis_state
	intro_silence_refinement_attempts item_cowatch library_collection_order_revisions
	library_collection_poster_variants library_collection_revisions library_collection_smart_collages
	library_collection_smart_members library_collection_sync_runs
	library_monitor_status local_artwork_observations local_artwork_replay_state local_sidecar_fingerprints manga_enrichment_state marker_provider_cooldowns
	matroska_track_backfill_checks media_item_alias_backfill_state media_item_embeddings
	metadata_enrichment_state metadata_image_cache_jobs metadata_image_cache_retention_cursor metadata_refresh_debt
	metadata_translation_jobs node_heartbeats notification_backfill_state
	notification_content_seed_state notification_deliveries notification_first_scans notification_inbox_clocks
	notification_library_seed_state page_section_revisions page_section_scope_revisions
	playback_connections playback_plan_outcome_cleanup_cursor playback_remote_history playback_route_events playback_session_lifecycle playback_sessions_sync
	playback_shuffle_items playback_shuffles playback_stop_commits playback_v3_attempts playback_v3_replans
	plugin_event_deliveries  policy_generation progress_bootstrap_items
	progress_bootstrap_snapshots push_delivery_attempts recommendation_cache release_events
	request_discover_layout request_discover_list_snapshots scan_runs seasonal_list_snapshots
	scanner_no_video_files series_match_queue storage_transition_checkpoints storage_transition_cursors
	stream_node_pool_generation  subtitle_ai_jobs subtitle_sync_jobs task_default_first_seen task_executions task_firing_claims
	trending_discover_snapshots trickplay_tone_map_cursor user_aggregates user_collection_order_revisions
	user_collection_revisions user_last_activity user_personal_collection_poster_variants
	user_personal_collection_smart_collages user_progress_sync_state user_setting_migration_rejects
	user_setting_mutations user_taste_clusters user_taste_profiles userdb_import_receipts
	watch_provider_dropped_items watch_provider_history_exports watch_provider_list_items watch_provider_pending_watches
	watch_provider_rating_items watch_provider_scrobble_sessions watch_provider_sync_runs
	watch_together_room_creation_receipts watch_together_suggestion_receipts watchlist_title_promotions
	webhook_sync_event_logs webhook_sync_item_state
	backup_restore_followups backup_restored_accounts backup_restored_profiles
	media_issue_tracker_shares request_system_actions
	request_system_turns request_system_library request_system_events request_system_notices
`)
