# Web browser decode engine

The web player can decode an original file itself when the browser's media
element cannot: Dolby TrueHD, DTS (including DTS-HD MA), AC-3 and E-AC-3 audio,
HDR10, HLG and compatible Dolby Vision base layers, Matroska in Firefox, and
a non-default audio track. The server then sends the untouched file
(`original_http`) instead of converting it. Paths are repository-relative.

The engine is a per-browser beta setting (Settings → Playback → This browser),
stored in `localStorage` under `silo-player-browser-decoding`. It is on unless
the stored value is `"false"`, so a browser that never touched the switch uses
the engine and one that turned it off keeps it off. With it off, nothing below
loads and the player behaves as before.

## Capability contract

The engine adds to the existing `declared`-tier capability block
(`web/src/player/client-context-v3.ts`). It never changes the evidence tier.

- `original_http` gains the engine's containers (`mkv`, `mp4`) and the codecs
  WebCodecs supports for video (H.264, HEVC, AV1, VP9, VP8) and audio (AAC,
  Opus, Vorbis, MP3, FLAC). It can also use [software HEVC](#software-hevc),
  the bundled FFmpeg decoders for `ac3`, `eac3`, `dts`, `truehd` and `mlp`,
  and uncompressed PCM.
- The engine claims `client_selected_audio_track_v1` on `original_http`.
  It also names the codecs for which it can present HDR originals, using
  `client_managed_dynamic_range_<codec>_v1` for each tested ten-bit decoder.
  A positive media-element or MSE probe alone cannot earn this claim.
  The player probes each of those paths separately. A delivery that sends
  `explicit_codec_lists_v1` accepts only the video and audio codecs it lists.
- The device-level `client_capabilities` lists carry the same additions,
  because the planner reads them before narrowing each route by its delivery
  class. Progressive MP4 and native HLS use the media element's probes.
  HLS through hls.js uses MediaSource's probes.
- H.264 High 10 requires a separate decoder probe even on SDR. The player
  marks each H.264 delivery that supports only 8 bits with
  `h264_8bit_only_v1`. An original can use either the media element or
  WebCodecs. The player checks the selected decoder's depth before loading it.

The probe (`web/src/player/engine/capabilities.ts`) asks WebCodecs
`isConfigSupported` and checks the HDR presenter: a hardware (non-fallback)
WebGPU adapter, a device, both presenter pipelines compiled, and one picture
drawn through each path without a validation error (`probePresenter` in
`renderers.ts`). The codec answers and the HDR answer are each bounded by
`PROBE_TIMEOUT_MS`, and once a hardware adapter is found the rest of the HDR
check gets `HDR_CHECK_GRACE_MS`, because every playback start waits for the
probe and the check can take seconds on some Linux Vulkan drivers. A check
still running then counts as passed when nothing has failed, because the
presenter reports failures at runtime. What the check learns after its
deadline (its own answer, or a hardware adapter that answered late) applies
the next time the player opens. A device lost during the check, or a presenter chunk that
fails to load, leaves the answer open. Like the rest of the web block it is a declaration,
not a decode of real media. A source that passes the probe and still cannot be
decoded or presented fails with a typed classification, and the normal
`failure_recovery` replan excludes the plan's attempt key, so the server falls
through to a packaged route.

The native HDR10 and size queries run concurrently with bounded deadlines.
If only the 60 fps query stalls, the player retains the proven 24 fps limit.
The graphics and video media queries identify the current output for this
cache. A new output supersedes older queries, including a prewarm from the
app shell. Firefox on an SDR output cannot establish native tone mapping
through a successful decode query alone.

## Routing an `original_http` plan

`web/src/player/engine/routing.ts` decides who plays the plan:

1. The media element, when it plays the container, video codec and audio codec
   natively, the plan's dynamic range is SDR or HDR that the plan's
   `claims.video` validated for this display, and the selected audio track is the container
   default (the first track flagged default, else the first, as the server
   computes it). Hardware decode and the browser's own A/V sync win whenever
   they can. A plan marked `client_managed_dynamic_range` always uses the
   engine. If a plan requires native Dolby Vision and the media element cannot
   play the selected tracks together, the player requests a new route.
2. The engine, when it covers the container, both codecs and the dynamic range.
   The scanner must have verified the HEVC base layer and its compatibility
   ID. Profile 7 with ID 6 and single-layer Profile 8.1 use PQ, 8.4 uses HLG
   and 8.2 uses SDR. Native support for a profile is a separate decision.
3. Otherwise neither, and the player reports
   `browser_engine_unsupported_source` before loading any bytes. Profile 5
   (no compatible base layer) and HDR without WebGPU land here.

When the engine uses WebCodecs for HEVC, the worker probes the stream's
actual decoder configuration after preparing the base layer and color tags.
It requests `prefer-hardware` on a positive answer. A refusal, exception or
250 ms timeout leaves decoder selection to the browser. A runtime decoder
failure clears the preference before the bounded restart. The preference
cannot enable a codec the browser lacks or prove which decoder ran.

## Runtime

```
VideoPlayer (page)
  <video>  — no source; keeps every listener, layout and ref
  EnginePlayer (engine/EnginePlayer.ts) — media-element behaviour, clock, rAF presentation
    ├─ engine.worker.ts — Mediabunny demux over HTTP ranges, WebCodecs / FFmpeg WASM video,
    │                     WebCodecs / FFmpeg WASM / PCM audio, downmix; with a
    │                     stripe URL, its range reader (rangeReader.ts) serves
    │                     the ranges through Mediabunny's public CustomSource,
    │                     starting its stripes once a probe of a second URL
    │                     gets a 206 not reported as HTTP/2 or HTTP/3, and
    │                     reading ahead only once that probe settles, the
    │                     warm head ends, or a seek comes,
    │                     unless the server ignores Range: then the stock
    │                     UrlSource reads
    ├─ audio.worklet.ts — PCM ring and master clock, fed by the worker directly
    └─ renderers.ts     — SDR canvas, WebGPU tone mapping or extended HDR canvas
```

- **Facade.** `engine/facade.ts` installs instance-level overrides on the
  player's `<video>` (`currentTime`, `paused`, `readyState`, `play`,
  `requestVideoFrameCallback`, `addTextTrack`, …) that forward to the engine,
  which dispatches the media events on the element in the order a media
  element would. Deleting the overrides restores the native element. This is
  what lets every existing hook (progress, Watch Together, keyboard, subtitles,
  JASSUB) work unchanged. `addTextTrack` returns `EngineTextTrack`, because the
  browser only activates cues on a media element whose own timeline advances.
