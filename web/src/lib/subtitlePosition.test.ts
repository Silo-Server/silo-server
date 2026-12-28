import { describe, expect, it } from "vitest";
import {
  drawnSubtitle,
  isMoved,
  NO_SAFE_AREA,
  nudgeSubtitlePlace,
  parseSubtitlePlace,
  subtitleBlockStyle,
  subtitleBounds,
  subtitleFrame,
  subtitleLineWidth,
  subtitlePlaceAt,
  subtitleShiftFromCentre,
  type SubtitlePane,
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

  it("steps onto the frame's nearest edge from outside it, and no further out", () => {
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

describe("the frame a place is measured in", () => {
  it.each([
    [1920, 1080, { left: 0, top: 0, width: 1920, height: 1080 }],
    [3440, 1240, { left: 617.8, top: 0, width: 2204.4, height: 1240 }],
    [390, 844, { left: 0, top: 312.3, width: 390, height: 219.4 }],
    [1024, 768, { left: 0, top: 96, width: 1024, height: 576 }],
  ])("is the centred 16:9 part of a %d by %d player", (width, height, expected) => {
    const frame = subtitleFrame(pane(width, height));
    for (const side of ["left", "top", "width", "height"] as const) {
      expect(frame[side]).toBeCloseTo(expected[side], 1);
    }
  });

  it("leaves out only the safe area that reaches into it", () => {
    expect(subtitleFrame(pane(844, 390, { left: 100, right: 47, bottom: 21 }))).toEqual({
      left: 100,
      top: 0,
      width: 844 - 100 - (844 - (390 * 16) / 9) / 2,
      height: 369,
    });
    expect(subtitleFrame(pane(390, 844, { top: 47, bottom: 34 })).height).toBeCloseTo(219.4, 1);
  });

  it("grows evenly for text taller than it, up to the safe area", () => {
    const phone = pane(390, 844, { top: 300 });
    const frame = subtitleFrame(phone);
    expect(subtitleBounds(phone, 100)).toEqual({ top: frame.top, height: frame.height });
    expect(subtitleBounds(phone, frame.height + 20)).toEqual({
      top: frame.top - 10,
      height: frame.height + 20,
    });
    expect(subtitleBounds(phone, frame.height + 100).top).toBe(300);
    expect(subtitleBounds(phone, 2000)).toEqual({ top: 300, height: 544 });
  });

  it("reads a height back from the place it draws, whatever the text's size", () => {
    const wide = pane(1280, 720);
    for (const stack of [40, 300, 650]) {
      for (const y of [0, 27, 100]) {
        expect(drawnSubtitle(wide, (1 - y / 100) * (720 - stack), stack)).toEqual(at(y));
      }
    }
    expect(drawnSubtitle(wide, 0, 720)).toEqual(at(0, false));
    // The normal bottom of an upright phone is far below the frame.
    expect(drawnSubtitle(pane(390, 844), 760, 50).height).toBeLessThan(0);
    expect(drawnSubtitle(pane(390, 844), 312, 50).height).toBeGreaterThan(100);
  });

  it("snaps a drag to its centre and stops it at the side limit", () => {
    const frame = subtitleFrame(pane(3440, 1240));
    expect(subtitleShiftFromCentre(frame, 1720 + 40)).toBe(0);
    expect(subtitleShiftFromCentre(frame, 1720 + 66)).toBe(3);
    expect(subtitleShiftFromCentre(frame, 3400)).toBe(20);
  });

  it("wraps shifted lines before they reach its edge", () => {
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
