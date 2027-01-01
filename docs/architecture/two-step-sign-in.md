# Two-step sign-in

An account can ask for a code from an authenticator app after its password. The
wire contract is in [Authentication API](../auth-api.md#two-step-sign-in). The
code is in `internal/auth`: `second_factor*.go`, `fresh_second_factor.go`,
`sign_in_evidence.go` and `app_sign_in.go`.

## What it covers

It covers sign-in with a password, both a Silo password and a directory (LDAP)
password. OIDC and network sign-in are exempt, because the provider decides how
it verifies the person. App keys, approved device sign-ins, the demo account and
first-run setup are exempt too: none of them starts from a password typed at
sign-in. Owner and break-glass accounts have no exception.

## One gate, and a trigger behind it

- `gatePasswordSignIn` decides, under the account row lock, whether a right
  password opens a session or gets a challenge.
- Every login session states how it was opened (`auth.SignInProof`, stored in
  `auth_sessions.sign_in_evidence`). There is no default, so a new way in does
  not compile until it names one.
- The trigger `auth_sessions_require_second_factor` refuses a session for an
  enrolled account whose evidence is missing or only a password. A process from
  before this feature, or a path that skips the gate, therefore opens nothing.
- Clients that cannot answer a challenge, Jellyfin and Audiobookshelf apps
  included, are refused. They never get a session with a warning.

`auth_second_factor_accounts.enrolled` marks the account separately from its
factors. If the authenticator secret can no longer be read, or its row is lost,
the account stays closed to passwords instead of falling back to one step. An app
whose secret cannot be read is not offered: recovery codes still work, and the
account sees no app. With no recovery code left either, sign-in answers
`second_factor_unavailable`, and an administrator resets the account.

## Challenges

A challenge is stored as a hash, lives five minutes, and is bound to the
password in use, the directory identity and the account's factor generation. Any
factor change raises the generation. Completion locks the account, checks all of
it again, and only then judges the answer. The challenge is spent in the
transaction that opens the session, so two answers to one challenge open one
session. A wrong answer commits its count in the same place.

The lock order is the one in
[External sign-in](external-sign-in.md): account, identities, then challenges
and sessions.

## Apps that sign in through the browser

Apps released before two-step sign-in cannot answer a challenge, but they can
already sign in with an OAuth provider in the system browser. The server therefore
offers its own sign-in page as such a provider
([wire contract](../auth-api.md#signing-an-app-in-on-the-servers-page)). It is a
separate branch of the native flow in `internal/auth/app_sign_in.go`, not a plugin.
It reuses the start checks, parking, PKCE, the `iss` rules and code redemption of
[External sign-in](external-sign-in.md#native-apps).

- A flow belongs to one browser. Its cookie is set by the start, so a link to
  someone else's open page does nothing, and nobody can be led to finish a sign-in
  that another person's app started.
- The page names the server and says that an app is asking. A browser that is
  already signed in is asked before its account is used, and an account with
  two-step sign-in needs a new code every time.
- The page opens no session. It stores what was proved with the one-time code: the
  password mark, the factor generation, the evidence and, after continuing, the
  browser's session. Redemption locks the account and checks all of it again before
  the app's session opens. The code alone is worth nothing without the app's PKCE
  verifier.
- The app's session states the evidence of what happened on the page. Continuing
  copies the browser session's evidence, so a provider sign-in stays a provider
  sign-in even when a code was asked for. Sessions without evidence are refused.
- A challenge from the page answers only there (`purpose`), so it cannot be moved
  to an ordinary login or back.

The entry is listed only once an account on the server has two-step sign-in.
Otherwise every app would show a second button that does the same as its password
form.

## Limits on guessing

Someone who knows the password could otherwise ask for a new challenge after
every few guesses. Wrong codes are therefore counted per account in Postgres,
across challenges, nodes and restarts. Neither a right nor a changed password
clears the count. Recovery codes have their own count, so guessing authenticator
codes cannot lock the person out of them.

One count for everyone would let that person lock the owner out. As for
[passwords](../auth-api.md#sign-in-attempts-per-name), an address the account
used before therefore counts apart. There are three groups, each for the whole
account and each with both counts: its sessions, sign-ins from its known
addresses, and all others. An address is known for 30 days after the second step
last succeeded there (`auth_second_factor_addresses`, the newest 20). The daily
`database_maintenance` task deletes older ones. A public IPv6 address is known by
its /64, as the password limits count it (`clientip.SourceKey`), because devices
change their address within it. Open challenges
are bounded for known addresses and for all others separately, so a flood of
sign-ins from elsewhere does not push out the one the owner is answering.

A right password that waits for its second step still counts as a match for
[the name's sign-in attempts](../auth-api.md#sign-in-attempts-per-name), so
abandoning the second step does not lock the name.

An accepted authenticator time step is stored, and only a later one is accepted
after it. A code seen in transit cannot be used again.

## Turning it on ends what came before

Someone who already got in would otherwise stay in. The transaction that confirms
the first app therefore also ends every other sign-in, app key, link and code of
the account (`endSignInsTx`). Only the confirming session stays; it loses its app
key binding, so revoking the key does not end it. A failure at any write leaves
the account as it was. After the commit, the hook a password change uses drops
the ended sessions from the memory of every node.

API keys are the exception. They run automations whose owner is not watching, so
the person chooses which to delete.

The order extends the one above: account, identities, app keys, sessions in id
order, device sign-in requests, then links and codes. API keys go before the
identities.

## The fresh step

A stolen session must not become lasting access. `auth.RequireFreshSecondFactor`
is the rule for actions that hand out or change access, and it runs inside the
service and transaction that make the change, so every surface gets it. Its one
exception is approving a [nearby device](../auth-api.md#approving-a-nearby-device),
which takes an older step (`requireSecondFactorForNearby`). The list
is in [Authentication API](../auth-api.md#actions-that-need-a-recent-second-step).

It judges the acting account, the request's account, and an administrator acting
as another account. The authentication middleware puts the request's claims in the
context. A caller without them, such as an Audiobookshelf admin route, has no
session to prove a step in and is refused if the account uses two-step sign-in, so
a path that forgets the claims fails closed.

Another account's email address counts as access, because its password reset links go
there. An account's own address does not. Enrolling app keys counts too: a device key
opens sessions without a password or a code.

Administrator accounts are access too. Creating one, promoting an account, and
sending or resending an administrator's invitation ask for the step; accepting the
invitation does not.

The session's own changes to its two-step sign-in take a fresh step in place of a
new code. A person who signed in with their last recovery code has no other proof
left to set up a new app with. The password is still asked for.

The callback of a browser linking flow has no claims. It is trusted because the
flow could only start with a fresh step, for the account as it was then. Every step
of a flow carries the generation of the account's factors from when its ticket was
issued, and the link compares it after locking the account. Turning two-step sign-in
on also deletes the flows it can see, but not one a callback has already consumed.

`auth_sessions.second_factor_at` holds the time. Only a completed two-step sign-in,
a confirmed app, `verifySecondFactor` and a code given on the page that signs an app
in write it, so no session inherits it from the session that approved it.
`auth_sessions.second_factor_generation` is written with it and holds the generation of the
account's factors at that moment. Only the approval of a
[nearby device](../auth-api.md#approving-a-nearby-device) reads it: that approval accepts an
old step, but not even a recent one given for factors that have changed since.

## Deploying and rolling back

Upgrade every node before anyone sets up two-step sign-in. A node of the previous
release refuses the sign-in of an enrolled account (the trigger above) but does not
ask for the fresh step.

Rolling the migration back removes the factors, and an enrolled account would then
sign in with its password alone. The rollback is therefore refused while any account
is enrolled:

1. Have each account turn two-step sign-in off, or reset it with
   `silo auth second-factor reset -user <name>`.
2. Roll the migration back with `make migrate-down-to`.
3. Start the older release.

Starting the older release without step 2 is safe for passwords: the trigger stays
and refuses enrolled accounts.

## Ways back in

A password reset or a sign-in link sets a password and opens nothing for an
enrolled account. An administrator can reset another account's two-step sign-in
under the Owner rules, never their own, since that would skip the proof. The
server's command line resets any account and decrypts nothing, so it also works
after the encryption key is lost.

## Backups

A restore never opens an enrolled account on its password alone. An account
that is still on the live server keeps its live state, and any other gets the
backup's. An authenticator app this server cannot read is dropped, and the
recovery codes stay: an unused one signs in and then sets up a new app. See
[Backups](backups.md#two-step-sign-in-on-a-full-restore).
Recovery code hashes leave the account id out, so they still work when a
restore set brings the account back under a new id.
