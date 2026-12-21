import { describe, expect, it } from "vitest";
import type { SectionOverride, SettingsSectionEntry } from "@/api/types";
import { applySectionDeletion, buildSectionOverrides } from "./profileOverrides";

const choice = { mode: "except", library_ids: [3] };
const otherChoice = { mode: "only", library_ids: [1] };

function serverRow(config: Record<string, unknown>): SettingsSectionEntry {
  return {
    id: "cw",
    section_type: "continue_watching",
    title: "Continue Watching",
    default_title: "Continue Watching",
    featured: false,
    item_limit: 20,
    hidden: false,
    is_custom: false,
    customized: false,
    position: 0,
    config,
  };
}

function save(
  before: Record<string, unknown>,
  after: Record<string, unknown>,
  saved?: Record<string, unknown>,
): SectionOverride | undefined {
  const savedOverrides = saved ? [{ id: "o1", section_id: "cw", config: saved }] : [];
  return buildSectionOverrides([serverRow(after)], [], {
    savedOverrides,
    baseline: [serverRow(before)],
    newId: () => "new",
  })[0];
}

describe("a library choice on a server row", () => {
  it("stores only the choice, so the admin's other settings still reach the row", () => {
    const admin = { continue_type: "watching", filter_library_ids: [1] };
    const next = { continue_type: "watching", library_choice: choice };
    expect(save(admin, next)?.config).toEqual({ library_choice: choice });
    // Over an earlier choice of this profile, which the settings route merged in.
    expect(
      save({ ...admin, library_choice: otherChoice }, next, { library_choice: otherChoice })
        ?.config,
    ).toEqual({ library_choice: choice });
  });

  it("stores the whole config once the profile changed, or had saved, anything else", () => {
    const admin = { continue_type: "watching" };
    const listening = { continue_type: "listening", library_choice: choice };
    expect(save(admin, listening)?.config).toEqual(listening);
    expect(
      save({ continue_type: "listening" }, listening, { continue_type: "listening" })?.config,
    ).toEqual(listening);
  });
});

describe("a removed server row", () => {
  function remove(
    row: Record<string, unknown>,
    baseline: Record<string, unknown>,
    saved?: Record<string, unknown>,
  ) {
    const { sections, removedSystemSections } = applySectionDeletion([serverRow(row)], [], "cw");
    return buildSectionOverrides(sections, removedSystemSections, {
      savedOverrides: saved ? [{ id: "o1", section_id: "cw", config: saved }] : [],
      baseline: [serverRow(baseline)],
      newId: () => "new",
    })[0];
  }

  it("keeps the profile's library choice on the marker, for Next Up", () => {
    const merged = { continue_type: "watching", library_choice: choice };
    expect(remove(merged, merged, { library_choice: choice })).toEqual({
      section_id: "cw",
      id: "o1",
      removed: true,
      config: { library_choice: choice },
    });
    // Chosen and removed before the first save landed.
    expect(remove(merged, { continue_type: "watching" })?.config).toEqual({
      library_choice: choice,
    });
  });

  it("keeps a saved choice when the row was removed before this visit", () => {
    const [marker] = buildSectionOverrides([], [{ id: "cw" }], {
      savedOverrides: [
        { id: "o1", section_id: "cw", removed: true, config: { library_choice: choice } },
      ],
      baseline: [],
    });
    expect(marker?.config).toEqual({ library_choice: choice });
  });

  it("does not store the admin's own choice", () => {
    const admin = { library_choice: choice };
    expect(remove(admin, admin)).toEqual({ section_id: "cw", id: "new", removed: true });
  });
});
