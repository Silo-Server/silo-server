/**
 * Builds the web client's half of the v3 playback contract: the `declared`-tier
 * capability block and the per-delivery-class context the server negotiates
 * against.
 *
 * The browser can only answer MIME support probes through
 * `MediaSource.isTypeSupported(...)` and `HTMLMediaElement.canPlayType(...)`, so
 * every claim here is `declared` evidence (see §3 of
 * `docs/architecture/playback-protocol-v3.md`). `video_decode[]` carries only
 * the bit depths a codec's probes accepted: on `declared` an entry can narrow
 * the flat codec claim but never widen it, and fabricating profile/level
 * entries we cannot observe would be exactly the dishonest attestation the
 * tier exists to avoid.
 */

import {
  CLAIM_CLIENT_MANAGED_CODEC_RANGE_PREFIX_V3,
  CLAIM_CLIENT_SELECTED_AUDIO_TRACK_V3,
  FEATURE_AAC_WITHOUT_XHE_V3,
  CLAIM_NATIVE_MP4_DEFAULT_AUDIO_V3,
  FEATURE_H264_8BIT_ONLY_V3,
  FEATURE_HLS_CLIENT_CACHE_V3,
  FEATURE_PROGRESSIVE_RANGE_REFUSAL_V3,
  PROTOCOL_V3,
  type ClientCodecCapabilitiesV3,
  type ClientPlaybackContextV3,
  type DeliveryCapabilityV3,
  type DeliveryClassV3,
  type DeliverySubtitleCapabilitiesV3,
  type HDRCapabilitiesV3,
  type VideoDecodeCapabilityV3,
} from "./protocol-v3";
import { onMeteredConnection, readMeasuredBandwidthKbps } from "./bandwidth-probe";
import { detectFormFactor } from "./form-factor";
import { isSafariBrowserV3, selectHLSEngineV3 } from "./utils/hlsEngine";
import { isChromiumUserAgent, playsMP4DefaultAudioTrack } from "./utils/browser";
import type { EngineCapabilities } from "./engine/capabilities";

/** App version reported to the server for diagnostics. */
const WEB_APP_VERSION = "web";

/**
 * Subtitle capabilities of the web player, identical for every delivery class:
 * the server exposes external and embedded text as session-scoped sidecars,
 * which it renders as WebVTT or ASS via JASSUB (with container font
 * attachments). Embedded PGS arrives as a lossless `.sup` sidecar drawn by
 * usePGSSubtitles. Embedded DVD/DVB bitmaps have no sidecar, so the server
 * still burns them in; it refuses external bitmap files outright.
 */
const WEB_SUBTITLE_CAPABILITIES: DeliverySubtitleCapabilitiesV3 = {
  embedded_text: true,
  sidecar_text: true,
  ass_styling: true,
  embedded_bitmap: true,
  sidecar_bitmap: false,
  font_attachments: true,
};

export interface HLSSupportProbe {
  supported: boolean;
  native: boolean;
  mse: boolean;
}

export function testMediaSourceType(mime: string): boolean {
  try {
    // Use the same MediaSource implementation that hls.js will attach.
    const browser = globalThis as typeof globalThis & {
      ManagedMediaSource?: typeof MediaSource;
      WebKitMediaSource?: typeof MediaSource;
      WebKitSourceBuffer?: typeof SourceBuffer;
    };
    const buffer = browser.SourceBuffer ?? browser.WebKitSourceBuffer;
    if (
      buffer &&
      (typeof buffer.prototype?.appendBuffer !== "function" ||
        typeof buffer.prototype?.remove !== "function")
    )
      return false;
    const source = browser.ManagedMediaSource ?? browser.MediaSource ?? browser.WebKitMediaSource;
    return source?.isTypeSupported(mime) ?? false;
  } catch {
    return false;
  }
}

export function detectHLSSupport(): HLSSupportProbe {
  let native = false;
  if (typeof document !== "undefined") {
    try {
      native = document.createElement("video").canPlayType("application/vnd.apple.mpegurl") !== "";
    } catch {
      // The browser may still support hls.js.
    }
  }
  // Match hls.js 1.7's startup probe without loading the player chunk.
  // An empty list of tested codecs alone does not rule out MediaSource.
  const mse = [
    "video/mp4;codecs=avc1.42E01E,mp4a.40.2",
    "video/mp4;codecs=av01.0.01M.08",
    "video/mp4;codecs=vp09.00.50.08",
    "audio/mp4;codecs=mp4a.40.2",
    "audio/mp4;codecs=fLaC",
  ].some(testMediaSourceType);
  return { supported: native || mse, native, mse };
}

