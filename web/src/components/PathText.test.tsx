import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";

import { PathText } from "./PathText";

describe("PathText", () => {
  it("isolates only the folders before the first 32 separators", () => {
    // An audit row can hold any request path, so a hostile one must not
    // become one element per folder.
    const path = "/a".repeat(33);
    const html = renderToStaticMarkup(
      <span>
        <PathText path={path} />
      </span>,
    );
    expect(html.match(/<bdi>/g)?.length).toBeLessThanOrEqual(32);
    expect(html.replace(/<[^>]+>/g, "")).toBe(path);
  });

  it("isolates a URL's query values but not a file name's", () => {
    const bdis = (path: string) =>
      [...renderToStaticMarkup(<PathText path={path} />).matchAll(/<bdi>(.*?)<\/bdi>/g)].map(
        (match) => match[1],
      );
    // An Arabic query value must not run together with the `&limit=10` after it.
    expect(bdis("https://example.com/seed.json.gz?prefix=/تجربة&limit=10#نسخة")).toEqual([
      "https:",
      "example.com",
      "seed.json.gz",
      "prefix",
      "تجربة",
      "limit",
      "10",
      "نسخة",
    ]);
    // The host suffix and port must stay after the Arabic label.
    expect(bdis("https://مثال.test:8443/باب")).toEqual(["https:", "مثال", "test", "8443", "باب"]);
    // "?" and "&" are folder-name characters in a file path.
    expect(bdis("/media/What If...?/توم & جيري/كتب #1.mkv")).toEqual([
      "media",
      "What If...?",
      "توم &amp; جيري",
      "كتب #1.mkv",
    ]);
  });
});
