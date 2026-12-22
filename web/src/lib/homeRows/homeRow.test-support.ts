import type { HomeRow } from "./types";

/** A shown Recently Added row the server owns, with `overrides`. */
export function homeRow(overrides: Partial<HomeRow> = {}): HomeRow {
  return {
    id: "row",
    title: "Row",
    sectionType: "recently_added",
    config: {},
    itemLimit: 20,
    hero: false,
    shown: true,
    own: false,
    ...overrides,
  };
}