export interface WebCapabilityProbe {
  /** Container names the browser reported support for. */
  containers: string[];
  /** Video codec names the browser reported support for. */
  codecsVideo: string[];
  /** Video codecs supported specifically by direct media-element playback. */
  progressiveCodecsVideo: string[];
  /** H.264 High 10 support in the media element and MediaSource respectively. */
  h264High10?: boolean;
  mseH264High10?: boolean;
  /** xHE-AAC support in the media element and MediaSource respectively. */
  xheAAC?: boolean;
  mseXHEAAC?: boolean;
  /** Audio codec names the browser reported support for. */
  codecsAudio: string[];
  /** Codecs accepted by MediaSource, independent of the media element. */
  mseCodecsAudio?: string[];
  mseCodecsVideo?: string[];
  /** Audio codecs supported specifically inside progressive MP4 delivery. */
  progressiveCodecsAudio: string[];
  /** Largest video size the browser decodes; never derived from the screen. */
  maxResolution: string;
  /** Best-effort HDR display detection. */
  hdr: boolean;
  /** A high-range video plane alone cannot present an HDR canvas. */
  graphicsHDR?: boolean;
  /** Structured HDR formats supported by the active browser output path. */
  hdrDetails: HDRCapabilitiesV3;
  /** Whether native HLS or hls.js can be used on this browser. */
  hls: boolean;
  /** Whether HLS is handled by the browser's native media element. */
  nativeHLS: boolean;
  /** Whether hls.js can use MediaSource when native HLS is also available. */
  mseHLS?: boolean;
}

function union(...lists: readonly (readonly string[])[]): string[] {
  return Array.from(new Set(lists.flat()));
}

/**
 * Builds the `client_capabilities` block. Every list is a flat declaration;
 * `codecs_video_hardware` mirrors `codecs_video` because a browser exposes no
 * way to tell software from hardware decode, and on the `declared` tier the
 * server treats the two lists identically.
 *
 * With the browser decode engine on, the device-level lists include what the
 * engine adds. The server reads these lists for every route and then narrows
 * each one by its delivery class, and only `original_http` carries the engine's
 * additions, so remux and HLS routes are unaffected.
 */
export function buildClientCapabilitiesV3(
  probe: WebCapabilityProbe,
  engine: EngineCapabilities | null = null,
): ClientCodecCapabilitiesV3 {
  const codecsVideo = union(
    probe.codecsVideo,
    probe.progressiveCodecsVideo,
    probe.mseCodecsVideo ?? [],
    engine?.videoCodecs ?? [],
  );
  // Report all usable depths first. Each delivery then narrows this list.
  const videoDecode: VideoDecodeCapabilityV3[] = [];
  if (codecsVideo.includes("h264")) {
    const high10 =
      probe.h264High10 || probe.mseH264High10 || engine?.hdrVideoCodecs.includes("h264");
    videoDecode.push({ codec: "h264", bit_depths: high10 ? [8, 10] : [8], hardware: false });
  }
  return {
    video_evidence: "declared",
    audio_evidence: "declared",
    codecs_video: codecsVideo,
    codecs_video_hardware: codecsVideo,
    codecs_audio: union(probe.codecsAudio, probe.mseCodecsAudio ?? [], engine?.audioCodecs ?? []),
    containers: union(probe.containers, engine?.containers ?? []),
    max_resolution: probe.maxResolution,
    hdr: probe.hdr,
    hdr_details: probe.hdrDetails,
    ...(videoDecode.length > 0 ? { video_decode: videoDecode } : {}),
  };
}

function buildDeliveryCapability(
  probe: WebCapabilityProbe,
  overrides: Partial<DeliveryCapabilityV3>,
  high10 = probe.h264High10,
  xheAAC = probe.xheAAC,
): DeliveryCapabilityV3 {
  const video = overrides.video_codecs ?? probe.codecsVideo;
  const audio = overrides.audio_decode_codecs ?? probe.codecsAudio;
  return {
    enabled: true,
    supported_on_device: true,
    containers: probe.containers,
    video_codecs: probe.codecsVideo,
    audio_decode_codecs: probe.codecsAudio,
    // A browser cannot bitstream audio to a receiver, and passthrough claims
    // are only ever honoured under the `exact` tier anyway.
    audio_passthrough_codecs: [],
    hdr_details: probe.hdrDetails,
    subtitles: WEB_SUBTITLE_CAPABILITIES,
    // The stream URL carries its own token; the player reloads the source
    // rather than refreshing headers in place.
    auth_header_refresh: false,
    validated_claims: [],
    transformations: [],
    ...overrides,
    // Older clients used an empty list to inherit device-wide capabilities.
    // Our probes distinguish a tested empty set from untested formats.
    features: [
      "explicit_codec_lists_v1",
      ...(video.includes("h264") && !high10 ? [FEATURE_H264_8BIT_ONLY_V3] : []),
      ...(audio.includes("aac") && !xheAAC ? [FEATURE_AAC_WITHOUT_XHE_V3] : []),
      ...(overrides.features ?? []),
    ],
  };
}

