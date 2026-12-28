# Invitation API

These operations manage bearer-token invitations: emailed invitations bound
to one address, and link invitations whose invitee enters an address at accept. Ordinary signup
invite codes use the separate auth/signup contract. Administrator operations
require an acting administrator. Public capability, lookup and acceptance requests spend the
invitation rate-limit bucket. Capability responses use `Cache-Control: private, no-cache` and an `ETag`, and support conditional requests. Other responses use `Cache-Control: no-store`, including credentials
and claim links. No raw claim token is retained for response replay.

| Method | Path under `/api/v2` | Behavior |
| --- | --- | --- |
| GET | `/invitations/capabilities` | Public support and profile-store capability |
| POST | `/invitations/lookup` | Claim-screen details for an eligible token, sent in the body |
| POST | `/invitations/accept` | Atomically create the account; report login separately |
| GET | `/invitations/{token}` | Deprecated path form of the lookup |
| POST | `/invitations/{token}/accept` | Deprecated path form of acceptance |
| GET | `/admin/invitations/capabilities` | Administrator support and profile-store capability |
| GET | `/admin/invitations` | Bounded administrator history page |
| GET | `/admin/invitations/{id}` | Administrator metadata, without a claim token or digest |
| POST | `/admin/invitations` | Create and attempt delivery of a fresh invitation |
| POST | `/admin/invitations/{id}/resend` | Replace the exact pending/expired source with a new invitation |
| DELETE | `/admin/invitations/{id}` | Idempotently revoke that link; never delete an account |

A claim link is `/invite#{token}`: the token is the URL fragment, which a browser
never sends to the server or in a `Referer` header, so reverse proxies in front of
Silo do not log it. `lookupInvitationLink` and `acceptInvitationLink` take it as
`token` in the JSON body for the same reason. The path forms, `lookupInvitation`
and `acceptInvitation`, behave identically but put the token in the request line.
They are deprecated and send the `Deprecation` and `Link` headers; no `Sunset` is
declared. A link issued in
the old `/invite/{token}` form still opens.

The capability's `token_in_body` is true on a server that has the body forms. A
server that predates them omits the field, so a client reads an absent value as
false and uses the path forms there. It must not take a `404` from a body
operation to mean an older server: `404` is the answer for a dead link.

Capabilities use the shared `revision` and `state` head, plus `default_profile`
and `profileless`. `default_profile` reflects the actual selected provider's
transaction capability, including its notification wrapper. It is false for
SQLite; profileless acceptance remains available. Capability is not a live
storage health check. A claim lookup's `acceptance_available` is false when that
particular invitation requires an unsupported default profile. The route remains
present and a refused operation returns a typed capability problem. The
administrator capability adds `email_delivery`: whether email is configured, so
an invitation can be created with `delivery: "email"`. The public capability
does not disclose it.

Public lookup returns `email`, `email_required`, `note`, `inviter_name`,
`server_name`, `expires_at`, `show_tour`, and `acceptance_available`. An
invitation bound to no address, as one created with `delivery: "link"` is, has
`email_required: true` and an empty `email`; the claim screen asks for an
address. A link returned for manual delivery because email was not configured
stays bound to its address. `note` is the inviter's note, empty when none. Unknown, revoked, expired, and consumed
tokens return the same `404 not_found`. Real storage errors return a safe server
error rather than being disguised as missing tokens.

