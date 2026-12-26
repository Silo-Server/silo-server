import type { MessageKey, Translate } from "@/i18n";

/** Admin labels for live TV: short reasons for counts, and why a session failed. */

const REASON_LABEL: Record<string, MessageKey> = {
  hevc_not_given: "web.admin.insights.liveTv.reason.hevcNotGiven",
  hdr: "web.admin.insights.liveTv.reason.hdr",
  reduced: "web.admin.insights.liveTv.reason.reduced",
  too_slow: "web.admin.insights.liveTv.failure.tooSlow",
  video_codec_not_h264: "web.admin.insights.liveTv.reason.videoCodec",
  interlaced: "web.admin.insights.liveTv.reason.interlaced",
  bit_depth: "web.admin.insights.liveTv.reason.bitDepth",
  chroma: "web.admin.insights.liveTv.reason.chroma",
  too_large: "web.admin.insights.liveTv.reason.tooLarge",
  copy_unsafe: "web.admin.insights.liveTv.reason.copyUnsafe",
  audio_codec: "web.admin.insights.liveTv.reason.audioCodec",
  audio_profile: "web.admin.insights.liveTv.reason.audioProfile",
  audio_channels: "web.admin.insights.liveTv.reason.audioChannels",
  audio_gaps: "web.admin.insights.liveTv.reason.audioGaps",
};

/** Labels for a reason the stream did not state, audio that may be HE-AAC, or HDR alone. */
const REASON_VALUE_LABEL: Record<string, MessageKey> = {
  "hevc_not_given=not_hdr": "web.admin.insights.liveTv.reason.hevcNotGivenHdr",
  "bit_depth=unknown": "web.admin.insights.liveTv.reason.bitDepthUnknown",
  "chroma=unknown": "web.admin.insights.liveTv.reason.chromaUnknown",
  "audio_profile=unknown": "web.admin.insights.liveTv.reason.audioProfileUnknown",
  "audio_profile=may_be_he": "web.admin.insights.liveTv.reason.audioProfileMayBeHe",
  "audio_channels=unknown": "web.admin.insights.liveTv.reason.audioChannelsUnknown",
};

/**
 * A short label for a reason, for counts in the insights: by its code, or by
 * its code and value where the server counts that value apart ("not stated").
 */
export function liveReasonLabel(t: Translate, code: string, value?: string): string {
  const key = (value ? REASON_VALUE_LABEL[`${code}=${value}`] : undefined) ?? REASON_LABEL[code];
  return key ? t(key) : value ? `${code}=${value}` : code;
}

const FAILURE: Record<string, MessageKey> = {
  limit_source: "web.admin.insights.liveTv.failure.limitSource",
  limit_server: "web.admin.insights.liveTv.failure.limitServer",
  limit_account: "web.admin.insights.liveTv.failure.limitAccount",
  unsupported_source: "web.admin.insights.liveTv.failure.unsupported",
  too_large_to_convert: "web.admin.insights.liveTv.failure.tooLargeToConvert",
  conversion_too_slow: "web.admin.insights.liveTv.failure.tooSlow",
  upstream_denied: "web.admin.insights.liveTv.failure.denied",
  blocked_address: "web.admin.insights.liveTv.failure.blocked",
  upstream_unavailable: "web.admin.insights.liveTv.failure.unreachable",
  upstream_lost: "web.admin.insights.liveTv.failure.lost",
  ingest_ended: "web.admin.insights.liveTv.failure.ingestEnded",
  repeating_clip: "web.admin.insights.liveTv.failure.repeatingClip",
  stopped_by_admin: "web.admin.insights.liveTv.failure.stoppedByAdmin",
  coordination: "web.admin.insights.liveTv.failure.otherServer",
  owner_unreachable: "web.admin.insights.liveTv.failure.otherServer",
  conversion_off: "web.admin.insights.liveTv.failure.conversionOff",
  conversion_limit: "web.admin.insights.liveTv.failure.conversionLimit",
  policy_denied: "web.admin.insights.problems.reason.policy_denied",
  server_stopping: "web.admin.insights.liveTv.failure.serverStopped",
};

/** Why a live session failed: a refusal or an end reason. */
export function liveFailureText(t: Translate, code: string): string {
  const key = FAILURE[code];
  return key ? t(key) : code;
}
