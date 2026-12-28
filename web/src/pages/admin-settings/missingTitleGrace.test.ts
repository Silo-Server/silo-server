import { describe, expect, it } from "vitest";

import { missingTitleGraceOptions } from "./missingTitleGrace";

describe("missingTitleGraceOptions", () => {
  // A saved limit without a matching choice would leave the picker blank.
  it.each([
    ["24h", "1 day", 7],
    ["0s", "Don’t keep", 7],
    ["-1h", "Don’t keep", 7],
    ["240h", "10 days", 8],
    ["36h", "36h", 8],
  ])("lists the saved limit %s once, as %s", (saved, label, count) => {
    const options = missingTitleGraceOptions(saved);
    expect(options.filter((option) => option.value === saved)).toEqual([{ value: saved, label }]);
    expect(options).toHaveLength(count);
  });
});
