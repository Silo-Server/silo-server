package backup

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/ai/chatgpt"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/mail"
	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serveridentity"
	"github.com/Silo-Server/silo-server/internal/serversettings"
)

// settingOff is a switch setting turned off.
const settingOff = "false"

// The Simkl application's settings, and the push relay's key.
const (
	settingPushRelayKey = "notifications.push_relay_api_key"
	settingSimklID      = "watchsync.simkl.client_id"
	settingSimklSecret  = "watchsync.simkl.client_secret"
)

// outboundBundle is a set of settings that together say where this server
// connects outside and how it signs in there: an address with the secrets
// sent to it (settingRoutes), or a credential for a fixed service.
type outboundBundle struct {
	// name says what the bundle connects to.
	name string
	// keys are every setting of the bundle.
	keys []string
	// secrets are the ones cleared where the live server has no bundle,
	// with the settings that only name an entry of one.
	secrets []string
	// address is the setting that alone makes the live server's connection
	// where the secret is optional, as a Meilisearch without a key.
	address string
	// off are the values a cleared bundle is left with: its switch turned
	// off, or an AI provider registry with no providers.
	off map[string]string
	// resetIfConverted clears the bundle also when none of its secrets is
	// left but the next start would build an AI provider from what remains
	// (convertsAIProviders), as after a restore with another key deleted the
	// registry, every key and every binding.
	resetIfConverted bool
}

// outboundBundles are the settings a full restore never takes from the
// backup on their own (CarryOutboundSettings): the endpoint and secret
// routes, and the server's credentials for outside services.
var outboundBundles = func() []outboundBundle {
	// The mail and AI units are the settings their consumers read
	// (mail.SMTPSettingKeys, config.AIConnectionSettingKeys), so a restore
	// never mixes the live server's values with the backup's.
	ai := append(config.AIConnectionSettingKeys(), chatgpt.CredentialsKey)
	// The job bindings name providers in the registry, so they go with it.
	// The registry is left empty but converted, so the next start builds no
	// provider from the endpoint settings the backup keeps or the Ollama
	// default (config.PlanAIProviderConversion).
	aiSecrets := append([]string{config.AIProvidersSettingKey, chatgpt.CredentialsKey, settingAIKey, settingASRKey,
		settingSubtitleAIKey, settingEmbeddingToken, settingOpenAIEmbeddingKey}, config.AIProviderBindingKeys()...)
	noProviders, _, _ := config.PlanAIProviderConversion(nil)
	out := []outboundBundle{
		{name: "mail (SMTP)", keys: mail.SMTPSettingKeys(), secrets: []string{settingSMTPPassword}, off: map[string]string{settingEmailEnabled: settingOff}},
		{name: "AI providers", keys: ai, secrets: aiSecrets,
			off:              map[string]string{config.AIProvidersSettingKey: noProviders[config.AIProvidersSettingKey]},
			resetIfConverted: true},
	}
	whole := func(keys ...string) outboundBundle { return outboundBundle{name: keys[0], keys: keys, secrets: keys} }
	out = append(out,
		outboundBundle{name: "the push relay", keys: []string{"notifications.push_relay_url", settingPushRelayKey, "notifications.push_relay_deployment_id",
			"notifications.push_relay_key_prefix", "notifications.push_relay_expires_at", "notifications.push_relay_reregistration_required"},
			secrets: []string{settingPushRelayKey}},
		outboundBundle{name: "the search engine", keys: []string{catalog.SearchSettingMeilisearchURL, catalog.SearchSettingMeilisearchAPIKey},
			secrets: []string{catalog.SearchSettingMeilisearchAPIKey}, address: catalog.SearchSettingMeilisearchURL},
		outboundBundle{name: "the Discord application", keys: []string{"discord.client_id", "discord.client_secret", "discord.bot_token"},
			secrets: []string{"discord.client_secret", "discord.bot_token"}},
		whole("tmdb.api_key"), whole("mdblist.api_key"), whole("introdb.api_key"),
		whole("requests.radarr.api_key"), whole("requests.sonarr.api_key"),
		whole("watchsync.trakt.client_secret"), outboundBundle{name: settingSimklSecret, keys: []string{settingSimklID, settingSimklSecret}, secrets: []string{settingSimklID, settingSimklSecret}},
		whole("watchsync.healthy.client_secret"), whole("watchsync.slow.client_secret"),
	)
	return out
}()

