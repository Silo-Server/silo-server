# Network access providers

Network access providers let an installed plugin give a Silo deployment an
overlay-network identity (Tailscale via tsnet first, NetBird later) so clients
reach it without port forwarding or a public reverse proxy. Phase one covers
one API server. Proxy nodes run no provider (see [proxy nodes](#proxy-nodes)),
and transcode nodes are never exposed because clients never talk to them. The plugin owns the overlay client
and reverse-proxies to the local Silo listeners; the server owns supervision,
per-instance state, the access path, status, and the admin API
([docs/network-access-api.md](../network-access-api.md)). Tracking issue:
Silo-Server/silo-server#1001.

```
                 overlay                       LAN / backend
 client ──► [plugin listener] ──► 127.0.0.1:8080  API server
              X-Silo-Ingress-Token                │ relay
                                                  ▼
                                                  proxy node ── transcode node
```

## Why a plugin

The overlay client (tsnet) updates on its own cadence; shipping it as a plugin
lets it release without a Silo release. The capability
`network_access_provider.v1` is provider-neutral so a second provider is a
second plugin, not a new server surface. Providers are discovered from the
manifest's typed descriptor (`network_access_provider.provider`, the stable
slug, and `display_name`) without launching the plugin.

## Resident contract

Plugins declaring `network_access_provider.v1` are *resident*: ingress must be
up before anyone can use it, so they do not start lazily on first RPC like
other plugins. The resident supervisor (`internal/plugins/resident.go`) owns
them:

- Started once the API listener is bound (`Service.StartResidents`), never
  from the boot-time lifecycle hooks, so a plugin cannot proxy to a listener
  that does not exist yet.
- Reconciled on every `OnLifecycleChange` (install, enable, disable, config
  save, auto-update, uninstall). A config save, or an update whose new
  package passed its checks, stops the process; the next reconcile starts it
  again.
- Restarted after a crash with exponential backoff from 1 s to 60 s plus
  jitter, reset after five minutes of stable running; parked as `failed`
  after ten consecutive failures until an admin restarts or reconfigures it.
  The plugin host's exit watcher reports the exit; the gRPC health probe
  still catches a hung process.
- Stopped before the HTTP servers drain (`Service.StopResidents`) so overlay
  ingress goes away first.
- Visible to admins as `runtime` on each installation and restartable through
  `POST /api/v2/admin/plugins/installations/{id}/restart`.

The predicate is a list of capability types
(`IsResidentCapabilityType`), so a later resident kind is one more entry.

The admin network access reads never launch a plugin either: a host whose
process is not running answers `unavailable` with the supervisor's last error,
and the admin fixes it from the Plugins page.

## Ingress token and access path

The server must know which requests arrived through a provider so stream URLs
and network sign-in can act on it, and it must learn that from
something a client cannot forge. Trusted-proxy CIDRs would not do: the
plugin's loopback source is indistinguishable from any other local proxy.

- On every start of a provider instance the host mints 32 random bytes, the
  *ingress token*, and hands it to the plugin through `RuntimeHost.GetHostInfo`
  over the plugin's private gRPC broker. Stopping the process revokes it. The
  token is in memory only (`internal/netaccess.Registry`) and so outlives
  neither the plugin process nor the server process; a stale token after a
  plugin restart is rejected until the plugin re-reads `GetHostInfo`.
- The plugin stamps `X-Silo-Ingress-Token` on every request it proxies, keeps
  `Host`, overwrites `X-Forwarded-Proto` with `https`, and sets
  `X-Forwarded-For` to the overlay peer. It also replaces any client value of
  `X-Silo-Ingress-Peer` with the overlay peer's IP when it can identify that
  peer on its overlay.
- `netaccess.Middleware` runs on all four listeners (API, Jellyfin, ABS and
  the proxy node's) before logging or any handler, and on the three that accept
  a provider also before client IP resolution. It validates the token in
  constant time, strips both ingress headers, and records `netaccess.Path`
  (the provider, its installation, and the peer when the provider named
  exactly one valid IP) on the request context. A peer header without a
  valid token is dropped unread, so a LAN or public client cannot name one.
  An unknown token is `403`; a request without the header is on the default
  path. The route inventory classifies it as infrastructure middleware: it
  never grants or changes authorization.
- `clientip` honours the forwarded address and scheme of a request with a valid
  token, whatever `clientip.trusted_proxies` holds, so an operator can narrow
  that list without keeping loopback for a provider. The token does not cover
  `X-Forwarded-Host` or `X-Real-IP`: the SDK's proxy contract has a provider keep
  `Host` and does not mention those headers, so a value could be the viewer's
  own. They count only when the peer is also in the list. Loopback itself is not
  always trusted: a raw TCP tunnel to the server also arrives from there and
  passes its client's headers through unchanged. A reverse proxy on the server's own
  host still needs its address in the list.
- The OAuth start accepts the overlay origins of providers currently
  connected on this host (`StatusCache.ConnectedOrigins`) as known start
  origins, next to `server.public_url`.

Downstream, `Path.Provider` keeps a client off proxy origins: a tailnet
client cannot reach a LAN proxy origin, and no proxy runs a provider, so a
provider path is always relayed by the API server.

A direct connection is a third kind of access path and never passes through a
provider plugin. The direct wrapper records `Path.Direct`, leaves `Provider`
empty, and sets the client address to the observed UDP endpoint. It first deletes
the forwarding headers and both ingress headers, so a direct peer cannot claim a
provider path or a peer address. `Path.IsDefault()` stays true for it, so provider
origin selection does not change. See
[Direct Connections](direct-connections.md#http3-request-path).

A status push is accepted only from the process holding the installation's
current ingress token. A push that was in flight when its process was
stopped, crashed, or replaced lands after the revoke and is dropped, so a
dead instance can never write a stale origin over the replacement's.

## Status

Plugins push status on every change through
`RuntimeHost.ReportNetworkAccessStatus`; the host keeps the latest per
installation in `netaccess.StatusCache` and logs state transitions only,
never `auth_url`. The admin API still asks the plugin directly (`GetStatus`,
`Connect`, `Disconnect`, ten-second timeout each) and writes the answer back
into the cache so the known OAuth start origins do not wait for the next push. Each
push and each read go through one converter
(`pluginhost.NetworkAccessStatusFromProto`) so the two views cannot drift.

`unavailable` is a host-side state a plugin never reports: it means the
process is not running or did not answer.

## Instance state and scopes

tsnet needs a persistent node key per overlay identity. State lives in `plugin_instance_state`, keyed by installation and
*host scope*, encrypted with GCM and row AAD bound to `<installation>:<scope>:<key>`
(see [secret-encryption.md](secret-encryption.md)). The scope is derived by
the host, never supplied by the plugin: `api` on the API server, the only
host that runs plugins. The same scope string is the `host.id` the admin API
reports, so the two never disagree. Limits: key ≤ 256 bytes, value
≤ 256 KiB, ≤ 256 keys per scope. Uninstall cascades; config test-runs
(negative installation ids) get no state. The API never returns instance
state. Empty values also use an encrypted, row-bound envelope; a plaintext
empty marker is rejected.

Each key carries a `version` column: 1 after the first write, one more after
each later write. `ReadInstanceState` returns it with `versioned = true`, and
version 0 means the key is absent. Every API server runs its own process of a
plugin against the one `api` scope, so a read-modify-write passes the version
it read as `WriteInstanceState.expected_version`: the write lands only while
the key is still at that version (0: the key must not exist), and otherwise
fails with `ABORTED` and changes nothing. Without `expected_version` a write
is unconditional. `WriteInstanceStateResponse.version` is the version just
written. The version check is part of the write statement and runs under
the scope's advisory lock, so two servers cannot both land at one version;
a create-only write fails with `ABORTED` when the key exists, and with
`RESOURCE_EXHAUSTED` when it does not and the scope is full. The version is
not part of the AAD. A database trigger, not the write statement, advances
the version on every update, so a write from a server on an older release
during a rolling deploy still moves it and a conditional write cannot land
over it. An update that sets the version higher keeps that value, so a full
restore, which carries the live server's rows with their versions, never
moves a key back to a version a running plugin already read.

## Proxy nodes

A proxy runs no provider. It holds only its node key
([proxy nodes](proxy-nodes.md)): no database to read the installations,
their configuration and their instance state from, and no plugin host. So a
proxy has no overlay identity, reports no `network_access` in its health, and
clients on a provider path are never handed a proxy origin: the API server
relays their media. Transcode nodes run none either: clients never talk to
them.

Nothing of a provider is left on the proxy side: the proxy listener has no
`network-access` routes and refuses every ingress token (its registry is
empty), and the API's admin status and commands address the `api` host
alone.

A provider slug names one provider per deployment. If two enabled
installations declare the same slug, the one with the lowest installation
id owns it: commands and status address that one, and the duplicate is
neither started as a resident nor listed; it is logged and skipped.
Other capabilities on a resident plugin cannot launch it lazily. This also
applies to excluded duplicates; capability RPCs may only reuse the
supervisor's running process.

## Single-API constraint

Two API replicas would both load the `api` scope and share one node key,
which the overlay treats as one node flapping between two machines. Phase one
therefore supports one API server; on every API host (`api` and `integrated`)
each replica keeps a unique process presence member in a Redis sorted set
(`cache.APIReplicaPresence`, 90 s TTL), independent of shared logical node names,
and logs a
warning at start when providers are installed and more than one live replica
is seen (best effort, no hard refusal). The census runs once per start, so
the warning appears in the log of whichever replica starts second, not the
one already running. During a rolling update from the previous release, which
writes its presence marker under a different Redis key, the warning may not fire.

Direct connections also terminate on one API replica. They share this process
presence marker and, while direct connections are on, count live replicas every
30 seconds. A Redis lease allows one holder to run the engine, renews every
30 seconds, and expires after 90 seconds; the holder stops the engine once its
last successful renewal is older than 60 seconds, and a fresh grant waits 90
seconds before the engine runs. Multiple replicas or a census error make new
direct connections unavailable while a valid holder can keep established sessions.
Without Redis, a single integrated process runs the engine without a census or
lease, and `server.mode = api` keeps the engine off. See
[Direct Connections](direct-connections.md#replica-census-and-lease).

## Discovery

A provider's API host also answers plain HTTP on overlay port 80 with a
redirect to its HTTPS API origin, so a client can find the server by its bare
overlay name; see [server-discovery.md](server-discovery.md#overlay-network-the-providers-short-name).

## Security notes

- `auth_url` is admin-only and never logged.
- The ingress token is per process start, delivered over the private broker,
  compared in constant time, and revoked on stop.
- Instance state is encrypted with row AAD and never leaves the server.
- Enrollment supports an auth key in plugin config, with the interactive
  `auth_url` as fallback.

## Out of scope for phase one

Funnel or any public exposure, multiple API replicas, NetBird. Login via
overlay identity is the network identity sign-in in
[external-sign-in.md](external-sign-in.md#network-identity): the middleware
only records the peer, and the provider's plugin decides who it is. The non-goals in [docs/non-goals.md](../non-goals.md)
apply unchanged: a provider proxies Silo's own listeners and nothing else.
