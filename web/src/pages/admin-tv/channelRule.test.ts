import { describe, expect, it } from "vitest";

import type { AdminTvScheduleRule } from "@/api/v2/adminTv";

import { presetStart } from "./channelPresets";
import { groupRatings } from "./tvDrafts";
import {
  collectionOrderAllowed,
  completeGroups,
  emptyRuleDraft,
  ruleChanged,
  ruleCountBody,
  ruleDraftOf,
  rulePreviewBody,
  ruleWriteBody,
  seasonRanges,
  selectsNothing,
  unfinishedRuleCount,
  type RuleDraft,
} from "./channelRule";

/** A stored rule as the server answers it: sources and filter, whatever shape it was stored in. */
function storedRule(overrides: Partial<AdminTvScheduleRule> = {}): AdminTvScheduleRule {
  return {
    sources: { library_collection_ids: ["lc_1"], series_ids: [], match: "any" },
    filter: {
      media_scope: "video",
      library_ids: ["3"],
      match: "all",
      groups: [
        {
          match: "all",
          rules: [
            { field: "genre", op: "is", value: "Comedy" },
            { field: "content_rating", op: "is_not", value: "R" },
          ],
        },
      ],
    },
    selector: {},
    ordering: "shuffle_shows",
    seed: 41,
    anchor_at: "2026-12-01T00:00:00.000Z",
    ...overrides,
  };
}

const withFilter = (draft: RuleDraft, filter: Partial<RuleDraft["filter"]>): RuleDraft => ({
  ...draft,
  filter: { ...draft.filter, ...filter },
});

describe("a stored rule read into the builder and written back", () => {
  it("sends the same sources, filter and order, and no seed unless reshuffled", () => {
    const stored = storedRule();
    const draft = ruleDraftOf(stored);
    expect(draft.filter.library_ids).toEqual([3]);
    expect(ruleWriteBody(draft, stored, 99)).toEqual({
      sources: { library_collection_ids: ["lc_1"] },
      filter: {
        media_scope: "video",
        library_ids: ["3"],
        match: "all",
        groups: stored.filter.groups,
      },
      ordering: "shuffle_shows",
      // A saved rule takes turns from then on, as often as its shows came up before.
      rotation: { balance: "by_length", episodes_per_turn: 1, start: "first" },
    });
    expect(ruleWriteBody({ ...draft, seed: 5 }, stored, 99).seed).toBe(5);
    expect(ruleChanged(draft, stored)).toBe(false);
    expect(ruleChanged({ ...draft, seed: 5 }, stored)).toBe(true);
  });

  it("turns a rule stored in the earlier shape into sources and filter, never a selector", () => {
    // A legacy selector can hold 50 genres, above the ordinary 30 rule limit.
    const genres = Array.from({ length: 50 }, (_, i) => `Genre ${i}`);
    const stored = storedRule({
      sources: { library_collection_ids: ["lc_9"], series_ids: ["series:x"], match: "all" },
      filter: {
        media_scope: "video",
        library_ids: [],
        match: "all",
        groups: [
          { match: "any", rules: genres.map((value) => ({ field: "genre", op: "is", value })) },
        ],
      },
      selector: { genres, series_id: "series:x", library_collection_id: "lc_9" },
      ordering: "oldest_first",
    });
    const body = ruleWriteBody(ruleDraftOf(stored), stored, 99);
    expect(body).not.toHaveProperty("selector");
    expect(body.sources).toEqual({
      library_collection_ids: ["lc_9"],
      series_ids: ["series:x"],
      match: "all",
    });
    expect(body.filter?.groups).toEqual(stored.filter.groups);
    expect(ruleChanged(ruleDraftOf(stored), stored)).toBe(false);
  });

  it("says how sources combine only when there are several", () => {
    const one = { ...emptyRuleDraft(), seriesIds: ["series:a"], sourcesMatch: "all" as const };
    expect(ruleWriteBody(one, undefined, 1).sources).toEqual({ series_ids: ["series:a"] });
    const two = { ...one, seriesIds: ["series:a", "series:b"] };
    expect(ruleWriteBody(two, undefined, 1).sources).toEqual({
      series_ids: ["series:a", "series:b"],
      match: "all",
    });
  });
});