// outboundKeys lists every setting of outboundBundles.
func outboundKeys() []string {
	var keys []string
	for _, b := range outboundBundles {
		keys = append(keys, b.keys...)
	}
	return keys
}

// CarryOutboundSettings gives the restored database (dbURL) the live
// server's (liveURL's) outbound settings, each bundle as a unit: a
// backup's address never reaches the live secrets, nor the backup's
// secrets a service again. A bundle the live server does not have, or
// every bundle when liveURL is "" (another deployment, or a separate
// restore), keeps the backup's other settings with its secrets cleared and
// its off values written, a sensitive one encrypted with cipher (nil for
// none). It returns the bundles it took from the live server and those it
// cleared, by name.
func (l PGLoader) CarryOutboundSettings(ctx context.Context, dbURL, liveURL string, cipher *secret.Cipher) (carried, cleared []string, err error) {
	live := map[string]string{}
	if liveURL != "" {
		if live, err = readSettingsAt(ctx, liveURL, outboundKeys()); err != nil {
			return nil, nil, fmt.Errorf("reading the live server's settings: %w", err)
		}
	}
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		restored, err := settingRows(ctx, tx, outboundKeys())
		if err != nil {
			return err
		}
		for _, b := range outboundBundles {
			if slices.ContainsFunc(b.keys, func(k string) bool { _, ok := live[k]; return ok }) {
				if err := b.takeLive(ctx, tx, live); err != nil {
					return err
				}
				carried = append(carried, b.name)
				continue
			}
			if !slices.ContainsFunc(b.secrets, func(k string) bool { return restored[k] != "" }) {
				if !b.resetIfConverted {
					continue
				}
				converts, err := convertsAIProviders(ctx, tx)
				if err != nil {
					return err
				}
				if !converts {
					continue
				}
			}
			if err := b.clear(ctx, tx, cipher); err != nil {
				return err
			}
			cleared = append(cleared, b.name)
		}
		return nil
	})
	return carried, cleared, err
}

// convertsAIProviders reports whether the next start would build an AI
// provider from the settings in tx: with no converted registry stored,
// config.PlanAIProviderConversion adopts a legacy endpoint, such as a
// leftover ai.base_url, or the Ollama default for recommendations. A
// registry that is already converted, or settings that configure nothing,
// build none.
func convertsAIProviders(ctx context.Context, tx pgx.Tx) (bool, error) {
	settings, err := allSettings(ctx, tx, func(string) bool { return true })
	if err != nil {
		return false, err
	}
	writes, _, err := config.PlanAIProviderConversion(settings)
	if err != nil || writes == nil {
		// A registry the start cannot parse is reported there, not here.
		return false, nil //nolint:nilerr // an unreadable registry converts nothing
	}
	registry, err := config.ParseAIProviderRegistry(writes[config.AIProvidersSettingKey])
	return err == nil && len(registry.Providers) > 0, nil
}

// takeLive replaces the bundle's settings in tx with the live ones.
func (b outboundBundle) takeLive(ctx context.Context, tx pgx.Tx, live map[string]string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM server_settings WHERE key = ANY($1)`, b.keys); err != nil {
		return err
	}
	for _, k := range b.keys {
		if v, ok := live[k]; ok {
			if _, err := tx.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, $2)`, k, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// clear deletes the bundle's secrets in tx and writes its off values,
// encrypting a sensitive one with cipher. Without one it stays plaintext,
// which Silo reads as it is and encrypts when it starts.
func (b outboundBundle) clear(ctx context.Context, tx pgx.Tx, cipher *secret.Cipher) error {
	if _, err := tx.Exec(ctx, `DELETE FROM server_settings WHERE key = ANY($1)`, b.secrets); err != nil {
		return err
	}
	for key, value := range b.off {
		if cipher != nil && serversettings.SensitiveSettingKeys[key] {
			sealed, err := cipher.Encrypt(value, secret.SettingsAAD(key))
			if err != nil {
				return err
			}
			value = sealed
		}
		if _, err := tx.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, $2)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, value); err != nil {
			return err
		}
	}
	return nil
}

