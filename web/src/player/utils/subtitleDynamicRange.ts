import type { SubtitleDynamicRange } from "@/lib/subtitleBrightness";
import type { EffectiveRecipeV3, VideoClaimsV3 } from "../protocol-v3";

interface SubtitleDynamicRangeOptions {
  browserEngineActive: boolean;
  plan?: {
    claims?: { video?: Partial<VideoClaimsV3> };
    effective_recipe?: Pick<EffectiveRecipeV3, "dynamic_range">;
  } | null;
  displaySupportsHdr: boolean;
  isWebKit: boolean;
}

export function resolveWebSubtitleDynamicRange({
  browserEngineActive,
  plan,
  displaySupportsHdr,
  isWebKit,
}: SubtitleDynamicRangeOptions): SubtitleDynamicRange {
  // The WebGPU presenter outputs SDR. On WebKit the display query can report
  // standard dynamic range even when Safari is presenting HDR on an XDR panel.
  if (browserEngineActive || (!displaySupportsHdr && !isWebKit)) return "sdr";

  const claims = plan?.claims?.video;
  if (claims?.dolby_vision) return "dolbyVision";
  if (claims?.hdr10 || claims?.hdr10_plus || claims?.hlg) return "hdr";

  switch (plan?.effective_recipe?.dynamic_range) {
    case "dolby_vision":
      return "dolbyVision";
    case "hdr10":
    case "hdr10_plus":
    case "hlg":
    case "hdr_unknown":
      return "hdr";
    default:
      return "sdr";
  }
}
