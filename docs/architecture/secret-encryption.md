# At-rest credential encryption

Silo encrypts third-party integration credentials and other server-owned secrets
at rest. Sonarr/Radarr API keys, S3 keys, watch-sync OAuth tokens, the
Audiobookshelf-compat signing key, and the sensitive `server_settings` entries
are stored as ciphertext in PostgreSQL and decrypted only in memory. The key that
protects them lives **outside** the database, so a full DB dump or compromise
does not expose the secrets.

## How it works

- **Cipher:** AES-256-GCM with a random 12-byte nonce per value. Implemented in
  `internal/secret`.
- **Key derivation:** the data key is HKDF-SHA256–derived from the `SECRET_KEY`
  environment variable with a versioned domain label. `SECRET_KEY` is the
  encryption root; it is never stored in the database.
- **Envelope:** every ciphertext is stored as `enc:v1:<base64url(nonce‖sealed)>`.
  The `enc:v1:` prefix is the version marker (see *Key rotation* below).
- **Row binding (AAD):** each ciphertext is GCM-bound to its logical row via
  additional-authenticated data: `table:column:<row key>` for most per-row columns,
  `server_settings:<key>` for settings. A DB-write attacker therefore cannot move
  a credential blob from one row/column to another: decrypting under a different
  binding fails authentication. The row key is usually the primary key; a few
  columns bind a business key instead: watch-sync tokens and device codes bind
  `provider:user_id:profile_id`, plugin runtime configuration binds
  `installation:config_key`, history-import Connect server-list entries bind the
  session, entry index and `server.ID`, and Plex server-list entries bind the
  session, entry index and `ClientIdentifier`. Notification webhook, server channel
  and email-verification outbox ciphertexts use their own prefixes
  (`notification_webhook:<id>:…`, `server_channel:<id>:…`,
  `notification-email-verification:<id>`). Changing a bound key in SQL makes its
  value undecryptable.
- **Read path:** an empty value stays empty; a non-`enc:v1:` value is treated as
  legacy plaintext and passed through unchanged (so a not-yet-migrated row keeps
  working); an `enc:v1:` value is decrypted and **any** failure (wrong key,
  tampering, truncation) is surfaced as an error — it is never silently used as a
  credential.

## SECRET_KEY

`SECRET_KEY` is **required**. The server refuses to start without it (it fatals
in `config.LoadBootstrap`), and it must be at least 32 characters.

Generate one with:

```bash
openssl rand -base64 48
```

Set it in the deployment environment (or in `.env` for source/dev runs, which
`godotenv` loads at startup). See `.env.example`.

### Back it up — separately from the database

Treat `SECRET_KEY` like a CA private key:

- **Store it outside your database backups.** A DB dump contains only ciphertext;
  the value of at-rest encryption is entirely lost if the key travels with the
  dump.
- Keep it in a secrets manager / sealed secret / password manager, not in the
  repo or in the same bucket as your Postgres backups.
- Rotating the *deployment* (new host, restored DB) requires the **same**
  `SECRET_KEY`. Silo refuses to start on a database encrypted with a different
  one.

### Key loss

Without the `SECRET_KEY` a database was encrypted with, Silo **does not start**
on it. Startup reads every setting and stops at one it cannot decrypt, and
every server has at least one: `auth.jwt_secret`. Restore the original key. The
`manifest.json` of each of Silo's own backups records the check value of the key
it was taken with (`key_check`), and `silo secret check` prints a key's check
value, so you can tell whether a saved key is the right one without showing it.

If the key is gone, do not delete the database. There is no supported way to
start Silo on it, but the key encrypts only credentials and other secrets.
Accounts, profiles, watch history and libraries are not encrypted, so they are
still in the database even if you have no backup to restore.

An unencrypted backup, which is one kept on the server's disk rather than in a
bucket, can be restored into a new install:

