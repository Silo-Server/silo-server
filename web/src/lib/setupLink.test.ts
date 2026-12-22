import { describe, expect, it } from "vitest";
import { isHandheldDevice } from "./handheld";
import { parseSetupLink } from "./setupLink";
import vectors from "./setupLink.vectors.json";

describe("parseSetupLink", () => {
  // The shared vectors (contracts/setup-links/v1/vectors.json): every valid
  // link reads as its address and code, every invalid one is refused.
  for (const c of vectors.cases) {
    it(`${c.valid ? "reads" : "refuses"} ${c.name}`, () => {
      const got = parseSetupLink(c.link);
      if (c.valid) expect(got).toEqual({ address: c.address, code: c.code });
      else expect(got).toBeNull();
    });
  }
});

describe("isHandheldDevice", () => {
  it.each([
    [
      "iPhone",
      "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148",
      5,
      true,
    ],
    [
      "Android phone",
      "Mozilla/5.0 (Linux; Android 15; Pixel 8) AppleWebKit/537.36 Chrome/131 Mobile Safari/537.36",
      5,
      true,
    ],
    [
      "Android tablet",
      "Mozilla/5.0 (Linux; Android 15; Pixel Tablet) AppleWebKit/537.36 Chrome/131 Safari/537.36",
      5,
      true,
    ],
    [
      "iPad asking for the desktop site",
      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 Version/18.0 Safari/605.1.15",
      5,
      true,
    ],
    [
      "a Mac",
      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 Version/18.0 Safari/605.1.15",
      0,
      false,
    ],
    [
      "a Windows laptop with a touch screen",
      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/131 Safari/537.36",
      10,
      false,
    ],
  ])("%s", (_name, userAgent, maxTouchPoints, want) => {
    expect(isHandheldDevice({ userAgent, maxTouchPoints })).toBe(want);
  });
});
