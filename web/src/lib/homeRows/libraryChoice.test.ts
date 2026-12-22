import { describe, expect, it } from "vitest";
import { queryDefinitionFromSectionConfig } from "@/api/types";
import rowLibraries from "../../../../docs/design/schemas/home-row-libraries/v1/vectors.json";
import {
  libraryChoiceOf,
  leadsNextUp,
  libraryChoiceProblem,
  rowLibraryState,
  settleLibraryChoice,
  withLibraryChoice,
  type LibraryChoice,
} from "./libraryChoice";
import { mergeReloadedDraft, withRules, type RowDraft } from "./rowDraft";

const LIBRARIES = [
  { id: 1, name: "Movies" },
  { id: 2, name: "TV Shows" },
  { id: 3, name: "4K Movies" },
];
const except = (...library_ids: number[]) => ({ mode: "except" as const, library_ids });
const only = (...library_ids: number[]) => ({ mode: "only" as const, library_ids });
const all = { mode: "all" as const, library_ids: [] };

describe("libraryChoiceOf", () => {
  it("reads every older include key as Only these, and library_choice over them", () => {
    expect(libraryChoiceOf({ filter_library_id: 3 })).toEqual(only(3));
    expect(libraryChoiceOf({ filter_library_ids: [1, 2] })).toEqual(only(1, 2));
    expect(libraryChoiceOf({ media_scope: "movie", library_ids: [1] })).toEqual(only(1));
    // A server row keeps the admin's older keys under the profile's choice.
    expect(
      libraryChoiceOf({
        filter_library_ids: [1],
        library_choice: { mode: "except", library_ids: [2] },
      }),
    ).toEqual(except(2));
    expect(libraryChoiceOf({ library_ids: [1], library_choice: { mode: "all" } })).toEqual(all);
  });
});

describe("settleLibraryChoice", () => {
  it("returns to the stored keys when the choice ends where it started", () => {
    const stored = { filter_library_ids: [1, 2], sort: "added_at" };
    const back = withLibraryChoice(withLibraryChoice(stored, all), only(2, 1));
    expect(settleLibraryChoice(back, stored)).toEqual(stored);
    expect(settleLibraryChoice(withLibraryChoice({}, except()), {})).toEqual({});
  });

  it("moves an older row's libraries into rules it now has", () => {
    const rules = { groups: [], sort: { field: "added_at", order: "desc" } };
    const stored = { filter_library_id: 1, sort: "added_at" };
    const back = { ...withLibraryChoice(stored, only(1)), ...rules };
    expect(settleLibraryChoice(back, stored)).toEqual({ ...rules, library_ids: [1] });
  });

  it("stores an explicit all over a row that was limited", () => {
    const stored = { filter_library_ids: [1] };
    expect(settleLibraryChoice(withLibraryChoice(stored, except()), stored)).toEqual({
      library_choice: { mode: "all" },
    });
  });

  it("detaches a generated row only from a library it stops showing", () => {
    const generated = { generated_source: "home_library_recent", filter_library_id: 1 };
    const saved = (choice: ReturnType<typeof except | typeof only>) =>
      settleLibraryChoice(withLibraryChoice(generated, choice), generated);
    expect(saved(except(1)).generated_library_id).toBeNull();
    expect(saved(only(2)).generated_library_id).toBeNull();
    expect(saved(except(2)).generated_library_id).toBe(1);
    expect(saved(only(1, 2)).generated_library_id).toBe(1);
    expect(saved(except(1))).not.toHaveProperty("filter_library_id");
  });

  it("keeps a Smart row's rules, scope and order through a choice and a later rule edit", () => {
    const rules = {
      media_scope: "movie",
      match: "all",
      groups: [{ match: "all", rules: [{ field: "genre", op: "is", value: "Drama" }] }],
      sort: { field: "year", order: "desc" },
    };
    const draft: RowDraft = {
      sectionType: "custom_filter",
      title: "Drama",
      titleFollowsVariant: false,
      itemLimit: 20,
      hero: false,
      config: withLibraryChoice({ ...rules, library_ids: [1] }, except(3)),
    };
    expect(draft.config).toEqual({
      ...rules,
      library_choice: { mode: "except", library_ids: [3] },
    });
    const query = queryDefinitionFromSectionConfig(draft.config);
    const edited = withRules(draft, { ...query, match: "any" });
    expect(edited.config).toMatchObject({ ...rules, match: "any" });
    expect(libraryChoiceOf(edited.config)).toEqual(except(3));
  });

  it("leaves an older rule config readable in its own format", () => {
    const config = withLibraryChoice(
      { filter_library_id: 1, sort: "added_at", order: "desc" },
      except(2),
    );
    expect(config).toMatchObject({ filter_library_ids: [], sort: "added_at", order: "desc" });
  });
});

