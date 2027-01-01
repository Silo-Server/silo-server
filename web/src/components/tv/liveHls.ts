import type HlsType from "hls.js";
import type { FragParsedData, HlsConfig, HlsUrlParameters, LevelUpdatedData } from "hls.js";

import { t } from "@/i18n";

/** The status of an address that is gone: a stream set up anew, or a session that ended. */
export const GONE = 410;

/**
 * Whether a 410 means that the session is over. The other one, a stream set
 * up anew under it, is loaded again. The answer is a problem that names which.
 */
export function saysSessionOver(networkDetails: unknown): boolean {
  const request = networkDetails as Partial<XMLHttpRequest> | null | undefined;
  const body =
    request?.responseType === "arraybuffer"
      ? new TextDecoder().decode(request.response as ArrayBuffer)
      : request?.responseText;
  return body?.includes("tv_session_ended") ?? false;
}

let hlsModule: Promise<typeof HlsType> | undefined;
/** hls.js, loaded when the first live channel is opened. */
export const loadHls = () =>
  (hlsModule ??= import("hls.js").then(
    (module) => module.default,
    (error: unknown) => {
      // Not kept: the next player asks for the chunk again.
      hlsModule = undefined;
      throw error;
    },
  ));

/**
 * Whether hls.js plays by parts here, known without having loaded it. The browser's own
 * HLS player is not known to. Nor does hls.js where it goes by ManagedMediaSource, which
 * it prefers and iPhones have alone: that drops what it likes of what is loaded, and
 * hls.js then loads no more of a segment that is still growing.
 */
export function playsParts(): boolean {
  if ("ManagedMediaSource" in globalThis) return false;
  return (
    globalThis.MediaSource?.isTypeSupported?.('video/mp4; codecs="avc1.640028,mp4a.40.2"') ?? false
  );
}

export const BACK_BUFFER_SECONDS = 30;
/** What a browser holds of a player's video, in bits (Chrome about 150 MB), less some to spare. */
const HELD_BITS = 1_000_000_000;
/** hls.js loads this far ahead of a viewer who has gone back. */
const LOADED_AHEAD_SECONDS = 30;

/**
 * How many seconds behind the picture are kept, by the stream's bits a
 * second. A browser that runs full throws away what is furthest from the
 * picture, and after a rewind that is what comes next.
 */
export const backBufferSeconds = (bitrate = 0) =>
  Math.min(
    BACK_BUFFER_SECONDS,
    Math.max(4, Math.floor(HELD_BITS / Math.max(1, bitrate)) - LOADED_AHEAD_SECONDS),
  );

/**
 * Has hls.js count the parts of a segment that it loaded whole as loaded, as it
 * does not. When a playlist comes at the wrong moment, just before the segment is
 * in the buffer, it would otherwise wait at that segment for a part of it, and
 * load nothing more for as long as those are listed.
 */
export function countPartsOf(hls: HlsType, { frag, part }: FragParsedData) {
  if (part) return;
  for (const listed of hls.latestLevelDetails?.partList ?? [])
    if (listed.fragment.sn === frag.sn) listed.elementaryStreams = frag.elementaryStreams;
}

/**
 * Has hls.js load by parts from now on, or by whole segments. By itself it goes back to
 * parts only after it has loaded another whole segment, and asks for the next playlist
 * when one is due. Both come too late for a player that goes back: a segment is longer
 * than what it has in hand.
 */
export function goByParts(hls: HlsType, byParts: boolean) {
  hls.lowLatencyMode = byParts;
  if (!byParts || !hls.latestLevelDetails?.partList) return;
  // Not part of its API. It checks for itself before each load whether there are parts to
  // go by.
  const { streamController } = hls as unknown as { streamController?: { loadingParts?: boolean } };
  if (streamController) streamController.loadingParts = true;
  askForNext(hls);
}

/**
 * Has hls.js ask at once for the playlist with the next part, or by whole segments with the
 * next one, which the server holds until it is there.
 */
