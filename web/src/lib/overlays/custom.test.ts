import { describe, expect, it } from "vitest";

import { parseCustomOverlayPrefs, pruneCustomOverlayPrefs } from "./index";

const VALID_REF = `${"a".repeat(64)}.webp`;
const OTHER_REF = `${"b".repeat(64)}.webp`;

describe("custom overlays", () => {
  it("parses valid sparse overrides, enforces the 64-entry cap, and prunes stale ids", () => {
    const rawItems: Record<string, unknown> = {
      "custom:imdb-top-250": {
        enabled: false,
        position: "bottom-right",
        accentColor: "#10b981",
        image: VALID_REF,
        valueImages: { Top: OTHER_REF, Bad: "nope.png" },
      },
      "custom:bad_slug": { enabled: true },
      "custom:empty": { accentColor: "not-hex", position: "top-right" },
    };
    for (let i = 0; i < 70; i++) rawItems[`custom:extra-${i}`] = { enabled: true };

    const parsed = parseCustomOverlayPrefs({
      version: 1,
      order: ["custom:imdb-top-250", "not-custom"],
      items: rawItems,
    });
    expect(parsed.order).toEqual(["custom:imdb-top-250"]);
    expect(Object.keys(parsed.items)).toHaveLength(64);
    expect(parsed.items["custom:imdb-top-250"]).toEqual({
      enabled: false,
      position: "bottom-right",
      accentColor: "#10b981",
      image: VALID_REF,
      valueImages: { Top: OTHER_REF },
    });

    const pruned = pruneCustomOverlayPrefs(parsed, new Set(["custom:imdb-top-250"]));
    expect(Object.keys(pruned.items)).toEqual(["custom:imdb-top-250"]);
    expect(pruned.order).toEqual(["custom:imdb-top-250"]);
  });
});