// carryOutboundSettings takes the outbound settings from the live server
// (liveURL, or none for "") and says what it cleared. A cleared bundle
// with a credential (or its address) among liveOwn, the server-specific
// settings the live server supplies afterwards, is the live server's, so it
// is reported as kept; its other settings alone, such as a push relay's
// address while it waits to be registered again, connect nowhere. A bundle
// with a credential among lostOwn, which clearLostSettings already deleted,
// is reported as cleared too, except for the AI provider list alone: every
// server stores one, mostly empty, and this key cannot tell. The binding of
// a provider a job uses still clears that bundle.
func carryOutboundSettings(ctx context.Context, loader DatabaseLoader, dbURL, liveURL string, cipher *secret.Cipher, liveOwn, lostOwn []string, out io.Writer) error {
	carried, cleared, err := loader.CarryOutboundSettings(ctx, dbURL, liveURL, cipher)
	if err != nil {
		return fmt.Errorf("keeping the live server's connections to outside services: %w", err)
	}
	for _, b := range outboundBundles {
		if slices.ContainsFunc(b.secrets, func(k string) bool { return k != config.AIProvidersSettingKey && slices.Contains(lostOwn, k) }) &&
			!slices.Contains(carried, b.name) && !slices.Contains(cleared, b.name) {
			cleared = append(cleared, b.name)
		}
	}
	cleared = slices.DeleteFunc(cleared, func(name string) bool {
		i := slices.IndexFunc(outboundBundles, func(b outboundBundle) bool { return b.name == name })
		if i < 0 {
			return false
		}
		b := outboundBundles[i]
		if !slices.Contains(liveOwn, b.address) && !slices.ContainsFunc(b.secrets, func(k string) bool { return slices.Contains(liveOwn, k) }) {
			return false
		}
		carried = append(carried, name)
		return true
	})
	if len(carried) > 0 {
		_, _ = fmt.Fprintf(out, "Kept this server's connections to outside services in place of the backup's: %s.\n", strings.Join(carried, ", "))
	}
	if len(cleared) > 0 {
		_, _ = fmt.Fprintf(out, "Cleared the backup's credentials for outside services this server does not have, and turned them off; set them up again to use them: %s.\n",
			strings.Join(cleared, ", "))
	}
	return nil
}

// CarryServerSpecificSettings gives the restored database (dbURL) the live
// server's (liveURL's) value of every server-specific setting
// (SettingKindServerSpecific), deleting one the live server does not have
// so its default applies: they describe this server, whichever deployment
// the backup came from, as a selective restore never writes them. Signing
// keys a restore rotates (rotatedSettings) and the plugin provisioning hold
// keep their new values, and so does the server identity with
// keepBackupIdentity (deployment.takesBackupIdentity). It returns how many
// settings it changed.
func (l PGLoader) CarryServerSpecificSettings(ctx context.Context, dbURL, liveURL string, keepBackupIdentity bool) (int, error) {
	// One rule for both reads: a setting left out of the live read and kept
	// in the restored one would be deleted below as one the live server
	// does not have.
	carried := func(key string) bool {
		return carriedServerSpecific(key) && (!keepBackupIdentity || key != serveridentity.Key)
	}
	live, err := allSettingsAt(ctx, liveURL, carried)
	if err != nil {
		return 0, fmt.Errorf("reading the live server's settings: %w", err)
	}
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	changed := 0
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		restored, err := allSettings(ctx, tx, carried)
		if err != nil {
			return err
		}
		for key := range restored {
			if _, keep := live[key]; keep {
				continue
			}
			if _, err := tx.Exec(ctx, `DELETE FROM server_settings WHERE key = $1`, key); err != nil {
				return err
			}
			changed++
		}
		for key, value := range live {
			if v, ok := restored[key]; ok && v == value {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, $2)
				ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, value); err != nil {
				return err
			}
			changed++
		}
		return nil
	})
	return changed, err
}

