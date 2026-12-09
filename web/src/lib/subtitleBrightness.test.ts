import { describe, expect, it } from "vitest";
import {
  DEFAULT_SUBTITLE_BRIGHTNESS,
  brightnessForRange,
  parseSubtitleBrightness,
  subtitleBrightnessFilter,
} from "./subtitleBrightness";

describe("parseSubtitleBrightness", () => {
  it("accepts an object and its JSON representation", () => {
    const value = { sdr: 10, hdr: 60, dolbyVision: 100 };
    expect(parseSubtitleBrightness(value)).toEqual(value);
    expect(parseSubtitleBrightness(JSON.stringify(value))).toEqual(value);
    expect(brightnessForRange(value, "hdr")).toBe(60);
  });

  it.each([null, "bad JSON", JSON.stringify("text"), 12, [], {}])(
    "defaults missing or malformed data (%j)",
    (value) => {
      expect(parseSubtitleBrightness(value)).toEqual(DEFAULT_SUBTITLE_BRIGHTNESS);
    },
  );

  it.each([9, 101, 50.5, "50", NaN, Infinity, null])("defaults an invalid range (%s)", (hdr) => {
    expect(parseSubtitleBrightness({ hdr, sdr: 20 })).toEqual({
      sdr: 20,
      hdr: 100,
      dolbyVision: 100,
    });
  });
});

describe("subtitleBrightnessFilter", () => {
  it.each([
    [-1, "brightness(0.1)"],
    [10, "brightness(0.1)"],
    [65, "brightness(0.65)"],
    [99, "brightness(0.99)"],
    [100, undefined],
    [101, undefined],
  ])("maps %s%% to %s", (brightness, filter) => {
    expect(subtitleBrightnessFilter(brightness)).toBe(filter);
  });
});