- **Clock.** With audio, the worklet reports which media time it rendered at
  which context time; the page reads that mapping at the context time reaching
  the speakers (`AudioContext.getOutputTimestamp`). Video frames are pulled
  against it on every animation frame, and late frames are released undrawn.
  Each report carries the rate the worklet rendered at, and the page reads
  from the newest report at or before the audible time, so a speed change
  takes effect when its audio reaches the speakers. Without audio, the clock
  runs from `performance.now()` and holds while the decoder is starved.
- **Credits.** The worker keeps at most 6 decoded frames outstanding and 1.5 s
  of audio ahead of what the worklet has played. While the tab is hidden,
  frames are presented on a 100 ms timer, so due frames are also released as
  they arrive; otherwise fast playback would outrun the credits. A seek starts
  a new generation; every message carries one, and stale ones are dropped
  wherever they land.
- **Ranges after a seek.** The range reader keeps at most 4 ranges in flight. A
  seek aborts none: the ranges planned before it run to their end and their
  bytes stay. A read made after the seek that waits on bytes no request covers,
  while all 4 slots are held, aborts one of them and takes its slot. Each such
  read aborts at most one range however many ranges it needs, a read that
  overlaps one already charged adds none, and aborts come one at a time. The
  range owes the most bytes among those no waiting read needs; when the stretch
  that serves the read already holds 4 ranges of its own, it is one of that
  stretch's. Until every byte the read waits on is requested, each slot that
  frees goes first to the read's stretch, for a range that reaches the read. A
  stretch counts only its ranges in flight and those landed past both its first
  missing byte and its furthest read, so a range from before the seek that never
  ends cannot hold it at that limit. A range from byte 0 that a current stretch
  planned is never aborted: asking for byte 0 again starts a play in the
  activity log. The abort is no failure: it causes no retry and no outage
  report, and no read fails. Old ranges that no waiting read needs keep running.
  The abort can close a warm HTTP/1.1 connection, so the next range on that slot
  starts cold. A range from before the seek that fails for good fails a waiting
  read only when no current stretch will fetch the bytes again.
