# Phone PIN entry

A TV at a PIN-locked profile's prompt can show a QR code beside its keypad. A
phone enters the PIN instead, and the TV opens the profile as if the PIN had
been typed on it. The operations are in
[auth-api.md](../auth-api.md#entering-a-pin-on-a-phone); the service is
`auth.PINRequestService`.

## Two names for a request

- **Code:** 32 random bytes as 43 characters of unpadded base64url. Whoever
  holds it may try the profile's PIN without signing in, so it exists only in
  the start answer and the QR code, whose link carries it in the fragment
  (`<base>/unlock#<code>`). The server stores its SHA-256. Clients send it in
  request bodies only and never announce it on the network.
- **Id:** a random UUID, not a secret. It works only with a login session of
  the account that started the request.

Unknown, replaced and ended codes give the same 404, also when the request
ends while a PIN is being checked. That answer doesn't say whether the PIN
matched. A server too busy to check a PIN answers 503 without looking at the
request again.

A photo of a live code is enough to lock the profile for five minutes with
wrong guesses. This is accepted: the page must work on a phone that isn't
signed in.

## Reaching the phone

- **QR code:** opens `/unlock` on the server. On a phone the page offers the Silo
  app with `silo://pin?server=<server_id>&url=<origin>&code=<code>`. Because
  every phone gets that offer, a phone app must handle the link no later than its
  platform's TV app shows the QR code.
- **Nearby TV:** a TV may announce the request on the local network with the
  service TV sign-in uses (`_silopair._tcp`, `_silopair-roku._tcp`), as `st=pin`,
  `srv=<server_id>` and `req=<id>`, never the code. A phone shows it only when the
  summary by id answers for one of its own accounts on that server, and submits
  the PIN by id.

## Lifetime

- `profile_pin_requests` holds one row per login session. A new start replaces
  it, which ends the old code and id at once.
- A request lives five minutes and is never extended. A TV whose prompt stays
  open starts another.
- `pending` becomes `approved`, `failed` or `canceled`. `expired` is computed,
  never stored.
- The `cleanup_device_logins` step deletes requests that expired more than an
  hour ago. Backups and user exports leave the table out.

## Checking a PIN

Both verify operations run the check `verifyProfilePIN` runs
(`ProfileHandler.CheckPIN`), with the household's attempt count, lock and
hashing queue. The order is:

1. Read the request. Unless it is pending and its profile's PIN is the one it
   was started for, answer 404 without hashing.
2. Count the attempt against the household's limit.
3. Take one of the request's five checks in Postgres. This bounds a request on
   every node, also without Redis.
4. Compare the PIN.
5. Settle in a transaction that holds the account and the starting session:
   recheck the profile's PIN revision, then approve, or fail the request once
   five checks have finished wrong. Checks can overlap, so a right PIN among the
   five counts even when a wrong one finishes first.

Every transition is one conditional update on the id, code hash, PIN revision,
state and expiry. Only the update that approves the request clears the
household's count.

Nothing is given back. A check that ends in 503 because the hashing queue is
busy has spent a household attempt and one of the request's five. One whose
request is replaced, canceled or otherwise ended meanwhile has spent the
household attempt too, whatever the PIN. If the server stops right after an
approval, the household's count may remain until it lapses.

A check lost to a 503, a dropped connection or a stopped node never finishes
wrong. A request that has used all five checks, with one lost this way, reads
`failed` 30 seconds after the last check began. From then on a check that still
finishes can't approve it.

## Collecting the token

The verify answers never carry a token. The TV polls, and an approved request
answers with a [profile verification token](profile-verification-tokens.md)
for the TV's login session. The poll locks the account, the session and the
request, in that order, and rechecks the profile's PIN revision before
minting. Nothing token-like is stored; the TV may poll again after a lost
answer until the request expires.

An approved request keeps answering with a token until then, so a TV cancels it
after collecting the token, and cancels on every other way out of the prompt.

Revoking the TV's session or disabling the account leaves no token to collect.
So does changing or removing the PIN, or deleting the profile: the TV's next
poll of a pending or approved request answers `failed`, so it can start another,
while the code answers 404. Profiles in the per-user SQLite store can't be read
inside the transaction. The token's own PIN revision covers a change that lands
in between.

## Who may use it

The signed-in operations accept the account's own login sessions, including
those opened by device sign-in. API keys, impersonation, remote-playback
sessions and sessions another app's key opened are refused. The public verify
takes the account and profile from the request alone and ignores credentials
sent with it.

Lookup and public verify are limited per client address, starts per account.