describe("rowLibraryState", () => {
  // The server's TestScopeHomeRowsMediaKinds reads the same cases.
  it.each(rowLibraries.cases)(
    "shows $section_type $config only with a library that can hold it",
    ({ section_type, config, libraries }) => {
      const types = ["movies", "tv", "audiobooks", "ebooks", "manga", "podcasts"];
      const showing = [...types, "mixed", "comics"].filter(
        (type) =>
          rowLibraryState(
            { sectionType: section_type, config },
            [
              { id: 1, name: "Left", type },
              { id: 2, name: "Left out", type: "mixed" },
            ],
            [2],
          ).showing,
      );
      expect(showing).toEqual([
        ...types.filter((type) => libraries.includes(type)),
        "mixed",
        "comics",
      ]);
    },
  );

  it("lets the Home setting win over a row's own choice", () => {
    const state = (choice: LibraryChoice, home: number[]) =>
      rowLibraryState(
        { sectionType: "trending_on_server", config: { library_choice: choice } },
        LIBRARIES,
        home,
      );
    expect(state(only(3), [3])).toEqual({
      showing: false,
      leftOutOfHome: [LIBRARIES[2]],
    });
    expect(state(only(1, 3), [3])).toEqual({ showing: true });
    expect(state(except(1, 2), [3]).showing).toBe(false);
    expect(state(all, [1, 2, 3]).showing).toBe(false);
    // The row's libraries are deleted or out of the viewer's reach.
    expect(state(only(9), [])).toEqual({ showing: false, leftOutOfHome: [] });
  });
});

describe("libraryChoiceProblem", () => {
  const problem = (
    choice: ReturnType<typeof except | typeof only>,
    home: number[] = [],
    stored = {},
  ) => libraryChoiceProblem(withLibraryChoice({}, choice), LIBRARIES, home, stored);

  it("blocks a changed choice that leaves nothing", () => {
    expect(problem(only())).toBe("pick-one");
    expect(problem(except(1, 2, 3))).toBe("all-left-out");
    expect(problem(except(1, 2), [3])).toBe("all-left-out");
    expect(problem(except())).toBeNull();
    expect(problem(only(3), [3])).toBeNull();
  });

  it("never blocks a choice the user left alone", () => {
    expect(problem(only(9), [], { filter_library_id: 9 })).toBeNull();
    expect(
      problem(except(1, 2), [3], { library_choice: { mode: "except", library_ids: [2, 1] } }),
    ).toBeNull();
  });
});

describe("mergeReloadedDraft with libraries", () => {
  const draft = (config: Record<string, unknown>): RowDraft => ({
    sectionType: "trending_on_server",
    title: "Trending",
    titleFollowsVariant: false,
    itemLimit: 20,
    hero: false,
    config,
  });

  it("keeps the user's libraries and takes what else changed on the server", () => {
    const { draft: merged, changedUpstream } = mergeReloadedDraft(
      draft({ window: "7d" }),
      draft(withLibraryChoice({ window: "7d" }, except(3))),
      draft({ window: "24h" }),
    );
    expect(merged.config).toEqual({
      window: "24h",
      library_choice: { mode: "except", library_ids: [3] },
    });
    expect(changedUpstream).toEqual(["shows"]);
  });

  it("takes the server's libraries when the user changed something else", () => {
    const limited = { filter_library_ids: [1] };
    const { draft: merged, changedUpstream } = mergeReloadedDraft(
      draft({}),
      { ...draft({}), title: "Popular" },
      draft(limited),
    );
    expect(merged).toMatchObject({ title: "Popular", config: limited });
    expect(changedUpstream).toEqual(["libraries"]);
  });
});

it("says Next Up follows only the page's first Watching row", () => {
  const watching = (id: string, config = {}) => ({ id, sectionType: "continue_watching", config });
  const rows = [watching("audio", { continue_type: "listening" }), watching("a"), watching("b")];
  expect(rows.map((row) => leadsNextUp(row, row.id, rows))).toEqual([false, true, false]);
  expect(leadsNextUp(watching("new"), undefined, rows)).toBe(false);
  expect(leadsNextUp(watching("new"), undefined, rows.slice(0, 1))).toBe(true);
});
