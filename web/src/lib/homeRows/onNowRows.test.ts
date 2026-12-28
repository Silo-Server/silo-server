import { describe, expect, it } from "vitest";

import type { TVHomeRow } from "@/api/v2/tvHomeRows";

import { withOnNowRows } from "./onNowRows";

const row = (id: string, after: string | null): TVHomeRow => ({
  id,
  title: id,
  source: "favorites",
  item_limit: 10,
  after,
  own: false,
  hidden: false,
  available: true,
});

const laid = (sections: string[], rows: TVHomeRow[]) =>
  withOnNowRows(sections, (s) => s, rows).map((slot) =>
    slot.kind === "section" ? slot.section : `[${slot.row.id}]`,
  );

describe("On Now rows among a page's sections", () => {
  it("stands each row right after its section, in the order given", () => {
    expect(laid(["a", "b", "c"], [row("one", "b"), row("two", "b"), row("three", "c")])).toEqual([
      "a",
      "b",
      "[one]",
      "[two]",
      "c",
      "[three]",
    ]);
  });

  it("puts a row at the top when it has no section, or its section is not on the page", () => {
    expect(
      laid(["a", "b"], [row("first", null), row("lost", "gone"), row("after-a", "a")]),
    ).toEqual(["[first]", "[lost]", "a", "[after-a]", "b"]);
  });

  it("lays the rows alone on a page of no section", () => {
    expect(laid([], [row("only", "a")])).toEqual(["[only]"]);
  });
});
