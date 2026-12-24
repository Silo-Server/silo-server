import { describe, expect, it } from "vitest";

import { parseLibraryPageState, updateLibraryPageSearchParams } from "./libraryPageSearchParams";

const parse = (search: string, kind: string) => {
  const { browseType, queryDefinition } = parseLibraryPageState(new URLSearchParams(search), kind);
  return [browseType, queryDefinition.media_scope];
};

describe("the address of a books library's page", () => {
  it.each([
    // The page as an older version saved it.
    ["tab=library&type=authors", "books", ["authors", "book"]],
    ["tab=library", "books", ["books", "book"]],
    ["tab=library&format=ebook", "books", ["books", "ebook"]],
    ["tab=library&format=movie", "books", ["books", "book"]],
    // A library whose format was switched off since the address was saved.
    ["tab=library&type=narrators&format=audiobook", "ebook", ["books", "ebook"]],
    ["tab=library&type=ebook", "mixed", ["series", "ebook"]],
  ])("reads %s in a %s library", (search, kind, expected) => {
    expect(parse(search, kind)).toEqual(expected);
  });

  it("keeps the format apart from the tab", () => {
    const state = parseLibraryPageState(
      new URLSearchParams("tab=library&format=audiobook"),
      "books",
    );
    const next = updateLibraryPageSearchParams(
      new URLSearchParams(),
      { ...state, browseType: "narrators" },
      "books",
    );
    expect(next.toString()).toBe("tab=library&type=narrators&format=audiobook");
  });
});
