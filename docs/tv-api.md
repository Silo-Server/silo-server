# TV API

`/api/v2/tv` serves two kinds of channels in one guide. A `scheduled`
channel plays a library file at the current position in the schedule.
A `live` channel uses a network tuner or an extended M3U playlist.
Tuning tells the player which path to take. For `session_required`,
[start a live session](#live-channels) and play its HLS URL.

The viewer routes need an authenticated account and an active profile, as the
catalog routes do. The admin routes are under `/api/v2/admin`. The
[OpenAPI document](api-docs.md) holds every schema; this document says how the
operations fit together. Errors are Problem Details
([the API contract](architecture/api-contract.md)).

## Operations

| Operation | Method and path | Success |
| --- | --- | --- |
| `getTVCapabilities` | GET `/api/v2/tv/capabilities` | 200 capability document |
| `listPersonalChannels` | GET `/api/v2/tv/personal-channels` | 200 the profile's personal channels |
| `listPersonalChannelOptions` | GET `/api/v2/tv/personal-channels/options` | 200 available sources and filter values |
| `getPersonalChannel` | GET `/api/v2/tv/personal-channels/{id}` | 200 one personal channel and ETag |
| `createPersonalChannel` | POST `/api/v2/tv/personal-channels` | 201 the created personal channel, Location and ETag |
| `updatePersonalChannel` | PUT `/api/v2/tv/personal-channels/{id}` | 200 the updated personal channel and ETag |
| `deletePersonalChannel` | DELETE `/api/v2/tv/personal-channels/{id}` | 204 |
| `bulkCreatePersonalChannels` | POST `/api/v2/tv/personal-channels/bulk-create` | 200 dry-run counts or created personal channels |
| `previewPersonalChannel` | POST `/api/v2/tv/personal-channels/preview` | 200 title counts, seed and up to three slots |
| `hideTVChannel` | PUT `/api/v2/tv/hidden-channels/{channel_id}` | 204 with hide ETag |
| `showTVChannel` | DELETE `/api/v2/tv/hidden-channels/{channel_id}` | 204 |
| `setTVServerChannels` | PUT `/api/v2/tv/server-channels` | 204 |
| `listTVCollections` | GET `/api/v2/tv/collections` | 200 the profile's collections |
| `listTVGroups` | GET `/api/v2/tv/groups` | 200 the groups of the profile's live channels |
| `listTVChannels` | GET `/api/v2/tv/channels` | 200 the profile's channels |
| `getTVChannel` | GET `/api/v2/tv/channels/{channel_id}` | 200 one channel |
| `getTVGuide` | GET `/api/v2/tv/guide` | 200 one page of the guide |
| `getTVOnNow` | GET `/api/v2/tv/on-now` | 200 one page of what is on air |
| `getTVProgram` | GET `/api/v2/tv/programs/{program_id}` | 200 one program |
| `tuneTVChannel` | POST `/api/v2/tv/channels/{channel_id}/tune` | 200 what is on air |
| `startTVLiveSession` | POST `/api/v2/tv/channels/{channel_id}/session` | 201 a live session |
| `getTVLiveSession` | GET `/api/v2/tv/sessions/{session_id}` | 200 the session |
| `heartbeatTVLiveSession` | POST `/api/v2/tv/sessions/{session_id}/heartbeat` | 200 the session |
| `stopTVLiveSession` | DELETE `/api/v2/tv/sessions/{session_id}` | 204 |
| `getTVChannelLogo` | GET `/api/v2/tv/channel-logos/{channel_id}/{digest}` | 200 a live channel's source logo; follow `logo_url`, never build it |
| `getTVProgramImage` | GET `/api/v2/tv/program-images/{program_id}/{digest}` | 200 the image a live channel's guide names for a program; follow `image_url`, never build it |
| `addTVFavorite` | PUT `/api/v2/tv/favorites/{channel_id}` | 204 |
| `removeTVFavorite` | DELETE `/api/v2/tv/favorites/{channel_id}` | 204 |
| `hideTVCollection` | PUT `/api/v2/tv/hidden-collections/{collection_id}` | 204 |
| `showTVCollection` | DELETE `/api/v2/tv/hidden-collections/{collection_id}` | 204 |
| `listTVHomeRows` | GET `/api/v2/tv/home-rows` | 200 the profile's On Now rows on Home |
| `replaceTVHomeRows`, `resetTVHomeRows` | PUT, DELETE `/api/v2/tv/home-rows` | 204 |

[Administration](#administration) lists the admin operations.

## Capability

`GET /api/v2/tv/capabilities` returns the acting profile's capabilities and an
`ETag`. A matching `If-None-Match` returns `304`. Read the document again after
a profile switch.

- `state` is `available` when the administrator enables TV channels and
  `disabled` when the switch is off, including on a new server. A server
  without a configured TV service returns `not_configured`.
- `allowed` is true when the profile sees at least one channel, or is eligible
  for [personal channels](#personal-channels-and-guide-visibility) and can
  create one. This applies to every profile in both access modes,
  administrators included. It can be true while `state` is `disabled`, so show
  TV only when `state` is `available` and `allowed` is true.
- `supported_modes` lists `scheduled` on a configured server. It also lists
  `live` when `live_enabled` is true and the live playback service is ready.
  The list describes support independently of the main TV switch and the
  profile's permissions.
- `timeshift_window_seconds` gives the profile's rewind window on live
  channels. It is zero for a child profile or a profile with a maturity limit.
- `live_hevc` tells the client that it may declare HEVC and HDR when it starts a
  live channel ([HEVC channels](#hevc-channels)). It is false without `live`
  in `supported_modes`, and absent on an older server. It does not say that any
  channel is HEVC.
- `live_direct` tells the client that it may declare `direct` when it starts a
  live channel ([The stream as it came](#the-stream-as-it-came)).
- `live_stall_reports` tells the client that a heartbeat takes `stall_count` and
  `stalled_ms` ([heartbeat](#heartbeat-state-and-the-end)).
- `live_quick_start` tells the client that it may declare `quick_start` and pass
  `wait_seconds` ([Starting on parts](#starting-on-parts)). Send neither when it
  is false or absent: a server without this capability refuses them with
  `422 validation_failed`. During a rolling upgrade of a cluster, the server
  that answered the capability can be newer than the one that holds the stream
  and handles the start; that older server refuses `quick_start` with
  `422 validation_failed` at `body.client_capabilities.quick_start`, and a
  client then starts again without `quick_start` (the web player does so
  itself). A held read with `wait_seconds` can be refused the same way; read
  again without it.
- `live_buffer_default_seconds` is the administrator's default of the
  `tv.live_buffer_seconds` setting. Offer that setting only when this is present.
- `home_rows` tells the client whether the profile has any visible
  [On Now rows on Home](#on-now-rows-on-home). It is false when TV is off
  or the profile cannot use it.
- `revision` changes with the contents of the document.

Show Live only when `state` is `available` and `allowed` is true. Offer
[playback from live sources](#live-channels) only when `supported_modes`
also includes `live`.

## When TV channels are off, and what a profile may not see

While TV channels are turned off, every viewer route but the capability
document answers `409 capability_disabled`. The refusal comes before the
request's parameters and body are validated, so it says nothing about a
channel, a collection or the request. Authentication and the profile come
first, whether TV channels are on or off: a request without credentials is
`401 authentication_required`, and one without `X-Profile-Id` is
`422 validation_failed` at `header.x-profile-id`, as on the other
profile-scoped routes. The capability document needs both too.

What a profile sees is its own projection of the server's lineup. A channel,
a collection or a program outside it answers `404 not_found`, the same status
and body as an id that never existed (`TV channel not found.`,
`TV collection not found.`, `TV program not found.`). Only `instance`, which
names the request, differs between two such answers. A client cannot tell
"withheld" from "missing" and treats both as "refresh the lineup".

The server applies these rules in order.

1. The profile must belong to the account.
2. The channel and its source must be enabled, and the source must still
   list the channel. A live channel also requires the server to offer live
   playback.
3. In `everyone` mode every profile passes the access check. In `restricted`
   mode an administrator's profiles pass. Other profiles need an
   [allowance](#silo-live-access) for the channel through their access group,
   account or profile. All profiles still go through the remaining checks.
4. A child profile must have a grant for a collection containing the channel.
   The grant must name that profile directly.
5. A profile with a rating ceiling cannot see a channel whose rating exceeds
   that ceiling or whose rating the server cannot interpret. If the channel
   has no rating, the server still checks each program. A live channel on
   which a profile's limits allow nothing, neither its time without a listing
   nor any program its guide lists from now on, is left out of that profile's
   lists, counts, groups, guide and search. It still reads by ID with
   `listed: false`. The server reads the ratings again after a minute and keeps
   a lineup for 30 seconds, so the channel is listed about 90 seconds after its
   guide lists a program the profile may watch. No event is sent for it: a
   connected client finds out at its next read, or after 5 to 15 minutes. While
   the server cannot read the guide's ratings, the last ones serve for up to five
   minutes. After that the lists of such a profile fail until it can.
6. The server checks each program on a visible channel.
   - A scheduled program needs a playable library file. The same library
     access, rating, advisory age, title allowances and quality ceiling apply
     as at playback start.
   - Live guide data has no advisory age. A profile that hides content
     without an advisory age needs a direct collection grant for the channel.
     Under a rating ceiling, both the channel and program ratings must pass.
     If the program has no rating or is a placeholder, the channel's rating
     applies. If neither has a rating, the profile must allow unrated content
     or have a direct collection grant for the channel.

The [guide](#guide) shows time blocked by rule 6 as unavailable, just as it
does for time with nothing scheduled. TV allowances and collection grants
never change access to the underlying library.

## Personal channels and guide visibility

Eligible profiles can build private scheduled channels from catalog titles they may play,
and every profile with TV access can hide individual server channels or hide all server
channels from its regular lists.

### Capabilities, policy and authentication

Personal channels require two server switches, `enabled` and `personal_channels_enabled` in
`GET` and `PATCH /api/v2/admin/tv/settings`. Both default to `false`.

A profile can use personal channels when its account is enabled, the profile is not a child
profile, and its TV reach is unrestricted. Unrestricted reach holds in `everyone` mode, for
an administrator's profiles, and in `restricted` mode for profiles with an effective `all`
channel allowance through their access group, account, or profile. Live stream limits have
no effect on personal channels. An eligible profile receives `allowed` set to `true` in
`GET /api/v2/tv/capabilities` even when it sees zero server channels.

Read `GET /api/v2/tv/capabilities` before showing personal channel or visibility controls.

- `personal_channels` is present when TV and personal channels are enabled, the profile is
  eligible, and the credential permits personal channel reads. It holds `can_read`,
  `can_preview`, `can_create`, `can_bulk_create`, `remaining` (a snapshot of how many more
  channels the profile can store, rechecked on save), `max_batch_size` (`50`), `templates`,
  `orderings` (`shuffle`, `shuffle_shows`, `oldest_first`, `newest_first`, `added`,
  `collection_order`), `option_kinds`, and `filter_fields` (`genre`, `decade`, `actor`,
  `director`, `writer`, and `studio`, each with operators `is` and `is_not`).
- `channel_visibility` is `true` and `show_server_channels` reports the profile's
  server-channel switch when TV is enabled, the profile is allowed to use TV, and the
  request is authorized to change visibility.

A login session with `X-Profile-Id` can call both personal channel and visibility routes. A
profile-bound API key with `tv:channels:read` can call `GET /api/v2/tv/capabilities`, `GET
/api/v2/tv/personal-channels`, `GET /api/v2/tv/personal-channels/options`, and `GET
/api/v2/tv/personal-channels/{id}`. Adding `tv:channels:write` on the same profile-bound
key permits `POST /api/v2/tv/personal-channels`, `POST
/api/v2/tv/personal-channels/preview`, `POST /api/v2/tv/personal-channels/bulk-create`
(including `dry_run` reviews), `PUT /api/v2/tv/personal-channels/{id}`, and `DELETE
/api/v2/tv/personal-channels/{id}`. Those API key scopes grant no guide, tuning,
visibility, or admin access, and `GET /api/v2/tv/capabilities` omits `channel_visibility`
and `show_server_channels` for scoped keys. Granted apps are refused personal channel
operations and receive no `personal_channels` capability object.

When a profile loses eligibility or an administrator turns off `personal_channels_enabled`,
personal channel routes answer `403 not_permitted`, and existing personal channels leave
the profile's lineups while keeping their definitions and favorite marks stored. When TV
itself is off, viewer routes answer `409 capability_disabled`.

### Starting templates

`personal_channels.templates` advertises ten starting flows for building personal channels.

| Template | Starting configuration |
| --- | --- |
| `series` | Select one or more series in `sources.series_ids`, with optional `episodes.seasons` |
| `genre` | Add a `filter` rule with `field` set to `genre` |
| `decade` | Add a `filter` rule with `field` set to `decade` and an integer decade start year |
| `person` | Add a `filter` rule with `field` set to `actor`, `director`, or `writer` |
| `studio` | Add a `filter` rule with `field` set to `studio` |
| `library` | Narrow to one or more movie or series libraries in `filter.library_ids` |
| `collection` | Select library collections in `sources.library_collection_ids` or owned collections in `sources.personal_collection_ids` |
| `list` | Select synced collections (`collection_type` equal to `synced`) from `library_collection` or `personal_collection` |
| `bulk` | Create up to 50 channels together through `bulkCreatePersonalChannels` when `can_bulk_create` is `true` |
| `blank` | Start an empty `schedule_rule` with any supported combination of `sources`, `filter`, `episodes`, `rotation`, and `ordering` |

### Discovery options and cursors

`GET /api/v2/tv/personal-channels/options` returns sources and filter values visible to the
acting profile.

| Parameter | Meaning |
| --- | --- |
| `kind` | Required. One of `series`, `season`, `genre`, `decade`, `actor`, `director`, `writer`, `studio`, `library`, `library_collection`, `personal_collection` |
| `q` | Optional substring search, up to 200 characters. Exact ID matches rank first for `series`, `library`, `library_collection`, and `personal_collection` so an editor can restore an existing selection past page one |
| `series_id` | Required when `kind` is `season` and rejected for every other `kind` (`422` at `query.series_id`) |
| `limit` | Page size from 1 to 100, default 25 |
| `cursor` | `page.next_cursor` from the previous page, sent with the same `kind`, `q`, and `series_id` |

Each item carries `kind` and `label`. `series`, `library`, `library_collection`, and
`personal_collection` carry `id`. Collection options carry `collection_type` (`manual`,
`smart`, or `synced`). `season` and `decade` carry an integer `value` (including season
`0`), and `genre`, `actor`, `director`, `writer`, and `studio` carry a string `value` for
use in a filter rule.

Cursors bind to the acting profile, its access scope (including `max_playback_quality`),
`kind`, `q`, and `series_id`. `library_collection` and `personal_collection` use sealed
keyset cursors positioned after the last returned item, keeping private collection names
and IDs out of request URLs. The remaining nine option kinds use offset cursors. Reusing a
cursor with different parameters or after an access change returns `400 invalid_cursor`.
Each options page runs under a 10-second deadline and returns `503 dependency_unavailable`
with `Retry-After` if it times out.

### Combined rule example, preview and creation

A personal channel `schedule_rule` uses the same non-personalized catalog filter language,
`episodes`, `rotation`, and `ordering` rules as scheduled server channels, plus
`sources.personal_collection_ids` for collections owned by the acting profile. A rule may
name up to 20 library and personal collections combined and up to 50 series.
`collection_order` requires a single manual or synced collection as the only source. For
`ordering` set to `shuffle`, omit `rotation` or send `{}`. Rotation settings (`balance`,
`episodes_per_turn`, `start`) apply only to `shuffle_shows`. Explicit JSON `null` values in
the body or `schedule_rule` are rejected with `422`.

Generate a UUID `request_id` per new channel draft and reuse it for previews, creation, and
retries. When `seed` is omitted on a new channel, the server derives a deterministic seed
from `request_id` so preview and creation share the same shuffle order across replicas.

These commands assume `SILO_URL` points to the server origin and `SILO_TOKEN` holds a
[profile-bound API key](api-keys-api.md#user-scopes) with `tv:channels:read` and
`tv:channels:write`. Omit `X-Profile-Id` for a profile key, or pass `X-Profile-Id` with a
login session token.

```bash
REQUEST_ID=$(uuidgen)
PAYLOAD=$(cat <<EOF
{
  "request_id": "$REQUEST_ID",
  "name": "90s Comedy",
  "schedule_rule": {
    "filter": {
      "media_scope": "video",
      "match": "all",
      "groups": [
        {
          "match": "all",
          "rules": [
            {"field": "genre", "op": "is", "value": "Comedy"},
            {"field": "decade", "op": "is", "value": 1990}
          ]
        }
      ]
    },
    "ordering": "shuffle_shows",
    "rotation": {
      "balance": "equal",
      "episodes_per_turn": 1,
      "start": "first"
    }
  }
}
EOF
)

curl --fail-with-body -sS -X POST "$SILO_URL/api/v2/tv/personal-channels/preview" \
  -H "Authorization: Bearer $SILO_TOKEN" \
  -H "Content-Type: application/json" \
  -d "$PAYLOAD"
```

`previewPersonalChannel` stores nothing and returns `200` with `title_count`,
`movie_count`, `series_count`, `seed`, and up to three `slots` (`start_at`, `end_at`,
`title`, `subtitle`, `retained`).

```bash
curl --fail-with-body -sS -X POST "$SILO_URL/api/v2/tv/personal-channels" \
  -H "Authorization: Bearer $SILO_TOKEN" \
  -H "Content-Type: application/json" \
  -d "$PAYLOAD"
```

`createPersonalChannel` rejects rules with zero playable titles (`422` at
`body.schedule_rule`) and returns `201` with `Location`, `ETag`, and the saved channel
(`id` prefixed with `pc_`, `name`, `build_state`, `schedule_rule`).

If the network drops before you read the `201` response, send the exact same `request_id`,
`name`, and `schedule_rule` to `POST /api/v2/tv/personal-channels` again. The server
returns the originally created channel (including any later edits) and consumes no extra
capacity. Reusing `request_id` with a different `name`, selector, `ordering`, or `seed`
returns `409 conflict`.

### Reading, editing and deleting

- `GET /api/v2/tv/personal-channels` lists the acting profile's personal channels newest
  first (`limit` 1 to 100, default 25). The cursor binds to the ordered channel IDs and
  revisions, so any definition change between pages returns `400 invalid_cursor` and
  requires restarting from page one.
- `GET /api/v2/tv/personal-channels/{id}` returns one owned channel and an `ETag` covering
  its definition. Because `build_state` updates independently of the definition revision,
  poll this endpoint (or re-read after `tv.guide_changed`) to track build progress.
- To preview an edit, send `channel_id` (omitting `request_id`) and the definition `ETag`
  in `If-Match` to `POST /api/v2/tv/personal-channels/preview`. A slot with `retained` set
  to `true` indicates the current on-air program can finish before the edited rule takes
  over.
- `PUT /api/v2/tv/personal-channels/{id}` replaces `name` and `schedule_rule` and requires
  `If-Match` (`428 precondition_required` when missing, `412 precondition_failed` with the
  current `ETag` when stale). Omitting `seed` preserves the existing seed. Saving a changed
  rule trims future slots, increments the revision, resets `build_state` to `pending`, and
  returns `200` with the new `ETag`.
- `DELETE /api/v2/tv/personal-channels/{id}` requires `If-Match` (`428` when missing, `412`
  when stale), deletes the channel and its schedule, records a 24-hour tombstone on its
  creation `request_id`, and returns `204`.

### Batch creation

`POST /api/v2/tv/personal-channels/bulk-create` reviews or saves 1 to 50 channel drafts in
one request. Every item requires its own distinct UUID `request_id`.

1. Send `{"dry_run": true, "items": [...]}` to evaluate each draft under the profile's
   access policy without saving anything or reserving capacity. The `200` response returns
   `dry_run` as `true`, `remaining`, and per-item `request_id`, `title_count`,
   `movie_count`, `series_count` (including zeros), and `existing_channel_id` when the
   profile already owns a channel with the same name (case-insensitive).
2. Remove empty or duplicate drafts as needed, keep each remaining item's `request_id`, and
   send `{"dry_run": false, "items": [...]}`. Every item must match at least one playable
   title (`422` at `body.items[i].schedule_rule` when empty). The server validates capacity
   under a lock, inserts all new channels in one transaction, and returns `200` with
   `dry_run` as `false` and each item's `request_id` and saved `channel`. Retrying the
   commit with the same `request_id` values and definitions returns the committed channels
   without consuming extra capacity.

### Limits, concurrency and retries

- Each profile may store up to 50 personal channels, and a server stores up to 2,000
  personal channels across all profiles. Exceeding either limit on create or bulk commit
  returns `409 conflict`.
- `bulkCreatePersonalChannels` accepts 1 to 50 items per request.
- Interactive preview, create, and update work is bounded to 4 concurrent operations per
  node with a 20-second deadline. When busy or timed out, the server returns `503
  dependency_unavailable` with `Retry-After: 5`.
- Each creation receipt keeps its `(user_id, profile_id, request_id)` and a fingerprint of
  `(name, selector, ordering, seed)`. Deleting a personal channel marks that receipt with
  `deleted_at` and reserves the `request_id` for 24 hours. Reusing a deleted channel's
  `request_id` within 24 hours returns `409 conflict`. Expired tombstones are cleaned up on
  later writes.

### Build status and guide integration

Each personal channel reports `build_state`.

- `pending` means the background builder has queued the channel after creation, an edit, or
  a policy or settings change.
- `ready` means a schedule is materialized for the current definition revision and access
  policy.
- `needs_attention` means the rule currently matches zero playable titles. A channel goes
  on with what is left when one of its libraries, series or collections is deleted or the
  profile loses access to it. It stops when none is left, or when `sources.match` is `all`.
- `failed` means three consecutive build attempts failed. The builder retries every 15
  minutes until a build succeeds or the owner edits the channel.

Only personal channels in state `ready` whose built revision and built policy match the
current definition and profile access appear in viewer lineups, direct channel reads,
tuning, and program reads (`pp_` program IDs).

- By default, `listTVChannels`, `getTVGuide`, and `getTVOnNow` return server channels
  alone.
- Pass `include_personal=true` on `listTVChannels`, `getTVGuide`, and `getTVOnNow` to list
  the acting profile's ready personal channels first (newest first, with `personal: true`,
  `color: "purple"`, and `mode: "scheduled"`), followed by server channels in their regular
  order. On `listTVCollections`, `include_personal=true` includes listed personal channels
  in `uncollected_count`. Personal channels belong to no server TV collection or source
  group.
- Pass `personal_only=true` on `listTVChannels`, `getTVGuide`, and `getTVOnNow` to list
  only ready personal channels. This works with or without `include_personal`, and rejects
  `collection_id`, `group`, and `mode=live` (`422` at `query.personal_only`). Both
  `include_personal` and `personal_only` are incompatible with `channel_id` on `getTVGuide`
  and `getTVOnNow` (`422` at `query.channel_id`).
- Personal channels support favorites (`PUT` and `DELETE
  /api/v2/tv/favorites/{channel_id}`), direct reads (`getTVChannel`,
  `getTVGuide?channel_id=`, `getTVOnNow?channel_id=`), and `tuneTVChannel`.
- When `listTVChannels` is read with `include_personal=true`, scheduled channels can span
  more than one 500-channel page, so always follow `page.next_cursor` while `page.has_more`
  is `true`.

### Guide visibility, manage mode and conditional Undo

Every profile with TV access can hide individual server channels or hide all server
channels from its regular lists.

- `GET /api/v2/tv/channels?manage=true` lists every server channel the acting profile can
  access, including unlisted channels. Each row sets `hidden: true` when individually
  hidden and `server_hidden: true` when the profile's server-channel switch is off.
  `manage=true` accepts only `q` (searching channel name, call sign, and number),
  `hidden_only=true` (keeping only individually hidden server channels), and paging
  parameters (`limit`, `cursor`, `around`, `from_number`, `offset`). Sending
  `hidden_only=true` without `manage=true` returns `422` at `query.hidden_only`. Sending
  other filters with `manage=true` returns `422` at `query.manage`.
- `PUT /api/v2/tv/hidden-channels/{channel_id}` hides one server channel from the profile's
  regular lists, favorites included, while keeping its favorite mark and allowing direct
  reads and tuning by ID. It returns `204` with a strong `ETag` identifying that hide mark.
- `DELETE /api/v2/tv/hidden-channels/{channel_id}` removes the profile's individual hide
  mark and returns `204`. The server-channel switch and hidden collections still apply.
- To implement Undo safely across devices, pass the strong `ETag` returned by
  `hideTVChannel` alone in `If-Match` (with no `If-None-Match` and no additional tags) on
  `DELETE /api/v2/tv/hidden-channels/{channel_id}`. If the channel was already shown or
  re-hidden later with a new mark, the server returns `412 precondition_failed`. Combining
  a hide UUID with `If-None-Match` or another tag returns `400 malformed_request`, and a
  weak hide UUID returns `412`.
- For state-based conditional writes on `hideTVChannel` or `showTVChannel`, send `"hidden"`
  or `"shown"` in `If-Match` or `If-None-Match` (`412` on mismatch).
- `PUT /api/v2/tv/server-channels` with `{"show": true}` or `{"show": false}` shows or
  hides all current and future server channels for the acting profile (`204`), leaving
  individual hide marks, favorites, and personal channels unchanged. It accepts `"shown"`
  or `"hidden"` in `If-Match` and `If-None-Match` (`412` on mismatch).
- Collections with zero listed channels leave `listTVCollections` by default.
  `listTVCollections?include_hidden=true` still includes offered and hidden collections
  with all accessible member counts so clients can offer to unhide them.

## Lineup revision

The channel list, the collection list, the group list, each guide page and each tune carry
`lineup_revision`, an opaque string for the acting profile's lineup. It
changes when something the profile sees of its channels and collections
changes: a channel's or collection's fields, a collection's channels or their
order, a favorite, a hidden collection, a grant, or the profile's own limits.
It says nothing about another profile and does not change for an edit the
profile cannot see. It does not follow the schedule: programs can change
while it stays the same.

Keep the revision of the lists you hold. When a response or an
[event](#events) carries another, reload the channel list and the collections
and drop guide pages and cursors.

## Collections

`GET /api/v2/tv/collections` answers `{items, uncollected_count,
lineup_revision}`. Each item is `{id, name, channel_ids, channel_count,
hidden}`: a named group of channels in the administrator's order, with the
channels of it the profile sees, never empty. `channel_count` is how many
those are. A collection that keeps source groups in sync (see "What a
collection holds") can hold tens of thousands of channels, so
its `channel_ids` is empty: read its channels with `collection_id` on the
channel list, the guide or On Now, and count them by `channel_count`.
`uncollected_count` is how many of the channels the profile lists no
collection it is shown holds (a collection it hid is not shown): the length
of On Now's list with `uncollected`.

A collection appears only if the profile can see at least one of its
channels. A child profile must also have a direct grant for the collection.
Other profiles see collections shown by default and collections granted to
them. An account or group allowance can give a profile access to channels in
a collection without making the collection itself appear.

`include_hidden=true` adds the collections the profile hid itself, each with
`hidden: true`, in the same order, so a client can offer to show them again.
A hidden collection the profile would no longer be shown anyway is not
listed.

## Groups

A live source puts most of its channels in groups, named in its list ("News",
"Sports"). `GET /api/v2/tv/groups` answers `{items, page, lineup_revision}`:
each item is `{name, channel_count}`, a group of the acting profile's listed
channels and how many of them are in it, by name without regard to case, at
most 1000 a page (`limit`, 1 to 1000; follow `page.next_cursor` as on the
channel list).

- A group is a view of the profile's own lineup, never access. Only a group
  with at least one channel the profile lists is here, and the count is the
  profile's: a channel that its limits, its grants or its own hidden
  collections take out of its list is in no name and no count.
- The same name from two sources is one group. Which source a channel came
  from is not shown to viewers, so two groups of one name could not be told
  apart.
- A group is not listed while one collection the profile is shown keeps it
  in sync and holds every channel the profile lists under its name: the two
  would be one list twice. Leaving a channel out of the collection, hiding the
  collection, or a second source with a group of that name brings it back.
  Only the list leaves it out: `group` still narrows the channel list, the
  guide and On Now by it, and a row on Home that shows it stays.
- A channel in no group, and every scheduled channel, is in none. The empty
  name is never a group: such channels are in the channel list without a
  `group` filter.
- A name is the source's text made fit to show. Each run of spaces, tabs or
  line breaks becomes one space and the ends are trimmed. Invalid UTF-8,
  other control characters and invisible format characters (byte order
  mark, zero-width space, word joiner, soft hyphen, the marks that override
  text direction) are dropped and leave nothing in their place. The two
  joiners, U+200C and U+200D, stay between two visible characters, where
  scripts and emoji need them, and the tags of a subdivision flag stay after
  its flag. The text is in NFC, so a name written two ways is one group, and
  it is at most 200 characters, never cut inside a character. It is data, not
  translated. Send it back as it came, as `group` on the channel list, the
  guide and On Now (at most 1,024 characters); the server reads what it is
  sent by the same rules, so a cursor is good for any spelling of one group.
- A refresh that moves channels between groups changes `lineup_revision`, as
  any change to a channel the profile sees does.

The list is computed from the profile's cached lineup and costs no read of
its own.

## Channels

`GET /api/v2/tv/channels` answers `{items, page, lineup_revision, position}`, at most
500 channels a page (`limit`, 1 to 500). A server holds at most 500
server scheduled channels. When `include_personal=true` or live channels are
present, a lineup can span multiple pages, so follow `page.next_cursor`
(as `cursor`) while `page.has_more` is true. Every page of one read is of one lineup: a
cursor from a lineup that has since changed, or sent with another
`collection_id`, `favorites_only`, `mode`, `group` or `q`, answers `400
invalid_cursor`, and the client starts again from the first page. The order is lineup order:
channels whose number reads as a number (`5`, `5.1`, `5-2`) by that number,
then the others by number as text, then by name. `collection_id` keeps one
collection's channels in that collection's order, and answers `404` for a
collection the profile is not shown. `favorites_only=true` keeps the
profile's favorites. `mode` keeps the `scheduled` channels or the `live`
ones: the list is then of those channels alone, so `position` and its total
count no others. A client that plays one kind sends it rather than dropping
the others from each page. `group` keeps one [group](#groups)'s channels; a name
that is no group of the profile's gives an empty list, not `404`. `q`
[searches](#search-and-positions) the list. The filters combine. A profile
that is allowed no channel gets an empty list. `position` is
`{offset, total, previous_cursor}`: where the page starts in the list, how
many channels the list holds, and the cursor of the page before
([Search and positions](#search-and-positions)).

`program_kind` keeps the channels whose program on air now is of that
[`kind`](#programs): `movie`, `series`, `sports`, `news`, `kids`, `music`,
`documentary` or `shopping`. It is what is on now that decides, also when the
guide is read for another day. Only a program the profile may play counts, and
a program of no known kind is of none. It narrows every other filter. Channels
come and go as their programs do, within 30 seconds. A guide refresh that
changes only the kind of a program on air can take up to two minutes to move
its channel; until then the row's own `kind` can already be the new one. The
answer carries `search_revision` as a search's does, a cursor of an earlier list is refused
with `400 invalid_cursor`, and a client reads the list again on a clock.
`search_partial` with it means that what is on was not read in time: the list
is empty and worth asking for again.

### Search and positions

The channel list, the guide and On Now take the same search and the same
ways to open a page anywhere in a list, so a client never has to load a
lineup of hundreds of thousands of channels to find one.

| Parameter | Meaning |
| --- | --- |
| `q` | Find channels by name, call sign, number or the title of a program the profile may see that is on air or starts within the next 24 hours. Match every word without regard to case. At most 200 characters. Words after the eighth are ignored. Text with no words (spaces alone) narrows nothing. |
| `around` | Open the first page with this channel near its middle: the player opens its list on the channel playing. A channel the list does not hold answers `404` with the not-found problem for a TV channel, whether it is withheld, filtered out or does not exist. |
| `from_number` | Open the first page at the first channel whose number is this number or after it, for number entry: `105` opens at 105, or at the next number after it. Past the last channel the page is the list's last. |
| `offset` | Open the first page at this place in the list the query names, counting from 0 as `position.offset` counts (`collection_id`, `favorites_only`, `mode`, `group` and `q` applied; for a search, in its ranked order): for a client that knows `position.total` and jumps, after a scrollbar drag, to a place far down a long list. At most 10,000,000. An offset at or past the list's end answers no channel, with `position.offset` as sent, `position.total`, and `position.previous_cursor` to the list's last page. |

- A search compares text as the [group rules](#groups) clean it (control
  and invisible characters dropped, spaces collapsed, NFC), in lower case.
  Lower case is the simple one-to-one mapping: `ss` does not find `ß`, and
  Turkish dotless `ı` is not `i`. Accents of Latin, Greek and Cyrillic
  letters are set aside: `cafe` finds `Café`, and `café` finds `Cafe`.
  Within each rank below, the channels that answer the search with its
  accents as typed come first. The marks of other scripts (a Devanagari
  vowel sign, Arabic vowels) are part of their letters and are compared, and
  letters that are not an accented letter (`ø`, `æ`, `ł`, `ß`) are compared
  as they are. A word made of those accents alone (combining marks, U+0300
  to U+036F) is left out of the search, and a `q` of such words alone is
  no search. A search's cursor keeps its accents: `cafe` and `café` rank
  differently, so they are two searches. Only the first 64
  bytes (UTF-8) of a name, a call sign and a number are searched: about 21
  characters of Chinese or Japanese. It
  ranks what it keeps: first the channel whose number is the search (a
  search of one word), then the channels whose name begins with it, then the
  rest; each in the list's own order (lineup order, or the collection's).
- A search also finds a channel by the title of the programme it has on air
  (the title holds every word of `q`, compared as names are, accents aside). Such a
  channel comes after every channel the search finds by its name, call sign
  or number: those whose title holds the search as typed first, then those
  that hold it only with accents aside, each in lineup order (in a
  collection, those of the collection, after its own). A channel found both
  ways is found by its name. Only a programme the profile may see now counts:
  one the guide shows it, by the same rules (rating, grants, a scheduled file
  it may play); time with no listing, which names the channel, is not searched.
- After those come the channels with such a programme starting within the next
  24 hours, by the same rules, the one that starts soonest first. A server with
  a very large guide and a small lineup cache looks fewer hours ahead, and the
  answer does not say so. A channel is in the list once: by its name, else by
  what is on, else by its soonest upcoming programme that answers the search.
- Each channel of a list read with `q` says what it was found by in
  `matched`: `{"by": "channel"}`, or `{"by": "program", "program_title":
  "...", "program_id": "...", "program_start_at": "...", "program_end_at":
  "..."}`, or the same with `"by": "upcoming"`. Show the title, and for an
  upcoming programme its time, under the channel's name. What is on air
  is kept for every channel and brought up to date at most every 30
  seconds: a programme that began since may not be found yet, one that has
  ended is never found, and a programme a guide refresh renamed in place is
  found by its new name within a few minutes. Right after the server starts
  or its channels change, a search may find channels by their names alone
  while the first program index loads. Such a page carries
  `search_partial: true`. Refresh even an empty search after a short wait.
- For a search, `search_revision` identifies the ordered program matches
  visible in this list. A program can start or end without moving
  `lineup_revision`. When matches change, the server refuses a cursor from
  the old results with `400 invalid_cursor`. Restart the search and replace
  the old pages. On Now checks program matches at the cursor's original
  `server_time` and still applies current access rules.
- The web client refreshes partial results after about five seconds.
  In a visible tab it refreshes active searches each minute or sooner
  when a program ends.
- A search only finds what the list shows: a channel the profile does not
  list is in no result and no `total`.
- A search of no words (spaces or invisible characters alone) is no search,
  for the cursor too: its cursor and a cursor of the same list without `q`
  are one.
- `around`, `from_number` and `offset` open a first page and cannot be sent
  with `cursor`, nor with each other (`offset` with either is `422` at
  `query.offset`, `offset` with `cursor` too, even at 0). `from_number` needs lineup order, so it cannot be sent with
  `collection_id` or `q`, nor with `around`. A number that is not a channel
  number (`5`, `5.1`, `5-2`) is `422` at `query.from_number`; `q` past its
  bounds is `422` at `query.q`.
- `position.previous_cursor`, sent as `cursor` with the same query, reads
  the page that ends where this one starts, as long as `limit` (or the
  start of the list) allows; `page.next_cursor` reads on. Both work from any
  page, so a list opened in the middle pages both ways. A cursor of a page
  opened with `around` or `from_number` is a cursor of the list itself: the
  next request does not send the position again.
- A cursor belongs to its search as the server reads it: other spacing or
  case is the same search; other words, or the same words in another order,
  is another search.
- `position.total` is the count of the query, search included: what to
  show as "N channels".
- Pages opened by `offset` read the current list. Combine them only when
  `lineup_revision` and, for a search, `search_revision` agree, even if
  `position.total` stayed the same. Cursors carry both revisions. An offset is a place in what the profile lists, so it shows
  nothing a page read from the start would not; the guide's limits cut a
  page opened by offset as any other, and its `page.next_cursor` goes on
  from the last row it holds.
- The first read of a search searches the profile's lineup once (a few
  milliseconds at 200,000 channels); its next pages, and a page opened
  around a channel in it, reuse that result.

A channel is `{id, number, name, callsign, mode, tags, content_rating, group,
color, logo_url, on_screen_logo, on_screen_logo_url, unplayable, favorite, listed}`. `id` is its identity: key favorites, the
last channel and caches by it. `number` is a display string that two channels
can share, and `number`, `callsign`, `content_rating`, `group`, `color` and
`logo_url` are absent when the channel has none. `group` is the
[group](#groups) its source puts it in. `favorite` and `listed` are the acting
profile's, so a cached channel belongs to the profile it was read for.
[Channel branding](#channel-branding) covers `color` and `logo_url`.

`unplayable` is absent on a channel that may play. `unsupported` means the
server found the channel's stream to be of a kind it cannot play, for anyone:
starting it answers `422 tv_unsupported_source`. The channel stays in every
list; mark it there. The member goes away when the server drops the finding,
after 24 hours, when a refresh finds the channel's entry changed or when an
administrator refreshes the source. A connected client gets `tv.guide_changed`
when the server makes the finding.

`listed` is false when the profile hid every collection that shows the
channel and the channel is not a favorite, when the profile hid the server
channel individually or turned off all server channels (even if marked as
a favorite), and on a live channel where the
profile's limits allow nothing. The channel list and the guide
leave such a channel out. `GET /api/v2/tv/channels/{channel_id}` still reads
it and tune still answers it.

### Channel branding

Every read that carries a channel carries its branding: the channel list, a
channel read, guide rows and on-now items. Both members are optional, and a
channel with neither is drawn from its number or name.

`color` is a name from a fixed list, not a color value. Each client draws
the name from its own theme, so one name reads well on a dark and a light
background and on a television, and an administrator cannot choose a color
that disappears against either. That is why the server takes no hex value:
it cannot check a free color against themes it does not know. Use it for
the channel's tile and for accents such as a progress bar. A client that
gets a name it does not know treats it as absent; names are only ever added.

The reference values are for a tile on the dark theme with white text. Each
has a contrast of at least 4.5:1 against white. The darker ones (indigo,
purple, slate) are close to the dark page background, so give the tile a
border or use a lighter tint of the same hue there.

| `color` | Dark-theme tile | | `color` | Dark-theme tile |
| --- | --- | --- | --- | --- |
| `red` | `#dc2626` | | `blue` | `#2563eb` |
| `orange` | `#c2410c` | | `indigo` | `#4f46e5` |
| `amber` | `#b45309` | | `purple` | `#7e22ce` |
| `green` | `#15803d` | | `pink` | `#be185d` |
| `teal` | `#0f766e` | | `slate` | `#475569` |
| `cyan` | `#0e7490` | | | |

`logo_url` is an image an administrator uploaded: WebP, at most 300 pixels
wide, with its transparency kept. It is a presigned, short-lived URL of the
artwork route, like every catalog artwork URL ([images API](images-api.md)),
so read it again with the channel and do not store it. Draw it on a neutral
or `color` tile. Without one, draw a monogram on `color`: the channel's
number, or the first letters of its name.

A live channel without an uploaded logo gets the logo its source names, when
it has one; see [Channel logos](#channel-logos).

A change to either moves `lineup_revision`, and the profiles that see the
channel get `tv.collections_changed`.

### On-screen logo

`on_screen_logo` on a scheduled channel says how the player draws
`on_screen_logo_url` over the picture. The image is one an administrator
uploaded for that (`putAdminTVChannelOnScreenLogo`), at most 500 pixels wide,
else the channel's logo. The two members are always present together. The server only stores the values. It never puts the logo
in a stream, so it changes nothing about how a file is delivered. It is
absent when the administrator turned it off, on a channel with no image and on
every live channel. A client that does not know the member draws no logo.

- **When.** Work it out from the position of the picture in the file, not
  from a clock, so every viewer sees the logo over the same pictures, and a
  pause or rewind changes nothing. Each period of `every_seconds`, counted
  from the start of the file, has one showing of `show_seconds`, due when the
  period starts. `every_seconds: 0` keeps the logo up.
- **Tuning in.** With `show_on_tune`, also show it once for `show_seconds`
  each time the viewer comes to the channel, by the device's clock. Begin when
  it can first be seen: the picture plays, the controls are away and no marker
  it avoids is on. The next program on the same channel, a retry and a return
  from pause are not a new tune. The periods above go on as they were.
- **Credits.** With `avoid_credits`, keep it off inside the file's intro,
  recap, credits and preview markers. A showing due inside one starts when
  the marker ends, unless its period is over by then. A marker that begins
  during a showing hides the logo. If the marker ends before `show_seconds`
  run out, the logo comes back for the rest; the showing is not extended.
- **Look.** `style: color` draws the image as it is, and `white` turns every
  pixel white and keeps its transparency. `opacity_percent` applies to the
  whole image. Draw no logo for an unknown `corner`, `anchor` or `style`.
- **Where.** `corner` is physical, not mirrored in right-to-left languages.
  With `anchor: picture`, place the logo in the fitted video without the
  player's bars, and wait until the video's aspect ratio is known. With
  `screen`, or when the video is cropped to fill the player, use the whole
  player. `width_percent`, `margin_x_percent` (from the side `corner` names)
  and `margin_y_percent` (from the top or bottom it names) are all
  percentages of that area's width. Scale the logo proportionally to fit a
  box `width_percent` wide and at most as tall, aligned to `corner`.
- **Controls.** Hide it while the player's controls show, and draw it under
  subtitles.
- **Burn-in.** Move it a little every few minutes by the device's clock, not
  the file position: the position restarts with each program, so on a channel
  of short clips the logo would never move. Draw nothing when
  `tv.on_screen_logos` is off or cannot be read.
- **Failure.** A logo that does not load is left out. It never delays or
  stops the picture.

### Channel logos

A playlist entry can name a logo, and a guide file can name an icon for each
of its channels. The server fetches these itself and serves them from its own
route; a client never gets a source's logo address, and never asks the
provider for anything. Those addresses can carry account details, and a
request to them tells the provider who is watching.

`logo_url` of a live channel is, in this order: the logo an administrator
uploaded; else the logo its playlist entry names; else the icon of the guide
channel it is mapped to; else absent. The playlist's logo comes before the
guide's icon because it belongs to the entry the channel was made from, while
a guide channel is matched by guide id or by name and is often shared by
several channels (a standard and a high-definition feed). A logo the server
could not get is left out of the next reads, and the next one in the order
is offered, until the server tries it again.

A source logo's URL looks like

```text
/api/v2/tv/channel-logos/{channel_id}/{digest}?exp=…&sig=…
```

where `digest` stands for the logo's address and is not the address. On a
server whose artwork is in object storage, once the logo is stored there,
`logo_url` is instead the address the storage gives, absolute and off the
server, as a poster's is (a presigned, public or token URL): draw it as it
is, without `w`. It is a 256-pixel WebP and needs no retry: it is handed out
only once the image is stored. Treat
the URL as opaque, read it again with the channel, and do not store it: it is
signed for a day. The signature is its authorization, as for artwork, so an
image element can load it without the session's token. Add `w` with the size
in device pixels the logo is drawn at, on its longest edge; the server
answers the smallest of 64, 128 and 256 at least that large, or 256, which is
also what a URL without `w` gets. Ask for one size for every tile of a
channel, so its tiles share one request: the web asks for 128. The answer is WebP with transparency kept,
the logo fitted in that square without distortion and never enlarged, with
`Cache-Control: private, max-age=…` (at most an hour) and an `ETag`; asking
again after that costs a `304`. A `Range` request is answered `206` or `416`.

The signature is checked on every request, and so is what the channel names:
once a channel or its source is turned off or removed, the channel gets an
uploaded logo, or its source
names another logo, its old URL answers `404` within half a minute, whether
the server has the image or not.

The server fetches the logos of the channels viewers can see in the
background: when it starts, and within a minute of a source's refresh or an
edit of its channels. A logo it has not fetched yet (a large source still
being worked through, a channel just turned on) is fetched the first time a
client asks for it, ahead of that background work. That first request may
wait a few seconds, or answer `503` with `Retry-After` while the fetch goes
on. Draw the monogram meanwhile, and
ask again later; the web asks again after 3, 6 and 12 seconds. A `404` means
there is no logo to be had: draw the monogram and do not ask again for that
URL; the web remembers it for ten minutes, for every tile of the channel.

Each address (an IPv6 client by its /64) has a budget of logo requests that
cost the server something: a logo it has not stored yet, and a URL it did not
sign. A stored logo, and a
`304`, are never counted, so a page whose logos are stored shows them however
fast it is scrolled. Past the budget a request answers `429` with
`Retry-After`: like a `503`, that means ask again later, never that the logo
is broken. The budget is the server's own, apart from the address's other API
requests and from the posters'.

Logos come in every shape, and many are light or dark art on a transparent
ground. For a source logo the server has rendered, `logo_tone` says what its
art is, as the server judged it from the logo's pixels by the rule below:
`light` art goes on the dark plate, `dark` art on the light one. Use it when
it is there: a logo read from storage on another origin cannot have its
pixels read in a browser. When it is absent (an uploaded logo, a logo not
rendered yet, or one that brings its own ground) judge the loaded logo
yourself.

Fit logos inside the channel's tile with some padding, and put a logo
with a transparent ground on a plate that suits its art: the web judges the
mean brightness of the logo's opaque pixels and uses a light plate
(`#f4f4f5`) under dark art and a dark one (`#27272a`) under light art, in
both themes, and leaves an opaque logo, or a tile with a `color`, as it is.

What the server does, so clients need not: it fetches each address once
however many channels name it, a few at a time per host, per source and in
all, with the requests to one host spaced; it accepts PNG, JPEG, WebP and GIF
(the first frame) by their bytes, refuses SVG and anything larger than 2 MiB
or 4096 pixels on a side, and remembers a failure for a day (a missing or
refused logo) or for minutes to hours (one it could not reach, or could not
decode or store just then). A failure is held against the source as it was:
an edit or a refresh of the source tries again, and another source naming the
same address tries for itself. A fetch nobody waits for any more is dropped
before it starts, so a fast scroll does not hold back the rows on screen. It
keeps the logos on its own disk, bounded and evicting the least recently used,
and fetches a stored one again after a week. Each server of a deployment keeps
its own copy.

A source's configured `User-Agent` is sent with every logo request, to the
logo's host whatever it is; its other headers go only to the source's own
host. Keep credentials out of a `User-Agent`.

An administrator's channel read carries `live.source_logo_url`, the logo the
channel's source names, also where viewers get none: beside an uploaded logo,
for a channel turned off or no longer listed, and for a source that is off.
It is the shared store's URL when the image is stored there and viewers see
it on that channel, else this route with `scope=admin`: signed under a key of
its own, so no viewer's URL can be turned into one, valid for an hour and a
half at most, and checked against what an administrator's read names for that
channel. An image only an administrator sees is kept on the server's disk and
never written to the shared store. The logo of a source that is off is served
only as it is stored (on the server's disk or in the shared store) and never
fetched; until it is, the read carries none. While live channels are off the
read carries none.

## Guide

`GET /api/v2/tv/guide` reads a window of the guide, a page of channels at a
time.

Each page carries `position` as the channel list does
([Search and positions](#search-and-positions)). A page read with
`position.previous_cursor` meets the guide's cell and size limits from its
end: when they cut it, it keeps the channels nearest the page after it, so
paging back never skips one.

| Parameter | Meaning |
| --- | --- |
| `start` | Start of the window, RFC 3339. The server's current time when absent. |
| `end` | End of the window: after `start`, at most 6 hours from it. 3 hours after `start` when absent. |
| `limit` | Channels per page, 1 to 50, default 25. |
| `cursor` | `page.next_cursor` of the page before (or `position.previous_cursor` of the page after), sent with the same query. `limit` may differ. |
| `collection_id`, `favorites_only`, `mode`, `group`, `program_kind` | As on the channel list. |
| `q`, `around`, `from_number`, `offset` | As on the channel list ([Search and positions](#search-and-positions)). |
| `channel_id` | Read one channel's row instead of the listed channels. See [One channel](#one-channel). |
| `include` | `summary` adds what the catalog shows of each program's item. See [Program summaries](#program-summaries). |
| `image_size`, `poster_width`, `backdrop_width`, `logo_width` | Size the summaries' artwork, as on the catalog routes ([images API](images-api.md)). Read only with `include=summary`. |

The response is `{items, page, lineup_revision, start, end, server_time,
timezone, utc_offsets}`, and `summaries` with `include=summary`. Each item is `{channel, cells}`. The cells of a row tile the
window: in time order, the first starting at `start`, each starting where the
one before ends, the last ending at `end`. A cell is
`{start_at, end_at, status}` and one of

- `status: "program"` with `program`, a program the profile may play. The
  program keeps its own `start_at` and `end_at`, which can lie outside the
  cell when the window cuts it;
- `status: "block"` with `block`, a run of short programs shown as one
  entry: see [Blocks of short programs](#blocks-of-short-programs); or
- `status: "unavailable"` with `reason: "no_program"`: nothing is scheduled,
  the scheduled file is gone, or the profile may not play it. The three are
  not told apart, and adjoining stretches of them are one cell with no title,
  id or artwork.

What a client must handle:

- **Limits.** A response holds at most 1,500 cells and 2 MiB. A page ends
  before the channel that would pass either, so a page can hold fewer
  channels than `limit`; follow `page.next_cursor` while `page.has_more` is
  true.
- **`end` is per page.** When one channel alone would pass a limit, the page
  is that channel cut short in time. That page and the pages after it report
  an earlier `end` than the request asked for. Read `end` from every page,
  and read the rest with a new request that starts at that `end`.
- **Cursors.** A cursor belongs to the profile, the query and the lineup
  revision it was issued under. After the lineup changed it answers
  `400 invalid_cursor`: start again from the first page. A favorite or a
  hidden-collection write by the same profile changes the revision too.
  `limit` is not part of the query a cursor belongs to. A cursor is a
  position in the channel list, so the next page may ask for another
  `limit` and continues from the same channel. On-now cursors follow the
  same rule.
- **`server_time`.** Place the now-line by `server_time`, corrected for the
  time since the response, not by the device's clock alone.
- **`timezone`.** Every instant is UTC. `timezone` is the profile's
  `tv.timezone` setting (`UTC` when unset): render times in it.
- **`utc_offsets`.** The same zone for a client with no time zone database:
  see [Time zone offsets](#time-zone-offsets).
- **Bounded text.** A guide row carries text cut to fixed lengths: a
  program's title and subtitle and a channel's name to 500 characters;
  number, callsign and ratings to 64; at most 20 categories or tags of 100
  characters each. `getTVChannel` and `getTVProgram` carry the text whole.
  Key on `program.id` and `channel.id`, never on text.

A `start` or `end` outside the years 1970 to 9999, an `end` not after
`start`, and a window longer than 6 hours answer `422`.

The server keeps each channel's timeline from 48 hours back to 14 days ahead.
A window outside that reads as unavailable time.

### Program summaries

A guide program is compact text the schedule stored. `include=summary` adds
what a cell's title and the selected program's details need, read from the
catalog for the acting profile:

```
GET /api/v2/tv/guide?include=summary&backdrop_width=640&logo_width=480
```

Each program then carries `media_item_id`, and the page carries `summaries`,
an object keyed by that id:

```json
{
  "items": [{"channel": {"id": "ch-000", "name": "Movies", "color": "indigo"}, "cells": [
    {"start_at": "2026-01-02T18:04:05.000Z", "end_at": "2026-01-02T19:22:00.000Z", "status": "program",
     "program": {"id": "prog-1", "title": "The Glass Horizon", "media_item_id": "movie:the-glass-horizon"}}
  ]}],
  "summaries": {
    "movie:the-glass-horizon": {
      "media_item_id": "movie:the-glass-horizon",
      "type": "movie",
      "title": "The Glass Horizon",
      "year": 2024,
      "runtime": 112,
      "content_rating": "PG-13",
      "genres": ["Science Fiction", "Thriller"],
      "overview": "When an orbital weather array begins recording echoes from the future…",
      "backdrop_url": "/api/v2/artwork/…/backdrop/w780.3f6c1d0a.webp?exp=…&sig=…",
      "backdrop_thumbhash": "3OcRJYB4d3h/iIeHeEh3eIhw+j3A",
      "poster_url": "/api/v2/artwork/…/poster/w342.3f6c1d0a.webp?exp=…&sig=…",
      "poster_thumbhash": "1QcSHQRnh493V4dIh4eXh1h4kJUI",
      "logo_url": "/api/v2/artwork/…/logo/w500.3f6c1d0a.webp?exp=…&sig=…"
    }
  }
}
```

A summary is `{media_item_id, type, title, series_id, series_title,
season_number, episode_number, year, runtime, content_rating, genres,
overview, backdrop_url, backdrop_thumbhash, backdrop_is_episode_still,
poster_url, poster_thumbhash, logo_url}`. The members are the catalog item
card's, under the same names ([catalog API](catalog-api.md)):

- `type` is `movie` or `episode`. `title` is the item's own: the movie's, or
  the episode's. An episode also has `series_id`, `series_title`,
  `season_number` and `episode_number`; its heading is `series_title`.
- `year`, `content_rating` and `genres` are the movie's, or the episode's
  series'. `runtime` is the item's own, in minutes. The slot's length is its
  `start_at` and `end_at`, not `runtime`.
- `backdrop_url` is a 16:9 image: the movie's backdrop, or the episode's
  still when it has one and its series' backdrop otherwise;
  `backdrop_is_episode_still` says which. `poster_url` and `logo_url` (the
  title's clear logo) are the movie's, or the series'.
- Artwork URLs are the presigned URLs the catalog routes return, sized by the
  same parameters, with the same ThumbHash placeholders. A placeholder is
  sent only with its URL.
- Bounds: `overview` is cut to 280 characters, `title` and `series_title` to
  500, at most four `genres`. `getCatalogItem` carries everything whole.

**Access.** A summary is read through the catalog's own card read under the
acting profile's access: library access, rating ceiling, advisory age and
title allowances, and the text is in the profile's metadata language. It
says nothing `getCatalogItem` would not say to the same profile for that
`media_item_id`. A cell that reads `unavailable` has no program, so no id and
no summary; `summaries` holds only the items the page's own cells name. A
program whose `media_item_id` has no entry has no summary: draw it from the
program alone.

An artwork URL is not checked against a profile when it is fetched. The
artwork route is public and takes a signed, expiring URL; access is decided
when the server issues the URL, here as on every catalog route. Do not pass
one profile's URLs to another.

**Cost.** Summaries are opt-in because they are large. Measured with typical
catalog data, a guide cell is about 300 bytes and a summary about 1,250, so
1,500 cells with a summary each would be over the 2 MiB limit, and a client
that draws text only should not pay for them. `summaries` holds each item
once however many cells play it, and its bytes count against the page's
limit, so a page with summaries can hold fewer channels than one without;
follow `page.next_cursor` as always. A typical page (25 channels, 3 hours)
is about 230 KiB with summaries.

`TestTVReadsRunAFixedNumberOfStatementsDB` counts the statements a page
runs with the lineup cache off and no search, including the opening and
commit of the transaction. The count is independent of the page size.

| Read | Statements |
| --- | --- |
| Channel list | 6 |
| Guide page | 9 including the list's 6, slots with file access, program details and the profile's time zone |
| Guide page with `include=summary` | 9, plus 2 when the page plays only films, 4 when only episodes, 5 when both: 9 to 14 |
| On-now page | the same as a guide page with summaries: 9 to 14 |
| On-now of one channel (`channel_id`), with any `upcoming` | the same as an on-now page: 9 to 14 |
| On-now of a channel outside the projection (`404`) | the channel read's: the lineup alone, no slot |

The guide reads compact slots in page order, checks file access and
combines adjacent short programs as it reads. It loads program details only
for cells that need them. A page of blocks or unavailable time therefore
runs 8 statements, including with `include=summary`. On Now runs 8 when it
has nothing scheduled and 9 when all scheduled files are unavailable.

14 is the most for a profile that reads titles in the language they are
stored in. A profile whose metadata language differs from a title's adds
one lookup per language on the page, on top of these figures; that case is
not pinned.

Every request also runs what any profile-scoped request runs before its
handler, and a TV request one read of the server's TV settings for the
on/off gate. On a server whose request log counts statements per request
that was three more than the figure above for the same read at the time of
writing: 9 for the channel list, 12 for a guide page, 14 for a page with
summaries of films only, 16 for episodes only and 17 for both, and 11 for an
on-now page with nothing scheduled. Those three are not part of the figures
above and can change with the sign-in path.

A cursor belongs to the query, `include` and the image parameters included.

### Blocks of short programs

A channel of music videos or shorts schedules hundreds of programs a day. A
guide row of them is hundreds of cells too narrow to read, so the guide
merges them. Each channel has a minimum guide duration,
`guide_min_duration_seconds` on the admin routes: 300 by default, 0 to 3600,
and 0 turns merging off for the channel.

A run of two or more consecutive programs on a channel, each shorter than
the channel's minimum, is one cell:

```json
{
  "start_at": "2026-01-02T18:30:00.000Z",
  "end_at": "2026-01-02T19:00:00.000Z",
  "status": "block",
  "block": {
    "start_at": "2026-01-02T18:30:00.000Z",
    "end_at": "2026-01-02T19:00:00.000Z",
    "program_count": 12
  }
}
```

- `block.start_at` and `block.end_at` are the run's own: the start of its
  first program and the end of its last. Like a program's, they can lie
  outside the cell when the window cuts it. `program_count` counts every
  program of the run, whatever part of it the window shows.
- A block carries no title, program, `media_item_id` or summary, and the
  server sends no text for it. Word it in the client from `program_count`
  ("12 short programs") and the span. It does not carry the title of its
  first program: that would label half an hour of different clips with one
  of them, and a client that shows a cell it does not understand as
  something specific is worse than one that shows it as nothing.
- A client that does not know `block` should treat any status it does not
  know as `unavailable`. That is safe and it is not good: such a client
  shows a playing run of short programs as time with nothing on, for as
  long as the run lasts, which on a channel of clips is the whole row, while
  the channel tunes and on-now shows what is playing. The default minimum
  is on for every channel, so a guide should learn `block` before it is
  pointed at a server with this change. A client that takes "what is on"
  or "what is next" from a guide row is wrong in the same way: see
  [One channel](#one-channel).
- A program exactly as long as the minimum is not short. A short program
  with no short neighbor stays a `program` cell, title and summary included.
- Programs are "consecutive" when each starts where the one before ends. A
  gap parts a run.

**Where blocks start and end.** A block is a property of the schedule, not
of the request: the same timeline gives the same blocks at any window,
`limit`, page and cursor, so cells do not move as a client scrolls or pages.
A run is cut at the first program that starts at or after each half-hour
mark of UTC (`:00` and `:30`), so a channel that is all clips is a block
about half an hour long for every half-hour, and no block is longer than
half an hour plus one program. Half-hour marks of UTC are on the hour or
half-hour in every time zone whose offset is a multiple of thirty minutes,
so blocks line up with a guide's grid lines there. A cut can leave one short
program alone between a mark and a long program; it is then a `program`
cell.

**Access.** Blocks are made of the programs the profile may play and of no
other. A program it may not play reads as unavailable time, as it does when
programs are shown one by one, and it parts the run it would have been in.
So a block's span and count are of programs the profile could see as
separate entries, and a hidden program is in no block. Two profiles can
therefore see different blocks on one channel.

**What does not change.** [On now](#on-now) and [tune](#tune) answer the
program that is playing, with its own `start_at` and `end_at`, never a
block, so progress bars and refresh times stay true.
`GET /api/v2/tv/programs/{program_id}` still reads a program inside a block.
Playback and the schedule are untouched. A change of a channel's minimum
moves `lineup_revision`, so clients drop the guide pages they hold.

**Cost.** Merging adds no statement to a guide page. So that a block is
whole wherever the window cuts it, the server reads more slots in the query
it already runs: from half an hour plus the largest minimum on the page
before the window (at most 90 minutes) to half an hour after it. A page
whose channels all have a minimum of 0 reads the window alone. A page
whose cells are all blocks names no item and reads no summary. Measured on a
seeded channel of one-minute clips, a day read in four 6-hour requests with
`include=summary`: 1,440 cells and about 611 kB with the minimum off, 48
cells and about 11 kB at the default.

**What a client does with a block.** Place the cell by its own `start_at`
and `end_at`, like every cell, and label it with `program_count` and the
block's span, with no artwork. Selecting it should not open a
program: show the channel and the span, offer to tune the channel, and take
what is playing from on-now. Do not expect blocks to tile a row: programs
and unavailable time sit between them.

### One channel

`channel_id` reads the guide row of one channel without paging the lineup:

```
GET /api/v2/tv/guide?channel_id=ch-000&end=2026-01-02T21:00:00Z
```

The answer is a guide page like any other, with that channel as its one item
and `page.has_more` false. `start` and `end`, the cell and size limits,
`lineup_revision` and the error codes are those of any guide read. `limit`
is validated as on any guide read and has no effect: there is one row. A
channel whose row alone passes a limit is cut short in time and reports the
earlier `end`, as above.

The channel is read as `GET /api/v2/tv/channels/{channel_id}` reads it. A
channel the profile unlisted (`listed: false`) has a row here though the
paged guide leaves it out, and a channel outside the profile's projection
answers `404` `TV channel not found.`, whether or not it exists.

The row is a guide row like any other, so it merges
[blocks of short programs](#blocks-of-short-programs): on a channel of
clips the cell at the current instant, and the cells after it, can be
blocks, which name no program. Do not take "now" or "next" from it, and do
not tune to learn them: read
[one channel's on-now item](#one-channels-now-and-next), which names the
program playing and the programs after it for any channel this row can be
read for, an unlisted one included.

`channel_id` cannot be sent with `collection_id`, `favorites_only`, `mode`,
`group`, `q`, `around`, `from_number` or `offset` (nor, on On Now,
`uncollected`); that answers `422 validation_failed` at `query.channel_id`. One id per request.

### Time zone offsets

`utc_offsets` says what `timezone`'s offset from UTC is at every instant the
page names, so a client needs no time zone database to render them:

```json
{
  "start": "2026-03-28T23:00:00.000Z",
  "end": "2026-03-29T03:00:00.000Z",
  "timezone": "Europe/Berlin",
  "utc_offsets": [
    {"from": "2026-03-28T23:00:00.000Z", "utc_offset_seconds": 3600},
    {"from": "2026-03-29T01:00:00.000Z", "utc_offset_seconds": 7200}
  ]
}
```

The list is never empty and is in time order. To render an instant, take the
last entry whose `from` is not after it and add `utc_offset_seconds` to the
UTC time. `utc_offset_seconds` is negative west of UTC and need not be whole
hours.

The first entry's `from` is the page's `start`, or the start of the earliest
program on the page when that program began before the window. An entry
follows for each change of the offset up to the page's `end`, or to the end
of the latest program on the page when that is later. So the list covers a
cell's `start_at` and `end_at` and its program's own. Most pages have one
entry. A page whose time crosses a daylight saving change has two: above,
`00:59:59Z` reads 01:59:59 and `01:00:00Z` reads 03:00:00.

The list is per page, like `end`: read it from every page and do not apply
one page's list to instants outside that page. `timezone` and `utc_offsets`
always describe the same zone.

## On now

`GET /api/v2/tv/on-now` answers, for every channel the profile lists, what is
on air and what follows: the landing view of a guide, and the channel list of
a player. With `channel_id` it answers the same for one channel: see
[One channel's now and next](#one-channels-now-and-next). It is a route of its own, not a view of the guide: a guide page is
cells that tile a window, and this is two programs a channel with no window.

Each page carries `position` as the channel list does. A page holds at most
2 MiB; when that cuts it, a page read with `position.previous_cursor` keeps
the channels nearest the page after it, and a page opened `around` a channel
keeps that channel, as on the guide.

| Parameter | Meaning |
| --- | --- |
| `collection_id`, `favorites_only`, `mode`, `group`, `program_kind` | As on the channel list. |
| `uncollected` | Keep the listed channels that no collection the profile is shown holds, in lineup order: a client's shelf of "other channels" beside its collections, `uncollected_count` long. Narrowed by `favorites_only`, `mode`, `group` and `q` as any list is. Cannot be sent with `collection_id` (`422` at `query.uncollected`). |
| `q`, `around`, `from_number`, `offset` | As on the channel list ([Search and positions](#search-and-positions)). |
| `channel_id` | Read one channel's item instead of the listed channels. Cannot be sent with `collection_id`, `favorites_only`, `mode`, `uncollected`, `group`, `q`, `around`, `from_number` or `offset`. |
| `upcoming` | How many programs after the one on air each item lists, 0 to 5. Default 0: no list. |
| `limit` | Channels per page, 1 to 100, default 50. |
| `cursor` | `page.next_cursor` of the page before (or `position.previous_cursor` of the page after), sent with the same query. `limit` may differ. |
| `image_size`, `poster_width`, `backdrop_width`, `logo_width` | Size the summaries' artwork. |

The response is `{items, page, lineup_revision, server_time, timezone,
utc_offsets}`. Items are in lineup order, or the collection's. Each is
`{channel, now, reason, next}`, and `upcoming` when asked for:

```json
{
  "channel": {"id": "ch-000", "number": "1", "name": "Movies", "color": "indigo",
              "logo_url": "/api/v2/artwork/tv-channel-images/ch-000/logo/w300.9b8e4c57.webp?exp=…&sig=…"},
  "now": {
    "program": {"id": "prog-1", "channel_id": "ch-000", "start_at": "2026-01-02T17:30:00.000Z",
                "end_at": "2026-01-02T19:22:00.000Z", "title": "The Glass Horizon",
                "media_item_id": "movie:the-glass-horizon"},
    "summary": {"media_item_id": "movie:the-glass-horizon", "type": "movie", "title": "The Glass Horizon"}
  },
  "next": {
    "program": {"id": "prog-2", "start_at": "2026-01-02T19:22:00.000Z", "title": "The Long Voyage",
                "media_item_id": "episode:the-long-voyage-s02e05"},
    "summary": {"media_item_id": "episode:the-long-voyage-s02e05", "type": "episode", "title": "Landfall",
                "series_title": "The Long Voyage", "season_number": 2, "episode_number": 5}
  }
}
```

- `now` is the slot on air at `server_time`, when the profile may play it:
  exactly the slot [tune](#tune) answers `on_air` with at that instant.
  `program` is the compact program with `media_item_id`; `summary` is its
  [program summary](#program-summaries), under the same access rule. Draw
  progress from `program.start_at`, `program.end_at` and `server_time`,
  corrected for the time since the response.
- A channel with nothing to play still has an item, with `now` absent and
  `reason` `no_program`, as tune answers it. Nothing is scheduled, the file
  is gone and the profile may not play it are not told apart here either.
- `next` is the next slot the profile may play among the ten slots that
  follow the one on air, whatever `upcoming` is. It need not start where
  `now` ends. It is absent when none of those ten is playable or nothing is
  scheduled. Ten slots is how far the server looks ahead: it reads slots,
  not a stretch of time, so on a channel of long films that is days and on
  a channel of ten-second clips under two minutes. Past them it says
  nothing; read again later.
- `upcoming`, with `upcoming=N`, lists the first N programs after the one on
  air that the profile may play, in time order, each `{program, summary}` as
  `next` is; the first of them is `next`. They are single programs with
  their own `start_at` and `end_at`, never
  [blocks](#blocks-of-short-programs), whatever the channel's guide row
  shows. A program the profile may not play is left out, so two neighbors
  need not follow one another in time. They come from the same ten slots
  as `next`, so the list is shorter than N when fewer than N of those ten
  are playable (six or more withheld among them, in a row or not), and a
  shorter list is always the start of a longer one. Absent without the
  parameter and when none of the ten is playable.
- The ten slots are counted whether or not the profile may play them, and
  the count does not grow with `upcoming`, so a longer list reaches no
  further. What that count can tell a profile with withheld programs: when
  `next` is absent or the list is short while the guide shows a later
  program, at least that many slots lie before it. The guide shows the
  length of that time and not how many programs fill it.
- Every page of one read is for the first page's `server_time`: the cursor
  carries the instant, so a page read with a cursor reports that instant,
  not the clock at the answer. A cursor is good for five minutes after its
  read's first page. Expiry or a change in the lineup or search revision
  produces `400 invalid_cursor`. As on the guide, start again from the
  first page and replace the items already shown. The same answer covers a
  cursor whose instant is more than five minutes ahead of the server's
  clock, which happens only when that clock was set back. Read the pages one after
  the other; do not keep a cursor to fetch the next page when the viewer
  scrolls later.
- `timezone` and `utc_offsets` are the guide's, covering every program on the
  page.
- Errors are those of the other viewer reads: `409 capability_disabled`
  while TV channels are off, `404` `TV collection not found.` for a
  collection the profile is not shown, `422` for a bad `limit`.

### One channel's now and next

This is where a client learns what is playing on one channel and what
follows: the watch page's banner and "Up next", the details of a channel,
the last-watched card.

```
GET /api/v2/tv/on-now?channel_id=ch-000&upcoming=5
```

The answer is an on-now page like any other with that channel as its one
item and `page.has_more` false, so the code that draws a lineup item draws
this one. The item's `now`, `reason`, `next` and `upcoming` are as above.

- The channel is read as `GET /api/v2/tv/channels/{channel_id}` reads it. A
  channel the profile unlisted (`listed: false`) has an item here though the
  lineup read leaves it out.
- A channel outside the profile's projection (not granted to a child, over
  the rating ceiling, turned off) answers `404` `TV channel not found.`,
  the answer for an id that never existed, at the same cost.
- It is a read. It starts nothing, writes nothing, and is not counted as a
  tune (`silo_tv_tunes_total` does not move). Tune when the viewer plays
  the channel, not to learn what is on.
- On a channel of short clips, ask for `upcoming=5` and step through the
  list by each program's `start_at` and `end_at` as the clock passes them;
  read again when the list runs out, on the events that refresh on-now, and
  at most every few seconds. With ten-second clips five programs are under
  a minute: the list is something true to show between reads, not a
  schedule.
- A channel with nothing scheduled, or whose files are all missing, has an
  item with `reason: "no_program"` and no `next` or `upcoming`. While a
  program the profile may not play is on air, `now` is absent and
  `upcoming` still lists what the profile may play after it.
- `channel_id` with a filter, a search or a place in the list is
  `422 validation_failed` at `query.channel_id`; `upcoming` outside 0 to 5
  is `422` at `query.upcoming`.

It costs what a lineup page costs, whatever `upcoming` is: 9 to 14
statements, 8 with nothing scheduled.

**Cost.** A page runs at most 14 statements of its own (before any metadata
language lookups, as the table says), whatever the number
of channels and however short their programs are: the channel list's 6, one
read of slots, one file check, the profile's time zone setting, and 2 to 5
for the summaries. [Program summaries](#program-summaries) has the table
and says what the figures count. Of each channel the server reads the slot
that started last and the ten after it, never a stretch of time, so a
channel of one-minute clips costs what a channel of films does. All 500
channels are at least five pages at `limit=100`. A response holds at most
2 MiB, and a page ends before the channel that would pass it, so a page can
hold fewer channels than `limit`: follow `page.next_cursor` while
`page.has_more` is true and do not count pages. With typical data the size
limit is not reached: an item is about 2.8 KiB without `upcoming` and about
9 KiB with `upcoming=5`, so a hundred channels are about 0.9 MiB.

**When to read it again.** Read the first page again on `tv.guide_changed`,
on `tv.collections_changed` when the revision differs, on the subscribe
snapshot, and when the earliest `now.program.end_at` on screen passes. No
event of its own exists: the two TV events already cover every change that
moves what it answers.

## What a client draws from what

| On screen | From |
| --- | --- |
| **On Now card** | one `getTVOnNow` item |
| Channel badge: logo or colored monogram, number, name | `channel.logo_url`, `channel.color`, `channel.number`, `channel.name` |
| Favorite star | `channel.favorite`; write with the favorites routes |
| Card image and its placeholder | `now.summary.backdrop_url`, `backdrop_thumbhash` |
| Live pill, time range, time left, progress bar | `now.program.start_at`, `end_at`, the page's `server_time` |
| Heading | `now.summary.series_title` for an episode, else `now.summary.title`; `now.program.title` when there is no summary |
| Second line | episode: `season_number`, `episode_number`, `title`; movie: `genres`, `year` |
| Chips | `now.summary.content_rating` (else `now.program.rating`), `runtime`, `now.program.is_new` |
| Up Next | `next.program.start_at`, and `next.summary.series_title` or `title` |
| Watch page: banner, "Up next", the list of what follows | `getTVOnNow?channel_id=&upcoming=5`: `now`, `next`, `upcoming` |
| Nothing-on card | `now` absent; `reason`; `next` if present |
| Watch | `tuneTVChannel`, then playback start |
| Details | `now.summary.overview`, `poster_url`, `logo_url`; `getCatalogItem` with `media_item_id` for the rest |
| Last-tuned ribbon | the item whose `channel.id` is the `tv.last_channel` setting, or `getTVOnNow?channel_id=` when it is not on the page |
| **Full Guide cell** | one cell of `getTVGuide?include=summary` |
| Channel column | `channel` of the row, as above |
| Cell position and width | the cell's `start_at`, `end_at` |
| Cell picture | none, on any kind of channel; draw the program's artwork outside the grid |
| Cell title, episode line, time range | `program.title`, `subtitle`, `season_number`, `episode_number`, the program's own `start_at`, `end_at` |
| Rating badge, New | `program.rating`, `program.is_new` |
| Block cell | `status: "block"`: `block.program_count` and `block.start_at`, `block.end_at`, worded by the client; no title or image |
| Unavailable cell | `status: "unavailable"`; no title or image |
| Hero for the selected cell | the same summary: `logo_url` or title, `year`, `runtime`, `genres`, `overview`, `backdrop_url` |
| Now-line | the page's `server_time` |

Cast, full overviews, trailers and versions are not in a summary: read
`getCatalogItem` when a viewer opens the details.

## Programs

A program in the guide and in a tune is compact:
`{id, channel_id, start_at, end_at, title, subtitle, season_number,
episode_number, categories, rating, is_live, is_new}`, `kind` where it is
known, and for a live channel's program what its guide adds, each absent when the guide gives
none: `year`, `is_premiere` (a film's or a series' first showing),
`star_rating` ("7.5/10", or a bare number up to 10), and, in the guide, on-now and the program's own read but not in a tune,
`image_url` (see [Program images](#program-images)). An absent `is_premiere`
means false.

`kind` says what the program is, for coloring a guide by type and naming the
type in words: `movie`, `series`, `sports`, `news`, `kids`, `music`,
`documentary` or `shopping`. The guide, on-now, a tune and the program's own
read carry it. It is absent when the server cannot tell, and for time without
a listing; more values can be added, so treat one you do not know as absent. A
scheduled channel's program takes it from the library item, and a live
channel's from the guide's categories. Where those say nothing, the server works
it out from an episode number, the guide's texts and times or what the channel is, and `kind_inferred` is true (absent when not). `kids`
is never inferred: only a guide that says a program is for children gives it. It
is no parental control; ratings are. An administrator can set the kind of every
program on a channel, `kids` or none at all included, or have nothing inferred
for a source. Do not
work a kind out in the client: use this one, so that every client shows the
same. After an update the kinds inferred from texts and times appear with the
guide's next refresh.

A guide that writes a program's number at the start of its description ("S04
E06 ...") or the end of its title ("... - S01E11") instead of in a field of its
own is read the same: `season_number` and `episode_number` carry it, and the
text arrives without it. A guide title that ends in a raised "Live" or
"New" (`ᴸᶦᵛᵉ`, `ᴺᵉʷ`) arrives without it, with `is_live` or `is_new` true. `listing` is absent on a program and `none` for a
live channel's time that no guide listing covers: its `title` is the channel's
name, for a client that does not read `listing`, and it is one slot from the
end of the program before it to the start of the next, however long. The
guide, On Now's `now`, a tune and the program's own read carry one; On Now's
`next` and `upcoming` never do. `title` is the movie's
or the series' title and `subtitle` an episode's own; both are catalog data
in the catalog's stored language. Program ids are random and say nothing
about order.

`GET /api/v2/tv/programs/{program_id}` adds `media_item_id`: the catalog item
the slot plays, an episode or a movie. A [tune](#tune) answers the same value
for the slot on air, and so do on-now and a guide read with
`include=summary`. A scheduled slot stores no description
and no artwork, so `description` is absent: take a
[program summary](#program-summaries) from the guide or on-now, or read the
item from the [catalog](catalog-api.md) for everything the acting profile
gets. A program the profile may not play answers `404`.

For a live channel's program, `GET /api/v2/tv/programs/{program_id}` also
answers `description`, `credits` (at most ten `{role, name}`, `role` one of
director, actor, writer, adapter, producer, composer, editor, presenter,
commentator and guest, in the guide's order) and `language` as the guide
writes it (usually an ISO 639-1 code or a BCP 47 tag). All of it is the
guide's text, cleaned of characters that do not show and bounded in length;
none of it is translated.

### Program images

A guide can name an image for each program, a still or a poster. As with
[channel logos](#channel-logos), the server fetches it itself and serves it
from its own route, and a client never gets the guide's address:

```text
/api/v2/tv/program-images/{program_id}/{digest}?exp=…&sig=…
```

`image_url` is signed in each read that shows the program (the guide, on-now
and the program's own read); treat it as opaque and do not store it. Add `w`
with the width in device pixels the image is drawn at: the server answers the
smallest of 320, 640 and 1280 at least that wide, or 1280; without `w`, 640.
The web gives the browser all three in a `srcset` and the box's width in
`sizes`. The answer is WebP, fitted without distortion and never enlarged,
with the logo route's caching, `304`, `Range`, `503` with `Retry-After` while
the server fetches it, `404` for an image it could not get or a program no
longer shown, and `429` past the address's budget, which is its own, apart
from the logos'. Draw the program without the image while it answers `503`
or `404`; the catalog's artwork for the program, where it has any, comes
first. The server accepts images of up to 8 MiB and 16 million pixels, keeps
them in a cache of their own, and otherwise fetches them as it fetches logos.
On a server whose artwork is in object storage, a stored program image's
`image_url` is the address the storage gives, as for logos: draw it as it is,
with no `srcset` (it is the 1280 width).

## Tune

`POST /api/v2/tv/channels/{channel_id}/tune` asks what the acting profile
gets on a channel now. It takes no body, starts nothing and changes nothing;
asking twice is safe. A channel outside the projection answers `404`.

```json
{
  "status": "on_air",
  "mode": "scheduled",
  "server_time": "2026-01-02T18:04:05.000Z",
  "lineup_revision": "3f6c1d0a9b8e4c57a1d2e3f405162738",
  "file_id": "4217",
  "media_item_id": "episode:the-long-voyage-s02e05",
  "start_position_seconds": 2045,
  "slot_end_at": "2026-01-02T19:00:00.000Z",
  "program": {"id": "prog-1", "channel_id": "ch-000", "title": "The Long Voyage", "year": 1957}
}
```

`program.year` is the release year of the item on air (the movie's, or an
episode's series'), as the catalog shows it to the acting profile: the same
value a guide or On Now summary carries as `year`. It is absent when the
catalog has none. Only the tune answer puts it on `program`; the guide and
On Now carry it in `summary`.

`start_position_seconds` is how far into the file the channel is at
`server_time`. `slot_end_at` is when the slot ends and the next one starts.
`media_item_id` is the catalog item `file_id` is a file of: the value
`GET /api/v2/tv/programs/{program_id}` answers for `program`, so a client
that needs the item to start playback or to show its artwork reads no program
first. It is present with `file_id` and under the same rule. An `unavailable`
answer carries neither.

```json
{
  "status": "unavailable",
  "mode": "scheduled",
  "server_time": "2026-01-02T18:04:05.000Z",
  "lineup_revision": "3f6c1d0a9b8e4c57a1d2e3f405162738",
  "reason": "no_program",
  "retry_after_seconds": 300
}
```

`reason` is `no_program`: nothing is scheduled now, the scheduled file is
gone, or the profile may not play it; not told apart. A live channel answers
it to a profile whose rating limit allows nothing on the channel now. It is
also the answer from the end of a file that is now shorter than its slot
until the slot ends, where the guide still shows the program.

For a live channel (`channel.mode` is `live`) the profile may watch, tune
answers neither `on_air` nor `unavailable`:

```json
{
  "status": "session_required",
  "mode": "live",
  "server_time": "2026-01-02T18:04:05.000Z",
  "lineup_revision": "3f6c1d0a9b8e4c57a1d2e3f405162738",
  "program": {"id": "prog-7", "channel_id": "ch-104", "title": "Evening News"}
}
```

It is still a read and starts nothing. `program` is the program on air when
the guide has one the profile may see, and is absent otherwise; there is no
file, position, reason or retry time. The client calls
[`startTVLiveSession`](#live-channels). On Now shows the same program as a
live channel's `now`, with no `summary`: it plays no catalog item.

`retry_after_seconds` is 1 to 300: the time to the end of the unavailable
stretch, or 300 when that is further away, because a gap can be filled
sooner. Tune again after it.

## Live channels

A live channel is ingested from a source: a network tuner, or a playlist of
channel addresses, each a transport stream or an HLS playlist of transport
stream segments (clear, or AES-128 with the key itself). It is a channel like any other in the lists, the
collections, the guide and On Now, with `mode: "live"`. It differs in how it
plays: through a **live session**, not a library file.

Check [capabilities](#capability) before opening a session. An administrator
must turn on both TV and live sources in [settings](#administration). A
server without a live core answers `501 capability_unsupported`. An API
replica needs a reachable [live owner](architecture/tv-channels.md#live-ingest-across-replicas).
Each channel uses one upstream connection, whoever watches it and in which
form.
See [the live contract](architecture/tv-live-contract.md) for stream changes
and session lifetime.

### Start

`POST /api/v2/tv/channels/{channel_id}/session`:

```json
{
  "installation_id": "…",
  "player_instance_id": "c0ffee-player-1",
  "attempt_id": "c0ffee-attempt-41",
  "replace_session_id": "…",
  "max_timeshift_window_seconds": 300,
  "client_capabilities": {
    "video_codecs": ["hevc"],
    "dynamic_ranges": ["hdr10", "hlg"],
    "max_width": 3840,
    "max_height": 2160
  }
}
```

- `installation_id` is checked as playback checks it.
- `player_instance_id` is an id the client makes for one player on one
  device and keeps for the player's life. A player shows one picture, so it
  has one session: a new start ends its others, and never another player's.
  Two players that show a picture at once, such as two browser tabs, need an
  id each.
- `attempt_id` makes the request idempotent: a repeat answers the session
  the first one made and takes no second stream, whatever state that
  session is in by then; a repeat of an attempt that was refused answers the
  same refusal for 45 seconds, even if a stream has come free. Make a new
  one for each attempt the viewer makes, and after any refusal, and reuse
  one only to retry a lost response. One reused for another channel
  or another `replace_session_id` answers `409 idempotency_conflict`.
- `replace_session_id` switches channels. Name the session the player shows:
  this request ends it. The server also finds it when the request names
  another one or none, as the session of this player that was fetched from or
  sent a heartbeat.
- `max_timeshift_window_seconds` asks for a shorter window, which keeps the
  playlist small; a device with little memory asks for 300. `0` asks for the
  live edge only.
- `client_capabilities` says what the player takes beyond what every client
  plays (H.264 8-bit video, AAC-LC stereo, HLS with transport stream
  segments). It may be empty. It decides two things: whether a channel whose
  source sends HEVC is given to this player as it came
  ([HEVC channels](#hevc-channels)), and whether the player starts on parts of a
  segment ([Starting on parts](#starting-on-parts)). Audio is always AAC-LC
  stereo.

It answers `201` with the session and a `Location`:

```json
{
  "id": "…",
  "channel_id": "ch-104",
  "mode": "live",
  "state": "starting",
  "expires_at": "2026-01-02T18:04:50.000Z",
  "heartbeat_interval_seconds": 15,
  "master_url": "/api/v2/tv/live/s/…/master.m3u8",
  "timeshift_window_seconds": 300,
  "inventory": {"captions": ["CC1"]}
}
```

The answer comes within about 3 seconds, whatever the source does: a session
that is `ready`, one that is `starting`, or a refusal. A channel nobody is
watching usually takes four to seven seconds to become `ready` when its source
streams at playback speed, or one to two seconds when the source sends a burst
of recent media at once; a channel already running is ready at once. A player
that [starts on parts](#starting-on-parts) waits half a second after the
source's first keyframe instead. While `state` is `starting`, read the session
every second or so until it is `ready` or `ended`. When the server reports
`live_quick_start`, pass `wait_seconds` (10 at most) instead: the server holds
the response until the session is no longer `starting` or the wait expires. The
master playlist answers `503` with `Retry-After` until then. A source that
refuses the channel outright ends the start after one quick retry; one that is
only slow may take up to 30 seconds.
A new start from the same `player_instance_id` ends that player's unfinished
start, and any other session the player left behind, and frees their streams at
once. Only the session the player shows goes on until it has the new one.

A start refused after it was answered `starting` reads `state: "ended"` with an
`end_reason` and `refusal`: the problem the start would have answered, as
`{type, code, retry_after_seconds}`. `type` is the slug that ends the problem's
type, `code` its `errors[0].code` when it has one, and `retry_after_seconds`
what is left of its `Retry-After`, absent when the refusal is final. Handle it
with the code that handles a refused start. Without `refusal` the session ended
in the ordinary way.

`state` is `starting` (the channel is being opened), `ready`,
`reconnecting` (the source dropped and is being redialed) or `ended`.
`window_start` is present once the first segment exists.
Start where the playlist says. `live_offset_seconds` is the same distance from
live rounded up to whole seconds (a `quick_start` playlist can name thousandths,
such as `7.007` where the field says `8`), for a player that sets its own start
position: read it once `state` is `ready`, before loading the playlist. It is
absent when the source sends evenly and nothing else was asked for, except for a
`quick_start` session joining in a channel's first seconds: only the first piece
of the first segment begins with a keyframe, so a start that would fall later in
that segment is moved back to its beginning. An administrator can fix a
channel's distance from live, and a viewer can add 5 or 10 seconds with the
`tv.live_buffer_seconds` setting (0 is Automatic). The server applies both when
a session starts, which may then stay `starting` up to five seconds longer. A
client sends neither and computes nothing from them. Load the media playlist at
the address the master gives, its query included: `behind` keeps the hold-back
there from changing, which would end playback in AVPlayer.
`timeshift_window_seconds` is the smallest of the server's window, the
profile's (0 for a child profile and one with a maturity limit) and what was
asked for.

#### Starting on parts

When the [capability](#capability) reports `live_quick_start`, a player that
supports low-latency HLS can declare `quick_start: true` in
`client_capabilities`. Its session becomes `ready` on the first part of the
first segment, and its media playlist lists new media in parts as it is written:
`EXT-X-PART`, `EXT-X-PRELOAD-HINT`, and `CAN-BLOCK-RELOAD=YES`, as defined in
RFC 8216bis. The session's `quick_start` field reports whether the session uses
parts. It is `false` when the viewer or administrator has set a distance from
live, and for a session with `delivery: "direct"`, which comes first when a
player declares both.

Declare `quick_start: true` only for a player that:

- Loads parts and requests media playlists with `_HLS_msn` and `_HLS_part`. The
  server holds those playlist requests for up to three fifths of the target
  duration (up to six seconds for passed-on HEVC, which uses whole segments). It
  also holds requests for the hinted part, and for the master playlist once a
  `quick_start` session has been `ready` and the channel is being set up anew,
  for up to six seconds.
- Accepts non-final parts shorter than 85% of `PART-TARGET` (typically 0.25 to
  0.35 seconds against a 0.5-second `PART-TARGET`, departing from RFC 8216bis
  section 4.4.4.9).
- Copes with a fraction of a second buffered at start: it holds the first
  picture briefly or plays slightly slower until it reaches the playlist's
  target distance behind live.

A channel can start as a copy and be converted within about eight seconds, when
its keyframes turn out to be too far apart or its pictures cannot be copied
safely. The media playlist then answers `410 tv_epoch_retired`, and the player
reloads the master playlist as after any other epoch change.

HEVC that is passed on as it came has whole segments only. A player that
declared `quick_start` starts on the first whole segment (waiting until the
channel's bitrate is known if it set `max_bitrate`) and still has its playlist
requests held; other players wait for about four seconds of media, two to four
segments. A channel packaged on another node also has whole segments only and
starts the same as for any other player. The session reports
`quick_start: false` in both cases. A stream change can move a session between
parts and whole segments: follow what the current playlist serves rather than
assuming parts will always be present.

#### HEVC channels

Some channels send HEVC, UHD channels nearly always. A player that declares it
gets that video untouched, in full size and quality, and costs the server next
to nothing. Every other player gets the channel converted to H.264, at most
1080p and in SDR, where the server and the account may convert. Where they may
not, its start is refused with `conversion_off` or `conversion_limit`. An
administrator can turn off converting 4K, or HDR, and leave the rest on.

A 4K channel in HEVC is converted to 720p with at most 30 pictures a second. From
more than 30 every second picture is dropped, and the captions with it: only the
players that get the HEVC have them then. A server with fewer than four processors and no hardware encoder
cannot do that. It answers `422 tv_unsupported_source` to the players that need
it, and the others go on watching.

Read `live_hevc` in the [capability](#capability) first. When it is false or
absent, leave `video_codecs` and `dynamic_ranges` out: an older server refuses
`dynamic_ranges` with `422 validation_failed`.

| Member | Send it when |
| --- | --- |
| `video_codecs: ["hevc"]` | This player on this device decodes HEVC Main and Main 10, plays HLS with fragmented MP4 segments (`hvc1`, `#EXT-X-MAP`), and starts at any random access picture. |
| `dynamic_ranges` | The player shows `hdr10` or `hlg` on the output it plays to now, or brings it down to SDR itself. Name each it can. Absent or empty means SDR only, and an HDR channel is then converted for it. A value the server does not know is ignored. |
| `max_width`, `max_height` | Always with `hevc`: the largest picture the player decodes in real time. |
| `max_bitrate` | The viewer or the connection sets a limit, in bits a second. |

Decide this at each start. The server changes nothing by itself when the
output changes: when a player moves to a screen that shows more or less, start
the channel again with what is true then, naming the old session in
`replace_session_id`.

For the player, only the playlists differ. The master names `hvc1` in `CODECS`,
the real size and frame rate, and `VIDEO-RANGE`. The media playlist is version
7 with `#EXT-X-MAP`, again after each `#EXT-X-DISCONTINUITY`. Its segments end
in `.m4s` and hold only the picture. The master names the sound's playlist in
`#EXT-X-MEDIA`; it is the channel's one audio track, not a choice to offer. After `410 tv_epoch_retired` the master can name H.264 in transport
stream segments, or the reverse, on the same session. If a player fails on
the HEVC of a channel, start the channel once more without `hevc`.

A channel's HEVC and its H.264 rest apart from each other after a failure. The start
that meets the failure is answered `503`. Try it again as after any `503`: while the HEVC
rests, a start with `hevc` is given the H.264, so a client never leaves `hevc` out for a
refusal. Where neither can be had, because the server or the account does not convert or
the H.264 rests as well, the answer is `503` `dependency_unavailable`, and its
`Retry-After` is that of the form that comes back first.

A session carries one rendition and the primary audio stream.
`inventory.captions` lists the captions carried in the video (CEA-608 and
CEA-708). DVB subtitles and teletext are not passed on, so a channel that has
only those lists none. It can grow as the server observes additional services
during playback. Check the inventory on heartbeats. Web offers captions
when both the inventory and the browser have a track. A single track has
an on/off button. With several tracks, the viewer can choose a track or
turn captions off. A numbered track does not imply a language. The live
player has no speed or download controls.

| Status | Type | Meaning |
| --- | --- | --- |
| 404 | `not_found` | Not a live channel, not a channel, or not one the profile may watch now. Not told apart. |
| 409 | `tv_stream_limit_reached` | `errors[0].code` identifies a source at capacity (`source`), a server restriction (`server`), an account limit on live streams or total streams (`account`), video that has to be converted where this account or server may not convert it (`conversion_off`; for an HEVC or HDR channel, a player that declares it is not refused so), as many conversions running as allowed (`conversion_limit`), or a server too busy to convert the channel as fast as it comes (`conversion_too_slow`, with `Retry-After`; do not start again by yourself, the viewer may). Treat a code the client does not know as no stream being free. `detail` is for logs: never show it. |
| 403 | `permission_denied` | The server's playback policy denies this start, as it would a library title's, or fails to decide. Say so, and do not retry by itself. |
| 409 | `installation_changed` | As playback. |
| 409 | `idempotency_conflict` | The `attempt_id` was used before for another channel or another `replace_session_id`. A client bug: make a new id for each attempt. |
| 409 | `capability_disabled` | TV channels are turned off. |
| 422 | `tv_unsupported_source` | The channel's stream is of a kind the server cannot play. The server remembers this for a day, or until the source lists the channel differently or an administrator refreshes it, and answers at once without trying the stream again; the channel stays in the lineup. Say so, and do not retry. A channel this server is too small to convert is refused so too, but only to players that need it converted: the channel is not `unplayable`, and the viewer may try it again later. |
| 409 | `tv_stream_stopped` | An administrator stopped the channel's stream while this start waited on it. Final for this start: say so, and do not retry by itself; the viewer may start the channel again. |
| 422 | `tv_source_refused` | The server may not connect to the channel's source: its address is on a network the server is not allowed to reach. Nothing the viewer or the player can do changes that, so **do not retry**; there is no `Retry-After`. Say that the channel cannot play until an administrator changes its source. The channel stays in the lineup. |
| 501 | `capability_unsupported` | This server has no live channels. |
| 503 | `dependency_unavailable` | The source could not be reached, or sent something that cannot be played in the channel's place (a finished clip, a broken stream), or the server has not read the channel's address yet (after a restore, until the source's next refresh); `Retry-After` says when to try again. |
| 503 | `dependency_unavailable`, `errors[0].code` `repeating_clip` | The channel failed to start, and its source looked to be sending a short clip in a loop instead of the channel, as a provider does for an account that has expired or is at its connection limit. Say so in those words, with "usually"; the server rests the channel, and `Retry-After` says until when. A viewer, not the player, tries again. The server never refuses or ends a channel only for looking like a loop: a stream that plays goes on playing, whatever it shows. |

A translated interface shows `error.tv_stream_limit_reached`,
`error.tv_session_ended`, `error.tv_unsupported_source`,
`error.tv_source_refused` and `error.tv_stream_stopped` for the five problem
types of their own.

#### The stream as it came

A player that decodes a transport stream itself need not wait for a playlist. It
sends `client_capabilities.direct` and is given the source's own stream when the
channel fits: no conversion, no packaging, and the first picture as soon as one
arrives. MPEG-2, interlaced H.264 and AC-3 channels play this way without costing
the server a conversion.

| Member of `direct` | What it says |
| --- | --- |
| `video_codecs` | `h264` (8-bit 4:2:0), `hevc` (Main and Main 10), `mpeg2video`. |
| `audio_codecs` | `aac` (ADTS), `aac_latm`, `ac3`, `eac3`, `mp2`. |
| `dynamic_ranges` | The HDR it shows in this form: `hdr10`, `hlg`. Left out, only SDR is given, whatever the player shows in playlists. An HDR channel is given this way only with 10-bit video. |
| `interlaced` | The player deinterlaces H.264 and MPEG-2. |

A list that is left out is empty: without `audio_codecs` only a channel without sound
fits. A codec the server does not know is ignored.

`max_width` and `max_height` apply as for HEVC. A start with
`max_bitrate` is never given the stream as it came. Neither is a channel whose
format the server does not know yet, or whose stream carries several programs. Send
`direct` only to a server with `live_direct`. An older one answers `422`
`validation_failed`, which can happen while a cluster is updated: start once more
without `direct`, and read the capability again before the next channel. A server of the
cluster that is still older answers `404` for `stream_url`: do the same then. Leave `direct` out while the player needs what
only HLS gives it, such as video over AirPlay.

Once the session is `ready`, `delivery` says what it was given, and that never
changes. With `direct`, play `stream_url`, and `master_url` is empty:

- Play the first video and the first audio of the program map.
- The stream begins at a picture. The server chooses how far back, by what the source
  has sent, how evenly it sends and the viewer's extra buffer: usually about eight
  seconds, and nothing for the first viewer of a source that sends no more than live.
  What comes at once is the player's buffer. Show the first picture and let the rest
  load. Do not skip ahead.
- The answer has no length, and `Range` is ignored. A second request ends the first.
- When the body ends, ask for `stream_url` again and begin anew with what comes: its
  clock and its tables need not go on from before. It ends where the source breaks off
  and when the player reads too slowly. `503` means that there is no picture yet, or that
  the session could not be checked; `410` that the session is over. When it ends three
  times within a minute, treat the channel as one that shows no picture.
- Send heartbeats. A request extends the session, but reading on does not.
- Rewind and pause are the player's own. Keep what came, at most
  `timeshift_window_seconds` of it, and nothing when that is 0. Keep reading while
  paused, to play on from there. The server ends the answer of a player that has read
  nothing for 15 seconds, and it then plays on at live. To go to live, ask for the
  stream again.
- `inventory.captions` is empty: look for captions in the video. `window_start` and
  `live_offset_seconds` are absent.
- A channel that becomes one the player does not take ends the session as
  `source_changed`. Start it again.
- If the player shows no picture, start the channel again without `direct`, naming the
  session in `replace_session_id`, until the viewer picks the channel again.

### Switching channels

Send the new channel's start with `replace_session_id`. When someone is
already watching the new channel, the server joins it and then ends the old
session. When the new channel is of the same playlist source and the old
session was its channel's last viewer, the server gives the old channel up
first, waits for its connection to close, then opens the new one: the
account behind a playlist source may allow fewer streams than the source's limit says, and would see the two at
once. It does the same, whatever the source, when the source has no stream
to spare and the old session is its channel's only viewer; when someone else
still watches the old channel, a full source ends a channel that ranks below
the new stream, which can be the old one, or refuses the switch and the old
session goes on. Otherwise (a tuner with a tuner free, or another source with a
stream free) it opens the new one first and then ends the old session; a
tuner keeps the old channel ready for its grace period, so switching back
to it is quick. If a switch that released first then fails, the viewer has
neither: the old session has ended with `replaced`. Start the old channel
again and say why the new one did not open. The server refuses what it can
before it gives the old channel up, a channel known to need converting that
the account may not convert among it, so an old session that has not ended
simply goes on.

Keep the old session alive while the new one is `starting`. It is ended with
`replaced` when the start is answered `ready`. After an answer of `starting`,
or one that never arrived, it is ended when the player comes for the new one:
the first playlist fetch, a heartbeat, or a repeat of the attempt. So a viewer
who goes back to the old channel meanwhile keeps it, if it did not have to be
released first, and the new session ends by itself ten seconds after it got
ready. `DELETE` it when its id is known, which frees its stream sooner. Do not
wait for an unfinished start, or stop it first, to pick another channel.

### Playing

The three delivery paths are in the OpenAPI document
(`getTVLiveMasterPlaylist`, `getTVLiveMediaPlaylist`, `getTVLiveSegment`)
and take no account credential: the grant in the path is the authorization.

Hand `master_url` to the player. It is relative to the server's origin and
carries the session's grant in its path, so the player needs no header and
every address in the playlists is relative. **It is a bearer address: never
log it.**

```text
GET /api/v2/tv/live/s/{token}/master.m3u8
GET /api/v2/tv/live/s/{token}/e/{epoch}/index.m3u8
GET /api/v2/tv/live/s/{token}/e/{epoch}/seg_000001.ts
GET /api/v2/tv/live/s/{token}/e/{epoch}/part_000002_01.ts
```

| Answer | Meaning | What the player does |
| --- | --- | --- |
| 503 with `Retry-After: 1` on the master playlist | The channel is still starting (answered at once before the session is `ready`; once a `quick_start` session has been ready and the channel is set up anew, held for up to six seconds first) | Ask again |
| 410 `tv_epoch_retired` on a media playlist or a segment | The epoch was retired: the channel's stream changed its shape. The session is fine | Load the master playlist again and go on from the live point |
| 410 on the master playlist | The session ended | Read `getTVLiveSession` for `end_reason` |
| 404 | The grant or the segment name is unknown, or a hinted part (`EXT-X-PRELOAD-HINT`) was withdrawn (for example, the segment ended first) | Stop; for a withdrawn hint, reload the media playlist and go on |

When the source drops and comes back as it was, the same media playlist goes
on after `#EXT-X-DISCONTINUITY`, and what the viewer could rewind to is still
there. `#EXT-X-DISCONTINUITY-SEQUENCE` counts the discontinuities that have
left the playlist. The playlist carries no dates: the session's
`window_start` is the earliest time the viewer can rewind to.

Every fetch is checked: the session must be live, the login session valid,
and the profile still allowed the channel and the program on air. A fetch
also keeps the session alive, as a heartbeat does. A `503` with
`Retry-After` on a playlist or a segment of a running session means the
server could not make that check just now, not that the session ended: ask
again. Only `410` on the master playlist means the session is over. Responses are
`Cache-Control: private, no-store, no-transform`. Each path also answers
`HEAD`. A refusal is a problem document like any other answer of the API:
`tv_epoch_retired` and `tv_session_ended` tell the two `410`s apart, and a
translated interface shows `error.tv_epoch_retired` for the first.

### Heartbeat, state and the end

`POST /api/v2/tv/sessions/{session_id}/heartbeat` with `{"is_paused": false}`
every `heartbeat_interval_seconds` answers the session as it is now: its
state, window and program. A session with no heartbeat and no fetch for 45
seconds expires. So does one that stays paused for longer than its
`timeshift_window_seconds`, or for 30 minutes when that is 0. Only a heartbeat
with `is_paused: false` ends the pause; loading playlists does not. While
`live_stall_reports` is true, a player also says how often its picture stopped to
wait for more video and for how long, as `stall_count` and `stalled_ms`. Both are
totals since the session began, so a repeated heartbeat changes nothing. The
start of a channel, a pause and the viewer's own seeks are no stalls. A heartbeat
for an ended session answers `410 tv_session_ended`;
`GET /api/v2/tv/sessions/{session_id}` then answers the session with
`state: "ended"`, no `master_url`, and `end_reason`:

| `end_reason` | What to do |
| --- | --- |
| `stopped`, `replaced` | Nothing: the client asked for it. |
| `expired` | Start again if the viewer is still watching. |
| `ingest_ended`, `upstream_lost`, `server_stopping` | Start a new session; say the channel was interrupted if it fails. |
| `access_changed`, `profile_changed`, `signed_out` | Leave the player. The profile may no longer watch this. |
| `source_changed` | An administrator changed or removed the channel's source. Reload the lineup. |
| `unsupported_source` | The stream turned out to be of a kind the server cannot play. |
| `stopped_by_admin` | An administrator stopped the channel's stream. Say so, and do not start it again by itself; the viewer may tune in again. |
| `outranked` | The channel's source was full, and its connection went to a stream that ranks above every viewer of this one. Say that the live stream limit was reached, not that another viewer took the connection. Do not start it again by itself; the viewer may tune in again. The web app goes back to the guide and says it there. |
| `repeating_clip` | The channel's stream failed, and its source looked to be sending a short clip in a loop instead of the channel, which usually means the account behind the source has expired or is at its connection limit. Say so, and do not start it again by itself; the channel rests a while. A stream that keeps playing is never ended for this. |

A channel the server was passing through as it comes can need transcoding
while it plays: its stream changed to something players cannot take as it
is (keyframes too far apart, for example). The server then admits the
transcode under the current playback settings and a viewer's account
policy. When the server disables transcoding, or no
viewer's account may transcode (transcoding turned off, or at its limit),
the session ends with `ingest_ended`. The new session the table says to
start then plans the transcode and is refused with
`409 tv_stream_limit_reached`, `errors[0].code` `conversion_off` or
`conversion_limit`: show that refusal, and do not start again in a loop.
A conversion the server cannot do as fast as the channel comes, mostly judged
about 30 seconds after it began, goes on in 720p on the same session, and the
channel is converted to 720p for the next ten minutes. If that is too slow as
well, or the picture was no larger, the session ends the same way. The new
session is refused with `409 tv_stream_limit_reached`, `errors[0].code`
`conversion_too_slow`, while the conversion rests. `Retry-After` says for how
long.

When the server ends a session for a reason that is not the player's own
stop, the profile's connections on the events socket are sent
`tv.session_ended` with `{"session_id", "reason"}` (the `tv` channel; see
[Events](#events)). It is a hint to stop at once; a player that misses it
learns the same from its next fetch or heartbeat.

`DELETE /api/v2/tv/sessions/{session_id}` stops a session and answers `204`,
also for one already gone. Call it when the player closes, and **before a
profile switch**: the web app switches profile without ending the login
session, and a session belongs to the profile that started it. Signing out
ends the login session's live sessions on the server (`signed_out`).

With `?release=true` the channel's connection to its source is closed at once when
nobody else watches, instead of being kept a few seconds for a viewer who comes back.
A player whose picture is gone anyway, as with `direct`, sends it the moment the viewer
changes channel. The provider then has the time it needs to notice while the player
still waits for the next press. Send it for a session whose `delivery` is `direct`. For any
other, send it only to a server with `live_direct`: an older one answers `422`
`validation_failed` and the session goes on, so stop it again without `release`.

A live session writes no watch progress, history or Continue Watching entry.

### Playback information

Once the channel has a rendition, the session (start, read and heartbeat)
carries `playback`: what the server does with the channel's stream and why,
for a player's playback information. It is for display; a client decides
nothing from it.

- `method`: `copy` (the stream as it came), `direct_stream` (video as it
  came, audio converted) or `transcode` (video made anew).
- `source`: the stream as the source sends it (`input` `ts` or `hls`, codecs,
  profile, level, size, frame rate, `interlaced`, bit depth, chroma, audio
  channels and sample rate, measured bitrate). Never where it came from.
- `video`, `audio`: what the player receives.
- `reasons`: why the stream is changed, video first, each a stable `code` and
  the fact behind it in `value`: `hevc_not_given` (this player was not given the
  channel's HEVC as it came: `not_declared`, `not_hdr`, `too_large` or
  `too_fast`), `video_codec_not_h264`, `interlaced`,
  `bit_depth`, `chroma`, `too_large`, `reduced` (4K HEVC, made 720p with at most 30
  pictures a second), `too_slow` (the server could not convert the full picture
  as fast as it came, and makes it 720p for a while), `hdr` (`hdr10` or `hlg`, converted to
  SDR), `copy_unsafe` (with what the copy found:
  `open_gop`, `field_coding`, `not_8bit_420`, `keyframes_too_far`,
  `parameter_sets`), `audio_codec`, `audio_profile`
  (`may_be_he` for AAC whose LC core runs at a rate HE-AAC uses),
  `audio_channels`, `audio_gaps` (AAC that every player takes, made anew so that
  a hole the source leaves in it stops no player; it has no value). A value of
  `unknown` means the stream did not say. Show a
  code you do not know as itself. A viewer's playback says what is about their
  own session: restarts and reconnects count from when it joined, and a
  replan is listed when it came during the session; the administrator's stream
  list carries the channel's whole record.
- `replanned`: present when the server changed the plan while this session watched,
  with the earlier method and why (`copy_unsafe`, `too_slow` or `stream_changed`).
- `health`: restarts and reconnects since the session joined, speed against
  real time, a transcode's frames a second, the output bitrate.

When a live session ends, refused starts included, the server keeps a row of
it for the admin insights (`getAdminTVLiveInsights`,
`listAdminTVLiveHistory`): who watched which channel and programs for how
long, the method and reasons, and why it failed when it did. A start that was
refused because the server may not convert keeps `hevc_not_given` too, so a
player refused for a channel's HDR is told from one that has no HEVC. A row keeps the
channel's name and number and the programs' titles as they were, so it
outlives the channel and the guide. It holds no source address and no client
address, and goes with its profile and account.

## Playing a tuned channel

After `on_air`, call `POST /api/v2/playback/start`
([playback API](playback-api.md)) for `file_id` with:

- `start_position`: `start_position_seconds` plus the time that passed since
  `server_time`;
- `progress_persistence: "client"`;
- `origin: "tv"`.

Choose the version as for a library play. `file_id` is the file the schedule was
built from. It fixes how long the slot is, not what every viewer has to play.
The catalog item `media_item_id` lists the title's versions. Apply the viewer's
saved quality to the single-file ones of the same edition whose length is within
5 seconds of `file_id`'s, and start that one, or `file_id` when none fits. Leave
`allow_alternate_versions` out, so the server can play another version when the
device can't play the one asked for. With `origin: "tv"` it tries versions
within 5 seconds of the requested file's length first, then the others. As for a
library play, a version that keeps the viewer's subtitle comes before one that
drops it, whatever their lengths. A client that sends `allow_alternate_versions:
false` stays on the file it names.

Every version ends with the slot, so a longer one joins further in and skips
some of its beginning. When you start another version than `file_id`, add its
length minus `file_id`'s to `start_position`, and use 0 if that is negative.
When the server plays another version than the one you asked for, or a replan
changes it, the server moves the position the same way:
`timeline.source_start_seconds` in the plan is where it starts. Move your own
channel position with it, for "go to live" and the seek limit. `slot_end_at` and
the next tune don't change. A shorter version joined before its beginning is due
starts at 0 and ends early. Keep your channel position that far ahead while it
plays, and wait for `slot_end_at` when it ends.

When the start is refused, show the reason in `terminal` as for a library play.
`no_alternate_version` means 4K transcoding is off and no version plays without it.
The channel goes on with the next program.

Playback start checks the profile's access to the file again, and every
playback rule (stream limits, quality, transcoding) applies as for a library
play.

A start with `origin: "tv"` can answer `503` with `Retry-After` when the server
cannot find the file and its storage may be offline: a library folder that is
unreachable or empty, or a link to nothing. The file stays in the guide and the
start is worth trying again. (A library play answers `404` there; see [missing
files](architecture/missing-files.md).) A start that answers `404` for the file
means the server found the storage and not the file, which is then marked
missing. If that was another version, start `file_id`. If it was `file_id`, the
slot reads as unavailable for every profile, and the next tune answers
`no_program`.

`origin` is a label the client declares; the server does not verify it. It shows
in the admin session rows and playback history. Beyond that it orders versions,
moves the position when their lengths differ, and allows the `503`, as described
above. Omitted, it is `library`. `origin: "tv"` without `progress_persistence:
"client"` answers `422 validation_failed`, and so does a value other than
`library` or `tv`. With client-owned progress the play writes no resume point
and no profile history, so a channel never moves where a title resumes.

Tune again at `slot_end_at`, after the device slept, and after the events
socket reconnected. While the answer is `unavailable`, wait
`retry_after_seconds` and tune again.

## Favorites and hidden collections

The four writes answer `204` with no body and are idempotent.

- `PUT /api/v2/tv/favorites/{channel_id}` marks a channel the profile sees.
  The channel then reads `favorite: true` and stays listed even when every
  collection that shows it is hidden. A channel outside the projection
  answers `404`. A favorite grants nothing. Hiding a server channel individually
  or turning off all server channels takes precedence over the favorite mark and
  removes the channel from regular lists while keeping its favorite mark stored.
- `PUT /api/v2/tv/hidden-collections/{collection_id}` hides a collection
  from the profile's own lists. It leaves the collection list; its channels
  leave the channel list and guide unless another shown collection holds
  them or they are favorites (`listed: false`), and they still open and tune
  by id. Only a collection the profile is shown, or has hidden itself, can be
  hidden; any other answers `404`.
- Both `DELETE`s answer `204` whatever the id names, so the answer says
  nothing about the id and a mark can be removed after the profile lost the
  channel or collection. They answer `404` only for a profile that may not
  use TV channels at all (`allowed: false`).

A write that changes something moves the writer's `lineup_revision` and no
other profile's, and ends that profile's guide cursors. After a `204`, reload
the channel list or the collections. A child profile may favorite and hide
within what it was granted.

A hidden mark counts only while the collection is offered to the profile.
When an administrator stops showing the collection, its channels are listed
again and `include_hidden` no longer returns it; the mark applies again if
the collection is offered again.

## On Now rows on Home

A Home row of what live TV has on now. On Now rows are not sections: the
section routes (`getHomeLayout`, `/profile/sections`, …) never answer one,
so a client that does not draw them needs to do nothing. A client that does
reads them here and lays them among the Home sections itself.

`GET /api/v2/tv/home-rows` answers `{items}` in display order. Each item is
`{id, title, source, collection_id, group, item_limit, after, own, hidden,
available}`:

- `source` is `favorites`, `collection` (with `collection_id`) or `group`
  (with `group`, as `listTVGroups` names it). Read the row's cards with
  getTVOnNow and that filter (`favorites_only`, `collection_id` or
  `group`), at most `item_limit`, and link "See all" to Live on it.
- `after` is the Home section the row stands right after, or `null` for the
  top. It is always a section the profile is shown: a row after a section
  the profile hid stands after the nearest shown section before it, and a
  row after a section that is gone stands at the top. Rows after the same
  section come in the list's order. A section a client does not draw takes
  its rows with its place: lay a row after the section it names, or, when
  that section is not on your page, at the top.
- A row whose channels the profile is not shown (live TV off, live TV not
  allowed it, a collection or group it is not shown) is not in the list.
- `own` says the profile added the row; otherwise it is the
  administrator's.

With `editing=true` the list is the profile's editor's: it adds the
administrator's rows the profile hid and its own rows it hid (`hidden: true`), and its own rows whose
channels it is not shown now (`available: false`), and `after` is the
section the row was put after, hidden or not, while it is still on the page.

The list answers an `ETag`: the validator of everything it holds, the
profile's own rows, its choices and the administrator's rows it is shown. An
administrator moving, editing, adding or taking away one of those changes it.

`PUT /api/v2/tv/home-rows` with `{items}` replaces the profile's rows, in
display order, over the rows it read: send the list's `ETag` in `If-Match`
(`428` without it; `412`, with the rows' `ETag` now, when they changed since).
It holds its own rows (`own: true`, with `title`, `source`, `collection_id`
or `group`, `item_limit` 1 to 50, `after`, and `hidden` to keep a row it does
not want on Home now; an `id` it read keeps the row's id), and for each of
the administrator's rows (`id`, `own: false`) whether it is `hidden` and
where it stands (`after`).
- A row of its own names channels the profile is shown: a collection or a
  group it is shown, or its favorites. Any other is `422` at
  `items[i].source`, whether it exists or not. A row it read and sends back
  with the same source stays, even if it is no longer shown it.
- A row of the administrator's the profile is not shown, or that is gone, is
  passed over: nothing about it is stored.
- An `id` listed twice is `422`. A title is at most 200 characters, a group
  200, a collection id 64 bytes; none holds a NUL character.
- It answers `204` with the rows' new `ETag`.

`DELETE /api/v2/tv/home-rows` deletes the profile's own rows and its choices
(`204`). A profile that may not watch live TV writes nothing: `PUT` and
`DELETE` answer `403`. The three routes answer `409` while TV is off.

`getTVCapabilities` says `home_rows: false` when the profile's Home has no
On Now row: none of the administrator's it is shown, and none of its own it
is shown and has not hidden. A client then need not read the list. A row it
is not shown counts for nothing.

An administrator reads the rows every profile is shown with
`GET /api/v2/admin/tv/home-rows` (`{items}` of `{id, title, source,
collection_id, group, item_limit, after, enabled}`, with an `ETag`) and
replaces them whole with `PUT` (with `If-Match`; a row without an `id` is
new, a row left out is deleted with every profile's choice about it; an `id`
listed twice is `422`). A write that loses to another administrator's
answers `412` with the `ETag` the rows have now; under `If-Match: *` it is
tried again. `after` names one of the administrator's Home sections.

## Profile settings

Four keys of the [settings contract](settings-api.md), manifest revision 39:

- `tv.timezone` (scope `profile`, default `UTC`): the IANA time zone the
  guide returns as `timezone`. The server accepts exactly the Zone and Link
  names of the time zone database it was built with and refuses anything
  else, with a message that says to enter a zone name such as
  `Europe/Berlin`. The default is `UTC`, so a client that prefers the device's zone
  until the viewer chooses one tells an unset value by the value's source.
- `tv.last_channel` (scope `profile_device`, default null): a channel id the
  client writes when it tunes and reads to restore the channel, for the
  device it declares as for any device-scoped setting. The server stores it
  unchecked. Reading and tuning the channel decide access each
  time, so on `404` fall back to the first listed channel.
- `tv.live_buffer_seconds` (scopes `profile_device` and `profile`): the extra
  buffer for a live channel. The server applies it when a session starts.
- `tv.on_screen_logos` (scopes `profile_device` and `profile`, default true):
  whether the player draws the [on-screen logo](#on-screen-logo). The client
  applies it. An administrator cannot override it.

## Events

The `tv` channel of the events socket
([realtime API, "TV channel changes"](realtime-api.md#tv-channel-changes))
carries `tv.guide_changed` and `tv.collections_changed`. Both have the body
`{"lineup_revision": "…"}`, the receiving profile's, or `null`. Neither
names a channel, a collection or a program. The connection must be bound to
a profile. A third event, `tv.session_ended`, tells a profile that one of
its own [live sessions](#heartbeat-state-and-the-end) ended.

| Frame | What the client does |
| --- | --- |
| Subscribe snapshot, a reconnect included | Compare the revision (reload on `null`). Drop cached guide pages and re-tune whatever the revision: it does not say whether a schedule changed while the client was away. |
| `tv.guide_changed` | Read the [capability](#capability) again: the profile may have gained its first channel or lost its last. If the revision differs or is `null`, reload channels and collections and drop guide cursors. Drop cached guide pages, read on-now again and re-tune even when it is the same. |
| `tv.collections_changed` | If the revision differs, reload channels and collections, read on-now again and drop guide pages and cursors. |
| `tv.session_ended` | If `session_id` is the session this player holds, stop it and act on `reason` as on `end_reason`. Otherwise ignore it. |

A read that answers `409 capability_disabled` after an event means TV
channels were turned off; turning them on or off sends `tv.guide_changed` to
every subscribed profile.

Events are per profile: a change to a channel or collection a profile does
not see sends that profile no frame, and a profile's own favorite or
hidden-collection write reaches that profile's other connections only. An
event arrives 0.5 to 1.5 seconds after the change, and changes made close
together arrive as one event (`tv.guide_changed` when they were of both
kinds). Delivery is at most once;
["Delivery"](realtime-api.md#delivery) says what the server recovers by
itself and what only a reconnect covers.

## Administration

All of these need an acting administrator, work while TV channels are turned
off, and are not behind the capability gate. Mutations are refused on a demo
server, except the preview.

| Operation | Method and path |
| --- | --- |
| `getAdminTVSettings`, `updateAdminTVSettings` | GET, PATCH `/api/v2/admin/tv/settings` |
| `listAdminTVChannels`, `createAdminTVChannel` | GET, POST `/api/v2/admin/tv/channels` |
| `getAdminTVChannel`, `updateAdminTVChannel`, `deleteAdminTVChannel` | GET, PATCH, DELETE `/api/v2/admin/tv/channels/{channel_id}` |
| `bulkUpdateAdminTVChannels` | PATCH `/api/v2/admin/tv/channels/bulk` |
| `listAdminTVChannelIDs` | GET `/api/v2/admin/tv/channel-ids` |
| `switchAdminTVChannels` | POST `/api/v2/admin/tv/channels/switch` |
| `numberAdminTVChannels` | POST `/api/v2/admin/tv/channels/numbers` |
| `deleteAdminTVChannels` | POST `/api/v2/admin/tv/channels/delete` |
| `putAdminTVChannelLogo`, `deleteAdminTVChannelLogo` | PUT, DELETE `/api/v2/admin/tv/channels/{channel_id}/logo` |
| `putAdminTVChannelOnScreenLogo`, `deleteAdminTVChannelOnScreenLogo` | PUT, DELETE `/api/v2/admin/tv/channels/{channel_id}/on-screen-logo` |
| `duplicateAdminTVChannel` | POST `/api/v2/admin/tv/channels/{channel_id}/duplicate` |
| `bulkCreateAdminTVChannels` | POST `/api/v2/admin/tv/channels/bulk-create` |
| `replaceAdminTVChannelCollections` | PUT `/api/v2/admin/tv/channels/{channel_id}/collections` |
| `getAdminTVChannelNumbers` | GET `/api/v2/admin/tv/channel-numbers` |
| `getAdminTVChannelOnAir` | GET `/api/v2/admin/tv/channels/{channel_id}/on-air` |
| `putAdminTVScheduleRule` | PUT `/api/v2/admin/tv/channels/{channel_id}/schedule-rule` |
| `previewAdminTVScheduleRule` | POST `/api/v2/admin/tv/schedule-rule-preview` |
| `listAdminTVCollections`, `createAdminTVCollection` | GET, POST `/api/v2/admin/tv/collections` |
| `getAdminTVCollection`, `updateAdminTVCollection`, `deleteAdminTVCollection` | GET, PATCH, DELETE `/api/v2/admin/tv/collections/{collection_id}` |
| `replaceAdminTVCollectionChannels` | PUT `/api/v2/admin/tv/collections/{collection_id}/channels` |
| `replaceAdminTVCollectionContents` | PUT `/api/v2/admin/tv/collections/{collection_id}/contents` |
| `unfollowAdminTVCollection` | DELETE `/api/v2/admin/tv/collections/{collection_id}/follows` |
| `listAdminTVCollectionProfiles`, `replaceAdminTVCollectionProfiles` | GET, PUT `/api/v2/admin/tv/collections/{collection_id}/profiles` |
| `getAdminTVGroupAccess`, `replaceAdminTVGroupAccess` | GET, PUT `/api/v2/admin/tv/access/groups/{group_id}` |
| `getAdminTVUserAccess`, `replaceAdminTVUserAccess` | GET, PUT `/api/v2/admin/tv/access/users/{user_id}` |
| `getAdminTVProfileAccess`, `replaceAdminTVProfileAccess` | GET, PUT `/api/v2/admin/tv/access/users/{user_id}/profiles/{profile_id}` |
| `getAdminTVAccessReach` | GET `/api/v2/admin/tv/access/reach` |
| `explainAdminTVAccess` | GET `/api/v2/admin/tv/access/explain` |
| `listAdminTVSources`, `createAdminTVSource` | GET, POST `/api/v2/admin/tv/sources` |
| `getAdminTVSource`, `updateAdminTVSource`, `deleteAdminTVSource` | GET, PATCH, DELETE `/api/v2/admin/tv/sources/{source_id}` |
| `testAdminTVSourceDraft`, `testAdminTVSource` | POST `/api/v2/admin/tv/sources/test`, `/api/v2/admin/tv/sources/{source_id}/test` |
| `discoverAdminTVTuners` | POST `/api/v2/admin/tv/sources/tuner/discover` |
| `refreshAdminTVSource` | POST `/api/v2/admin/tv/sources/{source_id}/refresh` |
| `getAdminTVSourceRemovalDue` | GET `/api/v2/admin/tv/sources/{source_id}/removal-due` |
| `listAdminTVSourceChannels`, `switchAdminTVSourceChannels` | GET `/api/v2/admin/tv/sources/{source_id}/channels`, POST `.../channels/switch` |
| `lookupAdminTVSourceAddress`, `lookupAdminTVGuideSourceAddress` | POST `/api/v2/admin/tv/sources/lookup`, `/api/v2/admin/tv/guide-sources/lookup` |
| `listAdminTVSourceGroups`, `lookupAdminTVSourceGroups` | GET `/api/v2/admin/tv/sources/{source_id}/groups`, POST `.../groups/lookup` |
| `listAdminTVGuideSources`, `createAdminTVGuideSource` | GET, POST `/api/v2/admin/tv/guide-sources` |
| `getAdminTVGuideSource`, `updateAdminTVGuideSource`, `deleteAdminTVGuideSource` | GET, PATCH, DELETE `/api/v2/admin/tv/guide-sources/{guide_source_id}` |
| `refreshAdminTVGuideSource`, `listAdminTVGuideChannels` | POST `/api/v2/admin/tv/guide-sources/{guide_source_id}/refresh`, GET `.../channels` |
| `putAdminTVChannelGuide`, `listAdminTVGuideSuggestions` | PUT `/api/v2/admin/tv/channels/{channel_id}/guide`, GET `.../guide-suggestions` |
| `getAdminTVJob` | GET `/api/v2/admin/tv/jobs/{job_id}` |
| `listAdminTVHomeRows`, `replaceAdminTVHomeRows` | GET, PUT `/api/v2/admin/tv/home-rows` |
| `getAdminTVLiveInsights`, `listAdminTVLiveHistory` | GET `/api/v2/admin/tv/live/insights`, `/api/v2/admin/tv/live/history` |
| `listAdminTVStreams` | GET `/api/v2/admin/tv/streams` |
| `stopAdminTVStream` | POST `/api/v2/admin/tv/streams/{ingest_id}/stop` |
| `getAdminTVLivePerformance` | GET `/api/v2/admin/tv/live/performance` |
| `putAdminTVChannelDelay` | PUT `/api/v2/admin/tv/channels/{channel_id}/delay` |

**Monitoring keys.** An API key with `admin:monitor:read` may call
`listAdminTVStreams`, `listAdminTVLiveHistory`, `getAdminTVLiveInsights` and
`getAdminTVLivePerformance`, and one with `admin:sessions:control` may call
`stopAdminTVStream`. See
[the scopes](api-keys-api.md#monitoring-and-session-control-scopes).

**Streams.** `listAdminTVStreams` lists what the server ingests, who watches
it, and the channels resting after a failure (`resting`: `reason`
`packager_failed`, `repeating_clip` or `too_slow`, `failures`, `since`,
`until`). The first is also the reason after a source sent nothing that can be
played, the last after a conversion this server could not do as fast as the
channel comes. A resting channel takes no stream, and its rest ends as soon as
its source is refreshed, edited or removed. `outputs` holds what a running
channel is packaged as: `common`, the H.264 every client plays, and `hevc`,
the source's own video, each with its `playback`. A rest
names its `output` when players on the other can still start the channel.
`stopAdminTVStream` ends a stream now, starting or running, and every viewer's
session on it (`end_reason` `stopped_by_admin`; a start still waiting answers
`409 tv_stream_stopped`), and answers `204` once its place against the stream
limits is free. The channel does not rest, and the stop is recorded in the
audit log as `tv_stream.stopped`. A stream not running on this server answers
`404`, as does a second stop of a stream another administrator is already
stopping, once that stop is made.

**Channel performance.** `getAdminTVLivePerformance` lists the live channels
watched in the last 7 days, known to arrive unevenly or given a fixed delay, those
that stalled most for the time they were watched first. `gap_seconds` is the
longest the server measured between two deliveries of the channel, and
`gap_remembered_until` how long it reckons with that. `stall_count` and
`stalled_ms` come from the players of `counted_sessions` sessions; older apps don't
report them. A viewer's own network causes stalls too, so stalls without a gap
need not be the channel's. Viewers start `automatic_delay_seconds` behind live, or
`fixed_delay_seconds` where an administrator set that with
`putAdminTVChannelDelay` (6 to 30, `null` for automatic). It counts from each
viewer's next start of the channel. The server-wide default of the viewers' own
extra buffer is the general server setting `defaults.tv.live_buffer_seconds`.

**Settings.** `GET /api/v2/admin/tv/settings` returns the settings with their
defaults and the [allowance counts](#silo-live-access). The web admin exposes
two independent switches under Settings > Live. Both default to off.
To enable live channels on a new server, send
`{"enabled":true,"live_enabled":true}` to `PATCH /api/v2/admin/tv/settings`
with the `ETag` from the read in `If-Match`. A patch leaves omitted fields
alone. The general settings operations reject keys starting with `tv.`.

- `enabled` turns on TV and starts building scheduled channels' timelines
  in the background, ahead of the next hourly `build_tv_schedules` task.
- `live_enabled` allows tuner and playlist channels when TV is enabled.
  Both switches must be on for regular source and guide refreshes and live
  viewing. Administrators can still test and refresh sources manually while
  either switch is off. A restore can also trigger a refresh to recover
  missing stream addresses.
- `access_mode` controls [who can watch](#silo-live-access). It defaults to
  `everyone`.

Live playback also needs a ready service, an enabled source and a channel
that is present, enabled and visible to the profile. Check the
[capability](#capability) and the profile's channel list after setup.

Each source limits simultaneous upstream channels. Viewers sharing a
channel share its connection. Every viewer uses one live stream and one
total stream on their account. See [account limits](admin-users-api.md).
The server checks its playback transcode switch before starting a new
video encode. The starter uses one account transcode slot.

**Nothing limits how many channels the server converts at once.** Every channel
whose video has to be converted costs one encode for as long as somebody
watches it. In software a 1080p60 channel took about 1.7 processor cores while
it ran and 3.9 while it started. A few of them can slow down a small server
without a hardware encoder. There, turn transcoding off, limit it for each
account, or send encodes to a worker. A conversion that cannot keep up with its
channel goes on in 720p, mostly after about 30 seconds. If that cannot keep up
either, it is ended and rests (`too_slow`). The
channels the server was converting already go on, and the newest one ends if they
cannot. When two begin together and
there is room for one, the later one ends.

**Converting 4K costs the most.** Even brought down to 720p with half the
pictures, one 4K channel in HEVC takes about two and a half processor cores for as long
as it is watched. A server with four processors manages one, and little else
beside it. Turn off "Allow 4K transcoding" (`allow_4k_transcode`) to refuse it.
Players that take HEVC are given the channel as it came and need no conversion.
A server that was too small for it says so for up to ten minutes after it was given
a hardware encoder or a worker. Refresh the source to have it try at once.

The numeric fields take integers in the units below. The bounds are
inclusive. An invalid value returns `422` at `body.<field>` and the patch
changes nothing.

| Field | Default | Range | Effect |
| --- | --- | --- | --- |
| `timeshift_window_seconds` | 1800 | 0 to 3600 | Maximum rewind window in seconds. Zero disables rewind. |
| `scratch_max_bytes` | 17179869184 | 1073741824 to 1099511627776 | Budget for temporary live segments on each executor. The default location is `.livetv` under its transcode directory. |
| `lineup_cache_mib` | 256 | 16 to 4096 | Memory in MiB per server for shared channel data and profile views. Each server reads changes within 30 seconds. |
| `live_tie_break` | `fewest_viewers` | `fewest_viewers`, `oldest` | Which channel ends when a source is full, a higher-ranked stream needs a connection, and several channels rank lowest: the one with the fewest viewers and then the one that started first, or the one that started first. |
| `personal_channels_enabled` | false | true, false | Whether eligible profiles can create and watch [personal channels](#personal-channels-and-guide-visibility) while TV is on. |
| `show_source_groups` | true | true, false | Whether `listTVGroups` offers viewers the groups of live sources, beside the collections. Off, it is empty for every profile; a Home row, a filter by `group` or a collection made from a group keeps working. |

The answer also carries facts of the server that no write takes.
`import_dir` is the server's TV import directory, absent when it has none.
`unrated_live_channel_count` counts the live channels that are on and have no
content rating. A profile with a rating limit sees a live channel only through
that rating or the ratings its guide gives programs, so it sees none of these
unless their guide rates programs.
`guide_rated_live_channel_count` counts the live channels that are on and have
a program on now or ahead with a rating the server can read. When it is `0`, no
guide rates a program, and such a profile sees none of the channels without a
rating of their own, unless it may watch unrated titles or a collection given to
it holds them. It is absent when the server cannot read the guide's ratings.

**Validators.** Guarded writes require `If-Match`. A missing header returns
`428`. A stale validator returns `412 precondition_failed` with the current
`ETag`. A channel's validator covers its fields and schedule rule. A
collection's covers its fields and stored channel list. Each appears in
the `ETag` header on a single read and in the `etag` member on single and
list reads. `getAdminTVChannel` and `getAdminTVCollection` always return a
full response because `schedule`, `collection_ids` and
`granted_profile_count` can change independently of these validators.

The settings read supports conditional requests. Its `ETag` covers the full response, including `access_mode` and
`restricted_access`. If only the counts or `import_dir` change, a read with the old tag in
`If-None-Match` returns `200` and a patch with that tag in `If-Match` still
succeeds. The server reads the counts for a patch inside the write
transaction. A failed count therefore prevents the write.

Access reads for a group, account or profile always return a full response.
Names, channel counts and the current mode can change independently of the
validator for the allowance set.

**Channels.** `POST /channels` creates a scheduled channel; a server holds
at most 500, and one more is `409`. With only its identity the channel has
no rule and nothing on air. ["Building channels"](#building-channels) covers
creating one with its rule and collections, copies, and several at once. Text
bounds: name 200 characters, number 16, callsign 32, content rating 32, 20
tags of 50. `PATCH` clears `number`, `callsign`, `content_rating`, `color` and
`program_kind` with an explicit null. `enabled: false` takes the channel out of every lineup.
`guide_min_duration_seconds` is the channel's minimum guide duration
([Blocks of short programs](#blocks-of-short-programs)): 0 to 3600, 300 when
a creation omits it and for every channel that existed before the setting; a
value outside the range, or null, is `422` at
`body.guide_min_duration_seconds`. `program_kind` sets the `kind` of every
program on the channel ([Programs](#programs)), scheduled or live, over
everything else: one of the kinds, or `none` for no kind. Absent, each
program's kind is worked out. `on_screen_logo` says how the logo shows over a
scheduled channel's picture ([On-screen logo](#on-screen-logo)). It is sent
whole, on a create or a `PATCH`, and replaces what was stored; `enabled: false`
turns it off and keeps the rest. A live channel answers `422` at
`body.on_screen_logo`. The bulk edit takes up to 200 items, each
with its channel's `etag`, and applies all or none: a stale item is `412`, an
unknown one `404`, an invalid one `422`, each naming the item. Deleting a
channel removes its rule, timeline and every profile's favorite of it, and
gives each collection that listed it a new validator.

**The channel list.** `GET /channels` lists scheduled and live channels
together. A live source has no bound on its channels, so the server filters,
searches, orders and counts the list, and a client reads only the page it
shows: at most 200 a page, 50 by default.

| Parameter | Keeps or does |
| --- | --- |
| `q` | The channels a viewer's search of the same text keeps: every word, in any order, in the name or the call sign, case and accents aside, or at the start of the number. Words after the eighth are ignored |
| `enabled` | `true` the channels turned on, `false` those turned off |
| `kind` | `scheduled`, or `live` for the channels of live sources |
| `source_id` | One source's channels: a live source's id, or `scheduled` |
| `source_group` | The channels a live source puts in one group, as `listAdminTVSourceGroups` names it. Without `source_id`, those of every source that names a group so |
| `collection_id`, `uncollected` | The channels one collection holds, through a group it keeps in sync included, or those no collection holds; sending both is `422` at `query.uncollected` |
| `has_rule` | `false` the scheduled channels with no schedule rule, which have nothing to play; `true` those with one. A live channel plays its source and is kept by neither |
| `source_enabled` | `false` the live channels whose source is off, which are in no lineup whatever their own switch says; `true` those whose source is on. A scheduled channel is kept by neither |
| `available` | `true` the channels turned on whose source is on too, and the scheduled ones turned on: those no switch keeps out of every lineup |
| `shares_number` | `true` those of `available` whose number another of them has too, to be told apart. Each row of the list says so of itself, as `shares_number`, absent when it is not so |
| `mostly` | The channels that mostly show one kind of program (`movie`, `series`, `sports`, `news`, `kids`, `music`, `documentary` or `shopping`): those an administrator set to it, and of the rest those whose guide gives it more than half of the time it fills over the next 24 hours. The answer is up to five minutes old. A switch or a delete by filter does not take it |
| `listed` | `true` leaves out the live channels their source no longer lists, which are in no lineup until it lists them again. Like `mostly`, no switch or delete by filter takes it |
| `ids` | Only the channels named: up to 200, one `ids` parameter per id. How a page that holds a list of ids of its own, such as a collection's draft, reads the rows of the part it shows. An id that names no channel is simply not in the answer, which is how the page learns a channel was deleted. It combines with the other filters. Sent with no value (`ids=`, or a bare `ids`), it is `422` at `query.ids`: an empty list of ids is never read as "no filter" |
| `sort` | `created_at` (the default, oldest first), `-created_at`, `number` (the lineup's order, exactly as a viewer's channel list is ordered) or `name` (as the lineup compares names) |
| `limit`, `cursor` | Page size, and `page.next_cursor` of the page before, sent with the same filters and sort; with others it is `400 invalid_cursor` |

Every page carries `counts`: `matching`, how many channels the filters keep,
and `total`, `enabled` and `available`, the whole lineup, how many of it are turned on,
and how many of those have their source on too.
They are of the same moment as the page's rows.

`GET /channel-ids` takes the same filters and answers `{ids, matching}`: the
ids of the channels they keep, in the lineup's order, up to `limit` (default
and maximum 10,000, as many channels as a collection holds), and how many
they keep in all. No channel row is read: the answer is one pass over the
index described below, which is built from the database when the server
holds none, and `has_rule` and `source_enabled` read which scheduled
channels have a rule and which sources are on, on each request, as they do
for the list. It is what a page adds to a list of
its own when it is asked for every channel of a search; when `matching` is
more than `ids` holds, the limit cut them, and a client says so instead of
adding a part. A filter that is refused is refused before the index is
asked for, here, on the list and on the switch.

The list is read from an index of the lineup that each server keeps in
memory while the list is in use: every channel's id, source, number, name,
call sign, whether it is on, and when it was created, about 400 bytes a
channel. Filtering, ordering, searching and counting cost no query; a page's
rows are then read from the database by id, so a row always shows what is
stored now, and a channel that no longer meets the filter is left out and
the page filled from further on. A cursor is the last row's own sort fields
and id, not a place in one snapshot, so pages continue across a rebuild of
the index with no channel twice and none passed over. Every write that
changes a channel, a collection or a source publishes a cue that drops the
index, on the server that wrote before the write is answered and on the
others through the realtime hub; a server whose index was read in the last
two minutes builds it again in the background. A write made while TV channels are turned off tells the other servers too.
Until a cue reaches another server, that server may not yet list a channel
that newly meets a filter; a cue that is lost is made up for within 30
seconds, the longest an index is served. A page continues from the place the
index cut the one before, not from its last row as it reads now, so a
channel renamed or renumbered meanwhile moves no page.

`POST /channels/switch` turns every channel a filter keeps on or off:
`{"enabled": true, "filter": {"kind": "live", "enabled": false}, "expected_matched": 412}`.
No id is sent, so a list of any length is switched in one request.

- `filter` takes the list's filters by the same names (`enabled`,
  `has_rule` and `source_enabled` as booleans), at least one of them, except `ids`: a switch
  does not take ids, and a body that sends `ids` is `422` like any member
  the filter does not have. A client must not turn a list narrowed by
  `ids` into a switch by leaving the ids out, which would switch every
  channel the rest of the filter keeps. A member is sent with a
  value or left out: null and an empty text are `422`, and so is a filter
  with nothing in it. A `q` that is no search once it is read as searches
  are (spaces, or invisible, control or combining characters alone) is `422`
  at `body.filter.q`, alone or beside another filter: a key that is sent is
  never taken as absent. Every channel of the lineup is asked for with
  `"all": true`, never with an empty filter; `filter` and `all` together are
  `422`.
- The body is read exactly. A member's name is matched as it is written,
  case and all (`"Q"` is not `q`), and a name that is not one of the body's
  or the filter's is `422` at its place (`body.filter.Q`). A member sent
  twice, in the body or in the filter, is `422` whatever its two values.
  A lenient reader would take either for the member it resembles, or keep
  one of the two, and switch more than was asked.
- `expected_matched`, with `filter` or `all`, is how many channels the caller
  was shown the switch selects (`counts.matching`). When it would select
  another number now, nothing is switched and the answer is `409` with
  `errors[0].code` `count_changed`: what is switched is what was shown.
- One switch runs at a time, on all the servers; a second is `409` with
  `errors[0].code` `switch_running`. Try it again later.
- It is not one write. Scheduled channels are edited as the bulk edit edits
  them, 200 at a time, and a batch that fails is tried a channel at a time,
  so a channel another write changed costs itself and nothing else. A live
  source's channels are switched as `switchAdminTVSourceChannels` switches
  them: the whole source in one write when the filter asks for all of it (no
  filter but `kind` or `source_id`, or those with `enabled` naming the
  channels not yet as asked, such as what is off, turned on), else by id,
  10,000 at a time. By id, the channels are the ones the filter kept when the
  run began. A whole source is the source as it is when it is written: a
  channel a refresh added in between is switched too, and counted in
  `matched`, so `changed` never exceeds it.
- A run lasts at most 90 seconds and does not end with its request: a
  request canceled or timed out leaves a run that finishes. Scheduled
  channels turned on are rebuilt within the bulk edit's 45 seconds in all;
  after that they are turned on and their schedules left to the background
  build.
- The answer is `200` whenever the run began. It carries `matched`, the
  channels the filter kept; `changed`, those turned on or off; `failed`,
  those that should have been and were not; `failures`, an entry `{kind,
  source_id, count, reason}` a source and reason; and the `warnings` of the
  scheduled channels it turned on, `schedule_not_built` when a schedule was
  left to the background. `matched` less
  `changed` less `failed` already were as asked. `reason` is
  `changed_meanwhile` (send the switch again), `source_gone`,
  `live_unavailable`, `out_of_time` (send it again for the rest) or `error`.
  A client reads `failed` before it says the switch was done.
- Each run that changed or failed anything is one row of the audit log,
  action `tv_channel.switched`, with those counts and the filter as its
  changes: `listAdminAuditLogs` with that action finds what the last run did
  after its request is gone.

`POST /channels/numbers` numbers many channels at once, scheduled and live
in one order: `{"channel_ids": ["ch-9", "ch-4"], "place": {"after": "ch-2"}}`.
`place` is exactly one of `number`, `before`, `after` and `source`.

- The channels take whole numbers one after another, in the order sent.
- Channels that are on and in the way go to the next number, and so on until a
  number is free. Numbers past that one stay. `5.1` and `5.2` are both at 5 and
  move together. A channel that is off keeps its number.
- Channels moved with `before` or `after` within a run of numbers close the gap
  they leave: 101 moved after 105 brings 102 to 105 down by one.
- `"source": true` gives live channels back the numbers their source gives.
- Without `plan` nothing is written: the answer has every channel whose number
  would change in `changes`, and a `plan` that names them. The same request with
  that `plan` writes them, all or nothing. When they are no longer the same, or
  a channel named is gone, it is `409` with `errors[0].code` `numbers_changed`.
- A live channel given another number than its source's keeps it through
  refreshes (`follows_source` false), one that made room too.
- `{"restore": [{"channel_id", "number", "from", "follows_source"}]}` writes
  numbers back, from the `changes` of an answer: an undo, of up to 200,000
  channels. A `number` no administrator may write is taken only when the
  channel's source gives it. It is `409` when a channel is gone or no longer
  has the number `from`.

The audit action is `tv_channel.numbered`, one row a request.

`POST /channels/delete` deletes every channel a filter keeps, as
`deleteAdminTVChannel` deletes one:
`{"filter": {"source_id": "src-1", "enabled": false}, "expected_matched": 412}`.
`filter`, `all`, the exact reading of the body and the two `409` answers are
the switch's, and a delete and a switch never run at the same time.
`expected_matched` is required. It is not one write: channels go 200 at a
time, a batch that fails stays, and the rest goes on, for at most 90 seconds
whatever becomes of the request. A channel changed meanwhile so that the
filter no longer keeps it stays too. The answer is `200` with `matched`,
`deleted` and `failed`; send it again for what `failed`. A channel is deleted
at whatever revision it has. A live channel its source still lists is added
again, as a new channel, by the source's next refresh, and so is one deleted
alone: turn it off to keep it away. The audit action is `tv_channel.deleted`
with the target `filter`, one row a run.

**What a collection holds.** A collection holds any mix of channels of its
own (`channel_ids`, in the administrator's order) and source groups it keeps
in sync (`groups`), less the channels left out of those groups
(`left_out_channel_ids`). A channel that arrives two ways is in it once, and
one of its own is never left out. `PUT /collections/{collection_id}/contents`
(`replaceAdminTVCollectionContents`, with `If-Match`) replaces all three in
one write:

```json
{
  "channel_ids": ["157823863114200549"],
  "groups": [{ "source_id": "src-1", "group": "Sports" }],
  "left_out_channel_ids": ["157823863483299301"]
}
```

- A collection has at most 10,000 channels of its own and 100 groups. A
  channel, a source or a group named twice, or that does not exist, is `422`
  at its member, and the collection stays as it was. A group the collection
  keeps already may have lost its source.
- A group's channels are the source's switched-on channels in it as they are
  at every read, so each refresh and each switch changes them with no write to
  the collection, and its validator does not change. A channel that is off
  joins once it is switched on.
- With `channel_order: manual` the collection's own channels come first, in
  their order, then its groups' by number. `number` and `name` sort them all.
- A group can hold tens of thousands of channels, so no read of a collection
  lists them: `channel_count` counts everything it holds. Read them with
  `listAdminTVSourceChannels` (`group`, `enabled=true`, `present=true`), or
  with `collection_id` on the channel list. The viewer's `listTVCollections`
  answers an empty `channel_ids` for a collection with groups.
- Each entry of `groups` is `{source_id, group, state, channel_count,
  left_out_count}`. `channel_count` is what the group gives beside the
  collection's own channels. `state` is `following` while the source lists a
  channel in the group, `group_missing` when it lists none (the group was
  renamed or removed), and `source_missing` once the source is deleted. In
  the last two the group is kept and gives nothing; it gives its channels
  again if it comes back.
- `replaceAdminTVCollectionChannels` replaces the collection's own channels
  alone. `replaceAdminTVChannelCollections` leaves a collection that has the
  channel through a group as it is.
- `unfollowAdminTVCollection` (DELETE `/collections/{collection_id}/follows`,
  with `If-Match`) ends the sync of every group at once: the collection keeps
  the channels it holds now as its own, in the order it shows them. It answers
  `204`; read the collection again for its validator. A collection with no
  group is `422`, and so is one that holds more than 10,000 channels.

`POST /collections` takes at most one of `follows` and `from_group`, each
`{source_id, group}`, exactly as `listAdminTVSourceGroups` names the group.
`follows` starts the collection with the group in sync; `from_group` with the
group's switched-on channels as its own, in number order, which the source's
later changes do not touch. Both at once is `422` at `body.from_group`, as is a
copy of more than 10,000 channels; a source that does not exist, or is not a
live source, is `422` at `body.follows.source_id` or
`body.from_group.source_id`.

A collection that keeps one group in sync and holds nothing else also carries
`follows: {source_id, group, state}`, for clients made before `groups`.

### Live access

The `access_mode` setting applies to scheduled and live channels. Its values
are `everyone` (the default) and `restricted`. In restricted mode, a profile
can reach the union of channels allowed to its access group, its account
and itself.
Administrator accounts pass this check automatically. A child profile still
needs its own collection grants in both modes. The other
[profile rules](#when-tv-channels-are-off-and-what-a-profile-may-not-see)
also apply in both modes.

Restricted mode covers scheduled channels too. To include a scheduled
channel, allow a collection that contains it or allow all channels.

The web admin reads the settings again before confirming a switch to
`restricted`. The `restricted_access` object counts enabled accounts.

- `accounts` counts each account without administrator privileges once if
  its group, the account or any of its profiles holds an allowance. Even an
  allowance for a group that disappeared from a source counts. An account
  in this total can have no visible channels.
- `administrators` counts enabled administrators separately.

**Allowances.** A subject is an access group, an account or one profile.
Each target names `all` channels, a live `source`, a `source_group` or a
`collection`. A source group uses the source ID and the exact group text,
up to 1000 bytes. Its allowance survives a refresh that drops the group and
applies again if the same name returns.

The subject's `PUT` replaces all its allowances under `If-Match`. A stale
validator returns `412` with the current `ETag`. Send at most 200 distinct
targets per subject. An invalid target, including the scheduled source or a
missing source or collection, returns `422` at `body.allowances[i]`. A
profile's collection allowances are its grants, which
`replaceAdminTVCollectionProfiles` edits from the collection's side. The
200 allowance limit includes those grants.

**Checking a profile.** `getAdminTVAccessReach` takes exactly one of
`source_id` and `collection_id` and lists configured allowances before
applying profile rules. Its `channels` count includes present, enabled
channels from enabled sources. Each subject's `via` lists the applicable
targets. `whole` is true only if there is at least one such channel and the
allowances cover every one. With zero channels, an allowance for the target
itself or for all channels can still appear with `whole: false`.

Use `explainAdminTVAccess` with `user_id` and `profile_id` to see the
profile's allowances, eligibility and visible channel count. With an
optional `channel_id`, the response also reports whether the channel is
visible, each rule's verdict in order and the allowances that passed.
The server evaluates the explanation and channel list in one snapshot.
Individual programs still have their own checks under rule 6. See
[Live TV access](architecture/tv-live-contract.md#live-tv-access-by-group-account-and-profile)
for the response fields and access rules.

When an allowance or mode change alters a profile's lineup, its connections
receive `tv.guide_changed`. A live session that loses access ends with
`access_changed` when a playlist or segment fetch detects the loss.
A scheduled program already playing continues as library playback.

### Building channels

**One request.** `POST /channels` also takes `schedule_rule` (the body of a
rule write) and `collection_ids` (TV collections; the channel joins each at
its end). The channel, its rule and its memberships are stored in one
transaction or not at all: a rule that is refused is `422` at
`body.schedule_rule.…`, a collection that does not exist at
`body.collection_ids`, and nothing is created. A channel created on with a
rule has its timeline built before the answer, within about 20 seconds. The
answer is the channel with `warnings`, `number_in_use` and
`number_used_by`, as an edit answers. Each write is audited as it would be alone: the channel's creation,
its rule, and each collection's changed list.

**Numbers.** A number is a label, never a key, and two channels may share
one. So a clash is a warning, not a refusal: a create, a copy, a bulk create
and an edit that gives a channel a number another channel has answer
`number_in_use: true` and the other channels in `number_used_by` (`{id,
name}`, oldest first, at most 20), beside `warnings`, which stays about the
timeline. `GET /channel-numbers` answers
`next_number`, and with `?number=` also `used_by`, the channels that have
that number. The next free number is **the first whole number after the scheduled
channels' own that no channel's number starts with**, live channels included:
scheduled channels 1 to 9 and live ones from 100 give 10, 5.2 takes 5, and a
server with no numbered channel gives 1. Numbers are compared by value,
sixteen-digit ones included. When none up to 9999999999999999, the largest
number that fits, is free, `next_number` is absent, and a channel created with
`auto_number` is left unnumbered. A number an administrator types is one
viewers can enter: `5`, `5.1` or `5-2`; anything else answers `422`. A channel
that already has other text keeps it until its number is changed. Two drafts of one request
that ask for the same number are both told so once both exist. A create gives a channel
that number when it sends `auto_number: true` and no `number`; a plain
create leaves it unnumbered, as before.

**Copies.** `POST /channels/{channel_id}/duplicate` copies the callsign,
tags, content rating, color, minimum guide duration, on-screen logo settings,
collection memberships and rule, including its seed and anchor. The new
channel starts **turned off**, with no logo, on-screen image or timeline. The request may supply `name` and `number`.
By default the server appends " (copy)" to the original name, shortening
it first to fit 200 characters, and assigns the next free number. The
response is `201` as for a new channel.

When an administrator enables a copy without editing its rule, the first
build continues from the original's retained programs if the rules still
match. This keeps the channels together even if the film on air has just
left the library collection. The copy then maintains its own schedule.
If the original is gone or its rule has changed, the copy starts from
its own rule and anchor.

To change the rule and turn the copy on in one save, write the rule
first and use the returned `ETag` to enable the channel. A rejected rule
leaves the copy off. Enabling it first would put the old rule's first
program on air, and a later rule edit would let that program finish.

**Several at once.** `start_number` on a bulk create is where the drafts
that name no number start counting; without it they count from the next free
number. Numbers in use are passed over. `POST /channels/bulk-create` takes
`{dry_run, items, start_number}`
with 1 to 50 drafts, each the body of a create. Fifty is a tenth of what a
server holds, and bounds a dry run to fifty count statements. A draft that
names no number gets the next free one, the drafts counting on from each
other in the order sent, unless it sends `auto_number: false`.

- With `dry_run: true` nothing is written. Every draft is checked as the
  write checks it, and each item answers `number` (the one it would get),
  `number_in_use` and `number_used_by`, and for a draft with
  a rule `title_count`, `movie_count` and `series_count`: the titles the
  rule selects now, as a `count_only` preview counts them. It answers `409`
  when the drafts would take the server past its 500 channels, as the write
  would. Its counts wait their turn among the counts admin forms ask for; a
  dry run that takes longer than about 45 seconds in all is `503`. Between a dry run and the
  write another administrator can take a number; the write gives numbers
  again under the lock every creation holds, so it gives the next one, or
  says the number is in use.
- Without it the request is **atomic**: every draft is created or none. One
  that does not validate is `422` at `body.items[i].…`, one past the
  server's 500 channels is `409`, and nothing is created. Each item answers
  `number`, `number_in_use`, `number_used_by`, `warnings` and `channel`. Channels that are on and have a rule
  are built one after the other before the answer, within about 45 seconds
  in all; the rest answer `schedule_not_built` and a background run builds
  them.

Both operations count additions to each manual collection in draft order.
The first draft that would take a collection past 10,000 channels gets
`422` at `body.items[i].collection_ids`. The write checks capacity again
while it holds the collections' locks.

Both answer `200` with `{dry_run, items}`, one item per draft in the order
sent. The request is refused on a demo server, the dry run included.

**Memberships from the channel.** `PUT /channels/{channel_id}/collections`
replaces the whole set of TV collections that list a channel with
`{collection_ids}`. The channel leaves the collections not named and joins
each new one at its end; a collection it stays in keeps its order and its
validator. Every collection it changes gets a new validator, exactly as
`PUT .../collections/{id}/channels` gives it, and its change is audited on
the collection. It takes no `If-Match`: the channel's validator does not
cover `collection_ids`. It answers the channel.

**Branding.** `color` on a create or a `PATCH` is one of the names under
[Channel branding](#channel-branding); any other value is `422` at
`body.color`, and `PATCH` clears it with an explicit null. The bulk edit
takes it as `PATCH` does.

`PUT .../logo` takes a multipart form with one part, `image`: JPEG, PNG or
WebP by its bytes, whatever type the part declares, at most 10 MiB. It takes `If-Match` and answers the channel with its
new `ETag` and `logo_url`. The image goes through the pipeline collection
artwork uses: the server decodes it, which refuses a file that is not an
image (`422` at `body.image`), strips its metadata, stores it as WebP under a key named for
its content, and keeps a 300-pixel variant, the one viewers get. SVG is not
accepted, so no markup is ever stored or served, and neither is GIF. An
animated WebP is stored as its first frame. An upload that fails partway
leaves nothing in storage. The logo it replaces is
deleted after the channel is updated. `DELETE .../logo` takes `If-Match` and
answers `204`; a channel without a logo keeps its validator. Deleting a
channel deletes its logo. Without artwork storage configured the upload
answers `503`. A backup carries channel logos.

**Schedule rules.** A rule says what a channel plays and in what order:

```json
{
  "sources": {
    "match": "any",
    "library_collection_ids": ["lc_1"],
    "series_ids": ["series:the-show"]
  },
  "filter": {
    "media_scope": "video",
    "library_ids": ["3"],
    "match": "all",
    "groups": [
      {"match": "all", "rules": [
        {"field": "genre", "op": "is", "value": "Comedy"},
        {"field": "content_rating", "op": "is_not", "value": "R"}
      ]}
    ]
  },
  "ordering": "shuffle_shows",
  "seed": 7,
  "anchor_at": "2026-12-01T00:00:00Z"
}
```

*A channel plays the titles of its sources, or of the whole catalog when it
names none, that its filter keeps.* Both members are optional; a rule that
names no source, no library and no complete filter rule is `422` at
`body.sources`, because nothing means nothing, never the whole catalog; so
is a body with neither `sources` nor `filter` (and no `selector`).

`sources` are the places titles come from:

- `library_collection_ids`: up to 20 library collections of any kind
  (manual, smart, or synced from a list such as MDBList). These are library
  collections, not TV collections. A manual or synced collection gives its
  stored members. A smart collection gives what its own definition matches
  at each build, under its own limit and sort. A smart collection of
  anything but movies and series (episodes, audiobooks, books), and one with
  a rule or sort that is different for each viewer, is `422`; one edited
  into either after the rule was stored gives the channel nothing.
- `series_ids`: up to 50 series, whose episodes play.
- `match`: `any` (the default) plays a title that any source holds; `all`
  plays only the titles every source holds.

`filter` is the catalog's rule language, the one smart collections are
written in, without `sort` and `limit` (sending either is `422`):

- `media_scope`: `movie` plays movies, `series` plays the episodes of
  series, `video` (the default) plays both. It applies to the sources'
  titles too, so a collection of movies and shows with `movie` plays its
  movies.
- `library_ids`: keep titles of these libraries, and of each title only the
  files stored in them.
- `match` joins rules within each group and joins the groups with `all` or
  `any`. A filter accepts up to 10 groups and 30 rules in all. To keep
  older genre selectors editable, a single group with `match: any` accepts
  up to 50 rules when each uses `field: genre` and `op: is`.
  A rule has `{field, op, value}` and uses the fields and operators of a
  smart collection, including `genre`, `year`, `studio`,
  `network`, `country`, `original_language`, `content_rating`, `status`,
  `actor`, `director`, `writer`, `release_date`, `added_at`, the ratings,
  `resolution`, `hdr` and the rest. An exclusion is the operator `is_not`.
  A rule judges the movie or the series, never a single episode: a series
  either plays or does not.
- A field that is different for each viewer (`watched`, `favorited`,
  `in_watchlist`, `in_progress`, `last_watched`) is `422` at
  `body.filter.groups[i].rules[j].field`, and the detail names the field. A
  channel plays the same for everyone; what a profile may watch is decided
  when the timeline is read.

`episodes` is which episodes of the series play. It leaves movies alone.

- `skip_specials`: leave out season 0.
- `mentions`: up to 10 words or phrases; an episode plays when its title or
  description has any of them, whole and in any case.
- `seasons`: `[{series_id, seasons}]`, the seasons that play of a series named
  in `sources.series_ids`. Another series is `422`. Season 0 named here plays
  though `skip_specials` is set.

`versions` is which movies and episodes play by the versions they have. It is
judged for each movie and each episode, never for a whole series, and counts
only versions a channel can schedule, in the libraries `filter` keeps. A read
omits it for `any`.

| Value | What is scheduled |
| --- | --- |
| `any` (the default) | Every movie and episode, also those only in 4K. |
| `skip_4k_only` | Those with a version below 4K. The slot is built from that version, so a profile limited to 1080p sees the program. |
| `has_4k` | Those with a version in 4K. The slot is built from a smaller version of the same edition when there is one within 5 seconds of the 4K one's length, else from the 4K version. |

It chooses the programs, not the version a viewer gets:
[Playing a tuned channel](#playing-a-tuned-channel) says how that is picked. By
itself it names nothing to play, like `episodes`. The counts of titles alone
(`count_only`, `total_title_count`) don't apply it.

`rotation` is how a shuffle takes turns. It is `422` with an ordering other
than `shuffle` and `shuffle_shows`. A rule with one draws a new order each
round, plays the parts of one story together, and has each series go on from
its last episode aired, also after an edit or a new seed. Its members are for
`shuffle_shows`; send `{}` with `shuffle`.

| Member | Meaning |
| --- | --- |
| `balance` | `equal` (the default): every series gets one turn a round, and all movies together one. `by_length`: a series comes up in proportion to its episodes. |
| `episodes_per_turn` | 1 (the default) to 10. |
| `start` | Where a series that has not aired on the channel starts: `first` (the default) or `random`. |

Without `rotation` a shuffle repeats one fixed order, as below. A rule read
back has the member only when it was written with it.

A rule the catalog's validation refuses (an unknown field, an operator the
field does not take, a value of the wrong kind) is `422` at
`body.filter.groups[i].rules[j]`. A library, series or library collection
that does not exist is `422` at the member that names it.

Whatever the rule, a channel schedules from at most 50,000 files (one per
movie and episode: the oldest file of a title in the libraries kept, or the one
`versions` picks), 14 days and 20,000 slots ahead.

`ordering` is one of:

| Ordering | What plays |
| --- | --- |
| `shuffle` | Every file in a drawn order. Episodes of a series are scattered like everything else. |
| `shuffle_shows` | Movies and series shuffled, each series' episodes in order. Every time a series comes up it plays its next episode. |
| `oldest_first` | Oldest release or air date first. |
| `newest_first` | Newest release or air date first, a series' latest episode before its earlier ones. |
| `added` | Newest file first. |
| `collection_order` | The order of the one library collection that is the rule's only source, a series in it playing all its episodes in order at its place. |

`shuffle_shows` without a rotation, in detail. A pass plays every file once. Each series' episodes
are spread evenly over the pass in season and episode order, and each movie
falls at a random place. So with several series a longer one comes up more
often than a shorter one, no series runs out before the others (each reaches
its last episode as the pass ends), and all start over together with the
next pass. The spread is by place in the pass, not by neighbor: a series
that makes up much of the selection plays two or three episodes in a row
here and there, and more often than the fewest runs its share would force,
because each file's place also carries a little of the shuffle. A channel
of one series simply plays in order. Specials (season 0) play after a
series' numbered seasons. A new `seed` reshuffles; a title joining or
leaving leaves the others' order among themselves as it was.

`collection_order` is `422` at `body.ordering` unless `sources` is exactly
one manual or synced library collection and no series; a smart collection
has no order of its own. The dated orders read a movie's release date and an
episode's air date. An episode without one takes the date of a dated episode
beside it in its series. A file that still has none is placed by its title:
the series' first air date, else 1 January of the title's year. Only a title
with no date at all goes last.

`aired` is accepted as the earlier name of `oldest_first` and is stored and
answered as `oldest_first`. An omitted `seed` or `anchor_at` keeps the
rule's own; a first rule gets a random seed and is anchored at the write.

*The earlier shape.* Before sources and filter a rule was `{selector,
ordering, seed, anchor_at}`, with `selector` holding `library_ids`, `genres`,
`series_id` and `library_collection_id`, each narrowing the others. A rule
stored that way is still read and played exactly as it was; nothing rewrote
it. Every rule's read carries `sources` and `filter`, which for such a rule
say what its selector means (a series and a collection together become
`sources.match: all`; genres become one `any` group of `genre is`), and
`selector`, which holds the stored selector for such a rule and is empty for
any other. A write may still send `selector` in place of `sources` and
`filter`; sending it with either is `422` at `body.selector`. Both the
request and the response member are deprecated and go away once the web
admin, the only client of these routes, no longer sends them.

An editor that reads `sources` and `filter` and writes them back turns the
rule into the new shape. For a selector of libraries, genres, a series and a
manual or synced library collection that changes nothing the channel plays.
The one exception is a selector that names a **smart** library collection.
The earlier shape reads a collection's stored members, and a smart
collection stores none, so such a channel has always played nothing, and
still does until it is saved again. Saved in the new shape it plays what
the smart collection matches, which is what naming it meant; if that
collection is different for each viewer, or collects something other than
movies and series, the save is `422` at
`body.sources.library_collection_ids` and the rule stays as it was. A
truncated preview's `total_title_count`, and a `count_only` answer, count a
selector as it reads in the new shape, so for such a selector they count the
smart collection's titles too.

*Rolling the server back.* A server from before sources and filter refuses
to build a channel whose rule has any member it does not know. So the down
migration leaves every channel with a rule that server reads, or with none.
A rule that says no more than a selector can (at most one series and one
manual or synced library collection, together only with `match: all`;
libraries; one group of `genre is` rules joined by `any`; `media_scope:
video`) is rewritten as that selector and plays what it played. An order the
older server does not know becomes the nearest it does (`shuffle_shows` to
`shuffle`, the others to `aired`). Any other rule is removed: the channel
reads "no rule" there and keeps its stored slots until they run out. Every
rule changed or removed is set aside, and migrating up again restores it
with its order, seed and anchor, unless an administrator changed that
channel's rule on the older server meanwhile.

A rule write rebuilds the channel's timeline before it answers, within about
20 seconds. An enabled channel keeps programs that already started,
including the one on air. Later programs follow the new rule. Writing a
rule while the channel is off replaces any earlier draft's timeline.
Turning a channel on also rebuilds it, with about 45 seconds in all for a
bulk edit.

Send the id of the program on air as `replace_program_id` with the rule to end it
instead: it stops at that moment, the new rule's first program starts in its place, and the
playback of everyone watching it is ended as by an administrator's terminate.
Their players close and say so, and they can open the channel again.
`getAdminTVChannelOnAir` answers the `program` on air (absent when nothing is)
and its `viewer_count`, to say beforehand how many that is. A play does not
name its channel, so when two channels have the same title on, a viewer counts
for the one nearer to where they are in it, and for both at the same position.
Any program but the one named plays to its end, so a request sent again, or
answered after that program ended, ends nothing else. A server without
`getAdminTVChannelOnAir` does not take `replace_program_id`.

The response can include these `warnings` values.

| Warning | Meaning |
| --- | --- |
| `selector_matches_nothing` | No file matches now; the channel has nothing on air. |
| `schedule_not_built` | The rebuild failed, ran out of time, or the server was busy. A background run builds it once TV channels and the channel are on. |
| `selector_truncated` | The rule matches more than 50,000 files; the rest are left out: the titles the catalog has had longest are kept. |
| `schedule_capped` | The files are so short that the timeline stops 20,000 slots ahead, before the end of its 14 days. Later runs move it on. |
| `on_air_kept` | `replace_program_id` was sent and the program on air stays until it ends: no file matches, the timeline was not rebuilt, another program is on by now, or another administrator wrote the rule meanwhile. Nobody's playback was ended. |

`AdminTVChannel.schedule` reports `built_at`, `candidate_count` and
`horizon_at`, each absent until known.

**Preview.** `previewAdminTVScheduleRule` takes a draft rule (the body of a
rule write without `replace_program_id`) and stores nothing. With `channel_id` it lays the rule out for
that channel, whose program on air stays and whose series go on from their
last episode aired, as a rule write would; without it, for a channel that has
aired nothing. It answers:

| Member | Meaning |
| --- | --- |
| `title_count`, `movie_count`, `series_count` | Movies and series the rule plays. |
| `episode_count` | Episodes with a file to play. |
| `candidate_count` | Files, one per movie and episode, up to 50,000. |
| `truncated` | The rule matches more than 50,000 files; the rest are left out and the counts are of the 50,000. |
| `total_title_count` | Sent with a `truncated` preview: the movies and series the rule selects in all, without the bound. A client must allow for it being absent: a truncated preview whose count could not be made is still answered. Files past the bound are not counted, so there is no figure for files left out: counting them means choosing a file for every movie and episode matched, which is the cost the bound is there to stop. |
| `runtime_seconds` | The files' total length. |
| `repeats_after_seconds` | How long before the order starts over. Every ordering plays each file once a pass, so this equals `runtime_seconds`. |
| `first_repeat_seconds`, `first_repeat_title` | How long the channel plays before any file airs again, and the movie or series it is of. Absent when nothing repeats in the 14 days laid out. With a rotation, read this and not `repeats_after_seconds`. |
| `airtime` | `[{media_item_id, title, share}]`: the five series that take the most of those 14 days, most first. The movies count together as one entry without an id or title. |
| `capped` | The files are so short that the timeline would stop 20,000 slots ahead. |
| `from`, `to` | The stretch `slots` covers: 24 hours from now, less when 1,500 entries did not reach that far. |
| `slots` | The channel's guide row over that stretch. |

Each of `slots` has `kind`, `start_at`, `end_at` and `program_count`. A
`program` also has `media_item_id`, `media_type` (`movie` or `episode`),
`title` (the series' for an episode), `subtitle`, `season_number`,
`episode_number`, `year` and `content_rating`, each absent when the catalog
has none. With `guide_min_duration_seconds` in the body (0 to 3600, default
0) runs of shorter slots are merged exactly as the guide merges them for a
channel with that minimum ([Blocks of short programs](#blocks-of-short-programs)):
such an entry has `kind: block`, its times and `program_count`, and no title.
Send the channel's own value to see its guide row.

An omitted `seed` is 0, so send a rule's own seed to see that rule's order.
The server computes few previews at a time: with no room, or after about 20
seconds, it answers `503` with `Retry-After`.

`count_only: true` asks for the cheap answer a form shows while it is being
edited: one catalog statement and no file read. It does not wait for a
preview's place; it has a few of its own and five seconds, and answers `503`
with `Retry-After` past either, so a form should send one count at a time
and drop the answer to a draft it has since changed. It sets
`count_only`, `title_count`, `movie_count` and `series_count`, which here
count every title the rule selects, one with no file to play included, and
are not cut at 50,000; every other count is 0 and `slots` is empty.

**Known values.** `getCatalogFilters` (GET `/api/v2/catalog/filters`) lists
the values the catalog holds for `genre`, `studio`, `network`, `country`,
`original_language` and `content_rating`; an administrator's profile sees
all of them. There is no TV-specific read of content ratings.

**When a channel follows its rule.** A rule is answered at each build, so a
timeline is as fresh as its last build:

- A rule write and turning a channel on build before they answer.
- After a library scan the server rebuilds, about 30 seconds later, the
  channels with an upcoming slot whose file changed length or went missing.
- After a library collection synced from a list finishes a sync, the
  channels whose rule names it are rebuilt within about a minute, and
  `tv.guide_changed` follows when the guide changed. Every server looks once
  a minute; a build and a sync are compared by the database's clock, so the
  servers' own clocks need not agree, and a second server's rebuild of the
  same channel changes nothing.
- Everything else (a manual collection edited by hand, a smart collection or
  a filter whose matches changed, new episodes of a series) reaches the
  channel with the hourly `build_tv_schedules` run.

If a program on an enabled channel starts while a build is replacing it,
the server retries the build and keeps that program on air.

**Collection summaries.** `GET /collections?summary=true` returns
`channel_count` and `granted_profile_count` with empty
`channel_ids` and `left_out_channel_ids`; `groups` is there. Send the same `summary` value on each page. The default list includes the
channels. Read `GET /collections/{collection_id}`
before editing a collection's members.

**Collections.** A server holds at most 200 (`409` past that). A new
collection is empty; `PUT .../channels` replaces the whole list of its own channels and
refuses a channel named twice or one that does not exist. Because it
replaces the list, it is also how several channels are added at once: send
the list read with them appended. `sort_order` places a collection among the
others (lower first, ties oldest first); it is read on every collection and
written by create and `PATCH`. `channel_order` is
`manual`, `number` or `name`. With `default_visible: false`, only a direct
profile grant makes the collection visible. In either mode, the profile
must see at least one channel in the collection. The visibility flag
itself grants no channel access. Deleting a collection keeps its channels
and removes the grants and hidden marks for that collection.

**Grants.** `GET /collections/{collection_id}/profiles`
lists every profile a collection is granted to: `user_id`, `user_name` (the
owning account's sign-in name), `profile_id`, `profile_name` and `is_child`.
The collection's own read carries `granted_profile_count` alone.
`PUT` on the same path replaces the set with `{profiles: [{user_id,
profile_id}]}`, up to 500, in one transaction: each is the profile's own
collection allowance, as `replaceAdminTVProfileAccess` writes it. A profile
left out loses this collection and keeps its other grants; one that already
holds it keeps who gave it and when. A duplicate or unknown profile or a
grant that would put any profile over 200 allowances returns `422` at
`body.profiles` and changes nothing. This operation takes no `If-Match`.
Each profile whose grants change gets a `profile.updated` audit row with
`tv_collection_grants`, and its connections receive `tv.collections_changed`,
or `tv.guide_changed` when this gives it its first channel or takes its last.

**Live sources and guide sources.** Use `/api/v2/admin/tv/sources` for
tuners and playlists and `/api/v2/admin/tv/guide-sources` for XMLTV.
A new source starts off unless the request enables it. A file name is
relative to the server's `SILO_TV_IMPORT_DIR` mount. Of a configured
address, reads and writes answer only `address_origin`: its scheme, host
and port. A source read from a file answers `address_file` instead, its path in
that directory. Omit the configuration on an edit to keep
it, or send its complete replacement, including headers.

A manual tuner `base_url` keeps an optional path prefix like `/hdhr` for
`discover.json` and fallback `lineup.json`, and honors a same-device
`LineupURL`. Remote tuner streams may use other ports. Playlists and guides
need `allow_private` for private networks, while loopback, link-local and
metadata addresses stay refused. A manual tuner, or a URL playlist or guide
with `allow_private`, may connect to this server only on its configured host
and explicit port across all fetches, excluding Silo, database and cache
ports. File sources have no exception. A playlist channel whose HTTPS address
redirects to HTTP plays, but from there on, including what an HLS playlist
lists, only public addresses are reached, even with `allow_private`. Other
requests refuse that redirect.

A guide source read from a file or URL accepts plain XML or gzip (`.xml.gz`)
and needs no compression setting. The server detects gzip from the content
regardless of file name or suffix, including an HTTP gzip response around a
gzip file. It unpacks up to two gzip layers in all, with limits of 64 MiB per
compressed layer and 512 MiB for the XML.

Replacing the configuration clears the last result and sets
`status: "never_refreshed"`. An enabled channel source queues a fresh
read even with a zero refresh interval. Reenabling a source with pending
addresses also requests a read. A refresh of the old configuration cannot
publish over the change. Manual refreshes return a job. Read its status
at `GET /api/v2/admin/tv/jobs/{job_id}`. If the live owner has changed,
reread the source for its latest result. A scoped
[refresh key](api-keys-api.md#tv-refresh-scope) may start refreshes
and read jobs.

The source's `present_enabled_count` counts enabled channels the last
refresh still listed. On `GET /sources/{source_id}/channels`, use
`channel_id` to read one exact channel after a conflicting edit. `match` keeps
the channels with one value of `guide.match`, such as `name` or
`shared_guide_id`, and the first page says in `matching` how many channels the
filters keep. `POST /sources/{source_id}/channels/switch` takes the same
filters as `filter`. With `all`, `groups` or `filter`, send the count shown as
`expected_matched`: when the switch would select a different number now, as
after a refresh that added channels, it answers `409` with `errors[0].code`
`count_changed` and changes nothing. The
source's `GET /groups` accepts `q` and a cursor. To preview saved groups
without reading every page, send `{"groups":["News",""]}` to
`POST /sources/{source_id}/groups/lookup`. This read accepts 1 to 500
exact names. The empty name means ungrouped. The response lists each
existing match once in name order.

A playlist entry may specify `channel-id`. Otherwise the server derives
an identity from its stream address. For example, `101/index.m3u8` and
`102/index.m3u8` remain distinct with the same quality option. An old
channel keeps its identity when the stored address proves the match.
A line longer than 16 KiB fails the whole import, so an incomplete list
cannot trigger removals. HTTP rate limits on playlists, segments and keys
also apply to reconnects.

**Guide suggestions.** `GET /api/v2/admin/tv/channels/{channel_id}/guide-suggestions`
(`limit` 1 to 25, default 8) offers a live channel the guide channels that
could be its own, best first, from the guide sources that are on and have
been read: the one its guide id names (`reason` `guide_id`), then those with
its very name (`same_name`), then those whose names resemble its name by the
rules automatic matching uses (`similar`), unless all they have in common is
one letter or a word like "up". What matching refuses is not offered:
numbers that disagree, a generic word and nothing else in common,
another script, a stray declaration's name, a guide channel declared for
unrelated channels. A guide id matching would not keep the channel on comes
last as `shared_guide_id`, shown and not offered. `partial` is true when a
guide was too large for the server's memory bound: from it only the guide
channel the guide id names is offered. Nothing is mapped until one is picked
with `PUT /api/v2/admin/tv/channels/{channel_id}/guide`, which refuses
(`422` on `guide_source_id`) a guide source that is turned off. A scheduled
channel answers `404`. `match` `auto` forgets the choice and matches the
channel at once, by its guide id and then by its name, from what the guide
sources that are on listed when they were last read; the answer says how it
was matched. Its programs come with the next guide refresh.

**Refresh health.** A source and a guide source say how their refreshes go.
`last_refresh_at` is the last attempt, whatever came of it, and
`last_success_at` the last one that was applied, so how old the data is. While
`status` is `failed`, `failing_since` is when the run of failures began,
`consecutive_failures` its length and `next_retry_at` when the server tries
again: 5, 15, 30 and then 60 minutes after a failure, never later than the
normal interval, and not at all while the source is off or its interval is 0.
With `status_code` `file_not_found`, `missing_file` is the file's path inside
the import directory, never an address. A guide source's `channels_lost` and
`channels_gained` say how many live channels lost or got their listings in the
last applied refresh.

A refresh that would shrink a source far below what it has is held: nothing
it read is applied, its job succeeds with `held` (what the source has, what
the refresh read, and since when the source is held), and the source's
`status` is `held` with `held` saying the same until a refresh is applied. A
lineup refresh is held when it would mark absent more than half of the
source's present channels and at least 50 of them; a guide refresh when its
document holds fewer than half the channels or programs of the published one
(which had at least 20 channels or 1,000 programs). A held lineup that lists
none of the present channels and as many new ones or more has `status_code`
`rekeyed`: its channels changed identity, and applying it marks every
present channel absent and adds the new ones as the source's `new_channels`
says (below), without the old channels' favorites, collections, numbers or
guide mappings. A guide refresh has `status_code` `expired` when the document
lists programs but none cover the current or upcoming guide window, and
publishing it would remove future shows. This check includes programs on
channels that are off. Other holds have `status_code` `shrank`.

**Program kinds.** `infer_program_kinds` (true on create) lets the server work out
the `kind` of a program on the source's channels where the guide does not state
it. Set to false, every kind the server worked out is gone at once, and a program
has one only when its guide's category or its channel's `program_kind` says so.
Both settings take effect without a refresh.

**New channels.** A source's `new_channels` says what a refresh does with a
channel it lists for the first time: `off` (the default) adds it turned off,
`on` adds it turned on, and `groups` adds it turned on when its group is one
of the source's `followed_groups` and off otherwise. Both are set on create
and patch; `followed_groups` (at most 500 names of at most 2048 bytes each,
`""` for the channels in no group) is always answered, `[]` for none, and a
patch replaces it whole. While `new_channels` is `groups` after a patch, a
group it now follows that it did not (every group listed, when the patch
turns `groups` on) has its channels turned on at once, absent ones included,
and the patch's answer carries `turned_on`, how many it turned on, counted
as written; no other answer carries it. Unfollowing a group turns nothing
off, and a channel turned off after it was turned on stays off. A channel
added turned on gets its guide refresh at once; a refresh
of a source that is turned off tells no viewer and asks no guide.

**Channels a source stops listing.** A channel the source no longer lists
leaves every lineup at that refresh and carries `removal_in_seconds`: how
long the source must still be on and refreshing successfully before a
refresh deletes it. It is deleted once the source has counted its
`remove_unlisted_after_days` (0 to 365, 7 on create) and two refreshes that
count have not listed it (at 0, at the first refresh that counts and does
not list it), with its favorites, places in collections, name, number,
guide mapping and uploaded logo. Only time the source is on and refreshing
successfully counts, on the database's clock, and one gap between two
successful refreshes counts at most a day, or twice the refresh interval
when that is less, by the interval in force when the gap began: a server
that was down, or had live channels turned off, counts that much and no
more. A refresh counts, and may delete, only when it follows a successful
one while the source is on and the shrink gate judged it: not the first
after the source is turned on, after a refresh that failed or was held,
after the source's address, refresh interval, window or `changes_heavily`
changed, or after a backup was restored, nor a forced one. A restore also
starts each absent channel's days again, and the gate judges the refreshes
after it by the channels' keys, unless the source's address changed since it
last applied a refresh: then, as after any address change, the next refresh
is applied whatever it reads and deletes nothing. Listed again before then, a channel is as
it was and loses `removal_in_seconds`. The source's `removal_due_count`
counts the absent channels the source deletes by its second successful
refresh from now, and the refresh's job says how many it deleted
(`removed`). `removal_stalled` is true while the source is on, has absent
channels, and at least 3 of its refreshes since the count last moved failed
or were held: a source whose refreshes keep failing deletes nothing. Before saving a lower window, `GET
/admin/tv/sources/{source_id}/removal-due?remove_unlisted_after_days=N`
answers the same count under `N`. A source with `changes_heavily` set has its refreshes
that would mark most of its channels absent applied instead of held; one that
names none of its present channels is still held, however long (`rekeyed`,
or `shrank` when it is also far shorter), and an empty or unreadable list
still fails.

Nothing applies a held refresh on its own. A refresh is applied whatever it
reads after the source's address was changed, or when it is sent with
`force`, which the audit log records. Force belongs to that one refresh: it
never joins a refresh already running without force (the job answered is a
new one, with `forced`), and a forced refresh that fails applies nothing and
leaves no later refresh forced. A scoped API key may not send `force`
(`403 permission_denied`): it needs what an edit of the source needs.
Administrators' connections
get `tv.source_updated`, `tv.capacity_changed` and
`tv.admin_lineup_changed` on the events socket's
`tv_admin` channel
([realtime API](realtime-api.md#tv-channel-changes)).

[admin-api.md](admin-api.md) covers what these routes share with the rest of
the admin API: the audit actions they write
(["Account and permission audit details"](admin-api.md#account-and-permission-audit-details))
and `origin` on admin playback sessions and
[playback history](admin-api.md#playback-history), which is `tv` for a play
started as above and `library` otherwise.

## Metrics

`silo_tv_tunes_total{kind, outcome}` counts tune requests. `kind` is
`scheduled` or `live`, or `unknown` when the request named no channel the
profile sees;
`outcome` is `on_air`, `unavailable`, `not_found` or `error`. For a live
channel, `on_air` counts the answer `session_required`. No label names a
channel. Server logs for this area carry `component` `tv`.
