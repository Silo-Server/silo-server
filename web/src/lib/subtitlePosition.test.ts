import { describe, expect, it } from "vitest";
import { DEFAULT_SUBTITLE_APPEARANCE, parseSubtitleAppearance } from "./subtitleAppearance";
import {
  moveSubtitlePlace,
  nudgeSubtitlePlace,
  subtitleBlockStyle,
  subtitleHeightFromTop,
  subtitleLineWidth,
  subtitleShiftFromCentre,
} from "./subtitlePosition";

const BOTTOM = { position: "bottom" } as const;

describe("subtitle place", () => {
  it("never changes the preset older clients draw", () => {
    for (const position of ["bottom", "lower-third", "top"] as const) {
      expect(moveSubtitlePlace({ position }, 4, 80)).toEqual({
        position,
        positionX: 4,
        positionY: 80,
      });
    }
  });

  it("starts from where a legacy place is drawn, and keeps it on a sideways step", () => {
    const top = { position: "top" as const };
    expect(nudgeSubtitlePlace(top, "down", 91)).toEqual({ position: "top", positionY: 90 });
    expect(nudgeSubtitlePlace(top, "left", 91)).toEqual({ position: "top", positionX: -1 });
  });

  it("stops at the edges", () => {
    expect(nudgeSubtitlePlace(moveSubtitlePlace(BOTTOM, 20, 0), "down").positionY).toBe(0);
    expect(nudgeSubtitlePlace(moveSubtitlePlace(BOTTOM, 20, 0), "right").positionX).toBe(20);
    expect(moveSubtitlePlace(BOTTOM, -90, 140)).toMatchObject({ positionX: -20, positionY: 100 });
  });

  it("reads a height back from the place it draws, whatever the text's size", () => {
    for (const stack of [40, 300, 650]) {
      for (const y of [0, 27, 100]) {
        const top = (1 - y / 100) * (720 - stack);
        expect(subtitleHeightFromTop(top, stack, 720)).toBe(y);
      }
    }
    // A block as tall as the picture has nowhere to go.
    expect(subtitleHeightFromTop(-30, 800, 720)).toBe(0);
  });

  it("snaps a drag to the centre and stops it at the side limit", () => {
    expect(subtitleShiftFromCentre(519, 1000)).toBe(0);
    expect(subtitleShiftFromCentre(530, 1000)).toBe(3);
    expect(subtitleShiftFromCentre(950, 1000)).toBe(20);
  });

  it("wraps shifted lines before they reach the edge", () => {
    for (const x of [-20, -7, 0, 20]) {
      const half = subtitleLineWidth(x) / 2;
      expect(50 + x - half).toBeGreaterThanOrEqual(3);
      expect(50 + x + half).toBeLessThanOrEqual(97);
    }
    const shifted = { ...BOTTOM, positionX: 20 };
    expect(subtitleBlockStyle({ ...shifted, positionY: 0 }, {}).maxWidth).toBe("54cqw");
    expect(subtitleBlockStyle(shifted, { bottom: "50px" }).maxWidth).toBe("54cqw");
  });

  it("animates only up and down, so text never slides in from the side", () => {
    // The player animates `transform`; the text's width and anchor change at once.
    for (const place of [BOTTOM, { ...BOTTOM, positionX: 9 }, { ...BOTTOM, positionY: 40 }]) {
      for (const hug of [true, false]) {
        const { transform } = subtitleBlockStyle(place, { bottom: "50px" }, { insetPx: 80, hug });
        expect(transform).toMatch(/^translateY\(/);
      }
    }
  });

  it("reads both fields, and drops the ones out of range", () => {
    expect(parseSubtitleAppearance({ positionX: -12, positionY: 0 })).toEqual({
      ...DEFAULT_SUBTITLE_APPEARANCE,
      positionX: -12,
      positionY: 0,
    });
    expect(parseSubtitleAppearance({ positionX: 21, positionY: "40" })).toEqual(
      DEFAULT_SUBTITLE_APPEARANCE,
    );
  });
});
