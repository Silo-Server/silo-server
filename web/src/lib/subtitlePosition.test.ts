import { describe, expect, it } from "vitest";
import {
  drawnSubtitle,
  isMoved,
  NO_SAFE_AREA,
  nudgeSubtitlePlace,
  parseSubtitlePlace,
  previewHeight,
  subtitleBlockStyle,
  subtitleFrame,
  subtitleLineWidth,
  subtitlePlaceAt,
  subtitleShiftFromCentre,
  type SubtitlePane,
  type SubtitlePlace,
} from "./subtitlePosition";

const pane = (width: number, height: number, safe = {}): SubtitlePane => ({
  width,
  height,
  safe: { ...NO_SAFE_AREA, ...safe },
});
const at = (height: number, travels = true) => ({ height, travels });

describe("subtitle place", () => {
  it("steps from where the preset is drawn, and keeps its height on a sideways step", () => {
    expect(nudgeSubtitlePlace({}, "down", at(91))).toEqual({ positionY: 90 });
    expect(nudgeSubtitlePlace({}, "left", at(91))).toEqual({ positionX: -1 });
    expect(nudgeSubtitlePlace({ positionX: -1 }, "right", at(91))).toEqual({});
  });

  it("steps onto the player's nearest edge from outside it, and no further out", () => {
    expect(nudgeSubtitlePlace({}, "up", at(-160))).toEqual({ positionY: 0 });
    expect(nudgeSubtitlePlace({}, "down", at(-160))).toBeNull();
    expect(nudgeSubtitlePlace({}, "down", at(130))).toEqual({ positionY: 100 });
    expect(nudgeSubtitlePlace({}, "up", at(130))).toBeNull();
  });

  it("stops at the limits, and keeps a saved height the text has no room for", () => {
    const corner = subtitlePlaceAt(90, -5);
    expect(corner).toEqual({ positionX: 20, positionY: 0 });
    expect(nudgeSubtitlePlace(corner, "down", at(0))).toBeNull();
    expect(nudgeSubtitlePlace(corner, "right", at(0))).toBeNull();
    const tall = at(0, false);
    expect(nudgeSubtitlePlace({ positionY: 40 }, "up", tall)).toBeNull();
    expect(nudgeSubtitlePlace({ positionY: 40 }, "left", tall)).toEqual({
      positionX: -1,
      positionY: 40,
    });
  });

  it("reads only usable coordinates", () => {
    expect(parseSubtitlePlace({ positionX: -12, positionY: 0 })).toEqual({
      positionX: -12,
      positionY: 0,
    });
    expect(parseSubtitlePlace('{"positionY":30}')).toEqual({ positionY: 30 });
    for (const unusable of [
      null,
      undefined,
      "",
      "null",
      "{",
      [],
      {},
      { positionX: 0 },
      { positionX: 21, positionY: "40" },
      { positionX: 1.5, positionY: 101 },
    ]) {
      expect(isMoved(parseSubtitlePlace(unusable))).toBe(false);
    }
  });
});

/** Where the drawing rule puts the top of a block this tall, in px of the player. */
function topOf(place: SubtitlePlace, player: SubtitlePane, stack: number, insetPx = 0): number {
  const { top, transform } = subtitleBlockStyle(place, {}, player, { insetPx });
  const sum = String(transform)
    .replace(/^translateY\(/, "")
    .replace(/\)$/, "")
    .replaceAll("100%", `${stack}`)
    .replaceAll("px", "")
    .replaceAll("calc(", "(");
  const scope = {
    max: Math.max,
    min: Math.min,
    clamp: (low: number, value: number, high: number) => Math.max(low, Math.min(value, high)),
  };
  const lift = new Function(...Object.keys(scope), `return ${sum}`)(...Object.values(scope));
  return (parseFloat(String(top)) || 0) + lift;
}

