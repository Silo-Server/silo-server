import { describe, expect, it } from "vitest";
import { parseSubtitleBrightness } from "./subtitleBrightness";

describe("parseSubtitleBrightness", () => {
  it.each([9, 101, 50.5, "50", NaN, Infinity, null])("defaults an invalid range (%s)", (hdr) => {
    expect(parseSubtitleBrightness({ hdr, sdr: 20 })).toEqual({
      sdr: 20,
      hdr: 100,
      dolbyVision: 100,
    });
  });
});
