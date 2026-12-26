// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from "vitest";

import { storage } from "@/utils/storage";

import {
  DEFAULT_GUIDE_VIEW,
  readCompactRows,
  readGuideFilter,
  readGuideInspector,
  readGuideView,
  readOnNowLayout,
  rememberCompactRows,
  rememberGuideFilter,
  rememberGuideInspector,
  rememberGuideView,
  rememberOnNowLayout,
  readGuideColorBy,
  readGuideGroup,
  rememberGuideColorBy,
  readListByGroup,
  rememberGuideGroup,
  rememberListByGroup,
} from "./guideView";

const A = "profile-a";
const B = "profile-b";

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
});

describe("what Live remembers of how it was left", () => {
  it("opens the first time in the Full Guide, with nothing narrowed", () => {
    expect(DEFAULT_GUIDE_VIEW).toBe("grid");
    expect(readGuideView(A)).toBe(DEFAULT_GUIDE_VIEW);
    expect(readOnNowLayout(A)).toBeNull();
    expect(readCompactRows(A)).toBe(false);
    expect(readGuideInspector(A)).toBe(true);
    expect(readGuideFilter(A)).toBeNull();
  });

  it("keeps the view, the layout, compact rows, the details panel and the filter", () => {
    rememberGuideView(A, "on-now");
    rememberOnNowLayout(A, "list");
    rememberCompactRows(A, true);
    rememberGuideInspector(A, false);
    rememberGuideFilter(A, { collection: "col-1" });
    expect(readGuideView(A)).toBe("on-now");
    expect(readOnNowLayout(A)).toBe("list");
    expect(readCompactRows(A)).toBe(true);
    expect(readGuideInspector(A)).toBe(false);
    expect(readGuideFilter(A)).toEqual({ collection: "col-1" });
    rememberGuideFilter(A, { favorites: true });
    expect(readGuideFilter(A)).toEqual({ favorites: true });
    // Back to every channel: nothing is brought back next time.
    rememberGuideFilter(A, null);
    expect(readGuideFilter(A)).toBeNull();
  });

  it("keeps each profile's own, whichever profile the browser is on when it is written", () => {
    rememberGuideView(A, "on-now");
    rememberCompactRows(A, true);
    rememberGuideFilter(A, { favorites: true });
    expect(readGuideView(B)).toBe(DEFAULT_GUIDE_VIEW);
    expect(readCompactRows(B)).toBe(false);
    expect(readGuideFilter(B)).toBeNull();
    // Another tab moved the browser to profile B: a page still open for A writes to A.
    localStorage.setItem("profile_id", B);
    rememberOnNowLayout(A, "shelves");
    expect(readOnNowLayout(B)).toBeNull();
    expect(readOnNowLayout(A)).toBe("shelves");
    expect(readGuideView(A)).toBe("on-now");
  });

  it("keeps the group the page was narrowed to, and how the player's list was browsed, for each profile", () => {
    expect(readGuideGroup(A)).toBeNull();
    expect(readListByGroup(A)).toBe(false);
    rememberGuideGroup(A, "Harbor");
    rememberListByGroup(A, true);
    // Beside what else is kept, not in its place.
    rememberGuideFilter(A, { collection: "col-1" });
    expect(readGuideGroup(A)).toBe("Harbor");
    expect(readListByGroup(A)).toBe(true);
    expect(readGuideFilter(A)).toEqual({ collection: "col-1" });
    expect(readGuideGroup(B)).toBeNull();
    expect(readListByGroup(B)).toBe(false);

    rememberGuideGroup(A, null);
    rememberListByGroup(A, false);
    expect(readGuideGroup(A)).toBeNull();
    expect(readListByGroup(A)).toBe(false);
  });

  it("keeps what the guide is tinted by once the profile has chosen, and nothing before", () => {
    expect(readGuideColorBy(A)).toBeNull();
    rememberGuideColorBy(A, "none");
    expect(readGuideColorBy(A)).toBe("none");
    expect(readGuideColorBy(B)).toBeNull();
    rememberGuideColorBy(A, "type");
    expect(readGuideColorBy(A)).toBe("type");
    // A value this build does not know is no choice.
    rememberGuideColorBy(A, "rainbow" as never);
    expect(readGuideColorBy(A)).toBeNull();
  });

  it("keeps nothing for a visitor with no profile", () => {
    rememberGuideView(null, "on-now");
    expect(readGuideView(null)).toBe(DEFAULT_GUIDE_VIEW);
    expect(localStorage.getItem(storage.KEYS.TV_GUIDE_PREFS)).toBeNull();
  });

  it("works with nothing kept, and ignores what it cannot read", () => {
    const set = vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new Error("denied");
    });
    expect(() => rememberGuideView(A, "on-now")).not.toThrow();
    expect(readGuideView(A)).toBe(DEFAULT_GUIDE_VIEW);
    set.mockRestore();
    for (const stored of [
      "{",
      "[]",
      '"x"',
      '{"profile-a":7}',
      '{"profile-a":{"view":"sideways","layout":3,"compact":"yes","filter":{"collection":9}}}',
    ]) {
      localStorage.setItem(storage.KEYS.TV_GUIDE_PREFS, stored);
      expect([
        stored,
        readGuideView(A),
        readOnNowLayout(A),
        readCompactRows(A),
        readGuideFilter(A),
      ]).toEqual([stored, DEFAULT_GUIDE_VIEW, null, false, null]);
    }
  });
});
