import type { components } from "@/api/v2/schema";
import type { MessageKey, Translate } from "@/i18n";

/**
 * Words for what the server does with a live channel's stream: the method,
 * each reason it changes the stream, and why a session failed. The player's
 * playback information, Activity and the Live TV insights say them the same
 * way (the admin pages' own labels are in `admin-insights/liveTvText.ts`).
 * The server's codes are stable; a code this build does not know is shown as
 * itself.
 */

/** A viewer's playback information: their own session's. */
export type LivePlayback = components["schemas"]["TVLiveSessionPlayback"];
/** A reason, as the viewer's and the administrator's playback both carry it. */
export type LivePlanReason = Pick<components["schemas"]["TVLivePlanReason"], "code" | "value">;

const METHOD: Record<string, MessageKey> = {
  copy: "web.player.info.delivery.directPlay",
  direct_stream: "web.player.info.delivery.directStream",
  transcode: "web.player.info.delivery.transcode",
};

/** The method in the on-demand player's words: Direct Play, Direct Streaming, Transcode. */
export function liveMethodText(t: Translate, method: string | undefined): string {
  const key = method ? METHOD[method] : undefined;
  return key ? t(key) : (method ?? "");
}

/** AAC profiles as people write them after "AAC": Main, HE v2. */
export const AAC_PROFILE_NAMES: Record<string, string> = {
  main: "Main",
  lc: "LC",
  ssr: "SSR",
  ltp: "LTP",
  he: "HE",
  he_v2: "HE v2",
};

const WHAT_COPY_FOUND: Record<string, MessageKey> = {
  open_gop: "web.tv.live.reason.copyUnsafe.openGop",
  field_coding: "web.tv.live.reason.copyUnsafe.fields",
  not_8bit_420: "web.tv.live.reason.copyUnsafe.format",
  keyframes_too_far: "web.tv.live.reason.copyUnsafe.keyframes",
  parameter_sets: "web.tv.live.reason.copyUnsafe.parameterSets",
};

const WHY_NO_HEVC: Record<string, MessageKey> = {
  not_declared: "web.tv.live.reason.hevcNotGiven.notDeclared",
  not_hdr: "web.tv.live.reason.hevcNotGiven.notHdr",
  too_large: "web.tv.live.reason.hevcNotGiven.tooLarge",
  too_fast: "web.tv.live.reason.hevcNotGiven.tooFast",
};

/** The HDR formats a live channel can have, as people write them. */
export const HDR_NAMES: Record<string, string> = { hdr10: "HDR10", hlg: "HLG" };

/** One reason, as a sentence. */
export function liveReasonText(t: Translate, reason: LivePlanReason): string {
  const value = reason.value ?? "";
  const unknown = value === "unknown";
  switch (reason.code) {
    case "hevc_not_given": {
      const key = WHY_NO_HEVC[value];
      if (key) return t(key);
      break;
    }
    case "hdr":
      return t("web.tv.live.reason.hdr", { format: HDR_NAMES[value] ?? value });
    case "reduced":
      return t("web.tv.live.reason.reduced");
    case "video_codec_not_h264":
      return t("web.tv.live.reason.videoCodec", { codec: codecName(value) });
    case "interlaced":
      return t("web.tv.live.reason.interlaced");
    case "bit_depth":
      return unknown
        ? t("web.tv.live.reason.bitDepthUnknown")
        : t("web.tv.live.reason.bitDepth", { depth: value });
    case "chroma":
      return unknown
        ? t("web.tv.live.reason.chromaUnknown")
        : t("web.tv.live.reason.chroma", { chroma: value });
    case "too_large":
      return t("web.tv.live.reason.tooLarge", { size: value });
    case "copy_unsafe": {
      const key = WHAT_COPY_FOUND[value];
      return key ? t(key) : t("web.tv.live.reason.copyUnsafe.unknown");
    }
    case "audio_codec":
      return t("web.tv.live.reason.audioCodec", { codec: codecName(value) });
    case "audio_profile":
      if (value === "may_be_he") return t("web.tv.live.reason.audioProfileMayBeHe");
      return unknown
        ? t("web.tv.live.reason.audioProfileUnknown")
        : t("web.tv.live.reason.audioProfile", { profile: AAC_PROFILE_NAMES[value] ?? value });
    case "audio_gaps":
      return t("web.tv.live.reason.audioGaps");
    case "audio_channels":
      return unknown
        ? t("web.tv.live.reason.audioChannelsUnknown")
        : t("web.tv.live.reason.audioChannels", { channels: value });
  }
  return t("web.tv.live.reason.unknownCode", { code: reason.code });
}

const CODEC_NAMES: Record<string, string> = {
  h264: "H.264",
  mpeg2video: "MPEG-2",
  mpeg1video: "MPEG-1",
  hevc: "HEVC",
  aac: "AAC",
  aac_latm: "AAC (LATM)",
  ac3: "AC-3",
  eac3: "E-AC-3",
  mp2: "MP2",
  mp3: "MP3",
  opus: "Opus",
  dts: "DTS",
};

/** A codec as people write it: H.264, AC-3. */
export function codecName(codec: string | undefined): string {
  if (!codec) return "";
  return CODEC_NAMES[codec] ?? codec.toUpperCase();
}
