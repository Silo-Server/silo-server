# Proxy nodes

A proxy node (`MODE=proxy`) serves media to clients for the API servers:
direct play, remux, prepared downloads, subtitles, and the relay of what a
transcode node produces. Clients reach proxies directly; they never reach a
transcode node.

By default a proxy is a full member of the deployment. It reads the API
servers' Postgres and Redis, holds `SECRET_KEY` and `auth.jwt_secret`,
verifies stream tokens itself, and loads the node credential registry so it
can sign its relays to transcode nodes. A proxy can instead run on a node key
of its own and nothing else, taking everything from the API servers over
signed requests; [modes](#modes) says how a proxy is started as one or the
other. [Worker HTTP contracts](worker-http-protocol.md) describes its routes,
[network access](network-access.md) the provider plugins that run beside a
database proxy, and [transcode nodes](transcode-nodes.md) the node keys and
signed requests this document builds on. Paths are repository-relative.

"The core" below means the API servers. A "database proxy" serves from the
database, a "key-only proxy" from its node key alone.

The sections build on each other: the [proxy keys](#proxy-keys) a proxy
signs with, the [stream tokens](#stream-tokens) it can verify but not mint,
the [control plane](#control-plane) routes it calls and their budgets, and
then what a key-only proxy asks the core for in place of the database:
[grant authorization](#grant-authorization), the
[revocation sync](#revocation-sync), [relay permits](#relay-permits), and
[probe receipts, artifact misses and the download budget](#probe-receipts-artifact-misses-and-download-budget).
[Modes](#modes) says how a proxy is started as one kind or the other,
[upgrade order](#upgrade-order) how a deployment moves to key-only proxies,
and [known limits](#known-limits-and-residual-risk) what the design leaves
open.

## Proxy keys

A proxy can be issued a node key of its own. It is the same credential a
transcode node has: the same `snk1_<node id>_<random>` format, stored in the
same column (`stream_nodes.node_key_ciphertext`), issued and rotated by the
same route (`POST /api/v2/admin/nodes/{id}/key`), and reported by the same
`key_issued` field. [Node keys](transcode-nodes.md#node-keys) describes the
format, storage and rotation.

A key is optional for a proxy. A proxy that has none behaves exactly as it did
before proxies took keys: the core signs for it with the shared
`auth.jwt_secret`, it verifies with that, and it cannot call the core's node
routes. Issuing a key changes who signs to the proxy, which core routes the
proxy can call, and what its health reports, as below.

### Core to proxy

The core's keyring (`registryKeyring.KeyFor` in
`internal/nodepool/keyregistry.go`) answers a proxy target with the proxy's own
key when its row holds one, and with the shared secret when it holds none.
Once a row holds a key, nothing signs for that proxy with the shared secret
again: a stored key that does not decrypt is `nodeauth.ErrNoNodeKey`, as for a
transcode node, and the request is not sent. There is no fallback, so a proxy
can stop depending on the shared secret without the core having to know. After
a `SECRET_KEY` change a proxy that had a key needs a new one, like a transcode
node ([secret encryption](secret-encryption.md)). A proxy's key never answers
for a transcode target, and a transcode node's address still wins a URL
collision.

The proxy verifies in `proxy.adminAuth` (`internal/proxy/admin_auth.go`),
behind its admin routes (`/hw-capabilities`, `/status`, `/admin/*`,
`/network-access/*`):

- It reads its own key from its copy of the credential registry, by its row
  id (`KeyRegistry.LoadedProxyKey`, which never reloads). No setting carries
  the key and no restart is needed.
- Its own key is a proxy row's key and nothing else. `LoadedProxyKey` answers
  nothing for a transcode node's row, and a proxy looks for its row among
  proxy rows only (`Watcher.nodeRowType` in `internal/nodeconfig/watcher.go`).
  A proxy finds its row by URL or by name, the name defaults to `proxy`, and
  every API server and proxy holds each transcode node's key; without both
  checks a proxy that landed on a transcode node's row would let all of them
  call its admin routes with that key.
- `nodeauth.MatchSignature` picks the key that made the signature, its own or
  the shared secret, and the request is then verified against that key alone
  (timestamp, then body). A request signed with one acceptable key is
  therefore never logged as a bad signature against the other.
- While the proxy holds the shared secret it keeps accepting it. API servers
  do not learn of a new key at the same moment, and an API server from before
  proxy keys never signs with one. This gives nothing away: a proxy that holds
  the shared secret can already be called by anyone else who holds it.
- The legacy `Bearer` credential is accepted for the shared secret only.
- A signed request that matches neither key may have been signed with a key
  issued since the proxy last loaded its own, by the API server that issued
  it. The proxy reloads its keys for that request (`ReloadProxyKey`) and
  checks once more before it answers `401`. Such a request is not
  authenticated, so these reloads have a bound of their own, one a second
  however many arrive, kept apart from the one-a-second bound on lookup
  misses: requests to a proxy's admin routes cannot delay the reload a relay
  waits for when it looks up a new transcode node.
- A proxy without the shared secret accepts its own key only.

### Rotation

Issuing a key to a proxy that has one replaces it, and there is no overlap:
the proxy accepts one key of its own, and the replaced key stops working there
as soon as the proxy has loaded the new one.

| Who | Uses the new key from |
|---|---|
| The API server that issued it | Before the route answers. |
| The proxy | That server's next request (the reload above), or `node_pool_changed`, or its 60-second reload. |
| Every other API server | `node_pool_changed`, normally well under a second. A server that misses the event keeps the replaced key until its 60-second reload: issuing a key changes no configuration revision, so the 5-second reconciliation does not notice it. |

Until an API server has the new key, the proxy answers its signed calls `401`:
capability reads, status, reloads, re-probes and network access commands from
that server fail, for at most 60 seconds. What the proxy serves to clients is
not signed with the node key and is not interrupted. The first key a proxy is
issued has no such gap, because a proxy that holds the shared secret still
accepts it from the servers that have not loaded the key.

### Proxy to core

`nodecontrol.RequireNode` admits a proxy that has a key: it authenticates the
caller by the key its row holds and says nothing about the kind of node. The
kind is checked by `nodecontrol.RequireNodeType`, which reads it from the
caller's row, never from the request:

| Routes under `/api/internal/nodes/` | Callers |
|---|---|
| `self/config`, `self/registration`, `self/report`, `self/logs` | transcode nodes and proxies |
| `self/resolve`, `self/sources/open`, `sources`, `self/revoke-recipes`, `self/address`, `self/pairing`, `self/health-changed` | transcode nodes |
| `self/proxy/authorize`, `self/proxy/sync`, `self/proxy/relay-permits`, `self/proxy/artifact-missing`, `self/proxy/download-budget` | proxies ([proxy-only routes](#proxy-only-routes)) |

A key of the other kind gets a plain-text `403`, logged at most once a minute
per node. A proxy without a key gets `401` everywhere, as before. In
`internal/api/router.go` every route under `self/` sits in one of the three
groups, so a new route is for both kinds only when it is put in that group on
purpose.

A proxy in [shadow mode](#shadow-mode) calls `self/config`,
`self/registration` and `self/report` and acts on none of their answers. A [key-only proxy](#running-a-key-only-proxy)
calls those and the proxy-only routes, and serves from what they answer
(`internal/proxy/corebackend`). A database proxy calls none.

### Health

A proxy's `/api/v1/health` carries two fields the core reads only when the
proxy's row holds a key:

- `node_key_auth`: the proxy verifies requests signed with its own key, which
  takes two things: it can read its key, and it knows which row is its own
  (`adminAuth.verifiesOwnKey`, the same condition the verifier looks a key up
  under). A proxy binary from before proxy keys omits it, and so does a
  current proxy that has not found its row, because it could not look a key
  up. The core issues a key on this field alone and signs with nothing else
  afterwards, so the field must never say more than the verifier can do.
- `key_rejected`: the core refuses the proxy's own signed calls. Only a proxy
  that depends on those calls reports it (`proxy.Server.SetKeyRejected`):
  a key-only proxy does. A proxy that still serves from the database must not,
  shadow mode included, or an API server too old to know proxy keys would
  take it out of service during an upgrade.

A proxy with a key that omits `node_key_auth` is unhealthy with the reason
`node_key_unsupported` (an older build, or a proxy that has not found its
row), and one that reports `key_rejected` with `key_rejected`. Neither field
changes anything for a proxy without a key.

A proxy whose stored key the API server cannot decrypt is unhealthy with
`node_key_unreadable` (`HealthReport.RefuseUnreadableKey`, asked of
`KeyRegistry.KeyUnreadable` by the sweep and by an administrator's check).
The proxy answers its health check all the same, but nothing can sign a
request to it and nothing falls back to the shared secret, so it must not
stay in routing. Issuing it a new key clears it.

Each reason is logged with its detail, and routing skips an unhealthy proxy.

### Rolling upgrade

A proxy binary from before proxy keys verifies with the shared secret only,
so it refuses every request the core signs once its row holds a key. Its
health check is unsigned and would stay green while capability reads and
reloads failed. Two things keep that from happening unnoticed:

- The issue route asks first. `NodeHandler.IssueAdminNodeKey` runs the proxy's
  health check and refuses with `409` (`nodepool.ErrProxyKeyUnsupported`) when
  the proxy answers without `node_key_auth`. That also refuses a current
  proxy that has not found its own row, which would fail the same way. A
  proxy that does not answer is not refused: a proxy that is to run on its key
  alone needs the key before it can start, so there is nothing to ask.
- The health check reports the rest. An older binary started later on a row
  that already holds a key is unhealthy with `node_key_unsupported`.

| API server | Proxy | Proxy row | Result |
|---|---|---|---|
| any | any | no key | Shared secret, as before. |
| current | current | key | The proxy's key. |
| older | current | key | The API server signs with the shared secret, which the proxy still accepts. |
| current | older | key | Refused at issue while the proxy runs; otherwise unhealthy, `node_key_unsupported`. |

The core does not fall back to the shared secret for a proxy that refuses its
key. A fallback would have to be decided per request from an unsigned health
answer, and a proxy that has given the shared secret up could not be told from
one that never learned its key.

No route takes a key off a row. Deleting the proxy's row and creating it
again removes the key; upgrading the proxy makes the key usable.

### What a proxy key allows

A holder of a proxy's key can act as the core towards that proxy's admin
routes (read its capabilities and status, make it reload, re-probe, and
connect or disconnect its network access providers) and as that proxy towards
the core's routes for both kinds: declare its own row's caps (lower only),
and post reports and logs under its own id. It also reaches the
[proxy-only routes](#proxy-only-routes) as that proxy: it can have the core
decide a viewer's `/stream/v3` request for a session routed through that
proxy (and so receive that session's recipe card), reconcile revocations,
report a missing download artifact named by a download token bound to that
proxy, lease download bytes, and ask for a [relay permit](#relay-permits)
for a session it serves, which names the transcode node the core chooses and
not one the proxy asks for. It can sign connection receipts for that proxy's
own host ([probe receipts](#probe-receipts)), and verify the Ed25519 stream
tokens minted for that proxy, whose sealed media paths it opens. It cannot call a
transcode node's routes, sign for another node, mint any stream token (an
Ed25519 one needs the core's private key, an HS256 one the shared secret),
or mint a [delivery proof](#delivery-proof) or relay proof (both derived from
the shared secret).

Declaring does not include `public_url`, the address clients are sent to
for that proxy's media, nor `group`, which decides whose placements the proxy
joins. Only an administrator sets either for a proxy (or, for a database-mode
proxy, its own declaration to the database). Both are dropped from a
registration signed with a proxy's key before it is validated: the row's
values stay, the other declared fields apply, and a malformed or empty value
refuses nothing. A declared `max_jobs` or `max_bandwidth_kbps` is applied
only when it does not raise the row's cap (unset or `0` is unlimited): a key
can make the planner send its proxy less, never more. A value the row did not
take (a `public_url` other than the row's, compared as `CanonicalNodeURL`
folds them, another `group`, or a higher cap) is counted in
`silo_node_registration_ignored_total{node,field}` and logged as a warning
naming the node id and the fields, never a value, at most once a minute per
node. So the key alone cannot point that proxy's clients, with the stream
tokens in their media URLs and the viewer's access token on the `/stream/v3`
routes, at another host, move the proxy into another group's rotation, or
raise what the planner gives it (`TestProxyRegistrationCannotRedirectOrLockOrigin`,
`TestSignedProxyDeclarationCannotMoveGroupOrRaiseCapsDB`).

Nor does a signed registration lock anything against the administrator. It
leaves a proxy row's `env_managed` exactly as it was (`nodepool`'s
`declaredWithNodeKey`, applied under the declaration's row lock): no lock is
added, so `updateAdminNode` never refuses a value a key declared, and none is
released, so a shadow-mode proxy, which declares to the database and over its
key, keeps the locks its database declaration holds
(`TestSignedDeclarationPreservesDatabaseOriginLockDB`); that declaration sets
and releases them as before. The administrator's value for a cap therefore
holds unless the proxy declares a lower one, which replaces it at the next
registration (within a minute); the host's operator can always ask for less
load, and the administrator decides when it gets more.

**Disabling a proxy does not stop its key.** `RequireNode` accepts a disabled
node's key, as it always has for transcode nodes (`nodecontrol/auth.go`): a
disabled node keeps reporting on and serving the streams it already has, and
takes no new placements. To cut a leaked key off, issue the proxy a new key
(`POST /api/v2/admin/nodes/{id}/key`, which replaces it) or delete the row.

**Moving a proxy's address or group to the administrator.** A lock has no
record of which route set it. A `public_url`, `group` or cap lock left by a
database-mode proxy, or by a signed registration from a core before these
rules, stays until a database declaration leaves the field out. To hand the
field to the administrator: remove its variable (`SILO_NODE_PUBLIC_URL`,
`SILO_NODE_GROUP`, `SILO_NODE_MAX_STREAMS`, `SILO_NODE_MAX_BANDWIDTH_KBPS`)
from the proxy's environment and restart it once in database or shadow mode,
so its database declaration releases the lock; then set the field in
Admin > Nodes (`updateAdminNode`). A proxy that no longer has database
credentials cannot release a lock itself; clear it on the core with `UPDATE
stream_nodes SET env_managed = array_remove(env_managed, '<field>') WHERE id =
<node id>` (or `env_managed = '{}'` for all of them), then set the value. Until
then `updateAdminNode` refuses a change to that field with field code
`managed_by_environment`.

What a proxy host sees regardless of its key, the viewers' access tokens,
is under [known limits](#known-limits-and-residual-risk).

While a proxy also holds the database credentials and `SECRET_KEY`, its key
isolates nothing: such a proxy can read every node's key and the shared
secret. A key separates a proxy from the rest of the deployment only once the
proxy holds no other credential, which is a
[key-only proxy](#running-a-key-only-proxy).

## Stream tokens

A proxy that holds the shared `auth.jwt_secret` can mint any stream token, so
the secret cannot leave the core's trust boundary. `internal/streamtoken`
therefore has a second token format that a proxy can check but not mint. The
core mints it only for a proxy that says it verifies it
([which tokens are Ed25519](#which-tokens-are-ed25519)) and accepts both
formats wherever a token comes back to it. Every other token is the HS256
token, exactly as described in
[media paths in stream tokens](worker-http-protocol.md#media-paths-in-stream-tokens).

Both formats sit behind `streamtoken.Signer` and `streamtoken.Verifier`.
`NewHMAC` wraps the shared-secret `Sign` and `Verify` unchanged.

### Format

An Ed25519 token is a JWT with header
`{"alg":"EdDSA","kid":"<key id>","typ":"JWT"}`, signed with an Ed25519
private key that only the core holds. A kid is 1 to 128 bytes of
`[A-Za-z0-9._:-]`; the signer, the verifiers and the key set apply the same
rule. The claims are the usual `Claims` with these rules:

- `renid` (`RoutingEgressNodeID`, the claim proxies already check against
  their own row id) must name a proxy. It is the only binding this format
  reads. The HS256 download and bandwidth-probe tokens carry their proxy in
  another claim, `pxnid` (`ProxyNodeID`, checked by
  `proxy.Server.verifyProxyBoundToken`), because they have no routing tuple;
  an Ed25519 token of any kind must carry `renid`, and its verifiers ignore
  `pxnid`.
- `sid` and `method` must be set: a token is bound to one session and one
  operation.
- `exp` is required and is exclusive: the token is refused from that second
  on. `nbf` is honoured when present. `iat` is not checked. There is no
  clock leeway.
- The media path is sealed in `spath2`. An Ed25519 token never carries `path`
  or `spath`, which only the shared secret opens.

The signer refuses claims that break these rules, and every verifier refuses
a token that does. The JWT segments are decoded strictly, so a signature has
one spelling.

`spath2` is `base64url(nonce || AES-256-GCM ciphertext)` with a random 96-bit
nonce. The key is HKDF-SHA256 over the egress proxy's node key, no salt, info
`silo/stream-token-media-path/v2`, 32 bytes; the label is distinct from the v1
path label and the node request labels. The additional data is
`"silo-stream-token-media-path-v2" 0x00`, then the kid, the session id and
the method (each as a big-endian uint64 length and its bytes), then the proxy
id as a big-endian uint64. So a path opens only with that proxy's node key
and only in a token with the same kid, session, method and proxy: another
proxy cannot read it, and it cannot be lifted into another session's or
operation's token.

### Keys and verifiers

The public keys are a `KeySet` of at most 64 entries: kid, key and an
optional `not_after`. A key is usable up to and including its `not_after`
second and retired after it; every token naming a retired key is refused,
even an unexpired one. A rotation adds the new key, signs with it, and keeps
the old key with a `not_after` no earlier than the end of the longest token
lifetime.

The JSON form is a JWK set of public keys only:
`{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"...","x":"...","not_after":<Unix seconds>}]}`.
The reader refuses input over 16 KiB, any other member (including a private
`d`), a repeated member, a duplicate kid, a key that is not 32 bytes in
strict base64url, and a `not_after` outside 1970 to 3000 (milliseconds, for
example). A sub-second `not_after` is written truncated to the second, so the
key retires early, never late.

- `NewProxyVerifier` accepts only `EdDSA` tokens from a usable key in its set
  whose `renid` is the proxy's own id, and opens `spath2` with its own node
  key. It refuses HS256, `alg: none`, HS256 keyed with the public key bytes
  and any other method: the accepted algorithm is pinned twice, in the
  parser and in the key lookup, never read from the header.
- `NewCoreVerifier` routes `EdDSA` tokens to the same Ed25519 check, opening
  `spath2` with the node key of the proxy the token names, and every other
  token to the HMAC verifier, which accepts only HMAC methods. The header only
  chooses which pinned verifier runs. The core verifier does not know who
  presented the token: a core route that checks a token a node sends must
  compare `renid` with that node's authenticated id itself.

A zero or nil verifier refuses every token.

### Signing keys

The core's Ed25519 keys are one `server_settings` row,
`auth.stream_signing_keys` (`internal/auth/stream_signing_keys.go`): a JSON
document of up to 8 keys, each with its kid, its 32-byte private seed, and
when it was created, started signing and stops being accepted. Every API
server of a deployment shares the row.

A kid is `st1-` and 128 random bits in lowercase hex. A stored set always has
exactly one signing key and at most one key waiting to sign; a set that does
not parse is an error and is never repaired or replaced.

The row holds private keys, so it is kept away from everything that handles
settings in bulk:

- It is in `serversettings.SensitiveSettingKeys`: encrypted at rest under
  `SECRET_KEY`, bound to its name, and left out of every admin settings read.
- It is in `machineManagedSettingKeys` (`internal/api/handlers/admin.go`):
  the admin settings routes answer a write, single or batch, with
  `<key> is managed internally` and write nothing, and a read by name is
  `404`. The one-time `silo.yaml` import maps a fixed set of fields and has
  none for it.
- No configuration reader loads it. `nodeconfig.Watcher`, which proxies run
  too, skips the row undecrypted (`notConfigSetting`), and the settings a node
  document is built from leave it out (`nodeConfigSettings`). Only the token
  service reads it, by name.
- A backup restore never brings it back: like `auth.jwt_secret` it is a
  rotated setting (`internal/backup/settings_secrets.go`), replaced by a
  fresh set, or deleted when the restore has no `SECRET_KEY`.

A proxy that reads the database holds `SECRET_KEY` and the database
credentials, so it could read the row like any other; it is inside the
core's trust boundary until it runs on its key alone.

**Creation.** The row does not exist until a proxy needs it. The primary's
`streamSigningKeeper` (`cmd/silo/stream_signing.go`) creates the first set
when the node credential registry holds a proxy with a key of its own
(`KeyRegistry.HasKeyedProxy`), with `SetIfAbsent` and a read of the winner, as
`EnsureJWTSecret` does, so servers that start together converge on one set. A
deployment whose proxies all work from the database never has the row.

An API server from before this setting neither hides the row from
administrators (it would show the seeds in `GET /admin/settings`) nor refuses
to overwrite it, and its backup restore does not treat it as a rotated
secret. So the primary creates it only when every live API replica protects
it: each current API host advertises `stream-signing-keys-v1` beside its
replica presence marker (`cache.APIReplicaPresence.Advertise`, the
`silo:api-replicas` census the direct-connection engine also uses, kept in
`silo:api-replicas:feature:stream-signing-keys-v1` with the same members and
expiry), and the keeper asks `AllAdvertise` first. While an older replica's
marker lives (until 90 seconds after it stopped) the keys are not created and
the primary warns once every 10 minutes how many API servers hold it back
(`TestStreamSigningKeysWaitForEveryAPIServer`). A process without Redis is
alone and is not held back. The guard covers creation only: once the row
exists, an API server from before it must not join the deployment again.

**Reading.** Every API server reads the row every 30 seconds, and two seconds
after a `settings_changed` announcement that names it or a
`node_pool_changed`, into `auth.StreamTokens`: one immutable reading with the
signer and the public set built once. A server signs an Ed25519 token only
with keys it read within the last 10 minutes
(`StreamSigningIssuanceGrace`); after that the mint fails until a read
succeeds. Verifying uses whatever was last read.

**Rotation** has two steps, so no token is ever signed with a key a verifier
has not seen:

1. `auth.BeginStreamSigningRotation` adds a new key that does not sign yet.
   It is in the public set at once, so every API server and, through its
   configuration document, every proxy learns it.
2. After 10 minutes (`StreamSigningPublishLead`) the primary's keeper makes
   it the signing key (`AdvanceStreamSigningKeys`). The key it replaces gets
   a `not_after` of the activation time plus the 10 minute issuance grace
   plus 25 hours (`StreamSigningOverlap`, an hour more than the longest token
   lifetime), so it is accepted for 25 hours after the last moment any server
   could have signed with it.

A replaced key is dropped from the row only once its `not_after` has passed.
A rotation that would need a ninth key while the other eight are still
accepted is refused (`ErrStreamSigningKeysFull`); a key that is still
accepted is never dropped to make room.

An operator starts a rotation from the server's command line, on a host with
the API servers' environment (`DATABASE_URL` and `SECRET_KEY`, from `-env`
or the environment): `silo stream-keys rotate`
(`cmd/silo/stream_keys_command.go`). It calls `BeginStreamSigningRotation`
against the shared database, says when the new key starts signing, and
reports a rotation already under way instead of starting another; the
primary's keeper does the rest, and no server needs a restart
(`TestStreamKeysCommandRotatesAndReplaces`). Nothing rotates on a schedule.

**A signing key that leaked.** Its holder can mint Ed25519 stream tokens a
proxy accepts until the key's `not_after`, though a token's media path must
still be sealed under that proxy's node key to name a file. Two remedies:

- `silo stream-keys rotate`, the ordinary rotation: the leaked key stops
  signing 10 minutes later, but stays accepted for 25 hours and 10 minutes
  more, so no viewer is interrupted. Use it when the leak is only suspected.
- `silo stream-keys rotate -now` (`auth.ReplaceStreamSigningKeys`): every
  stored key is replaced by one new key that signs at once, with no overlap.
  Each API server and proxy reads the new set within about 30 seconds; until
  then a token signed under one set fails on a proxy that holds the other,
  and every token handed out before stops verifying. Viewers on Ed25519
  tokens are interrupted once and start playback again. Use it when the key
  is known to be out.

The overlap is about the signing key only. The media path of an Ed25519 token
is sealed with the proxy's node key, so issuing a proxy a new node key
(`POST /api/v2/admin/nodes/{id}/key`) ends every token already minted for it,
whatever the signing keys are. If a proxy's node key leaked as well, issue
that proxy a new key too.

### Which tokens are Ed25519

`auth.StreamTokens` is the one place the core signs and verifies stream
tokens. `SignForProxy(node, claims, ttl)` picks the format from the proxy the
token is for (`MintsEd25519For`):

- the row is a proxy with an id,
- its stored capability report advertises `stream_token_ed25519_v1`
  (`playback.NodeAdvertisesTransportFeature`, which also refuses a report
  whose hash is not the one the proxy advertises now), and
- the registry holds a node key of that proxy's own (`KeyRegistry.ProxyKey`,
  which never answers with a transcode node's key).

All three give an Ed25519 token; anything else, a nil node included, gives
the HS256 token with its claims untouched. Only a key-only proxy advertises
the feature, and only while its verifier is installed, its document carries
at least one key and it knows its row (`proxy.Server.SetEd25519TokenVerifier`,
`TestProxyAdvertisesEd25519TokensOnlyWithTheVerifierAndKeys`). The readiness
is part of the proxy's capability cache key, and a changed proxy section of
its document rebuilds the snapshot at once
(`nodeconfig.Remote.OnProxyChange`), so the health hash moves and the core
refetches the report when the keys arrive. A database or shadow proxy
verifies with the shared secret and never advertises it, so its tokens stay
HS256.

The choice is about the proxy alone. Once it says Ed25519, a failure to sign
(no keys read, keys read too long ago, the proxy's key gone between the check
and the seal, claims with no session or method) is an error, never an HS256
token: a proxy that only verifies Ed25519 would refuse one anyway. The native
URL builders then fall back to the API server's own route.

An Ed25519 token gets `renid` set to the proxy's id. Claims that already name
another proxy in `renid` or `pxnid` are refused (`ErrStreamTokenBinding`). A
playback token (`Claims.AuthorizesPlaybackMedia`) also gets `dprf`, a
[delivery proof](#delivery-proof).

| Token | Minted in | Format for a keyed proxy |
|---|---|---|
| Direct play, progressive remux | `PlaybackHandler.identityStreamURLV3` | Ed25519 |
| HLS manifest through a proxy | `PlaybackHandler.buildProxyManifestURL` | Ed25519 |
| Prepared download | `DownloadHandler.redirectToProxy` | Ed25519, `pxnid` kept, `renid` added |
| Bandwidth probe | `PlaybackHandler.PlaybackProbeRedirect` | Ed25519, `pxnid` kept, `renid` added |
| Jellyfin-compatible redirect | `jellycompat.PlaybackHandler.buildProxyRedirectURL` | Ed25519 |
| Theme audio | `themedelivery.Router.publish` | Ed25519 |
| API-local stream and manifest URLs | `signSessionToken` | HS256 always |
| Connection receipts | `playback_receipt.go` | HS256 always |

A probe token now carries its reservation id (`probe-…`) as `sid` in both
formats, because an Ed25519 token must name a session; proxies ignore it on
an HS256 probe token.

The core verifies both formats (`StreamTokens.Verify`, a
`streamtoken.CoreVerifier`) at every place a token comes back:

- `verifiedStreamCard`, which the native serve handlers use to rebuild a
  session from the token a client presents (`PlaybackHandler`,
  `StreamHandler`, the transcode move in `playback_transcode_rehome.go`);
- `self/proxy/artifact-missing`, which verifies the download token a proxy
  reports (`Dependencies.downloadTokenVerifier`) and compares its proxy with
  the caller itself ([artifact misses](#artifact-misses));
- the API relay to a transcode node (`relayToTranscodeNode`), before it
  forwards the token;
- the stream reference a media request authenticates with
  (`SetStreamReferenceVerifier`);
- `nodecontrol` `resolve`, where a transcode node hands in the token a proxy
  relayed to it (`Options.StreamTokens`). The caller there is the transcode
  node, not the proxy the token names, so `renid` is not compared with the
  caller; `servesNode` still binds the recipe to the calling node.

An Ed25519 token is always a proxy's: its card names proxy egress, so the API
server's own media routes refuse to serve or rebuild from it, as they refuse
an HS256 token minted for a proxy.

A handler built without the service (as tests build them) signs and verifies
HS256 with its `JWTSecret`.

### Delivery proof

A delivery proof is the core's statement that one playback session was routed
through one proxy until an expiry (`internal/streamtoken/delivery_proof.go`).
It is `base64url(expiry || HMAC-SHA256(key, "silo-proxy-delivery-proof-v1"
0x00 || proxy id || session id length || session id || expiry))`, integers as
big-endian uint64 and the expiry in Unix seconds, 54 characters. The key is
HKDF-SHA256 over `auth.jwt_secret` with the info label
`silo/proxy-delivery-proof/v1`, used for nothing else. A proxy that works
from its own node key does not hold the shared secret and cannot make one.

`StreamTokens.DeliveryProof` and `VerifyDeliveryProof` mint and check it; the
verifier takes the proxy id the request was authenticated as. The core puts
one in the `dprf` claim of every Ed25519 playback token, for the token's
session id and lifetime, and one in every allowed `authorize` answer
(`delivery_proof`, [grant authorization](#on-the-core)), for the asked
session for 24 hours (`proxyauth.DeliveryProofTTL`, the playback session's
lifetime `playback.MaxTokenTTL`), not until the access token's expiry. Both
come from the same
`StreamTokens.DeliveryProof`, so the core's report route checks either the
same way ([delivery proofs](#delivery-proofs)). An HS256 token carries none.

A delivery proof is not a [relay proof](#relay-proofs): a delivery proof
says a session was routed through a proxy and is read back only from that
proxy's reports; a relay proof says the core authorized one grant relay and
is read back only by `relay-permits`. They use different HKDF labels and
never stand in for each other.

## Control plane

The core's signed node routes `GET self/config`, `PUT self/registration`,
`POST self/report` and `POST self/logs` serve a proxy as they serve a
transcode node: the handlers take the node's id from `RequireNode`, read its
row, and act on the row's type. Nothing here lets a proxy call a route before
`RequireNode` accepts its key. The transcode-only routes (`resolve`,
`sources/open`, source bytes, `revoke-recipes`, `address`, `pairing`,
`health-changed`) are not for proxies, and the
[proxy-only routes](#proxy-only-routes) are not for transcode nodes.

### Configuration

`nodecontrol.Server.nodeConfig` builds a document for a transcode or proxy row
and answers `404` for any other. A proxy's document has the same shared
sections a transcode node's has, built the same way (the server settings with
the row's acceleration and download overrides, which is also what the
database watcher, `nodeconfig.Watcher`, gives a proxy today), plus a `proxy`
section (`nodecontrol.ProxyConfig`, `internal/nodecontrol/proxy_config.go`):

```json
{
  "revision": "<sha256 of the rest of the document>",
  "node": {"id": 3, "name": "edge-3", "url": "http://edge-3:8090"},
  "drain_requested": false,
  "playback": {"ffmpeg_path": "", "transcode_dir": "", "...": "as for a transcode node"},
  "logging": {"level": "", "format": "", "quiet": "", "capture_level": ""},
  "proxy": {
    "trusted_proxies": "",
    "download": {"server_bandwidth_bps": 0, "user_bandwidth_bps": 0},
    "stream_token_keys": {"keys": [{"kty": "OKP", "crv": "Ed25519", "kid": "st1-…", "x": "…"}]}
  }
}
```

`stream_token_keys`, `grant_cache_ms` and `sync_ms` are `omitempty` and
absent unless set.

Between them these carry every configuration value proxy mode reads today:

| Proxy reads | From the document |
|---|---|
| Its row id and name (`Watcher.NodeRowID`) | `node` |
| FFmpeg path (fonts, theme audio, subtitles) | `playback.ffmpeg_path` |
| Transcode directory (artifact and segment paths) | `playback.transcode_dir` |
| Trusted reverse proxies (`clientIPResolverFromConfig`) | `proxy.trusted_proxies`, as stored; `""` is the built-in default |
| Download bandwidth caps (`Server.SetDownloadBandwidth`) | `proxy.download`, in bytes a second; `0` is unlimited |
| Log level, format, quiet filter, capture level | `logging` |

`NodeConfigBody.ApplyTo` writes the proxy section into the `config.Config`
fields the proxy's code reads (`ClientIP.TrustedProxies`,
`Download.ServerBandwidthBPS`, `Download.UserBandwidthBPS`), so a
`nodeconfig.Remote` built from a proxy's document gives the same values as
the watcher (`TestConfigServesAProxysDocument`). The document never carries
`auth.jwt_secret`. A field added to the `proxy` section must be `omitempty`,
so that a proxy's revision moves only when the field is set.

`stream_token_keys` is the public half of the core's
[signing keys](#signing-keys) as the token service last read them
(`Options.StreamTokenKeys`), in the JWK set form: the signing key, a key
published ahead of its activation, and each replaced key with its
`not_after`. Every proxy's document carries it once the deployment has keys,
whether or not that proxy verifies Ed25519 tokens, and none carries it
before, so a proxy that works from the database keeps the revision it had
until the first key exists. The set is encoded once before the document is
built; one that does not encode answers `503` instead of a document whose
revision is the hash of nothing. `ProxyConfig.TokenKeys` returns it to the
proxy. API servers that have read different versions of the row give
different revisions for up to 30 seconds after a rotation step.

`grant_cache_ms` and `sync_ms` are how long a proxy may reuse an authorized
`/stream/v3` grant and how often it reconciles with the core's revocations.
`ProxyConfig.GrantCacheMS` and `SyncMS` give a proxy the value to use: the
document's, where an explicit `0` for `grant_cache_ms` means every request
asks the core (strict mode), or 2000 and 1000 milliseconds
(`nodecontrol.DefaultGrantCacheMillis`, `DefaultSyncMillis`) when the
document does not say. No server setting feeds either field, so the core
sends neither and every key-only proxy runs on the defaults; the fields are
there so that a setting can be added without a new protocol version. The
core's `authorize` answers `cache_ms` from the same
`DefaultGrantCacheMillis`.

The section is omitted from a transcode node's document, so its bytes and
revision are what they were before proxies had documents
(`TestTranscodeDocumentRevisionIsPinned` pins two revisions).

### Registration

`nodecontrol.Registration` carries `public_url` and `max_bandwidth_kbps`, the
two proxy fields a transcode node does not have. The core applies a registration
with `nodepool.AdminConfigurationStore.Declare`, which checks it against the
row's type with the same `validateDeclaration` a proxy's own declaration to
the database (`cmd/silo/proxy_declaration.go`, `DeclareProxy`) goes through. A
proxy's database declaration may set `public_url`, `group`, `max_jobs` and
`max_bandwidth_kbps`, and locks what it sets; a registration over its key
ignores `public_url` and `group`, applies a cap only when it lowers the row's,
and locks nothing ([what a proxy key allows](#what-a-proxy-key-allows)). A proxy's name and URL
are its identity and are refused, as is any transcode field, with `422` naming
the field. A negative cap is refused the same way, and so is a `public_url`
from a transcode node, which has none.
`nodecontrol.RegistrationFrom` carries every field `nodedeclare.FromEnv` reads
for either type (`TestRegistrationCarriesEveryDeclarableField`).

### Reports

A proxy's report (`POST self/report`) is fenced on `(boot_id, seq)` exactly as
a transcode node's is.

- **Sessions** go through `nodesessions.IngestNodeSessions`, keyed
  `silo:sessions:n<row id>:<session id>` with the row's registered URL and
  name. A proxy that writes its own records (`nodesessions.Tracker`) keys them
  by the hash of `SILO_NODE_URL` and names that URL. Every reader of proxy
  sessions (`nodesessions.ListAll`, the admin node sessions view, telemetry
  parity) scans `silo:sessions:*` and reads the URL and name in the record, not
  the key, so both forms are read alike; the admin view filters by the row's
  URL, which the ingested records always carry. The two forms never coexist
  for one proxy: a proxy writes its own records or reports them, and the
  records of a mode it leaves expire within their 60-second TTL.
- **Stream ends** are ignored for a proxy, which runs no transcode.
- **Telemetry** is ingested as publisher `node:<row id>`.
- **Deliveries** (`deliveries`, `nodesessions.DeliveryRecord`): each record
  names a session, a kind (`media`, playback progress, or `contact`, any other
  playback response) and its age in milliseconds when the proxy built the
  report. `nodesessions.IngestDeliveries` writes each to the key
  `Tracker.RecordDelivery` writes (`silo:playback-progress:` or
  `silo:playback-contact:`, and the legacy `silo:playback-delivery:` for media)
  with the remaining lifetime `window - age`: an age below zero counts as zero,
  and a record older than its window writes nothing. `RecentDeliveries` dates a
  record by its remaining lifetime, so it reads the time the proxy served the
  client, on the core's Redis clock. A record is only ever extended, never
  shortened, so a report cannot make a session that another node served since
  look older, and resending a record is harmless. Unlike sessions, deliveries
  are not a complete set: a session a report leaves out keeps its records.
  Bound: 4,000 records per report (`MaxReportDeliveries`, `413` beyond); a
  report that cannot carry every session carries the records of the sessions
  it keeps and is marked truncated. Only a proxy's
  records are written: clients reach a transcode node's media through a relay,
  which accounts for the delivery itself, so a transcode node's are ignored.

  Two limits keep a proxy from dating sessions it does not serve or filling
  Redis (`nodecontrol.Server.ingestDeliveries`):

  - **Scope.** Only records of sessions the same report lists are written
    (`nodesessions.ScopeDeliveries`), the newest per session and kind, so a
    report writes at most two records for each of its 2,000 sessions. The
    proxy records a delivery only while its tracker holds, lingers or has
    recently touched that session, reports the session for as long, and lists
    a delivery only with its session, so an honest proxy's reports hold no
    record this drops. A session that ends with a record the core has not
    accepted yet (a remux, which ends with its request) stays in the reports
    until a report carrying that record is accepted; see
    [session reports](#session-reports).
  - **New keys.** Extending a key that exists is free, but creating one draws
    on a per-node budget on each API replica: 50 a second, bursts of 6,000
    (`nodeDeliveryKeyRate`, `nodeDeliveryKeyBurst`), enforced inside the
    ingest script (`nodesessions.IngestDeliveriesBudgeted`). A proxy creates
    keys only for a session's first media or contact record, so a busy proxy
    stays far below it, while a proxy that invents session ids leaves at most
    about 108,000 keys per replica alive.

  Dropped records are counted in
  `silo_node_report_deliveries_dropped_total{node, reason}` (`unlisted_session`,
  `over_budget`, `unassigned_session`) and logged at most once a minute per
  node and reason. A listed session is enough only on a core with no
  delivery proof verifier (one without the stream token service); with one,
  a record is written only when its session carries a delivery proof that
  names the reporting proxy (see [delivery proofs](#delivery-proofs)), so a
  keyed proxy that lists another proxy's session cannot keep it from the idle
  sweep.
- **Shadow reports** (`"shadow": true`): a proxy that still writes its own
  records to Redis can send what it would report. The core checks the report
  as it would a real one (bounds, session ids, telemetry, deliveries), fences
  it on its own key (`silo:nodereport:<id>:shadow`, so shadow and real reports
  of one node never refuse each other), and then discards it: the fence is the
  only thing it writes. Each one is counted in
  `silo_node_shadow_reports_total{node, outcome}` (`accepted`, `partial`,
  `invalid`, `conflict`).

  The core also works out what the same report would have lost as a real
  one, still without writing: whether it was truncated, the delivery records
  of sessions it does not list (`nodesessions.ScopeDeliveries`), and the
  records that would create a key past the node's delivery key budget
  (`nodesessions.PreviewDeliveriesBudgeted`, which only reads the keys'
  lifetimes). Shadow reports draw on a budget of their own on each API
  server, so they never spend the real one; and a proxy that still writes its
  own records has usually created the keys already, so the over-budget count
  understates what a proxy without Redis would meet. A report that would have
  lost anything is counted `partial`, its dropped records in
  `silo_node_shadow_report_deliveries_dropped_total{node, reason}`
  (`unlisted_session`, `over_budget`), and the core answers every shadow
  report `200` with a `nodecontrol.ShadowReportResult`
  (`{"truncated", "unlisted_deliveries", "over_budget_deliveries"}`, zero
  members omitted). The proxy reads an answer without a body as nothing
  lost (`nodecontrol.Client.PostShadowReport`).

Every core that accepts a proxy's key knows the `shadow` field, so a shadow
report is never ingested as a real one: `RequireNode` refuses a proxy's
signed request on any core that would not.

On the node, `nodecontrol.Reporter.SetSessionReports` supplies the sessions
and their delivery records together and is told which reports the core
accepted, and `Reporter.SetShadow` marks every report a shadow report.

### Session reports

What a proxy puts in a report comes from its session tracker
(`nodesessions.Tracker`), which the proxy's handlers use the same way whether
or not the proxy has Redis.

The tracker keeps every session it counts in memory, with the record of each:
a session an in-flight request holds, a direct play in the gap after a request
that delivered media (it lingers for 60 seconds), and a relayed HLS session
kept by `Touch` until 60 seconds after its last request. `ActiveCount`, the
proxy's `active_jobs`, is read from that. Behind the tracker is a record store
(`recordStore`, `internal/nodesessions/reporting.go`) with two
implementations:

- `redisStore`, from `NewTracker`, is the path a proxy with Redis has always
  had: each change of a session record is queued and one goroutine flushes the
  queue to `silo:sessions:<hash of the URL>:<session id>`, and each delivery
  record is written off the request path.
- `memoryStore`, from `NewReportingTracker`, is for a proxy without Redis. It
  keeps nothing of its own, since the tracker already holds every record, and
  a tracker built with it has no Redis client.

Sessions are counted, held, lingered and expired by the same code with either
store, so the two cannot drift apart.

`Tracker.ReportSnapshot` returns what one report carries, a
`nodesessions.SessionReport`: the session records and the delivery records of
those sessions, read under one lock, so a report never lists a delivery
without its session. It reads the tracker's memory, never the store, so it
also works on a tracker that writes to Redis: that is what a shadow report is
built from. `nodecontrol.Reporter.SetSessionReports` wires it into the
reporter, which calls `SessionReport.Acknowledge` when the core accepts the
report (`204`, or `200` for a shadow report), and not when the report fails or
is refused as not newer.

- **Sessions.** The report lists the record of every session the tracker
  counts. A lingering session is listed until its linger ends, and a session
  kept by `Touch` until 60 seconds after its last request or its last
  delivery; the first report without a session makes the core delete its
  record. A record the proxy wrote to Redis itself ends the same way, with one
  difference: the record of a session kept by `Touch` is refreshed with a full
  lifetime every 30 seconds, so it can outlive the count by up to 60 seconds
  after the last refresh, where a reported one is gone within a report of the
  count dropping.
- **Deliveries.** `Tracker.RecordDelivery` makes the records under the
  throttle it always had, with either store: at most one media record and one
  contact record per session every 20 seconds, a media record counting as
  contact too. A report lists a record with its age, only together with its
  session, and only until a report carrying it is acknowledged. One accepted
  report is enough, because the core keeps a record for 36 minutes and only
  ever extends it. A report that failed is not acknowledged, so the next one
  lists the same record with its new age, which dates the same delivery. A
  session that is being served therefore sends one record every 20 seconds,
  not one in every report.
- **Sessions that just ended.** A remux ends with its request, and the core
  writes a delivery record only for a session the same report lists. A record
  made after the proxy's previous report would then never be written, and the
  core would date the session's last media up to 20 seconds early. So a
  session that ends with a record no accepted report has carried stays in the
  reports, though no longer in `active_jobs`, until one does, normally for one
  report. It waits at most a minute (`departedFor`), and at most 1,000
  sessions wait at a time (`maxDeparted`). A session's last record is lost
  only when the core accepts no report from the proxy for that minute: a
  direct play and an HLS session have the same minute, since they stay counted
  for 60 seconds after their last request. The other way to close this gap,
  having the core also accept records for the sessions of the proxy's previous
  report, was not taken: a proxy that listed a record for a minute would still
  have every later copy dropped and counted against it, a record in a report
  that failed would still be lost, and the core would read the previous index
  on every report.
- **A response longer than 60 seconds.** An HLS request touches its session
  only when it starts. `RecordDelivery` touches a session kept by `Touch`
  again with every chunk it sends, with either store, so a segment that takes
  longer than 60 seconds to send keeps its session counted and reported while
  its bytes flow.
- **Refused session ids.** A record whose session id the core would refuse
  (empty, or over 256 bytes) is left out with its deliveries, because one
  refused record fails the whole report. The session still counts towards
  `active_jobs`. `ListAll` does not list a record without a session id either.
- **A report too large to send whole.** A report carries at most 2,000
  sessions and 1 MiB (`MaxReportSessions`, `MaxBodyBytes`); with stream
  telemetry the size bound is reached first. The tracker lists the sessions
  with a request in flight first, then the others by how recently the proxy
  served them (last request or delivery), and the start time only breaks ties:
  a session that started hours ago is as likely to be playing as a new one.
  The reporter keeps the first sessions that fit (`SessionReport.Limit`) with
  their delivery records only, and acknowledges only what it sent, so the
  records of a session it left out wait for a report that has room. Each such
  report is counted on the proxy in `silo_node_reports_truncated_total` and
  logged there at most once a minute; the core logs it too.

`Tracker.Snapshot` and `Tracker.DeliverySnapshot` return the two halves of a
`ReportSnapshot` separately. A report built from them cannot be acknowledged,
so it lists a record for as long as its session is listed and an ended
session for the whole minute. `Reporter.SetDeliveries` takes such a list and
leaves out any record whose session the report does not list.

`Tracker.Cleanup`, at shutdown, empties the tracker, so the proxy's last
report lists no session and the core deletes its records. It also drops the
delivery records, as it always has: one made after the last accepted report
is not sent.

A transcode node keeps its sessions in `nodesessions.LocalTracker`, which
holds only the sessions it is told to track. A proxy cannot use it: it needs
the request holds, the linger, the `Touch` expiry and the delivery throttle.

A tracker with `memoryStore` queues no writes and starts no goroutine for
them; its only work on the request path is the change in memory.

Read back, reported records mean what written ones do:
`TestReportedSessionsReadLikeTheRecordsATrackerWrites` and
`TestReportedDeliveriesReadLikeTheRecordsATrackerWrites` run one sequence of
requests through both kinds of tracker, write one's records to Redis and feed
the other's reports through `ScopeDeliveries`, `IngestNodeSessions` and
`IngestDeliveries` as the core does, and compare what `ListAll` and
`RecentDeliveries` read.

A key-only proxy is built with a reporting tracker and sends these reports
(`corebackend.NewNode`). Shadow mode builds its reports from `ReportSnapshot`
through `SetSessionReports`, on the proxy's Redis-backed tracker; see
[shadow mode](#shadow-mode).

### Logs

`POST self/logs` needs nothing proxy-specific: a proxy's batch is filed under
`<name>#<id>` (`nodecontrol.LogNodeID`) like a transcode node's.

### Proxy-only routes

Five `POST` routes under `/api/internal/nodes/self/proxy/` are what a proxy
without the database asks the core. They are mounted behind
`RequireNodeType(…, nodepool.NodeTypeProxy)`, so an unsigned request gets
`401` and a transcode node's key `403` before a rate limit or a handler runs.
The wire types are in `internal/nodecontrol/proxy_protocol.go`, the handlers
in `proxy_authorize.go`, `proxy_sync.go`, `proxy_relay.go` and `proxy_aux.go`,
and the proxy's calls in `proxy_client.go` (`nodecontrol.ProxyCore`, which
`*nodecontrol.Client` implements).

| Route | Budget | Request and answer |
|---|---|---|
| `authorize` | authorize | Whether the viewer who sent `access_token` may play `playback_session_id` on the calling proxy. `200` with `allow` and either the grant (a recipe card, the login's `user_id` and `login_session_id`, `expires_at`, `cache_ms`, `digest`, `relay_proof`, `delivery_proof`) or a `refusal` (`status`, `code`, `message`, `retry_after`). |
| `sync` | sync | The proxy lists the `sessions`, `transports`, `logins` and `grants` it serves under, at most 2,000 of each; the answer names the `denied` ids, the `revoked_logins` and the `stale_grants`. `413` over a bound. |
| `relay-permits` | viewer path | A credential to relay one `transport_id` or one `artifact_id` from a transcode node, for a `stream_token` or a `relay_proof`. The answer names `node_id` and `node_url`, the `permit`, the `wrapped_key`, an optional `forward_token`, `expires_at` and `valid_ms`. |
| `artifact-missing` | background | The `download_token` of a download whose origin node lost the artifact. `204`. |
| `download-budget` | viewer path | `requests` of `user_id` and `bytes`, at most 256; the answer has one grant each (`bytes`, `retry_after_ms`) and `valid_ms`. |

Each budget is per proxy and per API server, and a proxy that exceeds one
gets `429` with `Retry-After: 1` (`internal/nodecontrol/limit.go`):

| Budget | Middleware | Rate | Why its own |
|---|---|---|---|
| authorize | `LimitProxyAuthorize` | 200 a second, burst 600 | A `/stream/v3` request whose bearer the proxy holds no decision for costs one call, and such a request needs no credential: anyone who can reach the proxy can spend this budget. Spending it refuses other header-authenticated requests on that proxy and nothing else. |
| sync | `LimitProxySync` | 100 a second, burst 200 | The sync is how a proxy learns that authority has ended, and a token route's [first use](#first-use) waits for it. Nothing a viewer sends, and neither the proxy's reports and logs, may refuse it. |
| viewer path | `LimitNodePlayback` | 200 a second, burst 600 | `relay-permits` and `download-budget`, behind a credential the proxy has already checked; shared with a transcode node's `resolve` and `sources/open`. |
| background | `LimitNode` | 20 a second, burst 60 | The artifact-miss report, with reports and logs. |

`TestProxyAuthorizeFloodLeavesTheOtherRoutesTheirBudgets` spends the
authorize budget and then the sync budget, and requires every other route
answered each time; `TestProxyControlRoutesSitOnTheirBudgets` holds the
router to the table. A proxy keeps itself inside the sync budget: one
reconcile every `sync_ms` in as many calls as its lists need (50 at its bound
of 100,000 admitted ids), and first-use checks paced to 40 calls a second.

Each route has an authority in `nodecontrol.Options.Proxy`
(`nodecontrol.ProxyOptions`), which takes the calling proxy's id as
`RequireNode` verified it. `internal/api/proxy_control.go` gathers them from
one factory per route, in `internal/api/proxy_authority.go`, `proxy_sync.go`,
`proxy_relay.go` and `proxy_aux.go`. A factory returns nil when this server
lacks what its route reads, and the route is then mounted without an
authority and answers `501`, which a proxy treats as a core without the
route. `authorize` and `sync` are served on a core with Postgres and Redis
([grant authorization](#grant-authorization),
[revocation sync](#revocation-sync)), `artifact-missing` on a core with the
artifact manager, `download-budget` on any core with its configuration
([probe receipts, artifact misses and download budget](#probe-receipts-artifact-misses-and-download-budget)),
and `relay-permits` on a core with the node credential registry and the
transcode pool ([issuing a permit](#issuing-a-permit)).

Two rules about status codes hold for every route:

- **A `401` is only ever about the proxy's own key.** `nodecontrol.Client`
  takes one as its key being rejected. So a viewer the core refuses on
  `authorize`, even for a bad access token, is a `200` with `allow: false` and
  the status the proxy answers the viewer with. An authority that names `401`
  as its refusal of a request is answered `503` instead.
- **A refused request carries a reason.** `403` (`invalid_token`,
  `wrong_proxy`), `404` (`not_found`), `409` (`node_unavailable`) and `410`
  (`denied`) have a JSON body `{"reason": "…"}`, which the client returns as a
  `StatusError` with that reason. Any other failure of an authority is `503`
  with `Retry-After: 1`.

The handlers refuse a malformed request before its authority runs: an
`authorize` without a session id or token, a `relay-permits` that names both
targets or neither, or no token and no proof, an `artifact-missing` without a
token, a budget request with no items or an item of no bytes. An `authorize`
answer with `allow: false` is sent with the refusal alone, whatever else the
authority filled in.

A grant holds a whole recipe, which is longer than the 4 KiB of an answer a
plain `Client` post keeps. The proxy calls read up to 1 MiB and fail on a
longer answer instead of decoding a cut one
(`TestProxyControlClientReadsLargeGrant`).

Two transport features are named for these routes:
`stream_token_ed25519_v1`, a proxy that verifies Ed25519 stream tokens,
which a key-only proxy advertises
([which tokens are Ed25519](#which-tokens-are-ed25519)), and
`relay_permit_v1`, a transcode node that
accepts a relay permit, which a transcode node whose key names its row
advertises ([on the transcode node](#on-the-transcode-node)).

## Grant authorization

A `/stream/v3` request carries no playback credential in its URL: the viewer
sends the same `Authorization: Bearer` access token it sends the API, and the
proxy decides from the playback session's grant (the recipe the API wrote to
the proxy grant store when it planned the route) whether that viewer may
play it. A proxy that reads the database decides itself; a proxy that holds
only its key asks the core. Both run the same decision,
`proxyauth.Decide` (`internal/proxyauth/decide.go`), so the two kinds of
proxy answer every request alike (`TestKeyOnlyProxyDecidesLikeADatabaseProxy`
runs the whole table through both).

### The decision

The token must be an access token signed with the current `auth.jwt_secret`
(a granted app's key included); a refresh token, an API key (`sa_`) or a
token in the query is refused. The login session check (Postgres), the grant
read (Redis) and the deny lookup of the asked session run concurrently. The
first refusal that applies wins:

| Order | Condition | Answer |
|---|---|---|
| 1 | no secret, or not a valid access token | `401 unauthorized` |
| 2 | the login session could not be checked | `503 service_unavailable`, `Retry-After: 5` |
| 3 | the login session is revoked or expired | `401 unauthorized` |
| 4 | the grant store could not be read | `503 service_unavailable`, `Retry-After: 1` |
| 5 | no grant for the session | `404 playback_session_not_found` |
| 6 | the grant is another user's, or a remote-playback handoff asks for another profile's session | `403 forbidden` |
| 7 | a deny marker names the session, the grant's own session or its transport | `410 playback_session_ended` |

A `503` is never a `401`, so a client is not signed out by an outage. The
deny markers are the ones every serve path reads (`playback.StreamDeny`,
cached and failing open on a Redis error). Before this table existed a grant
store that could not be read was answered as a missing grant (`404`); both
kinds of proxy now answer it `503`.

After an allowed decision the proxy still checks the recipe against its own
row (`409 playback_route_unbound`, `503 routing_policy_unsatisfied`) and the
endpoint family, as before.

### On the core

`POST self/proxy/authorize` is served by `proxyauth.Core`, built in
`internal/api/proxy_authority.go` over the proxy grant store
(`noderecipe.NewProxyGrantStore`), the login sessions and this server's deny
markers. It answers a refused viewer with `200` and `allow: false`
([proxy-only routes](#proxy-only-routes)), and an allowed one with:

- the grant (the whole recipe card, its source path included: the answer is
  confidential and never logged), the login's `user_id` and
  `login_session_id`, and `expires_at`, the access token's expiry;
- `cache_ms`, how long the proxy may reuse the decision: 2,000
  (`proxyauth.DefaultGrantCacheMillis`, the same constant as a proxy's
  default `grant_cache_ms`), cut to what the access token has left by the
  core's clock, so a proxy whose clock is behind never reuses a decision past
  the token's expiry;
- `digest`, base64url of the first 128 bits of SHA-256 over the card's JSON
  (`proxyauth.GrantDigest`), which a replan changes;
- `relay_proof` (below), and `delivery_proof`, the token service's
  [delivery proof](#delivery-proof) for the asked session, valid for 24
  hours from the answer (`proxyauth.DeliveryProofTTL`). It does not end with
  the access token: a direct play is one request that runs on past the
  token's expiry, and its records are reported with the proof the request
  started with (`TestDeliveryProofOutlivesTheAccessToken`). A server without
  the token service sends none.

The core also holds the grant to the calling proxy, whose id `RequireNode`
verified, before it answers (`proxyauth.BoundToProxy`). A grant whose route
egresses through another proxy, or not through a proxy, is refused
`503 routing_policy_unsatisfied`; one bound incompletely, or naming no route
at all, `409 playback_route_unbound`. The last is stricter than a database
proxy, which serves a grant without routing fields from before they existed:
the core never hands one proxy the recipe of a session it cannot show was
planned through it.

### Relay proofs

A proxy without the shared secret cannot mint the node-facing stream token
a grant relay to a transcode node needs. The core's answer carries
`relay_proof` instead, which the proxy sends as `RelayTarget.RelayProof` and
`self/proxy/relay-permits` checks in place of a stream token
([issuing a permit](#issuing-a-permit)). A proof is `rp1.<base64url JSON>.<base64url HMAC-SHA256>` stating the proxy id, the
playback session, the transport, the user and login session, and an expiry
(the access token's; 15 minutes for a token without one). Its key is derived
from `auth.jwt_secret` with HKDF under `silo/proxy-relay-proof/v1`, so it is
not a token, only the core can mint or check it, and rotating the secret ends
every proof. `proxyauth.RelayProofs.Verify` checks the MAC, the expiry, and
that the proof names the calling proxy and the asked session. A valid proof
says only that the core authorized the relay when it minted it: the deny
markers and the login are checked again where it is used. It is not the
[delivery proof](#delivery-proof) the same answer carries.

### On a key-only proxy

`corebackend.Grants` (`internal/proxy/corebackend/grants.go`) is the
`GrantAuthorizer` of a proxy that holds only its key. Each decision is one
`authorize` call, and an allowed one is kept:

- keyed by SHA-256 of the access token and the playback session id; no raw
  token is kept, and another login or another session is another entry;
- until the earliest of `cache_ms` from the answer, the proxy's own
  `grant_cache_ms` when it is given one, and `expires_at`, all counted from
  before the call so the time the call took never extends the reuse;
- bounded to 4,096 entries and 16 MiB, the oldest dropped first;
- each request served its own copy of the grant.

A refusal about the token or the session itself (`401`, `403`, `410`) is
kept too, apart from the grants and under the same key, and answered again
without a call for the proxy's `grant_cache_ms`, at most two seconds
(`DefaultRefusalCacheMillis`), counted from before the call. It is never an
allowed answer, it is dropped when the core allows the key, and at most 4,096
are kept. A missing grant (`404`) and an unbound route (`409`) are what a new
playback plan fixes, so they are never kept: a client that asks for a new
plan hears the new answer on its next request. A core that could not decide
(a `503`, a `429`, an error on the network, a cut or malformed answer) is
answered `503 service_unavailable` with the core's `Retry-After` rounded up to
whole seconds, or `1`, and is asked again on the next request. Concurrent
misses for one key share one call; a viewer that goes away while waiting is
answered `503` and does not cancel the call the others wait on. With the
proxy's own `grant_cache_ms` at 0 nothing is kept, a refusal included, and
nothing is shared: every request is one call. An answer of `cache_ms` 0 is
not kept either.

A request that needs a call needs no credential to cost one, so three bounds
stand between it and the core's authorize budget, which every
header-authenticated viewer of the proxy shares
(`internal/proxy/corebackend/grants_guard.go`):

- **the refusal cache** above: a token the core refused costs one call per
  two seconds however often it is sent
  (`TestRefusedTokenIsAnsweredAgainWithoutTheCore`);
- **a budget per client address**: an address may start 50 calls a second,
  100 at once (`DefaultClientMissRate`, `DefaultClientMissBurst`); past that
  a request the proxy has no decision for is answered
  `429 rate_limit_exceeded` with `Retry-After: 1`, without a call. Requests
  answered from the cache spend nothing, so one address carries about a
  hundred viewers at the default cache. The address is the one the
  trusted-proxy resolver stands behind (`clientip.trusted_proxies`), an IPv6
  address by its /64. A private, loopback, link-local or shared-space
  (`100.64.0.0/10`) address, and a forwarder the resolver could not see
  behind, is not counted: that is a reverse proxy which is not among the
  trusted proxies, and every viewer behind it shares its address. At most
  16,384 addresses are counted; past that a new one is not limited
  (`TestClientAddressBudgetOfAuthorizeCalls`,
  `TestClientAddressOfARequest`);
- **a bound on the calls in flight**: 64 (`DefaultMaxAuthorizeCalls`); past
  it a request that needs a call is answered `503` with `Retry-After: 1` at
  once (`TestAuthorizeCallsInFlightAreBounded`). It is what a slow core is
  not asked past.

Past all three the core's own budget answers `429`, which the viewer sees as
`503`. None of this is what keeps revocation working during a flood: the
sync has [its own budget](#proxy-only-routes), and
`TestJunkBearerFloodDoesNotHoldUpRevocation` cuts a revoked login's response
while junk bearers have the authorize budget spent. The bounds keep the
other viewers authorized. `silo_proxy_grant_guard_total{guard}` counts what
each answered (`refused`, `client_limit`, `busy`, and `killed` and `raced`
below).

The cache is what revocation sync drops entries from (`Invalidate` with a
`sync` answer, or `InvalidateSessions`, `InvalidateLogin` and
`InvalidateGrant`, which drops only a matching digest); `Snapshot` and
`Logins` list what it holds. Nothing drops the whole cache: with the core
out of reach no decision is authorized or kept, and every entry lapses on
its own within `cache_ms`. Every invalidation fences the decisions in flight
in two ways. An answer that started before one is not kept. And each request
reads the invalidation generation when it arrives and compares it when its
answer lands: requests share a call only within one generation, so a request
that arrives after a revocation never joins a call that started before it,
and an allowed answer that an invalidation overtook is asked for once more
(`TestLateJoinerDoesNotShareACallFromBeforeAnInvalidation`,
`TestAuthorizeOvertakenByAnInvalidationAsksAgain`). An answer overtaken
twice is a `503` with `Retry-After: 1`. A refusal needs no fence.

The cache also reads the ids the revocation sync has denied
(`Grants.SetKillList`, which `corebackend.NewNode` gives the proxy's
`Revocations`). A request for a denied session is refused
`410 playback_session_ended` without a call, and so is a grant, cached or
fresh, whose own session or transport is denied. The core's `authorize`
decides from a deny lookup that is cached and fails open on a Redis error,
while its `sync` reads the markers uncached; without this a session the sync
had already denied could be authorized again on the grant routes
(`TestKilledSessionIsRefusedOnTheGrantRoutes`).

Until the sync runs, a revoked login or ended session can be served from the
cache for at most `cache_ms`.

## Revocation sync

A key-only proxy reads no deny markers, login sessions or grants itself, so
it learns that authority it serves under has ended by asking the core:
`corebackend.Revocations` (`internal/proxy/corebackend/revocations.go`)
reconciles with `POST self/proxy/sync` every `sync_ms` (1,000 by default,
at least 100), and is the proxy's `PlaybackAdmission` for the token routes.

### What the proxy lists

Each reconcile lists, at most 2,000 of each per call and as many calls as
that takes, one at a time, within a five-second deadline:

- as `sessions` and `transports`: the ids of open media responses
  (`playback.OpenStreams.IDs`), of cached grants (the session asked for,
  the grant's own session and its transport) and of the ids a token route
  admitted and used in the last two minutes. A relay to a transcode node is
  an open response from before the node is asked, not from the node's first
  byte: a segment that is still being encoded can keep a relay waiting for
  seconds, and the revocation of its session or its login reaches it there
  (the call to the node is canceled and the client answered `410` with no
  media; `TestRevocationReachesARelayWaitingForTheNodesHeaders`);
- as `logins`: the login sessions behind open `/stream/v3` responses
  (`OpenStreams.Logins`) and cached grants, so a login stays reconciled for
  as long as a response it authorized is open, after its grant has left the
  cache;
- as `grants`: each cached grant's session and digest.

An idle proxy sends nothing.

### What the core answers

`proxyauth.Sync` (`internal/proxyauth/sync.go`), built in
`internal/api/proxy_sync.go`, keeps nothing between calls and reads three
stores concurrently, each uncached:

- `denied`: the listed ids that carry a deny marker, read in batched `MGET`s
  (`playback.StreamDeny.LookupMany`). Sessions and transports are read alike.
- `revoked_logins`: the listed logins not signed in as the account listed
  (`auth.SessionRepository.LiveSessions`, one query for the whole list), and
  any without an account or id. A login session belongs to one account, and
  a proxy learns both from the core's own `authorize` answers, so a proxy
  that works never lists a session id under two accounts. `LiveSessions`
  answers by session id, so telling such listings apart would take a query
  per account; instead the id is not asked about and every listing of it is
  answered revoked, which costs the proxy that sent it its own responses
  and nobody else anything.
- `stale_grants`: the listed grants whose session has no grant in the proxy
  grant store, a grant no longer bound to the calling proxy
  (`proxyauth.BoundToProxy`), or a grant with another digest
  (`proxyauth.GrantDigest`, the digest `authorize` answers).

A store that cannot be read fails the whole call with `503`; the core never
answers a partial or guessed reconcile. The route only reads, so any API
server answers it, on a budget of its own
([proxy-only routes](#proxy-only-routes)).

One call reads a bounded amount whatever the proxy lists: the deny markers
of at most 4,000 ids in batched reads, the login sessions in one query, and
one grant per distinct session listed, at most 2,000, sixteen at a time. The
authority refuses a list over 2,000 itself, as the route does with `413`
(`TestSyncReadsAreBoundedPerCall`).

### What the proxy does with the answer

At once, for each answer as it arrives:

- a denied id is refused by the token routes from then on (`410`, no core
  call) for 24 hours, the life of the deny marker and of the longest stream
  token; its open responses are cut (`OpenStreams.Cut`), and the grants that
  name it are dropped;
- a revoked login's open responses are cut (`OpenStreams.CutLogin`) and its
  grants dropped;
- a stale grant drops only that cached entry (`Grants.InvalidateGrant`,
  matching the digest): the session is not refused, its open responses keep
  serving, and its next request asks for the current grant.

The grant cache's own fence then keeps an `authorize` answer that was in
flight from caching what the sync just revoked
([on a key-only proxy](#on-a-key-only-proxy)). A cut is remembered for 30 seconds, so a
response that registers just after it is ended too.

A reconcile that fails (the core unreachable, `429`, `503`) changes nothing:
it never invents a revocation, open responses keep serving, admitted ids
stay admitted, and the next reconcile is after `sync_ms`, or the core's
`Retry-After` when longer (at most 30 seconds); a core that does not serve
the route (`404`, `501`) is asked again every 30 seconds. One failure is
logged a minute. One second is the target when the core is healthy, not a
bound during an outage.

### First use

A token route's first use of a playback session or transport id the proxy
has not reconciled (a new session, every session after a restart, an id
unused for two minutes) waits for a sync of that id before any media is
served. Concurrent first uses share calls: at most one first-use call is in
flight, and the ids that arrive meanwhile go together in the next one, so a
busy proxy that restarts makes one call at a time instead of one per
request. Consecutive calls start at least 25 ms apart, which holds a proxy
to 40 first-use calls a second however fast the core answers and costs a
waiting request at most that long. A denied id is answered `410`; a check
that fails, or that takes longer than five seconds, `503` with
`Retry-After: 1` and no media. After a failed call the next one waits
250 ms, or the core's `Retry-After` up to one second, and the requests
behind it wait for that call instead of failing with the first
(`TestFirstUseCallsArePaced`). The grant routes need no first-use check:
every grant is authorized by the core when it is not cached.

The proxy keeps at most 100,000 admitted and 65,536 denied ids. Past
either bound an id is not remembered, and its next use is a first use
again. A request is answered from the answer of the check it waited for,
not from what the proxy could remember, and an id that answer denies is
never admitted: with the denied set full, a denied id is still answered
`410`, and every later use of it asks the core again
(`TestFullKilledSetNeverAdmitsADeniedID`). A full set costs calls, never a
wrong answer. `silo_proxy_revocation_syncs_total{kind, result}` counts the calls
(`reconcile`, `first_use`; `ok`, `error`) and
`silo_proxy_revocations_applied_total{kind}` what they revoked (`denied`,
`login`, `stale_grant`).

### When the core cannot be reached

A proxy that misses its syncs does not end what it is serving, however long
the core stays away. Open responses keep going, and an id a token route
admitted stays admitted for as long as it is used. What needs the core
stops: a cached grant lapses within `cache_ms` and the next request for it is
`503`, and a first use is `503`. The first reconcile that succeeds applies
everything that was revoked meanwhile at once.

Cutting open responses after some time without a sync was considered and
left out. The case it was meant for, viewers' requests starving the sync, is
closed where it arose: the sync spends a budget nothing else can
([proxy-only routes](#proxy-only-routes)). What is left is the core being
down or cut off, which a viewer does not control, and there a cut would turn
every restart or network fault of the core longer than the limit into the
end of every stream on every key-only proxy, to stop a revoked viewer
finishing what was already playing. A database proxy makes the same choice
when Redis cannot be read: its deny markers fail open. A stream token is
valid for at most 24 hours whatever happens.

`silo_proxy_revocation_last_reconcile_timestamp_seconds` is when the proxy
last reconciled (an idle proxy with nothing to list counts), so
`time() - …` is how old its knowledge is and what to alert on;
`Revocations.LastReconciled` is the same, and the failing sync's warning,
logged once a minute, says how long ago it was.

### Delivery proofs

A proxy's report may date only the sessions the core assigned to it. A
grant's `delivery_proof` rides with the request
(`grantLoginFrom(ctx).deliveryProof`), and on a token route the token's own
`dprf` claim, into the session record the proxy's tracker holds
(`nodesessions.SessionInfo.DeliveryProof`, `proxy.deliveryProof`). A reporting
tracker keeps the latest proof each session's requests carried, never in the
record itself, and adds it to that session in each report, so a report cut
to fit carries the proofs of the sessions it keeps only. The core checks the
proof of each session a delivery record names against the reporting proxy
and the session (`nodecontrol.ProxyOptions.Deliveries`), writes the records
that pass, and counts the others as `unassigned_session`. It drops the proof
before it stores the session record (`nodesessions.IngestNodeSessions`).
The verifier is the token service (`proxyDeliveryProofs` in
`internal/api/proxy_sync.go`, `StreamTokens.VerifyDeliveryProof`), which
mints both kinds of proof, so a key-only proxy's token-route and `/stream/v3`
records are written for its own sessions and refused for another proxy's
(`TestKeyOnlyProxyDeliveryRecordsNeedItsOwnSessions`). Without the token
service the core writes the records of every listed session, as before.
A session served under an HS256 token carries no proof, so its records in
a real report are dropped as `unassigned_session`: only a proxy that writes
its own records to Redis serves those, and its reports are shadow reports,
which are discarded before this check.

A proof is not withdrawn when a session leaves the proxy: the core keeps no
list of which proxy a session is on now, and the proof is checked offline
against the proxy id and session id only. So a proxy can attach delivery
records to a session it was once given for as long as that proof lasts: up
to 24 hours after its last `authorize` answer or token for that session.
That is the bound. Within it a proxy can add records only to sessions it was
really given, never to another proxy's. A delivery record only dates the
session's last contact for the API's idle sweep
(`nodesessions.RecordDelivery`): the most a dishonest proxy gets from an old
proof is to keep a session it was given from being swept as idle, for at
most that long. It authorizes no media: the session's grant, login and deny
marker are checked on every `authorize` whatever its records say.

## Relay permits

A proxy that reads the database signs its relays with the transcode node's own
key, which it loads from the credential registry
([signing](transcode-nodes.md#signing)). A proxy without the database holds no
node's key. A relay permit is the credential the core gives it instead: it
lets one proxy relay one transport or one download artifact from one node, for
at most 30 seconds, and nothing else on that node.

`internal/nodeauth` implements the scheme (`relay.go`, `relay_permit.go`,
`relay_wrap.go`, `permit_signer.go`). A transcode node accepts it on the
routes a proxy relays from and advertises `relay_permit_v1`
([on the transcode node](#on-the-transcode-node)). The core issues a permit
over `self/proxy/relay-permits` for what the client's own token, or a grant
the core authorized, allows the calling proxy to relay
([issuing a permit](#issuing-a-permit)), and `corebackend.Relay` relays under
it ([on the proxy](#on-the-proxy)). A proxy that reads the database is not
part of any of this: it relays with the node's key as before
(`TestDatabaseProxyStillRelaysWithTheNodeKey`).

### The permit

`nodeauth.RelayPermit` has seven fields:

| Field | JSON | Meaning |
|---|---|---|
| `V` | `v` | permit version, `1` |
| `ProxyID` | `pxy` | the proxy the core minted it for |
| `NodeID` | `nid` | the transcode node it is for |
| `Transport` | `tr` | the transport id it covers, the `{session_id}` of the node's routes |
| `Artifact` | `art` | the download artifact id it covers |
| `Ops` | `ops` | the operations it allows |
| `Exp` | `exp` | expiry, Unix seconds, by the node's clock |

Exactly one of `Transport` and `Artifact` is set, an id of 1 to 128 characters
of `[A-Za-z0-9_-]`, as the node's own routes require. The operations are the
node's five relay routes (`nodeauth.RelayRouteOf`), and a permit can cover no
other request:

| Operation | Route on the transcode node | For |
|---|---|---|
| `manifest` | `GET /transcode/{transport}/master.m3u8` | a transport |
| `segment` | `GET /transcode/{transport}/segment/{name}` | a transport |
| `segment_ack` | `POST /transcode/{transport}/segment/{name}/downloaded` | a transport |
| `remux` | `GET`, `HEAD /remux/{transport}` | a transport |
| `artifact` | `GET`, `HEAD /downloads/artifacts/{artifact}` | an artifact |

The core mints three shapes, the narrowest for what is relayed: `manifest`,
`segment` and `segment_ack` for an HLS transcode, `remux` alone for a
progressive remux or a theme conversion, `artifact` alone for a download
(`TestRelayPermitIsTheNarrowestForItsTarget`).

On the wire a permit is `srp1.` followed by the unpadded base64url of its
JSON, at most 1,024 bytes. Only the canonical form is a permit: the fields in
the order above, operations in the order of the table without repeats, no
unknown field, nothing after the document (`nodeauth.ParseRelayPermit`
re-encodes what it read and compares). A node refuses a permit with a field it
does not know instead of ignoring it, since the field could be a restriction.
A later format is a new `v` and a new transport feature.

### Keys

`nodeauth.MintRelayPermit(nodeKey, permit)` returns the encoded permit and its
signing key:

```text
signing key = HMAC-SHA256(HKDF-SHA256(node key, info "silo/relay-permit/v1"), permit)
```

over the permit exactly as encoded. The permit carries no tag. A permit with
any byte changed has another signing key, and only a holder of the node key can
compute it, so the key a proxy holds authorizes the permit it came with and no
other (`TestRelayPermitRejectsChangedOperationResourceAndExpiry`). The node
derives the same key from the permit a request shows, and keeps no record of
permits.

The answer of a signed request is not encrypted by its signature, so the core
does not send the signing key as it is. `nodeauth.WrapRelayKey(proxyKey,
permit, signingKey)` seals it with AES-256-GCM for the one proxy:

```text
wrapping key = HMAC-SHA256(HKDF-SHA256(proxy key, info "silo/relay-key-wrap/v1"), permit)
wrapped_key  = base64url(nonce || AES-256-GCM(signing key, AAD "silo-relay-key-wrap-v1" 0x00 permit))
```

The nonce is 96 random bits. Each permit has its own wrapping key, so no key
seals more than the few wraps of one permit. `nodeauth.UnwrapRelayKey` opens a
wrapped key only with that proxy's key and beside that permit
(`TestRelayKeyWrapOpensOnlyForItsProxyAndPermit`). These are the `permit` and
`wrapped_key` of a `relay-permits` answer; `expires_at` is the permit's `exp`.

Both labels are used for nothing else, so neither derived key signs or opens
anything of the [node request schemes](transcode-nodes.md#signing) or of a
stream token's [sealed path](#format).

### The signed request

```text
Authorization: Silo-Relay-HMAC-SHA256 p=<permit>,t=<unix seconds>,b=<hex body SHA-256>,sig=<hex HMAC-SHA256>
```

`nodeauth.SignRelay(req, nodeURL, permit, signingKey)` computes `sig` with the
signing key over these values, each written with its length first (eight
bytes, big-endian), so no two requests sign alike whatever a path or header
holds:

1. the literal `silo-relay-request-v1`;
2. the permit as sent;
3. `t`;
4. the method;
5. the escaped path relative to the node's URL, as for a node-key signature;
6. the raw query;
7. `b` as sent;
8. the `X-Silo-Stream-Token` header value, which a node rebuilds a lost
   session from;
9. the `X-Silo-Transcode-Segment-Generation` header value, which a segment
   acknowledgement answers.

The two headers are signed empty when absent, so a relay sets them before it
signs. `SignRelay` refuses to sign a request the permit does not cover.

### What the node checks

`nodeauth.VerifyRelay(r, nodeKey, nodeID)` returns the permit or refuses, in
this order:

1. **Shape.** One `Authorization` header of at most 2,048 bytes with each of
   `p`, `t`, `b` and `sig` exactly once and nothing else; neither covered
   header set twice.
2. **Signature**, with the signing key derived from `p`, compared in constant
   time, before the permit is decoded or any body is read. A request that
   passes was signed by a holder of the key for exactly that permit.
3. **Permit.** Canonical, version 1, and `nid` is this node.
4. **Lifetime.** Refused more than 5 seconds past `exp`
   (`nodeauth.RelayExpiryLeeway`), and when `exp` is more than 60 seconds
   ahead: the 30-second lifetime (`nodeauth.RelayPermitLifetime`, which
   `MintRelayPermit` enforces) plus the 30-second window.
5. **Timestamp.** `t` within 30 seconds of the node's clock.
6. **Scope.** The method and path are one of the five routes, the operation
   is in `ops`, and the id in the path equals the permit's. An id that is
   percent-encoded in the path matches nothing.
7. **Body**, at most 1 MiB, against `b`.

Every refusal matches `nodeauth.ErrUnauthorized`; `ErrRelayPermit`,
`ErrRelayExpired` and `ErrRelayScope` say which of steps 3, 4 and 6 refused.
Refusals are logged like the node scheme's, at most once every ten minutes
per kind.

The scheme and the canonical version differ from the node schemes', and the
keys come from different HKDF labels, so a relay signature never verifies as a
node-key signature or the reverse, even with the scheme name swapped
(`TestRelayAndExistingNodeSignaturesAreDirectionSeparated`).
`nodeauth.IsRelayRequest` tells a receiver which of the two a request
presents.

### On the transcode node

The node's routes are in two groups (`transcodenode.(*Server).router`):

| Routes | Middleware | Accepts |
|---|---|---|
| the five relay routes of [the permit](#the-permit) (seven with `HEAD`) | `requireBearerOrRelayPermit` (`relay_auth.go`) | the node's own key, or a relay permit |
| everything else: start, stop, prepare, delete, list, extract, measure, administer, identify, capabilities, status | `requireBearer` | the node's own key |

`requireBearerOrRelayPermit` picks by the scheme of the `Authorization`
header, and never tries the second after the first refused:

- `Silo-Node-HMAC-SHA256` is checked as on every other route
  (`nodeauth.VerifySigned`). A proxy that reads the database, and the core's
  own relays, are served exactly as before relay permits.
- `Silo-Relay-HMAC-SHA256` goes to `nodeauth.VerifyRelay` with the node's own
  key and the node id that key names (`nodepool.ParseNodeKey`; the core seals
  a key only onto the row it names, so that is the node's row id, known
  without asking the core). Then `authorizeRelayOperation` decides the scope
  again from what the handler acts on: the route pattern the router matched
  must be in `relayRoutes`, and the permit must list that route's operation
  for the transport or artifact id in the route parameter. The two tables name
  the same routes (`TestAuthorizeRelayOperationChecksTheRoutedRequest`), so a
  disagreement is a defect in the node, logged at most once a minute.

`requireBearer` checks the node's key and nothing else, so a permit there is
one more credential it does not know. `TestPermitCannotStartStopDeletePrepareOrAdminister`
walks every registered route with correctly signed permit requests and
requires a `401` from each one outside the relay routes.

Every refusal is the same plain-text `401`, whichever step refused: a relay
reads only that status as the node refusing its credential
(`transcodeproxy.NodeRefusedRelay`), and the reason is in the node's log. The
remux route also answers `401` for a forwarded stream token the core calls
invalid, so the status alone does not tell a refused permit from a refused
token.

A node says it accepts permits with `relay_permit_v1` in the
`transport_features` of its capability report, which is part of the
capability hash, so the core reads the report of a node upgraded to accept
them again (`TestRelayCapabilityParticipatesInCapabilityHash`). A node
advertises it when its key names a node; `SILO_NODE_KEY` is refused at
startup otherwise. A node from before relay permits does not know the scheme
and answers it `401`, so permits are for nodes that advertise the feature:
upgrade the transcode nodes first.

A segment acknowledgement is signed over its generation, so
`transcodeproxy.Acknowledge` sets `X-Silo-Transcode-Segment-Generation`
before it signs. A node-key signature does not cover that header, so nothing
changes between a proxy and a node on different versions. The header names
are defined once: `transcodeproxy.GenerationHeader` is
`nodeauth.RelayGenerationHeader`, and the header the node reads the stream
token from is `nodeauth.RelayStreamTokenHeader`.

### Issuing a permit

`nodecontrol.RelayPermits` (`relay_authority.go`) is the authority of
`relay-permits`, built by `Dependencies.proxyRelayAuthority`
(`internal/api/proxy_relay.go`). A server without the credential registry or
the transcode pool answers `501`. The calling proxy is the node `RequireNode`
verified. Nothing else the proxy sends is trusted: not an id, and not
`token_node`, which the core never reads
(`TestRelayPermitIgnoresUntrustedTargetURL`).

What the proxy may relay comes from one of three authorities:

| Request | Authority | Checked |
|---|---|---|
| `artifact_id` | the client's download token in `stream_token` | it verifies (`auth.StreamTokens.Verify`, both formats), is a download token, names this proxy in `pxnid` or `renid`, and names that artifact and a node |
| `transport_id` with `relay_proof` | the [relay proof](#relay-proofs) of an authorized grant | the proof verifies for this proxy and `playback_session_id` and names that transport; then, read again: no deny marker on the session or the transport, the login is still active, and the grant in the proxy grant store still belongs to that user, still egresses through this proxy, and still runs that transport |
| `transport_id` with `stream_token` | the client's stream token | it verifies, names this proxy in `renid`, describes that transport on a node, is no download, probe or receipt token, and no deny marker names the transport or its session |

A token that names no proxy is refused like one that names another: a
key-only proxy is only ever handed tokens bound to it. A proof is not enough
without the second read: it says the core authorized the proxy when it minted
it, and a login revoked or a session ended since must not relay
(`TestGrantRelayRechecksDenyLoginAndGrant`).

Deny markers are read uncached on every path (`RelayPermitsOptions.DenyLookup`,
`playback.StreamDeny.LookupMany`, as the revocation sync reads them): a marker
set a moment ago on another API server refuses the permit, and a marker store
that cannot be read answers `503`, never a permit
(`TestRelayPermitReadsDenyMarkersUncachedAndFailsClosed`). The stream-token
path checks no login: a stream token names none, and it is the credential, as
it is on a database proxy, which serves a token URL until it expires or its
session is denied. A login revoked behind a header-authenticated session is
checked on the grant path, which is the only path such a session's relays
take.

Where it runs comes from the core's records:

- A transport runs on the node its token or grant names. An HLS transport
  whose token carries no complete recipe (a Jellyfin-compatible session) is
  store-backed: it runs on the node its record in the recipe store names,
  which a move rewrites, by the rule a database proxy applies to itself
  (`transcodeRecipeInStore`).
- `failed_nodes` are nodes the proxy says it could not reach, which is its
  word alone, and a move restarts the transcode on another node. So only the
  transport's current node counts, and only when the core also finds it down
  (`RelayNodes.Unreachable`): the transcode pool's last health check marked
  it unhealthy, or the core's own health check of it now (2 seconds at most,
  one at a time per node, its answer reused for 5 seconds) gets no healthy
  answer. Then a store-backed transport is moved: the core runs the same
  follower a database proxy runs (`noderecipe.MoveFollower`), publishes the
  move request with the other failed nodes the core also finds down left
  out, and waits up to 7 seconds (`nodecontrol.RelayMoveWait`) for the record
  to name another node, inside the 10 seconds a proxy waits for the answer.
  A node the core still reaches is not moved off (`409`): a key cannot make
  the core restart a healthy transcode elsewhere or steer a move away from
  healthy nodes, and a partition between one proxy and one node is not
  repaired by a move; the relay fails and the client plans again. Anything
  else on a failed node is refused: a token-carried recipe, a remux and an
  artifact do not move (`TestStoreBackedTransportFollowsMoveWithFreshPermit`,
  `TestRelayPermitMovesOnlyOffANodeTheCoreFindsDown`,
  `TestNoMoveForTokenCarriedRecipeRemuxOrArtifact`).
- The node must be a transcode node the credential registry holds a key for
  at that URL, and when the route is bound to a row
  (`RoutingExecutionNodeID`), that row. Its id in the permit is the id its
  key names (`nodepool.ParseNodeKey`), which is what the node compares `nid`
  with.
- The node must advertise `relay_permit_v1` in the capability report the
  server holds (the transcode pool's, or the row's for a node the pool does
  not list). One that does not is refused with a warning that names it, at
  most once a minute per node. The core never answers with a node key, for
  any node or proxy (`TestRelayPermitRefusesNodeWithoutRelayPermitFeature`).

The answer is the permit, its signing key wrapped under the calling proxy's
own key ([keys](#keys)), the node's id and URL, `expires_at` and `valid_ms`
(the permit's 30 seconds, less the part of a second `exp` is rounded down
by), and for a grant relay the [forward token](#the-forward-token).

| Refusal | Means |
|---|---|
| `403 invalid_token` | the token or proof does not verify, has expired, is of the wrong kind, does not describe the transport or artifact, or its login is revoked |
| `403 wrong_proxy` | the token, proof or grant is bound to another proxy, or to none |
| `410 denied` | a deny marker names the session or the transport |
| `404 not_found` | the grant is gone, or a replan gave the session another transport |
| `409 node_unavailable` | no keyed transcode node that advertises `relay_permit_v1` runs the transport or holds the artifact; or it is on a node the proxy could not reach and cannot move, that the core still reaches, or that it did not move off in time |

A store that could not be read (the login sessions, the grant store, the
recipe store, the deny markers) is not a refusal: the route answers `503`.

### The forward token

A transcode node rebuilds a lost session, and starts a progressive remux,
from the stream token its relay forwards, which it passes to `resolve`
unread. On a token route that is the client's own token. On a grant route the
client sent an access token, and a proxy with the shared secret mints the
node's token from the grant. A key-only proxy can mint none, so the core
sends one with the permit: `forward_token`
(`nodecontrol.MintForwardToken`, `relay_forward.go`), which the proxy sets
as `X-Silo-Stream-Token` before it signs.

It carries the claims of the grant's recipe, as the token a database proxy
mints does, and lives two minutes: a proxy gets a new one with every permit.
It is `sft1.` followed by an HS256 token signed under
`HKDF-SHA256(auth.jwt_secret, info "silo/relay-forward-token/v1")`, not under
the secret itself. So `resolve` accepts it and nothing else does: it does not
verify as a stream token on a proxy or an API route, with or without the
prefix, and `relay-permits` does not take it as a client's token
(`TestGrantRelayCredentialCannotAuthorizeClientPlayback`). Every API server
must know the format before a key-only proxy serves a grant relay: one that
does not refuses the token in `resolve`, and the node cannot rebuild or
remux.

### On the proxy

`nodeauth.NewPermitSigner(proxyKey, proxyID, credential)` opens the wrapped key
and returns the keyring of one relay, a `nodeauth.PermitSigner`. It refuses a
key that does not open and a permit minted for another proxy. It is a
`nodeauth.RequestSigner`, so the relay code signs with it through the same
`nodeauth.SignTranscode` call it uses for a node key
([what a proxy serves from](#what-a-proxy-serves-from)):

- It signs only for a transcode target at its own node URL, and only a request
  addressed there. Anything else is `nodeauth.ErrUnknownNode`.
- It stops signing when the lifetime the core answered (`valid_ms`) has passed
  on the proxy's own clock, and it does not sign a request outside the permit.
  Both are a `*nodeauth.RelaySignError`, which matches
  `nodeauth.ErrNoNodeKey`: the relay answers as for any node it cannot sign
  for.
- `KeyFor` always fails. A permit signer has no key to hand out.
- It never changes. A fresh permit is a new signer, so concurrent relays do
  not share or swap credentials. A node's `401` reaches the credential's
  `Refused` hook through `nodeauth.ReloadAfterRefusal`.

`corebackend.Relay` (`internal/proxy/corebackend/relay.go`) is the
`RelayAuthority` of a proxy that holds only its key. `Prepare` asks the core
for the target's credential and returns the node the core named, the forward
token when there is one, and a keyring of that one relay:

- **One credential per target.** The cache is keyed by the transport or
  artifact, its playback session, the node the token names and whether the
  relay is under a proof. Concurrent relays of one target share one call to
  the core; two targets never share a credential, and a credential that does
  not name the relay's own transport or artifact is not used
  (`TestConcurrentRelaysNeverShareTargetCredentials`).
- **Refresh.** A credential is replaced when half the lifetime the core
  answered (`valid_ms`) has passed, in the background, while requests are
  still served with the old one. A store-backed transport is asked about
  every 5 seconds, as often as a database proxy re-reads the record, so a
  move made for another relay is followed as soon. No relay starts with a
  credential that has less than a second left; it asks the core itself. A
  refresh the core refuses drops the credential, and the next request gets
  the core's answer. A refresh that could not reach the core leaves it in use
  until it lapses and is tried again a second later
  (`TestRelayRefreshesBeforeExpiry`).
- **Late acknowledgements.** A segment is acknowledged once the client has
  all of it, which can be after the permit the segment was fetched under has
  lapsed. The relay's keyring then signs under the target's current
  credential for the same node, asking the core when there is none. It does
  not sign for a node the transport has left
  (`TestLateAcknowledgementSignsWithAFreshPermit`).
- **A node's `401`.** The node's `401` does not say whether it refused the
  permit or the forwarded token ([on the transcode
  node](#on-the-transcode-node)). The first one drops the target's
  credential, so a node whose key was replaced is relayed to again with the
  next request. After that the credential stays for 10 seconds whatever the
  node answers, so refusals that repeat are at most one call to the core in
  10 seconds per target (`TestRelayBoundsRemintingOnNode401`).
- **Moves.** When a store-backed transport's node does not answer, `Moved`
  asks again with that node and the ones the request failed on before as
  `failed_nodes` (the last 8), and relays to the node the core answers with,
  under the permit for that node. The proxy reads no record and publishes no
  move request itself (`TestStoreBackedRelayFollowsAMoveThroughTheCore`).
- **Refusals are kept briefly.** A refusal of the core (`403`, `404` with a
  reason, `409`, `410`) is answered again for 3 seconds without asking it,
  for the same target and the same stream token or relay proof (kept as a
  digest), so a player retrying a refused segment does not spend the proxy's
  request budget on the core with every retry. Another token is asked about
  at once, and a failure to reach the core is never kept
  (`TestRelayKeepsACoreRefusalBriefly`).

What the client is answered when the core issues no permit:

| The core's answer | The client gets |
|---|---|
| `410 denied` | `410`, as for any ended session |
| `404 not_found` | `404` |
| `403`, `409`, or a credential this proxy cannot open | `502`, as for a node it cannot sign for |
| `429` | `503` with the core's `Retry-After` |
| a `5xx`, a `401` for the proxy's own key, no answer, a core without the route, or a proxy that has not learned its row id | `503` with `Retry-After: 1` |

A request the keyring will not sign (another node, another transport, a
lapsed permit the core does not replace) is answered `502` and not sent.

### What a permit allows

- The holder of a permit and its signing key can make the listed requests for
  one transport or artifact on one node until the permit lapses. It cannot
  start, stop, prepare, delete, list or administer anything, reach another
  transport, or use the permit on another node: that node has another key, and
  the permit names the node besides.
- A permit is not revoked. It lapses: with the clocks in agreement, 35
  seconds after the core minted it at the latest. A proxy the core stops
  answering relays no longer than that. A session that ends is refused at
  the proxy's own admission check before any relay; its permit, if the proxy
  still holds one, is not renewed.
- A proxy's key is authority for a permit only together with a client's
  token that names that proxy, or a relay proof the core gave it. A leaked
  proxy key alone gets no permit for any transport or artifact.
- The node cannot tell which proxy sent a request. `pxy` is the core's
  statement, in the node's logs; the binding to the proxy is that only its key
  opens the wrapped signing key.
- A captured request verifies again, unchanged, until its timestamp or its
  permit expires. Its method, path, query, body, stream token and generation
  cannot be changed; other headers, `Range` included, can, as with a node-key
  signature. Signing does not encrypt.
- A node whose clock runs ahead of the core's loses that much of each
  permit's 35 seconds; one that runs behind by more than 30 seconds refuses
  every permit as expiring too far ahead.
- Replacing a node's key voids every outstanding permit for it. Replacing a
  proxy's key leaves it unable to open the wrapped keys it is sent until it
  runs with the new one.

## Probe receipts, artifact misses and download budget

Three things a database proxy does with the shared secret, the database or
Redis have a key-only form. Each is a seam of `proxy.Server` (see
[what a proxy serves from](#what-a-proxy-serves-from)) with a proxy-side
implementation in `internal/proxy/corebackend` and, for the last two, a
core-side authority behind a [proxy-only route](#proxy-only-routes).

### Probe receipts

A bandwidth probe served by a proxy answers with a connection receipt
(`Silo-Connection-Receipt`), a regular-class receipt of host `node:<id>` that
the client sends back with its probe result. A database proxy signs it HS256
under `auth.jwt_secret`, with no `kid`. A proxy that holds only its key signs
it with `corebackend.Receipts` (`SetReceiptSigner`):
`streamtoken.SignNodeReceipt`, HS256 under a key derived from the proxy's node
key (HKDF-SHA256, info `silo/connection-receipt/v1`, so the node key itself
signs only node requests), with the header `kid: node:<id>`. Its lifetime is
two minutes and may not exceed five.

The core picks the verifier by the header
(`PlaybackHandler.verifyConnectionReceiptV3`):

- **No `kid`**: the API host's or a database proxy's receipt, under the
  shared secret, as before (`TestLegacyAndAPIReceiptsRemainValid`).
- **A `kid`**: `streamtoken.VerifyNodeReceipt` and nothing else. The `kid`
  must be `node:<id>` with a canonical positive id; any other, empty, or
  unknown `kid` is refused, and a `kid`'d receipt is never tried against the
  shared secret. The key is that proxy's own node key
  (`PlaybackHandler.NodeReceiptKeys`, which the router sets to
  `Dependencies.ProxyReceiptKeys`: the key registry's `LoadedProxyKey`, then
  one bounded `ReloadProxyKey`), never a transcode node's
  (`TestPlaybackHandlerChecksProxyReceiptsWithTheKeyRegistryDB`). The receipt must be unexpired, name the same host as its
  `kid`, the account and device of the result, the regular class, and no
  connection key or path generation
  (`TestNodeReceiptMatchesProxyUserAndDevice`,
  `TestNodeReceiptCannotClaimDirectPathOrAnotherHost`).

A proxy's key therefore signs receipts for that proxy's own host only. Such a
receipt files a probe result under the regular key of the request that
reports it, exactly as a database proxy's does; it cannot claim a direct path
or another host. A server without the key registry refuses every `kid`'d
receipt, which leaves the result unrecorded for an enrolled device, as for any
refused receipt.

### Artifact misses

When the transcode node a download token names answers `404` for the
artifact, or answers with an attestation that does not match the token, the
proxy reports the miss (`SetArtifactMissCallback`). A key-only proxy uses
`corebackend.Artifacts.Report`, which sends the client's download token as
presented to `self/proxy/artifact-missing`. It sends one report per token in
30 seconds, so the `404` and the attestation failure of the same download,
and every retry of it, reach the core once
(`TestMissingAndUnattestedArtifactsRequeueOnce`). A refusal is final for the
token and is not logged; a report that failed in transit is sent again on the
next miss.

The core's authority (`nodecontrol.ProxyArtifactMisses`, wired in
`internal/api/proxy_aux.go` over the artifact manager) verifies the token as
it minted it, in either format (`StreamTokens.Verify`: the Ed25519 token of a
key-only proxy, the HS256 token of a database proxy; HS256 under the live
`auth.jwt_secret` alone on a server without the token service), and takes
everything from it, never from the proxy:

| Token | Answer |
|---|---|
| does not verify, expired, or not a `download` / `download_tonemap_v1` token | `403 invalid_token` |
| bound to another proxy, to none, or to two (`pxnid` and `renid` differ) | `403 wrong_proxy` |
| names no artifact row, no origin node, or no valid remote artifact id | `404 not_found` |
| otherwise | `ArtifactManager.ReportRemoteArtifactMissing(row, origin, artifact)`, `204` |

The binding is `pxnid`, or `renid` in a token that names its egress proxy that
way (`TestArtifactMissRequiresMatchingDownloadAuthority`). The requeue applies
only while that exact locator still owns the ready row, so a repeated or stale
report changes nothing.

### Download budget

A database proxy paces download relays from the shared Redis buckets
(`SetDownloadBandwidth`). A key-only proxy leases the bytes from the core
instead: `corebackend.NewDownloadBandwidth(core)` is a
`downloads.BandwidthManager` whose `downloads.BudgetSource`
(`SetBudgetSource`) is `corebackend.Budget`, handed to
`SetDownloadBandwidthManager`, which keeps applying the configuration's
`proxy.download` caps. Those caps decide whether a transfer is paced at all,
size the reads and leases, and are the fallback rate.

On the core, `self/proxy/download-budget` is `nodecontrol.ProxyDownloadBudget`
over a `BandwidthManager` with the shared budget the download service uses
(the same Redis client and settings). Each item is one
`BandwidthManager.Reserve`: at most one lease, `downloads.LeaseBytes`, which is
250 ms of the strictest active rate (that bucket's burst) kept between
32 KiB and 16 MiB. The reservation debits the server-wide and the account's
bucket atomically, the same keys every API server's own transfers charge, and
the grant names the wait (`retry_after_ms`) before its bytes may be sent
(`TestTwoProxyLeasesShareServerAndUserBudgets`). A reservation that would wait
more than one second is not taken: the grant is `0` bytes with the wait after
which the same lease would fit, and the buckets are unchanged
(`TestLeaseBeyondMaxWaitIsRefusedAndReservesNothing`). Every answer has
`valid_ms` 2000. A failed reservation fails the call (`503`); reservations
already made in it are not handed back. Without Redis the core reserves from
in-process buckets of its own, shared by the proxies it answers but not with
its own transfers.

A proxy names the accounts it leases for, and the core does not look them
up, so a lease is bound to the calling proxy instead:

- **The server-wide bucket owes one proxy at most one lease.** A lease that
  would have to wait on the server-wide bucket while an earlier lease of the
  same proxy still waits there is refused (`0` bytes, `retry_after_ms` until
  that lease is due). The proxy's owed lease is kept beside the buckets
  (`silo:downloads:{bandwidth}:proxy:<id>`, or in-process without Redis) and
  checked in the same atomic step. However fast one proxy asks, and for
  however many accounts, it gets what the bucket holds and one lease beyond
  it, so the API servers' own transfers and other proxies wait at most one
  of its leases behind it (`TestProxyLeasesLeaveTheServerBucketOwingAtMostOneLease`).
  An account's own bucket keeps the one-second bound above.
- **At most 512 distinct accounts per proxy per minute** on each API server
  (`MaxProxyBudgetAccounts`). An item for another account is refused without
  a reservation, with `retry_after_ms` until the minute turns
  (`TestDownloadBudgetBindsLeasesToTheProxyAndBoundsItsAccounts`). This bounds
  the per-account buckets one proxy can create (Redis keys, which expire after
  a minute, or in-process limiters) by made-up account ids; a proxy relays
  downloads for far fewer accounts at once.
- **Idle in-process limiters are dropped.** Once a minute, when a new
  account's limiter is added, every per-account limiter whose bucket is full
  again is removed; a full bucket admits what a new one would, so no account's
  pace changes (`TestIdleUserLimitersArePruned`).

Leased bytes are counted per proxy in
`silo_proxy_download_budget_leased_bytes_total{node}`, items refused for the
account bound in `silo_proxy_download_budget_accounts_refused_total{node}`.

On the proxy, `Budget`:

- leases per account and pools the bytes across that account's transfers, so
  one lease pays about ten reads; it asks for a whole lease, never less than
  the read;
- keeps one call in flight and puts every account that needs bytes
  meanwhile into the next call (at most 256 per call);
- spends a grant from `retry_after_ms` after the call was sent until
  `valid_ms` after it was sent; unspent bytes then lapse, and a transfer's own
  paid-ahead chunk lapses with them, so a read after a pause, a seek or a
  reload pays again (`TestExpiredCreditCannotBeSpentAfterSeekOrReload`,
  `TestTransferCreditExpiresWithItsLease`);
- waits out a refusal and asks again, and never paces those bytes itself
  (`TestBudgetRefusalDoesNotEnableLocalFallback`);
- when the call fails (no answer, `503`, `429`, `401`), first spends the bytes
  it still holds, then reports the rest unavailable, which the manager paces
  with its in-process limiters at the proxy's own caps. It asks the core again
  after a second (after the `Retry-After` when longer, up to 30 seconds; after
  30 seconds when the core does not serve the route)
  (`TestUnreachableCoreSpendsLeaseThenUsesLocalRate`).

While the core is unreachable each proxy paces only itself, so the total
across proxies can approach the sum of their caps rather than the one
server-wide cap, and an account downloading through several proxies can get
each proxy's per-account cap.

## Modes

`SILO_PROXY_CONTROL` picks where a proxy (`MODE=proxy`) takes its
configuration and its authority from (`cmd/silo/proxy_mode.go`):

| `SILO_PROXY_CONTROL` | The proxy | Reads |
|---|---|---|
| unset, or `database` | serves from the database, Redis and the shared secret, as every proxy did before the modes | `DATABASE_URL`, `REDIS_URL`, `SECRET_KEY`, `SILO_NODE_URL` |
| `shadow` | the same, and runs the key-based control plane beside it without acting on its answers ([shadow mode](#shadow-mode)) | those, and `SILO_CORE_URL`, `SILO_NODE_KEY` |
| `core` | holds its node key and nothing else: a key-only proxy | `SILO_CORE_URL`, `SILO_NODE_KEY`, `PORT` |

Any other value stops the proxy at startup, and so does `shadow` without a
usable core URL and node key: a proxy never starts in another mode than the
one it was asked for. Nothing but the variable picks the mode.
`SILO_CORE_URL` and `SILO_NODE_KEY` on a proxy without it change nothing, so
an environment file shared with a transcode node cannot turn a control plane
on (`TestProxyStartupControl`,
`TestDefaultDatabaseModeDoesNotImplicitlyEnableShadow`); a database proxy
that has both logs a warning at startup that names them and says to set
`SILO_PROXY_CONTROL=shadow` or `core` to use them. A process in another mode
than `proxy` never reads the variable.

Health says which it is: `control` is `database`, `shadow` or `core`, and a
proxy binary from before the modes, which is a database proxy, omits it. The
signed `/status` repeats it and adds the state of that control plane (`shadow`
or `core`). Proxy health carries no `node_control_version`, in any mode: that
field is how the macOS installer (`nodeinstall.waitNodeReady`) and the health
sweep recognize a transcode node, so a proxy that speaks the node control
protocol must not carry it (`TestProxyHealthNamesTheControlPlaneAndNoNodeControlVersion`).
`nodepool.NodeControlVersion` is 1 for every node; what a key-only proxy can
do is told by transport features ([proxy-only routes](#proxy-only-routes)).

### Running a key-only proxy

A key-only proxy branches before the bootstrap, as a transcode node does
(`runProxyNode` in `cmd/silo/proxy_node.go`), and reads:

| Variable | |
|---|---|
| `MODE=proxy`, `SILO_PROXY_CONTROL=core` | select the mode |
| `SILO_CORE_URL` | the API servers' URL as the proxy reaches them. `https`, or this host's loopback; see below |
| `SILO_NODE_KEY` or `SILO_NODE_KEY_FILE` | the key issued to the proxy's row ([proxy keys](#proxy-keys)) |
| `PORT` | its listen port, `8080` when unset |
| `SILO_CORE_SPKI_SHA256` | optional: pins the core's TLS key, as on a transcode node |
| `SILO_NODE_MAX_STREAMS`, `SILO_NODE_MAX_BANDWIDTH_KBPS` | optional: caps it declares for its row, which can lower the row's and never raise them ([registration](#registration)) |

It also needs what any proxy needs on its host: the media at the paths the
core's recipes name, FFmpeg, and a writable transcode directory. It needs no
`DATABASE_URL`, `REDIS_URL` or `SECRET_KEY`, opens no database and no Redis,
joins no event bus, runs no plugin host and writes no setting
(`TestCoreProxyStartsWithOnlyURLAndNodeKeyFile` starts one as a process with
those three variables and nothing else).

Startup, in order:

1. The environment is checked (`loadProxyNodeEnv`). A missing or malformed
   core URL or key stops the process. So does a plain-HTTP core URL that is
   not this host's loopback, unless `SILO_CORE_SPKI_SHA256` is set, which
   makes the connection TLS whatever the scheme says: every `/stream/v3`
   decision sends the viewer's access token to the core and brings a media
   path back, and a request signature keeps neither secret. There is no
   switch that allows it.
2. Variables a database proxy reads are ignored with one warning that names
   them and never shows a value: `DATABASE_URL`, `REDIS_URL`, `SECRET_KEY` and
   their `_FILE` forms, `SILO_NODE_URL`, `SILO_NODE_NAME`, `NODE_URL`,
   `NODE_NAME` (the key names the row here), `SILO_NODE_REGISTER` (a proxy
   that needs a key from its row cannot create the row),
   `SILO_NODE_PUBLIC_URL` and `SILO_NODE_GROUP` (an administrator sets both
   for a key-only proxy).
3. It reads its configuration document (`nodeconfig.NewProxyRemote`),
   retrying while the core does not answer or refuses the key. A document
   without a `proxy` section means the key is not a proxy's, and the process
   stops before it declares anything
   (`TestCoreProxyRejectsTranscodeKeyBeforeRegistration`): the key format does
   not say which kind of node it names. It then binds its port, before it
   declares anything or starts a loop. A second process started with a live
   proxy's key and port (a restart that misfired) stops there without sending
   the core anything (`TestDuplicateProxyThatCannotBindNeverReports`). Had it
   reported first, its new boot id would fence the live proxy's reports out
   for two minutes, and its last report, which lists none of the live
   proxy's sessions, would stand.
4. It declares the caps its environment declares with `PUT
   self/registration`, never `public_url` or `group`
   ([what a proxy key allows](#what-a-proxy-key-allows)), and sends the
   declaration again every minute; with nothing declared it sends an empty
   one.
5. Its log is shipped to the core (`POST self/logs`) at the capture level of
   the document, as a transcode node's is.
6. `corebackend.NewNode` assembles the server
   ([what a proxy serves from](#what-a-proxy-serves-from)) and `Start` runs
   its loops: the revocation sync, the reports with the stream telemetry
   sweep, the tracker's expiry, the capability snapshots and the resource
   sampler. The configuration is polled every 30 seconds.

On `SIGTERM` the listener drains, every loop ends, the delivery records no
report has carried go out with their sessions, the sessions are dropped, and
a last report lists none, so the core drops the proxy's records instead of
letting them expire (`TestNodeStopFlushesDeliveriesThenClearsItsSessions`).

A key-only proxy's health says `control: core`, `node_key_auth: true` and,
while the core refuses its key (`401` on any signed call, then on the
configuration read), `key_rejected: true`, which takes it out of routing. A
replaced key takes a restart with the new one. Its `/status` adds `core`:
the node id its key names, `key_rejected`, how many stream token keys the
document carries, whether it advertises `stream_token_ed25519_v1`, the grant
cache time and sync interval in effect, the grants it holds, and the last
report's time and outcome.

### What a proxy serves from

`proxy.Server` reads everything it serves from through interfaces
(`internal/proxy/backend.go`), so the serving code is the same whichever
source answers them. A database proxy answers each from the objects it was
always given (`internal/proxy/dbbackend.go`, and `mediagrant.go` for the
grant authorizer), wired in the proxy branch of `cmd/silo/main.go`. A
key-only proxy answers them from the core over its signed client
(`internal/proxy/corebackend`). `corebackend.NewNode` is the whole assembly
of one: `cmd/silo`'s `runProxyNode` calls it, and so does the cluster harness
(`internal/nodee2e`), so what the tests run is what starts.

| Interface | Asked for | A database proxy's answer | A key-only proxy's answer |
|---|---|---|---|
| `RuntimeConfig` | the live configuration, the proxy's row id, a forced reload | `nodeconfig.Watcher` | `nodeconfig.Remote` from `NewProxyRemote`: the configuration document |
| `SessionTracker` | counting sessions and recording deliveries | `nodesessions.Tracker`, writing to Redis | `nodesessions.NewReportingTracker`, read by the reporter (`SetSessionReports`) |
| `streamtoken.Verifier` | the stream token in a media URL | HS256 under `auth.jwt_secret` | `streamtoken.NewProxyVerifier` over the document's keys, the row id and the node key (`SetEd25519TokenVerifier`); no HS256 token is accepted |
| `ReceiptSigner` (`SetReceiptSigner`) | the receipt of a bandwidth probe | the same shared secret | `corebackend.Receipts`, signed with the node key |
| `GrantAuthorizer` (`SetGrantAuthorizer`) | the decision on a `/stream/v3` request | `storedGrantAuthorizer`: `proxyauth.Decide` over the access token's JWT, the login session in Postgres, the grant in Redis and the deny markers (`SetMediaGrantAuthority`, `SetStreamDeny`) | `corebackend.Grants` ([grant authorization](#grant-authorization)) |
| `PlaybackAdmission` (`SetPlaybackAdmission`) | whether a token route's session is denied | the deny markers (`SetStreamDeny`), which fail open | `corebackend.Revocations` ([revocation sync](#revocation-sync)), over the same `playback.OpenStreams` the server registers responses in |
| `RelayAuthority` (`SetRelayAuthority`) | which transcode node a relay goes to, and the credential that signs it | the node key registry and the move follower (`SetNodeKeys`, `SetTranscodeMoveFollower`) | `corebackend.Relay`: a relay permit from the core for each transport or artifact ([relay permits](#relay-permits)). Neither `SetNodeKeys` nor `SetTranscodeMoveFollower` is called: the proxy holds no node's key and follows no event bus |
| `SetArtifactMissCallback` | a download artifact gone from its origin node | `SetRemoteArtifactMissReporter`, the database transition | `corebackend.Artifacts.Report` |
| `SetDownloadBandwidthManager` | pacing download bytes | `SetDownloadBandwidth`, the manager over the shared Redis budget | `corebackend.NewDownloadBandwidth`, leasing from the core |
| `OwnNodeKeys` (`SetOwnNodeKeys`) | the proxy's own key, for its admin routes | the node key registry; the shared secret is accepted beside it | the key it was started with, and nothing else: a request signed with the shared secret, or its bearer, is refused |
| `SetIngressTokens` | the ingress token a provider plugin stamps | the plugin host's registry | an empty registry: every ingress token is refused |
| `SetKeyRejected`, `SetControlStatus` | health's `key_rejected` and `control` | not wired, `database` or `shadow` | the document's last read, `core` |

A setter of `backend.go` takes its seam over from the database object,
whatever order the setters are called in. The server keeps what only it can
check: after a `GrantAuthorizer` allows a request, the proxy still holds the
recipe to its own row (`routing_policy_unsatisfied` for a grant bound to
another proxy) and to the endpoint family.

What the interfaces add to the serving code:

- `PlaybackAdmission.Check` can fail. A token route then answers `503` with
  `Retry-After: 1` and no media, not the `410` of a denied session. The deny
  markers never fail it: a marker that cannot be read is not a denial.
- A relay is described by a `RelayTarget` (the transport or artifact, the
  playback session, the client's token or the grant's relay proof, the node
  the token names) and sent as the `PreparedRelay` the authority returns: the
  node URL, the keyring that signs every request of that relay including the
  segment acknowledgement, and optionally the token to hand the node in place
  of the client's. The request is signed after its headers are set. A
  `*RelayError` from the authority answers the client with its status (`410`
  as an ended session); a `401` is never passed on, and any other error is
  `502`.
- A keyring that implements `nodeauth.RequestSigner` signs a request itself:
  `nodeauth.SignWith` hands it the request and never asks it for a key, so a
  request it refuses is not signed with a node key instead
  (`TestPermitSignerNeverFallsBackToNodeKey`).
- A grant's login, relay proof and delivery proof travel with the request
  (`grantLoginFrom`), so the serve paths the grant routes share with the token
  routes bind the response to the login and relay under the proof.
- An artifact miss is reported with the client's download token as presented,
  and only for a token that names its artifact row.

### Shadow mode

A proxy that serves from the database can also run the key-based control
plane beside it, without acting on anything it learns, so an operator can see
whether the core's answers would carry that proxy before it depends on them.
It is `cmd/silo/proxy_shadow.go`, started from the proxy branch of
`cmd/silo/main.go` (`startProxyControl`).

#### Turning it on

Shadow mode is asked for by name: a proxy started with its usual database
settings (`DATABASE_URL`, `REDIS_URL`, `SECRET_KEY`, `SILO_NODE_URL`),
`SILO_PROXY_CONTROL=shadow`, `SILO_CORE_URL` and `SILO_NODE_KEY` runs in
shadow ([modes](#modes)). The last two are the variables a transcode node
starts from, read the same way: `SILO_NODE_KEY_FILE` may name a file holding
the key, and `SILO_CORE_SPKI_SHA256` pins the core's TLS key. Asked for
without both, or with a malformed value, the proxy does not start: it says
which variable is missing instead of quietly serving as a database proxy.
Once shadow mode has started, nothing it does can stop or fail the proxy.

A plain-HTTP `SILO_CORE_URL` off this host without `SILO_CORE_SPKI_SHA256`
logs a warning at startup, as on a transcode node: shadow reports carry
viewers' addresses and user agents, so the network to the core must be
trusted, or the URL must use HTTPS. The core URL is logged without any user
name or password.

1. Issue the proxy a key: `POST /api/v2/admin/nodes/{id}/key` on its row
   ([proxy keys](#proxy-keys)). The proxy keeps working with the shared
   secret meanwhile.
2. Set `SILO_PROXY_CONTROL=shadow`, `SILO_CORE_URL` (the API servers' URL as
   the proxy reaches them) and `SILO_NODE_KEY` on the proxy and restart it.
   The log says `shadow mode: this proxy serves from the database and also runs the
   key-based control plane`, with the node id the key names.
3. Watch the counters below and the proxy's `/status` until they are clean.
   To stop, remove `SILO_PROXY_CONTROL` and restart.

#### What it does

Every 30 seconds (`proxyShadowCheckInterval`) it:

- **Checks the key's identity.** The node id the key names must be the row the
  database watcher resolved the proxy to. Until it is, the shadow sends
  nothing that writes: a key copied from another node never declares or
  reports as that node. A different id counts as the field `node.id`.
- **Reads its configuration document** (`GET self/config`, with the last
  revision as `If-None-Match`), builds a config from it as
  `nodeconfig.Remote` would (the defaults, the document, then the watcher's
  normalizer), and compares each value in the [configuration](#configuration)
  table with the watcher's: the FFmpeg path, the transcode directory, the log
  level, format and quiet filter, the trusted reverse proxies and both
  download caps (`proxyShadowFields`). The row id is the identity check above.
  The capture level is not compared, since the proxy reads it once at startup
  and not through the watcher, and neither is the row's name, which is not the
  name a database proxy runs under. A document without the `proxy` section
  counts as the field `proxy`. A field counts only once it has differed in
  every check for two minutes (`proxyShadowMismatchGrace`): a settings change
  reaches the watcher on its event or its 60-second poll and the document on
  the next read, so a shorter difference is a change on its way.
- **Declares itself** (`PUT self/registration`) with the declaration it wrote
  to the database at startup (`nodedeclare.FromEnv`), again every minute, as
  a transcode node does, and at the next check after a failure. Both paths
  apply a declaration with the same `declareInTx`, so this changes nothing
  unless the row drifted from the declaration; when the core answers that it
  changed the row, that counts as the field `registration`.

While the identity check passes, it sends a report every second
(`nodecontrol.Reporter` with `SetShadow(true)`). The reporter runs under a
context of its own: a check that fails stops it, and so does the poster
(`shadowReportPoster`), which asks the identity check before every report
and sends nothing when it fails; the next check that passes starts it again.
A report carries the sessions and delivery
records of the proxy's Redis-backed tracker, read together
(`Tracker.ReportSnapshot` through `Reporter.SetSessionReports`), and its
stream telemetry read without a sweep (`Registry.Snapshot`), so the proxy's
own publisher is not disturbed. What a shadow report the core accepted
carried is acknowledged, as in real mode: a delivery record goes out once
per write and an ended session leaves the reports once its last record has,
so the reports show what a proxy without Redis would send. A report the
identity gate held back acknowledges nothing. The proxy still writes its
own records to Redis, so acknowledging changes nothing it serves. A report
too large for its bounds keeps the first sessions with their records
(`SessionReport.Limit`) and is marked truncated, which the core answers as
`partial`. The core
checks and fences each one and keeps nothing else
([shadow reports](#reports)) and answers what a real report would have
lost; the proxy counts such a report `partial`.

It does not ship logs to the core, and it calls no other route.

#### What it never does

The proxy serves, starts and reports health exactly as it does without shadow
mode:

- Nothing it reads is applied: the proxy runs on its watcher's config.
- Every call runs in the background with a 10-second timeout. A core that is
  down, slow, refuses the key (`401`) or the reports (`409`) is counted and
  logged, never retried in a way that holds anything up.
- It does not wire `proxy.Server.SetKeyRejected` (see [health](#health)), so a
  refused key never marks the proxy unhealthy, and it leaves the client's
  unauthorized hook unset.
- A panic in the checks or the reporter is recovered: it is counted in
  `silo_proxy_shadow_panics_total`, logged once with its stack, and shown as
  `stopped: "panic"` in `/status`, and the shadow stops until the proxy
  restarts.
- At shutdown it stops before the tracker's cleanup, canceling any call in
  flight, and waits at most five seconds. It sends no final report: the core
  discards shadow reports anyway.

#### What to watch

On the proxy's `/metrics`:

| Metric | Meaning |
|---|---|
| `silo_proxy_shadow_config_mismatches_total{field}` | Checks that found `field` differing for two minutes or more: a setting name from the table above, `proxy`, `node.id` or `registration`. Should stay flat. |
| `silo_proxy_shadow_calls_total{call, outcome}` | Calls by `config`, `registration` or `report`, and outcome: `ok`, `partial` (a report the core took, but a real one would have lost records of), `unreachable`, `unauthorized`, `forbidden`, `unsupported` (a core without the route), `conflict`, `refused`, `throttled`, `core_error` or `error`. |
| `silo_proxy_shadow_panics_total` | Panics that stopped shadow mode. Should stay zero. |

On the core's `/metrics`, `silo_node_shadow_reports_total{node, outcome}`
counts the shadow reports it accepted, found `partial` and refused, and
`silo_node_shadow_report_deliveries_dropped_total{node, reason}` the delivery
records real reports would have dropped.

The proxy's unauthenticated `/api/v1/health` carries `control: "shadow"`. Its
signed `/status` carries `shadow` (`proxy.ShadowStatus`): the key's
`node_id`; for each of `config`, `registration` and `report` the time and
outcome of the last call and when one last succeeded; `config_match`, whether
the last document gave every compared field the watcher's value; and
`config_mismatches`, the fields that count as mismatched now; `reporting`,
whether reports are being sent; `report_loss`, what the core answered a real
report with the last one's content would have lost; and `stopped`, `panic`
once a panic stopped the shadow. Neither carries a value of any field.

Warnings name the call and outcome, or the mismatched field, never its
values. The shadow's own warnings (configuration reads, registrations,
mismatches, partial reports) are logged at most every five minutes per kind
(`proxyShadowWarnInterval`); failed reports are logged by the reporter, at
most once a minute.

Mismatches surface only in the proxy's metrics, log and `/status`. The core
keeps nothing of a shadow report but its counters.

## Upgrade order

Each step depends on the one before it:

1. **Every API server.** A key-only proxy calls routes only a current API
   server serves, and the signing keys are created, redacted from settings
   reads and write-protected only by current ones. The primary does not
   create the signing keys while any live API server does not advertise
   that it protects them (see [signing keys](#signing-keys)), so issuing a
   key before this step leaves the proxy without Ed25519 tokens rather than
   exposing the row.
2. **Every transcode node a key-only proxy relays from.** A node must
   advertise `relay_permit_v1`, and the core must have stored that report, or
   `relay-permits` answers `409` and the relay fails with `502`
   ([issuing a permit](#issuing-a-permit)). Direct play needs no node.
3. **Issue the proxy's key** (`POST /api/v2/admin/nodes/{id}/key`). A running
   database proxy keeps working: the core signs to it with the key from then
   on, which a current proxy verifies ([rolling upgrade](#rolling-upgrade)).
   Running it as `shadow` first shows whether the core's answers carry it.
4. **Set the proxy's `public_url` and `group` as an administrator** if it
   had declared them, and release its locks
   ([moving a proxy's address or group](#what-a-proxy-key-allows)), then switch
   `SILO_PROXY_CONTROL` to `core` and restart it without its database
   variables.

Going back is step 4 undone: restart the proxy with its database variables
and `SILO_PROXY_CONTROL` unset. Every step is a restart with other variables
or another binary; nothing is migrated. What stays behind:

- **An issued key stays on its row.** No route takes a key off a row
  ([rolling upgrade](#rolling-upgrade)). A database proxy on that row keeps
  working, since the core signs to it with the key and a current proxy
  verifies it; a proxy binary from before proxy keys on that row is
  unhealthy (`node_key_unsupported`) until it is upgraded again or the row
  is deleted and created again.
- **The signing keys stay.** Once `auth.stream_signing_keys` exists, an API
  server from before it must not join the deployment again: it would show
  the private keys in its settings reads and let them be overwritten. Roll
  the API servers back only to a build that has the setting.
- **Outstanding tokens of the other kind end** at every switch, as below.

**Switching a proxy between `database` and `core` ends its outstanding
tokens.** A core mints a proxy Ed25519 tokens only while the proxy's stored
capability report advertises `stream_token_ed25519_v1`, which only a
key-only proxy does, and HS256 tokens otherwise. A key-only proxy verifies
only Ed25519 tokens, and a database proxy only HS256 ones, so the media URLs
clients hold for that proxy stop working at the switch, in either direction,
until the core's next capability probe and the clients' next playback plan.
Switch a proxy while it carries little playback, or expect its viewers to
restart playback once. Database proxies stay the default, and the
two kinds run side by side under one core
(`TestMixedFleetCompatibility`).

## Known limits and residual risk

- **No provider plugins.** A key-only proxy runs no plugin host, so no
  [network access](network-access.md) provider runs beside it and clients are
  never handed a provider origin for it. Its ingress registry is empty: a
  request that carries an ingress token is refused with `403`
  (`TestNodeRefusesForgedIngressHeaders`), and the `network-access` admin
  routes answer `503`.
- **A revocation can lag.** The revocation sync runs about once a second and
  a `/stream/v3` grant is reused for up to two seconds. Both are targets on a
  healthy core, not bounds during an outage: while the core cannot be reached
  nothing is revoked, open responses keep going, cached grants lapse and new
  sessions are answered `503` ([revocation sync](#revocation-sync)).
- **The download cap is per proxy while the core is away.** With the core
  unreachable each key-only proxy falls back to its own rate, so the total
  can approach the sum of the proxies' rates
  ([download budget](#download-budget)).
- **Replacing the proxy's key ends its tokens.** Media paths in its Ed25519
  tokens are sealed under the key, so tokens minted before a replacement do
  not open after it, whatever the signing keys' overlap; clients need a new
  playback plan (`TestSigningRotationAndProxyKeyReplacement`).
- **No drain.** A key-only proxy stops on `SIGTERM` as a database proxy
  does; it does not wait for its sessions.
- **Not in a node build.** A binary built as a transcode node only
  (`nodebuild.Node`) refuses to run as a proxy in any mode.
- **Placement is unchanged.** The planner picks a key-only proxy by the same
  rules as any proxy. One that cannot verify the token it would be sent (no
  signing keys read yet) fails that playback instead of being skipped, and
  one paired with a transcode node that does not advertise `relay_permit_v1`
  fails that relay with `502` ([issuing a permit](#issuing-a-permit)).
- **The grant cache time and sync interval are fixed.** The core sends
  neither `grant_cache_ms` nor `sync_ms` in a proxy's document, so every
  key-only proxy reuses a decision for up to two seconds and reconciles
  every second; strict mode (`grant_cache_ms` 0) has no setting that turns
  it on ([configuration](#configuration)).
- **A disabled proxy's key still works.** Disabling stops new placements
  only; to cut a key off, replace it or delete the row
  ([what a proxy key allows](#what-a-proxy-key-allows)).
- **A relay permit is not revoked.** It lapses within 35 seconds; a proxy
  stops asking for one as soon as its session is revoked
  ([what a permit allows](#what-a-permit-allows)).
- **A delivery proof outlives the proxy's part in a session.** A proxy can
  keep a session it was given from the idle sweep for up to 24 hours after
  its last `authorize` answer or token for it, and no other session
  ([delivery proofs](#delivery-proofs)).
- **Per-replica bounds.** The authorize, sync and viewer-path budgets, the
  512 download accounts a minute and the delivery key budget are counted on
  each API server, so a proxy that spreads its calls over several gets that
  many times each ([proxy-only routes](#proxy-only-routes)). A stolen proxy
  key can therefore ask for up to 2,000 grant reads per sync call at the
  sync budget's rate on every API server.
- **The viewer's access token reaches the proxy.** A `/stream/v3` request
  carries the viewer's own access token, a full-scope API credential and not
  one limited to that stream, and the proxy forwards it to `authorize` for
  every decision. So whoever controls a proxy host, key or no key, sees the
  access tokens of every viewer who plays through it and can call the
  core's API as those viewers until each token expires
  (`auth.access_token_expiry`, 8 hours by default) or its login session is
  ended (signing the device out, a password change), which `authorize` and
  every API route check. A key-only proxy does not widen this: a
  database-mode proxy receives the same tokens, and the route was designed
  that way so a viewer needs no second credential. What the key does bound
  is everything [it allows](#what-a-proxy-key-allows): the proxy cannot mint
  tokens or proofs, redirect its clients, or act as another node. Treat a
  proxy host as trusted with its viewers' sessions, and end those logins if
  one is compromised.