describe("unfinished rule lines", () => {
  const draft = withFilter(emptyRuleDraft(), {
    groups: [
      {
        match: "all",
        rules: [
          { field: "genre", op: "is", value: "Comedy" },
          { field: "genre", op: "is_not", value: "" },
        ],
      },
      { match: "all", rules: [{ field: "year", op: "between", value: ["", ""] }] },
    ],
  });

  it("are left out of the save and the preview, with the group that leaves empty", () => {
    expect(unfinishedRuleCount(draft.filter)).toBe(2);
    expect(completeGroups(draft.filter)).toEqual([
      { match: "all", rules: [{ field: "genre", op: "is", value: "Comedy" }] },
    ]);
    expect(ruleWriteBody(draft, undefined, 1).filter?.groups).toHaveLength(1);
  });

  it("do not count as something to play", () => {
    const onlyBlank = withFilter(emptyRuleDraft(), {
      groups: [{ match: "all", rules: [{ field: "genre", op: "is", value: "" }] }],
    });
    expect(selectsNothing(onlyBlank)).toBe(true);
    // It is still an edit: leaving the page would lose it.
    expect(ruleChanged(onlyBlank, undefined)).toBe(true);
    expect(ruleChanged(emptyRuleDraft(), undefined)).toBe(false);
    // A library alone is something to play: the whole library.
    expect(selectsNothing(withFilter(onlyBlank, { library_ids: [3] }))).toBe(false);
    expect(selectsNothing({ ...onlyBlank, seriesIds: ["series:a"] })).toBe(false);
  });
});

describe("the preview", () => {
  it("carries the seed its save leaves the rule with, and the channel's minimum guide duration", () => {
    const stored = storedRule();
    // A stored rule keeps its seed; the preview reads an omitted one as 0, so it is sent.
    expect(rulePreviewBody(ruleDraftOf(stored), stored, 99, 300)).toMatchObject({
      seed: 41,
      anchor_at: stored.anchor_at,
      guide_min_duration_seconds: 300,
    });
    expect(rulePreviewBody({ ...ruleDraftOf(stored), seed: 8 }, stored, 99, 0).seed).toBe(8);
    // A first rule is previewed and saved with the seed the builder drew.
    const first = withFilter(emptyRuleDraft(), { library_ids: [3] });
    expect(rulePreviewBody(first, undefined, 99, 0).seed).toBe(99);
    expect(ruleWriteBody(first, undefined, 99).seed).toBe(99);
  });

  it("asks for the cheap count with the same rule and no seed", () => {
    const body = ruleCountBody(ruleDraftOf(storedRule()));
    expect(body.count_only).toBe(true);
    expect(body).not.toHaveProperty("seed");
    expect(body.sources).toEqual({ library_collection_ids: ["lc_1"] });
  });
});

describe("the collection's own order", () => {
  const collections = [
    { id: "manual", type: "manual" },
    { id: "list", type: "mdblist" },
    { id: "smart", type: "smart" },
  ];
  const playing = (collectionIds: string[], seriesIds: string[] = []) => ({
    ...emptyRuleDraft(),
    collectionIds,
    seriesIds,
  });

  it("is offered for one manual or list-synced collection and nothing else", () => {
    expect(collectionOrderAllowed(playing(["manual"]), collections)).toBe(true);
    expect(collectionOrderAllowed(playing(["list"]), collections)).toBe(true);
    expect(collectionOrderAllowed(playing(["smart"]), collections)).toBe(false);
    expect(collectionOrderAllowed(playing(["manual", "list"]), collections)).toBe(false);
    expect(collectionOrderAllowed(playing(["manual"], ["series:a"]), collections)).toBe(false);
    // Not while the collections are still loading, nor for one that is gone.
    expect(collectionOrderAllowed(playing(["manual"]), undefined)).toBe(false);
    expect(collectionOrderAllowed(playing(["gone"]), collections)).toBe(false);
  });
});

