# Playback API

`/api/v2/playback` is the native playback contract. Protocol version 3 decides
the route ([playback protocol v3](architecture/playback-protocol-v3.md)); this
document covers the envelope around it: the installation check, sequenced
progress and stop, delivery, and revocation. Every operation requires an
authenticated account and an active profile. Validation failures are `422`; an
unavailable store is `503`.

## Operations

| Operation | Method and path | Success |
| --- | --- | --- |
| `getPlaybackCapabilities` | GET `/api/v2/playback/capabilities` | 200 capability state |
| `syncRemotePlayback` | POST `/api/v2/playback/remote/sync` | 200 device snapshot |
| `requestRemotePlayback` | POST `/api/v2/playback/remote/operations` | 200 operation snapshot |
| `respondRemotePlayback` | POST `/api/v2/playback/remote/responses` | 200 acknowledgement snapshot |
| `startPlayback` | POST `/api/v2/playback/start` | 201 v3 decision |
| `updatePlaybackProgress` | POST `/api/v2/playback/{session_id}/progress` | 200 mutation receipt |
| `stopPlayback` | DELETE `/api/v2/playback/{session_id}` | 200 mutation receipt |
| `replanPlayback` | POST `/api/v2/playback/{session_id}/replan` | 200 v3 decision |
| `reportPlaybackRouteEvent` | POST `/api/v2/playback/route-events` | 202 `{event_id, outcome: "accepted"}` |
| `getPlaybackBandwidthProbe` | GET `/api/v2/playback/bandwidth-probe` | 200 random bytes, or 307 to a proxy |
| `reportPlaybackBandwidthProbe` | POST `/api/v2/playback/bandwidth-probe/results` | 204 |
| `getPlaybackConnection` | GET `/api/v2/playback/connection` | 200 connection state |
| `resetPlaybackLearnedLimit` | DELETE `/api/v2/playback/connection/learned-limit` | 204 |

## Capabilities

