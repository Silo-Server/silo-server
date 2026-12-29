# Live owner lease

**Property.** Two API servers never have feeds of live channels open at once, and an owner whose
database is slow or gone for a moment keeps its viewers until its own deadline.

**Harm if broken.** Two owners open the same provider account twice, which drops viewers of both, and
count limits separately. An owner that gives up too soon ends every live session on the server for one
slow write.

A row in PostgreSQL names the owner until `expires_at`, 30 seconds after its last renewal. The owner
stops 20 seconds after that renewal *began*, by its own clock, and has the rest for its feeds to close.
Between the two, a renewal that fails changes nothing and is tried again every second.

## Where each step is in the code

All in `internal/api/tv_live_coordinator.go` unless named.

| Model | Code |
| --- | --- |
| `Send` | `refresh` calls `claim`, which reads `began` before its first query. One attempt at a time: `start` runs a single worker |
| `Commit`, `StrayCommit` | the `INSERT ... ON CONFLICT DO UPDATE` in `claim`. It is one statement, it sets the expiry by the database's clock when it runs, and it can run after its caller gave up |
| `Reply` | `claim` returned: `owner` is stored with `until = began + liveLeaseAge`, or the lease names another server and `lose` runs at once |
| `Fail` | `claim` returned an error or ran out of `liveLeaseTimeout` (cut short at `until`): `refresh` keeps the owner while `current()` holds |
| `Lose` | `refresh` finds `current()` nil, and `lose` clears the owner and calls `Hub.Suspend`. `nextRefresh` wakes the worker at `until` |
| `Play` | `Hub.Join` under `Hub.mu`: `ownsLeaseLocked` asks `OwnsLease` |
| `Drained` | `Hub.Suspend` returned: every ingest gave its claim back after its feed returned |
| `Release` | `release`, called by `closeLiveTVHub` after the hub closed |
| `Freeze` | the process stalls; its timers do not run |

A tick is five seconds.

## Configurations

| Config | Must | What it shows |
| --- | --- | --- |
| `code.cfg` | pass, 2.9M states | One server serves at a time, and no owner stops while its deadline is ahead and no other server is named. |
| `break-no-deadline.cfg` | violate `OneServerServes` | An owner that keeps trying without a deadline of its own plays on while another server takes the expired lease. |
| `break-age-from-reply.cfg` | violate `OneServerServes` | Counting the deadline from the reply lets a slow reply buy more time than the lease has. |
| `break-stop-on-error.cfg` | violate `NoNeedlessStop` | Stopping at the first failed renewal, as the code did before, ends viewers with the lease still good. |
| `break-release-early.cfg` | violate `OneServerServes` | A shutdown that gives the lease back before its feeds are closed hands it over too soon. |
| `limit-frozen-process.cfg` | violate `OneServerServes` | An accepted limit: a process that stalls past its deadline cannot close its feeds in time. It stops them when it runs again, before it may claim, and admits nobody meanwhile. |
| `reach-takeover.cfg` | violate `NeverTakesOver` | The bounds reach a lease that passes from one server to the other. |
| `reach-stray-renewal.cfg` | violate `NeverStrayRenewal` | The bounds reach a renewal that runs after its server gave up on it. |

## Bounds and assumptions

- Two servers, 16 ticks (80 seconds), one renewal given up on at a time for each.
- Feeds close in under ten seconds once asked, `liveLeaseTTL - liveLeaseAge`. A feed ends with its context,
  so this is normally milliseconds. `suspend` stops waiting after ten seconds and the server may then not
  claim until they have closed, but another server may.
- The two clocks run at the same rate. The deadline uses the owner's monotonic clock, the expiry the
  database's.
- A renewal given up on may still run after its server released the lease. Nobody plays then, and the
  next owner waits up to 30 seconds for it to expire.

## What ownership cannot guarantee

Two servers can play at once, and open the same provider account twice, when an assumption above does
not hold:

- **The database fails over to a copy that is behind, or its clock jumps ahead**, by more than the ten
  seconds the feeds have to close. The lease then reads as expired while its owner is still within its
  deadline. An owner that reaches the database learns of the other at its next renewal, within about
  five seconds. One that does not goes on to its deadline, 20 seconds at most.
- **The machine sleeps, or its virtual machine is paused**, in a way that stops its monotonic clock. When
  it wakes, the owner believes that no time has passed. It stops at its next renewal or at its deadline.
- **The process stalls past its deadline** (`limit-frozen-process.cfg`). It stops its feeds when it runs
  again, before it may claim.

Each ends by itself in seconds. None is reproduced in a test; the first two follow from the code.

## Not covered

- Followers: what they know of the owner decides where they send a request, and the owner checks itself.
- What a session or a feed does while it ends, which [live-hub-slots](../live-hub-slots/README.md) and Go
  tests cover. `TestASlowLeaseWriteStopsNobodyDB` and `TestLiveTVLeaseLossStopsIngestDB` run the real
  coordinator against PostgreSQL.

## Running it

As [live-hub-slots](../live-hub-slots/README.md#running-it), with this folder's name. It takes about a
minute.
