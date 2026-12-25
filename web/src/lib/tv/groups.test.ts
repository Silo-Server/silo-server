import { describe, expect, it } from "vitest";

import type { TVGroupList } from "@/api/v2/tv";
import { groupKey, loadGroups, matchingGroups, sameGroup } from "./groups";

const page = (names: string[], next?: string): TVGroupList => ({
  items: names.map((name, i) => ({ name, channel_count: i + 1 })),
  page: next ? { has_more: true, next_cursor: next } : { has_more: false },
  lineup_revision: "rev",
});

describe("the lineup's groups", () => {
  it("reads every page, a thousand groups at a time", async () => {
    const list = await loadGroups(async ({ cursor, limit }) => {
      expect(limit).toBe(1000);
      const offset = Number(cursor ?? 0);
      const count = Math.min(20_001 - offset, limit!);
      const names = Array.from({ length: count }, (_, n) => `Group ${offset + n}`);
      return page(names, offset + count < 20_001 ? String(offset + count) : undefined);
    });
    expect(list.items).toHaveLength(20_001);
    expect(list.items.at(-1)?.name).toBe("Group 20000");
    expect(list.lineupRevision).toBe("rev");
  });

  it("rejects a cycle instead of treating the groups already read as the whole list", async () => {
    let reads = 0;
    await expect(
      loadGroups(async () => {
        reads += 1;
        return page([`Group ${reads}`], reads % 2 ? "first" : "second");
      }),
    ).rejects.toThrow();
    expect(reads).toBe(3);
  });

  it("knows a group by its name as the server reads it: case counts, spacing does not", () => {
    // "News" and "news" are two groups of one lineup: neither stands for the other.
    expect(sameGroup("Harbor", "HARBOR")).toBe(false);
    expect(groupKey("News")).not.toBe(groupKey("news"));
    expect(sameGroup("Harbor", "Harbor")).toBe(true);
    expect(sameGroup("Harbor", "Harbour")).toBe(false);
    expect(sameGroup("Harbor", null)).toBe(false);
    // Ends trimmed and each run of spaces as one, as the server reads a name.
    expect(sameGroup("North Harbor", "  North   Harbor ")).toBe(true);
    expect(sameGroup("North Harbor", "NorthHarbor")).toBe(false);
    // Text composed two ways is one name.
    expect(groupKey("Caf\u00e9")).toBe(groupKey("Cafe\u0301"));
  });

  it("finds the groups with every word typed, in any order", () => {
    const groups = ["North Harbor", "South Harbor", "Meadow"].map((name) => ({
      name,
      channel_count: 1,
    }));
    expect(matchingGroups(groups, "harbor north").map((group) => group.name)).toEqual([
      "North Harbor",
    ]);
    expect(matchingGroups(groups, "HARB")).toHaveLength(2);
    expect(matchingGroups(groups, "  ")).toHaveLength(3);
    expect(matchingGroups(groups, "quay")).toEqual([]);
  });
});
