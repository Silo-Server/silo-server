# Live stream allowances and priority

A source allows a fixed number of connections (`tv_sources.stream_limit`). When every
connection is in use by a watched channel, an administrator decides which streams go first. It builds on
[Admission and limits](tv-channels.md#admission-and-limits).

## Concepts

- **Reserved stream.** One of an account's first live streams, up to its reserved count. It has
  first claim on a connection. The connection is not kept empty while the account isn't
  watching. The count is set on the user and never on an access group.
- **Standard stream.** A live stream past the reserved count. It plays while there is room
  and gives way to every reserved stream. The API, the database and the code call it
  `conditional`.
- **Priority.** A number from 0 to 100, set on the user and never on an access group. Higher
  goes first. It applies to the user's reserved and standard streams alike.

A stream's rank compares its kind first, then the priority. A reserved stream at 0 ranks above a
standard stream at 100.

A start may end a channel only if it ranks strictly above it. Equal ranks never end each other.

Streams are counted by account.

## Settings

| Setting | Where | Default | Storage |
| --- | --- | --- | --- |
| Standard live streams | Access group, user override | Unlimited | `conditional_live_streams`, replaces `max_live_streams` |
| Reserved live streams | User only | None | `users.reserved_live_streams`, new |
| Live stream priority | User only | 50 | `users.live_stream_priority`, new, 0 to 100 |
| Tie rule | Live settings, whole server | Fewest viewers | `tv.live_tie_break`, new: `fewest_viewers` or `oldest` |

The reserved count is a number, and 0 is none. It cannot be unlimited: every source has a limit, so
that would let one account claim every connection. For the standard count, -1 is unlimited and 0 is
not allowed. It inherits from the access group. Unlimited means that the account has no limit of its
own; the source's limit still applies. An account's live streams are limited to the two added
together.

An access group has no reserved count, because it would be easy to misread and to give out too
freely. "2 reserved" on a group reads as two connections shared by its members, but it would be two
for each member. Reserved streams mean something only while few accounts have them.

`max_live_streams` is removed. Its migration carries the value over as the standard count, with 0
(unlimited) becoming -1 and a null user override staying null. The reserved count starts at 0, so
an account's limit does not change. The column has not shipped in a public release.

The defaults change nothing: every stream is standard at 50, so none ranks above another. The
first reserved stream or changed priority an administrator sets takes effect at once.
`max_streams` still caps live and library playback together.

## No live streams

An account whose two counts both come to 0 has no live channels. An access group that allows no standard live
streams therefore hides them from every member who has no reserved streams of their own. The lineup, the guide, search and
tune answer as if they did not exist, whatever sources the account, its access group or its
profiles were given (`viewer.noLive` in `internal/tv/access.go`, part of access rule 3). Scheduled
channels are not affected, and the access given stays stored. A running session ends as
`access_changed` at its next access check, within about 4 seconds. A cached lineup can list the
channels for up to 30 seconds. `explainAdminTVAccess` gives the reason `live_not_allowed`.

## Which streams are reserved

An account's live players are ordered by when they began watching live. The first ones, up to
the reserved count, are reserved. A player that changes channel keeps its place, and so does
one holding two sessions during the change. When a reserved stream ends, the account's oldest
standard stream becomes reserved.

The count covers all sources together. This is worked out from the current viewers whenever a
decision is made and is not stored, so a changed setting applies from the next decision. A
changed setting alone ends nobody's stream, unless it leaves the account no live streams.

## Rank of a channel

Viewers of a channel share one connection, so a channel can only be ended as a whole. Its rank
is that of its highest viewer. Viewers waiting for the channel to start count too. When a
player changes channel, the session it leaves does not count toward the old channel's rank.

## A start

1. Access, the account's limits and the playback policy are checked as today. An account at its
   limit is refused with `account`.
2. If the channel is already running, the viewer joins it. No connection is needed.
3. Otherwise the hub claims a connection. The existing order holds: wait for a closing
   connection, end a channel nobody watches, release the switching player's own channel.
4. If the source is still full, sessions that expired are swept and the claim is tried again.
5. If it is still full, the hub ends one channel of that source that ranks below the start:
   the lowest rank first, then by the [tie rule](#tie-rule).
6. If no channel ranks below it, the start is refused with `source`.

A start ends at most one watched channel.

## Tie rule

Several channels can share the lowest rank. An administrator chooses which of them ends:

- `fewest_viewers` (default): the fewest viewers, then the channel that started first.
- `oldest`: the channel that started first, whatever its viewer count.

The ingest ID settles what is still equal. The rule never outweighs kind or priority. A change
applies from the next decision.

The admin pages preview the rule with the channels that are playing:

- Live settings has a group, "When a source is full", with the setting and a preview. The preview
  names the channel that would stop first and why. It says when no channels tie, and shows an
  example when nothing is playing.
- The active streams list marks, on each source, the channel that would stop first if the source
  were full.

The server computes the preview and the reason with the code that makes the decision. Clients do
not repeat the rule.

## When a reserved stream is refused

A reserved stream gets a connection unless every channel on the source has a viewer on a
reserved stream with the same or a higher priority. For one account to always go first, it
needs a higher priority than every other account. It can still fail for reasons outside this design: the
source is down, the account is at its own limit, or the account may not convert video.

## Scheduled channels

Scheduled channels, called virtual channels in the interface, are library playback. They use no source connection, are not live streams,
and are never ended by this rule. They count toward `max_streams` and `max_transcodes`. An
account with no total limit can watch any number of them, whatever its live stream counts.

Do not exempt them by `origin: "tv"`. The client declares it and the server does not verify it.
An exemption needs a tune ticket signed by the server.

## Ended streams

- New end reason `outranked`. It is not a source failure and must not count as one in history.
- The message says that the live stream limit was reached. It never says that another viewer took
  the connection. The web client goes back to the page the channel was opened from, usually the
  guide, and shows the message there. Clients do not retry by themselves. The web client restarts
  only on the reasons in `RESTARTS` (`web/src/lib/tv/liveSessionRules.ts`), so leave this one out.
- A viewer whose start was still waiting gets `409 tv_stream_limit_reached` with `source`.
- No countdown and no minimum watch time: the other viewer is waiting. Strict ranking stops two
  viewers from ending each other's streams in turn.

## In the code

- **Ranking and choice.** `internal/livetv/hub/outrank.go`. `contest.stepLocked` is the last step
  of a claim on a full source. The choice and the end of the channel run under `Hub.mu`, so a
  viewer who joins or leaves cannot change the answer halfway.
- **Allowances.** The hub reads the counts and priority of the accounts involved when a source is
  full (`hub.Config.Allowance`), outside its lock. One that cannot be read ends nobody's channel
  and nobody ends its own.
- **Players.** `JoinRequest` names the player and when it began to watch live
  (`Session.WatchingSince`). Starts on their way count too, so two starts of one account are not
  both taken for its last reserved stream.
- **Expired sessions.** They are swept once before a watched channel is ended
  (`JoinRequest.Sweep`).
- **The freed connection.** Every waiting start wakes when a claim is released. The hub keeps the
  connection (`hold`) for the start that ended the channel until it claims it or gives up. Another
  start waits for that and then looks again.
- **No rollback.** If the new channel then fails, the ended one is not restored. A channel change
  on a full source has the same rule. A resting channel is always refused before anything is ended,
  and so is a conversion that is not allowed while the server still remembers the channel's format.
  That format stays in memory for an hour once recorded, is lost on restart, and is ignored if the
  source is refreshed or edited. Otherwise the server has to open the stream to learn the format,
  so a lower-ranked channel on a full source can be ended for a start that is then refused.
- **A lowered limit.** With more channels playing than the source now allows, ending one makes no
  room, so none is ended.
- **Several servers.** One server owns all live playback. After a restart or a new owner, viewers
  tune again and are ranked afresh.
- **Formal model.** `internal/livetv/hub/formal/live-hub-outrank`.
- **Admin.** `listAdminTVStreams` gives each viewer's kind and priority, `stops_first` on the
  stream, and `first_to_stop` for each source under either tie rule.

## Not built yet

1. "At my own limit, replace my oldest stream" as an account option in place of a refusal.
2. The history of why a channel was chosen, and a hint on a source whose accounts' reserved streams
   add up to more than its connections.
3. If asked for: allowances for one source, signed tune tickets for scheduled channels.

Not planned: connections kept empty for an absent user, reserved streams or priority on access
groups, rules by IP address, and ending library playback for a live stream.
