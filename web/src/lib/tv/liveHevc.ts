/**
 * What this browser says it plays when it starts a live channel. Every
 * browser gets H.264; one that says it takes HEVC gets the source's own video
 * (docs/tv-api.md, "HEVC channels").
 */
import type { components } from "@/api/v2/schema";
import { detectHLSSupport, testMediaSourceType } from "@/player/client-context-v3";
import { isFirefoxUserAgent } from "@/player/utils/browser";

import { type LiveRefusal, withDeadline } from "./liveSessionRules";

export type LiveCapabilities = components["schemas"]["TVClientCapabilities"];

/** The largest pictures asked about, at 60 a second and the most a channel of that size sends. */
const SIZES = [
  { max_width: 3840, max_height: 2160, bitrate: 35_000_000, level: "L153.B0" },
  { max_width: 1920, max_height: 1080, bitrate: 15_000_000, level: "L123.B0" },
] as const;
/** Main and Main 10: a channel can send either, so a player has to take both. */
const PROFILES = ["hvc1.1.6", "hvc1.2.4"];
const RANGES = [
  { name: "hdr10", transferFunction: "pq" },
  { name: "hlg", transferFunction: "hlg" },
] as const;
/** A small stream that any decoder in hardware plays without a dropped picture. */
const SMALL = { width: 640, height: 360, bitrate: 1_000_000, framerate: 24 };
/** A browser that has not answered by then plays H.264: the channel does not wait for it. */
const ANSWER_MS = 2_000;

const mime = (codec: string) => `video/mp4; codecs="${codec}"`;

/**
 * Whether the browser decodes a stream in hardware and in time. Chrome calls
 * HEVC supported on machines that cannot keep up with it, so its word that
 * the decoder is power efficient counts too. Safari on an iPhone calls no
 * HEVC smooth, not even a small one: there, where it plays the stream itself,
 * its hardware decoder is enough. In Chrome the same answer means that it
 * dropped pictures before.
 */
async function decodes(type: MediaDecodingType, video: VideoConfiguration): Promise<boolean> {
  const ask = (configuration: VideoConfiguration) =>
    navigator.mediaCapabilities.decodingInfo({ type, video: configuration });
  const answer = await ask(video);
  if (!answer.supported || !answer.powerEfficient) return false;
  if (answer.smooth || type !== "file") return answer.smooth;
  return !(await ask({ ...video, ...SMALL })).smooth;
}

/**
 * Whether live HEVC has been watched in a browser like this one, over damaged
 * segments and rewinds. What a browser says of its decoder does not tell how
 * it takes a stream that breaks off, and that differs between systems.
 *
 * Through hls.js: Chromium and Safari on a Mac. Firefox there says it takes
 * HEVC, and then needs 17 seconds for the first picture. Windows, Linux and
 * Android were not tried, and an iPad, which calls itself a Mac, neither. Where
 * the browser plays the stream itself it is Apple's player, as in Silo's app.
 */
function isTried(throughHlsJs: boolean): boolean {
  const { platform, userAgent, maxTouchPoints } = navigator;
  if (!throughHlsJs) return /^(iPhone|iPad|iPod|MacIntel)/.test(platform);
  return platform === "MacIntel" && !(maxTouchPoints > 1) && !isFirefoxUserAgent(userAgent);
}

async function hevc(mse: boolean): Promise<LiveCapabilities> {
  if (!navigator.mediaCapabilities) return {};
  const type = mse ? "media-source" : "file";
  const video = document.createElement("video");
  const takes = (codec: string) =>
    mse ? testMediaSourceType(mime(codec)) : video.canPlayType(mime(codec)) === "probably";

  for (const { level, bitrate, ...size } of SIZES) {
    const codecs = PROFILES.map((profile) => `${profile}.${level}`);
    const shape = { width: size.max_width, height: size.max_height, bitrate, framerate: 60 };
    if (!codecs.every(takes)) continue;
    const both = await Promise.all(
      codecs.map((codec) => decodes(type, { ...shape, contentType: mime(codec) })),
    );
    if (!both.every(Boolean)) continue;
    // Through hls.js the browser brings HDR down to SDR by itself. Playing
    // the stream natively, it refuses HDR on a screen without it.
    const ranges = await Promise.all(
      RANGES.map(async ({ name, transferFunction }) => {
        const configuration = { contentType: mime(codecs[1]!), colorGamut: "rec2020" } as const;
        const shows =
          mse && (await decodes(type, { ...shape, ...configuration, transferFunction }));
        return shows ? [name] : [];
      }),
    );
    return { video_codecs: ["hevc"], dynamic_ranges: ranges.flat(), ...size };
  }
  return {};
}

/** Why a channel isn't asked for as HEVC at the moment. */
interface Mark {
  /** From then on it is again. */
  untilMs: number;
  /** The server lets the HEVC rest and will give it again; else it failed in this browser, or was not asked for. */
  rests: boolean;
}
const marks = new Map<string, Mark>();
/** For a refusal of HEVC that names no time. */
const LEFT_OUT_MS = 10 * 60_000;

