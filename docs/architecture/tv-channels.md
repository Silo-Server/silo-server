# TV channels

Silo presents channels in one guide. Administrators can add three kinds of channels.

1. **Scheduled library channels.** The server lays files from the library on a
   timeline. Playing one is ordinary library playback started partway through a
   file. No stream leaves the library and nothing new is fetched.
2. **Tuner channels.** A network tuner on the operator's LAN (the HDHomeRun HTTP
   interface) supplies a live MPEG-TS stream. Guide data comes from an XMLTV
   document the operator supplies.
3. **Playlist channels.** An administrator adds a playlist source in the web
   admin. A source has no bound on how many channels it holds; the document
   it reads is bounded in size ([live contract](tv-live-contract.md)).

All channels share the guide, collections and access rules. Tuner and
playlist channels also share ingest, packaging and HLS delivery. See
[the TV API](../tv-api.md) for setup, access and session operations and
[the live contract](tv-live-contract.md) for runtime behavior.

[Non-goals](../non-goals.md) covers recordings, provider portals, remote
URL library shortcuts, client source setup and plugin channel sources.

## Terms

- **Source**: where channels come from: the built-in scheduled source, a tuner,
  or a playlist. `tv_sources`.
- **Channel**: one row a viewer can tune. `tv_channels`.
- **Program**: one slot on a channel's timeline. `tv_epg_programs`.
- **Collection**: an administrator's named group of channels. It is also the
  unit an administrator grants to a child profile.
- **Ingest**: one open upstream stream for one channel, with its packet ring,
  its FFmpeg packagers and its scratch directory. Every viewer of the channel
  shares it.
- **Owner**: the API replica that runs a channel's ingest.
- **Live session**: one viewer's attachment to an ingest. It is not a playback
  session (`internal/playback`) and not a login session (`internal/auth`).

"TV" is also an alias of the series library kind
(`internal/librarykind/librarykind.go`, `"series", "tv", "show", "tvshows"`).
In code and in this document, `tv` as a package, table prefix or route segment
always means channels.

## Packages

| Package | Owns |
| --- | --- |
| `internal/tv` | Sources, channels, programs, collections, favorites, grants, the scheduled-channel generator, the guide projection and the access rules. No network client. |
| `internal/livetv` | Live sessions, ingest ownership, admission and limits, the packet ring, teardown. |
| `internal/livetv/ingest` | The only code that connects to a source: per-source guarded transports, tuner discovery and lineup, MPEG-TS validation, reconnect. |
| `internal/livetv/hls` | Rendition planning, the FFmpeg process, rolling playlists and segments, scratch retention. |
| `internal/livetv/epg` | XMLTV parsing, channel mapping, publication. |
| `internal/apiv2` (`tv*.go`) | The `/api/v2/tv` and `/api/v2/admin/tv` operations. |
| `internal/api/handlers` (`tv*.go`) | The services those operations call. |

`internal/tv` does not import `internal/livetv`. Scheduled channels must work
in a build where the live packages are absent.

Live channels never touch `media_files`, `internal/downloads`,
`playback.PrepareFile`, watch progress, Continue Watching or scrobbles.
Playback protocol v3 ([playback protocol v3](playback-protocol-v3.md)) is keyed
to an on-disk file with a known duration; a live channel has neither, so it
gets its own session type and delivery routes.

## Lineup model

Every viewer route is profile-scoped and returns that profile's projection.
Administrator-authored server channels are filtered by access and ordered by number
then name (or collection order). Ready personal channels (`pc_`) stay separate from
server channels and TV collections, appear only in their owner's lists via
`include_personal` or `personal_only`, and precede server channels newest first.

Visibility choices filter regular lists without changing access. Hiding a collection
hides its channels unless another shown collection holds them or they are favorites.
Hiding a server channel individually or turning off `show_server_channels` overrides
favorites, removing it from regular lists while keeping its favorite mark and direct
read or tune access by `id`.

- A channel's identity is `id` (`number` is a non-unique display string). Key
  favorites, `tv.last_channel`, focus, and caches by `id`.
- `lineup_revision`, `tv.guide_changed`, and `tv.collections_changed` are per
  profile. One profile's visibility or personal edits touch no other profile.
- `/api/v2/admin/tv` manages server channels alone.

## Data model

Migrations are Goose SQL in `migrations/sql/`, created with
`make migrate-create`. Ids are `text` from `idgen.NextID()`, except a program's,
which is a random UUID: a slot's id says nothing about how many slots a channel
has or the order they were written in. Profile references
are the composite `(user_id integer, profile_id text)` foreign key to
`user_profiles (user_id, id)` with `ON DELETE CASCADE`, as
`20261004194157_add_playback_shuffles.sql` does. File references are `bigint`
to `media_files (id)`.

- `tv_sources` contains the built-in scheduled source and each tuner or
  playlist. `tv_channels` holds channel identity, imported values,
  administrator overrides and availability. `tv_channel_locators` stores
  encrypted stream and logo locations with their configuration generation.
- `tv_virtual_rules` describes each scheduled server channel. A disabled copy can
  use `continue_from_channel_id` to continue the original schedule at its
  first build while their rules still agree. Deleting the original clears
  this reference.
- `tv_epg_programs` holds scheduled programs and XMLTV listings. Time that no
  listing covers has no row: the guide works it out when it is read.
  Scheduled programs reference a library file. `tv_epg_sources` and
  `tv_epg_source_channels` describe the guide inputs and their stations.
- A collection's own channels are in `tv_collection_channels`, the source
  groups it keeps in sync in `tv_collection_groups`, and the channels it
  leaves out of them in `tv_collection_left_out`. The
  `tv_collection_members` view resolves the three.
  Favorites and hidden collections belong to a profile.
- `tv_access_allowances` grants access to an access group, account or profile.
  A profile's collection grants stay synchronized with
  `tv_profile_collection_grants` during an upgrade.
- A transaction that changes the shared lineup updates a stamp in
  `tv_lineup_generation`. Comparing the full set of stamps catches concurrent
  commits and invalidates cached views after a missed event.