describe("turns and episodes", () => {
  it("keeps a rule that repeats one order as it is until something is changed", () => {
    const stored = storedRule();
    const draft = ruleDraftOf(stored);
    expect(draft).toMatchObject({ balance: "by_length", episodesPerTurn: 1, start: "first" });
    expect(ruleChanged(draft, stored)).toBe(false);
    expect(rulePreviewBody(draft, stored, 1, 0).rotation).toBeUndefined();
    const edited = { ...draft, episodesPerTurn: 2 };
    expect(ruleChanged(edited, stored)).toBe(true);
    expect(rulePreviewBody(edited, stored, 1, 0).rotation).toEqual({
      balance: "by_length",
      episodes_per_turn: 2,
      start: "first",
    });
    // Offered for saving as it stands, it is shown as that save makes it.
    expect(rulePreviewBody(draft, stored, 1, 0, true).rotation).toEqual(
      ruleWriteBody(draft, stored, 1).rotation,
    );
  });

  it("sends turns only with a shuffle, and keeps the choice when the order is changed back", () => {
    const draft = { ...ruleDraftOf(storedRule()), episodesPerTurn: 3 };
    const dated = { ...draft, ordering: "oldest_first" as const };
    expect(ruleWriteBody(dated, undefined, 1).rotation).toBeUndefined();
    expect({ ...dated, ordering: "shuffle_shows" as const }).toEqual(draft);
  });

  it("sends the seasons of picked shows alone, and no episode choice for movies", () => {
    const draft = {
      ...emptyRuleDraft(),
      seriesIds: ["series:a"],
      seasons: { "series:a": [2, 3], "series:gone": [1] },
      skipSpecials: true,
      mentions: "Christmas, , holiday,Christmas",
    };
    expect(ruleWriteBody(draft, undefined, 1).episodes).toEqual({
      skip_specials: true,
      mentions: ["Christmas", "holiday"],
      seasons: [{ series_id: "series:a", seasons: [2, 3] }],
    });
    const movies = withFilter(draft, { media_scope: "movie" });
    expect(ruleWriteBody(movies, undefined, 1).episodes).toBeUndefined();
  });

  it("keeps the versions a stored rule asks for, and sends none for any version", () => {
    const stored = { ...storedRule(), versions: "skip_4k_only" as const };
    const draft = ruleDraftOf(stored);
    expect(ruleWriteBody(draft, stored, 1).versions).toBe("skip_4k_only");
    expect(ruleChanged(draft, stored)).toBe(false);
    const any = { ...draft, versions: "any" as const };
    expect(ruleChanged(any, stored)).toBe(true);
    expect(rulePreviewBody(any, stored, 1, 0)).not.toHaveProperty("versions");
  });

  it("keeps a stored phrase with a comma whole until the words are edited", () => {
    const stored = ruleDraftOf({
      ...ruleWriteBody(emptyRuleDraft(), undefined, 1),
      sources: { library_collection_ids: [], series_ids: [], match: "any" },
      filter: { media_scope: "video", library_ids: [], match: "all", groups: [] },
      episodes: { mentions: ["Ready, Set, Go", "finale"] },
    } as unknown as AdminTvScheduleRule);
    const turned = { ...stored, episodesPerTurn: 3 };
    expect(ruleWriteBody(turned, undefined, 1).episodes?.mentions).toEqual([
      "Ready, Set, Go",
      "finale",
    ]);
    const edited = { ...stored, mentions: "Ready, finale" };
    expect(ruleWriteBody(edited, undefined, 1).episodes?.mentions).toEqual(["Ready", "finale"]);
  });

  it("says seasons as ranges", () => {
    expect(seasonRanges([5, 1, 2, 3, 7, 8])).toBe("1–3, 5, 7, 8");
  });
});

describe("presets", () => {
  it("start with the rule line or picker that kind of channel needs, and where to begin", () => {
    expect(presetStart("genre").rule.filter.groups).toEqual([
      { match: "all", rules: [{ field: "genre", op: "is", value: "" }] },
    ]);
    expect(presetStart("genre").focus).toBe("rule");
    expect(presetStart("person").rule.filter.groups[0]!.rules[0]!.field).toBe("actor");
    expect(presetStart("series")).toMatchObject({ focus: "series", listsFirst: false });
    expect(presetStart("series").rule.ordering).toBe("shuffle_shows");
    expect(presetStart("list")).toMatchObject({ focus: "collections", listsFirst: true });
    expect(presetStart("library")).toMatchObject({ focus: "libraries" });
    expect(presetStart("library").rule.ordering).toBe("shuffle_shows");
  });

  it("name nothing to play until the admin fills in the value, and an unknown one starts blank", () => {
    for (const preset of ["series", "genre", "decade", "collection", "list", "person", "studio"]) {
      expect(selectsNothing(presetStart(preset).rule)).toBe(true);
    }
    expect(presetStart("nonsense")).toEqual(presetStart(undefined));
    expect(presetStart(undefined).focus).toBe("name");
  });
});

describe("content ratings", () => {
  it("are grouped as movie ratings, TV ratings and the rest, each in the order of strictness", () => {
    expect(groupRatings(["TV-MA", "R", "G", "TV-Y", "12A", "PG-13", "TV-14", "PG"])).toEqual({
      movie: ["G", "PG", "PG-13", "R"],
      tv: ["TV-Y", "TV-14", "TV-MA"],
      other: ["12A"],
    });
  });

  it("keep a stored rating the catalog no longer has, so it is not lost by opening the page", () => {
    expect(groupRatings(["G"], "TV-PG").tv).toEqual(["TV-PG"]);
    expect(groupRatings(["G"], "FSK 12").other).toEqual(["FSK 12"]);
    expect(groupRatings(["G"], "G").movie).toEqual(["G"]);
  });
});