1. Copy one backup's folder, the one that holds `manifest.json`, out of the old
   data directory (`config/silo/artwork/backups/<server-id>/<backup>` under
   `SILO_DATA_ROOT` with `docker-compose.yml`): clearing that directory for a new
   install deletes it. Keep the old directory until the restored server works.
   Prefer a nightly or manual backup: one whose name ends in `-before-upgrade`
   holds [only the database](backups.md#restoring-one).
2. Install the same Silo version or a newer one, with a new `SECRET_KEY` and an
   empty data directory. Keep Silo's ports closed to everyone else until the
   restore finishes: anyone who can reach a server with no accounts can create
   its first administrator. Start Silo once, create no account, and move to
   step 3 as soon as it is up.
3. Stop Silo but leave PostgreSQL running, then run the
   [full restore](backups.md#full-restore) with `--accept-lost-credentials`. The
   new key cannot verify the backup, so the command also needs
   `--accept-superuser` when the database role is a superuser, as it is in both
   Compose files. Use it only for a backup you trust. With `docker-compose.yml`,
   where one container runs both, put the backup folder in `config/silo`, owned by
   the `PUID` account, and run:

   ```sh
   docker compose exec silo /command/s6-svc -d /run/service/svc-silo
   docker compose exec silo /command/s6-svwait -D /run/service/svc-silo
   docker compose exec -w /config/silo silo /command/s6-envdir /run/s6/container_environment \
     /command/s6-setuidgid silo silo backup restore --from /config/silo/<backup> \
     --accept-lost-credentials --accept-superuser
   ```

   If it stops because the backup records another storage location (for example,
   the old install used its own artwork path), run it again with
   `--database-only`. The new install must use default local storage, with
   `SILO_ARTWORK_PATH` and the S3 storage settings unset. Unpack the backup's
   files into the default artwork directory:

   ```sh
   docker compose exec silo /command/s6-setuidgid silo tar -xf /config/silo/<backup>/blobs.tar \
     --strip-components=1 -C /config/silo/artwork
   ```

   A backup taken with `backup.include_subtitles` off has no files for subtitles
   downloaded from a provider, and an older one may also lack transcriptions and
   translations: copy `subtitles/` from the old artwork directory too, or they
   stay listed and fail to open.

   When it has finished, `docker compose restart silo` starts Silo again.

Accounts, profiles, watch history and libraries come back as they were when the
backup was taken, and everyone signs in again.

Before you let people back in, check who has access:

- **Access changes made since the backup are undone.** Accounts disabled or
  demoted since then have their old access again, changed passwords go back to
  the old ones, and revoked app keys work again. Review administrators, disabled
  accounts, passwords and devices.
- **Custom access policies come back turned off.** Their restrictions do not
  apply until you review and turn them on. The command names them.
- **External sign-in providers and account links are removed.** Someone who
  signed in only that way cannot sign in until you help them. The command lists
  accounts with no way to sign in. If no administrator can sign in, give the
  Owner or another enabled administrator a temporary password, which they must
  change at the next sign-in. A temporary password alone does not let a
  disabled account in. If no administrator account is enabled, first run
  [`silo owner set <name>`](../admin-users-api.md#server-owner) to make that
  account the Owner, enable it and grant it the administrator role. The first
  command below turns password sign-in on for the server, and the second turns
  it on for that account and prints the password once:

  ```sh
  docker compose exec silo /command/s6-envdir /run/s6/container_environment \
    /command/s6-setuidgid silo silo auth local-login enable
  docker compose exec silo /command/s6-envdir /run/s6/container_environment \
    /command/s6-setuidgid silo silo auth local-login enable -user <name> -temporary-password
  ```

The rest needs work:

- **Credentials for other services are cleared.** The command names the settings
  to enter again, such as the email password and metadata API keys, but not the
  request servers, autoscan connections, subtitle providers, history import
  sources and issue trackers it cleared, so check those pages. All but the
  autoscan connections come back turned off, and email stays off unless the new
  install has it on: turn each on after entering its credentials.
- **Plugins come back turned off** and without their configuration, TMDB and TVDB
  included.
- **Some things are left out:** API keys, pending invitations, invite codes,
  watch-sync connections, Plex and Jellyfin webhook sync, autoscan webhooks,
  audiobook RSS feed links, notification destinations, plugin catalogs you added,
  and proxy and transcode nodes. Add them again; nodes need new keys.
- **Settings that describe the server are the new install's:** public URLs,
  storage, search, AI providers, hardware acceleration, transcode and download
  folders, and the backup schedule and destination. So is any access or delivery
  setting that is stricter there; the command names those.
- **Dialogue processing comes back turned off** on libraries that used it. The
  command names them.
- **Online marker lookups wait** until an administrator finishes the setup wizard.
- **Apps report that the server's key changed** when they connect over the local
  network: that key is [derived from `SECRET_KEY`](backups.md#separate-mode).
- **A `before-upgrade` backup holds no files.** For uploaded artwork, avatars,
  branding and subtitles, copy everything except `backups/` from the old artwork
  directory into the new one while Silo is stopped.

**Backups in an S3 bucket are lost.** Every object of an S3 backup is encrypted
with a key derived from `SECRET_KEY` (HKDF-SHA256, info
`silo/backup-encryption/v1`; see [backups.md](backups.md#encryption)), and
nothing else can decrypt it. That is why the Backups page asks the admin to
confirm an off-server copy of the key before S3 backups start.

## Rollout (automatic backfill)

On the first boot of a binary with at-rest encryption, the primary (migration-running)
node runs an idempotent, best-effort startup backfill that encrypts any
remaining plaintext in place:

1. sensitive `server_settings` keys,
2. the per-table credential columns (subtitles, watch-sync, webhook-sync,
   history-import, including temporary server-list credentials stored in
   session JSON),
3. the two arr `api_key_ref` columns — these are **resolved-then-encrypted**: a
   legacy row that held a `server_settings` reference (e.g.
   `requests.radarr.api_key`) is collapsed to the real credential before being
   encrypted,
4. whole `plugin_runtime_configs.config_value` objects. Plugin config is
   intentionally opaque to the host storage layer: plugins may write undeclared
   keys and manifest annotations may be unavailable or change over time, so
   manifest-selected field encryption cannot fail closed.

The backfill is safe to run repeatedly: already-encrypted values are skipped, and
a per-row guard makes concurrent multi-node boots converge without
double-encrypting. A failed row is logged and left as plaintext (no new exposure)
rather than blocking boot. Proxy/transcode nodes skip the backfill; they read
whatever the primary encrypted. No manual steps are required.

## Rollback / downgrade hazard

Downgrading to a binary that predates at-rest encryption is **not** safe while secrets
are encrypted, because the old binary has no read path: it would read
`enc:v1:auth.jwt_secret` as a literal JWT secret (invalidating all sessions) and
read `enc:v1:`-prefixed integration keys as garbage credentials. It would also
pass the reserved plugin-config envelope object to plugins instead of their
configuration.

To downgrade safely you must first return the affected values to plaintext, for
example:

- Decrypt the sensitive `server_settings` back to plaintext (run a one-off that
  reads each via the encrypting repo and writes the plaintext via the raw repo),
  **or**
- At minimum, clear the `auth.jwt_secret` and `audiobooks.abs.jwt_secret` rows
  in `server_settings` (the admin settings API refuses these keys) so the older
  binary regenerates fresh plaintext keys. This logs everyone out and invalidates
  existing ABS tokens. Re-enter any integration credentials as plaintext.

There is no automatic "decrypt everything" downgrade path in this release; plan
downgrades accordingly.

## Key rotation (future)

The `enc:v1:` envelope and the HKDF domain label are versioned. A future rotation
would introduce `enc:v2:` with a new derived key (and `Decrypt` already dispatches
on the version, returning an explicit error for an unknown version). Rotation is
out of scope for this release; the versioning exists so it can be added without a
data migration of the envelope format.

A rotation must keep old backups restorable. Each backup manifest records the
check value of the key it was taken with (`silo/backup-key-check/v1`), and
encrypted backups need that key's archive passphrase
(`silo/backup-encryption/v1`). A rotation therefore has to keep the old key
available to decrypt backups whose manifest names its check value (or
re-encrypt them), and record the new key's check value in new manifests; the
S3 destination's key confirmation (`backup.s3.key_acknowledged`) asks the admin
to confirm the new key before backups resume.

## Scope and known gaps

Covered: arr (Requests + Autoscan) API keys, S3 keys, all sensitive
`server_settings`, watch-sync tokens and device codes
(`watch_provider_auth_sessions.device_code`), webhook-sync `access_token`,
Autoscan webhook endpoint secrets (`autoscan_webhook_endpoints.secret_ref`),
push device APNs and FCM tokens (`push_devices`), notification webhook and
server channel URLs and signing secrets (`notification_webhooks`,
`notification_server_channels`), plugin notification destination settings
(`notification_plugin_destinations.config_ciphertext`, AAD
`notification_plugin_destination:<id>:config`), queued email-verification messages
(`notification_email_verifications.payload_ciphertext`), plugin instance state
(`plugin_instance_state.state_value`),
history-import admin/session tokens, temporary server-list credentials and
personal run credentials (`history_import_run_credentials.payload`),
subtitle provider `api_key`/`password`,
the Jellyfin-compat session's bridged Silo access/refresh tokens
(`jellycompat_sessions.streamapp_access_token` / `streamapp_refresh_token`),
the ABS signing key, and an external sign-in plugin's per-identity refresh
state (`plugin_auth_identities.refresh_state`, AAD
`plugin_auth_identities:refresh_state:<id>`; an OIDC refresh token, see
[external-sign-in.md](external-sign-in.md#provider-re-check)). After a
`SECRET_KEY` change that state no longer decrypts: it is sent as none, the
OIDC plugin answers `UNSUPPORTED`, and those identities' sessions fall back to
the absolute session age until the person signs in again. A transcode node's
request-signing key (`stream_nodes.node_key_ciphertext`, AAD
`stream_nodes:node_key_ciphertext:<id>`) is written encrypted when it is issued
and has no plaintext backfill; after a `SECRET_KEY` change it no longer decrypts
and the node counts as keyless until an admin issues it a new key (see
[transcode nodes](transcode-nodes.md#node-keys)). Both notes describe a single
value that no longer decrypts. A server whose settings were encrypted with
another key does not start at all (see [Key loss](#key-loss)). Plugin runtime
configuration is encrypted as one opaque
row-bound envelope rather than by manifest field. Consequently, runtime code
must use `RuntimeConfigStore`; database JSON-member queries and indexes are not
supported for `plugin_runtime_configs.config_value`.

Deliberately **not** encrypted (tracked as follow-ups):

- **Equality-looked-up secrets** — these are matched by exact value
  (`WHERE … = $1`), and AES-GCM is randomized, so encrypting them would break the
  lookup. They need a deterministic **blind-index hash** column instead:
  `webhook_sync_connections.webhook_secret`,
  `jellycompat_sessions.token`, and `watch_together_rooms.join_token`.
Excluded (not a gap): `plex_sync_connections.*` is a dead table (zero Go
references); `oauth_completions.token_ciphertext` is no longer written (a completion code opens its session at redemption and stores no tokens), and `oauth_pending_links.payload` is already AES-GCM;
`users.password_hash` and the `*_hash` columns are already hashed.

## API key verifiers

Native API keys contain 256 random bits. `api_keys.key_hash` stores their
SHA-256 hex digest, using the same high-entropy bearer pattern as password-reset
and invitation link tokens. Authentication hashes the presented bearer and looks
up the indexed digest; a stored digest is not itself a usable bearer.
`key_prefix` contains only the existing eleven-character display prefix, or an
empty string for malformed historical keys. Management projections omit both
bearer and digest.
Only creation returns the generated bearer; authentication reads leave the
model's `Key` empty. Scope and current-owner checks remain at their existing
authorization boundaries, including Jellyfin-compatible API-key access.

Migration `20261019181724_hash_api_key_verifiers` hashes historical credentials
without rotating them or changing their configuration revisions. It rebuilds the
unique index after conversion, replaces the credential-identity trigger in the same transaction,
and constrains the stored digest and prefix. Its Down migration refuses a
nonempty key table because the original bearers cannot be recovered.

Release notes for a build containing this migration must require stopping every
old API replica before migration and prohibit restarting one against the migrated
database. Old binaries require the removed `api_key` column; this is not a rolling
upgrade. Follow the existing [backup and rollback policy](../release-versioning.md#backups-and-rollback).
Existing keys keep working with the new binaries, without changes to clients or
integrations. Reverting server code requires verifier-aware authentication or the
existing full-backup recovery procedure, not reconstruction of keys from digests.

This protects current logical rows. It does not scrub pre-upgrade backups,
replicas or archives retaining old WAL, or obsolete PostgreSQL row versions.
Their existing confidentiality and retention requirements still apply.
