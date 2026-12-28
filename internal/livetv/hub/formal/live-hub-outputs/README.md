# Live hub outputs

**Property.** A channel of HEVC runs in two outputs at once: a copy for viewers whose player takes
HEVC, and a conversion for the others. It never has two encoders, and one runs only for an output that
is running, not while the channel runs on for the copy alone. Viewers of the copy
lose nothing when the conversion is refused, fails or is ended for another channel. A conversion
nobody watches gives its place on a full transcode node to one that needs it, also while the copy
beside it is watched.

**Harm if broken.** Two encoders of one channel take another channel's place. An encoder kept by a channel
that only copies leaves other channels refused until everybody leaves it. A refusal of one viewer that ends
the channel stops the picture for viewers who need no conversion at all.

The model is one server with two channels of HEVC, three viewers and a transcode node that takes one
job, or two. The node counts its own jobs. The channels' own claims, their sources' limits and switches that release first are
[live-hub-slots](../live-hub-slots/README.md), whose transcoding channel has one output.

## Where each step is in the code

The code is in `internal/livetv/hub`: `output.go` (outputs, their viewers and their ends),
`ingest.go` (the runner of each output) and `free.go` (which conversion gives way).

| Model | Code |
| --- | --- |
| `Join` | `attachLocked` → `wantsLocked` picks the output, `moveLocked` puts the viewer on it, and `startOutputLocked` starts it when it does not run |
| `Ready` | `runOutput` waits for `before`, the `done` of the output of its kind before it. An output given up while it waits is itself not `done` before that (`BeforeNext`) |
| `Claim` | `runner.startPackager`: `Packager.Start` takes the conversion |
| `Evict` | `runner.startPackager`: `Packager.Start` answers a `FullError` → `freeTranscodeLocked`: `endOutputLocked` for a conversion nobody watches beside a watched copy, `endLocked` for an ingest nobody watches, when its `Frees` says that makes room, as it always does here. `ComingBack` is its wait for one that is ending |
| `Refuse`, `FailOutput` | `dropLocked`: `endOutputLocked`, or `endLocked` when nobody watches the other output |
| `Leave` | `detachLocked`: `idleLocked` ends an output still starting and starts the grace period of one that runs; `startGraceLocked` does so for the ingest |
| `IdleExpire`, `GraceExpire` | the timers of `idleLocked` and `startGraceLocked` |
| `FeedFail` | `feedFailed` → `endLocked`; also every other end of an ingest |
| `Unsafe` | `regroupLocked` when the stream may no longer be copied: its viewers move to the conversion |
| `Stopped` | `runner.finish`: the rendition stopped |
| `Release` | `finish`, deferred in `run`: every output's goroutine returned (`in.packaging`), then `Owners.Release` gives back the claim |

## Configurations

`check.conf` lists each one with what it must do.

| Config | Must | What it shows |
| --- | --- | --- |
| `code.cfg` | pass, every state | The properties above hold in the code as it is. |
| `code-two-places.cfg` | pass, every state | The same on a node with room for both channels, where only the hub keeps a channel to one encoder. |
| `break-no-wait.cfg` | violate `OneEncoderAChannel` | On that node, a conversion that starts while the one before it on the same channel still stops runs a second encoder. |
| `break-given-up.cfg` | violate `OneEncoderAChannel` | A conversion given up while it waits must not count as over at once: the next would wait for it alone, and start beside the encoder it waited for. |
| `break-ends-ingest.cfg` | violate `CopyUndisturbed` | Ending the ingest for a refused or failed conversion ends the copy's viewers. |
| `break-keeps-idle.cfg` | violate `YieldsToUnwatched` | Without freeing it, a conversion in its grace period keeps the next one out. |
| `reach-both.cfg` | violate `NeverBoth` | The bounds reach a channel watched in both outputs. |
| `reach-evict-beside-copy.cfg` | violate `NeverEvictsBesideCopy` | The bounds reach a conversion ended for another channel while its own channel's copy is watched. |
| `reach-moved.cfg` | violate `NeverMoves` | The bounds reach viewers moved from an unsafe copy to a conversion. |

## Not covered

- Which account pays for a conversion (`settleChargeLocked`, `Hub.PassCharge`) and a switch that
  releases a conversion first. `output_test.go` covers both; live-hub-slots has the latter for whole
  channels.
- Which output a player is given, epochs, and rests after a failure: they need no encoder.
- The feed, and the claim of the ingest.

## Running it

As [live-hub-slots](../live-hub-slots/README.md#running-it). It takes a few seconds.