/** Original files may use the engine. A native-only HEVC decoder must
 * never acquire the engine's AV1 or VP9 color capabilities. */
function engineOriginalOverrides(
  probe: WebCapabilityProbe,
  original: Partial<DeliveryCapabilityV3>,
  engine: EngineCapabilities,
): Partial<DeliveryCapabilityV3> {
  return {
    ...original,
    containers: union(probe.containers, engine.containers),
    video_codecs: union(probe.codecsVideo, engine.videoCodecs),
    audio_decode_codecs: union(probe.codecsAudio, engine.audioCodecs),
    validated_claims: [
      ...(original.validated_claims ?? []),
      CLAIM_CLIENT_SELECTED_AUDIO_TRACK_V3,
      ...(probe.h264High10 && !engine.hdrVideoCodecs.includes("h264")
        ? ["native_only_h264_high10_v1"]
        : []),
      ...(probe.codecsVideo.includes("hevc") && !engine.videoCodecs.includes("hevc")
        ? ["native_only_hevc_v1"]
        : []),
      ...(engine.hdr && (!probe.hdr || (probe.graphicsHDR && engine.hdrOutput))
        ? engine.hdrVideoCodecs.map(
            (codec) => `${CLAIM_CLIENT_MANAGED_CODEC_RANGE_PREFIX_V3}${codec}_v1`,
          )
        : []),
    ],
  };
}

/**
 * Whether an SDR file could play differently between two serialized capability
 * reports. How the display shows HDR and how it scales the page differ between
 * a viewer's displays, and neither changes how the file itself is planned. An
 * HDR version of the title may suit the new display better; the next replan
 * finds it.
 */
export function mayChangeSDRPlan(before: string, after: string): boolean {
  const relevant = (report: string) =>
    JSON.stringify(
      JSON.parse(report, (key, value) => {
        if (key === "hdr" || key === "hdr_details" || key === "device_pixel_ratio") {
          return undefined;
        }
        if (key !== "validated_claims") return value;
        return (value as string[]).filter(
          (claim) => !claim.startsWith(CLAIM_CLIENT_MANAGED_CODEC_RANGE_PREFIX_V3),
        );
      }),
    );
  return relevant(before) !== relevant(after);
}

/** Opt-ins that depend on how the calling player recovers, not on the browser. */
export interface DeliveryRecoveryV3 {
  /**
   * The player answers a progressive stream's network error by reopening it at
   * its current position (VideoPlayer's reconnect). Only then may Chromium opt
   * into progressive_range_refusal_v1: a player without that reconnect would
   * treat the refusal as a failed route.
   */
  reopensProgressiveAtPosition?: boolean;
  /** The player keeps HLS segments on disk (`DiskBuffer`). */
  buffersOnDisk?: boolean;
}

/**
 * Builds the `deliveries` map. `original_http` and `progressive` ride the
 * `<video>` element directly; `hls` uses hls.js where MSE is available and the
 * media element's native HLS implementation otherwise. With the decode engine
 * on, `original_http` also covers what the engine can play.
 */
