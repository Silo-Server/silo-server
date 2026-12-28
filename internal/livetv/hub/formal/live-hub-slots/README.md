# Live hub slots

**Property.** A live source never has more upstream connections open than its stream limit; every
claim a channel's ingest takes is given back exactly once, and never while its connection is still
open; a channel nobody watches gives its stream, and its place on a full transcode node, to a channel
that needs it; a player that is the only viewer of its channel can switch to another channel that a
full source or a full node refuses, because the hub gives the old channel up first; on a playlist source, a switch within the source never claims the new channel while the channel
it leaves is still open with that player as its only viewer, or is still closing its connection;
and no claim is made beside an open connection of its source that nobody watches (a channel in its
grace period, a start every viewer gave up on, one closing). Both hold whatever the playlist
source's limit, since the account behind it may allow fewer streams than the limit says. A tuner's
limit is its device's own, so below it a tuner keeps a channel warm for its grace period.

**Harm if broken.** A playlist source usually allows one stream per account. A second connection
makes the provider refuse it or cut the first viewer off; a claim that is never given back leaves the
source unusable until the server restarts; and a full source or node that a viewer cannot switch past,
or that an unwatched channel holds for its grace period, turns a one-stream source or a one-job node
into one of a single channel.

The model is one API server's hub: three players, two sources (one of a single stream with two
channels, one of two streams with two channels whose streams must be transcoded), and a transcode
node that takes one job. A player starts a session or switches channel; each ingest claims
its stream, opens its connection, asks the node for a transcoder when its channel needs one, starts or
fails, runs, loses its last viewer and waits out its grace period, or ends because its feed failed,
its source changed, or another start needed its place.

The server itself has no limit of channels or of transcodes. The node counts its own jobs and
refuses one past its cap, so keeping it within that cap is not the hub's job and not checked here. The
playback switch for video encoding, and the account's limits, which the session service checks, are
outside this model.

## Where each step is in the code

The hub's code is in `internal/livetv/hub/hub.go`, `ingest.go`, `output.go` and `free.go` (which channel or conversion gives way).
A channel here has one output, as every channel but one of HEVC has. The two outputs of an HEVC channel, and the encoder of a
channel whose conversion starts and ends while its copy runs on, are [live-hub-outputs](../live-hub-outputs/README.md).

