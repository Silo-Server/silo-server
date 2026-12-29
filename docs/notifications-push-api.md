# Push notifications API

These operations register devices for push and serve what a push needs to render:
Apple (APNs) installations, Android (FCM) installations, and browser web push
subscriptions. The [notification inbox API](notifications-api.md) covers the
notifications themselves, preferences, destinations and administrator test sends.

> **API lifecycle:** the operations below are the stable `/api/v2` native contract,
> which locks with Silo 1.0. See [the native API contract](architecture/api-contract.md).

The iOS Notification Service extension turns a generic APNs alert into the
real notification text by fetching compact display metadata from the server.
The extension runs in its own process and cannot refresh the app's short-lived
access token, so the server issues it a separate long-lived credential, the
display token, at push registration. Android fetches `GET /api/v2/notifications/{id}`
through the app's normal auth path, which refreshes on `401`, and needs no display
token.

## Mobile delivery retries

The server sends each alert with its attempt ID as the relay idempotency key.
Before the first POST, the worker saves the start time, the registration's
`last_seen_at` and a digest of the relay origin, deployment and destination.
The worker must still hold a live claim after acquiring the row locks
to reserve a send or record its result. If the lease expires, the retry
worker can reclaim the attempt and consult the original relay ledger.

The worker checks the account, profile, token hashes, routing fields and
registration eligibility again when reserving each POST. A changed destination
stops a first submission with `device_changed`. A refresh with the same token
can still replay the key. Database locks end before network I/O, so a change
after reservation can still race a POST. The registration check at finalization
protects the newer device state.

A renewed capability for the same deployment can replay that key.
The sender saves a renewal only if the stored origin, deployment and capability
still match. A concurrent rotation, replacement or clear takes precedence.
A first submission rejected before dispatch can move to a replacement
deployment. For a 401 the sender releases the reservation before credential
recovery. For a 429 from the relay's ingress, deployment or device limiter,
it clears the owner and both timestamps in the transaction that schedules
the retry. The retry keeps the original key and respects `Retry-After`.
A provider limit, an unrecognized 429 or a refusal on replay keeps the
original owner. The sender controls each POST so a transparent HTTP retry
cannot hide a lost reply behind a later refusal.

An earlier server may have sent a claimed row even when its attempt count is
zero. On reclaim, an unknown owner or five minutes or less left in the 24 hour
replay window stops the attempt before credential lookup. The worker also
stops if the destination changed. If the device now belongs
to another account or profile, an unsent attempt records `device_reassigned`.
An attempt with an outstanding submission records `delivery_unknown`.
The worker logs `device_reassigned` with the attempt ID.

A worker with a known owner can retry a temporary credential failure. If it
exhausts its retries with a submission still unresolved, the result is
`delivery_unknown`. The same applies if the first POST loses its reply on
the last available try. An attempt that never submitted a push keeps its
credential error.

A terminal provider rejection ends that attempt. Only a device rejection for
the same registration can disable the device. The server reads
`provider_reason`, `device_action` and the optional APNs `invalidated_at_ms`
from the relay error, with a fallback to older relay messages. If the app
registers the same token again, the sender can still retrieve the result for
the original key. A cached reply settles the attempt. The worker updates
device history or disables a device only if its registration still matches
the original timestamp and destination.

The worker reserves the last five seconds of its lease to record the result.
After locking the attempt, PostgreSQL checks the lease and schedules any retry
in the same write. It uses one clock reading for the normal delay, the relay's
`Retry-After` in seconds or as an HTTP date, and the replay deadline.

The worker stops if a delay exceeds 23 hours or the retry would reach or pass
the original deadline. For example, after two successive provider requests to
wait 12 hours, it records the second refusal immediately. It keeps the
provider's reason because the relay confirmed the result for that key.

If the worker stops locally or later requests hit only admission limits,
the last confirmed provider refusal still describes the attempt. Before a
new POST, the worker clears the stored reply in the reservation transaction.
It restores the earlier refusal only when the new request could not have
dispatched. A target mismatch during a server identity outage is one such
refusal. A crash or lost reply leaves delivery uncertain until the relay
answers for that key again.

When a bound attempt stops locally, the worker keeps the full stored
message, HTTP status and relay request ID. It uses the local explanation
as the failure message only if the attempt has no saved message. The worker
logs the stop reason with the attempt ID and, for a known admission limit,
the limiter code. The worker keeps unfamiliar codes out of the log.

