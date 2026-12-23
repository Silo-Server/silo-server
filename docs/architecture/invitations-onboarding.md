# Invitations and server-driven onboarding

Two complementary entry paths coexist: shareable multi-use `invite_codes`
("drop a code in Discord") and personal invitations — a single-use capability
token carrying the access decisions the admin made at send time. An emailed
invitation is bound to one email address; a link invitation, which the admin
shares themselves, has no address until the invitee enters one at accept. Invitations live in `internal/invitations`; the
first-run tour lives in `internal/onboarding`.

## Signup codes and access groups

`invite_codes.access_group_id` names the group an account created with the code
joins; NULL is the default group. `UserRepository.CreateInvited` reads it from the
update that spends the use and creates the account in the same transaction. The
code's row stays locked until commit, so a concurrent change of group applies to
the next signup.

The foreign key is `ON DELETE RESTRICT`. Clearing the column instead would send the
code's next signups to the default group, which may allow more. Both group deletes
in `internal/access` therefore refuse while any code names the group. Disabled and
used-up codes count, because they can be enabled or topped up again. The check reads
the codes without locking them, and the foreign key catches a code saved meanwhile;
both answer 409.

During a rolling upgrade, a node on the previous version does not read the column
and redeems a grouped code into the default group. Assign groups after every node is
upgraded.

A full restore carries a live code only where it grants no more than it does live
([Backups](backups.md)). It drops a code whose group is missing or wider in the
backup, or whose backup predates the column.

## Invitation model

One row per invitation in the `invitations` table. For an emailed invitation
the invitee chooses only a password; for a link invitation they also enter
their email address. Either way the address becomes their `username` (both
`users.username` and `users.email` are `citext` and globally unique, so the
address is a legal, unambiguous username). To make that natural on the apps,
`LocalProvider.Authenticate` falls back to `GetByEmail` when the username
lookup misses and the input parses as an email address
(`internal/auth/provider.go`).

**Joining through the Silo app.** Where app key sign-in and local password
sign-in are both on, the invite page also offers "Join with the Silo app"
(`docs/architecture/app-keys.md`, "App codes"). The page asks for a username
when the invitation has no address (an email is then optional), and
`POST /invitations/app-code` checks the invitation as accept does, reserves the
name and returns a ten-minute app code. Nothing else changes until the app
redeems the code: then one transaction claims the invitation through the same
claim accept uses, creates the account with no password and the invitation's
access, and enrolls the app's keys. An emailed invitation's account takes its
address as name and email, as with a password. The lookup's `password_join` and
`app_join` say which paths work, and the invitation email's wording fits both.

**No user row exists until accept.** A typo'd address cannot squat a username
or linger as a ghost account. An app code's reservation lasts ten minutes and
creates nothing; the account insert at redeem decides who gets a name. `Send` refuses addresses that already have an
account, checking both the email and username columns (the address is the
future username).

**Status is derived, not stored.** `pending | accepted | expired | revoked` is
computed from `accepted_at` / `revoked_at` / `expires_at` at read time
(`models.Invitation.Status`) — no status column to disagree with the
timestamps, no background expiry job. Revoked wins over accepted; accepted
wins over expired.

## Token model

