import type { Translate } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import type { MessageKey } from "@/locales/keys";

// Keep the technical code visible when the catalog has no specific label.
const REFUSAL_REASON_KEYS: Record<string, MessageKey> = {
  stream_limit_reached: "web.admin.insights.problems.reason.stream_limit_reached",
  transcode_limit_reached: "web.admin.insights.problems.reason.transcode_limit_reached",
  transcoding_disabled: "web.admin.insights.problems.reason.transcoding_disabled",
  local_transcode_disabled: "web.admin.insights.problems.reason.local_transcode_disabled",
  audio_transcoding_disabled: "web.admin.insights.problems.reason.audio_transcoding_disabled",
  bitrate_policy_unavailable: "web.admin.insights.problems.reason.bitrate_policy_unavailable",
  policy_denied: "web.admin.insights.problems.reason.policy_denied",
  routing_policy_unsatisfied: "web.admin.insights.problems.reason.routing_policy_unsatisfied",
  client_hls_unsupported: "web.admin.insights.problems.reason.client_hls_unsupported",
  hdr_transcode_unsupported: "web.admin.insights.problems.reason.hdr_transcode_unsupported",
  audio_conversion_unsupported: "web.admin.insights.problems.reason.audio_conversion_unsupported",
  video_conversion_unsupported: "web.admin.insights.problems.reason.video_conversion_unsupported",
  dv_conversion_unsupported: "web.admin.insights.problems.reason.dv_conversion_unsupported",
  subtitle_conversion_unsupported:
    "web.admin.insights.problems.reason.subtitle_conversion_unsupported",
  subtitle_burn_in_source_unsupported:
    "web.admin.insights.problems.reason.subtitle_burn_in_source_unsupported",
  subtitle_codec_unsupported: "web.admin.insights.problems.reason.subtitle_codec_unsupported",
  subtitle_track_invalid: "web.admin.insights.problems.reason.subtitle_track_invalid",
  subtitle_track_unavailable: "web.admin.insights.problems.reason.subtitle_track_unavailable",
  subtitle_unavailable_in_version:
    "web.admin.insights.problems.reason.subtitle_unavailable_in_version",
  no_alternate_version: "web.admin.insights.problems.reason.no_alternate_version",
  adaptation_unavailable: "web.admin.insights.problems.reason.adaptation_unavailable",
  adaptation_exhausted: "web.admin.insights.problems.reason.adaptation_exhausted",
  source_unreadable: "web.admin.insights.problems.reason.source_unreadable",
  source_unavailable: "web.admin.insights.problems.reason.source_unavailable",
  source_metadata_incomplete: "web.admin.insights.problems.reason.source_metadata_incomplete",
  conversion_tool_unavailable: "web.admin.insights.problems.reason.conversion_tool_unavailable",
  transcode_start_failed: "web.admin.insights.problems.reason.transcode_start_failed",
  transcode_node_unavailable: "web.admin.insights.problems.reason.transcode_node_unavailable",
  capacity_unavailable: "web.admin.insights.problems.reason.capacity_unavailable",
  route_capacity_unavailable: "web.admin.insights.problems.reason.route_capacity_unavailable",
  internal_error: "web.admin.insights.problems.reason.internal_error",
};

export function refusalReasonLabel(t: Translate, code: string): string {
  const key = Object.hasOwn(REFUSAL_REASON_KEYS, code) ? REFUSAL_REASON_KEYS[code] : undefined;
  if (key) return t(key);
  const label =
    code === "subtitle_artifact_unavailable"
      ? t("web.player.watch.subtitleTrackUnusable")
      : t("web.player.watch.playbackUnavailable");
  return `${label} (${code})`;
}

export function formatCount(count: number): string {
  return count.toLocaleString(formatLocale());
}

/**
 * A client, platform or device name as the server groups it: an empty value or
 * the server's English "Unknown" stands for a session that reported none.
 */
export function displayName(t: Translate, value: string): string {
  return value === "" || value === "Unknown"
    ? t("web.admin.insights.problems.group.unknown")
    : value;
}
