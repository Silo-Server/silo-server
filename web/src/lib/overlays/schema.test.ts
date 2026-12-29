import { describe, expect, it } from "vitest";

import { overlayPrefsForServer, parseOverlayPrefs } from "./schema";

const ref = (pair: string) => `${pair.repeat(32)}.webp`;

describe("parseOverlayPrefs", () => {
  it("keeps the style and images it accepts and drops the rest", () => {
    const prefs = parseOverlayPrefs({
      version: 2,
      preset: "plate",
      // Written by an earlier build of this revision; the corner is no longer a choice.
      watchStatus: "watched",
      style: {
        size: 1.5,
        shape: "blob",
        background: "#000000b3",
        textColor: "red",
        borderWidth: 9,
      },
      order: [],
      items: {
        resolution: {
          enabled: true,
          position: "left-edge",
          image: "not-a-ref",
          valueImages: { "2160p": ref("ab"), "": ref("cd"), "1080p": "nope" },
        },
      },
    });
    expect(prefs.preset).toBe("plate");
    expect(prefs).not.toHaveProperty("watchStatus");
    expect(prefs.style).toEqual({ size: 1.5, background: "#000000b3" });
    expect(prefs.items.resolution).toMatchObject({
      position: "left-edge",
      valueImages: { "2160p": ref("ab") },
    });
    expect(prefs.items.resolution.image).toBeUndefined();
  });
});

describe("overlayPrefsForServer", () => {
  const prefs = parseOverlayPrefs({
    version: 2,
    preset: "band",
    style: { size: 1.2 },
    order: [],
    items: {
      rating_imdb: { enabled: true, position: "left-edge", image: ref("ab") },
      show_status: { enabled: true, position: "right-edge" },
    },
  });

  it("hands a server below settings revision 25 only what it accepts", () => {
    const storable = overlayPrefsForServer(prefs, { manifestRevision: 24, storedIds: new Set() });
    expect(storable.preset).toBe("classic");
    expect(storable).not.toHaveProperty("style");
    expect(storable.items.rating_imdb).toEqual({ enabled: true, position: "top-left" });
    expect(storable.items.show_status.position).toBe("top-right");
  });

  it("drops the revision 29 availability badge for a server at revision 28", () => {
    const withAvailability = {
      ...prefs,
      items: {
        ...prefs.items,
        availability: { enabled: true, position: "top-left" as const },
      },
    };
    const at28 = overlayPrefsForServer(withAvailability, {
      manifestRevision: 28,
      storedIds: new Set(),
    });
    expect(at28.items).not.toHaveProperty("availability");
    expect(
      overlayPrefsForServer(withAvailability, { manifestRevision: 29, storedIds: new Set() }),
    ).toEqual(withAvailability);
  });
});