Token handling mirrors the email-verification flow: 32 random bytes,
`base64.RawURLEncoding` as the fragment of the claim URL (`/invite#<token>`), SHA-256 hex
stored at rest as `token_hash`. The raw token exists in the sent email (or in
the create response when mail is unconfigured) and nowhere else — a database
dump yields no usable links. The fragment keeps the token out of every request
line and `Referer` header; [Link tokens](password-resets.md#link-tokens) has the rule.

- **Enumeration resistance.** The public lookup returns the same not-found
  result for unknown, expired, revoked, and accepted tokens; the public
  endpoints sit behind the auth-endpoint rate limiter.
- **Privilege ceiling.** Creating or resending an invitation granting `admin`
  requires the server Owner, enforced in the service against the inviter's row
  in the database, not the request. Moving ownership revokes pending `admin`
  invitations, so a former Owner cannot keep a link that grants the role; the
  new Owner resends any it still wants.
- **Invitation binding unchanged.** Pre-bound `library_ids` and
  `access_group_id` are applied verbatim at accept and then feed the existing
  inherit/override policy resolver: the group supplies every field the
  account leaves unset, and a pre-bound library list is stored as an explicit
  account override. An invitation sets initial values; it is never a bypass.
  Admin accounts are never grouped, so an `admin` invitation with an
  `access_group_id` is rejected at send (`422`) rather than stored and then
  silently dropped at accept.
- **A group outlives its live invitations.** Deleting an access group is
  refused (`409`) while a live invitation uses it, and revokes the expired ones
  in the same transaction, so neither accept nor resend can fall back to the
  default group. Accepted and revoked rows only lose the reference. Create and
  resend lock the group row before any invitation row, the order the delete
  uses, so the two serialize without deadlocking.

## Lifecycle invariants

- **Link invitations.** A link invitation stores `email` NULL and
  `delivery='link'` (a check constraint allows NULL only then), so any number
  can be pending and none supersedes another. Accept validates the entered
  address, provisions the account with it, and writes it to the row in the same
  transaction. An address that already has an account fails the insert,
  rolls back, and leaves the token claimable for another address. Resending a
  link invitation mints a new link and sends nothing.
- **Replacing a link never changes the address.** Resend with
  `delivery=link` mints a new link for an emailed invitation without emailing
  it: the row keeps its address and is stored as `delivery='link'`, so the
  emailed link stops working and the account still takes the bound address.
- **Delivery is recorded.** `delivery` is `link`, `email_sent`, or
  `email_unconfirmed`, NULL for rows that predate it. An emailed invitation is
  stored as `email_unconfirmed` and moved to `email_sent` only after the sender
  returns success, so a crash or failed send never reads as delivered. An
  explicit email request with no mail sender configured creates nothing.
- **One live invitation per address.** A partial unique index
  (`invitations_one_pending_idx`, on `email` where neither accepted nor
  revoked) enforces it; `Repository.Create` revokes any live invitation for
  the address in the same transaction. Re-invite and resend therefore
  *supersede*: a forwarded copy of the old link stops working.
- **Accept commits account and claim together.** The invitation repository
  locks the token row and provisions the account and requested PostgreSQL
  profile through the same transaction. The final claim checks wall-clock
  expiry; expiry or any provisioning/claim failure rolls all three back.
  Revoke and replacement serialize on that row: if they win first, acceptance
  creates nothing; if acceptance wins first, later revocation does not delete
  the account. Resend accepts only the requested pending or expired source;
  it cannot revive revoked or accepted history or supersede a newer link from
  a stale request.
- **Profile storage must support the transaction.** Required default profiles
  use the PostgreSQL provider's transaction capability, preserved through the
  notification wrapper. A SQLite profile store cannot join that transaction:
  acceptance with `create_profile=true` fails before either store changes.
  `create_profile=false` remains supported. This restriction applies to emailed
  invitations; ordinary signup invite-code behavior is unchanged.
- **Login follows acceptance.** A session-issuance failure leaves the committed
  account and accepted invitation intact. The domain returns that account with
  `ErrSessionStart`; the invitee can use ordinary sign-in with the chosen
  password. A lost commit response is uncertain, not proof of rollback. Neither
  failure authorizes automatic replay or compensating account deletion.
- **Revoke is idempotent.** The administrator DELETE route revokes the link;
  physical history deletion is a separate repository operation.
- **Mail degrades loudly, not silently.** Claim links resolve their base from
  the server public URL;
  with neither set, creation fails. With no mail sender configured, the row is
  still created and the claim URL returned with `EmailSent` false so the admin
  copies the link instead of believing an email went out.
  SMTP runs after storage commits. A delivery error retains the new invitation
  and invalidates the old link; the domain returns the committed `SendResult`
  alongside the error. `EmailSent=false` with an error means failed or uncertain
  delivery, not proof that no message arrived. Repeating send/resend creates a
  new token and may send another email; there is no durable replay receipt or
  exactly-once delivery guarantee. The current legacy HTTP error response does
  not expose this partial result; a later transport must represent it explicitly.

## Accounts vs household profiles

Invitations create **login accounts** (`users` rows), not profiles. Several
household profiles share one account's `user_id`; a profile's `is_primary`
marks the household parent, which is distinct from the server-wide `admin`
role on the account. The invitation's `create_profile` flag controls whether
accept provisions a default profile (named from the email's local part) for
clients that do not render a household-setup step; profiles added afterwards
use the ordinary profiles API. A spouse who needs their own password is a
second invitation — a second account — not a profile. A profile's rating
ceiling and library restrictions layer *under* the account's invitation-bound
access; a profile can never see more than the account received.

## Server-driven onboarding tour

The first-run tour is a server-owned manifest (`internal/onboarding`) so all
three client platforms stay in sync without app-store releases. The flow
endpoint returns an ordered step list already filtered for **this server,
this surface, this profile**:

- **Feature gating.** Each optional step names a gate (requests, watch
  together, recommendations, notifications, calendar, Jellyfin compat)
  checked at request time, so admin toggles apply without a restart and a
  disabled feature never produces a step. A nil gate check means off.
- **Surface filtering.** Steps needing text input are dropped for TV;
  web-only steps (e.g. "install the apps") are dropped elsewhere. Child
  profiles never receive steps they cannot act on (requests).
- **Forward compatibility.** The manifest carries a contract `Version`;
  clients silently skip unknown step kinds, so new kinds are additive and an
  old client gets a shorter tour, not a broken one. Illustrations are
  client-side asset keys — the server never sends image URLs.
- **Real writes.** `setting_choice` steps declare a write target
  (`profile_field`, `setting`, or `device_setting`) so the tour writes through
  the existing profile/settings APIs rather than a parallel persistence path.

Completion state is per-profile and server-side, stored through the
`userstore.UserStore` interface, keyed `(profile_id, tour_id)` with
`last_step`, `completed_at`, `skipped_at`. Both backends implement it:
Postgres (the default, `user_profile_onboarding`) and the per-user SQLite
store (`internal/userdb`, `profile_onboarding`).
Completion and skips are monotonic (upserts `COALESCE`-keep existing
timestamps) and sync across devices: finishing the tour on the web means the
phone does not ask again. A materially different future
tour gets a new `TourID` so earlier completions do not hide it.

An invitation with `show_tour=false` records the current tour ID on the account
in the claim transaction. A profile may not exist yet. On the first state read
for the primary profile, the server saves a skip only if that tour has no
progress. An existing revision wins, including a concurrent first read.
Other profiles on the account start their own tours.

Web resumes the saved step if the current manifest still offers it.
An explicit replay starts at the beginning. The recommendations step and
the favorites picker share the recommendations gate. An empty favorites
list never reopens the picker on Home.