During backoff, `upstream_reason` holds the last error code. If the worker
closes the attempt as `delivery_unknown`, it saves the code that this
classification replaces in `relay_error_code`. This includes an unfamiliar
429 code from a proxy. A confirmed provider refusal keeps its original
`upstream_reason`. The sender never uses `relay_error_code` to decide
whether to retry or retire a device.

A replay can fail before the relay consults its ledger. For example, an
ingress limit can return 429 even if the original push was accepted. When
retries run out, that refusal, a gateway timeout or a dispatch still in
progress leaves the earlier delivery unknown. If the final POST gets a
refusal, the attempt keeps its HTTP status and relay request ID when
available, with the refusal code and message in `failure_message`. The relay's
`upstream_rate_limited`, `upstream_auth_error` and `upstream_unavailable`
responses report a known failure for that key. Neither kind of failure
changes the registration.

### Queue compatibility

The dispatcher, retry sweep and administrator test sends share the same
relay ownership contract. Earlier workers ignore `relay_owner`. They can
replay an alert accepted by deployment A through deployment B, whose
ledger has no record of it.

A nonempty `relay_owner` binds the attempt to its original ledger. Only a
compatible worker can settle a bound attempt or a legacy retry with a
`NULL` owner. That rule includes active claims and retries in backoff, even
when `attempt_number` is zero. An empty string permits a first submission.
Clearing a binding or resetting the outcome to `pending` loses the distinction.