/** The channel's HEVC gave no picture in this browser: it is asked for as H.264 until the page is loaded again. */
export const markHevcFailed = (channelId: string) =>
  void marks.set(channelId, { untilMs: Infinity, rests: false });

const isLimit = (refusal: LiveRefusal, limit: string) =>
  refusal.kind === "stream_limit" && refusal.limit === limit;

/**
 * What follows a start that came to nothing, for a channel that can come in
 * two forms. The server rests each by itself after a failure, and may give
 * H.264 while the HEVC rests, or not convert at all.
 *
 * - HEVC that is refused, but not for a limit or a right of the viewer's: the
 *   other form is asked for at once (`"other"`). H.264 never leads to that,
 *   so there is one such try to each refusal of HEVC.
 * - H.264 that the server won't give, while the HEVC rests: the HEVC is the
 *   only way, and it is asked for again when its rest is over.
 * - H.264 that the server won't give, after the HEVC failed here: the viewer
 *   may try the HEVC again (`again`), which may have played for hours before.
 *   Not when only a place to convert is missing: that may come free.
 */
export function afterRefusal(
  channelId: string,
  refusal: LiveRefusal,
  hevc: boolean,
): LiveRefusal | "other" {
  const now = Date.now();
  if (hevc) {
    const rests = refusal.kind === "unavailable";
    if (!rests && refusal.kind !== "error") return refusal;
    marks.set(channelId, { untilMs: (rests && refusal.retryAtMs) || now + LEFT_OUT_MS, rests });
    return "other";
  }
  const mark = marks.get(channelId);
  if (!mark) return refusal;
  const isFull = isLimit(refusal, "conversion_limit") || isLimit(refusal, "conversion_too_slow");
  const isDenied = refusal.kind === "unsupported" || isLimit(refusal, "conversion_off");
  // A rest that is over gives nothing to wait for. The HEVC would have been
  // asked for by now, if the browser still took it.
  if (mark.rests && now < mark.untilMs) {
    const retryAtMs = mark.untilMs;
    if (isDenied || isFull) {
      // The viewer's own try, which may come sooner, asks for the HEVC as well.
      marks.set(channelId, { ...mark, untilMs: 0 });
      return { kind: "unavailable", retryAtMs, again: true };
    }
    // Neither can be had: whichever comes back first.
    if (refusal.kind === "unavailable" && refusal.retryAtMs)
      return { ...refusal, retryAtMs: Math.min(refusal.retryAtMs, retryAtMs) };
    return refusal;
  }
  if (!isDenied) return refusal;
  marks.delete(channelId);
  return { ...refusal, again: true };
}

/**
 * The viewer's bitrate limit, for a start that comes before it is known: it
 * is read from their settings, which are on their way as the page opens.
 * `null` is no limit, `undefined` not known yet.
 */
export function bitrateLimit() {
  let kbps: number | null | undefined;
  let tell: ((known: number | null) => void)[] = [];
  return {
    set(next: number | null | undefined) {
      kbps = next;
      if (next === undefined) return;
      for (const each of tell) each(next);
      tell = [];
    },
    get: () =>
      kbps === undefined
        ? new Promise<number | null>((resolve) => tell.push(resolve))
        : Promise.resolve(kbps),
  };
}

/**
 * What to say when starting a channel, asked at each start: what the browser
 * answers can change with the screen, and with how it has kept up. Nothing at
 * all for a server that does not say it takes it, and never an error.
 *
 * `serverTakes` is the server's `live_hevc`, `limitKbps` the most the viewer
 * or the connection lets a stream take. The start waits for both, but not for
 * long. Without them the channel is asked for as H.264: a 4K channel must not
 * run over a limit that nobody has read yet.
 */
export async function liveCapabilities(
  channelId: string,
  serverTakes: () => Promise<boolean>,
  limitKbps: () => Promise<number | null>,
): Promise<LiveCapabilities> {
  if (Date.now() < (marks.get(channelId)?.untilMs ?? 0)) return {};
  // hls.js plays the stream wherever there is MediaSource, and the browser
  // itself where there is none. Each has answers of its own.
  const { mse } = detectHLSSupport();
  if (!isTried(mse)) return {};
  try {
    const [taken, capabilities, limit] = await withDeadline(ANSWER_MS, () =>
      Promise.all([serverTakes(), hevc(mse), limitKbps()]),
    );
    if (!taken || !capabilities.video_codecs) return {};
    return limit ? { ...capabilities, max_bitrate: limit * 1000 } : capabilities;
  } catch {
    // Left out this once: should H.264 be refused, the viewer may try again.
    marks.set(channelId, { untilMs: 0, rests: false });
    return {};
  }
}
