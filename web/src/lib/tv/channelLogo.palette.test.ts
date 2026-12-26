import { describe, expect, it } from "vitest";

import { logoPaletteOf } from "./channelLogo";

/** A 4x4 image: `art` pixels of one colour, the rest clear (or `ground`, when given). */
function pixels(art: [number, number, number], count: number, ground?: [number, number, number]) {
  const data = new Uint8ClampedArray(16 * 4);
  for (let i = 0; i < 16; i++) {
    const [r, g, b] = i < count ? art : (ground ?? [0, 0, 0]);
    data.set([r, g, b, i < count || ground ? 255 : 0], i * 4);
  }
  return data;
}

describe("what a logo's pixels say of the plate to set it on", () => {
  it("calls art that is mostly dark dark, and light art light, when the logo has clear ground", () => {
    expect(logoPaletteOf(pixels([20, 20, 24], 8)).tone).toBe("dark");
    expect(logoPaletteOf(pixels([250, 250, 250], 8)).tone).toBe("light");
    expect(logoPaletteOf(pixels([128, 128, 128], 8)).tone).toBeNull();
  });

  it("gives a logo that brings its own ground no tone", () => {
    expect(logoPaletteOf(pixels([20, 20, 24], 8, [255, 255, 255])).tone).toBeNull();
  });

  it("finds the colour the art is mostly, and none in art without colour", () => {
    expect(logoPaletteOf(pixels([220, 30, 40], 10)).color).toBe("rgb(220 30 40)");
    // A little white lettering on a blue mark: blue.
    const mixed = pixels([20, 80, 200], 12);
    mixed.set([255, 255, 255, 255], 0);
    expect(logoPaletteOf(mixed).color).toBe("rgb(20 80 200)");
    expect(logoPaletteOf(pixels([200, 200, 200], 10)).color).toBeNull();
    expect(logoPaletteOf(pixels([0, 0, 0], 10)).color).toBeNull();
    expect(logoPaletteOf(new Uint8ClampedArray(64)).color).toBeNull();
    // An opaque logo has a colour too, though it has no tone.
    expect(logoPaletteOf(pixels([30, 160, 90], 16)).color).toBe("rgb(30 160 90)");
  });
});
