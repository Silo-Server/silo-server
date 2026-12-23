import type { SubtitleDynamicRange } from "@/lib/subtitleBrightness";
import type { EffectiveRecipeV3, VideoClaimsV3 } from "../protocol-v3";

interface SubtitleDynamicRangeOptions {
  browserEngineActive: boolean;
  browserEngineOutput?: "sdr" | "hdr";
  plan?: {
    claims?: { video?: Partial<VideoClaimsV3> };
    effective_recipe?: Pick<EffectiveRecipeV3, "dynamic_range">;
  } | null;
  displaySupportsHdr: boolean;
  isWebKit: boolean;
}

export function resolveWebSubtitleDynamicRange({
  browserEngineActive,
  browserEngineOutput,
  plan,
  displaySupportsHdr,
  isWebKit,
}: SubtitleDynamicRangeOptions): SubtitleDynamicRange {
  // The engine presents compatible base layers as HDR or SDR, never DV.
  if (browserEngineActive) return browserEngineOutput ?? "sdr";
  // Safari can show native HDR on a display that reports standard range.
  if (!displaySupportsHdr && !isWebKit) return "sdr";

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
