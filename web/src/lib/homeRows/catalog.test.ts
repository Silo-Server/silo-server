import { describe, expect, it } from "vitest";
import { pickerGroups, rowKindLabel, withOnNowKind } from "./catalog";
import { recipeCatalogFixture } from "./recipeCatalogFixture.test-support";

describe("an On Now row in the picker", () => {
  const kinds = (catalog: Parameters<typeof pickerGroups>[0]) =>
    pickerGroups(catalog).flatMap((group) => group.cards.map((card) => card.type));

  it("is offered once the editor adds the kind, under its own name", () => {
    expect(kinds(recipeCatalogFixture)).not.toContain("tv_on_now");
    const offered = kinds(withOnNowKind(withOnNowKind(recipeCatalogFixture)));
    expect(offered.filter((type) => type === "tv_on_now")).toHaveLength(1);
    expect(rowKindLabel("tv_on_now")).toBe("On Now");
  });
});