export function buildDeliveriesV3(
  probe: WebCapabilityProbe,
  userAgent = typeof navigator !== "undefined" ? navigator.userAgent : "",
  engine: EngineCapabilities | null = null,
  recovery: DeliveryRecoveryV3 = {},
): Partial<Record<DeliveryClassV3, DeliveryCapabilityV3>> {
  const nonProgressiveHDRDetails: HDRCapabilitiesV3 = {
    ...probe.hdrDetails,
    // The Dolby Vision and HDR10 probes cover direct progressive playback
    // through the media element after Silo normalizes the sample entry. They
    // say nothing about an untouched original or hls.js' MediaSource path.
    hdr10: false,
    dolby_vision_profiles: [],
    dolby_vision_profile_levels: [],
  };
  delete nonProgressiveHDRDetails.hdr10_max_width;
  delete nonProgressiveHDRDetails.hdr10_max_height;
  delete nonProgressiveHDRDetails.hdr10_max_frame_rate;
  delete nonProgressiveHDRDetails.hdr10_max_bitrate_kbps;
  const nativeHLSPreferred = probe.nativeHLS && isSafariBrowserV3(userAgent);
  const useNativeHLS =
    selectHLSEngineV3(undefined, probe.nativeHLS, probe.mseHLS ?? true, nativeHLSPreferred) ===
    "native";
  // Falling back to native HLS doesn't prove HDR support there. Keep
  // non-Safari HDR evidence on the progressive route.
  const progressiveHDRDetails = nativeHLSPreferred ? nonProgressiveHDRDetails : probe.hdrDetails;
  const hlsHDRDetails = nativeHLSPreferred ? probe.hdrDetails : nonProgressiveHDRDetails;
  const hlsVideoCodecs = useNativeHLS
    ? probe.progressiveCodecsVideo
    : (probe.mseCodecsVideo ?? probe.codecsVideo);
  // WebKit rejects MP3 in fragmented MP4 HLS, whatever it says about MP4 files.
  const hlsAudioCodecs = useNativeHLS
    ? probe.progressiveCodecsAudio.filter((codec) => codec !== "mp3")
    : (probe.mseCodecsAudio ?? probe.codecsAudio);
  const original: Partial<DeliveryCapabilityV3> = {
    hdr_details: nonProgressiveHDRDetails,
    validated_claims: playsMP4DefaultAudioTrack(userAgent)
      ? [CLAIM_NATIVE_MP4_DEFAULT_AUDIO_V3]
      : [],
  };
  // Only hls.js lets the disk buffer supply segments.
  const cachesHLS = recovery.buffersOnDisk === true && !useNativeHLS;
  return {
    original_http: buildDeliveryCapability(
      probe,
      engine ? engineOriginalOverrides(probe, original, engine) : original,
      probe.h264High10 || engine?.hdrVideoCodecs.includes("h264"),
    ),
    progressive: buildDeliveryCapability(probe, {
      video_codecs: probe.progressiveCodecsVideo,
      audio_decode_codecs: probe.progressiveCodecsAudio,
      hdr_details: progressiveHDRDetails,
      // Chromium reports a refused mid-stream range as a network error, which
      // a player that reopens at its position recovers from. Other media
      // loaders and players keep the plain stream.
      features:
        recovery.reopensProgressiveAtPosition && isChromiumUserAgent(userAgent)
          ? [FEATURE_PROGRESSIVE_RANGE_REFUSAL_V3]
          : [],
    }),
    hls: buildDeliveryCapability(
      probe,
      {
        supported_on_device: probe.hls,
        ...(probe.hls ? {} : { failure_reason: "media_source_extensions_unavailable" }),
        containers: ["hls"],
        video_codecs: hlsVideoCodecs,
        audio_decode_codecs: hlsAudioCodecs,
        features: useNativeHLS
          ? ["native_hls_playback_v1"]
          : cachesHLS
            ? [FEATURE_HLS_CLIENT_CACHE_V3]
            : [],
        hdr_details: hlsHDRDetails,
      },
      useNativeHLS ? probe.h264High10 : probe.mseH264High10,
      useNativeHLS ? probe.xheAAC : probe.mseXHEAAC,
    ),
  };
}

/**
 * Measured downlink in kbps for the planner's Auto choice: a source that fits
 * the estimate plays as-is, and only one that does not is converted.
 *
 * A fresh measurement from the background bandwidth probe is used, unless the
 * link is metered (Data Saver or cellular): that measurement was taken on
 * another link, and a metered one is never probed. `connection.downlink` is
 * never used: browsers round and cap it (Chromium at 10 Mbps), so it is a
 * guess, not a measurement. Returns undefined when nothing was measured, which
 * lets Auto send the source, under any limit the server learned.
 */
export function detectBandwidthEstimateKbpsV3(): number | undefined {
  return onMeteredConnection() ? undefined : readMeasuredBandwidthKbps();
}

/** Bounded (≤128 chars) opaque platform detail; the server treats it as text. */
function boundedDetail(value: string | undefined): string | undefined {
  if (!value) return undefined;
  const trimmed = value.trim();
  if (trimmed.length === 0) return undefined;
  return trimmed.slice(0, 128);
}

/**
 * Builds `client_playback_context`. `output.output_context_id` is deliberately
 * omitted: the browser exposes no stable identity for the current output route,
 * and the server only ever compares that token for equality, so a synthesized
 * value would invalidate plans at random.
 */
export function buildClientPlaybackContextV3(
  probe: WebCapabilityProbe,
  engine: EngineCapabilities | null = null,
  recovery: DeliveryRecoveryV3 = {},
): ClientPlaybackContextV3 {
  const platformDetails: Record<string, string> = {};
  const userAgent = boundedDetail(typeof navigator !== "undefined" ? navigator.userAgent : "");
  if (userAgent) platformDetails["user_agent"] = userAgent;
  if (typeof window !== "undefined" && typeof window.devicePixelRatio === "number") {
    platformDetails["device_pixel_ratio"] = String(window.devicePixelRatio);
  }

  return {
    protocol_version: PROTOCOL_V3,
    form_factor: detectFormFactor(),
    app_version: WEB_APP_VERSION,
    device: {
      platform: "web",
      ...(Object.keys(platformDetails).length > 0 ? { platform_details: platformDetails } : {}),
    },
    output: { hdr_details: probe.hdrDetails },
    deliveries: buildDeliveriesV3(
      probe,
      typeof navigator !== "undefined" ? navigator.userAgent : "",
      engine,
      recovery,
    ),
  };
}
