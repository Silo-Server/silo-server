import { describe, expect, it } from "vitest";

import {
  onNowRowId,
  placeOnNowRows,
  toProfileWrite,
  withOnNowEditRows,
  type OnNowEditRow,
} from "./onNowEditing";
import type { HomeRow } from "./types";

const section = (id: string): HomeRow => ({
  id,
  title: id,
  sectionType: "recently_added",
  config: {},
  itemLimit: 20,
  hero: false,
  shown: true,
  own: false,
});

const onNow = (key: string, after: string | null, own = false): OnNowEditRow => ({
  id: key,
  key,
  title: key,
  source: { source: "favorites" },
  itemLimit: 10,
  after,
  own,
  shown: true,
  available: true,
});

const ids = (rows: HomeRow[]) => rows.map((row) => row.id);

describe("the editor's list", () => {
  it("lists each On Now row right after its section, and one with no section on the page at the top", () => {
    const rows = withOnNowEditRows(
      [section("a"), section("b")],
      [onNow("one", "b"), onNow("gone", "x"), onNow("two", "a")],
    );
    expect(ids(rows)).toEqual(["on-now:gone", "a", "on-now:two", "b", "on-now:one"]);
    expect(rows[2]).toMatchObject({ sectionType: "tv_on_now", hero: false });
  });
});

describe("a move in the editor", () => {
  const rows = [onNow("one", "a"), onNow("two", "b")];
  const id = (key: string) => onNowRowId(onNow(key, null));

  it("puts a moved On Now row after the section now above it, or at the top", () => {
    expect(placeOnNowRows(["a", "b", id("two"), id("one")], rows)).toEqual([
      { ...rows[1], after: "b" },
      { ...rows[0], after: "b" },
    ]);
    expect(placeOnNowRows([id("two"), "a", id("one"), "b"], rows)).toEqual([
      { ...rows[1], after: null },
      rows[0],
    ]);
  });

  it("saves what it shows when a section is dropped between a row and its section", () => {
    // b dropped between a and the row after a: the row now stands after b.
    expect(placeOnNowRows(["a", "b", id("one"), id("two")], rows)).toEqual([
      { ...rows[0], after: "b" },
      { ...rows[1], after: "b" },
    ]);
  });

  it("changes nothing when the On Now rows keep their places", () => {
    expect(placeOnNowRows(["a", id("one"), "b", id("two")], rows)).toBeNull();
  });
});

describe("a profile's write", () => {
  it("sends its own row whole and only place and hiding for the administrator's", () => {
    expect(toProfileWrite({ ...onNow("mine", "a", true), shown: false })).toEqual({
      id: "mine",
      own: true,
      title: "mine",
      source: "favorites",
      item_limit: 10,
      after: "a",
      hidden: true,
    });
    expect(toProfileWrite(onNow("theirs", null))).toEqual({
      id: "theirs",
      own: false,
      after: null,
      hidden: false,
    });
  });
});