| Model | Code |
| --- | --- |
| `BeginJoin` | `Hub.Join`, called by `Service.Start` (`internal/livetv/session/start.go`) with the replaced session only when it is the same player's |
| `JoinStep` | one pass of `Join`'s loop under `Hub.mu`: join a running ingest (`attachLocked`); in `claimLocked`, wait for this channel's ending ingest (`endingChannelLocked`); on a playlist source only (`source.Kind`, the model's `Playlist`): wait for a channel of the source whose connection is still closing (`closingConnLocked`, waiting on `feedClosed`, not the rest of the teardown), when the switching session is the old channel's only viewer release first within the source (`switchWithinSourceLocked`, waiting on the old channel's `feedClosed`), end an unwatched ingest of the source (`graceVictimLocked`, any claim); then `Owners.Claim` (`owners.go`); on a `*LimitError`, `freeSlotLocked`: wait for an ending ingest of the source (`endingVictimLocked`), end an unwatched one (`graceVictimLocked`, `unwatchedLocked`: in its grace period, or starting with every waiter gone), release first (`releasableLocked`, `endViewersLocked`), or refuse |
| `FinishJoin`, `FailJoin` | `finishJoin` returns the start result. On a switch that opens first, `Service.TakeOver` (`internal/livetv/session/start.go`) then ends the old session: at once when the start is answered ready, else when the player comes for the new one. The model takes both as one step that may come any time after the start. Until then the player holds both, as the model's does while it waits on a channel that runs. When it never comes, `GiveUp` ends the new one. |
| `GiveUp` | `finishJoin`'s context ends while the start waits, because the player picked another channel or stopped (`Service.giveUp`): `Abandon` ends the ingest when nobody else waits, and `detachLocked` forgets the switch the starter was making. Also a session that got ready with its player gone, ended by the player's next start (`Service.takePlace`) or by its expiry (`Service.abandoned`), while the one it was to replace goes on |
| `OpenFeed` | `run`'s feed goroutine: `Feeder.Feed` opens the connection |
| `TranscodeClaim` | `runner.startPackager`: `Packager.Start` takes the conversion |
| `TranscodeFull` | `runner.startPackager`: `Packager.Start` answers a `FullError` → `freeTranscodeLocked`: wait for a conversion that is stopping, end one nobody watches, or release the starter's replaced channel first (`viewer.replace`, `output.releasedFirst`), the last two only when `FullError.Frees` says that makes room; else the start fails |
| `StartOK` | `runner.start` closes the output's `started` once the rendition is ready. An ingest that lost all waiters enters grace. |
| `StartFail` | `runner.start` fails: `dropLocked` → `endLocked` when nobody watches another output. `feedFailed` before the stream is known. |
| `FeedFail` | `run`: `Feed` returned after the start (`feedFailed`), or `runner.watch`: the rendition ended |
| `Leave` | `Hub.Leave` → `detachLocked`; the last viewer starts `startGraceLocked`. `Abandon` of a running channel (an expired session, `Service.Reap`) is `Leave` with `GraceExpire` at once |
| `GraceExpire` | the grace timer → `endLocked` when nobody came back |
| `EndChannel` | `Hub.EndChannel` calls `endViewersLocked`, which ends the ingest through `endLocked`. |
| `FeedClosed` | `Feed` returns once `run`'s context is cancelled; `finish` then sets `connClosed` and closes `feedClosed`, before the rendition stops |
| `Release` | `finish`, deferred in `run`: the rendition stops, which ends its job on the node, then `Owners.Release` and `delete(h.ending, …)`, after `Feed` returned |

## Configurations

`check.conf` lists each one with what it must do.

| Config | Must | What it shows |
| --- | --- | --- |
| `code-tuners.cfg` | pass, 11.5M states | The same with both sources tuners: s2, below its limit, keeps a channel in its grace period beside a new claim, and every limit still holds. |
| `code.cfg` | pass, 6.0M states | Connections stay within their limits, no claim or transcoder outlives its ingest, each claim is given back once, an unwatched ingest never keeps a transcode from starting, a sole viewer's switch is never refused while its channel could be given up (a full source or a full node), and no join meets its own channel's unreleased claim, a switch within a source never claims beside the open connection of the channel it leaves, and no claim of a playlist source is made beside an open connection of its source that nobody watches. s2 is the playlist source (two streams); s1, at a limit of one, behaves the same either way. |
| `break-early-release.cfg` | violate `ConnectionsWithinLimit` (with `ClaimWaits` off as well: a claim's wait for a closing channel of its source now keeps it from the old connection too) | Giving the claim back when the ingest ends, rather than after the feed returned, lets another channel of a one-stream source open a connection while the old one is still closing. |
| `break-no-release-first.cfg` | violate `SoleViewerCanSwitch` | Without release first, the only viewer of a one-stream source's channel cannot switch to its other channel. |
| `break-no-wait-for-ending.cfg` | violate `NoSelfConflict` | A join of a channel whose last ingest is still closing meets that ingest's claim (in the code, `Owners.Claim` refuses a channel that is held with `ErrOwnerUnreachable`, and the join fails with it). `TestSlotsUnderConcurrentViewers` covers it. |
| `break-start-fail-keeps-claim.cfg` | violate `NoOrphanClaim` | A failed start that returns without giving its claim back holds a slot for good. |
| `break-double-release.cfg` | violate `ReleasedOnce` | A release in `endLocked` as well as in `finish` gives one claim back twice. |
| `break-no-transcode-eviction.cfg` | violate `TranscodeYieldsToUnwatched` | Without ending an unwatched ingest's conversion, a channel in its grace period (or a refused starter's) keeps the next transcoding channel off a full node for the whole grace period. |
| `break-no-transcode-release-first.cfg` | violate `SoleViewerCanSwitchTranscode` | Without release first on a full node, the only viewer of a transcoding channel cannot switch to another. |
| `reach-release-first.cfg` | violate `NeverSwitchedAtFull` | The bounds reach a switch that released first and ended attached to its new channel. |
| `reach-transcode-release-first.cfg` | violate `NeverTranscodeReleasedFirst` | The bounds reach a start that released its starter's channel first to make room on the node. |
| `reach-closing-at-limit.cfg` | violate `NeverClosingAtLimit` | The bounds reach a full source whose slot is held by an ingest that is still closing its connection, the case the release order exists for. |
| `break-switch-opens-first.cfg` | violate `SwitchKeepsOneConnection` | Without releasing first on a switch within a source that has room, the new channel is claimed and dialed while the old one is still open: two of the account's streams, the overlap `TestZappingKeepsToTheAccount` measures against a one-stream account. |
| `break-switch-no-wait.cfg` | violate `SwitchKeepsOneConnection` | Releasing first without waiting for the old connection to close, or without waiting for a channel of the source that ended on its own just before, claims beside a connection still closing. `TestChannelSwitch` ("after the old channel ended on its own") covers the second case. |
| `reach-switch-waits.cfg` | violate `NeverClaimWaits` | The bounds reach a switch below the limit that released first and waits for its old channel's connection to close. |
| `reach-tuner-keeps-grace.cfg` | violate `NeverTunerBesideGrace` | With both sources tuners, the bounds reach a claim beside a channel of the source that nobody watches: a tuner keeps the grace period below its limit. |
| `break-idle-holds-on.cfg` | violate `NoClaimBesideIdle` | Without ending a channel of the source that nobody watches before a claim, a start beside a channel in its grace period (or another viewer's switch) dials beside it. `TestUnwatchedChannelsGiveWay` covers it. |

## Bounds and assumptions

- Three players, five joins in all for `code.cfg` and four for the others; two sources of four
  channels, two of them transcoded; a node that takes one job. Players are
  interchangeable, and so are the channels of one source. A full run takes about three minutes on a many-core host.
- A step under `Hub.mu` is one action. `Owners` is the in-memory one: its counts change only under
  its own lock, inside `JoinStep` (claim) and `Release`.
- A feed returns some time after its context is cancelled (`FeedClosed`); the model does not bound
  when. The code waits for it in the claim loop, bounded by the caller's context.
- A wait for a slot being given back is unbounded in the model; the code gives up after
  `maxClaimRounds` rounds or the start timeout.
- A switch reaches the hub with the replaced session only when it is the same player's; the session
  service checks that (`Service.Start`). The model gives every switch its own replaced session.
- The node takes new work, can convert every channel, and runs no jobs but these, so ending one always
  makes room for another, and `FullError.Frees` is always true. On a node that is draining, unhealthy or
  past its cap, or when the conversion ran elsewhere, it is false, the code ends nothing, and the
  refusal the model calls `refusedSoleT` or `refusedUnwatched` is right. `TestNothingEndsForAPlaceThatIsNoUse`
  and `TestASwitchKeepsAChannelWhosePlaceIsNoUse` cover it.
- `GiveUp` happens while a start waits on its feed, or once it is ready and before its player has it.

## Not covered

- The session layer (`internal/livetv/session`): a repeat of an attempt in flight, the account's
  stream and transcode admission and their lock, a refused switch keeping the session it named, a
  refused starter's ingest ended at once (`Hub.Abandon`), the abandoned-start expiry, expiry and the
  reaper. Go tests cover each. A player's next start taking the place of
  its unfinished one (`Service.takePlace`) reaches the hub as a `GiveUp` and then a `BeginJoin`; on the
  same channel the new join comes first. `start_test.go` covers which session replaces which, and
  `TestRapidSwitchingLeavesNothingBehind` many players at once.
- Which viewer's account a transcode is charged to, and `Hub.PassCharge`, which ends an ingest through
  `endLocked` when no account may pay. `TestAPlayerThatLeavesAsItIsChargedLeavesNoFreeTranscode` covers it.
- The refusal of a channel known to need a transcode (`known.go`): it comes before `JoinStep` takes or
  gives up anything, which is the model's `Refuse`.
- Account limits shared with library playback, and coordination between API servers. The model
  covers the hub on the server holding the live TV lease. `TestLiveTVAcrossReplicasDB` and
  `TestLiveTVLeaseLossStopsIngestDB` exercise admission, forwarding and loss of the lease.
- A rendition planned again on the same ingest when its stream changed: a conversion is asked of the
  node through the same `startPackager`, and the claim and the one `Release` are untouched;
  `TestARunningRenditionEndsAsTheContractSays` covers it. `Hub.EndIngestOf` ends through `endLocked`
  like every other end.
- The rest after a packager failure or a conversion that was too slow (`cooldown.go`): it refuses a start before `Owners.Claim` and
  takes nothing, which is the model's `Refuse`; and the end of an ingest whose rendition restarted
  past `MaxEpochsPerHour` (epochs its feed's redials explain not counted), which goes through
  `endLocked` as `FeedFail` does. Neither changes what a claim takes or gives back. A copy found
  unsafe is a replan, as above, and never rests the channel. `TestAChannelRestsAfterItsPackagerFailed`,
  `TestASlowlyCyclingPackagerEnds`, `TestARedialedSourceIsNotCycling` and
  `TestAnUnsafeCopyNeverRestsTheChannel` cover them.
- Where a ring reader begins (`ring.go`, `tsstart.go`): it holds no slot.
- `Hub.Close`, a rendition that dies, and settings that change while ingests run.

## Running it

By hand: no CI job runs these models. Read a model again, and run it, when one of the files changes that
its `check.conf` lists. It needs Java and [TLC 1.7.4](https://github.com/tlaplus/tlaplus/releases/tag/v1.7.4)
(`tla2tools.jar`). From the folder above:

```bash
TLA2TOOLS=/path/to/tla2tools.jar ./check.sh live-hub-slots
```
