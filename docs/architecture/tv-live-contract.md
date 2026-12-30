# Live TV channel contract

The server imports network tuners and playlists, publishes XMLTV schedules,
and shares each channel's stream across viewers. Scheduled channels use
library playback. Both kinds use the same lineup, profile rules, collections,
favorites, guide, On Now and last channel setting.

[TV channels](tv-channels.md) describes how the system fits together.
[TV API](../tv-api.md) covers requests, responses and client behavior.
The interfaces in `internal/livetv` define the order and error handling of
each operation. Their implementations, the API wiring and the database
invariants are described here.

## Boundaries

| Boundary | Interface | What it owns |
| --- | --- | --- |
| Source | `SourceStore`, `Adapter`, `Discoverer` | Source connections, lineup reads and channel identity. |
| Feed | `Feeder`, `Stream` | One upstream transport stream for one channel: opened, validated, redialed. |
| Hub | `Hub`, `Ring`, `Owners` | Shared feeds, limits and switching channels. |
| Packager | `Planner`, `Packager`, `Rendition`, `Scratch` | Transport stream in, rolling HLS out, in epochs, under a byte budget. |
| Session | `Sessions`, `SessionStore`, `Access`, `AccountLimits` | One viewer's attachment to a channel. |
| Delivery | `Grants`, `FetchGuard`, `Delivery` | Playlists and segments, checked on every fetch. |
| Guide | `GuideStore`, `GuidePublisher`, `GuideRefresher` | Guide documents into `tv_epg_programs`. |
| Admin | `SourceAdmin`, `GuideAdmin`, `StreamAdmin` | What the admin routes call. |
| Jobs | `Jobs` | Every refresh job, whichever part started it, and the one route that reads them. |

The source and guide parsers belong to their adapters and refresher.
`livetv.Parts` carries the services shared across packages. The admin
handlers use the same job runner as the scheduled tasks.

## Settings and the capability

`tv.enabled` controls TV. `tv.live_enabled` defaults to off and controls
the live sources. `getTVCapabilities` reports the TV switch separately
from `supported_modes`. That list includes `scheduled` and adds `live`
when the live switch is on and `liveTV.ready` holds. Clients also check
the current profile's `allowed` and effective `timeshift_window_seconds`.

`Parts.ViewerReady` requires sources, adapters, feeder, hub, planner,
packager, sessions, access, grants, fetch guard and delivery. The viewer
session service must be installed, startup must succeed, and a current
lease must identify a local or reachable owner. A missing guide does not
prevent a tune. Shutdown clears readiness before draining the hub.

- `Parts.LiveEnabled` requires both switches. While disabled, the viewer
  projection omits live channels. A running viewer loses access on the
  next check. Disabling TV also makes viewer operations return
  `409 capability_disabled`. A missing live service returns
  `501 capability_unsupported` before parameter or body validation.
- Scheduled lineup and guide work requires both switches.
  Discovery, testing and manual refresh still work for setup. Recovery of
  missing locators for configured, enabled sources also runs independently
  of the scheduled interval. A refresh interval of zero disables periodic
  refresh. It allows explicit refresh, restore work and configuration
  updates.
- When both switches become active, `liveTV.OnLiveEnabled` starts the
  recovery of missing locators in the background.
  The server that handled the setting runs these callbacks. Scheduled
  passes cover startup and other processes.
- `tv.timeshift_window_seconds` defaults to 1,800 seconds and accepts
  0 to 3,600 seconds. The web admin edits whole minutes and sends zero
  to disable rewind. The server enforces a 16 GiB default budget for live
  segments through `tv.scratch_max_bytes` (1 GiB to 1 TiB).
  `tv.lineup_cache_mib` controls the viewer cache. `tv.access_mode`
  controls channel access. The admin settings page applies partial changes
  with the settings validator.

## Ownership and shutdown

`internal/api/tv_live.go` builds a core for the application context.
Each `tv_live_<part>.go` registers `Build`, `Start` and, where needed,
`Close`. Build installs the part's own dependencies. Start runs after all
parts have been built. A failed build rolls back its members, and a failed
start keeps live viewing unavailable on that server. Its administration of
sources and guides goes on. Each core owns its task registrations,
running state and cleanup. A test router without a cancellable application
context builds its own core without starting background work.

