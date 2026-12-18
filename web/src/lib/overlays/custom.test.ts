import { describe, expect, it } from "vitest";

import {
  buildDefaultPrefs,
  extractCustomFieldValue,
  orderedCustomOverlaysForPosition,
  overlayPrefsForServer,
  parseCustomOverlayPrefs,
  pruneCustomOverlayPrefs,
  resolveCustomOverlayConfig,
  serializeOverlayPrefs,
  withoutUnlistedCustomImages,
  type CustomOverlayDefinition,
  type OverlayData,
} from "./index";

const VALID_REF = `${"a".repeat(64)}.webp`;
const OTHER_REF = `${"b".repeat(64)}.webp`;

function makeDef(overrides: Partial<CustomOverlayDefinition> = {}): CustomOverlayDefinition {
  const slug = overrides.slug ?? "imdb-top-250";
  return {
    id: `custom:${slug}`,
    slug,
    name: "IMDb Top 250",
    label: "Top",
    source: "items",
    label_mode: "rank",
    default_enabled: true,
    default_position: "top-left",
    default_accent: "#f5c518",
    image: VALID_REF,
    sort_order: 0,
    ...overrides,
  };
}

const TOP_250 = makeDef();
const GENRE_FIELD = makeDef({
  slug: "primary-genre",
  name: "Primary Genre",
  label: undefined,
  source: "all",
  media_scope: "movie",
  label_mode: "field",
  value_field: "genre",
  default_position: "bottom-left",
  default_accent: undefined,
  image: undefined,
  value_images: { "Sci-Fi": VALID_REF },
  sort_order: 1,
});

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

  it("supports null accentColor/image clearing and empty valueImages override", () => {
    const parsed = parseCustomOverlayPrefs({
      version: 1,
      items: { "custom:imdb-top-250": { accentColor: null, image: null, valueImages: {} } },
    });
    expect(resolveCustomOverlayConfig(TOP_250, parsed.items["custom:imdb-top-250"])).toEqual({
      enabled: true,
      position: "top-left",
      accentColor: undefined,
      showIcon: false,
    });
    expect(resolveCustomOverlayConfig(GENRE_FIELD, { valueImages: {} })).toEqual({
      enabled: true,
      position: "bottom-left",
      accentColor: undefined,
      showIcon: false,
    });
    // Renderer descriptor omits defaultAccent when profile explicitly clears accentColor with null.
    const [cleared] = orderedCustomOverlaysForPosition(
      { definitions: [TOP_250], overrides: parsed },
      "top-left",
    );
    expect(cleared?.def.defaultAccent).toBeUndefined();
    expect(cleared?.config.accentColor).toBeUndefined();
  });

  it("resolves rank, field, image-only logos, and strict source=all media_type", () => {
    const movie: OverlayData = {
      media_type: "movie",
      genre: "Sci-Fi",
      runtime: 148,
      rating_imdb: 8.8,
      custom_overlays: [
        { id: "custom:imdb-top-250", rank: 14 },
        { id: "custom:award-logo" },
        { id: "custom:festival", value: "Cannes" },
      ],
    };
    const logoDef = makeDef({
      slug: "award-logo",
      name: "Academy Award",
      label: undefined,
      label_mode: "static",
      image: undefined,
      value_images: { match: VALID_REF },
      sort_order: 1,
    });
    const festDef = makeDef({
      slug: "festival",
      name: "Festival",
      label: undefined,
      label_mode: "static",
      image: VALID_REF,
      sort_order: 2,
    });
    const [top, logo, fest] = orderedCustomOverlaysForPosition(
      { definitions: [TOP_250, logoDef, festDef], overrides: { version: 1, items: {} } },
      "top-left",
    );
    expect(top?.def.getValue(movie)).toBe("Top #14");
    expect(logo?.def.getValue(movie)).toBe("Academy Award");
    expect(logo?.def.getValueKey?.(movie)).toBe("match");
    expect(fest?.def.getValue(movie)).toBe("Cannes");
    expect(fest?.isImageOnly?.(movie)).toBe(false);
    expect(
      fest?.isImageOnly?.({ media_type: "movie", custom_overlays: [{ id: "custom:festival" }] }),
    ).toBe(true);

    const [genre] = orderedCustomOverlaysForPosition(
      { definitions: [GENRE_FIELD], overrides: { version: 1, items: {} } },
      "bottom-left",
    );
    expect(genre?.def.getValue(movie)).toBe("Sci-Fi");
    expect(genre?.def.getValue({ genre: "Sci-Fi" })).toBeNull();
    expect(genre?.def.getValue({ media_type: "episode", genre: "Sci-Fi" })).toBeNull();
    expect(extractCustomFieldValue("runtime", movie)).toEqual({ label: "2h 28m", key: "148" });
    expect(extractCustomFieldValue("rating_imdb", movie)).toEqual({ label: "8.8", key: "8.8" });
  });

  it("drops unlisted images while keeping referential identity on no-op and strips custom state on save", () => {
    const state = {
      definitions: [TOP_250, GENRE_FIELD],
      overrides: {
        version: 1 as const,
        items: {
          "custom:imdb-top-250": { image: OTHER_REF },
          "custom:primary-genre": { image: null, valueImages: {} },
        },
      },
    };
    const same = withoutUnlistedCustomImages(state, new Set([VALID_REF, OTHER_REF]));
    expect(same).toBe(state);

    const cleaned = withoutUnlistedCustomImages(state, new Set([VALID_REF]));
    expect(cleaned.definitions[0]?.image).toBe(VALID_REF);
    expect(cleaned.overrides.items["custom:imdb-top-250"]?.image).toBeUndefined();
    expect(cleaned.overrides.items["custom:primary-genre"]?.image).toBeNull();
    expect(cleaned.overrides.items["custom:primary-genre"]?.valueImages).toEqual({});

    // Filtering out all entries of a profile replacement valueImages map preserves {}
    // rather than restoring the server default value_images.
    const allFiltered = withoutUnlistedCustomImages(
      {
        definitions: [GENRE_FIELD],
        overrides: {
          version: 1,
          items: { "custom:primary-genre": { valueImages: { Drama: OTHER_REF } } },
        },
      },
      new Set([VALID_REF]),
    );
    expect(allFiltered.overrides.items["custom:primary-genre"]?.valueImages).toEqual({});
    expect(
      resolveCustomOverlayConfig(GENRE_FIELD, allFiltered.overrides.items["custom:primary-genre"])
        .valueImages,
    ).toBeUndefined();

    const base = buildDefaultPrefs();
    const withCustom = { ...base, custom: state };
    expect(
      "custom" in overlayPrefsForServer(withCustom, { manifestRevision: 38, storedIds: new Set() }),
    ).toBe(false);
    expect(serializeOverlayPrefs(withCustom)).toBe(serializeOverlayPrefs(base));
  });
});
