import { expect, it } from "vitest";
import { homeRow } from "./homeRow.test-support";
import { serverDifferences } from "./serverDifferences";
import type { HomeRow } from "./types";

const LIBRARIES = [
  { id: 1, name: "Movies", type: "movies" },
  { id: 2, name: "Anime", type: "series" },
];

function lines(row: Partial<HomeRow>, server: Partial<NonNullable<HomeRow["serverVersion"]>>) {
  const mine = homeRow({ locked: true, ...row });
  return serverDifferences(
    {
      ...mine,
      serverVersion: {
        title: mine.title,
        sectionType: mine.sectionType,
        config: mine.config,
        itemLimit: mine.itemLimit,
        hero: mine.hero,
        ...server,
      },
    },
    { pageKind: "home", surface: "profile" },
    LIBRARIES,
  )?.map(({ label, before, after }) =>
    before === undefined ? [label, after] : [label, before, after],
  );
}

it("lists the name, titles, hidden state and hero that change back", () => {
  expect(
    lines(
      { title: "Mine", shown: false, hero: true },
      { title: "Row", itemLimit: 40, hero: false },
    ),
  ).toEqual([
    ["Name", "Mine", "Row"],
    ["Titles", "20", "40"],
    ["On this page", "Hidden", "Shown"],
    ["Hero banner", "Yes", "No"],
  ]);
  expect(lines({}, {})).toEqual([]);
  expect(serverDifferences(homeRow({ locked: true }), { pageKind: "home" }, [])).toBeNull();
});

it("names options and libraries as Edit row does", () => {
  expect(
    lines(
      {
        sectionType: "trending_on_server",
        config: { window: "24h", library_choice: { mode: "except", library_ids: [2] } },
      },
      { config: { window: "7d" } },
    ),
  ).toEqual([
    [expect.any(String), "Last 24 hours", "Last 7 days"],
    ["Libraries", "All except Anime", "All libraries"],
  ]);
  // Unset is the server's default, so nothing changes.
  expect(
    lines({ sectionType: "short_watches", config: { max_minutes: 95 } }, { config: {} }),
  ).toEqual([]);
});

it("says so when the rules differ in a way their summary doesn't show", () => {
  const rules = (value: string) => ({
    media_scope: "movie",
    match: "all",
    groups: [{ match: "all", rules: [{ field: "genre", op: "is", value }] }],
    sort: { field: "added_at", order: "desc" },
  });
  const type = { sectionType: "custom_filter" };
  expect(lines({ ...type, config: rules("Comedy") }, { config: rules("Drama") })).toEqual([
    ["Rules", "Go back to the server’s rules"],
  ]);
  expect(
    lines({ ...type, config: rules("Comedy") }, { config: { ...rules("Comedy"), groups: [] } }),
  ).toEqual([["Shows", "Movies matching 1 rule", "All movies"]]);
});

it("says so when two values read the same", () => {
  const other = ["Other options", "Go back to the server’s"];
  const holidays = (...enabled_themes: string[]) => ({ enabled_themes });
  expect(
    lines(
      { sectionType: "seasonal_themed", config: holidays("christmas") },
      { config: holidays("christmas", "easter", "halloween") },
    ),
  ).toEqual([other]);
  const watchlist = (mine: object, server: object) =>
    lines({ sectionType: "watchlist", config: { ...mine } }, { config: { ...server } });
  // Neither order is offered in Edit row.
  expect(watchlist({ sort: "runtime" }, { sort: "year" })).toEqual([other]);
  expect(watchlist({ sort: "runtime" }, {})).toEqual([["Order", "Custom", expect.any(String)]]);
  expect(watchlist({ filter_type: "all", sort: "title" }, { sort: "title", order: "asc" })).toEqual(
    [],
  );
});

it("names the kind of row the server has now", () => {
  const window = { sectionType: "trending_on_server", config: { window: "7d" } };
  const trending = "Trending on this server · 7 days";
  // The same config means something else to another kind.
  expect(lines(window, { sectionType: "random" })).toEqual([["Shows", trending, "Surprise me"]]);
  expect(
    lines(window, {
      sectionType: "watchlist",
      config: { library_choice: { mode: "only", library_ids: [1] } },
    }),
  ).toEqual([
    ["Shows", trending, "Watchlist"],
    ["Libraries", "All libraries", "Only Movies"],
  ]);
});

it("never hides an option it has no words for", () => {
  expect(lines({ config: { something: 1 } }, { config: { something: 2 } })).toEqual([
    ["Other options", "Go back to the server’s"],
  ]);
});
