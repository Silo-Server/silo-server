import type HlsType from "hls.js";
import type { HlsConfig } from "hls.js";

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

const BACK_BUFFER_SECONDS = 30;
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

/** How hls.js plays a live channel's session. */
export function liveHlsConfig(): Partial<HlsConfig> {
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
    lowLatencyMode: false,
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
    // Less for a high bitrate, once the master playlist names it.
    backBufferLength: BACK_BUFFER_SECONDS,
    manifestLoadPolicy: { default: retrying },
    playlistLoadPolicy: { default: retrying },
    fragLoadPolicy: { default: retrying },
  };
}
