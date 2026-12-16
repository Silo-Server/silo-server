import { describe, expect, it } from "vitest";
import { pickerGroups } from "./catalog";
import { everyRecipe, recipeCatalogFixture } from "./recipeCatalogFixture.test-support";

describe("picker groups", () => {
  it("never offers Editor's Picks, genre, award or Next up rows for new rows", () => {
    const withRetired = {
      categories: {
        ...recipeCatalogFixture.categories,
        discovery: [
          ...(recipeCatalogFixture.categories.discovery ?? []),
          {
            type: "next_up",
            category: "library_staples" as const,
            presets: [
              {
                key: "next_up_default",
                display_name: "On Deck",
                icon: "",
                description_short: "",
                default_params: {},
              },
            ],
            avoid_duplicates: false,
            supports_rotation: false,
            admin_only: false,
          },
          {
            type: "award_winners",
            category: "discovery" as const,
            presets: [
              {
                key: "aw_oscar",
                display_name: "Oscar Winners",
                icon: "",
                description_short: "",
                default_params: { award_type: "oscar" },
              },
            ],
            avoid_duplicates: true,
            supports_rotation: false,
            admin_only: false,
          },
        ],
      },
    };
    const types = pickerGroups(withRetired).flatMap((group) =>
      group.cards.map((card) => card.type),
    );
    expect(types).toContain("custom_filter");
    expect(types).not.toContain("admin_curated_list");
    expect(types).not.toContain("genre");
    expect(types).not.toContain("award_winners");
    expect(types).not.toContain("next_up");
  });

  it("never offers a kind the server marks admin-only", () => {
    const offered = pickerGroups(recipeCatalogFixture).flatMap((group) =>
      group.cards.map((card) => card.type),
    );
    const adminOnly = everyRecipe()
      .filter((def) => def.admin_only)
      .map((def) => def.type);
    expect(adminOnly.length).toBeGreaterThan(0);
    expect(offered.some((type) => adminOnly.includes(type))).toBe(false);
  });
});
