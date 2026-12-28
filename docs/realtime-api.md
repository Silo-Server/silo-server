# Realtime API

`GET /api/v2/events/capabilities` describes the shared event subscription
protocol. It requires an authenticated account; no active profile is required.
`allowed` is true for a current access-token login session, for an
administrator's `admin:monitor:read` API key sent with no profile, and for a
user API key holding `catalog:read`, `watch:read` or `notifications`, the callers that may mint
an events socket ticket.
When the event service is unavailable, the capability response remains `200` with `state: not_configured` and `allowed: false`.

The response contains `schema_version`, `subscribe_frame`, `declared_channels`,
`subscribe_grace_period_seconds`, `max_requested_channels`, and `channels`.
These values come from the same implementation as the event socket's enforced
subscription limits. `channels` lists client
channels independently of the caller's role. The socket hello frame determines
which channels that connection may actually subscribe to. Internal plugin
channels are excluded.

This read creates no ticket or connection and does not grant access to a
channel. It describes the subscription protocol, not a socket authentication
credential or a guarantee that the socket is available.
Socket authorization and ticket issuance are separate contracts. Current first-party web, Apple, and
Android callers do not consume this capability read; Jellyfin has no matching
native realtime discovery operation.

## Message compression

Every realtime socket (events, playback control, Watch Together, admin logs,
and the Jellyfin-compatible `/socket`) accepts the `permessage-deflate`
extension (RFC 7692) when the client offers it, without context takeover in
either direction. A client that does not offer it receives uncompressed frames.
A socket's message size limit applies after decompression: a client message
that inflates past it closes the connection with `1009` (message too big),
as an oversize uncompressed message does.

## Session-bound socket handshake