// carriedServerSpecific reports whether CarryServerSpecificSettings gives
// a restored database the live value of key.
func carriedServerSpecific(key string) bool {
	kind, ok := SettingKindOf(key)
	_, rotated := rotatedSettings[key]
	return ok && kind == SettingKindServerSpecific && !rotated && key != plugins.ProvisionRestoreHoldKey
}

// ServerSpecificSettingKeys lists, sorted, the server-specific settings
// liveURL holds that CarryServerSpecificSettings gives a restored database
// and that supply a connection there (suppliesConnection). cipher (nil for
// none) opens the encrypted ones. The list only decides whether the outbound
// report names a cleared bundle as kept or as one to set up again, so it
// does not follow CarryServerSpecificSettings's keepBackupIdentity: it names
// the server identity even where the restore keeps the backup's, which no
// report lists.
func (l PGLoader) ServerSpecificSettingKeys(ctx context.Context, liveURL string, cipher *secret.Cipher) ([]string, error) {
	live, err := allSettingsAt(ctx, liveURL, carriedServerSpecific)
	if err != nil {
		return nil, fmt.Errorf("reading the live server's settings: %w", err)
	}
	maps.DeleteFunc(live, func(key, value string) bool { return !suppliesConnection(key, value, cipher) })
	return slices.Sorted(maps.Keys(live)), nil
}

// suppliesConnection reports whether the live server's value of a
// server-specific setting key supplies what a restore would otherwise
// report as lost. Nothing is supplied by an empty value, an encrypted one
// cipher (nil for none) cannot open, an AI provider registry that does not
// parse or has no providers (which a server's first start writes), ChatGPT
// credentials with no connected account, or a job binding, which only names
// a provider of the registry.
func suppliesConnection(key, value string, cipher *secret.Cipher) bool {
	if secret.IsEncrypted(value) {
		if cipher == nil {
			return false
		}
		plain, err := cipher.Decrypt(value, secret.SettingsAAD(key))
		if err != nil {
			return false
		}
		value = plain
	}
	switch {
	case key == config.AIProvidersSettingKey:
		registry, err := config.ParseAIProviderRegistry(value)
		return err == nil && len(registry.Providers) > 0
	case key == chatgpt.CredentialsKey:
		return chatgpt.Connected(value)
	case slices.Contains(config.AIProviderBindingKeys(), key):
		return false
	}
	return strings.TrimSpace(value) != ""
}

// allSettingsAt reads the settings of the database at url that keep says to.
func allSettingsAt(ctx context.Context, url string, keep func(string) bool) (map[string]string, error) {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	return allSettings(ctx, conn, keep)
}

func allSettings(ctx context.Context, q queryer, keep func(string) bool) (map[string]string, error) {
	rows, err := q.Query(ctx, `SELECT key, value FROM server_settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		if keep(key) {
			out[key] = value
		}
	}
	return out, rows.Err()
}

// carryServerSpecificSettings gives the restored database the live
// server's own settings, less the server identity where dep takes the
// backup's, and says how many changed and whose identity the restored
// server answers with. keysKept says whether the restore kept app keys, the
// only reason a device signs in by key after taking the backup's identity.
func carryServerSpecificSettings(ctx context.Context, loader DatabaseLoader, dbURL, liveURL string, dep deployment, keysKept bool, out io.Writer) error {
	changed, err := loader.CarryServerSpecificSettings(ctx, dbURL, liveURL, dep.takesBackupIdentity)
	if err != nil {
		return fmt.Errorf("keeping this server's own settings: %w", err)
	}
	if changed > 0 {
		_, _ = fmt.Fprintf(out, "Kept this server's own settings (its address, storage, keys, and infrastructure) in place of the backup's: %d changed.\n", changed)
	}
	switch {
	case dep.same:
	case dep.takesBackupIdentity && keysKept:
		_, _ = fmt.Fprintln(out, identityTaken)
	case dep.takesBackupIdentity:
		_, _ = fmt.Fprintln(out, identityTakenNoKeys)
	default:
		_, _ = fmt.Fprintln(out, identityKept)
	}
	return nil
}