Queue state alone cannot establish database compatibility across releases.
Under the [release policy](release-versioning.md#backups-and-rollback),
release notes specify which versions can share a database. The
[user manual](https://siloserver.org/docs/updates#if-the-update-fails)
covers recovery from a failed update.

## Discovery

```
GET /api/v2/notifications/capabilities
```

```json
{
  "apple_push": {
    "available": true,
    "provider": "silo_relay",
    "supported_modes": ["private_push", "in_app_only"],
    "display_token": true
  }
}
```

`apple_push.display_token` is `true` when Apple push registration returns a
display token. The field is optional and absent means false. `android_push` never
carries it.

`GET /api/v2/devices/push/apple/capabilities` reports `registration_available`
(local ordered registration storage and current-login validation are configured;
it does not assert provider delivery, or that every API node runs the ordered
writer) and `installation_reset_available` (see
[Reset after a lost installation key](#reset-after-a-lost-installation-key)).

## Apple registration

```
POST /api/v2/devices/push/apple
Authorization: Bearer <access token>
X-Profile-Id: <profile>
X-Push-Installation-Key: <installation secret>
X-Push-Generation: <positive decimal int64>
```

`registerApplePushDevice` takes an `ApplePushRegistrationBody` (`device_id`,
`apns_token`, `apns_topic`, `apns_environment`, and optional `push_mode`) and the
ordered-installation headers `X-Push-Installation-Key` and `X-Push-Generation`,
whose format and ordering rules are described under
[ordered Android registration](#ordered-android-registration). It returns `200` with an
`ApplePushRegistrationReceipt`. When the server can mint one, the receipt carries
the display credential:

```json
{
  "id": "01M...",
  "generation": "3",
  "server_device_id": "...",
  "enabled": true,
  "removed": false,
  "push_mode": "private_push",
  "display_token": "<jwt>",
  "display_token_expires_at": "2026-10-03T00:00:00Z",
  "server_id": "3f2a9d5e-6b1c-4c7e-9a0d-2f4b8c1e7a35"
}
```

- `server_id` is the identity `getServerIdentity` reports. Each push from this
  server carries it as `silo_server_id`, with the registering profile as
  `silo_profile_id`, beside `silo_delivery_id`. A device signed into several
  servers or profiles keys each display credential by that pair and fetches
  from the server and profile a push names. The receipt omits `server_id` when
  the server cannot read its identity, and older servers never send it; pushes
  then carry neither key, and the client keeps using its active server and
  profile.

- `display_token` is a JWT with `token_type: "apple_push_display"`, bound to
  the registering user, login session, and profile.
- Its lifetime follows the server's refresh-token expiry (30 days by
  default). Re-register before `display_token_expires_at` to renew it; the
  Apple client re-registers a week ahead.
- Both fields are omitted when the server cannot mint a token. Clients must
  fall back to the access token in that case.
- `registerApplePushDevice` requires a current login session, so an API key
  (`sa_` prefix) gets `403 permission_denied`.

Store the token where the extension can read it (the Apple client uses the
shared Keychain access group) and clear it on sign-out, server removal, or
profile change. The server revokes it implicitly when the login session is
revoked or expires.

### Apple registration authority, ordering and replay

Registration requires a current expiring access login session, a verified
selected profile (including its PIN proof where required), and the demo write
guard. API keys, display tokens and sessionless access are not registration
authority. The server checks the current session, account and profile policy
before registering and again after any database lock wait.

`apns_environment` is `production` or `sandbox`, `apns_topic` is
`org.siloserver.silo`, and `push_mode` is `off`, `in_app_only` or `private_push`.
`X-Push-Installation-Key` and `X-Push-Generation` follow the Android rules:
persist both before sending, keep the installation key across account and profile
switches, and advance the generation only for a new registration intent. After an
uncertain response, replay the exact original request; do not read, rebase or
advance its generation automatically. Neither value belongs in logs or URLs.

The installation record holds the positive generation, a digest of the intent
(account, profile, token, environment, topic and push mode) and the installation
key hash, committed atomically with the APNs device row. A first registration
cannot take over an existing registration that belongs to another account. Later
writes need the original installation key. A stale generation, or a changed
intent at the same generation, returns `409`; a key that does not match returns
`403`; malformed fields or generation return `422`. None of them replaces the
registration.

An exact replay reads the current row. It keeps a provider-disabled row disabled
and reports a deleted row as `removed: true`, without restoring it or advancing
the generation. A newer generation creates a fresh device row identity, and
cascades retire the old row's queued delivery attempts, so a late provider result
addressed to the old row cannot disable its replacement. A request already sent
to a provider cannot be recalled. Profile deletion deletes the device rows but
keeps the installation's ordering record.

A current enabled registration's receipt may carry `display_token` and
`display_token_expires_at`; an unchanged accepted intent renews them without
advancing the generation or rewriting the registration. The server issues the
token under the installation and device locks, so a newer registration cannot
overtake it, and returns none when the transaction fails. Disabled or removed
receipts omit both fields. A signing failure still returns the accepted
registration without them, and the extension falls back to the access token.
Responses are `no-store`.

The display token keeps its account, login session and profile scope and
lifetime. It is not bound to the device, and a replacement registration does not
revoke tokens issued earlier: the registration is current when the token is
issued, not for its whole lifetime. The client checks that the account and
profile it captured are still current before storing a receipt, clears a stored
display token when the receipt is disabled or removed, and keeps the original
request for an explicit renewal or retry. The web client does not register Apple
devices.

## Delivery follows the login

A registration records the login session that made it. Once that session ends,
by sign-out, revocation, a password change, an admin, or expiry, the server sends
nothing more to the device, including attempts already queued, which fail with
reason `login_session_ended`. Notification retention then deletes the registration
and its token. The next sign-in registers again at a newer generation.

A registration with no recorded session keeps delivering: an API key has none, and
neither does a registration made before the server recorded them. An Apple client
fills it in when it renews its display token, which can be weeks later. An Android
client registers once more at a newer generation when capabilities report
`binds_login_session`, because a replay of its current generation records nothing.
A registration stays unbound until then.

A device that is already signed out can never fill it in, so notification retention
also deletes an unbound registration when the device has no live login. Because
deleting a working phone's registration stops its push until its next sign-in, it
does this only when all of these hold:

- The account holds no API key.
- No live login, on any account, names the device.
- Either the account has no live login at all, or, for Apple, a login of this account
  naming the device was live at the registration's last write and has ended, and no
  live login of the account lacks a device ID.

A full restore carries registrations but no logins, so the first retention run after
one deletes every unbound registration on an account that has not signed in again and
holds no API key. Those phones have to sign in again anyway, and that registers them.

Some signed-out phones can't be told apart from working ones, so they stay unbound
and keep delivering until they sign in again or the conditions above start to hold:

- An Android login does not name its push device, so an Android registration on an
  account still signed in anywhere else waits until that account's last login ends.
- The Apple condition needs the ended login's row, which cleanup deletes once the
  login's expiry passes. An Apple phone on an account signed in elsewhere is not
  matched if that row is gone or names no device, or if another live login of the
  account names no device.

The device IDs read here are client-supplied and authorize nothing; this sweep only
uses them as evidence, and only to stop push to the account's own registrations.

## Profile set wake

When the server records an edit to a profile from an account's profile set
(see [Edits made on this server](auth-api.md#edits-made-on-this-server)), it
wakes every registered, enabled phone of the account whose login is
live, on the platforms whose push delivery is on, up to 20: those a push was
most recently accepted for, then the most recently registered. The app should read
`GET /api/v2/profiles/set` when woken.

The relay request is the one an alert uses, with:

- `mode`: `background_wake` instead of `private_alert`. The relay sends APNs a
  background push (`content-available`, push type `background`, priority 5) with
  no alert, and FCM a normal-priority data message whose `silo_mode` is
  `background_wake`.
- `collapse_id`: `profile-set` for every wake, so a phone that was offline gets
  one.
- `delivery_id`: the attempt's own ID, as for a test push with no notification.
  It names no notification, and `GET .../display/{delivery_id}` answers `404`.
- `server_id` and `profile_id` as for any push. `profile_id` is the profile the
  device registered under, not the profile that changed.

The push carries nothing else and shows nothing. The server sends at most one
wake a minute per account, across all API servers; an edit inside that minute
sends nothing more, and the app learns of it from the next wake or when it
opens. Attempts are recorded with trigger `profile_set`. A wake is sent once
and never retried: a missed one is repaired by the next edit or by the app
opening. A wake sends up to four phones at once and gives its relay requests
30 seconds; a last write of up to five seconds then records every phone it
didn't reach in that time as failed. If that last write itself fails or times
out, the server logs it and those rows stay in flight until the notification
retention task marks them failed once they are ten minutes old (by default it
runs daily; the schedule can be changed). Nothing sends them meanwhile. A
later wake may reach such a phone.
Wake attempts are deleted after seven days.
Apple delivers background pushes at its discretion and not at all to an app the
person force-quit, so an app must still read the set when it opens.

## Reset after a lost installation key

The server binds an Apple installation (`device_id`) to the installation key and
account of its first ordered registration. An app that loses the key keeps its
`device_id` but sends a new key, for example after a reinstall, and every
registration is refused. When the refused account is the one that owns the
installation, the refusal is `403` with the problem type
`push_installation_key_mismatch` instead of `permission_denied`; the status and
the refusal are otherwise the same. Any other account still gets
`permission_denied`, so the code says nothing about who owns a `device_id`.

`GET /api/v2/devices/push/apple/capabilities` reports
`installation_reset_available: true` when the server can reset an installation.
On `push_installation_key_mismatch` the app resets its own installation:

```
POST /api/v2/devices/push/apple/reset
Authorization: Bearer <access token>
X-Profile-Id: <profile>
X-Push-Installation-Key: <the app's current installation secret>

{"device_id": "<installation device_id>"}
```

`resetApplePushInstallation` needs a current login session of the account the
installation is bound to, from any of its profiles. Display tokens and API keys
are refused. Under the installation lock it deletes the installation's Apple
push rows, which also drops their queued delivery attempts, clears the
generation, and stores the hash of the sent key in place of the old one. The
installation stays reserved for the account until that account registers
again: another account's ordered or legacy registration for the `device_id` is
still refused. It answers `200`:

- `{"reset": true}` when it cleared a binding.
- `{"reset": false}` when there was nothing to clear: the server has no ordered
  record for that `device_id`, or the installation is already bound to the sent
  key. The second case makes a retry safe: a reset repeated after its answer
  was lost leaves the registration that followed it alone, and that
  registration's generation still orders later intents.
- `403 permission_denied` when another account owns the installation, when
  `X-Push-Installation-Key` is not a canonical installation key, or when the
  credential is not a current login session. Nothing changes.

Then register again with the same key the reset carried. The cleared
installation accepts any positive generation, so the app can restart its counter
at 1. A provider request already sent cannot be recalled, and a registration
from the same account that reaches the server after the reset binds the
installation, as a first registration would, unless a retirement reached it
first (see "Retirement without a session"). The app should send the reset and the registration after
it on the same serialized path as its other registrations for that device. A
registration with an older key that is still in flight can otherwise bind first,
and the next registration with the new key gets `push_installation_key_mismatch`
again; the app recovers by resetting on that later attempt.

The retained-owner guarantee requires every API writer sharing the database to
enforce it. Upgrade all API replicas before allowing reset requests. An older
writer can treat a cleared generation as an unowned installation and overwrite
the reserved account. A reset or retirement that an older writer handles stores
no fence, so a late registration can still bind there. `installation_reset_available` describes the responding
server; it does not certify that other replicas have been upgraded. Recovery to
an older release must follow the [backup and rollback policy](release-versioning.md#backups-and-rollback),
restoring the pre-upgrade database instead of running older writers against
reservations created by reset.

## Retirement without a session

```
POST /api/v2/devices/push/apple/retire
X-Push-Installation-Key: <installation secret>
X-Push-Generation: <positive decimal int64>

{"device_id": "<installation device_id>"}
```

`retireApplePushInstallation` stops delivery to an installation when the app no
longer has a login session, for example after it removed this server and
discarded its session before a `push_mode: "off"` registration got through. The
route is public: the installation key is the only authority, checked against the
hash stored at registration. It spends the `apple_push_retire` per-IP rate-limit
budget.

Use the next unused generation, the same counter registration uses. The
retirement becomes the installation's newest intent:

- A higher generation than the stored one deletes the installation's Apple push
  rows, which also drops their queued delivery attempts, and returns `200`
  `{"generation": "<sent generation>", "removed": true}`. A provider request
  already sent cannot be recalled.
- Replaying the newest retirement exactly returns the same `200` and writes
  nothing.
- A lower generation, or the stored generation when it belongs to a
  registration, returns `409`. A late retirement therefore never removes a
  newer registration.
- A key that does not match the stored hash returns `403`, as registration does.
- An installation the server has no ordered record of returns `200` with
  `removed: true` and writes nothing. Without a stored key the server cannot
  authorize removal, so a legacy unordered registration for that `device_id` is
  left in place.
- An installation its owner reset returns `200` with `removed: true`. When the
  sent key is the one the reset carried, the server stores the generation as a
  fence, so a registration sent before the retirement that arrives after it gets
  `409` instead of turning pushes back on. Any other key writes nothing, as for
  an installation with no ordered record. Legacy unordered rows are left in
  place, as above.

The server keeps the key hash and owner. To receive pushes again, register
through `registerApplePushDevice` with the same key and a higher generation.

Retirement does not revoke the login session, so a display token minted for that
session keeps working until the session is revoked or expires. No pushes reach
the installation after retirement, so the extension has no reason to use it.

## Display fetch

```
GET /api/v2/notifications/push/apple/display/{delivery_id}
Authorization: Bearer <display token or access token>
```

`getNotificationApplePushDisplay` returns a compact `NotificationPushDisplay`:

```json
{
  "delivery_id": "01M...",
  "title": "Severance",
  "body": "New episode · S02E01 · Hello, Ms. Cobel",
  "thread_id": "series:series-1",
  "category": "episode_available",
  "url": "/item/episode-1"
}
```

Authentication rules for this route only:

| Credential | Behavior |
|---|---|
| Display token in `Authorization` header | Accepted. The profile comes from the token's claims; `X-Profile-Id` and `X-Profile-Token` are ignored. PIN verification is skipped because the token was issued to an already verified profile session. The login session must still be valid, and the profile must still exist and belong to the user (a deleted profile's token returns `404`). |
| Display token in `?token=` query | Rejected with `401`. Long-lived credentials must not appear in URLs. |
| Access token | Accepted through the normal chain: `X-Profile-Id` is required and PIN-protected profiles need `X-Profile-Token`, as before. |
| Refresh token or API key | `401` / normal API key handling; neither is a display credential. |

`404` is returned when the delivery does not belong to the
authenticated profile. Responses use `Cache-Control: no-store`. Delivery IDs are
opaque strings: the store mints ULIDs, so clients must not validate them as UUIDs.
Every other operation rejects a display token. A display token spends rate-limit
budget once, after its signature checks out and before its login session is looked
up; a credential that does not validate is refused without spending any. The read
neither marks the notification read nor sends a push. Jellyfin compatibility has
no display-token flow.

An administrator test push names the profile's newest notification, so this
fetch returns that notification's display data. A test sent to a profile with
no notification names its own attempt ID instead, and the fetch returns `404`;
keep the generic text in that case. Android's `getNotification` fetch behaves
the same way.

## Ordered Android registration

`GET /api/v2/notifications/push/devices/capabilities` reports `platforms`
(`["android"]`), `binds_login_session` (see "Delivery follows the login"),
`installation_reset_available` (optional, absent means false; see
[Android reset after a lost installation key](#android-reset-after-a-lost-installation-key)), and
`registration_available`, which says whether local registration storage is
configured. It requires the acting login/profile. `registration_available`
is independent of relay delivery availability; use notification capabilities
for delivery configuration. Apple registration and browser web push remain
separate contracts.

`POST /api/v2/notifications/push/devices` takes `device_id`, `platform: "android"`,
`token`, and optional `push_mode` (`private_push` by default, `in_app_only`, or
`off`). Both POST and `DELETE /api/v2/notifications/push/devices/{device_id}`
require these headers in addition to captured login/profile credentials:

- `X-Push-Installation-Key`: a cryptographically random 32-byte secret encoded as
  unpadded base64url (43 characters). Persist privately for this server and device
  installation. Keep it across account/profile switches; never put it in a URL,
  log, settings sync, or receipt.
- `X-Push-Generation`: a positive canonical decimal int64 string. Persist a
  strictly increasing generation for each new registration/removal intent across
  account/profile switches. Serialize allocation before dispatch and retain the
  exact generation, payload and captured authority through uncertainty. Never
  allocate a new generation merely to retry a request.

POST returns `200` with string `generation`, `registration_id`, `server_device_id`,
the accepted `push_mode`, and `server_id`, which names the server in this
server's pushes exactly as in the Apple receipt. This acknowledges registration storage, not provider
acceptance or successful delivery. DELETE returns bodyless `204`. The latest
exact command may replay with the same receipt and no device rewrite, re-enable,
last-seen refresh, or provider request. A lower generation or same generation with
a different account/profile/token/mode/verb returns `409`. A newer registration
may transfer this installation to another authenticated account/profile using
its existing installation key. Removal must still belong to the current
account/profile; stale removal cannot delete a later registration. Invalid
installation proof returns `403`; malformed fields/generation return `422`.

Bootstrap may bind an unclaimed installation or one whose legacy Android rows
belong to the acting account. It cannot take over a legacy row belonging to a
different account. Initial removal additionally requires the existing profile.
Bind while the existing account is selected; do not resolve a conflict by
silently changing ownership or replaying under another account. An app that
lost its installation secret recovers through the owner reset
([Apple](#reset-after-a-lost-installation-key),
[Android](#android-reset-after-a-lost-installation-key)): the account that owns
the installation clears it and registers again with the new key. Resetting the
generation counter without losing the key, or exhausting int64, has no recovery
path on either platform. Native persistence must handle those states
explicitly without sending guessed replacement credentials.

The installation authority, last intent and generation survive device-row and
profile deletion. Removal keeps a tombstone. Changed registrations receive new
device-row identities and retire old pending/retry attempts transactionally.
Provider results update only their original device-row ID, so a delayed terminal
failure cannot disable its replacement. Existing sender retry/delivery behavior
for a current registration is unchanged. A provider call already in flight cannot
be unsent; this contract does not guarantee immediate remote-delivery revocation.

Deploy the migration and guarded writer code to every API node before
activating ordered native registration; older binaries that do not acquire the
installation lock are not safe concurrent writers. No existing installation is
enrolled by the migration.

### Android retirement without a session

```
POST /api/v2/notifications/push/devices/{device_id}/retire
X-Push-Installation-Key: <installation secret>
X-Push-Generation: <positive decimal int64>
```

`retirePushDevice` stops delivery to an Android installation when the app no
longer has a login session, for example after it removed this server or signed
out and cleared its login before `unregisterPushDevice` got through. It takes no
body. The route is public: the installation key is the only authority, checked
against the hash stored at registration. It spends the `android_push_retire`
per-IP rate-limit budget.

Use the next unused generation, the same counter registration and removal use.
The retirement is an ordered removal at that generation on behalf of the
installation's stored account/profile:

- A higher generation than the stored one deletes the installation's Android
  push rows, which also drops their queued delivery attempts, and returns `200`
  `{"generation": "<sent generation>", "removed": true}`. A provider request
  already sent cannot be recalled.
- The stored generation returns the same `200` and writes nothing when the
  stored intent is a removal or retirement, so a replay after a lost response is
  safe. `unregisterPushDevice` at that generation also replays for the stored
  account and profile; another profile gets `409`. A retirement that fenced a
  [reset](#android-reset-after-a-lost-installation-key) installation has no
  stored profile, so there any profile of the owning account may send it.
- A lower generation, or the stored generation when it belongs to a
  registration, returns `409`. A late retirement therefore never removes a
  newer registration.
- A key that does not match the stored hash returns `403`, as registration does.
- An installation the server has no ordered record of (unknown, or registered
  before ordered registration at generation 0) returns `200` with
  `removed: true` and writes nothing. Without a stored key the server cannot
  authorize removal, so an unordered registration for that `device_id` is left
  in place.

The server keeps the key hash and owner. To receive pushes again, register
through `registerPushDevice` with the same key and a higher generation.

### Android reset after a lost installation key

Android follows the [Apple reset](#reset-after-a-lost-installation-key). When
the account that owns an installation registers or removes with a different
installation key, as after a reinstall or cleared app storage, the refusal is
`403` `push_installation_key_mismatch` instead of `permission_denied`. Any other
account still gets `permission_denied`.

```
POST /api/v2/notifications/push/devices/{device_id}/reset
Authorization: Bearer <access token>
X-Profile-Id: <profile>
X-Push-Installation-Key: <the app's current installation secret>
```

`resetPushDeviceInstallation` takes no body and no generation. It needs a
current login session of the account the installation is bound to, from any of
its profiles; display tokens, API keys and a session another app's key opened
are refused. Under the installation lock it deletes the installation's Android
push rows, which also drops their queued delivery attempts, clears the
generation and stored intent, and stores the hash of the sent key. The
installation stays reserved for the account until that account registers
again: another account's ordered or legacy registration for the `device_id` is
still refused. It answers `200`:

- `{"reset": true}` when it cleared a binding, or replaced the key of an earlier
  reset that no registration has followed yet.
- `{"reset": false}` when there was nothing to clear: the server has no ordered
  record for that `device_id`, or the installation is already bound to, or reset
  with, the sent key. A reset repeated after its answer was lost therefore leaves
  the registration that followed it alone, and that registration's generation
  still orders later intents.
- `403 permission_denied` when another account owns the installation, when
  `X-Push-Installation-Key` is not a canonical installation key, or when the
  credential is not a current login session. Nothing changes.

Then register again with the same key the reset carried. A cleared installation
accepts any positive generation, so the app can restart its counter at 1. When
the answer was `false` because the installation is already bound to the key, use
the next unused generation instead. A retirement sent with that key before the
owner registers again stores its generation as a fence: a registration still in
flight at or below it is refused with `409`, and the next registration needs a
higher generation. A retirement with any other key writes nothing.

A provider request already sent cannot be recalled. A registration from the same
account that reaches the server after the reset binds the installation whichever
key it carries, unless a retirement reached it first. The app should send the
reset and the registration after it on the same serialized path as its other
registrations for that device. A registration with an older key that is still in
flight can otherwise bind first, and the next registration with the new key gets
`push_installation_key_mismatch` again; the app recovers by resetting again. The
same upgrade rule as the Apple reset applies: every API writer sharing the
database must run a release with this reset before apps use it.

## Web push

Browser subscriptions are profile-scoped registrations of a browser's push
endpoint. The Android installation key and generation and the Apple display token
do not apply to them.

### Remove a browser subscription by row ID

`DELETE /api/v2/notifications/web-push/subscriptions/{id}` (`deleteNotificationWebPushSubscription`) requires authenticated profile authority and removes only the matching profile's server registration. It returns bodyless `204`, including for absent or foreign-profile IDs. Repeating deletion naturally converges; a concurrent subscription is an opposing write, with no generation-order guarantee. Missing web-push storage returns `503`.

The settings list action captures account/profile/PIN authority, sends once without authentication replay, and refreshes only its exact scoped cache after a successful current-authority response. It does not call browser unsubscribe, revoke permission, or cancel a provider call already in flight. Browser subscription creation and endpoint unsubscribe retain their separate lifecycle; Android installation credentials and Apple display credentials do not apply to this operation.

### Unsubscribe this browser by endpoint

`POST /api/v2/notifications/web-push/unsubscribe` (`unsubscribeNotificationWebPush`) takes `{ "endpoint": "<browser endpoint>" }` under authenticated profile authority and returns bodyless `204`. Removal uses the account and endpoint, including a subscription reassigned to a sibling profile; it cannot remove another account's registration. An absent endpoint row returns `204`, invalid input `422`, and unavailable storage `503`.

This operation is **non-retryable**: a delayed repeat can remove a newer registration for the same endpoint. It has no generation/tombstone protocol. The browser captures authority before discovery, sends once without authentication replay, and waits for successful server removal before invoking local unsubscribe. HTTP failure or uncertainty leaves the local subscription discoverable; no automatic retry or reconciliation is claimed. An explicit later disable is a new user decision against current state. Authority replacement prevents subsequent local unsubscribe and scoped UI publication. Browser-side failure after server success is surfaced; already-running browser/provider operations cannot be cancelled by this authority check. Server removal does not revoke browser permission or cancel an external provider send already in flight.

### Register this browser

`POST /api/v2/notifications/web-push/subscriptions` (`subscribeNotificationWebPush`) takes the browser's `endpoint`, `keys.p256dh`, `keys.auth`, and optional `device_name`. Authenticated profile authority is required. The existing service validates a public HTTPS endpoint and registers or reassigns it to the current profile. `201` returns the subscription view used by the list; encryption keys remain write-only. Invalid input returns `422`, unavailable storage `503`. The request body is bounded to 16 KiB.

Registration records the caller's login session on the row, replacing any earlier one, including when the endpoint moves to another account. See "Browser delivery follows the login" below.

Registration is **non-retryable**. The existing endpoint upsert may re-enable delivery or replace a newer profile/token intent; it is not an ordered installation protocol. Existing provider callbacks and registration identity behavior remain unchanged, including the absence of generation-based late-callback isolation. The response describes stored registration state, not successful delivery. Android installation keys/generations and Apple display-token renewal do not apply.

The browser captures authority before permission and checks it after each service-worker/subscription await and HTTP response. It sends once without authentication replay and publishes only under the captured authority. An already-issued browser or server operation cannot be undone by these checks. Failure or uncertainty does not trigger automatic retry, local unsubscribe, or compensating server removal; such compensation could remove a newer intent. Browser permission and local subscription may therefore remain after a failed registration.

### Browser delivery follows the login

A subscription records the login session that last registered it. Once that session ends, by sign-out, revocation, a password change, an admin, or expiry, the server sends nothing more to the browser, including attempts already queued, which fail with the message `login session ended`. Notification retention then deletes the subscription and its keys. There are no test sends for web push. A session that no longer exists counts as ended: backups carry `web_push_subscriptions` but leave `auth_sessions` out. A subscription with no recorded session keeps delivering while its account still has a live login or an API key: an API key has none, and neither does a subscription made before the server recorded them or one carried through a restore of a backup taken before then. Once the account has neither, retention deletes it too; the web app does not bring that one back, so its owner turns push on again in Settings.

The web app registers again on its own, so push survives a fresh sign-in. Once per sign-in and profile, after the page's first content, it sends the browser's existing subscription through the registration operation above if the server lists that endpoint under the current profile, or if this browser remembers enabling it for the current account and profile (`localStorage`, kept across sign-out, cleared by disable). This also binds a subscription made before the server recorded logins. It never registers for anyone else: someone else signing in on the same browser gets no push until they turn it on, and the endpoint stays with its owner until then. Permission is never requested. The automatic send is still a single attempt without authentication replay; a failure waits for the next page load. Impersonated sessions skip it.

The remaining gaps follow from where the web app runs. A subscription made before the server recorded logins stays unbound, and keeps delivering after a revoke while the account is signed in anywhere else, until the web app next loads in that browser under its account and profile. After a fresh sign-in under a sibling profile, the subscribed profile's push stays stopped until that profile is next active in the browser. A subscription removed from another device is forgotten only when this browser next loads during the same login; if it signs in again first, the removal is undone.
