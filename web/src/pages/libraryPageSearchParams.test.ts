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
    ["format=ebook", "books", ["books", "ebook"]],
    // Ebooks have no narrators.
    ["tab=library&type=narrators&format=ebook", "books", ["books", "ebook"]],
    // A library whose format was switched off since the address was saved.
    ["tab=library&type=narrators&format=audiobook", "ebook", ["books", "ebook"]],
    ["tab=library&type=ebook", "mixed", ["series", "ebook"]],
  ])("reads %s in a %s library", (search, kind, expected) => {
    expect(parse(search, kind)).toEqual(expected);
  });

  // The server refuses the rule for ebooks, so the page would only show an error.
  it("drops a saved narrator filter once the library shows no audiobooks", () => {
    const rule = (index: number, field: string) =>
      `groups[0][rules][${index}][field]=${field}&groups[0][rules][${index}][op]=is&groups[0][rules][${index}][value]=Kim`;
    const search = `tab=library&${rule(0, "narrator")}&${rule(1, "author")}`;
    const fields = (kind: string) =>
      parseLibraryPageState(new URLSearchParams(search), kind).queryDefinition.groups.flatMap(
        ({ rules }) => rules.map(({ field }) => field),
      );
    expect(fields("books")).toEqual(["narrator", "author"]);
    expect(fields("ebook")).toEqual(["author"]);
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

  it("keeps the format from tab to tab, and no other filter", () => {
    const search = "tab=library&sort=year&format=ebook";
    const state = parseLibraryPageState(new URLSearchParams(search), "books");
    const address = (activeTab: "recommended" | "collections" | "library", from = state) =>
      updateLibraryPageSearchParams(
        new URLSearchParams(search),
        { ...from, activeTab },
        "books",
      ).toString();
    expect(address("recommended")).toBe("format=ebook");
    expect(address("collections")).toBe("tab=collections&format=ebook");
    const home = parseLibraryPageState(new URLSearchParams("format=ebook"), "books");
    expect(address("library", home)).toBe("tab=library&format=ebook");
  });
});
