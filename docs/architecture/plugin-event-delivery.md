# Plugin event delivery

`plugins.EventDispatcher` (`internal/plugins/event_dispatcher.go`) delivers
host events to plugin `event_consumer.v1` capabilities whose manifest
`subscriptions` list the event's name. Once an event is stored, it reaches
each subscribing installation at least once across the cluster unless every
attempt fails, with a stable `event_id` that plugins can deduplicate on. One
plugin process handles each attempt, on whichever API server claimed it.
Deliveries are not ordered.

## Where events come from

Only the API server that produced an event stores it, so the number of API
servers does not change how often a plugin hears of it.

The dispatcher reads envelopes published on the `events.Hub`. Each hub also
relays other nodes' envelopes to its local subscribers; the dispatcher takes
only envelopes whose `SourceID` is its own hub's, and skips `V2Only` ones.
`RuntimeHost.PublishEvent` puts plugin-published events on the hub too, on
`ChannelPlugins`.

The hub keeps `ChannelPlugins` envelopes on the server that published them:
no websocket client receives that channel, and every other server's
dispatcher would drop them. Before it builds a plugin event's envelope,
`RuntimeHost.PublishEvent` asks the hub whether the event could have
subscribers (`Hub.PluginEventWanted`, answered from the dispatcher's index),
so a plugin event nobody subscribes to is not encoded or published.

`RuntimeHost.PublishEventTo` addresses an event to one plugin and
`RuntimeHost.PublishEventToInstallation` to one installation. Any plugin may
address any other, and all three publish calls share one rate limit per plugin
process. The producing server applies the target when it picks the
subscribers to store the event for. A target that its subscriber index does not
list, because it is not installed, is disabled or does not subscribe to the
event, gets no row, and the call still succeeds: publishing does not report
whether anyone receives the event. A target disabled after its row is stored,
or while the index still lists it, is retried like any other delivery.
Targeting an installation needs no agreement between servers during a rolling
upgrade: the envelope never leaves the producing server, a stored row already
names its installation, and a server without the call answers `Unimplemented`
and publishes nothing.

It does not read the [Redis event bus](redis-event-bus.md). Bus event types
are internal cache and coordination signals, not a plugin contract, and
Redis hands every message to every node.

## Which events plugins receive

Plugins receive only the events in the SDK's catalog
(`silo-plugin-sdk` `pkg/pluginsdk/events`, documented in its `docs/events.md`)
and plugin events (`plugin.<plugin_id>.<name>`). The subscriber index leaves
out any other name a manifest lists, so an internal event such as
`user_state.changed` never reaches a plugin.

Every identifier in a catalog payload is a JSON string. The host's
payloads are shared with the events socket, where some numeric IDs, such as
a scan's `library_id` or a job's `created_by_user_id`, stay JSON numbers (the
catalog channel's events already send `library_id` as a string), so the
dispatcher converts them: a top-level
`id` or `*_id` field holding a number becomes its decimal string, and zero
becomes absent (a job the server queued itself has no `created_by_user_id`).
`notification.created` also gets the envelope's account as `user_id`,
because profile IDs repeat across accounts.

For `session.started`, `session.paused` and `session.resumed`, the plugin's
live row uses `content_id`, `series_name` and `episode_name`. Its `media_title`
and `media_type` describe the catalog item linked to the file. For a TV episode
these are the show's title and `series`; both are empty when the file has no
linked catalog item. The producing server passes that item to its local
dispatcher alongside the WebSocket payload. A stopped event carries the
playback history entry when the server could read it.

Then `events.Project` rewrites the payload into the catalog's public shape:
the fields of the SDK payload type and nothing else, in nested objects too
(a session, a history entry, a notification's `reason_flags`). A field the host adds
for its own clients therefore stays off the plugin contract until the SDK
type adds it. An event whose payload doesn't fit its catalog type, such as a
number where the catalog has a string, is logged and not stored.

`TestEventCatalogMatchesProducers` (`internal/plugins/eventcontract`) runs what each producer publishes through
that conversion and fails when a producer change drops or retypes a catalog
field, or when the SDK catalog gains an event without a producer case.

The index check happens before queueing, so events no plugin subscribes to
cost a map lookup and never take a place in the intake queue. An envelope
keeps its `EventID`.

## Outbox

The producing server writes one `plugin_event_deliveries` row per
subscribing installation and wakes its delivery loop. Every API server runs
that loop. It claims due rows with `FOR UPDATE SKIP LOCKED` inside a
`MATERIALIZED` CTE, which counts the attempt and pushes `next_attempt_at` out
by a two-minute lease. It then calls `HandleEvent` on its own process for the
installation. Starting the plugin may take up to a minute, and the call has
the host's 10-second event timeout.

| Outcome | Row |
| --- | --- |
| Success | Deleted, even when the server began shutting down after the plugin answered. |
| Error, timeout, or the installation disabled or gone on this server | Due again after 10 s, 30 s, 1 min, 3 min, then 15 min. |
| Error after the last delay | Deleted and logged. |
| A payload that is not a JSON object | Deleted and logged. |
| The server dies or shuts down mid-delivery | Claimed again by any server once the lease runs out. |

Uninstalling a plugin deletes its rows through the foreign key, and a row for
an installation uninstalled since the producer listed its subscribers is
skipped rather than failing the other rows' insert. A disabled
installation is retried rather than dropped because the delivering server's
installation cache can lag an enable made on another server.

Besides being woken, each server polls for due rows every 10 seconds. That
picks up retries, rows whose producer had no free delivery slot, and rows
whose claimer died. `Stop` writes the events still queued, including those
published while the server drains its requests after its context ended.

## Invariants

- Never deliver plugin events from a bus subscription or from relayed hub
  envelopes. Every node receives those, and each would deliver the event
  again.
- Only catalog and plugin events reach plugins, in their projected shape.
  Delivering another name, or a payload that skipped `events.Project`, makes
  an internal detail part of the plugin contract.
- Catalog payload IDs are strings. Change a producer's ID to a string on the
  events socket and the conversion leaves it alone; add a numeric ID under a
  name other than `id` or `*_id` and projection refuses the event.
- A claim must stay a `MATERIALIZED` CTE. As
  `id IN (SELECT ... LIMIT n FOR UPDATE SKIP LOCKED)` the planner may run the
  subquery more than once and claim more than `n` rows.
- The lease outlasts the delivery timeout, or a slow delivery is claimed by a
  second server while the first is still running. Starting a plugin is shared
  by its callers and ignores their deadlines, so the dispatcher stops waiting
  for it at its own deadline.
- Finishing a delivery is guarded by the attempt count its claim returned. A
  server whose lease ran out and whose row another server claimed since
  neither deletes nor reschedules that row.
- `payload` is `json`, not `jsonb`: `jsonb` refuses a `\u0000` escape, and one
  such payload would fail the whole insert for every subscriber.

## Limits

- An event is lost before it is stored when its server dies first, when the
  intake queue (1024 events) is full, or when the outbox write fails.
  Envelopes wait in the hub's 64-envelope buffer for the dispatcher, and
  `Hub.Dropped` counts the ones it drops; once the server's context has
  ended, they are dropped with a log line.
- Each server delivers four events at a time across all plugins. A plugin
  that hangs holds a slot for 10 seconds per attempt, or a minute when it
  will not start, so its backlog delays other plugins' events.
- A server stores the events it produces by its own subscriber index. After
  a plugin is installed or enabled on another server, it learns of the change
  from `plugins_changed`, which that server publishes before its slower
  lifecycle hooks. Events it produces in the meantime, a Redis round trip or
  up to a minute when the message is lost, miss the new subscriber.
- One process sees each event, so a plugin that keeps per-process state
  cannot use events to keep every process's copy current.
- During a rolling upgrade, servers on older builds still deliver internal
  event names, unprojected payloads and numeric IDs until they are replaced.
  A row an older build stored and a newer server claims goes through the
  catalog check and the conversion again at delivery: a name outside the
  catalog is dropped, a catalog event is delivered in its public shape, and a
  notification, which the older build stored without its account, is dropped.

## Plugin contract

The SDK documents what plugin authors can rely on: the event catalog and
payloads in `silo-plugin-sdk`'s `docs/events.md`, `HandleEventRequest.event_id`,
and the "Receiving events" section of its `docs/runtime-host.md`.
