import { describe, expect, it } from "vitest";

import type { Messages } from "@/i18n/catalog";
import { createAppIntl, formatWith } from "@/i18n/format";
import type { Translate } from "@/i18n";
import english from "@/locales/en.json";

import { failureReason } from "./sourceHealth";

// The invisible marks of a run read left to right, and of one in its own direction.
const LTR = "\u2066";
const OWN = "\u2068";
const END = "\u2069";

describe("a missing file in a right-to-left interface", () => {
  // The locale decides the direction. CI checks out only the English texts.
  const intl = createAppIntl("ar", english as unknown as Messages);
  const t = ((id, values) => formatWith(intl, id, values)) as Translate;
  const reason = (missing_file: string, folder: string) =>
    failureReason(t, { status: "failed", status_code: "file_not_found", missing_file }, folder);

  it("keeps a path that begins with an Arabic folder in order", () => {
    const said = reason("قوائم/home.m3u", "/تلفاز/قوائم");
    expect(said).toContain(`${LTR}${OWN}قوائم${END}/${OWN}home.m3u${END}${END}`);
    expect(said).toContain(`${LTR}/${OWN}تلفاز${END}/${OWN}قوائم${END}${END}`);
  });

  it("adds nothing of its own to a plain path", () => {
    expect(reason("lists/home.m3u", "/tv-import")).toContain(`${OWN}/tv-import${END}`);
  });
});
