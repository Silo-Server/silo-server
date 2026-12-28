import { describe, expect, it } from "vitest";

import { canBeHero } from "./sectionTypes";

describe("which rows can be a page's hero", () => {
  it("is a row of titles, never a row of collections nor one the web fills itself", () => {
    expect(canBeHero("recently_added")).toBe(true);
    expect(canBeHero("collection_posters")).toBe(false);
    expect(canBeHero("tv_on_now")).toBe(false);
  });
});
