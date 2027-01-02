# Redis event bus

The nodes of one install tell each other about changes over Redis pub/sub:
settings, plugin and node-pool changes, revoked sessions, finished scans,
playback notifications, live log rows and websocket events.
`cache.RedisEventBus` in `internal/cache/redis.go` is the only code that
subscribes, and publishes everything except the playback control relay's
messages, which `cache.PublishEvent` sends with the bus's envelope and channel
name through the relay's own client. Without a Redis URL the bus is a no-op
and events stay in the process.

## Channels and database numbers

The bus has seven channels: `silo:catalog`, `silo:admin`, `silo:playback`,
`silo:logs`, `silo:events`, `silo:transcode-move` and `silo:playback:control`.
Code, logs and other documents use these names. `silo:transcode-move` carries
only the transcode move requests an API server publishes for a proxy that could
not reach a transcode node, so subscribers that react to every `silo:playback`
message never see them. `silo:playback:control` carries
only the playback control relay's addressed requests and replies
([playback control relay](playback-control-relay.md)).

A server also uses `silo:playback:remote` to wake devices waiting on another
node when their viewer's roster changes. It names the viewer and carries no
state. A Redis user without access to it still starts, and those devices notice
changes within a second. Once a server subscribes, those devices check the
database every five seconds instead, and the interval stays at five seconds if
Redis drops. A wake lost while Redis is down or reconnecting can delay a change
from another node by up to five seconds.

Redis scopes keys by database number but not pub/sub. A published message
reaches every subscriber of the channel on that server, whichever database
either connection selected. The bus therefore adds the database number of its
own connection to the name it gives Redis:

| `REDIS_URL` | Redis channel for `silo:admin` |
| --- | --- |
| `redis://host:6379` or `redis://host:6379/0` | `silo:admin` |
| `redis://host:6379/3` | `silo:admin@db3` |
| `redis://sentinel-1:26379/3?master_name=mymaster` | `silo:admin@db3` |

The number is the one the bus's connection selects. A `redis.db` setting with a
value replaces the number in a saved `redis.url`, so a saved
`redis://host:6379/3` with `redis.db` 5 gives `silo:admin@db5`. `REDIS_URL`
supplies the whole connection, and a process started with it does not apply
`redis.db`.

Installs that share one Redis server on different database numbers then keep
both their keys and their events apart.

## Subscriptions behind Sentinel

A URL with a `master_name` parameter names a Sentinel deployment, and the bus
connects to the master Sentinel names. go-redis sends commands to a new master
on the next connection it opens. It moves a subscription only when that
subscription's connection breaks, and a master that freezes or drops off the
network leaves the connection open. The bus would then publish to the new
master and keep listening to the old one.

For a Sentinel URL the bus reads each subscription itself, in
`listenToMaster`. Every receive has a 10 second deadline, and a ping every 3
seconds makes a healthy master answer within it. When the deadline passes,
go-redis drops the connection, and the bus redials until it has a connection
to the master Sentinel names, on which go-redis subscribes again. Redis
pub/sub does not replay, so events published while a subscription is between
masters do not reach that node.

A single-server URL keeps go-redis's `pubsub.Channel()`. There is no other
server to move to.

## Invariants

- A subscription runs on every node, the publisher's included. Work that must
  happen once per event observes the publish on the node that made it:
  `cache.ObservedEventBus` hands each event its process publishes to its
  observers, with or without Redis. The smart collection count refresh after a
  scan works this way. [Plugin event delivery](plugin-event-delivery.md) gets
  the same guarantee from its own hub's envelopes.
- Publish and subscribe through `RedisEventBus`, or publish with
  `cache.PublishEvent` when a caller needs its own client. A `PUBLISH` or
  `SUBSCRIBE` sent on a go-redis client directly uses the bare name and reaches
  every install on the server.
- Database 0 keeps the bare name. Builds from before the scoping use the bare
  name on every database number, so nodes of a database 0 install on old and
  new builds still exchange events. Scoping database 0 would end that.
- Changing the name a database number maps to splits an install whose nodes
  run mixed builds: events stop crossing between old and new nodes for as long
  as the builds differ. Two events have no other delivery path. A node that
  misses `user_sessions_revoked` keeps serving its cached Jellyfin-compatible
  sessions for that account, and one that misses `node_pool_changed` keeps its
  old node list until it restarts or a node change is made through it. The
  scoping itself had this effect on installs on a non-zero database number.
- A publish gives up at its caller's deadline, or after 20 seconds at most. The
  bus client's sockets honor context deadlines, and `RedisEventBus.Publish` adds
  the 20 second limit for background jobs, whose context can run for hours.
  Without both, a Redis that stops answering holds a publish for the read
  timeout in `redis.url`, which can be unlimited. With the default timeouts,
  go-redis's retries take up to about 20 seconds.
- A publish that gave up may still be delivered. Once Redis answers again, it
  runs any command it had already received. An event is lost when the connection
  breaks first, or when the publisher had no open connection to send it on.
- Catalog events also end stale serving of the shared Home rows. Each node
  keeps its own catalog revision, so a node that misses another server's
  catalog event serves its cached rows for up to an hour after they were
  built instead of 15 minutes, and a row can show a title's old name, rating
  or ranking. Past 15 minutes, the server checks the whole row against
  current library membership for every viewer. It rebuilds the row if any
  title has left, so See All never mistakes a shortened page for the end
  of the list. Collection rows, rows containing episodes and rows for
  profiles with maturity limits expire at 15 minutes.
  `metadata_updated`, sent when a library metadata refresh ends, drops every
  cached Home row on each node at once. Do not send it for a single item;
  `catalog_item_changed` handles that.
- Keep every Redis channel name under `silo:`. A Redis ACL user can be granted
  channels by pattern (`&silo:*`), and the Redis connection check refuses a
  user who is not granted every channel
  ([admin settings](../admin-settings-api.md)). A user granted the channels
  by name has to be granted every channel listed above.
- A Sentinel subscription has to notice a silent master by itself. Read
  through `pubsub.Channel()`, it stays on a master that froze for as long as
  the connection stays open.
- The redial of a Sentinel subscription runs outside the receive deadline and
  under a context that `Close` ends. Inside the deadline, a Sentinel lookup
  slower than the deadline is taken for a silent server and never completes.
  Without the context, `Close` waits for the redial of each subscription in
  turn. With it, `Close` waits for the attempt in flight, which go-redis does
  not interrupt.
- A Sentinel URL keeps its read timeout. A redial has no deadline of its own,
  so the read timeout is what ends a handshake with a frozen master. Without
  one the redial never returns and holds the subscription's lock, which
  `Close` needs.
- `Subscribe` refuses a subscription once `Close` has begun. `Close` takes the
  list of subscriptions once, and one added later would never be closed.
