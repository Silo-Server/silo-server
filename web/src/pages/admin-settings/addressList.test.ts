import { describe, expect, it } from "vitest";

import { joinAddressRows, splitAddressList } from "./addressList";

describe("joinAddressRows", () => {
  it.each([
    { name: "drops an empty row", rows: ["a:1", ""], want: "a:1" },
    { name: "drops a trailing comma", rows: ["a:1,"], want: "a:1" },
    { name: "trims every piece and splits a pasted list", rows: [" a:1 , b:2"], want: "a:1,b:2" },
    { name: "keeps the order of the rows", rows: ["c:3", "a:1", "b:2"], want: "c:3,a:1,b:2" },
    { name: "gives an empty string for no rows", rows: [], want: "" },
  ])("$name", ({ rows, want }) => {
    expect(joinAddressRows(rows)).toBe(want);
  });
});

describe("splitAddressList", () => {
  it("gives no rows for an empty value", () => {
    expect(splitAddressList("")).toEqual([]);
  });

  it("gives one row for each comma-separated entry, in order", () => {
    expect(splitAddressList("a:1,b:2")).toEqual(["a:1", "b:2"]);
  });
});
