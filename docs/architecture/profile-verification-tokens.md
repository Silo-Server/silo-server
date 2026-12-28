# Profile verification tokens

A profile verification token (`X-Profile-Token`) proves that the caller entered a
PIN-locked profile's PIN in the current login session. `POST
/api/v2/profiles/{id}/verify-pin` (`verifyProfilePIN`) mints it. A
remote-playback device sign-in returns one for the approved profile, and a
device collects one after its PIN was
[entered on a phone](phone-pin-entry.md). The viewer
gate (`access.VerifyProfileForRequest`) and the household-management check
(`handlers.canManageHouseholdAs`) accept it through one function,
`access.CheckProfileToken`.

## What the token is bound to

The signed claims are `user_id`, `session_id`, `profile_id` and `pin_revision`.
A token is accepted only while all four still match: the request's account and
login session, the profile it names, and that profile's current
`pin_revision` (`user_profiles.pin_revision` in Postgres, `profiles.pin_revision`
in the per-user SQLite store).

`pin_revision` advances in the same statement that sets, changes or clears the
profile's PIN, and on no other write. A database trigger does it whenever
`pin_hash` changes, so every writer advances it exactly once, including code
that does not know the column (an older node, manual SQL); the profile stores
do not bump it themselves. Postgres has `user_profiles_pin_revision`. The
per-user SQLite store, which `cmd/silo` uses instead of Postgres when
`userdb.backend` is `sqlite`, has `profiles_pin_revision`; schema version 30
adds its column, starting at 0, when a user's file is next opened. So:

- Changing or clearing a profile's PIN ends that profile's outstanding tokens,
  and only that profile's.
- Revoking or expiring the login session ends every token minted in it.
- Deleting the profile ends its tokens: the profile no longer resolves.
- Editing the profile's limits, editing another profile (its PIN included), and
  changing the account's role, permissions, access group or quality do not end
  the token. Every request resolves the profile's and the account's limits
  afresh, so the token does not need to carry them; it proves only knowledge of
  the PIN.

The account-wide `users.access_policy_revision` still advances on the same
events as before and still drives scope caches, cursors, theme-song grants and
the events socket's `access_changed` signal. It no longer gates profile tokens.
Before this binding, a household parent whose PIN-locked profile saved a child's
parental controls advanced the account revision and lost its own token on the
next request.

## Credentials that need no token

API keys and administrator view-as (impersonation) sessions act as a
PIN-locked profile without its token (`auth.Claims.SkipsProfilePIN`). An API
key has no way to carry a PIN proof. An administrator viewing as an account
can already reset its profiles' PINs, so the PIN guards nothing from them. Every
gate that resolves the acting profile for a request applies the same rule: the
HTTP viewer gate, the events sockets, watch-together, progress bootstrap and
plugin pages. The profile's own limits still apply. Without a valid token
such a scope is marked `access.Scope.PINVerificationSkipped`, so the household
writes below refuse it. A valid token bound to a login session still counts
as a real proof, so an administrator viewing as an account manages its
household by entering the primary profile's PIN, as the account holder would.
An API key has no login session, so it stays marked skipped whatever token it
sends.

## Household writes

Managing the household (creating, editing or deleting profiles, writing another
profile's settings or devices, importing history for another profile, creating
a personal API key, changing account-wide Discord delivery) needs the primary profile's proof to still hold when the
write happens, not only when the request arrived. A request can sit on its body
while another request changes the primary PIN.

- The household check (`handlers.householdManagerAs`) loads the primary profile
  afresh and compares the request's proof with that row's `pin_revision`. On
  v2 the viewer gate records the revision it verified in
  `access.Scope.ProfilePINRevision`, and `Scope.CheckProfileVerification`
  compares it. On v1 the token itself is checked against the fresh row.
- The check runs after the body has been read. Huma reads v2 bodies before the
  handler runs; a v1 handler that checks household authority before decoding
  its body reads it first (`handlers.readHouseholdRequestBody`).
- Profile create and update repeat the comparison inside their write
  transaction (`PreferenceSettingsWriter.CheckProfilePINRevision`), which locks
  the primary row in Postgres and runs in the writer transaction in SQLite, so a
  PIN change cannot commit between the check and the write. Other household
  writes keep the short gap between the check and the write.

## Upgrade and rolling deploys

Tokens minted before `pin_revision` existed carry only the account's
`policy_revision`. Validation refuses them (a missing `pin_revision` is not read
as 0, which would resurrect a token for a PIN changed before the upgrade), so
each PIN-locked profile enters its PIN once after the upgrade.

New tokens still write `policy_revision`, the account revision at mint time.
Current nodes ignore it. A node from an older release compares it with the
account revision, as it always has. During a rolling deploy:

- An older node accepts a new token until the account revision moves. The
  older profile store advances it on every PIN change it handles, and this
  release's store still does too, so an older node never accepts a proof of a
  PIN that has since changed.
- A new node accepts a new token only while `pin_revision` matches. A PIN
  change handled by an older node writes `pin_hash` without naming
  `pin_revision`, and the trigger advances it anyway, so a new node refuses
  tokens for the replaced PIN.
- A new node refuses an old token, so a client whose PIN entry lands on an older
  node may be asked for the PIN again until the rollout completes.

With the SQLite backend the same rules hold. The per-user file carries an
equivalent `profiles_pin_revision` trigger, so a process from an older release
that still holds a connection it opened before the v30 migration advances the
revision too. An older process cannot open a file that is already migrated: it
refuses a schema version newer than its own.

So a stale PIN proof is refused in every combination; the worst case is an
extra PIN prompt. The `policy_revision` claim can be dropped once no node from
before `pin_revision` can serve a request.
