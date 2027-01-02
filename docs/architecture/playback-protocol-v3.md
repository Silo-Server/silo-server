# Playback protocol v3

The wire contract between a Silo client and a Silo server for deciding *how* a
piece of media will play, and for recovering when that decision turns out to be
wrong on the device in front of the user.

> **Status: normative.** This document, the JSON Schemas under
> [`docs/design/schemas/playback-v3/`](../design/schemas/playback-v3/), and the
> golden fixtures under `internal/playback/testdata/protocol_v3/` are the
> contract. Where this document and a client implementation disagree, the client
> is wrong. Where this document and the server implementation disagree, that is a
> bug in one of them — file it.

This is written to be sufficient on its own. A third-party client should be able
to implement playback against a Silo server from this document plus the schemas,
without reading any client repository and without reading the server source.

Paths are repository-relative; assume the repository root is the cwd.

---

## 1. Design invariants

Five properties hold everywhere in the protocol. Most of the surprising details
below follow from one of them.

**The server owns the decision.** A client reports what it can do; the server
decides what will be sent and how. Clients do not pick a bitrate ladder rung, do
not choose a container, do not decide whether to remux, and do not post a
transcode recipe. The `playback_plan` in a response is the whole instruction.

**Plan identity is deterministic.** `plan_id` is a pure function of the request
identity and the plan's own shape (§9). The same decision made twice produces
the same `plan_id`. This is what makes replans idempotent rather than merely
retried.

**Attempt keys are server-owned and opaque.** `plan_attempt_key` identifies "this
plan, on this output, with these local mutations" for loop prevention. It is a
hash the server computes. A client stores it, echoes it back, and never parses,
compares by substring, or recomputes it. Its algorithm and preimage are server
implementation details; §9 specifies only the stability clients may rely on.

**Claims are validated, not assumed.** When the server says a route preserves
Atmos, or that Dolby Vision metadata was removed, that claim was checked against
evidence the client supplied, at the strictness its evidence tier allows (§3).
The server never claims something it did not verify.

**Route events are diagnostics, not control.** A client reports what happened
(`first_frame`, `plan_failed`, `terminal`) so the server can learn; the report
never changes the session. Playback recovery goes through replan (§6), which is a
request with a response, not a fire-and-forget event. The server may *ask* for a
replan — the `plan_invalidated` realtime command, §6.1 — but even then the plan
only changes when the client comes back through the replan endpoint.

Two consequences worth stating early, because they surprise implementers:

- `POST /playback/start` returns **201 for every outcome**, including a terminal
  refusal to play. A terminal is a decision, not a transport failure. 4xx means
  the request was malformed; it never means "this media cannot play."
- `protocol_version: 3` is carried on every body independently, and each is
  validated separately: the start request, the `client_playback_context` nested
  inside it, the replan request, the route event, the decision response, and the
  plan within it. A start request whose envelope says 3 but whose
  `client_playback_context` says otherwise is rejected. There is no negotiation
  and no fallback — a server that does not speak v3 is not a server this
  contract describes.

---

## 2. Endpoints