Acceptance takes `{password}`, plus `email` when the lookup reported
`email_required`, and returns **201** after the account and invitation commit.
Passwords follow the server's password policy (`getPasswordPolicy`; by default at
least eight characters and at most 72 UTF-8 bytes), and a refused one returns
`422 validation_failed` at `body.password`, with a
[code that names the rule](auth-api.md#account-passwords), without consuming the invitation. `email`
is ignored for an emailed invitation. For a link invitation, a missing or invalid
address returns `422 validation_failed` at `body.email`, and an address that
already has an account returns `409 conflict`. Neither consumes the invitation;
the invitee can correct the address and accept again.
Its body is `{status: "accepted", login_status, username, tokens?}`:

- `signed_in` includes the ordinary token pair and typed account.
- `sign_in_required` means acceptance committed but session issuance failed.
  Tokens are absent. Offer ordinary sign-in using the selected password; do not
  submit acceptance again or report that account creation failed.

A lost commit response remains uncertain. The invitation token is single-use;
it is not an idempotency key or a way to replay a lost credential response.

Administrator creation takes optional `delivery`, `email`, optional `role`
(default `user`), optional
string `access_group_id`, optional string-ID array `library_ids`, optional
`create_profile` and `show_tour` (both default true), and optional `note`.
Setting `show_tour` to false skips the current tour for the account's primary
profile, including when the profile is created after acceptance. Other
household profiles still get their own tour.
Omitted library IDs inherit access; `[]` is an explicit empty override. An ID
that names no library returns `422 validation_failed` at `body.library_ids`, and
deleting a library removes its ID from stored invitations. An
`access_group_id` that names no group returns `422 validation_failed` at
`body.access_group_id`. [Deleting a group](admin-users-api.md#access-groups) is
refused while a pending, unexpired invitation uses it. Otherwise, the delete
revokes the group's expired invitations, so they can no longer be resent
(`409 conflict`). Accepted and already revoked invitations only lose their group
reference. Omit optional members
instead of sending null. Explicit false must remain false.
Default-profile requests are refused before effects when unsupported. Only the
server Owner may create or resend an invitation with role `admin`; another
administrator receives `403 permission_denied`.

`delivery` chooses how the link reaches the invitee:

- `link`: create a link invitation to share. `email` must be omitted; nothing is
  emailed.
- `email`: `email` is required and the link is emailed. When email is not
  configured the request returns `409 capability_not_configured` and creates
  nothing.
- omitted: `email` is required; the link is emailed when email is configured and
  otherwise returned for manual delivery (`not_configured`).

Create and resend both return **201**, with `Location` pointing to the new
administrator metadata resource. The body contains `invitation`, `claim_url`,
and `delivery_status`:

- `sent`: the configured sender returned success; recipient delivery is not guaranteed.
- `not_configured`: no email was sent; offer manual delivery of the returned link.
- `not_requested`: a link invitation; nothing was emailed.
- `failed_or_unknown`: the invitation committed but SMTP failed or its result was
  uncertain. The new link is still active and the previous link is revoked.
  Offer the returned link and an explicit administrator decision; do not retry
  the POST automatically.

Invitation metadata carries `delivery`: `link`, `email_sent`,
`email_unconfirmed` (the send failed or its outcome is uncertain; the link
still works), or `unknown` for invitations created before delivery was recorded.
A pending link invitation has an empty `email`; once accepted, `email` is the
address the account took.

Resend takes an optional body with the same `delivery` choice:

- `link`: replace the link and email nothing. An emailed invitation keeps its
  address, so the invitee still signs up with it; only the emailed link stops
  working. The response reports `not_requested`.
- `email`: email the new link. Returns `409 capability_not_configured` when email
  is not configured and `422 validation_failed` at `body.delivery` for a link
  invitation, which has no address; neither replaces the invitation.
- omitted, or no body: a link invitation gets a new link and nothing is
  emailed; an invitation with an address is emailed when email is configured
  and otherwise returned for manual delivery (`not_configured`).

Claim URLs appear only in creation/replacement responses. Lists and metadata
reads contain neither the raw token, its digest, nor a reusable link. Clients
must keep the disclosed link out of durable query/mutation caches and clear it
when its result UI is dismissed or authority changes.

The administrator list uses `limit` (default 50, maximum 200) and an opaque
`cursor`. Responses contain `items` and required `page` metadata. Ordering is
`created_at DESC, id DESC`, retaining full database timestamp precision in the
cursor. The cursor binds the operation, acting account/profile and page size.
Load continuation explicitly; errors do not mean the retained rows are complete.
IDs are strings; timestamps use UTC millisecond instants. Metadata `library_ids`
is null for inherited access and an array, including an empty array, for an
explicit override.

Resend uses the exact source resource identity as a domain admission guard: an
accepted, revoked, or superseded source returns conflict and cannot revoke a newer
link. Revoke is naturally idempotent against its exact ID and returns **204** with
no body. Neither operation edits invitation access fields in place; there is no
editor ETag protocol for these immutable source choices. Any future configuration
edit must add a transactional configuration precondition.

All three POST operations are **non-retryable**, including authentication-refresh
replay. Revoke is naturally idempotent. See
[the storage invariants](architecture/invitations-onboarding.md) for transaction,
SQLite, expiry, login, and delivery boundaries.


## Signup invite codes

Signup invite codes are distinct from emailed invitations. Their administrator
operations are under `/api/v2/admin/invite-codes`:

| Method | Suffix | Result |
|---|---|---|
| GET | `/capabilities` | Availability, client-selected-code and access-group support |
| GET | (none) | Cursor-paged code metadata, including use count |
| POST | (none) | Create or resolve an existing code; `201` |
| PUT | `/{id}` | Assign label, maximum uses, enabled state, or access group; `204` |
| POST | `/{id}/top-up` | Add uses once; return current code |
| DELETE | `/{id}` | Delete the code; `204`, or `404` when absent |

All operations require acting-admin authority. Mutations retain the demo guard;
reads do not. IDs and
creator IDs are JSON strings. Lists take `limit` (1–200, default 50) and an opaque
`cursor`, ordered by ID descending. Cursors bind to the administrator account,
profile, and page size.

Creation requires `code` and positive `max_uses`; `label` is optional. The caller
chooses the code before sending. Retrying that code resolves to its existing row
when creator, label, maximum uses, and access group still match; it never
replenishes redeemed uses or enables a disabled code. Changed configuration
returns `409`. The web form generates a code once and retains it after an
uncertain response.

Updates accept optional non-null `label`, positive `max_uses`, and `enabled`, and
the nullable `access_group_id` described below.
Absolute assignments retain the existing last-writer-wins policy without
`If-Match`. Top-up accepts positive `additional_uses`; it adds to the maximum and
is non-retryable. After an uncertain response, inspect the current maximum before
trying again. The web disables automatic retries and authentication replay for
these mutations and exposes explicit continuation for additional list pages.

`access_group_id` names the access group an account created with the code joins, as
a string ID. It is `null` in responses, and `null` or omitted on creation, for the
server's default group. On update, omitting it keeps the group, `null` returns the
code to the default group, and an ID sets it. A change applies to the next signup;
existing accounts keep their group. An unknown group returns `422 validation_failed`
at `body.access_group_id`. Send the member only when `/capabilities` reports
`access_group_assignment: true`; earlier servers reject it.

A group that a code names cannot be deleted
([Access groups](admin-users-api.md#access-groups)).

During a rolling upgrade, a node still on the previous version redeems every code
into the default group. Assign groups to codes after every node is upgraded.

The signup request and response are unchanged.
There are no Apple, Android, or Jellyfin administrator invite-code consumers to
migrate.
