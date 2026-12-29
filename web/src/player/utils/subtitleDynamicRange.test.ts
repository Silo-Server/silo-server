import { describe, expect, it } from "vitest";
import { resolveWebSubtitleDynamicRange } from "./subtitleDynamicRange";

const hdrOutput = {
  browserEngineActive: false,
  displaySupportsHdr: true,
  isWebKit: false,
};

describe("resolveWebSubtitleDynamicRange", () => {
  it.each([
    [{ hdr10: true }, "hdr"],
    [{ hdr10_plus: true }, "hdr"],
    [{ hlg: true }, "hdr"],
    [{ dolby_vision: true, hdr10: true }, "dolbyVision"],
  ])("prefers the negotiated video claims %j", (video, expected) => {
    expect(
      resolveWebSubtitleDynamicRange({
        ...hdrOutput,
        plan: { claims: { video }, effective_recipe: { dynamic_range: "sdr" } },
      }),
    ).toBe(expected);
  });

  it("uses SDR for the tone-mapping presenter even when the plan and display support HDR", () => {
    expect(
      resolveWebSubtitleDynamicRange({
        ...hdrOutput,
        browserEngineActive: true,
        isWebKit: true,
        plan: { claims: { video: { dolby_vision: true } } },
      }),
    ).toBe("sdr");
  });
});