- `tv_live_coordinator` names the live owner. `tv_live_peers` registers
  processes that participate in shared admission. Sessions belong to the owner.
  Each executor stores its own segments. See [replica behavior](#live-ingest-across-replicas)
  and [tables and restore](tv-live-contract.md#tables-and-restore).

### Personal channels and profile visibility

#### Data model and admission

Private schedules and profile visibility choices live in separate tables
(`tv_personal_channels`, `tv_personal_programs`, `tv_personal_requests`,
`tv_profile_hidden_channels`, and `tv_profile_lineups`), keeping private definitions and
programs out of `tv_channels`, `tv_epg_programs`, and shared search indexes during normal
reads and rolling upgrades. Personal channel IDs use the `pc_` prefix, and personal program
IDs use the `pp_` prefix. Profile-owned rows use composite `(user_id, profile_id)` foreign
keys to `user_profiles` with `ON DELETE CASCADE`, and `tv_personal_programs.file_id`
cascades deletes from `media_files`.

In backups (`internal/backup/tables.go`), `tv_personal_channels`,
`tv_profile_hidden_channels`, and `tv_profile_lineups` are restored data tables,
`tv_personal_programs` is excluded like `tv_epg_programs` so the worker rebuilds it, and
`tv_personal_requests` is server state. Full restores preserve the stricter value of
`tv.personal_channels_enabled`, keeping it off if either side had it off.

Upgrade all API servers that take backups before enabling `tv.personal_channels_enabled`
(off by default). A backup writer predating personal channels lacks the table exclusion
and can include `tv_personal_programs` rows in an archive. Turning the feature off later
does not delete stored schedule rows. Upgraded writers exclude `tv_personal_programs`,
and full restores discard any imported rows before workers rebuild schedules.

Creation and bulk commit serialize admission across replicas with a PostgreSQL advisory
transaction lock (`tv-personal-capacity`) enforcing 50 channels per profile and 2,000
channels server-wide. Each creation stores a `(user_id, profile_id, request_id)` receipt
with a SHA-256 fingerprint of `(name, selector, ordering, seed)`. Deleting a channel sets
`deleted_at` on the receipt to keep a 24-hour conflict tombstone against delayed retries.

#### Refresh and access isolation

`PersonalService.Run` (`internal/tv/personal_build.go`) runs an independent single-slot
background worker per node, polling every 5 seconds and waking early on local writes.
`refresh_at` doubles as a 90-second lease claimed via `FOR UPDATE SKIP LOCKED`, and
publication checks `user_id`, `profile_id`, `id`, `revision`, and `refresh_at` before
committing.

Candidate selection runs under the owner's resolved `access.Scope` before opening the
channel write transaction so user store collection pagers never hold a channel lock.
Collection-backed channels check `library_collection_revisions` and
`user_collection_revisions` before and after selection and lock shared PostgreSQL revision
rows (`FOR SHARE`) during publication. SQLite user stores check personal collection
revisions before and after selection and cannot share the final PostgreSQL transaction.

Every personal channel schedules a 1-minute check
that verifies current policy, collection revisions, and an active on-air slot, advancing
`refresh_at` without rebuilding for up to 15 minutes and running a full catalog rebuild
once 15 minutes pass or any check changes. Preview and publication share `personalSchedule`
(`Rebuild` and `RebuildRotation`), retaining the on-air program across edits while capping
stored history and future slots at 2,048 each (`personalSlots`). Inside the write transaction,
`writePersonalSchedule` locks present files and rechecks `playableFileIDs` for every slot,
including retained on-air slots. Transient build errors retry twice after 5 seconds before
setting `build_state` to `failed` with a 15-minute backoff. Interactive preview, create,
and update work uses a separate 4-slot semaphore and 20-second timeout, and options queries
use a 10-second timeout.

Database triggers on `users`, `user_profiles`, `access_groups`, `user_profile_allowed_libraries`,
`tv_access_allowances`, and `AFTER INSERT` and `AFTER UPDATE OF value` triggers on
`server_settings` atomically reset affected channels to `build_state = 'pending'`, clear
`built_revision` and `built_policy`, and set `refresh_at = now()`, preserving channel definitions
and favorites. On `server_settings`, turning `tv.enabled` or `tv.personal_channels_enabled` on
requeues all personal channels, and workers wait for both switches to be on before rebuilding.
Changing `tv.access_mode` between `everyone` and `restricted` requeues only affected owners,
excluding administrators and holders of an effective all-channel grant. Moving `refresh_at`
revokes any in-flight worker lease, and `loadViewer` projects only rows whose `build_state` is
`ready` with matching `built_revision` and `built_policy`.

#### Guide projection and notifications

Reads with `include_personal`, `personal_only`, or `manage` (and direct reads of `pc_` or
`pp_` IDs) run through `withVerifiedLineup` while reusing the shared server `lineupBase`,
ensuring lost eligibility takes effect even if a replica missed a cue. Ready personal
channels form a small per-profile prefix ordered by `created_at DESC, id` ahead of server
channels. `guidePrograms` switches to a `UNION ALL` over `tv_epg_programs` and
`tv_personal_programs` only when the queried IDs contain a `pc_` or `pp_` prefix, leaving
server-only guide reads on `tv_epg_programs`. Search and `program_kind` filtering over
personal channels query `tv_personal_programs` directly under `playableFileSQL` so private
titles never enter shared search snapshots.

`Events.PersonalChanged` publishes `tv.guide_changed` with `Personal: true` addressed
strictly to `(user_id, profile_id)` and invokes `Projector.dropPersonal` so private edits
evict only that profile's cached views across replicas without dropping the shared lineup
base. `LineupMark` carries `ScheduleRevision` alongside `Revision` so periodic event-socket
healing detects personal schedule changes even when lineup metadata stays unchanged.

### Settings

- **Server settings**, in `server_settings`, read and written only through
  `GET` and `PATCH /api/v2/admin/tv/settings`: `tv.enabled` (default `false`),
  `tv.live_enabled` (default `false`), `tv.personal_channels_enabled` (default `false`),
  `tv.access_mode` (default `everyone`),
  `tv.lineup_cache_mib` (default 256, range 16 to 4096),
  `tv.timeshift_window_seconds` (default `1800`, range `0` to `3600`),
  and `tv.scratch_max_bytes` (default 16 GiB, range 1 GiB to 1 TiB).
  The general settings operations refuse `tv.*` keys, and a missing row reads as its default.
  An unknown access mode is treated as restricted. Server settings are absent from `contracts/settings/v1/manifest.json`,
  whose scopes are `profile`, `profile_device`, `profile_client`,
  `profile_library`, `profile_series` and `client_local`; it has no server
  scope.
- **Manifest settings**, introduced at manifest revision 39:
  `tv.on_screen_logos` ([On-screen logo](#on-screen-logo)),
  `tv.live_buffer_seconds` ([The TV API](../tv-api.md#profile-settings)),
  `tv.timezone` (`profile`, default `UTC`) and `tv.last_channel`
  (`profile_device`, no value until a client writes one). `tv.timezone` accepts
  exactly the Zone and Link names of the IANA time zone database the server was
  built with, from a list compiled into the binary, so the answer does not
  depend on the host. `tv.last_channel` is stored without a check: reading the
  channel and tuning it decide access each time, so it needs no filter.

### Backup

`internal/backup/tables.go` classifies every table, and
`TestEveryTableIsClassifiedDB` fails on one that is missing.

A full restore keeps the more restrictive setting for each TV switch and
the access mode. It can recover source credentials from a matching live
row. A source with no usable configuration comes back disabled. Source and
guide refreshes rebuild locators and programs. Selective restores preserve
the server's TV settings and access policy. See the [restore rules](tv-live-contract.md#tables-and-restore)
for channel authority and credential handling.

### Secrets

A playlist address, a guide address, each imported stream and artwork address,
and any request headers are encrypted with `secret.Cipher.Encrypt` under
`secret.RowAAD(table, column, id)` ([secret encryption](secret-encryption.md)).
Admin routes never return them: a source reports `config_present` and accepts a
replacement. No upstream address, header, response body or FFmpeg argument that
carries one is written to a log, an error, a metric label, a problem detail or
a diagnostics bundle.

## Scheduled library channels

A scheduled channel has a rule: what it plays, an ordering, a seed and an
anchor time.

- **Content**: `sources` (library collections and series) and a `filter` in
  the catalog's own query form. The channel plays whichever titles the filter
  keeps from its sources, or from the whole catalog when it names none. A rule
  that names no source, no library and no complete filter rule is refused.
  [Building channels](../tv-api.md#building-channels) has the fields and the
  refusals.
- **Files**: each matching movie and each listed episode of a matching series
  gives one file: the oldest that is not an extra, is not one part of a title
  split over several files, is not marked missing and has a duration. Taking
  the oldest keeps a slot's file when a second version of the title is added.
  A rule's `versions` (`tv.VersionChoice`) changes the pick: `skip_4k_only`
  takes the oldest file below 4K, and `has_4k` the oldest below 4K that is
  within five seconds of a 4K one of the same edition, else the oldest 4K one.
  A channel whose files change this way goes on after the movie or episode on
  air, whichever of its versions the slot plays.
  A rule is cut at 50,000 titles and 50,000 files, the titles the catalog
  has had longest first.
- **Episodes**: which episodes of the series play (`tv.EpisodeChoice`):
  seasons of a named series, no specials, or only those whose title or
  description has given words. Movies are not affected.
- **Ordering**: one of `shuffle`, `shuffle_shows`, `oldest_first`,
  `newest_first`, `added` and `collection_order` (`tv.RuleOrderings`).
- **Rotation**: how a shuffle takes turns (`tv.Rotation`). A shuffle without
  one, as every rule stored before rotations, is one permutation fixed by the
  seed, repeated.

The generator (`tv.Rebuild`) is a pure function of the rule, the candidate
files, the slots already stored and the time: the same inputs give the same
timeline on every replica. Slots that have started are kept as they are, and
the order continues after the last of them, so a change to the rule or the
library never moves the slot on air and a viewer mid-episode is not moved. The
one exception is an administrator's: a rule saved with `replace_program_id` ends
that slot, if it is still on air, at that moment, starts the new rule's first program in its place in
the same transaction (`Materializer.ReplaceOnAir`), and then ends the plays of
the old one as an administrator's terminate does, on whichever server holds
them. Ending them is what moves the viewers: a player does not tune again
during a program. A play names no channel, so it is matched by its `tv` origin
and title, and by position when two channels have the title on. A rule that
matches nothing, or a build that fails, leaves the slot on. The
anchor is read only for a channel with no slot in the window: the order begins
at the anchor and repeats.

A rule with a rotation is laid out by `tv.RebuildRotation`, also a pure
function. It plays in rounds, each in an order drawn from the seed and the
round's number:

- With equal turns a round gives every series one turn of so many episodes, and
  the movies together one. By length, a series has turns in proportion to its
  episodes, and a round plays each file about once.
- A series goes on from its last episode aired, whatever round it is. A new
  one starts at its first episode, or at one drawn from the seed.
- The parts of one story ("The Siege (1)", "The Siege (2)") play together
  (`internal/tv/episodeparts`), in a full shuffle too.

Each slot stores its round and its place in it (`turn_round`, `turn_place`),
from which a build finishes the turn and the round the last started slot is
in. Slots are kept for 48 hours and a series can come up less often than that,
so the rule's `progress` holds each series' last episode aired. A build counts
the slots that started since the last one into it, in the same transaction,
and a slot once counted stays, also for a server whose clock is behind. The
progress also holds the last counted slot's turn: a channel with no slot left,
after a restore or days switched off, goes on with that round. An edit of the
rule and a new seed keep it. A roll back drops all three columns;
the older server passes over a rule's rotation and episode choice, and plays
every episode in one fixed order.

A cluster-fired task (`taskmanager.ClusterFiringTask`, key
`build_tv_schedules`, at startup and every hour) materializes each enabled
channel's timeline into `tv_epg_programs` for a rolling window (48 hours back,
14 days ahead) and deletes slots that ended before it. It does nothing while
`tv.enabled` is false. A run holds a lock on the channel's schedule, so runs
for one channel apply one after the other on any replica. It rewrites slots
from the first one whose time or file differs, and relabels in place a slot
whose title changed, so a slot's id is stable while its place is. A timeline
holds at most 20,000 slots that have not ended, so a channel of very short
files reaches less than 14 days ahead.

A deleted file cascades its slots away. A file marked missing stops being a
candidate, and its slot on air is dropped. The next run refills the time from
where the hole starts. Until that run, the access check leaves the slot out, so
a viewer sees unavailable time and is never offered the file.

### Tune

`POST /api/v2/tv/channels/{channel_id}/tune` is an authorized read of the slot
on air. It starts nothing.

```json
{"status": "on_air", "mode": "scheduled", "server_time": "...",
 "lineup_revision": "...", "file_id": "...", "start_position_seconds": 812.4,
 "slot_end_at": "...", "program": {"id": "...", "title": "..."}}
```

or, when nothing the profile can play is on:

```json
{"status": "unavailable", "mode": "scheduled", "server_time": "...",
 "lineup_revision": "...", "reason": "no_program", "retry_after_seconds": 120}
```

- `reason` is `no_program`: nothing is scheduled, the file is gone, or the
  profile may not play it; the three are not told apart. A live channel the
  profile may watch answers `session_required` instead.
- `retry_after_seconds` is the time to the end of the unavailable time the
  guide shows the same profile, between 1 and 300.
- A slot whose file is now shorter than the slot is on air only up to the
  file's current end. From there to the slot's end a tune answers
  `unavailable`, while the guide still shows the slot to its stored end.
- A channel outside the profile's projection answers `404`, the same as a
  channel that does not exist.

The client then starts ordinary playback with `POST /api/v2/playback/start`
(`PlaybackHandler.StartPlaybackV2`,
`internal/api/handlers/playback_service.go`), sending:

- `start_position`: `start_position_seconds` plus the time that has passed
  since `server_time`;
- `progress_persistence: "client"`, so the play writes no resume point or
  history for the profile;
- `origin: "tv"`, an optional field on the start body; omitted means
  `library`. It is a label the client declares and the server does not verify.
  It shows in Activity and in `admin_playback_history`, and nothing may use it
  to hide or exclude a play. `origin: "tv"` requires
  `progress_persistence: "client"`.

The slot's file sets the slot's length, not the version every viewer gets.
[Playing a tuned channel](../tv-api.md#playing-a-tuned-channel) says how the
client and the server choose one. The schedule, the guide and tune don't change
with the version played. A profile that may not play the slot's file itself, by
library or quality ceiling, still sees unavailable time.

A start body that fails validation answers `422` on
`POST /api/v2/playback/start`: an unknown `origin`, and `origin: "tv"` without
client-owned progress, are two such cases
([playback API](../playback-api.md)).

Library, rating, advisory-age and title-allowance policy already decide whether
the profile may play that `file_id`, so the play needs no second
authorization and direct-play delivery (`internal/playback/directplay.go`) is
unchanged. At `slot_end_at`, and after a sleep or reconnect, the client tunes
again; on `unavailable` it waits `retry_after_seconds`. Scheduled playback is independent of the live owner.

Revoking a collection grant does not stop a file already playing: the viewer
still has library access to it. The next tune is refused.

### On-screen logo

An administrator can have a scheduled channel's logo show in a corner of its
picture (`tv_channels.on_screen_logo`), or an image uploaded for that
(`on_screen_logo_ref`). The server stores how and when; each
client draws it from its own position in the file. Drawing it on the server
would turn every play of the channel into a video transcode, so no first-party
client asks for that, and no delivery or playback decision reads the column.
A viewer can turn logos off for a profile or a device
(`tv.on_screen_logos`), because screen burn-in is a risk to their own screen.
[The TV API](../tv-api.md#on-screen-logo) has the rules a client follows.

## Access

`policy.ViewerResolver` (`internal/policy/viewer_resolver.go`) is the concrete
resolver; routes depend on the interface `middleware.ViewerResolver`
(`internal/api/middleware/viewer_access.go`). It resolves an `access.Scope`
(`internal/access/types.go`), which carries the profile's `MaturityLimits` and
library restrictions. `access.Scope` has no child flag: `IsChild` is a field of
`userstore.Profile` (`internal/userstore/types.go`), and the code that needs it
today reads the profile (`internal/api/router.go`, the diagnostics attribution
check). The TV access check does the same: it takes the scope for limits and
loads the profile for `IsChild`. Adding `IsChild` to `access.Scope` would
change the JSON that socket tickets and progress snapshots hash as the access
fingerprint (see the comments on `MaturityLimits`), so it is not added.

Rules, in order (`internal/tv/access.go`). The first rule that denies wins, a
later rule never lifts an earlier one, and a rule whose input cannot be read
denies.

1. **The profile.** The request must name a profile of its own account. One
   that does not sees nothing.
2. **The channel's state.** A channel that is disabled, no longer present, or
   whose source is disabled is in no projection. It looks the same as a channel
   that does not exist.
3. **The access mode** (`tv.access_mode`). In
   `everyone` every profile passes. In `restricted` an administrator's
   profiles pass, and any other profile reaches a channel only through an
   allowance of its access group, its account or itself. It lifts nothing
   below. In either mode, an account that is allowed neither reserved nor
   conditional live streams reaches no live channel
   ([Live stream allowances](tv-stream-allowances.md#no-live-streams)).
4. **Child profiles see nothing by default.** A child profile sees a channel
   only when it is in a collection an administrator allowed that profile
   itself (a grant, in `tv_access_allowances`). The grant is the
   administrator's decision to trust those channels.
5. **The channel's rating.** A channel that carries a rating is hidden from a
   profile whose ceiling does not admit it, and a rating that cannot be read is
   not admitted. A grant does not lift this.
6. **The slot.**
   - **Scheduled slots follow the file.** The file must exist, not be marked
     missing, and pass the catalog's whole policy for the profile (library
     access, rating, advisory age, title allowances and the playback quality
     ceiling) as playback start applies it. A collection grant never lifts any
     of it. A file of an extra is never playable here, which is stricter than
     playback. One query decides every file of a guide window;
     `TestTVSlotsAndPlaybackStartAgreeDB` fails when that query and playback
     start disagree on a file.
   - **Live slots, advisory age.** Guide data carries no advisory age. A
     profile with `RequireAdvisoryAge` (`MaturityLimits.HidesUnadvised`) is
     denied live slots unless the channel is in a collection granted to that
     profile.
   - **Live slots, rating.** The channel's rating and the program's are each
     compared with the profile's ceiling, so the stricter decides. An
     unrecognized rating is denied. When the slot has no rating or the
     guide has only a placeholder, the channel's rating applies. When
     neither supplies a rating, the profile needs `AllowUnratedContent`
     or a direct grant to a collection containing that channel.

A slot that fails rule 6 is not reported as denied. Its time is unavailable
time with the one reason `no_program`, exactly as time with nothing scheduled
is, and it carries nothing of the slot: no id, title, rating, genre or file.
Adjacent hidden slots merge into one stretch of unavailable time together with
any empty time beside them, so neither how many slots are hidden nor how long
each one is can be read. The total length of a hidden run can, and so can the
length of a single hidden slot between two shown ones; tune's
`retry_after_seconds` shows the same boundary. Hiding that too needs a schedule
per profile.

The capability document's `allowed` is false for a request that names no
profile and for any profile that sees no channel, an administrator's included.

A profile with any maturity limit, and every child profile, gets a live session
with no timeshift: the playlist it is served holds only the newest segments.
When the program on air changes to a denied one, or a mapping edit invalidates
the guide generation the decision was made on, the server ends the session with
`tv.session_ended` and refuses its next playlist and segment requests.

## API

Operations register in `registerAll` (`internal/apiv2/document.go`). Viewer
operations are `ClassProfileScoped`; admin operations are `ClassActingAdmin`
with `DemoRestricted` on every mutation. Errors are `application/problem+json`
and never echo an address or a path.

### Capabilities

`GET /api/v2/tv/capabilities` embeds `apiv2.Capability`
(`internal/apiv2/capability.go`: `available`, `disabled`, `not_configured`,
`unsupported`, with `allowed` for the profile) and adds `supported_modes`
(`scheduled`, plus `live` when enabled and ready), `live_hevc` (true with `live`:
the server copies HEVC and takes `dynamic_ranges`; a client asks it before it
declares either) and `timeshift_window_seconds`. The
window is the profile's own: `0` for a child profile and for a profile with a
maturity limit, whatever the server allows. Clients show no TV entry unless
`state` is `available` and `allowed` is true. Route presence never changes with
configuration: while `tv.enabled` is false every other `/api/v2/tv` operation
answers `409 capability_disabled` before it validates the request.

### Viewer routes, `/api/v2/tv`

| Route | Purpose |
| --- | --- |
| `GET /collections` | The collections the profile is shown, each with the ids of its channels the profile sees. |
| `GET /channels?collection_id=&favorites_only=&mode=`, `GET /channels/{channel_id}` | One channel or a page of the profile's lineup. |
| `GET /guide?collection_id=&favorites_only=&mode=&start=&end=&limit=&cursor=` | A window of at most 6 hours (3 by default) and 50 channels a page (25 by default). Each row's cells tile the window. Programs are compact: no description, and text cut to fixed lengths. A page is capped at 1,500 cells and 2 MiB and reports the `end` it reached, which can be earlier than the one asked for. |
| `GET /programs/{program_id}` | The slot with its text whole. A scheduled slot stores no description or artwork; it names the catalog item it plays as `media_item_id`. |
| `GET /on-now`, `GET /groups` | Current programs and visible groups, both paged. |
| `POST /channels/{channel_id}/tune` | Scheduled playback position or `session_required` for a live channel. |
| `POST /channels/{channel_id}/session` | Live channels (see [Live sessions](#live-sessions)). |
| `GET /sessions/{id}`, `POST /sessions/{id}/heartbeat`, `DELETE /sessions/{id}` | Live session state, liveness, end. |
| `PUT`, `DELETE /favorites/{channel_id}` | Favorites. `204`. |
| `PUT`, `DELETE /hidden-collections/{collection_id}` | Hide a collection for this profile. `204`. |

Path parameters are snake case. A channel, a collection or a program outside
the profile's projection answers `404` with the same body as one that does not
exist. Every instant is UTC. The guide also returns `server_time`, which a
client places its now-line by, the profile's `timezone` to render in, and
`lineup_revision`; a cursor cut from another lineup revision answers
`400 invalid_cursor` and the client reloads from the first page. A `start` or
`end` outside the years 1970 to 9999 answers `422`.

The events socket (`silo.events.v2`) gains two channels in
`internal/events/types.go`. `tv` carries `tv.guide_changed`,
`tv.collections_changed` and the profile-bound `tv.session_ended`. `tv_admin`
is admin-only, as `downloads` and `download_preparations` are, and carries
`tv.source_updated`, `tv.capacity_changed` and `tv.admin_lineup_changed`:
identifiers and state, never an address.

### Admin routes, `/api/v2/admin/tv`

Administrators can configure TV while it is off. Read the current validator
before editing a versioned resource and send it in `If-Match`. The
[administrator API](../tv-api.md#administration) defines each operation's
preconditions, including bulk changes, access and collection membership.
The [live source operations](tv-live-contract.md#admin) cover tuners,
playlists, XMLTV, jobs and streams. An API key with only
`admin:tv:refresh` can request a source or guide refresh and read the job. A
key with `admin:monitor:read` reads viewers, live history and channel
performance, and one with `admin:sessions:control` can stop a stream. Neither
reads a source, a guide or the TV settings.

### Live sessions

`POST /api/v2/tv/channels/{channel_id}/session` returns `201` on a
successful start. Reuse the attempt ID to recover a lost response. Use a
new one for a new tune. A switch names the previous session and must come
from the same player. Follow the [session response](../tv-api.md#live-channels)
for the master URL, advertised tracks, timeshift window and heartbeat period.

Send a heartbeat every 15 seconds, including pause state. A heartbeat or
authorized media fetch renews the session for 45 seconds. Stop it explicitly
when the viewer leaves. Viewers of a channel share what it is packaged as: H.264
for every client, or the source's HEVC for players that declare it.

## Live ingest

### Sources

`internal/livetv/ingest` opens the channel. The server pools connections by
source and configuration generation, and closes idle connections when a
source changes or is deleted. Guide sources have their own pools.

`livetv.GuardedClient` applies the source's address policy to each request
and redirect, including HLS playlists, segments, keys, logos and streams. A
playlist or guide source needs `allow_private` to reach private networks,
including other private hosts reached by redirects or later DNS answers. A
tuner may use private addresses on its configured device, and remote tuner
streams may use other ports. The policy always rejects loopback, link-local
and cloud metadata addresses. It rejects this server's own addresses too,
except that a manual tuner, or a URL playlist or guide with `allow_private`,
may use its configured host and explicit port across all fetches, excluding
Silo listeners and local database or cache ports. File sources have no such
exception. Only a playlist's channels (`livetv.StreamClient`) follow a redirect
from HTTPS to HTTP, after which they reach public addresses only. See
`internal/livetv/address.go`.

- **Tuner.** The adapter reads `discover.json` and `lineup.json` without
  opening a stream. A manual base URL keeps its optional path prefix, such as
  `/hdhr`, for `discover.json` and the fallback `lineup.json`, and still
  honors a same-device advertised `LineupURL`. The tuner count caps the
  source's `stream_limit`. A device with all tuners in use answers a tune
  with `409 tv_stream_limit_reached` and `errors[0].code` set to `source`.
- **MPEG-TS over HTTP.** The probe requires packet sync and a current
  program map with video. A document returned in place of a stream, such
  as an outage page, counts as a temporary failure.
- **HLS.** The adapter follows one variant, deduplicates segments and feeds
  transport packets into the same probe and ring. It accepts clear TS and
  AES-128 TS with an identity key. It picks the highest bandwidth compatible
  variant with no separate audio requirement, and H.264 before HEVC when a
  master lists both. A master that requires a
  second playlist for audio, fragmented MP4, byte ranges and DRM are
  unsupported. FFmpeg receives no upstream URLs.
- **Pacing.** Provider rate limits apply to requests made during playback
  as well as the initial open. A 429, or a 503 with `Retry-After`, pauses
  the source. The feeder bounds that delay to 15 seconds through five
  minutes. An authorization refusal pauses the affected channel.

`internal/livetv/channellogo` handles logos and program images. Images have
a 4,096 pixel edge limit. Logos are capped at 2 MiB and 8 million pixels,
program images at 8 MiB and 16 million pixels. See `channellogo/kind.go`
and `channellogo/render.go` for the sizes and formats.

### What a broadcast stream needs

The Dockerfiles pin silo-ffmpeg by version and checksum.
A channel is packaged as H.264 for every client, planned from the stream
alone. A channel of HEVC has a second output, that video as it came, for
players that declare HEVC and whose limits it fits. Each output runs only while
somebody watches it, and both are made from one connection to the source. See
[The HEVC output](tv-live-contract.md#the-hevc-output).

The probe, ring and packager use `internal/livetv/internal/mpegts` to read
the first program in the current program association table (PAT) and the
first video and audio tracks in its program map (PMT). Tables announcing a
future change have no effect. FFmpeg selects the same packet identifiers
(PIDs), even when the input carries several programs.

| Input | Output |
| --- | --- |
| Progressive H.264, 8-bit 4:2:0, at most 1920 by 1088, with closed groups of pictures and suitable keyframe spacing | Copy video |
| Other H.264, MPEG-1 or MPEG-2 video | Encode H.264, deinterlace flagged frames and fit oversized pictures within 1920 by 1080 |
| Progressive HEVC, 8 or 10 bit 4:2:0, at most 4096 by 2304 | Copy video for players that declare it. Encode H.264 for the others, tone mapped to SDR when it is HDR10 or HLG |
| Supported audio, including AAC, AC-3, E-AC-3, Opus and MP2 | Encode AAC-LC stereo at 192 kbit/s, so that a hole in the source's sound stops no player. HEVC that is copied keeps its AAC-LC with one or two channels |
| No audio track | Video only |
| No video, AC-4 or an encrypted broadcast | Refuse playback |

An ATSC 1.0 station carrying interlaced MPEG-2 and AC-3 costs one video
transcode regardless of its viewer count. Audio conversion alone costs no
video transcode. The CPU decodes video for a transcode and runs
`bwdif` and scaling. Hardware acceleration selects the encoder. If hardware
fails before the first segment, the packager retries in software.

`hls.Planner` sets video bitrate ceilings of 2.5 Mbit/s through 576 lines,
5 Mbit/s through 720 lines and 8 Mbit/s above that or with size unknown.
The probe reads up to 16 MiB of H.264 or HEVC for the sequence header, H.264 for at
most six seconds, and 1 MiB of other video, which is converted anyway. If the header
does not appear within that limit, the video
is converted and FFmpeg scales using the decoded dimensions. The master playlist
reports the size read from the epoch's first output segment.

ATSC 3.0 channels with AC-4 audio remain unsupported, whatever their video. A
tuner can flag a channel in the lineup. A refusal found while opening or
packaging a stream applies to the locator the server actually opened and lasts
up to 24 hours. A change to the channel's address or declared codecs clears a
previous playback verdict, and so does an administrator's refresh of the source.
An answer that may pass, such as a finished clip in the channel's place, is no
verdict. During an upgrade, an older server that still holds live TV can give an
HEVC channel a verdict again; a refresh clears that too. The channel stays
visible and an unsupported start answers `422 tv_unsupported_source`. So does
the start of a 4K HEVC channel for a player that needs it converted, on a server too
small to do that. The channel gets no verdict then: other players may watch it. A
channel whose conversion just proved too slow gets none either, and answers
`409 tv_stream_limit_reached` with `conversion_too_slow` for as long as it rests.

### Packaging

Each ingest has a 32 MiB packet ring, about 14 seconds of a 19.39 Mbit/s
broadcast multiplex. A new reader starts at the newest decodable picture
with its current tables. The packager launches FFmpeg with
`fspath.CommandContext` and reads the ring through standard input. The key
options in `internal/livetv/hls/args.go` are

```text
-protocol_whitelist pipe -fflags +genpts+discardcorrupt -f mpegts -i pipe:0
... -f mpegts -flush_packets 1 -pes_payload_size 0 pipe:1
```

The packager cuts FFmpeg's output into segments itself and splits each
unfinished segment into parts of a quarter to half a second (`hls/cutter.go`). It
maintains a rolling index for viewers. A transcode forces a keyframe every two
seconds. A copy cuts at source keyframes and learns a target duration for each
epoch, up to six seconds. Keyframes too far apart can force a transcode. The
HEVC output is the exception: FFmpeg's HLS muxer writes it in whole segments.

A channel is ready after two segments, or after its first part for a player that
declares `quick_start`. See
[Starting on parts](tv-live-contract.md#starting-on-parts).

- **Epochs.** A process restart, as after a source drop, continues the
  same playlist after a discontinuity while the output keeps its codecs,
  picture size and target duration, so the rewind window survives.
  Otherwise it starts a new epoch. A change in the selected tracks or
  copied picture size sends current facts to the hub for a new plan on the
  same ingest. The session and grant survive the change. A retired epoch
  answers `410 tv_epoch_retired` and the player reloads the master. Seeking
  across retired epochs is unavailable.
- **Start position.** The packager measures how unevenly the source sends
  and tells players of an uneven one how far behind live to start. The hub
  remembers it for the channel's next start. A hold-back never changes at one
  playlist address, or AVPlayer ends playback. See
  [Where a player starts](tv-live-contract.md#where-a-player-starts).
- **Scratch.** `SILO_LIVETV_SCRATCH_DIR` overrides the default
  `.livetv` directory inside the executor’s transcode directory. Each process
  has a locked directory containing one tree per ingest, rendition and
  epoch. Startup removes abandoned instances. The sweeper retires old
  epochs, shortens windows and can end a rendition to enforce
  `tv.scratch_max_bytes` and retain 256 MiB of free disk space.
- **Captions.** CEA-608 and CEA-708 stay in band. The inventory and
  master list services as their commands or service blocks arrive. The
  initial master omits `CLOSED-CAPTIONS` when no service has appeared.
  Declaring `NONE` would prevent hls.js from reading later captions. DVB
  subtitles and teletext are not passed on.
- **HEVC.** The copy is written as `hvc1` in fragmented MP4: `.m4s` segments,
  and an init file for each run, which `#EXT-X-MAP` names after every
  discontinuity. Its sound is a track of its own with the same segments.

### Playlist size

The delivery handler trims the rolling playlist to the session's window.
The server default is 30 minutes. A client can request a shorter window
with `max_timeshift_window_seconds`. At two seconds per segment, 30 minutes
holds about 900 segments and five minutes about 150. The live edge alone
covers about 24 seconds once enough segments are available. The actual
count varies with segment duration and scratch pressure.

`window_start` is the time at the start of the oldest segment in that view.
The packager dates segments by the local clock at which they arrived and
their durations. The dates cannot measure the delay from the broadcaster. The playlist itself carries no dates; see
[Dates](tv-live-contract.md#dates).

### Delivery and grants

`internal/apiv2/tv_live_delivery.go` registers `GET` and `HEAD` for the
master, media playlists and segments below `/api/v2/tv/live/s/{token}/`.
The signed grant names one live session. Relative addresses keep the grant
in the path so a player can fetch media without an authorization header.
Treat these URLs as bearer credentials. `livetv.ScrubDeliveryPath` also
redacts unmatched delivery paths in server logs.

Every fetch checks the live session, the login session or API key used to
start it, and the profile's current access. Successful checks extend the
session as a heartbeat does. Clients stop playback and delete the session
before switching profiles. Responses use
`Cache-Control: private, no-store, no-transform`.

A segment must belong to the session's window. The server also allows
segments in the last playlist shown to that session while its window is
unchanged and the files are still in their grace period, normally three
target durations. The handler allows six simultaneous segment fetches
per session and answers additional fetches with `503` and `Retry-After`.
See [Playing](../tv-api.md#playing) for player recovery.

### Admission and limits

A session request passes, in a fixed order:

1. **Access** (see [Access](#access)).
2. **Account streams.** Each viewer counts toward the account's
   live streams, reserved and conditional together, and toward `MaxStreams`
   alongside library playback. A valid channel switch excludes
   the session it replaces. The `playback_admission` policy is then asked, as
   it is for a library start; a denial answers `403 permission_denied`.
3. **Join.** If the channel has an ingest that is `starting`, `ready`,
   `reconnecting` or in its grace period, the viewer joins it. Joining takes no
   stream of the source. Viewers that arrive while it starts wait on
   the same bounded start.
4. **Claim.** Otherwise the live owner claims the channel, which also counts the
   source's `stream_limit`. A start may take the connection of a channel that
   ranks below it ([Live stream allowances](tv-stream-allowances.md)). Otherwise
   a full source answers `409 tv_stream_limit_reached`
   with `errors[0].code` `source` before any connection is opened. The account
   limits above answer the same with `account`.
5. **Rendition.** New video transcodes require `playback.transcode_enabled`
   and count toward the starting account's `MaxTranscodes` alongside library
   playback, and the policy is asked about the transcode. A refusal here is
   `conversion_off`, `conversion_limit`, or `403 permission_denied` from the
   policy. For a
   channel the server has seen within the hour it comes before anything is
   opened or closed. Additional viewers share that rendition. A player that is
   given an HEVC channel as it came needs no transcode, also while others watch
   the conversion. Nothing caps
   the number of channels the server converts at once, but a transcode node
   keeps its own job cap. When none has a place, a conversion nobody watches
   gives way. See [what one costs](tv-live-contract.md#the-two-outputs).

### Switching channels

With `replace_session_id`:

- When a slot is free, or the new channel already has an ingest, the server
  opens the new channel first and ends the old session when the new one
  commits.
- When the source is at its limit and the old session is the only viewer of its
  channel, the server ends the old ingest first, then claims the new channel.
  There is no rollback: if the new channel fails, the viewer has neither. The
  grace period does not apply under this pressure.
- A player that picks another channel before the last one opened ends that
  start at once. The channel it still shows is replaced by whichever start
  gets ready.

The session and hub tests exercise both orders and verify that an
administrator stop reaches every affected viewer with the same reason.

### Teardown

- A channel with no viewers keeps its ingest for 12 seconds, then releases it.
  The grace period ends at once when another channel needs the slot.
- A watched channel ends only for a start that ranks above all of its viewers,
  with `outranked`. See [Live stream allowances](tv-stream-allowances.md).
- An upstream that drops is redialled after 1, 2, 4, 8, 16 and 30 seconds
  (`livetv.RedialWaits`), for at most 60 seconds. `401`, `403`, a blocked address, DRM and fragmented MP4
  fail at once. One exception is an HLS channel that has already played: when another
  address of its stream answers `401` or `403`, it asks its own address once
  more, in case its session ran out. A channel that has
  not played yet fails after two more dials, about five seconds in all, when
  the source answers `404`, `410` or an HTML body.
- Teardown closes admission, cancels the upstream and the pipe, cancels the
  FFmpeg process group and waits for it, removes the ingest's scratch
  directory, and releases its claim.

## Live ingest across replicas

One API process owns live playback for the installation. Every tune reaches
the same hub, including requests from different viewers of a channel. This
keeps source limits, replacement and account admission atomic
under the hub and session locks. Scheduled channels use ordinary playback.

### Where a live channel runs

The API owner opens the tuner or playlist once. It chooses an executor for the
channel's shared rendition when it starts or the stream changes. Video encoding
uses the video transcode routing policy. A video copy, including one with audio
conversion, uses the remux policy. The API serves players, so the route needs
API egress. A hard requirement for proxy egress leaves no compatible live route.

The playback planner selects an eligible transcode node using its health,
drain state, group, job capacity, job type, GPU load and disk pressure.
The worker applies its own job cap and resolves its hardware encoder locally.
A refused start can try another node and then the API when the routing policy
allows it. A worker requirement with no available worker refuses the tune.
A running channel keeps its assignment when another viewer joins.

The owner sends signed batches of transport packets to the worker. Source
addresses and credentials stay on the owner. The worker runs FFmpeg and
keeps one rewind buffer for the channel on its transcode volume. The owner
checks viewer access and the requested rewind window, then relays playlists
and segments from that worker. Each executor enforces the configured scratch
budget across its own channels. The stream list combines the owner's usage
and the reported usage of each active worker once.

A worker that gets no input for 15 seconds releases the job. The owner sends a
failed batch again for that long, so short network trouble ends nothing. Losing
a worker for longer ends its running channels. Viewers can retune on another
eligible executor, with a fresh buffer. A replan carries the last epoch number
forward so a stale segment address cannot play a different timeline. See the
[worker protocol](worker-http-protocol.md#live-tv).

### Ownership

`internal/api/tv_live_coordinator.go` acquires a single PostgreSQL lease.
Every API process uses this gate, including one running alone. Redis is
optional for API mode and has no role in live ownership. An unavailable
Redis client cannot turn an API replica into an independent live server.

- The hub creates a unique owner ID on each process start. A conditional
  upsert acquires an absent or expired lease and renews only the caller's
  own lease. Database time determines expiry, 30 seconds from acquisition
  or renewal. Each process checks every five seconds, with a two second
  deadline.
- While live channels are off the lease rests, and no process holds or renews
  it. An administrator's request that needs one owner claims it for ten
  minutes. Turning live channels on starts it again.
- The owner serves from memory between renewals. Every request checks a
  local deadline of 20 seconds from the start of the last successful
  renewal, measured with the monotonic clock. A renewal that fails before
  then is tried again every second and stops nobody. At the deadline, or as
  soon as the lease names another server, the owner closes admission,
  cancels feeds and drains outstanding claims. A late reply cannot extend
  the local deadline.
- On shutdown the hub ends attached viewers with `server_stopping`, then
  releases its lease only after the feeds drain. The core closes the
  packager after the hub and drains history last. A process can delete
  only its own lease.

### Forwarding

A single server can omit `SILO_PEER_URL`. When several API processes use
the same database each one advertises its own direct HTTP or HTTPS origin
in `SILO_PEER_URL`. Use HTTPS on any network where other parties can
observe traffic. The hop carries credentials and stream grants. A load
balancer address cannot identify an owner. Every replica needs access to
the same source configuration, guide imports and installation secrets.

The follower reads the owner's origin from the lease and checks it with
`POST /api/internal/tv/control` before offering live channels. The hop
targets a specific owner ID. Its signature covers the method, request
target, timestamp, account and profile headers, client address and request
ID, plus the body for control requests. The owner signs the control
acknowledgement. Peers derive
the HMAC key from the installation's JWT signing secret with HKDF-SHA256
and the label `silo/live-tv/peer/v1`. The receiver accepts timestamps
within 30 seconds. The control route also delivers sign-out and profile
revocation notifications and answers account admission requests.

The regular viewer and admin access checks run before forwarding and
again at the owner. The owner takes the client address and request ID from
the signed hop, so both servers record the same client under one request ID.
Only the first server charges the request against the caller's rate limit.
The owner handles live session requests, admin source
and guide jobs, stream lists and stops through the same API routes as a
local request. HLS playlists, segment ranges and HEAD requests use the
same direct hop. The owner checks the grant and viewer on each fetch
before serving bytes. A replica never forwards a forwarded request or
follows a redirect. Media stays off the event bus.

### Shared account limits

Live playback and library playback share an account's stream and transcode
limits. Each configured API server registers its process ID and origin in
`tv_live_peers` before it plays anything live and renews its registration
with the lease check. Registrations expire after 30 seconds and backups omit
them. While the lease rests nobody registers, and each server counts its own
library streams alone.

For an admission, `internal/api/tv_live_admission.go` takes a PostgreSQL
advisory transaction lock for the account. The caller asks each other
registered server for that account's current live charges and library
reservations through the signed control route. A library reservation
carries only a session ID and two flags. This lets the caller count a
session reconstructed on several servers once, and omit the one it is
replacing. The database holds no record of these sessions.

The caller adds the remote charges to its local counts and releases the
lock after its local decision is visible. No request waits on a peer
while holding the playback manager mutex. Admission uses a separate pool
of at most four connections per configured process so a waiting decision
leaves ordinary queries free to resolve limits. The wait for the lock
and peer replies has one two second deadline. If a registered peer cannot
answer, live starts fail until the peer recovers or its registration expires.
Library playback goes on, admitted on this server's own count, so an account
can pass its limit across servers for that long. A single API server without a
peer address uses local admission.

### Failure cases

- With no usable peer address, a follower omits live channels from its
  lineup and capabilities and logs the configuration problem. An owner
  without a peer address can serve only its own requests.
- A live TV component that fails to start stops live channels on that server
  alone. Its library playback and its administration of sources and guides go
  on. With peers, it leaves the lease to a server that can play. See
  [Ownership and shutdown](tv-live-contract.md#ownership-and-shutdown).
- If the peer or database cannot be reached, a live request that needs
  coordination returns `503 dependency_unavailable` with `Retry-After: 1`.
  A follower cannot take a lease merely because it lost contact with the
  owner. When the owner crashes, expiry permits a surviving API process to
  acquire the lease on its next check. The player must retune. The old
  server's sessions end. Workers expire jobs when the owner stops feeding them.
- PostgreSQL must provide a single writable primary. A hard process stall
  can delay cancellation of an already open upstream connection until the
  process runs again. The local deadline prevents it serving stale work.

## Guide data

A guide source is an XMLTV document the operator supplies, fetched by this
server over a guarded transport or read from a read-only mount (containment and
symlinks are checked when the file is opened). Guide data and logos are never
fetched through a Silo-operated service.

- **Parser limits.** Plain XML or gzip (`.xml.gz`) from a file or URL,
  detected from the content regardless of suffix, including an HTTP gzip
  response around a gzip file. Up to two gzip layers in all, 64 MiB per
  compressed layer, 512 MiB for the expanded XML, 5 minutes, 32 levels of
  nesting, 50,000 channels, 1,000,000 programs, and a per-token byte cap.
  The parser refuses DTDs with declarations and never fetches an external
  `DOCTYPE` identifier.
- **One guide source per channel.** Mapping tries the administrator's override,
  the channel's guide id, then a name that exactly one guide channel has
  (`livetv.MatchGuide`).
- **Publication.** A channel holds at most 500 programs in a rolling day. The
  publisher locks the guide generation and channel rows, compares schedules
  and skips unchanged writes. It batches up to 50 channels or 2,000 input
  programs, keeping a larger single schedule together. It stores nothing for
  [time without a listing](tv-live-contract.md#time-without-a-listing).
- **Refresh.** The configured interval belongs to each source. Publication
  can hold a shrinking or expired guide for administrator review. See
  [source refresh](../tv-api.md#administration) for holds and overrides.

## Playlist sources

An administrator adds an extended M3U playlist in the web admin by URL
or by file name relative to the server import directory.

- An `#EXTINF` entry can supply a stable `channel-id`. Otherwise the
  parser derives the key from the stream, retaining the parent directory
  of a generic file name. The refresh reconciles older keys against saved
  stream addresses before checking which stations disappeared.
- A document may contain up to 200,000 entries within 64 MiB and 16 KiB
  per line. Stored video files listed beside the channels are skipped and
  count toward neither, up to 1 GiB in all. Exceeding a bound fails the
  document and preserves the lineup.
- New channels are off by default. The administrator can enable all new
  channels or follow named groups. A change of address queues a refresh
  for an enabled source. Stored locators from the previous configuration
  cannot start a new stream.

- Viewers browse the channels by the source's groups (`listTVGroups`, and
  `group` on the channel list, the guide and On Now). A group is a facet of
  the profile's own lineup, computed from the channels it lists, never a
  collection and never access: a channel the profile may not see is in no
  group name and no count. The same name from two sources is one group.
- Reordering entries with stable keys keeps each channel's id,
  favorites and guide mapping. A changed `channel-id` is a new channel; the old
  one is marked absent. A child profile's grant never transfers to a new
  channel.

## Activity

`GET /api/v2/admin/tv/streams` lists live sessions and ingests, and the admin
Activity page merges it with playback sessions. `apiv2.AdminPlaybackSession`
does not carry live sessions: it requires a media file. A scheduled-channel
play is an ordinary playback session. It appears there and in
`apiv2.AdminPlaybackHistoryEntry` with `origin: "tv"`; both carry `origin`,
always `library` or `tv`, and a play stored without one reads as `library`.
Live sessions have their own history in Insights. They leave library
progress, Continue Watching and scrobbles alone.

## Jellyfin compatibility

None. `internal/jellycompat/handlers_auth.go` keeps `EnableLiveTvAccess` and
`EnableLiveTvManagement` false, and [the jellycompat API](../jellycompat-api.md)
continues to say that the compatibility surface has no Live TV.

## Clients

The web, Apple, Android and Roku apps read the profile's capabilities before
displaying Live TV. Each has On Now, the guide and a channel player.
Administrators configure channel and guide sources in the web admin alone.
A client that plays scheduled channels also needs the [live session
protocol](../tv-api.md#live-channels) to play a tuner or playlist channel.

## Metrics and logs

[TV channel metrics](observability.md#tv-channels) cover tune outcomes
and live history writes. Channel and source names stay out of labels.

Logs follow [observability](observability.md): the context variants, snake-case
keys, a static message and a `component`. `tv` and `livetv` join the canonical
component list. Standard keys are `tv_channel_id`, `tv_source_id`,
`tv_ingest_id`, `tv_session_id`, `tv_owner` and `tv_epoch`. A log line names a
source by id, never by address. Lines that matter to an operator: an ingest
start and end with its reason, each reconnect, a packager restart, a refused
claim, a self-stop, a forward that failed, and a guide sync result with counts.

## Translations

Interface text is in the `silo-translations` catalog (`catalog/en.arb`), as
[i18n](i18n.md) requires. Web admin text is under `web.admin.tv.*`, other web
text under `web.tv.*`, and text all clients share under `tv.*`. Each key has a
description and `x-platforms` where only some clients show it.

Channel names, callsigns, program titles and descriptions come from the
library or the configured source. The web client ships its Home row label
with the initial catalog and loads admin messages on the admin routes.

## Generated contracts

A change to a TV operation or setting regenerates, in the same commit:

| Artifact | Command | Check |
| --- | --- | --- |
| `contracts/api/v2/openapi.json` | `make apiv2-openapi` | `make verify-apiv2-openapi` |
| `contracts/api/v2/fixtures/` | `make apiv2-fixtures` | `make verify-apiv2-fixtures` |
| `contracts/api/v2/route-inventory.json` | `make route-inventory` | `make verify-route-inventory` |
| Web contract types | `make apiv2-web-types` | `make verify-apiv2-web-types` |
| Settings bindings (manifest keys) | `make settings-bindings` | `make verify-settings-bindings-all` |
| Playback protocol fixtures (the start body's `origin`) | `make playback-fixtures` | `make verify-playback-fixtures` |

`make verify-apiv2-contract` compares the OpenAPI document with the base
branch. The TV operations are additions. The feature also adds required
members to existing admin answers (`conditional_live_streams` on accounts, access groups and
policy defaults, `reserved_live_streams` on accounts, `origin` on sessions and playback history), and
each of those has its entry in `contracts/api/v2/breaking-approvals.json`.
`make apiv2-fixtures-sync` copies the fixtures to the client checkouts, which
test against them. The internal peer control route is outside the public `/api/v2` contract.

## Test strategy

Tests follow [Decide what to test](../../CONTRIBUTING.md#decide-what-to-test):
authority, data integrity, public contract, failure handling and logic with
real edge cases.

- **Schedule generator**: table tests on the pure function: determinism for a
  seed, a rule edit keeping the slot on air, a file removed mid-window, the
  position math at a slot boundary.
- **Access**: one case per rule in [Access](#access), in `internal/tv`, plus one
  wiring test that a child profile's guide is empty without a grant.
- **Contract**: the `/api/v2` shapes and problem codes through the generated
  fixtures.
- **Database**: tests that need Postgres are named in
  `scripts/ci/db-contracts.txt`: a large source's channels paged and
  switched (`TestSourceChannelsArePagedFilteredAndSwitchedDB`), the
  cascade from a deleted file to its slots, table classification
  (`TestEveryTableIsClassifiedDB`).
- **Ownership** uses two HTTP listeners sharing PostgreSQL in
  `TestLiveTVAcrossReplicasDB`. `TestLiveTVLeaseLossStopsIngestDB` checks
  a failed renewal, the local deadline, an unexpired lease and a fresh claim
  after expiry. `TestASlowLeaseWriteStopsNobodyDB` stalls the database under
  a viewer.
- **Failing sources** play through the complete listener in
  `TestStartsFollowTheirSourceThroughTheRouterDB` and
  `TestSurfingAOneStreamSourceThroughTheRouterDB`.
- **Model checks** cover slot accounting and switching when the previous
  ingest must release its slot first, and ownership of the lease.
- **Parsers**: XMLTV and playlist limits, one case per limit.
- **Guard**: a redirect to a private address, a child playlist on another
  host, a tuner source reaching outside its origin.
- **Redaction**: a grant never reaches a log through a matched or an unmatched
  route.

### Fixtures

- **Source fixture**, `internal/livetv/tunerfixture`: one HTTP server that
  stands in for a network tuner and for a playlist with its guide file. It
  enforces its tuner count the way a device does, and can hold an answer back,
  refuse, drop a stream or stall. FFmpeg makes every channel on demand: a test
  pattern with the channel's number and a running clock, so a capture shows
  which channel it is and how far behind live a player is.
- **Standalone**, `cmd/tv-tuner-fixture`: the same server as a binary for
  sandboxes and client testing. Its [README](../../cmd/tv-tuner-fixture/README.md)
  lists the stream profiles. The test pattern carries no captions; the `file`
  profile loops a recording, which can.
- **Real FFmpeg**, once per behavior: one test packages the emulator's
  interlaced stream and checks that the output is progressive H.264 with a
  keyframe at each segment start.
- **Guide and playlist documents**: small XMLTV and playlist files under
  `testdata/`, plus generated ones at each parser limit.

### Sandbox verification

Test scheduled playback with a seeded library. Exercise the [failure cases](#failure-cases)
with two API processes sharing PostgreSQL, including an owner restart and
loss of database connectivity. Tune one channel through both processes
and verify that only one upstream connection opens. Size transcode capacity
with representative interlaced broadcast input.

## Invariants

- A scheduled channel plays with no live package, no Redis and no outbound
  connection.
- Only `internal/livetv/ingest` connects to a source, and FFmpeg is never given
  an upstream address.
- One process holds a channel's ingest. A claim never replaces another owner's
  live claim, and no replica deletes another owner's claim.
- The lease holder checks the source's limit and acquires a claim before
  opening any upstream connection.
- An owner that has not renewed its lease in time stops admission and
  releases its feeds before another server can take the lease.
- A forwarded request runs locally or is refused. Only a live session start opens an ingest.
- Every playlist and segment request is authorized again; a grant alone admits
  nothing.
- No upstream address or credential reaches a log, metric, problem or
  diagnostics bundle.
- The viewer API never exposes a lineup that is not a profile's projection.

## Playback limits

One shared rendition serves a channel, or two when some of its viewers get its
HEVC as it came. Copying an entire MPEG-2 broadcast
multiplex would use about 4.36 GB per half hour and requires device codec
support. The common MPEG-2 tuner path transcodes to H.264. AC-4
broadcast inputs remain unsupported. Measure CPU and scratch usage on the
intended deployment before raising source or account limits.