The response is `{installation_id, revision, state, allowed, protocol_versions,
features, deliveries}` with `Cache-Control: private, no-cache` and an `ETag`; clients may use `If-None-Match` and receive `304 Not Modified` when unchanged. `state` is `available`
and `allowed` is `true`; a server without playback wired answers
`not_configured` with `allowed: false`. `installation_id` is the persisted
server instance UUID that diagnostics also report. `protocol_versions` is
`[3]`. `features` is the v3 server feature set plus `sequenced_progress_v1`,
`fixed_media_file_v1`, `marker_segments_v1`, `trickplay_v1`,
`bandwidth_probe_v1`, `connection_speed_v1` and `parallel_bandwidth_probe_v1`.
The v3 features `explicit_codec_lists_v1` and `codec_managed_dynamic_range_v1`
indicate support for authoritative per-delivery codec lists and codec-specific
presentation claims on original files. With `h264_8bit_only_v1`, a web
delivery can exclude High 10 copies while another plays them. The start and
replan requests keep their existing shape. See [delivery capabilities](architecture/playback-protocol-v3.md#4-deliveries).

With `connection_speed_v1` the
response adds `bandwidth_probe_url`, the media-path probe below, on the origin
the request arrived on, with `X-Forwarded-Proto` and `X-Forwarded-Host`
counted only from a trusted proxy. A reverse proxy that rewrites `Host` to a
bare IP address and names no single client host in `X-Forwarded-Host` as a
trusted proxy leaves only the address it dialed; then the URL is on
`server.public_url` when one is configured. When the origin
is the server's local-network origin (a local route), clients send the probe with the saved server's credentials and trust,
as they do for any request to that server. The response also adds the speed
test schedule:
`bandwidth_probe_automatic` (the `playback.bandwidth_probe_automatic` server
setting), `bandwidth_probe_max_age_seconds` (from
`playback.bandwidth_probe_max_age_days`) and, when the server has video
bitrates to go on, `bandwidth_probe_target_kbps`. The target is
`max(ceil(P × 5 / 4), 100)`, at most 1,000,000, where `P` is the lower of the
administrator bitrate cap for the caller's network, when one applies, and the
99.9th percentile of the video bitrates in the libraries the profile can play.
The [buffering-quality design](design/2026-10-17-buffering-quality.md#connection-speed-test)
defines how clients test with them. When the room service and
authenticated room socket are configured, it also includes
`watch_party_source_fallback_v1` and `watch_party_coordinator_v1`.
The coordinator capability covers shared room
membership, command-aware readiness, and ready/buffering/syncing member status.
`deliveries` lists `original_http`, `server_remux_progressive`,
`server_remux_hls` and, when transcoding is enabled, `server_transcode_hls`.
`revision` is a digest of the rest.

## Remote devices

A server with the shared playback store in PostgreSQL and stream revocation
markers in Redis advertises `remote_devices_v1`, `remote_sample_time_v1`,
`playback_move_v1`, `playback_group_v1` and `playback_launch_v1` in the
playback capability response for eligible viewers. Check for these features
before polling. The existing local Remote protocol still controls a single
TV independently. Remote is always on with no off switch; a server without
Redis does not advertise these features. With Redis, the server counts
account stream and transcode limits in the database across API nodes.

During a rolling update from a build where Remote was off, simultaneous
starts can exceed an account's stream limit until every API node is
updated. Until then, an older node that handles a stop during a move or for
a follower can also record a separate watch history entry or report a stop
to a watch provider while the viewing continues.

The directory belongs to one signed in account and one verified profile.
Each device uses its own ordinary login, bearer credential and profile
headers. API keys, impersonation, temporary playback sessions, sessions
opened by another app, and demo visitors cannot participate. A controller
does not consume a stream. Only native online movie and episode attempts
with a server resume timeline, and [TV channels](#tv-channels), can move. Keep
Watch Party, offline playback, and multipart timelines out of this directory.

### Presence and delivery

Send `name`, `platform` and, while playing, `session_id` and the current
original file position in seconds to `syncRemotePlayback`. Include the pause
state and chosen track identities, including `subtitles_off` for an explicit
choice. The server checks the login and resolves the content and file from
the active v3 session. Omit playback fields while idle.

The snapshot contains `self_id`, `revision`, `server_ms`, live devices,
saved groups, the caller's operations and commands addressed to this login.
A device ID is opaque and specific to this profile. Never send playback
URLs, bearer tokens or login IDs between devices. A saved group remembers
device IDs across temporary absences. A device disappears from the live
list after 45 seconds without a report.

While the app is visible, including Picture in Picture, send the last
revision with `wait_ms` up to 15000. Keep one wait per login and profile.
Each API node returns the current snapshot immediately for overlapping
waits from the same login. Only accept new playback in the foreground.
Interrupt the wait to report a player change. Refresh after an operation or
response, ignore older snapshots and stop polling on sign out or profile
change. Use bounded backoff on transport errors. The server only exposes
committed revisions and uses the database clock for deadlines.

With `remote_sample_time_v1`, send `sampled_at_ms` with every `position`, in a
sync and in a response. It is the moment the position was read, in server time
estimated from `server_ms`. Without it a position counts from when the server
handles the request, so the delay of the network ends up in the leader's
timeline. A time more than five seconds old, or in the future, is limited to
that range. A repeated response keeps its original value.

### Moving and sharing playback

Send a fresh UUID in `id` to `requestRemotePlayback`. Include the selected
`source_id` and its current `session_id`. Retry the same request body on a
lost reply. A 200 response can still mean pending. Follow the matching
operation to completion or failure. A 409 means the selection changed or
an ID was reused with different inputs. Refresh on 404 or 409.

| Action | Inputs and effect |
| --- | --- |
| `launch` | Start a title on one idle target that only has the app open. Send `content_id`, `file_id`, and optionally `position`, `audio_track_id`, `subtitle_track_id` or `subtitles_off`. There is no source, so omit `source_id` and `session_id`. Requires `playback_launch_v1`. |
| `move` | One idle target. The source yields only after the target accepts. |
| `add` | One or more idle targets. The current player continues. Each new player needs a stream and any encoder its own plan requires. Screens start one by one as they accept. |
| `play`, `pause`, `seek` | Apply to the current group, also while other screens are joining it. Seek requires an absolute position, including zero. |
| `remove` | Name the participants to stop, including any still joining. One screen must keep playing. |
| `only` | Name the one participant to keep. |
| `stop_all` | Stop every participant and cancel screens still joining. Closing a controller does not stop playback. |
| `save_group`, `delete_group` | Save a name with `target_ids`, update by `group_id`, or delete by `group_id`. A member can be asleep. These actions need no player. |

A receiving device answers `respondRemotePlayback` with the exact
`command_id` and result. Deduplicate commands through reconnects. Check
`expires_at_ms` and the mounted session before acting. Retries must carry
the same response. Only the receiver can acknowledge its commands.

1. For an `offer`, check eligibility. A phone needs consent unless its
   viewer explicitly requested the pull. Report `ready` or `declined`. A
   phone reports `declined` only when its viewer says no. When it is busy or
   nobody answers in time, it reports `failed`.
2. On `yield` or `stop`, close the matching player with the normal v3 stop
   and its final sample. Wait for the durable stop before reporting `ended`.
3. On `start` or `restore`, use the command's new `playback_attempt_id`,
   exact file, `allow_alternate_versions=false`, explicit start position,
   pause and track choices. Report `started` only after presenting the
   matching player. Stop any failed attempt before reporting `failed`.
   A confirmed failed move can restore the original screen with a fresh
   attempt. A missing acknowledgement alone never starts another copy.
4. Apply shared transport commands at `execute_at_ms` and report `applied`.
   Followers use the leader's projected file position to correct drift.
   Each output keeps its own playback and admin lifecycle. The leader
   writes profile progress and the final stop closes the shared history.

Every command names the device whose viewer asked for it in `requested_by` and
`requested_by_name`. That ID stays the same until the device signs out. It is not
the device's ID in the roster, which changes when the app was closed for a while. A
phone can offer to always or never allow that device, and must keep the choice on the
phone. Always answers `ready` at once, but only while the phone could play.
Never answers `declined`. Both are missing from commands nobody asked for, such
as a change to the next episode.

A `launch` gets an `offer` and then a `start` with no other screen to match. The
target plays the exact file or fails with `version_unsupported`. A newer
`launch` from the same device replaces one that no target has answered. The
request gets a 409 if the target already plays something, or if the file is an
extra, comes in several parts or belongs to another title.

A phone has 30 seconds to answer an offer and a TV has 8. Starts and
restores get 90 seconds. Other commands expire after 15 seconds. Read the
actual deadline from `expires_at_ms`. The account stream check covers every
selected screen before inviting and each screen again as it accepts. A
failed capacity check reports `stream_limit_reached`.

Several `add` and `remove` operations can be pending in one group. A 409
means a named device is still busy with another change. Send it again once
that change settles. `move` and `only` need the group to have none pending.

A TV that sends `direct_start` in `features` with every sync gets no offer
for an `add`. Its first command is the `start`, and it answers `declined` if
it cannot play now. Phones always get the offer.

Follow the device the snapshot marks as `leader`. A device can become leader
or follower with any snapshot. The server prefers a TV, because a phone can
change its speed by amounts nobody hears and most TVs cannot. A TV takes over
from a phone once it plays the same title within two seconds of it, so report
the real position after every correction.

A `remove` or `stop_all` can arrive while a screen is still starting. If the
screen has not taken its stream, its `start` disappears and it must not play.
If it has, the `start` is replaced by a `stop` for the session it just
created. It stops that player and answers `ended`, even though it never
answered `started`, or `failed` if its player never opened. A late `started`
gets a 404. Sync and follow the snapshot.

A screen that has not answered its `stop` does not hold up shared controls or
Stop Everywhere for the others.

A screen that misses a shared control loses the lead to one that carried it
out. If a `move` is pending, its destination carries out the controls the
source had not answered yet.

Once a screen has a `yield` or `stop`, its reports for that session no longer
change the snapshot, so a pause on the way out does not reach the others.

A group holds 16 screens, including those still joining.

An `add` completes when at least one screen starts. `skipped` names the
screens that declined, did not answer or failed. A `move` that does not
reach its destination names it there too. When none starts, `reason`
`version_unsupported` means a screen cannot play the version the source plays.
All screens play the same version, so tell the viewer to pick another one.
`declined` means the viewer of a phone said no. A TV that declines because it
is busy counts as `failed`.

A shared control completes when at least one screen carries it out. A newer seek replaces an unanswered seek,
and a newer Play or Pause replaces an unanswered Play or Pause. The two
kinds wait for each other, so a screen has one command at a time.

Until a screen answers a shared control, the snapshot shows it where the
control puts it. A follower that acts first must not be corrected to what
the leader did before.

Between two reports the server moves a screen that is not paused on as if it
played. It cannot see that a leader still loads after a seek, so clients keep
to these rules to start together. Two reports agree if their positions, each
minus the time it was read, are within 50 ms.

- A leader that loads, with or without a picture, reports its real position
  at least every 500 ms. It never sends two different reports that agree
  within 200 ms, and repeats the first one instead.
- A follower takes a leader for playing once two different reports agree that
  are at least 200 ms apart, or after one second without a new one. The
  position the server planned for the control does not count as a report.

A waiting sync returns once a screen is half a second or more away from where
the last snapshot put it, also when several small steps add up to that.

If the destination of a move goes away before it takes the stream, the
source gets a `restore`. A destination that took the stream may still be
playing, so the server never starts a second copy.

### Changing episode in a group

A group stays together when one of its screens starts another episode of the
same series, by autoplay or Next. That screen becomes the leader. Screens
that reach the same episode by themselves within 20 seconds stay in the
group. The others get a command with `operation_action` `next`:

1. A `yield` for the episode they still play. `execute_at_ms` is half a
   second ahead, or four seconds near the end of an episode so autoplay can
   finish first. If the screen advances by itself, the command disappears.
2. A `restore` with the new file and position. Pressing Next again replaces
   it with another `restore` under the same `operation_id`. Accept each one
   until the operation has no more commands.

While screens are on different episodes, do not correct drift. Starting an
unrelated title leaves the group.

A screen stays in its group when a quality change plays another version of
the same title. Compare `file_id` before correcting drift, because versions
can have different timelines. A screen whose player restarts on the same
title within 20 seconds returns as a follower.

### TV channels

`remote_channels_v1` adds scheduled and live channels to the directory. The
server lists it with `remote_devices_v1` when TV is on and the profile can see
at least one channel. Send none of the fields or values below to a server
without it. Where this section differs from the ones above, these rules apply.

A device that can play channels from commands lists `channels` in `features`
with every sync. In the snapshot, it has `channels: true`. A device that does
not list `channels` is never a target for a channel, and sees a screen on a
channel as idle, without `group_id` or `leader`. Its requests to that screen
end the way a busy TV ends them.

**Viewing ID.** A viewing ID is a lowercase UUID for one channel on one screen,
kept across the programs of a scheduled channel and new after every channel
change. The app makes it when the viewer tunes on the device. When a command
starts the channel, the command's `playback_attempt_id` is the viewing ID. It
is the `session_id` in syncs, requests, commands and replies. It is not the ID
of the library or live session behind the picture.

**Sync.** While a channel plays, send `session_id`, `channel_id` and `paused`,
and list `channels` in `features`. Leave out `content_id`, `position`,
`sampled_at_ms` and the tracks. With `channel_id`, a non-empty or non-zero
value in any of them gets a 422, and so does omitting `channels`. Report a
viewing once its picture shows, until the server has answered the stop of its
session. Report none after that, or when the app goes to the background. In the
snapshot, such a device has `session_id`, `channel_id`, `channel_name`,
`paused` and, if the channel has one, `channel_number`, with `position` 0 and
no `content_id` or `file_id`.

**Requests.** `launch` takes `channel_id` instead of `content_id` and
`file_id`, without a position or tracks. `move`, `add`, `remove`, `only`,
`stop_all`, `play` and `pause` work as they do for a title. `seek` gets a 422.
A sync or a request gets a 404 if the profile cannot see the `channel_id` it
carries. Other requests do not check channel visibility again; a receiving
screen tunes the channel itself and is refused there. A request gets a 409 if
a target does not list `channels`. `tune`, with `source_id`, `session_id` and
`channel_id`, changes the channel on every screen of a group.

**Commands.** Each carries `channel_id`. Answer them as for a title, except:

- Answer `start` and `restore` with `started` once the picture shows, using the
  viewing ID as `session_id`. A channel always opens playing. A `pause` follows
  if its group is paused.
- `yield` and `stop` can name a viewing that is still opening. Cancel it and
  release its session. Report `ended` once the server has answered the stop, or
  once the opening is canceled and its session released.
- On `play`, a screen in a group goes live. A screen alone resumes.
- `failed` can carry `reason` set to `stream_limit_reached` or
  `channel_unavailable`, which the operation then reports.
- Every `stop` expires after 15 seconds, even for a viewing still opening.

**Lost replies.** Replies drive every step. Once a command has expired, the
server uses the screen's latest sync. After a `yield` or `stop`, no viewing
counts as `ended`, but only if the sync's `revision` is from a snapshot that
carried the command, so send the last `revision` with every sync. After a
`start` or `restore`, the viewing ID and `channel_id` from the command count
as `started`. A screen that reports no viewing after its `start` gets a `stop`
for that viewing ID. Once that screen lets go, the source of a `move` is
restored. If that screen left the list or says nothing more, the source stays
off, because the channel may be playing out of reach.

Syncs can overtake each other. The one with the highest `revision` counts.
After the server accepts a reply for a channel, a sync with an earlier
`revision` that names another viewing, or none, is ignored.

**Changing channel.** A `tune` takes three steps, because a playlist can be
limited to one connection, which the rooms hold until they stop:

1. Every screen but the source gets a `stop`. One that does not confirm it in
   time leaves the group and is named in `skipped`.
2. The source gets a `tune` with its current `session_id`, the new `channel_id`
   and, as `playback_attempt_id`, the next viewing ID. It has 90 seconds to
   change channel as if its viewer had. Report `started` with the next viewing
   ID once the picture shows. Report `failed` with the old `session_id` if the
   screen went back to the old channel, or without `session_id` if it plays
   nothing.
3. The others get a `start` for the channel the source now plays, without an
   `offer`. One that cannot start, is gone or plays something else by then is
   named in `skipped`. Those that start return under a new `group_id`.

If the source went back to its old channel, so do the others, and the operation
fails with the source's `reason`. If it plays nothing, the operation fails and
every screen stays off. If the source's reply is lost, its latest sync decides.
An older viewing counts only if the sync's `revision` shows that the source had
the command. Otherwise, or if it reports no viewing, the source gets a `stop`.

A newer `tune` or `stop_all` takes over at any step; name the source and the
`session_id` it has in the snapshot. The older operation fails with
`cancelled`. Until the source has answered, a `remove` that names the source
stops it too and leaves the rooms off. An `only` that names the source lets it
change channel alone. Other requests get a 409 until then. Once the source has
answered, `play` and `pause` work, and the rest get a 409 until the other
screens have started. The group is missing from the snapshot until the first of
them is back. Watch the operation.

A source does not have to answer before it can get the next `tune` or a
`stop`. The unanswered `tune` disappears and needs no reply; a late reply gets
a 404. The new command names the same `session_id` as the one it replaces,
because the server does not know how far the source got. Accept the command if
its `session_id` is the viewing on the screen or the `session_id` the screen's
latest `tune` command carried. Cancel what is opening. For a `tune`, report
`failed` with the `session_id` of whatever the screen plays, even if that
viewing came from a replaced `tune`.

**Streams.** The server checks for a free stream before a `launch` or an `add`,
as an early warning. A `move` skips the check because its source stops first.
The start on the receiving screen enforces the limit. Nothing holds the stream
in between, so another viewer on a full account can take it.

**Groups.** Two screens play the same thing when they have the same
`channel_id`. Each plays at its own live point, without a shared position,
drift correction or episode change. Ignore `leader` for a channel. While
`group_id` is set, offer no rewind or skip; a playing screen goes live on its
own when it falls behind live. A viewer who changes channel on the screen
itself leaves the group.

## Bandwidth probe

`GET /api/v2/playback/bandwidth-probe?size=N` (feature `bandwidth_probe_v1`)
sends `N` random bytes, 1 to 1,000,000,000, default 1,000,000, as
`application/octet-stream` with `Cache-Control: no-store`. It needs an
authenticated account but no profile. Each server runs at most 4 probes at
once. On each server an account may run two of them and draw up to
2,000,000,000 bytes per 10 minutes; bytes a client does not read because it
closed the connection early are not counted. Beyond any limit the probe gets `429 rate_limited` with
`Retry-After`. The bytes are random so a compressing
proxy cannot inflate the result. A client times the transfer from its first
byte, may close the connection once it has timed enough, and sends the result
as `bandwidth_estimate_kbps` on start. Replans never carry it. Without a measurement a
browser has only `navigator.connection.downlink`, which Chromium caps at
10 Mbps, too low for Auto quality ever to send a 4K source as-is. Its bytes
count as viewer transfer egress, not playback, and are exempt from stream caps,
like the Jellyfin-compatible `/Playback/BitrateTest`.

A client may send `X-Silo-Device-Id` with the probe. A device the server holds a
direct enrollment for names itself so the probe is measured, and receipted, on
the path its media takes.

Without `media_path` the probe measures the path to the API server, and media
served from a remote node can take a different one. `media_path=true`, the form
`bandwidth_probe_url` advertises, measures the media path instead: the server
picks the egress that the direct-play routing policy would use for the
caller's network or provider path. When that is a proxy, the answer is `307` to
the proxy's `/stream/bandwidth-probe/{token}?size=N` with a two-minute token
valid only for probes on that proxy; another proxy answers `403`, and that
proxy answers `503` while it cannot confirm its own identity. The API does not
send probes to such a proxy, so a `503` is brief; ask the API for a new probe.
The proxy applies the same limits. When the API serves
direct play, it sends the bytes itself. When a proxy-only policy has no proxy
that serves probes, the answer is `503 dependency_unavailable`, never a
measurement of the API path.

### Parallel speed measurement

With `parallel_bandwidth_probe_v1`, Android can compare one connection with
four during a manual test. The initial GET still measures one connection.
The node serving the bytes confirms support with the response header
`Silo-Probe-Group: supported`. Without that header, use the single result.
This allows a server to route to an older proxy during an upgrade.

For the parallel phase, repeat the final GET on four connections with the
same fresh, canonical, nonzero UUID in `Silo-Probe-Group`. Use the selected
proxy URL directly when redirected. Keep the same authentication policy on
each GET. Each successful response echoes the UUID. A redirect, refusal or
missing echo on any member invalidates the comparison.

On each node, overlapping requests with the same account and UUID hold one
slot until the last request ends. The first reserves four equal shares, each
at most 250,000,000 bytes. If the ten minute window expires while a group
is active, each new member must fit the current byte allowance. Refunds for
unsent bytes and unused shares apply only to the window that reserved them.
A fifth request or a different size in an active group gets 429. The limits
above therefore allow at most 16 simultaneous downloads per node and eight
per account. Each download still counts towards actual egress.

Android requests up to 200 MB for each of the five transfers, with 3 seconds
for the baseline and 7 seconds for the parallel phase. Only the single
connection rate goes to the results endpoint and playback planner. The
combined rate is local to the client.

### Web scheduling

The web app reads the connection endpoint as soon as a profile is active, when
a tab hidden for a minute or more is shown again, after the browser reports a
new connection type, and when it comes back online, so a playback start in the
first seconds already sends the reading. A start sends a reading the server
kept only after this page has read it, never one left from an earlier visit. A
tab back from a shorter switch sends nothing unless the hide stopped a test it
owed, which it then resumes without reading again. A few seconds later it runs
the quick test only when no current reading proves the link (any reading does
when capabilities carry no target). It never runs one while the tab is hidden,
on Data Saver or cellular, on a phone or tablet whose browser does not report
the link type, while any media plays (theme music included) or a start loads,
or within a minute of a playback start; playback starting cancels a running
test. A `429` from any test holds automatic tests for its `Retry-After` (30
seconds when missing), across profile switches. **Test speed** runs the
accurate test, only while nothing plays or loads; it replaces a running
automatic test, and a second press joins the running one. Tabs share the
reading, and a Web Lock lets only one of them probe at a time. A tab holds a
shared lock while its media plays or a start loads, and releases it when the
player goes away; no tab probes while any tab holds it. A playback start is
also broadcast to the other tabs, so a probe already running in one of them
stops and discards its measurement. On a metered link (Data Saver or cellular)
it sends no cached measurement. Signing out discards the kept readings.

Every mutation body carries the `installation_id` the client read from
capabilities. A different value is `409 installation_changed`: refresh
capabilities and start a new attempt. There is no admission step and no
per-account enrollment.

## Watch library context

On `GET /api/v2/watch/{id}`, `library_id` accepts an episode when either the
episode or its series belongs to that library. The series must still pass the
viewer's access checks. A `library_id` that holds neither is ignored, as on the
catalog reads. The response includes every file the viewer may access,
even if the selected library has none of that episode's files;
`catalog.scope_versions_to_library` does not narrow watch responses.

## Watch artwork

`GET /api/v2/watch/{id}` includes optional `poster_url`, `poster_thumbhash`,
`backdrop_url`, and `backdrop_thumbhash` for system media controls. Movies
use their own artwork, episodes use their still as the poster and their
series' backdrop, and local extras use their own still as the poster when they
have one and otherwise inherit their parent's artwork. URLs use
the same resolver and `image_size` query as catalog item detail. Missing
artwork is omitted; clients can retain their catalog-detail fallback.

## Marker ranges

Watch detail includes `marker_segments` on each file version, including
versions nested in playback variants. Each entry is
`{kind, start_seconds, end_seconds}`, with kind `intro`, `credits`, `recap`, or
`preview`. The collection is ordered by source time and is empty when the file
has no markers. A kind may occur more than once: skip only the active range,
without spanning intervening content. Existing singular `intro`, `credits`,
`recap`, and `preview` fields remain for older clients.

Marker reads and watch detail can populate the selected file's markers after
authorization. A provider error leaves the available markers readable.
See [Marker API](markers-api.md) for reads, manual edits, and provenance.

## Seek previews

The `trickplay_v1` capability covers seek-preview manifests at
`GET /api/v2/watch/{id}/trickplay?file_id=`. Clients fetch the sheet URLs the
manifest returns and refresh the manifest after `expires_at`. Local storage
and S3 with a separate public or token-authenticated delivery endpoint return
signed `/api/v2/artwork/...` URLs; the server reads the storage API to avoid
external delivery lag. Standard S3 delivery returns direct presigned URLs.
See [trickplay](architecture/trickplay.md#serving) for access rules, sheet
geometry, and revision retention. Like `getWatchState`, the manifest read
accepts a request without `X-Profile-Id` only while no profile on the account
is PIN-protected or access-restricted; otherwise it answers `422
validation_failed` at `header.x-profile-id`.

## Watch Companion

The Watch Companion shows what a viewer needs while watching. It follows the
`understory.enabled` server setting, off by default and applied without a restart. The `/api/v2/watch/` reads and the recap request below
answer `503 dependency_unavailable` with `Retry-After` when the database cannot answer for a
passing reason, such as a lost connection or a timeout.

`GET /api/v2/capabilities/watch-companion` (`getWatchCompanionCapability`) is the
capability document of the profile's session: `state` is `available`, `disabled` while the
setting is off, or `not_configured` when the server cannot serve it.
`just_said` is `true` when `state` is `available`. `recaps` is `true` when `state` is
`available`, an AI text provider is set and working, and the session may ask for a recap (a
granted app may not). `ask` is `true` under the same conditions for a question; see "Ask" below.
`text_provider` says whether the server has a provider, for clients that disclose what recaps
and questions send: `none` (the settings were read and name no usable text provider: none is
selected, or the selected one lacks a model or endpoint, so no subtitle text is sent), `set`
(one is selected, including a ChatGPT account that is usage-paused, needs sign-in or is
plan-ineligible, so `recaps` and `ask` can be `false`) or `unknown` (the provider settings
could not be read; disclose as for `set`). The response carries a weak `ETag` and answers `304`
to `If-None-Match`.
A granted app may read it.

`GET /api/v2/watch/{id}/dialogue/lines?file_id=&at=&language=` (`getWatchDialogueLines`)
answers "Just said": the last three lines of the playing file's transcript that ended in the 30
seconds before the playhead `at` (seconds), oldest first, a line that repeats the one before
it shown once. A player replays a line by seeking to one second before its `start_seconds`.
`{id}` is the movie or episode playing, or its series. `file_id` must be a file the viewer may
play under `{id}`: a file the viewer's library access, quality ceiling or probe rejection
excludes, or one that belongs to another title, answers `404`, as does an `{id}` the viewer's
rating ceiling hides. The server answers before it reads or queues any transcript. The
read sends nothing to an AI provider, and a granted app may use it.

Watch Companion reads text subtitles. If a Matroska file has English subtitles only as pictures
(PGS) and the server has Tesseract (included in Silo's images), it reads them as English text.
Reading a file's subtitles for the first time answers `preparing`; pictures can take a minute or
more.

`language` is the BCP 47 tag of the active subtitle track. The server reads the first of
these with subtitles on the file that it can read: `language`, the profile's subtitle
language, or the file's recap language. Among those subtitles, the recap language is English,
else the title's original language, else the language that translates best.
`language` in the body names the one read, and `fallback` is `true` when it is not the viewer's
own first choice: the profile's language after an asked one with no subtitles, or the recap
language when neither has any. A client that shows the language, such as "From English
subtitles", reads it from `language` when `fallback` is `true`. The body is
`{state, lines, language, fallback}`:

| `state` | Meaning |
| --- | --- |
| `ready` | `lines` holds `{text, start_seconds, end_seconds}`, possibly none |
| `preparing` | The server is reading the file's subtitles; ask again soon. `lines` is empty |
| `failed` | The file's subtitles could not be read; the server tries again later. `lines` is empty |
| `no_subtitles` | The file has no subtitles in the language that the server can read. `lines` is empty |

A server whose build queue is full answers `503 dependency_unavailable` with `Retry-After`
when the transcript is missing. With `state` other than `available` in the capability the read
answers `409` (`capability_disabled` or `capability_not_configured`). A missing `file_id` or
`at`, or an `at` outside 0 to 1000000, or a `language` that is not a BCP 47 tag, answers
`422`.

`GET /api/v2/watch/{id}/companion?file_id=&title_page=&open=&at=&app_language=&original=` (`getWatchCompanion`) reads the viewer's
recaps for the playing file, as stored for the viewer's own sources. It sends nothing to an AI
provider and starts nothing. `{id}` and `file_id` follow the access rule of `just_said`: a title
or file the viewer may not play answers `404` before anything is read. Without `file_id`, or
with `title_page=true`, it is the title page's read; see "Title Page" below. The body is
`{target, chip_hidden, earlier_available, previously, last_season, so_far}`. `chip_hidden` is `true` when
the viewer finished the previous episode in the last 12 hours. `earlier_available` is `true` when
an episode before "Previously on" has a stored digest or a synopsis to show. `previously` covers
the nearest six earlier episodes of the playing season, and `last_season` the closing episodes
of the nearest earlier season on a season's first episode. Each section is
`{state, reason, retry_after_seconds, language, bullets, range}`; `last_season` carries
`bullets` only with `open=last_season`. `so_far` is present only when the request names `at`
(or, on the title page, when the resume point allows it); see "So Far" and "Title Page" below.
A ready section carries `translation` when the recap is in another language than the viewer's
app language; see "Translation" below.

| `state` | Meaning |
| --- | --- |
| `not_started` | Nothing is stored for the viewer's sources and none is being written |
| `preparing` | A recap is being written; ask again soon |
| `ready` | `bullets` holds four to six `{text, episode, line}`; `line` is absent for a bullet that rests on an episode synopsis |
| `empty` | The playing file has no earlier episode to recap, or on `so_far` has no subtitles the server can read. `reason` is `nothing_earlier`, `not_an_episode`, `not_a_premiere` or `no_subtitles` |
| `failed` | The last attempt failed; the server tries again after `retry_after_seconds` |
| `off` | The library is disabled or not opted in, no AI provider is set, or the selected ChatGPT account is usage-paused, needs sign-in or is plan-ineligible |

`GET /api/v2/watch/{id}/companion/earlier?file_id=&cursor=&limit=&recapped=&app_language=&original=` (`listWatchCompanionEarlier`)
lists the episodes of the playing season before the six "Previously on" shows, newest first,
at most `limit` (1 to 6, default 6) per page. Each item is `{episode, events, synopsis}`: the
events of a stored digest whose subtitles still match the file, else the episode's synopsis. An
episode the viewer has no file to play, and one with neither, is left out. A library that is off
returns no items. The cursor is bound to the viewer, title, file and language. The read sends
nothing to an AI provider.

With `recapped=true`, it lists the episodes "Previously on" covers instead, so a client can show
each episode's stored events. Each `episode` carries its `title`. Events written in another
language than the viewer's app language carry `translation` `{state, language}`, and `app_language`
and `original=true` work as they do on `getWatchCompanion`; see "Translation" below.

`POST /api/v2/watch/{id}/companion/recaps` (`requestWatchCompanionRecap`) asks for a recap. The
body is `{file_id, kind, episode_id, playback_attempt_id, at_seconds, app_language}` with `kind`
`previously`, `last_season`, `so_far` or `episode`; `at_seconds` is for `so_far` only,
`episode_id` is for `episode` only (see "Translation" below), and `app_language`
is the interface language the client shows (see "Translation" below).
A player's request carries `playback_attempt_id`, which must be the viewer's own live playback
attempt at `file_id`, one that has reported progress; any other answers `422` at
`body.playback_attempt_id`, and a missing `file_id` answers `422` at `body.file_id` with code
`required`. A request with no `playback_attempt_id` is the title page's; see "Title Page" below.
The request answers
`200` with the section when it is `ready`, `empty` or `failed`, and spends nothing. Otherwise it starts one and answers `202` with `state` `preparing` and
`Retry-After`; a client asks again with `getWatchCompanion`. A failed recap waits 15 minutes
before another is written. A request counts against a per-account limit of 5 a second and 30 a
minute, a stored match too; beyond it the answer is `429` with `Retry-After`. A server that
holds eight waiting recaps, or whose subtitle queue is full, answers `503 dependency_unavailable`
with `Retry-After`. A library that is disabled or not opted in answers `409 capability_disabled`,
and no AI provider, or a selected ChatGPT account that is usage-paused, needs sign-in or is
plan-ineligible, `409 capability_not_configured`. A granted app answers `403` before any work.
The recap stops, with nothing more sent, when the library is turned off, the provider is
removed or a source file goes away while it is written.

### So Far

"So far" recaps what happened in the playing file up to a pause: two to five events, each
resting on a subtitle line. It works on movies and episodes, and on the file playing, so a film
split across files gets the part playing. The server writes it only for a request that asks
(`kind` `so_far`), never ahead of a pause, and a request spends nothing when the point is stored.

The point is the position rounded down to 30 seconds and, when the file's duration is known,
to the duration rounded down to 30 seconds. Everyone who plays the file shares the stored
point. One call reads every line that ended by the point, with the intro recap and preview
spans cut, the last 80000 characters of them. A point before two minutes is refused with `422`
at `body.at_seconds` (a read: `query.at`) with code `out_of_range`.

`POST` with `kind` `so_far` needs `at_seconds`, the paused position in seconds. It must lie
within 30 seconds of the last progress report the attempt accepted, before or after it. Another
position answers `422` at `body.at_seconds` with code `invalid`, and a missing one with code
`required`; both answer before anything is claimed, queued or sent. The answer is a `so_far`
section as described below: `202` with `state` `preparing` while the point is written (its
events come with a later read), else `200`.

`GET .../companion` with `at` (seconds, whole or with up to three decimals) adds `so_far`:
`{state, reason, retry_after_seconds, language, up_to_seconds, exact, events}`. `state` is the state
of the point asked for, with the values of the table above. `events` holds `{text, line}`
with `line` `{text, start_seconds}`. When that point is stored, `events` shows it, `up_to_seconds`
is the point and `exact` is `true`. Otherwise the nearest earlier stored point of the same file
and language, written from the file's current subtitles, stands in: `up_to_seconds` is that
earlier point, `exact` is `false`, and `state` stays the state of the point asked for
(`preparing`, `not_started` or `failed`). When the playing file has no subtitles the server can read,
including image-only files, `state` is `empty` with `reason` `no_subtitles`, and `POST` answers
`200` without starting a recap or cooldown. Temporary read failures on listed text subtitles still
follow the normal failure path. With nothing stored for the file, or when `state` is `empty`,
`events`, `up_to_seconds` and `exact` are absent.

### Title Page

A title page opens no playback attempt, so its requests name no position. The server takes the
resume point for the acting profile, the way Play does. A request may name the version the page
will play with `file_id`; without one the server takes the version Play starts.

`GET .../companion` without `file_id`, or with `title_page=true`, answers for one file under
`{id}`, which is a movie, an episode or a series, and returns it as `target`: `{content_id,
file_id, resume_seconds, catch_up_suggested}`. `catch_up_suggested` is `true` when the profile
started the title and has not watched it for three days, so the page may offer the recap; for an
episode, a play of any episode in its season or the season before counts. When the request is for an
episode itself, `catch_up_suggested` is `true` only if the profile stopped partway through that
episode, or finished the episode shown just before it and has not finished this one. Otherwise it is
`false`, so an episode ahead of the viewer does not suggest a recap of unseen events. `content_id` is the movie or episode Play starts: for a series, the
episode its Play button opens (the newest one the profile has in progress, else the first it has
not finished, else the first). `file_id` is the `file_id` the request names, else the version the
web player starts: the one the profile last played while it is still listed, else the default
file of the recommended edition. `resume_seconds` is the profile's resume point in `content_id`,
0 with none. It is also 0 when the file is one of several parts of a movie or episode, whose resume
point is saved on the whole title (see
[multipart progress](architecture/multipart-progress.md)), and for every version, a whole file
included, while the saved point names a place inside a part, as it can once a scan has left one
file. The sections are those of that file.
`so_far` is present when the resume point, rounded down to 30 seconds and to the file's duration,
is at least two minutes in, and absent before that. An `at` on a title page read answers `422` at `query.at`
(`invalid`), so a client cannot believe its point was used. A `file_id` without `title_page=true`
is a player's read, as before.

The access rule runs on `{id}` first. A `file_id` must be a version of `content_id`, the movie or
episode Play starts, that the viewer may read under `{id}` (library, quality ceiling and probe
acceptance). A file of another episode or title, or one the viewer may not read, answers `404`
before the watch detail, a plan, a stored recap, the limiter or a queue is touched. Without a
`file_id`, a version the viewer may not read is dropped and the read answers `404`, with no other
version taken in its place, since the resume point belongs to the version Play starts. A title
with nothing to play answers `404` too.

`POST .../companion/recaps` with no `playback_attempt_id` takes the same file and, for `so_far`,
the same resume point, and counts against the account's limit like any request. A body that
carries `file_id` names the version the page will play, with the rules above. A body that carries
`at_seconds` answers `422` at `body.at_seconds` with code `invalid`, before anything is read,
claimed, queued or sent. A `so_far` request whose resume point is before two minutes answers `422`
at `body.kind` with code `out_of_range`.

### Translation

A recap is stored once, in the language of its subtitles (`language` on the section). A viewer
whose app language is another language reads it translated: the server translates each stored
recap once per language, in one AI call, and every profile of that language reads the stored
translation. The app language is the profile's effective `ui.app_language`; when the profile has
none, it is `app_language` of the request, a BCP 47 tag. The tag is canonicalized as AI
description translation canonicalizes its target, so `pt-BR` stays `pt-BR`.

The section has no `translation` member when the viewer needs none: no app language, one no
translation can be written into (the `en-XA` pseudo-locale, a malformed tag), the recap's own
language (`pt-BR` on a `pt` recap, compared by language and script, not region), or a read with
`original=true`. Otherwise a `ready` section carries `translation` `{state, language}`, with
`language` the canonical target and `state`:

| `state` | Meaning |
| --- | --- |
| `not_started` | Nothing is stored for the recap as it stands now and none is being written; a `POST` starts it |
| `preparing` | The translation is being written; ask again soon |
| `ready` | `bullets` (`events` on `so_far`) hold the translated `text`; each cited `line`, its time and `episode` are the recap's |
| `failed` | The last attempt failed; the server waits 15 minutes before another. The section shows the recap as written |

`POST .../companion/recaps` for a ready recap with `translation.state` `not_started` starts the
translation and answers `202` with `Retry-After`, the section `ready` and its translation
`preparing`. It is one call for the whole recap and takes an AI slot in the
[slot order](architecture/watch-companion.md#spend-and-order), under the same limit, queue,
library and provider checks, claim, consent gate and cooldown as a recap. A reply that is not
exactly one translated item for each bullet is a failed call. A stored translation answers `200`
and spends nothing.

A translation is read only while its recap is the one it was translated from. When a recap is
written again, its old translation is not shown (`translation.state` is `not_started`) and a
translation in flight for it is dropped and its claim released. `original=true` shows the recap
as written whatever is stored. "Just said", the earlier pages without `recapped` and a `so_far`
earlier point that stands in for the one asked for are never translated.

`POST .../companion/recaps` with `kind` `episode` and an `episode_id` from the `recapped=true` list
translates that episode's stored events in one call, which later reads in that language reuse. It
answers `202` with `Retry-After` while the translation is being written and `200` otherwise. It
never generates new events; an episode with no stored digest answers `not_started`. A missing
`episode_id`, an episode outside the `recapped=true` list, or an `episode_id` sent with another
`kind` answers `422` at `body.episode_id`.

### Ask

`POST /api/v2/watch/{id}/companion/ask` (`askWatchCompanion`) answers a question about the story
up to the playhead. It sends the question and subtitle text up to that point, of the playing file
and of the earlier episodes, or a split movie's earlier parts, to the AI provider. For an episode
split across several files it reads the playing part and the earlier episodes, not that episode's
earlier parts. Neither the question nor the answer is stored. A client offers it while the
capability's `ask` is `true`. How the server chooses what to read is in
[Watch Companion](architecture/watch-companion.md#ask).

A client drops an answer when a seek of the viewer's, or a Watch Party that moves back, takes
playback to before the asked moment (the answer's own replays aside), when it learns that the
account's access changed, and on another profile, playback attempt or file. Automatic intro and
recap skips keep it, and so does a reconnect: an access change made while the connection was down
does not clear an answer already on screen.

`{id}` is the movie or episode playing, or its series. The body is `{file_id,
playback_attempt_id, at_seconds, question}`, and every member is required:

| Member | Rule |
| --- | --- |
| `file_id` | The file playing, one the viewer may play under `{id}` by the access rule of `just_said` |
| `playback_attempt_id` | The viewer's own live playback attempt at `file_id`, one that has reported progress; 1 to 200 characters |
| `at_seconds` | The playhead in seconds, 0 to 1000000. It must not be ahead of the last progress report the attempt accepted, nor more than 30 seconds behind it |
| `question` | 3 to 300 characters (Unicode code points), not counting spaces at either end; valid UTF-8. A control character, line breaks included, counts as a space |

A client that asks at the current position reports progress there first, because a playhead even
slightly ahead of the last report is refused. The rule holds for a repeated request too: after
`preparing`, while playback goes on, the first `at_seconds` is refused once it is more than 30
seconds behind.

The answer is `200` with `{state, retry_after_seconds, answer, sources, coverage}`:

| `state` | Meaning |
| --- | --- |
| `ready` | The server has finished with the question. `retry_after_seconds` is `null` |
| `preparing` | The server is reading the playing file's subtitles and has sent nothing to the AI provider. Send the question again after `retry_after_seconds` (3). `answer` is `null` and `sources` is empty |

`answer` is plain text. The model is asked to write it in the question's language. Each claim ends
with its pins, such as `[1]` or `[1][2]`, before the closing punctuation, and each pin is the `n` of
one entry in `sources`. `answer` is `null` when the lines do not answer the question or there is
nothing to read; `sources` is then empty, never `null`.

`sources` holds `{n, file_id, content_id, season, episode, part, start_seconds, text}` for each
cited line, in the order first cited, with `n` from 1. `file_id` is the file the line is in, which
can be an earlier episode's, and `start_seconds` is when the line appears in that file. `content_id`
is the episode that file plays, or the movie. `season` and `episode` are absent for a movie, and
`part` is present only when the movie is split across files. `text` is the line as it was sent to
the provider, markup removed.

`coverage` is `{episodes_total, episodes_read, partial, playing_subtitles}`. `episodes_total`
counts the earlier regular episodes of the series, in every season, that have a file the viewer may
play in the playing file's library; for a split movie, its earlier parts. It is 0 for a movie in one
file. `episodes_read` counts those with at least one line or stored summary sent to the provider for
this question, less any whose subtitles turned out to have changed since the server read them.
`partial` is `true` when it is below `episodes_total`. While `state` is `preparing` both counts are
0 and say nothing about the series. `playing_subtitles` is the state of the playing file's
subtitles: `ready`, `preparing`, `none` (it has none the server can read) or `failed` (they could not be
read). With `none` or `failed`, `state` is `ready` and the answer rests on earlier episodes or parts
alone.

A question counts against a per-account limit of 2 a second and 10 a minute, and a `preparing`
answer against a separate one of 5 a second and 30 a minute. A question that has been counted stays
counted when it fails or its `answer` is `null`.

| Status | When |
| --- | --- |
| `403 permission_denied` | A granted app asks |
| `404 not_found` | The viewer may not play the title or the file |
| `409 capability_disabled` | The operator left the Watch Companion off, or the library is disabled or not opted in |
| `409 capability_not_configured` | The server cannot serve the Watch Companion, no AI provider is set, or the selected ChatGPT account is usage-paused, needs sign-in or is plan-ineligible |
| `422 validation_failed` | A member breaks its rule. A position outside the window answers at `body.playback_attempt_id`, as a refused attempt does |
| `429 rate_limited` | The limit is spent; `Retry-After` says when to ask again |
| `503 dependency_unavailable` | The server cannot answer now: it already holds eight questions, its subtitle queue is full, the provider failed or was changed, a source file went away, the database could not answer for a passing reason, or the answer took more than 60 seconds. `Retry-After` gives the seconds to wait |
| `500 internal_error` | A failure that does not pass by itself, such as a read the database refuses |

A question counts against no limit when it is refused for its title, file, library, provider or
attempt, or because the server holds eight questions or its subtitle queue is full. The library and
the provider are checked again at each send, so a `409` can also end a question that was counted. The
operation is not safe to repeat automatically after a lost response: each request is a new question
and is paid for again.

## Start

When `playback.allow_hevc_encoding` is enabled, video adaptation may encode
HEVC for clients that explicitly support HEVC on their HLS delivery route.
The server lists `video_to_hevc` in its validated transformation inventory
(`getAdminHardwareAcceleration`). The effective recipe and frozen transcode target identify
HEVC; existing H.264-only clients continue to receive H.264. Disabling the
setting affects new planning decisions without changing active frozen recipes.
HEVC direct play and remux remain independent of the encoding setting.

HEVC execution validates the selected hardware encoder on its assigned device.
When that encoder is unavailable, a validated software encoder can retain the
negotiated HEVC output. Hardware tone mapping can still perform the HDR-to-SDR
conversion before its frames feed the software encoder. An optional HEVC probe
failure removes HEVC availability without invalidating successful AAC or H.264
capability checks.

A bitrate cap is a ceiling on every encoder. A capped VAAPI encode forces the
VBR rate-control mode, or CBR where the assigned device offers only that, after
a cached one-frame check on that device; FFmpeg's automatic mode could choose
AVBR, which ignores the cap. When the device accepts neither mode, the encode
uses libx264 or libx265 in the same way, keeping hardware tone mapping where
the recipe uses it.

The body is the v3 start request plus `installation_id`. `file_id` and
`profile_id` are strings; `profile_id` must be the authenticated profile. Start
is idempotent on `playback_attempt_id` plus a digest of the request: replaying
the same body returns the stored decision, and the same attempt id with a
different body is `409 idempotency_conflict`. Replaying an attempt whose session
has ended (stopped, expired, or no longer live on this server) returns `201`
with `outcome: "adaptation_unavailable"`, `terminal.reason: "session_expired"`
and `terminal.retryable: true`; mint a new attempt. A replay of a stored
decision that a media proxy serves (its primary `stream.url` is absolute) returns
`201` with `outcome: "adaptation_unavailable"`, `terminal.reason:
"replacement_required"` and `terminal.retryable: true` once the device is
`direct_only`; start a new attempt with a fresh ID. The stored attempt and its
live session are untouched. When the device's enrollment cannot be read, the
replay answers `503 dependency_unavailable` with `Retry-After`. Local direct and
HLS media URLs in the plan are projected into the `/api/v2` namespace; the signed
`st` reference they carry (a query parameter, or a path segment on HLS URLs) is
unchanged.

A start that loses the database while it looks up the attempt, reserves the
stream, or saves the decision answers `503 dependency_unavailable` with
`Retry-After` and stores no failure. Send the same body again. If the save had
reached the database after all, that request replays the stored decision; for a
playable one that is the `session_expired` terminal above.
When a start holds a 90-second stream reservation that runs out before the
decision is saved, the server usually stores and returns a `201` terminal
instead, such as `route_preparation_failed`. When `terminal.retryable` is `true`,
start a new attempt with a fresh ID.

A start that returns a playable decision registers the device the client
declares in `X-Silo-Device-Id` (with the optional `X-Silo-Device-Name` and
`X-Silo-Device-Platform`) for the acting profile and refreshes its
`last_seen_at`, as described in the
[device registry](settings-api.md#device-registry). A refused start, or one that returns a terminal decision,
registers nothing. These headers do not change the playback device that
`X-Device-ID` names.

Two terminal reasons describe a source without stream metadata.
`source_metadata_incomplete` (`retryable: true`) means the file has not been
probed yet, or its probe lacks a field a route needs; trying again after the
scan can help. `source_unreadable` (`retryable: false`) means ffprobe ran and
rejected the file: it is empty, corrupt, or truncated, and no version of it was
ever probed successfully. A file the server cannot open or read (permissions,
storage I/O errors) is not reported this way and keeps
`source_metadata_incomplete`. Retrying cannot help until the file is replaced and
rescanned. The server records the rejection on the media file during a scan or
a playback-time probe repair, and a later successful probe clears it. The
rejection only refers to that file: with alternate versions allowed, the server
tries the item's other versions the viewer may play (library access and
playback-quality ceiling) before answering `source_unreadable`.
Season episode listings mark such files with `unreadable: true` (see
[Catalog API](catalog-api.md#episode-files)).

A start whose requested file can't be found because its storage may be offline
tries the other versions in the same way, and answers `404` when none of them
plays. Listings don't mark these files.

The web player retries an interrupted START with the identical body, including
when response headers arrived but reading the body failed. Its 60-second retry
budget includes backoff and response-body reads; each request gets at most
45 seconds so ordinary worker manifest startup can finish. Cancellation ends
the request or backoff. A 4xx refusal ends that start, and a later user Play
uses the newly selected file and a new attempt ID. The sixth `500` answer also
ends that start, about 12.5 seconds after the first when every answer is a quick
`500`. The web client does not restore pending START requests across page
reloads.

Servers advertising `fixed_media_file_v1` accept the optional start field
`allow_alternate_versions`. Setting it to `false` keeps this attempt on the
requested file through quality, track, output, seek, and recovery replans.
Transcoding and delivery changes remain available for that file. If it cannot
play, the server returns an adaptation refusal instead of substituting another
version with a potentially different timeline. Omitted or `true` retains the
existing alternate-version behavior. The choice is persisted with the attempt
and cannot be relaxed by a replan. A multipart resume can open another part of the
same version ([multipart video](progress-api.md#multipart-video)).

The optional start field `origin` says what the play came from: `library`, or
`tv` for a play a client started from a TV channel after `POST
/api/v2/tv/channels/{channel_id}/tune`. Omitted means `library`, and a start
that omits it is stored exactly as it was before the field existed. It is a
label. The admin session rows and playback history carry it as `origin`. The
file's access check, the stream limits and the quality and transcode decisions
are those of the same start without it. The search for another version reads it
([how](tv-api.md#playing-a-tuned-channel)), and a start whose file may only be
out of reach answers a retryable `503`, so a client that sends `origin: "tv"`
for a file it did not tune gets nothing it would not otherwise get. A value
other than `library` or `tv` is refused. The value is what the client declared
and the server does not verify it, so nothing may use it to exclude or hide a
play (in Insights or a parental view, for example) without a source the server
verified.

`origin: "tv"` requires `progress_persistence: "client"`, and therefore a
`start_position`. A channel plays a file from wherever its schedule is, so the
position it stops at is not a resume point, and the start is refused rather
than allowed to write one. `StartPlaybackV2` reports both refusals as a bad
request; `/api/v2/playback/start` answers `422 validation_failed`, as it does
for its other validation failures. [Playing a tuned channel](tv-api.md#playing-a-tuned-channel)
says which version a TV client asks for.

When an administrator sets a positive bitrate limit for the stream's location
(local or remote), a new start allows the original file only when its probed
bitrate fits. Otherwise the server plans
a lower-bitrate transcode, including an audio and mux-overhead budget. A
client's lower bandwidth preference still wins. If no compliant encode route
exists, the server tries the item's other versions as it does for 4K and HDR
refusals. When none fits, the decision is terminal with
`bitrate_policy_unavailable`; it never falls back to the oversized original.
The ceiling measures encoded media rate, not HTTP fetch speed. Units are decimal
kbps. Original-file admission uses the catalog's integer kbps probe value, so
rounding can admit less than 1 kbps above an integer boundary. For a transcode,
let V be the selected video maxrate and A the selected audio target, in bits/s.
The encoder recipe budgets V + A below the location cap, including its mux
reserve, and sets video VBV capacity to 2V bits. Validation measures encoded
video/audio packets over their media timestamps, allowing the VBV burst:
`encoded bits <= (V + A)*T + 2V` over a contiguous media interval T. Audio packet
boundary rounding is allowed by one encoded audio frame at each end.
Container delivery is measured separately: for MPEG-TS allow up to 10% above
that encoded-packet envelope for packetization, headers and padding on the
supported synthetic validation fixture. This allowance is not a new network
quota or a promise for arbitrary container recipes. Segment download speed
may exceed the nominal media rate; a single two-second segment is not a steady
rate measurement. Recheck the complete encode and representative intervals,
and record codec, duration, video/audio recipe and container overhead.

The selected limit is frozen on a new playback attempt and reused through
replans, so later policy edits do not interrupt it.
`server_remote_stream_bitrate_policy_v1` and
`server_local_stream_bitrate_policy_v1` in `features` advertise this behavior.

The web Watch Party player requires this capability and sends `false`. When a
source cannot be adapted, `watch_party_source_fallback_v1` allows connected
viewers to request a shared replacement through the room's `source-fallback`
operation (see [Realtime API](realtime-api.md#room-membership-and-buffering)).
Every viewer then starts a new attempt pinned to that room selection.

### Prepare a Watch Party episode

When `party_upgrades` is available on `GET /api/v2/watch-together/capabilities`
and a room reports `up_next`, the connected viewer can add this member to the
normal playback start body.

```json
{
  "watch_party_preparation": {
    "room_id": "example-room",
    "transition_id": "example-transition"
  }
}
```

Use the active room and its current transition ID, the room's selected file and
`allow_alternate_versions: false`. The server checks the viewer, file and
transition, pins the room's position, and admits one paused preparation per
profile in that room. A stale transition, another pending attempt or a mismatched
file returns `409`. Reuse the same playback attempt ID to retry the same
request. After a conflict, refresh the room before starting the selected file.

Prepare the returned stream paused and attach its session to the room. During
the countdown, the room accepts only a preparation for this transition and
selection revision. A slow player can still attach that session after the
scheduled Play. New arrivals after release start an ordinary session.
Keep the same stream when the scheduled Play runs. Send
`{"type":"party_started","session_id":"…"}` on the room socket when the
first frame advances. An advancing, unpaused progress report can also activate
the session. A report received while the session is still preparing returns
`stale_sample` without saving a resume point. A stop before activation
discards the final position and returns no history ID. The room cancels pending
preparations when the host cancels the transition. After 45 seconds the server
periodically checks for abandoned preparations. A connected viewer can keep
loading the current selection after the room starts. The preparation expires
when the viewer leaves, their connection lease lapses, another session takes
its place, or the room changes selection.

## Progress and stop

Progress accepts `{installation_id, sequence, position, is_paused}`. `sequence`
is a positive 64-bit integer the client allocates once per sample for the
session. The server applies it with a compare-and-set on the attempt row (it
locks and updates the row only `WHERE stopped_at IS NULL AND last_sequence < $sequence`), so a
higher sequence wins even when `position` moves backward, and no in-memory
session is required: any replica accepts progress for any live attempt. The
receipt is `{outcome, accepted?}`, where `accepted` is the latest committed
`{sequence, position, is_paused}`.

| Case | Result |
| --- | --- |
| Higher sequence than the last committed | 200 `outcome: "applied"` |
| Lower sequence | 200 `outcome: "stale_sample"`, `accepted` is the latest |
| Equal sequence, same payload | 200 `outcome: "replayed"` |
| Equal sequence, different payload | 409 `progress_conflict` |
| Session owned by another profile | 403 |
| Attempt ended by an administrator | 410 `playback_session_ended`, `reason: "admin"` |
| Attempt ended after it stayed paused too long | 410 `playback_session_paused_timeout` when the start listed `paused_timeout_v1`, otherwise 410 `playback_session_ended` |
| Attempt ended after 30 minutes without playback progress | 410 `playback_session_ended`, `reason: "no_progress"` |
| Attempt already stopped otherwise, or unknown | 404 |

The server persists an applied sample from the live session when this replica
holds it and from the attempt row otherwise. It checks for a newer sequence
after writing. A replay retries persistence in case the first write failed,
using the original acceptance time. Retrying an older heartbeat therefore
cannot replace a newer seek or completion from another device. A late stop
doesn't either
([which session keeps the resume point](progress-api.md#which-session-keeps-the-resume-point)).
An idle or
paused session that expires without reporting progress leaves the resume
point alone. The exception is an expiry whose attempt row is missing or
cannot be read: the server then records the play from its own copy, which
can save the starting position as progress. It never replaces anything saved
since the play started, and saves no position for a part of a multipart item.
An attempt started with `progress_persistence: "client"`
records no resume position; multi-part audiobooks use it and report their
global position through `POST /api/v2/sync/progress`.

For multipart movies and split episodes, list `multipart_item_timeline_v1` in
`client_features` at start and leave out `start_position` to resume. The server
opens the right part and saves progress and history for the whole item.
Report positions within the playing file, including the final sample on stop.
See [multipart video](progress-api.md#multipart-video) for resume and completion.

Stop accepts `{installation_id, stop_id}` plus an optional final sample
`{sequence, position, is_paused}`; `sequence` and `position` appear together or
not at all. `stop_id` is a canonical UUID the client mints once and keeps on
every retry; a `stop_id` the server mints for its own ends (below) is refused
with `400`. The first stop wins a compare-and-set on `stopped_at`: it applies
the final sample when it is newer than the last progress, runs the stop and
history writer, stops the local session and transcode, writes the stream deny
marker and stores the receipt on the row. The reply is
`200 {outcome: "stopped", stop_id, accepted?, history_id?}`; `history_id` is
present only when a watch-history row was created. Every later DELETE for the
session, with the same or a different `stop_id`, is
`200 {outcome: "replayed", ...}` carrying the stored receipt. There is no
`202`, no draining state and nothing to poll.

The web player retains the exact STOP body in memory for later retries. Each
stop call allows up to 30 seconds for pending progress, then a separate
30-second delivery budget. Backoff cannot dispatch a DELETE after that budget
expires. A page reload discards this in-memory retry state.

A session that expires or is aborted server-side is stopped under a
server-minted `stop_id` (a UUID v5 of the session id, one for each of expiry
and abort), so a later client stop replays and a start replay reports
`session_expired`. Every way a session ends, on any API server, stops the row
and claims the receipt's finalization before it writes watch history, provider
events or the admin log; an end that loses that race writes none of them and
only releases what its own server holds. An end that finds the row stopped by
an end whose server died before finishing it, and whose claim has lapsed,
finishes it as that end, with its provider events; an expiry of a copy on
another server does the same. The admin log records the reason of the stop
that won the row.
A client stop that wins within 30 seconds of an administrator's stop being sent
to the player, while that stop is still pending, records `terminated`. The
30-second window is an attribution rule: a viewer who stops on their own during
that window is also recorded as `terminated`. A stop the player refused, or one
that could not be sent (including to a player with no control socket), is not
pending. This changes only the recorded reason: a later progress report or
replan for that session still answers as after the client's own stop.

A session an administrator ends without the player confirming it (a stop,
pause or resume the player did not answer before its deadline, or a
terminate) is stopped under a different server-minted `stop_id`. Progress and
replan for that session answer `410 playback_session_ended` instead of `404`.
A player that gets this answer leaves playback: it must not start a fresh
session at the same position, which is how it recovers from the `404` of an
expired session or a server restart. A stop the client made first keeps its
own receipt.

The progress and replan `410 playback_session_ended` carries a `reason` member
in the problem body that says who ended the session: `admin` for an
administrator's end and `no_progress` for the end described below, so a player
can tell the viewer which one happened. It is absent when the server ended the
session for another reason (the paused timeout for a start without
`paused_timeout_v1`), and more values may be added: a player treats an absent or
unknown `reason` as the plain end. The media requests below and the control
ticket answer without it.

A session left paused longer than the administrator's
`playback.paused_session_timeout_minutes` (default 15, `0` turns it off) is
stopped under a fourth server-minted `stop_id` and recorded as `expired`. Its
progress, replan and control-ticket requests answer `410`: with
`playback_session_paused_timeout` when the start listed client feature
`paused_timeout_v1`, and with `playback_session_ended` otherwise. A player that
gets either leaves playback as it does after an administrator's end; one that
listed the feature says the pause ran too long instead of naming an
administrator. Watch Together members, Cast receivers and audio-only files are
never ended this way, and neither is a client that stopped reporting progress,
which the idle expiry ends instead
([playback lifecycle](architecture/playback-lifecycle.md#paused-timeout)).

Reporting alone does not keep a session: it needs playback progress, which is
media reaching the client or, except for the HLS deliveries, reports that show
playback moving forward. After 5 minutes without it, a session stops counting
toward the account's stream limit until it progresses again. After 30 minutes
(about 31 when servers share a database), the server ends the session, however
often its client reports. After a resume the server allows five minutes for new media or a moving
position to reach the shared store. A paused sample or a confirmed remote
pause protects the play from this end. For a paused sample, the paused timeout above decides, with its setting (off, or
longer than 30 minutes) and its Watch Together, Cast and audio-only exemptions,
and the idle expiry ends it once its client stops reporting. A session ended
for lack of progress is stopped under a fifth server-minted `stop_id` and
recorded as `expired`. Its progress, replan and media requests answer
`410 playback_session_ended` (with `reason: "no_progress"` on progress and
replan), so the player leaves playback as it does after an administrator's end,
instead of starting a new attempt that would stall the same way. §2.5 of the [protocol](architecture/playback-protocol-v3.md) defines
what counts.

A paused session whose client stopped reporting can end before the idle expiry.
When the iOS, tvOS, Android, Android TV or Roku app has been silent for two
minutes and the same account, device and client has started another session
since, the server stops the first one under a sixth server-minted `stop_id` and
records it as `expired`. Its requests answer `404`, as after the idle expiry.
Watch Together members, Cast receivers and audio-only files are exempt
([playback lifecycle](architecture/playback-lifecycle.md#sessions-a-device-left-behind)).

## Replan and route events

`replanPlayback` covers failure recovery, seek re-anchor, and track, quality and
output changes, with the v3 body plus `installation_id`. It is idempotent on `replan_request_id`
plus the body digest: the same request replays its committed decision; a reused
id with different input, a superseded plan, or an identical replan still in
progress is `409`; a session owned by another profile is `403`; a session an
administrator ended is `410 playback_session_ended` with `reason: "admin"`; a
session ended after it stayed paused too long is
`410 playback_session_paused_timeout` for an attempt that listed
`paused_timeout_v1` and `410 playback_session_ended` otherwise; a session ended
after 30 minutes without playback progress is `410 playback_session_ended` with
`reason: "no_progress"`; any other ended session is `404`.

A replay of a completed replan whose decision a media proxy serves (its primary
`stream.url` is absolute) returns `200` with `outcome: "adaptation_unavailable"`,
`terminal.reason: "replacement_required"` and `terminal.retryable: true` once the
device is `direct_only`. Stop that session (`stopPlayback`) and start a new
attempt with a fresh ID. The stored plan and the live session are untouched, and a
stream that is already playing continues. When the device's enrollment cannot be
read, the replay answers `503 dependency_unavailable` with `Retry-After`.

Route events take the v3 event plus `installation_id` and a client-minted
`event_id`. `202` acknowledges queueing, not a durable write. A retry with the
same `event_id` is recorded once (partial unique index on attempt and event
id); clients never retry automatically and treat `429` as drop.

## Delivery

| Operation | Method and path |
| --- | --- |
| Original bytes | GET/HEAD `/api/v2/stream/{session_id}` |
| HLS manifest | GET/HEAD `/api/v2/playback/transcode/{session_id}/master.m3u8`, or `/api/v2/playback/transcode/{session_id}/st/{st}/master.m3u8` when the plan carries a stream reference, the attempt did not list `hls_variable_substitution_v1`, and its `client_playback_context.output.sink_type` is not `cast` |
| HLS segment | GET `/api/v2/playback/transcode/{session_id}/segment/{name}` (or `.../st/{st}/segment/{name}`, resolved from a path-reference playlist); `sub_NNNNN.vtt` names a subtitle rendition segment, `sub_<track>_NNNNN.vtt` one of an on-demand rendition (`hls_subtitle_renditions_all_v1`) |
| Subtitle sidecar | GET/HEAD `/api/v2/stream/{session_id}/subtitles/{track}` |
| Subtitle fonts | GET `/api/v2/stream/{session_id}/subtitles/{track}/fonts`, JSON `{items: [{name, data}]}` |
| CJK subtitle font | GET `/api/v2/subtitle-fonts/cjk/{region}` |

A client that draws subtitle text itself but has no Chinese, Japanese or Korean glyphs can
read the server's Noto Sans CJK. `GET /api/v2/capabilities/subtitle-fonts`
(`getSubtitleFontsCapability`) lists the regional forms in `cjk_regions` and the file's size
in `cjk_size_bytes`; `state` is `not_configured` on a server without the font. The server's
container image includes it. `getCJKSubtitleFont` answers an OpenType collection with that
region's face first, for renderers that only draw a collection's first face. Every region
has the same characters. The file is about 19 MB, so fetch it only for a track that needs
it, and keep it.

A text subtitle the API sends whole (a sidecar, a downloaded subtitle, or a
conversion) carries a weak `ETag` of its bytes; a `GET` whose `If-None-Match`
names it gets `304` with `Vary: Accept-Encoding`. Whole WebVTT, SRT and ASS
documents and `sub_*.vtt` segments are compressed under the request's
`Accept-Encoding` and state the encoded `Content-Length`, except that one over
8 MiB, more than the compressor holds, is sent identity-encoded with its
length. A proxy compresses the subtitles and WebVTT segments it serves the
same way.

An encoded transcode's playlist can list video segments past the end of the
media. Once an FFmpeg run of the session has exited 0 without a demux error,
or a run started past the end and wrote nothing, a request for such a segment
answers `200` with the segment's media type and a segment that holds no media
(an MPEG-TS PAT and PMT, or an fMP4 fragment whose tracks have no samples). It
does not restart FFmpeg.

When FFmpeg reached the end cleanly and wrote media, the empty segment
response also includes `X-Silo-Last-Segment` with the zero-based sequence
number of the last segment with media for that audio track. The server omits
the header for an empty run that established only an upper bound by seeking
past the end. The `200` response bytes are unchanged, and native clients may
ignore the header. The web player uses `X-Silo-Last-Segment` to identify the
last real media segment so playback finishes when buffered media plays out.
The conditions, player behavior, and duration correction are in the
[protocol](architecture/playback-protocol-v3.md). Transcode nodes and the
Jellyfin-compatible transcode answer the same way.

These reuse the shared byte-delivery handlers behind the native API listener, as the raw
playback registry allows. When a plan carries a signed stream reference `st` through the
API, progressive URLs use the query parameter and HLS URLs normally use the
`st/{st}` path segment. Relative segment URIs inherit the path, so the playlist
can omit a copy of the reference on each line.

The API keeps `?st=` for an attempt that lists `hls_variable_substitution_v1`
or sets `client_playback_context.output.sink_type` to `cast`. For an attempt that
lists the feature, a long playlist names the reference once. Without it, a Cast
playlist repeats the reference on each segment URI. The Android Cast sender reads
it from the query to sign sidecar subtitle URLs. Older HLS URLs with `?st=` still work.
A manifest request answers `400 malformed_request` when its query is longer than
16 KiB, or when repeating it on every URI would make the playlist larger than
128 MiB. Retrying the same request can't succeed. The longest title a complete
playlist lists, about 27.8 hours, has room for a query of 2.6 KB, and shorter
titles for proportionally more.
When a media proxy serves a signed HLS URL directly, it uses
`/stream/transcode/{token}/master.m3u8` even for Cast.

A media element that cannot set headers
may send the account bearer as the `token` query parameter, and the viewer
headers select the profile. Without an account credential, `st` on its own
authorizes the media, sidecar and HLS requests of the one session it names, as
its account and profile: a Google Cast receiver gets only the URL. Viewer
authorization still runs for that profile. The reference is bound to the login
session that started playback, and the session's playback attempt must still be
live, so stopping the session, signing out or disabling the account ends it
before its 24-hour expiry. A session started with an API key keeps needing the
account credential. After a restart the session is rebuilt from the token the
client re-presents. Plans that negotiated `header_authenticated_media_v1` carry
no `st`; the API rebuilds those from its Redis recovery card for the
authenticated owner, while the card exists
([restart-resilient playback](architecture/restart-resilient-playback.md)).
Ranges, conditional requests and HEAD keep their HTTP semantics; an
unsatisfiable range is `416 range_not_satisfiable`. A `server_remux_progressive`
stream is the exception: it is one forward-only response from its `seek`
origin, so it answers `200` from that origin whatever the `Range`. A client that
lists `progressive_range_refusal_v1` in `deliveries.progressive.features` gets
`remux_range=refuse` on that URL, and a GET whose range starts past byte 0, or
is a suffix range such as `bytes=-500`, is then `409` before the remux starts;
the client reopens the stream at its current position. The API answers it as a
`conflict` problem and a proxy as plain text, so a client should act on the
status. A proxy that does not advertise `remux_range_refusal_v1` would ignore
the parameter, so the plan leaves it off that proxy's URL and the stream keeps
the `200`. The web video player opts in on Chromium browsers only. The web
audiobook player, which has no reopen at the current position, Firefox, Safari
and native players keep the `200`; native players skip the bytes they already
have. An audio-only remux (`audio/mp4`) arrives as MP4 fragments of about 2
seconds each, so a player can start on the first one. A failure before the first
byte is a Problem Details response; a failure after it ends the stream. A session
an administrator, the paused timeout or the lack of playback progress ended
answers `410 playback_session_ended`;
any other ended session (expired, stopped by its client, aborted) answers `404`
([Revocation](#revocation)). When the hls delivery
lists `hls_transport_marker_v1`, the plan's HLS URLs carry `silo_transport`, and
a request from a playlist that a replan replaced answers `404 playback_transport_superseded`:
the session is still live, so stop that player and play the current plan
([playback protocol v3 §6](architecture/playback-protocol-v3.md#6-replan)). A subtitle sidecar the
node has no room to read yet answers `503` with `Retry-After`; retry it then.

A plan may carry `stream.parallel_range_url`: a URL the client may read the
file's byte ranges from over several connections. The server sets it only for an
`original_http` plan whose attempt sent client feature
`parallel_range_origin_v1` without `header_authenticated_media_v1`, and names
one of three:

- the plan's own stream, as a reference relative to the API root like
  `stream.url`, when the API serves the file. The server names it only for an
  attempt a login session started;
- the same stream on the media origin the administrator set in
  `server.web_media_url`, in place of the first, when one is set and the client
  did not arrive through a network access provider;
- the proxy node's own URL, the one `stream.url` already carries, when a node
  serves the file.

The URL authorizes itself (`st`, or the token in a node URL's path). A client
uses it exactly as given and adds no account token, header or cookie to it. A
client reads parallel ranges only over connections that are separate: on the
page's own origin, the web player does so only when the page loaded over
HTTP/1.1. When `parallel_range_url` is another URL than `stream.url`, the web
player, while it reads the first bytes of `stream.url`, also asks
`parallel_range_url` for byte 1, the file's second byte, because a range from
byte 0 starts a play in the activity log. It starts reading ranges from
`parallel_range_url` only once that answer is a `206` for byte 1 with a body of
exactly that byte, which the browser does not report as HTTP/2 or HTTP/3 (the
stream answers carry `Timing-Allow-Origin: *` for that). Until then, and when the answer is anything else or never comes, it
reads every range from `stream.url` and starts playback without waiting for
the answer; later responses are not checked. The player holds back speculative
read-ahead until that answer settles (it comes, fails or times out) or the first
bytes of `stream.url` end, whichever is first, then reads ahead over
`parallel_range_url` when the answer qualifies. Reads playback is already
waiting for may use `stream.url` meanwhile. When
`parallel_range_url` is the same URL as `stream.url`, the player sends no such
request and reads every range from that URL.
A plan without `parallel_range_url` is read from `stream.url`.
`stream.url` stays valid; a client may also read the warm head, overflow ranges,
or a natively played file from it.

Every playback answer is readable from another origin, as every native answer
is ([api-contract](architecture/api-contract.md#browser-origins)): it carries
`Access-Control-Allow-Origin: *` and no `Access-Control-Allow-Credentials`,
refusals included, and a preflight answers `204` before any credential is read.
The original-file stream and the HLS manifest and segments, which a player on
another origin (the web player's media origin, a Google Cast receiver) reads by
range, expose the range and validator headers and also send
`Timing-Allow-Origin: *`.

Subtitle inventory URLs in playback responses use the `/api/v2/stream/`
mount, including relative `/stream/` values produced by the shared inventory
builder. The web player applies the same mapping to realtime subtitle URLs.
Absolute delivery URLs from distributed nodes retain their origin and path;
signed query strings are preserved without decoding or re-encoding.

An external subtitle whose only title is its file name is labeled by that
name only for a viewer who may see file names (see
[File paths and names](catalog-api.md#file-paths-and-names)). Everyone else
gets its embedded title or language as the `label`, numbered like the catalog
title when several share a language, format and flags. Realtime subtitle
events never label a sidecar by its file name, for any viewer.

## Revocation

Stop, session expiry or abort, and admin stop or terminate write the
Redis key `silo:streamauth:<session_id>` with a TTL equal to the stream token
lifetime. The API checks it before it serves or reconstructs a session, and
before it relays to a transcode node or lets one rebuild a session, so a
still-valid token cannot revive a session on any replica. A proxy reads no
markers: it asks the API about the sessions it serves about once a second
and refuses or ends the denied ones
([revocation sync](architecture/proxy-nodes.md#revocation-sync)). The API caches a "not
denied" lookup in process for two seconds and keeps a denial. When Redis is
unavailable or takes over a second to answer, the check fails open with a
warning. An answer that arrives later still refuses the next request. A stop
waits at most two seconds for a marker that does not land, so while Redis stalls other servers
can serve the session until it lands. Every 15 seconds each API server also compares
the recent stops recorded in PostgreSQL with their markers, refuses a
session whose marker is missing, and writes it again. A deployment without Redis keeps the
token TTL as its bound.

A direct-play or progressive response that is already being written when the
marker is written is ended too: at once on the API server that writes the
marker, within about two seconds on any other API server (each rereads the
markers of its open responses every two seconds), and on a proxy at its next
revocation sync. The response breaks off short of its declared length, or
without its final chunk. The client sees a network error, and its retry gets the answer below.
The same happens to a response authorized by a login session's own access
token when the account's login sessions are revoked
([restart-resilient playback](architecture/restart-resilient-playback.md)).

A media request the marker refuses (stream, HLS manifest and segment, subtitle
sidecar, font bundle) gets no bytes, and its status says what the player does
next, as progress and replan do:

| How the session ended | API answer |
| --- | --- |
| An administrator ended it, the paused timeout did, or it made no playback progress for 30 minutes | `410 playback_session_ended`: leave playback |
| Anything else (idle expiry, a paused session its device left behind, the client's own stop, an abort) | `404`: start a new attempt at the saved position if the viewer is still watching |

Only the session's account (and profile, when the request selects one) gets
the `410`; anyone else gets the `404`. When the server can't read how the
session ended, it answers a retryable `503`. Two refusals answer `410` for every
end: a request authorized only by the plan URL's `st` reference (a Cast
receiver, which sends no credential), and a proxy node, which has no attempt
store and answers every refused serve with `410`. So a
client asks the server after a media `404` or `410` (a replan or a progress
post) and acts on that answer
([playback protocol v3 §6](architecture/playback-protocol-v3.md#6-replan)).

The realtime control socket (`/api/v2/playback/sessions/{session_id}/control/ws`)
is documented in the [realtime API](realtime-api.md); ownership is the session's
account and profile.

## Shuffle

A shuffle plays random movies and episodes from one scope until the profile
stops. The server picks every item, so any client or API process can continue
a shuffle another one started.

| Operation | Method and path | Success |
| --- | --- | --- |
| `getShuffleCapability` | GET `/api/v2/shuffles/capabilities` | 200 capability state and `scope_kinds` |
| `createShuffle` | POST `/api/v2/shuffles` | 201 shuffle, `Location` |
| `getShuffle` | GET `/api/v2/shuffles/{shuffle_id}` | 200 shuffle |
| `advanceShuffle` | POST `/api/v2/shuffles/{shuffle_id}/advance` | 200 shuffle |
| `skipShuffleItem` | POST `/api/v2/shuffles/{shuffle_id}/skip` | 200 shuffle |
| `deleteShuffle` | DELETE `/api/v2/shuffles/{shuffle_id}` | 204 |

`createShuffle` takes `{scope: {kind, id}}`. `kind` is `library` (a library
ID; movie, TV, and mixed libraries), `series` or `season` (a content ID,
including the `<series>-S<number>` IDs of seasons without stored metadata), or
`library_collection` or `user_collection` (a collection ID). A collection plays
its movies, its series' episodes, and any episodes it lists itself. Specials
play like any other episode.
A scope the profile cannot see is `404`. A library with no movies or episodes,
or a scope with nothing the profile can play, is `409 conflict`.

A shuffle is `{id, scope: {kind, id, title, parent_title?}, current, next,
created_at, updated_at}`. `current` and `next` are catalog item cards; `next`
equals `current` only when one item can play. `title` names the scope when the
shuffle started, and `parent_title` is a season's series title.

A shuffle card for a partly watched episode carries `position_seconds` and
`duration_seconds` when both are positive. Use them to distinguish it from an
unseen one when applying spoiler preferences. Start shuffled playback at
the beginning even when a position is present.

Picks never repeat an item until every playable item in the scope has played.
The next cycle never starts with the item that just played. Each pick
re-applies the profile's library access, file access, playback quality ceiling,
and parental limits. An item needs a present file in an enabled library.

Play `current`. When it ends, call `advanceShuffle` with `from_content_id` set
to the item that played: `next` becomes `current` and a new `next` is picked.
`skipShuffleItem` with `next_content_id` replaces the announced `next` with
another pick. The skipped item never played, so it stays in the cycle and can
come up later; when it is the only item the cycle has not played, it stays
`next`. Advance and skip act only while the named item still holds that
position, so a retry after a lost response returns the same shuffle unchanged.
A retried `createShuffle` starts a second shuffle; the first is never read
again.

If the announced `next` can no longer play when the shuffle is read or moves
on, because its file went missing or the profile lost access, another pick
replaces it. When nothing in the scope can play any more, `getShuffle` answers
`409 conflict`. A shuffle belongs to the profile that started it, and every
operation re-checks that the profile can still see its scope; another
profile's shuffle, or one whose scope the profile lost, is `404`. There is no
separate expiry job: whenever a new shuffle is created, shuffles untouched for
seven days are deleted.

The web client carries the shuffle in the watch URL as `?shuffle=<id>` and
plays every pick from the beginning, ignoring saved progress. While a shuffle
is set, the post-roll screen shows `next` instead of the next episode, and the
player offers no sequential next or previous episode.

## Marker preview delivery

Native playback capabilities also advertise `marker_thumbnails_v1`. The web
player opts into that feature at playback start to receive `marker_thumbnail_ready`
updates; negotiation stays fixed for the attempt. Canonical watch reads return
the same durable optional preview fields on `marker_segments`, so reconnects
and clients without the realtime feature can refresh through the normal read.

A marker preview is captured at its start timestamp. It does not replace an
embedded chapter, change seek boundaries, or enable timeline trickplay. Native
clients can ignore the optional preview fields while keeping chapter navigation.
Jellyfin chapter names, ticks and image mappings continue to represent embedded
chapters; marker images are not projected as invented Jellyfin chapters. Offline
marker inventories do not include these remotely served preview images.

## Buffering quality

`buffering_quality_v1` adds the start and replan fields, learned limits and
`playback_plan.bandwidth_limit` described in
[playback protocol v3](architecture/playback-protocol-v3.md#buffering-quality-native-v2).
These operations read and reset what the server keeps for the calling device.
They are profile-scoped and identify the device by `X-Silo-Device-Id`; they
need no installation ID or body. Without a device ID nothing is stored, and the
reads find nothing.

`GET /api/v2/playback/connection` returns the state for the connection the
request arrives on: `connection` (`local`, `remote` or `provider:<name>`) and
nullable `learned_limit: {kbps, observed_at, expires_at}`. With
`connection_speed_v1` it adds optional
`probe: {kbps, lower_bound, measured_at, transport}`, the latest test, and
optional `playback_sample: {kbps, measured_at}`, the best recent playback
throughput, a lower bound. Both are returned until row retention removes them;
clients judge them against `bandwidth_probe_max_age_seconds`. It also adds
`auto_budget_kbps`: 80% of the lower of the reading and the unexpired learned
limit, then capped by the administrator limit, where the reading is the higher
of the probe and the sample within their lifetime. Without either observation
the budget is absent. With `connection_recovery_v1` it adds optional
`retest_after`, an RFC 3339 timestamp 10 minutes after the later of
`learned_limit.observed_at` and `probe.measured_at`. It is present only while
automatic probes are enabled, a target bitrate is known, and an active
`learned_limit` is on its first strike (the only one an automatic test can
clear), and only when that time falls before `learned_limit.expires_at`. A
slow link with no learned limit never gets one, and a failed recovery probe
pushes the next try past the first-strike expiry, so each first-strike limit
gets at most one scheduled recovery probe. Clients defer automatic re-probing
until `retest_after` and treat the link as due for a quick probe once
`retest_after` has passed.
`DELETE /api/v2/playback/connection/learned-limit` clears that connection's
limit and returns 204. It requires `X-Silo-Device-Id`; a reset without one is
a `422` validation problem, since it would clear nothing.

`POST /api/v2/playback/bandwidth-probe/results` (`connection_speed_v1`)
accepts `{kbps, bytes, duration_ms, transport, lower_bound, manual,
connection_receipt}` and returns 204. A device that holds a direct-connection
enrollment must send `connection_receipt` (see
[Media transport](#media-transport)). Bounds are 100–1,000,000 kbps (those of
`bandwidth_estimate_kbps`), 1–1,000,000,000 bytes and 1–60,000 milliseconds;
`transport` is `wifi`, `ethernet`, `cellular` or `other`; the optional
`lower_bound` (default `false`) marks a result that proves only "at least
`kbps`". The optional `manual` (default `false`) marks a test the viewer
started with **Test speed**. A manual result clears the connection's
`playback_sample` in the same write, so the reading becomes the test's result
rather than an older, higher sample; one above the learned limit for the
device and connection also clears the limit and resets its strike history, as
the reset does. An automatic result keeps the sample, and clears an active
learned limit on its first strike (preserving strike history) only when `kbps
>= ceil(limit_kbps * 1.25)`, or when `kbps` reaches the probe target and
exceeds the limit. A limit on its
second or third strike holds against automatic results until it expires, a
manual result beats it, or the viewer resets it. The server keeps the latest result per device and connection.

A `plan_summary` route event may carry the diagnostics key `throughput_kbps`,
the rate the plan's media requests received data. The server keeps the highest
per device and connection as `playback_sample`, replacing it with a later one
that is higher or once it is older than the reading lifetime. A manual probe
result clears it.

With `connection_recovery_v1`, a `plan_summary` may also carry
`clean_played_ms` and `headroom_kbps`, the evidence that the link has recovered
since the plan last stalled:

- `clean_played_ms` is the continuous playing time since the latest of the
  plan's adoption, its last counted stall, a pause (the resume starts a new
  window), and the start of a transport outage, load trouble or silent-link
  wait. Reaching the end of the media is not a pause: the summary sent then
  keeps the window it played. The server ignores a value under `120000`.
- `headroom_kbps` is the link rate over the same window, 100 to 1,000,000. The
  client starts its tallies over at exactly the points above, so nothing
  received before a pause or an outage counts. A completed media segment
  counts when it is at least 262144 bytes and its own receiving span, first
  byte to last, is at least 10 ms. Headroom needs at least 8 counted segments
  whose receiving time together, overlaps counted once, is at least 100 ms;
  that minimum is required, never rounded up to. Then `headroom_kbps =
  floor(0.4 * bytes * 8 / union_ms)`, clamped to 100..1,000,000. A client that
  times each segment's download duration instead of a union applies the same
  10 ms and 100 ms minimums to their sum. A client that also times requests
  that each received for at least a second may report their undiscounted rate
  when it is higher.

When a trusted single-entry plan reports both, the server applies them before
it answers the route event. A constraint is outgrown when it predates the
clean interval (`observed_at` or `measured_at <= min(now(), plan_end_at) -
clean_played_ms`, where `plan_end_at` is bounded by the server's recorded stop,
pause, or replan supersession time, and stale unstopped attempts are rejected)
and `headroom_kbps >= ceil(constraint_kbps * 1.25)`. An outgrown active
first-strike `learned_limit` is cleared, keeping its strike history. An
outgrown settled `probe` below the probe target is replaced with a lower bound:
`kbps` becomes `headroom_kbps`, `lower_bound` becomes true and `measured_at`
the time of the write, and its `transport` stays. Recovery never lowers the
reading the next start plans with. `headroom_kbps` is never written to
`playback_sample`.

The next start is planned from what the server holds, so a client sends the
ending plan's `plan_summary` before the next `POST /api/v2/playback/start`.
Before sending any start, and before any `GET /api/v2/playback/connection`, it
waits for the `plan_summary` requests it has in flight, for at most 1000 ms in
total, and proceeds on timeout or error. When it sends recovery evidence it
applies the same probe replacement to its own kept reading, so the next start
does not send the stale estimate, and it adopts later connection reads as the
server returns them.
The connection is the one the reported plan was served on. The attempt stores,
with each plan it commits, the transport the plan was served on and, for a direct
plan, the device's path generation. A summary counts for the regular connection
when the reported plan was served only on a regular transport. It counts for the
device's direct connection when the plan was served only over the direct path and
the device's path is still at that generation, and for no connection once the path
has been replaced. It counts for no connection when the attempt holds no current
attribution for the plan (a row written before the attribution existed, or moved
by an older server version), does not hold the reported plan, or holds it on more
than one transport or path generation. The summary itself is still recorded and
counted in the metrics.

The admin device detail adds optional `connections`. Each entry has `id`, an
opaque connection identifier, `connection` (`local`, `remote`,
`provider:<name>` or `direct`), nullable `probe` (with
`lower_bound`), nullable `playback_sample`, nullable `learned_limit` and
nullable `plan_summary: {plan_id, reported_at, diagnostics}`.
`DELETE /api/v2/admin/devices/{user_id}/{device_id}/connections/{connection_id}/learned-limit`
needs acting-admin authority and returns 204. Both resets clear only the
learned limit and keep the probe and plan summary.

## Media transport

A client that holds a direct-connection enrollment names the path it wants for
the media with `media_transport`: `regular` (also the meaning of a missing field)
or `direct`. The field is optional on the `startPlayback` and `replanPlayback`
bodies and a query parameter of `getPlaybackBandwidthProbe`. Any other value is
`422`. A request without a device in `X-Silo-Device-Id`, a device without an
enrollment, and a request while direct connections are off plan as `regular`. The
[direct connections API](direct-connections-api.md#media-transport) states the
client rules.

- Every v2 `playback_plan` carries `media_transport`. It is `direct` only when
  the request asked for `direct` and the API host serves the media over a live,
  confirmed direct path. A media proxy never serves `direct`, so a plan whose
  media a proxy serves says `regular`. A replan that reuses its session's
  transport, and a seek re-anchor, keep the session's value.
- The server learns a limit and a reading for each connection. A `direct` plan
  uses the device's direct connection and a `regular` plan uses its regular
  connection, so a slow direct path does not lower the limit of the regular one.
  The admin connection list labels a direct connection `direct`. The
  `GET /api/v2/playback/connection` read reports the regular connection the
  request arrives on.
- A device enrolled with `connection_path` `direct_only` gets no media proxy
  origin from start, replan, seek or the probe redirect: the API host serves its
  media. Where the operator's `proxy_only` egress for every delivery leaves it no
  legal route, the start or replan ends in the final `routing_policy_unsatisfied`;
  a start or replan whose enrollment cannot be read answers `503` with
  `Retry-After` and stores no decision. A replay of an earlier start or completed
  replan whose stored decision a proxy serves (an absolute primary `stream.url`)
  answers the retryable terminal `replacement_required` in the usual `201` or
  `200` once the device is `direct_only`, and `503` with `Retry-After` when the
  enrollment cannot be read; a replayed decision on a relative URL, which the API
  host serves, is returned as stored. The existing session is untouched. A seek of
  a session whose plan is `direct` is planned without proxy shapes and stays on the
  API host.
- The probe sends the header `Silo-Connection-Receipt` with the bytes when the
  request names its device. The receipt names the account, the device, the host
  and the connection class that carried the bytes, and lasts 2 minutes. A media
  proxy sends a `regular` receipt for a probe token that names a device. For a
  device that holds an enrollment, the redirect to a proxy needs a proxy that
  advertises `connection_receipt_v1`; without one the answer is
  `503 dependency_unavailable`.
- A client that runs the paired test sends the probe once per
  `media_transport` and returns each receipt as `connection_receipt` with the
  result. While direct connections are on, an enrolled device that sends none
  gets `422` at `body.connection_receipt` with code `missing`. A receipt that is not the probe
  host's for this account and device gets code `invalid`. An expired receipt, and a
  direct receipt of an earlier path, answer `204` and record nothing.
