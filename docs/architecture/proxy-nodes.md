# Proxy nodes

How a media proxy node works when it holds its own node key instead of the
shared secret.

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
