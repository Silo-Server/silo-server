import { describe, expect, it } from "vitest";

import { formatClientVersion } from "./appVersion";

describe("formatClientVersion", () => {
  it.each([
    [
      { client_name: "Silo iOS", client_version: "1.3.0", client_build: "31" },
      "Silo iOS 1.3.0 (31)",
    ],
    [{ client_name: "Silo Web", client_version: "812", client_build: "812" }, "Silo Web 812"],
    [{ client_name: "Infuse", client_version: "8.1", client_build: null }, "Infuse 8.1"],
    [{ client_name: "Kodi", client_version: null, client_build: undefined }, "Kodi"],
    [{ client_name: null, client_version: null, client_build: null }, ""],
  ])("formats %o as %s", (client, want) => {
    expect(formatClientVersion(client)).toBe(want);
  });
});
