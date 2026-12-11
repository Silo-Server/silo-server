import { describe, expect, it } from "vitest";
import {
  buildSeasonPickerEntries,
  findInlineSeason,
  type SeasonPickerEntry,
} from "./upcomingSeasons";

const have = (n: number) => ({ season_number: n, content_id: `have-${n}` });
const missing = (n: number) => ({
  season_number: n,
  content_id: `missing-${n}`,
  state: "missing" as const,
});
const upcoming = (n: number) => ({
  season_number: n,
  content_id: `upcoming-${n}`,
  state: "upcoming" as const,
});

function describeEntries(
  entries: SeasonPickerEntry<
    { content_id: string },
    { content_id: string; season_number: number }
  >[],
) {
  return entries.map((entry) => {
    switch (entry.kind) {
      case "season":
        return entry.season.content_id;
      case "unavailable":
        return entry.season.content_id;
      case "missingRun":
        return `run:${entry.seasons.map((s) => s.season_number).join(",")}`;
    }
  });
}

describe("buildSeasonPickerEntries", () => {
  it("collapses consecutive missing seasons into one run and keeps a lone one single", () => {
    // Bob's Burgers: season 1 in the library, 2–16 missing; The Pitt: 2 missing, 3 upcoming.
    const bobs = buildSeasonPickerEntries(
      [have(1)],
      Array.from({ length: 15 }, (_, i) => missing(i + 2)),
    );
    expect(describeEntries(bobs)).toEqual(["have-1", "run:2,3,4,5,6,7,8,9,10,11,12,13,14,15,16"]);

    const pitt = buildSeasonPickerEntries([have(1)], [missing(2), upcoming(3)]);
    expect(describeEntries(pitt)).toEqual(["have-1", "missing-2", "upcoming-3"]);
  });

  it("breaks a run at a season the library has or an upcoming season, never at a gap in numbering", () => {
    const entries = buildSeasonPickerEntries(
      [have(1), have(5)],
      [missing(2), missing(3), missing(6), upcoming(7), missing(8), missing(10), missing(11)],
    );
    expect(describeEntries(entries)).toEqual([
      "have-1",
      "run:2,3",
      "have-5",
      "missing-6",
      "upcoming-7",
      "run:8,10,11",
    ]);
  });

  it("never collapses upcoming seasons and orders everything by season number", () => {
    const entries = buildSeasonPickerEntries([have(2)], [upcoming(4), upcoming(3), missing(1)]);
    expect(describeEntries(entries)).toEqual(["missing-1", "have-2", "upcoming-3", "upcoming-4"]);
  });

  it("drops an unavailable season the library now has", () => {
    const entries = buildSeasonPickerEntries([have(1), have(2)], [missing(2), missing(3)]);
    expect(describeEntries(entries)).toEqual(["have-1", "have-2", "missing-3"]);
  });
});

describe("findInlineSeason", () => {
  it("lists a one-season library's episodes in place only when no other season shows in the row", () => {
    expect(findInlineSeason([have(1)], [])?.content_id).toBe("have-1");
    expect(findInlineSeason([have(1)], [missing(2)])).toBeUndefined();
    expect(findInlineSeason([have(1), have(2)], [])).toBeUndefined();
  });

  it("ignores a stale unavailable entry for the season the library now has", () => {
    expect(findInlineSeason([have(1)], [missing(1)])?.content_id).toBe("have-1");
  });
});
