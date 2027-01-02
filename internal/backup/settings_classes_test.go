package backup

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/branding"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/diagnostics"
	"github.com/Silo-Server/silo-server/internal/mail"
	"github.com/Silo-Server/silo-server/internal/opslog"
	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/serveridentity"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// settingRegistry is every server setting the server's registries name: the
// admin defaults, the sensitive settings, the branding assets, the rate
// limits, and the route and access tables.
func settingRegistry() []string {
	keys := config.AdminSettingDefaultKeys()
	keys = append(keys, slices.Collect(maps.Keys(serversettings.SensitiveSettingKeys))...)
	keys = append(keys, branding.AssetSettingKeys()...)
	keys = append(keys, slices.Collect(maps.Keys(ratelimit.DefaultSettings()))...)
	keys = append(keys, slices.Collect(maps.Keys(tv.DefaultSettings().Stored()))...)
	keys = append(keys, AccessSettingKeys()...)
	for _, r := range settingRoutes {
		keys = append(keys, r.keys()...)
	}
	// Settings the server writes with no admin default, by the constants
	// that name them where there is one.
	keys = append(keys, serveridentity.Key, plugins.ProvisionRestoreHoldKey, settingJWTSecret, settingABSJWTSecret,
		catalog.SearchSettingProvider, catalog.SearchSettingMeilisearchURL, catalog.SearchSettingMeilisearchAPIKey,
		catalog.SearchSettingMeilisearchIndex, catalog.SearchSettingMeilisearchIndexTypes,
		config.AITextProviderSettingKey, config.AISpeechProviderSettingKey, config.EmbeddingProviderSettingKey,
		config.MediaImageSweepCheckpointKey, config.ChapterThumbnailOriginalsCleanupKey, config.DashboardHiddenAttentionSettingKey,
		mail.SettingSMTPHost, mail.SettingSMTPPassword,
		"playback.hw_device", "download.artifact_dir", "recommendations.embedding_lock",
		"recommendations.policy_marked_generation", "defaults.card_overlays",
		// The legacy subtitle model the AI settings still read.
		"subtitle_ai.chat_model")
	slices.Sort(keys)
	return slices.Compact(keys)
}

// settingsTheServerTouches are the settings seeded by the packages that keep
// their own defaults and the ones branding loads, so a key added there is
// checked without being listed here.
func settingsTheServerTouches() []string {
	ctx, store := context.Background(), touchedSettings{}
	for _, seed := range []func() error{
		func() error { return activitylog.SeedDefaults(ctx, store) },
		func() error { return diagnostics.SeedDefaults(ctx, store) },
		func() error { return opslog.SeedDefaults(ctx, store) },
	} {
		if err := seed(); err != nil {
			panic(err)
		}
	}
	branding.NewService(store, nil).Load(ctx)
	return slices.Collect(maps.Keys(store))
}

// touchedSettings is an empty settings store that records every key read or
// written.
type touchedSettings map[string]bool

func (s touchedSettings) Get(_ context.Context, key string) (string, error) {
	s[key] = true
	return "", nil
}

func (s touchedSettings) Set(_ context.Context, key, _ string) error {
	s[key] = true
	return nil
}

// TestEverySettingIsClassified: every registered setting has a kind, and
// every listed key or prefix names a setting, so the classification can
// neither miss one nor keep one that is gone.
func TestEverySettingIsClassified(t *testing.T) {
	registry := settingRegistry()
	for _, key := range registry {
		if _, ok := SettingKindOf(key); !ok {
			t.Errorf("setting %s has no kind: add it to settings_classes.go", key)
		}
		// A selective restore and the settings API both refuse a key the
		// config package does not know.
		own := strings.HasPrefix(key, "ratelimit.") || strings.HasPrefix(key, tv.SettingPrefix)
		dead := strings.HasPrefix(key, "s3.user_db_") || key == "redis.sentinel_password" ||
			key == "requests.radarr.api_key" || key == "requests.sonarr.api_key"
		// The endpoint keys AI providers replaced are refused by name.
		if _, err := config.NormalizeAdminSetting(key, ""); err != nil && strings.Contains(err.Error(), "was replaced by AI providers") {
			dead = true
		}
		if !own && !dead && !config.KnownAdminSetting(key) {
			t.Errorf("setting %s is unknown: add it to settingsWithoutDefault", key)
		}
	}
	for _, key := range settingsTheServerTouches() {
		if !config.KnownAdminSetting(key) {
			t.Errorf("setting %s is unknown: add it to settingsWithoutDefault", key)
		}
	}
	for _, entry := range slices.Concat(serverSpecificSettings, restoredSettings) {
		named := slices.ContainsFunc(registry, func(key string) bool {
			return key == entry || isSettingPrefix(entry) && strings.HasPrefix(key, entry)
		})
		if !named {
			t.Errorf("classification entry %s names no registered setting", entry)
		}
	}
	for _, r := range settingRoutes {
		for _, key := range []string{r.enabled, r.transport} {
			if kind, _ := SettingKindOf(key); key != "" && kind != SettingKindStricter {
				t.Errorf("route switch %s is %s, want stricter", key, kind)
			}
		}
	}
}

