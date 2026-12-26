import { expect, it } from "vitest";

import { programKind } from "./programKind";

it("reads the server's kind, and takes one it does not know for none", () => {
  expect(programKind({ kind: "movie" })).toBe("movie");
  expect(programKind({ kind: "opera" })).toBe("other");
  expect(programKind({})).toBe("other");
});
