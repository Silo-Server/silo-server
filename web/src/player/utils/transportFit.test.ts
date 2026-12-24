import { describe, expect, it } from "vitest";
import { fitTransport } from "./transportFit";

const sizings = [
  { playRem: 3.75, gapRem: 0.75, name: "standard" },
  { playRem: 3.75, gapRem: 0.375, name: "tight" },
] as const;

describe("fitTransport", () => {
  it("keeps the first sizing at full size when it fits", () => {
    // 4 × (3 + 0.75) + 3.75 + 1.5 sides = 20.25rem = 324px at 16px text.
    expect(fitTransport(sizings, 5, 1.5, 390, 16)).toEqual({ sizing: sizings[0], zoom: 1 });
  });

  it("falls back to a tighter sizing before zooming", () => {
    // Standard needs 486px at 24px text, tight needs 450px.
    expect(fitTransport(sizings, 5, 1.5, 460, 24)).toEqual({ sizing: sizings[1], zoom: 1 });
  });

  it("zooms the tightest sizing down to the room left when nothing fits", () => {
    // A 390px phone at 150% text: the row is 414px, the room 390 − 36 = 354px.
    const fit = fitTransport(sizings, 5, 1.5, 390, 24);
    expect(fit.sizing).toBe(sizings[1]);
    expect(fit.zoom).toBeCloseTo(354 / 414, 5);
  });

  it("does not zoom before the player is measured", () => {
    expect(fitTransport(sizings, 5, 1.5, 0, 24).zoom).toBe(1);
  });
});
