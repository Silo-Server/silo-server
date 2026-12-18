import { describe, expect, it } from "vitest";

import {
  TOP_BADGE_MIN_CONDENSE_SCALE,
  TOP_BADGE_MIN_RATING_SCALE,
  selectTopBadgeFit,
  stackedRatingScale,
  type TopBadgeFitInput,
} from "./topBadgeFit";

function baseInput(overrides: Partial<TopBadgeFitInput> = {}): TopBadgeFitInput {
  return {
    availableWidth: 120,
    borderX: 2,
    normalPadX: 12,
    compactPadX: 6,
    mediaWidth: 0,
    textWidth: 60,
    normalGapX: 0,
    compactGapX: 0,
    hasWordmark: false,
    hasSourceChip: false,
    canSplitFormat: false,
    canStackRating: false,
    ...overrides,
  };
}

describe("selectTopBadgeFit", () => {
  it("uses normal -> compact -> condensed progression before splitting or truncating", () => {
    // Fits normally (2 + 12 + 60 = 74 <= 80).
    expect(selectTopBadgeFit(baseInput({ availableWidth: 80 }))).toEqual({
      kind: "single",
      compact: false,
      scaleX: 1,
      fitWordmark: false,
      truncate: false,
    });

    // Tighter padding fits (2 + 6 + 60 = 68 <= 70).
    expect(selectTopBadgeFit(baseInput({ availableWidth: 70 }))).toEqual({
      kind: "single",
      compact: true,
      scaleX: 1,
      fitWordmark: false,
      truncate: false,
    });

    // Condensed fits (2 + 6 + 60 * 0.8 = 56 <= 60).
    const condensed = selectTopBadgeFit(baseInput({ availableWidth: 60 }));
    expect(condensed.kind).toBe("single");
    if (condensed.kind === "single") {
      expect(condensed.compact).toBe(true);
      expect(condensed.truncate).toBe(false);
      expect(condensed.scaleX).toBeGreaterThanOrEqual(TOP_BADGE_MIN_CONDENSE_SCALE);
      expect(condensed.scaleX).toBeLessThan(1);
    }
  });

  it("splits combined format badges once condensed single-line overflows", () => {
    expect(
      selectTopBadgeFit(
        baseInput({
          availableWidth: 50,
          textWidth: 80,
          canSplitFormat: true,
        }),
      ),
    ).toEqual({ kind: "split" });
  });

  it("stacks ratings instead of truncating scores when single-line overflows", () => {
    expect(
      selectTopBadgeFit(
        baseInput({
          availableWidth: 44,
          mediaWidth: 34,
          textWidth: 26,
          normalGapX: 4,
          compactGapX: 2,
          hasSourceChip: true,
          canStackRating: true,
        }),
      ),
    ).toEqual({ kind: "stackRating" });

    // Non-plate ratings stack too.
    expect(
      selectTopBadgeFit(
        baseInput({
          availableWidth: 44,
          textWidth: 70,
          hasSourceChip: false,
          canStackRating: true,
        }),
      ),
    ).toEqual({ kind: "stackRating" });
  });

  it("shrinks standalone wordmarks proportionally and hides when no inner room remains", () => {
    expect(
      selectTopBadgeFit(
        baseInput({
          availableWidth: 40,
          mediaWidth: 64,
          textWidth: 0,
          hasWordmark: true,
        }),
      ),
    ).toEqual({
      kind: "single",
      compact: true,
      scaleX: 1,
      fitWordmark: true,
      truncate: false,
    });

    expect(
      selectTopBadgeFit(
        baseInput({
          availableWidth: 6,
          borderX: 2,
          compactPadX: 6,
          mediaWidth: 64,
          textWidth: 0,
          hasWordmark: true,
        }),
      ),
    ).toEqual({ kind: "hidden" });
  });

  it("condenses and ellipsizes plain long labels, and hides when inner room is exhausted", () => {
    expect(
      selectTopBadgeFit(
        baseInput({
          availableWidth: 48,
          textWidth: 110,
        }),
      ),
    ).toEqual({
      kind: "single",
      compact: true,
      scaleX: TOP_BADGE_MIN_CONDENSE_SCALE,
      fitWordmark: false,
      truncate: true,
    });

    expect(
      selectTopBadgeFit(
        baseInput({
          availableWidth: 8,
          borderX: 2,
          compactPadX: 6,
          textWidth: 110,
        }),
      ),
    ).toEqual({ kind: "hidden" });

    // Wide fixed uploaded icon leaves no room for text -> hide instead of overflowing.
    expect(
      selectTopBadgeFit(
        baseInput({
          availableWidth: 60,
          borderX: 2,
          compactPadX: 6,
          mediaWidth: 64,
          compactGapX: 2,
          textWidth: 40,
        }),
      ),
    ).toEqual({ kind: "hidden" });
  });
});

describe("stackedRatingScale", () => {
  it("keeps full scale when room fits, scales proportionally down to 0.5x, and hides below 0.5x", () => {
    expect(stackedRatingScale(60, 8, 48)).toBe(1);
    expect(stackedRatingScale(48, 8, 50)).toBeCloseTo(0.8);
    expect(stackedRatingScale(48, 8, 80)).toBe(TOP_BADGE_MIN_RATING_SCALE);
    expect(stackedRatingScale(28, 8, 80)).toBeNull();
    expect(stackedRatingScale(8, 8, 40)).toBeNull();
  });
});
