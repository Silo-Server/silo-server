import { describe, expect, it } from "vitest";
import { nitsToPQ, toneMapPixel, yuvToRGB } from "./colorMath";

describe("toneMapPixel", () => {
  it("maps PQ black and a 1000-nit white to SDR black and white", () => {
    expect(toneMapPixel([0, 0, 0], "pq")).toEqual([0, 0, 0]);
    const white = toneMapPixel([nitsToPQ(1000), nitsToPQ(1000), nitsToPQ(1000)], "pq");
    for (const channel of white) expect(channel).toBeCloseTo(1, 2);
  });
});

describe("yuvToRGB", () => {
  it("reconstructs pure red with each matrix's own coefficients", () => {
    // BT.709 red: Y' 0.2126, Cb -0.1146, Cr 0.5.
    const code = (value: number, offset: number, range: number) => (offset + range * value) * 4;
    const red = yuvToRGB(
      code(0.2126, 16, 219),
      code(-0.114572, 128, 224),
      code(0.5, 128, 224),
      10,
      "bt709",
    );
    expect(red[0]).toBeCloseTo(1, 3);
    expect(red[1]).toBeCloseTo(0, 3);
    expect(red[2]).toBeCloseTo(0, 3);
  });
});
