# Admin API

> **API lifecycle:** this documents the stable `/api/v2` native contract, which locks with Silo
> 1.0. See [the native API contract](architecture/api-contract.md).

Server-administration operations under `/api/v2/admin`. These operations are part of
the `/api/v2` contract and its 1.0 additive-only lock, like every other native route.
Player and viewer apps don't need them; administration and monitoring tools build on
them, usually with a [scoped API key](api-keys-api.md#monitoring-and-session-control-scopes).
Most require an authenticated account with the server-wide `admin` role, the same
authorization as `/api/v2/admin/sessions`. The exceptions: the item metadata edit, refresh, match and
translation routes take the `metadata_curation` permission (see
[catalog administration](admin-catalog-api.md)); `GET /api/v2/admin/jobs/{id}` also
lets an account read an item-refresh job it started (see
[retained jobs](admin-tasks-api.md#retained-jobs)); and the job artifact download and
the log socket are authorized by a signed capability and a socket ticket (see
[artifact download](admin-catalog-api.md#artifact-download) and
[the log stream handshake](#administrator-log-stream-handshake)). Acting-administrator
authority belongs to the account: a secondary profile on an administrator account does
not inherit it. A few deliberately public reads outside `/api/v2/admin` (marked
`public` in the route tables) are documented beside the admin writes they pair with.

This document covers server status, playback routing and stream nodes, system
inspection, the dashboard, logs, playback sessions and history, history imports,
offline downloads, Autoscan, plugin repositories and installations, and the
account audit trail. The rest of the admin surface has its own documents:

- [Accounts and access groups](admin-users-api.md)
- [Settings](admin-settings-api.md): settings reads and writes, connection
  checks, AI providers, and storage transitions
- [Catalog administration](admin-catalog-api.md): catalog listing, export and
  import, search status, metadata, markers, and match repair
- [Plugin catalog settings and provisioning](admin-plugin-catalog-api.md)
- [Tasks and jobs](admin-tasks-api.md)
- [Diagnostic reports](admin-diagnostics-api.md)
- [Recommendations](admin-recommendations-api.md)
- [Backups](backups-api.md)
- [TV channels](tv-api.md#administration): the switch, scheduled channels and
  their rules, collections, and the collections granted to a profile
- In the [API contract](architecture/api-contract.md):
  [policy documents](architecture/api-contract.md#administrator-policy-transport),
  [request servers, routes and moderation](architecture/api-contract.md#request-administration),
  [server collections](architecture/api-contract.md#administrator-collections-v2) and
  [home and library sections](architecture/api-contract.md#administrator-section-definitions)

## Wire conventions

These hold across the whole `/api/v2` admin surface and are not repeated per
operation:

- Identifiers are opaque strings, including node, account, profile, and media IDs.
  A decimal string ID must be canonical: `"7"` is valid, `"007"` and `"+7"` are not.
- Instants are RFC 3339 in UTC with millisecond precision.
- Errors are RFC 9457 problem documents. A well-formed request carrying an invalid
  domain value is `422 validation_failed` with an `errors[].location` naming the
  member; malformed JSON and unusable cursors are `400`.
- An out-of-range numeric query parameter is a validation problem rather than being
  silently clamped. Ranges quoted below are the accepted bounds.
- Collections answer `{items, page}` with an opaque `page.next_cursor` and
  `page.has_more`, rather than a bare JSON array or offset paging.
- Capability documents carry the common `state`, `allowed`, and `revision` members
  and support `If-None-Match`.

## Task schedules

`PUT /api/v2/admin/tasks/{key}/triggers` replaces the complete schedule using
`{"triggers":[...]}` and the captured `If-Match` validator. Saving an empty
array disables automatic runs; the task can still be run manually. Added,
edited, and removed triggers survive server restarts and upgrades, including
an explicitly empty schedule. Tasks marked `manual_only` reject nonempty arrays.

Startup persists defaults only when no schedule exists, using the same revision
guard as administrator edits. An edit saved while defaults are being resolved
takes precedence. Default providers are consulted only for unsaved schedules.
If startup cannot load or initialize a schedule, automatic runs for that task
remain idle and the server logs the error. Saving its triggers again or
restarting after storage recovers reloads scheduling. Other running server
processes reload schedule changes on restart.

Plugin tasks are the exception. Their default (the binding's trigger, else the
manifest's `scheduled_task.default_trigger`, else one run at startup) is never
persisted, so a saved schedule only ever means an administrator's edit, and a
task without one follows its current default. Every API server installs a
plugin task's saved schedule, or a changed default, at its next plugin task
sync, which runs every minute, without a restart. See
[execution and schedules](admin-tasks-api.md#execution-and-schedules) and
[plugin scheduled tasks](architecture/plugin-scheduled-tasks.md).

The existing schedule-revision migration retains trigger rows. Servers from
before that migration did not distinguish a new task from a cleared schedule,
so administrators must clear previously restored triggers again after upgrading
all instances. Saving Autoscan settings separately replaces the Autoscan poll
task's triggers with its configured poll interval.

## Branding assets

Uploadable images white-label the server: the sidebar wordmark, the square
mark (collapsed sidebar and installed PWA), the browser favicon, and the login
background. Each is stored in artwork storage (`artwork.storage_backend`: a
local directory, or the public S3 bucket when the backend is S3) and referenced
from a `server_settings` row, so uploads work without an S3 bucket.

| Route                                         | Auth   | Purpose                                                              |
| --------------------------------------------- | ------ | -------------------------------------------------------------------- |
| `POST /api/v2/admin/branding/assets/{kind}`   | admin  | Upload (multipart, field name `file`). Replaces whatever is stored.  |
| `DELETE /api/v2/admin/branding/assets/{kind}` | admin  | Clear the asset. `204`, and clearing an unset asset is not an error. |
| `GET /api/v2/branding/assets/{kind}`          | public | Serve the stored bytes. Content-addressed, so `immutable` cached.    |
| `GET /api/v2/theme/branding`                  | public | Current branding, including each asset URL (omitted when unset).     |

Public reads are deliberately unauthenticated: branding has to apply on the
login page, before anyone has a session.

`{kind}` is one of `wordmark`, `mark`, `favicon`, `login_bg`. The web client has a
single dark theme, so the former light-theme variants `wordmark_light` and
`mark_light` can no longer be uploaded; the public asset route still serves a
copy stored earlier. Uploads are
processed per kind — the numbers below are the contract the admin UI quotes back
to the operator, and they live in `internal/branding/assets.go`:

| Kind       | Accepts             | Max upload | Stored as                                                                                                     |
| ---------- | ------------------- | ---------- | ------------------------------------------------------------------------------------------------------------- |
| `wordmark` | PNG, JPEG, WebP     | 8 MB       | WebP, aspect preserved, capped at 640px wide. Narrower art is not enlarged.                                   |
| `mark`     | PNG, JPEG, WebP     | 8 MB       | WebP, center-cropped to a square, then forced to exactly 512×512 (smaller art is upscaled).                   |
| `favicon`  | PNG, WebP, ICO, SVG | 1 MB       | Byte-for-byte as uploaded, so `.ico` and `.svg` keep working in browsers that will not render a WebP favicon. |
| `login_bg` | PNG, JPEG, WebP     | 12 MB      | WebP, aspect preserved, capped at 2560px wide. Clients display it cover-cropped.                              |

There is one stored variant per kind, not a responsive set: the PWA manifest
advertises the single 512px mark at both 192×192 and 512×512, and native clients
read the same URLs as the web app. Recommend source art at or above the stored
size — anything larger is downscaled, anything smaller is either left small
(wordmark, login background) or upscaled (mark).

Failure modes: `422 validation_failed` for an unknown kind, a missing `file` field, or
a content type the kind does not accept; `413 payload_too_large` past the cap;
`503 dependency_unavailable` with `Retry-After: 30` when asset storage is not
configured.

Uploaded SVG favicons are admin-controlled but served from the app origin, so
every asset response carries `X-Content-Type-Options: nosniff` and a sandboxing
`Content-Security-Policy` — a directly-navigated SVG cannot run script in the
viewer's session.

## Card overlay images

Administrators upload images that card overlay badges draw: a logo beside a badge's
label, or an image that replaces the whole badge for one value. The library is
server-wide; profiles and the server default (`defaults.card_overlays`) name images
by `ref` in their `ui.card_overlays` document (see
[card-overlays.md](architecture/card-overlays.md)).

| Route                                       | Auth      | Purpose                                                                |
| ------------------------------------------- | --------- | ---------------------------------------------------------------------- |
| `GET /api/v2/admin/overlay-images`          | admin     | List uploaded images (`items`, `uploads_available`).                   |
| `POST /api/v2/admin/overlay-images`         | admin     | Upload (multipart, fields `file` and `name`). `201` with the image.    |
| `DELETE /api/v2/admin/overlay-images/{ref}` | admin     | Remove the image and delete its bytes. `204`; an unknown ref is `404`. |
| `GET /api/v2/overlay-images/{ref}`          | public    | Serve the stored WebP. Content-addressed, so `immutable` cached.       |
| `GET /api/v2/settings/overlay-config`       | signed in | Lists the library under `images`, with `image_uploads_available`.      |

`file` accepts PNG, JPEG or WebP up to 4 MiB. Silo sniffs the multipart `file`
part bytes, so CLI and scripting clients whose `file` part carries
`application/octet-stream` succeed when the bytes are a valid PNG, JPEG or WebP
(while unsupported formats such as GIF or SVG are refused). The server re-encodes it to WebP,
keeping transparency, scaled down to fit 600×300 and never enlarged; `width` and
`height` report the stored size. `ref` is the SHA-256 of the stored bytes plus
`.webp`, so uploading the same image again keeps one entry and takes the new
`name` (1 to 64 characters after trimming). The library holds at most 256 images.

The image row in `overlay_images` is what makes a ref current: the public read
answers `404` for a ref that was deleted, even while a client still has its bytes
cached. A document that names a missing image falls back to the badge's own
rendering. The bytes live under `overlay-images/` in the assets store, and the
`preserve_uploads` storage transition copies them.

Failure modes: `422 validation_failed` at `body.file` for a missing file, a
content type outside the list, or bytes that are not a readable image, and at
`body.name` for a missing or overlong name; `413 payload_too_large` past 4 MiB;
`409 conflict` when the library is full; `409 capability_not_configured` when
the server has no asset storage. Mutations are demo-restricted, and the
upload is `non_retryable`: a delayed retry can restore an image deleted in
between.

Image responses carry `X-Content-Type-Options: nosniff` and a sandboxing
`Content-Security-Policy`, like branding assets.

## Custom card overlays

Administrators and scoped integrations (`admin:overlays` API key scope) manage
server-defined custom card overlays under `/api/v2/admin/overlays` (see
[card-overlays.md](architecture/card-overlays.md#custom-overlays)):

| Route                                           | Auth  | Purpose                                                                                  |
| ----------------------------------------------- | ----- | ---------------------------------------------------------------------------------------- |
| `GET /api/v2/admin/overlays/capabilities`       | admin | Availability, limits, supported sources, label modes, and positions.                     |
| `GET /api/v2/admin/overlays`                    | admin | List custom overlays; optional `?managed_by=<tool>` filter.                              |
| `POST /api/v2/admin/overlays`                   | admin | Create a custom overlay (`201`, `Location`, strong `ETag`).                              |
| `GET /api/v2/admin/overlays/{slug}`             | admin | Read one custom overlay, its membership status, and strong `ETag`.                                    |
| `PUT /api/v2/admin/overlays/{slug}`             | admin | Idempotent declarative upsert by slug (`200`, strong `ETag`, optional `If-Match` / `If-None-Match`).  |
| `PATCH /api/v2/admin/overlays/{slug}`           | admin | Guarded partial update (requires `If-Match`; `428`/`412` on missing or stale tag).       |
| `DELETE /api/v2/admin/overlays/{slug}`          | admin | Guarded delete (requires `If-Match`; `204`).                                             |
| `GET /api/v2/admin/overlays/{slug}/items`       | admin | Cursor-paginated item assignments for `items` overlays.                                  |
| `PUT /api/v2/admin/overlays/{slug}/items`       | admin | Declarative diff-only replacement for `items` overlays (up to 20,000 entries, 4 MiB).    |
| `PATCH /api/v2/admin/overlays/{slug}/items`     | admin | Incremental upsert/remove batch for `items` overlays (up to 1,000 upsert and remove entries combined). |

Explicit item sync accepts `content_id`, `imdb_id`, `tvdb_id`, or `tmdb_id` +
`type` (`movie` or `series`). Ambiguous external IDs and missing titles are
reported in `unmatched_sample` without failing valid matches. All mutations are
demo-restricted.

## Server status and restarts

`GET /api/v2/admin/server/status` (`getAdminServerStatus`) reports this API
process's start time, its pending-restart state, dependency health for the
dashboard health strip, and the artwork storage lock. It requires an acting
administrator. Instants are UTC with millisecond precision. A server without the
status service answers `503`.

Some settings are only read at startup. `GET /api/v2/admin/settings/restart-keys`
lists them (see [admin settings](admin-settings-api.md)); this route reports
whether a change to one is pending.

| Field | Type | Meaning |
|---|---|---|
| `started_at` | instant | When this process started. |
| `restart_required` | bool | A restart-required change was saved. Latches true for the life of the process; a real restart clears it by starting a new process. |
| `restart_required_at` | instant | When the flag first latched. Omitted until then. |
| `restart_required_reason` | string | The reason of the **last** restart-required save only — later saves overwrite it. |
| `restart_required_reasons` | string[] | Every distinct reason since boot, first-seen order. Settings saves record one `setting:<key>` entry per restart-required key, so a client can scope a pending restart to the subsystem it belongs to. |
| `restart_mark_count` | int | Increments on every restart-required save. Because the boolean latches, this counter is the only signal that a **new** requirement arrived — the admin UI re-arms its dismissed restart banner on it. |
| `restart_requested`, `restart_requested_at` | bool, instant | An in-app restart was requested, and when. |
| `health` | object | Dependency health and recent log counts; see below. |
| `artwork_storage` | object | `backend` is the resolved artwork backend of this process (`local` or `s3`). `locked` is true once the assets storage identity has been recorded and its location can no longer change directly. `private_locked` is true when a configured private bucket is recorded at startup, even if empty, or when the assets location is locked. `status_known` is true only when the settings read succeeded; clients must treat `status_known: false` as an unknown lock state. |

The restart tracker is process-local and resets when that process restarts, so
in a cluster successive reads can describe different processes. The response
does not describe a durable job, acknowledge completion of a restart, or
establish cluster-wide restart state.

The `health` object, in an example trimmed to the fields it discusses:

```json
{
  "started_at": "2026-08-26T09:00:00.000Z",
  "restart_required": false,
  "health": {
    "postgres": { "configured": true, "ok": true, "latency_ms": 1.42 },
    "redis": { "configured": true, "ok": true, "latency_ms": 0.31 },
    "errors_24h": 4,
    "warnings_24h": 12
  }
}
```

Each component reports `configured` first: `false` means this deployment runs
without that service — a supported single-node shape for Redis — and `ok` and
`latency_ms` are then absent, so "not present" and "present but broken" do not
look the same on the strip. Latency is the round trip of one ping, in
milliseconds with two decimals, bounded by a 2s timeout: a wedged dependency is
reported as `ok: false` rather than holding the route open. An unhealthy
configured service is still a `200` response, and a failed settings read does
not hide the dependency health.

`errors_24h` / `warnings_24h` count `operational_logs` rows at those levels over
a rolling 24 hours, cached for 30s. A server with operational logging disabled
reports zeros and logs a warning; this route never fails over a secondary
number.

Version, uptime and node health are not repeated here. The client composes them
from [`GET /api/v2/admin/system/build`](#get-apiv2adminsystembuild),
`started_at` above, and `GET /api/v2/admin/nodes`.

## Playback node routing

Playback routing separates where media work executes from the process that is
the client-facing media origin. `GET /api/v2/admin/playback-routing/capabilities`
(`getAdminPlaybackRoutingCapabilities`) advertises the supported contract to an
acting administrator. Its lists are configuration choices, not evidence of
available worker capacity:

```json
{
  "revision": "…",
  "state": "available",
  "allowed": true,
  "features": ["playback_node_routing_v1"],
  "workloads": ["direct_play", "remux", "video_transcode"],
  "execution_preferences": ["prefer_worker", "prefer_transcode", "worker_only", "prefer_api", "api_only"],
  "egress_preferences": ["prefer_proxy", "proxy_only", "prefer_api", "api_only"]
}
```

The atomic [settings write](admin-settings-api.md#settings-writes) stores the
five primitive policies:

| Setting | Default |
|---|---|
| `playback.routing.direct_play_egress` | `prefer_proxy` |
| `playback.routing.remux_execution` | `prefer_transcode` |
| `playback.routing.remux_egress` | `prefer_proxy` |
| `playback.routing.video_transcode_execution` | `prefer_transcode` |
| `playback.routing.video_transcode_egress` | `prefer_proxy` |

`prefer_*` permits fallback; `*_only` is a hard boundary. An atomic update is
rejected when API-only execution is combined with proxy-only egress for remux
or video transcode, because no implemented transport can satisfy that shape.
The policy is read as one immutable snapshot for each playback start or replan.

A **worker** is either a proxy node or a transcode node; the selected route says
which kind executes the work. Progressive remux can run on a proxy, on the API
process, or on a transcode node that streams its output through a proxy. HLS
remux and video transcode can run on a transcode node (or the API process).
`prefer_transcode` ranks a legal transcode-node shape first, then another worker,
then the API without changing the delivery selected for the client. For video
transcode, `prefer_transcode` and `prefer_worker` currently choose the same kind
of worker because only transcode nodes can execute that workload. Egress is
selected independently, and a proxy used only for egress does not run FFmpeg.

Jellyfin-compatible clients select progressive or HLS transport through their
protocol request. Routing does not rewrite a Jellyfin client's requested
transport; progressive Jellyfin remux retains its existing proxy/API execution
path.

`GET /api/v2/admin/sessions/capabilities` advertises `node_routing: true`.
Rows from `GET /api/v2/admin/sessions` may then include
`routing_workload`, `routing_execution`, `routing_execution_node_id`,
`routing_execution_node_name`, `routing_egress`, `routing_egress_node_id`, and
`routing_egress_node_name`. Node fields are absent for the integrated API
process and for direct play's `none` executor.

`network_access_route: true` on the same capability response advertises
`routing_network_provider` on session rows. A nonempty value is the validated
network access provider identifier selected when preparing playback (for example,
`tailscale`); an empty string means the default network, and an absent field means
the session predates this telemetry. Default does not distinguish LAN, public URL,
or reverse proxy access. This records the prepared route, not a live measurement
of every media request or an inference from the client's IP address. Provider
display names come from `/api/v2/network-access/capabilities`.

`media_transport` on a session row is `direct` when the media of the session's
current plan travels over a direct connection between the device and the API host
(Silo Direct), and `regular` for every other path. It is unrelated to direct play.
The value is set when playback is planned and updated by each replan; it is not a
live check of the connection. The field is absent when unknown: for a session
planned before the server recorded `media_transport`, for one a server rebuilt
from its stream token alone, and for Jellyfin-protocol and Audiobookshelf
sessions. `media_transport: true` on the same capability response advertises the
field. For the devices that hold a direct path now, whether or not they are
playing, read [the peers list](direct-connections-api.md#peers-read).

`stream_location` on each admin session row reports `local` or `remote` using
the same trusted client-IP and provider-path classification as the bitrate
policy. Private, loopback, and link-local clients on the default path are local;
provider paths and public or unknown client addresses are remote. A client is
also unknown, and so remote, when its request came through a forwarder outside
`clientip.trusted_proxies`, or a trusted proxy's forwarding headers name no
usable client address: the resolved address is then the forwarder's own. The web
Activity panel shows this separately from the access-network badge.
`GET /api/v2/admin/sessions/capabilities` advertises `stream_location` for client
feature detection. The displayed location is fixed at playback negotiation,
even if a later media request arrives over another network path. A session's
[egress](#session-egress) counts under this location.

The web activity views show that network alongside the named execution and egress
nodes, and a "Silo Direct" badge in place of the network when `media_transport` is
`direct`. API egress is labeled "API server"; its reporting identity remains in the
tooltip. Native and Jellyfin-compatible playback both populate the route, including
session recovery.

`effective_play_method` is the server's whole-session classification:
`direct` (Direct Play), `remux` (copied audio and video in a streaming
container), `direct_stream` (copied video with converted audio), or `transcode`
(converted video). Unknown decisions omit the field, and the capability's
`effective_play_method_values` lists the vocabulary.
Per-stream Copy means no re-encoding; it does not promise byte-identical packets
after a permitted bitstream transformation.

`adaptation_reasons: true` on the capability response advertises an optional
`adaptation_reasons` list on session rows: why the route converts or
repackages the file instead of playing it as it is. The playback planner derives
the list from the facts it chose the route by and stores it with the live
session. The plan's own `decision_reason` can't stand in for it: that field names
only the last step that shaped the recipe, so a video the device can't decode
reports its quality step. The list follows the order of
`adaptation_reason_values`, video causes first:

| Value | Meaning |
| --- | --- |
| `video_codec_unsupported` | The device can't decode the video codec, profile, level or bit depth. |
| `video_capability_unconfirmed` | The client's capability evidence can't confirm it decodes the video. |
| `dynamic_range_unsupported` | The output can't show the source's HDR or Dolby Vision as it is (tone mapping or a Dolby Vision conversion). |
| `resolution_limit` | The source is taller than the device's maximum resolution. |
| `bandwidth_limit` | The client's bandwidth estimate can't carry the source. |
| `buffering` | Earlier buffering lowered the estimate: the player reported rebuffering during this play, or the server applied a limit learned from recent rebuffering on this device and connection. |
| `bandwidth_cap` | The viewer's Maximum bitrate setting (`playback.max_bitrate_kbps`, profile or device), sent as the request's cap, is below the source. |
| `server_bitrate_limit` | The user's access group Max local or remote stream bitrate binds, being lower than any request cap. |
| `quality_selected` | The viewer chose a quality below the source. |
| `subtitle_burn_in` | The selected subtitle is rendered into the video. |
| `direct_play_failed` | The client already tried the original file, or every copy route, and it failed; nothing else forced the change. |
| `audio_codec_unsupported` | The device, or the delivery it needs, can't carry the audio codec. |
| `audio_channels_unsupported` | The audio has more channels than the output allows. |
| `device_workaround` | A known device quirk needs the audio converted. |
| `audio_track_selection` | The selected audio track is not the one the original file plays. |
| `container_unsupported` | The device can't open the container, or offers no original-file delivery. |
| `subtitle_unsupported` | The selected subtitle can't be delivered with the original file. |

A video transcode lists audio reasons only when the audio alone couldn't have
been copied, because every encode also converts the audio. The field is absent
for Direct Play, for a session planned before the server recorded reasons, and
for Jellyfin-protocol sessions, whose route decision doesn't come from this
planner. Reasons survive a seek reanchor (they ride on the executable recipe)
and a rebuild after a restart (from the recovery card, or from the live row for
a session rebuilt from a stream token). Values are additive; clients ignore
values they don't know, and the server drops stored values it doesn't know.

`output_format: true` on the same capability response advertises optional
`output_container` and `output_protocol` fields on session rows. The serving
transport reports the container (`fmp4`, `mpegts`, or the source container for
Direct Play) separately from the protocol (`hls` or `http`). An older node can
omit both; clients then show the output as unknown rather than inferring it
from `play_method`, the source container, or the video codec.

`source_video_height: true` advertises an optional `source_video_height` on
session rows: the pixel height of the source's primary video track.
`source_video_resolution` names the file's size class, so a 3840x1600 file is
`2160p`, while a transcode's `target_resolution` names its output height
(`1600p`). A client compares the target height with `source_video_height` to
tell a full-resolution transcode from a downscale.

`silo_playback_routing_decisions_total` counts non-dry-run routing resolutions
with bounded `workload`, `execution`, `egress`, `outcome`, and `reason` labels
(see [observability](architecture/observability.md)). It never labels
observations with playback-session or node identity.

## `GET /api/v2/admin/nodes`

`listAdminNodes` lists every registered stream node — proxy and transcode alike —
with its configuration, last health result, and last stored hardware inventory.
It requires an acting administrator and does not probe, reload, or schedule work
on a node. An unavailable repository returns 503.

`200 OK` with `{items, page}`. Pages default to 50 entries and accept at most
200. A signed cursor binds the administrator, selected profile, and page size.
Ordering is by type, name, then opaque node ID as the unique tie-breaker. Each
page reads the configured inventory again, so it is not a snapshot: a
configuration change during paging can reorder later pages, and the list should
be restarted to see the updated order. The web reads successive pages under one
captured authority and polls health while the page is visible.

Node IDs are strings and metadata timestamps are UTC with millisecond precision.
The stored worker capability, drift-baseline, and resource documents keep the
worker's own wire format. A stored capability hash alone does not establish
freshness or worker protocol compatibility.

| Field | Type | Meaning |
|---|---|---|
| `config_etag` | string | Validator over the node's stored configuration, excluding health and capability samples. `PUT` and `DELETE` need it in `If-Match`; see [node configuration lifecycle](#node-configuration-lifecycle). |
| `id`, `name`, `type`, `url` | string, string, string, string | Identity. `type` is `proxy` or `transcode`. `url` is the backend address: what the API server dials for health checks, capability fetches, and dispatch, and what a proxy dials to reach a transcode node — a private/internal address is fine and keeps that traffic off the public network. |
| `public_url` | string | Client-facing base URL, when it differs from `url`. Stream and download URLs handed to players are built on it. Only meaningful on proxy nodes: clients never talk to transcode nodes. Omitted when unset, and clients then use `url`, which must be publicly reachable. |
| `enabled` | bool | Whether the node is eligible for new placement. Disabling also stops routine health sampling after pool reconciliation; existing streams continue. See [node configuration lifecycle](#node-configuration-lifecycle). |
| `healthy` | bool | Last stored health result, from whichever API server stored it. Each server places work by its own checks. |
| `drain_requested` | bool | An administrator asked this transcode node to drain: it stays listed and health-checked, but new work goes to other nodes while its sessions finish. See [node drain](#node-drain). Always `false` on a proxy. |
| `drain_state` | string | What the node reported on its last health check: `none`, `draining` (after a drain request or SIGTERM, while it finishes its work) or `drained` (nothing left; safe to stop). `none` for a proxy, a node that predates draining, and a node that did not answer. |
| `key_issued` | bool | A node key has been issued to this node. The key itself is shown only in the response that issues it. Neither a transcode node nor a proxy works without one. See [node keys](#node-keys). |
| `deployment_managed` | bool | The API servers' deployment configuration (`SILO_TRANSCODE_NODES`) lists this transcode node and supplies its key. Key issue and delete refuse it with `409 node_deployment_managed`. See [node keys](#node-keys). |
| `source_access` | string | How this transcode node reads source media: `local` through its own library mount at the API servers' paths, `core` over HTTP from the API servers. Omitted on a proxy. See [node source access](#node-source-access). |
| `path_mappings` | object[] | Where this transcode node reads library folders it mounts at other paths than the API servers: `server_path` and `node_path` pairs. Omitted when it has none, and on a proxy. See [node path mappings](#node-path-mappings). |
| `env_managed` | string[] | Fields the node declared from its environment, which the update refuses to change. See [node-declared configuration](#node-declared-configuration). |
| `active_jobs`, `egress_kbps` | int | Last health-reported load. `egress_kbps` is a rolling average and is currently non-zero for proxy nodes only. |
| `group` | string \| null | Co-location group. A group is only eligible while every enabled member is healthy. |
| `max_jobs`, `max_bandwidth_kbps` | int \| null | Capacity caps. `null` means unlimited. `max_jobs` limits streams and file downloads on a proxy and transcodes on a transcode node. `max_bandwidth_kbps` limits a proxy's egress, and a proxy with it set takes no file downloads, because a download's rate is unknown and cannot be reserved; it is stored for a transcode node but not enforced, because a transcode node's output leaves through a proxy or the API server. |
| `last_health_check` | RFC3339 string \| null | When the node's last health check was sent. The load and sample fields come from that check's answer. |
| `created_at` | RFC3339 string | When the node was registered. |
| `capabilities` | object | The node's last stored capability report — the same body `GET /hw-capabilities` returns on the node. Omitted until one has been stored. |
| `capabilities_hash` | string | Identity of that report, as computed by the node. Omitted with `capabilities`. |
| `advertised_capabilities_hash` | string | The hash the node named on its last health check. It differs from `capabilities_hash` while a refetch is outstanding or failing — the one case a recent `last_health_check` cannot rule out, since that check keeps succeeding while the refetch does not. Derived per sweep rather than stored, so it is **absent** until the first check after an API restart; **present and empty** when the node answered but named no hash at all, as a build predating capability reports does. Absent says nothing about the stored report; empty says the node is no longer confirming it. |
| `capabilities_refreshed_at` | RFC3339 string | When the report was fetched. This is the age of the *inventory*, not of the health check: an unchanged node keeps a report from hours ago. |
| `physical_gpu_keys` | string[] | Stable identities of the GPUs behind this node, derived from `capabilities` (see below). Omitted when the node reports no identifiable GPU. |
| `last_stats` | object | The node's most recent host resource sample — `{"system": …, "gpu": […]}` in the shape below. Omitted when the node reported none. |
| `hw_accel_override`, `hw_device_override` | string | This node's own acceleration policy (see below). Omitted when the node inherits the cluster-wide settings, which is the normal case. |
| `download_artifact_dir_override` | string | This node's own directory for prepared download files. Omitted when the node inherits `download.artifact_dir`, or, when that is blank, uses `download-artifacts` inside its transcode directory. |
| `download_artifact_max_bytes_override` | int64 | This node's own prepared-download budget in bytes; `0` means no budget. Omitted when the node uses `download.artifact_max_bytes`. |
| `capability_drift` | string | Human-readable note describing how the node's hardware got worse at the last capability refetch. Omitted when the last refetch found no regression (see below). |
| `capability_drift_baseline` | object | What that note is waiting on — `{"backends": ["nvenc"], "devices": [{"uuid": "GPU-8a7b…", "aliases": ["GPU-8a7b…", "0000:03:00.0", "/dev/dri/renderD128"]}]}`. Never present without `capability_drift`; absent with it only for a note written before this field existed (see below). Each device carries every stable name it answered to, so it is recognized if it returns renumbered; `uuid` is held apart because it is the only name that can prove a *different* card, a replacement in the same slot inheriting both the slot and the render path. Either key is omitted when empty. |
| `network_access` | object | The node's last report about the network access provider plugins running beside it, keyed by provider slug — `{"tailscale": {"state": "connected", "origin": "https://proxy-1.tail1234.ts.net", "hostname": "proxy-1.tail1234.ts.net", "updated_at": "…"}}`. `state` is one of `disconnected`, `awaiting_authorization`, `connecting`, `connected`, `error`; `origin`, `hostname` and `updated_at` are omitted when the provider did not report them. Written by the same health check that writes `last_stats`, so it comes from the same check as `last_health_check`, and a check that carries no report clears it. Omitted when the node reports no providers, which is always today: proxies run no provider, and clients never talk to transcode nodes. See [proxy origins by access path](#proxy-origins-by-access-path). |

### `GET /api/v2/admin/nodes/summary`

`listAdminNodeSummaries` pages the same nodes, in the same order and with the
same limits and cursor rules, as a monitoring view. Each item keeps `id`, `name`,
`type`, `enabled`, `healthy`, `active_jobs`, `group`, `max_jobs`,
`max_bandwidth_kbps`, `egress_kbps`, `last_health_check`, `created_at`,
`drain_requested` and `drain_state`. It leaves out every address (`url`,
`public_url`, `network_access`), configuration override, capability document and
the configuration tag. In place of the opaque `last_stats` it carries
`resources`: the node's last sample in the shape of
[`GET /api/v2/admin/system/resources`](#get-apiv2adminsystemresources)
(`sampled_at`, `system`, `gpu`, `attribution`), without mount paths, build
identity, download-storage measurements or the `path_mappings` report.
`resources` is absent when the node reported no sample. Scoped API keys read
nodes only through this operation.

### Acceleration overrides

`hw_accel_override` and `hw_device_override` override the cluster-wide
`playback.hw_accel` and `playback.hw_device` settings for one node.
`hw_accel_override` takes the same values as the cluster setting — `auto`,
`qsv`, `vaapi`, `nvenc`, `videotoolbox`, `none`. Absent means inherit; there
is no separate "inherit" value to set.

They exist for a heterogeneous deployment: one CPU-only node in a QSV cluster
sets `none` for itself instead of forcing every node onto the lowest common
denominator. A homogeneous deployment should leave both unset and configure
`playback.hw_accel` once.

Repointing a node's `url` to a different machine clears the identity-bound
state on that row — `capabilities`, `capabilities_hash`,
`capabilities_refreshed_at`, `last_stats`, `network_access`, and the drift note
with its baseline — because all of it describes the worker the old address
reached, and the pools are reloaded from the row immediately. The replacement
is treated as newly registered until its first health check and capability
fetch.

### Proxy origins by access path

A request reaches Silo on an *access path*: the default path (LAN, `public_url`,
a reverse proxy) or the overlay of a network access provider plugin, which
stamps the requests it forwards with a per-process ingress token. Stream and
download URLs that name a proxy node are built for the path the request came
in on:

- Default path: the proxy's `public_url` when set, otherwise its `url` — the
  behavior described under `public_url` above.
- Provider path (for example a tailnet client): none. A proxy runs no
  provider ([network access](architecture/network-access.md#proxy-nodes)), so
  it has no origin on an overlay, and every proxy is excluded from proxy egress
  for that request *before* a route is reserved. The existing fallbacks apply
  unchanged: an API-relative stream URL, and the API relaying the transcode
  node. A client on an overlay is never handed a LAN origin it cannot open.

Routing policies interact with this the way they interact with any pool
shortage. Under `prefer_proxy` a provider-path request falls back to API
egress; under `proxy_only` it fails with the existing
`route_capacity_unavailable` outcome. Downloads served through
`/downloads/{id}/file-proxy` and `/direct-download-proxy` follow the same rule:
on a provider path the file is served from the API server. The
Jellyfin-compatible playback redirects use the same accessor.

A node needs no matching: its key (`SILO_NODE_KEY`) names its row, and the
API serves a transcode node or proxy that row's overrides already applied in
its configuration document (`GET /api/internal/nodes/self/config`), at its
30-second poll and at once after an admin change to the row.

A node receives its row's overrides overlaid onto the cluster-wide playback
settings, so the override is what that node probes with, advertises in
`capabilities.resolved`, and falls back to when a start request names no
backend. The API dispatches remote transcodes with the node's
`hw_accel_override` in preference to its own cluster setting, so the request
agrees with what the node would have run anyway. Dispatch reads the override
column, not `capabilities.resolved`: a node inheriting `auto` is dispatched
`auto` so it resolves against live hardware at session start rather than
against a snapshot.

**A changed override applies without a restart, but not all at once.** An update
that actually moves either override asks the node to re-read its configuration
before the pools are reloaded, so the node adopts the new device before this
server begins dispatching the new backend. Without that ordering, changing both
at once — QSV on a render node to NVENC on a CUDA index, say — would pair the new
backend with the old device until the node's own poll caught up.

That reload is non-destructive: sessions already transcoding are untouched, and
an edit that leaves both overrides where they were makes no call at all. The
API also drops its own cached view of what the node can do, so the next session
is planned against the new backend's tone-map executors rather than the previous
one's. It is
also best effort — a node that is unreachable still applies the change on its
next config reload (within 60 seconds). When it does not confirm, the policy is
published anyway and a warning names the node: withholding it would leave a
stored override never reaching dispatch, since nothing else re-reads the column.
Until that node's poll catches up its backend comes from this server while its
device comes from its own configuration, so a start dispatched to it in that
window can pair the two wrongly and fail. Either way the node re-advertises
`capabilities.resolved` at its next capability snapshot (every 15 minutes). Two
things do wait for a restart: the hardware encoder warmup that ran at boot,
which stays primed for the old backend, and sessions already transcoding, which
keep the backend they started with. Restart the node when you want all four in
agreement immediately.

### Node-declared configuration

A node can declare part of its own row from its environment instead of an
administrator entering it. `stream_nodes.env_managed` (`env_managed` on the
node rows of `listAdminNodes` and the update response) names the fields the
node declared at its last start, using the update body's field names.
`updateAdminNode` refuses a change to any of them with `422 validation_failed`
and one `errors[]` entry per field at `body.<field>`, code
`managed_by_environment`. Restating a declared field's stored value passes, so
the editor's full-form save keeps working. Enabling, disabling, draining,
deleting and issuing a key are unaffected. `GET /admin/nodes/capabilities`
reports `env_declarations`. Writing `env_managed` alone is not a configuration
change: it moves neither the node's ETag nor the pool generation.

A node declares at startup and again every minute while it runs
(`nodedeclare`, `nodepool.Declare`). A transcode node's declaration puts back
a row or lock changed behind its back; a proxy's only lowers its caps and
locks nothing
([what a proxy key allows](architecture/proxy-nodes.md#what-a-proxy-key-allows)). An unset or blank variable
declares nothing and leaves that field to the administrator, so removing a
variable unlocks its field at the next start.
Values follow the update body: `0` for a cap is unlimited, `0` for the
download budget is no budget. A node checks each value before sending it and
refuses to start on a bad one, naming the variable.

| Field | Proxy | Transcode node |
|---|---|---|
| `name` | — (set by the administrator) | `SILO_NODE_NAME` |
| `url` | — (set by the administrator) | `SILO_NODE_URL` |
| `public_url` | — (set by the administrator) | — |
| `group` | — (set by the administrator) | `SILO_NODE_GROUP` |
| `max_jobs` | `SILO_NODE_MAX_STREAMS` | `SILO_NODE_MAX_TRANSCODES` |
| `max_bandwidth_kbps` | `SILO_NODE_MAX_BANDWIDTH_KBPS` | — |
| `source_access` | — | `SILO_NODE_SOURCE_ACCESS` |
| `hw_accel_override` | — | `SILO_NODE_HW_ACCEL` |
| `hw_device_override` | — | `SILO_NODE_HW_DEVICE` |
| `download_artifact_dir_override` | — | `SILO_NODE_DOWNLOAD_ARTIFACT_DIR` |
| `download_artifact_max_bytes_override` | — | `SILO_NODE_DOWNLOAD_ARTIFACT_MAX_BYTES` |

A proxy declares its two caps through the core
(`PUT /api/internal/nodes/self/registration`), signed with its node key. An
administrator creates its row and sets its URL, public URL and group; the
proxy never creates or finds a row by itself.
A transcode node declares through the core; see
[transcode nodes](architecture/transcode-nodes.md#registration). A transcode
node also enforces the values it acts on itself, its job cap, acceleration,
device, source access and prepared-download directory and budget, whatever
its row says; its group, name and URL are placement and identity on the main
server's side and hold only through the row. See
[what the node enforces](architecture/transcode-nodes.md#what-the-node-enforces).

The main server's migration adds the column that stores these declarations.
Where the release notes allow a
[rolling update](architecture/worker-http-protocol.md#upgrade-order), a
transcode node can still be updated first. Against an older main server without
the declaration route, a node that declares something logs a warning, starts on
its row as it is, and offers the declaration again every 30 seconds until the
main server takes it. If an older main server has the route but does not know a
variable or value the node declares, it refuses the declaration and the node
exits instead of starting. Add a newly supported variable or value only after
every API server is updated.

### `last_stats`

Written by the same 30-second health check that writes `active_jobs`, from the
answer to the check `last_health_check` records. That field is when the check
was sent, so the sample can be up to the check's five-second timeout newer than
it. It is the current
sample only: nothing here is a time series, and operators who want history
scrape the node's own `GET /metrics` (unauthenticated, on the node's listener,
same `streamapp_node_*` gauges, with disk series labeled by role rather than by
path). A sample larger than 32 KiB is dropped rather than stored — the health
verdict is what routes streams, and no honest sample comes close to that.

Cgroup correction alone is not always enough: a Docker container nested inside
an LXC container sees no limit on its own cgroup (the LXC's cap lives on an
ancestor cgroup outside its namespace), so `cpu_pct`, `cores`, `load1`, and the
memory fields below read as the bare-metal host's totals unless the deployment
bind-mounts lxcfs's virtualized `/proc` files in — see
[Node resource sampling](architecture/observability.md#node-resource-sampling).

`last_stats.path_mappings`, on a transcode node with path mappings and `local`
source access: `count`, how many mappings the node reads with; `missing`, the
positions in its `path_mappings` of the folders that were absent or did not answer
at its last look; `denied`, the positions of those it sees but may not read; and
`fingerprint`, which names the list the node checked. The node starts a look when
its last is 30 seconds old, but a look with folders that do not answer takes up
to five seconds for each, so the report can be older than the sample. Positions,
not paths, because the node's health route takes no credential. The server stores
the report only while it describes the node's current `path_mappings`, so it is
absent for a while after a change. A missing folder is usually a share the
node's host has not mounted; a denied one has file permissions the node's user
lacks or, on a Mac, a network volume nobody has allowed the node to read in System
Settings > Privacy & Security > Files & Folders.

`last_stats.system`:

| Field | Type | Meaning |
|---|---|---|
| `cpu_pct` | int | Aggregate busy percentage across all cores over the last sampling interval (5s), 0-100. Idle and iowait both count as not busy. Under a cgroup this is the container's own consumption against its own quota, not the host's. |
| `load1` | float | 1-minute load average. Unlike `cpu_pct` it also counts tasks blocked on storage, so a node stuck on I/O looks idle in one and busy in the other. Always host-wide: the kernel keeps no per-cgroup load average. |
| `cores` | int | CPUs this process may run on — the cgroup's CPU quota rounded up where one is set, otherwise every CPU the kernel reports. This is what `cpu_pct` is normalized against and what `load1` must be read relative to. |
| `mem_used_mb`, `mem_total_mb` | int | Memory. Under a cgroup with a concrete limit these are the cgroup's limit and working set (page cache excluded); otherwise both are the host's. The pair always comes from one domain — a container with no limit publishes a readable working set, and reporting that against host RAM would read as idle on a machine that is nearly out of memory. |
| `disks` | object[] | Sampled mounts, transcode scratch first, deduplicated by filesystem and capped at 8 — unmeasurable paths included, so the array never grows with the library count. The cap is on what is *probed*, not only on what is reported: each mount costs a `statfs` goroutine per interval that a dead network mount parks indefinitely. Roots past the cap are not sampled, and the number left out is logged (`component=nodemetrics`) rather than left to look like a clean bill of health. A second ceiling bounds probes outstanding at once across every path ever offered, so reconfiguring library roots while mounts are wedged cannot accumulate parked goroutines. |
| `net_rx_bps`, `net_tx_bps` | int | Aggregate throughput in **bits** per second, loopback excluded. In a container this is the container's own network namespace. |

Each entry in `disks`:

| Field | Type | Meaning |
|---|---|---|
| `path` | string | Where the mount is. Absent from a node's `last_stats`: the node reports it on its own `/status`, which needs a [signed request](architecture/worker-http-protocol.md#authentication), and the API host reports its own on `GET /admin/system/resources`, but a node's `/health` takes no credential and withholds it. Use `role`. |
| `role` | string | What the mount is for: `scratch`, or `library-N` positionally per media root. Assigned when the sample is built, so it names the same mount on `/health`, `/status`, `/admin/system/resources` and the `streamapp_node_disk_*` series, and it stays with the mount even when a probe cannot measure it. |
| `used_gb`, `total_gb` | float | Capacity in GiB. `used_gb` counts filesystem-reserved blocks, as `df` does. `total_gb` is the capacity usable by the node process — used plus still-available — so it reads lower than the device's nameplate size on a volume that reserves blocks for root, and `used_gb`/`total_gb` is the ratio `df` prints as Use%. |
| `stale` | bool | The numbers are real but carried over from an earlier pass because the current probe has not returned — the normal reading for a network mount whose server went away. Omitted when false. |
| `unavailable` | bool | The path has never been measured on this node (it does not exist here, or the first probe is still hanging). `used_gb`/`total_gb` are meaningless. Omitted when false. |
| `scratch` | bool | This is the node's transcode working directory. Set on at most one entry; a media root sharing that volume is deduplicated onto it. Omitted when false. |

`scratch` exists because this server does not know a node's transcode directory —
the node does. It is the one mount whose filling up breaks transcoding rather
than browsing, so the entry has to identify itself. Node selection reads it:
see "Scratch admission" below. It is also what labels the node's own
`streamapp_node_disk_*` series `scratch` instead of `library-N`.

`last_stats.build` is the build the node reported on that same health check,
in the shape of `GET /admin/system/build` (`display`, `revision`, `dirty`,
`build_number`, `built_at`, `available`). It is diagnostic only — the
dashboard uses it to flag a node whose `revision` differs from the server's
during a rollout — and is omitted on a node predating build reporting. Unlike
the resource fields it is present on a node that cannot be sampled, so a
`last_stats` object may carry `build` and nothing else.

`last_stats.artifacts` is the node's latest measurement of its prepared-download
directory: `measured_at`, `files` and `bytes` (finished files), `partial_files` and
`partial_bytes` (encodes in progress or left behind), `other_bytes`,
`fs_used_bytes` and `fs_total_bytes` for the filesystem, `fs_type`,
`shares_scratch`, `ephemeral`, and `stale` and `error` when the last measurement did
not finish. It carries no path, for the same reason as `disks`. The node measures at
most every five minutes, so this can be older than `last_health_check`. Omitted on a
node predating storage reporting. `GET /api/v2/admin/downloads/storage` presents it
with the server's own measurement.

`last_stats.active_jobs_by_kind` breaks the transcode node's `active_jobs` down
by kind, as an object naming every kind with its count, idle kinds as `0`:

| Kind | Job |
|---|---|
| `video_transcode` | Re-encodes the video stream (tone mapping and subtitle burn-in included), whatever happens to the audio. |
| `audio_transcode` | Copies the video stream, or has none, and re-encodes the audio: a remux with audio conversion, or a theme conversion. |
| `remux` | Copies every stream into a new container. |
| `trickplay` | Extracts trickplay thumbnails. |

A prepared download is classed by the same work: one that re-encodes video is a
`video_transcode`, because it competes with playback encodes for the same GPU.

It comes from the same health response as `active_jobs`. Both count new work
that holds a job-cap slot from the moment the node accepts it, so a start still
waiting for its first segment counts against the node. Their sums can differ
briefly while a job starts or stops. Node selection reads it: see "Job kind
balancing" below. Omitted on a node predating job kinds.

### Job kind balancing

The kinds cost very different amounts: a video encode holds a GPU encoder for
the length of a stream, while a remux that copies every stream costs a little
disk and network. Balancing the job total alone can leave one node's GPU
saturated with encodes while another runs only remuxes, so transcode selection
balances each kind on its own. Playback, trickplay and prepared-download
placements name the kind of job they start, and among eligible transcode nodes
the one with the fewest effective jobs **of that kind** wins. Effective means
the node's last reported count plus jobs this API server placed there since that
report. Nodes level on the kind are separated by their effective job total.
Playback placements then apply the shared-GPU tie-breaker; trickplay and
prepared-download reservations have none. The soft affinity that keeps a
playback session on its current node compares the kind's count: a session moves
only to a node with at least two fewer jobs of its kind.

The job total still decides `max_jobs`. Kind balancing changes which node
takes work, never how much work a node may take.

When any eligible candidate has no stored `active_jobs_by_kind`, that placement
uses the job total for every candidate. A node that cannot say must not look
idle next to nodes that can. That happens during a rolling upgrade from a build
that predates the field. A sample over the 32 KiB limit (the "node resource
sample too large to store" warning) is dropped except for
`active_jobs_by_kind`, so `last_stats` holds only that field until the sample
fits again, and balancing continues.

### Scratch admission

A transcode writes HLS segments to its node's scratch volume for the whole life
of the session, so admitting one onto a nearly full node produces a stream that
dies mid-playback — after the client has already committed to it. Transcode
selection therefore skips a node whose `scratch` entry reports **95% or more**
used, and prefers a node with headroom even when the full one carries fewer
jobs.

The exclusion is soft in two directions:

- If it would leave no eligible candidate at all, it is ignored and the ordinary
  selection stands. Degraded service beats no service, and 95% was
  not chosen to be a kill switch for a whole cluster.
- A node whose fill cannot be read is never excluded: no sample, no `scratch`
  entry (a node predating the flag), an unmeasurable path, or numbers the node
  itself marked `stale`. Taking capacity away on a fill we cannot read would be
  worse than the failure it prevents.

Each transition into pressure is logged once per node (`component=nodepool`,
"scratch volume nearly full"), not once per session start.

Apart from `active_jobs_by_kind` (see "Job kind balancing" above), nothing else
routes on `last_stats`, and the guard applies to playback and
local-egress transcode selection only — not to proxy selection, and not to the
non-streaming transcode reservations used by prepared downloads.

Each entry in `last_stats.gpu`:

| Field | Type | Meaning |
|---|---|---|
| `device` | string | The render node path (`/dev/dri/renderD128`), or `cuda:N` for an NVIDIA GPU with no readable DRM node. |
| `vendor` | string | `intel`, `nvidia` or `amd`. Omitted when sysfs names a vendor we do not recognize. |
| `sessions` | int | GPU workloads this node currently has pinned to the device. It comes from the playback device balancer, so it is exact for Silo's own work and blind to any other tenant's. With no `playback.hw_device` configured the workload is counted against the render device the transcode will actually open — the one auto-detection verified the backend on, or the first available render node when the backend was named explicitly and no detection walk ran. It goes uncounted only on a host with no render device at all. |
| `video_busy_pct`, `render_busy_pct` | int | Engine busy percentages over the sampling interval. |
| `total_busy_pct` | int | Whole-GPU utilization *including other tenants*. |
| `vram_used_mb`, `vram_total_mb` | int | GPU memory. |
| `source` | string | What produced the numbers: `fdinfo`, `nvidia-smi`, `fdinfo+nvidia-smi`, or `unavailable`. |

Every measurement field above is omitted when nothing measured it, and
availability is per field rather than per device: absent is not zero and must
not be rendered as an idle GPU. A card can answer for some columns and not
others — `nvidia-smi` prints `[N/A]` for an engine a GPU cannot report while
still giving real memory figures, and a device reached only through `nvidia-smi`
has no render-engine reading at all — so read each field's presence, not the
device's.

`source` is what tells an operator how far to trust the busy percentages that
are present. `fdinfo` is the unprivileged DRM baseline and covers **only this
node's own ffmpeg children** — a GPU shared with anything outside Silo reads as
less busy than it is. `nvidia-smi` is whole-GPU. `unavailable` means nothing
could measure the device this interval, so it carries no percentages at all.

A node reports these fields in its own `/health` and `/status`; the API stores
them opaquely and parses only what it routes on. No GPU field is one of those —
nothing in node selection reads `last_stats.gpu`. The one part that is read is
the `scratch` disk entry, described under "Scratch admission" above.

`last_stats` comes from `/health`, which takes no credential, so it carries no
filesystem paths — disk entries are named by `role`. GPU `device` values are
kept: a render node or a CUDA index is a fact about the hardware rather than
about this deployment, and the unauthenticated `/metrics` already labels its
per-GPU series with the same value.

Capability reports are refreshed by the background health sweep, not by this
read: a node advertises a `capabilities_hash` in its own health response, and
only a hash that differs from the stored one triggers a refetch. A node running
a build from before capability snapshots advertises no hash and therefore
carries none of the four fields above. A failed refetch keeps the previous
report rather than clearing it — a node that cannot be reached is not evidence
that its hardware changed. The refetch itself runs outside the sweep's own wait,
one at a time per node, so a slow capability probe cannot delay the health
cadence of the other nodes; a new report can therefore land shortly after the
check that noticed the change rather than with it.

An operator who cannot wait for the sweep — or whose node will never advertise a
changed hash because its probe results are cached for its process lifetime — uses
`POST /api/v2/admin/nodes/{id}/reprobe`, which stores the new report before it
answers.

### `capability_drift`

Set when a capability refetch shows the node's hardware got **worse** than the
report it replaced: a backend that used to pass its FFmpeg probe and now fails,
or a render device that is gone. It reads like
`verified hardware backends lost: qsv; render devices gone: /dev/dri/renderD128;
resolved backend qsv -> none`, and is capped at 512 characters.

It exists because that regression is otherwise only a log line, and the node
stays `healthy` throughout: a driver that stopped working silently turns a GPU
transcoder into a CPU one, which shows up to users as slow or failing playback
long before anyone reads a log.

Semantics worth knowing:

- Setting it is a comparison; clearing it is not. The note appears when a refetch
  loses something, and it records what it lost in `capability_drift_baseline`.
  Clearing requires that specific hardware back: every backend in the baseline
  verifying again, and every device in it answering to one of its recorded
  aliases. A refetch that finds nothing *newly* lost leaves the note alone,
  because a delta against an already-degraded report always finds nothing — a
  reboot moves `boot_id`, a reworded FFmpeg failure moves the probe reason, and
  either would otherwise erase a standing regression. Three cases make the
  baseline necessary rather than pedantic, and none of them are caught by
  looking at the current report alone: a GPU that disappeared completely leaves
  no candidate backend to fail; a multi-GPU node that lost one card keeps
  probing the survivor perfectly cleanly; and adding an unrelated GPU grows the
  inventory without repairing anything. Successive losses accumulate, so two
  cards going one at a time must both return.
- A note carried over from before the baseline existed has nothing recorded to
  wait for, and a clean report clears it.
- Only a backend that was *probed and failed* counts as lost. A backend simply
  absent from the report was not asked about — detection probes the backends the
  configured `hw_device` gives it candidates for — so repointing a node from a
  QSV render path to an NVENC index is not a regression. Hardware actually
  disappearing shows up in the device inventory, which is the host's own and
  owes nothing to the configuration: `render_devices` for cards with a DRM node,
  and `nvidia_gpu_uuids` for those without one, which is the ordinary shape of
  an NVENC container. A card that vanishes from either is a loss.
- A backend reported as `skipped` neither sets the note nor holds it open.
  Skipping means no probe ran because the node cannot open the backend's
  configured devices, which is a statement about access rather than about
  hardware — the GPU column reports that state separately.
- Only a loss is reported. Added hardware is not drift.
- A node's first stored report carries none — there is nothing to compare it
  against.
- It is written in the same statement as `capabilities` and `capabilities_hash`,
  so it always describes the report stored beside it.
- Nothing routes on it. Node selection reads `healthy`, capacity, capability
  eligibility, and the scratch guard above — never this field.

Refetches only happen when a node advertises a changed `capabilities_hash`, so a
node whose GPU broke while its process kept running may report nothing new: the
probe results are cached for its process lifetime. `POST
/api/v2/admin/nodes/{id}/reprobe` is what forces the question.

### `physical_gpu_keys`

One key per GPU in the stored report, deduplicated and sorted. From each render
device:

- the device's `gpu_uuid` when present (NVIDIA's permanent GPU identity, which
  follows the card between slots and hosts), otherwise
- `<boot_id>|<pci_address>`, because a PCI slot only means the same hardware
  within one boot of one kernel.

Plus every entry in `nvidia_gpu_uuids`, which is what covers a card with no
readable DRM node — the ordinary NVIDIA container, where NVENC works and
`render_device_details` is empty. A uuid is host-independent, so a card reported
both ways yields one key, and a container that sees only `/dev/nvidia*` and one
that also sees `/dev/dri` recognize the same physical GPU.

A device with neither identity contributes no key rather than a synthetic one,
and so does a slot on a host that reported no `boot_id`: `boot_id` detection is
best-effort, and an unscoped slot is not an identity, since every host with an
Intel iGPU has one at `0000:00:02.0`. Two nodes sharing a key are backed by the
same physical GPU — the case that makes per-node capacity accounting wrong, and
which no single node's report can express. The keys are derived from the stored report on every read, so they are
present as soon as a report is, including immediately after an API restart.

Caveats on what a key can prove:

- A key is only stable within one boot of the host it came from. `boot_id`
  changes on reboot, so a fallback key does too, and the same card looks like a
  different GPU until every node on that host has re-reported. An NVIDIA
  `gpu_uuid` has no such limit.
- Intel and AMD GPUs passed through to separate VMs cannot be correlated at
  all: each guest reports its own `boot_id` and its own PCI topology, so two
  guests on one card produce two unrelated keys. Sharing there is invisible to
  the server, and stays a matter for how the host is partitioned.

Node selection uses the same keys as a tie-breaker: among transcode nodes that
are otherwise level on effective job counts (see "Job kind balancing" above),
the one whose physical GPU group —
itself plus every pooled transcode node sharing a key with it — carries the
fewest jobs wins. It never overrides the job count itself or the soft affinity
that keeps a session on its current node, and it does not apply to proxy
selection, which is round-robin and does no GPU work.

## `POST /api/v2/admin/nodes`

`createAdminNode` registers a node. It requires an acting administrator, is
demo-restricted, and does not contact the worker. Body: `name`, `type` (`proxy` or `transcode`), `url`, and the
optional `public_url`, `group`, `max_jobs`, `max_bandwidth_kbps`,
`source_access` and `path_mappings`. A non-positive cap and an empty group mean
"unlimited" and "ungrouped"; an empty `public_url` means clients use `url`; an
omitted `source_access` means `local`, and a proxy accepts only `local` and no
path mappings (`422 validation_failed` otherwise).

`201 Created` with the created node and its `ETag`, in the same shape as one list
entry (with no capability fields yet: nothing has been fetched). The URL is the
node's natural key: a repeated create resolves to the existing node only when
its normalized configuration still matches the submitted fields, so it never
overwrites a competing administrator's node. `422 validation_failed` when a
required field is missing or `type` is not one of the two allowed values, and
`409` when a node with that URL already exists with a different configuration, or
when another transcode node already has the same address spelled differently
(`http://gpu`, `HTTP://GPU:80/`); see
[node configuration lifecycle](#node-configuration-lifecycle). The
node pools are reloaded afterwards.

## `PUT /api/v2/admin/nodes/{id}`

`updateAdminNode` updates a node's mutable fields. Every field is optional; an omitted field is
left unchanged. An empty-string `group` clears the group, and a non-positive
`max_jobs` or `max_bandwidth_kbps` clears that cap. The request needs the node's
`config_etag` in `If-Match`: `428` without one, `412` when it is stale. A new
`url` that belongs to another node gets `409`, and so does a transcode node's
new `url` that another transcode node already has under another spelling. See
[node configuration lifecycle](#node-configuration-lifecycle).

`public_url` follows the same convention as the overrides below: `null` or an
empty string clears it, sending clients back to `url`; an omitted field leaves
it alone.

`hw_accel_override` and `hw_device_override` are writable here. Either `null`
or an empty string clears one, restoring inheritance of the cluster-wide
setting; an omitted field leaves it alone. Clearing an override is a real
change with a real effect, so it is deliberately expressible rather than being
indistinguishable from omission.

`200 OK` with the updated node, `404 Not Found` for an unknown id,
`422 validation_failed` when `hw_accel_override` is not one of `auto`, `qsv`,
`vaapi`, `nvenc`, `videotoolbox`, `none` (matched case-insensitively and
stored lowercase, as `playback.hw_accel` is). The node pools are reloaded
afterwards, so remote dispatch honors a new override immediately; the target
node itself picks it up on its next config reload — see "Acceleration
overrides" above for what waits for a restart.

`download_artifact_dir_override` (an absolute path; `null` or empty restores the
inherited directory) and `download_artifact_max_bytes_override` (bytes, `0` for no
budget; `null` or `-1` restores `download.artifact_max_bytes`) are writable here too.
A new budget applies at the next storage maintenance pass. A new directory applies
when the node restarts; files in the old directory are not moved, so in-use files are
prepared again and cached ones are dropped. Silo does not delete the old directory or
its files, including the default `download-artifacts` directory inside the node's
transcode directory. Delete the old directory by hand after the node restarts on the
new one. See [prepared download storage](architecture/download-storage.md).

`source_access` (`local` or `core`) is writable here for a transcode node; a
proxy accepts only `local`, and anything else is `422 validation_failed`. See
[node source access](#node-source-access). `path_mappings` replaces the node's
list; an empty list or `null` removes it. See
[node path mappings](#node-path-mappings).

Capability fields are not writable here. They are owned by the health sweep,
because only the node can say what hardware it has.

### Node source access

A transcode node reads the source media of its jobs in one of two ways, its
`source_access`:

- `local` (the default): from its own library mount, which must show every
  file at the API servers' paths with the same size.
- `core`: over HTTP from the API servers. The node needs no library mount, and
  every byte it reads passes through the API servers, so they need the
  bandwidth for it. `silo_node_source_bytes_sent_total{node}` on each API
  server shows what each node reads.

The setting is stored configuration: a change advances the node's `config_etag`
and the pool generation, and the API server pushes `/admin/reload-config` to the
node. The node applies it to the jobs it starts afterwards; running jobs keep
their mode. `GET /api/v2/admin/nodes/capabilities` advertises
`source_access: true` when the server takes the field.
[Transcode nodes: core source access](architecture/transcode-nodes.md#core-source-access)
describes the design.

### Node path mappings

A transcode node with `local` source access can mount the library at other
paths than the API servers, such as a Mac that mounts the library's SMB share
under `/Volumes`. Its `path_mappings` list the folders it reads elsewhere:

```json
"path_mappings": [{"server_path": "/mnt/media", "node_path": "/Volumes/media"}]
```

For each job the node replaces the longest `server_path` that covers the
approved file's path with that mapping's `node_path`. A mapping covers its
folder and everything under it, so `/mnt/media` does not cover `/mnt/media2`;
a path no mapping covers is read as it is. Both paths must be absolute, not `/`,
and at most 1024 bytes, and may not contain the code points U+10FE80 to U+10FEFF,
which Silo reserves for file names that are not UTF-8 (a folder whose name holds
one can still lie below a mapping); a `server_path` may appear once, and a node
holds at most 32 mappings.
The server stores them trimmed and cleaned (`/Volumes/media/` is
`/Volumes/media`). They are ignored while the node reads through the API
servers, and like `source_access` they are stored configuration that applies to
jobs the node starts after a change. `GET /api/v2/admin/nodes/capabilities`
advertises `path_mappings: true` when the server takes the field.

A node whose mount does not show a job's file, or that may not read it, under a
mapping or not, refuses the job and it runs elsewhere. Its health reports the mapped
folders it cannot see or read, which `last_stats.path_mappings` carries (see
[`last_stats`](#last_stats)).

## `DELETE /api/v2/admin/nodes/{id}`

`deleteAdminNode` removes a node. `204 No Content`, or `404 Not Found` for an unknown id. The
node pools are reloaded afterwards. The node's credential is gone from the
answering server before the `204`, and from the other API servers and proxies
once `node_pool_changed` reaches them: nothing signs requests to the node or
accepts its calls, so its sessions stop serving viewers (relays answer them as
"node unavailable" and do not move them). The call sends the node nothing. Like PUT, it needs the node's `config_etag` in
`If-Match`: `428` without one, `412` when it is stale. A node with
`deployment_managed` returns `409 node_deployment_managed` after those checks:
the next API server start would create it again (see
[node keys](#node-keys)).

## Node configuration lifecycle

Create, update and delete require an acting administrator, are demo-restricted,
and store node configuration together with a durable pool generation. They do not
contact the worker, except for the reload an update asks for below.

`config_etag` on each listed node, and the `ETag` of a create or update response,
covers configuration and excludes health and capability samples. Capture it when
opening an edit or delete action. `PUT` and `DELETE` evaluate `If-Match` while
holding the stored row lock: an absent precondition returns 428, and a stale or
weak validator returns 412 with the current ETag. The shared header grammar and
If-Match-before-If-None-Match ordering apply. PUT returns 200 with its own
committed validator. Only an actual configuration change advances the validator
and the pool generation, so a no-change PUT with the current `If-Match` returns
200 with the same ETag. After a lost response, a retry using the original
`If-Match` returns 412 if the first request changed configuration (or another
write did). Re-read `config_etag` and compare stored configuration before
resubmitting; neither 200 with an unchanged ETag nor 412 identifies which request
wrote the state. DELETE returns 204 after the row deletion and durable pool
invalidation commit together. A later 404 does not prove which caller deleted
the node.

When a PUT changes the URL or an acceleration/device override, the server asks
that worker to re-read its configuration and drops its cached capabilities after
the commit, off the request; the response does not wait on or report the
worker's answer, and the reload creates no durable job.

Every API replica reconciles persisted node configuration on startup and on a
five-second cadence, retrying failed reads and recovering missed notifications.
Configuration changes and deletions advance the durable generation in the same
transaction. Reconciliation reapplies the current snapshot even when the
generation is unchanged, so a late notification cannot leave the pool stale
indefinitely. A response acknowledges stored configuration, not reconciliation
by every replica, worker policy reload, or session teardown. Workers keep their
own configuration watcher.

Setting only `enabled` to false removes the node from new placement and routine
health sweeps on each replica's next pool reconciliation. It does not contact
the worker, drain or reassign existing sessions, or revoke their stream authority;
existing streams keep serving. To take a transcode node out of service while
keeping its health and load current, [drain](#node-drain) it instead. Previously
stored `healthy`, `active_jobs`, `egress_kbps`, `last_stats` and
`last_health_check` remain the last observations, not current liveness or load.
A health check already in flight may still finish; an explicit administrator
check can also refresh the sample. Re-enabling restores eligibility and routine
sampling after reconciliation. [Force reload](#force-reload-nodes) is a separate,
disruptive command.

The administrator form, enable toggle, delete confirmation and setup node form
capture authority and never replay a request automatically. Edits and
confirmations keep their original validator across background list updates, and
inputs are disabled while a form save is pending. After a conflict or uncertain
result, the administrator reloads nodes and reopens the action; retained drafts
are not silently rebased onto another writer's configuration.

## `POST /api/v2/admin/nodes/{id}/check`

`checkAdminNode` runs one health check against a node immediately and persists
the result, for an admin who does not want to wait for the next 30-second sweep.
It requires an acting administrator, is demo-restricted, takes no body, and is
naturally idempotent.

The answer is a synchronous `200` observation: an unreachable or unhealthy node
is reported as `healthy: false` rather than as an error status. A missing node
is `404`, an invalid ID `422`, a server without node configuration `503`, and a
repository failure a private `500` problem.

| Field | Type | Meaning |
|---|---|---|
| `healthy` | bool | The node answered its health endpoint. |
| `active_jobs`, `egress_kbps` | int | What it reported. Zero when unhealthy. |
| `capabilities_hash` | string | The hash the node advertised on this check. Omitted when the node reports none. |
| `health_persisted` | bool | The call that stores the result returned successfully; that call may ignore a node whose URL changed during the request. `false` does not erase the live observation. It is not a revision receipt. |

The check also persists the node's resource sample, so `last_stats` on the list
response reflects this check immediately. The sample itself is not echoed here.

This is the node's *current* hash, not the stored one. A value here that
differs from the `capabilities_hash` in the list response means the background
sweep has a refetch pending; this route does not fetch capabilities itself.

## `POST /api/v2/admin/nodes/{id}/reprobe`

`reprobeAdminNode` tells one node to discard its cached hardware-probe verdicts
and re-verify against live hardware, then refetches and stores the resulting
inventory immediately. It requires an acting administrator, is demo-restricted,
and is non-retryable: inspect node state before repeating an uncertain command.

This is the answer to hardware that stopped working underneath a running node. A
node caches a **successful** probe for its whole process lifetime — re-verifying
per request would put FFmpeg execs on the playback path — so a GPU that has since
been removed, or whose driver was replaced with one that cannot encode, keeps
reporting `verified: true` until the node restarts. That is not visible in a
health check, because the node is healthy either way. Use it after installing or
downgrading a GPU driver, after changing which devices a node's container can
open, after replacing an FFmpeg build in place, and to confirm a
`capability_drift` note is still true.

The reverse needs no action: a **failed** GPU probe carries a 15-second negative
TTL and is retried on its own, so a repaired driver flips `verified` to `true`,
changes the node's `capabilities_hash`, and is refetched within one snapshot
interval. The exception is the tone-map matrix, which caches any non-empty
inventory for the process lifetime, so a node whose GPU was broken at start can
stay software-only for tone mapping until it is re-probed or restarted.

Body: none. Always `200 OK`; a node that refused or could not be reached is
reported in the body rather than as an HTTP error status, matching
`{id}/check` and `{id}/force-reload`. A missing node is `404`, an invalid ID
`422`, a server without node configuration `503`, and a repository failure a
private `500` problem.

| Field | Type | Meaning |
|---|---|---|
| `node_id`, `node_name` | string, string | The node this action ran against. `node_id` is an opaque decimal string. |
| `status` | string | `ok` or `error`. |
| `error` | string | A fixed summary saying the node refused or the re-probe could not be confirmed; the node's own error is not returned. Omitted on success. |
| `resolved` | string | The backend the node picked after re-probing. Omitted on failure. |
| `capability_hash` | string | The snapshot the node published. Compare it against `capabilities_hash` from the list response taken *before* the call to see whether anything changed. Omitted on failure. |
| `capabilities_refreshed` | bool | Whether this server also stored the node's new inventory before answering. |

`capabilities_refreshed: false` with `status: ok` means the node re-probed but
the stored row has not caught up yet — a refresh for that node was already
running, or this deployment has no health sweep. The next sweep stores it. A
failed refresh does not turn a successful probe into a failure.

A node whose probe could not complete answers `status: error` and **keeps its
previous capability report**: an unfinished probe is not evidence the hardware
changed, and publishing a partial one would announce a change that did not
happen. Nothing is stored in that case, so a failed re-probe never degrades what
the list shows.

A node that is **transcoding refuses**, also as `status: error`, and keeps its
report. Every hardware probe ends in a real encode on the GPU; a card at its
concurrent encoder-session limit fails that encode with an error nothing can
distinguish from a missing device, and the resulting `verified: false` would be
stored as a hardware regression for a GPU that is at that moment encoding.
[Drain](#node-drain) the node, wait for `drained`, then re-probe.

The call can take a while. The node is given the probe budget it advertises in
its own report (`probe_request_timeout_ms`, up to five minutes); a node that has
never been inventoried gets 150 seconds. The capability refetch that follows adds
up to two minutes. The connection's write deadline is extended to cover both, so
this route can legitimately outlive the API listener's ordinary 120-second
`WriteTimeout`; a client should allow for that rather than treating a long wait
as a hung request. This re-probes only — it does not reload configuration or tear
anything down.

Under the hood this is a [signed](architecture/worker-http-protocol.md#authentication) `POST
/admin/reprobe-capabilities` on the node's own listener, which both transcode
nodes and proxy nodes serve. That route is internal to the cluster and is not
part of any client contract.

## Node drain

`POST /api/v2/admin/nodes/{id}/drain` (`drainAdminNode`) and
`POST /api/v2/admin/nodes/{id}/resume` (`resumeAdminNode`) set and clear a
transcode node's drain request. Both require an acting administrator, reject
demo mode, take no body and are natural_idempotent: repeating converges on the
same request. A proxy node returns 409 (only transcode nodes drain), a missing
node 404, missing configuration 503, invalid IDs 422, and repository failures a
private 500 problem. The request is operational state, not configuration: it does not
advance `config_etag` or the pool generation.

The 200 body is `{node_id, drain_requested, drain_state, active_jobs}` with
`node_id` an opaque decimal string. This replica's pools change before the
response; the server publishes `node_pool_changed`, so the other replicas and the
node itself reread the row at once (and within five seconds and sixty seconds
respectively without the event). From then on new sessions, downloads,
trickplay, chapter thumbnails and subtitle-sync samples go to other nodes, while
sessions already on the node keep playing until they end. `drain_state` moves to
`draining` once the node has read the request and to `drained` when it has no
work left. Resume also resets `drain_state` to `none`, so the node takes new
work at once; a node that is draining on its own after SIGTERM (until its
sessions end or `SILO_NODE_DRAIN_TIMEOUT`, default ten minutes, passes) reports
`draining` again on its next check, and resume does not end that drain.
Changing a node's `url` also resets `drain_state`. Drained covers sessions and
jobs, not prepared downloads stored on the node, which are unavailable while it
is stopped.

`GET /api/v2/admin/nodes/capabilities` (`getAdminNodeCapabilities`) advertises
`drain: true`, and `summary: true` when `GET /api/v2/admin/nodes/summary` is
served. The web nodes page shows `Draining · N transcodes left` and then
`Drained · safe to stop` from these fields. See
[node drain](architecture/node-drain.md) for the protocol.

## Node keys

`POST /api/v2/admin/nodes/{id}/key` (`issueAdminNodeKey`) issues a transcode
node or a proxy its own key and returns it once: `201 {"node_key": "snk1_<id>_<random>"}`
with `Cache-Control: no-store`. The key is never returned again; the node row
only reports `key_issued`. Every call rotates: the previous key is gone from
this server's credential registry before the response, and from the other API
servers once `node_pool_changed` reaches them (within a minute without it).
A node keeps the key it was started with, so it needs a restart with the new
one. A transcode node's running streams fail until then, so drain it first. A disabled node can take a key. The operation requires an acting
administrator, rejects demo mode, takes no body and is non_retryable: after a
lost response, issue again rather than replaying. A missing node returns 404,
a server without the data cipher 503,
invalid IDs 422, and repository failures a private 500 problem. A node with
`deployment_managed` returns `409 node_deployment_managed`: its key comes from
the API servers' deployment configuration.

A proxy cannot start without its key (`SILO_NODE_KEY`), so issuing one is
part of setting a proxy up. No operation takes a key off a node again
(deleting the row and creating the node anew does). A proxy binary from
before proxies worked from their keys is reported unhealthy, with the reason
`node_key_unsupported` in the server log, and a proxy whose stored key the
server cannot decrypt (after a `SECRET_KEY` change) with `node_key_unreadable`
until it is issued a new key. Rotating a proxy's key ends the media URLs
clients hold for that proxy, and the proxy takes no placements until it is
restarted with the new key. See
[proxy keys](architecture/proxy-nodes.md#rotation).

The key is stored encrypted in `stream_nodes.node_key_ciphertext` (see
[secret encryption](architecture/secret-encryption.md)). It is a credential, not
configuration: issuing it advances neither `config_etag` nor the pool
generation. `GET /api/v2/admin/nodes/capabilities` advertises `node_keys: true`
when this server can issue keys. The node starts with this key and the API's
URL; see [transcode nodes](architecture/transcode-nodes.md).

API servers can instead create transcode nodes and their keys from
`SILO_TRANSCODE_NODES` or `SILO_TRANSCODE_NODES_FILE`
([declared nodes](architecture/transcode-nodes.md#declared-nodes)). Such a
node's row reports `deployment_managed: true`; `issueAdminNodeKey` and
`deleteAdminNode` (after its `If-Match` check) refuse it with
`409 node_deployment_managed` until an API server starts with a declaration
that no longer lists it. Its other fields stay editable. The capabilities
response advertises `deployment_nodes: true` when this server supports it.

## Pairing a Mac

Admin > Nodes > **Add Transcode**, with **Mac with Apple silicon** chosen, adds a Mac as a transcode node from a one-time
pairing: an administrator creates it, the Mac redeems it for a node and its key,
and the server checks the Mac's address, reads its capabilities, and enables the
node once they show VideoToolbox. `GET /api/v2/admin/nodes/capabilities`
advertises `mac_pairing: true` when this build carries the macOS node binary; it
is false on local and development builds. Every response that carries a
pairing, a node key or the binary sends `Cache-Control: no-store`. The design, including the address check and the
node's own pairing reads, is in
[transcode nodes: pairing a Mac](architecture/transcode-nodes.md#pairing-a-mac).

### `POST /api/v2/admin/node-pairings`

`createAdminNodePairing` creates a pairing. It requires an acting administrator,
is demo-restricted, and is non_retryable: after a lost response, create another;
the unused pairing expires. Body:

- `core_url` (required, up to 2048 characters): the address the Mac uses for
  this server, an `http` or `https` URL with a host and an optional path prefix.
  A trailing slash is dropped.
- `spki_sha256`: the `local_route.spki_sha256` pin from
  [`GET /api/v2/system/connections`](network-access-api.md#get-apiv2systemconnections),
  only when `core_url` reaches this server's API port directly. The Mac then
  talks to the server over TLS that must present that key, on `core_url`'s host
  and port whatever its scheme says (port 80 for an `http` URL that names none).
  Leave it out for a reverse proxy, which presents its own certificate.
- `pinned_url`: the address the server uses for the Mac, for a custom setup. The
  pairing's `address_mode` is then `pinned`, and the server checks only that URL.
  Without it the mode is `automatic`: the Mac reports its address, and the
  server checks it and follows it.
- `name` (required), `group` and `max_jobs`, as on
  [`POST /api/v2/admin/nodes`](#post-apiv2adminnodes).

`201 Created` with the pairing, in the shape `getAdminNodePairing` returns, and
two fields returned only here: `pairing_text`, one line (`silo-pair:v1:…`) that
carries the server address, the pairing ID, the binary digest, the pin and the
one-time secret, for the Silo Node app or `silo node install --pair -` on
standard input; and `command`, the Terminal command that downloads the node
binary, checks it against `binary_sha256`, and passes `pairing_text` to the
installer on standard input. The pairing can be redeemed and confirmed for an
hour.

`409 capability_not_configured` on a build without the macOS node binary.
`422 validation_failed` for a missing or over-long field, or a `core_url` with
another scheme, no host, user information, a query or a fragment.
`503 dependency_unavailable` when this server has no pairing service.

### `GET /api/v2/admin/node-pairings/{id}`

`getAdminNodePairing` reads a pairing for the dialog that watches it. It
requires an acting administrator. `{id}` is 32 lowercase hexadecimal characters
(`422 validation_failed` otherwise).

| Field | Meaning |
| --- | --- |
| `id` | The pairing's public ID. |
| `state` | `pending` until the Mac redeems it; `redeemed` while the server checks the Mac's address; `confirmed` once the node answered at that address, showed VideoToolbox and was enabled; `failed` after a failed check, while the pairing is still open and can confirm; `expired` or `revoked` once it closed unconfirmed. |
| `name`, `core_url` | As created. |
| `address_mode` | `automatic` or `pinned`. |
| `binary_sha256` | SHA-256 of the macOS node binary the pairing installs. |
| `expires_at` | An hour after creation. |
| `node_id` | The node the redeem created. Absent before the redeem. |
| `confirmed_at` | Absent until confirmed. |
| `failure` | Why the last check failed: `unreachable`, `not_this_node` (something else answered at the address), `address_taken` (another node has it), `address_not_allowed` (an automatic address outside the private ranges and Tailscale), `no_videotoolbox`, or `capabilities_unreadable`. |

`404 not_found` for an unknown pairing. Within a minute of expiring, an
unconfirmed pairing is deleted with its disabled node and reads `404` from then
on; a confirmed pairing stays.

### `DELETE /api/v2/admin/node-pairings/{id}`

`revokeAdminNodePairing` closes an unconfirmed pairing, so its command and
pairing text stop working, and deletes the disabled node it already created. It
requires an acting administrator, is demo-restricted and natural_idempotent.
`204 No Content` for any existing pairing: a closed one stays closed, and a
confirmed one is left as it is (remove its node with `deleteAdminNode`). `404`
for an unknown pairing.

### `POST /api/v2/node-pairings/{id}/redeem`

`redeemNodePairing` is `public`: the Mac's installer calls it with the pairing's
secret and no session. Body:

- `secret` (required): the one-time secret from the pairing text.
- `install_id` (required, 16 to 128 characters): a random ID the installer keeps
  for this install attempt.
- `port` (required, 1 to 65535): the port the node will listen on.
- `node_version` (optional, up to 256 characters).

`200 OK` with `{node_id, node_key}`; the key is returned only here. The first
redeem claims the pairing for its `install_id` and creates the node disabled, on
the placeholder URL `http://pairing-<id>.invalid:<port>`, with `source_access`
`core` and `hw_accel_override` `videotoolbox`. A retry with the same
`install_id` before confirmation returns the same node with a new key, and the
previous key stops working, so the operation is non_retryable: a client never
repeats it on its own, and running the installer again with the same
`install_id` is the recovery after a lost answer.

Failures are problem documents:

- `403 permission_denied`: a wrong secret, or a server running as a public demo.
  The tenth wrong secret revokes the pairing and deletes its node.
- `404 not_found`: no such pairing.
- `409 conflict`: another `install_id` redeemed the pairing first.
- `410 node_pairing_closed`: the pairing expired, was revoked, or is already
  confirmed.
- `422 validation_failed`: a missing or out-of-range field, or a malformed
  `{id}`.
- `429 rate_limited`: past the `node_pairing` budget, which the binary download
  shares: 20 requests a minute with bursts of 10 per client by default, set like
  the other endpoint budgets under
  [rate-limit configuration](#rate-limit-configuration).

### `GET /api/v2/node-pairings/{id}/binary`

`downloadNodePairingBinary` is `public`: the Terminal command's `curl` downloads
the macOS node binary with it. The pairing's ID is the only credential, since the
binary is the same for every server on a build and the command checks it against
the digest Admin showed. The required `sha256` query parameter must be the
pairing's `binary_sha256`, in either letter case. `200 OK` streams the binary as
`application/octet-stream` with `Content-Length` and `Last-Modified` until the
pairing expires or is revoked, whether or not it is confirmed.

Failures are problem documents:

- `404 not_found`: a malformed ID or digest; no such pairing; one that expired
  or was revoked; a digest other than the pairing's; a build without the macOS
  node binary or without a pairing service; or a server running as a public
  demo.
- `409 conflict`: this API server has another binary, because a replica on
  another build answered. Get a new command from Admin.
- `429 rate_limited`: past the `node_pairing` budget.
- `503 dependency_unavailable`: the binary could not be read.

## Force reload nodes

`POST /api/v2/admin/nodes/force-reload` (`forceReloadAdminNodes`) takes a snapshot
of the stored enabled-node list and requests each node in parallel. Results keep
that list order. An empty enabled list returns 200 with an empty results array.
`POST /api/v2/admin/nodes/{id}/force-reload` (`forceReloadAdminNode`) addresses one
stored node, including a disabled node. Both require an acting administrator, are
demo-restricted, take no body and are non-retryable. Invalid single IDs return
422, missing nodes 404, absent configuration 503, and repository failures a
private 500 problem.

Both return a synchronous 200 with per-node `node_id` (opaque decimal string),
`node_name`, and `status` `ok` or `error`. `ok` means the worker answered 200 or
204. A timeout, redirect, transport failure or other status yields a private
error summary; it may follow partial work. Nothing is retried automatically and
redirects are not followed. Each worker request has a ten-second timeout and
follows request cancellation; bulk results are neither atomic nor a durable job,
and nothing is rolled back.

Force reload can tear down active worker sessions. Lost responses and error
results must be reconciled before another explicit command; they are not proof
that no reload or teardown happened. The 200 is the workers' acknowledgement,
not a durable receipt proving session teardown.

## `GET /api/v2/admin/system/build`

`getAdminBuildInfo` reports the running binary's build identity: `display`,
`revision`, `dirty`, `vcs_time`, `build_number`, `built_at` and `available`. It
requires an acting administrator. Build metadata is diagnostic; clients detect
features through capability documents. `display` is the release version when
the build has one, from a release image (for example `0.24.0`) or a
`BUILD_VERSION` build flag, and the short revision otherwise, with `+dirty` for
a modified tree, or `unavailable`. `revision` carries the full commit, or is
empty when `display` is `unavailable`. Unknown build timestamps are omitted, and
present ones are UTC with millisecond precision. `build_number` is a numeric
counter. A node reports the same shape in `last_stats.build`.

## `GET /api/v2/admin/system/resources`

`getAdminSystemResources` reports the **API host's own** current resource
sample — the counterpart to the per-node `last_stats` above.

The API host is not a registered stream node, so without this route the one
machine an operator cannot see is the machine serving the request (and, in
integrated mode, doing the transcoding). Unlike a node, this host also samples
the configured library roots: it is the process that knows what the library is,
and its view of a media mount is the authoritative one.

It requires an acting administrator; a secondary profile does not acquire that
authority from being on an administrator account. It reads the immutable
snapshot the sampler already published and never probes a device, mount,
dependency, or worker itself, so it cannot hang whatever a mount or GPU query is
doing, and always answers `200`. In a cluster, successive requests can
describe different API hosts. Responses use the native API's default no-store
policy. A host nobody has asked for five minutes samples once a minute instead of
every five seconds. The first request after that waits for a new sample, usually
just over half a second and at most two. If none comes in time, it gets the old
one, with its `sampled_at` and `stale` as for any other sample.

| Field | Type | Meaning |
|---|---|---|
| `available` | bool | This host can be sampled. False on a non-Linux host, before the first sample lands, or when no sampler is running; `sampled_at` and `system` are then absent and `gpu` is an empty array. Clients must not read it as zero utilization. |
| `sampled_at` | instant | When the sample was taken, which gives its age. Omitted when there is none. On WSL2, NVIDIA readings come from a long-running `nvidia-smi` process, so they can be older than `sampled_at` by up to two sampling intervals (under 10 seconds at the normal five-second pace). |
| `stale` | bool | True when no sample exists or its age exceeds three sampling intervals. |
| `system` | object | Same shape as `last_stats.system` above. `system.disks` is an array, including when empty. |
| `gpu` | object[] | Same shape as `last_stats.gpu` above, and always an array. Missing GPU measurements are omitted, while a measured zero remains zero. |
| `attribution` | object | Where each reading comes from, plus process, cgroup and child-process detail (below). Omitted when the sampler reports none. |

Sampling is Linux-only: `available: false` on macOS or Windows is expected and
is not an error. History and alerting are Prometheus's job — the same numbers
are exposed as `streamapp_node_*` gauges on this process's dedicated opt-in `/metrics`
endpoint, with one deliberate difference: `/metrics` is unauthenticated, so its
disk series are labeled `mount="scratch"` / `mount="library-N"` and the library
paths themselves appear only here, behind admin auth. A scoped API key receives
the same document without disk `path` values.

`GET /api/v2/admin/system/resources/capabilities` advertises
`instance_attribution`, `process_resources`, `cgroup_resources`,
`sample_freshness`, and `process_cpu_percent`, with the common capability
`state`, `allowed`, `revision`, ETag and conditional request conventions. `state` is `not_configured` without a
sampler and `unsupported` on a non-Linux host. Support does not guarantee each
operating system source is readable.

The `attribution` object contains:

| Field | Meaning |
|---|---|
| `instance_id` | Random identifier for this sampler lifetime; identifies which process answered through a load balancer without exposing a hostname. |
| `sample_interval_seconds`, `sample_duration_seconds` | Sampling cadence and duration of the last completed pass. |
| `cpu`, `memory`, `load`, `network` | Scope, source and availability of each corresponding `system` reading. Scopes include `host`, `virtualized_host`, `cgroup`, and `network_namespace`. |
| `process` | Silo process RSS, virtual memory, CPU seconds, CPU percent (`cpu_pct`, below), threads, open FD count/limit, last-GC live Go heap, runtime memory reservation and goroutine count. Linux storage I/O byte counters include waited-for children. Unreadable values are omitted. |
| `cgroup_cpu` | Usage, capacity in cores, throttling, bandwidth periods and CPU pressure at the selected visible cgroup level. A tighter cpuset can set the reported capacity. |
| `cgroup_memory` | Raw charge, concrete limit, working set, swap, limit/OOM events and memory pressure. Usage and limit are read from the same visible level. |
| `children` | Bounded snapshot of live owned FFmpeg children. Reports partial/unavailable and truncated sampling explicitly. `cpu_seconds` can decrease when children exit; RSS can count shared pages more than once. `cpu_pct` is described below. |
| `disks` | Inode counts keyed by the disk role, with the matching disk's freshness. Omitted when there are none. |
| `dropped_disk_roots` | Number of configured roots beyond the bounded disk sampling set. |

`process.cpu_pct` and `children.cpu_pct` are the CPU the Silo process and its
live FFmpeg children used over the last sample window, on the same 0–100 scale
and against the same capacity as `system.cpu_pct`, so a monitor can chart them
beside it: the host's CPUs when nothing caps Silo, or the cgroup quota in
`cgroup_cpu` when one binds. Children are the processes whose name contains `ffmpeg` that Silo
started directly (transcodes, remuxes, media analysis, trickplay and chapter
thumbnails), not only playback; `ffprobe` runs are not counted. Each value is
rounded to 0.01. Omitted means the window was not
measured: the first two passes after start, a pass where `system.cpu_pct` or the
process's own counters were unavailable, a change in what `system.cpu_pct` is
measured against, the pass after any of those, and for children a truncated
pass and the one after it. A measured idle process reports `0`. `children.cpu_pct`
is a lower bound: a child's last partial window before it exits, a child that
starts and exits between two samples, the first window of a child that starts
while children are being listed, and the window in which a child could not be
read are not counted. The cumulative `silo_subprocess_cpu_seconds_total`
Prometheus counter, per workload, covers completed children. Proxy and transcode nodes
on a build with this field report it in their attribution in
`GET /api/v2/admin/nodes/summary`; a node on an older build leaves it out.

Cgroup `scope` is `leaf` or `ancestor`; an ancestor's counters include sibling
workloads. Limits outside the process's cgroup namespace cannot be observed.
Pressure values are percentages averaged over ten seconds. Missing counters
remain absent. Working set is raw charge minus inactive file pages; it is not
an exact OOM predictor. Process RSS, live Go heap, child RSS and cgroup charge
overlap and must not be added together or subtracted to infer exact native
allocations. Linux process I/O includes waited-for children and must not be
added to child I/O as if they were disjoint counters. The Go runtime memory field describes its reservation, not RSS.

Worker operational health/status responses carry the same attribution plus
`sampled_at`; the bounded `last_stats` snapshot preserves them for administrator
node views. A node answering health checks with a stopped sampler remains
visibly stale. Public operational responses contain disk roles, with paths
available only on authenticated status and administrator responses.

## `GET /api/v2/admin/system/hw-accel`

`getAdminHardwareAcceleration` reports GPU hardware and acceleration capability.
It requires an acting administrator and walks the hardware inventory
synchronously. With enabled, healthy transcode nodes registered it queries each
of them concurrently within their advertised or configured probe budgets; with
none, or when every node fails, it probes this host with the current playback
settings. The top-level fields are the first node that answered (or the local
probe), and `nodes` carries one entry per healthy node. This is a live
inventory, not a cluster capability union, snapshot or durable job. Local
detection keeps its own budget, so cancelling the request does not promise that
every probe subprocess stops.

`playback.hw_device` is one cluster-wide value, so the per-node inventories are
what an operator needs to see that a device path exists on every node before
pinning one.

A server without the inventory service answers `503`, which is distinct from an
inventory reporting unavailable hardware. Otherwise the answer is `200`: a node
that failed its probe is reported in `nodes` with a generic `error` rather than
dropped, so a hardware problem is visible instead of silent.

Top-level (and each node's own report):

| Field | Type | Meaning |
|---|---|---|
| `resolved` | string | The backend that would actually be used: `nvenc`, `qsv`, `vaapi`, `videotoolbox`, or `none`. An explicitly configured backend wins even when its probe failed — read `detected_backends` for why. |
| `render_devices` | string[] | Every accessible `/dev/dri/renderD*` path. Always an array, like `render_device_details`. |
| `render_device_details` | object[] | One entry per device (see below). |
| `intel_detected` | bool | An Intel GPU is present in the inventory. |
| `detected_backends` | object[] | One entry per backend that had candidate hardware, with the outcome of its FFmpeg verification (see below). |
| `boot_id` | string | The host's kernel boot identity (Linux only). Pairs with a device's `pci_address` to distinguish the same GPU from the same slot after a reboot. |
| `nvidia_gpu_uuids` | string[] | Every GPU `nvidia-smi` reports on this host, sorted. Independent of `render_device_details`, because a card is not always reachable through a DRM node — an NVIDIA container is routinely given `/dev/nvidia*` and the toolkit with no `/dev/dri` at all. Omitted where `nvidia-smi` is absent. |
| `host_gpus` | object[] | Every Intel, NVIDIA and AMD graphics card on this machine's PCI bus, including any Silo cannot use (see below). A container sees the bus of the machine it runs on, so this separates "no graphics card" from "Silo was not given the card". Omitted when none are found, on macOS, and where the runtime hides sysfs. |
| `capability_hash` | string | `sha256:<hex>` over this report's hardware identity and capability fields — not over `source`, `node_url`, `host_gpus`, the probe budget, or itself. Two reports of unchanged hardware hash identically regardless of probe order. |
| `source` | string | `local` for a probe of this host. |
| `node_url` | string | Set on a node's report: the configured address without credentials, query or fragment, or `[invalid URL]` when it does not parse. |
| `probe_request_timeout_ms` | int | The probe budget this host advertises, which bounds a re-probe. |
| `transformations`, `tone_map_capabilities` | object[] | What this host can execute, as advertised to the planner. |

`render_device_details` entries:

| Field | Type | Meaning |
|---|---|---|
| `path` | string | The `/dev/dri` path. Assigned by enumeration order, so it moves when hardware is added or removed. |
| `pci_address` | string | The device's PCI slot (e.g. `0000:03:00.0`), read from sysfs. Omitted when the device has no PCI identity. |
| `gpu_uuid` | string | NVIDIA's permanent GPU identity. Reported only for NVIDIA devices on hosts with `nvidia-smi` installed; omitted otherwise. |
| `description` | string | Short human label, e.g. `NVIDIA GPU (0x2204)`. |

`detected_backends` entries:

| Field | Type | Meaning |
|---|---|---|
| `backend` | string | `nvenc`, `qsv`, `vaapi`, or `videotoolbox`. |
| `verified` | bool | At least one candidate device passed a real single-frame encode, not just an FFmpeg build-flag listing. |
| `devices` | string[] | Every candidate considered for this backend. |
| `device` | string | The candidate whose probe passed. Empty for NVENC, which addresses its GPU through CUDA rather than a render node. |
| `reason` | string | Why verification failed, attributed per device when several were tried. |

`host_gpus` entries:

| Field | Type | Meaning |
|---|---|---|
| `vendor` | string | `intel`, `nvidia` or `amd`. |
| `pci_address` | string | The card's PCI slot (e.g. `0000:03:00.0`). |
| `access` | string | `available`: Silo can open the device, which says nothing about whether it works; read `detected_backends` for that. `not_shared`: the machine's driver is running, but Silo's container was not given the device. `no_permission`: the device is present, but Silo's account does not have permission to open it. `no_driver`: the machine has no video driver running for the card. NVIDIA cards are answered for together: when Silo can reach any of them, all are `available`. Treat an unknown value as unusable. |

Each entry in `nodes` carries `node_url` and `node_name` plus either that
node's `resolved`, `render_devices` and `render_device_details`, or an `error`
explaining why it could not be probed. The full report for one node — including
`detected_backends`, `boot_id` and `capability_hash` — is what
`GET /api/v2/admin/nodes` stores per node in `capabilities`.

## `GET /api/v2/admin/stream-telemetry/parity`

`getAdminStreamTelemetryParity` returns the cached global stream-telemetry view
beside bounded reads of the two legacy live-session projections, PostgreSQL
(`playback_sessions_sync`) and Redis (`node_sessions_redis`), plus the diff between
them. It requires an acting administrator.

Live TV segments and direct streams count toward playback egress. The legacy projections omit
Live TV sessions, so their IDs can appear in `telemetry_only` while telemetry
retains them.

It is a diagnostic: it compares and does not cut over. No admin read has been
repointed onto telemetry, and nothing here blocks, throttles or ends a
session. Design: [`docs/design/2026-08-17-stream-telemetry.md`](design/2026-08-17-stream-telemetry.md).

The view is served from a bounded-staleness cache with single-flight refresh, so
several admins polling this route pay at most one rebuild per TTL.

Stream telemetry runs by default, so this route reports on an unconfigured
server. An `enabled: false` body means this process was switched off with
`SILO_STREAM_TELEMETRY_ENABLED=false`, or that a bad core setting disabled it —
the startup log names the variable in that case.

### Response

A server without the comparison service answers `503 dependency_unavailable`.
Otherwise the answer is `200 OK`, and "nothing to compare" is expressed in the
body: `enabled: false` with a `reason` when telemetry is disabled on this
process, or `enabled: true` with a `reason` when the view has not been built
yet. An unbuilt view or an unavailable legacy source stays distinct from an empty
successful comparison, because an empty report would read as agreement.

| Field     | Type   | Meaning                                                                              |
| --------- | ------ | ------------------------------------------------------------------------------------ |
| `enabled` | bool   | Stream telemetry is running in this process.                                         |
| `reason`  | string | Present when there is nothing to compare (telemetry disabled, or no view built yet). |
| `view`    | object | State of the merged view the comparison was built from.                              |
| `sources` | array  | One report per legacy projection. Empty when `enabled` is false.                     |

`view`:

| Field                                 | Type             | Meaning                                                                                                                                                                                            |
| ------------------------------------- | ---------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `available`                           | bool             | A merged view exists.                                                                                                                                                                              |
| `built_at`                            | instant          | When it was built, UTC with millisecond precision. Omitted if never.                                                                                                                               |
| `age_ms`, `stale`                     | int, bool        | Age of the cached view, and whether it exceeded the TTL.                                                                                                                                           |
| `build_took_ms`                       | int              | Cost of the last rebuild.                                                                                                                                                                          |
| `refreshes`, `failures`, `last_error` | int, int, string | Cache counters since process start. `last_error` is a fixed summary when the last refresh failed.                                                                                                  |
| `complete`                            | bool             | No publisher was stale, degraded or truncated.                                                                                                                                                     |
| `incomplete_reasons`                  | string[]         | Why `complete` is false — e.g. `missing_publisher`, `publisher_truncated`, `decode_errors`, `truncated`.                                                                                           |
| `missing_publishers`                  | string[]         | Publisher ids present in the roster but with no usable snapshot.                                                                                                                                   |
| `clock_skew_suspected`                | bool             | A publisher stamped a time in the future. A clock running _behind_ is indistinguishable from a stalled publisher in one sample; compare `publishers` sequence across two reads to tell them apart. |
| `publishers`                          | string[]         | `<publisher-id>=<state>`, where state is `fresh`, `degraded`, `stale` or `departed`.                                                                                                               |
| `session_count`, `transfer_count`     | int              | Sizes of the merged view.                                                                                                                                                                          |

Each entry in `sources`:

| Field       | Type     | Meaning                                            |
| ----------- | -------- | -------------------------------------------------- |
| `source`    | string   | `playback_sessions_sync` or `node_sessions_redis`. |
| `available` | bool     | The projection could be read.                      |
| `error`     | string   | A fixed summary when it could not be read.         |
| `notes`     | string[] | Caveats that apply to this comparison, such as undecodable Redis records. |
| `report`    | object   | The diff, when available.                    |
| `legacy_scan_limit` | int | The cap on records read from the projection (60,000). |
| `legacy_may_be_truncated` | bool | The read may have missed records. PostgreSQL reaching the cap counts as uncertain; Redis uses its scan's own truncation signal. |

`report`:

| Field                                               | Type     | Meaning                                                                                                                          |
| --------------------------------------------------- | -------- | -------------------------------------------------------------------------------------------------------------------------------- |
| `telemetry_count`, `legacy_count`, `in_both`        | int      | Session counts on each side and their intersection.                                                                              |
| `agrees`                                            | bool     | Same session set, and no field both sides express disagrees. Read `fields_absent` before treating this as clearance to cut over. |
| `telemetry_only`, `legacy_only`                     | string[] | Session ids present on one side only, capped.                                                                                    |
| `telemetry_only_truncated`, `legacy_only_truncated` | int      | How many ids the cap dropped.                                                                                                    |
| `mismatches`                                        | object[] | Per-session field disagreements, capped.                                                                                         |
| `mismatches_truncated`                              | int      | How many the cap dropped.                                                                                                        |
| `fields_absent`                                     | object   | Per field, sessions both sides know where one side carries no value. A gap in a projection, not a disagreement.                  |

A single report samples three independently updated stores, so it is not a
cross-store snapshot: one-sided differences are normal and are not on their own
evidence of a defect. `agrees` ignores fields absent on one side, and it does
not establish completeness or authorize retiring a projection. Repeated
agreement over time is what the legacy-retirement project is gated on.

## `/api/v2/admin/dashboard/layout`

The admin dashboard is a widget grid each admin arranges for themselves. The
arrangement is stored per **account** (`users.id`), not per household profile,
so the same admin sees the same dashboard in every browser they log in from.

The server stores the document verbatim and validates only that the body is at
most 16 KiB and that `layout` is a JSON object. Widget ids, column spans and row
heights are the admin web client's vocabulary: it already sanitizes what it
loads — dropping widgets it does not know, clamping each axis to that widget's
range, and filling in the default height for an entry saved before row heights
existed — so a second copy of that schema on the server would only be another
place to update whenever a widget is added. That also means a layout written by
a newer build degrades gracefully on an older one instead of being rejected.

All three operations require an acting administrator. Saves are guarded: a save
needs the layout's current `ETag` (from the GET or the previous save's `204`) in
`If-Match`, so a stale tab's save is refused with `412` instead of replacing a
newer arrangement. `server_layouts` on the
[dashboard capabilities](#get-apiv2admindashboardcapabilities) stays `false`
until the layout lifecycle is accepted, although read, save and reset are
served.

The web client keeps a copy in `localStorage` for instant paint and offline use,
adopts the server document when it arrives, and — the first time it finds no
server document but does have a local one — uploads that local layout once.

### `GET /api/v2/admin/dashboard/layout`

`getAdminDashboardLayout` reads the layout saved for the acting administrator's
account, shared across that account's profiles. `200 OK`. Both fields are `null`
when this admin has never saved a layout; that is the normal first-load answer,
not an error, and the client keeps its local or default arrangement. The stored
layout is a client-owned JSON object: consumers sanitize widget names and spans,
and unknown fields and JSON number spelling are preserved.

| Field | Type | Meaning |
|---|---|---|
| `layout` | object \| null | The stored document, exactly as it was written. |
| `updated_at` | instant \| null | When it was last written. |

```json
{
  "layout": {
    "version": 1,
    "entries": [{ "id": "libraries", "span": 7, "rows": 4 }]
  },
  "updated_at": "2026-08-26T10:00:00.000Z"
}
```

The strong `ETag` binds the account, acting profile/access scope, stored layout
generation, canonical layout object and full stored timestamp. The read supports
`If-None-Match` and `304`. A server without layout storage answers `503`.

### `PUT /api/v2/admin/dashboard/layout`

`saveAdminDashboardLayout` stores `{"layout": {…}}`. It is demo-restricted and
non-retryable. The request needs the layout's current `ETag`, from the GET or the
previous save's `204`, in `If-Match`: `428` without one, `412` when it is stale or
weak, and `400` when the header list is malformed; `If-Match` is evaluated before
`If-None-Match`. Success is `204 No Content` with the `ETag` of that exact
committed write. The body is `400` when it is not valid JSON, `422
validation_failed` when `layout` is absent, `null` or not a JSON object, and
`413` past 16 KiB. A server without layout storage answers `503`, and a storage
failure a masked `500` whose outcome is uncertain.

A dashboard revision table keeps generations after reset. The save and reset
handlers lock the account before checking or changing layout and revision in one
transaction. The lock covers an absent layout too, so a reset cannot make an old
absent-layout validator current again.

The dashboard captures the original version, copied layout and authority before
edit, debounce and cleanup. One save is in flight at a time; only its
acknowledged ETag can advance pending edits, and background GET data never
rebases a draft. On a conflict, an uncertain response or a reset, further server
saves stop while local edits remain visible. **Reload server layout** discards
local edits and resumes from the returned version; edits made during that reload
prevent its late adoption. Retries and authentication replay stay disabled.

### `DELETE /api/v2/admin/dashboard/layout`

`resetAdminDashboardLayout` resets this admin to the default arrangement:
`204 No Content`, including when no layout is stored. It is demo-restricted. A
server without layout storage answers `503`; storage errors are masked. Reset
takes the same account lock and advances the generation, but it has no
precondition: it is `non_retryable`, because retrying a lost reset can delete a
save made in between.

The **Reset layout** action checks its rendered authority before changing local
state, drops its unsent debounced save, and queues the reset behind any save in
flight. It disables retries and authentication replay.

## `GET /api/v2/admin/dashboard/capabilities`

`getAdminDashboardCapabilities` is feature detection for the admin dashboard
surface, for an acting administrator. The flags describe this build; they do not
promise that a database or other runtime dependency is healthy. Per the API
contract rules a new
feature is detected rather than inferred from a server version, and every field
here is additive: a server that has this endpoint answers `true` for all of
them except `server_layouts`, and a server that predates the dashboard answers `404`. That is how a
client tells "this deployment is older than my build" from "the request failed".
`server_layouts` stays `false` until the layout lifecycle is accepted, even
though layout read, save and reset are served.

| Field | Meaning |
|---|---|
| `server_layouts` | `GET`/`PUT`/`DELETE /admin/dashboard/layout` store the widget arrangement per admin account. |
| `timeseries` | `GET /admin/stats/timeseries` serves sampled concurrent-stream and egress history. |
| `playback_activity` | `GET /admin/stats/playback-activity` serves the rolling playback activity aggregate. |
| `top_activity` | `GET /admin/stats/top-activity` serves the leaderboards. |
| `health` | `GET /admin/server/status` carries the additive `health` object. |
| `log_level_list` | `GET /admin/logs/app` accepts a multi-level filter. |
| `watch_providers` | `GET /admin/stats` carries the per-provider `watch_providers` array. |
| `downloads_stats` | `GET /admin/stats/downloads` serves the offline-download aggregate, and timeseries points carry the additive `download_egress_kbps` split. |
| `egress_totals` | `GET /admin/stats/timeseries` carries the window's additive `egress_bytes` and `download_egress_bytes` totals. |
| `egress_by_source` | `GET /admin/stats/timeseries` carries `egress_sources` and each point's `egress_by_source` split. |
| `streams_by_method` | `GET /admin/stats/timeseries` points carry the `streams_by_method` split. |
| `api_clients` | `GET /admin/stats/api-clients` and `GET /admin/stats/api-clients/{session_id}/endpoints` serve per-session API request counts. |

```json
{
  "revision": "…",
  "state": "available",
  "allowed": true,
  "server_layouts": false,
  "timeseries": true,
  "playback_activity": true,
  "top_activity": true,
  "health": true,
  "log_level_list": true,
  "watch_providers": true,
  "downloads_stats": true,
  "egress_totals": true,
  "egress_by_source": true,
  "streams_by_method": true,
  "api_clients": true
}
```

## Dashboard statistics

The dashboard uses these acting-administrator operations under `/api/v2/admin/stats`:

| Path | Operation ID | Query bounds |
| --- | --- | --- |
| `/timeseries` | `getAdminDashboardTimeseries` | `hours`: 1–744, default 24 |
| `/playback-activity` | `getAdminDashboardPlaybackActivity` | `hours`: 1–744, default 24 |
| `/top-activity` | `getAdminDashboardTopActivity` | `days`: 1–30, default 7; `limit`: 1–25, default 10 |
| `/downloads` | `getAdminDashboardDownloadsStats` | `limit`: 1–25, default 10 |
| `/api-clients` | `getAdminDashboardAPIClients` | `hours`: 1–720, default 24; `limit`: 1–25, default 10 |
| `/api-clients/{session_id}/endpoints` | `getAdminDashboardAPIClientEndpoints` | `hours`: 1–24, default 24 |

`GET /api/v2/admin/stats` (`getAdminDashboardStats`) and the first four accept
`refresh=true` to invalidate the provider cache before reading; the four ignore it
for scoped API keys, which read the shared cached aggregate. Out-of-range inputs
return a validation problem. Missing data services return 503. The web normalizes
its window before choosing a query cache key and retains its existing page-owned
refresh cadence.

The database clock determines windows and bucket boundaries; sampled gaps remain
gaps, and `oldest_sample_at: null` means no samples exist yet. Timestamps are UTC
with millisecond precision, and account IDs are opaque strings. Top activity
ranks household profiles, while download totals rank accounts and keep the
managed-device versus one-shot web distinction described below. These endpoints
report stored aggregates; they do not infer missing playback start telemetry or
promise instantaneous device state. The web discards responses decoded after the
selected profile authority changes.

## `GET /api/v2/admin/stats`

Library, user, and playback totals for the dashboard, plus one entry per watch
provider. Cached in-process for 15s and bypassed with `?refresh=true`. Without
PostgreSQL the provider falls back to the account count. These are aggregate
observations, not an atomic cluster snapshot.

| Field | Type | Meaning |
|---|---|---|
| `total_items`, `total_files`, `total_users` | int | Catalog and account totals. |
| `total_movies`, `total_movie_files`, `total_shows`, `total_show_files` | int | Per-kind catalog totals. |
| `advisory_titles` | int | Movies and series that carry an advisory age, which is what a profile's `max_advisory_age` limit acts on. Compare it with `total_movies` + `total_shows`. |
| `active_streams` | int | Playback sessions currently synced as live. |
| `total_storage_bytes` | int | Sum of every scanned media file's size. |
| `watch_providers` | object[] | One entry per watch provider, ordered by `provider`. Always an array, never null. |

`watch_providers` covers the union of the providers registered in the watchsync
registry — every provider is a plugin, so one appears as soon as its plugin
registers, with zeros — and any provider that has
rows in the watch-provider tables. The second half of that union keeps history
visible after a provider's plugin is uninstalled; such an entry carries
`"registered": false` and falls back to its key as the display name.

Each entry:

| Field | Type | Meaning |
|---|---|---|
| `provider` | string | Provider key: `simkl` or `mdblist` for the first-party plugins, otherwise `plugin:<installation id>:<capability id>`. |
| `display_name` | string | Human name from the registry, or the key when the provider is not registered. |
| `registered` | bool | False when the provider only exists in stored rows. |
| `scrobbling` | bool | The provider declares the scrobble-playback capability. |
| `exporting` | bool | The provider declares the export-watched capability. |
| `connected_profiles` | int | Profiles with a connection to this provider. |
| `enabled_profiles` | int | Connected profiles with at least one sync direction enabled. |
| `export_enabled_profiles`, `scrobble_enabled_profiles` | int | Connected profiles with that toggle on. |
| `last_sync_completed_at` | instant | When the newest completed sync run finished. Omitted when there is none. |
| `sync_runs_24h`, `sync_errors_24h` | int | Sync runs started in the last 24h, and how many of those failed. |
| `imported_watched_24h`, `imported_progress_24h`, `exported_watched_24h` | int | Rows moved by those runs. |
| `pending_exports`, `failed_exports` | int | Queued history exports by status, all-time. |
| `open_scrobbles` | int | Scrobble sessions whose play is still live (playing or paused). |
| `scrobbles_24h` | int | Scrobble sessions touched in the last 24h. |

```json
{
  "total_items": 4821,
  "total_files": 5310,
  "total_users": 6,
  "total_movies": 1980,
  "total_shows": 212,
  "active_streams": 3,
  "total_storage_bytes": 91234567890,
  "watch_providers": [
    {
      "provider": "mdblist",
      "display_name": "MDBList",
      "registered": true,
      "scrobbling": false,
      "exporting": false,
      "connected_profiles": 0,
      "enabled_profiles": 0,
      "export_enabled_profiles": 0,
      "scrobble_enabled_profiles": 0,
      "sync_runs_24h": 0,
      "sync_errors_24h": 0,
      "imported_watched_24h": 0,
      "imported_progress_24h": 0,
      "exported_watched_24h": 0,
      "pending_exports": 0,
      "failed_exports": 0,
      "open_scrobbles": 0,
      "scrobbles_24h": 0
    },
    {
      "provider": "simkl",
      "display_name": "Simkl",
      "registered": true,
      "scrobbling": true,
      "exporting": true,
      "connected_profiles": 2,
      "enabled_profiles": 2,
      "export_enabled_profiles": 2,
      "scrobble_enabled_profiles": 1,
      "last_sync_completed_at": "2026-03-01T12:00:00Z",
      "sync_runs_24h": 5,
      "sync_errors_24h": 0,
      "imported_watched_24h": 30,
      "imported_progress_24h": 4,
      "exported_watched_24h": 12,
      "pending_exports": 0,
      "failed_exports": 0,
      "open_scrobbles": 1,
      "scrobbles_24h": 9
    }
  ]
}
```

`watch_providers` replaced the Trakt-hardcoded `watch_provider_activity` object,
which was removed pre-lock; see the removals table in
[architecture/v1-scope.md](architecture/v1-scope.md).

## `GET /api/v2/admin/stats/timeseries`

Sampled history for the concurrent-streams and egress charts. Cached in-process
for 30s, dropped early on playback or admin activity, and bypassed with
`?refresh=true`.

| Parameter | Type | Meaning |
|---|---|---|
| `hours` | int | Window length. Default 24, accepted range 1..744 (31 days, the retention window). Out-of-range and non-numeric values are `422 validation_failed`. |
| `refresh` | bool | Bypass the cache for this read. |

Neither series can be reconstructed after the fact — live sessions leave no
per-minute trace once they end, and node egress is a rolling average that each
health check overwrites — so a sampler (`internal/dashmetrics`) writes them as
they happen, once a minute, into `dashboard_metric_samples`. Samples older than
31 days are deleted.

Reads bucket those minutes down so a response stays under ~750 points at any
window. `resolution_seconds` reports the bucket that was used — read it rather
than assuming the sampler's minute:

| Requested window | `resolution_seconds` |
|---|---|
| ≤ 2 hours | 60 |
| ≤ 48 hours | 300 |
| ≤ 336 hours (14 days) | 1800 |
| wider | 7200 |

A bucket wider than a minute reports the **peak** minute of each column, never
an average: these charts are read to answer "how bad did it get", and a mean
would erase exactly that. Stream counts and egress are maxed independently, so
a bucket's columns may come from different minutes within it.

`egress_bytes` and `download_egress_bytes` are the data served over the whole
window, integrated from every sampled minute rather than from `points` — summing
the peak-per-bucket points would count a one-minute spike as if it lasted the
whole bucket. Unsampled minutes contribute nothing and node egress is a rolling
average, so treat the totals as a close estimate, not byte-exact accounting.

Each minute holds up to two kinds of row. The `shared` row is the cluster-wide
snapshot: stream counts by play method, plus the egress reported by enabled,
healthy stream nodes. Every replica tries to write it and the first one to land
wins, so the values for a minute come from whichever replica got there first —
they differ only by sub-second timing. A `proc:<node_id>` row per API process
carries the viewer egress that process served, measured from stream telemetry;
without it a deployment with no stream nodes would chart zero egress forever.
Relay traffic is excluded, so bytes a proxy node passes through the API node are
not counted twice.

The per-node split lives in `dashboard_node_egress_samples`: one row per node
serving traffic, written in the same statement as the shared row and only by
the replica whose shared row won the minute, so the split and the total come
from one snapshot. It breaks down egress the shared row already holds, and it
is kept out of `dashboard_metric_samples` so a reader that sums that table,
including an older build during a rolling upgrade or after a rollback, never
counts node egress twice.

Stream counts in a point therefore come from the shared row, while `egress_kbps`
sums every source for a minute before the peak minute of the bucket is taken.
Precision is mixed by design: node egress is a 30-second rolling average and
process egress is an exact byte delta.

`egress_kbps` keeps its pre-split meaning — the total viewer egress across
every source — so a chart drawn from it alone stays truthful.
`download_egress_kbps` is the additive file-transfer subset of that total:
offline and direct downloads, ebook reads, and ABS file fetches, measured as
the actual bytes each API process wrote (including partial range-request
bodies). Node egress cannot be split and counts entirely outside the subset.
The sampler keeps the subset ≤ the total per minute, and each field takes its
own per-bucket peak, so neither can exceed the total and their difference is
never negative. But past the two-hour display resolution the two maxima are
preserved independently and may come from different minutes: subtracting them
does not yield any minute's playback rate. Chart the total and the download
subset as separate series rather than deriving a playback series. Samples
written before the split report `0` — read that as "not measured yet", not
"no downloads".

`egress_by_source` splits `egress_kbps` by the keys `egress_sources` lists,
read in the same database snapshot as the points:
`api` for every API process together and `node:<node_id>` for one stream node,
named from `stream_nodes` (a node deleted since is named `Removed node <id>`).
Unlike the other columns, the split is read from the minute whose
`egress_kbps` peaked in the bucket, so its values add up to no more than that
point's `egress_kbps`. The remainder is egress no source accounts for: minutes
sampled before per-node rows existed still carry their `api` entry, but their
node egress is unattributed. Nodes with no traffic in the bucket's peak minute
are absent from its split.

`egress_sources` lists every source with samples anywhere in the window, so it
also covers sources that never served at a bucket's peak minute. Each carries
`egress_bytes`, what it served over the whole window, integrated from every
sampled minute like the window's own `egress_bytes`. Rank sources by that, not
by summing the per-point split, which only sees peak minutes.

`direct`, `remux` and `transcode` each take their own per-bucket peak, like
`streams`, so past the one-minute resolution they may come from different
minutes and can add up to more than `streams`. `streams_by_method` is the
stackable form: the same three counts read from the minute whose `streams`
peaked in the bucket (the earliest such minute on a tie), so they add up to no
more than that point's `streams`. The remainder is sessions with any other
play method.

A bucket with no sample in it is absent from `points` rather than zero — a gap
(a restart, a stopped server) and an idle bucket are different facts. Stream
telemetry being disabled means no `proc:` rows, not an error.
`oldest_sample_at` is `null` until the first sample exists, which is how a
fresh install renders "collecting data" instead of an empty chart.

```json
{
  "resolution_seconds": 300,
  "from": "2026-08-25T12:00:00Z",
  "to": "2026-08-26T12:00:00Z",
  "oldest_sample_at": "2026-08-24T09:31:00Z",
  "egress_bytes": 412500000000,
  "download_egress_bytes": 37800000000,
  "egress_sources": [
    { "key": "api", "kind": "api", "name": "API server", "egress_bytes": 41300000000 },
    { "key": "node:4", "kind": "node", "node_id": "4", "name": "proxy-ams", "egress_bytes": 371200000000 }
  ],
  "points": [
    {
      "t": "2026-08-26T11:55:00Z",
      "streams": 3,
      "direct": 1,
      "remux": 0,
      "transcode": 2,
      "egress_kbps": 48211,
      "download_egress_kbps": 6100,
      "egress_by_source": { "api": 9211, "node:4": 39000 },
      "streams_by_method": { "direct": 1, "remux": 0, "transcode": 2 }
    }
  ]
}
```

## `GET /api/v2/admin/stats/playback-activity`

Bucketed playback starts split by play method, plus reliability scalars, for the
admin dashboard. Answers are cached in-process for 60s and dropped early when
the shared event bus reports playback or admin activity; `?refresh=true` drops the
cache before reading.

| Parameter | Type | Meaning |
|---|---|---|
| `hours` | int | Window length. Default 24, accepted range 1..744. Out-of-range and non-numeric values are `422 validation_failed`. |
| `refresh` | bool | Bypass the cache for this read. |

Buckets are hourly up to a 48-hour window and daily beyond it; `bucket_seconds`
is `3600` or `86400` accordingly. A bucket's `hour` field is its start instant
at either width — it keeps that name because it is the same fact, and
`bucket_seconds` already says how wide the bucket is.

Sessions come from `admin_playback_history` (which only gains a row when a
session finalizes) unioned with the live sessions table, so the current hour is
not under-counted. A live session cannot already be in history, so nothing is
counted twice. Live sessions with no recorded start — reconstructed after a
restart — are dated by their last update instead.

`from` and `to` are the queried window on the database clock — the clock the
bucket filter ran against. Clients should anchor their zero-fill grid on `to`
rather than their own clock: a browser a minute behind the server around a
boundary would otherwise discard the newest bucket.

`buckets` contains only buckets that saw a session; the client zero-fills the
window on the `bucket_seconds` grid so a quiet server draws empty columns rather
than a shorter chart. Everything in `reliability` is computed over the whole
requested window. `completion_rate` is
`completed_sessions / finalized_sessions`: live sessions are excluded from both
sides, because a session that is still playing has not failed to complete.

`profiles_active_24h` is a fixed rolling-24h figure that ignores `hours` — it
answers "who watched today" whatever window the chart beside it is showing. It
counts distinct (account, profile) pairs in
`user_watch_history` over a rolling 24 hours, excluding history that was
imported or synced from a watch provider (`import`, `trakt`, `simkl`,
`mdblist`), so it means "watched on this server". Marked-watched (`manual`)
rows are counted: they are on-server actions.

**Not reported:** time-to-first-frame and failed-start counts. Nothing records
a playback *start* event today, so both would have to be inferred from log
parsing. They need start-event capture in playback first, and are deliberately
absent rather than approximated.

```json
{
  "hours": 24,
  "bucket_seconds": 3600,
  "from": "2026-08-25T10:41:03Z",
  "to": "2026-08-26T10:41:03Z",
  "buckets": [{ "hour": "2026-08-26T10:00:00Z", "direct": 4, "remux": 1, "transcode": 2 }],
  "reliability": {
    "sessions_started": 42,
    "transcode_starts": 11,
    "finalized_sessions": 38,
    "completed_sessions": 27,
    "completion_rate": 0.7105,
    "unique_profiles": 9
  },
  "profiles_active_24h": 9
}
```

## `GET /api/v2/admin/stats/top-activity`

Most-watched titles and most-active profiles over a multi-day window. Cached
for 5 minutes — a seven-day ranking barely moves within minutes — with the same
`?refresh=true` escape hatch.

| Parameter | Type | Meaning |
|---|---|---|
| `days` | int | Window length. Default 7, accepted range 1..30. |
| `limit` | int | Rows per list. Default 10, accepted range 1..25. |
| `refresh` | bool | Bypass the cache for this read. |

`plays` on both lists counts completed `user_watch_history` rows with source
`playback` or `legacy` (the default for rows written without a source). Every
playback stop writes a row, completed only past the watched threshold or inside
the played file's end credits, so a
title watched in several sittings is one play and a title abandoned partway is
none; the time spent in those sittings still counts toward `total_seconds`.
Playback from Silo and Jellyfin clients both writes `playback` rows. Marking something watched is
not a play: `manual` rows from Silo clients and `jellycompat` rows from
Jellyfin clients are all marks, and marking a series writes one row per
episode, so both are excluded. Episodes are rolled up to their series, so a
season binge reads as one show and a title's `media_item_id` is a series
content id for TV.

`total_seconds` is **watched time**, summed from finalized playback sessions
(`admin_playback_history`) that *ended* inside the same window
— the same stop instant `watched_at` records, so plays and watch time see the
same sessions — not the runtime of what was played. Watch history records the media's full duration,
so summing that would report three hours for a movie someone abandoned after a
minute. An entry with no finalized session in the window reports `0`. Each
session contributes its measured watch time (`played_seconds`, below). A
session recorded before watch time was measured only knows where it ended
(`end_position_seconds`), so its end position is capped at its wall-clock length;
that estimate still counts pauses and seeks.

A profile lists under its current display name (`user_profiles.name`). The
leaderboard is cached for five minutes, so a rename can take that long to
show. A profile that no longer exists lists under the name on its most recent
`admin_playback_history` row with a nonempty profile name, and under its
profile id when it has no such row; so does every profile when
`userdb.backend=sqlite` keeps profiles outside Postgres. Ties are broken on a stable key
(`media_item_id`, or `user_id`/`profile_id`) so equal rows keep their order
between refreshes. No poster URLs are returned — the bar-list widgets do not need them, and it keeps
the query cheap.

Both lists are `[]` on a server with no history, never `null`.

```json
{
  "days": 7,
  "limit": 10,
  "titles": [
    {
      "media_item_id": "…",
      "title": "…",
      "media_type": "series",
      "plays": 18,
      "total_seconds": 54120
    }
  ],
  "profiles": [
    {
      "user_id": "3",
      "username": "quick",
      "profile_id": "p1",
      "profile_name": "Quick",
      "plays": 12,
      "total_seconds": 40100
    }
  ]
}
```

## `GET /api/v2/admin/stats/api-clients`

The login sessions with the most API requests in a window, for the dashboard's
**Busiest API clients** card. It leaves out what the session quota leaves out
(see [Session quota](auth-api.md#session-quota)): playback and media transfer
routes, admins, and requests made while impersonating. `requests` includes
requests a rate limit refused. The hidden `summarize_api_usage` task writes UTC
hourly summaries from the activity log every 15 minutes, so the newest requests
can be up to 15 minutes late, and keeps them for 30 days.

| Parameter | Type | Meaning |
|---|---|---|
| `hours` | int | Window in hours. The read starts at the beginning of the hour the window begins in, so a 1-hour window at 13:10 reads the 12:00 and 13:00 summaries. Default 24, accepted range 1..720. |
| `limit` | int | Sessions returned. Default 10, accepted range 1..25. |

| Field | Type | Meaning |
|---|---|---|
| `hours`, `from` | int, instant | The window: `from` is the first hour it reads. |
| `total_requests` | int | Requests of every session in the window, for each client's share. |
| `clients` | object[] | Sessions by requests, most first; `[]` when there are none. |

Each `clients` entry: `session_id`, `user_id`, `username`, `device_name` and
`device_platform` (from the login session), `user_agent` (the one the session
sent most in its latest hour), `requests`, `refused` (429 responses from any
rate limit), `peak_hour_requests`, `first_hour`, `last_hour`, and
`session_active` (false once the session was revoked, expired, or deleted).
`DELETE /api/v2/admin/users/{user_id}/login-sessions/{session_id}` signs one
session out without touching the account's other devices.

## `GET /api/v2/admin/stats/api-clients/{session_id}/endpoints`

The ten routes one session called most, each with `method`, `route` (the
matched route pattern), `requests` and `refused`. `hours` is 1..24, default 24:
it reads the activity log rows of that one session, so its window stays short.
A session with no summarized requests in the window is `404 not_found`.

## `GET /api/v2/admin/stats/downloads`

Offline-download aggregate for the dashboard's downloads widget. Cached
in-process for 60s, dropped early on admin activity from the shared event bus,
and bypassed with `?refresh=true`.

| Parameter | Type | Meaning |
|---|---|---|
| `limit` | int | Rows in `top_users`. Default 10, accepted range 1..25. Out-of-range and non-numeric values are `422 validation_failed`. |
| `refresh` | bool | Bypass the cache for this read. |

The aggregate reads the `downloads` table, which carries two lifecycles: a
**managed device entry** (a device keeps the item offline; `device_id` set) and
a **one-shot web download** (`device_id` null, pruned over time). "Active"
means a managed entry whose status is `queued`, `preparing`, `ready`,
`downloading`, or `completed` — anything that has not ended in failure,
cancellation, or revocation. The headline numbers and `top_users` count active
managed entries only; the 24-hour counters cover both lifecycles, so one-shot
web downloads show up there.

| Field | Type | Meaning |
|---|---|---|
| `users_with_downloads` | int | Distinct accounts (login accounts, not household profiles) with at least one active managed download. |
| `active_downloads` | int | Active managed entries. A series batch contributes one entry per episode. |
| `total_bytes` | int | Sum of `file_size` over completed managed entries — bytes sitting on devices as far as the server can know without devices reporting back. |
| `downloads_started_24h` | int | Rows created in the last 24 hours, both lifecycles. |
| `downloads_completed_24h` | int | Rows that reached `completed` in the last 24 hours, both lifecycles. |
| `limit` | int | The `top_users` size the response was built with. |
| `top_users` | object[] | Accounts ranked by active managed downloads; `[]` when nobody downloads, never `null`. |

Each `top_users` entry: `user_id`, `username`, `downloads` (active managed
entries), and `total_bytes` (completed managed entries only, like the headline).

A deployment with the downloads feature disabled answers all zeros rather than
an error — the table exists on every deployment.

```json
{
  "users_with_downloads": 2,
  "active_downloads": 14,
  "total_bytes": 52613349376,
  "downloads_started_24h": 3,
  "downloads_completed_24h": 2,
  "limit": 10,
  "top_users": [
    { "user_id": "3", "username": "quick", "downloads": 11, "total_bytes": 41234567890 },
    { "user_id": "5", "username": "kid", "downloads": 3, "total_bytes": 11378781486 }
  ]
}
```

## Application logs

`GET /api/v2/admin/logs/app` (`listAdminOperationalLogs`) returns a paginated
`items` collection for an acting administrator. `limit` defaults to 50 and
accepts 1–200. `level` accepts a comma-separated list, so one request can ask for
several levels at once (`?level=error,warn`); values are trimmed, lowercased and
de-duplicated, and the log-stream WebSocket parses it the same way. The other
filters are `component`, `node_id`,
`request_id`, `user_id`, `session_id`, `playback_session_id`, `q`, `from` and
`to`. Session fields distinguish login sessions from playback sessions. Time
bounds are inclusive; text search uses SQL `ILIKE`.

The repository fetches at most limit+1 entries ordered by descending
(timestamp, id). The response wraps the source cursor in a signature bound to the
acting account/profile/access scope, normalized filters and page size. The cursor
retains the source timestamp's full precision even though returned timestamps
use UTC milliseconds. This live traversal is not a snapshot and does not promise
coverage of entries committed later with older timestamps or retained after a
retention sweep.

Identifiers use decimal strings. `attrs` is the logging component's structured
JSON extension bag; the read keeps the collector's redaction. Database errors
remain private. The FFmpeg activity panel and recent
errors widget use the scoped reader. Their existing numeric UI model checks
safe-integer conversion and visibly rejects unrepresentable identifiers rather
than rounding them. The main log-viewer websocket, its cursor protocol and audit
logs remain separate.

## Administrator log stream handshake

`GET /api/v2/admin/logs/ws` (`connectAdminLogsSocket`) is a plain WebSocket path
with a documented handshake, like the realtime events and playback control
sockets. It is registered as a raw handshake in `openapi.json` through the
raw-operation registry rather than as a Huma operation.

`GET /api/v2/admin/logs/ws/capabilities` (`getAdminLogsSocketCapabilities`) reports whether
the handshake is served on this process, the protocol (`silo.admin-logs.v2`) and the stream
selections (`app`, `audit`). `POST /api/v2/admin/logs/ws-ticket` (`createAdminLogsSocketTicket`)
delegates the acting administrator's current access-token login session for one connection.
API keys and credentials without a bounded expiry cannot mint; a login whose effective role is
not administrator (a secondary profile on an administrator account, or a profile-less session
on a household with a PIN-protected or access-limited profile) is refused with 403. The
ticket is opaque, single-use, expires within 30 seconds and binds the account, login session,
role, profile proof and resolved access scope. The response carries `ticket`, `expires_in`,
`max_connection_seconds` (300) and `protocol`, is not cached, and minting is naturally
idempotent in effect: extra credentials are unused orphans that expire.

Connect to `/api/v2/admin/logs/ws` offering exactly `silo.admin-logs.v2` then
`silo.ticket.<ticket>`; the server echoes only the first. The query carries the stream
selection (`stream=app|audit`, required) and the same filters as `GET /admin/logs/app` and
`GET /admin/logs/audit` (`limit`, `cursor`, `level`, `component`, `node_id`, `q`, `method`,
`path_prefix`, `status_code`, `client_ip`, `request_id`, `user_id`, `session_id`,
`playback_session_id`, `from`, `to`); any Origin is accepted, since the ticket authorizes. A
`token` or `ticket` query, a request body, a missing protocol, an invalid stream or filter, or
a malformed upgrade is refused before the credential is consumed. After consumption the login session, account, profile
proof and administrator role are validated again before 101.

The connection ends at the earlier of five minutes or access-token expiry, and the handler
rechecks session, account, profile and administrator role every 15 seconds with a two-second
bound; a failed check or a demotion closes the socket, including once the household of a
profile-less session gains a PIN-protected or access-limited profile. Reconnect with a newly minted credential;
this is bounded revocation detection, not instantaneous. Without Redis the ticket is
process-local and requires affinity to the minting node.

The frames after the upgrade are one `snapshot` (`entries`, `next_cursor`)
from the matching list route, then buffered `append` frames newer than the snapshot, then live
`append` frames filtered by the same options and deduplicated by id, or an `error` frame
followed by close 1011 when a repository read fails. The hub buffers 64 messages per
connection and drops on overflow; the stream is a live tail, not a gap-free feed. Ping runs
every 20 seconds with a 30-second pong deadline.

The web logs page mints a ticket under
captured administrator authority for each connection, offers the protocol pair, never puts a
credential in the URL, and discards frames after the authority changes.

## Audit logs

`GET /api/v2/admin/logs/audit` returns an acting-administrator `items` collection,
with a default limit of 50 and maximum of 200. It accepts inclusive `from`/`to`,
uppercase-normalized `method`, integer `status_code`, `path_prefix` (SQL `LIKE`
pattern semantics), `client_ip`, `request_id`, `user_id`, `session_id` and
`playback_session_id` filters. Client IP accepts IPv4/IPv6 addresses or prefixes;
prefix host bits are kept because the query compares PostgreSQL inet values
for equality, rather than testing subnet containment.

The descending timestamp/ID source cursor is wrapped verbatim in a signed cursor
bound to acting account/profile/access, normalized filters and page size. Source
time precision is retained; response timestamps use UTC milliseconds and IDs use
decimal strings. `user_id` is the subject account; `impersonator_user_id` separately
identifies the impersonating account when recorded. The collector's redaction
applies. Domain detail filters are in
[account and permission audit details](#account-and-permission-audit-details). Audit `user_agent` is diagnostic text:
capture and persistence keep an owned prefix of at most 512 UTF-8 bytes, replacing
invalid UTF-8 runs and NUL bytes with U+FFFD. A valid rune crossing the prefix
boundary is omitted. Newly written rows carry the same metadata in history and
live updates; history also limits the database projection for older rows without
rewriting those rows. Request headers and authentication/device identity are
unaffected. Pagination is a live retained view,
without snapshot, late-commit or retention completeness guarantees.

The web logs page uses the scoped v2 HTTP readers for application and audit
history. Choosing **Browse log history** pauses the live stream and loads a fresh
first page, then **Older** and **Newer** follow the server-issued cursor chain.
It does not reuse the live snapshot's cursor, because appended messages may have
trimmed rows from the displayed live tail. Returning to live logs reconnects the
stream. Changing filters or administrator authority discards the history cursor
chain; failed history requests show a retry action. The HTTP helpers reject IDs
outside the numeric UI model's safe range. This browsing mode has the API's
live traversal and retention limits described above.

## Playback history

`GET /api/v2/admin/playback-history` (`listAdminPlaybackHistory`) is the finalized
playback log across every account and profile, newest ended first, for acting
administrators. It takes the filters
(`user_id`, `profile_id`, `media_item_id`, `completed` as `all`, `true` or `false`) and
pages with `limit` (default 50, maximum 200) plus an opaque `cursor` bound
to the operation, acting account and profile, filters and limit; `offset` is refused with
422. Each page is one consistent read ordered by `ended_at` then `session_id`; later pages
read the live log. Account and file identifiers are strings, instants are RFC 3339, and
`duration_seconds` is null when the media duration was never recorded. A deleted account
lists with an empty `username`; an item no longer in the catalog lists with an empty
`media_title` and `media_type`. `profile_name` is the profile's current display name, so
renaming a profile renames it on the attempts recorded before the rename, and `search`
matches the listed `profile_name` and the name recorded at playback, so an old name
still finds its plays. History keeps the name it recorded when it first stored the
attempt, even if the session resumes and ends again. For deleted profiles and
`userdb.backend=sqlite`, History shows that recorded name or the profile ID if the
name is missing.

Insights uses the same rule for individual problem sessions. People, title viewers and
refused starts show the current name when available, then the latest nonempty recorded
name, then the profile ID. Cached results can show the earlier name until the cache
refreshes. A missing database returns 503. The server masks storage errors as 500.

`ended_after` and `ended_before`
(RFC 3339 instants) bound the window: `ended_after` keeps attempts that ended at or
after it (inclusive), `ended_before` keeps attempts that ended strictly before it
(exclusive), so consecutive windows that share a bound list each attempt once. An
unparsable value is 422, and the cursor binds both like the other filters, so a cursor
from one window is refused under another. Each entry also carries `series_title`,
`season_number` and `episode_number`: for an episode attempt they come from the catalog
episode and its series (`series_title` is empty when the series left the catalog); for
anything else they are empty and null.

`end_position_seconds` is where the attempt ended, not how long it was watched: an
attempt resumed partway through ends past its resume point. `played_seconds` is the
measured watch time: media advanced through by normal playback, without pauses, seeks or
buffering. The playback session measures it from position samples
(`playback.WatchTime`): the start position once the start has prepared its stream, each
progress report, and the final position the stop carries. A position advance between two
samples counts as watched when it fits playback at up to twice normal speed plus a short
allowance for report jitter, and anything larger is a seek. Time after the last sample is
not counted, so a stop without a final position, such as an administrator stop the
player confirms, ends the measurement at the last progress report.

The measurement survives the session's live copy. The server holding the session saves
it with the session's lifecycle state when the session starts and on every live-session
sync (every 15 seconds, and once more at a graceful shutdown). A session rebuilt after a
restart or on another server carries on from the saved measurement, and so does a stop
recorded by a server that does not hold the session, which then measures the stop's own
final position. Such a stop can miss reports that arrived since the last save, so its
`played_seconds` may fall short by up to one sync interval; it is never credited time the
position does not account for. A session finalized more than once keeps the largest
measurement when the copies overlap in time (copies on several replicas), and adds them
when one began measuring after the other ended (a session rebuilt under the same id
after it was finalized). `measured` says whether the attempt has a measurement. With one,
`start_position_seconds` is the first position it saw (where the play began or resumed),
`paused_seconds` the time spent paused between samples, and `measured_since` and
`measured_until` the first and last sample behind it. Without one, which includes every
attempt recorded before measurement existed, `played_seconds` and those four fields are
null.

`client_ip` is the viewer's last address on the playback session, or null when none was
recorded. Rows written by earlier server versions hold the address of the request that
ended the attempt instead: the administrator's when an administrator stopped or
terminated it, and none when it expired.

`origin` is what the client said the play came from when it started: `tv` for a play
started from a TV channel, `library` otherwise. It is `library` for a start that named
none, for every Jellyfin-protocol and Audiobookshelf play, and for every row recorded
before the server kept it. The live session rows carry the same member. The server
records the label and checks nothing by it.

`device_id` and `device_platform` are the device the client declared when playback
started, as on the live session rows above; `client_name`, `client_version` and
`client_build` are the app the client reported, its version and that version's build
(an opaque identifier, never parsed or compared, and absent when unknown). `video_decision` and `audio_decision` are how each stream was
delivered on the transport the attempt ended on, with the live rows' values: `direct`,
`remux` (copied into a new container) or `transcode`. These describe the play, so the
first finalization that knows one records it and later ones never change it, even one
that did not get further. `end_reason` is why the attempt ended: `stopped` (the viewer's
client stopped it), `terminated` (an administrator stopped or terminated it, including a
stop the player carried out whose own stop reached the server first), `expired`
(the liveness reaper ended it after the client went quiet), `aborted` (the server
abandoned it) or `replaced` (a Jellyfin client switched play method or version, and
the play continues under a new session with its own row). Every end records a row, including a
stop, close or abort handled by a server that did not hold the session's live copy;
that row takes the start time, client and device from the shared live row when one is
left. The one exception is a Jellyfin session copy that never reported progress: it may
only have served media while another copy took the play's reports, so it leaves the row
to that copy and records nothing. A play whose media file left the catalog before the end
was recorded still gets its row, without the item and duration only the file gave. When
an attempt is finalized more than once (copies on several servers, a retried stop), the
end that stopped the session's lifecycle first sets the reason, and `lifecycle_seq` is
that end's sequence number on the sessions channel (null on rows recorded before
lifecycle numbers existed). `subtitle` is the subtitle the play's plan delivered when it
ended, in the live session rows' shape, or null when it showed none. Of several
finalizations, the one that ended latest decides it, even one that did not get further
into the play, and a subtitle change on its own never moves `ended_at`. When the lifecycle
sweep ends a play whose attempt is gone, it only knows the subtitle the play's live or
start row last synced, and counts it from that sync, so a subtitle a later finalization
recorded is kept. Every one of these fields is
null when unknown, which includes every attempt recorded before it existed; `end_reason`
is also null for a server teardown the client never recovered from (an encoder exit).

`GET /api/v2/admin/playback-history/capabilities` reports `available`, `ended_before`,
`watch_measurement`, `client_ip`, `device_identity`, `client_identity`, `client_build`,
`stream_decisions`, `end_reason`, `end_reason_values`, `lifecycle_seq`, `route_facts`,
`rich_filters`, `session_detail`, `series_filter` and `media_transport`, for feature
detection.

Additional optional query parameters filter `GET /api/v2/admin/playback-history` (and are
bound into the cursor alongside the original filters): `search`, `play_method`
(`all`, `direct`, `remux`, `transcode`), `device_platform`, `client_name`,
`source_video_codec`, `subtitle_burn_in` (`all`, `true`, `false`), `stream_location`
(`all`, `local`, `remote`), `media_transport` (`all`, `regular`, `direct`),
`adaptation_reason`, `library_id`, `series_id` (attempts of any
episode of the series), `started_after` and `started_before`. Each entry also carries delivered route facts captured on finalization
(`route_facts_recorded`, `target_video_codec`, `target_resolution`, `target_audio_codec`,
`target_audio_channels`, `output_container`, `output_protocol`, `target_bitrate_kbps`,
`transcode_hw_accel`, `tone_map_mode`, `adaptation_reasons`, `reporting_node`,
`stream_location`, `compat_origin`, `is_jellyfin_client`, `routing_execution`,
`routing_execution_node_id`, `routing_execution_node_name`, `routing_egress`,
`routing_egress_node_id`, `routing_egress_node_name`) plus joined source file metadata
(`source_video_codec`, `source_resolution`, `source_audio_codec`, `source_audio_channels`,
`source_container`, `source_bitrate_kbps`, `source_hdr`, `source_video_range_type`,
`library_id`, `library_name`). Pre-upgrade rows report `route_facts_recorded: false` and
null for unrecorded route columns.

`media_transport` on an entry is `direct` when the media of the attempt's last plan
traveled over Silo Direct, and `regular` for every other path. An attempt that switched
paths reports the last one. The field is absent when unknown: for attempts recorded
before the server stored it, and for Jellyfin-protocol and Audiobookshelf attempts. Such
an attempt matches only `media_transport=all`.

`GET /api/v2/admin/playback-history/{session_id}` (`getAdminPlaybackHistoryEntry`) reads
one finalized entry in the same shape, returning `404 not_found` when no row exists.

The administrator history page and the user detail watch-history tab read this route
under the authority captured when the query was created, keyed by an opaque authority
generation, and refuse a page whose account, server, profile or PIN authority changed while
it was in flight. The history page pages through results with `cursor` (25, 50 or 100
entries a page); a view that sets no `limit` asks for the 200-entry page ceiling.
History pages share the Insights read limit described under [Insights](#insights).

## Insights

The Monitor -> Insights endpoints sit under `admin:monitor:read` for acting administrators.
Each tab shares the time-window parameters `range` (`7d`, `30d`, `90d`, `1y`, `all`,
`custom`; default `30d`), optional local-date bounds `from_date` and `to_date`
(`YYYY-MM-DD`, required when `range=custom`), IANA `tz` (default `UTC`), and `refresh`
(ignored for scoped API keys). Out-of-range dates or unknown timezones answer
`422 validation_failed`. Where a read accepts `profile_id`, it also requires `user_id`:
profile ids such as `default` repeat across accounts, so `profile_id` alone answers `422`.
Insights reads and Playback History pages share one limit: each node runs at most three at a
time, further reads wait for a slot, and a read stops two minutes after it asks for one.

**Plays and sessions.** Every playback history row is one session. Insights groups a
profile's sessions of one item (a movie or an episode) into viewings: a session continues the
viewing in progress unless it is the first, starts more than 24 hours after every earlier
session ended, or starts after an earlier session completed (a completed session that a
Jellyfin method switch replaced hands its play to a session starting within five minutes). A
viewing is a **play** when it completed or adds up to at least 30 seconds of watch time. A play
takes its start time and library from its first session and its play method from its longest
session; watch time sums every session that started in the window. A session belongs to its
file's library, or, when the file is gone, to its title's library only if the title belongs to
exactly one; the `library_id` filter and the library leaderboard both use that rule. Fields
named `plays` count
plays; fields named `sessions` count history rows (coverage, Devices, and Bandwidth location
share are per session, because route facts and measurement are recorded per session). Counts
are computed from the rows as they stand, so a late or recovered finalization can change a past
window. The implementation and its edge cases are documented in
`internal/api/handlers/admin_insights_plays.go`.

- `GET /api/v2/admin/insights/capabilities` (`getAdminInsightsCapabilities`) advertises
  whether Insights and its long-term per-node egress archive are configured (`available`,
  `node_egress_daily`), the Titles reads (`titles`), the `profile_id` filter
  (`profile_filter`), the Library read (`library`), the breakdown fields listed below
  (`breakdowns`), app builds in those breakdowns and in the Problems reads (`client_build`),
  the AI usage read (`ai_usage`), the Problems read (`problems`), the paginated Problems
  read (`problems_page`), the [media transfers](#administrator-media-transfers) read
  with window and `at_playback_speed` filters (`downloads`), and the
  [live TV](tv-api.md#administration) insights and history (`live_tv`).
- `POST /api/v2/admin/insights/wrapped/invitation` (`updateAdminWrappedInvitation`) manages the separate annual Server Wrapped invitation when `getAdminInsightsCapabilities` sets `invitations` to true, requiring an acting administrator’s interactive own login session and verified primary `X-Profile-Id` (refusing API keys, impersonation, and granted-app sessions), with window, state, and eligibility rules documented in [Seasonal invitations](history-api.md#seasonal-invitations).
- `GET /api/v2/admin/insights/activity` (`getAdminInsightsActivity`) accepts optional
  `library_id`, `user_id` and `profile_id` filters and returns window totals (`plays`,
  `sessions`, completion and play-method counts over plays), auto-bucketed local-timezone
  series (`day`, `week`, or `month`), a 7×24 local-timezone viewing heatmap
  (`day_of_week` `0=Monday..6=Sunday`, `hour` `0..23`), server-wide peak concurrent streams
  unioned from `dashboard_metric_daily` and unarchived `dashboard_metric_samples`, and
  data-coverage boundaries (`oldest_history_at`, `oldest_measured_at`,
  `oldest_route_facts_at`, `oldest_metric_at`, `total_sessions`, `measured_sessions`,
  `route_facts_sessions`). Each bucket also counts `active_accounts` and `active_profiles`,
  the distinct accounts and profiles with a session that started in it, and `end_reasons`
  counts the window's sessions by end reason (`stopped`, `terminated`, `expired`, `aborted`,
  `replaced`; `unknown` for rows recorded before end reasons were).
- `GET /api/v2/admin/insights/people` (`getAdminInsightsPeople`) accepts optional
  `library_id`, `search`, `sort` (`watch_time`, `plays`, `direct_pct`, `completion_pct`,
  `last_seen`), `dir` (`asc`, `desc`), `limit` (1..100), and `offset`, returning account
  rollups with `total_watch_seconds`, nested household profiles, and live session indicators.
  An account or profile appears when it has any session in the window. Search matches the
  username, a profile's displayed name or its latest nonempty name recorded in playback
  history. If history has no nonempty name for a profile, search also matches its ID.
  A match returns the whole account with its profiles. `top_profiles` ranks
  up to 10 profiles across all accounts by plays, whatever the sort, search or page.
- `GET /api/v2/admin/insights/titles` (`getAdminInsightsTitles`) accepts optional
  `library_id`, `user_id`, `profile_id`, `sort` (`plays`, `watch_time`, `viewers`) and `limit`
  (1..50, default 10), and ranks movies, series (episodes roll up to their series) and
  libraries with at least one play; titles no longer in the catalog do not rank. `viewers`
  counts distinct profiles with a play. A library row counts plays by the library of each
  play's first session. `least_finished` lists up to `limit` movies and series with at least
  3 plays and at least one left unfinished, lowest completion rate first.
- `GET /api/v2/admin/insights/titles/{content_id}` (`getAdminInsightsTitle`) reads one movie or
  series with the same window and filters: totals, plays per bucket, the profiles with a play
  (most recent first, capped at 100, `viewers_truncated`), and a series' episodes with a play
  (capped at 500, `episodes_truncated`). An episode id answers `422`; an unknown id `404`.
  Title detail is not cached.
- `GET /api/v2/admin/insights/devices` (`getAdminInsightsDevices`) accepts optional
  `library_id`, `user_id`, `profile_id`, and `min_sessions` (default 5), returning, per
  session, the normalized `(client_name, device_platform)` × source video codec direct-play
  matrix (at most 200 client and platform pairs, the ones with the most sessions, since clients
  report their own names), canonical `adaptation_reasons` counts, hardware acceleration and HDR tone-mapping
  breakdowns, burn-in subtitle codecs, source vs delivered resolution classes
  (`source_resolutions`, `delivered_resolutions`, `resolution_changes`), and
  `top_transcoders`, up to 10 clients ranked by transcoded sessions whatever `min_sessions` is
  (the threshold applies to the matrix only). Resolution classes
  use the scanner's width-and-height buckets (`480p`, `720p`, `1080p`, `2160p`, `4320p`,
  `unknown`); a transcode target, stored as its exact output height, is classified with the
  source's aspect ratio, and transcodes recorded before route facts are `unknown`.
  `client_versions` lists up to 100 reported client versions with the most sessions, one row
  per `client_build` (sessions without a version are left out; `client_build` is absent when
  the client reported none and for sessions recorded before builds were kept). `protocol_buckets` splits each `bucket_unit` bucket's
  sessions between Silo's own clients and Jellyfin-protocol clients (the compatibility layer,
  or a client name carrying a known Jellyfin client token). `subtitles` and `audio` cover only
  sessions with route facts, since older rows cannot tell "none" from "not recorded":
  subtitled sessions with their languages, delivery (`embedded`, `sidecar`, `hls_rendition`,
  `burn_in`), forced and hearing-impaired counts; and the played audio track's language,
  audio handling (`direct`, `remux`, `transcode`) and delivered channel layout (`mono`,
  `stereo`, `surround`; the target's channels when the audio was converted, else the
  track's). Languages fold onto one code per language (`eng` and `en` are `en`).
- `GET /api/v2/admin/insights/bandwidth` (`getAdminInsightsBandwidth`) unions
  `dashboard_metric_daily` and `dashboard_node_egress_daily` with unarchived live minute
  samples across the requested UTC calendar date span (exact 7/30/90/365 UTC days for presets;
  without double-counting archived UTC days, so minute-sample pruning does not change
  historical totals or peaks) to report multi-year egress volume, API vs. node totals, peak
  throughput, per-node daily breakdown, and remote vs. local session share. Activity's
  `peak_streams` series uses the same UTC-day daily rollup union.
- `GET /api/v2/admin/insights/ai` (`getAdminInsightsAI`) reads `ai_usage_daily`: one row per
  UTC day, AI provider, model and feature, which every API replica adds to as provider
  requests are answered (`internal/ai/usage`). A request counts once per answered attempt, so
  a retried reply Silo could not use counts twice when the provider reported usage for it.
  Refusals do not count: a 4xx, or an error object or failed stream event inside a 200 that
  reports no usage. Tokens are what the provider reports: `input_tokens` includes
  `cached_input_tokens`, `output_tokens` includes reasoning, and a usable reply from a server
  that reports none still counts the request. Speech models report `audio_seconds` instead of
  tokens; a Gemini embedding response without `usageMetadata` counts zero tokens.
  `models[].provider_name` and `provider_type` come from the current provider registry
  (`chatgpt` for a connected ChatGPT plan) and are empty once a provider is removed.
  `tracking_since` is a UTC date: the earlier of the day the usage table was installed and
  the first recorded day; usage before it was not recorded.
- `GET /api/v2/admin/insights/library` (`getAdminInsightsLibrary`) accepts optional
  `library_id`, `user_id` and `profile_id` and reads the catalog against the window's plays.
  Titles are movies and series; a series is played when any of its episodes has a play.
  Coverage is per title: `libraries` (libraries with movies or series, most titles first) and
  `summary` count titles, titles played in the window, titles never started (no playback
  session at all, up to now, so a false start counts as started), and titles added in the
  window (`media_item_libraries.first_seen_at`; across libraries the earliest, so `summary`
  counts titles new to the server, while a library's own row counts titles first seen in that
  library, including one that reached it from another library during the window). A title in
  two libraries counts once in `summary` and is played in both when either file played; the
  account and profile filters narrow "played" and "started" to that person. `genres` (up to
  20; a title counts in each of its genres), `decades` (key is the decade's first year,
  oldest first) and `content_ratings` (up to 15) count plays, narrowed by the library of each
  play like the other reads. `time_to_first_play` buckets the titles added in the window by how
  long they waited for a first play (`day`, `week`, `month`, `later`, `not_yet`; `sessions`
  holds the title count), `summary.median_days_to_first_play` is the median wait over those
  with a play, and `recently_added_unplayed` lists up to 20 of the newest still waiting. The
  first play is looked up to now, so a window that ended in the past still reports a title
  first played after it as played, with its full wait, though it is not "played in the window".
- `GET /api/v2/admin/insights/problems` (`getAdminInsightsProblems`) classifies the window's
  closed sessions at read time, so a threshold change also applies to past sessions. A session
  counts once its history row has an end reason, and the window is the session's `started_at`.
  It accepts the shared window filters and `client_name`, `device_platform`, `device_model`
  (take a group row's `key`), `play_method` and `adaptation_reason` (match the plan that
  carries the evidence: the stalled plan for heavy buffering, the failed plan for a failed
  start, any plan otherwise), and `group_by` (`client` by default, `platform`, `device`,
  `play_method` or `adaptation_reason`). Filtering by play method or adaptation reason
  excludes refused starts from the entire report. Grouping by either counts a session under
  each group one of its plans belongs to and excludes refusals only from the group counts.
  The totals, refusal list and paginated report's timeline still include them.
  Each row in `playback_plan_outcomes` combines the server's route snapshots at start and
  replan with the app's reports for that session and plan. The server keeps one row per
  refused start in `playback_start_refusals` for 90 days. Each session starts, fails to start, ends before a picture, or has no data,
  first match wins:
  - Started: a plan reported a first frame, a verified summary recorded positive play
    time, or history measured play. Only first frame reports count toward `pictured_sessions`.
  - Failed start: no evidence of play, and either a plan failed or the player reported
    and the server aborted the session. A player can omit its failure classification.
  - Ended before picture: the player reported without evidence of play or failure.
    These sessions stay outside `totals.problems`.
  - No data: everything else. Sessions without player reports count toward coverage
    but never toward failed starts, even if history records an abort.

  A started session is heavy buffering when one of its plans, over its totals in the session,
  has at least 30 s played, at least one stall and at least 10 s stalled in total, and stalled
  for at least 10% of played plus stalled time. A Silo Web summary from a player that does not send the `stall_basis`
  diagnostic is counted as `unverified_web_sessions` and leaves its numbers out. Refused starts
  are `fault` (counted in `totals.problems`), `not_supported` (a route the client or file
  cannot take, counted beside it, with `not_supported_reasons` naming each reason and its
  clients) or `policy` (a limit or setting the admin chose, excluded from `totals.problems`); a reason
  the server does not list is a fault. A 4K transcode blocked by policy counts as
  `policy` even when its code is `no_alternate_version`. Refusals cover saved native
  start decisions. They exclude preflight errors, dependency outages returned as 503,
  and Jellyfin playback negotiation. The read excludes refusals older than 90 days
  even before cleanup runs. `totals.problems` is `failed_starts` +
  `heavy_buffering` + `refused_starts.fault`. `coverage.reports_since` is when the oldest stored
  plan row was created. The original read returns up to 200 groups, the newest 100 sessions
  and the newest 100 refusal groups.
- `GET /api/v2/admin/insights/problems/page` (`getAdminInsightsProblemsPage`) accepts the same
  window, filters and grouping as the original read. It adds independent pagination and kind
  filters, row totals and a `timeline` of nonempty dates in `tz`, oldest first. The
  Insights capability document advertises it as `problems_page`; servers without that
  member serve only the original read.
  Each day counts sessions by start date and refused attempts by refusal date. The timeline
  counts each attempt separately, even when the table combines several into one row.

  Each list has its own cursor. Omit a list's cursor to read its first page. When
  `has_more` is true, pass that list's `next_cursor` as its cursor parameter to advance.
  Keep the other lists' current request cursors unchanged. All three limits default to 50.

  | List | Cursor parameter | Response page | Limit | Maximum |
  | --- | --- | --- | --- | --- |
  | Groups | `groups_cursor` | `groups_page` | `groups_limit` | 200 |
  | Recent problems | `problems_cursor` | `problems_page` | `problems_limit` | 100 |
  | Refused starts | `refusals_cursor` | `refusals_page` | `refusals_limit` | 100 |

  Groups sort by session count descending, then group key ascending. Recent sessions
  sort by start time and session ID, both descending. Refusal groups sort by most recent
  attempt time and then highest attempt ID, both descending. These tiebreakers keep
  rows with equal counts or timestamps distinct when continuing a list.

  The web admin requests `include_total=true` to show the matching row range in each
  footer. This returns `groups_total`, `problems_total` and `refusals_total` along with
  `groups_before`, `problems_before` and `refusals_before`. Each `*_before` counts the
  matching rows up to and including the cursor boundary in the current read. It is zero
  on the first page. Adding the number of returned rows gives the last displayed row
  number even if earlier records expired. These counts are response metadata only.
  Omit `include_total` to leave out all six counts. Summary counts and the timeline
  always cover the report window.

  The response's `as_of` is the report cutoff. Each cursor carries that cutoff so later
  pages exclude newer session endings and refusal attempts. Cursors in one request must
  share a cutoff. Omit all three to start a new report. Late reports, corrections and
  retention can still change rows and counts. This read requires an IANA zone for `tz`
  and rejects the server-local alias `Local` with `422`, because PostgreSQL buckets its
  timeline. The original read still accepts `Local`.

  Cursors are bound to the caller, list, report filters, grouping, sort, list size and
  that list's kind filter. Changing a list's size or kind resets only that list.
  A malformed, tampered or mismatched cursor returns `400 invalid_cursor`.

  For a preset range without list or drill-down filters, the first page shares one cache
  entry across page sizes for the same scope and grouping. The original read has its own
  entry. Requests with a cursor bypass the cache.

  `problem_kind` accepts `failed_start`, `heavy_buffering`, `ended_before_picture` or
  `problems`. `refusal_kind` accepts `fault`, `not_supported` or `policy`.

  `problem_kind=problems` includes failed starts and heavy buffering together. It excludes
  sessions that ended before a picture. Server faults contribute to `totals.problems` and
  appear separately in `refusals`.

  Each kind filter affects only its own list and row count. The other lists, timeline,
  coverage and summary totals retain the full scope. Each refusal group counts starts with
  the same viewer, profile, title, reason, kind, client, platform and device model.

  Each session carries the `client_version` and `client_build` its client reported, and each
  refusal group those of its latest refused start, so one group can span app updates. Both
  are absent when unknown.

The dashboard's Top Titles and Most active profiles widgets read `getAdminInsightsTitles` and
`top_profiles`, so they count plays the same way as the Titles and People tabs. The older
`getAdminDashboardTopActivity` read still counts completed watch history rows.

## History imports

The administrative history-import surface uses `/api/v2/admin/history-import-sources`
for source configuration and `/api/v2/admin/history-imports` for mappings, credentials,
and runs. All operations require an acting administrator. Mutations enforce the
demo restriction; reads do not.
`GET /api/v2/admin/history-imports/capabilities` reports availability, guarded
configuration, durable administrative runs, the 200-mapping bulk limit, and
`played_lookback` with its `max_lookback_hours` bound.

When personal and admin history imports, watch provider sync, and webhook sync
match provider IDs, the movie or series must belong to a library. For episodes,
the parent series must belong to a library. If two titles share an ID and one is
removed, the remaining title can match.

Read a source or mapping by ID to get its configuration and strong `ETag`. Mapping
list items also include the same tag in `etag`, so clients can edit the displayed
version directly. Send that exact tag in `If-Match` on source,
mapping, or token updates and deletes. Missing preconditions return 428; stale
versions return 412 with the current tag. Reload explicitly before retrying an edit.
Token replacement advances the source version without exposing the saved token.
Legacy credential-bearing source URLs are redacted and marked `needs_reconfiguration`;
review and save a safe address before using the source again.
Changing a credential-bearing source address or system ID also requires a replacement
token or an explicit empty-string clear. Source and mapping deletes, including token
clear, return 204. Import timestamps do not affect the editor tag.

Mapping lists, details and write responses include the destination account and
profile names (`silo_username` and `silo_profile_name`) when available. Renaming
either changes the tag without changing the IDs or redirecting a queued import.
Updates and deletes check both names and the mapping revision under the same
transaction locks as the write. If another transaction holds the account or
profile for a conflicting change, edits, deletes and single starts return 409.
Bulk starts report a failed outcome for that mapping. Review the destination
again before retrying.

The web editor requires both `guarded_runs` and `guarded_profile_edits`.
Servers that advertise only `guarded_runs` can display the destination and
check it at import time. Web hides the profile editor on those servers.

The editor changes only the profile within the mapped account. It sends
the selected profile ID and the name the admin saw in `expected_profile_name`.
The server checks that name under the same lock as the write. If the selected
profile disappeared or changed names, the edit returns 412 and the mapping
stays unchanged. Reload the mapping and profiles before selecting again.
Clients that omit this field retain the existing ID check.

Lists return `items` and `page`; follow the opaque `next_cursor`. Limits default to 50
and cannot exceed 200. Mapping and run lists optionally filter by `source_id`; without
it they are not filtered by source, so the run list also includes personal runs that have
no source. Source and mapping configuration sets and upstream user discovery are read as
sets and exposed in bounded ID-ordered pages. Run history uses database keyset paging.
Cursors are bound to the acting account, profile, operation, and filter. IDs are strings
and run timestamps are UTC instants.

The web history-import page displays mapping loads and failures explicitly. A
failed list request is not an empty mapping set: the page offers a retry and
withholds mapping controls until the list succeeds.

When `guarded_runs` is available, the web app sends the displayed mapping tags
in `mapping_etags` on both run endpoints. Send one strong tag for a single run
or up to 200 tags for a bulk run. The server checks each destination under lock
before queuing it. A changed destination returns 409 for a single run. Bulk
reports `failed` for changed or newly added mappings and continues with the
others. Refresh the list and review the destinations before retrying.
Clients that omit `mapping_etags` continue to start the latest mapping versions.
On older servers without `guarded_runs`, the web app shows the account and
keeps the original run controls. It does not show or edit a destination profile
on the mapping row.

Editing a mapping does not redirect an active run. The old run still
occupies the mapping's single run slot until it finishes or cancellation
completes. Review the corrected destination and start the new run then.

Starting a mapping run returns 202 only after durable dispatch intent is stored. Poll
its `Location`, respecting `Retry-After`, until `terminal` is true. Polling supports
`ETag` and `If-None-Match`; pending cancellation is reported as `canceling`. Bulk start returns
200 with an ordered outcome for each mapping (`accepted`, `active`, or `failed`), run
locations when available, and counts for each outcome. A source with more than 200
mappings is rejected before any run admission. Bulk work is partially successful;
it is not an atomic transaction across mappings. Mutations are not automatically
retryable after an uncertain response.

Run and bulk start take an optional body. Without one, with an empty or
whitespace-only body (whatever its `Content-Type`), or with `lookback_hours`
omitted or `null`, a run imports the full history; any other body must be
`application/json`. `{"lookback_hours": N}`, N a plain JSON integer (1 to 8760),
imports only items last played in the N hours before the run was queued: the
cutoff is fixed at admission and stored with the run, so a run that waits in the
queue still reads its window, and a bulk start gives every run one cutoff.
Resume positions, favorites, and liked items (Jellyfin likes, rated 6.5 or more) are
still read in full, and every item read brings its rating, so a rating below 6.5 still
arrives on a favorite, an item in progress, or an item played inside the window. Only the
read of every movie and show that finds the other ratings below 6.5 is skipped; a full
import brings those in. Silo keeps movie and show ratings only, so no episode rating is
written, liked or not. A lookback never removes or un-marks anything. Outside the window
it adds only what those full reads bring: favorites, ratings, and each resume item's state
as Jellyfin reports it, including a played mark Jellyfin keeps on an item with a leftover
position. Other plays outside the window come in only when the run falls back to the full
played history (below). Because
favorites are read in full, an item un-favorited in Silo but still a favorite in
Jellyfin is favorited again by every run, as a full import already does;
scheduled lookback runs make that more noticeable. If Jellyfin does not return
plays newest first, the run reads the full played history instead and records a
warning saying so. A play during the read can move an unread item ahead of the
pages already read; the run detects that, reads the window again once, and falls
back to the full played history if the list moves again. Only Jellyfin sources support it; an Emby or Plex source
answers 422 `validation_failed`, and a bulk start on one queues nothing. A
completed lookback run does not update the mapping's `last_imported_at`, which
records the last completed full import. Run responses carry the cutoff as
`played_since`, absent for a full import. The intended pattern is one full
import per mapping, then recurring lookback runs with a window comfortably wider
than the interval between them.

Cancellation records intent. A queued run can become cancelled immediately; a running
worker acknowledges cancellation at its next boundary. Pending cancellation returns
202, an already cancelled run returns 200, and completed or failed runs return
409 `job_not_cancelable`. Already committed external
history effects are not undone. Editing a source or mapping invalidates previously
captured execution configuration rather than retargeting its run. A stale or interrupted
execution with a checkpoint returns to `queued` and resumes near where it stopped, with its
counts so far; one without a checkpoint, or past five restarts without progress, fails.
While a run is active, `fetched` counts the source items read so far, not the listing's
total. `ratings_imported` counts the movie and show ratings a run added; a title the
profile had already rated keeps its rating (see [Ratings](architecture/history-import-execution.md#ratings)). See [History import execution](architecture/history-import-execution.md)
for the persistence and cancellation boundaries. Run monitor errors and warnings use safe summaries; stored source
credentials are never returned. The explicit Plex login exchange returns its newly
issued token so the administrator can assign it to a source.

### Personal history import acceptance and monitoring

Personal history imports use the acting
`X-Profile-Id`. A non-primary profile can import only into itself and see only runs
targeting itself. The primary profile (with its PIN verified when it has one) can act
for any profile on its own account, whether or not the account is an admin. Another
profile on an admin account acts only for itself; an admin login session without an
acting profile acts for the household only while no profile on the account has a PIN, a
maturity limit, or library restrictions, and an admin API key without one always does. An API key's exemption
from PIN entry does not grant household authority to a locked primary profile.
Creating a run for another profile without this authority returns 403; reading its
run returns 404. Any other request without an acting profile cannot create a run
and sees no runs. Lists apply the profile filter before their limit, and cursors
are bound to the account and acting profile.

`POST /api/v2/history-imports/runs` accepts an account-owned import for the supplied
profile. It returns 202 with the persisted queued run, canonical `Location`, and
`Retry-After: 2` only after both execution intent and encrypted run credentials commit.
Session-backed imports consume their login session in that transaction. Passwords are
exchanged before admission and are never persisted. An uncertain response must not be
automatically resubmitted; check the account's import list before starting another run.

Poll `GET /api/v2/history-imports/runs/{id}` at its `Location`. The response has a strong
`ETag`, supports `If-Match` and `If-None-Match`, and returns a bodyless 304 when unchanged.
The account and profile checks run before evaluating either precondition; a run
outside the caller's authority returns 404. Nonterminal responses, including 304,
carry `Retry-After`.
When `terminal` is true, stop polling; terminal responses omit the polling hint.

The personal projection always reports `cancelable: false`: this surface has no cancel
command. Existing administrator cancellation can appear as nonterminal `canceling`
until the worker acknowledges it, then terminal `cancelled`. Both personal and admin
monitors replace persisted diagnostic errors, warnings, and unmatched reasons with safe
summaries. Known diagnostics map to a fixed summary of their cause, such as an item with
no provider ID or a show missing from the library; anything else reads as a generic
summary. Run credentials and private dispatch metadata never appear in these responses.

A server address the user supplied must be on the public internet unless the
account is an admin or an admin turned on `media_servers.allow_private_destinations`.
That covers a typed Emby, Jellyfin, or Plex URL and the server addresses Emby Connect or
plex.tv list for the account; servers an admin configured as import sources are
exempt. A refused address returns `422 validation_failed` whose detail says the
address is on the server's local network. Cloud metadata, link-local, and other blocked addresses are refused
for every account. The policy is read again when a queued run starts, so a run
admitted before the setting was turned off fails with the same message. Realtime
history-import events carry the same safe summaries as the monitors. See [Outbound address guard](architecture/outbound-address-guard.md).

A Plex import races the addresses plex.tv advertised for the selected server, up to
eight, and keeps the first that returns a library listing for the rest of the run. A
session-backed run (`plex_session_id`) takes the list from the stored session; a client
holding its own token sends the preferred address in `plex_base_url` and the rest in
`plex_base_urls` (up to 31). When any address is HTTPS, cleartext ones are dropped,
because each probe carries the Plex token. Addresses the account may not reach under
the policy above are skipped, and the run is refused only when none remain; the eight
raced are the first that remain. The Plex token is removed from any redirect that
leaves the host it was sent to or downgrades from HTTPS to HTTP.
`GET /api/v2/history-imports/capability` reports `plex_connection_fallback`,
`max_plex_connections`, and `emby_custom_server`. A server without those capabilities
rejects `plex_base_urls` or `emby_base_url` as unknown members, so check the capability
before sending them.

Direct Emby imports accept `emby_base_url` with `username` and an optional `password`
on `POST /api/v2/history-imports/runs`, mutually exclusive with `connect_session_id`
and `source_id`, and run with `connection_mode` set to `"custom"`. Non-JSON or
incomplete `2xx` sign-in responses from an Emby or Jellyfin server return
`503 dependency_unavailable` with `Retry-After: 30` rather than an internal error.

New queued personal imports survive server restart. Source changes invalidate captured
configuration without retargeting the import; stale running executions fail without replay.
Already committed history effects are retained. Historical personal jobs without durable
metadata are left unchanged by the migration. See
[History import execution](architecture/history-import-execution.md) for transaction,
claim, cleanup, and failure boundaries.

## Administrator playback observations

`GET /api/v2/admin/sessions` returns `{items, page}` through the shared live
playback-session loader, with the account/profile, requested/selected file,
source/target audio, client, compatibility and routing fields described under
[playback node routing](#playback-node-routing). Numeric identifiers are decimal
strings and timestamps use UTC milliseconds.
The detailed session list also accepts `user_id` to filter by login account
before pagination. Cursors bind that filter, the page size and caller authority;
changing a filter requires a fresh first page.

A row names what is playing as [playback history](#playback-history)
names it, so a live row and the history entry its play leaves agree: for an
episode, `media_type` is `episode`, `media_title` is the episode's title,
`series_title` is the show's, and `media_item_id` is the episode's content ID,
the value history's `media_item_id` and its filter take. The summary items, the
household sessions listing and the row in each `session.*` WebSocket event share this
naming.

With `subtitle: true` in the capabilities, each row carries `subtitle`: the
subtitle the session's current playback plan delivers, or null when it shows
none. It uses the plan's names: `track_id` is the inventory `track_id` the plan
selected, `language`, `codec`, `source` (`embedded`, `external`, `downloaded`),
`forced` and `hearing_impaired` come from that inventory row, and `delivery`
says how the plan delivers it: `burn_in` (burned into the video), `embedded`
(carried in the stream the client plays, `subtitle.embedded`), `hls_rendition`
(a WebVTT rendition of the HLS stream) or `sidecar` (a file the client fetches,
`subtitle.artifact`). `format` is the format the client receives for a sidecar
or HLS rendition, and null otherwise. The value follows every replan, including
the `track_change` a client sends when it switches subtitles, and survives a
restart and a move to another server, because the session's recovery card and
its shared row carry it. The row in each `session.*` event carries it too, and
each [playback history](#playback-history) entry keeps the one the play ended
on.

The server sees only what reaches it as a plan. A client that turns an already
delivered sidecar on or off in its own player without a replan changes what is
on screen and not `subtitle`; every sidecar URL in the inventory stays
published whatever is selected, and progress reports carry no subtitle. Jellyfin-protocol
and Audiobookshelf sessions always report null: their progress reports name a
Jellyfin stream index, not a plan the server made.

`GET /api/v2/admin/sessions/summary` returns `{count, items}`. Optional `user_id`
filters by account; omitted means all accounts. `limit` chooses a sample of 1–100
observations (default 20), ordered by start time descending and session identity
as the tie-breaker. The count includes every matching observation and shares the
sample's database snapshot. Missing accounts or no activity return zero and an
empty array. The summary has no pagination.

Summary items expose only account ID, media title/type, the optional series
title and episode numbers, and paused state. They omit session/profile identifiers,
client network/device details, file IDs and playback controls. The summary reuses
the live session loader and inherits its synchronization and cleanup delay.
`admin:sessions:summary:read` grants only this summary and session capabilities;
it does not grant detailed observations or session controls. The key owner must
still be an administrator. This is access to summaries across accounts;
`user_id` filters results and is not an account-specific authorization grant.
Capabilities advertise `user_filter` and `summary` when the reader is available.

`GET /api/v2/admin/sessions/capabilities` carries the shared feature vocabulary,
plus `available` for this loader and `node_observations` for the Redis reader.
People watching live TV are not in these reads; `live_tv: true` says
`GET /api/v2/admin/tv/streams` lists them ([tv-api.md](tv-api.md#administration)).
These reads require an acting administrator and do not enforce a demo restriction.

With `device_identity: true` in the capabilities, detailed rows may carry
`device_id` and `device_platform`: the device the client declared for the
profile device registry when playback started (`X-Silo-Device-Id` and
`X-Silo-Device-Platform`, on `/api/v2/playback/start`). It is not the playback
device the `X-Device-ID` header names. The platform is
only what the client declared; the server never derives one from the user agent.
A Jellyfin play carries the `DeviceId` of its MediaBrowser authorization and no
platform; an Audiobookshelf play carries neither. A session rebuilt after a
restart from the server's recovery card keeps its device; one rebuilt from a
stream token comes back without it, as it does without its client name. The
fields are absent when the client declared none.

With `position_updated_at: true` in the capabilities, detailed rows may carry
`position_updated_at`: when the server observed `position_seconds`, or when the
pause state last changed. A row's position is only as fresh as the player's last
report (about every 10 seconds) plus the live sync interval (15 seconds), so a
client that shows a moving position extrapolates between reads: while
`is_paused` is false, the player is near `position_seconds` plus the time since
`position_updated_at`. The web admin caps that at 60 seconds past the
observation and at the file's duration, so a stalled or vanished player stops
advancing. The field is absent when the server has no observation time: for a
session listed from its lifecycle row, and for a row whose position was observed
before the session's last pause or resume, which the live sync has not caught up
with yet. A client then shows `position_seconds` as is. A client
that applies a `session.paused` or `session.resumed` event to a row it already
holds takes the position and `position_updated_at` from the event's `session`
when the event has a time. Otherwise it drops `position_updated_at` until its
next read, stopping a pause at the position it had extrapolated to; keeping the
row's time would count the pause as playback.

With `lifecycle_events: true` in the capabilities, the admin sessions channel
announces session starts, pauses, resumes and ends
([realtime-api.md](realtime-api.md#playback-session-lifecycle-events)), and detailed
rows carry `lifecycle_seq`: the number of the session's last lifecycle transition.
A row's `is_paused` then comes from that same transition, so a row and an event with
equal numbers agree. A session whose lifecycle has ended is left out of the list, and
a native session no server holds in memory but whose attempt is still live (media a
node keeps serving after its API server restarted) is listed from the row recorded at
its start, at the attempt's last position, with an empty `reporting_node`. Rows for
sessions that started before the server recorded lifecycle transitions omit
`lifecycle_seq` and keep the observed `is_paused`.

`GET /api/v2/admin/node-sessions` returns `{items, page, undecodable}` using the
owning node-session reader. Optional positive string `node_id` filters by the
registered node URL; invalid IDs fail validation and unknown nodes return 404.
The typed projection carries one observation per node and session and reports
unreadable records from the source enumeration before filtering. Missing or
unparseable start timestamps are null, and the original nanosecond precision is
the decimal string `started_at_unix_nano` (`"0"` when absent). Unknown numeric
ownership keys remain `"0"`; the older `user_id` is a display label, while
`auth_user_id` identifies the account when reported.

Both lists accept `limit` (default 50, maximum 200) and an opaque `cursor` bound
to the acting account/profile, filter and page size. The playback list applies
its session-ID keyset and limit in SQL, fetching one extra row to determine
continuation. The node list
bounds response size but rereads the live source on each page. The node reader
refuses a truncated 50,000-record enumeration with 503 instead of claiming a
complete list. Expired keys and failed GETs can be absent under the existing
best-effort reader semantics. Redis observations may include records for
sessions that have already ended, until cleanup or TTL expiry. These are not
snapshot listings; refresh to discover new records behind a cursor. The web
drains all pages under one captured authority, rejects broken continuation, and
publishes no partial list on failure.

These projections do not grant playback-control authority. In particular,
`has_playback_control` describes the live control connection, not a sequenced
administrator stop capability. The administrator commands below authorize the
administrator separately and bind the exact target session; the caller-bound
user stop cannot be reused by forging the target account/profile context.

### Session egress

With `egress: true` in the capabilities, the detailed list accepts
`include_egress=true`, and each row it returns may then carry `egress`, the bytes
Silo has sent to the viewer for that playback session so far. Send
`include_egress` only after the capabilities report `egress`: v2 rejects query
parameters a server does not declare. During a rolling upgrade an older server
answers `include_egress` with a 422 validation failure. Behind a load balancer
the capabilities can come from an upgraded server and the list from one that is
not, so after a 422 leave the parameter off for a few minutes before trying it
again rather than following the capabilities straight back into the same
failure. `egress: true` means stream telemetry is enabled on the server; the web
Activity views do not request it.

- `bytes` sums what every API server and proxy node reporting stream telemetry
  sent the viewer. A hop between Silo's own nodes, such as a transcode node
  feeding the API server, is not counted, so a transcoded session counts once. A
  proxy node with stream telemetry turned off contributes nothing, so its
  sessions count only what an API server sent them, such as playlists.
- `measured_at` is when the newest of the servers counting the session took its
  count, on that server's clock. Every API server answers the same instant for
  the same reports. Servers report about once a second and their clocks can
  differ slightly, so rates over short intervals can jitter.
- `series` is an opaque token naming the set of servers behind `bytes`. It changes
  when one of them starts or stops counting the session, stops reporting, or
  restarts.

A row omits `egress` when the count is unknown: stream telemetry is off, its
merged view is not built yet, the last refresh of that view failed, the session
used more routes than telemetry tracks per session, a server counting it reports
a capture time further ahead of the answering API server's clock than telemetry
tolerates, or telemetry has no record of the session. Omission is not zero. A server that stops reporting leaves the count
of each session it served, which changes that session's `series`; other sessions
keep theirs. When a server records more observations than its telemetry cap
allows, the excess is not attributed to a session, and `bytes` undercounts without
being omitted. The `session` row in `session.*` events never carries `egress`.

When stream telemetry is not shared between servers (no Redis, or
`SILO_STREAM_TELEMETRY_DISTRIBUTED` off), `egress` counts only what the API server
answering the list sent itself, and rows whose media a proxy node delivered
(`routing_egress_node_id` present) omit it.

To chart bandwidth, poll the list and keep, per session, the last observation you
accepted as its baseline:

1. Ignore an observation whose `measured_at` is not newer than the baseline's. A
   load balancer can send a poll to an API server whose view is older, even one
   from before the last `series` change; that observation is neither counted nor
   a new baseline.
2. When `series` differs from the baseline's, or `bytes` fell, make the
   observation the new baseline and count nothing for that interval. `bytes` can
   restart within a series after the session is idle long enough for telemetry
   to forget it (five minutes by default). A client that polls less often than
   that can miss the restart and undercount the interval.
3. Otherwise the session sent `Δbytes` over `Δmeasured_at`; the observation
   becomes the baseline.

Sum the rates by `stream_location` for local and remote, by `user_id` for accounts
(or `profile_id` for profiles), and by `user_id` with `device_id` for devices,
taking device names from `GET /api/v2/admin/devices` by both fields, not
`device_id` alone. Each session counts under its row's `stream_location`, as
[playback node routing](#playback-node-routing) describes it. The figure is best
effort: a play shorter than two observations, and the part after the last
observation, are not counted. Only playback sessions are counted. Offline
download transfers remain in the `download_egress_kbps` series of
`GET /api/v2/admin/stats/timeseries`.

## Administrator media transfers

`GET /api/v2/admin/media-transfers` returns `{items, page}` for acting
administrators, newest first. Discover it from `media_transfers: true` in
`GET /api/v2/admin/sessions/capabilities`, or from `downloads: true` in
`GET /api/v2/admin/insights/capabilities` when this read, its time window and
`at_playback_speed` are served (the web Insights Downloads tab uses
`downloads`). When stream telemetry is off, both capability fields are absent
and the endpoint answers 503. It lists files sent outside a playback session,
chiefly downloads. Playback sessions stay in `GET /api/v2/admin/sessions` and
[playback history](#playback-history). It enforces nothing: a row does not mean
a limit was applied.

`user_id` filters to one account, `active=true` keeps only transfers that have
not ended, and `at_playback_speed=true` keeps only rows with
`at_playback_speed` set. `range` (`7d`, `30d`, `90d`, `1y`, `all`, `custom`;
default `all`), `from_date` and `to_date` (inclusive local `YYYY-MM-DD` dates,
required when `range=custom`), and `tz` (IANA timezone identifier, default
`UTC`) filter to transfers that started in the window, using the same window
rules and `422 validation_failed` errors as [Insights](#insights) (presets
start at midnight in `tz`). `limit` (default 50, maximum 200) and `cursor` page
the list. A cursor binds caller authority, filters, window parameters and page
size, and keeps the first page's window start so a preset does not shift at
midnight while paging; changing a bound parameter needs a fresh first page.

Each row is one account and profile getting one file over one kind of request
from one server, however many HTTP requests that took. Two devices on one
profile downloading the same file together from the same server share a row.
`kind` is `direct_download`, `managed_download`, `jellyfin_download`,
`proxy_download` or `other`. A download a proxy node serves is always
`proxy_download`, whichever way it was requested. `other` covers remaining
non-playback requests carrying a library file, such as Audiobookshelf file
requests and download subtitles. Clients ignore unknown `kind` values.

Servers measure `bytes_sent` and `request_count` themselves; clients do not
report them. The body of an error response is not counted; `bytes_sent` can
exceed `file_size` when a client requests parts again. `file_size` is the
library file's size in bytes when the transfer started, or `null` when the size
is unknown or the transfer may have been a converted copy (the account had a
converted download of that file and the route can serve one; direct downloads
and Jellyfin downloads always send the library file). Rows carry `node_id` (the
server or proxy that sent the bytes) and, when known, `client_ip`,
`client_name`, `client_version`, `user_agent` and `device_id`. Client headers
supply the name, version, user agent and device ID and can be false; byte
counts and `client_ip` are the server's own.

`playback_pace` compares how fast the file was sent with how fast it plays:
bytes sent as a share of `file_size`, times the file's length, divided by the
time from `started_at` to `last_byte_at`. About `1` is the speed of watching
the file; the field is `null` when `file_size` or the file's length is unknown
or the transfer ran for under one second. `at_playback_speed` is `true` when
the transfer ran for at least five minutes with a `playback_pace` from `0.5` to
`2`. It is a hint for administrators, not enforcement: a player that streams
through a download link looks like this, and so does a download over a
connection about as fast as the file's bitrate.

Servers save the list about every 30 seconds, so new transfers and active
counts lag by as much; rows are ordered by `started_at` (when the first request
arrived), newest first. A transfer whose `file_size` is known counts as ended
(`active: false`, `ended_at` set to `last_byte_at`) at the next save once at
least `file_size` bytes have been sent and `open_requests` is `0`. Any other
transfer closes about two minutes after its last request ends, with `ended_at`
set to its last byte; `open_requests` of `0` means no request was being
answered at the last save. Telemetry remembers the transfer for five minutes:
if the client requests more of the same file within those five minutes, its row
reopens and continues. Requesting the same file after telemetry forgets it
starts a new row. Finished rows are kept 90 days, deleted with their account
and omitted from backups. Each account keeps at most 20,000 finished rows:
every 10 minutes servers delete rows beyond that, fewest bytes sent first, so
repeated small reads cannot push out full-file transfers. Active transfers are
not deleted or counted against the cap. Missing from this list: native ebook reads,
downloads through a proxy when stream telemetry is kept local to each server or
the proxy runs an older version, and transfers beyond the 2,000 most recent a
proxy reports or the 50,000 telemetry merges from all servers. A database
outage longer than about five minutes can lose transfers that finished during
it.

## Sequenced administrator playback commands

`POST /api/v2/admin/sessions/{session_id}/pause`, `/resume`, `/stop` and
`/message` carry an ordered command identity the
session applies once. `/terminate` is described separately below with a different
contract: it revokes first and notifies second.

Every request body carries `command_id` (a client-allocated canonical UUID) and
`sequence` (a client-allocated positive integer, at most 2^53-1 so every
client can represent it exactly, that must rise within the session), plus optional `reason` and `deadline_ms` (bounded to 10000, default
3000; ignored by message). Message adds a required `message` and optional
`title`. Allocate the identity once per intended command and preserve the
whole body on retry. A delivered command carries `reason` as the frame's
top-level `reason`, and a player that supports it shows it with its notice
for a stop (and for a terminate, below); a message's text and title travel in the frame's payload,
which omits `title` when none was given
([control socket](architecture/playback-protocol-v3.md#25-session-liveness)).

The server keeps one ledger per playback session in the process that serves
the session's realtime lane. With several API replicas, a command that reaches
a replica without the lane is relayed to the replica that holds it, so every
command for a session meets the same ledger whichever replica receives it
([playback control relay](architecture/playback-control-relay.md)). The ledger
is bounded per session and released
with the session: terminate and the stop fallback drop it directly, and a
throttled sweep on the command path prunes the ledgers of sessions that ended
by any other route. It answers deterministically:

- A new identity above the latest applied sequence is dispatched once: `202`
  with `{command_id, sequence, outcome: "applied", delivery}`.
- The same identity with the same action, actor and content is a replay:
  `200` with the recorded receipt (`outcome: "replayed"`); nothing is sent again.
- The same `command_id` with different content is `409 idempotency_conflict`.
- A new identity whose sequence is at or below the latest applied sequence is
  `409 conflict` and is never dispatched, so a delayed retry of a pause that
  lands after a resume cannot revert the newer state. The refusal carries the
  latest applied sequence in the `X-Silo-Latest-Sequence` response header (a
  decimal integer). Several administrators share one ledger but no counter:
  a client whose allocation runs behind another's raises its floor above the
  reported value and reissues; the header is absent on other conflicts.
- Pause, resume and message require a live realtime lane (`409 conflict`
  otherwise). Stop without a lane answers `delivery: "fallback_scheduled"` and
  the server ends the session after the deadline.
- `delivery: "dispatched"` means the command was written to the session's
  realtime connection. The receipt does not say whether the player confirmed
  it: a pause, resume or stop the player confirms later still reads
  `dispatched`, and a connection whose player went away without closing it
  still takes the write until the server's ping times out (about 30 seconds).
- A message waits up to 3 seconds for the player's result before answering.
  `delivery: "acknowledged"` means the player answered that it received the
  message; Android answers before it shows the notice. With no answer in time,
  or a rejection, the receipt stays `dispatched`, so the message may not have
  been shown. A replay reports the same delivery as the first request; one
  that arrives during the wait waits for the same answer. Other commands do
  not wait.
- A pause, resume or stop the player does not confirm before its deadline ends
  the session. The session's playback attempt is then
  recorded as ended by an administrator, so the player is told to leave
  (`410 playback_session_ended`) when it next reports progress or replans,
  rather than starting a fresh session
  ([playback API](playback-api.md#progress-and-stop)).
- An unknown session is `404`; a server without playback control answers
  `503 dependency_unavailable`. So does a command relayed to the replica
  holding the lane when that replica does not answer in time: it may still
  have applied the command, so retry with the same body, and a retry that
  reaches it replays the recorded receipt.

`GET /api/v2/admin/sessions/command-capabilities` reports `available`, the
`actions` list and `sequenced_commands: true`. All of these require an acting
administrator. Commands enforce the demo restriction; capability reads do not.
The web session actions send
pause, resume, stop and message through these operations under captured
administrator authority. Each click is a new identity, except that a command
whose answer left its outcome unknown (a `5xx` or no response) keeps its
identity, and repeating the same command on the same session under the same
signed-in profile sends it again so the server replays the receipt; any other
answer, a different command, or a profile or account change drops it. They
raise the allocation floor from a stale refusal's `X-Silo-Latest-Sequence`.
Terminate has its own operation, described next.

## Administrator terminate

`POST /api/v2/admin/sessions/{session_id}/terminate`
(`terminateAdminPlaybackSession`) revokes before it notifies: the server first revokes the
session's playback authority durably, then dispatches the dismissal as best
effort, and reports the two facts separately. It never promises that media
already buffered stops instantly, and it never waits for the player.

Revocation is the ordinary user stop plus the stream deny marker, and the
attempt is recorded as ended by an administrator, as above. The server
stops the live session and its transcode, runs the stop and history writer, and
writes the Redis key `silo:streamauth:<session_id>` so no replica serves or
reconstructs the session from a stream token that is still inside its TTL
([restart-resilient playback](architecture/restart-resilient-playback.md)). The
server waits at most two seconds for that write, then dispatches the dismissal
on the session's realtime control lane, whether or not the key is written yet,
and doesn't wait for an acknowledgement. While Redis stalls, the write is retried
in the background for up to 30 seconds, and other replicas can serve the session
until it lands. If it never lands, each replica finds the recorded end in
PostgreSQL at a check it makes every 15 seconds, and refuses the session (the
restart-resilient playback document lists the exceptions). Terminates for one session are serialized, so a
repeat observes the first outcome instead of racing it. With several API
replicas, the terminate runs on the replica that holds the session's lane, which
ends its live session and notifies the player. When no replica holds a lane, or
its holder does not answer, the receiving replica revokes the session itself.
When the holder did not answer, the answer is `503 dependency_unavailable`
unless the receiving replica told the player itself: the holder may still be
telling the player, or may already have ended the session, so whether the
player was notified is unknown. Retrying the terminate is safe.

A Jellyfin-protocol play has no playback attempt and no realtime lane, and its
session is rebuilt from the play's own row instead of a stream token. What a
terminate, or the stop fallback above, does to it depends on the play's stream
([restart-resilient playback](architecture/restart-resilient-playback.md#administrator-end)):

- **Transcode or remux**, over HLS or as a progressive stream: the server also
  retires the play's row and closes its transcode. The play's stream requests
  are then refused, with `404`, or with `401` when the request carries only its
  `PlaySessionId`, which the retired row no longer authenticates. Its progress
  reports answer `204` and no longer start the session again.
- **Direct play**: the row stays, and the stream deny marker of the play's
  upstream session ends the play. The response already being written is
  broken off at once on the API server that writes the marker, within about
  two seconds on any other API server, and on a proxy node at its next
  revocation sync; the play's next stream
  request is refused with `410`, by a proxy node and by the API server alike:
  the API checks the marker before it would rebuild the session under the same
  ID. The client plays the item again by starting a new play. A client whose
  stream requests name no play is matched to the ended one, and stays refused
  until it reports the play stopped or the play's row expires. This is for a
  play an administrator ended: a play whose session only expired is retired,
  and its next request starts a new play.

With several API replicas, a terminate that reaches a replica without the
session succeeds when it retired a transcode or remux play. The replica holding
the session then stops serving the play's HLS when it next reads the play's
row, which it tries every five seconds. It keeps its session copy and
transcode until its idle sweep reaps them, lets a progressive remux
already in flight run to its end, and records the play as expired, not as
ended by an administrator. A stop command for a Jellyfin play still answers
`404` on a replica without the session. Ending a session does not revoke the
sign-in, so the viewer can start a new play.

The JSON body is required (`{}` when there is no reason) and carries an optional
`reason`. The `200` receipt carries
`session_id`, `authority_revoked`, `already_revoked`, `durable_state`,
`client_notified`, `delivery` (`dispatched`, `unavailable`, `failed`, `none`)
and `command_id` when a dismissal was issued. `durable_state` reports `stopped`:
a terminate that succeeds always commits the terminal stop. The answer to a
session that is no longer live depends on which stop its playback attempt
record shows. When the record shows an administrator's end, the terminate
converges on every replica: `200` with `authority_revoked: true`,
`already_revoked: true`, `delivery: "none"` and `client_notified: false`, and
nothing is dispatched to the player. That end can come from an earlier
terminate, from the stop fallback above, or from a player confirming an
administrator's stop over the control socket. When the record shows the
player's own stop, the answer is `404`. That includes a player that carried
out an administrator's stop when its HTTP stop reached the server before its
confirmation did. An expired or abandoned session is `404` too. The record
stays readable for at least 24 hours after the play started (a replan onto a
new stream extends it). After it lapses the session is unknown and the answer
is `404`. A Jellyfin-protocol play keeps no attempt record, so a repeat
terminate of one is `404` too. A player that is offline
yields `authority_revoked: true` with `client_notified: false` and `200`. The
ledger row keeps `natural_idempotent`. An unknown session is `404`; a session
whose stop cannot be committed in its current state is `409`. The
operation requires an acting administrator, is restricted in demo mode, and is
registered unconditionally: it answers `503` and the shared command capability
lists `terminate` with `terminate_revokes_authority: true` only when the durable
revocation seam is wired. The web
session actions send terminate through this operation under captured
administrator authority and show both facts.

## Offline-download preparation

`GET /api/v2/admin/downloads/preparations` lists the server-side remux and
transcode jobs that turn library files into offline downloads. Items come in
this order: running jobs, jobs waiting to retry, the queue in claim order (with
a 1-based `queue_position`), paused jobs in claim order (with `paused_at`), and
jobs that failed in the last 24 hours, newest first. `limit` (1–500, default
200) caps the items; `counts` (`running`, `queued`, `retrying`, `paused`,
`failed_recent`) always covers every listed job, so a client can tell when items
were cut. Each item carries its source and output
recipe, the worker of the current or last attempt (`server` with the API node
id, or `node` with the transcode node id and name), attempt counts, the last
error, the latest `progress` reading (`encoded_seconds`, `duration_seconds`,
`speed`, `updated_at`) of a running job, `progress_unavailable` when the worker
cannot report progress, the `log_session_id` its FFmpeg output is logged under,
and the download rows waiting on it with their account, profile, and device.
A scoped API key receives items without `error`, because failure text can quote
file paths.

`POST /api/v2/admin/downloads/preparations/pause`, `/resume`, and `/cancel`
take `{"ids": [...]}` (1–500 job ids) and return one `{id, outcome}` per
distinct id in request order. `outcome` is `applied`, `unchanged` (already in
the requested state), `not_found` (no such job is being prepared: it finished,
was canceled, was stopped because no download needs it any more, or never
existed), or `not_applicable` (pausing or resuming a
failed job). Pause keeps a job's queue position but no worker claims it until
it is resumed; a running encode stops and restarts from the beginning on resume,
and the stopped attempt does not count against the job. Its waiting downloads
stay `preparing`. Resume returns the job to the queue, or to a retry backoff
that has not elapsed. Cancel removes running, queued, retrying, paused, and
failed jobs; every download still waiting on a canceled job becomes `failed`
with `error_message` `Canceled by an administrator`. A job that finished
preparing is never touched. The three operations are idempotent.

`GET /api/v2/admin/downloads/preparations/capabilities` reports availability,
the realtime channel (`download_preparations`), the failure window in seconds,
and `controls` when pause, resume, and cancel are available. The admin-only channel publishes `download_preparation.changed`
(`{id}`) when a job is queued, claimed, assigned a worker, finishes, fails, is
requeued, paused, resumed, canceled, or stopped because no download needs it,
and when a user adds or removes a download waiting on it, and `download_preparation.progress` (`{id, progress}`) at most every
five seconds per running job. The subscription snapshot is `null`; re-read the
list after subscribing. See
[preparation progress](downloads-api.md#preparation-progress-admin) for how the
server records it.

## Offline-download storage

These operations show where prepared download files are, how much space they take,
and which devices hold copies, and let an administrator free space or revoke device
copies. [Prepared download storage](architecture/download-storage.md) describes the
retention rule, budgets, measurement, and revocation they act on. Every operation
requires an acting administrator; the mutations are refused in demo mode.

`GET /api/v2/admin/downloads/storage/capabilities` reports `available`, the realtime
channel (`download_preparations`), `devices` and `revocation` when device copies
can be listed and revoked, `client_ip` when download rows carry
`created_client_ip` and `last_client_ip`, and `change_events` when the admin-only
`downloads` realtime channel carries `download.changed` (see
[download changes](realtime-api.md#download-changes)).

`GET /api/v2/admin/downloads/storage` returns one entry per location, the server
first and then transcode nodes by name, plus the settings that govern them
(`cache_hours`, `disk_ceiling_percent`, `default_budget_bytes`,
`stale_device_days`), `preparing_jobs`, and `freed_last_30_days_bytes`. A location
carries its `key` (`server` or `node:<id>`), `name`, `online`, `dir` (for a node,
the directory it was last listed in, which is the one it uses), `dir_source` (where
the configured directory comes from), `pending_dir` (a node's configured directory
when it differs from `dir`; the node moves there when it restarts), the latest on-disk `usage` (absent until one is reported), what Silo's
records say is `in_use` and `cached` (files and bytes), `waiting_downloads`,
`stale_waiting_bytes` (in-use bytes kept only for devices not seen within
`stale_device_days`), `untracked_files` and `untracked_bytes` from the last
reconciliation, its `budget_bytes` and `budget_source`, `cleanup_backlog` (node
files queued for deletion), `storage_full` (over its budget or the disk ceiling with
nothing left to free: a full node gets no new preparations, and while the server is
full, jobs that would be prepared on it wait), and `replicas_disagree` when API replicas
report different directories for the server's files.

`GET /api/v2/admin/downloads/storage/files` lists prepared files with their
`state` (`in_use`, `cached`, or `expired`), recipe, location, size, `last_used_at`,
a cached file's `expires_at`, and how many downloads are waiting on, downloading, or
finished with it. Filters: `location`, `state` (ready files by default), `format`,
`library_id`, `q` (title). `sort` is `size` (default), `last_used`, or `created`.
Keyset-paged with `limit` and `cursor`.

`POST /api/v2/admin/downloads/storage/files/delete` takes `{"ids": [...]}`
(1–500) and `include_in_use`, and returns one `{id, outcome, bytes}` per distinct id
in request order. `outcome` is `deleted`, `requeued` (it was in use and
`include_in_use` was set: deleted and queued to be prepared again for the waiting
downloads), `in_use` (refused), `not_found`, `not_ready`, or `failed` (an error
stopped this file's delete; the other files went ahead, and a file left on disk is
reported as untracked). Devices that finished keep their copies. A file a download linked in the last minute is refused.

`POST /api/v2/admin/downloads/storage/locations/{location}/cleanup` runs clean-up at
one location now and returns `freed_bytes`; `0` when nothing was due or another
replica was already cleaning up. An unknown location is `404`.
`POST /api/v2/admin/downloads/storage/locations/{location}/untracked/delete` lists
the directory again and deletes files named like Silo's prepared files that no
prepared-file record accounts for and that nothing has written to for an hour,
returning `files` and `bytes` deleted and `failed_files` it could not delete (they stay
untracked); other files in the directory are never touched. It
answers `404` for an unknown location and `503` when the directory cannot be listed
(an offline node). Filters and bodies that name an account, library, or node id larger
than the database holds are `422`.

`GET /api/v2/admin/downloads/storage/events` lists clean-up and revocation history,
newest first, one row per batch (a maintenance pass or an administrator action) at
one location for one reason and account:
`reason`, `location` (`server`, `node:<id>`, or `device`), `count`, `bytes`, up to
three `titles`, `detail` (an administrator's reason or a note), `actor`, and for
revocations `account`. Filters: `reason`, `location`, `days` (0–90; 0 for all kept
history).

`GET /api/v2/admin/downloads/devices` lists every device holding managed downloads,
across accounts: account, profile, device, `last_seen_at` (last registry sync or
download request), `stale`, counts of copies by state, `revoked` copies waiting for
the device, `bytes_on_device` (finished copies, including revoked ones the device has
not yet confirmed deleting), and active series `monitors`.
Filters: `q`, `stale`, `platform`; `sort` is `last_seen` (longest unseen first,
default) or `size`. `GET /api/v2/admin/downloads/entries` lists the managed
downloads themselves, filtered by `user_id`, `profile_id`, `device_id`, or `status`,
with where each one's prepared file is, any revocation, and the device's
`created_client_ip` and `last_client_ip` (see
[client addresses](downloads-api.md#client-addresses-admin)).

`POST /api/v2/admin/downloads/revoke` takes either `ids` (up to 500 download ids)
or `user_id`, `profile_id`, and `device_id` for every download on one device, plus
optional `pause_monitors` (whole-device only) and `reason` (up to 500 characters,
kept in history). It returns `revoked` (newly revoked; already revoked rows are not
counted), `bytes` (the size of the revoked copies the device had finished
downloading), `paused_monitors`, and `download_ids`. The server stops serving
the files at once; an app that supports revocation deletes its copies at its next
sync and then deletes the entries (see
[downloads-api.md](downloads-api.md#93-robustness-rules)).

The `download_preparations` channel also carries `download_storage.changed` (`{}`)
after a clean-up pass that freed bytes or any of these actions; re-read the
views that are open.

## SMTP configuration test

`POST /api/v2/admin/email/test` (`sendAdminTestEmail`) accepts `{ "to": "recipient@example.test" }`
and synchronously submits one test message through the saved SMTP settings.
It requires acting-administrator access. A 200 response contains `ok`,
`duration_ms`, and an optional safe explanation when the mail server did not
confirm the send. Invalid recipients return 422; an unavailable sender returns
503. The response excludes provider error text.

This operation is non-retryable: a lost response does not prove the message was
not sent. There is no durable job or replay identity. The web captures the
recipient and profile when the administrator submits, prevents another dispatch
while pending, and disables authentication replay. A profile change suppresses
late result presentation.

## Rate-limit configuration

`GET /api/v2/admin/rate-limits/config` returns desired rate-limit settings with a
strong, administrator/profile-bound ETag and conditional read support. It includes
API-key tiers, authentication endpoint budgets, and `session_quota` (`mode` of
`off`, `log` or `enforce`, `requests_per_hour`, `burst`; see Session quota in
[auth-api.md](auth-api.md#session-quota)). Map entries remain extensible.
`GET /api/v2/admin/rate-limits/status` returns process-local `active`, optional
`active_backend`, and `redis_available`. The latter reflects valid persisted or
bootstrap Redis configuration, not a successful reachability probe. Both reads
require acting-administrator authority and report missing dependencies as 503.

Runtime observations are separate from the canonical configuration validator.
The web reads both under captured account/profile authority and discards results
after an authority change. The two reads are not an atomic runtime snapshot;
backend changes may require a restart.

`PATCH /api/v2/admin/rate-limits/config` merges supplied configuration fields;
omitted fields and map entries keep their values, while explicit null is rejected.
An `If-Match` validator is required. Both conditional headers are evaluated against
the canonical configuration inside the same settings transaction that validates
and saves changes, including wildcard conditions and Redis backend eligibility.
A stale request returns 412 with the current validator. Invalid budgets or backend
selection return 422, as does a `session_quota` with an unknown mode or a burst that
would take more than a week to refill (more than 168 times `requests_per_hour`). Success returns `status` and `restart_required`; this receipt
is not the canonical configuration and does not carry an ETag. Read config again
for the next edit.

Unchanged configuration causes no write or reload. After a change, local reloads
serialize the store read and configuration application so an older concurrent
reload cannot overwrite a newer snapshot. Backend changes or enabling an absent
limiter may require restart. Multi-instance reload event publication remains best
effort; a successful save is not a durable cluster-wide application receipt. A
post-commit failure can leave settings saved, so clients should reload and inspect
state before another edit.

The web captures the draft, displayed validator and account/profile authority at
Save, before awaiting the preceding general-settings save. Offline queued writes
retain that intent. It never refreshes/replays, retries or rebases automatically;
a 412 asks the administrator to reload and review. Draft hydration includes
validator and authority identity so edits cannot carry into another profile's
otherwise identical configuration.

## Setup completion marker

`setup.completed` is an ordinary boolean server setting. The web setup wizard
writes it as `true` in the same request as its last choices, and the public `GET
/api/v2/system/setup` response reports it as `wizard_completed` (only once
`needs_setup` is false). While it is false, every web admin page shows a banner
that leads back to `/setup`; once it is true, `/setup` opens its last screen,
`/setup/ready`. The migration that introduced the key set it for every
install that already had an account, since those had finished or abandoned
setup on a build that could not record it. Clearing it through the settings
API reopens setup and pauses online marker lookups, which wait for it.

## Profile custom sections

There is no setting for whether profiles may add rule rows: they always may.
`GET`/`PUT /api/v2/admin/settings/sections` (`getAdminSectionSettings`,
`updateAdminSectionSettings`) were removed before the v2 lock. A stored `sections.allow_profile_custom_sections` row is ignored.

## Jellyfin compatibility status

`GET /api/v2/admin/jellyfin-compat/status` requires acting-administrator authority
and reads the configured compatibility and local web-component status: configured
API/web states, versions, provenance, installer prerequisites, restart
indication and local operation progress. This is not a
listener-health probe or a durable cluster-wide job receipt. The underlying reader
can reconcile stale installation locks on the local filesystem.

Installation and operation timestamps use UTC milliseconds; missing or malformed
historical timestamps are omitted. No operation is represented by an absent
`operation`, and missing prerequisites are an empty array. The web preserves its
refresh cadence and discards status decoded after an account/profile change. The
read does not install, update or remove anything, or contact a provider.

## Jellyfin compatibility settings patch

`PATCH /api/v2/admin/jellyfin-compat/settings` accepts the existing optional
`enabled`, `public_url`, `server_name`, `emulated_server_version`, `web_enabled`,
`web_version`, `web_dir` and `web_install_dir` fields. Read the canonical general
settings GET and send its `ETag` in required `If-Match`; `If-None-Match` optionally
excludes another state. Explicit null fields and empty patches are rejected.

The server validates the guard and applies the complete patch under the shared settings
transaction. Disabling compatibility forces `web_enabled` off. `web_dir` remains
managed: an empty value resolves to the managed path under the supplied or stored
installation root; arbitrary active directories are rejected before any write.

After commit, settings notifications and restart markers retain their existing
behavior. The response uses the existing desired/active compatibility status
projection, including local installation observations. A successful settings patch
does not install/update/remove web assets or restart the listener. The operation is
nonretryable because those notifications are not durable replay receipts. The
existing web serving toggle captures its displayed settings validator, copied
patch and profile before an offline pause, disables authentication replay, and
invalidates the exact compatibility status scope only for the active authority.

## Autoscan administration

These operations configure Autoscan sources, the download-manager connections
they bind, and Autoscan settings, and read its activity. Webhook delivery itself
is in [the Autoscan delivery API](autoscan-delivery-api.md).

### Autoscan callback URL display

The autoscan administrator UI displays and copies the accepted
`/api/v2/autoscan/webhooks/{token}` delivery URL, including immediately created or
rotated source responses. The UI projects any `/api/v1` delivery path to v2 and
preserves the configured host, deployment prefix, query and existing secret. An
already-v2 URL is unchanged.

The server does not update existing download-manager connections. Displaying or
copying the URL does not rotate the secret, update a provider, send a test
delivery or replay an event. The retired `/api/v1/autoscan/webhooks/{token}`
URL answers `410 Gone`, so operators must replace a v1 URL saved in an existing
download-manager connection.

`GET /api/v2/admin/autoscan/sources` returns administrator-only source metadata in
signed, account/profile/page-size-bound cursor pages ordered by label then source
ID. Each page retains the existing full configured-source and batched endpoint
queries; it is not a database-bounded query or a snapshot. Existing token reveal
failures preserve webhook status while omitting the URL. Successful reveals emit
the v2 delivery path using the existing token and configured public base.

Source timestamps use UTC milliseconds. Path rewrites remain an array; connection
identity and stored source configuration retain their existing meanings.
`webhook_last_received_at` counts provider Test events and deliveries the source
accepted; a delivery dropped because the source or Autoscan was disabled does not
update it (see [Autoscan delivery API](autoscan-delivery-api.md)). The web
collects at most 100 pages of 100 sources, rejects missing/repeated continuations
or overflow, and discards source URLs decoded after an authority change. Reads do
not create sources, rotate tokens, dispatch events or update external providers.

Autoscan settings and status reads are available at `GET /api/v2/admin/autoscan/settings`
and `GET /api/v2/admin/autoscan/status`. The settings validator describes desired
configuration and is scoped to the acting administrator/profile. Status combines
sequential source, poll and queue reads; it is not an atomic scheduler snapshot.
Running poll IDs are opaque strings and timestamps use UTC milliseconds. Source
observations omit webhook credentials and source configuration. The web settings
and activity queries use these reads under captured authority and retain their
existing refresh cadence.

`GET /api/v2/admin/autoscan/connections` lists configured connections using a
signed administrator/profile/limit-bound name-and-ID cursor. Each page enumerates
the full configured connection list; concurrent edits can reorder the live list.
The response preserves connection metadata and `has_api_key`, while excluding
credential references and resolved secrets. Reading does not contact a provider.
The existing web picker drains bounded pages under captured authority, and the web
writes connections through the v2
[create](#create-an-autoscan-connection),
[update](#update-an-autoscan-connection) and
[delete](#delete-an-autoscan-connection) operations.

### Autoscan setup descriptor discovery

`GET /api/v2/admin/autoscan/scan-source-plugins` lists installed and built-in
scan-source identities with resolved setup descriptors. The acting-administrator
read reuses discovery and its defaults without invoking a provider or reading
stored source configuration. Descriptor fields, setup form controls, options,
conditions, validation and manifest defaults retain their existing meanings;
`default_value` is a plugin-defined JSON extension value, not a stored secret.
First-party plugins whose manifests predate descriptors get a host compatibility
descriptor (`internal/autoscan/compat.go`): the CephFS watcher needs no connection,
and the Sonarr/Radarr poller (`silo.autoscan.arr`) requires a `sonarr` or `radarr`
connection. Any field the manifest declares itself wins over the compatibility value.

Each page enumerates the full current discovery list, sorts by `(plugin_id,
capability_id)`, and returns at most `limit` entries (default 50, maximum 200).
The signed cursor binds that identity position to actor/profile/access and limit.
Duplicate identities fail rather than silently skip entries. This is a live list,
not a snapshot; installation changes can affect later pages.

The existing Add-source/edit and activity descriptor consumers drain pages through
`useAvailableScanSources`, with a 100-page bound, loop/missing-cursor rejection,
and authority checks before requests and after decoding. Cache keys separate
observed PIN-proof changes without including credentials. Unknown form controls
use the generic text fallback, and unknown connection requirements remain
optional. Source writes, callback delivery and provider operations are separate.

### Autoscan rewrite preview

`GET /api/v2/admin/autoscan/sources/{id}/rewrite-suggestions` performs the existing
synchronous comparison between the bound provider's root folders and local library
paths. The administrator-only response retains `proposed` (from/to/match depth),
`unmatched`, `ambiguous` (root/candidates), and `covered` groups. These are suggestions,
not an applied source update or a persisted job. Missing source/connection is 404;
a source without a bound connection is 422. Missing service is 503; unexpected
provider/store errors are generic 500 without upstream messages or credentials.

The existing editor captures source and administrator/profile/PIN authority before
queuing its explicit read. It disables automatic mutation retries and authentication
replay, rejects stale decoded results and replacement-editor completion, and does
not save merely by displaying a preview. Applying selected suggestions remains a
separate source write; a preview from replaced authority cannot be applied.

### Autoscan connection checks

`POST /api/v2/admin/autoscan/connections/test` performs one advisory status check
without saving a connection. A nonblank connection_id takes precedence over draft
fields. Otherwise supply base_url or request_integration_id; api_key_ref is input
only and is never returned. The existing resolver and status checker are reused.
An unreachable/unauthorized/unresolvable connection remains 200 with ok:false and a
generic error; success returns ok:true and the reported version. Missing stored
connection 404, absent adapter 503 and other service failures 500 remain distinct.
An installed adapter with an internally missing probe is a service failure, not
a claim of hardware/provider support. Private upstream error text is never echoed.

The acting-admin/demo-gated operation is nonretryable: no automatic mutation retry
or authentication replay, fallback, connection write or durable job. Both web
connection dialogs capture draft/authority at the gesture and reject results from
replaced authority, older drafts or a closed/reopened dialog. The check remains
advisory and never blocks the separate save operation.

### Create an autoscan connection

`POST /api/v2/admin/autoscan/connections` creates one stored connection and returns
201 with the credential-free connection projection. Name is required, with either
a base URL or a Requests integration link. Text is trimmed and blank links become
null. Credentials remain input-only; has_api_key reports presence. The existing
store generates the connection ID, encrypts with its existing row-ID binding and
performs one INSERT. No probe, provider update or source creation occurs.

The acting-admin/demo-gated operation is nonretryable and has no replay identity
or durable job. Failed completion may follow a committed insert; explicitly refresh
and reconcile before submitting again. Both dialogs capture copied body/authority
before queueing, disable retries/auth replay and reject stale completion. A late
result cannot close a newer connection draft or select the created ID in a changed
inline source draft.

### Update an autoscan connection

`PUT /api/v2/admin/autoscan/connections/{id}` (`updateAdminAutoscanConnection`)
requires an acting administrator and is unavailable in demo mode. The required
name and kind plus optional base_url, write-only api_key_ref and
request_integration_id use the creation input shape. A name and either a base URL
or Requests integration are required. Blank API key input preserves the encrypted
stored key; blank integration input clears that link. The existing single stored
update returns a credential-free connection with has_api_key (200), or missing
connection (404), invalid input (422), unavailable service (503), or masked error
(500). There is no revision precondition, replay identity or durable job. An error
can follow a committed update: refresh and reconcile explicitly before another
submission. No automatic retry, authentication replay or provider update occurs.
The web edit submission captures identity and input before queueing and refuses
late completion from another authority or a newer dialog draft.

An update that changes the upstream the plugin is handed clears the poll marker and
`last_run_at` of every source bound to it, in the same transaction, so those
sources restart from now against the new upstream and are polled at the next
cycle instead of after their interval. That upstream is the linked Requests
integration when there is one, otherwise the connection's base URL: linking,
unlinking or switching the integration, or changing an unlinked connection's base
URL, resets markers. Base URLs that differ only in the case of the scheme or host,
surrounding whitespace, or trailing slashes name the same server and keep them; a
different port, scheme or path (an escaped slash, `%2F`, included) does not.
Changing the name, kind or API key, or the stored base URL of a linked connection,
keeps them. Editing
the linked Requests integration itself does not reset markers. A poll that was
already running does not restore the old marker; see the source update below.

### Delete an autoscan connection

`DELETE /api/v2/admin/autoscan/connections/{id}` (`deleteAdminAutoscanConnection`)
requires an acting administrator and is blocked in demo mode. The existing single
stored DELETE returns empty 204 success; missing targets return 404. References
from scan sources prevent deletion: reconfigure those sources first. The current
store does not expose a typed conflict, so storage failures return masked 500;
missing service returns 503. No sources are detached, provider requests sent, or
jobs created. Errors can follow commit; refresh and reconcile before another
explicit submission. There is no automatic retry, authentication replay or durable
receipt. The actual web confirmation captures target and authority before queueing
and fences completion/invalidation to that authority.

### Create and update autoscan sources

`POST /api/v2/admin/autoscan/sources` (`createAdminAutoscanSource`) returns 201
for a stored source bound to a currently installed plugin/capability pair.
`PUT /api/v2/admin/autoscan/sources/{id}` (`updateAdminAutoscanSource`) returns 200
for full-state configuration replacement; stored plugin/capability identity is immutable.
Both require an acting administrator, an enabled boolean and path_rewrites array,
and cap request bodies at 64 KiB. Nullable/omitted connection unbinds; nullable/omitted
poll interval inherits the default, otherwise it is1–2147483647 seconds. Empty update
delivery mode preserves the stored mode. Rewrites need nonblank from/to values.

An update that changes the bound connection (including unbinding it) or the stored
source configuration clears the source's poll marker, so the next poll starts from
now. It clears `last_run_at` too, so the next cycle polls the source instead of
waiting out its interval, and the source reads as not run until then. A marker is
the plugin's continuation token for one upstream; replaying it against another
server can repeat or skip that server's history. Changing only the label, enabled
state, delivery mode, poll interval or path rewrites keeps the marker and
`last_run_at`.
The rule lives in the repository update.
A poll cycle re-reads each source just before polling it, so an edit made earlier in
the cycle is honored; a source whose row cannot be read is skipped until the next cycle. A poll already running during the reset cannot write the old
upstream's marker back: the poll stores its next marker only if the source's marker,
connection and source configuration, and the connection's upstream (its linked
Requests integration, or its base URL when unlinked), still match what the poll
started from. Otherwise it skips the
write without an error, leaves `last_run_at` and `last_error` as they were (so the next
cycle polls the new upstream without waiting for the interval), records its starting
marker as the event's `marker_after` with a note that the marker was not stored, and
the next poll starts from the reset marker. A poll that fails after such a reset
likewise leaves `last_error` and `last_run_at` as the reset left them; its error is
recorded only on the poll's event, with a note that it was not stored on the source.
A canceled poll, including one ended by a server shutdown, also leaves both fields as
they were and reports the cancel only on its event, so the cancel does not make the
source wait out another interval. A poll stopped at the task's max runtime is recorded
like any other failed poll. Each cycle polls the sources that last ran longest ago first,
so a source that uses up the max runtime does not keep the others from being polled.

Configuration keys/values, connection and label are normalized.
Webhook mode is restricted to the built-in identity, with auto/sonarr/radarr provider
validation. Creation does not create a webhook endpoint. Update returns existing
webhook state with v2 callback URL projection; reveal failures can omit the URL.

An enabled poll source whose resolved setup descriptor has `connection: required`
must name a connection: create or update without one returns 422 with a `required`
error at `body.connection_id`. A disabled source may be saved without one, so a
source stored before this check can still be switched off; enabling it then needs
a server. When the descriptor cannot be resolved (the plugin is no longer
installed, or discovery fails during an update) the write is not blocked.

At poll time, a source whose descriptor requires a connection and has none bound
is not sent to its plugin; the source and its activity event record "No server
selected. Edit the source and choose a server." An error a plugin returns over
gRPC is stored as the status description (the plugin's own text) without the
`rpc error: code = ... desc =` framing, whatever code the plugin chose. When the
description is empty, `DeadlineExceeded` stores "Plugin timed out.", `Canceled`
"Poll canceled.", `Unimplemented` "Plugin does not support polling for changes."
and any other code `Plugin error: <code>`. Failures the host side produces carry
transport detail rather than operator-useful text and get a fixed host message:
the host's call deadline passing stores "Plugin timed out.", a canceled poll
"Poll canceled.", and every `Unavailable` status "Plugin unavailable.", because
grpc-go returns that code when the plugin process is gone and it cannot be told
apart from a plugin-chosen one. A plugin reporting an unreachable upstream server
should use another code. Failures in host code before the call, such as a
disabled or stopped plugin, are stored as the host's error text. The full error
is logged on the server.

Missing source or connection returns 404; invalid configuration 422; missing dependency 503;
private failures 500 with uncertain completion. Both operations are non_retryable.
Update is last-write-wins with no revision/ordering receipt; optional webhook readback
can observe current state. Neither promises execution, scheduling, provider changes
or durable job completion. Webhook setup is a separate operation; see
[autoscan source webhook lifecycle](#autoscan-source-webhook-lifecycle).

The web Add and Edit dialog and the list's enabled switch capture a copied, complete
body and draft authority before queueing, disable retry/authentication replay and
fence late receipt/callback/cache effects. A dialog draft retained across PIN
replacement cannot submit under the new authority. Creation does not advance a dialog
that was closed after the request was sent, and the dialog cannot be dismissed while
its request is pending. Edit and the switch send a complete body from the cached source,
so they wait while a write or source-list read for that source is in flight, and a
successful update's readback replaces the cached source. A 422 is reported as a definite refusal, not as an uncertain
outcome. The message is the problem's detail, or the first field detail when the
detail says "see errors". The server refuses an invalid source with one fixed detail
that does not name the setting.

### Delete an autoscan source

`DELETE /api/v2/admin/autoscan/sources/{id}` (`deleteAdminAutoscanSource`)
requires an acting administrator. It deletes the stored source with empty 204;
unknown IDs return 404, absent storage 503, and private failures an uncertain 500.
No installed plugin resolution is required, allowing removal of orphaned sources.
Existing foreign keys cascade webhook endpoint and queued delivery rows; event
history remains with a null source reference. Already-running work is not canceled.
No provider update, scheduler acknowledgement or durable completion receipt is supplied.

The operation is `non_retryable`. Reconcile uncertain completion before another
explicit submission. The actual Sources confirmation captures source and authority
when opened, keeps them through queueing, disables retries/authentication replay,
and fences dispatch, completion and invalidation. Source query cache includes the
setter-owned non-secret PIN generation; a changed PIN cannot reuse cached success.

### Autoscan source webhook lifecycle

Acting administrators can create, remove or rotate a source endpoint:

| Method and path | Operation | Success |
| --- | --- | --- |
| POST `/api/v2/admin/autoscan/sources/{id}/webhook` | `createAdminAutoscanSourceWebhook` | 200 current source view |
| DELETE `/api/v2/admin/autoscan/sources/{id}/webhook` | `deleteAdminAutoscanSourceWebhook` | 204 empty |
| POST `/api/v2/admin/autoscan/sources/{id}/webhook/rotate` | `rotateAdminAutoscanSourceWebhook` | 200 current source view |

All three are demo-restricted, require no request body and are `non_retryable`.
Create requires webhook delivery mode and preserves an existing endpoint/token.
Rotate requires an existing endpoint and replaces its token, invalidating the old URL;
it does not check the source's current delivery mode, so it also rotates the endpoint of
a source that has since switched to polling.
Delete removes the endpoint, without canceling queued or running source work.
Missing sources/endpoints return 404, wrong create delivery mode 422, absent storage 503,
and private failures an uncertain 500. No provider configuration or external send occurs.

POST responses use best-effort current endpoint readback and the accepted v2 callback
URL projection. They are not exclusive write receipts: a competing change or reveal
failure can alter or omit the URL. There is no revision guard, durable job receipt or
execution promise. Delayed create can recreate a deleted endpoint; repeated rotation
changes the token again; delayed deletion can remove a replacement endpoint. After an
uncertain outcome, inspect refreshed source state before a new explicit submission.

Existing web generate/rotation confirmation and Add-source setup use captured source
and profile authority, disable automatic/authentication retries, and reject late results
under changed authority. Rotation hides the previous secret while pending or uncertain;
a successful current readback replaces the cached URL only for the matching source.
Local observation ordering retires that readback when a source-list read begun after
it supplies newer state. Older in-flight reads cannot restore an earlier URL; these
local markers are not server revisions or exclusive write receipts.
Reload the page after an uncertain endpoint mutation before using or replacing its URL.
The web has no control that removes an endpoint.

### Write autoscan settings

`PUT /api/v2/admin/autoscan/settings` (`updateAdminAutoscanSettings`) requires an
acting administrator. The required enabled, default_poll_interval_seconds (1 to
2147483647) and debounce_seconds (0 to 2147483647) fields replace desired settings.
The existing UPSERT completes before the optional poll-task reschedule call. A 200
response contains settings and reschedule_state: applied, failed or not_configured.
Applied describes that call only, not durable cluster-wide application or ordering
against concurrent writers. Failed/not_configured still means settings persisted;
no retry is performed. Missing writer 503, invalid 422 and masked uncertain 500 remain
separate. There is no revision precondition or replay identity. Reload and reconcile
uncertain persistence before another explicit submission.

debounce_seconds is the window in which autoscan drops repeat reports of a path.
Autoscan drops a repeat only after it has queued a scan for the same path in
the same library. If a node stops before queuing the scan, another node can
process the repeat after a short wait. Two reports match if both observe a
missing path or both observe a regular file with the same size and modification
time to the microsecond. A deleted file, or one whose size or modification
time changed, queues a scan. A same-size replacement that keeps the modification time is
dropped too, as is a rewrite that keeps the size and the modification time
within the microsecond, or that a network mount's attribute cache hides.
Reports of existing directories are never dropped. Repeats do not extend the
window, and 0 disables it. Claims live in Redis and are shared by all nodes.
Without Redis, or when a Redis call fails, every report is processed.

The web enable switch and advanced form capture body and authority, disable retry
and authentication replay, and invalidate the canonical reader only for the active
authority. Reschedule warnings distinguish stored settings from runtime outcome.
The advanced form uses explicit Save and preserves newer edits after acknowledgement;
missing configuration is not replaced by default values for submission.

### Run an autoscan poll

`POST /api/v2/admin/autoscan/trigger` (`triggerAdminAutoscan`) takes no body and
requires an acting administrator; demo mode refuses it. It uses the existing task
manager to reserve and start `autoscan_poll` on the receiving process and returns 200
with the canonical `AdminTask` snapshot (`execution_scope: process`). This is not a
202 job acceptance, durable dispatch, restart-safe execution or completed scan receipt.

An absent task manager returns 503, an unregistered poll task 404, an already reserved
worker 409, and private start failures 500. The operation is `non_retryable`: a repeat
after the process task finishes can invoke providers again. After a lost response,
inspect task/activity state before an explicit new command. No job Location is supplied.

A run started this way (or through `runAdminTask` for `autoscan_poll`) polls
every enabled polling source immediately: per-source and default poll intervals apply
only to scheduled runs. It still does nothing while Autoscan is disabled, skips
disabled and webhook sources and any source whose poll is already running, and
records per-source provider/enqueue failures in activity without necessarily failing
the overall task. A successful start does not promise provider
success, new scan runs or completed downstream work. The web Run-now button captures
profile authority before queueing, disables retries/auth replay, stays pending until
acknowledgement and fences late feedback/invalidation under a changed authority.

### Autoscan scan history

`GET /api/v2/admin/autoscan/scans` (`listAdminAutoscanScans`) requires an acting
administrator. It accepts limit (1–200, default 50), cursor, status and q. Items use
string library/event IDs and UTC-millisecond timestamps; the separate total is a
live count. Continuation is signed to actor/profile, filters and limit and wraps
the existing SQL offset. Ordering uses the latest completed/started/requested
timestamp descending, then scan ID descending. Lifecycle changes or concurrent
inserts can move rows between pages; neither count nor continuation provides a
snapshot. A full final page may require one additional empty read. Missing service
returns 503; source errors are masked. No scan/worker execution changes.

Completed runs carry `result`: `new`, `updated`, `unchanged`, `missing`,
`missing_skipped_protected`, `files_deleted`, `items_deleted`,
`memberships_removed`, `errors` and `skipped`, read from the run's stored result. `missing` counts the files the run
newly marked missing; files an earlier scan already marked are not counted again.
`skipped` is non-zero when the run did no work because an overlapping scan of the
same scope was already in progress.
Queued, running, failed and cancelled runs omit `result`, because a running run's
stored value is progress, not an outcome.

The Activity panel retains polling and numbered pages through at most 100 cursor
reads per request. It rejects unsupported/unsafe row values and invalid continuation
without partial success. Cache identity includes captured profile/PIN generation;
previous-page placeholders are not reused, and stale-authority results are rejected.

### Autoscan poll-event history

`GET /api/v2/admin/autoscan/events` (`listAdminAutoscanEvents`) requires an acting
administrator. Filters are source_id, status (running/success/error/unresolved), q,
limit (1–200/default 50) and cursor. Event IDs and nested library IDs are decimal
strings; timestamps are UTC milliseconds. Items include all scan runs associated
with the selected events. Only the event SQL page is bounded; nested runs are fully
enumerated. Ordering remains completed_at DESC/id DESC with a signed offset bound
to actor/profile/access, filters and limit. A separate live total and mutable page
positions do not provide snapshot consistency; full final pages may require an
additional empty read. Running events retain the existing start-time placeholder
in completed_at and their running status. Missing service returns 503, private
source failures 500. No execution or worker behavior changes.

Each item also carries `changes`, the changes the event received in reported
order, capped at 50 entries, and `changes_truncated`, which is true when the event
received more (`changes_returned` keeps the full count). Events recorded before
change logging have an empty list. Each change has `source_path` (as reported),
`rewritten_path` (after the source's path rewrites), optional `scope`, and
`outcome`: `queued` (created a scan run), `joined` (coalesced into a run for the
same scope that was already queued or running), `suppressed` (debounced),
`unresolved` (did not map to a scannable library location), `ignored` (empty path,
a file change that resolved to a whole library, or a path the resolver rejected
with `path_ignored`) or `error` (resolve or enqueue failure). The resolver can
reject a hidden file, a vanished hidden parent folder, or a path excluded by an
ignore rule. A change that resolves to a folder scan can still queue that scan
even if the scanner skips the file. `reason` is a machine code for
unresolved, ignored and error outcomes: resolver reasons such as `no_library_match`,
`library_root_offline`, `unsupported_extension` or `path_ignored`, plus
`resolves_to_library`, `resolve_failed` and `enqueue_failed`; clients treat unknown codes and unknown outcomes as opaque and
may show `detail`. Resolved changes include `library_id`, `target_mode` and
`target_path`; queued and joined changes include the covering `scan_run_id`, which
is how a joined change names a run another event created. A change that joins a
run that is already running carries reason `follow_up_scan` and no `scan_run_id`:
that run may have passed the path already, so a follow-up scan of the same scope,
queued when it finishes, covers the change. Paths are capped at 1024 bytes, and NUL
characters in them are stored as U+FFFD. `q` also matches the reported and
rewritten paths in the change log. Nested `scan_runs` carry the same optional
`result` as the scan history.

Events are not kept forever. The `cleanup_autoscan_events` step of the daily
`database_maintenance` task deletes finished events that completed more than
`autoscan.events_retention_days` ago (server setting, default 30, accepted range
1..3650). Running events, and events with a scan run still accepted or running,
are kept. A scan run whose event was pruned stays in the scan history but loses
the fields it took from the event: `autoscan_event_id`, `source_id`, `plugin_id`,
`capability_id`, `event_status` and `event_completed_at`. The Activity panel then
labels it Autoscan instead of the source, and scan search no longer matches it by
source, capability or event status. The status `latest_event_at` is absent once
every event is gone.

The Activity panel keeps polling and numbered pages through at most 100 cursor
reads per requested page. Captured authority/PIN cache identity, stale-response
checks and no previous-page placeholders isolate authority transitions. Unsupported
states, unsafe numeric IDs and invalid continuation fail without partial success.

## Plugin administration

Plugin repositories, the catalog they publish, and installations. Catalog
settings (approved community plugins) and environment provisioning, including the
`env_managed` ownership fields on installations, are in
[plugin catalog settings and provisioning](admin-plugin-catalog-api.md).

### Stored plugin repositories

`GET /api/v2/admin/plugins/repositories` reads stored configuration under the
acting-admin gate. It does not fetch repository
indexes or require a running plugin. A missing database-backed store returns 503;
private store errors are masked. String IDs, managed status, source kind, configured
URL and UTC-millisecond timestamps preserve the existing repository meanings.

The collection uses ascending numeric ID and signed continuation bound to account,
profile/access scope and page limit. Each page enumerates the full stored list;
this is live pagination, not a snapshot or bounded database query. The web reader
drains at most 100 pages and fails visibly on invalid/duplicate identity, unsupported
source kind or bad continuation rather than publishing a partial list. It captures
authority and keys cached success by non-secret PIN generation. Repository writes
invalidate the shared key prefix.
Plugin installation/runtime compatibility remains a separate gate.

### Create a plugin repository

`POST /api/v2/admin/plugins/repositories` creates one stored configuration and
returns 201 with the same typed repository projection as the list. URL and display
name are required; omitted enabled defaults to true. Built-in repository URLs
remain managed through catalog settings and are rejected here with 422. The route
requires an acting administrator, restricts demo access and reports missing store 503.
It performs the existing single INSERT, not a remote catalog fetch or installation.

Creation has no replay identity or deduplication guarantee and is nonretryable. A
store/transport failure may leave completion uncertain; it is not proof that no row
exists. The Add Repository hook copies the submitted body and captures authority
before queueing, disables mutation retries and authentication replay, and rejects
stale completion. Successful active-authority creation retains existing plugin
query invalidations. Failure requires explicit reconciliation before another
submission; no automatic retry, replacement or legacy fallback occurs.

### Update a stored plugin repository

`PUT /api/v2/admin/plugins/repositories/{id}` (`updateAdminPluginRepository`)
requires an acting administrator and is blocked in demo mode. IDs are positive
decimal strings. The partial body accepts url, display_name and enabled; blank
name/URL values are ignored, nonblank values are preserved, and omitted enabled
stays unchanged. Managed repository writes return 409; missing targets return 404.
The existing store update is followed by a read returning current configuration
(200), not an atomic write revision. Readback disappearance or failure returns
uncertain 500, as can update failure; missing service returns 503. Refresh and
reconcile before another explicit submission. The enabled switch captures target,
body and authority before queueing, disables retries/authentication replay, and
fences invalidation. No catalog fetch, installation or plugin runtime operation is
performed by this endpoint.

### Delete a stored plugin repository

`DELETE /api/v2/admin/plugins/repositories/{id}` (`deleteAdminPluginRepository`)
requires an acting administrator and is blocked in demo mode. Positive decimal
string IDs identify stored records. Managed repositories return 409; missing
records return 404. The unchanged store delete returns empty 204 success, masked 500
on failure and 503 when unavailable. It does not uninstall plugins or invoke the
runtime or a remote catalog. The existing database foreign key clears the
repository link on retained plugin records. There is no durable receipt or automatic replay;
an error can follow commit, so refresh and reconcile before another submission.
The actual Remove hook captures target and authority before queueing, disables
mutation retries and authentication replay, and fences completion/invalidation.

### Plugin catalog and installations

`GET /api/v2/admin/plugins/catalog` returns cursor-paged, typed catalog entries sorted by
`(plugin_id, version)`; repository identifiers are opaque strings. Each page performs the same
live fetch of every enabled repository index, recording
`last_fetched_at` on the repositories it reaches, so continuation enumerates that page's
fetch and is not a snapshot. Plugin-defined JSON (manifest metadata, capability metadata,
admin-form default values) travels in named extension bags; every other object is closed.

`GET /api/v2/admin/plugins/installations` returns cursor-paged, typed installations sorted
by `id`. Both listeners share one projection: global configuration values contain only the
public fields the manifest declares and list configured secret names in
`configured_secrets`; a configuration whose schema is missing from the manifest is projected
empty. The reserved built-in host row is excluded and a projection that contains it is an
internal error. Timestamps are RFC 3339 UTC milliseconds. In every plugin view that lists
capabilities (installations, catalog entries, and the install, upload and update responses), a
`request_router.v1` capability carries `request_router`, whose `api_key_optional` and
`base_url_optional` say which request server fields its plugin can do without; both are false
when the plugin declares neither. For an installation they come from the capability stored at
install or update, which is what routing reads.

An installation whose last automatic update failed carries `update_failure`: the `version`
Silo tried, the `reason` (the same administrator-facing text a manual update would show, or a
generic line pointing at the server log; never a URL or checksum) and `failed_at`. The update
check records it on the installation row, so every node returns it. It disappears when the
installed version changes or a later check handles the plugin without failing; a check that
cannot reach the plugin's repository leaves it in place.

Every installation carries `signature`, the release signature check Silo ran when it installed
the package ([plugin trust](architecture/plugin-trust.md#release-signatures)). `state` is
`verified`, `unsigned` (nothing to check: an upload, an archive install, or a catalog entry
without `bundle_url`), `invalid` (a bundle was checked and did not prove the policy), or
`unknown` (installed before Silo checked signatures, or the check could not run). A verified
installation also has `source_repo`, the repository its signing certificate names, and
`verified_at`. The check is recorded once on the installation row and is not re-run; replacing
the package records the new package's result. Catalog entries carry no signature, because
nothing is verified before download.

Both reads require an acting administrator and answer 503 when the
plugin service or stores are not wired. The web plugins page and admin sidebar read these
routes under captured profile authority and drain pages with a bounded loop; a stale
authority or a duplicated identifier fails the read rather than merging pages.

### Plugin installation lifecycle and archive uploads

`POST /api/v2/admin/plugins/installations` installs a plugin from either a catalog target
(`repository_id`, `plugin_id`, `version`; identifiers are opaque strings) or a direct
`archive_url`; mixing the two or supplying neither is a 422 naming the field. Both paths
fetch over the network. An installation with the same manifest `plugin_id` is stopped and
replaced rather than duplicated, and metadata-provider capabilities are appended to the
library chains. Success is 201 with the installation. There is no replay identity, so the
row is non-retryable: a lost response may follow a committed install and the client
reconciles from the installation list. A plugin has at most one installation, enforced in
the database: when two installs or uploads of a plugin that isn't installed yet run at once,
or an automatic install of a default plugin runs alongside one, the one that finishes second
is refused with 409 `conflict` and installs nothing. An automatic install that loses is
skipped.

A manifest whose ID or version maps to an empty, `.` or `..` directory name (after the host
replaces `/`, `\`, `:` and `@` with `_`) is an invalid package, as is a replacement package
that names a different plugin ID than the installation. Both are refused as package errors
(422) and nothing is installed.

A replacement applies only to the installation it was read against. When another install,
update or upload of the same plugin replaced the installation while this one looked up its
catalog entry or downloaded its package, the later one is refused with 409 `conflict` and
writes nothing: the newer release, its stored package and its files stay. It is refused
before it stops the plugin, unless both finish at the same moment, when the newer release's
process may be stopped and started again once. This covers catalog installs, `/update` and
uploads; an automatic update in the same situation is skipped without recording a refusal.

`PUT /api/v2/admin/plugins/installations/{id}` assigns `enabled` and/or `update_policy`
(`auto`, `notify`, `off`, `manual`); an empty body is 422. Disabling stops the running plugin
before the write; any enabled change rebuilds the event subscriber index. Repeating the
same assignment converges, so the row is naturally idempotent. Success is 200 with the
installation.

`POST /api/v2/admin/plugins/installations/{id}/update` installs the recorded available
version from the installation's repository (a network fetch) and clears the marker; an
installation without a recorded update or without a repository is 409.
Success is 200. Non-retryable: no replay identity, and a lost response may follow a
committed update.

Install, update and upload refuse a package with a `detail` written for the administrator,
never a URL or checksum. This covers binaries, zip archives, archive links and legacy
catalog archives. A package that cannot install as listed is 422 `validation_failed`: a
download whose SHA-256 differs from the catalog's, a catalog index, checksum file or
download answering 404 or another 4xx, a catalog or checksum file that can't be parsed or
has no entry for the download, a download address that isn't an http or https link or
can't be parsed, a catalog entry with no build for this server, a
`silo_api_version` the server does not support, a binary or archive whose own manifest
names a different `plugin_id` or `version` than the catalog entry, or a catalog that no
longer lists the requested version. A catalog, checksum or download host that cannot be
reached, answers 429 or 5xx, or cuts the response short is 503 `dependency_unavailable`
with `Retry-After: 30`. Nothing is written in either case; an update leaves the installed
version in place, and a running plugin keeps running, because the installed plugin is
stopped only after the new package passed these checks.

`POST /api/v2/admin/plugins/installations/{id}/restart` stops the installation's process
and, for a resident plugin, starts it again with a fresh failure budget; a non-resident plugin
is only stopped, its recorded start failure is cleared, and it launches on its next use. A
disabled installation is 409. Success is 200
with the installation, whose `runtime` reports the outcome, including a launch that failed.
Repeating the request converges on one running process, so it is naturally idempotent.

Every installation carries `runtime`: `resident` (true when the server supervises the
process: it starts at boot once the API listener is bound, restarts after a crash with
exponential backoff from 1 s to 60 s, and is parked as `failed` after ten consecutive
failures until restarted or reconfigured), `state` (`stopped`, `starting`, `running`,
`backoff`, `failed`), `restart_count`, `last_error`, `last_started_at` and `next_restart_at`.
Plugins declaring `network_access_provider.v1` are resident; every other plugin starts on
first use, is stopped again after 30 minutes
without use, and reports `running`, `stopped`, or `failed` when its last launch on the answering
server failed, with `last_error` saying why. A plugin stopped for being idle reports `stopped`
and starts on its next use. A later successful launch, an administrator
restart, an update or a configuration change clears that failure. A plugin that isn't running
also reports `failed` when the answering server has to restore its files from the stored
archive and the archive can't be read (it won't open or extract, or doesn't match the
installation). That server still lists the installation, without its manifest fields, so it
can be turned off or uninstalled; a server that still has a good copy of the files is
unaffected.

`DELETE /api/v2/admin/plugins/installations/{id}` stops the plugin, deletes the row
(configuration, bindings and archives cascade) and removes its files; on a failed row delete
an enabled plugin is restarted. Row delete and file removal are not one transaction and a
repeat finds no row, so a later 404 is not this caller's receipt; non-retryable. A row
admitted before the host refused IDs and versions that map to an empty, `.` or `..` directory
name never loads: the installation list shows it without manifest fields, the user settings
list omits it, and deleting it removes the row but leaves its files on disk. Success is 204.

`POST /api/v2/admin/plugins/uploads` installs one uploaded archive from the multipart
`archive` part, capped at 256 MiB; JSON on this operation is 415, a missing part 422 at
`body.archive`, an oversize body 413. A zip archive is installed from its manifest; any
other file is treated as a plugin binary whose manifest the server obtains by executing
it. Either way, the server ignores manifest fields and enum values it
doesn't know, such as ones a newer SDK added, so such a plugin still installs and starts;
the stored manifest keeps them as the plugin wrote them. Success is 201 with the installation. Non-retryable: the same
plugin_id is replaced, so a delayed retry can replace a newer installation.

Chunked uploads mirror the diagnostics transport. `POST /api/v2/admin/plugins/uploads/chunked`
opens a process-local session for one file (`filename`, `size_bytes` up to 256 MiB, optional
`chunk_size` up to 1 MiB, default 512 KiB) and answers 201 with the session, including its
inactivity `expires_at`; every call creates a new session, so it is non-retryable.
`PUT .../chunked/{upload_id}/chunks/{chunk_index}` stores one `application/octet-stream`
chunk whose length equals the session chunk size for that index; chunks may arrive in any
order, a chunk already received is accepted without rewriting (naturally idempotent), a
concurrent write to the same index is 409. `POST .../chunked/{upload_id}/complete` consumes a
fully received session before the install runs and answers 201 as the direct upload does;
an incomplete session is 409, and because the session is removed first a repeat finds 404
and a lost result has no receipt (non-retryable). `DELETE .../chunked/{upload_id}` discards
a session and answers 204 even when it is already gone (naturally idempotent). Sessions
live on the replica that opened them and are unknown to other replicas or after a restart;
an unknown or expired session answers 404 on every route.

All nine require an acting administrator, restrict demo access, answer 404 for an unknown
installation, 409 for the reserved built-in host row, and 503 when the plugin service or
stores are not wired. No revision precondition exists on installations. The web plugins page installs, updates, applies and
removes under captured profile authority with no automatic or authentication replay; the
upload sends a small file as one multipart request and a larger one through the chunked
operations, halving the chunk size after a 413 and cancelling the abandoned session.

### Plugin installation configuration and bindings

`PUT /api/v2/admin/plugins/installations/{id}/config` replaces one global configuration
entry. The body names the manifest `global_config_schema` key and the entry's fields, which
are merged over the stored entry: an omitted field keeps its stored value. A declared
non-secret top-level field sent as `null` or a blank string is removed from the stored entry,
so the plugin's default applies; fields the manifest does not declare (plugin-owned state)
are kept. Manifest-declared secret fields left blank keep their stored value, and a secret is
removed only when named in `clear_secrets`. The
connection test (`.../config/test` and the auth connection test) merges a staged entry the
same way without storing it, with one difference: a blank secret reuses the stored secret
only while the entry is otherwise unchanged. Unchanged means no secret is typed and every
other field, after clears, matches the stored entry; a field the stored entry lacks
matches its declared default. A secret object or list (such as a map of servers with keys
inside) counts as typed whenever it is sent, because its contents are secret. A staged entry that changes a server URL, issuer, CA or any
other setting, or types a secret, is tested with only the secrets the administrator typed
and without undeclared stored top-level fields, so a destination changed in an entry never
receives the saved secrets that entry declares. An undeclared key stored inside a declared
object is kept, and an entry whose schema declares no secret is merged as a save would
merge it, undeclared stored fields included. The rule is per entry: the other stored entries go to the
plugin unchanged, so a plugin that keeps a credential in one entry and its destination in
another is not covered. The server validates the merged entry against the
plugin's schema and returns 422 with the plugin's own message on failure, then persists
under a compare-and-swap on the stored revision and stops the running plugin so it rebinds.
Success is 204. Repeating the same request converges on one stored entry, so the row is
classified naturally idempotent. The merge keeps stored secrets and omitted fields; it does
not protect concurrent edits to public fields by two administrators, and the last write wins.
The entry is administrator-only and the web client never replays a submission
automatically.

`POST /api/v2/admin/plugins/installations/{id}/config/test` probes one prospective entry:
the server starts a temporary plugin instance with the merged configuration, runs the
plugin's connection check under a 20 s timeout, and stops the instance. Nothing is stored.
A plugin whose manifest metadata declares `configuration_check: true` checks itself: the
server calls its `ConfigurationChecks.TestConfiguration` with every global config entry,
the staged one in place of its saved value, and shows the plugin's message when it answers
`ok` false. This takes precedence over the built-in probes, whatever the plugin's
capabilities. Otherwise a metadata provider is checked with a movie search, and a marker
provider is asked for its account statistics, which need the staged credentials.
A completed failed check, including a plugin without connection-check support, is a 200
result with `success` false and the message; only transport or store failures are problems.
Each installation's `connection_check_supported` says whether the check contacts the
provider: true for a plugin that declares `configuration_check`, for a marker provider, and
for a metadata provider that serves movies, since the probe is a movie search. A metadata
provider without movie priority and without the declaration, such as a series-only one,
reports false; its check succeeds without contacting anything. Clients offer the check only
when the field is true. A marker provider without account statistics, or a plugin that
declares `configuration_check` without serving it, can still answer that checks are not
supported, since only running it tells.
The probe launches a process and may call a billed provider, so it is non-retryable: the
web hook disables mutation retries and authentication replay and reports an uncertain
result to the operator instead of resubmitting.

`PUT /api/v2/admin/plugins/installations/{id}/auth-binding` and
`PUT /api/v2/admin/plugins/installations/{id}/task-bindings/{capability_id}` assign one
whole binding row keyed by installation and capability. The auth binding answers 204 with
`X-Silo-Restart-Required: false`: sign-in providers rebuild on every node without a
restart. An omitted `auto_provision` is true, and enabling an auth binding while another
is enabled is 409 `provider_already_enabled`
([external-sign-in.md](architecture/external-sign-in.md)). For an OAuth binding,
`callback_mode` can be `installation` or `stable`. Omitting it keeps the stored mode
or uses `installation` for a new binding. An explicit mode on a password or network
binding is 422. The installation view and staged connection test report the redirect
URI to register at the provider. An enabled OAuth binding on an enabled installation
reports `callback_pending: true` while there is no public URL.

A server with a task manager applies the task binding live and answers 200 with
`restart_required` false. Disabling a binding removes the task and cancels a run in
progress. Enabling one registers the task if its installation is enabled. A changed
trigger becomes the task's default schedule. The server handling the request attempts
a sync before answering and retries a failed sync. Other API servers apply the change
at their next successful sync. A server without a task manager stores the binding and returns
`restart_required` true. A task manager on any API server can apply it at its next sync.

An omitted task trigger stores an empty object. A runnable binding trigger outranks the
manifest's `scheduled_task.default_trigger`. A schedule saved on the task page outranks
both ([plugin-scheduled-tasks.md](architecture/plugin-scheduled-tasks.md)). Both
binding operations are idempotent upserts.

All four require an acting administrator, restrict demo access, answer 404 for an unknown
installation, 409 for the reserved built-in host row, 422 for a blank key or capability, and
503 when the plugin service or stores are not wired. The web plugin dialog captures profile
authority before each submission and ignores a completion that arrives under a replaced
authority.

## Account and permission audit details

Successful account, permission and credential mutations record an audit
row in the mutation transaction. `target_type` and `target_id` identify the
affected entity, and an action's prefix is its target type. `user_id`
identifies the authenticated subject, and a present `impersonator_user_id`
identifies the acting administrator. Actor filters use
`COALESCE(impersonator_user_id, user_id)`.

| Action | Operation | `changes` |
| --- | --- | --- |
| `user.created`, `user.updated`, `user.deleted` | account administration | allowlisted identity and policy fields |
| `access_group.created`, `access_group.updated`, `access_group.deleted` | access-group administration | allowlisted group policy fields; a delete that revoked expired invitations adds `expired_invitations_revoked` (after) |
| `user.impersonation_started` | `impersonateAdminUser` | `impersonation_session_id` (after) |
| `user.impersonation_ended` | `endImpersonation` | `impersonation_session_id` (before) |
| `user.ownership_transferred` | `transferAdminUserOwnership`; target is the new Owner | `owner_user_id` |
| `user.password_reset_link_created` | `createAdminUserPasswordReset` | `delivery`, `expires_at` |
| `user.password_reset_completed` | `completePasswordResetLink`, `completePasswordReset` (deprecated) | `password` (field name only) |
| `user.password_changed` | `changePassword` | `password` (field name only) |
| `user.password_added` | `addAccountPassword` | `password` (field name only) |
| `user.login_session_revoked` | `deleteSession`, `deleteAdminUserLoginSession` | `login_session_id` (before) |
| `user.passkey_approval_changed` | `putPasskeyApproval` | `approval_enabled` (after). No credential tag or key material. |
| `user.device_key_approved`, `user.device_key_denied` | `approvePendingAppKey`, `signInWithAppKey` with a passkey approval, `denyPendingAppKey`, `denyAdminUserPendingKey` | `device_key_id` (after), plus `approval_method` of `passkey` when a passkey approved the device |
| `user.device_key_revoked` | `revokeAdminUserDeviceKey` | `device_key_id` (before); recorded only when the key was not already revoked |
| `user.person_key_revoked` | `revokeAdminUserPersonKey` | `person_key_kid` (before); `denied_device_keys` count (after) when it denied waiting devices |
| `user.app_keys_enrolled` | `enrollAppKeys` | `device_key_id` (after); `person_key_kid` (after) when the call enrolled the person key; `session_opened_via` (after), the enrolling session's `opened_via` (`password`, `provider` or `app_key`) |
| `user.person_key_replaced` | `replacePersonKey`; `redeemAppCode` with a sign-in link's code | `person_key_kid` (before: the replaced key; after: the new key). A row with no before side is the account's first person key, by the convention that an absent side is a creation; `session_opened_via` (after) as for enrolling, or, with a sign-in link's code, `sign_in_link_id` and `sign_in_link_created_by` (after; the latter is absent when the account that made the link was deleted before the link was redeemed); `denied_device_keys` count (after) when it denied waiting devices |
| `user.device_key_introduced` | `introduceAppKey` | `device_key_id` and `device_key_status` (`active` or `pending`) (after), plus `approval_method` of `passkey` when a passkey approved the device |
| `user.app_code_issued` | `createAppCode` | `app_code_kind` (`session`) and `expires_at` (after); never the code or its hash |
| `user.app_code_redeemed` | `redeemAppCode`; target is the account the keys joined, created by the redeem for a join code | `app_code_kind` (`join`, `session` or `sign_in_link`), `device_key_id`, and `person_key_kid` when the redeem enrolled it (after). With a sign-in link's code also `sign_in_link_id` and `sign_in_link_created_by` (after; the latter as for `user.person_key_replaced`), `person_key_kid` (before) when it replaced a person key, and `denied_device_keys` count (after) when it denied waiting devices; never the code |
| `user.sign_in_link_created` | `createAdminUserSignInLink` | `sign_in_link_id`, `delivery` and `expires_at` (after); never the link or its token |
| `user.sign_in_link_redeemed` | `redeemSignInLink` | `sign_in_link_id` and `set_password_offered` (after), with `app_code_kind` (`sign_in_link`) and `expires_at` when it made an app code, otherwise `no_code_reason`; never a token or the code |
| `user.sign_in_link_password_set` | `setSignInLinkPassword` | `password` (field name only) |
| `user.app_grant_redeemed` | `redeemAppKeyGrant` | `device_key_id` (after) |
| `user.device_sign_in_preapproved` | `preapproveDeviceLogin` | `device_login_request_id`, `device_name` and `expires_at` (after); never the device code or binding |
| `user.login_sessions_revoked` | `deleteAdminUserLoginSessions` | `revoked_login_sessions` count; recorded when the call ended any login session or Audiobookshelf, Jellyfin-compatible or device sign-in |
| `api_key.created`, `api_key.updated`, `api_key.deleted` | `createAdminAPIKey`, `updateAdminAPIKeyTier`, `deleteAdminAPIKey`, `createPersonalAPIKey`, `revokePersonalAPIKey` | `user_id` (owner), `label`, `rate_tier`, `scopes` (an empty list is an unscoped key with its owner's full access) |
| `profile.created`, `profile.updated`, `profile.deleted` | `createProfile`, `updateProfile`, `deleteProfile`, `putProfileSet` (one row per profile the set creates, changes or removes) | `name`, `is_child`, `is_primary`, `max_content_rating`, `max_advisory_age`, `require_advisory_age`, `requests_blocked`, `excluded_tags`, `library_restrictions_enabled`, `allowed_library_ids`, `max_playback_quality`, `pin` |
| `profile.override_cleared` | `clearAdminUserProfileOverride` | `override`: the cleared field (before). A clear that writes back `name`, `is_child`, `max_content_rating`, `max_advisory_age`, `require_advisory_age`, `requests_blocked` or the PIN (its removal) also records `profile.updated` with that change; a clear of the picture or of a setting records no `profile.updated` row, since neither is among the profile's audited fields and a row with no change is not written |
| `profile.hidden_cleared` | `clearAdminUserHiddenProfile` | `sync_id` (before). The removed profile has no ID on this server, so `target_id` is its `sync_id` |
| `profile.edit_dismissed` | `dismissAdminUserSettledProfileEdit` | `settled_edit`: the field whose settled record was dismissed (before) |
| `profile.updated` | `allowTitle`, `disallowTitle`, `patchAllowedTitles`, `allowCollection`, `disallowCollection`, `allowServerCollection`, `disallowServerCollection`, `allowCollectionTitles`; target is the profile the allowance is for | `allowed_title`, `allowed_collection`, or `allowed_server_collection` (the item or collection ID, after when allowed, before when removed); `allowed_titles_added` count for a copy; `allowed_titles_added` / `allowed_titles_removed` counts for a batch patch |
| `direct_connection.enrolled` | `enrollDirectConnectionDevice`; target is the device ID; recorded for the first enrollment of a node key for a device (a key replacement included), not for a renewal of the same key | `device_id`, `node_key` (after); never the signaling ticket |
| `tv_channel.created`, `tv_channel.updated`, `tv_channel.deleted` | `createAdminTVChannel`, `updateAdminTVChannel`, `bulkUpdateAdminTVChannels` (one row per channel that changed), `deleteAdminTVChannel` (a collection that listed the channel gets a new validator and no row of its own) | `number`, `name`, `callsign`, `enabled`, `tags`, `content_rating`, `color`, `guide_min_duration_seconds`, `on_screen_logo` |
| `tv_channel.updated` | `putAdminTVChannelLogo`, `deleteAdminTVChannelLogo`; target is the channel | `logo` (the content revision of the stored image, empty for none; it names no storage key) |
| `tv_channel.updated` | `putAdminTVChannelOnScreenLogo`, `deleteAdminTVChannelOnScreenLogo`; target is the channel | `on_screen_logo_image` (as `logo`, for the image shown over the picture) |
| `tv_channel.updated` | `putAdminTVScheduleRule`; target is the channel | `schedule_rule` (the selector, ordering, seed and anchor; no before side for a channel's first rule) |
| `tv_channel.switched` | `switchAdminTVChannels`; one row a run, with target `filter` | `enabled`, `filter` (the filters sent, as JSON text), `matched`, `changed`, `already`, `failed` and `unbuilt` (counts of channels), `failures` (each `source:count:reason`) |
| `tv_collection.updated` | `replaceAdminTVCollectionOrder` (one row for target `order` when the order changes) | `collection_ids` before and after the move |
| `tv_collection.created`, `tv_collection.updated`, `tv_collection.deleted` | `createAdminTVCollection`, `updateAdminTVCollection`, `replaceAdminTVCollectionChannels`, `deleteAdminTVCollection` | `name`, `sort_order`, `channel_order`, `default_visible`, `channel_ids` (the channel list in order) |
| `tv_source.created`, `tv_source.updated`, `tv_source.deleted` | `createAdminTVSource`, `updateAdminTVSource`, `deleteAdminTVSource`; recorded once the server has live sources | `kind`, `name`, `enabled`, `stream_limit`, `number_mode`, `number_start`, `refresh_interval_seconds`, `device_id`, `enabled_channels`, `address_revision` (a count that moves when the address is replaced; never the address or a header). A refresh is not recorded |
| `tv_guide_source.created`, `tv_guide_source.updated`, `tv_guide_source.deleted` | `createAdminTVGuideSource`, `updateAdminTVGuideSource`, `deleteAdminTVGuideSource`; recorded once the server has guide sources | `name`, `enabled`, `refresh_interval_seconds`, `address_revision` |
| `tv_source.refresh_forced`, `tv_guide_source.refresh_forced` | `refreshAdminTVSource` and `refreshAdminTVGuideSource` with `force`: that refresh is applied even when it would shrink the source (a held refresh). One row a request | `force`, and the source's `status` when it was asked |
| `tv_access.replaced` | `replaceAdminTVGroupAccess`, `replaceAdminTVUserAccess`, `replaceAdminTVProfileAccess`; target is the subject: `group/{group_id}`, `user/{user_id}` or `profile/{user_id}/{profile_id}` | `allowances` (before and after, each an array of its kind and what it names); nothing is recorded when the set did not change |
| `tv_access.mode_changed` | `updateAdminTVSettings` when `access_mode` changes; target is `mode` | `access_mode` |
| `tv_stream.stopped` | `stopAdminTVStream`: an administrator stopped a live stream. The target is its channel. One row a request | `stopped`, `ingest_id`, `source_id`, the stream's `state` and its `viewers` when it was stopped |
| `tv_program.replaced` | `putAdminTVScheduleRule` with `replace_program_id`, when it took a program off the air. The target is its channel. One row a request, beside that of the rule when the rule changed. It is written after the program is replaced, so it can be missing if the server stops or the write fails | `replaced`, the `program_id` and its `viewers`, whose playback was ended with it. A second attempt a few seconds later, for players that were just starting or could not be ended, is only in the server log |
| `profile.updated` | `replaceAdminTVCollectionProfiles` (`PUT /api/v2/admin/tv/collections/{collection_id}/profiles`), one row per profile that gained or lost the collection; target is that profile, and `user_id` is the administrator | `tv_collection_grants` (the granted TV collection IDs, before and after); nothing is recorded when the set did not change |

`changes` lists changed allowlisted fields. `before` and `after` are optional
strings containing canonical JSON values: JSON null represents an unset account
override, while an absent side represents creation/deletion. Permission arrays
show the exact prior and resulting membership. A password change or reset
includes only `{ "field": "password" }`. A profile's `pin` is `true` or
`false` for whether the profile has a PIN; `true` on both sides is a PIN
replaced by another. A profile row's `user_id` is the account that owns the
profile, except on a TV collection grant, which an administrator makes for
another account's profile: there it is the administrator. Login session IDs identify sessions and are not credentials.

Audit rows never contain a password, password or PIN hash, PIN, access or
refresh token, API key or its prefix, reset or sign-in link, its token or digest, or an
arbitrary request body or header. `completePasswordResetLink` takes the link
token in its body, so its path has none; the path of the deprecated
`completePasswordReset` is stored with its link token replaced by
`[redacted]`. Neither row has a `user_id`, because the request is
unauthenticated; nor do those of `redeemSignInLink` and
`setSignInLinkPassword`, which also take their token in the body.

Nor do they contain an app code or its hash, a device sign-in's device code
or binding, or any key material beyond a person key's public ID. The rows of
`introduceAppKey`, `redeemAppCode` and `redeemAppKeyGrant` have no `user_id`
either, since a signed envelope, not a login session, authenticates them;
their `target_id` names the account the key joined, and their `client_ip` is
the address the new key row records as `enrolled_ip_address`.

Rollbacks and refused requests record no domain action, and neither does a
write that changes no allowlisted value: a repeated identical policy write,
a profile update that only changes playback preferences or the avatar, or
revoking a login session that had already ended. A committed domain row
replaces the request's own row when both carry the same status. Outside
`/api/v2/admin/`, only the operations listed above record domain rows (the
v2 registry's `Audited` declaration). `requestPasswordReset` records none: it is anonymous, answers alike
whether an account matched, and issues the link in the background, so its
request row is the record. Profile rows require the PostgreSQL user store;
the SQLite user store records request rows only.

Audit history and live streams accept `action`, `actor_user_id`, `target_type`,
and `target_id` alongside existing filters. History cursors bind these filters.
`GET /api/v2/admin/logs/ws/capabilities` advertises `audit_change_details` and
`audit_actions`. Historical request rows continue to have no domain details.
Live rows publish after commit; history remains authoritative if a frame is
missed. Existing live delivery does not promise gap-free or late-commit traversal.

Audit detail index readiness: the additive migration creates metadata-only
partitioned indexes for action and target filters. Primary API startup and
`--migrate-only` build historical leaf indexes concurrently and attach them before
reporting readiness. A failed or canceled build leaves startup incomplete and is
safe to retry; ordinary request writers remain available on existing API nodes.
Future partitions inherit the completed parent indexes. Proxy/transcode nodes do
not run this schema maintenance.
