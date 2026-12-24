# Transcode node failure detection

The health sweep (`internal/nodepool/health.go`) checks every node every 30
seconds. A node that dies between sweeps still looks healthy until the next one,
and every API server keeps choosing it. This note covers how an API server notices
a dead transcode node sooner than that, and what bounds the time a call to it can
take.

## Connect bound

Playback's calls to a transcode node use the shared node transport in
`internal/transcodeproxy/client.go`: transcode start, capability reads, and the
manifest and segment relays, on both the native and the Jellyfin-compatible
paths. The stop request in `internal/playback` has its own client. Both bound
opening a TCP connection, name resolution included, at
`nodepool.NodeDialTimeout` (3 seconds).

Other node calls, such as trickplay and chapter-thumbnail extraction, media
sampling, download preparation, and the admin node actions, still build their
own clients with Go's 30-second default and do not report failures.

A request can also go out on a pooled connection that was opened before the node
died, where the connect bound never applies. On Linux the same dialer sets
`TCP_USER_TIMEOUT` to `nodepool.NodeUnacknowledgedTimeout` (10 seconds): data sent
to the node that goes unacknowledged that long fails the connection with
`ETIMEDOUT`. Other platforms have no such bound.

Neither bound is a response timeout. A node may take a long time to answer a start
or a manifest request it has to rebuild, and a segment streams for as long as the
viewer downloads it; a live node acknowledges the request at once, and the API
sends nothing that needs acknowledging while it receives. The request context of
each call bounds the wait for an answer, and the liveness watch below catches a
node that will never send one.

## Hung nodes

A node whose process is stopped, deadlocked, or otherwise not serving while its
host stays up passes both bounds: its kernel accepts connections and
acknowledges requests, so nothing fails, and nothing answers. A response
deadline cannot tell it from a node that is slowly rebuilding a transcode.

`transcodeproxy.DoNode` asks the node instead. Once a call has waited 2 seconds
for response headers or a pending body read, it probes the node's
unauthenticated `/api/v1/health` endpoint, and probes again every 3 seconds
while the call keeps waiting. Any HTTP answer to a probe means the process
is serving, and the call keeps waiting, however long the node takes. A probe
that gets no answer within 2 seconds is retried at once, so one lost packet
does not condemn a live node.
A node that misses both is hung: the call is canceled and fails with
`nodepool.ErrNodeNotAnswering`, which `nodepool.IsConnectFailure` counts as a
failure to reach the node. A hung node is found about 6 seconds after the call
that first waits on it. A probe this host could not send (a name that does not
resolve, local socket exhaustion) counts as neither an answer nor a miss, for
the same reason those errors never mark a node.

Concurrent calls waiting on one node share one probe. A node found hung is
remembered in the process until it answers a probe or sends response headers
or body data. Calls to a remembered node probe at once instead of waiting out
the grace and take one missed probe as proof, so its other sessions find out
within one probe timeout.

Only reads in progress are watched. Between reads, including while the relay
writes to a slow viewer, no watch runs. Each read starts its own grace period;
health probes, missed-probe rules, and the remembered hung state are shared
with the header watch.