All paths are relative to `/api/v2`; [Playback API](../playback-api.md)
covers the v2 envelope around these endpoints (installation check, sequenced
progress and stop, delivery). Every endpoint requires an authenticated user;
without one it answers `401` with one of the authentication problem types
(`authentication_required`, `invalid_token`, `session_expired`,
`token_refresh_required`). The mutation endpoints additionally require a
profile, supplied as the `X-Profile-Id` header, and answer
`422 validation_failed` without it, with an `errors` entry at
`header.x-profile-id`. Before any endpoint reads its body, the server resolves
the viewer: an `X-Profile-Id` that names an unverified profile, such as a
PIN-protected one without a valid `X-Profile-Token` (API keys skip the PIN
check), answers `403 profile_verification_required`, one that names no profile
on the account answers `404 not_found`, and `503 dependency_unavailable` with
`Retry-After` means the viewer's access could not be resolved yet. Every
mutation body carries the `installation_id` from capabilities; a different one
answers `409 installation_changed`
([Playback API](../playback-api.md#capabilities)).

Every non-2xx response body is a problem document
([API contract](api-contract.md)). The status tables below give the wire
status and problem type. Several conditions share a type (an ended session and
an unknown one are both `404 not_found`, for example); the `detail` tells them
apart for a person reading logs, and a client branches on the status and type
only.

### 2.1 `GET /playback/capabilities`

Feature detection. [Playback API](../playback-api.md#capabilities) defines the
full v2 document, including `installation_id`, `revision`, `state`, `allowed`
and the v2 envelope features. The protocol-v3 part of it looks like this:

```json
{
  "protocol_versions": [3],
  "features": ["playback_plan_v3", "server_remote_stream_bitrate_policy_v1", "server_local_stream_bitrate_policy_v1",
               "neutral_playback_v3_contract_v1", "embedded_subtitles_v1", "layout_aware_passthrough", "playback_route_diagnostics",
               "device_quirks_v1", "seek_reanchor_v1", "output_change_v1", "output_display_evidence_v1", "direct_stream_resume_v1",
               "header_authenticated_media_v1", "authorized_media_origins_v1", "software_video_decode_v1",
               "plan_invalidated_v1", "plan_source_duration_v1", "buffering_quality_v1", "playback_plan_summary_v1",
               "subrip_sidecar_v1", "marker_thumbnails_v1", "hls_subtitle_renditions_v1", "plan_active_quality_v1",
               "hls_remux_subtitle_renditions_v1", "hls_copy_mpegts_v1", "hls_variable_substitution_v1",
               "codec_channel_ceilings_v1"],
  "deliveries": ["original_http", "server_remux_progressive", "server_remux_hls", "server_transcode_hls"]
}
```

These are the protocol-v3 feature strings this server version advertises:

| Feature | What it promises |
| --- | --- |
| `playback_plan_v3` | The three plan endpoints exist and behave as specified here |
| `server_remote_stream_bitrate_policy_v1`, `server_local_stream_bitrate_policy_v1` | The server enforces the administrator's per-stream bitrate limit for remote and local streams: a new attempt plays the original only when its bitrate fits and otherwise gets a lower-bitrate transcode, another version that fits, or the `bitrate_policy_unavailable` terminal (§7.3), and replans keep the limit the attempt started with ([Playback API](../playback-api.md#start)) |
| `neutral_playback_v3_contract_v1` | The server mints opaque `plan_attempt_key` values that clients only echo, and exposes track/quality intent replans distinct from failure recovery |
| `embedded_subtitles_v1` | Exact native embedded subtitle selection on `original_http`, with a sidecar or burn-in fallback after selection failure (§8) |
| `layout_aware_passthrough` | Audio passthrough is decided from channel *layouts*, not just channel counts (§3) |
| `playback_route_diagnostics` | `POST /playback/route-events` is accepted |
| `device_quirks_v1` | Plans may carry `applied_quirks` and `runtime_corrections` (§9) |
| `seek_reanchor_v1` | The `seek_reanchor` replan operation is available (§6) |
| `output_change_v1` | The `output_change` intent replan is available; clients must keep the active route when this feature is absent |
| `output_display_evidence_v1` | The server honors `output.display` and its `hdr_evidence` tier; without it a client must still send `output.hdr_details` so the legacy fallback stays correct |
| `direct_stream_resume_v1` | A direct route may resume mid-file rather than restarting |
| `header_authenticated_media_v1` | An opted-in client receives media URLs without signed credentials in their query or path, and authenticates every media request with its normal Authorization header (§4.1) |
| `authorized_media_origins_v1` | Meaningful only with the token above: the client also honors credential-free absolute media URLs on server-designated proxy origins, which restores distributed egress for a header-authenticated attempt (§4.1) |
| `software_video_decode_v1` | Exact/platform-attested clients may qualify bounded `video_decode[]` entries with `hardware: false` for direct/original delivery; without the opt-in those evidence tiers remain hardware-only (§3) |
| `plan_invalidated_v1` | The client can be told mid-session that the plan it is playing was withdrawn, over the realtime `plan_invalidated` command, and replans off it. A session that did not negotiate it is stopped instead (§6.1) |
| `plan_source_duration_v1` | `source.duration_seconds` is populated when known, so its absence means *unknown* rather than *unsupported* (§5) |
| `buffering_quality_v1` | An opted-in client may send the optional buffering fields on start and replan, and the server records and applies learned limits for it ([Buffering quality](#buffering-quality-native-v2)) |
| `playback_plan_summary_v1` | `POST /playback/route-events` accepts the `plan_summary` event (§7.4, [Buffering quality](#buffering-quality-native-v2)) |
| `marker_thumbnails_v1` | Marker occurrences in watch and marker reads may carry preview image fields, and an attempt that opted in at start receives realtime `marker_thumbnail_ready` events ([markers API](../markers-api.md#marker-preview-images)) |
| `plan_active_quality_v1` | The plan names the `available_qualities` entry it delivers in `active_quality`, so an absent field means no entry rather than an older server (§10) |
| `subrip_sidecar_v1` | An opted-in client that parses SubRip itself receives external and downloaded SRT tracks as the original `.srt` file instead of the WebVTT conversion (§8) |
| `hls_subtitle_renditions_v1` | An opted-in client receives a `server_transcode_hls` plan's embedded text subtitle as a WebVTT `SUBTITLES` rendition of the plan's HLS stream (`subtitle.hls_rendition`) instead of a sidecar artifact (§8) |
| `hls_remux_subtitle_renditions_v1` | Only with `hls_subtitle_renditions_v1`. The client also receives a `server_remux_hls` plan's embedded text subtitle as `subtitle.hls_rendition`, on a subtitle playlist that follows the remux's keyframe-cut segments; without it a remux keeps its sidecar (§8) |
| `hls_copy_mpegts_v1` | Sent by the client in `deliveries.hls.features` rather than `client_features`. The client's `server_remux_hls` plans that copy H.264 or HEVC are packaged as MPEG-TS instead of fragmented MP4, marked by `effective_recipe.segment_container: "mpegts"` (§5) |
| `hls_variable_substitution_v1` | Sent by the client in `deliveries.hls.features` rather than `client_features`. HLS media playlists may then carry a repeated media credential once through HLS variable substitution (`EXT-X-DEFINE`); without it every playlist keeps literal URIs (§4.2) |
| `codec_channel_ceilings_v1` | The server honors a delivery's `max_channels_by_codec` (§3). A client that needs a ceiling for one codec only (stereo AAC beside E-AC-3 5.1) sends it there instead of narrowing `max_channels` for every codec |
| `native_embedded_limitations_v1` | The server honors `limitations` on a `native_embedded` entry and keeps the tracks that player would show wrongly off the native route (§8). A client whose native route needs a limitation must not send that entry to a server without this feature: an older server rejects the field or ignores it and plans those tracks native |
| `hls_subtitle_renditions_all_v1` | Only with `hls_subtitle_renditions_v1` (and `hls_remux_subtitle_renditions_v1` for a remux). Every embedded text track the source's index can read, up to 64, becomes a WebVTT rendition of the HLS plan's stream, read on demand; those inventory rows carry `hls_rendition`, and switching among them keeps the stream (§8) |
| `progressive_range_refusal_v1` | Sent by the client in `deliveries.progressive.features` rather than `client_features`. The client reopens a progressive remux at its current position when the stream refuses a mid-stream range. Its `server_remux_progressive` URLs then carry `remux_range=refuse`, except one served by a proxy that does not advertise `remux_range_refusal_v1` (§4.1), and a GET whose `Range` starts past byte 0, or is a suffix range, answers `409` before the remux starts instead of streaming from the origin, which a browser would read again from byte zero ([playback API](../playback-api.md#delivery)) |
| `surround_bitstream_conversion_v1` | Advertised only. A client whose exact audio evidence shows it would decode a surround track to PCM, while its sink validates E-AC-3 or AC-3 5.1 but not the source codec, may receive a copy-video `server_remux_hls` that converts the track to that codec (`decision_reason: surround_bitstream_conversion`, §11) |
| `hls_transport_marker_v1` | Sent by the client in `deliveries.hls.features` rather than `client_features`. The client accepts `silo_transport` on the HLS URLs a plan publishes and follows the playlist's URIs as given; a request from a playlist a replan replaced then answers `404 playback_transport_superseded` instead of driving the new transport. Without it the URLs stay unmarked (§6, superseded transports) |
| `hls_client_cache_v1` | Sent by the client in `deliveries.hls.features` rather than `client_features`. The client keeps the HLS segments it downloads. The server then asks for a keyframe plan on a copy remux regardless of `playback.copy_keyframe_playlist`, and plans a resume from the source's start so the whole title is one timeline (§5). Because the client cannot keep the bytes of `original_http` or `server_remux_progressive`, the server also chooses an HLS copy over either route when the copy converts only what that route would convert the same way. A copy of a source without a usable keyframe index resumes as it does without the feature |
| `parallel_range_origin_v1` | The client sends it in `client_features`; the plan's `stream.parallel_range_url` may then name where to read the file's ranges over several connections (§4.2), unless the client also sends `header_authenticated_media_v1`. The client promises to use that URL exactly as given, adding no account token to it, and to read `stream.url` when the plan has none |
| `paused_timeout_v1` | The client sends it in `client_features` and promises to leave the player, with its own notice, on `410 playback_session_paused_timeout`: the server ended the session because it stayed paused longer than the administrator allows (§6.3). A client without it gets `410 playback_session_ended` for the same end. Attempt-sticky |
| `dv8_base_layer_compatibility_ids_v1` | The server honors `dv8_base_layer_compatibility_ids` on an `original_http` delivery, which limits `client_dv8_base_layer_fallback_v1` to the base-layer compatibility ids it names (§3). A server without it does not honor the list, and one whose delivery schema is closed rejects it as an unknown field, so a client sends the list only when this is advertised |
| `multipart_item_timeline_v1` | The client sends it in `client_features` and omits `start_position` to resume a multipart movie or split episode, so the server opens the part the saved position is in. The server then saves that attempt's progress, stop and history for a part on the item's whole timeline, where only the last part can mark it watched ([progress API](../progress-api.md#multipart-video)). An attempt without it saves nothing for a part. Attempt-sticky |

`plan_source_duration_v1` is the reason feature detection is a list and not a version
number: without it, a client cannot tell a server that never sends the runtime
apart from a server that knows this particular file's runtime is genuinely
unknown, and both look like an absent field.

`deliveries` reports the four *server-side* delivery values, not the three
delivery classes a client negotiates in. §4 gives the folding.

The client document does not list server transformations; administrators see
the inventory in `GET /api/v2/admin/system/hw-accel`
(`getAdminHardwareAcceleration`). It holds only what an eligible executor has
validated, and the planner uses nothing else. Most
entries come from the installed FFmpeg probe; pooled transcode nodes contribute
their own advertisements. `hdr_to_sdr_tonemap` additionally requires an
administrator-enabled hardware or software policy and a successful device-level
smoke probe for the applicable PQ, HLG, or SDR fallback-base source kind, or,
for Dolby Vision Profile 5 and compatibility ID `0`, the `dolby_vision` kind,
which only RPU-applying executors smoke, or, for PQ whose decoded range is full, the
`pq_full_range` kind, which only the software executor smokes. A client must
not assume a transformation exists because this document names it.

### 2.2 `POST /playback/start`

Requests a plan. Auth + `X-Profile-Id` required. Request body cap: **256 KiB**.
Body: `StartRequestV3`
([`start-request.schema.json`](../design/schemas/playback-v3/v3/start-request.schema.json)).

| Status | Type | Meaning |
| --- | --- | --- |
| `201` | — | A decision was made. Body is `DecisionResponseV3`: either `outcome: "playable"` with a `playback_plan`, or `outcome: "adaptation_unavailable"` with a `terminal`. |
| `400` | `malformed_request` | The body is not JSON, or `bandwidth_estimate_source` is sent without `bandwidth_estimate_kbps` |
| `401` | authentication types (§2) | No authenticated user |
| `404` | `not_found` | `file_id` does not exist, is marked missing, or this profile cannot see it |
| `409` | `idempotency_conflict` | This `playback_attempt_id` was already used for a *different* request, or a retried start adds `subrip_sidecar_v1` to an attempt negotiated without it |
| `409` | `installation_changed` | `installation_id` is not this server's (§2) |
| `422` | `validation_failed` | Failed validation (the `detail` is the validator's own text), a body that does not declare the finalized v3 shape (`protocol_version: 3` plus both capability evidence markers), missing `X-Profile-Id`, or `profile_id` disagreeing with the header |
| `500` | `internal_error` | An unexpected failure. A failed read of the file, the saved audio preference or the saved position also answers this, even when it is temporary |
| `503` | `dependency_unavailable` | The stored bandwidth reading for the device's connection could not be loaded, or the database was temporarily unavailable while looking up the attempt, reserving the stream, or saving the decision. `Retry-After` says when to send the same body again |

A file the profile is not allowed to see is `404`, not `403` — parental and
library restrictions do not confirm that a hidden item exists.

A pre-v3 or draft-v3 body is a `422 validation_failed` like any other invalid
body. There is no protocol negotiation and no fallback: the server decodes v3
or it refuses.

Note the layering: a request whose *body* is fine but whose *media* cannot be
played is not an HTTP error. It is a `201` with `outcome:
"adaptation_unavailable"` and a terminal reason from §7.3. HTTP statuses on this
endpoint describe the request; the decision lives in the body.

**Idempotency.** The server stores each `playback_attempt_id` alongside a
SHA-256 digest of the exact request body. Replaying a byte-identical body
replays the original response verbatim. Reusing the id with a different body is
`409 idempotency_conflict` — the id is a claim about *which* playback attempt
this is, so reusing it for different intent is a client bug the server refuses to
paper over. If the attempt is known but its session has since expired, the
response is a `201` terminal with reason `session_expired` rather than a replay
of a plan that no longer exists. A stored decision whose primary `stream.url` is
absolute is served by a media proxy; when the device has since become
`direct_only`, its replay is a `201` terminal with reason `replacement_required`
(retryable), and a replayed completed replan is the same terminal in a `200`. The
stored attempt and the live session do not change. An enrollment that cannot be
read answers `503 dependency_unavailable` with `Retry-After`.

Playable and terminal decisions are both durable attempts. A terminal start has
no `session_id` or plan identity, but its response and ownership are retained
under `playback_attempt_id` for the same TTL. This makes terminal retries obey
the same replay/conflict rules and gives terminal route events an addressable
authorization record.

A client generates a fresh `playback_attempt_id` per user-initiated playback and
reuses it only to retry a request whose response it did not receive.

**Omission is a request, not a default.** Two start fields mean "you decide" when
absent, and the server answers from stored user state rather than from a
constant:

| Field | Omitted | Present |
| --- | --- | --- |
| `start_position` | The profile's saved resume point, or `0` when absent or complete. For multipart video, the server opens the part the saved point is in ([progress API](../progress-api.md#multipart-video)). With `multipart_item_timeline_v1`, a positive rewatch position still resumes while the watched flag stays set. It is required when `progress_persistence` is `client` | Exactly that position. `0` means *start over*. From a client without `multipart_item_timeline_v1`, a part's saved whole-item position is converted to the position inside the right part |
| `audio_track_id` / `audio_track_index` | The profile's preferred audio track, resolved from the series preference, then the profile's audio-language setting, then the library override. Only tracks FFmpeg can decode are candidates while the file has one, so a track ffprobe names no codec for (AVS3 audio, for example) is passed over. Unless the series preference names the track, the request's capabilities then refine it: when the plan for the preferred track converts its audio (or does not plan) and the plan for another main track in the same language plays it unconverted with at least as many channels, that track plays. Commentary and audio-description tracks are never substituted in, and among several candidates the most channels, then Atmos, then the codec wins. A file with TrueHD 7.1 and E-AC-3 5.1 tracks plays the E-AC-3 track on a client without TrueHD and keeps TrueHD on one that decodes it. A client therefore omits the track when the viewer has not picked one, rather than echoing `effective_audio_track_index` | Exactly that track. When the file has no track at that index (a selection carried over from another episode or version), the file's default track plays and the plan carries `audio_track_unavailable`. A track FFmpeg cannot decode ends in the non-retryable `audio_conversion_unsupported` terminal |

`progress_persistence` separates the live session clock from durable resume
ownership. Omission (or `server`) means session progress may update the item's
resume/history normally. `client` keeps heartbeats, route diagnostics, and live
session state intact but suppresses those durable writes because the client
persists its own item-global timeline (for example through `/sync/progress`). A
client choosing that mode must send `start_position` explicitly, including
explicit `0`; the server never substitutes saved resume state for it.

Both are settled *before* planning, not after. This is not an implementation
detail a client can ignore: the plan's timeline is cut at the start position
(§5), and the audio track is part of the plan's identity (§9), so a route chosen
for position zero and then seeked is a different route than the one the server
would have chosen for the resume point. A client that resolves resume state
itself and sends the position explicitly gets identical behaviour — that is the
supported way to override the server's policy.

### 2.3 `POST /playback/{session_id}/replan`

Asks for a different plan for an existing session — after a failure, or because
the user changed a track or the quality. Auth + `X-Profile-Id` required. Request
body cap: 256 KiB. Body: `ReplanRequestV3`
([`replan-request.schema.json`](../design/schemas/playback-v3/v3/replan-request.schema.json)).

| Status | Type | Meaning |
| --- | --- | --- |
| `200` | — | `DecisionResponseV3`, plan or terminal |
| `400` | `malformed_request` | The body is not JSON, or `bandwidth_estimate_source` is sent without `bandwidth_estimate_kbps` |
| `401` | authentication types (§2) | No authenticated user |
| `403` | `permission_denied` | The session belongs to another user or profile |
| `404` | `not_found` | No such session, or its session has ended |
| `409` | `conflict` | `failed_plan_id` is not the session's current plan, `playback_attempt_id` is not the session's attempt, or a newer replacement is already active (`detail` names which); this `replan_request_id` was used for a different replan; or an earlier request with this `replan_request_id` left an unexpired lease without finishing, for example because its server stopped mid-replan |
| `409` | `installation_changed` | `installation_id` is not this server's (§2) |
| `410` | `playback_session_ended` | An administrator ended the session (`reason: "admin"`), the server ended it after 30 minutes without playback progress (`reason: "no_progress"`), or the server ended it after it stayed paused too long and the attempt did not list `paused_timeout_v1` (no `reason`) ([Playback API](../playback-api.md#progress-and-stop)) |
| `410` | `playback_session_paused_timeout` | The server ended the session after it stayed paused too long, and the attempt listed `paused_timeout_v1` (§6.3) |
| `422` | `validation_failed` | Failed validation, or no `X-Profile-Id` |
| `500` | `internal_error` | Store outage (other than the temporary stream-limit and stream-reservation failures under `503`) |
| `503` | `dependency_unavailable` | The request was cancelled while it waited for a replan slot (each API process runs at most 8 replans at once, half the plan store's connection pool when that is less than 8, and queues the rest), or the server began shutting down before it could publish the replacement transport, which ends the session. Also returned when the database is temporarily unavailable while the replan's stream limit is checked or its stream is reserved; nothing is stored, the old stream keeps playing, and `Retry-After` says when to send the same request again |

Checks run in this order: auth, viewer access and the `X-Profile-Id` header,
body decode and validation, concurrency slot, session lock, attempt lookup,
ownership, `playback_attempt_id` match, validation
again with the start's attempt-sticky features, live session, lease,
`failed_plan_id` match.
A `503` while waiting for a replan slot therefore means nothing was read or
written for the session, and the identical request can be retried unchanged. Note that the first validation
comes before every session lookup: a malformed body against a session that does
not exist answers `422`, not `404`.

**Leases.** A replan takes a 15-second lease on its `replan_request_id`. Replans
of one session run one at a time under the session lock, so a second request
carrying the *same* `replan_request_id` waits for the original and then replays
its response verbatim. Only a lease the original left behind without finishing,
for example when its server stopped mid-replan, answers `409 conflict` until it
expires. This is what makes a client's retry-on-timeout safe.

A store outage during replan is `500` or `503`, never `404`. Clients tear playback down on session-not-found, so a transient
store failure must read as retryable rather than as the session having vanished.

### 2.4 `POST /playback/route-events`

Reports what happened on the device. Auth + `X-Profile-Id` required. Request body
cap: **32 KiB**. Body: a single `RouteEventV3`, not a batch
([`route-event.schema.json`](../design/schemas/playback-v3/v3/route-event.schema.json)).

| Status | Type | Meaning |
| --- | --- | --- |
| `202` | — | Accepted. The body is `{event_id, outcome: "accepted"}`. |
| `400` | `malformed_request` | The body is not JSON |
| `401` | authentication types (§2) | No authenticated user |
| `403` | `permission_denied` | The session or attempt belongs to another profile, or the referenced session/attempt does not exist |
| `409` | `installation_changed` | `installation_id` is not this server's (§2) |
| `422` | `validation_failed` | Failed validation (including an `event_id` that is not a canonical UUID), or no `X-Profile-Id` |
| `429` | `rate_limited` | 120 events/attempt/minute or 600/user/minute exceeded |
| `503` | `dependency_unavailable` | Store outage |

The checks run in that order: auth, then body decode and validation, then the
rate limit, and only then the session-ownership lookup. The
limiter sits in front of the ownership lookup deliberately — it exists to bound
store reads as much as writes, so it has to precede the read that would establish
ownership.

Two consequences for clients. A `429` means "drop this event," never "retry it";
the events are diagnostics and losing one costs nothing. And an unknown session
is `403`, not `404` — the handler does not distinguish "not yours" from "not
there." A store outage during that lookup is `503`, so a `403` genuinely means
the event will never be accepted and should be dropped rather than retried.

A terminal decision returned by `POST /playback/start` has a durable attempt but
no playback session or plan. The client reports it with `event: "terminal"`,
the start request's `playback_attempt_id`, and no `session_id`, `plan_id`,
`plan_attempt_id`, or `plan_attempt_key`. The server authorizes the event through
the persisted attempt ownership and returns `202`.

Event names are those in §7.4; `plan_summary` needs `playback_plan_summary_v1`.
`diagnostics` is a string-to-string map of at most 32 entries (more is
a `422`), and the server keeps only the keys on its allowlist (§7.5),
truncating each value to 256 characters. Unknown keys are dropped silently; a
client sending them is not an error, it just achieves nothing.

### 2.5 Session liveness

A playback session lasts until the client stops it, the server stops it (for
example an administrator's stop), or the server decides it was abandoned. The four endpoints above
are not a heartbeat: a client that calls only those, while its player fetches
no media from this server, loses its session 90 to 105 seconds after its
`start` or its last `replan` that returned a playable plan (about five minutes
when a proxy node serves the media). After that its `replan` and progress
calls answer `404 not_found`, and a stop replays the receipt of the server's
own stop.

Every 15 seconds the server ends each session that has shown no activity for
**45 seconds**, or for **30 minutes** when the client's latest progress report
said the player was paused. A session that has never sent a progress report is
on the 45-second window. Neither window ends a session within **90 seconds** of its
`start`, of a `replan` that returned a playable plan, or of being rebuilt on
another server, however long it has been idle: a player that cannot start a
plan has no position to report, and this window lets it wait out a startup
timeout of up to 60 seconds and still ask for the next fallback. The windows are
fixed.

One case ends a paused session sooner. When the Silo iOS, tvOS, Android,
Android TV or Roku app (by the platform the start declared) goes silent while
paused, and the same account, device and client then starts another session, the
server ends the first one about **two minutes** after its last report, `replan`,
confirmed pause or media. It took the first player for closed. Audio-only files, Cast
receivers and Watch Together members are exempt. The end is recorded as
`expired`, and later requests answer `404 not_found`
([playback lifecycle](playback-lifecycle.md#sessions-a-device-left-behind)).

Activity alone does not keep a session. The server also tracks its playback
progress: media reaching the client or, for `original_http` and
`server_remux_progressive`, reports that show playback moving forward.

Media is body bytes of a successful response for an HLS media segment or for the
`stream.url`, from the server or a proxy node. An open `stream.url` response counts while it is sending, and a segment
counts once. A segment whose index is among the last four distinct ones sent
for the session does not count; a loop over five or more segments still does.

Reports answered `applied` show playback moving forward when, over at least 5
seconds of playing, added up across pauses, the position advances by at least a
quarter of that time. An advance between two reports of more than three times the time
between them plus 2 seconds is a seek and adds nothing. The position must also be
within the runtime the plan's source gives; without one, no report counts. This keeps a
client that has already downloaded the rest of its file. The server goes by when
reports arrive, and each server compares only the reports it received. For the
HLS deliveries, no report counts.

Nothing else counts: not a repeated position, a larger jump, a resume, a `replan`, a
request that fails, an open response that sends nothing, an init segment, a
playlist, a control-socket frame or any other activity below.

- After **5 minutes** without progress, the session stops counting toward the
  account's stream limit, paused or not. It stays open, and counts again once
  it progresses. A paused session also stops counting toward it **2 minutes**
  after its last activity, outside the 90-second startup window.
- Either way it still counts toward the transcode limit until it ends, because
  its encoder is kept for it. Limits are checked when a stream starts: a
  session that progresses again after another stream took its slot keeps
  playing, even if the account is then over its stream limit.
- After **30 minutes** without progress, plus up to about a minute so that
  progress on every server is counted, the session ends, however often its
  client reports. The 90-second window does not extend this. Its progress,
  replan and media requests then answer `410 playback_session_ended` (step 3).
- A pause in the latest accepted report or a confirmed remote pause protects
  the session from this end. After a resume the server allows five minutes for
  media or a moving position to reach the shared store. The paused timeout (§6.3) decides when it ends, with its setting (which
  can be off or longer than 30 minutes) and its Watch Together, Cast and
  audio-only exemptions, and the 30-minute paused window above still ends it
  once its client stops reporting.

These count as activity:

| Activity | Note |
| --- | --- |
| The `POST /playback/start` that created the session | Starts the clock |
| A `POST /playback/{session_id}/replan` that returns a playable plan | Counts once, and starts the 90-second window again; it is not a heartbeat |
| `POST /playback/{session_id}/progress` | The heartbeat. Progress reports are the only way to report a pause |
| A request for an HLS playlist or segment (`server_remux_hls`, `server_transcode_hls`) | Each request counts. Through a proxy node, see below |
| A request to the `stream.url` of `original_http` or `server_remux_progressive` | The session is kept while the request is open; its start and end count. Through a proxy node, see below |
| A valid `hello`, `ack`, or `result` frame on the control socket (below), and the socket closing after a `hello` | Opening the socket, its pings, and frames that fail validation do not count |

`capabilities`, `route-events`, `/sync/progress`, subtitle sidecar requests, and a
`replan` that is refused, ends in a terminal, or replays an earlier answer do
not count.

When a proxy node serves the media, this server does not see the media
requests. Instead the node records delivery in Redis as bytes of a playlist,
segment, or progressive response with a 2xx status reach the client, and a long
progressive response keeps counting while it flows. Media that is playback
progress goes to `silo:playback-progress:{session_id}`; a playlist, an init
segment or a segment sent again goes to `silo:playback-contact:{session_id}`.
Both count as activity. Each record lasts 36 minutes and is written at most once
every 20 seconds per session. Nodes also write the six minute
`silo:playback-delivery:{session_id}` record for media so older API servers can
see it. Older nodes use that record for every delivery. Delivery writes use a two-second
deadline that also bounds socket I/O, even when Redis socket timeouts are
disabled. On every sweep this server reads the records of its proxy-served
sessions and counts a live record as activity at
the time it was written. Such a session therefore ends five minutes after its
last delivery or other activity, give or take the 20-second write interval and
the sweep interval, or after the paused grace if its last progress report was a
pause. A record lives longer than five minutes so that even a late sweep still
finds the last delivery. The paused timeout still requires a paused progress report.
A client that fetches media without reporting progress, such as a Cast receiver
whose sender phone went to sleep, therefore keeps its session while it plays.
If Redis cannot be read, the sweep falls back to the other activity. Sessions
created through the Jellyfin compatibility layer are not marked as
proxy-served and do not get its longer graces. Any session, Jellyfin's
included, reads these records once it has gone a minute without progress, so
media a proxy sends counts for the two limits above. Reports that do not show
playback moving forward keep a session for about 30 minutes after its last
progress at most, unless the latest one said paused
([#666](https://github.com/Silo-Server/silo-server/issues/666)).

A client therefore:

1. Posts progress every 10 seconds while the session is open, playing or
   paused. That leaves room for several lost reports inside the 45-second
   window. A sample counts only when it is answered `applied` or `replayed`
   ([Playback API](../playback-api.md#progress-and-stop)).
2. Stops the session with `DELETE /playback/{session_id}` when playback ends,
   so the server releases its transcode and records the stop at once.
   Otherwise both wait until the session expires: 45 to 60 seconds after its
   last activity but no sooner than 90 seconds after its latest plan, about
   five minutes for proxy-served media, or about 30 minutes if the last
   progress report said paused (about two once the same device starts another
   session, as above). An unpaused client that keeps reporting the
   same position waits about 30 minutes from its last playback progress.
3. Treats `404 not_found` from `replan` or progress as the end of the session
   and, if the viewer is still watching, starts a new attempt (§6.2). A
   `410 playback_session_ended` means an administrator ended it, or the server
   ended it after 30 minutes without playback progress, and the client leaves
   playback instead: it does not start a new attempt by itself. The problem's
   `reason` member (`admin` or `no_progress`) says which, so the client can tell
   the viewer; an absent or unknown `reason` is the plain end. So does
   `410 playback_session_paused_timeout` (§6.3). Media requests for an ended
   session answer the same way: `410 playback_session_ended` after an
   administrator's, the paused timeout's or a no-progress end, `404` after any
   other
   ([Playback API](../playback-api.md#revocation)). A proxy node, and a
   request authorized only by the plan URL's `st`, answer every ended session
   `410`, so a client confirms a media `404` or `410` with a replan or
   progress post before it leaves.
4. If it opens the control socket, answers every command it receives with a
   `result` before the command's `deadline_ms` (below).

**`POST /playback/{session_id}/progress`** and **`DELETE /playback/{session_id}`.**
Auth + `X-Profile-Id` required. [Playback API](../playback-api.md#progress-and-stop)
defines their sequenced bodies, their `200` receipts, and their replay rules.
Progress `position` is the source position: the player position plus
`timeline_offset_seconds` (§5). The position also feeds resume and history
unless the session was started with `progress_persistence: "client"` (§2.2) or
plays one part of a multipart item without listing `multipart_item_timeline_v1`
(a multipart audiobook never saves a part's position). Every later `DELETE` for a session answers
`200` with `outcome: "replayed"` and the stored receipt.

Both can answer these errors:

| Status | Type | Meaning |
| --- | --- | --- |
| `400` | `malformed_request` | The body is not JSON |
| `401` | authentication types (§2) | No authenticated user |
| `403` | `permission_denied` | The session belongs to another user or profile |
| `403` | `profile_verification_required` | The profile is PIN-protected and `X-Profile-Token` is missing or invalid |
| `404` | `not_found` | No such session, (progress only) it has ended, or `X-Profile-Id` names no profile on this account |
| `409` | `progress_conflict` | (progress only) The sequence was already used for a different sample |
| `409` | `installation_changed` | `installation_id` is not this server's (§2) |
| `410` | `playback_session_ended` | (progress only) An administrator ended the session (`reason: "admin"`), the server ended it after 30 minutes without playback progress (`reason: "no_progress"`), or the server ended it after it stayed paused too long and the attempt did not list `paused_timeout_v1` (no `reason`) |
| `410` | `playback_session_paused_timeout` | (progress only) The server ended the session after it stayed paused too long, and the attempt listed `paused_timeout_v1` (§6.3) |
| `422` | `validation_failed` | Failed validation (a non-positive sequence, a `stop_id` that is not a canonical UUID or is one the server reserves, a final sample missing `sequence` or `position`), or no `X-Profile-Id` |
| `503` | `dependency_unavailable` | Store outage |

Progress and stop work on any API replica: both run against the attempt row.
Only the replica that holds the session in memory counts a progress sample as
activity, and that replica still ends the session when its own window runs
out. `replan` sees only the sessions held in memory by the API process that
answers, so a deployment with several API replicas needs session affinity for it
and for progress. The reconstruction in §4.1 covers media requests. A control
ticket or handshake restores the owner's live session from its stored session
recipe as a control-only copy, so `replan` still answers `404` until a media
request rebuilds the session. The control socket frames below have no JSON Schema under
`docs/design/schemas/playback-v3/`; this section is their contract.

**Control socket.** `GET /playback/sessions/{session_id}/control/ws` is
optional. It adds to progress reports and does not replace them: it carries no
position or pause state. The client first mints a single-use ticket with
`POST /playback/sessions/{session_id}/control/ws-ticket` and offers it in the
WebSocket subprotocols; [Realtime API](../realtime-api.md#owner-bound-playback-control-handshake)
defines the handshake and its problem answers (`404 not_found` for an unknown
session, `410 playback_session_ended` for a stopped one, and
`410 playback_session_paused_timeout` for one the paused timeout ended when the
attempt listed `paused_timeout_v1`). The server treats the
socket as connected only after the player sends a valid `hello`:

```json
{"type": "hello", "session_id": "…", "client": {"name": "…", "version": "…"}, "capabilities": {"commands": ["plan_invalidated"]}}
```

`session_id` must be the session in the socket's path, `client.name` and
`client.version` must not be empty, and every name in `capabilities.commands`
(which may be empty) must be one the server knows: `pause`, `unpause`,
`play_pause`, `seek`, `set_volume`, `stop`, `terminate`, `display_message`,
`server_restarting`, `server_shutting_down`, `play_media`, `set_audio_track`,
`set_subtitle_track`, or `plan_invalidated`. Otherwise the server ignores that
`hello`, and the socket counts as connected only once a valid one arrives. The
list does not limit what the server sends.

Every command the server sends is one frame:

```json
{"type": "command", "command_id": "…", "session_id": "…", "name": "terminate", "reason": "…", "issued_by": {"kind": "admin"}, "deadline_ms": 3000, "payload": {}}
```

`reason`, `issued_by` and `deadline_ms` are optional, and `payload` is
always an object. `reason` is the one place a command's reason travels. For
an administrator's `stop` or `terminate` (`issued_by.kind` is `admin`) it is
the free-form text the administrator typed, and a player that supports it
shows it with its notice. For an administrator's `server_restarting` it
defaults to the machine code `server_restart_requested`, and for
`plan_invalidated` it is a machine code repeated in its payload (§6.1).
`payload` holds the command's own arguments: `display_message` carries
`{"message": "…"}` and adds `title` only when the administrator gave one, and
an administrator's `stop` or `terminate` carries an empty object.

As soon as the socket is open, the player can receive an administrator's
`stop`, `terminate`, or `display_message`, and the `server_restarting` notice;
once it is connected, also `plan_invalidated` (§6.1) and an administrator's
`pause` or `unpause`. It may acknowledge a command with `{"type": "ack",
"command_id": "…", "session_id": "…", "status": "accepted"}`, and answers it
with `{"type": "result", "command_id": "…", "session_id": "…", "status":
"completed"}`, or `"rejected"`. An `ack` or `result` answers a command only if
it carries that command's `command_id` and this socket's `session_id`. A
command with a `deadline_ms` that gets no valid `result` in time stops the
session, and so does a `completed` result to `stop` or `terminate`. A
`rejected` result stops it only for `plan_invalidated` (§6.1).

---

## 3. Capability evidence tiers

The hardest problem in this protocol is that clients lie — not maliciously, but
because platform APIs vary in how much they actually know. Android can enumerate
`MediaCodecList` and answer "this exact decoder supports H.264 High@4.1 at 8-bit
up to 1920×1080@60". A browser can only answer `isTypeSupported("video/mp4;
codecs=avc1.640028")` → true. Apple can attest that VideoToolbox handles a codec
family but not enumerate levels.

So a client declares *how it knows*, per media type, and the server applies a
different strictness to each tier. `video_evidence` and `audio_evidence` are
required and are one of:

| Tier | Who reports it | What the server does with it |
| --- | --- | --- |
| `exact` | Android (`MediaCodecList`) | Full strict validation. The server walks `video_decode[]` and requires a hardware entry matching codec, profile, level, bit depth, and every `max_*` bound. Only this tier can earn a validated audio **passthrough** claim. |
| `platform_attested` | Apple (platform-backed Aether decoder stack) | Same walk. Profile and level are **skipped for hardware entries** because the platform cannot enumerate them; explicitly opted-in software entries enforce any profiles/levels the pinned stack supplies. All other bounds still apply. |
| `declared` | Web (`isTypeSupported`) | Flat list match: `codecs_video` / `codecs_video_hardware` membership. A `video_decode[]` entry naming the source codec can only narrow that match (its bounds must admit the source; `hardware` is ignored); it never grants a codec the flat lists lack. The web sends the H.264 bit depths its probes accepted, such as `{"codec":"h264","bit_depths":[8]}` when the browser refuses H.264 High 10. |

Four rules follow from the table and are easy to get wrong:

**A flat claim without backing detail is a refusal, not a pass.** On `exact` and
`platform_attested`, if a codec appears in `codecs_video` but no `video_decode[]`
entry names that codec with `hardware: true` (or an explicitly opted-in bounded
software entry), the source is *not* eligible for a
direct route. The plan is downgraded and carries the decision reason
`evidence_insufficient_for_direct` plus the matching degradation warning, which
distinguishes "your evidence didn't support this" from "your device said no." A
client advertising a strict tier must populate `video_decode[]`; the flat lists
alone earn it nothing. On `declared` the flat lists grant eligibility and any
`video_decode[]` entry only restricts it, so that tier never produces this signal.

Note the precise trigger: the signal fires only when *no* entry named the codec.
If an entry matched the codec but the source exceeded one of its bounds — a
4K file against a `max_height: 1080` decoder — that is a real device limit, and
the plan is downgraded with no evidence warning. The two cases mean different
things and a client should not conflate them in its telemetry.

Software decode remains explicit. At `exact` and `platform_attested`, a
`hardware: false` entry participates only when the request advertises
`software_video_decode_v1`; the same codec, bit-depth, dimension, frame-rate,
bitrate, and supplied profile/level bounds are then enforced. Existing clients therefore retain the
historical hardware-only behavior at these tiers.

Download creation reuses this bounded vocabulary additively inside `caps`:
`client_features`, `video_evidence`, and `video_decode` have the same meanings
and limits. Opting in requires a non-empty exact/platform-attested detailed
list; malformed partial opt-ins are rejected rather than falling back to flat
claims, so the `declared` narrowing entries playback accepts are refused there. This matters when hardware and software decoders have different
ceilings: the flat `max_resolution` remains a coarse device ceiling, while the
detailed entry decides whether a particular original file is safe. Apple keeps
the legacy coarse ceiling at 1080p so older servers fail safely; a detailed
hardware entry may independently preserve a 4K original on a new server.
Legacy flat-only download clients keep the previous resolver behavior. When a
file's probe metadata is too sparse for the detailed bounds walk to run at
all, the flat claims decide instead — including the coarse `max_resolution`
ceiling — so sparse metadata cannot widen eligibility beyond the flat
contract.

**An omitted bound means "unconstrained", not "unknown".** Within a
`video_decode[]` entry, an empty `profiles`, `levels`, or `bit_depths` list and a
zero `max_width` / `max_height` / `max_frame_rate` / `max_bitrate_kbps` are each
*skipped*, not failed. An entry that names a codec and nothing else therefore
claims that decoder handles every variant of it. That is a strong claim, and on
`exact` it is the client's job not to make it carelessly: the server will honour
it and hand back a direct route. Report what the platform actually enumerated.

**What `max_frame_rate` means depends on the evidence tier.** On `exact`, it is
the rate the decoder sustains at the entry's `max_width` x `max_height`, as
Android measures it. When both sizes are present, a copy route (playback, or a
download keeping the original) lets a smaller frame run faster within the same
rate of 16x16 macroblocks (`mbs(width, height) * fps <= mbs(max_width,
max_height) * max_frame_rate`), up to 60 fps: a 4K30 decoder takes 1080p60 but
not 1080p120 or 720p120, and a 1080p30 one takes 720p60 but not 1080p60. The
60 fps stop exists because Android also caps a smaller frame's rate by the
codec's overall frame-rate range, which the entry does not carry. On
`platform_attested` and `declared`, the entry is a tested envelope and its rate
is an absolute limit. On every tier the sizes always bind, and so does the rate
without both sizes. Choosing the size of an H.264 playback encode applies the
macroblock-rate rule, without the 60 fps stop, on both detailed tiers. It also
applies the frame, macroblock-rate and bitrate limits of the entry's highest
`levels` value, and prefers entries that list the High profile.

The three list bounds are also not matched the same way, which matters when
populating them:

| Field | Match |
| --- | --- |
| `profiles` | Case-insensitive profile identity against the source profile. H.264 ignores presentation separators, and a decoder reporting Baseline also accepts the narrower Constrained Baseline source profile; the reverse is not inferred |
| `levels` | **At-least**: any listed level ≥ the source level passes. An `exact` hardware HEVC entry also passes a source tagged above its highest level when both levels share a picture-size family (4–4.1, 5–5.2, 6–6.2) and the source's luma sample rate and bitrate fit the entry's level, with bitrate held to the Main-tier limit and the sample rate taken at no less than 60 fps, since the stored frame rate is an average. A tag in a larger family (6.x on a 5.x decoder, for example) passes on the same terms only when the source's coded picture size and the decoded picture buffer its SPS declares fit the entry's level (H.265 A.4.1, A.4.2); an unknown buffer fails |
| `bit_depths` | Exact integer equality |

So a decoder that tops out at H.264 level 4.1 may report `[41]` and still
validate a level-3.0 stream, while a decoder that handles 8- and 10-bit must
list both — `[10]` alone rejects an 8-bit source. Levels use the integer form
(4.1 → `41`), except HEVC, which uses `general_level_idc` (5.1 → `153`), the
value FFmpeg probes. The HEVC family rule exists because encoders also choose
the level from their declared buffer and peak bitrate: x265 tags a 4K24 encode
with a 180 Mb/s VBV ceiling as 5.2, though a 5.1 decoder handles its pictures.
A larger family allows a larger picture buffer (16 pictures at 4K in level 6
against 6 in level 5), so a cross-family tag needs the stream's own buffer: the
scanner reads `sps_max_dec_pic_buffering` for HEVC tracks tagged level 6 or
higher into the track's `max_dec_pic_buffering`, and playback's probe repair
(at playback start and on detail views; library scans skip unchanged files)
reads it for files scanned before that. The planner takes the coded picture as
each stored display dimension rounded up to 64 samples. The scanner records 0,
which fails like an unknown buffer, when the SPS codes a larger picture (a
conformance window that crops more than block padding), the PPS enables tiles
(level 6 allows more of them than level 5) or the parameter sets can't be
parsed, so a completed repair is not repeated. A read that storage failed or
that timed out records nothing and is retried. The value is stored probe
state. API responses leave it out.

**Every validated video route requires complete routing metadata.** Before any
tier logic runs, the server requires video codec, bit depth, width, height,
frame rate, and bitrate. Profile and level are decoder bounds instead: an
`exact` entry that supplies either bound cannot validate a source whose matching
probe value is absent or unknown, while an omitted bound keeps the explicit
“unconstrained” meaning above. This permits server adaptation of sources such as
VP9 whose probe reports an unknown level without allowing that sentinel to
satisfy a concrete client limit. A source missing the routing fields is
ineligible for any route and this case is *not* reported as
`evidence_insufficient_for_direct` — the client's evidence was never the
problem.

**Passthrough requires `exact` audio evidence.** A validated passthrough claim
(bitstreaming E-AC-3/TrueHD to a receiver) additionally requires the
`layout_aware_passthrough` feature in `client_features`, the codec listed in
`audio_passthrough.passthrough_codecs`, and a matching
`audio_passthrough.entries[]` whose `channel_counts` and `layouts` cover the
source. Only a client that can enumerate real sink layouts — the Android audio
HAL — can supply that. `platform_attested` and `declared` audio evidence still
qualify for ordinary decode/copy routes; they simply cannot earn
`claims.audio.passthrough = true`.

**Native HDR presentation is decided against the output, not the decoder.**
`output.hdr_details` (the display or receiver actually attached) takes
precedence over `client_capabilities.hdr_details` (what the device could do in
principle). A source whose dynamic range is recorded as `hdr_unknown` — legacy
rows that only stored a file-level HDR boolean — is treated as HDR10 when the
output supports HDR10, and the plan carries the `hdr_range_assumed_hdr10`
degradation warning. Refusing to play those outright would be worse than an
assumption the client is told about.

An `hdr10_plus` source is HDR10 with dynamic metadata that HDR10-only displays
ignore, so an output that claims HDR10 but not HDR10+ takes it as HDR10, within
its HDR10 ceilings, and the plan claims HDR10. The jellycompat device profile
checks follow Jellyfin 10.11: each HDR10+ range type (`HDR10Plus`,
`DOVIWithHDR10Plus`, `DOVIWithELHDR10Plus`) satisfies a positive
`VideoRangeType` condition that its form without HDR10+ (`HDR10`,
`DOVIWithHDR10`, `DOVIWithEL`) satisfies, any condition for an HLS copy, and
is excluded by a negative condition that excludes that form. A file therefore
keeps the routes it had before its HDR10+ metadata was detected, with one
change Jellyfin makes too: a client that excludes the HDR10+ range type while
accepting its form, such as Jellyfin Android TV on a display without HDR10+,
gets an HLS copy of the same stream instead of direct play.

FFmpeg reports HDR10+ only as frame side data, so the scanner decodes the first
frame of the primary video stream when it is PQ. A stored first video track
carries `hdr10_plus`, `false` included, only once that frame has been read. A
PQ track without the key was probed before this check, or the read failed, or
playback's probe repair rewrote it; the repair skips the frame read to stay
within its budget and keeps a recorded status only when the reprobed stream
is unchanged. A failed read is never recorded as "not HDR10+", so a
misbehaving ffprobe cannot mark the library that way. The
`backfill_hdr10_plus` task, at startup and daily, reads the first frame of the
unchecked files and sets `hdr10_plus`, for an HDR10+ file `video_range_type`,
and `frame_color_range` (below), writing only while the file and the track
still match the row it read.

The same read records the frame's color range as `frame_color_range`
(`unknown` when the frame carries none). The decoder takes the range from the
bitstream before the container's tag, so the two can disagree; `color_range`
keeps the tag, which the live stream probe at transcode start compares. A PQ
track checked for HDR10+ before the range was recorded is read once more by
the same task, which adds only `frame_color_range`.

A client may additionally report the raw display probe in `output.display`
with an evidence tier:

```json
"output": {
  "hdr_details": { "hdr10": true, "dolby_vision_profiles": [] },
  "display": { "hdr_evidence": "exact", "hdr_types": { "hdr10": true }, "display_id": "0" }
}
```

`hdr_details` stays the native-output authority (decoder ∩ display) and keeps
its meaning on older servers. `display.hdr_evidence` is `exact` when the
platform answered (an empty `hdr_types` is then a confirmed SDR panel) or
`unknown` when it could not (no display, unsupported API, null capabilities,
probe failure). When `display` is present at all, the server never falls back
from a missing `output.hdr_details` to `client_capabilities.hdr_details`, and
`unknown` disables every native HDR and Dolby Vision output claim, and an exact
record narrows `hdr_details` to the ranges, HDR10 ceilings, and Dolby Vision
levels the panel actually carries (a contradiction is rejected at validation). Clients that have separated decoder
facts from output facts must send `display` so a decoder capability can never
be promoted to a native-output promise. A client that sends `display` must
always send `output.hdr_details` too, because a server without
`output_display_evidence_v1` ignores `display` and would otherwise fall back to
`client_capabilities.hdr_details`; the feature token tells the client whether
the evidence tier is being honored.

There are three delivery-scoped exceptions. An `original_http` capability
carrying the validated claim `client_managed_dynamic_range_v1` asserts that its
executor accepts the declared source range and resolves presentation against
the live output after receiving the original bytes. The planner may therefore
deliver HDR or Dolby Vision through that class even when the active sink does
not natively advertise the source range.

The narrower claim `client_dv8_base_layer_fallback_v1`, also `original_http`
only, asserts that the executor decodes a single-layer Dolby Vision Profile 8
stream through an ordinary HEVC decoder and presents its standards-compatible
base layer when the output lacks native Dolby Vision. The delivery may narrow
the claim with `dv8_base_layer_compatibility_ids`, the base-layer
compatibility ids its executor has been shown to present (at most 16, each
0–15, no repeats); a source whose id it does not name is refused, and an
absent or empty list keeps every standard id. Only a server that advertises
`dv8_base_layer_compatibility_ids_v1` honors the list, and an older server
with a closed delivery schema rejects the field, so a client sends the list,
and a client that has shown only some ids to work makes the claim, only when
that feature is advertised. The server keeps every
other gate: the source must be Profile 8 with no enhancement layer and a
compatibility id in the standard Profile 8 set (`1` is HDR10, `4` is HLG,
`2` is BT.709 SDR; `0`, `3`, `5`, `6`, and unknown ids fail closed), scan-proven
base-layer metadata (a DV configuration record, an explicit compatibility id,
and a present base layer, matching the tone-map path), the active
output must carry that base range, and the HEVC stream must fit the client's
decode bounds. The plan is then `validated_original_playback` bytes with
`decision_reason: client_dv8_base_layer`, `effective_recipe.dynamic_range` set
to the base range, `claims.video.dolby_vision: false` with
`dolby_vision_reason: base_layer_compatible_hevc`, and the
`dolby_vision_base_layer_only` degradation warning. A native Dolby Vision route
wins over the claim whenever the `original_http` capability can carry it;
when that delivery refuses the native plan (an HDR10-only executor on a
DV-capable output) the base-layer route is used instead. The executor reports
`dv8_base_layer_decoder_unavailable`, `dv8_base_layer_output_mismatch`, or
`dv8_base_layer_metadata_mismatch` as a typed failure when it cannot honor the
promise, and the plan's attempt key (which includes the effective range) keeps
the native and base-layer plans distinct in the replan ladder.

`client_dv10_base_layer_fallback_v1` is the same promise for AV1: the
executor decodes a single-layer Dolby Vision Profile 10 stream through an
ordinary AV1 decoder. It is a separate claim because the Profile 8 claim
promises an HEVC decoder, and neither claim covers the other profile. The
server applies the same gates to an AV1 source tagged Profile 10, with the
same compatibility ids (`1`, `4`, and `2`; Profile 10.0 has no compatible
base layer and fails closed), and the AV1 stream must fit the client's decode
bounds. `dv8_base_layer_compatibility_ids` narrows the Profile 8 claim only.
The plan carries `decision_reason: client_dv10_base_layer`,
`dolby_vision_reason: base_layer_compatible_av1`, and the same
`dolby_vision_base_layer_only` warning, and the executor reports
`dv10_base_layer_decoder_unavailable`, `dv10_base_layer_output_mismatch`, or
`dv10_base_layer_metadata_mismatch` when it cannot honour the promise.

None of these exceptions applies to `progressive` or `hls`: those server-packaged
streams remain output-gated. The output snapshot is still retained for plan
identity, diagnostics, output-change replans, explicit Dolby Vision
transformation selection, and future server tone-map targeting.

The web client probes native HEVC Main 10 HDR10 using the `hvc1` PQ,
Rec. 2020 and SMPTE ST 2086 configuration at 2160p24 and 2160p60.
A deadline bounds both queries. Firefox on an SDR output also needs a
tone-mapping route because a positive decode result alone can leave PQ
codes unmapped. Native Dolby Vision requires a definitive media-element
answer for `dvh1.05.06` or `dvh1.08.06`. The latter covers Profile 8.1 only.
Safari uses this evidence for native HLS and declares `native_hls_playback_v1`.
Other browsers use the evidence for progressive playback. An MSE answer
cannot by itself authorize a media-element original. The HEVC probe says
nothing about AV1 or VP9, so a native HDR10 remux of those codecs is offered
only when the client makes no `client_managed_dynamic_range_<codec>_v1` claim.

A server advertising `codec_managed_dynamic_range_v1` accepts
`client_managed_dynamic_range_<codec>_v1` on `original_http`, with
`hevc`, `av1`, `vp9` or `h264` as the codec. The web player sends these
claims only for tested ten-bit decoders with a suitable presenter.
Older servers ignore them and may choose a packaged route. The generic
`client_managed_dynamic_range_v1` remains valid and covers all codecs
the delivery advertises. A managed original carries no native HDR or
Dolby Vision claim. Only that candidate can bypass the delivery's native
range checks. On web, Dolby Vision base playback requires scan-proven
HEVC Profile 7 with compatibility ID 6 or single-layer Profile 8 with
ID 1, 2 or 4.

The planner prefers a remux preserving native Dolby Vision over a web
base layer. It also prefers a native HEVC HDR10 remux that copies both
tracks on an HDR display or preserves E-AC-3 on native HLS. The managed
route can then handle a compatible original before a conversion that
would remove metadata. See [browser presentation](web-decode-engine.md).

---

## 4. Deliveries

A delivery is *how bytes reach the player*. The server works in four values; the
client negotiates in three classes.

| Server `delivery` | Client class | What it is |
| --- | --- | --- |
| `original_http` | `original_http` | The source file, byte-for-byte, over HTTP with range support |
| `server_remux_progressive` | `progressive` | Repackaged into a new container, streamed as one chunked response |
| `server_remux_hls` | `hls` | Repackaged into HLS segments; codecs untouched |
| `server_transcode_hls` | `hls` | Re-encoded and segmented |

Because `original_http` carries the complete source file, a client may put
`client_selected_audio_track_v1` in that delivery's `validated_claims`. The
claim says it maps `selected_tracks.audio.index` onto its probed source
inventory, so selecting a non-default audio track does not by itself require
the server to remux the file. Without the claim, the server sends the
original only when the selected track is the container default. For platform
`web` it must also be the first audio track: Chromium ignores the default
flag in Matroska and WebM, and Firefox in every container; both play the
first track. A browser that starts an MP4 on its default track, as Chromium
has since version 115, adds `native_mp4_default_audio_v1` to the same list
and also gets an MP4 whose default track comes later. A client that claims
track selection but cannot honor the identity reports a typed playback
failure so the bounded replan ladder can choose a packaged route.

A `server_remux_progressive` stream is forward-only: it has no byte ranges, and
a request for it always starts at the plan's position. The server closes it
after it makes no write progress for the stream stall window (see
[streaming write deadlines](streaming-write-deadline.md)), which a paused
client causes once its buffer is full. A client cannot resume such a stream
where it stopped and has to open a new one at that position. The web player
does this with a `seek_reanchor` replan (§6) when playback resumes after a
minute idle, and falls back to its reconnect (§6.2) when the replan is refused.
It does not do this in a watch-together room, whose transport the room
controls; a room member who pauses past the stall window is not recovered this
way.

`client_playback_context.deliveries` is keyed by **class**, because a client's
answer to "can you play HLS" does not differ between a remux and a transcode —
the same player component handles both. The server folds its four values into
three when checking eligibility, and reports the specific one it chose in the
plan.

Each `deliveries` entry describes one class:

| Field | Meaning |
| --- | --- |
| `enabled` | The client is *willing* to use this class right now (user setting, network policy) |
| `supported_on_device` | The client is *able* to — the platform has a player for it at all |
| `failure_reason` | Optional free text explaining a `false` above; diagnostics only |
| `containers`, `video_codecs`, `audio_decode_codecs` | Flat lowercase name lists |
| `audio_passthrough_codecs` | Bitstream-out candidates; only ever honoured under the `exact` tier (§3) |
| `max_channels` | Optional ceiling on the channel count of the audio stream this class delivers: the most channels the client can play from it. A track above it is never copied to this class: the planner converts it to AAC within the ceiling, on a video-copy remux when the video can be copied there. A value of zero or less means no ceiling. A client whose player downmixes surround itself omits it; one whose output cannot render more channels than it sets it. Per-sink passthrough limits belong in `output.audio_passthrough.entries` |
| `max_channels_by_codec` | Optional ceiling per audio codec on top of `max_channels`, keyed by the codec names of `audio_decode_codecs` (at most 32 entries): `{"aac": 2}` from a client that decodes AAC only in stereo but plays E-AC-3 5.1. A track in a listed codec above its ceiling is never copied to this class, and an AAC conversion stays within the `aac` entry. Other codecs follow `max_channels` alone. A value of zero or less means no ceiling |
| `hdr_details` | Optional per-class HDR support, overriding the device-level value |
| `subtitles` | `sidecar_text`, `ass_styling`, `embedded_bitmap`, `sidecar_bitmap`, `font_attachments`, the legacy `embedded_text` hint, and optional `native_embedded` attestations (§8) |
| `features` | Class-scoped feature strings |
| `auth_header_refresh` | The client can re-fetch stream auth headers without restarting playback |
| `validated_claims` | Claims the client asserts it has verified for this class |
| `transformations` | Client-executed transformations offered for this class (§11) |

The delivery feature `explicit_codec_lists_v1` makes an empty video or audio
codec list authoritative. Without it, empty lists keep the legacy fallback
to device-wide support. This matters when only MSE accepts a codec.

The web player lists the H.264 bit depths available across its decoders
in `video_decode`. On a delivery with `h264_8bit_only_v1`, it accepts only
8-bit H.264 copies. An 8-bit H.264 transcode remains eligible even when the
source is High 10. Servers advertise support for this restriction under the
same feature name. When only the native player accepts High 10, the web
client adds `native_only_h264_high10_v1` to the original's validated claims.
It adds `native_only_hevc_v1` when the media element decodes HEVC and
WebCodecs does not, as in Firefox. Such an original must use a native
container, native audio and an audio track the browser starts on by itself.
Otherwise the planner starts with a remux that copies the video. Servers that do not know the
HEVC claim offer the original first, and the player rejects it. With older servers the web player retains a native High 10
claim. Otherwise it limits all paths to 8 bits when any active H.264
delivery requires it. Older servers cannot express both limits at once.

Both booleans must be true for the class to be eligible; they are separate
because "the user turned HLS off" and "this device has no HLS player" call for
different degradation warnings and different diagnostics. A class the client
omits entirely is unavailable — the server will not guess.

`client_managed_dynamic_range_v1`, `client_dv8_base_layer_fallback_v1`, and
`client_dv10_base_layer_fallback_v1` are valid only as `validated_claims`
entries on `original_http`. None is a selectable transformation: the server
supplies the source and the client executor probes and routes it internally. If that
executor later reports a typed load failure, normal attempted-plan-key
exclusion applies. Until a server tone-map recipe exists, an exhausted HDR
original route terminates honestly rather than pretending an ordinary video
transcode can produce a supported result.

`stream.header_refresh` tells the client what to do when the stream URL's auth
expires: `none` means the URL is stable for the session, `session` means
re-request headers from `header_refresh_url` rather than restarting playback.

### 4.1 Header-authenticated media URLs

`header_authenticated_media_v1` is an engine-neutral client opt-in. A client
uses it only after the server advertises the same token, then includes it in the
top-level `client_features` on start and replan requests. It negotiates *how*
media URLs authenticate; `authorized_media_origins_v1` (below) separately
negotiates *which origins* may serve them.

With `header_authenticated_media_v1` alone, the server returns only relative
URLs on the authenticated API origin:

- direct and progressive remux: `/stream/{session_id}` (an ordinary `seek`
  parameter may still be present);
- remux/transcode HLS: `/playback/transcode/{session_id}/master.m3u8`, with
  relative, credential-free segment URLs in the manifest;
- subtitle artifacts, inventory sidecars and font bundles:
  `/stream/{session_id}/subtitles/...`.

None of those client-visible URLs contains the signed playback token (`st`) or
a token-bearing proxy path, and no proxy or transcode-node origin is returned.
A pooled transcode node may still execute HLS behind the API server; the API
relays its manifest and segments over the same authenticated client route.
Direct-play and progressive-remux proxy routes are bypassed because those
nodes accept a signed URL token rather than the user's API credential. The
shared node-routing resolver then applies the workload's execution and egress
policy. For example, `remux_execution=worker_only` makes an API-executed
progressive remux illegal, so the server plans the same recipe as
`server_remux_hls` when the client supports HLS; a pooled transcode node can
execute that recipe while the API remains the media origin. A progressive-only
client receives a non-retryable `local_transcode_disabled` terminal because
retrying cannot create a legal route.

In routing policy, **worker** means either a proxy node or a transcode node.
Progressive remux has proxy-worker, API, and transcode-node-to-proxy execution
shapes; HLS remux has transcode-worker and API execution shapes. Consequently,
`remux_execution=prefer_transcode` ranks the transcode-node shape first without
changing the delivery selected for the client. A progressive remux can run
FFmpeg on the transcode node and relay its single chunked response through the
selected proxy. The execution choice remains independent of egress—a proxy
origin can serve bytes produced by a transcode node without becoming the
executor itself.

Both halves of the transcode-node-to-proxy transport advertise their contract
through `/hw-capabilities`: transcode nodes publish
`progressive_remux_execution_v1`, and proxies publish
`progressive_remux_relay_v1`. That route requires both markers. A
proxy-executed progressive remux requires only the proxy's execution capability
and remains eligible when relay capability is absent. During a rolling upgrade,
an older node is therefore excluded from only the shapes it cannot serve before
a client receives a URL rather than failing the stream on its first request.
Proxies also publish `remux_range_refusal_v1`: a proxy-served progressive remux
URL carries `remux_range=refuse` (`progressive_range_refusal_v1`) only when its
proxy advertises it, because an older proxy streams a mid-stream range from the
origin. The proxy refuses before it relays, so a transcode node needs no marker
for it.
The transcode-executed shape also requires the shared node-recipe store. The API
writes the plan-scoped transport record before publishing the proxy URL; the
API's resolve checks it before the transcode node starts each progressive
response, and a stop deletes it or a force reload revokes it
([transcode nodes](transcode-nodes.md#resolve)). This durable authority prevents a signed URL whose
token remains valid after a node replacement from resurrecting stopped FFmpeg
work. When the store is unavailable, route selection excludes only this shape.

**Resume leading-picture drop.** A seeked progressive copy starts at the
keyframe before the requested position. For HEVC that keyframe can be an
open-GOP CRA whose leading (RASL) pictures reference frames the copy never
sent, and macOS Firefox rejects the stream there instead of skipping them. For
that client and an HEVC source the planner freezes a best-effort request into
the session, the remux recipe card and the stream token (`rlpd`). The executor
applies `noise=drop=lt(pts\,startpts)*not(key)` only when the response starts
past zero and its FFmpeg's `noise` filter takes the `drop` expression (probed
once per binary). It is not a plan transformation or a required capability: an
executor without the filter, or one that predates the claim, serves the plain
copy, so it never narrows where the route may run.

macOS Firefox also shows nothing from a stream whose first picture is a CRA,
so under the same claim the executor leads a seeked copy that starts on one
with the source's own first frame, an IDR that shares the file's parameter
sets (`remuxIDRPrimer`). The video comes from an ffconcat list on stdin (that
frame, then the source from the copy's first keyframe), audio from the usual
seeked input shifted by `-itsoffset`. A matching `noise` drop keeps only the
primer frame ahead of that keyframe and drops the keyframe's leading pictures.
The copy must start on the keyframe the plan's timeline starts on, so the plan
adds its `stream_origin_seconds` to the stream URL as `origin`. The executor
finds that keyframe and the first one in the source's Matroska Cues
(`keyframes.Load`, cached per file version) and reads the first slice of each
block to check the first is an IDR and the origin's is not, which skips
closed-GOP encodes. No FFmpeg runs for it: the lookup has a 300 ms budget,
at most eight run at once, and when it misses, overruns or finds every slot
busy, the executor serves the plain copy at once. A source without usable
Cues, such as MP4 or MPEG-TS, or a URL without `origin`, gets the plain copy.
A primed response reads the source twice.

**Copied AAC framing.** MPEG-TS carries AAC as ADTS, which fragmented MP4
cannot hold, and FFmpeg does not insert `aac_adtstoasc` on its own under
`delay_moov`. A progressive remux that copies audio therefore records the copied
track's codec in the remux recipe card and the stream token (`cac`), and the
executor adds `-bsf:a aac_adtstoasc` only when that codec is AAC; the filter
rejects every other codec. The claim is empty when audio is transcoded. A token
without it, or an executor that predates it, serves the plain copy, so an
MPEG-TS AAC remux still fails there until both the API and that executor carry
the claim. HLS applies the same filter when it copies AAC into fragmented MP4
segments (`HLSCopiesAACIntoFMP4`): MPEG-TS segments carry ADTS as it is, and a
transcode node must confirm the copied codec for such a run, so an older node
that ignores it is refused instead of failing after the first segment.

**Theme audio.** Detail-page theme songs use the same routing policy without
becoming playback sessions (`internal/themedelivery`). Original theme audio
resolves as `direct_play`/`direct`; an AAC conversion resolves as
`remux`/`progressive_remux`, so `remux_execution=prefer_transcode` converts it
on a transcode node relayed by a proxy. Each authorization reserves capacity
under a fresh `theme-` identity, signs a token that lives no longer than the
theme grant, and, for the transcode shape, writes its node recipe with the same
bounded lifetime; nothing is stopped explicitly. Proxies serve theme tokens only
on `/stream/theme/{token}` and publish `theme_audio_egress_v1`; transcode nodes
accept the `theme_aac_v1` method on `/remux/{session_id}` and publish
`theme_audio_execution_v1`. Route selection reads those markers from each
node's stored capability report, so an older worker is excluded from theme
shapes the same way it is excluded from video shapes it cannot serve.

**Authorized media origins.** A client that also sends
`authorized_media_origins_v1` promises something further: it will fetch media
from absolute URLs the plan returns on origins the server designates, attaching
the same `Authorization` header it sends the API. For such an attempt a plan may
return a proxy origin instead of a relative path:

- direct and progressive remux: `{proxy}/stream/v3/{session_id}` (again with an
  ordinary `seek` parameter when non-zero);
- remux/transcode HLS: `{proxy}/stream/v3/{session_id}/master.m3u8`, whose
  segment URIs stay relative and therefore resolve inside the same family.

Those URLs still carry no credential of any kind — no `st`, no token path
segment, no query parameter. The proxy is told what to serve out of band, and
has the API authenticate the caller: the API validates the same access token
against the same live login session it checks for itself, so revoking a
session stops proxy playback as it stops API playback. A proxy may reuse an
allowed answer for up to two seconds, and learns of revocations about once a
second, so there the stop can lag by that much
([proxy nodes](proxy-nodes.md#grant-authorization)). A server with no proxy
pool, or one that cannot record the handoff, simply keeps the attempt on the API
origin — the URLs above are an addition a plan may make, never one a client may
assume. The escalation described just above therefore applies only when no proxy
origin is available to serve the remux.

Only the primary audio/video transport moves. Start, replan, route events,
progress and every other control-plane call stay on the API origin, and the
attempt's plan remains the sole authority for which URL to fetch. Subtitle
artifacts and font bundles are authenticated auxiliary resources: their
inventory URLs remain API-relative even when node routing assigns the primary
file, manifest, and segments to a proxy origin. Jellyfin-compatible subtitle
`DeliveryUrl` values follow the same API-origin rule.

The client must attach its current `Authorization: Bearer ...` header to the
manifest/file request and every derived request, including HLS segments,
subtitle artifacts and font bundles. `stream.headers` deliberately does not
echo the bearer token: plans are persisted for idempotent replay, while the
client already owns the current access credential. `header_refresh: none`
means the relative media URL itself is stable; normal API-token refresh remains
out of band, after which a client can retry or reload that URL with the new
header.

The signed playback token is what carries a reconstruction recipe across an
API restart, so an attempt without one keeps its recipe server-side instead.
When a transport served from the API origin commits, the server records its
recipe in Redis. A media or sidecar request that finds no in-memory session is
rebuilt from that record, but only for an authenticated caller who owns the
attempt (account and selected profile), and only while the durable attempt
still names the recorded plan and has neither expired nor been stopped. The
rebuilt session keeps requiring the client's own credential on every request.
Without Redis, or once the record has lapsed with the 24 h token lifetime, a
missing in-memory session returns the normal expired/missing response and the
client starts a fresh attempt. Once selected, this mode is sticky for the
lifetime of the attempt; a client that can no longer honor it must stop and
start a new attempt rather than downgrade a replan to a credential-bearing URL.

**Replica affinity.** The recorded recipe lets a restarted API process rebuild a
header-authenticated session, and another replica can rebuild it the same way.
A deployment with several API replicas should still keep session affinity on
the media routes for these attempts: a replica that holds an idle copy of the
session ends its transcode when that copy expires, and nothing in a tokenless
request can start it again on the node. Without Redis the session exists only in
the memory of the API process that started it, so it needs a single API replica
or session affinity. A transcode the API executes itself (no transcode node) is
only safe with one API replica or session affinity in any case: each replica
that rebuilds it starts its own FFmpeg. A replica whose copy of the session
predates a replan onto a transcode node made on another replica never starts
FFmpeg for it: it relays the media request to the node the shared node recipe
store names for the request's transport, or else the node the request's recipe
card names, and answers 404 when that node can't be reached. Proxy-origin URLs
(`authorized_media_origins_v1`) are unaffected: the proxy serves from the shared
grant store rather than from an API process's memory.

### 4.2 Media and subtitle URL query parameters

Every URL a plan publishes belongs to one of the route families below, and the
query parameters each family accepts are part of the contract. A client replays the
URL it was handed byte-for-byte; it never composes one, never drops a
parameter, and never carries a parameter across families.

| Route family | Routes | Query parameters |
| --- | --- | --- |
| Media | `/stream/{session_id}`, `/playback/transcode/{session_id}/master.m3u8` and its segments, and the same HLS routes under `/playback/transcode/{session_id}/st/{st}/` | `seek` — the progressive-remux start offset in seconds, present only when it is non-zero — `origin` — the plan's `stream_origin_seconds`, alongside `seek` when the plan asked for the resume leading-picture drop (§ resume leading-picture drop) — and `remux_range=refuse` on a progressive remux whose start or replan request listed `progressive_range_refusal_v1` (`seek_reanchor` and `seek_failure_recovery` keep the opt-in of the attempt's stored request; a client that drops the feature on any other replan gets an unmarked URL), plus `silo_rendition=video` or `silo_rendition=subtitles` on the `master.m3u8` URIs that a subtitle rendition's multivariant playlist emits (§8), and `silo_transport` on the HLS URLs (§6, superseded transports) |
| Media on a designated origin | `{proxy}/stream/v3/{session_id}`, `{proxy}/stream/v3/{session_id}/master.m3u8` and its `segment/{name}` children (§4.1) | `seek` and `remux_range`, with the same meaning, plus `silo_rendition` on the multivariant playlist's own `master.m3u8` URIs and `silo_transport` on the HLS URLs as above; these routes never accept a credential parameter of any kind |
| Subtitle artifact | `/stream/{session_id}/subtitles/{combined_index}{.ext}`, `/stream/{session_id}/subtitles/{combined_index}/fonts` | `file_id`, always; one identity pin: `embedded_stream_index`, `external_subtitle_key`, or `downloaded_subtitle_id` (§8); `original=1` on an original-SRT `.srt` URL (§8). VTT receivers may explicitly request `timestamp_offset` in seconds |

A plan may also carry `stream.parallel_range_url` beside `stream.url`: a URL
reference the client may read the file's byte ranges from over several
connections. The server sets it only on an `original_http` plan, when the start
or replan request's `client_features` listed `parallel_range_origin_v1`, and
names one of three:

| The file is served by | `parallel_range_url` |
|---|---|
| The API, no media origin | The plan's own stream, relative to the API root: the value of `stream.url` |
| The API, with a media origin (`server.web_media_url`) | `{web_media_url}/api/v2/stream/{session_id}` plus the same query as `stream.url` (`seek`, `st`) |
| A proxy node | The node's own direct-play URL: the value of `stream.url` |

The two API forms carry `st`, which authorizes each range of an attempt a login
session started and no other, so the server sets them only for such an attempt.
The media origin is named only for a client that arrived by the default access
path; one that came through a network access provider gets the plan's own stream.
A node's URL carries its token in the path, signed for that node, on the address
chosen for the client's access path. A node's header-authorized route
(`/stream/v3/...`) is never named.

The URL authorizes itself. A client uses it exactly as given and adds no account
token, header or cookie to it; a client sends its account token to no absolute
URL. The field is absent when the attempt negotiated
`header_authenticated_media_v1`, whose URLs carry no credential. The attempt
keeps `header_authenticated_media_v1` as the start negotiated it, so a replan
request's own list cannot add or drop it, while `parallel_range_origin_v1`
follows each start or replan request.

Parallel ranges help only over separate connections, which a browser opens to an
HTTP/1.1 origin and not to an HTTP/2 or HTTP/3 one. The web player stripes on
the page's own origin only when the page loaded over HTTP/1.1; it stripes on a
node's URL and on a media origin as named. The stream answers of the API and of
a node carry `Timing-Allow-Origin: *`, so the player can read which protocol a
response came over. When `parallel_range_url` is another URL than `stream.url`,
it asks `parallel_range_url` for byte 1, the file's second byte, while it reads
the first bytes of `stream.url`, because a range from byte 0 starts a play in
the activity log. It starts striping on
`parallel_range_url` only once that answer is a `206` for byte 1 with a body of
exactly that byte and did not come over HTTP/2 or HTTP/3; until then, and when the answer is anything else or never
comes, it reads every range from `stream.url` and starts playback without
waiting for the answer. It holds back speculative read-ahead until that answer
settles (it comes, fails or times out) or the first bytes of `stream.url` end,
whichever is first, then reads ahead, striping when the answer qualifies. Reads
playback is already waiting for may use `stream.url` meanwhile. Later responses
are not checked, and a browser that
does not say leaves it striping. When both fields name the same URL there is
nothing to stripe on, so it sends no such request and reads every range from
that URL. A plan without
`parallel_range_url` is read from `stream.url`. `stream.url` stays valid; a
client may also read the warm head, overflow ranges, or a natively played file
from it.

A media route never carries `file_id` or `downloaded_subtitle_id` — the session
already names the file it plays, and the media timeline is anchored by `seek`
plus the fields in §5. A subtitle route never carries `seek`: a sidecar is
fetched whole with absolute source timestamps and `subtitle.artifact.timing_origin_seconds: 0`. The server answers an embedded track's sidecar from its subtitle cache, a kept copy of the track, or the container's index before it demuxes the source, with the same bytes either way ([embedded-subtitle-index.md](embedded-subtitle-index.md#serving)). A receiver that cannot map its video clock may request a VTT-only `timestamp_offset` equal to the negative video timeline offset. The server shifts cues after reading the canonical artifact; this does not alter the extraction cache or the ordinary artifact contract. Shifted responses stream complete cues, omit cues that ended before time zero, clip overlapping cues at zero, and do not support byte ranges or conditional caching.

`file_id` is required on a subtitle route because a plan can fall back to an
alternate edition, so the session id alone does not fix which file's ordinal
space `{combined_index}` addresses. `embedded_stream_index` pins the probed FFmpeg stream index; `external_subtitle_key` pins an opaque SHA-256 hash of the sidecar path; `downloaded_subtitle_id` pins the downloaded row. These identities keep already-issued subtitle and font URLs attached to the same track when inventory order changes. Missing or ambiguous pinned tracks return an error rather than falling back to the path ordinal. Legacy unpinned URLs retain ordinal lookup.

An attempt that did not opt into `header_authenticated_media_v1` additionally
carries the signed stream token `st` on its media URLs — never on subtitle or
font-bundle routes. It is an opaque transport credential rather than a playback
parameter, and it is outside the table above. A progressive URL carries it as
the `st` query parameter. An API-local HLS URL carries it as a path segment,
`/playback/transcode/{session_id}/st/{st}/master.m3u8`, because a playlist's
relative URIs inherit the playlist URL's path but not its query: the segment,
init and rendition URIs then resolve under the token path, so every request
they make carries the token while no playlist line repeats it. A ~1 KB token on
every line of a two-hour title's playlist came to several MB, past the 4 MiB a
Roku accepts, and clients re-fetch a growing playlist about once a second. The
path segment has the meaning and authority of the query parameter
(reconstruction, authorizing a receiver that sends no credential, the same
24-hour expiry), and the API relaying a transcode node's playlist forwards it to the
node the same way. An attempt that lists `hls_variable_substitution_v1` keeps
`?st=` on its HLS URL: its playlist names the token once (below), and a client
may compare two plans of one stream by URL with only that query removed. So
does an attempt whose `client_playback_context.output.sink_type` is `cast`: a
Cast sender signs the receiver's sidecar subtitle URLs with the token it reads
from the plan URL's query; its playlists keep the query form described below. An HLS
URL that carries `?st=`, issued before the path form, is still served and its
playlist still repeats the query on every URI, as below. These exceptions apply
to URLs served through the API. A proxy serving a signed HLS URL uses
`/stream/transcode/{token}/master.m3u8` even for Cast.

A media playlist whose segment URIs would repeat a credential-sized query (a
`?st=` token, or a media-element account token) can carry that value once through
HLS variable substitution: an `EXT-X-DEFINE` at `EXT-X-VERSION:8`, referenced
as `{$name}` in each URI. The resolved URIs are byte-identical to the literal
form. Without it a long title's playlist exceeds 4 MiB, which some players
(Roku) refuse. Every playlist uses it only when the start listed
`hls_variable_substitution_v1` in
`client_playback_context.deliveries.hls.features`. Without the feature every
playlist stays literal, for players without `EXT-X-DEFINE` support: clients
that parse playlists themselves, and native TV players such as webOS's and
Tizen AVPlay. A transcode node older than its API server can still substitute
without the feature (see [playlist variable
substitution](../transcode-node-api.md#playlist-variable-substitution)).

- The playlists the server builds itself (the synthetic VOD playlist of an
  encoded transcode and the complete keyframe playlist of a copy remux) use
  `silo_query` only when the saving is at least 64 bytes per URI and the
  per-URI saving multiplied by the segment count is at least 64 KiB.
- The playlists it rewrites, FFmpeg's real copy or sliding playlist
  (`silo_query`) and a transcode node's playlist relayed by the API
  (`silo_st`, the token the API adds), decide by the value alone (each URI
  must save at least 64 bytes), never by how many segments the playlist lists
  yet, so a still-growing EVENT playlist keeps one form from its first fetch
  even when its final length is unknown.
- A subtitle-rendition media playlist takes the form of the video playlist it
  follows.

The capabilities `features` list `hls_variable_substitution_v1`. Like the
attempt-sticky client features, it is fixed at start: a replan's hls delivery
features can neither add nor drop it, because a reused HLS transport keeps
serving the form it was built with. It changes playlist text only, so it is
not part of plan identity. It rides the stream token and recipe card (the
`hvs` claim), so the relay and a restarted server keep the negotiated form. A
start on a transcode node carries it as `hls_variable_substitution`, since the
node builds its playlists before it reads a recipe.

A playlist served larger than 3.5 MiB is logged with its session id.

Silo refuses a playlist request instead of building a playlist larger than
128 MiB, and refuses a query longer than 16 KiB whatever the title's length.
Only the literal form can reach the size limit, since a playlist without a
query stays under 10 MB. The limit leaves room for a 2.6 KB query on every URI
of the longest complete playlist, 50,000 segments or about 27.8 hours. A stream
token with every claim set and a 400-byte media path is 2.5 KB. The API server
and a transcode node work the size out before they build the playlist. An API
server or media proxy that rewrites or re-encodes a node's playlist stops
reading at the same limit, which covers a node from before it. The answer is
`400`: a client should not retry it, and it neither restarts the transcode nor
moves it to another node. FFmpeg's own playlist grows while it is produced, so
an oversized query can succeed at first and be refused later in the title.

The synthetic VOD playlist of an encoded transcode lists two-second segments
up to the file's stored duration, which the scanner takes from the video and
audio tracks when a subtitle track alone stretches the container. A container
can still outlast its streams in ways the scanner cannot see, such as a bad
duration tag, so the playlist can list segments FFmpeg never writes.

The other way round, audio that ends before the video would leave the last
segments without sound. hls.js loads segments up to where both audio and video
are buffered, so it stops there and the stream never ends. An encoded transcode
therefore looks for short audio when it starts and, when the selected audio track
ends a second or more before the video, follows it with silence. The silence stops
where the video does, so the learned end below does not move, and a track as long
as the video, or longer, is encoded as before.

The packets in the last five seconds of the file settle it: a track with none in
the video's last second is short. The lengths that a container states are not
used. They can be stale, and equal lengths can start at different times. The read
gets two seconds. When it fails, or the video does not reach the stored duration,
the audio ends where it ends. A remux that copies the video is not filled either.

The silence starts where FFmpeg runs out of sound, not at a probed time. FFmpeg
notices that a track is over only at the end of its input, and its muxer waits for
missing sound no longer than ten seconds, so the encode of a short track opens the
file a second time for that track alone. That input runs out right after the last
sound, FFmpeg holds the video back until it has, and a silent input takes over.
The price is that the file is read twice, and that the part after the last sound
is read through before the encode goes on.

A failed read looks like the end of the sound to FFmpeg, which goes on with
silence in its place and, when the file is cut off there, need not log anything. So
the run also lists on stdout, as `framecrc` lines, the packets of the track that
it reads from the second input. The server hands out a segment only when the sound
up to the segment's end has been read, or when the read got to the end of the
track. Until then the segment counts as not yet written.

The end of the track is the last packet that the look at the end of the file
found. If it found none, the server looks once more when the run writes silence or
ends: `ffprobe` reads the packets from the last sound that the run got, and the
track is over when none of it follows up to the end of the video. The session
keeps that end for later runs. The run can't list the video of its second input
instead: FFmpeg 8.1 can lock up when it copies a second stream of that input, and
did so in about one of five runs at a low frame rate.

A run that ends without getting there, writes a segment of silence before the
track is over, or logs `Error during demuxing` is stopped, and its segments that
could not be handed out are deleted. Those that could stay, and so do those of
earlier runs. The segment requests that wait for it restart FFmpeg, and the
session plays on without the silent input. That includes a request that restarted
FFmpeg itself, for a seek, and got such a run: it restarts FFmpeg once more. Such
a request replaces only the run that failed, and only if that run was about to
write its segment. A request from before a seek therefore can't take the place of
the seek's run. The new run starts at the lowest segment that a request still
waits for from the failed one. If another run has taken its place already, the
request waits for that run when it will write the segment, and is answered with
`404` otherwise. A seek that stops the run first deletes the segments that were
not handed out.

For a padded encode, FFmpeg writes numbered fragments in a private directory
for that run. The monitor moves each completed fragment to its public name
once the audio check covers it. If the server crashes, a previous version
that knows nothing about audio checkpoints cannot open a withheld fragment
by its usual name.

Once a tracked run stops, the server records the input revision seen at
launch, the audio selection and the file revisions of the segments it
could serve. A local burn-in records the subtitle track as well, even
when no silence was added. A rebuilt session reuses earlier segments
only if those values match. Without a checkpoint or a matching WebVTT
span, a local encode with a known revision regenerates inherited video
on demand. The earlier files stay on disk until replacement. Before
a restart stops the current encoder, the server checks that the input still
matches the recorded revision. This also applies to retries without padding.
The unpadded startup retry creates its own checkpoint marker before launching
FFmpeg, since it starts in an empty directory.

On Linux with procfs the server checks the opened movie against that revision
at launch. FFmpeg reopens its inherited descriptor through `/proc/self/fd`
for each input, so each reader has its own position. The server keeps the same
file open for any follow-up audio probe until the run settles. Replacing a
parent directory cannot redirect those reads. A track switch opens the
verified input before stopping the previous encoder or removing its
playlist and segments. If the open fails, the old run remains in place.
The replacement uses that same open file even if the pool fills up before
launch.

For text burn-in, the server opens the verified movie before staging.
The subtitle index and cue reader use that file directly. The font probe
and extractor inherit it. Shared reads include the revision in their keys.
Each shared read holds a reference to the staging file before it starts.
Canceling a start releases its own reference immediately. The file stays
open across retries for a busy packet window and until the last active
reader finishes, even if a caller's deadline has passed. Linux random-read
advice applies to this staging file. The encoder opens the movie separately
and verifies the same revision again. Replacing the directory only during
staging cannot change the track or fonts retained for a seek. When libass
needs the whole movie, the format probe checks the verified file and the
filter uses the same inherited descriptor as the video input.

When staging by path with a known revision, the server includes that
revision in both the subtitle index and the shared packet read keys. It
checks each file it opens for those reads before using any data. A
replacement with the same size and modification time can have different
subtitle styles or cues. Without procfs, the server still rechecks the
path at launch, before serving segments and before recording the result.
A swap restored between checks can escape detection when FFmpeg opens
the path itself.

The audio probe and the optional Linux descriptor opens share two seconds.
Reading a text track and its fonts uses a separate deadline.
On a fresh unpadded start, a stalled open or a full pool of opens
can exhaust the audio budget. If the directory is empty or contains only
this launch's subtitle input, the server then rechecks the path revision
and lets FFmpeg open the path itself. If staging used the path, this run
remains unverified even when an open slot becomes available before launch.
If the first revision lookup times out, a fresh encode can still play the
file without padding.

Inherited media requires a verified descriptor even without a checkpoint.
If the first lookup failed, the server checks the local movie's revision
again before staging any subtitles or reading a checkpoint. The required
open checks the same revision at launch. The lookup and open share up to
two seconds within the caller's deadline, excluding subtitle staging.
The server refuses
the launch if the revision remains unknown, the file changes before the
open or the open pool is full. Padding, reconstruction,
source-bound retries and in-place restarts still require the usual checks.

Before a fresh Linux encode opens the path itself, the server leaves an
empty checkpoint marker. It keeps that marker even after a clean exit.
The path can change between a successful revision check and FFmpeg's open.
The current run can play, but a rebuilt session must regenerate its files,
even if the session was lost before its first seek. Only the current run
uses the measured end to answer requests beyond its last segment. Neither
the server nor a node reports that measurement to shorten the stored duration.

An in-place seek checks the movie before stopping the old encoder and
verifies the descriptor at launch. If the previous encoder opened the path
itself, the new run excludes its segments from playback and the checkpoint
until they are regenerated. It also forgets the previous run's end. A
failed launch leaves the earlier run's source state intact. Later seeks
check the revision the new encoder used.

If the initial revision lookup fails for a local text burn-in, the server
can play the fresh encode but cannot reuse the subtitle input on an in-place
restart. This holds even without procfs. A later lookup cannot identify
the movie used for the staged track, fonts or libass alias. The server
leaves the current run intact and prepares the input again on reconstruction.
On hosts without procfs, a successful initial lookup still permits a
restart when the path checks match. On Linux with procfs the same refusal
applies if the descriptor open failed after a successful lookup.

If the source has no stable local revision, as on a relay, a rebuilt session
regenerates the segments on demand. A file without a matching record, including
one written just before a crash, has to be encoded again. These checks also
apply if the new probe cannot tell whether the track needs silence.

The playlist and segments stay in place if the new encoder fails to launch.
If a rebuild refuses an audio retry because the source changed or became
unavailable, it stops the process and retains earlier verified segments
and their checkpoint, even on the last automatic attempt.
When a rebuilt encode needs FFmpeg's playlist, it waits for the new process
to write one. The old playlist can start at another seek position and already
have an end tag. It cannot establish the new run's progress or timeline.

A second input that cannot be opened ends the run the same way, and so does one
that stops delivering, at its start or anywhere in the file. FFmpeg does not go on
without that input and reports no error. The run therefore also writes how many
pictures it has encoded to stdout, and is stopped after ten seconds without a
packet or a picture, or twenty before the first picture. Time that the throttler
holds FFmpeg does not count. While FFmpeg leaves the input alone because the video
is behind, pictures still come out. FFmpeg can also be reading the long rest of a
file after the last sound, or a long pause. After five seconds the server
therefore looks itself, as above, and the time that takes does not count either.
If `ffprobe` gets nothing out of the file for ten seconds, it is given up and the
run is stopped. Once a segment of silence is written and the track is over,
the monitor only needs to publish the remaining fragments.

With a slow encode, pictures come out for a while after the input stopped, so all
this can take longer than a segment request waits for a run (12 seconds). If the
run has read none of the track for five seconds by then, the request waits up to
20 seconds more for the segment, or for the run to be stopped.

When this happens before the first playlist, the start runs once more without the
silent input, within the same startup wait, before it reports a failure. A restart
that was already under way when the run it replaces ended this way starts without
the silent input too.

A probe that keeps reading can outlast a fresh start. If the playlist and
media are ready but audio verification is still pending after two thirds of
the startup wait, the server closes that attempt and uses the remaining time
to start without silence. High 10 stays on CPU decode because this retry
does not check NVDEC rotation. A canceled segment request can leave the
wait for the session lock even if the encoder fails while the request is
queued. The session still owns any restart already under way.

The session learns the media's last segment from FFmpeg runs that read their
input to the end: a run that exits 0, was not stopped or replaced, and did not
log `Error during demuxing` (FFmpeg exits 0 after a read fails mid-file, such
as a relayed source that closes early, but logs that error first). A run whose
own playlist lists a segment with media sets the end to the last such segment;
the media then ends at the run's seek position plus the length of the segments it
wrote, since a seek need not fall on a segment boundary.
A run that wrote no media started past the end: FFmpeg then writes no playlist,
or one listing a single empty segment (`EXTINF:0`, no bytes). The end lies
before that run's first segment; such a run only ever lowers a known end, and
one that started at segment 0 shows nothing. Only an encoded transcode with a synthetic playlist learns the end:
copy-video serves FFmpeg's own playlist, which a seek re-cuts at other
keyframes. The end holds for the audio track of the run that learned it, since another
track can run longer.

A video segment request past the learned end answers `200` with a segment that
holds no media: the PAT and PMT of one of the session's MPEG-TS segments (a
generic H.264 PAT and PMT when none can be read), or an fMP4 `moof` and empty
`mdat` that gives each track of the init segment an empty run from the
segment's start. It never waits and never restarts FFmpeg, because a restart
past the end writes nothing and the player would request the segment again. A
request that waited on the restart lock checks the end again first. A seek into
the tail before any run has reached the end restarts FFmpeg there once; it
writes nothing, and the request answers the same segment.

A native encoded transcode that starts or reanchors in the tail would give the
player only such segments, and a player whose first segment holds no media
cannot prepare. So before the plan is returned, a start within 60 s of the
stored duration's end probes the file's last video keyframe
(`playback.ResolveTranscodeStart`); every earlier start reads nothing, since
the stored metadata keeps no per-stream video length and media often lives on
network storage. ffprobe lists the video packets from a seek to the later of
the stored duration and the requested start, and when those hold no keyframe,
from 10, 30 and then 120 s before that point, since MPEG-TS seeks forward. When the start's segment
begins after that keyframe, the plan starts at the segment that holds it (an
MPEG-TS transcode started after the last keyframe writes no video), and
playback ends at the end of the video as above. A probe that fails, finds no
video, or has no stored duration keeps the requested start, and so does a
start more than 60 s before the stored end of a file whose tail is longer. The
Jellyfin-compatible start path does not probe. A crash, a kill, a
non-zero exit, or an exit after a demux error has not reached the end, so a
request past its output restarts it as before. A keyframe-planned copy remux
lists only the source's own segments and keeps its own rules. The integrated
server, transcode nodes, and the Jellyfin-compatible transcode serve this the
same way.

Players differ in how many such segments they step over. hls.js 1.6.15 treats
a segment with no media as a gap for two segments in a row and for the
playlist's last; past that it raises a parsing error. A zero-byte body is worse
there: it fails hls.js's format probe and is requested again without end, which
is why the answer is a valid segment. To keep later plays off this path, the
server that answers past the end also lowers the file's stored
`media_files.duration` to where the run found the media ends, rounded up to a
whole second (`playback.StreamEndRecorder`). It never lengthens a
duration, applies only while the stored duration is still the one the transcode
was planned with (so an end measured on a file since replaced or probed again
changes nothing), leaves a file with more than one audio track alone (another
track can run longer than the one the transcode read), and leaves
`probe_updated_at` alone. Each API process writes a given end once per ten
minutes; an end that rounds up to the stored duration writes nothing. A
transcode node carries each transcode's learned end and planned duration in its
session report from the moment it learns them (`stream_end_seconds`,
`stream_planned_seconds`), whether or not a player has asked past the end yet,
and the core stores it the same way, whichever server or proxy relayed the
segments. Only the API server that holds the playback session
stores it: with several API servers, a report another one receives changes
nothing, and the duration stays until a report reaches the holder, a later
transcode measures it again, or the file is probed again.

---

## 5. The timeline model

The single most common client bug in v2 was assuming the player's zero and the
source's zero are the same instant. In v3 they usually are not, and the plan says
so explicitly.

`timeline` carries four numbers that a client must keep distinct:

- `source_start_seconds` — where in the *media* this plan begins.
- `stream_origin_seconds` — the source position that the *transport's* byte-zero
  corresponds to.
- `player_start_seconds` — where the client should seek the player after load.
- `timeline_offset_seconds` — what to add to a player position to get a source
  position.

Three shapes exist:

**Direct and transcoded routes** hand the player a complete timeline.
`stream_origin` and `timeline_offset` are `0`, `player_start` is the requested
position, `can_seek_anywhere` is true when the runtime is known, and
`seek_restoration` is `player_position` — the client seeks locally.

Source positions count from the start of the file: the container's first
timestamp is position 0. Most files start at timestamp zero, but MPEG-TS
recordings and files remuxed from them can start seconds (or more) in. Plan positions, playlist time,
subtitle tracks, and subtitle windows (`?position=&duration=`) are all on this
container-relative timeline. Encoded HLS segments can still carry the source's
own timestamps, so place them by playlist time, not by their PTS.
A direct-play engine may keep the container's own timestamps instead:
Chrome does for Matroska, reporting `currentTime` equal to the container start
time at its first frame. Such a client must subtract that origin as part of its
timeline offset, or subtitles, seeks, and reported positions drift by it. The
web player reads the origin from `currentTime` at `loadedmetadata`, before it
seeks to `player_start`.

**Copy remux over HLS** is served from FFmpeg's live, still-growing playlist,
which starts at the preceding keyframe selected by FFmpeg's input seek.
For HEVC HDR copy packaging, the frozen plan also controls the sample entry: a
preserved Dolby Vision Profile 5 or 8 plan emits `dvh1` with FFmpeg's unofficial
strictness relaxation so the DOVI configuration record is retained, while a
validated Dolby Vision-to-HDR10 plan emits `hvc1`.
A client whose `hls` delivery lists `hls_copy_mpegts_v1` gets the same copy of
H.264 or HEVC video packaged as MPEG-TS segments (`.ts`, `video/mp2t`, no `#EXT-X-MAP`), for
players that play a muxed fMP4 copy's audio silently. The plan then carries
`effective_recipe.segment_container: "mpegts"` and no `video_sample_entry`, the
container is part of the plan id and attempt key, and the frozen executable
recipe records it at version 5, so a TS plan never reuses or reopens an fMP4
transport and a binary that predates it refuses the recipe. A preserved Dolby
Vision copy keeps FFmpeg's unofficial strictness, under which its MPEG-TS
muxer writes the DOVI video stream descriptor. A transcode node attests the
packaging in its start response (`copy_video_mpegts`) and is refused without
it. Other copied codecs and encoded video keep their packaging.
`stream_origin` and `timeline_offset` both equal that resolved source position,
while `player_start` is the requested position minus the resolved origin so the
client advances past copied pre-roll. `seek_window_start_seconds` is the resolved
origin, and **`seek_window_end_seconds` is deliberately absent**. An open end
marks the window as incomplete; combined with `can_seek_anywhere: false` it
routes every seek back through the server as a reanchor (§6), which is correct
because the playlist has no bytes for positions FFmpeg has not reached yet.
`seek_restoration` is `source_position`.

A copy remux the server plans from the source's keyframe index serves one
complete VOD playlist instead (`#EXT-X-PLAYLIST-TYPE:VOD`, every segment and
`#EXT-X-ENDLIST` from the first fetch). Every MPEG-TS copy of H.264 or HEVC
asks for a plan; an fMP4 copy asks when `playback.copy_keyframe_playlist`, off
by default, is on ([transcode node API](../transcode-node-api.md)) or the
client's hls delivery lists `hls_client_cache_v1`. Its segments are
cut at fixed keyframes, so FFmpeg can restart anywhere and still write the
listed bytes. Once the executor reports that it serves the plan, the timeline
says so:

| Planned copy | Timeline |
| --- | --- |
| From the source's start | `stream_origin`, `timeline_offset` 0, `player_start` the requested position, `can_seek_anywhere: true`, both `seek_window_*` absent, `seek_restoration: player_position`: the encoded VOD shape |
| Resume (origin > 0) | `seek_window_start_seconds` the origin and `seek_window_end_seconds` the origin plus the playlist's length, `can_seek_anywhere: false`, `seek_restoration: source_position`: a seek inside the window is local, one before the origin reanchors |
| From the start, but the playlist is more than one segment shorter than the source (audio starts early or ends late) | The resume shape, with the window from 0 to the playlist's length |
| Not planned | The open window above |

With `hls_client_cache_v1`, a resume is planned from the source's start and takes
the first or third row: the session begins at
the source's start and the player seeks to `player_start`, where the executor
restarts FFmpeg. If the executor reports no plan, the server stops that
transport and starts an ordinary resume at the requested position.

Both shapes need the playlist's length, which a transcode node reports as
`keyframe_plan_seconds`; a copy on a node that predates the field keeps the
open window. The subtitle rendition's `X-TIMESTAMP-MAP` follows the planned
segments' timeline, including the B-frame delay a run from the source's start
carries, since its origin is read from a served segment.

**Progressive remux** is a freshly generated chunked response with no byte-range
support, so it uses the same resolved keyframe origin and player pre-roll offset;
the window is open-ended and seeks go through the server. The response ends
cleanly only when FFmpeg read the source to its end. If reading the source fails
partway, or FFmpeg fails, the server aborts the response instead (no final chunk
on HTTP/1.1, a stream reset on HTTP/2). A client must treat an incomplete
response as a transport failure, never as the end of the title.

### `source.duration_seconds`

The media's full runtime, and nothing else. Specifically:

- It is **not** `total − source_start`. It does not shrink because the plan
  starts mid-file.
- It is **not** adjusted by `timeline_offset_seconds`.
- It is **omitted** rather than sent as `null` when the server does not know it,
  because a client coercing `null` to a numeric default would read it as zero.
- A client **must not** substitute the playback engine's reported duration for
  it. On an HLS copy remux the engine reports the length produced so far, not the
  runtime — using it makes the scrubber grow while the user watches.

---

## 6. Replan

Replan is the only way a plan changes. It covers both "that didn't work" and
"the user asked for something else," and the distinction matters to the server.

`operation` is one of six:

| Operation | Meaning | Requires |
| --- | --- | --- |
| `failure_recovery` | The plan failed on the device | `failure.classification` |
| `seek_failure_recovery` | A seek failed | `failure.classification` |
| `seek_reanchor` | Move a server-anchored timeline to a new position | — |
| `track_change` | The user picked a different audio or subtitle track | — |
| `quality_change` | The user picked a rung from `available_qualities` | non-empty `quality_preference` |
| `output_change` | The active display/output capabilities changed | — |

The asymmetry is intentional. A seek reanchor is a timeline operation, not a
failed recipe — a classification is still accepted from older callers but never
selects seek semantics. A track or quality change is not a failure at all, so
demanding a classification would force clients to invent one. But
`quality_change` *must* name the rung it wants: an empty `quality_preference`
normalizes to `auto`, which is a different user intent than the menu selection
the operation models, so the server rejects it rather than silently doing
something else.

**Intent operations behave differently from failure recovery.**
`track_change`, `quality_change`, and `output_change` keep the previous route
eligible because nothing established that its recipe failed: neither attempted-
key history nor the failed-plan exclusion applies. The first two replace what
were separate v2 endpoints (an audio PATCH and a client-posted transcode start).
A client may therefore be handed back a plan it has already tried — that is
correct here, and a client must not treat a repeated `plan_attempt_key` as a
loop.

When such an operation actually changes something — the request's tracks,
quality, or output capabilities differ from what the session currently has —
the server also tries to return to the *requested* edition rather than staying
on whatever alternate version a previous fallback landed on, since the newly
requested intent may fit the original file again. That is a preference, not a
guarantee: if the requested edition no longer resolves or fails its preflight,
the healthy active alternate is kept. Track identities are remapped only when
the edition really changes, because remapping within one file would degrade an
exact selection to a best-match lookup and could silently move a listener off a
commentary track.

Omitting `quality_preference` on any replan preserves the session's current
preference; sending it replaces that preference. A track change therefore does
not silently reset a pinned rung, and failure recovery does not
discard the viewer's requested quality unless the client explicitly asks it to.
Clients should still send the current preference when they know it, so their
intent remains explicit in diagnostics.

For failure recovery, `attempted_plan_keys` is the loop guard. The client sends
back every `plan_attempt_key` it has already tried for this attempt (up to 16);
the server will not hand back a plan whose key is in that list. `attempt_count`
(1–8) bounds the whole recovery chain. Together they mean a device that fails
every route reaches a terminal instead of cycling forever.

Failure, seek, and quality replans may omit unchanged track identities. The
server overlays only identities present in those requests and preserves the
durable selected subtitle otherwise. Only `operation: "track_change"` gives an
omitted `selected_tracks.subtitle` the explicit meaning "subtitles off".

The attempt also keeps the audio and subtitle the viewer asked for, apart from
what the current plan could deliver (`desired_tracks` on the attempt row). A
start records the audio resolved on the requested file. If the server
refines an automatic choice on a different version to avoid a forbidden
conversion, it also records the playable track for that version. Returning
to the requested file restores its original choice. A new audio selection
replaces both choices. The start also records the subtitle the client named on the
requested file or, when it named none, the one the plan selected. A
`track_change`, `quality_change` or `output_change` (or a failure replan
classified `audio_track_changed` or `subtitle_track_changed`) changes that
intent, and only where its `selected_tracks` name a track other than the
current plan's: a quality change can carry a track the client switched to
locally, while the tracks clients echo with every replan never overwrite it.
Other failure recoveries never change it, since they may name a track the
client fell back to; a `track_change` that omits
the subtitle turns subtitles off only when the current plan was showing one. Whenever a replan
moves playback to another file, the server resolves that intent on the new
file instead of remapping the current plan's selection: on the file a track
was chosen on it is found by its source identity (sidecar path, embedded
stream index, or downloaded subtitle id), and elsewhere audio matches by
signature, then language and variant (exact regional tag, main or commentary,
title, channels, codec), never by position alone. So a 2160p to 1080p move
keeps Japanese audio even when the codec, channel count, or track order
differs, and returning to the 2160p version restores a subtitle the 1080p
version lacked. An attempt whose intent was left behind by a replan that did
not maintain it (an older server during a rolling deploy) falls back to the
current plan's selection. None of this writes the viewer's saved audio or
subtitle preference: starts and replans never save one, and
clients save a pick with `PUT /api/v2/audio-prefs/{series_id}` and
`PUT /api/v2/subtitle-prefs/{series_id}` (`DELETE` returns the series to Auto).

A fallback to another media version must remap the selected subtitle. It
prefers a version with an equivalent track; when none has one, playback
continues with subtitles off and the plan carries `subtitle_track_unavailable`
rather than ending in a terminal. A selection the effective file cannot honor
on a direct start degrades the same way. When the file being planned was
refused with `subtitle_conversion_unsupported` and the only other versions that
play drop the subtitle, the server plays that file with subtitles off instead
of moving to one of them, provided that plan can run; when no other version
plays, the terminal stands. A replan that would have to drop the
subtitle to return to the requested version stays on the version already
playing; the requested version remains a fallback without the subtitle, ahead of any other version
without it, if no version that keeps it can play. Malformed
selections (a track identity that does not parse or names another file, or a
negative index) are still rejected.

`local_mutations` (up to 8 entries, 64 chars each) reports client-side
adjustments — a transport reopen, a PCM decode fallback — that change the
effective route without changing the plan. They feed the attempt key, so a plan
retried after a local mutation is a *different* attempt and is not blocked by the
loop guard.

A seek-scoped recovery refuses to accept new capability or device evidence: a
seek is not an authority boundary for replacing the client's declared abilities
mid-session.

**Attempt-sticky features.** `client_features` is otherwise refreshed by any
replan that sends it, but the entries below are fixed by the start negotiation
and a replan can neither add nor drop them:

| Feature | Why it is fixed |
| --- | --- |
| `header_authenticated_media_v1` | It selects the media security contract. A signed URL from an earlier plan stays usable until its recipe expires, so a mid-attempt switch would leave two contracts alive for one session (§4.1) |
| `authorized_media_origins_v1` | It selects which origins may serve the attempt's media. A plan that already handed out a proxy origin outlives the replan that would revoke it, so the client would be left holding a URL it no longer trusts (§4.1) |
| `software_video_decode_v1` | It widens the direct-play evidence tiers. Dropping it converts a direct route into a transcode and persists that downgrade into the durable request |
| `subrip_sidecar_v1` | It picks the representation of every SRT sidecar URL. A mid-attempt switch would publish one track under two URLs (§8) |
| `marker_thumbnails_v1` | It decides whether the session's realtime connection receives `marker_thumbnail_ready` events, which go only to attempts that opted in at start |
| `paused_timeout_v1` | It picks the problem type the attempt's end answers when it stayed paused too long. The server reads it from the durable request, which a replan rewrites, so a replan that dropped it would turn the client's notice into the legacy answer (§6.3) |
| `multipart_item_timeline_v1` | It decides whether a multipart video attempt saves progress on the whole item. Another replica uses the stored choice when it processes progress or stop |
| `hls_subtitle_renditions_v1`, `hls_remux_subtitle_renditions_v1`, `hls_subtitle_renditions_all_v1` | They decide whether a transcode's or a copy remux's stream URL is a multivariant playlist carrying the subtitle, or every embedded text track, or a media playlist beside a sidecar. A reused HLS transport keeps the shape it was built with (§8) |

The server silently restores the negotiated state of each, whatever the replan
sends — including an explicit list that omits one, which is otherwise a valid
way to drop a feature. Seek replans never replace the feature list at all.
Changing any of these modes means stopping and starting a new attempt.

`hls_variable_substitution_v1` is an hls delivery feature
(`client_playback_context.deliveries.hls.features`) rather than a client
feature, but it is fixed the same way: the server restores its start state in
the replan's hls delivery, because a reused HLS transport keeps serving the
playlist form it was built with (§4.2). The start state is whether the start
request's hls delivery listed the feature, enabled or not. A replan that
omits the hls delivery keeps the opt-in on a disabled hls entry, which plans
like an absent one, so a later replan that offers HLS again still gets it.

**Superseded transports.** A replan can answer with a new HLS transport under
the same `session_id`, for example a burn-in transcode after the viewer picks an
ASS subtitle, or a new quality rung. The new transport restarts FFmpeg with its
own seek and start segment, while the player the client is replacing still
holds the previous plan's playlist and keeps fetching numbered segments from
the same `/playback/transcode/{session_id}/segment/{name}` path. Segment
numbers alone cannot tell those requests apart, so the server binds every HLS
URL to its transport:

- When the attempt's hls delivery lists `hls_transport_marker_v1`, the
  `master.m3u8` URL a plan publishes carries `silo_transport`, an opaque
  token naming the transport generation (the plan's output directory, or its
  transcode-node transport id). The playlist echoes its query into every
  segment and rendition URI, so a client that follows playlist-relative URLs
  carries the marker without knowing it exists. A client must not compose,
  strip or move it (§4.2). Without the feature the URL carries no marker: a
  client that checks a media URL's query against the parameters it knows
  (header-authenticated clients do) would refuse it.
- A replan that reuses the running transport (a sidecar-only track change, a
  subtitle rendition switch) returns the same URL with the same marker. A
  replan that starts a new transport returns a new marker, and a replan to a
  delivery that is not HLS supersedes the last HLS transport as well. A seek restart
  inside a transport and an executor move after a node failure keep it,
  because the playlist the client holds stays valid across both.
- A media request whose `silo_transport` names any other transport than the
  session's current one answers `404` with the code
  `playback_transport_superseded` (on `/api/v2`, the problem type of that
  name; outside `/api/v2` the response also carries `X-Silo-Playback-Error`
  with the code), before it can wait for, restart, relay to or reconstruct a
  transport. The API origin and the proxy's `/stream/v3/{session_id}` family
  enforce it. A proxy can only do so while it holds the session's grant: after
  a replan moves egress to another origin, the old proxy answers the stale
  request as it answers any grant it no longer holds, and still relays nothing.
  A token route (`/stream/transcode/{token}/...`) is already bound to its
  transport by the token. The answer is terminal for that URL, not for the
  session: the client stops the superseded player and plays the current plan.
  It must not treat the code as `playback_session_ended`. The server switches
  to the new transport before the replan's response is sent, so while a
  replan the client started is in flight, the player it is replacing can get
  this answer first. Such a client waits for the replan's answer before it
  acts: on success it plays the new plan; when the replan fails, the session
  and any proxy grant go back to the previous transport, and the URL the
  client holds is served again.
- A request without the marker (a client without the feature, or a URL issued
  before this rule) and a session
  without a recorded transport keep the old behavior: the request is served
  by, and can restart, the session's current transport. A session rebuilt
  after an API restart has no recorded transport until its next replan; a
  replan that reuses the running transport takes it from the URL it
  republishes. One exception: a proxy grant that names no transport (written
  when a proxied session replans away from HLS) refuses every marked HLS
  request. Grants live outside the API process, so this holds after an API
  restart too. Unmarked requests are unaffected.

### 6.1 `plan_invalidated_v1` — the server withdraws a plan

Every other control message in this protocol travels client → server. This one
does not: `plan_invalidated` is the protocol's **server-initiated control
push** (administrator commands share the same socket, §2.5), for a server that
learns a route is wrong *after* the plan is already playing.

No server path sends it today. It was built for the H.264 copy-safety verdict,
which no longer withdraws a playing copy (§6.1.1). The command, its reason
`video_copy_unsafe` and the client contract below stay, so a later server-side
withdrawal can use them without a client release.

The push is a realtime **command** on the session control socket
(`GET /playback/sessions/{session_id}/control/ws`) — acked and answered like
any other, not a fire-and-forget event:

```json
{
  "type": "command",
  "command_id": "…",
  "session_id": "…",
  "name": "plan_invalidated",
  "reason": "video_copy_unsafe",
  "deadline_ms": 8000,
  "payload": {"reason": "video_copy_unsafe", "plan_id": "<the invalidated plan>"}
}
```

`payload.plan_id` names the plan being withdrawn, which is not necessarily the
one on screen: a client that has already replanned past it has nothing to do and
completes the command as a no-op. That is why the field is required — acting
without checking it would evict a route the server never complained about.

A client that advertises `plan_invalidated_v1` in `client_features` promises to:

1. send `{"type":"ack","command_id":"…","session_id":"…","status":"accepted"}`
   immediately,
2. run its ordinary recovery replan — `operation: "failure_recovery"`, with the
   invalidated plan's `plan_attempt_key` in `attempted_plan_keys` so the
   withdrawn route is excluded deterministically, and
3. send `{"type":"result","command_id":"…","session_id":"…","status":"completed"}`
   when the replan is done.

**Everything else is a session stop.** The server pushes the command only to a
session that negotiated the feature *and* holds a live realtime connection. No
feature, no connection, no `completed` result within `deadline_ms` (an ack
alone does not stop the clock), or a `rejected` result, and the session is
terminated instead. That is deliberate, and it is the whole
backwards-compatibility story: a client shipped before this token sees its
session end, runs the recovery it already has, and its fresh attempt is planned
against whatever made the server withdraw the plan. No client has to
implement anything to stay correct; the feature only buys a seamless switch
instead of a stopped session.

#### 6.1.1 H.264 copy safety

Some encoders redefine the same `pic_parameter_set_id` in-band with conflicting
content. Decoders that apply in-band parameter sets (Media3 on Android, for
example) play a stream copy of such a source. Decoders that use only the
sample entry's parameter sets (VideoToolbox, browser Media Source Extensions)
fail on it, the same way for every copy delivery.

The source itself carries the conflict, so a strict decoder fails direct play
of it as well as every copy. Streaming plans a copy-unsafe source
(`source.video_copy_unsafe`) like any other and relies on ordinary recovery: a
strict decoder reports the failure, each failed route's key joins the attempted
keys, and the walk ends at the encode (`copy_routes_exhausted`) when the server
can transcode. A strict decoder therefore fails each copy route it is offered
(direct play when it accepts the source container, then the progressive and HLS
copies) before it gets the encode.

Web clients other than Firefox are the exception. Their decoders (Media Source
Extensions, Safari's HLS) are treated as strict, and a track, quality or
reconnect replan starts over with no attempted keys, so recovery alone would
fail the copies again on every such change. The planner offers them neither
direct play nor a copy of a copy-unsafe source (`strictParameterSetWebV3`), so
they get the encode on the first plan. Firefox decodes these sources and keeps
direct play and the copy.

Downloads cannot recover, so the download policy
(`playback.Resolve`) never remuxes these sources. A download keeps the original
file when the client plays its container and codecs, and is encoded otherwise.
When download transcoding is off, or the client sends no capabilities, it keeps
the original file too.

Detecting the condition means reading the opening seconds of the source, which
on remote storage costs seconds, so a play never waits for it. An unresolved
verdict plans as copy-safe. `CopySafetyRace` scans behind a remux plan (and
when the watch page loads) and persists the verdict on the `media_files` row, where the download
policy and the web exception above read it. The verdict never stops a copy that is playing, and a copy
revived after a replica restart, a node loss or a rehome is rebuilt like any
other recipe: a copy that plays has proven the decoder handles it, and one that
does not reports the failure that starts the recovery.

The verdict write is conditional on the row still holding the size and mtime
that were scanned. When the catalog has recorded a rewrite of the file by the
time the scan ends, the verdict describes a generation the row no longer holds
and is not persisted. A
scan request for the file that arrived during that scan gets one more scan when
it ends.

The Jellyfin-compatibility surface does not read the verdict. It decides direct
stream from the device profile and the catalog version.

### 6.2 A lost connection is not a failed route

When a stream that already showed frames stops because the server cannot be
reached (a network error on the media element, a fatal HLS network error, or a
recovery replan that gets no answer), the route did not fail and the client must
not report it with `failure_recovery`: that operation excludes the current
route, so a direct-play viewer would come back on a transcode. The web player
(`web/src/player/hooks/usePlaybackSession.ts`) recovers like this instead:

1. Pause, keep the position, and tell the viewer it is reconnecting. Stop
   reporting route failures for the dead transport. An HLS stream that has
   shown a frame and still has segments buffered is not dead yet: after
   hls.js gives up on the network, the element plays on from its buffer while
   at least a second of it lies ahead. This step starts when the element
   still can't play a second after `waiting` with less than that ahead (the
   buffer ran out), when the playhead stays put through two such checks with
   media ahead (about two seconds), on a seek to a position that isn't
   buffered, or on another fatal error. A seek outside the stream's window
   still asks for a `seek_reanchor` first, because only that moves the
   window, and reconnects at its target if the reanchor fails and no later
   seek has replaced it. The cycle below therefore starts after up to a
   buffer's worth of playback. A paused viewer doesn't reconnect while
   paused; playing again plays out the rest of the buffer first.
2. Retry with backoff (1 s doubling to a 15 s cap, about two minutes in total).
   Each attempt is a `track_change` that changes nothing, at the saved
   position. It keeps the current route eligible and returns a fresh plan.
   A `server_remux_progressive` plan sends `seek_reanchor` instead, which
   reopens the remux at the saved position on the same route. The no-op
   `track_change` keeps the current route eligible but excludes nothing else,
   so the planner can pick a higher-ranked route that already failed in this
   attempt, such as an `original_http` plan whose browser engine missed its
   startup deadline, and the session would loop between the two. Adopting a
   reconnect's plan keeps the attempt's failed plan keys and recovery count, so
   a later `failure_recovery` still excludes the routes that already failed.
   A reanchored remux starts on the keyframe FFmpeg's input seek lands on,
   which with a long GOP is often the one it started on before, and the remux
   writes the same bytes for the same origin, so a browser that cannot read
   past one point in them drops there after every reopen. When the remux a
   reconnect reopened drops again within 30 s of that reconnect, with no seek
   in between, less than a second past the position it dropped at before, the
   route failed: the client sends `failure_recovery` with
   `failure.classification: "progressive_drop_repeated"` instead of starting
   another cycle. That
   excludes the route, and a refusal ends playback with the server's terminal
   as for any failed route, rather than a fresh start that could pick the
   same remux again. A server restart or a dead node can also drop the stream
   there, so a failed request (a `404`, `installation_changed`, an unreachable
   server) goes back to the reconnect cycle, and step 3 says what each of its
   answers means.
3. A network failure, a 5xx, `408`, or `429` waits for the next attempt. A
   `410 playback_session_ended` or `410 playback_session_paused_timeout` means
   the server ended the session for good: the client leaves playback (§6.3)
   and starts nothing. Any other answer means the session did not survive (a
   server restart answers 404), and the client starts a new attempt at the
   saved position with the current tracks. That includes `installation_changed`:
   a replan always carries the old session's installation and cannot succeed,
   while a start refused that way drops the cached capabilities and waits for
   the next attempt. A start that names no subtitle track plays without one, so
   subtitles that were off stay off; the player keeps the granted selection
   and sends no subtitle change until it has applied it. A refused burned-in
   subtitle is retried without subtitles, as at an initial start.
4. The new plan plays only if the viewer was playing. That intent is taken
   when the recovery is requested, from the player's own play state rather
   than the element, which Chromium already reports paused when its `error`
   event arrives. A pause reported before the current plan's transport has
   shown a frame doesn't count: it is the element between transports. A route
   that fails before its first frame, including one a reconnect just adopted,
   therefore keeps the viewer's intent for the plan that replaces it.
5. Any adopted plan ends the cycle. When the budget runs out, the client says
   the connection was lost and offers to try again. Leaving the player or
   starting other playback cancels the cycle.

Keeping the current route eligible does not mean keeping a dead node. Every
replan except `seek_reanchor` first asks the session's transcode node and egress
proxy whether they answer, with a two-second bound. A node that does not answer
is left out of that replan's plan and route: its capabilities don't count, its
running transport is not reused even by a `track_change` that changes nothing,
and the replacement starts elsewhere. A `failure_recovery` or
`seek_failure_recovery` from such a node doesn't exclude the failed plan's key
either: the node failed, not the recipe, so the same recipe can run on another
node. A recovery that moves the media between the direct path and the regular
one keeps the key for the same reason, within the limits in
[Media Transport](../direct-connections-api.md#media-transport). If the dead
node was the only proxy a progressive remux could use, the remux has no route
left and is planned as HLS on a transcode node instead. The
pool's health flag cannot be trusted for this: it changes only at the next health
sweep, up to 30 seconds after the node went away, and until then the node still
looks healthy. A progressive remux reconnects with `seek_reanchor`, which skips
this check: once the health flag drops, the reanchored remux leaves the dead
node, and before that it opens on the dead node, fails before its first frame,
and the ordinary failure path below moves it.

A network failure before a transport's own first frame stays on the ordinary
failure path, even when an earlier transport of the same viewing played: the
new route may be one this client cannot reach. If that recovery then cannot
reach the server, it joins the reconnect and continues the same budget.

### 6.3 `paused_timeout_v1` — a session paused too long

The server ends a native session that has stayed paused longer than the
administrator's `playback.paused_session_timeout_minutes` (default 15 minutes,
`0` turns it off), so an abandoned pause stops holding a stream slot and its
transcode. It ends only a session whose client still reports progress: one that
went quiet is the idle expiry's (§2.5). Watch Together members, Cast receivers
(`output.current_sink: "cast_receiver"`) and audio-only files are never ended
this way. The no-progress end of §2.5 does not apply to a paused session either,
so this setting and these exemptions decide how long a paused session lasts while
its client reports. [Playback lifecycle](playback-lifecycle.md#paused-timeout)
gives the server side.

The end is recorded as `expired`, and the session's requests answer `410`:

| Request | Attempt listed `paused_timeout_v1` | Otherwise |
| --- | --- | --- |
| Progress | `playback_session_paused_timeout` | `playback_session_ended` |
| Replan | `playback_session_paused_timeout` | `playback_session_ended` |
| Control-socket ticket | `playback_session_paused_timeout` | `playback_session_ended` |
| Media (HLS, ranges, sidecars, fonts) | `playback_session_ended` | `playback_session_ended` |

No control-socket frame announces it. A client that lists `paused_timeout_v1`
leaves the player on `playback_session_paused_timeout` from progress, replan or
the ticket mint, the way it leaves after an administrator's end, and tells the
viewer playback stopped because it was paused too long, not that an
administrator ended it. A media `410` goes through the client's usual recovery,
a replan, which then reaches the same answer; a client whose recovery restarts
playback directly must ask the server first (one progress post) and leave on
`410`. The feature is attempt-sticky (§6). A client lists it only on the starts
it can leave this way: the first-party clients leave it off Cast and audiobook
starts.

---

## 7. Registries

### 7.1 Decision reasons

Why the server picked this route. Informational; clients may log or display but
must not branch on an unrecognized value.

`validated_original_playback`, `container_normalization`, `audio_adaptation`,
`hls_audio_adaptation`, `hls_packaging_required`, `subtitle_burn_in_required`,
`client_dv7_to_dv81`, `client_dv7_to_hdr10`, `client_managed_dynamic_range`,
`client_dv8_base_layer`, `client_dv10_base_layer`,
`evidence_insufficient_for_direct`,
`surround_bitstream_conversion` (§11; advertised on `/api/v2` as the
`surround_bitstream_conversion_v1` server feature),
and the quality reasons `quality_auto_source`, `quality_fixed_rung`,
`quality_device_limit`, `quality_bandwidth_limit` (a measured estimate could
not carry the source), `quality_bandwidth_cap`, and `quality_original` (an
automatic reduction could not run, so the source size was kept).

### 7.2 Degradation warnings

The plan will play, but something the user might notice was given up.

| Code | Meaning |
| --- | --- |
| `hdr_range_assumed_hdr10` | Source range unknown; treated as HDR10 |
| `dolby_vision_removed` | DV metadata stripped |
| `dolby_vision_strip_unsupported_by_source` | DV could not be stripped |
| `dolby_vision_enhancement_layer_discarded` | FEL/MEL dropped, base layer kept |
| `dolby_vision_base_layer_only` | Profile 8 (HEVC) or Profile 10 (AV1) played unchanged through an ordinary decoder as its HDR10/HLG/SDR base layer; DV metadata not presented |
| `hdr_tone_mapped` | HDR video converted to limited-range BT.709 SDR |
| `audio_converted` | Audio re-encoded rather than copied |
| `subtitle_burn_in` | Subtitles rendered into the video |
| `quality_reduction_unavailable` | Requested rung could not be produced |
| `quality_preference_normalized` | Unknown `quality_preference` normalized to `auto` |
| `bandwidth_cap_applied` | `bandwidth_cap_kbps` limited the selection |
| `evidence_insufficient_for_direct` | Evidence tier blocked a direct route |
| `audio_track_unavailable` | The selected audio track is not on the effective file; its default track plays |
| `subtitle_track_unavailable` | The selected subtitle has no equivalent on the effective file, or is on it but cannot be shown there; playback continues with subtitles off. `message` says which |

### 7.3 Terminal reasons

Playback will not proceed. `terminal.retryable` says whether trying again could
help. Delivered inside a `201` (start) or `200` (replan), never a 4xx.

*Planner:* `adaptation_exhausted`, `adaptation_unavailable`,
`client_hls_unsupported`, `conversion_tool_unavailable`,
`hdr_transcode_unsupported`, `no_alternate_version`,
`source_metadata_incomplete`, `source_unavailable`, `source_unreadable`,
`audio_conversion_unsupported`, `video_conversion_unsupported`,
`dv_conversion_unsupported`, `transcoding_disabled`,
`audio_transcoding_disabled` (also a session refusal, below),
`subtitle_conversion_unsupported`, `bitrate_policy_unavailable` (no route fits
the administrator's local or remote per-stream bitrate limit). `audio_conversion_unsupported` is not
retryable when the selected audio track has no codec FFmpeg can name, and so
no decoder: the planner refuses it before any route is tried, and choosing
another track is the remedy. `source_metadata_incomplete` is retryable:
the file has not been probed yet or lacks a field a route needs.
`source_unreadable` is not: ffprobe rejected the effective file (empty,
corrupt, truncated) and it carries no stream metadata. The scanner and the
playback-time probe repair record the rejection in `media_files.probe_failed_at`
only for a non-zero ffprobe exit, or for an MP4 or Matroska file whose audio and
video stop well before the end its header gives (cut short behind an intact
header, which ffprobe reads without an error; two reads of its end must agree),
with the caller's context still live, when ffprobe's error output names no
operating-system read failure and the server can read the start and end of the
file. When that read of the end fails or times out, the file's mark stays as
it was. A timeout, cancellation, missing
binary, or an access failure (permission denied, I/O error or timeout on a
mount, stale handle, vanished file) never marks a file and keeps the retryable
`source_metadata_incomplete`; an empty file is readable and is marked. A
successful probe clears the mark. Like the HDR and 4K refusals,
`source_unreadable` lets the server try the item's other versions, limited to
versions the viewer may play (library access and playback-quality ceiling). When a video adaptation is forced solely by a
subtitle burn-in requirement and cannot execute, the terminal is
`subtitle_conversion_unsupported` naming the subtitle rather than the underlying
HDR, 4K, or transcode-policy reason — deselecting the subtitle restores playback.

*Subtitle policy:* `subtitle_burn_in_source_unsupported`,
`subtitle_codec_unsupported`, `subtitle_track_invalid`,
`subtitle_track_unavailable`. Version fallback passes over a version when the
selected subtitle is invalid, or when the downloaded subtitles of that version
or of the file the selection comes from can't be listed. Earlier servers refused such a version with `subtitle_unavailable_in_version`,
which clients still handle. A version without an equivalent subtitle still
plays with subtitles off (§6).

*Transport and session:* `internal_error`, `session_expired`,
`subtitle_artifact_unavailable`, `capacity_unavailable`,
`local_transcode_disabled`,
`stream_limit_reached`, `transcode_limit_reached`,
`audio_transcoding_disabled`,
`transcode_start_failed`, `transcode_node_unavailable`,
`transcode_node_capability_unavailable`, `track_unavailable`,
`invalid_seek_position`, `invalid_replan`, `replacement_required`,
`seek_reanchor_route_changed`,
`seek_reanchor_recipe_unavailable`,
`seek_reanchor_intent_mismatch`, `seek_failure_recovery_intent_mismatch`,
`policy_denied`, `routing_policy_unsatisfied`, `route_capacity_unavailable`,
`route_capability_unavailable`, `route_preparation_failed`.
`replacement_required` is only a replay answer, always retryable: the stored
decision is served by a media proxy and the device is now `direct_only`. A client
starts a new attempt with a fresh `playback_attempt_id` (after a replan replay it
stops the session first); the stored attempt and the session are untouched.
`stream_limit_reached` and `transcode_limit_reached` mean the account has used
its `max_streams` or `max_transcodes` allowance, not that the server is short of
capacity, which is `capacity_unavailable`. Both are retryable: a new attempt with
a fresh `playback_attempt_id` succeeds once another of the account's sessions
ends, while the same id replays the stored terminal. Their `message` tells the
viewer what to do.
`routing_policy_unsatisfied` and `route_capacity_unavailable` come from the node-routing resolver:
`routing_policy_unsatisfied` means no route shape is legal under the configured
execution and egress policy, or for the device (a device enrolled `direct_only`
takes no proxy, so under `proxy_only` egress for every delivery it has none), and
is never retryable, while
`route_capacity_unavailable` means a legal shape exists but no node could serve
it right now and is always retryable. Route preparation returns the other two,
both retryable: `route_capability_unavailable` when no available worker can
execute the plan's recipe, and `route_preparation_failed` when a proxy could not
establish playback authority or every route candidate failed. When every route that ran rejected the
file in the tone-map source preflight, the start ends in a non-retryable
`transcode_start_failed` whose message says the file failed the conversion
check. A route skipped only because its executor cannot run the recipe does
not change that answer; a route that failed in a way a retry could clear keeps
the start retryable, with that route's message.

### 7.4 Route event names

`plan_selected`, `plan_invalidated`, `plan_failed`, `first_frame`, `terminal`,
`stopped`, `runtime_correction_applied`, `runtime_correction_succeeded`,
`runtime_correction_failed`, `seek_reanchor_requested`, `seek_reanchored`, `plan_summary`.
`plan_summary` belongs to `playback_plan_summary_v1` (see
[Buffering quality](#buffering-quality-native-v2)).

### 7.5 Diagnostics allowlist

Route-event `diagnostics` keys the server retains. Everything else is dropped;
every value is truncated to 256 characters.

`decoder_name`, `decoder_init_ms`, `first_frame_ms`, `device_model`,
`requested_quality`, `effective_quality`, `pcm_recovery`, `retry_outcome`,
`replan_request_id`, `video_mime`, `video_codecs`, `video_width`, `video_height`,
`color_transfer`, `color_range`, `error_code`, `error_code_name`, `error_cause`,
`transformation_name`, `transformation_version`, `transformation_stage`,
`input_dv_profile`, `output_dv_profile`, `rpu_converted_count`,
`rpu_failed_count`, `el_nal_dropped_count`, `sample_count`,
`transform_buffer_peak_bytes`, `requested_media_file_id`,
`effective_media_file_id`, `audio_output_mode`, `audio_mime`, `audio_channels`,
`audio_decoder_name`, `correction_id`, `correction_stage`, `network_transport`,
`network_metered`, `network_validated`, `bandwidth_estimate_kbps`,
`link_downstream_kbps`, `target_source_position_seconds`, `reason`,
`played_ms`, `stall_count`, `stall_total_ms`, `stall_longest_ms`,
`delivered_kbps`, `buffering_mode`, `buffering_action`, `throughput_kbps`,
`headroom_kbps`, `clean_played_ms`, `stall_basis`.

On a `first_frame` event, `first_frame_ms` is the whole milliseconds from the
viewer's request to play (the tap, or the in-player action that started the
attempt) to the first frame on screen. A client that cannot time the request
omits the key and still sends the event. A start the viewer did not ask for,
such as a Watch Party selection or an autoplay countdown, has no request to
time, so it omits the key too. The server derives
`silo_playback_first_frame_seconds` from it; see
[observability](observability.md#client-experience-and-plugin-coordination).

---

## 8. Track identity and the subtitle ordinal space

Every track is addressed as `file:{media_file_id}:{kind}:{ordinal}` — for
example `file:42:audio:0`. When a client sends both an id and an index they must
agree; the server rejects a disagreeing pair rather than picking one.

Subtitles occupy a single **combined ordinal space** spanning three sources, in
three dense consecutive ranges:

1. **External** sidecar files, in catalog order — ordinals `0 … E-1`
2. **Embedded** container streams, in container stream order — `E … E+M-1`
3. **Downloaded** subtitles, in `created_at` order — `E+M … E+M+D-1`

The space is dense and gap-free, and this is load-bearing. A track that has no
sidecar representation the stream handler can serve — a DVD or DVB bitmap stream
— **keeps its ordinal** and is published with `delivery: "burn_in_only"` and no
`url`. Omitting it would leave a hole, and any client deriving the
downloaded-track base by counting published URLs would then undercount and
address the wrong track. (That was a real bug; this rule is the fix.) A track
no route can show at all, because its format has no rendering, conversion, or
burn-in route or the probe couldn't name it, also keeps its ordinal and carries
`unplayable: true`; selecting it gets a `subtitle_codec_unsupported` terminal,
so a client lists it as unavailable.

`playback_plan.subtitle.inventory` is the authoritative list. A client selects a
track by echoing an entry's `track_id` or `combined_index`. It must never derive
an ordinal by counting tracks, summing array lengths, or taking `max(index)+1`.

Each entry carries `source` (`external` | `embedded` | `downloaded`), `delivery`
(`sidecar` | `burn_in_only`), the `forced` / `default` / `hearing_impaired`
flags, a `url` when deliverable, a `font_bundle_url` for embedded ASS tracks
with attachments, and a `sync_key` on external and downloaded SRT, WebVTT, ASS,
and SSA tracks. Embedded entries also name their stream in the source:
`stream_index` (the absolute probed stream index, the namespace of
`subtitle.embedded.stream_index` and of the sidecar URL's
`embedded_stream_index`) and, when the scanner recorded one,
`container_track_id` (below). An embedded entry carries
`native_selectable: true` when selecting it would give this plan a native
embedded subtitle; the field is omitted otherwise (below). The sync key names the track to the subtitle sync operations
(see [subtitles-api.md](../subtitles-api.md#subtitle-sync)); it is stable across
sessions and inventory order, and realtime sync events carry it. `default` reflects the source container's own default flag, so
only embedded and external tracks can carry it — a downloaded subtitle is never
`default`. `url` is present only on `sidecar` tracks, and only once a session
exists to scope it to — but it does not depend on the current selection: a start
or replan that resolves to `subtitle.mode: "off"` still publishes every sidecar
entry with its fetchable `url`, so a client can build its full subtitle menu
without first asking for a plan it does not want.

`subtitle.mode` is `off`, `render` (client renders the selected embedded stream or sidecar), `convert` (server
transcodes it to a client-renderable format first — always to WebVTT, served as
`text/vtt` at a `.vtt` URL), or `burn_in` (rendered into the video, which forces
a transcode).

`subtitle.artifact` describes the selected sidecar. A `render` decision carries exactly one of `artifact`, `embedded`, or `hls_rendition`; `convert` carries an artifact or an `hls_rendition`. Under `off` and `burn_in` all three are absent, and every plan states this afresh: an artifact is never carried over
from an earlier plan of the same session, so a client must take the current
plan's `subtitle` block literally rather than remembering the previous one.
`off` also carries no `subtitle.track_id`. The inventory `url`s are unaffected
— they describe what is fetchable, not what is selected, and stay published in
every mode.

Native embedded selection requires `embedded_subtitles_v1` in `client_features` and an exact capability in `client_playback_context.deliveries.original_http.subtitles.native_embedded`:

```json
{
  "container": "mp4",
  "codecs": ["mov_text"],
  "track_identity": "container_track_id",
  "ass_styling": false,
  "font_attachments": false
}
```

`track_identity` is either `ffmpeg_stream_index` (the absolute probed AVStream index) or `container_track_id` (the canonical positive decimal container track ID, when available from probing). Neither is a combined subtitle ordinal. Missing or ambiguous identity metadata disqualifies the native route.

The scanner records `container_track_id` as the MP4 track ID (`tkhd`) that FFprobe reports and, for Matroska, as the TrackEntry's `TrackNumber`, which FFprobe does not report. The scanner reads the Matroska `Tracks` element itself and maps each entry to its FFmpeg stream the way FFmpeg's demuxer creates streams. It records a number only when the per-type stream counts, the subtitle positions, and the subtitle codecs all agree with the probe. A track number is often not stream index + 1, because remuxes keep the original numbers. Tracks with the legacy codec IDs `S_ASS` and `S_SSA` get no ID: FFmpeg reports them as `ass`, but Media3 drops them, so a client could not resolve the number and its capability cannot exclude them. Files probed before Matroska numbers were recorded get them from the `backfill_matroska_track_numbers` task, which reads only the `Tracks` element and writes only when the file and the row still match the stored probe. It reads only files with a track lacking an ID that is SubRip or ASS, the codecs a client currently plays by track number; PGS, whose windows the server reads through the file's index only by track number (without one, a kept copy or the cached `.sup` can still answer the window, and the server demuxes the source only when neither can); or a track with no codec (below). It records each file it reads in `matroska_track_backfill_checks` against the file's size, mtime and stored tracks. A recorded file is read again only after one of those changes or the matching rules do; a file storage could not open, or that differs on disk from its row until a scan rewrites it, is retried on the next start. A file skipped for its codecs, such as a VobSub-only one, gets an ID from its next reprobe, or from the backfill once its codec is added to that list.

FFmpeg doesn't recognize Matroska's own WebVTT CodecID, `S_TEXT/WEBVTT`, so FFprobe reports the track with no codec and FFmpeg can't demux it. The server reads it through the file's index instead (`internal/embeddedsub`), so the scanner and the backfill record such a track with codec `webvtt`, its `container_track_id`, and `index_only: true` on the stored track. Reading through the index, the server rewrites each cue in the WebM layout FFmpeg reads (`D_WEBVTT/SUBTITLES`, with the cue identifier and settings moved from the block's addition into the block) and converts that, so sidecars, server conversion, kept tracks, and on-demand HLS renditions carry it like any WebVTT track. Every route that demuxes the source with FFmpeg is closed to it: native embedded selection (a client's demuxer can't read it either), burn-in, and the single pipeline HLS rendition. FFmpeg's WebVTT encoder writes no cue settings, so positioning from the source is lost in conversion, as it is for every WebVTT source. Container and codec support must match; authored ASS preservation additionally requires styling and font support. The old `embedded_text` flag alone never authorizes native selection. Text sidecar rendering depends on `sidecar_text`, regardless of the source being embedded or external.

The native decision is `subtitle: {"mode":"render", "track_id":"file:42:subtitle:0", "embedded":{"stream_index":3,"container_track_id":"4"}, "inventory":[...]}`. The client selects that exact stream from the original media and does not mount the inventory's fallback URL. Native selection applies only to `original_http`; remux and transcode plans use sidecars, burn-in, or, for an HLS transcode or HLS copy remux, an HLS subtitle rendition (below). Inventory `delivery` continues to describe the available server representation, so even a `burn_in_only` entry can be selected natively when the client attests the exact bitmap codec.

**Limitations.** A `native_embedded` entry may carry `limitations`, renderer
defects of that player, which `/api/v2` honors when it advertises
`native_embedded_limitations_v1`. The server keeps a track off the native route
when the entry declares:

| Limitation | The track is not native when |
| --- | --- |
| `forced_unlisted` | it is flagged forced; the player does not list forced tracks |
| `hidden_track_preemption` | the file has an embedded forced track in the language of the audio the plan plays, or any default-flagged bitmap track (`hdmv_pgs_subtitle`, `dvd_subtitle`, `dvb_subtitle`). The player draws that hidden track instead of any selection, so no track of the file is native. A default-flagged text track does not count |
| `literal_override_tags` | the server knows the track's cues carry ASS override tags such as `{\an8}`, which the player prints as text. A track the server has not read counts as clean |

The audio is the plan's selected audio track, or the file's default track when
none is selected, and an `audio_track_changed` replan evaluates the rule again.
Languages match on their primary subtag, case-insensitively and across ISO
639-1 and 639-2 (`eng`, `en` and `en-US` match). Values with no readable
language, such as `und`, match only when spelled the same. Request validation
bounds the list (at most 16 values, each 1 to 64 characters) and lowercases
the values, but it accepts values the server does not know. When an entry
names such a value, planning skips that whole entry, because the server cannot
tell what its player gets wrong, and the track falls back to a sidecar or
burn-in like any track without a native entry. Older clients send no
limitations, and their entries plan as before.

Roku OS 16 declares `{"container": "mkv", "codecs": ["subrip"],
"track_identity": "container_track_id", "ass_styling": false,
"font_attachments": false, "limitations": ["forced_unlisted",
"hidden_track_preemption", "literal_override_tags"]}` and selects the plan's
track as `mkv/<container_track_id>`.

The server learns whether a track carries override tags when it reads the
track whole, which it keeps
([embedded-subtitle-index.md](embedded-subtitle-index.md#kept-tracks)): for a
sidecar, a download, a translation, or a prefetch. When a start's request
declares `literal_override_tags` on any native entry, the server reads the
playing file's plain-text tracks in the background, so a later plan or replan
of that file, including a `subtitle_track_changed` replan after a local
switch, knows their tags. Until then a track counts as clean, so the first
play of a tagged track can go native and show its tags.

**Switching on the playing stream.** `native_selectable` is computed with the
same rules as the selected track, against the plan's own delivery, capabilities
and audio, so it is only ever set on an `original_http` plan. A client may
switch to such a track on the stream it already plays, without waiting for the
server, and then report the switch with a `subtitle_track_changed` (or
`track_change`) replan. The answer is a plan for the same media, with the same
effective file, delivery, stream URL and effective recipe, and only the
subtitle selection changed, which the client applies in place. Inventory URLs
stay published on native-selectable entries as the fallback; a bitmap track
delivered only by burn-in has none.

For a subtitle drawn by the client over an `original_http` stream, the
same reuse rules apply to both `track_change` and `failure_recovery`
classified as `subtitle_track_changed`. When only the subtitle changes
and the stream remains eligible, the answer carries the
playing `stream.url` unchanged, including a proxy URL whose stream token is in
its path, and keeps the plan's `expires_at`. These get a new stream instead:
a change to the audio track, the file or the delivery; a burn-in on either
side; an unreachable node; a route the policy no longer allows; a request the
server would now serve over another media transport than the one playing
(direct or regular, as the plan's `media_transport` reports it) or over another
direct path; a proxy whose origin for the client's network access path is no
longer the one in the URL; and a plan that expires within the hour.

A confirmed native selection failure triggers `failure_recovery` with `failure.classification: "subtitle_embedded_failed"`. The server disables native selection for the rest of that playback attempt, including later capability refreshes, and replans with an executable fallback. The native identity participates in both plan identifiers, so the same video route with extracted subtitles is a distinct attempt. Seek reanchors preserve the native identity and reject source drift.

Subtitle artifact, inventory and font-bundle URLs are session-scoped and carry
their own query parameters; see §4.2 for the per-route-family contract.

The sidecar URL suffix is part of the representation contract, not decoration.
The artifact `format` and `mime_type` describe served bytes, independently of the source codec. SRT, SubRip, and mov_text sources served as VTT therefore report `format: "vtt"` and `mime_type: "text/vtt"`. Artifact timestamps are absolute original-media time, with `timing_origin_seconds: 0` even when the video transport resumes from a nonzero source position.

A client that sends `subrip_sidecar_v1` in `client_features` receives external and downloaded SRT tracks as the original file instead: the inventory URL is `.srt` with `original=1`, a `render` artifact uses that URL and reports `format: "srt"` and `mime_type: "application/x-subrip"`, and the bytes are the SRT exactly as stored. A `convert` artifact stays WebVTT at `.vtt`. Embedded SRT tracks keep their existing representation. A `.srt` request without `original=1` keeps the WebVTT response. The feature is attempt-sticky (§6). Realtime subtitle events publish the same representation as the session's current plan, and every replan, including a seek reanchor, keeps the representation the current plan published, even when the attempt started on a server that did not know the feature.

**HLS subtitle renditions.** A whole-file sidecar of an embedded track has to
demux the entire source, because Matroska interleaves subtitle packets and
indexes only video; on network storage that outlasts a player's readiness
deadline. A client that sends `hls_subtitle_renditions_v1` to `/api/v2` instead
receives such a track inside the HLS stream itself. It applies when all of these
hold:

- the plan is `server_transcode_hls`, or `server_remux_hls` (a video stream
  copy, including the Dolby Vision strip and either segment container) for a
  client that also sends `hls_remux_subtitle_renditions_v1` in
  `client_features`. A remux for a client without it keeps its sidecar and its
  media playlist;
- the selected track is embedded text the policy already shows as text
  (`render` or `convert`): SubRip, WebVTT, mov_text, or ASS/SSA unless the
  client requires authored fidelity;
- the source duration is known and the playlist fits the synthetic VOD bound;
- an executor can emit it: this server, or a transcode node advertising the
  `hls_subtitle_rendition_v1` transport feature for a transcode, or
  `hls_remux_subtitle_rendition_v1` for a copy remux, under that workload's
  routing policy. Node selection then admits only such nodes, and a node that
  does not attest `subtitle_rendition` in its start response is stopped and
  skipped.

The decision is `subtitle: {"mode":"render", "track_id":"file:42:subtitle:2",
"hls_rendition":{"group_id":"subs","name":"Subtitles","format":"vtt",
"mime_type":"text/vtt"}, "inventory":[...]}`, with no `artifact` and no
`embedded`. The inventory keeps every sidecar URL, so another selection still
has one. The plan's stream URL is then a multivariant playlist: one
`EXT-X-MEDIA:TYPE=SUBTITLES` rendition in group `group_id` (`DEFAULT=YES`,
`AUTOSELECT=YES`) and one variant naming it in `SUBTITLES`. Both URIs are the
same `master.m3u8` with `silo_rendition=subtitles` or `silo_rendition=video`
and the original query, so every relay path serves them unchanged. The video
playlist is the one the plan would serve without the rendition; the subtitle
playlist lists the same segments (`segment/sub_NNNNN.vtt`) with the same
durations, media sequence, and playlist type. For a transcode that is the
synthetic VOD playlist. A copy remux cuts its segments at source keyframes, so
they vary in length: its subtitle playlist is the keyframe-plan VOD playlist
or, without one, FFmpeg's growing `EVENT` playlist, with the same
`EXT-X-START` and, once FFmpeg finishes, the same `EXT-X-ENDLIST`. A copy
remux's variant carries the `VIDEO-RANGE` of the video it copies, fixed when
the plan starts from the source track's scanned transfer characteristic: `PQ`
for SMPTE ST 2084, `HLG` for ARIB STD-B67, none for any other signaled
transfer, such as Dolby Vision 8.2's SDR base layer. A track that signals no
transfer is `PQ` when the copy keeps the Dolby Vision strip's HDR10 base layer
or Dolby Vision in a `dvh1` sample entry (profile 5), and otherwise names
none. HLS treats a variant without the attribute as SDR. The client
selects the rendition in the player's subtitle (legible) group and fetches no
sidecar. A client that scopes its media credentials to the plan's URLs must
admit `master.m3u8` with exactly one `silo_rendition=video` or
`silo_rendition=subtitles` query, or the player cannot open either playlist.

The stream's own FFmpeg process writes the track as WebVTT beside the HLS
output, on the same `-copyts` source clock (a copy remux adds `-start_at_zero`
to both), so a cue is on disk once the video around it is. Subtitle segment N
carries every cue overlapping the source time video segment N covers,
`[O + T(N) − T(K), O + T(N+1) − T(K))`, with its absolute source time and
settings; a cue spanning segments repeats in each. T(N) is where segment N
starts on the video playlist: `N·d` on a transcode's fixed grid, the summed
durations of the segments before it on a copy remux's playlist. K is the
segment the generation started at and O the source time of its first video
frame, read once per generation from that segment's first video PTS less the
timestamp-map offset below. O is not `K·d` when the source clock does not start
at zero: the first generation's grid starts at the first video frame, while an
input seek counts from the container's start time. On MPEG-TS, whose
timestamps wrap at 2^33 ticks, O takes the cue clock's epoch, and every window
of the generation keeps it. A
generation's output is read only while no restart is under way and no later
generation has rewritten it; a generation whose origin cannot be read takes
its first segment's planned start instead (`K·d` for a transcode, the resolved
keyframe for a copy remux). The media's last segment also carries every later
cue. Every segment starts with
`X-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:<offset>`, where `<offset>` is the
video segments' shift from the source clock: 900000 (10 s) for MPEG-TS and 0
for fMP4, plus, for a copy remux, how much later its HLS mux put the
generation's video. A generation that starts at the clock's zero has negative
decode times from B-frames or AAC priming; fMP4's `make_non_negative` moves
the whole HLS output later by that lead, and MPEG-TS's offset lands on the
first decode time, so the video starts the lead after it. The WebVTT output
moves with neither: on a default x264 source the lead is two frames. Each
copy generation therefore also writes its first video packet, unshifted, as
`framecrc` beside its cue file (`subtitles_N_video.crc`); the shift is the
first segment's observed start less that packet's time, read with O, and
recorded with it. A keyframe-planned restart's seek can land on a keyframe
before its first segment, so its packet's time is moved forward by the
planned time between that keyframe and the segment's start. The packet's
record is read before the segment; after three
reads that find none, O is taken without a shift. A segment whose cues are not produced yet is waited for
while FFmpeg runs: as long as its video segment would be (up to 30 s) when the
running or restarting stream is about to reach it, or is a keyframe-planned
copy, whose video request either waits for FFmpeg or restarts it at the
segment; otherwise a few seconds. It is then
answered as a valid WebVTT document with no cues, which a player keeps, so
the longer wait is what keeps cues after a slow seek restart. A
keyframe-planned copy is the exception: like its video segment, a subtitle
segment FFmpeg has not reached counts as the player's position for the
throttle while it waits, and if FFmpeg has still not reached it after the
wait it answers `404`, which the player can retry, rather than an empty
document it would keep. That holds after FFmpeg has exited too, since the
segment's video request restarts it there, unless the session is closing. Subtitle
segments never return `503` and never trigger a seek restart. Each seek restart
writes a new cue file and keeps earlier cues for the same source. On
FFmpeg's own playlist a generation keeps the segment durations its
playlist listed, which the next generation's playlist
replaces. The output directory records each generation's cue file, the
segments it finished, and those durations (`subtitle_spans.json`), so a session
rebuilt from its recipe on the same directory can reuse earlier cues. It
reserves all recorded filenames even when it discards a generation.
An encode with a local source revision requires the same revision in the
record. A Linux run that let FFmpeg open the path itself keeps its cues
only for that run. A successful verified restart drops its timing and cues,
including for subtitle requests still reading the old timeline.

On a local encode with a source revision, a cached video segment needs
a matching subtitle span even when the audio required no checkpoint.
The server leaves the files in place. A backward video request regenerates
the segment and cues together if the span is missing. Until then the
subtitle request returns an empty WebVTT document. Closing a session
retires its spans and waits for any record write already in progress.
A late timestamp probe cannot overwrite a rebuilt session's record or
return cues from the closed session. Bitmap tracks keep their sidecar
or burn-in routes.

The rendition is part of the stream's recipe. Turning subtitles on or
choosing another track therefore starts a new HLS generation at the current
position, like a burn-in change; turning them off keeps the running transport,
whose playlist still offers the old rendition for the client to leave
unselected. A rendition plan and the sidecar plan for the same track have
different plan identifiers, so `failure_recovery` after a failed rendition
falls back to the sidecar instead of `adaptation_exhausted`. A client whose
player never offered the rendition sends that recovery with
`failure.classification: "subtitle_hls_rendition_failed"`; the server then
stops offering renditions for the rest of the attempt, so a later quality or
track change does not repeat the failure, on a transcode or a remux. Both
features are attempt-sticky (§6).

**Every text track as a rendition.** A client that also sends
`hls_subtitle_renditions_all_v1`, which `/api/v2` advertises, gets every
embedded text track of an HLS plan as a rendition, read on demand, so all of
them play from the first segment and switching needs no new stream. It
applies to the same plans as the single rendition (a remux still needs
`hls_remux_subtitle_renditions_v1`) whether a track is selected or not, unless
a subtitle is burned in, and only when an executor serves on-demand
renditions: this server, or a node advertising
`hls_on_demand_subtitle_renditions_v1` as well as the rendition feature for
its workload. The tracks are the embedded text tracks the single rendition
could carry whose `container_track_id` is known and whose packets the
source's own index finds: every Matroska track with Cues that the muxer's
`NUMBER_OF_FRAMES` tag confirms or that has no such tag, and every MP4 text
track (see [the index reader](embedded-subtitle-index.md)). A plan lists at
most 64: the first in inventory order, the selected track taking the last
place when it comes later. The server reads
the index when the attempt starts; every planning pass of one start or
replan, alternate versions included, shares one 3 s bound, which starts
with its first index read so slower planning work before it doesn't use it
up, and reads each file once. A replan that stays on the playing HLS stream's file lists the
tracks the stream already serves, none for a stream serving none, without
reading the index again, except that one selecting an embedded text track on
a stream without on-demand renditions, which restarts anyway, reads it. A
file whose index can't be read, or whose selected text track it can't find,
keeps the single rendition (and its fallback to the sidecar); a failed plan
with on-demand renditions falls back the same way. Tracks that aren't listed
keep their sidecar. The plan records the file version (size and modification
time) whose index it read; segments are read from that version only, so a
file replaced while it plays answers empty segments rather than another
file's cues.

The multivariant playlist lists the tracks in inventory order in one group,
`DEFAULT=YES` only on the selected one (none when subtitles are off or come
from a sidecar):

```
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English",LANGUAGE="en",DEFAULT=NO,AUTOSELECT=YES,FORCED=NO,URI="master.m3u8?silo_rendition=subtitles&silo_track=3&..."
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English (2)",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,FORCED=YES,URI="master.m3u8?silo_rendition=subtitles&silo_track=4&..."
#EXT-X-STREAM-INF:BANDWIDTH=8192000,SUBTITLES="subs"
master.m3u8?silo_rendition=video&...
```

`NAME` is the inventory row's `label` (its language, or `Subtitles`, when it
has none), with `"` replaced by `'`, control characters dropped and ` (2)`,
` (3)`... added to repeats. New names use at most 232 UTF-8 bytes from the
sanitized label, leaving room for the uniqueness suffix within 256 bytes.
Names carried by existing recipes keep their full value. `LANGUAGE` is the
row's language as a canonical BCP 47 tag (`eng` becomes `en`), left out when
it is empty, `und` or not a language tag. With subtitles off every rendition
is `DEFAULT=NO` but still `AUTOSELECT=YES`, so a player that follows the
system's caption or language preferences may turn one on by itself: a client playing with subtitles off
must disable subtitle selection in its player explicitly (AVPlayer: select
no option in the legible group; Media3: disable the text track type; Roku:
turn captions off). Each listed inventory row carries `hls_rendition: {"group_id":
"subs", "name": "English (2)", "index": 2}`, `index` being its 1-based place
in the group: Roku names the rendition `webvtt/<index>`, Media3 matches
`group_id` and `name`, AVPlayer reads the same names from its media-selection
options. The selected one is also `subtitle.hls_rendition`, with the same
`name` and `index`, so a client that predates the inventory field finds it as
before. A track's playlist, `silo_rendition=subtitles&silo_track=<track>`
with the container track number, lists `segment/sub_<track>_NNNNN.vtt` on
the video playlist's segments, as the single rendition's does. A client that
scopes its media credentials to the plan's URLs must admit `silo_track`
beside `silo_rendition=subtitles`.

Each segment is read when it is requested: the server finds the track's
packets for the segment's window in the track's kept copy when the server
keeps one (on the API server, which keeps tracks; see
[the index reader](embedded-subtitle-index.md)), else through the source's
index, and converts them
with the same FFmpeg WebVTT options the single rendition's output uses, on the
clock that output would have used (the container's own timestamps for a
transcode, less the source's start time for a copy remux), then cuts the
segment exactly as above: the same window, generation origins, spans and
`X-TIMESTAMP-MAP`. For the same generation the bytes match the single
rendition's. A segment ahead of the stream's FFmpeg is answered at once with
its cues. One of a transcode far enough ahead that its video request restarts
the transcode there (more than two segments past what the running generation
has written) starts its window no later than its place on the segment grid,
where that restart cuts it, so a cue on screen at the boundary is in it even
when the running generation's first frame came later. A segment waits only for its generation's origin, which the
generation's first video segment shows, or, when no generation covers it, for
the seek restart its video request starts, then answers empty as above, or,
for a keyframe-planned copy, `404`, as its video segment does. A copy remux on
FFmpeg's own playlist can list, and so serve, only what FFmpeg has produced.
The stream's FFmpeg writes no cues; a copy generation still records its first
video packet for the mux shift. Indexes, start times and converted windows
are kept per process and shared by every session on a file version; at most
eight windows are read and converted at once, and a read gets 30 s. A read
that fails or runs out of time answers `404`, which the player retries, never
an empty segment it would keep; a track the file can't give (no Cues, a
replaced or missing file, a codec the reader can't decode) answers empty
segments, so the player plays on. A window finds a cue that started before it only
within the index reader's lookback (see its Windows section), so a cue without
`CueDuration` that shows for minutes can be missing from later segments.

Switching is the player's own media selection, reported with a `track_change`
replan or a `failure_recovery` classified `subtitle_track_changed`. On a
stream serving on-demand renditions the server takes that recovery as a
`track_change`: it stays on the file playing, selects the track named, and
turns subtitles off when none is named. When the new plan lists the same
renditions, the server keeps the running stream, its URL and its generation;
the plan changes only its `subtitle` decision, and the recipe it records only
which track is the default. The multivariant playlist keeps the `DEFAULT` it
was started with, so a client that loads it again selects the plan's
rendition itself. A plan with another set, or one that moves to the single
rendition, starts a new generation. The feature is attempt-sticky.

A stream token carries only the tracks' numbers, the default and the source
version, under the `transcode_subtitle_renditions_v1` or
`transcode_copy_fmp4_subtitle_renditions_v1` method, which binaries that
predate on-demand renditions refuse instead of rebuilding the stream with one
rendition. When this server rebuilds or moves a transport from a token, it
takes the renditions' names, languages and `FORCED` from the attempt's frozen
recipe if that lists the same tracks; a node that rebuilds a session from a
token alone names them `Track <n>`. Recipe cards keep the whole list.

An embedded `hdmv_pgs_subtitle`/PGS sidecar is lossless binary PGS at a `.sup`
URL with `application/octet-stream`; cached full-track responses support `HEAD`
and byte ranges. Text conversion is always WebVTT at `.vtt`, while lossless
ASS/SSA uses `.ass`. Converting an SRT moves each cue's `{\anN}` alignment
into WebVTT cue settings (`line`, `align`) and drops every `{\…}` override
block from the cue text; FFmpeg's SubRip decoder drops most of them too. A
suffix that does not match the selected track or a valid conversion is rejected
with `415` rather than returning bytes of a different type under the requested
extension.

Embedded text URLs return the complete track from source time zero by default,
including when playback starts at a resume position. Consumers that maintain a
sliding window may explicitly supply `position` (nonnegative source seconds)
and `duration` (positive seconds, at most 3600). They must request subsequent
windows themselves; HTTP EOF ends only the requested window. ASS remains a
complete script. PGS windows require `windowed=1` in addition to the window
parameters, and can begin with display sets from before `position` that the
screen at `position` needs. External and downloaded sidecars are always returned whole, with
their timing correction applied before any conversion (an `original=1` SRT
included) and `Cache-Control: private, no-cache`, since a correction changes
the bytes behind the same URL.

Complete embedded text and PGS extracts are cached by source file identity,
modification time, size, subtitle ordinal, and output format. Partial or failed
extracts are never published. Text cache misses stream while extracting; repeated
complete text requests reuse the finished artifact. A failed extraction returns
an error response before output begins, or aborts an already-started stream so
clients can distinguish failure from a complete track and retry.

---

## 9. Plan identity

The server mints both identifiers. **Clients treat both as opaque, case-sensitive
tokens and never implement either identity algorithm.** Their wire prefixes and
lengths are validation syntax, not a derivation recipe.

`plan_id` identifies the server's playback decision. It is stable when the same
attempt produces the same source, delivery, recipe, tracks, subtitle mode and native identity,
transformations, applied quirks, and recipe revision. A change to any of those
inputs produces a different identity.

`plan_attempt_key` is the replan loop guard for a plan as attempted on one output
route with a set of client-reported local mutations. The server canonicalizes
order-insensitive inputs internally. The client:

1. stores the exact key from `playback_plan.plan_attempt_key`;
2. echoes it unchanged as `plan_attempt_key` when reporting that plan;
3. adds the unchanged token to `attempted_plan_keys` after the plan fails; and
4. never case-folds, parses, truncates, hashes, or synthesizes a replacement.

`internal/playback/testdata/protocol_v3/attempt_keys.json` contains opaque
cross-message vectors: a server-emitted token, the exact replan echo, and the
loop-rejection result. The generator computes the server token internally but
does not publish its preimage.

---

## 10. Quality

`playback_plan.available_qualities` is the menu. The client renders it and, on
selection, sends a `quality_change` replan with the entry's `label`. It does not
compute rungs.

`playback_plan.active_quality` names the entry the plan delivers,
so the client marks that row instead of re-deriving the planner's choice from
its own request. A rung that `quality_preference` named is active while the
plan keeps its resolution: by an encode a bandwidth cap or server limit may have
lowered, or by a source that already fits the rung. Otherwise an encode names the
rung of its own resolution class and bitrate, so a plain `1080p`, or a
`1080p-medium` that the client's decoder held, encoded at 720p and 2000 kbps
names `720p-medium`, and a lower version played unchanged names its
plain resolution entry. The field is absent when the plan delivers no entry: the
source plays unchanged, or a cap set the encode of a plain resolution or `auto`
between two rungs. The client
marks Auto while the session's preference is `auto`, whatever `active_quality`
says. Servers that publish the field advertise `plan_active_quality_v1`; without
that feature an absent field says nothing.

The menu lists only fixed rungs. The source is not an entry,
because `auto` already returns to it. Transcode rungs are added below the source resolution
class, plus at the same class when they reduce bitrate, and only when HLS is
available to the client, transcoding is enabled, the viewer's account may
transcode video (`transcode_allowed`; admission still enforces it), and 4K
transcoding is permitted
for a 4K-or-higher source. A source falls under that policy when its catalog
resolution label reads `2160p`, `4k`, `uhd`, `4320p`, or `8k` (case- and
whitespace-insensitive), its probed width is at least 3840, or its probed height
is at least 2160. HDR plans additionally require
at least one enabled tone-map policy. A source-preserving HDR plan advertises
those lower rungs without probing an executor; selecting one performs the lazy
capability validation during the quality-change replan. The published ladder
uses compound labels so each menu selection pins both a resolution class and a
bitrate:

When a planner terminal permits media-version fallback, start and replan order
same-edition candidates with non-4K versions first, then continue through the
remaining candidates until one produces a plan. A refused lower-resolution
candidate therefore does not hide a later 4K version that can direct-play or
remux without video encoding. If no alternate plays, start and replan report
the refusal and retryability of the file that triggered the alternate search.
On a replan this can be the mounted version. If the planner tries that file
again without a lower version, the final attempt determines the refusal.

Playback uses the same edition alias groups as the native catalog. It checks
the viewer's live, authorized file inventory and stored durations before
choosing a new alias source. Grouping adds no media probes. When an automatic
alias fallback plays a different file, the requested file remains the
remembered choice so a later Auto start can use it on a faster connection.

A 4K version whose 4K transcoding is disabled takes its lower qualities from a
lower-resolution version instead, when the item has one and the request allows
version fallback. With 4K transcoding allowed, the same holds while
`playback.prefer_lower_version_transcode` is on (the default), except that the
4K rungs above the lower version's class stay on the menu and transcode the 4K
version. The menu then lists the
first non-4K version in fallback order at its plain resolution class (`1080p`
or `720p`, with that version's height and bitrate; omitted when the version is
taller than its class or the requested version is not taller than it), and the
rungs a transcode of that version can serve. When that version cannot play and
the fallback adopts a later non-4K version, the plan it returns describes the
version it adopted.
Choosing any of them refuses the 4K source, so the fallback plays the lower
version: unchanged for its plain label or a rung it fits, transcoded for a lower
rung. `auto` returns to the 4K version unless a bandwidth estimate, cap or
device limit needs a lower quality; that reduction also comes from the lower
version, transcoded to fit, rather than the 4K source at original quality.
When no version can play the reduction, the 4K version plans as though it had
no lower version. If that final attempt fails, its refusal replaces the
`no_alternate_version` refusal that sent playback to the lower version.

The menu stays the same while the lower version plays. It
needs HLS and transcoding enabled on the server; otherwise the menu stays as
it was. With transcoding off, for the server or the viewer's account, a source
that needs a transcode is refused with `transcoding_disabled`, and the
alternate-version fallback plays a version the device plays as it is, when
there is one. When the viewer's account may not convert audio either (video
and audio transcoding both off, the case session admission refuses), the
planner passes over every route that converts audio, including a surround
bitstream conversion. A version with no other route is refused with
`audio_transcoding_disabled`, and the fallback looks for a version whose
audio the device plays as it is. Once a version is skipped for this reason,
the replacement must match the selected track's primary language when
known. An untagged track cannot establish a match. This also applies
when Auto searches for a smaller copy.

| label | display_name | height | kbps |
| --- | --- | --- | --- |
| `2160p-high` | 4K High | 2160 | 40000 |
| `2160p-medium` | 4K Medium | 2160 | 20000 |
| `2160p-low` | 4K Low | 2160 | 10000 |
| `1080p-high` | 1080p High | 1080 | 10000 |
| `1080p-medium` | 1080p Medium | 1080 | 6000 |
| `1080p-low` | 1080p Low | 1080 | 3000 |
| `720p-high` | 720p High | 720 | 4000 |
| `720p-medium` | 720p Medium | 720 | 2000 |
| `720p-low` | 720p Low | 720 | 1500 |
| `480p` | 480p | 480 | 1500 |
| `480p-low` | 480p Low | 480 | 800 |
| `360p` | 360p | 360 | 300 |

`480p-low` and `360p` let Auto lowering reach a 500 kbps link.

A rung below the source resolution class is always useful. At the source's own
class, a rung is published only when it undercuts the source bitrate; a 25.2
Mbps 4K file therefore offers 4K Medium and 4K Low but not a pointless 40 Mbps
4K High encode. A source's class is the smallest one whose bounds hold both
dimensions: 480p up to 854x480, 720p up to 1280x962, 1080p up to 2560x1440,
2160p up to 4096x3072, and 4320p up to 8192x6144. These are the scanner's
buckets for the catalog's resolution label. Cropped and cinema-aspect encodes
therefore keep their labelled class: a 1918x872 file is 1080p, and a 3840x1540
UHD source retains its native dimensions on a 4K bitrate step instead of being
upscaled to 2160 lines. An 8K source sits above every rung, so its 4K rungs
scale it down to 2160 lines.

Compound rungs are strict resolution/bitrate selections. A bandwidth cap can
clamp their bitrate but does not silently demote their resolution. Plain labels
remain accepted for stored/default preferences and size their output like
`auto` below, except under a cap: a plain label keeps its resolution while
`bandwidth_cap_kbps` reaches the lowest rung of that resolution and lowers only
the bitrate to the cap, so `1080p` under a 3000 kbps cap encodes a 1920x1080
source the same way as `1080p-low`. The plain label still fits a cropped source
into its class's box as `auto` does (a 3840x1600 source is 1920x800), where the
compound rung keeps 1080 lines. Below every rung of its resolution it steps down
to the tallest resolution whose lowest rung the cap reaches, or to 480p at the
cap when none does.

`auto` is best-effort direct play. It sends the source as-is unless the device
rules it out, through a `max_resolution` below the source or decode
capabilities the source does not fit, or the source's bitrate exceeds 80% of a
measured `bandwidth_estimate_kbps`. A source that fits that budget is sent as-is
at any resolution; the estimate only lowers a source the link cannot carry.
Without an estimate `auto` assumes the link can carry the source. `metered` is
accepted from older clients and ignored: a client on a cellular link sends its
cellular quality as `quality_preference` and `bandwidth_cap_kbps` instead. A
fixed rung or plain resolution never reads the estimate, so a viewer who wants
the source whatever the estimate says picks a resolution. `original` used to be
that choice; it is now an alias of `auto`.

A source over the estimate's budget is re-encoded at the class that 80% of the
estimate earns on the shared bitrate ladder ([quality-ladder.md](quality-ladder.md))
for the source's frame rate. Under `auto`, a source over `bandwidth_cap_kbps` is
re-encoded at the tallest class whose class bitrate (below) fits within the cap,
with no headroom and whatever the frame rate: a 6000 kbps cap earns 1080p at 6000 kbps,
and a cap between two classes earns the lower one. A source of unknown bitrate
counts as needing its class's full bitrate against an estimate, and is always
re-encoded under a cap, since it cannot be shown to fit. A source whose bitrate
the estimate and cap allow is sent as-is, even when it is wider than the 16:9
box (a 2560x1080 film). Otherwise automatic and plain-label targets fit the
source into the earned class's 16:9 box, so a 3840x1600 film at the 1080p class
streams at 1920x800 and a 2560x1080 film at 1920x810, and encode at the class
bitrate: 20000 kbps for 2160p, 6000 for 1080p, 2000 for
720p, 1800 for 540p and 1500 for 480p, never above the estimate's 80% budget or
the cap. Under an estimate, `auto` instead uses its 80% budget, up to the
bitrate of the class's highest menu rung (40000 for 2160p, 10000 for 1080p,
4000 for 720p, 1500 for 480p, and the class bitrate for 540p), and fits the AAC
track and container inside that budget too: 95% of it for both tracks, a quarter
of that for AAC (at least 64 and at most its usual bitrate) and the rest, at
least 64, for video. When a budget or cap leaves AAC less than 192 kbps, the
usual stereo bitrate, a surround source is encoded as stereo. Every automatic
encode, with an estimate or without, stays within its class's highest menu rung,
a conversion at the source's own size included, except on the local network with
no estimate and no cap, where a conversion or burn-in keeps the source's bitrate.
A transcode also never targets more than the source's own bitrate,
counted in the output codec (H.264 for a scaled encode, or HEVC for any encode
when the planner chooses HEVC).

`bandwidth_estimate_kbps` is optional and is the client's belief about its
link, not a promise. An absent estimate removes the bandwidth term, so `auto`
plans from the device and the source alone, except that the
server puts the connection's stored reading in for a `buffering_quality_v1`
client (see [Buffering quality](#buffering-quality-native-v2)); a client should omit the
field rather than send a hint it knows is clamped, such as a browser's
`navigator.connection.downlink`, which Chromium caps at 10 Mbps. Clients that
can measure use the bandwidth probe ([playback-api.md](../playback-api.md#bandwidth-probe)).

A transcode is a single HLS rendition, so the player cannot step down on its
own. A client on `auto` whose playback keeps rebuffering sends a
`quality_change` replan that keeps `quality_preference: "auto"` and lowers
`bandwidth_estimate_kbps` below the bitrate that stalled; the planner then
re-runs `auto` against the lower estimate. With slow-link evidence the replan
also carries `bandwidth_estimate_source: "observed_rebuffer"`, and the server
records a learned limit (see [Buffering quality](#buffering-quality-native-v2));
without it the replan has no source and records nothing. The web player also
sends the source for media the browser loads itself, which the player cannot
measure. The [buffering-quality design](../design/2026-10-17-buffering-quality.md) defines
when every client does this: after two stalls of at least a second within two
minutes, or one stall of six seconds. Stall time in the first ten seconds of a
plan does not count, and buffering caused by a seek, pause or source reload is
not a stall. A replacement adopted before the attempt has played is not a
reload: it is part of the start, under the start's ten seconds. Until a plan of
the attempt has played, a client lowers only when it measured the plan's media
arriving more slowly than its delivered bitrate; otherwise the start runs on to
its deadline and the failure path, so a version that cannot start for another
reason does not drive Auto and the learned limit down. Clients send
70% of the delivered bitrate, so the next stream
targets about 56% of the one that stalled, with the throughput the stalled plan
measured as `observed_throughput_kbps` when they have it (the server takes the
lower figure), and repeat that estimate on their own later Auto replans for the
rest of the playback attempt. When the plan that
follows is no lower, they leave that plan alone for five minutes rather than
replan in a loop. Buffering while media requests fail or while the device is
offline is an outage for the reconnect path and never counts toward a
downshift, and so does a wait in which no media request has received data for
4 seconds on progressive delivery, or 15 seconds on HLS, where the server holds
a segment request silent while it produces the segment. A media request is failing when it errors or cannot connect; a
request that keeps receiving data is never failing, however slow.

Registry availability is deliberately *not* consulted when building the menu: a
capability check there could trigger lazy node fetches that a source-preserving
start must never pay for. A rung whose toolchain turns out to be missing degrades
to a retryable terminal at replan time instead.

Audio-only sources publish no rungs, since quality rungs are a video concept.

`quality_preference` accepts `auto`, the legacy `original` (aliases `source`,
`max`), which means `auto`, the
plain `2160p` / `1080p` / `720p` / `480p` values with their obvious aliases
(`4k`, `uhd`, `fhd`, `hd`, `sd`), and the labels in the table above.
An unrecognized value normalizes to `auto` and the response carries the
`quality_preference_normalized` warning rather than an error.

---

## 11. Transformations

A transformation is a named, versioned media operation with claims attached.

| Name | Executor | Recipe version | Promises | Claims |
| --- | --- | --- | --- | --- |
| `audio_to_aac` | `server` | `4` | — | `audio_decode` |
| `audio_to_eac3` | `server` | `1` | E-AC-3 5.1, 48 kHz, 640 kbps | `audio_decode` |
| `audio_to_ac3` | `server` | `1` | AC-3 5.1, 48 kHz, 640 kbps | `audio_decode` |
| `video_to_h264` | `server` | `2` | `sdr` output | `h264_decode` |
| `video_to_hevc` | `server` | `1` | `sdr` output | `hevc_decode` |
| `hdr_to_sdr_tonemap` | `server` | `1` | limited-range BT.709 `sdr` output with HDR metadata removed | `hdr_metadata_removed`, `sdr_bt709_output` |
| `server_dv7_to_hdr10` | `server` | `2` | `hdr10` output | `dolby_vision_metadata_removed`, `hdr10_base_layer_preserved`, `enhancement_layer_discarded` |
| `server_dv7_to_dv81` | `server` | `1` | `dolby_vision` Profile 8.1 output | `profile7_rpu_converted_to_profile81`, `hdr10_base_layer_preserved`, `enhancement_layer_discarded` |

`server_dv7_to_hdr10` recipe version 2 removes a single-track Profile 7
enhancement layer (NAL unit type 63) with `filter_units` as well as the Dolby
Vision RPUs with `dovi_rpu`. An executor on recipe 1 is never offered a recipe 2
plan, and a copy started under recipe 1 cannot be reopened on an upgraded
executor, so that session replans.

`server_dv7_to_dv81` carries a single-track Profile 7 source (its DOVI
record lists RPUs, enhancement layer and base layer in the copied track) as
Profile 8.1 over an fMP4 HLS copy remux, ranked after native playback and the
client-side `client_dv7_to_dv81` and before `server_dv7_to_hdr10`. FFmpeg only
removes the enhancement layer (`filter_units=remove_types=63`, `-strict
unofficial` so the DOVI record is written); the session then rewrites each
segment as it is first served: `init.mp4`'s Profile 7 `dvcC` becomes a Profile
8.1 `dvvC` (compatibility id 1), and every RPU is converted as dovi_tool's mode
2 does (a FEL's mapping is reset to identity). A filler-data NAL placed before
each converted RPU takes up the bytes it saved, so no sample or box changes
size; an RPU that cannot be converted becomes filler and that frame plays its
HDR10 base layer. The output keeps the `hvc1` sample entry: some players (LG
webOS) drop to HDR10 for `dvh1`. There is no MPEG-TS or progressive form.

`video_to_hevc` encodes 8-bit SDR HEVC. The planner chooses it over
`video_to_h264` only when `playback.allow_hevc_encoding` is on and the client's
HLS delivery lists HEVC and can decode that output.

`video_to_h264` and `video_to_hevc` deinterlace frames flagged as interlaced in
SDR transcodes:

- CPU-decoded streams and SDR VideoToolbox (whose decoded frames land in system
  memory without `-hwaccel_output_format`) run `bwdif=mode=send_frame:deint=interlaced`.
- NVENC/CUDA hardware-decoded streams run `bwdif_cuda=mode=send_frame:deint=interlaced`
  (falling back to `yadif_cuda=mode=send_frame:deint=interlaced` when `bwdif_cuda`
  is absent or fails its probe) on GPU-only graphs, and CPU `bwdif` after
  `hwdownload` on subtitle burn-in graphs that already download to CPU.
- VAAPI and QSV hardware-decoded streams run `deinterlace_vaapi=rate=frame:auto=1`
  on the VAAPI surface before scaling, `overlay_vaapi`, `hwdownload`, or
  `hwmap=derive_device=qsv`, but only when the catalog flags the source's video
  track interlaced or has no video track for it.
- `bwdif`, `bwdif_cuda`, and `yadif_cuda` emit one output frame per input frame
  and pass progressive frames through unchanged, so they also run on sources
  the catalog does not flag. `deinterlace_vaapi` instead copies every
  progressive frame through a VPP pass, and holds back the reference frames its
  driver asks for, so each FFmpeg run loses that many frames at its start or
  end. The catalog flags a track interlaced only when the probe reports an
  interlaced field order, so on VAAPI and QSV a source whose field order is
  unknown is not deinterlaced.
- The skip travels as `source_video_progressive` in frozen recipes, recipe
  cards, stream tokens, transcode-node start requests, and download prepare
  requests. A request without it keeps `deinterlace_vaapi`. Download execution
  fingerprints leave it out, so existing artifacts keep their keys.
- Hardware deinterlace filters are probed per FFmpeg binary, device, and surface
  bit depth; when a build or driver lacks them, GPU-only graphs skip hardware
  deinterlacing (and VAAPI/QSV text burn-in falls back to CPU `bwdif` after
  `hwdownload`) so startup never fails.
- Tone-mapped transcodes keep their frozen, preflight-verified conversion graphs
  without a deinterlacer.

The recipe versions did not change for this: an executor from before it serves
the same plans and differs in the pictures of interlaced sources and, on VAAPI
and QSV, in the frames `deinterlace_vaapi` holds back from sources the catalog
flags interlaced or has no video track for.

A CUDA-decoded NVENC transcode, tone-mapped or not, ends its graph with
`scale_cuda` at a fixed output size and passes `-noautoscale`. When the CUDA
decoder replaces its frames context mid-stream (a switch between 8- and 10-bit
HEVC, or a new resolution), FFmpeg rebuilds the graph and would otherwise
append a software scale that cannot take CUDA frames, so the run fails at the
same frame on every restart. The size is the target height with the width
`w=-2` derives from the source aspect, or the source size when there is no
target height; frames that already have it pass through untouched, and a
frame of a different shape is stretched to it, as FFmpeg's own scale would.

- The size comes from the catalog's coded size of the source's first video
  track, which travels as `source_video_width` and `source_video_height` in
  frozen recipes, recipe cards, stream tokens, transcode-node start requests,
  and download prepare requests. Download execution fingerprints leave them
  out, so existing artifacts keep their keys.
- A request without the size, CPU decode (FFmpeg rotates those frames by a
  display matrix the catalog does not record), and a software encode behind a
  GPU graph keep FFmpeg's automatic scale.

`audio_to_aac` recipe version 4 treats the selected source channel count as a
byte-affecting input, as version 2 began doing, and passes every AAC encode,
remuxes included, through `aresample=async=1` so it keeps a continuous sample
clock (version 3 did this for the stereo downmix only). When a source with more than two channels is encoded to
stereo, FFmpeg first rematrixes it to stereo, then applies up to 6 dB of input
gain through a limiter with a -2 dBFS sample ceiling. Mono output, surround
output, stereo sources, and copied audio do not use the boost.

`audio_to_eac3` and `audio_to_ac3` serve the surround bitstream conversion
(`decision_reason: surround_bitstream_conversion`). A client that would decode a
track with more than two channels to PCM may lose its surround channels: an
Android TV's own HDMI/eARC output commonly mixes app PCM to stereo, and Android
cannot tell that mixer from one that carries multichannel PCM. When the client
attests `exact` audio evidence and `layout_aware_passthrough`, its sink
validates E-AC-3 (preferred) or AC-3 at six channels with a `5.1` layout, and
the sink does not validate the source codec, the planner prefers a copy-video
`server_remux_hls` that converts the selected track to 5.1 in the first of
those codecs an HLS executor offers. This route ranks ahead of the original
file. The
plan claims passthrough for the converted codec and carries an
`audio_converted` warning. Only routes that keep the original picture and
subtitle presentation qualify: the source quality with no server bitrate cap,
the native dynamic range, no Dolby Vision Profile 7 handling, and the same
subtitle mode and claims as the original route. When no executor offers the recipe or the client already attempted the
plan, the planner returns the route the conversion improved on. When session
admission or route preparation refuses the conversion on a start or replan,
the server re-plans once without it; the refused start's session records no
watch history. A seek reanchor keeps its frozen recipe and reports the refusal
instead. A device whose mixer does carry
multichannel PCM therefore trades lossless PCM for E-AC-3 5.1 on codecs its
sink cannot take; a sink that passes the source codec through is unaffected.

Recipe 2 is fenced at every byte-producing boundary during a rolling upgrade.
Token-based proxy remuxes use `/stream/remux/audio-v2/{token}`; Jellyfin-compatible
progressive and HLS media use the corresponding literal `audio-v2` path segment.
Legacy handlers reject a recipe-2 session, current handlers reject an ordinary
session on the versioned path, and old routers do not match the extra segment.
Jellyfin HLS keeps the versioned URL whenever any selectable audio track is
surround, because an in-player track switch does not request a new playlist URL.
Direct-file and subtitle routes are unchanged because they never execute this
audio recipe.

Jellyfin HLS remuxes that copy both video and audio use the literal `remux-v1`
path segment instead (`/Videos/{id}/remux-v1/...`). The segment freezes copy
semantics for the life of the negotiation: old routers do not match it, current
handlers reject a copy session on an unversioned or `audio-v2` path and any
other session on the `remux-v1` path, and an audio switch to a track outside
the negotiated copy allowlist (same codec, same channel layout, accepted by the
device profile for fMP4) is rejected before any local, remote, or durable state
changes — the playlist and `EXT-X-MAP` URLs never change, so a switch that
alters the copied bytes' shape would require a new PlaybackInfo negotiation.
Because compat sessions are shared as one durable JSON document that every
mutation rewrites whole, the compat session structs preserve JSON fields they
do not declare; a binary that predates that envelope can still erase
newer-generation fields (such as the remux flags) during the single rolling
deploy that introduces them.

A Jellyfin HLS remux that strips Dolby Vision to its HDR10 base layer uses the
literal `remux-dv-v1` segment for every audio mode, taking precedence over
`remux-v1` and `audio-v2`. An older binary would keep the strip flag without
acting on it and copy Dolby Vision to a client that rejected it; its router has
no handler for this segment, so the request fails instead. Current handlers
reject a strip session on any other path and any other session on this one.

A remote start carrying source-channel facts is valid only for the exact AAC
stereo shape and must echo the current recipe version (4) after FFmpeg reaches readiness. The
caller stops a job that omits or contradicts that receipt. Shared reconstruction
cards use a versioned audio envelope that older readers reject, while live
session updates preserve codec, source/target channels, bitrate, and the
transcode decision as one recipe. A failed Jellyfin audio switch restores the
prior durable selection and executor facts so the same client report can retry.
Prepared downloads persist the audio recipe version and use `audio_v2_*` queue
states that pre-v2 API workers cannot claim or publish as ready. The multi-track
prepared layout (every audio track, plain-text subtitles as MP4 timed text,
ASS/SSA and PGS as manifest sidecars) is a
separate `track_recipe_version` with `tracks_v1_*` queue states that outrank the
audio and tone-map families. Its per-track plan travels in the prepare request
and execution fingerprint; only transcode nodes advertising the
`prepared_tracks_v1` transport feature receive it, and an older node's legacy
receipt is rejected.

They are advertised only if an eligible executor actually has the required
capability. The ordinary FFmpeg feature probe is cached; the more expensive
tone-map smoke probe is lazy and cached by binary, backend, and device:

| Transformation | Probe |
| --- | --- |
| `server_dv7_to_hdr10` | `ffmpeg -bsfs` contains `dovi_rpu` and `filter_units` |
| `server_dv7_to_dv81` | `ffmpeg -bsfs` contains `filter_units` |
| `audio_to_aac` | `ffmpeg -encoders` contains an `aac` encoder and bounded silent-frame smoke tests execute the exact timestamp-normalisation graph (stereo input) and stereo-downmix limiter graph (5.1 input) |
| `audio_to_eac3`, `audio_to_ac3` | `ffmpeg -encoders` contains the `eac3` / `ac3` encoder and a bounded silent-frame smoke test encodes 48 kHz 5.1 at 640 kbps into fragmented MP4 |
| `video_to_h264` | `ffmpeg -encoders` contains any of `libx264`, `h264_qsv`, `h264_vaapi`, `h264_nvenc`, `h264_videotoolbox` |
| `video_to_hevc` | `ffmpeg -encoders` contains `libx265` and a bounded one-frame `libx265` 8-bit SDR encode succeeds; the transcode backend probe validates a hardware HEVC encoder before that backend is selected |
| `hdr_to_sdr_tonemap` | A bounded decode → BT.709 H.264 encode succeeds for the advertised PQ, BT.2100 HLG, legacy HLG, BT.709 SDR-base, and/or BT.2020 SDR-base source kinds on the real software, VAAPI/QSV, or NVENC executor. The Dolby Vision kind is smoke-tested only on executors whose filter applies an RPU (`tonemapx`, `tonemap_opencl`, `tonemap_cuda`, each run with `apply_dovi=1`, and `libplacebo`, run with `apply_dolbyvision=1`), and the full-range PQ kind only on the software executor (`tonemapx` or the Hable fallback) |

The administrator inventory (`GET /api/v2/admin/system/hw-accel`, §2.1)
reports the union of currently eligible local and pooled executors;
`GET /api/v2/playback/capabilities` lists no transformations. The generic tone-map transformation does not reveal hardware
selection policy; the server freezes a validated executor into each accepted
recipe. Heterogeneous pools are filtered again at transport startup, and a stale
or older node advertisement is rejected instead of silently changing modes.
When its device list includes an Intel GPU (PCI vendor `0x8086` in sysfs), the
VAAPI executor tone maps HDR with `tonemap_opencl`, the graph QSV uses, and
hands the frames straight to the VAAPI encoder: Intel's `tonemap_vaapi` turns
HLG teal and inverted and crushes PQ midtones. FFmpeg maps VAAPI frames to OpenCL only on Intel, so a
non-Intel device in the same list fails the HDR smoke. When every device is an
AMD GPU (PCI vendor `0x1002`), the VAAPI executor tone maps HDR with
`libplacebo` on the GPU's Vulkan device: AMD's VAAPI driver refuses HDR input
to `tonemap_vaapi`. The frames are scaled on VAAPI, imported into `libplacebo`
as DRM PRIME frames, and returned to VAAPI as limited-range NV12 for the
encoder. A `dolby_vision` source is scaled by `libplacebo` instead, after it
applies the RPU. The driver has no `overlay_vaapi`, so subtitle burn-in
downloads the tone-mapped frames and composites on the CPU. A host without a
Vulkan driver for the GPU fails the `libplacebo` smoke and falls back to
`tonemap_vaapi`, which converts SDR bases only. Every other device list,
including a device whose vendor Silo cannot read, keeps `tonemap_vaapi`. The
executor advertises the selected filter. On AMD the two filters use the
same VAAPI graph for SDR bases. During one probe the fallback reuses a
successful SDR conversion on the same device and retries failed conversions.
Before comparing filters, Silo credits both with each SDR kind that passed
on every device. HDR results remain specific to each filter.

If a Vulkan conversion exceeds its command deadline, the probe keeps the
capabilities that passed. The next lookup after 15 seconds runs the checks
again. A deadline for the whole probe still invalidates the result. The API
sends `X-Silo-Accept-Tone-Map-Timeouts: 1` when it requests a transcode
node's [capability report](../transcode-node-api.md#capability-reports).
The live response lists the affected source kinds in
`X-Silo-Tone-Map-Probe-Timeout`. The header can repeat or contain a comma
separated list. It includes checks skipped after the opening PQ timeout and
excludes conversions the driver refused. A missing route is retryable for a
listed kind when policy allows hardware and no allowed route can play it.
The header stays out of the stored capability report and its hash.
Even if no tone mapping conversion passes, the worker sends this header
and reports independently verified features such as prepared tracks and
audio boost. It advertises HDR to SDR conversion only after a route passes.

The early retry applies only to tone mapping. During a retry, playback and
downloads can use the routes that passed, including software for a source
whose hardware conversion timed out. A worker can serve its existing
report to a new client while rebuilding it. The worker keeps a partial
Vulkan snapshot for at most 15 minutes. A configuration change or manual
probe invalidates it sooner. A failed rebuild cannot extend its lifetime.
The API and download manager each start their own cache interval when
they receive a report.

Dolby Vision compatibility IDs `1` through `6` resolve to their declared
standards-compatible base layer: `1` and `6` are PQ, `2` is BT.709 SDR, `3` is
legacy BT.709-gamut HLG, `4` is BT.2100 HLG, and `5` is BT.2020 SDR.
Every executor can convert that base layer, and for every source but Profile 8.1
that is what it converts, not the picture the stream's RPU describes. Left at
their default, the `silo_tonemap` filters, `tonemap_opencl` and `tonemap_cuda`
reshape an HDR base through any single-layer RPU, `tonemap_opencl` only on some
GPU models, so their graphs set `apply_dovi=0`, and `libplacebo` does the same,
so its graph sets `apply_dolbyvision=0`; `tonemapx` reshapes only through a
Profile 5 style RPU and keeps its default.

Profile 8 with ID `1` (Profile 8.1) whose base is limited-range PQ also applies
the RPU when the executor's filter is `silo_tonemap`, `silo_tonemap_opencl`,
`silo_tonemap_cuda`, `silo_tonemap_vt` or `libplacebo`: their graphs set
`apply_dovi=1` or `apply_dolbyvision=1`. A stream that turns out to carry no RPU
converts as HDR10. When only some frames lack one, FFmpeg's HEVC decoder repeats
the last RPU on them. A full-range base (`pq_full_range`) and the other filters
keep converting the base layer, and so does a hardware or software executor
whose filter has not passed the `dolby_vision` smoke, so 8.1 plays on every
executor that converts HDR10. The executor decides this at each start from the
track it probes just before running (§11.1) and the cached inventories that
tested the device it runs on and have not expired. All of them must have passed;
without one it probes that device first. Seeks and restarts keep the decision.
The frozen source kind stays `pq` and the recipe version does not change, so a
node that predates the rule accepts the recipe and converts the base layer. The
`silo_tonemap` filters scale after the RPU. On AMD, VAAPI scales first, as it
does for HDR10, and `libplacebo` applies the RPU at the output size: the base is
already an HDR10 picture, and scaling after the RPU there took one 4K stream on
a Radeon 780M from 103 to 68 fps. Profile 7 stays on its base layer because its
RPU expects the enhancement layer, which the filters do not decode. Profile 8.4
stays on its HLG base and AV1 Profile 10.1 on its HDR10 base.

A plain HLG source resolves to BT.2100 HLG, or to the BT.709-gamut HLG kind
when its primaries and matrix are both tagged BT.709.
Profile 5 and ID `0` carry a base only the stream's RPU can map to PQ, so they
resolve to the `dolby_vision` source kind. Only executors that apply the RPU
advertise it: software `tonemapx`, `tonemap_opencl` on QSV and Intel VAAPI,
`libplacebo` on AMD VAAPI, and NVENC `tonemap_cuda`. VAAPI `tonemap_vaapi` and
VideoToolbox `scale_vt` cannot,
so a pool of those executors still refuses these sources with
`hdr_transcode_unsupported`. A source without an RPU, or with a declared absent
base layer, remains unsupported. Profile 5 is accepted from its configuration
record. ID `0` on any other profile says nothing about the base, so it is
accepted only when the stream is tagged PQ, and the decoded samples must carry
both the PQ transfer and Dolby Vision metadata; an untagged base can be plain
SDR, which the RPU path renders blown out. The `dolby_vision` kind is not part of an executor's
complete inventory, so a `tonemapx` build that refuses `apply_dovi` keeps its
other kinds cached. A `tonemap_opencl` or `tonemap_cuda` build that refuses it
converts no HDR kind, because their HDR graphs always set the option. A Vulkan deadline on
the `dolby_vision` smoke uses the same 15 second retry as other Vulkan
deadlines. Other transient Dolby Vision failures retry after five minutes.
A PQ base whose range is full (`pc`) resolves to the `pq_full_range` kind.
The range is the first decoded frame's `frame_color_range` when it is
explicit, and the stream tag otherwise (a track whose frame was not read
yet). A full-range bitstream under a limited-range tag is therefore
`pq_full_range`, and a limited-range bitstream under a full-range tag is
`pq`. Every other kind's graph declares limited-range input; this one keeps
each decoded frame's own range. Only the software
executor advertises it, because its `zscale` and `tonemapx` stages read that
range; the hardware filters have not been shown to, so a hardware-only policy
refuses these sources with `hdr_transcode_unsupported`. The software
executor's complete inventory includes `pq_full_range`. Its decoded samples
must carry an explicit range, so it always takes the sample check below. A
full-range HLG or SDR base remains unsupported. Missing,
reserved, legacy, or contradictory signaling
is only a candidate classification: the selected executor must successfully
decode and normalize samples near the beginning, midpoint, and end before the
first manifest is published. Positive and negative verdicts are cached against
the source revision, FFmpeg build, recipe, backend/device, and driver, so any
relevant change forces validation again.

An unavailable transformation is not silently skipped at plan time: it produces
its own terminal reason (`dv_conversion_unsupported`,
`audio_conversion_unsupported`, `video_conversion_unsupported`,
`hdr_transcode_unsupported`) so the client learns which conversion was missing
rather than seeing a generic refusal.

A client may advertise its *own* transformations in a delivery's
`transformations[]` with `executor: "client"` — Dolby Vision profile 7 → 8.1
conversion, for instance. The server accepts a client executor only when that
delivery is both `enabled` and `supported_on_device` **and** the request's
top-level `client_features` includes `client_video_transformations_v1`.
Duplicate `executor:name:recipe_version` triples are rejected. Client
transformations participate in plan identity exactly like server ones, so a
client that changes its transform version invalidates its prior attempt keys —
which is the intent.

Automatic work wholly owned by an original-file executor is not enumerated as
a transformation merely because it can include demuxing, local repackaging,
audio bridging, or display adaptation. Those operations do not give the server
a distinct selectable output recipe. Use a delivery claim for an executor
property; reserve transformations for named outcomes the server deliberately
selects and can describe in the plan.

### 11.1 Tone-map execution integrity

`hdr_to_sdr_tonemap` is the only transformation whose output is not derivable
from the plan alone: the same recipe run against a different executor, or
against bytes the catalog no longer describes, produces silently wrong pixels
rather than an error. These rules exist to make that impossible, and they bind
every executor — local FFmpeg, pooled transcode node, and prepared-download
worker alike.

**A frozen recipe carries every source fact its FFmpeg graph depends on.**
Source video profile and bit depth ride the frozen recipe alongside codec,
decode mode, duration, tone-map source kind, source revision, and Dolby Vision
provenance. A seek, restart, or reconstruct rebuilds from the frozen snapshot,
never from a later catalog row — a 10-bit hardware SDR-base recipe that dropped
its profile would degrade to an 8-bit assumption on reconstruct and change the
output. For the same reason a sidecar-only replan may reuse existing
audio/video bytes only when profile and bit depth are equal too; otherwise it
gets a new transport rather than old bytes under a new recipe.

**Every tone-map execution re-verifies the source immediately before it runs.**
Size, mtime, and content hashes are change signals, not proof that the executor
about to run sees the metadata the plan froze. So each attempt runs a bounded
FFprobe on the executor, normalized through the same `mediaprobe` path the
scanner persists with, and requires an exact match against the frozen
signature. A mismatch is permanent (the recipe is stale); an unavailable,
malformed, cancelled, or timed-out probe is transient and retryable. The two
must stay distinguishable across the local, jellycompat, and transcode-node
boundaries, and a frozen tone-map recipe is never replaced by a fresh plan
merely because its reconstruction failed. Verification runs for starts,
restarts, reconstructs, and prepared downloads — never for direct play, direct
stream, or an ordinary non-tone-mapped transcode.

**A tone-mapped reconstruction token is rejected by readers that predate it.**
Stream tokens for a tone-map transcode carry the `transcode_tonemap_v1`
play-method discriminator instead of `transcode`. Current readers map it back
to an ordinary transcode; an older binary in a rolling deployment rejects it
rather than reconstructing the HDR recipe without its tone-map stage.

**A remote prepared artifact is accepted only against its attestation.** A node
that advertised tone-map support can be replaced by an older binary before its
queued job runs, and an older decoder ignores the frozen recipe fields — so
artifact ID and size cannot prove the HDR source was tone-mapped. After a
successful encode the node publishes a receipt beside the artifact recording
the confirmed mode, output size, and a canonical fingerprint over every
transported byte-affecting field (the artifact ID is excluded: it is the
idempotency handle, not an encoding input). Publication is crash-ordered — the
output and its directory are synced before the receipt — so the receipt is the
commit record for bytes already on disk. Central accepts an artifact only when
every attested value matches its frozen request, and the expected size and
fingerprint travel through direct file targets and signed proxy claims too, so
a missing or mismatched receipt fails closed at delivery instead of serving
unverified bytes.

**Ambiguous Dolby Vision provenance fails closed.** Resolving a DV source for
tone mapping requires authoritative evidence that the configuration record was
present, that the base-layer compatibility ID was present, and that a base
layer exists. Profile 5 and compatibility ID `0` additionally need an RPU and
an executor that applies it (see the `dolby_vision` source kind above), and
incomplete provenance is refused rather than guessed at. Because a row written before the provenance columns existed decodes
to explicit `false` — indistinguishable from a source that genuinely has none —
the scanner records whether those keys were literally present, and a row that
predates them is reprobed once rather than trusted. A failed repair probe
preserves the previous technical metadata and leaves the probe timestamp empty
for a later bounded retry, so a legacy writer in a rolling upgrade can never
make an incomplete row look current.

---

## 12. Conformance

Three artifacts, in decreasing order of authority:

1. **`internal/playback/testdata/protocol_v3/`** — golden fixtures generated by
   `cmd/playbackfixtures` from the live server types. `make playback-fixtures`
   regenerates them; `make verify-playback-fixtures` fails CI if they are stale.
   Android and Apple CI vendor these and compare against them as **opaque
   expected output**. The direction of authority is inverted from where this
   protocol started: the server defines the contract and clients prove
   conformance, not the reverse. `conformance_matrix.json` covers the release
   train's evidence tiers, delivery fallback chain, replan operations and
   idempotency, quality ladder, audio-only route, HDR/Dolby Vision decisions,
   audio adaptation and exact-layout passthrough, text/bitmap subtitle policy,
   failure recovery, restart replay, capacity cleanup, output change, route
   event limits, opaque loop guard, and legacy-upgrade response in one
   generated cross-client corpus.
2. **`docs/design/schemas/playback-v3/`** — JSON Schemas for every wire body,
   with valid and invalid fixtures. Every bound mirrors a server validator, so a
   body these schemas reject is a body the server rejects.
   `internal/playback/contract` enforces that the schemas, the Go types, and the
   golden fixtures agree.
3. **This document** — the reasoning behind the above, and the normative source
   for anything the schemas cannot express (idempotency semantics, the timeline
   model, evidence-tier strictness, ordinal density).

A client that decodes the golden fixtures, echoes attempt keys byte-for-byte,
and round-trips a replan without computing an identity is conforming.

## Buffering quality (native v2)

`buffering_quality_v1` gates three optional start and replan fields. A client
lists the feature in `client_features` before it sends
`bandwidth_estimate_source` (`probe` or `observed_rebuffer`; either requires
`bandwidth_estimate_kbps`), `observed_throughput_kbps` (100 to 1,000,000, only
with `observed_rebuffer`) or `learned_limit` (`ignore` or `clear`). A request
without the feature neither records nor applies learned limits.

A learned limit is kept for the authenticated account, `X-Silo-Device-Id` and
connection. A request without a device ID neither records nor applies one. The
connection is the trusted network-access provider, `local` for a private or
loopback client, or an HMAC of the public IPv4 address or IPv6 /64 keyed by
the server secret. Raw public addresses are never stored. Rows are deleted 30
days after their last update and when the device's last registration on the
account is deleted, in either user store: forgetting the device and deleting a
profile check the account's registry after their delete commits.

Only a start or replan that the client sent with
`bandwidth_estimate_source: "observed_rebuffer"` on Auto records a limit.
Learned limit TTLs escalate across repeated stall episodes within a 6-hour
strike window (`20m` → `4h` → `24h`), with a 10-minute deduplication cooldown
so multiple step-downs within one outage keep the same strike count while
refreshing the lower limit and expiry. Only a first-strike limit can be cleared
automatically, by a recovery probe or by playback headroom; a limit on its
second or third strike holds until it expires, a **Test speed** result beats
it, or the viewer resets it. `observed_throughput_kbps` is the throughput
the plan that kept buffering received, timed from first byte to last as
`plan_summary` `throughput_kbps` is, even where the client sends no such
sample; the server plans with, and records, the lower of it and
`bandwidth_estimate_kbps`. An estimate without a source, which is how a
client repeats its kept step-down estimate on later replans, records nothing.
A seek reanchor reuses the playing recipe and a seek failure recovery replays
the stored start request; neither records nor clears a limit.

A stall the server's own transcode caused is not the link's. When a replan
would record an `observed_rebuffer` estimate while the playing transcode has no
lead over the client (the client has fetched every produced segment but at
most the newest), the encoder was slower than real time, as a heavy subtitle
burn-in can be, and the server plans the replan under the estimate but records
no limit. An encoder that keeps up runs ahead of the client up to the throttle
window, so a slow link leaves it far ahead. A transcode on the replica that
answers the replan is judged from its live session. A transcode on a remote
node is judged by that node, which the replica asks with the signed
`GET /transcode/{session_id}/output-bound` (see
[worker HTTP contracts](worker-http-protocol.md)); the node counts a segment
fetched when the relay that delivered it acknowledges it, so the answer is the
same whichever API replica or proxy relays the stream.

A segment counts as fetched once its download completed, output an earlier
FFmpeg generation left behind is no lead, and a client whose transcode is
restarting is waiting on the server. An FFmpeg that failed is judged like a
running one, by its output's lead over the client. A progressive remux has no
segment lead and is never judged bound.

When the answer is unknown, the stall counts as the server's and records
nothing: the replan found a node on the session's route unreachable (its
transcode node or its egress proxy, whatever the delivery), the node no longer
runs the transport, the read failed or took longer than two seconds, or the
session plays HLS but its transcode runs neither on the replica that answers
nor on a node, as while it is being rebuilt or when another API replica runs
it. A node older than the read answers it as unknown, so its transcodes teach
no limit until it is upgraded. Each is a
server-side fault that stalls a client on any link, as a node dying mid-stream
does. Skipping the record loses only memory, since the replan still plans under
the estimate and a slow link stalls and is learned again, while a wrong limit
lowers every file the device plays for a day. The read is made only for a
replan that would otherwise record.

An Auto start or replan without `bandwidth_estimate_kbps` plans with the
connection's current reading, the one `GET /api/v2/playback/connection`
reports, as a `probe` estimate, so a client that starts before it has read its
reading still plans under it. A request served over the direct path reads the
device's direct connection instead, and takes its reading only when that
connection holds a current probe: a `playback_sample` there raises the probe
but gives no estimate alone, because it is a lower bound and clients store a
direct probe only from a test the viewer starts. A seek replay keeps the stored
request, a
request with `learned_limit: "ignore"` gets no reading (a Cast start sends
`ignore` and no estimate, and the sender's reading is not the receiver's
link), and the reading is never recorded. Auto plans with the lower of the
request estimate and the unexpired limit, or the limit alone when the request
has none. Fixed qualities ignore the limit.
`ignore` plans without the limit, records nothing and leaves the limit
stored; `clear` deletes it before planning. The 80% margin and the
administrator and client caps still apply. When any estimate or learned limit
puts the source over budget and alternate versions are allowed, Auto first
tries versions of the same edition that fit and play without video encoding,
those that keep the source's dynamic range first, then the highest bitrate,
then a transcode; an unchanged source carries `quality_reduction_unavailable`.
This buffering search runs on a start, a `quality_change` or `output_change`
replan, and a `failure_recovery` that changes intent: `quality_changed` changes
the normalized quality or carries `learned_limit: "clear"`;
`output_route_changed` changes `output_context_id`; or `audio_track_changed`
or `subtitle_track_changed` changes the corresponding selected track. Explicit
`track_change` replans, seeks and recoveries without an intent change do not run
this search. A plan that the stored limit actually lowered adds
`bandwidth_limit: {kbps, source: "observed_rebuffer", expires_at}`. The server
plans the same start or replan again without the limit, and without an
`observed_rebuffer` estimate the request carries, with the connection's reading
in its place and the same version search, and keeps the field only when that
plan sends more, so a version that compatibility or the reading alone picks
carries no field. A replan that starts from the version playing and stays on it keeps the
field when the plan it replaces had it.

`playback_plan_summary_v1` advertises the `plan_summary` route event. It adds
`played_ms`, `stall_count`, `stall_total_ms`, `stall_longest_ms`,
`delivered_kbps`, `buffering_mode`, `buffering_action` and `throughput_kbps`
to the diagnostics allowlist; `connection_recovery_v1` adds `headroom_kbps`
and `clean_played_ms` for post-stall recovery; the existing
`bandwidth_estimate_kbps` key reports the requested estimate. `throughput_kbps`,
the rate the plan's media arrived at, becomes the connection's `playback_sample`
when it is higher than the kept one or the kept one has outlived the reading
lifetime; a **Test speed** result (`manual: true`) clears it. When a trusted
single-entry plan reports `headroom_kbps` and `clean_played_ms >= 120000`, the
server, before it answers, clears an active first-strike learned limit (keeping
strike history) and replaces a stale sub-target settled probe with a lower
bound at `headroom_kbps` measured now, for each constraint that predates the
server-anchored clean interval (`observed_at` or `measured_at <=
min(now(), plan_end_at) - clean_played_ms`) and is outgrown (`headroom_kbps >=
ceil(constraint_kbps * 1.25)`). The
[Playback API](../playback-api.md#buffering-quality) defines the clean window,
which starts over at adoption, a counted stall, a viewer's pause (not the
media's end) and its resume, and an outage's start, and the segment rule for
`headroom_kbps`. Clients send a
summary when a plan stops playing, whether it was replaced, stopped or failed,
and send the ending plan's summary before the next start. A start and a
connection read wait up to 1000 ms in total for the summaries in flight. A
summary whose `event_id` is already recorded is not applied again; one the
server recorded but could not queue is finished before the server answers. A newly inserted summary becomes its connection's
latest and feeds `silo_playback_stall_ratio{client,delivery}` and
`silo_playback_buffering_actions_total{mode,action}`; a retried event counts
once. The delivery is the reported plan's, read from the stored start or replan
response, not its replacement's; an unresolvable plan reports `unknown`.

A `plan_summary` may carry the optional diagnostic `stall_basis` with the value
`playing`: stall time counts only while the player is trying to play, so a
start the player leaves paused, as when the browser refuses autoplay, ends its
wait uncounted, as a pause does. The server keeps the key as sent. A newly inserted `first_frame`, `plan_failed` or
`plan_summary` event, or a server route event that carries a route snapshot (the
start and replan events), also updates the plan's outcome row, which the admin
Problems view reads; a retried event updates it once.

The connection endpoints, probe results and the admin view are in the
[Playback API](../playback-api.md#buffering-quality). The
[buffering-quality design](../design/2026-10-17-buffering-quality.md) and its
shared conformance vectors define the client controller.
