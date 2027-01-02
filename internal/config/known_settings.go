package config

import (
	"errors"
	"fmt"
	"strings"
)

// settingsWithoutDefault are the settings the server reads or writes that
// have no entry in adminSettingDefaults or envSettingVars. A new setting
// belongs in one of the three, or the settings API refuses it as unknown.
// TestEverySettingIsClassified (internal/backup) catches a missing one only
// for the packages and registries it reads.
var settingsWithoutDefault = func() map[string]bool {
	out := map[string]bool{}
	for _, key := range strings.Fields(`
		server.identity_id
		auth.jwt_secret auth.stream_signing_keys
		redis.url redis.db
		userdb.stale_grace_seconds
		activitylog.retention_days opslog.bucket_policies
		demo.enabled demo.username
		introdb.api_key
		ebook.kindle_conversion_enabled
		audiobooks.abs.jwt_secret audiobooks.abs.login_disabled
		jellyfin_compat.server_id jellyfin_compat.web_dir jellyfin_compat.web_source_url
		catalog.search.meilisearch.index_types
		defaults.card_overlays defaults.card_quick_actions defaults.card_quick_actions_enabled
		ui.dashboard.hidden_attention
		branding.accent_color
		branding.wordmark_ref branding.wordmark_light_ref branding.mark_ref branding.mark_light_ref
		branding.favicon_ref branding.login_bg_ref
		diagnostics.uploads_enabled diagnostics.max_bundle_bytes diagnostics.max_uncompressed_bytes
		diagnostics.max_reports_per_user_per_day diagnostics.retention_days diagnostics.max_bytes_per_user
		diagnostics.consent_notice_version diagnostics.cleanup_interval_minutes diagnostics.server_instance_id
		notifications.push_relay_url notifications.push_relay_deployment_id notifications.push_relay_api_key
		notifications.push_relay_expires_at notifications.push_relay_key_prefix
		notifications.push_relay_reregistration_required notifications.web_push.vapid_keypair
		plugins.include_approved_community_plugins plugins.approved_community_migrated_plugin_count
		plugins.provision_restore_hold
		recommendations.embedding_lock recommendations.policy_marked_generation
		watchsync.simkl.client_id watchsync.simkl.client_secret
		watchsync.mdblist.client_id watchsync.mdblist.client_secret
		ai.providers ai.chatgpt.credentials ai.text_provider_id ai.speech_provider_id
		subtitle_ai.max_concurrent_jobs
		backup.s3.secret_key backup.s3.key_acknowledged
		artwork.storage_identity storage.operational_identity
	`) {
		out[key] = true
	}
	for _, key := range []string{
		StorageTransitionTargetKey, ArtworkStorageReconcileCheckpointKey, ArtworkStorageSweepCheckpointKey,
		MediaImageSweepCheckpointKey, ChapterThumbnailOriginalsCleanupKey,
	} {
		out[key] = true
	}
	for _, fallback := range legacyAdminSettingFallbacks {
		out[fallback.legacy] = true
	}
	for _, setting := range envSettingVars {
		out[setting.Key] = true
	}
	return out
}()

// startupSettingVars are the settings only the environment decides, with the
// variables that set them: a
// process replaces whatever server_settings holds with the value it started
// with, on every start and every reload.
var startupSettingVars = map[string]string{
	"server.listen":          "PORT",
	"server.mode":            "MODE",
	"jellyfin_compat.listen": "JF_PORT",
	"database.url":           "DATABASE_URL or DATABASE_URL_FILE",
}

const (
	userStoreBackendSettingKey = "userdb.backend"
	userStoreBackendSQLite     = "sqlite"
)

// KnownAdminSetting reports whether key is a setting an administrator's save
// or a restore can change to some effect. Settings with a write path of their
// own (ratelimit.*, tv.*) and the markers watchsync keeps for itself
// (watchsync.plugin_*) are not.
func KnownAdminSetting(key string) bool {
	// Settings of the removed S3 replication of the SQLite user store.
	if strings.HasPrefix(key, "s3.user_db_") {
		return false
	}
	if _, ok := adminSettingDefaults[key]; ok || settingsWithoutDefault[key] {
		return true
	}
	_, ok := adminDefaultDefinition(key)
	return ok
}

// CheckSettingTakesEffect refuses a save that could never take effect: a
// setting nothing reads, one only the environment decides, or the SQLite
// user store on a server that does not use it. Rows like these can exist
// from older versions, so sending back the stored value is allowed, and so
// is clearing it.
//
// SQLite is refused because the switch copies no data: every profile would
// be missing after the restart. That holds for a server that has left SQLite
// too, so going back to its old files takes a direct database edit.
//
// runningUserStore is the user store backend this process started with.
func CheckSettingTakesEffect(stored map[string]string, key, value, runningUserStore string) error {
	if current, exists := stored[key]; exists && (value == current || value == "") {
		return nil
	}
	if envVars, ok := startupSettingVars[key]; ok {
		return fmt.Errorf("%s can't be saved; set the %s environment variable and restart Silo", key, envVars)
	}
	if !KnownAdminSetting(key) {
		return fmt.Errorf("%s is not a setting this server uses", key)
	}
	if key == userStoreBackendSettingKey && value == userStoreBackendSQLite && runningUserStore != userStoreBackendSQLite {
		return errors.New("userdb.backend can't be changed to sqlite; this server keeps user data in PostgreSQL")
	}
	return nil
}