- **Audio.** The AudioContext opens at the track's sample rate. Surround
  PCM uses six or eight channels when `destination.maxChannelCount` allows it. Otherwise the
  worker downmixes with ATSC A/52 Lo/Ro coefficients and soft-limits
  overs. At a playback rate other than 1 the worklet's read head still steps
  through the queue at that rate, which keeps the clock and the credits as at
  1x, but the samples come from a WSOLA time stretcher (`timeStretch.ts`) that
  keeps the pitch. Above 1x each sequence starts half its skip past the head,
  so the audio stays centred on the clock. It builds each 40–60 ms sequence
  only from PCM already queued (gaps in the timestamps count as silence), so
  running short is an underrun rather than silence played as audio. Watch
  Together still corrects the engine by seeking rather than by rate nudges.
  The Player section of Playback info shows the PCM layout once a picture
  has been submitted. The stream section still describes the compressed
  tracks. The browser never attests HDMI passthrough. Native playback may
  preserve an encoded E-AC-3 track, but the browser and OS control output.
  A processor error, sustained decode failure or stalled audio clock triggers
  recovery. A new play attempt retries a refused unmute.
- **Picture.** Each session draws on canvases it creates inside a box under the
  `<video>`. SDR normally uses a 2D canvas. HDR and eligible software HEVC
  sessions use WebGPU. Each context type needs its own canvas. The
  box is observed in device pixels (`device-pixel-content-box`) so canvases
  match the screen exactly; where the browser cannot report that (Safari), the
  box's CSS pixels times the device pixel ratio stand in, and a resolution
  media query redraws on a ratio change.
- **Readiness and autoplay.** The worker signals once enough audio has been sent
  to the worklet, because the worklet does not run while the AudioContext is
  suspended. `play()` refuses without events on a page that never had a user
  gesture, like a media element; a refused `AudioContext.resume()` settles the
  player paused. While playing, the engine holds a screen wake lock and
  answers the Media Session play and pause actions, which a playing `<video>`
  gets from the browser.

## HDR presentation

The HDR-to-SDR path in `engine/hdrShader.ts` decodes PQ or HLG, applies a BT.2390
shoulder bounded at the assumed 1,000-nit peak, converts to BT.709 and
encodes sRGB for a 100-nit target. The CPU reference is in `engine/colorMath.ts`.

Extended output requires `(dynamic-range: high)` on the graphics plane.
A high-range video plane alone does not qualify. On each eligible output
the player configures an `rgba16float` canvas with extended tone mapping,
checks the accepted configuration and reads back reference white and a
highlight from a PQ draw. The probe must finish successfully before the
engine claims extended output. The renderer converts to linear Display P3
relative to 203-nit white, using the extended sRGB transfer when only
encoded Display P3 is available. The compositor maps highlights to the
display. Neither canvas readback nor the HDR label measures panel luminance.

The first successful presentation selects the subtitle brightness and
the range shown in Playback info. Dolby Vision base layers use HDR or SDR
brightness. A failed draw or a draw deferred by device loss cannot release
the readiness gate. A decoder that returns packed RGB or retains the PQ or
HLG tag on an extended route triggers a replan.

- **Planes.** Software-decoded 10/12-bit frames (`I420P10`, `I420P12` and their
  4:2:2/4:4:4 forms) are copied out with `VideoFrame.copyTo`, uploaded as
  `r16uint` textures and converted in the shader using their full or limited range.
