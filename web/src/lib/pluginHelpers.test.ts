import { describe, expect, it } from "vitest";

import { pluginResourceLinks, safeExternalURL } from "./pluginPresentation";

describe("pluginPresentation", () => {
  it("only allows http and https links", () => {
    expect(safeExternalURL("https://example.com/x")).toBe("https://example.com/x");
    expect(safeExternalURL("javascript:alert(1)")).toBeUndefined();
    expect(safeExternalURL("data:text/html,x")).toBeUndefined();
    expect(safeExternalURL("not a url")).toBeUndefined();
    expect(
      pluginResourceLinks(undefined, "https://github.com/Silo-Server/x").map((l) => l.label),
    ).toEqual(["Source code"]);
    // A rejected presentation URL falls back to the repository URL.
    expect(
      pluginResourceLinks(
        {
          display_name: "",
          summary: "",
          description_markdown: "",
          setup_markdown: "",
          homepage_url: "",
          source_url: "javascript:alert(1)",
          support_url: "",
          changelog_url: "",
          publisher_name: "",
          publisher_url: "",
          license_spdx: "",
        },
        "https://github.com/Silo-Server/x",
      ),
    ).toEqual([{ label: "Source code", url: "https://github.com/Silo-Server/x" }]);
  });
});
