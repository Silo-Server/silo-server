# Proxy nodes

A proxy node (`MODE=proxy`) serves media to clients for the API servers:
direct play, remux, prepared downloads, subtitles, and the relay of what a
transcode node produces. Clients reach proxies directly; they never reach a
transcode node.

A proxy is a full member of the deployment. It reads the API servers'
Postgres and Redis, holds `SECRET_KEY` and `auth.jwt_secret`, verifies stream
tokens itself, and loads the node credential registry so it can sign its
relays to transcode nodes. [Worker HTTP contracts](worker-http-protocol.md)
describes its routes, [network access](network-access.md) the provider plugins
that run beside it, and [transcode nodes](transcode-nodes.md) the node keys and
signed requests this document builds on. Paths are repository-relative.

"The core" below means the API servers.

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
routes. Issuing a key changes three things.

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
  id (`KeyRegistry.LoadedNodeKey`, which never reloads). No setting carries
  the key and no restart is needed.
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
  it. The proxy reloads its keys for that request (`ReloadNodeKey`, at most
  once a second however many such requests arrive) and checks once more before
  it answers `401`.
- A proxy without the shared secret accepts its own key only.

Rotation therefore takes effect on the API server that issued the key before
the route answers, on the proxy at that server's next request, and on every
other API server when `node_pool_changed` or its next reload reaches it. In
between, an API server that still holds the replaced key gets `401` from the
proxy.

### Proxy to core

`nodecontrol.RequireNode` admits a proxy that has a key: it authenticates the
caller by the key its row holds and says nothing about the kind of node. The
kind is checked by `nodecontrol.RequireNodeType`, which reads it from the
caller's row, never from the request:

| Routes under `/api/internal/nodes/` | Callers |
|---|---|
| `self/config`, `self/registration`, `self/report`, `self/logs` | transcode nodes and proxies |
| `self/resolve`, `self/sources/open`, `sources`, `self/revoke-recipes`, `self/address`, `self/pairing`, `self/health-changed` | transcode nodes |
| `self/proxy/…` | proxies; none exist yet |

A key of the other kind gets a plain-text `403`, logged at most once a minute
per node. A proxy without a key gets `401` everywhere, as before. In
`internal/api/router.go` every route under `self/` sits in one of the three
groups, so a new route is for both kinds only when it is put in that group on
purpose.

No proxy calls these routes yet. `self/config` answers `404` for a proxy row,
which has no configuration document.

### Health

A proxy's `/api/v1/health` carries two fields the core reads only when the
proxy's row holds a key:

- `node_key_auth`: the proxy verifies requests signed with its own key. A
  proxy binary from before proxy keys omits it.
- `key_rejected`: the core refuses the proxy's own signed calls. Only a proxy
  that depends on those calls reports it (`proxy.Server.SetKeyRejected`);
  nothing wires it yet. A proxy that still serves from the database must not,
  or an API server too old to know proxy keys would take it out of service
  during an upgrade.

A proxy with a key that omits `node_key_auth` is unhealthy with the reason
`node_key_unsupported`, and one that reports `key_rejected` with
`key_rejected`. Both are logged with their detail, and routing skips an
unhealthy proxy. Neither field changes anything for a proxy without a key.

### Rolling upgrade

A proxy binary from before proxy keys verifies with the shared secret only,
so it refuses every request the core signs once its row holds a key. Its
health check is unsigned and would stay green while capability reads and
reloads failed. Two things keep that from happening unnoticed:

- The issue route asks first. `NodeHandler.IssueAdminNodeKey` runs the proxy's
  health check and refuses with `409` (`nodepool.ErrProxyKeyUnsupported`) when
  the proxy answers without `node_key_auth`. A proxy that does not answer is
  not refused: a proxy that is to run on its key alone needs the key before it
  can start, so there is nothing to ask.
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

No route takes a key off a row. Deleting the proxy's row and creating it again
does, and so does upgrading the proxy.

### What a proxy key allows

A holder of a proxy's key can act as the core towards that proxy's admin
routes (read its capabilities and status, make it reload, re-probe, and
connect or disconnect its network access providers) and as that proxy towards
the core's routes for both kinds: declare the fields of its own row, and post
reports and logs under its own id. It cannot call a transcode node's routes,
sign for another node, or mint or verify any token.

While a proxy also holds the database credentials and `SECRET_KEY`, its key
isolates nothing: such a proxy can read every node's key and the shared
secret. A key separates a proxy from the rest of the deployment only once the
proxy holds no other credential, which no proxy does today.

## Stream tokens

A proxy that holds the shared `auth.jwt_secret` can mint any stream token, so
the secret cannot leave the core's trust boundary. `internal/streamtoken`
therefore has a second token format that a proxy can check but not mint. It is
a library only: no server mints or accepts it yet, and the HS256 token stays
exactly as described in
[media paths in stream tokens](worker-http-protocol.md#media-paths-in-stream-tokens).

Both formats sit behind `streamtoken.Signer` and `streamtoken.Verifier`.
`NewHMAC` wraps today's `Sign` and `Verify` unchanged.

### Format

An Ed25519 token is a JWT with header
`{"alg":"EdDSA","kid":"<key id>","typ":"JWT"}`, signed with an Ed25519
private key that only the core holds. A kid is 1 to 128 bytes of
`[A-Za-z0-9._:-]`; the signer, the verifiers and the key set apply the same
rule. The claims are the usual `Claims` with these rules:

- `renid` (`RoutingEgressNodeID`, the claim proxies already check against
  their own row id) must name a proxy.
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

Key storage, rotation and which servers mint this format are not decided
yet; the library holds keys in memory only.
