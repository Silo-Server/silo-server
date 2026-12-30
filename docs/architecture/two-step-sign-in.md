# Two-step sign-in

An account can ask for a code from an authenticator app after its password. The
wire contract is in [Authentication API](../auth-api.md#two-step-sign-in). The
code is in `internal/auth/second_factor*.go`.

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
the account stays closed to passwords instead of falling back to one step.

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

## Limits on guessing

Someone who knows the password could otherwise ask for a new challenge after
every few guesses. Wrong codes are therefore counted per account in Postgres,
across challenges, nodes and restarts. A right password does not clear the
count. Recovery codes have their own count, so guessing authenticator codes
cannot lock the person out of them.

A right password that waits for its second step still counts as a match for
[the name's sign-in attempts](../auth-api.md#sign-in-attempts-per-name), so
abandoning the second step does not lock the name.

An accepted authenticator time step is stored, and only a later one is accepted
after it. A code seen in transit cannot be used again.

## Backups

A restore never opens an enrolled account on its password alone. An account
that is still on the live server keeps its live state, and any other gets the
backup's. See [Backups](backups.md#two-step-sign-in-on-a-full-restore).
Recovery code hashes leave the account id out, so they still work when a
restore set brings the account back under a new id.
