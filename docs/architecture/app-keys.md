# App keys

An app can sign in to an account with a key it holds instead of a password.
This document covers the rules the server keeps for that: what it stores, how
it verifies a signed request, who may do what, and what ends a key. The wire
format (signed messages, the sealed reply, the canonical address forms) lives
in `internal/appkeys`, with every constant in `protocol.go`. Storage and
revocation are in `internal/auth/app_key_repository.go`, sign-in in
`internal/auth/app_key_sign_in.go` and `app_key_session.go`, and the
operations in `internal/apiv2/app_keys.go`, `app_key_sign_in.go` and
`app_key_manage.go`. The operation contract is in
[auth-api.md](../auth-api.md#app-key-sign-in).

The server never sees a private key: it stores only public keys, and the
private halves stay on the devices.

## Enrollment and returning devices

Integrated and API servers read `SILO_SYNC_ENABLED` at startup. When it is
unset, empty or false, the router selects `ExistingAppKeysOnly`. Setting it
to `true` selects `AllowAppKeyEnrollment` for eligible accounts on that
server. A malformed value stops startup. This choice stays local to the
process and survives settings reloads. It has no database row or admin
control.

Use the same value on every API replica. Recreate the containers or restart
the processes together when changing it. During a mixed rollout, one
replica may still accept enrollment or an unexpired code after another
has stopped offering it.

The web client checks the API capabilities for each action. The API also
enforces the enrollment policy on every request, including those from a
client with stale capabilities. Closing enrollment stops new setup, app
codes and grant redemption. People who already use Sync can still sign in,
recover with an existing person key, approve a replacement device and
revoke a lost one. After an administrator removes the person key, a session
opened by a remaining personal device key can set a new one.

The administrator's `auth.app_key_sign_in` switch and demo mode still
take precedence. Turning off app key sign-in ends existing key sessions.
Closing enrollment alone keeps them working.

## Two kinds of key

- **Person key.** One per account at a time. It vouches for the account's
  device keys. An account holds at most one person key that is not revoked
  (a partial unique index on `auth_person_keys.user_id`).
- **Device key.** One per app install on an account. It opens login sessions.
  `kind` is `device` for an app's own install, or `app` for another app the
  person allowed. `status` is `active`, or `pending` and `denied` for a key
  waiting for, or refused, an approval.

Both kinds use ML-DSA-44. A key's public identity is a commitment, the
SHA-256 digest of its 1312-byte verification key. Its ID is the first 16
bytes of SHA-256 of that commitment. Both travel as base64url without padding.

## Sync v2 key retirement

Migration `20261216130210` preserves every v1 key row and revokes all
65-byte keys and the sessions their device keys opened. A v1 public key
cannot identify an ML-DSA verification key, so each device needs fresh
enrollment. The down migration fails while v2 rows exist. It never
reactivates a key or a session.

Startup applies the migration even when `SILO_SYNC_ENABLED` is false.
The [last sign-in method check](#keys-are-never-the-only-way-in) only runs
on settings writes. Accounts with only v1 keys lose access. Before migration,
`GET /api/v2/admin/sign-in/accounts-at-risk?change=app_keys_off` identifies
these accounts. Afterwards the query excludes revoked keys and can return
an empty list. A [sign-in link](#sign-in-links) can still offer password
setup when enrollment is closed and local sign-in is allowed.

See the user manual for [upgrade and account recovery](https://siloserver.org/docs/updates)
and [restoring a backup](https://siloserver.org/docs/backup-restore).

## Storage

Direct connection enrollments in Redis can survive a restart. Before the
engine starts, the server withdraws entries still owned by v1 sessions
revoked within the enrollment lease. A renewal by another session stays
active. If cleanup fails the ticket expires within ten minutes.

A restore onto the same deployment copies live credentials before the
startup migrations run.
When it carries v2 keys into a v1 backup, it retires the old keys and
updates both key constraints in the restore transaction. Startup can
then run the migration normally.

`auth_person_keys` and `auth_device_keys` hold the commitment, its key ID, the
account, how the key was enrolled (`enrolled_via`) and when it was created
and revoked. A device key also has a name and platform for display, the
person key that vouched for it (`person_key_id`), and when it last signed in.

Each key row records whether the session that enrolled it came from a provider
identity: `identity_id` while that identity exists, and `provider_bound`, which
stays true after the identity row is deleted.

Each key row also records `enrolled_ip_address`, the client address of the
request that enrolled it. It is the value the login session that request opens
records as `ip_address`: the address the client-address middleware resolved,
which reads forwarding headers only from `clientip.trusted_proxies` and
otherwise takes the connection's peer. Replacing the person key opens no
session and records the same resolved address. The one difference from the
session row: when the resolver could not tell the client and answered the
unspecified address (`0.0.0.0` or `::`), the key row stores none, where the
session row keeps that value. A key enrolled before the column existed, or
whose address was unknown, has none, and the key lists show an empty
string. The key lists that show it are refused to a
session opened by device sign-in or by another app's key, like the session
list's other sessions' addresses. Like `auth_sessions.ip_address` it is
personal data, and it travels in backups with the rest of the key row.

Every way a key or an approval in advance comes to exist writes a domain
audit row on the account in the transaction that makes it, so a rolled-back
or refused call leaves none: `user.app_keys_enrolled` (enroll from a
session), `user.person_key_replaced`, `user.device_key_introduced`,
`user.app_code_issued`, `user.app_code_redeemed` (both kinds of code),
`user.app_grant_redeemed` and `user.device_sign_in_preapproved`. A row names
keys by their IDs and an app code by its kind and expiry, never a code, a
hash or a secret; the enroll and replace rows also carry
`session_opened_via`, whether the session that made the change was opened by
a password, a provider or a device key. The fields are listed in
[admin-api.md](../admin-api.md#account-and-permission-audit-details).

- **A public key is enrolled once per server.** `public_key` and `key_id` are
  unique in each table, and an enrollment also refuses a key already stored in
  the other table. The cross-table check runs under a transaction lock on the
  key ID, so two enrollments of one key cannot both pass it. A duplicate is
  `ErrAppKeyAlreadyEnrolled`.
- **Key rows are not deleted.** Revoking a key sets `revoked_at`, and the row
  stays, so a revoked key can never be enrolled again. Only deleting the
  account removes its keys (`ON DELETE CASCADE`).
- Revoking the person key leaves the device keys it vouched for working; it
  can no longer vouch for new ones.

## Sessions opened by a key

A login session opened by a device key carries that key in
`auth_sessions.device_key_id`. It stays an ordinary account session
(`purpose = 'account'`); every other sign-in leaves the column NULL.

**Revoking a device key ends the sessions it opened, in the same
transaction.** The revocation locks the account row, then the key row, sets
the key's `revoked_at`, then sets `revoked_at` on every live session with that
`device_key_id`. The per-request session check (`ActiveSession`) is unchanged
and reads no key table: the session is already revoked, so its next request
fails like any other revoked session's. Revoking every key of an account does
the same for each of its device keys.

**Lock order.** Key rows are written only by application transactions, and
always in one order: the account row (`lockUser`); for a key bound to a
provider identity, its plugin installation (share) and identity
(`lockKeyIdentity`); the settings lock (shared; `lockChain`, see
[The switch](#the-switch)); the person key, the device keys, then the login
sessions those keys opened. No database
trigger or cascade writes to a key row. Ending a session writes only its
row. A path that ends or deletes several sessions locks them in id order
first, with a separate locking read (`lockSessionsInOrder`), and writes any
device sign-in request after the sessions, the order a session's deletion
writes them in through its foreign key. An ender that also ends sign-in
links (`EndSignInLinksTx`) deletes the link and link-code rows last, after
the session and request rows; every path takes them after the account's
row. An operation acting as the main profile also takes that profile's row,
after the account's row, as a share lock that never waits (`FOR SHARE NOWAIT`,
`recheckActingProfile`; see [Who decides](#who-decides)). A profile write can
hold that row and then lock the account's, so waiting could deadlock; because
it never waits, its place after the account's row can vary by operation.
Turning the switch off takes the
ownership lock (shared), every plugin installation row (share, in id order;
`auth.LockSwitchWrite`), the settings lock (exclusive), then the key sessions
(in id order), and no account, identity or key row. The ownership lock comes first wherever
it is taken: ownership then account rows (a transfer or the recovery command,
exclusive), ownership then settings (a settings write that could turn app
keys off or demo mode on, shared, before the settings lock), and account row
then settings (key and password sign-in), so no path holds an account row or
the settings lock while it waits for the ownership lock. The Owner check under
the settings write only tries that lock: a write that brings its own
transaction (a restore) is refused, to be made again, while a transfer holds
it.

**Plugin installation rows before the settings lock.** Every transaction
that takes both takes the installation rows first, the order a plugin write
that guards sign-in takes them (`plugins.signInGuard`: its installation row,
no key update, then the settings lock, exclusive). Nothing holds the settings
lock while it waits for an installation row, so no pair of these can wait on
each other in a cycle:

| Path | Installation rows | Then the settings lock |
|---|---|---|
| Plugin binding write, enable or disable, uninstall | its own row, no key update | exclusive |
| Key sign-in, enroll, app code, profile set, grant, with a provider-bound key or session (`lockChain`) | that key's row, share | shared |
| The same with a key not bound to a provider | none | shared |
| Settings write that could turn the switch off (`auth.LockSwitchWrite`) | every row, share | exclusive |
| Selective restore of settings that could turn the switch off (`auth.LockPluginInstallationsShared`) | every row, share | exclusive |
| Renewal that ends a key session the sweep missed | every row, share | shared |
| Provider sign-in, a pre-approved device sign-in's collection | the identity's row, share | none |
| Other settings writes, password sign-in, unlink, sign-in links, invitation claims, personal API keys | none | exclusive |

The sweep (`endKeySessionsTx`) takes no installation row of its own: a row
installed after its caller took them is uninstalled only under the settings
lock the caller holds, and taking it under that lock would wait on a plugin
write that holds the row and waits for the settings lock. So the sweep no
longer depends on the rows its callers take before the settings lock (the
switch-off write, the selective restore, the renewal that ends a missed key
session): an uninstall takes the settings lock before it touches an identity
or a session. Those locks are kept anyway, so every path takes installation
rows before the settings lock and a later change that locks an installation
row under the settings lock can't bring the cycle back. A whole restore
writes installation rows only in the restored database, before any server
uses it. `TestEverySignInRowWriterKeepsTheLockOrder` lists every function
that locks or writes installation rows with the rule it follows, and fails
on one that is not listed. A staged test
(`TestRestoreSwitchOffAgainstPluginWriteDB`) runs a selective restore that
turns app keys off against a plugin binding write, with the installation
there before the restore and installed after the restore took its rows;
both waited on each other in a cycle before the restore and the sweep took
this order. The sweep taking no row of its own is now enough for both cases,
so the test guards that change.

A sign-in reads the key's
binding without a lock, locks the installation and identity, then locks the
key row and, when its binding changed meanwhile (a link committed in between),
answers 429 with a one-second `Retry-After`: the key is still good, and the
next attempt sees the new binding. `enroll` and `PUT /auth/keys/person` lock
the enrolling session's identity before the key rows and the session's own row
last. Every sweep that revokes an account's keys and sessions together (a
provider refusal, an email match, a promotion, an ownership move, unlinking an
identity) revokes the keys first, then the sessions. Deleting an account
deletes its device keys (which ends their sessions by cascade) and then its
person keys before it revokes the remaining sessions and deletes the account.
Opening a session by key holds the account and key locks when it inserts the
session, so a sign-in cannot create a live session after a concurrent
revocation has ended the key's sessions.

## Protocol

The protocol is named `silo-sync-v2`. Its test vectors are committed under
`internal/appkeys/testdata/vectors/v2` and refreshed with
`scripts/sync-app-key-vectors`; `internal/appkeys` reads every case, so a
refreshed file that adds a case type the code doesn't handle fails the test.

A signed request carries a base64url payload and an ML-DSA-44 signature
over `silo-sync-v2.<purpose>.<payload>` with an empty context. The signer
encodes its verification key and the 2420-byte signature together, key first.
The server checks the full commitment and verifies the signature. It takes the
purpose from the route, never from the payload, so a message signed for one
route never verifies at another; the payload must then name the same purpose.
It checks the signature first and parses the payload after: nothing is
re-serialised. The envelope and the key body have each member once; a body
that repeats one is refused. Inside the signed payload a repeated member keeps
its last value, as JSON readers do: a signer never repeats one, and the
signature covers the payload as sent. Enrolling purposes (`introduce`, `enroll`, `redeem`) also carry
`device_sig`, the new device key's signature over the same bytes, which proves
the caller holds the key being enrolled; every other purpose refuses it. The
payload names this server's `server_id` and its own `iat` and `exp`: at most
300 seconds apart, `iat` at most 60 seconds ahead of the server's clock.

**Challenges.** Every signed request is on a challenge from
`createAppKeyChallenge`: 32 random bytes, good for two minutes and one request.
The server stores only its SHA-256 in `auth_key_challenges` and spends it with
`DELETE ... RETURNING`, so two requests carrying one challenge succeed at most
once across every API process. A challenge is spent as soon as the request's
signature verifies, even when a later check refuses the request, and a request
whose signature fails spends nothing. A challenge is not tied to whoever
asked for it: anyone who holds an enrolled key, or a login session, and has
seen a challenge can spend it by signing a request on it, and the device that
asked then asks for another. What is guaranteed is that a signed message can't
be replayed, and a signer can't retry one message against different checks.
Spending happens outside the enrollment transaction. An hourly retention step
(`cleanup_app_key_challenges`) deletes the challenges that expired unspent.

**Addresses.** An address has one spelling. `CanonicalOrigin` normalises
three things: it lower-cases the scheme and an ASCII host, rewrites an IPv6
host into its RFC 5952 form, and drops any path, query and fragment. It
refuses every other variation instead of rewriting it: a host with any
character outside ASCII (checked before lower-casing), an IPv4 host that isn't
four decimal numbers, a trailing dot or empty label, userinfo, an empty,
leading-zero or default port, an IPv6 zone or embedded IPv4 address.
`CanonicalServerAddress` keeps the path, drops trailing slashes, and refuses
an empty, `.` or `..` segment, a character a path can't hold unescaped, and an
escape that is lower-case or not needed. The signed `origin` must already be canonical. The same function
canonicalizes the request's origin, `server.public_url` and provider origins
before any comparison; one that won't canonicalize can't be judged.

## Signing in

`introduce` is signed by the account's person key and enrolls the device key in
its payload; `sign-in` is signed by an enrolled device key; `enroll` comes from
a login session with the person key beside the envelope. Each opens an ordinary
account session with `device_key_id` set and `opened_via = 'app_key'`.

Opening the session takes the locks in the order above, then inserts the
session, in one transaction, so a sign-in racing a revocation either is
refused or has its session ended by it. A disabled account, and a revoked,
waiting or denied key, opens nothing. A waiting device can present a
passkey approval on the same request. The server checks whether it can
approve that key before contacting the provider and checks again under the
account lock before activating the device. Other waiting and denied keys
never cause a provider call. A request
naming a key the server doesn't hold, or holds revoked, is refused after one
signature check against a throwaway key, so that refusal takes about as long
as a known key's.

`last_used_at` on a device key is the last time it opened a session. `enroll`
and an `introduce` that answers `signed_in` open one, so a key enrolled and not
used since shows `last_used_at` equal to `enrolled_at`. A waiting key never
opens one: its `last_used_at` stays empty, and its sign-in attempts are counted
in `last_attempt_at`, which no answer shows.

**Provider-bound keys.** A key enrolled from a session that came through a
sign-in provider records that identity (`identity_id`, `provider_bound`); an
introduced key takes its person key's. A key sign-in is not a provider sign-in,
so it never restarts the provider's clock. The session continues the identity
from the identity's last vouched time, `COALESCE(last_authenticated_at,
linked_at)`, read under the identity lock, as its `provider_since` (see
[external-sign-in.md](external-sign-in.md#provider-re-check)). Before the
sign-in's transaction the server makes the decision a refresh of that session
would make (`Service.providerExpiry`, shared with `checkSessionStanding`): it
re-checks the provider when due, under the outage policy, and where the
provider can't re-check the identity it refuses the sign-in once that time is
more than `auth.refresh_token_expiry` ago. Inside the transaction the identity
and its installation are locked and checked as an OAuth sign-in checks them.
A key past that age limit is 409 `provider_sign_in_required`: its identity
still exists, and the provider last vouched for it too long ago. The person
recovers by signing in through the provider again on any device, which moves
`last_authenticated_at`; their keys then work again without enrolling anew.
That age limit does not revoke keys. One the provider refused is 403
`not_permitted`, as an OAuth sign-in answers it; a disabled installation or a
fail-closed outage is 503 `provider_unavailable`; a store failure during the
check is 503 `dependency_unavailable` with `Retry-After`, as at refresh.

**Linking a provider later.** When a provider is linked to an account in a
way that moves the account's open sessions under the identity (a link the
person or an administrator makes, not a break-glass account or a network
provider), the account's live keys that are not provider-bound are bound to
the identity in the same transaction. From then on the provider rule applies
to them, so a key enrolled from a password session can't keep opening sessions
the provider never checks.

**When an identity is deleted.** A key records the identity it is bound to as
a plain number (`identity_id`, with no foreign key) and `provider_bound`.
Deleting an identity therefore never writes to a key row; that is what keeps
the cascade from uninstalling a plugin, which takes no account lock, out of
the key rows that application transactions write under it.

- **Unlinking** (`UnlinkOwn`, `AdminUnlink`, both through `deleteIdentity`,
  which runs under the account lock) locks the identity row, then revokes
  the keys bound to that identity and ends the sessions they opened, before
  the identity is deleted. The identity comes first because an uninstall's
  cascade takes the identity and then the sessions whose identity it clears.
- **Uninstalling a plugin** deletes its identities by cascade and does nothing
  to keys. A provider-bound key whose identity is gone is dead: the key list
  leaves it out, and its next `sign-in` or `introduce` revokes it, under the
  account lock, and answers `signature_invalid`, which tells the device to
  enroll again. A dead person key is also revoked when the account next
  enrolls or replaces its person key, so it never answers `conflict` for a
  key the list doesn't show. Sessions such a key opened earlier lose their identity through
  `auth_sessions.identity_id`'s `ON DELETE SET NULL`, as every provider
  session does when its identity disappears, and refresh ends them at the
  provider age limit (`checkSessionStanding`).

The number can only ever name that identity:

- Identity IDs come from a sequence and are not reused. Uninstalling a plugin
  and installing it again gives its people new identity rows with new IDs, so
  keys bound to the old ones stay dead.
- A restore is the one place the sequence can move backwards: a restored
  sequence can be behind the live one, and the restore moves it past the IDs
  it carries (`internal/backup/credentials.go`, the `setval` after carrying a
  table). It cannot make a key match the wrong identity: once the restore has
  carried the sign-in links, it revokes every provider-bound key whose
  `(identity_id, user_id)` has no link (`appKeySettle` in
  `internal/backup/credentials_app_keys.go`), so a key whose identity is gone
  is already revoked when a later identity reuses its number.
- Every lookup of a key's identity compares the account as well as the ID, so
  even an equal number can only match an identity of the key's own account. A
  key whose number names another account's identity is treated as a key whose
  identity is gone.

**Local passwords off.** A key that is not provider-bound is a local
credential. While `auth.local_password_login` is off it signs in only for a
break-glass account, as a password would, and is refused with 403
`local_login_disabled` otherwise (`keySignInPolicy`). On such a server the
person signs in through the provider and enrolls from that session.

**Jellyfin-compatible apps.** An account that signs in only with app keys has
no password, so a Jellyfin-compatible app signs it in with Quick Connect: the
app shows a code, and a key session approves it on
`POST /api/v2/auth/device/approve-handoff` for one of the account's profiles
(see [jellycompat-api.md](../jellycompat-api.md#quick-connect)). The user that
app gets reports `HasPassword: false`, and a password sign-in for the account
fails with the same answer as an unknown name.

**Administrators.** A Silo Sync passkey can approve the administrator's
new device in its first `introduce`. Without that independent proof the key
starts `pending` and the sealed answer is `approval_required` with no tokens.
A copied person key alone cannot open an admin session. Keys from `enroll`
start active because the enrolling session already proves the admin.

**Authorizing a passkey.** Servers that support these signatures advertise
`ML-DSA-44-PASSKEY-APPROVAL-V1` alongside `ML-DSA-44-SHA256-KID` in the
app key capability's `signature_suites`. The account's own administrator session, acting
as the verified main profile, calls `PUT /auth/keys/passkey-approval` with the
current person key ID, an account-specific credential tag and the public
commitment for a separate ML-DSA-44 signing key. The personal client derives
this key from the passkey PRF output and the Sync record ID, scoped to this
server, account and person key. The client binds only passkeys it registered
or explicitly verified under that session. It must never import trust from
the encrypted account list. Registration cannot approve a waiting device.

The person key row owns up to 16 active bindings in `passkey_approvals`.
The account lock serializes changes with sign-in. The server checks the
session under lock and records `user.passkey_approval_changed` on each update.
Omitting the commitment retires the tag, including one whose registration
has not arrived yet. A retired tag maps to an empty string so a delayed
request cannot reinstate it. A different commitment requires a new tag.
Replacing or revoking the person key ends all its bindings. On a full restore
the live server's row wins, including its retired tags. A person key only the
backup has loses its active bindings and keeps its retired tags, because this
server can't tell which passkeys were removed after the backup
(`dropRestoredPasskeys`). A backup from before the column was added restores
with no bindings and no retired tags. In both cases the administrator
authorizes the passkey again.
A removed passkey leaves previously issued device keys and sessions intact.
Deleting the encrypted record alone cannot contact individual servers, so
clients must retire bindings on each server when removing an approval method.

**Verifying a passkey.** The optional signed payload field
`passkey_approval` contains `tag` and `sig`. The [wire format](../auth-api.md#app-key-sign-in)
binds the signature to the purpose, server, account, person key, device key,
fresh challenge and reply key. After the ordinary signatures verify, the
server spends the challenge once and verifies the independent signature.
Only a matching live binding on that exact person key grants approval.
The server still enforces its provider checks, account and device status.
The transaction opens the session and records `approval_method` as
`passkey` on the introduction or pending approval. Simultaneous requests
cannot approve the same device twice.

This proof demonstrates possession of the separate signing secret for a
fresh server challenge. The server has no direct view of the WebAuthn user
verification that released the PRF output. A compromised device capable of
copying that output could sign later challenges. Keep the output and derived
private keys only in memory through the current restore, for at most five
minutes. A saved credential ID, a recovery kit, pairing data or the account
list alone cannot produce the proof. The Sync store receives neither server
addresses nor account identifiers from this procedure.

**Approving a waiting device.** `GET /auth/keys/pending` lists the account's
waiting keys inside their 24 hours, oldest first. `POST
/auth/keys/pending/{id}/approve` makes one active: in one transaction it
locks the account, then the key, then the approving session, and re-checks
under those locks that the account is still an enabled administrator, the key
is still waiting, unrevoked, inside its 24 hours and on this account, and the
approving session is still live. The device's next `sign-in` opens a session
and runs the provider checks then. Approving an active key changes nothing
(from the session that key itself opened it is refused, 403); an unknown,
denied, revoked or expired one is 404. `POST
/auth/keys/pending/{id}/deny` marks the key `denied`: its next `sign-in`
answers `key_denied`, and neither list shows it. Both decisions are recorded
as domain audit actions on the account (`user.device_key_approved`,
`user.device_key_denied`, with the key's ID).

An administrator can also approve a pending request on a fresh `sign-in`
using the same passkey proof with the sign-in purpose. This completes the
request immediately. Otherwise the administrator can use another eligible
session or sign in directly on this device with a password or provider and
approve the request as the main profile. Polling with only the waiting
device key requires a fresh challenge on each attempt and a five-second
interval between attempts (429 with `Retry-After` sooner). A denied key or
one that has waited 24 hours answers `key_denied` even with a valid proof.

**A cap on waiting keys.** Whoever holds an administrator's person key can call
`introduce` again and again, and each call leaves a waiting row. An account
holds at most 10 waiting keys inside their 24 hours (`auth.MaxPendingKeys`); an
`introduce` that would add an eleventh is refused with 409 `conflict`, the
answer the cap on device sign-ins approved in advance gives. The count runs
under the account lock in the transaction that inserts the key; the challenge
is already spent by then, as for every refusal after the signature. The
retention task that deletes expired challenges (`cleanup_app_key_challenges`,
hourly) also revokes waiting keys past their 24 hours. It sets `revoked_at` and
never deletes the row, so the public key stays enrolled once, and it takes
each account's lock in turn. A swept key's `sign-in` still verifies its
signature and answers `key_denied`, as it did before the sweep.

## Grants

A grant lets another app, one that doesn't hold the person key, enroll its own
key on one account. The person allows the app on a device that holds the
person key, which signs a `grant` envelope away from the server: the app's
public key (`app_key`), the account (`account_id`), the addresses the app may
use (`origins`), the app's name, a random 16-byte `grant_id`, and `exp` at
most 300 seconds after `iat`. The app sends it inside a `grant-redeem` signed
with its own key to `POST /auth/grants/redeem` (`AppKeySignIn.RedeemGrant`).

The checks, in order:

1. The outer envelope's signature verifies by the grant's `app_key` and its
   `kid` is that key's ID, so only the app the person allowed can redeem it.
   A redeemer that doesn't hold that key is `signature_invalid` however it
   shows, a failed signature or another `kid`; `app_grant_invalid` is about
   the grant itself. The challenge is spent once this check passes.
2. The grant verifies by the live person key of the account it names, and both
   envelopes name this server. A person key that was replaced or revoked, or
   is provider-bound to an identity no longer on the account, signs no grant.
   The grant's own `exp` past is `app_grant_expired`, so the app can tell a wrong
   clock where it was signed from a bad grant; the `grant-redeem` envelope's
   own times follow the general rule (`signature_invalid`).
3. The redeem's `origin` is one of the grant's `origins`, and the origin rule
   applies to it as on the other signed routes.
4. In one transaction, under the usual lock order: the account is enabled and
   not an administrator's, the person key's provider binding still holds, the
   person key is still live, and the grant's ID is recorded for the account
   in `auth_grant_uses`. A second redemption of one grant, on any API process,
   finds the row and is refused `app_grant_invalid`. The record is per account
   because the signer chooses the ID: another account's grant with the same
   ID uses up only its own. Then the key is enrolled and its session opened.
   A person key whose identity is gone from the account is revoked here, as
   at its next use anywhere, and the grant refused.

A refusal for an account with no person key takes about as long as one for a
grant that fails its signature (a decoy check), so the time does not say
which accounts have a person key.

The enrolled key has `kind = 'app'`, `enrolled_via = 'grant'`, the signing
person key as `person_key_id`, and that person key's provider binding
(`identity_id`, `provider_bound`), so the provider rule applies to the app as
to the person's own devices. The name comes from the signed `app_name`.
A redeemer's `device_name` and later sign-in headers cannot replace it.
The key list shows the account that approved it in `allowed_by`. Older
grants whose names cannot be verified have no approved name.

Any developer can integrate without registration. The consent screen
starts with no accounts selected. Each selected account needs a separate
grant and a public key unique on this server. When a person selects two
accounts on one server, the player supplies two keys. An integration must
ask separately before sharing addresses for a server with app keys off.
These addresses confer no sign-in authority.

**Administrators.** A grant for an administrator's account is refused. An
admin's own devices wait for approval when they introduce themselves, and a
grant has no approval step; another app has no business holding an admin
session.

**What the app's session may not do.** The app's access must end when its key
is revoked, so its session may not mint access that outlives that (see "Who
decides"): it can't enroll keys, replace the person key, approve a device
sign-in now or in advance, read the account's key list, or revoke any key but
its own. It also can't create a personal API key or link a sign-in provider
account, the two older routes that hand an account a lasting credential
(`SessionMayIssueCredential`); other sessions keep what those routes' own
rules give them. The person, or the server's owner, revokes the app from the key list
like any device. Every other operation states what such a session may do with
it, below.

### What a granted app can do

The grant covers one account. The player selects the acting profile with
`X-Profile-Id` and must meet its normal PIN, library and rating limits.
Each enrolled key has its own sessions and download identity. The app
manages local preferences such as bandwidth and subtitle appearance.
Profile data, personal collections and requests belong to the account.

Every v2 operation of class `authenticated`, `profile_scoped` or
`permission_gated`, reads as well as writes, carries a decision for such a
session (`Operation.Origins`, `internal/apiv2/origin_decisions.go`):

- **allowed**, with a reason;
- **its own things only**, naming the handler check that enforces "own" and
  what "own" means there. A gate cannot tell what is the session's own, so the
  check stays in the handler;
- **refused**, with a reason.

The generated document publishes each decision as `x-silo-origin-decisions`
(`{"granted_app": {"verdict", "reason", "check"?}}`), so a table can be
checked against the server. `Register` refuses a decision without its reason,
an own-only decision without its check, and a decision on a public or
acting-admin operation, where no gate reads it (a grant is never redeemed on an
administrator's account, and a promotion revokes the account's keys).
`TestEveryOperationDecidesForGrantedApps` fails by name on an operation with no
decision. The document declares 403 where an operation may refuse access.
A capability advertises only actions open to the session. For example,
`getCollectionCapabilities` reports the profile's permitted imports and
artwork actions, and `getWatchTogetherCapabilities` excludes host powers.
`TestPublishedReasonsReadAsDecisions` checks that every decision is final.
See [the capability rule](api-contract.md#discovery-and-capability-detection).

**What such a session reads about what it may do describes that session,
never the account.** The rule has three shapes, each checked:

- a boolean permission member (`allowed`, `*_allowed`, `can_*`): a row in
  `capabilityMembers`, checked by `TestPermissionMembersStateTheirCase`. A
  member that says what the caller may do under another name has a row there
  too: the collection read's write flags, `import_sources` and
  `sort_preference_kinds`, and the Watch Together read's host flags, checked
  for both kinds of session by `TestCapabilityReadsAnswerForTheSession`;
- a list of named powers (`permissions`, `*_permissions`, `*_actions`,
  `*_capabilities`): a row in `powerListMembers`, checked by
  `TestPowerListsStateTheirCase`. The account's `permissions` keep only the
  permissions one of whose gated operations is open to the session
  (`permittedPermissions`);
- a capability read's `allowed`: the capability rule above.

A permission the account holds gives such a session nothing it is refused,
including what a handler decides from the permission itself. File paths,
and the file names a curator's own sessions see (`CanViewFilePaths`), are
hidden from such a session as from any caller without metadata curation; it
still sees the book file names every viewer sees
([File paths and names](../catalog-api.md#file-paths-and-names)).
`TestEveryAccountPermissionReaderIsListed` (`internal/auth`) fails on a
function that reads an account's permissions by hand until it is listed with
why such a session gets nothing from it.

The power-list scan matches names, so these lists pass it by name and were
read by hand: `features` and `server_features` on playback, the settings
`scopes`, the shuffle `scope_kinds`, collection `groups` and a profile's
`allowed_library_ids`. Each describes a fact about the server or that
session's own profile, and none offers a refused power.

A refusal is enforced in the gate chain right after authentication, before
the demo gate, the rate limiter, viewer access and the handler: 403
`permission_denied` with the detail every key route gives a session that may
not make a change. The gate is the only thing that refuses those operations:
no handler repeats the check, and with the gate removed every refused
operation fails `TestRefusedOperationsAnswerGrantedAppsFirst`. The gate reads
the session kind the authentication lookup already returned: `ActiveSession`
joins the session's device key by its id and reports
`auth.SessionKindGrantedApp` when the key was enrolled through a grant, or
when the session names a key whose row is missing (failing closed, as
`SessionOrigin.GrantKey` does). The middleware copies it onto the claims
(`Claims.SessionKind`, never serialized). The gate costs no query of its own.
The lookup also supplies the enrolled UUID and approved name. Neither is
taken from a client's token or headers.

**Rolling upgrades.** Replicas that predate grants cannot enforce the limits on
another app's session. Grant redemption, later sign-ins with that app key and
refresh sign both tokens with a separate key derived from the deployment's JWT
secret. The signed `kid` header selects that key for verification. Grant
authority still comes from the session and device key in the database. Older
replicas reject both tokens, so a connected app needs an updated replica until
the rollout finishes. Personal devices keep their existing signing key.

**Device ownership.** The gate removes `X-Silo-Device-Id`,
`X-Silo-Device-Name`, `X-Silo-Device-Platform` and `X-Device-ID` for a grant.
Only download operations receive a replacement ID, `silo-app-<key UUID>`.
The server reserves that namespace. Playback and settings reads use the
active profile without device overrides. Settings queries naming another
device or profile are refused.

**Attribution.** The server sets the client label to `Third-party · <app_name>`
on login sessions, download devices, active streams, playback history and
insights. The key list and media requests keep their approved name separate
from the app badge. The name records what the person approved. It does
not establish developer identity. Legacy grants receive the generic
`Third-party` label. The request log retains a generic `Granted App` value.

The gate replaces both client name headers when present and supplies
`X-Silo-Client` even if no client header was supplied. It limits versions,
builds and channels to recognized formats. Other clients cannot declare
the reserved prefix or the historical `Granted App` name. The displayed
name never confers permission or determines who owns a download.

Stream telemetry runs before authentication and sees the name the app sent
on each stream's media requests. It keeps that in memory on each API
process and in short-lived Redis snapshots that expire after the
membership interval (a minute by default); no read shows the client name
from it. A media request authorized by a stream reference is judged without
the session's kind, so its request-log line and stream telemetry carry the
name the app sent; nothing stored or shown takes the client name from that
request.

The handler checks that need only this fact read the claim
(`sessionReachesOtherDevices`, `otherDevicesRule`, `grantedAppStreamError`).
`grantedAppStreamError` runs on the media routes before the playback session
is looked up, so a refused request loads, rebuilds and encodes nothing. It
also runs before the deny marker is answered: that answer tells the stream's
account and profile how it ended (410) and anyone else 404, so such a session
gets the same 403 for every stream it did not start, ended or not, and 410
only for its own.
Checks that re-read the session under a lock inside a transaction
(`SessionAllows` and its callers) still read the row.

**Outside the gate.** Two public operations attach a session when one is
sent, and the gate does not run on them. `putProfileSet` refuses such a
session itself (`ActionManageKeys`). `getDeviceLogin` refuses it in the
handler: with its session attached it would look up the account's Quick
Connect codes and mark requests opened. The Apple push display-token path
(`RequireApplePushDisplayAuth`) builds claims with no session kind and serves
one operation, which `TestDisplayTokenOperationsStayAllowed` keeps allowed.
The plugin-content proxy (`/api/v2/plugin-content/...`) is outside the
registry: its access resolver answers such a session as a caller with no
session, whether its token comes as the bearer header, the token query or a
launch cookie, so the plugin is never told the account, role or profile and
the session reaches only routes a plugin serves publicly
(`TestPluginAccessTreatsAnotherAppAsNoSessionDB`). Every mount reaches that
resolver (`TestPluginContentMountsAllReachTheContentHandler`,
`TestContentHandlerResolvesEveryRequest`).

**Allowed.** This list is the contract for what a granted app can do:

- who it is and which profile it acts as: the current user (without the
  account's email, which is the empty string for such a session), the profile
  list, verifying a profile's PIN, and capability reads. The app's PIN
  attempts count under its own allowance, per profile and app device key
  (`ratelimit.GrantedAppPINPolicy`: three attempts, then an hour locked), so
  signing in again with the same key does not reset them. They never spend
  the household's count: the app's wrong guesses lock only the app, never the
  person's own devices. While the household's own devices have locked the
  profile, the app is refused too, with the same 429 and retry time. A
  session whose device key row is missing is still treated as another app's
  and counted by the key id the session names; a key row is revoked, never
  deleted, while its account exists, so this is only a guard. The
  profile list carries every profile's limits, as for any session;
- reading the catalog, home, libraries, collections and recommendations,
  fetching missing trailers and refreshing cast and crew using the server's
  normal provider settings, limits and cooldowns
- discovering titles, making requests under the account's usual quotas and
  approval rules, and tracking request status. The server records the
  installation and approved name on the request
- reading subtitles and preferences, searching providers, downloading
  subtitles and uploading permitted subtitles under normal quotas
- creating and editing the active profile's personal collections, including
  artwork, item order, deletion, TMDB and MDBList imports and schedules.
  Shared collections belonging to other profiles are read only
- starting playback and playing its own streams, including theme songs and
  shuffles (a shuffle is the profile's; its id is random and not listed);
- the profile's own state: progress, watched, favorites, watchlist (a title
  the library doesn't have is kept, and for such a session no media request is
  made, followed or withdrawn), not interested, ratings, history, reading
  progress and notes, home dismissals, inbox reads and read marks;
- a player's own state for the profile it acts as: playback, audio and
  subtitle preferences (per series and per library) and ebook reader
  settings. Each is stored per account and profile, keyed by no device;
- the events socket; Watch Together as a member of a room the person put it
  in: joining by the room's code, reading the room, suggesting and voting,
  reporting member state. As any member, it may suggest and vote, and a
  buffering report from it can pause the room for everyone (at most once a
  minute per room, with a cooldown per member). The room read, join and the
  socket's snapshots name no power it is refused: `self_can_manage_room`,
  `self_can_control_transport` and the host's `invite_path` are false or
  absent for it. `self_role` stays: it names the profile's seat, not what
  this session may do. The strip follows who is asking: it marks the app's
  connection, never the seat, so the person's own device in the same profile
  is told its powers while the app holds the seat and after it leaves. For
  the host's seat this strip is a guard behind the ticket rule, which already
  refuses such a session a socket for a room its own account and profile
  hosts (`TestRoomSocketV2KeepsAnotherAppFromHosting`). For a guest's seat it
  is what keeps the person's own device's view right while such a session is
  connected as the same profile (`TestGuestSeatAnotherAppKeepsOwnDeviceViewDB`
  drives it through the routes). The
  room read leaves out the playback session id
  attached to the member (a member is the account and profile, so it may be
  the person's own device's), and a connection of such a session starts with
  no attached stream and attaches only one its own login session started;
- its own session and its own key: signing out, the provider sign-out URL,
  and the read of what its session may do.

**Its own things only.**

| Operation | Check | "Own" means |
| --- | --- | --- |
| Managed downloads, subscriptions and manifests | `originGate` and download service | account, selected profile and server assigned installation |
| Direct downloads and links | live login session and viewer access | verified profile, file and login session |
| `cancelRequest` | `ownedRequest` | the same account, profile and enrolled key that made the request |
| `listSessions` | `SessionLimitedToItself` | its own session in full; every other item is its `id` |
| `deleteSession` | `SessionLimitedToItself` | only the login session making the request |
| `revokeAppDeviceKey` | `RevokeOwnDeviceKey` | only the key that opened the session |
| `listHouseholdSessions` | `sessionReachesOtherDevices` | only streams its own login session started |
| `updatePlaybackProgress`, `replanPlayback`, `stopPlayback` | `mayActOnAttempt`, `refuseOtherStream` | only a stream its own login session started |
| `reportPlaybackRouteEvent` | `mayActOnAttempt` | only an attempt its own login session started |
| `createPlaybackControlSocketTicket` | `refuseOtherStream` | only a stream its own login session started |
| `getPlaybackMedia`, `headPlaybackMedia`, `getPlaybackManifest`, `headPlaybackManifest`, `getPlaybackSegment`, `getPlaybackSubtitle`, `headPlaybackSubtitle`, `getPlaybackSubtitleFonts` | `grantedAppStreamError` | only the media of a stream its own login session started, by the attempt row; a stream with no recorded login session is refused |
| `createWatchTogetherSocketTicket` | `ConnectOtherApp`, `ownStream` | a member's seat no other connection holds, never a room its account and profile host; `attach_session` only for a stream its own login session started |
| `deleteWatchTogetherSuggestion` | `DeleteOwnSuggestion` | suggestions of the account and profile it acts as. A suggester is stored as account and profile, not as the session, so this includes suggestions the person's own devices made as that profile |

The media routes are registry operations whose handlers are the stream and
transcode handlers; a playback session id of another device can reach such a
session through a room's `attached_session_id` (a member is the account and
profile), so the tie to the login session is what keeps its media away.

**Socket frames** are not operations. On the Watch Together socket such a
session may send `attach_session`, `state_report`, `ready`, `buffering`,
`lobby_ready` and `ping`; `transport_request` is refused with an error frame
(`ConnectOtherApp`'s connection carries the mark). A `buffering` report can
pause the room, as from any member. Connecting while the member's seat is
held is refused with an error frame of code `forbidden` and a message that
the seat is still held, inviting a retry: a seat stays held for up to 30
seconds after a socket that dropped without closing and up to 45 seconds after
its API server died, so the holder may be the app's own earlier connection. On
the events socket it subscribes to the non-administrator channels, which carry
the profile's own changes. On the playback control socket it reaches only the
stream its ticket names, which is its own.

**Refused.** By family, with the reason each operation publishes:

- changes the account: changing the password. With the current password and
  `sign_out_other_sessions` it would keep the app's session and end the
  person's others;
- changes how the account signs in, or reads or hands out its other
  credentials: linking or unlinking a sign-in provider, listing, creating or
  revoking personal API keys, every key-management route but revoking its own
  key, approving a device sign-in now or in advance, and reading the profile
  set (`getProfileSet`), which only a session that may manage keys reads;
- leaves something behind that outlives the key: webhook sync connections
  (their list returned each receiver URL with its secret), notification
  webhooks, plugin notification destinations, the notification email address
  and Discord link, watch-provider links, history-import links and runs;
- reaches the person's other devices: web push, and native push registration
  (a request can name another device's id);
- refused by decision, device-keyed state stays with the person's own apps:
  the device registry (`listDevices`, `updateDevice`, `forgetDevice`,
  `clearDeviceSettings`), device subtitle appearance and playback connection
  reads and writes (`getPlaybackConnection`, `resetPlaybackLearnedLimit` and
  `reportPlaybackBandwidthProbe`)
- changes the household's profiles, PINs or limits: creating, changing and
  deleting profiles, avatars, title and collection allowances, profile import;
- acts as a room's host or changes what other members play: creating a room
  and every host operation, and the source fallback;
- shared subtitle deletion or timing edits, subtitle AI processing,
  notification preferences, email and Discord delivery, bulk library
  refreshes, metadata translation and delegated catalog edits, including
  marker changes
- home row overrides, onboarding, muting a notification series, removing
  failed requests, following or unfollowing titles, and watch-provider and
  history-import connections and runs; the profile export; the library and
  administration job reads; the account's sign-in identity list, denying a
  device sign-in, the personal API key scopes, the plugin launch cookie, the
  Jellyfin connection information and the plugin notification channel list;
  translating a catalog description, which writes shared data; progress
  snapshots (the account has two slots, which the app could hold);
  diagnostics uploads (a per-account quota) and the notification email
  and Discord preference reads;
- refused by decision, the rows once marked not decided: writing a setting
  by key (some keys and scopes reach beyond the profile, and none has been
  read for that), per-user plugin settings (a plugin's values may hold tokens
  for other services), the title and collection allowance reads (they are
  about other profiles), the taste seed (it records up to 200 picks as the
  profile's favorites at once and, when any is new, refreshes the profile's
  taste in one of the few immediate refreshes each API process runs at a
  time, or queues the refresh when none is free; such a session adds
  favorites one at a time instead), and ending a
  View as user session (such a session never is one). No operation is left
  undecided.

**Revocation and retention.**
`RevokeDeviceKey` marks the key revoked and ends every login session it
opened, in one transaction. What an allowed or own-only operation can leave
on the account for such a session, and what happens to it then:

| Left by | What it leaves | After the key is revoked |
| --- | --- | --- |
| progress, watched, favorites, watchlist, not interested, ratings, history removal, reading progress, notes, home dismissals, read marks | the profile's own state | stays: it is the person's data and the point of the grant |
| playback, audio and subtitle preferences, ebook reader settings | the profile's own state, per series, library or title | stays, as the profile's |
| starting playback | which version and quality the profile last played for that title (`user_series_playback_preferences`) | stays, as the profile's state; it is written as a side effect of starting playback, not by a request to change a preference, and the person's other devices start that title from it |
| shuffles | a shuffle of the profile | stays as the profile's; an abandoned one is deleted with other abandoned shuffles |
| starting playback, theme songs, the bandwidth probe download | a playback attempt bound to its login session, and the play's history row, which carries the approved name and Third-party label | the attempt's media, stream reference and control socket are refused once the session ends, and the stream ends at its idle expiry; the history row stays as the profile's |
| route events | diagnostics about its own streams, carrying the approved name and Third-party label | stay; they grant nothing |
| verifying a PIN with a wrong guess | spent attempts on the app's own PIN allowance for that profile, which lock only the app | expire within an hour of the attempt that locked it, or of the first attempt when it never locked; a later correct PIN clears them |
| reading a person | a metadata refresh queued when one is due | runs as any refresh; grants nothing |
| Watch Together membership, suggestions, votes, member state | the profile's place and choices in a room the person put it in | stay as the profile's; the room socket closes on the session's next authority check |
| events socket ticket | a short-lived ticket | the socket closes on its next authority check (at most 15 seconds) |
| suggestions in a room | suggestions up to the room's cap, as the profile's | stay until the host deletes them or the room closes |
| Media requests | Account, profile, installation and approved app name | Request and attribution remain available |
| Personal collections and imports | The profile owns each collection | Imports keep their schedules |
| Downloads | Entries and monitors for the enrolled key | Entries are revoked, monitors pause and existing links stop working. Files already saved can remain on the device |
| joining or reading a Watch Together room | nothing; the room's `code` stays in what it reads | the code gives the app nothing it did not present to get in: a room proof is minted only by creating a room (refused to it) or by joining with the code or a join token (`JoinRoom`), there is no join by room id and no room listing, and the proof is bound to the room, the account and the profile (`CheckSuggestionRoomProof`). The host's `invite_path`, which carries a join token, is left out for it |
| stream telemetry | the declared device label, in stream telemetry (in memory, administrators only) | gone with the process; nothing lasts |
| sign out, ending its own session, revoking its own key | nothing | nothing to take |

The key owner can revoke a grant through the key list. A personal device
looks up the row by `kid` and deletes `/auth/keys/devices/{id}` with its
server UUID. The server checks new download registrations against the live
key under a row lock. Revocation also stops previously queued work from
becoming available. The app's downloads use the API server for delivery,
so a proxy token cannot outlive the session.

**PIN-protected profiles.** Such a session acts as a PIN-protected profile
only after it proves the PIN in that login session. Viewer access, which
every profile-scoped operation runs, resolves the profile with
`SkipPINVerification` false for it (`RequireViewerAccess` and
`ResolveIfPresent` in `internal/api/middleware/viewer_access.go`):
`Claims.SkipsProfilePIN()` is true only for an API key and an administrator
acting as the account, and the other tokens that skip the check (an Apple
push display token, a direct-download link, a stream reference) are issued
to a profile that was already verified. Creating a stream reference or a
direct download link requires viewer access. Apple push registration is
refused. Every operation open to it that is not profile-scoped names no
profile. It proves the PIN with `verifyProfilePIN`
(`ProfileHandler.VerifyPIN`), which counts its attempts under its own
allowance and on a match mints an `X-Profile-Token`. `CheckProfileToken`
accepts that token only for the same account, login session, profile and PIN
revision, so a proof the person's own device holds does not work for the app,
and the app's does not work for another session. The token has no expiry of
its own: it lasts until the login session ends (which revoking the app's key
does), the profile's PIN changes or the profile is deleted.

**Other entry points.** The plugin-content proxy is outside the registry and has no
decisions; its resolver holds such a session to public plugin routes (above).
The Jellyfin-compatible and Audiobookshelf-compatible listeners accept no Silo
session. A coverage test over operations sees neither the proxy nor socket
frames.

**Another kind of session.** `OriginDecisions` has one member per kind of
session judged apart, and `originMembers` one row per member; the gate, the
registration check and the published extension read every kind through it
(`TestOriginDecisionsTakeAnotherKind`). A device signed in by code would add
its member, its row and its `auth.SessionKind`, set from `opened_via` in the
same lookup, and a decision on every operation; the gate does not change.

**Retention.** A used grant's ID is kept until an hour past the grant's `exp`
(the margin covers a database clock ahead of an API process's), then the
hourly retention step that clears challenges deletes it. By then every process
refuses the grant by its `exp`.

## App codes

The server issues a code the Silo app redeems to enroll its keys. The code
is 32 random bytes encoded as base64url, valid once for ten minutes. The
server stores its SHA-256 digest in `auth_app_codes`.

The web client shows the server address and a scan code. A person using
one device can choose **Enter the code manually** and copy the code into
Silo. The web client keeps every app code out of URLs (silo-server#6333). Even
an ordinary invitation can grant access to libraries, and a custom URL scheme
cannot guarantee which app receives the code. **Setup codes are the one
exception**, agreed on 21 Dec: a setup code may travel in the
`connect.siloserver.org` setup link and the Google Play install referrer (see
[Setup links](#setup-links)). The exception holds because a setup code opens
only a limited session, which can't create keys, codes, API keys, provider
links or passwords, and "Not you? Remove it" takes back everything it let in.
Invitations, Open in Silo codes and sign-in link codes keep the rule.

The API retains `link_allowed` for compatibility. A false or missing value
prohibits a link. A true value describes the privileges of the account the
invitation creates. It cannot verify the receiving app. The web client uses
the same scan and manual options in either case.

The response supplies `server_address`. When the request arrives on the
canonical origin of `server.public_url`, the server uses that configured
address so a reverse proxy's path prefix survives. Otherwise the server
uses the request's own canonical origin. The older Android invitation
shortcut on the password page uses an invitation token and is separate
from the app code flow.

**The scan code** is not a link. It is the text
`SILOSCANA <app code> <server address>`, each byte written as two letters from
`A` to `P`, drawn as a QR code: it has no `:`, `.`, `/`, `@` or digit, so
nothing takes it for a URL, an email address or a phone number. It is written for the
Silo app's scanner, but any QR reader can read the text, and nothing in the
format stops another program from using the app code it carries. So a person
shows the scan code only to their own Silo app, as they would a code they type. A server address longer than 128 bytes has
no scan code; the page shows the address and the code to type or copy. The web
app writes it in `web/src/lib/scanCode.ts` and checks the writer against the
format's test vectors (`web/src/lib/scanCode.vectors.json`). How phone cameras
and messaging apps treat a scan code has not been checked on a device.

`link_allowed` is decided at issue from the account input the redeem will
create (`joinAccountInput`, `linkAllowed` in `internal/invitations`), field by
field of what an invitation carries:

| Field | Can it confer administrator power? |
| --- | --- |
| role | Yes: only `user` allows a link; `admin`, or any other value, refuses. |
| permissions | The invitation sets none; the account takes its role's defaults (`auth.NewUserPermissions`). Anything beyond `marker_edit` refuses (`metadata_curation` edits what every account sees). |
| access group | No: a group narrows permissions and limits and never adds any (`access.ApplyGroupPolicy` intersects). |
| library list, first profile, name, email | No: media access and identity. |
| ownership, break-glass | Can't be carried: an invitation has no such field, and creating an account never sets them. |

An invitation can't be edited after a code is issued: resending makes a new
invitation (copying its role, group and libraries), and the old invitation's
codes stop working. `createAppCode` always answers `link_allowed: false`.

There are two kinds:

- **Join** (`POST /invitations/app-code`, public): the invite page's "Join
  with the Silo app". It checks the invitation exactly as accepting it does,
  checks the account name and email are free, and reserves the name. The
  invitation stays open and nothing else is created. A second code from one
  invitation replaces the first. The reservation is advisory: a partial unique
  index on the reserved name among unspent codes stops two joins choosing one
  name, and the account insert at redeem decides, so a name an administrator
  creates in between refuses the redeem with `conflict`. Only a live code
  reserves: issuing first deletes, under the settings lock, the unspent join
  codes for the same name or email that are expired or whose invitation can
  no longer be claimed (accepted, revoked, resent, superseded or expired), so
  a resent or revoked invitation doesn't hold its invitee's name for the rest
  of its code's ten minutes; such a code could never be redeemed. An emailed
  invitation's account takes its address as name and email, as accept gives
  it; for an invitation with no address the person chooses a username, and an
  email is optional. A username containing `@` must be the email the same
  request gives: otherwise someone could hold another person's address as a
  name and block that person's own invitation. A code is refused where accept
  would be (an invitation that creates a profile the store can't create in the
  same transaction), so the page is never handed a code no redeem can use.
- **Session** (`POST /auth/app-codes`): "Open in Silo" for a signed-in browser,
  shown as text to type, never as a link.
  It is a key-creating operation: only a session that may manage keys
  (`ActionManageKeys`), acting as the household's verified main profile,
  rechecked under the account lock. The code records the session and its
  provider binding. Both issue and redemption check whether this binding
  permits sign-in under the current server policy. The keys it enrolls
  take that binding, and a code whose
  session ended before it is redeemed no longer works.
- **Sign-in link** (`POST /auth/sign-in-links/redeem`, public): the code a
  redeemed sign-in link hands out; see [Sign-in links](#sign-in-links). It
  belongs to the account, bound to no session and no provider identity, and is
  shown to type like a session code.

**Redeem** (`POST /auth/app-codes/redeem`, public, `key_sign_in` budget). The
body is `{ person_key, message }`, a `redeem` envelope signed with
`person_key`'s private half, with `device_sig`, on a challenge, the code in
its payload. The challenge is spent once the signature verifies. Then:

- A join runs in one transaction. Lock order: the settings lock, the
  invitation, the code, then the other invitations for the same address that
  the claim revokes, then the new account's rows. Accepting with a password
  and issuing a code take the settings lock first too, before any invitation
  or code row, so all three run one after the other and the rows each locks
  after it can't close a cycle. The join spends the code, claims the
  invitation through the same claim accept uses (re-checked: it may have been
  revoked, resent or expired since), creates the account with no password and
  the invitation's role, libraries, access group and first-profile choice,
  enrolls the person key and the device key, marks the invitation accepted and
  opens the device key's session. A code nobody redeems leaves the invitation
  open and no account.
- A session code locks the account, spends the code, and enrolls the device
  key. The request's person key is enrolled when the account has none (a
  provider-bound key whose identity is gone counts as none). An account with
  a different person key keeps it: the device key is enrolled under the
  account's key, nothing is revoked, devices waiting for approval stay
  waiting, and the request's person key, which only proved the device signed
  the envelope, is not stored. A redeem never replaces the person key; a
  person who has lost every other device redeems a code and then calls
  `PUT /auth/keys/person` from the new session as the main profile. The
  issuing session's row is read last; one that ended rolls the redeem back.
- A sign-in link's code locks the account (an administrator's account is
  refused with `app_code_invalid`; see [Sign-in links](#sign-in-links)),
  spends the code, takes the settings
  lock and checks local password sign-in as a key sign-in does, then makes the
  request's person key the account's: enrolled when the account has none or
  holds it already, otherwise in place of the account's key, which is revoked
  with the devices it introduced that still wait for approval (as
  `PUT /auth/keys/person` does). Devices already enrolled keep their keys; the
  person may want to remove the lost devices from the key list. A new or
  replacing person key and its device start unbound; the account's own person
  key sent again keeps its provider binding, and its device takes it (see
  [Sign-in links](#sign-in-links)).

The hourly cleanup of expired codes never waits on any of these: it skips a
code row a request holds (`FOR UPDATE SKIP LOCKED`) and deletes it on a later
run.

Keys from a code start active, also on an administrator's account: the code
came from the account's own session, or the invitation an administrator made
(an invitation may grant the administrator role, as accept allows). A session
code is not checked against the main profile's PIN again at redeem: it was
issued to the verified main profile, and it ends with the session that issued
it.

`server_address` tells the app where to connect. It is not proof of which
server answers there; the redeem's signed `server_id` and the origin rule are,
as for every signed request.

**Two conflicts.** A redeem answers 409 `conflict` for two causes with
different remedies, told apart by `errors[0].code`, never by the detail:
`duplicate` (at `body.message.payload`) is a reserved name or email taken
since the code was issued, and the person gets a new code from the page with
another name; `key_enrolled` is a public key this server already holds, at
`body.person_key` for the person key and `body.message.payload` for the device
key, and the app makes that key again and redeems the same code on a new
challenge. Every refusal after the code is found returns inside the redeem's
transaction, so the code's spend rolls back and only the challenge is used up
(`docs/auth-api.md` has the table). Issuing a join code answers a taken name
with `duplicate` at `body.username` or `body.email`, whichever clashed. The sealed
plaintext is the usual `signed_in` answer, `person_key_id` naming the
account's person key once the redeem commits, plus `username` and `person_key`
(`enrolled`, `kept` when the account kept a different key, or `replaced` for a
sign-in link's code that put the request's key in place of another). An unknown, spent or expired code, and one whose
invitation or session can no longer be used, is `app_code_invalid` (404). Of
two redemptions of one code, on any API processes, exactly one succeeds.

**Retention.** The hourly step that clears challenges deletes codes past their
expiry, spent or not. Spending a session or setup code moves its expiry to an
hour after the redeem (`AppCodeStatusRetention`), so its status and undo last
at least that hour and end at the first hourly run after it, up to two hours
after the redeem. Nothing reads a spent row as redeemable: every redeem and
preview wants `redeemed_at` null. Codes are left out of backups.

### Setup codes

The Set up a phone or tablet panel (Settings → Signed-in sessions, and the Silo
app section of Settings → Account; the planned Welcome page after signup will
use it too) asks for one with `{"purpose": "setup"}`. A setup code is its own
kind (`auth_app_codes.kind = 'setup'`), so a server of the release before it,
whose redeem refuses a kind it doesn't know, never enrolls app keys with one
([Setup codes in two releases](#setup-codes-in-two-releases)).
Otherwise it is the same code as Open in Silo's session code: one use, ten
minutes, bound to the issuing session, and it signs the app in to the
existing account without creating one. Four things are different.

**It may travel in a link.** Onboarding decision D1 lets a code that lives on a
screen for minutes ride in a setup link, provided only a verified Silo app can
receive that link:

- the Google Play install referrer (url-encoded `v=1&server=<address>&code=<code>`;
  `v` tells it from Play's own `utm_*` referrers), which Play hands only to the installed Silo
  package on its first launch;
- the setup link on `connect.siloserver.org` (`universal_link`, below).

The code never goes in `silo://` links, which any app can claim, in the server's
own URLs, or in emails. The scan code stays the QR the computer shows.
`link_allowed` is true only for a setup code on an account that isn't an
administrator's. While the server enrolls app keys, an administrator asking for
a setup code gets an ordinary session code (no `purpose`) with its handle:
shown only as the scan code and the code to type, and redeemable as Open in
Silo's is. Without enrollment there is no such code to give, so the request is
403 `permission_denied`, and the panel tells the administrator to sign in on
the device. A setup code issued
before the account became an administrator's is refused at redeem and
preview with `app_code_invalid`, as a sign-in link's code is.

**Google Play receives the server address, private ones included.** The
referrer goes through Google Play, so Google sees the server address and the
code in it. Every server address is treated the same (the sign-in spec,
decided 21 Dec, replacing D2's earlier default of keeping private addresses
from Google): a public name, a private or link-local IP, a 100.64.0.0/10
tailnet address, a single-label name, or a name under `local`, `lan`,
`home.arpa`, `internal` or `ts.net` all get the Play link. Only an address no
phone could reach gets none, because the link couldn't work: `localhost` and
names under `localhost`, and loopback, unspecified and multicast IP literals
(`phoneCouldReach` in `internal/apiv2/setup_links.go`). If the phone can't
reach a private address, the app says so and lets the person try again. The
referrer stays under 1 KB; an address long enough to pass that (a long
reverse-proxy path) gets no Play link either. Administrators never get links
(`link_allowed` is false).

### Setup links

**The link.** `https://connect.siloserver.org/setup#v1.<address>.<code>`, where
`<address>` is the unpadded base64url of the canonical server address's UTF-8
text and `<code>` is the 43-character app code: the same encoding as the join
link (`siloserver.org/join#v1.`). Nothing goes in the path or query, so the
connect site never receives the address or code; browsers don't send the
fragment. `appkeys.SetupLink` builds it and `appkeys.ParseSetupLink` reads it.
The shared test vectors are in `contracts/setup-links/v1/vectors.json` (valid
links with their address and code, and invalid ones with the parser's error
code), copied byte for byte to `web/src/lib/setupLink.vectors.json`. The Silo
apps and the connect site test against the same file.

**When the server gives it.** `createAppCode` answers it as
`setup.universal_link` with the same rules as `link_allowed`: a setup code on
an account that isn't an administrator's, while Allow setup links is on. Like
the Play link, it is given for every server address a phone could reach,
private ones included, and never for the loopback host name, names under it, or
loopback, unspecified and multicast IPs. Unlike the Play link it has no size
limit, but it needs the server address in canonical form (as the join link
does); an address that isn't gets the Play link without the setup link.

**The connect site.** It keeps no visit logs or analytics, loads no outside
scripts and can't send data anywhere. On iPhone and iPad it opens the Silo app
(a Universal Link) or its App Clip; on Android it tries Google Play by itself,
with one button as the fallback; on a computer it draws the QR code in the
browser. Static files served by Cloudflare Workers create no Workers logs.
Cloudflare still handles each visit, including the visitor's IP address.

**Who receives what.** Silo (the connect site) never receives the address or
code. Google Play receives both in the install referrer when Android opens the
Play listing, private addresses included.

**Allow setup links.** The admin setting `auth.setup_links` (on by default)
turns both off: no `universal_link` and no `play_store_url`. Setup codes still
work from the scan code and by copying.

**Its session sees when it's used.** Every session code gets a random handle
(`auth_app_codes.handle`), returned as `id`. `GET /auth/app-codes/{id}` answers
`pending`, `used` or `expired` to the login session that issued it and to no
other caller. The redeem records the device key it enrolled
(`redeemed_device_key_id`, with no reference constraint), or the login session
a sign-in with the code opened (`redeemed_session_id`, below), so the panel can
say "Alex's iPhone is set up" and offer to remove it. The hourly cleanup
deletes an unredeemed row after its expiry, as before. The redeem moves a
session or setup code's expiry to an hour after it (`AppCodeStatusRetention`),
so a code used near the end of its ten minutes keeps its status and undo for
at least that hour, until the cleanup after it ([Retention](#app-codes)). The
read then answers `app_code_invalid`, which the panel treats as expired.


**Its session can undo it.** "Not you? Remove it" (`POST
/auth/app-codes/{id}/undo`, the issuing session only) ends the login session a
sign-in with the code opened, as signing it out from the session list would.
For an app-key redeem it revokes the device key the redeem enrolled and ends
its sessions. When the account had no person key,
the redeem enrolled the scanner's (`redeemed_person_key_id`), which could
vouch for further devices; the undo revokes that person key too, with every
device key it vouched for. A person key the account already held is never
touched: a person who scanned someone else's code into their own app only
added a device under the account's key.

The undo removes that much and no more. It tracks nothing the device did
while signed in, so whatever it set up stays: another device it introduced or
approved (when the account's own person key vouched for it), an API key,
another app's grant, an app code it issued. The panel says so after a
removal and links to Your Devices and the signed-in sessions, where the
person reviews and removes the rest. A device that signed in with a setup code
for a session instead (`signInWithAppCode`) can create none of those. It may
approve a TV sign-in or a playback handoff, which is tied to it and ended with
it (below), so ending its session leaves nothing behind. The undo revokes the key rows
first and then ends all their sessions with one ender in id order, as every
path that ends several sessions must. The redeem records the person key the
device enrolled under (`redeemed_person_key_id`, and
`redeemed_person_key_created` when the redeem made it). If the account's live
person key is no longer that one when the undo runs (replaced once or several
times by `PUT /auth/keys/person`, whether the setup made the key or the account
held it), the undo can't tell whether the owner or whoever scanned the code
replaced it. It revokes what the redeem made, leaves the live key alone and
answers `person_key_replaced: true`; the panel then tells the person to remove
devices they don't recognize and ask an administrator to reset the account key.
The first undo stamps `undone_at` with the clock it reads after taking the
account lock, not its transaction's start, so a key that replaced the person
key while the undo waited still counts as a replacement on a retry, and a key
the owner enrolls after it is not
taken for a replacement when the undo is retried. The undo is audited as
`user.app_code_setup_undone`, once per call that revoked something. An
administrator's reset (`revokeAdminUserPersonKey`) acts on whatever key is
live when it runs, not on the key the person reported: if the owner installs a
key between the report and the reset, the reset revokes that one. That is the
reset's existing meaning, and why the panel asks for a check rather than a
reset.

During a rolling deploy, a replica of the previous release can redeem an Open
in Silo code without recording the keys it enrolled (a setup code it refuses). The status read still answers
`used`, with no device, and the undo refuses the code; so does a code the
hourly cleanup has deleted. The panel then sends the person to the device
list. Removing the device there doesn't revoke a person key that redeem
enrolled on an account that had none, but without the code record the panel
can't tell whether it did. So it asks the person, if they don't recognize the
device, to check the account's other devices and have an administrator check
the account key, rather than reset it: a reset (`revokeAdminUserPersonKey`)
acts on the current key, which may be the owner's own.
The window is the code's ten minutes during the deploy.

**The app can preview it.** `POST /auth/app-codes/preview` (public,
`key_sign_in` budget) answers the account name for a live session or sign-in
link code without spending it, so the app can offer "Continue as Alex" before
redeeming. It answers `app_code_invalid` where redeem would refuse the code,
including a session code whose issuing session has ended or moved to another
provider identity, and a code the current sign-in policy refuses (local
password sign-in turned off since, a provider identity that no longer signs
in). It runs that policy as redeem does, in a transaction it rolls back. A
check that can't run is not a refusal: a sign-in provider that can't be
reached is 503 `provider_unavailable`, an answer that couldn't be applied or
a store that couldn't be read 503 `dependency_unavailable`, so the app keeps a
code that may work once the provider is back.
A sign-in link's code is previewed as unbound, because the preview has no
person key to choose redeem's binding from. With local password sign-in off,
it refuses a sign-in link's code that redeem would accept with the account's
own provider-bound person key. That refusal fails closed: the app opens
normal sign-in without the account name. A join code has no account to name, so the preview
refuses it although redeem accepts it; an app joining through an invitation
redeems without a preview. The preview reveals nothing beyond what redeeming the code
would. The app names the redeem it will call in `redeem`, and the preview
applies exactly that redeem's refusals, so "Continue as" is offered only when
that redeem would sign the app in. With `"session"` it previews for
`signInWithAppCode`, whatever app key enrollment says: only a setup code,
under every refusal the sign-in applies (a temporary password included), and
the sign-in policy without reading the app key switch. With `"app_key"`, or no
`redeem`, it previews for `redeemAppCode`: never a setup code, nothing while
the server doesn't enroll app keys (or the app key switch is off), and a
temporary password doesn't stop it, since that redeem doesn't check it. A
refusal is `app_code_invalid`; a provider or store that can't be checked is
not a refusal and keeps its own answer (503), so the app keeps the code. The status read answers a demo visitor `app_code_invalid`: demo
visitors share one account, so a device another visitor set up isn't theirs.

### Signing in with a setup code

**It works without Silo Sync.** A Silo app with no app keys trades a setup code
for an ordinary login session: `POST /auth/app-codes/sign-in`
(`signInWithAppCode`, public, `key_sign_in` budget, the sign-in device
headers) with `{"code"}` answers the token pair a password login answers. This
is how the Apple and Android apps offer one-tap "Continue as Alex" from the App
Clip, the Play referrer and setup links. It is permanent, and separate from
Silo Sync: it reads neither new enrollment (`SILO_SYNC_ENABLED`) nor the
`auth.app_key_sign_in` switch, enrolls no key and signs nothing. Setup codes
themselves (issue, preview, status, undo) don't depend on either, so
`setup_codes` and `setup_code_sign_in` in the app key capability are true on
every server that serves them, except in demo mode, where every visitor shares
one account. `app_codes` keeps meaning that app-key redeem and Open in Silo
codes are available.

**A setup code only ever opens the limited session**, also in an app with Silo
Sync (sign-in spec, 21 Dec). `redeemAppCode` refuses it with
`app_code_invalid` before it is spent, so the code stays good, and the app-key
preview never names it. An app always trades a setup code with
`signInWithAppCode`, whatever `app_codes` says; with `setup_code_sign_in`
absent it opens normal sign-in with the server filled in. Open in Silo codes
keep enrolling keys with `redeemAppCode`, and their status and undo are
unchanged. The reason is that a setup code may travel in a link: "Not you?
Remove it" can take back everything a limited session let in, but not a
device key and person key the account then holds.

Only a live setup code is taken. It is spent once, in the transaction that
opens the session. It never signs in an administrator. It also refuses a disabled account, an account that must change
a temporary password first (the session couldn't change it), a code whose
issuing session ended or moved to another provider identity, and one the
sign-in policy now refuses (local password sign-in off for a password
session's code, or a provider refusing the identity). Every refusal is 404
`app_code_invalid`, as the preview answers, and rolls back, so the code stays
good for its ten minutes. A failure to ask the sign-in provider about the
identity (`ErrProviderCheckIncomplete`) or to read the sign-in state
(`ErrSessionCheckUnavailable`) is not a refusal: it stays 503
`dependency_unavailable`. A provider that can't be reached is 503
`provider_unavailable`, as `redeemAppCode` answers it. Either way the code
stays good and the app may try again. A preview with `redeem` `"session"`
applies the same refusals, so "Continue as" is never offered for a code
`signInWithAppCode` would refuse. Open in Silo, sign-in link and join codes are
refused: those enroll keys, and a join creates an account.

The session continues the issuing session's provider identity
(`identity_id`, `provider_since`), as a key a session code enrolls would, so a
provider re-check can end it and its lifetime stops at the provider limit. It
records the device the app reported (`X-Silo-Device-*`, else the User-Agent as
the name), and `auth_sessions.opened_via` is `setup_code`. The code's row
records it in `redeemed_session_id`, which the status read returns as
`session: {id, device_name, platform}` while it is live. Audited as
`user.app_code_redeemed` with `app_code_kind` `setup`, `app_code_redeem`
`session` and the new session's `login_session_id`;
the undo as `user.app_code_setup_undone` with the ended
`ended_login_session_id`. Never the code or its hash. The sign-in doesn't
trust the request's address for the account's password guesses, as a
password or key sign-in does: whoever held the code may not be the owner, and
the undo couldn't take that back. Nor do the session's refreshes, unlike
every other session's: its holder typed no password in it to lose, and a
redeemer of a leaked code keeps nothing past the undo. The undo announces the session's end after it
commits, as signing out does, so every server stops the media that session
is still being sent.

**Its session leaves nothing behind.** The code may have traveled in a link,
so a `setup_code` session may not do anything that would outlive "Not you?
Remove it" ([Sessions that can't manage keys](#sessions-that-cant-manage-keys)):
issue app or setup codes, list or manage app keys and waiting devices, approve
a device sign-in in advance or a Jellyfin Quick Connect request, create an API
key, link a sign-in provider account or change or add a password. Each refusal has its own problem, 403
`setup_code_session_not_allowed` (`auth.ErrSetupCodeSessionNotAllowed`, which
wraps `ErrSessionNotAllowed`), so an app can tell the person to sign in
another way rather than show a generic refusal. Every other origin keeps
`permission_denied` ([Setup code sessions](../auth-api.md#setup-code-sessions)).
Among the account's sessions it sees and ends only itself, as a
device sign-in's session does.

**It may set up the first TV, and Remove takes that back too.** So the first
TV can be set up from the phone, a `setup_code` session may approve a TV's
sign-in code (`approveDeviceLogin`) and hand playback to a TV
(`approveDeviceHandoff`) for its own account. The request records the
approving login session (`device_login_requests.approved_by_session_id`), and
the session the TV collects keeps it (`auth_sessions.approved_by_session_id`).
A device stays tied to the session that approved it for 24 hours
(`sessionTieWindow`), and a playback handoff for as long as it lasts. Ending
the phone's session in that time ends what is still tied to it, and on from
those, and denies any approval among them that no device has collected yet,
under the account lock, which a TV collecting its approval also takes. "Not
you? Remove it", ending the phone from Signed-in sessions, the admin's
single-session revoke and signing it out each do it in the same transaction
that ends the phone, taking the account row, then its identities, then every
session involved in id order (`lockTiedSessionsTx`), so a failure leaves
nothing half done and the 24 hours are judged once. The ended sessions are
announced and their direct connections withdrawn after the commit. Only a session a setup code opened
or let in ties what it approved; every other session's approvals stand on
their own. After 24 hours the TV stands on its own and is ended by name. The
ended sessions are announced, so their streams stop. A session the phone let in,
directly or through another, keeps the phone's limits
(`SessionOrigin.FromSetupCode`). The session records it when the device
collects the approval (`auth_sessions.setup_code_limited`), so it holds after
the phone's row is deleted: nothing references that row, and an expired
session's row goes in the hourly cleanup. Such a session's refusals are
`setup_code_session_not_allowed` too. It may approve a device sign-in, which is traced the same way,
and nothing else that would outlive Remove, such as linking a provider or
creating an API key. Remove is offered while the code's row is kept, an hour
after the redeem; after that, ending the phone from Signed-in sessions has
the same effect on what is still tied to it. The audit row names the phone's
session (`ended_login_session_id`) and the others
(`ended_approved_session_ids`). Browsing, playback, profiles and settings work
as in any session. `getAppKeySessionAccess` answers `sign_in_again` for it
when a fresh sign-in would pass.

The phone continues the provider sign-in of the session that showed the code,
as a TV continues the session that approved it: its `provider_since`, and the
provider limits counted from it, are the issuing session's, not the
identity's latest provider sign-in on another device, so the phone never
outlives that session's provider limit.

A server that doesn't know `setup_code` must refuse such a session
everything, or it would let it issue a credential, approve a device sign-in or
see the other sessions, during a rolling deploy or after a rollback. So the
session redeem ships only in a release after the one that ships the
fail-closed session origin change (#6475), which makes every server refuse a
session whose `opened_via` it doesn't know. The previous release a rolling
deploy runs beside then already refuses `setup_code` sessions. Rolling the
migration back revokes every `setup_code` session as well, so a build from
before #6475 never meets one; the app signs in again. #6475 ships in the
first of the two releases below, so no setup code session can exist before
every server refuses them on an older build.

### Setup codes in two releases

Setup codes ship in two releases, so every server of a rolling upgrade
understands every setup code, session and approval it meets:

- **The first release (with #6475) accepts setup codes but issues none.**
  `getAppKeyCapability` answers `setup_code_sign_in: true` and `setup_codes:
  false`: this server accepts a setup code but doesn't make one, and the web
  doesn't show the Set up a phone or tablet panel. `createAppCode` with
  `{"purpose":"setup"}` is 409 `capability_disabled`
  (`auth.ErrSetupCodesNotIssued`, `AppKeySignIn.SetSetupCodeIssuance`, off in
  the router's wiring). Everything else works: signing in with a setup code,
  its preview, the panel's status and undo, the limited session, a TV it
  approves tied to it on collection, and ending it with what it let in.
- **The next release turns issuing on** (the PR that adds setup links, which
  must not ship in the same release as the first; `setupCodeIssuance` in
  `internal/api/router.go`, held by `TestSetupCodesIssuedDB`). Every
  server of a rolling upgrade to it already handles setup codes fully, so a
  code it makes works on a server of the first release too, and a TV approved
  on one is collected tied on the other. Rolling the program back to the first
  release leaves every live code and session working there.

A multi-server upgrade must not skip the first release, and rolling the
program back must not go below it: the migration's Down is the way back past
it, and it ends every setup code session and what it let in first. Two
stored details still help a server from before setup codes that meets them
anyway (a skipped release, an owner putting an old program back): a setup
code is its own kind, which that server's redeem refuses without spending,
and the redeem moves a used code's expiry to the end of its status and undo,
so that server's cleanup, which deletes by expiry alone, keeps the row.

### Accounts with no password

A join creates an account with no password: `password_hash` NULL and
`local_password_login_enabled` false. Its keys are its way in until the person
adds a password (`POST /account/password/add`, `addAccountPassword`) from a
login session of their own, as the household's main profile, while a password
would sign the account in. A session opened by device sign-in may add one only
within `AddPasswordDeviceSignInWindow` (10 minutes) of being opened, by the
database clock (`auth_sessions.created_at`, which a refresh keeps), and only
when the session that approved it may manage the account's keys (the person's
own app, a password or a provider session, or a sign-in approved in advance).
Approving records that on the request (`approver_manages_keys`), and the
device's session keeps a copy (`auth_sessions.device_approver_manages_keys`),
so a device sign-in session cannot pass the window on by approving another
device sign-in. NULL (an older server approved or collected it) refuses. Any
origin other than a password, a provider or the person's own device key is
held to the same rule; a session with no recorded origin has nothing recording
how it was approved, so it is always refused. A
refused session gets `403 recent_sign_in_required` and the
person signs in again, approving from the Silo app. Device sign-in is the only browser
session a person with no password and no sign-in provider account gets, but a TV
or shared device may hold one, and a password outlives revoking it. A
session tied to a provider identity that has since been removed (`identity_id`
NULL with `provider_since` set: opened through it, approved from such a
session, or attached to it by a link) may not: `403 permission_denied`, and an
administrator gives the account its password. An account a sign-in
provider manages may not (`providerManagesAccountSQL` in
`internal/auth/account_password_add.go`: a provider identity at an installation
that is not a network provider only); an administrator gives that account its
password. A joined account has no identity, so it is never managed, whatever its
own password sign-in flag reads. One helper,
`models.User.HasLocalPassword`, answers whether an account has a usable local
password (a stored hash and local sign-in on for the account), and every
reader of that fact uses it: password sign-in, password change, adding a
password, reset links, the administrator's account view. `createUser` stores NULL, never an empty
string, for a blank email or username, so two accounts with no email don't
collide on a unique constraint. A password sign-in to an account with no
stored password compares the placeholder hash, so the time does not tell a
stranger which accounts have one.

### Local passwords off

No join may create an account whose only credential is keys. While
`auth.local_password_login` is off, `POST /invitations/app-code` answers
`provider_sign_in_required` (409), and a redeem refuses a join code the same
way if the setting changed in between: the claim checks it under the settings
lock, as accept does. On such a server a person gets the app by signing in with
the provider on the server's site and using "Open in Silo"
(`POST /auth/app-codes`), so the keys enroll against that identity. Creating
and resending invitations stays refused while local passwords are off.
Adding a password (`addAccountPassword`) is refused too, with
`local_login_disabled`, except for a break-glass account, whose password signs
in whatever the switch says.

### Keys are never the only way in

An account can have app keys as its only credential (an app-code join makes
one), so this is a rule for the settings changes below, not a fact about every
account. It protects an account from being left with keys as its only way in,
and from losing its last way in when that way in is its keys: app keys going
off, or local passwords going off for an account with no usable password whose
keys need them. Turning local passwords off still ends password sign-in for
every account that is not break-glass, as it always has, and with it every
such account's local keys. Both switches refuse a change the
rule forbids, with `last_sign_in_method` and a detail naming the
accounts (`auth.AccountsAtRiskError`). One query decides who is at risk
(`auth.AccountsAtRisk`), and `GET /admin/sign-in/accounts-at-risk` serves the
same list to the settings page:

- **App keys going off**: an enabled account whose keys sign in now and that
  has no password that signs in and no provider identity it can sign in with.
  With the switch off it would have no way in, so the write is refused until
  it gets a password or a provider account. The list doesn't depend on the
  switch, so while app keys are already off it names the accounts that still
  have no way in. A live, unused [sign-in link](#sign-in-links) the account
  can redeem under the settings the write leaves keeps it from blocking, judged
  in the write's transaction under the settings lock
  (`sign_in_link_expires_at`). The person can take the account off the list
  themselves, before the switch goes off, by adding a password from a session
  of their own (`addAccountPassword`). While app keys are off, a password that signs
  in or a provider account it can use gives it a way back and takes it off the
  list; losing its keys or being disabled also drops it from the list, with no
  way in. A redeemed link leaves it listed until the person sets a password
  with the link's set-password token, or adds one from a session (the redeem hands out no app code and
  opens no session while app keys are off).
- **Local passwords going off**: an enabled account that afterwards has no
  password that signs in (only a break-glass administrator's does) and no
  provider identity it can sign in with, and either holds a working key and no
  usable password, or keeps a key that still works then (a provider-bound key,
  or a break-glass administrator's), which would be its only way in. So an
  account with a password and a provider-bound key is listed too. A key bound
  to a provider that does not count (a network provider, or OpenID Connect
  without a public URL) reads no password setting, so the write would not
  change how it signs in; the account is refused anyway, because once local
  passwords are off it could no longer be given a password, and its keys
  would be its only way in. Linking a provider account people can sign in
  with takes any account off the list; giving a password takes only a
  break-glass administrator off as a remedy. A password also takes off an
  account with no password whose keys are all local (`no_way_in`), but only
  by turning it into one that loses its way in (warned), so the write is
  allowed and the account is left with no way in. Revoking an account's keys
  takes it off only by leaving it with no way in at all, which is not a
  remedy either. An
  account with a password and only local keys is left with no way in, as an
  account with only a password always has been, and is not listed.

For local passwords going off one query (`localPasswordOffAffectedSQL`)
answers both outcomes: the accounts above, which block the write and are
named in its refusal, and the accounts that only lose password sign-in (a
password that signs in today, not break-glass, no identity at a provider that
can sign people in, whether or not that provider refused it, as before app
keys), which the write is allowed to leave without it and
`listAdminLocalPasswordOffAccounts` warns about. That list's `blocking` group
is the first kind, read from the same query, so the confirmation page and the
refusal never disagree. On a server whose accounts hold no app keys nobody
blocks, and the warned accounts are the ones listed before app keys existed.

What each write does to each kind of account, while a break-glass
administrator and a provider people can use exist (otherwise turning local
passwords off is refused for that reason first). Refused means the write is
refused naming the account (`last_sign_in_method`); warned means it is
allowed and the confirmation lists the account as losing password sign-in;
blank means unaffected. `TestAccountsAtRiskDB` runs every row.

| Account | App keys off | Local passwords off | Public URL removed |
|---|---|---|---|
| A password only | | warned | |
| A password and a local key | | warned | |
| A password and a key bound to a provider that signs people in | | | |
| A password and a key bound to a provider that does not (network, or OAuth with no public URL) | | refused | |
| Keys only, local | refused | refused | |
| Keys only, local, and an identity its provider refused | refused | refused | |
| Keys only, bound to a provider that signs people in | | | |
| Keys only, bound to a provider that does not | refused | refused | |
| A provider account only (directory) | | | |
| An OAuth provider account only, with a public URL | | | refused |
| An OAuth identity and a local key, with a public URL | | | refused |
| An OAuth identity, a directory identity its provider refused and a local key, with a public URL | | | refused |
| A directory identity its provider refused and a local key, with a public URL | refused | refused | |
| An administrator with a password and a local key | | warned | |
| An administrator with a password and a key bound to a provider that signs people in | | | |
| An administrator with a password and a key bound to a provider that does not | | refused | |
| Break-glass, with a password | | | |
| Break-glass, no password, a local key, local passwords already off | refused | refused | |
| Break-glass, no password, a local key and an OAuth identity its provider refused, with a public URL, local passwords already off | refused | refused | refused |
| Disabled | | | |

The facts are SQL fragments in `internal/auth` (`sign_in_risk.go`), each tied
to the Go check it mirrors: a usable password is `HasLocalPassword`; a usable
provider identity is an identity at an installation whose provider can sign
people in from an ordinary device (`signInProviders`: an enabled
installation with an enabled sign-in binding that is not a network identity
binding, and for an OAuth provider a public
URL, without which its browser and native starts refuse) and that its
provider has not refused: no refusal on record (`last_check_status`, or a
`pending_refusal` whose revocation rolled back), which sign-in through the
identity refuses until the provider vouches for the person again
(`lockOAuthIdentity`, the same SQL). A refusal keeps a break-glass account's
local keys, so such an account can be left with only them. A working key follows
`keySignInPolicy` (a local key under the local password rule, a person key
only on an account that isn't an administrator's, a provider-bound key while
its identity's installation is enabled; a waiting key is no way in). A
password that signs in follows the local password rule (`localPasswordPolicy`):
a usable password on a break-glass account, or one while local passwords are
on and no enabled network identity provider refuses the account
(`networkRefused`, the same SQL). The rule counts some keys as working that
sign-in would refuse: a local key on an account a network provider refuses
(the local password rule refuses it at sign-in), and a key bound to an enabled
provider when a refusal is on record for its identity, when the key is bound
to a network identity and the account's primary (non-network) provider has
refused the account (`primaryAuthorityOf`), or when the limit on how long the
provider's last answer vouches for it has expired. Such an account may be
named though it is already locked out. Those keys are all that over-counts
in the rule, and every settings check reads a working key only as a reason to
refuse, so the rule refuses more writes, never fewer. The public URL check
below also names an account whose identity at the provider the change takes
was already refused. The restore's list of accounts
left with no way in reads the same rule the other way round: those keys can
make it name fewer accounts than sign-in leaves with no way in. A
settings write that changes `server.public_url` is refused, with the same
problem and remedy, while an account would lose the only provider it can
sign in with and has no password that signs in (`auth.CheckPublicURLChange`),
and the switch checks judge the address the same write leaves. Only an
account with an identity at a provider the change removes is judged (one
that signed people in before the write and does not after it); a change that
removes no provider, such as a move to another address or setting one where
there was none, judges nobody, even an account whose only identity is
refused. A judged account keeps a way in through an identity at a provider
the change keeps only while that provider has not refused it. The rule
counts a binding whose capability row is missing, while sign-in's registry
keeps its last good provider set. A plugin binding write, enabling or
disabling an installation, and an uninstall take their installation row and
then the settings lock (`plugins.signInGuard`), so each runs wholly before or
after the check. Deployment provisioning takes no settings lock, so a provider
it disables between the check and the write's commit is not seen. An address
the environment supplies refuses admin writes, and a change to that value at
a restart is not checked. A full
restore lists the accounts it brings back with no way in with the same SQL
(`auth.AccountHasNoWayInSQL`), over every enabled account. Each refusal, and
the restore, names a remedy true for the settings (`auth.WayInRemedy`), and
offers linking a provider account only while some provider can sign people
in, otherwise setting one up:
while local passwords are on, a password or a provider account; while they
are off, a provider account, or a password for a break-glass administrator
it names.

Two changes to an account, rather than to these settings, can leave it with
no way in. Both are long-standing behavior that predates the switch checks
above, and those checks do not refuse them.

- **Making an account an administrator** revokes its app keys, so an account
  whose keys were its only way in has none. Another administrator's account
  is the Owner's alone to change, so the Owner fixes it. While local password
  sign-in is on, the Owner sets a password for it or makes it a sign-in link
  (an administrator's link gives the password route only). While it is off, a
  password signs in only a break-glass account, so the Owner does one of
  three things: links the account to a provider account by its exact subject
  (`createAdminUserIdentity`; email match never attaches an identity to an
  administrator, and the person's own linking needs them signed in); makes
  the account break-glass and sets its password, or makes it a sign-in link
  once it is break-glass; or turns local password sign-in back on and sets
  its password.
- **Clearing break-glass while local password sign-in is off** ends the
  account's password sign-in and, with it, its local keys. An account with
  no provider account it can use then has no way in until the Owner links it
  to one, sets break-glass again, or local password sign-in is turned back
  on. The last usable break-glass account can't be cleared (409
  `break_glass_required`).

With shell access to a node, `silo auth local-login enable` turns local
password sign-in back on, and with `-user <name> -temporary-password` it turns
one account's local password sign-in on and gives it a temporary password,
which signs in while the setting is on or the account is break-glass.

### Sign-in links

A sign-in link is how a person who lost every device gets back in. An
administrator makes one for an account (`createAdminUserSignInLink`); its page
(`/sign-in-link#<token>`) trades it, once, for an app code of kind
`sign_in_link` and a set-password token (`redeemSignInLink`), and the person
either types the code into the Silo app or sets a password
(`setSignInLinkPassword`). The page redeems only when the person presses
Continue, never on load: the link works once and the code lives ten minutes.

**Who may make one.** A scoped API key never: no scope names the operation,
so the scope check refuses every scoped key, and a link lets its holder in as
surely as a new password. Otherwise the rule is the one for setting that
account's password as an administrator (`auth.CheckSignInLinkIssuer`, which
applies `CheckOwnerUpdate` to a password write). The issuer and
the account are locked in id order before the link is stored, as a reset
link's issue does, so a promotion or ownership move that commits first is
judged. A link follows the set-password action: an account a sign-in provider
manages, with its own password sign-in off, can have its password set by an
administrator, so it can have a link too, as long as it passes the
local-password rule under "Refused where local passwords can't be used" below
(a network sign-in provider's refusal stops it). A new or replacing person key and
its device start unbound (the account's own person key sent again keeps its
provider binding), and setting a password with it turns the account's local
sign-in on: an
administrator's link takes the account out from under its provider exactly as
their set-password does, and no more quietly. A disabled account gets no link.

**The address.** The link is built on the server's public URL
(`server.public_url`, `mail.AccountLinkBase`), as a password reset link is, for
the answer and the email alike, so it opens wherever the person is. A server
with no public URL refuses to make one (409 `capability_not_configured`), as it
refuses a reset link; it never falls back to the address the administrator's
request arrived on. On a server whose public URL is `http://`, a sign-in link
travels as a password reset link does, without transport protection. An email goes to the address the account has when the link
is stored: an address changed since the administrator's page read it is
refused (409 `conflict`), as a reset link's issue refuses it.

**What ends a link.** Whatever ends a link ends the app code its redeem left
and the set-password token it handed out, in the same transaction
(`auth.EndSignInLinksTx`): a new link for the account (one link is live per
account); a password set by any route (with the link itself, a completed
reset, an administrator's set, the person's own change); signing the account
out everywhere, or out of every other session; a change of the account's
email address, since the link may have been emailed to the old one; disabling
the account
(enabling it again never brings a link back); and promoting it to
administrator.

Ending a link is this release's code, not a database rule. During the rolling
deploy that introduces sign-in links, an account change handled by a server
still on the previous release does not end a link made in that window, nor the
code or set-password token a redeemed link handed out: such a link stays
usable until it is used or its 24 hours pass. Make links after the deploy has
finished; a single server has no such window. Once the deploy is over, making
a new link for the account ends such a link for certain, with its code and
token, because a new link replaces every earlier one (`IssueSignInLink` calls
`EndSignInLinksTx` before it stores the new link); making it is judged as the
first was, now, so an account promoted since takes the Owner, and an account
disabled since, or one that no longer passes the local-password rule, gets no
new link but has its old one refused at redeem and set-password for the same
reason.

**Its own table.** `auth_sign_in_links`, not `password_reset_tokens`: that
table holds one link per account bound to a fingerprint of the current
password, so it can't serve an account with no password, and a sign-in link
there would cancel a pending reset link and the reverse. Only SHA-256 digests
of the link token and the set-password token are stored. The hourly retention
step deletes links past their expiry; the table is left out of backups. Ending
a link deletes its row and the account's link codes with it
(`EndSignInLinksTx`), so a link's history is not in these tables but in the
audit log: `user.sign_in_link_created` (by its maker, with the delivery and
expiry), `user.sign_in_link_redeemed`, `user.app_code_redeemed` and
`user.person_key_replaced` all name the link's `sign_in_link_id`, the last two
with the account that made it, so a redeem ties to the link made and a link
ended unredeemed still has its entry.

**Redeeming.** The link is marked redeemed in the transaction that makes the
app code; of two redemptions exactly one succeeds. Unknown, used, expired and
disabled-account links answer the same `not_found`. While app keys are off (or
in demo mode, where they always are) no code is made and the answer carries
only the set-password token. In demo mode a link does exactly what a password
reset does: an administrator can make one and anyone else cannot; redeeming it
answers the set-password token only, never an app code; and setting a password
with it works, the shared demo account's included, exactly as completing a
reset does. The code enrolls keys as described under
"Redeem" above: it replaces a different person key, because the person lost
the devices that hold the old one, and leaves enrolled devices alone. A new or
replacing person key and its device start unbound to any provider; the
account's own person key sent again keeps its provider binding, and the device
enrolled under it takes that binding, as a device that key introduces does.
The code's `user.app_code_redeemed` row names the link (`sign_in_link_id`) and
the account that made it (`sign_in_link_created_by`); a replacement is also
recorded as `user.person_key_replaced`, with the person key before and after
and the same two facts, never the token or the code.

What `person_key` in a redeem's sealed answer says, for every kind of code:

| Value | Meaning |
| --- | --- |
| `enrolled` | The request's person key is the account's person key, now or already. |
| `kept` | The account kept a different person key (a session code); the request's key is not stored. |
| `replaced` | A sign-in link's code brought a different key, and the account's old person key was revoked. |

**Administrators get the password route only.** Redeeming a link for an
account that is an administrator's at that moment, judged from the role under
the account row lock in the transaction that spends the link, hands out the
set-password token and no app code (`no_code_reason: administrator`), and
enrolls nothing. The rule is the role at redeem: a link made for an
administrator who has been demoted since hands out a code, and a link made for
an ordinary account that has been promoted since is gone (promotion deletes
the account's links and their unused codes). A link's code is also refused at
its own redeem for an administrator's account, so the rule doesn't rest on
that deletion. Whoever may make the link could already set that
administrator's password, so the link adds nothing to that, and no key appears
on an administrator's account without its holder signing in. An administrator
who lost every device sets a password, signs in on the server's site, uses
"Open in Silo" (`POST /auth/app-codes`) as the main profile, and redeems that
session code in the app. The redeem keeps the account's old person key
(`kept`) and enrolls the new device key active; `PUT /auth/keys/person` from
the new device's key session, or from the password session on the site, as
the main profile, then makes the app's key the account's person key. The lost
devices' keys stay active until removed from the key list, and devices waiting
on the old key are denied with it.

**The capability.** `sign_in_links` in the app key capability, and in the
account administration capability, says whether the server can build links:
it has a public URL. Whether a link can be made for one account is that
account's, and the administrator account view says it as
`local_password_allowed`; the Users page offers the action exactly where it
is true.

**Setting a password.** The set-password token lives an hour, never past the
link, and works once. The password passes the rules a reset's completion
checks, before the token is spent. Setting it turns the account's local
password sign-in on and revokes every login session of the account as a reset
does (`ResetPasswordInTransaction`); app keys stay, and devices signed in with
them sign back in.

**Refused where local passwords can't be used.** A link is allowed for an
account exactly when that account may sign in with a local password on this
server, decided by password sign-in's own server-and-account-state rule
(`localPasswordPolicy`, and `LocalPasswordRefusal` for the account view): a
break-glass account always; any other while the server-wide
`auth.local_password_login` switch is on and no network identity provider
refuses the account. The rule leaves out the account's own
`local_password_login_enabled`, because setting a password with the link turns
it on. Making a link, redeeming one and setting its password each check it,
and a refused link or token stays unspent: `provider_sign_in_required` (409)
while the switch is off, where the link could only create a way in that skips
the sign-in provider (the person signs in with the provider on the server's
site and uses "Open in Silo", `POST /auth/app-codes`, instead), and
`not_permitted` (403) while a network identity provider refuses the account,
whose password sign-in it refuses anyway. A break-glass administrator, who
still signs in with a password while the switch is off, gets a link with the
password route only, as any administrator does. The account view reads the
rule with one read of the switch and one query for the page's accounts.

### Promotion

Nothing an account set going while it was ordinary may produce a session or
a key once it is an administrator's. Promotion to administrator or the
Owner, and a move of ownership to the account, end all of it in the
promotion's transaction (`revokeCredentialsIssuedToNonAdmin`), because other
administrators may have minted some of it and kept it, and an administrator's
app keys need the administrator's own approval:

- API keys;
- password reset links;
- sign-in links, with their app codes and set-password tokens;
- app keys (the person key, device keys, devices still waiting for
  approval) and the sessions they opened;
- device sign-in approvals, made in advance or at the moment, that no device
  has collected;
- unredeemed app codes of every kind.

Order: the key sessions, then the request rows, then the link and code rows.
When adding a new kind of pending credential (something an account can set
going that later signs someone in or enrolls a key), add it to this list and
to that function.

A promotion to administrator also signs the account out everywhere
([admin-users-api.md](../admin-users-api.md)), `demo` sessions included
([Demo sessions](#demo-sessions)), so every session starts again under the
new role. A move of ownership to an account that is already an administrator
keeps the account's own password, provider and device sign-in sessions,
which refresh into the Owner's authority, a sign-in at a provider already in
progress, which completes, and its Jellyfin-compatible and
Audiobookshelf-compatible sessions. The person opened each of these by
signing in, so no other administrator minted them, and an administrator
viewing as the account cannot approve a device sign-in for it. Someone who
knew or set the account's password before the promotion still knows it.

### Sessions that can't manage keys

`GET /auth/keys/session` answers what the caller's session may do:
`list` (`ActionReadKeys`), `manage` (`ActionManageKeys`), `approve` (manage,
and the request acts as the verified main profile) and `sign_in_again`. The
last is true only for a session refused for how it was opened (device sign-in,
a setup code, or no record of how) whose account has another way into a browser: a local
password the server accepts for it, or a sign-in provider account. A person
with neither only ever gets a browser session by device sign-in, so "sign in
again" would be a dead end; the page says to manage devices in the Silo app
instead. It is false for an administrator acting as the account, an API key, a
remote-playback session, a grant-enrolled app's session and a demo session. A
demo visitor presented no credential, so the page offers none; while demo mode
is off and the account has a local password the server accepts, a password
sign-in in the same browser still opens a session that may manage keys, for
someone who knows that password.

## Who decides

The operations on keys check how the calling session was opened
(`auth_sessions.opened_via`, written at every session creation: `password`,
`provider`, `device_login`, `app_key`, `impersonation`, `demo` or `setup_code`). It is the only
record these rules read. The older `auth_sessions.via_device_sign_in` flag,
which a server of the previous release writes on its own, settles only
whether a session sees and ends just itself ([Sessions limited to
themselves](../auth-api.md#sessions-limited-to-themselves)): a session with
that flag and no `opened_via` is refused here like any session with no record
of how it was opened. The rule is one function, `auth.SessionAllows`, with one
action per kind of change:

- Every action needs the account's own login session
  (`Claims.IsOwnLoginSession`: no API key, no administrator acting as the
  account, no remote-playback handoff), and refuses a session opened by a key
  enrolled through a grant (another app): the app's access ends when its key
  is revoked, so it must not mint access that outlives that, nor read the
  person's devices.
- `ActionManageKeys` (`enroll`, `PUT /auth/keys/person`,
  `PUT /auth/keys/passkey-approval`, `pending/{id}/approve`, `POST /auth/device/preapprove`,
  `DELETE /auth/device/preapprovals/{id}`) and `ActionReadKeys`
  (`GET /auth/keys`, `GET /auth/keys/pending`, `pending/{id}/deny`,
  `GET /auth/device/preapprovals`) also need a
  session opened by a password, a provider or the person's own device key. A
  session opened by device sign-in (a TV, a shared tablet, a browser approved
  by QR code) is refused: whoever holds it isn't necessarily the person, the
  device list is exactly what such a device is kept away from, and a TV must
  not refuse the administrator's new phone. A session with no record, older
  than the column, is refused the same way.
- `ActionApproveDeviceSignIn` (approving a device sign-in that is waiting now)
  refuses the grant-enrolled app's session and a setup code's. A demo session
  may approve, and the device collects a demo session ([Demo
  sessions](#demo-sessions)).
- A demo session (`opened_via` `demo`) is refused every other action,
  `ActionIssueCredential` included: see [Demo sessions](#demo-sessions).
- A setup code's session (`opened_via` `setup_code`) is refused every action,
  `ActionApproveDeviceSignIn` and `ActionIssueCredential` included: see
  [Signing in with a setup code](#signing-in-with-a-setup-code).
- Keeping the app off the person's other devices is not a `SessionAction`:
  those checks need only whether another app's key opened the session, which
  the authentication lookup puts on the claims (`Claims.IsGrantedApp`), and
  pass every caller that is not the account's own login session. The
  household playback list leaves the other devices' streams out, the playback
  progress, stop, replan and control-ticket routes refuse a stream another
  login session started, and Watch Together refuses it hosting or driving a
  room ([Other devices' playback and web
  push](../auth-api.md#other-devices-playback-and-web-push)); web push and
  native push are refused outright ([What a granted app can
  do](#what-a-granted-app-can-do)). A device sign-in keeps what it has there;
  only the login session list limits it ([Sessions limited to
  themselves](../auth-api.md#sessions-limited-to-themselves)).
- `DELETE /auth/keys/devices/{id}` follows `ActionManageKeys`, except that a
  grant-enrolled app may revoke its own key. A device may revoke its own key,
  which ends the session asking.
- `GET /profiles/set` and the session form of `PUT /profiles/set` follow the
  same rule as `enroll` (see [The profile set](#the-profile-set)): a set can
  delete profiles and change their PINs and limits.
- The operations that create lasting access (the "main profile only" row
  below, and `POST /account/password/add`) check the acting profile twice. The
  route checks it before the transaction and passes the profile it checked,
  with its PIN revision, as an `auth.ActingProfile`. The operation checks it
  again once it holds the account's row
  (`recheckActingProfile`): it must still be the account's primary profile at
  that PIN revision, and a row being written counts as changed. A failed second
  check is 403 `profile_verification_required` with nothing written. There is
  no second check when the request named no profile (an administrator with one
  unprotected profile) or when profiles are stored outside Postgres
  (`userdb.backend=sqlite`), where the transaction can't read them.

The key routes against each kind of session:

| Route | Password, provider, own device key | Device sign-in (a TV) | Grant-enrolled app | No `opened_via` | Demo sign-in | Admin acting as the account, API key, remote playback |
|---|---|---|---|---|---|---|
| `GET /auth/keys`, `GET /auth/keys/pending`, `GET /auth/device/preapprovals` | allowed | refused | refused | refused | refused; an empty list on a demo server | refused |
| `pending/{id}/deny`, `DELETE /auth/device/preapprovals/{id}` | allowed | refused | refused | refused | refused | refused |
| `enroll`, `PUT /auth/keys/person`, `PUT /auth/keys/passkey-approval`, `pending/{id}/approve`, `POST /auth/device/preapprove`, `POST /auth/app-codes` | main profile only | refused | refused | refused | refused | refused |
| `DELETE /auth/keys/devices/{id}` | allowed | refused | its own key only | refused | refused | refused |
| `POST /api-keys`, the linking operations, `POST /account/password` | the operation's own rule | the operation's own rule | refused | the operation's own rule | refused | the operation's own rule |
| `POST /account/password/add` | the operation's own rule | within 10 minutes of opening, and only when approved from a password, provider or own-key session | refused | refused (nothing recorded) | refused | refused |
| `POST /auth/device/approve` (waiting now) | allowed | allowed | refused | allowed | allowed, the device collects a demo session | refused |

The table is the rule on how the session was opened. A session with no
`opened_via` on the demo account is read as a demo sign-in ([Demo
sessions](#demo-sessions)). On a demo server, demo
mode answers a session demo sign-in opened (`POST /auth/demo`) and a password
session of the demo account before this rule, and alike: the three lists
answer an empty list, `GET /auth/keys/session` answers `list` true and the
rest false, the routes behind the switch answer 409 `capability_disabled`, and
the demo-restricted ones the demo refusal. So on a demo server those two
sessions get the same answers from the routes in the table, and the refusals
in the demo sign-in column are what a demo session gets once demo mode is off.
One route outside the table differs: `GET /profiles/set` reads no demo mode, so
there a demo session is refused (`ActionManageKeys`) while a password session
reads the set. [The switch](#the-switch) says more about what demo mode
answers.

### Demo sessions

Demo sign-in (`POST /auth/demo`) lets a visitor of a public demo into the
shared account without a credential. Its session records `opened_via` `demo`,
and `auth.SessionOrigin.Allows` gives it one action:
`ActionApproveDeviceSignIn`. Everything that leaves lasting access to the
account behind is refused with `ErrSessionNotAllowed` at the place the other
limited kinds are refused: `ActionManageKeys` and `ActionReadKeys` (above),
and `ActionIssueCredential` (`credentialSessionProblem`: a personal API key, a
linked sign-in provider account, a password change). With demo mode off the
routes answer it as `403 permission_denied`, except that the routes behind the
switch answer 409 `capability_disabled` first while it is off. On a demo server demo mode
answers it first on the refused routes in the table and `PUT /profiles/set`, as it
answers a password session of the demo account (below the table above): the
key lists are empty and the rest answer 409 `capability_disabled` or the demo
refusal. `GET /profiles/set` reads no demo mode, so there it is refused
`403 permission_denied` on a demo server too.
A process that has never read `demo.enabled` answers a session demo sign-in
opened 500 `internal_error`, before the session rule runs, on the
demo-restricted routes, the routes behind the switch, `PUT /profiles/set` and
the four key reads, `GET /auth/keys/session` included: that is the demo gate's
own fail-closed answer, never a success.

- The refusal reads only `opened_via`, never `demo.enabled`. The demo gates
  answer the last value they read when the settings store fails, and demo
  sign-in reads the setting fresh, so the two can disagree for a moment; the
  session's kind decides either way, and keeps deciding after demo mode is
  turned off. Whether turning demo mode off should end these sessions is not
  decided.
- A device a demo session approves is no more trusted than that session.
  Approval records it (`device_login_requests.approved_by_demo_session`, from
  the approving session's origin as `ReadSessionOrigin` reads it in the
  approval's transaction under the account row lock, before the session row is
  locked, so a session with no recorded origin on the demo account counts too),
  and collection opens a `demo` session instead of a `device_login` one, for a
  device sign-in, Quick Connect and the remote-playback handoff alike. Its
  `via_device_sign_in` is `false`, as for every session that is not
  `device_login`, so the check tying the two columns holds without change. A
  server of the previous release reads that flag as "not a device sign-in" and
  would treat the session as ordinary; that release never opens one, and
  rolling back ends them (below).
- A server of the previous release still running during a rolling deploy
  cannot collect a demo approval. Only this release sets
  `device_login_requests.demo_collection_checked` when it collects, and
  `device_login_requests_demo_collection_check` refuses a collected demo
  approval without it, so the older server's collection fails with a 500, the
  session it opened rolls back with it, and the request stays approved (the
  same mechanism as `binding_checked`, [device sign-in](device-login.md)).
  Silo's own sign-in screens poll again until a server of this release
  collects it. Two give up, and the visitor starts again: Jellyfin Quick
  Connect clients, whose status poll already read the request as approved and
  which exchange it once, and the Android TV remote-playback handoff, which
  does not retry a failed poll. Approval is not covered: the older
  server reads a `demo` session as one with no recorded origin and may let it
  approve a device sign-in, recorded as an ordinary approval.
- Sessions demo sign-in opened before this release record no origin, and a
  device a visitor let in collected a `device_login` session, which may issue
  credentials. The migration marks them: every live session with no
  `opened_via`, or with `device_login`, on the account `demo.username` names
  (trimmed, matched as demo sign-in matches it) becomes a `demo` session,
  except one an administrator opened to act as the account, whether demo mode
  is still on or not, and whatever the account's role or enabled state. A
  session on that account cannot be told apart from a visitor's, so a session
  with no recorded origin of the account's own holder is marked too: it can no
  longer issue credentials, and its holder signs in again for that. One a
  device collected has its `via_device_sign_in` set to `false`, the value this
  release stores for every `demo` session. Every marked session is limited to
  itself, as every `demo` session is.
- A server of the previous release still running during a rolling deploy
  keeps opening demo sign-in sessions with no recorded origin after the
  migration ran. `auth.ReadSessionOrigin`, through which every rule above
  reads the origin, reads a session with no `opened_via` on the account
  `demo.username` names, by the same match, as a `demo` session: it is
  refused what a `demo` session is refused, `GET /auth/keys/session` answers
  it as one, and a device it approves collects a `demo` session. The setting
  is read in the same query as the session, and only for a session with no
  recorded origin; demo mode is not read, and a failed read refuses. A
  session with a recorded origin is read as before. `auth.LimitedToItself`
  does not use it: a session with no recorded origin, on the demo account as
  on any other, keeps the flag and platform rule for the session list, while
  a recorded `demo` session is always limited to itself (next).
- `auth.LimitedToItself` limits every `demo` session to itself, collected by
  a device or not, with demo mode on or off, without reading demo mode:
  `listSessions` gives it the reduced page, `deleteSession` lets it end only
  itself, and `getLoginSessionCapabilities` answers `revoke_other_sessions`
  false ([Sessions limited to
  themselves](../auth-api.md#sessions-limited-to-themselves)). A visitor holds
  it, as demo mode limits a demo visitor: while demo mode is on, this is what
  every visitor already gets; once it is off, a demo session may still approve
  a device sign-in, which needs none of the account's other sessions.
  Approving in advance stays refused in every state.
- Refresh keeps the session row, so the kind survives every refresh.
- Rolling the migration back ends every `demo` session (revoked, `opened_via`
  cleared) and withdraws every uncollected approval a demo session gave,
  because the older build would read the first as a session with no recorded
  origin, which may still create API keys and link providers, and collect the
  second as an ordinary device sign-in.
- Promoting the account to admin revokes every session of the account in the
  same transaction, `demo` sessions included, so no `demo` session refreshes
  with the administrator role. `TestAdminPromotionEndsDemoSessionDB`
  (`internal/api/handlers`) shows it through `AdminHandler.UpdateAdminAccount`,
  the path an administrator's promotion takes.

**The household's main profile.** Every profile of a household shares the
account and its login session, so a change that creates lasting access to the
account is limited to the household's main profile, the one that manages the
household: `enroll`, `PUT /auth/keys/person`,
`PUT /auth/keys/passkey-approval`, `pending/{id}/approve` and
approving a device sign-in in advance (`POST /auth/device/preapprove`, a
sign-in that lasts 30 days). Approving a device sign-in that is waiting now
keeps no profile rule. The
check is one function, `handlers.AuthHandler.ActsAsVerifiedMainProfile`,
called through `requireVerifiedMainProfile` in the v2 handler of each, which is
registered with `mainProfileOnly` (profile-scoped, `X-Profile-Id` optional). It
is the household manager rule that disconnecting a sign-in and creating a
personal API key apply (`canManageHouseholdAs`):

- `X-Profile-Id` naming the primary profile passes; one with a PIN needs
  `X-Profile-Token` (403 `profile_verification_required` from the viewer gate,
  or from the handler if the PIN changed since the token). Naming any other
  profile is 403 `main_profile_required`, on an administrator's account too.
- A request with no `X-Profile-Id` passes only from an administrator account
  that has at most one profile, with no PIN and no maturity or library limit:
  there the request can only mean that profile. This is not "administrators
  may leave the header out": an administrator's account with several
  profiles, or a PIN, names its main profile and sends its token like any
  other account. Anyone else, including a one-profile account that is not an
  administrator, must name the main profile; without it the request is 403
  `main_profile_required`. This is stricter than `changePassword`, which lets an
  administrator leave the header out even when the main profile has a PIN;
  approving a waiting device is only ever done by an administrator, so that
  rule would let any profile on the device skip the PIN.

The handler checks the profile before the operation's transaction starts, and
that transaction may wait for the account's row. So the handler passes the
profile it checked and its PIN revision (`auth.ActingProfile`) to the
operation, and each of the four checks it again right after it locks the
account (`recheckActingProfile`): the row must still exist, still be the
primary profile, and still be at that PIN revision, or the operation ends with
`ErrActingProfileChanged` (403 `profile_verification_required`) and changes
nothing. The check holds a share lock on the profile row until the transaction
ends, so a PIN change waits for it.

The check never waits for the profile row (`FOR SHARE NOWAIT`); a row another
write holds counts as changed. A profile write can hold its row and then touch
the account row (a foreign key insert, the access policy revision), which this
transaction has locked, so waiting could deadlock. Creating a personal API key
waits instead, and can, because it takes only a key-share lock on the account.

Two cases have nothing to check again: a request that named no profile (the
administrator with one unprotected profile), and a server whose profiles are
stored outside Postgres (`userdb.backend=sqlite`), where this transaction
can't read them.

What remains on the SQLite store is known and accepted. The handler's check
still runs there, so a secondary profile and an unproven PIN are refused as
everywhere. What is not caught is a change to the main profile (its PIN, or
which profile is the main one) that commits after the handler's check and
before the operation's own commit, which is the time the operation waits for
the account row plus its own short transaction. One request that was already
past the check goes through; the next one is checked against the new state.
The profile set and personal API keys are not offered on that store at all.

The key list, its deletes, the pending list and deny keep no profile rule:
any profile of the account may review and remove devices.

**Administrators.** An administrator reviews and removes another account's
keys on the Users page through `/admin/users/{user_id}/keys`: list, revoke a
device key, revoke the person key, deny a waiting key. These routes don't read
`opened_via` or the acting profile, and answer while the switch is off. Any
acting administrator lists any account. A change locks the acting
administrator, the target account and the request's audit actors in id order
(`lockAdminActorAndTarget`, shared with revoking login sessions and device
sign-ins approved in advance) and applies `CheckOwnerTarget`: an administrator
acts on an ordinary account and on their own, only the Owner on another
administrator or on the Owner. Then the key rows, then the sessions, the order
every key path takes, with one more account row in front; no key path locks two
accounts, so there is no cycle. No administrator route approves a waiting key:
approval is the person's, from one of their own sessions. The Owner may deny
another administrator's waiting key.

The administrator's list shows what the person's list hides: a provider-bound
key whose identity is gone from the account, marked `identity_gone`. It is
dead (revoked at its next use) but still occupies the person's device, so the
administrator sees why it no longer signs in. It shows how each key was
enrolled and, for a key a grant enrolled, the account whose person key allowed
it; nothing records which session or administrator vouched for a key beyond
that.

## The origin rule and the sealed reply

The payload names the address the device is talking to. The server refuses it
only where it can judge: a request that arrived through a network access
provider (its ingress token, `netaccess.PathFromContext`, not the `Host`
header) must name one of that provider's connected origins, and a request
whose own canonical origin is `server.public_url`'s must name that origin.
Anything else, a LAN address or a reverse proxy, can't be judged and is
accepted. A `Host` header on a direct connection is chosen by the client, so
this catches a mistaken client, not a hostile relay.

That is why the answer is sealed. Its plaintext, which holds the session
tokens, is encrypted to `reply_key`, a fresh ML-KEM-768 encapsulation key
`P` inside the signed payload. The server encapsulates a shared secret `Z`
and sends the KEM ciphertext `E` in `epk`. It derives the AES-256-GCM key
using HKDF-SHA256 over `Z || E || P` with the challenge as salt and
`silo-sync-v2.reply` as info. A fake server that relays a device's request to the
real one can read nothing it gets back, and can't swap the reply key without
breaking the signature. Refusals are not sealed.

## The person key in a sealed reply

Every `signed_in` sealed reply to one of the person's own device keys
(`introduce`, `sign-in`, `enroll` and an app code's redeem) carries
`person_key_id`: the key ID of the account's live person key, or `null` when
the account has none. "None" follows the key list's rule: no key was enrolled,
the key was revoked, or it is unrevoked but bound to a sign-in provider
identity that is gone from the account. The member is absent only from a
server that does not report it and from the answers that never carry it.

It tells a device which person key this server holds. A device that knows a
newer person key than the one named, or gets `null`, learns that this server
holds an older key or none: the server is behind, or the key was changed or
revoked here.

The value is read inside the transaction that opens the session, after that
transaction's own writes to the person key (an enroll or a redeem that
enrolled or kept it, an `introduce` that revoked its vouching key because the
key's identity was gone, which answers a refusal and never `signed_in`). It is
a plain read under the account row lock, which every writer of person key rows
holds, so it is the account's person key as the session commits.

The limit: an identity can go without that lock, when a plugin uninstall
deletes it by cascade. When the signing key is provider-bound, the session's
transaction holds that key's sign-in installation (`FOR SHARE`), so an identity
under that installation can't go while it runs. A provider-bound person key whose identity is under an
installation the signing key's binding did not lock (for example a device
enrolled from a password session that reused a provider-bound person key) can
be named in one reply whose session commits just after the identity is gone.
The next reply says `null`.

Two answers leave the member out:

- `approval_required`: no session opened.
- Every answer to another app's key, one enrolled through a grant: its redeem
  and its later sign-ins. That app is not one of the person's devices, and a key
  ID that changes would tell it the person replaced their key.

### What another app's session reads about the account

The current-user read and `tokens.user` in a sealed reply are built by one
function (`accountForSession`), so a session another app's key opened reads
the same account object in both. For such a session:

| Member | Value |
| --- | --- |
| `tokens.user.id`, `username` | the account's |
| `tokens.user.email` | changed: the empty string; the person's address is not that app's to read |
| `tokens.user.role` | the account's, always `user`: a grant is refused for an administrator's account, and promoting an account revokes all its keys |
| `tokens.user.permissions` | changed: empty (`[]`). A permission is listed only while one operation it gates is open to such a session; today only `marker_edit` and `metadata_curation` exist, and every operation they gate (catalog edits) is refused. What handlers decide from a permission themselves follows the same rule: such a session sees no file paths, and no file names except the book file names every viewer sees ([File paths and names](../catalog-api.md#file-paths-and-names)) |
| `tokens.user.download_allowed` | the account’s effective download permission, subject to profile and installation checks |
| `tokens.user.password_change_required` | the account's flag |
| `tokens.user.impersonation` | absent: such a session never views as another account |
| `tokens.access_token`, `refresh_token`, `expires_in` | the session's own |
| `tokens.account_created_at` | absent, also from its refreshes |
| `status`, `device_id`, `account_id`, `local_route` | real: the app's key, the account, the server's pinned route |
| `person_key_id` | absent |
| `username`, `person_key` | absent: only an app code's redeem carries them |

While the account holds a temporary password, such a session is restricted
like every session of the account (403 `password_change_required` on all but
the account read, the password capability, which answers not allowed, and
sign-out) and is refused the change itself (403 `permission_denied`); the
person changes the password from their own device.

## The account's creation time

Every answer that carries a token pair for one of the person's own sessions
carries `account_created_at` (beside `user` where the answer has one; a refresh
answer has no `user`), set where the pair is built, so no such path leaves it
out; the current-user read and the administrator's views
do not carry it. It is the account's `users.created_at`, RFC 3339 in UTC at the stored
microsecond precision. Nothing rewrites that column after the account is made,
and a full restore brings it back exactly. Its JSON form drops trailing zeros
of the fraction, so it is compared as an instant at microsecond precision,
never as text. Answers to another app's key leave it out.

## The pinned route

A `signed_in` sealed reply from `introduce`, `sign-in` and `enroll` (and from
any later operation that seals a session the same way) also carries
`local_route`, in the shape `getServerConnections` gives it: `spki_sha256`, the
pin of the key the API listener presents over TLS on its own port, and `url`,
`server.local_url` when an admin set one. How the listener and the key work is
in [server-identity.md](server-identity.md#local-network-tls). On a running
server every `signed_in` reply carries it, because the server always has the
key: it is derived from `SECRET_KEY` at start. It is absent only on a server
built without one, which happens in tests. `approval_required` never carries
it. An app that signs in by key follows these rules:

- The reply is sealed but not signed, so a pin learned from it is trust on
  first use, and only when the device holds no pin for that server. A reply
  whose pin differs from the one the device holds is a mismatch, and the device
  stops, unless the connection it arrived on is one that may replace a pin: TLS
  presenting the old pin, or validated HTTPS at an address the person reached
  themselves (next rule).
- A device replaces a pin it holds only over TLS that presents the old pin, over
  HTTPS with a system-trusted certificate at an address the person reached
  themselves, or when the person says so. HTTPS with a system-trusted
  certificate at an address the server merely reported is not enough: a server
  that reports a domain it no longer controls would let whoever holds that
  domain, with a valid certificate, hand the device their own key as the new
  pin.
- TLS that presents a key while the device holds no pin for the server is
  acceptable only at an address the person reached themselves, as first
  contact, and the pin the device takes from the sealed reply must equal the
  key that connection presented.
- After a first contact over plain HTTP, the device moves to HTTPS with the pin
  on the same host and port before it sends anything else.
- An address that has presented the pinned key once must always present it.
  There is no fallback to plain HTTP for that address.
- The pin belongs to the server, so any address that presents it over TLS is
  authenticated, whoever reported the address and whatever range it is in. The
  private-IPv4 limit in server-identity.md's local-route rules applies to the
  local route of apps already shipped and is unchanged; it does not apply to an
  app using the pin for key sign-in.
- An address behind a proxy that offers only plain HTTP has no pinned route:
  HTTPS on that host and port does not present the key. Such an address has
  only the trust of an address the person typed themselves.

First contact has a limit the pin can't remove. The reply is sealed, not
signed, so on a first contact over plain HTTP someone on the network path can
answer in the server's place, with their own pin, and the device has no way to
tell. First contact is as trustworthy as the address the person was given. The
pin protects every contact after it.

The server authenticates the connection rather than signing the reply because
a signature would cover one message: whatever follows it over plain HTTP (the
tokens in use, a profile's PIN) would still be readable on the path. A pinned
TLS connection covers all of it.

## What revokes keys

- **Revoking a device key** (the person's devices list, or an administrator on
  the Users page) ends its sessions at once, as above.
- **Revoking the person key** (an administrator on the Users page) stops it
  introducing devices and denies the devices it introduced that are still
  waiting, as replacing it does. Devices already enrolled keep their keys and
  sessions. The person sets up a new person key from a signed-in device.
- **Replacing the person key** revokes the old one: new devices need the new
  key, devices already enrolled keep theirs. A device the old key introduced
  that is still waiting for approval is refused with it (`denied`): replacing
  the key is how a person cuts off a copy of it, and a waiting device may be
  the copy's work. That device is introduced again with the new key.
- **A provider refusing the person** (`applyAnswer`) and **an email match
  taking over the account** (`account_resolution.go`) revoke every key of the
  account and end their sessions, in the same transaction, as they delete the
  account's API keys.
- **A password reset, "sign out everywhere" and a password change** end
  sessions as before and keep keys: the device signs in again with its key. The
  devices list is where a key is revoked. The web app says so, in one sentence
  (`web.settings.appKeys.signsBackIn`, `SignsBackInNote`), wherever it
  describes one of these or signing out a single session, and links to the
  devices list: the person's own on Settings → Signed-in sessions, an
  administrator's on the user's Sign-in tab. A session row the key opened
  (`device_key_id`) links to its device the same way. Both show only while
  the key capability is `available` (with app key sign-in off a device does
  not come back), and in an administrator's view only for an enabled account,
  since key sign-in is refused while an account is disabled.
- **Unlinking an identity** revokes the keys bound to it and ends their
  sessions. **Uninstalling a plugin** leaves them dead, revoked at their next
  use (above).
- **A provider that can't re-check** bounds key sign-in by age (above) without
  revoking anything.

## Revoked person keys stay revoked

A person key this server has revoked is never enrolled, never vouches and is
never accepted by a replace again, on any account, while the account that held
it exists. Every person key insert outside a restore goes through
`insertPersonKeyTx`, whose `claimPublicKey` refuses a public key or key ID present in either key table,
with no condition on `revoked_at` or on the account. `introduce` and the
profile set check answer a revoked key as an unknown one, and a grant's
redeem looks up only the account's unrevoked key. A restore writes key rows
directly, by the rules below.

Revoked key rows are kept for as long as the account exists: nothing prunes
them, and no retention task deletes key rows. Deleting the account deletes its
key rows (`deleteAccountKeysTx`, and the foreign key's cascade), after which
that public key may be enrolled again, on any account.

A restore does one of three things with the backup's key rows
(`internal/backup/credentials_app_keys.go`):

- `AppKeysKept` (a full restore onto the deployment the backup came from, or a
  server that takes its identity) keeps the live server's rows of each account
  the restored data has as the same account (the same id and creation time),
  and the backup's rows the live server lacks, so the revocations on both sides
  are kept. A live account the restored data lacks, or whose id it gives to
  another account, takes its keys with it.
- `AppKeysRevoked` (another deployment's backup onto a server that keeps its
  own identity) keeps the backup's keys, all revoked, so their public keys stay
  enrolled once and every revocation is kept.
- `AppKeysLeftOut` (a separate restore's copy, or a full restore that could not
  carry the live server's credentials) keeps no key rows at all: every device
  enrolls again, and no revocation is remembered.

A cleanup job for key rows must not be written without changing this rule
first.

## The profile set

A profile set is the account's household as one versioned document. The
person's app keeps it and sends it to each server the person uses, so the
same profiles, names, pictures, PINs, limits and settings exist on all of
them. `PUT /api/v2/profiles/set` makes the household match a set;
`GET /api/v2/profiles/set` reads it back as the server holds it. The
operation contract is in [auth-api.md](../auth-api.md#the-profile-set); the
service is `ProfileHandler.ApplyProfileSet` and the store's
`WithProfileSetTransaction`.

**What the set is on a server.** Each profile in the set carries `sync_id`
(`user_profiles.sync_id`), its ID on every server, and `sync_position`, its
place in the set. The account keeps the version and a content hash of the
last set it accepted (`users.profile_set_version`, `profile_set_sha256`,
`profile_set_accepted_at`). `user_profiles.sync_applied` records what the set
last wrote to each profile, including whether a profile created from `keep`
still waits for its PIN. A profile with no `sync_id` is outside the set.

**Who may send it.** Two forms:

- A `profile-set` message signed by the account's person key, verified on a
  challenge that it spends, so each signed set applies once. Its payload names
  `account_id`; a set addressed to another account is refused as a bad
  signature. The key must still be good for signing in: the provider and local
  password rules of a key sign-in run, and a provider-bound key whose identity
  is gone is revoked at this use. The signed form is refused for an
  administrator's account, so a person key alone never changes an admin's
  household, and while `auth.app_key_sign_in` is off. A key revoked while a
  verified set is being applied does not stop that set: the key is checked
  before the set's transaction, not inside it.
- The set from the account's own login session acting as the household's main
  profile, proved with its PIN token when it has a PIN (checked again inside
  the transaction against the profile's PIN revision). The session must pass
  the rule in [Who decides](#who-decides). Naming no profile never passes, on
  an admin account too. This form works with app keys off and for
  administrators' accounts.

`GET /profiles/set` takes the session rule without the PIN, so the person's
app reads the set in the background.

**Participation.** Writers require `profile_set_v2` and use `selected`.
Reject `items` submissions. An older server requires `items`, so it also
rejects a new selection. A participating account has a shared main profile.
A reviewed `join` pairs it and `update` preserves its sync ID. A `detach`
clears every membership while retaining the version, local IDs and profile
data. A new join requires another review. Check the account's participation
and `base_version` again under the transaction's locks before accepting any
newer version.

**The version rule.** Only a newer version changes anything. An older version
is `profile_set_stale`. The held version again never changes anything: with
other content it is stale; with the same content, each `set` PIN is compared
with the stored PIN and each `clear` with whether a PIN exists, and any
difference is stale. Otherwise it answers 200 and writes nothing. Because
that answer tells whether a `set` PIN matched, each such comparison on a
repeat spends the profile's PIN attempts as `verifyProfilePIN` does (a wrong
PIN counts, a right one clears the count), and a locked profile answers 429
without comparing; otherwise the main profile or the person key could read
another profile's four-digit PIN by repeating the held set. A newer version's
answer never depends on a PIN comparison, so it spends nothing. So a PIN
changes only with a higher version, and a retried or replayed old set cannot
undo a PIN changed since. These checks run on a first read and again under the
set's locks.

**Item members.** Every item carries every member the set defines today,
except `settings_reset`; an item that leaves one out is refused (422,
`required`). `settings` is required and `{}` means "leave every setting as it
is": the meaning an absent member would have, which is exactly why absence is
refused. An absent member is never read as false, empty or "no limit": a client
that forgot a field would silently drop a child's limit. The rule for later
versions follows from that. The members required today stay required. A
member added later is optional and has a stated default, so a set built by an
older app keeps being accepted by a newer server, and the default is chosen
so that leaving the member out can't loosen what the profile may see.

**One validation for both forms.** The session form's body is checked by the
request schema before its handler runs, and then by the set parser. A signed
set is opaque to the schema until its envelope verifies. The envelope's
verifier (`appkeys.VerifyProfileSet`) checks the signature, the challenge and
the envelope's own fields, requires only that a set is there, and hands the
`set`, `pairs` and `edits_seen` back as sent; it applies none of the
protocol's rules for what they hold, because a refusal there would name
`body.payload` and not the member. The handler then runs those three through
the same schema as the session body they would have been
(`validateSignedProfileSet`), and both forms go through the one parser
(`handlers.CheckProfileSet`) before anything is spent or locked. That shared
rule refuses everything the protocol's own content rule refuses
(`appkeys.Verify`, which the protocol's test vectors still run). A payload
with no set, or a null one, is a fault of the envelope. The two forms therefore cannot disagree on what a set may
hold, and they name a fault at the same location (`body.set.selected[2].name`)
with the same code. A table test sends each malformed set both ways and
requires identical answers.

The content hash is SHA-256 over a canonical JSON document of the version,
base version, intent, explicit deletions and selected items as sent, members the server doesn't know included, keys sorted,
numbers read as doubles, and each `pin` reduced to its kind (`set`, `keep`,
`clear`). PIN digits stay out of it: a plain hash of a one-profile set would
give a four-digit PIN up faster than its bcrypt hash would. A `set` PIN is
compared with the stored bcrypt hash instead. `pairs` and `edits_seen` are not
content.

**Compared with what is stored now.** A newer set makes each profile equal its
item, except for settings marked `server_local`. Every field, PIN and setting
is compared with what the server stores at that moment, never with the last
set it accepted, and written only where it differs. An identical set writes
nothing: no row, no revision, no `pin_revision`, no access-policy revision.
`keep` never touches a PIN, including a longer PIN set on this server.

**Edits the sender hasn't seen.** `GET /profiles/set` answers `edits_token`,
which names the person's own edits on this server that no accepted set has
settled. A set sends it back as `edits_seen`. When the server holds such
edits, a newer set whose `edits_seen` is not the current token is stale and
writes nothing, so a set built before an edit can't silently undo it; with
none, `edits_seen` is not looked at. A repeat of the held version stays a
no-op whatever it says. The edits are described next.

**Edits made on this server.** A profile from the set can still be changed on
each server outside the set. The server records each such change in
`profile_set_edits`, one row per profile (by `sync_id`) and field, so the
person's app can merge it and the owner's choice on this server is not undone
by a set built elsewhere.

- *Marks and overrides.* The account's own sessions, API keys and
  Jellyfin-compatible sessions make marks (`by = 'account'`). An
  administrator on an admin route, or signed in as the account, makes
  overrides (`by = 'owner'`); `actor_user_id` is the administrator. A set
  leaves an overridden field as it is and reports it in `overrides`; an
  owner's deletion of a profile hides it, so a set neither creates nor pairs
  that `sync_id` here and reports it in `hidden_by_owner`. The later edit of a
  field replaces the row, whoever makes it, so an override is not a lock: the
  person's edit of an overridden field on this server makes it a mark, with
  `replaced_owner` set. An edit of either key of a pair the settings contract
  mirrors records both keys, so it ends the override on both. A profile
  delete clears its overrides, and a profile an administrator deleted stays
  hidden until the owner clears it (below).
- *Detaching and matching.* Deselecting a profile or leaving profile sync
  moves the owner's field records to `profile_set_detached_overrides`,
  keyed by account, local profile ID and field. The previous shared ID
  remains available for admin review. The retained profile keeps its local
  values. Owner edits to retained fields refresh their revisions. A local
  edit by the person or an explicit clear releases that field. Clearing
  during detachment leaves the local value in place because there is no
  active set. When a profile matches again, the planner honors its retained
  fields before applying any shared values, including on the main profile.
  Settlement moves these overrides under the newly matched shared ID.
  A different local profile can take the former shared ID without inheriting
  the overrides. Deleting the local profile removes the retained records.
  To roll back the storage migration, first match the retained profiles
  again or have the owner explicitly clear their overrides.
- *Shared PINs.* The service refuses an administrator's change to a synced
  PIN, including through impersonation. The upgrade preserves existing PIN
  hashes and revisions. It converts older owner PIN overrides into pending
  account edits, with fresh edit revisions, for review in the person's app.
  The database rejects new owner PIN overrides.
- *What an accepted set clears.* It deletes exactly the marks its token was
  computed from, matched by revision, so a mark written after that read is
  kept. A mark with `replaced_owner` is kept instead, stamped `settled_at`, as
  the record that the person ended an override; a settled row is history only
  and counts nowhere. Rows of a profile the set removes go with it. A repeat of
  the held version clears nothing.
- *The token.* `edits_token` is `"e1."` and 32 characters of base64url
  SHA-256 over each open mark's `sync_id`, field and revision, sorted. The
  revision comes from a sequence on every write of a row, so an edit that puts
  a field back still moves the token; a timestamp could repeat. Owner rows are
  left out: the person's app cannot settle them. So the token names the
  account's open marks and changes when a mark is added, settled, or replaced
  by an owner's edit of the same field; an owner's other edits leave it.
- *What `sync_applied` holds.* The set's value of every field it carries, an
  overridden field included, as if it had been written. The PIN record
  contains its instruction only.
- *The owner clears.* The admin routes clear an override, clear a hidden
  profile, and dismiss a settled row, each in the set's own transaction
  (`WithProfileSetTransaction` with an empty deletion list), with the set's locks in the set's order and the edit row
  deleted last. Clearing an override applies the field's value from
  `sync_applied` with the set's per-field apply (`updateProfile` limited to
  that field, the four column-backed preferences included) under
  `WithoutRecording`, so the write is not an edit. A picture this
  server lacks waits for its upload; a setting the last set neither names
  nor resets is in no plan, so the clear writes nothing and the owner's
  value stays until a set names or resets the key. Clearing either half of a mirrored
  setting clears both rows, since a set writes the pair together. Clearing a
  hidden profile deletes the removal row only and creates nothing: the next
  accepted newer set creates the profile only if it has an item with that
  `sync_id` and the household has room; a
  set refused as a whole (a name clash, say) writes nothing; a set that
  pairs the `sync_id` with a profile on the account with no `sync_id`
  gives it to that profile, which keeps its history and needs no room, since
  the limit applies only to new profiles; and a repeat of the held version
  creates nothing. Each clear then calls the wake hook
  (`profileedits.Waker`) itself, since its writes record nothing for the
  request's middleware to wake on, and answers what the hook reported: true
  only when that call queued a wake. With nothing recorded in the request,
  the hook skips its check that an edit committed; the clear calls it only
  after its own transaction has.
- *What an override clear must match.* The list gives each override a token:
  a SHA-256 over the account, the profile and the field and, for the field
  and a mirrored setting's other key, the set's value and whether it resets
  it, whether a clear applies it (all from the same rebuilt record the clear
  writes), and the edit row's revision, which moves on every recorded edit of
  the field. It reads only the profile row and the edit rows, which the
  clear's transaction has locked; the value in force is left out, since no
  confirmation shows it and an inherited value moves with writes outside
  those locks. The clear is a
  guarded `PATCH` whose `If-Match` must match the token recomputed in its
  transaction, after the profile rows are locked and before the name check,
  so a set accepted after the owner read the list refuses the clear (412)
  instead of the clear applying a value the owner never saw.

**Recording edits.** The store's shared write helpers record, in the write's
transaction: `updateProfile` for the set's item fields, compared before and
after under the row lock (a web save sends every field, so presence would
mark them all); the setting upsert, compare-and-set and delete helpers for a
profile-scope key a set carries, when the profile's effective value changes.
The value is resolved before and after the write, in its transaction, by
`settingsresolve` over the same candidate query the settings routes use and
the same administrator defaults reader the store is given
(`PostgresProvider.WithAdminDefaults`), with no policy constraint: the
profile's own row (locked first), else the account-scope row where the key
resolves through it, else the administrator's default, else the contract's.
An account-scope value written through the settings routes takes the
account's preference-settings lock, as the recording writers do, so it can't
change in between; an administrator default is read from the shared cached
reader, as the read routes read it, and a change landing between the two
reads at worst records or skips one edit.
A write or reset that leaves the effective value unchanged records nothing,
with the key
its contract mirror names (`settingscontract.MirrorKey`) recorded alongside,
since a set leaves the pair alone while either is the owner's; the profile
delete for the removal. The preference columns are recorded
through their settings keys only. The pool-level profile update runs in a
transaction of its own so the avatar writes and their record commit together.
Who acted comes from a holder the request gets before auth
(`profileedits.Middleware`), filled in by the native and Jellyfin-compatible
auth: the account itself, an administrator acting on another account (an
admin route; the role the admin gate checks), or an administrator signed in
as the account. Another account that is not an administrator records
nothing: no route lets one write another account's profiles, and either
label would be wrong. A write with no holder or no account
named (background work), and a context marked `WithoutRecording` (the set's
own apply, a restore set, a profile import), records nothing; restore and
import also write through raw SQL the recorder never sees. The username
rename skips a main profile with a `sync_id`, and the Jellyfin-compatible
configuration writer skips a value equal to the stored one. The SQLite user
store records nothing; it does not take sets either.

The edit rows are the last rows any transaction locks: after the account
locks, the account row and the profile rows in the set, and after the profile row
in a profile save, avatar write or delete. The account's preference-settings
lock comes first: the profile, settings and Jellyfin-compatible configuration
transactions, a profile delete and the set take it always; the pool-level
profile update (the avatar routes) takes it always too, since it may also
lock the account row for an access field's revision; a pool-level setting
write takes it when it may record an edit, and otherwise writes one row on
its own and locks nothing else. An account deletion takes it before it locks
the account row. So a deletion runs wholly before or after a
recorded edit, never between the write and its record. The recording
statement also key-share locks the profile row it reads, so a delete of that
profile that took no such lock either waits for it or leaves it no profile.
The table has no foreign keys: one to `users` would take a key-share lock on
the account row on every edit. Deleting an account deletes its rows after the
account, in the same transaction, at both deletion sites.

After a request that recorded an edit, the middleware calls the server's
waker for each account that got one, on its own goroutine so the response
never waits for it. A caller that needs the answer calls the waker after its
write commits and gets it within five seconds. The waker queues a
`background_wake` push for each of the account's registered phones, at most 20
(`internal/notifications/push_profile_set.go`): a person can set a wake off
from their own session, and each phone costs an attempt row and a relay call.
The 20 are the phones a push was most recently accepted for, then the most
recently registered. APNs and FCM accept a push only for a real token of the
app, so registrations that never had a push accepted, such as ones with
made-up tokens, cannot take the place of a phone that has. That protects only
phones that have had a push accepted: a genuine phone that never has ranks by
registration time among the rest, so 20 more recently registered made-up
registrations rank ahead of it. With more than 20 live registrations, a new
phone that has not had a push accepted yet ranks behind 20 that have, and may
get no wake until a push to it is accepted. It wakes only for the request's
own edits that committed: the request remembers every edit revision it
recorded per account, and the waker checks that a row carrying one of them
exists. Revisions come from a sequence, so a write that rolled back sends
nothing, even when another request's edit of the account committed; that
request has its own wake. A later edit of the same field writes a new
revision over the row, so a request whose only edit was replaced that way
answers false and the later request's wake covers it. At most one wake goes
out a minute per account, on every API server, measured from when each wake
is admitted. The waker first reads the account's row in
`push_profile_set_wakes` without a lock, and inside the minute answers false
before reading any registration. Otherwise one statement decides and records
the wake: an upsert of that row that writes the new time, read from the clock
when it writes the row, after any wait for it, only when the last one is a
minute old. Two servers recording at once
queue one wake, no server keeps a timer, and removing a phone and registering
it again does not reset the limit, since the row is not tied to the account's
devices. The time is recorded in the transaction that queues the wake's
attempts, so a failure to queue them rolls it back. A send that fails after
that keeps the time, and the account's next edit inside the minute is not
pushed; the app learns of it when it opens. A second edit inside the minute
queues nothing; the phone learns of it from the next wake or when the app
opens. The table has no foreign key to `users`, which would lock the account
row on every wake and could deadlock with an account deletion. Notification
retention deletes rows a day old instead, a deleted account's included; until
then a deleted account's row is harmless, since account IDs are not reused.

The waker answers true when, and only when, this call queued a wake after the
edit committed: the wake's attempts were written and committed for at least
one phone. The answer is about the wake being queued, not delivered; it stays
true if the send then fails or runs out of time, so a caller may say a wake
was queued for the edit, not that a phone was reached. It answers false inside
the minute after another wake, while a wake for the account is still in
flight on this server, for an edit that rolled back, and with push off or no
phone to wake. A wake that left before the edit existed says nothing about
it. The waker never
fails the edit: errors are logged and the send runs in the background.

A wake is sent once and never retried. Its attempt row is inserted in flight,
as `retrying` with no `next_retry_at`, and the send records `delivered` or
`failed`. No claim query selects any of those, so no server's retry sweep,
including one of the previous release that would send it as an alert, ever
picks a wake up.

One wake of an account never overlaps the next. The phones are started in
the order above, four at a time, under one budget of 30 seconds, half the
one-minute interval, started when the wake is queued. Each send runs under
what is left of the budget: its relay requests, its database writes, and its
wait for the relay credential's lock all give up when the budget ends. That
lock is shared by every push the server sends; only a wake's wait for it is
bounded, and every other push waits for it as long as it is held, as before. One
send can take up to seven relay requests, more than the budget allows, so
there is no deadline per phone. A slow or dead registration holds one of the
four slots, and the account's other phones go on in the other three. Four
keeps one wake to a quarter of the 16 workers the push dispatcher already
sends through the same relay with.

Once every send has returned, one statement records every phone still in
flight as `failed`, on a fresh context limited to five seconds: a send that
panicked or stopped before it recorded an outcome as `wake_send_unfinished`,
a phone the budget didn't reach or let finish as `wake_out_of_time`. A
later wake may reach such a phone; nothing retries it, and the app reads the
set when it opens. The relay requests stop when the 30-second budget ends,
and that last write follows on its own five-second context, so the account's
in-flight mark, released after that write, a panic included, is held at most
35 seconds after the wake is queued. If that write fails or times out, the
server logs it and the rows stay in flight: no claim query selects them, so
nothing sends them, until the notification retention task marks them failed
once they are ten minutes old. By default that task runs daily; an
administrator can change or disable its schedule, which leaves such rows in
flight longer. A wake is queued up to five
seconds after its time is admitted, so it has ended within 40 seconds of
that, before the account's limit lets another start; a test holds the budget
plus the final write under the interval less those five seconds.

On each server, a wake of an account also does not start while the previous
one is still in flight there. That guard is a mark in the process, taken
only once the edit is known to have committed; a row in the database would
outlive a process that stopped mid-wake and hold the account's wakes until
retention. A committed edit that meets the mark answers false and queues
nothing. If the wake holding it then queues nothing (every phone went away
before its insert, or the insert failed), neither edit is woken; the app
reads the set when it opens and at the next wake. Across servers, the
budget and the account's limit row keep wakes apart. The worst case for one
account is one wake at a time on a server, each ending within 35 seconds of
being queued. Only a process that stops mid-wake, or a last write that fails,
leaves a row in flight. The push queue gauge leaves wake rows out,
because no worker ever claims one, and the notification retention task (by
default daily; the schedule can be changed) marks a row that has been in
flight for more than ten minutes as failed.
Retention deletes wake rows after seven days.

**Mapping and capacity.** The first selected profile maps to the household
primary. In an empty household it becomes the primary. Other items match by
`sync_id` or by confirmed local IDs in `pairs`. Keep unmatched local profiles
and include them when counting available places. A person chooses the subset
for each account. If additions exceed the limit, refuse the selection as a
whole with 422 `profile_limit`. A reduced limit still permits updates to
profiles already present. A concurrent change to the account limit or access
policy makes the write resolve the limit again.

**Names.** The server decides whether two names are the same: trimmed and
compared without case, as everywhere else. A device's own list may compare
names exactly, so it can hold `Sam` and `sam`; it does not reproduce the
server's comparison, and goes by the answer. Every name clash is one answer, 422
`name_conflict` at an item's name, judged after the version like any other
refusal of a set that will write, so a stale set is told it is stale first. Two
items of the set with one name come first, at the later item. That compares the
names the set gives over every item, so an item hidden by the owner
counts, and so does one whose profile keeps a name the
owner gave it: clearing that name would otherwise bring the clash back with
nobody sending anything. Then the household as the set leaves it is checked,
so a rename chain applies, and an item named like a profile outside the set
refuses the whole set. There is no unique index on names. These five writers of
a profile's name each check it under the account's preference-settings lock,
taken before they read the names: a profile create and a profile rename (inside
`WithPreferenceSettingsTransaction`), the person's set and the owner's clear
of a name override (inside `WithProfileSetTransaction`), and an
administrator's change of the account's username, which renames the main
profile when it still carries the old username (`MutateAdminAccount` takes
`LockAccountForImport` first). They run one at a time, so none can take a name
another just took.

**What a new profile starts with.** The item's fields and settings, no picture
unless the item names a preset this server knows, and no PIN unless the item
sends `set`. A profile created from `keep` is reported in `awaiting_pins`
until it gets a PIN. A child profile starts with library limits on and no
libraries: which libraries a profile sees is chosen per server, and is
reported in `awaiting_libraries` until someone picks them.

**Pictures.** `preset:<id>` sets a preset this server knows; an unknown preset
keeps the current picture and reports the item in `awaiting_pictures`.
`sha256:<hex>` is matched against the label of the profile's own upload only,
never against bytes and never across profiles. A hash the profile doesn't
carry keeps the current picture until the app uploads it with that
`source_sha256`. An upload from before the label was kept gets the hash of
the server's stored copy (a re-encoded file) the first time it is needed. A
label can be stale if a node from an older release replaced an upload during
a rolling upgrade; it is not repaired.

**Settings that stay on one server.** Keys the settings contract marks
`server_local` (they name a library, section, collection or uploaded image)
are ignored on write and left out of `GET`. Unknown keys and keys not stored
per profile are ignored. A known key whose value this server refuses is
skipped, the server's value kept, and listed in `skipped_settings`. `null` is a
value; `settings_reset` removes the profile's own value so it inherits again.
The four preferences the profile object still serves from columns
(`auto_skip_intro`, `auto_skip_credits`, `auto_skip_recap`,
`auto_play_next_preview`) are written with their settings.

**Detachment and permanent deletion.** Omission clears only the sync ID,
position, applied record and related edit marks. The original profile and all
its data stay on the server. Only a confirmed `update` can include
`delete_ids`, naming participating profiles outside the selection. Recheck
membership and scope under lock. Each deletion uses the `deleteProfile`
transaction to remove its rows in every profile table,
its collections, its Jellyfin-compatible sessions, in the set's transaction,
then the same clean-ups after the commit (uploaded avatar, collection
artwork, devices, notification state, and the purges other services run).
Only profiles with a `sync_id` are ever removed, never the main profile. The
app confirms deletions with the person before it sends such a set.

**Locks.** The set's transaction takes, in order: the account's
preference-settings and section-override locks, the audit actors, the account
row, the collections of the profiles it removes in ID order, and every profile
row of the account in ID order; the edit rows come last. A writer that locks a
profile row and then the account row takes the preference-settings lock first,
so it runs wholly before or after a set: a profile save that bumps the access
revision, and the pool-level profile update the avatar routes use, both take
it before the profile row. A profile delete takes it too, and then locks the
account row before the profile row. An administrator's change of the account's
username takes it before the account row, since it may rename the main
profile. An allowance change takes the preference-settings lock before the
account row so a profile save can finish advancing the account's access
revision while it holds the manager's profile row. Approving a device sign-in
and creating an API key for a profile both lock the account row before any
profile row without taking the preference-settings lock. Deleting an account takes the
preference-settings lock before the account row at both deletion sites, so a
set and an account deletion run one after the other rather than deadlocking.
The set still starts over when PostgreSQL aborts it as a deadlock victim, as a
guard for a writer that breaks these rules; a set whose account is gone
answers as any request for a deleted account (`session_expired`).

**SQLite.** The SQLite user store keeps profiles in a per-account file while
other profile data lives in PostgreSQL, so a set can't be one transaction
there. `getAppKeyCapability` reports `profile_set` `false` and both routes
answer `capability_unsupported`.

## Rate limits

`createAppKeyChallenge` spends the per-address `key_challenge` budget;
`introduce`, `sign-in`, `enroll`, grant redemption, app code redemption and
`createAppCode` spend `key_sign_in`. Both default to 60 a minute with a burst
of 20, enough for a few waiting devices behind one address (each asks every
five seconds). `createInvitationAppCode` spends the invitation routes'
`invitation` budget, 20 a minute with a burst of 10: the invite page shares it
between the lookup, each code and each renewal. Neither budget can be spent
per key before the signature verifies; the challenge is what makes each signed
request single use.

Both of those are counted per client address, and stay so: a sign-in is
untrusted until its signature verifies, so there is no account to count it
against. What that means in practice:

- A device signs in with its key when its refresh token has run out, not on
  every start. One sign-in costs one challenge and one signed request.
- From one address, 20 devices can sign in at once and then one a second.
  A device over the budget gets 429 with `Retry-After` and tries again.
- The signed routes share one budget: an `introduce`, a `sign-in`, an
  `enroll` and a grant redemption from one address all draw on the same 60 a
  minute.
- Behind a reverse proxy that passes the client address on, each client has
  its own budget, and the proxy's own address has one ten times as large that
  all of them share. Behind a proxy that doesn't pass it on, every person's
  devices count as one client and share one 60 a minute, as they already do
  for password sign-in.
- An owner whose household or proxy needs more raises
  `ratelimit.auth.key_challenge.*` and `ratelimit.auth.key_sign_in.*`
  (requests per minute and burst).

`PUT /profiles/set` is limited per account, not per address: `profile_set`,
20 a minute with a burst of 10, is spent by the session's account, or by the
account a signed set names once its signature has verified
(`ratelimit.Middleware.AllowEndpointAccount`, called from the handler). A
household's devices share one address, and so does every account behind a
reverse proxy that doesn't pass the client address on; counting the address
would give all of them one person's allowance. The address still has a budget,
ten times the account's, spent in the gate before anything about the request
is trusted (`KeyEndpointByAccount`). An unverified signed request can only
count there. A forwarding proxy's own address gets that same tenfold budget,
not ten times it again. The signed form also spends a challenge, and has
spent it by the time the account's limit refuses the set.

## Multi-node rules

Each API process chooses its enrollment policy at startup. Challenges, used grants, app codes, keys,
waiting keys' last tries and sessions are Postgres rows, so a challenge issued by one
API process is spent once on any of them, and a revocation on one ends the
sessions every node checks. The app key sign-in and local password settings are read
from `server_settings` on each request. The rate-limit budgets follow the
rate limiter's backend (cluster-wide with Redis).
The profile set wake's one-a-minute limit holds across API processes
through one upsert of the account's row in `push_profile_set_wakes` (see
[The profile set](#the-profile-set)).

## The switch

`auth.app_key_sign_in` (default on) turns app key sign-in on or off
server-wide. It is read from `server_settings` on each request, so a change on
any node applies at once. While it is off, `getAppKeyCapability` reports
`disabled`, and the challenge, `introduce`, `sign-in`, `enroll`, grant
redemption, both app code issues and app code redemption,
`PUT /auth/keys/person`, `pending/{id}/approve`, a new binding on
`PUT /auth/keys/passkey-approval` and the signed form of
`PUT /profiles/set` answer `capability_disabled`; the invitation lookup reports `app_join: false`. A person's own key list and its deletes, the pending
list, `deny` and retiring a passkey stay open, so keys can be reviewed,
revoked and refused. Demo mode also closes retiring a passkey.

**Turning the switch off ends every session a key opened.** "The switch" is
one fact everywhere it is read: the setting on and demo mode off
(`auth.AppKeySwitchOn`). A settings write that turns it off, through
`PUT /admin/settings` or `PUT /admin/settings/{key}` (the setting going off,
or `demo.enabled` going on), ends every live session with a
`device_key_id` (`auth.EndAppKeySessionsTx`): the person's own device keys'
and those of apps enrolled with a grant. Sessions opened by a password, a
provider or device sign-in are untouched, and so are the keys. The sweep runs
in the settings write's own transaction, which holds the settings lock in
exclusive mode, so the write and the sweep commit together or not at all.
The sweep answers each session it ended with its account, and once the write
commits it withdraws their direct-connection enrollments, as sign-out does
([direct-connections-api.md](../direct-connections-api.md)), so a ticket
those sessions enrolled stops working at once rather than at the end of its
lease. A restore that brings back the setting turned off writes it through the
same settings path, and withdraws the same way after its transaction commits.
The sweep spans every account, so the withdrawal does not hold the write's
response: the write publishes its settings events and answers, and the API
server that committed it withdraws in the background, one coordination read
per account (`Coordination.RevokeSessions`), under one budget for the whole
withdrawal (`switchOffWithdrawalBudget`, a minute). A refused or rolled-back
write withdraws nothing. A failed withdrawal only logs; an entry the
withdrawal does not reach, because the store failed, the budget ran out or
that server stopped first, lapses at the end of its lease, as after any
failed withdrawal.
Turning the switch back on needs nothing: each device signs in again with the
key it holds. The sweep leaves a sign-in link's unredeemed app code in place:
its redeem reads the switch under the settings lock, as every key path does,
so the code is refused while the switch is off and works again if the switch
comes back on before the code expires.

**What the switch does not end.** A device that a key session approved has a
session of its own, opened by device sign-in rather than by the key, and stays
signed in when the switch goes off: a TV signed in by device sign-in, a
Jellyfin app paired by Quick Connect, and a remote-playback handoff. The TV and
the Jellyfin app renew like any session; a handoff ends by itself within 24
hours. To end them, the person ends those sessions from their list of
sessions (`deleteSession`), or an administrator ends one of the account's
sessions (`deleteAdminUserLoginSession`) or all of them
(`deleteAdminUserLoginSessions`, which also deletes the account's
Jellyfin-compatible and Audiobookshelf sessions). An uncollected device
sign-in a key session approved in advance is no longer honored once that
session has ended, by the switch or any other way: collection refuses it
([device-login.md](device-login.md), "The approving session").

What else a key session obtained stops working with it:

| Obtained through a key session | After the switch ends the session | What checks it |
|---|---|---|
| Profile token (`X-Profile-Token`) | at once | it travels only with an access token, whose session row is checked on each request |
| Direct-connection enrollment and its ticket | at once | withdrawn in the background once the write commits; the signaling stream closes |
| Events socket | within 15 seconds | the session row at connect and every 15 seconds |
| Playback control socket | within 15 seconds | the same check, every 15 seconds |
| Watch Together socket | within 15 seconds | the same check, every 15 seconds |
| Stream reference | at once | the session row on each media request |
| Plugin token or launch cookie | at once | the session row on each request |
| Direct download link | refused for new requests at once | the session row when a request starts |
| Audiobookshelf session | none to end | a key session can't open one: Audiobookshelf sign-in takes a password |

A direct download link's check runs when a request starts, so a transfer
already running is not cut off by this check. A download the server hands to a
streaming node redirects to the node with a token the node checks by its
signature alone, which lasts 15 minutes from the redirect.

Issuing a challenge or app code, replacing a person key, approving a pending
device, opening a key session, enrolling keys and verifying a signed profile
set all check the switch again inside their transaction under the settings
lock (`lockAppKeySwitch`). For sign-in and enrollment,
`lockChain` takes this lock after the account row lock
and, for a provider-bound key or session, after the installation row and
identity. Each path refuses with `capability_disabled` when the switch is off. So a key
sign-in and a switch-off serialize: either the switch-off commits first and
the sign-in is refused without a session, or the sign-in commits first and
the switch-off, waiting on the lock, ends its session. The key paths take the
lock in shared mode: they only read the settings under it, and none asks for
it in exclusive mode later in the same transaction (an app code's join takes
it exclusive before `lockChain`, and a transaction's shared request on a lock
it already holds exclusive is granted at once). Two key paths that take it
shared therefore don't wait for each other on it (a join holding it exclusive
is waited for, as any writer is), and none can hold it shared while waiting to
take it exclusive, the pattern that would deadlock two of them.

The sweep ends key sessions in one order (`endKeySessionsTx`): after every
plugin installation row (share), which its caller takes before the settings
lock for the one order, it locks the sessions in id order and takes no
installation row itself. Ending a session
writes only its row: a device sign-in the session approved in advance stops
being honored because collection reads the session's state, not because a
trigger rewrites the request (a migration dropped the trigger that did; no
row was rewritten). A schema check (`TestNoUnlistedSideWritesDB`) fails on
any trigger, rule or foreign-key action that writes another table on a write
to sessions, device sign-ins, keys or sign-in links, or writes one of those on
a write to another table, unless it is listed with its reason. It cannot see
SQL a function builds at run time (`EXECUTE` of a string).
Staged tests run, each in both orders and without a deadlock: logout against
the sweep; deleting an account against a logout and against the sweep; the
sweep against ending all of an account's sessions (as a password reset and
an administrator do) with two key sessions stored against their id order;
the sweep against revoking one device key, an account's keys, and unlinking
an identity, each with two key sessions; two revokes of one session with a
pre-approval committed between them; and a collect against the revoke of the
session that approved it, which never yields a session once the revoke has
committed before the collect reads it.

A key session can survive the sweep only in a database written or put back
by hand (`auth.app_key_sign_in` or `demo.enabled` stored without the
settings write), or when an API server still on the previous build opens it
during a rolling deploy. Such a session is ended at its next renewal
(`checkSessionStanding`, which `Service.Refresh` and plugin access renewal
share): the renewal reads the switch without a lock and, only when that
says off, takes every installation row (share) and then the settings lock
(shared), reads it again, ends the session in the sweep's order and answers as for a revoked session. Once that commits it
withdraws the session's direct-connection enrollments, as the sweep does. While the switch
is on a key session's renewal costs one extra read and takes no lock: a
switch-off that commits just after that read ends the session in its own
sweep, so the tokens that renewal mints name a revoked session and fail on
first use. Its access token is refused from then on, and the session does not
come back when the switch does. Only a session with a `device_key_id` reads
the switch there; requests with an access token don't. So a key session the
sweep missed that never refreshes keeps its access token until it expires
(8 hours by default). During a rolling deploy, an API server still on the
previous build opens key sessions without reading the switch inside its
transaction, and its refresh does not end them; those end at the next refresh
an updated server handles. A server on an earlier build of this change
also honors a device sign-in approved in advance whose approving session
ended while it ran, takes request rows before session rows when it ends
sessions (so it can deadlock with this build's paths that end sessions), and
transfers ownership without the ownership lock
([device-login.md](device-login.md)).

**The Owner.** While the Owner holds a live key session, only the Owner may
turn app keys off or demo mode on through the settings write; anyone else is
refused `owner_protected`, as for any other change to the Owner's account
(`auth.CheckSwitchOffActor`, decided in the write's transaction before the
sweep, where every key path waits on the settings lock; it reads ownership
under the ownership lock, which the write takes before the settings lock and
a transfer and the recovery command take before any row; see "Lock order").

A session another app's key opened, if one still existed, would be answered
403 `permission_denied` by the origin gate on `createAppCode`,
`enrollAppKeys`, `approvePendingAppKey`, `putPasskeyApproval` and `replacePersonKey` before those
operations' `capability_disabled`. Backups classify it as an access setting:
a restore keeps the stricter of the live and the backed-up value.

**Demo mode.** On a demo server (`demo.enabled`) every visitor signs in to
one shared account. A key a visitor enrolled would be a lasting credential of
theirs on an account that isn't theirs, able to replace the person key or
approve devices after they left. So in demo mode app key sign-in is off for
everyone, administrators included, whatever the setting says
(`appKeySwitch`): the capability reports `disabled` and the same routes
answer `capability_disabled`, so a demo account never holds a key and one
enrolled before demo mode was turned on does not sign in. It is one
condition where the switch is read, so every route the switch closes
inherits it. A `demo.enabled` that can't be read fails those routes; it is
never taken as "not a demo". Approving a device sign-in in advance is not behind the switch;
it carries the ordinary demo restriction (refused for a caller who is not an
administrator) and the device login capability reports `preapprove: false`.
Keys and approvals made before demo mode was turned on are not every
visitor's to see, and no visitor can change one (revoking a key, denying a
waiting device and withdrawing an approval carry the demo restriction,
approving is behind the switch). So for a visitor's own login session
`GET /auth/keys`, `GET /auth/keys/pending` and `GET /auth/device/preapprovals`
answer an empty list, and `GET /auth/keys/session` answers `list` true and
the rest false. One rule decides it (`demoVisitor`, through
`demoVisitorOwnSession` in `internal/apiv2`): demo mode is on and the caller
is not an administrator. It applies only to the account's own login
session, not another app's, and is judged before the rule on how that
session was opened. So a session opened by password, by device sign-in, by
demo sign-in or with no record of how gets the same answer, while an API
key, an administrator acting as the account and another app's session keep
their usual answer (403 `permission_denied` from the lists, every member
false from `GET /auth/keys/session`) and the setting is not read for them.
Empty rather than reduced: none of those rows is the visitor's, and an empty
list can't show a member added to the row later. A process whose reads of
the setting have all failed since it started answers a visitor's session 500
`internal_error`, not the list; one that has read it once answers from its
last value when a read fails. The administrator's lists are unchanged.

## Backups

Both key tables are in the backup and come back on a full restore, so an
account with no password can still sign in on its devices once the server is
restored. The rules are in [backups.md](backups.md#credentials); in short:

- The live server's row wins wherever it has one, so on the server that took
  the backup a key revoked since stays revoked and a key enrolled since keeps
  working. The backup's other rows come back. A live key is written only onto
  the same account: one the restored data has with the live account's id and
  creation time. Where the backup gives that id to another account (an account
  deleted, and its id taken again after a restore moved the id sequence back),
  the live account's keys go with the live account, and the backup's account
  keeps its own keys as the backup has them. One exception: where such a live
  account holds a public key or key id the backup's account has (the same app
  install, enrolled since to another account, under the backup's account's id
  or a fresh one), the backup's row comes back revoked and the restore names
  it. The live server knows the install moved, so the restore fails safe: the
  install does not sign in as the backup's account. The row stays, revoked,
  because key rows are revoked rather than deleted while their account
  exists; like any revoked key, it no longer appears in a devices list.
- On a server that never held the keys, the backup's come back as the backup
  has them: a key revoked after the backup works again, and so does a person
  key replaced after it, as a password changed after the backup does. After
  such a restore, people check their devices list and revoke what they no
  longer use. The Silo apps also compare the server's key list with their own
  record at their next sign-in, but that is what the apps do, not something
  the server guarantees.
- Nothing is deleted except a restored row whose public key a live row of
  another account the restored data also has now holds, so a public key stays
  enrolled once, revoked rows included. Because a revoked row still holds its
  public key, an install whose restored key came back revoked enrolls a new
  key; it can't enroll the same one again. The restore revokes, during the
  restore, a provider-bound key whose sign-in link is not in the restored
  data, a key enrolled since the backup on an account the backup gives more
  authority, and a waiting device key only the backup has.
- A signed request names the server ID, so the keys work only where the
  restored server answers with the backup's: on the server it came from, or
  on an install with no accounts, which takes the backup's ID
  ([backups.md](backups.md#server-identity-on-a-full-restore)). A full
  restore onto a server that has an account keeps that server's ID, and the
  backup's keys come back revoked.
- A separate restore (`--into`) keeps no keys, and an account a restore set
  creates has none: its devices sign in another way and enroll.

What doesn't restore, and what a person sees:

- Login sessions: every app signs in again. One with a working key does that
  by itself.
- Challenges (`auth_key_challenges`): a sign-in in progress is refused once,
  and the app asks for a new challenge.
- Used grant IDs (`auth_grant_uses`): left out. A grant lives five minutes, so
  a restore never revives one that was used.
- Waiting keys only the backup has: the device enrolls again and waits for an
  administrator's approval again.
- Device sign-ins, including ones approved in advance: the TV shows a new
  code to approve.

The local network TLS key comes from `SECRET_KEY`, not the database. A
restore under another `SECRET_KEY` gives the server a new TLS key, and every
device reports that the server's key changed.

A restore of selected accounts does not carry the profile set: restored
profiles have no `sync_id`, so they are outside the set and the app pairs them
again. A full database restore carries everything, the edits made on the
server included (`profile_set_edits`): marks, overrides and hidden profiles
come back with the profiles they name. A restore set and a profile import
carry no edits and record none.

## Cloned databases

A cloned database carries the server ID (see
[server-identity.md](server-identity.md)) and every key with it. The clone
accepts the same keys as the original, and the server ID alone cannot tell
the two apart. That is consistent: whoever holds a copy of the
database already holds the same accounts.
