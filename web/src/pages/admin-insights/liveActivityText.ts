import type { AdminTvIngest } from "@/api/v2/adminTvLive";
import {
  AAC_PROFILE_NAMES,
  HDR_NAMES,
  codecName,
  liveReasonText,
} from "@/components/tv/livePlaybackText";
import type { LivePlanReason } from "@/components/tv/livePlaybackText";
import type { MessageKey, Translate } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatChannels, formatSampleRate } from "@/lib/mediaFormat";
import { formatDecimal } from "@/lib/numberFormat";

import { liveReasonLabel } from "./liveTvText";

/**
 * Words for a live session on Activity, in the library card's form: short
 * labels and values, never the player's sentences (those stay a tooltip).
 */

type LivePlayback = NonNullable<AdminTvIngest["playback"]>;

/** The library's method bucket a live method shows as: a copy is Direct Play. */
export function liveActivityMethod(method: string | undefined): string {
  switch (method) {
    case "copy":
      return "direct";
    case "direct_stream":
    case "transcode":
      return method;
    default:
      return "";
  }
}

const METHOD_DESCRIPTION: Record<string, MessageKey> = {
  copy: "web.admin.tv.live.activity.method.copy",
  direct_stream: "web.admin.tv.live.activity.method.directStream",
  transcode: "web.admin.tv.live.activity.method.transcode",
};

/** What the method means for a live channel, beside its badge. */
export function liveMethodDescription(t: Translate, method: string): string {
  const key = METHOD_DESCRIPTION[method];
  return key ? t(key) : "";
}

const COPY_FOUND: Record<string, MessageKey> = {
  open_gop: "web.admin.tv.live.activity.copyFound.openGop",
  field_coding: "web.admin.tv.live.activity.copyFound.fields",
  not_8bit_420: "web.admin.tv.live.activity.copyFound.format",
  keyframes_too_far: "web.admin.tv.live.activity.copyFound.keyframes",
  parameter_sets: "web.admin.tv.live.activity.copyFound.parameterSets",
};

/** A reason as a short label and its value ("" when the label says it all), and its sentence. */
export interface LiveReasonParts {
  label: string;
  value: string;
  sentence: string;
}

export function liveReasonParts(t: Translate, reason: LivePlanReason): LiveReasonParts {
  const raw = reason.value ?? "";
  // A value the stream did not state, audio that may be HE-AAC, or HDR alone has a label of its own.
  const own = raw === "unknown" || raw === "may_be_he" || raw === "not_hdr";
  const label = liveReasonLabel(t, reason.code, own ? raw : undefined);
  let value = "";
  if (!own && raw) {
    switch (reason.code) {
      case "video_codec_not_h264":
      case "audio_codec":
        value = codecName(raw);
        break;
      case "bit_depth":
        value = t("web.tv.live.info.formatValue", { depth: raw, chroma: "" }).trim();
        break;
      case "hevc_not_given":
        // The label says it, and the sentence says which.
        break;
      case "hdr":
        value = HDR_NAMES[raw] ?? raw;
        break;
      case "copy_unsafe":
        value = COPY_FOUND[raw] ? t(COPY_FOUND[raw]) : "";
        break;
      case "audio_profile":
        value = `AAC ${AAC_PROFILE_NAMES[raw] ?? raw}`;
        break;
      case "audio_channels":
        value = formatChannels(Number(raw)) || raw;
        break;
      default:
        value = raw;
    }
  }
  return { label, value, sentence: liveReasonText(t, reason) };
}

/** "Label: value", or the label alone. */
export function liveReasonShort(t: Translate, parts: LiveReasonParts): string {
  return parts.value
    ? t("web.admin.tv.live.activity.reasonValue", { label: parts.label, value: parts.value })
    : parts.label;
}

/** A size as the library's details write it: "1280×720", and "1920×1080i" for interlaced video. */
function dimensions(width: number, height: number, interlaced: boolean): string {
  return `${width}×${height}${interlaced ? "i" : ""}`;
}

function scan(height: number | undefined, interlaced: boolean): string {
  return height ? `${height}${interlaced ? "i" : "p"}` : "";
}

function join(...parts: (string | undefined)[]): string {
  return parts.filter(Boolean).join(" ");
}

/** The source's video, short for a card ("1080i H.264") or whole for the details. */
export function liveSourceVideo(t: Translate, playback: LivePlayback, whole = false): string {
  const s = playback.source;
  const picture =
    whole && s.width && s.height
      ? dimensions(s.width, s.height, s.interlaced)
      : scan(s.height, s.interlaced);
  const profile =
    whole && s.video_profile
      ? s.video_profile.charAt(0).toUpperCase() + s.video_profile.slice(1)
      : "";
  const rate =
    whole && s.frame_rate
      ? t("web.tv.live.info.fps", { rate: formatDecimal(s.frame_rate, 2, 0) })
      : "";
  return joinList([join(picture, codecName(s.video_codec), profile), rate].filter(Boolean));
}

/** The video the player receives, in the same form; the source's for a copy. */
export function liveDeliveredVideo(t: Translate, playback: LivePlayback, whole = false): string {
  const v = playback.video;
  if (v.action === "copy") return liveSourceVideo(t, playback, whole);
  const interlaced = playback.source.interlaced && !v.deinterlaced;
  const picture =
    whole && v.width && v.height
      ? dimensions(v.width, v.height, interlaced)
      : scan(v.height, interlaced);
  return join(picture, codecName(v.codec));
}

/** What the source's picture is beyond its size: "HDR10", "10-bit". */
export function liveSourceTags(t: Translate, { source }: LivePlayback): (string | null)[] {
  return [
    source.dynamic_range ? (HDR_NAMES[source.dynamic_range] ?? source.dynamic_range) : null,
    source.bit_depth && source.bit_depth > 8
      ? t("web.tv.live.info.formatValue", { depth: String(source.bit_depth), chroma: "" }).trim()
      : null,
  ];
}

/** The rate the player receives. An untouched stream leaves as it comes. */
export function liveDeliveredKbps(playback: LivePlayback | undefined): number | undefined {
  if (!playback) return undefined;
  return (
    playback.health.output_bitrate_kbps ||
    (playback.method === "copy" ? playback.source.bitrate_kbps : undefined)
  );
}

/** The source's audio ("AC-3 5.1"), with its sample rate in the details. */
export function liveSourceAudio(playback: LivePlayback, whole = false): string {
  const s = playback.source;
  const rate = whole ? formatSampleRate(s.audio_sample_rate, "") : "";
  return joinList(
    [join(codecName(s.audio_codec), formatChannels(s.audio_channels)), rate].filter(Boolean),
  );
}

/** The audio the player receives; the source's for a copy, "" for none. */
export function liveDeliveredAudio(playback: LivePlayback, whole = false): string {
  const a = playback.audio;
  if (a.action === "none") return "";
  if (a.action === "copy") return liveSourceAudio(playback, whole);
  return join(codecName(a.codec), formatChannels(a.channels));
}