`POST /api/v2/events/ws-ticket` delegates a current access-token login session
for one connection. Credentials without a bounded access-token expiry cannot
mint this proof, and an API key mints only as described in
[API-key handshake](#api-key-handshake). A profile is optional; when present, its ownership
and PIN proof must validate. The ticket is opaque, expires within 30 seconds,
and binds the account, login session, account role, profile proof and resolved
access policy. The response includes `ticket`, `expires_in`,
`max_connection_seconds` (300), and `protocol` (`silo.events.v2`). It is not cached.
Minting is naturally idempotent in effect: extra credentials are harmless
orphans that expire, so shared session refresh may retry the mint. A consumed
credential is never reused for reconnects.

Connect to `GET /api/v2/events/ws` with exactly these offered subprotocols,
in order: `silo.events.v2`, `silo.ticket.<ticket>`. The server selects only
`silo.events.v2`, never the credential-bearing entry. Neither bearer tokens nor
tickets belong in the URL. Only the `channels` query selection is needed for
clients using declared subscriptions. Request bodies are refused. Any Origin is
accepted, or none: a page on another origin, a packaged app's `null` or app-scheme
Origin and a native client all need the same ticket (see
[native-raw-handshakes.md](architecture/native-raw-handshakes.md#websocket-origin)).
Malformed upgrades do not consume valid tickets.

Consumption is atomic through Redis `GETDEL`. A Redis failure fails closed.
Without Redis, tickets are process-local and require affinity to the minting
node; restarting that node invalidates them. The events and admin log stream
sockets keep their tickets under one Redis prefix, so each ticket names the
socket it was minted for and the other socket refuses it.

Admission rechecks the current session, enabled account, account role and viewer
policy/PIN proof. An admin account receives the administrator channels only while
it is the acting admin (see [api-contract.md](architecture/api-contract.md)): as
its primary profile, or with no profile while no profile on the account has a PIN
or an access limit. Any other profile, and a profile-less session on a household
that requires a profile, gets the user channels.
Connections end at access-token expiry or after five minutes, whichever comes
first. Current session/account/profile policy is rechecked every 15 seconds;
a failed check closes the connection, with a two-second bound on authority
lookups. Every such close carries a close code that says what to do next (see
[Close codes](#close-codes)). This is bounded revocation detection, not an
instantaneous revocation guarantee.

The selected message protocol retains the existing event frames (`hello`,
`subscribe`, `subscribed`, `snapshot`, `event`, `error`) and per-channel payloads,
plus the server-sent `access_changed` frame described below.
The shared event implementation still applies channel eligibility, the subscribe
grace period, inbound frame limits, snapshots, ping/pong and delivery filtering.
The handshake version does not rewrite another domain's event payload.
Web consumers capture account/profile authority before minting and discard
connection results and frames after that authority changes. When a mint or a
connection fails, the web app retries after 1 second, doubling to 30 seconds,
with up to half of each wait taken off at random, and never sooner than a
refused mint's `Retry-After` (capped at 60 seconds). A connection that receives
`hello` starts the next reconnect from 1 second again. Some closes set their own
wait instead (see [Close codes](#close-codes)): after `4001` the web app
reconnects at once, after `4002` it refreshes the session and waits 30 seconds,
and after `4004` it waits 5 seconds. A `profile_required` rejection of the
notifications channel reconnects on its own backoff of up to 5 minutes.

### API-key handshake

A monitoring tool authenticates with an API key instead of a login session. An
API key holding the `admin:monitor:read` scope may call
`POST /api/v2/events/ws-ticket` with no `X-Profile-Id`. A key that also holds an
event scope (`catalog:read`, `watch:read` or `notifications`) and names a profile
opens the socket as a [user key](#user-keys) instead. Any other key, including a
monitoring key without an event scope that sends a profile, is refused with
`403 permission_denied`.
The key's account must be an enabled administrator that the acting-admin
decision admits with no profile (API keys are exempt from the household
profile requirement, as at the HTTP admin routes). The ticket binds the key, its
account, its configuration revision and the events socket, and the response
carries `max_connection_seconds` (14400). The handshake is the same as for a
login session.

A key connection may subscribe to `sessions`, `catalog` and `downloads` only; the
hello frame's `available_channels` lists exactly those, and other declared
channels come back rejected. Jobs and scans carry artifact URLs, request payloads
and library paths, which the monitoring scope never reads. The admin log stream,
playback-control, Watch Together and Apple push sockets stay login-only.

The connection ends after four hours. Every 15 seconds it rechecks that the key
exists with the same owner and revision, still holds `admin:monitor:read`, and
that its account is enabled, still an administrator, and still admitted by the
acting-admin decision. Deleting the key or disabling or deleting the account
closes the connection with `4002` `credential_invalid`. Editing the key (any change to its scopes, label or rate tier
advances its revision), demoting the account, or an acting-admin refusal sends
`access_changed` (see [Access changes](#access-changes)); the tool mints a new
ticket, which a key that lost the scope or an account that lost the admin role
cannot do.

#### User keys

A user key (see [User keys](api-keys-api.md#user-keys)) opens the events socket
when it holds `catalog:read`, `watch:read` or `notifications`; any other user key is refused with
`403 permission_denied`. A key holding `admin:monitor:read` as well is a user key
only when it names a profile; with no profile it opens the socket as a monitoring
key. The ticket names the key, its configuration revision,
the profile the request acted as, and that profile's resolved access policy. A
profile key always acts as its profile. An account key acts as the profile it
names in `X-Profile-Id`, or as none. The connection holds the user role
whatever its account's role is, so it never receives administrator events.

Channels follow the key's scopes, and the hello frame's `available_channels`
lists exactly these:

| Scope | Channel |
|---|---|
| `catalog:read` | `catalog` |
| `watch:read` | `user_state` |
| `notifications` | `notifications` |

`user_state` delivers only the acting profile's events, so a connection minted
with no profile receives none, and `notifications` is rejected with
`profile_required` on such a connection. `user_settings` and `history_import`
have no user scope and come back rejected.

The connection lasts up to four hours (`max_connection_seconds` 14400) and is
rechecked every 15 seconds. Deleting the key or its profile, or disabling the
account, closes it with `4002` `credential_invalid`. Editing the key, or a change to the profile's access policy,
sends `access_changed`; the tool mints a new ticket.

### Personal event recipients

The event socket restricts `user_state` to a positive account ID
matching the connection and a non-empty profile ID matching its bound profile.
`user_settings` requires the same account match; a non-empty event profile must
match the bound profile, while an empty event profile reaches that account's
connections for account-scoped settings changes. These rules also apply to
administrator connections. Notifications retain their exact account/profile
match and require a profile-bound subscription.

One `user_settings` event is addressed to every viewer instead: an
administrator-default change (`scope: "default"`, see
[settings-api.md](settings-api.md)) names no account or profile and reaches
every connection subscribed to `user_settings`, bound or unbound, including a
remote-playback handoff. Like other settings events it carries the key and
scope, not the value. The server marks it for every viewer explicitly, so a
personal event that lacks its account still reaches no one. In a cluster, the
event reaches every viewer only once all nodes run a server that sets and
honors that marker.

An unbound socket can still subscribe to `user_state` and `user_settings`, but
receives only account-scoped and administrator-default settings changes from
those channels. A `user_state` producer without a profile, including an
unmanaged download's `download` event, reaches no socket. Settings events name
the changed key and scope; they do not carry its value. Channel eligibility,
snapshots and socket authority/lifetime checks are unchanged.

### Playback stop events

A playback stop that writes progress, history, or watched state for episodes
in the same file publishes a `user_state.changed` event on the `user_state`
channel after those writes. This includes stops through the Jellyfin-compatible
playback API. The event itself is delivered through the native events socket
to the account and profile that owns the play.

```json
{"type":"event","channel":"user_state","event":"user_state.changed","event_id":"01J…","timestamp":"2026-11-19T23:42:54Z","data":{"profile_id":"profile-1","content_id":"episode-1","series_id":"series-1","change":"progress","playback_stopped":true}}
```

`content_id` names the movie or episode that was playing. `series_id` is
present when the server resolves the episode's series. `playback_stopped` is
an optional boolean. Ordinary progress changes, including progress sync, omit
it. An already-settled replay that changes no watch state emits no event.

When `playback_stopped` is true, clients can refresh Continue Watching and
Next Up promptly instead of waiting for their ordinary progress refresh
interval. Read the current rows from the Home sections API. Socket delivery is
best effort, so clients should also re-read when they reconnect or return to
Home after being away.

### Catalog item changes

On the `catalog` channel, `catalog.item.changed` reports a change to one item.
Every subscriber receives `change: "metadata_updated"`. An administrator
also receives three changes that describe what the administrator catalog
listing (`listAdminCatalogItems`, see
[admin-catalog-api.md](admin-catalog-api.md#catalog-item-listing)) returns:

| `change` | When |
| --- | --- |
| `added` | The item gained a membership in `library_id` |
| `removed` | The item lost its membership in `library_id` |
| `files_changed` | One of the item's versions in `library_id` was added, removed (deleted, gone missing, or turned into an extra), moved or renamed on disk, or changed what the listing shows (size, resolution, codecs, tracks, container, bitrate, edition, or the item or library it belongs to) |

```json
{"type":"event","channel":"catalog","event":"catalog.item.changed","event_id":"01J…","timestamp":"2026-10-27T20:00:00Z","data":{"library_id":"3","content_id":"movie-tmdb-949","change":"added"}}
```

`library_id` is a string, like every native API identifier, on this event and on the
other `catalog` events (`catalog.library.changed`, `library.changed`,
`library.item_added`, `metadata.updated`). A `metadata_updated` change made
outside one library, such as an artwork edit, has no `library_id`.

`content_id` names a movie, series or episode. Books, podcasts and their
episodes produce none of these, except when one is deleted outright and its type
can no longer be checked; the listing never returns those ids. Changes are per
library: an item in two
libraries that leaves one gets `removed` for that library and stays in the
listing with the other in `library_ids`. A content ID change is `removed` for
the old ID and `added` for the new one. The events carry ids only. A consumer
fetches the named items with the listing's `content_ids` filter (up to 200 per
request) and treats an id the listing no longer returns as gone. Turning a
library off or on sends no per-item changes; it changes `library_ids` and which
items the listing returns, so re-list after the `catalog.library.changed` it
sends administrators, whose `reason` is `library_disabled` or `library_enabled`
and whose counts are zero. Metadata
edits arrive as `metadata_updated`, which names the item but not what changed. A
few repairs send nothing, such as merging duplicate series, which moves their
episodes to the surviving series; a mirror that must not drift re-lists
periodically.

Database triggers record these changes from every code path that writes library
memberships or files, so a rescan that rewrites rows without changing what they
show sends nothing. The server merges what is waiting per item and library: an
add followed by a removal sends nothing, a removal followed by an add sends
`added` (the re-created membership can have a new `added_at`), and an `added` or
`removed` absorbs the item's `files_changed`. To leave room in each connection's buffer for
other channels, the cluster publishes at most 32 of these changes every 100 ms,
about 320 a second, so a large library's first scan arrives over minutes.
Delivery is at most once, like every event on this socket. Changes still
unpublished after a day are dropped. After a reconnect, re-list the whole
catalog: `added_after` finds only new items, not file changes, metadata edits or
removals.

### Playback session lifecycle events

The admin-only `sessions` channel carries four events besides `sessions.replaced`:
`session.started`, `session.paused`, `session.resumed` and `session.stopped`.
`GET /api/v2/admin/sessions/capabilities` reports `lifecycle_events: true` when the
server sends them. Each event's `data` is:

- `session_id`, `seq`, `at` (the database clock when the transition was written,
  UTC milliseconds; it orders nothing, `seq` does) and `state`: `playing`, `paused`
  or `stopped`.
- `session` on a started, paused or resumed event: the session's row as
  `GET /api/v2/admin/sessions` returns it, with `lifecycle_seq` equal to `seq`.
  Absent when no server has a live row for it. It never carries `egress`; read
  that from the list with `include_egress=true`
  ([admin-api.md](admin-api.md#session-egress)).
- `end_reason` and `history` on `session.stopped`: the history entry the end
  recorded, as `GET /api/v2/admin/playback-history` returns it. Its figures are the
  stored ones, so a later history read agrees with the event. Its `profile_name` is
  resolved when the entry is read for the event, as that endpoint resolves it: the
  profile's current display name, the stored name when the current one is
  unavailable, or the profile ID when neither is known. A history read after a
  later rename can return a different name for the same entry; `profile_id` does
  not change.

The envelope's `event_id` is `playback-lifecycle:<seq>`.

`seq` comes from one sequence the database advances with each transition, so a
session's numbers rise in the order its transitions were accepted, whichever API
server published them; numbers are not contiguous and are only comparable within one
session. A native session's pause and resume follow the client's progress
sequence: a progress sample that arrives after a newer one changes nothing. A
pause or resume the player confirms over its control socket is a transition too,
unless progress accepted after the confirmation arrived already decided the state.
Jellyfin and Audiobookshelf reports carry no sequence and follow arrival
order. A session starts once and ends once; its id never starts again.

Delivery is at most once and nothing is replayed. A monitor reconciles:

1. On subscribe, and after each `sessions.replaced`, read every page of
   `GET /api/v2/admin/sessions`. The `sessions.replaced` frame and the channel's
   subscribe snapshot carry `data: null`; they are only the cue to re-read.
2. Per session id, the record with the higher `lifecycle_seq` or `seq` decides whether
   the session is live and whether it is paused. A row and an event with equal numbers
   carry the same state. Position and stream fields are observations: take them from
   the most recently received record.
3. A history entry with `end_reason` is final. When it carries `lifecycle_seq`, that
   number is higher than any its live session had; an entry without one was recorded
   before lifecycle numbers existed and counts as number 0 for ordering, but is final
   all the same.
4. A session missing from a complete list, with no ended history entry yet, is moving
   between servers or about to be ended by the cluster sweep. Keep it open and read
   `GET /api/v2/admin/playback-history?ended_after=…` until its entry appears; every
   session announced by `session.started` (native or Jellyfin) gets one within its idle
   grace plus one sweep interval (15 seconds) while an API server runs, longer only
   while a backlog of more than 100 sessions per server drains
   ([playback lifecycle](architecture/playback-lifecycle.md)).

Rows and entries without `lifecycle_seq` (sessions that started before the server
recorded lifecycle transitions) count as number 0. During a rolling deploy, servers
that predate lifecycle events send none.

### Download changes

The admin-only `downloads` channel carries `download.changed` for managed
(device) downloads: when one is registered, changes status or is registered
again at a new revision (preparation finishing or failing, the device's own
status reports, a revocation), when a catalog merge moves it to another
title or episode, and when it is removed (the device
deletes it, a revoked row is purged, or its account, profile or title is
deleted). `GET /api/v2/admin/downloads/storage/capabilities` reports
`change_events: true` when the server sends them. Ephemeral web downloads, which
no administrator route lists, send none. The per-user `download` event on
`user_state` is unchanged.

```json
{"type":"event","channel":"downloads","event":"download.changed","event_id":"download-change:812","timestamp":"2026-11-19T02:30:00.120Z","data":{"download_id":"3f6c…","user_id":"12","profile_id":"8d1e…","device_id":"ios-5B2…","content_id":"series-tvdb-81189","episode_id":"episode-tvdb-349232","status":"downloading","change":"changed","at":"2026-11-19T02:30:00.064Z"}}
```

`data` holds identifiers and state only, every id a string: `download_id`,
`user_id`, `profile_id`, `device_id`, `content_id` (the movie, or the series of
an episode), `episode_id` (absent for a movie), `status` (as the admin download
rows report it; for `removed`, the status the row had), `change` (`created`,
`changed` or `removed`) and `at`, when the change was written, UTC milliseconds.
A failure is `changed` with `status: "failed"` and a revocation `changed` with
`status: "revoked"`. Events never carry prepared-file ids, URLs, storage keys,
paths, error text or revocation reasons; read those, where the caller may, from
the admin download routes.

The channel's subscribe snapshot is `null`. On subscribe and after a reconnect,
re-read `GET /api/v2/admin/downloads/entries` (or
`GET /api/v2/admin/users/{id}/downloads`). Database triggers record the changes
from every code path that writes a managed download, so an event is published
only after its write commits; every API server drains them, at most 32 every
100 ms across the cluster, and each reaches sockets on every server. Delivery is
at most once; changes still unpublished after a day are dropped. Two changes to
one download written close together can arrive out of order and can share an
`at`, which has millisecond precision. The envelope's `event_id` is an opaque
identifier and carries no order. Treat an event as a sign that the download
changed, and read its current state from the admin routes.

### TV channel changes

The `tv` channel tells a profile that its TV lineup or guide changed. It
carries two events for that, and each has the same body: the receiving
profile's `lineup_revision`, the opaque value the channel list, the collection
list, the guide and tune also return. Neither names a channel, a collection or
a program. A third event, `tv.session_ended`, is about one of the profile's
own live sessions and is described at the end of this section.

```json
{"type":"event","channel":"tv","event":"tv.guide_changed","event_id":"01KAC5…","timestamp":"2026-12-03T04:10:00.120Z","data":{"lineup_revision":"3f6c1d0a9b8e4c57a1d2e3f405162738"}}
```

- `tv.guide_changed`: programs changed on at least one channel the profile sees
  (a schedule was rebuilt); or an administrator created, edited or deleted a
  channel and that changed what the profile sees; or the profile became, or
  stopped being, a child profile; or a change to its collections gave the
  profile its first channel or took its last. Read `GET /api/v2/tv/capabilities`
  again: the profile may have gained or lost Live TV. Also sent to every
  subscribed profile when an administrator turns TV channels on or off or live
  channels return after an outage, and when the connection finds on its own that
  the profile's revision is not the one it last sent (see "Delivery" below).
- `tv.collections_changed`: the profile's collections, favorites or hidden
  collections changed: its own write on another device, an administrator's edit
  to a collection it is offered or allowed that moved its `lineup_revision`, or
  a change to the collections granted to it.

The body is `null` in one case: TV channels were turned on or off, or live
channels returned, and the server could not read the profile's revision. Treat
`null` as a revision other than yours.

On either event, compare `lineup_revision` with the one you hold. If it
differs, reload the channel list and the collections and drop guide pages and
guide cursors (a cursor from the old revision answers `400 invalid_cursor`).
On `tv.guide_changed` drop cached guide pages and re-tune even when the
revision is the same: a schedule change does not move it. A read that answers
`409 capability_disabled` after an event means TV channels were turned off.

Several changes made close together arrive as one event. When they would have
been both kinds, the one event is `tv.guide_changed`, so the handling above
covers them: it reloads the lists when the revision differs.

`tv` requires a connection bound to a profile, as `notifications` does; an
unbound connection is refused the channel with `profile_required`. It is
offered to every signed-in account and to no API key or remote-playback
handoff. The subscribe snapshot is `{"lineup_revision": "…"}`, the profile's
revision when the subscription began, or `null` when the server could not read
it; reload on `null`, and on a revision other than yours. After a `null`
snapshot the connection keeps trying, and sends `tv.guide_changed` with the
revision once it can be read.

The snapshot does not say whether a schedule changed while you were not
subscribed: the revision does not follow the schedule. On every snapshot,
after a reconnect included, drop cached guide pages and re-tune, whatever the
revision.

Events are per profile. What the server publishes internally is a cue that
names the channels or collections that changed; a cue is never forwarded.
Each connection decides it against the receiving profile's own projection, so:

- A change to a channel or collection the profile does not see sends that
  profile nothing: no frame, not an empty one. This covers an administrator's
  edit or delete, a schedule rebuild, a collection another profile was
  granted, and another profile's favorites and hidden collections, a sibling
  profile's included. An administrator's own connection follows the same rule
  for its profile.
- A profile is sent an event for a cue only when the cue names a channel that
  is in the profile's lineup, or a collection the profile is offered or allowed
  and sees a channel of, before or after the change, or is addressed to that
  profile, or is the one for the on/off switch or for live channels returning.
  A profile whose revision moved for some other reason is not told on such a
  cue: an edit it cannot see never decides when it hears of anything.
- A profile's own favorite or hidden-collection write reaches that profile's
  other connections only. A write that changes nothing sends nothing.
- What is not hidden: a profile that sees a channel is told when that
  channel's schedule was rebuilt, even if the rebuild only moved programs the
  profile may not play. The guide already shows that profile the time such
  programs take.

#### Delivery

An event is delayed on purpose. A connection waits between 0.5 and 1.5
seconds after the first cue, folds the cues that arrive meanwhile, and reads
the profile's lineup once for all of them. So a burst of changes costs each
connection one read per wait, not one per change, and the last change of a
burst is always covered by an event.

Delivery is at most once, and a connection recovers from a lost cue by
itself:

- When the server dropped a cue for a slow connection, that connection reads
  the profile's revision again 2 to 10 seconds later and sends
  `tv.guide_changed` if it is not the one it last sent.
- Every connection also checks its profile's revision with no cue, every 5 to
  15 minutes. This covers a cue lost between servers. It costs one lineup read
  per subscribed connection per check.
- A lineup read that fails is tried again, after 1 to 3 seconds at first and
  up to a minute apart, and the cues it was for are decided then.

These checks compare the revision, which does not follow the schedule. A lost
cue for a schedule rebuild is therefore not recovered by them: a client's
guide pages stay as they were until it reloads them, and tune always answers
from the current schedule. A reconnect covers every gap, handled as the
snapshot paragraph above says.

The server publishes nothing while TV channels are turned off, apart from the
event for the switch itself.

`tv.session_ended` tells a profile that the server ended one of its live TV
sessions for a reason other than the player's own stop:

```json
{"type":"event","channel":"tv","event":"tv.session_ended","event_id":"01KAC5…","timestamp":"2026-12-06T18:04:50.120Z","data":{"session_id":"…","reason":"signed_out"}}
```

`reason` is the session's `end_reason` as
[the TV API](tv-api.md#heartbeat-state-and-the-end) lists it. Unlike the two
lineup events it is not decided against a lineup or folded with others: the
server publishes it addressed to the session's profile, and it reaches that
profile's connections as it is and no other profile's, account's or
administrator's. A player holding that session stops; one that misses the
event learns the same from its next fetch or heartbeat. It is sent with TV
channels turned off too, since turning them off is one of its causes.

`tv_admin` is admin-only, as `downloads` is, and refused to every other
connection as `forbidden`. Its subscribe snapshot is `null`. It carries three
events, none of which holds an address, a credential or an error's text:

- `tv.source_updated`: a live source or a guide source was created, edited or
  deleted, or a refresh of it finished. The body is
  `{"kind": "source" | "guide_source", "id": "…"}`, with `"deleted": true`
  for one that no longer exists. Read the source again.
- `tv.capacity_changed`: the streams in use changed. The body is `null`; read
  `GET /api/v2/admin/tv/streams`. At most one is sent a second.
- `tv.admin_lineup_changed`: a channel or a collection changed while TV
  channels are turned off. No viewer is told of anything then; this tells the
  other servers that their copy of the admin channel list is behind. The body
  is `null`; read the list again.

### Access changes

When the recheck finds that the login session is still valid but the access the
ticket was minted under has changed, the server sends one text frame and then a
close frame:

```json
{"type":"access_changed"}
```

The close code is `4001` with reason `access_changed`. Access has changed when
the account role, the effective role (an admin account's connection stopped or
started being the acting admin, for example its profile stopped being the
primary profile or the household gained a PIN), or the fingerprint of the resolved viewer
scope differs from the ticket's, or the profile is no longer verified. The
scope covers the visible libraries, content-rating limits, playback-quality and
bitrate limits, and `access_policy_revision`, which a group move, a permission,
role or quality change, and a group quality edit all bump. It also covers the
profile's metadata-language and hidden-library preferences and the server's
unrated-content setting, so changing those sends the signal too. A revoked or
expired login session and a disabled or deleted account close the connection
with `4002` `credential_invalid` instead, with no frame.

On either the frame or the close code, a client refetches the data the viewer's
access decides (libraries, home sections, search, item details, collections,
and the account's own permissions) and reconnects at once with a newly minted
ticket; no backoff is needed. If the ticket mint, or any other request, answers
`403` `profile_verification_required`, the profile token no longer verifies
the profile and the client returns to profile selection or PIN entry. An access
change does not cause that by itself: a profile token is bound to the profile's
own PIN, so only a change to that PIN ends it. Clients
that ignore unknown frame types and close codes keep today's behavior: they
reconnect and pick up the new access on their next requests. Playback that
already started keeps its stream token until the next start.

After a role change the access token the client holds was minted under the old
role, so the ticket mint for the reconnect answers `401` `token_refresh_required`
(see [auth-api.md](auth-api.md#access-tokens-after-a-role-change)). The client
refreshes the session, mints the ticket again with the new token, and does not
sign out. The new ticket carries the new role, so the socket does not close
again for the same change.

The admin log stream, playback-control and Watch Together sockets close with
`4001` and no frame when the access check fails.

### Close codes

When the server ends a socket because of the credential it was opened with,
it sends a close frame with one of these codes and reasons, then waits up to one
second for the client's close reply before dropping the connection. The events,
admin log stream, playback-control and Watch Together sockets all use them.

| Code | Reason | Cause | What the client does |
|---|---|---|---|
| `4001` | `access_changed` | The credential still holds, but the access the ticket was minted under changed (see [Access changes](#access-changes)). | Refetch access-dependent data, mint a new ticket and reconnect at once. |
| `4002` | `credential_invalid` | The API key was deleted, the account was disabled or deleted, the login session was revoked or expired, or the profile was deleted. | Do not reconnect with the same credential. A login client refreshes its session, which fails for a revoked one; a monitoring tool needs a new key. |
| `4003` | `lifetime_ended` | The connection reached `max_connection_seconds`, or the access token it was opened under expired. | Mint a new ticket (refreshing the access token first if needed) and reconnect. |
| `4004` | `authority_unavailable` | The server could not recheck the credential: a lookup failed or took longer than two seconds. Nothing is known to have changed. | Reconnect with backoff, with the same credential. |

On the events socket, `4001` follows an `access_changed` text frame; the admin
log stream, playback-control and Watch Together sockets close with `4001` and no
text frame, and no other code comes with one. A failed
lookup never closes with `4002`, so a client can treat `4002` as final.
Likewise a ticket mint whose check fails answers `503 dependency_unavailable`
with `Retry-After` rather than `403`, and an upgrade whose credential cannot
be checked answers `503` rather than `401`. A ticket store failure during the
upgrade still answers `401`; mint a new ticket.

Other closes keep their standard codes: `1008` (policy violation) for a
missing subscribe or a malformed frame, and `1009` for an oversized message. A
connection whose peer stops answering pings, or whose server process goes away,
ends without a close frame (`1006` at the client). Two closes still send no
frame: a playback-control lane that a newer connection from the same owner took
over, or whose session or installation no longer matches, and a Watch Together
connection whose room can no longer be read.

### Owner-bound playback control handshake

`POST /api/v2/playback/sessions/{session_id}/control/ws-ticket`
(`createPlaybackControlSocketTicket`) delegates the caller's current access-token
login session and verified profile proof to one control handshake for one
playback session. The body's `installation_id` is optional: send the value
`getPlaybackCapabilities` returned, and it must equal this server's installation.
Minting checks, in order: a bounded
login session; the current session, enabled account, role and viewer/PIN proof;
that the playback session exists in the session manager and belongs to the
caller's account and profile (`403 permission_denied` when it belongs to someone
else); and that a presented `installation_id` matches the server's
(`409 conflict`). A session the manager does not hold is read from its durable
playback attempt, because a restart empties the manager. If the caller's attempt
is still live, this replica tries to restore the session for control under the
same id from its stored recipe and mint the ticket (see
[restart-resilient playback](architecture/restart-resilient-playback.md#control-requests-after-a-restart)).
Otherwise, for the session's owner, the error response covers three cases:

- the attempt was stopped (by the player, an administrator, expiry, an abort
  or the paused timeout): `410 playback_session_ended`, or
  `410 playback_session_paused_timeout` when the paused timeout ended an
  attempt that listed client feature `paused_timeout_v1`
  ([protocol v3 §6.3](architecture/playback-protocol-v3.md)). The session is
  gone for good, so the client stops minting and does not retry;
- the attempt is still live and this replica cannot restore the session (no
  recipe is stored for its current plan, for example without Redis):
  `503 dependency_unavailable` with
  `Retry-After`. Retry the mint later; the player's next media request may
  rebuild the session;
- no attempt exists, or it has expired: `404 not_found`.

A caller that is not the attempt's account and profile gets `404 not_found`,
the same as when no attempt exists, so a session's state is not disclosed to
anyone else. A durable store that cannot be read answers `503` too. A lane
already held by a different account, profile or installation is also `409`. The
response carries `ticket`, `expires_in` (at most 30 seconds),
`max_connection_seconds` (14400) and `protocol` (`silo.playback-control.v2`).
It is not cached. Minting is naturally idempotent in effect: extra credentials
expire unused.

Connect to `GET /api/v2/playback/sessions/{session_id}/control/ws`
(`connectPlaybackControlSocket`) offering exactly `silo.playback-control.v2`
then `silo.ticket.<ticket>`; the server selects only the protocol. Neither
bearer tokens nor tickets belong in the URL, request bodies are refused, and any
Origin is accepted, as on the events socket. Malformed upgrades do not consume
the credential. At upgrade the
credential is consumed atomically (Redis `GETDEL`; process-local without
Redis), login authority is re-validated, and ownership and installation are
re-admitted against the credential's captured binding: a binding that moved
since minting is `409` and the credential is spent. A credential presented for
another session is `403`. If this replica does not hold the session, it tries to
restore it the same way as during minting; an ended or unknown session is `404`,
and one it cannot restore is `503`.

The connection is the session's single realtime lane. A reconnect resumes the
lane only for the same account, profile and installation: it takes the lane
over and the superseded connection is closed, so its later ack and result
frames are never routed. Ack and result frames are applied only while the
receiving registration still owns the lane, through the existing command
tracker and stop-completion paths. A `completed` result for `pause` or
`unpause` sets the session's pause state at once, so the administrator session
views show it without waiting for the player's next progress report. Replaying
already accepted progress does not undo a confirmation; progress accepted after
its receipt supersedes a queued confirmation. A completed stop or terminate ends
session authority before ordered watch-provider finalization. Login authority and session ownership are
re-checked every 15 seconds and the connection ends when either is lost, at
access-token expiry, or after four hours, with the close codes in
[Close codes](#close-codes). The frames are `hello`, command,
`ack`, `result` and event. A client message larger than 64 KiB closes the
connection with `1009` (message too big).

`GET /api/v2/playback/sessions/control/capabilities` reports `available` and
`protocol`, an empty string when this server does not serve the handshake. The web
player mints under captured profile authority for every connection, offers the
protocol pair, and discards frames once that authority changes. It stops minting
after any `410`. Any other refused mint is retried under the
same authority with a backoff that grows to one attempt every 30 seconds, and
never sooner than the refusal's `Retry-After` (capped at 60 seconds).


### Suggestion reads and vote membership

`GET /api/v2/watch-together/rooms/{room_id}/suggestions` requires login/profile
credentials and the matching signed room access token in `X-Room-Token`. The room
proof binds the room, account and profile; it does not replace login authority.
The response is `{items, page}` with string identifiers and UTC timestamps.
`limit` and opaque `cursor` bound a live traversal ordered by creation time then
suggestion ID. Cursor scope includes account, profile, access policy, room and
page size. Vote changes do not move suggestions across the cursor. Concurrent
creation/deletion is not a snapshot; clients refresh to reconcile live changes.
Room lifecycle and the room websocket have their own operations, described below.

HTTP suggestion reads return the requesting profile's authoritative
`voted_by_me`. Room socket `suggestions_update` frames carry common room
rows and tallies, with every `voted_by_me` set to `false`. That socket field is
non-authoritative: clients retain their own vote membership or refresh it through
the authenticated HTTP read. Local and cross-node broadcasts use the same shape;
each receiving API node with viewers reads the common list once, outside the
room mutex, and sends it to its current connections.

`POST` and `DELETE` on
`/api/v2/watch-together/rooms/{room_id}/suggestions/{suggestion_id}/vote` use the same
authority and return bodyless `204` for the requested vote membership, including
an already satisfied state. Repository membership and tally changes remain one
transaction. Existing no-op handling precedes list reads and broadcasts; actual
changes retain the existing room broadcast path. Opposing votes have no generation
ordering. A closed room returns `409`; a missing room or suggestion returns `404`.
An error after a database commit does not prove that the vote was unchanged.

The web adapter drains bounded pages under one captured authority and sorts the
completed list by votes for display. After a vote receipt it reloads under that
same authority; it does not replay or retarget a mutation after authentication or
profile changes. Suggestion creation, deletion, promotion and room policy are
separate operations.

`DELETE /api/v2/watch-together/rooms/{room_id}/suggestions/{suggestion_id}`
requires the same login/profile and `X-Room-Token` proof. Only the room host or
original suggester, matched by both account and profile, may delete the entry.
Success returns bodyless `204`. Missing suggestions, including repeated deletion,
return `404` before list reads or broadcasts. Current creation never reuses IDs,
so repeating deletion cannot address a replacement entry. The existing domain
service retains its deletion and broadcast path. A failure after deletion does
not establish that the entry still exists.

The existing web delete action sends once, surfaces errors including `404`, and
reloads the bounded list only after success under the original captured authority.
It does not replay after a lost response or authentication error. Suggestion
creation and promotion are separate operations, described below.

### End a Watch Together room

`DELETE /api/v2/watch-together/rooms/{room_id}` (`closeWatchTogetherRoom`) requires authenticated profile authority and the demo guard. The existing service checks both the host account and host profile. A guest room token does not authorize closing; this operation does not require room proof in addition to host identity.

Success returns bodyless `204` after the existing room-close service completes. Non-host authority returns `403`, a missing room `404`, an already-ended room `409`, and unavailable service `503`. Natural-idempotent classification describes convergence on ended state, not a promise that every repeated request returns `204`. The actual web action sends once without authentication replay and fences original authority before dispatch, after receipt and before completion feedback. It does not optimistically mark the room ended or automatically retry an uncertain close.

The owning service retains persistence, host/wait timer cleanup, local connected-member `room_closed` dispatch with the existing `host_left` reason, and live-room removal. The committed close is published; other API servers refresh the room and send `room_closed` to their own connected members. It does not cancel already-dispatched playback. Room creation, joining and the room socket are separate operations, described below.

### Read a Watch Together room

`GET /api/v2/watch-together/rooms/{room_id}` (`getWatchTogetherRoom`) requires authenticated profile authority and existing room proof in `X-Room-Token`. It fails closed when the room/token service is unavailable. Proof must match the exact room, account and profile. Invalid proof returns `403`, missing room `404`, closed room `409`, and unavailable service `503`.

A successful no-store `200` returns `room` and renewed `room_access_token`. The snapshot preserves selection, playback anchor, host/member roles and permission fields. IDs are strings; the anchor time is a typed UTC instant. Renewal retains the existing room/account/profile token semantics. This token is not a session-bound socket credential and does not grant account authentication.

The existing web initial-room read sends proof only in the header, captures authority before dispatch, rejects stale success and failure, validates identities before converting to the existing UI model, and fences publication against room-effect cancellation and authority replacement. Closed-room conflict is terminal.

### Set guest transport policy

`PATCH /api/v2/watch-together/rooms/{room_id}/policy` (`updateWatchTogetherRoomPolicy`) requires authenticated profile authority, the demo guard and both the host account and profile. Its body contains `guest_control_policy`: `host_only` or `guest_play_pause`. To allow seeking and manual skips, explicitly include `guests_can_seek:true` with `guest_play_pause` on servers advertising `party_upgrades`. Omission or `host_only` clears the extra grant. This host action does not require guest room proof. Invalid policy returns `422`, non-host authority `403`, missing room `404`, closed room `409`, and unavailable service/token configuration `503`.

Success returns a no-store `200` room snapshot and renewed existing room proof. The owning service retains generation-based persistence and local snapshot broadcasts. If a competing writer wins the generation check, it can return the refreshed winning snapshot without retrying or broadcasting the failed write. Clients must use that returned policy rather than assuming the requested value was stored. When the room ends at the requested policy, the server also saves it as the host profile's `watch_party.guest_control_policy` setting (see [settings-api.md](settings-api.md)), so the next room that profile hosts starts with it on every client. A write that loses the generation check to a different policy saves nothing. Concurrent saves are last-writer-wins. A failed save is logged and does not fail the request. Natural-idempotent classification describes the policy value; it does not promise an unchanged generation or suppress successful-write broadcasts.

The existing web toggle captures policy and authority, sends once without authentication replay, and fences authority, replaced room and superseded run before publication or feedback. It retains a newer currently held room generation when a policy response is older. Stale room/run failures do not report into the replacement context. It does not automatically read, rebase or retry a conflict/uncertain result. Proof renewal is not a session-bound socket credential.

### Resolve a room invitation

`POST /api/v2/watch-together/join` (`joinWatchTogetherRoom`) requires authenticated account/profile authority and the demo guard. Send `code` or `join_token` in the JSON body. Values are trimmed; a nonempty invite token takes precedence when both are supplied. Missing input returns `422`, missing room `404`, closed room `409`, and unavailable room/token service `503` before proof issuance.

Success returns a no-store `200` with the existing room snapshot and room/account/profile-bound `room_access_token`. HTTP joining resolves the invitation and issues proof; it does not connect a member, attach playback, or cancel the host-disconnect timer. Those effects belong to the separate socket lifecycle. Repeated resolution can issue a different proof and observe a newer room snapshot; natural-idempotent classification does not promise a stable credential or durable admission receipt.

The actual web code-entry and invite auto-join/retry actions copy input and capture authority synchronously, send once without authentication replay, and suppress navigation and errors after authority replacement, unmount, superseding request or invite replacement. The room proof is not session-bound; the room socket needs its own ticket. Room creation is a separate operation.

### Select room content as the host

`PUT /api/v2/watch-together/rooms/{room_id}/selection` (`selectWatchTogetherRoomItem`) requires authenticated profile authority, the demo guard and both the host account and profile. The body requires `content_id`; optional `file_id` and `library_id` are positive string IDs. Host selection does not require guest room proof. The existing resolver retains playable-content and access checks. Vote rooms reject direct selection with `409`; non-host authority returns `403`, missing room `404`, invalid selection `422`, closed room `409`, and unavailable service/token configuration `503`.

A changed selection retains the existing service behavior: reset playback anchor to zero and paused, enter waiting with resume-on-ready, advance selection revision and generation, clear prior member playback-session/readiness/buffering/ignore-wait state, and broadcast the room snapshot across connected API servers. The writer locks the authoritative database row and compares resolved content, file and library identity before any reset. An identical current selection preserves anchor, revision, generation, member readiness, waiting timer and broadcasts. That no-op applies only while the room is playing: selecting the item a lobby has merely staged starts it, because staging is not playback. This is a current-state no-op, not a historical replay receipt: after a different intervening selection, the old request can select its content again. The operation remains non-retryable. A competing generation writer can cause the service to return its refreshed winning snapshot without replaying the failed selection. Clients must use the returned snapshot.

The actual web action captures input and authority, sends once without authentication replay, and fences replaced authority, room and request run before publication. A newer held generation is retained only for the same room. Stale receipts do not clear the candidate or display completion feedback. There is no automatic read, rebase or retry after an uncertain result. Success returns the existing room snapshot and renewed room/account/profile proof; that proof is not a session-bound socket credential. A no-op refresh from another node adopts a newer selection revision locally and discards readiness belonging to the prior selection. Room coordination across API servers is described in [Watch Party synchronization](architecture/watch-party-synchronization.md).

### Stage room content without starting it

`PUT /api/v2/watch-together/rooms/{room_id}/staged-selection` (`stageWatchTogetherRoomItem`) requires authenticated profile authority, the demo guard and both the host account and profile. The body requires `content_id`; optional `file_id` and `library_id` are positive string IDs, resolved by the same playable-content and access checks as a direct selection. Vote rooms refuse staging with `409` (suggest instead); a room that is already playing refuses with `409`; non-host authority returns `403`, missing room `404`, invalid selection `422`, closed room `409`, and unavailable service/token configuration `503`.

A staged item is a lobby room whose `selected_content_id` is set. A changed selection keeps the room in the lobby, advances the room generation, refreshes the idle timestamp so the janitor leaves an active lobby alone, and broadcasts the snapshot across API servers. It never advances the selection revision, because that revision is the playback epoch and nothing has started. Staging different content clears every member's lobby ready state; re-staging the same content keeps it. The row update is guarded in SQL on generation, lobby phase and host-pick mode, so a stale node cannot stage into a room another node has started or switched. The operation is naturally idempotent: repeating the same resolved content, file, and library preserves the generation, idle timestamp, readiness, and broadcasts.

The web sends once under captured authority and uses the returned snapshot. A member cannot attach a playback session to a staged lobby; attach, transport and buffering readiness remain playing-only.

### Start the staged content

`POST /api/v2/watch-together/rooms/{room_id}/playback/start` (`startWatchTogetherRoomPlayback`) requires authenticated profile authority, the demo guard and both the host account and profile. It has no body: it starts whatever is staged. Nothing staged returns `409`; non-host authority `403`, missing room `404`, closed room `409`, and unavailable service `503`.

Start locks the authoritative row and performs the selection transition a direct selection performs: playing phase, waiting playback state, resume-on-ready, anchor reset to zero and paused, selection revision and generation advanced. Every member's attached session, buffering readiness, ignore-wait and lobby ready state is dropped as belonging to the previous epoch, and the waiting deadline is disarmed. A room that is already playing answers with its current snapshot unchanged, so a duplicate press cannot restart playback; a generation mismatch answers the same way. The operation is non-retryable: an uncertain result is read back, not replayed.

The lobby ready check is advisory. The server never gates start on it; the web counts connected guests and offers the same call as "start anyway" when some guests are not ready. Vote rooms start through suggestion promotion and do not show a lobby ready check.

### Stop playback without ending the room

`POST /api/v2/watch-together/rooms/{room_id}/playback/stop` (`stopWatchTogetherRoomPlayback`) requires authenticated profile authority, the demo guard and both the host account and profile. It has no body. Non-host authority returns `403`, missing room `404`, closed room `409`, and unavailable service `503`.

Stop locks the authoritative row and returns a playing room to the lobby: lobby phase, idle playback state, resume-on-ready cleared, anchor reset to zero and paused, selection revision and generation advanced. The selection columns are left alone, so the item that was playing is the lobby's staged item and the host can start it again or stage something else. Advancing the revision is what ends the playback epoch: every member's attached session, buffering readiness, ignore-wait and lobby ready state is dropped and the waiting deadline is disarmed, exactly as a start does. Members in the player see the room leave the playing phase and return to the room page. A room that is not playing answers with its current snapshot unchanged, so the call is naturally idempotent and a duplicate press cannot disturb the lobby it produced.

The server performs the same stop on the host's behalf when the item finishes: once the room's position is within two seconds of the playing file's duration, whether the host paused there at the end or the room's clock ran past it. The file is the room's selected file, or the host's attached file when the selection does not pin one; a file without a known duration never finishes this way. Clients need no new message: they see the same lobby snapshot a host's stop produces.

Ending the room (`DELETE .../rooms/{room_id}`) remains the way to dismiss everyone.

### Switch a lobby's selection mode

`PATCH /api/v2/watch-together/rooms/{room_id}/selection-mode` (`updateWatchTogetherRoomSelectionMode`) requires authenticated profile authority, the demo guard and both the host account and profile. The body contains `selection_mode`: `host_pick` or `vote`. A playing room refuses with `409`; non-host authority returns `403`, missing room `404`, an invalid mode `422`, closed room `409`, and unavailable service `503`.

Switching drops the staged item and every member's lobby ready state, advances the generation, refreshes the idle timestamp and broadcasts the local snapshot. Suggestions and votes are rows that outlive the switch: a room switched from voting to host picks can still promote any of them, and a room switched to voting starts with whatever was already suggested. Repeating the current mode is a no-op with no persistence or broadcast.

### Lobby ready over the room socket

A connected member sends `{"type":"lobby_ready","ready":true|false}` on the room socket. The server commits the flag in the shared runtime, broadcasts the snapshot, and answers `error bad_request` when the room is not in the lobby. Every member listed in `members[]` carries `lobby_ready`; it is always `false` once the room is playing. The flag is distinct from the buffering `ready` message, which still requires an attached playback session.

Lobby ready is persisted in the shared room runtime and included in snapshots across API servers. Staging different content, starting or stopping playback, and switching modes clear it in the same transaction as the room update. A stale node adopting that transaction preserves any ready flag subsequently saved for the current selection.

### Read member watch state for named content

`POST /api/v2/watch-together/rooms/{room_id}/member-state` (`queryWatchTogetherMemberState`) requires authenticated profile authority and room proof in `X-Room-Token` for the exact room, account and profile. The body carries `content_ids` (1 to 200). It is a POST-shaped read: the id set exceeds what a query string carries and the operation changes nothing, so it is classified naturally idempotent. Invalid proof returns `403`, missing room `404`, closed room `409`, an empty, blank or oversized id list `422`, and unavailable service `503`. The response is `no-store`.

The response lists `members` (connected across API servers, host first) and one `items` entry per distinct accessible requested id, in request order, with each member's `state` (`unseen`, `in_progress` with `position_seconds` and `duration_seconds`, or `watched`) and `on_watchlist`. Completed watch history is folded into `watched`. A series id is `in_progress` for a member when one of their in-progress episodes belongs to it. The caller's catalog access filter applies to movie, series, and episode IDs before any member state is read; inaccessible and missing IDs are omitted.

### Read the room picker rows

`GET /api/v2/watch-together/rooms/{room_id}/picker` (`getWatchTogetherRoomPicker`) requires the same authority and room proof. It returns `members`, `continue_together` (items two or more connected members are mid-way through, most shared first, then most recent) and `watchlist_union` (items on any connected member's watchlist, most shared first). Episodes collapse to their series, and a series row carries `next_up`: the episode most members would play next (their own in-progress episode, else their next unwatched one) with the count of members it applies to. Each row names the members it applies to and, for continue rows, their positions.

Rows are resolved to catalog cards through the caller's access filter; a row whose item the caller cannot see is dropped, so another member's viewing never names an item the caller cannot browse to. Resolution uses the batch card path: one base-row query, one access check, one localization lookup and one artwork signing for the whole page. It never takes the item-page build, whose per-item file, extra, folder-path and credit reads and separate image resolves made the picker cost seconds per row. Per-member reads are bounded pages (fifty in-progress rows, fifty watchlist rows); the rows are capped at twenty and thirty. The response is `no-store`. Invalid proof returns `403`, missing room `404`, closed room `409`, and unavailable service or catalog access `503`.

### Watch-together capabilities

`GET /api/v2/watch-together/capabilities` (`getWatchTogetherCapabilities`) requires an authenticated account and follows the shared capability document conventions (opaque `revision`, `state`, `allowed`, private revalidation with `ETag`). When rooms are served, each feature flag reflects its wired operation dependencies. `max_member_state_ids` is 200 when member-state is available and zero otherwise. `lobby_ready`, `connection_replaced` and `socket_protocol` (`silo.room.v2`) require the room socket; the protocol is an empty string when the socket is unavailable. When the room service is not wired the state is `not_configured` and every flag is `false`. Clients decide whether to show the staged lobby, the ready check, the mode switch and the shared picker from this document, not from the server version.

`guest_invites` says whether the calling account may invite guests without an account to the parties it hosts, and `max_guests` how many guests and unused links for one person a party may have. Both are off (`false`, `0`) while the server setting is off, the account lacks the permission, the server has no Redis for the room socket, a demo visitor asks, or the session was opened by another app.

### Watch Party guests

A host can let people without an account watch along. An invitation is a link, for one person or for anyone who has it. The guest has a place in the party, not an account: they can read the party and play its current title, and nothing else in the API accepts their credential ([Watch Party guests](auth-api.md#watch-party-guests)).

The host's account and profile manage guests. All three operations require profile authority and refuse other apps' sessions; creating and removing also have the demo guard. Another account or profile gets `403`, a missing room `404`, a closed room `409`.

| Operation | Answer |
|---|---|
| `POST /api/v2/watch-together/rooms/{room_id}/guest-invites` (`createWatchTogetherGuestInvite`) | `201` with `guest` and `invite_path`, a path on this server with the token in its fragment. The path is shown only here. The optional body field `reusable` (default `false`) decides who can use the link: `false` makes one that works once and holds a place in the party until then, `true` one that lets in anyone who has it until the party is full. Either expires after 24 hours. A party has one reusable link: a new one cancels the earlier one, whose guests stay. `409 capability_disabled` when the server does not allow guests, `403 not_permitted` when the account may not invite them, `409 watch_party_guest_limit` when the party has its most guests and unused links for one person. Repeating the request makes another link. |
| `GET /api/v2/watch-together/rooms/{room_id}/guests` (`listWatchTogetherGuests`) | `items`, the working links (`invited`) and guests (`joined`) oldest first, and `limit`. `reusable` marks a link for anyone, which does not count toward `limit`. `connected` says the guest is in the party now, `watching` that they have a running stream. |
| `DELETE /api/v2/watch-together/rooms/{room_id}/guests/{guest_id}` (`endWatchTogetherGuest`) | `204`. Cancels a link, whose guests stay, or removes a guest and ends their stream. A removed guest's link stops working, for everyone if it is reusable, because they still have it. An administrator who ends a guest's stream has the same effect. One that has already ended also answers `204`. |

The guest's own operations are under `/api/v2/watch-party-guest`:

| Operation | Credential | Answer |
|---|---|---|
| `POST /lookup` (`lookupWatchPartyGuestInvite`) | none | `host_name`, `server_name` and `expires_at` for an `invite_token`. It does not use the invitation. |
| `POST /claim` (`claimWatchPartyGuestInvite`) | none | Takes `invite_token`, `guest_pass` and `display_name`, and answers `guest`, `room_id` and `socket_protocol`. The client makes the pass and stores it before sending, so repeating the same request after a lost answer returns the same place. `409 watch_party_guest_limit` when a reusable link finds the party full. |
| `GET /session` (`getWatchPartyGuestSession`) | guest pass | `guest`, `room` (the guest's view, below) and `title`, absent while nothing is selected. Read it again when `generation` changes: staging a title in the lobby leaves `selection_revision` as it was. |
| `DELETE /session` (`leaveWatchPartyGuestSession`) | guest pass | `204`, also when the place has already ended. |
| `POST /ws-ticket` (`createWatchPartyGuestSocketTicket`) | guest pass | `ticket`, `expires_at` and `protocol`. |
| `GET /ws` (`watchPartyGuestSocket`) | ticket | The guest's room socket. |

`lookup` and `claim` give one answer, `404 watch_party_invite_invalid`, for an invitation that is unknown, used, expired or cancelled. A guest's request after their place has ended answers `410 watch_party_guest_ended` with a `reason`: `removed`, `left`, `room_ended`, `admin` (an administrator ended their stream), `disabled` (the server no longer allows guests) or `not_allowed` (the host may no longer invite them). It is final: the client drops the pass.

Offer `silo.room.guest.v1` and `silo.ticket.<ticket>` on the guest's socket, in that order. A ticket works once, for 30 seconds, and only on this socket; a member's ticket does not open it. As on the members' socket, a connection lasts at most five minutes and the server checks the guest's place every 15 seconds. A second connection replaces the first (`connection_replaced`).

A guest may send `attach_session` (their own stream only), `state_report`, `ready`, `buffering` and `ping`, with the members' fields. A `transport_request` gets the error frame `forbidden` whatever the room's guest policy, and anything else `bad_request`. The server sends `snapshot`, `transport_command`, `connection_replaced`, `room_closed`, `error`, `pong` and:

```json
{"type":"guest_ended","reason":"removed"}
```

After `guest_ended` the client must not reconnect.

The `room` a guest gets, over HTTP and the socket, is its own document (`GuestSnapshot`). It has the party's playback state, the host's name and everyone's `display_name`, `is_host`, `is_self`, `is_guest`, `is_ready` and `is_buffering`. It has no join code, account, profile, content or file ID, and no suggestions or votes. `can_start` hints that a playback start is likely to be admitted now.

Members see a guest in `members[]` with `is_guest: true`, `user_id` 0 and a `profile_id` of `guest:<id>`, which no profile has. `is_ready` and `lobby_ready` are always true for a guest and `is_syncing` false, because the party does not wait for them. `is_guest` is absent for everyone else.

### Suggestion creation receipt storage

Suggestion creation stores a caller-selected suggestion identity with the original account, profile, room and a SHA-256 digest of the canonical content metadata. The receipt and suggestion insert commit in one transaction. The room row is locked before admission, so committed closure refuses creation. An identical retry returns the existing suggestion; a different owner, room or payload conflicts. The created flag distinguishes insertion from replay so the later caller can avoid repeat broadcasts.

Receipts survive suggestion and room deletion. Repeating a deleted identity conflicts instead of recreating it. Receipts retain no title, note or poster URL payload and are removed on login-account deletion. There is no age-based receipt expiry; expiring them would permit identity reuse. The receipt store does not dispatch broadcasts or provide durable broadcast delivery; the caller behavior is described below.

### Create a room suggestion

`POST /api/v2/watch-together/rooms/{room_id}/suggestions` (`createWatchTogetherSuggestion`) requires authenticated profile authority, the demo guard and original room proof in `X-Room-Token`. Supply a client-generated UUID `suggestion_id`, required `content_id`, `content_type` (`movie` or `episode`) and `title`, plus optional `subtitle`, `poster_url` and `note`.

A successful insertion or identical live replay returns `201` with `suggestion_id`. The original account/profile/room and metadata are bound by the receipt store. Changed or deleted identities return `409` without resurrection; closed room returns `409`, missing room `404`, invalid input `422`, invalid proof `403`, and unavailable service `503`. A room holds at most 200 suggestions: a new identity in a full room returns `409` and keeps no receipt, while an identical replay still returns `201`. A body over 32 KiB returns `413`. Current suggestion state is read separately. The service supplies creation time and attempts the existing local suggestion snapshot broadcast only for a new insertion. A failure after commit can leave the broadcast incomplete; retry returns the identity without attempting it again. This is not durable delivery or an outbox.

The actual web candidate holds an immutable ID, metadata, room proof and authority. Explicit retry of that unchanged draft reuses them; dismissing or replacing it creates a new identity. Authority replacement refuses the old draft instead of rebinding it. Each submission sends one POST without authentication replay and refreshes the existing suggestion list under the original authority after a matching receipt. Superseded room/run/authority cannot publish the list; superseded candidate cannot be cleared or receive success/error feedback. Drafts are not persisted across page reloads. Room proof expiry is surfaced without automatic renewal or rebasing.

### Promote a room suggestion

`POST /api/v2/watch-together/rooms/{room_id}/suggestions/promote` (`promoteWatchTogetherSuggestion`) requires profile/demo authority, original `X-Room-Token`, both host account and profile, and a suggestion belonging to the room. The body contains `suggestion_id`. The host may promote any suggestion in either mode: in a vote room the tally is advisory and the host's choice is broadcast as the selection, so an override is visible rather than silent. Clients read the leader from the suggestion list ordering rather than from a server-side gate.

Promotion keeps playable/access resolution, then uses the guarded selection transaction. Promotion chooses content rather than an explicit file variant: already-selected content preserves its selected file/library, playback anchor, revision/generation, attached readiness and local broadcast count even if the resolver now prefers another variant. A different eligible content selection resets playback/readiness once. Direct selection continues to compare all resolved identities. Host/closed/mode checks still precede the no-op. No historical replay receipt is promised after intervening different content, so promotion remains non-retryable.

Success returns the authoritative room snapshot and renewed existing room proof. A competing writer may determine that snapshot; the web reports selection updated without asserting playback started. Missing room/suggestion returns `404`, non-host or invalid proof `403`, closed room `409`, unplayable selection `422`, and unavailable service `503`. The host may override the tally. The actual panel sends once without auth replay, suppresses stale room/run/authority success and error feedback, and compares generations only within one room before publication.

### Room creation identity storage

Room creation binds a caller-selected room ID to its original host account, host profile and selection mode. Room and receipt insert atomically. The caller supplies server-generated code, invite token and initial room state; regenerated values on retry do not replace stored credentials or state. Exact replay returns the current active room, including later playback changes. A changed original host or mode conflicts. A closed room stays closed, and a deleted room cannot be recreated under its retained ID.

Creation receipts retain no invitation credentials and survive room deletion. They are removed with login-account deletion and have no age-based expiry. Collision with an existing unreceipted room refuses adoption and rolls back the new receipt. The storage does not hydrate live members; the creation operation below preserves existing live-room membership on replay.

### Room creation

`POST /api/v2/watch-together/rooms` (`createWatchTogetherRoom`) requires an authenticated account, selected profile, and non-demo authority. The JSON body requires a caller-selected UUID `room_id` and `selection_mode` (`host_pick` or `vote`). The server generates the initial room code, invite token, and timestamps. The room starts with the host profile's `watch_party.guest_control_policy` setting as its `guest_control_policy`, or `host_only` when the profile has none or it cannot be read.

A successful insert or exact active replay returns `201` with the current room snapshot and account/profile room proof. Original account/profile/mode binding cannot change. Closed rooms and conflicting or deleted creation identities return `409`; invalid input returns `422`; an unavailable dependency returns `503`. Replay retains stored invite credentials and does not overwrite connected members, readiness, or playback state. The response includes local member information without creating membership or broadcasting creation. This proof is not a session-bound socket credential.

Only a definite room-code or invite-token uniqueness violation allows up to three internal credential candidates with the same caller identity and original binding. An uncertain database outcome is not retried internally. The response is current state, not a durable admission receipt, historical snapshot, outbox, or cross-node membership guarantee. Creation does not hydrate a local room; the socket and read paths handle loading separately.

The web create action captures one immutable room UUID, selection mode, and profile authority. An explicit retry after uncertainty retains that draft; mode replacement creates another draft. Replaced authority is never rebound to an old draft. Stale completion cannot navigate or clear a newer pending action. No automatic authentication replay or draft persistence across page reload is provided.

### Room socket credential storage

Room socket tickets use a separate shared Redis namespace and atomic consumption. There is no in-memory fallback: Redis availability is required for both mint and consume. A ticket binds the room ID, captured delegated login session/account/profile/PIN/scope authority, and original room-proof expiry. Its lifetime is at most 30 seconds and cannot exceed either access-token or room-proof expiry. Consumption burns a ticket even if the requested room mismatches. Events tickets and profile-only room proofs cannot substitute for this credential.

The ticket store itself does not validate current account/session/profile authority. The room socket handler below validates that authority and room proof before minting and enforces the connection obligations separately.


### Room socket admission and lifetime

`POST /api/v2/watch-together/rooms/{room_id}/ws-ticket` (`createWatchTogetherSocketTicket`) requires authenticated profile/demo authority, an expiring access login session, and the original `X-Room-Token` matching room/account/profile. API keys and profile-only room proof cannot delegate a socket. The room proof must have a valid HS256 signature and signed expiry. Current session validity, enabled account/role, profile PIN verification, viewer scope, and room existence are checked before minting. The response carries `ticket`, `expires_in`, `max_connection_seconds` (300), and `protocol` (`silo.room.v2`). Credential storage failure returns 503; invalid original proof or authority returns 403; closed rooms return 409. No automatic room-proof renewal occurs here.

Connect with `GET /api/v2/watch-together/rooms/{room_id}/ws` (`connectWatchTogetherSocket`), offering exactly `silo.room.v2` and `silo.ticket.<ticket>` in that order. Only `silo.room.v2` is echoed. Request bodies and all query strings are refused, including legacy bearer/profile/PIN/room credentials. Any Origin is accepted, or none, as on the events socket; the ticket authorizes. Malformed upgrades are refused before consuming the credential. After consumption, current session/account/profile/PIN/scope and room existence are checked again before 101.

The handler closes the underlying socket at the earlier of five minutes, access expiry, or original room-proof expiry. Every 15 seconds it rechecks current authority and room existence with a two-second validation timeout; errors close the connection rather than extending its deadline, with the close codes in [Close codes](#close-codes). Revocation is therefore bounded by that polling interval and timeout, not instantaneous. Missing Redis prevents runtime socket wiring; Redis errors never use an in-memory fallback.

After the upgrade, Connect, Disconnect(false), initial snapshots, attach-session/transport/state-report/ready/buffering messages and ping/pong run through the room service. A client message larger than 64 KiB closes the connection with `1009` (message too big) and runs the disconnect callback. There is no leave message. Membership and readiness are shared through the room coordinator. Cancellation closes the transport so a blocked read releases and executes the existing disconnect callback. These raw frame shapes are not the typed HTTP room snapshot schema. No playback/provider operation is implied by obtaining a ticket.

The actual web room/player hook obtains a fresh credential for each reconnect. It captures original room proof and profile authority, uses no URL credentials, checks the negotiated protocol, and suppresses old sockets' messages/results after authority or room replacement. It subscribes to the existing AuthProvider so same-profile PIN replacement rebinds even when room props do not change. A fresh reconnect uses an already-rotated access token only while the original logical authority remains current. When the access token has expired or still carries the account's old role, the hook refreshes it and retries the ticket request once with the same profile and room proof. Terminal ticket refusals, including a `401` that remains after the refresh, stop reconnecting; transient failures, including a refresh the server could not answer, retain the existing bounded reconnect delay. Room-proof expiry ends access; it is not automatically renewed or rebound. Ticket consumption handles socket admission; the room coordinator handles membership and playback synchronization.

### Replaced room connections

A new socket for the same account and profile replaces that member's previous
socket. The displaced socket receives this terminal frame before closure:

```json
{"type":"connection_replaced","reason":"This profile joined the Watch Party on another device."}
```

Clients identify the terminal condition by `type`, stop automatic reconnect and
pending credential renewal, and explain that this profile joined on another
device. The room and the replacement connection remain active. Clients must not
interpret this frame as `room_closed`. An explicit user rejoin can claim the
membership again. The web room and player display a rejoin action; displaced
playback pauses until the user chooses to rejoin.

Local takeover and cross-node reconciliation use the same signal after the
membership transaction commits. The socket's single writer prioritizes the
terminal frame over queued updates and waits for the write before closing, with
a one-second bound for a blocked peer. Delivery cannot be guaranteed over a
broken connection. Delayed callbacks retain their original connection identity
and cannot disconnect the winner. Expired membership, ordinary network loss,
five-minute renewal and credential rotation do not send this replacement frame.

The `connection_replaced` capability advertises support. Deploy the correction
to every API node before relying on it across the cluster. Older clients that ignore the frame can still reconnect and
displace the winner; upgrading those clients is a release prerequisite.

Native adoption is tracked in
[Apple #344](https://github.com/Silo-Server/silo-apple/issues/344) and
[Android #355](https://github.com/Silo-Server/silo-android/issues/355). Before either
native surface ships, it must handle this terminal frame, preserve HTTP vote
membership when common suggestion rows arrive, and verify takeover with the web
client, explicit rejoin, credential renewal and transient network recovery.
Jellyfin compatibility does not use these room sockets.

### Room playback readiness

A `ready` frame acknowledges the waiting `transport_command` that the player has
applied. Clients send the existing `session_id`, actual media `position_seconds`,
and `is_paused`, plus the command's `command_id`. A new command requires a new
acknowledgement even if the room remains `waiting` and the playback session and
selection have not changed.

The server ignores an acknowledgement naming an older command without changing
member readiness or the room anchor. For an explicit seek, a guest's reported
media position must be within one second of the command's destination. The host
is the authority on position: a host acknowledgement within fifteen seconds of
the destination is accepted, and when it is more than one second away the
host's reported position becomes the room anchor before the room resumes. A
rebuilt stream that lands on a keyframe or segment boundary short of the
target therefore resumes from where the host really is instead of holding the
room until the waiting deadline. Position validation uses the same finite,
nonnegative range as other playback reports. When a guest stalls, the room
pauses where it is and that guest alone is sent a seek to the room's position.
An acknowledgement that names that seek's `command_id` is accepted within five
seconds of the destination either way, because a rebuilt stream often lands
short and the client closes the rest by rate once the room plays. When the host
stalls, or nobody else is watching, the room pauses at the stalled member's
position, and that pause can be acknowledged where the member is. Playback
correction still runs when the room resumes.

Readiness is level-triggered on the web player. It evaluates the same guards on
every media event that can indicate playable media (`canplay`,
`canplaythrough`, `loadeddata`, `seeked`, `playing`, `timeupdate`) after
command execution, the native seek has finished, and the element has future
media data. Old events on the stream being replaced cannot acknowledge a seek
whose destination has not arrived. It reports the actual media clock, including
the stream's timeline offset, rather than the optimistic timeline displayed
during a seek. When an acknowledgement is withheld, the player logs the reason
at debug level once per distinct reason.

While the room is `waiting`, `state_report` frames may carry `command_id` and
`is_ready: true`. The server treats such a report exactly like a `ready` frame
for that command, so a lost or rejected acknowledgement heals on the next tick
without a new media event. The web player retries readiness every 500 ms until
the room snapshot marks its own member `is_ready`. It then stops readiness
acknowledgements and returns to ordinary state reports every 1.5 s, even while
other members are still waiting. A readiness reset for a new command enables
retries again. Reports without `is_ready` are still ignored while waiting.

Every `transport_command` carries the room's position at its `execute_at`, and
the room anchors there too, so a client that runs the command at `execute_at`
and projects from it at 1x is where the room says it is. A command that arrives
late is projected forward from `execute_at`.

Outside `waiting`, a `state_report` may carry the `command_id` of the last
transport command the client applied. The server uses it to tell which reports
predate a member's latest command: until that command's `execute_at` plus 1.5
seconds, or for up to 10 seconds while a report names an older command, a report
is neither corrected nor taken as the host's decision. A report that names the
latest command ends that window early. Clients that omit the field get the time
window alone. Reports from a host that has just re-attached are corrected like a
guest's until one plays as its sync said, within the host band; only then is its
pause or position a decision for the room. The host band is 10 seconds.

A viewer the room stopped waiting for sends `ready` while the room is `playing`
or `paused`. The snapshot shows this state as `self_ignore_wait: true`, or as
the viewer's own member entry still marked `is_buffering`. The client sends the
acknowledgement once it has executed the latest transport command and its media
is playable, and retries every 500 ms until its own member entry is `is_ready`.
The server then clears the viewer's buffering status and, while the room plays,
sends it a transport command at the room's current position. When nobody else is
watching, for example after the other viewers left, the room's position moves to
the viewer's reported position first, so the viewer does not skip ahead. A `state_report` within one second of the room's
position, with a matching pause state, also marks the member ready and clears
the same status; this covers late joiners and clients that never send
`ready`. Seek-destination checks apply only while the room is
`waiting`.

`command_id` is optional for older clients. Their
seek acknowledgements still need to reach the destination, but a client that
omits the ID cannot distinguish consecutive seeks to the same position. Older
servers ignore these additive request fields. Updated servers advertise
`watch_party_coordinator_v1` in playback capabilities. The waiting deadline,
after which members that never became ready stop blocking the room, is 10
seconds; it is a safety net rather than the expected path. It takes effect only
once at least one attached member is ready, so a room where nobody is ready
keeps waiting. Past the deadline, the first `ready` resumes the room.


### Episode countdown, controls and activity

Check `party_upgrades` on `GET /api/v2/watch-together/capabilities`. Apps that
understand these messages send `{"type":"party_features","preparation":true}`
after every room socket connection, including a reconnect. Use false if the
player cannot prepare paused. Keep the existing socket protocol. A client
without preparation support sees a staged lobby during a pending transition.
While the server awaits the feature message, that provisional lobby carries
`preparation_pending: true`. Keep the prepared player on this snapshot, even
if it arrives over HTTP. A real cancellation returns a lobby without the flag.

- `party_options` is a host message. Send `auto_advance` to change the
  default for future episodes or send `guest_control_policy` with
  `guests_can_seek` to change playback permissions. To grant full control,
  send `guest_play_pause` and true together. Older HTTP requests omit the extra
  field and clear the seek grant. The host profile stores both choices.
- Read `self_can_control_transport` and `self_can_seek` independently. A
  guest uses the same `transport_request` as the host. For a manual intro or
  recap skip, send a seek with the destination and `intent` of `skip_intro`
  or `skip_recap`. During preparation use only host transition controls.
- A host can send `{"type":"party_start","resume":true}` to start the
  staged title at the offered `resume_position_seconds`. The existing start
  endpoint plays it from the beginning. Rejoin uses the live room clock.
- In a picker response prefer `shared_history` when present, even if empty.
  Keep the current profile's Home resume list private and filter it with
  `hidden_personal`. Send `hide_together` or `hide_personal` with
  `content_id` and `hidden:true` for one row. Undo sends false.
- For `hide_together`, `hide_personal`, `party_start` or `advance_action`,
  include a unique `request_id` of 1 to 64 ASCII letters, digits, hyphens or
  underscores to request a reply. Only the sending socket receives
  `{"type":"party_result","action":"hide_personal","request_id":"hide-1","ok":true}`.
  The action names the original message type. A rejected operation returns
  `ok: false` and the usual error. A snapshot may arrive before the reply.
  If disconnected or connected to a server without replies, check the
  current picker or room before assuming the change took effect.
- A playing snapshot with `up_next` identifies the new selection. The object
  includes `transition_id`, UTC `starts_at`, `ready_count` and
  `participant_count`. Use the room clock for display. The host sends
  `advance_action` with the same `transition_id` and `action` set to
  `play_now` or `cancel`. Cancel keeps the episode staged in the lobby.
- Start one paused playback attempt with `watch_party_preparation` containing
  `room_id` and `transition_id`. Attach it on this socket. Report readiness
  for this session and command once the player can advance from the target.
  Wait for the scheduled Play command even at zero. Send `party_started`
  with the attached `session_id` after playback advances.
- The server sends `room_activity` to other participating clients with
  `event_id`, `actor_name`, `action` and `position_seconds`. Actions are
  `joined`, `left`, `play`, `pause`, `seek`, `skip_intro` and `skip_recap`.
  Display these notices briefly. They carry no authority to move the player.
  The server allows three seconds for a dropped connection to return before
  announcing a departure.

### Room membership and buffering

Watch Party clients discover the shared coordinator through
`watch_party_coordinator_v1` in `GET /api/v2/playback/capabilities`. It guarantees
shared membership and readiness across API servers and support for the optional
`is_ready`, `is_buffering`, and `is_syncing` member fields. Omitted false fields
mean false when the capability is present. The initial upgrade requires the
stop/start procedure in [Watch Party synchronization](architecture/watch-party-synchronization.md);
old and new coordinators must not serve rooms together.

Room playback uses one selected source file for all viewers. Automatic selection
uses the catalogue's quality ordering within the selected edition, without a
room-specific resolution or dynamic range limit. Each viewer's playback plan can
direct play, remux, transcode, or tone map that file according to their device
capabilities and server settings. When that source cannot be adapted, a connected
viewer can request coordinated source fallback as described below. The web player
disables version switching and requires
`fixed_media_file_v1` from playback capabilities, starting with
`allow_alternate_versions: false` to prevent automatic file fallback during
recovery. Streaming quality remains adjustable on the same file.

`POST /api/v2/watch-together/rooms/{room_id}/source-fallback`
(`fallbackWatchTogetherSource`) requires authenticated profile authority, room
proof in `X-Room-Token`, and connected room membership. Discover support through
`watch_party_source_fallback_v1` in playback capabilities. The body contains
`selection_revision`, `failed_file_id` (a positive string ID), and `reason`:
`no_alternate_version`, `hdr_transcode_unsupported`,
`subtitle_conversion_unsupported`, or `transcoding_disabled`.

The server chooses a lower-ranked source in the same edition and presentation
part. `no_alternate_version` requires lower resolution; an HDR refusal requires
SDR. It preserves the shared position and resume intent, advances the selection
revision, clears attachments/readiness, and returns/broadcasts the new snapshot.
All clients must follow that selection and attach again, including the host.
This changes the file for the existing content in both host-pick and vote rooms.
A stale file or revision returns the current snapshot without a write, so replay
cannot cause a second fallback. No candidate returns `409`; disconnected or
unauthorized viewers receive `403`. Clients retain the playback refusal if the
fallback fails and must not independently substitute another file.

Room snapshots include members connected through all API servers. Each member can
include additive `is_ready`, `is_buffering`, and `is_syncing` booleans; absent fields
mean false. `is_syncing` identifies an attached member still blocking the current
readiness barrier. HTTP snapshots and raw socket snapshots expose these fields. The web
player lists viewer status and names the viewers it is waiting for.

The web player reports buffering after 2 seconds without playable media and
sends no `state_report` while its element is stalled, or while its media is
unplayable and a readiness acknowledgement is pending. Recovery, a changed
command/session, pause, a phase change, disconnect, and unmount cancel a pending
report. The server ignores late buffering reports for paused rooms. A buffering
report pauses a playing room only when the viewer has not stalled in the last 5
minutes, the room has not paused for buffering in the last minute, and the viewer
is not already catching up; a stall from a viewer with nobody else watching
always pauses the room. Otherwise the room keeps playing and the viewer's snapshot reports
`self_ignore_wait: true` until it acknowledges recovery. The waiting deadline
also sets `self_ignore_wait` for the members it skips.

A reconnected socket retains its validated playback-session attachment, and
reattaching that session does not pause a playing room. Attaching a new playback
session while the room plays does not pause it either: the member receives a
transport command at the room's position and catches up alone. A member attaching
during an explicit seek receives the seek command and must reach its destination
before acknowledging readiness. See
[Watch Party synchronization](architecture/watch-party-synchronization.md#buffering-policy)
for the full buffering policy.

See [Watch Party synchronization](architecture/watch-party-synchronization.md)
for transaction, lease, delivery, and deployment behavior.

### `marker_thumbnail_ready` (negotiated)

Only playback attempts that opted into `marker_thumbnails_v1` at start receive
this event. Its payload contains `session_id`, numeric `file_id`, `kind`,
`start_seconds`, `end_seconds`, `thumbnail_url`, optional `thumbnail_thumbhash`,
and `thumbnail_capture_seconds` (equal to marker start). It is sent only after
durable, snapshot-fenced persistence and protected URL resolution.

Consumers match the active session/file and exact kind/range before merging the
image; they discard events for other versions or edited occurrences. Failed
event delivery leaves the canonical watch/marker read available. The
`chapter_thumbnail_ready` event is unchanged.

Marker thumbnail readiness uses the playback event bus to reach sessions on
other API replicas. Each serving replica resolves a protected image URL and
checks the session's negotiated feature before delivery. Subscribers do not
rebroadcast events; retired image references cannot acquire new URLs.
