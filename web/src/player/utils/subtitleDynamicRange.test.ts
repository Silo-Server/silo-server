import { describe, expect, it } from "vitest";
import { resolveWebSubtitleDynamicRange } from "./subtitleDynamicRange";

const hdrOutput = {
  browserEngineActive: false,
  displaySupportsHdr: true,
  isWebKit: false,
};

describe("resolveWebSubtitleDynamicRange", () => {
  it.each([
    ["sdr", "sdr"],
    ["hdr10", "hdr"],
    ["hdr10_plus", "hdr"],
    ["hlg", "hdr"],
    ["hdr_unknown", "hdr"],
    ["dolby_vision", "dolbyVision"],
  ])("uses delivery recipe %s when claims do not specify HDR", (dynamic_range, expected) => {
    expect(
      resolveWebSubtitleDynamicRange({
        ...hdrOutput,
        plan: { claims: { video: { hdr10: false } }, effective_recipe: { dynamic_range } },
      }),
    ).toBe(expected);
  });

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

  it("applies HDR subtitle brightness to extended base layers even for DV sources", () => {
    expect(
      resolveWebSubtitleDynamicRange({
        ...hdrOutput,
        browserEngineActive: true,
        browserEngineOutput: "hdr",
        plan: { effective_recipe: { dynamic_range: "dolby_vision" } },
      }),
    ).toBe("hdr");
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

  it("follows the current display without a new playback plan", () => {
    const plan = { claims: { video: { dolby_vision: true } } };
    expect(resolveWebSubtitleDynamicRange({ ...hdrOutput, plan })).toBe("dolbyVision");
    expect(resolveWebSubtitleDynamicRange({ ...hdrOutput, plan, displaySupportsHdr: false })).toBe(
      "sdr",
    );
  });

  it("retains the negotiated range on WebKit when the display reports SDR", () => {
    expect(
      resolveWebSubtitleDynamicRange({
        ...hdrOutput,
        displaySupportsHdr: false,
        isWebKit: true,
        plan: { claims: { video: { hdr10: true } } },
      }),
    ).toBe("hdr");
  });

  it("uses SDR before a plan arrives", () => {
    expect(resolveWebSubtitleDynamicRange(hdrOutput)).toBe("sdr");
  });
});
