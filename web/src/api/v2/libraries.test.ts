import { expect, it } from "vitest";

import { libraryCreateToV2 } from "./libraries";

const body = { name: "Movies", type: "movies", paths: ["/media"] };

it("sends Enabled and Auto-translate on create only when they differ from the defaults", () => {
  expect(
    libraryCreateToV2({ ...body, enabled: false, auto_translate_metadata: true }),
  ).toMatchObject({ enabled: false, auto_translate_metadata: true });

  // A server that predates the members rejects them.
  const plain = libraryCreateToV2({ ...body, enabled: true, auto_translate_metadata: false });
  expect(plain).not.toHaveProperty("enabled");
  expect(plain).not.toHaveProperty("auto_translate_metadata");
});
