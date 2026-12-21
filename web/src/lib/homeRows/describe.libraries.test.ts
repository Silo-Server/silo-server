import { describe, expect, it } from "vitest";
import { describeRow, rowLibraryNote } from "./describe";
import type { HomeRow } from "./types";

const LIBRARIES = [
  { id: 1, name: "Movies", type: "movies" },
  { id: 2, name: "TV Shows", type: "tvshows" },
  { id: 3, name: "Audiobooks", type: "audiobooks" },
];
const row = (config: Record<string, unknown>, sectionType = "recently_added"): HomeRow => ({
  id: "row",
  title: "Row",
  sectionType,
  config,
  itemLimit: 20,
  hero: false,
  shown: true,
  own: false,
});

describe("rowLibraryNote for a row limited to a media type", () => {
  // The same cases as the server's TestScopeHomeRows: the two must agree.
  const note = (homeRow: HomeRow, homeExcluded: number[], third = "audiobooks") =>
    rowLibraryNote(homeRow, {
      libraries: [...LIBRARIES.slice(0, 2), { ...LIBRARIES[2]!, type: third }],
      homeExcluded,
    });
  const tvLeftOut = { showing: false, parts: ["Not showing · TV Shows left out of Home"] };

  it.each([
    ["Recently Added TV", row({ media_scope: "series" }), [2]],
    ["an older type filter", row({ filter_type: "series" }), [2]],
    ["Returning Shows", row({}, "returning_shows"), [2]],
    ["Trending worldwide shows", row({ filter_type: "series" }, "trending_discover"), [2]],
  ])("says %s isn't showing once its libraries are left out", (_, homeRow, homeExcluded) => {
    expect(note(homeRow, homeExcluded)).toEqual(tvLeftOut);
  });

  it("follows the Continue row's type", () => {
    const listening = row({ continue_type: "listening" }, "continue_watching");
    expect(note(listening, [3])?.showing).toBe(false);
    expect(note(listening, [1, 2])).toBeNull();
    expect(note(row({}, "continue_watching"), [1, 2])?.showing).toBe(false);
    expect(note(row({}, "continue_watching"), [2])).toBeNull();
  });

  it("claims nothing it can't be sure of", () => {
    const shows = row({ media_scope: "series" });
    expect(note(shows, [1])).toBeNull();
    expect(note(shows, [2], "mixed")).toBeNull();
    expect(note(shows, [2], "comics")).toBeNull();
    expect(note(row({ media_scope: "ebook" }), [1], "manga")).toBeNull();
    expect(note(row({ media_scope: "series" }, "trending_on_server"), [2])).toBeNull();
    // Nothing is left out, so the server leaves the row alone.
    expect(note(row({ media_scope: "manga" }), [])).toBeNull();
    expect(note(row({ media_scope: "manga", library_choice: { mode: "all" } }), [])).toBeNull();
  });

  it("covers a choice of a library that can't hold the row's titles", () => {
    const choice = { library_choice: { mode: "only", library_ids: [1] } };
    expect(note(row({ media_scope: "series", ...choice }), [])).toEqual({
      showing: false,
      parts: ["Not showing · None of its libraries are available"],
    });
  });
});

describe("describeRow on a Home with libraries left out", () => {
  it("doesn't say a row uses all libraries", () => {
    const context = { pageKind: "home" as const, librariesNoted: true };
    expect(describeRow(row({}), context)).toEqual([
      "Newest movies and episodes from all libraries",
    ]);
    expect(describeRow(row({}), { ...context, librariesLeftOut: true })).toEqual([
      "Newest additions",
    ]);
  });
});
