# Downloads & Offline Sync API (client integration guide)

> **API lifecycle:** this documents the stable `/api/v2` native contract, which locks with Silo
> 1.0. See [the native API contract](architecture/api-contract.md).

This is the client-facing integration guide for downloads and offline sync. It is
the contract the Apple (`silo-apple`) and Android (`silo-android`) apps should use
to download movies and episodes for fully offline playback and reconcile watch
state after reconnect.

It documents the current HTTP contract implemented by this server. Server-side
design rationale is summarized in [section 14](#14-design-notes-server-internals);
the implementation lives in `internal/downloads`.

> All operations are under `/api/v2`. Examples use `https://your-server` as the origin.

---

## 1. Concepts

**Connected apps.** For a session opened by a grant, the server derives
the installation from the enrolled app key. The client can omit device
headers. The server ignores supplied device identities and keeps every
managed operation scoped to the account, profile and installation. Other
clients must avoid the reserved `silo-app-` device prefix. The same download
permissions, quotas, file access and profile limits apply.

The app gets `proxy_delivery: false`. Every direct link checks its login
session on use, including requests to the proxy route. Revoking the key
ends access, revokes queued and registered downloads, and pauses monitors
for that installation. Files already saved can remain on the device.

Downloads have three pillars:

1. **Device-scoped download registry.** The server tracks what each device has
   registered, what media file was selected, whether an artifact is still preparing,
   and whether the client confirmed local completion.
2. **Offline playback manifest.** One stable bundle per download containing metadata,
   artwork references, subtitle references, chapters, markers, media stream details,
   and integrity metadata. It contains no presigned or expiring URLs.
3. **Offline progress reconciliation.** Clients queue progress writes while offline,
   flush them when online, then re-read the server's progress to pick up changes
   made by other devices (§7.2).

### Two download row lifecycles

The `/downloads` family serves two lifecycles. The presence of
`X-Silo-Device-Id` selects the managed path.

|                                 | Ephemeral / web row          | Managed device entry               |
| ------------------------------- | ---------------------------- | ---------------------------------- |
| Selected by                     | No `X-Silo-Device-Id` header | `X-Silo-Device-Id` header present  |
| Scope                           | Account (`user_id`)          | `(user_id, profile_id, device_id)` |
| Durable "device has this file"? | No                           | Yes                                |
| Manifest / artwork / subtitles  | Not applicable               | Yes                                |
| Progress reconciliation target  | No                           | Yes                                |
| Intended clients                | Web convenience download     | Mobile / TV offline library        |

Mobile clients should always send `X-Silo-Device-Id` and operate on managed entries.

Every profile on the account shares its ephemeral rows, but a profile reaches only
the rows whose title it may open. When a library restriction or a rating or
advisory-age limit hides a row's title from the requesting profile, the list
leaves the row out and the file and delete routes answer `404`. An episode row
follows its series.

Ephemeral rows are one-shot convenience records: the server prunes them
automatically about 7 days after their last update. Managed device entries are
not auto-pruned, except a `revoked` entry whose device has not confirmed the
deletion within 90 days of the revocation (§9.3). On a device that is signed out and
has not been seen for 14 days, an unfinished entry that needs a prepared file becomes
`failed`. An administrator can remove all of a signed-out device's entries at once.
Merging two movies on the server can also remove an entry, when one device holds
both (§9.3).

### Quality vs delivery format

Clients request a **quality preset**. The server records the concrete
**delivery format** it produced.

| Public quality | Meaning                                                                                                                                            |
| -------------- | -------------------------------------------------------------------------------------------------------------------------------------------------- |
| `original`     | Prefer source quality. If device caps show the source cannot be delivered directly, the server may transparently prepare a compatibility artifact. |
| `20mbps`       | Single-file transcode capped at 20 Mbps, up to 2160p.                                                                                              |
| `10mbps`       | Single-file transcode capped at 10 Mbps, up to 1080p.                                                                                              |
| `5mbps`        | Single-file transcode capped at 5 Mbps, up to 1080p (720p above 30 fps).                                                                           |
| `2mbps`        | Single-file transcode capped at 2 Mbps, up to 720p (540p above 30 fps).                                                                            |
| `1mbps`        | Single-file transcode capped at 1 Mbps, up to 480p.                                                                                                |

Each bitrate preset is paired with a resolution. The server picks the largest
resolution the bitrate encodes cleanly, then:

- never enlarges the source, and fits it into the resolution's 16:9 box, so a
  3840x1600 film at `10mbps` becomes 1920x800;
- never encodes above the source's own bitrate;
- steps the resolution down until the device's decoder can take it, using the
  `video_decode` entries from `caps` when sent, otherwise `max_resolution`.
  Each decoder is checked for size, frame rate, and its profile and H.264
  level lists (a hardware decoder at the `platform_attested` tier is exempt
  from those lists, as in playback). The decoder that reaches the largest
  resolution is used, and the bitrate stays within its `max_bitrate_kbps` and
  level. When no H.264 decoder meets every limit, the listed ones' sizes still
  bound the output;
- encodes HEVC instead of H.264 when the server's HEVC encoding setting is on
  and `caps` attest an 8-bit HEVC decoder that reaches at least the same
  resolution (HEVC also earns `1mbps` 540p instead of 480p);
- refuses the preset when strict `video_decode` entries list no decoder for any
  codec the server may encode, or none that takes 480p;
- converts a 4K source only when the server allows 4K transcoding, as streaming
  does. Otherwise presets stop at 1080p and every preset of a 4K title is
  refused.

A refused preset answers `501 capability_unsupported` on a single-item create. A
managed series or season page (with `X-Silo-Device-Id`) lists the episode in
`skipped` with reason `quality_unavailable` instead (§4.1).

When a preset would leave the source unchanged — `caps` prove the device plays
it, it is SDR, it already fits the preset's resolution, and its total bitrate is
at or under the preset — the server serves the source instead of re-encoding
it. The row keeps the requested `quality`; `effective_quality` is `original`.

`quality_options` in the capability (§3) reports each preset's resolution for
labels.

Audio-only media (an audiobook or podcast, whose only picture is cover art) has
no video to encode, so neither `original` nor a bitrate preset transcodes it:
the source is served as it is, or remuxed with its audio converted when `caps`
show the device cannot decode it. A remux is an audio-only MP4: embedded cover
art is left out, since it may be in a format MP4 cannot hold, and clients
show the server's artwork. With transcoding off for the server or the account, an
`original` request whose audio the device cannot decode, or that MP4 cannot
hold (FLAC), is served as it is; one that only needs a new container and keeps
its audio is still remuxed.
The row keeps the requested `quality`, with `effective_quality` `original`.

`remux` is **not** a public quality preset. It is an internal delivery format used
when `original` is requested but device caps show the source only needs container
or audio compatibility work. Rows expose both:

- `quality`: what the client requested.
- `effective_quality`: what the server actually delivered after compatibility fallback.
- `delivery_format`: `original`, `remux`, or `transcode`.
- `target_bitrate_kbps`: `0` for original/remux; for a transcode, the video bitrate
  cap it encodes to — the preset's, or less when the source itself is smaller.

The ordered preset ladder is:

```
original > 20mbps > 10mbps > 5mbps > 2mbps > 1mbps
```

Series and season batch requests and series monitors accept any value in
`quality_presets` when the capability reports `bulk_quality` and
`monitor_quality` (§3); before those flags, they were original-quality only.
The server resolves the preset against each episode's own file, as for a single
download. Episodes without a local file, and episodes the preset cannot be
prepared for (for example a 4K source when 4K transcoding is off), are listed in
`skipped` rather than failing the whole batch.

### Metadata included offline

Yes, manifests include metadata needed to make the offline item feel native:

- Title, year, overview, runtime (in minutes; `duration_seconds` is the file's
  length), content rating, genres.
- Series, season, and episode context for episodes.
- Poster/backdrop thumbhashes and authenticated artwork proxy URLs for poster,
  backdrop, and logo when available. Episode manifests also carry the parent
  series poster.
- Chapters, intro/credits/recap/preview markers.
- External and downloaded subtitle fetch URLs plus known subtitle file sizes.
- Container, codecs, resolution, HDR, duration, selected audio track, and audio
  track inventory. For remux/transcode entries these describe the prepared
  artifact the file endpoint actually delivers (target container/codecs), not
  the catalog source it was prepared from.

Prepared remux/transcode files keep every source audio track in source order,
so `audio_tracks[].index` and `selected_audio_track_index` address positions
in the delivered MP4. Transcodes encode each track to stereo AAC; remuxes copy
tracks that share the primary track's codec (or are AAC/MP3) when MP4 can
store that codec (AAC, MP3, AC-3, E-AC-3, ALAC) and encode the rest to stereo
AAC. The server records the audio tracks when the file becomes ready, so a
later rescan of a replaced source does not change `audio_tracks`; a
`selected_audio_track_index` that no longer names the same-language track
falls back to the file's default track. Embedded plain-text subtitles (SRT, WebVTT) are carried
inside the MP4 as timed text, with their language, title, and forced flag.
MP4 timed text would drop ASS/SSA styling, drawing commands, and overlapping
events, and MP4 cannot store bitmap subtitles, so each embedded ASS/SSA track is
listed in `subtitles[]` as an `ass` sidecar and each PGS track as a `sup`
sidecar, with the track's `title` when it has one; DVD and DVB bitmap subtitles are not carried. MP4 marks the first
embedded subtitle track as default, so clients choose subtitles from forced
flags and viewer preference rather than that flag.
Files prepared before this layout contain only the first audio track and no
subtitles, and their manifests keep describing them that way.
- Stable provider identity and integrity metadata for local validation/rescan recovery.

The client still needs to fetch artwork/subtitle bytes once while online and cache
them locally beside the media file and manifest.

### Key invariants

- **No DRM, expiry, or lease.** Already-downloaded files remain playable until the
  user deletes them or an administrator revokes the entry. Revocation asks the app to
  delete its copy at its next sync (§9.3); the server cannot reach into a device
  that never syncs.
- **Device authority is the header only.** A `device_id` in body/query is ignored.
- **Every managed asset re-checks profile access.** A download id alone never grants
  content access.
- **Client timestamps only order the caller's own progress.** A queued item's `updated_at`
  is a last-write-wins input for that profile and becomes the row's `updated_at`, which
  orders `listProgress`. The `listProgress` cursor only continues one listing; there is no
  incremental progress pull (§7.2).

---

## 2. Authentication & headers

All endpoints require authentication. Managed operations require a profile and a
device id.

| Header                               | Required when              | Notes                                                       |
| ------------------------------------ | -------------------------- | ----------------------------------------------------------- |
| `Authorization: Bearer <token>`      | Always, except below       | JWT access token or API key (`sa_...`). The direct-download routes (§4.10) also accept a `dl` link token or a `?token=` query credential instead. |
| `X-Profile-Id: <profile_id>`         | Managed ops, progress sync | Active household profile.                                   |
| `X-Silo-Device-Id: <device_id>`      | Managed downloads          | Stable per-install UUID; its presence selects managed mode. |
| `X-Silo-Device-Name: <name>`         | Optional                   | Display name. `createDownloads` takes at most 120 characters and `createDownloadSubscription` at most 256; a longer value is `422 validation_failed`. Other operations don't read it. |
| `X-Silo-Device-Platform: <platform>` | Optional                   | Example: `android`, `ios`, `tvos`.                          |

A managed-only operation called without `X-Silo-Device-Id` returns
`422 validation_failed`, and a call without `X-Profile-Id` returns
`422 validation_failed` at `header.x-profile-id`. On `createDownloads` a
missing device header is not an error: it selects the ephemeral row.

`X-Silo-Device-Id` must be sent exactly once and be a single device
identifier: letters, digits, `.`, `_`, `:` or `-`, with no comma or interior
whitespace (surrounding whitespace is ignored; each operation keeps its 128-character
bound). A repeated header line or a comma-joined value is refused with
`422 validation_failed` at `header.x-silo-device-id` before any operation runs, so a
joined value can never be stored as a device identity.

> **Warning:** any client that sends `X-Silo-Device-Id` on download routes MUST
> also send `X-Profile-Id`. A device header without a profile is rejected with
> `422 validation_failed` at `header.x-profile-id`.
> The first-party web client sends both headers globally.

---

## 3. Feature detection

Call this at login and after profile switch. Do not sniff server versions.

```http
GET /api/v2/capabilities/downloads
```

`getDownloadCapability` requires `X-Profile-Id`. It supports `If-None-Match` and
answers `304` when the caller's copy is current.

Response:

```json
{
  "revision": "opaque-capability-revision",
  "state": "available",
  "allowed": true,
  "enabled": true,
  "download_allowed": true,
  "quality_presets": [
    "original",
    "20mbps",
    "10mbps",
    "5mbps",
    "2mbps",
    "1mbps"
  ],
  "quality_options": [
    { "preset": "original" },
    { "preset": "20mbps", "bitrate_kbps": 20000, "max_height": 2160 },
    { "preset": "10mbps", "bitrate_kbps": 10000, "max_height": 1080 },
    { "preset": "5mbps", "bitrate_kbps": 5000, "max_height": 1080 },
    { "preset": "2mbps", "bitrate_kbps": 2000, "max_height": 720 },
    { "preset": "1mbps", "bitrate_kbps": 1000, "max_height": 480 }
  ],
  "transcode_enabled": true,
  "transcode_user_allowed": true,
  "season_download": true,
  "series_monitoring": true,
  "monitoring_modes": ["all", "future", "latest_season", "specific_seasons"],
  "proxy_delivery": true,
  "ordered_status": true,
  "file_delivery": true,
  "bounded_creation": true,
  "bounded_manifests": true,
  "subscription_reads": true,
  "subscription_mutations": true,
  "bounded_subscription_sync": true,
  "bulk_quality": true,
  "monitor_quality": true,
  "batch_version": true,
  "preparation_progress": true,
  "direct_download_links": true,
  "prepare_again": true,
  "revoked_removes_local": true
}
```

| Field                    | Meaning                                                                           |
| ------------------------ | --------------------------------------------------------------------------------- |
| `enabled`                | Downloads feature is enabled on the server.                                       |
| `download_allowed`       | This user may download at all.                                                    |
| `quality_presets`        | Ordered quality values this user may request now. Only offer values in this list. |
| `quality_options`        | One entry per `quality_presets` value, same order: `preset`, the video `bitrate_kbps` cap, and `max_height`, the tallest output that preset can produce on this server (for a label such as "10 Mbps · up to 1080p"). Both numbers are omitted for `original`. `max_height` already reflects the server's 4K and HEVC settings and the account's quality ceiling; the actual output can be smaller for a smaller or higher-frame-rate source or a device that decodes less. |
| `transcode_enabled`      | Server-level transcode-to-file gate.                                              |
| `transcode_user_allowed` | Per-user transcode-to-file permission.                                            |
| `season_download`        | Per-season batch downloads are available.                                         |
| `series_monitoring`      | Auto-download subscriptions are available.                                        |
| `monitoring_modes`       | Subscription modes the client may request.                                        |
| `proxy_delivery`         | Proxy redirects are configured, so the proxy-aware routes (§4.11) may answer `307`; redirects are per-request. |
| `ordered_status`         | Revision-bound status reporting (§4.3) is available.                              |
| `file_delivery`          | The native byte routes (§4.5) are available.                                      |
| `bounded_creation`       | The full native creation flow (§4.1) is available.                                |
| `preparation_progress`   | Listed preparing entries (§4.2) carry `preparation`: queue position or encode progress. |
| `bulk_quality`           | Managed series and season batches (§4.1) accept any of `quality_presets`. Without it, or without a device header, send `original`. |
| `monitor_quality`        | Monitors (§8) store a `quality`. Without it, monitors download originals and the field is absent. |
| `batch_version`          | Series and season pages (§4.1) accept `media_file_id` as a version template: each episode gets its version closest to that file. Without it, omit `media_file_id` on a batch. |
| `direct_download_links`  | `POST /api/v2/direct-download/links` (§4.10) mints profile-bound direct-download links. |
| `prepare_again`          | The server cleans up prepared files after the device finishes; the file route answers `409 prepared_file_expired` for such an entry and `POST /api/v2/downloads/{id}/prepare` (§4.12) prepares it again. |
| `revoked_removes_local`  | Administrators can revoke entries. A `revoked` entry means: delete the local copy, then delete the entry (§9.3). |
| `bounded_manifests`      | Bounded manifest and batch-manifest operations (§4.6, §4.7) are available.         |
| `subscription_reads`     | Subscription reads (§8.3) are available.                                          |
| `subscription_mutations` | Subscription create/patch/delete (§8.1, §8.3) are available.                       |
| `bounded_subscription_sync` | Bounded subscription sync (§8.2) is available.                                 |
| `revision`               | Opaque revision of this capability document.                                      |
| `state`                  | Support and configuration state, not health.                                      |
| `allowed`                | Effective answer for the calling principal: `download_allowed` and not refused by demo mode. |

`quality_presets` is always an array — `[]` (never `null`) when downloads are
disabled or the user lacks download permission — so clients can rely on
`quality_presets.length === 0` meaning "downloads unavailable for this account."

If `enabled` or `allowed` is false, hide download actions. `allowed` already folds in
`download_allowed` and the demo-mode refusal, so a non-admin on a demo server sees
`download_allowed: true` with `allowed: false`.

The registry, creation, subscription, manifest and byte-route flags are advertised
separately. Check the flag for each part of the offline flow a client uses rather
than assuming one implies the others.

---

## 4. Endpoint reference

Decimal string IDs such as `media_file_id` and `file_id` must be canonical positive
values: `"7"` is valid, while `"007"` and `"+7"` are rejected.

### 4.1 Create a download

```http
POST /api/v2/downloads
```

`createDownloads` requires `X-Profile-Id`. Send `X-Silo-Device-Id` as well for a
managed entry.

Request body:

| Field           | Type   | Notes                                                                        |
| --------------- | ------ | ---------------------------------------------------------------------------- |
| `content_id`    | string | Required. Movie or series content id.                                        |
| `episode_id`    | string | Episode content id for an episode download.                                  |
| `media_file_id` | string | Optional explicit media-file/version id, as a canonical positive decimal string. Omitted: the server picks the version (see below). On a series or season page it is a version template (see below; needs `batch_version`). |
| `quality`       | string | `original` by default, or one of `quality_presets`.                          |
| `series`        | bool   | `true` means download every episode of `content_id` at `quality`.            |
| `season_number` | int    | With `series: true`, restrict to one season. `0` is the Specials season; values outside 0 to 9999 are rejected with `422 validation_failed`. Dispatch is on field presence: omit the field entirely for a whole-series download. |
| `caps`          | object | Device decode capabilities. Important for `original` compatibility fallback. |
| `batch_id`      | string | Client-selected batch identity for a series/season traversal.                |
| `expected_revision` | int | Managed single-item guard, required on a single-item request that sends `X-Silo-Device-Id`. `0` requires an absent entry; a positive value reuses, revives or replaces the entry named by `expected_download_id`. |
| `expected_download_id` | string | The exact registry entry a positive `expected_revision` targets.      |
| `expected_entries` | object | Up to 100 episode-ID to `{id, revision}` guards for a batch page.        |

When a single download omits `media_file_id`, and for every episode of a
series or season page or a series monitor, the server picks the version from
the profile's watch history, in this order:

1. The file the profile last played for that movie or episode.
2. For an episode, the version closest to the series' most recent play within
   the profile's latest 200 progress entries, matched on edition, then
   resolution, HDR and video codec.
3. The highest resolution; equal resolutions go to the lowest file id.

Only versions the profile may play (library access and quality ceiling) are
candidates. When none of an item's versions qualify, the server picks from all
of them as above. The create, or the later file request, is then refused
unless a `quality` preset brings the download under the ceiling.

A client that shows a version to the user should send its `media_file_id`, so
the download is the file the user saw. An explicit `episode_id` or
`media_file_id` must belong to the title named by `content_id`.

On a managed single item, `expected_revision: 0` requires that no entry exists
for the title on this device. A positive value with `expected_download_id` names
the exact entry to reuse, revive or replace; a stale revision returns `409` before
newer bytes are replaced, and a lost database compare-and-set never reports a
different winner as the requested target. Without a device header, creation keeps
the account's ephemeral transfer flow and refuses revision guards.

When the capability reports `batch_version`, a series or season page also
accepts `media_file_id`: an episode file of the same series that serves as a
version template. Each episode then gets its version closest to that file,
matched on edition, then resolution, HDR and video codec, with the highest
resolution, closest bitrate or file size to the template, and lowest file id
breaking ties; watch history is not read. A file that is missing,
belongs to another title, or sits in a library the profile can't open is
`404 not_found`. Each episode chooses only among the versions the profile may
play, as an automatic pick does, so the template's own episode gets the template
file only when it is within the profile's quality ceiling or no other version
is. `quality` still applies on top of the chosen source. Like `quality`, the template applies to
entries the page registers; existing managed entries keep their file unless an
`expected_entries` guard names them. Without `batch_version`, a series page
with `media_file_id` is `400 malformed_request`.

Capabilities mirror streaming playback caps:

```json
{
  "caps": {
    "codecs_video": ["h264", "hevc"],
    "codecs_audio": ["aac", "ac3"],
    "audio_passthrough_codecs": ["ac3", "eac3"],
    "containers": ["mp4", "mkv"],
    "max_resolution": "1080p",
    "hdr": false
  }
}
```

`caps` fields. When `caps` is sent, the members marked Required must be present;
without them the request fails with `422 validation_failed`.

| Field                      | Type     | Notes                                                                                                   |
| -------------------------- | -------- | ------------------------------------------------------------------------------------------------------- |
| `codecs_video`             | string[] | Required. Flat list of video codecs the device can decode.                                              |
| `codecs_audio`             | string[] | Required. Flat list of audio codecs the device can decode.                                              |
| `audio_passthrough_codecs` | string[] | Codecs the connected sink accepts bit-exact.                                                            |
| `containers`               | string[] | Required. Containers the device can open.                                                               |
| `max_resolution`           | string   | Required. Coarse device ceiling (`480p`…`2160p`). See the note under detailed evidence below.           |
| `hdr`                      | bool     | Required. Whether the display can present HDR.                                                          |
| `client_features`          | string[] | Optional protocol-v3 feature tokens, e.g. `software_video_decode_v1`. Same vocabulary as playback start. |
| `video_evidence`           | string   | Optional provenance of the video facts: `declared`, `platform_attested`, or `exact`.                    |
| `video_decode`             | object[] | Optional per-decoder entries; same shape and bounds as the protocol-v3 `video_decode[]`.                |

The last three fields are additive and optional. They carry the same meaning as
on the v3 playback start request — see
[docs/architecture/playback-protocol-v3.md](architecture/playback-protocol-v3.md)
— and download creation accepts exactly the shapes playback accepts:

- Flat lists alone, with or without `video_evidence`, are always valid. A
  `declared` payload and a payload carrying only `client_features` both resolve
  from the flat codec lists.
- `video_decode` entries are only honoured at `video_evidence` of `exact` or
  `platform_attested`, because no weaker tier can validate them. Sending
  `video_decode` entries with `declared`, or with `video_evidence` omitted, is a
  partial opt-in the server will not silently ignore: it returns
  `400 malformed_request`, as does an unknown `video_evidence` value. Malformed
  entries (empty `codec`, negative bounds, oversized lists) are rejected with
  `400 malformed_request` at any tier.

When a strict tier does supply entries, they decide whether a particular
original file is safe to hand over as-is, and they supersede the coarse
`max_resolution` ceiling — a `max_width: 3840` hardware entry preserves a 4K
original even when `max_resolution` says `1080p`. If the file's stored probe
metadata is too sparse to check against those bounds (missing bit depth,
dimensions, frame rate, or bitrate), the server falls back to the flat codec
lists rather than forcing a transcode of an original-quality download.

Every create answers `202 Accepted` with `{items, skipped, page}` and an optional
`batch_id`. A single-item request returns one entry in `items`:

```json
{
  "items": [
    {
      "id": "dl_01H...",
      "content_id": "mv_123",
      "media_file_id": "4567",
      "device_id": "device-uuid",
      "file_size": 8589934592,
      "bytes_sent": 0,
      "kind": "queued",
      "status": "ready",
      "quality": "original",
      "effective_quality": "original",
      "delivery_format": "original",
      "target_bitrate_kbps": 0,
      "revision": 1,
      "created_at": "2026-06-19T16:04:05Z"
    }
  ],
  "skipped": [],
  "page": { "has_more": false }
}
```

Readiness behavior:

- Direct original rows are `ready` immediately.
- Compatibility remux or bitrate transcode rows are `preparing` until the artifact
  completes, then `ready`.
- If an equivalent artifact already exists, the row may be `ready` immediately.

A series or season request sends `series: true`, a client-selected `batch_id` and an
optional `season_number` (zero selects Specials). It returns one bounded page:

```json
{
  "batch_id": "b_...",
  "items": [
    {
      "id": "dl_...",
      "batch_id": "b_...",
      "content_id": "sr_123",
      "episode_id": "ep_1",
      "media_file_id": "4567",
      "status": "ready",
      "quality": "original",
      "effective_quality": "original",
      "delivery_format": "original",
      "revision": 1
    }
  ],
  "skipped": [{ "episode_id": "ep_missing", "reason": "no_file" }],
  "page": { "has_more": true, "next_cursor": "opaque" }
}
```

The `limit` query defaults to 50 and is capped at 100 examined episodes. Keep batch,
content, season, quality and device/profile identity unchanged while following
`page.next_cursor` through the `cursor` query, and continue through empty `items`
while `page.has_more` is true.

A batch with a bitrate `quality` registers prepared rows that start `preparing`,
like a single prepared download. An episode the preset cannot reach is listed in
`skipped` with reason `quality_unavailable`, next to `no_file` for an episode
without a local file.

Batch pages preserve existing managed entries by default, including their chosen
bytes, completion or terminal status, revision and previous batch membership. Use
`expected_entries` to replace or revive specific episodes on a page. A guard with
revision `0` requires absence and omits `id`; a positive revision requires the exact
registry ID, so a deleted-and-recreated entry cannot inherit old replacement
authority. Newly registered entries share the requested `batch_id`; returned
entries carry their actual batch identity, so fetch an individual manifest for a
reused entry that belongs to an earlier batch. The traversal reads the live
catalog, so an episode inserted behind the cursor appears only on a later request.

Creation is **non-retryable**: it has no durable receipt and does not promise atomic
application of every replacement in a page. After an uncertain response, reconcile
the registry and make an explicit new request for unresolved work rather than
replaying or refreshing revision guards. This also prevents duplicate ephemeral
transfers.

Creation errors come from three layers:

- Schema validation answers `422 validation_failed` with the member in
  `errors[].location`: a missing `content_id`, a `quality` outside the enum, a
  `season_number` out of range, a missing required `caps` member, or an oversized
  device header.
- The handler's own checks answer `400 malformed_request`: a non-canonical
  `media_file_id`; invalid `caps.video_decode` or `caps.video_evidence`; more than
  100 or a malformed `expected_entries` guard; an `expected_revision` and
  `expected_download_id` pair that disagree; a revision guard without a device
  header; batch fields without `series: true`; a managed single item without
  `expected_revision`; a series page without `batch_id` or with `episode_id` or
  `expected_revision`.
- The download service answers `403 permission_denied` when downloads are off, the
  account may not download, or a bitrate preset needs transcoding the account or
  server does not allow; `404 not_found` when the title is out of reach or a series
  has no downloadable episodes; `422 validation_failed` at `body.content_id` when a
  series request names something that is not a series; `409 conflict` when a
  revision guard lost; `429 rate_limited` at the concurrent cap or period quota;
  `501 capability_unsupported` when the server cannot prepare the requested quality
  or format (including a bitrate preset on a batch without a device header); and
  `503 dependency_unavailable` when preparation capacity or capability discovery is
  temporarily unavailable, in which case the same request may succeed later.

### 4.2 List downloads

```http
GET /api/v2/downloads
```

With `X-Silo-Device-Id`, returns that profile and device's managed entries. Without
it, returns the account's ephemeral web rows whose title the requesting profile may
open. Rows the profile may not open take no part in paging: a page holds `limit`
entries whenever `page.has_more` is true, and a cursor never points at such a row.
The server reads only a bounded number of rows past them for one page, about 2,000;
a profile behind a longer run sees the list end there.

Response:

```json
{
  "items": [
    /* download entries */
  ],
  "page": { "has_more": false }
}
```

The default `limit` is 50 and the maximum is 100. Entries sort by creation time and
ID, descending. Cursors bind account, profile, policy and device; pass
`page.next_cursor` back as `cursor` and finish every page before reconciling absent
entries. Use this to poll for `ready` and reconcile entries on app launch.

### 4.3 Confirm local state

```http
PATCH /api/v2/downloads/{id}
```

Managed-only; `X-Silo-Device-Id` is required. The body is a revision-bound status
event:

```json
{
  "status": "completed",
  "updated_at": "2026-01-02T03:04:05.000Z",
  "revision": 1
}
```

Capture `updated_at` when local state changes, and retain both the timestamp and the
revision when retrying. `status` is `downloading` or `completed`. The server keeps
`updated_at` as reported when it is at most two minutes ahead of its own clock, the
same skew progress sync allows, so device clock drift does not refuse a report; a
later timestamp returns `400 malformed_request`. The response is `200` with the
current `DownloadEntry`, whose optional `status_event_at` names the latest accepted
event for the current revision.

An older or equal event returns the current entry without changing it. A different
revision returns `409`: reload the registry and reconcile the new bytes instead of
rewriting the old event's revision. Reports cannot promote failed or revoked entries
into completion, and a `downloading` report for a `preparing` entry returns `404`. A
`completed` report for a `preparing` entry at the same revision applies: the server
returns an in-flight entry to `preparing` when it loses the prepared file, and a
device that fetched the whole file before then still holds it. Send the completion
even when the registry shows the entry preparing again. The body is limited to 4 KiB.

Replacing an entry increments its revision and clears its last event timestamp, so
an event for a previous version cannot cross the revision boundary.

### 4.4 Delete a download

```http
DELETE /api/v2/downloads/{id}
```

Deletes the managed entry owned by `(account, profile, header device)` or cancels an
ephemeral transfer, and returns a bodyless `204`. Missing or incorrectly scoped
entries return `404`, as does an ephemeral row whose title the requesting profile
may not open; that row is left unchanged. The client is responsible for deleting
local files.

Deleting a `revoked` entry is how the app confirms it removed its copy; the server
records that in the administrator's history.

Deleting an episode of a series this device monitors also stops that monitor from
registering the episode again. Creating a download for the episode, its season or its
series re-allows it. Deleting the monitor, or creating it again, forgets these
deletions (section 8).

### 4.5 Serve the media file

```http
GET /api/v2/downloads/{id}/file
HEAD /api/v2/downloads/{id}/file
```

Streams either the source file or the prepared artifact. Range requests are
supported for resumable/background downloads.

The file is offered under a name built from its title, such as `Heat (1995).mkv`
or `Severance - S01E02 - Half Loop.mkv`, with the delivered file's extension. Only
a viewer who may see file names (see
[File paths and names](catalog-api.md#file-paths-and-names)) gets the file's own
name. The same name goes into `Content-Disposition` whether the API or a proxy
serves the bytes. `HEAD` is accepted like
`/direct-download`: it returns the same headers with no body so clients can
probe size and resumability before issuing ranged `GET`s.

For an ephemeral row, a `HEAD` leaves the row's status unchanged, even when it
fails. Only a `GET` whose response carries the whole file (a complete `200`, or one
`206` range spanning every byte) marks the row `completed`. A partial range, `304` or
`416` leaves its status as it was.

An ephemeral original row moves from `queued` to `downloading` on its first `GET`,
and its row keeps a five-minute lease that decides whether the row is still
servable. A `GET` renews that lease when it starts and every minute while it
sends; a `HEAD` does not. A later `GET` within five minutes of the last renewal
continues the transfer. After that the row is marked `failed` and refused with
`409 conflict`. A prepared (remux or transcode) ephemeral row has no lease: it
stays `ready` until a whole-file response completes it. Every `GET` — managed or
ephemeral — separately holds a concurrent download slot while bytes are sent; see
[Download limits](#download-limits).

Common responses:

- `200` or `206`: media bytes. Multipart ranges and `416` follow ordinary HTTP
  semantics, as do conditional requests and bodyless `HEAD` metadata.
- `409 prepared_file_expired`: the entry finished and the server has since cleaned
  up its prepared file. Call `POST /api/v2/downloads/{id}/prepare` (§4.12), wait for
  `ready`, then fetch again.
- `409 conflict`: the entry is revoked or otherwise not servable.
- `404`: entry/content missing or outside profile access.
- `429 rate_limited`: the account has reached its concurrent download limit or
  period quota. Carries `Retry-After` (`30` seconds for the concurrent limit,
  `3600` seconds for the period quota) and sends none of the file; wait, keep any
  partial file, and retry. `HEAD` takes no slot and is not refused.
- A `preparing` artifact is not servable yet; wait for `ready`.

Managed requests recheck current policy, account/profile/device ownership, content
access, and the selected source or prepared artifact's file restrictions. Serving
uses the existing per-user bandwidth and rolling write-deadline behavior. A failure
before the body starts is a problem document; a failure after bytes have been
written aborts the stream and never appends JSON.

### 4.6 Offline manifest

```http
GET /api/v2/downloads/{id}/manifest
```

Managed-only; the current profile and device identity are required. Fetch when the
entry reaches `ready`, store it beside the media file, and use it for offline
playback UI. Each encoded manifest is limited to 1 MiB; a larger one returns `413`
rather than silently truncating fields or arrays.

`marker_segments` contains every effective marker occurrence for the downloaded
file as `{kind, start_seconds, end_seconds}`, ordered by source time. It is empty
when no markers exist. Kinds are `intro`, `credits`, `recap`, and `preview`;
repeated kinds remain separate ranges, so offline players must not skip the gaps
between them. The existing singular marker fields remain available.

An individual manifest request may populate that file's markers after access
checks, with a five-second provider budget and existing markers as a fallback.
Batch manifest requests use stored markers and do not trigger provider lookups.

### 4.7 Batch manifests

```http
GET /api/v2/downloads/batches/{batch_id}/manifests
```

Managed-only. Returns one bounded page of manifests for ready/servable entries in a
series or season batch owned by the calling device.

```json
{
  "items": [
    /* OfflineManifest */
  ],
  "skipped": [{ "download_id": "dl_...", "reason": "not_found" }],
  "page": { "has_more": true, "next_cursor": "opaque" }
}
```

`limit` defaults to 3 and is capped at 10 examined registry rows, so a page holds at
most ten complete manifests. Continue with `page.next_cursor` while `page.has_more`
is true, even when `items` is empty — skipped rows still advance the cursor. Cursors
bind the account, profile, access policy, device and batch, and source rows sort by
creation time and ID descending. This is live paging, so reconcile only after a
complete successful scan.

One unbuildable episode (deleted from the catalog, access-filtered, revoked)
does not fail the whole batch: it lands in `skipped` and the remaining
manifests are still delivered. `skipped` is always present, `[]` when nothing was
skipped. Metadata shared by the batch's episodes is built once per page.

| Reason      | Meaning                                                             |
| ----------- | -------------------------------------------------------------------- |
| `revoked`   | The row is revoked and no longer servable.                            |
| `not_found` | The row or its content is missing or outside profile access.          |
| `error`     | The server failed to build this manifest; safe to retry later.        |
| `too_large` | The manifest exceeds the 1 MiB per-manifest bound.                    |

Clients should drop or refresh local entries whose manifests come back
`not_found`.

Use this after a batch download if the client wants to fetch metadata for the
whole batch in one request.

### 4.8 Artwork proxy

```http
GET /api/v2/downloads/{id}/artwork/{kind}
```

`kind` is `poster`, `backdrop`, `logo`, or `series_poster`, and
`X-Silo-Device-Id` is required. `series_poster` exists only for episode entries and
serves the parent series poster; access to the series is checked as well. The
manifest's `artwork_urls` point here. Fetch each available image once while online
and cache the bytes locally. Artwork and subtitle assets are whole-object,
privately cached deliveries; they do not advertise byte ranges.

When the artwork store fails, times out, or answers 429 or 5xx, the route returns
`503 dependency_unavailable` with `Retry-After: 5`; retry the same request later.
Other failures, such as `404 not_found`, won't succeed on a retry.

### 4.9 Subtitle proxy

```http
GET /api/v2/downloads/{id}/subtitles/{ref}
```

`ref` comes from `subtitles[].fetch_url` and encodes `external:{index}`,
`embedded:{ordinal}`, or `downloaded:{id}`; `X-Silo-Device-Id` is required.
`embedded` refs name an embedded ASS/SSA or PGS track by subtitle ordinal and
return the complete track, as an ASS script or a `.sup` elementary stream,
extracted from the source file.
A malformed ref returns `400 malformed_request`. Current content access is checked
before asset delivery, and downloaded-subtitle ownership must match the entry's
media file.

A `downloaded` or `external` subtitle is delivered with its timing correction
applied, so its bytes change when someone syncs or adjusts its timing (and an
`external` one also when the file on disk changes). Its response carries
`Cache-Control: private, no-cache` and a strong `ETag` that changes with the
delivered bytes; send it back in `If-None-Match` to get `304 Not Modified`
while they are unchanged.

### 4.10 Direct download

```http
GET /api/v2/direct-download?file_id={id}
HEAD /api/v2/direct-download?file_id={id}
```

Browser/web convenience path. It is synchronous and original-only. Mobile clients
should use managed `POST /api/v2/downloads` plus `/api/v2/downloads/{id}/file`.
`file_id` is a canonical positive decimal string; `format` may be absent, empty, or
`original`. Duplicate and unknown query parameters return `422`. A request creates
no managed download, prepared file or playback session.

Every request applies authentication, the demo gate, the household profile rule,
the account's download policy, catalog and file access, and the download quality
ceiling against the original's resolution (`403` above it). A `GET` also counts
toward the account's concurrent download limit and period quota (see
[Download limits](#download-limits)): over either limit it answers
`429 rate_limited` with `Retry-After` (`30` seconds for the concurrent limit,
`3600` seconds for the period quota) and sends none of the file. `HEAD` takes no
slot and is not refused. A success carries `Content-Disposition`, the original
MIME type, `Content-Length` and `Last-Modified`, with ranges, `206`, conditional
`304` and bodyless `HEAD`. A missing file is `404`, and a `416` keeps
`Content-Range`. A failure after bytes have been sent aborts the stream; neither
partial bytes nor a lost response prove completion.
The Jellyfin-compatible `/Items/{id}/Download` route serves through the same
path and rules; see [jellycompat-api.md](jellycompat-api.md). So does the
Audiobookshelf-compatible (beta) `/api/items/{id}/file/{ino}/download` route,
except that book downloads are exempt from the concurrent and period download
limits because one book can span many files; it answers `403` when policy or
access refuses, and its sign-in and `/me` user object report the outcome as
`permissions.download`. Its bare `/api/items/{id}/file/{ino}`
route is a stream, as in Audiobookshelf itself, and plays without download
permission. An account that may not download cannot open an Audiobookshelf RSS
feed, and an open feed answers `404` once its owner may no longer download. An
Audiobookshelf media item share's `/public/share/{slug}/download` answers `403`
unless the share allows downloads and its owner may download now.

A browser navigation cannot send headers, so it opens a short-lived link
instead. Mint one with an ordinary profile-scoped request:

```http
POST /api/v2/direct-download/links
X-Profile-Id: {profile}
X-Profile-Token: {pin proof, for a locked profile}

{"file_id": "42"}
```

```json
{
  "url": "/api/v2/direct-download?dl=…&file_id=42",
  "proxy_url": "/api/v2/direct-download-proxy?dl=…&file_id=42",
  "expires_at": "2026-01-01T00:05:00Z"
}
```

`createDirectDownloadLink` requires `X-Profile-Id`, and the PIN proof for a
locked profile. It authorizes the file the way the download itself does: the
download policy, then catalog and file access under the profile's limits, then
the download policy's quality ceiling against the original's resolution, and
finally the account's concurrent download limit and period quota (without taking
a slot). A file the profile cannot see, or that does not exist, is `404`; a
refused download policy, including an original above the download quality
ceiling, is `403 permission_denied`; an account over either download limit gets
`429 rate_limited` with `Retry-After` (`30` seconds for the concurrent limit,
`3600` seconds for the period quota). API keys get `403`, since a link is bound
to a login session; they call direct download with their key instead. Nothing is
served or recorded. The URLs are server-relative; use `proxy_url` only when
`proxy_delivery` is true.

The `dl` link token authorizes one file, as the profile that minted it, for
five minutes. It is checked when a request arrives, so a transfer that started
in time may run longer. The direct-download routes authorize the request again
under that profile's limits; any `X-Profile-Id` or `X-Profile-Token` header is
ignored. An expired or altered link is `401 invalid_token`, a link for another
`file_id` is `403 permission_denied`, and a link whose login session was
revoked is `401 session_expired`. When the session cannot be checked because
its store is unavailable, the answer is `503 dependency_unavailable` with
`Retry-After`, as for any other credential. A link is accepted only as `dl` on
these routes, never as a bearer credential. Do not send `dl` together with
`token`: the link is checked first, so an invalid one is still `401`, and a
valid one is refused with `422`.

Without a link, the routes keep the existing credentials: the `Authorization`
header, or the session access token as a `?token=` query parameter. On an
account where any profile has a PIN, a rating ceiling, an advisory-age limit or
library restrictions, such a request must also send `X-Profile-Id`; without it
the answer is `422 validation_failed` at `header.x-profile-id`, the household
rule in [the API contract](architecture/api-contract.md). So a `?token=` URL
works only on accounts whose profiles are all unrestricted. API keys are exempt.

The web client's version picker mints a link with the current account, profile
and PIN authority, probes it once with `HEAD`, and opens the same URL in the
browser only while that authority and selection are still current. A closed or
replaced picker, or a profile change, cancels a late launch.

> **Security note:** treat direct-download URLs as secrets until they expire —
> they end up in browser history and proxy logs. A `?token=` URL carries the
> session access token itself; prefer a link.

### 4.11 Distributed proxy delivery

`proxy_delivery` on the capability response reports whether the proxy-aware
routes can redirect to a proxy node. The routes always exist:

```http
GET  /api/v2/downloads/{id}/file-proxy
HEAD /api/v2/downloads/{id}/file-proxy
GET  /api/v2/direct-download-proxy?file_id={id}
HEAD /api/v2/direct-download-proxy?file_id={id}
```

When it is `false`, they serve directly. `true` does not mean every request
redirects. A proxy-aware route returns `307` to a proxy node when one is eligible for that
file, and otherwise serves bytes directly with the same status-code contract as
the non-proxy route. Files no proxy node can reach and
`/downloads/{id}/file-proxy` requests without a device header are never
redirected. Bandwidth-limited downloads (server-wide or per-user) are redirected
like any other: the proxy pays for their bytes from the same budget
([download budget](architecture/proxy-nodes.md#download-budget)). Clients must
follow the redirect or accept the direct response; they cannot assume either.

Callers cannot supply a path or proxy URL: the server authorizes the request,
then picks a target and mints a short-lived signed proxy URL for it. The URL works
only on the proxy it names; another proxy answers `403`, and the named proxy
answers `503` while it cannot confirm its own identity. Request the download
from the API again in either case. A failed proxy
preflight falls back to a freshly authorized direct serve. A `307` is not proof of
delivery, and an issued proxy token keeps its own expiry and revocation limits.

Clients preserve the original method and `Range` headers when following the
redirect. The plain `/file` and `/direct-download` routes never redirect. When a
prepared artifact for `/downloads/{id}/file` lives on a transcode node, the API
relays it; the client sees an ordinary direct response. `/direct-download`
serves source files only and has no artifact case.

Treat proxy delivery as an advertised capability, not something inferred from a
server version.

### 4.12 Prepare a finished download again

```http
POST /api/v2/downloads/{id}/prepare
```

Managed-only; `X-Silo-Device-Id` is required. Available when the capability reports
`prepare_again`.

The server keeps a remux or transcode file only while some download still needs it,
plus a short cache period (`download.artifact_cache_hours`, 72 hours by default).
After a device finishes, its copy is the one that matters, so the server may delete
its own. A device that needs the bytes again (it lost its copy, or a transfer resumes
after the cache period) gets `409 prepared_file_expired` from the file route and calls
this operation.

The response is `200` with the current `DownloadEntry`. A finished entry, or one
its device was still transferring, whose file expired returns to `preparing` and
becomes `ready` like a new download, with the same `revision`, because the recipe is
unchanged. An entry whose file is still on the
server, an `original` entry (served from the source), and one already preparing come
back unchanged. A `revoked`, `failed`, or `cancelled` entry answers `409 conflict`;
create a new download instead. Returning to `preparing` counts toward the account's
concurrent download cap like a new download (`429 rate_limited` when at the cap), and a
transcode entry answers `501 capability_unsupported` when transcoding is now off. The
operation is idempotent.

---

## 5. Download row shape

| Field                 | Type   | Notes                                                                  |
| --------------------- | ------ | ---------------------------------------------------------------------- |
| `id`                  | string | Opaque download id.                                                    |
| `content_id`          | string | Movie or series id.                                                    |
| `episode_id`          | string | Present for episode rows.                                              |
| `batch_id`            | string | Present for series/season batch members.                               |
| `device_id`           | string | Present on managed entries.                                            |
| `media_file_id`       | string | Selected media file/version, as a canonical positive decimal string.   |
| `file_size`           | int64  | Bytes; may be an estimate while preparing.                             |
| `bytes_sent`          | int64  | Set to `file_size` when an ephemeral row completes; not a live transfer counter. Managed rows report 0. |
| `kind`                | string | `direct` or `queued`.                                                  |
| `status`              | string | Lifecycle state.                                                       |
| `quality`             | string | Requested public quality.                                              |
| `effective_quality`   | string | Actual quality delivered after compatibility fallback.                 |
| `delivery_format`     | string | `original`, `remux`, or `transcode`.                                   |
| `target_bitrate_kbps` | int    | `0` for original/remux; the transcode's video bitrate cap (at most the preset's). |
| `revision`            | int    | Increments when an existing managed row is replaced with a new target. |
| `created_at`          | string | RFC3339.                                                               |
| `completed_at`        | string | Present once completed.                                                |
| `status_event_at`     | string | Latest accepted client status event for the current revision.          |
| `preparation`         | object | Listed `preparing` entries only, when the capability reports `preparation_progress`. See below. |

`preparation` says where a preparing entry's file is in the server's preparation
queue:

| Field               | Type   | Notes                                                                                  |
| ------------------- | ------ | -------------------------------------------------------------------------------------- |
| `state`             | string | `queued`, `running`, `retrying` (an attempt failed; the job waits out its backoff), or `paused` (an administrator paused the job; it isn't claimed until resumed). |
| `queue_position`    | int    | While `queued`: 1-based place among every queued preparation on the server, in claim order. |
| `progress`          | number | While `running` and the encode keeps reporting it: encoded fraction, 0 to 1. Omitted once reports stop for 30 seconds. |
| `remaining_seconds` | int    | While `running`: estimated seconds left at the encode's reported speed.               |

`GET /api/v2/downloads` attaches it; other answers that return an entry do not.
Each server node refreshes these values at most every 5 seconds, so polling more
often than that returns the same numbers.
It is absent when the job has already finished or failed but the entry's status
has not caught up, and when progress cannot be read; a client then shows a plain
preparing state.

Managed lifecycle:

```text
original:              ready -> downloading -> completed
compat/remux:          preparing -> ready -> downloading -> completed
bitrate/transcode:     preparing -> ready -> downloading -> completed
revoked:               any -> revoked (administrator)
prepared again:        completed -> preparing -> ready -> downloading -> completed
server file lost:      ready | downloading -> preparing -> ready -> downloading -> completed
late completion:       preparing -> completed (same revision, after a lost file)
failed artifact job:   preparing -> failed
device signed out:     preparing | ready | downloading -> failed (14 days unseen, prepared files only)
```

Direct original rows are `ready` immediately; remux and transcode rows start at
`preparing` and become `ready` when the artifact completes. `failed` means the
artifact job exhausted its retries, or the server stopped keeping the file for a device
that was signed out. Create the download again to restart it. `revoked` means an administrator revoked the
entry (§9.3). `completed` returns to `preparing` only when the device asks for an
expired file again (§4.12). An entry still `ready` or `downloading` returns to
`preparing` when the server finds its prepared file missing and prepares it again.
`downloading` and `completed` are set by the client via `PATCH`.

---

## 6. OfflineManifest shape

Manifests are stable and safe to persist offline.

```json
{
  "download_id": "dl_...",
  "content_id": "mv_123",
  "type": "movie",
  "revision": 1,
  "quality": "original",
  "effective_quality": "original",
  "delivery_format": "original",
  "target_bitrate_kbps": 0,
  "media_file_id": "4567",
  "file_size": 8589934592,

  "title": "Example Movie",
  "year": 2024,
  "overview": "...",
  "runtime": 120,
  "content_rating": "PG-13",
  "genres": ["Drama"],

  "poster_thumbhash": "iQ...",
  "backdrop_thumbhash": "iA...",
  "artwork_urls": {
    "poster": "/api/v2/downloads/dl_.../artwork/poster",
    "backdrop": "/api/v2/downloads/dl_.../artwork/backdrop",
    "logo": "/api/v2/downloads/dl_.../artwork/logo"
  },

  "container": "mp4",
  "codec_video": "h264",
  "codec_audio": "aac",
  "resolution": "1080p",
  "hdr": false,
  "duration_seconds": 7200,
  "selected_audio_track_index": 0,
  "audio_tracks": [
    {
      "index": 0,
      "language": "en",
      "codec": "aac",
      "channels": 6,
      "default": true
    }
  ],

  "chapters": [
    {
      "index": 0,
      "title": "Cold Open",
      "start_seconds": 0,
      "end_seconds": 142.5,
      "thumbnail_thumbhash": "iC..."
    }
  ],
  "intro": { "start": 60.0, "end": 90.0 },
  "credits": { "start": 7100.0, "end": 7200.0 },
  "marker_segments": [
    { "kind": "intro", "start_seconds": 60.0, "end_seconds": 90.0 },
    { "kind": "credits", "start_seconds": 7100.0, "end_seconds": 7200.0 }
  ],

  "subtitles": [
    {
      "language": "en",
      "format": "srt",
      "forced": false,
      "hearing_impaired": false,
      "external": true,
      "fetch_url": "/api/v2/downloads/dl_.../subtitles/external:0",
      "file_size": 41234
    }
  ],

  "stable_identity": {
    "stable_type": "movie",
    "provider_ids": { "tmdb": "12345", "imdb": "tt1234567" }
  },
  "integrity": {
    "expected_bytes": 8589934592,
    "media_file_hash": "sha256-or-scanner-hash",
    "metadata_etag": "opaque-server-value"
  },

  "manifest_version": 3,
  "generated_at": "2026-06-19T16:05:00.000Z"
}
```

Notes:

- A native manifest is `manifest_version: 3`, carries a string `media_file_id`, a
  millisecond UTC `generated_at`, and authenticated `/api/v2/downloads/...` artwork
  and subtitle references.
- Artwork and subtitle URLs are authenticated proxy paths on this server. Fetch
  them once while online and cache the bytes locally.
- Thumbhash fields are inline placeholders for fast offline UI rendering.
- For an episode, `poster` and `poster_thumbhash` are the episode still and
  `backdrop` is the series backdrop. The series poster arrives separately as
  `series_poster_thumbhash` and `artwork_urls.series_poster`, present only on
  episode manifests; use it for series-level screens such as a downloaded
  series' header.
- `stable_identity` is for rescan recovery when a server-side `content_id` changes.
- `integrity.expected_bytes` should match the local media file size after download.
- `revision` should match the download row revision. If a row revision increases,
  refresh the media file and manifest.
- `subtitles[].revision` is present on downloaded (`downloaded:{id}`) and
  external (`external:{index}`) subtitles; an external subtitle that cannot be
  read has none. It is an opaque string that changes whenever that subtitle's
  delivered bytes can change: a timing correction, an external file edited
  on disk, or a change in how the server decodes subtitle text to UTF-8. When a refreshed manifest shows a different value than the one
  stored with the cached file, re-fetch that subtitle. An external subtitle's
  `file_size` is the size of its delivered bytes.
- Optional fields are omitted when empty; clients should treat absent values as
  "not set."

---

## 7. Progress reconciliation

### 7.1 Flush queued progress

```http
POST /api/v2/sync/progress
```

`syncProgress` requires `X-Profile-Id`. Positions and durations are integer
milliseconds. Include `updated_at` on each item so offline queued events keep their
ordering, and an optional `client_ref` to correlate results.

```json
{
  "items": [
    {
      "media_item_id": "mv_123",
      "position_ms": 1830500,
      "duration_ms": 7200000,
      "updated_at": "2026-06-19T14:55:12Z"
    }
  ]
}
```

Response (`200`):

```json
{
  "items": [{ "index": 0, "media_item_id": "mv_123", "status": "success" }],
  "summary": { "total": 1, "succeeded": 1, "failed": 0 }
}
```

Each result carries its request `index`. A failed item has `"status": "failure"`
and a `failure` object instead.

V2 progress uploads, including offline and forced writes, require access to open
the item. When both library membership and file rows are gone, a profile with
unrestricted library access can update a movie or show only if its own History
still shows that title. Episodes follow their show. Another profile's history or
progress alone does not qualify. Rejected entries return "Catalog item not
found." and others proceed.

Server behavior:

- An `updated_at` more than 2 minutes ahead of server time is replaced with the
  server time. A malformed `updated_at` fails the whole request with
  `422 validation_failed` rather than being treated as "now".
- Completion is calculated by server watched-threshold logic.
- Completed is a one-way latch; a lower later position does not unwatch an item.
  A completion older than the stored progress still marks the item watched and
  leaves the newer resume position in place, unless the item was marked unwatched
  or removed from history after it. For a movie or episode split into parts, an
  older completion may be the end of another part. The PostgreSQL user store
  always ignores it. The SQLite store ignores it while the stored progress says
  which part it is in, which progress from an offline play doesn't. PostgreSQL
  also ignores it for an audiobook, whose completion Audiobookshelf clients can
  undo.

### 7.2 Read server progress

```http
GET /api/v2/progress
```

`listProgress` requires `X-Profile-Id` and lists the acting profile's watch
progress, newest change first. Optional `status` (`in_progress` or `completed`) and
`library_id` narrow the result. Entries the profile cannot open are left out: items
outside its library access or rating ceiling, and items removed from the catalog, whose
stored progress outlives them.

Response:

```json
{
  "items": [
    {
      "media_item_id": "mv_123",
      "position_seconds": 1830.5,
      "duration_seconds": 7200,
      "completed": false,
      "updated_at": "2026-06-19T14:55:12Z"
    }
  ],
  "page": { "has_more": true, "next_cursor": "opaque" }
}
```

There is no incremental progress pull. `cursor` only continues this listing: pass
`page.next_cursor` as `cursor` while `page.has_more` is true, and treat it as
opaque. The listing runs from newest to oldest, the last page has no
`next_cursor`, and a cursor is bound to the profile's current access policy, so
do not keep one for the next sync.

To pick up changes from other devices after reconnecting, read the listing
without `status` or `library_id` from the first page (no `cursor`) until
`page.has_more` is false. Do not stop early at entries older than the last sync:
`updated_at` is the event time the device reported (replaced with server time
only when it is more than two minutes ahead), so a late offline flush from
another device can sort behind that point. The listing is live, not a snapshot:
a row another device writes while you page can sort ahead of the cursor and be
missing from that pass, so a row absent from one read is not proof that it was
deleted.

When `getProgressBootstrapCapabilities` reports `available`, take a
full-replacement snapshot from the [progress bootstrap API](progress-api.md)
instead. It is captured at one point in time, so it is authoritative for
removals.

---

## 8. Series monitoring

Series monitoring is a device-scoped opt-in to keep a series downloaded on this
device. It is client-driven: there is no server background worker. Call sync on
app open or background refresh, then pull entries from `GET /api/v2/downloads`.

All subscription endpoints are managed-only.

### 8.1 Create

```http
POST /api/v2/downloads/subscriptions
```

```json
{
  "series_id": "sr_55",
  "mode": "latest_season",
  "delete_watched": true,
  "max_storage_bytes": 21474836480
}
```

| Field               | Type   | Notes                                                                               |
| ------------------- | ------ | ----------------------------------------------------------------------------------- |
| `series_id`         | string | Required.                                                                           |
| `mode`              | string | Required. `all`, `future`, `latest_season`, or `specific_seasons`.                  |
| `season_numbers`    | int[]  | Required for `specific_seasons`.                                                    |
| `delete_watched`    | bool   | Required. Client deletes finished episodes; sync skips episodes the profile has finished. |
| `max_storage_bytes` | int64  | Required. `0` means unlimited. Client-enforced hard cap; server soft-gates auto-registration. |
| `quality`           | string | Optional, `original` by default. One of `quality_presets`; needs `monitor_quality`. |

The response is the persisted monitor with its `etag` validator. If this device
already monitors that series, its current options and paused state are returned
unchanged, and the episodes this device deleted under it (4.4) become eligible
again. There is no durable creation receipt: do not automatically replay an
uncertain create; reconcile the monitor list first, then sync explicitly.

### 8.2 Sync

```http
POST /api/v2/downloads/subscriptions/sync
```

Call this explicitly after creating, resuming, or widening a monitor. The body is
`{"subscription_id":"...","etag":"..."}` and the profile and device headers are
required.

```json
{
  "subscription_id": "sub_...",
  "registered": 3,
  "examined": 50,
  "page": { "has_more": true, "next_cursor": "opaque" }
}
```

`limit` defaults to 50 and is capped at 100 examined episodes. Pass
`page.next_cursor` as the next request's `cursor`, retaining the monitor validator,
and continue while `page.has_more` is true even when `registered` is zero. Iterate
the bounded monitor list to sync every monitor.

Sync checks series access and current options, prepares bounded metadata, then
rechecks the monitor under its transaction lock before registration. Registration
and storage accounting run in that transaction. A changed monitor returns `409` and
requires a fresh monitor read before a new sync. Repeating a page skips
already-registered entries and may report zero registrations. Paused monitors never
register episodes. The traversal follows the live catalog, so a later sync picks up
episodes inserted behind a cursor.

Sync never registers an episode this device deleted while the monitor existed (4.4).
A `delete_watched` monitor also skips episodes whose progress for the profile is
`completed`, the same flag the client reads before deleting a finished episode. If
the progress lookup fails, sync registers without this filter rather than failing.

A monitor with a bitrate `quality` registers prepared rows that start `preparing`.
Sync resolves the preset for each episode's file without device `caps`, so an
episode the preset cannot be prepared for is not registered and does not count
toward `registered`. Prepared rows count toward the account's concurrent download
limit until they are ready, so one sync registers at most as many prepared
episodes as the account has free slots; the rest register on a later sync. An
episode whose capability check fails for now is also left for a later sync.

### 8.3 List, get, update, delete

```http
GET    /api/v2/downloads/subscriptions
GET    /api/v2/downloads/subscriptions/{id}
PATCH  /api/v2/downloads/subscriptions/{id}
DELETE /api/v2/downloads/subscriptions/{id}
```

The list returns `{items, page}` with a default `limit` of 50 and a maximum of 100,
ordered by descending creation time and ID. Paused monitors stay visible; finish
every page before reconciling absent subscriptions. The single read returns the same
item shape plus an `ETag` response header; read responses are private and require
revalidation, and a different account, profile, or device cannot read a monitor.
Each item carries its `etag`; `created_at` is the cutoff for `future` mode and
`target_season` the latest-season anchor. If the series has no available
episodes when monitoring starts, the first sync that sees any sets the
anchor to the highest available season. It skips older seasons and keeps
that season and newer ones. The original validator still works for sync
pages and retries until the next edit. Read the monitor again before
editing or deleting it to get the updated validator.

`PATCH` and `DELETE` require `If-Match`. `PATCH` is partial — absent fields stay
unchanged and an explicit null is rejected:

```json
{ "mode": "specific_seasons", "season_numbers": [2, 3], "active": true }
```

Changing `quality` applies to episodes registered from then on; downloads already
registered keep the quality they were created with. A changed `quality` is checked
against the account's transcode permission; sending the stored value again is not.

Edits preserve the future cutoff and re-anchor latest-season selection only under
the shared mode-change rules. Delete stops monitoring, retains already-registered
downloads and forgets the episodes deleted while it existed, so a new monitor for the
series registers them again.

Subscription shape:

```json
{
  "id": "sub_...",
  "series_id": "sr_55",
  "mode": "latest_season",
  "season_numbers": [],
  "target_season": 4,
  "delete_watched": true,
  "max_storage_bytes": 21474836480,
  "quality": "original",
  "active": true,
  "created_at": "2026-06-19T16:00:00Z",
  "updated_at": "2026-06-19T16:00:00Z",
  "etag": "\"opaque-validator\""
}
```

Deleting a subscription stops future auto-registration. It does not delete local
files or existing download rows.

---

## 9. Recommended client strategy

### 9.1 Download one title

1. Call `GET /api/v2/capabilities/downloads` and offer only `quality_presets`.
2. User picks Download: `POST /api/v2/downloads` with `quality`, `caps`, `expected_revision`
   (`0` for a new entry), profile, and device headers.
3. If the row is `preparing`, poll `GET /api/v2/downloads` or listen on events (see 9.4) until `ready`.
   Show its `preparation` while waiting: the queue position, or the encode's progress and time left.
4. Fetch and store `GET /api/v2/downloads/{id}/manifest`.
5. Fetch and store all `artwork_urls` and `subtitles[].fetch_url` assets.
6. Download `GET /api/v2/downloads/{id}/file` with Range/background support.
7. `PATCH /api/v2/downloads/{id}` with the entry's `revision` and a captured
   `updated_at` to report `downloading` on start and `completed` on finish.
8. Play the local media file using the stored manifest.

### 9.2 Offline to online

1. While offline, queue `{media_item_id, position_ms, duration_ms, updated_at}` locally.
2. On reconnect, `POST /api/v2/sync/progress`.
3. Re-read `GET /api/v2/progress` from the first page to the last, or take a
   bootstrap snapshot (§7.2).
4. `POST /api/v2/downloads/subscriptions/sync`.
5. If the sync response has `registered > 0`, `GET /api/v2/downloads` to find the newly
   registered rows.

### 9.3 Robustness rules

- Re-check capability on profile switch.
- When the capability reports `revoked_removes_local`, an entry that becomes
  `revoked` was revoked by an administrator: delete the local media, manifest, and
  assets, then `DELETE /api/v2/downloads/{id}` (queue the delete if offline). Without
  the flag, keep the files playable and stop fetching for that row. Check for revoked
  entries whenever the app reads the registry, including background syncs.
- Keep already-downloaded files playable when an entry stops being servable for any
  other reason.
- An entry can disappear when the server merges two movies this device holds. The
  merge keeps one entry: a `completed` one first, then one that has not failed or been
  cancelled, then the one for the movie that remains. Keep a finished local file
  playable and stop an unfinished transfer. The merge never removes a `revoked` entry,
  but that entry's `content_id` may no longer name a title.
- A `409 prepared_file_expired` from the file route is not an error to show: call
  `POST /api/v2/downloads/{id}/prepare`, wait for `ready`, then resume the transfer.
- Do not automatically retry `POST /api/v2/downloads`. After an uncertain response,
  re-read `GET /api/v2/downloads` and make an explicit new request for work that is
  still missing.
- If `revision` changes for an existing row, replace local media and manifest.
- Enforce subscription storage caps locally; the server only soft-gates.
- Treat `content_id` as rescan-sensitive; use `stable_identity` to recover.

### 9.4 Ready/failed push events

When an artifact completes or fails, the server publishes an event on the
existing `user_state` channel of the [events socket](realtime-api.md)
(`GET /api/v2/events/ws`), scoped to the owning `(user, profile)`. The event type
is `download` and the payload is:

```json
{
  "download_id": "dl_...",
  "status": "ready",
  "media_item_id": "mv_123",
  "format": "remux"
}
```

| Field           | Meaning                                                      |
| --------------- | ------------------------------------------------------------- |
| `download_id`   | The download row id.                                          |
| `status`        | `ready` or `failed`.                                          |
| `media_item_id` | The row's content id.                                         |
| `format`        | Delivery format: `original`, `remux`, or `transcode`.         |

Clients that hold an events connection can use this instead of polling
`GET /api/v2/downloads` for `preparing` rows; polling remains the fallback.

---

## 10. Apple client implementation notes

This section is the handoff checklist for `silo-apple` across iOS, iPadOS, tvOS,
and macOS. Use the same HTTP contract above; these notes only pin the Apple-side
storage, background transfer, and playback choices.

### 10.1 Required local state

Persist these records in the app's local database:

| Local model            | Required fields                                                                                                                                                                                                                       |
| ---------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `OfflineDownload`      | `download_id`, `content_id`, `episode_id`, `batch_id`, `quality`, `effective_quality`, `delivery_format`, `target_bitrate_kbps`, `revision`, `status`, local media path, local manifest path, byte count, created/updated timestamps. |
| `OfflineAsset`         | `download_id`, asset kind (`media`, `poster`, `backdrop`, `logo`, `series_poster`, `subtitle`), remote proxy path, local path, expected bytes if known, fetch status.                                                                 |
| `OfflineProgressEvent` | `media_item_id`, `position_ms`, `duration_ms`, `updated_at`, retry/ack state.                                                                                                                                                         |
| `DownloadSubscription` | Server subscription id, `series_id`, mode, season filters, retention settings, active state.                                                                                                                                          |

Use the server `download_id` as the durable primary key for a downloaded item.
When a listed row has the same `download_id` but a larger `revision`, treat the
local media file, manifest, artwork, and subtitles as stale and re-fetch them.

### 10.2 Device identity and headers

Every managed request must include:

```http
Authorization: Bearer <access_token>
X-Profile-Id: <active_profile_id>
X-Silo-Device-Id: <stable_install_id>
X-Silo-Device-Name: <user_visible_device_name>
X-Silo-Device-Platform: ios
```

Recommended device id behavior:

- iOS/tvOS: use `UIDevice.identifierForVendor` when available, but persist the
  first value the app uses so the server sees a stable install id.
- macOS: generate a UUID once and persist it in the app's container/keychain.
- Do not send device id in JSON bodies or query strings; the server ignores it.

Use the platform value that matches the target (`ios`, `tvos`, or `macos`).

### 10.3 Capability and quality UI

On login, profile switch, and app foreground:

1. `GET /api/v2/capabilities/downloads`.
2. Hide download actions unless `enabled && allowed`.
3. Offer only `quality_presets`, in the order returned by the server.
4. Label `original` as Original. Label bitrate presets as `20 Mbps`, `10 Mbps`,
   `5 Mbps`, `2 Mbps`, and `1 Mbps`.
5. Do not expose Remux. If the server chooses remux for compatibility, show that
   only in diagnostics/detail UI via `delivery_format`.

### 10.4 Suggested Apple decode caps

Send `caps` on create so `original` can fall back to a compatibility artifact
when needed. Start conservative and refine per device/OS if the Apple app already
has richer playback capability detection.

```json
{
  "caps": {
    "codecs_video": ["h264", "hevc"],
    "codecs_audio": ["aac", "ac3", "eac3"],
    "audio_passthrough_codecs": ["ac3", "eac3"],
    "containers": ["mp4", "mov", "m4v"],
    "max_resolution": "1080p",
    "hdr": false
  }
}
```

Use `max_resolution` and `hdr` from actual device/display capability where known.
For Apple TV 4K or modern HDR-capable devices, the client may advertise `4k` and
`hdr: true`; older phones/tablets should stay conservative. These caps affect
only server-side compatibility decisions and bitrate transcode targets: a
preset's resolution steps down until the device decodes it, and a client that
sends no `caps` gets the preset's full resolution.

A client with real decoder facts can send `video_evidence` and `video_decode`
alongside the flat lists. Note what that changes: detailed entries supersede the
coarse `max_resolution` ceiling, so a conservative `"max_resolution": "1080p"`
no longer bounds anything once `video_decode` describes a decoder that reaches
higher. If a hard 1080p cap is the intent, bound the entries themselves
(`max_width: 1920`, `max_height: 1080`, and the matching frame-rate and bitrate
limits) rather than relying on `max_resolution`.

```json
{
  "caps": {
    "client_features": ["software_video_decode_v1"],
    "video_evidence": "platform_attested",
    "codecs_video": ["h264", "hevc"],
    "codecs_audio": ["aac", "ac3", "eac3"],
    "audio_passthrough_codecs": ["ac3", "eac3"],
    "containers": ["mp4", "mov", "m4v"],
    "max_resolution": "1080p",
    "hdr": false,
    "video_decode": [
      {
        "codec": "hevc",
        "bit_depths": [8, 10],
        "max_width": 1920,
        "max_height": 1080,
        "max_frame_rate": 60,
        "max_bitrate_kbps": 40000,
        "hardware": true
      }
    ]
  }
}
```

### 10.5 Download orchestration

For a single movie or episode:

1. `POST /api/v2/downloads` with `quality`, `caps`, `expected_revision` (`0` for a new
   entry), and managed headers.
2. Store the returned row immediately.
3. If `status == "preparing"`, keep polling `GET /api/v2/downloads` or consume server
   events until the row becomes `ready` or `failed`.
4. Once `ready`, fetch the manifest.
5. Queue artwork/subtitle asset downloads from the manifest.
6. Download `/downloads/{id}/file` with a background `URLSession`.
7. Patch `downloading` when the media transfer starts, and `completed` only after
   the media file and required manifest/assets have been moved into durable local
   storage.

For series or season download:

1. `POST /api/v2/downloads` with `series: true`, optional `season_number`, the
   chosen `quality` (`original` unless the capability reports `bulk_quality`),
   and, when the capability reports `batch_version`, the `media_file_id` of the
   version the user picked.
2. Persist each returned row under the shared `batch_id`.
3. Record `skipped` entries for user-visible diagnostics.
4. Fetch `GET /api/v2/downloads/batches/{batch_id}/manifests` after rows are ready, or
   fetch individual manifests if the client is processing rows one at a time.
5. Handle `skipped` entries in the manifests response: drop or refresh local
   entries whose reason is `not_found`; retry later for `error`.

### 10.6 Background transfers

Use a background `URLSessionConfiguration` for media files so downloads can
continue across app suspension. Keep artwork and subtitles in the same queue or a
separate foreground queue; media bytes are the only large transfer.

Recommended transfer behavior:

- Always use the authenticated `/downloads/{id}/file` URL, not `direct-download`.
- Resume using HTTP Range support when the platform gives resume data.
- Move finished temporary files into the app's Application Support container.
- Avoid Caches for media and manifests; iOS may purge it.
- Mark local DB state after the file move succeeds, not when the transfer
  callback first fires.
- If auth expires before a queued background request starts, recreate the request
  with a fresh token and resume the transfer.

### 10.7 Local file layout

Suggested layout inside Application Support:

```text
OfflineDownloads/
  <download_id>/
    manifest.json
    media.mp4
    artwork/
      poster
      backdrop
      logo
    subtitles/
      external-0.srt
      downloaded-123.vtt
```

The media extension may be `.mp4` for prepared artifacts and may reflect the
source file extension for direct original delivery. The manifest's `container`
and the response `Content-Type` are better playback hints than the filename.

### 10.8 Offline playback

When offline, build the playback screen from `manifest.json` and play the local
media file URL with AVFoundation. Do not call server artwork/subtitle URLs during
offline playback; those URLs are fetch-once online proxy paths.

Use manifest fields as follows:

- Title/overview/year/rating/genres drive the detail header.
- `series_id`, `series_title`, `season_number`, and `episode_number` drive episode
  grouping.
- `poster_thumbhash` and `backdrop_thumbhash` are placeholders while local artwork
  bytes load. For an episode, `poster` is the episode still; series-level screens
  use `series_poster` and `series_poster_thumbhash`.
- `chapters`, `intro`, `credits`, `recap`, and `preview` drive the same skip and
  chapter UI as online playback.
- `audio_tracks` and `selected_audio_track_index` seed the audio-track picker when
  the local player can expose matching tracks.
- External subtitles should be loaded from local cached subtitle files, not from
  `fetch_url`.

### 10.9 Offline progress sync

Queue progress locally whenever playback stops, pauses for a meaningful interval,
or crosses the watched threshold, in the wire shape `POST /api/v2/sync/progress`
takes: integer milliseconds and the client event time (§7.1).

```json
{
  "media_item_id": "ep_88",
  "position_ms": 120000,
  "duration_ms": 1500000,
  "updated_at": "2026-06-19T14:55:12Z"
}
```

On reconnect:

1. `POST /api/v2/sync/progress` with queued events.
2. Delete events whose result has `"status": "success"`.
3. Re-read `GET /api/v2/progress` from the first page to the last, or take a
   bootstrap snapshot (§7.2).
4. Update local resume state from the result.
5. `POST /api/v2/downloads/subscriptions/sync`.
6. If the sync response has `registered > 0`, `GET /api/v2/downloads` to register the
   new rows locally.

### 10.10 Retention and deletion

Deleting from the Apple offline library should:

1. Cancel any active `URLSessionTask` for that `download_id`.
2. Delete local media, manifest, artwork, and subtitle files.
3. Delete local DB rows.
4. Call `DELETE /downloads/{id}` while online, or queue that delete for the next
   reconnect.

If the server later reports the entry as `revoked`, follow §9.3: delete the local files
and then the entry. If it is not servable for another reason, keep existing local files
playable but stop retrying server fetches for that row. On `409 prepared_file_expired`,
call `POST /downloads/{id}/prepare` and resume the transfer once the entry is `ready`.

---

## 11. Android client implementation notes

This section is the handoff checklist for `silo-android` across phone, tablet,
and Android TV. Use the same HTTP contract above; these notes only pin the
Android-side identity, storage, transfer, and playback choices. The required
local state mirrors the Apple table in 10.1.

### 11.1 Device identity and headers

Every managed request must include:

```http
Authorization: Bearer <access_token>
X-Profile-Id: <active_profile_id>
X-Silo-Device-Id: <stable_install_id>
X-Silo-Device-Name: <user_visible_device_name>
X-Silo-Device-Platform: android
```

Recommended device id behavior:

- Generate a UUID once on first launch and persist it in app-private storage
  (DataStore or equivalent); do not derive it from hardware identifiers.
- Remember the pairing rule from section 2: `X-Silo-Device-Id` without
  `X-Profile-Id` is rejected with `422 validation_failed` at `header.x-profile-id`.
  Attach both headers to every downloads call.
- Do not send device id in JSON bodies or query strings; the server ignores it.

### 11.2 Capability gating

On login, profile switch, and app start:

1. `GET /api/v2/capabilities/downloads`.
2. Hide download actions unless `enabled && allowed`.
3. `quality_presets` is always an array; an empty array means downloads are
   unavailable for this account, so hide the downloads UI.
4. Offer only `quality_presets`, in the order returned, with the same labeling
   rules as 10.3 (Original plus `N Mbps`; never expose Remux).

### 11.3 Local storage

Persist the same records as 10.1 as Room tables: download rows (server fields
plus local paths and fetch status), per-download assets, queued progress events,
and subscriptions. Recommendations:

- Use the server `download_id` as the durable primary key. A larger `revision`
  for the same `download_id` marks local media, manifest, artwork, and subtitles
  stale.
- Store the manifest JSON verbatim beside the media file instead of exploding
  every field into columns; parse it at playback time.
- Keep media, manifests, and cached assets in app-internal storage (`filesDir`),
  never the cache directory, laid out per download id as in 10.7:

```text
offline_downloads/
  <download_id>/
    manifest.json
    media.mp4
    artwork/
      poster
      backdrop
      logo
    subtitles/
      external-0.srt
      downloaded-123.vtt
```

### 11.4 Download engine

Run media transfers as WorkManager-scheduled foreground work (a foreground
service with a progress notification), or the system `DownloadManager` if its
constraints fit the app:

1. `HEAD /downloads/{id}/file` first to probe size and resumability.
2. Download with ranged `GET`s; after process death or network loss, resume from
   the last persisted offset with a `Range` header.
3. Verify the final byte count against the manifest's `integrity.expected_bytes`
   before marking the row done locally.
4. Fetch artwork and subtitle assets once at download time from the manifest's
   `artwork_urls` and `subtitles[].fetch_url`.
5. `PATCH` `downloading` when the media transfer starts and `completed` only
   after the file and required assets are moved into durable storage.
6. If auth expires while a transfer is queued, recreate the request with a fresh
   token and resume.
7. On `409 prepared_file_expired`, call `POST /downloads/{id}/prepare` and resume
   once the row is `ready` again (9.3). Other `409`s are not "still preparing".

When a registry read, including the periodic WorkManager sync in 11.8, returns an
entry as `revoked` and the capability reports `revoked_removes_local`, delete its
local files and then the entry (9.3).

### 11.5 Offline playback

Play the local media file with ExoPlayer (Media3) and build the detail and
playback UI from the stored `manifest.json`, following the same field mapping as
10.8:

- Side-load cached subtitle files as local subtitle tracks; never call
  `fetch_url` during offline playback.
- `chapters`, `intro`, `credits`, `recap`, and `preview` drive the same skip and
  chapter UI as online playback.
- Thumbhash fields are placeholders while local artwork bytes load.

### 11.6 Offline progress queue

Queue watch events in Room whenever playback stops, pauses for a meaningful
interval, or crosses the watched threshold, recording the client event time. On
reconnect:

1. `POST /api/v2/sync/progress` with `updated_at` per item; delete events whose result
   has `"status": "success"`.
2. Re-read `GET /api/v2/progress` from the first page to the last, or take a
   bootstrap snapshot, and update local resume state from it. Only a snapshot is
   authoritative for removals (§7.2).

### 11.7 Readiness: events and polling

While the app holds an events connection, act on `download` events (9.4) to move
rows out of `preparing`: start the transfer on `ready`, surface `failed` in the
downloads UI. Without an events connection, poll `GET /api/v2/downloads` per 9.1.

### 11.8 Series monitoring

Call `POST /api/v2/downloads/subscriptions/sync` on app open and from a periodic
WorkManager job. If the response has `registered > 0`, `GET /api/v2/downloads` and
enqueue the newly registered rows. Enforce `delete_watched` and
`max_storage_bytes` locally; the server only soft-gates auto-registration (8.1).

---

## 12. Error reference

Errors are RFC 9457 problem documents with `Content-Type: application/problem+json`:

```json
{
  "type": "https://siloserver.org/docs/api/v2/problems/validation_failed",
  "title": "Validation failed",
  "status": 422,
  "detail": "expected value to be one of \"original, 20mbps, 10mbps, 5mbps, 2mbps, 1mbps\"",
  "instance": "urn:silo:request:000000000000000000000026",
  "errors": [
    {
      "location": "body.quality",
      "code": "invalid_enum",
      "detail": "expected value to be one of \"original, 20mbps, 10mbps, 5mbps, 2mbps, 1mbps\""
    }
  ]
}
```

The trailing segment of `type` is the stable problem code. The codes the download
operations use:

| HTTP | Problem code             | When                                                                      |
| ---- | ------------------------ | ------------------------------------------------------------------------- |
| 400  | `malformed_request`      | Malformed JSON body, or a request the handler refuses after schema validation: a malformed subtitle ref, a status event timestamp too far ahead, and the creation checks in §4.1 (non-canonical `media_file_id`, invalid `caps.video_decode`, a malformed or oversized `expected_entries`, an inconsistent `expected_revision`/`expected_download_id`). |
| 400  | `invalid_cursor`         | A `cursor` value the operation cannot continue from.                      |
| 401  | `authentication_required` / `invalid_token` / `session_expired` / `token_refresh_required` | Missing, unreadable, or expired credential, or an access token to refresh after a role change. |
| 403  | `permission_denied`      | Downloads disabled, the account may not download, or the requested quality needs transcoding the account or server does not allow. |
| 403  | `profile_verification_required` | A PIN-protected profile without `X-Profile-Token`.                 |
| 404  | `not_found`              | Entry, content, or asset missing or outside profile access.               |
| 409  | `conflict`               | A revision or monitor guard lost: the entry or monitor changed under the request; or the entry is revoked or otherwise not servable. |
| 409  | `prepared_file_expired`  | The file route for a finished entry whose prepared file the server cleaned up. Call `POST /downloads/{id}/prepare` (§4.12). |
| 413  | `payload_too_large`      | The request body or an encoded manifest exceeds its bound.                |
| 416  | `range_not_satisfiable`  | An unsatisfiable `Range` on a byte route.                                 |
| 422  | `validation_failed`      | Schema validation: a missing or out-of-range member, a value outside an enum (quality, status), a device or profile header that is missing or malformed, a subscription option, a non-canonical decimal ID in a path or query, or an unknown/duplicated query parameter. Also a series request whose `content_id` is not a series. `errors[].location` names the member. |
| 428  | `precondition_required`  | A subscription mutation without `If-Match`.                               |
| 412  | `precondition_failed`    | A stale `If-Match` validator.                                             |
| 429  | `rate_limited`           | Concurrent download limit or period quota reached; carries `Retry-After` (`30` seconds for the concurrent limit, `3600` seconds for the period quota). Returned on download creation, `POST /api/v2/downloads/{id}/prepare`, `POST /api/v2/direct-download/links`, and `GET` on byte routes (`HEAD` is never refused). The concurrent limit counts entries in `preparing`, account-level rows in `queued`, and active file transfers (direct, managed, account-level, and Jellyfin, on API servers and proxies), one slot per client and file; a managed entry reported as `downloading` holds no slot on its own. New managed entries that register `ready` count toward the period quota on creation and take a concurrent slot while their file is sent. Replacing an entry with a quality whose prepared file is not ready takes a concurrent slot like a new entry, and a replacement is not checked against the period quota because it creates no download. On a byte route, nothing of the file is sent; wait for `Retry-After`, keep any partial file, and retry. See [Download limits](#download-limits). |
| 500  | `internal_error`         | Unexpected server error.                                                  |
| 501  | `capability_unsupported` | The server cannot prepare the requested delivery: tone mapping or 4K transcoding disabled, a quality or format the server cannot prepare, a bitrate preset on a batch without a device header, or a missing prepare pipeline. |
| 503  | `dependency_unavailable` | Downloads, offline assets, series monitoring, preparation capacity, or capability discovery is temporarily unavailable; retry the same request. |

Access denials intentionally surface as `404` on manifest, artwork, subtitle, and
file operations so ids do not reveal out-of-scope content.

A failure before the response body starts is a problem document. A failure after
bytes have been written aborts the stream and never appends JSON to a partial asset.

---

## 13. Out of scope

Cross-device download visibility for users, DRM/leases, cumulative per-user storage
quotas, and enforced deletion of client files remain out of scope. An administrator's
revoke is a request the app honors at its next sync. The server removes its own
prepared files once no in-flight download needs them and the cache period has passed;
finished rows keep the recipe so the file can be prepared again (§4.12).

---

## 14. Design notes (server internals)

Durable design decisions behind the contract above, kept here for server
maintainers. The implementation is `internal/downloads`.

### Storage model

Ephemeral web rows and managed device entries share one `downloads` table.
`device_id` is nullable: `NULL` means an ephemeral account-level row; a value
means a managed device-library entry, unique per
`(user, profile, device, content, episode)` via a partial unique index (movies
coalesce a `NULL` episode id so one movie is one entry per device). One table
and one endpoint family let web and mobile share the quality/format machinery.

### Prepared artifacts

Remux and transcode both need a finalized single file (`+faststart` requires a
finalization pass), so both go through a prepare-to-file job that writes a
`download_artifacts` row. Artifacts are deduplicated by
`(media_file_id, format, params_hash)` and shared across users and devices —
two devices requesting the same target reuse one encode. The artifact table is
a durable, leased job queue: transactional claims (`FOR UPDATE SKIP LOCKED`),
lease heartbeats, attempt counting, and a startup sweep guarantee a crash
mid-encode cannot strand a download in `preparing` or double-encode. A ready
artifact is kept while an in-flight download needs it and for a cache period after
its last use; then its bytes are deleted and the row becomes `expired`. Budgets,
the disk ceiling, measurement, history, and revocation are described in
[prepared download storage](architecture/download-storage.md).

### Preparation progress (admin)

The lease owner of a running prepare job records where it runs (`worker_kind`,
`worker_node_id`, `worker_name`) and its FFmpeg progress on the `download_artifacts`
row, so every API replica serves the same view. Local encodes read FFmpeg's
`-progress` stream directly; node encodes are polled through the node's progress
operation (see [the worker protocol](architecture/worker-http-protocol.md)) while the
prepare request is open. Progress is written at most every five seconds and only
while the writer still holds the lease; a claim resets it. A node that predates the
progress operation marks the attempt `progress_unavailable`.

Administrators read the queue at `GET /api/v2/admin/downloads/preparations`
(running, queued, and retrying jobs plus failures from the last 24 hours, with
totals that cover every listed job) and discover it at
`GET /api/v2/admin/downloads/preparations/capabilities`. The admin-only realtime
channel `download_preparations` carries `download_preparation.changed` (`{id}`;
re-read the list) and `download_preparation.progress` (`{id, progress}`); its
subscription snapshot is `null`. FFmpeg output for every attempt, on the API host
or a node, is logged under the row's `log_session_id` (`download-prepare-<id>`) as
`playback_session_id`. None of this changes the client-facing download contract.

### Client addresses (admin)

Administrator download rows (`GET /api/v2/admin/downloads/entries` and
`GET /api/v2/admin/users/{id}/downloads`) carry `created_client_ip`, where the
device registered the download from, and `last_client_ip`, where it was last
seen. Both come from the trusted-proxy resolution playback history uses for its
`client_ip` (`internal/clientip`), never from a raw forwarding header, and are
`null` when nothing was recorded. A row registered before servers recorded
them starts with both `null`; a later status report or file request fills its
`last_client_ip`, and its `created_client_ip` stays `null`. `client_ip` in
`GET /api/v2/admin/downloads/storage/capabilities` says the rows carry them.

What records an address:

| Request | Records |
|---|---|
| Registration: `POST /downloads`, series and season creates, and the monitor request that inserts episode rows (sync; native monitor create and update insert none) | Both fields, from the request that inserted the row. A monitor sync is the device's own request, so the episodes it registers take the device's address. |
| Accepted status report (`PATCH /downloads/{id}`) | `last_client_ip`, in the same write as the report. An older or equal event changes nothing. |
| `GET`/`HEAD /downloads/{id}/file` | `last_client_ip`. The API server authorizes the request and serves the bytes itself, from its disk or relayed from the node that holds the prepared file, so it sees the device. |
| `GET`/`HEAD /downloads/{id}/file-proxy` | `last_client_ip`, when the API server authorizes the request. The bytes then come from the node the 307 names, which records nothing, so range requests the device sends straight to the node do not update it. |

A file request writes `last_client_ip` only when the address differs from the
stored one and the stored one is at least a minute old, so a transfer's range
requests from one address cost no write and a device that alternates addresses
rewrites it at most once a minute. Download bytes are never handed out as
object-storage URLs; artwork and subtitle requests do not record an address.
Administrator actions (revoke, deleting prepared files, clean-up) never change either
field, and ephemeral web rows record only `created_client_ip`, which no
administrator route shows.

### Download change events (admin)

Triggers on `downloads` queue a row in `download_change_events` whenever a
managed download is inserted, changes `status`, `revision`, `content_id` or
`episode_id` (a catalog merge moving it to another title), or is deleted,
including by cascade; every API server drains the outbox and publishes
`download.changed` on the admin-only `downloads` realtime channel, which an
`admin:monitor:read` key may join. The event names the download, account,
profile, device, title and status, never a prepared file, path or error text
(see [download changes](realtime-api.md#download-changes)). It is separate from
the per-user `download` event on `user_state` (section 9.4), which reaches only
the owning profile.

### Pausing and canceling preparation (admin)

A paused job keeps its queued status and claim position; `paused_at` hides it
from the claim query until an administrator resumes it. Pausing a running job
returns it to its queued status, clears its lease and live state, and refunds
the attempt. The lost lease fences the worker out: an encode on the replica that
handled the request is canceled at once, and one on another replica stops at its
next heartbeat (within about 40 seconds). The row keeps an unowned
`lease_expires_at` one lease length (two minutes) ahead, and `ClaimNext` waits it
out even if the job is resumed sooner, because a second attempt would share the
first one's local output path.

Canceling deletes the job row and fails its `preparing` downloads with
`Canceled by an administrator` in one transaction, then publishes the usual
`download` user-state event for each. A running attempt stops the same way as a
pause; remote attempt bytes go through the orphan cleanup queue, which treats a
locator whose row is gone as abandoned, and a local encode that finishes after
its row was deleted removes its own file. Each job writes to a path that includes
its id, so a job created after a cancel never shares a path with the canceled
encode. A download linked to the job while the cancel committed fails the same
way, when its link is confirmed or at the next queue reconciliation. Clients see
an ordinary failed download and can request it again, which queues a new job.

### Progress sync ordering

Progress rows carry two server-owned facets, deliberately split:

- `event_at`: the client event time, replaced with `server_now` on ingest when it
  is more than the allowed skew ahead, used only for the caller's own profile: as
  the last-write-wins key for the position, and to tell whether an older
  completion came before a mark unwatched or history removal (§7.1).
- `synced_seq`: a server-assigned monotonic marker set on every write, never
  client-influenced. The retired v1 `?since=` pull used it as its cursor; no
  current route reads it. The `listProgress` cursor is a keyset on (`updated_at`,
  `media_item_id`) and only continues one listing (§7.2).

A skewed or malicious clock can therefore at most claim "now" for its own
profile — authority it already has — and can never lock in a far-future win.

### Authorization

Household profiles share a `user_id`, so a user-only check would leak one
profile's downloads to another. Every managed endpoint authorizes the row on
`(user_id, profile_id, header device_id)` — `device_id` from the header only —
and byte/asset endpoints additionally re-check per-profile content and library
access before serving, so a stale or out-of-scope row cannot pull restricted
media by download id.

### Manifest stability

Manifests never carry presigned or expiring URLs. Artwork and subtitle
references are session-authenticated proxy paths rather than time-limited
tokens, so a manifest stored on-device stays valid indefinitely.

## 15. Download bandwidth accounting

`download.server_bandwidth_mbps` is the aggregate native-download ceiling across
API instances. `download.user_bandwidth_mbps` is an aggregate per-account ceiling
shared by all that account's profiles and concurrent downloads; it is a server
default applied independently to each account, not a nullable account override.
Both use decimal Mbps (`1 Mbps = 125000 bytes/s`); zero is unlimited. Both ceilings
apply, so the stricter available budget wins. These are download byte controls,
separate from playback media bitrate and prepared-file storage capacity.

With Redis configured, every API process charges capped downloads to shared
Redis buckets, and a proxy node leases the bytes it sends from an API process,
which debits the same buckets
([download budget](architecture/proxy-nodes.md#download-budget)): one global
bucket and one per account, debited atomically, each with a burst of `max(rate/4, 32768)` bytes across the
installation. Without Redis, each process keeps in-process limiters, which is
exact only for a single API process, and capped downloads are not sent
through proxy nodes, which would each apply the caps on their own. A transfer pays for one chunk before
sending it: about 25 ms of the strictest active rate, between 32 KiB and 1 MiB,
so a fast cap is not bounded by one Redis round trip per 32 KiB. A charge
reserves its bytes even when the bucket is short and waits until they are paid
for, so contending transfers are served in order. A process whose settings are
not yet refreshed leaves a bucket it sees as unlimited untouched. Over time,
bytes sent against a bucket average its rate. A chunk is released only when
both of its buckets have paid for it, so a chunk held back by its account
bucket can leave together with later ones, and a short interval can exceed
`rate*T + burst` by the chunks concurrent transfers hold reserved. HTTP and
socket buffering may also shift the observed arrival times of charged chunks.
Redis time and retained balances keep API or proxy restarts from granting new
budget. A proxy has no Redis: it leases bytes from these buckets through the
API servers ([download budget](architecture/proxy-nodes.md#download-budget)),
so a capped download served by a proxy counts against the same limits. API
delivery of worker artifacts is charged once at egress.

With Redis, each serving process reads the two bandwidth settings at most every
5 seconds, so saved edits reach capped transfers within about 5 seconds. Without
Redis, the download service reloads them at most every 30 seconds when a
download request arrives. An edit does not
refill a bucket. A transfer that starts with both limits at zero is served
without the limiter and stays unlimited; later edits apply to new transfers. A
failed settings read keeps the last known limits. A failed budget operation is
retried for up to 10 seconds, sending no bytes meanwhile; after that the
transfer stops without exposing uncharged bytes. Each settings refresh and
Redis budget call has a one-second deadline. Clients must handle incomplete
bodies. Managed downloads retry
through their existing Range/resume flow after dependency recovery. A stopped
ephemeral original download marks its row `failed`, which later requests
reject, so the client starts a new ephemeral download instead. The server
process serving such a transfer renews the row's lease every minute; five
minutes after the last renewal the row is no longer servable, so the next
request marks it `failed` and rejects it the same way. That lease does not hold
the transfer's concurrent slot, which expires within 90 seconds if the serving
process dies.

### Download limits

`download.max_concurrent_per_user` (default `3`; `0` is unlimited) caps how
many downloads an account may have active at once. Active slots cover entries
in `preparing`, account-level rows in `queued`, and every library file being
sent as a download: direct downloads, `/api/v2/downloads/{id}/file` for
managed and account-level entries, Jellyfin `/Items/{id}/Download`, and any of
these served through a proxy node. An entry whose row already holds a slot
while queued counts once while its file is being sent. Managed entries reported
as `downloading` do not hold a slot on their own, so an abandoned device
transfer cannot hold a place.

Creating a download is checked against all active slots. Sending a file is checked
only against queued account-level rows and other files being sent, so entries in
`preparing` never stop a finished file from being fetched.

One transfer slot covers one client's download of one file, whatever number of
connections or byte ranges it opens. A client is identified by
`X-Silo-Device-Id` when sent, otherwise by the login session (or the sign-in
for Jellyfin apps). `HEAD` takes no slot and is not refused. While sending,
the API server or proxy renews the slot every 30 seconds to keep a 90-second
hold. When the last open response finishes after delivering the whole file in
one response, or after delivering none of it, the slot is freed immediately.
After a partial response, the slot stays for up to 90 seconds so the client
can ask for the next range; if the sending server or proxy dies, its slots
expire within 90 seconds. If renewal fails because the database or core API is
unreachable, sending continues until the 90-second hold runs out and then
aborts the response rather than ending it as if complete.

Over either limit, every byte route and `POST /api/v2/direct-download/links`
answer `429 rate_limited` with `Retry-After` (`30` seconds for the concurrent
limit, `3600` seconds for the period quota) and send none of the file. After a
`307` to a proxy, the proxy's `429` has the same header and a plain-text body. Clients
should wait for `Retry-After`, keep any partial file, and retry.

`download.max_per_period` caps downloads independently for each account in the
rolling `download.period_duration`; `0` is unlimited. It is not a server-wide
quota or a cumulative downloaded-byte quota. It counts registered downloads
(excluding `cancelled` and `failed`) and sent files not covered by a counted
registration. An account pays for a file once per period whether it registers
the file, downloads it directly, or both, and whichever client asks; separate
registrations of the same file (for example, on different devices) still count
one each. Replacing an entry with another file after its first file was sent
counts both files. Series monitors register episodes without checking the quota,
but those registrations count toward it. While the quota is full, registering a file that was already
downloaded directly is refused with `429`, although that file is paid for. A
registered download stays paid for as long as it is registered, so fetching it
after the period it was registered in costs nothing more; once the registration
is deleted, a link that still works counts like a direct download. A request
that delivers none of the file costs nothing, and deleting or canceling a
registration does not refund a file that was already sent.

Audiobookshelf-compatible (beta) book downloads are exempt from both limits
because one book can span many files. Playback streams are unaffected, and
downloads do not count toward stream limits. A change to either limit applies
to downloads that start afterwards; a proxy download URL issued just before
limits were turned on stays valid for up to 15 minutes. While a limit is set,
the API mints proxy download tokens with play method `download_held_v1`. A
proxy that does not recognize it refuses the preflight and the API server
sends the file itself; a proxy that supports it takes, renews every 30
seconds, and releases the slot at
`POST /api/internal/nodes/self/proxy/download-transfers`
([proxy-only routes](architecture/proxy-nodes.md#proxy-only-routes)).
