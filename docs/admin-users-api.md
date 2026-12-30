# Administrator accounts and access groups

The v2 administrator routes require an authenticated acting administrator and
retain the demo write guard. Scoped API keys retain their existing account and
access-group grants; they cannot impersonate accounts. A household primary
profile is not a server administrator.

An `admin:users` key cannot create or promote an administrator, or set an
administrator account's password, recovery email (`email`), role, or break-glass
flag. These writes return 403 `permission_denied`, including on the key owner's own account. Email is a recovery credential
because a reset link permits a full login session. Other account fields remain
subject to the Owner rules, and ordinary accounts remain editable within the scope.

`GET /api/v2/admin/users/capabilities` reports account management, guarded
configuration, transactional default-profile creation, and access-group support.
It also reports the account projections below that depend on optional services:
`account_devices`, `watch_summary`, `account_downloads` (the downloads list, summary
and series monitors), `request_usage`, `profile_sections` (profile page layouts) and
`profile_management` (profile reads and writes, below). A read whose flag is false answers 503.
`profile_avatars` reports that the profile collection below carries avatars.
The flags for managing one profile on another account (`profile_collections`,
`profile_catalog`, `profile_libraries`, `settings_effective`, `settings_batch`,
`settings_filters`, `navigation_shortcuts`, `plugin_settings`,
`profile_section_preview`, `profile_section_baseline`, `profile_section_visibility`,
`profile_section_validation`, `profile_avatar_writes`, `title_allowances`,
`server_collection_allowances` and `home_dismissals`) are described [below](#managing-one-profile-on-another-account).
Unsupported services return a capability or dependency Problem Details response.
The existing paginated account list remains at `GET /api/v2/admin/users`.

## Account editor

`GET /api/v2/admin/users/{id}` returns the canonical account editor and an ETag.
The tag binds the acting account/profile, account revision, and inherited group
configuration revision. Conditional reads support `If-None-Match` and 304.

`PUT` and `DELETE` of that resource require `If-Match`: missing guards return 428;
stale guards return 412. The account revision check, configuration change, and
revocation of affected direct and impersonation login sessions commit in one
transaction. A failed write rolls back all three. Existing account writers also
advance the revision. After a successful update (204), fetch the canonical editor
again before editing further. Deletion returns 204 and, on a server with an avatar
store, also removes the account's uploaded avatars (best effort; see
[blob storage](architecture/blob-storage.md#delivery)). It first takes the account's avatar lock, so
while an avatar write on the account holds it for 30 seconds the account is not
deleted and the answer is 503 `dependency_unavailable` with `Retry-After: 30`.

An update signs the account out everywhere (its login, impersonation and
Audiobookshelf-compatible sessions, approved device sign-ins not yet collected,
and its Jellyfin-compatible sessions) only when it sets a password, changes
`enabled`, or promotes the account to admin. Access-group, permission and
playback-quality changes keep the account signed in: they advance `access_policy_revision`, each request resolves
the current policy, and connected events sockets receive `access_changed` (see
[realtime-api.md](realtime-api.md#access-changes)). Profile verification tokens
stay valid: they are bound to each profile's own PIN, not to the account's
policy (see
[profile-verification-tokens.md](architecture/profile-verification-tokens.md)).
Library, stream-limit and download overrides never signed the account out and
still do not.

A promotion signs the account out because its sessions were opened for an
ordinary account, possibly by people the operator never meant to make
administrators (every visitor on a [public demo](auth-api.md#demo-sign-in) holds
one). Every session starts again under the new role, as it does when a sign-in
provider's role mapping or owner recovery promotes an account.

A demotion keeps the account signed in, but admin checks trust the role
in the access token, so the token must be replaced. Every request that presents
an access token minted before the change gets `401 token_refresh_required`. The login session and its refresh token stay valid, and a
refresh issues a token with the new role, so a demoted administrator loses admin
access on its next request. Clients refresh and retry once and never sign out on
this response. The same transaction ends every impersonation session the account
started or that views as it: a demoted administrator may not view as anyone, and
only the Owner may view as an administrator. Jellyfin- and
Audiobookshelf-compatible sessions are kept, because neither carries the role:
the Jellyfin surface reports every account as a non-administrator and resolves
access per request.

Omitted update fields preserve their values. Nullable policy overrides accept
`null` to restore inheritance. Explicit empty library and permission arrays,
`false`, and zero concurrency limits retain their distinct meanings. Account
identity and ordinary boolean fields reject null.

`reserved_live_streams` and `conditional_live_streams` limit concurrent tuner
and playlist sessions across an account's profiles; an account may have as many
as the two together. When a source has no connection left, a reserved stream
goes before a conditional one, which the web interface calls a standard live
stream. With both at `0` the account sees no live channels. The conditional
count is an integer on access groups, where `-1` is unlimited and the default,
and a nullable override on accounts, where `null` inherits the group's. The
reserved count is an integer on the account, `0` by default, and cannot be
unlimited. No access group sets it, and it cannot be `null`. An omitted update
keeps the current value. Live sessions also count toward `max_streams`.

`live_stream_priority` is a number from 0 to 100 on the account, 50 by default.
It decides between two reserved or two conditional streams: the higher goes
first. No access group sets it.

`max_remote_stream_bitrate_kbps` and `max_local_stream_bitrate_kbps` are separate
nullable account overrides. `null` inherits the corresponding access-group
value; `0` explicitly allows unlimited bitrate. Both access-group fields
default to `0`. Values are nonnegative integers in kbps. A policy edit changes
new playback sessions, not streams already playing.

`max_profiles` is the household profile limit and is a nullable account override
as well. `null` inherits the access group's `max_profiles`, and a value of at least
1 replaces it. An administrator or an account outside every group inherits 5, and
an access group created without a value gets 5. `effective_policy.max_profiles` is
the limit that profile creation enforces: an account at its limit gets
`409 conflict`, and profiles it already has above a lowered limit are
kept. An access group's own limit is set and read through the access-group
operations. `GET /api/v2/admin/users/capabilities` reports `profile_limits: true`
when access groups and account overrides take `max_profiles`. The account
itself reads the same limit as `max_profiles` on its own `listProfiles`
response (omitted when the server could not read it, and on a remote-playback
handoff), so a client can stop offering a new profile once the household is
full.

`POST /api/v2/admin/users` returns 201 with `{ "id": "..." }` and `Location`.
Default-profile creation, when requested, uses the existing transactional
provisioner. Unsupported transactional profile storage fails before account
creation. Username/email conflicts return 409.

Account listing accepts `GET /api/v2/admin/users?identity=...` for an exact,
case-insensitive match against either username or email. Surrounding whitespace
is trimmed; partial matches, wildcard expansion and mailbox-provider aliases
are not applied. Matching runs in the database before pagination and includes
disabled and administrator accounts. Omit the filter to retain the full listing.
The continuation cursor binds the filter and acting account; changing either
requires starting a new listing. Account capabilities advertise
`exact_identity_filter`. Existing `admin:users` keys may use this read.

An identity lookup does not reserve an identity or authorize a change. Conditional
account updates and database uniqueness remain authoritative at write time.

## Policy defaults

An account's unset policy field takes its access group's value. Admin accounts
never belong to a group: their unset fields resolve to full access, the access
the Owner has, and an override on an admin account still restricts it. A
regular account with no group uses the built-in no-group values, which match
full access except that server-prepared downloads
(`download_transcode_allowed`) are off.

`GET /api/v2/admin/users/policy-defaults` returns both layers, `admin` and
`ungrouped`, in the shape of `effective_policy` without `permissions`, so
clients show where a default comes from without keeping their own copy. The
values come from the server build. Account capabilities advertise
`policy_defaults`. Existing `admin:users` keys may use this read.

## Library lists

An account's or access group's `library_ids` is `null` for every library and an
array for exactly the listed ones, so `[]` allows none. Create and update return
`422 validation_failed` at `body.library_ids` when the array names a library that
does not exist; a guarded update checks its precondition first. Whichever API
writes these lists, and the [invitation](invitations-api.md) lists too, the
database keeps only libraries that exist, and a write racing a library delete
waits for it as it would behind a foreign key.

Deleting a library removes its ID from every account, access group and
invitation in the same transaction. A list left with no IDs stays `[]` and never
widens to `null`. The edited accounts and groups get new revisions, so an editor
holding the old ETag gets 412 instead of writing the deleted library back.

## Passwords

Account editor and list rows carry `password_login` and `password_change_required`.
`password_login` is true while the account can sign in with a local password: local
password sign-in is on for it and it has a password. Linking OIDC or LDAP turns it off
unless the account is break-glass. Clearing `break_glass` also turns it off for a
[usable provider link](architecture/external-sign-in.md#local-password-policy)
unless the account must replace a temporary password or the same update sets a
password. Setting a password on
update turns local password sign-in back on, so `password_login` is true afterwards;
this is how an administrator recovers an account whose provider is gone, and
clients keep the set-password action for accounts where it is false. Only the server
Owner may set the password of its own account while `password_login` is false for it
(403 `permission_denied`), so an admin cannot turn its own password sign-in back on and
keep its role through provider demotion. A password
reset link needs `password_login` (see below). `password_change_required` is true
while the account holds a temporary password.

Create and update accept `require_password_change` to make the password in the same
request temporary. At its next sign-in the account must choose a new password before
its session can do anything else (see
[temporary passwords](auth-api.md#temporary-passwords)). The flag is only valid
alongside `password`; sending it alone returns `422 validation_failed` at
`body.require_password_change`. Because the password write turns local password
sign-in on, the flag also works for an account that had it off. A
password sent without the flag is not temporary and clears a pending change. Setting a password still revokes the account's login
sessions.

A password set on create or update follows the server's
[password policy](auth-api.md#account-passwords); a refused one returns
`422 validation_failed` at `body.password`, with a code and detail that name the rule.

`POST /api/v2/admin/users/{id}/password-reset` issues a password reset link, so an
administrator can help a locked-out account without handling its password. The body
is `{ "delivery": "email" }` or `{ "delivery": "link" }`, and the response is 201:

| Member | Meaning |
|--------|---------|
| `delivery` | The requested delivery. |
| `delivery_status` | `sent` or `failed_or_unknown` for email; `not_requested` for a link. |
| `reset_url` | For `link` only: the link itself, disclosed once. |
| `expires_at` | When the link stops working, 24 hours after issue. |

`email` sends the link to the account's address and never returns it. When the mail
server does not confirm delivery, the link is still live: send again or create a link
instead. `link` returns the URL for the administrator to share with the account
holder. The URL is a bearer credential for the account's password until it expires.

An account holds at most one live link: issuing a new one replaces the old. The link
works once. Changing the password or recovery email also retires it; changing only
the email's letter case preserves it. The public side of the flow
is described in [password reset links](auth-api.md#password-reset-links).

| Condition | Result |
|-----------|--------|
| No such account | `404 not_found` |
| Account without local password sign-in (`password_login` false), account disabled, or no email address for `email` | `409 conflict` |
| Recovery email or account eligibility changed while issuing the link | `409 conflict`; reload the account before trying again |
| Email not configured for `email` | `409 capability_not_configured` |
| No server public URL (`server.public_url`) | `409 capability_not_configured` |

Account capabilities advertise `password_reset_link` (a public URL is configured)
and `password_reset_email` (email is also configured). The operation is not
retryable: each call replaces the previous link. The request log records each issue
against the acting administrator and target account. Scoped `admin:users` keys do
not reach this route, and the handler refuses a scoped key for an administrator
account in any case.

`POST /api/v2/admin/users/{user_id}/sign-in-links` makes a single-use sign-in link
for a person who lost every device. A scoped API key can never make one;
otherwise the rule is the one for setting the account's password. It works for
an account with no password, and it is refused for an account that may not sign
in with a local password on this server (`local_password_allowed` false). See [sign-in links](auth-api.md#sign-in-links).

### Two-step sign-in

Account rows and the editor carry `second_factor_enrolled`: a password sign-in to the account
asks for a second step.

`POST /api/v2/admin/users/{user_id}/second-factor/reset` (`resetAdminUserSecondFactor`) turns
it off for a person who lost their authenticator app and recovery codes. It removes the app,
the codes and the wrong-code counts, and signs the account out everywhere, app keys and links
included. A password the account has stays. If the account signs in with one, it is enough on
its own again. The reset is audited as `user.second_factor_reset`. If the server sends mail and
the account has an address, the person is told by email, on a best-effort basis. The answer's `delivery_status` is `sent`,
`not_configured`, `no_address` or `failed_or_unknown`; unless it is `sent`, tell the person
yourself.

| Condition | Result |
|-----------|--------|
| No such account | `404 not_found` |
| The account does not use two-step sign-in | `409 conflict` |
| The caller's own account, the Owner's, or another administrator's for a caller who is not the Owner | `403 permission_denied` |
| The caller uses two-step sign-in and proved no second step in the last 10 minutes | `403 recent_second_factor_required`; see [Actions that need a recent second step](auth-api.md#actions-that-need-a-recent-second-step) |

`silo auth second-factor reset -user <name or email>` does the same from a node's shell, for
any account, the Owner's included. It needs only the server's `DATABASE_URL`. It sends no
email, and its audit row has the method `CLI`.

Creating an administrator, promoting an account and the other changes that hand out access
follow the same rule. An admin API key and an Audiobookshelf sign-in cannot prove a second
step, so for an account with two-step sign-in they are 403 there and nothing changes.

### View as user

`POST /api/v2/admin/users/{id}/impersonate` returns the shared token-pair contract.
It creates a login session and has no replay identity. Clients must not retry an
uncertain response automatically. The web client checks its captured authority
before installing returned credentials.

The impersonation session opens a PIN-locked profile without its PIN; managing
the household still needs the primary profile's PIN (see
[profile-verification-tokens.md](architecture/profile-verification-tokens.md#credentials-that-need-no-token)).

## Server Owner

The account created by first-run setup is the server Owner. On a server set up
before the Owner existed, the earliest-created enabled administrator became the
Owner; a server with no enabled administrator at that point has none. There is at
most one Owner, and `is_owner` in the account projection marks it.

Only the Owner manages administrator accounts. Other administrators manage
ordinary accounts and their own account, and receive `403 permission_denied` when
they:

- create an administrator, promote an account to administrator, or invite one;
- update, delete, or issue a password reset for another administrator or the
  Owner;
- change an access-policy override on their own account (libraries, playback
  quality, stream, transcode and bitrate limits, the transcode, download and
  request switches). An update that re-sends the stored values is not a change;
  other fields of their own account stay editable;
- create an API key for another administrator or the Owner, or change or revoke
  one of their keys.

No account may change its own role, disable itself, or delete itself through these
routes, and that includes the Owner; those writes return the same 403. Nobody may impersonate the Owner. Administrators may still impersonate only
non-administrators, but the Owner may also impersonate other administrators.

`POST /api/v2/admin/users/{id}/transfer-ownership` makes another enabled
administrator the Owner and returns 204. The caller must be the Owner, signed in:
an API key or an impersonation session receives `403 permission_denied`, and so
does any caller that is not the Owner. A target that is not another enabled
administrator returns `422 validation_failed`. The previous Owner stays an
administrator. The operation is not retryable; a replay is
refused because the caller is no longer the Owner. The capability endpoint reports
`ownership_transfer`. Moving ownership ends every session in which someone views the
server as the new Owner and the previous Owner's sessions viewing as other
administrators. It ends what the new Owner set going while ordinary, as a promotion does
(see below), since the previous Owner could have created some of it; the new
Owner creates new keys. It also revokes pending
administrator invitations, which the new Owner can resend.

Making an account an administrator ends everything it set going while it was
ordinary, as listed under "Promotion" in
[app-keys.md](architecture/app-keys.md#promotion). Any administrator may create
some of those for an ordinary account, so after a promotion they would carry
administrator authority that only the Owner grants. Creating an API key
for another account checks both accounts in the transaction that stores the key:
the check sees a promotion or ownership transfer that commits first, and a later
promotion of that account, or transfer of ownership to it, deletes the key with the
account's other keys.

These rules stop an administrator who deliberately tries to exceed its authority.
They check the caller's standing when the request arrives; except for API key
creation, above, they do not order simultaneous requests around an ownership
transfer, which a server sees rarely.

When the Owner account is lost or locked out, someone with shell access to a node
and the server's `DATABASE_URL` (no other server secret) recovers it with `silo owner set <username>`.
In the omnibus image, `DATABASE_URL` lives in the s6 container environment, which
`docker exec` does not load, and the bundled PostgreSQL admits the `silo` role only
from the `silo` account, so the command runs as:

```sh
docker compose exec silo /command/s6-envdir /run/s6/container_environment \
  /command/s6-setuidgid silo silo owner set alice
```

`silo auth local-login enable` runs the same way. The command makes that
account the Owner, enables it, and grants it the administrator role if needed; a
role or status change signs the account out. The previous Owner stays an
administrator.

The Audiobookshelf listener's user routes (beta, `/api/users`) change accounts
through the same account administration, so these rules apply there too: an
Audiobookshelf user is a login account, and the server Owner is its `root` user.
An account created there gets a default profile and, without an email, a
reserved `.invalid` placeholder address that the listener reports as no email.
Its library permissions change only the account's audiobook libraries.

## Access groups

`/api/v2/admin/access-groups` supports bounded list and create operations; the
`/{id}` resource supports canonical GET, guarded PUT, and guarded DELETE. Create
returns 201 and Location. Update returns the new canonical representation and
ETag; delete returns 204. Missing/stale guards return 428/412.

`DELETE /api/v2/admin/access-groups/{id}` moves the group's members into the
default group in the same transaction and advances their
`access_policy_revision`. Members stay signed in and get the default group's
access on their next request, as for a single account moved between groups.
A group that a sign-in provider's group mapping uses, as a rule's target or its
fallback, is not deleted: 409 `conflict` names the plugin. Change the mapping
first ([Access groups from provider groups](architecture/external-sign-in.md#access-groups-from-provider-groups)).
A group used by pending, unexpired invitations is not deleted either: 409
`conflict` gives the count. Revoke them first. Deleting a group also revokes its
expired invitations in the same transaction, so resending one cannot create an
account in the default group. Accepted and already revoked invitations do not
block deletion; they only lose their group reference.

Changing an account's `access_group_id` pins it: a linked sign-in provider's
group rules leave the account alone until an administrator hands it back with
`updateAdminUserAccessGroupManagement` or adoption ([auth-api.md](auth-api.md#external-sign-in)).

Group configuration changes advance a monotonic revision, including default-group
changes. Canonical editor responses exclude changing membership counts; list
responses include them. Group changes and account policy propagation share the
same transaction and lock order. Group and account writes have no automatic
response replay; after an uncertain result, reload before starting another intent.

## Account projections

| Route below `/api/v2/admin` | Response |
| --- | --- |
| `GET /users/{id}/profiles` | Complete profile collection with string IDs, `sync_id` (as on `GET /api/v2/profiles`), names, `has_pin`, `is_primary`, `is_child`, `last_seen_at`, and the `avatar`, `avatar_url` and `avatar_source` that `GET /api/v2/profiles` returns for the same profile |
| `GET /users/{id}/api-keys` | Bounded metadata-only key collection; no stored credential |
| `GET /users/{id}/ips` | Bounded IP history for one account, each address with its `location` |
| `GET /ips?ip=...` | Bounded account history for one valid IP address |
| `GET /users/{id}/settings/values` | Bounded setting-value collection and contract revision |
| `PUT /users/{id}/settings/values/{key}` | Validated setting value |
| `DELETE /users/{id}/settings/values/{key}` | 204 |
| `GET /users/{id}/devices` | Complete device collection for one account (`listAdminUserDevices`) |
| `GET /users/{id}/keys` | The account's Silo app keys (`listAdminUserAppKeys`), each with `enrolled_at` and `enrolled_ip_address`, the address it was enrolled from (empty when unknown); see [auth-api.md](auth-api.md) |
| `GET /users/{id}/watch-summary` | Finalized play totals over recent days (`getAdminUserWatchSummary`) |
| `GET /users/{id}/downloads` | Paginated managed device downloads (`listAdminUserDownloads`) |
| `GET /users/{id}/downloads/summary` | Managed download totals (`getAdminUserDownloadSummary`) |
| `GET /users/{id}/download-subscriptions` | Paginated series monitors (`listAdminUserDownloadSubscriptions`) |
| `GET /request-users/{user_id}/usage` | Effective request policy and quota use (`getAdminRequestUserUsage`) |

Every account projection answers 404 for an unknown account and 422 for a malformed
identifier.

Paginated reads accept `limit` (up to 200) and signed `cursor`; responses expose
`items` and `page`. Cursors bind the actor/profile, target, filters, and page size.
IP queries accept `days` from 1 to 365, defaulting to 30. Their cursor preserves a
fixed observation window and deterministic last-seen ties. Newer events do not
move earlier groups across that cursor. Addresses are returned without CIDR masks.
Each address carries `location`, `local` or `remote`, classified from the address
alone: private, loopback and link-local addresses are local, everything else is
remote. Request logs do not record the network-access route or whether the
address was a forwarder's, so a request from a private address that reached the
server through a network-access provider, or through a forwarder outside
`clientip.trusted_proxies`, reads as `local` here even though playback treats it
as remote.

A profile's `last_seen_at` is the latest time any device registration reported the
profile, and null when none has. The device collection lists every device the
account's apps registered and every device that holds saved per-device settings,
most recently seen first; `last_seen_at` is the latest registration (null for a
device known only from saved settings), `last_updated` the latest of registration
and saved-setting writes, and `override_count` the saved per-device settings across
profiles. Each device lists its profiles with the same fields; `profile_name` is
empty when the profile no longer exists.

The watch summary accepts `days` from 1 to 365 (default 30) and an optional
`profile_id`. It totals the finalized attempts that ended at or after `since` (now
minus `days`): `plays`, `completed_plays`, `watched_seconds` and `last_played_at`
(null when none). `watched_seconds` is watch time, not a position: each attempt's measured
`played_seconds`, or, for an attempt recorded before measurement, its end position
capped at its wall-clock length. Those are the attempts `listAdminPlaybackHistory` lists with the
same `user_id`, `profile_id` and `ended_after` set to `since`.

The request usage read reports the account's effective request policy as the
request service resolves it: `requests_enabled` (the server switch), `allowed`
(false when the account's switch, group or approval mode blocks it), `unlimited`,
`used`, `max_requests`, `window_days`, `window_start`, `remaining` and
`auto_approve`. An unlimited account is not counted, so `used` is 0.

### Profiles and PINs

An administrator can manage any account's household profiles without
impersonating it. There is no account-level PIN: a PIN belongs to one profile,
and the primary profile's PIN is the one that guards household management.

| Route below `/api/v2/admin/users/{id}/profiles` | Response |
| --- | --- |
| `POST /` | Creates a profile from the `createProfile` body (`createAdminUserProfile`); 201 with the profile |
| `GET /{profile_id}` | The profile as `listProfiles` reports it (`getAdminUserProfile`) |
| `PATCH /{profile_id}` | Updates it from the `updateProfile` body (`updateAdminUserProfile`) |
| `DELETE /{profile_id}` | Deletes it as `deleteProfile` does (`deleteAdminUserProfile`); 204 |

These run the same validation and writes as the household's own `/api/v2/profiles`
operations. The acting-admin check replaces the household-manager check, so no
primary profile or `X-Profile-Token` for the target account is needed.
Only the account holder can change a synced PIN. An administrator supplying
`pin` for a synced profile, including through impersonation, receives 403
`permission_denied`. For a local profile, `PATCH` with `"pin": null` removes
the PIN and a new value
replaces it. Either change advances the profile's PIN revision, which ends its
outstanding profile tokens, and clears its wrong-PIN lockout. The account's profile
limit and the per-account name check still apply (409), and the primary profile
cannot be deleted (409). The Owner rules apply to every write: only the Owner may
change the Owner's or another administrator's profiles (403 `permission_denied`
otherwise), because a primary profile's PIN guards that account's admin access. A profile that is not one of the account's answers 404,
as does an unknown account. Writes are audited like other admin mutations. A
profile delete, and an update that changes `avatar`, take the account's avatar lock:
while another write on the account's avatars holds it for 30 seconds, nothing
changes and the answer is 503 `dependency_unavailable` with `Retry-After: 30`.

### Profiles from the person's app

A household whose profiles come from the person's app (a profile set, see
[auth-api.md](auth-api.md#household-profiles)) records edits made on this server.
An administrator's edit of a field is an override: the person's later sets leave
it as it is. An administrator deleting such a profile hides it: their sets don't
bring it back. These routes show those records and end them.

| Route below `/api/v2/admin/users/{id}` | Response |
| --- | --- |
| `GET /profile-set/edits` | Every record (`listAdminUserProfileSetEdits`): `{ "edits": [...] }` |
| `PATCH /profiles/{profile_id}/overrides/{field}` | Clears one override (`clearAdminUserProfileOverride`): body `{ "state": "cleared" }`, `If-Match` the record's `etag`; 200 `{ "applied", "wake_queued" }` |
| `DELETE /profile-set/hidden/{sync_id}` | Clears one hidden profile (`clearAdminUserHiddenProfile`); 200 `{ "applied": false, "wake_queued" }` |
| `DELETE /profiles/{profile_id}/settled-edits/{field}` | Dismisses one settled record (`dismissAdminUserSettledProfileEdit`); 204 |

Each record has a `kind`:

- `override`: a field the owner set here.
- `hidden`: a profile the owner removed here. It has no `profile_id` and no
  `field`; `profile_name` is the name it had.
- `unmerged`: the person's own edit here that their app has not merged yet. With
  no `field`, the person removed that profile. `replaced_owner` is true when it
  replaced the owner's value.
- `settled`: the person's edit of a field the owner had set, kept after their app
  merged it as the record that the owner's value no longer applies.

New kinds may be added. A record also carries `by`, `actor` (`id`, and `username`
while that account exists), `at` (the last edit of that field), `value` (the value
in force; for a setting, what the profile resolves to, with `inherited` true when
the profile has no value of its own), and the person's last set's value as
`set_value`, or `set_resets` for a setting the set resets. An `override` also
carries `etag`, the validator a clear of it must send. An override is not a
lock: the person may change the field here too, and their edit then replaces the
owner's as `unmerged`, and `settled` once their app merges it.

A profile outside the set keeps its existing owner overrides. Its
`profile_id` identifies the local profile and `sync_id` records the previous
shared ID. Use the local ID to distinguish two profiles that held the same
shared ID at different times. While detached, `clear_applies` is false.
A clear releases the field for a future match and leaves its current local
value in place. A later match preserves the remaining overrides.

Clearing an override is a guarded `PATCH` whose body is the state the
override is put in, `{ "state": "cleared" }`; that is the only state, so the
operation ends an override and does nothing else, and any other value, an extra
member or `null` is 422. It requires `If-Match` with the record's `etag`, so the
clear does what the owner was shown. The `etag` changes whenever what the
clear would do changes: the set's value of the field and whether the set
resets it (for a mirrored setting, either key), and `clear_applies`; and
whenever the override itself is edited again. It is built only from the
profile row and the edit rows, so it never moves because an inherited value
changed through the account or an administrator default. The precondition
exists so that a clear does what the confirmation the owner read said it
would. `If-Match: *` is the convention's deliberate overwrite: a caller that
sends it has been shown no confirmation and says outright that it takes
whatever the person's set holds at that moment. First-party clients never send
it; the web card always sends the `etag` of the record it showed. A
missing `If-Match` is 428
`precondition_required`; one that no longer matches is 412
`precondition_failed` with the current `ETag`, for example when the person's app
sent a newer set after the list was read. Nothing is written in either case.
The `etag` is compared inside the clear's transaction, on the profile rows it
has locked, so no set lands between the check and the write. Refusals come in
this order: 404 when there is no override of the field, then 428 or 412, then
409 for a taken name. The answer is a receipt with no `ETag`.

Clearing an override puts the set's value back at once, in one transaction that
takes the set's locks, and the set applies to the field again from then on.
Nothing it writes counts as an edit. Synced PINs have no administrator
override. A picture this server doesn't hold waits for
its upload. A setting the last set neither names nor resets has no value from
the set: the clear writes nothing, and the profile keeps the owner's value
until a set names or resets the key. `clear_applies` on the record and `applied` in the answer say which
happened. For a setting the settings contract mirrors in another key, clearing
either key clears both. Putting back a `name` that another profile on the account now has,
compared trimmed and without case as every profile write compares names, is
refused with 409 `conflict`, as the owner's own rename to it is: nothing is
written and the override stays until that profile is renamed. Clearing a hidden profile creates nothing. A newer set
creates the profile, as a new profile with no history here, only if it has an
item with that `sync_id` and the household has room for another profile;
an addition exceeding capacity returns `profile_limit`.
A set that has the item can still be refused as a whole (for example, its name
is now another profile's on the account), and then nothing is written. If it
pairs the `sync_id` with a profile on the account with no `sync_id`, that
profile takes the `sync_id` and keeps its history instead, and needs no room
in the household, since the profile limit applies only to new profiles.
`wake_queued` says only that a push was queued, not that the profile returned.
After a clear of an override or a hidden
profile commits, the server tries to wake the person's apps with a push, and
`wake_queued` is true only when this call queued one. It is false with push
off, with no phone registered, within a minute after an earlier wake of the
account, while a wake for the account is in flight on this server, and when
queueing the wake failed or timed out; the
change then reaches the app the next time it syncs. The hidden-profile clear and the dismissal restore no value,
so they stay unguarded `DELETE`s. Dismissing a
settled record changes nothing else and tells no app.

The clears and the dismissal follow the Owner rules above and are audited (see
[admin-api.md](admin-api.md#account-and-permission-audit-details)) as
`profile.override_cleared`, `profile.hidden_cleared` and `profile.edit_dismissed`.
A record that does not exist answers 404, including an override the person has
since replaced. Where profiles are not kept in PostgreSQL, the list is empty and
the other three answer 501 `capability_unsupported`. The account capability
`profile_set_edits` says whether the routes are served.

### Profile page layouts

An administrator can read and correct one profile's home or library page layout
without impersonating the account. The routes take the same `scope` and
`library_id` query and the same shapes as the profile's own `/api/v2/profile/sections`
routes, so a client reuses its types and editor:

| Route below `/api/v2/admin/users/{id}/profiles/{profile_id}` | Response |
| --- | --- |
| `GET /sections` | The profile's saved overrides (`listAdminUserProfileSectionOverrides`), as `listProfileSectionOverrides` |
| `GET /sections/settings` | The page as the profile's layout orders it (`getAdminUserProfileSectionSettings`), as `getProfileSectionSettings` |
| `PUT /sections` | Replaces the override set (`replaceAdminUserProfileSectionOverrides`); with `listed_ids` present it replaces only the listed and named rows and keeps every other saved override, and refuses with 422 a page that would exceed 500 entries after the merge, a write that reuses the `id` of a row the save keeps, a listed id that names both a section on the page and a profile-built row, and a profile-built row with no `id`; 204 |
| `DELETE /sections` | Deletes the override set, so the profile follows the admin layout again (`resetAdminUserProfileSectionOverrides`); 204 |

A profile that is not one of the account's answers 404, as does an unknown account
or, for a library page, a library that does not exist or is disabled. The
administrator's own library access does not limit which library pages they can address.
Each write acts on that one profile; other profiles on the account and on the
server keep their layouts. `PUT` runs the profile route's validation and recipe
gate with the account's own role, not the administrator's: the profile can send
any saved row again on a later save, so a section it could not save itself would
make that save fail. The settings read applies no library-access
filter: it lists every section the layout orders, including ones the account cannot
currently see, so the editor can list them and a save keeps their positions.

A write or reset for a profile other than the caller's acting profile logs the
same structured audit record as an administrator's setting write (`settings changed
for another profile`, identity only), with `setting_key` `profile_sections`, `scope`
set to the page scope, and `library_id` for a library page. Account capabilities advertise `profile_sections`.

`PUT` and `DELETE` follow the Owner rules: only the server Owner may change the
layout of a profile on the Owner's account or another admin account (403
`permission_denied`).

A row's config can name collections: `library_collection_id` or
`user_collection_id` at the top of the config (a collection row), or in each entry
of `collections` (a row of collections). Only what the row reads counts: a
collection row reads the ids at the top of its config, a row of collections its
`collections` list, and other rows neither. When both ids are set, a collection
row reads `user_collection_id` and an entry of a row of collections
`library_collection_id`. A collection row reads
`library_collection_id` as sent, untrimmed. `PUT` requires each reference a row did
not already hold to name a collection the profile can see and the row would show
(`profile_section_validation`):

- a personal collection that is the profile's own or shared on its login, except
  in a row of collections that overrides an admin section, which shows server
  collections only;
- a server collection held by an enabled library the profile may access (a library
  it only hides counts); on a library page, held by that page's library. A
  collection row may also name one held by no library when the profile's library
  access is unrestricted;
- in a row of collections, additionally a server collection the collection lists
  show (not a hidden one), never one held by no library.

A reference that fails is refused with 422 `validation_failed`, code `invalid`, at
the reference (for example `body.overrides[0].user_config.user_collection_id`); a
reference whose value is not a string is refused there with code `invalid_type`,
on any row.
A profile-built collection row or row of collections reads its ids as strings in
its own config check first, so there a value that is not a string is refused with
code `invalid` at `body.overrides`. Nothing is saved. A reference is accepted again on the row that already held it
(the override of the same admin section, or the profile-built row with the same
id), so a client can resend a saved layout whose collection was since deleted;
another row may not newly name that collection. An override of an admin section may
also resend what that admin section's own config names, when the admin section is
on the page being saved.

The profile's own `PUT /api/v2/profile/sections` does not check references: the web
layout import sends server collection references it has no list to check, and a row
never shows a collection the profile cannot see.

Each row of `GET /sections/settings` carries `visible_to_profile`
(`profile_section_visibility`): whether the
profile actually sees it, by the rule its own `getProfileSectionSettings` filters
with. The read still lists every row so an editor can send a complete `listed_ids`.

| Route below `/api/v2/admin/users/{id}/profiles/{profile_id}` | Response |
| --- | --- |
| `POST /sections/preview` | A section definition previewed as the profile would see the row (`previewAdminUserProfileSection`, `profile_section_preview`), with the body and answer of `previewAdminSection` |
| `GET /sections/baseline` | The profile's pre-override baseline (`getAdminUserProfileSectionBaseline`, `profile_section_baseline`), as `getProfileSectionBaseline`; 503 when layout baseline signing is not configured |

The preview uses the profile's library access, hidden libraries, rating limits and
metadata language, and its own watch state, progress and Next Up; the cards come
back in the profile's language, never the administrator's. On Home, a profile that
hides watched titles (`home.hide_watched_items`) gets them left out of the
preview, as its own Home leaves them out. A `library_id` the
profile cannot open, or a disabled library, answers 404 `not_found`, as the
baseline does, and `library_ids` keeps only the libraries the profile may open. It checks the
definition as a new row the profile builds, with the account's own role, the way
`PUT` does: 403 `permission_denied` for a recipe only admins may add (Editor's
picks) on an account that is not an admin, and 422 `validation_failed` for a type no
row may be added of (`next_up`). Collection references follow the rules above, with
`library_id` as the page and the row as one the profile builds: a reference that
fails answers 422 `validation_failed` at `body.config.<path>`, code `invalid`, or
`invalid_type` for one that is not a string (code `invalid` at `body` where the
recipe's own config check refuses it first). It
saves nothing, including the watchlist promotion the profile's own watchlist row
runs, and is safe to retry. The baseline's tokens are bound to the profile,
so they compare with a layout export the profile made itself.

### Managing one profile on another account

The routes in this section let an administrator, or an outside tool holding an
unscoped admin API key, manage one household profile of another account without
impersonating it. They answer what the profile's own routes answer, using that
profile's access, limits and per-profile state, never the administrator's. The
request's identity is not swapped: audit records and rate limits name the
administrator. The routes take the same bodies and return the same shapes as the
profile's own routes, so a client reuses its types.

Common rules:

- An unknown account, or a profile that is not one of the account's, answers 404;
  a malformed account id answers 422.
- Reads are open to every acting administrator. Writes follow the Owner rules: only
  the server Owner may change the Owner's account or another admin account (403
  `permission_denied`). `GET .../collections/import/mdblist/mine` applies the Owner
  rules too, because it reads with the profile's stored MDBList connection.
- Writes are audited like other admin mutations and keep the demo write guard.
- Cursors, and the ETags of routes that return one, are bound to the account, the
  profile and the profile's access policy, under the administrator routes. A cursor
  or validator from the profile's own routes, from another profile, or minted before
  the profile's access changed is refused (400 `invalid_cursor`, or 412).
- A scoped `admin:users` key does not reach these routes; they need an unscoped
  admin key or an admin session, as profile management does.
- Each family has a flag on `GET /api/v2/admin/users/capabilities`, true only when
  its services are configured.

Unless a route says otherwise, catalog, collection and allowance routes use the
profile's content access: libraries the profile only hides from its own browsing
still count, because hiding a library is a browsing preference, not an access
limit. Home and section routes use its browsing view.

#### Personal collections (`profile_collections`)

| Route below `/api/v2/admin/users/{id}/profiles/{profile_id}/collections` | As |
| --- | --- |
| `GET /`, `POST /` | `listCollections` (with `contains_item`), `createCollection`; `Location` names the admin route |
| `GET /order`, `PUT /order` | `getCollectionOrder`, `reorderCollections` |
| `GET /{collection_id}`, `PATCH`, `DELETE` | `getCollection`, `updateCollection`, `deleteCollection` |
| `GET /{collection_id}/items` | `getCollectionItems` |
| `PUT`, `DELETE /{collection_id}/items/{item_id}` | `addCollectionItem`, `removeCollectionItem` |
| `PUT /{collection_id}/items/batch` | Adds up to 500 titles in one write (`addAdminUserProfileCollectionItems`) |
| `GET`, `PUT /{collection_id}/items/order` | `getCollectionItemsOrder`, `reorderCollectionItems` |
| `PUT /{collection_id}/poster`, `DELETE /{collection_id}/image` | `uploadCollectionPoster`, `deleteCollectionImage` |
| `POST /{collection_id}/sync` | `syncCollection` |
| `POST /import/mdblist`, `/import/tmdb`, `/import/tmdb-list` | the three import operations |
| `GET /import/mdblist/mine`, `/import/mdblist/search`, `/import/mdblist/top` | `listMyMDBListLists`, `searchMDBListLists`, `listTopMDBListLists` |
| `POST /preview` | `previewCollection` |
| `PUT`, `DELETE /sort-preference` | the sort-preference operations |
| `GET /sort-preferences` | The profile's saved sorts (`listAdminUserProfileCollectionSortPreferences`) |
| `GET /server` | `listServerCollections`, filtered to the libraries the profile can open |

Item counts, collages, preview results and the titles a collection can take follow
what the profile can access. Only the profile's own collections change; another
profile's shared collection answers 403, as it does for the profile itself.
Personal collection groups are not offered.

The batch add takes `{"item_ids": [...]}` (1 to 500 content ids, no repeats) and
adds them to the profile's manual collection after its last title, in the order
sent, in one write. The answer lists each id once: in `added`, in
`already_present` (left where it was), or in `skipped` with reason `not_found`
(missing, or outside the profile's access; the two are not told apart). A
repeated id is 422 at `body.item_ids[i]`; a smart or synced collection is 409, a
collection another profile shared is 403, and one the profile cannot see is 404.
Repeating the request changes nothing. Like the single add, it takes no `If-Match`
and returns no validator.

The sort-preference list answers the sorts the profile saved, in the shape
`PUT /sort-preference` takes, so a tool can copy them to another profile. Only
preferences the profile could save again are listed: its watchlist and favorites,
and collections it can still open.

The three imports also take `include_in_server_collections`, set on the collection
as it is created: false when omitted, and `null` is 422 as on `PATCH`.

`GET /server` lists at most 20 collections per library and leaves out hidden ones.
To pick from all of them, `GET /api/v2/admin/users/{id}/profiles/{profile_id}/libraries/{library_id}/collections`
(`listAdminUserProfileLibraryCollections`, same flag) pages every server collection
of one library as the profile may see it, with `getLibraryCollections`' rows,
`limit` and `cursor`. It uses the profile's content access, and rating limits apply:
a collection whose titles the profile can open none of is left out, and
`item_count` is the profile's. `include_hidden=true` also lists collections hidden
from the collection lists (`visibility: "hidden"`). A library the profile may not
access is 404. Cursors are bound to the account, profile, library, `include_hidden`
and access policy.

#### Catalog and libraries (`profile_catalog`, `profile_libraries`)

| Route below `/api/v2/admin/users/{id}/profiles/{profile_id}` | As |
| --- | --- |
| `GET /catalog` | `listCatalogItems`, including `q`, `type`, `library_id`, `sort` and the cursor |
| `POST /catalog/query` | `queryCatalogItems`; a read, safe to retry |
| `GET /catalog/filters` | `getCatalogFilters` |
| `GET /catalog/items/{item_id}` | `getCatalogItem` |
| `GET /libraries` | The libraries the profile browses (`listAdminUserProfileLibraries`) |

The catalog routes answer with the profile's libraries, rating limits, playback
ceiling and metadata language, and its own watch state, favorites, watchlist and
rating. `source=section` is refused with 422, because section rows come from the
caller's own page. Reading another profile's catalog changes nothing for the profile: the
profile's own item reads and `source=watchlist` reads first move watchlisted titles
the library has since gained onto its library watchlist, and the admin reads skip
that step. `in_watchlist` and `source=watchlist` report the watchlist as stored, so
a title the profile watchlisted before the library had it shows as not on the
watchlist until the profile itself opens it or its watchlist. A search keeps its
ranking session with the administrator's searches, so it never evicts the sessions
the account's own profiles are paging. Catalog pages answer 503
`dependency_unavailable` when the server has no pagination signing secret, and
`profile_catalog` is then false even though the filters and item reads still work. The
item read follows the profile's non-device playback preferences and
shows file paths only when the account holds metadata curation; an administrator
account's role does not count.

The library list is resolved by the server from the account's access group and
overrides, the profile's library limit and the libraries it hides
(`ui.disabled_library_ids`), so a client never intersects them itself. Hidden
libraries are left out, for unrestricted profiles too; `include_hidden=true` lists
them with `hidden_by_profile: true`. When the profile's settings cannot be read,
the list answers 503 `dependency_unavailable` rather than show its hidden libraries
as browsed.

#### Settings (`settings_effective`, `settings_batch`, `settings_filters`, `navigation_shortcuts`, `plugin_settings`)

| Route below `/api/v2/admin/users/{id}` | Response |
| --- | --- |
| `GET /settings/values?scope=&profile_id=&keys=` | The stored values, narrowed by the optional filters; a cursor is valid only with the filter it was issued under |
| `GET`, `POST /settings/values/effective` | `listEffectiveSettings`, `resolveEffectiveSettings` for the account or one profile |
| `PUT /settings/values/batch` | Stores and clears up to 200 values in one all-or-nothing request (`updateAdminUserSettingValues`) |
| `PUT /profiles/{profile_id}/settings/values/nav.shortcuts/item` | `updateNavigationShortcut` for the profile |
| `GET /settings/plugins` | `listPluginSettings`; the same for every account |
| `GET`, `PUT /settings/plugins/{installation_id}` | `getPluginSettings`, `updatePluginSettings` for the account |

The effective reads resolve every scope from the default to the series, with server
policy constraints (`constrained`, `constrained_by`, `permitted_values`), under the
profile's own access policy. `profile_id`, `device_id` and `client_family`, and on
`GET` also `keys`, `library_ids` and `series_ids`, are query parameters. Without
`profile_id` only the account scope and the defaults take part, under the account's
own policy (its access group and overrides). Without `device_id` the per-device
layer takes no part; the profile's own route refuses that case.

A setting value's identity is its key, its scope, and exactly the members that
scope uses: `profile_id` for every scope but `account`, plus `client_family`
(`profile_client`), `device_id` (`profile_device`), `library_id`
(`profile_library`) or `series_id` (`profile_series`). `PUT` and
`DELETE /settings/values/{key}` take them as query parameters, batch entries as
members. A member the scope does not use is refused rather than ignored, and so is
one the scope needs but the request lacks: 422 `validation_failed` with one error
per member, at `query.<member>` or `body.entries[i].<member>`. An unknown key is
422 at `path.key`. A profile that is not on the account is 404 on the single routes.

Each batch entry names a key, a scope and the identity members that scope needs,
plus either `value` or `"delete": true`. Every entry is validated before anything is
written, then all are written in one transaction. A refused entry answers 422 at
`body.entries[i]`, whatever the single write would answer, and nothing is written.
Clearing a value that is not stored changes nothing, so repeating a batch is safe.
Two entries may not change the same stored value, including the two halves of a
mirrored pair. A store that cannot write atomically answers 501.

An administrator never sees a plugin's secret values: settings whose schema says
`writeOnly` or `format: password`, and stored values the current schema no longer
declares, are left out of `values`. `configured_secrets` lists, sorted, the secret
settings that hold a non-empty value, so a tool can show "set" or "not set". A
plugin `PUT` that leaves a secret out of `values` keeps whatever value is stored
when the write runs; the kept value is never read and written back, so a secret the
account rotates meanwhile keeps its new value. A stored value the current schema no
longer declares is kept the same way, since the administrator never saw it. Sending
the key replaces it. Naming an optional secret in `clear_secrets` removes its value;
naming a required secret, a
non-secret setting, or a key also in `values` is 422 at `body.clear_secrets[i]`. A
required setting left without a value is 422 at `body.values.<key>`. A failure to
store is 500, not a validation error. A plugin `PUT` is 409 `conflict` and writes
nothing when a plugin upgrade changed which settings are declared, required or secret
between the server's first read of the schema and its check just before storing;
reload the settings and build the write again from the reloaded values: a full
replace that resent the original body would clear a stored value the upgrade now
declares and the reload shows. Other schema changes, such as a new default, and an
upgrade that lands after that check are not detected.

#### Profile avatars, allowances and home cards (`profile_avatar_writes`, `title_allowances`, `server_collection_allowances`, `home_dismissals`)

| Route below `/api/v2/admin/users/{id}` | As |
| --- | --- |
| `PUT`, `DELETE /profiles/{profile_id}/avatar` | `uploadProfileAvatar`, `deleteProfileAvatar`; both answer 503 `dependency_unavailable` with `Retry-After: 30` while another write on the account's avatars holds its avatar lock, and an upload that waited behind the account's deletion answers 404 |
| `GET /profiles/{profile_id}/allowed-titles`, `PUT`/`DELETE .../allowed-titles/{item_id}` | `listAllowedTitles`, `allowTitle`, `disallowTitle` |
| `POST /profiles/{profile_id}/allowed-titles/copy-collection` | `allowCollectionTitles` |
| `GET /profiles/{profile_id}/allowed-collections`, `PUT`/`DELETE .../allowed-collections/{collection_id}` | `listAllowedCollections`, `allowCollection`, `disallowCollection` |
| `GET /profiles/{profile_id}/allowed-server-collections`, `PUT`/`DELETE .../allowed-server-collections/{collection_id}` | `listAllowedServerCollections`, `allowServerCollection`, `disallowServerCollection` |
| `GET /catalog/items/{item_id}/title-allowances` | `listTitleAllowanceProfiles`, listing every profile, the primary included |
| `PUT`, `DELETE /profiles/{profile_id}/home/dismissals/{surface}/{item_id}` | `dismissHomeItem`, `undismissHomeItem` |
| `GET /profiles/{profile_id}/home/dismissals` | What currently hides the profile's home cards (`listAdminUserProfileHomeDismissals`) |

The household-manager check and its PIN do not apply. Whether a title can be allowed
depends on the account: a title outside the account's libraries is 404, and one the
account reaches but the profile does not is 422 `no_library_access`. A live personal collection allowance needs a manual collection the account's
primary profile created. A live server collection allowance needs a visible
server collection the account can access (manual, synced, or smart); the
administrator's own library access does not count. Allowances need the
PostgreSQL user store: on a server without it, `title_allowances` and
`server_collection_allowances` are false and the allowance routes answer 503. A
dismissed show the profile cannot see is 404, judged by its browsing view.

The dismissal list is complete and not paged, newest first. It holds Continue
Watching cards not played since they were dismissed, Next Up card dismissals
(each hides its card only while that episode is still the show's next one), and
shows the profile dropped (`dropped_series: true`), which leave both rows until the profile
watches an episode again; ended dismissals are left out. Each row carries
`surface`, `item_id`, `series_id`, `dismissed_at`, `dropped_series` and, for
Continue Watching, `progress_updated_at`. Restore a row with
`DELETE .../home/dismissals/{surface}/{item_id}` using its `surface` and `item_id`;
for a dropped show either surface works.

### Account downloads

The downloads list and summary cover managed device rows only; ephemeral web
downloads have no device and are excluded. The list returns every status, newest
first, filtered by `profile_id` and `device_id` when given. Each row names the
catalog title and type of its `content_id` (the movie, or the series of an episode)
and carries `episode` with season, number and title when `episode_id` resolves to a
catalog episode, otherwise null. The summary counts non-revoked rows in `total`,
`completed`, `in_progress` (preparing, ready or downloading), `failed`, and `devices`,
sums their `file_size` in `total_bytes`, counts `revoked` rows separately, and counts
active series monitors. The monitor list reports each monitor's options with
`on_device` and `in_progress` counts for its own device and profile and
`removed_episodes`, the episodes the user deleted from the monitored series.

The server only records what the apps report. An app that never reports a status
leaves its rows at `ready`, and fetching a file does not change that status. Rows
for a device that was wiped or lost the app stay until the device is removed. These
reads never change a download or monitor; there is no administrator mutation.

Administrator settings use explicit target identity query parameters: `scope`,
`profile_id`, `client_family`, `device_id`, `library_id`, and `series_id` as required
by the setting scope. They never substitute the acting administrator's profile.
Both PostgreSQL and SQLite paginate by the full setting identity. Writes reuse
existing validation, normalization, mirror updates, and last-write semantics;
see [settings API](settings-api.md). Reset `nav.shortcuts` with PUT of its empty
document; DELETE is rejected. The web bulk-reset flow reports partial completion.