The watch covers the native API relay, the Jellyfin-compatible manifest fetch
and segment relay, the native transcode start, and the proxy relay. Before
headers, the API marks the node unreachable like any other failure to reach
it. The native relay then moves the transcode (see
[restart-resilient playback](restart-resilient-playback.md#transcode-node-lost-under-the-api-relay)).
The proxy answers `502` at once, and the client replans. A Jellyfin client
receives `502` if its segment request fails before headers. After headers, a
hung body read fails with `nodepool.ErrNodeNotAnswering`. The relay aborts the
partial response, as it does for any body copy error while the viewer's request
is live, so a chunked client sees a short body rather than a clean end. The
response cannot move to another executor. All three relays warn
with the node and playback session unless the viewer's request is canceled.
The next native API request finds the remembered hung node through the header
watch and can move the transcode through the same recovery path. A proxy-origin
stream needs a client replan, whose own probe of the session's nodes leaves the
hung node out.
A Jellyfin client receives the partial segment response and needs to retry or
replan playback.

## Marking a node unreachable

A call that cannot reach a node reports it through
`nodepool.ReportConnectFailure`. That covers a dial error (refused, timed out, or no
route) and an open connection that failed with `ETIMEDOUT` because the node stopped
acknowledging. These do not count:

- an error after the connection opened;
- an HTTP error status;
- a caller that gave up;
- local socket or descriptor exhaustion (`EMFILE`, `ENFILE`, `EADDRNOTAVAIL`,
  `ENOBUFS`);
- a name that fails to resolve, since the lookup runs against this server's
  resolver and a resolver problem would otherwise mark every node.

The report marks the node unhealthy in this process's pool, so the planner skips it
for new sessions and replans at once. The database row and the admin node list
keep the last sweep's result until the next sweep. The node configuration
reconciliation rebuilds the pool from those rows every few seconds, so the pool
keeps its own set of marked URLs and applies it to every rebuild; a successful
health result for the node, or the node leaving the pool, clears its entry.

A mark must not keep a healthy node out for a whole sweep interval. The health
checker rechecks a marked node right away, then up to twice more five seconds
apart. The first successful recheck or sweep puts it back, so a node that
answers loses milliseconds of selection to one transient error. A recheck holds
the node's check lock, like the sweep and the check a drain announcement starts,
so it cannot overwrite a newer result. A successful recheck is published and
stored like a sweep result, drain state included: the reconciliation cannot
restore an older failed sweep over it, and a node that comes back draining takes
no new work. A node that fails every recheck stays out until a sweep finds it
answering.

After a failed start, or a Jellyfin-compatible start whose first manifest fetch
fails, the start paths send the node a stop request in case it started the job.
When the node could not be reached, that includes a failed name lookup, the stop
runs in the background instead, so the next candidate is tried at once and a node
that answers again by then still drops the job. The stop first deletes the
transport's node recipe, but keeps one that names another node URL, so a
background stop that lands after the next candidate wrote its card under the
same Jellyfin-compatible transport id leaves that card in place
([recipe lifecycle](transcode-nodes.md#recipe-lifecycle)).

A relay that cannot sign a request to a node (no key issued, or no node
registered at the URL any more) answers its client as the node being
unavailable, moves nothing, does not mark the node, and publishes no move
request: a replica whose key registry is empty or stale signs for no node, and
treating that as a dead node would move healthy transcodes from node to node.
A start that cannot sign for a candidate goes on to the next one, as any failed
start does. A node that answers a relay with `401` is alive; the relay answers
its client as the node being unavailable and moves nothing.

Name lookups are the one difference between the two rules: a failed lookup counts
as unreachable for the stop, but never marks the node.

## Nodes that answer but cannot serve

A transcode node's health answer carries `node_control_version` and, while the
API refuses its key, `key_rejected: true` (see
[transcode nodes](transcode-nodes.md#drain-and-health)). The health check
(`nodepool.CheckNodeReport`) treats a transcode node whose answer lacks the
version, a binary from before nodes took their configuration and authority
from the API, or that reports `key_rejected`, as unhealthy: placement skips it
exactly as it skips a node that does not answer. The answer's resources, build
and drain state are still recorded, and the `stream node unhealthy` warning
names the reason (`unreachable`, `key_rejected` or `node_control_unsupported`).

A node that cannot reach the API keeps serving the sessions it runs, which need
no call. It cannot rebuild a lost session (`503`), resolve a progressive remux
(`503`), or open a new job's source (`503`), and a job whose grant the API
cannot renew before it expires ends. Its reports, log batches and drain
announcements fail and are retried or logged; its configuration stays as last
read.

## Other API servers

The API server that saw the failure publishes `node_unreachable` on `silo:admin`
with the node URL. Each API server that receives it marks the node in its own pool
and rechecks it from there. It does not publish the event again. A node that one
API server cannot reach but another can is marked on the second only until its
own recheck answers.

The event payload names the announcing process. The bus delivers an API server's
own announcement back to it, and the server ignores it: it already marked the node,
and its recheck is the newer evidence. A peer's report is always applied.

### Each server's own verdict

Every API server sweeps every proxy and transcode node and writes the result to
the same `stream_nodes` row, so the row holds the verdict of whichever server
checked last. Placement does not follow it. Each pool keeps the verdict of this
process's own last check across rebuilds (`internal/nodepool/own_health.go`),
until the node leaves the pool or its URL changes. The row's verdict counts only
for a node this process has not checked yet, such as after a restart. A server
with a broken route to a node, or a `SECRET_KEY` that cannot read a proxy's key,
therefore loses that node for itself only.

A row that contradicts the pool's own verdict starts one check of the node from
this process, once per stored result. Results stored while that check still waits
for another one to finish share it, so checks of a node that never answers here
cannot queue up and hold back the sweep:

- The row says unhealthy: the node stays placed until the check answers. The check
  itself takes at most 5 seconds, but first waits for any other check of the node
  still running in this process, including storing that result. A dead node
  usually leaves placement on the other servers within one reconciliation and one
  check of the first server's sweep finding it. Until the check answers, the pool
  also keeps the load, drain state and check time from the node's last answer,
  because a failed check stores zeros over them.
- The row says healthy: the node stays out unless the check answers. A failed
  check is not stored, or the two servers would keep contradicting each other.

The admin node list shows the row. While one server cannot reach a node, the
list can show it as unhealthy for a few seconds after each of that server's
sweeps, and as healthy the rest of the time. The server that cannot reach it logs
a `stream node unhealthy` warning with the reason when a check takes the node out,
and `stream node unhealthy for this server while its stored result is healthy` once
per outage, so look for either rather than for a warning on every sweep.

## Known gaps

- The Jellyfin-compatible transcode start and other node calls (capability
  reads, completion acknowledgements, stops) do not use the liveness watch.
- A sweep that checked a node just before it died can publish it healthy after a
  failed call marked it. The next failed call marks it again.
- A node that is alive but too loaded to accept a connection within the bound is
  treated as dead until it answers a recheck.