One API process owns live playback across the installation, including
when only one process is running. The coordinator in
`internal/api/tv_live_coordinator.go` acquires a PostgreSQL lease on a
single writable primary. The lease identifies the process and its direct
origin. The owner keeps sessions, attempts, feeds and claims in memory.
It can delegate packaging and segment storage to one transcode node per
rendition under the [playback routing policy](tv-channels.md#where-a-live-channel-runs).
Redis presence has no role in ownership.

- The database lease lasts 30 seconds. Each process checks every five
  seconds with a two second deadline. The owner stops 20 seconds after the
  start of its last successful renewal, using its local monotonic clock. A
  renewal that fails or is slow before then changes nothing for viewers and
  is tried again every second. No other server can take the lease before
  the 30 seconds are up, which leaves the feeds ten to close. A lease that
  names another server stops the owner at once. Suspension cancels feeds
  and fences outstanding claims, including claims that waited across a
  resume. `internal/livetv/hub/formal/live-owner-lease` model-checks this.
- The lease rests while live channels are off: no server holds or renews
  it, and none registers as a peer. An administrator's request that needs one
  owner, such as a refresh or a job read, claims it for ten minutes
  (`liveLeaseLinger`). It is also kept that long after live channels are
  turned off. The server that turns them on claims it at once. Another one
  learns of it from a cue, or within 30 seconds.
- A server with a part that failed to start cannot play live channels. While
  they are on and it has a peer address, it leaves the lease to a server that
  can and follows that one. Without a peer address it holds the lease itself,
  for the administration. A server whose `SILO_PEER_URL` is malformed neither
  holds the lease nor follows. When either finds no owner, its `503` names the
  fault and carries `Retry-After: 30`. Library playback goes on in every case.
- Ownership rests on the database's clock and on the owner's. Two servers can
  play for some seconds, and open a provider account twice, when the database
  fails over to a copy that is behind or its clock jumps ahead by more than
  ten seconds, when a machine sleeps or a virtual machine is paused so that
  its monotonic clock stops, or when a process stalls past its deadline. The
  owner stops at its next renewal, or 20 seconds after the last good one.
- While a server does not hold the lease, the access check answers
  `ErrCoordination`, which ends no session. Sessions of an owner that lost
  the lease end with `server_stopping`, and history counts them as failed.
- A single process can omit `SILO_PEER_URL`. With multiple processes each
  advertises its own direct origin. Followers confirm the owner with a
  signed control exchange before offering live channels. They forward
  session and media requests, live admin operations and job reads to that
  owner. Requests pass the normal access checks at both ends. The ingress
  server charges the rate limit once, and refuses a grant the installation
  did not issue without forwarding it. The signature covers the client
  address and the request ID, which the owner's access checks, audit rows
  and logs use.
  Peers never redirect or forward a second time.
- Without a usable owner a follower omits live channels. Operations that
  need coordination return `503 dependency_unavailable` with `Retry-After: 1`.
  A lost connection alone cannot transfer the lease. After a crash another
  process may claim it on database expiry. Clients must retune, and pending
  job IDs, timeshift and session state can be lost. A process stall can
  delay cancellation of a connection already open.
- Shutdown stops admission and the lease worker, ends viewers with
  `server_stopping` and drains the hub before closing HLS. Only a drained
  owner can release its own lease early. The core waits for the activation
  worker, closes jobs, unregisters tasks and closes remaining parts in
  reverse startup order, with history last. The shutdown budget is 20
  seconds.

See [Live ingest across replicas](tv-channels.md#live-ingest-across-replicas)
for direct origin requirements, control signatures and failure handling.

## Sources

### Tuners and playlists

`Adapter.Test` and `Adapter.Lineup` read the lineup without opening a
stream. `Adapter.Open` validates one stream. The connection pool is scoped
to source ID and configuration generation. `Forget` closes idle connections
when the source changes or is removed.

- A tuner answers `discover.json` and `lineup.json` and serves HTTP
  transport streams. A manual base URL keeps its optional path prefix, such
  as `/hdhr`, for `discover.json` and the fallback `lineup.json`, and still
  honors a same-device advertised `LineupURL`. `Discoverer.Discover` uses the
  responding device's address. The guide number identifies the channel
  (`KeyTuner`). A repeated number keeps its first entry and counts later ones
  as `duplicate`. A refresh reads the tuner count as `stream_limit`, up to
  64. A `503` with device error 806, 807 or 811 (tune failed, no video data,
  content protection) is that channel's own failure. Any other `503` is a
  device with no tuner free and gives the source limit error. `SameDevice`
  and `AddressPolicy.DeviceHost` keep requests and redirects on the device's
  host. Remote tuner streams may use other ports. A manual tuner on an
  address of this server may connect only to its configured host and explicit
  port.
- A playlist is an administrator supplied document read from an HTTP or
  HTTPS address or a file in `SILO_TV_IMPORT_DIR`. Streams may come from
  other hosts. The default stream limit is one and the administrator can
  set 1 to 16. Limits apply per source. When two sources share an upstream
  account, their combined limits must fit that account's allowance.

### Where a source may connect

`internal/livetv/address.go` governs playlists, guide documents, tuner
documents, streams, nested HLS requests and artwork. A remote `Location`
uses the guarded client. `OpenImportFile` opens a relative path through
`os.Root` under the import directory, including symlink resolution. An open
that has not returned after 30 seconds, as on a network mount that hangs, is
`unreachable`. The directory is mounted for reading. There is no document
upload route.

`AddressPolicy.Allows` refuses loopback, link local, unspecified, multicast,
the server's own addresses and cloud metadata ranges, including
`fd00:ec2::/32`, `fd20:ce::254`, `100.100.100.200` and `168.63.129.16`. Private
and carrier ranges are blocked by default. A tuner admits its device's private
addresses. A playlist or guide with `allow_private` admits **every** private
address, including container services and hosts reached through redirects or
later DNS answers. Through `ForSource`, a manual tuner, or a URL playlist or
guide with `allow_private`, may connect to an address of this server only on
its configured host and explicit port, excluding reserved local ports for Silo
listeners, databases and caches. File sources have no such exception. That
host and port check applies to all subsequent fetches, including redirects,
HLS, logos and streams. Loopback, link local, cloud metadata and all other
denials still apply.

When Redis Sentinel is configured, new same-host admissions check all
configured Sentinel endpoints under a shared two-second deadline, reserve
every reported master port even before the first Redis dial, and fail closed
if any Sentinel is unavailable.

IPv4 embedded in IPv6 is checked as IPv4 for mapped, compatible, translated,
6to4 and well known NAT64 (`64:ff9b::/96`) forms. Teredo and local NAT64
are refused. `GuardedClient` checks all resolved addresses and connects
to a checked address without a proxy. Each redirect is checked again,
with a limit of five. A redirect from HTTPS to HTTP is refused, except for a
playlist source's channels (`StreamClient`: streams, HLS playlists, segments
and keys), since a playlist may list HTTP addresses anyway. Its target, later
redirects and what an HLS playlist reached that way lists are public addresses
only, even with `allow_private`. Across a scheme, host or port change the
permitted headers are `Accept`, `Accept-Encoding`, `Accept-Language`, `User-Agent`,
`Range`, `If-None-Match` and `If-Modified-Since`. Without
a configured agent, requests use `buildinfo.UserAgent`.

`CheckAddress` applies the policy without opening a connection to the
destination. A same-host check on a Redis Sentinel deployment can query
Sentinel even for a literal address. A blocked address gives
`ErrBlockedAddress`. DNS failure, an unavailable Sentinel or a lookup past
`CheckAddressTimeout` (three seconds) gives `ErrUpstreamUnavailable`.
Cancellation while resolving yields the context error. Non-local literal
addresses are still judged immediately. Only a successful check admits the
address, and each actual request checks it again. `RequestFailure` maps
upstream errors without exposing addresses.

### A playlist channel's identity

`ChannelKeys` derives the identity of each entry independently, in this
order.

1. Channel ID attribute (`id:`).
2. Stream ID digest (`loc:`).
3. Channel number (`num:`).
4. Guide ID (`guide:`).

`streamIDs` keeps the last path segment without a known media extension,
including the port in a relay path such as `/udp/239.1.1.7:1234`. For
generic names such as `index.m3u8`, `playlist` and `stream.ts`, the
preceding directory also distinguishes stations. A nonempty stream selector
in the query can supply the identity instead. The recognized selector
names are `id`, `ch`, `channel`, `channel_id`, `channel-id`, `channelid`,
`stream`, `stream_id`, `stream-id` and `streamid`, ignoring case.
Presentation parameters such as `quality=hd` preserve the directory, so
`/live/101/index.m3u8?quality=hd` and `/live/102/index.m3u8?quality=hd`
stay distinct when reordered.

The key includes the remaining query parameters sorted by name. It excludes
the scheme, authority, prior directories and the case insensitive
credential names in `credentialParams`.

`user`, `username`, `login`, `pass`, `password`, `pwd`, `token`,
`access_token`, `auth`, `authorization`, `key`, `apikey`, `api_key`,
`sig`, `signature`, `hash`, `hmac`, `nonce`, `expires`, `expiry`, `exp`,
`session` and `sid` are excluded.

A credential in the distinguishing folder of a generic filename can still
change that key. An explicit `channel-id` takes priority. When adopting the
corrected key, `sourcestore.resolveLegacyKeys` checks the previous encrypted
locator against both identities. Only a confirmed match can move the
existing row, including its favorites and overrides. A missing or unreadable
locator gives no evidence for a move. An occupied destination keeps its
row. Conflicting reuse of the old key fails the refresh. Reconciliation
runs before the hold decision.

`BoundKey` caps both lineup keys and XMLTV IDs at 512 bytes by substituting
a digest and keeping a short method prefix. Matching applies it to both
sides. A digested ID must match exactly. `TestStreamIDsTellChannelsApart`,
`TestChannelKeysAreStable`, `TestALongGuideIDStillMatches` and
`TestLiveKeysFitTheirIndexesDB` cover the identity and storage rules.

Entries without an address or name are rejected. A repeated stream keeps
its first entry and counts later ones as `duplicate`. Different addresses
that claim one locator key and supply conflicting nonempty guide IDs cause
the adapter to reject the document. `#EXTGRP:` supplies a missing group
and `tvg-logo-small` supplies a missing `tvg-logo`.

A source can retain every valid entry. The document limits are 64 MiB,
16 KiB per line and 200,000 entries. The line limit includes comments
and headers and excludes the CRLF terminator. Some providers list their
whole catalog of films and episodes in the same document. An entry whose
address is a stored video file (`isStoredFile`) is never a channel: it
is counted as `stored_file`, which the admin page shows after a test or
an applied refresh, and left out of the 64 MiB and the 200,000. The document with
those files may be up to 1 GiB. It is read as a stream, so they take
time and no memory. A fetched one must still arrive within
`ingest.DocumentTimeout`, which on a slow connection is the lower limit.
Crossing any bound rejects the whole document as `too_large` and
preserves the old lineup, even with zero days until removal.
`ingest.DocumentTimeout` is 60 seconds including the
body. A source that does not begin to answer within 20 seconds is
`timed_out`, and one whose document has not all arrived is
`download_timed_out`.

### Refresh jobs and configuration changes

Both refresh routes return `202` with a job, its `Location` and
`Retry-After`. `Parts.Jobs` uses `livetv.MemoryJobs`. Each runner retains a
finished job for one hour.
The job exposes counts or a failure code, never upstream error text.
An administrator polls `getAdminTVJob`. A `404` means that the job is
unknown, as after an owner change or expiry. Stop polling and reread the
source. Retry a failed status read without submitting another refresh.

- The live owner handles manual refresh requests and job lookups.
  The task manager claims scheduled firings across the deployment.
  Lineups normally refresh every six hours and guides every twelve. The
  two refresh tasks look for due sources every minute. A failed source is
  due again after 5, 15, 30 and then every 60 minutes
  (`livetv.RefreshRetry`), or after its own interval when that is shorter.
  Each process has a local runner, so independent background work still
  needs database locking and generation checks.
- `Jobs.StartSource` folds queued or running requests only for the same
  source ID and configuration generation. Guide jobs coalesce by kind and
  guide ID. A regular request can join a forced one. A forced request can
  join only another forced job. The guide handler serializes document
  processing to bound memory.
- A PATCH replaces the whole address, headers and `allow_private` when it
  supplies `url` or `file`. Sending headers or the private network switch
  alone, or supplying both addresses, gives `422`. Omitting all three
  leaves the configuration intact. `config_present` indicates whether
  the server has an address.
- Replacing a live source configuration advances `config_generation`,
  clears refresh time and hold state, and sets `never_refreshed`. The
  previous streams end. A configured active source queues a refresh
  immediately, even on a manual schedule. A source edited while off with
  existing channels requests that refresh on activation. Old locators
  cannot be used with the new configuration. A stale job, including a
  forced job, cannot apply its lineup or mark the new generation failed.
- Guide refresh checks the generation on a hold, channel list replacement,
  publication and failure. If a source changes during a read, even a failed
  read, the refresher retries once at the new generation. It also reads the
  guide once more when the lineup changed meanwhile and a station now matches a
  guide channel whose programs were left out. If the second read leaves them
  out too, the station keeps its listings. A stale error cannot move the next
  due time. `published_generation` records the generation actually published. A
  store failure gives `store_failed`.

- Guide artwork permissions follow the generation that supplied each image.
  `channels_config_generation` on `tv_epg_sources` starts at
  `published_generation` and advances inside `ReplaceGuideChannels` on commit,
  allowing new guide-channel icons before schedule publication. Program images
  keep their individual generation.

### Holds and forced refresh

A held job succeeds with `Held` and leaves the previous lineup or guide
published. `SourceHeld` records the reason, counts and `held_since`.
`HoldStart` preserves the start of a continuing hold and reports it at most
once a day after the first report.

| Code | Condition |
| --- | --- |
| `shrank` for a source | More than half the present channels and at least 50 would go absent. With `changes_heavily` enabled, this check allows the change only if a present channel remains. |
| `rekeyed` | The lineup meets that threshold, loses every present identity and adds at least as many new ones. Changing heavily does not bypass a complete replacement. |
| `shrank` for a guide | Fewer than half the previous channels when there were at least 20, or fewer than half the previous programs when there were at least 1,000. |
| `expired` | The guide passes the count check and contains programs, but none cover the current or upcoming guide window and the source still has future shows to lose. Coverage is evaluated across the document before filtering by mappings or enabled channels. |

An empty channel list fails with `no_channels`. A malformed or oversized
document fails before publication. The first publication under a new
address has no comparable baseline. `listed_generation` identifies the
last applied lineup configuration even after a restore without locators.

The status panel reports what the refresh read and offers a confirmation.
Only an administrator with edit authority can send `force`.
An `admin:tv:refresh` key cannot force a refresh. Each forced request
records `tv_source.refresh_forced` or `tv_guide_source.refresh_forced`.
Force applies to one refresh, bypasses the hold and never bypasses document
validation. It does not persist or authorize subsequent deletions.

### Applying a lineup

`ApplyLineupReturning` locks the source first, then the channel rows it
will write in ID order. It rereads them under `FOR NO KEY UPDATE`.
Key shares for favorites and membership writes remain compatible with
ordinary updates. Address writes are encrypted and batched. Unchanged
locators need no rewrite unless their generation changes. An unchanged channel
is not written at all, because any write to `tv_channels` has every viewer's
lineup read again. A listed channel was last seen at its source's last
successful refresh, and that time is stored in `last_seen_at` when the channel
goes absent. Playback, source checks and logo requests use narrow state reads.
The admin views own the channel totals.

`new_channels` determines the switch for the first appearance of a
channel. The default `off` leaves it disabled, `on` enables it and `groups`
enables entries in `followed_groups`. The list contains up to 500 unique
names in byte order, up to 2,048 bytes each. The empty name means ungrouped.
A PATCH replaces the list as a whole. Newly followed groups turn on their
existing channels once, including absent ones. `turned_on` reports the
change. Removing a group from this setting leaves existing switches alone.

Known and returning channels keep their switches. A channel that goes
absent leaves viewer lists immediately. A refresh of an enabled source
sends one set of changes and asks the guides for the channels it added or
that came back, through `GuideRequests.RequestServing`. A refresh while the source is off defers the viewer cue
and guide work to activation. A switch or a followed group uses
`Parts.ChannelsTurnedOn`. Each affected guide receives one coalesced request.

### Names, numbers and artwork

`name_overridden` and `number_overridden` protect administrator edits.
In source numbering mode, setting a value back to the last imported one
restores the source's control. A channel's rating, tags, color, call sign
and uploaded logo belong to the channel. Removing an uploaded logo
restores the source logo when available.

The display number need not be unique. `number_in_use` warns about a
duplicate, and the next free number considers live and scheduled channels.
`number_mode` can use the source's numbers, ignore them, or assign in
`list_order`.

- Turning on list order or changing `number_start` (1 to 1,000,000,
  default 1) renumbers channels without overrides in order of addition
  by ID. Switching away picks up the new mode at the next refresh.
- New channels receive consecutive numbers in document order after the
  highest assigned number, skipping whole numbers set by hand. Existing
  channels keep their numbers across reordering and temporary absence.
  Removal leaves the other numbers intact. Removing the highest assignment
  can make it available again.
- Any nonempty number an administrator sets in list order is an override.
  Clearing it returns the channel to assignment on refresh or renumber.
  `HoldSourcesOfNumberEdits` takes the source shared before the channel,
  so edits serialize with automatic numbering.
- `MaxListNumber` is 99,999,999. A renumber past it fails on
  `number_start`. A refresh leaves new channels beyond it unnumbered.

### Removing absent channels

`remove_unlisted_after_days` is 0 to 365, default 7. Only successful
refreshes of an enabled source advance the removal clock. The database
counts whole seconds since the last successful check, capped at a day
or two refresh intervals, whichever is shorter. It uses the interval in
force at the start of the gap. Manual schedules use the one day cap.

A failure, hold, source disable, configuration change, interval change,
window change, change to `changes_heavily` or restore interrupts counting.
The first success after an interruption restarts the clock without counting
the gap. A forced refresh removes nothing. A configured source that is on
with absent channels and at least three interrupted refreshes reports
`removal_stalled`.

`absent_clock` and `absent_from_refresh` mark the first miss. Before
removal, a returning station keeps its ID, switches, favorites, overrides,
collection places and mapping. At a positive window, removal requires both
the elapsed window and two counted misses. At zero, one counted refresh
can remove the channel immediately. `removal_in_seconds` is the remaining
counted time. `removal_due_count` projects what will be due by the second
success. `getAdminTVSourceRemovalDue` previews a proposed window before
saving it.

After notifying viewers, the store reads eligible rows through
`tv_channels_absent_idx` and removes up to 500 per transaction. It locks
the source and verifies its switch, status, generation, window, clock and
counted refresh number before locking channels in ID order. A mismatch
stops deletion. A failed batch can resume on a later refresh. The refresh
outcome reports `removed`.

Deletion cascades to locators, programs, favorites, rules and membership.
Affected collections receive new revisions and cues. Deleting a channel
or source schedules uploaded logo directories for collection in
`blob_gc_queue` after 48 hours. A restore restarts the absent timers and
miss counts in `backup.InterruptWork`.

## Guide data

`internal/livetv/epg` streams XMLTV with gzip support. Limits are 64 MiB
compressed, 512 MiB expanded, five minutes, 32 levels, 50,000 channels,
1,000,000 programs and 64 KiB per token. DTDs are refused. Missing stop
times use the next start on the same channel when available. Invalid
programs count toward the reported skips. Characters that XML forbids are
dropped. Titles and subtitles are cut at 500 characters, descriptions at
5,000, categories at 100 and ratings at 32.

### Guide rows whose ids are missing or unmatched

`livetv.MatchGuide` considers every imported live channel, including
disabled channels. It applies the following order.

1. Preserve `override` and `off`. An override survives a missing guide key
   and an edit of the scope. Match no other station outside the guide's scope.
2. Keep a match belonging to another guide, unless this one goes before it
   ([guide scope](#guide-scope)). A station has one guide.
   A `shared_id` left unmatched can still find a match on another guide.
   A station whose guide only keeps its listings can be taken by another,
   as described below.
3. Match an exact guide ID, then a unique match ignoring case. Shared and
   ambiguous IDs use the rules below.
4. Otherwise match a unique display name after `NormalizeGuideName` folds
   case and removes punctuation and spacing. Two equal names cannot choose
   a station. Ambiguous guide keys are excluded from the name index.
5. Leave the station `none` when there is no match. A guide channel with
   `NoPrograms` takes no new matches. A prior mapping survives a dark
   channel. The source's published channel list omits such entries.

#### Guide scope

`tv_epg_sources.scope` is `all` or `sources`; `tv_epg_source_scope` links a
limited guide to its live sources. `Mappable` reads the limited guides in the
snapshot it reads the stations in, as `MappableChannel.Scopes`.

- A limited guide never matches a station of another live source. One it
  holds there, as an older server may have left it, goes back to `none` at
  its next refresh, before anything is kept.
- For its live sources an enabled limited guide goes before one that serves
  all (`GuideScopes.First`). It takes a station that guide holds, by ID or by
  name, when it has programs ahead. The result does not depend on which guide
  was read first.
- The guide that serves all does not take such a station back while the
  limited one holds it by ID or name, even while its listings are only kept: a
  gap in the right guide must not bring back the wrong one. Once the limited
  guide's own applied refreshes have missed the station for as long as
  listings are kept, the station is open again under the rules below.
  Meanwhile it still counts among those that share its guide ID in the other
  guide, so a neighbor is not trusted for being alone on it.
- Turning a limited guide off undoes its precedence. Any other guide that
  serves the live source takes the stations it holds, by ID or by name, when it
  has programs ahead. The others keep their match and what is published. A
  manual refresh of the guide while it is off takes no station another guide
  has matched. Turned on, it goes before the guides that serve all again, but
  not before another limited one that took a station meanwhile.
- A limited guide that is on but fails keeps its stations. A failed or held
  refresh counts no miss, so they stay with it after their listings have run
  out, until it is turned off or deleted, or its scope changes.
- Two limited guides, or two that serve all, are equals.

An edit of the scope releases, in its transaction, the stations the guide
held automatically outside the new one: their match, its future programs and
its misses go, and the program on air ends. Then the guide itself is asked for
a refresh when it is on, with every guide that serves a live source that lost
stations or that the guide no longer goes first for. The guide's
`config_generation` stays: it is the same address, and what is published
stands. Turning a limited guide on asks for its refresh too, and turning one
off for that of every guide that serves its live sources. These requests are
best effort: they are held in memory, and one lost to a restart or an error is
not repeated. A guide with a schedule catches up at its next refresh; one
without (`refresh_interval_seconds` 0) needs a manual refresh.

`SetMatched` locks the guides a match maps to and takes from, and answers
`ErrStale` when the scope of one is not the one the match read. The refresher
then matches once more from the document it holds. It does so too when a
limited guide lost stations to another server's refresh between its match and
its write. Writes lock live sources, then guide sources, then stations.
Deleting a live source gives the guides limited to it a new revision.

Finish upgrading every server before limiting a guide. An older server does
not know scopes and can still match outside them. Its automatic matches are put
right at the guide's next applied refresh on an upgraded server, so not while
the guide's refreshes fail or are held, or before a manual refresh of a guide
that is off or has no schedule. An override made through the old server stays.

#### Guide channels missing from a document

Guide documents vary. One refresh lists a channel, the next leaves it out
and a later one brings it back. A mapped station whose guide channel is
missing keeps its mapping and the listings it has. It gets nothing new.
Missing means that the document does not list the guide channel, or gives
it no program that ends after now.

- `tv_channel_guide_misses` counts the applied refreshes in a row that
  left the channel out. After `GuideKeepRefreshes` (three) over at least
  `GuideKeepFor` (24 hours) the station is matched again from nothing and
  its future listings go. The step that records a refresh as successful
  counts the misses, so a failed or held refresh, or one whose publication
  fails, counts none. `last_missed_at` is the latest, so that a limited guide
  has given a station up by its own refreshes and not by time passing.
- While a guide ID is missing, a guide channel of the same name does not
  take the station, unless the document lists it for the first time. The
  ID was then most likely renamed.
- Another guide that lists the station's guide ID with programs ahead takes
  it from a guide that only keeps its listings. A name is not enough before
  the first guide has given up on the station. The first guide has the
  station back when it lists it again (`MappableChannel.TakenFrom`), unless
  an administrator chose the other one.
- Nothing is kept when an administrator changes the match, when the
  source gives the station another guide ID, or when the guide is given
  another address or file. A station matched by name loses that match when
  its source gives it another name (`ApplyLineup`).
- `channels_lost` and `channels_gained` count the stations that had or
  have listings ahead before and after a publication.

#### IDs shared by unrelated stations

`guide_shared.go` and the examples in `guide_shared_test.go` define the
following cases.

- Count multiple uses of an ID within one live source. Overrides, disabled
  guide matching, other sources and stations absent for at least
  `SharedIDAbsentFor` (seven days) are excluded. A long absent station
  already marked `shared_id` retains that status while absent.
- One XMLTV declaration may have multiple aliases, including a brand,
  channel number and call sign. Repeated declarations increment
  `GuideChannel.Declarations`. `Declared` retains the first name of each
  of the first 64 named declarations. Subsequent declarations still count
  against a majority. Keep the first available icon.
- For repeated declarations one anchor must resemble more than half of
  them, counting itself. A chain of pairwise matches is insufficient.
  Exactly half can form a family if it has at least two members, every
  declaration was retained and all remaining names are isolated. Two
  equal families or two unrelated names remain ambiguous. Numbered feeds
  with matching labels for a single event of at least two distinctive
  words are a special case.
- A station resembling only the stray declarations loses the ID. On an
  ambiguous ID the only possible winners are the unique largest group of
  two or more copies, each resembling a majority of declarations. Even on
  a single declaration, multiple winners must be copies with an anchor
  resembling a majority. Comparisons are bounded to 32 distinct names
  by words or numbers and 32 number sets.
- Resemblance accounts for accents, region and language prefixes, bracketed
  labels, quality and variant tags, filler words, initials, spacing and
  joined words. Generic words or numbers alone cannot relate different
  names. Disjoint numbers conflict. A name with only a number can match
  another rendering of that number (`Channel Four`, `4`). Generic plurals
  can match their singular (`Daytime Movies`, `Daytime Movie Network`).
  Initials may share a suffix (`GAF Family`, `Great Alpine Family`).
  Different brands followed by `News` alone stay distinct. For scripts
  without spaces a contained name must cover more than half the other.
  Where no script can be compared, a lone transliteration needs manual
  mapping. Only the unique largest group of matching copies can qualify.
- The ID's own station keeps it even when the names on the ID say nothing
  of one another. `keepOwn` reads the ID and the declared names: a name
  that abbreviates one of them, adds a region to it or carries its number
  is the station or a copy of it. Two names with different numbers never
  are.
- A rejected ID remains visible to admins as `shared_guide_id` with its
  source and key. `GuideMatch.Matched()` accepts only `override`,
  `guide_id` and `name`. A shared ID provides neither programs nor a logo.
  Its previous show ends at the decision and its time has no listing from
  then on.

### Refresh requests and publication

The core combines activation requests in one worker. It retains up to
`MaxTurnedOnKept` (20,000) channel IDs, then represents larger batches by
source or all visible live channels. Pending work waits while live viewing
is off. The process checks the switch again within a minute and retries
a failed read. Pending activation work is local memory. Scheduled passes
recover coverage after restart.

- Resetting to automatic matches the channel in the same request, with
  `MatchGuide` over the stored guide channels (`TVLiveGuide.matchNow`).
- An override asks its guide for a refresh. Resetting to automatic and
  importing new or returning stations on an enabled source ask every
  enabled guide that serves the station's source. `off` asks none.
- For individual channel activation, `epg.Store.GuideSourcesFor` asks the
  mapped source or, for unmatched channels, guides that have yet to publish
  their current configuration and guides listing the ID in any case, of
  those that serve the channel's source.
  Activating a source with unmatched channels also asks every enabled
  guide that serves it. Its last document may predate a station imported
  while the playlist was off, including one that can match only by name.
- `GuideRequests.RequestSettled` waits five quiet seconds, at most 30
  seconds from the first request. The server requests a refresh at most
  once per guide every five minutes (`GuideRequestFloor`). It retains
  requests during that interval. An already running job may have missed
  the new station, so a trailing request retries every 15 seconds until
  one starts. Explicit admin refreshes bypass the floor.
- The collector checks time coverage before dropping unmapped data. The
  refresher rereads the lineup after parsing, and `SetMatched` changes
  only mappings that still match the values read. An admin edit or a
  competing guide can win. Mapping changes take guide locks before channel
  locks, in ID order.

`GuidePublisher.Publish` publishes only enabled, present live channels.
It keeps the first program at each start and cuts overlaps at the next
start. Rows cover the previous 48 hours and next 14 days. Matching a row
by channel and start preserves its ID. A row that ended before that
window but has not been pruned is not matched: a program that now takes its
time replaces it under a new ID. Future shows missing from the
document are removed. Shows
that already started stay as aired except for overlaps or reassignment
of an invalid shared ID.

Each transaction takes the guide source `FOR SHARE`, checks its generation,
then locks a batch of channel rows `FOR NO KEY UPDATE` in ID order.
It rechecks the source, key, switch and presence under lock. Reading the
stored schedules in a subsequent statement sees any writer that finished
while the batch waited. A batch holds up to 50 channels or 2,000 incoming
programs, keeping a larger single schedule whole. The publisher skips
matching program sequences and writes at most 1,000 rows per statement. A
rollback leaves that batch untouched and sends no change event. Earlier committed
batches remain visible. These regenerable rows use `synchronous_commit`
off locally to the transaction.

After a publication `GuideSource.NextEarly` decides whether to read the
guide once more before its next planned refresh. It does when a tenth of
the stations it feeds run out of listings before then, 30 minutes ahead of
that time and never before half the interval has passed. An early refresh
that brought nothing later rests the rule for seven days (`GuideEarlyRest`).
A station that has run out counts with the end of its last listing, for as
long as that listing is stored.

### Time without a listing

No row is stored for time that no listing covers. Every read makes one
slot of each stretch between two listings (`internal/tv/no_listing.go`),
however long. The slot has the origin `placeholder` and uses the channel
name. Its ID is `nl.`, the end of the listing before it and the channel ID,
so it is the same through every window and reads back without a row. With
no listing before or after it, the slot is cut to the UTC days that the
read touches. A stretch under a minute stays unavailable time.

On the wire such a slot has `listing: none`. A station whose
`placeholder_seconds` is zero shows that time as unavailable instead. Any
other value from 60 to 86,400 has the same effect. A program that the
profile may not see is not time without a listing.

A channel holds at most 500 programs in any rolling 24 hours, counted over
real programs alone.

Older servers stored such slots an hour at a time, two days ahead. Every
read leaves stored ones out. The clean-up every six hours (`Publisher.Prune`)
deletes them in batches and passes over rows that a publication holds. A
publication never reuses the row of a stored slot.

### Program information and mapping suggestions

`withoutRaisedMarks` takes a trailing word of raised letters or small
capitals that reads "Live" or "New" off a title and sets the matching flag.
`GuideProgram` carries title, subtitle, description, rating, categories,
episode numbers, year, language, credits, premiere and repeat flags, star
rating, external IDs and icon. `getTVProgram` includes credits and language.
External IDs remain internal. A season and episode number at the start of a
description or the end of a title is moved into the number fields when the guide
gives none there. Year is limited to 1870 through 2100, credits
to ten and external IDs to eight. `<icon>` supplies the image, encrypted
per program ID. Repeated publication compares decrypted addresses. A key
change that prevents decryption forces replacement or clearing.

#### What a program is

Many guides give a program no category. `internal/tv/programkind` works out
whether it is a movie, a series, sports, news, music or shopping, in two parts.

`Infer` runs in a publication, over one guide channel's schedule at a time, and
the row keeps its answer in `inferred_kind`. It looks at nothing outside that
channel, so its cost follows the number of programs (300,000 took about two
seconds) and its answer does not depend on what else the guide lists.

- A film is a program of 75 to 270 minutes that names its cast in parentheses
  after the roles, or whose description opens with a genre and a year. On a
  channel that such films and other long one-off programs fill for at least
  60% of its airtime, a long one-off program is a film too. A program on at the
  same time on two days, a fixture or an edition ("Cup 26/27", "Marathon 2026")
  is not one.
- A title whose other airings on the channel have episode numbers is a series
  when it is about as long as they are.
- "News" in a title, a sport's name before a pairing ("Home vs. Away"), "music
  videos" and "paid programming" say it themselves. A channel whose programs are
  mostly short and titled "Artist – Song" is a radio channel.

`Resolve` runs on every read, since a channel can be renamed or change its
group without a refresh. It takes the first that applies: the kind an
administrator set on the channel (`tv_channels.program_kind`, `none` for no
kind); the library item; the guide's categories; a sports channel by its group
or its name; news, sports or shopping by the title; an episode number; the rest
of what was inferred; the channel's group; a shopping channel's name. A group that calls
itself "Entertainment" says nothing, and an inferred film loses to a group that
names another kind of channel. `kind_inferred` tells a client which it got.

`kids` is never inferred. It reads as a promise that a program is fit for
children, and a kids channel shows adult cartoons at night. Only a category of
the guide that says so gives it ("Animation" does not), or an administrator who
sets it on a channel.

`tv_sources.infer_program_kinds` turned off takes every inferred kind off a
source's channels at once, one from an episode number too. What the guide's
categories state and what an administrator set on a channel stay. Guide
refreshes store `inferred_kind` all the same, so turning it back on needs no
refresh. Both columns are read with the channel and are part of its digest: a
change moves the lineup generation and revision, and viewers read their guide
again.

A wrong kind is worse than none, so what is unsure stays without one. The rules
were measured on two guides without a single category. On the first (one
country) 82% of the programs in its general entertainment group got a kind; on
the second (7,000 channels in many languages, with no playlist groups to go by)
69% of all programs did. A film inferred from its channel was right for 98% of
230 titles read by hand on the second guide. Words are read in English and a
few other languages, so a guide in another language leaves more without a kind.
Measure a change to a rule the same way, on sports and talk channels above all:
they show long one-off programs too.

`listAdminTVGuideSuggestions` accepts limits 1 to 25, default 8. It reads
enabled guides with stored channel lists. A missing or scheduled channel
returns `404`. Rank by `guide_id`, `same_name` then `similar`, with distance
in core words followed by source and key as tie breakers. A duplicate
display name can offer both choices. A `shared_guide_id` suggestion
comes last. It is shown to explain the missing match, not to be picked.
Only an explicit mapping writes a choice. A disabled guide cannot accept
a new override (`422` at `guide_source_id`).

`tv_epg_source_channels` stores declarations and an index on guide source
and lowercased key. `channels_generation` advances in the transaction
replacing that list. `GuideNamesCache` builds one guide at a time, shares
work across callers, and prevents an older generation replacing a newer
one. It counts retained strings and parsed names against 256 MiB, evicts
idle entries in order of last use or after ten minutes, and protects
entries in use. Deleting or disabling a guide cancels its build. When a
set cannot fit, `GuideChannelsByKey` offers only ID matches for that source
and the response sets `partial`.

## Ingest and packaging

### Transport and pacing

The adapter accepts MPEG transport streams over HTTP and HLS containing
transport stream segments, clear or encrypted with identity AES-128.
It decides from the response, resolves child paths relative to the final
playlist URL, skips duplicate segments and supplies a continuous stream
of whole 188 byte packets. The highest bandwidth compatible variant wins,
with ties going to the first. A master that lists H.264 and HEVC variants
gives the H.264 one, which every client plays without a conversion. An audio
group needs a rendition in the selected variant. A master requiring a separate audio playlist is refused.

A refused answer either says what the channel is or may pass. Only the first
kind marks the channel for a day (`ErrUnsupportedSource`): AC-4, named
by the program map or by every variant of a master, a program map that names a
conditional access system, video that is scrambled for the whole megabyte the
probe reads, and a live playlist with fragmented MP4 or byte range segments, or
with encryption other than identity AES-128. Everything else may be something
else a minute later (`ErrStreamUnreadable`): a finished playlist, whatever is
in it, a broken one, a media file, another format's manifest, a wrong key, a
stream without a program map or without video. Such a channel is dialed twice
more, after two and five seconds, then rests as after a packager failure, and
is never marked. An HTML error page is dialed as often and starts no rest.

The feeder keeps one connection per feed, a ten second watchdog and a
minimum two second dial gap. `RedialWaits` are 1, 2, 4, 8, 16 and 30
seconds with jitter. Recovery requires 30 seconds of stable input.
Short streams advance two steps. Five consecutive short streams or a
spent 60 second `RedialBudget` end the feed. Redials across a source
share a burst of four followed by one every five seconds. A new dial
waits 300 ms after the last close.

A viewer waits on a first open. When the source says the channel is not
there (404 or 410) or answers with a page, the feeder dials again after two
and after five seconds and then ends the feed, five to six seconds in all.
Some sources answer so for a few seconds while they start a channel. It
leaves out a dial the source has no shared redial left for. Any other
failure of a first open keeps the schedule until the hub's start timeout. A
channel that has played keeps it too, whatever the source answers, but for 401
and 403. Those end the feed at once, with one exception for HLS below.

A 429, 456, 509, 503 with `Retry-After` or exhausted tuner capacity can
pause the source. An upstream 401 or 403 pauses that channel for 30
seconds. A second refused station in that period pauses the source. The
refusal itself carries the remaining pause as its `Retry-After`.
Explicit slowdown uses 15 seconds to five minutes. A capacity pause can
end when a slot becomes free. An explicit provider wait survives closing
the failed stream. The same policy governs child playlists, segments
and keys. HLS publishes a pause before draining any queued media. A
start refused during the pause reports the remaining `Retry-After`.

An HLS channel that is playing goes on through another channel's refusal and
through a stream limit another channel met. Only a rate limit of the source, a
429 or a 503 with `Retry-After`, holds its requests as well. When a playlist,
segment or key at another address than the channel's own answers 401 or 403
after media has played, the session has most likely run out. The feeder then
asks the channel's own address again, once. A refusal there, or of what it
leads to, is final.

A blocked destination gives `422 tv_source_refused` and ends redialing.

### Program and track selection

`internal/livetv/internal/mpegts` supplies the parser used by the probe,
ring and HLS watcher. It assembles sections across packets, follows
pointer fields, ignores announcements of future PATs and PMTs, and
requires the PMT for the first program identified by the current PAT.
The first video and audio tracks of that program are selected, including
audio identified by private descriptors. FFmpeg maps the selected
numeric PIDs. All stages agree even when Opus precedes AAC.

`StreamInfo` records the transport, program, selected PIDs, codecs,
picture format and dimensions, audio profile, core profile, rate and
channel count. The hub adds the channel ID. The feeder adds the version
of the locator it opened. A change to program, framing, track selection,
codec or copied picture size updates the facts used by the next plan.
A new track cannot inherit the old profile or layout. A newer feed
notification takes precedence over a stale reader's report.

A 32 MiB `Ring` per ingest holds input. Readers start at a current
program map and keyframe. For HEVC that is a random access picture with the
video, sequence and picture parameter sets it needs. A redial, new map or
picture change invalidates incompatible starts. A packager that starts before
anybody has watched the channel begins at the first keyframe since the source
was dialed, since a source sends what it had at once and nobody has seen it.
That goes for both outputs, and for one planned again for the same stream.
Every other reader starts at the newest. A slow reader never blocks another
reader or the writer. `ErrRingLapped` starts a new epoch.

### The two outputs

A channel has one ingest, and up to two outputs made from it. The common
output is H.264 in transport stream segments, which every client plays. A
channel whose source sends HEVC has a second one: that video as it came, in
fragmented MP4 segments, for players that declare it
([The HEVC output](#the-hevc-output)). Viewers of one output share it. The
planner decides the common output from the stream alone.

| Input | Output |
| --- | --- |
| Progressive H.264 with verified 8 bit 4:2:0, at most 1920 by 1088 coded pixels, safe groups of pictures and suitable keyframes | Copy video. |
| Other supported H.264, HEVC, MPEG-1 or MPEG-2 | Encode H.264. Deinterlace flagged frames with `bwdif` when required. Scale large or initially unknown dimensions to fit 1920 by 1080 with even dimensions and the original aspect ratio. Tone map HDR10 and HLG to SDR. |
| 4K in HEVC (3840 wide or 2160 high, or more) that is converted | The same, but to fit 1280 by 720 (`reduced`). Above 30.5 pictures a second, or with no stated rate, every second one is dropped, and the captions with it. |
| Any audio in `hls.decodableAudio`, including AAC, LATM, AC-3, E-AC-3 and Opus | Encode AAC-LC stereo at 192 kbit/s. AAC with one or two channels and LC profile, or ADTS with an LC core at 32 kHz or above, is copied in the HEVC output only (`audio_gaps`). |
| Video without audio | A silent rendition until audio appears. |
| No video, AC-4 or a codec outside the planner's supported set | `ErrUnsupportedSource`. |

Only a video transcode counts as a conversion. The live owner keeps no slots
for them, and nothing caps how many the server runs at once. The switch for
playback transcoding, each account's transcode limit and each transcode node's
own job cap are the only bounds, by decision. Each converted channel costs the
same however many watch it. In software, a 1080p60 H.264 channel with AC-3
audio took 1.7 processor cores while it ran, 3.9 while it started, and 284 MiB.
A 1080p50 HEVC channel took 2.3 cores, and 3.0 in HDR10, which is tone mapped
too. A copied channel took a hundredth of a core, and two with its sound made
anew. A small server without a hardware encoder can be slowed down by a few
converted channels. Turn transcoding off, limit accounts, or route encodes to a
worker there.

4K in HEVC takes far more, nearly all of it to decode, so the conversion gives up
size and pictures to keep up. 4K in H.264 is a third of the work and is converted
like any large picture. At 50 or 60 pictures a second it took 2.3 cores in SDR
and 2.6 in HDR, and 450 MiB, and ran at 1.04 to 1.28 times the channel's speed.
Two such channels are more than four processors can do. A hardware encoder
helps with the encoding alone: decoding is not done on it yet. A server with
fewer than four processors (`GOMAXPROCS`) and no hardware encoder does not try
(`ErrTooLargeToConvert`). Workers are asked first, each about itself. The start
is refused with `tv_unsupported_source` for that viewer, and recorded as
`too_large_to_convert`. The channel is not marked, because a player of HEVC may
still watch it. The hub remembers the refusal for ten minutes, so the next start
closes and dials nothing. A refresh of the source ends that too, for an
administrator who has just added an encoder or a worker.

The decoder skips the pictures no other refers to. In most broadcasts that is
every second one. A stream that has fewer of them gives fewer different
pictures, each shown twice. HEVC sent as single fields (1080i) is not put
together again: its picture comes out half as high.

Every conversion has to show that it keeps up (`hls/pace.go`). A packager that does
works off what came and then waits for the source. One that is too slow never
waits. So from ten seconds after the start, the measure is how much it makes while
it is busy without a pause:

- Two spans of ten seconds in a row below 0.9 seconds of the channel a second end
  it with `ErrConversionTooSlow`, about 30 seconds after its start. One slow span
  can be a hard scene or other work on the server.
- One that is hardly too slow ends once it is ten seconds behind. At 0.95 times the
  channel's speed that takes about three and a half minutes. Its viewers wait for
  a second every twenty until then, which is no reason to end it sooner.
- Falling out of the ring ends nothing by itself. A source that was gone can send
  half a minute at once, which no packager reads in time. Five falls end it when the
  source never had it wait between them: a source that sends in bursts as large as
  the ring hides a slow conversion otherwise.
- Of two that are too slow together, the later one is judged and the earlier one
  only after it. If the server has room for one, one stays. While viewers change
  channel all the time, that can take until they stop.

Whoever was there first keeps their channel. A conversion that kept up once is left
alone, unless it falls out of the ring. It is then measured as at first, and if it is
too slow, the newest conversion that began since it kept up ends in its place, and
it is measured again. That happens once, until it has kept up again: a channel that
is slow for a reason of its own costs at most one that is not. Of two opened within
seconds of each other, before the first has shown that it keeps up, nothing tells
which is at fault. If the later one needs so little that it keeps up, the first one
ends.

A conversion that is found too slow is first planned again, on the same ingest and
with the same sessions, at 720p with the same pictures a second
(`Planner.TooSlow`). The planner remembers that for ten minutes, by the channel and
its picture. Only a conversion that has no smaller picture left ends: one that is 720p
or less already, and a 4K HEVC one. So does one found too slow before its first
viewer could begin, whose start has no time left, and one that made room for an
earlier conversion (`ErrConversionMadeRoom`), which needs the processor time at
once. The next start of either is planned at 720p. Only the converted output ends.
Its viewers' next start is refused with `tv_stream_limit_reached` and
`conversion_too_slow` while it rests: the server may have less to do soon. The
channel is not marked. The rest keeps nobody from the common
output once the channel's video needs no conversion any more.

The administrator's settings for the library hold here too. A channel whose
source is 4K (3840 wide or 2160 high, or more) is converted only while
`allow_4k_transcode` is on, and an HDR one only while
`playback.transcode_software_tone_map_enabled` is. Both are read when a
conversion starts or is planned again. A viewer who needs one that is off gets
`conversion_off`. The HEVC output is no conversion, so neither touches it.

`Planner.Decide`
returns the plan and stable `PlanReason` codes. The packager watches
later sequence headers and audio facts, including the first PMT in each
epoch. Unsafe copies, such as open groups of pictures, field coding,
format changes or excessive keyframe gaps, trigger a new decision.
The planner retains unsafe copy and observed audio facts per stream for
one hour, up to 512 entries per set.

CEA-608 and CEA-708 stay in band. A copy keeps them in the video, HEVC
included, and a conversion carries them over. The scanner observes commands and
complete service blocks throughout the stream. Other subtitles, such as DVB
subtitles and teletext, which many HEVC broadcasts use, are not passed on and
not listed. The master playlist and
`inventory.captions` list observed services. Before a service appears the
master leaves the caption declaration open so players can detect later
cues. A single quality and primary audio track require no selector.

### The HEVC output

`Hub` gives a session this output when the stream can be copied
(`Planner.PlanHEVC`) and `client_capabilities` takes it. It checks, in this
order:

| Check | Otherwise the session gets the common output, with `hevc_not_given` |
| --- | --- |
| The stream is progressive HEVC, 8 or 10 bit 4:2:0, at most 4096 by 2304, and no copy of it proved unsafe within the hour | Nobody gets the copy, and the plan's own reasons say why. |
| `video_codecs` holds `hevc` | `not_declared` |
| `dynamic_ranges` holds the stream's `hdr10` or `hlg`, when it is HDR | `not_hdr` |
| The picture fits `max_width` and `max_height` | `too_large` |
| The copy's measured bitrate fits `max_bitrate` | `too_fast` |

The bitrate is known once a copy has run. A start that turns out to be above
`max_bitrate` is moved before it is answered. The reason is the session's own (`Session.NotGivenHEVC`), not the
output's. A start whose conversion is refused records it too, so the history
says HDR, for example, where a player of HEVC was refused on an SDR screen.
The history counts that one apart (`ReasonKey`).

An output starts with its first viewer and stops 12 seconds after its last one
leaves, while the ingest goes on for the other. Both read the same ring, so the
source sees one connection. Only the common output of an HEVC channel is a
conversion and is charged to an account. When its conversion is refused or
fails, only the viewers who need it are refused or ended. A rest after a failure
is per output as well: `StreamAdmin.Resting` names it.

The packager writes HEVC as `hvc1` in fragmented MP4. FFmpeg's input begins at
the first picture a decoder can start at (`hls/keygate.go`), pictures of an open
group that refer to what came before are dropped at the start of a run (behind a
drop from the second group too, since Chrome can lose the first), and the
parameter sets are taken out of the video and into the init file. Each run has
an init file of its own, named by `#EXT-X-MAP`. The master takes `CODECS`,
`RESOLUTION`, `FRAME-RATE` and `VIDEO-RANGE` from the init file and the first
segment, so it says what was written. A change of the parameter sets
starts a new run. More than three such changes in two minutes, starting points
too far apart, field coding or another format make the copy unsafe
(`copy_unsafe`), and its viewers move to the common output on the same session.

Players get the picture and the sound of the copy as two tracks. The master names
the sound's playlist, `sound.m3u8`, in `#EXT-X-MEDIA`. It lists the same segments
as `index.m3u8` with `sound_` before each name, so numbers, lengths and
discontinuities agree. FFmpeg writes both tracks into one file, each in a fragment
of its own, and the server hands out one of them (`hls/tracks.go`).

They must not share a file. Chrome keeps one file's tracks in one buffer. A segment
that arrives out of turn, after a rewind or behind a drop, then removes the end of
the picture before it, because its sound begins earlier than its picture. The next
open group of pictures refers to what was removed, and playback ends for good.
hls.js also shows no captions of a file with both.

hls.js decides where a segment goes, and Chrome plays what lies there. If one
segment comes to lie over the start of another, pictures refer to what was
replaced, and playback ends for good. So nothing may be off by even a little, since
it adds up with each jump and each drop:

- A segment begins where the one before it ended, for the decoder as well, and the
  playlist gives that length to the microsecond. FFmpeg counts from keyframe to
  keyframe, but an open group is shown from before its keyframe. So the server
  writes the header of a picture segment anew (`servedTracks`).
- There is no edit list. Chrome follows one and hls.js does not. A client that
  reads the copy with FFmpeg's own demuxer has to know that FFmpeg shows such
  pictures late, by as long as they are reordered.
- A run's sound begins where the sound of the run before ended. Chrome plays sound
  on over a gap and is then ahead of the picture.

A player goes no further than the sound does. Where the source sends none for a
while, the server fills the hole with silence (`hls/silence.go`). A long hole
needs more ([Holes and losses](#holes-and-losses)).

Lost pictures start a new run, as in any copy
([Holes and losses](#holes-and-losses)). Here Chrome on a Mac stopped at about one
such place in twenty.

Neither kind of run counts as a restart, for the packager's limit of eight in two
minutes or the hub's of 20 in an hour. A channel with a loss every minute would
otherwise end within the hour. The server's log has a line for each.

A move to the other output is an epoch change to a player: its media playlist
answers `410 tv_epoch_retired`, and the master names the new one. The epochs of
the HEVC output are counted from 1,000,001, so an address of one output is
never one of the other.

A client declares what its player shows on the output it plays to now. The
server does not follow a change of that output: the client starts the channel
again.

### Direct viewers

A viewer whose player takes the source's transport stream (`TakesDirect`) is on the
ingest and on no output. Ranking, limits, the grace period and the source's
connection count them as any other viewer. There is no packager, no scratch space and
no conversion charge, and a start needs no output that rests or may not convert.

The ring indexes every start it holds by the program's clock (`hub/ringdirect.go`).
`Hub.SessionReader` begins eight seconds back, further on a channel known to arrive
unevenly or where an administrator set it, plus the viewer's extra buffer, and never
further than half the ring. A viewer who joins a running channel
has that much in hand at once, or what the ring holds when that is less. No session
is given anything older than its rewind window, or than 20 seconds where that is more
or there is none (`furthest`). That holds by the clock and by arrival, even when it
means less buffer or waiting for the next picture. A reader ends when it falls that far
behind, and when a check finds that this bound has become smaller.

The reader ends at a redial, a jump of the clock, another program or picture, and when
the writer has lapped it. Nothing is repaired for these viewers: their players open the
stream again. Only a stream of one program is given, since every packet is passed on.
Once a stream has another map or picture than its probe found (`Ring.reformed`), nobody
is given it as it comes until it is dialed again. Its direct sessions end as
`source_changed`, and their next start is packaged. A change between interlaced and
whole pictures alone counts only for players that do not take both (`Ring.fits`).

`delivery/stream.go` holds one response a session. It checks the session, its
credential and its access every four seconds from the request on, also while it waits
for a picture (`FetchGuard.Recheck`). That extends nothing, and a check that is not
passed or cannot be made ends the response. Checks run between writes, so a player that
takes nothing can put one off for as long as a write may last. The end of the session closes the reader,
and so does a newer request. Each write has 15 seconds. A server that does not own the
channel passes the response on for as long as it runs itself.

### Epochs and recovery

`Packager.Start` uses the ingest's lifetime context. Each epoch runs one
FFmpeg process group with the ring on standard input and only the pipe
protocol permitted for input. `Ready` closes after two playable segments
or an earlier termination, and `QuickRendition.Opened` after the first part
([Starting on parts](#starting-on-parts)). Always read `Rendition.Err` after the signal.
The hub bounds startup to 30 seconds. A nil master means the channel
is starting. The first output segment supplies the actual resolution
for the current epoch's master.

An epoch is one media playlist and its timeline. A restart of FFmpeg is a
new run, in a folder of its own. When the first segment of a run has the
codecs and picture size of the epoch before it and fits its target
duration, the run continues that epoch: the playlist goes on after
`#EXT-X-DISCONTINUITY`, segment numbers run on, and viewers keep their
rewind window and their place in it. `#EXT-X-DISCONTINUITY-SEQUENCE` counts
the discontinuities that have left the playlist. A folder goes once its run
is over and none of its segments is served. A run that does not fit begins
a new epoch, and the one before is retired.

Transcoding requests a keyframe every two seconds. A copy cuts at the first
input keyframe at or after each multiple of two seconds. Its target duration
comes from the first finished segment and observed spacing. The target is
constant within an epoch, at most six seconds for a copy. A later run whose
first segment fits it keeps it, though it would have learned a longer one by
then, so a drop does not cost the rewind window. A segment past the target
starts another epoch at the cap. A recurring overrun within ten minutes or an
initial measured gap past six seconds can force a transcode. Longer copied
segments require client validation.

A clock jump, discontinuity, lapped reader, process exit or failure to
finish segments on flowing input starts a new run. The HLS package
documents which discontinuities a transcode can rebase. At most six
such recoveries are allowed in two minutes. The packager bounds restarts
to eight in two minutes. A hardware encoder failing before its first
segment falls back to software. Unless the input had no pictures, that channel is
encoded in software for ten minutes. Other channels still try the hardware. Once
it has failed on two channels and made no segment since, every channel is encoded
in software for ten minutes. A failure no longer counts when the CPU makes
nothing of that channel either. The previous run's segments are served until the
new one has a segment. Epoch numbers advance across replans on the same ingest. A client
receiving `410 tv_epoch_retired` reloads the master.

A channel packaged on a transcode node plays on through short network trouble.
The node keeps a job for 15 seconds without input (`inputLease`), and for that
long the owner sends a failed batch again, with the same sequence number. If
the channel falls out of the ring meanwhile, the owner goes on from the newest
start and the node begins a new run there. The owner reads the scratch budget
for each batch and gives that read two seconds, so a database that hangs does
not hold the input either. A refused connection means that the node is gone
and ends its channels at once.

#### Holes and losses

A source can leave its sound out while the picture goes on. hls.js loads nothing
after a segment without sound, so a hole of about three seconds stopped every
H.264 channel in a browser for good. The common output's sound is therefore always
made anew, also AAC that could be passed on: the encoder fills the hole with
silence. It costs one to two hundredths of a core for each channel and is no
conversion, and the plan's reason is `audio_gaps`. The HEVC output copies its
sound and fills holes itself.

FFmpeg itself can't do without sound for long. It holds the picture back until the
sound comes, and loses that if the run ends. It takes a sound that is back after more
than ten seconds for one whose clock jumped, and puts it where it stopped. A copy
that begins without sound fails. So the packager sends it silence in the sound's
place (`hls/soundgap.go`), once the program's clock has gone on for eight seconds
without a packet of sound. The silence stays that far behind the clock. In a run that
begins when the sound is gone already, that time counts, down to two seconds. A run
that copies its sound and has had none is sent some within half a second, for the
time before its first picture.

Eight seconds because sound can also come late, once or always, or in blocks behind
its pictures, and is then played in full. It must never follow silence for the same
time: FFmpeg would take that for a clock that went back, and move the picture too.
So sound that is later still is left out up to where the silence ends. During a hole
the playlist stands still for about nine seconds, once for each hole.

Times that can't be are damaged, and the packager goes on counting by the clock.
Three packets in a row that agree on such times have another clock, as when sound
from before a jump comes after it. And late sound is never from before the silence.
If it is, a copy begins a new run with it.

This is for sources with AAC in ADTS frames, AC-3, E-AC-3, or MPEG-1 audio (MP2 and
MP3, which a transport stream does not tell apart; `hls/silentsound.go`,
`hls/silentac3.go`). Silence must match the sound exactly: FFmpeg sets up its filters
anew when the sample rate, the channel layout, or what AC-3 says about how it becomes
stereo changes, and then fills no hole before that. The packager keeps up to 32 KB of
the end of the sound sent to FFmpeg and reads those bits from the last whole frame,
wherever it begins; a header counts only if another frame, or the end of the sound,
sits right behind its frame, and the next run carries that kind on. AAC is read from
the header that begins a packet. Before any sound arrives, silence uses a kind guessed
from the probe; if the first packet of sound then does not say its kind (whole frames
filling it, with E-AC-3 alone unless the probe told its channels), a new run begins
with it and guesses no more until it has had sound. A kind once read holds across
damage until sound says another, and goes on to the next run; no silence is sent (and
it is logged) only for sound that never said its kind or says one with no silence (7.1
E-AC-3 or AC-3 at 16, 22.05, or 24 kHz). When sound comes back after a hole in another
format (another sample rate or channel layout) and is encoded, one frame of silence in
the new format goes ahead of it where the old sound or its silence ended, only if its
first packet says the kind; this holds for AAC too, and a run copying sound gets none.
Other sound, such as AAC in LATM or DTS, gets no silence. With any sound that gets no
silence, the common output still has the faults above; in the HEVC output such a sound
begins a new run when it is back after more than nine seconds, at most thirteen times
in two minutes, losing what FFmpeg held back.

When packets of a copied picture are missing, by bad reception or because a
source reconnected at once, the pictures up to the next keyframe can refer to what
was lost. Decoders fail at those: Apple's hardware decoder at each of them, and
Chrome's stops at some, more often the more pictures are missing.

An H.264 copy is mended before FFmpeg reads it (`hls/mend.go`). The picture that
lacks packets is replaced, at its own time, by one in which every macroblock is
skipped (`mpegts.RepeatH264`): some twenty bytes, written by the stream's own
parameter sets, that show the last whole picture again. If no other picture refers to
it, that is all. If others do, each picture up to the next keyframe is replaced. So the
picture stands still until the next keyframe while the sound, the captions and the
packager's run go on, for every player of the copy. No player loses any of what it
has buffered, which matters most to one that began on parts and has a second or two.

- **A lost keyframe** is replaced by the one before it, unchanged, because a segment
  has to begin with one. The picture that stands still is then that older one. A
  keyframe of which nothing arrived is noticed when it is overdue by the longest gap
  measured between two.
- **A picture that is missing altogether** gets one in its place too. After more than
  twice the time from one picture to the next, Chrome drops all up to the next keyframe,
  and the picture stops for longer than it had to. In a long hole a decoder also could
  not tell how often the count of when pictures are shown began anew.
- **The packets' counter** tells of a loss, but for one in sixteen that goes on by
  chance. Then the pictures' own numbers can tell, or their length. Packets missing
  from within one picture can still go unnoticed.

The mender passes on what it can't mend, for the watcher to find: a loss before the
first keyframe or longer than five seconds, a jump of the clock, a stream with several
pictures in a PES packet or one picture in several, one whose pictures number
themselves in a way of their own or have fields, and a source that damages or miscounts
more than half of its pictures. Then, as for any loss in an H.265 copy, a new run starts at
the next keyframe, in the same epoch. The price is what lies between the last whole
segment and that keyframe, sound included. A lost keyframe would otherwise also make a
segment longer than the epoch allows, and a new epoch costs viewers their place. A
source put together from segments may count its packets anew at each, which is no loss:
the last packet of a picture is filled up, so one that has its end is seen to, and the
pictures' numbers tell whether whole ones are missing.
One with more than four such losses in two minutes is bad, or counts wrong, and the
copy then takes it as it comes. A conversion decodes what comes and needs none of this.

A copy passes each picture on, and the sound that came with it, once the next one
begins, or after a quarter of a second: a large keyframe takes that long on a channel
that is sent evenly. Behind a loss it can be a second, until it is clear what a picture
is. A loss in the rest of a picture that was passed on starts a new run, and on a channel
with few pictures a second many losses do.

A run of an H.264 copy begins with its picture. FFmpeg starts at the first keyframe,
but would pass through sound before it, up to a whole group of pictures. hls.js takes
a segment's first sample as its start, leaving sound up to 0.8 seconds off the
picture after seeking back. So the packager drops early sound, including packets
without timestamps for at most one second after the first keyframe; if the server
never recognizes a keyframe, sound passes through after eight seconds. AVPlayer
stalls the picture when sound starts later, and hls.js loads nothing after a segment
without sound. So sound of any of the four kinds above that starts within ten seconds
after the picture gets one frame of silence at the picture's timestamp if its first
packet says its kind, and FFmpeg fills the gap; this silence ahead applies to
conversions too. The HEVC output already trims sound to its picture in the segments.

Headers cannot tell HE-AAC from plain AAC-LC at 24 kHz or below; HE-AAC headers report
half the real sample rate, and FFmpeg encodes a whole run at the rate of the first
sound it decodes. When the headers report less than 32 kHz, the silence sent before a
run's first sound, or ahead of sound in another format, carries an empty HE-AAC part
so FFmpeg decodes the run at twice the header rate for both HE-AAC and AAC-LC; once
the run has had that sound, silence is plain AAC-LC again.

#### Where a player starts

`hls/arrivals.go` measures how unevenly segments arrive: the most the media
received has fallen behind the clock in the last five minutes, up to 20
seconds. In the first 20 seconds of a run the burst it opened with counts as
well, and what was measured before stands. An outage that a transcode rides
through starts the measurement again. When that gap plus two target durations
is more than a player's usual three targets, the playlist gives the sum in
whole seconds as `#EXT-X-START:TIME-OFFSET`, never more than it holds; a
playlist with parts (`quick_start`) that holds less can then name a fraction,
such as `6.6`. `Playlist.StartOffset` carries the number, and the session's
`live_offset_seconds` is that number rounded up to whole seconds from the same
rendered playlist. Players must not add a distance of their own.

**`#EXT-X-SERVER-CONTROL:HOLD-BACK` must never change its value at one playlist
address.** AVPlayer ends the item when it does, however much it has loaded
ahead: `failedToPlayToEndTime` with `AVFoundationErrorDomain` -11848 under
`CoreMediaErrorDomain` -15519, or -11867 under -12880 when it had run dry. The
measured number does change, most of all while a channel's first segments come.
So the packager writes no measured number there: only the playlist of an HEVC
copy for `quick_start` has the tag, with a fixed one. Delivery takes the number that holds when
the master is loaded, puts it in the media playlist's address
(`index.m3u8?behind=14`), and writes that at that address for as long as the
playlist has a start position. The address outlives a redial, a clock jump and
a new run in the same epoch, and so does its value. A new epoch is a new
address. The tag may come and go, and `EXT-X-START` may change: neither ends an
item. The web player follows `EXT-X-START` for that reason. The sound of the HEVC
output has a playlist of its own (`sound.m3u8?behind=14`), which gets the same
value (`livetv.HoldBackAt`, `livetv.WithHoldBack`).

A plain stream cannot be measured before it plays. The hub keeps the longest gap
it saw in a channel and gives it to the channel's next rendition
(`PackageRequest.Gap`). One long gap seen once is remembered for an hour: it may
have been a bad moment, or a hole in the sound that the packager waited out. Seen
again, in that viewing or in one within the hour, it is remembered for 48 hours,
and twice as long each time the channel is found uneven again, 30 days at most.
Finds less than an hour apart count once. A viewing measured for five minutes replaces what was known, and a
shorter one that finds less takes only part of it away (`hub/known.go`). The gaps
are in `tv_channel_gaps`, so they outlive a restart and a change of owner. A start
does without them rather than wait more than a second for the database. That one gives its start position from the first segment
on. When the source opened with less than the gap, it is ready later: once a
player that begins at the first segment would last the gap, and at most eight
seconds after it was started. A start that has used half its time already does
not wait. A channel with no long gap known is ready with its first two segments,
as ever. A segmented source needs none of this, since its reader passes it on at
the segments' own pace and holds the rest back. A session that may rewind gets
at least twice the hold-back, so that its player does not fall out of the
playlist at a burst. A session with no window keeps about the newest 24 seconds
whatever the source does, because that is what a restricted profile may see.
They count by the clock too, so nothing from before an outage is listed after
it. Its start position is fitted into those 24 seconds. A playlist with parts names
a longer target duration and has to keep three of them, so there it is about 26
seconds with two-second segments, and up to 34 with six-second ones.

Two things change the start position for one session (`livetv.StartDelay`,
`Playlist.Delayed`). An administrator can fix a channel's distance from live
(`tv_channel_delays`, 6 to 30 seconds), which replaces the measured one. A viewer
can add 5 or 10 seconds with the `tv.live_buffer_seconds` setting, which comes on
top of either. Both are read when the session starts and kept for its life. The
channel is packaged once for everybody, so they are applied to the playlist a
session is given, in the core: `EXT-X-START`, the hold-back and
`live_offset_seconds` all follow. The start stays far enough inside the session's
window to last the channel's gap, so a profile without rewind may get less.

A start with either waits until the channel holds that much, five seconds at
most (`livetv.MaxFill`), what the packager waited for a channel known to be uneven
included: people leave a channel that takes longer. Then it begins with what
there is. A channel that is running, or whose source opened with a
burst, holds it at once. While it waits the session is `starting`.

Players do their part when they run dry all the same. After one stall they go on
as soon as they can: a hold would only make a single hiccup longer. When they
stall again within five minutes they hold the picture until five seconds are
loaded, or five seconds have passed, and stay that much further behind live. The
web and Android do this. Apple's and Roku's own players already do as much:
AVPlayer waits until about four seconds are loaded, and a Roku goes back to 18
seconds behind live. Players report their stalls with the heartbeat. Those are shown to
administrators and never change a channel's start: a stall can be the viewer's own
network.

What the copy of an HEVC channel finds holds for both outputs, also while the
copy runs. What a conversion finds holds for conversions only: a slow one leaves gaps the
source does not have, and players of the copy would wait eight seconds for
nothing. What one found that ended with `ErrConversionTooSlow` is not kept at all.

#### Starting on parts

A source streaming at playback speed needs four seconds or more for two
segments. A player that declares `quick_start` skips that wait: it begins on the
first third of a second of the first segment and receives the rest in parts as
FFmpeg writes them (`livetv.QuickRendition`, `hls/quick.go`). The remaining wait
is the time to the source's next keyframe, which the server cannot shorten
unless the channel is already open.

Every player shares the same epoch; the playlists differ for `quick_start`. Its
media playlist is a low-latency playlist (RFC 8216bis) with `EXT-X-PART` for the
segment being written and the newest segments before it, `EXT-X-PRELOAD-HINT`,
and `CAN-BLOCK-RELOAD=YES`. Delivery holds a media playlist request with
`_HLS_msn` (and optionally `_HLS_part`) until the requested segment and part are
available, for at most three fifths of the target duration (hls.js gives up
after four fifths), or up to six seconds for passed-on HEVC, which uses whole
segments; a request for the part after a finished segment's last one is held for
the first part of the next segment (RFC 8216bis, 6.2.5.2). Delivery also holds
requests for the hinted part, and for the master playlist once a `quick_start`
session has been `ready` and the channel is being set up anew (hls.js waits
longer after each `503`), for up to six seconds (`livetv.QuickWait`). Before a
session is `ready`, a master request gets `503` at once. A session can have four
playlist requests held at once; another is answered immediately. When a held
request stops waiting, delivery checks the session again before answering
(`FetchGuard.Recheck`), so a session that ended meanwhile gets `410` even when
others still watch the channel, one whose rewind window shrank gets the smaller
window, and one that was moved to the other output loads the master again.

The quick playlist follows five rules required by hls.js 1.7:

- **The first segment is listed as several short segments**, one for each of its
  parts. Players show nothing until they have a whole segment, and hls.js loads
  parts only when the playlist holds more media behind live than the unfinished
  segment alone.
- **Segments are numbered from 1.** hls.js fails to notice when it has loaded a
  part of segment 0 and stalls waiting for it. A quick playlist therefore keeps
  its own segment numbers, also skipping too-short segments, while reusing the
  shared file names.
- **No part is shorter than 0.2 seconds**, including the last part of a segment,
  and parts stay within 0.5 seconds except where pictures are far apart,
  missing, or come at a low frame rate; `PART-TARGET` always names the longest
  part listed. If a part is shorter than the lag between audio and video, hls.js
  checks its position two parts back, finds both loaded, and loads nothing more.
  The cutter therefore delays closing a part while the next keyframe could
  arrive too soon. It still cuts segments where FFmpeg would cut them,
  regardless of who watches: cutting differently for part players could make a
  segment too long to copy and end the copy for everyone. A keyframe right after
  the previous one therefore makes a segment under 0.2 seconds. Whole-segment
  players get it as a segment of its own; a quick playlist omits it, because
  listing a segment that short ahead of parts stalls hls.js for about three
  seconds. Instead, its bytes are also put at the start of the next segment's
  file, which the quick playlist lists as longer by it: its parts begin with
  those bytes, and once whole it is named `part_000003.ts` where everyone else
  has `seg_000003.ts`, while `OpenSegment` serves everyone else that segment
  without the leading bytes. On purpose, this departs from RFC 8216bis section
  4.4.4.9, which asks for every part except the last of a segment to last at
  least 85% of `PART-TARGET`: ours usually last 0.25 to 0.35 seconds against a
  0.5-second `PART-TARGET`, because a segment's end is known only at its
  keyframe, the last part cannot be under 0.2 seconds for hls.js, and satisfying
  both rules would require parts longer than a second. A player that refuses
  such a playlist must not declare `quick_start`; hls.js does not mind.
- **A player is never told to start without a keyframe.** Only the first part of
  the first segment is guaranteed to begin with a keyframe. If a player's start
  position would fall on a later part of that segment, the playlist moves
  `EXT-X-START` back to the first part, and the quick master playlist omits
  `EXT-X-INDEPENDENT-SEGMENTS` for the whole epoch.
- **Parts are listed further back than the target duration** (and for at least
  the two newest finished segments). A player that runs low on whole segments
  returns to parts, and hls.js does so only when its loaded media extends past
  the first listed part by more than the unfinished segment's duration, which
  can grow up to the target duration.

Parts that were listed keep their numbers and their bytes. When an FFmpeg run
ends, a segment whose parts players were given is closed at its last part, and
the next run continues numbering from there. Only the quick playlist lists that
closed segment, as `part_000003.ts` (the same kind of name a segment with a lead
has); `OpenSegment` returns not found for its `seg_000003.ts` name, and the
whole-segment playlist omits and does not count it, so whole-segment players
cannot fetch it and get the same playlist and rewind window they would without
part players. When a restart opens the ring at its newest keyframe, as after
FFmpeg exits, the next run can begin with pictures the closed segment already
has, so part players can see up to one keyframe gap of video again. If the
closed segment is longer than the quick playlist's own target duration (seven
seconds for a copy), it cannot be listed as a segment: its parts stay listed
until the next run produces a segment and starts a new epoch. Parts that nobody
was given are dropped with the run. Closed segments stay until a whole segment
follows and later leaves the window; so they cannot build up without bound, the
rendition ends with `ErrPackagerFailed` once more than 20 closed segments follow
the last whole segment, whatever ended their runs.

If an unfinished segment grows past 20 seconds of media without another
keyframe, the packager restarts the run even when input pauses would otherwise
reset the stall timer.

A run that follows another, after a loss or a clock jump, normally continues the
epoch once its first whole segment finishes. If a player asked for a quick
playlist within the last 15 seconds, the new run continues on its first part
instead, provided the format matches and recent keyframe spacing fits any target
duration already sent to whole-segment players: part players have only a second
or two buffered, and waiting for a whole segment would wait until the next
keyframe. If the run's first whole segment turns out longer than the epoch's
target duration after all (within the six-second cap), the run leaves the epoch
and starts the next one with that segment, as it would without part players.
Players that left change nothing for the others. `Rendition.Ready` (for
whole-segment players) still waits for whole segments, one of them from the
current run: segments closed at their last part when earlier runs ended do not
count. Until the epoch has had a segment that ended at a keyframe, a
whole-segment playlist returns not found, because the target duration it names
may not change.

A viewer let in on the first parts can leave before the channel is ready for
whole-segment players. With no other viewer attached, the channel counts as
unwatched: it enters its grace period, gives its place to a start that needs it,
and is not redialed if its source drops.

A copy is cut where FFmpeg's HLS muxer would cut it: at the first keyframe at or
after each multiple of two seconds. The multiples count from the run's first
media packet, as that muxer counts them: usually its first sound, which begins
before the first picture (often by up to one audio frame), so a keyframe early
by up to that difference still ends its segment. With evenly spaced keyframes,
the first segment is the longest and sets the target duration. Because the
target duration cannot change and is not known until the first segment finishes,
a quick playlist for a copy declares seven seconds: the six-second cap plus room
for a too-short segment put in front. Until the channel is ready for
whole-segment players, unevenly spaced keyframes raise the epoch's own target,
up to six seconds, to leave room for the widest gap measured so far. A later,
longer segment raises the target too, up to six seconds, while no whole-segment
player has received a playlist; once one has, or past six seconds, that segment
starts a new epoch. If a run ends before its first segment reaches a keyframe,
what is left of it does not set the target; the next run's first whole segment
does.

A player that also declares `direct` and is given the stream as it came has no
playlist, and so no parts: `direct` comes first. A part player that was let in
counts as having seen what the source opened with: if the channel is set up anew
before it is ready, the next packager begins at the newest keyframe.

A session with a delay from live or extra buffer does not get parts, even if the
player declared `quick_start`: it has to wait for that buffer anyway. On a
channel known to arrive unevenly, no player starts until the channel holds
enough media to cover its gap. Whole segments arrive as far apart as their
duration, so measuring segment arrival alone would make a channel with
six-second keyframe spacing look uneven. The packager therefore measures arrival
timing from parts and records a segment gap only when parts also had a gap.

The HEVC output has whole segments only. A player that declared `quick_start`
starts on the first segment and still has its playlist requests held. It can
read a playlist before the keyframe spacing is known, so its playlist names the
six-second cap as the target duration and says the distance from live in
`HOLD-BACK`. The master playlist puts that number in its address: three of the
channel's own target durations when the player loads it, or the start position
when that is more (`Playlist.HoldBack`). An address without a number says six
seconds. That leaves the target duration of everyone else open until one of
them reads a playlist. While an HEVC copy is starting, a player that set `max_bitrate` waits until this copy's
bitrate is measured (when it is ready for whole-segment players), because an
earlier copy's bitrate can be lower than the new one's and a viewer is not moved
once let in. A copy that replaces a running one after a stream change is not
measured again until the channel's next start, so a player joining then goes by
the last measurement if there is one. Other players wait for about four seconds
of media, as before; when HEVC keyframes are unevenly spaced, they are told a
target duration with room for the widest gap measured so far, so the first long
segment does not begin a new epoch. A channel packaged on another node also has
whole segments only and starts the same as for any other player. In both cases
the session reports `quick_start: false`, and updates that field if the viewer
moves to another output. A node reports an epoch only once that epoch has a
whole segment, because an epoch with parts alone can begin again if the source
drops and the server ends a rendition whose epoch goes back.

The web player follows each playlist it loads rather than staying on the
session's first answer. When a stream is set up anew (`410 tv_epoch_retired`),
it sets hls.js for parts until the new playlist is read: if that playlist
carries `EXT-X-PART-INF` it takes parts, and otherwise it switches to whole
segments and drops played media as usual. A viewer moved between the H.264 and
HEVC outputs, or between a node and this server, therefore gets what fits
without a new player.

A player starts with little buffered. The web player holds the first picture for
up to half a second, plays at 0.95 speed until it reaches the playlist's target
distance behind live, and loads parts until it has buffered two seconds more
than the longest segment (counting the one still being written) and at least
five seconds (`lib/tv/liveStart.ts`). Until then it sends about eight requests a
second, one after the other. It therefore declares `quick_start` only when the
server's API answered one of its recent requests within 100 ms (or no timing is
available), and never where the browser has `ManagedMediaSource` (Safari, and
every browser on an iPhone): hls.js prefers that, and the browser may evict from
it at any time, which stalls hls.js while it loads parts. It switches to whole segments if it stays on parts for five minutes
straight, or if it is at least a second behind the playlist and within three
seconds makes up less than a second, measured against the playlist's end or
against playing speed, whichever is easier: a source that sends several seconds
at once when opened grows the playlist faster than any player loads it and does
not count as falling behind. That fallback lasts until the stream is set up anew
(`410 tv_epoch_retired` and the master playlist reloaded), when the player
starts on parts again.

The web player works around four hls.js 1.7 behaviors:

- hls.js marks a segment as unloaded each time it appends a part. If played
  media is evicted in that window, hls.js forgets the segment's other parts and
  stalls until two more segments arrive, so the web player evicts nothing while
  loading parts.
- hls.js does not mark a segment's parts as loaded when it fetches the segment
  whole, and can stall waiting for one of them. `countPartsOf`
  (`components/tv/liveHls.ts`) marks them itself.
- After `lowLatencyMode` is turned back on, hls.js returns to parts only after
  loading another whole segment, and asks for the next playlist only when one is
  due, up to a segment's length later. `goByParts` sets its loader to parts
  directly and asks for the next playlist itself.
- When a held playlist request returns nothing new because the source stands
  still, hls.js waits half the target duration (3.5 seconds for a copy) before
  asking again. While loading parts, `asksAgain` asks for the next part at once
  so the request waits at the server instead, pacing those re-asks to at most
  one a second so an unheld reply (a session can hold four requests) falls back
  to hls.js's own timing.

#### Dates

The media playlist carries no `#EXT-X-PROGRAM-DATE-TIME`. ExoPlayer places a
whole playlist by the date of its first segment. Dates that jump over an
outage moved everything it held once the segments from before the outage left
the window, and from a jump of about 50 seconds on it stopped loading for
good. No Silo client reads the dates.

The packager still dates segments, for `window_start` and to
hold a session without a window to the clock. The first media of a run is
dated so that no segment ends after it arrived, because a source opens with a
burst of what it already had and may send it again after every drop. The
dates move back as such a burst comes. Two runs can overlap by them.

| Rendition outcome | Hub action |
| --- | --- |
| `ErrStreamChanged` | Plan again using the current facts, adjust transcode admission and restart on the same ingest. Viewers keep session IDs and grants. The state returns to `starting` during the change. |
| `ErrUnsupportedSource` | End viewers with `unsupported_source` and mark the observed stream when its locator is still current. |
| `ErrConversionTooSlow` | Plan again as for `ErrStreamChanged` while `Planner.TooSlow` has a smaller picture and it did not make room for an earlier one (`ErrConversionMadeRoom`). Otherwise end the output with `ingest_ended` and rest it as `too_slow`. A start that waits on it is refused with `tv_stream_limit_reached`, `conversion_too_slow`. No playability mark. |
| `ErrPackagerFailed` | End the ingest and report `ingest_ended` or `repeating_clip`. The hub does not reset the packager's retry budget. |
| `ErrScratchFull` | Refuse startup or end the rendition without a channel playability mark. |
| Clean shutdown | End pending and attached sessions with `server_stopping`. |

At most three replans per minute and 20 unexplained packager restarts per
hour are allowed, whether or not a restart began an epoch. The hourly count excludes restarts explained by
redialing. A packager failure rests the channel for 30 seconds, doubling
up to ten minutes. So does input that stops being a transport stream or loses
its video, a start whose source sent nothing that can be played, and a
conversion that is too slow. The count expires after 30 minutes without failure.
A successful source refresh after the failure or a newer source revision
lifts the rest. `StreamAdmin.Resting` reports the reason and deadline.

`hls/loop.go` tracks backward clock jumps across the 33 bit wrap. At
least two similar jumps of one second to two minutes, within 1.5 seconds
of each other, can indicate a repeating clip. `Rendition.RepeatingClip`
classifies a failed or timed out stream. It cannot terminate healthy
playback by itself. A failed start or subsequent rest can report
`repeating_clip` with a retry deadline. Clients do not automatically
start a new session after `repeating_clip` or `stopped_by_admin`.

### Scratch and retention

The executor writes segments to `.livetv` inside its transcode directory.
The default container path is `/tmp/silo-transcode/.livetv`. The ordinary
session cleanup skips this tree. `SILO_LIVETV_SCRATCH_DIR` can select a
different dedicated directory at startup. The directory must be local,
owned by the server user, protected from other writers and free of
symlinks at the root. A nonempty root must have the scratch marker.
Segments live under `<root>/i-<instance>/<ingest>/<rendition>/<epoch>/`.
The instance acquires its exclusive lock before exposing the directory.
`WipeOrphans` takes a lock before removing another instance and requires
temporary directories to be at least one minute old. Filesystem access
uses `os.Root`. On shutdown each process cleans its own instance.

The sweeper runs every four seconds while scratch is in use. It removes
retired epochs, cuts the oldest windows to the live edge under pressure,
then ends the newest renditions if necessary. Disk space below 256 MiB
also triggers reclamation. Removed segments normally remain for three
target durations, except during low disk space. A cut window can recover
below three quarters of the per process budget. A viewer's authorization
can still impose a narrower window.

## Sessions

### Admission and channel switches

1. Check request IDs, installation and profile access. Reserve the attempt
   under the account lock with `SessionStore.Create`. The key contains
   account, profile, player instance and attempt ID. Client IDs are
   bounded to 128 bytes.
2. `Start` answers within `StartAnswer`, 2.5 seconds. A start that is not
   done goes on without its request, and the answer is the session in state
   `starting`. The player reads it until it is `ready` or `ended`. A start
   refused by then is stored as `refused` with its reason. The API shows it
   as ended with an `end_reason` clients know (`Refusal.EndReason`) and the
   problem the start would have answered in `refusal`, and the profile gets
   `tv.session_ended`. A repeat waits for the original attempt as long. It
   returns the same live or ended session, or replays the original refusal
   and remaining retry deadline. A changed channel or `replace_session_id` returns
   `409 idempotency_conflict`. A stored result precedes any newer
   playability mark. Use the same attempt ID after a lost response and
   a fresh one for a new attempt.
   A player shows one picture and has one start on its way. Under the
   account's lock a new attempt ends every other session of the same player,
   named or not, except the one the player shows: the one it fetched from or
   kept alive, or, when there is none, the ready one the request names. Each
   ends as `replaced`, its start is canceled, and its stream is free at once,
   without a grace period. One on the same channel is let go only after the
   new session is on its ingest, so that trying again keeps the open
   connection. An app that loses track of a session therefore never meets a
   limit because of it. Every client makes one ID for each player that can
   show a picture, so two tabs or two devices never end each other's.
   The session shown ends as `replaced` when the new one is ready and the
   request is still there to be told. A start that was answered `starting`, or
   whose request had gone, ends it only when the player comes for the new
   session: a fetch, a heartbeat or a repeat of the attempt
   (`Service.TakeOver`). Its viewer may have gone back to the old channel,
   which then plays on while the new session expires. A start that a newer one
   overtook in the meantime ends nothing, since the newer one keeps the old
   channel on screen until it is ready itself. The store looks at both records
   and ends the old one in one step (`SessionStore.EndReplaced`). The server
   cannot tell
   when a first request arrives late, after a newer start of the same player:
   the last to arrive wins.
   Stopping a session that is starting cancels it the same way. When others
   wait on the same ingest it goes on for them, and the first of them to be
   answered is charged for its transcode. A player that leaves before its
   own account was admitted leaves no free transcode behind: one of the
   viewers who joined is charged, and when none of their accounts may
   convert, the channel ends (`Hub.PassCharge`).
3. For a new attempt, check `Playability` before joining or dialing.
   An existing unsupported mark goes through the same reservation,
   refusal and history path as a new refusal. A timed mark expires
   after 24 hours. A changed stream address or declared codec clears
   it, and so does an administrator's refresh of the source, for all its
   channels (`Store.ClearMarks`); a scheduled refresh does not. A tuner declaration carries no time and remains authoritative
   until refresh. Late marks and clears must match the observed locator
   version. Unsupported channels remain listed.
4. Serialize stream admission per account. Count the players that have a
   live session against the account's reserved and conditional live streams, and those and library playback
   against `max_streams`. A player that changes channel holds two sessions
   until the new one has taken over, and is one stream all the while, for
   library playback too (`SessionStore.CountAccount`).
   A start within the limits is checked with the `playback_admission` policy,
   as a library start is: as `direct_play` here (before the server knows
   whether the channel needs converting), as `transcode` when it starts a video
   conversion, and never as `audio_transcode`. A rule that denies `direct_play`
   refuses every live start, even of a channel that would be converted. A rule
   that denies `transcode` refuses only starts that need a video conversion. A
   rule that denies `audio_transcode` does not affect live channels, since the
   common output's sound is always made anew to fill holes and is no
   conversion. A denial, or a policy that fails, is `ErrNotAllowed`.
   A session that plays is not checked again unless its channel has to be
   converted.
   Join an existing starting, ready,
   reconnecting or grace ingest without a new source read or claim.
   A new claim checks the current source limit before opening
   a connection and rechecks for competing starters after reading the
   source. An idle ingest normally has 12 seconds of grace but can yield
   immediately to a new claim.
5. Plan after the feed is ready. Every new video transcode claim reads
   the current playback transcode switch. The starter's account pays
   for one transcode against its usual playback limit, for as long as that
   session lives. The charge passes to the session that takes over from it
   when the same player starts the channel again, not to other viewers. Once
   nobody watches, the next to join pays, also within the grace period. An
   account refusal ends a new transcode for all viewers waiting on it. An
   account lock that fails while a transcode is charged is asked for again
   for as long as the start lasts, since others may watch it already.
   A running copy changing to a transcode uses `AdmitReplan` to find an
   eligible attached viewer without extending any session. Viewers who join
   while the others are asked are asked too, here and when a payer has left
   (`Hub.PassCharge`). If none can pay, the plan cannot proceed.

When no executor has a place for a conversion, the hub makes one
(`freeTranscodeLocked`). It waits for a conversion that is stopping, ends one
that nobody watches, or, on a switch, ends the one whose only viewer is
switching. It ends a
conversion only when that frees a place: its worker is healthy, not draining
and at its cap. Then it asks the packager again, within the start's timeout. The
place is used at once, before the node's next health report, and the node still
refuses work past its own cap. With nothing to end, the start is refused with
`conversion_limit`.

A switch to an existing ingest joins it first. Within one playlist source,
when the old session is the last viewer and a new connection is needed,
the hub releases first and waits for the connection to close, even below
the configured limit. A tuner with a free slot can open first. When a
limit requires release and the replaced viewer is alone, the hub can
release first. If the new tune fails there
is no way to restore that released stream. The hub therefore refuses what
it can before it releases anything: a resting channel, a full limit that
releasing would not free, and a channel known to need a transcode that the
server or the account may not start. It knows from the stream the channel
last had (`hub/known.go`), kept for an hour, until the source is edited or
refreshed. Three cases can still lose the old channel to a refusal: the first
tune of a channel after that, a tune made in the seconds another start of
the account needs to begin converting, since that one is charged once it runs,
and a tune that needs a conversion while no executor has a place that can be
freed, which only the packager finds out. The client then starts the old
channel again. Otherwise the old viewer stays attached until the player has the
new session. The replaced session's transcode charge is excluded when checking
the replacement.

When peers are configured and the lease is in use,
`internal/api/tv_live_admission.go` takes a PostgreSQL advisory lock per
account for both live and library admission. A separate bounded pool leaves the
application pool available for local checks. Each process registers its direct
origin in `tv_live_peers` and answers signed control requests for local counts
without acquiring the admission lock. `SessionManager` combines local live and
library charges. The caller queries registered peers concurrently, deduplicates
library reservations by session ID, and holds the lock through local
reservation or refusal.

If the local process or current owner is missing from the registry, or a
required peer cannot answer, a live start fails closed. An unreachable process
can delay it until its registration expires. Library starts, rebuilds and
replans go on, admitted on this server's own count, and the log says so. An
account can then pass its limit across servers. While the lease rests, each
server counts its own library streams alone.

### Expiry and terminal events

Players send heartbeats every 15 seconds. A session lives for 45 seconds
after its last heartbeat or authorized media fetch. `Sessions.Reap` runs
every 15 seconds and releases expired or ended attachments. A reserved
start can finish after its request was canceled or answered. If the player
does not fetch from the session or keep it alive within ten seconds of that
completion, the abandonment timer ends it and releases an idle feed
immediately. A replay, heartbeat or fetch
that renewed the session wins over an old timer.

A closed app sends no stop, so its session holds a stream until it expires.
It holds it no longer than that when another start needs it: a start that
finds its source full lets go of every expired session at once, rather than
at the reaper's next pass, and asks for the stream again
(`JoinRequest.Sweep`).
An expired session's channel has no grace period, and one that someone else
still watches goes on. An account's streams and conversions leave a session
out from the moment it expires.

A paused session keeps its place and its stream until it has been paused
for longer than its rewind window, or for 30 minutes when it has none. It
then ends as `expired`. A heartbeat that says the player is not paused ends
the pause. Fetches do not, since players go on loading playlists while
paused. Heartbeats and the reaper both check.

The hub retains the terminal decision and final playback report through
detach. The session service settles all affected records before publishing
the first profile event. Expiries discovered during a read or sweep are
drained once outside the store lock. The end record remains readable
for the retention period. Stopping a stream as an administrator reaches
starting and active viewers and returns after the claim is given back.
It leaves no failure rest. Pending starts receive `409 tv_stream_stopped`.

### Delivery checks and timeshift

`FetchGuard` checks the grant's session, its credential and current access
on every playlist and segment fetch. A session carries either a login
session or an API key. A revoked or absent credential, or a key whose
account is disabled, ends it with `signed_out`. Credential results are
shared for at most four seconds. Access uses the session's own profile. The
five second check deadline is independent of a canceled media request.

| Result | Effect |
| --- | --- |
| Admitted | Move expiry forward, record the access revision, current program and media activity, and narrow the window if necessary. |
| `ErrNotFound` from access | End with `access_changed` and return `410`. |
| Failed check | Return `503` with `Retry-After`. Preserve both state and expiry. |

`max_timeshift_window_seconds` omitted requests the full permitted
window. Zero requests the live edge. The initial window is the smallest
of the server, profile and client limits. Children and profiles with
maturity limits cannot seek behind the live edge. Heartbeats and fetches
can only shrink the authorization. A larger window requires a new
session. The live edge normally includes the newest 24 seconds.

A segment must be in the session playlist or still available from the
last playlist served in that epoch with the same window. A narrower
window takes effect immediately. Delivery remembers the previous
playlist boundary for at most one minute and checks the segment index
before opening a file. A session may have six segment reads in flight.
The default segment write deadline is 30 seconds.

### Sign-out and profile switch

`liveSessionEnder` wraps `handlers.DirectRevoker` for login revocation
and profile deletion. `WithLiveSessionsEnded` wraps account revocation
for sign out everywhere, disabling, deletion, password reset and provider
withdrawal. Peers forward revocations to the owner. Expiration and a missed
notification are also checked on delivery. A profile deletion ends the
profile's sessions with `profile_changed`.

The client stops its session before switching profiles. The server
receives no profile switch event. A session is readable only by its own
profile. Other profiles get `404`.

### Playback reports and history

`Planner.Decide`, `RenditionReporter` and the hub (`IngestReport`,
`OutputReports` and `SessionReport`) supply `PlaybackReport`, including the
plan, stable reasons, rendition statistics and ingest health. The session read
and heartbeat update playback details. The admin list says which channels are
being transcoded and counts current viewers from its active session list. It
gives each output of an ingest with what the server does with the stream
(`outputs`). The start records bounded `X-Silo-Client`,
`X-Silo-Client-Version`, `X-Silo-Device-Id` and `X-Silo-Device-Platform`
labels. Activity adds display names, channel color and a signed logo. Media
activity and program changes preserve pause timing.

`Parts.History` receives each end, including refusals and expiries.
`HistoryReader` serves `getAdminTVLiveInsights` and `listAdminTVLiveHistory`.
Viewing counts from when the channel was ready, so a start that was left
before then has none. A session that `server_stopping` ended is a failure.
Estimated viewing and the final watched program stop at most one heartbeat
past the last activity on expiry. The recorded end time remains the actual
expiry. `tv_live_history` stores a channel ID without a channel foreign key,
display names, channel number, source kind and program titles. Deleting a
profile or account clears its history.

The recorder queues up to 4,096 rows in memory and writes batches of up to
128 in PostgreSQL. Inserts lock profiles against deletion, read names and
deduplicate by session ID. While the database is away the recorder keeps the
batch and tries again, after 100 ms at first and up to five seconds apart,
until shutdown runs out of time. A batch that fails for another reason is tried
three times. A malformed record is isolated from other records. Queue overflow,
process loss, persistent failures or a shutdown deadline can lose history.
`silo_tv_live_history_backlog` tracks the queue and
`silo_tv_live_history_dropped_total` reports `full`, `write` or `shutdown`.

## Lineups, access and search

### Live TV access by group, account and profile

`internal/tv/access.go` applies the rules in order. A later rule cannot
lift an earlier denial. Failing to read a rule fails the request.

1. The profile must belong to the account in the request scope.
2. A channel must be enabled and present on an enabled source. Live
   channels additionally require the live service and switch.
3. `tv.access_mode` defaults to `everyone`. In `restricted`, an administrator's
   profiles pass this rule. Other profiles must reach the channel through
   the union of allowances for their access group, account and profile.
   An invalid stored mode reads as restricted. An invalid PATCH returns
   `422` at `body.access_mode`.
4. A child needs the channel in a collection allowed to that specific
   profile. A group, account, source or all channels allowance cannot
   replace that grant. The rule also applies to a child profile on an administrator's account.
5. A channel above the profile's rating ceiling is hidden. An unreadable
   rating cannot satisfy a ceiling.
6. A scheduled slot needs an existing file passing catalog policy, including
   library and quality limits. A live slot uses the live rules below.

**A live channel and a profile with a maturity limit.** The guide and tune
use `viewer.admitsLiveSlot`. `viewer.admitsOnAir` applies the same decision
to the current slot at session checks. Time without a listing is decided
by the channel alone.
Both the channel and the program rating must fit a ceiling. If the slot
lacks a rating, use the channel's. If both lack one, a profile with a
ceiling needs permission for unrated titles or its own collection grant.
XMLTV provides no advisory age, so a profile hiding unadvised titles needs
that grant. A grant cannot override a known rating above the ceiling.

A live channel where these rules allow nothing is out of the profile's
lists, counts, search and guide (`viewer.hasSomethingOn`): neither time
without a listing nor any program from now on passes. `lineup.idleBits`
keeps such channels, which read and tune by ID alone. Their tune answers
`no_program` (`Tune.Refused`). `Repository.ratingsFor` reads the mildest
rating ahead of each channel, once a minute at most for the whole server,
from a partial index of the programs with a rating. It decides only what is
listed. A session is judged by the slot on air.

In both modes a direct profile collection allowance also makes the
collection available even if `default_visible` is false. An allowance of
the group or account reaches channels only. Every profile needs at least
one visible channel for `ProfileCapability.allowed`. A profile without
access receives empty lists and `404` for inaccessible IDs. It cannot write
favorites, hidden collections or Home rows. Losing access ends live viewing
on recheck. An already playing scheduled file continues under library
playback policy.

#### Allowances and grants

`tv_access_allowances` holds each subject's targets. A subject is a group,
user or profile. Targets are `all`, a live `source`, a `source_group`
within a live source, or a `collection`. Group names use the stored source
text byte for byte. Scheduled channels can be reached by `all` or through
collections. A source target cannot name the scheduled source.

The existing collection grants routes and collection profile routes read
and replace profile collection allowances. Both directions enforce the
limit of 200 total allowances per subject. `422` identifies `collection_ids`
or `profiles` for an excessive grant write. A profile allowance that
survives a save keeps its issuer and grant time. Deleting a referenced
subject, collection or source removes its allowances. Deleting an access
group first moves accounts to the default group. The text of a vanished
source group remains eligible if that exact group returns.

The access migration takes `SHARE ROW EXCLUSIVE` on
`tv_profile_collection_grants` before copying rows. The triggers
`tv_grants_to_allowances` and `tv_allowances_to_grants` synchronize the
two representations in the same statement. An older server can write
grants above the new limit during an upgrade. The next replacement must
fit the limit. Keep `everyone` until all API processes enforce restricted
access. A server predating access modes still grants other adults access
to every enabled channel.

### Shared projections and cache invalidation

`Projector.EnableLineupCache` shares one immutable base for the current
mode, including enabled, present channels of enabled sources, collections
and membership. Each profile view holds positions, visibility, favorites,
collections and revision. Adults with grants or restricted reach may
reuse a base only at the generation of the profile read. Children read
just granted collections and members in one snapshot. The projector
retains the allowance digest after discarding temporary reach maps.
Callers copy cached slices before mutating them, including when signing
one page's logos.

The writer database tracks the generation of the shared base in
`tv_lineup_generation`. Statement triggers on channels, source availability,
collections and manual memberships change one stamp in the writer's own
transaction. A writer skips stamps locked by other writers. Readers compare
the complete set of committed stamps because concurrent edits can commit in
either order. A delayed or lost cue cannot authorize a tune or socket event
from an obsolete projection. A rebuild waits outside the transaction. If
another edit overtakes it the reader uses one fresh snapshot directly.

HTTP and sockets use the same projector. A tune and a socket refresh
check the account and profile, grants, allowances and generation in the
writer database before reusing a projection. The tune reads slots and
file access in that same snapshot. Socket marks share the immutable index
and use visibility bits for each profile. A profile write also reads the
database directly.

- `Events.OnPublish` and `WatchLineupCues` pass `tv.CueDrop` to
  `Projector.Drop`. `CueDropOf` selects `DropAnswers` for a schedule change,
  `DropViews` for profile state or access and `DropAll` for a lineup change.
  A missed cue drops everything. `InvalidateLineups` drops all.
- A view expires after `LineupCacheTTL` (30 seconds). So does the base, but it
  is kept with its indexes for as long again while the database still has the
  generation it was read at. Recent live access answers last up to four seconds
  and expire at relevant program boundaries. A TV cue other than a session end
  invalidates these answers. A lost cue cannot make a stale tune or socket
  projection authoritative.
- Simultaneous readers share builds without holding database connections
  while waiting. `tv.lineup_cache_mib` defaults to 256, ranging from
  16 to 4,096. `WatchLineupCacheBudget` checks every 30 seconds and
  `TrimLineupCache` applies reductions. The programs that search finds as
  coming up count against the same budget. They get at most half of what the
  base leaves. When those of 24 hours do not fit, search looks 12 hours ahead,
  then 6, and so on, and the log says how far. With no room for 30 minutes it
  finds none that are coming up. Evict retained search rankings, then those
  programs if the base has grown until there is no room beside it, then least
  recently used views. If channels alone exceed the budget the base and its
  views are uncached. The server warns of that, and of indexes that push a
  retained base over budget, at most once per ten minutes.

### Viewer lists and guide reads

A channel's `mode` identifies library or live playback. Live and scheduled
channels share favorites, collections, hidden collection state, the guide
and On Now. The limit of 500 scheduled channels does not cap a live source.
`listTVChannels` pages up to 500 channels. Follow `page.next_cursor` to
exhaustion. A changed lineup invalidates the cursor with `400 invalid_cursor`.

`listTVGroups` pages up to 1,000 groups. `ViewerGroup` normalizes to
NFC, trims and collapses spaces, removes invalid and control text and
preserves meaningful joiners and subdivision flag tags. It limits names
to 200 characters. An empty name and scheduled channels contribute no
group. Equal names across sources form one viewer group. The group
index is built once for the cached lineup and counts listed channels.
A viewer group narrows browsing. Only the original source and raw group
text identify an access target or a group a collection keeps in sync.
`lineup.shownGroups` leaves out a group one shown collection keeps in
sync and holds whole. The lineup revision covers each collection's groups,
because ending a sync changes that answer and no membership.

The channel list, guide and On Now accept `q`, `group`, `around`,
`from_number` and `offset`. `tv.CheckList` validates the combination of
filters and `tv.ListPosition`. `channel_id` with a group gives `422`.
A page reports `position.offset`, `total` and `previous_cursor`.
An offset past the end gives an empty page at that offset with a cursor
back to the last page. A channel outside the chosen list is
`tv.ErrNotInList`, a not found error.

Channel names, call signs and numbers rank ahead of matches on the
current program title. All search words must match. Search folds case
and accents, preferring matches as typed within a rank. Combining marks
alone do not form a word. The shared base builds its search index on
first use. It keeps up to eight ranked searches and at most 2^20 places
within its budget. Program matches require a visible slot. Time without a
listing is excluded. Programs that start within 24 hours, or fewer when the
cache budget has no room for them all, rank last, the soonest first
(`internal/tv/upcoming_search.go`). `TVChannel.matched` gives
`by` (`channel`, `program` or `upcoming`) and, for a program, its title, ID
and times.

The base shares a snapshot of airings. A search waits up to 100 ms
for the initial read. `search_partial: true` indicates that the initial
index was unavailable. Refresh partial searches after a short delay.
A search can refresh changed stations in the background every 30 seconds.
Full reads occur every ten minutes or after a guide cue subject to a
two minute minimum. An empty visible lineup needs no title lookup.

`search_revision` describes ordered program matches after all profile
and list filters. A change in membership or order makes the cursor
invalid even if the count is unchanged. Combine pages only with matching
lineup and search revisions. On Now evaluates both airing boundaries at
the first page's program instant and checks current file access. The
current program may be followed by up to ten upcoming slots.

The guide scans compact slots in page order. Scheduled file checks use
catalog SQL and live restrictions apply before forming blocks. Each
block retains its full span and count. Only retained programs load full
details. A page made entirely of blocks or unavailable time skips the
detail statement. Forward, backward and centered reads reserve the
requested row. The renderer enforces 1,500 cells and 2 MiB. One extra
cell on an oversized first row identifies where to shorten the window.
A scheduled page without merging stops at 1,501 admitted slots. A tune
requires only the selected admitted slot.

### Collections and groups

A server supports 200 collections. A collection holds up to 10,000
channels of its own (`tv_collection_channels`) and keeps up to 100 source
groups in sync (`tv_collection_groups`), less the channels in
`tv_collection_left_out`. The `tv_collection_members` view resolves the
three, one row a channel: its own at their position, a group's enabled and
present ones at `syncedPosition`. Reads use this view, including grants and
restore checks. A group's source and name have no foreign key, so
`following`, `group_missing` and `source_missing` distinguish their current
state. Manual order is the collection's own channels, then the synced ones by
number.

`ReplaceCollectionContents` writes all three under the collection's
validator. Creating with `follows` starts with one group; `from_group`
copies its current members once. `unfollowAdminTVCollection` replaces every
group with the current members. Copy and unlink lock the source shared,
then group channels in ID order, then the collection. Group comparison uses
the `"C"` collation. An oversized copy or unlink fails. A channel's own
collection edits skip collections that hold it through a group. Dry runs and
writes count all additions in request order, reporting the first draft over
capacity. The actual write also checks capacity under lock.

The admin channel list's `mostly` filter (`AdminChannels.mostly`) sums the
next 24 hours of the guide by channel and kind in one statement and keeps the
answer with the index for five minutes.

Admin reads list only a collection's own channels in `channel_ids`. Viewer
reads answer it empty for a collection with groups. Both count every
channel in `channel_count`. The viewer omits a collection with no reachable
channels. `TVCollectionList.uncollected_count` and On Now's `uncollected`
filter count channels outside every shown collection. This filter combines
with `favorites_only`, `mode`, `group` and `q`. Combining with `collection_id`
returns `422`. Admin `summary=true` supplies counts without membership or
profile arrays and has its own cursor scope.

### On Now rows on Home

`tv_home_rows` and `tv_home_row_choices` hold TV rows separately from Home
sections. A row selects favorites, a collection or a group. It has a
title up to 200 characters, 1 to 50 items, an optional `after_section`
anchor, order and enabled state. Admin rows have no user or profile ID.
Profiles can add their own rows or hide and reposition admin rows. A
hidden section moves its row after the nearest prior visible section.
A missing anchor places the row at the top. Random IDs do not disclose
hidden rows. Dropping an admin row drops its choices.

`listTVHomeRows`, `replaceTVHomeRows` and `resetTVHomeRows` use
`/tv/home-rows`. The editor can read hidden rows and its own unavailable
rows with `editing`. `listAdminTVHomeRows` and `replaceAdminTVHomeRows`
use `/admin/tv/home-rows`. Writers replace whole lists under an advisory
lock. The profile validator covers its own rows, choices and visible
admin rows. Missing or stale validators return `428` or `412`.
Duplicate IDs or inaccessible new sources return `422`. Existing rows
can be kept. TV disabled gives `409` and profiles without permission
cannot write (`403`). `getTVCapabilities.home_rows` reflects rows
available to the profile.

## API

All routes below use `/api/v2`. The OpenAPI document specifies complete
schemas. The following rules apply to the live operations.

### Viewer

`tuneTVChannel` is a read. For a live channel it returns
`status: "session_required"` and the visible program on air, if any.
The player starts a session and follows its `master_url`.

| Operation | Method and path |
| --- | --- |
| `startTVLiveSession` | POST `/tv/channels/{channel_id}/session` |
| `getTVLiveSession` | GET `/tv/sessions/{session_id}` |
| `heartbeatTVLiveSession` | POST `/tv/sessions/{session_id}/heartbeat` |
| `stopTVLiveSession` | DELETE `/tv/sessions/{session_id}` |

```text
GET /api/v2/tv/live/s/{token}/master.m3u8
GET /api/v2/tv/live/s/{token}/e/{epoch}/index.m3u8
GET /api/v2/tv/live/s/{token}/e/{epoch}/seg_000001.ts
GET /api/v2/tv/live/s/{token}/e/{epoch}/init_000001.mp4
GET /api/v2/tv/live/s/{token}/e/{epoch}/seg_000001.m4s
GET /api/v2/tv/live/s/{token}/e/{epoch}/sound.m3u8
GET /api/v2/tv/live/s/{token}/e/{epoch}/sound_init_000001.mp4
GET /api/v2/tv/live/s/{token}/e/{epoch}/sound_seg_000001.m4s
```

The delivery routes support GET and HEAD. `getTVLiveMasterPlaylist`,
`getTVLiveMediaPlaylist` and `getTVLiveSegment` authorize through the
grant, without additional player headers. HEAD runs the same checks.
Relative paths keep the grant on subsequent requests. The router skips
media compression and activity rows for delivery. Every response carries
`Cache-Control: private, no-store, no-transform`. Preserving byte counts
matters for segment ranges and playlist readers.

The handler marks a refusal with `Silo-Tv-Delivery-Refusal`. The route
removes this internal header and emits the corresponding problem, so
the request log and counters include the problem code. HEAD omits the
body.

| The handler names | Status | Problem | What a player does |
| --- | --- | --- | --- |
| `epoch_retired` | 410 | `tv_epoch_retired` | Loads the master playlist again and goes on from the live point. The session is fine |
| `session_ended` | 410 | `tv_session_ended` | Stops, and reads the session for why |
| `starting` | 503 | `dependency_unavailable`, with `Retry-After` | Asks again |
| `check_unavailable` | 503 | `dependency_unavailable`, with `Retry-After` | Retries within the same session. |
| `too_many_fetches` | 503 | `dependency_unavailable`, with `Retry-After` | Asks again shortly. A session may have six segment fetches in flight, and make 100 requests a second on average, 1,200 at once |
| `not_found` | 404 | `not_found` | Stops |

Session operations use the following problems.

| Status | Type | When |
| --- | --- | --- |
| 409 | `tv_stream_limit_reached` | No stream is free. `errors[0].code` is `source`, `server` or `account`; `conversion_off` when the channel's video must be converted and the server or the account may not; `conversion_limit` when the account converts as many as it may or no worker is free; `conversion_too_slow`, with `Retry-After`, while a conversion the server could not do in time rests. `errors[0].location` is `path.channel_id`. |
| 403 | `permission_denied` | The server's playback policy denies the start, or could not decide. No `Retry-After`: a client does not retry by itself. |
| 409 | `installation_changed` | As playback answers it. |
| 409 | `idempotency_conflict` | The `attempt_id` was already used for another channel or another `replace_session_id`. |
| 410 | `tv_session_ended` | A heartbeat for a session that ended. `getTVLiveSession` says why. |
| 422 | `tv_unsupported_source` | The channel's stream is of a kind the server cannot play, or this server is too small to convert it for this player. |
| 422 | `tv_source_refused` | The address rule forbids the channel's stream address (`ErrBlockedAddress`, recorded as `RefusedBlocked`). Final until an administrator changes the source: no `Retry-After`, and a client does not retry. The text names no address or host. |
| 501 | `capability_unsupported` | The live core is not in this build. |
| 503 | `dependency_unavailable` | The source, or the server that holds the channel, could not be reached. `Retry-After` is set. |
| 409 | `tv_stream_stopped` | An administrator stopped the ingest while it started. The client stops retrying. |

A paused source gives a retry interval between one and 300 seconds.
A resting channel can give up to 600 seconds. A repeating clip also
sets `errors[0].code` to `repeating_clip`.

### Admin

| Operation | Method and path |
| --- | --- |
| `listAdminTVSources`, `createAdminTVSource` | GET, POST `/admin/tv/sources` |
| `getAdminTVSource`, `updateAdminTVSource`, `deleteAdminTVSource` | GET, PATCH, DELETE `/admin/tv/sources/{source_id}` |
| `testAdminTVSourceDraft` | POST `/admin/tv/sources/test` |
| `lookupAdminTVSourceAddress`, `lookupAdminTVGuideSourceAddress` | POST `/admin/tv/sources/lookup`, `/admin/tv/guide-sources/lookup` |
| `testAdminTVSource` | POST `/admin/tv/sources/{source_id}/test` |
| `refreshAdminTVSource` | POST `/admin/tv/sources/{source_id}/refresh` (202) |
| `discoverAdminTVTuners` | POST `/admin/tv/sources/tuner/discover` |
| `listAdminTVSourceChannels` | GET `/admin/tv/sources/{source_id}/channels` (paged) |
| `listAdminTVSourceGroups` | GET `/admin/tv/sources/{source_id}/groups` (paged) |
| `switchAdminTVSourceChannels` | POST `/admin/tv/sources/{source_id}/channels/switch` |
| `listAdminTVGuideSources`, `createAdminTVGuideSource` | GET, POST `/admin/tv/guide-sources` |
| `getAdminTVGuideSource`, `updateAdminTVGuideSource`, `deleteAdminTVGuideSource` | GET, PATCH, DELETE `/admin/tv/guide-sources/{guide_source_id}` |
| `refreshAdminTVGuideSource` | POST `/admin/tv/guide-sources/{guide_source_id}/refresh` (202) |
| `listAdminTVGuideChannels` | GET `/admin/tv/guide-sources/{guide_source_id}/channels` |
| `listAdminTVGuideSuggestions` | GET `/admin/tv/channels/{channel_id}/guide-suggestions` |
| `putAdminTVChannelGuide` | PUT `/admin/tv/channels/{channel_id}/guide` |
| `getAdminTVJob` | GET `/admin/tv/jobs/{job_id}` |
| `listAdminTVStreams` | GET `/admin/tv/streams` |
| `stopAdminTVStream` | POST `/admin/tv/streams/{ingest_id}/stop` (204) |
| `lookupAdminTVSourceGroups` | POST `/admin/tv/sources/{source_id}/groups/lookup` |
| `getAdminTVSourceRemovalDue` | GET `/admin/tv/sources/{source_id}/removal-due` |
| `getAdminTVLiveInsights` | GET `/admin/tv/live/insights` |
| `listAdminTVLiveHistory` | GET `/admin/tv/live/history` |

New sources and guides default to disabled. Discovery returns a
device ID for creating a tuner. More than `MaxSources` (20), more than
`MaxGuideSources` (10) or a second source for one tuner give
`409 conflict` through `ErrLimitReached` or `ErrDeviceInUse`. The
`admin:tv:refresh` scope admits the two ordinary refreshes and job reads.
Demo servers refuse mutations and requests that would open an upstream
connection, including discovery, test and refresh. The exact group lookup
is a read and is safe to retry.

- Source channel pages default to 500 and stop at 1,000, in order of
  addition. Cursors bind `channel_id`, `group` or `ungrouped`, `enabled`,
  `present`, `matched`, `playable` and `q`. Search covers name, source
  name, number, group and guide ID. The exact ID filter can recover a
  mapping after a conflict even outside the current page.
- `channel_count`, `present_count`, `enabled_count` and
  `present_enabled_count` distinguish all, listed, switched on and
  both listed and switched on. `mapped_count` and `unmapped_count`
  expose matching coverage. Unmapped counts
  exclude explicit guide disablement. `unsupported_reason`,
  `unsupported_since`, `video_codec` and `audio_codec` describe a mark.
  Channel lists and mapping writes use the same `channelrow` projection
  and expiry rule. The mapping transaction still locks the channel.
- Source groups are paged with counts and a case insensitive `q` of up
  to 200 bytes. The lookup accepts 1 to 500 exact names, including the
  empty group, returning existing groups once each in name order.
  `switchAdminTVSourceChannels` accepts exactly one of `all`, up to
  500 groups, or up to 10,000 channel IDs. The switch is one audited
  write under the source lock.
- `listAdminTVGuideChannels` accepts `q`, `limit` (100 by default, up
  to 200) and `cursor`. `putAdminTVChannelGuide` uses the channel's
  validator. The choices are `override`, `off` and `auto`. Preserve
  `placeholder_seconds` when changing only the match. On a conflict,
  recheck both choices against the latest mapping and validator.
- Source and guide mutations use their own validators and write audit
  rows through `RecordSource` or `RecordGuideSource` in the transaction.
  The closed field lists in `internal/livetv/audit.go` include the
  source policy, switches and `address_revision`. The address revision
  counts replacements. It contains no address or derived secret. The
  background refresh status is separate from the audit log.
- `stopAdminTVStream` records `tv_stream.stopped` against the channel,
  including source, state and viewer count. Stops serialize per ingest.
  A subsequent stop of the same completed stream receives `404`. Unrelated
  streams proceed independently.

#### Channel administration

`AdminTVChannel.live` identifies the source, its switch and numbering
mode, presence, imported name and number, overrides and `source_logo_url`.
Live channels use a source editor without the scheduled channel builder
or Duplicate operation. The admin logo read supports previewing the
source artwork even when a channel has an uploaded logo.

`listAdminTVChannels` accepts `q`, `enabled`, `kind`, `source_id`,
`source_group`, `collection_id` or `uncollected`, `has_rule`, `source_enabled`, `ids` and
`sort`.
Sort by `created_at`, `-created_at`, `number` or `name`. The response
includes `matching`, `total` and `enabled` counts. Cursors cover the
filters, sort and index key at the cut. Passing `ids`, repeated, allows 1 to 200
IDs, none empty. `listAdminTVChannelIDs` at
`/admin/tv/channel-ids` lists up to 10,000 IDs and a matching count.
The collection editor can page details and check the union before
writing. Keep original validators for destructive changes.

`switchAdminTVChannels` uses POST `/admin/tv/channels/switch` with
`enabled`, `expected_matched` and either `filter` or `all`. A filter
cannot contain `ids`. Reject duplicate, incorrectly cased or unknown
fields in either object before evaluating the filter. A PostgreSQL
advisory lock permits one run across servers. A second returns `409`.
The run can continue for 90 seconds independently of request cancellation.
It reports `matched`, `changed`, `failed`, `failures` and `warnings`. A failure does not stop other edits. The audit action is
`tv_channel.switched`.

`deleteAdminTVChannels` uses POST `/admin/tv/channels/delete` with the
same selection, body checks, lock and deadline, and requires
`expected_matched`. It deletes 200 channels a transaction and reports
`matched`, `deleted` and `failed`. Deleted live channels are not
remembered: the next refresh adds back what the source still lists.

The two lookups take `{"url"}` and answer the `id` of the source, or guide
source, already read from that address, or nothing. The server compares
its stored addresses, ignoring the case of scheme and host, a default port
and the order of query members. It returns no address and fetches nothing.

`Projector.AdminChannels` uses a separate index of every channel,
including disabled and absent rows. A repeatable read gathers channels,
collections and `tv_collection_members`. Search shares the viewer's
folding and number order. Rule membership is read on every `has_rule`
query, and the sources' switches on every `source_enabled` query. A page fetches current rows by ID and rechecks the filters. Two
attempts to refill a short page precede a rebuild. Continue after the
index key captured in the cursor even if a channel has been renamed.

Concurrent readers share a build. Canceling a read releases the caller.
The build has a one minute deadline. A drop cancels obsolete work.
`AdminIndexTTL` is 30 seconds. A recently used index rebuilds after
300 ms of quiet, and expires after two idle minutes. The separate
`AdminIndexMaxBytes` budget is 256 MiB, including search structures.
An oversized index can answer the current read without being retained.
`AdminChannels.Close` stops timers and builds.

#### Access administration

`getAdminTVGroupAccess`, `getAdminTVUserAccess` and
`getAdminTVProfileAccess` read a subject's complete allowance set.
The corresponding replacement operations use PUT and `If-Match`.
`AllowanceSet` sorts by target kind, source, group and collection.
Names, channel totals and mode can change independently of a write.
Reads always return the current details. The validator protects targets,
issuers and grant times. A stale save receives `412` with the current
validator. `If-Match: *` explicitly replaces the current set.

`ReplaceAllowanceSetIf` computes additions and removals together.
Retained entries keep their issuer and time. The response reads the
subject, target names and counts in the same transaction. An unknown
subject returns `404`. Invalid targets, duplicate entries, unknown
sources or collections, groups outside 1 to 1,000 bytes and irrelevant
members give `422` at the affected allowance. A changed set records one
`tv_access.replaced` action with the target lists before and after.
A no-op saves no audit row.

`getAdminTVAccessReach` takes exactly one source or collection. The
database pages matching subjects before retrieving each one's complete
target set. Count each reached channel once, including overlaps. Report
a group's allowances under the group. `whole` requires at least one
eligible channel and full coverage. Mode, counts and reach share a
snapshot. An unknown or scheduled source returns `404`.

`explainAdminTVAccess` uses one snapshot, viewer and reading of live
availability for the profile, effective union of allowances and channel
count. A requested channel adds the ordered decisions `profile`,
`channel_state`, `access_mode`, `child` and `rating` with the reason
and relevant allowances. A denial skips subsequent rules. `rating` denies
with `nothing_rated` a live channel where the profile's limits allow
nothing. Other program restrictions are evaluated separately.

`getAdminTVSettings` includes `restricted_access` counts of enabled
administrators and enabled other accounts with any allowance, including
an allowance reaching no current channels. Its read validator includes
these counts. A write checks only the settings portion of the validator.
`updateAdminTVSettings` reads the counts in the settings transaction.
If that fails, both the write and the `tv_access.mode_changed` audit roll
back. The admin editor confirms restriction using the current counts.

### Events

`internal/tv/events.go` and [the realtime API](../realtime-api.md) define
the event payloads.

| Event | Audience | Contents |
| --- | --- | --- |
| `tv.session_ended` | The session's profile | Session ID and terminal reason for a server initiated end. |
| `tv.source_updated` | `tv_admin` | Kind, ID and deletion flag after a source or guide write or refresh. |
| `tv.capacity_changed` | `tv_admin` | No payload. At most once per second. |
| `tv.admin_lineup_changed` | `tv_admin` | A lineup change while TV is off. |
| `tv.guide_changed` | Affected viewers | A profile's visible changes after applying the cue. |

`SourceChannelsChanged` and `SourceSchedulesChanged` name sources when
a change would exceed `MaxCueIDs` (256). The socket checks source and
schedule membership against its own `LineupMark`. A large guide deletion
also emits one source schedule cue. Changing either effective switch
can invalidate every lineup. Profile changes target that profile. Account
writes target its profiles. Group and mode changes use `Cue.Access` to
drop views while keeping the shared base. A socket whose revision is
unchanged receives no other profile's change.

An admin channel list also invalidates on a live source refresh even if
only disabled channels changed. `Events.OnSourceUpdated` handles local
writes and `WatchLineupCues` receives remote admin events. Guide source
status alone leaves this index intact.

## Artwork

`internal/livetv/channellogo` serves channel logos and program images
with separate signing domains, caches, limits and budgets. Prefer an
uploaded channel logo, then the playlist entry's logo, then the matched
guide icon. The fallback is a monogram on the channel color.

| Image | Signed route prefix | Longest edge variants | Input bounds |
| --- | --- | --- | --- |
| Logo | `/api/v2/tv/channel-logos/` | 64, 128 and 256 | 2 MiB and 8 million pixels |
| Program | `/api/v2/tv/program-images/` | 320, 640 and 1,280 | 8 MiB and 16 million pixels |

Input edges are bounded at 4,096 pixels. The server renders WebP.
`logo_tone` describes the art, so a light logo gets a dark plate.
The server samples 16 by 16 pixels and measures opaque pixel luminance.
A mean of at least 0.6 gives light and at most 0.45 gives dark. With
under one twentieth transparent pixels there is no tone. The disk cache
and `tv_image_objects.tone` keep the result. A logo is judged as it is
rendered, so one not rendered yet has no tone, and neither has an uploaded
logo.

Viewer reads sign only visible channels or programs. A URL signs the
subject ID, keyed address digest and expiry. Viewer URLs use UTC day
windows and four hours of grace. `AdminCandidates` also handles disabled
or absent channels and source artwork hidden by uploads. `AdminLogoURLs`
uses a separate HMAC key and `scope=admin` for the admin route, with an
hour window plus 30 minutes of grace. Changing the scope, adding a second
scope or changing the subject invalidates the signature. A candidate
visible only to administrators is fetched into local disk storage only.
A signed URL is a bearer capability until expiry.

A disabled source or guide can supply an already stored image. The route
returns `404` if missing and `503` with `Retry-After` for a temporary
store failure. It never starts an upstream fetch for a disabled source.
Cold playlist logo requests read the switch and encrypted configuration
together, verify the locator generation and skip channel totals.
Queued fetches for the same image share work only within the same digest,
source, and configuration generation, and a local fetcher runs one writer per
digest at a time. The route can serve a stale
image while an enabled source refreshes it after `RefreshAfter` (a week).

### Object storage

With S3 artwork storage, `channellogo.Shared` keeps one object per image, its
largest size, beneath `tv-images/`. The key is
`<logos|programs>/<digest>/<content>/<logo|still>/original.<sha256>.webp`.
`digest` is the keyed digest of the address, `sha256` the hash of the image and
`content` its first 8 characters, so a changed image gets a key of its own. No source name, address or
credentials belong in object keys, metadata or logs. A list checks stored
images in one indexed read per page. Until the object is stored it returns the
route URL. Afterward it can return the artwork resolver's presigned, public or
token URL. Use an absolute storage URL as returned. Only the route accepts `w`.
A public URL can remain readable while its object exists.

- `tv_image_objects` records the store, content, timestamps and tone.
  `tv_image_failures` tracks failures by source stamp. A successful fetch
  clears its own failure. A disk miss checks the shared object first and
  preserves its age. A failure on another server cannot hide stored art.
- One server warms the shared store at a time under `pglock`, checking
  state in batches of 256. Idle warming holds no database connection.
  Local storage uses each process's own disk and warmer.
- Before upload, `blobgc.Queue.Schedule` coordinates with collection of
  that content prefix and moves deletion out two days. Replacing content,
  changing store or dropping material unused for a week queues the old
  prefix. The trigger preserves the later deadline. A missing object
  invalidates its record. `reconcile_artwork_cache` also checks originals.
  Resolved URL caching is bounded to 20,000 per service and five minutes,
  with at least five minutes remaining on a signed URL.

## Tables and restore

`tv_sources` stores policy, encrypted configuration, refresh generation,
status, counts for interrupted refreshes and the removal clock.
`tv_channels` stores station identity, imported names and numbers,
overrides, switch, presence, group, guide mapping, playability and absence
state. A scheduled channel cannot have a guide mapping. `tv_channel_locators`
holds versioned stream and logo addresses separately. `tv_epg_sources`
and `tv_epg_source_channels` keep guide metadata and declarations.
`tv_epg_programs` stores `xmltv` rows alongside scheduled rows, and may
still hold `placeholder` rows of an older server. Live rows have no library
file. Guide rows identify their source and `epg_generation`.
`tv_epg_source_scope` holds the live sources of a limited guide and is part
of a backup.
`tv_channel_guide_misses` counts the refreshes that left a station's guide
channel out. It is rebuilt from refreshes and left out of backups.

- A full restore includes lineups, collections, favorites, access data,
  Home rows and history. Source and guide configuration are scrubbed.
  A matching live source ID can supply its address. A source without
  one comes back disabled with `config_present: false`.
- Locators and guide channel lists are rebuilt from source refreshes.
  A restore marks each guide that had been published as never read. While live
  channels are on, the refresh task reads an enabled one with an address at its
  next look, even on a manual schedule, and tries again after a failure until
  one read works. `SourceStore.MissingLocators` also finds present channels
  waiting for their new generation. A channel awaiting recovery can remain
  visible. Starting without a usable locator returns
  `503 dependency_unavailable`.
- The database lease in `tv_live_coordinator`, registrations in
  `tv_live_peers`, projection generation stamps, image metadata, shared
  failures, `tv-images/` objects and local scratch are disposable.
  A restore never transfers live playback or active jobs.
- During full replacement each TV switch stays off if either installation
  has it off. Missing or malformed values do not enable a switch.
  Restricted mode is preserved when either side requires it. An older
  backup may then have no allowances for ordinary viewers. The five
  sizing settings restore from backup. Selective settings restore skips
  TV settings.
- Profile grants and allowances are excluded from selective user restore
  and profile export. A full restore compares each account's effective
  authority across group, user and profile targets and their current
  channel membership. A gain in authority prevents carrying live credentials
  onto the restored account.
- A selective restore keeps an existing account's group and allowances.
  A new account may join the group of the same name only if its TV targets
  fit within the account and group targets in the backup. A wider group
  causes `policy_wider` with a `live_tv_access` difference. Source and
  collection IDs belong to the original server, so only an allowance for
  every channel carries across servers. A backup predating allowances
  counts as access to every channel.
- `tv.HomeRowsBackupData` preserves profile rows and choices after section
  overrides. Resolve section anchors by identity or recipe. An ambiguous
  or missing match puts the row at the top. A missing collection or admin
  row drops the dependent entry during restore. A profile import validates
  visibility before its transaction, rejects duplicate IDs and malformed
  anchors, and imports only choices the profile could save. Repeating an
  import is idempotent. An omitted unit leaves existing rows alone.
  Empty units are omitted from profile export version 2.
- Rolling back `add_tv_live_sources` deletes tuner and playlist sources,
  cascading through their channels, programs, favorites and membership.
  Applying the migration again starts without those sources.

## Secrets

Source URLs, channel locators, image addresses, request header values
and delivery grants use `livetv.Secret`. Formatting, structured logging
and JSON or text encoding return `[redacted]`. `Reveal` is reserved for
operations that need the value. The server encrypts source configuration,
locators and guide icons with `secret.Cipher` and
`secret.RowAAD(table, column, id)`. An administrator receives status,
codes and `address_origin`, the scheme, host and port of a stored address
(`livetv.AddressOrigin`), which says which provider or device a source is.
The path and query can hold account details and are never returned. A source
read from a file answers its path in the import directory as `address_file`.
Only a session's own viewer receives its `master_url`.

`ScrubDeliveryPath` redacts grants before request, panic, activity or
audit logs, including unmatched requests. The matched parameter is named
`token`. Only an exact master, media or segment path can keep the suffix
after the grant. Ambiguous paths are redacted past the prefix, including
extra segments, repeated slashes, encoded separators, dot traversal,
alternate case and proxy prefixes. `auditmutation.RedactSecretPath`
applies the scrub. Reverse proxies and CDNs must protect their access logs
because the original path carries a bearer grant.

Upstream failures expose bounded codes. FFmpeg receives transport bytes
on its pipe. Only recognized diagnostic shapes with numeric data can
reach logs. Unknown stderr lines are counted. Media delivery logs may
identify a session without logging its path. Keep upstream secrets out
of metrics, diagnostics and fixtures.

## Verification

Use `internal/livetv/livetvfake` for interface tests and
`internal/livetv/tunerfixture` for synthetic lineups, guides and transport
streams. `cmd/tv-tuner-fixture` also provides `loopclip` and
`loopclipflagged` for repeating clips. `livetvtest.GuardedClient` or
`livetvtest.AllowServers` permits only the test server's loopback endpoint
in a test binary. `TestOnlyTestsAllowATestServer` protects that boundary.
`TestSecretIsNeverPrinted`, `TestNoLogSinkHoldsAGrant` and
`TestAdminTVSourceRoutes` exercise redaction.

Committed fixtures must be synthetic. Register PostgreSQL behavior tests
in `scripts/ci/db-contracts.txt` and statement budgets in
`scripts/ci/db-pins.txt`. Use `internal/livetv/livetvscale` to measure
generated lineups, including the initial publication, unchanged refresh,
viewer paging, lock waits and matching accuracy.
