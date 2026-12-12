# Authentication API

> **API lifecycle:** this documents the stable `/api/v2` native contract, which locks with Silo
> 1.0. See [the native API contract](architecture/api-contract.md).

Commands assume the repository root is the cwd. Unprefixed paths are relative to the
server's `/api/v2` base URL.

The public auth operations that decode a JSON body before any credential is checked
(`login`, `setupServer`, `signup`, `refreshSession`, `startDeviceLogin`, `pollDeviceLogin`,
`completeOAuthLogin` and `acceptInvitation`) follow the shared body rules: a body over the
1 MiB structured-body cap answers `413 payload_too_large`, and a non-blank body that is not
`application/json` (optionally with `charset=utf-8`), including one with no `Content-Type`,
answers `415 unsupported_media_type` before the operation runs.

For `setupServer` the media-type rule is what stops a cross-site browser form or `no-cors`
fetch from claiming the first administrator. A cross-origin JSON fetch requires a preflight,
which the API does not grant for `setupServer` (`Operation.SameOrigin`; see "Browser origins"
in [api-contract](architecture/api-contract.md#browser-origins)), and a request whose
`Sec-Fetch-Site` names another site is refused with `403 permission_denied`. Same-origin browser
and native JSON setup keep the database-wide one-winner transaction. This does not add a setup secret or limit which
networks may complete setup.

## Login sessions

Login sessions belong to accounts and are separate from household profiles, registered
devices and playback sessions. All paths below use `/api/v2`.

| Operation | Authorization and behavior |
| --- | --- |
| `GET /auth/sessions/capabilities` (`getLoginSessionCapabilities`) | Authenticated account. Reports `available`, `last_seen`, `admin_management` and `revoke_other_sessions`, with the standard capability state, permission answer and revision. `revoke_other_sessions` is false in [demo mode](#demo-mode) for a caller that is not an administrator, and for a session opened by device sign-in, which may end only itself. |
| `GET /auth/sessions` (`listSessions`) | Lists the caller's live, unrevoked login sessions, newest first, with cursor pagination. A caller that gets the reduced page, a session limited to itself or a [demo](#demo-mode) visitor, is listed by id instead (see [sessions opened by device sign-in](#sessions-opened-by-device-sign-in)). Account-level access does not require profile selection. |
| `DELETE /auth/sessions/{id}` (`deleteSession`) | Revokes a session owned by the caller. Unknown or another account's session returns 404. Ending another session of the same account is 403 `permission_denied` for a session opened by device sign-in, which may end only itself, and in [demo mode](#demo-mode) for a caller that is not an administrator. |
| `GET /admin/users/{user_id}/login-sessions` (`listAdminUserLoginSessions`) | Acting admin. Lists a selected account's live login sessions. The cursor is bound to the operation, administrator and target account. |
| `DELETE /admin/users/{user_id}/login-sessions/{session_id}` (`deleteAdminUserLoginSession`) | Acting admin. Revokes one session of the selected account; 204 on success, 404 for an unknown or mismatched session. |
| `DELETE /admin/users/{user_id}/login-sessions` (`deleteAdminUserLoginSessions`) | Acting admin. Revokes all live sessions of the selected account and returns `{ "revoked": N }`. Repeating an account-wide request returns zero when no live sessions remain. |

Session rows expose `id`, `device_name` (the client-reported identifier or User-Agent),
`ip_address` at sign-in, `created_at`, `expires_at`, `last_seen_at`, and `current`.
`last_seen_at` is an actual authenticated native API request timestamp, recorded at
most once a minute per session across API nodes. It is null until activity has been
recorded, including for sessions created before the migration. Creation and expiry
are never substituted for activity. Tracking does not extend or reactivate sessions.

Both list responses include `current_session`: the caller's live login session even
when it falls outside the requested page, or null for API-key callers and an admin
inspecting another account. Account-wide admin revocation also ends existing sessions
opened through "View as user" by that account and withdraws its approved, uncollected
device sign-ins, including temporary remote-playback approvals that would mint a native
login session. The same transaction revokes the account's Audiobookshelf-compatible
sessions and deletes its stored Jellyfin-compatible sessions, as a password reset does;
when any of it fails, nothing is revoked and the request fails. After commit, every node
drops the Jellyfin-compatible sessions it holds in memory. Each compatibility lookup
also reads its stored row, so a missed eviction event cannot authorize a deleted session.
Extending a session or storing its refreshed tokens only updates an existing row and
ends the session when the row is gone. The response counts revoked
live login sessions, not withdrawn approvals or
compatibility sessions. Single-session revocation leaves other sessions and device approvals unchanged.
Other accounts' own sessions remain usable. API keys are not login sessions and are not
revoked here.
Creating a "View as user" session locks the originating and viewed accounts in the
same order as revocation and rechecks the originating session before insertion. A
request authenticated before revocation cannot create a fresh session after it commits.

Admin mutations recheck the actor's current enabled admin standing and the target's
owner protection in the same transaction as revocation. Only the owner can revoke
another admin's sessions; nobody can revoke the owner's sessions except the owner.
A "View as user" session belongs to the viewed account, so any admin who may manage
that account can revoke it, even when the owner opened it. Revoking it leaves the
viewer's own session intact. Any admin can manage its own sessions. Revocation leaves
passwords, other accounts, profiles and registered device settings unchanged. The next
authenticated native API request rejects the revoked session, including access-token
and refresh requests.
Already issued stream grants are not withdrawn by these operations.

The Web Settings screen and admin user Sign-in tab use these operations. Native
Apple and Android management screens are outside the 1.0 acceptance scope; their
existing native authentication requests use the same session validity checks.
A Jellyfin-compatible sign-in, by password or Quick Connect, opens a login session that
these lists show under the client's name (its User-Agent, or the device name a Quick Connect
request sent). The Jellyfin-compatible session lives
only as long as that login session: revoking it, from the account's own list or by an admin,
or its expiry ends that one Jellyfin client on every node at its next request, including
streams and the socket, and leaves the account's other Jellyfin clients signed in.
Account-wide revocation ends them all.

## Account passwords

A password belongs to a login account, not to an individual household profile. Every profile on an
account therefore shares the same password. Self-service password changes are restricted to the
active primary profile. An admin account may also change its password before selecting a profile,
but selecting a secondary profile removes that authority. API keys and impersonation sessions can
never change an account password.

Local passwords are bcrypt hashes. Setup, invited signup, password changes, password resets and
passwords an administrator sets share one password policy, which an administrator sets under
Settings → Sign-in:

| Setting | Default | Rule |
| --- | --- | --- |
| `auth.password_min_length` | `8` | Fewest Unicode characters, from 8 to 72. |
| `auth.password_require_uppercase` | `false` | At least one capital letter (Unicode category `Lu`). |
| `auth.password_require_special` | `false` | At least one punctuation mark or symbol (Unicode categories `P` and `S`); letters, digits and spaces do not count. |

Every new password is also at most 72 UTF-8 bytes, the bcrypt input limit. The policy is read on
every check, so a change applies at once on every node. It applies only when a password is chosen;
passwords already stored keep working. The recovery command
`silo auth local-login enable -user <name> -temporary-password` sets a temporary password without
it, and the account then chooses a new one under the policy. While that account's password
sign-in is off, `-temporary-password` is required: its stored password may be one nobody knows. A backup
restore never weakens the live policy.

A refused password returns `422 validation_failed` with one field error at the password member
(`body.password`, or `body.new_password` for a password change). Its `code` names a rule the
password breaks, and its `detail` is the English sentence for it, such as "Use at least 12
characters." When a password breaks several rules, the code names one of them, so a client should
not rely on which. A translated client shows `error.field.<code>` instead. That text is generic, so
`password_too_short` doesn't name the minimum; a client that wants to show it reads
[`getPasswordPolicy`](#get-authpassword-policy-getpasswordpolicy) again. Every operation that sets a password
except `changePassword` limits it to 8 to 72 characters in its schema, so a password outside that
range gets `out_of_range` there before the policy runs. `changePassword` accepts 1 to 1024
characters, so the policy codes cover every length in that range.

| Code | Rule broken |
| --- | --- |
| `password_too_short` | Fewer characters than `auth.password_min_length`. |
| `password_too_long` | More than 72 UTF-8 bytes. |
| `password_needs_uppercase` | No capital letter while `auth.password_require_uppercase` is on. |
| `password_needs_special` | No punctuation mark or symbol while `auth.password_require_special` is on. |

To change a password, the caller must prove knowledge of the current
password. By default, changing the password does not revoke existing login sessions; users can
review and revoke those separately through the account sessions API. The change can also
sign the account out everywhere else in the same step; see
[`POST /account/password`](#post-accountpassword-changepassword).

Accounts whose local password login is disabled keep their credential at the external provider and
cannot use this flow. An administrator can also make a password temporary or issue a reset link;
see [temporary passwords](#temporary-passwords) and [password reset links](#password-reset-links).

### `GET /auth/password-policy` (`getPasswordPolicy`)

Public, so the setup, signup and password-reset forms can check a password before sending it. The
server checks it again on every write.

```json
{
  "minimum_length": 8,
  "maximum_bytes": 72,
  "require_uppercase": false,
  "require_special": false
}
```

### `GET /account/password/capability` (`getAccountPasswordCapability`)

Requires an authenticated login session. `X-Profile-Id` is optional; a profile it
names gets its normal viewer and PIN verification, even when the account is an
administrator. Clients read this document rather than infer support from a server
version. It supports ETag revalidation and uses `Cache-Control: private, no-cache`.

```json
{
  "revision": "opaque-capability-revision",
  "state": "available",
  "allowed": true,
  "requires_current_password": true,
  "minimum_password_length": 8,
  "maximum_password_bytes": 72,
  "sign_out_other_sessions": true
}
```

`allowed` is true only when the caller may change the password: an access-token
session, not an API key or "View as user", acting as the account's primary profile,
or as an administrator with no profile selected. A session holding a temporary
password is exempt from the profile rule, since it cannot select a profile.
[Demo mode](#demo-mode) comes first: there `allowed` is false for every caller that is not an
administrator, a temporary-password session included. The policy fields describe the server contract even when
`allowed` is false. A server without a password service reports `state`
`not_configured`, with `allowed` and `sign_out_other_sessions` false.
`sign_out_other_sessions` says whether the change accepts that member; a server that
omits it rejects the member as unknown with `422`, so clients send it only when the
capability says so.

### `POST /account/password` (`changePassword`)

```json
{
  "current_password": "existing password",
  "new_password": "replacement password",
  "sign_out_other_sessions": false
}
```

Success returns `204 No Content`. A capability read does not authorize the write: the
server checks the current account and profile again. This credential operation does
not require `If-Match`. Repeating a request whose response was lost is safe; the
current password it names is then the new one, so the retry returns `422` at
`body.current_password` and changes nothing.

The optional `sign_out_other_sessions` boolean (default `false`) also signs the
account out everywhere except the calling session, in the transaction that replaces
the password: its other login sessions, "View as user" sessions it opened or that
view it, its Audiobookshelf-compatible sessions, its stored Jellyfin-compatible
sessions, and the device sign-ins it approved that the device has not collected yet.
This is what a password reset revokes, minus the caller's session. API keys survive.
After commit, every node drops the Jellyfin-compatible sessions it holds in memory,
as for account-wide admin revocation. `null` is not a value for it.

The operation spends the dedicated `password_change` rate-limit budget
(`ratelimit.auth.password_change.*`, 10 requests a minute with a burst of 5 per
client IP by default) rather than the generic authenticated limiter, so a caller
holding a session but not the password cannot brute-force it.

| Status | Problem type | Meaning |
| --- | --- | --- |
| `401` | `authentication_required` | No valid login session. |
| `403` | `permission_denied` | The active profile is not the primary profile, an administrator selected a secondary profile, or the caller is an API key or "View as user" session. |
| `409` | `conflict` | The account does not use local password login. |
| `422` | `validation_failed` | A member is missing, empty, `null` or unknown; the current password did not match (`body.current_password`); or the new password breaks the [password policy](#account-passwords) or is the same as a temporary password (`body.new_password`). |
| `429` | `rate_limited` | The `password_change` budget is spent; `Retry-After` says when to try again. |
| `503` | `dependency_unavailable` | The server has no password service, or password hashing is saturated; `Retry-After` says when to try again. |

The Jellyfin-compatibility listener does not expose password mutation. Jellyfin-compatible clients
continue to authenticate with the account's current local password, while password management stays
on Silo's native API.

### Temporary passwords

An administrator can make a password temporary when setting it (see
[administrator accounts](admin-users-api.md#passwords)). The account's `Account`
document then reports `password_change_required: true`: in the login, setup,
signup, device-pairing and invitation token pairs, and in `GET /account/me`.

Until the account chooses a new password, every session it opens may call only:

- `GET /account/me`
- `GET /account/password/capability`
- `POST /account/password`
- `POST /auth/logout`

Anything else returns `403 password_change_required`. Refreshing is public and stays available. Such a
session may change the password without selecting a profile. The current
(temporary) password is still required, and reusing it as the new password returns
`422 validation_failed` at `body.new_password`.

After `POST /account/password` succeeds, refresh the tokens: the access token keeps
the restriction until it is replaced, and the refreshed pair no longer carries it.
The change revokes every other session of the account, since each was opened with
the temporary password.
In [demo mode](#demo-mode) an account that is not an administrator cannot change its
password, a temporary one included, so such an account can only read `GET /account/me` and
`GET /account/password/capability` (which answers `allowed: false`), refresh its tokens, and
sign out until an administrator sets it a regular password or turns demo mode off. Don't give
a demo's shared account a temporary password.
An administrator impersonating the account is not restricted. Jellyfin and
Audiobookshelf compatible sign-ins refuse an account holding a temporary password,
because those clients cannot run the change; the account signs in to Silo first.

### Password reset links

An administrator can issue a single-use link that lets the account holder choose a
new password (see [administrator accounts](admin-users-api.md#passwords)). The link
is `/reset-password#{token}`: the token is the URL fragment, which a browser never
sends to the server or in a `Referer` header, so reverse proxies in front of Silo do
not log it. The web client takes the token out of the address before it renders and
uses two public operations, which carry it in the request body:

- `POST /password-resets/lookup` (`lookupPasswordResetLink`) with `{ "token": "..." }`
  returns `username`, `server_name`, and `expires_at`.
- `POST /password-resets/complete` (`completePasswordResetLink`) with
  `{ "token": "...", "password": "..." }` sets the new password and returns 200.

The earlier path forms, `GET /password-resets/{token}` (`lookupPasswordReset`) and
`POST /password-resets/{token}/complete` (`completePasswordReset`), still answer the
same way but are deprecated, because a token in the path reaches proxy access logs.
They send the `Deprecation` and `Link` headers; no `Sunset` is declared. A link issued in the old `/reset-password/{token}` form still opens.

Every unusable link returns the same `404 not_found`, whether it is unknown, expired,
used, replaced, or outdated by a password or recovery email change, or its account
is disabled. Changing only the email's letter case preserves the link.
Invalid passwords return `422 validation_failed` at `body.password`, with a
[code that names the rule](#account-passwords), and leave the link
unspent. While password resets are not configured, every link operation returns `409`. Both operations spend the `password_reset` rate-limit budget, 20 requests per
minute per client IP by default.

Completing the reset spends the link, sets the password, clears a pending temporary
password, and revokes every login session of the account, including administrator
sessions impersonating it, in one transaction. The response then signs the caller
in, using the same shape as invitation acceptance: `status: "completed"`, `username`, and
`login_status`. With `signed_in`, `tokens` carries the new token pair. With
`sign_in_required`, the password is set but no session was opened; sign in normally.
Never replay a completion, since the link is already spent.

Links are stored only as SHA-256 digests, and the request log redacts the `{token}`
path segment.

### Self-service password reset

When an administrator turns on `password_reset.self_service_enabled` (off by
default), an account holder can request a reset link from the sign-in page. Clients
read `GET /capabilities/password-reset`, a public server-wide capability document,
and offer the request only when `state` is `available`. The state is `disabled`
while the setting is off, and `not_configured` while the server lacks a configured
mail server or `server.public_url`.

`POST /password-resets` with `{ "login": "..." }` names the account by username or
email address, the same way sign-in does. Every accepted request returns `202` with
no body, whether or not an account matched. The server looks the account up and
sends the email in the background, so neither the answer nor its timing reveals
whether the account exists. The request fails only when the capability is off
(`409 capability_disabled`), not configured (`409 capability_not_configured`), or
rate limited (`429`, the `password_reset_request` budget: 5 requests per minute per
client IP by default).

The server emails a link only to an enabled account that signs in with a local
password and has a valid email address. The link opens the same
`/reset-password#{token}` screen as an administrator's link and expires after an
hour. An account gets at most one requested link every five minutes. A requested
link replaces the account's earlier requested link, but never a live link an
administrator issued; while one exists, requests send nothing.

## Email addresses

Every write that stores an account address (`setupServer`, `signup`,
administrator account create and update, and emailed invitations) runs the
same check (`internal/auth.ValidateEmail`): one bare mailbox, no display name
or comments, and a domain containing a dot with text on both sides. A bare
hostname such as `admin@siloserver` is refused with a `422 validation_failed`
problem at `body.email`. The web client applies the same check before sending.

## Listing login sessions

`GET /api/v2/auth/sessions` lists the authenticated account's live login sessions, including
sessions on its other devices. Authentication is required; no active profile is needed.
Expired and revoked sessions are excluded before pagination.

The response uses the collection envelope, `items` and `page`, plus `current_session`. Each
item contains `id`, `device_name`, `ip_address`, `created_at`, `expires_at`, `last_seen_at`,
and `current`, plus `device_id` and `device_platform` when the client reported them.
Timestamps use UTC with millisecond
precision. There is no `revoked_at` member because every returned session is active.

A session records the device that opened it. Every sign-in that opens a login session (password
login, initial setup, signup, invitation acceptance, password-reset completion, OAuth completion,
network sign-in, and device-code collection) reads the request's
`X-Silo-Device-Id`, `X-Silo-Device-Name`, and `X-Silo-Device-Platform` headers, clamped like the
settings device headers: name to 120 characters, platform to 40. Surrounding whitespace
is trimmed from the id. A repeated `X-Silo-Device-Id` header, or an id made of anything
but letters, digits, `.`, `_`, `:` and `-`, is refused with `422 validation_failed`
before the sign-in runs, as on every operation. Each of these operations declares the
three headers, so an id longer than 128 characters is refused with `422
validation_failed` too (an `out_of_range` error at `header.X-Silo-Device-Id`, as on
the settings operations). Name and platform are declared without a limit and clamped,
so a long name never refuses a sign-in. `device_name` is the
reported name, else the `User-Agent`; a device-code sign-in falls back to the name the device
started the request with, then its `User-Agent`, then `This device`. A name or platform that is
not valid UTF-8 is dropped. These values are client-reported: they serve display and audit, and
nothing authorizes on them.

- `limit` defaults to 50 and accepts 1 through 200.
- Results are ordered by `created_at` descending, then `id` descending.
- Pass `page.next_cursor` unchanged as `cursor` to retrieve the next page. The cursor retains
  the full stored timestamp precision and is bound to the account and operation.
- `page.has_more` reports whether another page exists. The last page omits `next_cursor`.
- `offset` and out-of-range limits return `422 validation_failed`; an invalid or mismatched
  cursor returns `400 invalid_cursor`.

`DELETE /api/v2/auth/sessions/{id}` revokes a session owned by the caller's account and returns
`204 No Content`. A missing session or one owned by another account returns `404 not_found`.
In [demo mode](#demo-mode) a caller that is not an administrator may revoke only the session
making the request; another session of the same account is `403 permission_denied`. A missing
session or another account's is still `404 not_found`: ownership is checked first, in the
revocation's transaction.

The login-session step of the `database_maintenance` scheduled task deletes expired
login-session rows daily at 05:00 by default. Revoked sessions remain stored until their
expiry passes. Jellyfin-compatible clients check their login session on
every request too; cleanup removes only sessions that have already expired.

### Sessions opened by device sign-in

A session opened by device sign-in may sit on a device the account holder doesn't control,
such as a shared TV, so it sees and ends only itself. `auth_sessions.via_device_sign_in`
records how each session was opened: `true` when a device sign-in request (a code a
signed-in person approved, Jellyfin Quick Connect, or a remote-playback handoff) opened it,
`false` for any other sign-in, and no value for a session that existed before the column.
`auth.LimitedToItself` decides; the two routes below read it, no other request does.

A session is limited to itself when its flag is `true`, whatever its platform, or when it
has no value and its recorded `device_platform` is a TV's: `tvOS`, `android-tv` or `roku`,
in any case. That covers TVs signed in by code before the column; an older TV session opened
with a password is limited too, which costs nothing because no TV app reads more of the list
than `id` and `current` or ends another session. A session with `false`, a TV that signed in
with a password after the upgrade included, or with no value and any other platform, is
ordinary, as are a session an administrator opened to act as the account and an API-key
caller. During a rolling deploy a server of the previous release inserts sessions with no
value, so they are judged as sessions from before the column. The limit covers only the
account's own session list: a device signed in by code on an administrator's account still
holds that account's administrator powers, including ending any account's sessions, so a code
on a shared device should not be approved from an administrator's account.

For a limited caller, `listSessions` still answers `200` with every live session of the
account, because released Apple apps read the session ids to recognize one server saved under
two addresses. Its own item and `current_session` are complete. Every other item carries only
`id` and `current`: `device_name` and `ip_address` are empty strings, `device_id` and
`device_platform` are absent, `last_seen_at` is null, and `created_at` and `expires_at` repeat
the caller's own values, since they have no null form. The page is ordered by `id` and the
cursor holds only the last id, so neither tells which sessions are newer. A cursor minted for
one kind of caller is `400 invalid_cursor` for the other. `limit` and `page.has_more` behave as
for any caller.
In [demo mode](#demo-mode) a caller that is not an administrator gets this same page, since
the account's other sessions are other visitors'.

`deleteSession` from a limited caller ends its own session as for any caller. Another session
of the account is `403 permission_denied`, with a detail saying a device signed in with a code
can end only its own session. A session of another account, or an unknown id, is `404
not_found` exactly as for an ordinary caller: the account check comes first, so the 403 says
nothing about other accounts' sessions. `POST /auth/logout` is unchanged.

What such a session still learns is how many live sessions the account has and their opaque
ids. A device sign-in session opened before the column from a device that isn't a TV has no
recorded mark and stays ordinary until it ends; an account holder ends shared devices'
sessions from their session list, or an administrator ends all of the account's sessions.

### Access tokens after a role change

An access token carries the account's role, and admin checks trust it. When an
administrator changes the account's role, the login session stays valid, but every
request that presents an access token minted before the change is refused with
`401 token_refresh_required`.

On `token_refresh_required` a client refreshes the session with its refresh token and
retries the request once with the new access token, which carries the new role. It
must not sign out: only a refused refresh ends the session (`401 session_expired`). If
the client caches the account's role, it reads `GET /account/me` again so role-gated
controls appear or disappear. Long-lived Apple notification display tokens are not
refused; their requests run with the account's current role.

### When the server cannot check a session

Requests that pass the shared auth gate, media requests included, look up their login
session (or API key) in the database. When that lookup fails, because the database is
unreachable or the query errors, the server has not judged the credential and does not
answer 401. It answers `503 dependency_unavailable` with `Retry-After`. `POST /auth/refresh` (`refreshSession`) answers the same way when it
cannot read the session or account. Whether the session is still valid is unknown, so a
client keeps its tokens, waits `Retry-After` seconds and retries; it signs out only on a
401. Viewer access answers the same `503`, with `Retry-After: 1`, when the policy that
resolves the viewer's access runs out of its evaluation time (`policy.eval_timeout_ms`):
the request is refused, but no decision was made, so the client retries. Any other failure
to resolve viewer access is still `500`. The proxy's header-authenticated `/stream/v3` routes answer `503 service_unavailable`
too. The Jellyfin surface keeps its session and answers `503` when its session check or
its stream and HLS authorization cannot read the session from the database, when a due
token refresh cannot reach the database, and when that refresh meets an unreachable
sign-in provider under the `fail_closed` outage policy. Its `/socket` answers a new
connection `503` the same way, and keeps an open socket open when a periodic re-check
cannot run.

Routes that check credentials outside the shared auth gate, refresh, the proxy media grant
and the Jellyfin session, stream and socket checks may still treat a failed lookup as no session and
answer 401 or refuse the request. Examples are plugin content routes, theme-song grants,
Jellyfin admin API keys, Jellyfin image routes (which fall back to anonymous access), and
the socket-ticket check used by the events, playback-control,
watch-together and admin-logs sockets (a watch-together re-check that fails closes the
room). None of them is a token refresh, so a client that signs out only on a refresh 401
stays signed in and retries.

## Sign-in rate limits

Operations that name a rate-limit budget (`login`, `setup`, `signup`, `invitation`,
`password_reset`, the `device_*` budgets and the others above) spend one counter per
budget wherever they run: the native API, and for `login` and the device budgets the
Jellyfin-compatible listener too. A budget counts per client address. That is the address
taken from `X-Forwarded-For` or `X-Real-IP` when the connection comes from a trusted proxy
(`clientip.trusted_proxies`; by default the RFC 1918 IPv4 ranges, `127.0.0.0/8` and
`::1`), otherwise the
connection's own address. A public IPv6 address counts by its /64, because one home line or
server usually holds a whole /64; this applies to every per-address budget, including the
per-address request budget of authenticated routes. Every other address counts on its own:
IPv4, unique local and link-local IPv6 (which only come from the local network, like
private IPv4 addresses), and the NAT64 addresses (`64:ff9b::/96` and the local-use `64:ff9b:1::/48`) that stand
for IPv4 clients.

When the client IP came from those headers, the request also spends a budget keyed on the
connection's own address: ten times the per-client one, shared by every client behind that
proxy. Naming a new client in the headers on each request therefore stops at that budget.
Direct connections and requests through a network access provider, whose plugin writes the
header itself, spend only the per-client budget. An exhausted budget answers 429 with
`Retry-After`.

Jellyfin clients such as Infuse can sign in several times at once every few minutes.
Devices in one household often share an address. When the `login` budget or the proxy's
share runs out, `POST /Users/AuthenticateByName` can still proceed if the server recognizes
the device at that address for the sign-in name. The server uses the `DeviceId` in the
`MediaBrowser` authorization and the `Username` in the request. For a name with a profile
suffix it checks the part before the last `#`, such as `alice` for `alice#Kids`.

A correct password makes the device known for the account's own sign-in names (username
and email) for 30 days. This also covers the directory username used to sign in when
no Silo account answers to that name. The server checks the device as well as the
address because several households can share an address.

The same [address rules](#sign-in-attempts-per-name) apply as for known addresses.
The server keeps the 32 most recent device and address pairs per name,
separately from its 32 known addresses (`ratelimit.SignInTrustMaxAddresses`). Without
Redis, a restart clears both histories. An account that takes over a deleted account's
name within 30 days inherits the devices known for that name. The new account's password
and [attempt budget](#sign-in-attempts-per-name) still apply, including the repeat rules.

The request body must be one JSON object of at most 64 KiB with a single `Username`
field, in any letter case. The exception excludes native sign-in and authenticated
requests such as directory linking. Each check can require a lookup, so checks have
their own limit per address of ten times the `login` budget. Behind a proxy the limit
for the connection's address is ten times that again. The general per-address and
global request budgets still apply.

### When the server is too busy to check a password

Every bcrypt hash and comparison, for account passwords and profile PINs alike, runs
under one limit per server process (`internal/auth/passwordhash`). At most half the
process's processors hash at once (`GOMAXPROCS`, which follows a container CPU limit;
at least one), and up to four requests per slot wait for a turn, for at most two
seconds. A request beyond that is refused before its password or PIN is checked, so on
a server with more than one processor a burst of sign-ins cannot take every core from
playback and the rest of the API.

The refusal is `503` with `Retry-After: 1`: native `dependency_unavailable`, Jellyfin
`ServiceUnavailable`, and a plain `503` on the
Audiobookshelf listener. It never answers as a wrong password, and every sign-in name
gets the same answer whether or not it has an account. Password sign-in, password
changes and resets, setup, signup, invitation acceptance, account creation and edits by
an administrator, credential linking, and setting a profile PIN all answer this way;
clients retry after the delay. A signup or invitation acceptance whose account was
already created when its sign-in was refused answers as before (`500`, or
`sign_in_required` from invitation acceptance), since repeating it cannot succeed. A
first OAuth sign-in that has to create the account fails with `login_failed`, and the
person starts it again.

A refused sign-in still spends an attempt of the name's budget, like any other failed
one ([Sign-in attempts per name](#sign-in-attempts-per-name)).

Profile PIN checks wait in a queue of their own that takes every other turn, so a burst
of sign-ins does not keep a signed-in household from switching profiles; see
[Profile PINs](#profile-pins). A Jellyfin or Audiobookshelf sign-in with `password#PIN`
still checks the password first and can be refused with it.

## Sign-in attempts per name

Every password sign-in also spends a budget kept for the name it signs in with, however
many addresses the attempts come from: native `login`, Jellyfin
`POST /Users/AuthenticateByName`, Audiobookshelf `/login` (beta), and
`linkAccountIdentityWithCredentials`, which spends the budget of the directory username
it checks. Names are trimmed and compared without regard to case, as sign-in looks up
accounts, so ` Alice` and `alice` share one budget. The database folds the case with the
`lower()` that `citext` compares by, so budgets follow its collation: with the C collation
`Älice` and `älice` are two accounts and two budgets, and two accounts never share one. If
that query fails, the attempt still counts, under a name folded by the server, but its
success clears and extends nothing; a username and the same account's
email address are two names. A Jellyfin name with a `#`, such as `alice#Kids`, spends the
budget of the part before the `#`, even when it signs in to an account whose own name
contains the `#`, so the budget does not depend on which accounts exist. Such an account's
native sign-ins spend the budget of its whole name, so it has two budgets. A name with no account has a budget like any other and is refused the same way, so
the budget does not reveal which names exist.

The limit is `ratelimit.SignInNamePolicy`: ten attempts per name. The first attempt
starts a 15-minute window, and the tenth locks the name for 15 minutes from that attempt.
While a name is locked, every attempt from an address the account is not known to sign
in from is refused before any password is checked, the right password included. A
successful sign-in while the name is not locked clears the count, and so does the right
temporary password on a Jellyfin or Audiobookshelf sign-in, which is refused only because
those apps cannot change it. A success clears and extends only a budget whose name belongs
to the account that signed in: one of its own names, or a name no account answers to,
such as its directory username. A directory identity of a separate account with the
same login name, or an `alice#Kids` account signing in through Jellyfin with the `alice`
budget, leaves that budget's counts alone and makes its address known only for its own
names, so it cannot clear guesses at the account the name finds.

An address becomes known for an account's username and email address when a password
sign-in to the account succeeds from it (including signup, invitation acceptance and a
completed password reset) or one of the account's login sessions refreshes from it (a
Jellyfin app's session refreshes its login session as the app keeps using it), and
stays known for 30 days after the last of those (`ratelimit.SignInTrustTTL`). A name
keeps the 32 addresses it used most recently (`ratelimit.SignInTrustMaxAddresses`), so
refreshes that each name a new address cannot grow the store without bound. While the
name is locked, each known address spends a budget of its own instead,
`ratelimit.SignInSourcePolicy` (ten attempts, then 15 minutes locked), which a success
from it clears. Addresses count as the per-address request budgets count them: an IPv4
address on its own and a public IPv6 client by its /64. A request through a network
access provider counts from the overlay peer the provider named, apart from the same
address on another provider installation or outside the overlay. A request with no
address that says where the person is never becomes known and never spends a known
address's budget: one a forwarder sent for a client the server could not identify (its
address is the forwarder's), one from loopback (a proxy, plugin or relay on the server's
host), and an overlay request without a peer. So someone who keeps a name
locked from elsewhere does not lock its people out where they usually sign in, and
guessing stays bounded: ten attempts per window from every unknown address together,
plus ten from each known one. Impersonation and remote-playback handoff sessions do not make an address known. Nor does an account's email when it
is another account's username, which only accounts from before the single login identity
space can have: that name signs in to the account with the username, whose name it stays. Every other failure counts,
including one caused by an unavailable directory or database, or by a server too busy to
check the password ([`503`](#when-the-server-is-too-busy-to-check-a-password)). A count that never reaches
ten expires 15 minutes after its first attempt. A Jellyfin or Audiobookshelf sign-in whose
password ends in a `#PIN` part counts twice, whether or not the name has a local account,
because it may check the password both with and without that part.
Attempts are counted before the password is checked, so concurrent guesses cannot overrun
the limit.

Clients such as Infuse can send several copies of one sign-in at once and retry an old
password every few minutes. To keep those copies from locking the name, each budget counts
a distinct password check once per window. Up to 100 repeats per budget and window
(`ratelimit.SignInMaxRepeats`) go uncounted. Later repeats count like new attempts.
A locked budget refuses repeats like any other attempt.

The server still checks the password on each admitted request. The operation returns its
usual result, such as 401 for an incorrect sign-in password or 422 at
`body.directory_password` for incorrect directory credentials during linking.
A directory can count each check toward its own limits.

The server identifies a check by a keyed hash of the budget name, the name as typed, the
password, its role and the requested provider. The roles distinguish the full password,
the fallback without its `#PIN` part and a directory password being linked. The provider
is empty for automatic routing and identifies the installation for linking. A different
typed name, role or requested provider therefore counts as a separate check.
Jellyfin includes the profile suffix in this name. Audiobookshelf selects the profile
separately and passes only the account name to the password check.

The hash uses the typed name so the count does not reveal which accounts exist. If a name
starts resolving to another account after a deletion or rename, its existing IDs still
apply until the window ends or a successful sign-in clears them. The hash key derives
from the server's token signing secret (`auth.jwt_secret`), which Redis never holds.
The store keeps only the first 128 bits of each hash, at most one per counted attempt,
until the budget resets or expires.

During a rolling upgrade, older API servers still count every copy and reset only the
original counter. A new window started by an older server can retain repeat history
from the previous window. The new counting rules apply consistently once all API
servers run the new version and those windows have expired or reset.

A locked name answers 429 with `Retry-After` giving the seconds left:

- Native: `rate_limited` problem, on `login` and `linkAccountIdentityWithCredentials`.
- Jellyfin: `{"Error":"TooManyRequests",...}`, as for its other 429s.
- Audiobookshelf: a plain-text 429.

Every password sign-in that the server refuses, native, Jellyfin or Audiobookshelf, also
writes one `password sign-in refused` record to the server log, so an admin can tell a
person what to fix while the response stays the same for an unknown name and a wrong
password. The record gives the client address (`client_ip`, as the request log gives it;
on an overlay such as Tailscale, also `overlay_peer`, the address the network access
provider vouched for) and a `reason`:

- For a local password: `unknown name`, `wrong password`, `no local password`,
  `account disabled`, or another refusal such as `local password sign-in turned off`.
  The record also names the account the name found (`user_id`, `username`), except
  when an admin changed or disabled the account while its sign-in was in progress; a
  password changed in that window logs `invalid credentials`.
- For a directory (LDAP) sign-in: `invalid credentials` for a name or password the
  directory refused, which the directory does not tell apart, or another refusal such as
  `no account on this server` (the directory knows the person, but no Silo account
  matches and account creation is off), `directory identity linked to another account`,
  `account disabled` (in Silo), `account disabled at the directory`,
  `password expired at the directory`, `sign-in provider turned off`, or
  `unknown or turned-off sign-in provider` (an ID the server has no enabled provider
  for).
- For a locked name: `too many attempts`, with `known_address` and
  `retry_after_seconds` (as `Retry-After` gives it). The name is refused before its
  password is checked, so this record names no account.
- For an unexpected failure: `error`, at warning level, with the error.

The record never holds the password, and only an unexpected failure's error text can hold
a name. A request whose client hung up, a request missing its name or password (refused
before any sign-in on every listener), an Audiobookshelf sign-in while its standalone
login is off, and a 429 from the per-address `login` request budget write no such record.
Neither does a Jellyfin or Audiobookshelf sign-in refused for its profile part: a
`name#profile` the server can't read, or, after the password matched, an unknown profile
or a missing or wrong PIN.

The counts and known addresses live in Redis whenever the server has Redis configured,
so every node and every listener share them, independent of `ratelimit.backend` and of
whether request rate limiting is enabled. Only a server without Redis keeps them in
process memory, and forgets known addresses when it restarts, until the account's
devices sign in or refresh again. A Redis error on a count fails open and is logged; a
failed lookup of a known address counts it as unknown. A request whose own context was
canceled is refused.

Anyone who knows a name can keep it locked for unknown addresses by spending the budget
every 15 minutes. While that lasts, the account's people still sign in from known
addresses, existing sessions keep working and refreshing, completing a password reset or
an invitation signs in without spending the budget, and a signed-in device can approve a
new one through device sign-in.

## Authenticated account allowance

Authenticated routes also spend one `account:<user_id>` budget, shared across the
account's household profiles, login sessions, devices and API keys. Switching
credentials or forwarding headers does not create a new account allowance. The native
API and the Jellyfin-compatible listener share the counter. Distinct accounts
behind one proxy have separate account allowances; existing source and global
budgets still apply.

The account budget is four times the per-address budget set by
`ratelimit.ip.requests_per_second`, `ratelimit.ip.requests_per_minute` and
`ratelimit.ip.burst`: with the defaults (120 per second, 6000 per minute, burst 120)
an account gets 480 requests per second, 24000 per minute and burst 480. One login
often spans several networks, and each address is already held to one per-address
budget, so one busy address or integration can spend at most a quarter of its
account. The admin UI labels these settings **Per address and account**. IP, API-key and account checks run before the global
check, so a request rejected by a narrower budget does not consume global capacity.
All applicable budgets must allow the request. Successful API-key response headers
describe the key's tier budget; an account denial reports the exhausted account
budget using the existing 429 response and `Retry-After`.

Requests without an authenticated account do not spend an account allowance.
Pre-authentication display-token lookup and public sign-in/device operations retain
their source and global checks. With the memory backend, counters are per process;
Redis shares them across instances. When Redis is unavailable each process counts
its checks in its own memory, in the same second and minute windows Redis uses, so
the limits keep holding per process instead of switching off. A check that fails, or
gets no answer within a second, is counted locally, and that process then stops
waiting on Redis: its checks count locally at once, and every five seconds one
request is also counted in Redis in the background to find out whether Redis answers
again. The failure that stops the waiting and each failed background count are
logged. Checks that start before the first failure is noticed, up to a second after
Redis stops answering, each wait up to a second. A check that fails only because its
own request ended early does not count as Redis failing. Disabling rate limiting
disables the account allowance too.

## Session quota

The per-second and per-minute budgets stop bursts, not volume: a client that stays
just under them can still send hundreds of thousands of requests a day. Each login
session therefore also spends a token bucket, keyed `session:<session_id>`, that holds
`ratelimit.session.burst` requests (default 30000) and refills at
`ratelimit.session.requests_per_hour` (default 10000). The burst must refill from
empty within a week, so it can be at most 168 times the hourly rate. The admin UI
labels these **Per sign-in session**.

`ratelimit.session.mode` decides what happens when a bucket is empty:

- `off` counts nothing.
- `log` (the default) serves the request and logs `sign-in session over its hourly
  request quota` with the account, session and user agent, once per session every ten
  minutes.
- `enforce` refuses the request with the usual 429 and a `Retry-After` for the next
  token, and logs the same line.

The quota counts native API requests made with a login session's access token. It
does not count anything under `/api/v2/stream` or `/api/v2/playback`, so a player
keeps reporting progress, replanning and stopping after its session runs out; the
other media transfer routes (download files and their subtitles, direct downloads and
theme audio); `GET /api/v2/auth/provider-logout` and `POST /api/v2/auth/logout`, so a
session that spent its quota can still sign out; API-key requests, which have their own tiers;
admins; or requests made while impersonating. `ratelimit.QuotaExemptPathPattern`
defines the exempt routes and must match every route in `internal/api`'s native media
route list. The Jellyfin-compatible listener has its own sessions and is not counted.
Buckets share the per-key limiter's backend. Redis keeps one bucket per session for
every instance, timed by the Redis clock, and shares the window limiter's outage
pause: while Redis is unavailable each process counts in its own bucket. Settings
changes keep every bucket's balance; a bucket reads its size and rate on each
request, and is dropped once even the slowest refill the settings allow would have
filled it: a week after a drained bucket's last request, seconds after one a client
barely used.

The burst is sized so a first-party client can sync a whole library in one sitting
without running dry. The refill rate sits well below what an integration polling
around the clock sends, so sustained polling is what the quota catches.

`GET /api/v2/admin/stats/api-clients` lists the sessions with the most requests in a
window, leaving out what the quota leaves out, with each session's 429 count. The
hidden `summarize_api_usage` task summarizes the activity log into UTC hours every 15
minutes and keeps them for 30 days. `GET /api/v2/admin/stats/api-clients/{session_id}/endpoints`
lists the routes one session called in up to the last 24 hours. Both are admin-only;
`api_clients` in
`GET /api/v2/admin/dashboard/capabilities` advertises them.

## Profile PINs

Profile creation stores a requested PIN hash in the same
transaction as the profile and its preferences. The first committed profile
state already requires PIN proof. Creation rejects PINs longer than 72 bytes
before writing anything (422 `validation_failed`).
Omitting the PIN still creates an unlocked profile.

`POST /api/v2/profiles/{id}/verify-pin` (`verifyProfilePIN`) checks a household
profile's PIN. A match
issues the `X-Profile-Token` that unlocks the profile for the caller's login session; a
wrong PIN answers 200 with `valid: false`.

Each verification attempt affects the lockout counter. Clients must not
automatically replay a check after a timeout; the contract declares `verifyProfilePIN` as
`non_retryable` for this reason.

Wrong PINs are limited per profile, not per client address, because anyone guessing
already shares the account's sign-in. The limit is
`ratelimit.ProfilePINPolicy`: five attempts per profile. The first attempt starts a
five-minute window. The fifth attempt, if it is wrong, locks the profile for five
minutes from that attempt. While a profile is locked every check is refused, the
right PIN included, so the lockout cannot be bypassed by guessing on. A correct PIN
while not locked clears the count, and so does setting or removing the profile's PIN.
A count that never reaches five expires five minutes after its first attempt.
Attempts are counted before the PIN is compared, so concurrent guesses cannot overrun
the limit. The check then waits for a hashing turn in its own queue, ahead of
sign-ins ([when the server is too busy](#when-the-server-is-too-busy-to-check-a-password)).
When that queue is full or no turn comes within two seconds it answers that `503`, and
the attempt counts like any other; clients still must not replay a check automatically.

A locked check answers 429 `rate_limited` with `Retry-After` giving the seconds left.

Jellyfin sign-ins that use the `password#PIN` convention count against the same
per-profile budget. A locked profile fails there the way a wrong PIN does (401
`InvalidUsernameOrPassword`), and only the message names the lockout. PIN guesses
are counted only after the account password matched.

Audiobookshelf-compatible sign-ins (beta) use the same conventions:
`username#profile` names the profile and `password#PIN` carries its PIN. A bare
username names the profile called like the account when there is one, and otherwise
signs in to the primary profile only when that profile has no PIN. PIN
guesses count against the same per-profile budget, again only after the account
password matched, and a locked profile answers 401 like a wrong PIN, with a message
naming the lockout. Audiobookshelf access and refresh tokens carry the profile's PIN
revision. Once the profile has a PIN at another revision, because one was set or
changed, or once the profile is deleted, its tokens answer 401 and refresh is refused,
so the app signs in again. A token that names no profile works only while the account
has no profiles. The Socket.io connection checks the token the same way when it
authenticates.

On the Audiobookshelf listener, `PATCH /api/me/password` changes the account
password under the server's password policy. Only the account's primary profile,
signed in with a password, may call it; a household profile or an API key gets
403. The change signs the account out everywhere, the calling client included.
The listener offers no OpenID sign-in. The Audiobookshelf app replaces the
provider's PKCE challenge with its own and redeems the provider's code itself,
which an `auth_provider.v1` plugin, holding its own verifier and nonce, cannot
complete. `/status` and the auth settings therefore advertise `local` only, and
the `/auth/openid` routes answer as Audiobookshelf does with OpenID off.

The count lives in Redis whenever the server has Redis configured, so every node
shares it, independent of `ratelimit.backend` and of whether request rate limiting
is enabled. Only a server without Redis keeps it in process memory, which is correct
for a single node. A Redis error fails open and is logged;
a request whose own context was canceled is refused instead, so dropping the
connection does not buy an uncounted guess. Clients show the lockout from
`Retry-After`, for example "Too many incorrect PINs. Try again in 5 minutes.",
instead of "Incorrect PIN".

## Device sign-in

A TV opens a request, shows its code and QR link, and polls; a person approves
it where they are signed in. Rules for codes, links and lifetimes are in
[device-login.md](architecture/device-login.md).

| Operation | Credential | Notes |
| --- | --- | --- |
| `POST /auth/device/start` (`startDeviceLogin`) | none | `user_code` is eight digits (`4821-7730`); `verification_uri_complete` is `<base>/activate?code=48217730`, where `<base>` is `server.public_url` when configured; `expires_in` is 900. Optional `binding` (43 characters of unpadded base64url; anything else, including an empty string, is 422 at `body.binding`) starts a bound request; see [Session binding](architecture/device-login.md#session-binding). |
| `POST /auth/device/poll` (`pollDeviceLogin`) | device code; for a bound request also `binding_secret` | `opened: true` once an approver has looked a pending request up. A pending answer carries the current `expires_at`, which lookups can move later; the device moves its local deadline there. `approved` carries the token pair exactly once. A bound request polled without its `binding_secret`, or with another, is 403 `device_binding_mismatch` and is left unchanged; `binding_secret` is ignored for an unbound request and is at most 64 characters. |
| `POST /auth/device/cancel` (`cancelDeviceLogin`) | device code | Withdraws a live pending, or approved but uncollected, request and answers `canceled`; any other request answers its unchanged state (`denied`, `consumed`, `canceled`) or `expired`. Repeating converges. |
| `GET /auth/device?code=` or `?token=` (`getDeviceLogin`) | none; a login session's bearer token when sent | Adds `requested_at`, `server_name`, `binding` for a bound request and, when known, `server_id`. A lookup of a pending request marks it opened and holds its code for at least five more minutes, never past 30 minutes after start. A six-digit Jellyfin Quick Connect code is looked up only with the account's own login session: without a valid token it answers 401 and from an impersonation session 403, for every six-digit code. |
| `POST /auth/device/approve`, `/approve-handoff`, `/deny` | the account's own login session | A canceled request is refused with 409, and so is approving a request another account (for `approve-handoff`, another profile) already approved, or denying one another account approved (`conflict`). An API key, an impersonation session or a remote-playback handoff session is refused with 403 `permission_denied`, because an approval gives the device a login session. `approve-handoff` approves a remote-playback or Jellyfin Quick Connect request for the verified profile in `X-Profile-Id` (with `X-Profile-Token` for a PIN profile); `approve` refuses both with 409. |
| `GET /auth/device/capability` | none | `cancel` and `opened_signal` report the two additions; `jellyfin_quick_connect` reports Quick Connect approval; `session_binding` reports session binding. |

`status` gains `canceled` on lookup and poll. Start, poll and cancel spend the
device rate-limit buckets; the lookup and all three decisions take a user code
and share the `device_lookup` bucket. A lookup or decision with a six-digit
Quick Connect code also spends the account's Quick Connect code budget, 20
attempts per 15 minutes, and answers 429 `rate_limited` with `Retry-After` once
it is spent; see
[device-login.md](architecture/device-login.md#jellyfin-quick-connect).

### Remote-playback sessions

Collecting an approved `remote_playback` request answers as before: `tokens`
with an access and a refresh token, `profile_id`, `profile_token`,
`temporary: true` and `session_expires_at`. The session it opens is bound to
that profile and ends at `session_expires_at`, 24 hours after collection at
most. [device-login.md](architecture/device-login.md#remote-playback-handoff)
has the full rules; what a client sees:

- `POST /auth/refresh` keeps issuing both tokens until the session ends, but
  never moves the session past `session_expires_at`. The access and refresh
  tokens expire no later than that, and `expires_in` counts down to it when it
  is sooner than the usual access lifetime. After it, refresh answers 401.
- A request without `X-Profile-Id` acts as the bound profile. A request naming
  another profile answers 403 `permission_denied`. `GET /profiles` lists only
  the bound profile.
- The session has the account role `user` on every account, though `GET
  /account/me` still reports the account's own role. It reaches only
  the routes a TV needs to play and browse as that profile (listed in
  `internal/api/middleware/remote_playback.go`). Every other route, admin
  and account or household management included, answers 403
  `permission_denied`.
- It cannot approve or deny a device request, Quick Connect included.

## External sign-in

OIDC and LDAP sign-in come from `auth_provider.v1` plugins. Account
resolution, the identity key, the local-password policy and the one-provider
rule are in [external-sign-in.md](architecture/external-sign-in.md).
`getExternalSignInCapabilities` (`GET /auth/external-sign-in/capabilities`,
public) reports which of these operations the server serves, including
`credentials_linking` (`linkAccountIdentityWithCredentials`) and
`network_sign_in` (`signInWithNetworkIdentity` and
`linkAccountIdentityWithNetwork`; see
[Network identity](architecture/external-sign-in.md#network-identity)).
`network_link_keeps_password` says linking a network identity keeps the
account's local password sign-in; clients use it to describe what connecting
does, because servers without it turn the password off. It describes the
linking rule whether or not `network_sign_in` is served.

| Operation | Credential | Notes |
| --- | --- | --- |
| `GET /auth/providers` (`listAuthProviders`) | none | Leaves `local` out while `auth.local_password_login` is off. `password_login` says whether any listed provider takes a password; apps and TVs hide the password form when it is false. An `oauth` provider carries `native_start_path`, the native start's path below the server base, while OAuth sign-in is served (a public URL is configured). Apps append `native_start_path` to their own saved server base URL and never open another origin; an `oauth` provider without it offers no native sign-in. A `network` provider is listed only to a request that came through its own overlay from a device it vouches for, with `network_sign_in_path` and `network_identity` (`display_name`, `username`: who owns the device, for a "Continue as" label); it is never `default`. Clients ignore modes they do not know. |
| `POST /auth/network/{id}/sign-in` (`signInWithNetworkIdentity`) | none; the request must come through the network provider's own overlay listener | Signs in the owner of the requesting device through network provider installation `{id}` (`mode: network`, such as the Tailscale plugin). Body: `{}` with `Content-Type: application/json`. Answers the same token pair as `login`. Refusals: 403 `network_identity_required` (the request did not come through that provider's overlay), 403 `not_permitted` (the provider refuses the device: unknown, tagged, or left out by its policy; or the account's OIDC or LDAP provider refuses the account), 403 `account_required`, 403 `permission_denied` (the account is disabled), 409 `email_in_use` or `identity_linked_elsewhere`, 404 `not_found` (not an enabled network provider), 503 `provider_unavailable`, 415 without a JSON body, 429. Spends the `login` rate-limit budget. |
| `POST /auth/login` (`login`) | none | Without `provider`, the name is routed: an account with local password sign-in signs in locally (and is refused with `local_login_disabled` while the server switch is off, never sent to the directory), any other name goes to the enabled LDAP plugin. A name that has used its attempt budget, or a client over the `login` rate-limit budget, is 429 `rate_limited` ([Sign-in attempts per name](#sign-in-attempts-per-name)). |
| `GET /account/identities` (`listAccountIdentities`) | signed-in account; `X-Profile-Id` optional | The caller's linked identities: provider, username, email, `linked_at`, `last_sign_in_at`, and `last_checked_at` (the provider's latest answer about the identity, from a sign-in or a re-check). Every profile on the account may read the list. `can_unlink` says whether `deleteAccountIdentity` would disconnect an identity now for the profile `X-Profile-Id` names, or for a request that names none: it is false for a profile that is not the household manager, and when the identity is the account's last way to sign in. Clients show the disconnect control only while it is true. `can_link` says whether the caller may link another identity: false for an API key or a "View as user" session. In [demo mode](#demo-mode) both are false for a caller that is not an administrator. A named profile passes the usual viewer gate, so a PIN-protected profile without `X-Profile-Token` is 403 `profile_verification_required`. |
| `POST /account/identities/link-credentials` (`linkAccountIdentityWithCredentials`) | the account's own login session | Links the directory (LDAP) identity. Body, all required and non-null: `installation_id` (the credentials provider from `listAuthProviders`), `password` (the account's local password, 1 to 1024 characters), `username` (directory username, 1 to 256) and `directory_password` (1 to 1024). Answers 201, `Location: /api/v2/account/identities`, and the linked identity as `listAccountIdentities` shows it. Refusals: 422 `validation_failed` at `body.password` (wrong local password) or `body.directory_password` (the directory refused the credentials); 409 `local_password_required`; 403 `not_permitted`, `account_disabled` (the directory account is disabled, locked or expired) or `password_expired`; 403 `permission_denied` (the Silo account is disabled, or an API key or impersonation session); 409 `identity_linked_elsewhere` or `already_linked`; 404 `not_found` (not an enabled credentials provider); 503 `provider_unavailable`; 429. Spends the `login` rate-limit budget. Linking turns local password sign-in off unless the account is break-glass. |
| `POST /account/identities/link-network` (`linkAccountIdentityWithNetwork`) | the account's own login session, through the network provider's overlay | Links the network identity of the requesting device. Body, required and non-null: `installation_id` (the network provider from `listAuthProviders`) and `password` (the account's local password). Answers 201 like `linkAccountIdentityWithCredentials`. Refusals: 403 `network_identity_required`, 422 `validation_failed` at `body.password`, 409 `local_password_required`, 403 `not_permitted`, 403 `permission_denied`, 409 `identity_linked_elsewhere` or `already_linked`, 404 `not_found`, 503 `provider_unavailable`, 429. Spends the `login` rate-limit budget. Unlike other linking, the account keeps its local password sign-in, which answers 403 `not_permitted` while the provider refuses the person (break-glass accounts excepted). |
| `DELETE /account/identities/{id}` (`deleteAccountIdentity`) | the account's own login session, acting as the household manager | How the account signs in belongs to the whole household, and the account cannot always link a disconnected identity again by itself (self-service linking needs the local password), so only the household manager may disconnect one: `X-Profile-Id` names the account's primary profile, with `X-Profile-Token` from `verifyProfilePIN` when that profile has a PIN. A named profile passes the usual viewer gate first: an unknown profile ID gets 404 `not_found`, and a PIN-protected profile without its token, primary or not, gets 403 `profile_verification_required`. A profile that passes the gate and is not the primary one gets 403 `permission_denied`, on an admin account too. A request without `X-Profile-Id` is accepted only from an admin account while no profile on the account has a PIN, a maturity limit, or library restrictions; otherwise it gets 403 `permission_denied`. Refused with 409 `last_sign_in_method` unless the account can still sign in with its local password or another identity. API keys and impersonation sessions get 403 `permission_denied`. |
| `GET /admin/users/{id}/identities` (`listAdminUserIdentities`) | acting admin | Adds `external_subject`, `issuer` and `last_check_status`: what the provider said at `last_checked_at` about the identity, from a sign-in or a re-check (`active`, `not_found`, `disabled`, `not_permitted`, `unsupported`, `unavailable`, or `none` before the first). |
| `POST /auth/refresh` (`refreshSession`) | the refresh token | A session opened through the provider is re-checked with it when due (see below). A refused account ends the session (401 `session_expired`). Under the `fail_closed` outage policy, an unreachable provider answers 503 `provider_unavailable`; the session stays valid and the client retries later. A database that cannot be read answers 503 `dependency_unavailable` with `Retry-After` (see [When the server cannot check a session](#when-the-server-cannot-check-a-session)). A provider answer the server received but could not apply, where a retry would not help, is 401 `invalid_token`: a refusal that could not be applied, a role sync that rolled back, or a replacement refresh token that could not be stored (the provider may accept only that token now). A refusal whose revocation rolled back stays on record and ends the session at the next check, and an unapplied active answer stays due. Any other database failure after an active answer is the retryable 503 above. |
| `POST /admin/users/{id}/identities` (`createAdminUserIdentity`) | acting admin | Links by `installation_id` and the exact `external_subject`. Turns local password sign-in off unless the account is break-glass or the installation is a network identity provider. |
| `DELETE /admin/users/{id}/identities/{identity_id}` (`deleteAdminUserIdentity`) | acting admin | May leave the account without a sign-in method; setting a password with `updateAdminUser` turns its local password sign-in back on. |
| `PUT /admin/users/{id}` (`updateAdminUser`) | acting admin | `break_glass` sets or clears the flag: admin accounts only, and only the server Owner may change it (403 `permission_denied`). The Owner has it by default (set at first-run setup and on every ownership move) and may clear it on its own account. Clearing the flag (including by demotion) turns off local password sign-in for an account with a [usable OIDC or LDAP link](architecture/external-sign-in.md#local-password-policy), unless it must replace a temporary password or the update sets a password. A `password` also turns the account's local password sign-in back on, so an admin other than the Owner may not set its own while its local sign-in is off (403 `permission_denied`). Demoting, disabling or clearing the last usable break-glass admin while local sign-in is off is 409 `break_glass_required`; so is deleting it (`deleteAdminUser`) or turning `auth.local_password_login` off without one (`updateAdminSettings`, `updateAdminSetting`). |
| `GET /admin/sign-in/local-password-off/accounts` (`listAdminLocalPasswordOffAccounts`) | acting admin | Who loses their way in if `auth.local_password_login` is turned off: enabled accounts whose local password signs in today (password sign-in on and a password set), that are not break-glass and have no linked identity at an enabled OIDC or LDAP provider. A link counts only to a provider that can sign people in, as the switch-off check judges it: not to a network provider (once passwords are off it signs the account in only from that network), and not to an OpenID Connect provider while `server.public_url` is unset. Disabled and break-glass accounts are not listed. `group` (required) picks one group: `email_match`, the ordinary accounts with an email that email auto-match can link at their first provider sign-in (the provider must assert that email as verified), or `admin_link`, everyone else, whom nothing links until an administrator does. Each account carries `reason`: `email_match`, `email_match_off` (it would match, but `auth.email_auto_match` is off), `administrator` (an admin or the Owner, which auto-match never links) or `no_email`. `email_auto_match` (`true` or `false`, optional) answers as if the setting had that value, for an edit that changes both; the response's `email_auto_match` is the value used. `totals` counts both groups on every page. Ordered by username (an account without one sorts first), then ID, and paginated with `limit` and `cursor`; pages are live, not a snapshot. Advertised by `local_password_off_accounts` in `getExternalSignInCapabilities`. |
| `POST /admin/plugins/installations/{id}/auth-binding/test` (`testAdminPluginAuthBinding`) | acting admin | Sends staged `config` entries (blank secrets keep the stored value only while the rest of that entry is unchanged and no secret in it is typed) to the plugin's `TestConnection`; answers `ok`, the plugin's `steps` and `callback_url`, the redirect URI to register at an OAuth provider. If the public URL is unset or the binding mode cannot be read, the response keeps the test results and leaves the URL empty. A plugin without a connection test, or a disabled installation, is 409. Not retried automatically. |
| `PUT /admin/plugins/installations/{id}/auth-binding` (`updateAdminPluginAuthBinding`) | acting admin | Applies without a restart (`X-Silo-Restart-Required: false`). `auto_provision` defaults to true. Enabling a second binding of the same kind is 409 `provider_already_enabled`; one network identity binding may be enabled beside the one OIDC or LDAP binding. |
| `GET /admin/plugins/installations/{id}/group-mapping` (`getAdminPluginGroupMapping`) | acting admin | How the provider's groups set access groups ([Access groups from provider groups](architecture/external-sign-in.md#access-groups-from-provider-groups)): `state` (`off`, `on`, `releasing`), `fallback_access_group_id` (the server's default group before the first save), the ordered `rules`, `source` (the group namespace the rules were written for) and `current_source` (the one the provider reported last), `seen_groups` (groups reported for linked accounts under `current_source`, most common first, at most 500), `managed_accounts` and `pinned_accounts`. `supported` is false for a plugin that doesn't report groups; `provider_active` says the installation is the enabled sign-in provider. Answers an `ETag`. Advertised by `group_mapping` in `getAdminPluginCapabilities`. |
| `PUT /admin/plugins/installations/{id}/group-mapping` (`updateAdminPluginGroupMapping`) | acting admin, `If-Match` | Replaces the mapping: `enabled`, `fallback_access_group_id`, `source` and up to 200 `rules` (`provider_group_id`, matched exactly, `provider_group_name`, `access_group_id`). Saving it on applies the rules at once to linked accounts whose groups the provider reported, and the next scheduled re-check asks the provider about the rest. Turning it off moves every account it placed to the fallback group before answering. Refusals: 412 `precondition_failed` (stale `If-Match`), 409 `conflict` (the plugin doesn't report groups, the provider is off, or a release is still moving accounts), 422 `validation_failed` (a duplicate or empty provider group, an unknown access group), 404. Not retried automatically. |
| `GET /admin/plugins/installations/{id}/group-mapping/accounts` (`listAdminPluginGroupMappingAccounts`) | acting admin | The user accounts linked to the provider, in account ID order, paginated with `limit` and `cursor`: `access_group_id`, `pinned`, the provider's latest `groups` (null when it never reported any) and `groups_seen_at`, and `expected_access_group_id` with `reason` (`rule`, `no_match`, `unknown`, `stale`, `source_changed`), what the rules give the account now. `pinned` (`true` or `false`) narrows the list. |
| `POST /admin/plugins/installations/{id}/group-mapping/adopt` (`adoptAdminPluginGroupMappingAccounts`) | acting admin | Hands the access group of `user_ids` (1 to 500) to the rules by unpinning them; admins, accounts not linked to the provider and accounts already unpinned are skipped. The rules apply as on a save. Answers `adopted`, the number unpinned. |
| `GET /admin/users/{id}/access-group-management` (`getAdminUserAccessGroupManagement`) | acting admin | Who owns the account's access group: `pinned` (an administrator), `pending` (a rule's change failed and is retried), and `provider`, the linked provider with a mapping when there is one: `installation_id`, `plugin_id`, `mapping_state`, `managed` (its rules place the account now), `groups`, `groups_seen_at`, `expected_access_group_id` and `reason`. |
| `PUT /admin/users/{id}/access-group-management` (`updateAdminUserAccessGroupManagement`) | acting admin | `pinned: true` keeps the current group; `false` hands it to the linked provider's rules, applied as on adoption. Changing `access_group_id` with `updateAdminUser` also pins the account. |
| `GET /admin/plugins/installations` (`listAdminPluginInstallations`) | acting admin | Each OAuth auth binding carries `callback_url` (the callback to register at the provider) and `post_logout_redirect_url` (`/login`, to register for provider logout), both on `server.public_url`; empty without a public URL and for a password provider. The other operations that answer an installation carry them too. |

An acting administrator can read deployment ownership on the installed sign-in
capability and its binding. Their optional `env_managed` arrays list the binding
fields declared by the deployment, such as `enabled` and `callback_mode`. Binding
updates may change the other fields and must preserve owned values. An attempted
change answers 422 `validation_failed` with field code `managed_by_environment`.
See [Environment provisioning](admin-plugin-catalog-api.md#environment-provisioning)
for global config ownership and provisioning status. Public provider discovery
continues to advertise the native start path used by Apple and Android. Roku
uses the device sign-in flow. Jellyfin sign-in continues to use Silo's provider
registry.

Refusals use these problem types: `not_permitted` (403, the provider's
access rules refused the person), `account_required` (403, the provider
admitted the person but the server has no account for them and account
creation is off), `local_login_disabled`
(403), `password_expired` (403), `email_in_use` (409),
`identity_linked_elsewhere` (409), `provider_already_enabled` (409),
`break_glass_required` (409), `sign_in_provider_required` (409: a change
that would leave `auth.local_password_login` off with no OIDC or LDAP
provider people can sign in with; see below),
`last_sign_in_method` (409),
`provider_unavailable` (503; also a sign-in the provider answered before a
re-check of the same account recorded a later answer, which succeeds when
repeated), `network_identity_required` (403, a network
identity sign-in or link that did not come through the provider's overlay)
and `invalid_grant` (400, a completion code
redeemed with a `code_verifier` that does not fit it, or a web code redeemed
without its browser's completion cookie). Linking adds
`local_password_required` (409, an account without local password sign-in
asked to confirm its password: link tickets and directory linking) and
`already_linked` (409, the account already has an identity at the provider:
directory linking, `completeAccountIdentityLink` and
`createAdminUserIdentity`); directory linking and
`completeAccountIdentityLink` also add `account_disabled` (403, the
provider's account is disabled, locked or expired). Link tickets, link
completion and directory linking answer each refusal they share with the
same problem type.

### OAuth sign-in flows

`getOAuthHandshakeCapabilities` (`GET /auth/oauth/capabilities`) reports
`available`, `native` (the native-app handoff, which needs a configured public
URL), `linking` (link tickets and
the linking operations), `provider_logout`, `stable_callback` (the fixed
provider redirect route), and `select_account` (the starts accept
`prompt=select_account`). Directory linking needs no handshake, so
`getExternalSignInCapabilities` reports it. The flows are raw redirects; the rules behind them are in
[external-sign-in.md](architecture/external-sign-in.md#oauth-flows).

The three starts share the per-address `oauth_start` rate-limit budget, 40 requests per
minute with a burst of 20. A start over it answers 429 `rate_limited` with `Retry-After`
instead of a redirect, before the plugin is asked. A form-post start that bounces to
`startOAuthLogin`, and a native start moved to the public URL, spend it twice. The
callbacks spend no budget.

| Operation | Credential | Notes |
| --- | --- | --- |
| `POST /auth/oauth/{install_id}/init` (`initOAuthLogin`) | none | Web form start. `next` is a site-relative return path. On another origin than the public URL it answers 303 to `startOAuthLogin` there. |
| any of the three starts, `?prompt=select_account` | none | Passed to the plugin as the OIDC `prompt`, so the provider lets the person choose another provider account. The web "Switch account" path signs out of Silo, then starts with it. Any other value is 400. Linking flows always use `prompt=login`. |
| `GET /auth/oauth/{install_id}/start` (`startOAuthLogin`) | none | The same start as a link. Sets the browser-binding cookie, then 302 to the provider. On another origin it first answers 302 to itself on the public URL, with `bounce=1`. A `link_ticket` is 400: web linking starts with `startAccountIdentityLink`. Bad parameters are 400 text; a provider that cannot start the flow (plugin not loaded, `InitAuthorize` failed) or a missing public URL sends the browser to `/login?error=oauth_failed&reason=provider_unavailable` (`login_failed` for a server error), which does not redirect to the provider again. `initOAuthLogin` does the same once on the public origin. |
| `GET /auth/oauth/{install_id}/native/start` (`startNativeOAuthLogin`) | none | Apps open it on their saved server base in the system browser with `code_challenge` (S256), `code_challenge_method=S256` and `app_state`, plus `link_ticket` to link. The server records the origin the start arrived on as the flow's start origin. On another origin than the public URL that is not a local one (below) it answers 400 text; on an accepted one it keeps the start on the server and answers 302 to itself on the public URL with only `flow=<ID>` (random, single use, two minutes); an unknown, used, expired or foreign `flow`, or one presented on another origin than the public URL, is 400 text (the latter leaves the start for the public URL). Bad parameters are 400 text. With valid parameters, a provider that cannot start the flow sends the browser to the app redirect with `error=provider_unavailable` (`login_failed` for a server error), `state`, `server` and `iss`. An unknown, used, expired or foreign `link_ticket` sends it to the app redirect with `error=session_expired`, `state`, `server` and `iss`. |
| `GET /auth/oauth/{install_id}/callback` (`finishOAuthCallback`) | the binding cookie | The provider's redirect back, with `code` or `error`. A web flow's redirect to `/login/oauth-complete?code=` also sets the `silo_oauth_complete` cookie on the complete path of each API version (HttpOnly, SameSite=Lax, two minutes). |
| `GET /auth/oauth/callback` (`finishStableOAuthCallback`) | the binding cookie | The same provider redirect for a binding using `callback_mode: stable`. Signed state names the installation and the original callback mode. |
| `POST /auth/oauth/complete` (`completeOAuthLogin`) | the completion code | Redeems the code for the token pair and `user`. A native code needs `code_verifier`; a web code refuses one and needs the `silo_oauth_complete` cookie of the browser the callback answered, which that browser sends by itself (400 `invalid_grant` otherwise; the code stays redeemable). The login session opens when the code is redeemed, so a code that is never redeemed leaves none. An unknown, expired or used code is 401 `invalid_token`, and a second redemption revokes the session the first opened. |
| `POST /account/identities/link-ticket` (`createAccountIdentityLinkTicket`) | the account's own login session | Body `installation_id` and the current `password`. Answers a single-use `ticket` valid for 5 minutes. A wrong password is 422 at `body.password`; an account without local password sign-in is 409 `local_password_required`; API keys and impersonation sessions are 403; an installation that is not an enabled OAuth provider (an LDAP one included) is 404. Spends the `password_change` rate-limit budget. |
| `POST /account/identities/link-start` (`startAccountIdentityLink`) | the ticket's account, own login session | Web linking. Body `link_ticket` and optional `next`. Consumes the ticket, sets the flow's browser-binding cookie on this response and answers `authorize_url`, which the same browser then opens; the provider is asked for a fresh sign-in (`prompt=login`). Must be called on the public URL's origin (409 otherwise). An unknown, used, expired or foreign ticket is 404; a provider that cannot start is 503 `provider_unavailable`. |
| `POST /account/identities/link-complete` (`completeAccountIdentityLink`) | the ticket's account, own login session | Native linking. Body `code` (from the app redirect with `link=1`) and `code_verifier`. Makes the link and answers 204. A verifier that does not fit is 400 `invalid_grant` and the code stays redeemable; an unknown, used or expired code, or another account, is 401 `invalid_token`; the link's own refusals are 409 `identity_linked_elsewhere`, 409 `already_linked`, 403 `not_permitted`, 403 `account_disabled` (the provider's account is disabled, locked or expired), 403 `password_expired`, 403 `permission_denied` (the Silo account is disabled) or 503 `provider_unavailable`. |
| `GET /auth/provider-logout` (`getProviderLogout`) | signed-in account | Call before `logout`. `end_session_url` is the provider sign-out to navigate to after the Silo logout, or empty. It is always empty for an API key or an impersonation session, so an administrator viewing as someone never carries that account's provider session or ID token. The server bounds the plugin lookup at 2 seconds and answers empty past it. |

Where a flow ends:

- Web sign-in: `/login/oauth-complete?code=<code>` on the public URL; the page
  redeems the code within 60 seconds. When it can't, it returns to
  `/login?error=oauth_failed` with `reason=session_expired` (the code was
  refused), `state_invalid` (no code) or `login_failed`, and the login page
  does not send the browser back to the provider on its own.
- Native sign-in: `org.siloserver.silo:/auth/callback?code=<code>&state=<app_state>&server=<server_id>&iss=<origin>`.
  The app checks `state`, that `iss` is its saved server base's origin, and
  that `server` is the `server_id` of the server it started with, then
  redeems the code with its `code_verifier` at its saved server base
  (below).
- Web linking: the flow's `next` path with `linked=1`. Linking opens no
  session.
- Native linking: the app redirect with `code`, `link=1`, `state`, `server`
  and `iss`. Nothing is linked yet: the app confirms with
  `completeAccountIdentityLink` within 60 seconds, signed in as the account
  that asked for the ticket.
- Failure: web sign-in goes to `/login?error=oauth_failed&reason=<reason>`,
  web linking to `next` with `error=oauth_link_failed&reason=<reason>`, and a
  native flow to the app redirect with `error=<reason>`, `state`, `server`
  and `iss`. Reasons: `not_permitted` (the provider's access rules refused
  the person), `account_required` (no account here and account creation is
  off), `email_in_use`, `identity_linked_elsewhere`,
  `account_disabled`, `provider_unavailable`, `state_invalid`,
  `session_expired`, `already_linked` (linking an account that already has an
  identity at this provider) and `login_failed` (anything else). A callback
  without the flow's binding cookie always goes to the web login page with
  `state_invalid`, whatever the flow. A callback that arrives after the flow
  expired (within an hour of it), in the browser that started it, goes to the
  flow's own failure location with `session_expired`.

`iss` on the app redirect: every app redirect of a native sign-in or
linking flow, success or failure, carries `iss`, the flow's start origin:
the origin the native start first arrived on, derived from the host a
trusted proxy names in a single `X-Forwarded-Host` (else the `Host` header)
and the scheme of the connection or the one a trusted proxy names
(`X-Forwarded-Proto`), serialized as `scheme://host[:port]` (scheme and host
in lower case, the scheme's default port left out, IPv6 in brackets, no
path, no trailing slash). A start that arrives on the public URL names the
public origin; a start on the app's saved LAN address names that address,
even though the browser finishes the flow on the public URL. A start on
another origin than the public URL is refused with a plain-text 400 unless
the origin is a connected network access provider's or a local address: an
IP literal in the loopback, private, link-local or `100.64.0.0/10` range,
or a single-label, `.local`, `.lan`, `.localdomain`, `.home.arpa` or
`.internal` host name.

- The app opens the native start on its saved server base: it appends
  `native_start_path` to the saved base URL, which keeps a reverse proxy's path prefix (for example
  `https://example.com/silo`), and never opens another origin.
- A redirect without `iss`, or with an `iss` other than the saved server
  base's origin serialized the same way, is discarded unredeemed ("This
  sign-in came back from a different server. Nothing was signed in.").
- The app redeems the code (`completeOAuthLogin` or
  `completeAccountIdentityLink`) only at its saved server base. It never
  moves, re-keys, duplicates or switches a saved server because of a
  sign-in.

This stops a relay by redirect: a hostile server saved in the app can
redirect the app's start to another server's native start with the app's
`code_challenge` and `app_state`. The browser then reaches that server on
one of its own origins, which its `iss` names, so the app neither accepts
the redirect for the hostile server nor posts the code and verifier there.
The move to the public origin carries only the random flow ID, so no page
on the way can change the recorded start origin. It does not stop a relay
by request: whoever sends the start chooses the `Host` header, so a hostile
server that sends the app's start to the real server itself can name its
own origin. The local-origin rule above limits that to a hostile server on
a local address or a network access provider origin.

Web logout with provider sign-out: call `getProviderLogout`, then `logout`,
then navigate to `end_session_url` when it is not empty. The provider returns
the browser to `/login` on the public URL, which the administrator registers
as a post-logout redirect at the provider. Whether the plugin offers an
end-session URL is the plugin's own setting (the OIDC plugin's
`provider_logout`). The web client bounds its wait for `getProviderLogout`
and logs out of Silo without the provider when it does not answer in time.

Server settings: `auth.local_password_login` (default `true`; turning it off
needs a break-glass admin and an OIDC or LDAP provider people can sign in
with, and is otherwise applied at once: the settings write takes no
acknowledgement, so a client that wants to show who is affected reads
`listAdminLocalPasswordOffAccounts` first. Turning it off signs nobody out:
nothing but password sign-in, signup and invitations reads the switch, so
every session ends as it would anyway. A session opened with a password
slides forward at each refresh, so it lasts until the person signs out, an
administrator ends it, or it goes unrefreshed past `auth.refresh_token_expiry`.
A session opened through a provider is re-checked as described under
provider re-check below: a refusal ends it, and once its identity is
unlinked it stops sliding and ends `auth.refresh_token_expiry` after the
provider last vouched for it. Personal API keys keep working, and a
signed-in session can still approve new devices. While it is
off, `signup` and `acceptInvitation`
are refused with 403 `local_login_disabled` and `getSignupStatus` reports
signup off), `auth.email_auto_match` (default `false`; matches ordinary
accounts only, never an admin, the Owner or a break-glass account; in
[demo mode](#demo-mode) it matches no account on the server, not only the
shared demo account),
`auth.provider_recheck_interval` (default `12h`, 5m to 30d: how old the
provider's last answer about an identity may be before a refresh asks again)
and `auth.provider_recheck_outage_policy` (`fail_open`, the default, keeps a
session whose provider cannot be reached; `fail_closed` refuses its refresh
until the provider answers).

A provider people can sign in with is an enabled installation with an
enabled OIDC or LDAP binding (a network binding does not count). An OpenID
Connect provider counts only while `server.public_url` is set, since every
OAuth start needs it; a directory (LDAP) provider needs none. While
`auth.local_password_login` is off, a change that takes away the last such
provider is refused with 409 `sign_in_provider_required`: turning off its
binding (`updateAdminPluginAuthBinding`), disabling its installation
(`updateAdminPluginInstallation`), uninstalling it
(`deleteAdminPluginInstallation`), or clearing `server.public_url` when it is
the only provider and uses OpenID Connect. Disable and uninstall save the
change first and stop the plugin only after it commits, so a refused one never
stops it. Turn password sign-in back on first; break-glass
admins can sign in with a password either way. Only a change that takes the
last provider away is refused: a server already without one (after
provisioning, a restore, or a switch-off from before this check) can still
enable, disable, update and uninstall plugins, and any change that makes a
provider usable is allowed. Deployment provisioning
(`SILO_CONFIG`, `SILO_PLUGINS`) is the exception: it applies the operator's
declared configuration at startup and is never refused for this, so a
declaration that leaves no such provider is applied and logged as a
warning, and the provisioning status of its sign-in plugins
(`listAdminPluginProvisioningStatus`) carries the warning for as long as it
is true, worked out when the status is read. Break-glass admins can still
sign in then. The warning names the ways back, in this order: put the provider back
in the declaration and restart; have a break-glass admin sign in with a
password at `/login?local=1` and turn password sign-in back on; or run
`silo auth local-login enable` with the server's `DATABASE_URL`. A full
restore likewise applies the backup's state without the check.

Provider re-check: a login session opened through the provider (an OAuth or
LDAP sign-in, a device sign-in approved from such a session, or a session of
an account when it is linked, break-glass accounts excepted) is re-checked at
refresh once the identity's last answer is older than the interval. The
provider removing, disabling or no longer admitting the person revokes every
login session of the account and deletes its API keys. A provider that
cannot re-check the identity (an OIDC provider that issued no refresh token)
stops the sliding: those sessions end `auth.refresh_token_expiry` after the
provider last vouched for them, a device sign-in approved from one keeping
its approver's limit. So do the sessions of an identity that was unlinked or
whose plugin was removed. Credentials that never refresh (API keys,
Audiobookshelf sessions, idle provider sessions) are covered by the
`recheck_external_identities` task, hourly by default: it re-checks each due
identity whose account still holds one, with the same outcomes, so a refused
account also loses its API keys and Audiobookshelf sessions. One node runs
each pass. When the provider cannot re-check an identity and the person has
not authenticated through it (an interactive sign-in, or a re-check that
answered active) for `auth.refresh_token_expiry`, a re-check from a refresh
or the task deletes the account's API keys and revokes its Audiobookshelf
sessions, as for a refusal; its login sessions keep their absolute-age
bound. People who sign in through the provider at least that often keep
their keys. If a revocation fails, nothing is revoked. A refusal is kept and
applied at the next check without asking the provider again; an
`UNSUPPORTED` answer is not stored, and the next refresh asks again.
`getExternalSignInCapabilities` reports `provider_recheck`.

While local sign-in is off, sending or resending an invitation and accepting
one are refused with 403 `local_login_disabled`: an invitation creates a
local-password account, which could not sign in.

## Ordinary authentication

The ordinary auth surface provides login, refresh, logout, provider discovery,
initial setup, invited signup, device pairing, OAuth completion, and account
password management. Login and device-start submissions create fresh durable
state and must not be automatically replayed after an uncertain response.

Invited signup commits invite consumption and account creation together. With the
PostgreSQL profile provider, the optional default profile joins that transaction.
The transaction rechecks public-signup and local-password policy while holding
the settings mutation lock. If disabling signup commits first, the in-flight
signup is refused without creating an account or spending the invite.
SQLite profile storage remains a separate-store boundary; this does not certify
an atomic cross-store operation or activate backend conversion.

The bundled web client uses these routes. Its OAuth sign-in buttons
are links to `GET /api/v2/auth/oauth/{install_id}/start` (`startOAuthLogin`);
`POST /api/v2/auth/oauth/{install_id}/init` (`initOAuthLogin`) remains for
form posts. The provider returns to
`GET /api/v2/auth/oauth/{install_id}/callback`. Provider configuration must allow
that callback URI. See [OAuth sign-in flows](#oauth-sign-in-flows).

The web transport never refreshes a stored session or automatically replays a
rejected login, setup, signup, OAuth completion, refresh, device-start, or
device-poll request. These operations carry their own credential or establish a
new login flow; refreshing an unrelated session cannot repair a refusal. A device
poll's scheduled continuation is a separate request governed by `poll_after`.
Authenticated account reads retain refresh recovery.

Omitting an optional login, setup, signup, or device-pairing member selects its
default. Explicit JSON `null` is rejected with `422 validation_failed` at that
member before the service performs any effect. Provider identifiers are accepted
exactly as discovery advertises them, including composite plugin identifiers.

`POST /api/v2/auth/plugin-launch` (`createPluginLaunch`) issues the plugin access
cookie for the current login session and optional validated profile: the same
five-minute `HttpOnly` `SameSite=Lax` credential, `Secure` on HTTPS,
scoped to the plugin-content parent path `/api/v2/plugin-content` and never
broadened to `/`. The body is `{"expires_in": 300}`. A credential without a login
session, such as an API key, is refused with 403 `permission_denied`; an unknown
declared profile is 404 and a PIN-locked one without its token is 403
`profile_verification_required`. Repeating the request reissues an equivalent
cookie. A page request through a cookie past half its lifetime gets a fresh one
while the login session could still refresh ([plugin content](architecture/plugin-content.md)).
The bundled web client launches pages under
`/api/v2/plugin-content/plugins/{installation_id}/`. Compatibility of the reissued
cookie against a served auth-provider plugin is not yet proven
and is a follow-up.

Native clients must distinguish failed credential exchanges from an expired
bearer on an authenticated read, retain refresh concurrency protection, and
preserve the selected account and profile during device handoff.


## Demo mode

With the `demo.enabled` server setting on, every visitor signs in to one shared account that
is not an administrator. Demo mode refuses that account any change one visitor could use to
lock out, sign out or take over the others. An operation marked demo-restricted
(`DemoRestricted` in `internal/apiv2`, `x-silo-demo-restricted` in the OpenAPI document)
answers a caller that is not an administrator `403 permission_denied` with the detail "This
action is not available in demo mode." Reads are not restricted, except that `listSessions`
shows a visitor less (see below), and administrators are never restricted.

Every request reads `demo.enabled` (one setting read, no time-based cache), through one
`demomode.Setting` per process shared by every surface that enforces demo mode. Only the
stored value `true`, compared untrimmed, turns demo mode on. When a read fails, the error is
logged and the last value this process read is used: a server that is not a demo keeps
working, and a demo server keeps its demo refusal. Each API replica remembers its own value.
Only a process that has never read the setting can't tell whether it is a demo, and then it
fails closed without claiming to be one: a non-administrator's demo-restricted change is
`500 internal_error`, `deleteSession` on another session is `500 internal_error` (the caller's
own session still ends, and a session opened by device sign-in gets its usual `403`, because
that rule is judged first), and the capability answers below say no. An administrator's request
does not read the setting.

A visitor can:

- browse, play, and sign out (`logout`, or `deleteSession` on the session making the request);
- approve or deny a device sign-in (`approveDeviceLogin`, `approveDeviceHandoff`,
  `denyDeviceLogin`, and Jellyfin Quick Connect `POST /QuickConnect/Authorize`), which is how a
  visitor tries a TV app.

A visitor cannot:

- change the account password (`changePassword`), and so cannot sign the account out
  everywhere either;
- see another session of the account in `listSessions` beyond its `id` and `current`: the
  page is the reduced one a session limited to itself gets (see
  [sessions opened by device sign-in](#sessions-opened-by-device-sign-in)), ordered by id. A
  session that already gets that page is unaffected by demo mode: the setting is not read for
  it, and its cursor stays valid when demo mode is switched on or off. For any other visitor,
  a cursor from before the switch is `400 invalid_cursor`, and when the process has never read
  the setting, `listSessions` is `500 internal_error` rather than the full page. A personal
  API key of the account, which has no session of its own, gets that `500` too, and
  `403 permission_denied` once the setting has been read and demo mode is on;
- link or unlink an external sign-in (`createAccountIdentityLinkTicket`,
  `startAccountIdentityLink`, `completeAccountIdentityLink`,
  `linkAccountIdentityWithCredentials`, `linkAccountIdentityWithNetwork`,
  `deleteAccountIdentity`);
- end another session of the account (`deleteSession` on any other session);
- create or revoke personal API keys, or create, change or delete profiles.

External sign-in enforces the same rule where every linking flow attaches its identity, in
account resolution: a linking flow that ends on an account that is not an administrator while
demo mode is on, including one started before demo mode was turned on, is refused with
`not_permitted` and attaches nothing. Email auto-match (`auth.email_auto_match`) does not apply
in demo mode, as when it is off, so a provider sign-in whose verified email equals the demo
account's goes on as an unmatched one: account creation refuses the taken email where the
binding's `auto_provision` is on (`409 email_in_use` on the JSON sign-ins, `login` through a
directory provider and `signInWithNetworkIdentity`; the browser redirect flow carries no status
and reports `reason=email_in_use` on `/login?error=oauth_failed`, or `error=email_in_use` on a
native app's redirect), and the sign-in is
`account_required` where it is off. Matching applies to no account in demo mode, not only the
shared demo account. Demo mode is read before resolution's transaction; a process that has
never read it fails the link and matches nothing.

The capability answers clients read before offering these actions say no to a visitor:
`getAccountPasswordCapability` `allowed`, `getLoginSessionCapabilities`
`revoke_other_sessions`, and `listAccountIdentities` `can_link` and `can_unlink`.

The Jellyfin-compatible listener serves no password change, identity linking, or revocation of
another session; its `POST /Sessions/Logout` ends only the calling session. On the
Audiobookshelf-compatible listener (beta), signing out normally revokes every token of the
account and profile and closes their playback sessions; in demo mode, for an account that is
not an administrator, it revokes only the caller's own credentials: the presented access token,
and the refresh token the request carries (the `x-refresh-token` header or the `refresh_token`
cookie) when it verifies as one of the same account and profile. It closes no playback session
(none records which token opened it). A refresh token the request does not carry stays live
until it expires. When the account's role can't be read, or the process has never read the
setting, sign-out takes the demo path. An expired access token revokes nothing.

`TestDemoModeCoversAccountOperations` in `internal/apiv2` fails when an operation tagged
`account`, `api-keys`, `auth`, `device-login`, `notifications` or `profiles` that a
non-administrator can call is neither demo-restricted nor listed, with its reason, as allowed.

### Demo sign-in

A public demo can also let a visitor in without typing the shared account's password, which
is how a TV app offers "Try the demo". Only the operator of a public demo sets this up: the
`demo.username` server setting names the shared account, which must exist, be enabled, not
be an administrator and hold no temporary password. Neither setting is in the admin
settings, so no other server offers demo sign-in.

- `GET /api/v2/auth/demo/capability` (`getDemoLoginCapability`, public) answers `available`
  only while `demo.enabled` is on and `demo.username` is set, `not_configured` while demo
  mode is on without a demo account, and `disabled` otherwise, including when the settings
  can't be read. It does not check the named account; sign-in does.
- `POST /api/v2/auth/demo` (`demoLogin`, public, empty JSON object body) answers the login
  token pair. The session it opens is the one the account's password opens: demo mode
  restricts it exactly as described above, and turning demo mode off does not end it. A server that
  is not a public demo answers `409 capability_disabled`, and a demo whose account can't
  be signed in to answers `409 capability_not_configured`. It has its own per-address rate
  limit (`demo_login`), so demo visitors do not spend the address's password sign-in
  attempts.

Like a password visitor's session, a demo sign-in session outlives turning demo mode off.
Promoting the account to admin or disabling it ends it, as it ends every session of the
account, so no visitor's session becomes an administrator's. Before turning demo mode off on
a public demo, or giving the demo account any other use, sign the account out everywhere
(`deleteAdminUserLoginSessions`): a permission or access-group change keeps its sessions.

## Policy discovery

`GET /api/v2/policy/capability` reports `enabled`, `editor_available`,
`decision_types`, `generation`, `degraded`, optional `degraded_reason` and
`degraded_domains`, and `eval_timeouts`. An absent policy system returns `200`
with `enabled: false` and the supported decision types. This is discovery, so it
does not require policy-editor authorization.

The route requires authentication and preserves the demo restriction. A profile
is optional; when supplied it must pass viewer verification. The bundled web
policy query uses this endpoint.

### Public provider icons

Bootstrap generates provider icon URLs as
`/api/v2/plugin-content/plugins/{installation_id}/assets/...`. A capability
manifest may still supply the legacy `/api/v1/plugins/{installation_id}/assets/...`
form; provider discovery projects that onto the versioned mount. Either form is
exposed only when the matching provider installation has a public GET route descriptor. Descriptor selection must use the proxy's exact/wildcard precedence;
prelogin images cannot depend on a launch cookie. Missing public-route proof,
unavailable content, malformed paths or private routes omit the icon without
failing provider discovery. Query strings and fragments are retained. While
the auth plugin's `icon_url_path` setting is unset or empty, the default its
global config schema declares is the button icon, so a fresh install shows
the plugin's own icon and clearing the setting returns to it. External
icons remain unchanged. This projection does
not establish compatibility of an actual plugin's pages or assets.
