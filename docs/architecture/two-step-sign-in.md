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
across challenges, nodes and restarts. A right password does not clear the
count. Recovery codes have their own count, so guessing authenticator codes
cannot lock the person out of them.

A right password that waits for its second step still counts as a match for
[the name's sign-in attempts](../auth-api.md#sign-in-attempts-per-name), so
abandoning the second step does not lock the name.

An accepted authenticator time step is stored, and only a later one is accepted
after it. A code seen in transit cannot be used again.