describe("where a place is drawn", () => {
  const STACK = 100;
  // Shared with the Apple and Android apps.
  it.each([
    { player: [1920, 1080], insets: {}, across: [0, 1920], tops: [980, 490, 0] },
    { player: [3440, 1240], insets: {}, across: [617.8, 2204.4], tops: [1140, 570, 0] },
    { player: [390, 844], insets: {}, across: [0, 390], tops: [744, 372, 0] },
    { player: [1024, 768], insets: {}, across: [0, 1024], tops: [668, 334, 0] },
    { player: [768, 1024], insets: {}, across: [0, 768], tops: [924, 462, 0] },
    {
      player: [1920, 1080],
      insets: { left: 96, right: 96, top: 54, bottom: 54 },
      across: [96, 1728],
      tops: [980, 490, 0],
    },
  ])("spans the height of a $player player with insets $insets", (example) => {
    const [width, height] = example.player;
    const player = pane(width!, height!, example.insets);
    const frame = subtitleFrame(player);
    expect(frame.left).toBeCloseTo(example.across[0]!, 1);
    expect(frame.width).toBeCloseTo(example.across[1]!, 1);
    [0, 50, 100].forEach((positionY, i) => {
      const top = topOf({ positionY }, player, STACK);
      expect(top).toBeCloseTo(example.tops[i]!, 5);
      expect(drawnSubtitle(player, top, STACK)).toEqual(at(positionY));
    });
  });

  it("keeps side shifts clear of a cutout on one side, and heights as they are", () => {
    const player = pane(844, 390, { left: 100, right: 47, top: 30, bottom: 21 });
    expect(subtitleFrame(player)).toEqual({
      left: 100,
      width: 844 - 100 - (844 - (390 * 16) / 9) / 2,
    });
    expect(topOf({ positionY: 0 }, player, STACK)).toBe(290);
    expect(topOf({ positionY: 100 }, player, STACK)).toBe(0);
  });

  it("keeps heights the same on both sides of a square player", () => {
    for (const width of [799, 800, 801]) {
      expect(topOf({ positionY: 25 }, pane(width, 800), STACK)).toBe(525);
    }
  });

  it("clips text taller than the player at its edges, with nowhere to go", () => {
    const player = pane(844, 390, { top: 30, bottom: 21 });
    for (const stack of [390, 500]) {
      expect(topOf({ positionY: 40 }, player, stack)).toBe(0);
      expect(drawnSubtitle(player, 0, stack)).toEqual(at(0, false));
    }
    expect(subtitleBlockStyle({ positionY: 40 }, {}, player)).toMatchObject({
      maxHeight: "390px",
      overflow: "hidden",
    });
  });

  it("lifts only text the controls would cover, and never past the top", () => {
    const player = pane(1920, 1080);
    expect(topOf({ positionY: 0 }, player, STACK, 200)).toBe(780);
    expect(topOf({ positionY: 50 }, player, STACK, 200)).toBe(490);
    expect(topOf({ positionY: 0 }, player, STACK, 1050)).toBe(0);
  });

  it("starts the first step at the preset's own place, inside or outside the player", () => {
    // Bottom on an upright phone: 50px up, 50px high.
    const phone = pane(390, 844);
    const drawn = drawnSubtitle(phone, 744, 50);
    expect(drawn).toEqual(at(6));
    expect(nudgeSubtitlePlace({}, "up", drawn)).toEqual({ positionY: 7 });
    expect(Math.abs(topOf({ positionY: 6 }, phone, 50) - 744)).toBeLessThan(844 / 100);
    // Long text that starts above the player.
    expect(drawnSubtitle(phone, -6, 800).height).toBeGreaterThan(100);
  });

  it("snaps a drag to its centre and stops it at the side limit", () => {
    const frame = subtitleFrame(pane(3440, 1240));
    expect(subtitleShiftFromCentre(frame, 1720 + 40)).toBe(0);
    expect(subtitleShiftFromCentre(frame, 1720 + 66)).toBe(3);
    expect(subtitleShiftFromCentre(frame, 3400)).toBe(20);
  });

  it("wraps shifted lines before they reach the side", () => {
    const wide = pane(1000, 1000);
    for (const x of [-20, -7, 0, 20]) {
      const half = subtitleLineWidth(subtitleFrame(wide), x) / 20;
      expect(50 + x - half).toBeGreaterThanOrEqual(3);
      expect(50 + x + half).toBeLessThanOrEqual(97);
    }
    const shifted = { positionX: 20 };
    expect(subtitleBlockStyle({ ...shifted, positionY: 0 }, {}, wide).maxWidth).toBe("540px");
    expect(subtitleBlockStyle(shifted, { bottom: "50px" }, wide).maxWidth).toBe("540px");
  });

  it("animates only up and down, so text never slides in from the side", () => {
    // The player animates `transform`; the text's width and anchor change at once.
    for (const place of [{}, { positionX: 9 }, { positionY: 40 }]) {
      for (const hug of [true, false]) {
        const style = subtitleBlockStyle(place, { bottom: "50px" }, pane(1280, 720), {
          insetPx: 80,
          hug,
        });
        expect(style.transform).toMatch(/^translateY\(/);
      }
    }
  });
});

it.each([
  [0, 0],
  [40, 45],
  [80, 90],
  [81, 90.5],
  [90, 95],
  [100, 100],
])("previews height %d at %d when the preset is at 80, and at 90 in the preview", (y, shown) => {
  expect(previewHeight(y, 80, 90)).toBeCloseTo(shown);
});

it.each([
  [0, 90],
  [100, 90],
  [80, 0],
  [80, 100],
])("previews a height as it is with the preset at %d, and at %d in the preview", (p, q) => {
  expect(previewHeight(40, p, q)).toBe(40);
});