// TestSelectiveRestoreLeavesOutSettingsTheWriteRefuses: one refused key fails
// the whole settings page, so a restore must not offer any.
func TestSelectiveRestoreLeavesOutSettingsTheWriteRefuses(t *testing.T) {
	for key, want := range map[string]bool{
		"ai.base_url":             false, // replaced by AI providers
		"opslog.enabled":          false, // retired
		"requests.radarr.api_key": false, // each integration stores its own key
		"jellyfin_compat.listen":  false, // set by the environment
		"opslog.retention_days":   true,
	} {
		if _, offered := RestorableSetting(key); offered != want {
			t.Errorf("%s offered = %v, want %v", key, offered, want)
		}
	}
}

// TestEverySwitchSettingIsDecided: a setting whose default is a boolean, a
// switch, is a stricter setting, a server-specific one, or restored with its
// reason (restoredFlagSettings), so a new switch cannot reach a restore
// without someone deciding whether it grants or sends anything.
func TestEverySwitchSettingIsDecided(t *testing.T) {
	for _, key := range settingRegistry() {
		def := settingDefault(key)
		if def != "true" && def != "false" {
			continue
		}
		kind, _ := SettingKindOf(key)
		_, restored := restoredFlagSettings[key]
		switch {
		case kind == SettingKindStricter || kind == SettingKindServerSpecific:
			if restored {
				t.Errorf("switch %s is %s and in restoredFlagSettings", key, kind)
			}
		case !restored:
			t.Errorf("switch %s is restored as the backup has it with no reason: add it to accessSettings or restoredFlagSettings", key)
		}
	}
	for key := range restoredFlagSettings {
		if def := settingDefault(key); def != "true" && def != "false" {
			t.Errorf("restoredFlagSettings names %s, which is not a switch setting", key)
		}
	}
}

// TestSelectiveRestoreOffersAccessSettings: a selective restore skips a
// setting no page of settingRulesByPage covers without listing it, so a new
// access setting needs a page. Live TV is left to a full restore.
func TestSelectiveRestoreOffersAccessSettings(t *testing.T) {
	for key := range accessSettings {
		if _, offered := RestorableSetting(key); !offered && !strings.HasPrefix(key, "tv.") {
			t.Errorf("a selective restore drops %s: add it to a page of settingRulesByPage", key)
		}
	}
}

// TestEveryCredentialSettingIsDecided: every encrypted setting is either
// one a full restore takes from the live server (outboundBundles), or one
// of this server's own keys and storage, which a restore handles on its own
// (signing keys rotate, storage is checked against this deployment's, a
// storage transition is the live server's, Redis and the backup bucket are
// this server's), and
// every outbound setting is a classified one.
func TestEveryCredentialSettingIsDecided(t *testing.T) {
	own := func(key string) bool {
		return key == settingJWTSecret || key == settingABSJWTSecret || key == settingStreamSigningKeys || key == "storage.transition.target" ||
			key == "notifications.web_push.vapid_keypair" || strings.HasPrefix(key, "s3.") || strings.HasPrefix(key, "redis.") ||
			strings.HasPrefix(key, backupBucketSettingPrefix)
	}
	outbound := outboundKeys()
	for key := range serversettings.SensitiveSettingKeys {
		if !own(key) && !slices.Contains(outbound, key) {
			t.Errorf("encrypted setting %s is neither carried from the live server (outboundBundles) nor this server's own", key)
		}
	}
	for _, key := range outbound {
		if _, ok := SettingKindOf(key); !ok {
			t.Errorf("outbound setting %s has no kind", key)
		}
	}
}

// TestRotatedStreamSigningKeysAreAFreshKeySet: a restore replaces the stream
// signing keys with a set the server reads, built from the random bytes the
// rotation hands every generator, so no backup's private key signs again.
func TestRotatedStreamSigningKeysAreAFreshKeySet(t *testing.T) {
	generate, rotated := rotatedSettings[settingStreamSigningKeys]
	if !rotated || slices.Contains(restoredSecretSettings, settingStreamSigningKeys) {
		t.Fatal("the stream signing keys are not a rotated setting")
	}
	if kind, ok := SettingKindOf(settingStreamSigningKeys); !ok || kind != SettingKindServerSpecific {
		t.Fatalf("kind = %q, want server-specific: the auth. prefix would restore the backup's keys", kind)
	}
	if _, offered := RestorableSetting(settingStreamSigningKeys); offered {
		t.Fatal("a selective restore offers the stream signing keys")
	}
	sets := map[string]bool{}
	for _, fill := range []byte{1, 2} {
		stored := generate(bytes.Repeat([]byte{fill}, 32))
		keys, err := auth.ParseStreamSigningKeys(stored)
		if err != nil {
			t.Fatalf("the rotated value is not a key set: %v", err)
		}
		if _, _, ok := keys.Signing(); !ok || len(keys.Keys()) != 1 {
			t.Fatalf("the rotated set has %d keys, want one that signs", len(keys.Keys()))
		}
		sets[stored] = true
	}
	if len(sets) != 2 {
		t.Fatal("two rotations wrote the same key set")
	}
}
