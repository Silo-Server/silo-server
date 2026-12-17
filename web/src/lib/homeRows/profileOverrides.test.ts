import { describe, expect, it } from "vitest";
import type { SectionOverride, SettingsSectionEntry } from "@/api/types";
import { buildSectionOverrides } from "./profileOverrides";

function entry(id: string, overrides: Partial<SettingsSectionEntry> = {}): SettingsSectionEntry {
  return {
    id,
    section_type: "recently_added",
    title: `Title ${id}`,
    featured: false,
    item_limit: 20,
    hidden: false,
    is_custom: false,
    customized: false,
    position: 0,
    config: {},
    ...overrides,
  };
}

describe("buildSectionOverrides hero pins", () => {
  it("keeps a hero pin saved by another session after the draft baseline", () => {
    const baseline = [
      entry("a"),
      entry("b", { featured: true, position: 1 }),
      entry("c", { position: 2 }),
    ];
    const current = [
      entry("a", { featured: true }),
      entry("b", { position: 1 }),
      entry("c", { position: 2, title: "New C" }),
    ];
    const savedOverrides: SectionOverride[] = [
      {
        id: "oa",
        section_id: "a",
        hidden: false,
        removed: false,
        title: "",
        featured: true,
        section_type: "",
        config: undefined,
      } as SectionOverride,
      {
        id: "ob",
        section_id: "b",
        hidden: false,
        removed: false,
        title: "",
        featured: false,
        section_type: "",
        config: undefined,
      } as SectionOverride,
    ];
    const overrides = buildSectionOverrides(
      [
        entry("a"),
        entry("b", { featured: true, position: 1 }),
        entry("c", { position: 2, title: "New C" }),
      ],
      [],
      { savedOverrides, baseline, currentSections: current, listed: new Set(["a", "b", "c"]) },
    );
    expect(overrides.find((o) => o.section_id === "a")?.featured).toBe(true);
    expect(overrides.find((o) => o.section_id === "b")?.featured).toBe(false);
  });

  it("drops a saved legacy featured pin that the read normalized away", () => {
    const baseline = [
      entry("a"),
      entry("b", { featured: true, position: 1 }),
      entry("c", { position: 2 }),
    ];
    const savedOverrides: SectionOverride[] = [
      {
        id: "oa",
        section_id: "a",
        hidden: false,
        removed: false,
        title: "",
        featured: true,
        section_type: "",
        config: undefined,
      } as SectionOverride,
    ];
    const overrides = buildSectionOverrides(baseline, [], {
      savedOverrides,
      baseline,
      currentSections: baseline,
      listed: new Set(["a", "b", "c"]),
    });
    expect(overrides.find((o) => o.section_id === "a")?.featured).toBeUndefined();
  });
});
