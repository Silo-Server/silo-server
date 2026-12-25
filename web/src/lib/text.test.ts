import { describe, expect, it } from "vitest";
import { leadingGraphemes } from "./text";

describe("leadingGraphemes", () => {
  it("handles ASCII fast path and never splits a trailing combining mark", () => {
    expect(leadingGraphemes("ESPN News", 2)).toBe("ES");
    expect(leadingGraphemes("AB", 2)).toBe("AB");
    expect(leadingGraphemes("e\u0301clair", 1)).toBe("e\u0301");
    expect(leadingGraphemes("ae\u0301b", 2)).toBe("ae\u0301");
    expect(leadingGraphemes("", 2)).toBe("");
    expect(leadingGraphemes("ABC", 0)).toBe("");
  });
});