function askForNext(hls: HlsType) {
  const details = hls.latestLevelDetails;
  if (!details?.partList) return;
  const { endSN, lastPartSn, lastPartIndex } = details;
  const msn = endSN + 1;
  let part: number | undefined;
  if (hls.lowLatencyMode) part = lastPartSn > endSN ? lastPartIndex + 1 : 0;
  // Or it is only asked for when the next one is due after all.
  details.requestScheduled = performance.now();
  // Not part of its API either.
  const { levelController } = hls as unknown as {
    levelController?: { loadPlaylist?: (next: Partial<HlsUrlParameters>) => void };
  };
  levelController?.loadPlaylist?.({
    msn,
    part,
    addDirectives: (uri) => {
      const url = new URL(uri);
      url.searchParams.set("_HLS_msn", String(msn));
      if (part !== undefined) url.searchParams.set("_HLS_part", String(part));
      return url.href;
    },
  });
}

/** An answer that came sooner than this was not held. */
const HELD_MS = 1_000;

/**
 * Has hls.js wait at the server again after a playlist with parts that brought nothing new.
 * By itself it comes back after half the longest a segment can last, and hears of what came
 * meanwhile only then. A server that doesn't hold the request is left to hls.js's own time.
 */
export function asksAgain(hls: HlsType): (event: unknown, data: LevelUpdatedData) => void {
  let askedAt = -Infinity;
  return (_event, { details }) => {
    const now = performance.now();
    if (!details.misses || !details.partList || now - askedAt < HELD_MS) return;
    askedAt = now;
    // Once hls.js has set the time of the next one.
    queueMicrotask(() => askForNext(hls));
  };
}

/** How hls.js plays a live channel's session; `quick` is one that is given in parts. */
export function liveHlsConfig(quick = false): Partial<HlsConfig> {
  // A request the server could not check just now answers 503 and is
  // asked again; so is one that failed in passing. One answered 410 is
  // gone for good and is never asked again.
  const retrying = {
    maxTimeToFirstByteMs: 10_000,
    maxLoadTimeMs: 20_000,
    timeoutRetry: { maxNumRetry: 2, retryDelayMs: 500, maxRetryDelayMs: 2_000 },
    errorRetry: {
      maxNumRetry: 4,
      retryDelayMs: 500,
      maxRetryDelayMs: 2_000,
      shouldRetry: (
        _config: unknown,
        _count: number,
        _isTimeout: boolean,
        response: { code?: number } | undefined,
        retry: boolean,
      ) => retry && response?.code !== GONE,
    },
  };
  return {
    // Parts are for the start, when little is in hand. The player turns them
    // off once it has enough (LiveStart).
    lowLatencyMode: quick,
    // Live channels have no interstitials, and hls.js's part for them starts
    // loading at its own last position when the decoder is set up anew: at the
    // damaged segment that decoderRecovery goes past.
    enableInterstitialPlayback: false,
    // hls.js guesses languages for undeclared tracks and reuses tracks
    // with identical labels. Give each decoder a distinct neutral fallback.
    // A name or language in the manifest takes precedence.
    captionsTextTrack1Label: t("web.player.audioMenu.trackFallback", { number: 1 }),
    captionsTextTrack2Label: t("web.player.audioMenu.trackFallback", { number: 2 }),
    captionsTextTrack3Label: t("web.player.audioMenu.trackFallback", { number: 3 }),
    captionsTextTrack4Label: t("web.player.audioMenu.trackFallback", { number: 4 }),
    captionsTextTrack1LanguageCode: "",
    captionsTextTrack2LanguageCode: "",
    captionsTextTrack3LanguageCode: "",
    captionsTextTrack4LanguageCode: "",
    // Where a viewer joins is the playlist's to say: its hold-back, or three
    // of its target durations. No live sync setting is given here, since any
    // would stand over it. hls.js's own catch-up stays off: it would also
    // pull back a viewer who rewound.
    // The picture starts at the start of the segment the join falls in, so
    // a whole segment is loaded ahead whatever length a copied stream's
    // segments have.
    startOnSegmentBoundary: true,
    // The rewind window is the playlist's; nothing older is kept in memory.
    // Less for a high bitrate, once the master playlist names it. While it
    // loads parts, hls.js forgets what it has of the segment that is still
    // growing whenever it drops something, and loads no more of it: nothing
    // is dropped until the player goes by whole segments.
    backBufferLength: quick ? Infinity : BACK_BUFFER_SECONDS,
    manifestLoadPolicy: { default: retrying },
    playlistLoadPolicy: { default: retrying },
    fragLoadPolicy: { default: retrying },
  };
}
