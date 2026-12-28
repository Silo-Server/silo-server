# Proxy nodes

A proxy node (`MODE=proxy`) serves media to clients for the API servers:
direct play, remux, prepared downloads, subtitles, and the relay of what a
transcode node produces. Clients reach proxies directly; they never reach a
transcode node.

A proxy holds one credential: the node key issued to its row. It reads no
database and no Redis, holds no `SECRET_KEY` and no `auth.jwt_secret`, and
takes everything else from the API servers ("the core" below) over signed
requests. A stolen proxy host gives away that proxy's key and nothing else.

The design accepts short lags to stay simple: a revocation reaches a proxy
within about a second, an authorized `/stream/v3` decision is reused for two
seconds, and a credential a proxy already holds lapses on its own within
half a minute. Nothing here is meant to stop seconds of misuse; it is meant
to stop open access and misuse that lasts.

[Worker HTTP contracts](worker-http-protocol.md) describes a proxy's routes
and [transcode nodes](transcode-nodes.md) the node keys and signed requests
this document builds on. Paths are repository-relative.

## Proxy keys

A proxy's node key is the same credential a transcode node has: the same
`snk1_<node id>_<random>` format, stored in the same column
(`stream_nodes.node_key_ciphertext`), issued and replaced by the same route
(`POST /api/v2/admin/nodes/{id}/key`, the key button in Admin > Nodes).
[Node keys](transcode-nodes.md#node-keys) describes the format and storage.

The key is what the core signs its requests to the proxy with, what the
proxy signs its requests to the core with, and what the media paths in the
proxy's stream tokens are sealed under. There is no shared secret to fall
back to.

- **Core to proxy.** The core's keyring answers a proxy target with the key
  of the proxy registered at that URL and nothing else
  (`internal/nodepool/keyregistry.go`). The proxy verifies its admin routes
  (`/hw-capabilities`, `/status`, `/admin/*`) against
  the key it was started with alone (`internal/proxy/admin_auth.go`).
- **Proxy to core.** `nodecontrol.RequireNode` authenticates the caller by
  the key its row holds, and `RequireNodeType` reads the kind of node from
  the row, never from the request:

  | Routes under `/api/internal/nodes/` | Callers |
  |---|---|
  | `self/config`, `self/registration`, `self/report`, `self/logs` | transcode nodes and proxies |
  | `self/resolve`, `self/sources/open`, `sources`, `self/revoke-recipes`, `self/address`, `self/pairing`, `self/health-changed` | transcode nodes |
  | `self/proxy/*` ([proxy-only routes](#proxy-only-routes)) | proxies |

  A key of the other kind gets `403`.

### Rotation

Issuing a key to a proxy that has one replaces it, with no overlap: the
proxy holds the key it was started with until it is restarted with the new
one. Until then the core refuses its signed calls (`401`), its health says
`key_rejected`, and routing skips it. Replacing the key also ends the stream
tokens minted for the proxy, whose media paths are sealed under the old key:
viewers on that proxy start playback again. Replace a proxy's key while it
carries little playback.

### Health

A proxy's `/api/v1/health` carries two fields the core reads
(`nodepool.CheckNodeReport`): `node_key_auth` (it verifies with its own node
key; a proxy binary from before key-only proxies omits it) and
`key_rejected` (the core refuses its signed calls: a replaced key, a deleted
row, or a clock more than 30 seconds off). A proxy is unhealthy, and routing
skips it, with the reason `node_key_unsupported`, `key_rejected`, or
`node_key_unreadable` when the API server cannot decrypt its stored key (a
changed `SECRET_KEY`; issue it a new key).

### What a proxy key allows

A holder of a proxy's key can act as the core towards that proxy's admin
routes, and as that proxy towards the core: read its configuration, declare
its caps, post reports and logs under its id, and call the
[proxy-only routes](#proxy-only-routes) for sessions routed through that
proxy. It can sign connection receipts for that proxy's own host and verify
(not mint) the stream tokens minted for that proxy. It cannot call a
transcode node's routes, sign for another node, mint a stream token or a
relay proof, or get a relay permit without a client's token or a relay proof
for the session.

A proxy's registration is held to what a leaked key may do
(`keyedProxyDeclaration` in `internal/nodepool/declaration.go`):

- `public_url` (where clients are sent for the proxy's media) and `group`
  (whose placements it joins) are the administrator's alone. Ones a proxy
  sends are dropped before validation.
- `max_jobs` and `max_bandwidth_kbps` are applied only when they do not raise
  the row's cap (unset or `0` is unlimited): a key can make the planner send
  its proxy less, never more.
- A cap the row took is locked (`stream_nodes.env_managed`), as a transcode
  node's declared fields are: Admin > Nodes refuses to change it until the
  variable is removed from the proxy's environment, so the proxy's next
  registration never silently undoes an edit. `public_url` and `group` are
  never locked, and a cap the row did not take is not locked either.

A value the row did not take is counted in
`silo_node_registration_ignored_total{node,field}` and logged with the node
id and field names, at most once a minute per node.

**Disabling a proxy does not stop its key.** A disabled node keeps reporting
on and serving what it has and takes no new placements. To cut a leaked key
off, issue the proxy a new key or delete the row.

What a proxy host sees regardless of its key, the viewers' access tokens, is
under [known limits](#known-limits-and-residual-risk).

## Stream tokens

Whoever holds the shared `auth.jwt_secret` can mint any stream token, so the
secret stays on the core. `internal/streamtoken` has a second token format
that a proxy can check but not mint. The core mints it for every token a
client presents to a proxy and accepts both formats wherever a token comes
back to it. A token for media the API server serves itself is the HS256
token described in
[media paths in stream tokens](worker-http-protocol.md#media-paths-in-stream-tokens).

### Format

An Ed25519 token is a JWT with header
`{"alg":"EdDSA","kid":"<key id>","typ":"JWT"}`, signed with a private key
only the core holds. Its claims are the usual `Claims` with these rules:

- `renid` (`RoutingEgressNodeID`) must name the proxy. It is the only binding
  this format reads; download and probe tokens keep `pxnid` and add `renid`.
- `sid` and `method` must be set, `exp` is required and exclusive, `nbf` is
  honoured, and there is no clock leeway.
- The media path is sealed in `spath2`; an Ed25519 token never carries `path`
  or `spath`.

`spath2` is `base64url(nonce || AES-256-GCM ciphertext)` with a random
96-bit nonce. The key is HKDF-SHA256 over the egress proxy's node key, no
salt, info `silo/stream-token-media-path/v2`, 32 bytes. The additional data
is `"silo-stream-token-media-path-v2" 0x00`, then the kid, the session id
and the method (each as a big-endian uint64 length and its bytes), then the
proxy id as a big-endian uint64. So a path opens only with that proxy's node
key and only in a token with the same kid, session, method and proxy.

`streamtoken.NewProxyVerifier` accepts only `EdDSA` tokens from a usable key
in its set whose `renid` is the proxy's own id; the accepted algorithm is
pinned and never read from the header. `NewCoreVerifier` routes `EdDSA`
tokens to the same check and every other token to the HMAC verifier.

The public keys travel as a JWK set of at most 64 entries,
`{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"...","x":"...","not_after":<Unix seconds>}]}`,
in the proxy's [configuration document](#configuration). A key is retired
after its `not_after`; a token naming a retired key is refused.

### Signing keys

The core's Ed25519 keys are one `server_settings` row,
`auth.stream_signing_keys` (`internal/auth/stream_signing_keys.go`), shared
by every API server. It holds private keys, so it is sensitive (encrypted at
rest, left out of every admin settings read), machine-managed (the admin
settings routes refuse to write it), skipped by every configuration reader,
and replaced, never restored, by a backup restore.

An `integrated` or `api` server creates the row at startup when it is
missing, and applies the rotation steps that are due (`streamSigningKeeper`
in `cmd/silo/stream_signing.go`); a `frontend` server only reads it. Every
API server reads it at startup, every 30
seconds and when a change is announced, and signs only with keys it read within the
last 10 minutes. An API server from before this setting neither hides nor
protects the row, so all API servers are upgraded together
([upgrading](#upgrading-from-database-proxies)).

**Rotation** has two steps, so no token is signed with a key a verifier has
not seen: `silo stream-keys rotate` (`cmd/silo/stream_keys_command.go`, on a
host with `DATABASE_URL` and `SECRET_KEY`) adds a new key that does not sign
yet; 10 minutes later an API server makes it the signing key, and the key it
replaces stays accepted for 25 hours more, longer than any token lives.
Nothing rotates on a schedule. When a signing key is known to have leaked,
`silo stream-keys rotate -now` replaces every key at once: each API server
reads the new set within 30 seconds and each proxy at its next configuration
read, 30 seconds after that at most, so within about a minute every token
handed out before stops verifying, and viewers on proxies start playback
again.

### Which tokens are Ed25519

`auth.StreamTokens.SignForProxy(node, claims, ttl)` picks the format from
where the token is presented: Ed25519 for a proxy, HS256 when `node` is nil
and this server serves the media itself. A proxy's token is never HS256; a
failure to sign it is an error. The native URL builders and downloads then
fall back to the API server's own route with an HS256 token, and a
connection speed test measures the API server, the path playback then uses
(or answers `503 dependency_unavailable` when direct play is `proxy_only`,
since playback is then refused).

| Token | Format |
|---|---|
| Direct play, progressive remux, HLS manifest through a proxy | Ed25519 |
| Prepared download, bandwidth probe | Ed25519, `pxnid` kept, `renid` added |
| Jellyfin-compatible redirect, theme audio | Ed25519 |
| API-local stream and manifest URLs, connection receipts of the API host | HS256 |

The core verifies both formats wherever a token comes back
(`StreamTokens.Verify`): the native serve handlers, `artifact-missing`,
`relay-permits`, the API relay to a transcode node, and `resolve`.

## Control plane

The core's signed node routes `GET self/config`, `PUT self/registration`,
`POST self/report` and `POST self/logs` serve a proxy as they serve a
transcode node: the handlers take the node's id from `RequireNode`, read its
row, and act on the row's type.

### Configuration

A proxy's document has the shared sections a transcode node's has plus a
`proxy` section (`nodecontrol.ProxyConfig`):

```json
{
  "revision": "<sha256 of the rest of the document>",
  "node": {"id": 3, "name": "edge-3", "url": "http://edge-3:8090"},
  "drain_requested": false,
  "playback": {"ffmpeg_path": "", "transcode_dir": "", "...": "as for a transcode node"},
  "logging": {"level": "", "format": "", "quiet": "", "capture_level": ""},
  "proxy": {
    "trusted_proxies": "",
    "local_networks": "2001:db8:1::/48",
    "download": {"server_bandwidth_bps": 0, "user_bandwidth_bps": 0},
    "stream_token_keys": {"keys": [{"kty": "OKP", "crv": "Ed25519", "kid": "st1-…", "x": "…"}]}
  }
}
```

It carries every configuration value a proxy reads: its row id and name, the
FFmpeg path and transcode directory, the trusted reverse proxies, the
[local networks](../admin-api.md) (`local_networks`, absent when none are set
or the core predates the setting; an older proxy ignores it), the
download bandwidth caps, the log settings, and the public half of the
[signing keys](#signing-keys). It never carries `auth.jwt_secret`. The proxy
polls it every 30 seconds, so a key rotation reaches it without a restart. An
API server that holds no signing keys answers a proxy's read `503` rather than
a document without them, so the proxy keeps the document it has.

### Registration

A proxy declares, at startup and every minute, the caps its environment
names (`SILO_NODE_MAX_STREAMS`, `SILO_NODE_MAX_BANDWIDTH_KBPS`). The core
applies them under the rules of
[what a proxy key allows](#what-a-proxy-key-allows). A proxy's name and URL
are the administrator's and refused with `422`.

### Reports

A proxy's report (`POST self/report`) is fenced on `(boot_id, seq)` as a
transcode node's is, and carries what its session tracker holds
(`nodesessions.Tracker`, `ReportSnapshot`):

- **Sessions**: every session a request holds, a direct play for 60 seconds
  after a request that delivered media, and a relayed HLS session for 60
  seconds after its last request. The first report without a session makes
  the core delete its record. At shutdown the last report lists none.
- **Deliveries**: for each listed session, at most one media and one contact
  record every 20 seconds, with its age. The core writes them to the keys the
  idle sweep reads and only ever extends them. It writes only records of
  sessions the same report lists, and creating keys draws on a per-node
  budget, so a proxy cannot date sessions it does not list or fill Redis.
- **Telemetry** is ingested as publisher `node:<row id>`.

A report carries at most 2,000 sessions and 1 MiB; one that cannot carry
everything keeps the sessions served most recently and is marked truncated.

### Proxy-only routes

Six `POST` routes under `/api/internal/nodes/self/proxy/` are what a proxy
asks the core. The wire types are in `internal/nodecontrol/proxy_protocol.go`
and the proxy's calls in `proxy_client.go` (`nodecontrol.ProxyCore`).

| Route | Budget | Request and answer |
|---|---|---|
| `authorize` | authorize | Whether the viewer who sent `access_token` may play `playback_session_id` on the calling proxy. `200` with `allow` and either the grant (a recipe card, the login's `user_id` and `login_session_id`, `expires_at`, `digest`, `relay_proof`) or a `refusal` (`status`, `code`, `message`, `retry_after`). |
| `sync` | sync | The proxy lists the `sessions`, `transports` and `logins` it serves under, at most 2,000 of each; the answer names the `denied` ids and the `revoked_logins`. |
| `relay-permits` | viewer path | A credential to relay one `transport_id` or one `artifact_id` from a transcode node, for a `stream_token` or a `relay_proof`. |
| `artifact-missing` | background | The `download_token` of a download whose origin node lost the artifact. `204`. |
| `download-budget` | download budget | `user_id` and `bytes`; the answer gives the `bytes` reserved and `retry_after_ms`. |
| `download-transfers` | download budget | Take (`download_token`), renew (`transfer_id`) or release (`transfer_id` with `end`: `sent`, `whole`) a download limit slot for a `download_held_v1` transfer. The answer gives `transfer_id` and `hold_ms` (empty `transfer_id` when unlimited); over a limit, `409 concurrent_limit` or `period_limit` with `Retry-After`. |

Each budget is per proxy and per API server; past it the answer is `429`
(`internal/nodecontrol/limit.go`):

| Budget | Rate | Why its own |
|---|---|---|
| authorize | 200 a second, burst 600 | A `/stream/v3` request needs no credential to cost one call. Spending this budget refuses other header-authenticated requests on that proxy and nothing else. |
| sync | 100 a second, burst 200 | The sync is how a proxy learns that authority has ended. Nothing a viewer sends may refuse it. |
| viewer path | 200 a second, burst 600 | `relay-permits`, shared with a transcode node's `resolve` and `sources/open`. |
| download budget | 400 a second, burst 1200 | `download-budget` and `download-transfers`. A capped transfer leases about four times a second and a limited transfer takes, renews every 30 seconds and releases its slot, so 100 downloads on one proxy never refuse its relays. On a `429`, `download-budget` waits for `Retry-After` and asks again; `download-transfers` answers a starting client `503` or retries at the next 30-second renewal. |
| background | 20 a second, burst 60 | The artifact-miss report, with reports and logs. |

A route whose authority this server cannot build (no Postgres, Redis or key
registry) answers `501`. Two rules hold for every route: a `401` is only ever
about the proxy's own key (a refused viewer is a `200` with `allow: false`),
and a refused request carries a JSON reason (`403 invalid_token` or
`wrong_proxy`; `404 not_found`; `409 node_unavailable`, `concurrent_limit`, or
`period_limit`; `410 denied`). Any other failure is `503`.

## Grant authorization

A `/stream/v3` request carries no playback credential in its URL: the viewer
sends its `Authorization: Bearer` access token, and the playback session's
grant (the recipe the API wrote when it planned the route) says whether that
viewer may play it. A proxy holds neither the grants nor the login sessions,
so it asks the core, which decides in `proxyauth.Decide`
(`internal/proxyauth/decide.go`). The first refusal that applies wins:

| Order | Condition | Answer |
|---|---|---|
| 1 | no secret, or not a valid access token | `401 unauthorized` |
| 2 | the login session could not be checked | `503`, `Retry-After: 5` |
| 3 | the login session is revoked or expired | `401 unauthorized` |
| 4 | the grant store could not be read | `503`, `Retry-After: 1` |
| 5 | no grant for the session | `404 playback_session_not_found` |
| 6 | the grant is another user's or another profile's | `403 forbidden` |
| 7 | a deny marker names the session or its transport | `410 playback_session_ended` |

The core also refuses a grant that does not egress through the calling proxy
(`proxyauth.BoundToProxy`), so one proxy is never handed the recipe of a
session planned through another. An allowed answer carries the grant, the
login, the access token's expiry, and a
`relay_proof`: an HMAC under a key derived from `auth.jwt_secret` stating the
proxy, session, transport, login and expiry, which the proxy presents for a
[relay permit](#relay-permits) in place of the stream token it cannot mint.

On the proxy, `corebackend.Grants`
(`internal/proxy/corebackend/grants.go`) keeps an allowed decision for two
seconds, never past the access token's expiry, keyed by a hash of the token
and the session id. Concurrent requests for one key share one call. A
refusal is not kept. At most 64 calls are in flight; past that, and whenever
the core cannot decide, the viewer is answered `503` with `Retry-After`.

## Revocation sync

A proxy learns that authority it serves under has ended by asking the core:
`corebackend.Revocations` (`internal/proxy/corebackend/revocations.go`)
calls `POST self/proxy/sync` once a second and lists

- the playback session and transport ids of open media responses and cached
  grants first, then of the tokens it served in the last two minutes, so the
  responses a revocation must cut go out in the first call on a busy proxy;
- the login sessions behind open `/stream/v3` responses and cached grants.

A cached grant is not listed for itself: it lives two seconds at most, so a
replanned session's next request asks for the current grant soon enough.

The core (`proxyauth.Sync`) keeps nothing between calls and answers from the
deny markers and the login sessions, read uncached: the `denied` ids and the
`revoked_logins`. A store that cannot be read fails the call; the core never
answers a guessed reconcile.

The proxy applies an answer at once: a denied id is refused from then on
(`410`) and its open responses are cut; a revoked login's open responses are
cut; both drop their cached grants.

A token route never waits for the core. A token whose session the proxy has
not heard denied is served, and the next sync lists it, so a revoked session
a proxy first sees is served for about a second at most.

### When the core cannot be reached

A reconcile that fails changes nothing: it never invents a revocation, and
open responses and tokens keep serving until one succeeds, however long that
takes. What needs the core stops: a cached grant lapses within two seconds
and the next `/stream/v3` request is `503`. A core that cannot be reached
must not end every viewer's playback, and a stream token is valid for at
most 24 hours whatever happens.
`silo_proxy_revocation_last_reconcile_timestamp_seconds` says how old a
proxy's knowledge is.

## Relay permits

A proxy holds no transcode node's key. A relay permit is the credential the
core gives it instead: it lets one proxy relay one transport or one download
artifact from one node, for at most 30 seconds, and nothing else on that
node. `internal/nodeauth` implements the scheme (`relay_permit.go`,
`relay_wrap.go`, `permit_signer.go`).

A permit (`nodeauth.RelayPermit`) names the proxy, the node, one transport
or artifact id, the operations and an expiry. The operations are the node's
relay routes, and the core mints the narrowest set:

| Operation | Route on the transcode node |
|---|---|
| `manifest` | `GET /transcode/{transport}/master.m3u8` |
| `segment` | `GET /transcode/{transport}/segment/{name}` |
| `segment_ack` | `POST /transcode/{transport}/segment/{name}/downloaded` |
| `remux` | `GET`, `HEAD /remux/{transport}` |
| `artifact` | `GET`, `HEAD /downloads/artifacts/{artifact}` |

On the wire a permit is `srp1.` and the base64url of its canonical JSON. Its
signing key is derived from the node's key and the permit bytes
(`HMAC-SHA256(HKDF-SHA256(node key, "silo/relay-permit/v1"), permit)`), so
only the core and the node can compute it and a changed permit has another
key. The core sends the signing key sealed (AES-256-GCM) under a key derived
from the calling proxy's node key, so only that proxy can use the permit.
The proxy signs each request with
`Authorization: Silo-Relay-HMAC-SHA256 p=<permit>,t=<unix seconds>,b=<body SHA-256>,sig=<HMAC>`
over the permit, time, method, path, query, body hash and the two headers a
relay sets (`nodeauth.SignRelay`).

### On the transcode node

The node accepts a permit on the five relay routes and its own key
everywhere (`requireBearerOrRelayPermit` in
`internal/transcodenode/relay_auth.go`). `nodeauth.VerifyRelay` checks the
signature before anything else, then that the permit is canonical and names
this node, its lifetime (30 seconds of leeway), the timestamp (30 seconds),
and that the method, path and id are ones the permit covers. A permit can
start, stop, prepare, delete or administer nothing. Every refusal is a plain
`401`.

### Issuing a permit

`nodecontrol.RelayPermits` (`internal/nodecontrol/relay_authority.go`) never
trusts an id or a node URL the proxy sends. What the proxy may relay comes
from one of three authorities:

| Request | Authority | Checked |
|---|---|---|
| `artifact_id` | the client's download token | it verifies, is a download token, names this proxy and that artifact |
| `transport_id` with `relay_proof` | the relay proof of an authorized grant | the proof names this proxy, session and transport; then, read again: no deny marker, the login is still active, and the grant still belongs to that user, egresses through this proxy and runs that transport |
| `transport_id` with `stream_token` | the client's stream token | it verifies, names this proxy and that transport, and no deny marker names the session or transport |

Deny markers are read uncached, and a store that cannot be read answers
`503`, never a permit.

The node is the one the core's records name: the token's or grant's node, or
for a store-backed HLS transport (a Jellyfin-compatible session) the node its
record in the recipe store names. `failed_nodes` are nodes the proxy says it
could not reach. When they include the transport's current node, a
store-backed transport is moved to another node first (up to 7 seconds);
anything else on a failed node is refused `409`. The core takes the proxy's
word: the request already carries the client's credential for that session,
and a move only restarts that transcode.

For a grant relay the answer also carries a `forward_token`: a short-lived
token under a key derived from the shared secret that only `resolve`
accepts, which the transcode node rebuilds a lost session from in place of
the client's stream token.

### On the proxy

`corebackend.Relay` (`internal/proxy/corebackend/relay.go`) keeps one
credential per target, shares one call to the core between concurrent
relays of a target, and replaces a credential in the background at half its
lifetime (every 5 seconds for a store-backed transport, so a move is
followed). A node's `401` drops the credential at most once in 10 seconds
per target. What the client gets when the core issues no permit:

| The core's answer | The client gets |
|---|---|
| `410 denied` | `410` |
| `404 not_found` | `404` |
| `403`, `409` | `502` |
| anything else | `503` with `Retry-After` |

### What a permit allows

A permit and its key allow the listed requests for one transport or artifact
on one node until it lapses, at most 60 seconds after the core minted it. It
is not revoked; a proxy stops asking for one as soon as its session is
denied. A leaked proxy key alone gets no permit: it needs a client's token
that names that proxy, or a relay proof.

## Probe receipts, artifact misses and download budget

### Probe receipts

A bandwidth probe served by a proxy answers with a connection receipt the
client sends back with its probe result. The proxy signs it with a key
derived from its node key, with header `kid: node:<id>`
(`corebackend.Receipts`). The core checks a receipt with a `kid` against
that proxy's own node key and nothing else, and requires it to name the same
host as its `kid`, so a proxy's key signs receipts for its own host only.

### Artifact misses

When the transcode node a download token names no longer has the artifact,
the proxy reports it to `self/proxy/artifact-missing` with the client's
download token as presented, once per token in 30 seconds. The core takes
the artifact from the verified token, never from the proxy, requires the
token to be bound to the calling proxy, and requeues the artifact.

### Download budget

The download caps (`download.server_bandwidth_mbps`,
`download.user_bandwidth_mbps`) are one budget for the whole deployment,
kept in the API servers' shared Redis buckets. A proxy has no Redis, so a
throttled transfer on a proxy pays for its bytes a lease at a time: it asks
`self/proxy/download-budget` for the account and up to 250 ms of the
strictest cap, the core charges the shared buckets exactly as one of its own
transfers does (`BandwidthManager.Reserve` in
`internal/downloads/budget_lease.go`) and answers the bytes and the wait
before they may be sent (`corebackend.Budget`).

When the core cannot be asked, the proxy paces that lease at its own caps
and leaves the core alone for a second, so during a core outage the total
across proxies can reach the sum of their caps. A core without Redis has no
shared budget: it answers `501`, and it keeps capped downloads on the API
server, which enforces the caps itself (`Service.proxyDeliveryAllowed` in
`internal/downloads/service.go`). Uncapped downloads still go through
proxies.

## Running a proxy

| Variable | |
|---|---|
| `MODE=proxy` | selects the proxy |
| `SILO_CORE_URL` | the API servers' URL as the proxy reaches them |
| `SILO_NODE_KEY` or `SILO_NODE_KEY_FILE` | the key issued to the proxy's row |
| `PORT` | its listen port, `8080` when unset |
| `SILO_CORE_SPKI_SHA256` | optional: pins the key of the core's self-signed LAN certificate, as on a transcode node; the proxy then uses TLS on the core URL's host and port and accepts only that key |
| `SILO_NODE_MAX_STREAMS`, `SILO_NODE_MAX_BANDWIDTH_KBPS` | optional: caps it declares, which can lower the row's and never raise them; a cap the row takes is locked in Admin > Nodes while the variable is set |

It also needs the media at the paths the core's recipes name, FFmpeg, and a
writable transcode directory. It needs no `DATABASE_URL`, `REDIS_URL` or
`SECRET_KEY`.

To set one up: create the proxy's row in Admin > Nodes with its URL, public
URL and group, issue its key there, and start the proxy with the key and the
core URL.

Use an `https` core URL, or pin the core's key with `SILO_CORE_SPKI_SHA256`,
unless the network between the proxy and the core is trusted: the proxy
sends viewers' access tokens to the core and reads media paths from its
answers. A plain-HTTP URL to another host without a pin starts with a
warning.

Startup (`runProxyNode` in `cmd/silo/proxy_node.go`):

1. Without a core URL or a node key the process stops with an error that
   names both. Variables from before key-only proxies (`DATABASE_URL`,
   `REDIS_URL`, `SECRET_KEY`, the node URL, name and register variables,
   `SILO_NODE_PUBLIC_URL`, `SILO_NODE_GROUP`) are ignored with one warning
   that names them.
2. It reads its configuration document, retrying while the core does not
   answer. A document without a `proxy` section means the key is not a
   proxy's, and the process stops.
3. It binds its port, then declares its caps, so a second process started
   with a live proxy's key and port stops after reading the configuration
   (one `GET self/config`) and before it declares or reports anything.
4. `corebackend.NewNode` assembles the server and starts its loops: the
   revocation sync, the reports, and the configuration poll. Its log is
   shipped to the core.

On `SIGTERM` the listener drains, the last deliveries are reported, and a
last report lists no session.

The proxy's signed `/status` adds `core`: the node id its key names,
`key_rejected`, how many stream token keys it holds, the grants it has
cached, and the last report's time and outcome.

`proxy.Server` reads everything it serves from through the interfaces in
`internal/proxy/backend.go`, and `internal/proxy/corebackend` answers them
from the core. `corebackend.NewNode` is the whole assembly; the cluster
harness in `internal/nodee2e` runs the same one.

## Upgrading from database proxies

Before this build a proxy read the API servers' Postgres and Redis and held
`SECRET_KEY` and the shared secret. That mode is gone, and nothing bridges
the two. **Upgrade every API server, every transcode node and every proxy
together.**

1. **Upgrade every API server.** Each one creates the stream signing keys
   at startup when they are missing. An API server from before them must not
   run beside the new ones: it would show the private keys in its settings
   reads.
2. **Upgrade every transcode node.** A node from before relay permits
   answers a proxy's relays `401`.
3. **Issue each proxy a key** in Admin > Nodes. The row keeps its id, URL,
   public URL and group.
4. **Start each proxy** with `MODE=proxy`, `SILO_CORE_URL` and
   `SILO_NODE_KEY` (or `SILO_NODE_KEY_FILE`), and remove `DATABASE_URL`,
   `REDIS_URL` and `SECRET_KEY` from its environment.

A proxy that declared its public URL or group to the database locked those
fields against the administrator. Its first registration with its key
releases those locks; the values stay, and are edited in Admin > Nodes from
then on. A cap it still declares stays locked while the variable is set.

The media URLs clients hold for a proxy stop working at the upgrade, and
viewers start playback again once.

## Known limits and residual risk

- **The viewer's access token reaches the proxy.** A `/stream/v3` request
  carries the viewer's own access token, which the proxy forwards to
  `authorize`. Whoever controls a proxy host sees the access tokens of the
  viewers who play through it and can call the core's API as those viewers
  until each token expires or its login is ended. Treat a proxy host as
  trusted with its viewers' sessions, and end those logins if one is
  compromised.
- **A revocation can lag.** About a second for a token route, up to two for
  a cached grant, and up to 60 seconds for a relay permit already issued.
  While the core cannot be reached nothing is revoked.
- **The download cap is per proxy while the core is away**
  ([download budget](#download-budget)). Without Redis, capped downloads
  stay on the API server.
- **Budgets are per API server.** A proxy that spreads its calls over
  several API servers gets each budget that many times.
- **Replacing a proxy's key ends its tokens**; clients need a new playback
  plan.
- **A disabled proxy's key still works.** Replace the key or delete the row.
- **A proxy can date a session it lists.** A delivery record is written for
  any session a proxy's report lists, which keeps that session from the idle
  sweep and authorizes no media.
- **A proxy's word moves a transcode.** `failed_nodes` restarts a
  store-backed transcode on another node for a session the proxy holds the
  client's credential for.
- **No provider plugins.** A proxy runs no plugin host, so no
  [network access](network-access.md) provider runs beside it.
- **No drain.** A proxy stops on `SIGTERM`; it does not wait for its
  sessions.