- **External textures.** The worker re-tags HDR decoder configurations as
  BT.709/sRGB so the browser applies only the Y'CbCr matrix when a GPU-backed
  frame is imported with `importExternalTexture`, leaving the PQ/HLG codes for
  the shader. Chromium imports these through an 8-bit surface, so this path
  quantizes before tone mapping. WebKit imports 10-bit hardware-decoded frames
  wrongly (the samples come out as if read at 8 bits), so each presenter draws
  a frame both ways, imported and copied with `copyExternalImageToTexture` into
  a half-float texture, at 8×8 and compares the two SDR results. A sparse
  title card or nearly uniform color cannot establish agreement. Where they agree it imports
  from then on; where they differ (WebKit's 10-bit frames) it copies every
  frame, at the cost of one GPU copy per frame. A dark or flat frame looks alike
  both ways even when the import is wrong, so the player retries later.
  Agreement does not prove that the browser retained all ten bits. It copies until there is an answer, and imports where
  the browser cannot copy a VideoFrame (Firefox).
- **Routing.** Each picture goes to the path its kind and tag call for
  (`routePicture` in `engine/renderers.ts`):

  | Picture | Path |
  | --- | --- |
  | Uploaded planes | WebGPU, planes pipeline |
  | Frame tagged BT.709 primaries and sRGB transfer (the re-tag held) | WebGPU, external texture or a copy (see above) |
  | Frame tagged PQ or HLG (a hardware decoder ignored the re-tag: VideoToolbox, D3D11, VA-API) | 2D canvas, which tone-maps the way the browser's `<video>` does, when `canvasMapsHDR` |
  | Anything else | `browser_engine_presentation_failed` |

  Chromium's WebGPU import of a PQ/HLG-tagged frame is desaturated, so those
  frames go to the 2D canvas only for SDR presentation. `canvasMapsHDR` checks, once per page and
  transfer and only when a session first needs it, that a canvas set up like
  the presenter's maps a dark code, reference white and a highlight
  differently from sRGB and below clipping: Chromium and Safari do, Firefox
  draws the raw codes, so there such a frame fails over instead. The canvas's mapping is the browser's, not the
  server recipe's, so a session that switches paths changes brightness.
- **Source colour.** The worker reads the stream's primaries, matrix and chroma
  siting before the re-tag (`engine/pictureColor.ts`) and sends them with
  `ready`. Primaries other than BT.709 and P3 (D65), and matrices other than
  BT.709, are read as BT.2020, whether stated or unknown. Chroma siting comes from
  AV1's signalled `chroma_sample_position`; H.264 and HEVC use type 0, the
  position of an unsignalled stream (an explicit VUI value is not read); VP9,
  which signals none, and unsignalled AV1 keep the centred position. 4:2:2 is
  always co-sited horizontally.
- **Scaling down.** Each fragment averages an N x N grid of bilinear samples
  across its footprint, N being the texels of that plane the pixel covers (at
  most 4), so a picture drawn smaller than its size does not alias.
- **Errors.** Pipelines are built with `createRenderPipelineAsync` inside an
  error scope, and each draw runs inside a validation scope; the first error,
  or an `uncapturederror` event (allocation failures included), fails the engine with
  `browser_engine_presentation_failed` so the replan runs. WebGPU never throws
  for these, so without the scopes a broken presenter shows a black picture
  while audio plays.
- **Device.** The presenter uses the default adapter, the one the browser
  composites with, and treats a software adapter as none. The page keeps one
  presenter device per format. The SDR probe offers its device as soon as the presenter
  compiles (its test draw can take seconds to report on some Linux drivers),
  and each playback hands it on when it ends unless it was lost or reported an
  error. The device subscribes to its loss and uncaptured errors once and
  forwards them to whichever renderer holds it; a renderer that takes a
  device handles what it reported before then, such as a loss during
  compilation, the same way. A lost device is replaced in
  place with a fresh one within `DEVICE_RECOVERY_TIMEOUT_MS`, at most
  `MAX_DEVICE_RECOVERIES` times per session. A hardware decoder dies with the
  GPU process too, so after a video decoder error `EnginePlayer` starts a new
  decode run at the current position, after `DECODER_RESTART_DELAY_MS` times
  the restarts so far and at most `MAX_DECODER_RESTARTS` times per session,
  showing only waiting and playing as a media element would; a run that then
  shows no picture, or a stream that keeps failing, fails over as a decode
  failure.
- **Layers.** Each session draws in its own box, which replaces whatever an
  earlier session left in the surface.
- **Start position.** A decode run starts at the key packet at or before its
  position. Mediabunny's verified lookup on Chromium accepts an H.264 key
  only at an IDR slice and walks back key by key, and an open-GOP stream (as
  on Blu-ray) may have its only IDR at the start of the file. So for H.264
  the worker takes the container's key packet when it is an IDR or carries a
  recovery point SEI with `recovery_frame_cnt` 0 (`engine/h264.ts`; the slice
  type and `exact_match_flag` are not checked, matching Chromium's key-frame
  check), and leaves out the leading pictures after a recovery point, which
  reference the GOP before and show before it (`engine/videoStart.ts`). It
  steps back past a key packet that is neither (some containers mark every
  frame as a key) and from a recovery point the decoder rejects before
  decoding any picture, through the error callback or a `DataError` from
  `decode()`; a decoder that decoded a picture and then failed is a decode
  failure. After `MAX_H264_START_ATTEMPTS` starts, or once the keys it steps
  past are `MAX_H264_START_LOOKBACK_SECONDS` behind the position (a start it
  can decode from is tried however far back), the run fails over as
  `browser_engine_video_unsupported` instead of walking back to the start of
  the file. A search that reaches the start of the file without a start that
  worked looks forward from the first key, past the position, for a start it
  has not tried, within the same bounds. A newer run stops the search. Other codecs use the verified
  lookup.
- **Dolby Vision.** RPU (NAL 62) and enhancement-layer (NAL 63 or
  `nuh_layer_id > 0`) units are removed before decode (`engine/hevc.ts`).
  The pinned Mediabunny patch exposes the HEVC configuration for a single
  unencrypted `dvh1` or `dvhe` sample entry. The worker rejects these entries
  unless the plan already established a compatible base layer. Check both
  sample entries before removing the patch on a dependency upgrade.

## Limits

- Containers are Matroska/WebM and MP4/MOV only; AVI and MPEG-TS stay on
  server routes.
- The browser uses WebCodecs for video when available. Desktop Linux and
  Mac browsers without HEVC in WebCodecs can use the software path below.
  MPEG-2 and VC-1 stay on server routes.
- Picture-in-picture is unavailable while the engine plays (the picture is a
  canvas); the player hides the control.
- Profile 5 requires native Dolby Vision or server conversion. A missing
  decoder configuration triggers recovery onto another available route.

## Distributing the browser decoders

The Vite build emits `/licenses/player.txt` and `/licenses/player-source.zip`
alongside the worker. The server embeds both in the same binary as the
player. The archive contains the complete FFmpeg source release, relinking
scripts, Silo bridges, patches, modified Mediabunny sources and license
texts. These files download only on request. The archive uses ZIP since
the web server reserves `.gz` and `.br` for compressed sidecars.

Each build from the archive writes a `SHA256SUMS` file beside its script.
It covers the upstream archive, build scripts, bridge, patches, generated
JavaScript and WebAssembly. Vite checks the files against that record
before publishing the notice. The release check also compares the
notice and emitted modules with the recorded build, including the
Brotli and gzip copies when present.

Use `FFMPEG_SOURCE_DIR` for local experiments. For a modified distribution,
put the changes in `ffmpeg.patch` beside each affected build script, unset
`FFMPEG_SOURCE_DIR` and rebuild. The archive includes the patch. Check
for stale files with `pnpm run budget:check` after the web build.

On a decoder update, verify the [upstream signature](https://ffmpeg.org/download.html),
update the archive, commit pins, notices and checksums together, and
[rebuild the affected modules](../../web/wasm/README.txt). Verify a clean
rebuild from the resulting ZIP against the hashes in the notice.
Review patent and trademark permissions separately for each distribution.

## FFmpeg audio decoders

`web/src/player/engine/wasm/silo-audio-decoders.{mjs,wasm}` are built from a
pinned FFmpeg release with only the `ac3`, `eac3`, `dca`, `truehd` and `mlp`
decoders enabled, plus `web/wasm/audio-decoders/bridge.c`. They are committed
so the web build never needs Emscripten. Rebuild them with
`web/wasm/audio-decoders/build.sh` (Docker) after changing the FFmpeg release, the
decoder set, or the bridge; the FFmpeg commit is recorded in
`silo-audio-decoders.ffmpeg-revision`. FFmpeg is LGPL-2.1-or-later; see
`THIRD_PARTY_NOTICES.md`.

## Software HEVC

The worker loads one FFmpeg module on demand for an eligible original
when WebCodecs lacks HEVC. Both modules require a secure context, SIMD
WebAssembly and `VideoFrame`. They accept 4:2:0 Main and Main 10 through
30 fps. The decoder verifies the parameter sets and decoded dimensions,
allows padding to 1088 or 2176 coded lines and rejects packets over 8 MiB.

- Up to 1920×1080, desktop Linux and macOS browsers reporting at least four
  logical processors can use a single thread with a 192 MiB heap limit.
- Above that size, up to 3840×2160, desktop Chromium on Linux can use eight
  frame threads with a fixed 640 MiB shared heap. This path requires at least
  eight logical processors, at least 8 GB of device memory when reported,
  cross-origin isolation and a successful shared WebAssembly memory probe.
  It applies only when the browser also lacks a native HEVC route.

The server and Vite send `Document-Isolation-Policy: isolate-and-credentialless`
on the HTML shell. Browsers that implement it can share memory with the
decoder workers. It also strips credentials from cross-origin no-CORS requests
throughout the page, even with browser decoding off. Cross-origin resources
that require authorization need signed URLs or explicit credentialed CORS.
If a proxy removes the header or the browser lacks isolation, the player
keeps its smaller decoder and native routes.

The [delivery claims](playback-protocol-v3.md#4-deliveries) separate software
limits from native playback. When only software can decode HEVC, the client
also reports the limits in `video_decode`. A compatible 4K MP4 can play
natively even with a 1080p worker. For an unsupported container or selected
audio track, the server can repackage the video and convert audio as needed.

Each seek opens a fresh decoder and reuses the module and thread pool.
Closing the player releases the pool. The worker checks timestamps in
presentation order and copies one picture at a time as the page requests
frames. HDR needs ten-bit planes and the WebGPU presenter. Startup failure
or sustained overload after warmup requests a new
route. A server conversion can preserve 2160p if the quality setting, server
policy and available encoders allow it.

A decode call that never returns holds the worker, so the worker cannot report
it. When playback or a seek has waited 20 seconds, the page asks the worker to
answer. A worker that answers was waiting on a read, which reconnects. One that
does not answer within 2 seconds fails the route.

Rebuild both LGPL FFmpeg modules with `web/wasm/hevc-decoder/build.sh`.

### WebGPU assistance for threaded HEVC

The threaded decoder can send raw YUV planes to the same WebGPU presenter
used for HDR. For SDR the worker must confirm BT.709 primaries, matrix and
transfer. The shader reconstructs chroma, converts YUV to RGB and scales to
the viewport. SDR bypasses tone mapping. Untagged SDR stays on the browser's
`VideoFrame` and Canvas2D path.

Before selecting this path for SDR output, the player checks a known color
through the browser's canvas compositor. A device can render a correct
texture while the canvas appears black. In that case the player tests an
offscreen WebGPU canvas feeding a bitmap renderer. If neither works, SDR
continues on Canvas2D and HDR requests another route. An extended HDR
canvas uses its own presentation check.

The worker waits for the page to confirm the presentation mode at the start
of each generation. Only the threaded build applies
[`sao.patch`](../../web/wasm/hevc-decoder/sao.patch). When the filter is
ready the decoder may defer sample adaptive offset (SAO) on non-reference
pictures in the highest temporal layer of a single-layer stream. Filtering
a reference picture on the GPU would require copying it back before later
pictures could use it. FFmpeg keeps those pictures, as well as cropped,
multi-slice, tiled and other unsupported cases, fully filtered on the CPU.
Entropy decoding, prediction, inverse transforms and deblocking stay in
FFmpeg. The WebGPU path has no direct access to a platform video decoder.

The decoder sends a grid of 24 bytes per coding tree unit beside the
deblocked planes. Each component has a filter type, band or edge direction
and four signed offsets. The GPU reads the original integer samples and
writes separate textures so neighboring blocks always see unfiltered
samples. The same command buffer draws the result without a CPU readback.
Two reusable upload buffers cover in-flight copies. If both are busy the
page writes the textures directly.

If the optional filter fails to compile, FFmpeg keeps doing SAO. Losing
the GPU during SDR playback restarts the same file at the current position
with CPU filtering. HDR device recovery rebuilds the filter before drawing
queued pictures. A failed recovery uses the existing replan policy.

Run `node web/wasm/hevc-decoder/verify-sao.mjs` with the web dependencies
installed and FFmpeg with libx265 on PATH. Open the printed loopback URL
in a browser with shared memory and hardware WebGPU. The check generates
4K Main and Main 10 clips, compares each timestamp and decoded frame hash
against native FFmpeg and verifies that both CPU and GPU filtering ran.
