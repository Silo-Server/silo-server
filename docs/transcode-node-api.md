# Transcode node throttle contract

The API server resolves `enable_transcode_throttle` and
`transcode_throttle_seconds` before starting remote HLS playback. The
`POST /transcode/start` request carries `throttle_seconds`: zero disables
throttling; a positive value sets the forward buffer in seconds. Configured
positive values below 60 seconds are clamped to 60, and invalid configured
values use the 300-second default. Negative request values return HTTP 400.

The start response echoes `throttle_seconds` after arming the throttler.
When throttling is enabled, the API rejects a missing or mismatched echo and
stops the rejected remote transport. Disabled requests remain compatible with
nodes that omit this field. Throttling is on unless an administrator turns it
off, so update transcode nodes before the API servers that require this
attestation.

Recipe cards and signed reconstruction claims preserve the resolved threshold.
Remote reconstruction and FFmpeg restarts re-arm the same policy. Local native
and Jellyfin compatibility playback share the settings resolver. Playback
expiration closes owned transports; process shutdown drains local FFmpeg
sessions, cancels and waits for active progressive remux requests, and refuses
new HLS or progressive-remux admission after the drain begins.

By default, copy-video playlists retain actual FFmpeg fragment durations. A
complete playlist inferred from source keyframes is not safe in that mode:
restarting the HLS muxer can change its cut schedule, giving an existing segment
URL different content. Clients seeking outside the produced window must
negotiate a new playback transport at the requested source position.

The experimental `playback.copy_keyframe_playlist` server setting, off by
default, adds a keyframe-planned mode. With it on, a fresh copy-video
`POST /transcode/start` carries `keyframe_playlist: true` and the node echoes
`keyframe_playlist: true` in the start response; the API rejects a missing echo
and stops the transport. The echo confirms the node understood the request, not
that it planned. `keyframe_planned: true` in the response reports that the
session serves the plan. The API records it in the session's recipe, and a
Jellyfin audio switch restarts a session planned from the beginning at the
beginning again so the node plans the same segments. Any other copied session
restarts at the playback position, and an encoded one at the start of the
segment that holds it. Older nodes omit the field, which reads as FFmpeg's
playlist. A copy serves one complete playlist planned from the source's
keyframes only when it starts at the beginning of the source, or resumes at a
resolved copy seek anchor (`copy_seek_anchor_resolved` with a positive
`stream_origin_seconds`) that a single keyframe within 0.1 seconds before it
fits, the duration is known, the keyframe index exists and records where the
video ends, the plan fits within the synthetic playlist's 50,000-segment limit,
and the node can record the plan in the session's output directory. Any other
copy keeps FFmpeg's playlist. A resume's plan starts at that keyframe, so its
segment numbers and boundaries differ from FFmpeg's playlist. A node that plans
a resume answers `keyframe_plan_resume: true`, which the recipe records. A
start that carries `keyframe_plan_resume: true`, a move of that resume to
another node, must plan it again or fails, and the API rejects a node that
doesn't echo it. A rebuilt resume whose recipe lacks
it keeps FFmpeg's playlist. The plan comes from the Cues, which the node checks against
only a few clusters. A keyframe-planned copy has FFmpeg cut at every keyframe and
joins those groups into the planned segments, so it can restart anywhere and
still produce them. A group that starts where the plan has no keyframe, or a
planned keyframe FFmpeg doesn't cut at, stops that run with a transcode failure,
and later playbacks of that file version on that process keep FFmpeg's
playlist, until the file changes or the process restarts. While FFmpeg is
running, a request for a segment up to 10 past the last one assembled waits for
the copy to get there. Any other missing segment restarts FFmpeg at the keyframe
before that segment. Assembled segments outlive the restart unless the audio
changes. The session's recipe keeps the position its first run started from,
the beginning or the resume's, so a rebuilt session plans the same segments.

