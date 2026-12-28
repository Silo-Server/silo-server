import { describe, expect, it } from "vitest";

import { DEFAULT_ON_SCREEN_LOGO, logoIsUp, type OnScreenLogo } from "./onScreenLogo";

const every10for20: OnScreenLogo = {
  ...DEFAULT_ON_SCREEN_LOGO,
  every_seconds: 600,
  show_seconds: 20,
};

/** The seconds at which the logo comes up and goes, over the first `length` seconds. */
function showings(logo: OnScreenLogo, length: number, quiet?: { start: number; end: number }[]) {
  const edges: number[] = [];
  for (let second = 0, up = false; second < length; second++) {
    const now = logoIsUp(logo, second, quiet);
    if (now !== up) edges.push(second);
    up = now;
  }
  return edges;
}

describe("when the logo is up", () => {
  it("comes up once a period, by the position in the program", () => {
    expect(showings(every10for20, 1300)).toEqual([0, 20, 600, 620, 1200, 1220]);
  });

  it("waits for an intro to end, through one span into the next", () => {
    const quiet = [
      { start: 0, end: 45 },
      { start: 45, end: 90 },
    ];
    expect(showings(every10for20, 700, quiet)).toEqual([90, 110, 600, 620]);
  });

  it("goes when the credits begin, and skips a period they fill", () => {
    const quiet = [{ start: 610, end: 1900 }];
    expect(showings(every10for20, 2000, quiet)).toEqual([0, 20, 600, 610, 1900, 1920]);
    // 1900 is in the period due at 1800; the one due at 1200 had no room.
    expect(logoIsUp(every10for20, 1250, quiet)).toBe(false);
  });

  it("stays up when it has no period, but for quiet spans", () => {
    const always = { ...every10for20, every_seconds: 0 };
    expect(showings(always, 200, [{ start: 50, end: 60 }])).toEqual([0, 50, 60]);
  });

  it("is never up when off or before the picture has a position", () => {
    expect(logoIsUp({ ...every10for20, enabled: false }, 5)).toBe(false);
    expect(logoIsUp(every10for20, Number.NaN)).toBe(false);
  });
});
