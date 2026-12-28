# Autoscan delivery API

`POST /api/v2/autoscan/webhooks/{token}` accepts the existing provider JSON
envelope. The token is a source delivery capability; an ambient account login
is neither required nor used as proof. Unknown tokens return `404` without
reading provider bytes. Tokens, request URLs and payloads must not be logged.

The shared application method resolves the source token before reading at most
256 KiB and calls the existing provider parser and autoscan ingest service.
The declared request schema is attached after Huma input registration so its
decoder does not read or re-encode provider bytes before token resolution.
HTTP request compression and non-JSON media types are refused. When configured,
the `autoscan_webhook` per-endpoint rate-limit bucket applies,
including the per-connection cap for forwarded clients described in
[Sign-in rate limits](auth-api.md#sign-in-rate-limits); rate-limit problems retain
`Retry-After`.

That budget only refuses unknown tokens. Every delivery spends it, but once it is
spent a delivery whose token resolves to a source is still accepted, and only the
rest get `429`. Sonarr and Radarr do not retry a refused delivery, so refusing a
real one would lose the change until the next library scan; the budget exists to
slow guesses at tokens, and a sender with a real token often shares its address
with whatever spent it, or imports more files at once than the budget holds. The
token is looked up only for a request over the budget. Those lookups spend a
budget of their own per client address, ten times the endpoint's, so one client
sending unknown tokens cannot use up the lookups of the senders it shares a
reverse proxy with. A client address taken from forwarding headers also spends a
cap on the connection's own address, a hundred times the endpoint's, so rotating
the headers cannot multiply the lookups. A real delivery is refused only once its
own client, or its connection, has spent that lookup budget. The per-address
request budget and the server-wide budget still apply to every delivery.

Accepted requests return `202` with `{"status":"accepted"}`. Test events and
unsupported event types return the same acceptance without enqueuing work.

While Autoscan or the source is off, nothing is enqueued. A provider Test event
returns `409` `capability_disabled`, so the Test button in Sonarr or Radarr says
whether imports are taken; both also run that test when a connection is saved. A
real delivery still returns `202`. Neither app resends a refused delivery, and
after repeated failures both stop sending to the connection for up to an hour,
which would lose imports made after Autoscan is turned back on.

Actionable deliveries are durably accepted through the existing ingest service
before `202`. Pending processing is retried by that service. A failure to durably accept returns `500`; this
transport does not create another scheduler or claim a new durable job receipt.

The endpoint's `last_received_at` (the admin source view's
`webhook_last_received_at`, shown as "Last delivery") records what the
source took while both it and Autoscan were enabled, provider Test events
included. Anything that arrives while either is off leaves the timestamp
unchanged.
A delivery with paths is stamped by the same statement that durably accepts it,
using the database clock, so one answered with `500` does not update it, and an
error recorded while processing it is always newer than its stamp.

The operation is `non_retryable`: a lost response leaves admission uncertain,
and repeated delivery is not guaranteed to reproduce the same result forever.
The service's internal processing retry is separate from caller replay.

`GET /api/v2/autoscan/capabilities` returns an opaque `revision` and state
`available` when the ingress service exists, otherwise `not_configured`. It does not reveal
source configuration, delivery tokens or whether a particular source is enabled.

The retired `/api/v1/autoscan/webhooks/{token}` answers the `/api/v1` retirement
`410 Gone` without resolving the token, and the request and activity logs redact
the token segment. Operations administration owns source-management UI and
callback URL projection, which emit the `/api/v2` URL. An external webhook
configuration that still names the retired URL needs an explicit update; the
server does not contact providers or modify their registered destinations. There is no first-party
native or Jellyfin delivery consumer.