A node reports a planned session's timeline as `keyframe_plan_timeline` in
the start response, in seconds: the offset its runs use, which a ready start
has (a moved session's is the one its start carried). The API records it with
`keyframe_planned` in the session's recipe and its stream token; a session the
API runs itself records its own. When the API moves a planned transport to
another node, the start request carries `keyframe_plan_timeline`, so the new
node's plan shifts every run onto that timeline instead of letting its own
first run set it, and its segments line up with the ones the player already
has. The API refuses a node that answers the move without `keyframe_planned`,
or without the carried timeline, as it refuses one that drops another
attestation: such a node serves FFmpeg's playlist under the planned one the
player holds, or segments a B-frame delay off. Older nodes ignore the request
field and omit the response field, so a session that recorded a timeline
can't move to one. A node that cannot rebuild the recorded plan responds
to `POST /transcode/start` with 410. The API tries other executors after
that refusal or a missing playlist echo. A temporary failure reading the
index returns 503 from the node and keeps the move retryable, even if a
different candidate refused the plan. The API tries up to eight executors
per move. If another candidate remains, the segment request gets a retryable
502. If every candidate refused the plan, it gets `410 playback_session_ended`.

The start response also reports the planned playlist's length in seconds as
`keyframe_plan_seconds`. The API publishes a planned copy as seekable only
when the node reports it ([protocol v3](architecture/playback-protocol-v3.md)).

`playback.copy_keyframe_playlist` covers copies packaged as fMP4. A native copy
remux packaged as MPEG-TS (`copy_video_mpegts: true`), which only Roku players
request, carries `keyframe_playlist: true` whatever the setting. So does any copy
for a client whose hls delivery lists `hls_client_cache_v1`. Only H.264 and
HEVC are planned in MPEG-TS; an MPEG-2 copy keeps FFmpeg's playlist, and a
Jellyfin MPEG-TS copy doesn't ask for a plan. Each MPEG-TS group carries its own PAT and
PMT. The assembler joins the groups in order. Moving a run onto
the session's timeline rewrites every PTS, DTS and PCR in place, modulo
2^33. The group reader takes the muxer's fixed 10 s timestamp offset off each
group's first video PTS before placing it; a source too long for the 2^33
clock (over 26 hours) isn't planned. A planned H.264 MPEG-TS run adds
`filter_units=remove_types=9,dump_extra=freq=keyframe` after `h264_mp4toannexb`,
so a segment that starts at an open-GOP keyframe still carries SPS and PPS,
and the muxer puts its access unit delimiter in front of them. Each PID starts at counter 0 and ends at 15. The assembler repeats program
tables and splits media packets to complete the counter cycle without changing
the media. Segments stay continuous across seeks, restarts and node moves.

While output is fresh, an encoded transcode waits up to two segments past the last one
FFmpeg wrote. A request further ahead that continues the player's in-order
fetch waits too: another request just below it is still waiting, or it lands
within three of the highest segment requested from this run and FFmpeg, at the
rate it is writing segments, reaches it within the 12 s wait. Roku keeps up to
five segment requests open. Any other request further ahead is a seek and
restarts FFmpeg there at once. A restart starts at the lowest segment of the run
of requests waiting just below the one it is for, so the new run writes theirs
too, and a request that decided to restart joins a newer run that covers its
segment instead of replacing it.

The stall check looks at the age of the last segment when a request arrives.
The usual window is 5.5 seconds for two-second segments. For the next segment,
a slow encoder gets two measured production intervals plus grace. After the
first segment or with another request waiting for the same segment, it gets
the full 12 seconds. Requests farther ahead keep the usual window unless
they follow waiting requests that reach back to within two segments of the
current output. A playlist left over from a previous run gets no extra time.

The extension ends 12 seconds after the last write. A request that decides
to wait has its own 12 seconds, so if FFmpeg hangs, that request can time
out nearly 24 seconds after the last write. A later request can restart it.
A request that decided to restart but finds a newer run within this
allowance joins it and waits up to 30 seconds, as it does for a newer run
with fresh output.

The throttle fields belong to the internal API-to-node contract. Apple and
Android clients require no request or response changes.

When the API relays a transcode whose node it can no longer reach, it moves
the transcode to another node with an ordinary `POST /transcode/start`: the
same `session_id` (transport id), the recorded recipe, `throttle_seconds` from
that recipe, `require_ready`, and a start position resumed at the requested
segment, plus a fresh `start_id`. The response is checked with the same
attestations as a fresh start, and a node that fails them is released with
`fence=0&start_id=<that id>` and skipped, so the release cannot end a later
start of the same transport there. The API then sends a
best-effort release (`DELETE /transcode/{session_id}?fence=0`, no `start_id`)
to the node it left, which ends the job running there when the release arrives, or a rebuild
that publishes while it waits, but not a newer start's job. See
[Transcode node lost under the API relay](architecture/restart-resilient-playback.md#transcode-node-lost-under-the-api-relay).

The start response also reports `hw_accel`, the backend retained for video
decoding and tone mapping, and optional `encoder_hw_accel`, the actual video
encoder backend. When a GPU can tone-map but cannot encode HEVC, `hw_accel`
keeps that GPU backend while `encoder_hw_accel` is `none` for libx265 encoding.
The same holds when a VAAPI device tone-maps a capped encode but offers neither
VBR nor CBR rate control; libx264 or libx265 then encodes.
Activity reporting uses `encoder_hw_accel`, falling back to `hw_accel` for
older nodes that omit it. Stored recipe cards preserve both values; execution
validates the encoder again when reconstructing a session.

## Capability reports

The API sends `X-Silo-Accept-Tone-Map-Timeouts: 1` on signed
`GET /hw-capabilities` requests to transcode nodes. While Vulkan retries
are pending, the node returns HTTP 200 with verified capabilities and
lists affected source kinds in `X-Silo-Tone-Map-Probe-Timeout`. The header
can repeat or contain a comma separated list. The stored report and its
hash exclude this temporary status.

During a rolling upgrade, older nodes ignore the request header. If an
older API omits it, a node returns HTTP 503 while any affected kind lacks
a verified hardware route. This keeps the older API from caching a missing
route as unsupported. It also delays discovery of other features on that
node. If hardware fallback covers every affected kind, the node returns
the usual HTTP 200 report to every reader.

## MPEG-TS copy packaging

`copy_video_mpegts: true` on a copy-video `POST /transcode/start` packages the
HLS copy as MPEG-TS (`seg_NNNNN.ts`, served as `video/mp2t`, no init segment)
instead of fMP4. The node echoes `copy_video_mpegts: true` in the start
response; the protocol-v3 API rejects a missing echo and stops the transport,
so a node that predates the echo never serves fMP4 under a plan that promises
MPEG-TS. Recipe cards and signed reconstruction claims (`cvts`) carry the flag,
so reconstruction, seek restarts, and rehoming keep it.

## Playlist variable substitution

`hls_variable_substitution: true` on `POST /transcode/start` says the client
listed `hls_variable_substitution_v1`, so the node's playlists may name a long
request query once through `EXT-X-DEFINE`. Without it the node keeps the query
on every URI. Recipe cards and signed reconstruction claims (`hvs`) carry the
flag, and a move to another node sends it again, so a restart or a move keeps
the playlist form. There is no echo. A node that predates the field ignores it
and may still send `EXT-X-DEFINE` to a client without the feature. Where the
release notes allow a
[rolling update](architecture/worker-http-protocol.md#upgrade-order), update
transcode nodes before the API server.

## Playlist size limit

`GET /transcode/{id}/master.m3u8` answers `400` when its query is longer than
16 KiB, or when the playlist would be larger than 128 MiB with the query on
every URI. The API server and the media proxy pass the `400` on, and don't
treat it as a node failure. When they rewrite or re-encode a node's playlist
they also refuse one past 128 MiB, so a node that predates the limit can't make
them hold more. A node's playlist that needs no change is streamed through
without a limit.

## Copied audio codec

`copy_audio_codec` on `POST /transcode/start` names the source codec of the
audio track that `target_codec_audio: "copy"` keeps. When that track is AAC and
the segments are fMP4, the node adds `aac_adtstoasc`, because fMP4 can't hold
the ADTS framing that AAC from MPEG-TS uses. The node echoes the codec in the
start response. For copied AAC into fMP4, protocol-v3 and jellycompat starts
and protocol-v3 rehoming reject a missing or different echo and stop the
transport, so they never start that stream on a node that predates the field.
The receipt is checked only on `POST /transcode/start`: a jellycompat move and
a node rebuilding a lost session from the recipe the core resolves don't check
it, so an older node reached that way still fails after the first segment. The
check applies to every copied AAC track, including MKV and MP4 sources whose
AAC an older node copies correctly without the filter, so update transcode
nodes before the API server. MPEG-TS segments and other copied codecs don't need the echo. Recipe
cards and signed reconstruction claims (`cac`) carry the codec.

## Subtitle renditions

A node that advertises the `hls_subtitle_rendition_v1` transport feature
accepts `subtitle_rendition: true` on `POST /transcode/start`, together with
`subtitle_track_index` (the `0:s:N` ordinal), `subtitle_codec`, and
`total_duration`. It emits that text track as WebVTT from the same FFmpeg
process and echoes `subtitle_rendition: true` in the start response. The API
rejects a missing echo and stops the transport, so an older node can never
serve a plan that promises a rendition. A copy remux (`target_codec_video:
"copy"`) also needs the `hls_remux_subtitle_rendition_v1` transport feature: a
node with only `hls_subtitle_rendition_v1` attests no rendition for one. The
API plans a rendition only when one executor can run the whole recipe: itself,
or a node that advertises both the feature and every server transformation the
plan needs. Otherwise the plan keeps the sidecar. A copy remux's request also
carries `video_range` (`PQ`, `HLG`, or absent for SDR), the `VIDEO-RANGE` its
variant names; the node rejects any other value, and any value on an encode.
Recipe cards and signed reconstruction claims carry both fields, so
reconstruction and restarts keep them.

For such a session, `GET /transcode/{id}/master.m3u8` answers the multivariant
playlist, and the `silo_rendition` query parameter selects the video or
subtitle media playlist, which lists the video playlist's segments (for a copy
remux, its keyframe plan or FFmpeg's `EVENT` playlist). `GET
/transcode/{id}/segment/sub_NNNNN.vtt` answers a
WebVTT segment from the cues already on disk, waiting for FFmpeg to reach it
no longer than its video segment would; for a keyframe-planned copy, one
FFmpeg has still not reached answers `404`, as its video segment does. It is
never acknowledged, pruned, or used to restart FFmpeg. The protocol is described in
[playback protocol v3](architecture/playback-protocol-v3.md#8-track-identity-and-the-subtitle-ordinal-space).

A node that also advertises `hls_on_demand_subtitle_renditions_v1` accepts
`subtitle_rendition_tracks` beside `subtitle_rendition: true`: every embedded
text track to list as a rendition of its own, each with `stream_index`,
`track_number` (the Matroska TrackNumber or MP4 track ID), `name`, and
optional `language`, `forced` and `default`, and `subtitle_rendition_source`,
the source's `size` and `mtime_ns` when the plan read its index: segments are
read from that version only. The node's FFmpeg then writes no
cues. `master.m3u8` lists one `EXT-X-MEDIA` per track,
`silo_rendition=subtitles&silo_track=<track_number>` selects a track's playlist, and `GET /transcode/{id}/segment/sub_<track_number>_NNNNN.vtt`
reads the segment's cues from the source's own index whenever it is asked
for. A track the request did not list answers `404`. The start response
attests `subtitle_rendition_tracks` with the number of tracks the node serves,
and the API stops a node whose count differs. Recipe cards carry the whole
list; signed reconstruction claims carry only the track numbers, the default
and the source version, under a method older nodes refuse, so a session
rebuilt from a token names its renditions `Track <n>`.

## Audiobook streams

A node that advertises `audiobook_hls_v1` accepts `audiobook_files` on
`POST /transcode/start`: the parts of a book, in order, each with
`media_file_id`, its own `source_grant` and `duration_seconds`. It plays them
as one audio-only timeline, AAC in MPEG-TS segments, each part cut or padded
with silence to its duration, opens every part's grant (`source_grant` is
ignored), runs in software, and answers `audiobook_files` with the number of
parts it runs. The API stops a node whose answer omits it. Its recipe card
carries the parts under `play_method` `audiobook_hls_v1`, and resolve answers
`audiobook_source_grants` for them. See
[audiobook streams](architecture/transcode-nodes.md#audiobook-streams).

## Source grants

Every `POST /transcode/start` request carries `source_grant`, the core's
source grant for its file, naming the node the request is sent to, and the
node requires it. Download preparation (`/downloads/prepare`), trickplay
(`/trickplay/extract`), chapter thumbnails (`/chapter-thumbnails/extract`) and
media sampling (`/media-samples/run`) carry it the same way, and the core's
resolve answer adds one for rebuilds, progressive remux and theme conversion.
A node exchanges it at the core's `sources/open` route, runs FFmpeg on the path
the core approves, never on `input_path`, and renews it while the job runs; a
source the core stops renewing ends the job. A missing or refused grant answers
`400`, a node mount that does not show the approved file at its size `409`, and a core
the node cannot reach or a node mount that is not answering `503`.
On `POST /transcode/start` only, the node names a mount refusal in
`X-Silo-Source-Error`, `mount_mismatch` on the `409` and `mount_unresponsive`
on the `503`, so the core can skip that node on a software tone-map retry. A node with core source access reads the approved
revision from the core through a loopback relay instead of its own mount, and
answers a start `409` without that header when its text subtitle burn-in cannot be staged. The
download execution fingerprint leaves `source_grant` out. See
[source grants](architecture/transcode-nodes.md#source-grants) and
[core source access](architecture/transcode-nodes.md#core-source-access).

A start also names the playback session it serves: `playback_session_id`,
`user_id`, `profile_id` and `media_file_id`. The node files its session record
and stream telemetry under them; it verifies no stream token to learn them. Once
the node knows that playback session (from the start, or from the core's answer
when it rebuilds a lost job), its FFmpeg lines and the job's lifecycle lines
carry it as `playback_session_id`, so the admin logs filter by playback session
finds them; FFmpeg lines name the job's own `session_id` as `transport_id` when
it differs. A line logged before the node knows the session, such as a rebuild
whose recipe the core could not supply, carries the job's `session_id`.
