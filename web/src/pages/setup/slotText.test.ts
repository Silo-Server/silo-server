import { describe, expect, it } from "vitest";

import { fitSlotText } from "./slotText";

// Every letter half as wide as it is tall, near enough to the real font.
const measure = (text: string) => [...text].length * 0.55;

describe("words in the logo", () => {
  it("shrinks and wraps a long name before cutting it", () => {
    expect(fitSlotText(["Silo"], measure)).toEqual({ size: 13, lines: ["Silo"] });
    expect(fitSlotText(["Maison Lumière"], measure)?.lines).toEqual(["Maison", "Lumière"]);
    const cut = fitSlotText(["a".repeat(60)], measure);
    expect(cut?.lines).toHaveLength(1);
    expect(cut?.lines[0]).toMatch(/^a+…$/);
    expect(measure(cut?.lines[0] ?? "") * (cut?.size ?? 0)).toBeLessThanOrEqual(74);
  });

  it("keeps libraries on lines of their own", () => {
    expect(fitSlotText(["Movies", "TV Shows", "+3"], measure)?.lines).toEqual([
      "Movies",
      "TV Shows",
      "+3",
    ]);
    expect(fitSlotText(["", "  "], measure)).toBeNull();
  });
});
